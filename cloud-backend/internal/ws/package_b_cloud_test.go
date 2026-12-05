package ws

import (
	"context"
	"encoding/json"
	"net/http/httptest"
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

func healthyKioskFrame(now time.Time, sheets int, seq uint64) contracts.PrinterHealth {
	return contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        sheets,
		ConfiguredTrayCapacity: 150,
		InventoryCalibrated:    true,
		InventorySeq:           seq,
		ExecutionSafe:          true,
		EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryFreshnessWindow),
		UpdatedAt:              now,
	}
}

func TestPackageB_RefillCorrelation_PendingBlocksDispatch_AndTimeoutInvalidatesSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "pb_ws.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	kioskID := "kiosk-pb-ws"
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	now := time.Now().UTC()
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(now, 50, 1))}); err != nil {
		t.Fatalf("write health: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	// Drain refill requests from conn.
	refillReqs := make(chan wireMessage, 4)
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "refill" {
				refillReqs <- m
			}
		}
	}()

	// 1. Start SendRefill; while pending, dispatch readiness MUST be blocked and ordinary telemetry must NOT resolve it.
	refillErrCh := make(chan error, 1)
	refillCtx, refillCancel := context.WithTimeout(ctx, 2*time.Second)
	defer refillCancel()
	go func() {
		refillErrCh <- hub.SendRefill(refillCtx, kioskID, 80)
	}()

	req := <-refillReqs
	if ready, _ := hub.IsKioskReadyForDispatch(kioskID); ready {
		t.Fatal("pending refill must block IsKioskReadyForDispatch")
	}
	if err := hub.SendJob(ctx, contracts.PrintJobCommand{
		JobID: "job-blocked-by-refill", KioskID: kioskID, DisplayCode: "1111",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}); err == nil {
		t.Fatal("pending refill must block SendJob dispatch")
	}

	// Ordinary telemetry with seq=2 and matching sheets=80 must NOT resolve pending refill.
	hOrd := healthyKioskFrame(time.Now().UTC(), 80, 2)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &hOrd})
	time.Sleep(40 * time.Millisecond)
	select {
	case err := <-refillErrCh:
		t.Fatalf("ordinary telemetry must not resolve pending refill, got err=%v", err)
	default:
	}

	// Mismatched request_id or stale seq must not resolve refill; matching ack resolves it.
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type: "refill_ack", RequestID: "wrong-req", OK: true, Calibrated: true, Sheets: ptrInt(80), InventorySeq: 3,
	})
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-refillErrCh:
		t.Fatalf("mismatched request_id must not resolve refill, got err=%v", err)
	default:
	}

	_ = wsjson.Write(ctx, conn, wireMessage{
		Type: "refill_ack", RequestID: req.RequestID, OK: true, Calibrated: true, Sheets: ptrInt(80), InventorySeq: 3,
	})
	if err := <-refillErrCh; err != nil {
		t.Fatalf("matching refill_ack failed: %v", err)
	}
	if ready, reason := hub.IsKioskReadyForDispatch(kioskID); !ready {
		t.Fatalf("expected kiosk ready after matching refill_ack, got %s", reason)
	}

	// 2. Ambiguous refill timeout invalidates the connection and requires fresh session telemetry.
	shortCtx, shortCancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer shortCancel()
	if err := hub.SendRefill(shortCtx, kioskID, 90); err == nil {
		t.Fatal("expected timeout error on SendRefill")
	}
	if hub.IsConnected(kioskID) {
		t.Fatal("ambiguous refill timeout must invalidate affected connection")
	}
	if _, _, _, ready, _ := hub.EvaluateKioskReadiness(kioskID); ready {
		t.Fatal("kiosk must not be ready after ambiguous refill timeout")
	}
}

func TestPackageB_ProgressUpdatesInventoryBeforeCommitments_RejectsMalformedAndPreservesFreshness(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "pb_ws.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	kioskID := "kiosk-pb-acct"
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	// Create a DISPATCHED order with 2 sheets committed.
	ord := store.Order{
		OrderID: "ord-pb-acct",
		Command: contracts.PrintJobCommand{
			JobID: "job-pb-acct", OrderID: "ord-pb-acct", KioskID: kioskID, DisplayCode: "7777",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusDispatched, TotalPages: 2, TotalSheets: 2, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}
	if err := st.CreateOrder(ctx, ord); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	// Progress before initial health must not establish readiness.
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type: "progress",
		Progress: &contracts.JobProgressEvent{
			JobID: "job-pb-acct", KioskID: kioskID, Status: contracts.JobStatusPrinting,
			PagesPrinted: 1, SheetsPrinted: 1, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: 9, InventoryCalibrated: true, InventorySeq: 1},
		},
	})
	time.Sleep(40 * time.Millisecond)
	if _, _, hasH, ready, _ := hub.EvaluateKioskReadiness(kioskID); hasH || ready {
		t.Fatalf("inventory update before initial verified health must not establish readiness (hasH=%v ready=%v)", hasH, ready)
	}

	// Send initial verified health with old timestamp (4s ago) and seq=1, sheets=9.
	obsTime := time.Now().UTC().Add(-4 * time.Second)
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(obsTime, 9, 1))}); err != nil {
		t.Fatalf("write health: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	_, hBefore, _, _, _ := hub.EvaluateKioskReadiness(kioskID)

	// Read progress_ack messages.
	var acks []wireMessage
	var ackMu sync.Mutex
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "progress_ack" {
				ackMu.Lock()
				acks = append(acks, m)
				ackMu.Unlock()
			}
		}
	}()

	// Malformed inventory (negative sheets) must be rejected without UpdateJobProgress or progress_ack.
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type:           "progress",
		OutcomeVersion: 1,
		Progress: &contracts.JobProgressEvent{
			JobID: "job-pb-acct", KioskID: kioskID, Status: contracts.JobStatusCompleted,
			PagesPrinted: 2, SheetsPrinted: 2, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: -1, InventoryCalibrated: true, InventorySeq: 2},
		},
	})
	time.Sleep(40 * time.Millisecond)
	ackMu.Lock()
	if len(acks) != 0 {
		t.Fatalf("malformed inventory progress must not be acknowledged, got %+v", acks)
	}
	ackMu.Unlock()

	// Valid terminal completion with seq=2, sheets=8 updates cloud inventory before reducing commitments,
	// and never renews UpdatedAt / freshness.
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type:           "progress",
		OutcomeVersion: 2,
		Progress: &contracts.JobProgressEvent{
			JobID: "job-pb-acct", KioskID: kioskID, Status: contracts.JobStatusCompleted,
			PagesPrinted: 2, SheetsPrinted: 2, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: 8, InventoryCalibrated: true, InventorySeq: 2},
		},
	})
	time.Sleep(50 * time.Millisecond)

	hAfter, ok := hub.LatestHealth(kioskID)
	if !ok || hAfter.EstimatedSheets != 8 || hAfter.InventorySeq != 2 {
		t.Fatalf("expected updated cloud inventory sheets=8 seq=2, got %+v ok=%v", hAfter, ok)
	}
	if !hAfter.UpdatedAt.Equal(hBefore.UpdatedAt) {
		t.Fatalf("inventory update via progress must not renew hardware UpdatedAt: before=%v after=%v", hBefore.UpdatedAt, hAfter.UpdatedAt)
	}
	committed, err := st.GetCommittedPaperSheets(ctx, kioskID, "", time.Now().UTC())
	if err != nil || committed != 0 {
		t.Fatalf("expected committed sheets=0 after completion, got %d err=%v", committed, err)
	}
	ackMu.Lock()
	if len(acks) != 1 || acks[0].OutcomeVersion != 2 {
		t.Fatalf("expected progress_ack for v2, got %+v", acks)
	}
	ackMu.Unlock()

	// Stale inventory replay (seq=1 < 2, sheets=9) must not overwrite newer inventory (sheets=8, seq=2).
	_ = wsjson.Write(ctx, conn, wireMessage{
		Type: "progress",
		Progress: &contracts.JobProgressEvent{
			JobID: "job-pb-acct", KioskID: kioskID, Status: contracts.JobStatusCompleted,
			PagesPrinted: 2, SheetsPrinted: 2, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: 9, InventoryCalibrated: true, InventorySeq: 1},
		},
	})
	time.Sleep(40 * time.Millisecond)
	hAfterStale, _ := hub.LatestHealth(kioskID)
	if hAfterStale.EstimatedSheets != 8 || hAfterStale.InventorySeq != 2 {
		t.Fatalf("stale inventory replay must not overwrite newer inventory, got %+v", hAfterStale)
	}
}

func ptrHealth(h contracts.PrinterHealth) *contracts.PrinterHealth { return &h }
func ptrInt(v int) *int                                            { return &v }
