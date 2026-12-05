package spooler

import (
	"context"
	"fmt"
	"image"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/cloud"
	"xeroxgo/kiosk-daemon/internal/input"
	"xeroxgo/kiosk-daemon/internal/pin"
	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

func newErrorRefreshTestClient(t *testing.T, healthFn func(context.Context, int) contracts.PrinterHealth) (*Client, context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	store, err := openCalibratedTestStore(t, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		cancel()
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	client, err := NewClient(ClientConfig{
		KioskID:       "kiosk-refresh",
		KioskSecret:   "test-secret",
		CloudURL:      "ws://127.0.0.1:1/ws",
		CUPSQueue:     "HPTank",
		DownloadDir:   t.TempDir(),
		StateStore:    store,
		IdleQRContent: "https://xeroxgo.test/kiosk",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockHealth:    healthFn,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}
	client.requiredRecoveryCount = 3
	return client, ctx, cancel
}

func TestAuthoritativeErrorRefresh_SequenceAndRecoveryToIdle(t *testing.T) {
	var stage atomic.Int32
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		h := healthyBaseSnapshot(now)
		switch stage.Load() {
		case 1: // Confirmed paper jam -> XG-101
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
		case 2: // Paper jam + independent paper exhaustion -> XG-108
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
			h.PaperTrayStatus = "EMPTY"
			h.EstimatedSheets = 0
		case 3: // Jam cleared, paper exhaustion remains -> XG-102
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperTrayStatus = "EMPTY"
			h.EstimatedSheets = 0
		case 4: // Physical faults cleared -> healthy telemetry (recovery barrier active for cycles 1..2, clears on 3)
			// healthyBaseSnapshot(now)
		}
		return h
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	// 1. Paper jam -> XG-101 (repeated poll must deduplicate)
	stage.Store(1)
	client.CheckPrinterHealth(ctx)
	client.CheckPrinterHealth(ctx)

	// 2. Jam + paper empty -> XG-108
	stage.Store(2)
	client.CheckPrinterHealth(ctx)

	// 3. Jam cleared, paper empty remains -> XG-102
	stage.Store(3)
	client.CheckPrinterHealth(ctx)

	// 4. Physical faults cleared -> recovery cycles 1 & 2 show XG-202 (deduplicated across cycles 1 & 2)
	stage.Store(4)
	client.CheckPrinterHealth(ctx)
	client.CheckPrinterHealth(ctx)

	// 5. Cycle 3 completes recovery -> transitions to ModeIdle
	client.CheckPrinterHealth(ctx)

	hist := client.RenderHistory()
	want := []struct {
		mode  ui_ipc.ScreenMode
		title string
		code  string
	}{
		{ui_ipc.ModeError, "Paper Jam", ErrCodePaperJam},
		{ui_ipc.ModeError, "Temporarily Unavailable", ErrCodeMultiplePrinterFaults},
		{ui_ipc.ModeError, "Out of Paper", ErrCodeOutOfPaper},
		{ui_ipc.ModeError, "Temporarily Unavailable", ErrCodeRecoveryBarrier},
		{ui_ipc.ModeIdle, "", ""},
	}
	if len(hist) != len(want) {
		t.Fatalf("render history len = %d, want %d: %+v", len(hist), len(want), hist)
	}
	for i, w := range want {
		if hist[i].Mode != w.mode || hist[i].ErrorTitle != w.title || hist[i].ErrorCode != w.code {
			t.Fatalf("step %d: got {Mode:%s Title:%q Code:%q}, want {Mode:%s Title:%q Code:%q}",
				i, hist[i].Mode, hist[i].ErrorTitle, hist[i].ErrorCode, w.mode, w.title, w.code)
		}
	}
}

func TestAuthoritativeErrorRefresh_SameTextDifferentCodesAndDeduplication(t *testing.T) {
	var stage atomic.Int32
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		h := healthyBaseSnapshot(now)
		h.Online = false
		h.State = "ERROR"
		h.EvaluatedHealth = contracts.EvaluatedHealthFault
		switch stage.Load() {
		case 1: // Cover open -> XG-105
			h.CoverOpen = true
		case 2: // Printer offline -> XG-106
			h.State = "OFFLINE"
		case 3: // Healthy raw telemetry during recovery -> XG-202
			return healthyBaseSnapshot(now)
		}
		return h
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	stage.Store(1)
	client.CheckPrinterHealth(ctx)
	client.CheckPrinterHealth(ctx) // duplicate XG-105 must be suppressed

	stage.Store(2)
	client.CheckPrinterHealth(ctx) // XG-106 shares "Temporarily Unavailable" text, must refresh

	stage.Store(3)
	client.CheckPrinterHealth(ctx) // XG-202 shares "Temporarily Unavailable" text, must refresh

	hist := client.RenderHistory()
	if len(hist) != 3 {
		t.Fatalf("expected 3 renders (XG-105, XG-106, XG-202), got %d: %+v", len(hist), hist)
	}
	if hist[0].ErrorCode != ErrCodeCoverOpen || hist[1].ErrorCode != ErrCodePrinterOffline || hist[2].ErrorCode != ErrCodeRecoveryBarrier {
		t.Fatalf("unexpected code sequence: %s -> %s -> %s", hist[0].ErrorCode, hist[1].ErrorCode, hist[2].ErrorCode)
	}
}

func TestAuthoritativeErrorRefresh_ActiveJobOwnershipAndPrintingProtection(t *testing.T) {
	var stage atomic.Int32
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		h := healthyBaseSnapshot(now)
		switch stage.Load() {
		case 1:
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
		case 2:
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
			h.OutputBinFull = true
		}
		return h
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	// Active job in ModePrinting must NOT be overwritten by background syncCustomerServiceState
	client.activeMu.Lock()
	client.activeJobs["job-active"] = true
	client.activeMu.Unlock()
	if err := client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModePrinting, CurrentPage: 1, TotalPages: 3}); err != nil {
		t.Fatalf("render ModePrinting: %v", err)
	}
	stage.Store(0) // healthy
	client.syncCustomerServiceState(ctx)
	hist := client.RenderHistory()
	if len(hist) != 1 || hist[0].Mode != ui_ipc.ModePrinting {
		t.Fatalf("expected ModePrinting preserved during active job, got %+v", hist)
	}

	// Now fault occurs during active job -> job error path transitions ModePrinting -> ModeError (XG-101)
	stage.Store(1)
	client.refreshPrinterHealthTelemetry(ctx)
	_ = client.renderJobErrorScreen(ctx, true, false)

	// Stale ModePrinting / ModeDownloading callbacks cannot overwrite ModeError
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModePrinting, CurrentPage: 2, TotalPages: 3})
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeDownloading, ProgressPercent: 50})

	// Second independent fault occurs while job remains active -> refreshes to XG-108 without altering activeJobs
	stage.Store(2)
	client.CheckPrinterHealth(ctx)

	client.activeMu.Lock()
	_, stillOwned := client.activeJobs["job-active"]
	client.activeMu.Unlock()
	if !stillOwned {
		t.Fatal("expected activeJobs ownership to remain intact")
	}

	hist = client.RenderHistory()
	if len(hist) != 3 {
		t.Fatalf("expected 3 renders (Printing, XG-101, XG-108), got %d: %+v", len(hist), hist)
	}
	if hist[1].ErrorCode != ErrCodePaperJam || hist[2].ErrorCode != ErrCodeMultiplePrinterFaults {
		t.Fatalf("unexpected error refresh sequence: %+v", hist)
	}
}

func TestAuthoritativeErrorRefresh_ConcurrentHealthAndJobErrorSafety(t *testing.T) {
	var stage atomic.Int32
	stage.Store(1)
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		h := healthyBaseSnapshot(now)
		h.Online = false
		h.State = "ERROR"
		h.EvaluatedHealth = contracts.EvaluatedHealthFault
		h.PaperJam = true
		if stage.Load() == 2 {
			h.OutputBinFull = true
		}
		return h
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	// Machine fault XG-101 is active
	client.CheckPrinterHealth(ctx)

	// Upgrade to XG-108 and fire concurrent machine refresh + stale job error
	stage.Store(2)
	client.refreshPrinterHealthTelemetry(ctx)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		client.syncCustomerServiceState(ctx)
	}()
	go func() {
		defer wg.Done()
		_ = client.renderJobErrorScreen(ctx, true, false)
	}()
	wg.Wait()

	// Stale job error after machine error must not downgrade XG-108
	_ = client.renderJobErrorScreen(ctx, false, true)

	hist := client.RenderHistory()
	last := hist[len(hist)-1]
	if last.Mode != ui_ipc.ModeError || last.ErrorCode != ErrCodeMultiplePrinterFaults {
		t.Fatalf("expected final authoritative error XG-108, got %+v", last)
	}
}

func TestAuthoritativeErrorRefresh_SafetyBarriersAndPINOwnership(t *testing.T) {
	var stage atomic.Int32
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		if stage.Load() == 1 {
			h := healthyBaseSnapshot(now)
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
			return h
		}
		return healthyBaseSnapshot(now)
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	src := input.NewSimulatedSource(16)
	pinCtrl, err := pin.NewController(pin.Config{
		KioskID: "kiosk-refresh",
		LookupClient: &stubPINLookupWithOrder{
			ord:  &cloud.OrderDetails{OrderID: "ord-refresh", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", TotalPricePaise: 500},
			sess: &cloud.SessionDetails{SessionID: "sess-refresh", OrderID: "ord-refresh", Status: "PAYMENT_PENDING", ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339), SecondsRemaining: 300},
			att:  &cloud.PaymentAttemptDetails{AttemptID: "att-refresh", OrderID: "ord-refresh", SessionID: "sess-refresh", AmountPaise: 500, QRPayload: "upi://pay"},
		},
		RenderScreen: client.renderScreen,
	}, src)
	if err != nil {
		t.Fatalf("pin.NewController: %v", err)
	}
	pinCtrl.SetAvailability(true, "")
	pinCtrl.Start(ctx)
	defer pinCtrl.Stop()

	src.EmitDigits("1234")
	src.EmitSubmit()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !pinCtrl.HasActiveTransaction() {
		time.Sleep(10 * time.Millisecond)
	}
	if !pinCtrl.HasActiveTransaction() {
		t.Fatal("expected pinCtrl to have active transaction")
	}
	client.pinController = pinCtrl

	// While healthy and active PIN/checkout transaction owns the screen, syncCustomerServiceState and delayed machine error must not overwrite
	stage.Store(0)
	client.refreshPrinterHealthTelemetry(ctx)
	client.syncCustomerServiceState(ctx)
	_ = client.renderMachineErrorScreenWithExpectedMode(ctx, ui_ipc.ModeIdle)
	for _, st := range client.RenderHistory() {
		if st.Mode == ui_ipc.ModeError {
			t.Fatalf("expected no ModeError overwrite during active PIN transaction, got %+v", client.RenderHistory())
		}
	}

	// Stop PIN controller and use a clean client to verify hardware fault -> XG-101 and persistence barrier -> ModeIdle suppression
	pinCtrl.Stop()
	clientP, ctxP, cancelP := newErrorRefreshTestClient(t, healthFn)
	defer cancelP()
	stage.Store(1)
	clientP.CheckPrinterHealth(ctxP)
	clientP.setPersistenceReadBarrier(fmt.Errorf("sqlite read failure"))
	_ = clientP.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeIdle, QRContent: "https://xeroxgo.test/kiosk"})

	hist := clientP.RenderHistory()
	last := hist[len(hist)-1]
	if last.Mode != ui_ipc.ModeError || last.ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected ModeIdle suppressed and ModeError XG-101 retained, got %+v", last)
	}
}

func TestAuthoritativeErrorRefresh_DelayedOwnershipAndBarriersAndTimers(t *testing.T) {
	var stage atomic.Int32
	healthFn := func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		if stage.Load() == 1 {
			h := healthyBaseSnapshot(now)
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
			return h
		}
		return healthyBaseSnapshot(now)
	}

	client, ctx, cancel := newErrorRefreshTestClient(t, healthFn)
	defer cancel()

	// 1. Delayed machine refresh encountering changed screen mode (ModeIdle -> ModePrinting) is suppressed
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModePrinting, CurrentPage: 1, TotalPages: 2})
	stage.Store(1)
	client.refreshPrinterHealthTelemetry(ctx)
	_ = client.renderMachineErrorScreenWithExpectedMode(ctx, ui_ipc.ModeIdle)
	hist := client.RenderHistory()
	if len(hist) != 1 || hist[0].Mode != ui_ipc.ModePrinting {
		t.Fatalf("expected delayed machine refresh not to take over ModePrinting, got %+v", hist)
	}

	// Expected-mode mismatch (checked ModeError, but screen transitioned to ModeIdle) also suppresses delayed refresh
	stage.Store(0)
	client.setHardwareFault(false, "", "")
	client.refreshPrinterHealthTelemetry(ctx)
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeIdle, QRContent: "https://xeroxgo.test/kiosk"})
	stage.Store(1)
	client.refreshPrinterHealthTelemetry(ctx)
	_ = client.renderMachineErrorScreenWithExpectedMode(ctx, ui_ipc.ModeError)
	hist = client.RenderHistory()
	if hist[len(hist)-1].Mode != ui_ipc.ModeIdle {
		t.Fatalf("expected delayed refresh with stale expectedMode=ModeError not to overwrite ModeIdle, got %+v", hist[len(hist)-1])
	}

	// 2. Execution-safety barrier independently blocks ModeIdle with healthy printer telemetry and renders XG-205
	stage.Store(0)
	client.setHardwareFault(false, "", "")
	client.refreshPrinterHealthTelemetry(ctx)
	if err := client.cfg.StateStore.SaveJob(ctx, contracts.PrintJobCommand{
		JobID: "job-exec-unsafe", KioskID: "kiosk-refresh", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}, contracts.JobStatusPausedError); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	client.syncCustomerServiceState(ctx)
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeIdle, QRContent: "https://xeroxgo.test/kiosk"})
	hist = client.RenderHistory()
	if hist[len(hist)-1].Mode != ui_ipc.ModeError || hist[len(hist)-1].ErrorCode != ErrCodeExecutionSafetyBarrier {
		t.Fatalf("expected XG-205 execution-safety barrier and ModeIdle suppression, got %+v", hist[len(hist)-1])
	}

	// 3. Persistence barrier independently blocks ModeIdle with healthy printer telemetry and renders XG-302
	client.setPersistenceReadBarrier(fmt.Errorf("sqlite read failure"))
	client.syncCustomerServiceState(ctx)
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeIdle, QRContent: "https://xeroxgo.test/kiosk"})
	hist = client.RenderHistory()
	if hist[len(hist)-1].Mode != ui_ipc.ModeError || hist[len(hist)-1].ErrorCode != ErrCodePersistenceFailure {
		t.Fatalf("expected XG-302 persistence barrier and ModeIdle suppression, got %+v", hist[len(hist)-1])
	}

	// 4. Existing scheduleResetToIdle timer behavior remains intact when healthy
	client2, ctx2, cancel2 := newErrorRefreshTestClient(t, func(ctx context.Context, _ int) contracts.PrinterHealth {
		return healthyBaseSnapshot(time.Now().UTC())
	})
	defer cancel2()
	client2.refreshPrinterHealthTelemetry(ctx2)
	_ = client2.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeCompleted, Message: "Printing Complete!"})
	client2.scheduleResetToIdle(25 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := client2.RenderHistory()
		if len(h) >= 2 && h[len(h)-1].Mode == ui_ipc.ModeIdle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected scheduleResetToIdle timer to transition ModeCompleted -> ModeIdle, got %+v", client2.RenderHistory())
}
