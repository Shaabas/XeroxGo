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
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/pkg/contracts"
)

func TestSpoolerCanonical_LocalCUPSAdmissionAndRecoveryBarrier(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "cups_adm.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(1)
	sum := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(sum[:])
	var cupsMode atomic.Int32 // 0=NOT_ACCEPTING, 1=UNKNOWN, 2=JAM, 3=ACCEPTING
	var nextFlipMode atomic.Int32
	nextFlipMode.Store(-1)
	var client *Client
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := nextFlipMode.Swap(-1); m >= 0 && client != nil {
			cupsMode.Store(m)
			client.refreshPrinterHealthTelemetry(context.Background())
		}
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	var lpCalls atomic.Int32
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			lpCalls.Add(1)
			return []byte("request id is HPTank-501 (1 file(s))"), nil
		}
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "not-completed" {
					return []byte(""), nil
				}
			}
			return []byte("printer HPTank is idle. enabled"), nil
		}
		return []byte(""), nil
	}

	client, err = NewClient(ClientConfig{
		CloudURL:               wsURLFromHTTP(pdfSrv.URL),
		KioskID:                "kiosk-local-cups-adm",
		KioskSecret:            "test-secret",
		StateStore:             st,
		CUPSQueue:              "HPTank",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test/cups",
		HealthPollInterval:     20 * time.Millisecond,
		ConfiguredTrayCapacity: 250,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             withEmptyNativeIPPEvidence(runner),
		SNMPPoller: func(ctx context.Context) printer.HardwareTelemetry {
			return printer.HardwareTelemetry{Online: true, HasLife: true, LifeCount: 1000, CounterIndex: "1.1", CounterUnit: 8, HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC()}
		},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			res := printer.IPPPrinterStateResult{
				Source:            printer.CapabilitySourceCUPSQueue,
				Queue:             queue,
				State:             printer.IPPPrinterStateIdle,
				RawState:          "idle",
				EndpointReachable: true,
				QueueAccessible:   true,
				ObservedAt:        time.Now().UTC(),
			}
			switch cupsMode.Load() {
			case 0:
				res.AcceptingJobs = printer.AcceptingJobsNotAccepting
			case 1:
				res.AcceptingJobs = printer.AcceptingJobsUnknown
			case 2:
				res.State = printer.IPPPrinterStateStopped
				res.AcceptingJobs = printer.AcceptingJobsAccepting
				res.ParsedReasons = []printer.IPPPrinterReason{{Raw: "media-jam-error", Keyword: "media-jam", Severity: printer.SeverityError}}
				res.PaperJam = true
			default:
				res.AcceptingJobs = printer.AcceptingJobsAccepting
			}
			return res, nil
		},
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// 1. Local CUPS NOT_ACCEPTING blocks fresh physical submission (during preparation -> FAILED_REFUNDABLE, 0 lp)
	cupsMode.Store(3)
	client.CheckPrinterHealth(ctx)
	nextFlipMode.Store(0)
	cmd1 := contracts.PrintJobCommand{
		JobID: "job-cups-no", OrderID: "ord-cups-no", TotalDocuments: 1, KioskID: "kiosk-local-cups-adm",
		DownloadURL: canonicalTestDownloadURL("kiosk-local-cups-adm", "ord-cups-no", "job-cups-no"), SHA256Checksum: pdfSum, TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched)
	client.processJob(ctx, cmd1)
	if j, _ := st.GetJob(ctx, cmd1.JobID); j == nil || j.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected FAILED_REFUNDABLE on local CUPS NOT_ACCEPTING, got %+v", j)
	}
	_ = st.MarkOutcomeSynced(ctx, cmd1.JobID, 1)
	if lpCalls.Load() != 0 {
		t.Fatalf("expected 0 lp calls, got %d", lpCalls.Load())
	}

	// 2. Local CUPS UNKNOWN admission fails closed (0 lp)
	cupsMode.Store(3)
	client.CheckPrinterHealth(ctx)
	nextFlipMode.Store(1)
	cmd2 := contracts.PrintJobCommand{
		JobID: "job-cups-unk", OrderID: "ord-cups-unk", TotalDocuments: 1, KioskID: "kiosk-local-cups-adm",
		DownloadURL: canonicalTestDownloadURL("kiosk-local-cups-adm", "ord-cups-unk", "job-cups-unk"), SHA256Checksum: pdfSum, TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd2, contracts.JobStatusDispatched)
	client.processJob(ctx, cmd2)
	if j, _ := st.GetJob(ctx, cmd2.JobID); j == nil || j.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected FAILED_REFUNDABLE on local CUPS UNKNOWN admission, got %+v", j)
	}
	_ = st.MarkOutcomeSynced(ctx, cmd2.JobID, 1)
	if lpCalls.Load() != 0 {
		t.Fatalf("expected 0 lp calls, got %d", lpCalls.Load())
	}

	// 3. Verified recovery confirmation barrier across consecutive healthy cycles
	cupsMode.Store(2)
	hFault := client.CheckPrinterHealth(ctx)
	if hFault.EvaluatedHealth != contracts.EvaluatedHealthFault || !hFault.PaperJam {
		t.Fatalf("expected FAULT+PaperJam, got %s jam=%v", hFault.EvaluatedHealth, hFault.PaperJam)
	}
	cupsMode.Store(3)
	for i := 1; i < client.requiredRecoveryCount; i++ {
		hMid := client.CheckPrinterHealth(ctx)
		if hMid.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("cycle %d/%d should remain FAULT under recovery barrier, got %s", i, client.requiredRecoveryCount, hMid.EvaluatedHealth)
		}
	}
	hRec := client.CheckPrinterHealth(ctx)
	if hRec.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
		t.Fatalf("expected HEALTHY after %d consecutive cycles, got %s", client.requiredRecoveryCount, hRec.EvaluatedHealth)
	}
}

func TestSpoolerCanonical_ActivePrint_RealStructuredCUPSRunner(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "real_cups_ipp.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(sum[:])
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	var phase atomic.Int32 // 0=IDLE+ACCEPTING, 1=PROCESSING+local NOT_ACCEPTING, 2=COMPLETED
	var holdCalled atomic.Bool
	var cancelCalled atomic.Bool

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if name == "lp" {
			for i, a := range args {
				if a == "-H" && i+1 < len(args) && args[i+1] == "hold" {
					holdCalled.Store(true)
					return []byte(""), nil
				}
			}
			phase.Store(1)
			go func() {
				time.Sleep(220 * time.Millisecond)
				phase.Store(2)
			}()
			return []byte("request id is HPTank-777 (1 file(s))"), nil
		}
		if name == "cancel" {
			cancelCalled.Store(true)
			return []byte(""), nil
		}
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) {
					if args[i+1] == "completed" {
						if phase.Load() == 2 {
							return []byte("HPTank-777 user 1024 Sat Nov 28 22:00:00 2026\n\tjob-completed-successfully"), nil
						}
						return []byte(""), nil
					}
					if args[i+1] == "not-completed" {
						if phase.Load() == 1 {
							return []byte("HPTank-777 user 1024 Sat Nov 28 22:00:00 2026"), nil
						}
						return []byte(""), nil
					}
				}
			}
			return []byte("printer HPTank is idle. enabled"), nil
		}
		if name == "ipptool" {
			if strings.Contains(joined, "ipp://localhost:631/printers/HPTank") {
				if phase.Load() == 1 {
					return []byte("printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = false\nprinter-state-reasons (keyword) = none\n"), nil
				}
				return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), nil
			}
			if phase.Load() == 2 {
				return []byte("job-state (enum) = completed\njob-state-reasons (keyword) = job-completed-successfully\njob-media-sheets-completed (integer) = 2\n"), nil
			}
			return []byte("job-state (enum) = processing\njob-state-reasons (keyword) = job-printing\njob-media-sheets-completed (integer) = 1\n"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               wsURLFromHTTP(pdfSrv.URL),
		KioskID:                "kiosk-real-cups-ipp",
		KioskSecret:            "test-secret",
		StateStore:             st,
		CUPSQueue:              "HPTank",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test/realcups",
		HealthPollInterval:     15 * time.Millisecond,
		ConfiguredTrayCapacity: 250,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             withEmptyNativeIPPEvidence(runner),
		SNMPPoller: func(ctx context.Context) printer.HardwareTelemetry {
			life := int64(1000)
			stStr := "IDLE"
			if phase.Load() == 1 {
				life = 1001
				stStr = "PRINTING"
			} else if phase.Load() == 2 {
				life = 1002
			}
			return printer.HardwareTelemetry{Online: true, HasLife: true, LifeCount: life, CounterIndex: "1.1", CounterUnit: 8, HasCounterMeta: true, HasFlags: true, StatusState: stStr, ObservedAt: time.Now().UTC()}
		},
		CapabilityPolicy: &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
		MockIPPState:     testHealthyIPPState,
		MockSNMPHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			h := testHealthySNMPHealth(ctx, sheets)
			if phase.Load() == 1 {
				h.State = "PRINTING"
			}
			return h
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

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
		JobID: "job-real-cups-ipp-01", OrderID: "ord-real-cups-ipp-01", TotalDocuments: 1, KioskID: "kiosk-real-cups-ipp",
		DownloadURL: canonicalTestDownloadURL("kiosk-real-cups-ipp", "ord-real-cups-ipp-01", "job-real-cups-ipp-01"), SHA256Checksum: pdfSum, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
	client.processJob(ctx, cmd)

	if holdCalled.Load() || cancelCalled.Load() {
		t.Fatalf("expected active CUPS job NOT to be held/cancelled during local CUPS non-acceptance (hold=%v cancel=%v)", holdCalled.Load(), cancelCalled.Load())
	}
	if j, _ := st.GetJob(ctx, cmd.JobID); j == nil || j.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected COMPLETED, got %+v", j)
	}
	if sheets, cal, _ := st.GetPaperSupply(ctx); !cal || sheets != 98 {
		t.Fatalf("expected calibrated=true sheets=98, got cal=%v sheets=%d", cal, sheets)
	}
}

func TestSpoolerCanonical_AtomicSnapshot_MutuallyExclusiveAcceptanceNeverCombines(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "atomic_snap.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	var cycle atomic.Int32
	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-atomic-snap",
		StateStore:             st,
		CUPSQueue:              "HPTank",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test/atomic",
		ConfiguredTrayCapacity: 250,
		ScreenSink:             func(*image.RGBA) error { return nil },
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			acc := printer.AcceptingJobsNotAccepting
			if cycle.Load()%2 == 1 {
				acc = printer.AcceptingJobsAccepting
			}
			return printer.IPPPrinterStateResult{
				Source: printer.CapabilitySourceCUPSQueue, Queue: queue, State: printer.IPPPrinterStateIdle, RawState: "idle",
				AcceptingJobs: acc, EndpointReachable: true, QueueAccessible: true, ObservedAt: time.Now().UTC(),
			}, nil
		},
		MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			acc := printer.AcceptingJobsAccepting
			if cycle.Load()%2 == 1 {
				acc = printer.AcceptingJobsNotAccepting
			}
			return printer.IPPPrinterStateResult{
				Source: printer.CapabilitySourceNativeIPP, Queue: queue, State: printer.IPPPrinterStateIdle, RawState: "idle",
				AcceptingJobs: acc, EndpointReachable: true, QueueAccessible: true, ObservedAt: time.Now().UTC(),
			}, nil
		},
		MockSNMPHealth: testHealthySNMPHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	client.CheckPrinterHealth(ctx)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				cycle.Add(1)
				client.CheckPrinterHealth(ctx)
			}
		}
	}()

	for i := 0; i < 400; i++ {
		if ok, reason := client.canAdmitFreshPhysicalSubmission(ctx); ok {
			close(stop)
			t.Fatalf("mutually exclusive local/native acceptance combined into accepted submission on iter %d (reason=%q)", i, reason)
		}
	}
	close(stop)
}

func TestSpoolerCanonical_LocalCUPSFlipAtPreSubmissionHook_AndDeferredDrainOnce(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "local_hook_flip.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(sum[:])
	var downloadHits atomic.Int32
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pdf") {
			downloadHits.Add(1)
		}
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	var localCUPSMode atomic.Int32 // 0=NOT_ACCEPTING, 2=ACCEPTING, 3=FLIP_ON_HOOK
	var lpCalls atomic.Int32
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			lpCalls.Add(1)
			return []byte("request id is HPTank-888 (1 file(s))"), nil
		}
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "not-completed" {
					return []byte(""), nil
				}
			}
			return []byte("printer HPTank is idle. enabled"), nil
		}
		return []byte(""), nil
	}

	var client *Client
	client, err = NewClient(ClientConfig{
		CloudURL:               wsURLFromHTTP(pdfSrv.URL),
		KioskID:                "kiosk-local-hook",
		KioskSecret:            "test-secret",
		StateStore:             st,
		CUPSQueue:              "HPTank",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test/localhook",
		HealthPollInterval:     20 * time.Millisecond,
		ConfiguredTrayCapacity: 250,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             withEmptyNativeIPPEvidence(runner),
		SNMPPoller: func(ctx context.Context) printer.HardwareTelemetry {
			if localCUPSMode.CompareAndSwap(3, 0) && client != nil {
				client.refreshPrinterHealthTelemetry(ctx)
			}
			return printer.HardwareTelemetry{Online: true, HasLife: true, LifeCount: 1000, CounterIndex: "1.1", CounterUnit: 8, HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC()}
		},
		CapabilityPolicy: &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			acc := printer.AcceptingJobsAccepting
			if localCUPSMode.Load() == 0 {
				acc = printer.AcceptingJobsNotAccepting
			}
			return printer.IPPPrinterStateResult{
				Source: printer.CapabilitySourceCUPSQueue, Queue: queue, State: printer.IPPPrinterStateIdle, RawState: "idle",
				AcceptingJobs: acc, EndpointReachable: true, QueueAccessible: true, ObservedAt: time.Now().UTC(),
			}, nil
		},
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// 1. Local non-acceptance before processing retains DISPATCHED and zero downloads
	localCUPSMode.Store(0)
	client.CheckPrinterHealth(ctx)
	cmdDef := contracts.PrintJobCommand{
		JobID: "job-local-def", OrderID: "ord-local-def", TotalDocuments: 1, KioskID: "kiosk-local-hook",
		DownloadURL: canonicalTestDownloadURL("kiosk-local-hook", "ord-local-def", "job-local-def"), SHA256Checksum: pdfSum, TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmdDef, contracts.JobStatusDispatched)
	client.processJob(ctx, cmdDef)
	if j, _ := st.GetJob(ctx, cmdDef.JobID); j == nil || j.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected untouched job to retain DISPATCHED, got %+v", j)
	}
	if downloadHits.Load() != 0 || lpCalls.Load() != 0 {
		t.Fatalf("expected 0 downloads and 0 lp calls, got downloads=%d lp=%d", downloadHits.Load(), lpCalls.Load())
	}
	client.deferredMu.Lock()
	client.deferredJobs = nil
	client.deferredMu.Unlock()

	// 2. Local admission loss at real CUPS pre-submission hook prevents lp and durable submission marking
	localCUPSMode.Store(2)
	client.CheckPrinterHealth(ctx)
	localCUPSMode.Store(3) // next SNMPPoller call inside PrintPDFWithCUPSHooksCustom flips 3 -> 0
	cmdHook := contracts.PrintJobCommand{
		JobID: "job-local-hook", OrderID: "ord-local-hook", TotalDocuments: 1, KioskID: "kiosk-local-hook",
		DownloadURL: canonicalTestDownloadURL("kiosk-local-hook", "ord-local-hook", "job-local-hook"), SHA256Checksum: pdfSum, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmdHook, contracts.JobStatusDispatched)
	client.processJob(ctx, cmdHook)
	if lpCalls.Load() != 0 {
		t.Fatalf("expected 0 lp calls on local CUPS pre-submission flip, got %d", lpCalls.Load())
	}
	if j, _ := st.GetJob(ctx, cmdHook.JobID); j == nil || j.Status != contracts.JobStatusFailedRefundable || j.SubmittedToPrinter || j.CUPSJobID != "" {
		t.Fatalf("expected FAILED_REFUNDABLE with SubmittedToPrinter=false and empty CUPSJobID, got %+v", j)
	}
	if sheets, cal, _ := st.GetPaperSupply(ctx); !cal || sheets != 100 {
		t.Fatalf("expected calibrated=true sheets=100 preserved, got cal=%v sheets=%d", cal, sheets)
	}
}

func TestSpoolerCanonical_LocalCUPSDeferredRecovery_CompletesOnce(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "local_deferred_rec.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(sum[:])
	var downloadHits atomic.Int32
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pdf") {
			downloadHits.Add(1)
		}
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	var localAccepting atomic.Bool // false=NOT_ACCEPTING, true=ACCEPTING
	var lpCalls atomic.Int32
	var printedPhase atomic.Int32 // 0=idle, 1=completed

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			lpCalls.Add(1)
			go func() {
				time.Sleep(80 * time.Millisecond)
				printedPhase.Store(1)
			}()
			return []byte("request id is HPTank-333 (1 file(s))"), nil
		}
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) {
					if args[i+1] == "completed" && printedPhase.Load() == 1 {
						return []byte("HPTank-333 user 1024 Sat Nov 28 23:00:00 2026\n\tjob-completed-successfully"), nil
					}
					return []byte(""), nil
				}
			}
			return []byte("printer HPTank is idle. enabled"), nil
		}
		if name == "ipptool" {
			if printedPhase.Load() == 1 {
				return []byte("job-state (enum) = completed\njob-state-reasons (keyword) = job-completed-successfully\njob-media-sheets-completed (integer) = 2\n"), nil
			}
			return []byte("job-state (enum) = processing\njob-state-reasons (keyword) = job-printing\njob-media-sheets-completed (integer) = 1\n"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               wsURLFromHTTP(pdfSrv.URL),
		KioskID:                "kiosk-local-rec",
		KioskSecret:            "test-secret",
		StateStore:             st,
		CUPSQueue:              "HPTank",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test/localrec",
		HealthPollInterval:     20 * time.Millisecond,
		ConfiguredTrayCapacity: 250,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             withEmptyNativeIPPEvidence(runner),
		SNMPPoller: func(ctx context.Context) printer.HardwareTelemetry {
			life := int64(1000)
			if printedPhase.Load() == 1 {
				life = 1002
			}
			return printer.HardwareTelemetry{Online: true, HasLife: true, LifeCount: life, CounterIndex: "1.1", CounterUnit: 8, HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC()}
		},
		CapabilityPolicy: &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			acc := printer.AcceptingJobsNotAccepting
			if localAccepting.Load() {
				acc = printer.AcceptingJobsAccepting
			}
			return printer.IPPPrinterStateResult{
				Source: printer.CapabilitySourceCUPSQueue, Queue: queue, State: printer.IPPPrinterStateIdle, RawState: "idle",
				AcceptingJobs: acc, EndpointReachable: true, QueueAccessible: true, ObservedAt: time.Now().UTC(),
			}, nil
		},
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	localAccepting.Store(false)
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
		JobID: "job-local-rec-01", OrderID: "ord-local-rec-01", TotalDocuments: 1, KioskID: "kiosk-local-rec",
		DownloadURL: canonicalTestDownloadURL("kiosk-local-rec", "ord-local-rec-01", "job-local-rec-01"), SHA256Checksum: pdfSum, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob failed: %v", err)
	}
	client.checkAndAdmitOrder(cmd.OrderID, 1)
	time.Sleep(80 * time.Millisecond)

	if j, _ := st.GetJob(ctx, cmd.JobID); j == nil || j.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected untouched job to remain DISPATCHED while local CUPS NOT_ACCEPTING, got %+v", j)
	}
	if downloadHits.Load() != 0 || lpCalls.Load() != 0 {
		t.Fatalf("expected 0 downloads and 0 lp calls while deferred, got downloads=%d lp=%d", downloadHits.Load(), lpCalls.Load())
	}

	// Restore verified ACCEPTING without manually clearing deferredJobs
	localAccepting.Store(true)
	client.CheckPrinterHealth(ctx)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if j, _ := st.GetJob(ctx, cmd.JobID); j != nil && j.Status == contracts.JobStatusCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if j, _ := st.GetJob(ctx, cmd.JobID); j == nil || j.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected deferred job COMPLETED after ACCEPTING restored, got %+v", j)
	}
	if lpCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 lp submission, got %d", lpCalls.Load())
	}

	// Additional healthy telemetry cycles must not resubmit it
	client.CheckPrinterHealth(ctx)
	client.CheckPrinterHealth(ctx)
	time.Sleep(50 * time.Millisecond)
	if lpCalls.Load() != 1 {
		t.Fatalf("expected lp submission count to stay 1 after additional healthy cycles, got %d", lpCalls.Load())
	}
}
