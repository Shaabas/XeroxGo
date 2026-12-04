package spooler

import (
	"strings"
	"testing"
	"time"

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
