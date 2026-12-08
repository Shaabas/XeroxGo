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
	DraftLifetime                  = 2 * time.Hour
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

	DraftAttemptStateSigned = "SIGNED"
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
	ID                    string
	DraftID               string
	OriginalFilename      string
	ContentType           string
	ExpectedSizeBytes     int64
	ExpectedSHA256        string
	CurrentAttemptID      string
	ObjectKey             string
	State                 string
	ProviderAuthExpiresAt time.Time
	ActualSizeBytes       int64
	ActualSHA256          string
	FailureReason         string
	WorkerLeaseID         string
	LeaseExpiresAt        time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// DraftUploadAttempt tracks every issued upload attempt key and its safe cleanup horizon
// so outstanding or late-arriving objects are never orphaned from cleanup.
type DraftUploadAttempt struct {
	AttemptID             string
	DocumentID            string
	DraftID               string
	ObjectKey             string
	State                 string
	ProviderAuthExpiresAt time.Time
	NextRetryAt           time.Time
	ObjectDeletedAt       time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// acquireDraftLockTx enforces consistent lock ordering (advisory lock on draftID before
// customer_drafts -> draft_documents -> draft_upload_attempts) in PostgreSQL.
func (s *Store) acquireDraftLockTx(ctx context.Context, tx *sql.Tx, draftID string) error {
	if s.dialect != "postgres" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext($1));", draftID); err != nil {
		return fmt.Errorf("acquire draft lock %q: %w", draftID, err)
	}
	return nil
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
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	if expiresAt.IsZero() {
		expiresAt = now.Add(DraftLifetime)
	}
	nowNS := now.UTC().UnixNano()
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
		CreatedAt:      now.UTC(),
		UpdatedAt:      now.UTC(),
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
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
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
	if d.State == DraftStateExpired || !now.UTC().Before(d.ExpiresAt) {
		return nil, ErrDraftExpired
	}
	return &d, nil
}

// RevokeCustomerDraft revokes a draft and all non-deleted documents/attempts within it under draft lock.
func (s *Store) RevokeCustomerDraft(ctx context.Context, draftID string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE customer_drafts
SET state = ?, updated_at_ns = ?
WHERE id = ? AND state IN (?, ?);
`), DraftStateRevoked, nowNS, draftID, DraftStateActive, DraftStateExpired)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var existingState string
		if qErr := tx.QueryRowContext(ctx, s.rebind(`SELECT state FROM customer_drafts WHERE id = ?;`), draftID).Scan(&existingState); errors.Is(qErr, sql.ErrNoRows) {
			return ErrDraftNotFound
		} else if qErr != nil {
			return qErr
		}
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
WHERE draft_id = ? AND state NOT IN (?, ?);
`), DraftDocStateRevoked, nowNS, draftID, DraftDocStateDeleted, DraftDocStateRevoked); err != nil {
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
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()
	authExpNS := doc.ProviderAuthExpiresAt.UTC().UnixNano()
	if doc.ExpectedSizeBytes <= 0 || doc.ExpectedSizeBytes > 50_000_000 {
		return errors.New("expected_size_bytes out of bounds")
	}
	if strings.TrimSpace(doc.ExpectedSHA256) == "" || strings.TrimSpace(doc.ObjectKey) == "" {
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

	var draftState string
	var draftExpNS int64
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?;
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
	current_attempt_id, object_key, state, provider_auth_expires_at_ns,
	actual_size_bytes, actual_sha256, failure_reason, worker_lease_id, lease_expires_at_ns,
	created_at_ns, updated_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', '', '', 0, ?, ?);
`), doc.ID, doc.DraftID, doc.OriginalFilename, doc.ContentType, doc.ExpectedSizeBytes, strings.ToLower(doc.ExpectedSHA256),
		doc.CurrentAttemptID, doc.ObjectKey, DraftDocStateUploading, authExpNS, nowNS, nowNS); err != nil {
		return fmt.Errorf("insert draft document %q: %w", doc.ID, err)
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
INSERT INTO draft_upload_attempts (
	attempt_id, document_id, draft_id, object_key, state,
	provider_auth_expires_at_ns, next_retry_at_ns, object_deleted_at_ns,
	created_at_ns, updated_at_ns
) VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?);
`), doc.CurrentAttemptID, doc.ID, doc.DraftID, doc.ObjectKey, DraftAttemptStateSigned, authExpNS, nowNS, nowNS); err != nil {
		return fmt.Errorf("insert draft upload attempt %q: %w", doc.CurrentAttemptID, err)
	}

	return tx.Commit()
}

// ExtendDraftAttemptCleanupHorizon monotonically extends (never shortens) the safe cleanup
// horizon for a persisted document and attempt after inspecting the issued provider token expiry.
func (s *Store) ExtendDraftAttemptCleanupHorizon(ctx context.Context, draftID, docID, attemptID string, minHorizon, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	minNS := minHorizon.UTC().UnixNano()
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET provider_auth_expires_at_ns = CASE WHEN provider_auth_expires_at_ns < ? THEN ? ELSE provider_auth_expires_at_ns END,
    updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ?;
`), minNS, minNS, nowNS, docID, draftID, attemptID); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET provider_auth_expires_at_ns = CASE WHEN provider_auth_expires_at_ns < ? THEN ? ELSE provider_auth_expires_at_ns END,
    updated_at_ns = ?
WHERE attempt_id = ? AND draft_id = ?;
`), minNS, minNS, nowNS, attemptID, draftID); err != nil {
		return err
	}

	return tx.Commit()
}

func scanDraftDocument(row interface{ Scan(...any) error }) (*DraftDocument, error) {
	var d DraftDocument
	var authExpNS, leaseExpNS, createdNS, updatedNS int64
	err := row.Scan(
		&d.ID, &d.DraftID, &d.OriginalFilename, &d.ContentType, &d.ExpectedSizeBytes, &d.ExpectedSHA256,
		&d.CurrentAttemptID, &d.ObjectKey, &d.State, &authExpNS,
		&d.ActualSizeBytes, &d.ActualSHA256, &d.FailureReason, &d.WorkerLeaseID, &leaseExpNS,
		&createdNS, &updatedNS,
	)
	if err != nil {
		return nil, err
	}
	d.ProviderAuthExpiresAt = time.Unix(0, authExpNS).UTC()
	if leaseExpNS > 0 {
		d.LeaseExpiresAt = time.Unix(0, leaseExpNS).UTC()
	}
	d.CreatedAt = time.Unix(0, createdNS).UTC()
	d.UpdatedAt = time.Unix(0, updatedNS).UTC()
	return &d, nil
}

const draftDocSelectCols = `
SELECT id, draft_id, original_filename, content_type, expected_size_bytes, expected_sha256,
       current_attempt_id, object_key, state, provider_auth_expires_at_ns,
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

// RevokeDraftDocument immediately prevents publication of a document and marks its attempts revoked.
func (s *Store) RevokeDraftDocument(ctx context.Context, draftID, docID string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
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
WHERE document_id = ? AND draft_id = ? AND state != ?;
`), DraftDocStateRevoked, nowNS, docID, draftID, DraftDocStateDeleted); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueDraftDocumentVerification transitions an UPLOADING document to VERIFYING for the matching attempt.
// Duplicate completion for an already VERIFYING or VERIFIED_SOURCE attempt succeeds idempotently.
func (s *Store) EnqueueDraftDocumentVerification(ctx context.Context, draftID, docID, attemptID string, now time.Time) (*DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return nil, err
	}

	var draftState string
	var draftExpNS int64
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?;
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
WHERE id = ? AND draft_id = ?;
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

// ClaimNextDraftVerification atomically claims the next VERIFYING document with no active lease
// (or an expired lease for restart recovery).
func (s *Store) ClaimNextDraftVerification(ctx context.Context, workerLeaseID string, leaseDuration time.Duration, now time.Time) (*DraftDocument, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()
	leaseExpNS := now.UTC().Add(leaseDuration).UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `
SELECT d.id, d.draft_id
FROM draft_documents d
JOIN customer_drafts c ON c.id = d.draft_id
WHERE d.state = ?
  AND (d.lease_expires_at_ns = 0 OR d.lease_expires_at_ns <= ?)
  AND c.state = ?
  AND c.expires_at_ns > ?
ORDER BY d.updated_at_ns ASC
LIMIT 1`
	if s.dialect == "postgres" {
		query += " FOR UPDATE OF d SKIP LOCKED;"
	} else {
		query += ";"
	}

	var docID, draftID string
	if err := tx.QueryRowContext(ctx, s.rebind(query), DraftDocStateVerifying, nowNS, DraftStateActive, nowNS).Scan(&docID, &draftID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return nil, err
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET worker_lease_id = ?, lease_expires_at_ns = ?, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND state = ? AND (lease_expires_at_ns = 0 OR lease_expires_at_ns <= ?);
`), workerLeaseID, leaseExpNS, nowNS, docID, draftID, DraftDocStateVerifying, nowNS)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return nil, err
	}

	doc, err := scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+` WHERE id = ?;`), docID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return doc, nil
}

// PublishVerifiedDraftSource atomically publishes VERIFIED_SOURCE only if the worker lease,
// attempt ID, document state, and parent draft lifetime are all still valid under draft lock.
func (s *Store) PublishVerifiedDraftSource(ctx context.Context, draftID, docID, attemptID, workerLeaseID string, actualSize int64, actualSHA256 string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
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
  AND lease_expires_at_ns > ?
  AND EXISTS (
      SELECT 1 FROM customer_drafts c
      WHERE c.id = draft_documents.draft_id
        AND c.state = ?
        AND c.expires_at_ns > ?
  );
`), DraftDocStateVerifiedSource, actualSize, strings.ToLower(actualSHA256), nowNS,
		docID, draftID, attemptID, DraftDocStateVerifying, workerLeaseID, nowNS,
		DraftStateActive, nowNS)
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

	return tx.Commit()
}

// FailDraftVerification marks a fenced VERIFYING document as FAILED under draft lock.
func (s *Store) FailDraftVerification(ctx context.Context, draftID, docID, attemptID, workerLeaseID, reason string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}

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

// ExpireStaleCustomerDrafts marks expired ACTIVE drafts and their non-deleted documents/attempts as EXPIRED.
func (s *Store) ExpireStaleCustomerDrafts(ctx context.Context, now time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE customer_drafts
SET state = ?, updated_at_ns = ?
WHERE state = ? AND expires_at_ns <= ?;
`), DraftStateExpired, nowNS, DraftStateActive, nowNS)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE state NOT IN (?, ?, ?)
  AND EXISTS (
      SELECT 1 FROM customer_drafts c
      WHERE c.id = draft_documents.draft_id AND c.state = ?
  );
`), DraftDocStateExpired, nowNS, DraftDocStateDeleted, DraftDocStateRevoked, DraftDocStateExpired, DraftStateExpired); err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE state NOT IN (?, ?, ?)
  AND EXISTS (
      SELECT 1 FROM customer_drafts c
      WHERE c.id = draft_upload_attempts.draft_id AND c.state = ?
  );
`), DraftDocStateExpired, nowNS, DraftDocStateDeleted, DraftDocStateRevoked, DraftDocStateExpired, DraftStateExpired); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// ListDraftAttemptsDueForCleanup returns draft upload attempts whose safe cleanup horizon
// has elapsed and whose draft/document is in a terminal cleanup-eligible state (EXPIRED, REVOKED, FAILED).
func (s *Store) ListDraftAttemptsDueForCleanup(ctx context.Context, now time.Time, limit int) ([]DraftUploadAttempt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	if limit <= 0 {
		limit = 100
	}
	nowNS := now.UTC().UnixNano()

	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT a.attempt_id, a.document_id, a.draft_id, a.object_key, a.state,
       a.provider_auth_expires_at_ns, a.next_retry_at_ns, a.object_deleted_at_ns,
       a.created_at_ns, a.updated_at_ns
FROM draft_upload_attempts a
JOIN customer_drafts c ON c.id = a.draft_id
WHERE a.object_deleted_at_ns = 0
  AND a.next_retry_at_ns <= ?
  AND a.provider_auth_expires_at_ns <= ?
  AND (a.state IN (?, ?, ?) OR c.state IN (?, ?))
ORDER BY a.provider_auth_expires_at_ns ASC
LIMIT ?;
`), nowNS, nowNS,
		DraftDocStateRevoked, DraftDocStateFailed, DraftDocStateExpired,
		DraftStateExpired, DraftStateRevoked, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DraftUploadAttempt
	for rows.Next() {
		var a DraftUploadAttempt
		var authExpNS, retryNS, delNS, createdNS, updatedNS int64
		if err := rows.Scan(&a.AttemptID, &a.DocumentID, &a.DraftID, &a.ObjectKey, &a.State,
			&authExpNS, &retryNS, &delNS, &createdNS, &updatedNS); err != nil {
			return nil, err
		}
		a.ProviderAuthExpiresAt = time.Unix(0, authExpNS).UTC()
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

func (s *Store) MarkDraftAttemptDeleted(ctx context.Context, attemptID string, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	nowNS := now.UTC().UnixNano()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, object_deleted_at_ns = ?, updated_at_ns = ?
WHERE attempt_id = ?;
`), DraftDocStateDeleted, nowNS, nowNS, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET state = ?, updated_at_ns = ?
WHERE current_attempt_id = ? AND state IN (?, ?, ?);
`), DraftDocStateDeleted, nowNS, attemptID, DraftDocStateExpired, DraftDocStateRevoked, DraftDocStateFailed); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ScheduleDraftAttemptCleanupRetry(ctx context.Context, attemptID string, nextRetryAt, now time.Time) error {
	if s == nil || s.db == nil {
		return errors.New("store not initialized")
	}
	if now.IsZero() {
		now = s.AuthoritativeNow()
	}
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET next_retry_at_ns = ?, updated_at_ns = ?
WHERE attempt_id = ?;
`), nextRetryAt.UTC().UnixNano(), now.UTC().UnixNano(), attemptID)
	return err
}

// ForceDraftAttemptHorizonForTest adjusts provider_auth_expires_at_ns in tests to simulate elapsed cleanup horizons.
func (s *Store) ForceDraftAttemptHorizonForTest(ctx context.Context, attemptID string, horizon time.Time) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts SET provider_auth_expires_at_ns = ? WHERE attempt_id = ?;
`), horizon.UTC().UnixNano(), attemptID)
	return err
}

func (s *Store) GetDraftAttemptByObjectKey(ctx context.Context, objectKey string) (*DraftUploadAttempt, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store not initialized")
	}
	var a DraftUploadAttempt
	var authExpNS, retryNS, delNS, createdNS, updatedNS int64
	err := s.db.QueryRowContext(ctx, s.rebind(`
SELECT attempt_id, document_id, draft_id, object_key, state,
       provider_auth_expires_at_ns, next_retry_at_ns, object_deleted_at_ns,
       created_at_ns, updated_at_ns
FROM draft_upload_attempts
WHERE object_key = ?;
`), objectKey).Scan(&a.AttemptID, &a.DocumentID, &a.DraftID, &a.ObjectKey, &a.State,
		&authExpNS, &retryNS, &delNS, &createdNS, &updatedNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a.ProviderAuthExpiresAt = time.Unix(0, authExpNS).UTC()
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
