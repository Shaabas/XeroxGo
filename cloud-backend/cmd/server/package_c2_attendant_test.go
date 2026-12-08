package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func TestPackageC2_AttendantAPI_AuthzLifecycleAndDTO(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_api.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if err := st.BootstrapStaffAdmin(ctx, "admin", "AdminPass!12345"); err != nil {
		t.Fatalf("BootstrapStaffAdmin: %v", err)
	}
	if _, err := st.CreateStaffUser(ctx, "att1", "AttPass!12345", store.StaffRoleAttendant); err != nil {
		t.Fatalf("CreateStaffUser(att1): %v", err)
	}
	if _, err := st.CreateKiosk(ctx, "kiosk-assigned", "Lobby Kiosk", "Floor 1", true); err != nil {
		t.Fatalf("CreateKiosk(assigned): %v", err)
	}
	if _, err := st.CreateKiosk(ctx, "kiosk-unassigned", "Lab Kiosk", "Floor 2", true); err != nil {
		t.Fatalf("CreateKiosk(unassigned): %v", err)
	}
	if _, err := st.CreateKiosk(ctx, "kiosk-disabled", "Disabled Kiosk", "Floor 3", false); err != nil {
		t.Fatalf("CreateKiosk(disabled): %v", err)
	}
	if err := st.AssignKioskToStaff(ctx, "att1", "kiosk-assigned"); err != nil {
		t.Fatalf("AssignKioskToStaff: %v", err)
	}

	hub := ws.NewHub(st)
	hub.SetKioskSecret([]byte("kiosk-secret"))
	app := &appServer{db: st, hub: hub}
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	// Connect kiosk-assigned over WebSocket and handle maintenance/refill commands.
	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws?kiosk_id=kiosk-assigned&token=kiosk-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	healthy := func(sheets int, seq uint64, maintState, maintSess string, cal bool) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", EstimatedSheets: sheets, ConfiguredTrayCapacity: 150,
			InventoryCalibrated: cal, InventorySeq: seq, ExecutionSafe: true,
			MaintenanceActive: maintState != "" && maintState != contracts.MaintenanceNone,
			MaintenanceState:  maintState, MaintenanceSessionID: maintSess,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, ws.DefaultTelemetryFreshnessWindow),
			UpdatedAt:         now,
		}
	}
	if err := wsjson.Write(ctx, conn, map[string]interface{}{"type": "health", "health": healthy(30, 1, contracts.MaintenanceNone, "", true)}); err != nil {
		t.Fatalf("write initial health: %v", err)
	}
	ready := false
	var lastDec contracts.AvailabilityDecision
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		_, _, _, dec := hub.EvaluateKioskAvailability("kiosk-assigned")
		lastDec = dec
		if dec.Available {
			ready = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("kiosk-assigned never became available: %+v", lastDec)
	}

	go func() {
		var curSeq uint64 = 1
		for {
			var msg map[string]interface{}
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			switch msg["type"] {
			case "maintenance_start":
				curSeq++
				sessID, _ := msg["maintenance_session_id"].(string)
				h := healthy(30, curSeq, contracts.MaintenanceActive, sessID, false)
				_ = wsjson.Write(ctx, conn, map[string]interface{}{
					"type": "maintenance_start_ack", "request_id": msg["request_id"],
					"maintenance_session_id": sessID, "maintenance_state": contracts.MaintenanceActive,
					"ok": true, "inventory_seq": curSeq, "health": h,
				})
			case "refill":
				curSeq++
				sheets := int(msg["sheets"].(float64))
				_ = wsjson.Write(ctx, conn, map[string]interface{}{
					"type": "refill_ack", "request_id": msg["request_id"],
					"ok": true, "calibrated": true, "sheets": sheets, "inventory_seq": curSeq,
				})
			case "maintenance_end":
				sessID, _ := msg["maintenance_session_id"].(string)
				h := healthy(80, curSeq, contracts.MaintenanceReleasePending, sessID, true)
				h.LastCompletedMaintenanceSession = sessID
				h.LastCompletedMaintenanceInvSeq = curSeq
				_ = wsjson.Write(ctx, conn, map[string]interface{}{
					"type": "maintenance_end_ack", "request_id": msg["request_id"],
					"maintenance_session_id": sessID, "maintenance_state": contracts.MaintenanceReleasePending,
					"ok": true, "inventory_seq": curSeq, "health": h,
				})
			case "maintenance_release":
				sessID, _ := msg["maintenance_session_id"].(string)
				h := healthy(80, curSeq, contracts.MaintenanceNone, "", true)
				h.LastCompletedMaintenanceSession = sessID
				h.LastCompletedMaintenanceInvSeq = curSeq
				_ = wsjson.Write(ctx, conn, map[string]interface{}{
					"type": "maintenance_release_ack", "request_id": msg["request_id"],
					"maintenance_session_id": sessID, "maintenance_state": contracts.MaintenanceNone,
					"ok": true, "inventory_seq": curSeq, "health": h,
				})
			}
		}
	}()

	// Login as attendant1.
	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/staff/login", strings.NewReader(`{"username":"att1","password":"AttPass!12345"}`))
	loginReq.Header.Set("Origin", ts.URL)
	loginReq.Header.Set("Content-Type", "application/json")
	loginRes, err := http.DefaultClient.Do(loginReq)
	if err != nil || loginRes.StatusCode != http.StatusOK {
		t.Fatalf("attendant login failed: res=%v err=%v", loginRes, err)
	}
	cookies := loginRes.Cookies()
	loginRes.Body.Close()

	doAuth := func(method, path, body, origin string) *http.Response {
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewBufferString(body))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return res
	}

	// 1. List returns only assigned enabled kiosk; unassigned and disabled kiosks return 403.
	listRes := doAuth(http.MethodGet, "/api/attendant/kiosks", "", "")
	var listPayload struct {
		Kiosks []attendantKioskDTO `json:"kiosks"`
	}
	_ = json.NewDecoder(listRes.Body).Decode(&listPayload)
	listRes.Body.Close()
	if len(listPayload.Kiosks) != 1 || listPayload.Kiosks[0].KioskID != "kiosk-assigned" {
		t.Fatalf("expected only kiosk-assigned for attendant, got %+v", listPayload.Kiosks)
	}
	if res := doAuth(http.MethodGet, "/api/attendant/kiosks/kiosk-unassigned", "", ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unassigned kiosk, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	if res := doAuth(http.MethodGet, "/api/attendant/kiosks/kiosk-disabled", "", ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled kiosk, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}

	// 2. Same-origin enforcement on POST.
	if res := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/maintenance/start", "{}", "https://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}

	// 3. Full maintenance lifecycle: start -> refill -> end.
	startRes := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/maintenance/start", "{}", ts.URL)
	if startRes.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(startRes.Body)
		startRes.Body.Close()
		t.Fatalf("expected 200 on maintenance start, got %d: %s", startRes.StatusCode, string(bodyBytes))
	}
	startRes.Body.Close()

	// Customer availability must report 200 available=false code=MAINTENANCE_ACTIVE, and attendant detail must report MAINTENANCE_ACTIVE.
	availRes, err := http.Get(ts.URL + "/api/k/kiosk-assigned/availability")
	if err != nil {
		t.Fatalf("GET availability: %v", err)
	}
	var availMap map[string]interface{}
	_ = json.NewDecoder(availRes.Body).Decode(&availMap)
	availRes.Body.Close()
	if availRes.StatusCode != http.StatusOK || availMap["available"] != false || availMap["code"] != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected 200 available=false code=MAINTENANCE_ACTIVE during maintenance, got status=%d body=%+v", availRes.StatusCode, availMap)
	}
	detRes := doAuth(http.MethodGet, "/api/attendant/kiosks/kiosk-assigned", "", "")
	var detWrap struct {
		Kiosk struct {
			AvailabilityCode string `json:"availability_code"`
			Maintenance      struct {
				SessionID string `json:"session_id"`
				State     string `json:"state"`
			} `json:"maintenance"`
		} `json:"kiosk"`
	}
	_ = json.NewDecoder(detRes.Body).Decode(&detWrap)
	detRes.Body.Close()
	if detWrap.Kiosk.AvailabilityCode != "MAINTENANCE_ACTIVE" || detWrap.Kiosk.Maintenance.State != contracts.MaintenanceActive || detWrap.Kiosk.Maintenance.SessionID == "" {
		t.Fatalf("expected MAINTENANCE_ACTIVE/ACTIVE with session_id during maintenance, got %+v", detWrap.Kiosk)
	}
	activeSessID := detWrap.Kiosk.Maintenance.SessionID

	// Unbound refill during active maintenance must be rejected.
	if unboundRes := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/refill", `{"sheets":80}`, ts.URL); unboundRes.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on unbound refill during active maintenance, got %d", unboundRes.StatusCode)
	} else {
		unboundRes.Body.Close()
	}

	// Bound calibration of 80 sheets succeeds.
	refillRes := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/refill", `{"sheets":80,"maintenance_session_id":"`+activeSessID+`"}`, ts.URL)
	if refillRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on attendant refill, got %d", refillRes.StatusCode)
	}
	refillRes.Body.Close()

	// Missing or stale session ID on maintenance end must be rejected.
	if badEnd := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/maintenance/end", `{}`, ts.URL); badEnd.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on maintenance end without session_id, got %d", badEnd.StatusCode)
	} else {
		badEnd.Body.Close()
	}
	if staleEnd := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/maintenance/end", `{"maintenance_session_id":"stale-session"}`, ts.URL); staleEnd.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on stale maintenance end session_id, got %d", staleEnd.StatusCode)
	} else {
		staleEnd.Body.Close()
	}

	// End maintenance with matching session ID succeeds.
	endRes := doAuth(http.MethodPost, "/api/attendant/kiosks/kiosk-assigned/maintenance/end", `{"maintenance_session_id":"`+activeSessID+`"}`, ts.URL)
	if endRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on maintenance end, got %d", endRes.StatusCode)
	}
	endRes.Body.Close()

	// Availability restored with 80 sheets.
	availAfter, _ := http.Get(ts.URL + "/api/k/kiosk-assigned/availability")
	var afterMap map[string]interface{}
	_ = json.NewDecoder(availAfter.Body).Decode(&afterMap)
	availAfter.Body.Close()
	if afterMap["available"] != true {
		t.Fatalf("expected kiosk available after maintenance end, got %+v", afterMap)
	}
}
