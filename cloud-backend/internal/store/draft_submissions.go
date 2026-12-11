package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const draftSubmissionSchema = `CREATE TABLE IF NOT EXISTS draft_submissions (
 id TEXT PRIMARY KEY,
 draft_id TEXT NOT NULL REFERENCES customer_drafts(id),
 request_key TEXT NOT NULL,
 payload TEXT NOT NULL,
 documents TEXT NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('PROCESSING','ACCEPTED','FAILED')),
 lease TEXT NOT NULL DEFAULT '',
 lease_until_ns BIGINT NOT NULL DEFAULT 0,
 result TEXT NOT NULL DEFAULT '',
 failure TEXT NOT NULL DEFAULT '',
 created_at_ns BIGINT NOT NULL,
 UNIQUE(draft_id, request_key)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_draft_submissions_active ON draft_submissions(draft_id) WHERE state IN ('PROCESSING','ACCEPTED');
CREATE INDEX IF NOT EXISTS idx_draft_submissions_claim ON draft_submissions(lease_until_ns, created_at_ns) WHERE state='PROCESSING';`

var ErrDraftSubmissionConflict = errors.New("draft submission conflict")

type DraftSubmission struct {
	ID          string
	DraftID     string
	Key         string
	Payload     string
	State       string
	Lease       string
	Result      string
	Failure     string
	FailureCode string
	Documents   []string
}

type structuredSubmissionFailure struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

const submissionColumns = "id, draft_id, request_key, payload, state, lease, result, failure, documents"

func scanSubmission(row interface{ Scan(...any) error }) (*DraftSubmission, error) {
	var sub DraftSubmission
	var docs string
	var rawFailure string
	if err := row.Scan(&sub.ID, &sub.DraftID, &sub.Key, &sub.Payload, &sub.State, &sub.Lease, &sub.Result, &rawFailure, &docs); err != nil {
		return nil, err
	}
	if len(rawFailure) > 0 && rawFailure[0] == '{' {
		var sf structuredSubmissionFailure
		if err := json.Unmarshal([]byte(rawFailure), &sf); err == nil && sf.Message != "" {
			sub.Failure = sf.Message
			sub.FailureCode = sf.Code
		} else {
			sub.Failure = rawFailure
		}
	} else {
		sub.Failure = rawFailure
	}
	return &sub, json.Unmarshal([]byte(docs), &sub.Documents)
}

func (s *Store) GetDraftSubmission(ctx context.Context, draftID, id string) (*DraftSubmission, error) {
	return scanSubmission(s.db.QueryRowContext(ctx, s.rebind("SELECT "+submissionColumns+" FROM draft_submissions WHERE draft_id=? AND id=?"), draftID, id))
}

var ErrDraftSubmissionTooLarge = errors.New("combined order documents exceed 50 MB")

func (s *Store) checkSubmissionSources(ctx context.Context, tx *sql.Tx, draftID string, docs []string) error {
	var total int64
	for _, id := range docs {
		var state string
		var bytes int64
		err := tx.QueryRowContext(ctx, s.rebind(`SELECT state,
COALESCE((SELECT size_bytes FROM draft_source_pdfs WHERE document_id=draft_documents.id), 0)
FROM draft_documents WHERE draft_id=? AND id=?`+s.forUpdateClause()), draftID, id).Scan(&state, &bytes)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != DraftDocStateVerifiedSource || bytes <= 0)) {
			return ErrDraftSubmissionConflict
		}
		if err != nil {
			return err
		}
		total += bytes
		if total > 50_000_000 {
			return ErrDraftSubmissionTooLarge
		}
	}
	return nil
}

func (s *Store) checkSubmissionDraft(ctx context.Context, tx *sql.Tx, id string) error {
	var state string
	var expiry int64
	err := tx.QueryRowContext(ctx, s.rebind("SELECT state, expires_at_ns FROM customer_drafts WHERE id=?"+s.forUpdateClause()), id).Scan(&state, &expiry)
	if err != nil {
		return err
	}
	if state != DraftStateActive || expiry <= s.AuthoritativeNow().UnixNano() {
		return ErrDraftExpired
	}
	return nil
}

func (s *Store) SubmitDraft(ctx context.Context, sub DraftSubmission) (*DraftSubmission, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.acquireDraftLockTx(ctx, tx, sub.DraftID); err != nil {
		return nil, err
	}
	if err = s.checkSubmissionDraft(ctx, tx, sub.DraftID); err != nil {
		return nil, err
	}
	old, err := scanSubmission(tx.QueryRowContext(ctx, s.rebind("SELECT "+submissionColumns+" FROM draft_submissions WHERE draft_id=? AND request_key=?"), sub.DraftID, sub.Key))
	if err == nil {
		if old.Payload != sub.Payload {
			return nil, ErrDraftSubmissionConflict
		}
		return old, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, s.rebind("SELECT EXISTS(SELECT 1 FROM draft_submissions WHERE draft_id=? AND state IN ('PROCESSING','ACCEPTED'))"), sub.DraftID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrDraftSubmissionConflict
	}
	if err = s.checkSubmissionSources(ctx, tx, sub.DraftID, sub.Documents); err != nil {
		return nil, err
	}
	docs, err := json.Marshal(sub.Documents)
	if err != nil {
		return nil, err
	}
	sub.State = "PROCESSING"
	if _, err = tx.ExecContext(ctx, s.rebind("INSERT INTO draft_submissions (id,draft_id,request_key,payload,documents,state,created_at_ns) VALUES (?,?,?,?,?,?,?)"), sub.ID, sub.DraftID, sub.Key, sub.Payload, string(docs), sub.State, s.AuthoritativeNow().UnixNano()); err != nil {
		return nil, err
	}
	return &sub, tx.Commit()
}

func (s *Store) ClaimDraftSubmission(ctx context.Context, lease string, duration time.Duration) (*DraftSubmission, error) {
	now := s.AuthoritativeNow()
	row := s.db.QueryRowContext(ctx, s.rebind(`UPDATE draft_submissions SET lease=?, lease_until_ns=?
 WHERE id=(SELECT sub.id FROM draft_submissions sub JOIN customer_drafts d ON d.id=sub.draft_id
 WHERE sub.state='PROCESSING' AND sub.lease_until_ns<=? AND d.state=? AND d.expires_at_ns>?
 ORDER BY sub.created_at_ns,sub.id LIMIT 1)
 AND state='PROCESSING' AND lease_until_ns<=? RETURNING `+submissionColumns),
		lease, now.Add(duration).UnixNano(), now.UnixNano(), DraftStateActive, now.UnixNano(), now.UnixNano())
	sub, err := scanSubmission(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sub, err
}

func (s *Store) FailDraftSubmission(ctx context.Context, sub *DraftSubmission, code, reason string) error {
	encoded := reason
	if code != "" {
		if raw, err := json.Marshal(structuredSubmissionFailure{Code: code, Message: reason}); err == nil {
			encoded = string(raw)
		}
	}
	_, err := s.db.ExecContext(ctx, s.rebind("UPDATE draft_submissions SET state='FAILED',failure=? WHERE id=? AND lease=? AND lease_until_ns>? AND state='PROCESSING'"), encoded, sub.ID, sub.Lease, s.AuthoritativeNow().UnixNano())
	return err
}

type transferDocRecord struct {
	docID        string
	attemptID    string
	docObjectKey string
	srcKey       string
	srcSize      int64
	srcSHA       string
}

func isValidHexSHA256(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (s *Store) FinalizeDraftSubmission(ctx context.Context, sub *DraftSubmission, order Order, stock int, operation string, keys map[string]string, pinValidity time.Duration) error {
	if strings.TrimSpace(operation) == "" {
		return errors.New("operationID is required")
	}
	var transfers []transferDocRecord
	beforeReserve := func(ctx context.Context, tx *sql.Tx, ord *Order) error {
		if err := s.acquireDraftLockTx(ctx, tx, sub.DraftID); err != nil {
			return err
		}
		if err := s.checkSubmissionDraft(ctx, tx, sub.DraftID); err != nil {
			return err
		}
		current, err := scanSubmission(tx.QueryRowContext(ctx, s.rebind("SELECT "+submissionColumns+" FROM draft_submissions WHERE id=? AND draft_id=? AND state='PROCESSING' AND lease=? AND lease_until_ns>?"+s.forUpdateClause()), sub.ID, sub.DraftID, sub.Lease, s.AuthoritativeNow().UnixNano()))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDraftSubmissionConflict
		}
		if err != nil {
			return err
		}
		if len(current.Documents) == 0 || len(current.Documents) != len(ord.Documents) {
			return ErrDraftSubmissionConflict
		}

		transfers = make([]transferDocRecord, 0, len(current.Documents))
		seenKeys := make(map[string]bool, len(current.Documents))
		var totalBytes int64
		for i, docID := range current.Documents {
			ordDoc := &ord.Documents[i]
			if keys != nil {
				if k := strings.TrimSpace(keys[ordDoc.JobID]); k != "" {
					if strings.TrimSpace(ordDoc.ObjectKey) == "" {
						ordDoc.ObjectKey = k
					} else if strings.TrimSpace(ordDoc.ObjectKey) != k {
						return ErrDraftSubmissionConflict
					}
				}
			}
			var docState, currentAttID, docObjKey, docActualSHA, srcKey, srcSHA string
			var docActualSize, srcSize int64
			var srcPages int
			err := tx.QueryRowContext(ctx, s.rebind(`
SELECT d.state, d.current_attempt_id, d.object_key, d.actual_size_bytes, d.actual_sha256,
       p.object_key, p.size_bytes, p.sha256, p.page_count
FROM draft_documents d
JOIN draft_source_pdfs p ON p.document_id = d.id
WHERE d.draft_id = ? AND d.id = ?`+s.forUpdateClause()+`;
`), sub.DraftID, docID).Scan(&docState, &currentAttID, &docObjKey, &docActualSize, &docActualSHA, &srcKey, &srcSize, &srcSHA, &srcPages)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && docState != DraftDocStateVerifiedSource) {
				return ErrDraftSubmissionConflict
			}
			if err != nil {
				return err
			}
			srcKey = strings.TrimSpace(srcKey)
			docObjKey = strings.TrimSpace(docObjKey)
			srcSHA = strings.TrimSpace(srcSHA)
			if currentAttID == "" || srcKey == "" || srcSize <= 0 || srcSize > 50_000_000 || srcPages <= 0 || !isValidHexSHA256(srcSHA) {
				return ErrDraftSubmissionConflict
			}
			if srcKey != strings.TrimSpace(ordDoc.ObjectKey) ||
				!strings.EqualFold(srcSHA, strings.TrimSpace(ordDoc.SHA256Checksum)) ||
				srcPages != ordDoc.SourcePageCount {
				return ErrDraftSubmissionConflict
			}
			if srcKey == docObjKey {
				if docActualSize != srcSize || !isValidHexSHA256(docActualSHA) || !strings.EqualFold(strings.TrimSpace(docActualSHA), srcSHA) {
					return ErrDraftSubmissionConflict
				}
				var attState string
				var attDeletedNS int64
				if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT state, object_deleted_at_ns
FROM draft_upload_attempts
WHERE attempt_id = ? AND document_id = ? AND draft_id = ? AND object_key = ?`+s.forUpdateClause()+`;
`), currentAttID, docID, sub.DraftID, srcKey).Scan(&attState, &attDeletedNS); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return ErrDraftSubmissionConflict
					}
					return err
				}
				if attState != DraftDocStateVerifiedSource || attDeletedNS != 0 {
					return ErrDraftSubmissionConflict
				}
			}
			if seenKeys[srcKey] {
				return ErrDraftSubmissionConflict
			}
			seenKeys[srcKey] = true
			totalBytes += srcSize
			if totalBytes > 50_000_000 {
				return ErrDraftSubmissionTooLarge
			}
			transfers = append(transfers, transferDocRecord{
				docID:        docID,
				attemptID:    currentAttID,
				docObjectKey: strings.TrimSpace(docObjKey),
				srcKey:       srcKey,
				srcSize:      srcSize,
				srcSHA:       strings.TrimSpace(srcSHA),
			})
		}

		now := s.AuthoritativeNow()
		ord.CreatedAt = now
		ord.UpdatedAt = now
		ord.PINExpiresAt = now.Add(pinValidity)
		return nil
	}
	return s.createOrderWithHook(ctx, order, stock, beforeReserve, func(ctx context.Context, tx *sql.Tx, ord Order) error {
		if err := s.checkSubmissionDraft(ctx, tx, sub.DraftID); err != nil {
			return err
		}
		nowNS := s.AuthoritativeNow().UTC().UnixNano()
		for _, tr := range transfers {
			if tr.srcKey == tr.docObjectKey {
				// Original uploaded PDF: transfer VERIFIED_SOURCE attempt out of draft cleanup and register order artifact.
				resAtt, err := tx.ExecContext(ctx, s.rebind(`
UPDATE draft_upload_attempts
SET state = ?, updated_at_ns = ?
WHERE attempt_id = ? AND document_id = ? AND draft_id = ? AND object_key = ?
  AND object_deleted_at_ns = 0 AND state = ?;
`), DraftAttemptStateTransferred, nowNS, tr.attemptID, tr.docID, sub.DraftID, tr.srcKey, DraftDocStateVerifiedSource)
				if err != nil {
					return fmt.Errorf("transfer draft attempt %q: %w", tr.attemptID, err)
				}
				if n, rErr := resAtt.RowsAffected(); rErr != nil {
					return rErr
				} else if n != 1 {
					return ErrDraftSubmissionConflict
				}

				if _, err := tx.ExecContext(ctx, s.rebind(`
INSERT INTO document_artifacts (
    object_key, kind, owner_id, state, size_bytes, sha256_checksum,
    operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, 0);
`), tr.srcKey, ArtifactKindOrderJobPDF, ord.OrderID, ArtifactStateAvailable, tr.srcSize, tr.srcSHA, operation, nowNS, nowNS); err != nil {
					return fmt.Errorf("%w: register transferred source artifact %q: %v", ErrArtifactConflict, tr.srcKey, err)
				}
			} else {
				// Converted Office/image PDF: transfer existing AVAILABLE CONVERSION_RESULT artifact to order ownership.
				resArt, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET kind = ?, owner_id = ?, state = ?, operation_id = ?, lease_expires_at_ns = 0, updated_at_ns = ?, next_retry_at_ns = 0
WHERE object_key = ? AND owner_id = ? AND kind = ? AND state = ? AND size_bytes = ? AND LOWER(sha256_checksum) = LOWER(?);
`), ArtifactKindOrderJobPDF, ord.OrderID, ArtifactStateAvailable, operation, nowNS,
					tr.srcKey, tr.docID, ArtifactKindConversionResult, ArtifactStateAvailable, tr.srcSize, tr.srcSHA)
				if err != nil {
					return fmt.Errorf("transfer conversion artifact %q: %w", tr.srcKey, err)
				}
				if n, rErr := resArt.RowsAffected(); rErr != nil {
					return rErr
				} else if n != 1 {
					return fmt.Errorf("%w: conversion artifact %q for document %q is missing or invalid", ErrArtifactConflict, tr.srcKey, tr.docID)
				}
			}
		}

		result, err := json.Marshal(ord)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, s.rebind("UPDATE draft_submissions SET state='ACCEPTED',result=?,lease='',lease_until_ns=0 WHERE id=? AND draft_id=? AND lease=? AND lease_until_ns>? AND state='PROCESSING'"), string(result), sub.ID, sub.DraftID, sub.Lease, s.AuthoritativeNow().UnixNano())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrDraftSubmissionConflict
		}
		return nil
	})
}
