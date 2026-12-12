package spooler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gosnmp/gosnmp"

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
	// Start telemetry cycle that observes EMPTY, pause it mid-flight, launch concurrent calibration,
	// verify calibration serializes behind acqMu, then release poller.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = client.refreshPrinterHealthTelemetry(ctx)
	}()
	<-startedPoller
	refillDone := make(chan struct{})
	go func() {
		defer close(refillDone)
		client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-conc", Sheets: ptrIntSpooler(50)})
	}()
	select {
	case <-refillDone:
		t.Fatal("handleRefillMessage must serialize behind active inventory observation acqMu")
	case <-time.After(30 * time.Millisecond):
	}
	close(releasePoller)
	<-done
	<-refillDone

	snap, _ := st.GetPaperSupplySnapshot(ctx)
	if snap.Calibrated {
		t.Fatalf("expected serialized EMPTY observation to invalidate calibration and block positive refill, got %+v", snap)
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
		KioskID: "kiosk-pb-prog", DisplayCode: "7001", DownloadURL: "/api/k/kiosk-pb-prog/orders/ord-pb-1/jobs/job-pb-1/pdf",
		SHA256Checksum: strings.Repeat("a", 64), TotalPages: 2, TotalSheets: 2, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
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

func TestPackageB_ProgressFailsClosedOnInventoryReadFailure(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_fail_closed.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}

	var msgMu sync.Mutex
	var msgs []wireMessage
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
		CloudURL: wsURL, KioskID: "kiosk-pb-fc", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.connMu.Lock()
	client.conn = conn
	client.connMu.Unlock()

	cmd := contracts.PrintJobCommand{
		JobID: "job-pb-fc", OrderID: "ord-pb-fc", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pb-fc", DisplayCode: "7002", DownloadURL: "/api/k/kiosk-pb-fc/orders/ord-pb-fc/jobs/job-pb-fc/pdf",
		SHA256Checksum: strings.Repeat("b", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	if err := st.BeginJobSpooling(ctx, cmd.JobID); err != nil {
		t.Fatalf("BeginJobSpooling: %v", err)
	}
	client.completeJob(ctx, cmd)

	// Close store so GetPaperSupplySnapshot fails, and reset recorded messages from setup.
	_ = st.Close()
	time.Sleep(30 * time.Millisecond)
	msgMu.Lock()
	msgs = nil
	msgMu.Unlock()

	client.sendJobAck(ctx, contracts.JobProgressEvent{
		JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusSpooling, Timestamp: time.Now().UTC(),
	})
	client.sendProgressWithVersion(ctx, contracts.JobProgressEvent{
		JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusPrinting, Timestamp: time.Now().UTC(),
	}, 0)
	if synced := client.syncPendingOutcomes(ctx, conn); synced {
		t.Fatal("expected syncPendingOutcomes to fail closed when inventory snapshot read fails")
	}

	time.Sleep(40 * time.Millisecond)
	msgMu.Lock()
	defer msgMu.Unlock()
	if len(msgs) != 0 {
		t.Fatalf("expected zero wire messages when inventory read fails, got %d (%+v)", len(msgs), msgs)
	}
}

func TestPackageB_CurrentHealthSnapshot_ConsistentInventoryTriple(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_triple.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	calSnap, err := st.CalibratePaperTraySnapshot(ctx, 30)
	if err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}
	cmd := contracts.PrintJobCommand{
		JobID: "job-pb-triple", OrderID: "ord-pb-triple", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pb-triple", DisplayCode: "7003", DownloadURL: "/api/k/kiosk-pb-triple/orders/ord-pb-triple/jobs/job-pb-triple/pdf",
		SHA256Checksum: strings.Repeat("c", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	if err := st.RecordSheetProgress(ctx, contracts.JobProgressEvent{
		JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusPrinting,
		PagesPrinted: 1, SheetsPrinted: 1, Timestamp: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RecordSheetProgress: %v", err)
	}

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-triple", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	setHealthySnapshot(client, time.Now().UTC())

	snap := client.CurrentHealthSnapshot(ctx)
	if snap.EstimatedSheets != 29 || !snap.InventoryCalibrated || snap.InventorySeq != calSnap.InventorySeq+1 {
		t.Fatalf("inconsistent inventory triple in CurrentHealthSnapshot: sheets=%d cal=%v seq=%d (want 29, true, %d)",
			snap.EstimatedSheets, snap.InventoryCalibrated, snap.InventorySeq, calSnap.InventorySeq+1)
	}
}

func TestPackageB_PendingInventoryInvalidation_PersistsAcrossReadsAndBlocksCalibration(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	stFail, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_inv_fail.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore(fail): %v", err)
	}
	stGood, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_inv_good.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore(good): %v", err)
	}
	defer stGood.Close()

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-inv", StateStore: stFail, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "EMPTY", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	// Close stFail so InvalidatePaperCalibration fails during refreshPrinterHealthTelemetry.
	_ = stFail.Close()
	client.refreshPrinterHealthTelemetry(ctx)

	if !client.isPersistenceBlocked() {
		t.Fatal("expected persistence to be blocked after failed depletion invalidation")
	}
	// Unrelated persistence read barrier clear must NOT clear pendingInventoryInvalidation.
	client.setPersistenceReadBarrier(nil)
	if !client.isPersistenceBlocked() {
		t.Fatal("setPersistenceReadBarrier(nil) must not clear pendingInventoryInvalidation")
	}

	// Swap in healthy store and verify calibration is still blocked while invalidation obligation is pending.
	client.cfg.StateStore = stGood
	client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-blocked", Sheets: ptrIntSpooler(20)})
	if snap, err := stGood.GetPaperSupplySnapshot(ctx); err != nil || !snap.Calibrated || snap.EstimatedSheets != 150 {
		t.Fatalf("expected calibration blocked while pendingInventoryInvalidation active, got %+v err=%v", snap, err)
	}

	// Retry obligation succeeds and clears block, persisting Calibrated=false.
	if _, ok := client.retryPendingInventoryInvalidation(ctx); !ok {
		t.Fatal("expected retryPendingInventoryInvalidation to succeed with healthy store")
	}
	if client.isPersistenceBlocked() {
		t.Fatal("expected persistence block cleared after successful invalidation retry")
	}
	if snap, err := stGood.GetPaperSupplySnapshot(ctx); err != nil || snap.Calibrated {
		t.Fatalf("expected Calibrated=false persisted after retry, got %+v err=%v", snap, err)
	}
}

func TestPackageB_RestartAfterCommittedDepletionInvalidation_RemainsUncalibrated(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pkgb_restart_inv.db")

	st1, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	if _, _, err := st1.InvalidatePaperCalibration(ctx); err != nil {
		t.Fatalf("InvalidatePaperCalibration: %v", err)
	}
	_ = st1.Close()

	st2, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen state.Open: %v", err)
	}
	defer st2.Close()

	client2, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-restart", StateStore: st2, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client2.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	client2.refreshPrinterHealthTelemetry(ctx)
	snap := client2.CurrentHealthSnapshot(ctx)
	if snap.InventoryCalibrated || snap.PaperTrayStatus != "UNKNOWN" {
		t.Fatalf("expected uncalibrated UNKNOWN after restart + physical OK refill, got cal=%v tray=%q",
			snap.InventoryCalibrated, snap.PaperTrayStatus)
	}
}

func TestPackageB_DepletionConcurrentWithConsumption_StillInvalidates(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_conc_dep.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	cmd := contracts.PrintJobCommand{
		JobID: "job-pb-conc", OrderID: "ord-pb-conc", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pb-conc", DisplayCode: "7004", DownloadURL: "/api/k/kiosk-pb-conc/orders/ord-pb-conc/jobs/job-pb-conc/pdf",
		SHA256Checksum: strings.Repeat("d", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-conc", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Simulate RecordSheetProgress advancing InventorySeq concurrently while healthPoller observes EMPTY
	// within the same calibrationEpoch.
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		if err := st.RecordSheetProgress(ctx, contracts.JobProgressEvent{
			JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusPrinting,
			PagesPrinted: 1, SheetsPrinted: 1, Timestamp: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("RecordSheetProgress: %v", err)
		}
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "EMPTY", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	client.refreshPrinterHealthTelemetry(ctx)
	snap, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snap.Calibrated {
		t.Fatalf("expected EMPTY depletion concurrent with sheet consumption to invalidate calibration, got %+v", snap)
	}
}

func ptrIntSpooler(v int) *int { return &v }

type failingInventoryGuardStore struct {
	StateStore
	failBegin         atomic.Bool
	writeBeforeFail   atomic.Bool
	beginCalled       atomic.Bool
	failEnd           atomic.Bool
	failHas           atomic.Bool
	failResolve       atomic.Bool
	failGetIncomplete atomic.Bool
}

func (f *failingInventoryGuardStore) GetIncompleteJobs(ctx context.Context) ([]state.StoredJob, error) {
	if f.failGetIncomplete.Load() {
		return nil, errors.New("injected get incomplete jobs failure")
	}
	return f.StateStore.GetIncompleteJobs(ctx)
}

func (f *failingInventoryGuardStore) BeginInventoryObservation(ctx context.Context) error {
	f.beginCalled.Store(true)
	if f.failBegin.Load() {
		if f.writeBeforeFail.Load() {
			_ = f.StateStore.BeginInventoryObservation(ctx)
		}
		return errors.New("injected begin inventory observation failure")
	}
	return f.StateStore.BeginInventoryObservation(ctx)
}

func (f *failingInventoryGuardStore) EndInventoryObservation(ctx context.Context) error {
	if f.failEnd.Load() {
		return errors.New("injected end inventory observation failure")
	}
	return f.StateStore.EndInventoryObservation(ctx)
}

func (f *failingInventoryGuardStore) HasPendingInventoryObservation(ctx context.Context) (bool, error) {
	if f.failHas.Load() {
		return false, errors.New("injected has pending inventory observation failure")
	}
	return f.StateStore.HasPendingInventoryObservation(ctx)
}

func (f *failingInventoryGuardStore) ResolveInventoryObservationWithInvalidation(ctx context.Context) (state.PaperSupplySnapshot, bool, error) {
	if f.failResolve.Load() {
		return state.PaperSupplySnapshot{}, false, errors.New("injected resolve inventory observation failure")
	}
	return f.StateStore.ResolveInventoryObservationWithInvalidation(ctx)
}

func TestPackageB_DurableObservationGuard_FailedInvalidation_AndRestartWithPhysicalRefill(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pkgb_guard_restart.db")

	st1, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	calSnap, err := st1.CalibratePaperTraySnapshot(ctx, 40)
	if err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	wrapped1 := &failingInventoryGuardStore{StateStore: st1}
	wrapped1.failResolve.Store(true)

	client1, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-guard", StateStore: wrapped1, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(1): %v", err)
	}
	client1.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "EMPTY", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	// 1. Confirmed depletion followed by failed invalidation: guard stays 1 in SQLite and blocks persistence.
	client1.refreshPrinterHealthTelemetry(ctx)
	if !client1.isPersistenceBlocked() {
		t.Fatal("expected persistence blocked after failed depletion invalidation")
	}
	if pending, err := st1.HasPendingInventoryObservation(ctx); err != nil || !pending {
		t.Fatalf("expected unresolved durable guard=true in SQLite after failed invalidation, got pending=%v err=%v", pending, err)
	}
	_ = st1.Close()

	// 2. Daemon restart before invalidation succeeds + physical paper replenishment ("OK") before restart.
	st2, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen state.Open: %v", err)
	}
	defer st2.Close()

	client2, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-guard", StateStore: st2, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(2): %v", err)
	}
	if pending, err := st2.HasPendingInventoryObservation(ctx); err != nil || pending {
		t.Fatalf("expected startup reconciliation to resolve durable guard, got pending=%v err=%v", pending, err)
	}
	snapAfterRestart, err := st2.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapAfterRestart.Calibrated || snapAfterRestart.EstimatedSheets != 40 || snapAfterRestart.InventorySeq <= calSnap.InventorySeq {
		t.Fatalf("expected startup guard resolution to invalidate calibration while preserving estimate=40 and bumping seq, got %+v (prevSeq=%d)", snapAfterRestart, calSnap.InventorySeq)
	}

	// Physical replenishment ("OK") after restart must not restore calibration.
	client2.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}
	client2.refreshPrinterHealthTelemetry(ctx)
	h := client2.CurrentHealthSnapshot(ctx)
	if h.InventoryCalibrated || h.PaperTrayStatus != "UNKNOWN" {
		t.Fatalf("physical replenishment alone must not restore calibration, got cal=%v tray=%q", h.InventoryCalibrated, h.PaperTrayStatus)
	}
}

func TestPackageB_DurableObservationGuard_StartupPersistenceFailure_AndCleanRestart(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pkgb_guard_startup.db")

	st, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	calSnap, err := st.CalibratePaperTraySnapshot(ctx, 42)
	if err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}
	_ = st.Close()

	// 1. Clean restart with no unresolved guard preserves valid calibration and revision.
	stClean, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen clean: %v", err)
	}
	clientClean, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-clean", StateStore: stClean, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(clean): %v", err)
	}
	if clientClean.isPersistenceBlocked() {
		t.Fatal("clean restart with no unresolved guard must not block persistence")
	}
	snapClean, err := stClean.GetPaperSupplySnapshot(ctx)
	if err != nil || !snapClean.Calibrated || snapClean.EstimatedSheets != 42 || snapClean.InventorySeq != calSnap.InventorySeq {
		t.Fatalf("clean restart must preserve valid calibration, got %+v (want %+v) err=%v", snapClean, calSnap, err)
	}

	// 2. Startup persistence failure with unresolved guard fails closed.
	if err := stClean.BeginInventoryObservation(ctx); err != nil {
		t.Fatalf("BeginInventoryObservation: %v", err)
	}
	wrappedFail := &failingInventoryGuardStore{StateStore: stClean}
	wrappedFail.failResolve.Store(true)
	clientFail, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-failstart", StateStore: wrappedFail, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(fail): %v", err)
	}
	if !clientFail.isPersistenceBlocked() {
		t.Fatal("startup persistence failure with unresolved guard must fail closed (isPersistenceBlocked=true)")
	}
	clientFail.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-fail-start", Sheets: ptrIntSpooler(10)})
	if snapAfterRefill, _ := stClean.GetPaperSupplySnapshot(ctx); snapAfterRefill.EstimatedSheets != 42 {
		t.Fatalf("calibration must be blocked after startup guard failure, got %+v", snapAfterRefill)
	}
	_ = stClean.Close()
}

func TestPackageB_DurableObservationGuard_InterruptedBeginAndRecovery_AndCapacityPreserve(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_guard_rec.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if _, err := st.CalibratePaperTraySnapshot(ctx, 90); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	wrapped := &failingInventoryGuardStore{StateStore: st}
	wrapped.failBegin.Store(true)

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-rec", StateStore: wrapped, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	pollerCalled := atomic.Bool{}
	var inputTrayCap atomic.Int64
	inputTrayCap.Store(150)
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		pollerCalled.Store(true)
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
			InputTrayCapacityKnown: true, InputTrayCapacity: int(inputTrayCap.Load()),
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	beforeFail, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot beforeFail: %v", err)
	}
	if pendBefore, err := st.HasPendingInventoryObservation(ctx); err != nil || pendBefore {
		t.Fatalf("expected clear durable guard before failure, got pend=%v err=%v", pendBefore, err)
	}

	// 1. Guard establishment failure with durable guard confirmed clear fails closed
	// without acquiring hardware observation and without arming pending invalidation.
	blockedH, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if pollerCalled.Load() {
		t.Fatal("hardware observation must not be acquired when guard establishment fails")
	}
	if blockedH.EvaluatedHealth != contracts.EvaluatedHealthUnverified || blockedH.InventoryCalibrated || client.isPersistenceBlocked() {
		t.Fatalf("expected fail-closed unverified/uncalibrated state without persistence block on clear guard, got %+v blocked=%v", blockedH, client.isPersistenceBlocked())
	}
	if dec := contracts.EvaluateHealthAvailability(blockedH, time.Now().UTC(), DefaultTelemetryMaxAge); dec.Available {
		t.Fatalf("expected failed acquisition to block customer availability, got %+v", dec)
	}
	if okAdm, _ := canAcceptFreshPhysicalAdmission(blockedH); okAdm {
		t.Fatal("expected local physical admission gate to reject failed acquisition snapshot")
	}
	if okSnapAdm, _ := canAcceptFreshPhysicalAdmission(client.CurrentHealthSnapshot(ctx)); okSnapAdm {
		t.Fatal("expected local physical admission gate to reject current failed acquisition snapshot")
	}

	// Refill attempt while failed acquisition snapshot is current must be rejected and leave SQLite unchanged.
	client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-fail-refill", Sheets: ptrIntSpooler(75)})

	afterFail, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot afterFail: %v", err)
	}
	pendAfterFail, err := st.HasPendingInventoryObservation(ctx)
	if err != nil {
		t.Fatalf("HasPendingInventoryObservation afterFail: %v", err)
	}
	if afterFail.EstimatedSheets != beforeFail.EstimatedSheets || afterFail.Calibrated != beforeFail.Calibrated ||
		afterFail.InventorySeq != beforeFail.InventorySeq || pendAfterFail {
		t.Fatalf("expected SQLite durable state unchanged after failed Begin & rejected refill: before=%+v after=%+v pend=%v", beforeFail, afterFail, pendAfterFail)
	}

	// 2. Recovery on next cycle preserves durable calibration, estimated sheets=90, and inventory_seq.
	wrapped.failBegin.Store(false)
	client.refreshPrinterHealthTelemetry(ctx)
	if client.isPersistenceBlocked() {
		t.Fatal("expected persistence block cleared after successful recovery cycle")
	}
	afterRecov, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot afterRecov: %v", err)
	}
	pendAfterRecov, err := st.HasPendingInventoryObservation(ctx)
	if err != nil {
		t.Fatalf("HasPendingInventoryObservation afterRecov: %v", err)
	}
	if afterRecov.EstimatedSheets != beforeFail.EstimatedSheets || !afterRecov.Calibrated ||
		afterRecov.InventorySeq != beforeFail.InventorySeq || pendAfterRecov {
		t.Fatalf("expected SQLite durable state unchanged after recovery: before=%+v after=%+v pend=%v", beforeFail, afterRecov, pendAfterRecov)
	}
	hRecovered := client.CurrentHealthSnapshot(ctx)
	if !hRecovered.InventoryCalibrated || hRecovered.EstimatedSheets != 90 {
		t.Fatalf("expected recovery to preserve calibration and estimate=90, got cal=%v sheets=%d", hRecovered.InventoryCalibrated, hRecovered.EstimatedSheets)
	}
	if okAdm, admReason := canAcceptFreshPhysicalAdmission(hRecovered); !okAdm {
		t.Fatalf("expected local physical admission restored after recovery, got %s", admReason)
	}
	if dec := contracts.EvaluateHealthAvailability(hRecovered, time.Now().UTC(), DefaultTelemetryMaxAge); !dec.Available {
		t.Fatalf("expected availability restored after recovery without recalibration, got %+v", dec)
	}

	// 3. After authorized refill to 90 sheets (while cap=150) followed by capacity shrinking to 40,
	// CurrentHealthSnapshot preserves authoritative EstimatedSheets=90 while EvaluateHealthAvailability caps EffectiveStock=40.
	client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-cap-90", Sheets: ptrIntSpooler(90)})
	inputTrayCap.Store(40)
	client.refreshPrinterHealthTelemetry(ctx)
	h := client.CurrentHealthSnapshot(ctx)
	if !h.InventoryCalibrated || h.EstimatedSheets != 90 {
		t.Fatalf("expected CurrentHealthSnapshot to preserve authoritative durable EstimatedSheets=90, got cal=%v sheets=%d", h.InventoryCalibrated, h.EstimatedSheets)
	}
	decision := contracts.EvaluateHealthAvailability(h, time.Now().UTC(), DefaultTelemetryMaxAge)
	if !decision.Available || decision.EffectiveStock != 40 {
		t.Fatalf("expected EvaluateHealthAvailability to cap customer-admissible EffectiveStock=40, got %+v", decision)
	}
}

func TestPackageB_AcqMuSerializesReconciliationAndCalibrationDuringActiveAcquisition(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_acq_serial.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if _, err := st.CalibratePaperTraySnapshot(ctx, 30); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

	startedPoller := make(chan struct{})
	releasePoller := make(chan struct{})
	var blockOnce sync.Once

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-acq-serial", StateStore: st, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	setHealthySnapshot(client, time.Now().UTC())
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		blockOnce.Do(func() {
			close(startedPoller)
			<-releasePoller
		})
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	// 1. Start active acquisition holding acqMu with inventory_observation_pending = 1.
	acqDone := make(chan struct{})
	go func() {
		defer close(acqDone)
		client.refreshPrinterHealthTelemetry(ctx)
	}()
	<-startedPoller

	if pending, err := st.HasPendingInventoryObservation(ctx); err != nil || !pending {
		t.Fatalf("expected active acquisition to hold durable guard=true, got pending=%v err=%v", pending, err)
	}

	// 2. Concurrent retryPendingInventoryInvalidation and handleRefillMessage must block on acqMu.
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		client.retryPendingInventoryInvalidation(ctx)
	}()
	refillDone := make(chan struct{})
	go func() {
		defer close(refillDone)
		client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-serial-55", Sheets: ptrIntSpooler(55)})
	}()

	select {
	case <-reconcileDone:
		t.Fatal("retryPendingInventoryInvalidation must block on acqMu during active acquisition")
	case <-refillDone:
		t.Fatal("handleRefillMessage must block on acqMu during active acquisition")
	case <-time.After(40 * time.Millisecond):
	}

	// Release active acquisition; all three serialize cleanly.
	close(releasePoller)
	<-acqDone
	<-reconcileDone
	<-refillDone

	if pending, err := st.HasPendingInventoryObservation(ctx); err != nil || pending {
		t.Fatalf("expected guard resolved after serialized completion, got pending=%v err=%v", pending, err)
	}
	snap, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil || !snap.Calibrated || snap.EstimatedSheets != 55 {
		t.Fatalf("expected serialized calibration to 55 sheets to succeed cleanly, got %+v err=%v", snap, err)
	}
}

func TestPackageB_EndInventoryObservationFailure_ArmsPersistenceUncertaintyAfterPriorResolution(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_end_fail.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	wrapped := &failingInventoryGuardStore{StateStore: st}
	wrapped.failBegin.Store(true)

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-end-fail", StateStore: wrapped, CUPSQueue: "HPTank",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
		}
	}

	// 1. Prior obligation armed via failed BeginInventoryObservation after durable guard was written.
	wrapped.writeBeforeFail.Store(true)
	client.refreshPrinterHealthTelemetry(ctx)
	wrapped.writeBeforeFail.Store(false)
	if !client.isPersistenceBlocked() {
		t.Fatal("expected persistence blocked after failed BeginInventoryObservation with durable guard pending")
	}

	// 2. Prior obligation resolves cleanly, then new cycle's EndInventoryObservation fails.
	wrapped.failBegin.Store(false)
	wrapped.failEnd.Store(true)
	h, _, _ := client.refreshPrinterHealthTelemetry(ctx)

	if !client.isPersistenceBlocked() {
		t.Fatal("EndInventoryObservation failure must arm unresolved persistence uncertainty")
	}
	if h.InventoryCalibrated {
		t.Fatal("EndInventoryObservation failure must not publish calibrated availability")
	}
	if pending, err := st.HasPendingInventoryObservation(ctx); err != nil || !pending {
		t.Fatalf("expected guard to remain pending in SQLite after EndInventoryObservation failure, got pending=%v err=%v", pending, err)
	}
}

func TestPackageB_InventoryObservationGuard_GracefulShutdown(t *testing.T) {
	t.Run("healthy_observation_completes_and_clears_guard_on_shutdown", func(t *testing.T) {
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "pkgb_shutdown_healthy.db")
		st, err := openCalibratedTestStore(t, dbPath)
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}
		beforeSnap, err := st.GetPaperSupplySnapshot(context.Background())
		if err != nil {
			t.Fatalf("GetPaperSupplySnapshot: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-ok", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			// Cancel context during cycle after hardware evidence is acquired.
			cancel()
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}

		client.refreshPrinterHealthTelemetry(ctx)
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected inventory_observation_pending=false after healthy shutdown cycle, got pending=%v err=%v", pending, err)
		}
		afterSnap, err := st.GetPaperSupplySnapshot(context.Background())
		if err != nil {
			t.Fatalf("GetPaperSupplySnapshot after: %v", err)
		}
		if !afterSnap.Calibrated || afterSnap.EstimatedSheets != beforeSnap.EstimatedSheets || afterSnap.InventorySeq != beforeSnap.InventorySeq {
			t.Fatalf("expected preserved calibration/sheets/seq (%+v), got %+v", beforeSnap, afterSnap)
		}
		_ = st.Close()

		// Reopen store to verify next startup preserves calibration.
		st2, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("state.Open reopen: %v", err)
		}
		defer st2.Close()
		reopenSnap, err := st2.GetPaperSupplySnapshot(context.Background())
		if err != nil || !reopenSnap.Calibrated || reopenSnap.EstimatedSheets != 10 {
			t.Fatalf("expected preserved calibration on restart, got snap=%+v err=%v", reopenSnap, err)
		}
	})

	t.Run("paper_empty_observation_invalidates_calibration_on_shutdown", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_shutdown_empty.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}
		beforeSnap, _ := st.GetPaperSupplySnapshot(context.Background())

		ctx, cancel := context.WithCancel(context.Background())
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-empty", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			cancel()
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "ERROR", EvaluatedHealth: contracts.EvaluatedHealthFault,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				PaperTrayStatus: "EMPTY", ConfiguredTrayCapacity: 150,
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}

		client.refreshPrinterHealthTelemetry(ctx)
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected guard resolved on paper-empty shutdown cycle, got pending=%v err=%v", pending, err)
		}
		afterSnap, _ := st.GetPaperSupplySnapshot(context.Background())
		if afterSnap.Calibrated || afterSnap.InventorySeq != beforeSnap.InventorySeq+1 {
			t.Fatalf("expected calibration invalidated and seq incremented, got %+v (before=%+v)", afterSnap, beforeSnap)
		}
	})

	t.Run("incomplete_observation_keeps_guard_pending_on_shutdown", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_shutdown_incomplete.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-inc", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			cancel()
			return contracts.PrinterHealth{
				Online: false, State: "UNKNOWN", EvaluatedHealth: contracts.EvaluatedHealthUnverified,
				PaperTrayStatus: "UNKNOWN", ConfiguredTrayCapacity: 150,
				ErrorMessage: "context canceled",
			}
		}

		client.refreshPrinterHealthTelemetry(ctx)
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || !pending {
			t.Fatalf("expected incomplete canceled observation to leave guard pending, got pending=%v err=%v", pending, err)
		}
		if !client.isPersistenceBlocked() {
			t.Fatal("expected pending invalidation protection armed after incomplete canceled observation")
		}

		// Subsequent healthy observation must NOT silently clear the unresolved obligation or restore calibration.
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}
		hNext := client.CheckPrinterHealth(context.Background())
		if hNext.InventoryCalibrated {
			t.Fatal("subsequent observation must not preserve/restore calibration after unresolved cancellation")
		}
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected pending invalidation retry to resolve guard, got pending=%v err=%v", pending, err)
		}
	})

	t.Run("cancellation_during_hardware_acquisition_completes_safely", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_shutdown_hwacq.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}
		beforeSnap, _ := st.GetPaperSupplySnapshot(context.Background())

		ctx, cancel := context.WithCancel(context.Background())
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-hwacq", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			MockCUPSState: func(acqCtx context.Context, q string) (printer.IPPPrinterStateResult, error) {
				cancel()
				return testHealthyCUPSState(acqCtx, q)
			},
			MockIPPState:   testHealthyIPPState,
			MockSNMPHealth: testHealthySNMPHealth,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		h := client.CheckPrinterHealth(ctx)
		if !h.InventoryCalibrated || h.EstimatedSheets != 10 {
			t.Fatalf("expected preserved calibration and 10 sheets, got cal=%v sheets=%d", h.InventoryCalibrated, h.EstimatedSheets)
		}
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected guard cleared after bounded acquisition completion, got pending=%v err=%v", pending, err)
		}
		afterSnap, _ := st.GetPaperSupplySnapshot(context.Background())
		if !afterSnap.Calibrated || afterSnap.EstimatedSheets != beforeSnap.EstimatedSheets || afterSnap.InventorySeq != beforeSnap.InventorySeq {
			t.Fatalf("expected unchanged supply snapshot (%+v), got %+v", beforeSnap, afterSnap)
		}
	})

	t.Run("cancellation_during_persistence_clears_guard", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_shutdown_persist.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		wrapped := &cancelOnEndGuardStore{Store: st, onEnd: cancel}
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-persist", StateStore: wrapped, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}

		client.CheckPrinterHealth(ctx)
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected guard cleared when canceled during persistence, got pending=%v err=%v", pending, err)
		}
		snap, err := st.GetPaperSupplySnapshot(context.Background())
		if err != nil || !snap.Calibrated || snap.EstimatedSheets != 10 {
			t.Fatalf("expected preserved calibration/10 sheets, got snap=%+v err=%v", snap, err)
		}
	})

	t.Run("pre_canceled_context_does_not_start_observation", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_shutdown_precanceled.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()
		if err := st.ResetPaperTray(context.Background(), 10); err != nil {
			t.Fatalf("ResetPaperTray: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-shutdown-pre", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		client.refreshPrinterHealthTelemetry(ctx)
		if pending, err := st.HasPendingInventoryObservation(context.Background()); err != nil || pending {
			t.Fatalf("expected pre-canceled context not to start observation, got pending=%v err=%v", pending, err)
		}
	})
}

type cancelOnEndGuardStore struct {
	*state.Store
	onEnd func()
}

func (s *cancelOnEndGuardStore) EndInventoryObservation(ctx context.Context) error {
	if s.onEnd != nil {
		s.onEnd()
	}
	return s.Store.EndInventoryObservation(ctx)
}

func TestPackageB_PreAcquisitionGuardPolicy_AndInvalidationLogging(t *testing.T) {
	ctx := context.Background()

	mkHealthyPoller := func() func(context.Context, int) contracts.PrinterHealth {
		return func(context.Context, int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting, LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				PaperTrayStatus: "OK", ConfiguredTrayCapacity: 150,
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}
	}

	t.Run("pre_canceled_ctx_preserves_sqlite_calibration_and_skips_hardware", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "precancel.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.CalibratePaperTraySnapshot(ctx, 25); err != nil {
			t.Fatal(err)
		}
		before, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}

		wrapped := &failingInventoryGuardStore{StateStore: st}
		var pollerCalled atomic.Bool
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-precancel", StateStore: wrapped, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.healthPoller = func(ctx context.Context, sheets int) contracts.PrinterHealth {
			pollerCalled.Store(true)
			return mkHealthyPoller()(ctx, sheets)
		}

		cancCtx, cancel := context.WithCancel(ctx)
		cancel()
		h, _, _ := client.refreshPrinterHealthTelemetry(cancCtx)
		if wrapped.beginCalled.Load() {
			t.Fatal("BeginInventoryObservation must not be attempted on already-canceled context")
		}
		if pollerCalled.Load() {
			t.Fatal("hardware acquisition must not run on already-canceled context")
		}
		if h.EvaluatedHealth != contracts.EvaluatedHealthUnverified || h.InventoryCalibrated {
			t.Fatalf("expected unverified/uncalibrated snapshot on canceled ctx, got %+v", h)
		}
		if client.isPersistenceBlocked() {
			t.Fatal("pre-canceled context must not arm pendingInventoryInvalidation")
		}
		after, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !after.Calibrated || after.EstimatedSheets != 25 || after.InventorySeq != before.InventorySeq {
			t.Fatalf("expected SQLite calibration preserved, before=%+v after=%+v", before, after)
		}
		// Next healthy cycle restores availability without recalibration.
		h2, _, _ := client.refreshPrinterHealthTelemetry(ctx)
		if dec := contracts.EvaluateHealthAvailability(h2, time.Now().UTC(), DefaultTelemetryMaxAge); !dec.Available {
			t.Fatalf("expected READY restored on next cycle, got %+v", dec)
		}
	})

	t.Run("begin_failure_after_durable_write_retains_invalidation_and_logs", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "begin_written.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.CalibratePaperTraySnapshot(ctx, 42); err != nil {
			t.Fatal(err)
		}

		wrapped := &failingInventoryGuardStore{StateStore: st}
		wrapped.failBegin.Store(true)
		wrapped.writeBeforeFail.Store(true)

		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-begin-written", StateStore: wrapped, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.healthPoller = mkHealthyPoller()

		client.refreshPrinterHealthTelemetry(ctx)
		if !client.isPersistenceBlocked() {
			t.Fatal("expected pendingInventoryInvalidation armed when guard=1 was durably written")
		}
		if pend, err := st.HasPendingInventoryObservation(ctx); err != nil || !pend {
			t.Fatalf("expected durable guard=1 in SQLite, got pend=%v err=%v", pend, err)
		}

		wrapped.failBegin.Store(false)
		wrapped.writeBeforeFail.Store(false)
		client.refreshPrinterHealthTelemetry(ctx)
		after, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if after.Calibrated || after.EstimatedSheets != 42 {
			t.Fatalf("expected conservative invalidation preserving sheets=42, got %+v", after)
		}
	})

	t.Run("has_pending_verification_failure_is_fail_closed", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "has_fail.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.CalibratePaperTraySnapshot(ctx, 30); err != nil {
			t.Fatal(err)
		}

		before, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}

		wrapped := &failingInventoryGuardStore{StateStore: st}
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-has-fail", StateStore: wrapped, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.healthPoller = mkHealthyPoller()

		client.persistenceMu.Lock()
		startupFailed := client.startupRecoveryFailed
		client.persistenceMu.Unlock()
		if startupFailed || client.isPersistenceBlocked() {
			t.Fatalf("expected clean startup without recovery failure or persistence block, got startupFailed=%v blocked=%v", startupFailed, client.isPersistenceBlocked())
		}

		// Enable runtime Begin and HasPending failures only after NewClient succeeds.
		wrapped.failBegin.Store(true)
		wrapped.failHas.Store(true)

		client.refreshPrinterHealthTelemetry(ctx)
		if !client.isPersistenceBlocked() {
			t.Fatal("expected fail-closed persistence block when HasPendingInventoryObservation fails at runtime")
		}
		wrapped.failBegin.Store(false)
		wrapped.failHas.Store(false)
		client.refreshPrinterHealthTelemetry(ctx)
		after, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if after.Calibrated || after.InventorySeq != before.InventorySeq+1 {
			t.Fatalf("expected recovery to invalidate calibration exactly once (seq %d -> %d), got %+v", before.InventorySeq, before.InventorySeq+1, after)
		}
	})

	t.Run("existing_invalidation_obligation_not_cleared_by_later_begin_failure", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "preserve_obl.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.CalibratePaperTraySnapshot(ctx, 18); err != nil {
			t.Fatal(err)
		}

		wrapped := &failingInventoryGuardStore{StateStore: st}
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-preserve-obl", StateStore: wrapped, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.healthPoller = mkHealthyPoller()

		// Arm an existing invalidation obligation with originating reason and simulate resolve failure.
		wrapped.failResolve.Store(true)
		client.setPendingInventoryInvalidation(true, "originating depletion reason")
		// Even if BeginInventoryObservation fails with clear guard, obligation and originating reason must remain intact.
		wrapped.failBegin.Store(true)
		client.acqMu.Lock()
		_, _, _, _, _, _, guardOK := client.acquireTelemetryCycleLocked(ctx, true)
		client.acqMu.Unlock()
		if guardOK {
			t.Fatal("expected guardOK=false on BeginInventoryObservation failure")
		}
		if !client.isPersistenceBlocked() {
			t.Fatal("existing invalidation obligation must not be cleared")
		}
		client.persistenceMu.Lock()
		gotReason := client.pendingInventoryInvalidReason
		client.persistenceMu.Unlock()
		if gotReason != "originating depletion reason" {
			t.Fatalf("expected originating reason preserved, got %q", gotReason)
		}
		// Once resolve succeeds, the originating reason is used in invalidation.
		wrapped.failResolve.Store(false)
		wrapped.failBegin.Store(false)
		client.refreshPrinterHealthTelemetry(ctx)
		after, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if after.Calibrated {
			t.Fatalf("expected originating obligation to invalidate calibration on recovery, got %+v", after)
		}
	})

	t.Run("fresh_depletion_invalidates_exactly_once_across_repeated_polls", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "deplete_once.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.CalibratePaperTraySnapshot(ctx, 12); err != nil {
			t.Fatal(err)
		}
		before, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}

		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-deplete-once", StateStore: st, CUPSQueue: "HPTank",
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err != nil {
			t.Fatal(err)
		}
		client.healthPoller = func(context.Context, int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: false, State: "ERROR", EvaluatedHealth: contracts.EvaluatedHealthFault,
				PaperTrayStatus: "EMPTY", ConfiguredTrayCapacity: 150,
				BlockingReasons:   []contracts.HealthReason{{Code: "paper_empty", Source: "snmp", Message: "SNMP detected paper empty"}},
				EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, 6*time.Second), UpdatedAt: now,
			}
		}

		client.refreshPrinterHealthTelemetry(ctx)
		after1, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		client.refreshPrinterHealthTelemetry(ctx)
		after2, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if after1.Calibrated || after1.InventorySeq != before.InventorySeq+1 {
			t.Fatalf("expected single invalidation seq %d -> %d, got %+v", before.InventorySeq, before.InventorySeq+1, after1)
		}
		if after2.InventorySeq != after1.InventorySeq {
			t.Fatalf("expected repeated depletion not to increment seq again: %d vs %d", after1.InventorySeq, after2.InventorySeq)
		}
	})
}

type p7cSNMPSession struct {
	errBytes  []byte
	trayLevel int32
}

func (s *p7cSNMPSession) Close() error { return nil }
func (s *p7cSNMPSession) Get(oids []string) (*gosnmp.SnmpPacket, error) {
	vars := make([]gosnmp.SnmpPDU, 0, len(oids))
	for _, oid := range oids {
		switch strings.TrimPrefix(oid, ".") {
		case "1.3.6.1.2.1.25.3.2.1.5.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: 2})
		case "1.3.6.1.2.1.25.3.5.1.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: 3})
		case "1.3.6.1.2.1.25.3.5.1.2.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: s.errBytes})
		case "1.3.6.1.2.1.43.8.2.1.9.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
		case "1.3.6.1.2.1.43.8.2.1.10.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Integer, Value: int(s.trayLevel)})
		default:
			vars = append(vars, gosnmp.SnmpPDU{Name: oid, Type: gosnmp.NoSuchObject})
		}
	}
	return &gosnmp.SnmpPacket{Variables: vars}, nil
}
func (s *p7cSNMPSession) Walk(rootOid string, walkFn gosnmp.WalkFunc) error {
	switch strings.TrimPrefix(rootOid, ".") {
	case "1.3.6.1.2.1.25.3.2.1", "1.3.6.1.2.1.25.3.2.1.5":
		return walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: 2})
	case "1.3.6.1.2.1.25.3.5.1":
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: 3})
		return walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: s.errBytes})
	case "1.3.6.1.2.1.43.8.2.1":
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
		return walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Integer, Value: int(s.trayLevel)})
	case "1.3.6.1.2.1.43.18.1.1":
		return nil
	default:
		return nil
	}
}

func TestPackageB_IdleMediaConflict_PreservesCalibration_AndRecovery(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pkgb_p7c.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if _, err := st.CalibratePaperTraySnapshot(ctx, 9); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}
	initSnap, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var ippConflict atomic.Bool
	var genuineEmpty atomic.Bool

	wrapped := &failingInventoryGuardStore{StateStore: st}
	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pb-p7c", StateStore: wrapped,
		CUPSQueue: "HPTankTest", SNMPTarget: "169.254.83.201",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			if genuineEmpty.Load() {
				return &p7cSNMPSession{errBytes: []byte{0x40}, trayLevel: 0}, nil
			}
			return &p7cSNMPSession{errBytes: []byte{0x00}, trayLevel: -3}, nil
		},
		MockCUPSState: func(ctx context.Context, q string) (printer.IPPPrinterStateResult, error) {
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"),
				printer.CapabilitySourceCUPSQueue, q, "ipp://localhost:631/printers/"+q,
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
		MockIPPState: func(ctx context.Context, q string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"
			if genuineEmpty.Load() {
				raw = "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-error\n"
			} else if ippConflict.Load() {
				raw = "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw), printer.CapabilitySourceNativeIPP, q, "ipp://169.254.83.201:631/ipp/print",
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1-2. Introduce qualifying idle media conflict while calibrated with 9 sheets.
	ippConflict.Store(true)
	hConflict, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	// 3. Availability, hardware fault latch, and refill remain blocked.
	if hConflict.EvaluatedHealth != contracts.EvaluatedHealthFault || hConflict.PaperTrayStatus != "EMPTY" || !client.isHardwareFaultActive() {
		t.Fatalf("expected FAULT/EMPTY with fault latch active during conflict, got health=%s tray=%s latch=%v", hConflict.EvaluatedHealth, hConflict.PaperTrayStatus, client.isHardwareFaultActive())
	}
	if dec := contracts.EvaluateHealthAvailability(hConflict, time.Now().UTC(), DefaultTelemetryMaxAge); dec.Available {
		t.Fatalf("expected printing availability blocked during media conflict, got %+v", dec)
	}
	if okAdmit, admitReason := client.canAdmitFreshPhysicalSubmission(ctx); okAdmit {
		t.Fatalf("expected canAdmitFreshPhysicalSubmission(ctx)=false during media conflict, got true (%s)", admitReason)
	}
	client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: "req-p7c-block", Sheets: ptrIntSpooler(20)})

	// 4. Confirm SQLite sheets=9, calibrated=true, seq unchanged, pending=0.
	snap1, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pend1, err := st.HasPendingInventoryObservation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap1.EstimatedSheets != 9 || !snap1.Calibrated || snap1.InventorySeq != initSnap.InventorySeq || pend1 {
		t.Fatalf("expected SQLite preserved (9, true, seq=%d, pend=false), got %+v pend=%v", initSnap.InventorySeq, snap1, pend1)
	}

	// 5-6. Restore healthy observations; availability stays blocked during first 2 cycles, READY returns on 3rd.
	ippConflict.Store(false)
	for i := 0; i < 2; i++ {
		hStep, _, _ := client.refreshPrinterHealthTelemetry(ctx)
		if dec := contracts.EvaluateHealthAvailability(hStep, time.Now().UTC(), DefaultTelemetryMaxAge); dec.Available || !client.isHardwareFaultActive() {
			t.Fatalf("recovery cycle %d/3 must keep availability blocked and latch active, got avail=%+v latch=%v", i+1, dec, client.isHardwareFaultActive())
		}
	}
	hCycle3, _, _ := client.refreshPrinterHealthTelemetry(ctx)
	if client.isHardwareFaultActive() {
		t.Fatal("expected hardware fault latch cleared after 3rd healthy cycle")
	}
	if dec := contracts.EvaluateHealthAvailability(hCycle3, time.Now().UTC(), DefaultTelemetryMaxAge); !dec.Available || dec.EffectiveStock != 9 {
		t.Fatalf("expected READY with 9 sheets after 3rd healthy cycle without recalibration, got %+v", dec)
	}
	if okAdmit, admitReason := client.canAdmitFreshPhysicalSubmission(ctx); !okAdmit {
		t.Fatalf("expected canAdmitFreshPhysicalSubmission(ctx)=true after 3rd healthy cycle, got false (%s)", admitReason)
	}

	// Helper to ensure calibrated 9-sheet baseline before each independent invalidation scenario.
	ensureCalibratedBaseline := func(reqID string) state.PaperSupplySnapshot {
		t.Helper()
		ippConflict.Store(false)
		genuineEmpty.Store(false)
		for i := 0; i < 3; i++ {
			client.refreshPrinterHealthTelemetry(ctx)
		}
		client.handleRefillMessage(ctx, nil, wireMessage{Type: "refill", RequestID: reqID, Sheets: ptrIntSpooler(9)})
		s, err := st.GetPaperSupplySnapshot(ctx)
		if err != nil {
			t.Fatalf("GetPaperSupplySnapshot: %v", err)
		}
		if !s.Calibrated || s.EstimatedSheets != 9 {
			t.Fatalf("expected calibrated=true sheets=9 before scenario %s, got %+v", reqID, s)
		}
		return s
	}

	// 8a. Active job in activeJobs cannot use the idle preservation exception.
	beforeActive := ensureCalibratedBaseline("req-p7c-active")
	ippConflict.Store(true)
	client.activeMu.Lock()
	client.activeJobs["job-active-p7c"] = true
	client.activeMu.Unlock()
	client.refreshPrinterHealthTelemetry(ctx)
	client.activeMu.Lock()
	delete(client.activeJobs, "job-active-p7c")
	client.activeMu.Unlock()
	snapActive, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapActive.Calibrated || snapActive.InventorySeq != beforeActive.InventorySeq+1 {
		t.Fatalf("expected activeJobs conflict to invalidate calibration once, got %+v (before=%+v)", snapActive, beforeActive)
	}

	// 8b. Live print monitor without activeJobs entry cannot use the idle preservation exception.
	beforeMonitor := ensureCalibratedBaseline("req-p7c-mon")
	ippConflict.Store(true)
	client.monitoredMu.Lock()
	client.monitoredJobs["job-mon-p7c"] = true
	client.monitoredMu.Unlock()
	client.refreshPrinterHealthTelemetry(ctx)
	client.monitoredMu.Lock()
	delete(client.monitoredJobs, "job-mon-p7c")
	client.monitoredMu.Unlock()
	snapMon, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapMon.Calibrated || snapMon.InventorySeq != beforeMonitor.InventorySeq+1 {
		t.Fatalf("expected live monitor conflict to invalidate calibration once, got %+v (before=%+v)", snapMon, beforeMonitor)
	}

	// 8c. Unresolved durable print job without activeJobs or live monitor cannot use the exception.
	beforeDurableJob := ensureCalibratedBaseline("req-p7c-durjob")
	unresolvedCmd := contracts.PrintJobCommand{
		JobID: "job-unresolved-p7c", OrderID: "ord-unresolved-p7c", KioskID: "kiosk-pb-p7c",
		DownloadURL: "/api/k/kiosk-pb-p7c/orders/ord-unresolved-p7c/jobs/job-unresolved-p7c/pdf",
		SHA256Checksum: "abc", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex,
		StartFromPage: 1, SourcePageCount: 1, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO", ColorMode: "BW",
	}
	if err := st.SaveJob(ctx, unresolvedCmd, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	ippConflict.Store(true)
	client.refreshPrinterHealthTelemetry(ctx)
	snapDurJob, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapDurJob.Calibrated || snapDurJob.InventorySeq != beforeDurableJob.InventorySeq+1 {
		t.Fatalf("expected unresolved durable job conflict to invalidate calibration once, got %+v (before=%+v)", snapDurJob, beforeDurableJob)
	}
	if err := st.UpdateProgress(ctx, contracts.JobProgressEvent{
		JobID: unresolvedCmd.JobID, OrderID: unresolvedCmd.OrderID, Status: contracts.JobStatusCompleted, PagesPrinted: 1, SheetsPrinted: 1,
	}); err != nil {
		t.Fatalf("UpdateProgress: %v", err)
	}

	// 8d. GetIncompleteJobs failure must deny preservation and invalidate calibration once.
	beforeIncErr := ensureCalibratedBaseline("req-p7c-incerr")
	ippConflict.Store(true)
	wrapped.failGetIncomplete.Store(true)
	client.refreshPrinterHealthTelemetry(ctx)
	wrapped.failGetIncomplete.Store(false)
	snapIncErr, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapIncErr.Calibrated || snapIncErr.InventorySeq != beforeIncErr.InventorySeq+1 {
		t.Fatalf("expected GetIncompleteJobs failure to invalidate calibration once, got %+v (before=%+v)", snapIncErr, beforeIncErr)
	}

	// 10. Previously invalidated calibration is never restored automatically when healthy returns.
	ippConflict.Store(false)
	for i := 0; i < 3; i++ {
		client.refreshPrinterHealthTelemetry(ctx)
	}
	snapStillUncal, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if snapStillUncal.Calibrated {
		t.Fatal("previously invalidated calibration must never be restored automatically")
	}

	// 9. Failed guard clearing retains conservative invalidation behavior.
	beforeEndFail := ensureCalibratedBaseline("req-p7c-recal")
	ippConflict.Store(true)
	wrapped.failEnd.Store(true)
	client.refreshPrinterHealthTelemetry(ctx)
	if !client.isPersistenceBlocked() {
		t.Fatal("expected failed EndInventoryObservation during media conflict to arm persistence block")
	}
	wrapped.failEnd.Store(false)
	client.refreshPrinterHealthTelemetry(ctx)
	afterEndFail, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if afterEndFail.Calibrated || afterEndFail.InventorySeq != beforeEndFail.InventorySeq+1 {
		t.Fatalf("expected conservative invalidation after EndInventoryObservation failure, got %+v", afterEndFail)
	}

	// 7. Genuine depletion still invalidates calibration exactly once.
	beforeDeplete := ensureCalibratedBaseline("req-p7c-recal2")
	genuineEmpty.Store(true)
	client.refreshPrinterHealthTelemetry(ctx)
	client.refreshPrinterHealthTelemetry(ctx)
	afterDeplete, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil {
		t.Fatalf("GetPaperSupplySnapshot: %v", err)
	}
	if afterDeplete.Calibrated || afterDeplete.InventorySeq != beforeDeplete.InventorySeq+1 {
		t.Fatalf("expected genuine depletion to invalidate exactly once (seq %d -> %d), got %+v", beforeDeplete.InventorySeq, beforeDeplete.InventorySeq+1, afterDeplete)
	}
}
