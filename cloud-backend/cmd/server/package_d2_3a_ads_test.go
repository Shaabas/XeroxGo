package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func encodeTestPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 30, G: 58, B: 138, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func encodeTestJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 16, G: 185, B: 129, A: 255})
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	return buf.Bytes()
}

// encodeMinimalWebP builds a valid 2x2 WebP image.
func encodeMinimalWebP() []byte {
	return []byte{
		82, 73, 70, 70, 54, 0, 0, 0, 87, 69, 66, 80, 86, 80, 56, 32,
		42, 0, 0, 0, 144, 1, 0, 157, 1, 42, 2, 0, 2, 0, 1, 64,
		38, 37, 160, 2, 116, 186, 0, 3, 152, 0, 254, 247, 196, 95, 255, 51,
		71, 242, 71, 232, 23, 65, 255, 173, 66, 48, 230, 66, 0, 0,
	}
}

// encodeFakeOversizedPNGHeader constructs a PNG with IHDR dimensions exceeding limits without allocating gigabytes.
func encodeFakeOversizedPNGHeader(w, h uint32) []byte {
	base := encodeTestPNG(1, 1)
	out := append([]byte(nil), base...)
	binary.BigEndian.PutUint32(out[16:20], w)
	binary.BigEndian.PutUint32(out[20:24], h)
	return out
}

func setupD23aAppServer(t *testing.T, docsObj, assetsObj objectstore.Store) (*appServer, *store.Store, []*http.Cookie, []*http.Cookie) {
	t.Helper()
	app, st, _ := setupD21AppServer(t, docsObj)
	app.assetsStore = assetsObj

	ctx := context.Background()
	if err := st.BootstrapStaffAdmin(ctx, "admin", "AdminPass!12345"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := st.CreateStaffUser(ctx, "att1", "AttPass!12345", store.StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser(att1): %v", err)
	}

	mux := app.routes()
	login := func(user, pass string) []*http.Cookie {
		req := httptest.NewRequest(http.MethodPost, "/api/staff/login", strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://example.com")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login(%s) failed: %d %s", user, rec.Code, rec.Body.String())
		}
		return rec.Result().Cookies()
	}
	return app, st, login("admin", "AdminPass!12345"), login("att1", "AttPass!12345")
}

func uploadMultipartAdImage(t *testing.T, handler http.Handler, cookies []*http.Cookie, fieldName, filename string, payload []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/admin/upload-image", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://example.com")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestD23a_StorageConfigValidationAndBucketIsolation(t *testing.T) {
	// Production fails closed when storage env is missing.
	t.Setenv("XEROXGO_STORAGE_URL", "")
	t.Setenv("XEROXGO_STORAGE_SECRET_KEY", "")
	t.Setenv("XEROXGO_STORAGE_DOCUMENTS_BUCKET", "")
	t.Setenv("XEROXGO_STORAGE_ASSETS_BUCKET", "")
	if _, _, err := objectstore.ResolveDualBucketConfigsFromEnv(false); err == nil {
		t.Fatal("expected production mode without storage config to fail closed")
	}

	// Distinct buckets succeed; identical buckets fail.
	t.Setenv("XEROXGO_STORAGE_URL", "https://example.supabase.co")
	t.Setenv("XEROXGO_STORAGE_SECRET_KEY", "secret-key")
	t.Setenv("XEROXGO_STORAGE_DOCUMENTS_BUCKET", "xeroxgo-documents")
	t.Setenv("XEROXGO_STORAGE_ASSETS_BUCKET", "xeroxgo-assets")
	docsCfg, assetsCfg, err := objectstore.ResolveDualBucketConfigsFromEnv(false)
	if err != nil {
		t.Fatalf("ResolveDualBucketConfigsFromEnv failed: %v", err)
	}
	if docsCfg.Bucket != "xeroxgo-documents" || assetsCfg.Bucket != "xeroxgo-assets" {
		t.Fatalf("unexpected buckets: docs=%q assets=%q", docsCfg.Bucket, assetsCfg.Bucket)
	}

	t.Setenv("XEROXGO_STORAGE_ASSETS_BUCKET", "xeroxgo-documents")
	if _, _, err := objectstore.ResolveDualBucketConfigsFromEnv(false); err == nil {
		t.Fatal("expected identical document and asset buckets to be rejected")
	}
}

func TestD23a_UploadAuthValidationFormatsAndBucketIsolation(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, adminCookies, attCookies := setupD23aAppServer(t, docsObj, assetsObj)
	mux := app.routes()

	pngBytes := encodeTestPNG(12, 12)
	jpgBytes := encodeTestJPEG(16, 16)
	webpBytes := encodeMinimalWebP()

	// 1. Authorization checks: unauthenticated (401) and attendant (403) rejected.
	if rec := uploadMultipartAdImage(t, mux, nil, "image", "b.png", pngBytes); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload: got %d, want 401", rec.Code)
	}
	if rec := uploadMultipartAdImage(t, mux, attCookies, "image", "b.png", pngBytes); rec.Code != http.StatusForbidden {
		t.Fatalf("attendant upload: got %d, want 403", rec.Code)
	}

	// 2. Multipart field mismatch ("file" instead of "image") rejected (400).
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "file", "b.png", pngBytes); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong multipart field 'file': got %d, want 400", rec.Code)
	}

	// 3. Malformed, oversized (>5 MiB), and dimension-exceeding images rejected (400).
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "image", "bad.png", []byte("not-an-image")); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed image: got %d, want 400", rec.Code)
	}
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "image", "trunc.png", pngBytes[:16]); rec.Code != http.StatusBadRequest {
		t.Fatalf("truncated png: got %d, want 400", rec.Code)
	}
	tooBig := bytes.Repeat([]byte("A"), int(maxAdImageBytes)+1024)
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "image", "big.png", tooBig); rec.Code != http.StatusBadRequest {
		t.Fatalf(">5MiB upload: got %d, want 400", rec.Code)
	}
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "image", "wide.png", encodeFakeOversizedPNGHeader(4097, 10)); rec.Code != http.StatusBadRequest {
		t.Fatalf(">4096px width: got %d, want 400", rec.Code)
	}
	if rec := uploadMultipartAdImage(t, mux, adminCookies, "image", "pixels.png", encodeFakeOversizedPNGHeader(4000, 2001)); rec.Code != http.StatusBadRequest {
		t.Fatalf(">8M total pixels: got %d, want 400", rec.Code)
	}

	// 4. Valid PNG, JPEG, and WebP succeed with immutable /api/ads/images/{32-hex}.{ext} URLs and are isolated to assetsObj.
	for _, tc := range []struct {
		name     string
		bytes    []byte
		wantExt  string
		wantMIME string
	}{
		{name: "../../evil.png", bytes: pngBytes, wantExt: ".png", wantMIME: "image/png"},
		{name: "photo.jpeg", bytes: jpgBytes, wantExt: ".jpg", wantMIME: "image/jpeg"},
		{name: "banner.webp", bytes: webpBytes, wantExt: ".webp", wantMIME: "image/webp"},
	} {
		rec := uploadMultipartAdImage(t, mux, adminCookies, "image", tc.name, tc.bytes)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var resp struct {
			OK       bool   `json:"ok"`
			ImageURL string `json:"image_url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.OK {
			t.Fatalf("unexpected upload response: %s", rec.Body.String())
		}
		fn, objKey, ok := objectstore.ParseAdImageURL(resp.ImageURL)
		if !ok || !strings.HasSuffix(fn, tc.wantExt) {
			t.Fatalf("unexpected canonical URL %q (want %s)", resp.ImageURL, tc.wantExt)
		}
		if strings.Contains(resp.ImageURL, "evil") {
			t.Fatalf("client filename leaked into URL: %q", resp.ImageURL)
		}
		if _, err := docsObj.Head(context.Background(), objKey); err == nil {
			t.Fatalf("ad image %s must not be written to documents bucket", objKey)
		}
		if _, err := assetsObj.Head(context.Background(), objKey); err != nil {
			t.Fatalf("ad image %s missing from assets bucket: %v", objKey, err)
		}

		// GET and HEAD both work with immutable cache headers and exact MIME type.
		headReq := httptest.NewRequest(http.MethodHead, resp.ImageURL, nil)
		headRec := httptest.NewRecorder()
		mux.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusOK || headRec.Header().Get("Content-Type") != tc.wantMIME {
			t.Fatalf("HEAD %s: code=%d ct=%q", resp.ImageURL, headRec.Code, headRec.Header().Get("Content-Type"))
		}
		if cc := headRec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("expected immutable Cache-Control, got %q", cc)
		}

		getReq := httptest.NewRequest(http.MethodGet, resp.ImageURL, nil)
		getRec := httptest.NewRecorder()
		mux.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK || !bytes.Equal(getRec.Body.Bytes(), tc.bytes) {
			t.Fatalf("GET %s failed or body mismatch: code=%d", resp.ImageURL, getRec.Code)
		}
	}

	// 5. Customer document in docsObj cannot be retrieved through /api/ads/images/.
	docKey := "orders/ord_1/job_1.pdf"
	docsObj.PutDirect(docKey, []byte("%PDF-1.4\nsecret\n"), "application/pdf")
	if err := st.StageArtifact(context.Background(), store.DocumentArtifact{
		ObjectKey: docKey, Kind: store.ArtifactKindOrderJobPDF, OwnerID: "ord_1",
		SizeBytes: 16, SHA256Checksum: strings.Repeat("a", 64), OperationID: "op_doc",
		LeaseExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	if err := st.PublishArtifact(context.Background(), docKey, store.ArtifactKindOrderJobPDF, "ord_1", "op_doc", 16, strings.Repeat("a", 64), time.Now().UTC()); err != nil {
		t.Fatalf("PublishArtifact: %v", err)
	}
	for _, badPath := range []string{
		"/api/ads/images/orders/ord_1/job_1.pdf",
		"/api/ads/images/..%2forders%2ford_1%2fjob_1.pdf",
		"/api/ads/images/not-a-hex-id.png",
	} {
		rec := httptest.NewRequest(http.MethodGet, badPath, nil)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, rec)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("GET %s: got %d, want 404", badPath, rr.Code)
		}
	}
}

func TestD23a_CRUDValidationFallbackAndLifecycleRetention(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, adminCookies, _ := setupD23aAppServer(t, docsObj, assetsObj)
	mux := app.routes()
	ctx := context.Background()

	uploadOne := func(raw []byte, name string) string {
		rec := uploadMultipartAdImage(t, mux, adminCookies, "image", name, raw)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			ImageURL string `json:"image_url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal upload response: %v", err)
		}
		return out.ImageURL
	}

	postAd := func(method, path, jsonBody string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(jsonBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://example.com")
		for _, c := range adminCookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Default gradient fallback preserved when no custom ads are active.
	pubRec := httptest.NewRecorder()
	mux.ServeHTTP(pubRec, httptest.NewRequest(http.MethodGet, "/api/ads", nil))
	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET /api/ads: %d", pubRec.Code)
	}
	var defaults []contracts.AdItem
	if err := json.Unmarshal(pubRec.Body.Bytes(), &defaults); err != nil || len(defaults) != 3 {
		t.Fatalf("expected 3 default fallback cards, got %d (%v)", len(defaults), err)
	}
	if defaults[0].Title != "Quick & Easy" || defaults[0].Type != contracts.AdTypeGradient {
		t.Fatalf("unexpected default fallback[0]: %+v", defaults[0])
	}

	imgMobile1 := uploadOne(encodeTestPNG(10, 10), "m1.png")
	imgKiosk1 := uploadOne(encodeTestJPEG(20, 20), "k1.jpg")
	imgKiosk2 := uploadOne(encodeTestPNG(30, 30), "k2.png")

	// 2. Reject custom gradient ads, unknown legacy image_url, arbitrary URLs, and incomplete activation.
	for _, bad := range []string{
		`{"title":"Grad","type":"gradient","gradient_c0":"#111111","is_active":true}`,
		`{"title":"Legacy","image_url":"` + imgMobile1 + `","is_active":true}`,
		`{"title":"Arbitrary","mobile_image_url":"https://evil.example/a.png","kiosk_image_url":"` + imgKiosk1 + `","is_active":true}`,
		`{"title":"OnlyMobile","mobile_image_url":"` + imgMobile1 + `","is_active":true}`,
		`{"title":"OnlyKiosk","kiosk_image_url":"` + imgKiosk1 + `","is_active":true}`,
	} {
		if rec := postAd(http.MethodPost, "/api/admin/ads", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid payload %s, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// 3. Inactive draft with partial artwork is allowed and retains its referenced image across abandoned cleanup.
	draftRec := postAd(http.MethodPost, "/api/admin/ads", `{"id":"ad-draft-1","title":"Draft Ad","mobile_image_url":"`+imgMobile1+`","is_active":false}`)
	if draftRec.Code != http.StatusOK {
		t.Fatalf("create draft failed: %d %s", draftRec.Code, draftRec.Body.String())
	}

	// 4. Shared artwork across two ads is retained when one ad is deleted.
	ad1Rec := postAd(http.MethodPost, "/api/admin/ads", `{"id":"ad-1","title":"Ad One","mobile_image_url":"`+imgMobile1+`","kiosk_image_url":"`+imgKiosk1+`","is_active":true}`)
	if ad1Rec.Code != http.StatusOK {
		t.Fatalf("create ad-1 failed: %d %s", ad1Rec.Code, ad1Rec.Body.String())
	}
	// Replace kiosk artwork on ad-1 -> imgKiosk1 has 0 refs -> DELETE_PENDING; imgMobile1 still retained.
	updRec := postAd(http.MethodPut, "/api/admin/ads/ad-1", `{"title":"Ad One Updated","mobile_image_url":"`+imgMobile1+`","kiosk_image_url":"`+imgKiosk2+`","is_active":true}`)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update ad-1 failed: %d %s", updRec.Code, updRec.Body.String())
	}
	_, k1Key, _ := objectstore.ParseAdImageURL(imgKiosk1)
	if art, _ := st.GetArtifact(ctx, k1Key); art == nil || art.State != store.ArtifactStateDeletePending {
		t.Fatalf("replaced unreferenced image should be DELETE_PENDING, got %+v", art)
	}
	_, m1Key, _ := objectstore.ParseAdImageURL(imgMobile1)
	if art, _ := st.GetArtifact(ctx, m1Key); art == nil || art.State != store.ArtifactStateAvailable {
		t.Fatalf("shared image m1 should remain AVAILABLE, got %+v", art)
	}

	// Delete ad-1 -> imgKiosk2 becomes DELETE_PENDING, while imgMobile1 is still retained by ad-draft-1.
	del1 := postAd(http.MethodDelete, "/api/admin/ads/ad-1", "")
	if del1.Code != http.StatusOK {
		t.Fatalf("delete ad-1 failed: %d %s", del1.Code, del1.Body.String())
	}
	_, k2Key, _ := objectstore.ParseAdImageURL(imgKiosk2)
	if art, _ := st.GetArtifact(ctx, k2Key); art == nil || art.State != store.ArtifactStateDeletePending {
		t.Fatalf("deleted ad-1 unique image k2 should be DELETE_PENDING, got %+v", art)
	}
	if art, _ := st.GetArtifact(ctx, m1Key); art == nil || art.State != store.ArtifactStateAvailable {
		t.Fatalf("m1 still referenced by ad-draft-1 should remain AVAILABLE, got %+v", art)
	}

	// Saving an ad referencing DELETE_PENDING image k2 must be rejected (no resurrection).
	resurrectRec := postAd(http.MethodPost, "/api/admin/ads", `{"id":"ad-resurrect","title":"Res","mobile_image_url":"`+imgMobile1+`","kiosk_image_url":"`+imgKiosk2+`","is_active":true}`)
	if resurrectRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting DELETE_PENDING artifact, got %d", resurrectRec.Code)
	}

	// 5. Abandoned-upload grace period: unattached image <1h retained, >=1h marked DELETE_PENDING & deleted.
	abandonedURL := uploadOne(encodeTestPNG(8, 8), "abandoned.png")
	_, abKey, _ := objectstore.ParseAdImageURL(abandonedURL)
	if n, err := st.AuthorizeAbandonedAdImagesCleanup(ctx, time.Now().UTC().Add(30*time.Minute), 100); err != nil || n != 0 {
		t.Fatalf("abandoned cleanup at +30m: n=%d err=%v", n, err)
	}
	// m1 is still referenced by ad-draft-1 even at +2h!
	if n, err := st.AuthorizeAbandonedAdImagesCleanup(ctx, time.Now().UTC().Add(2*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("abandoned cleanup at +2h: n=%d err=%v (want 1)", n, err)
	}
	if art, _ := st.GetArtifact(ctx, abKey); art == nil || art.State != store.ArtifactStateDeletePending {
		t.Fatalf("abandoned image should be DELETE_PENDING, got %+v", art)
	}
	if art, _ := st.GetArtifact(ctx, m1Key); art == nil || art.State != store.ArtifactStateAvailable {
		t.Fatalf("draft-referenced image m1 must stay AVAILABLE at +2h, got %+v", art)
	}
}

func TestD23a_IngressExemptionsFailedUploadDeletionAndReconciliation(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, adminCookies, _ := setupD23aAppServer(t, docsObj, assetsObj)
	mux := app.routes()
	ctx := context.Background()

	// 1. D1 ingress exact exemptions: GET/HEAD /api/ads and /api/ads/images/{32-hex}.{ext} pass without proxy secret.
	ingress := createIngressHandler(mux, "edge-secret", false)
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/api/ads", http.StatusOK},
		{http.MethodHead, "/api/ads", http.StatusOK},
		{http.MethodPost, "/api/ads", http.StatusNotFound},
		{http.MethodGet, "/api/admin/ads", http.StatusNotFound},
		{http.MethodPost, "/api/admin/upload-image", http.StatusNotFound},
		{http.MethodGet, "/api/ads/images/bad-key.png", http.StatusNotFound},
		{http.MethodGet, "/api/ads/images/0123456789abcdef0123456789abcdef.png", http.StatusNotFound}, // passes ingress, 404 from handler
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		ingress.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("ingress %s %s without secret: got %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}

	// 2. Failed upload to assetsObj: upload fails, never acknowledges, and staging is fenced.
	assetsObj.OnPut = func(ctx context.Context, key string, data []byte, contentType string) error {
		return context.DeadlineExceeded
	}
	failRec := uploadMultipartAdImage(t, mux, adminCookies, "image", "fail.png", encodeTestPNG(10, 10))
	if failRec.Code == http.StatusOK {
		t.Fatalf("expected failed storage upload to fail, got 200: %s", failRec.Body.String())
	}
	assetsObj.OnPut = nil

	// 3. Delayed PUT / orphan object in assetsObj + failed deletion retry + non-starvation of docsObj.
	orphanKey := "ads/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"
	assetsObj.PutDirect(orphanKey, encodeTestPNG(4, 4), "image/png")

	// Create a DELETE_PENDING AD_IMAGE whose first Delete fails, then succeeds on retry under a consistent clock.
	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})
	defer st.SetNowFunc(nil)

	delKey := "ads/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.png"
	assetsObj.PutDirect(delKey, encodeTestPNG(4, 4), "image/png")
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: delKey, Kind: store.ArtifactKindAdImage, OwnerID: "b",
		SizeBytes: 64, SHA256Checksum: strings.Repeat("b", 64), OperationID: "op_b",
		LeaseExpiresAt: clockNow.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact(delKey): %v", err)
	}
	if err := st.PublishArtifact(ctx, delKey, store.ArtifactKindAdImage, "b", "op_b", 64, strings.Repeat("b", 64), clockNow); err != nil {
		t.Fatalf("PublishArtifact(delKey): %v", err)
	}
	clockMu.Lock()
	clockNow = clockNow.Add(2 * time.Hour)
	cleanupAt := clockNow
	clockMu.Unlock()
	if n, err := st.AuthorizeAbandonedAdImagesCleanup(ctx, cleanupAt, 10); err != nil || n != 1 {
		t.Fatalf("AuthorizeAbandonedAdImagesCleanup: n=%d err=%v", n, err)
	}
	artBeforeFail, err := st.GetArtifact(ctx, delKey)
	if err != nil || artBeforeFail == nil || artBeforeFail.State != store.ArtifactStateDeletePending {
		t.Fatalf("expected DELETE_PENDING before delete attempt, got %+v (err=%v)", artBeforeFail, err)
	}

	var delInvoked atomic.Bool
	assetsObj.OnDelete = func(ctx context.Context, key string) error {
		if key == delKey {
			delInvoked.Store(true)
			return context.DeadlineExceeded
		}
		return nil
	}
	app.runRetentionAndReconciliationOnce(ctx)
	if !delInvoked.Load() {
		t.Fatal("expected injected deletion failure for delKey to be invoked")
	}
	artAfterFail, err := st.GetArtifact(ctx, delKey)
	if err != nil || artAfterFail == nil || artAfterFail.State != store.ArtifactStateDeletePending {
		t.Fatalf("failed delete must stay DELETE_PENDING for retry, got %+v (err=%v)", artAfterFail, err)
	}
	if !artAfterFail.NextRetryAt.After(artBeforeFail.NextRetryAt) {
		t.Fatalf("expected durable NextRetryAt to advance after failed deletion: before=%v after=%v", artBeforeFail.NextRetryAt, artAfterFail.NextRetryAt)
	}
	// Orphan key should have been reconciled/deleted from assetsObj!
	if _, err := assetsObj.Head(ctx, orphanKey); err == nil {
		t.Fatal("expected orphan object in assetsObj to be deleted by reconciliation")
	}

	// Clear delete error and advance clock past NextRetryAt -> deletion completes.
	assetsObj.OnDelete = nil
	clockMu.Lock()
	clockNow = artAfterFail.NextRetryAt.Add(time.Second)
	clockMu.Unlock()
	app.runRetentionAndReconciliationOnce(ctx)
	if art, err := st.GetArtifact(ctx, delKey); err != nil || art == nil || art.State != store.ArtifactStateDeleted {
		t.Fatalf("retried delete must transition to DELETED, got %+v (err=%v)", art, err)
	}
	if _, err := assetsObj.Head(ctx, delKey); err == nil {
		t.Fatal("expected delKey object to be removed from assetsObj after retry")
	}
}

func TestD23a_ConcurrentSaveVsCleanup(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, adminCookies, _ := setupD23aAppServer(t, docsObj, assetsObj)
	mux := app.routes()
	ctx := context.Background()

	recM := uploadMultipartAdImage(t, mux, adminCookies, "image", "m.png", encodeTestPNG(8, 8))
	recK := uploadMultipartAdImage(t, mux, adminCookies, "image", "k.png", encodeTestPNG(8, 8))
	var mOut, kOut struct {
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &mOut); err != nil {
		t.Fatalf("unmarshal mOut: %v", err)
	}
	if err := json.Unmarshal(recK.Body.Bytes(), &kOut); err != nil {
		t.Fatalf("unmarshal kOut: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var saveErr, cleanupErr error
	go func() {
		defer wg.Done()
		saveErr = st.SaveAd(ctx, contracts.AdItem{
			ID:             "ad-conc",
			Title:          "Concurrent",
			MobileImageURL: mOut.ImageURL,
			KioskImageURL:  kOut.ImageURL,
			IsActive:       true,
		})
	}()
	go func() {
		defer wg.Done()
		_, cleanupErr = st.AuthorizeAbandonedAdImagesCleanup(ctx, time.Now().UTC().Add(2*time.Hour), 100)
	}()
	wg.Wait()

	if cleanupErr != nil {
		t.Fatalf("AuthorizeAbandonedAdImagesCleanup: %v", cleanupErr)
	}

	// Either SaveAd succeeded BEFORE cleanup (so both artifacts stay AVAILABLE) OR cleanup marked them DELETE_PENDING BEFORE SaveAd (so SaveAd failed with ErrAdArtifactInvalid). Never both!
	_, mKey, _ := objectstore.ParseAdImageURL(mOut.ImageURL)
	_, kKey, _ := objectstore.ParseAdImageURL(kOut.ImageURL)
	mArt, err := st.GetArtifact(ctx, mKey)
	if err != nil {
		t.Fatalf("GetArtifact(%s): %v", mKey, err)
	}
	kArt, err := st.GetArtifact(ctx, kKey)
	if err != nil {
		t.Fatalf("GetArtifact(%s): %v", kKey, err)
	}
	if saveErr == nil {
		if mArt == nil || mArt.State != store.ArtifactStateAvailable {
			t.Fatalf("SaveAd succeeded but mArt is not AVAILABLE: %+v", mArt)
		}
		if kArt == nil || kArt.State != store.ArtifactStateAvailable {
			t.Fatalf("SaveAd succeeded but kArt is not AVAILABLE: %+v", kArt)
		}
	} else {
		if !errors.Is(saveErr, store.ErrAdArtifactInvalid) {
			t.Fatalf("unexpected SaveAd error: %v", saveErr)
		}
		if mArt == nil || mArt.State != store.ArtifactStateDeletePending {
			t.Fatalf("SaveAd failed (%v) but mArt is not DELETE_PENDING: %+v", saveErr, mArt)
		}
		if kArt == nil || kArt.State != store.ArtifactStateDeletePending {
			t.Fatalf("SaveAd failed (%v) but kArt is not DELETE_PENDING: %+v", saveErr, kArt)
		}
	}
	_ = io.Discard
}

func TestD23a_LeaseExpiryAmbiguousPublishLatePutSlowBucketsAndExpiredUnattached(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, adminCookies, _ := setupD23aAppServer(t, docsObj, assetsObj)
	mux := app.routes()
	ctx := context.Background()

	// 1. Publication after staging lease expiry is rejected; idempotent re-publish of committed AVAILABLE succeeds.
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return baseNow })
	defer st.SetNowFunc(nil)

	expKey := "ads/11111111111111111111111111111111.png"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: expKey, Kind: store.ArtifactKindAdImage, OwnerID: "11111111111111111111111111111111",
		SizeBytes: 64, SHA256Checksum: strings.Repeat("1", 64), OperationID: "op_exp",
		LeaseExpiresAt: baseNow.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact(expKey): %v", err)
	}
	baseNow = baseNow.Add(6 * time.Minute)
	if err := st.PublishArtifact(ctx, expKey, store.ArtifactKindAdImage, "11111111111111111111111111111111", "op_exp", 64, strings.Repeat("1", 64), baseNow); !errors.Is(err, store.ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict after lease expiry, got %v", err)
	}
	baseNow = baseNow.Add(-6 * time.Minute)

	okKey := "ads/22222222222222222222222222222222.png"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: okKey, Kind: store.ArtifactKindAdImage, OwnerID: "22222222222222222222222222222222",
		SizeBytes: 64, SHA256Checksum: strings.Repeat("2", 64), OperationID: "op_ok",
		LeaseExpiresAt: baseNow.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact(okKey): %v", err)
	}
	if err := st.PublishArtifact(ctx, okKey, store.ArtifactKindAdImage, "22222222222222222222222222222222", "op_ok", 64, strings.Repeat("2", 64), baseNow); err != nil {
		t.Fatalf("PublishArtifact(okKey): %v", err)
	}
	// Ambiguous re-publish of the exact same committed operation succeeds without disturbing AVAILABLE.
	if err := st.PublishArtifact(ctx, okKey, store.ArtifactKindAdImage, "22222222222222222222222222222222", "op_ok", 64, strings.Repeat("2", 64), baseNow); err != nil {
		t.Fatalf("idempotent re-publish failed: %v", err)
	}

	// 2. Failed-upload abandonment with late PUT in assetsObj -> AbortStagingToDeletePending + cleanup deletes object.
	var latePutKey string
	assetsObj.OnPut = func(ctx context.Context, key string, data []byte, contentType string) error {
		latePutKey = key
		assetsObj.PutDirect(key, data, contentType)
		return context.DeadlineExceeded
	}
	failRec := uploadMultipartAdImage(t, mux, adminCookies, "image", "late.png", encodeTestPNG(8, 8))
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on failed/late upload, got %d: %s", failRec.Code, failRec.Body.String())
	}
	assetsObj.OnPut = nil
	if latePutKey == "" {
		t.Fatal("expected latePutKey to be captured")
	}
	artLate, err := st.GetArtifact(ctx, latePutKey)
	if err != nil || artLate == nil || artLate.State != store.ArtifactStateDeletePending {
		t.Fatalf("aborted upload must immediately transition STAGING -> DELETE_PENDING, got %+v (err=%v)", artLate, err)
	}
	app.runRetentionAndReconciliationOnce(ctx)
	if _, err := assetsObj.Head(ctx, latePutKey); err == nil {
		t.Fatal("expected late-PUT aborted object to be deleted by cleanup")
	}
	if artAfter, _ := st.GetArtifact(ctx, latePutKey); artAfter == nil || artAfter.State != store.ArtifactStateDeleted {
		t.Fatalf("expected latePutKey state DELETED after cleanup, got %+v", artAfter)
	}

	// Late PUT arriving AFTER the artifact has already reached DELETED must be removed by reconciliation.
	assetsObj.PutDirect(latePutKey, encodeTestPNG(8, 8), "image/png")
	app.runRetentionAndReconciliationOnce(ctx)
	if _, err := assetsObj.Head(ctx, latePutKey); err == nil {
		t.Fatal("expected late object inserted after DELETED tombstone to be removed by reconciliation")
	}

	// 3. Expired unattached artwork rejected BEFORE cleanup runs, while referenced artwork remains valid indefinitely.
	recM := uploadMultipartAdImage(t, mux, adminCookies, "image", "m.png", encodeTestPNG(8, 8))
	recK := uploadMultipartAdImage(t, mux, adminCookies, "image", "k.png", encodeTestPNG(8, 8))
	recUnattached := uploadMultipartAdImage(t, mux, adminCookies, "image", "unatt.png", encodeTestPNG(8, 8))
	if recM.Code != http.StatusOK || recK.Code != http.StatusOK || recUnattached.Code != http.StatusOK {
		t.Fatalf("uploads failed: m=%d k=%d unatt=%d", recM.Code, recK.Code, recUnattached.Code)
	}
	var mOut, kOut, uOut struct {
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(recM.Body.Bytes(), &mOut); err != nil {
		t.Fatalf("unmarshal mOut: %v", err)
	}
	if err := json.Unmarshal(recK.Body.Bytes(), &kOut); err != nil {
		t.Fatalf("unmarshal kOut: %v", err)
	}
	if err := json.Unmarshal(recUnattached.Body.Bytes(), &uOut); err != nil {
		t.Fatalf("unmarshal uOut: %v", err)
	}

	if err := st.SaveAd(ctx, contracts.AdItem{
		ID: "ad-retained", Title: "Retained Ad",
		MobileImageURL: mOut.ImageURL, KioskImageURL: kOut.ImageURL,
		SortOrder: 1, IsActive: true,
	}); err != nil {
		t.Fatalf("SaveAd(ad-retained): %v", err)
	}

	// Advance clock +2 hours WITHOUT running cleanup.
	baseNow = baseNow.Add(2 * time.Hour)
	// Expired unattached upload uOut must be rejected!
	if err := st.SaveAd(ctx, contracts.AdItem{
		ID: "ad-expired-ref", Title: "Expired Ref",
		MobileImageURL: uOut.ImageURL, KioskImageURL: kOut.ImageURL,
		SortOrder: 2, IsActive: true,
	}); !errors.Is(err, store.ErrAdArtifactInvalid) {
		t.Fatalf("expected ErrAdArtifactInvalid for expired unattached image, got %v", err)
	}
	// Referenced artwork on ad-retained remains valid indefinitely (>2h)!
	if err := st.SaveAd(ctx, contracts.AdItem{
		ID: "ad-retained", Title: "Retained Ad Updated",
		MobileImageURL: mOut.ImageURL, KioskImageURL: kOut.ImageURL,
		SortOrder: 1, IsActive: true,
	}); err != nil {
		t.Fatalf("expected referenced artwork to remain valid after >2h: %v", err)
	}

	// 4. Slow/unavailable storage isolation between documents and assets buckets.
	app.retentionCycleBudget = 160 * time.Millisecond

	docDueKey := "orders/ord_slow_test/job_slow.pdf"
	docsObj.PutDirect(docDueKey, []byte("%PDF-1.4\nslow\n"), "application/pdf")
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: docDueKey, Kind: store.ArtifactKindOrderJobPDF, OwnerID: "ord_slow_test",
		SizeBytes: 14, SHA256Checksum: strings.Repeat("c", 64), OperationID: "op_doc_slow",
		LeaseExpiresAt: baseNow.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact(docDueKey): %v", err)
	}
	if err := st.PublishArtifact(ctx, docDueKey, store.ArtifactKindOrderJobPDF, "ord_slow_test", "op_doc_slow", 14, strings.Repeat("c", 64), baseNow); err != nil {
		t.Fatalf("PublishArtifact(docDueKey): %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE document_artifacts SET state = 'DELETE_PENDING', next_retry_at_ns = ? WHERE object_key = ?;`, baseNow.UnixNano(), docDueKey); err != nil {
		t.Fatalf("mark docDueKey DELETE_PENDING: %v", err)
	}

	// Slow assetsStore must NOT block document cleanup!
	assetsObj.OnDelete = func(ctx context.Context, key string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	app.runRetentionAndReconciliationOnce(ctx)
	if docArt, _ := st.GetArtifact(ctx, docDueKey); docArt == nil || docArt.State != store.ArtifactStateDeleted {
		t.Fatalf("expected docDueKey DELETED despite slow assetsStore, got %+v", docArt)
	}

	// Slow docsStore must NOT block asset cleanup!
	assetsObj.OnDelete = nil
	docsObj.OnList = func(ctx context.Context, prefix string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	app.runRetentionAndReconciliationOnce(ctx)
	_, uKey, _ := objectstore.ParseAdImageURL(uOut.ImageURL)
	if uArt, _ := st.GetArtifact(ctx, uKey); uArt == nil || uArt.State != store.ArtifactStateDeleted {
		t.Fatalf("expected expired unattached asset %s DELETED despite slow docsStore, got %+v", uKey, uArt)
	}
}

func TestD23a_PublishArtifact_LeaseExpiryUnderLockContention(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	_, st, _, _ := setupD23aAppServer(t, docsObj, assetsObj)
	ctx := context.Background()

	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})
	defer st.SetNowFunc(nil)

	key := "ads/33333333333333333333333333333333.png"
	owner := "33333333333333333333333333333333"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: key, Kind: store.ArtifactKindAdImage, OwnerID: owner,
		SizeBytes: 64, SHA256Checksum: strings.Repeat("3", 64), OperationID: "op_contend",
		LeaseExpiresAt: clockNow.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	// Acquire a SQLite write lock so PublishArtifact must wait for database access.
	blockerTx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := blockerTx.ExecContext(ctx, `UPDATE ads SET sort_order = sort_order WHERE 1 = 0;`); err != nil {
		_ = blockerTx.Rollback()
		t.Fatalf("acquire writer lock: %v", err)
	}

	initialNow := clockNow
	pubErrCh := make(chan error, 1)
	go func() {
		pubErrCh <- st.PublishArtifact(ctx, key, store.ArtifactKindAdImage, owner, "op_contend", 64, strings.Repeat("3", 64), initialNow)
	}()

	time.Sleep(40 * time.Millisecond)
	clockMu.Lock()
	clockNow = clockNow.Add(6 * time.Minute)
	clockMu.Unlock()
	if err := blockerTx.Commit(); err != nil {
		t.Fatalf("commit blockerTx: %v", err)
	}

	pubErr := <-pubErrCh
	if !errors.Is(pubErr, store.ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict when lease expires while waiting for DB lock, got %v", pubErr)
	}
	art, err := st.GetArtifact(ctx, key)
	if err != nil || art == nil || art.State != store.ArtifactStateStaging {
		t.Fatalf("expected artifact to remain STAGING after rejected publish, got %+v (err=%v)", art, err)
	}
}

func TestD23a_PublishArtifact_ProductionClockLeaseExpiryUnderLockContention(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	_, st, _, _ := setupD23aAppServer(t, docsObj, assetsObj)
	ctx := context.Background()

	// Do NOT inject a clock (production clock path: s.AuthoritativeNow() -> time.Now().UTC()).
	st.SetNowFunc(nil)
	start := time.Now().UTC()
	key := "ads/55555555555555555555555555555555.png"
	owner := "55555555555555555555555555555555"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: key, Kind: store.ArtifactKindAdImage, OwnerID: owner,
		SizeBytes: 64, SHA256Checksum: strings.Repeat("5", 64), OperationID: "op_prod_clock",
		LeaseExpiresAt: start.Add(80 * time.Millisecond),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	blockerTx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := blockerTx.ExecContext(ctx, `UPDATE ads SET sort_order = sort_order WHERE 1 = 0;`); err != nil {
		_ = blockerTx.Rollback()
		t.Fatalf("acquire writer lock: %v", err)
	}

	pubErrCh := make(chan error, 1)
	go func() {
		// Pass the earlier start timestamp; production PublishArtifact must evaluate AuthoritativeNow() after acquiring lock.
		pubErrCh <- st.PublishArtifact(ctx, key, store.ArtifactKindAdImage, owner, "op_prod_clock", 64, strings.Repeat("5", 64), start)
	}()

	time.Sleep(130 * time.Millisecond)
	if err := blockerTx.Commit(); err != nil {
		t.Fatalf("commit blockerTx: %v", err)
	}

	pubErr := <-pubErrCh
	if !errors.Is(pubErr, store.ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict using production AuthoritativeNow() after lock wait, got %v", pubErr)
	}
}

func TestD23a_AssetCleanupWhenDocumentStoreUnavailable(t *testing.T) {
	docsObj := objectstore.NewFakeStore()
	assetsObj := objectstore.NewFakeStore()
	app, st, _, _ := setupD23aAppServer(t, docsObj, assetsObj)
	// Simulate production-like missing document store while assets store is available.
	app.cfg.devMode = false
	app.objStore = nil
	app.assetsStore = assetsObj

	ctx := context.Background()
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return now })
	defer st.SetNowFunc(nil)

	expKey := "ads/44444444444444444444444444444444.png"
	assetsObj.PutDirect(expKey, encodeTestPNG(4, 4), "image/png")
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: expKey, Kind: store.ArtifactKindAdImage, OwnerID: "44444444444444444444444444444444",
		SizeBytes: 64, SHA256Checksum: strings.Repeat("4", 64), OperationID: "op_exp_ad",
		LeaseExpiresAt: now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	app.runRetentionAndReconciliationOnce(ctx)

	if _, err := assetsObj.Head(ctx, expKey); err == nil {
		t.Fatal("expected expired AD_IMAGE staging object to be deleted even when document store is unavailable")
	}
	art, err := st.GetArtifact(ctx, expKey)
	if err != nil || art == nil || art.State != store.ArtifactStateDeleted {
		t.Fatalf("expected expired AD_IMAGE to be DELETED, got %+v (err=%v)", art, err)
	}
}
