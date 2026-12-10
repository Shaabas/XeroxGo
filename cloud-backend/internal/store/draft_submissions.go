package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

func (s *Store) FinalizeDraftSubmission(ctx context.Context, sub *DraftSubmission, order Order, stock int, operation string, keys map[string]string, pinValidity time.Duration) error {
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
		if err := s.checkSubmissionSources(ctx, tx, sub.DraftID, current.Documents); err != nil {
			return err
		}
		now := s.AuthoritativeNow()
		ord.CreatedAt = now
		ord.UpdatedAt = now
		ord.PINExpiresAt = now.Add(pinValidity)
		return nil
	}
	return s.createOrderWithArtifacts(ctx, order, stock, operation, keys, beforeReserve, func(ctx context.Context, tx *sql.Tx, ord Order) error {
		if err := s.checkSubmissionDraft(ctx, tx, sub.DraftID); err != nil {
			return err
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
