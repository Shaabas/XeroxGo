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
PROC_ROOT="${TEST_TMP}/proc"
mkdir -p "$BIN_DIR" "$EMU_DIR" "$PROC_ROOT"

ENV_FILE="${TEST_TMP}/xeroxgo-kiosk.env"
STATE_DB="${TEST_TMP}/state.db"
LOCK_FILE="${TEST_TMP}/printer.lock"
INTERLOCK_FILE="${TEST_TMP}/xeroxgo-printer.switching"
SVC_STATE_FILE="${TEST_TMP}/svc_state"
CALL_LOG="${TEST_TMP}/calls.log"
MOCK_CFG="${TEST_TMP}/mock.cfg"

# Use current shell PID as a live PID for MainPID checks
MOCK_MAIN_PID="$$"
mkdir -p "${PROC_ROOT}/${MOCK_MAIN_PID}"

write_proc_cmdline() {
    local q="$1" ipp="$2" shost="$3" sport="$4"
    python3 - "${PROC_ROOT}/${MOCK_MAIN_PID}/cmdline" "$q" "$ipp" "$shost" "$sport" <<'PY'
import sys
path, q, ipp, shost, sport = sys.argv[1:6]
args = [
    "/home/xg1/xeroxgo-kiosk",
    f"--cups-printer={q}",
    f"--native-ipp-uri={ipp}",
    f"--snmp-target={shost}",
    f"--snmp-port={sport}",
]
with open(path, "wb") as fh:
    fh.write(b"\x00".join(a.encode() for a in args) + b"\x00")
PY
}
export -f write_proc_cmdline
export PROC_ROOT MOCK_MAIN_PID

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

    rm -f "$STATE_DB" "$CALL_LOG" "$LOCK_FILE" "$INTERLOCK_FILE"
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
    write_proc_cmdline "HPTankTest" "ipp://10.42.0.210:631/ipp/print" "10.42.0.210" "161"
    cat > "$MOCK_CFG" <<'EOF'
ACTIVE_CUPS_QUEUE=
MISSING_QUEUE=
CUPS_SCHED_OK=1
CUPS_LPSTAT_O_FAIL=0
EMU_URI=ipp://localhost:18631/ipp/print
PHYS_URI=ipp://10.42.0.210:631/ipp/print
PHYS_IPP_OK=1
PHYS_SNMP_OK=1
EMU_STATUS_MODE=healthy
EMU_PAPER=142
EMU_COUNTER=68557
FAIL_REFILL=0
POST_STOP_INJECT_JOB=0
STALE_UNIT=0
NEED_DAEMON_RELOAD=no
FORCE_BAD_DAEMON_ARGS=0
FAIL_START=0
FAIL_MAINPID_QUERY=0
EOF
}

# Single clean busctl + systemctl mocks
cat > "${BIN_DIR}/busctl" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
for arg in "\$@"; do
    case "\$arg" in
        GetUnit)
            echo 'o "/org/freedesktop/systemd1/unit/xeroxgo_2dkiosk_2eservice"'
            exit 0
            ;;
        Conditions)
            if [[ "\$STALE_UNIT" == "1" ]]; then
                echo 'a(sbbsi) 0'
            else
                echo "a(sbbsi) 1 \"ConditionPathExists\" false true \"${INTERLOCK_FILE}\" 0"
            fi
            exit 0
            ;;
    esac
done
exit 1
EOF
chmod +x "${BIN_DIR}/busctl"

cat > "${BIN_DIR}/systemctl" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
case "\${1:-}" in
    is-active)
        if [[ "\${2:-}" == "--quiet" ]]; then
            unit="\${3:-}"
            if [[ "\$unit" == "xeroxgo-cups-repair.socket" ]]; then
                [[ "\${REPAIR_HELPER_INSTALLED:-1}" == "1" && "\$(cat "${TEST_TMP}/repair_sock_state" 2>/dev/null || echo active)" == "active" ]]
                exit \$?
            elif [[ "\$unit" == "xeroxgo-cups-repair.service" ]]; then
                [[ "\${REPAIR_HELPER_INSTALLED:-1}" == "1" && "\$(cat "${TEST_TMP}/repair_svc_state" 2>/dev/null || echo active)" == "active" ]]
                exit \$?
            fi
            [[ "\$(cat "$SVC_STATE_FILE")" == "active" ]]
            exit \$?
        fi
        cat "$SVC_STATE_FILE"
        exit 0
        ;;
    show)
        prop=""
        for arg in "\$@"; do
            case "\$arg" in
                -p) ;;
                --value) ;;
                NeedDaemonReload|ExecStart|Conditions|ActiveState|SubState|MainPID) prop="\$arg" ;;
            esac
        done
        if [[ "\$2" == "-p" ]]; then prop="\$3"; fi
        case "\$prop" in
            NeedDaemonReload)
                echo "\$NEED_DAEMON_RELOAD"
                ;;
            ExecStart)
                if [[ "\$STALE_UNIT" == "1" ]]; then
                    echo "{ path=/home/xg1/xeroxgo-kiosk ; argv[]=/home/xg1/xeroxgo-kiosk --cups-printer=\${XEROXGO_CUPS_PRINTER} }"
                else
                    echo "{ path=/home/xg1/xeroxgo-kiosk ; argv[]=/home/xg1/xeroxgo-kiosk --cups-printer=\\\${XEROXGO_CUPS_PRINTER} --native-ipp-uri=\\\${XEROXGO_NATIVE_IPP_URI} --snmp-target=\\\${XEROXGO_SNMP_TARGET} --snmp-port=\\\${XEROXGO_SNMP_PORT} }"
                fi
                ;;
            Conditions)
                echo "[unprintable]"
                ;;
            ActiveState)
                cat "$SVC_STATE_FILE"
                ;;
            SubState)
                if [[ "\$(cat "$SVC_STATE_FILE")" == "active" ]]; then echo "running"; else echo "dead"; fi
                ;;
            MainPID)
                if [[ "\$FAIL_MAINPID_QUERY" == "1" ]]; then
                    echo "Failed to query MainPID" >&2
                    exit 1
                fi
                if [[ "\$(cat "$SVC_STATE_FILE")" == "active" ]]; then echo "${MOCK_MAIN_PID}"; else echo "0"; fi
                ;;
            *)
                echo "${MOCK_MAIN_PID}"
                ;;
        esac
        exit 0
        ;;
    cat)
        if [[ "\${2:-}" == "xeroxgo-cups-repair.socket" || "\${2:-}" == "xeroxgo-cups-repair.service" ]]; then
            [[ "\${REPAIR_HELPER_INSTALLED:-1}" == "1" ]] || exit 1
        fi
        cat <<UNIT
[Unit]
ConditionPathExists=!${INTERLOCK_FILE}
[Service]
ExecStart=/home/xg1/xeroxgo-kiosk --cups-printer=\\\${XEROXGO_CUPS_PRINTER} --native-ipp-uri=\\\${XEROXGO_NATIVE_IPP_URI} --snmp-target=\\\${XEROXGO_SNMP_TARGET} --snmp-port=\\\${XEROXGO_SNMP_PORT}
UNIT
        exit 0
        ;;
    stop)
        echo "systemctl stop \${2:-}" >> "$CALL_LOG"
        if [[ "\${2:-}" == "xeroxgo-cups-repair.socket" ]]; then
            echo "inactive" > "${TEST_TMP}/repair_sock_state"
            exit 0
        elif [[ "\${2:-}" == "xeroxgo-cups-repair.service" ]]; then
            echo "inactive" > "${TEST_TMP}/repair_svc_state"
            exit 0
        fi
        echo "inactive" > "$SVC_STATE_FILE"
        if [[ "\$POST_STOP_INJECT_JOB" == "1" ]]; then
            sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('job_race', 'SPOOLING', 0, 1, 0);"
        fi
        ;;
    start)
        echo "systemctl start \${2:-}" >> "$CALL_LOG"
        if [[ "\${2:-}" == "xeroxgo-cups-repair.socket" ]]; then
            if [[ -e "$INTERLOCK_FILE" ]]; then
                echo "ConditionPathExists=!${INTERLOCK_FILE} was not met" >&2
                exit 1
            fi
            echo "active" > "${TEST_TMP}/repair_sock_state"
            exit 0
        fi
        if [[ "\$FAIL_START" == "1" ]]; then
            echo "Simulated start failure" >&2
            exit 1
        fi
        if [[ -e "$INTERLOCK_FILE" ]]; then
            echo "ConditionPathExists=!${INTERLOCK_FILE} was not met" >&2
            exit 1
        fi
        if [[ "\$FORCE_BAD_DAEMON_ARGS" == "1" ]]; then
            write_proc_cmdline "WrongQueue" "ipp://wrong:631/ipp/print" "10.0.0.99" "999"
        else
            cur_q=\$(sed -n 's/^XEROXGO_CUPS_PRINTER=//p' "$ENV_FILE")
            cur_ipp=\$(sed -n 's/^XEROXGO_NATIVE_IPP_URI=//p' "$ENV_FILE")
            cur_sh=\$(sed -n 's/^XEROXGO_SNMP_TARGET=//p' "$ENV_FILE")
            cur_sp=\$(sed -n 's/^XEROXGO_SNMP_PORT=//p' "$ENV_FILE")
            write_proc_cmdline "\$cur_q" "\$cur_ipp" "\$cur_sh" "\$cur_sp"
        fi
        echo "active" > "$SVC_STATE_FILE"
        ;;
esac
EOF

cat > "${BIN_DIR}/lpstat" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
case "\${1:-}" in
    -r)
        [[ "\$CUPS_SCHED_OK" == "1" ]] || { echo "scheduler is not running"; exit 1; }
        echo "scheduler is running"
        ;;
    -p)
        q="\${2:-}"
        if [[ "\$q" == "\$MISSING_QUEUE" ]]; then
            echo "lpstat: Unknown destination \"\${q}\"." >&2
            exit 1
        fi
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
        [[ "\$CUPS_LPSTAT_O_FAIL" == "0" ]] || { echo "lpstat: Connection refused" >&2; exit 1; }
        q="\${2:-}"
        if [[ -n "\$ACTIVE_CUPS_QUEUE" && "\$q" == "\$ACTIVE_CUPS_QUEUE" ]]; then
            echo "\${q}-99 root 1024 Thu 03 Dec 2026"
        fi
        ;;
esac
EOF

cat > "${BIN_DIR}/ipptool" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
if [[ "\$PHYS_IPP_OK" != "1" ]]; then
    echo "ipptool: Unable to connect to 10.42.0.210:631" >&2
    exit 1
fi
echo "status-code = successful-ok (successful-ok)"
EOF

cat > "${BIN_DIR}/snmpget" <<EOF
#!/usr/bin/env bash
source "$MOCK_CFG"
if [[ "\$*" == *"10.42.0.210"* ]]; then
    if [[ "\$PHYS_SNMP_OK" != "1" ]]; then
        echo "Timeout: No Response from 10.42.0.210:161" >&2
        exit 1
    fi
    echo ".1.3.6.1.2.1.25.3.5.1.1.1 = INTEGER: 3"
    echo ".1.3.6.1.2.1.1.1.0 = STRING: HP LaserJet Tank 1020w"
    exit 0
fi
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
    case "\$EMU_STATUS_MODE" in
        healthy)
            cat <<OUT
============================================================
  XeroxGo Coordinated Fault Controller Status
============================================================
Configured Fault Intent (VALID): healthy
  IPP Profile:  hp-1020w
  SNMP Profile: hp-1020w
  Target:       both
  IPP Intent:   healthy (reasons: [], offline: false)
  SNMP Intent:  healthy

--- IPP Subsystem Telemetry ---
  IPP Emulator:  RUNNING (PID: 55092)
  Endpoint:      ipp://localhost:18631/ipp/print
  Communication: ONLINE
  printer-state:               idle
  printer-state-reasons:       none
  printer-is-accepting-jobs:   true

--- SNMP Subsystem Telemetry ---
  SNMP Emulator: RUNNING (PID: 55037)
  Endpoint:      127.0.0.1:1161 (UDP, community: public)
  SNMP Emulator State (profile=hp-1020w):
    Offline:     false
    Status:      IDLE (3)
  Live UDP SNMP: ONLINE (hrPrinterStatus=3, error_present=true, raw_bytes=0x0000, flags=none)

--- Coordinated Telemetry Analysis ---
  Status: [AGREEMENT] Both IPP and SNMP report HEALTHY / IDLE.
============================================================
OUT
            exit 0
            ;;
        printing)
            cat <<OUT
  IPP Profile:  hp-1020w
  SNMP Profile: hp-1020w
  Endpoint:      ipp://localhost:18631/ipp/print
  printer-state:               processing
  Endpoint:      127.0.0.1:1161 (UDP, community: public)
    Status:      PRINTING (4)
  Live UDP SNMP: ONLINE (hrPrinterStatus=4, error_present=true, raw_bytes=0x0000, flags=none)
  Status: [AGREEMENT] Both IPP and SNMP report PRINTING.
OUT
            exit 0
            ;;
        unknown)
            cat <<OUT
  IPP Profile:  hp-1020w
  SNMP Profile: hp-1020w
  Endpoint:      ipp://localhost:18631/ipp/print
  printer-state:               idle
  Endpoint:      127.0.0.1:1161 (UDP, community: public)
    Status:      IDLE (3)
  Live UDP SNMP: ONLINE (hrPrinterStatus=3, error_present=false, raw_bytes=0x0000, flags=none)
  Status: [UNKNOWN] SNMP is ONLINE, but error-state telemetry is missing.
OUT
            exit 0
            ;;
        contradiction)
            cat <<OUT
  IPP Profile:  hp-1020w
  SNMP Profile: hp-1020w
  Endpoint:      ipp://localhost:18631/ipp/print
  printer-state:               idle
  Endpoint:      127.0.0.1:1161 (UDP, community: public)
    Status:      OTHER (1)
  Live UDP SNMP: ONLINE (hrPrinterStatus=1, error_present=true, raw_bytes=0x4000, flags=noPaper)
  Status: [CONTRADICTION] IPP and SNMP disagree.
OUT
            exit 0
            ;;
        wrong_profile)
            cat <<OUT
  IPP Profile:  generic
  SNMP Profile: generic
  Endpoint:      ipp://localhost:18631/ipp/print
  printer-state:               idle
  Endpoint:      127.0.0.1:1161 (UDP, community: public)
    Status:      IDLE (3)
  Live UDP SNMP: ONLINE (hrPrinterStatus=3, error_present=true, raw_bytes=0x0000, flags=none)
  Status: [AGREEMENT] Both IPP and SNMP report HEALTHY / IDLE.
OUT
            exit 0
            ;;
    esac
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

chmod +x "${BIN_DIR}/systemctl" "${BIN_DIR}/lpstat" "${BIN_DIR}/ipptool" "${BIN_DIR}/snmpget" "${EMU_DIR}/emulator.sh" "${BIN_DIR}/xeroxgo-kiosk"

run_ctl() {
    PATH="${BIN_DIR}:${PATH}" \
    XEROXGO_ENV_FILE="$ENV_FILE" \
    XEROXGO_STATE_DB="$STATE_DB" \
    XEROXGO_KIOSK_BIN="${BIN_DIR}/xeroxgo-kiosk" \
    XEROXGO_EMU_DIR="$EMU_DIR" \
    XEROXGO_EMU_ENV_FILE="${EMU_DIR}/emu.env" \
    XEROXGO_LOCK_FILE="$LOCK_FILE" \
    XEROXGO_INTERLOCK_FILE="$INTERLOCK_FILE" \
    XEROXGO_PROC_ROOT="$PROC_ROOT" \
    "$PRINTER_CTL" "$@"
}

# 1. Switch away from unavailable physical hardware -> emulator succeeds
reset_env
sed -i 's/^PHYS_IPP_OK=1/PHYS_IPP_OK=0/' "$MOCK_CFG"
sed -i 's/^PHYS_SNMP_OK=1/PHYS_SNMP_OK=0/' "$MOCK_CFG"
if out=$(run_ctl emulator 2>&1) && \
   grep -q '^XEROXGO_CUPS_PRINTER=XeroxGoHP1020wEmu$' "$ENV_FILE" && \
   grep -q '^XEROXGO_KIOSK_SECRET=super_secret_token_do_not_clobber$' "$ENV_FILE" && \
   [[ "$(sqlite3 "$STATE_DB" "SELECT estimated_sheets || '|' || is_calibrated FROM printer_state;")" == "142|1" ]] && \
   [[ ! -e "$INTERLOCK_FILE" ]] && \
   [[ "$(cat "$SVC_STATE_FILE")" == "active" ]]; then
    pass "Switched away from unavailable physical hardware to emulator (142 sheets)"
else
    fail "Switch to emulator failed: ${out:-}"
fi

# 2. Repeated selection of emulator is a safe no-op when MainPID args match
: > "$CALL_LOG"
if out=$(run_ctl emulator 2>&1) && [[ ! -s "$CALL_LOG" ]] && echo "$out" | grep -q "no restart or recalibration needed"; then
    pass "Repeated emulator selection skipped restart and recalibration"
else
    fail "Repeated emulator selection should not restart or recalibrate: ${out:-}"
fi

# 3. Running daemon args differing from selected config triggers restart even on repeated env selection
write_proc_cmdline "HPTankTest" "ipp://10.42.0.210:631/ipp/print" "10.42.0.210" "161"
: > "$CALL_LOG"
if out=$(run_ctl emulator 2>&1) && grep -q "systemctl start" "$CALL_LOG"; then
    pass "Mismatched running daemon args forced restart on repeated selection"
else
    fail "Mismatched running daemon args should have forced restart: ${out:-}"
fi

# 4. Switch to physical 75
sed -i 's/^PHYS_IPP_OK=0/PHYS_IPP_OK=1/' "$MOCK_CFG"
sed -i 's/^PHYS_SNMP_OK=0/PHYS_SNMP_OK=1/' "$MOCK_CFG"
if out=$(run_ctl physical 75 2>&1) && \
   grep -q '^XEROXGO_CUPS_PRINTER=HPTankTest$' "$ENV_FILE" && \
   grep -q '^XEROXGO_KIOSK_SECRET=super_secret_token_do_not_clobber$' "$ENV_FILE" && \
   [[ "$(sqlite3 "$STATE_DB" "SELECT estimated_sheets || '|' || is_calibrated FROM printer_state;")" == "75|1" ]]; then
    pass "Switched to physical 75 and preserved secrets"
else
    fail "Switch to physical 75 failed: ${out:-}"
fi

# 5. Unavailable physical target rejected
reset_env
sed -i 's/^PHYS_IPP_OK=1/PHYS_IPP_OK=0/' "$MOCK_CFG"
if run_ctl physical 75 >/dev/null 2>&1; then
    fail "Must reject switch to unreachable physical IPP target"
else
    pass "Rejected unavailable physical IPP target"
fi
sed -i 's/^PHYS_IPP_OK=0/PHYS_IPP_OK=1/' "$MOCK_CFG"
sed -i 's/^PHYS_SNMP_OK=1/PHYS_SNMP_OK=0/' "$MOCK_CFG"
if run_ctl physical 75 >/dev/null 2>&1; then
    fail "Must reject switch to unreachable physical SNMP target"
else
    pass "Rejected unavailable physical SNMP target"
fi

# 6. Canonical fault-status outputs with exit code 0: reject non-healthy / non-idle / wrong-profile
for bad_mode in printing unknown contradiction wrong_profile; do
    reset_env
    sed -i "s/^EMU_STATUS_MODE=.*/EMU_STATUS_MODE=${bad_mode}/" "$MOCK_CFG"
    if run_ctl emulator >/dev/null 2>&1; then
        fail "Accepted emulator fault status mode '${bad_mode}' with exit 0"
    fi
done
pass "Rejected printing, unknown, contradiction, and wrong_profile emulator status outputs"

# 7. Failed CUPS queries fail closed (no || true swallowing)
reset_env
sed -i 's/^CUPS_SCHED_OK=1/CUPS_SCHED_OK=0/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail closed when CUPS scheduler query fails"
else
    pass "Failed CUPS scheduler query failed closed"
fi
reset_env
sed -i 's/^CUPS_LPSTAT_O_FAIL=0/CUPS_LPSTAT_O_FAIL=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail closed when lpstat -o fails"
else
    pass "Failed lpstat -o query failed closed"
fi

# 8. Updated unit on disk but stale loaded systemd config (NeedDaemonReload=yes or stale ExecStart) rejected before stop
reset_env
sed -i 's/^NEED_DAEMON_RELOAD=no/NEED_DAEMON_RELOAD=yes/' "$MOCK_CFG"
: > "$CALL_LOG"
if run_ctl emulator >/dev/null 2>&1 || grep -q "systemctl stop" "$CALL_LOG"; then
    fail "Must reject NeedDaemonReload=yes even when unit on disk is updated"
else
    pass "Rejected NeedDaemonReload=yes before stopping daemon"
fi
reset_env
sed -i 's/^STALE_UNIT=0/STALE_UNIT=1/' "$MOCK_CFG"
: > "$CALL_LOG"
if run_ctl emulator >/dev/null 2>&1 || grep -q "systemctl stop" "$CALL_LOG"; then
    fail "Must reject stale loaded ExecStart/Conditions before stopping daemon"
else
    pass "Rejected stale loaded ExecStart/Conditions before stopping daemon"
fi

# 9. Active CUPS job, nonterminal SQLite job, pending outcome sync, invalid sheet counts
reset_env
sed -i 's/^ACTIVE_CUPS_QUEUE=.*/ACTIVE_CUPS_QUEUE=HPTankTest/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then fail "Accepted active CUPS job"; fi
pass "Rejected active CUPS job"

reset_env
sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('j2', 'PRINTING', 1, 1, 1);"
if run_ctl emulator >/dev/null 2>&1; then fail "Accepted nonterminal job"; fi
pass "Rejected nonterminal SQLite job"

reset_env
sqlite3 "$STATE_DB" "INSERT INTO jobs (job_id, status, submitted_to_printer, outcome_version, outcome_synced_version) VALUES ('j3', 'FAILED_REFUNDABLE', 1, 2, 0);"
if run_ctl emulator >/dev/null 2>&1; then fail "Accepted pending outcome sync"; fi
pass "Rejected pending outcome synchronization"

reset_env
for bad in "" "-1" "151" "abc"; do
    if [[ -z "$bad" ]]; then
        if run_ctl physical >/dev/null 2>&1; then fail "Accepted empty physical sheets"; fi
    else
        if run_ctl physical "$bad" >/dev/null 2>&1; then fail "Accepted invalid physical sheets '$bad'"; fi
    fi
done
pass "Rejected invalid physical sheet counts"

# 10. Failed calibration sets interlock, leaves daemon stopped, blocks systemctl start, and recovers on rerun
reset_env
sed -i 's/^FAIL_REFILL=0/FAIL_REFILL=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail when calibration fails"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" && -e "$INTERLOCK_FILE" ]]; then
    if PATH="${BIN_DIR}:${PATH}" systemctl start xeroxgo-kiosk.service >/dev/null 2>&1; then
        fail "systemd start must be refused while interlock exists"
    fi
    pass "Failed calibration left kiosk stopped with persistent interlock blocking startup"
else
    fail "Failed calibration did not leave kiosk stopped and interlocked"
fi

# Recover from interrupted switch by rerunning safely
sed -i 's/^FAIL_REFILL=1/FAIL_REFILL=0/' "$MOCK_CFG"
if out=$(run_ctl emulator 2>&1) && [[ ! -e "$INTERLOCK_FILE" && "$(cat "$SVC_STATE_FILE")" == "active" ]]; then
    pass "Recovered cleanly from interrupted switch and cleared interlock"
else
    fail "Recovery from interrupted switch failed: ${out:-}"
fi

# 11. Post-shutdown admission race leaves kiosk stopped and env untouched
reset_env
sed -i 's/^POST_STOP_INJECT_JOB=0/POST_STOP_INJECT_JOB=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must abort on post-shutdown admission race"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" ]] && grep -q '^XEROXGO_CUPS_PRINTER=HPTankTest$' "$ENV_FILE"; then
    pass "Post-shutdown admission race aborted cleanly and left kiosk stopped"
else
    fail "Post-shutdown admission race mutated env or restarted kiosk"
fi

# 12. Post-start daemon arg mismatch & failed start restore interlock and stop daemon
reset_env
sed -i 's/^FORCE_BAD_DAEMON_ARGS=0/FORCE_BAD_DAEMON_ARGS=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail when started daemon has mismatched args"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" && -e "$INTERLOCK_FILE" ]]; then
    pass "Post-start mismatched daemon args restored interlock and stopped service"
else
    fail "Service remained active or interlock missing after mismatched daemon args"
fi

reset_env
sed -i 's/^FAIL_START=0/FAIL_START=1/' "$MOCK_CFG"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Must fail when systemctl start fails"
elif [[ "$(cat "$SVC_STATE_FILE")" == "inactive" && -e "$INTERLOCK_FILE" ]]; then
    pass "Failed systemctl start restored interlock and left service stopped"
else
    fail "Interlock missing or service active after failed systemctl start"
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

# 14. Status is read-only
: > "$CALL_LOG"
if st_out=$(run_ctl status 2>&1) && [[ ! -s "$CALL_LOG" ]] && echo "$st_out" | grep -q "Switch Interlock: clear"; then
    pass "Status is strictly read-only"
else
    fail "Status check failed: ${st_out:-}"
fi

# 15. Missing service account cannot trigger root execution
reset_env
: > "$CALL_LOG"
if out=$(XEROXGO_TEST_AS_ROOT=1 XEROXGO_SERVICE_USER=nonexistent_xg_user run_ctl emulator 2>&1); then
    fail "Must fail closed when service account does not exist under root"
elif echo "$out" | grep -q "does not exist; refusing to execute user-owned code as root" && [[ ! -s "$CALL_LOG" ]]; then
    pass "Missing service account failed closed without root execution"
else
    fail "Missing service account error mismatch: ${out:-}"
fi

# 16. Physical-mode recovery message includes required sheet count
reset_env
sed -i 's/^FAIL_REFILL=0/FAIL_REFILL=1/' "$MOCK_CFG"
if out=$(run_ctl physical 75 2>&1); then
    fail "Physical calibration failure should fail"
elif echo "$out" | grep -q "sudo xeroxgo-printer physical 75"; then
    pass "Physical-mode recovery message includes sheet count (75)"
else
    fail "Physical-mode recovery message missing sheet count: ${out:-}"
fi

# 17. Failed MainPID query cannot be interpreted as PID 0
reset_env
sed -i 's/^FAIL_MAINPID_QUERY=0/FAIL_MAINPID_QUERY=1/' "$MOCK_CFG"
if out=$(run_ctl emulator 2>&1); then
    fail "Must fail closed when MainPID query fails after stop"
elif echo "$out" | grep -q "Failed to query MainPID"; then
    pass "Failed MainPID query failed closed instead of defaulting to PID 0"
else
    fail "Unexpected error on failed MainPID query: ${out:-}"
fi

# 18. Shutdown order, socket reactivation prevention, interrupted switch, and missing helper units
reset_env
: > "$CALL_LOG"
echo "active" > "${TEST_TMP}/repair_sock_state"
echo "active" > "${TEST_TMP}/repair_svc_state"
if run_ctl emulator >/dev/null 2>&1; then
    kiosk_stop_line=$(grep -n "systemctl stop xeroxgo-kiosk.service" "$CALL_LOG" | head -n1 | cut -d: -f1)
    sock_stop_line=$(grep -n "systemctl stop xeroxgo-cups-repair.socket" "$CALL_LOG" | head -n1 | cut -d: -f1)
    svc_stop_line=$(grep -n "systemctl stop xeroxgo-cups-repair.service" "$CALL_LOG" | head -n1 | cut -d: -f1)
    sock_start_line=$(grep -n "systemctl start xeroxgo-cups-repair.socket" "$CALL_LOG" | head -n1 | cut -d: -f1)
    kiosk_start_line=$(grep -n "systemctl start xeroxgo-kiosk.service" "$CALL_LOG" | head -n1 | cut -d: -f1)
    if [[ -n "$kiosk_stop_line" && -n "$sock_stop_line" && -n "$svc_stop_line" && -n "$sock_start_line" && -n "$kiosk_start_line" ]] &&
       (( kiosk_stop_line < sock_stop_line && sock_stop_line < svc_stop_line && svc_stop_line < sock_start_line && sock_start_line < kiosk_start_line )); then
        pass "Physical->emulator switch enforces stop(daemon -> socket -> repair) and start(socket -> daemon)"
    else
        fail "Unexpected shutdown/startup order in CALL_LOG: kiosk_stop=$kiosk_stop_line sock_stop=$sock_stop_line svc_stop=$svc_stop_line sock_start=$sock_start_line kiosk_start=$kiosk_start_line"
    fi
else
    fail "Physical->emulator switch failed"
fi

: > "$CALL_LOG"
echo "active" > "${TEST_TMP}/repair_sock_state"
echo "active" > "${TEST_TMP}/repair_svc_state"
if run_ctl physical 100 >/dev/null 2>&1 &&
   grep -q "systemctl stop xeroxgo-cups-repair.socket" "$CALL_LOG" &&
   grep -q "systemctl start xeroxgo-cups-repair.socket" "$CALL_LOG"; then
    pass "Emulator->physical switch stops and restores xeroxgo-cups-repair.socket"
else
    fail "Emulator->physical switch did not manage xeroxgo-cups-repair.socket"
fi

reset_env
sed -i 's/^FAIL_REFILL=0/FAIL_REFILL=1/' "$MOCK_CFG"
: > "$CALL_LOG"
echo "active" > "${TEST_TMP}/repair_sock_state"
echo "active" > "${TEST_TMP}/repair_svc_state"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Interrupted switch should fail"
elif [[ -f "$INTERLOCK_FILE" ]] &&
     grep -q "systemctl stop xeroxgo-cups-repair.socket" "$CALL_LOG" &&
     ! grep -q "systemctl start xeroxgo-cups-repair.socket" "$CALL_LOG" &&
     [[ "$(cat "${TEST_TMP}/repair_sock_state")" == "inactive" ]]; then
    pass "Interrupted switch keeps repair socket inactive and interlock active"
else
    fail "Interrupted switch did not keep repair socket inactive with interlock"
fi

# 19. Safe behavior when repair helper units are not installed
reset_env
: > "$CALL_LOG"
if REPAIR_HELPER_INSTALLED=0 run_ctl emulator >/dev/null 2>&1 &&
   ! grep -q "xeroxgo-cups-repair" "$CALL_LOG"; then
    pass "Switch succeeds cleanly when repair helper units are not installed"
else
    fail "Switch failed or touched repair units when not installed"
fi

# 20. Daemon startup failure with repair units installed stops repair socket/service and restores interlock
reset_env
sed -i 's/^FAIL_START=0/FAIL_START=1/' "$MOCK_CFG"
: > "$CALL_LOG"
echo "active" > "${TEST_TMP}/repair_sock_state"
echo "active" > "${TEST_TMP}/repair_svc_state"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Daemon start failure should fail"
elif [[ -f "$INTERLOCK_FILE" ]] &&
     [[ "$(cat "${TEST_TMP}/repair_sock_state")" == "inactive" ]] &&
     [[ "$(cat "${TEST_TMP}/svc_state")" == "inactive" ]] &&
     [[ "$(tail -n1 "$CALL_LOG")" == "systemctl stop xeroxgo-cups-repair.socket" ]]; then
    pass "Daemon start failure stops repair socket and restores interlock"
else
    fail "Daemon start failure did not stop repair socket and restore interlock"
fi

# 21. Post-start verification failure with repair units installed stops repair socket/service and restores interlock
reset_env
sed -i 's/^FORCE_BAD_DAEMON_ARGS=0/FORCE_BAD_DAEMON_ARGS=1/' "$MOCK_CFG"
: > "$CALL_LOG"
echo "active" > "${TEST_TMP}/repair_sock_state"
echo "active" > "${TEST_TMP}/repair_svc_state"
if run_ctl emulator >/dev/null 2>&1; then
    fail "Post-start verification failure should fail"
elif [[ -f "$INTERLOCK_FILE" ]] &&
     [[ "$(cat "${TEST_TMP}/repair_sock_state")" == "inactive" ]] &&
     [[ "$(cat "${TEST_TMP}/svc_state")" == "inactive" ]] &&
     [[ "$(tail -n1 "$CALL_LOG")" == "systemctl stop xeroxgo-cups-repair.socket" ]]; then
    pass "Post-start verification failure stops repair socket and restores interlock"
else
    fail "Post-start verification failure did not stop repair socket and restore interlock"
fi

echo "============================================================"
echo "  xeroxgo-printer Test Results: PASSED=${PASS}, FAILED=${FAIL}"
echo "============================================================"
[[ "$FAIL" -eq 0 ]]
