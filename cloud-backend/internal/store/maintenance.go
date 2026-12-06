package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"xeroxgo/pkg/contracts"
)

// KioskMaintenance represents the durable per-kiosk preventative maintenance state.
type KioskMaintenance struct {
	KioskID           string
	SessionID         string
	State             string
	OpID              string
	StartedBy         string
	StartInventorySeq uint64
	LastCalibratedSeq uint64
	LastError         string
	StartedAtNS       int64
	UpdatedAtNS       int64
}

// KioskWithMaintenance pairs a registered kiosk with its durable maintenance state.
type KioskWithMaintenance struct {
	Kiosk       Kiosk
	Maintenance KioskMaintenance
}

var (
	ErrMaintenanceBlocked  = errors.New("kiosk has blocking paid or in-progress work")
	ErrMaintenanceConflict = errors.New("maintenance state conflict")
)

func (s *Store) beginKioskMaintenanceTx(ctx context.Context, kioskID string) (*sql.Tx, func(), error) {
	if s == nil || s.db == nil {
		return nil, nil, errors.New("store is not open")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin maintenance tx: %w", err)
	}
	cleanup := func() { _ = tx.Rollback() }
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22615, hashtext($1));", kioskID); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("acquire kiosk maintenance advisory lock: %w", err)
		}
	}
	return tx, cleanup, nil
}

func scanKioskMaintenanceRow(scanner interface{ Scan(...any) error }, kioskID string) (*KioskMaintenance, error) {
	var m KioskMaintenance
	var startSeq, calSeq int64
	err := scanner.Scan(
		&m.KioskID, &m.SessionID, &m.State, &m.OpID, &m.StartedBy,
		&startSeq, &calSeq, &m.LastError, &m.StartedAtNS, &m.UpdatedAtNS,
	)
	if err == sql.ErrNoRows {
		return &KioskMaintenance{KioskID: kioskID, State: contracts.MaintenanceNone}, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.State) == "" {
		m.State = contracts.MaintenanceNone
	}
	if startSeq > 0 {
		m.StartInventorySeq = uint64(startSeq)
	}
	if calSeq > 0 {
		m.LastCalibratedSeq = uint64(calSeq)
	}
	return &m, nil
}

func (s *Store) getKioskMaintenanceTx(ctx context.Context, tx *sql.Tx, kioskID string) (*KioskMaintenance, error) {
	q := s.rebind(`
		SELECT kiosk_id, session_id, state, op_id, started_by,
		       start_inventory_seq, last_calibrated_seq, last_error, started_at_ns, updated_at_ns
		FROM kiosk_maintenance
		WHERE kiosk_id = ?` + s.staffRowLockSuffix() + `;`)
	return scanKioskMaintenanceRow(tx.QueryRowContext(ctx, q, kioskID), kioskID)
}

// requireNoActiveMaintenanceTx enforces durable maintenance blocking inside any
// reservation, session creation, payment capture, paid release, or dispatch transaction.
// It fails closed on any non-NONE maintenance state or DB read error.
func (s *Store) requireNoActiveMaintenanceTx(ctx context.Context, tx *sql.Tx, kioskID string) error {
	kioskID = strings.TrimSpace(kioskID)
	if kioskID == "" {
		return nil
	}
	var state string
	err := tx.QueryRowContext(ctx, s.rebind(`
		SELECT state FROM kiosk_maintenance WHERE kiosk_id = ?`+s.staffRowLockSuffix()+`;`), kioskID).Scan(&state)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify durable maintenance state: %w", err)
	}
	state = strings.TrimSpace(state)
	if state != "" && state != contracts.MaintenanceNone {
		return fmt.Errorf("%w: kiosk is in preventative maintenance (%s)", ErrMaintenanceConflict, state)
	}
	return nil
}

// GetKioskMaintenance returns the durable maintenance state for a kiosk.
func (s *Store) GetKioskMaintenance(ctx context.Context, kioskID string) (*KioskMaintenance, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is not open")
	}
	kioskID = strings.TrimSpace(kioskID)
	if kioskID == "" {
		return nil, errors.New("kiosk_id cannot be empty")
	}
	q := s.rebind(`
		SELECT kiosk_id, session_id, state, op_id, started_by,
		       start_inventory_seq, last_calibrated_seq, last_error, started_at_ns, updated_at_ns
		FROM kiosk_maintenance
		WHERE kiosk_id = ?;`)
	return scanKioskMaintenanceRow(s.db.QueryRowContext(ctx, q, kioskID), kioskID)
}

// IsStaffAuthorizedForKiosk verifies that kiosk exists, is enabled, and the staff user
// (ADMIN or assigned ATTENDANT) is authorized to operate on it.
func (s *Store) IsStaffAuthorizedForKiosk(ctx context.Context, user *StaffUser, kioskID string) (*Kiosk, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, errors.New("store is not open")
	}
	if user == nil || !user.Enabled {
		return nil, false, nil
	}
	kioskID = strings.TrimSpace(kioskID)
	if kioskID == "" {
		return nil, false, nil
	}
	var k Kiosk
	var enabledInt int
	err := s.db.QueryRowContext(ctx, s.rebind(`
		SELECT kiosk_id, display_name, location, enabled, created_at_ns, updated_at_ns
		FROM kiosks WHERE kiosk_id = ?;`), kioskID).Scan(
		&k.KioskID, &k.DisplayName, &k.Location, &enabledInt, &k.CreatedAtNs, &k.UpdatedAtNs,
	)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("query kiosk %s: %w", kioskID, err)
	}
	k.Enabled = enabledInt == 1
	if !k.Enabled {
		return &k, false, nil
	}
	if user.Role == StaffRoleAdmin {
		return &k, true, nil
	}
	if user.Role != StaffRoleAttendant {
		return &k, false, nil
	}
	var assigned int
	err = s.db.QueryRowContext(ctx, s.rebind(`
		SELECT COUNT(1) FROM attendant_kiosks WHERE username = ? AND kiosk_id = ?;`),
		user.Username, kioskID,
	).Scan(&assigned)
	if err != nil {
		return &k, false, fmt.Errorf("check attendant assignment: %w", err)
	}
	return &k, assigned > 0, nil
}

// ListAuthorizedKiosksWithMaintenance returns all enabled kiosks visible to the staff user
// (all enabled kiosks for ADMIN; assigned enabled kiosks for ATTENDANT) with their maintenance state.
func (s *Store) ListAuthorizedKiosksWithMaintenance(ctx context.Context, user *StaffUser) ([]KioskWithMaintenance, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is not open")
	}
	if user == nil || !user.Enabled {
		return nil, nil
	}

	var rows *sql.Rows
	var err error
	if user.Role == StaffRoleAdmin {
		rows, err = s.db.QueryContext(ctx, `
			SELECT k.kiosk_id, k.display_name, k.location, k.enabled, k.created_at_ns, k.updated_at_ns,
			       COALESCE(m.session_id, ''), COALESCE(m.state, 'NONE'), COALESCE(m.op_id, ''),
			       COALESCE(m.started_by, ''), COALESCE(m.start_inventory_seq, 0),
			       COALESCE(m.last_calibrated_seq, 0), COALESCE(m.last_error, ''),
			       COALESCE(m.started_at_ns, 0), COALESCE(m.updated_at_ns, 0)
			FROM kiosks k
			LEFT JOIN kiosk_maintenance m ON m.kiosk_id = k.kiosk_id
			WHERE k.enabled = 1
			ORDER BY k.kiosk_id ASC;`)
	} else if user.Role == StaffRoleAttendant {
		rows, err = s.db.QueryContext(ctx, s.rebind(`
			SELECT k.kiosk_id, k.display_name, k.location, k.enabled, k.created_at_ns, k.updated_at_ns,
			       COALESCE(m.session_id, ''), COALESCE(m.state, 'NONE'), COALESCE(m.op_id, ''),
			       COALESCE(m.started_by, ''), COALESCE(m.start_inventory_seq, 0),
			       COALESCE(m.last_calibrated_seq, 0), COALESCE(m.last_error, ''),
			       COALESCE(m.started_at_ns, 0), COALESCE(m.updated_at_ns, 0)
			FROM kiosks k
			JOIN attendant_kiosks ak ON ak.kiosk_id = k.kiosk_id
			LEFT JOIN kiosk_maintenance m ON m.kiosk_id = k.kiosk_id
			WHERE ak.username = ? AND k.enabled = 1
			ORDER BY k.kiosk_id ASC;`), user.Username)
	} else {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list authorized kiosks: %w", err)
	}
	defer rows.Close()

	var result []KioskWithMaintenance
	for rows.Next() {
		var item KioskWithMaintenance
		var enabledInt int
		var startSeq, calSeq int64
		if err := rows.Scan(
			&item.Kiosk.KioskID, &item.Kiosk.DisplayName, &item.Kiosk.Location, &enabledInt,
			&item.Kiosk.CreatedAtNs, &item.Kiosk.UpdatedAtNs,
			&item.Maintenance.SessionID, &item.Maintenance.State, &item.Maintenance.OpID,
			&item.Maintenance.StartedBy, &startSeq, &calSeq, &item.Maintenance.LastError,
			&item.Maintenance.StartedAtNS, &item.Maintenance.UpdatedAtNS,
		); err != nil {
			return nil, fmt.Errorf("scan authorized kiosk: %w", err)
		}
		item.Kiosk.Enabled = enabledInt == 1
		item.Maintenance.KioskID = item.Kiosk.KioskID
		if item.Maintenance.State == "" {
			item.Maintenance.State = contracts.MaintenanceNone
		}
		if startSeq > 0 {
			item.Maintenance.StartInventorySeq = uint64(startSeq)
		}
		if calSeq > 0 {
			item.Maintenance.LastCalibratedSeq = uint64(calSeq)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate authorized kiosks: %w", err)
	}
	return result, nil
}

func (s *Store) checkPaidOrActiveWorkTx(ctx context.Context, tx *sql.Tx, kioskID string) (string, error) {
	var blockingStatus string
	err := tx.QueryRowContext(ctx, s.rebind(`
		SELECT status FROM orders
		WHERE kiosk_id = ?
		  AND status IN ('PAID_WAITING', 'DISPATCHED', 'SPOOLING', 'PRINTING', 'PAUSED_ERROR')
		LIMIT 1;`), kioskID).Scan(&blockingStatus)
	if err != nil && err != sql.ErrNoRows {
		return "", fmt.Errorf("query blocking orders: %w", err)
	}
	if blockingStatus != "" {
		return fmt.Sprintf("kiosk has outstanding %s order work", blockingStatus), nil
	}
	return "", nil
}

// HasBlockingWorkForMaintenance checks whether any paid/in-progress orders or active unpaid
// PAYMENT_PENDING sessions exist for the kiosk.
func (s *Store) HasBlockingWorkForMaintenance(ctx context.Context, kioskID string) (blockingReason string, activeUnpaid int, err error) {
	if s == nil || s.db == nil {
		return "", 0, errors.New("store is not open")
	}
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return "", 0, err
	}
	defer cleanup()

	reason, err := s.checkPaidOrActiveWorkTx(ctx, tx, kioskID)
	if err != nil {
		return "", 0, err
	}
	if reason != "" {
		return reason, 0, nil
	}
	if err := tx.QueryRowContext(ctx, s.rebind(`
		SELECT COUNT(1) FROM kiosk_sessions WHERE kiosk_id = ? AND status = 'PAYMENT_PENDING';`), kioskID).Scan(&activeUnpaid); err != nil {
		return "", 0, fmt.Errorf("query active unpaid sessions: %w", err)
	}
	return "", activeUnpaid, nil
}

func (s *Store) upsertMaintenanceTx(ctx context.Context, tx *sql.Tx, m KioskMaintenance) error {
	q := s.rebind(`
		INSERT INTO kiosk_maintenance (
			kiosk_id, session_id, state, op_id, started_by,
			start_inventory_seq, last_calibrated_seq, last_error, started_at_ns, updated_at_ns
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (kiosk_id) DO UPDATE SET
			session_id = excluded.session_id,
			state = excluded.state,
			op_id = excluded.op_id,
			started_by = excluded.started_by,
			start_inventory_seq = excluded.start_inventory_seq,
			last_calibrated_seq = excluded.last_calibrated_seq,
			last_error = excluded.last_error,
			started_at_ns = excluded.started_at_ns,
			updated_at_ns = excluded.updated_at_ns;`)
	_, err := tx.ExecContext(ctx, q,
		m.KioskID, m.SessionID, m.State, m.OpID, m.StartedBy,
		int64(m.StartInventorySeq), int64(m.LastCalibratedSeq), m.LastError,
		m.StartedAtNS, m.UpdatedAtNS,
	)
	return err
}

// BeginMaintenanceStart atomically verifies no paid/in-progress orders exist and persists
// the maintenance admission block (STARTING) BEFORE transmitting maintenance_start to the Pi.
func (s *Store) BeginMaintenanceStart(ctx context.Context, kioskID, sessionID, opID, startedBy string, startSeq uint64) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if reason, err := s.checkPaidOrActiveWorkTx(ctx, tx, kioskID); err != nil {
		return nil, err
	} else if reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrMaintenanceBlocked, reason)
	}

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	nowNS := time.Now().UTC().UnixNano()
	switch cur.State {
	case contracts.MaintenanceNone:
		cur = &KioskMaintenance{
			KioskID:           kioskID,
			SessionID:         sessionID,
			State:             contracts.MaintenanceStarting,
			OpID:              opID,
			StartedBy:         startedBy,
			StartInventorySeq: startSeq,
			StartedAtNS:       nowNS,
			UpdatedAtNS:       nowNS,
		}
	case contracts.MaintenanceStarting, contracts.MaintenanceStartUncertain:
		// Retry/reconcile under existing session_id if present.
		if cur.SessionID == "" {
			cur.SessionID = sessionID
		}
		cur.State = contracts.MaintenanceStarting
		cur.OpID = opID
		cur.LastError = ""
		cur.UpdatedAtNS = nowNS
	case contracts.MaintenanceActive:
		return nil, fmt.Errorf("%w: maintenance session %s is already ACTIVE", ErrMaintenanceConflict, cur.SessionID)
	case contracts.MaintenanceEnding, contracts.MaintenanceEndUncertain, contracts.MaintenanceReleasePending:
		return nil, fmt.Errorf("%w: maintenance end/release for session %s is unresolved", ErrMaintenanceConflict, cur.SessionID)
	default:
		return nil, fmt.Errorf("%w: unexpected maintenance state %q", ErrMaintenanceConflict, cur.State)
	}

	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("persist maintenance start: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit maintenance start: %w", err)
	}
	return cur, nil
}

// ConfirmMaintenanceActive transitions a STARTING or START_UNCERTAIN session to ACTIVE,
// requiring exact session_id and op_id correlation so late acks cannot overwrite newer operations.
func (s *Store) ConfirmMaintenanceActive(ctx context.Context, kioskID, sessionID, opID string, startSeq uint64) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	if cur.State == contracts.MaintenanceActive && cur.SessionID == sessionID {
		// Already confirmed ACTIVE for this exact session (e.g. via canonical health frame).
		return cur, nil
	}
	if cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) {
		return nil, fmt.Errorf("%w: operation/session mismatch (cur=%q/%q, ack=%q/%q)", ErrMaintenanceConflict, cur.SessionID, cur.OpID, sessionID, opID)
	}
	if cur.State != contracts.MaintenanceStarting && cur.State != contracts.MaintenanceStartUncertain {
		return nil, fmt.Errorf("%w: cannot confirm active from state %s", ErrMaintenanceConflict, cur.State)
	}
	cur.State = contracts.MaintenanceActive
	if startSeq > cur.StartInventorySeq {
		cur.StartInventorySeq = startSeq
	}
	cur.LastError = ""
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("confirm maintenance active: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit confirm maintenance active: %w", err)
	}
	return cur, nil
}

// AbortMaintenanceStart reverts a STARTING/START_UNCERTAIN session to NONE only after explicit Pi rejection
// for the matching session_id and op_id.
func (s *Store) AbortMaintenanceStart(ctx context.Context, kioskID, sessionID, opID, reason string) error {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return err
	}
	if cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) ||
		(cur.State != contracts.MaintenanceStarting && cur.State != contracts.MaintenanceStartUncertain) {
		return nil
	}
	cur.State = contracts.MaintenanceNone
	cur.SessionID = ""
	cur.OpID = ""
	cur.LastError = strings.TrimSpace(reason)
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return fmt.Errorf("abort maintenance start: %w", err)
	}
	return tx.Commit()
}

// MarkMaintenanceUncertain transitions an in-flight start/end from expectedSourceState to
// START_UNCERTAIN or END_UNCERTAIN only when state, session_id, and op_id all match.
// A delayed timeout can never regress an already-authorized or completed transition.
func (s *Store) MarkMaintenanceUncertain(ctx context.Context, kioskID, sessionID, opID, expectedSourceState, uncertainState, reason string) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	if cur.State != expectedSourceState || cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) {
		return cur, nil
	}
	cur.State = uncertainState
	cur.LastError = strings.TrimSpace(reason)
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("mark maintenance uncertain: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit mark maintenance uncertain: %w", err)
	}
	return cur, nil
}

// UpdateMaintenanceCalibratedSeq records a post-start calibrated inventory revision during active maintenance.
func (s *Store) UpdateMaintenanceCalibratedSeq(ctx context.Context, kioskID, sessionID string, calibratedSeq uint64) error {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return err
	}
	if cur.State != contracts.MaintenanceActive {
		return nil
	}
	if sessionID != "" && cur.SessionID != sessionID {
		return fmt.Errorf("%w: calibration session mismatch", ErrMaintenanceConflict)
	}
	if calibratedSeq > cur.LastCalibratedSeq {
		cur.LastCalibratedSeq = calibratedSeq
		cur.UpdatedAtNS = time.Now().UTC().UnixNano()
		if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
			return fmt.Errorf("update maintenance calibrated seq: %w", err)
		}
	}
	return tx.Commit()
}

// BeginMaintenanceEnd transitions an ACTIVE, ENDING, or END_UNCERTAIN session to ENDING
// before transmitting maintenance_end, requiring exact expectedSessionID correlation.
func (s *Store) BeginMaintenanceEnd(ctx context.Context, kioskID, expectedSessionID, opID string) (*KioskMaintenance, error) {
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if expectedSessionID == "" {
		return nil, fmt.Errorf("%w: maintenance session_id is required to end maintenance", ErrMaintenanceConflict)
	}
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	if cur.State != contracts.MaintenanceActive && cur.State != contracts.MaintenanceEndUncertain && cur.State != contracts.MaintenanceEnding {
		return nil, fmt.Errorf("%w: kiosk is not in an endable maintenance state (%s)", ErrMaintenanceConflict, cur.State)
	}
	if cur.SessionID != expectedSessionID {
		return nil, fmt.Errorf("%w: stale maintenance session %q != active %q", ErrMaintenanceConflict, expectedSessionID, cur.SessionID)
	}
	cur.State = contracts.MaintenanceEnding
	cur.OpID = opID
	cur.LastError = ""
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("begin maintenance end: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit begin maintenance end: %w", err)
	}
	return cur, nil
}

// AuthorizeMaintenanceRelease transitions an ENDING or END_UNCERTAIN session with matching
// sessionID and opID to durable RELEASE_PENDING, retaining session identity, opID, and final
// calibrated inventory revision without clearing the durable maintenance interlock.
func (s *Store) AuthorizeMaintenanceRelease(ctx context.Context, kioskID, sessionID, opID string, finalInvSeq uint64) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	if cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) {
		return nil, fmt.Errorf("%w: stale maintenance release auth session/op (%q/%q != %q/%q)", ErrMaintenanceConflict, sessionID, opID, cur.SessionID, cur.OpID)
	}
	if cur.State != contracts.MaintenanceEnding && cur.State != contracts.MaintenanceEndUncertain && cur.State != contracts.MaintenanceReleasePending {
		return nil, fmt.Errorf("%w: cannot authorize release from state %s", ErrMaintenanceConflict, cur.State)
	}
	if finalInvSeq == 0 || finalInvSeq <= cur.StartInventorySeq {
		return nil, fmt.Errorf("%w: maintenance release requires calibrated inventory seq (%d) > start seq (%d)", ErrMaintenanceBlocked, finalInvSeq, cur.StartInventorySeq)
	}
	if cur.State == contracts.MaintenanceReleasePending && finalInvSeq < cur.LastCalibratedSeq {
		return nil, fmt.Errorf("%w: stale release inventory seq %d < %d", ErrMaintenanceConflict, finalInvSeq, cur.LastCalibratedSeq)
	}
	cur.State = contracts.MaintenanceReleasePending
	if finalInvSeq > cur.LastCalibratedSeq {
		cur.LastCalibratedSeq = finalInvSeq
	}
	cur.LastError = ""
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("authorize maintenance release: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit authorize maintenance release: %w", err)
	}
	return cur, nil
}

// CompleteMaintenanceRelease transitions an already-authorized RELEASE_PENDING session
// (with matching sessionID, opID, and finalInvSeq >= LastCalibratedSeq > StartInventorySeq) to NONE.
// Returns (state, transitioned, err) where transitioned is false if already NONE (no-op).
func (s *Store) CompleteMaintenanceRelease(ctx context.Context, kioskID, sessionID, opID string, finalInvSeq uint64) (*KioskMaintenance, bool, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, false, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, false, err
	}
	if cur.State == contracts.MaintenanceNone {
		return cur, false, nil
	}
	if cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) {
		return nil, false, fmt.Errorf("%w: stale maintenance release session/op (%q/%q != %q/%q)", ErrMaintenanceConflict, sessionID, opID, cur.SessionID, cur.OpID)
	}
	if cur.State != contracts.MaintenanceReleasePending {
		return nil, false, fmt.Errorf("%w: maintenance release requires durable RELEASE_PENDING authorization, got %s", ErrMaintenanceConflict, cur.State)
	}
	if finalInvSeq == 0 || finalInvSeq <= cur.StartInventorySeq || finalInvSeq < cur.LastCalibratedSeq {
		return nil, false, fmt.Errorf("%w: maintenance release inventory seq (%d) invalid against start=%d calibrated=%d", ErrMaintenanceBlocked, finalInvSeq, cur.StartInventorySeq, cur.LastCalibratedSeq)
	}
	cur.State = contracts.MaintenanceNone
	cur.SessionID = ""
	cur.OpID = ""
	cur.StartedBy = ""
	cur.StartInventorySeq = 0
	cur.LastCalibratedSeq = 0
	cur.LastError = ""
	cur.StartedAtNS = 0
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, false, fmt.Errorf("complete maintenance release: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit complete maintenance release: %w", err)
	}
	return cur, true, nil
}

// RevertMaintenanceEndToActive restores ACTIVE when Pi explicitly rejects maintenance_end
// for the matching session_id and op_id.
func (s *Store) RevertMaintenanceEndToActive(ctx context.Context, kioskID, sessionID, opID, reason string) error {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return err
	}
	if cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) ||
		(cur.State != contracts.MaintenanceEnding && cur.State != contracts.MaintenanceEndUncertain) {
		return nil
	}
	cur.State = contracts.MaintenanceActive
	cur.OpID = ""
	cur.LastError = strings.TrimSpace(reason)
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return fmt.Errorf("revert maintenance end: %w", err)
	}
	return tx.Commit()
}

// RevertMaintenanceReleaseToActive invalidates an authorized RELEASE_PENDING preparation and
// returns the session to ACTIVE when Pi calibration is invalidated before release commit.
func (s *Store) RevertMaintenanceReleaseToActive(ctx context.Context, kioskID, sessionID, opID, reason string) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	if cur.State != contracts.MaintenanceReleasePending || cur.SessionID != sessionID || (opID != "" && cur.OpID != opID) {
		return cur, nil
	}
	cur.State = contracts.MaintenanceActive
	cur.OpID = ""
	cur.LastCalibratedSeq = 0
	cur.LastError = strings.TrimSpace(reason)
	cur.UpdatedAtNS = time.Now().UTC().UnixNano()
	if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
		return nil, fmt.Errorf("revert maintenance release to active: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit revert maintenance release to active: %w", err)
	}
	return cur, nil
}

// ReconcileMaintenanceFromPi safely reconciles durable cloud maintenance state with authoritative
// Pi telemetry on reconnect without ever auto-releasing on uncorrelated NONE telemetry.
func (s *Store) ReconcileMaintenanceFromPi(ctx context.Context, kioskID, piState, piSessionID string, piInvSeq uint64, piCalibrated bool, piLastCompletedSess string, piLastCompletedInvSeq uint64) (*KioskMaintenance, error) {
	tx, cleanup, err := s.beginKioskMaintenanceTx(ctx, kioskID)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	cur, err := s.getKioskMaintenanceTx(ctx, tx, kioskID)
	if err != nil {
		return nil, err
	}
	piState = strings.TrimSpace(piState)
	if piState == "" {
		piState = contracts.MaintenanceNone
	}
	piSessionID = strings.TrimSpace(piSessionID)
	piLastCompletedSess = strings.TrimSpace(piLastCompletedSess)
	nowNS := time.Now().UTC().UnixNano()

	changed := false
	switch {
	case (cur.State == contracts.MaintenanceStarting || cur.State == contracts.MaintenanceStartUncertain) &&
		piState == contracts.MaintenanceActive && piSessionID == cur.SessionID && cur.SessionID != "":
		cur.State = contracts.MaintenanceActive
		if piInvSeq > cur.StartInventorySeq {
			cur.StartInventorySeq = piInvSeq
		}
		cur.OpID = ""
		cur.LastError = ""
		cur.UpdatedAtNS = nowNS
		changed = true

	case (cur.State == contracts.MaintenanceEnding || cur.State == contracts.MaintenanceEndUncertain) &&
		piState == contracts.MaintenanceReleasePending &&
		cur.SessionID != "" &&
		piSessionID == cur.SessionID &&
		piLastCompletedSess == cur.SessionID &&
		piLastCompletedInvSeq > cur.StartInventorySeq:
		// Pi entered RELEASE_PENDING; authorize cloud RELEASE_PENDING (do NOT transition directly to NONE).
		cur.State = contracts.MaintenanceReleasePending
		if piLastCompletedInvSeq > cur.LastCalibratedSeq {
			cur.LastCalibratedSeq = piLastCompletedInvSeq
		}
		cur.LastError = ""
		cur.UpdatedAtNS = nowNS
		changed = true

	case cur.State == contracts.MaintenanceReleasePending &&
		piState == contracts.MaintenanceNone &&
		cur.SessionID != "" &&
		piLastCompletedSess == cur.SessionID &&
		piLastCompletedInvSeq > cur.StartInventorySeq &&
		piLastCompletedInvSeq >= cur.LastCalibratedSeq:
		// Matching Pi NONE completion evidence finalizes an already-authorized RELEASE_PENDING operation.
		cur.State = contracts.MaintenanceNone
		cur.SessionID = ""
		cur.OpID = ""
		cur.StartedBy = ""
		cur.StartInventorySeq = 0
		cur.LastCalibratedSeq = 0
		cur.LastError = ""
		cur.StartedAtNS = 0
		cur.UpdatedAtNS = nowNS
		changed = true

	case cur.State == contracts.MaintenanceEndUncertain &&
		piState == contracts.MaintenanceActive && piSessionID == cur.SessionID && cur.SessionID != "":
		// EndMaintenance timed out/disconnected and Pi is still ACTIVE; restore ACTIVE so operator can retry.
		// (Do NOT revert while cur.State == ENDING; an in-flight EndMaintenance may just be racing older telemetry.)
		cur.State = contracts.MaintenanceActive
		cur.OpID = ""
		cur.LastCalibratedSeq = 0
		cur.LastError = ""
		cur.UpdatedAtNS = nowNS
		changed = true

	case cur.State == contracts.MaintenanceReleasePending &&
		piState == contracts.MaintenanceActive && piSessionID == cur.SessionID && cur.SessionID != "" &&
		!piCalibrated:
		// Pi calibration was invalidated during RELEASE_PENDING and reverted to ACTIVE;
		// invalidate prior release authorization so operator can recalibrate.
		cur.State = contracts.MaintenanceActive
		cur.OpID = ""
		cur.LastCalibratedSeq = 0
		cur.LastError = ""
		cur.UpdatedAtNS = nowNS
		changed = true

	case cur.State == contracts.MaintenanceNone && piState == contracts.MaintenanceActive && piSessionID != "":
		// Pi is still durably locked in maintenance; ensure cloud reflects ACTIVE.
		cur.State = contracts.MaintenanceActive
		cur.SessionID = piSessionID
		cur.StartInventorySeq = piInvSeq
		cur.StartedAtNS = nowNS
		cur.UpdatedAtNS = nowNS
		changed = true
	}

	if changed {
		if err := s.upsertMaintenanceTx(ctx, tx, *cur); err != nil {
			return nil, fmt.Errorf("reconcile maintenance from pi: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit reconcile maintenance from pi: %w", err)
	}
	return cur, nil
}
