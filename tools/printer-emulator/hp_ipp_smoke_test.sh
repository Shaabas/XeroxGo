#!/usr/bin/env bash
# hp_ipp_smoke_test.sh - Live HP LaserJet Tank 1020w Native IPP Integration & Regression Test
#
# Verifies:
#   - Executable provenance, loopback IPv4/IPv6 socket isolation, DNS-SD -r off + positive control
#   - Profile precedence, independent IPP/SNMP overrides, authoritative running IPP profile
#   - Fail-closed handling of missing/corrupt/contradictory IPP profile metadata
#   - Canonical SNMP profile identity & E1A reset semantics (no redundant SNMP sidecar)
#   - HP isolation from stale generic IPP fault state & processor.sh boundary
#   - Native HP IPP attributes, tray capacities, exact document-format-supported, PDF rejection
#   - Real CUPS -m everywhere (abort-job) A4 monochrome 1-sided conversion, native/CUPS job states,
#     single processor completion, raster MIME & magic header, and verified teardown.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EMULATOR="${SCRIPT_DIR}/emulator.sh"
SAMPLE_PDF="${SCRIPT_DIR}/testdata/sample.pdf"

TEST_TMP=$(mktemp -d /tmp/xeroxgo-hp-ipp-test.XXXXXX)
EVIDENCE_DIR="${HP_EVIDENCE_DIR:-${TEST_TMP}/evidence}"
mkdir -p "$EVIDENCE_DIR"

export EMU_HOST="localhost"
export EMU_PORT=$((18631 + RANDOM % 1000))
export EMU_NAME="XeroxGoHPTest_${$}"
export EMU_CUPS_QUEUE="XeroxGoHPTestQ_${$}"
export EMU_SPOOL_DIR="${TEST_TMP}/spool"
export EMU_PID_FILE="${TEST_TMP}/emulator.pid"
export EMU_LOG_FILE="${TEST_TMP}/emulator.log"
export EMU_META_FILE="${TEST_TMP}/cups_queue.meta"

export SNMP_HOST="127.0.0.1"
export SNMP_PORT=$((11161 + RANDOM % 1000))
export SNMP_COMMUNITY="public"
export SNMP_PID_FILE="${TEST_TMP}/snmp.pid"
export SNMP_LOG_FILE="${TEST_TMP}/snmp.log"
export SNMP_STATE_FILE="${TEST_TMP}/snmp_state.json"

export EMU_FAULT_STATE_FILE="${TEST_TMP}/fault_state.json"
export EMU_IPP_PAUSED_FILE="${TEST_TMP}/ipp_paused.flag"
export EMU_PROCESSOR_LOG_FILE="${TEST_TMP}/processor.log"

CTRL_PID_FILE="${TEST_TMP}/ctrl.pid"
CTRL_SPOOL_DIR="${TEST_TMP}/ctrl_spool"
CTRL_LOG_FILE="${TEST_TMP}/ctrl.log"

PASS_COUNT=0
FAIL_COUNT=0

pass() {
    echo "PASS: $1"
    PASS_COUNT=$((PASS_COUNT + 1))
}

fail() {
    echo "FAIL: $1" >&2
    FAIL_COUNT=$((FAIL_COUNT + 1))
}

cleanup_all() {
    set +e
    if [[ -f "$CTRL_PID_FILE" ]]; then
        local cpid
        cpid=$(cat "$CTRL_PID_FILE" 2>/dev/null || true)
        if [[ -n "$cpid" ]] && kill -0 "$cpid" 2>/dev/null; then
            kill "$cpid" 2>/dev/null || true
        fi
        rm -f "$CTRL_PID_FILE"
    fi
    "$EMULATOR" cleanup >/dev/null 2>&1 || true
    "$EMULATOR" cleanup-snmp >/dev/null 2>&1 || true
    if [[ -z "${HP_KEEP_TMP:-}" ]]; then
        rm -rf "$TEST_TMP"
    fi
}
trap cleanup_all EXIT

echo "=== XeroxGo E1B HP Native IPP Integration & Regression Test ==="
echo "  Temp dir:     $TEST_TMP"
echo "  Evidence dir: $EVIDENCE_DIR"
echo "  IPP:          ipp://${EMU_HOST}:${EMU_PORT}/ipp/print (Queue: ${EMU_CUPS_QUEUE})"
echo "  SNMP:         ${SNMP_HOST}:${SNMP_PORT}"

# Prerequisite tools (required, no skipping)
for req_cmd in ippeveprinter ipptool lpstat lp lpadmin ss avahi-browse avahi-publish-service python3; do
    if ! command -v "$req_cmd" >/dev/null 2>&1; then
        echo "ERROR: Required tool '$req_cmd' not found in PATH." >&2
        exit 1
    fi
done

# Record executable provenance
IPPEVE_PATH=$(command -v ippeveprinter)
{
    echo "ippeveprinter_path=${IPPEVE_PATH}"
    echo "ippeveprinter_version=$(ippeveprinter --version 2>&1 || true)"
    if command -v rpm >/dev/null 2>&1; then
        echo "ippeveprinter_rpm=$(rpm -qf "$IPPEVE_PATH" 2>&1 || echo "unowned/local")"
    fi
} | tee "${EVIDENCE_DIR}/executable_provenance.txt"

# 1. Profile validation & CLI/env precedence
if "$EMULATOR" --profile invalid_profile status >/dev/null 2>&1; then
    fail "Invalid --profile should fail"
else
    pass "Invalid --profile rejected"
fi

if EMU_PROFILE=invalid_profile "$EMULATOR" status >/dev/null 2>&1; then
    fail "Invalid EMU_PROFILE should fail"
else
    pass "Invalid EMU_PROFILE rejected"
fi

if IPP_PROFILE=invalid_profile "$EMULATOR" status >/dev/null 2>&1; then
    fail "Invalid IPP_PROFILE should fail"
else
    pass "Invalid IPP_PROFILE rejected"
fi

if EMU_HOST="192.0.2.10" "$EMULATOR" --profile hp-1020w start >/dev/null 2>&1; then
    fail "Non-loopback EMU_HOST should be rejected in HP mode"
else
    pass "Non-loopback EMU_HOST rejected before HP startup"
fi

# Precedence: --profile overrides EMU_PROFILE; IPP_PROFILE/SNMP_PROFILE override --profile
if EMU_PROFILE=hp-1020w "$EMULATOR" --profile generic start >"${TEST_TMP}/prec1.out" 2>&1; then
    prec1_status=$("$EMULATOR" status)
    if echo "$prec1_status" | grep -q "IPP Profile:  generic"; then
        pass "CLI --profile generic overrides EMU_PROFILE=hp-1020w"
    else
        fail "CLI --profile override mismatch: $prec1_status"
    fi
    "$EMULATOR" stop >/dev/null 2>&1
else
    fail "Failed precedence test (--profile generic vs EMU_PROFILE=hp-1020w)"
fi

if IPP_PROFILE=hp-1020w SNMP_PROFILE=generic "$EMULATOR" --profile generic start >"${TEST_TMP}/prec2.out" 2>&1; then
    prec2_status=$("$EMULATOR" status)
    if echo "$prec2_status" | grep -q "IPP Profile:  hp-1020w" && echo "$prec2_status" | grep -q "SNMP Profile: generic"; then
        pass "Independent IPP_PROFILE=hp-1020w and SNMP_PROFILE=generic override --profile generic"
    else
        fail "Independent override status mismatch: $prec2_status"
    fi
    "$EMULATOR" stop >/dev/null 2>&1
else
    fail "Failed independent IPP_PROFILE/SNMP_PROFILE override test"
fi

# 2. Canonical SNMP profile identity & E1A reset semantics
"$EMULATOR" --profile hp-1020w start-snmp >"${TEST_TMP}/snmp_hp_start.out" 2>&1
if [[ -f "${SNMP_PID_FILE}.profile" ]]; then
    fail "Redundant SNMP profile sidecar ${SNMP_PID_FILE}.profile must not exist"
else
    pass "No redundant SNMP profile sidecar created"
fi

snmp_hp_status=$("$EMULATOR" status-snmp)
if echo "$snmp_hp_status" | grep -q "SNMP Profile: hp-1020w"; then
    pass "status-snmp reports canonical runtime profile hp-1020w without profile flag"
else
    fail "status-snmp did not report canonical hp-1020w: $snmp_hp_status"
fi

"$EMULATOR" stop-snmp >/dev/null 2>&1
# Unqualified reset must restore hp-1020w
"$EMULATOR" snmp-reset >/dev/null 2>&1
if "$EMULATOR" snmp-get -json | python3 -c "import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get('profile')=='hp-1020w' else 1)"; then
    pass "Unqualified snmp-reset preserved canonical hp-1020w profile"
else
    fail "Unqualified snmp-reset failed to preserve hp-1020w"
fi

# Explicit reset switches profile to generic
SNMP_PROFILE=generic "$EMULATOR" snmp-reset >/dev/null 2>&1
"$EMULATOR" start-snmp >/dev/null 2>&1
snmp_gen_status=$("$EMULATOR" status-snmp)
if echo "$snmp_gen_status" | grep -q "SNMP Profile: generic"; then
    pass "Explicit SNMP_PROFILE=generic snmp-reset switched canonical profile to generic"
else
    echo "$snmp_gen_status"
    fail "Explicit snmp-reset did not switch profile to generic"
fi

if SNMP_PROFILE=hp-1020w "$EMULATOR" start-snmp >/dev/null 2>&1; then
    fail "Mismatched SNMP_PROFILE=hp-1020w should be refused while generic is running"
else
    pass "Mismatched SNMP start refused after profile-switching reset"
fi

"$EMULATOR" stop-snmp >/dev/null 2>&1
SNMP_PROFILE=hp-1020w "$EMULATOR" snmp-reset >/dev/null 2>&1
"$EMULATOR" --profile hp-1020w start-snmp >/dev/null 2>&1

# 3. Isolation from stale generic IPP fault state & job gate
cat > "$EMU_FAULT_STATE_FILE" << 'EOF'
{
  "scenario": "paper-jam",
  "target": "both",
  "ipp_scenario": "paper-jam",
  "snmp_scenario": "paper-jam",
  "ipp_reasons": ["media-jam"],
  "ipp_offline": true,
  "snmp_offline": false,
  "hold_job": true,
  "updated_at": "2026-12-02T00:00:00Z"
}
EOF
GATE_FILE="${TEST_TMP}/stale_gate.flag"
touch "$GATE_FILE"
export EMU_JOB_GATE_FILE="$GATE_FILE"

if EMU_FORMATS="application/pdf" EMU_SPEED="99,99" EMU_DUPLEX="true" \
    "$EMULATOR" --profile hp-1020w start >"${TEST_TMP}/start_ipp.out" 2>&1; then
    pass "Started HP IPP emulator cleanly despite stale generic fault_state.json (not SIGSTOPped)"
else
    cat "${TEST_TMP}/start_ipp.out" >&2
    fail "Failed to start HP IPP emulator"
    exit 1
fi

hp_pid=$(cat "$EMU_PID_FILE")
if "$EMULATOR" status | grep -q "PAUSED/OFFLINE"; then
    fail "HP IPP emulator must not inherit stale generic ipp_offline SIGSTOP"
else
    pass "HP IPP emulator online (stale generic ipp_offline ignored)"
fi

# 4. Loopback IPv4 & IPv6 socket verification + DNS-SD (-r off) with positive control
ss_out=$(ss -tlnp 2>&1)
echo "$ss_out" | grep -E "pid=${hp_pid}(,|\))" > "${EVIDENCE_DIR}/hp_sockets.txt" || true
hp_addrs=$(awk '{print $4}' "${EVIDENCE_DIR}/hp_sockets.txt")
if echo "$hp_addrs" | grep -q "^127\.0\.0\.1:${EMU_PORT}$" \
    && echo "$hp_addrs" | grep -q "^\[::1\]:${EMU_PORT}$" \
    && ! echo "$hp_addrs" | grep -qvE "^(127\.[0-9.]+|\[::1\]):${EMU_PORT}$"; then
    pass "HP IPP bound strictly to IPv4 127.0.0.1:${EMU_PORT} and IPv6 [::1]:${EMU_PORT} only"
else
    cat "${EVIDENCE_DIR}/hp_sockets.txt"
    fail "HP IPP socket isolation check failed"
fi

avahi_hp_out=$(avahi-browse -a -t 2>&1)
echo "$avahi_hp_out" > "${EVIDENCE_DIR}/avahi_hp_off.txt"
if echo "$avahi_hp_out" | grep -qF "$EMU_NAME"; then
    fail "Avahi advertised ${EMU_NAME} despite -r off"
else
    pass "DNS-SD (-r off) suppressed Avahi advertisement for ${EMU_NAME}"
fi

# Positive Avahi discovery control (harmless mDNS service advertisement, no printing endpoint)
CTRL_PORT=$((EMU_PORT + 10))
CTRL_NAME="XeroxGoAvahiCtrl_${$}"
avahi-publish-service "$CTRL_NAME" _xeroxgo-test._tcp "$CTRL_PORT" "test=e1b" >"$CTRL_LOG_FILE" 2>&1 &
ctrl_pid=$!
echo "$ctrl_pid" > "$CTRL_PID_FILE"
ctrl_seen=false
for _ in $(seq 1 40); do
    avahi_ctrl_out=$(avahi-browse -a -t 2>/dev/null || true)
    if echo "$avahi_ctrl_out" | grep -qF "$CTRL_NAME"; then
        ctrl_seen=true
        break
    fi
    sleep 0.1
done
avahi-browse -a -t > "${EVIDENCE_DIR}/avahi_positive_control.txt" 2>&1 || true
kill "$ctrl_pid" 2>/dev/null || true
wait "$ctrl_pid" 2>/dev/null || true
rm -f "$CTRL_PID_FILE"
if [[ "$ctrl_seen" == "true" ]]; then
    pass "Avahi positive control discovered harmless service ${CTRL_NAME} (proves live DNS-SD verification)"
else
    fail "Avahi positive control did not discover ${CTRL_NAME}"
fi

# 5. Authoritative running IPP profile, mismatch guards, and fail-closed metadata checks
# Unqualified fault set (omitted --profile) MUST respect running HP profile and reject
if "$EMULATOR" fault set paper-jam >/dev/null 2>&1; then
    fail "Unqualified fault set (omitted --profile) bypassed HP guard"
else
    pass "Unqualified fault set rejected when HP IPP is running"
fi

# Explicit generic fault set MUST be rejected
if "$EMULATOR" --profile generic fault set paper-jam >/dev/null 2>&1; then
    fail "Explicit --profile generic fault set bypassed HP guard"
else
    pass "Explicit --profile generic fault set rejected when HP IPP is running"
fi

# Explicit generic setup-cups MUST be rejected before touching CUPS
if "$EMULATOR" --profile generic setup-cups >/dev/null 2>&1; then
    fail "Explicit --profile generic setup-cups should be rejected when HP IPP is running"
else
    pass "Explicit --profile generic setup-cups rejected when HP IPP is running"
fi
if lpstat -p "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
    fail "CUPS queue was created despite rejected setup-cups"
else
    pass "CUPS queue untouched on rejected setup-cups"
fi

# Corrupt / contradictory / missing IPP profile metadata MUST fail closed
echo "generic" > "${EMU_PID_FILE}.profile"
if "$EMULATOR" status >/dev/null 2>&1 || "$EMULATOR" fault set --target snmp paper-jam >/dev/null 2>&1 || "$EMULATOR" setup-cups >/dev/null 2>&1; then
    fail "Contradictory IPP profile metadata must fail closed"
else
    pass "Contradictory IPP profile metadata failed closed across status/fault/setup-cups"
fi

echo "bogus_profile" > "${EMU_PID_FILE}.profile"
if "$EMULATOR" status >/dev/null 2>&1; then
    fail "Invalid IPP profile metadata must fail closed"
else
    pass "Invalid IPP profile metadata failed closed"
fi

rm -f "${EMU_PID_FILE}.profile"
if "$EMULATOR" status >/dev/null 2>&1; then
    fail "Missing IPP profile metadata must fail closed"
else
    pass "Missing IPP profile metadata failed closed"
fi

# Restore valid metadata
echo "hp-1020w" > "${EMU_PID_FILE}.profile"
if "$EMULATOR" status >/dev/null 2>&1; then
    pass "Restored HP IPP profile metadata passes status"
else
    fail "Status failed after restoring valid HP IPP profile metadata"
fi

# SNMP-only fault mutation succeeds and does not alter HP IPP
rm -f "$EMU_FAULT_STATE_FILE" "$GATE_FILE"
unset EMU_JOB_GATE_FILE
if "$EMULATOR" fault set --target snmp paper-jam >/dev/null 2>&1; then
    pass "fault set --target snmp paper-jam succeeded (omitted --profile respected running HP)"
else
    fail "fault set --target snmp paper-jam failed"
fi
"$EMULATOR" snmp-set -paper-level 150 >/dev/null
"$EMULATOR" fault set --target snmp healthy >/dev/null 2>&1

# 6. Native Get-Printer-Attributes assertions (captured initial attributes before /media mutation)
attrs_out=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>&1)
echo "$attrs_out" > "${EVIDENCE_DIR}/hp_native_attrs.txt"

assert_attr_regex() {
    local label="$1"
    local regex="$2"
    if echo "$attrs_out" | grep -qE "$regex"; then
        pass "IPP attr: $label"
    else
        fail "IPP attr missing/mismatched: $label"
    fi
}

assert_attr_regex "printer-make-and-model = HP LaserJet Tank 1020" 'printer-make-and-model \(textWithoutLanguage\) = HP LaserJet Tank 1020'
assert_attr_regex "printer-device-id contains PRN:381V6A" 'printer-device-id \(textWithoutLanguage\) = .*PRN:381V6A'
assert_attr_regex "printer-firmware-string-version = 20211116" 'printer-firmware-string-version \(textWithoutLanguage\) = 20211116'
assert_attr_regex "color-supported = false" 'color-supported \(boolean\) = false'
assert_attr_regex "print-color-mode-supported = monochrome" 'print-color-mode-supported \(keyword\) = monochrome'
assert_attr_regex "pages-per-minute = 23" 'pages-per-minute \(integer\) = 23'
assert_attr_regex "printer-resolution-supported = 300dpi,600dpi" 'printer-resolution-supported \(1setOf resolution\) = 300dpi,600dpi'
assert_attr_regex "copies-supported = 1-99" 'copies-supported \(rangeOfInteger\) = 1-99'
assert_attr_regex "sides-supported = one-sided" 'sides-supported \(keyword\) = one-sided'
assert_attr_regex "media-default = iso_a4_210x297mm" 'media-default \(keyword\) = iso_a4_210x297mm'
assert_attr_regex "multiple-document-jobs-supported = false" 'multiple-document-jobs-supported \(boolean\) = false'
assert_attr_regex "marker-levels = 93,0" 'marker-levels \(1setOf integer\) = 93,0'
assert_attr_regex "printer-supply-description = HP W1580A" 'printer-supply-description \(textWithoutLanguage\) = HP W1580A'
assert_attr_regex "input-tray capacities = 150" 'printer-input-tray \(1setOf octetString\) = .*maxcapacity=150;.*name=manual.*maxcapacity=150;.*name=tray-1'
assert_attr_regex "output-tray capacity = 125" 'printer-output-tray \(octetString\) = .*maxcapacity=125;'
assert_attr_regex "exact document-format-supported" 'document-format-supported \(1setOf mimeMediaType\) = application/octet-stream,image/pwg-raster,image/urf$'

# HP native media-empty & restart-free recovery via /media (unified E2A fault controller)
if "$EMULATOR" fault set paper-empty >/dev/null 2>&1; then
    hp_empty_attrs=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>&1)
    echo "$hp_empty_attrs" > "${EVIDENCE_DIR}/hp_media_empty_attrs.txt"
    if echo "$hp_empty_attrs" | grep -q "media-empty"; then
        pass "HP native paper-empty observed via /media without artificial print jobs"
    else
        fail "HP native paper-empty did not report media-empty in IPP attributes"
    fi
else
    fail "HP fault set paper-empty failed"
fi

if "$EMULATOR" fault set recovery >/dev/null 2>&1; then
    hp_rec_attrs=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>&1)
    echo "$hp_rec_attrs" > "${EVIDENCE_DIR}/hp_media_recovered_attrs.txt"
    hp_pid_after_rec=$(cat "$EMU_PID_FILE")
    if [[ "$hp_pid_after_rec" == "$hp_pid" ]] && echo "$hp_rec_attrs" | grep -qE 'printer-state-reasons \(keyword\) = none'; then
        pass "HP native recovery cleared media-empty without restarting PID ${hp_pid}"
    else
        fail "HP native recovery failed or restarted PID (${hp_pid} -> ${hp_pid_after_rec})"
    fi
else
    fail "HP fault set recovery failed"
fi

# 7. Direct PDF rejection (exact observed IPP status)
cat > "${TEST_TMP}/direct_pdf.test" << 'EOF'
{
    NAME "Direct PDF Print-Job"
    OPERATION Print-Job
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR name requesting-user-name $user
    ATTR mimeMediaType document-format application/pdf
    FILE $filename
    STATUS client-error-attributes-or-values-not-supported
    EXPECT status-message OF-TYPE textWithoutLanguage WITH-VALUE "Unsupported document-format mimeMediaType value."
}
EOF

if ipptool -tv -f "$SAMPLE_PDF" "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/direct_pdf.test" >"${EVIDENCE_DIR}/direct_pdf_rejection.txt" 2>&1; then
    pass "Direct PDF Print-Job rejected with exact client-error-attributes-or-values-not-supported"
else
    cat "${EVIDENCE_DIR}/direct_pdf_rejection.txt" >&2
    fail "Direct PDF Print-Job rejection mismatch"
fi

# 8. Real CUPS -m everywhere queue setup (omitting --profile respects running HP)
"$EMULATOR" setup-cups >"${TEST_TMP}/setup_cups.out" 2>&1

cat > "${TEST_TMP}/check_policy.test" << 'EOF'
{
    NAME "Check CUPS queue attributes and error policy"
    OPERATION Get-Printer-Attributes
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR keyword requested-attributes printer-error-policy,media-default,sides-supported,print-color-mode-supported,device-uri
    STATUS successful-ok
}
EOF

ipptool -tv "ipp://localhost:631/printers/${EMU_CUPS_QUEUE}" "${TEST_TMP}/check_policy.test" >"${EVIDENCE_DIR}/cups_queue_attrs.txt" 2>&1
if grep -qE 'printer-error-policy.*=.*abort-job' "${EVIDENCE_DIR}/cups_queue_attrs.txt"; then
    pass "CUPS queue configured with printer-error-policy=abort-job (respecting running HP)"
else
    fail "CUPS queue missing printer-error-policy=abort-job"
fi

# 9. Submit uniquely identifiable A4 monochrome 1-sided 1-copy PDF job via CUPS
UNIQUE_TITLE="XeroxGo_E1B_HP_A4_${$}_$(date +%s)"
JOB_OPTS=(-d "$EMU_CUPS_QUEUE" -t "$UNIQUE_TITLE" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome)
{
    echo "command=lp ${JOB_OPTS[*]} ${SAMPLE_PDF}"
    echo "job_title=${UNIQUE_TITLE}"
} > "${EVIDENCE_DIR}/submitted_job_options.txt"

lp_out=$(lp "${JOB_OPTS[@]}" "$SAMPLE_PDF" 2>&1)
echo "lp_output=${lp_out}" >> "${EVIDENCE_DIR}/submitted_job_options.txt"
CUPS_JOB_ID=$(echo "$lp_out" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
CUPS_JOB_NUM="${CUPS_JOB_ID##*-}"
if [[ -z "$CUPS_JOB_ID" || ! "$CUPS_JOB_NUM" =~ ^[0-9]+$ ]]; then
    fail "Could not parse CUPS job ID from: $lp_out"
else
    pass "Submitted CUPS A4 job (${CUPS_JOB_ID}, title=${UNIQUE_TITLE})"
fi

# Bounded condition-based polling of exact CUPS job via IPP Get-Job-Attributes
cat > "${TEST_TMP}/cups_get_job.test" << 'EOF'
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

cups_job_state=""
cups_job_attrs=""
for _ in $(seq 1 150); do
    cups_job_attrs=$(ipptool -tv "ipp://localhost:631/jobs/${CUPS_JOB_NUM}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    cups_job_state=$(echo "$cups_job_attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$cups_job_state" in
        completed|canceled|aborted)
            break
            ;;
    esac
    sleep 0.1
done
echo "$cups_job_attrs" > "${EVIDENCE_DIR}/cups_terminal_job_attrs.txt"

if [[ "$cups_job_state" == "completed" ]]; then
    pass "CUPS job ${CUPS_JOB_ID} reached IPP Get-Job-Attributes terminal state=completed (9)"
else
    fail "CUPS job ${CUPS_JOB_ID} terminal state was '${cups_job_state:-unknown}' (expected completed)"
fi

# Query native IPP Get-Jobs (which-jobs all) BEFORE cleanup
cat > "${TEST_TMP}/get_jobs_all.test" << 'EOF'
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

ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/get_jobs_all.test" >"${EVIDENCE_DIR}/native_get_jobs.txt" 2>&1
native_job_count=$(grep -c 'job-id (integer) =' "${EVIDENCE_DIR}/native_get_jobs.txt" || true)
native_job_id=$(awk '/job-id \(integer\) =/ {print $NF; exit}' "${EVIDENCE_DIR}/native_get_jobs.txt" || true)
if [[ "$native_job_count" -eq 1 ]] \
    && grep -qE "job-name \(nameWithoutLanguage\) = ${UNIQUE_TITLE}$" "${EVIDENCE_DIR}/native_get_jobs.txt" \
    && grep -qE 'job-state \(enum\) = completed$' "${EVIDENCE_DIR}/native_get_jobs.txt"; then
    pass "Exactly 1 native IPP job (id=${native_job_id}, name=${UNIQUE_TITLE}, state=completed)"
else
    cat "${EVIDENCE_DIR}/native_get_jobs.txt" >&2
    fail "Native IPP Get-Jobs verification failed (count=${native_job_count})"
fi

# Verify single processor completion for UNIQUE_TITLE and raster MIME + magic header
proc_matches=$(grep -cF "[PRINT-PROCESSOR] Job completed successfully: name='${UNIQUE_TITLE}'" "$EMU_PROCESSOR_LOG_FILE" 2>/dev/null || true)
if [[ "$proc_matches" -eq 1 ]]; then
    proc_line=$(grep -F "[PRINT-PROCESSOR] Job completed successfully: name='${UNIQUE_TITLE}'" "$EMU_PROCESSOR_LOG_FILE")
    echo "$proc_line" > "${EVIDENCE_DIR}/processor_completion.txt"
    pass "Exactly 1 processor completion logged for ${UNIQUE_TITLE}"
else
    fail "Expected 1 processor completion for ${UNIQUE_TITLE}, found ${proc_matches}"
fi

# Verify exact received MIME format (image/urf or image/pwg-raster) in processor completion line
if grep -qE "format='(image/urf|image/pwg-raster)'" "${EVIDENCE_DIR}/processor_completion.txt" 2>/dev/null; then
    pass "Received MIME format verified as image/urf or image/pwg-raster"
else
    fail "Could not verify received raster MIME format"
fi

# Verify single document artifact & magic bytes
artifact_count=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | wc -l)
artifact_path=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | head -n 1)
if [[ "$artifact_count" -eq 1 && -n "$artifact_path" ]]; then
    magic_ascii=$(head -c 7 "$artifact_path" | tr -cd '[:print:]')
    magic_hex=$(head -c 8 "$artifact_path" | od -An -tx1 | tr -d ' \n')
    {
        echo "artifact_file=$(basename "$artifact_path")"
        echo "artifact_bytes=$(wc -c < "$artifact_path")"
        echo "magic_ascii=${magic_ascii}"
        echo "magic_hex=${magic_hex}"
    } > "${EVIDENCE_DIR}/raster_artifact.txt"
    if [[ "$magic_ascii" == UNIRAST* || "$magic_ascii" == RaS2* ]]; then
        pass "Single raster artifact verified (${magic_ascii}, $(basename "$artifact_path"))"
    else
        fail "Invalid raster magic header: ascii='${magic_ascii}' hex='${magic_hex}'"
    fi
else
    fail "Expected 1 raster artifact in spool, found ${artifact_count}"
fi

# 9b. Strengthened recovery evidence after genuine HP CUPS job (PID, job ID, artifact, CUPS, odometer)
odom_before=$(snmpget -v2c -c "$SNMP_COMMUNITY" -Oqv "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.43.10.2.1.4.1.1 2>/dev/null || echo "")
"$EMULATOR" fault set paper-empty >/dev/null
"$EMULATOR" fault set recovery >/dev/null
"$EMULATOR" fault set offline >/dev/null
"$EMULATOR" fault set recovery >/dev/null

hp_pid_after_rec2=$(cat "$EMU_PID_FILE")
ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/get_jobs_all.test" >"${EVIDENCE_DIR}/native_get_jobs_after_recovery.txt" 2>&1
post_rec_job_count=$(grep -c 'job-id (integer) =' "${EVIDENCE_DIR}/native_get_jobs_after_recovery.txt" || true)
post_rec_job_id=$(awk '/job-id \(integer\) =/ {print $NF; exit}' "${EVIDENCE_DIR}/native_get_jobs_after_recovery.txt" || true)
post_rec_artifact_count=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | wc -l)
cups_pending_after=$(lpstat -o "$EMU_CUPS_QUEUE" 2>/dev/null || true)
odom_after=$(snmpget -v2c -c "$SNMP_COMMUNITY" -Oqv "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.43.10.2.1.4.1.1 2>/dev/null || echo "")

if [[ "$hp_pid_after_rec2" == "$hp_pid" ]] \
    && [[ "$post_rec_job_count" -eq 1 ]] \
    && [[ "$post_rec_job_id" == "$native_job_id" ]] \
    && grep -qE 'job-state \(enum\) = completed$' "${EVIDENCE_DIR}/native_get_jobs_after_recovery.txt" \
    && [[ "$post_rec_artifact_count" -eq 1 ]] \
    && [[ -f "$artifact_path" ]] \
    && [[ -z "$cups_pending_after" ]] \
    && [[ -n "$odom_before" && "$odom_after" == "$odom_before" ]]; then
    pass "HP recovery preserved PID (${hp_pid}), native job (${native_job_id}), artifact, CUPS queue, and odometer (${odom_after})"
else
    fail "HP post-job recovery invariant check failed (pid=${hp_pid}->${hp_pid_after_rec2}, jobs=${post_rec_job_count}, odom=${odom_before}->${odom_after})"
fi

# 10. Verified teardown of processes, listeners, and owned CUPS queue
"$EMULATOR" cleanup >/dev/null 2>&1
"$EMULATOR" cleanup-snmp >/dev/null 2>&1

if kill -0 "$hp_pid" 2>/dev/null; then
    fail "HP IPP process ${hp_pid} still alive after cleanup"
else
    pass "HP IPP process ${hp_pid} terminated"
fi

if ss -tlnp 2>/dev/null | grep -q ":${EMU_PORT} "; then
    fail "TCP listener on port ${EMU_PORT} still present after cleanup"
else
    pass "TCP listeners on port ${EMU_PORT} removed"
fi

if lpstat -p "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
    fail "Temporary CUPS queue ${EMU_CUPS_QUEUE} still exists after cleanup"
else
    pass "Temporary CUPS queue ${EMU_CUPS_QUEUE} removed cleanly"
fi

echo ""
echo "=== Summary: ${PASS_COUNT} passed, ${FAIL_COUNT} failed ==="
if [[ "$FAIL_COUNT" -ne 0 ]]; then
    exit 1
fi
exit 0
