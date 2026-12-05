package spooler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

func TestPackageB_DurableInventoryRevisions_RestartAndSameCountCalibration(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pkgb_revisions.db")

	st1, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	snap0, err := st1.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snap0.Calibrated || snap0.InventorySeq != 0 {
		t.Fatalf("expected initial uncalibrated seq=0, got %+v", snap0)
	}

	// Same-count calibration must still increment durable inventory_seq.
	snap1, err := st1.CalibratePaperTraySnapshot(ctx, 40)
	if err != nil || !snap1.Calibrated || snap1.EstimatedSheets != 40 || snap1.InventorySeq != 1 {
		t.Fatalf("unexpected snap1: %+v err=%v", snap1, err)
	}
	snap2, err := st1.CalibratePaperTraySnapshot(ctx, 40)
	if err != nil || !snap2.Calibrated || snap2.EstimatedSheets != 40 || snap2.InventorySeq != 2 {
		t.Fatalf("expected same-count calibration to increment seq to 2, got %+v err=%v", snap2, err)
	}

	// Invalidate retains estimated_sheets=40 and increments seq to 3; repeated invalidation does not increment.
	inv1, changed1, err := st1.InvalidatePaperCalibration(ctx)
	if err != nil || !changed1 || inv1.Calibrated || inv1.EstimatedSheets != 40 || inv1.InventorySeq != 3 {
		t.Fatalf("unexpected inv1: %+v changed=%v err=%v", inv1, changed1, err)
	}
	inv2, changed2, err := st1.InvalidatePaperCalibration(ctx)
	if err != nil || changed2 || inv2.Calibrated || inv2.EstimatedSheets != 40 || inv2.InventorySeq != 3 {
		t.Fatalf("expected repeated invalidation not to increment seq, got %+v changed=%v err=%v", inv2, changed2, err)
	}
	_ = st1.Close()

	// Reopen across daemon restart: seq=3, estimated=40, calibrated=false must survive.
	st2, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen state.Open: %v", err)
	}
	defer st2.Close()
	snapRestart, err := st2.GetPaperSupplySnapshot(ctx)
	if err != nil || snapRestart.InventorySeq != 3 || snapRestart.EstimatedSheets != 40 || snapRestart.Calibrated {
		t.Fatalf("expected durable inventory across restart, got %+v err=%v", snapRestart, err)
	}
}

func TestPackageB_DepletionInvalidation_StaleUnknownRetainedCUPS_AndHPMinus3(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_depletion.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if _, err := st.CalibratePaperTraySnapshot(ctx, 25); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	var trayStatusMu sync.Mutex
	trayStatus := "OK"
	var freshObs atomic.Bool
	freshObs.Store(true)
	var trayLevelKnown atomic.Bool
	var trayLevel atomic.Int64
	trayLevel.Store(-3) // HP -3 semantics

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		trayStatusMu.Lock()
		ts := trayStatus
		trayStatusMu.Unlock()
		obs := time.Now().UTC()
		if !freshObs.Load() {
			obs = obs.Add(-30 * time.Second)
		}
		return contracts.PrinterHealth{
			Online:              true,
			State:               "IDLE",
			EvaluatedHealth:     contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission:  contracts.AcceptingJobsAccepting,
			LocalCUPSAdmission:  contracts.AcceptingJobsAccepting,
			PaperTrayStatus:     ts,
			InputTrayLevelKnown: trayLevelKnown.Load(),
			InputTrayLevel:      int(trayLevel.Load()),
			EvidenceFreshness:   contracts.BuildUniformEvidenceFreshness(obs, DefaultTelemetryMaxAge),
			UpdatedAt:           obs,
		}
	}

	// 1. HP -3 semantics + healthy OK keeps calibration valid.
	h1, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if !h1.InventoryCalibrated || h1.EstimatedSheets != 25 {
		t.Fatalf("expected calibrated=true sheets=25 with HP -3, got cal=%v sheets=%d", h1.InventoryCalibrated, h1.EstimatedSheets)
	}

	// 2. Unknown or stale EMPTY telemetry must NOT invalidate calibration.
	trayStatusMu.Lock()
	trayStatus = "UNKNOWN"
	trayStatusMu.Unlock()
	hUnknown, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if !hUnknown.InventoryCalibrated {
		t.Fatal("UNKNOWN tray status must not invalidate calibration")
	}

	freshObs.Store(false)
	trayStatusMu.Lock()
	trayStatus = "EMPTY"
	trayStatusMu.Unlock()
	_, _, _ = client.refreshPrinterHealthTelemetry(ctx)
	snapAfterStale, _ := st.GetPaperSupplySnapshot(ctx)
	if !snapAfterStale.Calibrated {
		t.Fatal("stale EMPTY telemetry must not invalidate calibration")
	}

	// 3. Fresh EMPTY telemetry durably invalidates calibration while retaining 25 internally.
	freshObs.Store(true)
	hEmpty, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if hEmpty.InventoryCalibrated {
		t.Fatal("fresh EMPTY telemetry must invalidate calibration")
	}
	snapAfterEmpty, _ := st.GetPaperSupplySnapshot(ctx)
	if snapAfterEmpty.Calibrated || snapAfterEmpty.EstimatedSheets != 25 {
		t.Fatalf("expected calibrated=false and retained estimate=25, got %+v", snapAfterEmpty)
	}

	// 4. Physical refill without exact-count calibration (tray back to OK) must NOT restore calibrated inventory.
	trayStatusMu.Lock()
	trayStatus = "OK"
	trayStatusMu.Unlock()
	hRefilledPhys, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if hRefilledPhys.InventoryCalibrated {
		t.Fatal("physical paper refill without calibration must not restore calibrated inventory")
	}

	// 5. Harmless retained CUPS paper report (when NativeIPP/SNMP OK) must NOT invalidate calibration.
	if _, err := st.CalibratePaperTraySnapshot(ctx, 30); err != nil {
		t.Fatalf("re-calibrate: %v", err)
	}
	snmpOK := true
	canon := printer.EvaluateCanonicalPrinterHealth(printer.CanonicalHealthInput{
		EvalTime: time.Now().UTC(),
		CUPSState: &printer.IPPPrinterStateResult{
			EndpointReachable: true, QueueAccessible: true, State: "idle",
			AcceptingJobs: printer.AcceptingJobsAccepting, RawReasons: []string{"media-empty-report"},
			ObservedAt: time.Now().UTC(),
		},
		CUPSQueried: true,
		IPP: printer.IPPPrinterStateResult{
			EndpointReachable: true, QueueAccessible: true, State: "idle",
			AcceptingJobs: printer.AcceptingJobsAccepting, MediaEmpty: false, ObservedAt: time.Now().UTC(),
		},
		RequireNativeIPP: true, RequireCUPS: true, RequireIPP: true,
		SNMP: printer.SNMPObservation{
			Available: true, ObservedAt: time.Now().UTC(),
		},
		SNMPValid: &snmpOK, SNMPQueried: true, RequireSNMP: true, MaxSourceAge: DefaultTelemetryMaxAge, ConfiguredTrayCapacity: 150,
	})
	if canon.PaperTrayStatus == "EMPTY" {
		t.Fatalf("harmless retained CUPS paper report must not produce EMPTY status, got %q", canon.PaperTrayStatus)
	}
}

func TestPackageB_ConcurrentCalibrationAndDepletion_AndSafeCalibrationGuards(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_conc.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if _, err := st.CalibratePaperTraySnapshot(ctx, 10); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	startedPoller := make(chan struct{})
	releasePoller := make(chan struct{})
	var blockOnce sync.Once
	var trayStatus atomic.Value
	trayStatus.Store("EMPTY")

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-conc", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		blockOnce.Do(func() {
			close(startedPoller)
			<-releasePoller
		})
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus:   trayStatus.Load().(string),
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
			UpdatedAt:         now,
		}
	}

	// Seed initial fresh non-empty sample so calibration has fresh evidence.
	setHealthySnapshot(client, time.Now().UTC())
	// Start telemetry cycle that observes EMPTY, pause it mid-flight, calibrate to 50, then release poller.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = client.refreshPrinterHealthTelemetry(ctx)
	}()
	<-startedPoller
	if _, err := st.CalibratePaperTraySnapshot(ctx, 50); err != nil {
		t.Fatalf("concurrent CalibratePaperTraySnapshot: %v", err)
	}
	close(releasePoller)
	<-done

	snap, _ := st.GetPaperSupplySnapshot(ctx)
	if !snap.Calibrated || snap.EstimatedSheets != 50 {
		t.Fatalf("obsolete pre-calibration EMPTY observation must not invalidate newer calibration, got %+v", snap)
	}

	// Reject positive calibration against confirmed physical depletion (EMPTY), allow zero-sheet calibration.
	setHealthySnapshot(client, time.Now().UTC())
	client.snapshotMu.Lock()
	client.latestSnap.Health.PaperTrayStatus = "EMPTY"
	nowObs := time.Now().UTC()
	client.latestSnap.Health.EvidenceFreshness = contracts.BuildUniformEvidenceFreshness(nowObs, DefaultTelemetryMaxAge)
	client.latestSnap.Health.UpdatedAt = nowObs
	client.latestSnap.AcquiredAt = nowObs
	client.snapshotMu.Unlock()

	// Direct calibration check via wsjson client/server pair:
	var acks []wireMessage
	var ackMu sync.Mutex
	ackDone := make(chan struct{}, 2)
	ackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil && m.Type == "refill_ack" {
				ackMu.Lock()
				acks = append(acks, m)
				ackMu.Unlock()
				ackDone <- struct{}{}
			}
		}
	}))
	defer ackSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(ackSrv.URL, "http")
	cConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cConn.CloseNow()
	client.connMu.Lock()
	client.conn = cConn
	client.connMu.Unlock()

	pos := 20
	client.handleRefillMessage(ctx, cConn, wireMessage{Type: "refill", RequestID: "req-pos", Sheets: &pos})
	zero := 0
	client.handleRefillMessage(ctx, cConn, wireMessage{Type: "refill", RequestID: "req-zero", Sheets: &zero})
	for i := 0; i < 2; i++ {
		select {
		case <-ackDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for refill_ack %d", i+1)
		}
	}

	ackMu.Lock()
	defer ackMu.Unlock()
	if len(acks) != 2 {
		t.Fatalf("expected 2 refill_acks, got %d", len(acks))
	}
	if acks[0].OK {
		t.Fatalf("expected positive refill against EMPTY rejected, got %+v", acks[0])
	}
	if !acks[1].OK || acks[1].Sheets == nil || *acks[1].Sheets != 0 {
		t.Fatalf("expected zero-sheet refill to succeed, got %+v", acks[1])
	}
	// Zero-sheet calibration must not make kiosk available.
	hZero := client.CurrentHealthSnapshot(ctx)
	if avail := contracts.EvaluateHealthAvailability(hZero, time.Now().UTC(), DefaultTelemetryMaxAge); avail.Available {
		t.Fatalf("zero-sheet calibration must not make kiosk available: %+v", avail)
	}
}

func TestPackageB_ProgressOutcomeReplayAndAck_AttachAuthoritativeInventoryWithoutRefreshingFreshness(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_progress_inv.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	initSnap, err := st.CalibratePaperTraySnapshot(ctx, 10)
	if err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	var msgs []wireMessage
	var msgMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil {
				msgMu.Lock()
				msgs = append(msgs, m)
				msgMu.Unlock()
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	client, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-pb-prog", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.connMu.Lock()
	client.conn = conn
	client.connMu.Unlock()

	oldObs := time.Now().UTC().Add(-2 * time.Second)
	setHealthySnapshot(client, oldObs)
	client.snapshotMu.RLock()
	beforeUpdatedAt := client.latestSnap.Health.UpdatedAt
	client.snapshotMu.RUnlock()

	cmd := contracts.PrintJobCommand{
		JobID: "job-pb-1", OrderID: "ord-pb-1", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pb-prog", DisplayCode: "7001", DownloadURL: "http://127.0.0.1:1/a.pdf",
		SHA256Checksum: strings.Repeat("a", 64), TotalPages: 2, TotalSheets: 2, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	if err := st.BeginJobSpooling(ctx, cmd.JobID); err != nil {
		t.Fatalf("BeginJobSpooling: %v", err)
	}

	// 1. job_ack attaches inventory snapshot.
	client.sendJobAck(ctx, contracts.JobProgressEvent{
		JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusSpooling, Timestamp: time.Now().UTC(),
	})

	// 2. Normal progress attaches committed inventory snapshot (10 -> 9, seq+1) without renewing freshness.
	pages, sheets := 0, 0
	if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 1, &pages, &sheets) {
		t.Fatal("recordPhysicalSheetProgress failed")
	}
	client.snapshotMu.RLock()
	afterUpdatedAt := client.latestSnap.Health.UpdatedAt
	client.snapshotMu.RUnlock()
	if !afterUpdatedAt.Equal(beforeUpdatedAt) {
		t.Fatalf("inventory change must not refresh hardware UpdatedAt: before=%v after=%v", beforeUpdatedAt, afterUpdatedAt)
	}

	// 3. Terminal completion attaches committed inventory snapshot (9 -> 8, seq+2).
	client.completeJob(ctx, cmd)

	// 4. Durable outcome replay attaches committed inventory snapshot.
	if !client.syncPendingOutcomes(ctx, conn) {
		t.Fatal("syncPendingOutcomes failed")
	}

	time.Sleep(50 * time.Millisecond)
	msgMu.Lock()
	defer msgMu.Unlock()
	if len(msgs) < 4 {
		t.Fatalf("expected at least 4 wire messages (job_ack, progress, complete, replay), got %d", len(msgs))
	}
	for i, m := range msgs {
		if m.Progress == nil || m.Progress.Inventory == nil {
			t.Fatalf("message %d (%s) missing authoritative inventory snapshot", i, m.Type)
		}
		if m.Progress.Inventory.InventorySeq < initSnap.InventorySeq {
			t.Fatalf("message %d inventory_seq regressed: %+v", i, m.Progress.Inventory)
		}
	}
	lastInv := msgs[len(msgs)-1].Progress.Inventory
	if lastInv.EstimatedSheets != 8 || !lastInv.InventoryCalibrated || lastInv.InventorySeq != initSnap.InventorySeq+2 {
		t.Fatalf("unexpected final inventory snapshot: %+v (initSeq=%d)", lastInv, initSnap.InventorySeq)
	}
}
