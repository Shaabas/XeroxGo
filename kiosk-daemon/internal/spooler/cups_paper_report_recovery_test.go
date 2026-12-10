package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

type mockRecoverySNMPSession struct{}

func (m *mockRecoverySNMPSession) Get(oids []string) (*gosnmp.SnmpPacket, error) {
	vars := make([]gosnmp.SnmpPDU, 0, len(oids))
	for _, oid := range oids {
		norm := strings.TrimPrefix(oid, ".")
		switch {
		case norm == "1.3.6.1.2.1.25.3.2.1.5.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 2})
		case norm == "1.3.6.1.2.1.25.3.5.1.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
		case norm == "1.3.6.1.2.1.25.3.5.1.2.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
		case norm == "1.3.6.1.2.1.43.8.2.1.10.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
		case norm == "1.3.6.1.2.1.43.8.2.1.9.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
		default:
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
		}
	}
	return &gosnmp.SnmpPacket{Variables: vars}, nil
}

func (m *mockRecoverySNMPSession) Walk(rootOid string, walkFn gosnmp.WalkFunc) error {
	norm := strings.TrimPrefix(rootOid, ".")
	emit := func(oid string, t gosnmp.Asn1BER, val interface{}) error {
		return walkFn(gosnmp.SnmpPDU{Name: "." + oid, Type: t, Value: val})
	}
	switch norm {
	case "1.3.6.1.2.1.25.3.2.1":
		_ = emit("1.3.6.1.2.1.25.3.2.1.5.1", gosnmp.Integer, 2)
	case "1.3.6.1.2.1.25.3.5.1":
		_ = emit("1.3.6.1.2.1.25.3.5.1.1.1", gosnmp.Integer, 3)
		_ = emit("1.3.6.1.2.1.25.3.5.1.2.1", gosnmp.OctetString, []byte{0x00})
	case "1.3.6.1.2.1.43.8.2.1":
		_ = emit("1.3.6.1.2.1.43.8.2.1.9.1.1", gosnmp.Integer, 150)
		_ = emit("1.3.6.1.2.1.43.8.2.1.10.1.1", gosnmp.Integer, 150)
	}
	return nil
}

func (m *mockRecoverySNMPSession) Close() error { return nil }

func TestSpoolerCanonical_RetainedCUPSPaperReportRecoveryBarrier(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "cups_paper_report_recovery.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 150); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	var faultActive atomic.Bool
	faultActive.Store(true)

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			return []byte("printer XeroxGoHP1020wEmu is idle. enabled"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-demo",
		StateStore:             st,
		CUPSQueue:              "XeroxGoHP1020wEmu",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://xeroxgo.vercel.app",
		HealthPollInterval:     time.Hour,
		ConfiguredTrayCapacity: 150,
		SNMPTarget:             "127.0.0.1",
		SNMPPort:               1161,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             runner,
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			return &mockRecoverySNMPSession{}, nil
		},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n"),
				printer.CapabilitySourceCUPSQueue,
				queue,
				"ipp://localhost:631/printers/"+queue,
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
		MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"
			if faultActive.Load() {
				raw = "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw),
				printer.CapabilitySourceNativeIPP,
				queue,
				"ipp://localhost:18631/ipp/print",
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// Cycle 0: active native IPP fault -> FAULT
	h0 := client.CheckPrinterHealth(ctx)
	if h0.EvaluatedHealth != contracts.EvaluatedHealthFault || h0.Online {
		t.Fatalf("expected FAULT while native IPP reports media-empty-report, got %s", h0.EvaluatedHealth)
	}

	// Native IPP clears to explicit none while CUPS retains media-empty-report,media-needed-report.
	// Existing 3-cycle recovery barrier must keep FAULT/recovery_barrier_active for cycles 1 and 2.
	faultActive.Store(false)
	for cycle := 1; cycle < client.requiredRecoveryCount; cycle++ {
		h := client.CheckPrinterHealth(ctx)
		if h.EvaluatedHealth != contracts.EvaluatedHealthFault || h.Online {
			t.Fatalf("cycle %d: expected recovery barrier to keep FAULT, got %s", cycle, h.EvaluatedHealth)
		}
		if len(h.BlockingReasons) == 0 || h.BlockingReasons[0].Code != "recovery_barrier_active" {
			t.Fatalf("cycle %d: expected recovery_barrier_active, got %+v", cycle, h.BlockingReasons)
		}
	}

	// Cycle 3: 3 consecutive healthy cycles complete -> HEALTHY
	h3 := client.CheckPrinterHealth(ctx)
	if h3.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !h3.Online || !h3.ExecutionSafe {
		t.Fatalf("cycle 3: expected HEALTHY/ready after 3-cycle recovery barrier, got %s (blocking=%+v)", h3.EvaluatedHealth, h3.BlockingReasons)
	}
}

func TestSpoolerCanonical_HealthyProcessingWithRetainedCUPSPaperReportsDoesNotCancel(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "cups_paper_report_processing.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore failed: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 150); err != nil {
		t.Fatalf("ResetPaperTray failed: %v", err)
	}

	var genuineDepletion atomic.Bool
	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			return []byte("printer XeroxGoHP1020wEmu now printing. enabled"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-demo",
		StateStore:             st,
		CUPSQueue:              "XeroxGoHP1020wEmu",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://xeroxgo.vercel.app",
		HealthPollInterval:     time.Hour,
		ConfiguredTrayCapacity: 150,
		SNMPTarget:             "127.0.0.1",
		SNMPPort:               1161,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             runner,
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			return &mockRecoverySNMPSession{}, nil
		},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte("printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n"),
				printer.CapabilitySourceCUPSQueue,
				queue,
				"ipp://localhost:631/printers/"+queue,
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
		MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"
			if genuineDepletion.Load() {
				raw = "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw),
				printer.CapabilitySourceNativeIPP,
				queue,
				"ipp://localhost:18631/ipp/print",
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	h := client.CheckPrinterHealth(ctx)
	if isFault, reason, _ := isBlockingHardwareFault(h); isFault {
		t.Fatalf("expected healthy processing with retained CUPS paper reports not to trigger isBlockingHardwareFault, got fault=%q (health=%s)", reason, h.EvaluatedHealth)
	}
	if h.EvaluatedHealth != contracts.EvaluatedHealthHealthy || h.State != "PRINTING" {
		t.Fatalf("expected HEALTHY/PRINTING, got health=%s state=%s", h.EvaluatedHealth, h.State)
	}

	// Genuine paper depletion during processing must still trigger isBlockingHardwareFault
	genuineDepletion.Store(true)
	hFault := client.CheckPrinterHealth(ctx)
	if isFault, _, _ := isBlockingHardwareFault(hFault); !isFault || hFault.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected genuine depletion during processing to trigger blocking fault, got isFault=%v health=%s", isFault, hFault.EvaluatedHealth)
	}
}

type mockHPMinus3SNMPSession struct{}

func (m *mockHPMinus3SNMPSession) Get(oids []string) (*gosnmp.SnmpPacket, error) {
	vars := make([]gosnmp.SnmpPDU, 0, len(oids))
	for _, oid := range oids {
		norm := strings.TrimPrefix(oid, ".")
		switch norm {
		case "1.3.6.1.2.1.25.3.2.1.5.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 2})
		case "1.3.6.1.2.1.25.3.5.1.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
		case "1.3.6.1.2.1.25.3.5.1.2.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
		case "1.3.6.1.2.1.43.8.2.1.10.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: -3})
		case "1.3.6.1.2.1.43.8.2.1.9.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
		default:
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
		}
	}
	return &gosnmp.SnmpPacket{Variables: vars}, nil
}

func (m *mockHPMinus3SNMPSession) Walk(rootOid string, walkFn gosnmp.WalkFunc) error {
	norm := strings.TrimPrefix(rootOid, ".")
	emit := func(oid string, t gosnmp.Asn1BER, val interface{}) error {
		return walkFn(gosnmp.SnmpPDU{Name: "." + oid, Type: t, Value: val})
	}
	switch norm {
	case "1.3.6.1.2.1.25.3.2.1":
		_ = emit("1.3.6.1.2.1.25.3.2.1.5.1", gosnmp.Integer, 2)
	case "1.3.6.1.2.1.25.3.5.1":
		_ = emit("1.3.6.1.2.1.25.3.5.1.1.1", gosnmp.Integer, 3)
		_ = emit("1.3.6.1.2.1.25.3.5.1.2.1", gosnmp.OctetString, []byte{0x00})
	case "1.3.6.1.2.1.43.8.2.1":
		_ = emit("1.3.6.1.2.1.43.8.2.1.9.1.1", gosnmp.Integer, 150)
		_ = emit("1.3.6.1.2.1.43.8.2.1.10.1.1", gosnmp.Integer, -3)
	}
	return nil
}

func (m *mockHPMinus3SNMPSession) Close() error { return nil }

func TestSpoolerCanonical_PhysicalHP_Minus3_RecoveryBarrier_AndPausedJobReconciliation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "hp_minus3_recovery.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	// Verify inventory starts uncalibrated and seed a canceled PAUSED_ERROR job
	if _, cal, _ := st.GetPaperSupply(ctx); cal {
		t.Fatal("expected fresh store to start uncalibrated")
	}
	cmd := contracts.PrintJobCommand{
		JobID:           "job-hp-minus3-paused",
		OrderID:         "ord-hp-minus3-paused",
		TotalDocuments:  1,
		KioskID:         "kiosk-hp-minus3",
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
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob failed: %v", err)
	}
	if err := st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 100, "SNMP", 0, time.Now().UTC()); err != nil {
		t.Fatalf("MarkJobSubmittingWithBaseline failed: %v", err)
	}
	if err := st.RecordJobSubmission(ctx, cmd.JobID, "XeroxGoHP1020wEmu-77"); err != nil {
		t.Fatalf("RecordJobSubmission failed: %v", err)
	}
	if _, err := st.FinalizeOrderFailure(ctx, cmd.OrderID, cmd.JobID, contracts.JobProgressEvent{
		JobID:       cmd.JobID,
		KioskID:     cmd.KioskID,
		Status:      contracts.JobStatusPausedError,
		ErrorReason: "paper feed jam detected in printer",
		Timestamp:   time.Now().UTC(),
	}, true); err != nil {
		t.Fatalf("FinalizeOrderFailure(PAUSED_ERROR) failed: %v", err)
	}

	// Refill/calibration MUST be rejected while interrupted PAUSED_ERROR job exists
	if err := st.CalibratePaperTray(ctx, 100); err == nil {
		t.Fatal("expected CalibratePaperTray to be rejected while PAUSED_ERROR job is unresolved")
	}

	var faultActive atomic.Bool
	faultActive.Store(true)
	var cupsPrints atomic.Int32
	var lpCalls atomic.Int32

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "lp":
			lpCalls.Add(1)
			return nil, fmt.Errorf("unexpected lp invocation during recovery: %v", args)
		case "lpstat":
			// Empty active CUPS queue (-o / -W not-completed -o) and idle queue (-p)
			for _, a := range args {
				if a == "-p" {
					return []byte("printer XeroxGoHP1020wEmu is idle. enabled"), nil
				}
			}
			return []byte(""), nil
		case "ipptool":
			return []byte("job-state (enum) = canceled\njob-impressions-completed (integer) = 0\n"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-hp-minus3",
		StateStore:             st,
		CUPSQueue:              "XeroxGoHP1020wEmu",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://xeroxgo.vercel.app",
		HealthPollInterval:     time.Hour,
		ConfiguredTrayCapacity: 150,
		SNMPTarget:             "127.0.0.1",
		SNMPPort:               1161,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             withEmptyNativeIPPEvidence(runner),
		MockCUPSPrint: func(ctx context.Context, queue string, c contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			cupsPrints.Add(1)
			return nil
		},
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			return &mockHPMinus3SNMPSession{}, nil
		},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,wifi-not-configured-report,media-empty-report\n"),
				printer.CapabilitySourceCUPSQueue,
				queue,
				"ipp://localhost:631/printers/"+queue,
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
		MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = wifi-not-configured-report,toner-low-warning\n"
			if faultActive.Load() {
				raw = "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw),
				printer.CapabilitySourceNativeIPP,
				queue,
				"ipp://localhost:18631/ipp/print",
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// Fault active initially
	h0 := client.CheckPrinterHealth(ctx)
	if h0.Online || h0.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT while native IPP reports media-empty-report, got %s", h0.EvaluatedHealth)
	}

	// Clear physical fault (native IPP now wifi-not-configured-report,toner-low-warning; SNMP=-3; CUPS retains media-empty-report)
	faultActive.Store(false)

	// Cycles 1 and 2 must remain blocked by 3-cycle recovery barrier
	for cycle := 1; cycle < client.requiredRecoveryCount; cycle++ {
		h := client.CheckPrinterHealth(ctx)
		if h.Online || h.EvaluatedHealth != contracts.EvaluatedHealthFault || len(h.BlockingReasons) == 0 || h.BlockingReasons[0].Code != "recovery_barrier_active" {
			t.Fatalf("cycle %d: expected recovery_barrier_active FAULT, got online=%v health=%s blocking=%+v",
				cycle, h.Online, h.EvaluatedHealth, h.BlockingReasons)
		}
		if ready, _, _ := client.effectiveCustomerServiceReadiness(ctx); ready {
			t.Fatalf("cycle %d: customer service must remain unavailable during recovery barrier", cycle)
		}
	}

	// Cycle 3 clears the recovery barrier -> HEALTHY, and CheckPrinterHealth automatically reconciles
	// the canceled paused job to FAILED_REFUNDABLE without physical reprint.
	h3 := client.CheckPrinterHealth(ctx)
	if !h3.Online || h3.EvaluatedHealth != contracts.EvaluatedHealthHealthy || h3.ExecutionSafe {
		t.Fatalf("cycle 3: expected HEALTHY with ExecutionSafe=false while paused job remains unresolved during health check, got online=%v health=%s execSafe=%v blocking=%+v",
			h3.Online, h3.EvaluatedHealth, h3.ExecutionSafe, h3.BlockingReasons)
	}

	jobAfter, err := st.GetJob(ctx, cmd.JobID)
	if err != nil || jobAfter == nil || jobAfter.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected normal CheckPrinterHealth cycle 3 to transition PAUSED_ERROR job to FAILED_REFUNDABLE, got %+v (err=%v)", jobAfter, err)
	}
	if cupsPrints.Load() != 0 || lpCalls.Load() != 0 {
		t.Fatalf("expected 0 physical print submissions and 0 lp invocations during recovery, got cupsPrints=%d lpCalls=%d", cupsPrints.Load(), lpCalls.Load())
	}

	// Customer service must remain unavailable while outcome sync is pending and inventory is uncalibrated
	if ready, _, _ := client.effectiveCustomerServiceReadiness(ctx); ready {
		t.Fatal("customer service must remain unavailable while failure outcome sync is pending")
	}
	if err := st.MarkOutcomeSynced(ctx, cmd.JobID, jobAfter.OutcomeVersion); err != nil {
		t.Fatalf("MarkOutcomeSynced failed: %v", err)
	}
	if ready, _, _ := client.effectiveCustomerServiceReadiness(ctx); ready {
		t.Fatal("customer service must remain unavailable while inventory is uncalibrated")
	}

	// Refill/calibration now succeeds after job reconciliation
	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("expected CalibratePaperTray to succeed after job reconciliation, got %v", err)
	}
	h4 := client.CheckPrinterHealth(ctx)
	if !h4.Online || h4.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !h4.ExecutionSafe || !h4.InventoryCalibrated {
		t.Fatalf("expected healthy/ExecutionSafe/calibrated after calibration, got online=%v health=%s execSafe=%v cal=%v",
			h4.Online, h4.EvaluatedHealth, h4.ExecutionSafe, h4.InventoryCalibrated)
	}
	if ready, reason, _ := client.effectiveCustomerServiceReadiness(ctx); !ready {
		t.Fatalf("expected customer service ready after outcome sync + calibration, got %q", reason)
	}
}

type mockRetainedJamSNMPSession struct {
	jamActive *atomic.Bool
	alertFail *atomic.Bool
}

func (m *mockRetainedJamSNMPSession) Close() error { return nil }
func (m *mockRetainedJamSNMPSession) Get(oids []string) (*gosnmp.SnmpPacket, error) {
	vars := make([]gosnmp.SnmpPDU, 0, len(oids))
	for _, oid := range oids {
		norm := strings.TrimPrefix(oid, ".")
		switch norm {
		case "1.3.6.1.2.1.25.3.2.1.5.1":
			v := 2
			if m.jamActive.Load() {
				v = 5
			}
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: v})
		case "1.3.6.1.2.1.25.3.5.1.1.1":
			v := 3
			if m.jamActive.Load() {
				v = 1
			}
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: v})
		case "1.3.6.1.2.1.25.3.5.1.2.1":
			b := []byte{0x00}
			if m.jamActive.Load() {
				b = []byte{0x04}
			}
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: b})
		case "1.3.6.1.2.1.43.8.2.1.9.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
		case "1.3.6.1.2.1.43.8.2.1.10.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: -3})
		case "1.3.6.1.2.1.43.10.2.1.4.1.1":
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Counter32, Value: uint32(100)})
		default:
			vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
		}
	}
	return &gosnmp.SnmpPacket{Variables: vars}, nil
}

func (m *mockRetainedJamSNMPSession) Walk(rootOid string, walkFn gosnmp.WalkFunc) error {
	switch strings.TrimPrefix(rootOid, ".") {
	case "1.3.6.1.2.1.25.3.2.1":
		v := 2
		if m.jamActive.Load() {
			v = 5
		}
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: v})
	case "1.3.6.1.2.1.25.3.5.1":
		v := 3
		b := []byte{0x00}
		if m.jamActive.Load() {
			v = 1
			b = []byte{0x04}
		}
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: v})
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: b})
	case "1.3.6.1.2.1.43.8.2.1":
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Integer, Value: -3})
	case "1.3.6.1.2.1.43.10.2.1":
		_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.10.2.1.4.1.1", Type: gosnmp.Counter32, Value: uint32(100)})
	case "1.3.6.1.2.1.43.18.1.1":
		if m.alertFail != nil && m.alertFail.Load() {
			return fmt.Errorf("SNMP alert walk failed")
		}
		if m.jamActive.Load() {
			_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 3})
			_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 8})
			_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.8.1.1", Type: gosnmp.OctetString, Value: []byte("Clear jam and then press [OK].")})
		}
	}
	return nil
}

func TestSpoolerCanonical_RetainedCUPSJam_RecoveryAndOrderWideReconciliation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := state.Open(filepath.Join(tmpDir, "kiosk.db"))
	if err != nil {
		t.Fatalf("state.Open failed: %v", err)
	}
	defer st.Close()

	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("CalibratePaperTray failed: %v", err)
	}

	// Seed a 2-document order: doc 0 is PAUSED_ERROR with CUPS ID HPTankTest-217; sibling doc 1 is QUEUED.
	cmd0 := contracts.PrintJobCommand{
		JobID:           "job-jam-217-doc0",
		OrderID:         "ord-jam-217",
		DocumentIndex:   0,
		TotalDocuments:  2,
		KioskID:         "kiosk-hp-jam",
		TotalPages:      2,
		TotalSheets:     2,
		Copies:          1,
		Duplex:          "SIMPLEX",
		StartFromPage:   1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	cmd1 := contracts.PrintJobCommand{
		JobID:           "job-jam-217-doc1",
		OrderID:         "ord-jam-217",
		DocumentIndex:   1,
		TotalDocuments:  2,
		KioskID:         "kiosk-hp-jam",
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          "SIMPLEX",
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd0, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob(doc0) failed: %v", err)
	}
	if err := st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob(doc1) failed: %v", err)
	}
	if err := st.MarkJobSubmittingWithBaseline(ctx, cmd0.JobID, true, 100, "SNMP", 0, time.Now().UTC()); err != nil {
		t.Fatalf("MarkJobSubmittingWithBaseline failed: %v", err)
	}
	if err := st.RecordJobSubmission(ctx, cmd0.JobID, "HPTankTest-217"); err != nil {
		t.Fatalf("RecordJobSubmission failed: %v", err)
	}
	if _, err := st.FinalizeOrderFailure(ctx, cmd0.OrderID, cmd0.JobID, contracts.JobProgressEvent{
		JobID:       cmd0.JobID,
		KioskID:     cmd0.KioskID,
		Status:      contracts.JobStatusPausedError,
		ErrorReason: "paper feed jam detected in printer",
		Timestamp:   time.Now().UTC(),
	}, true); err != nil {
		t.Fatalf("FinalizeOrderFailure(PAUSED_ERROR) failed: %v", err)
	}
	// Inventory must be invalidated while interrupted job exists; calibration must be rejected.
	if _, cal, _ := st.GetPaperSupply(ctx); cal {
		t.Fatal("expected inventory to be uncalibrated after PAUSED_ERROR")
	}
	if err := st.CalibratePaperTray(ctx, 100); err == nil {
		t.Fatal("expected CalibratePaperTray to be rejected while PAUSED_ERROR job is unresolved")
	}

	var jamActive atomic.Bool
	jamActive.Store(true)
	var nativeJobsActive atomic.Bool
	var cupsJobHeld atomic.Bool
	cupsJobHeld.Store(true)
	var cupsRepaired atomic.Bool
	var alertFail atomic.Bool
	var cupsPrints atomic.Int32
	var lpCalls atomic.Int32
	var cancelCalls atomic.Int32
	var repairCalls atomic.Int32

	runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "lp":
			lpCalls.Add(1)
			return nil, fmt.Errorf("unexpected lp invocation during recovery: %v", args)
		case "cancel":
			cancelCalls.Add(1)
			cupsJobHeld.Store(false)
			return []byte(""), nil
		case "lpstat":
			for _, a := range args {
				if a == "-p" {
					return []byte("printer HPTankTest is idle. enabled"), nil
				}
				if a == "-o" && cupsJobHeld.Load() {
					return []byte("HPTankTest-217 kiosk 1024 Fri 04 Dec 2026\n"), nil
				}
			}
			return []byte(""), nil
		case "ipptool":
			for _, a := range args {
				if strings.Contains(a, "get-jobs") {
					if nativeJobsActive.Load() {
						return []byte("    Get all not-completed jobs                                           [PASS]\n        RECEIVED: 164 bytes in response\n        status-code = successful-ok (successful-ok)\n        attributes-charset (charset) = utf-8\n        attributes-natural-language (naturalLanguage) = en\n        job-id (integer) = 742\n        job-state (enum) = processing-stopped\n"), nil
					}
					return []byte("    Get all not-completed jobs                                           [PASS]\n        RECEIVED: 72 bytes in response\n        status-code = successful-ok (successful-ok)\n        attributes-charset (charset) = utf-8\n        attributes-natural-language (naturalLanguage) = en\n"), nil
				}
				if strings.Contains(a, "get-job-attributes") {
					if cupsJobHeld.Load() {
						return []byte("job-state (enum) = pending-held\njob-impressions-completed (integer) = 0\n"), nil
					}
					return []byte("job-state (enum) = canceled\njob-impressions-completed (integer) = 0\n"), nil
				}
			}
			return []byte("job-state (enum) = canceled\njob-impressions-completed (integer) = 0\n"), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL:               "ws://127.0.0.1:1/ws",
		KioskID:                "kiosk-hp-jam",
		StateStore:             st,
		CUPSQueue:              "HPTankTest",
		NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
		DownloadDir:            tmpDir,
		IdleQRContent:          "https://xeroxgo.vercel.app",
		HealthPollInterval:     time.Hour,
		ConfiguredTrayCapacity: 150,
		SNMPTarget:             "127.0.0.1",
		SNMPPort:               1161,
		ScreenSink:             func(*image.RGBA) error { return nil },
		CUPSRunner:             runner,
		CUPSRepairFunc: func(ctx context.Context, expectedQueue string, expectedReasons []string) (printer.CUPSRepairResponse, error) {
			if expectedQueue != "HPTankTest" {
				return printer.CUPSRepairResponse{}, fmt.Errorf("unexpected queue %q", expectedQueue)
			}
			repairCalls.Add(1)
			cupsRepaired.Store(true)
			return printer.CUPSRepairResponse{
				OK:            true,
				RemovedReason: "media-jam-error",
				BeforeReasons: expectedReasons,
				AfterReasons:  []string{"toner-low-warning", "wifi-not-configured-report"},
			}, nil
		},
		MockCUPSPrint: func(ctx context.Context, queue string, c contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			cupsPrints.Add(1)
			for p := 1; p <= c.TotalSheets; p++ {
				if onPage != nil {
					onPage(p)
				}
			}
			return nil
		},
		SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
			return &mockRetainedJamSNMPSession{jamActive: &jamActive, alertFail: &alertFail}, nil
		},
		MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-jam-error,toner-low-warning,wifi-not-configured-report\n"
			if cupsRepaired.Load() {
				raw = "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,wifi-not-configured-report\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw),
				printer.CapabilitySourceCUPSQueue,
				queue,
				"ipp://localhost:631/printers/"+queue,
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
		MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
			raw := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = wifi-not-configured-report,toner-low-warning\n"
			if jamActive.Load() {
				raw = "printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"
			}
			res := printer.ParseIPPPrinterStateWithSource(
				[]byte(raw),
				printer.CapabilitySourceNativeIPP,
				queue,
				"ipp://169.254.83.201:631/ipp/print",
			)
			res.EndpointReachable = true
			res.QueueAccessible = true
			res.ObservedAt = time.Now().UTC()
			return res, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	// Step 1-4: Active jam blocks execution; held CUPS job is safely canceled during fault
	// without waiting for hardware recovery, while job remains PAUSED_ERROR and repair is forbidden.
	h0 := client.CheckPrinterHealth(ctx)
	if h0.Online || h0.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT during active jam, got %s", h0.EvaluatedHealth)
	}
	if cancelCalls.Load() != 1 || cupsJobHeld.Load() {
		t.Fatalf("expected held CUPS job to be safely canceled during active fault, cancelCalls=%d held=%v", cancelCalls.Load(), cupsJobHeld.Load())
	}
	if repairCalls.Load() != 0 {
		t.Fatalf("expected 0 repair calls while printer is physically jammed, got %d", repairCalls.Load())
	}
	if j0, _ := st.GetJob(ctx, cmd0.JobID); j0 == nil || j0.Status != contracts.JobStatusPausedError {
		t.Fatalf("expected job to remain PAUSED_ERROR during active jam, got %+v", j0)
	}

	// Step 5-6: Physical power-cycle clears firmware jam, but outstanding native IPP job still blocks repair.
	jamActive.Store(false)
	nativeJobsActive.Store(true)
	hOutstanding := client.CheckPrinterHealth(ctx)
	if hOutstanding.Online || hOutstanding.EvaluatedHealth != contracts.EvaluatedHealthFault || repairCalls.Load() != 0 {
		t.Fatalf("expected FAULT and 0 repairs when native IPP has outstanding job, got health=%s repairs=%d", hOutstanding.EvaluatedHealth, repairCalls.Load())
	}

	// Step 7-8: Clear native job -> targeted repair removes media-jam-error and cycle 1 remains in recovery barrier.
	nativeJobsActive.Store(false)
	h1 := client.CheckPrinterHealth(ctx)
	if repairCalls.Load() != 1 || !cupsRepaired.Load() {
		t.Fatalf("expected 1 targeted CUPS repair after empty queues verified, got repairCalls=%d repaired=%v", repairCalls.Load(), cupsRepaired.Load())
	}
	if h1.Online || h1.EvaluatedHealth != contracts.EvaluatedHealthFault || len(h1.BlockingReasons) == 0 || h1.BlockingReasons[0].Code != "recovery_barrier_active" {
		t.Fatalf("cycle 1 after repair: expected recovery_barrier_active, got online=%v health=%s blocking=%+v", h1.Online, h1.EvaluatedHealth, h1.BlockingReasons)
	}

	// Cycle 2 remains in recovery barrier, then recurring jam resets streak!
	h2 := client.CheckPrinterHealth(ctx)
	if h2.Online || h2.EvaluatedHealth != contracts.EvaluatedHealthFault || len(h2.BlockingReasons) == 0 || h2.BlockingReasons[0].Code != "recovery_barrier_active" {
		t.Fatalf("cycle 2: expected recovery_barrier_active, got online=%v health=%s blocking=%+v", h2.Online, h2.EvaluatedHealth, h2.BlockingReasons)
	}
	jamActive.Store(true)
	hRecurring := client.CheckPrinterHealth(ctx)
	if hRecurring.Online || hRecurring.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT on recurring jam, got %s", hRecurring.EvaluatedHealth)
	}
	jamActive.Store(false)

	// Step 9: After reset, cycles 1 and 2 must again remain blocked by recovery_barrier_active
	for cycle := 1; cycle < client.requiredRecoveryCount; cycle++ {
		h := client.CheckPrinterHealth(ctx)
		if h.Online || h.EvaluatedHealth != contracts.EvaluatedHealthFault || len(h.BlockingReasons) == 0 || h.BlockingReasons[0].Code != "recovery_barrier_active" {
			t.Fatalf("post-reset cycle %d: expected recovery_barrier_active, got online=%v health=%s blocking=%+v",
				cycle, h.Online, h.EvaluatedHealth, h.BlockingReasons)
		}
		if j0, _ := st.GetJob(ctx, cmd0.JobID); j0 == nil || j0.Status != contracts.JobStatusPausedError {
			t.Fatalf("post-reset cycle %d: job must remain PAUSED_ERROR during barrier, got %+v", cycle, j0)
		}
	}

	// Step 10: Cycle 3 clears the hardware barrier and automatically reconciles the entire order without reprint.
	h3 := client.CheckPrinterHealth(ctx)
	if !h3.Online || h3.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
		t.Fatalf("cycle 3: expected HEALTHY/Online, got online=%v health=%s blocking=%+v",
			h3.Online, h3.EvaluatedHealth, h3.BlockingReasons)
	}

	j0After, err := st.GetJob(ctx, cmd0.JobID)
	if err != nil || j0After == nil || j0After.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected doc 0 to transition to FAILED_REFUNDABLE on cycle 3, got %+v (err=%v)", j0After, err)
	}
	j1After, err := st.GetJob(ctx, cmd1.JobID)
	if err != nil || j1After == nil || j1After.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected sibling doc 1 to transition order-wide to FAILED_REFUNDABLE, got %+v (err=%v)", j1After, err)
	}
	if cupsPrints.Load() != 0 || lpCalls.Load() != 0 {
		t.Fatalf("expected 0 physical print submissions and 0 lp invocations, got cupsPrints=%d lpCalls=%d", cupsPrints.Load(), lpCalls.Load())
	}

	// Step 11-12: Outcome sync and inventory calibration remain enforced, then readiness returns.
	if ready, _, _ := client.effectiveCustomerServiceReadiness(ctx); ready {
		t.Fatal("customer service must remain unavailable while outcome sync is pending")
	}
	if err := st.MarkOutcomeSynced(ctx, cmd0.JobID, j0After.OutcomeVersion); err != nil {
		t.Fatalf("MarkOutcomeSynced(doc0) failed: %v", err)
	}
	if err := st.MarkOutcomeSynced(ctx, cmd1.JobID, j1After.OutcomeVersion); err != nil {
		t.Fatalf("MarkOutcomeSynced(doc1) failed: %v", err)
	}
	if ready, _, _ := client.effectiveCustomerServiceReadiness(ctx); ready {
		t.Fatal("customer service must remain unavailable while inventory is uncalibrated")
	}

	if err := st.CalibratePaperTray(ctx, 100); err != nil {
		t.Fatalf("expected CalibratePaperTray to succeed after reconciliation, got %v", err)
	}
	h4 := client.CheckPrinterHealth(ctx)
	if !h4.Online || h4.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !h4.ExecutionSafe || !h4.InventoryCalibrated {
		t.Fatalf("expected HEALTHY/ExecutionSafe/calibrated after sync+calibration, got online=%v health=%s execSafe=%v cal=%v",
			h4.Online, h4.EvaluatedHealth, h4.ExecutionSafe, h4.InventoryCalibrated)
	}
	if ready, reason, _ := client.effectiveCustomerServiceReadiness(ctx); !ready {
		t.Fatalf("expected customer service ready after outcome sync + calibration, got %q", reason)
	}

	// Step 13: Actual mocked customer print lifecycle completes cleanly without retained-jam interruption.
	pdfBytes := buildValidTestPDFBytes(2)
	sum := sha256.Sum256(pdfBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer srv.Close()

	client.cfg.CloudURL = wsURLFromHTTP(srv.URL)
	client.cfg.KioskSecret = "test-secret"
	newCmd := contracts.PrintJobCommand{
		JobID:           "job-post-recovery-1",
		OrderID:         "ord-post-recovery-1",
		DocumentIndex:   0,
		TotalDocuments:  1,
		KioskID:         "kiosk-hp-jam",
		DownloadURL:     canonicalTestDownloadURL("kiosk-hp-jam", "ord-post-recovery-1", "job-post-recovery-1"),
		SHA256Checksum:  hex.EncodeToString(sum[:]),
		TotalPages:      2,
		TotalSheets:     2,
		Copies:          1,
		Duplex:          "SIMPLEX",
		StartFromPage:   1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, newCmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob(post-recovery) failed: %v", err)
	}
	client.processJob(ctx, newCmd)

	postJob, err := st.GetJob(ctx, newCmd.JobID)
	if err != nil || postJob == nil || postJob.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected post-recovery customer job to reach COMPLETED, got %+v (err=%v)", postJob, err)
	}
	if postJob.SheetsPrinted != 2 || postJob.PagesPrinted != 2 {
		t.Fatalf("expected 2 sheets/pages verified, got sheets=%d pages=%d", postJob.SheetsPrinted, postJob.PagesPrinted)
	}
	if cupsPrints.Load() != 1 {
		t.Fatalf("expected exactly 1 physical print submission (new job only, 0 reprints of interrupted order), got %d", cupsPrints.Load())
	}
	if sheetsLeft, cal, err := st.GetPaperSupply(ctx); err != nil || !cal || sheetsLeft != 98 {
		t.Fatalf("expected inventory deducted from 100 to 98 and calibrated=true, got sheets=%d cal=%v err=%v", sheetsLeft, cal, err)
	}
	// Interrupted order jobs must remain FAILED_REFUNDABLE (never reprinted)
	if j0Final, _ := st.GetJob(ctx, cmd0.JobID); j0Final == nil || j0Final.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("interrupted doc 0 must remain FAILED_REFUNDABLE, got %+v", j0Final)
	}

	// Step 14: A new genuine jam is detected and blocks operation normally.
	jamActive.Store(true)
	hNewJam := client.CheckPrinterHealth(ctx)
	if hNewJam.Online || hNewJam.EvaluatedHealth != contracts.EvaluatedHealthFault || !hNewJam.PaperJam {
		t.Fatalf("expected new genuine jam to block operation, got online=%v health=%s jam=%v", hNewJam.Online, hNewJam.EvaluatedHealth, hNewJam.PaperJam)
	}
}

func TestSpoolerCanonical_RetainedCUPSJam_NegativeAndRestartCases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	t.Run("helper_unavailable_keeps_fault", func(t *testing.T) {
		tmpDir := t.TempDir()
		st, err := state.Open(filepath.Join(tmpDir, "kiosk.db"))
		if err != nil {
			t.Fatalf("state.Open failed: %v", err)
		}
		defer st.Close()
		var jamActive atomic.Bool
		client, err := NewClient(ClientConfig{
			CloudURL:               "ws://127.0.0.1:1/ws",
			KioskID:                "kiosk-no-helper",
			StateStore:             st,
			CUPSQueue:              "HPTankTest",
			NativeIPPURI:           "ipp://192.168.1.50:631/ipp/print",
			DownloadDir:            tmpDir,
			IdleQRContent:          "https://xeroxgo.vercel.app",
			HealthPollInterval:     time.Hour,
			ConfiguredTrayCapacity: 150,
			SNMPTarget:             "127.0.0.1",
			SNMPPort:               1161,
			ScreenSink:             func(*image.RGBA) error { return nil },
			CUPSRepairSocket:       filepath.Join(tmpDir, "missing.sock"),
			CUPSRunner: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "ipptool" {
					return []byte("    Get all not-completed jobs                                           [PASS]\n        RECEIVED: 72 bytes in response\n        status-code = successful-ok (successful-ok)\n        attributes-charset (charset) = utf-8\n        attributes-natural-language (naturalLanguage) = en\n"), nil
				}
				return []byte(""), nil
			},
			SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
				return &mockRetainedJamSNMPSession{jamActive: &jamActive}, nil
			},
			MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
				res := printer.ParseIPPPrinterStateWithSource([]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), printer.CapabilitySourceCUPSQueue, queue, "")
				res.EndpointReachable = true
				res.QueueAccessible = true
				res.ObservedAt = time.Now().UTC()
				return res, nil
			},
			MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
				res := printer.ParseIPPPrinterStateWithSource([]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), printer.CapabilitySourceNativeIPP, queue, "ipp://169.254.83.201:631/ipp/print")
				res.EndpointReachable = true
				res.QueueAccessible = true
				res.ObservedAt = time.Now().UTC()
				return res, nil
			},
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}
		h := client.CheckPrinterHealth(ctx)
		if h.Online || h.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("expected FAULT when repair helper is unavailable, got %s", h.EvaluatedHealth)
		}
	})

	t.Run("daemon_restart_during_recovery_completes_safely", func(t *testing.T) {
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "kiosk.db")
		st1, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("state.Open failed: %v", err)
		}
		cmd := contracts.PrintJobCommand{
			JobID: "job-restart-jam", OrderID: "ord-restart-jam", TotalDocuments: 1,
			KioskID: "kiosk-restart", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: "SIMPLEX", StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		_ = st1.SaveJob(ctx, cmd, contracts.JobStatusPrinting)
		_ = st1.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 100, "SNMP", 0, time.Now().UTC())
		_ = st1.RecordJobSubmission(ctx, cmd.JobID, "HPTankTest-219")
		_, _ = st1.FinalizeOrderFailure(ctx, cmd.OrderID, cmd.JobID, contracts.JobProgressEvent{
			JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusPausedError, ErrorReason: "jam", Timestamp: time.Now().UTC(),
		}, true)
		_ = st1.Close()

		// Reopen store in new Client (simulating daemon restart after CUPS repair)
		st2, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("state.Open(2) failed: %v", err)
		}
		defer st2.Close()

		var jamActive atomic.Bool
		client2, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:1/ws", KioskID: "kiosk-restart", StateStore: st2,
			CUPSQueue: "HPTankTest", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print", DownloadDir: tmpDir, IdleQRContent: "https://xeroxgo.vercel.app", HealthPollInterval: time.Hour,
			ConfiguredTrayCapacity: 150, SNMPTarget: "127.0.0.1", SNMPPort: 1161,
			ScreenSink: func(*image.RGBA) error { return nil },
			CUPSRunner: withEmptyNativeIPPEvidence(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "ipptool" {
					return []byte("job-state (enum) = canceled\njob-impressions-completed (integer) = 0\n"), nil
				}
				if name == "lpstat" {
					for _, a := range args {
						if a == "-p" {
							return []byte("printer HPTankTest is idle. enabled"), nil
						}
					}
					return []byte(""), nil
				}
				return []byte(""), nil
			}),
			SNMPMonitorFactory: func(ctx context.Context, cfg printer.SNMPConfig) (printer.DynamicSNMPSession, error) {
				return &mockRetainedJamSNMPSession{jamActive: &jamActive}, nil
			},
			MockCUPSState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
				res := printer.ParseIPPPrinterStateWithSource([]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), printer.CapabilitySourceCUPSQueue, queue, "")
				res.EndpointReachable = true
				res.QueueAccessible = true
				res.ObservedAt = time.Now().UTC()
				return res, nil
			},
			MockIPPState: func(ctx context.Context, queue string) (printer.IPPPrinterStateResult, error) {
				res := printer.ParseIPPPrinterStateWithSource([]byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), printer.CapabilitySourceNativeIPP, queue, "ipp://169.254.83.201:631/ipp/print")
				res.EndpointReachable = true
				res.QueueAccessible = true
				res.ObservedAt = time.Now().UTC()
				return res, nil
			},
		})
		if err != nil {
			t.Fatalf("NewClient(2) failed: %v", err)
		}
		for i := 0; i < 3; i++ {
			client2.CheckPrinterHealth(ctx)
		}
		jAfter, _ := st2.GetJob(ctx, cmd.JobID)
		if jAfter == nil || jAfter.Status != contracts.JobStatusFailedRefundable {
			t.Fatalf("expected restarted daemon to reconcile paused job to FAILED_REFUNDABLE, got %+v", jAfter)
		}
	})
}
