-- XeroxGo Migration: Durable Customer Document Storage (Package D2.1)
-- Adds durable artifact ownership tracking (document_artifacts) and fenced conversion
-- lease/object-key columns, enforcing Package S RLS and browser-role privilege restrictions.

BEGIN;

CREATE TABLE IF NOT EXISTS document_artifacts (
    object_key TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('ORDER_JOB_PDF', 'CONVERSION_SOURCE', 'CONVERSION_RESULT')),
    owner_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('STAGING', 'AVAILABLE', 'DELETE_PENDING', 'DELETED')),
    size_bytes BIGINT NOT NULL DEFAULT 0 CHECK (size_bytes >= 0 AND size_bytes <= 50000000),
    sha256_checksum TEXT NOT NULL DEFAULT '',
    operation_id TEXT NOT NULL DEFAULT '',
    lease_expires_at_ns BIGINT NOT NULL DEFAULT 0,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL,
    next_retry_at_ns BIGINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_document_artifacts_owner ON document_artifacts(owner_id, kind);
CREATE INDEX IF NOT EXISTS idx_document_artifacts_state_retry ON document_artifacts(state, next_retry_at_ns);
CREATE INDEX IF NOT EXISTS idx_document_artifacts_staging_lease ON document_artifacts(state, lease_expires_at_ns);

ALTER TABLE conversions ADD COLUMN IF NOT EXISTS source_object_key TEXT NOT NULL DEFAULT '';
ALTER TABLE conversions ADD COLUMN IF NOT EXISTS result_object_key TEXT NOT NULL DEFAULT '';
ALTER TABLE conversions ADD COLUMN IF NOT EXISTS attempt_id TEXT NOT NULL DEFAULT '';
ALTER TABLE conversions ADD COLUMN IF NOT EXISTS lease_expires_at_ns BIGINT NOT NULL DEFAULT 0;
ALTER TABLE conversions DROP COLUMN IF EXISTS input_path;
ALTER TABLE conversions DROP COLUMN IF EXISTS output_path;
ALTER TABLE conversions DROP COLUMN IF EXISTS attempt_seq;
ALTER TABLE conversions DROP COLUMN IF EXISTS worker_id;
CREATE INDEX IF NOT EXISTS idx_conversions_status_lease ON conversions(status, lease_expires_at_ns);

ALTER TABLE document_artifacts ENABLE ROW LEVEL SECURITY;

DO $$
BEGIN
    REVOKE ALL ON TABLE document_artifacts FROM PUBLIC;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE document_artifacts FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE document_artifacts FROM authenticated;
    END IF;
END $$;

COMMIT;
