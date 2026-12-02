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
BLOCKING_INTERRUPTION_OBSERVED=false
IMPRESSIONS_COMMITTED=0
ORIG_PPID="${PPID:-}"

verify_parent_engine_alive() {
    if [[ -z "$ORIG_PPID" || "$ORIG_PPID" -le 1 ]]; then
        return 1
    fi
    local cur_ppid
    cur_ppid=$(ps -o ppid= -p $$ 2>/dev/null | tr -d ' ' || true)
    if [[ "$cur_ppid" != "$ORIG_PPID" ]] || ! kill -0 "$ORIG_PPID" 2>/dev/null; then
        return 1
    fi
    if [[ -n "${EMU_PID_FILE:-}" && -f "$EMU_PID_FILE" ]]; then
        local file_pid
        file_pid=$(cat "$EMU_PID_FILE" 2>/dev/null || true)
        if [[ -z "$file_pid" || "$file_pid" != "$ORIG_PPID" ]]; then
            return 1
        fi
    elif [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]]; then
        return 1
    fi
    return 0
}

current_step_release_file() {
    local base_rel="${EMU_STEP_RELEASE_FILE:-${EMU_STEP_GATE_FILE:-${EMU_JOB_ACTIVE_FILE:-/tmp/emu_step}}.release}"
    echo "${base_rel}.${ORIG_PPID:-0}.${IPP_JOB_NUM:-$$}"
}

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
IMPRESSIONS_COMPLETED=${IMPRESSIONS_COMMITTED}
STEP_RELEASE_FILE=$(current_step_release_file)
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
    BLOCKING_INTERRUPTION_OBSERVED=true
    if [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" && -x "${EMU_SNMP_RESPONDER_BIN:-}" && -f "${EMU_SNMP_STATE_FILE:-}" ]]; then
        "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
    fi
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
    if [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]]; then
        base_pre_rel="${EMU_JOB_RELEASE_FILE:-${EMU_JOB_GATE_FILE}.release}"
        release_file="${base_pre_rel}.${ORIG_PPID:-0}.${IPP_JOB_NUM:-$$}"
    else
        release_file="${EMU_JOB_RELEASE_FILE:-${EMU_JOB_GATE_FILE}.release}"
    fi
    max_wait_tenths=${EMU_GATE_TIMEOUT_TENTHS:-50}
    elapsed=0
    while [[ ! -f "$release_file" ]] && [[ $elapsed -lt $max_wait_tenths ]]; do
        if [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]]; then
            if ! verify_parent_engine_alive; then
                echo "[PRINT-PROCESSOR] Native printer process (PID ${ORIG_PPID}) terminated during pre-execution gate." >&2
                exit 1
            fi
        fi
        emit_fault_reasons || { BLOCKING_INTERRUPTION_OBSERVED=true; [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]] && exit 1; }
        sleep 0.1
        elapsed=$((elapsed + 1))
    done
    if [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]]; then
        if [[ ! -f "$release_file" ]]; then
            echo "[PRINT-PROCESSOR] ERROR: Synthetic pre-execution gate timed out waiting for '${release_file}'." >&2
            exit 1
        fi
        rm -f "$release_file"
    fi
fi

has_blocking_fault_intent() {
    if [[ ! -f "$FAULT_STATE" ]]; then
        return 1
    fi
    local parsed
    if ! parsed=$(python3 "$FAULT_CONTROL" read "$FAULT_STATE" 2>/dev/null); then
        return 0
    fi
    local _scen _tgt ipp_scen _snmp_scen ipp_reasons ipp_off _upd
    IFS='|' read -r _scen _tgt ipp_scen _snmp_scen ipp_reasons ipp_off _upd <<< "$parsed"
    if [[ "$ipp_off" == "true" ]]; then
        return 0
    fi
    case "$ipp_scen" in
        paper-jam|cover-open|paper-empty|stopped) return 0 ;;
    esac
    if [[ "$ipp_reasons" =~ (media-jam|cover-open|media-empty|input-tray-missing|paused) ]]; then
        return 0
    fi
    return 1
}

has_snmp_blocking_fault() {
    local json_out
    if ! json_out=$("$EMU_SNMP_RESPONDER_BIN" get -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w -json 2>/dev/null); then
        return 0
    fi
    python3 - "$json_out" << 'PY'
import json, sys
d = json.loads(sys.argv[1])
if d.get("offline"):
    sys.exit(0)
if d.get("hr_printer_status") not in (3, 4):
    sys.exit(0)
b0, b1 = d.get("error_byte0", 0), d.get("error_byte1", 0)
if (b0 & ~0xA0) != 0 or (b1 & ~0x12) != 0:
    sys.exit(0)
sys.exit(1)
PY
}

if [[ "${EMU_EXECUTION_MODE:-transport}" == "synthetic" ]]; then
    if [[ "${EMU_IPP_PROFILE:-}" != "hp-1020w" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Synthetic execution requires EMU_IPP_PROFILE=hp-1020w (got '${EMU_IPP_PROFILE:-unset}')." >&2
        exit 1
    fi
    if ! verify_parent_engine_alive; then
        echo "[PRINT-PROCESSOR] ERROR: Original native printer parent (PID ${ORIG_PPID:-unknown}) is not alive or not owned." >&2
        exit 1
    fi
    if [[ -z "${EMU_SNMP_STATE_FILE:-}" || ! -f "$EMU_SNMP_STATE_FILE" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Synthetic execution requires existing SNMP state file '${EMU_SNMP_STATE_FILE:-unset}'." >&2
        exit 1
    fi
    if [[ -z "${EMU_SNMP_RESPONDER_BIN:-}" || ! -x "$EMU_SNMP_RESPONDER_BIN" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Synthetic execution requires executable snmp_responder at '${EMU_SNMP_RESPONDER_BIN:-unset}'." >&2
        exit 1
    fi
    if [[ -z "${1:-}" || ! -f "$1" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Synthetic execution requires a readable raster document." >&2
        exit 1
    fi

    effective_copies="${IPP_COPIES:-${IPP_COPIES_DEFAULT:-1}}"
    if [[ "$effective_copies" != "1" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Unsupported native IPP copies=${effective_copies}; HP synthetic execution requires copies=1." >&2
        exit 1
    fi
    job_sides="${IPP_SIDES:-${IPP_SIDES_DEFAULT:-one-sided}}"
    if [[ "$job_sides" != "one-sided" ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Unsupported native IPP sides=${job_sides}; HP synthetic execution supports one-sided only." >&2
        exit 1
    fi

    raster_meta=$(python3 "${SCRIPT_DIR}/raster_info.py" "$1" "$CONTENT_TYPE" "$job_sides") || exit 1
    page_count=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["pages"])' "$raster_meta") || exit 1
    if [[ ! "$page_count" =~ ^[0-9]+$ || "$page_count" -lt 1 ]]; then
        echo "[PRINT-PROCESSOR] ERROR: Invalid raster page count '${page_count}'." >&2
        exit 1
    fi

    commit_lock_dir=$(dirname "$FAULT_STATE")
    mkdir -p "$commit_lock_dir" 2>/dev/null || true
    commit_lock_file="${EMU_COMMIT_LOCK_FILE:-${FAULT_STATE}.commit.lock}"

    imp=1
    while [[ $imp -le $page_count ]]; do
        if [[ "$INTERRUPTED" == "true" || "$BLOCKING_INTERRUPTION_OBSERVED" == "true" ]]; then
            "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
            exit 143
        fi
        if ! verify_parent_engine_alive; then
            echo "[PRINT-PROCESSOR] Native printer process (PID ${ORIG_PPID}) terminated before impression ${imp}/${page_count}." >&2
            "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
            exit 1
        fi
        emit_fault_reasons || {
            BLOCKING_INTERRUPTION_OBSERVED=true
            "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
            exit 1
        }

        # Synchronize final fault authorization, parent ownership check, and atomic output transaction
        commit_rc=0
        commit_out=""
        commit_out=$({
            if ! flock -x 9; then
                exit 11
            fi
            if ! verify_parent_engine_alive; then
                exit 12
            fi
            if has_blocking_fault_intent; then
                exit 10
            fi
            "$EMU_SNMP_RESPONDER_BIN" commit-impression -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w
        } 9>"$commit_lock_file") || commit_rc=$?

        if [[ $commit_rc -eq 11 ]]; then
            BLOCKING_INTERRUPTION_OBSERVED=true
            echo "[PRINT-PROCESSOR] ERROR: Failed to acquire commit lock '${commit_lock_file}' before impression ${imp}/${page_count}." >&2
            exit 1
        elif [[ $commit_rc -eq 12 ]]; then
            BLOCKING_INTERRUPTION_OBSERVED=true
            echo "[PRINT-PROCESSOR] Native printer process (PID ${ORIG_PPID}) lost ownership under commit lock before impression ${imp}/${page_count}." >&2
            exit 1
        elif [[ $commit_rc -eq 10 ]]; then
            BLOCKING_INTERRUPTION_OBSERVED=true
            "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
            echo "[PRINT-PROCESSOR] Execution halted before impression ${imp}/${page_count} due to active blocking fault." >&2
            exit 1
        elif [[ $commit_rc -eq 4 ]]; then
            BLOCKING_INTERRUPTION_OBSERVED=true
            echo 'STATE: +media-empty-error' >&2
            if [[ -n "${EMU_HOST:-}" && -n "${EMU_PORT:-}" ]]; then
                if ! python3 "$FAULT_CONTROL" media "$EMU_HOST" "$EMU_PORT" empty >/dev/null; then
                    echo "[PRINT-PROCESSOR] ERROR: Failed to publish IPP media-empty telemetry after paper depletion." >&2
                fi
            fi
            echo "[PRINT-PROCESSOR] Paper depleted before impression ${imp}/${page_count}." >&2
            exit 1
        elif [[ $commit_rc -ne 0 ]]; then
            BLOCKING_INTERRUPTION_OBSERVED=true
            "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
            echo "[PRINT-PROCESSOR] Atomic impression commit failed before impression ${imp}/${page_count} (rc=${commit_rc})." >&2
            exit 1
        fi

        IMPRESSIONS_COMMITTED=$imp
        write_active_marker "processing"
        echo "ATTR: job-impressions-completed=${imp}" >&2

        paper_after=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["paper_level"])' "$commit_out" 2>/dev/null || echo "-1")
        if [[ "$paper_after" == "0" ]]; then
            echo 'STATE: +media-empty-error' >&2
            if [[ -n "${EMU_HOST:-}" && -n "${EMU_PORT:-}" ]]; then
                if ! python3 "$FAULT_CONTROL" media "$EMU_HOST" "$EMU_PORT" empty >/dev/null; then
                    echo "[PRINT-PROCESSOR] ERROR: Failed to publish IPP media-empty telemetry upon final-sheet depletion." >&2
                    exit 1
                fi
            fi
        fi

        if [[ -n "${EMU_PAUSE_AFTER_IMPRESSION:-}" && "$imp" -eq "$EMU_PAUSE_AFTER_IMPRESSION" ]] || [[ -n "${EMU_STEP_GATE_FILE:-}" && -f "$EMU_STEP_GATE_FILE" ]]; then
            step_rel=$(current_step_release_file)
            max_step_ticks=$(( ${EMU_GATE_TIMEOUT_TENTHS:-50} * 2 ))
            step_tick=0
            while [[ ! -f "$step_rel" ]] && [[ $step_tick -lt $max_step_ticks ]]; do
                if ! verify_parent_engine_alive; then
                    echo "[PRINT-PROCESSOR] Native printer process (PID ${ORIG_PPID}) terminated during step barrier." >&2
                    exit 1
                fi
                emit_fault_reasons || { BLOCKING_INTERRUPTION_OBSERVED=true; }
                if has_blocking_fault_intent || has_snmp_blocking_fault; then
                    BLOCKING_INTERRUPTION_OBSERVED=true
                fi
                sleep 0.05
                step_tick=$((step_tick + 1))
            done
            if [[ ! -f "$step_rel" ]]; then
                "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
                echo "[PRINT-PROCESSOR] ERROR: Deterministic step barrier timed out waiting for '${step_rel}'." >&2
                exit 1
            fi
            rm -f "$step_rel"
            if [[ "$BLOCKING_INTERRUPTION_OBSERVED" == "true" ]]; then
                "$EMU_SNMP_RESPONDER_BIN" finish-execution -interrupted -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null 2>&1 || true
                echo "[PRINT-PROCESSOR] Refusing to resume after sticky blocking interruption during barrier." >&2
                exit 1
            fi
        elif [[ "${EMU_IMPRESSION_INTERVAL_MS:-0}" -gt 0 ]]; then
            sleep "$(awk "BEGIN{printf \"%.3f\", ${EMU_IMPRESSION_INTERVAL_MS}/1000}")"
        fi
        imp=$((imp + 1))
    done

    "$EMU_SNMP_RESPONDER_BIN" finish-execution -state "$EMU_SNMP_STATE_FILE" -profile hp-1020w >/dev/null || exit 1
elif [[ "${EMU_EXECUTION_MODE:-transport}" != "transport" ]]; then
    echo "[PRINT-PROCESSOR] ERROR: Unsupported EMU_EXECUTION_MODE '${EMU_EXECUTION_MODE}'." >&2
    exit 1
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
