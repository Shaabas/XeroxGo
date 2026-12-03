#!/usr/bin/env bash
# fault_smoke_test.sh - Smoke and validation suite for Coordinated Fault Injection (Task D3)
#
# Tests all 8 scenarios, independent IPP/SNMP targets, disagreement cases,
# offline/recovery transitions, deterministic odometer behavior, restart persistence,
# and safe cleanup using real ipptool and snmpget queries against localhost.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EMULATOR="${SCRIPT_DIR}/emulator.sh"
FAULT_CLI="${SCRIPT_DIR}/fault.sh"
SAMPLE_PDF="${SCRIPT_DIR}/testdata/sample.pdf"

# Create dedicated isolated test directory
TEST_DIR=$(mktemp -d "/tmp/xeroxgo-fault-test-XXXXXX")
TEST_SPOOL="${TEST_DIR}/spool"
mkdir -p "$TEST_SPOOL"

# Use high, unprivileged dynamic ports
TEST_IPP_PORT=18731
TEST_SNMP_PORT=18161
TEST_COMMUNITY="public"

TEST_IPP_PID="${TEST_DIR}/emulator.pid"
TEST_IPP_LOG="${TEST_DIR}/emulator.log"
TEST_SNMP_PID="${TEST_DIR}/snmp_responder.pid"
TEST_SNMP_LOG="${TEST_DIR}/snmp_responder.log"
TEST_SNMP_STATE="${TEST_DIR}/snmp_state.json"
TEST_FAULT_STATE="${TEST_DIR}/fault_state.json"
TEST_IPP_PAUSED="${TEST_DIR}/ipp_paused.flag"

export EMU_HOST="localhost"
export EMU_PORT="$TEST_IPP_PORT"
export EMU_NAME="XeroxGoFaultEmu"
export EMU_SPOOL_DIR="$TEST_SPOOL"
export EMU_PID_FILE="$TEST_IPP_PID"
export EMU_LOG_FILE="$TEST_IPP_LOG"
export EMU_FAULT_STATE_FILE="$TEST_FAULT_STATE"
export EMU_IPP_PAUSED_FILE="$TEST_IPP_PAUSED"
export EMU_SPEED="0"

export SNMP_HOST="127.0.0.1"
export SNMP_PORT="$TEST_SNMP_PORT"
export SNMP_COMMUNITY="$TEST_COMMUNITY"
export SNMP_PID_FILE="$TEST_SNMP_PID"
export SNMP_LOG_FILE="$TEST_SNMP_LOG"
export SNMP_STATE_FILE="$TEST_SNMP_STATE"

PASSED_COUNT=0
FAILED_COUNT=0

FAULT_TEST_QUEUE=""
FAULT_TEST_QUEUE_META=""
FAULT_TEST_QUEUE_CREATED=false

COLLISION_FIXTURE_QUEUE=""
COLLISION_FIXTURE_CREATED=false
COLLISION_EXPECTED_URI="file:///dev/null"

# Helper for verified, safe removal of the collision fixture queue
cleanup_collision_fixture() {
    # Requirement 4, 5, 6: Only clean up if explicitly recorded as created by current test
    if [[ "${COLLISION_FIXTURE_CREATED:-false}" != "true" || -z "${COLLISION_FIXTURE_QUEUE:-}" ]]; then
        return 0
    fi

    if ! command -v lpadmin >/dev/null 2>&1; then
        return 0
    fi

    local target_queue="$COLLISION_FIXTURE_QUEUE"

    # Requirement 7: Verify its actual CUPS URI still matches the expected fixture URI before deleting
    local actual_uri
    actual_uri=$(lpstat -v "$target_queue" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')
    if [[ -z "$actual_uri" || "$actual_uri" != "${COLLISION_EXPECTED_URI:-}" ]]; then
        echo "ERROR: Fixture queue '${target_queue}' URI ('${actual_uri}') does not match expected URI ('${COLLISION_EXPECTED_URI:-}')." >&2
        echo "Ownership uncertain; preserving queue '${target_queue}' for safety." >&2
        return 1
    fi

    # Verify queue still exists before attempting removal
    if ! lpstat -p "$target_queue" >/dev/null 2>&1; then
        COLLISION_FIXTURE_CREATED=false
        return 0
    fi

    # Requirement 5 & 8: Never execute unconditional deletion; preserve queue and report failure if deletion fails
    if ! lpadmin -x "$target_queue" 2>/dev/null; then
        echo "ERROR: Failed to delete fixture queue '${target_queue}' via lpadmin -x." >&2
        echo "Preserving queue '${target_queue}' for safety." >&2
        return 1
    fi

    # Verify queue ceases to exist in CUPS
    if lpstat -p "$target_queue" >/dev/null 2>&1 || lpstat -v "$target_queue" >/dev/null 2>&1; then
        echo "ERROR: Fixture queue '${target_queue}' still exists in CUPS after deletion attempt." >&2
        echo "Preserving queue reference for safety." >&2
        return 1
    fi

    COLLISION_FIXTURE_CREATED=false
    return 0
}

cleanup_test_env() {
    echo ""
    echo "--- Cleaning up fault test environment ---"

    # Requirement 9: Ensure the EXIT trap handles interrupted tests without modifying unrelated queues
    if [[ "${COLLISION_FIXTURE_CREATED:-false}" == "true" && -n "${COLLISION_FIXTURE_QUEUE:-}" ]]; then
        cleanup_collision_fixture >/dev/null 2>&1 || true
    fi

    # Only delete test CUPS queue if it was explicitly recorded as created by this harness
    # Requirement 2: The EXIT trap must never execute unverified lpadmin -x.
    # Requirement 3: A generated queue name does not establish ownership.
    # Requirement 4: If setup-cups fails because a queue already exists, cleanup must preserve that queue.
    # Requirement 5: Delete test queues only through verified ownership checks (configured, metadata, and actual URIs).
    # Requirement 6: Record successful test queue creation explicitly (FAULT_TEST_QUEUE_CREATED).
    if [[ "${FAULT_TEST_QUEUE_CREATED:-false}" == "true" && -n "${FAULT_TEST_QUEUE:-}" ]] && command -v lpadmin >/dev/null 2>&1; then
        if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
            echo "Attempting verified removal of harness test queue '${FAULT_TEST_QUEUE}'..."
            if EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE" EMU_META_FILE="$FAULT_TEST_QUEUE_META" "$EMULATOR" remove-cups "$FAULT_TEST_QUEUE" >/dev/null 2>&1; then
                FAULT_TEST_QUEUE_CREATED=false
            else
                echo "WARNING: Verified removal of test queue '${FAULT_TEST_QUEUE}' failed or was refused. Preserving metadata '${FAULT_TEST_QUEUE_META}'." >&2
            fi
        else
            echo "WARNING: Test queue '${FAULT_TEST_QUEUE}' marked created but metadata is missing. Refusing unverified deletion." >&2
        fi
    fi

    # Ensure abnormal test termination does not leave IPP process suspended by SIGSTOP
    # Never signal a PID without verifying the expected emulator process identity
    if [[ -f "$TEST_IPP_PID" ]]; then
        local pid
        pid=$(cat "$TEST_IPP_PID" 2>/dev/null || true)
        if [[ -n "$pid" && "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
            if [[ -f "/proc/${pid}/comm" ]] && grep -q "ippeveprinter" "/proc/${pid}/comm" 2>/dev/null; then
                kill -CONT "$pid" 2>/dev/null || true
            fi
        fi
    fi

    # Reuse D1/D2 validated stop and cleanup mechanisms
    "$EMULATOR" cleanup >/dev/null 2>&1 || {
        "$EMULATOR" stop >/dev/null 2>&1 || true
        "$EMULATOR" stop-snmp >/dev/null 2>&1 || true
    }

    # Requirement 7: Preserve ownership metadata if verified deletion fails
    if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
        find "$TEST_DIR" -mindepth 1 -not -path "$FAULT_TEST_QUEUE_META" -delete 2>/dev/null || true
    else
        rm -rf "$TEST_DIR" 2>/dev/null || true
    fi
}
trap cleanup_test_env EXIT

assert_test() {
    local name="$1"
    local condition="$2"
    if eval "$condition"; then
        echo "[PASS] ${name}"
        PASSED_COUNT=$((PASSED_COUNT + 1))
    else
        echo "[FAIL] ${name}" >&2
        FAILED_COUNT=$((FAILED_COUNT + 1))
    fi
}

echo "============================================================"
echo "  XeroxGo Coordinated Fault Injection — Smoke Test Suite"
echo "============================================================"
echo "Test temporary dir:  ${TEST_DIR}"
echo "Test IPP port:       ${TEST_IPP_PORT}"
echo "Test SNMP port:      ${TEST_SNMP_PORT}"
echo ""

# Verify prerequisites
command -v ipptool >/dev/null 2>&1 || { echo "ERROR: ipptool not found" >&2; exit 1; }
command -v snmpget >/dev/null 2>&1 || { echo "ERROR: snmpget not found" >&2; exit 1; }

# Helper to query IPP attributes
query_ipp_reasons() {
    local r=""
    for _ in {1..5}; do
        r=$(ipptool -T 2 -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>/dev/null | grep "printer-state-reasons" | sed -E 's/.*=[[:space:]]*//' | tr -d ' ' | head -n 1 || true)
        if [[ -n "$r" ]]; then
            echo "$r"
            return 0
        fi
        sleep 0.1
    done
    echo "ERROR"
}

query_ipp_state() {
    ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>/dev/null | awk '/printer-state \(enum\)/ {print $NF}' || echo "ERROR"
}

# Helper to query SNMP MIBs
query_snmp_status() {
    snmpget -v2c -c "$TEST_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.1.1 2>/dev/null || echo "TIMEOUT"
}

query_snmp_error() {
    snmpget -v2c -c "$TEST_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.2.1 2>/dev/null || echo "TIMEOUT"
}

query_snmp_counter() {
    snmpget -v2c -c "$TEST_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.43.10.2.1.4.1.1 2>/dev/null || echo "TIMEOUT"
}

count_native_ipp_jobs() {
    local get_jobs_test="${TEST_DIR}/get_jobs_count.test"
    cat > "$get_jobs_test" << 'EOF'
{
    NAME "Get-Jobs count"
    OPERATION Get-Jobs
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR name requesting-user-name $user
    ATTR keyword which-jobs all
    STATUS successful-ok
}
EOF
    ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "$get_jobs_test" 2>/dev/null | grep -c 'job-id (integer) =' || true
}

start_gated_genuine_job() {
    local gate_file="$1"
    local release_file="$2"
    local active_file="$3"
    rm -f "$release_file" "$active_file"
    touch "$gate_file"
    local pj_test="${TEST_DIR}/genuine_print_job.test"
    cat > "$pj_test" << 'EOF'
{
    NAME "Genuine gated Print-Job"
    OPERATION Print-Job
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR name requesting-user-name $user
    ATTR name job-name "E2AGenuineFaultJob"
    ATTR mimeMediaType document-format application/pdf
    FILE $filename
    STATUS successful-ok
}
EOF
    ipptool -f "${SCRIPT_DIR}/testdata/sample.pdf" "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "$pj_test" >/dev/null 2>&1 &
    GATED_JOB_CLIENT_PID=$!
    for _ in $(seq 1 50); do
        if [[ -f "$active_file" ]] && grep -q '^STATE=processing$' "$active_file" 2>/dev/null; then
            return 0
        fi
        sleep 0.1
    done
    return 1
}

release_gated_genuine_job() {
    local gate_file="$1"
    local release_file="$2"
    touch "$release_file"
    if [[ -n "${GATED_JOB_CLIENT_PID:-}" ]]; then
        wait "$GATED_JOB_CLIENT_PID" 2>/dev/null || true
        unset GATED_JOB_CLIENT_PID
    fi
    for _ in $(seq 1 30); do
        if [[ ! -f "${EMU_JOB_ACTIVE_FILE:-}" ]] || ! grep -q '^STATE=processing$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
            break
        fi
        sleep 0.1
    done
    rm -f "$gate_file" "$release_file"
}

export EMU_JOB_ACTIVE_FILE="${TEST_DIR}/job_active.state"
export EMU_JOB_GATE_FILE="${TEST_DIR}/job_gate.flag"
export EMU_JOB_RELEASE_FILE="${TEST_DIR}/job_gate.release"
export EMU_GATE_TIMEOUT_TENTHS=100

# -------------------------------------------------------------
echo "--- Test 1: Start IPP and SNMP emulators and verify initial healthy agreement ---"
"$EMULATOR" start
"$EMULATOR" start-snmp
"$FAULT_CLI" clear >/dev/null

INITIAL_IPP_PID=$(cat "$TEST_IPP_PID")
INITIAL_JOB_COUNT=$(count_native_ipp_jobs)

assert_test "Test 1: Initial IPP and SNMP startup" '[[ -f "$TEST_IPP_PID" ]] && [[ -f "$TEST_SNMP_PID" ]]'
assert_test "Test 1: Zero artificial jobs on startup + fault clear" '[[ "$INITIAL_JOB_COUNT" -eq 0 ]]'

STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP report HEALTHY" && t1_agree=true || t1_agree=false
assert_test "Test 1: Initial coordinated status reports HEALTHY agreement" '$t1_agree'

# -------------------------------------------------------------
echo ""
echo "--- Test 2: Idle paper-jam rejected; active genuine-job paper-jam agreed ---"
idle_jam_rc=0
"$FAULT_CLI" set paper-jam >/dev/null 2>&1 || idle_jam_rc=$?
snmp_err_after_rejected=$(query_snmp_error)
assert_test "Test 2: Idle paper-jam rejected before mutation" '[[ $idle_jam_rc -ne 0 ]]'
assert_test "Test 2: SNMP untouched on rejected idle paper-jam" '[[ "$snmp_err_after_rejected" =~ "00 00" ]]'

"$EMULATOR" stop >/dev/null 2>&1
"$EMULATOR" start >/dev/null 2>&1
INITIAL_IPP_PID=$(cat "$TEST_IPP_PID")

if start_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"; then
    "$FAULT_CLI" set paper-jam
    ipp_reasons=$(query_ipp_reasons)
    snmp_err=$(query_snmp_error)
    STATUS_OUT=$("$FAULT_CLI" status)
    echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP report PAPER-JAM" && t2_agree=true || t2_agree=false
    release_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE"
else
    t2_agree=false
    ipp_reasons="none"
    snmp_err=""
fi

assert_test "Test 2: Active genuine-job IPP reports media-jam" '[[ "$ipp_reasons" =~ media-jam ]]'
assert_test "Test 2: SNMP reports jammed (0x04)" '[[ "$snmp_err" =~ "04 00" || "$snmp_err" =~ "jam" ]]'
assert_test "Test 2: Coordinated status reports PAPER-JAM agreement" '$t2_agree'

# -------------------------------------------------------------
echo ""
echo "--- Test 3: Idle cover-open rejected; active genuine-job cover-open agreed ---"
"$FAULT_CLI" set --target snmp healthy >/dev/null
"$EMULATOR" stop >/dev/null 2>&1
"$EMULATOR" start >/dev/null 2>&1
"$FAULT_CLI" clear >/dev/null

idle_cov_rc=0
"$FAULT_CLI" set cover-open >/dev/null 2>&1 || idle_cov_rc=$?
assert_test "Test 3: Idle cover-open rejected before mutation" '[[ $idle_cov_rc -ne 0 ]]'

if start_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"; then
    "$FAULT_CLI" set cover-open
    ipp_reasons=$(query_ipp_reasons)
    snmp_err=$(query_snmp_error)
    STATUS_OUT=$("$FAULT_CLI" status)
    echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP report COVER-OPEN" && t3_agree=true || t3_agree=false
    release_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE"
else
    t3_agree=false
    ipp_reasons="none"
    snmp_err=""
fi

assert_test "Test 3: Active genuine-job IPP reports cover-open" '[[ "$ipp_reasons" =~ cover-open ]]'
assert_test "Test 3: SNMP reports doorOpen (0x08)" '[[ "$snmp_err" =~ "08 00" || "$snmp_err" =~ "doorOpen" ]]'
assert_test "Test 3: Coordinated status reports COVER-OPEN agreement" '$t3_agree'

# -------------------------------------------------------------
echo ""
echo "--- Test 4: Idle paper-empty via /media & restart-free recovery ---"
"$EMULATOR" stop >/dev/null 2>&1
"$EMULATOR" start >/dev/null 2>&1
"$FAULT_CLI" clear >/dev/null
pid_before_empty=$(cat "$TEST_IPP_PID")
jobs_before_empty=$(count_native_ipp_jobs)

"$FAULT_CLI" set paper-empty
ipp_reasons=$(query_ipp_reasons)
snmp_err=$(query_snmp_error)
jobs_during_empty=$(count_native_ipp_jobs)
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP report PAPER-EMPTY" && t4_agree=true || t4_agree=false

assert_test "Test 4: IPP reports media-empty-report via /media" '[[ "$ipp_reasons" =~ media-empty ]]'
assert_test "Test 4: SNMP reports noPaper (0x40)" '[[ "$snmp_err" =~ "40 00" || "$snmp_err" =~ "noPaper" ]]'
assert_test "Test 4: Coordinated status reports PAPER-EMPTY agreement" '$t4_agree'
assert_test "Test 4: Zero artificial jobs created during paper-empty" '[[ "$jobs_during_empty" -eq "$jobs_before_empty" ]]'

"$FAULT_CLI" set recovery
pid_after_recovery=$(cat "$TEST_IPP_PID")
ipp_rec_reasons=$(query_ipp_reasons)
jobs_after_recovery=$(count_native_ipp_jobs)
assert_test "Test 4: Recovery cleared media-empty without restarting IPP PID" '[[ "$pid_after_recovery" == "$pid_before_empty" ]] && [[ "$ipp_rec_reasons" == "none" ]]'
assert_test "Test 4: Recovery created zero artificial print jobs" '[[ "$jobs_after_recovery" -eq "$jobs_before_empty" ]]'

# -------------------------------------------------------------
echo ""
echo "--- Test 5: Idle printing rejected; SNMP-only printing reports contradiction ---"
idle_print_rc=0
"$FAULT_CLI" set printing >/dev/null 2>&1 || idle_print_rc=$?
assert_test "Test 5: Idle printing rejected before mutation" '[[ $idle_print_rc -ne 0 ]]'

"$FAULT_CLI" set --target snmp printing
snmp_st=$(query_snmp_status)
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[CONTRADICTION\] SNMP reports PRINTING" && t5_contra=true || t5_contra=false
assert_test "Test 5: SNMP-only printing sets printing(4)" '[[ "$snmp_st" =~ printing\(4\) || "$snmp_st" =~ "4" ]]'
assert_test "Test 5: fault status reports CONTRADICTION (does not infer agreement)" '$t5_contra'

# -------------------------------------------------------------
echo ""
echo "--- Test 6: Idle stopped without owned CUPS queue rejected; SNMP-only stopped works ---"
idle_stop_rc=0
"$FAULT_CLI" set stopped >/dev/null 2>&1 || idle_stop_rc=$?
assert_test "Test 6: Idle stopped without owned CUPS queue rejected" '[[ $idle_stop_rc -ne 0 ]]'

"$FAULT_CLI" set --target snmp stopped
snmp_st=$(query_snmp_status)
assert_test "Test 6: SNMP-only stopped sets other(1)" '[[ "$snmp_st" =~ other\(1\) || "$snmp_st" =~ "1" ]]'

# -------------------------------------------------------------
echo ""
echo "--- Test 7: Coordinated offline and recovery scenario (PID preserved) ---"
"$FAULT_CLI" clear >/dev/null
pid_before_off=$(cat "$TEST_IPP_PID")
"$FAULT_CLI" set offline
sleep 0.2

ipp_unresp=false
if ! timeout 1 ipptool -T 1 "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test >/dev/null 2>&1; then
    ipp_unresp=true
fi
snmp_unresp=false
snmp_res=$(query_snmp_status)
if [[ "$snmp_res" =~ "TIMEOUT" || "$snmp_res" =~ "No Response" ]]; then
    snmp_unresp=true
fi
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP are OFFLINE" && t7_agree=true || t7_agree=false

assert_test "Test 7: IPP TCP socket unresponsive during offline (SIGSTOP)" '$ipp_unresp'
assert_test "Test 7: SNMP UDP requests dropped during offline" '$snmp_unresp'
assert_test "Test 7: Coordinated status reports OFFLINE agreement" '$t7_agree'

"$FAULT_CLI" set recovery
pid_after_off_rec=$(cat "$TEST_IPP_PID")
ipp_rec_reasons=$(query_ipp_reasons)
snmp_rec_st=$(query_snmp_status)
snmp_rec_err=$(query_snmp_error)

assert_test "Test 7: IPP restored with same PID and none reasons" '[[ "$pid_after_off_rec" == "$pid_before_off" ]] && [[ "$ipp_rec_reasons" == "none" ]]'
assert_test "Test 7: SNMP restored to idle(3) with no errors" '[[ "$snmp_rec_st" =~ idle\(3\) || "$snmp_rec_st" =~ INTEGER:\ 3 ]] && [[ "$snmp_rec_err" =~ "00 00" ]]'

# -------------------------------------------------------------
echo ""
echo "--- Test 8: Independent target fault injection (disagreement simulation) ---"
"$FAULT_CLI" set --target ipp paper-empty
ipp_reasons=$(query_ipp_reasons)
snmp_err=$(query_snmp_error)
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[CONTRADICTION\] IPP reports paper-empty" && t8_ipp_contra=true || t8_ipp_contra=false

assert_test "Test 8: IPP-only paper-empty produces media-empty-report in IPP" '[[ "$ipp_reasons" =~ media-empty ]]'
assert_test "Test 8: SNMP remains healthy with 00 00 error" '[[ "$snmp_err" =~ "00 00" ]]'
assert_test "Test 8: Coordinated status reports IPP CONTRADICTION" '$t8_ipp_contra'

"$FAULT_CLI" set --ipp healthy --snmp paper-jam
ipp_reasons=$(query_ipp_reasons)
snmp_err=$(query_snmp_error)
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[CONTRADICTION\] SNMP reports paper-jam" && t8_snmp_contra=true || t8_snmp_contra=false

assert_test "Test 8: SNMP-only fault produces error in SNMP" '[[ "$snmp_err" =~ "04 00" || "$snmp_err" =~ "jam" ]]'
assert_test "Test 8: IPP remains healthy with none reasons" '[[ "$ipp_reasons" == "none" ]]'
assert_test "Test 8: Coordinated status reports SNMP CONTRADICTION" '$t8_snmp_contra'

# -------------------------------------------------------------
echo ""
echo "--- Test 9: Deterministic odometer and consumable control ---"
"$FAULT_CLI" set healthy --counter 9876 --toner 25 --drum 60
cnt_out=$(query_snmp_counter)
assert_test "Test 9: Odometer set deterministically to 9876" '[[ "$cnt_out" =~ "9876" ]]'

"$FAULT_CLI" set healthy
cnt_out_after=$(query_snmp_counter)
assert_test "Test 9: Odometer did NOT auto-increment from fault commands" '[[ "$cnt_out_after" =~ "9876" ]]'

# -------------------------------------------------------------
echo ""
echo "--- Test 10: Startup does not submit artificial print jobs ---"
"$FAULT_CLI" set paper-empty >/dev/null
"$EMULATOR" stop >/dev/null 2>&1
"$EMULATOR" start >/dev/null 2>&1
jobs_after_start=$(count_native_ipp_jobs)
assert_test "Test 10: Restart creates zero artificial print jobs" '[[ "$jobs_after_start" -eq 0 ]]'
"$FAULT_CLI" clear >/dev/null

# -------------------------------------------------------------
echo ""
echo "--- Test 11: fault clear command restores healthy state ---"
"$FAULT_CLI" set paper-empty >/dev/null
"$FAULT_CLI" clear
ipp_clear_reasons=$(query_ipp_reasons)
snmp_clear_err=$(query_snmp_error)
STATUS_OUT=$("$FAULT_CLI" status)
echo "$STATUS_OUT" | grep -q "Status: \[AGREEMENT\] Both IPP and SNMP report HEALTHY" && t11_clear=true || t11_clear=false

assert_test "Test 11: IPP reasons cleared to none" '[[ "$ipp_clear_reasons" == "none" ]]'
assert_test "Test 11: SNMP errors cleared to 00 00" '[[ "$snmp_clear_err" =~ "00 00" ]]'
assert_test "Test 11: Coordinated status reports HEALTHY agreement" '$t11_clear'

# -------------------------------------------------------------
echo ""
echo "--- Test 12: Regression — Failed media control & missing/corrupt control state ---"
rm -f "$EMU_FAULT_STATE_FILE"
missing_ctrl_out=$("$FAULT_CLI" status)
echo "$missing_ctrl_out" | grep -q "Status: \[UNINITIALIZED-CONTROL\]" && t12_missing=true || t12_missing=false
assert_test "Test 12: Missing fault control state never reports confirmed HEALTHY" '$t12_missing'

echo "{corrupt json" > "$EMU_FAULT_STATE_FILE"
corrupt_ctrl_out=$("$FAULT_CLI" status)
echo "$corrupt_ctrl_out" | grep -q "Status: \[ERROR\] Fault control state is corrupt" && t12_corrupt=true || t12_corrupt=false
assert_test "Test 12: Corrupt fault control state fails closed" '$t12_corrupt'
rm -f "$EMU_FAULT_STATE_FILE"
"$FAULT_CLI" clear >/dev/null

"$EMULATOR" stop >/dev/null 2>&1 || true
stopped_empty_rc=0
"$FAULT_CLI" set paper-empty >/dev/null 2>&1 || stopped_empty_rc=$?
assert_test "Test 12: fault set paper-empty returns non-zero when emulator is stopped" '[[ $stopped_empty_rc -ne 0 ]]'

"$EMULATOR" start >/dev/null 2>&1
"$FAULT_CLI" clear >/dev/null 2>&1

# -------------------------------------------------------------
echo ""
echo "--- Test 13: Regression — Failed recovery detection when emulator is stopped ---"
"$EMULATOR" stop >/dev/null 2>&1 || true

recovery_fail_rc=0
"$FAULT_CLI" set recovery >/dev/null 2>&1 || recovery_fail_rc=$?
assert_test "Test 13: fault set recovery returns non-zero when endpoint is unavailable" '[[ $recovery_fail_rc -ne 0 ]]'

"$EMULATOR" start >/dev/null 2>&1
"$FAULT_CLI" clear >/dev/null 2>&1

# -------------------------------------------------------------
echo ""
echo "--- Test 14: Regression — Unrelated PID protection ---"
"$EMULATOR" stop >/dev/null 2>&1 || true
"$EMULATOR" stop-snmp >/dev/null 2>&1 || true

sleep 120 &
DUMMY_PID=$!

echo "$DUMMY_PID" > "$TEST_IPP_PID"
ipp_stop_rc=0
"$EMULATOR" stop >/dev/null 2>&1 || ipp_stop_rc=$?

assert_test "Test 14: emulator stop refuses to signal unrelated PID" '[[ $ipp_stop_rc -ne 0 ]]'
assert_test "Test 14: unrelated process remains alive after stop attempt" 'kill -0 "$DUMMY_PID" 2>/dev/null'

echo "$DUMMY_PID" > "$TEST_SNMP_PID"
snmp_stop_rc=0
"$EMULATOR" stop-snmp >/dev/null 2>&1 || snmp_stop_rc=$?

assert_test "Test 14: stop-snmp refuses to signal unrelated PID" '[[ $snmp_stop_rc -ne 0 ]]'
assert_test "Test 14: unrelated process remains alive after stop-snmp attempt" 'kill -0 "$DUMMY_PID" 2>/dev/null'

kill "$DUMMY_PID" 2>/dev/null || true
wait "$DUMMY_PID" 2>/dev/null || true
rm -f "$TEST_IPP_PID" "$TEST_SNMP_PID"

# Restart for normal state
"$EMULATOR" start >/dev/null 2>&1
"$EMULATOR" start-snmp >/dev/null 2>&1

# -------------------------------------------------------------
echo ""
echo "--- Test 15: Regression — Three-way URI verification and refusal to modify unowned queues ---"
alien_meta="${TEST_DIR}/cups_queue.meta"
export EMU_META_FILE="$alien_meta"
export EMU_CUPS_QUEUE="AlienQueue_Test"

# Case 1: No metadata file exists
unowned_modify_refused=false
if ! "$EMULATOR" verify-queue "AlienQueue_Test" >/dev/null 2>&1; then
    unowned_modify_refused=true
fi
assert_test "Test 15: Refuses queue operations when metadata is missing" '$unowned_modify_refused'

# Case 2: Metadata file exists but points to different queue name
cat > "$alien_meta" << EOF
QUEUE_NAME=DifferentQueue
DEVICE_URI=ipp://${EMU_HOST}:${EMU_PORT}/ipp/print
EOF
wrong_name_refused=false
if ! "$EMULATOR" verify-queue "AlienQueue_Test" >/dev/null 2>&1; then
    wrong_name_refused=true
fi
assert_test "Test 15: Refuses queue operations when metadata queue name does not match" '$wrong_name_refused'

# Case 3: Metadata file exists with correct queue name, but incorrect/alien URI
cat > "$alien_meta" << EOF
QUEUE_NAME=AlienQueue_Test
DEVICE_URI=ipp://alien-printer:631/printers/AlienQueue_Test
EOF

alien_uri_refused=false
if ! "$EMULATOR" verify-queue "AlienQueue_Test" >/dev/null 2>&1; then
    alien_uri_refused=true
fi
assert_test "Test 15: Refuses queue operations when metadata URI points to unrelated printer/endpoint" '$alien_uri_refused'

# Case 4: Refusal to delete queue when metadata URI does not match configured emulator URI
alien_del_refused=false
if ! "$EMULATOR" remove-cups "AlienQueue_Test" >/dev/null 2>&1; then
    alien_del_refused=true
fi
assert_test "Test 15: Refuses remove-cups when metadata URI does not match configured URI" '$alien_del_refused'
assert_test "Test 15: Metadata file preserved when remove-cups is refused" '[[ -f "$alien_meta" ]]'

# Case 5: Refuse to remove or modify baseline system queue without ownership metadata
system_queue_refused=false
if ! "$EMULATOR" remove-cups "DCPT310" >/dev/null 2>&1; then
    system_queue_refused=true
fi
assert_test "Test 15: Refuses queue operations on unowned system CUPS queues" '$system_queue_refused'

rm -f "$alien_meta"
export EMU_CUPS_QUEUE="XeroxGoFaultEmu"

# -------------------------------------------------------------
echo ""
echo "--- Test 16: Regression — Failed CUPS queue deletion preserves metadata ---"
if command -v lpadmin >/dev/null 2>&1 && lpstat -r >/dev/null 2>&1; then
    FAULT_TEST_QUEUE="XeroxGoFaultQ_${$}"
    FAULT_TEST_QUEUE_META="${TEST_DIR}/fault_queue.meta"
    FAULT_TEST_QUEUE_CREATED=false
    export EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE"
    export EMU_META_FILE="$FAULT_TEST_QUEUE_META"

    # Create temporary verified driverless CUPS queue targeting emulator
    if "$EMULATOR" setup-cups >/dev/null 2>&1; then
        # Requirement 6: Record successful test queue creation explicitly
        FAULT_TEST_QUEUE_CREATED=true
        assert_test "Test 16: Setup temporary driverless test queue succeeded" 'lpstat -p "$FAULT_TEST_QUEUE" >/dev/null 2>&1'
        assert_test "Test 16: Verification succeeds on matching configured, metadata, and actual URIs" '"$EMULATOR" verify-queue "$FAULT_TEST_QUEUE" >/dev/null 2>&1'

        # Simulate lpadmin -x failure via mock
        mock_bin_dir="${TEST_DIR}/mock_bin"
        mkdir -p "$mock_bin_dir"
        cat > "${mock_bin_dir}/lpadmin" << 'MOCK_EOF'
#!/usr/bin/env bash
echo "lpadmin: simulated deletion failure" >&2
exit 1
MOCK_EOF
        chmod +x "${mock_bin_dir}/lpadmin"

        simulated_del_failed=false
        PATH="${mock_bin_dir}:${PATH}" "$EMULATOR" remove-cups "$FAULT_TEST_QUEUE" >/dev/null 2>&1 || simulated_del_failed=true

        assert_test "Test 16: remove-cups propagates lpadmin -x failure (non-zero return code)" '$simulated_del_failed'
        assert_test "Test 16: Ownership metadata preserved when deletion fails" '[[ -f "$FAULT_TEST_QUEUE_META" ]]'
        assert_test "Test 16: Queue still exists in CUPS when deletion fails" 'lpstat -p "$FAULT_TEST_QUEUE" >/dev/null 2>&1'

        rm -rf "$mock_bin_dir"

        # Now execute clean removal with real lpadmin
        real_del_succeeded=false
        if "$EMULATOR" remove-cups "$FAULT_TEST_QUEUE" >/dev/null 2>&1; then
            real_del_succeeded=true
            FAULT_TEST_QUEUE_CREATED=false
        fi

        assert_test "Test 16: remove-cups succeeds with real lpadmin" '$real_del_succeeded'
        assert_test "Test 16: Metadata removed only after queue verified deleted from CUPS" '[[ ! -f "$FAULT_TEST_QUEUE_META" ]]'
        assert_test "Test 16: Queue verified deleted from CUPS" '! lpstat -p "$FAULT_TEST_QUEUE" >/dev/null 2>&1'
    fi

    # Reset environment variables
    export EMU_CUPS_QUEUE="XeroxGoFaultEmu"
    export EMU_META_FILE="${TEST_DIR}/cups_queue.meta"
fi

# -------------------------------------------------------------
echo ""
echo "--- Test 17: Regression — Queue-name collision followed by EXIT cleanup preserves existing queue ---"
if command -v lpadmin >/dev/null 2>&1 && lpstat -r >/dev/null 2>&1; then
    COLLISION_FIXTURE_QUEUE=""
    COLLISION_FIXTURE_CREATED=false
    COLLISION_EXPECTED_URI=""

    # Requirement 2 & 3: Before calling lpadmin -p, verify proposed fixture name does not already exist.
    # If occupied, choose another unique name or fail safely without modifying it.
    candidate_base="XeroxGoCollision_${$}"
    candidate_queue="${candidate_base}"
    attempt=1
    while lpstat -p "$candidate_queue" >/dev/null 2>&1 || lpstat -v "$candidate_queue" >/dev/null 2>&1; do
        attempt=$((attempt + 1))
        candidate_queue="${candidate_base}_${attempt}"
        if [[ $attempt -gt 10 ]]; then
            break
        fi
    done

    # Verify candidate is genuinely unused
    candidate_available=false
    if ! lpstat -p "$candidate_queue" >/dev/null 2>&1 && ! lpstat -v "$candidate_queue" >/dev/null 2>&1; then
        candidate_available=true
    fi
    assert_test "Test 17: Candidate fixture queue name verified unused before creation" '$candidate_available'

    if [[ "$candidate_available" == "true" ]]; then
        COLLISION_FIXTURE_QUEUE="$candidate_queue"

        # Create pre-existing fixture queue
        if lpadmin -p "$COLLISION_FIXTURE_QUEUE" -v "file:///dev/null" -E 2>/dev/null; then
            pre_uri=$(lpstat -v "$COLLISION_FIXTURE_QUEUE" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')
            if [[ -n "$pre_uri" && ( "$pre_uri" == "file:///dev/null" || "$pre_uri" == "///dev/null" ) ]] && lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1; then
                # Requirement 4: Record explicit successful creation of fixture queue and expected URI
                COLLISION_EXPECTED_URI="$pre_uri"
                COLLISION_FIXTURE_CREATED=true
            fi
        fi

        assert_test "Test 17: Pre-existing collision fixture queue recorded created" '[[ "$COLLISION_FIXTURE_CREATED" == "true" ]]'

        # Sub-case 1: setup-cups fails due to collision; EXIT trap must preserve the colliding queue
        collision_subshell_out=$(
            bash -c '
                set -euo pipefail
                COLLISION_Q="'"$COLLISION_FIXTURE_QUEUE"'"
                EMULATOR="'"$EMULATOR"'"
                TEST_DIR=$(mktemp -d /tmp/xeroxgo-coll-test-XXXXXX)

                FAULT_TEST_QUEUE="$COLLISION_Q"
                FAULT_TEST_QUEUE_META="${TEST_DIR}/collision_queue.meta"
                FAULT_TEST_QUEUE_CREATED=false

                export EMU_HOST="localhost"
                export EMU_PORT="'"$TEST_IPP_PORT"'"
                export EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE"
                export EMU_META_FILE="$FAULT_TEST_QUEUE_META"

                cleanup_subshell() {
                    if [[ "${FAULT_TEST_QUEUE_CREATED:-false}" == "true" && -n "${FAULT_TEST_QUEUE:-}" ]] && command -v lpadmin >/dev/null 2>&1; then
                        if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
                            EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE" EMU_META_FILE="$FAULT_TEST_QUEUE_META" "$EMULATOR" remove-cups "$FAULT_TEST_QUEUE" >/dev/null 2>&1 || true
                            if ! lpstat -p "$FAULT_TEST_QUEUE" >/dev/null 2>&1; then
                                FAULT_TEST_QUEUE_CREATED=false
                            fi
                        fi
                    fi
                    if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
                        find "$TEST_DIR" -mindepth 1 -not -path "$FAULT_TEST_QUEUE_META" -delete 2>/dev/null || true
                    else
                        rm -rf "$TEST_DIR" 2>/dev/null || true
                    fi
                }
                trap cleanup_subshell EXIT

                # setup-cups must fail because queue already exists
                if "$EMULATOR" setup-cups 2>&1; then
                    FAULT_TEST_QUEUE_CREATED=true
                    echo "UNEXPECTED_SETUP_SUCCESS"
                    exit 1
                fi

                echo "SETUP_FAILED_AS_EXPECTED"
                exit 0
            ' 2>&1
        )

        post_uri=$(lpstat -v "$COLLISION_FIXTURE_QUEUE" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')

        assert_test "Test 17: setup-cups refused existing queue collision" '[[ "$collision_subshell_out" =~ "SETUP_FAILED_AS_EXPECTED" ]]'
        assert_test "Test 17: Colliding CUPS queue preserved after subshell EXIT cleanup" 'lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1'
        assert_test "Test 17: Colliding CUPS queue URI unchanged after subshell EXIT cleanup" '[[ "$pre_uri" == "$post_uri" && -n "$post_uri" ]]'

        # Sub-case 2: Unverified queue deletion refusal during cleanup:
        # Even if FAULT_TEST_QUEUE_CREATED=true were mistakenly set with forged metadata, EXIT cleanup refuses unverified queue deletion
        unverified_trap_out=$(
            bash -c '
                set -euo pipefail
                COLLISION_Q="'"$COLLISION_FIXTURE_QUEUE"'"
                EMULATOR="'"$EMULATOR"'"
                TEST_DIR=$(mktemp -d /tmp/xeroxgo-unver-test-XXXXXX)

                FAULT_TEST_QUEUE="$COLLISION_Q"
                FAULT_TEST_QUEUE_META="${TEST_DIR}/unver_queue.meta"
                FAULT_TEST_QUEUE_CREATED=true

                export EMU_HOST="localhost"
                export EMU_PORT="'"$TEST_IPP_PORT"'"
                export EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE"
                export EMU_META_FILE="$FAULT_TEST_QUEUE_META"

                # Create metadata pointing to emulator URI, but actual CUPS queue points to file:///dev/null
                cat > "$FAULT_TEST_QUEUE_META" << EOF
QUEUE_NAME=${COLLISION_Q}
DEVICE_URI=ipp://localhost:'"$TEST_IPP_PORT"'/ipp/print
EOF

                cleanup_subshell() {
                    if [[ "${FAULT_TEST_QUEUE_CREATED:-false}" == "true" && -n "${FAULT_TEST_QUEUE:-}" ]] && command -v lpadmin >/dev/null 2>&1; then
                        if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
                            EMU_CUPS_QUEUE="$FAULT_TEST_QUEUE" EMU_META_FILE="$FAULT_TEST_QUEUE_META" "$EMULATOR" remove-cups "$FAULT_TEST_QUEUE" 2>&1 || true
                        fi
                    fi
                    if [[ -n "${FAULT_TEST_QUEUE_META:-}" && -f "$FAULT_TEST_QUEUE_META" ]]; then
                        find "$TEST_DIR" -mindepth 1 -not -path "$FAULT_TEST_QUEUE_META" -delete 2>/dev/null || true
                    else
                        rm -rf "$TEST_DIR" 2>/dev/null || true
                    fi
                }
                trap cleanup_subshell EXIT
                exit 0
            ' 2>&1
        )

        post_uri2=$(lpstat -v "$COLLISION_FIXTURE_QUEUE" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')

        assert_test "Test 17: EXIT cleanup refused unverified queue deletion" '[[ "$unverified_trap_out" =~ "Refusing deletion of unverified CUPS queue" ]]'
        assert_test "Test 17: Colliding CUPS queue preserved after unverified EXIT cleanup" 'lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1'
        assert_test "Test 17: Colliding CUPS queue URI still unchanged" '[[ "$pre_uri" == "$post_uri2" && -n "$post_uri2" ]]'

        # Sub-case 3: Requirement 7 & 8: Verify actual CUPS URI matches expected fixture URI before deleting; if mismatched, refuse and preserve
        mismatch_refused=false
        saved_expected_uri="$COLLISION_EXPECTED_URI"
        COLLISION_EXPECTED_URI="file:///unrelated/path"
        if ! cleanup_collision_fixture >/dev/null 2>&1; then
            mismatch_refused=true
        fi
        COLLISION_EXPECTED_URI="$saved_expected_uri"

        assert_test "Test 17: cleanup_collision_fixture refuses deletion on expected URI mismatch" '$mismatch_refused'
        assert_test "Test 17: Queue preserved when expected URI mismatch occurs" 'lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1'

        # Sub-case 4: Requirement 5: Never execute unconditional lpadmin -x for an unverified fixture
        # Test that cleanup_collision_fixture does nothing if COLLISION_FIXTURE_CREATED is false
        unverified_clean_noop=false
        saved_created="$COLLISION_FIXTURE_CREATED"
        COLLISION_FIXTURE_CREATED=false
        if cleanup_collision_fixture >/dev/null 2>&1; then
            if lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1; then
                unverified_clean_noop=true
            fi
        fi
        COLLISION_FIXTURE_CREATED="$saved_created"
        assert_test "Test 17: cleanup_collision_fixture refuses deletion when unverified (CREATED=false)" '$unverified_clean_noop'

        # Sub-case 5: Requirement 6 & 7: Clean up only the exact queue successfully created by the current test
        # after verifying its actual CUPS URI matches the expected fixture URI
        fixture_cleaned=false
        if cleanup_collision_fixture >/dev/null 2>&1; then
            fixture_cleaned=true
        fi
        assert_test "Test 17: Fixture cleanup succeeds on verified matching URI" '$fixture_cleaned'
        assert_test "Test 17: Fixture queue verified deleted after clean removal" '! lpstat -p "$COLLISION_FIXTURE_QUEUE" >/dev/null 2>&1'
        assert_test "Test 17: Fixture creation status reset to false" '[[ "$COLLISION_FIXTURE_CREATED" == "false" ]]'
    fi
fi

# -------------------------------------------------------------
echo ""
echo "--- Test 17b: Fail-closed fault-status and status-snmp regression ---"
"$EMULATOR" fault set healthy >/dev/null
status_healthy=$("$EMULATOR" fault status)
assert_test "Test 17b: Healthy generic state reports HEALTHY" 'echo "$status_healthy" | grep -q "HEALTHY"'

"$EMULATOR" snmp-set -omit-oid 1.3.6.1.2.1.25.3.5.1.2.1 >/dev/null
status_omitted=$("$EMULATOR" fault status)
assert_test "Test 17b: Omitted error-state OID does not report HEALTHY" '! echo "$status_omitted" | grep -q "HEALTHY" && echo "$status_omitted" | grep -q "UNKNOWN"'

"$EMULATOR" snmp-set -unomit-oid 1.3.6.1.2.1.25.3.5.1.2.1 >/dev/null
"$EMULATOR" snmp-set -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString: >/dev/null
status_empty_err=$("$EMULATOR" fault status)
assert_test "Test 17b: Empty error-state payload does not report HEALTHY" '! echo "$status_empty_err" | grep -q "HEALTHY" && echo "$status_empty_err" | grep -q "UNKNOWN"'

"$EMULATOR" snmp-set -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=Integer:0 >/dev/null
status_wrong_type=$("$EMULATOR" fault status)
assert_test "Test 17b: Wrong-type error-state OID reports ERROR and not HEALTHY" '! echo "$status_wrong_type" | grep -q "HEALTHY" && echo "$status_wrong_type" | grep -qE "Status: \[(ERROR|UNKNOWN)\]"'

"$EMULATOR" snmp-set -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:0000 >/dev/null
status_restored=$("$EMULATOR" fault status)
assert_test "Test 17b: Restoring valid clear telemetry restores HEALTHY" 'echo "$status_restored" | grep -q "HEALTHY"'

# Missing / corrupt state inspection must return nonzero and never report HEALTHY
saved_snmp_state=$(cat "$TEST_SNMP_STATE")
rm -f "$TEST_SNMP_STATE"
rc_missing=0
"$EMULATOR" status-snmp >/dev/null 2>&1 || rc_missing=$?
assert_test "Test 17b: status-snmp on missing state returns nonzero" '[[ "$rc_missing" -ne 0 ]]'
status_missing=$("$EMULATOR" fault status)
assert_test "Test 17b: fault status on missing state reports ERROR and not HEALTHY" '! echo "$status_missing" | grep -q "HEALTHY" && echo "$status_missing" | grep -q "ERROR"'

printf '{corrupt-json' > "$TEST_SNMP_STATE"
rc_corrupt=0
"$EMULATOR" status-snmp >/dev/null 2>&1 || rc_corrupt=$?
assert_test "Test 17b: status-snmp on corrupt state returns nonzero" '[[ "$rc_corrupt" -ne 0 ]]'
status_corrupt=$("$EMULATOR" fault status)
assert_test "Test 17b: fault status on corrupt state reports ERROR and not HEALTHY" '! echo "$status_corrupt" | grep -q "HEALTHY" && echo "$status_corrupt" | grep -q "ERROR"'

printf '%s' "$saved_snmp_state" > "$TEST_SNMP_STATE"

# -------------------------------------------------------------
echo ""
echo "--- Test 17c: E2A Concurrency, Interruption, Target Validation & Status Truthfulness ---"
# 1. Target/override exclusion validation
rc_excl1=0
"$FAULT_CLI" set --target snmp --ipp paper-empty healthy >/dev/null 2>&1 || rc_excl1=$?
rc_excl2=0
"$FAULT_CLI" set --target ipp --snmp paper-jam healthy >/dev/null 2>&1 || rc_excl2=$?
rc_excl3=0
"$FAULT_CLI" set --target ipp --counter 999 healthy >/dev/null 2>&1 || rc_excl3=$?
assert_test "Test 17c: Rejects --target snmp with --ipp override" '[[ $rc_excl1 -ne 0 ]]'
assert_test "Test 17c: Rejects --target ipp with --snmp override" '[[ $rc_excl2 -ne 0 ]]'
assert_test "Test 17c: Rejects --target ipp with --counter override" '[[ $rc_excl3 -ne 0 ]]'

# 2. Reject fake unrelated processor.sh marker (wrong PPID)
sleep 5 &
fake_proc_pid=$!
cat > "$EMU_JOB_ACTIVE_FILE" << EOF
JOB_NAME=FakeJob
IPP_JOB_ID=99
USER_NAME=tester
PID=${fake_proc_pid}
STATE=processing
TIMESTAMP=1
EOF
rc_fake_proc=0
"$FAULT_CLI" set paper-jam >/dev/null 2>&1 || rc_fake_proc=$?
kill "$fake_proc_pid" 2>/dev/null || true
wait "$fake_proc_pid" 2>/dev/null || true
rm -f "$EMU_JOB_ACTIVE_FILE"
assert_test "Test 17c: Rejects fake unrelated active-job marker (non-owned PPID)" '[[ $rc_fake_proc -ne 0 ]]'

# 3. Concurrent independent IPP and SNMP mutations (no lost intent updates)
"$FAULT_CLI" clear >/dev/null
"$FAULT_CLI" set --target ipp paper-empty >/dev/null &
p_ipp=$!
"$FAULT_CLI" set --target snmp paper-jam >/dev/null &
p_snmp=$!
wait "$p_ipp" "$p_snmp"
conc_state=$(python3 "${SCRIPT_DIR}/fault_control.py" read "$TEST_FAULT_STATE")
assert_test "Test 17c: Concurrent IPP/SNMP mutations preserve both intents" '[[ "$conc_state" == *"|paper-empty|paper-jam|"* ]]'
"$FAULT_CLI" clear >/dev/null

# 4. Real processor.sh SIGTERM interruption while gated + corrupt control-state rejection
proc_gate="${TEST_DIR}/proc_sig_gate.flag"
proc_active="${TEST_DIR}/proc_sig_active.state"
proc_log="${TEST_DIR}/proc_sig.log"
rm -f "$proc_log" "$proc_active" "${proc_gate}.release"
touch "$proc_gate"
IPP_JOB_NAME="SigTermTestJob" IPP_JOB_ID="77" IPP_JOB_ORIGINATING_USER_NAME="tester" \
    EMU_FAULT_STATE_FILE="$TEST_FAULT_STATE" EMU_JOB_ACTIVE_FILE="$proc_active" \
    EMU_JOB_GATE_FILE="$proc_gate" EMU_GATE_TIMEOUT_TENTHS=100 EMU_PROCESSOR_LOG_FILE="$proc_log" \
    "${SCRIPT_DIR}/processor.sh" </dev/null >/dev/null 2>&1 &
proc_pid=$!
for _ in $(seq 1 40); do
    if [[ -f "$proc_active" ]] && grep -q '^STATE=processing$' "$proc_active" 2>/dev/null; then
        break
    fi
    sleep 0.1
done
kill -TERM "$proc_pid" 2>/dev/null || true
proc_rc=0
wait "$proc_pid" 2>/dev/null || proc_rc=$?
rm -f "$proc_gate"
assert_test "Test 17c: Interrupted processor.sh exits nonzero" '[[ $proc_rc -ne 0 ]]'
assert_test "Test 17c: Interrupted marker records STATE=interrupted" 'grep -q "^STATE=interrupted$" "$proc_active"'
assert_test "Test 17c: Interrupted processor.sh writes no completion record" '[[ ! -f "$proc_log" ]] || ! grep -q "Job completed successfully" "$proc_log"'

corrupt_proc_state="${TEST_DIR}/corrupt_proc.json"
printf '{broken' > "$corrupt_proc_state"
corrupt_proc_rc=0
IPP_JOB_NAME="CorruptStateJob" EMU_FAULT_STATE_FILE="$corrupt_proc_state" \
    "${SCRIPT_DIR}/processor.sh" </dev/null >/dev/null 2>&1 || corrupt_proc_rc=$?
assert_test "Test 17c: processor.sh fails closed on corrupt fault control state" '[[ $corrupt_proc_rc -ne 0 ]]'

# 5. Truthful fault status regressions: non-idle SNMP, missing hrPrinterStatus, fault+printing, stopped IPP/SNMP
"$FAULT_CLI" set --target snmp printing >/dev/null
"$EMULATOR" snmp-set -set-error jammed >/dev/null
status_print_jam=$("$FAULT_CLI" status)
assert_test "Test 17c: PRINTING does not mask blocking hardware fault" 'echo "$status_print_jam" | grep -q "CONTRADICTION.*paper-jam"'

"$EMULATOR" snmp-set -status warmup -clear-all-errors >/dev/null
status_nonidle=$("$FAULT_CLI" status)
assert_test "Test 17c: Non-idle SNMP status does not report HEALTHY" '! echo "$status_nonidle" | grep -q "HEALTHY" && echo "$status_nonidle" | grep -q "NON-IDLE"'

"$EMULATOR" snmp-set -omit-oid 1.3.6.1.2.1.25.3.5.1.1.1 >/dev/null
status_no_st=$("$FAULT_CLI" status)
assert_test "Test 17c: Missing SNMP hrPrinterStatus reports UNKNOWN and not HEALTHY" '! echo "$status_no_st" | grep -q "HEALTHY" && echo "$status_no_st" | grep -q "UNKNOWN"'
"$EMULATOR" snmp-set -unomit-oid 1.3.6.1.2.1.25.3.5.1.1.1 >/dev/null
"$FAULT_CLI" clear >/dev/null

# Stopped IPP -> ERROR; Stopped SNMP -> ERROR
"$EMULATOR" stop >/dev/null
status_ipp_stopped=$("$FAULT_CLI" status)
assert_test "Test 17c: Stopped IPP reports ERROR and not HEALTHY" '! echo "$status_ipp_stopped" | grep -q "HEALTHY" && echo "$status_ipp_stopped" | grep -q "ERROR"'
"$EMULATOR" start >/dev/null
"$EMULATOR" stop-snmp >/dev/null
status_snmp_stopped=$("$FAULT_CLI" status)
assert_test "Test 17c: Stopped SNMP reports ERROR and not HEALTHY" '! echo "$status_snmp_stopped" | grep -q "HEALTHY" && echo "$status_snmp_stopped" | grep -q "ERROR"'
"$EMULATOR" start-snmp >/dev/null

# 6. Active-job paper-jam completion + recovery preserves same PID without restart
pid_before_rec=$(cat "$TEST_IPP_PID")
if start_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"; then
    "$FAULT_CLI" set paper-jam >/dev/null
    release_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE"
    rec_rc=0
    "$FAULT_CLI" set recovery >/dev/null 2>&1 || rec_rc=$?
    pid_after_rec=$(cat "$TEST_IPP_PID")
    reasons_after_rec=$(query_ipp_reasons)
    echo "  Post-job recovery check: pid=${pid_before_rec}->${pid_after_rec}, rc=${rec_rc}, reasons=${reasons_after_rec}"
    assert_test "Test 17c: Post-job recovery never restarts PID and reports truthful result" '[[ "$pid_after_rec" == "$pid_before_rec" ]] && { { [[ $rec_rc -eq 0 ]] && [[ "$reasons_after_rec" == "none" ]]; } || { [[ $rec_rc -ne 0 ]] && [[ "$reasons_after_rec" != "none" ]]; }; }'
else
    assert_test "Test 17c: Post-job recovery setup" 'false'
fi
"$EMULATOR" stop >/dev/null
"$EMULATOR" start >/dev/null
"$FAULT_CLI" clear >/dev/null

# -------------------------------------------------------------
echo ""
echo "--- Test 17d: E2A Final Correctness Regressions ---"
# 1. Deterministic write-failure regression (lock acquisition succeeds, atomic replacement fails; neither IPP nor SNMP mutated)
ro_dir="${TEST_DIR}/ro_fault_dir"
mkdir -p "$ro_dir"
cat > "${ro_dir}/fault_state.json" << 'EOF'
{"scenario":"healthy","target":"both","ipp_scenario":"healthy","snmp_scenario":"healthy","ipp_reasons":[],"ipp_offline":false,"updated_at":"2026-12-02T00:00:00Z"}
EOF
: > "${ro_dir}/fault_state.json.lock"
chmod 0644 "${ro_dir}/fault_state.json" "${ro_dir}/fault_state.json.lock"
chmod 0555 "$ro_dir"
wf_rc=0
"$FAULT_CLI" set --fault-state "${ro_dir}/fault_state.json" paper-empty >/dev/null 2>&1 || wf_rc=$?
chmod 0755 "$ro_dir"
snmp_after_wf=$(query_snmp_error)
ipp_after_wf=$(query_ipp_reasons)
assert_test "Test 17d: Failed atomic fault_state replacement returns nonzero" '[[ $wf_rc -ne 0 ]]'
assert_test "Test 17d: Failed atomic fault_state replacement leaves lock-acquired file unchanged" 'grep -q "\"scenario\":\"healthy\"" "${ro_dir}/fault_state.json"'
assert_test "Test 17d: Failed atomic fault_state replacement prevents SNMP mutation" '[[ "$snmp_after_wf" =~ "00 00" ]]'
assert_test "Test 17d: Failed atomic fault_state replacement prevents IPP mutation" '[[ "$ipp_after_wf" == "none" ]]'

# 2. Disallowed / contradictory ipp_reasons validation
bad_reason_json="${TEST_DIR}/bad_reason.json"
cat > "$bad_reason_json" << 'EOF'
{"scenario":"paper-jam","target":"both","ipp_scenario":"paper-jam","snmp_scenario":"paper-jam","ipp_reasons":["bogus-reason"],"ipp_offline":false,"updated_at":"2026-12-02T00:00:00Z"}
EOF
bad_reason_rc=0
python3 "${SCRIPT_DIR}/fault_control.py" read "$bad_reason_json" >/dev/null 2>&1 || bad_reason_rc=$?
assert_test "Test 17d: Rejects disallowed ipp_reasons value" '[[ $bad_reason_rc -ne 0 ]]'

contra_json="${TEST_DIR}/contra_reason.json"
cat > "$contra_json" << 'EOF'
{"scenario":"healthy","target":"both","ipp_scenario":"healthy","snmp_scenario":"healthy","ipp_reasons":["media-jam"],"ipp_offline":false,"updated_at":"2026-12-02T00:00:00Z"}
EOF
contra_rc=0
python3 "${SCRIPT_DIR}/fault_control.py" read "$contra_json" >/dev/null 2>&1 || contra_rc=$?
assert_test "Test 17d: Rejects contradictory ipp_reasons for healthy scenario" '[[ $contra_rc -ne 0 ]]'

# 3. SIGINT interruption regression on gated processor.sh (collect actual child exit status via parent process)
sigint_gate="${TEST_DIR}/proc_sigint_gate.flag"
sigint_active="${TEST_DIR}/proc_sigint_active.state"
sigint_log="${TEST_DIR}/proc_sigint.log"
sigint_pid_file="${TEST_DIR}/sigint_pid.txt"
sigint_rc_file="${TEST_DIR}/sigint_rc.txt"
rm -f "$sigint_log" "$sigint_active" "${sigint_gate}.release" "$sigint_pid_file" "$sigint_rc_file"
touch "$sigint_gate"
IPP_JOB_NAME="SigIntTestJob" IPP_JOB_ID="88" IPP_JOB_ORIGINATING_USER_NAME="tester" \
    EMU_FAULT_STATE_FILE="$TEST_FAULT_STATE" EMU_JOB_ACTIVE_FILE="$sigint_active" \
    EMU_JOB_GATE_FILE="$sigint_gate" EMU_GATE_TIMEOUT_TENTHS=100 EMU_PROCESSOR_LOG_FILE="$sigint_log" \
    python3 -c '
import signal, subprocess, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
p = subprocess.Popen([sys.argv[1]], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, preexec_fn=lambda: signal.signal(signal.SIGINT, signal.SIG_DFL))
with open(sys.argv[2], "w") as f:
    f.write(str(p.pid))
rc = p.wait(timeout=15)
with open(sys.argv[3], "w") as f:
    f.write(str(rc))
' "${SCRIPT_DIR}/processor.sh" "$sigint_pid_file" "$sigint_rc_file" &
sigint_parent_pid=$!
for _ in $(seq 1 40); do
    if [[ -s "$sigint_pid_file" ]] && [[ -f "$sigint_active" ]] && grep -q '^STATE=processing$' "$sigint_active" 2>/dev/null; then
        break
    fi
    sleep 0.1
done
sigint_pid=$(cat "$sigint_pid_file" 2>/dev/null || echo "")
if [[ -n "$sigint_pid" ]]; then
    kill -INT "$sigint_pid" 2>/dev/null || true
fi
wait "$sigint_parent_pid" 2>/dev/null || true
sigint_rc=$(cat "$sigint_rc_file" 2>/dev/null || echo "")
rm -f "$sigint_gate"
assert_test "Test 17d: SIGINT-interrupted processor.sh collected nonzero exit status via parent" '[[ "$sigint_rc" =~ ^-?[0-9]+$ ]] && [[ "$sigint_rc" -ne 0 ]]'
assert_test "Test 17d: SIGINT-interrupted marker records STATE=interrupted" 'grep -q "^STATE=interrupted$" "$sigint_active"'
assert_test "Test 17d: SIGINT-interrupted processor.sh writes no completion record" '[[ ! -f "$sigint_log" ]] || ! grep -q "Job completed successfully" "$sigint_log"'

# 4. Truthful status classification for unhandled & unrecognized SNMP error bits + printing
"$EMULATOR" snmp-set -status printing -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:1000 >/dev/null
st_notoner=$("$FAULT_CLI" status)
assert_test "Test 17d: noToner + printing reports FAULT (never PRINTING or HEALTHY)" 'echo "$st_notoner" | grep -q "\[FAULT\]" && ! echo "$st_notoner" | grep -q "HEALTHY"'

"$EMULATOR" snmp-set -status idle -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:0100 >/dev/null
st_svc=$("$FAULT_CLI" status)
assert_test "Test 17d: serviceRequested reports FAULT and not HEALTHY" 'echo "$st_svc" | grep -q "\[FAULT\]" && ! echo "$st_svc" | grep -q "HEALTHY"'

"$EMULATOR" snmp-set -status idle -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:0008 >/dev/null
st_outfull=$("$FAULT_CLI" status)
assert_test "Test 17d: outputFull reports FAULT and not HEALTHY" 'echo "$st_outfull" | grep -q "\[FAULT\]" && ! echo "$st_outfull" | grep -q "HEALTHY"'

"$EMULATOR" snmp-set -status idle -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:0001 >/dev/null
st_unrec=$("$FAULT_CLI" status)
assert_test "Test 17d: Unrecognized nonzero error bit reports FAULT and not HEALTHY" 'echo "$st_unrec" | grep -q "\[FAULT\]" && ! echo "$st_unrec" | grep -q "HEALTHY"'
"$FAULT_CLI" clear >/dev/null

# 5. Reject fault set --target snmp when SNMP daemon is stopped
"$EMULATOR" stop-snmp >/dev/null
snmp_stopped_rc=0
"$FAULT_CLI" set --target snmp paper-jam >/dev/null 2>&1 || snmp_stopped_rc=$?
assert_test "Test 17d: Rejects fault set --target snmp when SNMP daemon is stopped" '[[ $snmp_stopped_rc -ne 0 ]]'
"$EMULATOR" start-snmp >/dev/null

# 6. Active paper-empty recovery rejected before mutation
"$EMULATOR" stop >/dev/null
"$EMULATOR" start >/dev/null
"$FAULT_CLI" clear >/dev/null
if start_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"; then
    "$FAULT_CLI" set paper-empty >/dev/null
    act_empty_rec_rc=0
    "$FAULT_CLI" set recovery >/dev/null 2>&1 || act_empty_rec_rc=$?
    release_gated_genuine_job "$EMU_JOB_GATE_FILE" "$EMU_JOB_RELEASE_FILE"
    assert_test "Test 17d: Active paper-empty recovery rejected before mutation" '[[ $act_empty_rec_rc -ne 0 ]]'
else
    assert_test "Test 17d: Active paper-empty setup" 'false'
fi
"$FAULT_CLI" clear >/dev/null

# 7. Recovery must not auto-enable disabled CUPS queue with pending job + generic post-job recovery invariants
export EMU_CUPS_QUEUE="XeroxGoFaultE2A_${$}"
"$EMULATOR" cleanup >/dev/null 2>&1 || true
"$EMULATOR" start >/dev/null
"$EMULATOR" start-snmp >/dev/null
"$FAULT_CLI" clear >/dev/null
gen_pid_before=$(cat "$TEST_IPP_PID")
"$EMULATOR" setup-cups >/dev/null
gen_title="XeroxGo_E2A_Generic_${$}_$(date +%s)"
gen_lp_out=$(lp -d "$EMU_CUPS_QUEUE" -t "$gen_title" "${SCRIPT_DIR}/testdata/sample.pdf" 2>&1)
gen_cups_job_id=$(echo "$gen_lp_out" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
gen_cups_job_num="${gen_cups_job_id##*-}"
cat > "${TEST_DIR}/cups_get_job.test" << 'EOF'
{
    NAME "CUPS Get-Job-Attributes"
    OPERATION Get-Job-Attributes
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri job-uri $uri
    ATTR name requesting-user-name $user
    STATUS successful-ok
}
EOF
gen_cups_state=""
for _ in $(seq 1 150); do
    gen_cups_attrs=$(ipptool -tv "ipp://localhost:631/jobs/${gen_cups_job_num}" "${TEST_DIR}/cups_get_job.test" 2>&1 || true)
    gen_cups_state=$(echo "$gen_cups_attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$gen_cups_state" in
        completed|canceled|aborted) break ;;
    esac
    sleep 0.1
done
assert_test "Test 17d: Genuine CUPS job reached IPP Get-Job-Attributes completed state" '[[ "$gen_cups_state" == "completed" ]]'

cat > "${TEST_DIR}/gen_get_jobs_all.test" << 'EOF'
{
    NAME "Get-Jobs all"
    OPERATION Get-Jobs
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR name requesting-user-name $user
    ATTR keyword which-jobs all
    ATTR keyword requested-attributes job-id,job-name,job-state,job-state-reasons
    STATUS successful-ok
}
EOF
gen_jobs_before_txt=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_DIR}/gen_get_jobs_all.test" 2>&1)
gen_jobs_before=$(echo "$gen_jobs_before_txt" | grep -c 'job-id (integer) =' || true)
gen_native_job_id=$(echo "$gen_jobs_before_txt" | awk '/job-id \(integer\) =/ {print $NF; exit}' || true)
gen_artifact_count=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | wc -l)
gen_artifact_path=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | head -n 1)
gen_odom_before=$(query_snmp_counter)
assert_test "Test 17d: Positively established completed genuine native job before recovery" '[[ "$gen_jobs_before" -eq 1 ]] && [[ -n "$gen_native_job_id" ]] && echo "$gen_jobs_before_txt" | grep -qE "job-name \(nameWithoutLanguage\) = ${gen_title}$" && echo "$gen_jobs_before_txt" | grep -qE "job-state \(enum\) = completed$" && [[ "$gen_artifact_count" -eq 1 && -s "$gen_artifact_path" ]]'

# Disable owned queue, submit pending job, then run recovery -> queue must remain disabled and pending job must NOT execute
"$FAULT_CLI" set stopped >/dev/null
pend_lp_out=$(lp -d "$EMU_CUPS_QUEUE" -t "${gen_title}_pending" "${SCRIPT_DIR}/testdata/sample.pdf" 2>&1)
pend_cups_job_id=$(echo "$pend_lp_out" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
"$FAULT_CLI" set recovery >/dev/null
queue_state_after_rec=$(lpstat -p "$EMU_CUPS_QUEUE" 2>&1 || true)
pend_jobs_after_rec=$(lpstat -o "$EMU_CUPS_QUEUE" 2>&1 || true)
assert_test "Test 17d: Recovery leaves disabled CUPS queue disabled with pending job unexecuted" 'echo "$queue_state_after_rec" | grep -qi "disabled" && echo "$pend_jobs_after_rec" | grep -qF "$pend_cups_job_id"'

"$FAULT_CLI" set paper-empty >/dev/null
"$FAULT_CLI" set recovery >/dev/null
"$FAULT_CLI" set offline >/dev/null
"$FAULT_CLI" set recovery >/dev/null

gen_pid_after=$(cat "$TEST_IPP_PID")
gen_jobs_after_txt=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_DIR}/gen_get_jobs_all.test" 2>&1)
gen_jobs_after=$(echo "$gen_jobs_after_txt" | grep -c 'job-id (integer) =' || true)
gen_native_job_id_after=$(echo "$gen_jobs_after_txt" | awk '/job-id \(integer\) =/ {print $NF; exit}' || true)
gen_artifact_count_after=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | wc -l)
gen_odom_after=$(query_snmp_counter)
pend_jobs_after_all=$(lpstat -o "$EMU_CUPS_QUEUE" 2>&1 || true)
assert_test "Test 17d: Generic post-job recovery preserves PID, job ID/state, artifact, odometer, and pending CUPS job" '[[ "$gen_pid_after" == "$gen_pid_before" ]] && [[ "$gen_jobs_after" -eq 1 ]] && [[ "$gen_native_job_id_after" == "$gen_native_job_id" ]] && echo "$gen_jobs_after_txt" | grep -qE "job-name \(nameWithoutLanguage\) = ${gen_title}$" && echo "$gen_jobs_after_txt" | grep -qE "job-state \(enum\) = completed$" && [[ "$gen_artifact_count_after" -eq 1 && -f "$gen_artifact_path" ]] && [[ "$gen_odom_after" == "$gen_odom_before" ]] && echo "$pend_jobs_after_all" | grep -qF "$pend_cups_job_id"'

cancel -a "$EMU_CUPS_QUEUE" 2>/dev/null || true
cupsenable "$EMU_CUPS_QUEUE" 2>/dev/null || true
"$EMULATOR" remove-cups >/dev/null

# 8. Negative regression tests for communication-loss distinction & missing required tools before mutation
"$FAULT_CLI" clear >/dev/null
fake_snmp_bin="${TEST_DIR}/fake_snmp_bin"
mkdir -p "$fake_snmp_bin"
cat > "${fake_snmp_bin}/snmpget" << 'EOF'
#!/usr/bin/env bash
echo "snmpget: Unknown host (bad-config)" >&2
exit 1
EOF
chmod +x "${fake_snmp_bin}/snmpget"
snmp_err_offline_rc=0
PATH="${fake_snmp_bin}:${PATH}" "$FAULT_CLI" set offline >/dev/null 2>&1 || snmp_err_offline_rc=$?
snmp_err_status_out=$(PATH="${fake_snmp_bin}:${PATH}" "$FAULT_CLI" status 2>&1 || true)
assert_test "Test 17d: Non-timeout snmpget error fails offline verification" '[[ $snmp_err_offline_rc -ne 0 ]]'
assert_test "Test 17d: Non-timeout snmpget error reports [ERROR] in fault status (not OFFLINE/UNREACHABLE)" 'echo "$snmp_err_status_out" | grep -q "\[ERROR\]" && ! echo "$snmp_err_status_out" | grep -q "Live UDP SNMP: OFFLINE"'
"$FAULT_CLI" clear >/dev/null

fake_ipp_bin="${TEST_DIR}/fake_ipp_bin"
mkdir -p "$fake_ipp_bin"
cat > "${fake_ipp_bin}/ipptool" << 'EOF'
#!/usr/bin/env bash
echo 'ipptool: Unable to open "missing.test": No such file or directory' >&2
exit 1
EOF
chmod +x "${fake_ipp_bin}/ipptool"
ipp_err_status_out=$(PATH="${fake_ipp_bin}:${PATH}" "$FAULT_CLI" status 2>&1 || true)
ipp_err_offline_rc=0
PATH="${fake_ipp_bin}:${PATH}" "$FAULT_CLI" set offline >/dev/null 2>&1 || ipp_err_offline_rc=$?
assert_test "Test 17d: Non-timeout ipptool error fails offline verification" '[[ $ipp_err_offline_rc -ne 0 ]]'
assert_test "Test 17d: Non-timeout ipptool error reports [ERROR] in fault status (not OFFLINE/UNREACHABLE)" 'echo "$ipp_err_status_out" | grep -q "\[ERROR\]" && ! echo "$ipp_err_status_out" | grep -q "Communication: UNREACHABLE"'
"$FAULT_CLI" clear >/dev/null

# Missing required tools before mutation (no snmpget / no ipptool in isolated PATH)
build_path_without() {
    local exclude="$1" dest="$2"
    rm -rf "$dest"
    mkdir -p "$dest"
    python3 - "$exclude" "$dest" << 'PY'
import os, sys
exclude, dest = sys.argv[1], sys.argv[2]
for d in os.environ.get("PATH", "").split(":"):
    if not d or not os.path.isdir(d):
        continue
    for name in os.listdir(d):
        if name == exclude:
            continue
        dst = os.path.join(dest, name)
        src = os.path.join(d, name)
        if not os.path.lexists(dst) and os.path.isfile(src) and os.access(src, os.X_OK):
            os.symlink(src, dst)
PY
}

no_snmp_bin="${TEST_DIR}/no_snmp_bin"
build_path_without "snmpget" "$no_snmp_bin"
no_snmp_rc=0
PATH="$no_snmp_bin" "$FAULT_CLI" set paper-empty >/dev/null 2>&1 || no_snmp_rc=$?
assert_test "Test 17d: Missing snmpget fails before mutating IPP or fault state" '[[ $no_snmp_rc -eq 2 ]] && [[ "$(query_ipp_reasons)" == "none" ]] && grep -q "\"scenario\": \"healthy\"" "$TEST_FAULT_STATE"'

no_ipp_bin="${TEST_DIR}/no_ipp_bin"
build_path_without "ipptool" "$no_ipp_bin"
no_ipp_rc=0
PATH="$no_ipp_bin" "$FAULT_CLI" set paper-empty >/dev/null 2>&1 || no_ipp_rc=$?
assert_test "Test 17d: Missing ipptool fails before mutating SNMP or fault state" '[[ $no_ipp_rc -eq 2 ]] && [[ "$(query_snmp_error)" =~ "00 00" ]] && grep -q "\"scenario\": \"healthy\"" "$TEST_FAULT_STATE"'

# 9. MIB-independent (MIBS='') live observations and fault transitions
MIBS='' "$FAULT_CLI" clear >/dev/null
mib_empty_healthy=$(MIBS='' "$FAULT_CLI" status)
MIBS='' "$FAULT_CLI" set paper-empty >/dev/null
mib_empty_pe=$(MIBS='' "$FAULT_CLI" status)
MIBS='' "$FAULT_CLI" set recovery >/dev/null
mib_empty_rec=$(MIBS='' "$FAULT_CLI" status)
MIBS='' "$FAULT_CLI" set --target snmp paper-jam >/dev/null
mib_empty_jam=$(MIBS='' "$FAULT_CLI" status)
MIBS='' "$FAULT_CLI" clear >/dev/null

# 1-byte and 2-byte error-state observations under MIBS=''
"$EMULATOR" snmp-set -status other -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:40 >/dev/null
mib_empty_1b=$(MIBS='' "$FAULT_CLI" status)
"$EMULATOR" snmp-set -status other -set-oid 1.3.6.1.2.1.25.3.5.1.2.1=OctetString:hex:0408 >/dev/null
mib_empty_2b=$(MIBS='' "$FAULT_CLI" status)
MIBS='' "$FAULT_CLI" clear >/dev/null

assert_test "Test 17d: MIBS='' healthy status reports HEALTHY" 'echo "$mib_empty_healthy" | grep -q "HEALTHY"'
assert_test "Test 17d: MIBS='' paper-empty transition reports PAPER-EMPTY agreement" 'echo "$mib_empty_pe" | grep -q "PAPER-EMPTY"'
assert_test "Test 17d: MIBS='' recovery restores HEALTHY" 'echo "$mib_empty_rec" | grep -q "HEALTHY"'
assert_test "Test 17d: MIBS='' SNMP-only paper-jam reports CONTRADICTION" 'echo "$mib_empty_jam" | grep -q "CONTRADICTION"'
assert_test "Test 17d: MIBS='' 1-byte and 2-byte error states parsed accurately" 'echo "$mib_empty_1b" | grep -q "flags=noPaper" && echo "$mib_empty_2b" | grep -q "flags=jammed,outputFull"'

# -------------------------------------------------------------
echo ""
echo "--- Test 18: Safe cleanup of all emulator resources ---"
"$EMULATOR" cleanup

assert_test "Test 18: IPP PID file deleted" '[[ ! -f "$TEST_IPP_PID" ]]'
assert_test "Test 18: SNMP PID file deleted" '[[ ! -f "$TEST_SNMP_PID" ]]'
assert_test "Test 18: Fault state file deleted" '[[ ! -f "$TEST_FAULT_STATE" ]]'

echo ""
echo "============================================================"
echo "  Fault Smoke Test Results:"
echo "    PASSED:  ${PASSED_COUNT}"
echo "    FAILED:  ${FAILED_COUNT}"
echo "============================================================"

if [[ "$FAILED_COUNT" -gt 0 ]]; then
    exit 1
fi
exit 0
