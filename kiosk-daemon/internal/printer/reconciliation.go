package printer

import (
	"fmt"
	"strings"
	"time"

	"xeroxgo/pkg/contracts"
)

// DefaultMaxSourceAge defines the canonical maximum age (6s) for required printer telemetry sources.
const DefaultMaxSourceAge = contracts.DefaultTelemetryMaxAge

// MaxIPPObservationAge aliases DefaultMaxSourceAge for existing callers and tests.
const MaxIPPObservationAge = DefaultMaxSourceAge

// FutureTimestampTolerance defines maximum allowable future clock skew on observations.
const FutureTimestampTolerance = contracts.FutureHealthTimestampTolerance

// HealthSource identifies the reporting subsystem for a health observation.
type HealthSource string

const (
	SourceCUPS       HealthSource = "CUPS"
	SourceIPP        HealthSource = "IPP"
	SourceSNMP       HealthSource = "SNMP"
	SourceReconciler HealthSource = "RECONCILER"
)

// Standard diagnostic fault codes
const (
	FaultPaperJam      = "PAPER_JAM"
	FaultCoverOpen     = "COVER_OPEN"
	FaultMediaEmpty    = "MEDIA_EMPTY"
	FaultOutputBinFull = "OUTPUT_BIN_FULL"
	FaultMarkerEmpty   = "MARKER_EMPTY"
	FaultHardwareError = "HARDWARE_ERROR"
	FaultQueueOffline  = "QUEUE_OFFLINE"
	FaultQueueStopped  = "QUEUE_STOPPED"

	WarningLowToner  = "LOW_TONER"
	WarningLowPaper  = "LOW_PAPER"
	WarningLowDrum   = "LOW_DRUM"
	WarningStaleIPP  = "STALE_IPP_OBSERVATION"
	WarningIPPReason = "IPP_WARNING"

	UnknownSNMP       = "SNMP_TELEMETRY_UNAVAILABLE"
	UnknownIPP        = "IPP_TELEMETRY_UNAVAILABLE"
	UnknownPaperTray  = "PAPER_TRAY_UNKNOWN"
	UnknownQueueState = "QUEUE_STATE_UNKNOWN"
	UnknownEvalTime   = "EVAL_TIME_INVALID"

	ContradictionJobState       = "CONTRADICTION_JOB_STATE"
	ContradictionHardwareFault  = "CONTRADICTION_HARDWARE_FAULT"
	ContradictionOnlineStatus   = "CONTRADICTION_ONLINE_STATUS"
	ContradictionTrayCapacity   = "CONTRADICTION_TRAY_CAPACITY"
	ObservationMismatchHardware = "OBSERVATION_MISMATCH_HARDWARE"
)

// SubsystemAttribution records the diagnostic findings and operational state reported by one subsystem.
type SubsystemAttribution struct {
	Queried    bool     `json:"queried"`
	Available  bool     `json:"available"`
	State      string   `json:"state"`
	Faults     []string `json:"faults"`
	Warnings   []string `json:"warnings"`
	RawDetails string   `json:"raw_details,omitempty"`
}

// SourceAttribution records observations attributed to CUPS, IPP, and SNMP.
type SourceAttribution struct {
	CUPS SubsystemAttribution `json:"cups"`
	IPP  SubsystemAttribution `json:"ipp"`
	SNMP SubsystemAttribution `json:"snmp"`
}

// HealthCategory categorizes diagnostic observations.
type HealthCategory string

const (
	CategoryFault         HealthCategory = "FAULT"
	CategoryWarning       HealthCategory = "WARNING"
	CategoryUnknown       HealthCategory = "UNKNOWN"
	CategoryContradiction HealthCategory = "CONTRADICTION"
)

// DiagnosticItem represents an individual structured diagnostic finding.
type DiagnosticItem struct {
	Category HealthCategory `json:"category"`
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	Source   HealthSource   `json:"source"`
	RawToken string         `json:"raw_token,omitempty"`
	Severity string         `json:"severity"` // "BLOCKING", "NONBLOCKING", "INFO"
}

// ReconciledHealthResult is the deterministic output of the canonical health evaluator.
type ReconciledHealthResult struct {
	// EffectiveState is the operational printer state ("IDLE", "PRINTING", "WARMING_UP", "ERROR", "OFFLINE", "UNKNOWN").
	EffectiveState string `json:"effective_state"`

	// EvaluatedHealth is the canonical dispatch readiness state ("HEALTHY", "FAULT", "UNVERIFIED").
	EvaluatedHealth contracts.EvaluatedHealthStatus `json:"evaluated_health"`

	// NativeIPPAdmission is the canonical native IPP printer-is-accepting-jobs state.
	NativeIPPAdmission contracts.AcceptingJobsStatus `json:"native_ipp_admission,omitempty"`

	// LocalCUPSAdmission is the local CUPS queue printer-is-accepting-jobs state (kept distinct from NativeIPPAdmission).
	LocalCUPSAdmission contracts.AcceptingJobsStatus `json:"local_cups_admission,omitempty"`

	Online bool `json:"online"`

	BlockingFaults      []string `json:"blocking_faults"`
	NonblockingWarnings []string `json:"nonblocking_warnings"`
	UnknownConditions   []string `json:"unknown_conditions"`
	Contradictions      []string `json:"contradictions"`

	SourceAttribution SourceAttribution `json:"source_attribution"`
	RawCUPSReasons    []string          `json:"raw_cups_reasons,omitempty"`
	RawIPPReasons     []string          `json:"raw_ipp_reasons,omitempty"`

	PaperJam               bool   `json:"paper_jam"`
	CoverOpen              bool   `json:"cover_open"`
	OutputBinFull          bool   `json:"output_bin_full"`
	PaperTrayStatus        string `json:"paper_tray_status"` // "OK", "LOW", "EMPTY", "UNKNOWN"
	EstimatedSheets        int    `json:"estimated_sheets"`
	TonerLevelPercent      int    `json:"toner_level_percent"`
	TonerLevelKnown        bool   `json:"toner_level_known"`
	DrumLifePercent        int    `json:"drum_life_percent"`
	DrumLifeKnown          bool   `json:"drum_life_known"`
	InputTrayLevel         int    `json:"input_tray_level"`
	InputTrayLevelKnown    bool   `json:"input_tray_level_known"`
	InputTrayCapacity      int    `json:"input_tray_capacity"`
	InputTrayCapacityKnown bool   `json:"input_tray_capacity_known"`

	BlockingReasons   []contracts.HealthReason         `json:"blocking_reasons,omitempty"`
	Warnings          []contracts.HealthReason         `json:"warnings,omitempty"`
	EvidenceFreshness  *contracts.HealthEvidenceFreshness `json:"evidence_freshness,omitempty"`

	EvaluatedAt        time.Time        `json:"evaluated_at"`
	EffectiveUpdatedAt time.Time        `json:"effective_updated_at,omitempty"`
	DiagnosticDetails  []DiagnosticItem `json:"diagnostic_details,omitempty"`

	// PreserveCalibrationOnMediaConflict is an internal canonical decision indicating
	// that EMPTY was triggered solely by noncritical IPP/CUPS media reports/warnings
	// contradicted by fresh verified SNMP paper presence with no blocking hardware fault.
	PreserveCalibrationOnMediaConflict bool `json:"-"`
}

// HasBlockingFaults returns true if there are one or more confirmed blocking faults.
func (r ReconciledHealthResult) HasBlockingFaults() bool {
	return len(r.BlockingFaults) > 0
}

// IsReady returns true only when canonical evaluation is HEALTHY and operational state accepts new work.
func (r ReconciledHealthResult) IsReady() bool {
	return r.EvaluatedHealth == contracts.EvaluatedHealthHealthy &&
		r.Online &&
		len(r.BlockingFaults) == 0 &&
		(r.EffectiveState == "IDLE" || r.EffectiveState == "READY")
}

// ToContract converts the canonical evaluation result into contracts.PrinterHealth.
func (r ReconciledHealthResult) ToContract(
	estimatedSheets int,
	inventoryCalibrated bool,
	executionSafe bool,
	executionSafetyReason string,
) contracts.PrinterHealth {
	tonerPct := -1
	if r.TonerLevelKnown {
		tonerPct = r.TonerLevelPercent
	}
	drumPct := -1
	if r.DrumLifeKnown {
		drumPct = r.DrumLifePercent
	}
	trayLvl := -1
	if r.InputTrayLevelKnown {
		trayLvl = r.InputTrayLevel
	}
	trayCap := -1
	if r.InputTrayCapacityKnown {
		trayCap = r.InputTrayCapacity
	}

	var errMsgs []string
	for _, b := range r.BlockingReasons {
		if b.Message != "" {
			errMsgs = append(errMsgs, b.Message)
		} else if b.Code != "" {
			errMsgs = append(errMsgs, b.Code)
		}
	}
	if len(errMsgs) == 0 && len(r.BlockingFaults) > 0 {
		errMsgs = append(errMsgs, r.BlockingFaults...)
	} else if len(errMsgs) == 0 && r.EvaluatedHealth == contracts.EvaluatedHealthUnverified && len(r.UnknownConditions) > 0 {
		errMsgs = append(errMsgs, r.UnknownConditions[0])
	}

	state := r.EffectiveState
	if state == "" {
		state = "UNKNOWN"
	}
	trayStatus := r.PaperTrayStatus
	if trayStatus == "" {
		trayStatus = "UNKNOWN"
	}

	updatedAt := r.EffectiveUpdatedAt
	if updatedAt.IsZero() {
		updatedAt = r.EvaluatedAt
	}

	effectiveSheets := estimatedSheets
	// Conservative capacity enforcement: contradictory physical capacity must not permit
	// inventory above verified physical limit.
	if r.InputTrayCapacityKnown && r.InputTrayCapacity > 0 && effectiveSheets > r.InputTrayCapacity {
		effectiveSheets = r.InputTrayCapacity
	}

	return contracts.PrinterHealth{
		Online:                 r.EvaluatedHealth == contracts.EvaluatedHealthHealthy,
		State:                  state,
		EvaluatedHealth:        r.EvaluatedHealth,
		NativeIPPAdmission:     r.NativeIPPAdmission,
		LocalCUPSAdmission:     r.LocalCUPSAdmission,
		PaperTrayStatus:        trayStatus,
		EstimatedSheets:        effectiveSheets,
		InventoryCalibrated:    inventoryCalibrated,
		ExecutionSafe:          executionSafe,
		ExecutionSafetyReason:  strings.TrimSpace(executionSafetyReason),
		TonerLevelPercent:      tonerPct,
		TonerLevelKnown:        r.TonerLevelKnown,
		DrumLifePercent:        drumPct,
		DrumLifeKnown:          r.DrumLifeKnown,
		InputTrayLevel:         trayLvl,
		InputTrayLevelKnown:    r.InputTrayLevelKnown,
		InputTrayCapacity:      trayCap,
		InputTrayCapacityKnown: r.InputTrayCapacityKnown,
		CoverOpen:              r.CoverOpen,
		PaperJam:               r.PaperJam,
		OutputBinFull:          r.OutputBinFull,
		BlockingReasons:        append([]contracts.HealthReason(nil), r.BlockingReasons...),
		Warnings:               append([]contracts.HealthReason(nil), r.Warnings...),
		EvidenceFreshness:      r.EvidenceFreshness,
		ErrorMessage:           strings.Join(errMsgs, "; "),
		UpdatedAt:              updatedAt,
	}
}

// SourceValidity specifies explicit source validity/requirement overrides for compatibility & tests.
type SourceValidity struct {
	CUPSValid        bool
	SNMPValid        bool
	SNMPQueried      bool
	RequireNativeIPP bool
	MaxAge           time.Duration
}

// QueueQuiescenceEvidence captures bounded read-only queue emptiness checks
// acquired only when evaluating reconciliation of a retained CUPS hardware fault (e.g. media-jam-error).
type QueueQuiescenceEvidence struct {
	CUPSQueueChecked bool
	CUPSQueueEmpty   bool
	CUPSQueueError   string

	NativeIPPChecked bool
	NativeIPPEmpty   bool
	NativeIPPError   string
}

// CanonicalHealthInput bundles telemetry from CUPS IPP, native printer IPP, and SNMP for pure evaluation.
type CanonicalHealthInput struct {
	CUPSState   *IPPPrinterStateResult
	CUPSQueried bool

	IPP              IPPPrinterStateResult
	RequireNativeIPP bool

	SNMP             SNMPObservation
	LegacySNMP       *contracts.PrinterHealth
	SNMPValid        *bool
	SNMPQueried      bool
	RequireSNMP      bool
	RequireIPP       bool
	RequireCUPS      bool

	QueueEvidence *QueueQuiescenceEvidence

	EvalTime               time.Time
	MaxSourceAge           time.Duration
	ConfiguredTrayCapacity int
}

// EvaluateCanonicalPrinterHealth evaluates CUPS, native IPP, and SNMP evidence with strict
// freshness, physical fault precedence, and unknown-vs-fault separation.
func EvaluateCanonicalPrinterHealth(in CanonicalHealthInput) ReconciledHealthResult {
	eval := newEvaluatorState(in)
	return eval.run()
}

func newEvaluatorState(in CanonicalHealthInput) evaluatorState {
	maxAge := in.MaxSourceAge
	if maxAge <= 0 {
		maxAge = DefaultMaxSourceAge
	}

	snmpHealth := in.SNMP.Health
	if in.LegacySNMP != nil {
		snmpHealth = *in.LegacySNMP
	}

	return evaluatorState{
		in:                  in,
		maxAge:              maxAge,
		evalTime:            in.EvalTime,
		snmpHealth:          snmpHealth,
		blockingFaults:      make([]string, 0),
		nonblockingWarnings: make([]string, 0),
		unknownConditions:   make([]string, 0),
		contradictions:      make([]string, 0),
		diagnosticDetails:   make([]DiagnosticItem, 0),
	}
}

// ReconcilePrinterHealth evaluates structured CUPS IPP, native IPP, and SNMP observations.
func ReconcilePrinterHealth(
	cups IPPPrinterStateResult,
	ipp IPPPrinterStateResult,
	snmp contracts.PrinterHealth,
	evalTime time.Time,
	validity ...SourceValidity,
) ReconciledHealthResult {
	if len(validity) > 0 && !validity[0].CUPSValid && cups.Error == "" {
		cups.Error = "CUPS source invalid or unavailable"
	}
	in := CanonicalHealthInput{
		CUPSState:   &cups,
		CUPSQueried: true,
		IPP:         ipp,
		LegacySNMP:  &snmp,
		EvalTime:    evalTime,
		RequireCUPS: true,
		RequireIPP:  true,
		RequireSNMP: true,
	}
	if len(validity) > 0 {
		v := validity[0]
		in.SNMPValid = &v.SNMPValid
		in.SNMPQueried = v.SNMPQueried
		in.RequireNativeIPP = v.RequireNativeIPP
		in.MaxSourceAge = v.MaxAge
	}
	return EvaluateCanonicalPrinterHealth(in)
}

type classifiedFault struct {
	code    string
	label   string
	message string
	source  HealthSource
}

type evaluatorState struct {
	in         CanonicalHealthInput
	maxAge     time.Duration
	evalTime   time.Time
	snmpHealth contracts.PrinterHealth

	cupsValid bool
	ippValid  bool
	snmpValid bool

	cupsFresh contracts.SourceFreshness
	ippFresh  contracts.SourceFreshness
	snmpFresh contracts.SourceFreshness

	cupsFaults, cupsWarnings []string
	ippFaults, ippWarnings   []string
	snmpFaults, snmpWarnings []string

	cupsJam, cupsCover, cupsOutputFull, cupsPaperEmpty, cupsPaperLow bool
	cupsRetainedFaultOverridden                                    bool
	cupsOverriddenReasons                                          []string
	ippJam, ippCover, ippOutputFull, ippPaperEmpty, ippPaperLow      bool
	snmpJam, snmpCover, snmpOutputFull, snmpPaperEmpty, snmpPaperLow bool
	snmpDeviceDown, snmpCriticalAlert                                bool

	blockingFaults      []string
	extraFaults         []classifiedFault
	nonblockingWarnings []string
	unknownConditions   []string
	contradictions      []string
	diagnosticDetails   []DiagnosticItem
	blockingReasons     []contracts.HealthReason
	warningsReasons     []contracts.HealthReason
}

func (e *evaluatorState) addDiagnostic(cat HealthCategory, code, msg string, src HealthSource, rawToken, sev string) {
	e.diagnosticDetails = append(e.diagnosticDetails, DiagnosticItem{
		Category: cat,
		Code:     code,
		Message:  msg,
		Source:   src,
		RawToken: rawToken,
		Severity: sev,
	})
}

func (e *evaluatorState) addBlocking(code, srcLabel, msg string, src HealthSource, faultSummary string) {
	e.blockingReasons = append(e.blockingReasons, contracts.HealthReason{
		Code:    strings.ToLower(code),
		Source:  srcLabel,
		Message: msg,
	})
	if faultSummary != "" {
		e.blockingFaults = appendUnique(e.blockingFaults, faultSummary)
	}
	e.addDiagnostic(CategoryFault, code, msg, src, "", "BLOCKING")
}

func checkFreshTimestamp(ts, evalTime time.Time, maxAge time.Duration, label string) (ok bool, ageSec float64, reason string) {
	if evalTime.IsZero() {
		return false, 0, "evaluation time is zero"
	}
	if ts.IsZero() {
		return false, 0, fmt.Sprintf("%s observation timestamp is zero", label)
	}
	if ts.After(evalTime.Add(FutureTimestampTolerance)) {
		return false, 0, fmt.Sprintf("%s observation timestamp is in the future (skew: %s)", label, ts.Sub(evalTime).Round(time.Millisecond))
	}
	age := evalTime.Sub(ts)
	if age > maxAge {
		return false, age.Seconds(), fmt.Sprintf("%s observation is stale (age %s exceeds max %s)", label, age.Round(time.Millisecond), maxAge)
	}
	if age < 0 {
		age = 0
	}
	return true, age.Seconds(), ""
}

func (e *evaluatorState) validateIPPObservation(
	obs IPPPrinterStateResult,
	expectedSource string,
	label string,
	diagSrc HealthSource,
	diagCode string,
	staleAsWarning bool,
) (bool, contracts.SourceFreshness) {
	var fresh contracts.SourceFreshness
	ts := obs.ObservedAt
	if !ts.IsZero() {
		tsCopy := ts
		fresh.ObservedAt = &tsCopy
	}
	freshOK, ageSec, timeErr := checkFreshTimestamp(ts, e.evalTime, e.maxAge, label)
	fresh.AgeSeconds = ageSec

	var reject string
	switch {
	case e.evalTime.IsZero():
		reject = "evaluation time is zero (invalid or unspecified); time-dependent evaluation rejected"
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, UnknownEvalTime, reject, SourceReconciler, "", "INFO")
	case ts.IsZero():
		reject = fmt.Sprintf("%s observation timestamp is zero (missing or uninitialized)", label)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case !freshOK:
		reject = timeErr
		if staleAsWarning && strings.Contains(timeErr, "stale") {
			e.nonblockingWarnings = appendUnique(e.nonblockingWarnings, reject)
			e.unknownConditions = appendUnique(e.unknownConditions, fmt.Sprintf("stale %s observation (age %.1fs); fresh state unknown", label, ageSec))
			e.addDiagnostic(CategoryWarning, WarningStaleIPP, reject, diagSrc, "", "NONBLOCKING")
		} else {
			e.unknownConditions = appendUnique(e.unknownConditions, reject)
			e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
		}
	case expectedSource != "" && obs.Source != expectedSource:
		reject = fmt.Sprintf("%s observation source is %q, expected %q", label, obs.Source, expectedSource)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case !obs.EndpointReachable:
		reject = fmt.Sprintf("%s endpoint unreachable", label)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case !obs.QueueAccessible:
		reject = fmt.Sprintf("%s queue is inaccessible", label)
		if obs.StatusCode != "" {
			reject = fmt.Sprintf("%s queue is inaccessible (status: %s)", label, obs.StatusCode)
		}
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case isIPPFailureStatus(obs.StatusCode):
		reject = fmt.Sprintf("%s query returned failure status %q", label, obs.StatusCode)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case obs.Error != "":
		reject = fmt.Sprintf("%s state query failed: %s", label, obs.Error)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	case !obs.HasRecognizedStateAttributes():
		reject = fmt.Sprintf("%s response contains no recognized printer state attributes", label)
		e.unknownConditions = appendUnique(e.unknownConditions, reject)
		e.addDiagnostic(CategoryUnknown, diagCode, reject, diagSrc, "", "INFO")
	default:
		fresh.Available = true
		fresh.Fresh = true
		return true, fresh
	}
	fresh.Error = reject
	return false, fresh
}

func (e *evaluatorState) validateSources() {
	// CUPS IPP validity & freshness (single canonical CUPS path).
	var cupsObs IPPPrinterStateResult
	if e.in.CUPSState != nil {
		cupsObs = *e.in.CUPSState
	}
	e.cupsValid, e.cupsFresh = e.validateIPPObservation(cupsObs, CapabilitySourceCUPSQueue, "CUPS", SourceCUPS, UnknownQueueState, false)

	// Native IPP validity & freshness
	expectedIPPSrc := ""
	if e.in.RequireNativeIPP {
		expectedIPPSrc = CapabilitySourceNativeIPP
	}
	e.ippValid, e.ippFresh = e.validateIPPObservation(e.in.IPP, expectedIPPSrc, "IPP", SourceIPP, UnknownIPP, true)

	// SNMP validity & freshness: validity overrides must NEVER bypass timestamp validation.
	snmpTS := e.snmpHealth.UpdatedAt
	if !e.in.SNMP.ObservedAt.IsZero() {
		snmpTS = e.in.SNMP.ObservedAt
	}
	if !snmpTS.IsZero() {
		tsCopy := snmpTS
		e.snmpFresh.ObservedAt = &tsCopy
	}
	snmpFreshOK, snmpAgeSec, snmpTimeErr := checkFreshTimestamp(snmpTS, e.evalTime, e.maxAge, "SNMP")
	e.snmpFresh.AgeSeconds = snmpAgeSec

	if !snmpFreshOK {
		e.snmpValid = false
		e.snmpFresh.Error = snmpTimeErr
		e.unknownConditions = appendUnique(e.unknownConditions, snmpTimeErr)
		e.addDiagnostic(CategoryUnknown, UnknownSNMP, snmpTimeErr, SourceSNMP, "", "INFO")
	} else if e.in.SNMPValid != nil {
		e.snmpValid = *e.in.SNMPValid
		if !e.snmpValid {
			e.snmpFresh.Error = firstNonEmpty(e.in.SNMP.Error, e.snmpHealth.ErrorMessage, "SNMP source invalid or unavailable")
		}
	} else {
		snmpAvail := e.snmpHealth.Online
		if e.in.LegacySNMP == nil {
			snmpAvail = e.in.SNMP.Available
		}
		if e.in.LegacySNMP == nil && !snmpAvail {
			e.snmpValid = false
			e.snmpFresh.Error = firstNonEmpty(e.in.SNMP.Error, e.snmpHealth.ErrorMessage, "SNMP telemetry unavailable")
		} else {
			e.snmpValid = snmpAvail
			if !snmpAvail {
				e.snmpFresh.Error = firstNonEmpty(e.snmpHealth.ErrorMessage, "SNMP telemetry unavailable")
			}
		}
	}
	e.snmpFresh.Available = e.snmpValid
	e.snmpFresh.Fresh = e.snmpValid && snmpFreshOK
}

func isRetainedCUPSPaperReportReason(r IPPPrinterReason) bool {
	kw := strings.ToLower(strings.TrimSpace(r.Keyword))
	return r.Severity == SeverityReport && (kw == "media-empty" || kw == "media-needed")
}

func isRetainedCUPSJamReason(r IPPPrinterReason) bool {
	kw := strings.ToLower(strings.TrimSpace(r.Keyword))
	return r.Severity == SeverityError && kw == "media-jam"
}

// HasRetainedCUPSJamReason reports whether CUPS telemetry contains a reconcilable
// retained media-jam-error reason alongside an idle, accepting queue.
func HasRetainedCUPSJamReason(cs *IPPPrinterStateResult) bool {
	if cs == nil || cs.State != IPPPrinterStateIdle || cs.AcceptingJobs != AcceptingJobsAccepting ||
		!cs.StateReasonsPresent || !cs.StateReasonsValid {
		return false
	}
	hasJam := false
	for _, r := range cs.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if isRetainedCUPSJamReason(r) {
			hasJam = true
			continue
		}
		if isRetainedCUPSPaperReportReason(r) || isVerifiedHarmlessHPReason(r) {
			continue
		}
		return false
	}
	return hasJam
}

func isVerifiedHarmlessHPReason(r IPPPrinterReason) bool {
	kw := strings.ToLower(strings.TrimSpace(r.Keyword))
	return (r.Severity == SeverityWarning && kw == "toner-low") ||
		(r.Severity == SeverityReport && kw == "wifi-not-configured")
}

func snmpErrorFlagsClear(f PrinterErrorFlags) bool {
	return !f.NoPaper && !f.LowPaper && !f.DoorOpen && !f.Jammed &&
		!f.Offline && !f.ServiceRequested && !f.InputTrayMissing &&
		!f.OutputTrayMissing && !f.OutputFull && !f.InputTrayEmpty &&
		!f.NoToner && !f.MarkerSupplyMissing
}

// RetainedCUPSJamRepairEligibility describes whether targeted local CUPS repair
// (removing only retained media-jam-error) is authorized by independent physical evidence.
type RetainedCUPSJamRepairEligibility struct {
	Eligible                bool
	Reason                  string
	RemovedReason           string
	BeforeReasons           []string
	PreservedReasons        []string
	ReplacementReasonString string
}

// EvaluateRetainedCUPSJamRepairEligibility strictly verifies whether all independent
// telemetry and queue-quiescence evidence authorizes targeted removal of retained
// media-jam-error from the local CUPS queue.
func EvaluateRetainedCUPSJamRepairEligibility(in CanonicalHealthInput) RetainedCUPSJamRepairEligibility {
	reject := func(reason string) RetainedCUPSJamRepairEligibility {
		return RetainedCUPSJamRepairEligibility{
			Eligible:      false,
			Reason:        reason,
			RemovedReason: "media-jam-error",
		}
	}

	e := newEvaluatorState(in)
	e.validateSources()
	e.analyzeSNMP()
	e.analyzeIPP()

	if !e.cupsValid || !e.cupsFresh.Available || !e.cupsFresh.Fresh || e.in.CUPSState == nil {
		return reject("CUPS telemetry is unavailable, stale, or invalid")
	}
	cs := e.in.CUPSState
	if cs.State != IPPPrinterStateIdle {
		return reject(fmt.Sprintf("CUPS queue state is %q (must be idle)", cs.State))
	}
	if cs.AcceptingJobs != AcceptingJobsAccepting {
		return reject(fmt.Sprintf("CUPS queue is not accepting jobs (%q)", cs.AcceptingJobs))
	}
	if !cs.StateReasonsPresent || !cs.StateReasonsValid {
		return reject("CUPS printer-state-reasons missing or invalid")
	}
	if len(cs.RawReasons) > 0 && len(cs.ParsedReasons) == 0 {
		return reject("CUPS printer-state-reasons could not be parsed")
	}

	hasJam := false
	var preserved []string
	for _, r := range cs.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if isRetainedCUPSJamReason(r) {
			hasJam = true
			continue
		}
		if isRetainedCUPSPaperReportReason(r) || isVerifiedHarmlessHPReason(r) {
			if r.Raw != "" {
				preserved = append(preserved, r.Raw)
			}
			continue
		}
		return reject(fmt.Sprintf("CUPS has unrelated or unverified reason %q", r.Raw))
	}
	if !hasJam {
		return reject("CUPS does not report exact retained reason media-jam-error")
	}

	if !e.ippValid || !e.ippFresh.Available || !e.ippFresh.Fresh {
		return reject("native IPP telemetry is unavailable, stale, or invalid")
	}
	if e.in.IPP.Source != CapabilitySourceNativeIPP {
		return reject(fmt.Sprintf("IPP telemetry source is %q (must be native IPP)", e.in.IPP.Source))
	}
	if e.in.IPP.State != IPPPrinterStateIdle {
		return reject(fmt.Sprintf("native IPP printer-state is %q (must be idle)", e.in.IPP.State))
	}
	if e.in.IPP.AcceptingJobs != AcceptingJobsAccepting {
		return reject(fmt.Sprintf("native IPP printer is not accepting jobs (%q)", e.in.IPP.AcceptingJobs))
	}
	if !e.in.IPP.StateReasonsPresent || !e.in.IPP.StateReasonsValid || (len(e.in.IPP.RawReasons) > 0 && len(e.in.IPP.ParsedReasons) == 0) {
		return reject("native IPP printer-state-reasons missing or invalid")
	}
	if e.in.IPP.HasHardwareFault || e.ippJam || e.ippCover || e.ippOutputFull || e.ippPaperEmpty || len(e.ippFaults) > 0 {
		return reject("native IPP reports active hardware fault")
	}
	for _, r := range e.in.IPP.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if !isVerifiedHarmlessHPReason(r) {
			return reject(fmt.Sprintf("native IPP reports unverified reason %q", r.Raw))
		}
	}

	if !e.snmpValid || !e.snmpFresh.Available || !e.snmpFresh.Fresh {
		return reject("SNMP telemetry is unavailable, stale, or invalid")
	}
	if !e.snmpHealth.Online || e.snmpHealth.State != "IDLE" {
		return reject(fmt.Sprintf("SNMP hardware state is online=%v state=%q (must be online IDLE)", e.snmpHealth.Online, e.snmpHealth.State))
	}
	if e.in.SNMP.HasBlockingFault || len(e.in.SNMP.BlockingFaults) > 0 || len(e.snmpFaults) > 0 ||
		e.snmpJam || e.snmpCover || e.snmpOutputFull || e.snmpPaperEmpty || e.snmpDeviceDown || e.snmpCriticalAlert {
		return reject("SNMP reports active hardware fault or critical alert")
	}
	if !e.in.SNMP.HasErrorFlags || !snmpErrorFlagsClear(e.in.SNMP.ErrorFlags) {
		return reject("SNMP error flags are missing or non-clear")
	}
	if !e.in.SNMP.AlertTableVerified {
		return reject("SNMP alert-table acquisition was not verified complete and valid")
	}
	for _, al := range e.in.SNMP.Alerts {
		if al.Severity != 4 && al.Severity != 5 {
			return reject(fmt.Sprintf("SNMP alert table contains blocking or unclassifiable alert (severity=%d code=%d desc=%q)", al.Severity, al.Code, al.Description))
		}
	}
	hasKnownPositiveTray := e.snmpHealth.InputTrayLevelKnown && e.snmpHealth.InputTrayLevel > 0
	hasAtLeastOneTray := e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceAtLeastOne
	if e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceEmpty ||
		e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceInsufficient ||
		e.snmpHealth.PaperTrayStatus != "OK" ||
		(!hasKnownPositiveTray && !hasAtLeastOneTray) {
		return reject("SNMP positive paper-presence evidence is missing or empty")
	}

	qe := e.in.QueueEvidence
	if qe == nil {
		return reject("CUPS and native IPP queue quiescence evidence missing")
	}
	if !qe.CUPSQueueChecked || !qe.CUPSQueueEmpty || qe.CUPSQueueError != "" {
		return reject(fmt.Sprintf("CUPS active queue is not verified empty (%s)", firstNonEmpty(qe.CUPSQueueError, "not checked/non-empty")))
	}
	if !qe.NativeIPPChecked || !qe.NativeIPPEmpty || qe.NativeIPPError != "" {
		return reject(fmt.Sprintf("native IPP active queue is not verified empty (%s)", firstNonEmpty(qe.NativeIPPError, "not checked/non-empty")))
	}

	replacement := "none"
	if len(preserved) > 0 {
		replacement = strings.Join(preserved, ",")
	}
	return RetainedCUPSJamRepairEligibility{
		Eligible:                true,
		Reason:                  "retained CUPS media-jam-error contradicted by healthy idle native IPP, verified SNMP, and empty CUPS/native queues",
		RemovedReason:           "media-jam-error",
		BeforeReasons:           append([]string(nil), cs.RawReasons...),
		PreservedReasons:        preserved,
		ReplacementReasonString: replacement,
	}
}

func (e *evaluatorState) canOverrideRetainedCUPSPaperReports() bool {
	if !e.cupsValid || !e.cupsFresh.Available || !e.cupsFresh.Fresh || e.in.CUPSState == nil {
		return false
	}
	cs := e.in.CUPSState
	if (cs.State != IPPPrinterStateIdle && cs.State != IPPPrinterStateProcessing) ||
		cs.AcceptingJobs != AcceptingJobsAccepting ||
		!cs.StateReasonsPresent ||
		!cs.StateReasonsValid {
		return false
	}
	hasPaperReport := false
	for _, r := range cs.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if isRetainedCUPSPaperReportReason(r) {
			hasPaperReport = true
			continue
		}
		if isVerifiedHarmlessHPReason(r) {
			continue
		}
		return false
	}
	if !hasPaperReport {
		return false
	}

	if !e.ippValid || !e.ippFresh.Available || !e.ippFresh.Fresh {
		return false
	}
	if e.in.IPP.Source != CapabilitySourceNativeIPP ||
		(e.in.IPP.State != IPPPrinterStateIdle && e.in.IPP.State != IPPPrinterStateProcessing) ||
		e.in.IPP.AcceptingJobs != AcceptingJobsAccepting ||
		!e.in.IPP.StateReasonsPresent ||
		!e.in.IPP.StateReasonsValid ||
		(len(e.in.IPP.RawReasons) > 0 && len(e.in.IPP.ParsedReasons) == 0) ||
		e.in.IPP.HasHardwareFault ||
		e.ippJam || e.ippCover || e.ippOutputFull || e.ippPaperEmpty || len(e.ippFaults) > 0 {
		return false
	}
	for _, r := range e.in.IPP.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if !isVerifiedHarmlessHPReason(r) {
			return false
		}
	}

	if !e.snmpValid || !e.snmpFresh.Available || !e.snmpFresh.Fresh {
		return false
	}
	hasKnownPositiveTray := e.snmpHealth.InputTrayLevelKnown && e.snmpHealth.InputTrayLevel > 0
	hasAtLeastOneTray := e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceAtLeastOne
	if e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceEmpty ||
		e.in.SNMP.InputTrayPaperPresence == SNMPPaperPresenceInsufficient {
		return false
	}
	if !e.snmpHealth.Online ||
		(e.snmpHealth.State != "IDLE" && e.snmpHealth.State != "PRINTING") ||
		e.in.SNMP.HasBlockingFault ||
		len(e.in.SNMP.BlockingFaults) > 0 ||
		len(e.snmpFaults) > 0 ||
		e.snmpJam || e.snmpCover || e.snmpOutputFull || e.snmpPaperEmpty || e.snmpDeviceDown || e.snmpCriticalAlert ||
		!e.in.SNMP.HasErrorFlags ||
		!snmpErrorFlagsClear(e.in.SNMP.ErrorFlags) ||
		e.snmpHealth.PaperTrayStatus != "OK" ||
		(!hasKnownPositiveTray && !hasAtLeastOneTray) {
		return false
	}

	return true
}

func isNoncriticalMediaConflictReason(r IPPPrinterReason) bool {
	raw := strings.ToLower(strings.TrimSpace(r.Raw))
	switch raw {
	case "media-empty-report", "media-needed-report", "media-empty-warning", "media-needed-warning":
		return true
	default:
		return false
	}
}

func (e *evaluatorState) canPreserveCalibrationOnMediaConflict(
	paperTrayStatus string,
	paperJam, coverOpen, outputFull, paperEmpty bool,
	evaluatedHealth contracts.EvaluatedHealthStatus,
) bool {
	if paperTrayStatus != "EMPTY" || !paperEmpty || evaluatedHealth != contracts.EvaluatedHealthFault {
		return false
	}
	if paperJam || coverOpen || outputFull || len(e.extraFaults) > 0 {
		return false
	}
	if len(e.blockingReasons) == 0 {
		return false
	}
	mediaCode := strings.ToLower(FaultMediaEmpty)
	for _, br := range e.blockingReasons {
		if br.Code != mediaCode {
			return false
		}
	}

	if !e.cupsValid || !e.cupsFresh.Available || !e.cupsFresh.Fresh || e.in.CUPSState == nil {
		return false
	}
	cs := e.in.CUPSState
	if cs.State != IPPPrinterStateIdle || cs.AcceptingJobs != AcceptingJobsAccepting ||
		!cs.StateReasonsPresent || !cs.StateReasonsValid ||
		(len(cs.RawReasons) > 0 && len(cs.ParsedReasons) == 0) {
		return false
	}

	if !e.ippValid || !e.ippFresh.Available || !e.ippFresh.Fresh {
		return false
	}
	if e.in.IPP.Source != CapabilitySourceNativeIPP ||
		e.in.IPP.State != IPPPrinterStateIdle ||
		e.in.IPP.AcceptingJobs != AcceptingJobsAccepting ||
		!e.in.IPP.StateReasonsPresent || !e.in.IPP.StateReasonsValid ||
		(len(e.in.IPP.RawReasons) > 0 && len(e.in.IPP.ParsedReasons) == 0) {
		return false
	}

	if !e.snmpValid || !e.snmpFresh.Available || !e.snmpFresh.Fresh || e.in.LegacySNMP != nil {
		return false
	}
	if !e.snmpHealth.Online || e.snmpHealth.State != "IDLE" ||
		e.in.SNMP.PrinterStatus != 3 ||
		(e.in.SNMP.DeviceStatus != 2 && e.in.SNMP.DeviceStatus != 3) ||
		!e.in.SNMP.HasErrorFlags {
		return false
	}
	if e.in.SNMP.InputTrayPaperPresence != SNMPPaperPresenceKnownPositive &&
		e.in.SNMP.InputTrayPaperPresence != SNMPPaperPresenceAtLeastOne {
		return false
	}
	if e.in.SNMP.HasBlockingFault || len(e.in.SNMP.BlockingFaults) > 0 || len(e.snmpFaults) > 0 ||
		e.snmpJam || e.snmpCover || e.snmpOutputFull || e.snmpPaperEmpty || e.snmpDeviceDown || e.snmpCriticalAlert {
		return false
	}
	if e.snmpHealth.PaperTrayStatus != "OK" && e.snmpHealth.PaperTrayStatus != "LOW" {
		return false
	}
	f := e.in.SNMP.ErrorFlags
	if f.NoPaper || f.InputTrayEmpty || f.InputTrayMissing || f.Jammed || f.DoorOpen ||
		f.OutputFull || f.Offline || f.NoToner || f.MarkerSupplyMissing {
		return false
	}

	qualifyingMedia := 0
	for _, r := range append(append([]IPPPrinterReason(nil), cs.ParsedReasons...), e.in.IPP.ParsedReasons...) {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "media-empty" || kw == "media-needed" || kw == "input-tray-missing" {
			if !isNoncriticalMediaConflictReason(r) {
				return false
			}
			qualifyingMedia++
		}
	}
	return qualifyingMedia > 0
}

func (e *evaluatorState) analyzeCUPS() {
	if !e.cupsValid || e.in.CUPSState == nil {
		e.unknownConditions = appendUnique(e.unknownConditions, "CUPS telemetry unavailable or unverified")
		e.addDiagnostic(CategoryUnknown, UnknownQueueState, "CUPS queue telemetry is unavailable, stale, or unverified", SourceCUPS, "", "INFO")
		return
	}

	cs := e.in.CUPSState
	if e.canOverrideRetainedCUPSPaperReports() {
		e.cupsRetainedFaultOverridden = true
		var remainingReasons []IPPPrinterReason
		for _, r := range cs.ParsedReasons {
			if isRetainedCUPSPaperReportReason(r) {
				if r.Raw != "" {
					e.cupsOverriddenReasons = append(e.cupsOverriddenReasons, r.Raw)
				}
				continue
			}
			remainingReasons = append(remainingReasons, r)
		}
		if len(remainingReasons) > 0 {
			e.classifyIPPReasons(SourceCUPS, "cups", remainingReasons, &e.cupsJam, &e.cupsCover, &e.cupsOutputFull, &e.cupsPaperEmpty, &e.cupsPaperLow, &e.cupsFaults, &e.cupsWarnings)
		}
		ippReasonsDesc := "none"
		if len(e.in.IPP.RawReasons) > 0 {
			ippReasonsDesc = strings.Join(e.in.IPP.RawReasons, ",")
		}
		snmpTrayDesc := "tray=atLeastOneUnit(-3)"
		if e.snmpHealth.InputTrayLevelKnown {
			snmpTrayDesc = fmt.Sprintf("tray=%d", e.snmpHealth.InputTrayLevel)
		}
		joined := strings.Join(e.cupsOverriddenReasons, ", ")
		msg := fmt.Sprintf("retained CUPS paper-depletion report (%s, cups=%s) contradicted by fresh independent native IPP (state=%s, reasons=%s) and SNMP (state=%s, %s)",
			joined, cs.State, e.in.IPP.State, ippReasonsDesc, e.snmpHealth.State, snmpTrayDesc)
		e.cupsWarnings = append(e.cupsWarnings, msg)
		e.contradictions = appendUnique(e.contradictions, msg)
		e.addDiagnostic(CategoryContradiction, ContradictionHardwareFault, msg, SourceCUPS, strings.Join(e.cupsOverriddenReasons, ","), "NONBLOCKING")
		return
	}

	e.classifyIPPReasons(SourceCUPS, "cups", cs.ParsedReasons, &e.cupsJam, &e.cupsCover, &e.cupsOutputFull, &e.cupsPaperEmpty, &e.cupsPaperLow, &e.cupsFaults, &e.cupsWarnings)
	if cs.State == IPPPrinterStateStopped {
		msg := "CUPS queue reports stopped state via IPP"
		e.cupsFaults = append(e.cupsFaults, "CUPS queue stopped")
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultQueueStopped, label: "cups", message: msg, source: SourceCUPS})
	} else if cs.State == IPPPrinterStateUnknown || cs.State == "" {
		msg := "CUPS operational state is missing or unknown"
		e.unknownConditions = appendUnique(e.unknownConditions, msg)
		e.addDiagnostic(CategoryUnknown, UnknownQueueState, msg, SourceCUPS, cs.RawState, "INFO")
	}
	if cs.HasHardwareFault && len(e.cupsFaults) == 0 {
		msg := "Hardware fault reported by CUPS IPP"
		e.cupsFaults = append(e.cupsFaults, "hardware fault reported by CUPS IPP")
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "cups", message: msg, source: SourceCUPS})
	}
}

func (e *evaluatorState) analyzeSNMP() {
	if !e.snmpValid || (!e.snmpHealth.Online && !e.in.SNMP.HasBlockingFault) {
		e.unknownConditions = appendUnique(e.unknownConditions, "SNMP telemetry unavailable; consumable levels and physical sensor status unverified")
		e.addDiagnostic(CategoryUnknown, UnknownSNMP, "SNMP telemetry unavailable; consumable levels and physical sensor status unverified", SourceSNMP, "", "INFO")
		return
	}

	s := e.snmpHealth
	lowerErr := strings.ToLower(s.ErrorMessage)

	e.snmpJam = s.PaperJam || strings.Contains(lowerErr, "jam")
	e.snmpCover = s.CoverOpen || strings.Contains(lowerErr, "door open") || strings.Contains(lowerErr, "cover open")
	e.snmpOutputFull = s.OutputBinFull || strings.Contains(lowerErr, "output bin full") || strings.Contains(lowerErr, "output full")
	e.snmpPaperEmpty = s.PaperTrayStatus == "EMPTY" ||
		strings.Contains(lowerErr, "out of paper") ||
		strings.Contains(lowerErr, "no paper") ||
		strings.Contains(lowerErr, "input tray empty") ||
		strings.Contains(lowerErr, "tray empty")
	e.snmpPaperLow = s.PaperTrayStatus == "LOW" || strings.Contains(lowerErr, "low paper")
	e.snmpDeviceDown = e.in.SNMP.DeviceStatus == 5 || strings.Contains(lowerErr, "hrdevicestatus") && strings.Contains(lowerErr, "down")

	for _, bf := range e.in.SNMP.BlockingFaults {
		switch bf.Code {
		case "paper_jam":
			e.snmpJam = true
		case "cover_open":
			e.snmpCover = true
		case "output_bin_full":
			e.snmpOutputFull = true
		case "paper_empty":
			e.snmpPaperEmpty = true
		case "snmp_device_down":
			e.snmpDeviceDown = true
		case "snmp_critical_alert":
			e.snmpCriticalAlert = true
		default:
			msg := firstNonEmpty(bf.Message, bf.Code)
			e.snmpFaults = append(e.snmpFaults, msg)
			e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "snmp", message: msg, source: SourceSNMP})
		}
	}

	if e.snmpJam {
		e.snmpFaults = append(e.snmpFaults, "paper jam")
		e.addDiagnostic(CategoryFault, FaultPaperJam, "Paper jam reported by SNMP", SourceSNMP, "", "BLOCKING")
	}
	if e.snmpCover {
		e.snmpFaults = append(e.snmpFaults, "cover or door open")
		e.addDiagnostic(CategoryFault, FaultCoverOpen, "Cover or door open reported by SNMP", SourceSNMP, "", "BLOCKING")
	}
	if e.snmpOutputFull {
		e.snmpFaults = append(e.snmpFaults, "output bin full")
		e.addDiagnostic(CategoryFault, FaultOutputBinFull, "Output bin full reported by SNMP", SourceSNMP, "", "BLOCKING")
	}
	if e.snmpPaperEmpty {
		e.snmpFaults = append(e.snmpFaults, "out of paper / media empty")
		e.addDiagnostic(CategoryFault, FaultMediaEmpty, "Paper tray empty reported by SNMP", SourceSNMP, "", "BLOCKING")
	}
	if e.snmpDeviceDown {
		msg := "SNMP device status down (hrDeviceStatus=5)"
		e.snmpFaults = append(e.snmpFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "snmp", message: msg, source: SourceSNMP})
	}
	if e.snmpCriticalAlert {
		msg := "SNMP critical hardware alert"
		e.snmpFaults = append(e.snmpFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "snmp", message: msg, source: SourceSNMP})
	}
	if strings.Contains(lowerErr, "no toner") || strings.Contains(lowerErr, "toner empty") {
		msg := "toner cartridge empty"
		e.snmpFaults = append(e.snmpFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultMarkerEmpty, label: "snmp", message: msg, source: SourceSNMP})
	}
	if s.State == "ERROR" && len(e.snmpFaults) == 0 {
		msg := firstNonEmpty(s.ErrorMessage, "SNMP reports printer error state")
		if !strings.Contains(strings.ToLower(msg), "hardware error") {
			msg = "hardware error: " + msg
		}
		e.snmpFaults = append(e.snmpFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "snmp", message: msg, source: SourceSNMP})
	}

	snmpWarningsInput := e.in.SNMP.Warnings
	if len(snmpWarningsInput) == 0 {
		snmpWarningsInput = s.Warnings
	}
	seenServiceWarn := false
	for _, w := range snmpWarningsInput {
		if w.Code != "snmp_service_requested" || seenServiceWarn {
			continue
		}
		seenServiceWarn = true
		src := firstNonEmpty(w.Source, "snmp")
		msg := firstNonEmpty(w.Message, "SNMP reports noncritical service requested (warning)")
		e.nonblockingWarnings = appendUnique(e.nonblockingWarnings, msg)
		e.warningsReasons = append(e.warningsReasons, contracts.HealthReason{
			Code:    "snmp_service_requested",
			Source:  src,
			Message: msg,
		})
		e.addDiagnostic(CategoryWarning, "WARNING_SNMP_SERVICE_REQUESTED", msg, SourceSNMP, "", "NONBLOCKING")
	}

	if e.snmpPaperLow {
		e.snmpWarnings = append(e.snmpWarnings, "paper tray low")
		e.addDiagnostic(CategoryWarning, WarningLowPaper, "Paper tray low reported by SNMP", SourceSNMP, "", "NONBLOCKING")
	}
	if (s.TonerLevelKnown || s.TonerLevelPercent > 0) && s.TonerLevelPercent > 0 && s.TonerLevelPercent <= 10 {
		warn := fmt.Sprintf("low toner level (%d%%)", s.TonerLevelPercent)
		e.snmpWarnings = append(e.snmpWarnings, warn)
		e.addDiagnostic(CategoryWarning, WarningLowToner, warn, SourceSNMP, "", "NONBLOCKING")
	} else if strings.Contains(lowerErr, "low toner") {
		e.snmpWarnings = append(e.snmpWarnings, "low toner reported")
		e.addDiagnostic(CategoryWarning, WarningLowToner, "Low toner reported by SNMP", SourceSNMP, "", "NONBLOCKING")
	}

	if (s.DrumLifeKnown || s.DrumLifePercent > 0) && s.DrumLifePercent > 0 && s.DrumLifePercent <= 10 {
		warn := fmt.Sprintf("low drum life (%d%%)", s.DrumLifePercent)
		e.snmpWarnings = append(e.snmpWarnings, warn)
		e.addDiagnostic(CategoryWarning, WarningLowDrum, warn, SourceSNMP, "", "NONBLOCKING")
	}
	// Note: Unknown or 0% drum life alone is NEVER a blocking fault.

	if s.State == "UNKNOWN" {
		msg := "SNMP reports printer status unknown (e.g. hrPrinterStatus 1 'other')"
		e.unknownConditions = appendUnique(e.unknownConditions, msg)
		e.addDiagnostic(CategoryUnknown, UnknownSNMP, msg, SourceSNMP, "", "INFO")
	}
}

func (e *evaluatorState) classifyIPPReasons(
	src HealthSource,
	label string,
	reasons []IPPPrinterReason,
	jam, cover, outputFull, paperEmpty, paperLow *bool,
	faults, warnings *[]string,
) {
	for _, r := range reasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		switch kw {
		case "", "none":
			continue
		case "media-jam", "paper-jam":
			*jam = true
			*faults = append(*faults, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryFault, FaultPaperJam, "Paper jam reported by IPP reason", src, r.Raw, "BLOCKING")
		case "cover-open", "door-open", "interlock-open":
			*cover = true
			*faults = append(*faults, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryFault, FaultCoverOpen, "Cover/door open reported by IPP reason", src, r.Raw, "BLOCKING")
		case "output-bin-full", "output-area-full":
			*outputFull = true
			*faults = append(*faults, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryFault, FaultOutputBinFull, "Output bin full reported by IPP reason", src, r.Raw, "BLOCKING")
		case "media-empty", "media-needed", "input-tray-missing":
			*paperEmpty = true
			*faults = append(*faults, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryFault, FaultMediaEmpty, "Media empty reported by IPP reason", src, r.Raw, "BLOCKING")
		case "marker-supply-empty", "toner-empty", "ink-empty", "marker-waste-full":
			msg := fmt.Sprintf("%s (reason: %s)", kw, r.Raw)
			*faults = append(*faults, msg)
			e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultMarkerEmpty, label: label, message: msg, source: src})
		case "media-low":
			*paperLow = true
			*warnings = append(*warnings, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryWarning, WarningLowPaper, fmt.Sprintf("Nonblocking IPP warning: %s", r.Raw), src, r.Raw, "NONBLOCKING")
		case "toner-low", "ink-low", "marker-supply-low", "marker-waste-almost-full":
			*warnings = append(*warnings, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
			e.addDiagnostic(CategoryWarning, WarningLowToner, fmt.Sprintf("Nonblocking IPP warning: %s", r.Raw), src, r.Raw, "NONBLOCKING")
		default:
			if r.Severity == SeverityError || isInherentlyCriticalIPPKeyword(kw) {
				msg := fmt.Sprintf("%s (reason: %s)", kw, r.Raw)
				*faults = append(*faults, msg)
				e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: label, message: msg, source: src})
			} else {
				*warnings = append(*warnings, fmt.Sprintf("%s (reason: %s)", kw, r.Raw))
				e.addDiagnostic(CategoryWarning, WarningIPPReason, fmt.Sprintf("Nonblocking IPP reason: %s", r.Raw), src, r.Raw, "NONBLOCKING")
			}
		}
	}
}

func (e *evaluatorState) analyzeIPP() {
	if !e.ippValid {
		return
	}
	e.classifyIPPReasons(SourceIPP, "ipp", e.in.IPP.ParsedReasons, &e.ippJam, &e.ippCover, &e.ippOutputFull, &e.ippPaperEmpty, &e.ippPaperLow, &e.ippFaults, &e.ippWarnings)

	if e.in.IPP.State == IPPPrinterStateStopped && len(e.ippFaults) == 0 {
		msg := "printer reports stopped state via IPP"
		e.ippFaults = append(e.ippFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultQueueStopped, label: "ipp", message: msg, source: SourceIPP})
	}
	if e.in.IPP.HasHardwareFault && len(e.ippFaults) == 0 {
		msg := "hardware fault reported by IPP"
		e.ippFaults = append(e.ippFaults, msg)
		e.extraFaults = append(e.extraFaults, classifiedFault{code: FaultHardwareError, label: "ipp", message: msg, source: SourceIPP})
	}
}

func (e *evaluatorState) cupsStateAndOnline() (string, bool) {
	if e.in.CUPSState != nil {
		switch e.in.CUPSState.State {
		case IPPPrinterStateIdle:
			return "IDLE", e.cupsValid
		case IPPPrinterStateProcessing:
			return "PRINTING", e.cupsValid
		case IPPPrinterStateStopped:
			return "ERROR", false
		default:
			return "UNKNOWN", false
		}
	}
	return "UNKNOWN", false
}

func (e *evaluatorState) detectContradictions(paperJam, coverOpen, outputFull, paperEmpty bool) {
	record := func(code, msg string) {
		e.contradictions = appendUnique(e.contradictions, msg)
		e.addDiagnostic(CategoryContradiction, code, msg, SourceReconciler, "", "NONBLOCKING")
	}

	cupsStateStr, cupsOnline := e.cupsStateAndOnline()

	if e.ippValid && e.cupsValid {
		if cupsStateStr == "PRINTING" && (e.in.IPP.State == IPPPrinterStateIdle || e.in.IPP.State == IPPPrinterStateStopped) {
			record(ContradictionJobState, fmt.Sprintf("contradiction: CUPS reports queue PRINTING while IPP explicitly reports printer-state %q", e.in.IPP.State))
		}
		if (cupsStateStr == "IDLE" || cupsStateStr == "READY") && e.in.IPP.State == IPPPrinterStateProcessing {
			record(ContradictionJobState, "contradiction: CUPS reports queue IDLE/READY while IPP explicitly reports printer-state processing")
		}
		if cupsOnline && e.in.IPP.State == IPPPrinterStateStopped {
			record(ContradictionOnlineStatus, "contradiction: CUPS reports queue online while IPP explicitly reports printer-state stopped")
		}
	}

	if e.cupsValid && cupsStateStr == "PRINTING" && (paperJam || coverOpen || outputFull || paperEmpty) {
		record(ContradictionHardwareFault, "contradiction: CUPS reports queue PRINTING while physical hardware fault is confirmed")
	}

	if e.ippValid && e.snmpValid && e.snmpHealth.Online {
		if e.ippPaperEmpty && e.snmpHealth.PaperTrayStatus == "OK" {
			record(ContradictionHardwareFault, "contradiction: IPP reports media empty while SNMP explicitly reports paper tray OK")
		} else if e.snmpPaperEmpty && !e.ippPaperEmpty && e.in.IPP.State == IPPPrinterStateIdle {
			record(ObservationMismatchHardware, "observation mismatch: SNMP reports paper tray EMPTY, but IPP state reasons do not list media empty")
		}
		if e.ippJam && !e.snmpJam {
			record(ObservationMismatchHardware, "observation mismatch: IPP reports paper jam fault, but SNMP telemetry does not observe a jam condition")
		} else if e.snmpJam && !e.ippJam && e.in.IPP.State == IPPPrinterStateIdle {
			record(ObservationMismatchHardware, "observation mismatch: SNMP reports paper jam fault, but IPP state reasons do not list a jam condition")
		}
		if e.ippCover && !e.snmpCover {
			record(ObservationMismatchHardware, "observation mismatch: IPP reports cover open fault, but SNMP telemetry does not observe an open cover")
		} else if e.snmpCover && !e.ippCover && e.in.IPP.State == IPPPrinterStateIdle {
			record(ObservationMismatchHardware, "observation mismatch: SNMP reports cover open fault, but IPP state reasons do not list cover open")
		}
	}

	if e.cupsValid && e.snmpValid && e.snmpHealth.Online {
		if e.cupsPaperEmpty && e.snmpHealth.PaperTrayStatus == "OK" {
			record(ContradictionHardwareFault, "contradiction: CUPS reports media empty while SNMP explicitly reports paper tray OK")
		}
		if e.cupsJam && !e.snmpJam {
			record(ObservationMismatchHardware, "observation mismatch: CUPS reports paper jam, but SNMP telemetry does not observe a jam condition")
		}
		if !cupsOnline && cupsStateStr != "UNKNOWN" && e.snmpHealth.Online {
			record(ContradictionOnlineStatus, "observation mismatch: CUPS reports queue offline while SNMP device communication is online")
		}
	}

	if e.snmpValid && e.snmpHealth.Online && e.snmpHealth.InputTrayCapacityKnown &&
		e.in.ConfiguredTrayCapacity > 0 && e.snmpHealth.InputTrayCapacity > 0 &&
		e.snmpHealth.InputTrayCapacity != e.in.ConfiguredTrayCapacity {
		msg := fmt.Sprintf("contradiction: SNMP-reported tray capacity (%d) differs from configured tray capacity (%d)", e.snmpHealth.InputTrayCapacity, e.in.ConfiguredTrayCapacity)
		record(ContradictionTrayCapacity, msg)
		e.nonblockingWarnings = appendUnique(e.nonblockingWarnings, msg)
		e.warningsReasons = append(e.warningsReasons, contracts.HealthReason{Code: "tray_capacity_contradiction", Source: "reconciler", Message: msg})
	}
}

func (e *evaluatorState) run() ReconciledHealthResult {
	var rawIPPReasons []string
	if len(e.in.IPP.RawReasons) > 0 {
		rawIPPReasons = append([]string(nil), e.in.IPP.RawReasons...)
	} else {
		for _, pr := range e.in.IPP.ParsedReasons {
			if pr.Raw != "" {
				rawIPPReasons = append(rawIPPReasons, pr.Raw)
			}
		}
	}

	e.validateSources()
	e.analyzeSNMP()
	e.analyzeIPP()
	e.analyzeCUPS()

	paperJam := e.cupsJam || (e.snmpValid && e.snmpJam) || e.ippJam
	coverOpen := e.cupsCover || (e.snmpValid && e.snmpCover) || e.ippCover
	outputFull := e.cupsOutputFull || (e.snmpValid && e.snmpOutputFull) || e.ippOutputFull
	paperEmpty := e.cupsPaperEmpty || (e.snmpValid && e.snmpPaperEmpty) || e.ippPaperEmpty
	paperLow := !paperEmpty && (e.cupsPaperLow || (e.snmpValid && e.snmpPaperLow) || e.ippPaperLow)

	var paperTrayStatus string
	switch {
	case paperEmpty:
		paperTrayStatus = "EMPTY"
	case paperLow:
		paperTrayStatus = "LOW"
	case e.snmpValid && e.snmpHealth.Online && e.snmpHealth.PaperTrayStatus == "OK":
		paperTrayStatus = "OK"
	default:
		paperTrayStatus = "UNKNOWN"
		e.unknownConditions = appendUnique(e.unknownConditions, "paper tray level unknown")
		e.addDiagnostic(CategoryUnknown, UnknownPaperTray, "Paper tray status is unverified / unknown", SourceReconciler, "", "INFO")
	}

	if paperJam {
		e.addBlocking(FaultPaperJam, "reconciler", "paper jam", SourceReconciler, "paper jam")
	}
	if coverOpen {
		e.addBlocking(FaultCoverOpen, "reconciler", "cover or door open", SourceReconciler, "cover or door open")
	}
	if outputFull {
		e.addBlocking(FaultOutputBinFull, "reconciler", "output bin full", SourceReconciler, "output bin full")
	}
	if paperEmpty {
		e.addBlocking(FaultMediaEmpty, "reconciler", "out of paper / media empty", SourceReconciler, "out of paper / media empty")
	}

	seenFault := make(map[string]bool, len(e.extraFaults))
	for _, ef := range e.extraFaults {
		key := fmt.Sprintf("%s|%s|%s", ef.source, ef.code, ef.message)
		if seenFault[key] {
			continue
		}
		seenFault[key] = true
		e.addBlocking(ef.code, ef.label, ef.message, ef.source, ef.message)
	}

	if paperLow {
		e.nonblockingWarnings = appendUnique(e.nonblockingWarnings, "paper tray low")
		e.warningsReasons = append(e.warningsReasons, contracts.HealthReason{Code: "paper_low", Source: "reconciler", Message: "paper tray low"})
	}
	for _, w := range append(append([]string(nil), e.cupsWarnings...), append(e.snmpWarnings, e.ippWarnings...)...) {
		if !strings.Contains(w, "paper tray low") && !strings.Contains(w, "media-low") {
			e.nonblockingWarnings = appendUnique(e.nonblockingWarnings, w)
			e.warningsReasons = append(e.warningsReasons, contracts.HealthReason{Code: "warning", Source: "reconciler", Message: w})
		}
	}

	e.detectContradictions(paperJam, coverOpen, outputFull, paperEmpty)

	cupsStateStr, cupsOnline := e.cupsStateAndOnline()

	// Separate operational state determination
	hasHardwareFault := paperJam || coverOpen || outputFull || paperEmpty ||
		(e.snmpValid && (e.snmpHealth.State == "ERROR" || e.snmpDeviceDown || e.snmpCriticalAlert)) ||
		(e.ippValid && e.in.IPP.HasHardwareFault) ||
		(e.cupsValid && e.in.CUPSState != nil && e.in.CUPSState.HasHardwareFault && !e.cupsRetainedFaultOverridden) ||
		(e.cupsValid && cupsStateStr == "ERROR")

	var effectiveState string
	var online bool

	switch {
	case e.evalTime.IsZero():
		effectiveState = "UNKNOWN"
		online = false
	case hasHardwareFault:
		effectiveState = "ERROR"
		online = false
	case e.cupsValid && cupsStateStr != "UNKNOWN" && (!cupsOnline || cupsStateStr == "OFFLINE"):
		effectiveState = "OFFLINE"
		online = false
	case len(e.blockingFaults) > 0:
		effectiveState = "ERROR"
		online = false
	case e.cupsValid && cupsStateStr == "PRINTING":
		effectiveState = "PRINTING"
		online = true
	case e.cupsValid && cupsStateStr != "" && cupsStateStr != "UNKNOWN" && e.snmpValid && e.snmpHealth.Online && e.snmpHealth.State == "WARMING_UP":
		effectiveState = "WARMING_UP"
		online = true
	case e.cupsValid && (cupsStateStr == "READY" || cupsStateStr == "IDLE"):
		effectiveState = "IDLE"
		online = true
	case e.cupsValid && cupsStateStr != "" && cupsStateStr != "UNKNOWN":
		effectiveState = cupsStateStr
		online = cupsOnline
	default:
		effectiveState = "UNKNOWN"
		online = false
	}

	// Canonical EvaluatedHealth readiness (FAULT > UNVERIFIED > HEALTHY)
	evaluatedHealth := contracts.EvaluatedHealthUnverified
	switch {
	case len(e.blockingFaults) > 0 || hasHardwareFault || effectiveState == "ERROR" || effectiveState == "OFFLINE":
		evaluatedHealth = contracts.EvaluatedHealthFault
	case e.evalTime.IsZero() || effectiveState == "UNKNOWN" || effectiveState == "":
		evaluatedHealth = contracts.EvaluatedHealthUnverified
	case e.in.RequireCUPS && (!e.cupsValid || e.in.CUPSState == nil || e.in.CUPSState.State == IPPPrinterStateUnknown):
		evaluatedHealth = contracts.EvaluatedHealthUnverified
	case e.in.RequireIPP && (!e.ippValid || e.in.IPP.State == IPPPrinterStateUnknown):
		evaluatedHealth = contracts.EvaluatedHealthUnverified
	case e.in.RequireNativeIPP && e.in.IPP.Source != CapabilitySourceNativeIPP:
		evaluatedHealth = contracts.EvaluatedHealthUnverified
	case e.in.RequireSNMP && (!e.snmpValid || !e.snmpHealth.Online || e.snmpHealth.State == "UNKNOWN" || e.snmpHealth.State == ""):
		evaluatedHealth = contracts.EvaluatedHealthUnverified
	default:
		evaluatedHealth = contracts.EvaluatedHealthHealthy
	}

	estimatedSheets := 0
	if e.snmpValid && e.snmpHealth.EstimatedSheets > 0 {
		estimatedSheets = e.snmpHealth.EstimatedSheets
	}

	var tonerPct, drumPct int
	var tonerKnown, drumKnown bool
	trayLvl, trayCap := -1, -1
	var trayLvlKnown, trayCapKnown bool

	if e.snmpValid && e.snmpHealth.Online {
		tonerPct = e.snmpHealth.TonerLevelPercent
		tonerKnown = e.snmpHealth.TonerLevelKnown || e.snmpHealth.TonerLevelPercent > 0
		drumPct = e.snmpHealth.DrumLifePercent
		drumKnown = e.snmpHealth.DrumLifeKnown || e.snmpHealth.DrumLifePercent > 0
		if e.snmpHealth.InputTrayLevelKnown {
			trayLvl = e.snmpHealth.InputTrayLevel
			trayLvlKnown = true
		}
		if e.snmpHealth.InputTrayCapacityKnown {
			trayCap = e.snmpHealth.InputTrayCapacity
			trayCapKnown = true
		}
	}

	snmpQueried := e.in.SNMPQueried || e.snmpHealth.Online || e.snmpHealth.ErrorMessage != "" || !e.snmpHealth.UpdatedAt.IsZero()
	cupsQueried := e.in.CUPSQueried || e.cupsValid ||
		(e.in.CUPSState != nil && (!e.in.CUPSState.ObservedAt.IsZero() || e.in.CUPSState.EndpointReachable || e.in.CUPSState.Error != ""))
	cupsAttrState := cupsStateStr
	cupsAttrDetails := ""
	var rawCUPSReasons []string
	if e.in.CUPSState != nil {
		cupsAttrState = string(e.in.CUPSState.State)
		cupsAttrDetails = e.in.CUPSState.Error
		if len(e.in.CUPSState.RawReasons) > 0 {
			rawCUPSReasons = append([]string(nil), e.in.CUPSState.RawReasons...)
		} else {
			for _, pr := range e.in.CUPSState.ParsedReasons {
				if pr.Raw != "" {
					rawCUPSReasons = append(rawCUPSReasons, pr.Raw)
				}
			}
		}
	}

	attribution := SourceAttribution{
		CUPS: SubsystemAttribution{
			Queried:    cupsQueried,
			Available:  e.cupsValid,
			State:      cupsAttrState,
			Faults:     e.cupsFaults,
			Warnings:   e.cupsWarnings,
			RawDetails: cupsAttrDetails,
		},
		IPP: SubsystemAttribution{
			Queried:    !e.in.IPP.ObservedAt.IsZero() || e.in.IPP.EndpointReachable || e.in.IPP.Error != "",
			Available:  e.ippValid,
			State:      string(e.in.IPP.State),
			Faults:     e.ippFaults,
			Warnings:   e.ippWarnings,
			RawDetails: e.in.IPP.Error,
		},
		SNMP: SubsystemAttribution{
			Queried:    snmpQueried,
			Available:  e.snmpValid && e.snmpHealth.Online,
			State:      e.snmpHealth.State,
			Faults:     e.snmpFaults,
			Warnings:   e.snmpWarnings,
			RawDetails: e.snmpHealth.ErrorMessage,
		},
	}

	freshness := &contracts.HealthEvidenceFreshness{
		CUPS:      e.cupsFresh,
		NativeIPP: e.ippFresh,
		SNMP:      e.snmpFresh,
		MaxAgeSec: e.maxAge.Seconds(),
	}

	// Anchor effective readiness timestamp to the oldest required fresh source observation so
	// evaluation/reconciliation never extends source lifetime beyond 6s from oldest observation.
	effectiveUpdatedAt := e.evalTime
	for _, src := range []contracts.SourceFreshness{e.cupsFresh, e.ippFresh, e.snmpFresh} {
		if src.Available && src.ObservedAt != nil && !src.ObservedAt.IsZero() {
			if effectiveUpdatedAt.IsZero() || src.ObservedAt.Before(effectiveUpdatedAt) {
				effectiveUpdatedAt = *src.ObservedAt
			}
		}
	}

	nativeIPPAdmission := contracts.AcceptingJobsUnknown
	if e.ippValid && e.in.IPP.Source == CapabilitySourceNativeIPP {
		switch e.in.IPP.AcceptingJobs {
		case contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting:
			nativeIPPAdmission = e.in.IPP.AcceptingJobs
		}
	}

	localCUPSAdmission := contracts.AcceptingJobsUnknown
	if e.cupsValid && e.in.CUPSState != nil && e.in.CUPSState.Source == CapabilitySourceCUPSQueue {
		switch e.in.CUPSState.AcceptingJobs {
		case contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting:
			localCUPSAdmission = e.in.CUPSState.AcceptingJobs
		}
	}

	preserveMediaConflict := e.canPreserveCalibrationOnMediaConflict(paperTrayStatus, paperJam, coverOpen, outputFull, paperEmpty, evaluatedHealth)

	return ReconciledHealthResult{
		EffectiveState:                     effectiveState,
		EvaluatedHealth:                    evaluatedHealth,
		PreserveCalibrationOnMediaConflict: preserveMediaConflict,
		NativeIPPAdmission:     nativeIPPAdmission,
		LocalCUPSAdmission:     localCUPSAdmission,
		Online:                 online,
		BlockingFaults:         e.blockingFaults,
		NonblockingWarnings:    e.nonblockingWarnings,
		UnknownConditions:      e.unknownConditions,
		Contradictions:         e.contradictions,
		SourceAttribution:      attribution,
		RawCUPSReasons:         rawCUPSReasons,
		RawIPPReasons:          rawIPPReasons,
		PaperJam:               paperJam,
		CoverOpen:              coverOpen,
		OutputBinFull:          outputFull,
		PaperTrayStatus:        paperTrayStatus,
		EstimatedSheets:        estimatedSheets,
		TonerLevelPercent:      tonerPct,
		TonerLevelKnown:        tonerKnown,
		DrumLifePercent:        drumPct,
		DrumLifeKnown:          drumKnown,
		InputTrayLevel:         trayLvl,
		InputTrayLevelKnown:    trayLvlKnown,
		InputTrayCapacity:      trayCap,
		InputTrayCapacityKnown: trayCapKnown,
		BlockingReasons:        dedupeHealthReasons(e.blockingReasons),
		Warnings:               dedupeHealthReasons(e.warningsReasons),
		EvidenceFreshness:      freshness,
		EvaluatedAt:            e.evalTime,
		EffectiveUpdatedAt:     effectiveUpdatedAt,
		DiagnosticDetails:      e.diagnosticDetails,
	}
}

func isInherentlyCriticalIPPKeyword(kw string) bool {
	switch kw {
	case "media-jam", "paper-jam",
		"media-empty", "media-needed", "input-tray-missing",
		"cover-open", "door-open", "interlock-open",
		"output-bin-full", "output-area-full",
		"marker-supply-empty", "toner-empty", "ink-empty",
		"marker-waste-full",
		"fuser-over-temp", "fuser-under-temp":
		return true
	default:
		return false
	}
}

func appendUnique(slice []string, items ...string) []string {
	seen := make(map[string]bool, len(slice)+len(items))
	for _, s := range slice {
		seen[s] = true
	}
	res := slice
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			res = append(res, item)
		}
	}
	return res
}

func sliceHasItemContaining(slice []string, substr string) bool {
	lowerSub := strings.ToLower(substr)
	for _, item := range slice {
		if strings.Contains(strings.ToLower(item), lowerSub) {
			return true
		}
	}
	return false
}
