package printer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestPackageA_CompletionBudgetIndependentOfPollInterval_DelayedQuiescenceAndTransientUnavailability(t *testing.T) {
	cmd := contracts.PrintJobCommand{
		JobID: "job-pa-budget", TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}

	t.Run("delayed quiescence completes after more than 3 polls within SettleWindow", func(t *testing.T) {
		var cancelCalled atomic.Bool
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cancel" {
				cancelCalled.Store(true)
			}
			if name == "lpstat" {
				for i, a := range args {
					if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
						return []byte("HPTank-11 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
					}
				}
				return []byte(""), nil
			}
			return []byte(""), nil
		}

		var polls atomic.Int32
		poller := func(ctx context.Context) HardwareTelemetry {
			n := polls.Add(1)
			now := time.Now().UTC()
			if n <= 1 {
				return HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: 100, CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "PRINTING", ObservedAt: now,
				}
			}
			// Simulate transient counter unavailability on poll 2, non-quiescent on polls 3..6,
			// then quiescent full output on poll 7 (well beyond legacy 3*pollInterval=60ms).
			if n == 2 {
				return HardwareTelemetry{Online: false, ObservedAt: now}
			}
			state := "PRINTING"
			if n >= 7 {
				state = "IDLE"
			}
			return HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 102, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: state, ObservedAt: now,
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := MonitorCUPSJobWithTelemetryBaselineCustom(
			ctx, runner, "HPTank", cmd, "HPTank-11", nil,
			20*time.Millisecond, poller,
			CounterBaseline{
				HasBaseline:  true,
				Value:        100,
				Index:        "1.1",
				Unit:         7,
				ObservedAt:   time.Now().UTC().Add(-time.Second),
				SettleWindow: 400 * time.Millisecond,
			},
		)
		if err != nil {
			t.Fatalf("expected delayed quiescence + transient unavailability to succeed within SettleWindow, got %v", err)
		}
		if cancelCalled.Load() {
			t.Fatal("must not cancel already-completed CUPS job")
		}
		if got := polls.Load(); got < 7 {
			t.Fatalf("expected at least 7 polls (beyond 3*pollInterval), got %d", got)
		}
	})

	t.Run("verification timeout returns CompletionPendingError without canceling CUPS job", func(t *testing.T) {
		var cancelCalled atomic.Bool
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "cancel" {
				cancelCalled.Store(true)
			}
			if name == "lpstat" {
				for i, a := range args {
					if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
						return []byte("HPTank-12 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
					}
				}
				return []byte(""), nil
			}
			return []byte(""), nil
		}

		poller := func(ctx context.Context) HardwareTelemetry {
			return HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 102, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "PRINTING", ObservedAt: time.Now().UTC(),
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := MonitorCUPSJobWithTelemetryBaselineCustom(
			ctx, runner, "HPTank", cmd, "HPTank-12", nil,
			20*time.Millisecond, poller,
			CounterBaseline{
				HasBaseline:  true,
				Value:        100,
				Index:        "1.1",
				Unit:         7,
				ObservedAt:   time.Now().UTC().Add(-time.Second),
				SettleWindow: 120 * time.Millisecond,
			},
		)
		var pendingErr *CompletionPendingError
		if !errors.As(err, &pendingErr) {
			t.Fatalf("expected *CompletionPendingError on settle timeout, got %T (%v)", err, err)
		}
		if !strings.Contains(pendingErr.Error(), "not quiescent") {
			t.Fatalf("expected pending reason to mention quiescence, got %q", pendingErr.Error())
		}
		if cancelCalled.Load() {
			t.Fatal("must not cancel already-completed CUPS job on pending completion timeout")
		}
	})
}

func TestPackageA_VerificationDeadlineEnforcedInQueriesAndTransientQueueFailureDoesNotInvalidate(t *testing.T) {
	cmd := contracts.PrintJobCommand{
		JobID: "job-pa-ctx", TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}

	t.Run("queries receive bounded verification deadline and transient lpstat error does not invalidate attribution", func(t *testing.T) {
		var sawDeadline atomic.Bool
		var invalidCalled atomic.Bool
		var lpstatCalls atomic.Int32
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				for i, a := range args {
					if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
						return []byte("HPTank-21 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
					}
				}
				if lpstatCalls.Add(1) == 3 {
					return nil, errors.New("transient lpstat IPC error")
				}
				return []byte(""), nil
			}
			return []byte(""), nil
		}
		poller := func(pCtx context.Context) HardwareTelemetry {
			if dl, ok := pCtx.Deadline(); ok && time.Until(dl) <= 300*time.Millisecond {
				sawDeadline.Store(true)
			}
			return HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 201, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := MonitorCUPSJobWithTelemetryBaselineCustom(
			ctx, runner, "HPTank", cmd, "HPTank-21", nil,
			20*time.Millisecond, poller,
			CounterBaseline{
				HasBaseline:  true,
				Value:        200,
				Index:        "1.1",
				Unit:         7,
				ObservedAt:   time.Now().UTC().Add(-time.Second),
				SettleWindow: 200 * time.Millisecond,
				OnAttributionInvalid: func(reason string) error {
					invalidCalled.Store(true)
					return nil
				},
			},
		)
		var pendingErr *CompletionPendingError
		if !errors.As(err, &pendingErr) {
			t.Fatalf("expected *CompletionPendingError on transient lpstat error, got %T (%v)", err, err)
		}
		if invalidCalled.Load() {
			t.Fatal("transient lpstat error must NOT invoke OnAttributionInvalid")
		}
		// Run once more with VerifyQueuesEmpty observing bounded deadline
		err2 := MonitorCUPSJobWithTelemetryBaselineCustom(
			ctx, runner, "HPTank", cmd, "HPTank-21", nil,
			20*time.Millisecond, poller,
			CounterBaseline{
				HasBaseline:  true,
				Value:        200,
				Index:        "1.1",
				Unit:         7,
				ObservedAt:   time.Now().UTC().Add(-time.Second),
				SettleWindow: 200 * time.Millisecond,
				VerifyQueuesEmpty: func(qCtx context.Context) error {
					dl, ok := qCtx.Deadline()
					if !ok || time.Until(dl) > 250*time.Millisecond {
						t.Fatalf("expected bounded VerifyQueuesEmpty deadline <= 250ms, got ok=%v rem=%v", ok, time.Until(dl))
					}
					sawDeadline.Store(true)
					return nil
				},
			},
		)
		if err2 != nil {
			t.Fatalf("expected clean completion with bounded deadline, got %v", err2)
		}
		if !sawDeadline.Load() {
			t.Fatal("expected bounded deadline on settling queries")
		}
	})

	t.Run("confirmed unrelated active CUPS job invokes OnAttributionInvalid", func(t *testing.T) {
		var invalidReason string
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-999 other 1024 Tue Nov 3 14:00:00 2026\n"), nil
			}
			return []byte(""), nil
		}
		poller := func(context.Context) HardwareTelemetry {
			return HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 200, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
			}
		}
		err := MonitorCUPSJobWithTelemetryBaselineCustom(
			context.Background(), runner, "HPTank", cmd, "HPTank-21", nil,
			20*time.Millisecond, poller,
			CounterBaseline{
				HasBaseline: true, Value: 200, Index: "1.1", Unit: 7, ObservedAt: time.Now().UTC().Add(-time.Second),
				OnAttributionInvalid: func(reason string) error {
					invalidReason = reason
					return nil
				},
			},
		)
		var compErr *AttributionCompromisedError
		if !errors.As(err, &compErr) {
			t.Fatalf("expected *AttributionCompromisedError on unrelated active job, got %T (%v)", err, err)
		}
		if !strings.Contains(invalidReason, "HPTank-999") {
			t.Fatalf("expected OnAttributionInvalid reason to mention HPTank-999, got %q", invalidReason)
		}
	})
}

func TestPackageA_QueueOwnershipClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("current job still present is pending, not OwnershipViolationError", func(t *testing.T) {
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-10 user 1024 Tue Nov 3 14:00:00 2026\n"), nil
			}
			return []byte(""), nil
		}
		err := VerifyLocalCUPSQueueEmpty(ctx, runner, "HPTank", "HPTank-10")
		if err == nil {
			t.Fatal("expected error when current job is still in local queue")
		}
		var ownErr *OwnershipViolationError
		if errors.As(err, &ownErr) {
			t.Fatalf("current job still present must not be OwnershipViolationError: %v", err)
		}
	})

	t.Run("empty allowedCUPSJobID does not classify active job as unrelated", func(t *testing.T) {
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-10 user 1024 Tue Nov 3 14:00:00 2026\n"), nil
			}
			return []byte(""), nil
		}
		err := VerifyLocalCUPSQueueEmpty(ctx, runner, "HPTank", "")
		if err == nil {
			t.Fatal("expected error when queue is non-empty")
		}
		var ownErr *OwnershipViolationError
		if errors.As(err, &ownErr) {
			t.Fatalf("empty allowedCUPSJobID must not classify active job as OwnershipViolationError: %v", err)
		}
	})

	t.Run("confirmed unrelated job returns OwnershipViolationError", func(t *testing.T) {
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-99 user 1024 Tue Nov 3 14:00:00 2026\n"), nil
			}
			return []byte(""), nil
		}
		err := VerifyLocalCUPSQueueEmpty(ctx, runner, "HPTank", "HPTank-10")
		var ownErr *OwnershipViolationError
		if !errors.As(err, &ownErr) {
			t.Fatalf("expected OwnershipViolationError for confirmed unrelated job, got %T: %v", err, err)
		}
	})

	t.Run("current job first and unrelated job second returns OwnershipViolationError", func(t *testing.T) {
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-10 user 1024 Tue Nov 3 14:00:00 2026\nHPTank-99 otheruser 1024 Tue Nov 3 14:00:01 2026\n"), nil
			}
			return []byte(""), nil
		}
		err := VerifyLocalCUPSQueueEmpty(ctx, runner, "HPTank", "HPTank-10")
		var ownErr *OwnershipViolationError
		if !errors.As(err, &ownErr) {
			t.Fatalf("expected OwnershipViolationError when unrelated job follows current job, got %T: %v", err, err)
		}
	})

	t.Run("current job first and malformed line second fails closed", func(t *testing.T) {
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				return []byte("HPTank-10 user 1024 Tue Nov 3 14:00:00 2026\ngarbage-entry\n"), nil
			}
			return []byte(""), nil
		}
		err := VerifyLocalCUPSQueueEmpty(ctx, runner, "HPTank", "HPTank-10")
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("expected malformed active CUPS job error, got %v", err)
		}
	})
}

func TestPackageA_GuardFailurePreventsObservationAcquisition(t *testing.T) {
	cmd := contracts.PrintJobCommand{
		JobID: "job-guard-fail", OrderID: "ord-guard-fail", KioskID: "kiosk-pa",
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}
	var lpstatCalls, pollerCalls, queueEmptyCalls atomic.Int32
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			lpstatCalls.Add(1)
		}
		return []byte(""), nil
	}
	poller := func(context.Context) HardwareTelemetry {
		pollerCalls.Add(1)
		return HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: 101, CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
		}
	}
	err := SettleCompletedCUPSJobEvidence(
		context.Background(), runner, "HPTank", cmd, "HPTank-30", nil,
		10*time.Millisecond, poller,
		CounterBaseline{
			HasBaseline: true, Value: 100, Index: "1.1", Unit: 7, ObservedAt: time.Now().UTC().Add(-time.Second),
			SettleWindow: 100 * time.Millisecond,
			BeginEvidenceVerification: func() error {
				return errors.New("sqlite guard write failed")
			},
			VerifyQueuesEmpty: func(context.Context) error {
				queueEmptyCalls.Add(1)
				return nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "sqlite guard write failed") {
		t.Fatalf("expected guard establishment failure, got %v", err)
	}
	if lpstatCalls.Load() != 0 || pollerCalls.Load() != 0 || queueEmptyCalls.Load() != 0 {
		t.Fatalf("observations must not be acquired when guard fails (lpstat=%d poller=%d queues=%d)",
			lpstatCalls.Load(), pollerCalls.Load(), queueEmptyCalls.Load())
	}
}

func TestPackageA_ReenteringMonitorWithUnresolvedGuardNeverMutatesOrClearsGuard(t *testing.T) {
	cmd := contracts.PrintJobCommand{
		JobID: "job-reenter-guard", OrderID: "ord-reenter-guard", KioskID: "kiosk-pa",
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}
	var beginCalls, endCalls, lpstatCalls, pollerCalls atomic.Int32
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			lpstatCalls.Add(1)
		}
		return []byte(""), nil
	}
	poller := func(context.Context) HardwareTelemetry {
		pollerCalls.Add(1)
		return HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: 101, CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
		}
	}
	baseline := CounterBaseline{
		HasBaseline: true, Value: 100, Index: "1.1", Unit: 7, ObservedAt: time.Now().UTC().Add(-time.Second),
		AttributionInvalid:       true,
		AttributionInvalidReason: "unresolved durable evidence-verification guard",
		BeginEvidenceVerification: func() error {
			beginCalls.Add(1)
			return nil
		},
		EndEvidenceVerification: func() error {
			endCalls.Add(1)
			return nil
		},
	}

	for i := 0; i < 3; i++ {
		err := MonitorCUPSJobWithTelemetryBaselineCustom(
			context.Background(), runner, "HPTank", cmd, "HPTank-31", nil,
			10*time.Millisecond, poller, baseline,
		)
		var compErr *AttributionCompromisedError
		if !errors.As(err, &compErr) {
			t.Fatalf("attempt %d: expected *AttributionCompromisedError, got %T (%v)", i+1, err, err)
		}
	}
	if beginCalls.Load() != 0 || endCalls.Load() != 0 || lpstatCalls.Load() != 0 || pollerCalls.Load() != 0 {
		t.Fatalf("re-entering monitor with invalid attribution/unresolved guard must not mutate guard or acquire observations (begin=%d end=%d lpstat=%d poller=%d)",
			beginCalls.Load(), endCalls.Load(), lpstatCalls.Load(), pollerCalls.Load())
	}
}
