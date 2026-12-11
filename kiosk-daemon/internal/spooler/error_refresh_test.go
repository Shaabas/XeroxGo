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

	// Recalibrate paper inventory after physical depletion before cycle 3 completes recovery
	if _, err := client.cfg.StateStore.CalibratePaperTraySnapshot(ctx, 100); err != nil {
		t.Fatalf("CalibratePaperTraySnapshot: %v", err)
	}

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
	client.activeJobCount.Store(int32(len(client.activeJobs)))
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

	// 1. Active PIN entry -> printer fault -> transaction cleared, keypad blocked, XG-101 displayed, new input blocked
	client1, ctx1, cancel1 := newErrorRefreshTestClient(t, healthFn)
	defer cancel1()
	client1.refreshPrinterHealthTelemetry(ctx1)

	src1 := input.NewSimulatedSource(16)
	pinCtrl1, err := pin.NewController(pin.Config{
		KioskID: "kiosk-refresh",
		LookupClient: &stubPINLookupWithOrder{
			ord:  &cloud.OrderDetails{OrderID: "ord-pin", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", TotalPricePaise: 500},
			sess: &cloud.SessionDetails{SessionID: "sess-pin", OrderID: "ord-pin", Status: "PAYMENT_PENDING", ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339), SecondsRemaining: 300},
			att:  &cloud.PaymentAttemptDetails{AttemptID: "att-pin", OrderID: "ord-pin", SessionID: "sess-pin", AmountPaise: 500, QRPayload: "upi://pay"},
		},
		RenderScreen: client1.renderScreen,
	}, src1)
	if err != nil {
		t.Fatalf("pin.NewController: %v", err)
	}
	pinCtrl1.SetAvailability(true, "")
	pinCtrl1.Start(ctx1)
	defer pinCtrl1.Stop()
	client1.pinController = pinCtrl1

	src1.EmitDigits("12")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := client1.RenderHistory()
		if len(h) > 0 && h[len(h)-1].Mode == ui_ipc.ModePINEntry && h[len(h)-1].PINDigits == "12" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h1 := client1.RenderHistory()
	if len(h1) == 0 || h1[len(h1)-1].Mode != ui_ipc.ModePINEntry {
		t.Fatalf("expected ModePINEntry before fault, got %+v", h1)
	}

	// Fault arrives during PIN entry -> controller blocked, transaction cleared, abandoned ModePINEntry replaced by XG-101
	stage.Store(1)
	client1.CheckPrinterHealth(ctx1)
	if !pinCtrl1.IsBlocked() || pinCtrl1.HasActiveTransaction() {
		t.Fatalf("expected pinCtrl1 blocked and cleared on fault (blocked=%v activeTx=%v)", pinCtrl1.IsBlocked(), pinCtrl1.HasActiveTransaction())
	}
	h1 = client1.RenderHistory()
	if h1[len(h1)-1].Mode != ui_ipc.ModeError || h1[len(h1)-1].ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected XG-101 Paper Jam after fault during PIN entry, got %+v", h1[len(h1)-1])
	}

	// New keypad input remains blocked while unavailable
	preInputLen := len(h1)
	src1.EmitDigits("34")
	src1.EmitSubmit()
	time.Sleep(30 * time.Millisecond)
	if pinCtrl1.HasActiveTransaction() || len(client1.RenderHistory()) != preInputLen {
		t.Fatalf("expected keypad input blocked while unavailable, history=%+v", client1.RenderHistory()[preInputLen:])
	}

	// 2. Actual payment-pending screen -> delayed healthy refresh protected, then printer fault cancels & displays XG-101
	client2, ctx2, cancel2 := newErrorRefreshTestClient(t, healthFn)
	defer cancel2()
	stage.Store(0)
	client2.refreshPrinterHealthTelemetry(ctx2)

	src2 := input.NewSimulatedSource(16)
	pinCtrl2, err := pin.NewController(pin.Config{
		KioskID: "kiosk-refresh",
		LookupClient: &stubPINLookupWithOrder{
			ord:  &cloud.OrderDetails{OrderID: "ord-pay", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", TotalPricePaise: 500},
			sess: &cloud.SessionDetails{SessionID: "sess-pay", OrderID: "ord-pay", Status: "PAYMENT_PENDING", ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339), SecondsRemaining: 300},
			att:  &cloud.PaymentAttemptDetails{AttemptID: "att-pay", OrderID: "ord-pay", SessionID: "sess-pay", AmountPaise: 500, QRPayload: "upi://pay"},
		},
		RenderScreen: client2.renderScreen,
	}, src2)
	if err != nil {
		t.Fatalf("pin.NewController: %v", err)
	}
	pinCtrl2.SetAvailability(true, "")
	pinCtrl2.Start(ctx2)
	defer pinCtrl2.Stop()
	client2.pinController = pinCtrl2

	src2.EmitDigits("1234")
	src2.EmitSubmit()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h := client2.RenderHistory()
		if len(h) > 0 && h[len(h)-1].Mode == ui_ipc.ModePaymentPending && pinCtrl2.HasActiveTransaction() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h2 := client2.RenderHistory()
	if len(h2) == 0 || h2[len(h2)-1].Mode != ui_ipc.ModePaymentPending {
		t.Fatalf("expected ModePaymentPending before fault, got %+v", h2)
	}

	// Delayed background refresh while healthy cannot overwrite legitimately owned ModePaymentPending
	preDelayedLen := len(h2)
	client2.syncCustomerServiceState(ctx2)
	_ = client2.renderMachineErrorScreenWithExpectedMode(ctx2, ui_ipc.ModeIdle)
	for _, st := range client2.RenderHistory()[preDelayedLen:] {
		if st.Mode == ui_ipc.ModeError {
			t.Fatalf("expected delayed background refresh not to overwrite healthy ModePaymentPending, got %+v", client2.RenderHistory()[preDelayedLen:])
		}
	}

	// Now printer fault occurs -> transaction cleared and abandoned ModePaymentPending replaced by XG-101
	stage.Store(1)
	client2.CheckPrinterHealth(ctx2)
	if !pinCtrl2.IsBlocked() || pinCtrl2.HasActiveTransaction() {
		t.Fatalf("expected payment-pending transaction cleared and blocked on fault (blocked=%v activeTx=%v)", pinCtrl2.IsBlocked(), pinCtrl2.HasActiveTransaction())
	}
	h2 = client2.RenderHistory()
	if h2[len(h2)-1].Mode != ui_ipc.ModeError || h2[len(h2)-1].ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected XG-101 Paper Jam after fault on ModePaymentPending, got %+v", h2[len(h2)-1])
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

	// 1. Delayed machine refresh cannot overwrite ModePrinting when an active job owns execution
	client.activeMu.Lock()
	client.activeJobs["job-exec-owner"] = true
	client.activeJobCount.Store(int32(len(client.activeJobs)))
	client.activeMu.Unlock()
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModePrinting, CurrentPage: 1, TotalPages: 2})
	stage.Store(1)
	client.refreshPrinterHealthTelemetry(ctx)
	_ = client.renderMachineErrorScreenWithExpectedMode(ctx, ui_ipc.ModeIdle)
	hist := client.RenderHistory()
	if len(hist) != 1 || hist[0].Mode != ui_ipc.ModePrinting {
		t.Fatalf("expected delayed machine refresh not to take over active ModePrinting, got %+v", hist)
	}

	// When execution ownership is released (abandoned ModePrinting), CheckPrinterHealth transitions to XG-101
	client.activeMu.Lock()
	delete(client.activeJobs, "job-exec-owner")
	client.activeJobCount.Store(int32(len(client.activeJobs)))
	client.activeMu.Unlock()
	client.CheckPrinterHealth(ctx)
	hist = client.RenderHistory()
	if hist[len(hist)-1].Mode != ui_ipc.ModeError || hist[len(hist)-1].ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected abandoned ModePrinting to transition to XG-101, got %+v", hist[len(hist)-1])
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
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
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

	// 4. Completion timer expires while healthy -> transitions ModeCompleted -> ModeIdle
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
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h2 := client2.RenderHistory()
	if len(h2) < 2 || h2[len(h2)-1].Mode != ui_ipc.ModeIdle {
		t.Fatalf("expected scheduleResetToIdle timer when healthy to transition ModeCompleted -> ModeIdle, got %+v", h2)
	}

	// 5. Authoritative machine error replaces ModeCompleted before timer expiry (and remains displayed after expiry)
	var unavailStage atomic.Int32
	client3, ctx3, cancel3 := newErrorRefreshTestClient(t, func(ctx context.Context, _ int) contracts.PrinterHealth {
		now := time.Now().UTC()
		if unavailStage.Load() == 1 {
			h := healthyBaseSnapshot(now)
			h.Online = false
			h.State = "ERROR"
			h.EvaluatedHealth = contracts.EvaluatedHealthFault
			h.PaperJam = true
			return h
		}
		return healthyBaseSnapshot(now)
	})
	defer cancel3()
	client3.refreshPrinterHealthTelemetry(ctx3)
	_ = client3.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModeCompleted, Message: "Printing Complete!"})
	client3.scheduleResetToIdle(200 * time.Millisecond)
	unavailStage.Store(1)
	client3.CheckPrinterHealth(ctx3)
	h3 := client3.RenderHistory()
	if len(h3) < 2 || h3[len(h3)-1].Mode != ui_ipc.ModeError || h3[len(h3)-1].ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected authoritative machine error to replace ModeCompleted before timer expiry, got %+v", h3)
	}
	// Wait for completion timer expiry and verify ModeError remains displayed
	time.Sleep(230 * time.Millisecond)
	h3 = client3.RenderHistory()
	if h3[len(h3)-1].Mode != ui_ipc.ModeError || h3[len(h3)-1].ErrorCode != ErrCodePaperJam {
		t.Fatalf("expected ModeError XG-101 to remain displayed after completion timer expiry, got %+v", h3)
	}
}

func TestLiveMonitoredReadinessEvaluation_DoesNotBlockOnActiveMu(t *testing.T) {
	client, ctx, cancel := newErrorRefreshTestClient(t, func(ctx context.Context, _ int) contracts.PrinterHealth {
		return healthyBaseSnapshot(time.Now().UTC())
	})
	defer cancel()

	client.refreshPrinterHealthTelemetry(ctx)

	cmd := contracts.PrintJobCommand{
		JobID:           "job-live-mon-lock-free",
		OrderID:         "ord-live-mon-lock-free",
		KioskID:         "kiosk-err-refresh-1",
		DownloadURL:     "/api/k/kiosk-err-refresh-1/orders/ord-live-mon-lock-free/jobs/job-live-mon-lock-free/pdf",
		SHA256Checksum:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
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
	if err := client.cfg.StateStore.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	if err := client.cfg.StateStore.MarkJobSubmitting(ctx, cmd.JobID); err != nil {
		t.Fatalf("MarkJobSubmitting: %v", err)
	}
	if err := client.cfg.StateStore.RecordJobSubmission(ctx, cmd.JobID, "HPTank-101"); err != nil {
		t.Fatalf("RecordJobSubmission: %v", err)
	}

	client.setMonitoredJob(cmd.JobID, true)
	defer client.setMonitoredJob(cmd.JobID, false)

	// Hold activeMu while readiness evaluation and ModeIdle render execute in another goroutine.
	// With monitoredMu decoupled from activeMu, neither effectiveCustomerServiceReadiness nor
	// renderScreen(ModeIdle) -> CurrentHealthSnapshot -> computeExecutionSafety -> isLiveMonitoredJob blocks.
	client.activeMu.Lock()

	type evalResult struct {
		ready     bool
		reason    string
		execSafe  bool
		renderErr error
	}
	done := make(chan evalResult, 1)
	go func() {
		ready, reason, snap := client.effectiveCustomerServiceReadiness(ctx)
		renderErr := client.renderScreen(ui_ipc.ScreenState{
			Mode:      ui_ipc.ModeIdle,
			QRContent: "https://xeroxgo.test/kiosk",
			Message:   "Ready to print",
		})
		done <- evalResult{
			ready:     ready,
			reason:    reason,
			execSafe:  snap.ExecutionSafe,
			renderErr: renderErr,
		}
	}()

	var res evalResult
	select {
	case res = <-done:
	case <-time.After(500 * time.Millisecond):
		client.activeMu.Unlock()
		t.Fatal("readiness evaluation / ModeIdle render deadlocked or blocked while activeMu was held")
	}
	client.activeMu.Unlock()

	if !res.ready || !res.execSafe || res.reason != "" || res.renderErr != nil {
		t.Fatalf("expected ready=true, execSafe=true, reason=\"\", renderErr=nil while activeMu held; got %+v", res)
	}
}
