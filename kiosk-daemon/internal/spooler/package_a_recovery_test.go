package spooler

import (
	"bytes"
	"context"
	"errors"
	"image"
	"log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

func withEmptyNativeIPPEvidence(base printer.CommandRunner) printer.CommandRunner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "ipptool" {
			for _, a := range args {
				if strings.Contains(a, "xeroxgo-get-jobs-") {
					return []byte(`
"/tmp/req.test":
    Get all not-completed jobs                                                 [PASS]
        RECEIVED: 72 bytes in response
        status-code = successful-ok
        attributes-charset (charset) = utf-8
        attributes-natural-language (naturalLanguage) = en
`), nil
				}
			}
		}
		if base != nil {
			return base(ctx, name, args...)
		}
		return []byte(""), nil
	}
}

func setHealthySnapshot(client *Client, now time.Time) {
	client.snapshotMu.Lock()
	client.latestSnap = telemetrySnapshot{
		HasSample: true, Seq: 1, AcquiredAt: now,
		Health: contracts.PrinterHealth{
			Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission: contracts.AcceptingJobsAccepting,
			LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
			ExecutionSafe:      true, UpdatedAt: now,
			EvidenceFreshness: &contracts.HealthEvidenceFreshness{
				CUPS:      contracts.SourceFreshness{Available: true, Fresh: true, ObservedAt: &now},
				NativeIPP: contracts.SourceFreshness{Available: true, Fresh: true, ObservedAt: &now},
				SNMP:      contracts.SourceFreshness{Available: true, Fresh: true, ObservedAt: &now},
			},
		},
	}
	client.snapshotMu.Unlock()
}

type failingEvidenceStore struct {
	state.Store
	real               *state.Store
	failRecordEvidence error
}

func (f *failingEvidenceStore) SaveJob(ctx context.Context, cmd contracts.PrintJobCommand, status contracts.JobStatus) error {
	return f.real.SaveJob(ctx, cmd, status)
}
func (f *failingEvidenceStore) BeginJobSpooling(ctx context.Context, jobID string) error {
	return f.real.BeginJobSpooling(ctx, jobID)
}
func (f *failingEvidenceStore) UpdateProgress(ctx context.Context, event contracts.JobProgressEvent) error {
	return f.real.UpdateProgress(ctx, event)
}
func (f *failingEvidenceStore) RecordSheetProgress(ctx context.Context, event contracts.JobProgressEvent) error {
	return f.real.RecordSheetProgress(ctx, event)
}
func (f *failingEvidenceStore) RecordSheetProgressWithInventory(ctx context.Context, event contracts.JobProgressEvent) (state.PaperSupplySnapshot, error) {
	return f.real.RecordSheetProgressWithInventory(ctx, event)
}
func (f *failingEvidenceStore) FinalizeOrderFailure(ctx context.Context, orderID string, jobID string, event contracts.JobProgressEvent, invalidateInventory bool) ([]state.StoredJob, error) {
	return f.real.FinalizeOrderFailure(ctx, orderID, jobID, event, invalidateInventory)
}
func (f *failingEvidenceStore) FinalizeOrderFailureWithInventory(ctx context.Context, orderID string, jobID string, event contracts.JobProgressEvent, invalidateInventory bool) ([]state.StoredJob, state.PaperSupplySnapshot, error) {
	return f.real.FinalizeOrderFailureWithInventory(ctx, orderID, jobID, event, invalidateInventory)
}
func (f *failingEvidenceStore) GetPendingOutcomeSyncJobs(ctx context.Context) ([]state.StoredJob, error) {
	return f.real.GetPendingOutcomeSyncJobs(ctx)
}
func (f *failingEvidenceStore) MarkOutcomeSynced(ctx context.Context, jobID string, version int64) error {
	return f.real.MarkOutcomeSynced(ctx, jobID, version)
}
func (f *failingEvidenceStore) MarkJobSubmitting(ctx context.Context, jobID string) error {
	return f.real.MarkJobSubmitting(ctx, jobID)
}
func (f *failingEvidenceStore) MarkJobSubmittingWithBaseline(ctx context.Context, jobID string, baselineSet bool, baselineValue int64, baselineIndex string, baselineUnit int64, baselineObservedAt time.Time) error {
	return f.real.MarkJobSubmittingWithBaseline(ctx, jobID, baselineSet, baselineValue, baselineIndex, baselineUnit, baselineObservedAt)
}
func (f *failingEvidenceStore) GetJobEvidence(ctx context.Context, jobID string) (*state.JobEvidence, error) {
	return f.real.GetJobEvidence(ctx, jobID)
}
func (f *failingEvidenceStore) RecordAcceptedCounterEvidence(ctx context.Context, jobID string, value int64, index string, unit int64, observedAt time.Time) error {
	if f.failRecordEvidence != nil {
		return f.failRecordEvidence
	}
	return f.real.RecordAcceptedCounterEvidence(ctx, jobID, value, index, unit, observedAt)
}
func (f *failingEvidenceStore) MarkJobAttributionInvalid(ctx context.Context, jobID string, reason string) error {
	return f.real.MarkJobAttributionInvalid(ctx, jobID, reason)
}
func (f *failingEvidenceStore) SetJobEvidenceVerificationPending(ctx context.Context, jobID string, pending bool) error {
	return f.real.SetJobEvidenceVerificationPending(ctx, jobID, pending)
}
func (f *failingEvidenceStore) RecordJobSubmission(ctx context.Context, jobID string, cupsJobID string) error {
	return f.real.RecordJobSubmission(ctx, jobID, cupsJobID)
}
func (f *failingEvidenceStore) GetIncompleteJobs(ctx context.Context) ([]state.StoredJob, error) {
	return f.real.GetIncompleteJobs(ctx)
}
func (f *failingEvidenceStore) GetJob(ctx context.Context, jobID string) (*state.StoredJob, error) {
	return f.real.GetJob(ctx, jobID)
}
func (f *failingEvidenceStore) GetJobsByOrderID(ctx context.Context, orderID string) ([]state.StoredJob, error) {
	return f.real.GetJobsByOrderID(ctx, orderID)
}
func (f *failingEvidenceStore) IsOrderCompleted(ctx context.Context, orderID string) (bool, error) {
	return f.real.IsOrderCompleted(ctx, orderID)
}
func (f *failingEvidenceStore) GetEstimatedSheets(ctx context.Context) (int, error) {
	return f.real.GetEstimatedSheets(ctx)
}
func (f *failingEvidenceStore) GetPaperSupply(ctx context.Context) (int, bool, error) {
	return f.real.GetPaperSupply(ctx)
}
func (f *failingEvidenceStore) GetPaperSupplySnapshot(ctx context.Context) (state.PaperSupplySnapshot, error) {
	return f.real.GetPaperSupplySnapshot(ctx)
}
func (f *failingEvidenceStore) ResetPaperTray(ctx context.Context, sheets int) error {
	return f.real.ResetPaperTray(ctx, sheets)
}
func (f *failingEvidenceStore) CalibratePaperTray(ctx context.Context, sheets int) error {
	return f.real.CalibratePaperTray(ctx, sheets)
}
func (f *failingEvidenceStore) CalibratePaperTraySnapshot(ctx context.Context, sheets int) (state.PaperSupplySnapshot, error) {
	return f.real.CalibratePaperTraySnapshot(ctx, sheets)
}
func (f *failingEvidenceStore) InvalidatePaperCalibration(ctx context.Context) (state.PaperSupplySnapshot, bool, error) {
	return f.real.InvalidatePaperCalibration(ctx)
}
func (f *failingEvidenceStore) BeginInventoryObservation(ctx context.Context) error {
	return f.real.BeginInventoryObservation(ctx)
}
func (f *failingEvidenceStore) EndInventoryObservation(ctx context.Context) error {
	return f.real.EndInventoryObservation(ctx)
}
func (f *failingEvidenceStore) HasPendingInventoryObservation(ctx context.Context) (bool, error) {
	return f.real.HasPendingInventoryObservation(ctx)
}
func (f *failingEvidenceStore) ResolveInventoryObservationWithInvalidation(ctx context.Context) (state.PaperSupplySnapshot, bool, error) {
	return f.real.ResolveInventoryObservationWithInvalidation(ctx)
}
func (f *failingEvidenceStore) GetMaintenanceState(ctx context.Context) (state.MaintenanceState, error) {
	return f.real.GetMaintenanceState(ctx)
}
func (f *failingEvidenceStore) ActivateMaintenance(ctx context.Context, sessionID, startedBy string) (state.MaintenanceState, state.PaperSupplySnapshot, error) {
	return f.real.ActivateMaintenance(ctx, sessionID, startedBy)
}
func (f *failingEvidenceStore) BeginMaintenanceRelease(ctx context.Context, sessionID string, finalInvSeq uint64) (state.MaintenanceState, error) {
	return f.real.BeginMaintenanceRelease(ctx, sessionID, finalInvSeq)
}
func (f *failingEvidenceStore) CommitMaintenanceRelease(ctx context.Context, sessionID string) (state.MaintenanceState, error) {
	return f.real.CommitMaintenanceRelease(ctx, sessionID)
}
func (f *failingEvidenceStore) RevertMaintenanceReleaseToActive(ctx context.Context, sessionID string) (state.MaintenanceState, error) {
	return f.real.RevertMaintenanceReleaseToActive(ctx, sessionID)
}
func (f *failingEvidenceStore) TrayCapacity() int {
	return f.real.TrayCapacity()
}

func TestPackageA_DurableEvidence_StickyAcrossRestartAndPersistenceFailureFailClosed(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pa_evidence.db")
	st, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}

	cmd := contracts.PrintJobCommand{
		JobID: "job-pa-sticky", OrderID: "ord-pa-sticky", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pa", DisplayCode: "1111", DownloadURL: "/api/k/kiosk-pa/orders/ord-pa-sticky/jobs/job-pa-sticky/pdf",
		SHA256Checksum: strings.Repeat("a", 64), TotalPages: 2, TotalSheets: 2, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	if err := st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 500, "1.1", 7, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatalf("MarkJobSubmittingWithBaseline: %v", err)
	}
	if err := st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-50"); err != nil {
		t.Fatalf("RecordJobSubmission: %v", err)
	}

	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
					return []byte("HPTank-50 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
				}
			}
		}
		return []byte(""), nil
	}

	// 1. First invocation observes counter regression (495 < 500) -> durably invalidates attribution
	pollerRegress := func(context.Context) printer.HardwareTelemetry {
		return printer.HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: 495, CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
		}
	}
	c1, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st, CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
		CUPSRunner: runner, SNMPPoller: pollerRegress, DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr",
		ScreenSink: noopSink, CompletionSettleWindow: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient 1: %v", err)
	}
	setHealthySnapshot(c1, time.Now().UTC())
	stored, _ := st.GetJob(ctx, cmd.JobID)
	c1.resumeCUPSMonitoring(ctx, stored)

	ev, err := st.GetJobEvidence(ctx, cmd.JobID)
	if err != nil || ev == nil || !ev.AttributionInvalid {
		t.Fatalf("expected sticky AttributionInvalid=true after regression, got ev=%+v err=%v", ev, err)
	}
	_ = st.Close()

	// 2. Reopen store after restart: even with healthy counter=502, sticky attribution-invalid blocks completion
	st2, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()

	pollerHealthy := func(context.Context) printer.HardwareTelemetry {
		return printer.HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: 502, CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
		}
	}
	c2, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st2, CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
		CUPSRunner: runner, SNMPPoller: pollerHealthy, DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr",
		ScreenSink: noopSink, CompletionSettleWindow: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient 2: %v", err)
	}
	setHealthySnapshot(c2, time.Now().UTC())
	stored2, _ := st2.GetJob(ctx, cmd.JobID)
	status := c2.reconcileSubmittedOrInterruptedJob(ctx, stored2, "restart reconcile")
	if status == contracts.JobStatusCompleted || status == contracts.JobStatusFailedRefundable {
		t.Fatalf("expected sticky attribution invalidation to prevent COMPLETED and FAILED_REFUNDABLE, got %s", status)
	}

	// 3. Durable evidence persistence failure fails closed and blocks certification & unsafe admission
	cmd2 := contracts.PrintJobCommand{
		JobID: "job-pa-pfail", OrderID: "ord-pa-pfail", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pa", DisplayCode: "2222", DownloadURL: "/api/k/kiosk-pa/orders/ord-pa-pfail/jobs/job-pa-pfail/pdf",
		SHA256Checksum: strings.Repeat("b", 64), TotalPages: 2, TotalSheets: 2, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st2.SaveJob(ctx, cmd2, contracts.JobStatusDispatched)
	_ = st2.MarkJobSubmittingWithBaseline(ctx, cmd2.JobID, true, 600, "1.1", 7, time.Now().UTC().Add(-time.Second))
	_ = st2.RecordJobSubmission(ctx, cmd2.JobID, "HPTank-51")

	failStore := &failingEvidenceStore{
		real:               st2,
		failRecordEvidence: errors.New("sqlite disk full on evidence"),
	}
	c3, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: failStore, CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
		CUPSRunner: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				for i, a := range args {
					if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
						return []byte("HPTank-51 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
					}
				}
			}
			return []byte(""), nil
		},
		SNMPPoller: func(context.Context) printer.HardwareTelemetry {
			return printer.HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 602, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
			}
		},
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		CompletionSettleWindow: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient 3: %v", err)
	}
	setHealthySnapshot(c3, time.Now().UTC())
	stored3, _ := st2.GetJob(ctx, cmd2.JobID)
	status3 := c3.reconcileSubmittedOrInterruptedJob(ctx, stored3, "reconcile persistence fail")
	if status3 == contracts.JobStatusCompleted {
		t.Fatalf("expected evidence persistence failure to block certification, got COMPLETED")
	}
	if safe, _ := c3.computeExecutionSafety(ctx, ""); safe {
		t.Fatal("expected computeExecutionSafety=false when unresolved job remains uncertified")
	}
}

func TestPackageA_CanceledJob_NativeQueueOccupiedVsEmpty(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_cancel.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	cmd := contracts.PrintJobCommand{
		JobID: "job-pa-cancel", OrderID: "ord-pa-cancel", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pa", DisplayCode: "3333", DownloadURL: "/api/k/kiosk-pa/orders/ord-pa-cancel/jobs/job-pa-cancel/pdf",
		SHA256Checksum: strings.Repeat("c", 64), TotalPages: 2, TotalSheets: 2, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
	_ = st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 100, "1.1", 7, time.Now().UTC().Add(-time.Second))
	_ = st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-60")

	var nativeHasJob atomic.Bool
	nativeHasJob.Store(true)

	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
					return []byte("HPTank-60 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-canceled-by-user\n"), nil
				}
			}
			return []byte(""), nil
		}
		if name == "ipptool" {
			if nativeHasJob.Load() {
				return []byte(`
"/tmp/req.test":
    Get all not-completed jobs                                                 [PASS]
        RECEIVED: 180 bytes in response
        status-code = successful-ok
        attributes-charset (charset) = utf-8
        attributes-natural-language (naturalLanguage) = en
        job-id (integer) = 742
        job-state (enum) = processing
`), nil
			}
			return []byte(`
"/tmp/req.test":
    Get all not-completed jobs                                                 [PASS]
        RECEIVED: 72 bytes in response
        status-code = successful-ok
        attributes-charset (charset) = utf-8
        attributes-natural-language (naturalLanguage) = en
`), nil
		}
		return []byte(""), nil
	}

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st, CUPSQueue: "HPTank",
		NativeIPPURI: "ipp://192.168.1.50:631/ipp/print", CUPSRunner: runner,
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		MockHealth: func(context.Context, int) contracts.PrinterHealth {
			now := time.Now().UTC()
			return contracts.PrinterHealth{
				Online: true, State: "IDLE", EvaluatedHealth: contracts.EvaluatedHealthHealthy,
				NativeIPPAdmission: contracts.AcceptingJobsAccepting,
				LocalCUPSAdmission: contracts.AcceptingJobsAccepting,
				UpdatedAt:          now,
				EvidenceFreshness:  contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryMaxAge),
			}
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	stored, _ := st.GetJob(ctx, cmd.JobID)
	s1 := client.reconcileSubmittedOrInterruptedJob(ctx, stored, "canceled")
	if s1 != contracts.JobStatusPausedError {
		t.Fatalf("expected PAUSED_ERROR when native IPP queue has outstanding job, got %s", s1)
	}

	nativeHasJob.Store(false)
	stored, _ = st.GetJob(ctx, cmd.JobID)
	s2 := client.reconcileSubmittedOrInterruptedJob(ctx, stored, "canceled")
	if s2 != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected FAILED_REFUNDABLE when both queues empty and hardware fresh/quiescent, got %s", s2)
	}
}

func TestPackageA_VerifiedProgressNeverDoubleDeductedAcrossResume(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_nodeduct.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	cmd := contracts.PrintJobCommand{
		JobID: "job-pa-nodeduct", OrderID: "ord-pa-nodeduct", DocumentIndex: 0, TotalDocuments: 1,
		KioskID: "kiosk-pa", DisplayCode: "4444", DownloadURL: "/api/k/kiosk-pa/orders/ord-pa-nodeduct/jobs/job-pa-nodeduct/pdf",
		SHA256Checksum: strings.Repeat("d", 64), TotalPages: 3, TotalSheets: 3, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 3,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
	_ = st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 1000, "1.1", 7, time.Now().UTC().Add(-time.Second))
	_ = st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-70")
	// Simulate 2 sheets already persisted & deducted from 150 -> 148, with highest accepted counter 1002
	_ = st.RecordAcceptedCounterEvidence(ctx, cmd.JobID, 1002, "1.1", 7, time.Now().UTC())
	_ = st.RecordSheetProgress(ctx, contracts.JobProgressEvent{
		JobID: cmd.JobID, KioskID: "kiosk-pa", Status: contracts.JobStatusPrinting,
		PagesPrinted: 2, SheetsPrinted: 2, Timestamp: time.Now().UTC(),
	})

	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
					return []byte("HPTank-70 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
				}
			}
		}
		return []byte(""), nil
	}
	poller := func(context.Context) printer.HardwareTelemetry {
		return printer.HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: 1003, CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
		}
	}

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st, CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
		CUPSRunner: withEmptyNativeIPPEvidence(runner), SNMPPoller: poller, DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr",
		ScreenSink: noopSink, CompletionSettleWindow: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	setHealthySnapshot(client, time.Now().UTC())

	stored, _ := st.GetJob(ctx, cmd.JobID)
	client.resumeCUPSMonitoring(ctx, stored)

	after, _ := st.GetJob(ctx, cmd.JobID)
	if after.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected job COMPLETED after resuming from sheet 2 to 3, got %+v", after)
	}
	rem, _ := st.GetEstimatedSheets(ctx)
	if rem != 147 {
		t.Fatalf("expected inventory deducted once per sheet (150 -> 147), got %d", rem)
	}
}

func TestPackageA_MultiDocCompletionDelay_SettlesAndPrintsNextDocument(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_mdoc_delay.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	var doc1Polls atomic.Int32
	var life atomic.Int64
	life.Store(200)

	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "lp" {
			return []byte("request id is HPTank-81 (1 file(s))"), nil
		}
		if name == "lpstat" {
			for i, a := range args {
				if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
					return []byte("HPTank-81 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
				}
			}
		}
		return []byte(""), nil
	}

	poller := func(context.Context) printer.HardwareTelemetry {
		n := doc1Polls.Add(1)
		// First 2 post-completion polls still show PRINTING (delayed quiescence), then IDLE
		stState := "IDLE"
		if n >= 3 && n <= 4 {
			stState = "PRINTING"
		}
		return printer.HardwareTelemetry{
			Online: true, HasLife: true, LifeCount: life.Load(), CounterIndex: "1.1", CounterUnit: 7,
			HasCounterMeta: true, HasFlags: true, StatusState: stState, ObservedAt: time.Now().UTC(),
		}
	}

	// Set up doc 0 as already submitted and CUPS-completed, with doc 1 untouched DISPATCHED.
	cmd0 := contracts.PrintJobCommand{
		JobID: "job-mdoc-delay-0", OrderID: "ord-mdoc-delay", DocumentIndex: 0, TotalDocuments: 2,
		KioskID: "kiosk-pa", DisplayCode: "5555", DownloadURL: "/api/k/kiosk-pa/orders/ord-mdoc-delay/jobs/job-mdoc-delay-0/pdf",
		SHA256Checksum: strings.Repeat("e", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	cmd1 := contracts.PrintJobCommand{
		JobID: "job-mdoc-delay-1", OrderID: "ord-mdoc-delay", DocumentIndex: 1, TotalDocuments: 2,
		KioskID: "kiosk-pa", DisplayCode: "5555", DownloadURL: "/api/k/kiosk-pa/orders/ord-mdoc-delay/jobs/job-mdoc-delay-1/pdf",
		SHA256Checksum: strings.Repeat("f", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
		Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	_ = st.SaveJob(ctx, cmd0, contracts.JobStatusDispatched)
	_ = st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched)
	_ = st.MarkJobSubmittingWithBaseline(ctx, cmd0.JobID, true, 200, "1.1", 7, time.Now().UTC().Add(-time.Second))
	_ = st.RecordJobSubmission(ctx, cmd0.JobID, "HPTank-81")
	life.Store(201)

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st, CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
		CUPSRunner: withEmptyNativeIPPEvidence(runner), SNMPPoller: poller, DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr",
		ScreenSink: func(*image.RGBA) error { return nil }, CompletionSettleWindow: 80 * time.Millisecond,
		HealthPollInterval: 50 * time.Millisecond,
		MockCUPSState:      testHealthyCUPSState,
		MockIPPState:       testHealthyIPPState,
		MockSNMPHealth:     testHealthySNMPHealth,
		CapabilityPolicy:   &printer.PrinterCapabilityPolicy{RequireA4: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	setHealthySnapshot(client, time.Now().UTC())

	// Doc 0 settles across pending retry without failing doc 1
	stored0, _ := st.GetJob(ctx, cmd0.JobID)
	client.resumeCUPSMonitoring(ctx, stored0)

	j0, _ := st.GetJob(ctx, cmd0.JobID)
	if j0.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected doc 0 COMPLETED after delayed quiescence, got %+v", j0)
	}
	j1, _ := st.GetJob(ctx, cmd1.JobID)
	if j1.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected doc 1 to remain DISPATCHED (not failed) while doc 0 settled, got %+v", j1)
	}
}

type failingAttrInvalidStore struct {
	*failingEvidenceStore
	failMarkInvalid error
}

func (f *failingAttrInvalidStore) MarkJobAttributionInvalid(ctx context.Context, jobID string, reason string) error {
	if f.failMarkInvalid != nil {
		return f.failMarkInvalid
	}
	return f.failingEvidenceStore.MarkJobAttributionInvalid(ctx, jobID, reason)
}

func TestPackageA_PR52_Corrections(t *testing.T) {
	t.Run("more than 6 settling attempts and transient shared unverified telemetry do not stop order", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_gt6.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		cmd0 := contracts.PrintJobCommand{
			JobID: "job-gt6-0", OrderID: "ord-gt6", DocumentIndex: 0, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6001", DownloadURL: "/api/k/kiosk-pa/orders/ord-gt6/jobs/job-gt6-0/pdf",
			SHA256Checksum: strings.Repeat("a", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		cmd1 := contracts.PrintJobCommand{
			JobID: "job-gt6-1", OrderID: "ord-gt6", DocumentIndex: 1, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6001", DownloadURL: "/api/k/kiosk-pa/orders/ord-gt6/jobs/job-gt6-1/pdf",
			SHA256Checksum: strings.Repeat("b", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		_ = st.SaveJob(ctx, cmd0, contracts.JobStatusDispatched)
		_ = st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched)
		_ = st.MarkJobSubmittingWithBaseline(ctx, cmd0.JobID, true, 100, "1.1", 7, time.Now().UTC().Add(-time.Second))
		_ = st.RecordJobSubmission(ctx, cmd0.JobID, "HPTank-91")

		var client *Client
		var polls atomic.Int32
		runner := withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" {
				for i, a := range args {
					if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
						return []byte("HPTank-91 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
					}
				}
			}
			return []byte(""), nil
		})
		poller := func(context.Context) printer.HardwareTelemetry {
			n := polls.Add(1)
			// Deterministically inject transient UNVERIFIED shared health once settling is active (n==2..4),
			// then restore HEALTHY at n==5 before IDLE quiescence at n>=10.
			if client != nil {
				if n == 2 {
					client.snapshotMu.Lock()
					client.latestSnap.Health.EvaluatedHealth = contracts.EvaluatedHealthUnverified
					client.latestSnap.Health.Online = false
					client.snapshotMu.Unlock()
				} else if n == 5 {
					setHealthySnapshot(client, time.Now().UTC())
				}
			}
			stState := "PRINTING"
			if n >= 10 {
				stState = "IDLE"
			}
			return printer.HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 101, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: stState, ObservedAt: time.Now().UTC(),
			}
		}

		client, err = NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: runner, SNMPPoller: poller, DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr",
			ScreenSink: noopSink, CompletionSettleWindow: 25 * time.Millisecond, HealthPollInterval: 15 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		setHealthySnapshot(client, time.Now().UTC())

		stored0, _ := st.GetJob(ctx, cmd0.JobID)
		client.resumeCUPSMonitoring(ctx, stored0)

		j0, _ := st.GetJob(ctx, cmd0.JobID)
		if j0.Status != contracts.JobStatusCompleted {
			t.Fatalf("expected doc 0 COMPLETED after >6 settling attempts + transient UNVERIFIED telemetry, got %+v", j0)
		}
		j1, _ := st.GetJob(ctx, cmd1.JobID)
		if j1.Status != contracts.JobStatusDispatched {
			t.Fatalf("expected doc 1 to remain DISPATCHED, got %+v", j1)
		}
	})

	t.Run("attribution invalidation persistence failure activates barrier and blocks later certification", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_attr_fail.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		cmd := contracts.PrintJobCommand{
			JobID: "job-attr-pfail", OrderID: "ord-attr-pfail", DocumentIndex: 0, TotalDocuments: 1,
			KioskID: "kiosk-pa", DisplayCode: "6002", DownloadURL: "/api/k/kiosk-pa/orders/ord-attr-pfail/jobs/job-attr-pfail/pdf",
			SHA256Checksum: strings.Repeat("c", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
		_ = st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 300, "1.1", 7, time.Now().UTC().Add(-time.Second))
		_ = st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-92")

		wrapped := &failingAttrInvalidStore{
			failingEvidenceStore: &failingEvidenceStore{real: st},
			failMarkInvalid:      errors.New("sqlite readonly on attribution invalidation"),
		}
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: wrapped,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-92 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			SNMPPoller: func(context.Context) printer.HardwareTelemetry {
				return printer.HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: 299, CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
				}
			},
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			CompletionSettleWindow: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		setHealthySnapshot(client, time.Now().UTC())
		stored, _ := st.GetJob(ctx, cmd.JobID)
		status := client.reconcileSubmittedOrInterruptedJob(ctx, stored, "reconcile")
		if status == contracts.JobStatusCompleted {
			t.Fatal("must not complete when attribution invalidation fails to persist")
		}
		if !client.isPersistenceBlocked() {
			t.Fatal("expected persistence barrier active after MarkJobAttributionInvalid failure")
		}
	})

	t.Run("missing job_evidence row, unresolved native URI, and active current CUPS job block completion/termination", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_guards.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		// Case 1: Missing job_evidence row (via MarkJobSubmitting without baseline) cannot certify completion
		cmdNoEv := contracts.PrintJobCommand{
			JobID: "job-no-ev", OrderID: "ord-no-ev", DocumentIndex: 0, TotalDocuments: 1,
			KioskID: "kiosk-pa", DisplayCode: "6003", DownloadURL: "/api/k/kiosk-pa/orders/ord-no-ev/jobs/job-no-ev/pdf",
			SHA256Checksum: strings.Repeat("d", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		_ = st.SaveJob(ctx, cmdNoEv, contracts.JobStatusDispatched)
		_ = st.MarkJobSubmitting(ctx, cmdNoEv.JobID)
		_ = st.RecordJobSubmission(ctx, cmdNoEv.JobID, "HPTank-93")

		clientNoEv, _ := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-93 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			SNMPPoller: func(context.Context) printer.HardwareTelemetry {
				return printer.HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: 101, CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
				}
			},
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		setHealthySnapshot(clientNoEv, time.Now().UTC())
		storedNoEv, _ := st.GetJob(ctx, cmdNoEv.JobID)
		if stNoEv := clientNoEv.reconcileSubmittedOrInterruptedJob(ctx, storedNoEv, "reconcile"); stNoEv == contracts.JobStatusCompleted {
			t.Fatalf("missing job_evidence row must not certify completion, got %s", stNoEv)
		}

		// Case 2: Unresolved native URI blocks verifyQueuesEmpty (and thus completion/termination)
		clientUnres, _ := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", CUPSRunner: func(context.Context, string, ...string) ([]byte, error) { return []byte(""), nil },
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		if err := clientUnres.verifyQueuesEmpty(ctx, ""); err == nil {
			t.Fatal("expected verifyQueuesEmpty to fail when native IPP URI is unresolved")
		}

		// Case 3: Current CUPS job remaining active in lpstat -W not-completed -o blocks verifyQueuesEmpty
		clientActive, _ := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					return []byte("HPTank-93 user 1024 Tue Nov 3 14:00:00 2026\n"), nil
				}
				return []byte(""), nil
			}),
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
		})
		errActive := clientActive.verifyQueuesEmpty(ctx, "HPTank-93")
		if errActive == nil {
			t.Fatal("expected verifyQueuesEmpty to fail when current CUPS job remains active in local queue")
		}
		var ownErr *printer.OwnershipViolationError
		if errors.As(errActive, &ownErr) {
			t.Fatalf("current CUPS job still present must not be classified as OwnershipViolationError: %v", errActive)
		}
	})

	t.Run("pending attribution invalidation survives ordinary reads, blocks certification, retries durably, and restart guard blocks certification", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "pa_attr_barrier.db")
		st, err := openCalibratedTestStore(t, dbPath)
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}

		cmd := contracts.PrintJobCommand{
			JobID: "job-attr-barrier", OrderID: "ord-attr-barrier", DocumentIndex: 0, TotalDocuments: 1,
			KioskID: "kiosk-pa", DisplayCode: "6004", DownloadURL: "/api/k/kiosk-pa/orders/ord-attr-barrier/jobs/job-attr-barrier/pdf",
			SHA256Checksum: strings.Repeat("e", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		_ = st.SaveJob(ctx, cmd, contracts.JobStatusDispatched)
		_ = st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 300, "1.1", 7, time.Now().UTC())
		_ = st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-94")

		wrapped := &failingAttrInvalidStore{
			failingEvidenceStore: &failingEvidenceStore{real: st},
			failMarkInvalid:      errors.New("sqlite write busy"),
		}
		var snmpCounter atomic.Int64
		snmpCounter.Store(299) // regression triggers invalidation first

		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: wrapped,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-94 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			SNMPPoller: func(context.Context) printer.HardwareTelemetry {
				return printer.HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: snmpCounter.Load(), CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
				}
			},
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			CompletionSettleWindow: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		setHealthySnapshot(client, time.Now().UTC())
		stored, _ := st.GetJob(ctx, cmd.JobID)

		// 1. Trigger anomaly while MarkJobAttributionInvalid fails.
		if st1 := client.reconcileSubmittedOrInterruptedJob(ctx, stored, "reconcile-1"); st1 == contracts.JobStatusCompleted {
			t.Fatal("must not complete when invalidation fails")
		}
		if !client.isPersistenceBlocked() {
			t.Fatal("expected persistence barrier active after failed invalidation")
		}

		// 2. Ordinary successful DB reads (GetIncompleteJobs inside reconcileInterruptedCUPSJob) must NOT clear barrier.
		// Even with subsequent apparently valid counter observations (301 = baseline + 1), certification is prohibited.
		snmpCounter.Store(301)
		client.reconcileInterruptedCUPSJob(ctx)
		if !client.isPersistenceBlocked() {
			t.Fatal("ordinary GetIncompleteJobs read must not clear pending attribution invalidation")
		}
		if st2 := client.reconcileSubmittedOrInterruptedJob(ctx, stored, "reconcile-2"); st2 == contracts.JobStatusCompleted {
			t.Fatal("must not certify completion while attribution invalidation remains pending")
		}

		// 3. Repeated reconciliation while invalidation succeeds on retry clears the obligation and persists attribution_invalid=1.
		wrapped.failMarkInvalid = nil
		client.reconcileInterruptedCUPSJob(ctx)
		if client.isPersistenceBlocked() {
			t.Fatal("expected persistence barrier to clear after durable invalidation retry succeeds")
		}
		evAfterRetry, err := st.GetJobEvidence(ctx, cmd.JobID)
		if err != nil || evAfterRetry == nil || !evAfterRetry.AttributionInvalid {
			t.Fatalf("expected durable attribution_invalid=1 after retry, got %+v (err=%v)", evAfterRetry, err)
		}

		// 4. Restart safety: unresolved evidence_verification_pending guard after restart blocks automatic certification.
		cmdGuard := contracts.PrintJobCommand{
			JobID: "job-guard-restart", OrderID: "ord-guard-restart", DocumentIndex: 0, TotalDocuments: 1,
			KioskID: "kiosk-pa", DisplayCode: "6005", DownloadURL: "/api/k/kiosk-pa/orders/ord-guard-restart/jobs/job-guard-restart/pdf",
			SHA256Checksum: strings.Repeat("f", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		if err := st.SaveJob(ctx, cmdGuard, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob cmdGuard: %v", err)
		}
		if err := st.MarkJobSubmittingWithBaseline(ctx, cmdGuard.JobID, true, 400, "1.1", 7, time.Now().UTC()); err != nil {
			t.Fatalf("MarkJobSubmittingWithBaseline cmdGuard: %v", err)
		}
		if err := st.RecordJobSubmission(ctx, cmdGuard.JobID, "HPTank-95"); err != nil {
			t.Fatalf("RecordJobSubmission cmdGuard: %v", err)
		}
		_ = st.UpdateProgress(ctx, contracts.JobProgressEvent{
			JobID: cmdGuard.JobID, KioskID: cmdGuard.KioskID, Status: contracts.JobStatusPausedError,
			Timestamp: time.Now().UTC(), ErrorReason: "interrupted",
		})
		if err := st.SetJobEvidenceVerificationPending(ctx, cmdGuard.JobID, true); err != nil {
			t.Fatalf("SetJobEvidenceVerificationPending: %v", err)
		}
		_ = st.Close()

		// Reopen DB with a brand-new Store and Client (empty in-memory pending maps).
		stReopened, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer stReopened.Close()

		clientRestarted, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: stReopened,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-95 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			SNMPPoller: func(context.Context) printer.HardwareTelemetry {
				return printer.HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: 401, CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
				}
			},
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			CompletionSettleWindow: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient restarted: %v", err)
		}
		setHealthySnapshot(clientRestarted, time.Now().UTC())
		storedGuard, _ := stReopened.GetJob(ctx, cmdGuard.JobID)
		for i := 0; i < 2; i++ {
			if stRestart := clientRestarted.reconcileSubmittedOrInterruptedJob(ctx, storedGuard, "restart"); stRestart == contracts.JobStatusCompleted {
				t.Fatalf("attempt %d: unresolved evidence_verification_pending guard after restart must prohibit automatic certification", i+1)
			}
			evGuard, evErr := stReopened.GetJobEvidence(ctx, cmdGuard.JobID)
			if evErr != nil || evGuard == nil || !evGuard.EvidenceVerificationPending {
				t.Fatalf("attempt %d: unresolved evidence_verification_pending guard must never be cleared, got %+v (err=%v)", i+1, evGuard, evErr)
			}
		}
	})

	t.Run("post-completion settling remains in evidence-only phase without restarting active-job monitor", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_settle_phase.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		cmd := contracts.PrintJobCommand{
			JobID: "job-settle-only", OrderID: "ord-settle-only", DocumentIndex: 0, TotalDocuments: 1,
			KioskID: "kiosk-pa", DisplayCode: "6006", DownloadURL: "/api/k/kiosk-pa/orders/ord-settle-only/jobs/job-settle-only/pdf",
			SHA256Checksum: strings.Repeat("a", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}
		if err := st.MarkJobSubmittingWithBaseline(ctx, cmd.JobID, true, 500, "1.1", 7, time.Now().UTC()); err != nil {
			t.Fatalf("MarkJobSubmittingWithBaseline: %v", err)
		}
		if err := st.RecordJobSubmission(ctx, cmd.JobID, "HPTank-96"); err != nil {
			t.Fatalf("RecordJobSubmission: %v", err)
		}
		_ = st.UpdateProgress(ctx, contracts.JobProgressEvent{
			JobID: cmd.JobID, KioskID: cmd.KioskID, Status: contracts.JobStatusPausedError,
			Timestamp: time.Now().UTC(), ErrorReason: "interrupted",
		})
		stored, _ := st.GetJob(ctx, cmd.JobID)

		var completedQueryCount atomic.Int32
		var snmpCalls atomic.Int32
		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							completedQueryCount.Add(1)
							return []byte("HPTank-96 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			HealthPollInterval:     20 * time.Millisecond,
			CompletionSettleWindow: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		setHealthySnapshot(client, time.Now().UTC())
		var logBuf bytes.Buffer
		origLogOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origLogOut)
		var cupsCompleted atomic.Bool
		poller := func(context.Context) printer.HardwareTelemetry {
			if snmpCalls.Add(1) < 5 {
				return printer.HardwareTelemetry{Online: false, ObservedAt: time.Now().UTC()}
			}
			return printer.HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 501, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
			}
		}
		if err := client.monitorCUPSWithPendingRetry(ctx, stored, nil, poller, &cupsCompleted); err != nil {
			t.Fatalf("expected post-completion settling to succeed, got %v", err)
		}
		if gotLogs := logBuf.String(); !strings.Contains(gotLogs, "Completion verification still pending for job "+stored.Command.JobID+" (attempt 1): completion verification pending for job "+stored.Command.JobID) {
			t.Fatalf("expected completion retry log to include pendingErr.Reason, got %q", gotLogs)
		}
		if !cupsCompleted.Load() {
			t.Fatal("expected cupsCompleted to be true")
		}
		if got := completedQueryCount.Load(); got != 1 {
			t.Fatalf("expected active-job monitor QueryCUPSJobInfo to run once (not restart), got %d calls", got)
		}
	})

	t.Run("temporary final shared-health uncertainty followed by recovery preserves later documents", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_final_health.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		cmd0 := contracts.PrintJobCommand{
			JobID: "job-fh-0", OrderID: "ord-fh", DocumentIndex: 0, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6007", DownloadURL: "/api/k/kiosk-pa/orders/ord-fh/jobs/job-fh-0/pdf",
			SHA256Checksum: strings.Repeat("b", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		cmd1 := contracts.PrintJobCommand{
			JobID: "job-fh-1", OrderID: "ord-fh", DocumentIndex: 1, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6007", DownloadURL: "/api/k/kiosk-pa/orders/ord-fh/jobs/job-fh-1/pdf",
			SHA256Checksum: strings.Repeat("c", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		if err := st.SaveJob(ctx, cmd0, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob cmd0: %v", err)
		}
		if err := st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob cmd1: %v", err)
		}
		if err := st.MarkJobSubmittingWithBaseline(ctx, cmd0.JobID, true, 600, "1.1", 7, time.Now().UTC()); err != nil {
			t.Fatalf("MarkJobSubmittingWithBaseline: %v", err)
		}
		if err := st.RecordJobSubmission(ctx, cmd0.JobID, "HPTank-97"); err != nil {
			t.Fatalf("RecordJobSubmission: %v", err)
		}
		_ = st.UpdateProgress(ctx, contracts.JobProgressEvent{
			JobID: cmd0.JobID, KioskID: cmd0.KioskID, Status: contracts.JobStatusPausedError,
			Timestamp: time.Now().UTC(), ErrorReason: "interrupted",
		})
		stored0, _ := st.GetJob(ctx, cmd0.JobID)

		client, err := NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: st,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-97 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			HealthPollInterval:     20 * time.Millisecond,
			CompletionSettleWindow: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		// Start with temporarily unverified shared health snapshot; recover after 120ms (across multiple settle windows).
		client.snapshotMu.Lock()
		client.latestSnap = telemetrySnapshot{
			HasSample: true, AcquiredAt: time.Now().UTC(),
			Health: contracts.PrinterHealth{EvaluatedHealth: contracts.EvaluatedHealthUnverified, ErrorMessage: "telemetry temporarily stale"},
		}
		client.snapshotMu.Unlock()
		go func() {
			time.Sleep(120 * time.Millisecond)
			setHealthySnapshot(client, time.Now().UTC())
		}()

		var cupsCompleted atomic.Bool
		poller := func(context.Context) printer.HardwareTelemetry {
			return printer.HardwareTelemetry{
				Online: true, HasLife: true, LifeCount: 601, CounterIndex: "1.1", CounterUnit: 7,
				HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
			}
		}
		if err := client.monitorCUPSWithPendingRetry(ctx, stored0, nil, poller, &cupsCompleted); err != nil {
			t.Fatalf("expected final health recovery during settling to succeed, got %v", err)
		}
		// Doc 1 must remain DISPATCHED and tray inventory must remain calibrated.
		j1, _ := st.GetJob(ctx, cmd1.JobID)
		if j1 == nil || j1.Status != contracts.JobStatusDispatched {
			t.Fatalf("expected later doc 1 to remain DISPATCHED, got %+v", j1)
		}
		if _, cal, err := st.GetPaperSupply(ctx); err != nil || !cal {
			t.Fatalf("expected paper tray calibration preserved, got cal=%v err=%v", cal, err)
		}
	})

	t.Run("temporary health uncertainty immediately after canonical settling does not stop siblings", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tmpDir := t.TempDir()
		st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "pa_post_settle_health.db"))
		if err != nil {
			t.Fatalf("openCalibratedTestStore: %v", err)
		}
		defer st.Close()

		cmd0 := contracts.PrintJobCommand{
			JobID: "job-psh-0", OrderID: "ord-psh", DocumentIndex: 0, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6008", DownloadURL: "/api/k/kiosk-pa/orders/ord-psh/jobs/job-psh-0/pdf",
			SHA256Checksum: strings.Repeat("d", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		cmd1 := contracts.PrintJobCommand{
			JobID: "job-psh-1", OrderID: "ord-psh", DocumentIndex: 1, TotalDocuments: 2,
			KioskID: "kiosk-pa", DisplayCode: "6008", DownloadURL: "/api/k/kiosk-pa/orders/ord-psh/jobs/job-psh-1/pdf",
			SHA256Checksum: strings.Repeat("e", 64), TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
			SourcePageCount: 1,
			PageRange:       "all",
			PagesPerSheet:   1,
			Orientation:     "AUTO",
			ColorMode:       "BW",
		}
		if err := st.SaveJob(ctx, cmd0, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob cmd0: %v", err)
		}
		if err := st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched); err != nil {
			t.Fatalf("SaveJob cmd1: %v", err)
		}
		if err := st.MarkJobSubmittingWithBaseline(ctx, cmd0.JobID, true, 700, "1.1", 7, time.Now().UTC()); err != nil {
			t.Fatalf("MarkJobSubmittingWithBaseline: %v", err)
		}
		if err := st.RecordJobSubmission(ctx, cmd0.JobID, "HPTank-98"); err != nil {
			t.Fatalf("RecordJobSubmission: %v", err)
		}
		if err := st.UpdateProgress(ctx, contracts.JobProgressEvent{
			JobID: cmd0.JobID, KioskID: cmd0.KioskID, Status: contracts.JobStatusPausedError,
			Timestamp: time.Now().UTC(), ErrorReason: "interrupted",
		}); err != nil {
			t.Fatalf("UpdateProgress cmd0: %v", err)
		}
		stored0, err := st.GetJob(ctx, cmd0.JobID)
		if err != nil || stored0 == nil {
			t.Fatalf("GetJob cmd0: job=%+v err=%v", stored0, err)
		}

		testDeadline, _ := ctx.Deadline()
		var client *Client
		var injectedUncertainty atomic.Bool
		wrappedStore := &postSettleUnverifiedStore{
			StateStore:   st,
			testDeadline: testDeadline,
			onResolved: func() {
				injectedUncertainty.Store(true)
				client.snapshotMu.Lock()
				client.latestSnap = telemetrySnapshot{
					HasSample: true, AcquiredAt: time.Now().UTC(),
					Health: contracts.PrinterHealth{
						EvaluatedHealth: contracts.EvaluatedHealthUnverified,
						ErrorMessage:    "post-settling stale",
						UpdatedAt:       time.Now().UTC(),
					},
				}
				client.snapshotMu.Unlock()
			},
		}
		client, err = NewClient(ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-pa", StateStore: wrappedStore,
			CUPSQueue: "HPTank", NativeIPPURI: "ipp://192.168.1.50:631/ipp/print",
			CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "lpstat" {
					for i, a := range args {
						if a == "-W" && i+1 < len(args) && args[i+1] == "completed" {
							return []byte("HPTank-98 user 1024 Tue Nov 3 14:00:00 2026\n\tjob-completed-successfully\n"), nil
						}
					}
				}
				return []byte(""), nil
			}),
			SNMPPoller: func(context.Context) printer.HardwareTelemetry {
				return printer.HardwareTelemetry{
					Online: true, HasLife: true, LifeCount: 701, CounterIndex: "1.1", CounterUnit: 7,
					HasCounterMeta: true, HasFlags: true, StatusState: "IDLE", ObservedAt: time.Now().UTC(),
				}
			},
			DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
			HealthPollInterval:     20 * time.Millisecond,
			CompletionSettleWindow: 80 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		setHealthySnapshot(client, time.Now().UTC())

		client.resumeCUPSMonitoring(ctx, stored0)

		if !injectedUncertainty.Load() {
			t.Fatal("expected canonical settling to resolve evidence guard and trigger post-settling uncertainty injection")
		}
		j0, err := st.GetJob(ctx, cmd0.JobID)
		if err != nil || j0 == nil || j0.Status != contracts.JobStatusCompleted {
			t.Fatalf("expected doc 0 to complete after canonical settling, got %+v err=%v", j0, err)
		}
		j1, err := st.GetJob(ctx, cmd1.JobID)
		if err != nil || j1 == nil || j1.Status != contracts.JobStatusDispatched {
			t.Fatalf("expected later sibling doc 1 to remain DISPATCHED, got %+v err=%v", j1, err)
		}
	})
}

type postSettleUnverifiedStore struct {
	StateStore
	testDeadline       time.Time
	evidenceAccepted   atomic.Bool
	finalHealthChecked atomic.Bool
	onResolved         func()
}

func (p *postSettleUnverifiedStore) RecordAcceptedCounterEvidence(ctx context.Context, jobID string, value int64, index string, unit int64, observedAt time.Time) error {
	err := p.StateStore.RecordAcceptedCounterEvidence(ctx, jobID, value, index, unit, observedAt)
	if err == nil {
		p.evidenceAccepted.Store(true)
	}
	return err
}

func (p *postSettleUnverifiedStore) GetPaperSupplySnapshot(ctx context.Context) (state.PaperSupplySnapshot, error) {
	if p.evidenceAccepted.Load() {
		if d, ok := ctx.Deadline(); ok && d.Before(p.testDeadline) {
			p.finalHealthChecked.Store(true)
		}
	}
	return p.StateStore.GetPaperSupplySnapshot(ctx)
}

func (p *postSettleUnverifiedStore) SetJobEvidenceVerificationPending(ctx context.Context, jobID string, pending bool) error {
	err := p.StateStore.SetJobEvidenceVerificationPending(ctx, jobID, pending)
	if err == nil && !pending && p.evidenceAccepted.Load() && p.finalHealthChecked.Load() && p.onResolved != nil {
		p.onResolved()
	}
	return err
}
