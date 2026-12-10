-- Phase 2C: Explicit artifact identity and source page count on order_documents,
-- plus TRANSFERRED state support for draft_upload_attempts.

ALTER TABLE order_documents ADD COLUMN IF NOT EXISTS object_key TEXT NOT NULL DEFAULT '';
ALTER TABLE order_documents ADD COLUMN IF NOT EXISTS source_page_count INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_order_documents_object_key ON order_documents (object_key) WHERE object_key <> '';

ALTER TABLE draft_upload_attempts DROP CONSTRAINT IF EXISTS draft_upload_attempts_state_check;
ALTER TABLE draft_upload_attempts ADD CONSTRAINT draft_upload_attempts_state_check
    CHECK (state IN ('SIGNED', 'VERIFYING', 'VERIFIED_SOURCE', 'TRANSFERRED', 'FAILED', 'REVOKED', 'EXPIRED', 'DELETED'));
