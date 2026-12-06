package ws

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-unpaid-c2",
		Command: contracts.PrintJobCommand{
			JobID: "job-unpaid-c2", OrderID: "ord-unpaid-c2", KioskID: kioskID, DisplayCode: "1234",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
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
	time.Sleep(40 * time.Millisecond)
	if mStill, _ := st.GetKioskMaintenance(ctx, kioskID); mStill.State != contracts.MaintenanceEndUncertain {
		t.Fatalf("uncorrelated NONE telemetry must not release END_UNCERTAIN, got %+v", mStill)
	}
	if _, _, _, dec := hub.EvaluateKioskAvailability(kioskID); dec.Available {
		t.Fatalf("kiosk must remain unavailable while END_UNCERTAIN, got %+v", dec)
	}

	// Correlated NONE telemetry with LastCompletedMaintenanceSession + post-start InvSeq resolves END_UNCERTAIN -> NONE.
	hClean := healthyKioskFrame(time.Now().UTC(), 60, 3)
	hClean.MaintenanceState = contracts.MaintenanceNone
	hClean.LastCompletedMaintenanceSession = mActive.SessionID
	hClean.LastCompletedMaintenanceInvSeq = 3
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hClean})
	time.Sleep(40 * time.Millisecond)

	mFinal, _ := st.GetKioskMaintenance(ctx, kioskID)
	if mFinal.State != contracts.MaintenanceNone {
		t.Fatalf("expected reconciled NONE after correlated Pi completion evidence, got %+v", mFinal)
	}
	if _, _, _, decision := hub.EvaluateKioskAvailability(kioskID); !decision.Available || decision.EffectiveStock != 60 {
		t.Fatalf("expected kiosk available with 60 sheets after maintenance end, got %+v", decision)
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
	if _, err := st.CompleteMaintenanceEnd(ctx, kioskID, mActive.SessionID, "stale-op-id"); err == nil {
		t.Fatal("expected CompleteMaintenanceEnd rejected for stale opID")
	}
}
