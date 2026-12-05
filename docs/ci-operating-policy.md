# XeroxGo CI Operating Policy & Deployment Gating

## 1. Verification Policy
- **Canonical Entry Point**: `scripts/verify_gate.sh` defines all verification gates (`core`, `cloud`, `kiosk`, `emulator`, `frontend`). Local full verification runs `./scripts/verify_gate.sh` (equivalent to `--gate=all`).
- **Pull Requests (`pull_request` -> `main`)**:
  - `detect-changes` checks out the GitHub-synthesized PR merge commit (`tested_sha`), records both `pr_head_sha` and `tested_sha`, computes `git merge-base "$BASE_SHA" "$TESTED_SHA"`, and runs `git diff --name-status -M "$MERGE_BASE" "$TESTED_SHA"`, accounting for both paths of renames/copies and deletions.
  - Component matrix:
    - `frontend/**` -> `core` + `frontend`
    - `cloud-backend/**`, `deploy/supabase/**` -> `core` + `cloud`
    - `kiosk-daemon/**`, `deploy/rpi-os/**` -> `core` + `kiosk` + `cloud` (because `multi_doc_e2e_test.go` builds and executes `kiosk-daemon`)
    - `tools/printer-emulator/**` -> `core` + `emulator` + `kiosk` + `cloud`
    - `pkg/**`, `go.work*`, `**/go.mod`, `**/go.sum`, `.github/workflows/**`, `scripts/verify_gate.sh`, `scripts/classify_ci_changes.js`, `scripts/evaluate_ci_gates.js`, `Dockerfile`, `render.yaml`, or any unclassified/empty diff -> **comprehensive** (all 5 gates).
  - Superseded PR runs are automatically cancelled via `concurrency` (`pr-<number>`, `cancel-in-progress: true`).
- **Main Pushes (`push` -> `main`)**:
  - Always run comprehensive verification across all 5 gates (`full = true`), with `cancel-in-progress: false`.
- **Manual Verification (`workflow_dispatch`)**:
  - Defaults to comprehensive verification (`full_verification: true`) for the exact checked-out revision, isolated in concurrency group `manual-<ref_name>-<run_id>` so it never displaces PR or `main` workflows and never triggers production deployment.
- **Aggregate Branch Protection Gate**:
  - `Verification Gates (Gate 1 - 6)` (`verify`) evaluates `scripts/evaluate_ci_gates.js`. It fails if `detect-changes` fails, `core` is not required, `full=true` omits any component, or any required gate fails, is cancelled, or is unexpectedly skipped.

## 2. Production Deployment Gating
- **Frontend (Vercel)**: `deploy-frontend` in `.github/workflows/ci.yml` has `needs: [ verify ]` and `if: github.event_name == 'push' && github.ref == 'refs/heads/main' && needs.verify.result == 'success' && vars.XEROXGO_DEPLOY_ENABLED == 'true'`. PRs, manual runs, and runs where repository variable `XEROXGO_DEPLOY_ENABLED` is unset or not `'true'` cannot deploy (fail-closed).
- **Backend (Render)**: `render.yaml` `buildFilter` only filters changed paths and does **not** wait for GitHub Actions. In the Render Dashboard for `xeroxgo-cloud` (**Settings -> Build & Deploy -> Auto-Deploy**), configure **Auto-Deploy = After CI Checks Pass** (or **Off** for manual deploy after `Verification Gates (Gate 1 - 6)` succeeds on `main`).
