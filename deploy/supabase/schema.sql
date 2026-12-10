-- XeroxGo Supabase PostgreSQL Schema
-- Canonical idempotent table definitions for orders, print configs, pricing tiers, ads, conversions, and job progress.

BEGIN;

CREATE TABLE IF NOT EXISTS orders (
    order_id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL,
    kiosk_id TEXT NOT NULL,
    display_code TEXT NOT NULL,
    status TEXT NOT NULL,
    price_paise BIGINT NOT NULL CHECK (price_paise >= 0),
    total_pages INTEGER NOT NULL DEFAULT 0,
    total_sheets INTEGER NOT NULL DEFAULT 0,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL,
    pin_expires_at_ns BIGINT NOT NULL DEFAULT 0,
    claim_token TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_orders_kiosk_pin ON orders (kiosk_id, display_code, status);
CREATE INDEX IF NOT EXISTS idx_orders_job_id ON orders (job_id);

CREATE TABLE IF NOT EXISTS order_documents (
    job_id TEXT PRIMARY KEY,
    order_id TEXT NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    document_index INTEGER NOT NULL CHECK (document_index >= 0),
    original_filename TEXT NOT NULL,
    download_url TEXT NOT NULL,
    object_key TEXT NOT NULL DEFAULT '',
    sha256_checksum TEXT NOT NULL,
    source_page_count INTEGER NOT NULL DEFAULT 0,
    total_pages INTEGER NOT NULL CHECK (total_pages > 0),
    total_sheets INTEGER NOT NULL CHECK (total_sheets > 0),
    copies INTEGER NOT NULL CHECK (copies > 0),
    duplex TEXT NOT NULL,
    color_mode TEXT NOT NULL DEFAULT 'BW',
    page_range TEXT NOT NULL DEFAULT '',
    orientation TEXT NOT NULL DEFAULT 'AUTO',
    pages_per_sheet INTEGER NOT NULL DEFAULT 1,
    price_paise BIGINT NOT NULL CHECK (price_paise >= 0),
    status TEXT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL,
    UNIQUE(order_id, document_index)
);
CREATE INDEX IF NOT EXISTS idx_order_documents_order ON order_documents (order_id, document_index);
CREATE UNIQUE INDEX IF NOT EXISTS idx_order_documents_object_key ON order_documents (object_key) WHERE object_key <> '';

CREATE TABLE IF NOT EXISTS pin_reservations (
    kiosk_id TEXT NOT NULL,
    pin TEXT NOT NULL,
    order_id TEXT NOT NULL,
    expires_at_ns BIGINT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    PRIMARY KEY (kiosk_id, pin)
);
CREATE INDEX IF NOT EXISTS idx_pin_reservations_order ON pin_reservations (order_id);
CREATE INDEX IF NOT EXISTS idx_pin_reservations_expiry ON pin_reservations (kiosk_id, expires_at_ns);

CREATE TABLE IF NOT EXISTS pin_rate_limits (
    kiosk_id TEXT PRIMARY KEY,
    failed_attempts INTEGER NOT NULL DEFAULT 0,
    first_failure_ns BIGINT NOT NULL DEFAULT 0,
    last_failure_ns BIGINT NOT NULL DEFAULT 0,
    blocked_until_ns BIGINT NOT NULL DEFAULT 0,
    updated_at_ns BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS print_configs (
    order_id TEXT PRIMARY KEY REFERENCES orders(order_id) ON DELETE CASCADE,
    download_url TEXT NOT NULL,
    object_key TEXT NOT NULL DEFAULT '',
    sha256_checksum TEXT NOT NULL,
    source_page_count INTEGER NOT NULL DEFAULT 0,
    total_pages INTEGER NOT NULL CHECK (total_pages > 0),
    total_sheets INTEGER NOT NULL CHECK (total_sheets > 0),
    copies INTEGER NOT NULL CHECK (copies > 0),
    duplex TEXT NOT NULL,
    start_from_page INTEGER NOT NULL CHECK (start_from_page >= 1),
    color_mode TEXT NOT NULL DEFAULT 'BW'
);

CREATE TABLE IF NOT EXISTS pricing (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    price_per_sheet_paise BIGINT NOT NULL CHECK (price_per_sheet_paise > 0),
    bw_price_per_sheet_paise BIGINT NOT NULL DEFAULT 200 CHECK (bw_price_per_sheet_paise > 0),
    color_price_per_sheet_paise BIGINT NOT NULL DEFAULT 1000 CHECK (color_price_per_sheet_paise > 0),
    bw_simplex_price_paise BIGINT NOT NULL DEFAULT 200 CHECK (bw_simplex_price_paise > 0),
    bw_duplex_price_paise BIGINT NOT NULL DEFAULT 150 CHECK (bw_duplex_price_paise > 0),
    color_simplex_price_paise BIGINT NOT NULL DEFAULT 1000 CHECK (color_simplex_price_paise > 0),
    color_duplex_price_paise BIGINT NOT NULL DEFAULT 750 CHECK (color_duplex_price_paise > 0),
    color_enabled INTEGER NOT NULL DEFAULT 0,
    updated_at_ns BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS pricing_tiers (
    id TEXT PRIMARY KEY,
    min_pages INTEGER NOT NULL CHECK (min_pages > 0),
    max_pages INTEGER NOT NULL CHECK (max_pages >= min_pages),
    bw_discount_percent NUMERIC(5,2) NOT NULL DEFAULT 0.0 CHECK (bw_discount_percent >= 0 AND bw_discount_percent <= 100),
    color_discount_percent NUMERIC(5,2) NOT NULL DEFAULT 0.0 CHECK (color_discount_percent >= 0 AND color_discount_percent <= 100),
    updated_at_ns BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS payment_webhooks (
    webhook_id TEXT PRIMARY KEY,
    received_at_ns BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS job_progress (
    job_id TEXT PRIMARY KEY,
    kiosk_id TEXT NOT NULL,
    status TEXT NOT NULL,
    pages_printed INTEGER NOT NULL CHECK (pages_printed >= 0),
    sheets_printed INTEGER NOT NULL CHECK (sheets_printed >= 0),
    error_reason TEXT NOT NULL DEFAULT '',
    timestamp_ns BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS ads (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    mobile_image_url TEXT NOT NULL DEFAULT '',
    kiosk_image_url TEXT NOT NULL DEFAULT '',
    link_url TEXT NOT NULL DEFAULT '',
    sort_order INTEGER NOT NULL DEFAULT 0,
    is_active INTEGER NOT NULL DEFAULT 1,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);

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

CREATE TABLE IF NOT EXISTS conversions (
    id TEXT PRIMARY KEY,
    token TEXT NOT NULL,
    original_filename TEXT NOT NULL,
    file_size BIGINT NOT NULL,
    status TEXT NOT NULL,
    error_message TEXT NOT NULL DEFAULT '',
    source_object_key TEXT NOT NULL DEFAULT '',
    result_object_key TEXT NOT NULL DEFAULT '',
    attempt_id TEXT NOT NULL DEFAULT '',
    lease_expires_at_ns BIGINT NOT NULL DEFAULT 0,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL,
    expires_at_ns BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_conversions_status_created ON conversions(status, created_at_ns);
CREATE INDEX IF NOT EXISTS idx_conversions_expires ON conversions(expires_at_ns);
CREATE INDEX IF NOT EXISTS idx_conversions_status_lease ON conversions(status, lease_expires_at_ns);

CREATE TABLE IF NOT EXISTS document_artifacts (
    object_key TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('ORDER_JOB_PDF', 'CONVERSION_SOURCE', 'CONVERSION_RESULT', 'AD_IMAGE')),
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

CREATE TABLE IF NOT EXISTS kiosk_sessions (
    session_id TEXT PRIMARY KEY,
    kiosk_id TEXT NOT NULL,
    order_id TEXT NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    status TEXT NOT NULL,
    price_paise BIGINT NOT NULL CHECK (price_paise >= 0),
    expires_at_ns BIGINT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kiosk_sessions_order_status ON kiosk_sessions (order_id, status);
CREATE INDEX IF NOT EXISTS idx_kiosk_sessions_kiosk ON kiosk_sessions (kiosk_id, status);
CREATE INDEX IF NOT EXISTS idx_kiosk_sessions_expiry ON kiosk_sessions (expires_at_ns);
CREATE UNIQUE INDEX IF NOT EXISTS idx_kiosk_sessions_active_order ON kiosk_sessions (order_id) WHERE status = 'PAYMENT_PENDING';

CREATE TABLE IF NOT EXISTS payments (
    payment_id TEXT PRIMARY KEY,
    order_id TEXT NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    kiosk_id TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    amount_paise BIGINT NOT NULL CHECK (amount_paise >= 0),
    status TEXT NOT NULL,
    provider TEXT NOT NULL,
    created_at_ns BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_payments_order ON payments (order_id);

CREATE TABLE IF NOT EXISTS dispatch_intents (
    job_id TEXT PRIMARY KEY,
    order_id TEXT NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    kiosk_id TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL,
    dispatched_at_ns BIGINT NOT NULL DEFAULT 0,
    acknowledged_at_ns BIGINT NOT NULL DEFAULT 0,
    retry_count INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_dispatch_intents_kiosk_status ON dispatch_intents (kiosk_id, status);
CREATE INDEX IF NOT EXISTS idx_dispatch_intents_order ON dispatch_intents (order_id);

CREATE TABLE IF NOT EXISTS payment_attempts (
    attempt_id TEXT PRIMARY KEY,
    order_id TEXT NOT NULL REFERENCES orders(order_id) ON DELETE CASCADE,
    kiosk_id TEXT NOT NULL,
    session_id TEXT NOT NULL REFERENCES kiosk_sessions(session_id) ON DELETE CASCADE,
    provider TEXT NOT NULL,
    provider_order_id TEXT NOT NULL DEFAULT '',
    provider_payment_id TEXT NOT NULL DEFAULT '',
    amount_paise BIGINT NOT NULL CHECK (amount_paise >= 0),
    currency TEXT NOT NULL DEFAULT 'INR',
    status TEXT NOT NULL,
    qr_payload TEXT NOT NULL DEFAULT '',
    qr_image_url TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL DEFAULT '',
    expires_at_ns BIGINT NOT NULL,
    created_at_ns BIGINT NOT NULL,
    updated_at_ns BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_payment_attempts_order ON payment_attempts (order_id);
CREATE INDEX IF NOT EXISTS idx_payment_attempts_session ON payment_attempts (session_id);
CREATE INDEX IF NOT EXISTS idx_payment_attempts_provider_order ON payment_attempts (provider, provider_order_id);
CREATE INDEX IF NOT EXISTS idx_payment_attempts_kiosk_status ON payment_attempts (kiosk_id, status);



CREATE TABLE IF NOT EXISTS portal_testing_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1))
);

-- -----------------------------------------------------------------------------
-- Security Hardening: Backend-Only Database Access (RLS + Privilege Revocation)
-- -----------------------------------------------------------------------------
DO $$
DECLARE
    v_tbl TEXT;
    v_role TEXT := current_user;
    v_has_anon BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon');
    v_has_authenticated BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated');
    v_tables CONSTANT TEXT[] := ARRAY[
        'orders',
        'order_documents',
        'pin_reservations',
        'pin_rate_limits',
        'print_configs',
        'pricing',
        'pricing_tiers',
        'payment_webhooks',
        'job_progress',
        'ads',
        'staff_users',
        'staff_sessions',
        'kiosks',
        'attendant_kiosks',
        'kiosk_maintenance',
        'conversions',
        'document_artifacts',
        'kiosk_sessions',
        'payments',
        'dispatch_intents',
        'payment_attempts',
        'portal_testing_settings'
    ];
BEGIN
    FOREACH v_tbl IN ARRAY v_tables LOOP
        IF EXISTS (
            SELECT 1 FROM pg_class c
            JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'public' AND c.relname = v_tbl AND c.relkind IN ('r', 'p')
        ) THEN
            EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', v_tbl);
            EXECUTE format('REVOKE ALL ON TABLE public.%I FROM PUBLIC', v_tbl);
            IF v_has_anon THEN
                EXECUTE format('REVOKE ALL ON TABLE public.%I FROM anon', v_tbl);
            END IF;
            IF v_has_authenticated THEN
                EXECUTE format('REVOKE ALL ON TABLE public.%I FROM authenticated', v_tbl);
            END IF;
        END IF;
    END LOOP;

    EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC', v_role);
    EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC', v_role);

    IF v_has_anon THEN
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON TABLES FROM anon', v_role);
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON SEQUENCES FROM anon', v_role);
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM anon', v_role);
    END IF;

    IF v_has_authenticated THEN
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON TABLES FROM authenticated', v_role);
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON SEQUENCES FROM authenticated', v_role);
        EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM authenticated', v_role);
    END IF;
END $$;

COMMIT;
