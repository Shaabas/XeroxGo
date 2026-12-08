package store

import (
	"context"
	"database/sql"
	"time"
)

const draftSourcePDFSchema = `
CREATE TABLE IF NOT EXISTS draft_source_pdfs (
 document_id TEXT PRIMARY KEY REFERENCES draft_documents(id) ON DELETE CASCADE,
 object_key TEXT NOT NULL UNIQUE,
 size_bytes BIGINT NOT NULL CHECK (size_bytes > 0 AND size_bytes <= 50000000),
 sha256 TEXT NOT NULL,
 page_count INTEGER NOT NULL CHECK (page_count > 0)
);
`

type DraftSourcePDF struct {
	Key   string
	Size  int64
	SHA   string
	Pages int
}

func (s *Store) GetDraftSourcePDF(ctx context.Context, draftID, docID string) (*DraftSourcePDF, error) {
	var p DraftSourcePDF
	err := s.db.QueryRowContext(ctx, s.rebind(`
SELECT p.object_key,p.size_bytes,p.sha256,p.page_count
FROM draft_source_pdfs p
JOIN draft_documents doc ON doc.id=p.document_id
JOIN customer_drafts d ON d.id=doc.draft_id
WHERE doc.id=? AND d.id=? AND doc.state=? AND d.state=? AND d.expires_at_ns>?
`), docID, draftID, DraftDocStateVerifiedSource, DraftStateActive, s.AuthoritativeNow().UnixNano()).Scan(&p.Key, &p.Size, &p.SHA, &p.Pages)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// AuthorizeDraftSourcePDFCleanup releases only converted copies. Original draft
// uploads remain subject to the signed upload authorization retention window.
func (s *Store) AuthorizeDraftSourcePDFCleanup(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts SET state=?,updated_at_ns=?
WHERE kind=? AND state=? AND object_key IN (
 SELECT p.object_key FROM draft_source_pdfs p
 JOIN draft_documents doc ON doc.id=p.document_id
 JOIN customer_drafts d ON d.id=doc.draft_id
 WHERE p.object_key<>doc.object_key AND (doc.state<>? OR d.state<>? OR d.expires_at_ns<=?)
)
`), ArtifactStateDeletePending, now.UnixNano(), ArtifactKindConversionResult, ArtifactStateAvailable, DraftDocStateVerifiedSource, DraftStateActive, now.UnixNano())
	return err
}

func (s *Store) publishDraftSourcePDF(ctx context.Context, tx *sql.Tx, docID, originalKey, lease string, p DraftSourcePDF, now int64) error {
	if p.Key != originalKey {
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts SET state=?,lease_expires_at_ns=0,updated_at_ns=?
WHERE object_key=? AND kind=? AND owner_id=? AND operation_id=? AND state=? AND lease_expires_at_ns>? AND size_bytes=? AND sha256_checksum=?
`), ArtifactStateAvailable, now, p.Key, ArtifactKindConversionResult, docID, lease, ArtifactStateStaging, now, p.Size, p.SHA)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrDraftVerificationFenced
		}
	}
	_, err := tx.ExecContext(ctx, s.rebind("INSERT INTO draft_source_pdfs(document_id,object_key,size_bytes,sha256,page_count) VALUES (?,?,?,?,?)"), docID, p.Key, p.Size, p.SHA, p.Pages)
	return err
}
