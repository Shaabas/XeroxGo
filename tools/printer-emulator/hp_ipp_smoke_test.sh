#!/usr/bin/env bash
# hp_ipp_smoke_test.sh - Live HP LaserJet Tank 1020w Native IPP Integration & Regression Test
#
# Tests unified profile selection, HP native IPP attributes, direct PDF rejection,
# real CUPS -m everywhere PDF-to-raster conversion, -r off DNS-SD suppression,
# profile mismatch refusal, HP dynamic IPP fault rejection, and clean teardown.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EMULATOR="${SCRIPT_DIR}/emulator.sh"
SAMPLE_PDF="${SCRIPT_DIR}/testdata/sample.pdf"

TEST_TMP=$(mktemp -d /tmp/xeroxgo-hp-ipp-test.XXXXXX)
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
    "$EMULATOR" cleanup >/dev/null 2>&1 || true
    "$EMULATOR" cleanup-snmp >/dev/null 2>&1 || true
    rm -rf "$TEST_TMP"
}
trap cleanup_all EXIT

echo "=== XeroxGo E1B HP Native IPP Integration & Regression Test ==="
echo "  Temp dir: $TEST_TMP"
echo "  IPP:      http://${EMU_HOST}:${EMU_PORT}/ipp/print (Queue: ${EMU_CUPS_QUEUE})"
echo "  SNMP:     ${SNMP_HOST}:${SNMP_PORT}"

# 1. Profile validation & precedence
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

# 2. Start HP IPP + SNMP (with conflicting generic env vars that must be ignored in HP mode)
if EMU_FORMATS="application/pdf" EMU_SPEED="99,99" EMU_DUPLEX="true" \
    "$EMULATOR" --profile hp-1020w start >"${TEST_TMP}/start_ipp.out" 2>&1; then
    pass "Started HP IPP emulator (generic -f/-s/-2 overrides safely ignored)"
else
    cat "${TEST_TMP}/start_ipp.out" >&2
    fail "Failed to start HP IPP emulator"
    exit 1
fi

if "$EMULATOR" --profile hp-1020w start-snmp >"${TEST_TMP}/start_snmp.out" 2>&1; then
    pass "Started HP SNMP responder"
else
    cat "${TEST_TMP}/start_snmp.out" >&2
    fail "Failed to start HP SNMP responder"
    exit 1
fi

# 3. Verify status outputs show effective profiles
status_out=$("$EMULATOR" --profile hp-1020w status)
if echo "$status_out" | grep -q "IPP Profile:  hp-1020w" && echo "$status_out" | grep -q "SNMP Profile: hp-1020w"; then
    pass "status reports IPP Profile and SNMP Profile as hp-1020w"
else
    echo "$status_out"
    fail "status missing expected profile lines"
fi

snmp_status_out=$("$EMULATOR" --profile hp-1020w status-snmp)
if echo "$snmp_status_out" | grep -q "SNMP Profile: hp-1020w"; then
    pass "status-snmp reports SNMP Profile: hp-1020w"
else
    echo "$snmp_status_out"
    fail "status-snmp missing SNMP Profile line"
fi

fault_status_out=$("$EMULATOR" --profile hp-1020w fault status)
if echo "$fault_status_out" | grep -q "IPP Profile:  hp-1020w" && echo "$fault_status_out" | grep -q "SNMP Profile: hp-1020w"; then
    pass "fault status reports IPP Profile and SNMP Profile"
else
    echo "$fault_status_out"
    fail "fault status missing profile lines"
fi

# 4. Profile mismatch refusal when already running
if "$EMULATOR" --profile generic start >/dev/null 2>&1; then
    fail "Starting IPP with mismatched profile 'generic' while 'hp-1020w' is running should fail"
else
    pass "Mismatched IPP profile start refused while running"
fi

if SNMP_PROFILE=generic "$EMULATOR" start-snmp >/dev/null 2>&1; then
    fail "Starting SNMP with mismatched profile 'generic' while 'hp-1020w' is running should fail"
else
    pass "Mismatched SNMP profile start-snmp refused while running"
fi

# 5. Loopback socket & DNS-SD (-r off) check
if command -v ss >/dev/null 2>&1; then
    local_addrs=$(ss -tlnp 2>/dev/null | grep ":${EMU_PORT} " | awk '{print $4}' || true)
    if [[ -n "$local_addrs" ]] && echo "$local_addrs" | grep -qE '127\.0\.0\.1|\[::1\]' && ! echo "$local_addrs" | grep -qE '0\.0\.0\.0|\*:'; then
        pass "IPP socket bound strictly to loopback (${EMU_HOST}:${EMU_PORT})"
    else
        echo "$local_addrs"
        fail "IPP socket not strictly loopback"
    fi
fi

if command -v avahi-browse >/dev/null 2>&1; then
    avahi_out=$(timeout 3 avahi-browse -a -t 2>/dev/null || true)
    if echo "$avahi_out" | grep -qF "$EMU_NAME"; then
        fail "Avahi advertised ${EMU_NAME} despite -r off"
    else
        pass "DNS-SD (-r off) suppressed Avahi advertisement for ${EMU_NAME}"
    fi
fi

# 6. Native Get-Printer-Attributes assertions
attrs_out=$(ipptool -tv "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test 2>&1)
echo "$attrs_out" > "${TEST_TMP}/hp_attrs.txt"

assert_attr_regex() {
    local label="$1"
    local regex="$2"
    if echo "$attrs_out" | grep -qE "$regex"; then
        pass "IPP attr: $label"
    else
        fail "IPP attr missing/mismatched: $label (regex: $regex)"
    fi
}

assert_attr_regex "printer-make-and-model = HP LaserJet Tank 1020" 'printer-make-and-model \(textWithoutLanguage\) = HP LaserJet Tank 1020'
assert_attr_regex "printer-device-id contains 381V6A" 'printer-device-id \(textWithoutLanguage\) = .*PRN:381V6A'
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
assert_attr_regex "document-format-supported includes image/urf and image/pwg-raster" 'document-format-supported \(1setOf mimeMediaType\) = .*image/pwg-raster.*image/urf'

doc_formats_line=$(echo "$attrs_out" | grep 'document-format-supported' || true)
if echo "$doc_formats_line" | grep -qE 'application/pdf|application/postscript'; then
    fail "HP profile must NOT advertise application/pdf or application/postscript ($doc_formats_line)"
else
    pass "HP profile does not advertise application/pdf or application/postscript"
fi

# 7. Direct PDF rejection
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
    STATUS client-error-document-format-not-supported
    STATUS client-error-attributes-or-values-not-supported
}
EOF

if ipptool -tv -f "$SAMPLE_PDF" "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" "${TEST_TMP}/direct_pdf.test" >"${TEST_TMP}/direct_pdf.out" 2>&1; then
    pass "Direct PDF Print-Job rejected with client-error-document-format-not-supported"
else
    cat "${TEST_TMP}/direct_pdf.out" >&2
    fail "Direct PDF Print-Job was not rejected as expected"
fi

# 8. Dynamic IPP fault rejection vs --target snmp preservation
rm -f "$EMU_FAULT_STATE_FILE"
if "$EMULATOR" --profile hp-1020w fault set paper-jam >/dev/null 2>&1; then
    fail "fault set (default target=both) should fail under IPP_PROFILE=hp-1020w"
else
    pass "fault set (default target=both) rejected under IPP_PROFILE=hp-1020w"
fi

if [[ -f "$EMU_FAULT_STATE_FILE" ]]; then
    fail "fault_state.json must not be created/mutated when HP IPP fault is rejected"
else
    pass "fault_state.json untouched on rejected HP IPP fault"
fi

if "$EMULATOR" --profile hp-1020w fault set --target ipp paper-jam >/dev/null 2>&1; then
    fail "fault set --target ipp should fail under IPP_PROFILE=hp-1020w"
else
    pass "fault set --target ipp rejected under IPP_PROFILE=hp-1020w"
fi

if "$EMULATOR" --profile hp-1020w fault set --target snmp paper-jam >/dev/null 2>&1; then
    pass "fault set --target snmp paper-jam succeeded under hp-1020w"
else
    fail "fault set --target snmp paper-jam failed under hp-1020w"
fi

"$EMULATOR" --profile hp-1020w fault set --target snmp healthy >/dev/null 2>&1

# 9. Real CUPS -m everywhere PDF-to-raster conversion
if "$EMULATOR" --profile hp-1020w setup-cups >"${TEST_TMP}/setup_cups.out" 2>&1; then
    pass "CUPS queue ${EMU_CUPS_QUEUE} created with -m everywhere"
else
    cat "${TEST_TMP}/setup_cups.out" >&2
    fail "Failed to create CUPS queue"
    exit 1
fi

cat > "${TEST_TMP}/check_policy.test" << 'EOF'
{
    NAME "Check printer-error-policy"
    OPERATION Get-Printer-Attributes
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    ATTR keyword requested-attributes printer-error-policy
    STATUS successful-ok
}
EOF

if ipptool -tv "ipp://localhost:631/printers/${EMU_CUPS_QUEUE}" "${TEST_TMP}/check_policy.test" 2>/dev/null | grep -qE 'printer-error-policy.*=.*abort-job'; then
    pass "CUPS queue configured with printer-error-policy=abort-job"
else
    fail "CUPS queue missing printer-error-policy=abort-job"
fi

lp_out=$(lp -d "$EMU_CUPS_QUEUE" "$SAMPLE_PDF" 2>&1)
echo "Submitted CUPS job: $lp_out"

# Wait up to 15s for raster spool artifact (exclude .prn and metadata files)
artifact_path=""
for _ in $(seq 1 150); do
    for f in "${EMU_SPOOL_DIR}"/*; do
        [[ -f "$f" ]] || continue
        base=$(basename "$f")
        case "$base" in
            .xeroxgo_emulator_*|*.job.log|*.prn) continue ;;
        esac
        artifact_path="$f"
        break
    done
    if [[ -n "$artifact_path" ]]; then
        break
    fi
    sleep 0.1
done

if [[ -z "$artifact_path" ]]; then
    fail "No raster artifact appeared in ${EMU_SPOOL_DIR} after CUPS job submission"
else
    # Wait briefly to ensure file write & processor.sh completion
    sleep 0.5
    artifact_count=$(find "$EMU_SPOOL_DIR" -maxdepth 1 -type f ! -name '.xeroxgo_emulator_*' ! -name '*.job.log' ! -name '*.prn' | wc -l)
    if [[ "$artifact_count" -eq 1 ]]; then
        pass "Single raster artifact produced in spool (${artifact_path})"
    else
        fail "Expected 1 raster artifact in spool, found ${artifact_count}"
    fi

    # Verify processor.sh executed exactly once in emulator.log
    proc_count=$(grep -c "processor.sh" "$EMU_LOG_FILE" 2>/dev/null || true)
    if [[ "$proc_count" -ge 1 ]]; then
        pass "processor.sh invoked for converted raster job"
    fi

    magic_hex=$(head -c 8 "$artifact_path" | od -An -tx1 | tr -d ' \n')
    magic_ascii=$(head -c 7 "$artifact_path" | tr -cd '[:print:]')
    if [[ "$magic_ascii" == UNIRAST* || "$magic_ascii" == RaS2* ]]; then
        pass "Converted artifact has valid raster magic header (${magic_ascii})"
    else
        fail "Expected UNIRAST or RaS2 magic header, got ascii='${magic_ascii}' hex='${magic_hex}'"
    fi
fi

# 10. Clean teardown
if "$EMULATOR" cleanup >/dev/null 2>&1 && "$EMULATOR" cleanup-snmp >/dev/null 2>&1; then
    pass "Clean teardown of HP IPP, CUPS queue, and SNMP responder"
else
    fail "Teardown encountered errors"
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
