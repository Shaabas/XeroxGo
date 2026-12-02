#!/usr/bin/env bash
# processor.sh - Print processing command for ippeveprinter
#
# Reads the document stream to complete genuine print jobs.
# Supports coordinated fault injection during active genuine jobs by emitting
# CUPS filter protocol state messages (STATE: +<reason>-error / STATE: -<reason>-error)
# based on structured JSON intent in fault_state.json.
#
# ippeveprinter transitions the IPP job to 'completed' with reason
# 'job-completed-successfully' when this command exits 0.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAULT_STATE="${EMU_FAULT_STATE_FILE:-${SCRIPT_DIR}/fault_state.json}"
JOB_NAME="${IPP_JOB_NAME:-unknown}"
USER_NAME="${IPP_JOB_ORIGINATING_USER_NAME:-unknown}"
CONTENT_TYPE="${CONTENT_TYPE:-unknown}"
IPP_JOB_NUM="${IPP_JOB_ID:-unknown}"
COMPLETED_CLEANLY=false

emit_fault_reasons() {
    local reasons=""
    if [[ -f "$FAULT_STATE" ]]; then
        reasons=$(python3 -c '
import json, sys
try:
    with open(sys.argv[1], "r", encoding="utf-8") as f:
        data = json.load(f)
    if not isinstance(data, dict):
        sys.exit(0)
    r = data.get("ipp_reasons", [])
    if isinstance(r, list):
        for item in r:
            if isinstance(item, str) and item:
                print(item)
except Exception:
    pass
' "$FAULT_STATE" 2>/dev/null || true)
    fi

    local active_set=" "
    local r
    while IFS= read -r r; do
        case "$r" in
            media-jam) echo 'STATE: +media-jam-error' >&2; active_set+="media-jam-error " ;;
            cover-open) echo 'STATE: +cover-open-error' >&2; active_set+="cover-open-error " ;;
            media-empty) echo 'STATE: +media-empty-error' >&2; active_set+="media-empty-error " ;;
            input-tray-missing) echo 'STATE: +input-tray-missing-error' >&2; active_set+="input-tray-missing-error " ;;
            toner-empty) echo 'STATE: +toner-empty-error' >&2; active_set+="toner-empty-error " ;;
            paused) echo 'STATE: +paused-error' >&2; active_set+="paused-error " ;;
        esac
    done <<< "$reasons"

    local all_reasons=(
        other-error cover-open-error input-tray-missing-error marker-supply-empty-error
        marker-supply-low-error marker-waste-almost-full-error marker-waste-full-error
        media-empty-error media-jam-error media-low-error media-needed-error
        moving-to-paused-error paused-error spool-area-full-error toner-empty-error toner-low-error
    )
    local cand
    for cand in "${all_reasons[@]}"; do
        if [[ "$active_set" != *" ${cand} "* ]]; then
            echo "STATE: -${cand}" >&2
        fi
    done
}

emit_fault_reasons

# Track produced print artifact in spool directory manifest
if [[ -n "${1:-}" ]]; then
    spool_dir="$(dirname "$1")"
    base_file="$(basename "$1")"
    manifest="${spool_dir}/.xeroxgo_emulator_manifest"
    if [[ -d "$spool_dir" ]]; then
        echo "$base_file" >> "$manifest"
        echo "${base_file%.*}.prn" >> "$manifest"
    fi
fi

write_active_marker() {
    local target_state="$1"
    if [[ -n "${EMU_JOB_ACTIVE_FILE:-}" ]]; then
        local marker_dir tmp_marker
        marker_dir="$(dirname "$EMU_JOB_ACTIVE_FILE")"
        if [[ -d "$marker_dir" ]]; then
            tmp_marker="${marker_dir}/.job_active_tmp_${$}_${RANDOM}"
            cat << STATE_EOF > "$tmp_marker"
JOB_NAME=${JOB_NAME}
IPP_JOB_ID=${IPP_JOB_NUM}
USER_NAME=${USER_NAME}
PID=$$
STATE=${target_state}
TIMESTAMP=$(date +%s%N)
STATE_EOF
            mv -f "$tmp_marker" "$EMU_JOB_ACTIVE_FILE"
        fi
    fi
}

cleanup_active_marker() {
    if [[ "$COMPLETED_CLEANLY" != "true" ]]; then
        write_active_marker "interrupted"
    fi
}
trap cleanup_active_marker EXIT INT TERM

# Announce active job processing with job-specific marker written atomically
write_active_marker "processing"

# Hold execution if test gate file is present until release file is created (bounded timeout)
if [[ -n "${EMU_JOB_GATE_FILE:-}" ]] && [[ -f "$EMU_JOB_GATE_FILE" ]]; then
    release_file="${EMU_JOB_RELEASE_FILE:-${EMU_JOB_GATE_FILE}.release}"
    max_wait_tenths=${EMU_GATE_TIMEOUT_TENTHS:-50}
    elapsed=0
    while [[ ! -f "$release_file" ]] && [[ $elapsed -lt $max_wait_tenths ]]; do
        emit_fault_reasons
        sleep 0.1
        elapsed=$((elapsed + 1))
    done
fi

COMPLETED_CLEANLY=true
write_active_marker "completed"
echo "[PRINT-PROCESSOR] Job completed successfully: name='${JOB_NAME}' user='${USER_NAME}' format='${CONTENT_TYPE}'" >&2
if [[ -n "${EMU_PROCESSOR_LOG_FILE:-}" ]]; then
    echo "[PRINT-PROCESSOR] Job completed successfully: name='${JOB_NAME}' user='${USER_NAME}' format='${CONTENT_TYPE}'" >> "$EMU_PROCESSOR_LOG_FILE"
fi

exit 0
