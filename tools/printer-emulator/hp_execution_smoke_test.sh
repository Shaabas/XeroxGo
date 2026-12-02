#!/usr/bin/env bash
# hp_execution_smoke_test.sh - E2B Deterministic HP Synthetic Print Execution Tests
#
# Verifies real CUPS -> HP ippeveprinter -> raster_info.py -> snmp_responder
# atomic impression/inventory progression, fault injection, depletion,
# interruptions, Counter32 rollover, and fail-closed boundaries.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EMULATOR="${SCRIPT_DIR}/emulator.sh"
SAMPLE_PDF="${SCRIPT_DIR}/testdata/sample.pdf"

TEST_TMP=$(mktemp -d /tmp/xeroxgo-e2b-exec.XXXXXX)
EVIDENCE_DIR="${1:-${TEST_TMP}/evidence}"
mkdir -p "$EVIDENCE_DIR" "${TEST_TMP}/spool" "${TEST_TMP}/docs"

export EMU_HOST="localhost"
export EMU_PORT="19613"
export EMU_NAME="XeroxGoHPExec_${$}"
export EMU_CUPS_QUEUE="XeroxGoHPExecQ_${$}"
export EMU_SPOOL_DIR="${TEST_TMP}/spool"
export EMU_PID_FILE="${TEST_TMP}/emulator.pid"
export EMU_LOG_FILE="${TEST_TMP}/emulator.log"
export EMU_PROFILE_FILE="${TEST_TMP}/emulator.profile"
export EMU_META_FILE="${TEST_TMP}/cups_queue.meta"
export EMU_FAULT_STATE_FILE="${TEST_TMP}/fault_state.json"
export EMU_IPP_PAUSED_FILE="${TEST_TMP}/ipp_paused.flag"
export EMU_JOB_ACTIVE_FILE="${TEST_TMP}/job_active.state"
export EMU_PROCESSOR_LOG_FILE="${TEST_TMP}/processor.log"
export EMU_STEP_GATE_FILE="${TEST_TMP}/step.gate"
export EMU_STEP_RELEASE_FILE="${TEST_TMP}/step.release"
export EMU_GATE_TIMEOUT_TENTHS="80"

export SNMP_HOST="127.0.0.1"
export SNMP_PORT="11899"
export SNMP_COMMUNITY="public"
export SNMP_PID_FILE="${TEST_TMP}/snmp_responder.pid"
export SNMP_LOG_FILE="${TEST_TMP}/snmp_responder.log"
export SNMP_STATE_FILE="${TEST_TMP}/snmp_state.json"

PASSED=0
FAILED=0

pass() {
    echo "PASS: $1"
    PASSED=$((PASSED + 1))
}

fail() {
    echo "FAIL: $1" >&2
    FAILED=$((FAILED + 1))
}

cleanup() {
    cancel -a "$EMU_CUPS_QUEUE" >/dev/null 2>&1 || true
    "$EMULATOR" cleanup >/dev/null 2>&1 || true
    "$EMULATOR" cleanup-snmp >/dev/null 2>&1 || true
    rm -rf "$TEST_TMP"
}
trap cleanup EXIT

for cmd in lp lpstat cancel ipptool snmpget snmpset qpdf python3; do
    command -v "$cmd" >/dev/null 2>&1 || { echo "ERROR: Missing required tool '$cmd'" >&2; exit 1; }
done

# Build deterministic 2-page, 3-page, and 5-page PDFs from sample.pdf (qpdf exits 3 on benign xref warnings)
qpdf --empty --pages "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 -- "${TEST_TMP}/docs/2page.pdf" 2>/dev/null || [[ $? -eq 3 ]]
qpdf --empty --pages "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 -- "${TEST_TMP}/docs/3page.pdf" 2>/dev/null || [[ $? -eq 3 ]]
qpdf --empty --pages "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 "$SAMPLE_PDF" 1 -- "${TEST_TMP}/docs/5page.pdf" 2>/dev/null || [[ $? -eq 3 ]]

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

cat > "${TEST_TMP}/native_get_jobs.test" << 'EOF'
{
    NAME "Native Get-Jobs all"
    OPERATION Get-Jobs
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR name requesting-user-name $user
    ATTR keyword which-jobs all
    ATTR keyword requested-attributes job-id,job-name,job-state,job-state-reasons,job-impressions-completed
    STATUS successful-ok
}
EOF

query_counter() {
    snmpget -On -Oqv -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.43.10.2.1.4.1.1 2>/dev/null
}

query_paper() {
    snmpget -On -Oqv -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.43.8.2.1.10.1.1 2>/dev/null
}

submit_cups_job() {
    local title="$1" pdf="$2" copies="$3"
    local out jid jnum st=""
    out=$(lp -d "$EMU_CUPS_QUEUE" -t "$title" -n "$copies" -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "$pdf" 2>&1)
    jid=$(echo "$out" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
    jnum="${jid##*-}"
    for _ in $(seq 1 150); do
        local attrs
        attrs=$(ipptool -tv "ipp://localhost:631/jobs/${jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
        st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
        case "$st" in completed|canceled|aborted) break ;; esac
        sleep 0.1
    done
    echo "${jid}|${st}"
}

get_native_job_field() {
    local title="$1" field="$2"
    ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/native_get_jobs.test" 2>&1 | awk -v t="$title" -v f="$field" '
        /job-name \(nameWithoutLanguage\) =/ { cur=($NF == t) }
        cur && index($0, f) { print $NF; exit }
    '
}

echo "============================================================"
echo "  XeroxGo E2B — Deterministic HP Execution Smoke Suite"
echo "============================================================"

# 1. Execution boundary checks
if EMU_EXECUTION_MODE=synthetic "$EMULATOR" start --profile generic >/dev/null 2>&1; then
    fail "Synthetic mode must reject generic profile"
else
    pass "Synthetic mode rejected generic profile"
fi

if EMU_EXECUTION_MODE=bogus "$EMULATOR" status >/dev/null 2>&1; then
    fail "Invalid EMU_EXECUTION_MODE must be rejected"
else
    pass "Invalid EMU_EXECUTION_MODE rejected"
fi

if python3 "${SCRIPT_DIR}/raster_info.py" "$SAMPLE_PDF" "application/pdf" "one-sided" >/dev/null 2>&1; then
    fail "raster_info.py must reject application/pdf"
else
    pass "raster_info.py rejected application/pdf"
fi

if python3 "${SCRIPT_DIR}/raster_info.py" "$SAMPLE_PDF" "image/urf" "two-sided-long-edge" >/dev/null 2>&1; then
    fail "raster_info.py must reject duplex sides"
else
    pass "raster_info.py rejected two-sided-long-edge"
fi

# 2. Start HP SNMP & HP IPP in synthetic mode; verify uninitialized paper (-2) fails closed
"$EMULATOR" start-snmp --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear --target snmp >/dev/null 2>&1 || true
"$EMULATOR" snmp-set --profile hp-1020w -status idle -clear-all-errors >/dev/null

if "$EMULATOR" snmp-set --profile hp-1020w -paper-level 151 >/dev/null 2>&1; then
    fail "snmp-set must reject -paper-level 151 (> max capacity 150)"
else
    pass "snmp-set rejected -paper-level 151 (> max capacity 150)"
fi
if "$EMULATOR" snmp-set --profile hp-1020w -paper-level -1 >/dev/null 2>&1; then
    fail "snmp-set must reject -paper-level -1"
else
    pass "snmp-set rejected -paper-level -1"
fi

export EMU_EXECUTION_MODE=synthetic
"$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" setup-cups --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

# Submit 1-page job while tray level is still -2 -> must fail closed, counter stays 68544
uninit_res=$(submit_cups_job "E2B_UninitPaper" "$SAMPLE_PDF" 1)
uninit_st="${uninit_res#*|}"
c_uninit=$(query_counter)
p_uninit=$(query_paper)
if [[ "$uninit_st" != "completed" && "$c_uninit" == "68544" && "$p_uninit" == "-2" ]]; then
    pass "Uninitialized tray (-2) failed closed without counter advance (state=${uninit_st}, counter=${c_uninit}, paper=${p_uninit})"
else
    fail "Uninitialized tray (-2) unexpected result (res=${uninit_res}, counter=${c_uninit}, paper=${p_uninit})"
fi

# 3. Normal execution: 5-page simplex job starting at 150 sheets, counter 68544 -> 68549, paper 145
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 150 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
norm_res=$(submit_cups_job "E2B_Normal5p" "${TEST_TMP}/docs/5page.pdf" 1)
norm_st="${norm_res#*|}"
norm_imp=$(get_native_job_field "E2B_Normal5p" "job-impressions-completed")
c_norm=$(query_counter)
p_norm=$(query_paper)
if [[ "$norm_st" == "completed" && "$norm_imp" == "5" && "$c_norm" == "68549" && "$p_norm" == "145" ]]; then
    pass "Normal 5-page simplex execution: counter=68549, paper=145, impressions=5, state=completed"
else
    fail "Normal 5-page execution mismatch (res=${norm_res}, imp=${norm_imp}, counter=${c_norm}, paper=${p_norm})"
fi

# Verify fault clear does NOT refill paper inventory (145 remains 145)
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
p_after_clear=$(query_paper)
if [[ "$p_after_clear" == "145" ]]; then
    pass "fault clear preserved paper inventory (145) without silent refill"
else
    fail "fault clear altered paper inventory to ${p_after_clear}"
fi

# 4. Multiple copies: 3-page document, 2 copies -> 6 impressions (68549 -> 68555), paper 145 -> 139
copies_res=$(submit_cups_job "E2B_Copies3x2" "${TEST_TMP}/docs/3page.pdf" 2)
copies_st="${copies_res#*|}"
copies_imp=$(get_native_job_field "E2B_Copies3x2" "job-impressions-completed")
c_copies=$(query_counter)
p_copies=$(query_paper)
if [[ "$copies_st" == "completed" && "$copies_imp" == "6" && "$c_copies" == "68555" && "$p_copies" == "139" ]]; then
    pass "Multiple copies (3p x 2c): 6 impressions committed, counter=68555, paper=139 (no double multiplication)"
else
    fail "Multiple copies mismatch (res=${copies_res}, imp=${copies_imp}, counter=${c_copies}, paper=${p_copies})"
fi

# 5. Partial-output jam: 5-page job, inject paper-jam after 2 committed impressions
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=2 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

jam_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_JamAfter2" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
jam_jid=$(echo "$jam_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
jam_jnum="${jam_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=2$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
"$EMULATOR" --profile hp-1020w fault set paper-jam >/dev/null
touch "$EMU_STEP_RELEASE_FILE"
jam_cups_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${jam_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    jam_cups_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$jam_cups_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
jam_nat_st=$(get_native_job_field "E2B_JamAfter2" "job-state (enum)")
jam_nat_imp=$(get_native_job_field "E2B_JamAfter2" "job-impressions-completed")
c_jam=$(query_counter)
p_jam=$(query_paper)
{
    echo "jam_cups_state=${jam_cups_st}"
    echo "jam_native_state=${jam_nat_st}"
    echo "jam_native_impressions=${jam_nat_imp}"
    echo "counter_after_jam=${c_jam}"
    echo "paper_after_jam=${p_jam}"
} > "${EVIDENCE_DIR}/partial_jam.txt"

jam_clear_rc=0
"$EMULATOR" --profile hp-1020w fault clear >/dev/null 2>&1 || jam_clear_rc=$?
sleep 0.5
c_jam_after_clear=$(query_counter)
p_jam_after_clear=$(query_paper)
if [[ $jam_clear_rc -ne 0 && "$jam_cups_st" == "canceled" && "$jam_nat_st" == "aborted" && "$jam_nat_imp" == "2" && "$c_jam" == "68557" && "$p_jam" == "137" && "$c_jam_after_clear" == "68557" && "$p_jam_after_clear" == "137" ]]; then
    pass "Partial-output jam after 2 impressions: counter=68557, paper=137, native=aborted, CUPS=canceled, no replay on clear"
else
    fail "Partial-output jam mismatch (clear_rc=${jam_clear_rc}, cups=${jam_cups_st}, nat=${jam_nat_st}, imp=${jam_nat_imp}, c=${c_jam}->${c_jam_after_clear}, p=${p_jam}->${p_jam_after_clear})"
fi

# 6. Paper depletion: 5-page job with 2 sheets -> 2 committed, paper=0, observable media-empty & noPaper
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"
"$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 2 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

dep_res=$(submit_cups_job "E2B_Deplete5p" "${TEST_TMP}/docs/5page.pdf" 1)
dep_st="${dep_res#*|}"
dep_imp=$(get_native_job_field "E2B_Deplete5p" "job-impressions-completed")
c_dep=$(query_counter)
p_dep=$(query_paper)
dep_snmp_err=$(snmpget -On -Ox -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.2.1 2>/dev/null)
dep_ipp_reasons=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>/dev/null | grep "printer-state-reasons" | head -n 1 || true)
if [[ "$dep_st" == "canceled" && "$dep_imp" == "2" && "$c_dep" == "68559" && "$p_dep" == "0" && "$dep_snmp_err" =~ "40" && "$dep_ipp_reasons" =~ "media-empty" ]]; then
    pass "Paper depletion (5p with 2 sheets): 2 committed, counter=68559, paper=0, observable noPaper + media-empty"
else
    fail "Paper depletion mismatch (res=${dep_res}, imp=${dep_imp}, c=${c_dep}, p=${p_dep}, snmp=${dep_snmp_err}, ipp=${dep_ipp_reasons})"
fi

# Exact depletion boundary: 2-page job with 2 sheets completes cleanly with 0 remaining
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 2 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
exact_res=$(submit_cups_job "E2B_Exact2p" "${TEST_TMP}/docs/2page.pdf" 1)
exact_st="${exact_res#*|}"
c_exact=$(query_counter)
p_exact=$(query_paper)
if [[ "$exact_st" == "completed" && "$c_exact" == "68561" && "$p_exact" == "0" ]]; then
    pass "Exact 2-page job with 2 sheets completed cleanly with 0 remaining inventory"
else
    fail "Exact 2-page completion mismatch (res=${exact_res}, c=${c_exact}, p=${p_exact})"
fi

# 7. Cover open after 1 impression
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 20 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

cov_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_Cover1" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
cov_jid=$(echo "$cov_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
cov_jnum="${cov_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
"$EMULATOR" --profile hp-1020w fault set cover-open >/dev/null
touch "$EMU_STEP_RELEASE_FILE"
cov_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${cov_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    cov_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$cov_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
c_cov=$(query_counter)
p_cov=$(query_paper)
if [[ "$cov_st" == "canceled" && "$c_cov" == "68562" && "$p_cov" == "19" ]]; then
    pass "Cover open after 1 impression: counter=68562, paper=19, CUPS=canceled"
else
    fail "Cover open mismatch (st=${cov_st}, c=${c_cov}, p=${p_cov})"
fi

# 8. Processor SIGTERM interruption + native printer restart & job-history loss survival
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

term_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_Term1" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
term_jid=$(echo "$term_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
term_jnum="${term_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
proc_pid=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
kill -TERM "$proc_pid" 2>/dev/null || true
term_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${term_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    term_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$term_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
c_term=$(query_counter)
p_term=$(query_paper)
# Restart native printer (loses native job history) -> committed counter & inventory must survive
"$EMULATOR" stop >/dev/null
"$EMULATOR" start --profile hp-1020w >/dev/null
c_restart=$(query_counter)
p_restart=$(query_paper)
if [[ "$term_st" == "canceled" && "$c_term" == "68563" && "$p_term" == "18" && "$c_restart" == "68563" && "$p_restart" == "18" ]] && grep -q '^STATE=interrupted$' "$EMU_JOB_ACTIVE_FILE"; then
    pass "Processor SIGTERM + native restart preserved counter=68563, paper=18, STATE=interrupted"
else
    fail "SIGTERM/restart mismatch (st=${term_st}, c=${c_term}->${c_restart}, p=${p_term}->${p_restart})"
fi

# 9. Counter32 rollover (4294967294 + 3-page job -> 1)
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"
"$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" snmp-set --profile hp-1020w -counter 4294967294 -paper-level 10 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
roll_res=$(submit_cups_job "E2B_Rollover" "${TEST_TMP}/docs/3page.pdf" 1)
roll_st="${roll_res#*|}"
c_roll=$(query_counter)
p_roll=$(query_paper)
if [[ "$roll_st" == "completed" && "$c_roll" == "1" && "$p_roll" == "7" ]]; then
    pass "Counter32 rollover (4294967294 + 3 -> 1, paper=7)"
else
    fail "Counter32 rollover mismatch (res=${roll_res}, c=${c_roll}, p=${p_roll})"
fi

# 10. Genuine PWG Raster (RaS2) execution, native copies=2 rejection, and malformed/truncated raster rejection
/usr/lib/cups/filter/pdftoraster 1 user title 1 "media=A4 sides=one-sided" "${TEST_TMP}/docs/3page.pdf" 2>/dev/null | \
  /usr/lib/cups/filter/rastertopwg 1 user title 1 "media=A4 sides=one-sided" > "${TEST_TMP}/docs/3page.pwg" 2>/dev/null || true
pwg_meta=$(python3 "${SCRIPT_DIR}/raster_info.py" "${TEST_TMP}/docs/3page.pwg" "image/pwg-raster" "one-sided" 2>&1 || true)
if echo "$pwg_meta" | grep -q '"pages": 3'; then
    pass "raster_info.py parsed real CUPS-generated PWG RaS2 3-page document"
else
    fail "raster_info.py PWG RaS2 failed: ${pwg_meta}"
fi

# Truncated PWG & NumCopies=2 rejection
head -c 2000 "${TEST_TMP}/docs/3page.pwg" > "${TEST_TMP}/docs/trunc.pwg"
if python3 "${SCRIPT_DIR}/raster_info.py" "${TEST_TMP}/docs/trunc.pwg" "image/pwg-raster" "one-sided" >/dev/null 2>&1; then
    fail "raster_info.py must reject truncated PWG"
else
    pass "raster_info.py rejected truncated PWG"
fi

# Direct IPP Print-Job with image/pwg-raster (3 pages, counter 1 -> 4, paper 7 -> 4)
cat > "${TEST_TMP}/print_pwg.test" << EOF
{
    NAME "Direct PWG Print-Job"
    OPERATION Print-Job
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri \$uri
    ATTR name requesting-user-name \$user
    ATTR name job-name "E2B_DirectPWG"
    ATTR mimeMediaType document-format image/pwg-raster
    FILE ${TEST_TMP}/docs/3page.pwg
    STATUS successful-ok
}
EOF
ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/print_pwg.test" > "${EVIDENCE_DIR}/direct_pwg.txt" 2>&1 || true
for _ in $(seq 1 50); do
    if [[ "$(get_native_job_field "E2B_DirectPWG" "job-state (enum)")" == "completed" ]]; then
        break
    fi
    sleep 0.1
done
c_pwg=$(query_counter)
p_pwg=$(query_paper)
pwg_imp=$(get_native_job_field "E2B_DirectPWG" "job-impressions-completed")
if [[ "$c_pwg" == "4" && "$p_pwg" == "4" && "$pwg_imp" == "3" ]]; then
    pass "Direct PWG RaS2 Print-Job committed 3 impressions (counter=4, paper=4)"
else
    fail "Direct PWG Print-Job mismatch (c=${c_pwg}, p=${p_pwg}, imp=${pwg_imp})"
fi

# Direct IPP Print-Job with copies=2 must be rejected before output (counter & paper unchanged)
cat > "${TEST_TMP}/print_pwg_copies2.test" << EOF
{
    NAME "Direct PWG Print-Job copies=2"
    OPERATION Print-Job
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri \$uri
    ATTR name requesting-user-name \$user
    ATTR name job-name "E2B_DirectCopies2"
    ATTR mimeMediaType document-format image/pwg-raster
    GROUP job-attributes-tag
    ATTR integer copies 2
    FILE ${TEST_TMP}/docs/3page.pwg
    STATUS successful-ok
}
EOF
ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/print_pwg_copies2.test" >/dev/null 2>&1 || true
for _ in $(seq 1 50); do
    st_c2=$(get_native_job_field "E2B_DirectCopies2" "job-state (enum)")
    if [[ "$st_c2" == "aborted" || "$st_c2" == "completed" || "$st_c2" == "canceled" ]]; then
        break
    fi
    sleep 0.1
done
c_c2=$(query_counter)
p_c2=$(query_paper)
if [[ "$st_c2" == "aborted" && "$c_c2" == "4" && "$p_c2" == "4" ]]; then
    pass "Native IPP copies=2 rejected before output (state=aborted, counter=4, paper=4)"
else
    fail "Native IPP copies=2 mismatch (st=${st_c2}, c=${c_c2}, p=${p_c2})"
fi

# 11. Sticky blocking interruption + barrier timeout fail-closed
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 20 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

sticky_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_StickyJam" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
sticky_jid=$(echo "$sticky_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
sticky_jnum="${sticky_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
"$EMULATOR" --profile hp-1020w fault set paper-jam >/dev/null
sleep 0.2
# Clear fault_state.json BEFORE releasing barrier -> sticky blocking fault must still abort job
rm -f "$EMU_FAULT_STATE_FILE"
touch "$EMU_STEP_RELEASE_FILE"
sticky_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${sticky_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    sticky_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$sticky_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
c_sticky=$(query_counter)
p_sticky=$(query_paper)
if [[ "$sticky_st" == "canceled" && "$c_sticky" == "5" && "$p_sticky" == "19" ]]; then
    pass "Sticky blocking interruption refused resume after fault clearance (counter=5, paper=19)"
else
    fail "Sticky blocking interruption mismatch (st=${sticky_st}, c=${c_sticky}, p=${p_sticky})"
fi

# Barrier timeout fails closed (do not create EMU_STEP_RELEASE_FILE)
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 EMU_GATE_TIMEOUT_TENTHS=10 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
tout_res=$(submit_cups_job "E2B_BarrierTimeout" "${TEST_TMP}/docs/5page.pdf" 1)
tout_st="${tout_res#*|}"
c_tout=$(query_counter)
p_tout=$(query_paper)
if [[ "$tout_st" == "canceled" && "$c_tout" == "6" && "$p_tout" == "18" ]]; then
    pass "Deterministic barrier timeout failed closed without advancing past impression 1 (counter=6, paper=18)"
else
    fail "Barrier timeout mismatch (res=${tout_res}, c=${c_tout}, p=${p_tout})"
fi

# 12. Native printer termination during active job + missing/corrupt SNMP state + connection loss
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 EMU_GATE_TIMEOUT_TENTHS=80 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
kill_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_KillEngine" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
kill_jid=$(echo "$kill_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
kill_jnum="${kill_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
proc_pid_k=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
ipp_pid_k=$(cat "$EMU_PID_FILE")
kill -KILL "$ipp_pid_k" 2>/dev/null || true
for _ in $(seq 1 80); do
    if ! kill -0 "$proc_pid_k" 2>/dev/null; then
        break
    fi
    sleep 0.1
done
c_kill=$(query_counter)
p_kill=$(query_paper)
if ! kill -0 "$proc_pid_k" 2>/dev/null && [[ "$c_kill" == "7" && "$p_kill" == "17" ]]; then
    pass "Native engine termination aborted active processor cleanly (counter=7, paper=17)"
else
    fail "Native engine termination mismatch (proc_alive=$(kill -0 "$proc_pid_k" 2>/dev/null && echo yes || echo no), c=${c_kill}, p=${p_kill})"
fi
cancel -a "$EMU_CUPS_QUEUE" >/dev/null 2>&1 || true

# Connection loss during document transfer (truncated HTTP/IPP socket write)
"$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
python3 - "$EMU_HOST" "$EMU_PORT" << 'PY'
import socket, sys
s = socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=2)
s.sendall(b"POST /ipp/print HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/ipp\r\nContent-Length: 4096\r\n\r\n\x02\x00\x00\x02\x00\x00\x00\x01")
s.close()
PY
sleep 0.3
c_conn=$(query_counter)
p_conn=$(query_paper)
if [[ "$c_conn" == "7" && "$p_conn" == "17" ]]; then
    pass "Connection loss during document transfer committed 0 impressions (counter=7, paper=17)"
else
    fail "Connection loss mismatch (c=${c_conn}, p=${p_conn})"
fi

# Missing canonical SNMP state fails closed and is not recreated
"$EMULATOR" stop-snmp >/dev/null
mv "$SNMP_STATE_FILE" "${SNMP_STATE_FILE}.bak"
miss_res=$(submit_cups_job "E2B_MissingSNMP" "$SAMPLE_PDF" 1)
miss_st="${miss_res#*|}"
if [[ "$miss_st" != "completed" && ! -f "$SNMP_STATE_FILE" ]]; then
    pass "Missing SNMP state failed closed without recreating runtime state"
else
    fail "Missing SNMP state mismatch (res=${miss_res}, exists=$(test -f "$SNMP_STATE_FILE" && echo yes || echo no))"
fi
mv "${SNMP_STATE_FILE}.bak" "$SNMP_STATE_FILE"
"$EMULATOR" start-snmp --profile hp-1020w >/dev/null

# 13. Concurrent fault injection during multi-page impression progression + isolated CUPS restart
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"
EMU_IMPRESSION_INTERVAL_MS=150 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
conc_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_Concurrent" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
conc_jid=$(echo "$conc_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
conc_jnum="${conc_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^STATE=processing$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
"$EMULATOR" --profile hp-1020w fault set paper-jam >/dev/null 2>&1 || true
conc_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${conc_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    conc_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$conc_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
c_conc=$(query_counter)
p_conc=$(query_paper)
delta_c=$((c_conc - 7))
delta_p=$((17 - p_conc))
if [[ "$delta_c" -eq "$delta_p" && "$delta_c" -ge 0 && "$delta_c" -le 5 ]]; then
    pass "Concurrent fault injection preserved exact counter/inventory invariant (delta=${delta_c}, st=${conc_st})"
else
    fail "Concurrent fault injection mismatch (delta_c=${delta_c}, delta_p=${delta_p}, st=${conc_st})"
fi

# Active CUPS job cancellation / scheduler disconnect during processing (or live CUPS restart if sudo -n available)
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE" "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
cr_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_CupsDisconnect" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/3page.pdf" 2>&1)
cr_jid=$(echo "$cr_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
cr_jnum="${cr_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
if sudo -n true 2>/dev/null; then
    sudo -n systemctl restart cups
    touch "$EMU_STEP_RELEASE_FILE"
    for _ in $(seq 1 60); do
        if [[ "$(get_native_job_field "E2B_CupsDisconnect" "job-state (enum)")" == "completed" ]]; then
            break
        fi
        sleep 0.1
    done
    c_cr=$(query_counter)
    p_cr=$(query_paper)
    if [[ "$c_cr" == "$((c_conc + 3))" && "$p_cr" == "$((p_conc - 3))" ]]; then
        pass "Live CUPS restart during processing completed cleanly without replay (counter=${c_cr}, paper=${p_cr})"
    else
        fail "Live CUPS restart mismatch (c=${c_conc}->${c_cr}, p=${p_conc}->${p_cr})"
    fi
else
    # Unprivileged fallback: cancel CUPS job mid-processing and release barrier -> native completes/aborts once, zero replay
    cancel "$cr_jid" >/dev/null 2>&1 || true
    touch "$EMU_STEP_RELEASE_FILE"
    for _ in $(seq 1 60); do
        st_cr=$(get_native_job_field "E2B_CupsDisconnect" "job-state (enum)")
        if [[ "$st_cr" == "completed" || "$st_cr" == "aborted" || "$st_cr" == "canceled" ]]; then
            break
        fi
        sleep 0.1
    done
    sleep 0.3
    c_cr=$(query_counter)
    p_cr=$(query_paper)
    if [[ "$c_cr" == "$((c_conc + 3))" && "$p_cr" == "$((p_conc - 3))" ]]; then
        pass "CUPS mid-processing cancel/disconnect completed without replay (counter=${c_cr}, paper=${p_cr}; live cupsd restart skipped without root)"
    else
        fail "CUPS mid-processing disconnect mismatch (c=${c_conc}->${c_cr}, p=${p_conc}->${p_cr})"
    fi
fi

# Capture final raw IPP and SNMP evidence
ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test > "${EVIDENCE_DIR}/final_ipp_attrs.txt" 2>&1 || true
snmpget -On -Oe -Ox -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" \
    1.3.6.1.2.1.43.8.2.1.9.1.1 1.3.6.1.2.1.43.8.2.1.10.1.1 1.3.6.1.2.1.43.10.2.1.3.1.1 1.3.6.1.2.1.43.10.2.1.4.1.1 \
    > "${EVIDENCE_DIR}/final_snmp_oids.txt" 2>&1 || true
cp "$EMU_PROCESSOR_LOG_FILE" "${EVIDENCE_DIR}/processor.log" 2>/dev/null || true

echo ""
echo "============================================================"
echo "  HP Execution Smoke Test Results:"
echo "    PASSED:  ${PASSED}"
echo "    FAILED:  ${FAILED}"
echo "============================================================"
[[ $FAILED -eq 0 ]]