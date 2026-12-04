package spooler

import (
	"strings"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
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
	combined := strings.ToLower(p.Title + " " + p.Description + " " + p.Instruction)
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
	if p.Instruction != "Please try again later." {
		t.Fatalf("unexpected instruction %q, want %q", p.Instruction, "Please try again later.")
	}
}

func TestResolveServiceErrorPresentation_ApprovedCatalogue(t *testing.T) {
	now := time.Now().UTC()

	t.Run("paper jam", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Paper Jam" || p.Description != "A paper jam has been detected inside the printer." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("out of paper", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperTrayStatus = "EMPTY"
		snap.EstimatedSheets = 0
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Out of Paper" || p.Description != "The printer has run out of paper." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("toner empty confirmed", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.TonerLevelKnown = true
		snap.TonerLevelPercent = 0
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Toner Empty" || p.Description != "The printer has run out of toner." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("generic marker supply fault does not claim toner empty", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.BlockingReasons = []contracts.HealthReason{{Code: "MARKER_EMPTY", Source: "SNMP", Message: "marker supply"}}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Error" || p.Description != "The printer has encountered a technical issue." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("printer offline", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.Online = false
		snap.State = "OFFLINE"
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Offline" || p.Description != "The printer is currently disconnected." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("output tray full", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.OutputBinFull = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Output Tray Full" || p.Description != "The printer output tray is full." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("cover open uses generic printer unavailable", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.CoverOpen = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Unavailable" || p.Description != "The printer is temporarily unable to print." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("generic unknown technical fault uses printer error", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.State = "ERROR"
		snap.BlockingReasons = []contracts.HealthReason{{Code: "HARDWARE_ERROR", Source: "SNMP"}}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Error" || p.Description != "The printer has encountered a technical issue." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("duplicate observations of same fault keep specific title", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		snap.BlockingReasons = []contracts.HealthReason{
			{Code: "PAPER_JAM", Source: "SNMP"},
			{Code: "paper_jam", Source: "IPP"},
			{Code: "PAPER_JAM", Source: "CUPS"},
		}
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Paper Jam" {
			t.Fatalf("expected duplicate observations of paper jam to stay Paper Jam, got %+v", p)
		}
	})

	t.Run("multiple distinct simultaneous faults use printer unavailable", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
		snap.PaperJam = true
		snap.OutputBinFull = true
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Unavailable" || p.Description != "The printer is temporarily unable to print." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("unknown paper supply uses temporarily unavailable not out of paper", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.PaperTrayStatus = "UNKNOWN"
		snap.InventoryCalibrated = false
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p.Title != "Temporarily Unavailable" || p.Description != "Printing is temporarily unavailable." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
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

	t.Run("cloud connection lost", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		p := resolveServiceErrorPresentation(snap, true, false, false, now)
		if p.Title != "Connection Lost" || p.Description != "Unable to connect to XeroxGo services." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("persistence blocked uses system error", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		p := resolveServiceErrorPresentation(snap, false, false, true, now)
		if p.Title != "System Error" || p.Description != "The machine has encountered a technical issue." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("recovery barrier and unverified telemetry use temporarily unavailable", func(t *testing.T) {
		snap := healthyBaseSnapshot(now)
		snap.BlockingReasons = []contracts.HealthReason{{Code: "recovery_barrier_active"}}
		p := resolveServiceErrorPresentation(snap, false, false, false, now)
		if p.Title != "Temporarily Unavailable" {
			t.Fatalf("got %+v", p)
		}

		unverified := healthyBaseSnapshot(now)
		unverified.EvaluatedHealth = contracts.EvaluatedHealthUnverified
		p2 := resolveServiceErrorPresentation(unverified, false, false, false, now)
		if p2.Title != "Temporarily Unavailable" {
			t.Fatalf("got %+v", p2)
		}
	})

	t.Run("actual effective recovery barrier snapshot with ERROR state and active hardware fault barrier", func(t *testing.T) {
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
		if p.Title != "Temporarily Unavailable" || p.Description != "Printing is temporarily unavailable." {
			t.Fatalf("expected Temporarily Unavailable for active recovery barrier snapshot, got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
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
			DeviceStatus:           2, // running
			PrinterStatus:          3, // idle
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

	t.Run("paper jam plus stopped queue consequence resolves to Paper Jam", func(t *testing.T) {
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
		if p.Title != "Paper Jam" {
			t.Fatalf("expected Paper Jam (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("standalone stopped queue without specific diagnosis resolves to Printer Error", func(t *testing.T) {
		cups := healthyIPP(printer.CapabilitySourceCUPSQueue)
		cups.State = printer.IPPPrinterStateStopped
		cups.RawState = "stopped"
		cups.RawReasons = []string{"paused"}

		snap := eval(cups, healthyIPP(printer.CapabilitySourceNativeIPP), healthySNMP())
		p := resolveServiceErrorPresentation(snap, false, true, false, now)
		if p.Title != "Printer Error" {
			t.Fatalf("expected Printer Error for standalone stopped queue (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("confirmed empty toner with MARKER_EMPTY evidence resolves to Toner Empty", func(t *testing.T) {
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
		if p.Title != "Toner Empty" {
			t.Fatalf("expected Toner Empty (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("generic MARKER_EMPTY without confirmed toner exhaustion resolves to Printer Error", func(t *testing.T) {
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
		if p.Title != "Printer Error" {
			t.Fatalf("expected Printer Error for generic MARKER_EMPTY (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("confirmed empty toner plus independent paper jam resolves to Printer Unavailable", func(t *testing.T) {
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
		if p.Title != "Printer Unavailable" {
			t.Fatalf("expected Printer Unavailable for simultaneous toner empty + jam (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("unknown toner level with MARKER_EMPTY does not claim Toner Empty", func(t *testing.T) {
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
		if p.Title != "Printer Error" {
			t.Fatalf("expected Printer Error when toner level unknown (blocking=%+v), got %+v", snap.BlockingReasons, p)
		}
		assertNoMisleadingCopy(t, p)
	})
}

func TestResolveJobErrorPresentation_ExecutionPaths(t *testing.T) {
	now := time.Now().UTC()
	healthy := healthyBaseSnapshot(now)

	t.Run("download failed", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, false, true)
		if p.Title != "Download Failed" || p.Description != "Unable to download your document for printing." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("printing failed pre-submission", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, false, false)
		if p.Title != "Printing Failed" || p.Description != "Your print job could not be completed." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("printing interrupted post-submission", func(t *testing.T) {
		p := resolveJobErrorPresentation(healthy, false, true, false)
		if p.Title != "Printing Interrupted" || p.Description != "Your print job was interrupted before completion." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})

	t.Run("confirmed hardware fault overrides generic job failure", func(t *testing.T) {
		jam := healthyBaseSnapshot(now)
		jam.EvaluatedHealth = contracts.EvaluatedHealthFault
		jam.PaperJam = true
		p := resolveJobErrorPresentation(jam, true, true, false)
		if p.Title != "Paper Jam" || p.Description != "A paper jam has been detected inside the printer." {
			t.Fatalf("got %+v", p)
		}
		assertNoMisleadingCopy(t, p)
	})
}
