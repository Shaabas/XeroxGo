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

-- 3. Any remaining privileges granted to PUBLIC, anon, or authenticated on public tables
SELECT
    table_schema,
    table_name,
    grantee,
    string_agg(privilege_type, ', ' ORDER BY privilege_type) AS privileges
FROM information_schema.role_table_grants
WHERE table_schema = 'public'
  AND grantee IN ('PUBLIC', 'anon', 'authenticated')
GROUP BY table_schema, table_name, grantee
ORDER BY table_name, grantee;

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
