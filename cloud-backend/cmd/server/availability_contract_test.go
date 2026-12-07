package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAvailabilityStructuredContract_BackendVerificationFailureVsKnownUnavailability(t *testing.T) {
	app, ts, _ := setupPackage5BTestServer(t)

	// 1. Known kiosk unavailability (disconnected) -> HTTP 200 with canonical code
	resp, err := http.Get(ts.URL + "/api/k/kiosk-demo/availability")
	if err != nil {
		t.Fatalf("GET availability failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 for known kiosk unavailability, got %d (%s)", resp.StatusCode, string(bodyBytes))
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}
	var payload availabilityResponse
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		t.Fatalf("decode availability payload: %v", err)
	}
	if payload.Available || payload.Code != "PRINTER_OFFLINE" {
		t.Fatalf("expected {available:false, code:PRINTER_OFFLINE}, got %+v", payload)
	}

	// 2. Actual backend DB verification failure -> HTTP 503 SERVICE_UNAVAILABLE with no raw DB error leaked
	if err := app.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	resp503, err := http.Get(ts.URL + "/api/k/kiosk-demo/availability")
	if err != nil {
		t.Fatalf("GET availability during DB failure failed: %v", err)
	}
	errBodyBytes, _ := io.ReadAll(resp503.Body)
	resp503.Body.Close()

	if resp503.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 on DB verification failure, got %d (%s)", resp503.StatusCode, string(errBodyBytes))
	}
	if cc := resp503.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on 503, got %q", cc)
	}
	var errPayload availabilityResponse
	if err := json.Unmarshal(errBodyBytes, &errPayload); err != nil {
		t.Fatalf("decode 503 availability payload: %v", err)
	}
	if errPayload.Available || errPayload.Code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("expected {available:false, code:SERVICE_UNAVAILABLE}, got %+v", errPayload)
	}
	rawBody := strings.ToLower(string(errBodyBytes))
	if strings.Contains(rawBody, "sql") || strings.Contains(rawBody, "closed") || strings.Contains(rawBody, "maintenance") {
		t.Fatalf("availability 503 leaked internal DB/verification details: %s", string(errBodyBytes))
	}

	// 3. Nil hub in non-dev mode -> HTTP 503 SERVICE_UNAVAILABLE
	nilHubApp := &appServer{cfg: &serverConfig{devMode: false}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/k/kiosk-demo/availability", nil)
	nilHubApp.handleKioskAvailability(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 for nil hub in prod mode, got %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store for nil hub 503, got %q", rec.Header().Get("Cache-Control"))
	}
	var nilHubPayload availabilityResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &nilHubPayload); err != nil {
		t.Fatalf("decode nil hub payload: %v", err)
	}
	if nilHubPayload.Available || nilHubPayload.Code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("expected {available:false, code:SERVICE_UNAVAILABLE} for nil hub, got %+v", nilHubPayload)
	}
}
