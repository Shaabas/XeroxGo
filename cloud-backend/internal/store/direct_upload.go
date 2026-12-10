package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const DirectUploadLease = 12 * time.Minute

// withUploadDraft locks the same draft row used by revocation, verification and submission.
func (s *Store) withUploadDraft(ctx context.Context, draftID string, work func(*sql.Tx, time.Time, time.Time) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.acquireDraftLockTx(ctx, tx, draftID); err != nil {
		return err
	}
	var state string
	var expiryNS int64
	if err := tx.QueryRowContext(ctx, s.rebind("SELECT state, expires_at_ns FROM customer_drafts WHERE id = ?"+s.forUpdateClause()), draftID).Scan(&state, &expiryNS); err != nil {
		return err
	}
	now := s.AuthoritativeNow()
	expiry := time.Unix(0, expiryNS).UTC()
	if state != DraftStateActive || !expiry.After(now) {
		return ErrDraftExpired
	}
	if err := work(tx, now, expiry); err != nil {
		return err
	}
	return tx.Commit()
}

// ClaimDirectUpload uses the hash of the grant as its immutable attempt identifier.
// The joined draft document supplies the scope and declared byte limit.
func (s *Store) ClaimDirectUpload(ctx context.Context, attemptID string) (*DraftDocument, error) {
	var draftID string
	if err := s.db.QueryRowContext(ctx, s.rebind("SELECT draft_id FROM draft_upload_attempts WHERE attempt_id = ?"), attemptID).Scan(&draftID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftDocumentNotFound
		}
		return nil, err
	}
	var doc *DraftDocument
	err := s.withUploadDraft(ctx, draftID, func(tx *sql.Tx, now, expiry time.Time) error {
		deadline := now.Add(DirectUploadLease)
		if deadline.After(expiry) {
			deadline = expiry
		}
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents SET worker_lease_id = ?, lease_expires_at_ns = ?, updated_at_ns = ?
WHERE draft_id = ? AND current_attempt_id = ? AND state = 'UPLOADING'
  AND worker_lease_id = '' AND token_expires_at_ns > ?`),
			attemptID, deadline.UnixNano(), now.UnixNano(), draftID, attemptID, now.UnixNano())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return ErrDraftDocumentConflict
		}
		doc, err = scanDraftDocument(tx.QueryRowContext(ctx, s.rebind(draftDocSelectCols+" WHERE draft_id = ? AND current_attempt_id = ?"), draftID, attemptID))
		return err
	})
	if err != nil {
		return nil, err
	}
	return doc, nil
}

// StageDirectUpload records the digest before the storage write. The attempt ledger
// retains the exact object key if the process dies before publishing verification.
func (s *Store) StageDirectUpload(ctx context.Context, doc *DraftDocument, sha string) error {
	return s.withUploadDraft(ctx, doc.DraftID, func(tx *sql.Tx, now, _ time.Time) error {
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents SET expected_sha256 = ?, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND state = 'UPLOADING'
  AND worker_lease_id = ? AND lease_expires_at_ns > ?`),
			sha, now.UnixNano(), doc.ID, doc.DraftID, doc.CurrentAttemptID, doc.CurrentAttemptID, now.UnixNano())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			return ErrDraftDocumentConflict
		}
		return err
	})
}

// RotateDirectUpload fences the previous attempt and registers a new immutable
// key in the same transaction. A live claim cannot be displaced.
func (s *Store) RotateDirectUpload(ctx context.Context, old, next *DraftDocument) error {
	return s.withUploadDraft(ctx, old.DraftID, func(tx *sql.Tx, now, expiry time.Time) error {
		expiry = minTime(next.TokenExpiresAt, expiry)
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_documents
SET current_attempt_id = ?, object_key = ?, expected_sha256 = '', token_expires_at_ns = ?,
    cleanup_horizon_at_ns = ?, worker_lease_id = '', lease_expires_at_ns = 0, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND state = 'UPLOADING'
  AND (worker_lease_id = '' OR lease_expires_at_ns <= ?)`),
			next.CurrentAttemptID, next.ObjectKey, expiry.UnixNano(), next.CleanupHorizonAt.UnixNano(), now.UnixNano(),
			old.ID, old.DraftID, old.CurrentAttemptID, now.UnixNano())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrDraftDocumentConflict
		}
		if _, err := tx.ExecContext(ctx, s.rebind("UPDATE draft_upload_attempts SET state = 'FAILED', updated_at_ns = ? WHERE attempt_id = ?"), now.UnixNano(), old.CurrentAttemptID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.rebind(`
INSERT INTO draft_upload_attempts (attempt_id, document_id, draft_id, object_key, state, token_expires_at_ns,
cleanup_horizon_at_ns, created_at_ns, updated_at_ns) VALUES (?, ?, ?, ?, 'SIGNED', ?, ?, ?, ?)`),
			next.CurrentAttemptID, old.ID, old.DraftID, next.ObjectKey, expiry.UnixNano(), next.CleanupHorizonAt.UnixNano(), now.UnixNano(), now.UnixNano())
		return err
	})
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// ReleaseInterruptedDirectUpload ends only the lease for a body that never reached storage.
func (s *Store) ReleaseInterruptedDirectUpload(ctx context.Context, doc *DraftDocument) {
	now := s.AuthoritativeNow().UnixNano()
	_, _ = s.db.ExecContext(ctx, s.rebind(`
UPDATE draft_documents SET lease_expires_at_ns = ?, updated_at_ns = ?
WHERE id = ? AND draft_id = ? AND current_attempt_id = ? AND worker_lease_id = ?
  AND state = 'UPLOADING' AND expected_sha256 = ''`),
		now, now, doc.ID, doc.DraftID, doc.CurrentAttemptID, doc.CurrentAttemptID)
}

func (s *Store) ListInterruptedDirectUploads(ctx context.Context, limit int) ([]DraftDocument, error) {
	now := s.AuthoritativeNow().UnixNano()
	rows, err := s.db.QueryContext(ctx, s.rebind(draftDocSelectCols+`
WHERE state = 'UPLOADING' AND worker_lease_id <> '' AND expected_sha256 <> ''
 AND current_attempt_id IN (SELECT attempt_id FROM draft_upload_attempts WHERE next_retry_at_ns <= ?)
 AND current_attempt_id LIKE 'att!_direct!_%' ESCAPE '!' AND lease_expires_at_ns <= ?
 AND draft_id IN (SELECT id FROM customer_drafts WHERE state = 'ACTIVE' AND expires_at_ns > ?)
ORDER BY lease_expires_at_ns LIMIT ?`), now, now, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs []DraftDocument
	for rows.Next() {
		doc, err := scanDraftDocument(rows)
		if err != nil {
			return nil, err
		}
		docs = append(docs, *doc)
	}
	return docs, rows.Err()
}
