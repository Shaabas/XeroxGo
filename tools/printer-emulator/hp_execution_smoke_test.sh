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

release_current_step_barrier() {
    local rel_file
    rel_file=$(sed -n 's/^STEP_RELEASE_FILE=//p' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null | head -n 1)
    if [[ -n "$rel_file" ]]; then
        touch "$rel_file"
    fi
}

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
if "$EMULATOR" --profile hp-1020w fault clear --target snmp >/dev/null 2>&1; then
    fail "fault clear --target snmp must reject uninitialized paper (-2)"
else
    pass "fault clear --target snmp rejected uninitialized paper (-2)"
fi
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
"$EMULATOR" --profile hp-1020w fault clear --target ipp >/dev/null

# Verify SNMP is idle (3) with clear error bits (00) and uninitialized paper (-2) before submission
uninit_prt_st=$(snmpget -On -Oe -Oqv -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.1.1 2>/dev/null | tr -d '[:space:]')
uninit_err_hex=$(snmpget -On -Ox -Oqv -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.2.1 2>/dev/null | tr -d '[:space:]"')
uninit_paper_pre=$(query_paper | tr -d '[:space:]')
if [[ "$uninit_prt_st" == "3" && ( "$uninit_err_hex" == "00" || "$uninit_err_hex" == "0000" ) && "$uninit_paper_pre" == "-2" ]]; then
    pass "Pre-submission SNMP verified clean except uninitialized paper (status=3, err=${uninit_err_hex}, paper=${uninit_paper_pre})"
else
    fail "Pre-submission SNMP not in expected clean+uninitialized-paper state (status=${uninit_prt_st}, err=${uninit_err_hex}, paper=${uninit_paper_pre})"
fi

# Submit 1-page job while tray level is still -2 -> must fail closed due to unknown inventory, counter stays 68544
uninit_res=$(submit_cups_job "E2B_UninitPaper" "$SAMPLE_PDF" 1)
uninit_st="${uninit_res#*|}"
c_uninit=$(query_counter)
p_uninit=$(query_paper)
if [[ "$uninit_st" != "completed" && "$c_uninit" == "68544" && "$p_uninit" == "-2" ]] && \
   grep -Fq "canonical paper inventory -2 is uninitialized or out of bounds" "$EMU_LOG_FILE" 2>/dev/null; then
    pass "Uninitialized tray (-2) failed closed on unknown inventory without counter advance (state=${uninit_st}, counter=${c_uninit}, paper=${p_uninit})"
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
release_current_step_barrier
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
if [[ $jam_clear_rc -ne 0 && "$jam_nat_st" == "aborted" && "$jam_nat_imp" == "2" && "$c_jam" == "68557" && "$p_jam" == "137" && "$c_jam_after_clear" == "68557" && "$p_jam_after_clear" == "137" ]]; then
    pass "Partial-output jam after 2 impressions: counter=68557, paper=137, native=aborted, CUPS=${jam_cups_st}, no replay on clear"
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

# Exact depletion boundary: 2-page job with 2 sheets completes cleanly with 0 remaining AND immediate noPaper + media-empty
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 2 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
exact_res=$(submit_cups_job "E2B_Exact2p" "${TEST_TMP}/docs/2page.pdf" 1)
exact_st="${exact_res#*|}"
c_exact=$(query_counter)
p_exact=$(query_paper)
exact_snmp_err=$(snmpget -On -Ox -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.2.1 2>/dev/null)
exact_ipp_reasons=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>/dev/null | grep "printer-state-reasons" | head -n 1 || true)
zero_clear_rc=0
"$EMULATOR" --profile hp-1020w fault clear >/dev/null 2>&1 || zero_clear_rc=$?
if [[ "$exact_st" == "completed" && "$c_exact" == "68561" && "$p_exact" == "0" && "$exact_snmp_err" =~ "40" && "$exact_ipp_reasons" =~ "media-empty" && $zero_clear_rc -ne 0 ]]; then
    pass "Exact 2-page job with 2 sheets completed cleanly with immediate noPaper + media-empty and blocked zero-paper clear"
else
    fail "Exact 2-page completion mismatch (res=${exact_res}, c=${c_exact}, p=${p_exact}, snmp=${exact_snmp_err}, ipp=${exact_ipp_reasons}, zero_clear_rc=${zero_clear_rc})"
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
release_current_step_barrier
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
pwg_ppd="/etc/cups/ppd/${EMU_CUPS_QUEUE}.ppd"
if [[ ! -r "$pwg_ppd" ]]; then
    fail "Test queue PPD missing or unreadable: ${pwg_ppd}"
    exit 1
fi
if [[ ! -x /usr/lib/cups/filter/pdftopdf ]]; then
    fail "Required CUPS filter /usr/lib/cups/filter/pdftopdf missing or not executable"
    exit 1
fi
set +e
PPD="$pwg_ppd" /usr/lib/cups/filter/pdftopdf 1 user title 1 "media=A4 PageSize=A4 sides=one-sided print-color-mode=monochrome" "${TEST_TMP}/docs/3page.pdf" \
    > "${TEST_TMP}/docs/3page_a4.pdf" 2> "${EVIDENCE_DIR}/pwg_pdftopdf.stderr"
pdftopdf_rc=$?
set -e
if [[ $pdftopdf_rc -ne 0 ]]; then
    fail "pdftopdf failed (rc=${pdftopdf_rc}); stderr: $(tr '\n' ' ' < "${EVIDENCE_DIR}/pwg_pdftopdf.stderr")"
    exit 1
fi
set +e
PPD="$pwg_ppd" /usr/lib/cups/filter/pdftoraster 1 user title 1 "media=A4 PageSize=A4 sides=one-sided print-color-mode=monochrome" "${TEST_TMP}/docs/3page_a4.pdf" \
    > "${TEST_TMP}/docs/3page.ras" 2> "${EVIDENCE_DIR}/pwg_pdftoraster.stderr"
pdf2ras_rc=$?
set -e
if [[ $pdf2ras_rc -ne 0 ]]; then
    fail "pdftoraster failed (rc=${pdf2ras_rc}); stderr: $(tr '\n' ' ' < "${EVIDENCE_DIR}/pwg_pdftoraster.stderr")"
    exit 1
fi
set +e
PPD="$pwg_ppd" /usr/lib/cups/filter/rastertopwg 1 user title 1 "media=A4 PageSize=A4 sides=one-sided print-color-mode=monochrome" < "${TEST_TMP}/docs/3page.ras" \
    > "${TEST_TMP}/docs/3page.pwg" 2> "${EVIDENCE_DIR}/pwg_rastertopwg.stderr"
ras2pwg_rc=$?
set -e
if [[ $ras2pwg_rc -ne 0 ]]; then
    fail "rastertopwg failed (rc=${ras2pwg_rc}); stderr: $(tr '\n' ' ' < "${EVIDENCE_DIR}/pwg_rastertopwg.stderr")"
    exit 1
fi
pwg_meta=$(python3 "${SCRIPT_DIR}/raster_info.py" "${TEST_TMP}/docs/3page.pwg" "image/pwg-raster" "one-sided" 2>&1 || true)
if ! echo "$pwg_meta" | grep -q '"pages": 3' || ! echo "$pwg_meta" | grep -q '"simplex": true'; then
    fail "raster_info.py PWG RaS2 failed: ${pwg_meta}"
    exit 1
fi
if ! pwg_libcups_meta=$(python3 - "${TEST_TMP}/docs/3page.pwg" << 'PY'
import ctypes, os, struct, sys

path = sys.argv[1]
lib = ctypes.CDLL("libcups.so.2")
lib.cupsRasterOpen.restype = ctypes.c_void_p
lib.cupsRasterOpen.argtypes = [ctypes.c_int, ctypes.c_int]
lib.cupsRasterClose.argtypes = [ctypes.c_void_p]
lib.cupsRasterReadHeader2.restype = ctypes.c_int
lib.cupsRasterReadHeader2.argtypes = [ctypes.c_void_p, ctypes.c_void_p]
lib.cupsRasterReadPixels.restype = ctypes.c_uint
lib.cupsRasterReadPixels.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_uint]

fd = os.open(path, os.O_RDONLY)
ras = lib.cupsRasterOpen(fd, 0)
if not ras:
    os.close(fd)
    raise SystemExit("cupsRasterOpen failed")

hdr = ctypes.create_string_buffer(1796)
pages = []
try:
    while lib.cupsRasterReadHeader2(ras, hdr):
        raw = hdr.raw
        duplex = struct.unpack("<I", raw[272:276])[0]
        hw_res = struct.unpack("<2I", raw[276:284])
        page_size = struct.unpack("<2I", raw[352:360])
        cups_width, cups_height, _media_type, _bpc, _bpp, bytes_per_line, _co, color_space = struct.unpack("<8I", raw[372:404])
        if page_size != (595, 842):
            raise SystemExit(f"Expected A4 PageSize=(595, 842), got {page_size}")
        if duplex != 0:
            raise SystemExit(f"Expected simplex Duplex=0, got {duplex}")
        if color_space not in (3, 18):  # CUPS_CSPACE_K=3 or CUPS_CSPACE_SW=18
            raise SystemExit(f"Expected monochrome color space (3 or 18), got {color_space}")
        buf = ctypes.create_string_buffer(bytes_per_line)
        for _ in range(cups_height):
            if lib.cupsRasterReadPixels(ras, buf, bytes_per_line) != bytes_per_line:
                raise SystemExit("Short pixel read")
        pages.append({"page_size": page_size, "hw_res": hw_res, "duplex": duplex, "color_space": color_space, "width": cups_width, "height": cups_height})
finally:
    lib.cupsRasterClose(ras)
    os.close(fd)

if len(pages) != 3:
    raise SystemExit(f"Expected 3 pages, got {len(pages)}")
print(f"libcups_verified pages={len(pages)} page_size={pages[0]['page_size']} color_space={pages[0]['color_space']} duplex={pages[0]['duplex']}")
PY
); then
    fail "Independent libcups PWG A4 verification failed: ${pwg_libcups_meta}"
    exit 1
fi
cp "${TEST_TMP}/docs/3page.pwg" "${EVIDENCE_DIR}/3page.pwg"
cp "${TEST_TMP}/docs/3page_a4.pdf" "${EVIDENCE_DIR}/3page_a4.pdf"
pass "raster_info.py + libcups verified real CUPS-generated 3-page A4 monochrome simplex PWG (${pwg_libcups_meta})"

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

# 11. Sticky blocking interruption (actual fault clearance for recoverable fault) + stale release rejection + barrier timeout fail-closed
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"* "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" snmp-set --profile hp-1020w -paper-level 20 >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null

sticky_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_StickyCov" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
sticky_jid=$(echo "$sticky_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
sticky_jnum="${sticky_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
# Establish blocking cover-open fault, then perform actual SNMP+controller fault clearance BEFORE releasing barrier
"$EMULATOR" --profile hp-1020w fault set cover-open >/dev/null
"$EMULATOR" --profile hp-1020w fault set --target snmp healthy >/dev/null
rm -f "$EMU_FAULT_STATE_FILE"
release_current_step_barrier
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
    pass "Sticky blocking interruption refused resume after actual fault clearance (counter=5, paper=19)"
else
    fail "Sticky blocking interruption mismatch (st=${sticky_st}, c=${c_sticky}, p=${p_sticky})"
fi

# Stale release file & barrier timeout fail closed
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"* "$EMU_JOB_ACTIVE_FILE"
touch "${EMU_STEP_RELEASE_FILE}.999999.1"
EMU_PAUSE_AFTER_IMPRESSION=1 EMU_GATE_TIMEOUT_TENTHS=10 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
tout_res=$(submit_cups_job "E2B_BarrierTimeout" "${TEST_TMP}/docs/5page.pdf" 1)
tout_st="${tout_res#*|}"
c_tout=$(query_counter)
p_tout=$(query_paper)
if [[ "$tout_st" == "canceled" && "$c_tout" == "6" && "$p_tout" == "18" ]]; then
    pass "Stale release ignored & deterministic barrier timeout failed closed at impression 1 (counter=6, paper=18)"
else
    fail "Barrier timeout mismatch (res=${tout_res}, c=${c_tout}, p=${p_tout})"
fi

# 12. Native printer termination during active job (WITHOUT canceling CUPS job before restart) + transfer interruption + corrupt/lock failures
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"* "$EMU_JOB_ACTIVE_FILE"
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
# Native engine termination without premature cancel: poll until actual CUPS terminal outcome, capture missing native history + partial output
"$EMULATOR" start --profile hp-1020w >/dev/null
kill_cups_st=""
kill_cups_reasons=""
for _ in $(seq 1 100); do
    kill_cups_attrs=$(ipptool -tv "ipp://localhost:631/jobs/${kill_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    kill_cups_st=$(echo "$kill_cups_attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$kill_cups_st" in
        completed|canceled|aborted)
            kill_cups_reasons=$(echo "$kill_cups_attrs" | grep "job-state-reasons" | head -n 1 || true)
            break
            ;;
    esac
    sleep 0.1
done
kill_nat_count=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/native_get_jobs.test" 2>&1 | grep -c 'job-id (integer) =' || true)
c_kill_after=$(query_counter)
p_kill_after=$(query_paper)
{
    echo "cups_state=${kill_cups_st}"
    echo "cups_reasons=${kill_cups_reasons}"
    echo "native_jobs_after_restart=${kill_nat_count}"
    echo "counter=${c_kill}->${c_kill_after}"
    echo "paper=${p_kill}->${p_kill_after}"
} > "${EVIDENCE_DIR}/native_restart_evidence.txt"
if ! kill -0 "$proc_pid_k" 2>/dev/null && [[ "$kill_cups_st" =~ ^(completed|canceled|aborted)$ && "$c_kill" == "7" && "$p_kill" == "17" && "$c_kill_after" == "7" && "$p_kill_after" == "17" && "$kill_nat_count" -eq 0 ]]; then
    pass "Native engine termination + restart reached CUPS terminal state=${kill_cups_st} with partial counter=7, paper=17, native_jobs=0, no replay"
else
    fail "Native engine termination mismatch (proc_alive=$(kill -0 "$proc_pid_k" 2>/dev/null && echo yes || echo no), c=${c_kill}->${c_kill_after}, p=${p_kill}->${p_kill_after}, nat=${kill_nat_count}, st=${kill_cups_st})"
fi

# Partial raster Print-Job transfer interruption (valid IPP encoding, truncated raster body) -> 0 processor invocations
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
rm -f "$EMU_JOB_ACTIVE_FILE"
proc_inv_before=$(grep -c '^\[PRINT-PROCESSOR\]' "$EMU_PROCESSOR_LOG_FILE" 2>/dev/null || true)
python3 - "$EMU_HOST" "$EMU_PORT" "${TEST_TMP}/docs/3page.pwg" << 'PY'
import socket, struct, sys
with open(sys.argv[3], "rb") as f:
    pwg = f.read()
def attr(tag, name, val):
    nb, vb = name.encode(), val.encode()
    return bytes([tag]) + struct.pack(">H", len(nb)) + nb + struct.pack(">H", len(vb)) + vb
uri = f"ipp://{sys.argv[1]}:{sys.argv[2]}/ipp/print"
ipp_hdr = (
    b"\x02\x00\x00\x02\x00\x00\x00\x01\x01"
    + attr(0x47, "attributes-charset", "utf-8")
    + attr(0x48, "attributes-natural-language", "en")
    + attr(0x45, "printer-uri", uri)
    + attr(0x42, "requesting-user-name", "tester")
    + attr(0x42, "job-name", "E2B_PartialTransfer")
    + attr(0x49, "document-format", "image/pwg-raster")
    + b"\x03"
)
partial = ipp_hdr + pwg[:1024]
total_len = len(ipp_hdr) + len(pwg)
s = socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=2)
s.sendall(f"POST /ipp/print HTTP/1.1\r\nHost: {sys.argv[1]}:{sys.argv[2]}\r\nContent-Type: application/ipp\r\nContent-Length: {total_len}\r\n\r\n".encode() + partial)
s.close()
PY
sleep 0.3
proc_inv_after=$(grep -c '^\[PRINT-PROCESSOR\]' "$EMU_PROCESSOR_LOG_FILE" 2>/dev/null || true)
c_conn=$(query_counter)
p_conn=$(query_paper)
if [[ "$proc_inv_after" == "$proc_inv_before" && "$c_conn" == "7" && "$p_conn" == "17" ]] && { [[ ! -f "$EMU_JOB_ACTIVE_FILE" ]] || grep -q '^STATE=interrupted$' "$EMU_JOB_ACTIVE_FILE"; }; then
    pass "Partial raster transfer disconnect produced 0 completions and committed 0 impressions (counter=7, paper=17)"
else
    fail "Partial transfer disconnect mismatch (inv=${proc_inv_before}->${proc_inv_after}, marker=$(cat "$EMU_JOB_ACTIVE_FILE" 2>/dev/null || echo absent), c=${c_conn}, p=${p_conn})"
fi

# Missing & corrupt canonical SNMP state fail closed without recreating runtime state
"$EMULATOR" stop-snmp >/dev/null
mv "$SNMP_STATE_FILE" "${SNMP_STATE_FILE}.bak"
miss_res=$(submit_cups_job "E2B_MissingSNMP" "$SAMPLE_PDF" 1)
miss_st="${miss_res#*|}"
echo "{corrupt_json" > "$SNMP_STATE_FILE"
corr_res=$(submit_cups_job "E2B_CorruptSNMP" "$SAMPLE_PDF" 1)
corr_st="${corr_res#*|}"
rm -f "$SNMP_STATE_FILE"
mv "${SNMP_STATE_FILE}.bak" "$SNMP_STATE_FILE"
"$EMULATOR" start-snmp --profile hp-1020w >/dev/null
if [[ "$miss_st" != "completed" && "$corr_st" != "completed" ]]; then
    pass "Missing and corrupt SNMP runtime state both failed closed (miss=${miss_st}, corr=${corr_st})"
else
    fail "Missing/corrupt SNMP state mismatch (miss=${miss_st}, corr=${corr_st})"
fi

# Actual flock failure regression (hold commit.lock while EMU_COMMIT_LOCK_TIMEOUT_SEC=1)
"$EMULATOR" stop >/dev/null
EMU_COMMIT_LOCK_TIMEOUT_SEC=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
{
    flock -x 8
    sleep 2.5
} 8>"${EMU_FAULT_STATE_FILE}.commit.lock" &
flock_holder=$!
sleep 0.1
lockf_res=$(submit_cups_job "E2B_FlockFail" "$SAMPLE_PDF" 1)
wait "$flock_holder" 2>/dev/null || true
lockf_st="${lockf_res#*|}"
c_lockf=$(query_counter)
p_lockf=$(query_paper)
if [[ "$lockf_st" != "completed" && "$c_lockf" == "7" && "$p_lockf" == "17" ]]; then
    pass "Actual flock contention timeout prevented impression commit (counter=7, paper=17)"
else
    fail "Actual flock failure mismatch (res=${lockf_res}, c=${c_lockf}, p=${p_lockf})"
fi

# Parent death while waiting for commit lock (positively wait for processor STATE=processing before killing parent)
"$EMULATOR" stop >/dev/null
EMU_COMMIT_LOCK_TIMEOUT_SEC=5 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
rm -f "$EMU_JOB_ACTIVE_FILE"
ipp_pid_lock_kill=$(cat "$EMU_PID_FILE")
python3 - "${EMU_FAULT_STATE_FILE}.commit.lock" "$ipp_pid_lock_kill" "$EMU_JOB_ACTIVE_FILE" << 'PY' &
import fcntl, os, signal, sys, time
lock_path, parent_pid, active_path = sys.argv[1], int(sys.argv[2]), sys.argv[3]
with open(lock_path, "w") as f:
    fcntl.flock(f, fcntl.LOCK_EX)
    for _ in range(100):
        if os.path.exists(active_path):
            with open(active_path) as af:
                txt = af.read()
            if "STATE=processing" in txt and "IMPRESSIONS_COMPLETED=0" in txt:
                break
        time.sleep(0.05)
    time.sleep(0.3)
    os.kill(parent_pid, signal.SIGKILL)
    time.sleep(0.3)
    fcntl.flock(f, fcntl.LOCK_UN)
PY
lock_kill_holder=$!
sleep 0.1
lp -d "$EMU_CUPS_QUEUE" -t "E2B_KillUnderLock" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "$SAMPLE_PDF" >/dev/null 2>&1
wait "$lock_kill_holder" 2>/dev/null || true
sleep 0.4
c_lk=$(query_counter)
p_lk=$(query_paper)
cancel -a "$EMU_CUPS_QUEUE" >/dev/null 2>&1 || true
if [[ "$c_lk" == "7" && "$p_lk" == "17" ]]; then
    pass "Parent death while processor waited for commit lock aborted before commit (counter=7, paper=17)"
else
    fail "Parent death under commit lock mismatch (c=${c_lk}, p=${p_lk})"
fi

# Synthetic SIGINT pre-first-impression via pre-execution gate
pre_gate="${TEST_TMP}/pre_exec.gate"
pre_rel="${TEST_TMP}/pre_exec.rel"
touch "$pre_gate"
"$EMULATOR" stop >/dev/null
rm -f "${pre_rel}"* "$EMU_JOB_ACTIVE_FILE"
EMU_JOB_GATE_FILE="$pre_gate" EMU_JOB_RELEASE_FILE="$pre_rel" "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
sigint_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_PreSigInt" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "$SAMPLE_PDF" 2>&1)
sigint_jid=$(echo "$sigint_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
sigint_jnum="${sigint_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^STATE=processing$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
proc_pid_si=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
kill -INT "$proc_pid_si" 2>/dev/null || true
si_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${sigint_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    si_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$si_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
rm -f "$pre_gate"
c_si=$(query_counter)
p_si=$(query_paper)
if [[ "$si_st" == "canceled" && "$c_si" == "7" && "$p_si" == "17" ]] && grep -q '^STATE=interrupted$' "$EMU_JOB_ACTIVE_FILE"; then
    pass "Synthetic SIGINT before first impression committed 0 impressions (counter=7, paper=17, STATE=interrupted)"
else
    fail "Synthetic SIGINT pre-first-impression mismatch (st=${si_st}, c=${c_si}, p=${p_si})"
fi

# 13. Deterministic concurrency + SNMP-only blocking fault (status=printing + noToner cleared after confirmed observation) + commit-to-progress interruption
"$EMULATOR" stop >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"* "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
sticky_nat_jobs_before=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/native_get_jobs.test" 2>&1 | grep -c 'job-id (integer) =' || true)
conc_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_SnmpSticky" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/5page.pdf" 2>&1)
conc_jid=$(echo "$conc_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
conc_jnum="${conc_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
sticky_proc_pid=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null | head -n 1 || true)
sticky_nat_id=$(sed -n 's/^IPP_JOB_ID=//p' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null | head -n 1 || true)
sticky_rel_file=$(sed -n 's/^STEP_RELEASE_FILE=//p' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null | head -n 1 || true)
if [[ -z "$sticky_proc_pid" || -z "$sticky_nat_id" || -z "$sticky_rel_file" ]] || ! kill -0 "$sticky_proc_pid" 2>/dev/null; then
    fail "SNMP-only sticky fault setup failed to hold processor after impression 1 (pid=${sticky_proc_pid}, nat_id=${sticky_nat_id})"
else
    # Inject SNMP-only blocking noToner with status=printing and verify readiness fails directly
    "$EMULATOR" snmp-set --profile hp-1020w -status printing -set-error no_toner >/dev/null
    if "${SCRIPT_DIR}/snmp_responder" check-execution-ready -state "$SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1; then
        fail "snmp_responder check-execution-ready unexpectedly succeeded during SNMP-only noToner"
    fi
    sticky_obs_msg="[PRINT-PROCESSOR] Blocking fault observed during step barrier: native_job_id=${sticky_nat_id} pid=${sticky_proc_pid} impressions_committed=1"
    sticky_observed=false
    for _ in $(seq 1 100); do
        if grep -Fq "$sticky_obs_msg" "$EMU_PROCESSOR_LOG_FILE" 2>/dev/null; then
            sticky_observed=true
            break
        fi
        sleep 0.05
    done
    if [[ "$sticky_observed" != "true" ]]; then
        fail "Processor did not log sticky blocking observation within bounded timeout (${sticky_obs_msg})"
    elif ! kill -0 "$sticky_proc_pid" 2>/dev/null || ! grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        fail "Original processor did not remain held at impression 1 after sticky fault observation"
    else
        # Clear SNMP-only fault ONLY after confirmed observation, verify raw SNMP clearance, then release original barrier
        "$EMULATOR" snmp-set --profile hp-1020w -status printing -clear-all-errors >/dev/null
        sticky_snmp_cleared=$(snmpget -On -Oe -Ox -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.5.1.2.1 2>/dev/null || true)
        if ! echo "$sticky_snmp_cleared" | grep -qE 'Hex-STRING:[[:space:]]*00([[:space:]]*00)?[[:space:]]*$'; then
            fail "Raw SNMP error OID did not clear before barrier release (${sticky_snmp_cleared})"
        fi
        touch "$sticky_rel_file"
        conc_st=""
        for _ in $(seq 1 100); do
            attrs=$(ipptool -tv "ipp://localhost:631/jobs/${conc_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
            conc_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
            case "$conc_st" in completed|canceled|aborted) break ;; esac
            sleep 0.1
        done
        c_conc=$(query_counter)
        p_conc=$(query_paper)
        conc_nat_st=$(get_native_job_field "E2B_SnmpSticky" "job-state (enum)")
        conc_nat_imp=$(get_native_job_field "E2B_SnmpSticky" "job-impressions-completed")
        sticky_nat_jobs_after=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/native_get_jobs.test" 2>&1 | grep -c 'job-id (integer) =' || true)
        if [[ "$conc_st" == "canceled" && "$conc_nat_st" == "aborted" && "$conc_nat_imp" == "1" && "$c_conc" == "8" && "$p_conc" == "16" && "$sticky_nat_jobs_after" == "$((sticky_nat_jobs_before + 1))" ]]; then
            pass "SNMP-only noToner+printing sticky fault observed (pid=${sticky_proc_pid}, nat_id=${sticky_nat_id}) and blocked impression 2 after clearance (imp=1, counter=8, paper=16)"
        else
            fail "SNMP-only sticky fault mismatch (st=${conc_st}, nat_st=${conc_nat_st}, imp=${conc_nat_imp}, c=${c_conc}, p=${p_conc}, nat_jobs=${sticky_nat_jobs_before}->${sticky_nat_jobs_after})"
        fi
    fi
fi

# Commit-to-progress interruption: terminate AFTER durable counter/paper commit (8->9, 16->15) and BEFORE progress publication
"$EMULATOR" stop >/dev/null
rm -f "$EMU_JOB_ACTIVE_FILE"
EMU_PAUSE_AFTER_COMMIT_AT=1 "$EMULATOR" start --profile hp-1020w >/dev/null
"$EMULATOR" --profile hp-1020w fault clear >/dev/null
c2p_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_CommitToProg" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "${TEST_TMP}/docs/3page.pdf" 2>&1)
c2p_jid=$(echo "$c2p_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
c2p_jnum="${c2p_jid##*-}"
for _ in $(seq 1 100); do
    if [[ "$(query_counter)" == "9" ]]; then
        break
    fi
    sleep 0.05
done
proc_pid_c2p=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
kill -TERM "$proc_pid_c2p" 2>/dev/null || true
c2p_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${c2p_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    c2p_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$c2p_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
c_c2p=$(query_counter)
p_c2p=$(query_paper)
c2p_imp_marker=$(sed -n 's/^IMPRESSIONS_COMPLETED=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
if [[ "$c2p_st" == "canceled" && "$c_c2p" == "9" && "$p_c2p" == "15" && "$c2p_imp_marker" == "0" ]] && grep -q '^STATE=interrupted$' "$EMU_JOB_ACTIVE_FILE"; then
    pass "Commit-to-progress interruption preserved committed counter=9, paper=15 with IMPRESSIONS_COMPLETED=0 and STATE=interrupted"
else
    fail "Commit-to-progress interruption mismatch (st=${c2p_st}, c=${c2p_st}, p=${p_c2p}, marker_imp=${c2p_imp_marker})"
fi

# Terminal-state publication failure regression (finish-execution fails on 1-page job -> fail closed, committed output preserved)
snmp_pub_dir="${TEST_TMP}/snmp_pub_dir"
mkdir -p "$snmp_pub_dir"
"$EMULATOR" stop >/dev/null
"$EMULATOR" stop-snmp >/dev/null
cp "$SNMP_STATE_FILE" "${snmp_pub_dir}/snmp_state.json"
SNMP_STATE_FILE="${snmp_pub_dir}/snmp_state.json" "$EMULATOR" start-snmp --profile hp-1020w >/dev/null
rm -f "$EMU_STEP_RELEASE_FILE"* "$EMU_JOB_ACTIVE_FILE"
SNMP_STATE_FILE="${snmp_pub_dir}/snmp_state.json" EMU_PAUSE_AFTER_IMPRESSION=1 "$EMULATOR" start --profile hp-1020w >/dev/null
SNMP_STATE_FILE="${snmp_pub_dir}/snmp_state.json" "$EMULATOR" --profile hp-1020w fault clear >/dev/null
pubf_lp=$(lp -d "$EMU_CUPS_QUEUE" -t "E2B_TermPubFail" -n 1 -o media=A4 -o sides=one-sided -o print-color-mode=monochrome "$SAMPLE_PDF" 2>&1)
pubf_jid=$(echo "$pubf_lp" | sed -n 's/^request id is \([^ ]*\).*/\1/p')
pubf_jnum="${pubf_jid##*-}"
for _ in $(seq 1 100); do
    if [[ -f "$EMU_JOB_ACTIVE_FILE" ]] && grep -q '^IMPRESSIONS_COMPLETED=1$' "$EMU_JOB_ACTIVE_FILE" 2>/dev/null; then
        break
    fi
    sleep 0.05
done
chmod 0555 "$snmp_pub_dir"
release_current_step_barrier
pubf_st=""
for _ in $(seq 1 100); do
    attrs=$(ipptool -tv "ipp://localhost:631/jobs/${pubf_jnum}" "${TEST_TMP}/cups_get_job.test" 2>&1 || true)
    pubf_st=$(echo "$attrs" | awk '/job-state \(enum\) =/ {print $NF; exit}')
    case "$pubf_st" in completed|canceled|aborted) break ;; esac
    sleep 0.1
done
chmod 0755 "$snmp_pub_dir"
c_pubf=$(query_counter)
p_pubf=$(query_paper)
SNMP_STATE_FILE="${snmp_pub_dir}/snmp_state.json" "$EMULATOR" stop-snmp >/dev/null
"$EMULATOR" start-snmp --profile hp-1020w >/dev/null
if [[ "$pubf_st" == "canceled" && "$c_pubf" == "10" && "$p_pubf" == "14" ]] && grep -q '^STATE=interrupted$' "$EMU_JOB_ACTIVE_FILE"; then
    pass "Terminal-state publication failure failed closed (state=canceled, counter=10, paper=14, STATE=interrupted)"
else
    fail "Terminal-state publication failure mismatch (st=${pubf_st}, c=${c_pubf}, p=${p_pubf})"
fi

echo "SKIPPED: Live CUPS scheduler restart during processing (unprivileged host without root/isolated cupsd capability)"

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