-- XeroxGo Migration: Unified Staff Authentication and Kiosk Registry (Package C1)
-- Controlled one-time cutover from admin_users / admin_sessions to
-- staff_users, staff_sessions, kiosks, and attendant_kiosks.
--
-- IMPORTANT: Do NOT run automatically against production without review.

BEGIN;

CREATE TABLE IF NOT EXISTS staff_users (
    username TEXT PRIMARY KEY,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('ADMIN', 'ATTENDANT')),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS staff_sessions (
    token_hash TEXT PRIMARY KEY,
    username TEXT NOT NULL REFERENCES staff_users(username) ON DELETE CASCADE,
    expires_at_ns BIGINT NOT NULL,
    created_at_ns BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_staff_sessions_username ON staff_sessions (username);
CREATE INDEX IF NOT EXISTS idx_staff_sessions_expires ON staff_sessions (expires_at_ns);

CREATE TABLE IF NOT EXISTS kiosks (
    kiosk_id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    location TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    created_at_ns BIGINT NOT NULL DEFAULT 0,
    updated_at_ns BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS attendant_kiosks (
    username TEXT NOT NULL REFERENCES staff_users(username) ON DELETE CASCADE,
    kiosk_id TEXT NOT NULL REFERENCES kiosks(kiosk_id) ON DELETE CASCADE,
    created_at_ns BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (username, kiosk_id)
);
CREATE INDEX IF NOT EXISTS idx_attendant_kiosks_kiosk ON attendant_kiosks (kiosk_id);

-- Preserve existing administrator account(s) and password hash(es)
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.tables
        WHERE table_schema = current_schema() AND table_name = 'admin_users'
    ) THEN
        INSERT INTO staff_users (username, password_hash, role, enabled, created_at_ns, updated_at_ns)
        SELECT username, password_hash, 'ADMIN', 1, created_at_ns, updated_at_ns
        FROM admin_users
        ON CONFLICT (username) DO NOTHING;
    END IF;
END $$;

-- Revoke all old sessions and drop superseded authentication tables
DROP TABLE IF EXISTS admin_sessions;
DROP TABLE IF EXISTS admin_users;

-- Restrict direct browser client role access
ALTER TABLE staff_users ENABLE ROW LEVEL SECURITY;
ALTER TABLE staff_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE kiosks ENABLE ROW LEVEL SECURITY;
ALTER TABLE attendant_kiosks ENABLE ROW LEVEL SECURITY;

DO $$
BEGIN
    REVOKE ALL ON TABLE staff_users, staff_sessions, kiosks, attendant_kiosks FROM PUBLIC;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon') THEN
        REVOKE ALL ON TABLE staff_users, staff_sessions, kiosks, attendant_kiosks FROM anon;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated') THEN
        REVOKE ALL ON TABLE staff_users, staff_sessions, kiosks, attendant_kiosks FROM authenticated;
    END IF;
END $$;

COMMIT;
