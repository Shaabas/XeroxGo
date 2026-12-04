package printer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultCUPSRepairSocketPath is the systemd-managed Unix socket for the restricted root-owned CUPS repair helper.
	DefaultCUPSRepairSocketPath = "/run/xeroxgo-cups-repair/repair.sock"

	// CUPSRepairOpRemoveMediaJam is the sole permitted administrative operation on the repair socket.
	CUPSRepairOpRemoveMediaJam = "remove_retained_media_jam"

	maxCUPSRepairRequestBytes  = 4096
	maxCUPSRepairResponseBytes = 8192
)

// CUPSRepairRequest is the fixed-operation request sent by the unprivileged kiosk daemon
// to the restricted root-owned CUPS repair helper.
type CUPSRepairRequest struct {
	Operation              string   `json:"operation"`
	ExpectedQueue          string   `json:"expected_queue"`
	ExpectedCurrentReasons []string `json:"expected_current_reasons"`
}

// CUPSRepairResponse is the structured response returned by the CUPS repair helper.
type CUPSRepairResponse struct {
	OK            bool     `json:"ok"`
	RemovedReason string   `json:"removed_reason,omitempty"`
	BeforeReasons []string `json:"before_reasons,omitempty"`
	AfterReasons  []string `json:"after_reasons,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// RequestCUPSJamRepair sends a bounded remove_retained_media_jam request over the restricted
// Unix domain socket, binding the request to expectedQueue and expectedReasons.
func RequestCUPSJamRepair(ctx context.Context, socketPath, expectedQueue string, expectedReasons []string) (CUPSRepairResponse, error) {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = DefaultCUPSRepairSocketPath
	}
	expectedQueue = strings.TrimSpace(expectedQueue)
	if !ValidateCUPSQueueName(expectedQueue) {
		return CUPSRepairResponse{}, fmt.Errorf("invalid expected_queue %q", expectedQueue)
	}
	if len(expectedReasons) == 0 {
		return CUPSRepairResponse{}, errors.New("expected_current_reasons cannot be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(reqCtx, "unix", socketPath)
	if err != nil {
		return CUPSRepairResponse{}, fmt.Errorf("failed to connect to CUPS repair helper at %s: %w", socketPath, err)
	}
	defer conn.Close()

	if deadline, ok := reqCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	payload, err := json.Marshal(CUPSRepairRequest{
		Operation:              CUPSRepairOpRemoveMediaJam,
		ExpectedQueue:          expectedQueue,
		ExpectedCurrentReasons: append([]string(nil), expectedReasons...),
	})
	if err != nil {
		return CUPSRepairResponse{}, fmt.Errorf("failed to marshal CUPS repair request: %w", err)
	}
	if len(payload)+1 > maxCUPSRepairRequestBytes {
		return CUPSRepairResponse{}, errors.New("CUPS repair request exceeds maximum allowed size")
	}

	if _, err := conn.Write(append(payload, '\n')); err != nil {
		return CUPSRepairResponse{}, fmt.Errorf("failed to send CUPS repair request: %w", err)
	}
	if unixConn, ok := conn.(*net.UnixConn); ok {
		_ = unixConn.CloseWrite()
	}

	rawResp, err := io.ReadAll(io.LimitReader(conn, maxCUPSRepairResponseBytes+1))
	if err != nil {
		return CUPSRepairResponse{}, fmt.Errorf("failed to read CUPS repair response: %w", err)
	}
	if len(rawResp) > maxCUPSRepairResponseBytes {
		return CUPSRepairResponse{}, errors.New("CUPS repair response exceeded maximum allowed size")
	}

	var resp CUPSRepairResponse
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return CUPSRepairResponse{}, fmt.Errorf("malformed CUPS repair response: %w", err)
	}
	if !resp.OK {
		return resp, errors.New(firstNonEmpty(resp.Error, "CUPS repair helper rejected request"))
	}
	return resp, nil
}

// ValidateCUPSQueueName ensures a configured CUPS queue name contains only safe identifier characters.
func ValidateCUPSQueueName(queue string) bool {
	if queue == "" || len(queue) > 128 {
		return false
	}
	for i := 0; i < len(queue); i++ {
		c := queue[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func normalizedReasonSet(reasons []string) []string {
	var out []string
	for _, r := range reasons {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" || strings.EqualFold(trimmed, "none") {
			continue
		}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}

func reasonSetsEqual(a, b []string) bool {
	na := normalizedReasonSet(a)
	nb := normalizedReasonSet(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}

// ExecuteCUPSJamRepair performs the restricted local CUPS reason repair on the trusted queue:
// 1. Verifies expectedQueue matches the helper's trusted configuredQueue (never switching targets).
// 2. Independently verifies local CUPS queue idle state, admission, empty active queue, and exact expected reasons.
// 3. Computes replacement reasons by removing only media-jam-error (preserving all other reasons, or "none").
// 4. Mutates printer-state-reasons via direct lpadmin invocation (no shell interpolation).
// 5. Immediately re-reads CUPS and verifies media-jam-error is cleared and remaining reasons match.
func ExecuteCUPSJamRepair(ctx context.Context, runner CommandRunner, configuredQueue, expectedQueue string, expectedReasons []string) CUPSRepairResponse {
	fail := func(msg string) CUPSRepairResponse {
		return CUPSRepairResponse{OK: false, Error: msg}
	}

	queue := strings.TrimSpace(configuredQueue)
	if !ValidateCUPSQueueName(queue) {
		return fail(fmt.Sprintf("invalid configured CUPS queue name %q", queue))
	}
	expectedQueue = strings.TrimSpace(expectedQueue)
	if !ValidateCUPSQueueName(expectedQueue) {
		return fail(fmt.Sprintf("invalid expected_queue %q", expectedQueue))
	}
	if expectedQueue != queue {
		return fail(fmt.Sprintf("queue identity mismatch (requested=%q, configured=%q)", expectedQueue, queue))
	}
	if len(expectedReasons) == 0 {
		return fail("expected_current_reasons cannot be empty")
	}
	if runner == nil {
		runner = defaultCommandRunner
	}
	if ctx == nil {
		ctx = context.Background()
	}

	opCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	before, err := QueryIPPPrinterState(opCtx, runner, queue)
	if err != nil {
		return fail(fmt.Sprintf("pre-repair CUPS state query failed: %v", err))
	}
	if before.State != IPPPrinterStateIdle {
		return fail(fmt.Sprintf("pre-repair CUPS queue state is %q (must be idle)", before.State))
	}
	if before.AcceptingJobs != AcceptingJobsAccepting {
		return fail(fmt.Sprintf("pre-repair CUPS queue is not accepting jobs (%q)", before.AcceptingJobs))
	}
	if !before.StateReasonsPresent || !before.StateReasonsValid {
		return fail("pre-repair CUPS printer-state-reasons missing or invalid")
	}
	if !reasonSetsEqual(before.RawReasons, expectedReasons) {
		return fail(fmt.Sprintf("CUPS printer-state-reasons changed before repair (current=%v expected=%v)", before.RawReasons, expectedReasons))
	}

	if qErr := VerifyNoUnrelatedActiveCUPSJob(opCtx, runner, queue, ""); qErr != nil {
		return fail(fmt.Sprintf("CUPS active queue is not empty: %v", qErr))
	}

	hasJam := false
	var preserved []string
	for _, r := range before.ParsedReasons {
		kw := strings.ToLower(strings.TrimSpace(r.Keyword))
		if kw == "" || kw == "none" {
			continue
		}
		if isRetainedCUPSJamReason(r) {
			hasJam = true
			continue
		}
		if isRetainedCUPSPaperReportReason(r) || isVerifiedHarmlessHPReason(r) {
			preserved = append(preserved, r.Raw)
			continue
		}
		return fail(fmt.Sprintf("refusing repair: CUPS has unrelated or unverified reason %q", r.Raw))
	}
	if !hasJam {
		return fail("refusing repair: CUPS does not report exact retained reason media-jam-error")
	}

	replacement := "none"
	if len(preserved) > 0 {
		replacement = strings.Join(preserved, ",")
	}

	if out, lpErr := runner(opCtx, "lpadmin", "-p", queue, "-o", "printer-state-reasons="+replacement); lpErr != nil {
		return fail(fmt.Sprintf("lpadmin repair failed: %v (%s)", lpErr, strings.TrimSpace(string(out))))
	}

	after, err := QueryIPPPrinterState(opCtx, runner, queue)
	if err != nil {
		return fail(fmt.Sprintf("post-repair CUPS verification failed: %v", err))
	}
	if !after.StateReasonsPresent || !after.StateReasonsValid {
		return fail("post-repair CUPS printer-state-reasons missing or invalid")
	}
	if !reasonSetsEqual(after.RawReasons, preserved) {
		return fail(fmt.Sprintf("post-repair CUPS reasons mismatch (got=%v want=%v)", after.RawReasons, preserved))
	}

	return CUPSRepairResponse{
		OK:            true,
		RemovedReason: "media-jam-error",
		BeforeReasons: append([]string(nil), before.RawReasons...),
		AfterReasons:  append([]string(nil), after.RawReasons...),
	}
}
