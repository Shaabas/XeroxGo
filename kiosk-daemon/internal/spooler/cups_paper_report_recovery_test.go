package spooler

import (
	"context"
	"image"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"xeroxgo/kiosk-daemon/internal/printer"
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
