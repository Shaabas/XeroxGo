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

func TestPackageB_Cloud_RejectsMissingInventoryJSONFields(t *testing.T) {
	// Zero-value fields explicitly present must succeed; missing keys must fail.
	var validZero contracts.InventorySnapshot
	if err := json.Unmarshal([]byte(`{"estimated_sheets":0,"inventory_calibrated":false,"inventory_seq":0}`), &validZero); err != nil {
		t.Fatalf("expected explicit zero InventorySnapshot to unmarshal, got %v", err)
	}
	for _, raw := range []string{
		`{"inventory_calibrated":true,"inventory_seq":1}`,
		`{"estimated_sheets":5,"inventory_seq":1}`,
		`{"estimated_sheets":5,"inventory_calibrated":true}`,
		`{"estimated_sheets":null,"inventory_calibrated":true,"inventory_seq":1}`,
	} {
		var bad contracts.InventorySnapshot
		if err := json.Unmarshal([]byte(raw), &bad); err == nil {
			t.Fatalf("expected InventorySnapshot unmarshal failure for %s", raw)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_missing_inv.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-miss-inv",
		Command: contracts.PrintJobCommand{
			JobID: "job-miss-inv", OrderID: "ord-miss-inv", KioskID: "kiosk-miss-inv", DisplayCode: "9001",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusDispatched, TotalPages: 2, TotalSheets: 2, PricePaise: 1000,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=kiosk-miss-inv&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	// Send progress missing inventory_seq.
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"progress","progress":{"job_id":"job-miss-inv","kiosk_id":"kiosk-miss-inv","status":"PRINTING","pages_printed":1,"sheets_printed":1,"inventory":{"estimated_sheets":9,"inventory_calibrated":true}}}`)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	order, err := st.GetOrder(ctx, "ord-miss-inv")
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if order.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected malformed inventory progress to be rejected before updating job, got status=%s", order.Status)
	}
}

func TestPackageB_Cloud_ProgressBeforeInitialHealth_RetainedAcrossOlderHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_prog_first.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-pf",
		Command: contracts.PrintJobCommand{
			JobID: "job-pf", OrderID: "ord-pf", KioskID: "kiosk-pf", DisplayCode: "9002",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("b", 64),
			TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusDispatched, TotalPages: 2, TotalSheets: 2, PricePaise: 1000,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=kiosk-pf&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	if err := wsjson.Write(ctx, conn, wireMessage{
		Type: "progress",
		Progress: &contracts.JobProgressEvent{
			JobID: "job-pf", KioskID: "kiosk-pf", Status: contracts.JobStatusPrinting,
			PagesPrinted: 1, SheetsPrinted: 1, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: 9, InventoryCalibrated: true, InventorySeq: 2},
		},
	}); err != nil {
		t.Fatalf("write progress: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	if _, _, hasHealth, decision := hub.EvaluateKioskAvailability("kiosk-pf"); hasHealth || decision.Available {
		t.Fatalf("progress before initial health must not create synthetic readiness: hasHealth=%v avail=%v", hasHealth, decision.Available)
	}

	// Older initial health (seq=1, sheets=10) arrives after progress (seq=2, sheets=9): progress inventory must win.
	if err := wsjson.Write(ctx, conn, wireMessage{
		Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 10, 1)),
	}); err != nil {
		t.Fatalf("write health: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	h, ok := hub.LatestHealth("kiosk-pf")
	if !ok || h.EstimatedSheets != 9 || h.InventorySeq != 2 {
		t.Fatalf("expected progress inventory (sheets=9, seq=2) retained across older health, got %+v ok=%v", h, ok)
	}
}

func TestPackageB_Cloud_SameRevisionStockIncreaseRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_same_rev.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=kiosk-sr&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	t0 := time.Now().UTC()
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(t0, 10, 1))})
	time.Sleep(30 * time.Millisecond)
	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(t0.Add(time.Second), 15, 1))})
	time.Sleep(30 * time.Millisecond)

	h, ok := hub.LatestHealth("kiosk-sr")
	if !ok || h.EstimatedSheets != 10 || h.InventorySeq != 1 {
		t.Fatalf("same-revision stock increase must be rejected, got sheets=%d seq=%d ok=%v", h.EstimatedSheets, h.InventorySeq, ok)
	}
}

func TestPackageB_Cloud_SendRefillVsSendJobSerialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_serial.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	kioskID := "kiosk-serial"
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 20, 1))})
	time.Sleep(40 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		rCtx, rCancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer rCancel()
		_ = hub.SendRefill(rCtx, kioskID, 30)
	}()
	go func() {
		defer wg.Done()
		_ = hub.SendJob(ctx, contracts.PrintJobCommand{
			JobID: "job-serial", KioskID: kioskID, DisplayCode: "9003",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("c", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		})
	}()
	wg.Wait()
}

func TestPackageB_Cloud_MalformedMatchingRefillAckInvalidatesSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_malformed_ack.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	kioskID := "kiosk-mal-ack"
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: ptrHealth(healthyKioskFrame(time.Now().UTC(), 20, 1))})
	time.Sleep(40 * time.Millisecond)

	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "refill" {
				_ = wsjson.Write(ctx, conn, map[string]interface{}{
					"type":          "refill_ack",
					"request_id":    m.RequestID,
					"ok":            true,
					"calibrated":    false,
					"sheets":        30,
					"inventory_seq": 2,
				})
				return
			}
		}
	}()

	if err := hub.SendRefill(ctx, kioskID, 30); err == nil {
		t.Fatal("expected SendRefill to fail on malformed ok:true refill_ack with calibrated:false")
	}
	time.Sleep(40 * time.Millisecond)
	if hub.IsConnected(kioskID) {
		t.Fatal("expected ambiguous matching refill_ack to invalidate live session")
	}
}

func TestPackageB_Cloud_InvalidatedEstimateExceedingEffectiveCapacity_AllowsTerminalProgress_BlocksAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(t.TempDir(), "pb_cap_term.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if err := st.CreateOrder(ctx, store.Order{
		OrderID: "ord-cap-term",
		Command: contracts.PrintJobCommand{
			JobID: "job-cap-term", OrderID: "ord-cap-term", KioskID: "kiosk-cap-term", DisplayCode: "9004",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("d", 64),
			TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusDispatched, TotalPages: 2, TotalSheets: 2, PricePaise: 1000,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	hub.SetKioskSecret([]byte("test-secret"))
	srv := httptest.NewServer(hub)
	defer srv.Close()

	kioskID := "kiosk-cap-term"
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?kiosk_id=" + kioskID + "&token=test-secret"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	// Kiosk reports ConfiguredTrayCapacity=150, InputTrayCapacityKnown=true, InputTrayCapacity=40 (effective cap 40),
	// and EstimatedSheets=90 (calibrated=true -> customer-admissible stock must be capped at 40).
	h := healthyKioskFrame(time.Now().UTC(), 90, 1)
	h.InputTrayCapacityKnown = true
	h.InputTrayCapacity = 40
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h}); err != nil {
		t.Fatalf("write health: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	_, _, hasH, decision := hub.EvaluateKioskAvailability(kioskID)
	if !hasH || !decision.Available || decision.EffectiveStock != 40 {
		t.Fatalf("expected EffectiveStock capped at 40 (not 90), got hasH=%v decision=%+v", hasH, decision)
	}

	// Now job completes with invalidated estimate=90 (> effective capacity 40): terminal outcome MUST succeed!
	acks := make(chan wireMessage, 4)
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "progress_ack" {
				acks <- m
			}
		}
	}()

	if err := wsjson.Write(ctx, conn, wireMessage{
		Type:           "progress",
		OutcomeVersion: 1,
		Progress: &contracts.JobProgressEvent{
			JobID: "job-cap-term", KioskID: kioskID, Status: contracts.JobStatusCompleted,
			PagesPrinted: 2, SheetsPrinted: 2, Timestamp: time.Now().UTC(),
			Inventory: &contracts.InventorySnapshot{EstimatedSheets: 90, InventoryCalibrated: false, InventorySeq: 2},
		},
	}); err != nil {
		t.Fatalf("write terminal progress: %v", err)
	}

	select {
	case ack := <-acks:
		if !ack.OK || ack.OutcomeVersion != 1 {
			t.Fatalf("expected positive progress_ack for invalidated estimate exceeding effective capacity, got %+v", ack)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for progress_ack")
	}

	order, err := st.GetOrder(ctx, "ord-cap-term")
	if err != nil || order.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected order COMPLETED, got status=%s err=%v", order.Status, err)
	}
	_, _, _, afterDecision := hub.EvaluateKioskAvailability(kioskID)
	if afterDecision.Available || afterDecision.Code != "PAPER_UNKNOWN" {
		t.Fatalf("expected invalidated inventory to remain unavailable (PAPER_UNKNOWN), got %+v", afterDecision)
	}
}

func ptrHealth(h contracts.PrinterHealth) *contracts.PrinterHealth { return &h }
func ptrInt(v int) *int                                            { return &v }
