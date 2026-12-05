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
