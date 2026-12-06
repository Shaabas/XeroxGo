-- XeroxGo Migration: Attendant Maintenance Control (Package C2)
-- Creates durable per-kiosk maintenance state integrated with kiosks registry
-- and enforces Package S RLS + browser-role privilege restrictions.

BEGIN;

CREATE TABLE IF NOT EXISTS kiosk_maintenance (
    kiosk_id TEXT PRIMARY KEY REFERENCES kiosks(kiosk_id) ON DELETE CASCADE,
    session_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'NONE' CHECK (state IN ('NONE', 'STARTING', 'ACTIVE', 'ENDING', 'RELEASE_PENDING', 'START_UNCERTAIN', 'END_UNCERTAIN')),
    op_id TEXT NOT NULL DEFAULT '',
    started_by TEXT NOT NULL DEFAULT '',
    start_inventory_seq BIGINT NOT NULL DEFAULT 0,
    last_calibrated_seq BIGINT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    started_at_ns BIGINT NOT NULL DEFAULT 0,
    updated_at_ns BIGINT NOT NULL DEFAULT 0
);

ALTER TABLE kiosk_maintenance ENABLE ROW LEVEL SECURITY;

DO $$
BEGIN
    REVOKE ALL ON TABLE kiosk_maintenance FROM PUBLIC;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE kiosk_maintenance FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE kiosk_maintenance FROM authenticated;
    END IF;
END $$;

COMMIT;
