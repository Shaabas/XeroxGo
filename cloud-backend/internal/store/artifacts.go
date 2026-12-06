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

const (
	ArtifactKindOrderJobPDF        = "ORDER_JOB_PDF"
	ArtifactKindConversionSource   = "CONVERSION_SOURCE"
	ArtifactKindConversionResult   = "CONVERSION_RESULT"

	ArtifactStateStaging       = "STAGING"
	ArtifactStateAvailable     = "AVAILABLE"
	ArtifactStateDeletePending = "DELETE_PENDING"
	ArtifactStateDeleted       = "DELETED"
)

var (
	ErrArtifactConflict    = errors.New("artifact state conflict")
	ErrArtifactUnavailable = errors.New("artifact unavailable")
	ErrArtifactNotFound    = errors.New("artifact not found")
)

// DocumentArtifact represents durable ownership and lifecycle state for a stored object.
type DocumentArtifact struct {
	ObjectKey      string
	Kind           string
	OwnerID        string
	State          string
	SizeBytes      int64
	SHA256Checksum string
	OperationID    string
	LeaseExpiresAt time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	NextRetryAt    time.Time
}

// OrderRetentionInput captures authoritative transaction state for retention evaluation.
type OrderRetentionInput struct {
	Status                   contracts.JobStatus
	PinExpiresAtNS           int64
	HasActiveCheckoutSession bool
	HasVerifiedPayment       bool
	NowNS                    int64
}

// OrderRetentionDecision is the canonical retention verdict used by both download access
// checks and durable artifact cleanup.
type OrderRetentionDecision struct {
	Retain bool
	Reason string
}

// EvaluateOrderRetention implements the authoritative D2.1 transaction-bound retention policy.
// Unknown or ambiguous states fail closed (Retain=true).
func EvaluateOrderRetention(in OrderRetentionInput) OrderRetentionDecision {
	switch in.Status {
	case contracts.JobStatusCompleted, contracts.JobStatusFailedRefundable:
		return OrderRetentionDecision{Retain: false, Reason: "terminal_order_outcome"}
	case contracts.JobStatusPaidWaiting,
		contracts.JobStatusDispatched,
		contracts.JobStatusSpooling,
		contracts.JobStatusPrinting,
		contracts.JobStatusPausedError:
		return OrderRetentionDecision{Retain: true, Reason: "paid_or_active_execution"}
	case contracts.JobStatusPendingPayment:
		if in.HasVerifiedPayment {
			return OrderRetentionDecision{Retain: true, Reason: "verified_payment_exists"}
		}
		if in.HasActiveCheckoutSession {
			return OrderRetentionDecision{Retain: true, Reason: "active_checkout_session"}
		}
		if in.PinExpiresAtNS <= 0 {
			return OrderRetentionDecision{Retain: true, Reason: "ambiguous_missing_pin_expiry"}
		}
		if in.NowNS < in.PinExpiresAtNS {
			return OrderRetentionDecision{Retain: true, Reason: "valid_unpaid_pin"}
		}
		return OrderRetentionDecision{Retain: false, Reason: "expired_unpaid_pin_no_active_checkout"}
	default:
		return OrderRetentionDecision{Retain: true, Reason: "unknown_or_ambiguous_state"}
	}
}

func (s *Store) StageArtifact(ctx context.Context, a DocumentArtifact) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if ctx == nil {
		return errors.New("context is nil")
	}
	if strings.TrimSpace(a.ObjectKey) == "" || strings.TrimSpace(a.OwnerID) == "" || strings.TrimSpace(a.OperationID) == "" {
		return errors.New("object_key, owner_id, and operation_id are required")
	}
	nowNS := time.Now().UTC().UnixNano()
	leaseNS := int64(0)
	if !a.LeaseExpiresAt.IsZero() {
		leaseNS = a.LeaseExpiresAt.UTC().UnixNano()
	}

	q := s.rebind(`
INSERT INTO document_artifacts (
	object_key, kind, owner_id, state, size_bytes, sha256_checksum,
	operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0);
`)
	_, err := s.db.ExecContext(ctx, q,
		a.ObjectKey, a.Kind, a.OwnerID, ArtifactStateStaging,
		a.SizeBytes, a.SHA256Checksum, a.OperationID, leaseNS, nowNS, nowNS,
	)
	if err != nil {
		return fmt.Errorf("stage artifact %q: %w", a.ObjectKey, err)
	}
	return nil
}

func (s *Store) GetArtifact(ctx context.Context, objectKey string) (*DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	q := s.rebind(`
SELECT object_key, kind, owner_id, state, size_bytes, sha256_checksum,
       operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
FROM document_artifacts
WHERE object_key = ?;
`)
	var a DocumentArtifact
	var leaseNS, createdNS, updatedNS, retryNS int64
	err := s.db.QueryRowContext(ctx, q, objectKey).Scan(
		&a.ObjectKey, &a.Kind, &a.OwnerID, &a.State, &a.SizeBytes, &a.SHA256Checksum,
		&a.OperationID, &leaseNS, &createdNS, &updatedNS, &retryNS,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get artifact %q: %w", objectKey, err)
	}
	if leaseNS > 0 {
		a.LeaseExpiresAt = time.Unix(0, leaseNS).UTC()
	}
	a.CreatedAt = time.Unix(0, createdNS).UTC()
	a.UpdatedAt = time.Unix(0, updatedNS).UTC()
	if retryNS > 0 {
		a.NextRetryAt = time.Unix(0, retryNS).UTC()
	}
	return &a, nil
}

// CreateOrderWithArtifacts atomically publishes all staged ORDER_JOB_PDF artifacts for the order
// and creates the order, order_documents, and pin_reservations in a single transaction.
// If any staged artifact has been fenced/expired or lost ownership, the transaction fails closed.
func (s *Store) CreateOrderWithArtifacts(ctx context.Context, order Order, availableStock int, operationID string, objectKeysByJobID map[string]string) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if ctx == nil {
		return errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(operationID) == "" {
		return errors.New("operationID is required")
	}

	return s.createOrderWithHook(ctx, order, availableStock, func(ctx context.Context, tx *sql.Tx, ord Order) error {
		if len(ord.Documents) == 0 {
			return errors.New("order must have at least one document")
		}
		nowNS := time.Now().UTC().UnixNano()
		for _, doc := range ord.Documents {
			key := strings.TrimSpace(objectKeysByJobID[doc.JobID])
			if key == "" {
				return fmt.Errorf("missing staged object key for job %q", doc.JobID)
			}
			res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, lease_expires_at_ns = 0
WHERE object_key = ?
  AND owner_id = ?
  AND kind = ?
  AND state = ?
  AND operation_id = ?
  AND (lease_expires_at_ns = 0 OR lease_expires_at_ns > ?);
`), ArtifactStateAvailable, nowNS, key, ord.OrderID, ArtifactKindOrderJobPDF, ArtifactStateStaging, operationID, nowNS)
			if err != nil {
				return fmt.Errorf("publish artifact %q: %w", key, err)
			}
			rows, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("publish artifact %q rows: %w", key, err)
			}
			if rows != 1 {
				return fmt.Errorf("%w: staged artifact %q for job %q is missing, expired, or fenced", ErrArtifactConflict, key, doc.JobID)
			}
		}
		return nil
	})
}

// requireOrderArtifactsAvailableTx ensures that if the order has durable artifacts registered,
// all of them remain AVAILABLE (none DELETE_PENDING, DELETED, or STAGING).
func (s *Store) requireOrderArtifactsAvailableTx(ctx context.Context, q queryable, orderID string) error {
	rows, err := q.QueryContext(ctx, s.rebind(`
SELECT state FROM document_artifacts
WHERE owner_id = ? AND kind = ?;
`), orderID, ArtifactKindOrderJobPDF)
	if err != nil {
		return fmt.Errorf("check order artifacts: %w", err)
	}
	defer rows.Close()

	total := 0
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return fmt.Errorf("scan order artifact state: %w", err)
		}
		total++
		if st != ArtifactStateAvailable {
			return fmt.Errorf("%w: order %s has artifact in state %s", ErrArtifactUnavailable, orderID, st)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate order artifacts: %w", err)
	}
	return nil
}

func (s *Store) readOrderRetentionInputTx(ctx context.Context, q queryable, orderID string, nowNS int64) (*OrderRetentionInput, error) {
	var statusStr string
	var pinExpiresNS int64
	err := q.QueryRowContext(ctx, s.rebind(`
SELECT status, pin_expires_at_ns
FROM orders
WHERE order_id = ?;
`), orderID).Scan(&statusStr, &pinExpiresNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrOrderNotFound
		}
		return nil, fmt.Errorf("query order retention state: %w", err)
	}

	var activeSessCount int
	if err := q.QueryRowContext(ctx, s.rebind(`
SELECT COUNT(1)
FROM kiosk_sessions
WHERE order_id = ? AND status = 'PAYMENT_PENDING' AND expires_at_ns > ?;
`), orderID, nowNS).Scan(&activeSessCount); err != nil {
		return nil, fmt.Errorf("query active checkout session: %w", err)
	}

	var paidCount int
	if err := q.QueryRowContext(ctx, s.rebind(`
SELECT COUNT(1)
FROM payments
WHERE order_id = ? AND UPPER(status) IN ('CAPTURED', 'PAID', 'SUCCEEDED', 'SUCCESS', 'AUTHORIZED');
`), orderID).Scan(&paidCount); err != nil {
		return nil, fmt.Errorf("query verified payments: %w", err)
	}

	return &OrderRetentionInput{
		Status:                   contracts.JobStatus(statusStr),
		PinExpiresAtNS:           pinExpiresNS,
		HasActiveCheckoutSession: activeSessCount > 0,
		HasVerifiedPayment:       paidCount > 0,
		NowNS:                    nowNS,
	}, nil
}

// AuthorizeOrderArtifactDeletion acquires the order advisory lock (22616), re-reads authoritative
// order/session/payment state, evaluates the canonical retention predicate, and if deletion is
// authorized, transitions all non-deleted ORDER_JOB_PDF artifacts for orderID to DELETE_PENDING.
func (s *Store) AuthorizeOrderArtifactDeletion(ctx context.Context, orderID string, now time.Time) ([]DocumentArtifact, OrderRetentionDecision, error) {
	if s == nil || s.db == nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "store_uninitialized"}, errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "tx_begin_error"}, err
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22616, hashtext($1));", orderID); err != nil {
			return nil, OrderRetentionDecision{Retain: true, Reason: "lock_error"}, err
		}
	}

	in, err := s.readOrderRetentionInputTx(ctx, tx, orderID, nowNS)
	if err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "read_error"}, err
	}

	decision := EvaluateOrderRetention(*in)
	if decision.Retain {
		_ = tx.Rollback()
		return nil, decision, nil
	}

	// Mark all non-deleted ORDER_JOB_PDF artifacts for this order as DELETE_PENDING atomically.
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE owner_id = ? AND kind = ? AND state IN (?, ?);
`), ArtifactStateDeletePending, nowNS, nowNS, orderID, ArtifactKindOrderJobPDF, ArtifactStateAvailable, ArtifactStateStaging); err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "update_error"}, err
	}

	rows, err := tx.QueryContext(ctx, s.rebind(`
SELECT object_key, kind, owner_id, state, size_bytes, sha256_checksum,
       operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
FROM document_artifacts
WHERE owner_id = ? AND kind = ? AND state = ?;
`), orderID, ArtifactKindOrderJobPDF, ArtifactStateDeletePending)
	if err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "select_error"}, err
	}
	defer rows.Close()

	var pending []DocumentArtifact
	for rows.Next() {
		var a DocumentArtifact
		var leaseNS, createdNS, updatedNS, retryNS int64
		if err := rows.Scan(&a.ObjectKey, &a.Kind, &a.OwnerID, &a.State, &a.SizeBytes, &a.SHA256Checksum,
			&a.OperationID, &leaseNS, &createdNS, &updatedNS, &retryNS); err != nil {
			return nil, OrderRetentionDecision{Retain: true, Reason: "scan_error"}, err
		}
		if leaseNS > 0 {
			a.LeaseExpiresAt = time.Unix(0, leaseNS).UTC()
		}
		a.CreatedAt = time.Unix(0, createdNS).UTC()
		a.UpdatedAt = time.Unix(0, updatedNS).UTC()
		if retryNS > 0 {
			a.NextRetryAt = time.Unix(0, retryNS).UTC()
		}
		pending = append(pending, a)
	}
	if err := rows.Err(); err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "rows_error"}, err
	}

	if err := tx.Commit(); err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "commit_error"}, err
	}
	return pending, decision, nil
}

// CheckOrderJobDownloadAuthorized verifies both canonical retention eligibility and that the
// specific job artifact is AVAILABLE. Denies access immediately when retention ends.
func (s *Store) CheckOrderJobDownloadAuthorized(ctx context.Context, orderID, jobID string, objectKey string, now time.Time) (*DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()
	in, err := s.readOrderRetentionInputTx(ctx, s.db, orderID, nowNS)
	if err != nil {
		return nil, err
	}
	decision := EvaluateOrderRetention(*in)
	if !decision.Retain {
		return nil, fmt.Errorf("%w: retention ended (%s)", ErrArtifactUnavailable, decision.Reason)
	}

	art, err := s.GetArtifact(ctx, objectKey)
	if err != nil {
		return nil, err
	}
	if art == nil {
		return nil, ErrArtifactNotFound
	}
	if art.OwnerID != orderID || art.Kind != ArtifactKindOrderJobPDF || art.State != ArtifactStateAvailable {
		return nil, fmt.Errorf("%w: artifact state is %s", ErrArtifactUnavailable, art.State)
	}
	return art, nil
}

// ListCandidateOrdersForArtifactCleanup finds orders that still have non-deleted ORDER_JOB_PDF
// artifacts and appear eligible for cleanup; authoritative verification occurs under lock.
func (s *Store) ListCandidateOrdersForArtifactCleanup(ctx context.Context, now time.Time, limit int) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	nowNS := now.UTC().UnixNano()
	q := s.rebind(`
SELECT DISTINCT o.order_id
FROM orders o
JOIN document_artifacts da ON da.owner_id = o.order_id AND da.kind = ?
WHERE da.state IN (?, ?)
  AND (
    o.status IN (?, ?)
    OR (o.status = ? AND o.pin_expires_at_ns > 0 AND o.pin_expires_at_ns <= ?)
  )
LIMIT ?;
`)
	rows, err := s.db.QueryContext(ctx, q,
		ArtifactKindOrderJobPDF,
		ArtifactStateAvailable, ArtifactStateStaging,
		string(contracts.JobStatusCompleted), string(contracts.JobStatusFailedRefundable),
		string(contracts.JobStatusPendingPayment), nowNS,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list candidate orders for cleanup: %w", err)
	}
	defer rows.Close()

	var orderIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		orderIDs = append(orderIDs, id)
	}
	return orderIDs, rows.Err()
}

// ListArtifactsDueForDeletion returns DELETE_PENDING artifacts whose next_retry_at_ns <= now.
func (s *Store) ListArtifactsDueForDeletion(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	nowNS := now.UTC().UnixNano()
	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT object_key, kind, owner_id, state, size_bytes, sha256_checksum,
       operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
FROM document_artifacts
WHERE state = ? AND next_retry_at_ns <= ?
ORDER BY next_retry_at_ns ASC
LIMIT ?;
`), ArtifactStateDeletePending, nowNS, limit)
	if err != nil {
		return nil, fmt.Errorf("list artifacts due for deletion: %w", err)
	}
	defer rows.Close()
	return scanArtifacts(rows)
}

// ListExpiredStagingArtifacts returns STAGING artifacts whose staging lease has expired.
func (s *Store) ListExpiredStagingArtifacts(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	nowNS := now.UTC().UnixNano()
	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT object_key, kind, owner_id, state, size_bytes, sha256_checksum,
       operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
FROM document_artifacts
WHERE state = ? AND lease_expires_at_ns > 0 AND lease_expires_at_ns <= ?
ORDER BY lease_expires_at_ns ASC
LIMIT ?;
`), ArtifactStateStaging, nowNS, limit)
	if err != nil {
		return nil, fmt.Errorf("list expired staging artifacts: %w", err)
	}
	defer rows.Close()
	return scanArtifacts(rows)
}

// FenceExpiredStagingToDeletePending atomically fences an expired STAGING artifact by
// transitioning it to DELETE_PENDING only if operation_id matches and lease is expired.
func (s *Store) FenceExpiredStagingToDeletePending(ctx context.Context, objectKey, expectedOpID string, now time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()
	res, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE object_key = ?
  AND state = ?
  AND operation_id = ?
  AND lease_expires_at_ns > 0
  AND lease_expires_at_ns <= ?;
`), ArtifactStateDeletePending, nowNS, nowNS, objectKey, ArtifactStateStaging, expectedOpID, nowNS)
	if err != nil {
		return false, fmt.Errorf("fence expired staging %q: %w", objectKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// AbortStagingToDeletePending transitions a STAGING artifact owned by expectedOpID to DELETE_PENDING
// immediately when the owning operation aborts before commit.
func (s *Store) AbortStagingToDeletePending(ctx context.Context, objectKey, expectedOpID string, now time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()
	res, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE object_key = ?
  AND state = ?
  AND operation_id = ?;
`), ArtifactStateDeletePending, nowNS, nowNS, objectKey, ArtifactStateStaging, expectedOpID)
	if err != nil {
		return false, fmt.Errorf("abort staging %q: %w", objectKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// MarkArtifactDeleted transitions a DELETE_PENDING artifact to DELETED.
func (s *Store) MarkArtifactDeleted(ctx context.Context, objectKey string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = 0
WHERE object_key = ? AND state = ?;
`), ArtifactStateDeleted, nowNS, objectKey, ArtifactStateDeletePending)
	if err != nil {
		return fmt.Errorf("mark artifact deleted %q: %w", objectKey, err)
	}
	return nil
}

// ScheduleArtifactDeletionRetry records a bounded next_retry_at_ns for a DELETE_PENDING artifact.
func (s *Store) ScheduleArtifactDeletionRetry(ctx context.Context, objectKey string, nextRetryAt, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	nowNS := now.UTC().UnixNano()
	retryNS := nextRetryAt.UTC().UnixNano()
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET updated_at_ns = ?, next_retry_at_ns = ?
WHERE object_key = ? AND state = ?;
`), nowNS, retryNS, objectKey, ArtifactStateDeletePending)
	if err != nil {
		return fmt.Errorf("schedule deletion retry %q: %w", objectKey, err)
	}
	return nil
}

func scanArtifacts(rows *sql.Rows) ([]DocumentArtifact, error) {
	var out []DocumentArtifact
	for rows.Next() {
		var a DocumentArtifact
		var leaseNS, createdNS, updatedNS, retryNS int64
		if err := rows.Scan(&a.ObjectKey, &a.Kind, &a.OwnerID, &a.State, &a.SizeBytes, &a.SHA256Checksum,
			&a.OperationID, &leaseNS, &createdNS, &updatedNS, &retryNS); err != nil {
			return nil, err
		}
		if leaseNS > 0 {
			a.LeaseExpiresAt = time.Unix(0, leaseNS).UTC()
		}
		a.CreatedAt = time.Unix(0, createdNS).UTC()
		a.UpdatedAt = time.Unix(0, updatedNS).UTC()
		if retryNS > 0 {
			a.NextRetryAt = time.Unix(0, retryNS).UTC()
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
