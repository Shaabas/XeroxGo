package printer

import (
	"errors"
	"math"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestCopyAwarePhysicalAccounting_Table(t *testing.T) {
	cases := []struct {
		name         string
		cmd          contracts.PrintJobCommand
		unit         int64
		wantExpected int
		deltas       []int64
		wantSheets   []int
	}{
		{
			name: "simplex_1copy_unit7",
			cmd: contracts.PrintJobCommand{
				JobID: "j1", TotalPages: 3, Copies: 1, TotalSheets: 3, Duplex: contracts.DuplexSimplex,
			},
			unit: 7, wantExpected: 3,
			deltas:     []int64{0, 1, 2, 3},
			wantSheets: []int{0, 1, 2, 3},
		},
		{
			name: "simplex_2copies_unit8",
			cmd: contracts.PrintJobCommand{
				JobID: "j2", TotalPages: 3, Copies: 2, TotalSheets: 6, Duplex: contracts.DuplexSimplex,
			},
			unit: 8, wantExpected: 6,
			deltas:     []int64{0, 1, 3, 4, 6},
			wantSheets: []int{0, 1, 3, 4, 6},
		},
		{
			name: "odd_duplex_long_edge_3sides_2copies_unit7",
			cmd: contracts.PrintJobCommand{
				JobID: "j3", TotalPages: 3, Copies: 2, TotalSheets: 4, Duplex: contracts.DuplexLongEdge,
			},
			unit: 7, wantExpected: 6,
			deltas:     []int64{0, 1, 2, 3, 4, 5, 6},
			wantSheets: []int{0, 1, 1, 2, 3, 3, 4},
		},
		{
			name: "odd_duplex_short_edge_3sides_2copies_unit7",
			cmd: contracts.PrintJobCommand{
				JobID: "j4", TotalPages: 3, Copies: 2, TotalSheets: 4, Duplex: contracts.DuplexShortEdge,
			},
			unit: 7, wantExpected: 6,
			deltas:     []int64{0, 1, 2, 3, 4, 5, 6},
			wantSheets: []int{0, 1, 1, 2, 3, 3, 4},
		},
		{
			name: "even_duplex_4sides_2copies_unit7",
			cmd: contracts.PrintJobCommand{
				JobID: "j5", TotalPages: 4, Copies: 2, TotalSheets: 4, Duplex: contracts.DuplexLongEdge,
			},
			unit: 7, wantExpected: 8,
			deltas:     []int64{0, 1, 2, 3, 4, 5, 6, 7, 8},
			wantSheets: []int{0, 1, 1, 2, 2, 3, 3, 4, 4},
		},
		{
			name: "odd_duplex_3sides_2copies_unit8_sheets",
			cmd: contracts.PrintJobCommand{
				JobID: "j6", TotalPages: 3, Copies: 2, TotalSheets: 4, Duplex: contracts.DuplexLongEdge,
			},
			unit: 8, wantExpected: 4,
			deltas:     []int64{0, 1, 2, 3, 4},
			wantSheets: []int{0, 1, 2, 3, 4},
		},
		{
			name: "overflow_guard",
			cmd: contracts.PrintJobCommand{
				JobID: "j7", TotalPages: math.MaxInt, Copies: 2, TotalSheets: 10, Duplex: contracts.DuplexLongEdge,
			},
			unit: 7, wantExpected: 0,
			deltas:     []int64{1},
			wantSheets: []int{0},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotExp := ExpectedCounterDelta(tc.cmd, tc.unit)
			if gotExp != tc.wantExpected {
				t.Fatalf("ExpectedCounterDelta = %d, want %d", gotExp, tc.wantExpected)
			}
			for i, d := range tc.deltas {
				gotSheets := ImpressionsToSheets(tc.cmd, tc.unit, d)
				if gotSheets != tc.wantSheets[i] {
					t.Fatalf("ImpressionsToSheets(delta=%d) = %d, want %d", d, gotSheets, tc.wantSheets[i])
				}
			}
		})
	}
}

func TestCounterAttributionTracker_ExcessCounterRejected(t *testing.T) {
	cmd := contracts.PrintJobCommand{
		JobID: "job-excess", TotalPages: 3, Copies: 2, TotalSheets: 4, Duplex: contracts.DuplexLongEdge,
	}
	var invalidatedReason string
	baseline := CounterBaseline{
		HasBaseline: true, Value: 100, Index: "1.1", Unit: 7, ObservedAt: time.Now().UTC(),
		OnAttributionInvalid: func(reason string) error {
			invalidatedReason = reason
			return nil
		},
	}
	tracker := newCounterAttributionTracker(cmd, baseline, nil)
	_, err := tracker.validateAndTrackCounter(HardwareTelemetry{
		Online: true, HasLife: true, LifeCount: 107, CounterIndex: "1.1", CounterUnit: 7,
		HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
	})
	var anomErr *AttributionCompromisedError
	if !errors.As(err, &anomErr) || invalidatedReason == "" {
		t.Fatalf("expected AttributionCompromisedError for excess counter delta 7 > 6, got err=%v reason=%q", err, invalidatedReason)
	}
}
