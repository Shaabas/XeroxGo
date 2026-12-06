package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
)

func setupStaffAuthTestServer(t *testing.T, devMode bool, proxySecret string) (*appServer, *http.ServeMux) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "staff_http_test.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.BootstrapStaffAdmin(context.Background(), "admin", "AdminStrongPass123!"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := s.CreateStaffUser(context.Background(), "attendant", "AttendantStrongPass123!", store.StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}
	if err := s.SetDetailedPricing(context.Background(), 300, 500, 800, 1000, false); err != nil {
		t.Fatalf("SetDetailedPricing: %v", err)
	}

	cfg := &serverConfig{
		addr:           "127.0.0.1:0",
		dbPath:         dbPath,
		jobsDir:        tmpDir,
		devMode:        devMode,
		proxySecret:    proxySecret,
	}

	app := &appServer{
		cfg:          cfg,
		db:           s,
		hub:          ws.NewHub(s),
		loginLimiter: newLoginRateLimiter(),
	}

	return app, app.routes()
}

func doJSONReq(mux http.Handler, method, target string, body interface{}, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Host = "admin.xeroxgo.test"
	req.RemoteAddr = "198.51.100.10:12345"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if isStateChangingMethod(method) {
		req.Header.Set("Origin", "http://admin.xeroxgo.test")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func loginAndGetCookie(t *testing.T, mux http.Handler, username, password string) *http.Cookie {
	t.Helper()
	rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": username,
		"password": password,
	}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed for %s: status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == staffSessionCookieName {
			return c
		}
	}
	t.Fatalf("expected %s cookie on login", staffSessionCookieName)
	return nil
}

func TestStaffAuthHTTP_CookieFlagsNoTokenInJSONAndNoCache(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, false, "")

	// 1. Invalid credentials -> 401
	badRec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "wrongpassword123",
	}, nil, nil)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", badRec.Code)
	}

	// 2. Valid credentials -> 200, Secure+HttpOnly+SameSite=Strict cookie, no token in JSON, no-cache headers
	rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid login, got %d: %s", rec.Code, rec.Body.String())
	}

	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store Cache-Control header, got %q", cc)
	}

	var loginBody map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginBody); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if _, hasToken := loginBody["token"]; hasToken {
		t.Fatalf("login JSON must NOT expose session token")
	}

	var sessionCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == staffSessionCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatalf("missing %s cookie", staffSessionCookieName)
	}
	if !sessionCookie.HttpOnly {
		t.Fatalf("cookie must be HttpOnly")
	}
	if !sessionCookie.Secure {
		t.Fatalf("cookie must be Secure in production mode")
	}
	if sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie must be SameSite=Strict, got %v", sessionCookie.SameSite)
	}
	if sessionCookie.Path != "/" {
		t.Fatalf("cookie path must be /, got %q", sessionCookie.Path)
	}
	if ttl := time.Until(sessionCookie.Expires); ttl < 23*time.Hour || ttl > 25*time.Hour {
		t.Fatalf("expected ~24h cookie expiration, got %v", ttl)
	}

	// 3. GET /api/staff/me -> 200 with no-cache
	meRec := doJSONReq(mux, http.MethodGet, "/api/staff/me", nil, sessionCookie, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/staff/me, got %d", meRec.Code)
	}
	if cc := meRec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected no-store on /api/staff/me, got %q", cc)
	}

	// 4. Logout revokes session
	outRec := doJSONReq(mux, http.MethodPost, "/api/staff/logout", nil, sessionCookie, nil)
	if outRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for logout, got %d", outRec.Code)
	}
	afterLogout := doJSONReq(mux, http.MethodGet, "/api/staff/me", nil, sessionCookie, nil)
	if afterLogout.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", afterLogout.Code)
	}
}

func TestStaffAuthHTTP_OriginValidationAndRateLimitProxyTrust(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, true, "super-proxy-secret")

	// Cross-origin login must be rejected with 403
	evilRec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, map[string]string{
		"Origin": "https://evil.example",
	})
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", evilRec.Code)
	}

	// Sec-Fetch-Site: cross-site must be rejected with 403
	sfsRec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, map[string]string{
		"Sec-Fetch-Site": "cross-site",
	})
	if sfsRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", sfsRec.Code)
	}

	// Spoofed X-Forwarded-For without trusted proxy secret must NOT bypass rate limit
	for i := 0; i < 5; i++ {
		rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
			"username": "admin",
			"password": "wrongpassword123",
		}, nil, map[string]string{
			"X-Forwarded-For": "203.0.113." + string(rune('1'+i)),
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	limitedRec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, map[string]string{
		"X-Forwarded-For": "203.0.113.99",
	})
	if limitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 rate limit even with spoofed X-Forwarded-For, got %d", limitedRec.Code)
	}
}

func TestStaffAuthHTTP_RoleEnforcementAcrossAllAdminRoutes(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, true, "")
	attCookie := loginAndGetCookie(t, mux, "attendant", "AttendantStrongPass123!")

	adminEndpoints := []struct {
		method string
		path   string
		body   interface{}
	}{
		{http.MethodGet, "/api/admin/staff", nil},
		{http.MethodPost, "/api/admin/staff", map[string]string{"username": "x", "password": "ValidPassword123!", "role": "ATTENDANT"}},
		{http.MethodPut, "/api/admin/staff/attendant/status", map[string]bool{"enabled": false}},
		{http.MethodPost, "/api/admin/staff/attendant/reset-password", map[string]string{"new_password": "ValidPassword123!"}},
		{http.MethodPut, "/api/admin/staff/attendant/kiosks", map[string]interface{}{"kiosk_ids": []string{}}},
		{http.MethodGet, "/api/admin/kiosks", nil},
		{http.MethodPost, "/api/admin/kiosks", map[string]string{"kiosk_id": "k1", "display_name": "K1"}},
		{http.MethodPut, "/api/admin/kiosks/k1", map[string]string{"display_name": "K1"}},
		{http.MethodGet, "/api/admin/pricing", nil},
		{http.MethodPut, "/api/admin/pricing", map[string]int{"bw_simplex_price_paise": 300}},
		{http.MethodGet, "/api/admin/analytics", nil},
		{http.MethodGet, "/api/admin/orders", nil},
		{http.MethodGet, "/api/admin/orders/export", nil},
		{http.MethodGet, "/api/admin/ads", nil},
		{http.MethodPost, "/api/admin/upload-image", nil},
	}

	for _, ep := range adminEndpoints {
		// Unauthenticated -> 401
		unauthRec := doJSONReq(mux, ep.method, ep.path, ep.body, nil, nil)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauth: expected 401, got %d", ep.method, ep.path, unauthRec.Code)
		}

		// Attendant -> 403 Forbidden
		attRec := doJSONReq(mux, ep.method, ep.path, ep.body, attCookie, nil)
		if attRec.Code != http.StatusForbidden {
			t.Errorf("%s %s as ATTENDANT: expected 403, got %d (%s)", ep.method, ep.path, attRec.Code, attRec.Body.String())
		}
	}
}

func TestStaffAuthHTTP_AdminOperationsAndExistingEndpoints(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, true, "")
	adminCookie := loginAndGetCookie(t, mux, "admin", "AdminStrongPass123!")
	attCookie := loginAndGetCookie(t, mux, "attendant", "AttendantStrongPass123!")

	// 1. Register kiosk and update metadata
	createKiosk := doJSONReq(mux, http.MethodPost, "/api/admin/kiosks", map[string]interface{}{
		"kiosk_id":     "kiosk-lib-1",
		"display_name": "Library 1",
		"location":     "Floor 1",
	}, adminCookie, nil)
	if createKiosk.Code != http.StatusCreated {
		t.Fatalf("create kiosk: expected 201, got %d: %s", createKiosk.Code, createKiosk.Body.String())
	}

	updateKiosk := doJSONReq(mux, http.MethodPut, "/api/admin/kiosks/kiosk-lib-1", map[string]interface{}{
		"display_name": "Library Main",
		"location":     "Atrium",
		"enabled":      true,
	}, adminCookie, nil)
	if updateKiosk.Code != http.StatusOK {
		t.Fatalf("update kiosk: expected 200, got %d: %s", updateKiosk.Code, updateKiosk.Body.String())
	}

	// 2. Assign kiosk to attendant & verify /api/staff/me reflects DB assignment
	assignRec := doJSONReq(mux, http.MethodPut, "/api/admin/staff/attendant/kiosks", map[string]interface{}{
		"kiosk_ids": []string{"kiosk-lib-1"},
	}, adminCookie, nil)
	if assignRec.Code != http.StatusOK {
		t.Fatalf("assign kiosks: expected 200, got %d: %s", assignRec.Code, assignRec.Body.String())
	}

	meAtt := doJSONReq(mux, http.MethodGet, "/api/staff/me", nil, attCookie, nil)
	if meAtt.Code != http.StatusOK || !strings.Contains(meAtt.Body.String(), "kiosk-lib-1") {
		t.Fatalf("expected attendant /api/staff/me to include kiosk-lib-1, got %d: %s", meAtt.Code, meAtt.Body.String())
	}

	// Remove assignment
	delAssign := doJSONReq(mux, http.MethodDelete, "/api/admin/staff/attendant/kiosks/kiosk-lib-1", nil, adminCookie, nil)
	if delAssign.Code != http.StatusOK {
		t.Fatalf("unassign kiosk: expected 200, got %d", delAssign.Code)
	}

	// 3. Admin password reset invalidates attendant's existing session
	resetRec := doJSONReq(mux, http.MethodPost, "/api/admin/staff/attendant/reset-password", map[string]string{
		"new_password": "ResetAttendantPass123!",
	}, adminCookie, nil)
	if resetRec.Code != http.StatusOK {
		t.Fatalf("reset password: expected 200, got %d", resetRec.Code)
	}
	meAfterReset := doJSONReq(mux, http.MethodGet, "/api/staff/me", nil, attCookie, nil)
	if meAfterReset.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for attendant session after password reset, got %d", meAfterReset.Code)
	}

	// 4. Final enabled admin protection
	disableFinal := doJSONReq(mux, http.MethodPut, "/api/admin/staff/admin/status", map[string]bool{
		"enabled": false,
	}, adminCookie, nil)
	if disableFinal.Code != http.StatusConflict {
		t.Fatalf("expected 409 when disabling final enabled admin, got %d", disableFinal.Code)
	}

	// 5. Existing admin analytics, orders, ads, and pricing still succeed for ADMIN
	for _, ep := range []string{"/api/admin/analytics", "/api/admin/orders", "/api/admin/ads", "/api/admin/pricing"} {
		rec := doJSONReq(mux, http.MethodGet, ep, nil, adminCookie, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s as ADMIN: expected 200, got %d: %s", ep, rec.Code, rec.Body.String())
		}
	}
}

func TestStaffAuthHTTP_ConcurrentRateLimitAndBoundedAccounting(t *testing.T) {
	app, mux := setupStaffAuthTestServer(t, true, "")

	// 1. Concurrent login requests from same IP must not bypass maxIPAttempts (5)
	const totalConcurrent = 15
	var wg sync.WaitGroup
	codes := make(chan int, totalConcurrent)

	for i := 0; i < totalConcurrent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
				"username": fmt.Sprintf("user-%d", idx),
				"password": "wrongpassword123",
			}, nil, nil)
			codes <- rec.Code
		}(i)
	}
	wg.Wait()
	close(codes)

	var unauthCount, limitedCount int
	for c := range codes {
		switch c {
		case http.StatusUnauthorized:
			unauthCount++
		case http.StatusTooManyRequests:
			limitedCount++
		default:
			t.Fatalf("unexpected status code: %d", c)
		}
	}
	if unauthCount != maxIPAttempts {
		t.Fatalf("expected exactly %d admitted attempts before rate limit, got %d", maxIPAttempts, unauthCount)
	}
	if limitedCount != totalConcurrent-maxIPAttempts {
		t.Fatalf("expected %d rate-limited responses, got %d", totalConcurrent-maxIPAttempts, limitedCount)
	}

	// 2. Bounded accounting: filling maxRateLimitKeys with blocked IPs must not evict active blocked entries
	lim := newLoginRateLimiter()
	for i := 0; i < maxRateLimitKeys; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", i/256, i%256)
		for a := 0; a < maxIPAttempts; a++ {
			if !lim.admit(ip, "") {
				t.Fatalf("expected ip %s attempt %d to be admitted", ip, a)
			}
		}
	}
	// New IP beyond capacity must fail closed when all tracked keys are actively blocked
	if lim.admit("203.0.113.250", "") {
		t.Fatalf("expected new IP to be rejected when all %d keys are actively blocked", maxRateLimitKeys)
	}
	// Existing blocked IP must still be blocked (not evicted)
	if lim.admit("198.51.0.0", "") {
		t.Fatalf("expected existing blocked IP 198.51.0.0 to remain blocked")
	}
	_ = app
}

func TestStaffAuthHTTP_LogoutRevocationFailure(t *testing.T) {
	app, mux := setupStaffAuthTestServer(t, true, "")
	cookie := loginAndGetCookie(t, mux, "admin", "AdminStrongPass123!")

	// Force DB failure on session revocation
	_ = app.db.Close()

	rec := doJSONReq(mux, http.MethodPost, "/api/staff/logout", nil, cookie, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when session revocation fails on logout, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("logout must not report ok:true when revocation failed")
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == staffSessionCookieName && c.MaxAge < 0 {
			t.Fatalf("logout must retain session cookie for retry when durable revocation fails")
		}
	}
}

func TestStaffAuthHTTP_LogoutRetryAfterRecoverableFailureRevokesToken(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, true, "")
	cookie := loginAndGetCookie(t, mux, "admin", "AdminStrongPass123!")

	// 1. Recoverable failure (canceled request context) -> 500, session cookie NOT cleared, session still valid
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	failReq := httptest.NewRequest(http.MethodPost, "/api/staff/logout", nil).WithContext(canceledCtx)
	failReq.Header.Set("Origin", "http://example.com")
	failReq.AddCookie(cookie)
	failRec := httptest.NewRecorder()
	mux.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on canceled logout, got %d: %s", failRec.Code, failRec.Body.String())
	}
	for _, c := range failRec.Result().Cookies() {
		if c.Name == staffSessionCookieName && c.MaxAge < 0 {
			t.Fatalf("must not clear cookie on recoverable logout failure")
		}
	}

	// 2. Retry with healthy context -> 200 and original token is durably revoked
	retryRec := doJSONReq(mux, http.MethodPost, "/api/staff/logout", nil, cookie, nil)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on logout retry, got %d: %s", retryRec.Code, retryRec.Body.String())
	}
	afterMe := doJSONReq(mux, http.MethodGet, "/api/staff/me", nil, cookie, nil)
	if afterMe.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after durable logout retry, got %d", afterMe.Code)
	}
}

func TestStaffAuthHTTP_MissingAndInvalidOriginEvidence(t *testing.T) {
	_, mux := setupStaffAuthTestServer(t, false, "")

	// 1. Missing Origin and Referer on POST /api/staff/login -> 403
	req := httptest.NewRequest(http.MethodPost, "/api/staff/login", bytes.NewReader([]byte(`{"username":"admin","password":"AdminStrongPass123!"}`)))
	req.Host = "admin.xeroxgo.test"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing Origin/Referer, got %d", rec.Code)
	}

	// 2. Invalid Referer when Origin is absent -> 403
	reqRef := httptest.NewRequest(http.MethodPost, "/api/staff/login", bytes.NewReader([]byte(`{"username":"admin","password":"AdminStrongPass123!"}`)))
	reqRef.Host = "admin.xeroxgo.test"
	reqRef.Header.Set("Content-Type", "application/json")
	reqRef.Header.Set("Referer", "https://attacker.example/csrf.html")
	recRef := httptest.NewRecorder()
	mux.ServeHTTP(recRef, reqRef)
	if recRef.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Referer, got %d", recRef.Code)
	}

	// 3. Sec-Fetch-Site: none on POST -> 403
	reqSFS := httptest.NewRequest(http.MethodPost, "/api/staff/login", bytes.NewReader([]byte(`{"username":"admin","password":"AdminStrongPass123!"}`)))
	reqSFS.Host = "admin.xeroxgo.test"
	reqSFS.Header.Set("Content-Type", "application/json")
	reqSFS.Header.Set("Origin", "http://admin.xeroxgo.test")
	reqSFS.Header.Set("Sec-Fetch-Site", "none")
	recSFS := httptest.NewRecorder()
	mux.ServeHTTP(recSFS, reqSFS)
	if recSFS.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for Sec-Fetch-Site: none on POST, got %d", recSFS.Code)
	}
}

func TestStaffAuthHTTP_TrustedIngressForwardingHeaders(t *testing.T) {
	const proxySecret = "trusted-vercel-secret"
	_, mux := setupStaffAuthTestServer(t, true, proxySecret)

	// 1. Trusted ingress: X-Forwarded-For separates client IP buckets
	for i := 0; i < maxIPAttempts; i++ {
		rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
			"username": "admin",
			"password": "wrongpassword123",
		}, nil, map[string]string{
			"X-XeroxGo-Proxy-Secret": proxySecret,
			"X-Forwarded-For":        "203.0.113.10",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("trusted IP1 attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}

	// IP1 is now rate-limited
	limitedIP1 := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, map[string]string{
		"X-XeroxGo-Proxy-Secret": proxySecret,
		"X-Forwarded-For":        "203.0.113.10",
	})
	if limitedIP1.Code != http.StatusTooManyRequests {
		t.Fatalf("expected IP1 to be rate-limited (429), got %d", limitedIP1.Code)
	}

	// Rotating X-Forwarded-For even with matching X-XeroxGo-Proxy-Secret must NOT bypass the peer IP bucket
	spoofedIP2 := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, map[string]string{
		"X-XeroxGo-Proxy-Secret": proxySecret,
		"X-Forwarded-For":        "203.0.113.11",
	})
	if spoofedIP2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected rotated X-Forwarded-For IP2 to remain rate-limited (429), got %d", spoofedIP2.Code)
	}
}

func TestStaffAuthHTTP_RateLimiterCapacityExhaustionUnexpiredAndNoClearOnSuccess(t *testing.T) {
	// 1. Capacity exhaustion with unexpired entries (even 1 attempt per key, not yet blocked):
	//    unexpired entries must be retained and new keys must be rejected.
	lim := newLoginRateLimiter()
	for i := 0; i < maxRateLimitKeys; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", i/256, i%256)
		if !lim.admit(ip, "") {
			t.Fatalf("expected ip %s to be admitted", ip)
		}
	}
	if lim.admit("203.0.113.251", "") {
		t.Fatalf("expected new key to be rejected when capacity (%d) is full of unexpired entries", maxRateLimitKeys)
	}
	// Existing tracked key still within its per-IP limit should still be admitted
	if !lim.admit("198.51.0.0", "") {
		t.Fatalf("expected existing unexpired key 198.51.0.0 below limit to still be admitted")
	}

	// 2. Successful authentication concurrent with other attempts must NOT clear reservations
	_, mux := setupStaffAuthTestServer(t, true, "")
	const total = 8
	var wg sync.WaitGroup
	results := make(chan int, total)
	start := make(chan struct{})

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			pwd := "wrongpassword123"
			if idx == 0 {
				pwd = "AdminStrongPass123!"
			}
			rec := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
				"username": "admin",
				"password": pwd,
			}, nil, nil)
			results <- rec.Code
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var admitted, limited int
	for code := range results {
		switch code {
		case http.StatusOK, http.StatusUnauthorized:
			admitted++
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Fatalf("unexpected status code: %d", code)
		}
	}
	if admitted != maxIPAttempts {
		t.Fatalf("expected exactly %d admitted attempts in rolling window, got %d", maxIPAttempts, admitted)
	}
	if limited != total-maxIPAttempts {
		t.Fatalf("expected %d rate-limited responses, got %d", total-maxIPAttempts, limited)
	}

	// Follow-up login from the same IP in the same rolling window must still be rate-limited
	followUp := doJSONReq(mux, http.MethodPost, "/api/staff/login", map[string]string{
		"username": "admin",
		"password": "AdminStrongPass123!",
	}, nil, nil)
	if followUp.Code != http.StatusTooManyRequests {
		t.Fatalf("expected follow-up login after %d attempts to be rate-limited (429), got %d", maxIPAttempts, followUp.Code)
	}
	if !strings.Contains(followUp.Body.String(), "too many login attempts") {
		t.Fatalf("expected updated rate-limit wording, got %q", followUp.Body.String())
	}
}
