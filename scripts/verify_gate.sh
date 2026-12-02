#!/usr/bin/env bash
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

FAILED=0

echo "Starting XeroxGo Monorepo Verification Gate..."
echo "Working directory: ${REPO_ROOT}"
echo ""

# -----------------------------------------------------------------------------
# Gate 1 — Contract Baseline & Verification
# -----------------------------------------------------------------------------
echo "=== Gate 1: Contract Baseline & Verification ==="
gate1_passed=true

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

    if ! go vet ./pkg/contracts/... >/dev/null 2>&1; then
        echo "ERROR: go vet ./pkg/contracts/... failed."
        gate1_passed=false
    fi

    if ! go test -race ./pkg/contracts/... >/dev/null 2>&1; then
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

# -----------------------------------------------------------------------------
# Gate 2 — Ban the CGO SQLite Driver
# -----------------------------------------------------------------------------
echo "=== Gate 2: Ban CGO SQLite Driver ==="
gate2_passed=true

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

# -----------------------------------------------------------------------------
# Gate 3 — Go Vet
# -----------------------------------------------------------------------------
echo "=== Gate 3: Go Vet ==="
if go vet ./pkg/contracts/... ./cloud-backend/... ./kiosk-daemon/...; then
    echo "Gate 3 PASSED: go vet reported no issues."
else
    echo "Gate 3 FAILED: go vet reported issues."
    FAILED=1
fi
echo ""

# -----------------------------------------------------------------------------
# Gate 4 — Required Builds
# -----------------------------------------------------------------------------
echo "=== Gate 4: Required Builds ==="
mkdir -p bin
gate4_passed=true

echo "Building kiosk daemon (linux/arm64, CGO_ENABLED=0)..."
if ! CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
  -o bin/xeroxgo-kiosk-arm64 \
  ./kiosk-daemon/cmd/daemon; then
    echo "ERROR: Failed to build bin/xeroxgo-kiosk-arm64"
    gate4_passed=false
fi

echo "Building cloud backend (host, CGO_ENABLED=0)..."
if ! CGO_ENABLED=0 go build \
  -o bin/xeroxgo-cloud \
  ./cloud-backend/cmd/server; then
    echo "ERROR: Failed to build bin/xeroxgo-cloud"
    gate4_passed=false
fi

if [[ "$gate4_passed" == "true" ]]; then
    echo "Gate 4 PASSED: Both required binaries built successfully."
else
    echo "Gate 4 FAILED"
    FAILED=1
fi
echo ""

# -----------------------------------------------------------------------------
# Gate 5 — Race-Enabled Test Suite
# -----------------------------------------------------------------------------
echo "=== Gate 5: Race-Enabled Test Suite ==="
if go test -v -race ./pkg/contracts/... ./cloud-backend/... ./kiosk-daemon/... && (cd tools/printer-emulator && GOWORK=off go test -race -count=1 ./...); then
    echo "Gate 5 PASSED: All tests passed with race detector enabled."
else
    echo "Gate 5 FAILED: Tests failed."
    FAILED=1
fi
echo ""

# -----------------------------------------------------------------------------
# Gate 6 — Frontend Test Suite
# -----------------------------------------------------------------------------
echo "=== Gate 6: Frontend Test Suite ==="
gate6_passed=true

echo "Checking JavaScript syntax..."
if ! node --check frontend/js/admin.js; then
    echo "ERROR: node --check frontend/js/admin.js failed."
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

echo "Running frontend test suite..."
if ! node --test frontend/js/conversion_test.js frontend/js/pricing_test.js frontend/js/estimator_test.js; then
    echo "ERROR: Frontend tests failed."
    gate6_passed=false
fi

if [[ "$gate6_passed" == "true" ]]; then
    echo "Gate 6 PASSED: Frontend syntax checks and tests passed."
else
    echo "Gate 6 FAILED: Frontend checks failed."
    FAILED=1
fi
echo ""

# -----------------------------------------------------------------------------
# Final Verdict
# -----------------------------------------------------------------------------
echo "=== Verification Summary ==="
if [[ $FAILED -eq 0 ]]; then
    echo "✅ ALL GATES PASSED"
    exit 0
else
    echo "❌ VERIFICATION FAILED"
    exit 1
fi
