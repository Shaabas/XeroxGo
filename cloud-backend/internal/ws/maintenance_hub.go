package ws

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coder/websocket/wsjson"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func (h *Hub) setKioskMaintenanceMem(kioskID, state string) {
	if h == nil || kioskID == "" {
		return
	}
	h.maintMu.Lock()
	if h.maintStates == nil {
		h.maintStates = make(map[string]string)
	}
	if state == "" || state == contracts.MaintenanceNone {
		delete(h.maintStates, kioskID)
	} else {
		h.maintStates[kioskID] = state
	}
	h.maintMu.Unlock()
}

func (h *Hub) isKioskInMaintenanceMem(kioskID string) bool {
	if h == nil || kioskID == "" {
		return false
	}
	h.maintMu.RLock()
	st := h.maintStates[kioskID]
	h.maintMu.RUnlock()
	return st != "" && st != contracts.MaintenanceNone
}

func validateMaintenanceAckPayload(expectedOp, expectedSessionID string, msg wireMessage, now time.Time) (bool, string) {
	if !msg.OK {
		return false, strings.TrimSpace(msg.Error)
	}
	if strings.TrimSpace(msg.MaintenanceSessionID) != expectedSessionID {
		return false, "maintenance acknowledgement session mismatch"
	}
	if msg.Health == nil {
		return false, "maintenance acknowledgement missing health snapshot"
	}
	if err := validateHealthPayload(msg.Health, now); err != nil {
		return false, fmt.Sprintf("invalid maintenance acknowledgement health: %v", err)
	}
	if okFresh, _, freshErr := contracts.ValidateHealthEvidenceFreshness(*msg.Health, now, DefaultTelemetryFreshnessWindow); !okFresh {
		return false, firstNonEmpty(freshErr, "stale maintenance acknowledgement telemetry")
	}
	if msg.InventorySeq == 0 || msg.InventorySeq != msg.Health.InventorySeq {
		return false, "maintenance acknowledgement inventory sequence mismatch"
	}
	switch expectedOp {
	case "start":
		if strings.TrimSpace(msg.MaintenanceState) != contracts.MaintenanceActive ||
			!msg.Health.MaintenanceActive ||
			msg.Health.MaintenanceState != contracts.MaintenanceActive ||
			msg.Health.MaintenanceSessionID != expectedSessionID ||
			msg.Health.InventoryCalibrated {
			return false, "contradictory maintenance_start acknowledgement state"
		}
		return true, ""
	case "end":
		ackSt := strings.TrimSpace(msg.MaintenanceState)
		switch ackSt {
		case contracts.MaintenanceReleasePending:
			if !msg.Health.MaintenanceActive ||
				msg.Health.MaintenanceState != contracts.MaintenanceReleasePending ||
				msg.Health.MaintenanceSessionID != expectedSessionID ||
				!msg.Health.InventoryCalibrated ||
				msg.Health.LastCompletedMaintenanceSession != expectedSessionID ||
				msg.Health.LastCompletedMaintenanceInvSeq != msg.InventorySeq {
				return false, "contradictory maintenance_end release-pending acknowledgement state"
			}
			return true, ""
		case contracts.MaintenanceNone:
			if msg.Health.MaintenanceActive ||
				(msg.Health.MaintenanceState != "" && msg.Health.MaintenanceState != contracts.MaintenanceNone) ||
				!msg.Health.InventoryCalibrated ||
				msg.Health.LastCompletedMaintenanceSession != expectedSessionID ||
				msg.Health.LastCompletedMaintenanceInvSeq != msg.InventorySeq {
				return false, "contradictory maintenance_end acknowledgement state"
			}
			return true, ""
		default:
			return false, "unexpected maintenance_end acknowledgement state"
		}
	case "release":
		if strings.TrimSpace(msg.MaintenanceState) != contracts.MaintenanceNone ||
			msg.Health.MaintenanceActive ||
			(msg.Health.MaintenanceState != "" && msg.Health.MaintenanceState != contracts.MaintenanceNone) ||
			!msg.Health.InventoryCalibrated ||
			msg.Health.LastCompletedMaintenanceSession != expectedSessionID ||
			msg.Health.LastCompletedMaintenanceInvSeq != msg.InventorySeq {
			return false, "contradictory maintenance_release acknowledgement state"
		}
		return true, ""
	default:
		return false, "unknown maintenance operation"
	}
}

func (h *Hub) handleMaintenanceAck(kioskID string, sess *kioskSession, msg wireMessage) {
	if sess == nil || strings.TrimSpace(msg.RequestID) == "" || !h.isActiveSession(kioskID, sess) {
		return
	}
	expectedOp := "start"
	switch msg.Type {
	case "maintenance_end_ack":
		expectedOp = "end"
	case "maintenance_release_ack":
		expectedOp = "release"
	}

	sess.healthMu.Lock()
	op := sess.pendingMaint
	if op == nil || op.opType != expectedOp || op.reqID != msg.RequestID || op.sessionID != msg.MaintenanceSessionID || sess.inactive.Load() {
		sess.healthMu.Unlock()
		return
	}
	sess.pendingMaint = nil
	now := time.Now().UTC()
	ackOK, ackErr := validateMaintenanceAckPayload(expectedOp, op.sessionID, msg, now)
	var validHealth *contracts.PrinterHealth
	if ackOK && msg.Health != nil {
		if msg.Health.InventorySeq < sess.inventory.InventorySeq {
			ackOK = false
			ackErr = fmt.Sprintf("stale maintenance acknowledgement inventory seq %d < %d", msg.Health.InventorySeq, sess.inventory.InventorySeq)
		} else {
			copied := cloneHealth(*msg.Health)
			validHealth = &copied
		}
	}
	sess.healthMu.Unlock()

	if ackOK && validHealth != nil {
		accepted, _, _, _, reason := h.applyCanonicalHealthFrame(context.Background(), kioskID, sess, validHealth)
		if !accepted {
			ackOK = false
			ackErr = firstNonEmpty(reason, "canonical health frame rejected maintenance acknowledgement")
		}
	}

	ackState := strings.TrimSpace(msg.MaintenanceState)
	if msg.OK && !ackOK {
		// Contradictory/invalid/rejected OK ack must be treated as uncertain, never as clean completion.
		ackState = contracts.MaintenanceStartUncertain
		if expectedOp == "end" || expectedOp == "release" {
			ackState = contracts.MaintenanceEndUncertain
		}
	}

	if op.ch != nil {
		select {
		case op.ch <- pendingMaintenanceAck{
			opType:    expectedOp,
			reqID:     msg.RequestID,
			sessionID: msg.MaintenanceSessionID,
			state:     ackState,
			seq:       msg.InventorySeq,
			ok:        ackOK,
			errMsg:    ackErr,
		}:
		default:
		}
	}
}

// StartMaintenance persists a durable maintenance admission block, invalidates any active unpaid
// checkouts, transmits maintenance_start to the connected kiosk, and awaits correlated confirmation.
// Lock order: reserveMu -> sess.sendMu -> sess.healthMu.
func (h *Hub) StartMaintenance(ctx context.Context, kioskID, startedBy string) (*store.KioskMaintenance, error) {
	if h == nil || h.db == nil {
		return nil, errors.New("hub or store unavailable")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	opSeq := h.maintSeq.Add(1)
	newSessionID := fmt.Sprintf("maint-%d-%d", time.Now().UnixNano(), opSeq)
	opID := fmt.Sprintf("maint-start-%d-%d", time.Now().UnixNano(), opSeq)
	ackCh := make(chan pendingMaintenanceAck, 1)

	unlockReserve := h.LockKioskReservation(kioskID)
	blockingReason, activeUnpaid, err := h.db.HasBlockingWorkForMaintenance(ctx, kioskID)
	if err != nil {
		unlockReserve()
		return nil, fmt.Errorf("failed to verify maintenance preconditions: %w", err)
	}
	if blockingReason != "" {
		unlockReserve()
		return nil, fmt.Errorf("%w: %s", store.ErrMaintenanceBlocked, blockingReason)
	}
	if activeUnpaid > 0 {
		if err := h.db.CancelActiveUnpaidSessionsForKiosk(ctx, kioskID, time.Now().UTC()); err != nil {
			unlockReserve()
			return nil, fmt.Errorf("failed to invalidate active unpaid checkouts: %w", err)
		}
	}

	h.mu.RLock()
	sess, ok := h.sessions[kioskID]
	h.mu.RUnlock()
	if !ok || sess == nil || !h.isActiveSession(kioskID, sess) {
		unlockReserve()
		return nil, errors.New("kiosk not connected")
	}

	// Lock order: reserveMu -> DB tx -> [release DB tx] -> sess.sendMu -> sess.healthMu.
	sess.healthMu.Lock()
	if sess.pendingRefill != nil {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: paper calibration is currently pending", store.ErrMaintenanceConflict)
	}
	if sess.pendingMaint != nil {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: another maintenance operation is already in-flight", store.ErrMaintenanceConflict)
	}
	initialSeq := sess.inventory.InventorySeq
	sess.healthMu.Unlock()

	maint, err := h.db.BeginMaintenanceStart(ctx, kioskID, newSessionID, opID, startedBy, initialSeq)
	if err != nil {
		unlockReserve()
		return nil, err
	}
	h.setKioskMaintenanceMem(kioskID, maint.State)

	sess.sendMu.Lock()
	sess.healthMu.Lock()
	if !h.isActiveSession(kioskID, sess) {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, "kiosk disconnected before maintenance_start transmission")
		return nil, errors.New("kiosk not connected")
	}
	if sess.pendingRefill != nil || sess.pendingMaint != nil {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		if abortErr := h.db.AbortMaintenanceStart(context.Background(), kioskID, maint.SessionID, opID, "conflicting operation in-flight before transmission"); abortErr == nil {
			h.setKioskMaintenanceMem(kioskID, contracts.MaintenanceNone)
		}
		return nil, fmt.Errorf("%w: another maintenance or calibration operation is already in-flight", store.ErrMaintenanceConflict)
	}
	sess.pendingMaint = &pendingMaintenanceOp{
		opType:    "start",
		reqID:     opID,
		sessionID: maint.SessionID,
		ch:        ackCh,
	}
	sess.expiryTimerGen++
	if sess.expiryTimer != nil {
		sess.expiryTimer.Stop()
		sess.expiryTimer = nil
	}
	sess.healthMu.Unlock()

	writeErr := wsjson.Write(ctx, sess.conn, wireMessage{
		Type:                 "maintenance_start",
		RequestID:            opID,
		MaintenanceSessionID: maint.SessionID,
		StartedBy:            startedBy,
	})
	sess.sendMu.Unlock()
	unlockReserve()

	clearPending := func() {
		sess.healthMu.Lock()
		if sess.pendingMaint != nil && sess.pendingMaint.reqID == opID {
			sess.pendingMaint = nil
		}
		sess.healthMu.Unlock()
	}

	if writeErr != nil {
		clearPending()
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, fmt.Sprintf("maintenance_start write failed: %v", writeErr))
		return nil, fmt.Errorf("failed to transmit maintenance_start: %w", writeErr)
	}

	select {
	case ack := <-ackCh:
		if !h.isActiveSession(kioskID, sess) {
			_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, "kiosk session replaced before maintenance_start confirmation")
			return nil, errors.New("kiosk session replaced before maintenance confirmation")
		}
		if ack.ok && ack.state == contracts.MaintenanceActive {
			res, err := h.db.ConfirmMaintenanceActive(context.Background(), kioskID, maint.SessionID, opID, ack.seq)
			if err == nil && res != nil {
				h.setKioskMaintenanceMem(kioskID, res.State)
			}
			return res, err
		}
		if !ack.ok && ack.state == contracts.MaintenanceNone {
			if abortErr := h.db.AbortMaintenanceStart(context.Background(), kioskID, maint.SessionID, opID, ack.errMsg); abortErr == nil {
				h.setKioskMaintenanceMem(kioskID, contracts.MaintenanceNone)
			}
			return nil, fmt.Errorf("%w: %s", store.ErrMaintenanceBlocked, firstNonEmpty(ack.errMsg, "kiosk rejected maintenance start"))
		}
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, firstNonEmpty(ack.errMsg, "ambiguous maintenance_start acknowledgement"))
		return nil, errors.New(firstNonEmpty(ack.errMsg, "ambiguous maintenance_start acknowledgement"))
	case <-sess.closed:
		clearPending()
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, "kiosk disconnected before maintenance_start acknowledgement")
		return nil, errors.New("kiosk disconnected before confirming maintenance start")
	case <-ctx.Done():
		clearPending()
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceStartUncertain, "timed out waiting for maintenance_start acknowledgement")
		return nil, fmt.Errorf("timed out waiting for maintenance_start confirmation: %w", ctx.Err())
	}
}

// EndMaintenance verifies expectedSessionID, post-start exact calibration, and fresh readiness,
// transmits maintenance_end, and clears durable maintenance only after correlated Pi confirmation.
// Lock order: reserveMu -> sess.sendMu -> sess.healthMu.
func (h *Hub) EndMaintenance(ctx context.Context, kioskID, expectedSessionID string) (*store.KioskMaintenance, error) {
	if h == nil || h.db == nil {
		return nil, errors.New("hub or store unavailable")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if expectedSessionID == "" {
		return nil, fmt.Errorf("%w: maintenance session_id is required to end maintenance", store.ErrMaintenanceConflict)
	}

	opSeq := h.maintSeq.Add(1)
	opID := fmt.Sprintf("maint-end-%d-%d", time.Now().UnixNano(), opSeq)
	ackCh := make(chan pendingMaintenanceAck, 1)

	unlockReserve := h.LockKioskReservation(kioskID)
	curMaint, err := h.db.GetKioskMaintenance(ctx, kioskID)
	if err != nil {
		unlockReserve()
		return nil, err
	}
	if curMaint.State != contracts.MaintenanceActive &&
		curMaint.State != contracts.MaintenanceEndUncertain &&
		curMaint.State != contracts.MaintenanceEnding &&
		curMaint.State != contracts.MaintenanceReleasePending {
		unlockReserve()
		return nil, fmt.Errorf("%w: kiosk is not in maintenance (%s)", store.ErrMaintenanceConflict, curMaint.State)
	}
	if curMaint.SessionID != expectedSessionID {
		unlockReserve()
		return nil, fmt.Errorf("%w: stale maintenance session %q != active %q", store.ErrMaintenanceConflict, expectedSessionID, curMaint.SessionID)
	}

	h.mu.RLock()
	sess, ok := h.sessions[kioskID]
	h.mu.RUnlock()
	if !ok || sess == nil || !h.isActiveSession(kioskID, sess) {
		unlockReserve()
		return nil, errors.New("kiosk not connected")
	}

	// If already durably authorized in RELEASE_PENDING, transmit/await maintenance_release directly.
	if curMaint.State == contracts.MaintenanceReleasePending {
		if curMaint.LastCalibratedSeq <= curMaint.StartInventorySeq {
			unlockReserve()
			return nil, fmt.Errorf("%w: release authorization lacks post-start calibration", store.ErrMaintenanceConflict)
		}
		unlockReserve()
		return h.sendAndAwaitMaintenanceRelease(ctx, kioskID, sess, expectedSessionID)
	}

	// Lock order: reserveMu -> DB tx -> [release DB tx] -> sess.sendMu -> sess.healthMu.
	sess.healthMu.Lock()
	if sess.pendingRefill != nil {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: paper calibration is currently pending", store.ErrMaintenanceConflict)
	}
	if sess.pendingMaint != nil {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: another maintenance operation is already in-flight", store.ErrMaintenanceConflict)
	}
	if !sess.inventory.InventoryCalibrated || sess.inventory.InventorySeq <= curMaint.StartInventorySeq {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: exact paper calibration newer than maintenance start (seq=%d > %d) is required before ending maintenance",
			store.ErrMaintenanceBlocked, sess.inventory.InventorySeq, curMaint.StartInventorySeq)
	}
	if ready, reason := isHealthEntryReady(sess.latestHealth, time.Now().UTC()); !ready {
		sess.healthMu.Unlock()
		unlockReserve()
		return nil, fmt.Errorf("%w: kiosk hardware not ready (%s)", store.ErrMaintenanceBlocked, reason)
	}
	sess.healthMu.Unlock()

	maint, err := h.db.BeginMaintenanceEnd(ctx, kioskID, expectedSessionID, opID)
	if err != nil {
		unlockReserve()
		return nil, err
	}

	sess.sendMu.Lock()
	sess.healthMu.Lock()
	if !h.isActiveSession(kioskID, sess) {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, "kiosk disconnected before maintenance_end transmission")
		return nil, errors.New("kiosk not connected")
	}
	if sess.pendingRefill != nil || sess.pendingMaint != nil {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		_ = h.db.RevertMaintenanceEndToActive(context.Background(), kioskID, maint.SessionID, opID, "conflicting operation in-flight before transmission")
		return nil, fmt.Errorf("%w: another maintenance or calibration operation is already in-flight", store.ErrMaintenanceConflict)
	}
	sess.pendingMaint = &pendingMaintenanceOp{
		opType:    "end",
		reqID:     opID,
		sessionID: maint.SessionID,
		ch:        ackCh,
	}
	sess.healthMu.Unlock()

	writeErr := wsjson.Write(ctx, sess.conn, wireMessage{
		Type:                 "maintenance_end",
		RequestID:            opID,
		MaintenanceSessionID: maint.SessionID,
	})
	sess.sendMu.Unlock()
	unlockReserve()

	clearPending := func(targetReqID string) {
		sess.healthMu.Lock()
		if sess.pendingMaint != nil && sess.pendingMaint.reqID == targetReqID {
			sess.pendingMaint = nil
		}
		sess.healthMu.Unlock()
	}

	if writeErr != nil {
		clearPending(opID)
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, fmt.Sprintf("maintenance_end write failed: %v", writeErr))
		return nil, fmt.Errorf("failed to transmit maintenance_end: %w", writeErr)
	}

	select {
	case ack := <-ackCh:
		if !h.isActiveSession(kioskID, sess) {
			_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, "kiosk session replaced before maintenance_end confirmation")
			return nil, errors.New("kiosk session replaced before maintenance end confirmation")
		}
		if ack.ok && (ack.state == contracts.MaintenanceReleasePending || ack.state == contracts.MaintenanceNone) {
			authMaint, err := h.db.AuthorizeMaintenanceRelease(context.Background(), kioskID, maint.SessionID, opID, ack.seq)
			if err != nil {
				return nil, err
			}
			h.setKioskMaintenanceMem(kioskID, authMaint.State)
			if ack.state == contracts.MaintenanceNone {
				res, changed, err := h.db.CompleteMaintenanceRelease(context.Background(), kioskID, maint.SessionID, opID, ack.seq)
				if err != nil {
					return nil, err
				}
				if changed && res != nil {
					h.setKioskMaintenanceMem(kioskID, res.State)
				}
				return res, nil
			}
			return h.sendAndAwaitMaintenanceRelease(ctx, kioskID, sess, maint.SessionID)
		}
		if !ack.ok && ack.state == contracts.MaintenanceActive {
			_ = h.db.RevertMaintenanceEndToActive(context.Background(), kioskID, maint.SessionID, opID, ack.errMsg)
			return nil, fmt.Errorf("%w: %s", store.ErrMaintenanceBlocked, firstNonEmpty(ack.errMsg, "kiosk rejected maintenance end"))
		}
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, firstNonEmpty(ack.errMsg, "ambiguous maintenance_end acknowledgement"))
		return nil, errors.New(firstNonEmpty(ack.errMsg, "ambiguous maintenance_end acknowledgement"))
	case <-sess.closed:
		clearPending(opID)
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, "kiosk disconnected before maintenance_end acknowledgement")
		return nil, errors.New("kiosk disconnected before confirming maintenance end")
	case <-ctx.Done():
		clearPending(opID)
		_, _ = h.db.MarkMaintenanceUncertain(context.Background(), kioskID, maint.SessionID, opID, contracts.MaintenanceEndUncertain, "timed out waiting for maintenance_end acknowledgement")
		return nil, fmt.Errorf("timed out waiting for maintenance_end confirmation: %w", ctx.Err())
	}
}

func (h *Hub) sendAndAwaitMaintenanceRelease(ctx context.Context, kioskID string, sess *kioskSession, sessionID string) (*store.KioskMaintenance, error) {
	if h == nil || h.db == nil {
		return nil, errors.New("hub or store unavailable")
	}
	cur, err := h.db.GetKioskMaintenance(ctx, kioskID)
	if err != nil {
		return nil, fmt.Errorf("failed to verify durable release authorization: %w", err)
	}
	if cur.State != contracts.MaintenanceReleasePending || cur.SessionID != sessionID || cur.LastCalibratedSeq <= cur.StartInventorySeq {
		return nil, fmt.Errorf("%w: no matching durable RELEASE_PENDING authorization for session %q", store.ErrMaintenanceConflict, sessionID)
	}

	relOpID := fmt.Sprintf("maint-rel-%d-%d", time.Now().UnixNano(), h.maintSeq.Add(1))
	relCh := make(chan pendingMaintenanceAck, 1)

	sess.sendMu.Lock()
	sess.healthMu.Lock()
	if !h.isActiveSession(kioskID, sess) || sess.pendingMaint != nil {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		return nil, errors.New("kiosk session unavailable for maintenance release confirmation")
	}
	sess.pendingMaint = &pendingMaintenanceOp{
		opType:    "release",
		reqID:     relOpID,
		sessionID: sessionID,
		ch:        relCh,
	}
	sess.healthMu.Unlock()
	writeErr := wsjson.Write(ctx, sess.conn, wireMessage{
		Type:                 "maintenance_release",
		RequestID:            relOpID,
		MaintenanceSessionID: sessionID,
	})
	sess.sendMu.Unlock()

	clearRel := func() {
		sess.healthMu.Lock()
		if sess.pendingMaint != nil && sess.pendingMaint.reqID == relOpID {
			sess.pendingMaint = nil
		}
		sess.healthMu.Unlock()
	}
	if writeErr != nil {
		clearRel()
		return nil, fmt.Errorf("failed to transmit maintenance_release: %w", writeErr)
	}
	select {
	case relAck := <-relCh:
		if !relAck.ok || relAck.state != contracts.MaintenanceNone {
			return nil, errors.New(firstNonEmpty(relAck.errMsg, "kiosk failed to confirm maintenance release"))
		}
		res, changed, err := h.db.CompleteMaintenanceRelease(context.Background(), kioskID, sessionID, "", relAck.seq)
		if err != nil {
			return nil, err
		}
		if changed && res != nil {
			h.setKioskMaintenanceMem(kioskID, res.State)
		}
		return res, nil
	case <-sess.closed:
		clearRel()
		return nil, errors.New("kiosk disconnected before confirming maintenance release")
	case <-ctx.Done():
		clearRel()
		return nil, fmt.Errorf("timed out waiting for maintenance_release confirmation: %w", ctx.Err())
	}
}

func (h *Hub) sendMaintenanceReleaseAsync(kioskID string, sess *kioskSession, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = h.sendAndAwaitMaintenanceRelease(ctx, kioskID, sess, sessionID)
}
