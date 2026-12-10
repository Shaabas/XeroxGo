package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		db:       s,
		objStore: testViewingStore{fake},
		convWake: make(chan struct{}, 10),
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
	id := func() string { v, _ := randomHex(16); return "doc_" + v }
	recOver := doDraftReq(t, h, http.MethodPost, "/api/drafts/documents", map[string]any{
		"document_id": id(), "filename": "over.pdf", "expected_size_bytes": 50_000_001,
	}, cookies1, "https://xeroxgo.example")
	if recOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001 bytes, got %d", recOver.Code)
	}
	doc1ID := id()
	authorizeTestUpload(t, h, cookies1, doc1ID, "exact.pdf", 50_000_000)
	authorizeTestUpload(t, h, cookies1, id(), "second-40m.pdf", 40_000_000)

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

type testViewingStore struct{ *objectstore.FakeStore }

func (s testViewingStore) SignPDFView(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://storage.example/storage/v1/object/sign/documents/" + key + "?token=fixture", nil
}

func authorizeTestUpload(t *testing.T, h http.Handler, cookies []*http.Cookie, id, filename string, size int) string {
	t.Helper()
	rec := doDraftReq(t, h, "POST", "/api/drafts/documents", map[string]any{
		"document_id": id, "filename": filename, "expected_size_bytes": size,
	}, cookies, "https://xeroxgo.example")
	var result struct {
		Token string `json:"upload_token"`
	}
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Token == "" {
		t.Fatalf("authorize upload: %d %s", rec.Code, rec.Body)
	}
	return result.Token
}

func sendTestUpload(h http.Handler, token string, reader io.Reader, size int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", directUploadPath, reader)
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func addTestDirectDocument(t *testing.T, h http.Handler, cookies []*http.Cookie, filename string, payload []byte) (string, string) {
	t.Helper()
	id, _ := randomHex(16)
	id = "doc_" + id
	token := authorizeTestUpload(t, h, cookies, id, filename, len(payload))
	if rec := sendTestUpload(h, token, bytes.NewReader(payload), int64(len(payload))); rec.Code != 202 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var draftID string
	current := doDraftReq(t, h, "GET", "/api/drafts/current", nil, cookies, "")
	var fields struct {
		DraftID string `json:"draft_id"`
	}
	if err := json.Unmarshal(current.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	draftID = fields.DraftID
	key, err := objectstore.DraftSourceObjectKey(draftID, id, "att_direct_"+hashDraftOwnerToken(token))
	if err != nil {
		t.Fatal(err)
	}
	return id, key
}

func TestDraftDirectUploadClaimRetryAndRecovery(t *testing.T) {
	app, fake, db := newTestDraftApp(t, true)
	h := createIngressHandler(app.routes(), "test-proxy-secret", false)
	ctx := context.Background()
	root := doDraftReq(t, app.routes(), "POST", "/api/drafts", nil, nil, "https://xeroxgo.example")
	cookies := root.Result().Cookies()
	payload := createTestPDFBytes(t, t.TempDir(), 1)
	id := "doc_" + strings.Repeat("1", 32)
	token := authorizeTestUpload(t, app.routes(), cookies, id, "source.pdf", len(payload))
	body, writer := io.Pipe()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- sendTestUpload(h, token, body, int64(len(payload))) }()
	if _, err := writer.Write(payload[:1]); err != nil {
		t.Fatal(err)
	}
	if got := sendTestUpload(h, token, bytes.NewReader(payload), int64(len(payload))); got.Code != 409 {
		t.Fatalf("duplicate claim: %d", got.Code)
	}
	_ = writer.Close()
	if got := <-done; got.Code != 400 {
		t.Fatalf("interrupted upload: %d", got.Code)
	}
	newToken := authorizeTestUpload(t, app.routes(), cookies, id, "source.pdf", len(payload))
	if got := sendTestUpload(h, token, bytes.NewReader(payload), int64(len(payload))); got.Code != 409 {
		t.Fatalf("superseded grant: %d", got.Code)
	}
	if got := sendTestUpload(h, newToken, bytes.NewReader(payload), int64(len(payload))); got.Code != 202 {
		t.Fatalf("retry: %d %s", got.Code, got.Body)
	}
	app.processNextDraftVerification(ctx)
	state := doDraftReq(t, app.routes(), "GET", "/api/drafts/documents/"+id, nil, cookies, "")
	if state.Code != 200 || !strings.Contains(state.Body.String(), "VERIFIED_SOURCE") {
		t.Fatalf("verified upload: %d %s", state.Code, state.Body)
	}
	if got := sendTestUpload(h, newToken, bytes.NewReader(payload), int64(len(payload))); got.Code != 409 {
		t.Fatalf("consumed grant: %d", got.Code)
	}
	if got := sendTestUpload(h, strings.Repeat("a", 64), bytes.NewReader(payload), int64(len(payload))); got.Code != 401 {
		t.Fatalf("invalid grant: %d", got.Code)
	}
	req := httptest.NewRequest("POST", "/api/drafts/documents", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("authorization bypass: %d", rec.Code)
	}

	now := time.Now().UTC()
	db.SetNowFunc(func() time.Time { return now })
	other := "doc_" + strings.Repeat("2", 32)
	grant := authorizeTestUpload(t, app.routes(), cookies, other, "crash.pdf", len(payload))
	doc, err := db.ClaimDirectUpload(ctx, "att_direct_"+hashDraftOwnerToken(grant))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(payload)
	if err := db.StageDirectUpload(ctx, doc, hex.EncodeToString(hash[:])); err != nil {
		t.Fatal(err)
	}
	if err := fake.Put(ctx, doc.ObjectKey, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); err != nil {
		t.Fatal(err)
	}
	now = doc.LeaseExpiresAt
	restarted := &appServer{db: db, objStore: app.objStore, cfg: app.cfg}
	restarted.reconcileInterruptedDirectUploads(ctx)
	db.SetNowFunc(nil)
	restarted.processNextDraftVerification(ctx)
	state = doDraftReq(t, app.routes(), "GET", "/api/drafts/documents/"+other, nil, cookies, "")
	if state.Code != 200 || !strings.Contains(state.Body.String(), "VERIFIED_SOURCE") {
		t.Fatalf("recovered upload: %d %s", state.Code, state.Body)
	}
}

type throttledUploadReader struct{ io.Reader }

func (r throttledUploadReader) Read(b []byte) (int, error) {
	if len(b) > 32*1024 {
		b = b[:32*1024]
	}
	n, err := r.Reader.Read(b)
	if n > 0 {
		time.Sleep(3 * time.Millisecond)
	}
	return n, err
}

func TestDraftDirectUploadAtFullSizeOverHTTP(t *testing.T) {
	app, _, db := newTestDraftApp(t, true)
	local, err := objectstore.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app.objStore = local
	h := app.routes()
	srv := httptest.NewServer(createIngressHandler(h, "test-proxy-secret", false))
	defer srv.Close()
	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example")
	id := "doc_" + strings.Repeat("3", 32)
	payload := buildValidSizedPDF(t, 50_000_000)
	token := authorizeTestUpload(t, h, root.Result().Cookies(), id, "large.pdf", len(payload))
	req, err := http.NewRequest("POST", srv.URL+directUploadPath, throttledUploadReader{bytes.NewReader(payload)})
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatalf("full-size upload returned %d", resp.StatusCode)
	}
	var draft struct {
		ID string `json:"draft_id"`
	}
	if err := json.Unmarshal(root.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	app.processNextDraftVerification(context.Background())
	source, err := db.GetDraftSourcePDF(context.Background(), draft.ID, id)
	if err != nil || source.Size != 50_000_000 {
		t.Fatalf("full-size PDF verification failed: %+v %v", source, err)
	}
	expected, _ := objectstore.DraftSourceObjectKey(draft.ID, id, "att_direct_"+hashDraftOwnerToken(token))
	if source.Key != expected {
		t.Fatal("PDF was copied or reconverted")
	}
}

func TestDraftDirectUploadExpiryRevocationAndCORS(t *testing.T) {
	app, _, db := newTestDraftApp(t, true)
	h := app.routes()
	ingress := createIngressHandler(h, "test-proxy-secret", false)
	now := time.Now().UTC()
	db.SetNowFunc(func() time.Time { return now })
	cookies := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example").Result().Cookies()
	id := "doc_" + strings.Repeat("4", 32)
	token := authorizeTestUpload(t, h, cookies, id, "file.pdf", 3)
	now = now.Add(directUploadGrantTTL)
	if rec := sendTestUpload(ingress, token, strings.NewReader("abc"), 3); rec.Code != 409 {
		t.Fatalf("expired grant: %d", rec.Code)
	}
	token = authorizeTestUpload(t, h, cookies, id, "file.pdf", 3)
	if rec := sendTestUpload(ingress, token, strings.NewReader("ab"), 2); rec.Code != 400 {
		t.Fatalf("wrong size: %d", rec.Code)
	}
	token = authorizeTestUpload(t, h, cookies, id, "file.pdf", 3)
	if rec := doDraftReq(t, h, "DELETE", "/api/drafts/documents/"+id, nil, cookies, "https://xeroxgo.example"); rec.Code != 200 {
		t.Fatalf("revoke: %d", rec.Code)
	}
	if rec := sendTestUpload(ingress, token, strings.NewReader("abc"), 3); rec.Code != 409 {
		t.Fatalf("revoked grant: %d", rec.Code)
	}
	for _, origin := range []string{"https://xeroxgo.vercel.app", "https://xeroxgo-copy.vercel.app", "https://example.com"} {
		req := httptest.NewRequest("OPTIONS", directUploadPath, nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		ingress.ServeHTTP(rec, req)
		if origin == "https://xeroxgo.vercel.app" {
			if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Origin") != origin {
				t.Fatalf("allowed preflight: %d", rec.Code)
			}
		} else if rec.Code != 403 || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unapproved preflight: %d", rec.Code)
		}
	}
}
func TestDraftDirectUploadPostgres(t *testing.T) {
	dsn := os.Getenv("XEROXGO_TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("disposable PostgreSQL database unavailable")
	}
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := &appServer{cfg: &serverConfig{devMode: true, independentUploadsEnabled: true, jobsDir: t.TempDir()}, db: db, objStore: testViewingStore{objectstore.NewFakeStore()}}
	h := app.routes()
	draft := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example")
	if draft.Code != 201 {
		t.Fatalf("draft: %d %s", draft.Code, draft.Body)
	}
	id, _ := addTestDirectDocument(t, h, draft.Result().Cookies(), "postgres.pdf", createTestPDFBytes(t, t.TempDir(), 1))
	app.processNextDraftVerification(context.Background())
	rec := doDraftReq(t, h, "GET", "/api/drafts/documents/"+id, nil, draft.Result().Cookies(), "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "VERIFIED_SOURCE") {
		t.Fatalf("Postgres persistence: %d %s", rec.Code, rec.Body)
	}
}

func TestDraftDirectUploadRejectsCorruptAndEncryptedPDF(t *testing.T) {
	app, _, _ := newTestDraftApp(t, true)
	h := app.routes()
	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example")
	dir := t.TempDir()
	source := filepath.Join(dir, "original.pdf")
	encrypted := filepath.Join(dir, "encrypted.pdf")
	if err := os.WriteFile(source, createTestPDFBytes(t, dir, 1), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("qpdf", "--encrypt", "", "owner", "256", "--", source, encrypted).CombinedOutput(); err != nil {
		t.Fatalf("encrypt fixture: %v %s", err, out)
	}
	cipher, err := os.ReadFile(encrypted)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"malformed.pdf": []byte("%PDF-1.7\ncorrupt"), "encrypted.pdf": cipher} {
		id, _ := addTestDirectDocument(t, h, root.Result().Cookies(), name, data)
		app.processNextDraftVerification(context.Background())
		status := doDraftReq(t, h, "GET", "/api/drafts/documents/"+id, nil, root.Result().Cookies(), "")
		if status.Code != 200 || !strings.Contains(status.Body.String(), "FAILED") || strings.Contains(status.Body.String(), "source_pdf_url") {
			t.Fatalf("%s should fail preparation: %d %s", name, status.Code, status.Body)
		}
	}
}
func TestDraftDirectUploadOfficeAndJPEG(t *testing.T) {
	app, _, db := newTestDraftApp(t, true)
	h := app.routes()
	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example")
	var draft struct {
		ID string `json:"draft_id"`
	}
	if err := json.Unmarshal(root.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	cookies := root.Result().Cookies()
	verify := func(name string, data []byte) {
		t.Helper()
		id, original := addTestDirectDocument(t, h, cookies, name, data)
		app.processNextDraftVerification(context.Background())
		source, err := db.GetDraftSourcePDF(context.Background(), draft.ID, id)
		if err != nil || source.Pages < 1 || source.Key == original {
			t.Fatalf("%s: prepared PDF %+v, %v", name, source, err)
		}
	}
	var jpegFile bytes.Buffer
	if err := jpeg.Encode(&jpegFile, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	verify("photo.jpg", jpegFile.Bytes())

	for _, name := range []string{"fixture.xlsx", "fixture.pptx"} {
		data, err := os.ReadFile(filepath.Join("testdata", "ingestion", name))
		if err != nil {
			t.Fatal(err)
		}
		verify(name, data)
	}
}
func TestDraftDirectUploadRevokedDuringBody(t *testing.T) {
	app, fake, _ := newTestDraftApp(t, true)
	h := app.routes()
	cookies := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example").Result().Cookies()
	id := "doc_" + strings.Repeat("5", 32)
	payload := createTestPDFBytes(t, t.TempDir(), 1)
	token := authorizeTestUpload(t, h, cookies, id, "revoked.pdf", len(payload))
	body, writer := io.Pipe()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- sendTestUpload(h, token, body, int64(len(payload))) }()
	if _, err := writer.Write(payload[:1]); err != nil {
		t.Fatal(err)
	}
	rec := doDraftReq(t, h, "DELETE", "/api/drafts/documents/"+id, nil, cookies, "https://xeroxgo.example")
	if rec.Code != 200 {
		t.Fatalf("revocation failed: %d", rec.Code)
	}
	_, err := writer.Write(payload[1:])
	_ = writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	if rec := <-done; rec.Code != 409 {
		t.Fatalf("revoked upload published: %d", rec.Code)
	}
	entries, err := fake.List(context.Background(), "drafts", 10, 0)
	if err != nil || len(entries) != 0 {
		t.Fatalf("revoked upload reached storage: %v %v", entries, err)
	}
}

type unreadUploadBody struct{ read bool }

func (b *unreadUploadBody) Read([]byte) (int, error) { b.read = true; return 0, io.EOF }

func TestDraftDirectUploadCapacityDoesNotClaimGrantOrReadBody(t *testing.T) {
	app, _, _ := newTestDraftApp(t, true)
	h := app.routes()
	cookies := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, "https://xeroxgo.example").Result().Cookies()
	payload := createTestPDFBytes(t, t.TempDir(), 1)
	type transfer struct {
		writer *io.PipeWriter
		done   chan *httptest.ResponseRecorder
	}
	var running []transfer
	for _, digit := range []string{"6", "7"} {
		id := "doc_" + strings.Repeat(digit, 32)
		token := authorizeTestUpload(t, h, cookies, id, "source.pdf", len(payload))
		body, writer := io.Pipe()
		defer writer.Close()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- sendTestUpload(h, token, body, int64(len(payload))) }()
		if _, err := writer.Write(payload[:1]); err != nil {
			t.Fatal(err)
		}
		running = append(running, transfer{writer, done})
	}
	third := authorizeTestUpload(t, h, cookies, "doc_"+strings.Repeat("8", 32), "third.pdf", len(payload))
	body := &unreadUploadBody{}
	busy := sendTestUpload(h, third, body, int64(len(payload)))
	if busy.Code != 429 || busy.Header().Get("Retry-After") == "" || body.read {
		t.Fatalf("expected unread, retryable capacity rejection: status %d read %t", busy.Code, body.read)
	}
	for _, upload := range running {
		if _, err := upload.writer.Write(payload[1:]); err != nil {
			t.Fatal(err)
		}
		_ = upload.writer.Close()
		if got := <-upload.done; got.Code != 202 {
			t.Fatalf("active upload: %d %s", got.Code, got.Body)
		}
	}
	if got := sendTestUpload(h, third, bytes.NewReader(payload), int64(len(payload))); got.Code != 202 {
		t.Fatalf("capacity rejection consumed grant: %d %s", got.Code, got.Body)
	}
}
