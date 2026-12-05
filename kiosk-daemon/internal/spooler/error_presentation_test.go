package spooler

import (
	"image"
	"strings"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

func healthyBaseSnapshot(now time.Time) contracts.PrinterHealth {
	return contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        50,
		ConfiguredTrayCapacity: 150,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
		EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
		UpdatedAt:              now,
	}
}

func assertNoMisleadingCopy(t *testing.T, p errorPresentation) {
	t.Helper()
	combined := strings.ToLower(p.Copy.Title + " " + p.Copy.Description + " " + p.Copy.Instruction)
	forbidden := []string{
		"refund", "billed", "accounting", "notified", "dispatched",
		"attendant", "contact", "order ref", "job_id", "cups",
		"refill", "open cover", "clear jam", "restart",
	}
	for _, word := range forbidden {
		if strings.Contains(combined, word) {
			t.Fatalf("presentation %+v contains forbidden phrase %q", p, word)
		}
	}
	if !strings.HasPrefix(p.Code, "XG-") {
		t.Fatalf("expected XG-XXX error code, got %q", p.Code)
	}
}

func TestErrorPresentationRegistry_SixMessageSetsAnd19Codes(t *testing.T) {
	all := []errorPresentation{
		errPresPaperJam,
		errPresOutOfPaper,
		errPresOutOfToner,
		errPresOutputTrayFull,
		errPresCoverOpen,
		errPresPrinterOffline,
		errPresGenericHardwareFault,
		errPresMultiplePrinterFaults,
		errPresTelemetryUnverified,
		errPresRecoveryBarrier,
		errPresUnknownPaperInventory,
		errPresPrinterNotAccepting,
		errPresExecutionSafetyBarrier,
		errPresCloudDisconnected,
		errPresPersistenceFailure,
		errPresUnclassifiedSystem,
		errPresDownloadFailed,
		errPresPreSubmissionFailed,
		errPresExecutionInterrupted,
	}
	if len(all) != 19 {
		t.Fatalf("expected 19 error presentations, got %d", len(all))
	}

	seenCodes := make(map[string]bool)
	seenCopySets := make(map[errorCopy]bool)
	for _, p := range all {
		if seenCodes[p.Code] {
			t.Fatalf("duplicate error code %q", p.Code)
		}
		seenCodes[p.Code] = true
		seenCopySets[p.Copy] = true
		assertNoMisleadingCopy(t, p)
	}
	if len(seenCopySets) != 6 {
		t.Fatalf("expected exactly 6 distinct customer-facing message sets, got %d", len(seenCopySets))
	}
}

func TestResolveServiceErrorPresentation_ApprovedCatalogue(t *testing.T) {
	now := time.Now().UTC()

	t.Run("XG-101 paper jam", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresPaperJam {
			t.Fatalf("got %+v, want %+v", p, errPresPaperJam)
		}
	})

	t.Run("XG-102 out of paper", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperTrayStatus = "EMPTY"
		snap.EstimatedSheets = 0
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresOutOfPaper {
			t.Fatalf("got %+v, want %+v", p, errPresOutOfPaper)
		}
	})

	t.Run("XG-103 out of toner confirmed", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.TonerLevelKnown = true
		snap.TonerLevelPercent = 0
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresOutOfToner {
			t.Fatalf("got %+v, want %+v", p, errPresOutOfToner)
		}
	})

	t.Run("XG-107 generic marker supply fault does not claim Out of Toner", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.BlockingReasons = []contracts.HealthReason{{Code: "MARKER_EMPTY", Source: "SNMP", Message: "marker supply"}}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresGenericHardwareFault {
			t.Fatalf("got %+v, want %+v", p, errPresGenericHardwareFault)
		}
	})

	t.Run("XG-106 printer offline", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.Online = false
		snap.State = "OFFLINE"
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresPrinterOffline {
			t.Fatalf("got %+v, want %+v", p, errPresPrinterOffline)
		}
	})

	t.Run("XG-104 output tray full", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.OutputBinFull = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresOutputTrayFull {
			t.Fatalf("got %+v, want %+v", p, errPresOutputTrayFull)
		}
	})

	t.Run("XG-105 cover open uses Temporarily Unavailable", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.CoverOpen = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresCoverOpen {
			t.Fatalf("got %+v, want %+v", p, errPresCoverOpen)
		}
	})

	t.Run("XG-107 generic unknown technical fault", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.State = "ERROR"
		snap.BlockingReasons = []contracts.HealthReason{{Code: "HARDWARE_ERROR", Source: "SNMP"}}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresGenericHardwareFault {
			t.Fatalf("got %+v, want %+v", p, errPresGenericHardwareFault)
		}
	})

	t.Run("XG-101 duplicate observations of same fault keep specific code", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		snap.BlockingReasons = []contracts.HealthReason{
			{Code: "PAPER_JAM", Source: "SNMP"},
			{Code: "paper_jam", Source: "IPP"},
			{Code: "PAPER_JAM", Source: "CUPS"},
		}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresPaperJam {
			t.Fatalf("got %+v, want %+v", p, errPresPaperJam)
		}
	})

	t.Run("XG-108 multiple distinct simultaneous faults", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		snap.OutputBinFull = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresMultiplePrinterFaults {
			t.Fatalf("got %+v, want %+v", p, errPresMultiplePrinterFaults)
		}
	})

	t.Run("XG-203 unknown paper supply does not resolve to XG-102", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.PaperTrayStatus = "UNKNOWN"
		snap.InventoryCalibrated = false
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p != errPresUnknownPaperInventory {
			t.Fatalf("got %+v, want %+v", p, errPresUnknownPaperInventory)
		}
	})

	t.Run("XG-204 printer or local queue not accepting jobs", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.NativeIPPAdmission = contracts.AcceptingJobsNotAccepting
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p != errPresPrinterNotAccepting {
			t.Fatalf("got %+v, want %+v", p, errPresPrinterNotAccepting)
		}
	})

	t.Run("XG-205 execution safety barrier", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.ExecutionSafe = false
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p != errPresExecutionSafetyBarrier {
			t.Fatalf("got %+v, want %+v", p, errPresExecutionSafetyBarrier)
		}
	})

	t.Run("XG-201 unverified telemetry", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthUnverified
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p != errPresTelemetryUnverified {
			t.Fatalf("got %+v, want %+v", p, errPresTelemetryUnverified)
		}
	})

	t.Run("XG-301 cloud connection lost takes precedence over persistence and printer faults", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		p := resolveServiceErrorPresentation(snap, true, true, true, now)
		if p != errPresCloudDisconnected {
			t.Fatalf("got %+v, want %+v", p, errPresCloudDisconnected)
		}
	})

	t.Run("XG-302 persistence blocked takes precedence over printer faults when cloud connected", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		p := resolveServiceErrorPresentation(snap, false, true, true, now)
		if p != errPresPersistenceFailure {
			t.Fatalf("got %+v, want %+v", p, errPresPersistenceFailure)
		}
	})

	t.Run("XG-399 malformed telemetry uses unclassified system failure", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.ConfiguredTrayCapacity = 0
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p != errPresUnclassifiedSystem {
			t.Fatalf("got %+v, want %+v", p, errPresUnclassifiedSystem)
		}
	})

	t.Run("XG-202 actual effective recovery barrier snapshot with ERROR state", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.Online = false
		snap.State = "ERROR"
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.ErrorMessage = "recovering from printer fault (1/3 verified healthy cycles): paper feed jam detected in printer"
		snap.BlockingReasons = []contracts.HealthReason{{
			Code:    "recovery_barrier_active",
			Source:  "spooler",
			Message: snap.ErrorMessage,
		}}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresRecoveryBarrier {
			t.Fatalf("got %+v, want %+v", p, errPresRecoveryBarrier)
		}
	})

	t.Run("low paper and low toner remain nonblocking", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.PaperTrayStatus = "LOW"
		snap.TonerLevelKnown = true
		snap.TonerLevelPercent = 8
		snap.Warnings = []contracts.HealthReason{
			{Code: "LOW_PAPER", Source: "SNMP"},
			{Code: "LOW_TONER", Source: "SNMP"},
		}
		if ok, reason := contracts.IsHealthAvailable(snap, now, DefaultTelemetryMaxAge); !ok {
			t.Fatalf("expected low paper/toner to remain nonblocking, got %s", reason)
		}
	})
}

func TestResolveServiceErrorPresentation_CanonicalReconciliation(t *testing.T) {
	now := time.Now().UTC()

	healthyIPP := func(source string) printer.IPPPrinterStateResult {
		return printer.IPPPrinterStateResult{
			Source:              source,
			State:               printer.IPPPrinterStateIdle,
			RawState:            "idle",
			AcceptingJobs:       printer.AcceptingJobsAccepting,
			RawReasons:          []string{"none"},
			StateReasonsPresent: true,
			StateReasonsValid:   true,
			EndpointReachable:   true,
			QueueAccessible:     true,
			ObservedAt:          now,
		}
	}

	healthySNMP := func() *printer.SNMPObservation {
		return &printer.SNMPObservation{
			Available:              true,
			ObservedAt:             now,
			DeviceStatus:           2,
			PrinterStatus:          3,
			TonerKnown:             true,
			TonerPercent:           80,
			InputTrayPaperPresence: printer.SNMPPaperPresenceKnownPositive,
			InputTrayCapacityKnown: true,
			InputTrayCapacity:      150,
		}
	}

	eval := func(cups, ipp printer.IPPPrinterStateResult, snmp *printer.SNMPObservation) contracts.PrinterHealth {
		snmp.Health = contracts.PrinterHealth{
			Online:            !snmp.HasBlockingFault && snmp.DeviceStatus != 5,
			State:             "IDLE",
			PaperTrayStatus:   "OK",
			TonerLevelKnown:   snmp.TonerKnown,
			TonerLevelPercent: snmp.TonerPercent,
			UpdatedAt:         now,
		}
		res := printer.EvaluateCanonicalPrinterHealth(printer.CanonicalHealthInput{
			CUPSState:              &cups,
			CUPSQueried:            true,
			IPP:                    ipp,
			RequireCUPS:            true,
			RequireIPP:             true,
			RequireNativeIPP:       true,
			SNMP:                   *snmp,
			SNMPQueried:            true,
			RequireSNMP:            true,
			EvalTime:               now,
			MaxSourceAge:           printer.DefaultMaxSourceAge,
			ConfiguredTrayCapacity: 150,
		})
		return res.ToContract(50, true, true, "")
	}

	t.Run("paper jam plus stopped queue consequence resolves to XG-101", func(t *testing.T) {
		cups := healthyIPP(printer.CapabilitySourceCUPSQueue)
		cups.State = printer.IPPPrinterStateStopped
		cups.RawState = "stopped"
		cups.RawReasons = []string{"media-jam-error"}
		cups.ParsedReasons = []printer.IPPPrinterReason{{Raw: "media-jam-error", Keyword: "media-jam", Severity: printer.SeverityError}}
		cups.PaperJam = true
		cups.HasHardwareFault = true

		ipp := healthyIPP(printer.CapabilitySourceNativeIPP)
		ipp.State = printer.IPPPrinterStateStopped
		ipp.RawState = "stopped"
		ipp.RawReasons = []string{"media-jam-error"}
		ipp.ParsedReasons = []printer.IPPPrinterReason{{Raw: "media-jam-error", Keyword: "media-jam", Severity: printer.SeverityError}}
		ipp.PaperJam = true
		ipp.HasHardwareFault = true

		snmp := healthySNMP()
		snmp.DeviceStatus = 5
		snmp.PrinterStatus = 1
		snmp.HasErrorFlags = true
		snmp.ErrorFlags.Jammed = true
		snmp.HasBlockingFault = true

		snap := eval(cups, ipp, snmp)
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresPaperJam {
			t.Fatalf("got %+v (blocking=%+v), want XG-101", p, snap.BlockingReasons)
		}
	})

	t.Run("standalone stopped queue resolves to XG-107", func(t *testing.T) {
		cups := healthyIPP(printer.CapabilitySourceCUPSQueue)
		cups.State = printer.IPPPrinterStateStopped
		cups.RawState = "stopped"
		cups.RawReasons = []string{"paused"}

		snap := eval(cups, healthyIPP(printer.CapabilitySourceNativeIPP), healthySNMP())
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresGenericHardwareFault {
			t.Fatalf("got %+v (blocking=%+v), want XG-107", p, snap.BlockingReasons)
		}
	})

	t.Run("confirmed empty toner with MARKER_EMPTY resolves to XG-103 Out of Toner", func(t *testing.T) {
		ipp := healthyIPP(printer.CapabilitySourceNativeIPP)
		ipp.State = printer.IPPPrinterStateStopped
		ipp.RawState = "stopped"
		ipp.RawReasons = []string{"marker-supply-empty-error"}
		ipp.ParsedReasons = []printer.IPPPrinterReason{{Raw: "marker-supply-empty-error", Keyword: "marker-supply-empty", Severity: printer.SeverityError}}
		ipp.MarkerEmpty = true
		ipp.HasHardwareFault = true

		snmp := healthySNMP()
		snmp.TonerKnown = true
		snmp.TonerPercent = 0

		snap := eval(healthyIPP(printer.CapabilitySourceCUPSQueue), ipp, snmp)
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresOutOfToner {
			t.Fatalf("got %+v (blocking=%+v), want XG-103", p, snap.BlockingReasons)
		}
	})

	t.Run("generic MARKER_EMPTY without confirmed toner exhaustion resolves to XG-107", func(t *testing.T) {
		ipp := healthyIPP(printer.CapabilitySourceNativeIPP)
		ipp.State = printer.IPPPrinterStateStopped
		ipp.RawState = "stopped"
		ipp.RawReasons = []string{"marker-supply-empty-error"}
		ipp.ParsedReasons = []printer.IPPPrinterReason{{Raw: "marker-supply-empty-error", Keyword: "marker-supply-empty", Severity: printer.SeverityError}}
		ipp.MarkerEmpty = true
		ipp.HasHardwareFault = true

		snmp := healthySNMP()
		snmp.DeviceStatus = 5
		snmp.PrinterStatus = 1
		snmp.TonerKnown = true
		snmp.TonerPercent = 45
		snmp.HasErrorFlags = true
		snmp.HasBlockingFault = true

		snap := eval(healthyIPP(printer.CapabilitySourceCUPSQueue), ipp, snmp)
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresGenericHardwareFault {
			t.Fatalf("got %+v (blocking=%+v), want XG-107", p, snap.BlockingReasons)
		}
	})

	t.Run("confirmed empty toner plus independent paper jam resolves to XG-108", func(t *testing.T) {
		ipp := healthyIPP(printer.CapabilitySourceNativeIPP)
		ipp.State = printer.IPPPrinterStateStopped
		ipp.RawState = "stopped"
		ipp.RawReasons = []string{"media-jam-error", "marker-supply-empty-error"}
		ipp.ParsedReasons = []printer.IPPPrinterReason{
			{Raw: "media-jam-error", Keyword: "media-jam", Severity: printer.SeverityError},
			{Raw: "marker-supply-empty-error", Keyword: "marker-supply-empty", Severity: printer.SeverityError},
		}
		ipp.PaperJam = true
		ipp.MarkerEmpty = true
		ipp.HasHardwareFault = true

		snmp := healthySNMP()
		snmp.TonerKnown = true
		snmp.TonerPercent = 0
		snmp.HasErrorFlags = true
		snmp.ErrorFlags.Jammed = true
		snmp.ErrorFlags.NoToner = true
		snmp.HasBlockingFault = true
		snmp.BlockingFaults = []contracts.HealthReason{{Code: "paper_jam", Source: "SNMP", Message: "paper jam"}}

		snap := eval(healthyIPP(printer.CapabilitySourceCUPSQueue), ipp, snmp)
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresMultiplePrinterFaults {
			t.Fatalf("got %+v (blocking=%+v), want XG-108", p, snap.BlockingReasons)
		}
	})

	t.Run("unknown toner level with MARKER_EMPTY resolves to XG-107", func(t *testing.T) {
		ipp := healthyIPP(printer.CapabilitySourceNativeIPP)
		ipp.State = printer.IPPPrinterStateStopped
		ipp.RawState = "stopped"
		ipp.RawReasons = []string{"marker-supply-empty-error"}
		ipp.ParsedReasons = []printer.IPPPrinterReason{{Raw: "marker-supply-empty-error", Keyword: "marker-supply-empty", Severity: printer.SeverityError}}
		ipp.MarkerEmpty = true
		ipp.HasHardwareFault = true

		snmp := healthySNMP()
		snmp.DeviceStatus = 5
		snmp.PrinterStatus = 1
		snmp.TonerKnown = false
		snmp.TonerPercent = -1
		snmp.HasErrorFlags = true
		snmp.HasBlockingFault = true

		snap := eval(healthyIPP(printer.CapabilitySourceCUPSQueue), ipp, snmp)
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p != errPresGenericHardwareFault {
			t.Fatalf("got %+v (blocking=%+v), want XG-107", p, snap.BlockingReasons)
		}
	})
}

func TestResolveJobErrorPresentation_ExecutionPaths(t *testing.T) {
	now := time.Now().UTC()
	healthy := healthyBaseSnapshot(now)

	t.Run("XG-401 download failed", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, false, true)
		if p != errPresDownloadFailed {
			t.Fatalf("got %+v, want %+v", p, errPresDownloadFailed)
		}
	})

	t.Run("XG-402 printing failed pre-submission", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, false, false)
		if p != errPresPreSubmissionFailed {
			t.Fatalf("got %+v, want %+v", p, errPresPreSubmissionFailed)
		}
	})

	t.Run("XG-403 printing interrupted post-submission", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, true, false)
		if p != errPresExecutionInterrupted {
			t.Fatalf("got %+v, want %+v", p, errPresExecutionInterrupted)
		}
	})

	t.Run("confirmed hardware fault overrides generic job failure", func(t *testing.T) {
		jam := healthyBaseSnapshot(now)
		jam.EvaluatedHealth = contracts.EvaluatedHealthFault
		jam.PaperJam = true
		p := resolveJobErrorPresentation(jam, true, true, false)
		if p != errPresPaperJam {
			t.Fatalf("got %+v, want %+v", p, errPresPaperJam)
		}
	})

	t.Run("actual effective recovery barrier snapshot resolves to XG-202", func(t *testing.T) {
		recov := healthyBaseSnapshot(now)
		recov.Online = false
		recov.State = "ERROR"
		recov.EvaluatedHealth = contracts.EvaluatedHealthFault
		recov.ErrorMessage = "recovering from printer fault (1/3 verified healthy cycles): paper feed jam detected in printer"
		recov.BlockingReasons = []contracts.HealthReason{{
			Code:    "recovery_barrier_active",
			Source:  "spooler",
			Message: recov.ErrorMessage,
		}}
		p := resolveJobErrorPresentation(recov, true, true, false)
		if p != errPresRecoveryBarrier {
			t.Fatalf("got %+v, want %+v", p, errPresRecoveryBarrier)
		}
	})
}

func TestRenderScreen_DistinguishesDifferentErrorCodesWithSharedText(t *testing.T) {
	var rendered []ui_ipc.ScreenState
	client := &Client{
		cfg: ClientConfig{
			ScreenSink: func(*image.RGBA) error { return nil },
		},
	}

	if err := client.renderScreen(errPresTelemetryUnverified.screenState()); err != nil {
		t.Fatalf("first renderScreen failed: %v", err)
	}
	// Identical code + text is suppressed
	if err := client.renderScreen(errPresTelemetryUnverified.screenState()); err != nil {
		t.Fatalf("duplicate renderScreen failed: %v", err)
	}
	// Different code (XG-203 vs XG-201) sharing Temporarily Unavailable text must NOT be suppressed
	if err := client.renderScreen(errPresUnknownPaperInventory.screenState()); err != nil {
		t.Fatalf("second-code renderScreen failed: %v", err)
	}

	rendered = client.RenderHistory()
	if len(rendered) != 2 {
		t.Fatalf("expected 2 rendered ModeError states (XG-201 then XG-203), got %d: %+v", len(rendered), rendered)
	}
	if rendered[0].ErrorCode != ErrCodeTelemetryUnverified || rendered[1].ErrorCode != ErrCodeUnknownPaperInventory {
		t.Fatalf("unexpected error codes rendered: %+v", rendered)
	}
}
