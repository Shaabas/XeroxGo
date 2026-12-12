package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

func TestSpoolerCanonical_ImmediateStartup_NonOverlapping_AndAgeNotRefreshedOnRead(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_timing.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	var calls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	poller := func(ctx context.Context, sheets int) contracts.PrinterHealth {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		calls.Add(1)
		time.Sleep(60 * time.Millisecond)
		return testHealthyMockHealth(ctx, sheets)
	}

	client, err := NewClient(ClientConfig{
		CloudURL:           "ws://127.0.0.1:1/ws",
		KioskID:            "kiosk-canon-timing",
		StateStore:         st,
		PrinterAddr:        "127.0.0.1:9100",
		DownloadDir:        tmpDir,
		IdleQRContent:      "https://kiosk.test/timing",
		ScreenSink:         func(*image.RGBA) error { return nil },
		HealthPollInterval: 20 * time.Millisecond,
		MockHealth:         poller,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// Must acquire immediately on startup.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if calls.Load() < 1 {
		t.Fatal("expected immediate startup telemetry acquisition")
	}
	if maxInFlight.Load() > 1 {
		t.Fatalf("expected non-overlapping telemetry cycles, got max concurrent=%d", maxInFlight.Load())
	}

	// Cancel Run so the loop stops, then verify cached CurrentHealthSnapshot does not refresh UpdatedAt
	// and expires deterministically past 6s even without loop execution.
	cancel()
	time.Sleep(30 * time.Millisecond)

	s1 := client.CurrentHealthSnapshot(context.Background())
	s2 := client.CurrentHealthSnapshot(context.Background())
	if !s1.UpdatedAt.Equal(s2.UpdatedAt) {
		t.Fatalf("reading cached health must not refresh UpdatedAt: %v vs %v", s1.UpdatedAt, s2.UpdatedAt)
	}

	client.snapshotMu.Lock()
	client.latestSnap.AcquiredAt = time.Now().UTC().Add(-7 * time.Second)
	client.latestSnap.Health.UpdatedAt = client.latestSnap.AcquiredAt
	expiredAt := client.latestSnap.Health.UpdatedAt
	client.snapshotMu.Unlock()

	s3 := client.CurrentHealthSnapshot(context.Background())
	if s3.EvaluatedHealth != contracts.EvaluatedHealthUnverified || s3.Online {
		t.Fatalf("expected stale >6s cached snapshot to expire to UNVERIFIED offline, got %s online=%v", s3.EvaluatedHealth, s3.Online)
	}
	if !s3.UpdatedAt.Equal(expiredAt) {
		t.Fatalf("stale expiration must preserve original UpdatedAt (%v), got %v", expiredAt, s3.UpdatedAt)
	}
}

func TestSpoolerCanonical_RecoveryStreak3DistinctCycles_ResetsOnIncompleteOrFault(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_streak.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	var phase atomic.Int32 // 0=fault, 1=healthy, 2=unverified
	poller := func(ctx context.Context, sheets int) contracts.PrinterHealth {
		switch phase.Load() {
		case 0:
			return contracts.PrinterHealth{
				Online:          true,
				State:           "ERROR",
				EvaluatedHealth: contracts.EvaluatedHealthFault,
				PaperJam:        true,
				PaperTrayStatus: "OK",
				EstimatedSheets: sheets,
				ErrorMessage:    "paper feed jam detected",
				UpdatedAt:       time.Now().UTC(),
			}
		case 2:
			return contracts.PrinterHealth{
				Online:          false,
				State:           "UNKNOWN",
				EvaluatedHealth: contracts.EvaluatedHealthUnverified,
				PaperTrayStatus: "UNKNOWN",
				EstimatedSheets: sheets,
				ErrorMessage:    "SNMP timeout",
				UpdatedAt:       time.Now().UTC(),
			}
		default:
			return testHealthyMockHealth(ctx, sheets)
		}
	}

	client, err := NewClient(ClientConfig{
		CloudURL:                     "ws://127.0.0.1:1/ws",
		KioskID:                      "kiosk-streak",
		StateStore:                   st,
		PrinterAddr:                  "127.0.0.1:9100",
		DownloadDir:                  tmpDir,
		IdleQRContent:                "https://kiosk.test/streak",
		ScreenSink:                   func(*image.RGBA) error { return nil },
		MockHealth:                   poller,
		RequiredRecoveryHealthyCount: 3,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// Cycle 1: Fault activates hardware fault barrier.
	_ = client.CheckPrinterHealth(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("expected fault to be active")
	}

	// Healthy cycle 1 + multiple cached reads: streak must remain 1 (never advanced by cached reads).
	phase.Store(1)
	_ = client.CheckPrinterHealth(context.Background())
	_ = client.CurrentHealthSnapshot(context.Background())
	_ = client.CurrentHealthSnapshot(context.Background())
	_ = client.CurrentHealthSnapshot(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("cached reads must not advance recovery streak past 1")
	}

	// Healthy cycle 2: still only 2 distinct healthy cycles.
	_ = client.CheckPrinterHealth(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("expected fault to stay active at streak=2 of 3")
	}

	// Incomplete / unverified evidence resets streak to 0!
	phase.Store(2)
	_ = client.CheckPrinterHealth(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("unverified cycle must keep fault active")
	}

	// Now requires 3 fresh distinct healthy cycles (cycles 1 and 2 must NOT finish recovery; cycle 3 clears).
	phase.Store(1)
	_ = client.CheckPrinterHealth(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("expected streak reset: cycle 1/3 after unverified must not clear fault")
	}
	_ = client.CheckPrinterHealth(context.Background())
	if !client.isHardwareFaultActive() {
		t.Fatal("expected streak reset: cycle 2/3 after unverified must not clear fault")
	}
	_ = client.CheckPrinterHealth(context.Background())
	if client.isHardwareFaultActive() {
		t.Fatal("expected fault to clear cleanly on 3rd distinct consecutive healthy cycle")
	}
}

func TestSpoolerCanonical_MidPrintExpiry_ConservativeUncertaintyPause_WithoutFabricatedFault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_midprint.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 100)

	pdfContent := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfContent)
	pdfSum := hex.EncodeToString(sum[:])

	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pdfContent)
	}))
	defer pdfSrv.Close()

	var phase atomic.Int32 // 0=healthy, 1=expired/unverified
	mockHealth := func(ctx context.Context, sheets int) contracts.PrinterHealth {
		if phase.Load() == 1 {
			return contracts.PrinterHealth{
				Online:          false,
				State:           "UNKNOWN",
				EvaluatedHealth: contracts.EvaluatedHealthUnverified,
				PaperTrayStatus: "UNKNOWN",
				EstimatedSheets: sheets,
				ErrorMessage:    "required SNMP telemetry expired",
				UpdatedAt:       time.Now().UTC(),
			}
		}
		return testHealthyMockHealth(ctx, sheets)
	}

	var holdCalled atomic.Bool
	var lpSubmitted atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			for i, a := range args {
				if a == "-H" && i+1 < len(args) && args[i+1] == "hold" {
					holdCalled.Store(true)
					return []byte(""), nil
				}
			}
			lpSubmitted.Store(true)
			return []byte("request id is HPTank-888 (1 file(s))"), nil
		}
		if name == "ipptool" {
			if holdCalled.Load() {
				return []byte("job-state (enum) = held\njob-state-reasons (keyword) = job-hold-until-specified\n"), nil
			}
			phase.Store(1) // Expire telemetry while actively printing
			time.Sleep(60 * time.Millisecond)
			return []byte("job-state (enum) = processing\n"), nil
		}
		if name == "lpstat" {
			if !lpSubmitted.Load() {
				return []byte(""), nil
			}
			return []byte("HPTank-888 user 1024 Tue Nov 3 14:00:00 2026"), nil
		}
		return []byte(""), nil
	}

	snmpPoller := func(ctx context.Context) printer.HardwareTelemetry {
		return printer.HardwareTelemetry{
			Online:         true,
			HasLife:        true,
			LifeCount:      1000,
			CounterIndex:   "1.1",
			CounterUnit:    8,
			HasCounterMeta: true,
			HasFlags:       true,
			StatusState:    "IDLE",
			ObservedAt:     time.Now().UTC(),
		}
	}

	client, err := NewClient(ClientConfig{
		CloudURL:           wsURLFromHTTP(pdfSrv.URL),
		KioskID:            "kiosk-mid-exp",
		KioskSecret:        "test-secret",
		StateStore:         st,
		CUPSQueue:          "HPTank",
		CUPSRunner:         runner,
		SNMPPoller:         snmpPoller,
		DownloadDir:        tmpDir,
		IdleQRContent:      "https://kiosk.test/exp",
		HealthPollInterval: 15 * time.Millisecond,
		ScreenSink:         func(*image.RGBA) error { return nil },
		MockHealth:         mockHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	go func() { _ = client.Run(runCtx) }()

	// Wait for initial healthy acquisition before submitting job
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if h := client.CurrentHealthSnapshot(ctx); h.EvaluatedHealth == contracts.EvaluatedHealthHealthy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cmd := contracts.PrintJobCommand{
		JobID:           "job-exp-mid-01",
		OrderID:         "ord-exp-mid-01",
		KioskID:         "kiosk-mid-exp",
		DownloadURL:     canonicalTestDownloadURL("kiosk-mid-exp", "ord-exp-mid-01", "job-exp-mid-01"),
		SHA256Checksum:  pdfSum,
		TotalPages:      2,
		TotalSheets:     2,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
	client.processJob(ctx, cmd)

	saved, err := st.GetJob(ctx, cmd.JobID)
	if err != nil || saved == nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if saved.Status != contracts.JobStatusPausedError {
		t.Fatalf("expected PAUSED_ERROR on mid-print expiry, got %s", saved.Status)
	}
	if !holdCalled.Load() {
		t.Fatal("expected active CUPS job to be held on mid-print readiness loss")
	}
	if !strings.Contains(saved.ErrorReason, "unverified") || !strings.Contains(saved.ErrorReason, "buffered sheets may continue printing") {
		t.Fatalf("expected conservative uncertainty & hold-buffer warning without fabricated completion, got %q", saved.ErrorReason)
	}
	for _, fabricated := range []string{"paper jam", "cover open", "output bin"} {
		if strings.Contains(strings.ToLower(saved.ErrorReason), fabricated) {
			t.Fatalf("must not fabricate specific hardware fault %q on expiry: %q", fabricated, saved.ErrorReason)
		}
	}
}

func TestSpoolerCanonical_MissingProductionConfig_NeverFabricatesReady(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_noconf.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:1/ws",
		KioskID:       "kiosk-no-conf",
		StateStore:    st,
		PrinterAddr:   "127.0.0.1:9100",
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk.test/noconf",
		ScreenSink:    func(*image.RGBA) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	h := client.CheckPrinterHealth(context.Background())
	if h.Online || h.EvaluatedHealth != contracts.EvaluatedHealthUnverified || h.State != "UNKNOWN" {
		t.Fatalf("expected missing config to produce UNVERIFIED offline state, got %+v", h)
	}
}

func TestSpoolerCanonical_RefillPreservesPhysicalEmptyFault_AndHeartbeatPassive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_refill.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	var pollerCalls atomic.Int32
	poller := func(ctx context.Context, sheets int) contracts.PrinterHealth {
		pollerCalls.Add(1)
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online:            true,
			State:             "ERROR",
			EvaluatedHealth:   contracts.EvaluatedHealthFault,
			PaperTrayStatus:   "EMPTY",
			EstimatedSheets:   sheets,
			ExecutionSafe:     true,
			BlockingReasons:   []contracts.HealthReason{{Code: "MEDIA_EMPTY", Message: "paper tray is empty", Source: "SNMP"}},
			EvidenceFreshness: contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
			ErrorMessage:      "paper tray is empty",
			UpdatedAt:         now,
		}
	}

	var gotRefilledSnapshot atomic.Bool
	var heartbeats atomic.Int32
	var wsMu sync.Mutex
	var refillOK bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()

		// Send positive refill (rejected against EMPTY) and zero-sheet refill (accepted, preserves EMPTY/FAULT)
		s200 := 120
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-pos-empty", Sheets: &s200})
		s0 := 0
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-zero-empty", Sheets: &s0})

		for {
			var msg wireMessage
			if err := wsjson.Read(r.Context(), c, &msg); err != nil {
				return
			}
			if msg.Type == "heartbeat" {
				heartbeats.Add(1)
			}
			if msg.Type == "health" && msg.Health != nil && msg.Health.EstimatedSheets == 0 && msg.Health.InventoryCalibrated {
				wsMu.Lock()
				// Physical EMPTY fault MUST NOT be overwritten with PaperTrayStatus="OK"
				refillOK = msg.Health.PaperTrayStatus == "EMPTY" &&
					msg.Health.EvaluatedHealth == contracts.EvaluatedHealthFault &&
					msg.Health.InventoryCalibrated
				gotRefilledSnapshot.Store(true)
				wsMu.Unlock()
			}
		}
	}))
	defer srv.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:           "ws" + strings.TrimPrefix(srv.URL, "http"),
		KioskID:            "kiosk-refill-safe",
		StateStore:         st,
		PrinterAddr:        "127.0.0.1:9100",
		DownloadDir:        tmpDir,
		IdleQRContent:      "https://kiosk.test/refill",
		ScreenSink:         func(*image.RGBA) error { return nil },
		HealthPollInterval: 5 * time.Second, // long telemetry interval vs fast 20ms heartbeats
		HeartbeatInterval:  20 * time.Millisecond,
		MockHealth:         poller,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	go func() { _ = client.Run(runCtx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gotRefilledSnapshot.Load() && heartbeats.Load() >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	wsMu.Lock()
	ok := refillOK
	wsMu.Unlock()
	if !gotRefilledSnapshot.Load() || !ok {
		t.Fatal("refill must publish updated inventory while preserving physical EMPTY/FAULT status")
	}
	if heartbeats.Load() < 3 {
		t.Fatalf("expected >= 3 keepalive heartbeats, got %d", heartbeats.Load())
	}
	// With 5s telemetry interval, heartbeats (20ms) must NEVER have triggered extra poller calls beyond startup (1).
	if pollerCalls.Load() != 1 {
		t.Fatalf("heartbeats must not trigger hardware acquisition; expected 1 startup call, got %d", pollerCalls.Load())
	}
}

func TestSpoolerCanonical_DurableExecutionBarrier_BlocksDrainAndSubmissionAfterHardwareRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_barrier.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 100)

	// Unresolved paused job with submitted_to_printer=1 from prior session
	pausedCmd := contracts.PrintJobCommand{
		JobID:           "job-unresolved-paused",
		KioskID:         "kiosk-barrier",
		DownloadURL:     "/api/k/kiosk-barrier/orders/job-unresolved-paused/jobs/job-unresolved-paused/pdf",
		SHA256Checksum:  strings.Repeat("a", 64),
		TotalPages:      2,
		TotalSheets:     2,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, pausedCmd, contracts.JobStatusPausedError)
	_ = st.MarkJobSubmitting(ctx, pausedCmd.JobID)

	pdfContent := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfContent)
	pdfSum := hex.EncodeToString(sum[:])
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pdfContent)
	}))
	defer pdfSrv.Close()

	var lpInvoked atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			lpInvoked.Store(true)
			return []byte("request id is HPTank-999 (1 file(s))"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:1/ws",
		KioskID:       "kiosk-barrier",
		StateStore:    st,
		CUPSQueue:     "HPTank",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk.test/barrier",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockHealth:    testHealthyMockHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// Acquire 3 healthy cycles cleanly: hardware is HEALTHY, yet durable barrier remains blocking!
	for i := 0; i < 3; i++ {
		h := client.CheckPrinterHealth(ctx)
		if h.EvaluatedHealth != contracts.EvaluatedHealthHealthy || h.ExecutionSafe {
			t.Fatalf("expected healthy hardware with ExecutionSafe=false due to durable barrier, got %+v", h)
		}
	}

	// Defer a new job and attempt drainDeferredJobsIfSafe when kiosk has no active customer or print worker:
	// MUST NOT admit work while execution-safety barrier is unresolved.
	newCmd := contracts.PrintJobCommand{
		JobID:           "job-new-deferred",
		OrderID:         "ord-new-deferred",
		KioskID:         "kiosk-barrier",
		DownloadURL:     canonicalTestDownloadURL("kiosk-barrier", "ord-new-deferred", "job-new-deferred"),
		SHA256Checksum:  pdfSum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	client.queueMu.Lock()
	client.deferredJobs = append(client.deferredJobs, newCmd)
	client.queueMu.Unlock()

	client.drainDeferredJobsIfSafe(ctx)
	if len(client.jobQueue) != 0 {
		t.Fatalf("drainDeferredJobsIfSafe must not admit jobs while execution-safety barrier is active, queued=%d", len(client.jobQueue))
	}

	// Direct submission of newCmd must also be rejected before calling lp!
	client.processJob(ctx, newCmd)
	if lpInvoked.Load() {
		t.Fatal("lp must NEVER be called while unresolved paused job barrier exists after hardware recovery")
	}
}

func TestSpoolerCanonical_Correction1_UnifiedRecoverySnapshotAndWSPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_c1.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 100)

	var wsMu sync.Mutex
	var published []contracts.PrinterHealth
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			var msg wireMessage
			if err := wsjson.Read(r.Context(), c, &msg); err != nil {
				return
			}
			if msg.Type == "health" && msg.Health != nil {
				wsMu.Lock()
				published = append(published, *msg.Health)
				wsMu.Unlock()
			}
		}
	}))
	defer srv.Close()

	var phase atomic.Int32 // 0=SNMP fault, 1=all healthy, 2=SNMP missing/unavailable
	poller := func(ctx context.Context, sheets int) contracts.PrinterHealth {
		now := time.Now().UTC()
		switch phase.Load() {
		case 0:
			return contracts.PrinterHealth{
				Online:          false,
				State:           "ERROR",
				EvaluatedHealth: contracts.EvaluatedHealthFault,
				PaperTrayStatus: "OK",
				PaperJam:        true,
				BlockingReasons: []contracts.HealthReason{{Code: "paper_jam", Source: "snmp", Message: "SNMP detected paper jam"}},
				ErrorMessage:    "SNMP detected paper jam",
				UpdatedAt:       now,
			}
		case 2:
			ef := contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge)
			ef.SNMP = contracts.SourceFreshness{Available: false, Fresh: false, Error: "SNMP unavailable"}
			return contracts.PrinterHealth{
				Online:            false,
				State:             "UNKNOWN",
				EvaluatedHealth:   contracts.EvaluatedHealthUnverified,
				PaperTrayStatus:   "UNKNOWN",
				EvidenceFreshness: ef,
				ErrorMessage:      "SNMP evidence unavailable",
				UpdatedAt:         now,
			}
		default:
			return testHealthyMockHealth(ctx, sheets)
		}
	}

	client, err := NewClient(ClientConfig{
		CloudURL:                     "ws" + strings.TrimPrefix(srv.URL, "http"),
		KioskID:                      "kiosk-c1-unified",
		StateStore:                   st,
		PrinterAddr:                  "127.0.0.1:9100",
		DownloadDir:                  tmpDir,
		IdleQRContent:                "https://kiosk.test/c1",
		ScreenSink:                   func(*image.RGBA) error { return nil },
		MockHealth:                   poller,
		HealthPollInterval:           5 * time.Second,
		RequiredRecoveryHealthyCount: 3,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()
	go func() {
		_ = client.Run(wsCtx)
	}()

	// Wait for WS connection and initial fault snapshot to be published.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		wsMu.Lock()
		n := len(published)
		wsMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Healthy cycle 1 -> healthy cycle 2 -> SNMP unavailable (resets!) -> 3 healthy cycles.
	phase.Store(1)
	h1 := client.CheckPrinterHealth(ctx)
	snap1 := client.CurrentHealthSnapshot(ctx)
	if h1.EvaluatedHealth != contracts.EvaluatedHealthFault || snap1.EvaluatedHealth != contracts.EvaluatedHealthFault || snap1.Online {
		t.Fatalf("cycle 1/3 must keep returned & shared snapshot FAULT, got ret=%s snap=%s online=%v", h1.EvaluatedHealth, snap1.EvaluatedHealth, snap1.Online)
	}
	h2 := client.CheckPrinterHealth(ctx)
	snap2 := client.CurrentHealthSnapshot(ctx)
	if h2.EvaluatedHealth != contracts.EvaluatedHealthFault || snap2.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("cycle 2/3 must keep returned & shared snapshot FAULT, got ret=%s snap=%s", h2.EvaluatedHealth, snap2.EvaluatedHealth)
	}

	// Missing evidence from fault source ("snmp") must reset streak and NEVER clear fault.
	phase.Store(2)
	hReset := client.CheckPrinterHealth(ctx)
	if hReset.EvaluatedHealth != contracts.EvaluatedHealthFault || !client.isHardwareFaultActive() {
		t.Fatalf("missing evidence must keep fault active, got %+v", hReset)
	}

	// Cycle 1 & 2 after reset must still publish FAULT; cycle 3 clears to HEALTHY.
	phase.Store(1)
	for i := 1; i <= 2; i++ {
		hi := client.CheckPrinterHealth(ctx)
		if hi.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("post-reset cycle %d/3 must stay FAULT, got %s", i, hi.EvaluatedHealth)
		}
	}
	h3 := client.CheckPrinterHealth(ctx)
	snap3 := client.CurrentHealthSnapshot(ctx)
	if h3.EvaluatedHealth != contracts.EvaluatedHealthHealthy || snap3.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !snap3.Online {
		t.Fatalf("cycle 3/3 must publish and commit HEALTHY, got ret=%s snap=%s online=%v", h3.EvaluatedHealth, snap3.EvaluatedHealth, snap3.Online)
	}

	// Verify WS frames match sequence: first 6 frames FAULT, last frame HEALTHY.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		wsMu.Lock()
		n := len(published)
		wsMu.Unlock()
		if n >= 7 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	wsMu.Lock()
	defer wsMu.Unlock()
	if len(published) < 7 {
		t.Fatalf("expected >=7 published WS health snapshots, got %d", len(published))
	}
	for i := 0; i < 6; i++ {
		if published[i].EvaluatedHealth == contracts.EvaluatedHealthHealthy || published[i].Online {
			t.Fatalf("published WS frame %d leaked HEALTHY before 3-cycle confirmation: %+v", i, published[i])
		}
	}
	last := published[len(published)-1]
	if last.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !last.Online {
		t.Fatalf("final published WS frame should be HEALTHY, got %+v", last)
	}
}

func TestSpoolerCanonical_Correction2_ScreenSafetyAndActiveHealthyPrint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_c2.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 100)

	// Configure client with UNVERIFIED telemetry -> startup screen MUST NOT advertise ModeIdle "Ready to print".
	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:1/ws",
		KioskID:       "kiosk-c2-screen",
		StateStore:    st,
		PrinterAddr:   "127.0.0.1:9100",
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk.test/c2",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			return contracts.PrinterHealth{
				Online:          false,
				State:           "UNKNOWN",
				EvaluatedHealth: contracts.EvaluatedHealthUnverified,
				PaperTrayStatus: "UNKNOWN",
				EstimatedSheets: sheets,
				UpdatedAt:       time.Now().UTC(),
			}
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = client.Run(runCtx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(client.RenderHistory()) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	runCancel()
	<-runDone

	for _, rs := range client.RenderHistory() {
		if rs.Mode == ui_ipc.ModeIdle {
			t.Fatalf("startup with UNVERIFIED telemetry rendered ModeIdle: %+v", rs)
		}
	}

	// Attempt to bypass via renderScreen(ModeIdle) or scheduleResetToIdle -> must remain suppressed.
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeIdle, QRContent: "x", Message: "Ready to print"})
	client.scheduleResetToIdle(15 * time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	client.currentModeMu.Lock()
	modeAfter := client.currentMode
	client.currentModeMu.Unlock()
	if modeAfter == ui_ipc.ModeIdle {
		t.Fatal("scheduleResetToIdle/renderScreen must not advertise ModeIdle while UNVERIFIED")
	}

	// Normal actively-monitored healthy print in activeJobs keeps ExecutionSafe=true (excludeJobID==""),
	// while still serializing physical submission for another job (excludeJobID=="job-other") AND
	// blocking once PAUSED_ERROR!
	activeCmd := contracts.PrintJobCommand{
		JobID:           "job-active-healthy",
		KioskID:         "kiosk-c2-screen",
		DownloadURL:     "/api/k/kiosk-c2-screen/orders/job-active-healthy/jobs/job-active-healthy/pdf",
		SHA256Checksum:  strings.Repeat("b", 64),
		TotalPages:      2,
		TotalSheets:     2,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, activeCmd, contracts.JobStatusPrinting)
	_ = st.MarkJobSubmitting(ctx, activeCmd.JobID)
	_ = st.RecordJobSubmission(ctx, activeCmd.JobID, "HPTank-101")

	client.activeMu.Lock()
	client.activeJobs[activeCmd.JobID] = true
	client.activeMu.Unlock()

	if safeQueued, _ := client.computeExecutionSafety(ctx, ""); safeQueued {
		t.Fatal("queued-only job in activeJobs without live monitoring must NOT bypass execution-safety barrier")
	}

	client.setMonitoredJob(activeCmd.JobID, true)
	if safe, reason := client.computeExecutionSafety(ctx, ""); !safe {
		t.Fatalf("healthy live-monitored print must keep ExecutionSafe=true for order prep, got false (%s)", reason)
	}
	if safeOther, _ := client.computeExecutionSafety(ctx, "job-second"); safeOther {
		t.Fatal("concurrent physical submission check (excludeJobID != \"\") must stay serialized/blocked")
	}
	client.setMonitoredJob(activeCmd.JobID, false)
}

func TestSpoolerCanonical_Correction3And5_StaggeredExpiryAndCachedIPPURI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "canon_c35.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 100)

	var lpstatVCalls atomic.Int32
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
			lpstatVCalls.Add(1)
			return []byte("device for HPTank: ipp://10.42.0.210:631/ipp/print\n"), nil
		}
		if name == "ipptool" {
			return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n"), nil
		}
		return []byte(""), nil
	}

	staleSNMP := time.Now().UTC().Add(-5750 * time.Millisecond)
	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:1/ws",
		KioskID:       "kiosk-c35",
		StateStore:    st,
		CUPSQueue:     "HPTank",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk.test/c35",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockCUPSState: testHealthyCUPSState,
		MockSNMPHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			return contracts.PrinterHealth{Online: true, State: "IDLE", PaperTrayStatus: "OK", UpdatedAt: staleSNMP}
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	h1 := client.CheckPrinterHealth(ctx)
	if h1.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
		t.Fatalf("expected initial near-expiry staggered evaluation to be HEALTHY (oldest age ~5.75s), got %s (%s)", h1.EvaluatedHealth, h1.ErrorMessage)
	}
	// Run two more polls: native IPP URI must remain cached (lpstat -v called only once across 3 cycles).
	_ = client.CheckPrinterHealth(ctx)
	_ = client.CheckPrinterHealth(ctx)
	if got := lpstatVCalls.Load(); got != 1 {
		t.Fatalf("expected lpstat -v native IPP discovery to be cached after 1st poll (1 call), got %d calls", got)
	}

	// Wait ~350ms so oldest staggered source (5.75s) crosses 6.0s lifetime even though CUPS/IPP were fresh!
	time.Sleep(350 * time.Millisecond)
	snapExpired := client.CurrentHealthSnapshot(ctx)
	if snapExpired.EvaluatedHealth != contracts.EvaluatedHealthUnverified || snapExpired.Online {
		t.Fatalf("expected staggered oldest source >6s to expire CurrentHealthSnapshot to UNVERIFIED, got %s online=%v", snapExpired.EvaluatedHealth, snapExpired.Online)
	}
	_ = printer.CapabilitySourceNativeIPP
}

func TestSpooler_NoncriticalServiceRequested_DoesNotLatchFaultOrInvalidateCalibration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "svc_req_warn.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 20); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
			return []byte("device for HPTankTest: ipp://169.254.83.201:631/ipp/print\n"), nil
		}
		if name == "ipptool" {
			return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:       "ws://127.0.0.1:0/ws",
		KioskID:        "kiosk-svc-warn",
		KioskSecret:    "secret",
		CUPSQueue:      "HPTankTest",
		CUPSRunner:     runner,
		PrinterModel:   "HP LaserJet Tank 1020w",
		StateStore:     st,
		DownloadDir:    tmpDir,
		IdleQRContent:  "https://kiosk.test/svc",
		ScreenSink:     func(*image.RGBA) error { return nil },
		MockCUPSState:  testHealthyCUPSState,
		MockSNMPHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			return printer.EvaluateSNMPProbe(&printer.SNMPProbeResult{
				TargetHost:         "169.254.83.201",
				AlertTableVerified: true,
				Printers: []printer.SNMPPrinterDevice{{
					Index:        "1",
					DeviceStatus: 3,
					Status:       3,
					ErrorRaw:     []byte{0x01},
					ErrorFlags:   printer.DecodeErrorBitmask([]byte{0x01}),
				}},
			}, sheets, time.Now().UTC()).Health
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	h := client.CheckPrinterHealth(ctx)
	if h.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !h.Online || h.State != "IDLE" {
		t.Fatalf("expected HEALTHY/IDLE/online, got health=%s state=%s online=%v err=%s", h.EvaluatedHealth, h.State, h.Online, h.ErrorMessage)
	}
	if client.isHardwareFaultActive() {
		t.Fatal("noncritical serviceRequested warning must not activate hardware fault latch")
	}
	if len(h.BlockingReasons) != 0 {
		t.Fatalf("expected no blocking reasons, got %+v", h.BlockingReasons)
	}
	hasWarn := false
	for _, w := range h.Warnings {
		if w.Code == "snmp_service_requested" && w.Source == "snmp" {
			hasWarn = true
		}
	}
	if !hasWarn {
		t.Fatalf("expected snmp_service_requested warning, got %+v", h.Warnings)
	}

	sheets, err := st.GetEstimatedSheets(ctx)
	if err != nil {
		t.Fatalf("GetEstimatedSheets: %v", err)
	}
	if !h.InventoryCalibrated || sheets != 20 {
		t.Fatalf("expected calibration preserved (calibrated=true, sheets=20), got calibrated=%v sheets=%d", h.InventoryCalibrated, sheets)
	}
}

func TestSpooler_ActivePrint_NoncriticalServiceRequested_CompletesWithoutInterruption(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "active_svc_req.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 20); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(1)
	pdfSumBytes := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(pdfSumBytes[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pdf") {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var phase atomic.Int32 // 0=healthy idle, 1=active printing with warning(3)+printing(4)+0x01
	var sawPrintingWarning atomic.Bool
	var observedDuringProcessing atomic.Bool
	var lpSubmitted atomic.Bool
	var holdCalled atomic.Bool
	var cancelCalled atomic.Bool
	var jobPollCount atomic.Int32
	var postWarningPolls atomic.Int32
	var clientPtr atomic.Pointer[Client]

	hasServiceRequestedWarning := func(h contracts.PrinterHealth) bool {
		if h.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
			return false
		}
		for _, w := range h.Warnings {
			if w.Code == "snmp_service_requested" && w.Source == "snmp" {
				return true
			}
		}
		return false
	}

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "lp":
			for i, a := range args {
				if a == "-H" && i+1 < len(args) && args[i+1] == "hold" {
					holdCalled.Store(true)
					return []byte(""), nil
				}
			}
			lpSubmitted.Store(true)
			return []byte("request id is HPTank-901 (1 file(s))"), nil
		case "cancel":
			cancelCalled.Store(true)
			return []byte(""), nil
		case "lpstat":
			if len(args) > 0 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://169.254.83.201:631/ipp/print\n"), nil
			}
			if lpSubmitted.Load() && !observedDuringProcessing.Load() {
				return []byte("HPTank-901 user 1024 Fri Dec 11 16:00:00 2026"), nil
			}
			return []byte(""), nil
		case "ipptool":
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "get-jobs") {
				return []byte("    Get all not-completed jobs                                           [PASS]\n        RECEIVED: 72 bytes in response\n        status-code = successful-ok (successful-ok)\n        attributes-charset (charset) = utf-8\n        attributes-natural-language (naturalLanguage) = en\n"), nil
			}
			if strings.Contains(joined, "get-job-attributes") || strings.Contains(joined, "HPTank-901") {
				n := jobPollCount.Add(1)
				if n == 1 {
					phase.Store(1)
					return []byte("job-state (enum) = processing\njob-state-reasons (keyword) = job-printing\n"), nil
				}
				c := clientPtr.Load()
				if c != nil && sawPrintingWarning.Load() && hasServiceRequestedWarning(c.CurrentHealthSnapshot(ctx)) {
					if postWarningPolls.Add(1) >= 2 {
						observedDuringProcessing.Store(true)
						return []byte("job-state (enum) = completed\njob-state-reasons (keyword) = job-completed-successfully\njob-impressions-completed (integer) = 1\njob-media-sheets-completed (integer) = 1\n"), nil
					}
				}
				return []byte("job-state (enum) = processing\njob-state-reasons (keyword) = job-printing\n"), nil
			}
			if phase.Load() == 1 && !observedDuringProcessing.Load() {
				return []byte("printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\n"), nil
			}
			return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n"), nil
		}
		return []byte(""), nil
	}

	snmpPoller := func(ctx context.Context) printer.HardwareTelemetry {
		var life int64 = 1000
		stateStr := "IDLE"
		if lpSubmitted.Load() && jobPollCount.Load() >= 1 {
			life = 1001
			if !observedDuringProcessing.Load() {
				stateStr = "PRINTING"
			}
		}
		return printer.HardwareTelemetry{
			Online:         true,
			HasLife:        true,
			LifeCount:      life,
			CounterIndex:   "1.1",
			CounterUnit:    8,
			HasCounterMeta: true,
			HasFlags:       true,
			StatusState:    stateStr,
			ObservedAt:     time.Now().UTC(),
		}
	}

	client, err := NewClient(ClientConfig{
		CloudURL:           wsURLFromHTTP(srv.URL),
		KioskID:            "kiosk-active-svc",
		KioskSecret:        "test-secret",
		StateStore:         st,
		CUPSQueue:          "HPTank",
		CUPSRunner:         runner,
		SNMPPoller:         snmpPoller,
		DownloadDir:        tmpDir,
		IdleQRContent:      "https://kiosk.test/active-svc",
		HealthPollInterval: 15 * time.Millisecond,
		ScreenSink:         func(*image.RGBA) error { return nil },
		MockCUPSState:      testHealthyCUPSState,
		MockSNMPHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			devStatus := 2
			prtStatus := 3
			errBytes := []byte{0x00}
			if phase.Load() == 1 {
				devStatus = 3
				if observedDuringProcessing.Load() {
					prtStatus = 3
				} else {
					prtStatus = 4
				}
				errBytes = []byte{0x01}
			}
			h := printer.EvaluateSNMPProbe(&printer.SNMPProbeResult{
				TargetHost:         "169.254.83.201",
				AlertTableVerified: true,
				Printers: []printer.SNMPPrinterDevice{{
					Index:        "1",
					DeviceStatus: devStatus,
					Status:       prtStatus,
					ErrorRaw:     errBytes,
					ErrorFlags:   printer.DecodeErrorBitmask(errBytes),
				}},
			}, sheets, time.Now().UTC()).Health
			if devStatus == 3 && prtStatus == 4 && errBytes[0] == 0x01 {
				for _, w := range h.Warnings {
					if w.Code == "snmp_service_requested" && w.Source == "snmp" {
						sawPrintingWarning.Store(true)
					}
				}
			}
			return h
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	clientPtr.Store(client)

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	go func() { _ = client.Run(runCtx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h := client.CurrentHealthSnapshot(ctx); h.EvaluatedHealth == contracts.EvaluatedHealthHealthy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cmd := contracts.PrintJobCommand{
		JobID:           "job-active-svc-01",
		OrderID:         "ord-active-svc-01",
		KioskID:         "kiosk-active-svc",
		DownloadURL:     canonicalTestDownloadURL("kiosk-active-svc", "ord-active-svc-01", "job-active-svc-01"),
		SHA256Checksum:  pdfSum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	client.processJob(ctx, cmd)

	if !sawPrintingWarning.Load() || !observedDuringProcessing.Load() {
		t.Fatalf("expected warning(3)+printing(4)+serviceRequested(0x01) in canonical snapshot during active execution (sawPrinting=%v observedDuringProcessing=%v)", sawPrintingWarning.Load(), observedDuringProcessing.Load())
	}
	if client.isHardwareFaultActive() {
		t.Fatal("noncritical serviceRequested warning must not activate hardware fault latch")
	}
	if holdCalled.Load() || cancelCalled.Load() {
		t.Fatalf("expected no print interruption/hold/cancel, got hold=%v cancel=%v", holdCalled.Load(), cancelCalled.Load())
	}

	saved, err := st.GetJob(ctx, cmd.JobID)
	if err != nil || saved == nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if saved.Status != contracts.JobStatusCompleted || saved.PagesPrinted != 1 || saved.SheetsPrinted != 1 {
		t.Fatalf("expected COMPLETED 1/1, got status=%s pages=%d sheets=%d err=%q", saved.Status, saved.PagesPrinted, saved.SheetsPrinted, saved.ErrorReason)
	}

	sheets, err := st.GetEstimatedSheets(ctx)
	if err != nil {
		t.Fatalf("GetEstimatedSheets: %v", err)
	}
	snap := client.CurrentHealthSnapshot(ctx)
	if !snap.InventoryCalibrated || sheets != 19 {
		t.Fatalf("expected calibrated=true and 19 remaining sheets (20-1), got calibrated=%v sheets=%d", snap.InventoryCalibrated, sheets)
	}
}
