package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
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

	// Direct Pi routes, WebSocket, healthz, and signed PDF download routes remain exempt
	exemptPaths := []string{
		"/healthz",
		"/ws",
		"/api/orders/ord-123/pdf",
		"/api/orders/ord-123/recovery-pin",
		"/api/k/kiosk-1/orders/lookup",
		"/api/k/kiosk-1/pin/lookup",
		"/api/k/kiosk-1/claim",
		"/api/k/kiosk-1/confirm",
		"/api/k/kiosk-1/release",
		"/api/k/kiosk-1/recovery-pin",
		"/api/k/kiosk-1/sessions/sess-1",
	}
	for _, path := range exemptPaths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("exempt GET %s without proxy header: got %d, want 200", path, rec.Code)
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
