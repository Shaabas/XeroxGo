#!/usr/bin/env bash
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

GATE="all"
for arg in "$@"; do
    case "$arg" in
        --gate=*)
            GATE="${arg#--gate=}"
            ;;
        all|core|cloud|kiosk|emulator|frontend)
            GATE="$arg"
            ;;
        *)
            echo "ERROR: Unknown argument '$arg'. Usage: $0 [--gate=all|core|cloud|kiosk|emulator|frontend]"
            exit 2
            ;;
    esac
done

case "$GATE" in
    all|core|cloud|kiosk|emulator|frontend) ;;
    *)
        echo "ERROR: Invalid gate '$GATE'. Expected one of: all, core, cloud, kiosk, emulator, frontend"
        exit 2
        ;;
esac

FAILED=0

run_timed() {
    local label="$1"
    shift
    local start_ts
    start_ts=$(date +%s)
    "$@"
    local rc=$?
    local end_ts
    end_ts=$(date +%s)
    echo "[TIMING] ${label}: $((end_ts - start_ts))s (exit=${rc})"
    return $rc
}

run_core_gates() {
    echo "=== Gate 1: Contract Baseline & Verification ==="
    local gate1_passed=true

    if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        echo "ERROR: Git repository is not initialized."
        gate1_passed=false
    fi

    if [[ ! -f "pkg/contracts/models.go" ]]; then
        echo "ERROR: pkg/contracts/models.go does not exist."
        gate1_passed=false
    fi

    if [[ ! -f "pkg/contracts/contract_baseline.sha256" ]]; then
        echo "ERROR: pkg/contracts/contract_baseline.sha256 does not exist."
        gate1_passed=false
    fi

    if [[ "$gate1_passed" == "true" ]]; then
        CURRENT_SHA=$(sha256sum pkg/contracts/models.go | awk '{print $1}')
        BASELINE_SHA=$(cat pkg/contracts/contract_baseline.sha256 | tr -d '[:space:]')

        if [[ "$CURRENT_SHA" != "$BASELINE_SHA" ]]; then
            echo "ERROR: pkg/contracts/models.go checksum (${CURRENT_SHA}) does not match recorded baseline (${BASELINE_SHA})."
            echo "If this contract change is intentional, update pkg/contracts/contract_baseline.sha256 and ensure roundtrip tests pass."
            gate1_passed=false
        fi

        if ! go vet ./pkg/contracts/...; then
            echo "ERROR: go vet ./pkg/contracts/... failed."
            gate1_passed=false
        fi

        if ! go test -v -race -timeout=2m ./pkg/contracts/...; then
            echo "ERROR: go test -race ./pkg/contracts/... failed."
            gate1_passed=false
        fi

        if [[ "$gate1_passed" == "true" ]]; then
            echo "Gate 1 PASSED: pkg/contracts/models.go verified against baseline (${CURRENT_SHA})."
        fi
    fi

    if [[ "$gate1_passed" != "true" ]]; then
        echo "Gate 1 FAILED"
        FAILED=1
    fi
    echo ""

    echo "=== Gate 2: Ban CGO SQLite Driver ==="
    local gate2_passed=true
    mapfile -d '' go_files < <(find . -type d \( -name .git -o -name bin \) -prune -o -type f -name '*.go' -print0)

    if [[ ${#go_files[@]} -eq 0 ]]; then
        echo "ERROR: No Go source files found to scan."
        gate2_passed=false
    else
        set +e
        grep_output=$(grep -n "mattn/go-sqlite3" "${go_files[@]}" 2>&1)
        grep_status=$?
        set -uo pipefail

        if [[ $grep_status -eq 0 ]]; then
            echo "ERROR: Forbidden CGO SQLite driver 'mattn/go-sqlite3' found in Go source files:"
            echo "$grep_output"
            gate2_passed=false
        elif [[ $grep_status -eq 1 ]]; then
            echo "Gate 2 PASSED: Zero occurrences of 'mattn/go-sqlite3' across ${#go_files[@]} Go source files."
        else
            echo "ERROR: grep failed while scanning Go source files (exit code ${grep_status}):"
            echo "$grep_output"
            gate2_passed=false
        fi
    fi

    if [[ "$gate2_passed" != "true" ]]; then
        echo "Gate 2 FAILED"
        FAILED=1
    fi
    echo ""
    if [[ "$gate1_passed" != "true" || "$gate2_passed" != "true" ]]; then
        return 1
    fi
    return 0
}

run_cloud_gate() {
    echo "=== Cloud Backend Gate (Vet + Build + Race Tests) ==="
    mkdir -p bin
    local ok=true

    if ! go vet ./cloud-backend/...; then
        echo "ERROR: go vet ./cloud-backend/... failed."
        ok=false
    fi

    echo "Building cloud backend (host, CGO_ENABLED=0)..."
    if ! CGO_ENABLED=0 go build -o bin/xeroxgo-cloud ./cloud-backend/cmd/server; then
        echo "ERROR: Failed to build bin/xeroxgo-cloud"
        ok=false
    fi

    local test_flags=(-v -race -timeout=8m)
    if [[ -n "${XEROXGO_TEST_POSTGRES_URL:-}" ]]; then
        echo "XEROXGO_TEST_POSTGRES_URL is configured; serializing Go test packages (-p 1)."
        test_flags+=(-p 1)
    fi

    if ! go test "${test_flags[@]}" ./cloud-backend/...; then
        echo "ERROR: cloud-backend race tests failed."
        ok=false
    fi

    if [[ "$ok" == "true" ]]; then
        echo "Cloud Backend Gate PASSED."
        echo ""
        return 0
    else
        echo "Cloud Backend Gate FAILED."
        FAILED=1
        echo ""
        return 1
    fi
}

run_kiosk_gate() {
    echo "=== Kiosk Daemon Gate (Vet + ARM64 Build + Race Tests) ==="
    mkdir -p bin
    local ok=true

    if ! go vet ./kiosk-daemon/...; then
        echo "ERROR: go vet ./kiosk-daemon/... failed."
        ok=false
    fi

    echo "Building kiosk daemon (linux/arm64, CGO_ENABLED=0)..."
    if ! CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/xeroxgo-kiosk-arm64 ./kiosk-daemon/cmd/daemon; then
        echo "ERROR: Failed to build bin/xeroxgo-kiosk-arm64"
        ok=false
    fi

    if ! go test -v -race -timeout=8m ./kiosk-daemon/...; then
        echo "ERROR: kiosk-daemon race tests failed."
        ok=false
    fi

    if [[ "$ok" == "true" ]]; then
        echo "Kiosk Daemon Gate PASSED."
        echo ""
        return 0
    else
        echo "Kiosk Daemon Gate FAILED."
        FAILED=1
        echo ""
        return 1
    fi
}

run_emulator_gate() {
    echo "=== Printer Emulator Gate (Vet + Race Tests) ==="
    local ok=true
    if ! (cd tools/printer-emulator && GOWORK=off go vet ./... && GOWORK=off go test -v -race -timeout=3m -count=1 ./...); then
        echo "ERROR: printer-emulator tests failed."
        ok=false
    fi

    if [[ "$ok" == "true" ]]; then
        echo "Printer Emulator Gate PASSED."
        echo ""
        return 0
    else
        echo "Printer Emulator Gate FAILED."
        FAILED=1
        echo ""
        return 1
    fi
}

run_frontend_gate() {
    echo "=== Gate 6: Frontend Test Suite ==="
    local gate6_passed=true

    echo "Checking JavaScript syntax..."
    if ! node --check frontend/js/admin.js; then
        echo "ERROR: node --check frontend/js/admin.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/attendant.js; then
        echo "ERROR: node --check frontend/js/attendant.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/attendant_test.js; then
        echo "ERROR: node --check frontend/js/attendant_test.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/portal.js; then
        echo "ERROR: node --check frontend/js/portal.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/estimator_test.js; then
        echo "ERROR: node --check frontend/js/estimator_test.js failed."
        gate6_passed=false
    fi
    if ! node --check scripts/classify_ci_changes.js; then
        echo "ERROR: node --check scripts/classify_ci_changes.js failed."
        gate6_passed=false
    fi

    if ! node --check frontend/js/staff_api.js; then
        echo "ERROR: node --check frontend/js/staff_api.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/staff_session.js; then
        echo "ERROR: node --check frontend/js/staff_session.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/login.js; then
        echo "ERROR: node --check frontend/js/login.js failed."
        gate6_passed=false
    fi
    if ! node --check tests/staff_auth_browser_test.js; then
        echo "ERROR: node --check tests/staff_auth_browser_test.js failed."
        gate6_passed=false
    fi
    if ! node --check tests/availability_browser_test.js; then
        echo "ERROR: node --check tests/availability_browser_test.js failed."
        gate6_passed=false
    fi
    if ! node --check frontend/js/vercel_test.js; then
        echo "ERROR: node --check frontend/js/vercel_test.js failed."
        gate6_passed=false
    fi

    echo "Validating frontend/vercel.ts configuration..."
    if [[ ! -x frontend/node_modules/.bin/config ]]; then
        echo "ERROR: frontend/node_modules/.bin/config not found. Run 'npm --prefix frontend ci' first."
        gate6_passed=false
    elif ! (cd frontend && XEROXGO_PROXY_SECRET="${XEROXGO_PROXY_SECRET:-ci-dummy-proxy-secret}" ./node_modules/.bin/config validate); then
        echo "ERROR: frontend/vercel.ts validation failed."
        gate6_passed=false
    fi

    echo "Running frontend npm test suite..."
    if ! npm --prefix frontend test; then
        echo "ERROR: Frontend tests failed."
        gate6_passed=false
    fi

    echo "Running CI classifier test suites..."
    if ! node --test scripts/classify_ci_changes_test.js scripts/evaluate_ci_gates_test.js; then
        echo "ERROR: CI classifier tests failed."
        gate6_passed=false
    fi

    echo "Running staff auth Playwright browser integration suite..."
    if ! node --test tests/staff_auth_browser_test.js; then
        echo "ERROR: Staff auth browser integration suite failed."
        gate6_passed=false
    fi

    echo "Running availability Playwright browser integration suite..."
    if ! node --test tests/availability_browser_test.js; then
        echo "ERROR: Availability browser integration suite failed."
        gate6_passed=false
    fi

    if [[ "$gate6_passed" == "true" ]]; then
        echo "Gate 6 PASSED: Frontend syntax checks and tests passed."
        echo ""
        return 0
    else
        echo "Gate 6 FAILED: Frontend checks failed."
        FAILED=1
        echo ""
        return 1
    fi
}

echo "Starting XeroxGo Verification Gate (gate=${GATE})..."
echo "Working directory: ${REPO_ROOT}"
echo ""

case "$GATE" in
    core)
        run_timed "core" run_core_gates
        ;;
    cloud)
        run_timed "cloud" run_cloud_gate
        ;;
    kiosk)
        run_timed "kiosk" run_kiosk_gate
        ;;
    emulator)
        run_timed "emulator" run_emulator_gate
        ;;
    frontend)
        run_timed "frontend" run_frontend_gate
        ;;
    all)
        run_timed "core" run_core_gates
        run_timed "cloud" run_cloud_gate
        run_timed "kiosk" run_kiosk_gate
        run_timed "emulator" run_emulator_gate
        run_timed "frontend" run_frontend_gate
        ;;
esac

echo "=== Verification Summary (gate=${GATE}) ==="
if [[ $FAILED -eq 0 ]]; then
    echo "✅ ALL GATES PASSED"
    exit 0
else
    echo "❌ VERIFICATION FAILED"
    exit 1
fi
