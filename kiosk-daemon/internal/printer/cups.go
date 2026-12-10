package printer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"xeroxgo/pkg/contracts"
	"xeroxgo/pkg/contracts/printplan"
)

// CommandRunner executes a command with context and returns combined output or stdout.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

var defaultCommandRunner CommandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

var (
	cupsJobIDRegex = regexp.MustCompile(`(?i)request id is ([a-zA-Z0-9_\-\.]+)`)

	ippJobStateRegex        = regexp.MustCompile(`(?m)^\s*job-state\s*\([^\)]+\)\s*=\s*([a-zA-Z0-9_\-]+)`)
	ippJobStateReasonsRegex = regexp.MustCompile(`(?m)^\s*job-state-reasons\s*\([^\)]+\)\s*=\s*([^\r\n]+)`)
	ippSheetsCompletedRegex = regexp.MustCompile(`(?m)^\s*job-media-sheets-completed\s*\([^\)]+\)\s*=\s*([0-9]+)`)
	ippStatusCodeRegex      = regexp.MustCompile(`(?m)^\s*status-code\s*=\s*([a-zA-Z0-9_\-]+)`)
)

// CUPSJobState represents the authoritative normalized state of a CUPS/IPP print job.
type CUPSJobState string

const (
	CUPSJobStatePending           CUPSJobState = "pending"
	CUPSJobStateHeld              CUPSJobState = "pending-held"
	CUPSJobStateProcessing        CUPSJobState = "processing"
	CUPSJobStateProcessingStopped CUPSJobState = "processing-stopped"
	CUPSJobStateCompleted         CUPSJobState = "completed"
	CUPSJobStateCanceled          CUPSJobState = "canceled"
	CUPSJobStateAborted           CUPSJobState = "aborted"
	CUPSJobStateUnknown           CUPSJobState = "unknown"
)

// CUPSJobInfo holds status details retrieved via IPP Get-Job-Attributes or lpstat.
type CUPSJobInfo struct {
	State           CUPSJobState
	Reasons         []string
	SheetsCompleted int
	RawStatus       string
}

// QueryCUPSJobInfo queries the authoritative state of a CUPS job.
// It prefers IPP Get-Job-Attributes via ipptool, falling back to lpstat when ipptool is unavailable.
func QueryCUPSJobInfo(ctx context.Context, runner CommandRunner, queue string, cupsJobID string) (CUPSJobInfo, error) {
	if runner == nil {
		runner = defaultCommandRunner
	}
	if ctx == nil {
		return CUPSJobInfo{State: CUPSJobStateUnknown}, errors.New("context cannot be nil")
	}

	// 1. Preferred: Query via IPP Get-Job-Attributes (ipptool) if numeric job ID is extractable
	jobNum := extractJobNumber(cupsJobID)
	if jobNum != "" {
		ippURI := fmt.Sprintf("ipp://localhost:631/jobs/%s", jobNum)
		out, err := runner(ctx, "ipptool", "-tv", ippURI, "get-job-attributes.test")
		if err == nil {
			info, ok := parseIPPJobInfo(out)
			if ok {
				return info, nil
			}
		} else if isIPPNotFoundError(out, err) {
			// Job explicitly not found or already purged in CUPS
			return CUPSJobInfo{
				State:     CUPSJobStateUnknown,
				RawStatus: strings.TrimSpace(string(out)),
			}, nil
		}
	}

	// 2. Fallback: Query via lpstat
	return queryLPStatJobInfo(ctx, runner, queue, cupsJobID)
}

// HoldCUPSJob places an active or queued CUPS job on hold so it will not print unmonitored.
func HoldCUPSJob(ctx context.Context, runner CommandRunner, cupsJobID string) error {
	if runner == nil {
		runner = defaultCommandRunner
	}
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if strings.TrimSpace(cupsJobID) == "" {
		return errors.New("cupsJobID cannot be empty")
	}
	out, err := runner(ctx, "lp", "-i", cupsJobID, "-H", "hold")
	if err != nil {
		return fmt.Errorf("failed to hold CUPS job %s: %w (output: %s)", cupsJobID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// HoldResult represents the verified outcome of attempting to hold a CUPS job.
type HoldResult struct {
	HoldRequested    bool
	HoldErr          error
	State            CUPSJobState
	JobInfo          CUPSJobInfo
	QueryErr         error
	ConfirmedHeld    bool
	StillProcessing  bool
	AlreadyCompleted bool
	IsUnknown        bool
}

// HoldAndVerifyCUPSJob requests that CUPS hold the job, authoritatively queries its resulting
// state, and distinguishes confirmed held, failed, unknown, already completed, and still processing.
// Note: Even when confirmed held, already-buffered sheets in printer hardware memory may continue
// printing before physical ejection ceases.
func HoldAndVerifyCUPSJob(ctx context.Context, runner CommandRunner, queue string, cupsJobID string) HoldResult {
	if runner == nil {
		runner = defaultCommandRunner
	}
	res := HoldResult{HoldRequested: true}

	if strings.TrimSpace(cupsJobID) == "" {
		res.HoldErr = errors.New("cupsJobID cannot be empty")
		res.IsUnknown = true
		return res
	}

	res.HoldErr = HoldCUPSJob(ctx, runner, cupsJobID)
	if res.HoldErr != nil {
		log.Printf("[CUPS] Warning: hold request for job %s failed: %v", cupsJobID, res.HoldErr)
	}

	info, qErr := QueryCUPSJobInfo(ctx, runner, queue, cupsJobID)
	res.QueryErr = qErr
	res.JobInfo = info
	res.State = info.State

	if qErr != nil {
		log.Printf("[CUPS] Warning: error querying job %s state after hold request: %v", cupsJobID, qErr)
		res.IsUnknown = true
		return res
	}

	switch info.State {
	case CUPSJobStateHeld:
		res.ConfirmedHeld = true
		log.Printf("[CUPS] Job %s confirmed HELD in CUPS (note: buffered sheets may continue printing)", cupsJobID)
	case CUPSJobStateProcessing, CUPSJobStatePending:
		res.StillProcessing = true
		log.Printf("[CUPS] Warning: Job %s still %s after hold request; unmonitored sheet ejection risk", cupsJobID, info.State)
	case CUPSJobStateCompleted:
		res.AlreadyCompleted = true
		log.Printf("[CUPS] Job %s was already COMPLETED in CUPS before or during hold request", cupsJobID)
	case CUPSJobStateProcessingStopped:
		log.Printf("[CUPS] Job %s is processing-stopped in CUPS: %v", cupsJobID, info.Reasons)
	case CUPSJobStateCanceled, CUPSJobStateAborted:
		log.Printf("[CUPS] Job %s is %s in CUPS", cupsJobID, info.State)
	default:
		res.IsUnknown = true
		log.Printf("[CUPS] Warning: Job %s state is %s (unknown/ambiguous) after hold request", cupsJobID, info.State)
	}

	return res
}

// CancelCUPSJob requests that CUPS cancel an active or queued CUPS job.
func CancelCUPSJob(ctx context.Context, runner CommandRunner, cupsJobID string) error {
	if runner == nil {
		runner = defaultCommandRunner
	}
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if strings.TrimSpace(cupsJobID) == "" {
		return errors.New("cupsJobID cannot be empty")
	}
	out, err := runner(ctx, "cancel", cupsJobID)
	if err != nil {
		return fmt.Errorf("failed to cancel CUPS job %s: %w (output: %s)", cupsJobID, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CancelResult represents the verified outcome of attempting to cancel a CUPS job.
type CancelResult struct {
	CancelRequested  bool
	CancelErr        error
	State            CUPSJobState
	JobInfo          CUPSJobInfo
	QueryErr         error
	QueueCheckErr    error
	ConfirmedStopped bool
	AlreadyCompleted bool
	StillActive      bool
	IsUnknown        bool
}

// CancelAndVerifyCUPSJob cancels the CUPS job, queries the exact CUPS job state,
// and verifies no active jobs remain on the queue. Cancel command success or job
// disappearance alone is treated as insufficient (IsUnknown).
func CancelAndVerifyCUPSJob(ctx context.Context, runner CommandRunner, queue string, cupsJobID string) CancelResult {
	if runner == nil {
		runner = defaultCommandRunner
	}
	res := CancelResult{CancelRequested: true}

	if strings.TrimSpace(cupsJobID) == "" {
		res.CancelErr = errors.New("cupsJobID cannot be empty")
		res.IsUnknown = true
		return res
	}

	res.CancelErr = CancelCUPSJob(ctx, runner, cupsJobID)
	if res.CancelErr != nil {
		log.Printf("[CUPS] Warning: cancel request for job %s failed: %v", cupsJobID, res.CancelErr)
	}

	info, qErr := QueryCUPSJobInfo(ctx, runner, queue, cupsJobID)
	res.QueryErr = qErr
	res.JobInfo = info
	res.State = info.State

	if qErr != nil {
		log.Printf("[CUPS] Warning: error querying job %s state after cancel request: %v", cupsJobID, qErr)
		res.IsUnknown = true
		return res
	}

	res.QueueCheckErr = VerifyNoUnrelatedActiveCUPSJob(ctx, runner, queue, "")

	switch info.State {
	case CUPSJobStateCanceled, CUPSJobStateAborted:
		if res.QueueCheckErr == nil {
			res.ConfirmedStopped = true
			log.Printf("[CUPS] Job %s confirmed %s and queue %q has no active jobs", cupsJobID, info.State, queue)
		} else {
			res.StillActive = true
			log.Printf("[CUPS] Warning: job %s is %s but queue %q verification failed: %v", cupsJobID, info.State, queue, res.QueueCheckErr)
		}
	case CUPSJobStateCompleted:
		res.AlreadyCompleted = true
		log.Printf("[CUPS] Job %s was already COMPLETED in CUPS before or during cancel request", cupsJobID)
	case CUPSJobStatePending, CUPSJobStateProcessing, CUPSJobStateHeld, CUPSJobStateProcessingStopped:
		res.StillActive = true
		log.Printf("[CUPS] Warning: job %s remains %s after cancel request", cupsJobID, info.State)
	default:
		// Disappearance (CUPSJobStateUnknown) alone is insufficient to prove cancellation.
		res.IsUnknown = true
		log.Printf("[CUPS] Warning: job %s state is %s after cancel request; disappearance alone cannot confirm stop", cupsJobID, info.State)
	}

	return res
}

func extractJobNumber(cupsJobID string) string {
	parts := strings.Split(cupsJobID, "-")
	last := parts[len(parts)-1]
	if _, err := strconv.Atoi(last); err == nil {
		return last
	}
	return ""
}

func parseIPPJobInfo(out []byte) (CUPSJobInfo, bool) {
	m := ippJobStateRegex.FindSubmatch(out)
	if len(m) < 2 {
		return CUPSJobInfo{}, false
	}

	rawState := strings.ToLower(strings.TrimSpace(string(m[1])))
	var state CUPSJobState
	switch rawState {
	case "pending":
		state = CUPSJobStatePending
	case "pending-held", "held":
		state = CUPSJobStateHeld
	case "processing":
		state = CUPSJobStateProcessing
	case "processing-stopped":
		state = CUPSJobStateProcessingStopped
	case "completed":
		state = CUPSJobStateCompleted
	case "canceled", "cancelled":
		state = CUPSJobStateCanceled
	case "aborted":
		state = CUPSJobStateAborted
	default:
		state = CUPSJobStateUnknown
	}

	var reasons []string
	if rm := ippJobStateReasonsRegex.FindSubmatch(out); len(rm) > 1 {
		for _, r := range strings.Split(string(rm[1]), ",") {
			r = strings.TrimSpace(r)
			if r != "" && r != "none" {
				reasons = append(reasons, r)
			}
		}
	}
	if state == CUPSJobStateCompleted {
		hasPositiveSuccess := false
		for _, r := range reasons {
			lr := strings.ToLower(r)
			if strings.Contains(lr, "completed-with-errors") || strings.Contains(lr, "aborted") || strings.Contains(lr, "canceled") || strings.Contains(lr, "cancelled") || strings.Contains(lr, "filter-failed") {
				state = CUPSJobStateAborted
				break
			}
			if lr == "job-completed-successfully" {
				hasPositiveSuccess = true
			}
		}
		if state == CUPSJobStateCompleted && !hasPositiveSuccess {
			state = CUPSJobStateUnknown
			reasons = append(reasons, "completed without job-completed-successfully confirmation")
		}
	}

	sheets := 0
	if sm := ippSheetsCompletedRegex.FindSubmatch(out); len(sm) > 1 {
		sheets, _ = strconv.Atoi(string(sm[1]))
	}

	return CUPSJobInfo{
		State:           state,
		Reasons:         reasons,
		SheetsCompleted: sheets,
		RawStatus:       string(out),
	}, true
}

func isIPPNotFoundError(out []byte, err error) bool {
	if len(out) > 0 {
		lower := strings.ToLower(string(out))
		if strings.Contains(lower, "not-found") || strings.Contains(lower, "does not exist") {
			return true
		}
	}
	return false
}

func lpstatLineMatchesJobID(line, cupsJobID string) bool {
	fields := strings.Fields(line)
	return len(fields) > 0 && fields[0] == cupsJobID
}

func lpstatOutputContainsExactJobID(out []byte, cupsJobID string) bool {
	if cupsJobID == "" {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if lpstatLineMatchesJobID(line, cupsJobID) {
			return true
		}
	}
	return false
}

func queryLPStatJobInfo(ctx context.Context, runner CommandRunner, queue string, cupsJobID string) (CUPSJobInfo, error) {
	// A. Check active (not-completed) queue
	activeOut, activeErr := runner(ctx, "lpstat", "-W", "not-completed", "-o", queue)
	if activeErr == nil && lpstatOutputContainsExactJobID(activeOut, cupsJobID) {
		activeBlock := extractJobBlock(string(activeOut), cupsJobID)
		if strings.Contains(strings.ToLower(activeBlock), "held") {
			return CUPSJobInfo{
				State:     CUPSJobStateHeld,
				Reasons:   []string{"job-held"},
				RawStatus: strings.TrimSpace(string(activeOut)),
			}, nil
		}
		// Job is active in CUPS queue. Check if printer queue is stopped or actively printing.
		pOut, pErr := runner(ctx, "lpstat", "-p", queue)
		if pErr == nil {
			pRaw := strings.ToLower(string(pOut))
			if strings.Contains(pRaw, "disabled") || strings.Contains(pRaw, "stopped") {
				if strings.Contains(pRaw, "filter failed") || strings.Contains(pRaw, "filter-failed") {
					return CUPSJobInfo{
						State:     CUPSJobStateAborted,
						Reasons:   []string{strings.TrimSpace(string(pOut))},
						RawStatus: strings.TrimSpace(string(pOut)),
					}, nil
				}
				reason := "printer-stopped"
				if strings.Contains(pRaw, "out of paper") || strings.Contains(pRaw, "media-empty") {
					reason = "media-empty"
				} else if strings.Contains(pRaw, "jam") {
					reason = "media-jam"
				} else if strings.Contains(pRaw, "cover") || strings.Contains(pRaw, "door") {
					reason = "cover-open"
				} else if strings.Contains(pRaw, "paused") {
					reason = "printer-paused"
				}
				return CUPSJobInfo{
					State:     CUPSJobStateProcessingStopped,
					Reasons:   []string{reason},
					RawStatus: strings.TrimSpace(string(pOut)),
				}, nil
			}
			if strings.Contains(pRaw, "now printing") {
				return CUPSJobInfo{
					State:     CUPSJobStateProcessing,
					RawStatus: strings.TrimSpace(string(pOut)),
				}, nil
			}
		}
		// If queue is idle or job waiting its turn
		return CUPSJobInfo{
			State:     CUPSJobStatePending,
			RawStatus: "queued in not-completed",
		}, nil
	}

	// B. Job is not in not-completed. Check completed jobs list.
	compOut, compErr := runner(ctx, "lpstat", "-W", "completed", "-l", "-o", queue)
	if compErr != nil {
		compOut, compErr = runner(ctx, "lpstat", "-W", "completed", "-o", queue)
	}

	if compErr == nil && lpstatOutputContainsExactJobID(compOut, cupsJobID) {
		jobBlock := extractJobBlock(string(compOut), cupsJobID)
		lower := strings.ToLower(jobBlock)
		if strings.Contains(lower, "job-completed-with-errors") || strings.Contains(lower, "completed-with-errors") {
			return CUPSJobInfo{
				State:     CUPSJobStateAborted,
				Reasons:   []string{"job-completed-with-errors"},
				RawStatus: strings.TrimSpace(jobBlock),
			}, nil
		}
		if strings.Contains(lower, "job-canceled") || strings.Contains(lower, "canceled") || strings.Contains(lower, "cancelled") {
			return CUPSJobInfo{
				State:     CUPSJobStateCanceled,
				Reasons:   []string{"job-canceled"},
				RawStatus: strings.TrimSpace(jobBlock),
			}, nil
		}
		if strings.Contains(lower, "aborted") || strings.Contains(lower, "filter failed") || strings.Contains(lower, "filter-failed") {
			return CUPSJobInfo{
				State:     CUPSJobStateAborted,
				Reasons:   []string{"job-aborted"},
				RawStatus: strings.TrimSpace(jobBlock),
			}, nil
		}
		if strings.Contains(lower, "job-completed-successfully") {
			return CUPSJobInfo{
				State:     CUPSJobStateCompleted,
				Reasons:   []string{"job-completed-successfully"},
				RawStatus: strings.TrimSpace(jobBlock),
			}, nil
		}

		// In completed list without positive completion alert: job did not finish successfully
		return CUPSJobInfo{
			State:     CUPSJobStateUnknown,
			Reasons:   []string{"job ended without job-completed-successfully confirmation"},
			RawStatus: strings.TrimSpace(jobBlock),
		}, nil
	}

	// C. If both active and completed queries succeeded (or returned clean output),
	// but the job is absent from both lists, state is UNKNOWN.
	if activeErr == nil && compErr == nil {
		return CUPSJobInfo{
			State:     CUPSJobStateUnknown,
			RawStatus: "job not listed in not-completed or completed",
		}, nil
	}

	// If commands had errors (e.g. CUPS communication failure)
	if activeErr != nil {
		return CUPSJobInfo{State: CUPSJobStateUnknown}, activeErr
	}
	return CUPSJobInfo{State: CUPSJobStateUnknown}, compErr
}

func extractJobBlock(output, jobID string) string {
	lines := strings.Split(output, "\n")
	var block []string
	found := false
	for _, line := range lines {
		if lpstatLineMatchesJobID(line, jobID) {
			found = true
			block = append(block, line)
			continue
		}
		if found {
			// In lpstat -l, indented lines belong to the current job
			if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "    ") {
				block = append(block, line)
			} else if strings.TrimSpace(line) != "" {
				// Next job started
				break
			}
		}
	}
	return strings.Join(block, "\n")
}

type cupsContextKey string

const (
	preserveCUPSJobKey cupsContextKey = "preserve_cups_job"
	preserveCheckerKey cupsContextKey = "preserve_checker"
)

// ContextWithPreserveCUPSJob returns a context carrying an atomic boolean flag.
// When the flag is true at cancellation time, MonitorCUPSJob will NOT invoke CUPS cancel.
func ContextWithPreserveCUPSJob(ctx context.Context, flag *atomic.Bool) context.Context {
	return context.WithValue(ctx, preserveCUPSJobKey, flag)
}

// ContextWithPreserveChecker returns a context carrying a dynamic predicate.
// When the predicate returns true at cancellation time, MonitorCUPSJob will NOT invoke CUPS cancel.
func ContextWithPreserveChecker(ctx context.Context, checker func() bool) context.Context {
	return context.WithValue(ctx, preserveCheckerKey, checker)
}

func shouldPreserveCUPSJob(ctx context.Context) bool {
	if flag, ok := ctx.Value(preserveCUPSJobKey).(*atomic.Bool); ok && flag != nil {
		if flag.Load() {
			return true
		}
	}
	if checker, ok := ctx.Value(preserveCheckerKey).(func() bool); ok && checker != nil {
		if checker() {
			return true
		}
	}
	return false
}

// OwnershipViolationError indicates a confirmed unrelated active CUPS job on the queue.
type OwnershipViolationError struct {
	Reason string
}

func (e *OwnershipViolationError) Error() string {
	if e == nil {
		return "printer ownership violation"
	}
	return e.Reason
}

// CounterBaseline captures durable pre-submission hardware counter evidence.
type CounterBaseline struct {
	HasBaseline               bool
	Value                     int64
	Index                     string
	Unit                      int64
	ObservedAt                time.Time
	PersistedSheets           int
	HighestValidLife          int64
	HasHighestValidLife       bool
	AttributionInvalid        bool
	AttributionInvalidReason  string
	SettleWindow              time.Duration
	OnCounterAccepted         func(value int64, index string, unit int64, observedAt time.Time) error
	OnAttributionInvalid      func(reason string) error
	BeginEvidenceVerification func() error
	EndEvidenceVerification   func() error
	OnCUPSCompleted           func()
	VerifyQueuesEmpty         func(ctx context.Context) error
	VerifyFinalHealth         func(ctx context.Context) error
}

// FinalHealthFaultError indicates a confirmed blocking hardware fault observed during final health verification.
type FinalHealthFaultError struct {
	Reason string
}

func (e *FinalHealthFaultError) Error() string {
	if e == nil {
		return "hardware interruption on completion"
	}
	return e.Reason
}

// CompletionPendingError indicates CUPS reported job-completed-successfully, but
// post-terminal physical verification evidence is still pending (non-terminal).
type CompletionPendingError struct {
	Reason string
}

func (e *CompletionPendingError) Error() string {
	if e == nil {
		return "completion verification pending"
	}
	return e.Reason
}

// AttributionCompromisedError indicates a definitive counter anomaly or ownership violation.
type AttributionCompromisedError struct {
	Reason string
}

func (e *AttributionCompromisedError) Error() string {
	if e == nil {
		return "physical attribution compromised"
	}
	return e.Reason
}

// ExpectedCounterDelta returns the expected hardware counter delta for the job given its unit.
// For RFC 3805 unit 7 (impressions), each imposed content side is 1 impression, so expected
// impressions across copies is TotalPages * Copies (unused duplex backs are not assumed to
// increment hardware impression counters).
// For unit 8 (sheets) or uncalibrated mock unit 0, expected delta equals TotalSheets.
func ExpectedCounterDelta(cmd contracts.PrintJobCommand, unit int64) int {
	if cmd.TotalSheets <= 0 {
		return 0
	}
	if cmd.Duplex == contracts.DuplexSimplex || unit != 7 {
		return cmd.TotalSheets
	}
	if cmd.TotalPages <= 0 || cmd.Copies <= 0 {
		return 0
	}
	p := int64(cmd.TotalPages)
	c := int64(cmd.Copies)
	if p > math.MaxInt64/c {
		return 0
	}
	expected := p * c
	if expected > int64(math.MaxInt) {
		return 0
	}
	return int(expected)
}

// ImpressionsToSheets converts attributable hardware counter delta into cumulative physical sheets.
// For unit 7 (impressions) on duplex jobs, each collated copy starts on a new sheet:
//
//	completeCopies = D / P, remainingImpressions = D % P
//	sheets = completeCopies * S + ceil(remainingImpressions / 2)
//
// where P = TotalPages (content sides per copy) and S = ceil(P / 2) (sheets per copy).
func ImpressionsToSheets(cmd contracts.PrintJobCommand, unit int64, delta int64) int {
	if delta <= 0 || cmd.TotalSheets <= 0 {
		return 0
	}
	if cmd.Duplex == contracts.DuplexSimplex || unit != 7 {
		if delta >= int64(cmd.TotalSheets) {
			return cmd.TotalSheets
		}
		return int(delta)
	}
	p := int64(cmd.TotalPages)
	c := int64(cmd.Copies)
	if p <= 0 || c <= 0 {
		return 0
	}
	if p > math.MaxInt64/c {
		return 0
	}
	expected := p * c
	d := delta
	if d > expected {
		d = expected
	}
	sheetsPerCopy := (p-1)/2 + 1
	completeCopies := d / p
	remImpressions := d % p
	if completeCopies > math.MaxInt64/sheetsPerCopy {
		return cmd.TotalSheets
	}
	sheets := completeCopies * sheetsPerCopy
	if remImpressions > 0 {
		sheets += (remImpressions-1)/2 + 1
	}
	if sheets > int64(cmd.TotalSheets) {
		return cmd.TotalSheets
	}
	return int(sheets)
}

func isValidPageCounterReading(telem HardwareTelemetry) error {
	if !telem.Online {
		return errors.New("printer telemetry offline")
	}
	if !telem.HasLife || telem.LifeCount < 0 {
		return errors.New("missing or negative hardware counter reading")
	}
	if !telem.HasCounterMeta {
		return errors.New("missing hardware counter unit metadata")
	}
	if _, valid := FormatMarkerCounterUnit(telem.CounterUnit); !valid {
		return fmt.Errorf("unsupported hardware counter unit %d (%s)", telem.CounterUnit, telem.CounterUnitName)
	}
	if strings.TrimSpace(telem.CounterIndex) == "" {
		return errors.New("missing hardware counter marker identity")
	}
	if !telem.HasFlags {
		return errors.New("missing hardware fault bitmask evidence")
	}
	if telem.ObservedAt.IsZero() {
		return errors.New("missing hardware counter observation timestamp")
	}
	now := time.Now().UTC()
	if telem.ObservedAt.After(now.Add(contracts.FutureHealthTimestampTolerance)) {
		return fmt.Errorf("hardware counter observation timestamp %s is in the future", telem.ObservedAt.Format(time.RFC3339Nano))
	}
	if now.Sub(telem.ObservedAt) > contracts.DefaultTelemetryMaxAge {
		return fmt.Errorf("stale hardware counter reading (age %s exceeds %s)", now.Sub(telem.ObservedAt).Round(time.Millisecond), contracts.DefaultTelemetryMaxAge)
	}
	return nil
}

func isPrinterQuiescent(telem HardwareTelemetry) bool {
	st := strings.ToUpper(strings.TrimSpace(telem.StatusState))
	return st == "IDLE" || st == "READY"
}

func hasPositiveCUPSCompletionEvidence(info CUPSJobInfo) bool {
	hasSuccess := false
	for _, r := range info.Reasons {
		lr := strings.ToLower(strings.TrimSpace(r))
		if strings.Contains(lr, "completed-with-errors") || strings.Contains(lr, "aborted") || strings.Contains(lr, "canceled") || strings.Contains(lr, "cancelled") || strings.Contains(lr, "filter-failed") {
			return false
		}
		if lr == "job-completed-successfully" {
			hasSuccess = true
		}
	}
	return hasSuccess
}

func hasBlockingTelemetryFlags(telem HardwareTelemetry) (bool, string) {
	if !telem.HasFlags {
		return false, ""
	}
	if telem.Flags.Jammed {
		return true, "paper feed jam detected in printer"
	}
	if telem.Flags.DoorOpen {
		return true, "printer cover is open"
	}
	if telem.Flags.NoPaper || telem.Flags.InputTrayEmpty {
		return true, "printer paper tray is empty"
	}
	return false, ""
}

func inspectLocalCUPSActiveQueue(ctx context.Context, runner CommandRunner, queue, currentCUPSJobID string, requireEmpty bool) error {
	if runner == nil {
		runner = defaultCommandRunner
	}
	if strings.TrimSpace(queue) == "" {
		return errors.New("queue name cannot be empty")
	}
	out, err := runner(ctx, "lpstat", "-W", "not-completed", "-o", queue)
	if err != nil {
		return fmt.Errorf("failed to query active CUPS jobs for queue %q: %w", queue, err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil
	}
	prefix := queue + "-"
	var unrelatedErr *OwnershipViolationError
	var malformedErr error
	var activeErr error
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		jid := fields[0]
		if !strings.HasPrefix(jid, prefix) || extractJobNumber(jid) == "" {
			if malformedErr == nil {
				malformedErr = fmt.Errorf("malformed active CUPS job entry %q on queue %q", trimmed, queue)
			}
			continue
		}
		if currentCUPSJobID != "" && jid != currentCUPSJobID {
			if unrelatedErr == nil {
				unrelatedErr = &OwnershipViolationError{
					Reason: fmt.Sprintf("unrelated active CUPS job %s present on queue %q", jid, queue),
				}
			}
			continue
		}
		if currentCUPSJobID == "" {
			if activeErr == nil {
				activeErr = fmt.Errorf("unrelated active CUPS job %s present on queue %q", jid, queue)
			}
			continue
		}
		if requireEmpty && activeErr == nil {
			activeErr = fmt.Errorf("active CUPS job %s still present on queue %q", jid, queue)
		}
	}
	if unrelatedErr != nil {
		return unrelatedErr
	}
	if malformedErr != nil {
		return malformedErr
	}
	if activeErr != nil {
		return activeErr
	}
	return nil
}

// VerifyNoUnrelatedActiveCUPSJob checks lpstat -W not-completed for unrelated active jobs on queue.
// Fails closed on query errors, malformed lines, or any active job not matching allowedCUPSJobID.
func VerifyNoUnrelatedActiveCUPSJob(ctx context.Context, runner CommandRunner, queue, allowedCUPSJobID string) error {
	return inspectLocalCUPSActiveQueue(ctx, runner, queue, allowedCUPSJobID, false)
}

// VerifyLocalCUPSQueueEmpty checks that the local CUPS queue has no active jobs.
// Inspects the entire queue response so confirmed unrelated ownership takes precedence over
// current-job settling, and malformed/inconclusive evidence fails closed.
func VerifyLocalCUPSQueueEmpty(ctx context.Context, runner CommandRunner, queue, currentCUPSJobID string) error {
	return inspectLocalCUPSActiveQueue(ctx, runner, queue, currentCUPSJobID, true)
}

// CUPSPrintHooks provides durable persistence callbacks and SNMP configuration during CUPS submission and lifecycle.
type CUPSPrintHooks struct {
	OnSubmittingWithBaseline  func(baseline CounterBaseline) error
	OnSubmitted               func(cupsJobID string) error
	SNMPConfig                *SNMPConfig
	TelemetryPoller           func(ctx context.Context) HardwareTelemetry
	SelectedTelemetryPoller   func(ctx context.Context, counterIndex string) HardwareTelemetry
	PreserveJobOnCancel       func() bool
	SettleWindow              time.Duration
	OnCounterAccepted         func(value int64, index string, unit int64, observedAt time.Time) error
	OnAttributionInvalid      func(reason string) error
	BeginEvidenceVerification func() error
	EndEvidenceVerification   func() error
	OnCUPSCompleted           func()
	VerifyQueuesEmpty         func(ctx context.Context) error
	VerifyFinalHealth         func(ctx context.Context) error
}

// PrintPDFWithCUPS submits a PDF file to the specified CUPS queue via the lp command
// and monitors its progress until completion.
func PrintPDFWithCUPS(
	ctx context.Context,
	queue string,
	cmd contracts.PrintJobCommand,
	pdfPath string,
	onPage func(sheetsCompleted int),
) error {
	return PrintPDFWithCUPSHooksCustom(ctx, defaultCommandRunner, queue, cmd, pdfPath, onPage, 500*time.Millisecond, nil)
}

// PrintPDFWithCUPSCustom allows injection of a custom command runner and polling interval for testing.
func PrintPDFWithCUPSCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	pdfPath string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
) error {
	return PrintPDFWithCUPSHooksCustom(ctx, runner, queue, cmd, pdfPath, onPage, pollInterval, nil)
}

// BuildCUPSPrintArgs validates the print command and constructs the canonical lp arguments.
func BuildCUPSPrintArgs(queue string, cmd contracts.PrintJobCommand, pdfPath string) ([]string, error) {
	if strings.TrimSpace(queue) == "" {
		return nil, errors.New("queue name cannot be empty")
	}
	if strings.TrimSpace(pdfPath) == "" {
		return nil, errors.New("pdf path cannot be empty")
	}
	if strings.TrimSpace(cmd.JobID) == "" {
		return nil, errors.New("job_id cannot be empty")
	}

	plan, err := printplan.ValidateCommand(cmd)
	if err != nil {
		return nil, fmt.Errorf("invalid print command: %w", err)
	}
	if plan.Copies > 999 {
		return nil, fmt.Errorf("copies must be between 1 and 999, got %d", plan.Copies)
	}

	lpArgs := []string{
		"-d", queue,
		"-n", strconv.Itoa(plan.Copies),
		"-t", cmd.JobID,
		"-o", "media=A4",
		"-o", "print-scaling=fit",
		"-o", "number-up=" + strconv.Itoa(plan.PagesPerSheet),
		"-o", "number-up-layout=lrtb",
		"-o", "collate=true",
		"-o", "multiple-document-handling=separate-documents-collated-copies",
	}

	switch plan.Duplex {
	case contracts.DuplexLongEdge:
		lpArgs = append(lpArgs, "-o", "sides=two-sided-long-edge")
	case contracts.DuplexShortEdge:
		lpArgs = append(lpArgs, "-o", "sides=two-sided-short-edge")
	default:
		lpArgs = append(lpArgs, "-o", "sides=one-sided")
	}

	if plan.ColorMode == "COLOR" {
		lpArgs = append(lpArgs, "-o", "print-color-mode=color")
	} else {
		lpArgs = append(lpArgs, "-o", "print-color-mode=monochrome")
	}

	switch plan.Orientation {
	case "PORTRAIT":
		lpArgs = append(lpArgs, "-o", "orientation-requested=3")
	case "LANDSCAPE":
		lpArgs = append(lpArgs, "-o", "orientation-requested=4")
	}

	lpArgs = append(lpArgs, pdfPath)
	return lpArgs, nil
}

// PrintPDFWithCUPSHooksCustom executes submission with optional pre- and post-submission hooks.
func PrintPDFWithCUPSHooksCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	pdfPath string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
	hooks *CUPSPrintHooks,
) error {
	if ctx == nil {
		return errors.New("context cannot be nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(queue) == "" {
		return errors.New("queue name cannot be empty")
	}
	if strings.TrimSpace(pdfPath) == "" {
		return errors.New("pdf path cannot be empty")
	}
	if cmd.JobID == "" {
		return errors.New("job_id cannot be empty")
	}
	if cmd.Copies < 1 || cmd.Copies > 999 {
		return fmt.Errorf("copies must be between 1 and 999, got %d", cmd.Copies)
	}
	if cmd.TotalSheets < 1 {
		return fmt.Errorf("total_sheets must be >= 1, got %d", cmd.TotalSheets)
	}
	if runner == nil {
		runner = defaultCommandRunner
	}

	// 1. Build canonical lp command arguments
	lpArgs, err := BuildCUPSPrintArgs(queue, cmd, pdfPath)
	if err != nil {
		return err
	}

	var snmpCfg *SNMPConfig
	var telemPoller func(context.Context) HardwareTelemetry
	if hooks != nil {
		snmpCfg = hooks.SNMPConfig
		telemPoller = hooks.TelemetryPoller
		if hooks.PreserveJobOnCancel != nil {
			ctx = ContextWithPreserveChecker(ctx, hooks.PreserveJobOnCancel)
		}
	}
	if telemPoller == nil && snmpCfg != nil {
		cfgCopy := *snmpCfg
		telemPoller = func(pCtx context.Context) HardwareTelemetry {
			return PollHardwareTelemetry(pCtx, cfgCopy)
		}
	}

	if telemPoller == nil {
		return fmt.Errorf("pre-submission counter telemetry poller is required for job %s", cmd.JobID)
	}
	if hooks == nil || hooks.OnSubmittingWithBaseline == nil {
		return fmt.Errorf("pre-submission durable baseline persistence hook is required for job %s", cmd.JobID)
	}
	if err := VerifyNoUnrelatedActiveCUPSJob(ctx, runner, queue, ""); err != nil {
		return fmt.Errorf("pre-submission printer ownership check failed for job %s: %w", cmd.JobID, err)
	}

	initialTelem := telemPoller(ctx)
	if err := isValidPageCounterReading(initialTelem); err != nil {
		return fmt.Errorf("pre-submission counter baseline acquisition failed for job %s: %w", cmd.JobID, err)
	}
	if fault, reason := hasBlockingTelemetryFlags(initialTelem); fault {
		return fmt.Errorf("pre-submission hardware fault blocks submission for job %s: %s", cmd.JobID, reason)
	}
	if !isPrinterQuiescent(initialTelem) {
		return fmt.Errorf("pre-submission hardware state %q is not quiescent for job %s", initialTelem.StatusState, cmd.JobID)
	}
	baseline := CounterBaseline{
		HasBaseline:               true,
		Value:                     initialTelem.LifeCount,
		Index:                     initialTelem.CounterIndex,
		Unit:                      initialTelem.CounterUnit,
		ObservedAt:                initialTelem.ObservedAt,
		SettleWindow:              hooks.SettleWindow,
		OnCounterAccepted:         hooks.OnCounterAccepted,
		OnAttributionInvalid:      hooks.OnAttributionInvalid,
		BeginEvidenceVerification: hooks.BeginEvidenceVerification,
		EndEvidenceVerification:   hooks.EndEvidenceVerification,
		OnCUPSCompleted:           hooks.OnCUPSCompleted,
		VerifyQueuesEmpty:         hooks.VerifyQueuesEmpty,
		VerifyFinalHealth:         hooks.VerifyFinalHealth,
	}
	log.Printf("[CUPS-SNMP] Pre-submission baseline counter for job %s: %d (index=%q, unit=%d)", cmd.JobID, baseline.Value, baseline.Index, baseline.Unit)

	log.Printf("[CUPS] Submitting print job %s to queue %q: lp %s", cmd.JobID, queue, strings.Join(lpArgs, " "))

	if err := hooks.OnSubmittingWithBaseline(baseline); err != nil {
		return fmt.Errorf("pre-submission hook failed; submission not attempted for job %s: %w", cmd.JobID, err)
	}

	// 2. Submit print job via lp
	out, err := runner(ctx, "lp", lpArgs...)
	if err != nil {
		return fmt.Errorf("failed to submit job to CUPS queue %q: %w (output: %s)", queue, err, strings.TrimSpace(string(out)))
	}

	outputStr := string(out)
	match := cupsJobIDRegex.FindStringSubmatch(outputStr)
	if len(match) < 2 {
		return fmt.Errorf("unable to parse CUPS request id from lp output: %q", strings.TrimSpace(outputStr))
	}
	cupsJobID := match[1]
	log.Printf("[CUPS] Job %s assigned CUPS request ID: %s", cmd.JobID, cupsJobID)

	if hooks.OnSubmitted != nil {
		if err := hooks.OnSubmitted(cupsJobID); err != nil {
			return fmt.Errorf("post-submission hook failed for accepted CUPS job %s (job %s): %w", cupsJobID, cmd.JobID, err)
		}
	}

	monitorPoller := telemPoller
	if hooks.SelectedTelemetryPoller != nil {
		selPoller := hooks.SelectedTelemetryPoller
		monitorPoller = func(pCtx context.Context) HardwareTelemetry {
			return selPoller(pCtx, baseline.Index)
		}
	} else if hooks.TelemetryPoller == nil && snmpCfg != nil {
		cfgCopy := *snmpCfg
		monitorPoller = func(pCtx context.Context) HardwareTelemetry {
			return PollSelectedCounterTelemetry(pCtx, cfgCopy, baseline.Index)
		}
	}

	// 3. Monitor CUPS job using the original pre-submission baseline and selected counter identity
	return MonitorCUPSJobWithTelemetryBaselineCustom(ctx, runner, queue, cmd, cupsJobID, onPage, pollInterval, monitorPoller, baseline)
}

// MonitorCUPSJobCustom monitors an active or queued CUPS job until completion, failure, or context cancellation.
func MonitorCUPSJobCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	cupsJobID string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
) error {
	return MonitorCUPSJobWithSNMPCustom(ctx, runner, queue, cmd, cupsJobID, onPage, pollInterval, nil)
}

// MonitorCUPSJobWithSNMPCustom monitors an active or queued CUPS job with optional SNMP hardware-truth verification.
func MonitorCUPSJobWithSNMPCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	cupsJobID string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
	snmpCfg *SNMPConfig,
) error {
	var poller func(ctx context.Context) HardwareTelemetry
	if snmpCfg != nil && strings.TrimSpace(snmpCfg.Target) != "" {
		poller = func(c context.Context) HardwareTelemetry {
			return PollHardwareTelemetry(c, *snmpCfg)
		}
	}
	return MonitorCUPSJobWithTelemetryCustom(ctx, runner, queue, cmd, cupsJobID, onPage, pollInterval, poller)
}

// MonitorCUPSJobWithTelemetryCustom monitors an active or queued CUPS job with hardware-truth verification from a telemetry poller.
func MonitorCUPSJobWithTelemetryCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	cupsJobID string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
	telemetryPoller func(ctx context.Context) HardwareTelemetry,
) error {
	return MonitorCUPSJobWithTelemetryBaselineCustom(ctx, runner, queue, cmd, cupsJobID, onPage, pollInterval, telemetryPoller, CounterBaseline{})
}

type counterAttributionTracker struct {
	cmd               contracts.PrintJobCommand
	baseline          CounterBaseline
	onPage            func(sheetsCompleted int)
	expectedDelta     int
	lastOdometerSheet int
	lastValidLife     int64
	hasAcceptedLife   bool
	counterAnomalyErr error
	guardPoisoned     bool
}

func validateBaselineInputs(
	ctx context.Context,
	runner CommandRunner,
	cupsJobID string,
	pollInterval time.Duration,
	telemetryPoller func(ctx context.Context) HardwareTelemetry,
	baseline CounterBaseline,
	cmd contracts.PrintJobCommand,
) (CommandRunner, time.Duration, error) {
	if ctx == nil {
		return nil, 0, errors.New("context cannot be nil")
	}
	if runner == nil {
		runner = defaultCommandRunner
	}
	if strings.TrimSpace(cupsJobID) == "" {
		return nil, 0, errors.New("cupsJobID cannot be empty")
	}
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}
	if telemetryPoller == nil {
		return nil, 0, errors.New("hardware counter telemetry poller is required")
	}
	if !baseline.HasBaseline || baseline.Value < 0 || strings.TrimSpace(baseline.Index) == "" || baseline.ObservedAt.IsZero() {
		return nil, 0, errors.New("missing or incomplete original pre-submission counter baseline")
	}
	if _, valid := FormatMarkerCounterUnit(baseline.Unit); !valid {
		return nil, 0, fmt.Errorf("unsupported baseline counter unit %d", baseline.Unit)
	}
	if baseline.PersistedSheets < 0 || baseline.PersistedSheets > cmd.TotalSheets {
		return nil, 0, fmt.Errorf("invalid persisted progress watermark %d for job %s (total sheets %d)", baseline.PersistedSheets, cmd.JobID, cmd.TotalSheets)
	}
	return runner, pollInterval, nil
}

func newCounterAttributionTracker(cmd contracts.PrintJobCommand, baseline CounterBaseline, onPage func(int)) *counterAttributionTracker {
	lastValidLife := baseline.Value
	if baseline.HasHighestValidLife && baseline.HighestValidLife > lastValidLife {
		lastValidLife = baseline.HighestValidLife
	}
	return &counterAttributionTracker{
		cmd:               cmd,
		baseline:          baseline,
		onPage:            onPage,
		expectedDelta:     ExpectedCounterDelta(cmd, baseline.Unit),
		lastOdometerSheet: baseline.PersistedSheets,
		lastValidLife:     lastValidLife,
		hasAcceptedLife:   baseline.HasHighestValidLife,
	}
}

func (t *counterAttributionTracker) beginEvidenceVerification() error {
	if t.baseline.BeginEvidenceVerification == nil {
		return nil
	}
	if err := t.baseline.BeginEvidenceVerification(); err != nil {
		return fmt.Errorf("failed to establish durable evidence verification guard: %w", err)
	}
	return nil
}

func (t *counterAttributionTracker) endEvidenceVerification() error {
	if t.guardPoisoned {
		return errors.New("refusing to clear unresolved durable evidence verification guard after earlier failure")
	}
	if t.baseline.EndEvidenceVerification == nil {
		return nil
	}
	if err := t.baseline.EndEvidenceVerification(); err != nil {
		t.guardPoisoned = true
		return fmt.Errorf("failed to clear durable evidence verification guard: %w", err)
	}
	return nil
}

func (t *counterAttributionTracker) markAnomaly(reason string) error {
	t.guardPoisoned = true
	if t.baseline.BeginEvidenceVerification != nil {
		if guardErr := t.baseline.BeginEvidenceVerification(); guardErr != nil {
			t.counterAnomalyErr = &AttributionCompromisedError{
				Reason: fmt.Sprintf("%s (failed to establish durable evidence guard: %v)", reason, guardErr),
			}
			return t.counterAnomalyErr
		}
	}
	if t.baseline.OnAttributionInvalid != nil {
		if persistErr := t.baseline.OnAttributionInvalid(reason); persistErr != nil {
			t.counterAnomalyErr = &AttributionCompromisedError{
				Reason: fmt.Sprintf("%s (failed to persist attribution invalidation: %v)", reason, persistErr),
			}
			return t.counterAnomalyErr
		}
	}
	t.counterAnomalyErr = &AttributionCompromisedError{Reason: reason}
	return t.counterAnomalyErr
}

func (t *counterAttributionTracker) validateAndTrackCounter(telem HardwareTelemetry) (int64, error) {
	if t.counterAnomalyErr != nil {
		return 0, t.counterAnomalyErr
	}
	if err := isValidPageCounterReading(telem); err != nil {
		return 0, err
	}
	if telem.CounterIndex != t.baseline.Index {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: marker identity changed from %q to %q", t.baseline.Index, telem.CounterIndex))
	}
	if telem.CounterUnit != t.baseline.Unit {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: unit changed from %d to %d", t.baseline.Unit, telem.CounterUnit))
	}
	if telem.LifeCount < t.baseline.Value {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: hardware counter decreased/reset from %d to %d", t.baseline.Value, telem.LifeCount))
	}
	if telem.LifeCount < t.lastValidLife {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: hardware counter regressed from %d to %d", t.lastValidLife, telem.LifeCount))
	}
	delta := telem.LifeCount - t.baseline.Value
	if delta < int64(t.baseline.PersistedSheets) {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: counter delta %d is inconsistent with persisted progress %d sheets", delta, t.baseline.PersistedSheets))
	}
	if t.expectedDelta <= 0 {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: invalid expected counter delta %d", t.expectedDelta))
	}
	if delta > int64(t.expectedDelta) {
		return 0, t.markAnomaly(fmt.Sprintf("counter anomaly: unexpected counter increase %d exceeds expected %d", delta, t.expectedDelta))
	}
	if !t.hasAcceptedLife || telem.LifeCount > t.lastValidLife {
		if t.baseline.OnCounterAccepted != nil {
			obsAt := telem.ObservedAt
			if obsAt.IsZero() {
				obsAt = time.Now().UTC()
			}
			if err := t.baseline.OnCounterAccepted(telem.LifeCount, telem.CounterIndex, telem.CounterUnit, obsAt); err != nil {
				t.guardPoisoned = true
				return 0, fmt.Errorf("failed to persist accepted counter evidence: %w", err)
			}
		}
		t.hasAcceptedLife = true
		t.lastValidLife = telem.LifeCount
	}
	curSheets := ImpressionsToSheets(t.cmd, t.baseline.Unit, delta)
	if curSheets > t.lastOdometerSheet && curSheets <= t.cmd.TotalSheets {
		t.lastOdometerSheet = curSheets
		log.Printf("[CUPS-SNMP] Attributable hardware counter delta for job %s: %d/%d (%d/%d sheets)", t.cmd.JobID, delta, t.expectedDelta, curSheets, t.cmd.TotalSheets)
		if t.onPage != nil {
			t.onPage(curSheets)
		}
	}
	return delta, nil
}

func (t *counterAttributionTracker) settleEvidence(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cupsJobID string,
	pollInterval time.Duration,
	telemetryPoller func(ctx context.Context) HardwareTelemetry,
) error {
	if t.counterAnomalyErr != nil {
		return t.counterAnomalyErr
	}
	if gErr := t.beginEvidenceVerification(); gErr != nil {
		return gErr
	}
	if err := VerifyNoUnrelatedActiveCUPSJob(ctx, runner, queue, cupsJobID); err != nil {
		var ownershipErr *OwnershipViolationError
		if errors.As(err, &ownershipErr) {
			return t.markAnomaly(fmt.Sprintf("final reconciliation printer ownership check failed for job %s: %v", t.cmd.JobID, err))
		}
		if gErr := t.endEvidenceVerification(); gErr != nil {
			return gErr
		}
		return &CompletionPendingError{
			Reason: fmt.Sprintf("completion verification pending for job %s (local queue check unavailable: %v)", t.cmd.JobID, err),
		}
	}
	if gErr := t.endEvidenceVerification(); gErr != nil {
		return gErr
	}
	terminalAt := time.Now().UTC()
	verifyBudget := t.baseline.SettleWindow
	if verifyBudget <= 0 {
		verifyBudget = 10 * time.Second
	}
	verifyDeadline := time.Now().Add(verifyBudget)
	var lastVerifyErr error
	for {
		remaining := time.Until(verifyDeadline)
		if remaining <= 0 {
			return &CompletionPendingError{
				Reason: fmt.Sprintf("completion verification pending for job %s: %v", t.cmd.JobID, lastVerifyErr),
			}
		}
		if gErr := t.beginEvidenceVerification(); gErr != nil {
			return gErr
		}
		attemptCtx, attemptCancel := context.WithDeadline(ctx, verifyDeadline)
		// Always require a fresh post-terminal observation (never reuse pre-terminal tickTelem).
		telem := telemetryPoller(attemptCtx)
		if fault, reason := hasBlockingTelemetryFlags(telem); fault {
			attemptCancel()
			_ = t.endEvidenceVerification()
			return fmt.Errorf("hardware interruption on completion: %s", reason)
		}
		if telem.ObservedAt.Before(terminalAt) {
			lastVerifyErr = fmt.Errorf("stale pre-terminal hardware observation (%s < %s)", telem.ObservedAt.Format(time.RFC3339Nano), terminalAt.Format(time.RFC3339Nano))
		} else {
			delta, cErr := t.validateAndTrackCounter(telem)
			if t.counterAnomalyErr != nil {
				attemptCancel()
				return t.counterAnomalyErr
			}
			if cErr != nil {
				if t.guardPoisoned {
					attemptCancel()
					return cErr
				}
				lastVerifyErr = cErr
			} else if delta < int64(t.expectedDelta) {
				lastVerifyErr = fmt.Errorf("physical output incomplete (attributable impressions %d/%d, verified physical: %d/%d)", delta, t.expectedDelta, t.lastOdometerSheet, t.cmd.TotalSheets)
			} else if !isPrinterQuiescent(telem) {
				lastVerifyErr = fmt.Errorf("completion verification incomplete: printer state %q not quiescent", telem.StatusState)
			} else {
				queueOK := true
				if t.baseline.VerifyQueuesEmpty != nil {
					if qErr := t.baseline.VerifyQueuesEmpty(attemptCtx); qErr != nil {
						var ownershipErr *OwnershipViolationError
						if errors.As(qErr, &ownershipErr) {
							attemptCancel()
							return t.markAnomaly(qErr.Error())
						}
						lastVerifyErr = qErr
						queueOK = false
					}
				}
				if queueOK {
					healthOK := true
					if t.baseline.VerifyFinalHealth != nil {
						if hErr := t.baseline.VerifyFinalHealth(attemptCtx); hErr != nil {
							var faultErr *FinalHealthFaultError
							if errors.As(hErr, &faultErr) {
								attemptCancel()
								_ = t.endEvidenceVerification()
								return hErr
							}
							lastVerifyErr = hErr
							healthOK = false
						}
					}
					if healthOK {
						attemptCancel()
						return t.endEvidenceVerification()
					}
				}
			}
		}
		attemptCancel()
		if gErr := t.endEvidenceVerification(); gErr != nil {
			return gErr
		}

		remaining = time.Until(verifyDeadline)
		if remaining <= 0 {
			return &CompletionPendingError{
				Reason: fmt.Sprintf("completion verification pending for job %s: %v", t.cmd.JobID, lastVerifyErr),
			}
		}
		waitDur := pollInterval
		if remaining < waitDur {
			waitDur = remaining
		}
		select {
		case <-ctx.Done():
			if lastVerifyErr != nil {
				return &CompletionPendingError{
					Reason: fmt.Sprintf("completion verification pending for job %s (%v): %v", t.cmd.JobID, ctx.Err(), lastVerifyErr),
				}
			}
			return &CompletionPendingError{
				Reason: fmt.Sprintf("completion verification interrupted by context for job %s: %v", t.cmd.JobID, ctx.Err()),
			}
		case <-time.After(waitDur):
		}
	}
}

// SettleCompletedCUPSJobEvidence runs only the post-completion evidence-only verification phase
// after positive CUPS completion has already been observed, without restarting active-job monitoring.
func SettleCompletedCUPSJobEvidence(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	cupsJobID string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
	telemetryPoller func(ctx context.Context) HardwareTelemetry,
	baseline CounterBaseline,
) error {
	var err error
	runner, pollInterval, err = validateBaselineInputs(ctx, runner, cupsJobID, pollInterval, telemetryPoller, baseline, cmd)
	if err != nil {
		return err
	}
	if baseline.AttributionInvalid {
		reason := strings.TrimSpace(baseline.AttributionInvalidReason)
		if reason == "" {
			reason = fmt.Sprintf("definitive counter attribution violation previously recorded for job %s", cmd.JobID)
		}
		return &AttributionCompromisedError{Reason: reason}
	}
	tracker := newCounterAttributionTracker(cmd, baseline, onPage)
	return tracker.settleEvidence(ctx, runner, queue, cupsJobID, pollInterval, telemetryPoller)
}

// MonitorCUPSJobWithTelemetryBaselineCustom monitors a CUPS job using a pre-captured original counter baseline
// and enforces combined-evidence completion (CUPS completed + attributable impressions + healthy + quiescent).
func MonitorCUPSJobWithTelemetryBaselineCustom(
	ctx context.Context,
	runner CommandRunner,
	queue string,
	cmd contracts.PrintJobCommand,
	cupsJobID string,
	onPage func(sheetsCompleted int),
	pollInterval time.Duration,
	telemetryPoller func(ctx context.Context) HardwareTelemetry,
	baseline CounterBaseline,
) error {
	var err error
	runner, pollInterval, err = validateBaselineInputs(ctx, runner, cupsJobID, pollInterval, telemetryPoller, baseline, cmd)
	if err != nil {
		return err
	}
	if baseline.AttributionInvalid {
		reason := strings.TrimSpace(baseline.AttributionInvalidReason)
		if reason == "" {
			reason = fmt.Sprintf("definitive counter attribution violation previously recorded for job %s", cmd.JobID)
		}
		return &AttributionCompromisedError{Reason: reason}
	}
	tracker := newCounterAttributionTracker(cmd, baseline, onPage)

	if gErr := tracker.beginEvidenceVerification(); gErr != nil {
		return gErr
	}
	if err := VerifyNoUnrelatedActiveCUPSJob(ctx, runner, queue, cupsJobID); err != nil {
		var ownershipErr *OwnershipViolationError
		if errors.As(err, &ownershipErr) {
			return tracker.markAnomaly(fmt.Sprintf("printer ownership check failed during monitoring for job %s: %v", cmd.JobID, err))
		}
		_ = tracker.endEvidenceVerification()
		return fmt.Errorf("printer ownership check failed during monitoring for job %s: %w", cmd.JobID, err)
	}
	if gErr := tracker.endEvidenceVerification(); gErr != nil {
		return gErr
	}

	log.Printf("[CUPS-SNMP] Using original pre-submission baseline counter for job %s: %d (index=%q, unit=%d, persisted_sheets=%d)", cmd.JobID, baseline.Value, baseline.Index, baseline.Unit, baseline.PersistedSheets)

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	consecutiveUnknown := 0
	const maxUnknownRetries = 3

	consecutivePollErrors := 0
	const maxPollErrors = 10

	var lastState CUPSJobState

	for {
		select {
		case <-ctx.Done():
			if shouldPreserveCUPSJob(ctx) {
				log.Printf("[CUPS] Monitoring stopped for job %s (CUPS ID %s) with job preservation flag; holding job in CUPS for safe reconciliation", cmd.JobID, cupsJobID)
				holdCtx, holdTimeout := context.WithTimeout(context.Background(), 2*time.Second)
				holdRes := HoldAndVerifyCUPSJob(holdCtx, runner, queue, cupsJobID)
				holdTimeout()
				if holdRes.HoldErr != nil {
					log.Printf("[CUPS] Warning: hold request on cancellation failed for job %s: %v", cupsJobID, holdRes.HoldErr)
				}
				return ctx.Err()
			}
			cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = runner(cancelCtx, "cancel", cupsJobID)
			cancelTimeout()
			return ctx.Err()

		case <-ticker.C:
			if gErr := tracker.beginEvidenceVerification(); gErr != nil {
				return gErr
			}
			tickTelem := telemetryPoller(ctx)
			if fault, reason := hasBlockingTelemetryFlags(tickTelem); fault {
				_ = tracker.endEvidenceVerification()
				log.Printf("[CUPS-SNMP] Hardware fault (%s) during job %s; placing job on hold in CUPS", reason, cupsJobID)
				holdCtx, holdTimeout := context.WithTimeout(context.Background(), 2*time.Second)
				holdRes := HoldAndVerifyCUPSJob(holdCtx, runner, queue, cupsJobID)
				holdTimeout()
				if holdRes.HoldErr != nil {
					log.Printf("[CUPS-SNMP] Warning: hold request failed during fault for job %s: %v", cupsJobID, holdRes.HoldErr)
				}
				return fmt.Errorf("hardware interruption: %s", reason)
			}

			if tickTelem.Online && tickTelem.HasLife {
				if _, cErr := tracker.validateAndTrackCounter(tickTelem); cErr != nil {
					if !tracker.guardPoisoned {
						_ = tracker.endEvidenceVerification()
					}
					return cErr
				}
			}
			if gErr := tracker.endEvidenceVerification(); gErr != nil {
				return gErr
			}

			info, err := QueryCUPSJobInfo(ctx, runner, queue, cupsJobID)
			if err != nil {
				consecutivePollErrors++
				log.Printf("[CUPS] Warning: transient error querying job %s state (%d/%d): %v", cupsJobID, consecutivePollErrors, maxPollErrors, err)
				if consecutivePollErrors >= maxPollErrors {
					return fmt.Errorf("CUPS polling failed repeatedly for queue %q job %s: %w", queue, cupsJobID, err)
				}
				continue
			}
			consecutivePollErrors = 0

			if info.State != lastState {
				log.Printf("[CUPS] Job %s (%s) state: %s (reasons: %v)", cmd.JobID, cupsJobID, info.State, info.Reasons)
				lastState = info.State
			}

			switch info.State {
			case CUPSJobStatePending, CUPSJobStateHeld:
				consecutiveUnknown = 0

			case CUPSJobStateProcessing:
				consecutiveUnknown = 0

			case CUPSJobStateProcessingStopped:
				consecutiveUnknown = 0
				log.Printf("[CUPS] Job %s printer paused/stopped (recoverable): %s. Waiting for printer recovery...", cupsJobID, strings.Join(info.Reasons, ", "))

			case CUPSJobStateCompleted:
				log.Printf("[CUPS] Job %s (CUPS ID %s) reported completed by CUPS (CUPS counter: %d sheets); running post-completion verification", cmd.JobID, cupsJobID, info.SheetsCompleted)
				if tracker.counterAnomalyErr != nil {
					return tracker.counterAnomalyErr
				}
				if !hasPositiveCUPSCompletionEvidence(info) {
					return fmt.Errorf("ambiguous CUPS completion for job %s (CUPS ID %s) without positive job-completed-successfully confirmation (reasons: %v)", cmd.JobID, cupsJobID, info.Reasons)
				}
				if baseline.OnCUPSCompleted != nil {
					baseline.OnCUPSCompleted()
				}
				return tracker.settleEvidence(ctx, runner, queue, cupsJobID, pollInterval, telemetryPoller)

			case CUPSJobStateCanceled:
				reason := strings.Join(info.Reasons, ", ")
				if reason == "" {
					reason = "job canceled in CUPS"
				}
				log.Printf("[CUPS] Job %s (CUPS ID %s) was canceled in CUPS: %s", cmd.JobID, cupsJobID, reason)
				return fmt.Errorf("CUPS job %s canceled: %s", cupsJobID, reason)

			case CUPSJobStateAborted:
				reason := strings.Join(info.Reasons, ", ")
				if reason == "" {
					reason = "filter failed or printer error"
				}
				log.Printf("[CUPS] Job %s (CUPS ID %s) aborted in CUPS: %s", cmd.JobID, cupsJobID, reason)
				return fmt.Errorf("CUPS printer %q is stopped/disabled: %s", queue, reason)

			case CUPSJobStateUnknown:
				consecutiveUnknown++
				log.Printf("[CUPS] Warning: Job %s state unknown (%d/%d)", cupsJobID, consecutiveUnknown, maxUnknownRetries)
				if consecutiveUnknown >= maxUnknownRetries {
					return fmt.Errorf("job %s state unknown: disappeared from CUPS without completion confirmation", cupsJobID)
				}
			}
		}
	}
}

// ExtractHostFromCUPSDeviceURI parses a CUPS device line like:
// "device for HPTank: ipp://10.42.0.210:631/ipp/print"
// and returns the target host or IP (e.g. "10.42.0.210").
func ExtractHostFromCUPSDeviceURI(rawURI string) string {
	rawURI = strings.TrimSpace(rawURI)
	if idx := strings.Index(rawURI, ":"); idx != -1 && strings.HasPrefix(rawURI, "device for") {
		rawURI = strings.TrimSpace(rawURI[idx+1:])
	}
	u, err := url.Parse(rawURI)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "ipp", "ipps", "socket", "lpd", "http", "https":
		return u.Hostname()
	default:
		return ""
	}
}

// DiscoverQueueDeviceURI queries CUPS via lpstat -v to find the configured device URI for queue.
func DiscoverQueueDeviceURI(ctx context.Context, runner CommandRunner, queue string) (string, error) {
	queue = strings.TrimSpace(queue)
	if queue == "" {
		return "", errors.New("CUPS queue name is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if runner == nil {
		runner = defaultCommandRunner
	}
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	out, err := runner(queryCtx, "lpstat", "-v", queue)
	if err != nil {
		return "", fmt.Errorf("lpstat -v %s failed: %w", queue, err)
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return "", fmt.Errorf("lpstat -v %s returned empty output", queue)
	}
	if idx := strings.Index(line, ":"); idx != -1 && strings.HasPrefix(strings.ToLower(line), "device for") {
		uri := strings.TrimSpace(line[idx+1:])
		if uri == "" {
			return "", fmt.Errorf("lpstat -v %s returned empty device URI", queue)
		}
		return uri, nil
	}
	return line, nil
}

// DiscoverQueueHost queries CUPS via lpstat -v to find the device URI host for queue.
func DiscoverQueueHost(ctx context.Context, runner CommandRunner, queue string) string {
	uri, err := DiscoverQueueDeviceURI(ctx, runner, queue)
	if err != nil {
		return ""
	}
	return ExtractHostFromCUPSDeviceURI(uri)
}

// IsLoopbackHost returns true if host is localhost, ::1, or within 127.0.0.0/8.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// ResolveSNMPTarget determines the SNMP target host according to the system policy:
// 1. Explicit nonempty SNMPTarget always wins, including 127.0.0.1.
// 2. Otherwise, when CUPSQueue is configured, discover its device host using DiscoverQueueHost.
// 3. If that host is loopback (localhost, 127.0.0.0/8, ::1), treat automatic SNMP as unconfigured. Do not fall back to PrinterAddr.
// 4. If CUPS host discovery fails, leave automatic SNMP unconfigured. Do not fall back to the default PJL address.
// 5. When no CUPS queue is configured, preserve existing non-loopback PrinterAddr-based SNMP selection.
func ResolveSNMPTarget(
	ctx context.Context,
	runner CommandRunner,
	explicitTarget string,
	cupsQueue string,
	printerAddr string,
) string {
	if explicit := strings.TrimSpace(explicitTarget); explicit != "" {
		return explicit
	}

	if queue := strings.TrimSpace(cupsQueue); queue != "" {
		if ctx == nil {
			ctx = context.Background()
		}
		discovered := DiscoverQueueHost(ctx, runner, queue)
		if discovered == "" || IsLoopbackHost(discovered) {
			return ""
		}
		return discovered
	}

	var candidate string
	if h, _, err := net.SplitHostPort(printerAddr); err == nil && h != "" {
		candidate = h
	} else if trimmed := strings.TrimSpace(printerAddr); trimmed != "" {
		candidate = trimmed
	}

	if candidate != "" && !IsLoopbackHost(candidate) {
		return candidate
	}
	return ""
}
