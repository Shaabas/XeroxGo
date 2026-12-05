-- XeroxGo Migration: Supabase Security Hardening (Package S)
-- Explicit, transactional hardening for XeroxGo application tables in schema public.
--
-- IMPORTANT:
--   * Do NOT run automatically during application startup.
--   * Review preflight assertions and object scope against production before executing.
--   * Preserves all application data, constraints, indexes, table ownership, and service_role access.
--   * Does NOT use FORCE ROW LEVEL SECURITY.
--   * Does NOT modify Supabase-managed schemas (auth, storage, realtime, extensions, etc.).

BEGIN;

-- -----------------------------------------------------------------------------
-- 1. Preflight Assertions (Fail Closed)
-- -----------------------------------------------------------------------------
DO $$
DECLARE
    v_current_user TEXT := current_user;
    v_unreviewed_tables TEXT;
    v_unowned_tables TEXT;
    v_unreviewed_routines TEXT;
    v_unreviewed_views TEXT;
    v_reviewed_tables CONSTANT TEXT[] := ARRAY[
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
        'admin_users',
        'admin_sessions',
        'staff_users',
        'staff_sessions',
        'kiosks',
        'attendant_kiosks',
        'conversions',
        'kiosk_sessions',
        'payments',
        'dispatch_intents',
        'payment_attempts'
    ];
BEGIN
    IF v_current_user IN ('anon', 'authenticated', 'PUBLIC') THEN
        RAISE EXCEPTION 'Security hardening aborted: current_user (%) cannot be a browser client role', v_current_user;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'public') THEN
        RAISE EXCEPTION 'Security hardening aborted: public schema not found';
    END IF;

    -- Fail closed if public contains non-extension tables outside the reviewed XeroxGo table list.
    SELECT string_agg(c.relname, ', ' ORDER BY c.relname)
    INTO v_unreviewed_tables
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('r', 'p')
      AND NOT EXISTS (
          SELECT 1 FROM pg_depend d
          WHERE d.objid = c.oid AND d.deptype = 'e'
      )
      AND c.relname <> ALL(v_reviewed_tables);

    IF v_unreviewed_tables IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public table(s) found [%]. Inspect and add to v_reviewed_tables after review.', v_unreviewed_tables;
    END IF;

    -- Fail closed if current_user does not own (and is not superuser over) the reviewed tables.
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = v_current_user AND rolsuper) THEN
        SELECT string_agg(c.relname || ' (owner=' || pg_get_userbyid(c.relowner) || ')', ', ' ORDER BY c.relname)
        INTO v_unowned_tables
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND c.relkind IN ('r', 'p')
          AND c.relname = ANY(v_reviewed_tables)
          AND pg_get_userbyid(c.relowner) <> v_current_user;

        IF v_unowned_tables IS NOT NULL THEN
            RAISE EXCEPTION 'Security hardening aborted: current_user (%) does not own table(s) [%]', v_current_user, v_unowned_tables;
        END IF;
    END IF;

    -- Fail closed if unreviewed application-owned views exist in public.
    SELECT string_agg(c.relname, ', ' ORDER BY c.relname)
    INTO v_unreviewed_views
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('v', 'm')
      AND NOT EXISTS (
          SELECT 1 FROM pg_depend d
          WHERE d.objid = c.oid AND d.deptype = 'e'
      );

    IF v_unreviewed_views IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public view(s) found [%]', v_unreviewed_views;
    END IF;

    -- Fail closed if unreviewed non-extension routines exist in public.
    SELECT string_agg(p.proname, ', ' ORDER BY p.proname)
    INTO v_unreviewed_routines
    FROM pg_proc p
    JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE n.nspname = 'public'
      AND NOT EXISTS (
          SELECT 1 FROM pg_depend d
          WHERE d.objid = p.oid AND d.deptype = 'e'
      );

    IF v_unreviewed_routines IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public routine(s) found [%]', v_unreviewed_routines;
    END IF;
END $$;

-- -----------------------------------------------------------------------------
-- 2. Enable RLS & Revoke Browser Client Privileges on Explicit Reviewed Tables
-- -----------------------------------------------------------------------------
DO $$
DECLARE
    v_tbl TEXT;
    v_has_anon BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon');
    v_has_authenticated BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated');
    v_reviewed_tables CONSTANT TEXT[] := ARRAY[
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
        'admin_users',
        'admin_sessions',
        'staff_users',
        'staff_sessions',
        'kiosks',
        'attendant_kiosks',
        'conversions',
        'kiosk_sessions',
        'payments',
        'dispatch_intents',
        'payment_attempts'
    ];
BEGIN
    FOREACH v_tbl IN ARRAY v_reviewed_tables LOOP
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
END $$;

-- -----------------------------------------------------------------------------
-- 3. Future Schema Protection (Targeted Default Privileges for Creating Role)
-- -----------------------------------------------------------------------------
DO $$
DECLARE
    v_role TEXT := current_user;
    v_has_anon BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon');
    v_has_authenticated BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated');
BEGIN
    EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC', v_role);
    EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC', v_role);
    EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM PUBLIC', v_role);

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
