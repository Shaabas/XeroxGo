#!/usr/bin/env bash
# processor.sh - Print processing command for ippeveprinter
#
# Reads the document stream to complete genuine print jobs.
# Emits CUPS filter protocol state messages (STATE: +<reason>-error / STATE: -<reason>-error)
# from canonical fault_state.json via fault_control.py.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAULT_CONTROL="${SCRIPT_DIR}/fault_control.py"
FAULT_STATE="${EMU_FAULT_STATE_FILE:-${SCRIPT_DIR}/fault_state.json}"
JOB_NAME="${IPP_JOB_NAME:-unknown}"
USER_NAME="${IPP_JOB_ORIGINATING_USER_NAME:-unknown}"
CONTENT_TYPE="${CONTENT_TYPE:-unknown}"
IPP_JOB_NUM="${IPP_JOB_ID:-unknown}"
COMPLETED_CLEANLY=false
INTERRUPTED=false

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

handle_signal() {
    local sig="${1:-TERM}"
    INTERRUPTED=true
    COMPLETED_CLEANLY=false
    write_active_marker "interrupted"
    echo "[PRINT-PROCESSOR] Job interrupted by SIG${sig}: name='${JOB_NAME}' user='${USER_NAME}'" >&2
    if [[ "$sig" == "INT" ]]; then
        exit 130
    fi
    exit 143
}

handle_exit() {
    if [[ "$INTERRUPTED" == "true" ]] || [[ "$COMPLETED_CLEANLY" != "true" ]]; then
        write_active_marker "interrupted"
    fi
}

trap 'handle_signal INT' INT
trap 'handle_signal TERM' TERM
trap handle_exit EXIT

emit_fault_reasons() {
    local reasons="" rc=0
    reasons=$(python3 "$FAULT_CONTROL" reasons "$FAULT_STATE") || rc=$?
    if [[ $rc -eq 1 ]] || [[ $rc -gt 2 ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Refusing to treat corrupt fault control state '${FAULT_STATE}' as healthy." >&2
        return 1
    fi

    local active_set=" " r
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
    return 0
}

# Announce active job processing before emitting fault reasons or holding gate
write_active_marker "processing"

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

completion_msg="[PRINT-PROCESSOR] Job completed successfully: name='${JOB_NAME}' user='${USER_NAME}' format='${CONTENT_TYPE}'"
if [[ -n "${EMU_PROCESSOR_LOG_FILE:-}" ]]; then
    printf '%s\n' "$completion_msg" >> "$EMU_PROCESSOR_LOG_FILE"
fi
echo "$completion_msg" >&2

if [[ "$INTERRUPTED" == "true" ]]; then
    exit 143
fi

COMPLETED_CLEANLY=true
write_active_marker "completed"
exit 0
