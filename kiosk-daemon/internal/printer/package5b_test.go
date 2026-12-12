package printer

import (
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestPackage5B_SNMPTrayCapacityContradiction(t *testing.T) {
	now := time.Now().UTC()
	res := EvaluateCanonicalPrinterHealth(CanonicalHealthInput{
		CUPSState: &IPPPrinterStateResult{
			Source:            CapabilitySourceCUPSQueue,
			Queue:             "HPTank",
			State:             IPPPrinterStateIdle,
			RawState:          "idle",
			AcceptingJobs:     AcceptingJobsAccepting,
			EndpointReachable: true,
			QueueAccessible:   true,
			ObservedAt:        now,
		},
		CUPSQueried: true,
		IPP: IPPPrinterStateResult{
			Source:            CapabilitySourceNativeIPP,
			EndpointReachable: true,
			State:             IPPPrinterStateIdle,
			AcceptingJobs:     AcceptingJobsAccepting,
			ObservedAt:        now,
		},
		SNMP: SNMPObservation{
			Available:  true,
			ObservedAt: now,
			Health: contracts.PrinterHealth{
				Online:                 true,
				State:                  "IDLE",
				PaperTrayStatus:        "OK",
				InputTrayCapacity:      250,
				InputTrayCapacityKnown: true,
				UpdatedAt:              now,
			},
		},
		SNMPQueried:            true,
		RequireCUPS:            true,
		RequireIPP:             true,
		RequireSNMP:            true,
		RequireNativeIPP:       true,
		EvalTime:               now,
		ConfiguredTrayCapacity: 150,
	})

	if len(res.Contradictions) == 0 {
		t.Fatalf("expected contradiction when SNMP InputTrayCapacity (250) differs from ConfiguredTrayCapacity (150)")
	}
	contract := res.ToContract(100, true, true, "")
	if contract.InputTrayCapacity != 250 {
		t.Fatalf("expected InputTrayCapacity to remain 250, got %d", contract.InputTrayCapacity)
	}
	if len(contract.Warnings) == 0 {
		t.Fatalf("expected warning surfaced for SNMP tray capacity contradiction")
	}
}

func TestPackage5B_CapabilityPolicyAndHardwareValidation(t *testing.T) {
	policy := DefaultDemoCapabilityPolicy()
	hwA4Driverless := &PrinterCapabilities{
		Source:            CapabilitySourceCUPSQueue,
		A4Support:         CapabilitySupported,
		SimplexSupport:    CapabilitySupported,
		MonochromeSupport: CapabilitySupported,
		PDFSupport:        CapabilityUnsupported, // CUPS driverless queue converts PDF
	}

	validCmd := contracts.PrintJobCommand{
		JobID:     "job-5b-ok",
		ColorMode: "BW",
		Duplex:    contracts.DuplexSimplex,
		Copies:    3,
	}
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, hwA4Driverless); err != nil {
		t.Fatalf("expected valid BW/Simplex/multi-copy job on A4 driverless printer to pass, got: %v", err)
	}

	// Reject COLOR without silent conversion
	colorCmd := validCmd
	colorCmd.ColorMode = "COLOR"
	if err := ValidateJobAgainstPolicyAndHardware(colorCmd, policy, hwA4Driverless); err == nil {
		t.Fatalf("expected COLOR job to be rejected under demo policy")
	}

	// Reject DUPLEX without silent conversion
	duplexCmd := validCmd
	duplexCmd.Duplex = contracts.DuplexLongEdge
	if err := ValidateJobAgainstPolicyAndHardware(duplexCmd, policy, hwA4Driverless); err == nil {
		t.Fatalf("expected DUPLEX_LONG_EDGE job to be rejected under demo policy")
	}

	// Reject unknown A4 hardware capability
	hwUnknownA4 := *hwA4Driverless
	hwUnknownA4.A4Support = CapabilityUnknown
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwUnknownA4); err == nil {
		t.Fatalf("expected unknown A4 capability to be rejected")
	}

	// Reject unsupported A4 hardware capability
	hwNoA4 := *hwA4Driverless
	hwNoA4.A4Support = CapabilityUnsupported
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwNoA4); err == nil {
		t.Fatalf("expected unsupported A4 capability to be rejected")
	}

	// 1. Missing discovery / nil capabilities
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, nil); err == nil {
		t.Fatalf("expected nil capabilities to be rejected")
	}

	// 2. Empty capability evidence / absent discovery source
	hwEmpty := &PrinterCapabilities{}
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, hwEmpty); err == nil {
		t.Fatalf("expected empty capabilities to be rejected")
	}

	// 3. Unknown monochrome capability
	hwUnknownMono := *hwA4Driverless
	hwUnknownMono.MonochromeSupport = CapabilityUnknown
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwUnknownMono); err == nil {
		t.Fatalf("expected unknown monochrome capability to be rejected")
	}

	// 4. Unknown simplex capability
	hwUnknownSimplex := *hwA4Driverless
	hwUnknownSimplex.SimplexSupport = CapabilityUnknown
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwUnknownSimplex); err == nil {
		t.Fatalf("expected unknown simplex capability to be rejected")
	}

	// 5. Contradictory evidence: both color and mono unsupported
	hwContradictoryColors := *hwA4Driverless
	hwContradictoryColors.MonochromeSupport = CapabilityUnsupported
	hwContradictoryColors.ColorSupport = CapabilityUnsupported
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwContradictoryColors); err == nil {
		t.Fatalf("expected contradictory color/mono evidence to be rejected")
	}

	// 6. Contradictory evidence: all sides unsupported
	hwContradictorySides := *hwA4Driverless
	hwContradictorySides.SimplexSupport = CapabilityUnsupported
	hwContradictorySides.DuplexLongEdgeSupport = CapabilityUnsupported
	hwContradictorySides.DuplexShortEdgeSupport = CapabilityUnsupported
	if err := ValidateJobAgainstPolicyAndHardware(validCmd, policy, &hwContradictorySides); err == nil {
		t.Fatalf("expected contradictory sides evidence to be rejected")
	}
}

func TestPackage5B_ConservativeCapacityEnforcement(t *testing.T) {
	now := time.Now().UTC()
	res := EvaluateCanonicalPrinterHealth(CanonicalHealthInput{
		CUPSState: &IPPPrinterStateResult{
			Source:            CapabilitySourceCUPSQueue,
			Queue:             "HPTank",
			State:             IPPPrinterStateIdle,
			RawState:          "idle",
			AcceptingJobs:     AcceptingJobsAccepting,
			EndpointReachable: true,
			QueueAccessible:   true,
			ObservedAt:        now,
		},
		CUPSQueried: true,
		IPP: IPPPrinterStateResult{
			Source:            CapabilitySourceNativeIPP,
			EndpointReachable: true,
			State:             IPPPrinterStateIdle,
			AcceptingJobs:     AcceptingJobsAccepting,
			ObservedAt:        now,
		},
		SNMP: SNMPObservation{
			Available:  true,
			ObservedAt: now,
			Health: contracts.PrinterHealth{
				Online:                 true,
				State:                  "IDLE",
				PaperTrayStatus:        "OK",
				InputTrayCapacity:      100, // Physical limit is 100
				InputTrayCapacityKnown: true,
				UpdatedAt:              now,
			},
		},
		SNMPQueried:            true,
		RequireCUPS:            true,
		RequireIPP:             true,
		RequireSNMP:            true,
		RequireNativeIPP:       true,
		EvalTime:               now,
		ConfiguredTrayCapacity: 150, // Configured assumes 150
	})

	// Estimated stock is 140, but verified physical limit from SNMP is 100
	contract := res.ToContract(140, true, true, "")
	if contract.EstimatedSheets != 100 {
		t.Fatalf("expected EstimatedSheets to be conservatively capped to physical capacity 100, got %d", contract.EstimatedSheets)
	}
}

func TestRequiresCapabilityRediscovery_DecisionMatrix(t *testing.T) {
	policy := DefaultDemoCapabilityPolicy()
	baseCmd := contracts.PrintJobCommand{
		JobID:     "job-rediscovery-1",
		ColorMode: "BW",
		Duplex:    contracts.DuplexSimplex,
		Copies:    1,
	}

	completeCaps := PrinterCapabilities{
		Source:                 CapabilitySourceCUPSQueue,
		Queue:                  "HPTank",
		PDFSupport:             CapabilityUnknown, // Unknown PDF must not block or trigger rediscovery for CUPS
		A4Support:              CapabilitySupported,
		SimplexSupport:         CapabilitySupported,
		DuplexLongEdgeSupport:  CapabilityUnknown, // Unused optional feature
		DuplexShortEdgeSupport: CapabilityUnknown, // Unused optional feature
		ColorSupport:           CapabilityUnknown, // Unused optional feature for BW job
		MonochromeSupport:      CapabilitySupported,
	}

	tests := []struct {
		name            string
		cmd             contracts.PrintJobCommand
		policy          PrinterCapabilityPolicy
		hw              *PrinterCapabilities
		wantRediscovery bool
		wantValidErr    bool
	}{
		{
			name:            "nil capabilities triggers rediscovery",
			cmd:             baseCmd,
			policy:          policy,
			hw:              nil,
			wantRediscovery: true,
			wantValidErr:    true,
		},
		{
			name:            "empty source triggers rediscovery",
			cmd:             baseCmd,
			policy:          policy,
			hw:              &PrinterCapabilities{A4Support: CapabilitySupported, SimplexSupport: CapabilitySupported, MonochromeSupport: CapabilitySupported},
			wantRediscovery: true,
			wantValidErr:    true,
		},
		{
			name:   "startup initialized source with all unknown triggers rediscovery",
			cmd:    baseCmd,
			policy: policy,
			hw: &PrinterCapabilities{
				Source:                 CapabilitySourceCUPSQueue,
				Queue:                  "HPTank",
				PDFSupport:             CapabilityUnknown,
				A4Support:              CapabilityUnknown,
				SimplexSupport:         CapabilityUnknown,
				DuplexLongEdgeSupport:  CapabilityUnknown,
				DuplexShortEdgeSupport: CapabilityUnknown,
				ColorSupport:           CapabilityUnknown,
				MonochromeSupport:      CapabilityUnknown,
			},
			wantRediscovery: true,
			wantValidErr:    true,
		},
		{
			name:   "partial discovery with PDF only triggers rediscovery",
			cmd:    baseCmd,
			policy: policy,
			hw: &PrinterCapabilities{
				Source:                  CapabilitySourceCUPSQueue,
				Queue:                   "HPTank",
				PDFSupport:              CapabilitySupported,
				DocumentFormatSupported: []string{"application/pdf"},
				A4Support:               CapabilityUnknown,
				SimplexSupport:          CapabilityUnknown,
				MonochromeSupport:       CapabilityUnknown,
			},
			wantRediscovery: true,
			wantValidErr:    true,
		},
		{
			name:            "complete required capabilities with unknown PDF and unused features skips rediscovery and passes",
			cmd:             baseCmd,
			policy:          policy,
			hw:              &completeCaps,
			wantRediscovery: false,
			wantValidErr:    false,
		},
		{
			name:            "default normalization empty ColorMode and Duplex passes without rediscovery",
			cmd:             contracts.PrintJobCommand{JobID: "job-norm", Copies: 1},
			policy:          policy,
			hw:              &completeCaps,
			wantRediscovery: false,
			wantValidErr:    false,
		},
		{
			name:   "explicit unsupported A4 with unknown simplex does not rediscover and rejects",
			cmd:    baseCmd,
			policy: policy,
			hw: &PrinterCapabilities{
				Source:            CapabilitySourceCUPSQueue,
				A4Support:         CapabilityUnsupported,
				SimplexSupport:    CapabilityUnknown,
				MonochromeSupport: CapabilitySupported,
			},
			wantRediscovery: false,
			wantValidErr:    true,
		},
		{
			name:   "explicit unsupported requested simplex does not rediscover and rejects",
			cmd:    baseCmd,
			policy: policy,
			hw: &PrinterCapabilities{
				Source:            CapabilitySourceCUPSQueue,
				A4Support:         CapabilitySupported,
				SimplexSupport:    CapabilityUnsupported,
				MonochromeSupport: CapabilitySupported,
			},
			wantRediscovery: false,
			wantValidErr:    true,
		},
		{
			name:   "contradictory color evidence does not rediscover and rejects",
			cmd:    baseCmd,
			policy: policy,
			hw: &PrinterCapabilities{
				Source:            CapabilitySourceCUPSQueue,
				A4Support:         CapabilitySupported,
				SimplexSupport:    CapabilitySupported,
				ColorSupport:      CapabilityUnsupported,
				MonochromeSupport: CapabilityUnsupported,
			},
			wantRediscovery: false,
			wantValidErr:    true,
		},
		{
			name:            "policy-disallowed COLOR job does not rediscover even when capabilities are nil",
			cmd:             contracts.PrintJobCommand{JobID: "job-color", ColorMode: "COLOR", Duplex: contracts.DuplexSimplex, Copies: 1},
			policy:          policy,
			hw:              nil,
			wantRediscovery: false,
			wantValidErr:    true,
		},
		{
			name:            "invalid copies count does not rediscover even when capabilities are nil",
			cmd:             contracts.PrintJobCommand{JobID: "job-bad-copies", ColorMode: "BW", Duplex: contracts.DuplexSimplex, Copies: 0},
			policy:          policy,
			hw:              nil,
			wantRediscovery: false,
			wantValidErr:    true,
		},
		{
			name:   "RequireA4 false ignores unknown A4",
			cmd:    baseCmd,
			policy: PrinterCapabilityPolicy{RequireA4: false, AllowColor: false, AllowDuplex: false, AllowMultiCopy: true},
			hw: &PrinterCapabilities{
				Source:            CapabilitySourceCUPSQueue,
				A4Support:         CapabilityUnknown,
				SimplexSupport:    CapabilitySupported,
				MonochromeSupport: CapabilitySupported,
			},
			wantRediscovery: false,
			wantValidErr:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotRediscovery := RequiresCapabilityRediscovery(tc.cmd, tc.policy, tc.hw)
			if gotRediscovery != tc.wantRediscovery {
				t.Fatalf("RequiresCapabilityRediscovery() = %v, want %v", gotRediscovery, tc.wantRediscovery)
			}
			gotErr := ValidateJobAgainstPolicyAndHardware(tc.cmd, tc.policy, tc.hw)
			if (gotErr != nil) != tc.wantValidErr {
				t.Fatalf("ValidateJobAgainstPolicyAndHardware() err = %v, wantValidErr = %v", gotErr, tc.wantValidErr)
			}
		})
	}
}
