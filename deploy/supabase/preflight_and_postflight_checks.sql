-- XeroxGo Read-Only Production Preflight & Postflight Verification Queries
-- Safe to run in Supabase SQL Editor (read-only SELECTs only).

-- 1. Current connection role & privileges
SELECT
    current_user AS connected_role,
    session_user AS session_role,
    rolsuper AS is_superuser,
    rolbypassrls AS bypasses_rls
FROM pg_roles
WHERE rolname = current_user;

-- 2. All non-extension tables in public schema: ownership & RLS status
SELECT
    c.relname AS table_name,
    pg_get_userbyid(c.relowner) AS owner,
    c.relrowsecurity AS rls_enabled,
    c.relforcerowsecurity AS force_rls
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND c.relkind IN ('r', 'p')
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.objid = c.oid AND d.deptype = 'e'
  )
ORDER BY c.relname;

-- 3. Effective table privileges for PUBLIC, anon, authenticated, and current_user
--    (accounts for direct grants, inherited role memberships, and PUBLIC grants)
SELECT
    c.relname AS table_name,
    has_table_privilege('public', format('public.%I', c.relname), 'SELECT') AS public_select,
    CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'anon')
        THEN has_table_privilege('anon', format('public.%I', c.relname), 'SELECT')
             OR has_table_privilege('anon', format('public.%I', c.relname), 'INSERT')
             OR has_table_privilege('anon', format('public.%I', c.relname), 'UPDATE')
             OR has_table_privilege('anon', format('public.%I', c.relname), 'DELETE')
             OR has_table_privilege('anon', format('public.%I', c.relname), 'TRUNCATE')
        ELSE NULL
    END AS anon_has_any_dml,
    CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'authenticated')
        THEN has_table_privilege('authenticated', format('public.%I', c.relname), 'SELECT')
             OR has_table_privilege('authenticated', format('public.%I', c.relname), 'INSERT')
             OR has_table_privilege('authenticated', format('public.%I', c.relname), 'UPDATE')
             OR has_table_privilege('authenticated', format('public.%I', c.relname), 'DELETE')
             OR has_table_privilege('authenticated', format('public.%I', c.relname), 'TRUNCATE')
        ELSE NULL
    END AS authenticated_has_any_dml,
    has_table_privilege(current_user, format('public.%I', c.relname), 'SELECT')
        AND has_table_privilege(current_user, format('public.%I', c.relname), 'INSERT')
        AND has_table_privilege(current_user, format('public.%I', c.relname), 'UPDATE')
        AND has_table_privilege(current_user, format('public.%I', c.relname), 'DELETE') AS backend_has_crud
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND c.relkind IN ('r', 'p')
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.objid = c.oid AND d.deptype = 'e'
  )
ORDER BY c.relname;

-- 4. Any RLS policies on public tables (expected: 0 rows for backend-only access)
SELECT
    schemaname,
    tablename,
    policyname,
    roles,
    cmd
FROM pg_policies
WHERE schemaname = 'public'
ORDER BY tablename, policyname;

-- 5. Default privileges in public schema
SELECT
    pg_get_userbyid(d.defaclrole) AS for_role,
    n.nspname AS in_schema,
    CASE d.defaclobjtype
        WHEN 'r' THEN 'TABLES'
        WHEN 'S' THEN 'SEQUENCES'
        WHEN 'f' THEN 'FUNCTIONS'
        WHEN 'T' THEN 'TYPES'
        ELSE d.defaclobjtype::text
    END AS object_type,
    d.defaclacl::text AS default_acl
FROM pg_default_acl d
LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace
WHERE n.nspname = 'public' OR d.defaclnamespace = 0
ORDER BY for_role, object_type;

-- 6. Any non-extension views, sequences, or routines in public schema
SELECT
    c.relkind,
    c.relname,
    pg_get_userbyid(c.relowner) AS owner
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND c.relkind IN ('v', 'm', 'S')
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.objid = c.oid AND d.deptype = 'e'
  )
ORDER BY c.relkind, c.relname;

SELECT
    p.proname,
    pg_get_userbyid(p.proowner) AS owner,
    p.prosecdef AS is_security_definer
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname = 'public'
  AND NOT EXISTS (
      SELECT 1 FROM pg_depend d
      WHERE d.objid = p.oid AND d.deptype = 'e'
  )
ORDER BY p.proname;
