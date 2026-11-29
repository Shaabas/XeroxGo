package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"net/http"
	"net/http/httptest"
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

type stubPINLookupWithOrder struct {
	ord  *cloud.OrderDetails
	sess *cloud.SessionDetails
	att  *cloud.PaymentAttemptDetails
}

func (s *stubPINLookupWithOrder) LookupOrderByPIN(ctx context.Context, pinCode string) (*cloud.OrderDetails, error) {
	return s.ord, nil
}
func (s *stubPINLookupWithOrder) ClaimOrder(ctx context.Context, orderID string) (*cloud.SessionDetails, error) {
	return s.sess, nil
}
func (s *stubPINLookupWithOrder) ReleaseOrder(ctx context.Context, orderID, sessionID string) error {
	return nil
}
func (s *stubPINLookupWithOrder) CancelSession(ctx context.Context, sessionID string) error {
	return nil
}
func (s *stubPINLookupWithOrder) GetSession(ctx context.Context, sessionID string) (*cloud.SessionDetails, error) {
	return s.sess, nil
}
func (s *stubPINLookupWithOrder) InitiatePayment(ctx context.Context, sessionID string) (*cloud.PaymentAttemptDetails, error) {
	return s.att, nil
}

func TestSpooler_OwnOrderDeferredRecovery_DuringActivePINTransaction(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "own_deferred.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 50); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	pdfBytes := []byte("%PDF-1.4\n1 0 obj<</Type/Catalog>>endobj\n%%EOF\n")
	h := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(h[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pdfBytes)
	}))
	defer srv.Close()

	var mu sync.Mutex
	cupsAdm := contracts.AcceptingJobsAccepting
	var submissions atomic.Int32

	src := input.NewSimulatedSource(16)
	pinCtrl, err := pin.NewController(pin.Config{
		KioskID: "kiosk-own-def",
		LookupClient: &stubPINLookupWithOrder{
			ord:  &cloud.OrderDetails{OrderID: "ord-own", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", TotalPricePaise: 500},
			sess: &cloud.SessionDetails{SessionID: "sess-own", OrderID: "ord-own", Status: "PAYMENT_PENDING", ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339), SecondsRemaining: 300},
			att:  &cloud.PaymentAttemptDetails{AttemptID: "att-own", OrderID: "ord-own", SessionID: "sess-own", AmountPaise: 500, QRPayload: "upi://pay"},
		},
		RenderScreen: func(ui_ipc.ScreenState) error { return nil },
	}, src)
	if err != nil {
		t.Fatalf("pin.NewController: %v", err)
	}
	pinCtrl.SetAvailability(true, "")
	pinCtrl.Start(ctx)
	defer pinCtrl.Stop()

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-own-def",
		CUPSQueue:              "MockPrinter",
		IdleQRContent:          "https://kiosk.test/qr",
		ConfiguredTrayCapacity: 250,
		DownloadDir:            tmpDir,
		TrustedOrigins:         []string{"127.0.0.1"},
		HTTPClient:             srv.Client(),
		StateStore:             st,
		ScreenSink:             func(*image.RGBA) error { return nil },
		MockHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			mu.Lock()
			ca := cupsAdm
			mu.Unlock()
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online:                 true,
				State:                  "IDLE",
				EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
				LocalCUPSAdmission:     ca,
				PaperTrayStatus:        "OK",
				EstimatedSheets:        sheets,
				ConfiguredTrayCapacity: 250,
				InventoryCalibrated:    true,
				ExecutionSafe:          true,
				TonerLevelPercent:      90,
				TonerLevelKnown:        true,
				DrumLifePercent:        95,
				DrumLifeKnown:          true,
				EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
				UpdatedAt:              now,
			}
		},
		MockCUPSPrint: func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			submissions.Add(1)
			if onPage != nil {
				onPage(cmd.TotalSheets)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.pinController = pinCtrl
	// Acquire initial healthy ACCEPTING telemetry before customer transaction starts
	client.CheckPrinterHealth(ctx)

	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	go client.jobWorker(workerCtx)

	src.EmitDigits("1234")
	src.EmitSubmit()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active, ord := pinCtrl.ActiveTransaction(); active && ord == "ord-own" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if active, ord := pinCtrl.ActiveTransaction(); !active || ord != "ord-own" {
		t.Fatalf("expected active PIN transaction for ord-own, got active=%v ord=%q", active, ord)
	}

	// Flip LocalCUPSAdmission to NOT_ACCEPTING via telemetry refresh (without clearing pinCtrl via SetAvailability)
	// and admit ord-own through checkAndAdmitOrder so it is durably persisted and deferred.
	mu.Lock()
	cupsAdm = contracts.AcceptingJobsNotAccepting
	mu.Unlock()
	client.refreshPrinterHealthTelemetry(ctx)

	cmd := contracts.PrintJobCommand{
		JobID:          "job_own_1",
		OrderID:        "ord-own",
		DocumentIndex:  0,
		TotalDocuments: 1,
		KioskID:        "kiosk-own-def",
		DownloadURL:    srv.URL + "/doc.pdf",
		SHA256Checksum: checksum,
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	client.checkAndAdmitOrder("ord-own", 1)

	// Explicitly assert matching transaction remains active and job is deferred immediately before draining
	if active, ord := pinCtrl.ActiveTransaction(); !active || ord != "ord-own" {
		t.Fatalf("expected ord-own transaction to remain active before drain, got active=%v ord=%q", active, ord)
	}
	client.deferredMu.Lock()
	defCount := len(client.deferredJobs)
	client.deferredMu.Unlock()
	if defCount != 1 {
		t.Fatalf("expected 1 deferred job for ord-own before drain, got %d", defCount)
	}

	// While NOT_ACCEPTING, drainDeferredJobsIfSafe must NOT enqueue
	client.drainDeferredJobsIfSafe(ctx)
	if submissions.Load() != 0 {
		t.Fatalf("expected 0 submissions while NOT_ACCEPTING, got %d", submissions.Load())
	}

	// Restore LocalCUPSAdmission to ACCEPTING -> own order MUST drain immediately while pinCtrl has ord-own active!
	mu.Lock()
	cupsAdm = contracts.AcceptingJobsAccepting
	mu.Unlock()
	client.refreshPrinterHealthTelemetry(ctx)
	client.drainDeferredJobsIfSafe(ctx)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sj, _ := st.GetJob(ctx, "job_own_1")
		if sj != nil && sj.Status == contracts.JobStatusCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	sj, _ := st.GetJob(ctx, "job_own_1")
	if sj == nil || sj.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected job_own_1 COMPLETED, got %+v", sj)
	}
	if submissions.Load() != 1 {
		t.Fatalf("expected exactly 1 submission, got %d", submissions.Load())
	}
	if pinCtrl.HasActiveTransaction() {
		t.Fatal("expected pinCtrl to reset to idle after own deferred order transferred to execution")
	}
}

func TestSpooler_UnrelatedDeferredOrder_DoesNotInterruptActivePINTransaction(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "unrelated_deferred.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 50)

	src := input.NewSimulatedSource(16)
	pinCtrl, err := pin.NewController(pin.Config{
		KioskID: "kiosk-unrel-def",
		LookupClient: &stubPINLookupWithOrder{
			ord:  &cloud.OrderDetails{OrderID: "ord-cust", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", TotalPricePaise: 500},
			sess: &cloud.SessionDetails{SessionID: "sess-cust", OrderID: "ord-cust", Status: "PAYMENT_PENDING", ExpiresAt: time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339), SecondsRemaining: 300},
			att:  &cloud.PaymentAttemptDetails{AttemptID: "att-cust", OrderID: "ord-cust", SessionID: "sess-cust", AmountPaise: 500, QRPayload: "upi://pay"},
		},
		RenderScreen: func(ui_ipc.ScreenState) error { return nil },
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
	for time.Now().Before(deadline) {
		if active, ord := pinCtrl.ActiveTransaction(); active && ord == "ord-cust" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-unrel-def",
		CUPSQueue:              "MockPrinter",
		IdleQRContent:          "https://kiosk.test/qr",
		ConfiguredTrayCapacity: 250,
		DownloadDir:            tmpDir,
		StateStore:             st,
		ScreenSink:             func(*image.RGBA) error { return nil },
		MockHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online:                 true,
				State:                  "IDLE",
				EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
				LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
				PaperTrayStatus:        "OK",
				EstimatedSheets:        sheets,
				ConfiguredTrayCapacity: 250,
				InventoryCalibrated:    true,
				ExecutionSafe:          true,
				TonerLevelPercent:      90,
				TonerLevelKnown:        true,
				DrumLifePercent:        95,
				DrumLifeKnown:          true,
				EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
				UpdatedAt:              now,
			}
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.pinController = pinCtrl

	unrelatedCmd := contracts.PrintJobCommand{
		JobID:          "job_other_1",
		OrderID:        "ord-other",
		DocumentIndex:  0,
		TotalDocuments: 1,
		KioskID:        "kiosk-unrel-def",
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	if err := st.SaveJob(ctx, unrelatedCmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob unrelatedCmd: %v", err)
	}
	client.deferJobsInOrder([]contracts.PrintJobCommand{unrelatedCmd})
	client.CheckPrinterHealth(ctx)
	client.drainDeferredJobsIfSafe(ctx)

	if !pinCtrl.HasActiveTransaction() || pinCtrl.ActiveOrderID() != "ord-cust" {
		t.Fatal("unrelated deferred order must NOT interrupt active PIN transaction for ord-cust")
	}
	if len(client.jobQueue) != 0 {
		t.Fatalf("unrelated deferred order must NOT be enqueued during active PIN transaction, got %d", len(client.jobQueue))
	}

	// TakeOverForExecution / ResetToIdleForOrder with wrong orderID must NOT clear ord-cust
	if pinCtrl.TakeOverForExecution("ord-other") {
		t.Fatal("TakeOverForExecution(ord-other) must not clear active transaction for ord-cust")
	}
	if pinCtrl.ResetToIdleForOrder("ord-other") {
		t.Fatal("ResetToIdleForOrder(ord-other) must not clear active transaction for ord-cust")
	}
	if !pinCtrl.HasActiveTransaction() || pinCtrl.IsBlocked() {
		t.Fatal("active transaction for ord-cust should remain active and unblocked")
	}

	// processJob for an unrelated order must defer without clearing ord-cust
	client.processJob(ctx, unrelatedCmd)
	if !pinCtrl.HasActiveTransaction() || pinCtrl.ActiveOrderID() != "ord-cust" {
		t.Fatal("processJob for unrelated order must not clear ord-cust")
	}

	// Once ord-cust finishes/resets, ord-other can drain
	if !pinCtrl.ResetToIdleForOrder("ord-cust") {
		t.Fatal("ResetToIdleForOrder(ord-cust) should return true")
	}
	client.drainDeferredJobsIfSafe(ctx)
	if len(client.jobQueue) != 1 {
		t.Fatalf("expected ord-other to drain once PIN transaction ended, got queued=%d", len(client.jobQueue))
	}
}

func TestSpooler_DrainDeferredJobs_FailsClosedOnMissingOrIncompleteDurableState(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "fail_closed_def.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	_ = st.ResetPaperTray(ctx, 50)

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-fc-def",
		CUPSQueue:              "MockPrinter",
		IdleQRContent:          "https://kiosk.test/qr",
		ConfiguredTrayCapacity: 250,
		DownloadDir:            tmpDir,
		StateStore:             st,
		ScreenSink:             func(*image.RGBA) error { return nil },
		MockHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online:                 true,
				State:                  "IDLE",
				EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
				LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
				PaperTrayStatus:        "OK",
				EstimatedSheets:        sheets,
				ConfiguredTrayCapacity: 250,
				InventoryCalibrated:    true,
				ExecutionSafe:          true,
				TonerLevelPercent:      90,
				TonerLevelKnown:        true,
				DrumLifePercent:        95,
				DrumLifeKnown:          true,
				EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
				UpdatedAt:              now,
			}
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.CheckPrinterHealth(ctx)

	// 1. Non-persisted command in deferredJobs must fail closed
	nonPersisted := contracts.PrintJobCommand{
		JobID:          "job-nonpersisted",
		OrderID:        "ord-nonpersisted",
		DocumentIndex:  0,
		TotalDocuments: 1,
		KioskID:        "kiosk-fc-def",
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	client.deferJobsInOrder([]contracts.PrintJobCommand{nonPersisted})
	client.drainDeferredJobsIfSafe(ctx)
	if len(client.jobQueue) != 0 {
		t.Fatalf("expected non-persisted deferred job to fail closed, got queued=%d", len(client.jobQueue))
	}

	// 2. Incomplete multi-doc order (doc 0 of 2) must fail closed
	client.deferredMu.Lock()
	client.deferredJobs = nil
	client.deferredMu.Unlock()
	incomplete := contracts.PrintJobCommand{
		JobID:          "job-inc-0",
		OrderID:        "ord-inc",
		DocumentIndex:  0,
		TotalDocuments: 2,
		KioskID:        "kiosk-fc-def",
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	if err := st.SaveJob(ctx, incomplete, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob incomplete: %v", err)
	}
	client.deferJobsInOrder([]contracts.PrintJobCommand{incomplete})
	client.drainDeferredJobsIfSafe(ctx)
	if len(client.jobQueue) != 0 {
		t.Fatalf("expected incomplete multi-doc deferred order to fail closed, got queued=%d", len(client.jobQueue))
	}
}
