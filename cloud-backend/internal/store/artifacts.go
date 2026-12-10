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
	ArtifactKindOrderJobPDF      = "ORDER_JOB_PDF"
	ArtifactKindConversionSource = "CONVERSION_SOURCE"
	ArtifactKindConversionResult = "CONVERSION_RESULT"
	ArtifactKindAdImage          = "AD_IMAGE"

	ArtifactStateStaging       = "STAGING"
	ArtifactStateAvailable     = "AVAILABLE"
	ArtifactStateDeletePending = "DELETE_PENDING"
	ArtifactStateDeleted       = "DELETED"
)

var (
	ErrArtifactConflict    = errors.New("artifact state conflict")
	ErrArtifactUnavailable = errors.New("artifact unavailable")
	ErrArtifactNotFound    = errors.New("artifact not found")
	ErrDownloadForbidden   = errors.New("download forbidden")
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

// PublishArtifact transitions a fenced STAGING artifact with a positive, unexpired staging lease
// to AVAILABLE after upload verification. Authoritative time is evaluated after acquiring the
// applicable database lock. If the exact same operation already committed AVAILABLE, it succeeds
// idempotently without disturbing the committed artifact.
func (s *Store) PublishArtifact(ctx context.Context, objectKey, kind, ownerID, expectedOpID string, sizeBytes int64, sha256Hex string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	objectKey = strings.TrimSpace(objectKey)
	kind = strings.TrimSpace(kind)
	ownerID = strings.TrimSpace(ownerID)
	expectedOpID = strings.TrimSpace(expectedOpID)
	sha256Hex = strings.TrimSpace(sha256Hex)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("publish artifact %q: begin tx: %w", objectKey, err)
	}
	defer func() { _ = tx.Rollback() }()

	if kind == ArtifactKindAdImage {
		unlock, lockErr := s.acquireAdLifecycleLock(ctx, tx)
		if lockErr != nil {
			return fmt.Errorf("publish artifact %q: %w", objectKey, lockErr)
		}
		defer unlock()
	} else if s.dialect == "postgres" {
		if _, lockErr := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22616, hashtext($1));", ownerID); lockErr != nil {
			return fmt.Errorf("publish artifact %q: acquire order lock: %w", objectKey, lockErr)
		}
	}

	if s.dialect == "postgres" {
		var lockedKey string
		if lockErr := tx.QueryRowContext(ctx, "SELECT object_key FROM document_artifacts WHERE object_key = $1 FOR UPDATE;", objectKey).Scan(&lockedKey); lockErr != nil && !errors.Is(lockErr, sql.ErrNoRows) {
			return fmt.Errorf("publish artifact %q: lock artifact row: %w", objectKey, lockErr)
		}
	}

	now = s.AuthoritativeNow()
	nowNS := now.UTC().UnixNano()
	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, size_bytes = ?, sha256_checksum = ?, lease_expires_at_ns = 0, updated_at_ns = ?
WHERE object_key = ?
  AND kind = ?
  AND owner_id = ?
  AND operation_id = ?
  AND state = ?
  AND lease_expires_at_ns > 0
  AND lease_expires_at_ns > ?;
`), ArtifactStateAvailable, sizeBytes, sha256Hex, nowNS,
		objectKey, kind, ownerID, expectedOpID, ArtifactStateStaging, nowNS)
	if err != nil {
		return fmt.Errorf("publish artifact %q: %w", objectKey, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("publish artifact %q rows: %w", objectKey, err)
	}
	if n == 0 {
		existing, gErr := s.getArtifactWithQueryer(ctx, tx, objectKey)
		if gErr == nil && existing != nil &&
			existing.State == ArtifactStateAvailable &&
			existing.Kind == kind &&
			existing.OwnerID == ownerID &&
			existing.OperationID == expectedOpID &&
			existing.SizeBytes == sizeBytes &&
			strings.EqualFold(existing.SHA256Checksum, sha256Hex) {
			if cErr := tx.Commit(); cErr != nil {
				return fmt.Errorf("publish artifact %q commit idempotent: %w", objectKey, cErr)
			}
			return nil
		}
		return ErrArtifactConflict
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("publish artifact %q commit: %w", objectKey, err)
	}
	return nil
}

func (s *Store) GetArtifact(ctx context.Context, objectKey string) (*DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	return s.getArtifactWithQueryer(ctx, s.db, objectKey)
}

func (s *Store) getArtifactWithQueryer(ctx context.Context, q queryable, objectKey string) (*DocumentArtifact, error) {
	sqlStmt := s.rebind(`
SELECT object_key, kind, owner_id, state, size_bytes, sha256_checksum,
       operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
FROM document_artifacts
WHERE object_key = ?;
`)
	var a DocumentArtifact
	var leaseNS, createdNS, updatedNS, retryNS int64
	err := q.QueryRowContext(ctx, sqlStmt, objectKey).Scan(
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
	return s.createOrderWithArtifacts(ctx, order, availableStock, operationID, objectKeysByJobID, nil, nil)
}

func (s *Store) createOrderWithArtifacts(ctx context.Context, order Order, availableStock int, operationID string, objectKeysByJobID map[string]string, beforeReserve func(context.Context, *sql.Tx, *Order) error, finalize func(context.Context, *sql.Tx, Order) error) error {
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

	return s.createOrderWithHook(ctx, order, availableStock, func(ctx context.Context, tx *sql.Tx, ord *Order) error {
		if len(ord.Documents) > 0 {
			docsCopy := make([]OrderDocument, len(ord.Documents))
			copy(docsCopy, ord.Documents)
			for i := range docsCopy {
				if strings.TrimSpace(docsCopy[i].ObjectKey) == "" && objectKeysByJobID != nil {
					docsCopy[i].ObjectKey = strings.TrimSpace(objectKeysByJobID[docsCopy[i].JobID])
				}
			}
			ord.Documents = docsCopy
		}
		if beforeReserve != nil {
			return beforeReserve(ctx, tx, ord)
		}
		return nil
	}, func(ctx context.Context, tx *sql.Tx, ord Order) error {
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
		if finalize != nil {
			return finalize(ctx, tx, ord)
		}
		return nil
	})
}

// requireOrderArtifactsAvailableTx ensures every order document has its exact canonical
// AVAILABLE artifact with valid size and checksum metadata.
func (s *Store) requireOrderArtifactsAvailableTx(ctx context.Context, q queryable, orderID string) error {
	docRows, err := q.QueryContext(ctx, s.rebind(`
SELECT job_id, object_key, sha256_checksum
FROM order_documents
WHERE order_id = ?;
`), orderID)
	if err != nil {
		return fmt.Errorf("check order documents for artifacts: %w", err)
	}
	expected := make(map[string]string)
	for docRows.Next() {
		var jobID, objKey, sha string
		if err := docRows.Scan(&jobID, &objKey, &sha); err != nil {
			_ = docRows.Close()
			return fmt.Errorf("scan order document for artifacts: %w", err)
		}
		objKey = strings.TrimSpace(objKey)
		if objKey == "" {
			_ = docRows.Close()
			return fmt.Errorf("%w: order %s document %s missing object_key", ErrArtifactUnavailable, orderID, jobID)
		}
		expected[objKey] = strings.TrimSpace(sha)
	}
	if err := docRows.Err(); err != nil {
		_ = docRows.Close()
		return fmt.Errorf("iterate order documents for artifacts: %w", err)
	}
	_ = docRows.Close()

	if len(expected) == 0 {
		return fmt.Errorf("%w: order %s has no documents", ErrArtifactUnavailable, orderID)
	}

	artRows, err := q.QueryContext(ctx, s.rebind(`
SELECT object_key, state, size_bytes, sha256_checksum
FROM document_artifacts
WHERE owner_id = ? AND kind = ?;
`), orderID, ArtifactKindOrderJobPDF)
	if err != nil {
		return fmt.Errorf("check order artifacts: %w", err)
	}
	defer artRows.Close()

	matched := 0
	for artRows.Next() {
		var key, st, artSHA string
		var sizeBytes int64
		if err := artRows.Scan(&key, &st, &sizeBytes, &artSHA); err != nil {
			return fmt.Errorf("scan order artifact state: %w", err)
		}
		docSHA, isExpected := expected[key]
		if !isExpected {
			continue
		}
		if st != ArtifactStateAvailable {
			return fmt.Errorf("%w: order %s artifact %s is in state %s", ErrArtifactUnavailable, orderID, key, st)
		}
		if sizeBytes <= 0 || sizeBytes > 50_000_000 {
			return fmt.Errorf("%w: order %s artifact %s has invalid size %d", ErrArtifactUnavailable, orderID, key, sizeBytes)
		}
		artSHA = strings.TrimSpace(artSHA)
		if artSHA == "" || (docSHA != "" && !strings.EqualFold(artSHA, docSHA)) {
			return fmt.Errorf("%w: order %s artifact %s checksum mismatch", ErrArtifactUnavailable, orderID, key)
		}
		matched++
	}
	if err := artRows.Err(); err != nil {
		return fmt.Errorf("iterate order artifacts: %w", err)
	}
	if matched != len(expected) {
		return fmt.Errorf("%w: order %s has %d/%d available artifacts", ErrArtifactUnavailable, orderID, matched, len(expected))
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
WHERE order_id = ? AND UPPER(status) IN ('CAPTURED', 'PAID');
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
	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()

	in, err := s.readOrderRetentionInputTx(ctx, tx, orderID, nowNS)
	if err != nil {
		return nil, OrderRetentionDecision{Retain: true, Reason: "read_error"}, err
	}

	decision := EvaluateOrderRetention(*in)
	if decision.Retain {
		_ = tx.Rollback()
		return nil, decision, nil
	}

	// Mark all non-deleted ORDER_JOB_PDF artifacts for this order as DELETE_PENDING atomically,
	// preserving any transferred original upload until its upload cleanup horizon has elapsed.
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE owner_id = ? AND kind = ? AND state IN (?, ?)
  AND NOT EXISTS (
    SELECT 1 FROM draft_upload_attempts a
    WHERE a.object_key = document_artifacts.object_key
      AND a.state = ?
      AND a.cleanup_horizon_at_ns > ?
  );
`), ArtifactStateDeletePending, nowNS, nowNS, orderID, ArtifactKindOrderJobPDF, ArtifactStateAvailable, ArtifactStateStaging, DraftAttemptStateTransferred, nowNS); err != nil {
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

// AuthorizeKioskJobDownload verifies kiosk, order, document, dispatch-intent ownership,
// verified payment, active execution status, D2.1 retention eligibility, and AVAILABLE artifact state
// against authoritative database state without holding database locks during storage transfers.
func (s *Store) AuthorizeKioskJobDownload(ctx context.Context, kioskID, orderID, jobID string, now time.Time) (*OrderDocument, *DocumentArtifact, error) {
	if s == nil || s.db == nil {
		return nil, nil, errors.New("store not initialized")
	}
	kioskID = strings.TrimSpace(kioskID)
	orderID = strings.TrimSpace(orderID)
	jobID = strings.TrimSpace(jobID)
	if kioskID == "" || orderID == "" || jobID == "" {
		return nil, nil, fmt.Errorf("%w: missing required download identifier", ErrDownloadForbidden)
	}

	var txOpts *sql.TxOptions
	if s.dialect == "postgres" {
		txOpts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	tx, err := s.db.BeginTx(ctx, txOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("authorize download: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var orderKioskID, orderStatusStr string
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT kiosk_id, status
FROM orders
WHERE order_id = ?;
`), orderID).Scan(&orderKioskID, &orderStatusStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrOrderNotFound
		}
		return nil, nil, fmt.Errorf("authorize download: query order: %w", err)
	}
	if orderKioskID != kioskID {
		return nil, nil, fmt.Errorf("%w: order %s does not belong to kiosk %s", ErrDownloadForbidden, orderID, kioskID)
	}
	switch contracts.JobStatus(orderStatusStr) {
	case contracts.JobStatusDispatched, contracts.JobStatusSpooling, contracts.JobStatusPrinting:
	default:
		return nil, nil, fmt.Errorf("%w: order status %s is not active execution", ErrDownloadForbidden, orderStatusStr)
	}

	doc, err := s.getOrderDocumentWithQueryer(ctx, tx, jobID)
	if err != nil {
		return nil, nil, fmt.Errorf("authorize download: query document: %w", err)
	}
	if doc == nil {
		return nil, nil, ErrArtifactNotFound
	}
	if doc.OrderID != orderID {
		return nil, nil, fmt.Errorf("%w: document %s does not belong to order %s", ErrDownloadForbidden, jobID, orderID)
	}
	switch doc.Status {
	case contracts.JobStatusPendingPayment, contracts.JobStatusPaidWaiting, contracts.JobStatusDispatched, contracts.JobStatusSpooling, contracts.JobStatusPrinting:
	default:
		return nil, nil, fmt.Errorf("%w: document status %s is not downloadable", ErrDownloadForbidden, doc.Status)
	}

	var intentOrderID, intentKioskID, intentSessionID, intentStatus string
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT order_id, kiosk_id, session_id, status
FROM dispatch_intents
WHERE job_id = ?;
`), jobID).Scan(&intentOrderID, &intentKioskID, &intentSessionID, &intentStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%w: no dispatch intent for job %s", ErrDownloadForbidden, jobID)
		}
		return nil, nil, fmt.Errorf("authorize download: query dispatch intent: %w", err)
	}
	if intentOrderID != orderID || intentKioskID != kioskID {
		return nil, nil, fmt.Errorf("%w: dispatch intent ownership mismatch", ErrDownloadForbidden)
	}
	switch intentStatus {
	case "PENDING", "SENT", "ACKNOWLEDGED":
	default:
		return nil, nil, fmt.Errorf("%w: dispatch intent status %s not authorized", ErrDownloadForbidden, intentStatus)
	}

	intentSessionID = strings.TrimSpace(intentSessionID)
	if intentSessionID == "" {
		return nil, nil, fmt.Errorf("%w: dispatch intent missing session_id", ErrDownloadForbidden)
	}

	var sessOrderID, sessKioskID, sessStatus string
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT order_id, kiosk_id, status
FROM kiosk_sessions
WHERE session_id = ?;
`), intentSessionID).Scan(&sessOrderID, &sessKioskID, &sessStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%w: dispatch session %s not found", ErrDownloadForbidden, intentSessionID)
		}
		return nil, nil, fmt.Errorf("authorize download: query dispatch session: %w", err)
	}
	if sessOrderID != orderID || sessKioskID != kioskID {
		return nil, nil, fmt.Errorf("%w: dispatch session ownership mismatch", ErrDownloadForbidden)
	}
	if sessStatus != string(KioskSessionCompleted) {
		return nil, nil, fmt.Errorf("%w: dispatch session status %s is not completed", ErrDownloadForbidden, sessStatus)
	}

	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()
	in, err := s.readOrderRetentionInputTx(ctx, tx, orderID, nowNS)
	if err != nil {
		return nil, nil, err
	}
	if !in.HasVerifiedPayment {
		return nil, nil, fmt.Errorf("%w: verified payment required", ErrDownloadForbidden)
	}
	decision := EvaluateOrderRetention(*in)
	if !decision.Retain {
		return nil, nil, fmt.Errorf("%w: retention ended (%s)", ErrArtifactUnavailable, decision.Reason)
	}

	objectKey := strings.TrimSpace(doc.ObjectKey)
	if objectKey == "" {
		return nil, nil, fmt.Errorf("%w: document %s missing artifact object key", ErrArtifactUnavailable, jobID)
	}
	art, err := s.getArtifactWithQueryer(ctx, tx, objectKey)
	if err != nil {
		return nil, nil, err
	}
	if art == nil {
		return nil, nil, ErrArtifactNotFound
	}
	if art.OwnerID != orderID || art.Kind != ArtifactKindOrderJobPDF || art.State != ArtifactStateAvailable || art.SizeBytes <= 0 || art.SizeBytes > 50_000_000 {
		return nil, nil, fmt.Errorf("%w: artifact state is %s", ErrArtifactUnavailable, art.State)
	}
	if strings.TrimSpace(art.SHA256Checksum) == "" || !strings.EqualFold(strings.TrimSpace(art.SHA256Checksum), strings.TrimSpace(doc.SHA256Checksum)) {
		return nil, nil, fmt.Errorf("%w: artifact checksum mismatch", ErrArtifactUnavailable)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("authorize download: commit snapshot: %w", err)
	}
	return doc, art, nil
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
  AND NOT EXISTS (
    SELECT 1 FROM draft_upload_attempts a
    WHERE a.object_key = da.object_key
      AND a.state = ?
      AND a.cleanup_horizon_at_ns > ?
  )
  AND (
    o.status IN (?, ?)
    OR (
      o.status = ?
      AND o.pin_expires_at_ns > 0
      AND o.pin_expires_at_ns <= ?
      AND NOT EXISTS (
        SELECT 1 FROM kiosk_sessions ks
        WHERE ks.order_id = o.order_id AND ks.status = 'PAYMENT_PENDING' AND ks.expires_at_ns > ?
      )
      AND NOT EXISTS (
        SELECT 1 FROM payments p
        WHERE p.order_id = o.order_id AND UPPER(p.status) IN ('CAPTURED', 'PAID')
      )
    )
  )
ORDER BY o.order_id ASC
LIMIT ?;
`)
	rows, err := s.db.QueryContext(ctx, q,
		ArtifactKindOrderJobPDF,
		ArtifactStateAvailable, ArtifactStateStaging,
		DraftAttemptStateTransferred, nowNS,
		string(contracts.JobStatusCompleted), string(contracts.JobStatusFailedRefundable),
		string(contracts.JobStatusPendingPayment), nowNS, nowNS,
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
	return s.listArtifactsDueForDeletionFiltered(ctx, "", now, limit)
}

// ListDocumentArtifactsDueForDeletion returns DELETE_PENDING document/conversion artifacts due for deletion.
func (s *Store) ListDocumentArtifactsDueForDeletion(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	return s.listArtifactsDueForDeletionFiltered(ctx, " AND kind IN ('ORDER_JOB_PDF', 'CONVERSION_SOURCE', 'CONVERSION_RESULT')", now, limit)
}

// ListAdArtifactsDueForDeletion returns DELETE_PENDING AD_IMAGE artifacts due for deletion.
func (s *Store) ListAdArtifactsDueForDeletion(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	return s.listArtifactsDueForDeletionFiltered(ctx, " AND kind = 'AD_IMAGE'", now, limit)
}

func (s *Store) listArtifactsDueForDeletionFiltered(ctx context.Context, kindClause string, now time.Time, limit int) ([]DocumentArtifact, error) {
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
WHERE state = ? AND next_retry_at_ns <= ?`+kindClause+`
  AND NOT EXISTS (
    SELECT 1 FROM draft_upload_attempts a
    WHERE a.object_key = document_artifacts.object_key
      AND a.state = ?
      AND a.cleanup_horizon_at_ns > ?
  )
ORDER BY next_retry_at_ns ASC
LIMIT ?;
`), ArtifactStateDeletePending, nowNS, DraftAttemptStateTransferred, nowNS, limit)
	if err != nil {
		return nil, fmt.Errorf("list artifacts due for deletion: %w", err)
	}
	defer rows.Close()
	return scanArtifacts(rows)
}

// ListExpiredStagingArtifacts returns STAGING artifacts whose staging lease has expired.
func (s *Store) ListExpiredStagingArtifacts(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	return s.listExpiredStagingArtifactsFiltered(ctx, "", now, limit)
}

// ListExpiredDocumentStagingArtifacts returns expired STAGING document/conversion artifacts.
func (s *Store) ListExpiredDocumentStagingArtifacts(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	return s.listExpiredStagingArtifactsFiltered(ctx, " AND kind IN ('ORDER_JOB_PDF', 'CONVERSION_SOURCE', 'CONVERSION_RESULT')", now, limit)
}

// ListExpiredAdStagingArtifacts returns expired STAGING AD_IMAGE artifacts.
func (s *Store) ListExpiredAdStagingArtifacts(ctx context.Context, now time.Time, limit int) ([]DocumentArtifact, error) {
	return s.listExpiredStagingArtifactsFiltered(ctx, " AND kind = 'AD_IMAGE'", now, limit)
}

func (s *Store) listExpiredStagingArtifactsFiltered(ctx context.Context, kindClause string, now time.Time, limit int) ([]DocumentArtifact, error) {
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
WHERE state = ? AND lease_expires_at_ns > 0 AND lease_expires_at_ns <= ?`+kindClause+`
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mark artifact deleted %q: begin tx: %w", objectKey, err)
	}
	defer func() { _ = tx.Rollback() }()

	nowNS := now.UTC().UnixNano()
	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = 0
WHERE object_key = ? AND state = ?;
`), ArtifactStateDeleted, nowNS, objectKey, ArtifactStateDeletePending)
	if err != nil {
		return fmt.Errorf("mark artifact deleted %q: %w", objectKey, err)
	}
	transitioned := false
	if affected, affErr := res.RowsAffected(); affErr == nil && affected > 0 {
		transitioned = true
	}
	if !transitioned {
		var curState string
		if qErr := tx.QueryRowContext(ctx, s.rebind(`SELECT state FROM document_artifacts WHERE object_key = ?;`), objectKey).Scan(&curState); qErr == nil && curState == ArtifactStateDeleted {
			transitioned = true
		} else if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("mark artifact deleted %q: verify state: %w", objectKey, qErr)
		}
	}
	if transitioned {
		if _, attErr := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, object_deleted_at_ns = ?, updated_at_ns = ?
WHERE object_key = ? AND state = ? AND object_deleted_at_ns = 0;
`), DraftDocStateDeleted, nowNS, nowNS, objectKey, DraftAttemptStateTransferred); attErr != nil {
			return fmt.Errorf("mark transferred attempt deleted %q: %w", objectKey, attErr)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mark artifact deleted %q: commit: %w", objectKey, err)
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
