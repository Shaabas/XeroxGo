package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DraftLifetime                   = 2 * time.Hour
	DraftConservativeCleanupHorizon = 24 * time.Hour

	DraftStateActive  = "ACTIVE"
	DraftStateExpired = "EXPIRED"
	DraftStateRevoked = "REVOKED"

	DraftDocStateUploading      = "UPLOADING"
	DraftDocStateVerifying      = "VERIFYING"
	DraftDocStateVerifiedSource = "VERIFIED_SOURCE"
	DraftDocStateFailed         = "FAILED"
	DraftDocStateRevoked        = "REVOKED"
	DraftDocStateExpired        = "EXPIRED"
	DraftDocStateDeleted        = "DELETED"

	DraftAttemptStateSigned      = "SIGNED"
	DraftAttemptStateTransferred = "TRANSFERRED"
)

var (
	ErrDraftNotFound           = errors.New("draft not found")
	ErrDraftExpired            = errors.New("draft expired")
	ErrDraftRevoked            = errors.New("draft revoked")
	ErrDraftDocumentNotFound   = errors.New("draft document not found")
	ErrDraftDocumentConflict   = errors.New("draft document state conflict")
	ErrDraftVerificationFenced = errors.New("draft verification fenced or expired")
)

// CustomerDraft represents an anonymous, cookie-authenticated upload draft with an absolute 2h lifetime.
type CustomerDraft struct {
	ID             string
	OwnerTokenHash string
	State          string
	ExpiresAt      time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// DraftDocument represents an independently admitted source document within a CustomerDraft.
type DraftDocument struct {
	ID                string
	DraftID           string
	OriginalFilename  string
	ContentType       string
	ExpectedSizeBytes int64
	ExpectedSHA256    string
	CurrentAttemptID  string
	ObjectKey         string
	State             string
	TokenExpiresAt    time.Time
	CleanupHorizonAt  time.Time
	ActualSizeBytes   int64
	ActualSHA256      string
	FailureReason     string
	WorkerLeaseID     string
	LeaseExpiresAt    time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// DraftUploadAttempt tracks every issued upload attempt key, actual provider token expiry,
// and conservative cleanup horizon so outstanding or late-arriving objects are never orphaned.
type DraftUploadAttempt struct {
	AttemptID        string
	DocumentID       string
	DraftID          string
	ObjectKey        string
	State            string
	TokenExpiresAt   time.Time
	CleanupHorizonAt time.Time
	NextRetryAt      time.Time
	ObjectDeletedAt  time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// acquireDraftLockTx enforces consistent lock ordering across all draft operations:
// advisory_xact_lock(draftID) -> customer_drafts -> draft_documents -> draft_upload_attempts.
func (s *Store) acquireDraftLockTx(ctx context.Context, tx *sql.Tx, draftID string) error {
	if s.dialect != "postgres" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext($1));", draftID); err != nil {
		return fmt.Errorf("acquire draft lock %q: %w", draftID, err)
	}
	return nil
}

func (s *Store) resolveLockTime(_ time.Time) time.Time {
	return s.AuthoritativeNow().UTC()
}

func (s *Store) forUpdateClause() string {
	if s.dialect == "postgres" {
		return " FOR UPDATE"
	}
	return ""
}

func (s *Store) CreateCustomerDraft(ctx context.Context, id, ownerTokenHash string, now, expiresAt time.Time) (*CustomerDraft, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	id = strings.TrimSpace(id)
	ownerTokenHash = strings.TrimSpace(ownerTokenHash)
	if id == "" || ownerTokenHash == "" {
		return nil, errors.New("id and owner_token_hash are required")
	}
	now = s.resolveLockTime(now)
	if expiresAt.IsZero() {
		expiresAt = now.Add(DraftLifetime)
	}
	nowNS := now.UnixNano()
	expNS := expiresAt.UTC().UnixNano()

	_, err := s.db.ExecContext(ctx, s.rebind(`
INSERT INTO customer_drafts (id, owner_token_hash, state, expires_at_ns, created_at_ns, updated_at_ns)
VALUES (?, ?, ?, ?, ?, ?);
`), id, ownerTokenHash, DraftStateActive, expNS, nowNS, nowNS)
	if err != nil {
		return nil, fmt.Errorf("create customer draft %q: %w", id, err)
	}
	return &CustomerDraft{
		ID:             id,
		OwnerTokenHash: ownerTokenHash,
		State:          DraftStateActive,
		ExpiresAt:      expiresAt.UTC(),
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

// GetCustomerDraftByTokenHash resolves an active, unexpired customer draft by its SHA-256 token digest.
// Never silently extends draft expiry.
func (s *Store) GetCustomerDraftByTokenHash(ctx context.Context, ownerTokenHash string, now time.Time) (*CustomerDraft, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	ownerTokenHash = strings.TrimSpace(ownerTokenHash)
	if ownerTokenHash == "" {
		return nil, ErrDraftNotFound
	}
	now = s.resolveLockTime(now)

	var d CustomerDraft
	var expNS, createdNS, updatedNS int64
	err := s.db.QueryRowContext(ctx, s.rebind(`
SELECT id, owner_token_hash, state, expires_at_ns, created_at_ns, updated_at_ns
FROM customer_drafts
WHERE owner_token_hash = ?;
`), ownerTokenHash).Scan(&d.ID, &d.OwnerTokenHash, &d.State, &expNS, &createdNS, &updatedNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, fmt.Errorf("get customer draft: %w", err)
	}
	d.ExpiresAt = time.Unix(0, expNS).UTC()
	d.CreatedAt = time.Unix(0, createdNS).UTC()
	d.UpdatedAt = time.Unix(0, updatedNS).UTC()

	if d.State == DraftStateRevoked {
		return nil, ErrDraftRevoked
	}
	if d.State == DraftStateExpired || !now.Before(d.ExpiresAt) {
		return nil, ErrDraftExpired
	}
	return &d, nil
}

// RevokeCustomerDraft revokes a draft and all non-deleted documents/attempts within it
// under consistent lock order.
func (s *Store) RevokeCustomerDraft(ctx context.Context, draftID string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	var existingState string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT state FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;`), draftID).Scan(&existingState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftNotFound
		}
		return err
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE customer_drafts
SET state = ?, updated_at_ns = ?
WHERE id = ? AND state != ?;
`), DraftStateRevoked, nowNS, draftID, DraftStateRevoked); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE draft_id = ? AND state NOT IN (?, ?);
`), DraftDocStateRevoked, nowNS, draftID, DraftDocStateDeleted, DraftDocStateRevoked); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE draft_id = ? AND state NOT IN (?, ?, ?);
`), DraftDocStateRevoked, nowNS, draftID, DraftDocStateDeleted, DraftDocStateRevoked, DraftAttemptStateTransferred); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateDraftDocumentAndAttempt durably records a new document and attempt authorization
// with a conservative cleanup horizon before any signed upload token is issued.
func (s *Store) CreateDraftDocumentAndAttempt(ctx context.Context, doc DraftDocument, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if doc.ExpectedSizeBytes <= 0 || doc.ExpectedSizeBytes > 50_000_000 {
		return errors.New("expected_size_bytes out of bounds")
	}
	if (strings.TrimSpace(doc.ExpectedSHA256) == "" && !strings.HasPrefix(doc.CurrentAttemptID, "att_direct_")) || strings.TrimSpace(doc.ObjectKey) == "" {
		return errors.New("expected_sha256 and object_key are required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, doc.DraftID); err != nil {
		return err
	}
	nowTime := s.resolveLockTime(now)
	nowNS := nowTime.UnixNano()

	horizon := doc.CleanupHorizonAt
	if horizon.IsZero() {
		horizon = nowTime.Add(DraftConservativeCleanupHorizon)
	}
	horizonNS := horizon.UTC().UnixNano()
	var tokenExpNS int64
	if !doc.TokenExpiresAt.IsZero() {
		tokenExpNS = doc.TokenExpiresAt.UTC().UnixNano()
	}

	var draftState string
	var draftExpNS int64
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), doc.DraftID).Scan(&draftState, &draftExpNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftNotFound
		}
		return err
	}
	if draftState == DraftStateRevoked {
		return ErrDraftRevoked
	}
	if draftState != DraftStateActive || nowNS >= draftExpNS {
		return ErrDraftExpired
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
INSERT INTO draft_documents (
	id, draft_id, original_filename, content_type, expected_size_bytes, expected_sha256,
	current_attempt_id, object_key, state, token_expires_at_ns, cleanup_horizon_at_ns,
	actual_size_bytes, actual_sha256, failure_reason, worker_lease_id, lease_expires_at_ns,
	created_at_ns, updated_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', '', '', 0, ?, ?);
`), doc.ID, doc.DraftID, doc.OriginalFilename, doc.ContentType, doc.ExpectedSizeBytes, strings.ToLower(doc.ExpectedSHA256),
		doc.CurrentAttemptID, doc.ObjectKey, DraftDocStateUploading, tokenExpNS, horizonNS, nowNS, nowNS); err != nil {
		return fmt.Errorf("insert draft document %q: %w", doc.ID, err)
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
INSERT INTO draft_upload_attempts (
	attempt_id, document_id, draft_id, object_key, state,
	token_expires_at_ns, cleanup_horizon_at_ns, next_retry_at_ns, object_deleted_at_ns,
	created_at_ns, updated_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?);
`), doc.CurrentAttemptID, doc.ID, doc.DraftID, doc.ObjectKey, DraftAttemptStateSigned, tokenExpNS, horizonNS, nowNS, nowNS); err != nil {
		return fmt.Errorf("insert draft upload attempt %q: %w", doc.CurrentAttemptID, err)
	}

	return tx.Commit()
}

// RecordIssuedDraftTokenExpiry transactionally records the actual provider token expiry
// and monotonically extends (never shortens) the conservative cleanup horizon.
// Rejects recording if the draft or document was revoked or expired while signing was in flight.
func (s *Store) RecordIssuedDraftTokenExpiry(ctx context.Context, draftID, docID, attemptID string, tokenExpiresAt, minCleanupHorizon, now time.Time) (time.Time, error) {
	if s == nil || s.db == nil {
		return time.Time{}, errors.New("store not initialized")
	}
	if tokenExpiresAt.IsZero() {
		return time.Time{}, errors.New("token_expires_at is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return time.Time{}, err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	var draftState string
	var draftExpNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), draftID).Scan(&draftState, &draftExpNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, ErrDraftNotFound
		}
		return time.Time{}, err
	}
	if draftState == DraftStateRevoked {
		return time.Time{}, ErrDraftRevoked
	}
	if draftState != DraftStateActive || nowNS >= draftExpNS {
		return time.Time{}, ErrDraftExpired
	}

	var docState, currentAtt string
	var existingHorizonNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, current_attempt_id, cleanup_horizon_at_ns
FROM draft_documents WHERE id = ? AND draft_id = ?`+s.forUpdateClause()+`;
`), docID, draftID).Scan(&docState, &currentAtt, &existingHorizonNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, ErrDraftDocumentNotFound
		}
		return time.Time{}, err
	}
	if docState != DraftDocStateUploading || currentAtt != attemptID {
		return time.Time{}, ErrDraftDocumentConflict
	}

	tokenExpNS := tokenExpiresAt.UTC().UnixNano()
	finalHorizonNS := existingHorizonNS
	if minNS := minCleanupHorizon.UTC().UnixNano(); minNS > finalHorizonNS {
		finalHorizonNS = minNS
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET token_expires_at_ns = ?, cleanup_horizon_at_ns = ?, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND state = ?;
`), tokenExpNS, finalHorizonNS, nowNS, docID, draftID, attemptID, DraftDocStateUploading)
	if err != nil {
		return time.Time{}, err
	}
	if n, rErr := res.RowsAffected(); rErr != nil {
		return time.Time{}, rErr
	} else if n == 0 {
		return time.Time{}, ErrDraftDocumentConflict
	}

	attRes, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET token_expires_at_ns = ?, cleanup_horizon_at_ns = ?, updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ? AND state = ?;
`), tokenExpNS, finalHorizonNS, nowNS, attemptID, draftID, DraftAttemptStateSigned)
	if err != nil {
		return time.Time{}, err
	}
	if n, rErr := attRes.RowsAffected(); rErr != nil {
		return time.Time{}, rErr
	} else if n == 0 {
		return time.Time{}, ErrDraftDocumentConflict
	}

	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, finalHorizonNS).UTC(), nil
}

func scanDraftDocument(row interface{ Scan(...any) error }) (*DraftDocument, error) {
	var d DraftDocument
	var tokenExpNS, horizonNS, leaseExpNS, createdNS, updatedNS int64
	err := row.Scan(
		&d.ID, &d.DraftID, &d.OriginalFilename, &d.ContentType, &d.ExpectedSizeBytes, &d.ExpectedSHA256,
		&d.CurrentAttemptID, &d.ObjectKey, &d.State, &tokenExpNS, &horizonNS,
		&d.ActualSizeBytes, &d.ActualSHA256, &d.FailureReason, &d.WorkerLeaseID, &leaseExpNS,
		&createdNS, &updatedNS,
	)
	if err != nil {
		return nil, err
	}
	if tokenExpNS > 0 {
		d.TokenExpiresAt = time.Unix(0, tokenExpNS).UTC()
	}
	d.CleanupHorizonAt = time.Unix(0, horizonNS).UTC()
	if leaseExpNS > 0 {
		d.LeaseExpiresAt = time.Unix(0, leaseExpNS).UTC()
	}
	d.CreatedAt = time.Unix(0, createdNS).UTC()
	d.UpdatedAt = time.Unix(0, updatedNS).UTC()
	return &d, nil
}

const draftDocSelectCols = `
SELECT id, draft_id, original_filename, content_type, expected_size_bytes, expected_sha256,
       current_attempt_id, object_key, state, token_expires_at_ns, cleanup_horizon_at_ns,
       actual_size_bytes, actual_sha256, failure_reason, worker_lease_id, lease_expires_at_ns,
       created_at_ns, updated_at_ns
FROM draft_documents`

func (s *Store) GetDraftDocumentForOwner(ctx context.Context, draftID, docID string) (*DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	d, err := scanDraftDocument(s.db.QueryRowContext(ctx, s.rebind(draftDocSelectCols+`
WHERE id = ? AND draft_id = ?;
`), docID, draftID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftDocumentNotFound
		}
		return nil, err
	}
	return d, nil
}

func (s *Store) ListDraftDocuments(ctx context.Context, draftID string) ([]DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(draftDocSelectCols+`
WHERE draft_id = ?
ORDER BY created_at_ns ASC;
`), draftID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DraftDocument
	for rows.Next() {
		d, err := scanDraftDocument(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// RevokeDraftDocument immediately prevents publication of a document and marks its attempts revoked
// under consistent lock order.
func (s *Store) RevokeDraftDocument(ctx context.Context, draftID, docID string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	var draftState string
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT state FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;`), draftID).Scan(&draftState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftNotFound
		}
		return err
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND state != ?;
`), DraftDocStateRevoked, nowNS, docID, draftID, DraftDocStateDeleted)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrDraftDocumentNotFound
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE document_id = ? AND draft_id = ? AND state NOT IN (?, ?);
`), DraftDocStateRevoked, nowNS, docID, draftID, DraftDocStateDeleted, DraftAttemptStateTransferred); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueDraftDocumentVerification transitions an UPLOADING document to VERIFYING for the matching attempt.
// Duplicate completion for an already VERIFYING or VERIFIED_SOURCE attempt succeeds idempotently.
func (s *Store) EnqueueDraftDocumentVerification(ctx context.Context, draftID, docID, attemptID string, now time.Time) (*DraftDocument, error) {
	return s.enqueueDraftVerification(ctx, draftID, docID, attemptID, now, false)
}

// PublishDirectUpload queues an uploaded object only while its original upload lease is current.
func (s *Store) PublishDirectUpload(ctx context.Context, draftID, docID, attemptID string) (*DraftDocument, error) {
	return s.enqueueDraftVerification(ctx, draftID, docID, attemptID, time.Time{}, true)
}

func (s *Store) enqueueDraftVerification(ctx context.Context, draftID, docID, attemptID string, now time.Time, requireUploadLease bool) (*DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return nil, err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	var draftState string
	var draftExpNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), draftID).Scan(&draftState, &draftExpNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if draftState == DraftStateRevoked {
		return nil, ErrDraftRevoked
	}
	if draftState != DraftStateActive || nowNS >= draftExpNS {
		return nil, ErrDraftExpired
	}

	doc, err := scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+`
WHERE id = ? AND draft_id = ?`+s.forUpdateClause()+`;
`), docID, draftID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftDocumentNotFound
		}
		return nil, err
	}
	if doc.CurrentAttemptID != attemptID {
		return nil, ErrDraftDocumentConflict
	}

	if requireUploadLease && doc.State == DraftDocStateUploading &&
		(doc.WorkerLeaseID != attemptID || doc.LeaseExpiresAt.UnixNano() <= nowNS || doc.ExpectedSHA256 == "") {
		return nil, ErrDraftDocumentConflict
	}

	switch doc.State {
	case DraftDocStateVerifiedSource, DraftDocStateVerifying:
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return doc, nil
	case DraftDocStateUploading:
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND state = ?;
`), DraftDocStateVerifying, nowNS, docID, draftID, attemptID, DraftDocStateUploading)
		if err != nil {
			return nil, err
		}
		if n, rErr := res.RowsAffected(); rErr != nil {
			return nil, rErr
		} else if n == 0 {
			return nil, ErrDraftDocumentConflict
		}

		attRes, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ? AND state = ?;
`), DraftDocStateVerifying, nowNS, attemptID, draftID, DraftAttemptStateSigned)
		if err != nil {
			return nil, err
		}
		if n, rErr := attRes.RowsAffected(); rErr != nil {
			return nil, rErr
		} else if n == 0 {
			return nil, ErrDraftDocumentConflict
		}

		updatedDoc, err := scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+`
WHERE id = ? AND draft_id = ?;
`), docID, draftID))
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return updatedDoc, nil
	default:
		return nil, ErrDraftDocumentConflict
	}
}

// ClaimNextDraftVerification scans candidates without locking, then acquires locks in canonical order
// (advisory_xact_lock(draftID) -> customer_drafts -> draft_documents) and revalidates eligibility
// using authoritative time after lock acquisition.
func (s *Store) ClaimNextDraftVerification(ctx context.Context, workerLeaseID string, leaseDuration time.Duration, now time.Time) (*DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	scanNowNS := s.resolveLockTime(now).UnixNano()

	type candidate struct {
		docID   string
		draftID string
	}
	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT d.id, d.draft_id
FROM draft_documents d
JOIN customer_drafts c ON c.id = d.draft_id
WHERE d.state = ?
  AND (d.lease_expires_at_ns = 0 OR d.lease_expires_at_ns <= ?)
  AND c.state = ?
  AND c.expires_at_ns > ?
ORDER BY d.updated_at_ns ASC
LIMIT 10;
`), DraftDocStateVerifying, scanNowNS, DraftStateActive, scanNowNS)
	if err != nil {
		return nil, err
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.docID, &c.draftID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for _, cand := range candidates {
		doc, claimed, err := s.tryClaimCandidate(ctx, cand.draftID, cand.docID, workerLeaseID, leaseDuration, now)
		if err != nil {
			return nil, err
		}
		if claimed {
			return doc, nil
		}
	}
	return nil, nil
}

func (s *Store) tryClaimCandidate(ctx context.Context, draftID, docID, workerLeaseID string, leaseDuration time.Duration, now time.Time) (*DraftDocument, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return nil, false, err
	}
	lockNow := s.resolveLockTime(now)
	nowNS := lockNow.UnixNano()
	leaseExpNS := lockNow.Add(leaseDuration).UnixNano()

	var draftState string
	var draftExpNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), draftID).Scan(&draftState, &draftExpNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if draftState != DraftStateActive || nowNS >= draftExpNS {
		return nil, false, nil
	}

	doc, err := scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+`
WHERE id = ? AND draft_id = ?`+s.forUpdateClause()+`;
`), docID, draftID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if doc.State != DraftDocStateVerifying {
		return nil, false, nil
	}
	if !doc.LeaseExpiresAt.IsZero() && doc.LeaseExpiresAt.UnixNano() > nowNS {
		return nil, false, nil
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET worker_lease_id = ?, lease_expires_at_ns = ?, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND state = ? AND (lease_expires_at_ns = 0 OR lease_expires_at_ns <= ?);
`), workerLeaseID, leaseExpNS, nowNS, docID, draftID, DraftDocStateVerifying, nowNS)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return nil, false, err
	}

	updated, err := scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+` WHERE id = ?;`), docID))
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// PublishVerifiedDraftSource atomically publishes VERIFIED_SOURCE only if the worker lease,
// attempt ID, document state, and parent draft lifetime are all still valid under draft lock.
func (s *Store) PublishVerifiedDraftSource(ctx context.Context, draftID, docID, attemptID, workerLeaseID string, actualSize int64, actualSHA256 string, now time.Time, sourcePDF ...DraftSourcePDF) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	var draftState string
	var draftExpNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), draftID).Scan(&draftState, &draftExpNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftVerificationFenced
		}
		return err
	}
	if draftState != DraftStateActive || nowNS >= draftExpNS {
		return ErrDraftVerificationFenced
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, actual_size_bytes = ?, actual_sha256 = ?,
    worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ?
  AND draft_id = ?
  AND current_attempt_id = ?
  AND state = ?
  AND worker_lease_id = ?
  AND lease_expires_at_ns > ?;
`), DraftDocStateVerifiedSource, actualSize, strings.ToLower(actualSHA256), nowNS,
		docID, draftID, attemptID, DraftDocStateVerifying, workerLeaseID, nowNS)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrDraftVerificationFenced
	}

	attRes, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ? AND state = ?;
`), DraftDocStateVerifiedSource, nowNS, attemptID, draftID, DraftDocStateVerifying)
	if err != nil {
		return err
	}
	if attN, rErr := attRes.RowsAffected(); rErr != nil {
		return rErr
	} else if attN == 0 {
		return ErrDraftVerificationFenced
	}
	if len(sourcePDF) > 0 {
		var key string
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT object_key FROM draft_documents WHERE id=?"), docID).Scan(&key); err != nil {
			return err
		}
		if err := s.publishDraftSourcePDF(ctx, tx, docID, key, workerLeaseID, sourcePDF[0], nowNS); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FailDraftVerification marks a fenced VERIFYING document as FAILED under draft lock.
func (s *Store) FailDraftVerification(ctx context.Context, draftID, docID, attemptID, workerLeaseID, reason string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, failure_reason = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ?
  AND draft_id = ?
  AND current_attempt_id = ?
  AND state = ?
  AND worker_lease_id = ?
  AND lease_expires_at_ns > ?;
`), DraftDocStateFailed, reason, nowNS,
		docID, draftID, attemptID, DraftDocStateVerifying, workerLeaseID, nowNS)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrDraftVerificationFenced
	}

	attRes, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ? AND state = ?;
`), DraftDocStateFailed, nowNS, attemptID, draftID, DraftDocStateVerifying)
	if err != nil {
		return err
	}
	if attN, rErr := attRes.RowsAffected(); rErr != nil {
		return rErr
	} else if attN == 0 {
		return ErrDraftVerificationFenced
	}

	return tx.Commit()
}

// ExpireStaleCustomerDrafts marks expired ACTIVE drafts and their non-deleted documents/attempts as EXPIRED
// under canonical per-draft lock order.
func (s *Store) ExpireStaleCustomerDrafts(ctx context.Context, now time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store not initialized")
	}
	scanNowNS := s.resolveLockTime(now).UnixNano()

	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT id FROM customer_drafts WHERE state = ? AND expires_at_ns <= ? LIMIT 100;
`), DraftStateActive, scanNowNS)
	if err != nil {
		return 0, err
	}
	var draftIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		draftIDs = append(draftIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	var total int64
	for _, draftID := range draftIDs {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, err
		}
		if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
			_ = tx.Rollback()
			return total, err
		}
		nowNS := s.resolveLockTime(now).UnixNano()
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE customer_drafts
SET state = ?, updated_at_ns = ?
WHERE id = ? AND state = ? AND expires_at_ns <= ?;
`), DraftStateExpired, nowNS, draftID, DraftStateActive, nowNS)
		if err != nil {
			_ = tx.Rollback()
			return total, err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE draft_id = ? AND state NOT IN (?, ?, ?);
`), DraftDocStateExpired, nowNS, draftID, DraftDocStateDeleted, DraftDocStateRevoked, DraftDocStateExpired); err != nil {
				_ = tx.Rollback()
				return total, err
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE draft_id = ? AND state NOT IN (?, ?, ?, ?);
`), DraftDocStateExpired, nowNS, draftID, DraftDocStateDeleted, DraftDocStateRevoked, DraftDocStateExpired, DraftAttemptStateTransferred); err != nil {
				_ = tx.Rollback()
				return total, err
			}
			total += n
		}
		if err := tx.Commit(); err != nil {
			return total, err
		}
	}
	return total, nil
}

// ListDraftAttemptsDueForCleanup returns draft upload attempts whose conservative cleanup horizon
// has elapsed and whose draft/document is in a terminal cleanup-eligible state (EXPIRED, REVOKED, FAILED).
func (s *Store) ListDraftAttemptsDueForCleanup(ctx context.Context, now time.Time, limit int) ([]DraftUploadAttempt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if limit <= 0 {
		limit = 100
	}
	nowNS := s.resolveLockTime(now).UnixNano()

	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT a.attempt_id, a.document_id, a.draft_id, a.object_key, a.state,
       a.token_expires_at_ns, a.cleanup_horizon_at_ns, a.next_retry_at_ns, a.object_deleted_at_ns,
       a.created_at_ns, a.updated_at_ns
FROM draft_upload_attempts a
JOIN customer_drafts c ON c.id = a.draft_id
WHERE a.object_deleted_at_ns = 0
  AND a.next_retry_at_ns <= ?
  AND a.cleanup_horizon_at_ns <= ?
  AND a.state <> ?
  AND (a.state IN (?, ?, ?) OR c.state IN (?, ?))
ORDER BY a.cleanup_horizon_at_ns ASC
LIMIT ?;
`), nowNS, nowNS, DraftAttemptStateTransferred,
		DraftDocStateRevoked, DraftDocStateFailed, DraftDocStateExpired,
		DraftStateExpired, DraftStateRevoked, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DraftUploadAttempt
	for rows.Next() {
		var a DraftUploadAttempt
		var tokenExpNS, horizonNS, retryNS, delNS, createdNS, updatedNS int64
		if err := rows.Scan(&a.AttemptID, &a.DocumentID, &a.DraftID, &a.ObjectKey, &a.State,
			&tokenExpNS, &horizonNS, &retryNS, &delNS, &createdNS, &updatedNS); err != nil {
			return nil, err
		}
		if tokenExpNS > 0 {
			a.TokenExpiresAt = time.Unix(0, tokenExpNS).UTC()
		}
		a.CleanupHorizonAt = time.Unix(0, horizonNS).UTC()
		if retryNS > 0 {
			a.NextRetryAt = time.Unix(0, retryNS).UTC()
		}
		if delNS > 0 {
			a.ObjectDeletedAt = time.Unix(0, delNS).UTC()
		}
		a.CreatedAt = time.Unix(0, createdNS).UTC()
		a.UpdatedAt = time.Unix(0, updatedNS).UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) MarkDraftAttemptDeleted(ctx context.Context, attemptID string, _ time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}

	var draftID, docID string
	if err := s.db.QueryRowContext(ctx, s.rebind(`
SELECT draft_id, document_id FROM draft_upload_attempts WHERE attempt_id = ?;
`), attemptID).Scan(&draftID, &docID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftDocumentNotFound
		}
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	nowNS := s.AuthoritativeNow().UTC().UnixNano()

	// Canonical lock order: customer_drafts -> draft_documents -> draft_upload_attempts.
	var draftState string
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state FROM customer_drafts WHERE id = ?`+s.forUpdateClause()+`;
`), draftID).Scan(&draftState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftNotFound
		}
		return err
	}

	var docState, currentAttID string
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, current_attempt_id FROM draft_documents WHERE id = ? AND draft_id = ?`+s.forUpdateClause()+`;
`), docID, draftID).Scan(&docState, &currentAttID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var attState string
	var horizonNS, deletedNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, cleanup_horizon_at_ns, object_deleted_at_ns
FROM draft_upload_attempts WHERE attempt_id = ? AND draft_id = ?`+s.forUpdateClause()+`;
`), attemptID, draftID).Scan(&attState, &horizonNS, &deletedNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftDocumentNotFound
		}
		return err
	}

	// Idempotent if already marked deleted.
	if attState == DraftDocStateDeleted && deletedNS > 0 {
		return tx.Commit()
	}

	// Revalidate cleanup eligibility after lock acquisition.
	if attState == DraftAttemptStateTransferred || nowNS < horizonNS {
		return ErrDraftDocumentConflict
	}
	eligibleByState := attState == DraftDocStateRevoked || attState == DraftDocStateFailed || attState == DraftDocStateExpired ||
		draftState == DraftStateExpired || draftState == DraftStateRevoked
	if !eligibleByState {
		return ErrDraftDocumentConflict
	}

	// Update document BEFORE attempt to match draft -> document -> attempt order.
	if currentAttID == attemptID && docState != "" && docState != DraftDocStateDeleted {
		if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND state != ?;
`), DraftDocStateDeleted, nowNS, docID, draftID, attemptID, DraftDocStateDeleted); err != nil {
			return err
		}
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, object_deleted_at_ns = ?, updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ? AND object_deleted_at_ns = 0;
`), DraftDocStateDeleted, nowNS, nowNS, attemptID, draftID)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil {
		return rErr
	} else if n == 0 {
		return ErrDraftDocumentConflict
	}

	return tx.Commit()
}

func (s *Store) ScheduleDraftAttemptCleanupRetry(ctx context.Context, attemptID string, nextRetryAt, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	nowNS := s.resolveLockTime(now).UnixNano()
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET next_retry_at_ns = ?, updated_at_ns = ?
WHERE attempt_id = ?;
`), nextRetryAt.UTC().UnixNano(), nowNS, attemptID)
	return err
}

// ForceDraftAttemptHorizonForTest adjusts cleanup_horizon_at_ns in tests to simulate elapsed cleanup horizons.
func (s *Store) ForceDraftAttemptHorizonForTest(ctx context.Context, attemptID string, horizon time.Time) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts SET cleanup_horizon_at_ns = ? WHERE attempt_id = ?;
`), horizon.UTC().UnixNano(), attemptID)
	return err
}

func (s *Store) GetDraftAttemptByObjectKey(ctx context.Context, objectKey string) (*DraftUploadAttempt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	var a DraftUploadAttempt
	var tokenExpNS, horizonNS, retryNS, delNS, createdNS, updatedNS int64
	err := s.db.QueryRowContext(ctx, s.rebind(`
SELECT attempt_id, document_id, draft_id, object_key, state,
       token_expires_at_ns, cleanup_horizon_at_ns, next_retry_at_ns, object_deleted_at_ns,
       created_at_ns, updated_at_ns
FROM draft_upload_attempts
WHERE object_key = ?;
`), objectKey).Scan(&a.AttemptID, &a.DocumentID, &a.DraftID, &a.ObjectKey, &a.State,
		&tokenExpNS, &horizonNS, &retryNS, &delNS, &createdNS, &updatedNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if tokenExpNS > 0 {
		a.TokenExpiresAt = time.Unix(0, tokenExpNS).UTC()
	}
	a.CleanupHorizonAt = time.Unix(0, horizonNS).UTC()
	if retryNS > 0 {
		a.NextRetryAt = time.Unix(0, retryNS).UTC()
	}
	if delNS > 0 {
		a.ObjectDeletedAt = time.Unix(0, delNS).UTC()
	}
	a.CreatedAt = time.Unix(0, createdNS).UTC()
	a.UpdatedAt = time.Unix(0, updatedNS).UTC()
	return &a, nil
}
