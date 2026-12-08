package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
)

func newTestDraftApp(t *testing.T, devMode bool) (*appServer, *objectstore.FakeStore, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "drafts_test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	fake := objectstore.NewFakeStore()
	app := &appServer{
		cfg: &serverConfig{
			devMode:                   devMode,
			jobsDir:                   t.TempDir(),
			independentUploadsEnabled: true,
		},
		db:        s,
		objStore:  fake,
		convWake:  make(chan struct{}, 10),
	}
	return app, fake, s
}

func TestDraftAPI_DisabledByDefaultReturns404(t *testing.T) {
	app, _, _ := newTestDraftApp(t, false)
	app.cfg.independentUploadsEnabled = false
	h := app.routes()

	rec := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "https://xeroxgo.example")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when XEROXGO_INDEPENDENT_UPLOADS_ENABLED is false, got %d", rec.Code)
	}
}

func doDraftReq(t *testing.T, handler http.Handler, method, path string, body any, cookies []*http.Cookie, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, "https://xeroxgo.example"+path, &buf)
	req.Host = "xeroxgo.example"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestDraftAPI_CreationCookiesCSRFBoundariesAndCrossDraft(t *testing.T) {
	app, _, _ := newTestDraftApp(t, false) // production mode checks Secure cookie
	h := app.routes()

	// 1. CSRF protection: missing Origin or cross-origin rejected with 403.
	recNoOrigin := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "")
	if recNoOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing Origin, got %d", recNoOrigin.Code)
	}
	recEvilOrigin := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "https://evil.example")
	if recEvilOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin, got %d", recEvilOrigin.Code)
	}

	// 2. Create draft 1 with same-origin -> 201 + Secure, HttpOnly, SameSite=Strict cookie.
	rec1 := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "https://xeroxgo.example")
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating draft, got %d: %s", rec1.Code, rec1.Body.String())
	}
	cookies1 := rec1.Result().Cookies()
	if len(cookies1) != 1 || cookies1[0].Name != draftOwnerCookieName || !cookies1[0].HttpOnly || !cookies1[0].Secure || cookies1[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected draft cookie attributes: %+v", cookies1)
	}
	var d1Resp map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &d1Resp)
	if _, hasToken := d1Resp["token"]; hasToken {
		t.Fatal("raw ownership token must not be returned in JSON body")
	}

	// 3. Create draft 2.
	rec2 := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "https://xeroxgo.example")
	if rec2.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating draft 2, got %d", rec2.Code)
	}
	cookies2 := rec2.Result().Cookies()

	// 4. Exact per-file size boundaries: 50,000,001 rejected (413); 50,000,000 accepted (201).
	sha := strings.Repeat("a", 64)
	recOver := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "over.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": 50_000_001,
		"expected_sha256":     sha,
	}, cookies1, "https://xeroxgo.example")
	if recOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001 bytes, got %d", recOver.Code)
	}

	recExact := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "exact.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": 50_000_000,
		"expected_sha256":     sha,
	}, cookies1, "https://xeroxgo.example")
	if recExact.Code != http.StatusCreated {
		t.Fatalf("expected 201 for 50,000,000 bytes, got %d: %s", recExact.Code, recExact.Body.String())
	}

	// 5. Multiple documents exceeding 50 MB combined in the same draft (40 MB + 50 MB = 90 MB).
	recMulti := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "second-40m.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": 40_000_000,
		"expected_sha256":     sha,
	}, cookies1, "https://xeroxgo.example")
	if recMulti.Code != http.StatusCreated {
		t.Fatalf("expected 201 for second 40 MB doc in same draft, got %d: %s", recMulti.Code, recMulti.Body.String())
	}

	var doc1Body map[string]any
	_ = json.Unmarshal(recExact.Body.Bytes(), &doc1Body)
	doc1ID := doc1Body["document_id"].(string)
	objKey1 := doc1Body["object_key"].(string)
	if !strings.HasPrefix(objKey1, "drafts/") || !strings.HasSuffix(objKey1, "/source") {
		t.Fatalf("unexpected object_key format: %q", objKey1)
	}

	// 6. Cross-draft access denial: draft 2 cannot read, complete, or delete draft 1's document.
	if rec := doDraftReq(t, h, http.MethodGet, "/api/drafts/documents/"+doc1ID, nil, cookies2, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-draft GET, got %d", rec.Code)
	}
	if rec := doDraftReq(t, h, http.MethodDelete, "/api/drafts/documents/"+doc1ID, nil, cookies2, "https://xeroxgo.example"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-draft DELETE, got %d", rec.Code)
	}
	if rec := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents/"+doc1ID+"/complete", map[string]any{"attempt_id": "att_x"}, cookies2, "https://xeroxgo.example"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-draft complete, got %d", rec.Code)
	}
}

func TestDraftAPI_VerificationConcurrencyMismatchesAndCleanup(t *testing.T) {
	app, fake, s := newTestDraftApp(t, true)
	h := app.routes()
	ctx := context.Background()

	recDraft := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, "https://xeroxgo.example")
	if recDraft.Code != http.StatusCreated {
		t.Fatalf("create draft: %d", recDraft.Code)
	}
	cookies := recDraft.Result().Cookies()

	payload := []byte("verified-source-pdf-content")
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])

	// 1. Valid upload + concurrent/duplicate completion -> verified once.
	recAdmit := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "valid.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": len(payload),
		"expected_sha256":     sha,
	}, cookies, "https://xeroxgo.example")
	if recAdmit.Code != http.StatusCreated {
		t.Fatalf("admit valid: %d", recAdmit.Code)
	}
	var admitBody map[string]any
	_ = json.Unmarshal(recAdmit.Body.Bytes(), &admitBody)
	docID := admitBody["document_id"].(string)
	attID := admitBody["attempt_id"].(string)
	objKey := admitBody["object_key"].(string)

	if err := fake.Put(ctx, objKey, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); err != nil {
		t.Fatalf("fake.Put: %v", err)
	}

	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents/"+docID+"/complete", map[string]any{"attempt_id": attID}, cookies, "https://xeroxgo.example")
			codes[idx] = r.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusAccepted && c != http.StatusOK {
			t.Fatalf("concurrent complete[%d] unexpected status %d", i, c)
		}
	}

	app.processNextDraftVerification(ctx)

	recGet := doDraftReq(t, h, http.MethodGet, "/api/drafts/documents/"+docID, nil, cookies, "")
	var getBody map[string]any
	_ = json.Unmarshal(recGet.Body.Bytes(), &getBody)
	if getBody["state"] != store.DraftDocStateVerifiedSource || int(getBody["actual_size_bytes"].(float64)) != len(payload) {
		t.Fatalf("expected VERIFIED_SOURCE, got %+v", getBody)
	}

	// Duplicate completion after VERIFIED_SOURCE returns 200 idempotently.
	recDup := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents/"+docID+"/complete", map[string]any{"attempt_id": attID}, cookies, "https://xeroxgo.example")
	if recDup.Code != http.StatusOK {
		t.Fatalf("expected 200 for duplicate completion, got %d", recDup.Code)
	}

	// 2. Checksum mismatch fails verification.
	recBad := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "mismatch.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": len(payload),
		"expected_sha256":     strings.Repeat("f", 64),
	}, cookies, "https://xeroxgo.example")
	var badBody map[string]any
	_ = json.Unmarshal(recBad.Body.Bytes(), &badBody)
	badDocID := badBody["document_id"].(string)
	badAttID := badBody["attempt_id"].(string)
	badKey := badBody["object_key"].(string)
	_ = fake.Put(ctx, badKey, bytes.NewReader(payload), int64(len(payload)), "application/pdf")
	_ = doDraftReq(t, h, http.MethodPost, "/api/drafts/documents/"+badDocID+"/complete", map[string]any{"attempt_id": badAttID}, cookies, "https://xeroxgo.example")
	app.processNextDraftVerification(ctx)

	recBadGet := doDraftReq(t, h, http.MethodGet, "/api/drafts/documents/"+badDocID, nil, cookies, "")
	var badGetBody map[string]any
	_ = json.Unmarshal(recBadGet.Body.Bytes(), &badGetBody)
	if badGetBody["state"] != store.DraftDocStateFailed {
		t.Fatalf("expected FAILED on checksum mismatch, got %+v", badGetBody)
	}

	// 3. Persisted authorization lifecycle: revocation, absent-object cleanup, restart, late arrival, and repeated reconciliation.
	recLate := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"filename":            "late-arrival.pdf",
		"content_type":        "application/pdf",
		"expected_size_bytes": len(payload),
		"expected_sha256":     sha,
	}, cookies, "https://xeroxgo.example")
	if recLate.Code != http.StatusCreated {
		t.Fatalf("admit late-arrival: %d", recLate.Code)
	}
	var lateBody map[string]any
	_ = json.Unmarshal(recLate.Body.Bytes(), &lateBody)
	lateDocID := lateBody["document_id"].(string)
	lateKey := lateBody["object_key"].(string)

	// Revoke while object is still absent from storage.
	recRev := doDraftReq(t, h, http.MethodDelete, "/api/drafts/documents/"+lateDocID, nil, cookies, "https://xeroxgo.example")
	if recRev.Code != http.StatusOK {
		t.Fatalf("revoke late doc: %d", recRev.Code)
	}

	// Before cleanup horizon elapses, attempt record must be preserved even though object is absent.
	app.runDocumentCleanupPhase(ctx, ctx, fake)
	attBefore, err := s.GetDraftAttemptByObjectKey(ctx, lateKey)
	if err != nil || attBefore == nil || attBefore.State != store.DraftDocStateRevoked || !attBefore.ObjectDeletedAt.IsZero() {
		t.Fatalf("expected REVOKED attempt preserved before cleanup horizon, got att=%+v err=%v", attBefore, err)
	}

	// Simulate cleanup horizon elapsed while object is still absent, then process restart + late arrival.
	pastHorizon := time.Now().UTC().Add(-1 * time.Minute)
	if err := s.ForceDraftAttemptHorizonForTest(ctx, attBefore.AttemptID, pastHorizon); err != nil {
		t.Fatalf("ForceDraftAttemptHorizonForTest: %v", err)
	}
	app.runDocumentCleanupPhase(ctx, ctx, fake)

	// Simulate process restart with a fresh appServer sharing the same DB and object store.
	restartedApp := &appServer{
		cfg:       app.cfg,
		db:        s,
		objStore:  fake,
		convWake:  make(chan struct{}, 10),
	}
	// Late-arriving object lands in storage after expiry/restart.
	if err := fake.Put(ctx, lateKey, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); err != nil {
		t.Fatalf("late fake.Put: %v", err)
	}
	restartedApp.runDocumentCleanupPhase(ctx, ctx, fake)
	if _, err := fake.Head(ctx, lateKey); err == nil {
		t.Fatal("expected late-arriving object for expired/revoked attempt to be deleted after restart reconciliation")
	}

	// Active verified source in unexpired draft must remain protected across repeated cleanup cycles.
	restartedApp.runDocumentCleanupPhase(ctx, ctx, fake)
	if _, err := fake.Head(ctx, objKey); err != nil {
		t.Fatalf("active verified draft source should be preserved, got %v", err)
	}
}
