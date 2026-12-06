# XeroxGo Supabase Hardening (Package S) & C1 Deployment Runbook

## Prerequisites & Unverified Production Settings
Before executing any production change, the project owner must verify:
1. **Render `DATABASE_URL` role**: Confirm the exact PostgreSQL role used by Render (`postgres` vs. custom role). Note that Package S's migration targets `postgres` as the verified owner of all 20 `public` tables.
2. **Trusted Ingress / Proxy & Required Production Configuration**:
   - Configure `XEROXGO_DEV_MODE="0"` on Render (production fails closed on missing secrets; local development must opt into `XEROXGO_DEV_MODE=1` explicitly).
   - Configure identical `XEROXGO_PROXY_SECRET` in both Vercel Edge project environment variables and Render (`sync: false`). `frontend/vercel.ts` injects `X-XeroxGo-Proxy-Secret` into `/api/*` and `/pay/*` rewrites.
   - Configure `XEROXGO_PUBLIC_URL="https://xeroxgo.vercel.app"` on Render so Pi-initiated demo checkout URLs (`/pay/{token}`) target the canonical Vercel origin rather than Render's direct host.
   - Configure `XEROXGO_KIOSK_SECRET` on Render. If bootstrapping a brand-new database with zero administrator accounts, also provide `XEROXGO_ADMIN_USER` (defaults to `admin`) and `XEROXGO_ADMIN_PASSWORD` for initial bootstrap only.
   - **Durable Object Storage (Package D2.1 & D2.3a)**:
     - Provision private Supabase Storage bucket `xeroxgo-documents` (public access disabled, 50,000,000 byte max object size) and configure `XEROXGO_STORAGE_DOCUMENTS_BUCKET=xeroxgo-documents` on Render.
     - Provision private Supabase Storage bucket `xeroxgo-assets` (public access disabled, 5 MiB upload request limit, allowed image formats: PNG, JPEG, WebP) and configure `XEROXGO_STORAGE_ASSETS_BUCKET=xeroxgo-assets` on Render.
     - `XEROXGO_STORAGE_DOCUMENTS_BUCKET` and `XEROXGO_STORAGE_ASSETS_BUCKET` must be distinct; identical bucket names fail closed.
     - Configure server-only `XEROXGO_STORAGE_URL` and `XEROXGO_STORAGE_SECRET_KEY` on Render (never exposed in URLs, responses, or logs; redirect credential forwarding disabled). Production (`XEROXGO_DEV_MODE=0`) fails closed on missing storage configuration with no filesystem fallback.
   - **Rate-limiting limitation**: Staff login throttling keys on direct `RemoteAddr` (ignoring unverified `X-Forwarded-For` / `X-Real-IP` headers). Behind a shared proxy/NAT, multiple users may share a peer-IP bucket; do not restore trust in unverified forwarded headers.
3. **Supabase Data API**: Confirm in Supabase Dashboard -> **Settings -> API** whether Data API (PostgREST) is unused and disable it if not needed.

---

## Stage 1: Read-Only Preflight & Merge Authorization
1. Require explicit project-owner merge authorization and green CI checks on the actual reviewed revisions (PR #54 and PR #53) before executing any production migration.
2. Run `deploy/supabase/preflight_and_postflight_checks.sql` in Supabase SQL Editor.
2. Confirm:
   - Exactly the 20 reviewed `public` tables exist and are owned by `postgres`.
   - Zero unreviewed views, sequences, or routines exist in `public`.
   - `admin_users` contains the expected administrator account(s) with `$2...` bcrypt hash(es).

## Stage 2: Backup & Quiescence
1. Verify Supabase Point-in-Time Recovery (PITR) is active and/or take a manual backup snapshot before any DDL.
2. **Customer admission & transaction quiescence**:
   - Pause new customer uploads/checkouts (maintenance window) and wait for in-flight `PAYMENT_PENDING` kiosk sessions and active print dispatches to settle before beginning the C1 cutover.
3. **Disable Automatic Backend and Frontend Deployments**:
   - Explicitly disable **both** Render backend auto-deploy and automatic Vercel frontend deployment (e.g., Vercel Git integration / `deploy-frontend` trigger) before merging/cutting over so neither service deploys out of sequence during the C1 cutover window.

## Stage 3: Apply Package S Security Hardening
1. Execute `deploy/supabase/migrations/20261205_supabase_security_hardening.sql` in Supabase SQL Editor (`BEGIN ... COMMIT`).
   - Enables RLS on all 20 `public` tables with zero permissive policies.
   - Revokes `PUBLIC`, `anon`, and `authenticated` table privileges.
   - Applies targeted `ALTER DEFAULT PRIVILEGES FOR ROLE postgres IN SCHEMA public` for tables and sequences (and `FUNCTIONS` for `anon`/`authenticated`; any future routine must explicitly `REVOKE ALL ON FUNCTION ... FROM PUBLIC, anon, authenticated`).
2. Re-run `deploy/supabase/preflight_and_postflight_checks.sql` and confirm `rls_enabled = true`, `anon_has_any_dml = false`, `authenticated_has_any_dml = false`, and `backend_has_crud = true`.
3. If unused, disable **Data API** in Supabase Dashboard -> **Settings -> API -> Data API**.

## Stage 4: C1 & C2 Schema Cutover & Coordinated Service Deploy
1. **Shut down / suspend the old Render backend** before executing the C1/C2 schema migrations.
2. Execute `deploy/supabase/migrations/20261205_staff_auth_kiosk_registry.sql` (C1) in Supabase SQL Editor (`BEGIN ... COMMIT`).
   - Preserves existing `admin_users` into `staff_users`, revokes `admin_sessions`, drops legacy tables, and hardens `staff_users`, `staff_sessions`, `kiosks`, `attendant_kiosks`.
3. Execute `deploy/supabase/migrations/20261205_attendant_maintenance.sql` (C2) in Supabase SQL Editor (`BEGIN ... COMMIT`).
   - Creates `kiosk_maintenance`, enables RLS, and revokes `PUBLIC`, `anon`, and `authenticated` privileges.
4. Execute `deploy/supabase/migrations/20261206_durable_document_storage.sql` (D2.1) in Supabase SQL Editor (`BEGIN ... COMMIT`).
   - Creates `document_artifacts` (RLS enabled, `PUBLIC`/`anon`/`authenticated` privileges revoked) and adds fenced lease/object-key columns to `conversions`.
5. **After D2.1 succeeds**, execute `deploy/supabase/migrations/20261206_durable_advertisement_storage.sql` (D2.3a) in Supabase SQL Editor (`BEGIN ... COMMIT`).
   - D2.1 must be applied before D2.3a because D2.3a alters `document_artifacts` to allow `AD_IMAGE` and transitions `public.ads` to dual image-only columns (refusing unexpected custom `ads` rows).
   - **Deployment gate:** Both D2.3a and D2.3b must be completed before deploying the advertisement changes to production.
6. Keep `XEROXGO_DEPLOY_ENABLED` unset/false during migration; enable `XEROXGO_DEPLOY_ENABLED=true` only when ready for coordinated Render backend, Vercel frontend (`/attendant`, `/admin`, `/`), and Raspberry Pi `kiosk-daemon` rollout.
7. Re-enable Render auto-deploy once backend, frontend, and Pi daemons are healthy.

## Stage 5: Post-Deployment Verification
1. Run `deploy/supabase/preflight_and_postflight_checks.sql` and confirm all tables have `rls_enabled = true`, zero client DML privileges, and zero unexpected policies.
2. Keep customer admission **closed** until backend/frontend compatibility and all smoke tests below are verified:
   - Sign in at `/admin` using the preserved administrator credentials; verify `xeroxgo_staff_session` cookie (`HttpOnly`, `SameSite=Strict`, `Secure` when `XEROXGO_DEV_MODE=0`).
   - Verify `GET /api/staff/me`, pricing, ads, analytics, orders, and Staff & Kiosks management.
   - Register existing kiosk(s) in the Kiosk Registry.
   - Verify customer portal (`/`) pricing, preview, and upload flow.
3. Re-open customer admission only after all smoke tests pass.

## Recovery Procedure
- **Failure during Stage 3 (Package S)**: The migration is transactional and rolls back automatically on preflight failure. Existing backend continues operating unaffected.
- **Failure during Stage 4 (C1 Cutover) before new customer traffic**: Roll back Render/Vercel to the previous release and restore the pre-cutover snapshot **only if no new customer transactions were accepted**.
- **Failure after new customer transactions have been accepted**: **Do NOT perform an unrestricted full database restore** (which would destroy post-cutover customer orders, payments, and print records). Instead, apply a targeted forward-fix SQL migration or point-in-time table/row reconciliation while preserving all new customer transaction rows.
