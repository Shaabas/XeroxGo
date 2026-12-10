package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPortalTestingDoesNotBypassOrderAdmission(t *testing.T) {
	app, mux := setupStaffAuthTestServer(t, false, "")
	path := "/api/admin/portal-testing"
	admin := loginAndGetCookie(t, mux, "admin", "AdminStrongPass123!")
	attendant := loginAndGetCookie(t, mux, "attendant", "AttendantStrongPass123!")
	for _, tc := range []struct {
		cookie *http.Cookie
		status int
	}{{nil, http.StatusUnauthorized}, {attendant, http.StatusForbidden}} {
		rec := doJSONReq(mux, http.MethodPut, path, map[string]bool{"enabled": true}, tc.cookie, nil)
		if rec.Code != tc.status {
			t.Fatalf("unauthorized toggle status: %d, want %d", rec.Code, tc.status)
		}
	}
	for _, enabled := range []bool{false, true, false} {
		rec := doJSONReq(mux, http.MethodPut, path, map[string]bool{"enabled": enabled}, admin, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("toggle: %d %s", rec.Code, rec.Body.String())
		}
		rec = doJSONReq(mux, http.MethodGet, "/api/k/kiosk-demo/availability", nil, nil, nil)
		var availability availabilityResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &availability); err != nil || rec.Code != http.StatusOK || availability.Available || availability.Code != "PRINTER_OFFLINE" || availability.PortalTesting != enabled {
			t.Fatalf("unexpected availability: %d %+v %v", rec.Code, availability, err)
		}
		if got := app.checkPreparationPrinterCondition(t.Context(), "kiosk-demo"); (got == nil) != enabled {
			t.Fatalf("preparation gate did not reflect setting: %v", got)
		}
		if _, err := app.checkPrinterCondition("kiosk-demo"); err == nil {
			t.Fatal("normal order admission must reject disconnected kiosk")
		}
	}
}
