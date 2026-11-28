package printer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestCanonicalCUPSIPP_ReconciliationCoverage(t *testing.T) {
	now := time.Now().UTC()

	healthySNMP := EvaluateSNMPProbe(&SNMPProbeResult{
		TargetHost: "10.42.0.210",
		Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 3}},
		Supplies:   []SNMPSupply{{Index: "1.1", Description: "Black", Class: 3, Type: 3, Unit: 19, MaxCapacity: 100, Level: 85}},
	}, 120, now)

	healthyNativeIPP := IPPPrinterStateResult{
		Source:            CapabilitySourceNativeIPP,
		Queue:             "HPTank",
		TargetURI:         "ipp://10.42.0.210:631/ipp/print",
		State:             IPPPrinterStateIdle,
		RawState:          "idle",
		AcceptingJobs:     AcceptingJobsAccepting,
		EndpointReachable: true,
		QueueAccessible:   true,
		ObservedAt:        now,
	}

	mkCUPS := func(body string) IPPPrinterStateResult {
		res := ParseIPPPrinterStateWithSource([]byte(body), CapabilitySourceCUPSQueue, "HPTank", "ipp://localhost:631/printers/HPTank")
		res.EndpointReachable = true
		res.QueueAccessible = true
		res.ObservedAt = now
		return res
	}

	eval := func(cups IPPPrinterStateResult, ipp IPPPrinterStateResult, snmp SNMPObservation) ReconciledHealthResult {
		return EvaluateCanonicalPrinterHealth(CanonicalHealthInput{
			CUPSState:        &cups,
			CUPSQueried:      true,
			IPP:              ipp,
			RequireNativeIPP: true,
			SNMP:             snmp,
			SNMPQueried:      true,
			RequireCUPS:      true,
			RequireIPP:       true,
			RequireSNMP:      true,
			EvalTime:         now,
		})
	}

	t.Run("Valid_idle_and_processing_CUPS_observations", func(t *testing.T) {
		idleRes := eval(mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), healthyNativeIPP, healthySNMP)
		if idleRes.EvaluatedHealth != contracts.EvaluatedHealthHealthy || idleRes.EffectiveState != "IDLE" || idleRes.LocalCUPSAdmission != contracts.AcceptingJobsAccepting {
			t.Fatalf("unexpected idle result: %+v", idleRes)
		}

		procIPP := healthyNativeIPP
		procIPP.State = IPPPrinterStateProcessing
		procSNMP := EvaluateSNMPProbe(&SNMPProbeResult{
			TargetHost: "10.42.0.210",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 4}},
			Supplies:   []SNMPSupply{{Index: "1.1", Description: "Black", Class: 3, Type: 3, Unit: 19, MaxCapacity: 100, Level: 85}},
		}, 120, now)
		procRes := eval(mkCUPS("printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), procIPP, procSNMP)
		if procRes.EvaluatedHealth != contracts.EvaluatedHealthHealthy || procRes.EffectiveState != "PRINTING" {
			t.Fatalf("unexpected processing result: %+v", procRes)
		}
	})

	t.Run("Stopped_CUPS_queue_produces_FAULT", func(t *testing.T) {
		res := eval(mkCUPS("printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = paused\n"), healthyNativeIPP, healthySNMP)
		if res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.Online {
			t.Fatalf("expected FAULT for stopped CUPS queue, got %s online=%v", res.EvaluatedHealth, res.Online)
		}
	})

	t.Run("Local_CUPS_non_acceptance_during_healthy_PRINTING_does_not_overwrite_NativeIPPAdmission", func(t *testing.T) {
		procIPP := healthyNativeIPP
		procIPP.State = IPPPrinterStateProcessing
		procIPP.AcceptingJobs = AcceptingJobsAccepting
		procSNMP := EvaluateSNMPProbe(&SNMPProbeResult{
			TargetHost: "10.42.0.210",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 4}},
			Supplies:   []SNMPSupply{{Index: "1.1", Description: "Black", Class: 3, Type: 3, Unit: 19, MaxCapacity: 100, Level: 85}},
		}, 120, now)
		res := eval(mkCUPS("printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = false\nprinter-state-reasons (keyword) = none\n"), procIPP, procSNMP)
		if res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "PRINTING" {
			t.Fatalf("expected HEALTHY PRINTING, got %s %s faults=%v", res.EvaluatedHealth, res.EffectiveState, res.BlockingFaults)
		}
		if res.LocalCUPSAdmission != contracts.AcceptingJobsNotAccepting {
			t.Fatalf("expected LocalCUPSAdmission=NOT_ACCEPTING, got %s", res.LocalCUPSAdmission)
		}
		if res.NativeIPPAdmission != contracts.AcceptingJobsAccepting {
			t.Fatalf("expected NativeIPPAdmission=ACCEPTING preserved, got %s", res.NativeIPPAdmission)
		}
	})

	t.Run("Explicit_media_jam_error_and_simultaneous_faults_preserved", func(t *testing.T) {
		jamRes := eval(mkCUPS("printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), healthyNativeIPP, healthySNMP)
		if jamRes.EvaluatedHealth != contracts.EvaluatedHealthFault || !jamRes.PaperJam {
			t.Fatalf("expected FAULT+PaperJam, got %s jam=%v", jamRes.EvaluatedHealth, jamRes.PaperJam)
		}
		if len(jamRes.Contradictions) == 0 {
			t.Fatal("expected source disagreement recorded when CUPS reports jam and SNMP does not")
		}

		simRes := eval(mkCUPS("printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-jam-error,cover-open-error,media-empty-error\n"), healthyNativeIPP, healthySNMP)
		if !simRes.PaperJam || !simRes.CoverOpen || simRes.PaperTrayStatus != "EMPTY" {
			t.Fatalf("expected simultaneous jam, cover-open, media-empty preserved, got jam=%v cover=%v tray=%s", simRes.PaperJam, simRes.CoverOpen, simRes.PaperTrayStatus)
		}
		if len(simRes.RawCUPSReasons) != 3 {
			t.Fatalf("expected 3 raw CUPS reasons preserved, got %v", simRes.RawCUPSReasons)
		}
	})

	t.Run("Native_IPP_or_SNMP_jam_with_healthy_CUPS_remains_blocking", func(t *testing.T) {
		cupsHealthy := mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
		ippJam := healthyNativeIPP
		ippJam.ParsedReasons = []IPPPrinterReason{{Raw: "media-jam-error", Keyword: "media-jam", Severity: SeverityError}}
		ippJam.PaperJam = true
		if r := eval(cupsHealthy, ippJam, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthFault || !r.PaperJam {
			t.Fatalf("expected FAULT on native IPP jam, got %s", r.EvaluatedHealth)
		}

		snmpJam := EvaluateSNMPProbe(&SNMPProbeResult{
			TargetHost: "10.42.0.210",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 5, Status: 1, ErrorFlags: PrinterErrorFlags{Jammed: true}}},
			Supplies:   []SNMPSupply{{Index: "1.1", Description: "Black", Class: 3, Type: 3, Unit: 19, MaxCapacity: 100, Level: 85}},
		}, 120, now)
		if r := eval(cupsHealthy, healthyNativeIPP, snmpJam); r.EvaluatedHealth != contracts.EvaluatedHealthFault || !r.PaperJam {
			t.Fatalf("expected FAULT on SNMP jam, got %s", r.EvaluatedHealth)
		}
	})

	t.Run("Nonblocking_error_like_text_vs_genuine_blocking_reason", func(t *testing.T) {
		nonBlock := eval(mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = custom-error-info-report\n"), healthyNativeIPP, healthySNMP)
		if nonBlock.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
			t.Fatalf("expected HEALTHY for nonblocking -report reason, got %s faults=%v", nonBlock.EvaluatedHealth, nonBlock.BlockingFaults)
		}

		genBlock := eval(mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = fuser-over-temp-error\n"), healthyNativeIPP, healthySNMP)
		if genBlock.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("expected FAULT for genuine blocking reason fuser-over-temp-error, got %s", genBlock.EvaluatedHealth)
		}
	})

	t.Run("Empty_malformed_failed_wrong_source_and_expired_CUPS_evidence", func(t *testing.T) {
		// QueryIPPPrinterState failure
		failRes, err := QueryIPPPrinterState(context.Background(), func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return nil, errors.New("connection refused")
		}, "HPTank")
		if err == nil || failRes.EndpointReachable {
			t.Fatalf("expected error on ipptool failure, got err=%v", err)
		}
		if r := eval(failRes, healthyNativeIPP, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified {
			t.Fatalf("expected UNVERIFIED on failed CUPS query, got %s", r.EvaluatedHealth)
		}

		// Empty/malformed output
		emptyRes, _ := QueryIPPPrinterState(context.Background(), func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return []byte("garbage text"), nil
		}, "HPTank")
		if r := eval(emptyRes, healthyNativeIPP, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified {
			t.Fatalf("expected UNVERIFIED on malformed CUPS IPP output, got %s", r.EvaluatedHealth)
		}

		// Wrong source (NATIVE_IPP passed as CUPSState)
		wrongSrc := healthyNativeIPP
		if r := eval(wrongSrc, healthyNativeIPP, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified {
			t.Fatalf("expected UNVERIFIED on wrong-source CUPSState, got %s", r.EvaluatedHealth)
		}

		// Expired CUPS observation
		expired := mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n")
		expired.ObservedAt = now.Add(-15 * time.Second)
		if r := eval(expired, healthyNativeIPP, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified {
			t.Fatalf("expected UNVERIFIED on expired CUPS evidence, got %s", r.EvaluatedHealth)
		}

		// Source attribution preserved
		jam := eval(mkCUPS("printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), healthyNativeIPP, healthySNMP)
		if jam.SourceAttribution.CUPS.State != "stopped" || len(jam.SourceAttribution.CUPS.Faults) == 0 || !strings.Contains(jam.SourceAttribution.CUPS.Faults[0], "media-jam-error") {
			t.Fatalf("expected CUPS source attribution & raw reason preserved, got %+v", jam.SourceAttribution.CUPS)
		}
	})

	t.Run("Missing_state_with_valid_acceptance_is_UNVERIFIED_and_empty_enum_rejected", func(t *testing.T) {
		missingState := mkCUPS("printer-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
		res := eval(missingState, healthyNativeIPP, healthySNMP)
		if res.EvaluatedHealth != contracts.EvaluatedHealthUnverified || res.EffectiveState != "UNKNOWN" {
			t.Fatalf("expected UNVERIFIED+UNKNOWN for missing CUPS operational state, got %s %s", res.EvaluatedHealth, res.EffectiveState)
		}

		emptyEnum := IPPPrinterStateResult{
			Source:            CapabilitySourceCUPSQueue,
			Queue:             "HPTank",
			AcceptingJobs:     AcceptingJobsStatus(""),
			EndpointReachable: true,
			QueueAccessible:   true,
			ObservedAt:        now,
		}
		if emptyEnum.HasRecognizedStateAttributes() {
			t.Fatal("expected HasRecognizedStateAttributes false for empty AcceptingJobs enum")
		}
		if r := eval(emptyEnum, healthyNativeIPP, healthySNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified {
			t.Fatalf("expected UNVERIFIED for empty enum IPP result, got %s", r.EvaluatedHealth)
		}
	})

	t.Run("Missing_state_with_explicit_media_jam_error_remains_blocking", func(t *testing.T) {
		jamMissingState := mkCUPS("printer-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n")
		res := eval(jamMissingState, healthyNativeIPP, healthySNMP)
		if res.EvaluatedHealth != contracts.EvaluatedHealthFault || !res.PaperJam {
			t.Fatalf("expected FAULT+PaperJam when missing state has media-jam-error, got %s jam=%v", res.EvaluatedHealth, res.PaperJam)
		}
	})

	t.Run("Unrelated_critical_reasons_with_cover_or_jam_substrings_are_preserved", func(t *testing.T) {
		res := eval(mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = custom-cover-sensor-calibration-error,rear-jam-door-interlock-error\n"), healthyNativeIPP, healthySNMP)
		if res.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("expected FAULT, got %s", res.EvaluatedHealth)
		}
		joined := strings.Join(res.BlockingFaults, " | ")
		if !strings.Contains(joined, "custom-cover-sensor-calibration-error") || !strings.Contains(joined, "rear-jam-door-interlock-error") {
			t.Fatalf("expected both unrelated critical reasons preserved without substring filtering, got %v", res.BlockingFaults)
		}
	})

	t.Run("Missing_or_invalid_CUPS_state_with_SNMP_WARMING_UP_is_UNVERIFIED_while_IDLE_WARMING_UP_is_HEALTHY", func(t *testing.T) {
		warmingSNMP := EvaluateSNMPProbe(&SNMPProbeResult{
			TargetHost: "10.42.0.210",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 3, Status: 1}}, // warning/warming_up
			Supplies:   []SNMPSupply{{Index: "1.1", Description: "Black", Class: 3, Type: 3, Unit: 19, MaxCapacity: 100, Level: 85}},
		}, 120, now)
		warmingSNMP.Health.Online = true
		warmingSNMP.Health.State = "WARMING_UP"

		// Missing CUPS operational state + SNMP WARMING_UP -> UNVERIFIED (never HEALTHY)
		missingCUPS := mkCUPS("printer-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
		if r := eval(missingCUPS, healthyNativeIPP, warmingSNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified || r.EffectiveState != "UNKNOWN" {
			t.Fatalf("expected UNVERIFIED+UNKNOWN for missing CUPS state with SNMP WARMING_UP, got %s %s", r.EvaluatedHealth, r.EffectiveState)
		}

		// Invalid/unrecognized CUPS operational state + SNMP WARMING_UP -> UNVERIFIED
		invalidCUPS := mkCUPS("printer-state (enum) = 999\nprinter-is-accepting-jobs (boolean) = true\n")
		if r := eval(invalidCUPS, healthyNativeIPP, warmingSNMP); r.EvaluatedHealth != contracts.EvaluatedHealthUnverified || r.EffectiveState != "UNKNOWN" {
			t.Fatalf("expected UNVERIFIED+UNKNOWN for invalid CUPS state with SNMP WARMING_UP, got %s %s", r.EvaluatedHealth, r.EffectiveState)
		}

		// Known CUPS IDLE + SNMP WARMING_UP -> HEALTHY + WARMING_UP preserved
		idleCUPS := mkCUPS("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
		if r := eval(idleCUPS, healthyNativeIPP, warmingSNMP); r.EvaluatedHealth != contracts.EvaluatedHealthHealthy || r.EffectiveState != "WARMING_UP" {
			t.Fatalf("expected HEALTHY+WARMING_UP for known CUPS IDLE + SNMP WARMING_UP, got %s %s", r.EvaluatedHealth, r.EffectiveState)
		}
	})
}
