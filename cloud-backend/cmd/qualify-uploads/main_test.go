package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"xeroxgo/cloud-backend/internal/objectstore"
)

func setupTestQualifyServer(t *testing.T, objects map[string][]byte) (*httptest.Server, *httptest.Server) {
	t.Helper()
	var mu sync.Mutex
	supa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "sb_secret_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/storage/v1/object/upload/sign/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/upload/sign/xeroxgo-documents/")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"/storage/v1/object/upload/sign/xeroxgo-documents/` + key + `?token=tok_1","token":"tok_1"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			data, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(data)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			delete(objects, key)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/storage/v1/object/list/xeroxgo-documents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cfg, err := objectstore.ResolveConfig(supa.URL, "sb_secret_test", objectstore.DefaultDocumentsBucket, true)
	if err != nil {
		t.Fatalf("ResolveConfig: %v", err)
	}
	st, err := objectstore.NewSupabaseStore(cfg, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}
	srv := &qualificationServer{
		runID:    "run-test1",
		bucket:   cfg.Bucket,
		endpoint: supa.URL + "/storage/v1/upload/resumable/sign",
		store:    st,
		manifest: make(map[string]*manifestEntry),
	}
	app := httptest.NewServer(srv.routes())
	return app, supa
}

func postJSON(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestQualifyServer_AdmissionAndCompletionGuards(t *testing.T) {
	objects := map[string][]byte{}
	app, supa := setupTestQualifyServer(t, objects)
	defer app.Close()
	defer supa.Close()

	// 1. 50,000,001 bytes rejected at admission (/qualify/sign).
	st, _ := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "too-big.pdf",
		"size_bytes": objectstore.MaxObjectSizeBytes + 1,
	})
	if st != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001 bytes, got %d", st)
	}

	// 2. 50,000,000 bytes admitted.
	st, signOK := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "exact.pdf",
		"size_bytes": objectstore.MaxObjectSizeBytes,
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 for 50,000,000 bytes, got %d", st)
	}

	// 3. Sign a small object and test cross-draft, size mismatch, checksum mismatch, completion, and duplicate.
	payload := []byte("sample-pdf-bytes")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	st, signSmall := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "small.pdf",
		"size_bytes": len(payload),
		"sha256_hex": wantSHA,
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200, got %d", st)
	}
	objKey := signSmall["object_key"].(string)
	uploadID := signSmall["upload_id"].(string)
	objects[objKey] = payload

	// Cross-draft completion denied.
	st, _ = postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": uploadID,
		"draft_id":  "draft-b",
	})
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-draft completion, got %d", st)
	}

	// Actual uploaded size mismatch against recorded signing expectation rejected.
	st, signSizeMismatch := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "size-mismatch.pdf",
		"size_bytes": len(payload) + 10,
		"sha256_hex": wantSHA,
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200, got %d", st)
	}
	objects[signSizeMismatch["object_key"].(string)] = payload
	st, _ = postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": signSizeMismatch["upload_id"].(string),
		"draft_id":  "draft-a",
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for actual size mismatch, got %d", st)
	}

	// Actual uploaded checksum mismatch against recorded signing expectation rejected.
	st, signHashMismatch := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "hash-mismatch.pdf",
		"size_bytes": len(payload),
		"sha256_hex": strings.Repeat("f", 64),
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200, got %d", st)
	}
	objects[signHashMismatch["object_key"].(string)] = payload
	st, _ = postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": signHashMismatch["upload_id"].(string),
		"draft_id":  "draft-a",
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for actual checksum mismatch, got %d", st)
	}

	// Valid completion succeeds using authoritative recorded expectations.
	st, comp := postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": uploadID,
		"draft_id":  "draft-a",
	})
	if st != http.StatusOK || comp["status"] != "completed" {
		t.Fatalf("expected 200 completed, got %d (%v)", st, comp)
	}

	// Duplicate completion rejected with 409 Conflict.
	st, _ = postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": uploadID,
		"draft_id":  "draft-a",
	})
	if st != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate completion, got %d", st)
	}

	// 4. Revoked authorization cannot publish.
	st, signRev := postJSON(t, app.URL+"/qualify/sign", map[string]any{
		"draft_id":   "draft-a",
		"filename":   "revoked.pdf",
		"size_bytes": len(payload),
		"sha256_hex": wantSHA,
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200, got %d", st)
	}
	revID := signRev["upload_id"].(string)
	revKey := signRev["object_key"].(string)
	objects[revKey] = payload

	st, _ = postJSON(t, app.URL+"/qualify/revoke", map[string]any{
		"upload_id": revID,
		"draft_id":  "draft-a",
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 on revoke, got %d", st)
	}
	st, _ = postJSON(t, app.URL+"/qualify/complete", map[string]any{
		"upload_id": revID,
		"draft_id":  "draft-a",
	})
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for revoked completion, got %d", st)
	}
	_ = signOK
}
