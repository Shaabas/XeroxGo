package spooler

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/coder/websocket"

	"xeroxgo/pkg/contracts"
)

func (c *Client) isMaintenanceActive(ctx context.Context) (bool, string) {
	if c == nil || c.cfg.StateStore == nil {
		return false, ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	maint, err := c.cfg.StateStore.GetMaintenanceState(ctx)
	if err != nil {
		// Fail closed on durable state read errors.
		return true, ""
	}
	if maint.State != "" && maint.State != contracts.MaintenanceNone {
		return true, maint.SessionID
	}
	return false, ""
}

func (c *Client) attachMaintenanceToHealth(ctx context.Context, h *contracts.PrinterHealth) {
	if c == nil || c.cfg.StateStore == nil || h == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	maint, err := c.cfg.StateStore.GetMaintenanceState(ctx)
	if err != nil {
		h.MaintenanceActive = true
		h.MaintenanceState = contracts.MaintenanceStartUncertain
		return
	}
	if maint.State != "" && maint.State != contracts.MaintenanceNone {
		h.MaintenanceActive = true
		h.MaintenanceSessionID = maint.SessionID
		h.MaintenanceState = maint.State
	} else {
		h.MaintenanceActive = false
		h.MaintenanceSessionID = ""
		h.MaintenanceState = contracts.MaintenanceNone
	}
	h.LastCompletedMaintenanceSession = maint.LastCompletedSessionID
	h.LastCompletedMaintenanceInvSeq = maint.LastCompletedInvSeq
}

func (c *Client) hasAnyLocalWorkLocked(ctx context.Context) (string, error) {
	c.activeMu.Lock()
	activeCount := len(c.activeJobs)
	c.monitoredMu.Lock()
	monitoredCount := len(c.monitoredJobs)
	c.monitoredMu.Unlock()
	c.activeMu.Unlock()
	if activeCount > 0 || monitoredCount > 0 {
		return "active or monitored print job is in progress", nil
	}
	c.deferredMu.Lock()
	deferredCount := len(c.deferredJobs)
	c.deferredMu.Unlock()
	c.queueMu.Lock()
	pendingQueueCount := len(c.pendingQueue)
	c.queueMu.Unlock()
	if deferredCount > 0 || pendingQueueCount > 0 || len(c.jobQueue) > 0 {
		return "queued or deferred print jobs are present", nil
	}
	incJobs, err := c.cfg.StateStore.GetIncompleteJobs(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to inspect incomplete jobs: %w", err)
	}
	if len(incJobs) > 0 {
		return fmt.Sprintf("%d incomplete or unresolved physical print job(s) exist", len(incJobs)), nil
	}
	pendingOutcomes, err := c.cfg.StateStore.GetPendingOutcomeSyncJobs(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to inspect pending safety-critical outcomes: %w", err)
	}
	if len(pendingOutcomes) > 0 {
		return fmt.Sprintf("%d pending safety-critical job outcome(s) await cloud sync", len(pendingOutcomes)), nil
	}
	return "", nil
}

func (c *Client) verifyBothQueuesEmptyForMaintenance(ctx context.Context) error {
	if c.cfg.MockPrinter {
		return nil
	}
	if strings.TrimSpace(c.cfg.CUPSQueue) == "" {
		return fmt.Errorf("CUPS queue is not configured; cannot verify empty printer queues for maintenance")
	}
	return c.verifyQueuesEmpty(ctx, "")
}

func (c *Client) handleMaintenanceStartMessage(ctx context.Context, conn *websocket.Conn, msg wireMessage) {
	sendAck := func(ok bool, mState string, invSeq uint64, healthPtr *contracts.PrinterHealth, errMsg string) {
		if conn == nil || strings.TrimSpace(msg.RequestID) == "" {
			return
		}
		_ = c.sendWire(ctx, conn, wireMessage{
			Type:                 "maintenance_start_ack",
			RequestID:            msg.RequestID,
			MaintenanceSessionID: msg.MaintenanceSessionID,
			MaintenanceState:     mState,
			OK:                   ok,
			InventorySeq:         invSeq,
			Health:               healthPtr,
			Error:                errMsg,
		})
	}

	sessID := strings.TrimSpace(msg.MaintenanceSessionID)
	if sessID == "" {
		sendAck(false, contracts.MaintenanceNone, 0, nil, "missing maintenance_session_id")
		return
	}

	c.maintGateMu.Lock()
	defer c.maintGateMu.Unlock()
	c.acqMu.Lock()
	defer c.acqMu.Unlock()
	c.calibrationMu.Lock()
	defer c.calibrationMu.Unlock()

	curMaint, err := c.cfg.StateStore.GetMaintenanceState(ctx)
	if err != nil {
		sendAck(false, contracts.MaintenanceStartUncertain, 0, nil, fmt.Sprintf("failed to read durable maintenance state: %v", err))
		return
	}
	if curMaint.LastCompletedSessionID == sessID {
		sendAck(false, contracts.MaintenanceNone, 0, nil, fmt.Sprintf("maintenance session %q was already completed", sessID))
		return
	}
	if curMaint.State == contracts.MaintenanceActive && curMaint.SessionID == sessID {
		// Idempotent duplicate start for the already-active session.
		h := c.CurrentHealthSnapshot(ctx)
		sendAck(true, contracts.MaintenanceActive, h.InventorySeq, &h, "")
		return
	}
	if curMaint.State != contracts.MaintenanceNone {
		sendAck(false, curMaint.State, 0, nil, fmt.Sprintf("conflicting maintenance session %q is in state %s", curMaint.SessionID, curMaint.State))
		return
	}

	if safe, safeReason := c.computeExecutionSafety(ctx, ""); !safe {
		sendAck(false, contracts.MaintenanceNone, 0, nil, safeReason)
		return
	}

	if reason, err := c.hasAnyLocalWorkLocked(ctx); err != nil {
		sendAck(false, contracts.MaintenanceNone, 0, nil, err.Error())
		return
	} else if reason != "" {
		sendAck(false, contracts.MaintenanceNone, 0, nil, reason)
		return
	}

	now := time.Now().UTC()
	snap := c.CurrentHealthSnapshot(ctx)
	c.snapshotMu.RLock()
	hasSample := c.latestSnap.HasSample
	acqAt := c.latestSnap.AcquiredAt
	c.snapshotMu.RUnlock()
	if !hasSample || now.Sub(acqAt) > DefaultTelemetryMaxAge {
		sendAck(false, contracts.MaintenanceNone, 0, nil, "fresh canonical hardware telemetry required before starting maintenance")
		return
	}
	if freshOK, _, freshErr := contracts.ValidateHealthEvidenceFreshness(snap, now, DefaultTelemetryMaxAge); !freshOK || snap.EvaluatedHealth == contracts.EvaluatedHealthUnverified {
		sendAck(false, contracts.MaintenanceNone, 0, nil, firstNonEmptyString(freshErr, "canonical hardware telemetry is unverified or stale"))
		return
	}
	if err := c.verifyBothQueuesEmptyForMaintenance(ctx); err != nil {
		sendAck(false, contracts.MaintenanceNone, 0, nil, err.Error())
		return
	}

	maint, invSnap, err := c.cfg.StateStore.ActivateMaintenance(ctx, sessID, msg.StartedBy)
	if err != nil {
		sendAck(false, contracts.MaintenanceNone, 0, nil, fmt.Sprintf("failed to persist maintenance interlock: %v", err))
		return
	}

	log.Printf("[SPOOLER] Preventative maintenance activated (session=%s, start_seq=%d, by=%q)", maint.SessionID, maint.StartSeq, maint.StartedBy)
	h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
	h.MaintenanceActive = true
	h.MaintenanceSessionID = maint.SessionID
	h.MaintenanceState = contracts.MaintenanceActive

	c.snapshotMu.Lock()
	if c.latestSnap.HasSample {
		c.latestSnap.Health = clonePrinterHealth(h)
	}
	c.snapshotMu.Unlock()

	if c.pinController != nil {
		c.pinController.SetAvailability(false, "kiosk is in preventative maintenance mode")
	}
	go c.syncCustomerServiceState(context.Background())

	sendAck(true, contracts.MaintenanceActive, invSnap.InventorySeq, &h, "")
}

func (c *Client) handleMaintenanceEndMessage(ctx context.Context, conn *websocket.Conn, msg wireMessage) {
	sendAck := func(ok bool, mState string, invSeq uint64, healthPtr *contracts.PrinterHealth, errMsg string) {
		if conn == nil || strings.TrimSpace(msg.RequestID) == "" {
			return
		}
		_ = c.sendWire(ctx, conn, wireMessage{
			Type:                 "maintenance_end_ack",
			RequestID:            msg.RequestID,
			MaintenanceSessionID: msg.MaintenanceSessionID,
			MaintenanceState:     mState,
			OK:                   ok,
			InventorySeq:         invSeq,
			Health:               healthPtr,
			Error:                errMsg,
		})
	}

	sessID := strings.TrimSpace(msg.MaintenanceSessionID)
	if sessID == "" {
		sendAck(false, contracts.MaintenanceActive, 0, nil, "missing maintenance_session_id")
		return
	}

	c.maintGateMu.Lock()
	defer c.maintGateMu.Unlock()
	c.acqMu.Lock()
	defer c.acqMu.Unlock()
	c.calibrationMu.Lock()
	defer c.calibrationMu.Unlock()

	curMaint, err := c.cfg.StateStore.GetMaintenanceState(ctx)
	if err != nil {
		sendAck(false, contracts.MaintenanceEndUncertain, 0, nil, fmt.Sprintf("failed to read durable maintenance state: %v", err))
		return
	}
	if curMaint.State == contracts.MaintenanceNone {
		if curMaint.LastCompletedSessionID == sessID && curMaint.LastCompletedInvSeq > 0 {
			h := c.CurrentHealthSnapshot(ctx)
			h.MaintenanceActive = false
			h.MaintenanceSessionID = ""
			h.MaintenanceState = contracts.MaintenanceNone
			h.LastCompletedMaintenanceSession = sessID
			h.LastCompletedMaintenanceInvSeq = curMaint.LastCompletedInvSeq
			sendAck(true, contracts.MaintenanceNone, curMaint.LastCompletedInvSeq, &h, "")
			return
		}
		sendAck(false, contracts.MaintenanceNone, 0, nil, "no maintenance session is active")
		return
	}
	if curMaint.SessionID != sessID {
		sendAck(false, curMaint.State, 0, nil, fmt.Sprintf("maintenance session mismatch: active=%q requested=%q", curMaint.SessionID, sessID))
		return
	}
	if curMaint.State == contracts.MaintenanceReleasePending {
		invSnap, invErr := c.cfg.StateStore.GetPaperSupplySnapshot(ctx)
		if invErr != nil {
			sendAck(false, contracts.MaintenanceEndUncertain, 0, nil, fmt.Sprintf("failed to read paper supply: %v", invErr))
			return
		}
		h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
		h.MaintenanceActive = true
		h.MaintenanceSessionID = sessID
		h.MaintenanceState = contracts.MaintenanceReleasePending
		h.LastCompletedMaintenanceSession = curMaint.LastCompletedSessionID
		h.LastCompletedMaintenanceInvSeq = curMaint.LastCompletedInvSeq
		sendAck(true, contracts.MaintenanceReleasePending, curMaint.LastCompletedInvSeq, &h, "")
		return
	}
	if c.isPersistenceBlocked() {
		sendAck(false, contracts.MaintenanceActive, 0, nil, firstNonEmptyString(c.persistenceBlockReason(), "durable persistence or startup recovery barrier active"))
		return
	}
	if reason, err := c.hasAnyLocalWorkLocked(ctx); err != nil {
		sendAck(false, contracts.MaintenanceActive, 0, nil, err.Error())
		return
	} else if reason != "" {
		sendAck(false, contracts.MaintenanceActive, 0, nil, reason)
		return
	}

	invSnap, err := c.cfg.StateStore.GetPaperSupplySnapshot(ctx)
	if err != nil {
		sendAck(false, contracts.MaintenanceActive, 0, nil, fmt.Sprintf("failed to verify paper supply: %v", err))
		return
	}
	if !invSnap.Calibrated || invSnap.InventorySeq <= curMaint.StartSeq {
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, nil,
			fmt.Sprintf("exact paper calibration newer than maintenance start (seq=%d > %d) is required before ending maintenance", invSnap.InventorySeq, curMaint.StartSeq))
		return
	}

	now := time.Now().UTC()
	snap := c.CurrentHealthSnapshot(ctx)
	snap.MaintenanceActive = false
	snap.MaintenanceSessionID = ""
	snap.MaintenanceState = contracts.MaintenanceNone
	c.snapshotMu.RLock()
	hasSample := c.latestSnap.HasSample
	acqAt := c.latestSnap.AcquiredAt
	c.snapshotMu.RUnlock()
	if !hasSample || now.Sub(acqAt) > DefaultTelemetryMaxAge {
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, nil, "fresh canonical hardware telemetry required before ending maintenance")
		return
	}
	if c.isHardwareFaultActive() {
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, nil, firstNonEmptyString(c.getFaultReason(), "active hardware fault"))
		return
	}
	if okAvail, availReason := contracts.IsHealthAvailable(snap, now, DefaultTelemetryMaxAge); !okAvail {
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, nil, availReason)
		return
	}
	if err := c.verifyBothQueuesEmptyForMaintenance(ctx); err != nil {
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, nil, err.Error())
		return
	}

	pendingRel, err := c.cfg.StateStore.BeginMaintenanceRelease(ctx, sessID, invSnap.InventorySeq)
	if err != nil {
		sendAck(false, contracts.MaintenanceEndUncertain, invSnap.InventorySeq, nil, fmt.Sprintf("failed to persist maintenance release-pending: %v", err))
		return
	}

	log.Printf("[SPOOLER] Preventative maintenance release pending cloud confirmation (session=%s, final_seq=%d)", sessID, invSnap.InventorySeq)
	h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
	h.MaintenanceActive = true
	h.MaintenanceSessionID = sessID
	h.MaintenanceState = contracts.MaintenanceReleasePending
	h.LastCompletedMaintenanceSession = pendingRel.LastCompletedSessionID
	h.LastCompletedMaintenanceInvSeq = pendingRel.LastCompletedInvSeq

	c.snapshotMu.Lock()
	if c.latestSnap.HasSample {
		c.latestSnap.Health = clonePrinterHealth(h)
	}
	c.snapshotMu.Unlock()

	sendAck(true, contracts.MaintenanceReleasePending, invSnap.InventorySeq, &h, "")
}

func (c *Client) handleMaintenanceReleaseMessage(ctx context.Context, conn *websocket.Conn, msg wireMessage) {
	sendAck := func(ok bool, mState string, invSeq uint64, healthPtr *contracts.PrinterHealth, errMsg string) {
		if conn == nil || strings.TrimSpace(msg.RequestID) == "" {
			return
		}
		_ = c.sendWire(ctx, conn, wireMessage{
			Type:                 "maintenance_release_ack",
			RequestID:            msg.RequestID,
			MaintenanceSessionID: msg.MaintenanceSessionID,
			MaintenanceState:     mState,
			OK:                   ok,
			InventorySeq:         invSeq,
			Health:               healthPtr,
			Error:                errMsg,
		})
	}

	sessID := strings.TrimSpace(msg.MaintenanceSessionID)
	if sessID == "" {
		sendAck(false, contracts.MaintenanceReleasePending, 0, nil, "missing maintenance_session_id")
		return
	}

	c.maintGateMu.Lock()
	defer c.maintGateMu.Unlock()
	c.acqMu.Lock()
	defer c.acqMu.Unlock()
	c.calibrationMu.Lock()
	defer c.calibrationMu.Unlock()

	curMaint, err := c.cfg.StateStore.GetMaintenanceState(ctx)
	if err != nil {
		sendAck(false, contracts.MaintenanceEndUncertain, 0, nil, fmt.Sprintf("failed to read durable maintenance state: %v", err))
		return
	}
	if curMaint.State == contracts.MaintenanceNone {
		if curMaint.LastCompletedSessionID == sessID && curMaint.LastCompletedInvSeq > 0 {
			invSnap, invErr := c.cfg.StateStore.GetPaperSupplySnapshot(ctx)
			if invErr != nil {
				sendAck(false, contracts.MaintenanceEndUncertain, 0, nil, fmt.Sprintf("failed to verify paper supply: %v", invErr))
				return
			}
			h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
			h.MaintenanceActive = false
			h.MaintenanceSessionID = ""
			h.MaintenanceState = contracts.MaintenanceNone
			h.LastCompletedMaintenanceSession = curMaint.LastCompletedSessionID
			h.LastCompletedMaintenanceInvSeq = curMaint.LastCompletedInvSeq
			sendAck(true, contracts.MaintenanceNone, invSnap.InventorySeq, &h, "")
			return
		}
		sendAck(false, contracts.MaintenanceNone, 0, nil, "no maintenance session is pending release")
		return
	}
	if curMaint.SessionID != sessID || curMaint.State != contracts.MaintenanceReleasePending {
		sendAck(false, curMaint.State, 0, nil, fmt.Sprintf("cannot release maintenance from state=%s session=%q (requested=%q)", curMaint.State, curMaint.SessionID, sessID))
		return
	}
	if msg.InventorySeq == 0 || msg.InventorySeq != curMaint.LastCompletedInvSeq {
		sendAck(false, contracts.MaintenanceReleasePending, curMaint.LastCompletedInvSeq, nil,
			fmt.Sprintf("release inventory revision mismatch: cmd=%d expected=%d", msg.InventorySeq, curMaint.LastCompletedInvSeq))
		return
	}
	if c.isPersistenceBlocked() {
		sendAck(false, contracts.MaintenanceReleasePending, 0, nil, firstNonEmptyString(c.persistenceBlockReason(), "durable persistence barrier active"))
		return
	}
	if reason, err := c.hasAnyLocalWorkLocked(ctx); err != nil {
		sendAck(false, contracts.MaintenanceReleasePending, 0, nil, err.Error())
		return
	} else if reason != "" {
		sendAck(false, contracts.MaintenanceReleasePending, 0, nil, reason)
		return
	}
	invSnap, err := c.cfg.StateStore.GetPaperSupplySnapshot(ctx)
	if err != nil {
		sendAck(false, contracts.MaintenanceReleasePending, 0, nil, fmt.Sprintf("failed to verify paper supply: %v", err))
		return
	}
	if !invSnap.Calibrated || invSnap.InventorySeq <= curMaint.StartSeq || invSnap.InventorySeq != curMaint.LastCompletedInvSeq {
		if _, revErr := c.cfg.StateStore.RevertMaintenanceReleaseToActive(ctx, sessID); revErr != nil {
			sendAck(false, contracts.MaintenanceEndUncertain, invSnap.InventorySeq, nil, fmt.Sprintf("failed to revert invalidated release preparation: %v", revErr))
			return
		}
		h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
		h.MaintenanceActive = true
		h.MaintenanceSessionID = sessID
		h.MaintenanceState = contracts.MaintenanceActive
		h.LastCompletedMaintenanceSession = ""
		h.LastCompletedMaintenanceInvSeq = 0
		c.snapshotMu.Lock()
		if c.latestSnap.HasSample {
			c.latestSnap.Health = clonePrinterHealth(h)
		}
		c.snapshotMu.Unlock()
		sendAck(false, contracts.MaintenanceActive, invSnap.InventorySeq, &h,
			fmt.Sprintf("calibration invalidated after release preparation (calibrated=%v seq=%d prepared=%d); returned to ACTIVE for recalibration",
				invSnap.Calibrated, invSnap.InventorySeq, curMaint.LastCompletedInvSeq))
		return
	}
	now := time.Now().UTC()
	snap := c.CurrentHealthSnapshot(ctx)
	snap.MaintenanceActive = false
	snap.MaintenanceSessionID = ""
	snap.MaintenanceState = contracts.MaintenanceNone
	c.snapshotMu.RLock()
	hasSample := c.latestSnap.HasSample
	acqAt := c.latestSnap.AcquiredAt
	c.snapshotMu.RUnlock()
	if !hasSample || now.Sub(acqAt) > DefaultTelemetryMaxAge {
		sendAck(false, contracts.MaintenanceReleasePending, invSnap.InventorySeq, nil, "fresh canonical hardware telemetry required before release")
		return
	}
	if c.isHardwareFaultActive() {
		sendAck(false, contracts.MaintenanceReleasePending, invSnap.InventorySeq, nil, firstNonEmptyString(c.getFaultReason(), "active hardware fault"))
		return
	}
	if okAvail, availReason := contracts.IsHealthAvailable(snap, now, DefaultTelemetryMaxAge); !okAvail {
		sendAck(false, contracts.MaintenanceReleasePending, invSnap.InventorySeq, nil, availReason)
		return
	}
	if err := c.verifyBothQueuesEmptyForMaintenance(ctx); err != nil {
		sendAck(false, contracts.MaintenanceReleasePending, invSnap.InventorySeq, nil, err.Error())
		return
	}

	released, err := c.cfg.StateStore.CommitMaintenanceRelease(ctx, sessID)
	if err != nil {
		sendAck(false, contracts.MaintenanceEndUncertain, invSnap.InventorySeq, nil, fmt.Sprintf("failed to commit durable maintenance release: %v", err))
		return
	}

	log.Printf("[SPOOLER] Preventative maintenance released cleanly (session=%s, final_seq=%d)", sessID, invSnap.InventorySeq)
	h := c.updateSnapshotInventoryFromDurableLocked(ctx, invSnap)
	h.MaintenanceActive = false
	h.MaintenanceSessionID = ""
	h.MaintenanceState = contracts.MaintenanceNone
	h.LastCompletedMaintenanceSession = released.LastCompletedSessionID
	h.LastCompletedMaintenanceInvSeq = released.LastCompletedInvSeq

	c.snapshotMu.Lock()
	if c.latestSnap.HasSample {
		c.latestSnap.Health = clonePrinterHealth(h)
	}
	c.snapshotMu.Unlock()

	go c.syncCustomerServiceState(context.Background())
	sendAck(true, contracts.MaintenanceNone, invSnap.InventorySeq, &h, "")
}
