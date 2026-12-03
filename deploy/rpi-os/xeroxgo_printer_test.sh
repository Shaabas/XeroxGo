#!/usr/bin/env bash
# xeroxgo_printer_test.sh - Focused unit & safety tests for deploy/rpi-os/xeroxgo-printer

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PRINTER_CTL="${SCRIPT_DIR}/xeroxgo-printer"

TEST_TMP=$(mktemp -d /tmp/xeroxgo-printer-test.XXXXXX)
trap 'rm -rf "$TEST_TMP"' EXIT

PASS=0
FAIL=0

pass() { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1" >&2; FAIL=$((FAIL + 1)); }

BIN_DIR="${TEST_TMP}/bin"
EMU_DIR="${TEST_TMP}/emu"
mkdir -p "$BIN_DIR" "$EMU_DIR"

ENV_FILE="${TEST_TMP}/xeroxgo-kiosk.env"
STATE_DB="${TEST_TMP}/state.db"
LOCK_FILE="${TEST_TMP}/printer.lock"
SVC_STATE_FILE="${TEST_TMP}/svc_state"
CALL_LOG="${TEST_TMP}/calls.log"
MOCK_CFG="${TEST_TMP}/mock.cfg"

reset_env() {
    cat > "$ENV_FILE" <<'EOF'
# Existing kiosk configuration
XEROXGO_CLOUD_WS_URL=wss://xeroxgo-cloud.onrender.com/ws
XEROXGO_KIOSK_ID=kiosk-demo
XEROXGO_CUPS_PRINTER=HPTankTest
XEROXGO_NATIVE_IPP_URI=ipp://10.42.0.210:631/ipp/print
XEROXGO_SNMP_TARGET=10.42.0.210
XEROXGO_SNMP_PORT=161
XEROXGO_PRINTER_MODEL="HP LaserJet Tank 1020w"
XEROXGO_IDLE_QR_CONTENT=https://xeroxgo.vercel.app
XEROXGO_KIOSK_SECRET=super_secret_token_do_not_clobber
EOF
    chmod 600 "$ENV_FILE"

    cat > "${EMU_DIR}/emu.env" <<'EOF'
export EMU_PROFILE=hp-1020w
export EMU_EXECUTION_MODE=synthetic
export EMU_HOST=localhost
export EMU_PORT=18631
export EMU_NAME=XeroxGoHP1020wEmu
export EMU_CUPS_QUEUE=XeroxGoHP1020wEmu
export SNMP_HOST=127.0.0.1
export SNMP_PORT=1161
EOF

    rm -f "$STATE_DB" "$CALL_LOG" "$LOCK_FILE"
    sqlite3 "$STATE_DB" <<'SQL'
CREATE TABLE jobs (
    job_id TEXT PRIMARY KEY,
    status TEXT NOT NULL,
    submitted_to_printer INTEGER NOT NULL DEFAULT 0,
    outcome_version INTEGER NOT NULL DEFAULT 0,
    outcome_synced_version INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE printer_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    estimated_sheets INTEGER NOT NULL CHECK (estimated_sheets >= 0),
    is_calibrated INTEGER NOT NULL DEFAULT 0
);
INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version)
VALUES ('job_ok', 'FAILED_REFUNDABLE', 1, 2, 2);
INSERT INTO printer_state (id, estimated_sheets, is_calibrated) VALUES (1, 50, 0);
SQL

    echo "active" > "$SVC_STATE_FILE"
    cat > "$MOCK_CFG" <<'EOF'
ACTIVE_CUPS_QUEUE=
MISSING_QUEUE=
EMU_URI=ipp://localhost:18631/ipp/print
PHYS_URI=ipp://10.42.0.210:631/ipp/print
EMU_HEALTH=ok
EMU_PAPER=142
EMU_COUNTER=68557
FAIL_REFILL=0
POST_STOP_INJECT_JOB=0
EOF
}

# Install mock commands in BIN_DIR
cat > "${BIN_DIR}/systemctl" <<EOF
#!/usr/bin/env bash
cmd="\${1:-}"; svc="\${2:-}"
echo "systemctl \$cmd \$svc" >> "$CALL_LOG"
case "\$cmd" in
    is-active)
        if [[ "\${1:-}" == "--quiet" || "\${2:-}" == "--quiet" || "\${3:-}" == "--quiet" ]]; then
            [[ "\$(cat "$SVC_STATE_FILE")" == "active" ]]
        else
            cat "$SVC_STATE_FILE"
        fi
        ;;
    stop)
        echo "inactive" > "$SVC_STATE_FILE"
        source "$MOCK_CFG"
        if [[ "\$POST_STOP_INJECT_JOB" == "1" ]]; then
            sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('job_race', 'SPOOLING', 0, 1, 0);"
        fi
        ;;
    start)
        echo "active" > "$SVC_STATE_FILE"
        ;;
esac
EOF
# Handle `systemctl is-active --quiet svc` where --quiet is $2
cat > "${BIN_DIR}/systemctl" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "is-active" ]]; then
    if [[ "\${2:-}" == "--quiet" ]]; then
        [[ "\$(cat "$SVC_STATE_FILE")" == "active" ]]
        exit \$?
    fi
    cat "$SVC_STATE_FILE"
    exit 0
fi
echo "systemctl \$1 \$2" >> "$CALL_LOG"
if [[ "\${1:-}" == "stop" ]]; then
    echo "inactive" > "$SVC_STATE_FILE"
    source "$MOCK_CFG"
    if [[ "\$POST_STOP_INJECT_JOB" == "1" ]]; then
        sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('job_race', 'SPOOLING', 0, 1, 0);"
    fi
elif [[ "\${1:-}" == "start" ]]; then
    echo "active" > "$SVC_STATE_FILE"
fi
EOF

cat > "${BIN_DIR}/lpstat" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
case "\${1:-}" in
    -p)
        q="\${2:-}"
        [[ "\$q" != "\$MISSING_QUEUE" ]] || exit 1
        echo "printer \$q is idle."
        ;;
    -v)
        q="\${2:-}"
        if [[ "\$q" == "XeroxGoHP1020wEmu" ]]; then
            echo "device for XeroxGoHP1020wEmu: \$EMU_URI"
        elif [[ "\$q" == "HPTankTest" ]]; then
            echo "device for HPTankTest: \$PHYS_URI"
        fi
        ;;
    -o)
        q="\${2:-}"
        if [[ -n "\$ACTIVE_CUPS_QUEUE" && "\$q" == "\$ACTIVE_CUPS_QUEUE" ]]; then
            echo "\${q}-99 root 1024 Thu 03 Dec 2026"
        fi
        ;;
esac
EOF

cat > "${BIN_DIR}/snmpget" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
oid="\${*: -1}"
if [[ "\$oid" == "1.3.6.1.2.1.43.8.2.1.10.1.1" ]]; then
    echo "\$EMU_PAPER"
else
    echo "\$EMU_COUNTER"
fi
EOF

cat > "${EMU_DIR}/emulator.sh" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
if [[ "\${1:-}" == "fault" && "\${2:-}" == "status" ]]; then
    if [[ "\$EMU_HEALTH" != "ok" ]]; then
        echo "Status: [ERROR] Emulator offline"
        exit 1
    fi
    echo "Status: [AGREEMENT] Both IPP and SNMP report HEALTHY / IDLE."
fi
EOF

cat > "${BIN_DIR}/xeroxgo-kiosk" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
echo "kiosk \$*" >> "$CALL_LOG"
if [[ "\$FAIL_REFILL" == "1" ]]; then
    echo "Simulated refill failure" >&2
    exit 1
fi
sheets=""
for arg in "\$@"; do
    case "\$arg" in
        --refill=*) sheets="\${arg#--refill=}" ;;
    esac
done
sqlite3 "$STATE_DB" "UPDATE printer_state SET estimated_sheets=\${sheets}, is_calibrated=1 WHERE id=1;"
EOF

chmod +x "${BIN_DIR}/systemctl" "${BIN_DIR}/lpstat" "${BIN_DIR}/snmpget" "${EMU_DIR}/emulator.sh" "${BIN_DIR}/xeroxgo-kiosk"

run_ctl() {
    PATH="${BIN_DIR}:${PATH}" \
    XEROXGO_ENV_FILE="$ENV_FILE" \
    XEROXGO_STATE_DB="$STATE_DB" \
    XEROXGO_KIOSK_BIN="${BIN_DIR}/xeroxgo-kiosk" \
    XEROXGO_EMU_DIR="$EMU_DIR" \
    XEROXGO_EMU_ENV_FILE="${EMU_DIR}/emu.env" \
    XEROXGO_LOCK_FILE="$LOCK_FILE" \
    "$PRINTER_CTL" "$@"
}

# 1. Switch to emulator
reset_env
if out=$(run_ctl emulator 2>&1) && \
   grep -q '^XEROXGO_CUPS_PRINTER=XeroxGoHP1020wEmu$' "$ENV_FILE" && \
   grep -q '^XEROXGO_NATIVE_IPP_URI=ipp://localhost:18631/ipp/print$' "$ENV_FILE" && \
   grep -q '^XEROXGO_SNMP_TARGET=127.0.0.1$' "$ENV_FILE" && \
   grep -q '^XEROXGO_SNMP_PORT=1161$' "$ENV_FILE" && \
   grep -q '^XEROXGO_KIOSK_SECRET=super_secret_token_do_not_clobber$' "$ENV_FILE" && \
   [[ "$(sqlite3 "$STATE_DB" "SELECT estimated_sheets || '|' || is_calibrated FROM printer_state;")" == "142|1" ]] && \
   [[ "$(cat "$SVC_STATE_FILE")" == "active" ]]; then
    pass "Switch to emulator calibrated to 142 sheets and preserved secrets"
else
    fail "Switch to emulator failed: ${out:-}"
fi

# 2. Repeated selection of emulator is a safe no-op
: > "$CALL_LOG"
if out=$(run_ctl emulator 2>&1) && [[ ! -s "$CALL_LOG" ]] && echo "$out" | grep -q "no restart or recalibration needed"; then
    pass "Repeated emulator selection skipped restart and recalibration"
else
    fail "Repeated emulator selection should not restart or recalibrate: ${out:-} calls=$(cat "$CALL_LOG")"
fi

# 3. Switch to physical 75
if out=$(run_ctl physical 75 2>&1) && \
   grep -q '^XEROXGO_CUPS_PRINTER=HPTankTest$' "$ENV_FILE" && \
   grep -q '^XEROXGO_NATIVE_IPP_URI=ipp://10.42.0.210:631/ipp/print$' "$ENV_FILE" && \
   grep -q '^XEROXGO_SNMP_TARGET=10.42.0.210$' "$ENV_FILE" && \
   grep -q '^XEROXGO_SNMP_PORT=161$' "$ENV_FILE" && \
   grep -q '^XEROXGO_KIOSK_SECRET=super_secret_token_do_not_clobber$' "$ENV_FILE" && \
   [[ "$(sqlite3 "$STATE_DB" "SELECT estimated_sheets || '|' || is_calibrated FROM printer_state;")" == "75|1" ]]; then
    pass "Switch to physical 75 calibrated and preserved secrets"
else
    fail "Switch to physical 75 failed: ${out:-}"
fi

# 4. Repeated selection of physical 75 is a safe no-op
: > "$CALL_LOG"
if out=$(run_ctl physical 75 2>&1) && [[ ! -s "$CALL_LOG" ]] && echo "$out" | grep -q "no restart or recalibration needed"; then
    pass "Repeated physical selection skipped restart and recalibration"
else
    fail "Repeated physical selection should not restart or recalibrate"
fi

# 5. Status is read-only
: > "$CALL_LOG"
if st_out=$(run_ctl status 2>&1) && [[ ! -s "$CALL_LOG" ]] && echo "$st_out" | grep -q "Mode:.*physical"; then
    pass "Status is read-only and reports current physical mode"
else
    fail "Status check failed: ${st_out:-}"
fi

# 6. Reject active CUPS job
reset_env
sed -i 's/^ACTIVE_CUPS_QUEUE=.*/ACTIVE_CUPS_QUEUE=HPTankTest/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must reject switch when active CUPS job exists"
else
    pass "Rejected switch with active CUPS job"
fi

# 7. Reject nonterminal SQLite job
reset_env
sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('j2', 'PRINTING', 1, 1, 1);"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must reject switch when nonterminal job exists"
else
    pass "Rejected switch with nonterminal SQLite job"
fi

# 8. Reject pending outcome sync
reset_env
sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('j3', 'FAILED_REFUNDABLE', 1, 2, 0);"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must reject switch with pending outcome synchronization"
else
    pass "Rejected switch with pending outcome synchronization"
fi

# 9. Reject invalid physical sheet counts
reset_env
for bad in "" "-1" "151" "abc"; do
    if [[ -z "$bad" ]]; then
        if run_ctl physical >/dev/null 2>&1; then fail "Accepted empty physical sheets"; fi
    else
        if run_ctl physical "$bad" >/dev/null 2>&1; then fail "Accepted invalid physical sheets '$bad'"; fi
    fi
done
pass "Rejected invalid physical sheet counts"

# 10. Reject unavailable target & invalid emulator inventory
reset_env
sed -i 's/^EMU_PAPER=.*/EMU_PAPER=-2/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must reject negative emulator inventory"
else
    pass "Rejected invalid emulator inventory (-2)"
fi

reset_env
sed -i 's/^MISSING_QUEUE=.*/MISSING_QUEUE=XeroxGoHP1020wEmu/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must reject missing CUPS queue"
else
    pass "Rejected missing target CUPS queue"
fi

# 11. Failed calibration leaves kiosk safely stopped
reset_env
sed -i 's/^FAIL_REFILL=0/FAIL_REFILL=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail when calibration fails"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" ]]; then
    pass "Failed calibration left kiosk safely stopped"
else
    fail "Kiosk was restarted after calibration failure"
fi

# 12. Post-shutdown admission race leaves kiosk safely stopped without mutating env
reset_env
sed -i 's/^POST_STOP_INJECT_JOB=0/POST_STOP_INJECT_JOB=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must abort when post-shutdown SQLite check detects new nonterminal job"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" ]] && grep -q '^XEROXGO_CUPS_PRINTER=HPTankTest$' "$ENV_FILE"; then
    pass "Post-shutdown admission race aborted cleanly and left kiosk stopped"
else
    fail "Post-shutdown admission race mutated env or restarted kiosk"
fi

# 13. Concurrent switch rejected via flock
reset_env
(
    flock -x 9
    sleep 1
) 9>"$LOCK_FILE" &
LOCK_PID=$!
sleep 0.1
if run_ctl emulator >/dev/null 2>&1; then
    wait "$LOCK_PID" 2>/dev/null || true
    fail "Concurrent switch should fail when lock is held"
else
    wait "$LOCK_PID" 2>/dev/null || true
    pass "Concurrent switch attempt rejected via flock"
fi

echo "============================================================"
echo "  xeroxgo-printer Test Results: PASSED=${PASS}, FAILED=${FAIL}"
echo "============================================================"
[[ "$FAIL" -eq 0 ]]
