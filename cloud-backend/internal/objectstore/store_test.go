package objectstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveConfig_ProductionRequiresValidStorage(t *testing.T) {
	if _, err := ResolveConfig("", "", "", false); !errors.Is(err, ErrConfigMissing) {
		t.Fatalf("expected ErrConfigMissing in prod with empty config, got %v", err)
	}
	if _, err := ResolveConfig("https://example.supabase.co", "", "", false); err == nil {
		t.Fatal("expected error when secret key missing")
	}
	if _, err := ResolveConfig("http://example.supabase.co", "secret", "", false); err == nil {
		t.Fatal("expected error for non-https URL in production mode")
	}
	if _, err := ResolveConfig("https://user:pass@example.supabase.co", "secret", "", false); err == nil {
		t.Fatal("expected error for URL credentials")
	}
	if _, err := ResolveConfig("https://example.supabase.co?a=b", "secret", "", false); err == nil {
		t.Fatal("expected error for URL query")
	}

	cfg, err := ResolveConfig("https://proj.supabase.co/", "sb_secret_test", "", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.StorageURL != "https://proj.supabase.co" || cfg.Bucket != DefaultDocumentsBucket {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}

	devCfg, err := ResolveConfig("", "", "", true)
	if err != nil {
		t.Fatalf("unexpected dev error: %v", err)
	}
	if devCfg.StorageURL != "" || devCfg.Bucket != DefaultDocumentsBucket {
		t.Fatalf("unexpected dev config: %+v", devCfg)
	}
}

func TestValidateKey_StrictPatterns(t *testing.T) {
	valid := []string{
		"orders/ord_123/job_456.pdf",
		"conversions/conv_123/source",
		"conversions/conv_123/att_456.pdf",
	}
	for _, k := range valid {
		if err := ValidateKey(k); err != nil {
			t.Errorf("ValidateKey(%q) unexpected error: %v", k, err)
		}
	}

	invalid := []string{
		"",
		"/orders/ord_123/job_456.pdf",
		"orders/ord_123/../job_456.pdf",
		"orders/ord_123/job_456.txt",
		"orders/ord_123/.pdf",
		"conversions/conv_123/other",
		"ads/banner.png",
		"orders/ord_123/job_456.pdf?x=1",
	}
	for _, k := range invalid {
		if err := ValidateKey(k); err == nil {
			t.Errorf("ValidateKey(%q) expected error, got nil", k)
		}
	}
}

func TestSupabaseStore_HTTPAndNoRedirectCredentialForwarding(t *testing.T) {
	var seenAuth, seenAPIKey string
	var redirectHit bool
	objects := map[string][]byte{}

	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("apikey") != "" {
			redirectHit = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenAPIKey = r.Header.Get("apikey")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/storage/v1/object/list/xeroxgo-documents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"name":"ord_1","id":""},{"name":"job_1.pdf","id":"obj_1","metadata":{"size":9,"mimetype":"application/pdf"}}]`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			if _, exists := objects[key]; exists {
				w.WriteHeader(http.StatusConflict)
				return
			}
			b, _ := io.ReadAll(r.Body)
			objects[key] = b
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			if key == "orders/ord_redir/job_1.pdf" {
				http.Redirect(w, r, redirectTarget.URL+"/leak", http.StatusFound)
				return
			}
			b, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(b)
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			b, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "9")
			w.Header().Set("Content-Type", "application/pdf")
			_ = b
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			if _, ok := objects[key]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objects, key)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	st, err := NewSupabaseStore(Config{
		StorageURL: srv.URL,
		SecretKey:  "sb_secret_super_secret_123",
		Bucket:     "xeroxgo-documents",
	}, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}

	ctx := context.Background()
	key := "orders/ord_1/job_1.pdf"
	payload := []byte("%PDF-1.4\n")

	if err := st.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if seenAuth != "" || seenAPIKey != "sb_secret_super_secret_123" {
		t.Fatalf("unexpected auth headers: auth=%q (expected empty) apikey=%q", seenAuth, seenAPIKey)
	}
	if err := st.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate Put expected ErrAlreadyExists, got %v", err)
	}

	rc, info, err := st.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload) || info.SizeBytes != 9 {
		t.Fatalf("Get mismatch: got=%q info=%+v", got, info)
	}

	// Redirect must not forward credentials
	if _, _, err := st.Get(ctx, "orders/ord_redir/job_1.pdf"); err == nil {
		t.Fatal("expected redirect to be rejected")
	}
	if redirectHit {
		t.Fatal("credentials were forwarded across redirect!")
	}

	listRes, err := st.List(ctx, "orders/ord_1", 10, 0)
	if err != nil || len(listRes) != 2 || !listRes[0].IsFolder || listRes[0].Key != "orders/ord_1/ord_1" || listRes[1].IsFolder || listRes[1].Key != key {
		t.Fatalf("List mismatch: res=%+v err=%v", listRes, err)
	}

	if err := st.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// Idempotent delete
	if err := st.Delete(ctx, key); err != nil {
		t.Fatalf("idempotent Delete: %v", err)
	}

	// Size ceiling enforced
	if err := st.Put(ctx, key, bytes.NewReader([]byte("x")), MaxObjectSizeBytes+1, "application/pdf"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
}
