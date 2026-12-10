-- XeroxGo Migration: Supabase Security Hardening (Package S)
-- Explicit, transactional hardening for XeroxGo application tables in schema public.
--
-- IMPORTANT:
--   * Do NOT run automatically during application startup.
--   * Review preflight assertions and object scope against production before executing.
--   * Preserves all application data, constraints, indexes, table ownership, and service_role access.
--   * Does NOT use FORCE ROW LEVEL SECURITY.
--   * Does NOT modify Supabase-managed schemas (auth, storage, realtime, extensions, etc.)
--     or supabase_admin default privileges.

BEGIN;

DO $$
DECLARE
    v_tbl TEXT;
    v_unreviewed_tables TEXT;
    v_unowned_tables TEXT;
    v_unreviewed_views TEXT;
    v_unreviewed_seqs TEXT;
    v_unreviewed_routines TEXT;
    v_has_anon BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon');
    v_has_authenticated BOOLEAN := EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated');
    v_reviewed_tables CONSTANT TEXT[] := ARRAY[
        -- 20 verified production public application tables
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
        'conversions',
        'kiosk_sessions',
        'payments',
        'dispatch_intents',
        'payment_attempts',
        'recovery_records',
        'sheet_tariff_state',
        'sheet_tariff_versions',
        -- C1 staff authentication & kiosk registry tables (safe if re-applied post-C1)
        'staff_users',
        'staff_sessions',
        'kiosks',
        'attendant_kiosks',
        'kiosk_maintenance',
        'document_artifacts',
        -- R1.2 independent upload draft tables
        'customer_drafts',
        'draft_documents',
        'draft_upload_attempts',
        'draft_submissions',
        'draft_source_pdfs',
        'portal_testing_settings'
    ];
BEGIN
    -- 1. Preflight assertions (fail closed)
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'postgres') THEN
        RAISE EXCEPTION 'Security hardening aborted: expected object-creating role postgres does not exist';
    END IF;

    IF current_user <> 'postgres' AND NOT EXISTS (
        SELECT 1 FROM pg_roles WHERE rolname = current_user AND rolsuper
    ) THEN
        RAISE EXCEPTION 'Security hardening aborted: current_user (%) must be postgres or a superuser', current_user;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'public') THEN
        RAISE EXCEPTION 'Security hardening aborted: public schema not found';
    END IF;

    SELECT string_agg(c.relname, ', ' ORDER BY c.relname)
    INTO v_unreviewed_tables
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('r', 'p')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')
      AND c.relname <> ALL(v_reviewed_tables);

    IF v_unreviewed_tables IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public table(s) found [%]', v_unreviewed_tables;
    END IF;

    SELECT string_agg(c.relname || ' (owner=' || pg_get_userbyid(c.relowner) || ')', ', ' ORDER BY c.relname)
    INTO v_unowned_tables
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('r', 'p')
      AND c.relname = ANY(v_reviewed_tables)
      AND pg_get_userbyid(c.relowner) <> 'postgres';

    IF v_unowned_tables IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: expected owner postgres, found [%]', v_unowned_tables;
    END IF;

    SELECT string_agg(c.relname, ', ' ORDER BY c.relname)
    INTO v_unreviewed_views
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('v', 'm')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e');

    IF v_unreviewed_views IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public view(s) found [%]', v_unreviewed_views;
    END IF;

    SELECT string_agg(c.relname, ', ' ORDER BY c.relname)
    INTO v_unreviewed_seqs
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind = 'S'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e');

    IF v_unreviewed_seqs IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public sequence(s) found [%]', v_unreviewed_seqs;
    END IF;

    SELECT string_agg(p.proname, ', ' ORDER BY p.proname)
    INTO v_unreviewed_routines
    FROM pg_proc p
    JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE n.nspname = 'public'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = p.oid AND d.deptype = 'e');

    IF v_unreviewed_routines IS NOT NULL THEN
        RAISE EXCEPTION 'Security hardening aborted: unreviewed public routine(s) found [%]', v_unreviewed_routines;
    END IF;

    -- 2. Enable RLS & revoke browser-role privileges on existing reviewed tables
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

            -- Verify effective backend role access remains intact
            IF NOT (
                has_table_privilege('postgres', format('public.%I', v_tbl), 'SELECT') AND
                has_table_privilege('postgres', format('public.%I', v_tbl), 'INSERT') AND
                has_table_privilege('postgres', format('public.%I', v_tbl), 'UPDATE') AND
                has_table_privilege('postgres', format('public.%I', v_tbl), 'DELETE')
            ) THEN
                RAISE EXCEPTION 'Security hardening aborted: backend role postgres lost required privileges on public.%', v_tbl;
            END IF;
        END IF;
    END LOOP;

    -- 3. Targeted schema-specific default privileges for XeroxGo object-creating role (postgres).
    -- Note: PostgreSQL built-in global defaults grant EXECUTE on new functions to PUBLIC;
    -- any future application routine must explicitly REVOKE ALL ON FUNCTION ... FROM PUBLIC, anon, authenticated.
    ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON TABLES FROM PUBLIC;
    ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON SEQUENCES FROM PUBLIC;

    IF v_has_anon THEN
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON TABLES FROM anon;
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON SEQUENCES FROM anon;
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM anon;
    END IF;

    IF v_has_authenticated THEN
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON TABLES FROM authenticated;
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON SEQUENCES FROM authenticated;
        ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public REVOKE ALL ON FUNCTIONS FROM authenticated;
    END IF;
END $$;

COMMIT;
