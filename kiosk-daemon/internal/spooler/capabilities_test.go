package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

func TestStartupCapabilityDiscovery_Success(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	defer store.Close()

	var ipptoolCalled atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			ipptoolCalled.Store(true)
			return []byte(`
printer-name (nameWithoutLanguage) = BrotherQueue
document-format-supported (1setOf mimeMediaType) = application/pdf,application/postscript
media-supported (1setOf keyword) = iso_a4_210x297mm,na_letter_8.5x11in
sides-supported (1setOf keyword) = one-sided,two-sided-long-edge
print-color-mode-supported (1setOf keyword) = monochrome,color
`), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:8080/ws",
		KioskID:       "kiosk-test-caps",
		StateStore:    store,
		CUPSQueue:     "BrotherQueue",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk-test",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- client.Run(ctx)
	}()

	// Wait until discovery finishes or timeout
	var caps printer.PrinterCapabilities
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(20 * time.Millisecond) {
		caps = client.Capabilities()
		if caps.PDFSupport == printer.CapabilitySupported {
			break
		}
	}

	if !ipptoolCalled.Load() {
		t.Fatal("expected ipptool to be invoked during startup capability discovery")
	}

	if caps.Source != printer.CapabilitySourceCUPSQueue {
		t.Errorf("expected source %q, got %q", printer.CapabilitySourceCUPSQueue, caps.Source)
	}
	if caps.Queue != "BrotherQueue" {
		t.Errorf("expected queue BrotherQueue, got %q", caps.Queue)
	}
	if caps.PDFSupport != printer.CapabilitySupported {
		t.Errorf("expected PDFSupport SUPPORTED, got %v", caps.PDFSupport)
	}
	if caps.A4Support != printer.CapabilitySupported {
		t.Errorf("expected A4Support SUPPORTED, got %v", caps.A4Support)
	}
	if caps.SimplexSupport != printer.CapabilitySupported {
		t.Errorf("expected SimplexSupport SUPPORTED, got %v", caps.SimplexSupport)
	}
	if caps.DuplexLongEdgeSupport != printer.CapabilitySupported {
		t.Errorf("expected DuplexLongEdgeSupport SUPPORTED, got %v", caps.DuplexLongEdgeSupport)
	}
	if caps.DuplexShortEdgeSupport != printer.CapabilityUnsupported {
		t.Errorf("expected DuplexShortEdgeSupport UNSUPPORTED, got %v", caps.DuplexShortEdgeSupport)
	}
	if caps.ColorSupport != printer.CapabilitySupported {
		t.Errorf("expected ColorSupport SUPPORTED, got %v", caps.ColorSupport)
	}
	if caps.MonochromeSupport != printer.CapabilitySupported {
		t.Errorf("expected MonochromeSupport SUPPORTED, got %v", caps.MonochromeSupport)
	}

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for client.Run to terminate")
	}
}

func TestStartupCapabilityDiscovery_ToleratesFailure(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	defer store.Close()

	var ipptoolCalled atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			ipptoolCalled.Store(true)
			return nil, errors.New("exec: \"ipptool\": executable file not found in $PATH")
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:8080/ws",
		KioskID:       "kiosk-fail-caps",
		StateStore:    store,
		CUPSQueue:     "FailingQueue",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk-fail",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- client.Run(ctx)
	}()

	// Wait for ipptool invocation to occur
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(20 * time.Millisecond) {
		if ipptoolCalled.Load() {
			break
		}
	}

	if !ipptoolCalled.Load() {
		t.Fatal("expected ipptool to be attempted")
	}

	// Daemon continues running despite discovery failure
	caps := client.Capabilities()
	if caps.PDFSupport != printer.CapabilityUnknown {
		t.Errorf("expected PDFSupport UNKNOWN after failure, got %v", caps.PDFSupport)
	}

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for client.Run to terminate")
	}
}

func TestStartupCapabilityDiscovery_ToleratesIPPErrorStatus(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	defer store.Close()

	var ipptoolCalled atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			ipptoolCalled.Store(true)
			// Runner succeeds with exit 0, but response has IPP client-error status
			return []byte(`
status-code = client-error-not-found (The printer or class does not exist.)
printer-name (nameWithoutLanguage) = DisappearedQueue
document-format-supported (1setOf mimeMediaType) = application/pdf
`), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:8080/ws",
		KioskID:       "kiosk-ipperr-caps",
		StateStore:    store,
		CUPSQueue:     "DisappearedQueue",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk-ipperr",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- client.Run(ctx)
	}()

	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(20 * time.Millisecond) {
		if ipptoolCalled.Load() {
			break
		}
	}

	if !ipptoolCalled.Load() {
		t.Fatal("expected ipptool to be attempted")
	}

	// Daemon continues running and does NOT adopt failed response as authoritative
	caps := client.Capabilities()
	if caps.PDFSupport != printer.CapabilityUnknown {
		t.Errorf("expected PDFSupport UNKNOWN after IPP error status, got %v", caps.PDFSupport)
	}

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for client.Run to terminate")
	}
}

func TestStartupCapabilityDiscovery_ToleratesTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	defer store.Close()

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			// Simulate hung command that blocks until context is done
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:8080/ws",
		KioskID:       "kiosk-timeout-caps",
		StateStore:    store,
		CUPSQueue:     "HangingQueue",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk-timeout",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	start := time.Now()
	// Call DiscoverStartupCapabilities directly to measure bounded timeout
	caps := client.DiscoverStartupCapabilities(context.Background())
	elapsed := time.Since(start)

	if elapsed > 3*time.Second {
		t.Fatalf("startup capability discovery took %v, exceeding bounded timeout", elapsed)
	}
	if caps.PDFSupport != printer.CapabilityUnknown {
		t.Errorf("expected PDFSupport UNKNOWN after timeout, got %v", caps.PDFSupport)
	}
}

func TestStartupCapabilityDiscovery_RawPJLMode_NoIPPQuery(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	defer store.Close()

	var ipptoolCalled atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			ipptoolCalled.Store(true)
			t.Errorf("ipptool must NOT be invoked in raw PJL-only mode")
			return []byte(""), errors.New("ipptool should not be invoked")
		}
		return []byte(""), nil
	}

	// PJL-only config: PrinterAddr specified, CUPSQueue empty
	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:8080/ws",
		KioskID:       "kiosk-pjl-caps",
		StateStore:    store,
		PrinterAddr:   "192.168.1.100:9100",
		CUPSQueue:     "",
		CUPSRunner:    runner,
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk-pjl",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- client.Run(ctx)
	}()

	time.Sleep(50 * time.Millisecond)

	if ipptoolCalled.Load() {
		t.Fatal("ipptool was invoked in raw PJL mode")
	}

	caps := client.Capabilities()
	if caps.Source != "" {
		t.Errorf("expected empty capabilities source in PJL mode, got %q", caps.Source)
	}

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for client.Run to terminate")
	}
}

func setupCapabilityRecoveryTestClient(
	t *testing.T,
	tmpDir string,
	cupsQueue string,
	runner printer.CommandRunner,
	snmpCounter *atomic.Int64,
) (*Client, *state.Store) {
	t.Helper()
	store, err := state.Open(filepath.Join(tmpDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to create state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	if err := store.CalibratePaperTray(ctx, 20); err != nil {
		t.Fatalf("CalibratePaperTray failed: %v", err)
	}

	if snmpCounter == nil {
		snmpCounter = &atomic.Int64{}
		snmpCounter.Store(100)
	}
	client, err := NewClient(ClientConfig{
		CloudURL:                     "ws://127.0.0.1:8080/ws",
		KioskID:                      "kiosk-cap-recovery",
		StateStore:                   store,
		PrinterAddr:                  func() string { if cupsQueue == "" { return "127.0.0.1:9100" }; return "" }(),
		CUPSQueue:                    cupsQueue,
		NativeIPPURI:                 "ipp://127.0.0.1:631/ipp/print",
		CUPSRunner:                   runner,
		SNMPTarget:                   "127.0.0.1",
		DownloadDir:                  tmpDir,
		IdleQRContent:                "https://kiosk-cap-recovery",
		ScreenSink:                   noopSink,
		RequiredRecoveryHealthyCount: 1,
		CompletionSettleWindow:       10 * time.Millisecond,
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			return &p7cSNMPSession{errBytes: []byte{0x00}, trayLevel: 20}, nil
		},
		SNMPPoller: func(ctx context.Context) printer.HardwareTelemetry {
			return printer.HardwareTelemetry{
				Online:          true,
				LifeCount:       snmpCounter.Load(),
				HasLife:         true,
				CounterIndex:    "1.1",
				CounterUnit:     7,
				CounterUnitName: "impressions",
				IsPageCounter:   true,
				HasCounterMeta:  true,
				ObservedAt:      time.Now().UTC(),
				HasFlags:        true,
				StatusState:     "IDLE",
			}
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	return client, store
}

func prepareValidPDFJob(t *testing.T, store *state.Store, downloadDir, kioskID, orderID, jobID string, colorMode string, duplex contracts.DuplexMode) contracts.PrintJobCommand {
	t.Helper()
	pdfBytes := buildValidTestPDFBytes(1)
	h := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(h[:])
	if err := os.WriteFile(jobPDFPath(downloadDir, jobID), pdfBytes, 0644); err != nil {
		t.Fatalf("failed to write test PDF: %v", err)
	}
	cmd := contracts.PrintJobCommand{
		JobID:           jobID,
		OrderID:         orderID,
		DocumentIndex:   0,
		TotalDocuments:  1,
		KioskID:         kioskID,
		DisplayCode:     "4321",
		DownloadURL:     canonicalTestDownloadURL(kioskID, orderID, jobID),
		SHA256Checksum:  checksum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          duplex,
		ColorMode:       colorMode,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
	}
	if err := store.SaveJob(context.Background(), cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob failed: %v", err)
	}
	return cmd
}

func TestCapabilityRecovery_Integration_StartupFailureThenRediscoveryPermitsSubmission(t *testing.T) {
	tmpDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var startupPhaseDone atomic.Bool
	var discoveryQueries atomic.Int32
	var lpSubmissions atomic.Int32
	var snmpCounter atomic.Int64
	snmpCounter.Store(100)
	var clientRef atomic.Pointer[Client]

	// Complete capabilities EXCEPT PDFSupport is omitted (UNKNOWN), proving
	// unknown PDF support does not reject otherwise compatible CUPS printing.
	healthyCapsAndStateIPP := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
media-supported (1setOf keyword) = iso_a4_210x297mm,na_letter_8.5x11in
sides-supported (1setOf keyword) = one-sided
print-color-mode-supported (1setOf keyword) = monochrome
`
	nativeIPPState := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HP LaserJet Tank 1020w
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
`

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "ipptool":
			if len(args) >= 3 && strings.Contains(args[1], "localhost:631/printers/") {
				callNum := discoveryQueries.Add(1)
				if c := clientRef.Load(); c != nil {
					if !c.calibrationMu.TryLock() {
						t.Errorf("calibrationMu must NOT be held during capability/IPP discovery")
					} else {
						c.calibrationMu.Unlock()
					}
					if startupPhaseDone.Load() && callNum == 1 {
						if !c.acqMu.TryLock() {
							t.Errorf("acqMu must NOT be held during capability discovery")
						} else {
							c.acqMu.Unlock()
						}
					}
				}
				if !startupPhaseDone.Load() {
					return []byte("ipptool: Connection refused\n"), errors.New("exit status 1")
				}
				return []byte(healthyCapsAndStateIPP), nil
			}
			if len(args) >= 3 && strings.Contains(args[1], "127.0.0.1:631/ipp/print") {
				if args[2] == "get-printer-attributes.test" {
					return []byte(nativeIPPState), nil
				}
				return []byte("Get-Jobs [PASS]\nRECEIVED: 75 bytes in response\nstatus-code = successful-ok\nattributes-charset (charset) = utf-8\nattributes-natural-language (naturalLanguage) = en\n"), nil
			}
			if len(args) >= 3 && strings.Contains(args[1], "localhost:631/jobs/") {
				return []byte("status-code = successful-ok\njob-state (enum) = completed\njob-state-reasons (keyword) = job-completed-successfully\njob-media-sheets-completed (integer) = 1\n"), nil
			}
		case "lpstat":
			if len(args) >= 2 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://127.0.0.1:631/ipp/print\n"), nil
			}
			return []byte(""), nil
		case "lp":
			lpSubmissions.Add(1)
			snmpCounter.Add(1)
			return []byte("request id is HPTank-101 (1 file(s))\n"), nil
		}
		return []byte(""), nil
	}

	client, store := setupCapabilityRecoveryTestClient(t, tmpDir, "HPTank", runner, &snmpCounter)
	clientRef.Store(client)

	// 1. Startup discovery fails; Source is already CUPS_QUEUE with UNKNOWN capabilities.
	initCaps := client.DiscoverStartupCapabilities(ctx)
	if initCaps.Source != printer.CapabilitySourceCUPSQueue {
		t.Fatalf("expected initial Source=%q, got %q", printer.CapabilitySourceCUPSQueue, initCaps.Source)
	}
	if initCaps.A4Support != printer.CapabilityUnknown {
		t.Fatalf("expected A4Support=UNKNOWN after failed startup discovery, got %s", initCaps.A4Support)
	}
	if discoveryQueries.Load() != 1 {
		t.Fatalf("expected 1 discovery query during startup, got %d", discoveryQueries.Load())
	}
	// Populate an initial health sample (like Run() startup) so pre-5a snapshot check
	// does not trigger an unrelated initial CheckPrinterHealth call.
	_ = client.CheckPrinterHealth(ctx)

	// Now CUPS becomes ready for on-demand recovery.
	startupPhaseDone.Store(true)
	discoveryQueries.Store(0)

	// 2. First fresh job triggers bounded on-demand rediscovery (1 capability query + 1 CUPS health query)
	// and succeeds without PDFSupport being required.
	cmd1 := prepareValidPDFJob(t, store, tmpDir, "kiosk-cap-recovery", "ord_cap_1", "job_cap_1", "BW", contracts.DuplexSimplex)
	client.processJob(ctx, cmd1)

	stored1, err := store.GetJob(ctx, cmd1.JobID)
	if err != nil || stored1 == nil {
		t.Fatalf("GetJob(%s) failed: %v", cmd1.JobID, err)
	}
	if stored1.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected job 1 COMPLETED after recovery, got %s (reason=%q)", stored1.Status, stored1.ErrorReason)
	}
	if lpSubmissions.Load() != 1 {
		t.Fatalf("expected 1 lp submission after recovery, got %d", lpSubmissions.Load())
	}
	// 1 query from DiscoverStartupCapabilities + 1 query from CheckPrinterHealth's QueryIPPPrinterState
	if got := discoveryQueries.Load(); got != 2 {
		t.Fatalf("expected 2 localhost CUPS ipptool queries (1 rediscovery + 1 post-rediscovery CheckPrinterHealth), got %d", got)
	}
	if caps := client.Capabilities(); caps.PDFSupport != printer.CapabilityUnknown || caps.A4Support != printer.CapabilitySupported {
		t.Fatalf("unexpected cached capabilities after recovery: PDF=%s A4=%s", caps.PDFSupport, caps.A4Support)
	}

	// 3. Second fresh job has complete required capabilities cached, so ZERO capability rediscovery occurs.
	discoveryQueries.Store(0)
	cmd2 := prepareValidPDFJob(t, store, tmpDir, "kiosk-cap-recovery", "ord_cap_2", "job_cap_2", "BW", contracts.DuplexSimplex)
	client.processJob(ctx, cmd2)

	stored2, err := store.GetJob(ctx, cmd2.JobID)
	if err != nil || stored2 == nil {
		t.Fatalf("GetJob(%s) failed: %v", cmd2.JobID, err)
	}
	if stored2.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected job 2 COMPLETED with cached capabilities, got %s (reason=%q)", stored2.Status, stored2.ErrorReason)
	}
	if lpSubmissions.Load() != 2 {
		t.Fatalf("expected 2 total lp submissions, got %d", lpSubmissions.Load())
	}
	if got := discoveryQueries.Load(); got != 0 {
		t.Fatalf("expected 0 localhost CUPS ipptool queries for cached capabilities, got %d", got)
	}
}

func TestCapabilityRecovery_Integration_PartialFailedUnsupportedAndPolicyRejections(t *testing.T) {
	nativeIPPState := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HP LaserJet Tank 1020w
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
`
	partialPDFOnly := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
document-format-supported (1setOf mimeMediaType) = application/pdf
`
	incompleteNameOnly := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
`
	unsupportedA4 := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
media-supported (1setOf keyword) = na_letter_8.5x11in
sides-supported (1setOf keyword) = one-sided
print-color-mode-supported (1setOf keyword) = monochrome
`

	completeIPP := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
media-supported (1setOf keyword) = iso_a4_210x297mm,na_letter_8.5x11in
sides-supported (1setOf keyword) = one-sided
print-color-mode-supported (1setOf keyword) = monochrome
`
	healthyCUPSState := `"/usr/share/cups/ipptool/get-printer-attributes.test":
status-code = successful-ok
printer-name (nameWithoutLanguage) = HPTank
printer-state (enum) = idle
printer-state-reasons (keyword) = none
printer-is-accepting-jobs (boolean) = true
`

	cases := []struct {
		name              string
		initialIPP        string
		rediscoveryIPP    string
		rediscoveryErr    error
		expectRediscovery bool
		colorMode         string
		wantCapQueries    int32
		wantHealthQueries int32
		wantLPCalls       int32
		wantStatus        contracts.JobStatus
		wantReasonSubstr  string
		wantPDFSupport    printer.CapabilityStatus
		wantA4Support     printer.CapabilityStatus
		wantSimplex       printer.CapabilityStatus
		wantMono          printer.CapabilityStatus
	}{
		{
			name:              "partial discovery then failed rediscovery rejects without lp",
			initialIPP:        partialPDFOnly,
			rediscoveryIPP:    completeIPP,
			rediscoveryErr:    errors.New("ipptool failed"),
			expectRediscovery: true,
			colorMode:         "BW",
			wantCapQueries:    1,
			wantHealthQueries: 1,
			wantLPCalls:       0,
			wantStatus:        contracts.JobStatusFailedRefundable,
			wantReasonSubstr:  "printer capability validation rejected submission",
			wantPDFSupport:    printer.CapabilitySupported,
			wantA4Support:     printer.CapabilityUnknown,
			wantSimplex:       printer.CapabilityUnknown,
			wantMono:          printer.CapabilityUnknown,
		},
		{
			name:              "partial discovery then still incomplete rediscovery rejects without lp",
			initialIPP:        partialPDFOnly,
			rediscoveryIPP:    incompleteNameOnly,
			expectRediscovery: true,
			colorMode:         "BW",
			wantCapQueries:    1,
			wantHealthQueries: 1,
			wantLPCalls:       0,
			wantStatus:        contracts.JobStatusFailedRefundable,
			wantReasonSubstr:  "printer capability validation rejected submission",
			wantPDFSupport:    printer.CapabilityUnknown,
			wantA4Support:     printer.CapabilityUnknown,
			wantSimplex:       printer.CapabilityUnknown,
			wantMono:          printer.CapabilityUnknown,
		},
		{
			name:              "partial discovery then complete rediscovery permits physical submission",
			initialIPP:        partialPDFOnly,
			rediscoveryIPP:    completeIPP,
			expectRediscovery: true,
			colorMode:         "BW",
			wantCapQueries:    1,
			wantHealthQueries: 1,
			wantLPCalls:       1,
			wantStatus:        contracts.JobStatusCompleted,
			wantPDFSupport:    printer.CapabilityUnknown,
			wantA4Support:     printer.CapabilitySupported,
			wantSimplex:       printer.CapabilitySupported,
			wantMono:          printer.CapabilitySupported,
		},
		{
			name:              "explicit unsupported A4 skips rediscovery and rejects without lp",
			initialIPP:        unsupportedA4,
			expectRediscovery: false,
			colorMode:         "BW",
			wantCapQueries:    0,
			wantHealthQueries: 0,
			wantLPCalls:       0,
			wantStatus:        contracts.JobStatusFailedRefundable,
			wantReasonSubstr:  "printer hardware does not support A4 paper",
			wantPDFSupport:    printer.CapabilityUnknown,
			wantA4Support:     printer.CapabilityUnsupported,
			wantSimplex:       printer.CapabilitySupported,
			wantMono:          printer.CapabilitySupported,
		},
		{
			name:              "policy-disallowed COLOR job skips rediscovery and rejects without lp",
			initialIPP:        partialPDFOnly,
			expectRediscovery: false,
			colorMode:         "COLOR",
			wantCapQueries:    0,
			wantHealthQueries: 0,
			wantLPCalls:       0,
			wantStatus:        contracts.JobStatusFailedRefundable,
			wantReasonSubstr:  "color printing is not supported by configured printer policy",
			wantPDFSupport:    printer.CapabilitySupported,
			wantA4Support:     printer.CapabilityUnknown,
			wantSimplex:       printer.CapabilityUnknown,
			wantMono:          printer.CapabilityUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			var startupDone atomic.Bool
			var localhostSeq atomic.Int32
			var capQueries atomic.Int32
			var healthQueries atomic.Int32
			var lpCalls atomic.Int32
			var snmpCounter atomic.Int64
			snmpCounter.Store(100)

			runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "ipptool":
					if len(args) >= 3 && strings.Contains(args[1], "localhost:631/printers/") {
						if !startupDone.Load() {
							return []byte(tc.initialIPP), nil
						}
						seq := localhostSeq.Add(1)
						if tc.expectRediscovery && seq == 1 {
							capQueries.Add(1)
							if tc.rediscoveryErr != nil {
								return []byte(tc.rediscoveryIPP), tc.rediscoveryErr
							}
							return []byte(tc.rediscoveryIPP), nil
						}
						healthQueries.Add(1)
						return []byte(healthyCUPSState), nil
					}
					if len(args) >= 3 && strings.Contains(args[1], "127.0.0.1:631/ipp/print") {
						if args[2] == "get-printer-attributes.test" {
							return []byte(nativeIPPState), nil
						}
						return []byte("Get-Jobs [PASS]\nRECEIVED: 75 bytes in response\nstatus-code = successful-ok\nattributes-charset (charset) = utf-8\nattributes-natural-language (naturalLanguage) = en\n"), nil
					}
					if len(args) >= 3 && strings.Contains(args[1], "localhost:631/jobs/") {
						return []byte("status-code = successful-ok\njob-state (enum) = completed\njob-state-reasons (keyword) = job-completed-successfully\njob-media-sheets-completed (integer) = 1\n"), nil
					}
				case "lpstat":
					if len(args) >= 2 && args[0] == "-v" {
						return []byte("device for HPTank: ipp://127.0.0.1:631/ipp/print\n"), nil
					}
					return []byte(""), nil
				case "lp":
					lpCalls.Add(1)
					snmpCounter.Add(1)
					return []byte("request id is HPTank-999 (1 file(s))\n"), nil
				}
				return []byte(""), nil
			}

			client, store := setupCapabilityRecoveryTestClient(t, tmpDir, "HPTank", runner, &snmpCounter)
			_ = client.DiscoverStartupCapabilities(ctx)
			_ = client.CheckPrinterHealth(ctx)
			startupDone.Store(true)

			cmd := prepareValidPDFJob(t, store, tmpDir, "kiosk-cap-recovery", "ord_reject", "job_reject", tc.colorMode, contracts.DuplexSimplex)
			client.processJob(ctx, cmd)

			if got := lpCalls.Load(); got != tc.wantLPCalls {
				t.Fatalf("expected %d lp physical submissions, got %d", tc.wantLPCalls, got)
			}
			if got := capQueries.Load(); got != tc.wantCapQueries {
				t.Fatalf("expected %d capability rediscovery queries, got %d", tc.wantCapQueries, got)
			}
			if got := healthQueries.Load(); got != tc.wantHealthQueries {
				t.Fatalf("expected %d post-rediscovery CUPS health queries, got %d", tc.wantHealthQueries, got)
			}

			snap := client.CurrentHealthSnapshot(ctx)
			if snap.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
				t.Fatalf("expected healthy canonical telemetry, got %s (msg=%q)", snap.EvaluatedHealth, snap.ErrorMessage)
			}

			caps := client.Capabilities()
			if caps.PDFSupport != tc.wantPDFSupport ||
				caps.A4Support != tc.wantA4Support ||
				caps.SimplexSupport != tc.wantSimplex ||
				caps.MonochromeSupport != tc.wantMono {
				t.Fatalf("unexpected cached capabilities: got PDF=%s A4=%s Simplex=%s Mono=%s, want PDF=%s A4=%s Simplex=%s Mono=%s",
					caps.PDFSupport, caps.A4Support, caps.SimplexSupport, caps.MonochromeSupport,
					tc.wantPDFSupport, tc.wantA4Support, tc.wantSimplex, tc.wantMono)
			}

			stored, err := store.GetJob(ctx, cmd.JobID)
			if err != nil || stored == nil {
				t.Fatalf("GetJob failed: %v", err)
			}
			if stored.Status != tc.wantStatus {
				t.Fatalf("expected status %s, got %s (reason=%q)", tc.wantStatus, stored.Status, stored.ErrorReason)
			}
			if tc.wantReasonSubstr != "" && !strings.Contains(stored.ErrorReason, tc.wantReasonSubstr) {
				t.Fatalf("expected ErrorReason to contain %q, got %q", tc.wantReasonSubstr, stored.ErrorReason)
			}
		})
	}
}

func TestCapabilityRecovery_ValidateJobCapabilities_IsCacheOnlyAndRawPJL(t *testing.T) {
	tmpDir := t.TempDir()
	ctx := context.Background()

	var runnerCalls atomic.Int32
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		runnerCalls.Add(1)
		return []byte(""), nil
	}

	// 1. CUPS mode with empty Source or UNKNOWN capabilities: validateJobCapabilities must be cache-only.
	client, _ := setupCapabilityRecoveryTestClient(t, tmpDir, "HPTank", runner, nil)
	client.capsMu.Lock()
	client.capabilities = printer.PrinterCapabilities{}
	client.capsMu.Unlock()

	cmd := contracts.PrintJobCommand{
		JobID:     "job-cache-only",
		ColorMode: "BW",
		Duplex:    contracts.DuplexSimplex,
		Copies:    1,
	}
	if err := client.validateJobCapabilities(ctx, cmd); err == nil {
		t.Fatal("expected validateJobCapabilities to reject empty capabilities")
	}
	if runnerCalls.Load() != 0 {
		t.Fatalf("expected 0 CUPSRunner calls from cache-only validateJobCapabilities, got %d", runnerCalls.Load())
	}

	// 2. Raw PJL mode (empty CUPSQueue): no rediscovery and validateJobCapabilities rejects.
	pjlDir := t.TempDir()
	pjlClient, _ := setupCapabilityRecoveryTestClient(t, pjlDir, "", runner, nil)
	if pjlClient.shouldAttemptCapabilityRediscovery(cmd) {
		t.Fatal("expected shouldAttemptCapabilityRediscovery=false in raw PJL mode")
	}
	if err := pjlClient.validateJobCapabilities(ctx, cmd); err == nil {
		t.Fatal("expected validateJobCapabilities to reject in raw PJL mode without capabilities")
	}
	if runnerCalls.Load() != 0 {
		t.Fatalf("expected 0 CUPSRunner calls in raw PJL mode, got %d", runnerCalls.Load())
	}
}
