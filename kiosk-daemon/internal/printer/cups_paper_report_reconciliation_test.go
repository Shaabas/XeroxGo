package printer

import (
	"strings"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func buildHealthySNMPObs(now time.Time, trayLevel int, trayLevelKnown bool, hasErrorFlags bool, errFlags PrinterErrorFlags) SNMPObservation {
	var errRaw []byte
	if hasErrorFlags {
		errRaw = []byte{0x00}
	}
	probe := &SNMPProbeResult{
		TargetHost: "127.0.0.1",
		Printers: []SNMPPrinterDevice{
			{
				Index:        "1",
				DeviceStatus: 2, // running
				Status:       3, // idle
				ErrorRaw:     errRaw,
				ErrorFlags:   errFlags,
			},
		},
		Inputs: []SNMPInputTray{
			{
				Index:         "1.1",
				Name:          "Tray 1",
				MaxCapacity:   150,
				CurrentLevel:  int64(trayLevel),
				LevelKnown:    trayLevelKnown,
				CapacityKnown: true,
			},
		},
	}
	return EvaluateSNMPProbe(probe, 150, now)
}

func buildCUPSStateFromRaw(now time.Time, rawIPP string) IPPPrinterStateResult {
	res := ParseIPPPrinterStateWithSource([]byte(rawIPP), CapabilitySourceCUPSQueue, "XeroxGoHP1020wEmu", "ipp://localhost:631/printers/XeroxGoHP1020wEmu")
	res.EndpointReachable = true
	res.QueueAccessible = true
	res.ObservedAt = now
	return res
}

func buildNativeIPPFromRaw(now time.Time, rawIPP string) IPPPrinterStateResult {
	res := ParseIPPPrinterStateWithSource([]byte(rawIPP), CapabilitySourceNativeIPP, "XeroxGoHP1020wEmu", "ipp://localhost:18631/ipp/print")
	res.EndpointReachable = true
	res.QueueAccessible = true
	res.ObservedAt = now
	return res
}

func evalCanonical3Source(now time.Time, cups *IPPPrinterStateResult, ipp IPPPrinterStateResult, snmp SNMPObservation) ReconciledHealthResult {
	return EvaluateCanonicalPrinterHealth(CanonicalHealthInput{
		CUPSState:              cups,
		CUPSQueried:            true,
		IPP:                    ipp,
		RequireCUPS:            true,
		RequireIPP:             true,
		RequireNativeIPP:       true,
		SNMP:                   snmp,
		SNMPQueried:            true,
		RequireSNMP:            true,
		EvalTime:               now,
		MaxSourceAge:           DefaultMaxSourceAge,
		ConfiguredTrayCapacity: 150,
	})
}

func TestCanonicalEvaluator_RetainedCUPSPaperReportReconciliation(t *testing.T) {
	now := time.Now().UTC()
	cups := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
	ipp := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
	snmp := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})

	res := evalCanonical3Source(now, &cups, ipp, snmp)
	if res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !res.IsReady() {
		t.Fatalf("expected HEALTHY/ready when retained CUPS media-*-report is contradicted by fresh native IPP none and SNMP tray=150, got health=%s state=%s online=%v blocking=%+v",
			res.EvaluatedHealth, res.EffectiveState, res.Online, res.BlockingReasons)
	}
	if res.PaperTrayStatus != "OK" {
		t.Fatalf("expected PaperTrayStatus=OK, got %s", res.PaperTrayStatus)
	}
	if len(res.RawCUPSReasons) != 2 || res.RawCUPSReasons[0] != "media-empty-report" || res.RawCUPSReasons[1] != "media-needed-report" {
		t.Fatalf("expected RawCUPSReasons preserved, got %v", res.RawCUPSReasons)
	}
	foundContradiction := false
	for _, d := range res.DiagnosticDetails {
		if d.Category == CategoryContradiction && d.Severity == "NONBLOCKING" && d.Source == SourceCUPS && strings.Contains(d.Message, "media-empty-report") {
			foundContradiction = true
			break
		}
	}
	if !foundContradiction {
		t.Fatalf("expected nonblocking contradiction diagnostic for retained CUPS paper-report reasons, got %+v", res.DiagnosticDetails)
	}

	// Execution-safety barriers (unresolved physical output / pending outcome sync) must still block admission.
	for _, blockReason := range []string{"unresolved_physical_output", "pending_outcome_sync"} {
		contract := res.ToContract(150, true, false, blockReason)
		if contract.EvaluatedHealth == contracts.EvaluatedHealthHealthy && contract.ExecutionSafe {
			t.Fatalf("expected execution safety barrier %q to keep ExecutionSafe == false", blockReason)
		}
	}
}

func TestCanonicalEvaluator_ExplicitVsMissingOrMalformedIPPReasons(t *testing.T) {
	now := time.Now().UTC()
	cups := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
	snmp := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})

	// 1. Explicit none -> valid and allows override
	ippExplicit := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
	if !ippExplicit.StateReasonsPresent || !ippExplicit.StateReasonsValid {
		t.Fatalf("expected StateReasonsPresent=true and StateReasonsValid=true for explicit none")
	}
	if res := evalCanonical3Source(now, &cups, ippExplicit, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy {
		t.Fatalf("expected HEALTHY with explicit none, got %s", res.EvaluatedHealth)
	}

	// 2. Missing printer-state-reasons -> must NOT be interpreted as explicit none
	ippMissing := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n")
	if ippMissing.StateReasonsPresent || ippMissing.StateReasonsValid {
		t.Fatalf("expected StateReasonsPresent=false and StateReasonsValid=false when omitted")
	}
	if res := evalCanonical3Source(now, &cups, ippMissing, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT when native IPP reasons are missing, got %s", res.EvaluatedHealth)
	}

	// 3. Malformed empty printer-state-reasons -> must NOT be interpreted as explicit none
	ippEmpty := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = \n")
	if ippEmpty.StateReasonsValid {
		t.Fatalf("expected StateReasonsValid=false for empty printer-state-reasons")
	}
	if res := evalCanonical3Source(now, &cups, ippEmpty, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT when native IPP reasons are empty/malformed, got %s", res.EvaluatedHealth)
	}

	// 4. Contradictory "none" paired with a real reason -> must NOT be interpreted as explicit none
	ippContradictory := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = none,media-low-warning\n")
	if ippContradictory.StateReasonsValid {
		t.Fatalf("expected StateReasonsValid=false when none is paired with another reason")
	}
	if res := evalCanonical3Source(now, &cups, ippContradictory, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthFault {
		t.Fatalf("expected FAULT when native IPP reasons are malformed/contradictory, got %s", res.EvaluatedHealth)
	}

	// 5. Trailing/empty comma-separated element (which splitIPPValuesWithQuotes discards) -> must NOT qualify
	for _, badRaw := range []string{
		"printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = none,\n",
		"printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = ,none\n",
		"printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = bad reason\n",
	} {
		badIPP := buildNativeIPPFromRaw(now, badRaw)
		if badIPP.StateReasonsValid {
			t.Fatalf("expected StateReasonsValid=false for malformed native IPP reasons %q", badRaw)
		}
		if res := evalCanonical3Source(now, &cups, badIPP, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("expected FAULT for malformed native IPP reasons %q, got %s", badRaw, res.EvaluatedHealth)
		}
	}

	// 6. Malformed CUPS reasons (empty comma-separated element or contradictory none) -> must NOT qualify
	for _, badCUPSRaw := range []string{
		"printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,,media-needed-report\n",
		"printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = none,media-empty-report\n",
	} {
		badCUPS := buildCUPSStateFromRaw(now, badCUPSRaw)
		if badCUPS.StateReasonsValid {
			t.Fatalf("expected StateReasonsValid=false for malformed CUPS reasons %q", badCUPSRaw)
		}
		if res := evalCanonical3Source(now, &badCUPS, ippExplicit, snmp); res.EvaluatedHealth != contracts.EvaluatedHealthFault {
			t.Fatalf("expected FAULT for malformed CUPS reasons %q, got %s", badCUPSRaw, res.EvaluatedHealth)
		}
	}
}

func TestCanonicalEvaluator_RetainedCUPSPaperReportProcessingTransitions(t *testing.T) {
	now := time.Now().UTC()
	mkSNMP := func(status int64) SNMPObservation {
		probe := &SNMPProbeResult{
			TargetHost: "127.0.0.1",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: int(status), ErrorRaw: []byte{0x00}}},
			Inputs:     []SNMPInputTray{{Index: "1.1", MaxCapacity: 150, CurrentLevel: 150, LevelKnown: true, CapacityKnown: true}},
		}
		return EvaluateSNMPProbe(probe, 150, now)
	}

	cases := []struct {
		name           string
		cupsState      string
		ippState       string
		snmpStatus     int64
		wantEffState   string
		wantDiagSubstr string
	}{
		{
			name:           "trial1_and_2_post_submit_cups_processing_ipp_idle_snmp_idle",
			cupsState:      "processing",
			ippState:       "idle",
			snmpStatus:     3,
			wantEffState:   "PRINTING",
			wantDiagSubstr: "cups=processing",
		},
		{
			name:           "mixed_cups_processing_ipp_processing_snmp_idle",
			cupsState:      "processing",
			ippState:       "processing",
			snmpStatus:     3,
			wantEffState:   "PRINTING",
			wantDiagSubstr: "state=processing",
		},
		{
			name:           "mixed_cups_idle_ipp_processing_snmp_printing",
			cupsState:      "idle",
			ippState:       "processing",
			snmpStatus:     4,
			wantEffState:   "IDLE",
			wantDiagSubstr: "state=PRINTING",
		},
		{
			name:           "all_processing_printing",
			cupsState:      "processing",
			ippState:       "processing",
			snmpStatus:     4,
			wantEffState:   "PRINTING",
			wantDiagSubstr: "state=PRINTING",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := buildCUPSStateFromRaw(now, "printer-state (enum) = "+tc.cupsState+"\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
			i := buildNativeIPPFromRaw(now, "printer-state (enum) = "+tc.ippState+"\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
			s := mkSNMP(tc.snmpStatus)

			res := evalCanonical3Source(now, &c, i, s)
			if res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !res.Online || len(res.BlockingReasons) > 0 {
				t.Fatalf("%s: expected HEALTHY/online, got health=%s state=%s online=%v blocking=%+v", tc.name, res.EvaluatedHealth, res.EffectiveState, res.Online, res.BlockingReasons)
			}
			if res.EffectiveState != tc.wantEffState {
				t.Fatalf("%s: expected EffectiveState=%s, got %s", tc.name, tc.wantEffState, res.EffectiveState)
			}
			found := false
			for _, d := range res.DiagnosticDetails {
				if d.Category == CategoryContradiction && d.Severity == "NONBLOCKING" && strings.Contains(d.Message, tc.wantDiagSubstr) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected diagnostic containing %q, got %+v", tc.name, tc.wantDiagSubstr, res.DiagnosticDetails)
			}
		})
	}
}

func TestCanonicalEvaluator_RetainedCUPSPaperReportNegativeCases(t *testing.T) {
	now := time.Now().UTC()
	baseCUPS := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n"
	baseIPP := "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"

	cases := []struct {
		name           string
		build          func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation)
		wantNotHealthy bool
		wantHealth     contracts.EvaluatedHealthStatus
	}{
		{
			name: "native_ipp_media_empty_despite_healthy_snmp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "snmp_paper_empty_despite_healthy_native_ipp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 0, true, true, PrinterErrorFlags{NoPaper: true})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "missing_snmp_error_flags",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, false, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "unknown_hardware_tray_level",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, -2, false, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "zero_hardware_tray_level",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 0, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "wrong_source_native_ipp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				i.Source = CapabilitySourceCUPSQueue
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "stale_native_ipp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now.Add(-2*DefaultMaxSourceAge), baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "stale_snmp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now.Add(-2*DefaultMaxSourceAge), 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "missing_native_ipp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, baseCUPS)
				i := IPPPrinterStateResult{}
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "stopped_cups_queue",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = stopped\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "nonaccepting_cups_queue",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = false\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "genuine_depletion_during_processing_native_ipp",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				s := buildHealthySNMPObs(now, 0, true, true, PrinterErrorFlags{NoPaper: true})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "genuine_depletion_during_processing_snmp_nopaper",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-needed-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				probe := &SNMPProbeResult{
					TargetHost: "127.0.0.1",
					Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 4, ErrorRaw: []byte{0x40}, ErrorFlags: PrinterErrorFlags{NoPaper: true}}},
					Inputs:     []SNMPInputTray{{Index: "1.1", MaxCapacity: 150, CurrentLevel: 0, LevelKnown: true, CapacityKnown: true}},
				}
				s := EvaluateSNMPProbe(probe, 150, now)
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "simultaneous_unrelated_critical_cups_fault_jam",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,media-jam-report\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "cups_media_empty_error_severity_still_blocks",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-error\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "cups_input_tray_missing_report_still_blocks",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = input-tray-missing-report\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
		{
			name: "existing_cover_open_fault_still_blocks",
			build: func() (*IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = cover-open-error\n")
				i := buildNativeIPPFromRaw(now, baseIPP)
				s := buildHealthySNMPObs(now, 150, true, true, PrinterErrorFlags{})
				return &c, i, s
			},
			wantHealth: contracts.EvaluatedHealthFault,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, i, s := tc.build()
			res := evalCanonical3Source(now, c, i, s)
			if res.EvaluatedHealth != tc.wantHealth || res.IsReady() {
				t.Fatalf("%s: expected health=%s and IsReady()==false, got health=%s state=%s online=%v blocking=%+v",
					tc.name, tc.wantHealth, res.EvaluatedHealth, res.EffectiveState, res.Online, res.BlockingReasons)
			}
		})
	}
}

func TestCanonicalEvaluator_PhysicalHPRetainedCUPSPaperReportRecovery(t *testing.T) {
	now := time.Now().UTC()

	// Exact verified physical HP LaserJet Tank 1020w telemetry combination
	t.Run("exact_physical_hp_telemetry_minus3_and_harmless_reasons", func(t *testing.T) {
		cups := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,wifi-not-configured-report,media-empty-report\n")
		ipp := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = wifi-not-configured-report,toner-low-warning\n")
		snmp := buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})

		res := evalCanonical3Source(now, &cups, ipp, snmp)
		if !res.IsReady() || res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "IDLE" {
			t.Fatalf("expected HEALTHY/IDLE/IsReady, got health=%s state=%s ready=%v blocking=%+v",
				res.EvaluatedHealth, res.EffectiveState, res.IsReady(), res.BlockingReasons)
		}
		if res.InputTrayLevelKnown || res.InputTrayLevel > 0 {
			t.Fatalf("must not fabricate known numeric tray level for -3, got known=%v lvl=%d", res.InputTrayLevelKnown, res.InputTrayLevel)
		}
		if len(res.RawCUPSReasons) != 3 {
			t.Fatalf("expected all 3 RawCUPSReasons preserved, got %v", res.RawCUPSReasons)
		}
		// Legitimate warnings and accurate contradiction diagnostics must be preserved
		joinedWarns := strings.Join(res.NonblockingWarnings, " | ")
		if !strings.Contains(joinedWarns, "toner-low") || !strings.Contains(joinedWarns, "wifi-not-configured") {
			t.Fatalf("expected legitimate warnings preserved in NonblockingWarnings, got %v", res.NonblockingWarnings)
		}
		var contradictionMsgs []string
		var rawTokens []string
		for _, d := range res.DiagnosticDetails {
			if d.Category == CategoryContradiction && d.Severity == "NONBLOCKING" && d.Source == SourceCUPS {
				contradictionMsgs = append(contradictionMsgs, d.Message)
				rawTokens = append(rawTokens, d.RawToken)
			}
		}
		if len(rawTokens) != 1 || rawTokens[0] != "media-empty-report" {
			t.Fatalf("expected only media-empty-report overridden in contradiction rawToken, got %v", rawTokens)
		}
		joinedContradictions := strings.Join(contradictionMsgs, " | ")
		if !strings.Contains(joinedContradictions, "reasons=wifi-not-configured-report,toner-low-warning") || !strings.Contains(joinedContradictions, "tray=atLeastOneUnit(-3)") {
			t.Fatalf("expected accurate IPP reasons and -3 tray text in contradiction, got %q", joinedContradictions)
		}
		if strings.Contains(joinedContradictions, "reasons=none") {
			t.Fatalf("contradiction must not falsely claim reasons=none: %q", joinedContradictions)
		}
	})

	t.Run("media_needed_report_and_processing_with_minus3", func(t *testing.T) {
		cups := buildCUPSStateFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,media-needed-report\n")
		ipp := buildNativeIPPFromRaw(now, "printer-state (enum) = processing\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = wifi-not-configured-report\n")
		snmp := EvaluateSNMPProbe(&SNMPProbeResult{
			TargetHost: "127.0.0.1",
			Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 4, ErrorRaw: []byte{0x00}}},
			Inputs:     []SNMPInputTray{{Index: "1.1", CurrentLevel: -3, LevelKnown: false, MaxCapacity: 150, CapacityKnown: true}},
		}, 150, now)

		res := evalCanonical3Source(now, &cups, ipp, snmp)
		if !res.Online || res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "PRINTING" || len(res.BlockingReasons) > 0 {
			t.Fatalf("expected HEALTHY/PRINTING/Online, got health=%s state=%s online=%v blocking=%+v",
				res.EvaluatedHealth, res.EffectiveState, res.Online, res.BlockingReasons)
		}
	})

	negCases := []struct {
		name  string
		build func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation)
	}{
		{
			name: "cups_unrecognized_extra_warning",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-empty-report,other-warning\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				return c, i, buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})
			},
		},
		{
			name: "ipp_unrecognized_extra_warning",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,media-low-warning\n")
				return c, i, buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})
			},
		},
		{
			name: "ipp_toner_low_error_severity_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = toner-low-error\n")
				return c, i, buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})
			},
		},
		{
			name: "snmp_tray_minus_one_other_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				return c, i, buildHealthySNMPObs(now, -1, false, true, PrinterErrorFlags{})
			},
		},
		{
			name: "snmp_contradictory_tray_minus3_and_zero_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				s := EvaluateSNMPProbe(&SNMPProbeResult{
					TargetHost: "127.0.0.1",
					Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 3, ErrorRaw: []byte{0x00}}},
					Inputs: []SNMPInputTray{
						{Index: "1.1", CurrentLevel: -3, LevelKnown: false},
						{Index: "1.2", CurrentLevel: 0, LevelKnown: true},
					},
				}, 150, now)
				return c, i, s
			},
		},
		{
			name: "snmp_critical_alert_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				s := EvaluateSNMPProbe(&SNMPProbeResult{
					TargetHost: "127.0.0.1",
					Printers:   []SNMPPrinterDevice{{Index: "1", DeviceStatus: 2, Status: 3, ErrorRaw: []byte{0x00}}},
					Inputs:     []SNMPInputTray{{Index: "1.1", CurrentLevel: -3, LevelKnown: false}},
					Alerts:     []SNMPAlert{{Index: "1.10", Severity: 3, Code: 801, Description: "TRAY EMPTY"}},
				}, 150, now)
				return c, i, s
			},
		},
		{
			name: "cups_media_needed_error_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-needed-error\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n")
				return c, i, buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})
			},
		},
		{
			name: "ipp_missing_reasons_rejected",
			build: func() (IPPPrinterStateResult, IPPPrinterStateResult, SNMPObservation) {
				c := buildCUPSStateFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-empty-report\n")
				i := buildNativeIPPFromRaw(now, "printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\n")
				return c, i, buildHealthySNMPObs(now, -3, false, true, PrinterErrorFlags{})
			},
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			c, i, s := tc.build()
			res := evalCanonical3Source(now, &c, i, s)
			if res.IsReady() {
				t.Fatalf("%s: expected IsReady()==false, got health=%s ready=%v blocking=%+v",
					tc.name, res.EvaluatedHealth, res.IsReady(), res.BlockingReasons)
			}
		})
	}
}
