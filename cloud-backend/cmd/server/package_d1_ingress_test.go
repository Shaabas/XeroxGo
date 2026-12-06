package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func TestResolveProxySecret_FailClosedInProduction(t *testing.T) {
	if _, err := resolveProxySecret("", false); err == nil {
		t.Fatal("expected error when XEROXGO_PROXY_SECRET is empty in production mode")
	}
	if _, err := resolveProxySecret("   \t\n ", false); err == nil {
		t.Fatal("expected error when XEROXGO_PROXY_SECRET is whitespace in production mode")
	}

	gotDev, err := resolveProxySecret("", true)
	if err != nil {
		t.Fatalf("unexpected error in dev mode: %v", err)
	}
	if gotDev != "" {
		t.Fatalf("expected empty proxy secret in dev mode, got %q", gotDev)
	}

	gotProd, err := resolveProxySecret("  prod-proxy-secret-123  ", false)
	if err != nil {
		t.Fatalf("unexpected error with valid proxy secret: %v", err)
	}
	if gotProd != "prod-proxy-secret-123" {
		t.Fatalf("expected trimmed proxy secret, got %q", gotProd)
	}
}

func TestCreateIngressHandler_ProxySecretEnforcement(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := createIngressHandler(mux, "trusted-edge-secret", false)

	// Protected routes require exact X-XeroxGo-Proxy-Secret
	protectedPaths := []string{
		"/api/staff/me",
		"/api/admin/kiosks",
		"/api/attendant/status",
		"/api/orders",
		"/pay/checkout",
	}
	for _, path := range protectedPaths {
		reqNoHdr := httptest.NewRequest(http.MethodGet, path, nil)
		recNoHdr := httptest.NewRecorder()
		handler.ServeHTTP(recNoHdr, reqNoHdr)
		if recNoHdr.Code != http.StatusNotFound {
			t.Errorf("GET %s without proxy header: got %d, want 404", path, recNoHdr.Code)
		}

		reqBadHdr := httptest.NewRequest(http.MethodGet, path, nil)
		reqBadHdr.Header.Set("X-XeroxGo-Proxy-Secret", "wrong-secret")
		recBadHdr := httptest.NewRecorder()
		handler.ServeHTTP(recBadHdr, reqBadHdr)
		if recBadHdr.Code != http.StatusNotFound {
			t.Errorf("GET %s with wrong proxy header: got %d, want 404", path, recBadHdr.Code)
		}

		reqGoodHdr := httptest.NewRequest(http.MethodGet, path, nil)
		reqGoodHdr.Header.Set("X-XeroxGo-Proxy-Secret", "trusted-edge-secret")
		recGoodHdr := httptest.NewRecorder()
		handler.ServeHTTP(recGoodHdr, reqGoodHdr)
		if recGoodHdr.Code != http.StatusOK {
			t.Errorf("GET %s with valid proxy header: got %d, want 200", path, recGoodHdr.Code)
		}
	}

	// Direct Pi routes, WebSocket, healthz, and authenticated kiosk PDF download routes remain exempt
	exemptPaths := []string{
		"/healthz",
		"/ws",
		"/api/k/kiosk-1/orders/ord-123/jobs/job-456/pdf",
		"/api/k/kiosk-1/orders/lookup",
		"/api/k/kiosk-1/pin/lookup",
		"/api/k/kiosk-1/orders/ord-1/claim",
		"/api/k/kiosk-1/orders/ord-1/confirm",
		"/api/k/kiosk-1/orders/ord-1/release",
		"/api/k/kiosk-1/sessions/sess-1",
		"/api/k/kiosk-1/sessions/sess-1/initiate-payment",
		"/api/k/kiosk-1/sessions/sess-1/cancel",
		"/api/k/kiosk-1/sessions/sess-1/cancel-session",
	}
	for _, path := range exemptPaths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("exempt GET %s without proxy header: got %d, want 200", path, rec.Code)
		}
	}

	// Malformed and non-exempt paths must NOT bypass proxy enforcement
	blockedPaths := []string{
		"/api/orders/ord-123/pdf",
		"/api/orders/ord-123/jobs/job-456/pdf",
		"/api/orders/ord-123/recovery-pin",
		"/api/k/kiosk-1/orders/ord-1/recovery-pin",
		"/api/k/kiosk-1/upload",
		"/api/k/kiosk-1/refill",
		"/api/k/kiosk-1/availability",
		"/api/k/kiosk-1/sessions/sess-1/../../upload",
		"/api/k//orders/lookup",
		"/api/k/kiosk-1/sessions/sess-1/extra",
		"/api/orders/ord-123/jobs/job-456/extra/pdf",
		"/api/orders//pdf",
		"/api/k/kiosk-1/foo/sessions/sess-1",
	}
	for _, path := range blockedPaths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("non-exempt/malformed GET %s without proxy header: got %d, want 404", path, rec.Code)
		}
	}

	// Fail closed if handler is ever constructed with empty proxySecret in non-dev mode
	misconfigured := createIngressHandler(mux, "", false)
	req := httptest.NewRequest(http.MethodGet, "/api/staff/me", nil)
	rec := httptest.NewRecorder()
	misconfigured.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("misconfigured empty proxySecret in prod mode: got %d, want 404", rec.Code)
	}
}

func TestStaffAuth_SameOriginAndSecureCookiesPreserved(t *testing.T) {
	app := &appServer{
		cfg: &serverConfig{
			proxySecret: "trusted-edge-secret",
		},
	}

	reqSame := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
	reqSame.Host = "xeroxgo.vercel.app"
	reqSame.Header.Set("X-Forwarded-Proto", "https")
	if !app.isSameOriginURL("https://xeroxgo.vercel.app", reqSame) {
		t.Fatal("expected matching Origin and Host to pass same-origin check")
	}
	if app.isSameOriginURL("https://evil.example.com", reqSame) {
		t.Fatal("expected mismatched Origin to fail same-origin check")
	}
	if !app.isSecureCookieRequest(reqSame) {
		t.Fatal("expected X-Forwarded-Proto=https to require Secure cookie")
	}

	reqTLS := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	if !app.isSecureCookieRequest(reqTLS) {
		t.Fatal("expected TLS request to require Secure cookie")
	}

	reqPlain := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/staff/login", nil)
	reqPlain.Host = "localhost:8080"
	if !app.isSecureCookieRequest(reqPlain) {
		t.Fatal("expected production mode (!devMode) to always require Secure cookie")
	}

	devApp := &appServer{
		cfg: &serverConfig{
			devMode:     true,
			proxySecret: "trusted-edge-secret",
		},
	}
	if devApp.isSecureCookieRequest(reqPlain) {
		t.Fatal("expected plain HTTP localhost request in devMode not to set Secure cookie")
	}
	reqTrustedHTTPS := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
	reqTrustedHTTPS.Header.Set("X-XeroxGo-Proxy-Secret", "trusted-edge-secret")
	reqTrustedHTTPS.Header.Set("X-Forwarded-Proto", "https")
	if !devApp.isSecureCookieRequest(reqTrustedHTTPS) {
		t.Fatal("expected trusted ingress X-Forwarded-Proto=https in devMode to set Secure cookie")
	}
}

func TestGetClientIP_IgnoresSpoofedForwardedHeaders(t *testing.T) {
	app := &appServer{
		cfg: &serverConfig{
			proxySecret: "trusted-edge-secret",
		},
		loginLimiter: newLoginRateLimiter(),
	}

	req := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
	req.RemoteAddr = "198.51.100.42:54321"
	req.Header.Set("X-XeroxGo-Proxy-Secret", "trusted-edge-secret")
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	req.Header.Set("X-Real-IP", "203.0.113.10")

	if got := app.getClientIP(req); got != "198.51.100.42" {
		t.Fatalf("getClientIP() = %q, want direct peer IP 198.51.100.42 (must not trust spoofable forwarded headers)", got)
	}

	// Rotating X-Forwarded-For / X-Real-IP across different usernames must not bypass per-IP login rate limiting
	for i := 0; i < maxIPAttempts; i++ {
		r := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
		r.RemoteAddr = "198.51.100.42:54321"
		r.Header.Set("X-XeroxGo-Proxy-Secret", "trusted-edge-secret")
		r.Header.Set("X-Forwarded-For", "203.0.113."+string(rune('1'+(i%9))))
		r.Header.Set("X-Real-IP", "203.0.113."+string(rune('1'+(i%9))))
		ip := app.getClientIP(r)
		if !app.loginLimiter.admit(ip, "user-"+string(rune('a'+i))) {
			t.Fatalf("unexpected block before IP limit at attempt %d", i)
		}
	}

	rBlocked := httptest.NewRequest(http.MethodPost, "https://xeroxgo.vercel.app/api/staff/login", nil)
	rBlocked.RemoteAddr = "198.51.100.42:54321"
	rBlocked.Header.Set("X-XeroxGo-Proxy-Secret", "trusted-edge-secret")
	rBlocked.Header.Set("X-Forwarded-For", "203.0.113.250")
	rBlocked.Header.Set("X-Real-IP", "203.0.113.251")
	if app.loginLimiter.admit(app.getClientIP(rBlocked), "fresh-user") {
		t.Fatal("expected loginLimiter to block after maxIPAttempts even when X-Forwarded-For/X-Real-IP are rotated")
	}
}

func TestResolvePublicURL_Validation(t *testing.T) {
	invalidProd := []string{
		"",
		"   ",
		"http://xeroxgo.vercel.app",
		"https://",
		"https://user:pass@xeroxgo.vercel.app",
		"https://xeroxgo.vercel.app?foo=bar",
		"https://xeroxgo.vercel.app#frag",
		"https://xeroxgo.vercel.app/subpath",
		"xeroxgo.vercel.app",
	}
	for _, raw := range invalidProd {
		if _, err := resolvePublicURL(raw, false); err == nil {
			t.Errorf("expected resolvePublicURL(%q, false) to fail in production mode", raw)
		}
	}

	got, err := resolvePublicURL("https://xeroxgo.vercel.app/", false)
	if err != nil {
		t.Fatalf("unexpected error for valid production public URL: %v", err)
	}
	if got != "https://xeroxgo.vercel.app" {
		t.Fatalf("resolvePublicURL() = %q, want https://xeroxgo.vercel.app", got)
	}

	// Dev mode allows empty XEROXGO_PUBLIC_URL
	gotDev, err := resolvePublicURL("", true)
	if err != nil || gotDev != "" {
		t.Fatalf("resolvePublicURL(\"\", true) = (%q, %v), want (\"\", nil)", gotDev, err)
	}
}

func TestRealRouter_ProductionIngressEndToEnd(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "d1-e2e.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	kioskID := "kiosk-d1-e2e"
	orderID := "ord_d1_e2e_01"
	pin := "4829"
	kioskSecret := "d1-test-kiosk-secret-32-bytes-ok"
	proxySecret := "d1-test-proxy-secret-32-bytes-ok"

	jobsDir := filepath.Join(tmpDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatalf("mkdir jobsDir: %v", err)
	}
	pdfBytes := []byte("%PDF-1.4\n%test\n")
	pdfSum := sha256.Sum256(pdfBytes)
	pdfChecksum := hex.EncodeToString(pdfSum[:])
	ordHash := sha256.Sum256([]byte(orderID))
	pdfPath := filepath.Join(jobsDir, hex.EncodeToString(ordHash[:])+".pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0600); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	ord := store.Order{
		OrderID:      orderID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   500,
		PINExpiresAt: time.Now().UTC().Add(15 * time.Minute),
		ClaimToken:   "rec_d1_claim_token",
		Command: contracts.PrintJobCommand{
			JobID:          "job_d1_01",
			KioskID:        kioskID,
			DownloadURL:    "https://xeroxgo.vercel.app/api/orders/" + orderID + "/jobs/job_d1_01/pdf",
			SHA256Checksum: pdfChecksum,
			TotalPages:     1,
			TotalSheets:    1,
			Copies:         1,
			Duplex:         contracts.DuplexSimplex,
			StartFromPage:  1,
			DisplayCode:    pin,
		},
	}
	fakeObj := objectstore.NewFakeStore()
	objKey, _ := objectstore.OrderJobObjectKey(orderID, "job_d1_01")
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:      objKey,
		Kind:           store.ArtifactKindOrderJobPDF,
		OwnerID:        orderID,
		SizeBytes:      int64(len(pdfBytes)),
		SHA256Checksum: pdfChecksum,
		OperationID:    "op_d1_seed",
	}); err != nil {
		t.Fatalf("stage artifact: %v", err)
	}
	if err := fakeObj.Put(ctx, objKey, bytes.NewReader(pdfBytes), int64(len(pdfBytes)), "application/pdf"); err != nil {
		t.Fatalf("put artifact: %v", err)
	}
	if err := st.CreateOrderWithArtifacts(ctx, ord, -1, "op_d1_seed", map[string]string{"job_d1_01": objKey}); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	hub := ws.NewHub(st)
	hub.SetKioskSecret([]byte(kioskSecret))

	app := &appServer{
		cfg: &serverConfig{
			jobsDir:     jobsDir,
			devMode:     false,
			kioskSecret: []byte(kioskSecret),
			proxySecret: proxySecret,
			publicURL:   "https://xeroxgo.vercel.app",
		},
		db:           st,
		hub:          hub,
		objStore:     fakeObj,
		pinLimiter:   NewPINRateLimiter(st, 5, 2*time.Minute, 2*time.Minute),
		loginLimiter: newLoginRateLimiter(),
	}
	hub.SetProductPolicy(app.policy())

	handler := createIngressHandler(app.routes(), proxySecret, false)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	// Connect kiosk over /ws without X-XeroxGo-Proxy-Secret and establish healthy telemetry
	wsURL, _ := url.Parse(ts.URL)
	wsURL.Scheme = "ws"
	wsURL.Path = "/ws"
	wsURL.RawQuery = "kiosk_id=" + url.QueryEscape(kioskID)
	wsConn, _, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + kioskSecret}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial /ws failed: %v", err)
	}
	defer wsConn.CloseNow()
	sendTestHealthyStatus(ctx, t, hub, wsConn, kioskID)

	// 1. Direct Pi PIN lookup without X-XeroxGo-Proxy-Secret works
	lookupBody, _ := json.Marshal(map[string]string{"pin": pin})
	lookupReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/lookup", ts.URL, kioskID), bytes.NewReader(lookupBody))
	lookupReq.Header.Set("Authorization", "Bearer "+kioskSecret)
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupResp, err := http.DefaultClient.Do(lookupReq)
	if err != nil {
		t.Fatalf("PIN lookup request failed: %v", err)
	}
	lookupResp.Body.Close()
	if lookupResp.StatusCode != http.StatusOK {
		t.Fatalf("direct Pi PIN lookup status = %d, want 200", lookupResp.StatusCode)
	}

	// 2. Direct Pi claim without X-XeroxGo-Proxy-Secret works
	claimReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", ts.URL, kioskID, orderID), nil)
	claimReq.Header.Set("Authorization", "Bearer "+kioskSecret)
	claimResp, err := http.DefaultClient.Do(claimReq)
	if err != nil {
		t.Fatalf("claim request failed: %v", err)
	}
	var claimData map[string]interface{}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimData)
	claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("direct Pi claim status = %d, want 200", claimResp.StatusCode)
	}
	sessID, _ := claimData["session_id"].(string)
	if sessID == "" {
		t.Fatalf("expected non-empty session_id from claim, got %v", claimData)
	}

	// 3. Direct Pi initiate-payment generates Vercel-origin checkout_url even when Host is Render
	initReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/sessions/%s/initiate-payment", ts.URL, kioskID, sessID), nil)
	initReq.Host = "xeroxgo-cloud.onrender.com"
	initReq.Header.Set("Authorization", "Bearer "+kioskSecret)
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initiate-payment request failed: %v", err)
	}
	var initData map[string]interface{}
	_ = json.NewDecoder(initResp.Body).Decode(&initData)
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("direct Pi initiate-payment status = %d, want 200", initResp.StatusCode)
	}
	checkoutURL, _ := initData["qr_payload"].(string)
	if !strings.HasPrefix(checkoutURL, "https://xeroxgo.vercel.app/pay/dmo_") {
		t.Fatalf("qr_payload = %q, want prefix https://xeroxgo.vercel.app/pay/dmo_", checkoutURL)
	}
	token := strings.TrimPrefix(checkoutURL, "https://xeroxgo.vercel.app/pay/")

	// 4. Direct Render /pay/{token} GET & POST without X-XeroxGo-Proxy-Secret are rejected (404)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		directPayReq, _ := http.NewRequest(method, ts.URL+"/pay/"+token, nil)
		directPayResp, err := http.DefaultClient.Do(directPayReq)
		if err != nil {
			t.Fatalf("direct pay %s failed: %v", method, err)
		}
		directPayResp.Body.Close()
		if directPayResp.StatusCode != http.StatusNotFound {
			t.Fatalf("direct %s /pay/%s without proxy secret: got %d, want 404", method, token, directPayResp.StatusCode)
		}
	}

	// 5. Proxied GET /pay/{token} and idempotent POST /pay/{token} succeed with X-XeroxGo-Proxy-Secret
	proxiedGet, _ := http.NewRequest(http.MethodGet, ts.URL+"/pay/"+token, nil)
	proxiedGet.Header.Set("X-XeroxGo-Proxy-Secret", proxySecret)
	proxiedGetResp, err := http.DefaultClient.Do(proxiedGet)
	if err != nil {
		t.Fatalf("proxied GET /pay failed: %v", err)
	}
	proxiedGetResp.Body.Close()
	if proxiedGetResp.StatusCode != http.StatusOK {
		t.Fatalf("proxied GET /pay status = %d, want 200", proxiedGetResp.StatusCode)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		proxiedPost, _ := http.NewRequest(http.MethodPost, ts.URL+"/pay/"+token, nil)
		proxiedPost.Header.Set("X-XeroxGo-Proxy-Secret", proxySecret)
		proxiedPostResp, err := http.DefaultClient.Do(proxiedPost)
		if err != nil {
			t.Fatalf("proxied POST /pay attempt %d failed: %v", attempt, err)
		}
		proxiedPostResp.Body.Close()
		if proxiedPostResp.StatusCode != http.StatusOK {
			t.Fatalf("proxied POST /pay attempt %d status = %d, want 200", attempt, proxiedPostResp.StatusCode)
		}
	}
	paidOrd, err := st.GetOrder(ctx, orderID)
	if err != nil || paidOrd == nil {
		t.Fatalf("GetOrder after demo pay failed: %v", err)
	}
	if paidOrd.Status == contracts.JobStatusPendingPayment {
		t.Fatalf("expected order to transition out of PENDING_PAYMENT after proxied POST /pay, got %s", paidOrd.Status)
	}

	// 6. Authenticated kiosk per-job PDF download works without X-XeroxGo-Proxy-Secret
	authDLPath := fmt.Sprintf("/api/k/%s/orders/%s/jobs/job_d1_01/pdf", kioskID, orderID)
	pdfReq, _ := http.NewRequest(http.MethodGet, ts.URL+authDLPath, nil)
	pdfReq.Header.Set("Authorization", "Bearer "+kioskSecret)
	pdfResp, err := http.DefaultClient.Do(pdfReq)
	if err != nil {
		t.Fatalf("authenticated PDF download failed: %v", err)
	}
	pdfResp.Body.Close()
	if pdfResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated PDF download status = %d, want 200", pdfResp.StatusCode)
	}

	// 7. Malformed paths without X-XeroxGo-Proxy-Secret are rejected (404)
	malformed := []string{
		fmt.Sprintf("/api/k/%s/sessions/%s/../../upload", kioskID, sessID),
		"/api/k//orders/lookup",
		fmt.Sprintf("/api/k/%s/sessions/%s/extra", kioskID, sessID),
		fmt.Sprintf("/api/orders/%s/jobs/job_d1_01/extra/pdf", orderID),
	}
	for _, p := range malformed {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("malformed GET %s failed: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("malformed GET %s without proxy secret: got %d, want 404", p, resp.StatusCode)
		}
	}
}
