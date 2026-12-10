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
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

func TestPackage5B_RefillValidationAndConfirmationOverWS(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "refill_5b.db")
	st, err := state.OpenWithCapacity(dbPath, 150)
	if err != nil {
		t.Fatalf("OpenWithCapacity failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.ResetPaperTray(ctx, 40); err != nil {
		t.Fatalf("ResetPaperTray(40) failed: %v", err)
	}

	var mu sync.Mutex
	acks := make(map[string]wireMessage)
	doneCh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()

		neg := -1
		over := 151
		zero := 0
		exact := 150
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-missing"})
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-neg", Sheets: &neg})
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-over", Sheets: &over})
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-zero", Sheets: &zero})
		_ = wsjson.Write(r.Context(), c, wireMessage{Type: "refill", RequestID: "req-exact", Sheets: &exact})

		for {
			var msg wireMessage
			if err := wsjson.Read(r.Context(), c, &msg); err != nil {
				return
			}
			if msg.Type == "refill_ack" {
				mu.Lock()
				acks[msg.RequestID] = msg
				count := len(acks)
				mu.Unlock()
				if count == 5 {
					close(doneCh)
					return
				}
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := NewClient(ClientConfig{
		CloudURL:               wsURL,
		KioskID:                "kiosk-5b-refill",
		StateStore:             st,
		ConfiguredTrayCapacity: 150,
		PrinterAddr:            "127.0.0.1:9100",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://kiosk.test",
		ScreenSink:             func(*image.RGBA) error { return nil },
		MockHealth:             testHealthyMockHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = client.Run(runCtx) }()

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for 5 refill_ack messages")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, bad := range []string{"req-missing", "req-neg", "req-over"} {
		if acks[bad].OK {
			t.Errorf("expected %s to be rejected, got ok=true", bad)
		}
	}
	for _, good := range []string{"req-zero", "req-exact"} {
		if !acks[good].OK || !acks[good].Calibrated {
			t.Errorf("expected %s to succeed, got %+v", good, acks[good])
		}
	}

	sheets, calib, err := st.GetPaperSupply(ctx)
	if err != nil || !calib || sheets != 150 {
		t.Fatalf("expected persisted calibrated inventory=150, got sheets=%d calib=%v err=%v", sheets, calib, err)
	}
}

func TestPackage5B_PiEnforcesCapabilitiesBeforeSubmission(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "cap_5b.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()

	pdfBytes := buildValidTestPDFBytes(1)
	sum := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(sum[:])

	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	submitted := 0
	client, err := NewClient(ClientConfig{
		CloudURL:       wsURLFromHTTP(pdfSrv.URL),
		KioskID:        "kiosk-5b-cap",
		KioskSecret:    "test-secret",
		StateStore:     st,
		CUPSQueue:      "HPTank1020w",
		DownloadDir:    tmpDir,
		IdleQRContent:  "https://kiosk.test",
		ScreenSink:     func(*image.RGBA) error { return nil },
		MockCUPSState:  testHealthyCUPSState,
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
		MockCapabilities: &printer.PrinterCapabilities{
			Source:            printer.CapabilitySourceCUPSQueue,
			A4Support:         printer.CapabilitySupported,
			SimplexSupport:    printer.CapabilitySupported,
			MonochromeSupport: printer.CapabilitySupported,
			PDFSupport:        printer.CapabilityUnsupported,
		},
		MockCUPSPrint: func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			submitted++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()
	colorCmd := contracts.PrintJobCommand{
		JobID:           "job-5b-color",
		OrderID:         "ord-5b-color",
		KioskID:         "kiosk-5b-cap",
		DisplayCode:     "1111",
		DownloadURL:     canonicalTestDownloadURL("kiosk-5b-cap", "ord-5b-color", "job-5b-color"),
		SHA256Checksum:  checksum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		ColorMode:       "COLOR",
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
	}
	client.processJob(ctx, colorCmd)

	duplexCmd := colorCmd
	duplexCmd.JobID = "job-5b-duplex"
	duplexCmd.ColorMode = "BW"
	duplexCmd.Duplex = contracts.DuplexLongEdge
	client.processJob(ctx, duplexCmd)

	if submitted != 0 {
		t.Fatalf("expected 0 physical submissions for unsupported COLOR/DUPLEX jobs, got %d", submitted)
	}
}

func TestPackage5B_UncalibratedInventoryPreventsPhysicalSubmission(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "uncalibrated.db")
	st, err := state.OpenWithCapacity(dbPath, 150)
	if err != nil {
		t.Fatalf("OpenWithCapacity failed: %v", err)
	}
	defer st.Close()

	// Initial store starts with estimated_sheets=0, is_calibrated=0
	sheets, calib, err := st.GetPaperSupply(context.Background())
	if err != nil || calib || sheets != 0 {
		t.Fatalf("expected uncalibrated 0 sheets, got sheets=%d calib=%v err=%v", sheets, calib, err)
	}

	pdfBytes := buildValidTestPDFBytes(1)
	sum := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(sum[:])

	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	submitted := 0
	client, err := NewClient(ClientConfig{
		CloudURL:       wsURLFromHTTP(pdfSrv.URL),
		KioskID:        "kiosk-5b-uncalib",
		KioskSecret:    "test-secret",
		StateStore:     st,
		CUPSQueue:      "HPTank1020w",
		DownloadDir:    tmpDir,
		IdleQRContent:  "https://kiosk.test",
		ScreenSink:     func(*image.RGBA) error { return nil },
		MockCUPSState:  testHealthyCUPSState,
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
		MockCapabilities: &printer.PrinterCapabilities{
			Source:            printer.CapabilitySourceCUPSQueue,
			A4Support:         printer.CapabilitySupported,
			SimplexSupport:    printer.CapabilitySupported,
			MonochromeSupport: printer.CapabilitySupported,
			PDFSupport:        printer.CapabilityUnsupported,
		},
		MockCUPSPrint: func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			submitted++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()
	cmd := contracts.PrintJobCommand{
		JobID:           "job-uncalibrated",
		OrderID:         "ord-uncalibrated",
		KioskID:         "kiosk-5b-uncalib",
		DisplayCode:     "2222",
		DownloadURL:     canonicalTestDownloadURL("kiosk-5b-uncalib", "ord-uncalibrated", "job-uncalibrated"),
		SHA256Checksum:  checksum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		ColorMode:       "BW",
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
	}
	client.processJob(ctx, cmd)

	if submitted != 0 {
		t.Fatalf("expected 0 physical submissions when inventory is uncalibrated, got %d", submitted)
	}
}

func TestPackage5B_SimulationCannotBypassProductionCalibration(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sim_bypass.db")
	st, err := state.OpenWithCapacity(dbPath, 150)
	if err != nil {
		t.Fatalf("OpenWithCapacity failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Initial calibration succeeds
	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("CalibratePaperTray(100) failed: %v", err)
	}

	// Insert an active PRINTING job
	cmd := contracts.PrintJobCommand{
		JobID:           "job-active-print",
		OrderID:         "ord-active",
		KioskID:         "kiosk-sim-bypass",
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		StartFromPage:   1,
		Duplex:          contracts.DuplexSimplex,
		ColorMode:       "BW",
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob failed: %v", err)
	}

	// Both CalibratePaperTray and ResetPaperTray MUST reject calibration while active job exists
	if err := st.CalibratePaperTray(ctx, 120); err == nil {
		t.Fatal("expected CalibratePaperTray to reject while PRINTING job is active")
	}
	if err := st.ResetPaperTray(ctx, 120); err == nil {
		t.Fatal("expected ResetPaperTray to reject while PRINTING job is active (cannot bypass durable calibration safety)")
	}

	// Move job to PAUSED_ERROR (physically unresolved uncertainty)
	if err := st.UpdateProgress(ctx, contracts.JobProgressEvent{
		JobID:  "job-active-print",
		Status: contracts.JobStatusPausedError,
	}); err != nil {
		t.Fatalf("UpdateProgress failed: %v", err)
	}

	// Both CalibratePaperTray and ResetPaperTray MUST reject calibration while unresolved job exists
	if err := st.CalibratePaperTray(ctx, 130); err == nil {
		t.Fatal("expected CalibratePaperTray to reject while unresolved physical job exists")
	}
	if err := st.ResetPaperTray(ctx, 130); err == nil {
		t.Fatal("expected ResetPaperTray to reject while unresolved physical job exists")
	}
}

func TestPackage5B_OldTelemetryAcquisitionOverlappingDownwardCalibration(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "overlap_5b.db")
	st, err := state.OpenWithCapacity(dbPath, 150)
	if err != nil {
		t.Fatalf("OpenWithCapacity failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("initial calibration failed: %v", err)
	}

	client, err := NewClient(ClientConfig{
		CloudURL:       "ws://127.0.0.1:8080/ws",
		KioskID:        "kiosk-5b-overlap",
		StateStore:     st,
		CUPSQueue:      "HPTank1020w",
		DownloadDir:    tmpDir,
		IdleQRContent:  "https://kiosk.test",
		ScreenSink:     func(*image.RGBA) error { return nil },
		MockCUPSState:  testHealthyCUPSState,
		MockIPPState:   testHealthyIPPState,
		MockSNMPHealth: testHealthySNMPHealth,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	setHealthySnapshot(client, time.Now().UTC())

	pollerStarted := make(chan struct{})
	releasePoller := make(chan struct{})
	client.healthPoller = func(ctx context.Context, sheets int) contracts.PrinterHealth {
		close(pollerStarted)
		<-releasePoller
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online:              true,
			State:               "IDLE",
			EvaluatedHealth:     contracts.EvaluatedHealthHealthy,
			PaperTrayStatus:     "OK",
			EstimatedSheets:     sheets,
			TonerLevelPercent:   90,
			TonerLevelKnown:     true,
			DrumLifePercent:     95,
			DrumLifeKnown:       true,
			InventoryCalibrated: true,
			ExecutionSafe:       true,
			EvidenceFreshness:   contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
			UpdatedAt:           now,
		}
	}

	healthDone := make(chan contracts.PrinterHealth, 1)
	go func() {
		healthDone <- client.CheckPrinterHealth(ctx)
	}()

	<-pollerStarted
	// Run downward calibration concurrently while telemetry acquisition is active;
	// calibration must wait for acqMu before completing.
	downSheets := 10
	refillDone := make(chan struct{})
	go func() {
		defer close(refillDone)
		client.handleRefillMessage(ctx, nil, wireMessage{
			Type:      "refill",
			RequestID: "req-overlap-1",
			Sheets:    &downSheets,
		})
	}()
	select {
	case <-refillDone:
		t.Fatal("handleRefillMessage completed while telemetry acquisition held acqMu")
	case <-time.After(40 * time.Millisecond):
	}
	close(releasePoller)

	select {
	case <-healthDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CheckPrinterHealth")
	}
	select {
	case <-refillDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handleRefillMessage")
	}

	durableSnap, err := st.GetPaperSupplySnapshot(ctx)
	if err != nil || !durableSnap.Calibrated || durableSnap.EstimatedSheets != 10 {
		t.Fatalf("expected final durable inventory calibrated=true sheets=10, got %+v err=%v", durableSnap, err)
	}
	snap := client.CurrentHealthSnapshot(ctx)
	if !snap.InventoryCalibrated || snap.EstimatedSheets != 10 {
		t.Fatalf("expected published CurrentHealthSnapshot to reflect 10 calibrated sheets, got cal=%v sheets=%d", snap.InventoryCalibrated, snap.EstimatedSheets)
	}
}

func TestPackage5B_EffectiveInventoryBoundsOnPiAndPhysicalSubmission(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "bounds_5b.db")
	st, err := state.OpenWithCapacity(dbPath, 150)
	if err != nil {
		t.Fatalf("OpenWithCapacity failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("initial calibration failed: %v", err)
	}

	pdfBytes := buildValidTestPDFBytes(30)
	sum := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(sum[:])
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer pdfSrv.Close()

	var physCapKnown bool
	var physCap int
	submitted := 0
	client, err := NewClient(ClientConfig{
		CloudURL:      wsURLFromHTTP(pdfSrv.URL),
		KioskID:       "kiosk-5b-bounds",
		KioskSecret:   "test-secret",
		StateStore:    st,
		CUPSQueue:     "HPTank1020w",
		DownloadDir:   tmpDir,
		IdleQRContent: "https://kiosk.test",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockCUPSState: testHealthyCUPSState,
		MockIPPState:  testHealthyIPPState,
		MockSNMPHealth: func(ctx context.Context, estimatedSheets int) contracts.PrinterHealth {
			h := testHealthySNMPHealth(ctx, estimatedSheets)
			h.InputTrayCapacityKnown = physCapKnown
			h.InputTrayCapacity = physCap
			return h
		},
		MockCapabilities: &printer.PrinterCapabilities{
			Source:            printer.CapabilitySourceCUPSQueue,
			A4Support:         printer.CapabilitySupported,
			SimplexSupport:    printer.CapabilitySupported,
			MonochromeSupport: printer.CapabilitySupported,
			PDFSupport:        printer.CapabilityUnsupported,
		},
		MockCUPSPrint: func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			submitted++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// 1. Unknown physical capacity must remain unknown (-1), not zero, and allow calibrated stock (100).
	physCapKnown = false
	physCap = -1
	hUnknown := client.CheckPrinterHealth(ctx)
	if hUnknown.InputTrayCapacityKnown || hUnknown.InputTrayCapacity != -1 {
		t.Fatalf("expected unknown physical capacity (-1, false), got (%d, %v)", hUnknown.InputTrayCapacity, hUnknown.InputTrayCapacityKnown)
	}
	if hUnknown.EstimatedSheets != 100 {
		t.Fatalf("expected EstimatedSheets=100 when physical capacity is unknown, got %d", hUnknown.EstimatedSheets)
	}

	// 2. Smaller verified physical capacity (25) caps customer-admissible EffectiveStock and physical submission
	// while preserving the single authoritative durable count (100) across health and snapshot without mutating SQLite.
	physCapKnown = true
	physCap = 25
	hCapped := client.CheckPrinterHealth(ctx)
	if hCapped.EstimatedSheets != 100 {
		t.Fatalf("expected CheckPrinterHealth to preserve authoritative EstimatedSheets=100, got %d (trayCap=%d known=%v err=%q)", hCapped.EstimatedSheets, hCapped.InputTrayCapacity, hCapped.InputTrayCapacityKnown, hCapped.ErrorMessage)
	}
	decision := contracts.EvaluateHealthAvailability(hCapped, time.Now().UTC(), DefaultTelemetryMaxAge)
	if !decision.Available || decision.EffectiveStock != 25 {
		t.Fatalf("expected EvaluateHealthAvailability EffectiveStock capped to 25, got %+v", decision)
	}
	snap := client.CurrentHealthSnapshot(ctx)
	if snap.EstimatedSheets != 100 {
		t.Fatalf("expected CurrentHealthSnapshot to preserve authoritative EstimatedSheets=100, got %d", snap.EstimatedSheets)
	}
	rawSheets, calibrated, err := st.GetPaperSupply(ctx)
	if err != nil || !calibrated || rawSheets != 100 {
		t.Fatalf("expected stored SQLite count to remain unmutated (100, calibrated), got (%d, %v, %v)", rawSheets, calibrated, err)
	}

	// Job requiring 30 sheets (> effective 25) must be rejected before physical submission even though SQLite has 100.
	client.processJob(ctx, contracts.PrintJobCommand{
		JobID:           "job-exceeds-physical-cap",
		OrderID:         "ord-exceeds-physical-cap",
		KioskID:         "kiosk-5b-bounds",
		DisplayCode:     "3333",
		DownloadURL:     canonicalTestDownloadURL("kiosk-5b-bounds", "ord-exceeds-physical-cap", "job-exceeds-physical-cap"),
		SHA256Checksum:  checksum,
		TotalPages:      30,
		TotalSheets:     30,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		ColorMode:       "BW",
		StartFromPage:   1,
		SourcePageCount: 30,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
	})
	if submitted != 0 {
		t.Fatalf("expected 0 physical submissions when 30 sheets > verified physical capacity 25, got %d", submitted)
	}
}
