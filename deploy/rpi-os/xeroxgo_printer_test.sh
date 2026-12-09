#!/usr/bin/env bash
# xeroxgo_printer_test.sh - Focused unit & safety tests for dual-mode deploy/rpi-os/xeroxgo-printer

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

PHYS_ENV="${TEST_TMP}/xeroxgo-kiosk"
EMU_ENV="${TEST_TMP}/xeroxgo-kiosk-emu"
ACTIVE_LINK="${TEST_TMP}/run/active-kiosk.env"
PHYS_DB="${TEST_TMP}/physical.db"
EMU_DB="${TEST_TMP}/emulator.db"
LOCK_FILE="${TEST_TMP}/printer.lock"
INTERLOCK_FILE="${TEST_TMP}/xeroxgo-printer.switching"
CALL_LOG="${TEST_TMP}/calls.log"
MOCK_CFG="${TEST_TMP}/mock.cfg"
UNIT_STATE_DIR="${TEST_TMP}/units"
mkdir -p "$UNIT_STATE_DIR"

MOCK_MAIN_PID="$$"
mkdir -p "${PROC_ROOT}/${MOCK_MAIN_PID}"

write_proc_cmdline() {
    local tid="$1" q="$2" ipp="$3" shost="$4" sport="$5" db="$6" viewer="${7:-}" trusted_cidr="${8:-}"
    python3 - "${PROC_ROOT}/${MOCK_MAIN_PID}/cmdline" "$tid" "$q" "$ipp" "$shost" "$sport" "$db" "$viewer" "$trusted_cidr" <<'PY'
import sys
path, tid, q, ipp, shost, sport, db, viewer, trusted_cidr = sys.argv[1:10]
args = [
    "/home/xg1/xeroxgo-kiosk",
    f"--kiosk-id={tid}",
    f"--cups-printer={q}",
    f"--native-ipp-uri={ipp}",
    f"--snmp-target={shost}",
    f"--snmp-port={sport}",
    f"--state-db={db}",
]
if viewer:
    args.append(f"--viewer-addr={viewer}")
    args.append("--enable-browser-input=true")
    args.append(f"--viewer-trusted-cidr={trusted_cidr}")
with open(path, "wb") as fh:
    fh.write(b"\x00".join(a.encode() for a in args) + b"\x00")
PY
}
export -f write_proc_cmdline
export PROC_ROOT MOCK_MAIN_PID UNIT_STATE_DIR PHYS_DB EMU_DB

init_db() {
    local db="$1" sheets="$2" cal="$3"
    sqlite3 "$db" "
CREATE TABLE jobs (
    job_id TEXT PRIMARY KEY,
    status TEXT NOT NULL,
    outcome_version INTEGER NOT NULL DEFAULT 0,
    outcome_synced_version INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE printer_state (
    id INTEGER PRIMARY KEY,
    estimated_sheets INTEGER NOT NULL,
    is_calibrated INTEGER NOT NULL
);
INSERT INTO printer_state (id, estimated_sheets, is_calibrated) VALUES (1, ${sheets}, ${cal});
"
}

reset_fixture() {
    cat > "$PHYS_ENV" <<'EOF'
XEROXGO_CLOUD_WS_URL=wss://xeroxgo-cloud.onrender.com/ws
XEROXGO_KIOSK_ID=kiosk-demo
XEROXGO_CUPS_PRINTER=HPTankTest
XEROXGO_NATIVE_IPP_URI=ipp://10.42.0.210:631/ipp/print
XEROXGO_SNMP_TARGET=10.42.0.210
XEROXGO_SNMP_PORT=161
XEROXGO_KIOSK_SECRET=physical_secret_do_not_clobber
EOF
    chmod 600 "$PHYS_ENV"

    cat > "$EMU_ENV" <<'EOF'
XEROXGO_CLOUD_WS_URL=wss://xeroxgo-cloud.onrender.com/ws
XEROXGO_KIOSK_ID=kiosk-emu
XEROXGO_CUPS_PRINTER=XeroxGoHP1020wEmu
XEROXGO_NATIVE_IPP_URI=ipp://localhost:18631/ipp/print
XEROXGO_SNMP_TARGET=127.0.0.1
XEROXGO_SNMP_PORT=1161
XEROXGO_VIEWER_ADDR=0.0.0.0:8081
XEROXGO_VIEWER_TRUSTED_CIDR=10.108.99.0/24
XEROXGO_KIOSK_SECRET=emulator_secret_do_not_clobber
EOF
    chmod 600 "$EMU_ENV"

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

    cat > "${EMU_DIR}/emulator.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
source "${MOCK_CFG}"
if [[ "${1:-}" == "fault" && "${2:-}" == "status" ]]; then
    if [[ "${EMU_HEALTHY:-1}" == "0" ]]; then
        echo "Status: [ERROR] Emulator offline"
        exit 0
    fi
    cat <<'OUT'
Status: [AGREEMENT] Both IPP and SNMP report HEALTHY / IDLE.
IPP Profile: hp-1020w
SNMP Profile: hp-1020w
Endpoint: ipp://localhost:18631/ipp/print
Endpoint: 127.0.0.1:1161 (UDP)
printer-state: idle
Status: IDLE (3)
Live UDP SNMP: ONLINE (hrPrinterStatus=3, paper=88)
OUT
fi
EOF
    chmod +x "${EMU_DIR}/emulator.sh"

    rm -f "$PHYS_DB" "$EMU_DB" "$CALL_LOG" "$LOCK_FILE" "$INTERLOCK_FILE" "$ACTIVE_LINK"
    mkdir -p "$(dirname "$ACTIVE_LINK")"
    init_db "$PHYS_DB" 75 1
    init_db "$EMU_DB" 88 1
    ln -s "$PHYS_ENV" "$ACTIVE_LINK"

    echo "active" > "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.active"
    echo "enabled" > "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.enabled"
    echo "inactive" > "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active"
    echo "disabled" > "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.enabled"
    echo "inactive" > "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active"
    echo "disabled" > "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.enabled"
    echo "inactive" > "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active"
    echo "disabled" > "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.enabled"
    echo "active" > "${UNIT_STATE_DIR}/xeroxgo-cups-repair.socket.active"
    echo "inactive" > "${UNIT_STATE_DIR}/xeroxgo-cups-repair.service.active"

    write_proc_cmdline "kiosk-demo" "HPTankTest" "ipp://10.42.0.210:631/ipp/print" "10.42.0.210" "161" "$PHYS_DB" ""

    cat > "$MOCK_CFG" <<'EOF'
EMU_HEALTHY=1
FAIL_EMU_START=0
FAIL_PHYS_START=0
START_OPPOSITE_ON_EMU=0
EOF
}

# Mock system binaries
cat > "${BIN_DIR}/systemctl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
source "${MOCK_CFG}"
echo "systemctl $*" >> "${CALL_LOG}"
cmd="${1:-}"
shift || true
case "$cmd" in
    is-active)
        quiet=0
        if [[ "${1:-}" == "--quiet" ]]; then quiet=1; shift; fi
        unit="$1"
        st=$(cat "${UNIT_STATE_DIR}/${unit}.active" 2>/dev/null || echo "inactive")
        [[ "$quiet" -eq 0 ]] && echo "$st"
        [[ "$st" == "active" ]]
        ;;
    is-enabled)
        unit="$1"
        cat "${UNIT_STATE_DIR}/${unit}.enabled" 2>/dev/null || echo "disabled"
        ;;
    enable)
        if [[ "${FAIL_ENABLE:-0}" == "1" ]]; then
            echo "Failed to enable $*" >&2
            exit 1
        fi
        for unit in "$@"; do echo "enabled" > "${UNIT_STATE_DIR}/${unit}.enabled"; done
        ;;
    disable)
        if [[ "${FAIL_DISABLE:-0}" == "1" ]]; then
            echo "Failed to disable $*" >&2
            exit 1
        fi
        for unit in "$@"; do echo "disabled" > "${UNIT_STATE_DIR}/${unit}.enabled"; done
        ;;
    cat)
        unit="$1"
        [[ -f "${UNIT_STATE_DIR}/${unit}.active" ]]
        ;;
    show)
        prop=""
        while [[ $# -gt 0 ]]; do
            case "$1" in
                -p) prop="$2"; shift 2 ;;
                --value) shift ;;
                *) unit="$1"; shift ;;
            esac
        done
        st=$(cat "${UNIT_STATE_DIR}/${unit}.active" 2>/dev/null || echo "inactive")
        case "$prop" in
            NeedDaemonReload) echo "no" ;;
            ExecStart)
                if [[ "$unit" == "xeroxgo-kiosk-emu.service" ]]; then
                    echo "--kiosk-id=kiosk-emu --cups-printer=XeroxGoHP1020wEmu --native-ipp-uri=ipp://localhost:18631/ipp/print --snmp-target=127.0.0.1 --snmp-port=1161 --state-db=${EMU_DB} --viewer-addr=0.0.0.0:8081 --viewer-trusted-cidr=10.108.99.0/24 --enable-browser-input=true"
                else
                    echo "--kiosk-id=kiosk-demo --cups-printer=HPTankTest --native-ipp-uri=ipp://10.42.0.210:631/ipp/print --snmp-target=10.42.0.210 --snmp-port=161 --state-db=${PHYS_DB}"
                fi
                ;;
            ActiveState) echo "$st" ;;
            SubState)
                if [[ "$st" == "active" ]]; then echo "running"
                elif [[ "$st" == "activating" ]]; then echo "auto-restart"
                else echo "dead"
                fi
                ;;
            MainPID) [[ "$st" == "active" ]] && echo "${MOCK_MAIN_PID}" || echo "0" ;;
        esac
        ;;
    start)
        for unit in "$@"; do
            if [[ ( "$unit" == "xeroxgo-emu-ipp.service" || "$unit" == "xeroxgo-emu-snmp.service" ) && "${FAIL_EMU_UNITS_START:-0}" == "1" ]]; then
                echo "activating" > "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active"
                echo "activating" > "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active"
                echo "Failed to start ${unit}" >&2
                exit 1
            fi
            if [[ "$unit" == "xeroxgo-kiosk-emu.service" && "${FAIL_EMU_START:-0}" == "1" ]]; then
                echo "Failed to start ${unit}" >&2
                exit 1
            fi
            if [[ "$unit" == "xeroxgo-kiosk.service" && "${FAIL_PHYS_START:-0}" == "1" ]]; then
                echo "Failed to start ${unit}" >&2
                exit 1
            fi
            echo "active" > "${UNIT_STATE_DIR}/${unit}.active"
            if [[ "$unit" == "xeroxgo-kiosk-emu.service" ]]; then
                write_proc_cmdline "kiosk-emu" "XeroxGoHP1020wEmu" "ipp://localhost:18631/ipp/print" "127.0.0.1" "1161" "$EMU_DB" "0.0.0.0:8081" "10.108.99.0/24"
                if [[ "${START_OPPOSITE_ON_EMU:-0}" == "1" ]]; then
                    echo "active" > "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.active"
                fi
            elif [[ "$unit" == "xeroxgo-kiosk.service" ]]; then
                write_proc_cmdline "kiosk-demo" "HPTankTest" "ipp://10.42.0.210:631/ipp/print" "10.42.0.210" "161" "$PHYS_DB" "" ""
            fi
        done
        ;;
    stop)
        for unit in "$@"; do
            echo "inactive" > "${UNIT_STATE_DIR}/${unit}.active"
        done
        ;;
esac
EOF

cat > "${BIN_DIR}/busctl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "--no-pager" ]]; then shift; fi
if [[ "${1:-}" == "call" ]]; then
    echo 'o "/org/freedesktop/systemd1/unit/mock"'
elif [[ "${1:-}" == "get-property" ]]; then
    echo "a(sbbsi) 1 \"ConditionPathExists\" false true \"${XEROXGO_INTERLOCK_FILE}\" 0"
fi
EOF

cat > "${BIN_DIR}/lpstat" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
source "${MOCK_CFG}"
case "${1:-}" in
    -r) echo "scheduler is running" ;;
    -p) echo "printer ${2:-} is idle." ;;
    -v)
        if [[ "${2:-}" == "XeroxGoHP1020wEmu" ]]; then
            echo "device for XeroxGoHP1020wEmu: ipp://localhost:18631/ipp/print"
        else
            echo "device for HPTankTest: ipp://10.42.0.210:631/ipp/print"
        fi
        ;;
    -o)
        if [[ "${2:-}" == "XeroxGoHP1020wEmu" && "${MOCK_EMU_CUPS_JOB:-0}" == "1" ]]; then
            echo "XeroxGoHP1020wEmu-42 xg1 1024 Tue Dec 8 18:00:00 2026"
        fi
        exit 0
        ;;
esac
EOF

cat > "${BIN_DIR}/ipptool" <<'EOF'
#!/usr/bin/env bash
source "${MOCK_CFG}"
if [[ "${FAIL_PHYS_IPP:-0}" == "1" ]]; then
    echo "ipptool: Unable to connect to host" >&2
    exit 1
fi
echo "status-code = successful-ok"
EOF

cat > "${BIN_DIR}/snmpget" <<'EOF'
#!/usr/bin/env bash
echo ".1.3.6.1.2.1.25.3.5.1.1.1 = INTEGER: 3"
EOF

chmod +x "${BIN_DIR}/systemctl" "${BIN_DIR}/busctl" "${BIN_DIR}/lpstat" "${BIN_DIR}/ipptool" "${BIN_DIR}/snmpget"

export PATH="${BIN_DIR}:${PATH}"
export XEROXGO_PHYSICAL_ENV_FILE="$PHYS_ENV"
export XEROXGO_EMULATOR_ENV_FILE="$EMU_ENV"
export XEROXGO_ACTIVE_ENV_LINK="$ACTIVE_LINK"
export XEROXGO_PHYSICAL_STATE_DB="$PHYS_DB"
export XEROXGO_EMULATOR_STATE_DB="$EMU_DB"
export XEROXGO_EMU_DIR="$EMU_DIR"
export XEROXGO_EMU_ENV_FILE="${EMU_DIR}/emu.env"
export XEROXGO_LOCK_FILE="$LOCK_FILE"
export XEROXGO_INTERLOCK_FILE="$INTERLOCK_FILE"
export XEROXGO_PROC_ROOT="$PROC_ROOT"
export CALL_LOG MOCK_CFG

# 1. Successful switching physical -> emulator -> physical, preserving env files & inventory
reset_fixture
phys_before=$(sha256sum "$PHYS_ENV")
emu_before=$(sha256sum "$EMU_ENV")

"$PRINTER_CTL" emulator >/dev/null
if [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active")" == "active" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.active")" == "inactive" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active")" == "active" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active")" == "active" ]] && \
   [[ "$(readlink "$ACTIVE_LINK")" == "$EMU_ENV" ]] && \
   [[ ! -e "$INTERLOCK_FILE" ]]; then
    pass "physical -> emulator switch activates emulator units, stops physical, updates repair symlink"
else
    fail "physical -> emulator switch state mismatch"
fi

# Verify repeated emulator command is a safe no-op
: > "$CALL_LOG"
out_repeat=$("$PRINTER_CTL" emulator)
if echo "$out_repeat" | grep -q "Already active in emulator mode" && ! grep -q "systemctl stop" "$CALL_LOG"; then
    pass "repeated emulator command is a safe no-op without restart"
else
    fail "repeated emulator command should not restart services: $out_repeat"
fi

# Switch back to physical
"$PRINTER_CTL" physical >/dev/null
if [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.active")" == "active" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active")" == "inactive" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active")" == "inactive" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active")" == "inactive" ]] && \
   [[ "$(readlink "$ACTIVE_LINK")" == "$PHYS_ENV" ]] && \
   [[ "$(sha256sum "$PHYS_ENV")" == "$phys_before" ]] && \
   [[ "$(sha256sum "$EMU_ENV")" == "$emu_before" ]] && \
   [[ "$(sqlite3 "$PHYS_DB" 'SELECT estimated_sheets FROM printer_state WHERE id=1;')" == "75" ]] && \
   [[ "$(sqlite3 "$EMU_DB" 'SELECT estimated_sheets FROM printer_state WHERE id=1;')" == "88" ]]; then
    pass "emulator -> physical switch restores physical, stops emulator units, preserves env files and SQLite inventory"
else
    fail "emulator -> physical switch state mismatch"
fi

# 2. Outstanding job / uncertain-output barrier rejects switch
reset_fixture
sqlite3 "$PHYS_DB" "INSERT INTO jobs (job_id, status, outcome_version, outcome_synced_version) VALUES ('job-pending', 'PRINTING', 1, 0);"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should reject switch when nonterminal job exists"
else
    pass "outstanding nonterminal job rejects switch"
fi

# 3. Startup failure restores interlock and leaves services stopped
reset_fixture
echo "FAIL_EMU_START=1" >> "$MOCK_CFG"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should fail when xeroxgo-kiosk-emu.service fails to start"
elif [[ -e "$INTERLOCK_FILE" ]] && [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active")" == "inactive" ]]; then
    pass "startup failure restores interlock and leaves target service stopped"
else
    fail "startup failure did not restore interlock cleanly"
fi

# 4. Mutual exclusion violation aborts and restores interlock
reset_fixture
echo "START_OPPOSITE_ON_EMU=1" >> "$MOCK_CFG"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should abort if opposite service becomes active"
elif [[ -e "$INTERLOCK_FILE" ]] && [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active")" == "inactive" ]]; then
    pass "mutual exclusion violation stops target and restores interlock"
else
    fail "mutual exclusion failure handling mismatch"
fi

# 5. Viewer bind restriction allows 0.0.0.0:8081 & loopback, rejects unapproved external IP
reset_fixture
sed -i 's/0\.0\.0\.0:8081/192.0.2.10:8081/' "$EMU_ENV"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should reject unapproved non-loopback/non-wildcard viewer address"
else
    pass "unapproved browser viewer address rejected"
fi

# 6. Status command is read-only
reset_fixture
status_out=$("$PRINTER_CTL" status)
if echo "$status_out" | grep -q "Mode:               physical (kiosk-demo)"; then
    pass "status command reports active dual-mode state"
else
    fail "status output unexpected: $status_out"
fi

# 7. Authoritative env file: custom physical IP (e.g. 169.254.83.201) succeeds without hardcoded endpoint
reset_fixture
sed -i 's/10\.42\.0\.210/169.254.83.201/g' "$PHYS_ENV"
"$PRINTER_CTL" emulator >/dev/null
if ! grep -q "169.254.83.201" "$PHYS_ENV"; then
    fail "custom physical env mutated"
fi
pass "authoritative env file accepts non-default physical endpoints"

# 8. Boot-default enforcement failure fails loudly with interlock active
reset_fixture
echo "enabled" > "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.enabled"
echo "FAIL_DISABLE=1" >> "$MOCK_CFG"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should fail when disabling emulator boot unit fails"
elif [[ -e "$INTERLOCK_FILE" ]]; then
    pass "boot-default enforcement failure fails loudly and preserves interlock"
else
    fail "boot-default failure did not preserve interlock"
fi

# 10. Unresolved emulator jobs after reboot do NOT block returning to emulator mode,
#     but DO block leaving emulator mode for physical mode
reset_fixture
sqlite3 "$EMU_DB" "INSERT INTO jobs (job_id, status, outcome_version, outcome_synced_version) VALUES ('job-emu-pending', 'PRINTING', 1, 0);"
if "$PRINTER_CTL" emulator >/dev/null; then
    pass "unresolved emulator job allows returning to emulator mode for reconciliation"
else
    fail "unresolved emulator job must not block returning to emulator mode"
fi
if "$PRINTER_CTL" physical >/dev/null 2>&1; then
    fail "unresolved emulator job must block switching to physical mode"
else
    pass "unresolved emulator job blocks switching to physical mode"
fi

# 11. Unreachable physical printer does NOT stop a working emulator session
reset_fixture
"$PRINTER_CTL" emulator >/dev/null
echo "FAIL_PHYS_IPP=1" >> "$MOCK_CFG"
if "$PRINTER_CTL" physical >/dev/null 2>&1; then
    fail "should fail when physical printer is unreachable"
elif [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.active")" == "active" ]] && [[ ! -e "$INTERLOCK_FILE" ]]; then
    pass "unreachable physical printer leaves working emulator session active"
else
    fail "unreachable physical printer disrupted working emulator session"
fi

# 12. Returning to emulator mode is not blocked solely by a job in its own target CUPS queue
reset_fixture
echo "MOCK_EMU_CUPS_JOB=1" >> "$MOCK_CFG"
if "$PRINTER_CTL" emulator >/dev/null; then
    pass "returning to emulator mode allowed when only its own CUPS queue has a job"
else
    fail "returning to emulator mode should not be blocked by its own target CUPS queue"
fi
if "$PRINTER_CTL" physical >/dev/null 2>&1; then
    fail "switching to physical mode must still be blocked when emulator CUPS queue has a job"
else
    pass "switching to physical mode blocked when emulator CUPS queue has a job"
fi

# 13. Failed emulator unit startup stops activating/auto-restarting emulator units and preserves interlock
reset_fixture
echo "FAIL_EMU_UNITS_START=1" >> "$MOCK_CFG"
: > "$CALL_LOG"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should fail when xeroxgo-emu-ipp/snmp.service fail to start"
elif [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active")" == "inactive" ]] && \
     [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active")" == "inactive" ]] && \
     grep -q "systemctl stop xeroxgo-emu-ipp.service" "$CALL_LOG" && \
     grep -q "systemctl stop xeroxgo-emu-snmp.service" "$CALL_LOG" && \
     [[ -e "$INTERLOCK_FILE" ]]; then
    pass "failed emulator unit startup stops both activating emulator units and preserves interlock"
else
    fail "failed emulator unit startup cleanup did not stop both emulator units or preserve interlock"
fi

# 14. Status formatting: no duplicate inactive output and preserves activating/failed states
reset_fixture
echo "activating" > "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.active"
echo "failed" > "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.active"
status_out=$("$PRINTER_CTL" status)
if echo "$status_out" | grep -q "Emulator Service:   xeroxgo-kiosk-emu.service (inactive)" && \
   echo "$status_out" | grep -q "Emulator IPP/SNMP:  xeroxgo-emu-ipp.service (activating), xeroxgo-emu-snmp.service (failed)" && \
   ! echo "$status_out" | grep -q "inactiveinactive"; then
    pass "status formatting has no duplicate inactive and preserves activating/failed states"
else
    fail "status formatting mismatch: $status_out"
fi

# 15. Selecting emulator mode preserves physical-first boot default
reset_fixture
"$PRINTER_CTL" emulator >/dev/null
if [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk.service.enabled")" == "enabled" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-kiosk-emu.service.enabled")" == "disabled" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-ipp.service.enabled")" == "disabled" ]] && \
   [[ "$(cat "${UNIT_STATE_DIR}/xeroxgo-emu-snmp.service.enabled")" == "disabled" ]]; then
    pass "emulator switch preserves physical-first boot default"
else
    fail "physical-first boot default not preserved after emulator switch"
fi

# 16. Invalid XEROXGO_VIEWER_TRUSTED_CIDR is rejected
reset_fixture
sed -i 's|10\.108\.99\.0/24|not-a-cidr|' "$EMU_ENV"
if "$PRINTER_CTL" emulator >/dev/null 2>&1; then
    fail "should reject invalid XEROXGO_VIEWER_TRUSTED_CIDR"
else
    pass "invalid XEROXGO_VIEWER_TRUSTED_CIDR rejected"
fi

# 17. Both kiosk daemon systemd units set PrivateTmp=true with ProtectSystem=strict
for unit_file in "$SCRIPT_DIR/xeroxgo-kiosk.service" "$SCRIPT_DIR/xeroxgo-kiosk-emu.service"; do
    unit_name="$(basename "$unit_file")"
    if grep -qx 'ProtectSystem=strict' "$unit_file" && grep -qx 'PrivateTmp=true' "$unit_file"; then
        pass "$unit_name sets ProtectSystem=strict and PrivateTmp=true"
    else
        fail "$unit_name missing ProtectSystem=strict or PrivateTmp=true"
    fi
done

echo "Summary: PASS=${PASS}, FAIL=${FAIL}"
[[ "$FAIL" -eq 0 ]]
