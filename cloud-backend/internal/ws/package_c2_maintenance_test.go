package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func TestPackageC2_CloudMaintenanceLifecycle_TimeoutAndReconnectRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_ws.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-ws"
	if _, err := st.CreateKiosk(ctx, kioskID, "C2 Test Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	// Create an active unpaid session that must be invalidated on StartMaintenance.
	if err := createWSOrderWithArtifacts(ctx, st, store.Order{
		OrderID: "ord-unpaid-c2",
		Command: contracts.PrintJobCommand{
			JobID: "job-unpaid-c2", OrderID: "ord-unpaid-c2", KioskID: kioskID, DisplayCode: "1234",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("createWSOrderWithArtifacts: %v", err)
	}
	if _, err := st.CreateOrGetKioskSession(ctx, kioskID, "ord-unpaid-c2", 5*time.Minute, time.Now().UTC()); err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 20, 1))})
	time.Sleep(40 * time.Millisecond)

	// 1. Timeout on StartMaintenance must mark START_UNCERTAIN and keep kiosk unavailable (never auto-release).
	shortCtx, shortCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer shortCancel()
	if _, err := hub.StartMaintenance(shortCtx, kioskID, "attendant1"); err == nil {
		t.Fatal("expected StartMaintenance to fail on timeout")
	}
	mUncertain, err := st.GetKioskMaintenance(ctx, kioskID)
	if err != nil || mUncertain.State != contracts.MaintenanceStartUncertain {
		t.Fatalf("expected START_UNCERTAIN after timeout, got %+v err=%v", mUncertain, err)
	}
	if _, _, _, decision := hub.EvaluateKioskAvailability(kioskID); decision.Available || decision.Code != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected MAINTENANCE_ACTIVE while START_UNCERTAIN, got %+v", decision)
	}

	// Drain timed-out maintenance_start message.
	var staleStart wireMessage
	_, rawStale, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read stale start: %v", err)
	}
	_ = json.Unmarshal(rawStale, &staleStart)

	// 2. Reconnect with Pi reporting ACTIVE for the uncertain session promotes START_UNCERTAIN -> ACTIVE.
	hActive := healthyKioskFrame(time.Now().UTC(), 20, 2)
	hActive.InventoryCalibrated = false
	hActive.MaintenanceActive = true
	hActive.MaintenanceSessionID = mUncertain.SessionID
	hActive.MaintenanceState = contracts.MaintenanceActive
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hActive})
	time.Sleep(40 * time.Millisecond)

	mActive, err := st.GetKioskMaintenance(ctx, kioskID)
	if err != nil || mActive.State != contracts.MaintenanceActive {
		t.Fatalf("expected reconciled ACTIVE state, got %+v err=%v", mActive, err)
	}

	// Verify SendJob is blocked while maintenance is ACTIVE.
	if err := hub.SendJob(ctx, contracts.PrintJobCommand{
		JobID: "job-blocked-maint", KioskID: kioskID, DisplayCode: "1111",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("b", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}); err == nil {
		t.Fatal("expected SendJob blocked during active maintenance")
	}

	// 3. EndMaintenance fails without post-start calibration (seq <= start_seq).
	if _, err := hub.EndMaintenance(ctx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected EndMaintenance rejected before post-start calibration")
	}

	// 4. Unbound refill or refill during END_UNCERTAIN must be rejected.
	if err := hub.SendRefill(ctx, kioskID, 60); err == nil {
		t.Fatal("expected unbound SendRefill rejected during active maintenance")
	}

	// Calibrate inventory to seq=3 (> start_seq=2), then EndMaintenance with lost ack -> END_UNCERTAIN.
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "refill" {
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(60), InventorySeq: 3,
				})
				return
			}
		}
	}()
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 60, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance: %v", err)
	}

	// Send stale/mismatched maintenance_end_ack for a wrong session ID -> must NOT release.
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type: "maintenance_end_ack", RequestID: "wrong-req", MaintenanceSessionID: "wrong-sess", MaintenanceState: contracts.MaintenanceNone, OK: true,
	})
	time.Sleep(30 * time.Millisecond)

	// Timeout on EndMaintenance -> END_UNCERTAIN.
	endCtx, endCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer endCancel()
	if _, err := hub.EndMaintenance(endCtx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected EndMaintenance timeout")
	}
	mEndUncertain, _ := st.GetKioskMaintenance(ctx, kioskID)
	if mEndUncertain.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("expected END_UNCERTAIN after timeout, got %+v", mEndUncertain)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 60, mActive.SessionID); err == nil {
		t.Fatal("expected SendRefillForMaintenance rejected during END_UNCERTAIN")
	}

	// Uncorrelated NONE telemetry (missing session-specific completion evidence) MUST NOT release END_UNCERTAIN.
	hUncorr := healthyKioskFrame(time.Now().UTC(), 60, 3)
	hUncorr.MaintenanceState = contracts.MaintenanceNone
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hUncorr})
	waitCondition(t, "uncorrelated NONE stays END_UNCERTAIN", func() bool {
		m, _ := st.GetKioskMaintenance(ctx, kioskID)
		return m != nil && m.State == contracts.MaintenanceEndUncertain
	})
	if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available {
		t.Fatalf("kiosk must remain unavailable while END_UNCERTAIN, got %+v", dec)
	}

	// Correlated RELEASE_PENDING transitions END_UNCERTAIN -> RELEASE_PENDING (NOT directly NONE),
	// triggers maintenance_release, and finalizes to NONE only after Pi confirms maintenance_release_ack.
	relDone := make(chan struct{})
	go func() {
		defer close(relDone)
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "maintenance_release" {
				hDone := healthyKioskFrame(time.Now().UTC(), 60, 3)
				hDone.MaintenanceState = contracts.MaintenanceNone
				hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hDone.LastCompletedMaintenanceInvSeq = 3
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_release_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 3, Health: &hDone,
				})
				return
			}
		}
	}()

	hRelPending := healthyKioskFrame(time.Now().UTC(), 60, 3)
	hRelPending.MaintenanceActive = true
	hRelPending.MaintenanceSessionID = mActive.SessionID
	hRelPending.MaintenanceState = contracts.MaintenanceReleasePending
	hRelPending.LastCompletedMaintenanceSession = mActive.SessionID
	hRelPending.LastCompletedMaintenanceInvSeq = 3
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hRelPending})
	<-relDone

	waitCondition(t, "reconciled NONE after coordinated release ack", func() bool {
		m, _ := st.GetKioskMaintenance(ctx, kioskID)
		return m != nil && m.State == contracts.MaintenanceNone
	})
	if _, _, _, decision := hub.EvaluateKioskAvailability(kioskID); !decision.Available || decision.EffectiveStock != 60 {
		t.Fatalf("expected kiosk available with 60 sheets after maintenance release, got %+v", decision)
	}
}

func TestPackageC2_CloudStartMaintenance_RejectsPaidWork(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "c2_paid_block.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-paid"
	if _, err := st.CreateKiosk(ctx, kioskID, "Paid Kiosk", "Lab", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-paid-c2",
		Command: contracts.PrintJobCommand{
			JobID: "job-paid-c2", OrderID: "ord-paid-c2", KioskID: kioskID, DisplayCode: "9999",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("c", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPaidWaiting, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	if _, err := hub.StartMaintenance(ctx, kioskID, "admin"); err == nil {
		t.Fatal("expected StartMaintenance rejected when PAID_WAITING order exists")
	}
}


func TestPackageC2_FreshHubDurableMaintenanceBlocksDispatchAndOrders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "c2_fresh_hub.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-fresh"
	if _, err := st.CreateKiosk(ctx, kioskID, "Fresh Hub Kiosk", "Hall", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	// Create a valid dispatchable order + intent BEFORE maintenance starts.
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-pre-maint",
		Command: contracts.PrintJobCommand{
			JobID: "job-pre-maint", OrderID: "ord-pre-maint", KioskID: kioskID, DisplayCode: "2222",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("d", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusDispatched, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	// Persist durable maintenance directly (simulating cloud restart / fresh Hub with empty in-memory maintStates).
	if _, err := st.BeginMaintenanceStart(ctx, kioskID, "maint-restart-1", "op-1", "admin", 5); err == nil {
		t.Fatal("expected BeginMaintenanceStart blocked while DISPATCHED order exists")
	}

	// Complete the pre-existing order so maintenance can start cleanly, then create another dispatchable order/intent for testing fresh Hub blocking.
	if err := st.UpdateOrderStatus(ctx, "ord-pre-maint", contracts.JobStatusCompleted); err != nil {
		t.Fatalf("UpdateOrderStatus: %v", err)
	}
	if _, err := st.BeginMaintenanceStart(ctx, kioskID, "maint-restart-1", "op-1", "admin", 5); err != nil {
		t.Fatalf("BeginMaintenanceStart: %v", err)
	}
	if _, err := st.ConfirmMaintenanceActive(ctx, kioskID, "maint-restart-1", "op-1", 5); err != nil {
		t.Fatalf("ConfirmMaintenanceActive: %v", err)
	}

	// Verify durable maintenance blocks CreateOrder and CreateOrGetKioskSession.
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-during-maint",
		Command: contracts.PrintJobCommand{
			JobID: "job-during-maint", OrderID: "ord-during-maint", KioskID: kioskID, DisplayCode: "3333",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("e", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err == nil {
		t.Fatal("expected CreateOrder blocked by durable maintenance")
	}

	// Fresh Hub instance (no prior StartMaintenance call in this Hub).
	freshHub := NewHub(st)
	calledSend := false
	if err := st.AuthorizeAndMarkDispatchSent(ctx, "ord-pre-maint", "job-pre-maint", kioskID, true, func() error {
		calledSend = true
		return nil
	}); err == nil || calledSend {
		t.Fatalf("expected AuthorizeAndMarkDispatchSent blocked by durable maintenance; err=%v calledSend=%v", err, calledSend)
	}
	if _, _, _, dec := freshHub.EvaluateKioskAvailability(kioskID); dec.Available || dec.Code != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected freshHub EvaluateKioskAvailability MAINTENANCE_ACTIVE, got %+v", dec)
	}
}

func TestPackageC2_InvalidAckHealthAndStaleOpCannotReleaseOrRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_ack_guard.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-ack"
	if _, err := st.CreateKiosk(ctx, kioskID, "Ack Guard Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	readyCh := make(chan struct{})
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 25, 1))})
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available {
			close(readyCh)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-readyCh:
	default:
		t.Fatal("kiosk never became ready")
	}

	// Paid-work rejection when kiosk IS connected and healthy.
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-paid-healthy",
		Command: contracts.PrintJobCommand{
			JobID: "job-paid-healthy", OrderID: "ord-paid-healthy", KioskID: kioskID, DisplayCode: "7777",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("f", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPaidWaiting, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	if _, err := hub.StartMaintenance(ctx, kioskID, "att1"); err == nil {
		t.Fatal("expected StartMaintenance rejected specifically because paid work exists on healthy kiosk")
	}
	_ = st.UpdateOrderStatus(ctx, "ord-paid-healthy", contracts.JobStatusCompleted)

	// Start maintenance cleanly via responder goroutine.
	donePi := make(chan struct{})
	go func() {
		defer close(donePi)
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "maintenance_start":
				h := healthyKioskFrame(time.Now().UTC(), 0, 2)
				h.InventoryCalibrated = false
				h.PaperTrayStatus = "UNKNOWN"
				h.MaintenanceActive = true
				h.MaintenanceSessionID = m.MaintenanceSessionID
				h.MaintenanceState = contracts.MaintenanceActive
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_start_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
					OK: true, InventorySeq: 2, Health: &h,
				})
			case "refill":
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(50), InventorySeq: 3,
				})
			case "maintenance_end":
				// Send contradictory/stale ack health (missing LastCompletedMaintenanceSession and stale timestamp).
				stale := healthyKioskFrame(time.Now().UTC().Add(-30*time.Second), 50, 3)
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_end_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 3, Health: &stale,
				})
				return
			}
		}
	}()

	mActive, err := hub.StartMaintenance(ctx, kioskID, "att1")
	if err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 50, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance: %v", err)
	}
	if _, err := hub.EndMaintenance(ctx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected EndMaintenance to reject invalid/stale maintenance_end_ack")
	}
	<-donePi

	mAfter, _ := st.GetKioskMaintenance(ctx, kioskID)
	if mAfter.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("expected END_UNCERTAIN after invalid ack health, got %+v", mAfter)
	}
	if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available {
		t.Fatalf("kiosk must remain unavailable after invalid ack health, got %+v", dec)
	}

	// Verify stale opID cannot complete or overwrite maintenance.
	if _, _, err := st.CompleteMaintenanceRelease(ctx, kioskID, mActive.SessionID, "stale-op-id", 3); err == nil {
		t.Fatal("expected CompleteMaintenanceRelease rejected for stale opID")
	}
}


func waitCondition(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", msg)
}

func TestPackageC2_CoordinatedRelease_LostReleaseAndEqualTimestampAckRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_coord_release.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-rel"
	if _, err := st.CreateKiosk(ctx, kioskID, "Coord Release Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	fixedTS := time.Now().UTC().Add(-3 * time.Second)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(fixedTS, 20, 1))})
	waitCondition(t, "kiosk ready", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available
	})

	// Responder goroutine:
	// - maintenance_start -> ACTIVE (ts + 1s, seq=2)
	// - refill -> seq=3
	// - 1st maintenance_end -> equal-timestamp health (ts + 1s) -> MUST be rejected by canonical health processor
	// - 2nd maintenance_end -> RELEASE_PENDING (ts + 2s, seq=3), then drops 1st maintenance_release (simulates lost release)
	// - reconnect health (RELEASE_PENDING) -> receives retried maintenance_release -> sends maintenance_release_ack + NONE health
	relDropOnce := true
	endAttempt := 0
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "maintenance_start":
				h := healthyKioskFrame(fixedTS.Add(1*time.Second), 0, 2)
				h.InventoryCalibrated = false
				h.PaperTrayStatus = "UNKNOWN"
				h.MaintenanceActive = true
				h.MaintenanceSessionID = m.MaintenanceSessionID
				h.MaintenanceState = contracts.MaintenanceActive
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_start_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
					OK: true, InventorySeq: 2, Health: &h,
				})
			case "refill":
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(70), InventorySeq: 3,
				})
			case "maintenance_end":
				endAttempt++
				if endAttempt == 1 {
					// Out-of-order timestamp (< fixedTS+1s) -> canonical health processor MUST reject!
					hOld := healthyKioskFrame(fixedTS.Add(500*time.Millisecond), 70, 3)
					hOld.MaintenanceActive = true
					hOld.MaintenanceSessionID = m.MaintenanceSessionID
					hOld.MaintenanceState = contracts.MaintenanceReleasePending
					hOld.LastCompletedMaintenanceSession = m.MaintenanceSessionID
					hOld.LastCompletedMaintenanceInvSeq = 3
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_end_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceReleasePending,
						OK: true, InventorySeq: 3, Health: &hOld,
					})
				} else {
					// Equal timestamp to previous health (fixedTS+1s) -> correlated maintenance_end_ack MUST be accepted!
					hRel := healthyKioskFrame(fixedTS.Add(1*time.Second), 70, 3)
					hRel.MaintenanceActive = true
					hRel.MaintenanceSessionID = m.MaintenanceSessionID
					hRel.MaintenanceState = contracts.MaintenanceReleasePending
					hRel.LastCompletedMaintenanceSession = m.MaintenanceSessionID
					hRel.LastCompletedMaintenanceInvSeq = 3
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_end_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceReleasePending,
						OK: true, InventorySeq: 3, Health: &hRel,
					})
				}
			case "maintenance_release":
				if relDropOnce {
					relDropOnce = false
					continue
				}
				hDone := healthyKioskFrame(fixedTS.Add(2500*time.Millisecond), 70, 3)
				hDone.MaintenanceActive = false
				hDone.MaintenanceState = contracts.MaintenanceNone
				hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hDone.LastCompletedMaintenanceInvSeq = 3
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_release_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 3, Health: &hDone,
				})
			}
		}
	}()

	mActive, err := hub.StartMaintenance(ctx, kioskID, "att1")
	if err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 70, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance: %v", err)
	}

	// 1st EndMaintenance gets equal-timestamp ack -> must NOT complete, transitions to END_UNCERTAIN.
	if _, err := hub.EndMaintenance(ctx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected equal-timestamp maintenance_end_ack rejected")
	}
	if m, _ := st.GetKioskMaintenance(ctx, kioskID); m.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("expected END_UNCERTAIN after equal-timestamp rejection, got %+v", m)
	}

	// 2nd EndMaintenance: ack succeeds (RELEASE_PENDING), Cloud commits RELEASE_PENDING (NOT NONE),
	// and 1st maintenance_release times out.
	shortEndCtx, shortEndCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer shortEndCancel()
	if _, err := hub.EndMaintenance(shortEndCtx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected timeout when maintenance_release_ack is lost")
	}
	if mRel, _ := st.GetKioskMaintenance(ctx, kioskID); mRel == nil || mRel.State != contracts.MaintenanceReleasePending {
		t.Fatalf("expected durable cloud RELEASE_PENDING after lost maintenance_release, got %+v", mRel)
	}
	// Valid otherwise-dispatchable job and reservations MUST remain blocked during RELEASE_PENDING.
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-blocked-relpending",
		Command: contracts.PrintJobCommand{
			JobID: "job-blocked-relpending", OrderID: "ord-blocked-relpending", KioskID: kioskID, DisplayCode: "8888",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err == nil {
		t.Fatal("expected CreateOrder blocked during RELEASE_PENDING")
	}
	if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available || dec.Code != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected MAINTENANCE_ACTIVE while RELEASE_PENDING, got %+v", dec)
	}

	// Reconnect/health frame with RELEASE_PENDING triggers async maintenance_release -> Pi commits NONE -> Cloud commits NONE!
	hPoll := healthyKioskFrame(fixedTS.Add(2500*time.Millisecond), 70, 3)
	hPoll.MaintenanceActive = true
	hPoll.MaintenanceSessionID = mActive.SessionID
	hPoll.MaintenanceState = contracts.MaintenanceReleasePending
	hPoll.LastCompletedMaintenanceSession = mActive.SessionID
	hPoll.LastCompletedMaintenanceInvSeq = 3
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hPoll})

	var lastDec contracts.AvailabilityDecision
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, _, _, lastDec = hub.EvaluateKioskAvailability(kioskID)
		if lastDec.Available && lastDec.EffectiveStock == 70 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !lastDec.Available || lastDec.EffectiveStock != 70 {
		t.Fatalf("timed out waiting for kiosk available after coordinated release: lastDec=%+v", lastDec)
	}
	if mDone, _ := st.GetKioskMaintenance(ctx, kioskID); mDone == nil || mDone.State != contracts.MaintenanceNone {
		t.Fatalf("expected cloud NONE after coordinated release, got %+v", mDone)
	}

	// Subsequent normal printing (create order -> session -> capture -> dispatch) succeeds after release.
	nowAfter := time.Now().UTC()
	if err := createWSOrderWithArtifacts(ctx, st, store.Order{
		OrderID: "ord-after-rel",
		Command: contracts.PrintJobCommand{
			JobID: "job-after-rel", OrderID: "ord-after-rel", KioskID: kioskID, DisplayCode: "9999",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("b", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: nowAfter.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("expected normal createWSOrderWithArtifacts to succeed after release: %v", err)
	}
	sessAfter, err := st.CreateOrGetKioskSession(ctx, kioskID, "ord-after-rel", 5*time.Minute, nowAfter)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession after release: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID: "pay-after-rel", OrderID: "ord-after-rel", KioskID: kioskID,
		SessionID: sessAfter.SessionID, AmountPaise: 200, Status: "CAPTURED", Provider: "demo",
	}, nowAfter); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch after release: %v", err)
	}
	if err := hub.SendJob(ctx, contracts.PrintJobCommand{
		JobID: "job-after-rel", OrderID: "ord-after-rel", KioskID: kioskID, DisplayCode: "9999",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("b", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}); err != nil {
		t.Fatalf("expected SendJob to succeed after coordinated release: %v", err)
	}
}

func TestPackageC2_HubDispatchVsMaintenanceConcurrency_NoLockInversion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var st *store.Store
	var err error
	if pgURI := strings.TrimSpace(os.Getenv("XEROXGO_TEST_POSTGRES_URL")); pgURI != "" {
		st, err = store.Open(pgURI)
	} else {
		st, err = store.Open(filepath.Join(t.TempDir(), "c2_hub_race.db"))
	}
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := fmt.Sprintf("kiosk-c2-disp-race-%d", time.Now().UnixNano())
	if _, err := st.CreateKiosk(ctx, kioskID, "Dispatch Race Kiosk", "Floor 1", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	ordID := fmt.Sprintf("ord-c2-disp-%d", time.Now().UnixNano())
	cmd := contracts.PrintJobCommand{
		JobID: "job-" + ordID, OrderID: ordID, KioskID: kioskID, DisplayCode: "4444",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: ordID, Command: cmd, Status: contracts.JobStatusDispatched,
		TotalPages: 1, TotalSheets: 1, PricePaise: 200, PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 20, 1))})
	waitCondition(t, "kiosk ready", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available
	})

	gate := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-gate
		_ = hub.SendJob(ctx, cmd)
	}()
	go func() {
		defer wg.Done()
		<-gate
		sCtx, sCancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer sCancel()
		_, _ = hub.StartMaintenance(sCtx, kioskID, "att1")
	}()
	close(gate)
	wg.Wait()
}


func TestPackageC2_CloudNoneCannotAuthorizeReleaseOnPiReleasePending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_no_unauth_rel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-unauth-rel"
	if _, err := st.CreateKiosk(ctx, kioskID, "Unauth Release Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	// Cloud DB is NONE. Pi sends RELEASE_PENDING health. Cloud MUST NOT transmit maintenance_release.
	hRel := healthyKioskFrame(time.Now().UTC(), 50, 3)
	hRel.MaintenanceActive = true
	hRel.MaintenanceSessionID = "rogue-sess"
	hRel.MaintenanceState = contracts.MaintenanceReleasePending
	hRel.LastCompletedMaintenanceSession = "rogue-sess"
	hRel.LastCompletedMaintenanceInvSeq = 3
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hRel})

	waitCondition(t, "health received and kiosk blocked", func() bool {
		_, _, has, dec := hub.EvaluateKioskAvailability(kioskID)
		return has && !dec.Available && dec.Code == "MAINTENANCE_ACTIVE"
	})

	readCtx, readCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer readCancel()
	for {
		var unexpected wireMessage
		if err := wsjson.Read(readCtx, conn, &unexpected); err != nil {
			break
		}
		if unexpected.Type == "maintenance_release" {
			t.Fatalf("expected NO maintenance_release when cloud DB is NONE, got %+v", unexpected)
		}
	}

	// Also verify isSessionReadyForDispatch explicitly rejects MaintenanceActive telemetry even if maintStates is empty.
	hub.mu.RLock()
	sess := hub.sessions[kioskID]
	hub.mu.RUnlock()
	if ready, _ := hub.isSessionReadyForDispatch(sess, time.Now().UTC()); ready {
		t.Fatal("expected isSessionReadyForDispatch to reject MaintenanceActive/RELEASE_PENDING telemetry")
	}
}

func TestPackageC2_FreshHubAndWSReplacementRecoverAuthorizedReleasePending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "c2_fresh_release.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-fresh-rel"
	if _, err := st.CreateKiosk(ctx, kioskID, "Fresh Release Kiosk", "Floor 1", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	// Durably persist authorized RELEASE_PENDING in DB (simulating cloud crash/restart before maintenance_release).
	if _, err := st.BeginMaintenanceStart(ctx, kioskID, "maint-rec-1", "op-start-1", "att1", 2); err != nil {
		t.Fatalf("BeginMaintenanceStart: %v", err)
	}
	if _, err := st.ConfirmMaintenanceActive(ctx, kioskID, "maint-rec-1", "op-start-1", 2); err != nil {
		t.Fatalf("ConfirmMaintenanceActive: %v", err)
	}
	if _, err := st.BeginMaintenanceEnd(ctx, kioskID, "maint-rec-1", "op-end-1"); err != nil {
		t.Fatalf("BeginMaintenanceEnd: %v", err)
	}
	if _, err := st.AuthorizeMaintenanceRelease(ctx, kioskID, "maint-rec-1", "op-end-1", 4); err != nil {
		t.Fatalf("AuthorizeMaintenanceRelease: %v", err)
	}

	// Verify stale release evidence (wrong session, wrong op, or stale seq) cannot release newer session.
	if _, _, err := st.CompleteMaintenanceRelease(ctx, kioskID, "wrong-sess", "op-end-1", 4); err == nil {
		t.Fatal("expected CompleteMaintenanceRelease rejected for wrong session")
	}
	if _, _, err := st.CompleteMaintenanceRelease(ctx, kioskID, "maint-rec-1", "wrong-op", 4); err == nil {
		t.Fatal("expected CompleteMaintenanceRelease rejected for wrong op")
	}
	if _, _, err := st.CompleteMaintenanceRelease(ctx, kioskID, "maint-rec-1", "op-end-1", 3); err == nil {
		t.Fatal("expected CompleteMaintenanceRelease rejected for stale inv seq 3 < 4")
	}

	// Fresh Hub using the same DB.
	freshHub := NewHub(st)
	freshHub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(freshHub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	// Connect conn1, then replace it with conn2 (actual WebSocket replacement).
	conn1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial(1): %v", err)
	}
	defer conn1.CloseNow()

	conn2, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial(2): %v", err)
	}
	defer conn2.CloseNow()

	relAcked := make(chan struct{})
	go func() {
		defer close(relAcked)
		for {
			_, data, rErr := conn2.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "maintenance_release" {
				hDone := healthyKioskFrame(time.Now().UTC(), 85, 4)
				hDone.MaintenanceState = contracts.MaintenanceNone
				hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hDone.LastCompletedMaintenanceInvSeq = 4
				_ = wsjson.Write(ctx, conn2, wireMessage{
					Type: "maintenance_release_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 4, Health: &hDone,
				})
				return
			}
		}
	}()

	hRel := healthyKioskFrame(time.Now().UTC(), 85, 4)
	hRel.MaintenanceActive = true
	hRel.MaintenanceSessionID = "maint-rec-1"
	hRel.MaintenanceState = contracts.MaintenanceReleasePending
	hRel.LastCompletedMaintenanceSession = "maint-rec-1"
	hRel.LastCompletedMaintenanceInvSeq = 4
	_ = wsjson.Write(ctx, conn2, wireMessage{Type: "health", Health: &hRel})

	<-relAcked
	waitCondition(t, "fresh hub finalized RELEASE_PENDING -> NONE", func() bool {
		m, _ := st.GetKioskMaintenance(ctx, kioskID)
		_, _, _, dec := freshHub.EvaluateKioskAvailability(kioskID)
		return m != nil && m.State == contracts.MaintenanceNone && dec.Available && dec.EffectiveStock == 85
	})
}


func TestPackageC2_LifecycleDefects_NoneEndAck_TimeoutRace_RefillGate_AndInvalidatedPrep(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_defects.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-defects"
	if _, err := st.CreateKiosk(ctx, kioskID, "Defects Guard Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	// 1. State-conditional MarkMaintenanceUncertain: delayed timeout cannot regress RELEASE_PENDING or NONE.
	if _, err := st.BeginMaintenanceStart(ctx, kioskID, "maint-d1", "op-s1", "att1", 1); err != nil {
		t.Fatalf("BeginMaintenanceStart: %v", err)
	}
	if _, err := st.ConfirmMaintenanceActive(ctx, kioskID, "maint-d1", "op-s1", 1); err != nil {
		t.Fatalf("ConfirmMaintenanceActive: %v", err)
	}
	if _, err := st.BeginMaintenanceEnd(ctx, kioskID, "maint-d1", "op-e1"); err != nil {
		t.Fatalf("BeginMaintenanceEnd: %v", err)
	}
	if _, err := st.AuthorizeMaintenanceRelease(ctx, kioskID, "maint-d1", "op-e1", 3); err != nil {
		t.Fatalf("AuthorizeMaintenanceRelease: %v", err)
	}
	if m, err := st.MarkMaintenanceUncertain(ctx, kioskID, "maint-d1", "op-e1", contracts.MaintenanceEnding, contracts.MaintenanceEndUncertain, "late timeout"); err != nil || m.State != contracts.MaintenanceReleasePending {
		t.Fatalf("delayed timeout must not regress RELEASE_PENDING, got %+v err=%v", m, err)
	}

	// 2. Bound and unbound refill MUST be rejected during RELEASE_PENDING.
	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 50, 3))})
	waitCondition(t, "session registered", func() bool {
		return hub.IsConnected(kioskID)
	})
	if err := hub.SendRefill(ctx, kioskID, 50); err == nil {
		t.Fatal("expected unbound SendRefill rejected during RELEASE_PENDING")
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 50, "maint-d1"); err == nil {
		t.Fatal("expected bound SendRefillForMaintenance rejected during RELEASE_PENDING")
	}

	// 3. Reconcile Pi ACTIVE (invalidated calibration) -> Cloud reverts RELEASE_PENDING -> ACTIVE,
	//    then NONE maintenance_end_ack MUST be rejected (cannot bypass RELEASE_PENDING).
	hReverted := healthyKioskFrame(time.Now().UTC().Add(100*time.Millisecond), 0, 4)
	hReverted.InventoryCalibrated = false
	hReverted.PaperTrayStatus = "UNKNOWN"
	hReverted.MaintenanceActive = true
	hReverted.MaintenanceSessionID = "maint-d1"
	hReverted.MaintenanceState = contracts.MaintenanceActive
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hReverted})
	waitCondition(t, "cloud reverted RELEASE_PENDING -> ACTIVE", func() bool {
		m, _ := st.GetKioskMaintenance(ctx, kioskID)
		return m != nil && m.State == contracts.MaintenanceActive && m.LastCalibratedSeq == 0
	})

	// Recalibrate to seq=5, then send maintenance_end_ack with MaintenanceState=NONE (must be rejected!).
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "refill":
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(60), InventorySeq: 5,
				})
			case "maintenance_end":
				hNone := healthyKioskFrame(time.Now().UTC().Add(200*time.Millisecond), 60, 5)
				hNone.MaintenanceState = contracts.MaintenanceNone
				hNone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hNone.LastCompletedMaintenanceInvSeq = 5
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_end_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 5, Health: &hNone,
				})
				return
			}
		}
	}()
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 60, "maint-d1"); err != nil {
		t.Fatalf("SendRefillForMaintenance after revert to ACTIVE: %v", err)
	}
	if _, err := hub.EndMaintenance(ctx, kioskID, "maint-d1"); err == nil {
		t.Fatal("expected NONE maintenance_end_ack rejected (cannot bypass RELEASE_PENDING)")
	}
	if mAfter, _ := st.GetKioskMaintenance(ctx, kioskID); mAfter == nil || mAfter.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("expected END_UNCERTAIN after rejected NONE maintenance_end_ack, got %+v", mAfter)
	}
}


func TestPackageC2_InFlightEndMaintenanceIgnoresOlderActiveTelemetry_AndInvalidatedPrepFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_inflight_active.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-inflight"
	if _, err := st.CreateKiosk(ctx, kioskID, "Inflight Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	baseTS := time.Now().UTC().Add(-2 * time.Second)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(baseTS, 20, 1))})
	waitCondition(t, "kiosk ready", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available
	})

	// Responder goroutine:
	// - maintenance_start -> ACTIVE (seq=2)
	// - refill #1 -> seq=3
	// - maintenance_end #1 -> sends an ordinary ACTIVE health frame BEFORE sending maintenance_end_ack (RELEASE_PENDING)
	// - maintenance_release #1 -> rejects with ACTIVE (simulating invalidated calibration!)
	// - refill #2 -> seq=4
	// - maintenance_end #2 -> RELEASE_PENDING (seq=4)
	// - maintenance_release #2 -> NONE (seq=4)
	endCount := 0
	relCount := 0
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "maintenance_start":
				h := healthyKioskFrame(baseTS.Add(500*time.Millisecond), 0, 2)
				h.InventoryCalibrated = false
				h.PaperTrayStatus = "UNKNOWN"
				h.MaintenanceActive = true
				h.MaintenanceSessionID = m.MaintenanceSessionID
				h.MaintenanceState = contracts.MaintenanceActive
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_start_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
					OK: true, InventorySeq: 2, Health: &h,
				})
			case "refill":
				seq := uint64(3)
				sheets := 50
				if m.Sheets != nil && *m.Sheets == 65 {
					seq = 4
					sheets = 65
				}
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(sheets), InventorySeq: seq,
				})
			case "maintenance_end":
				endCount++
				if endCount == 1 {
					// Ordinary ACTIVE telemetry frame arriving while maintenance_end is in-flight (ENDING)!
					hRace := healthyKioskFrame(baseTS.Add(900*time.Millisecond), 50, 3)
					hRace.MaintenanceActive = true
					hRace.MaintenanceSessionID = m.MaintenanceSessionID
					hRace.MaintenanceState = contracts.MaintenanceActive
					_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hRace})

					// Now send the actual maintenance_end_ack (RELEASE_PENDING).
					hRel := healthyKioskFrame(baseTS.Add(1000*time.Millisecond), 50, 3)
					hRel.MaintenanceActive = true
					hRel.MaintenanceSessionID = m.MaintenanceSessionID
					hRel.MaintenanceState = contracts.MaintenanceReleasePending
					hRel.LastCompletedMaintenanceSession = m.MaintenanceSessionID
					hRel.LastCompletedMaintenanceInvSeq = 3
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_end_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceReleasePending,
						OK: true, InventorySeq: 3, Health: &hRel,
					})
				} else {
					hRel := healthyKioskFrame(baseTS.Add(1500*time.Millisecond), 65, 4)
					hRel.MaintenanceActive = true
					hRel.MaintenanceSessionID = m.MaintenanceSessionID
					hRel.MaintenanceState = contracts.MaintenanceReleasePending
					hRel.LastCompletedMaintenanceSession = m.MaintenanceSessionID
					hRel.LastCompletedMaintenanceInvSeq = 4
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_end_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceReleasePending,
						OK: true, InventorySeq: 4, Health: &hRel,
					})
				}
			case "maintenance_release":
				relCount++
				if relCount == 1 {
					// Simulate invalidated calibration during RELEASE_PENDING -> returns ACTIVE!
					hRev := healthyKioskFrame(baseTS.Add(1100*time.Millisecond), 0, 3)
					hRev.InventoryCalibrated = false
					hRev.PaperTrayStatus = "UNKNOWN"
					hRev.MaintenanceActive = true
					hRev.MaintenanceSessionID = m.MaintenanceSessionID
					hRev.MaintenanceState = contracts.MaintenanceActive
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_release_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
						OK: false, InventorySeq: 3, Error: "calibration invalidated", Health: &hRev,
					})
				} else {
					hDone := healthyKioskFrame(baseTS.Add(1500*time.Millisecond), 65, 4)
					hDone.MaintenanceState = contracts.MaintenanceNone
					hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
					hDone.LastCompletedMaintenanceInvSeq = 4
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "maintenance_release_ack", RequestID: m.RequestID,
						MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
						OK: true, InventorySeq: 4, Health: &hDone,
					})
					return
				}
			}
		}
	}()

	mActive, err := hub.StartMaintenance(ctx, kioskID, "att1")
	if err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 50, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance(1): %v", err)
	}

	// EndMaintenance #1: in-flight ACTIVE telemetry must NOT revert ENDING -> ACTIVE;
	// then maintenance_release #1 reverts RELEASE_PENDING -> ACTIVE due to invalidated calibration.
	if _, err := hub.EndMaintenance(ctx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected EndMaintenance(1) to return error when Pi reverted invalidated release prep to ACTIVE")
	}
	if mRev, _ := st.GetKioskMaintenance(ctx, kioskID); mRev == nil || mRev.State != contracts.MaintenanceActive || mRev.LastCalibratedSeq != 0 {
		t.Fatalf("expected Cloud reverted to ACTIVE with cleared LastCalibratedSeq, got %+v", mRev)
	}

	// Recalibrate (65 sheets, seq=4) and EndMaintenance #2 (with equal-timestamp hDone == hRel!).
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 65, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance(2): %v", err)
	}
	mDone, err := hub.EndMaintenance(ctx, kioskID, mActive.SessionID)
	if err != nil {
		t.Fatalf("EndMaintenance(2): %v", err)
	}
	if mDone.State != contracts.MaintenanceNone {
		t.Fatalf("expected NONE after recalibration and release, got %+v", mDone)
	}
	if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); !dec.Available || dec.EffectiveStock != 65 {
		t.Fatalf("expected kiosk available with 65 sheets, got %+v", dec)
	}
}


func TestPackageC2_EqualTimestampMaintAckPreservesHardwareSafetyDowngrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_eq_clamp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-eqclamp"
	if _, err := st.CreateKiosk(ctx, kioskID, "Clamp Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	hwTS := time.Now().UTC().Add(-1 * time.Second)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(hwTS, 20, 1))})
	waitCondition(t, "kiosk ready", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available
	})

	// Responder: start -> refill -> end (RELEASE_PENDING at hwTS) -> release (at same hwTS, claiming ExecutionSafe=true).
	releaseTriggered := make(chan struct{})
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "maintenance_start":
				h := healthyKioskFrame(hwTS, 0, 2)
				h.InventoryCalibrated = false
				h.PaperTrayStatus = "UNKNOWN"
				h.MaintenanceActive = true
				h.MaintenanceSessionID = m.MaintenanceSessionID
				h.MaintenanceState = contracts.MaintenanceActive
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_start_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
					OK: true, InventorySeq: 2, Health: &h,
				})
			case "refill":
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(55), InventorySeq: 3,
				})
			case "maintenance_end":
				hRel := healthyKioskFrame(hwTS, 55, 3)
				hRel.MaintenanceActive = true
				hRel.MaintenanceSessionID = m.MaintenanceSessionID
				hRel.MaintenanceState = contracts.MaintenanceReleasePending
				hRel.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hRel.LastCompletedMaintenanceInvSeq = 3
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_end_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceReleasePending,
					OK: true, InventorySeq: 3, Health: &hRel,
				})
			case "maintenance_release":
				close(releaseTriggered)
				// Wait until the test has injected the equal-timestamp hardware safety downgrade.
				hDone := healthyKioskFrame(hwTS, 55, 3)
				hDone.MaintenanceState = contracts.MaintenanceNone
				hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hDone.LastCompletedMaintenanceInvSeq = 3
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_release_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 3, Health: &hDone,
				})
				return
			}
		}
	}()

	mActive, err := hub.StartMaintenance(ctx, kioskID, "att1")
	if err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 55, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance: %v", err)
	}

	// Inject a hardware safety downgrade at hwTS BEFORE EndMaintenance runs.
	hDowngrade := healthyKioskFrame(hwTS, 55, 3)
	hDowngrade.ExecutionSafe = false
	hDowngrade.ExecutionSafetyReason = "safety barrier tripped"
	hDowngrade.PaperJam = true
	hDowngrade.EvaluatedHealth = contracts.EvaluatedHealthFault
	hDowngrade.MaintenanceActive = true
	hDowngrade.MaintenanceSessionID = mActive.SessionID
	hDowngrade.MaintenanceState = contracts.MaintenanceActive
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hDowngrade})
	waitCondition(t, "hardware downgrade recorded", func() bool {
		hub.mu.RLock()
		s := hub.sessions[kioskID]
		hub.mu.RUnlock()
		if s == nil {
			return false
		}
		s.healthMu.Lock()
		defer s.healthMu.Unlock()
		return s.latestHealth != nil && !s.latestHealth.health.ExecutionSafe && s.latestHealth.health.PaperJam
	})

	// Directly exercise EndMaintenance -> RELEASE_PENDING -> maintenance_release_ack at the SAME hwTS
	// (bypassing EndMaintenance's pre-check by authorizing RELEASE_PENDING and calling sendAndAwaitMaintenanceRelease).
	if _, err := st.BeginMaintenanceEnd(ctx, kioskID, mActive.SessionID, "op-clamp-1"); err != nil {
		t.Fatalf("BeginMaintenanceEnd: %v", err)
	}
	if _, err := st.AuthorizeMaintenanceRelease(ctx, kioskID, mActive.SessionID, "op-clamp-1", 3); err != nil {
		t.Fatalf("AuthorizeMaintenanceRelease: %v", err)
	}
	hub.mu.RLock()
	sess := hub.sessions[kioskID]
	hub.mu.RUnlock()
	if _, err := hub.sendAndAwaitMaintenanceRelease(ctx, kioskID, sess, mActive.SessionID); err != nil {
		t.Fatalf("sendAndAwaitMaintenanceRelease: %v", err)
	}
	<-releaseTriggered

	// Maintenance finalized to NONE, BUT revoked ExecutionSafe and PaperJam at hwTS MUST be preserved!
	if mDone, _ := st.GetKioskMaintenance(ctx, kioskID); mDone == nil || mDone.State != contracts.MaintenanceNone {
		t.Fatalf("expected maintenance NONE, got %+v", mDone)
	}
	if _, hCur, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available || hCur.ExecutionSafe || !hCur.PaperJam {
		t.Fatalf("equal-timestamp maintenance ack must NOT erase hardware downgrade; dec=%+v health=%+v", dec, hCur)
	}

	// Fresh verified telemetry (hwTS + 500ms) subsequently restores readiness.
	hFresh := healthyKioskFrame(hwTS.Add(500*time.Millisecond), 55, 3)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hFresh})
	waitCondition(t, "fresh telemetry restores availability", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available && dec.EffectiveStock == 55
	})
}

func TestPackageC2_EndUncertainPreservedAgainstActiveTelemetryAndResolvedByDelayedExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2_end_uncertain_delayed.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-c2-delayed-end"
	if _, err := st.CreateKiosk(ctx, kioskID, "Delayed End Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	baseTS := time.Now().UTC().Add(-1 * time.Second)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(baseTS, 20, 1))})
	waitCondition(t, "kiosk ready", func() bool {
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return dec.Available
	})

	endCmdSeen := make(chan string, 1)
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "maintenance_start":
				h := healthyKioskFrame(baseTS.Add(100*time.Millisecond), 0, 2)
				h.InventoryCalibrated = false
				h.PaperTrayStatus = "UNKNOWN"
				h.MaintenanceActive = true
				h.MaintenanceSessionID = m.MaintenanceSessionID
				h.MaintenanceState = contracts.MaintenanceActive
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_start_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceActive,
					OK: true, InventorySeq: 2, Health: &h,
				})
			case "refill":
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "refill_ack", RequestID: m.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(80), InventorySeq: 3,
				})
			case "maintenance_end":
				// Drop ack so cloud times out to END_UNCERTAIN, then test sends ACTIVE telemetry followed by delayed RELEASE_PENDING.
				select {
				case endCmdSeen <- m.MaintenanceSessionID:
				default:
				}
			case "maintenance_release":
				hDone := healthyKioskFrame(baseTS.Add(400*time.Millisecond), 80, 3)
				hDone.MaintenanceState = contracts.MaintenanceNone
				hDone.LastCompletedMaintenanceSession = m.MaintenanceSessionID
				hDone.LastCompletedMaintenanceInvSeq = 3
				_ = wsjson.Write(ctx, conn, wireMessage{
					Type: "maintenance_release_ack", RequestID: m.RequestID,
					MaintenanceSessionID: m.MaintenanceSessionID, MaintenanceState: contracts.MaintenanceNone,
					OK: true, InventorySeq: 3, Health: &hDone,
				})
				return
			}
		}
	}()

	mActive, err := hub.StartMaintenance(ctx, kioskID, "att1")
	if err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	if err := hub.SendRefillForMaintenance(ctx, kioskID, 80, mActive.SessionID); err != nil {
		t.Fatalf("SendRefillForMaintenance: %v", err)
	}

	shortCtx, shortCancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer shortCancel()
	if _, err := hub.EndMaintenance(shortCtx, kioskID, mActive.SessionID); err == nil {
		t.Fatal("expected EndMaintenance timeout")
	}
	<-endCmdSeen
	if mUnc, _ := st.GetKioskMaintenance(ctx, kioskID); mUnc == nil || mUnc.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("expected END_UNCERTAIN after timeout, got %+v", mUnc)
	}

	// Ordinary ACTIVE telemetry arrives after timeout -> MUST preserve END_UNCERTAIN!
	hActive := healthyKioskFrame(baseTS.Add(200*time.Millisecond), 80, 3)
	hActive.MaintenanceActive = true
	hActive.MaintenanceSessionID = mActive.SessionID
	hActive.MaintenanceState = contracts.MaintenanceActive
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hActive})
	waitCondition(t, "ordinary ACTIVE health processed while END_UNCERTAIN preserved", func() bool {
		hub.mu.RLock()
		s := hub.sessions[kioskID]
		hub.mu.RUnlock()
		if s == nil {
			return false
		}
		s.healthMu.Lock()
		ts := time.Time{}
		if s.latestHealth != nil {
			ts = s.latestHealth.health.UpdatedAt
		}
		s.healthMu.Unlock()
		return ts.Equal(baseTS.Add(200 * time.Millisecond))
	})
	if mStill, _ := st.GetKioskMaintenance(ctx, kioskID); mStill == nil || mStill.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("ordinary ACTIVE telemetry must NOT revert END_UNCERTAIN, got %+v", mStill)
	}

	// Delayed maintenance_end execution completes on Pi -> RELEASE_PENDING health resolves END_UNCERTAIN -> RELEASE_PENDING -> maintenance_release -> NONE!
	hDelayedRel := healthyKioskFrame(baseTS.Add(300*time.Millisecond), 80, 3)
	hDelayedRel.MaintenanceActive = true
	hDelayedRel.MaintenanceSessionID = mActive.SessionID
	hDelayedRel.MaintenanceState = contracts.MaintenanceReleasePending
	hDelayedRel.LastCompletedMaintenanceSession = mActive.SessionID
	hDelayedRel.LastCompletedMaintenanceInvSeq = 3
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hDelayedRel})

	waitCondition(t, "delayed execution resolved END_UNCERTAIN to NONE", func() bool {
		m, _ := st.GetKioskMaintenance(ctx, kioskID)
		_, _, _, dec := hub.EvaluateKioskAvailability(kioskID)
		return m != nil && m.State == contracts.MaintenanceNone && dec.Available && dec.EffectiveStock == 80
	})
}
