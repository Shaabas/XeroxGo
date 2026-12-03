#!/usr/bin/env bash
# emulator.sh - Control script for local IPP Everywhere printer emulator
#
# Uses CUPS ippeveprinter to emulate an isolated IPP Everywhere printer on localhost.
# Never sends jobs to physical hardware. Dedicated spool directory preserves print artifacts.
# Includes comprehensive safety checks: queue ownership tracking, PID validation,
# spool path verification, and port readiness guarantees.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Configuration with environment variable overrides
EMU_HOST="${EMU_HOST:-localhost}"
EMU_PORT="${EMU_PORT:-8631}"
EMU_NAME="${EMU_NAME:-XeroxGoEmu}"
EMU_CUPS_QUEUE="${EMU_CUPS_QUEUE:-XeroxGoEmu}"
EMU_SPOOL_DIR="${EMU_SPOOL_DIR:-${SCRIPT_DIR}/spool}"
EMU_PID_FILE="${EMU_PID_FILE:-${SCRIPT_DIR}/emulator.pid}"
EMU_LOG_FILE="${EMU_LOG_FILE:-${SCRIPT_DIR}/emulator.log}"
EMU_META_FILE="${EMU_META_FILE:-${SCRIPT_DIR}/cups_queue.meta}"
EMU_LOCK_DIR="${SCRIPT_DIR}/.emulator_startup.lock"
EMU_PROCESSOR="${EMU_PROCESSOR:-${SCRIPT_DIR}/processor.sh}"
EMU_FORMATS="${EMU_FORMATS:-application/pdf,image/pwg-raster,image/urf,application/octet-stream,text/plain,application/postscript}"
EMU_SPEED="${EMU_SPEED:-20,20}"
EMU_DUPLEX="${EMU_DUPLEX:-true}"
SPOOL_MARKER_NAME=".xeroxgo_emulator_spool"
SPOOL_MANIFEST_NAME=".xeroxgo_emulator_manifest"

# Unified Profile configuration (generic | hp-1020w)
EMU_PROFILE_EXPLICIT=false
if [[ -n "${EMU_PROFILE:-}" ]]; then
    EMU_PROFILE_EXPLICIT=true
fi
EMU_PROFILE="${EMU_PROFILE:-generic}"
IPP_PROFILE="${IPP_PROFILE:-}"
SNMP_PROFILE="${SNMP_PROFILE:-}"
CLI_PROFILE=""
IPP_PROFILE_EXPLICIT=false
SNMP_PROFILE_EXPLICIT=false
EFFECTIVE_IPP_PROFILE="generic"
EFFECTIVE_SNMP_PROFILE="generic"
HP_IPP_CONF="${SCRIPT_DIR}/profiles/hp-1020w.ipp.conf"
EMU_EXECUTION_MODE="${EMU_EXECUTION_MODE:-transport}"
case "$EMU_EXECUTION_MODE" in
    transport|synthetic) ;;
    *)
        echo "ERROR: Invalid EMU_EXECUTION_MODE '${EMU_EXECUTION_MODE}'. Must be 'transport' or 'synthetic'." >&2
        exit 1
        ;;
esac

# SNMP emulator configuration with environment variable overrides
SNMP_HOST="${SNMP_HOST:-127.0.0.1}"
SNMP_PORT="${SNMP_PORT:-1161}"
SNMP_COMMUNITY="${SNMP_COMMUNITY:-public}"
SNMP_PID_FILE="${SNMP_PID_FILE:-${SCRIPT_DIR}/snmp_responder.pid}"
SNMP_LOG_FILE="${SNMP_LOG_FILE:-${SCRIPT_DIR}/snmp_responder.log}"
SNMP_STATE_FILE="${SNMP_STATE_FILE:-${SCRIPT_DIR}/snmp_state.json}"
SNMP_LOCK_DIR="${SCRIPT_DIR}/.snmp_startup.lock"

# Coordinated Fault Controller configuration with environment variable overrides
EMU_FAULT_STATE_FILE="${EMU_FAULT_STATE_FILE:-${SCRIPT_DIR}/fault_state.json}"
EMU_IPP_PAUSED_FILE="${EMU_IPP_PAUSED_FILE:-${SCRIPT_DIR}/ipp_paused.flag}"

validate_profile_name() {
    local profile="$1"
    local source_name="$2"
    case "$profile" in
        generic|hp-1020w)
            return 0
            ;;
        *)
            echo "ERROR: Invalid ${source_name} '${profile}'. Supported profiles: generic, hp-1020w." >&2
            return 1
            ;;
    esac
}

resolve_profiles() {
    local base_profile="${CLI_PROFILE:-$EMU_PROFILE}"
    validate_profile_name "$base_profile" "profile" || return 1

    if [[ -n "$CLI_PROFILE" || "$EMU_PROFILE_EXPLICIT" == "true" || -n "$IPP_PROFILE" ]]; then
        IPP_PROFILE_EXPLICIT=true
    fi
    if [[ -n "$CLI_PROFILE" || "$EMU_PROFILE_EXPLICIT" == "true" || -n "$SNMP_PROFILE" ]]; then
        SNMP_PROFILE_EXPLICIT=true
    fi

    EFFECTIVE_IPP_PROFILE="${IPP_PROFILE:-$base_profile}"
    EFFECTIVE_SNMP_PROFILE="${SNMP_PROFILE:-$base_profile}"

    validate_profile_name "$EFFECTIVE_IPP_PROFILE" "IPP_PROFILE" || return 1
    validate_profile_name "$EFFECTIVE_SNMP_PROFILE" "SNMP_PROFILE" || return 1

    # Preserve canonical SNMP reset semantics: only forward -profile when explicitly requested
    if [[ "$SNMP_PROFILE_EXPLICIT" == "true" ]]; then
        SNMP_PROFILE="$EFFECTIVE_SNMP_PROFILE"
    else
        SNMP_PROFILE=""
    fi
    return 0
}

get_ipp_profile_meta_file() {
    echo "${EMU_PID_FILE}.profile"
}

# Authoritative running IPP profile resolution: cross-checks sidecar metadata against /proc/<pid>/cmdline.
# Fails closed on missing, invalid, or contradictory metadata.
resolve_running_ipp_profile() {
    if ! is_running; then
        return 1
    fi

    local pid
    pid=$(get_pid)
    if [[ -z "$pid" || ! -r "/proc/${pid}/cmdline" ]]; then
        echo "ERROR: Cannot inspect running IPP emulator process (PID: ${pid:-unknown})." >&2
        return 1
    fi

    local cmdline cmdline_profile=""
    cmdline=$(tr '\0' ' ' < "/proc/${pid}/cmdline" 2>/dev/null || true)
    if [[ "$cmdline" == *"-a "*"hp-1020w.ipp.conf"* && "$cmdline" == *"-r off"* ]]; then
        cmdline_profile="hp-1020w"
    elif [[ "$cmdline" == *"-f "* ]]; then
        cmdline_profile="generic"
    else
        echo "ERROR: Unable to determine running IPP profile from PID ${pid} command line." >&2
        return 1
    fi

    local ipp_meta_file
    ipp_meta_file=$(get_ipp_profile_meta_file)
    if [[ ! -f "$ipp_meta_file" ]]; then
        echo "ERROR: Running IPP profile metadata '${ipp_meta_file}' is missing for PID ${pid}." >&2
        return 1
    fi

    local meta_profile
    meta_profile=$(tr -d ' \t\r\n' < "$ipp_meta_file" 2>/dev/null || true)
    if [[ -z "$meta_profile" ]]; then
        echo "ERROR: Running IPP profile metadata '${ipp_meta_file}' is empty for PID ${pid}." >&2
        return 1
    fi

    if ! validate_profile_name "$meta_profile" "running IPP profile metadata"; then
        return 1
    fi

    if [[ "$meta_profile" != "$cmdline_profile" ]]; then
        echo "ERROR: Running IPP profile metadata ('${meta_profile}') contradicts process command line ('${cmdline_profile}') for PID ${pid}." >&2
        return 1
    fi

    echo "$cmdline_profile"
    return 0
}

verify_hp_loopback_listeners() {
    local pid="$1"
    local port="$2"

    if ! command -v ss >/dev/null 2>&1; then
        echo "ERROR: 'ss' command is required to verify HP loopback socket isolation." >&2
        return 1
    fi

    local ss_out
    if ! ss_out=$(ss -tlnp 2>/dev/null); then
        echo "ERROR: Failed to inspect TCP listening sockets via 'ss -tlnp'." >&2
        return 1
    fi

    local pid_lines
    pid_lines=$(echo "$ss_out" | grep -E "pid=${pid}(,|\))" || true)
    if [[ -z "$pid_lines" ]]; then
        echo "ERROR: No TCP listening sockets found for HP ippeveprinter PID ${pid}." >&2
        return 1
    fi

    local addr
    while IFS= read -r addr; do
        [[ -n "$addr" ]] || continue
        if [[ ! "$addr" =~ ^(127\.[0-9]+\.[0-9]+\.[0-9]+|\[::1\]):${port}$ ]]; then
            echo "ERROR: HP IPP process (PID ${pid}) bound non-loopback or unexpected listener '${addr}' (expected loopback port ${port})." >&2
            return 1
        fi
    done <<< "$(echo "$pid_lines" | awk '{print $4}')"

    return 0
}

get_canonical_snmp_profile() {
    if [[ ! -f "$SNMP_STATE_FILE" ]]; then
        return 1
    fi
    ensure_snmp_responder_binary
    local json_out
    if ! json_out=$("${SCRIPT_DIR}/snmp_responder" get -state "$SNMP_STATE_FILE" -json 2>/dev/null); then
        return 1
    fi
    python3 -c "import json, sys; d=json.load(sys.stdin); p=d.get('profile',''); print(p) if p else sys.exit(1)" <<< "$json_out" 2>/dev/null
}

# Locate ippeveprinter binary
find_ippeveprinter() {
    if command -v ippeveprinter >/dev/null 2>&1; then
        command -v ippeveprinter
        return 0
    fi
    for candidate in \
        "${HOME}/.local/bin/ippeveprinter" \
        "/usr/bin/ippeveprinter" \
        "/usr/sbin/ippeveprinter" \
        "/usr/local/bin/ippeveprinter" \
        "/usr/lib/cups/command/ippeveprinter"
    do
        if [[ -x "$candidate" ]]; then
            echo "$candidate"
            return 0
        fi
    done
    return 1
}

# Validate spool directory path against root, system directories, and symlink escapes
validate_spool_dir() {
    local dir="$1"
    if [[ -z "${dir// }" ]]; then
        echo "ERROR: Spool directory cannot be empty." >&2
        return 1
    fi

    local target_dir="$dir"
    if [[ -d "$target_dir" ]]; then
        target_dir=$(realpath "$target_dir" 2>/dev/null || readlink -f "$target_dir" 2>/dev/null)
    else
        local parent
        parent=$(dirname "$target_dir")
        if [[ -d "$parent" ]]; then
            local real_parent
            real_parent=$(realpath "$parent" 2>/dev/null || readlink -f "$parent" 2>/dev/null)
            target_dir="${real_parent}/$(basename "$target_dir")"
        else
            echo "ERROR: Parent directory does not exist for spool path '$dir'." >&2
            return 1
        fi
    fi

    # Reject dangerous system roots and user roots
    case "$target_dir" in
        /|/bin|/bin/*|/sbin|/sbin/*|/boot|/boot/*|/dev|/dev/*|/etc|/etc/*|/lib|/lib/*|/lib64|/lib64/*|/proc|/proc/*|/root|/root/*|/sys|/sys/*|/usr|/usr/*|/var|/var/log|/var/log/*|/opt|/home|/tmp)
            echo "ERROR: Refusing to use system directory '$target_dir' as spool directory." >&2
            return 1
            ;;
        "$HOME")
            echo "ERROR: Refusing to use user home root '$target_dir' as spool directory." >&2
            return 1
            ;;
    esac

    # Ensure target is not a symlink pointing to a forbidden directory
    if [[ -L "$dir" ]]; then
        local link_target
        link_target=$(realpath "$dir" 2>/dev/null || true)
        case "$link_target" in
            /|/bin|/bin/*|/sbin|/sbin/*|/boot|/boot/*|/dev|/dev/*|/etc|/etc/*|/lib|/lib/*|/lib64|/lib64/*|/proc|/proc/*|/root|/root/*|/sys|/sys/*|/usr|/usr/*|/var|/var/log|/var/log/*|/opt|/home|/tmp|"$HOME")
                echo "ERROR: Spool symlink points to forbidden directory '$link_target'." >&2
                return 1
                ;;
        esac
    fi

    echo "$target_dir"
    return 0
}

# Verify if a filename matches standard IPP emulator print artifacts
# Format: <job-id>-<title>.<ext> or <job-id>.<ext>
# Extensions: pdf, prn, ps, pwg, urf, bin, txt, raw, pcl, ras, dat
is_emulator_artifact() {
    local fname="$1"
    [[ -n "$fname" ]] || return 1
    local regex="^[0-9]+(-[A-Za-z0-9_.\-]+)?\.(pdf|PDF|prn|PRN|ps|PS|pwg|PWG|urf|URF|bin|BIN|txt|TXT|raw|RAW|pcl|PCL|ras|RAS|dat|DAT)$"
    [[ "$fname" =~ $regex ]]
}

# Sync artifacts actually created by emulator into spool manifest
sync_spool_manifest() {
    local spool_dir="$1"
    local manifest="${spool_dir}/${SPOOL_MANIFEST_NAME}"

    if [[ ! -d "$spool_dir" ]]; then
        return 0
    fi

    # Read from emulator log if available
    if [[ -f "$EMU_LOG_FILE" ]]; then
        while IFS= read -r fpath; do
            if [[ -n "$fpath" ]]; then
                local bname
                bname=$(basename "$fpath")
                echo "$bname" >> "$manifest"
            fi
        done < <(sed -n 's/.*Created job file "\([^"]*\)".*/\1/p' "$EMU_LOG_FILE" 2>/dev/null || true)

        while IFS= read -r fpath; do
            if [[ -n "$fpath" ]]; then
                local bname
                bname=$(basename "$fpath")
                echo "$bname" >> "$manifest"
            fi
        done < <(sed -n 's/.*Saving print command output to "\([^"]*\)".*/\1/p' "$EMU_LOG_FILE" 2>/dev/null || true)
    fi

    # Deduplicate manifest safely if it exists
    if [[ -f "$manifest" ]]; then
        sort -u "$manifest" -o "$manifest" 2>/dev/null || true
    fi
}

# Check if a filename is verified as an artifact actually produced by the emulator
is_tracked_artifact() {
    local spool_dir="$1"
    local fname="$2"
    local manifest="${spool_dir}/${SPOOL_MANIFEST_NAME}"

    # Check spool manifest file
    if [[ -f "$manifest" ]] && grep -Fxq "$fname" "$manifest" 2>/dev/null; then
        return 0
    fi

    # Check emulator log file directly as secondary verification
    if [[ -f "$EMU_LOG_FILE" ]]; then
        if grep -q "Created job file \".*/${fname}\"" "$EMU_LOG_FILE" 2>/dev/null || \
           grep -q "Saving print command output to \".*/${fname}\"" "$EMU_LOG_FILE" 2>/dev/null; then
            return 0
        fi
    fi

    return 1
}

# Verify spool directory ownership and initialize or reuse strictly
verify_and_init_spool_dir() {
    local dir="$1"
    local marker="${dir}/${SPOOL_MARKER_NAME}"
    local manifest="${dir}/${SPOOL_MANIFEST_NAME}"

    # Ensure directory exists
    if [[ ! -d "$dir" ]]; then
        mkdir -p "$dir"
    fi

    # Protect against directory being a symlink
    if [[ -L "$dir" ]]; then
        echo "ERROR: Refusing to use symlink '$dir' directly as spool directory." >&2
        return 1
    fi

    if [[ ! -f "$marker" ]]; then
        # Requirement 2 & 3: For unowned directory, require it to be empty before claiming ownership
        local entry fname
        for entry in "$dir"/* "$dir"/.*; do
            [[ -e "$entry" || -L "$entry" ]] || continue
            fname=$(basename "$entry")
            [[ "$fname" != "." && "$fname" != ".." ]] || continue

            # Allow .gitkeep in empty repository directories, reject any other file, directory, or symlink
            if [[ "$fname" != ".gitkeep" ]]; then
                echo "ERROR: Spool directory '$dir' is unowned and not empty (found '$fname')." >&2
                echo "Refusing to claim ownership of existing directory containing unrelated files." >&2
                return 1
            fi
        done

        # Directory is empty (or has only .gitkeep) - initialize ownership marker and manifest
        cat << EOF > "$marker"
EMULATOR_OWNED_SPOOL=true
CREATED_BY=xeroxgo_emulator
CREATED_AT=$(date -u +%FT%TZ)
HOST=${EMU_HOST}
PORT=${EMU_PORT}
EOF
        touch "$manifest"
        return 0
    fi

    # Requirement 4 & 8: Existing directories containing only valid emulator-owned artifacts may be reused
    if ! grep -q "EMULATOR_OWNED_SPOOL=true" "$marker" 2>/dev/null; then
        echo "ERROR: Spool directory ownership marker in '$dir' is invalid or corrupt. Refusing startup." >&2
        return 1
    fi

    # Ensure manifest file exists; treat existing manifest as authoritative
    [[ -f "$manifest" ]] || touch "$manifest"

    local entry fname
    for entry in "$dir"/* "$dir"/.*; do
        [[ -e "$entry" || -L "$entry" ]] || continue
        fname=$(basename "$entry")
        [[ "$fname" != "." && "$fname" != ".." ]] || continue

        # Refuse startup if directory contains symlinks, subdirectories, or special files
        if [[ -L "$entry" ]]; then
            echo "ERROR: Owned spool directory contains unexpected symlink '$fname'. Refusing startup for safety." >&2
            return 1
        fi
        if [[ -d "$entry" ]]; then
            echo "ERROR: Owned spool directory contains unexpected subdirectory '$fname'. Refusing startup for safety." >&2
            return 1
        fi
        if [[ ! -f "$entry" ]]; then
            echo "ERROR: Owned spool directory contains unexpected non-regular file '$fname'. Refusing startup for safety." >&2
            return 1
        fi

        # Marker, manifest, and .gitkeep are valid metadata entries
        if [[ "$fname" == "$SPOOL_MARKER_NAME" || "$fname" == "$SPOOL_MANIFEST_NAME" || "$fname" == ".gitkeep" ]]; then
            continue
        fi

        # Only recognized emulator artifacts are permitted for reuse
        if ! is_emulator_artifact "$fname"; then
            echo "ERROR: Owned spool directory contains unrecognized or foreign file '$fname'. Refusing startup for safety." >&2
            return 1
        fi

        # Do NOT automatically enroll existing files into manifest based on filename pattern alone.
        # The manifest and execution logs remain authoritative for genuine emulator artifacts.
    done

    return 0
}

# Verify that PID belongs to an active ippeveprinter process matching emulator configuration
verify_emulator_process() {
    local pid="$1"
    local expected_port="${2:-}"
    local expected_name="${3:-}"

    if [[ ! "$pid" =~ ^[0-9]+$ ]] || [[ "$pid" -le 0 ]]; then
        return 1
    fi

    if ! kill -0 "$pid" 2>/dev/null; then
        return 1
    fi

    local comm=""
    if [[ -f "/proc/${pid}/comm" ]]; then
        comm=$(cat "/proc/${pid}/comm" 2>/dev/null || true)
    else
        comm=$(ps -p "$pid" -o comm= 2>/dev/null || true)
    fi

    if [[ "$comm" != "ippeveprinter" ]]; then
        return 1
    fi

    if [[ -f "/proc/${pid}/cmdline" ]]; then
        local cmdline
        cmdline=$(tr '\0' ' ' < "/proc/${pid}/cmdline" 2>/dev/null || true)
        if [[ ! "$cmdline" =~ ippeveprinter ]]; then
            return 1
        fi
        if [[ -n "$expected_port" ]] && [[ ! "$cmdline" =~ -p[[:space:]]+"$expected_port" ]] && [[ ! "$cmdline" =~ :"$expected_port" ]]; then
            return 1
        fi
        if [[ -n "$expected_name" ]] && [[ ! "$cmdline" =~ "$expected_name" ]]; then
            return 1
        fi
    fi

    return 0
}

# Check if process is paused in kernel via SIGSTOP
is_process_paused() {
    local pid="$1"
    if [[ ! "$pid" =~ ^[0-9]+$ ]] || [[ ! -d "/proc/${pid}" ]]; then
        return 1
    fi
    local state
    state=$(awk '/^State:/ {print $2}' "/proc/${pid}/status" 2>/dev/null || true)
    if [[ "$state" == "T" ]]; then
        return 0
    fi
    return 1
}

# Check if port is in use
is_port_in_use() {
    local host="$1"
    local port="$2"

    if command -v ss >/dev/null 2>&1; then
        if ss -tln "sport = :$port" 2>/dev/null | grep -q ":$port "; then
            return 0
        fi
    fi

    if command -v lsof >/dev/null 2>&1; then
        if lsof -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
            return 0
        fi
    fi

    if timeout 1 bash -c "cat < /dev/null > /dev/tcp/${host}/${port}" 2>/dev/null; then
        return 0
    fi

    return 1
}

is_running() {
    if [[ -f "$EMU_PID_FILE" ]]; then
        local pid
        pid=$(cat "$EMU_PID_FILE" 2>/dev/null || true)
        if [[ -n "$pid" ]] && verify_emulator_process "$pid" "$EMU_PORT" "$EMU_NAME"; then
            return 0
        fi
    fi
    return 1
}

get_pid() {
    if [[ -f "$EMU_PID_FILE" ]]; then
        local pid
        pid=$(cat "$EMU_PID_FILE" 2>/dev/null || true)
        if [[ -n "$pid" ]] && verify_emulator_process "$pid" "$EMU_PORT" "$EMU_NAME"; then
            echo "$pid"
        fi
    fi
}

cmd_start() {
    # Concurrency lock to prevent race conditions during startup
    if ! mkdir "$EMU_LOCK_DIR" 2>/dev/null; then
        # Check if lock is stale (> 15 seconds)
        local lock_age=0
        if [[ -d "$EMU_LOCK_DIR" ]]; then
            local now_ts lock_ts
            now_ts=$(date +%s)
            lock_ts=$(stat -c %Y "$EMU_LOCK_DIR" 2>/dev/null || echo "$now_ts")
            lock_age=$((now_ts - lock_ts))
        fi
        if [[ $lock_age -gt 15 ]]; then
            rm -rf "$EMU_LOCK_DIR" 2>/dev/null || true
            mkdir "$EMU_LOCK_DIR" 2>/dev/null || {
                echo "ERROR: Unable to acquire startup lock." >&2
                return 1
            }
        else
            echo "ERROR: Another startup operation is currently in progress." >&2
            return 1
        fi
    fi

    # Ensure lock cleanup on exit
    release_lock() {
        rm -rf "$EMU_LOCK_DIR" 2>/dev/null || true
    }

    # Validate spool path safety
    local clean_spool
    if ! clean_spool=$(validate_spool_dir "$EMU_SPOOL_DIR"); then
        release_lock
        return 1
    fi
    EMU_SPOOL_DIR="$clean_spool"

    # Verify spool directory ownership and initialize or validate contents
    if ! verify_and_init_spool_dir "$EMU_SPOOL_DIR"; then
        release_lock
        return 1
    fi

    # Check if already running (fail closed on missing/corrupt/inconsistent profile metadata)
    if is_running; then
        local pid running_profile
        pid=$(get_pid)
        if ! running_profile=$(resolve_running_ipp_profile); then
            release_lock
            return 1
        fi
        if [[ "$running_profile" != "$EFFECTIVE_IPP_PROFILE" ]]; then
            echo "ERROR: IPP printer emulator is already running (PID: ${pid}) with profile '${running_profile}', which conflicts with requested profile '${EFFECTIVE_IPP_PROFILE}'." >&2
            echo "Stop the running emulator first before switching profiles." >&2
            release_lock
            return 1
        fi
        echo "IPP printer emulator is already running (PID: ${pid}) at ipp://${EMU_HOST}:${EMU_PORT}/ipp/print (profile: ${running_profile})"
        release_lock
        return 0
    fi

    # Clean stale PID and profile metadata files if present
    if [[ -f "$EMU_PID_FILE" ]]; then
        rm -f "$EMU_PID_FILE"
    fi
    rm -f "$(get_ipp_profile_meta_file)"

    # Check if target port is occupied by another service
    if is_port_in_use "$EMU_HOST" "$EMU_PORT"; then
        echo "ERROR: Port ${EMU_PORT} is already in use on ${EMU_HOST}. Refusing startup." >&2
        release_lock
        return 1
    fi

    local ippeveprinter_bin
    if ! ippeveprinter_bin=$(find_ippeveprinter); then
        echo "ERROR: ippeveprinter binary not found." >&2
        echo "Please install CUPS printer-application tools for your distribution:" >&2
        echo "  - Fedora / RHEL: sudo dnf install cups-printerapp" >&2
        echo "  - Debian / Ubuntu: sudo apt-get install cups-ipp-utils" >&2
        echo "  - Arch Linux: sudo pacman -S cups" >&2
        release_lock
        return 1
    fi

    if [[ ! "$EMU_PROCESSOR" = /* ]]; then
        EMU_PROCESSOR="$(pwd)/${EMU_PROCESSOR}"
    fi

    # Assemble ippeveprinter arguments based on effective IPP profile
    local args=()
    if [[ "$EFFECTIVE_IPP_PROFILE" == "hp-1020w" ]]; then
        if ! validate_loopback_host "$EMU_HOST"; then
            release_lock
            return 1
        fi
        if [[ ! -f "$HP_IPP_CONF" || ! -r "$HP_IPP_CONF" ]]; then
            echo "ERROR: HP IPP profile configuration not found or unreadable at '${HP_IPP_CONF}'." >&2
            release_lock
            return 1
        fi
        args=(
            "-a" "$HP_IPP_CONF"
            "-r" "off"
            "-n" "$EMU_HOST"
            "-p" "$EMU_PORT"
            "-d" "$EMU_SPOOL_DIR"
            "-k"
            "-v"
        )
    else
        args=(
            "-f" "$EMU_FORMATS"
            "-n" "$EMU_HOST"
            "-p" "$EMU_PORT"
            "-d" "$EMU_SPOOL_DIR"
            "-k"
            "-v"
            "-s" "$EMU_SPEED"
        )

        if [[ "$EMU_DUPLEX" == "true" ]]; then
            args+=("-2")
        fi
    fi

    if [[ -x "$EMU_PROCESSOR" ]]; then
        args+=("-c" "$EMU_PROCESSOR")
    fi

    args+=("$EMU_NAME")

    if [[ "$EMU_EXECUTION_MODE" == "synthetic" ]]; then
        if [[ "$EFFECTIVE_IPP_PROFILE" != "hp-1020w" ]]; then
            echo "ERROR: EMU_EXECUTION_MODE=synthetic requires IPP profile 'hp-1020w' (got '${EFFECTIVE_IPP_PROFILE}')." >&2
            release_lock
            return 1
        fi
        ensure_snmp_responder_binary
    fi

    export EMU_EXECUTION_MODE
    export EMU_IPP_PROFILE="$EFFECTIVE_IPP_PROFILE"
    export EMU_HOST
    export EMU_PORT
    export EMU_PID_FILE
    export EMU_FAULT_STATE_FILE
    export EMU_SNMP_STATE_FILE="$SNMP_STATE_FILE"
    export EMU_SNMP_RESPONDER_BIN="${SCRIPT_DIR}/snmp_responder"
    export EMU_JOB_ACTIVE_FILE="${EMU_JOB_ACTIVE_FILE:-}"
    export EMU_JOB_GATE_FILE="${EMU_JOB_GATE_FILE:-}"
    export EMU_JOB_RELEASE_FILE="${EMU_JOB_RELEASE_FILE:-}"
    export EMU_STEP_GATE_FILE="${EMU_STEP_GATE_FILE:-}"
    export EMU_STEP_RELEASE_FILE="${EMU_STEP_RELEASE_FILE:-}"
    export EMU_JOB_SPECIFIC_BARRIER="${EMU_JOB_SPECIFIC_BARRIER:-false}"
    export EMU_COMMIT_LOCK_TIMEOUT_SEC="${EMU_COMMIT_LOCK_TIMEOUT_SEC:-5}"
    export EMU_PAUSE_AFTER_IMPRESSION="${EMU_PAUSE_AFTER_IMPRESSION:-}"
    export EMU_PAUSE_AFTER_COMMIT_AT="${EMU_PAUSE_AFTER_COMMIT_AT:-}"
    export EMU_IMPRESSION_INTERVAL_MS="${EMU_IMPRESSION_INTERVAL_MS:-0}"
    export EMU_GATE_TIMEOUT_TENTHS="${EMU_GATE_TIMEOUT_TENTHS:-50}"
    export EMU_PROCESSOR_LOG_FILE="${EMU_PROCESSOR_LOG_FILE:-}"

    # Start ippeveprinter in background
    "$ippeveprinter_bin" "${args[@]}" > "$EMU_LOG_FILE" 2>&1 &
    local emu_pid=$!
    echo "$emu_pid" > "$EMU_PID_FILE"

    # Wait up to 5 seconds and verify actual IPP readiness (running PID alone is not success)
    local ready=false
    for _ in {1..50}; do
        if ! kill -0 "$emu_pid" 2>/dev/null; then
            break
        fi
        if command -v ipptool >/dev/null 2>&1; then
            if ipptool "ipp://${EMU_HOST}:${EMU_PORT}/ipp/print" get-printer-attributes.test >/dev/null 2>&1; then
                ready=true
                break
            fi
        else
            if grep -q "printer-uri-supported" "$EMU_LOG_FILE" 2>/dev/null; then
                ready=true
                break
            fi
        fi
        sleep 0.1
    done

    if [[ "$ready" != "true" ]]; then
        echo "ERROR: Emulator process started (PID: ${emu_pid}), but IPP endpoint failed readiness verification." >&2
        if [[ -f "$EMU_LOG_FILE" ]]; then
            cat "$EMU_LOG_FILE" >&2
        fi
        # Terminate failed process
        if kill -0 "$emu_pid" 2>/dev/null; then
            kill "$emu_pid" 2>/dev/null || true
        fi
        rm -f "$EMU_PID_FILE"
        release_lock
        return 1
    fi

    if [[ "$EFFECTIVE_IPP_PROFILE" == "hp-1020w" ]]; then
        if ! verify_hp_loopback_listeners "$emu_pid" "$EMU_PORT"; then
            if kill -0 "$emu_pid" 2>/dev/null; then
                kill "$emu_pid" 2>/dev/null || true
                sleep 0.2
                if kill -0 "$emu_pid" 2>/dev/null; then
                    kill -9 "$emu_pid" 2>/dev/null || true
                fi
            fi
            rm -f "$EMU_PID_FILE" "$(get_ipp_profile_meta_file)"
            release_lock
            return 1
        fi
    fi

    echo "$EFFECTIVE_IPP_PROFILE" > "$(get_ipp_profile_meta_file)"

    echo "IPP printer emulator started (PID: ${emu_pid})"
    echo "  IPP Profile: ${EFFECTIVE_IPP_PROFILE}"
    echo "  Endpoint:    ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"
    echo "  Spool Dir:   ${EMU_SPOOL_DIR}"
    echo "  Log File:    ${EMU_LOG_FILE}"

    release_lock
    return 0
}

cmd_stop() {
    if [[ ! -f "$EMU_PID_FILE" ]]; then
        echo "IPP printer emulator is not running (no PID file)."
        return 0
    fi

    local pid
    pid=$(cat "$EMU_PID_FILE" 2>/dev/null || true)

    if [[ -z "$pid" ]] || [[ ! "$pid" =~ ^[0-9]+$ ]]; then
        echo "Warning: PID file contains malformed PID '${pid}'. Removing invalid PID file."
        rm -f "$EMU_PID_FILE"
        return 0
    fi

    if ! kill -0 "$pid" 2>/dev/null; then
        echo "Notice: Stale PID file (${pid}). Process is already terminated."
        rm -f "$EMU_PID_FILE"
        return 0
    fi

    # Strictly validate that PID belongs to expected ippeveprinter process before signaling
    if ! verify_emulator_process "$pid" "$EMU_PORT" "$EMU_NAME"; then
        echo "ERROR: PID ${pid} does not match running ippeveprinter emulator on port ${EMU_PORT}." >&2
        echo "Refusing to signal unrelated process." >&2
        return 1
    fi

    # If process is paused in kernel via SIGSTOP (e.g. offline fault), resume it so it can handle SIGTERM
    if is_process_paused "$pid" || [[ -f "$EMU_IPP_PAUSED_FILE" ]]; then
        kill -CONT "$pid" 2>/dev/null || true
        rm -f "$EMU_IPP_PAUSED_FILE"
    fi

    echo "Stopping IPP printer emulator (PID: ${pid})..."
    kill "$pid" 2>/dev/null || true

    # Graceful wait for termination
    local terminated=false
    for _ in {1..30}; do
        if ! kill -0 "$pid" 2>/dev/null; then
            terminated=true
            break
        fi
        sleep 0.1
    done

    # Only if still alive after timeout, re-verify PID before sending SIGKILL
    if [[ "$terminated" != "true" ]]; then
        if verify_emulator_process "$pid" "$EMU_PORT" "$EMU_NAME"; then
            echo "Process did not terminate gracefully after timeout; terminating PID ${pid}..."
            kill -9 "$pid" 2>/dev/null || true
        else
            echo "Warning: PID ${pid} changed before forced termination; aborted kill." >&2
        fi
    fi

    rm -f "$EMU_PID_FILE" "$(get_ipp_profile_meta_file)"
    echo "IPP printer emulator stopped."
    return 0
}

cmd_status() {
    if is_running; then
        local pid display_ipp_profile display_snmp_profile
        pid=$(get_pid)
        if ! display_ipp_profile=$(resolve_running_ipp_profile); then
            return 1
        fi
        display_snmp_profile=$(get_canonical_snmp_profile 2>/dev/null || echo "$EFFECTIVE_SNMP_PROFILE")
        if [[ -n "$pid" ]] && is_process_paused "$pid"; then
            echo "Status: RUNNING (PID: ${pid}, PAUSED/OFFLINE)"
        else
            echo "Status: RUNNING (PID: ${pid})"
        fi
        echo "  IPP Profile:  ${display_ipp_profile}"
        echo "  SNMP Profile: ${display_snmp_profile}"
        echo "  Endpoint:     ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"
        echo "  Spool Dir:    ${EMU_SPOOL_DIR}"
        echo "  Log File:     ${EMU_LOG_FILE}"

        if [[ -d "$EMU_SPOOL_DIR" ]]; then
            local file_count=0
            local entry fname
            for entry in "$EMU_SPOOL_DIR"/*; do
                [[ -f "$entry" && ! -L "$entry" ]] || continue
                fname=$(basename "$entry")
                if is_emulator_artifact "$fname"; then
                    file_count=$((file_count + 1))
                fi
            done
            echo "  Jobs in spool: ${file_count}"
        fi
        return 0
    else
        echo "Status: STOPPED"
        return 1
    fi
}

cmd_setup_cups() {
    if ! command -v lpadmin >/dev/null 2>&1; then
        echo "ERROR: lpadmin command not found. Please install CUPS client tools." >&2
        return 1
    fi

    if ! lpstat -r >/dev/null 2>&1; then
        echo "ERROR: CUPS scheduler is not running. Please start cups service (sudo systemctl start cups)." >&2
        return 1
    fi

    if ! is_running; then
        echo "Notice: Emulator is not running. Starting emulator first..."
        cmd_start
    else
        local running_profile
        if ! running_profile=$(resolve_running_ipp_profile); then
            return 1
        fi
        if [[ "$IPP_PROFILE_EXPLICIT" == "true" && "$EFFECTIVE_IPP_PROFILE" != "$running_profile" ]]; then
            echo "ERROR: Requested IPP profile '${EFFECTIVE_IPP_PROFILE}' conflicts with running IPP profile '${running_profile}'." >&2
            return 1
        fi
        EFFECTIVE_IPP_PROFILE="$running_profile"
    fi

    local expected_uri="ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"

    # Requirement 2 & 3: Never overwrite an existing CUPS queue; create queues only when unused
    if lpstat -p "$EMU_CUPS_QUEUE" >/dev/null 2>&1 || lpstat -v "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
        echo "ERROR: CUPS queue '${EMU_CUPS_QUEUE}' already exists. Refusing to overwrite existing queue." >&2
        return 1
    fi

    echo "Configuring driverless CUPS queue '${EMU_CUPS_QUEUE}' targeting ${expected_uri}..."

    # Configure driverless queue with -m everywhere
    local lpadmin_args=(-p "$EMU_CUPS_QUEUE" -v "$expected_uri" -E -m everywhere)
    if [[ "$EFFECTIVE_IPP_PROFILE" == "hp-1020w" ]]; then
        lpadmin_args+=(-o printer-error-policy=abort-job)
    fi
    if ! lpadmin "${lpadmin_args[@]}" 2>&1; then
        echo "ERROR: lpadmin failed to create queue '${EMU_CUPS_QUEUE}'." >&2
        return 1
    fi

    # Verify queue status and actual device URI
    if ! lpstat -p "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
        echo "ERROR: CUPS queue '${EMU_CUPS_QUEUE}' was not created." >&2
        return 1
    fi

    local actual_uri
    actual_uri=$(lpstat -v "$EMU_CUPS_QUEUE" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')
    if [[ "$actual_uri" != "$expected_uri" ]]; then
        echo "ERROR: Created queue device URI ('$actual_uri') does not match expected URI ('$expected_uri'). Rolling back." >&2
        lpadmin -x "$EMU_CUPS_QUEUE" 2>/dev/null || true
        return 1
    fi

    # Requirement 4: Track emulator-created queues explicitly with expected IPP URI
    cat << EOF > "$EMU_META_FILE"
QUEUE_NAME=${EMU_CUPS_QUEUE}
DEVICE_URI=${expected_uri}
EMULATOR_PORT=${EMU_PORT}
CREATED_AT=$(date -u +%FT%TZ)
EOF

    echo "SUCCESS: CUPS queue '${EMU_CUPS_QUEUE}' is ready and ownership tracked."
    lpstat -p "$EMU_CUPS_QUEUE"
    return 0
}

# Verify queue ownership using metadata, queue name and actual device URI
verify_cups_queue_ownership() {
    local target_queue="$1"
    if [[ -z "$target_queue" ]]; then
        echo "ERROR: Target queue name cannot be empty." >&2
        return 1
    fi

    if [[ ! -f "$EMU_META_FILE" ]]; then
        echo "ERROR: Ownership metadata not found (${EMU_META_FILE})." >&2
        echo "Cannot verify that CUPS queue '${target_queue}' was created by this harness." >&2
        return 1
    fi

    local meta_queue meta_uri
    meta_queue=$(grep -E "^QUEUE_NAME=" "$EMU_META_FILE" | cut -d'=' -f2- || true)
    meta_uri=$(grep -E "^DEVICE_URI=" "$EMU_META_FILE" | cut -d'=' -f2- || true)

    if [[ "$meta_queue" != "$target_queue" ]]; then
        echo "ERROR: Metadata queue name ('${meta_queue}') does not match target queue ('${target_queue}')." >&2
        return 1
    fi

    if [[ -z "$meta_uri" ]]; then
        echo "ERROR: Metadata DEVICE_URI is missing or empty in ${EMU_META_FILE}." >&2
        return 1
    fi

    local configured_uri="ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"

    # Requirement 2 & 3: Reject metadata pointing to an unrelated printer or endpoint
    if [[ "$meta_uri" != "$configured_uri" ]]; then
        echo "ERROR: Metadata device URI ('${meta_uri}') does not match configured emulator URI ('${configured_uri}'). Rejecting metadata pointing to unrelated printer or endpoint." >&2
        return 1
    fi

    # Check actual URI in CUPS
    local actual_uri
    actual_uri=$(lpstat -v "$target_queue" 2>/dev/null | sed -n 's/^device for [^:]*: *//p' | tr -d ' \t\r\n')
    if [[ -z "$actual_uri" ]]; then
        echo "ERROR: CUPS queue '${target_queue}' does not exist in CUPS lpstat." >&2
        return 1
    fi

    # Requirement 2: All three URIs must match (configured URI, metadata URI, actual CUPS URI)
    if [[ "$actual_uri" != "$configured_uri" ]]; then
        echo "ERROR: CUPS queue '${target_queue}' device URI ('${actual_uri}') does not match configured emulator URI ('${configured_uri}')." >&2
        return 1
    fi

    if [[ "$actual_uri" != "$meta_uri" ]]; then
        echo "ERROR: CUPS queue '${target_queue}' device URI ('${actual_uri}') does not match metadata URI ('${meta_uri}')." >&2
        return 1
    fi

    return 0
}

cmd_verify_queue() {
    local target_queue="${1:-$EMU_CUPS_QUEUE}"
    verify_cups_queue_ownership "$target_queue"
}

cmd_remove_cups() {
    if ! command -v lpadmin >/dev/null 2>&1; then
        return 0
    fi

    local target_queue="${1:-$EMU_CUPS_QUEUE}"
    if [[ -z "$target_queue" ]]; then
        echo "ERROR: Queue name cannot be empty." >&2
        return 1
    fi

    # Requirement 4: Never modify, enable, disable or delete a queue when ownership verification fails
    if ! verify_cups_queue_ownership "$target_queue"; then
        echo "Refusing deletion of unverified CUPS queue '${target_queue}'." >&2
        return 1
    fi

    echo "Removing verified emulator-owned CUPS queue '${target_queue}'..."
    # Requirement 5: Do not suppress lpadmin -x failures
    if ! lpadmin -x "$target_queue"; then
        echo "ERROR: Failed to delete CUPS queue '${target_queue}' via lpadmin -x." >&2
        echo "Preserving ownership metadata (${EMU_META_FILE}) for safety." >&2
        return 1
    fi

    # Requirement 7: Remove metadata only after verifying the queue no longer exists
    if lpstat -p "$target_queue" >/dev/null 2>&1 || lpstat -v "$target_queue" >/dev/null 2>&1; then
        echo "ERROR: CUPS queue '${target_queue}' still exists in CUPS after deletion attempt." >&2
        echo "Preserving ownership metadata (${EMU_META_FILE}) for safety." >&2
        return 1
    fi

    # Requirement 6 & 7: Remove metadata only after verifying successful queue removal
    rm -f "$EMU_META_FILE"
    echo "CUPS queue '${target_queue}' removed."
    return 0
}

cmd_cleanup() {
    echo "=== Cleaning up emulator resources ==="

    # Remove CUPS queue if metadata exists and points to emulator
    if [[ -f "$EMU_META_FILE" ]]; then
        cmd_remove_cups || {
            echo "Warning: Could not remove CUPS queue during cleanup." >&2
        }
    fi

    # Sync any remaining produced artifacts from emulator log before stopping daemon
    if [[ -d "$EMU_SPOOL_DIR" ]]; then
        local clean_spool
        if clean_spool=$(validate_spool_dir "$EMU_SPOOL_DIR" 2>/dev/null); then
            sync_spool_manifest "$clean_spool"
        fi
    fi

    cmd_stop || true

    # Requirement 3, 4, 5, 6, 7, 8: Validate spool path, verify ownership marker,
    # and selectively remove only verified emulator artifacts actually produced by emulator.
    # Strictly preserves unrelated files (even if matching naming patterns like 2-notes.pdf),
    # subdirectories, symlinks, and metadata.
    if [[ -d "$EMU_SPOOL_DIR" ]]; then
        local clean_spool
        if clean_spool=$(validate_spool_dir "$EMU_SPOOL_DIR"); then
            local marker="${clean_spool}/${SPOOL_MARKER_NAME}"
            local manifest="${clean_spool}/${SPOOL_MANIFEST_NAME}"
            if [[ ! -f "$marker" ]] || ! grep -q "EMULATOR_OWNED_SPOOL=true" "$marker" 2>/dev/null; then
                echo "Warning: Spool directory '${clean_spool}' does not have verified emulator ownership marker." >&2
                echo "Skipping spool file deletion for safety." >&2
            else
                sync_spool_manifest "$clean_spool"
                echo "Cleaning verified emulator spool files in ${clean_spool}..."
                local entry fname
                for entry in "$clean_spool"/* "$clean_spool"/.*; do
                    [[ -e "$entry" || -L "$entry" ]] || continue
                    fname=$(basename "$entry")
                    [[ "$fname" != "." && "$fname" != ".." ]] || continue

                    # Protect symlinks, subdirectories, marker, manifest, and .gitkeep
                    if [[ -L "$entry" ]]; then
                        echo "Notice: Preserving symlink '${fname}' in spool directory."
                        continue
                    fi
                    if [[ -d "$entry" ]]; then
                        echo "Notice: Preserving subdirectory '${fname}' in spool directory."
                        continue
                    fi
                    if [[ ! -f "$entry" ]]; then
                        echo "Notice: Preserving special file '${fname}' in spool directory."
                        continue
                    fi
                    if [[ "$fname" == "$SPOOL_MARKER_NAME" || "$fname" == "$SPOOL_MANIFEST_NAME" || "$fname" == ".gitkeep" ]]; then
                        continue
                    fi

                    # Requirement 3, 4, 5: Filename patterns alone must not authorize deletion.
                    # Delete only if it matches artifact pattern AND is tracked as actually produced by emulator.
                    if is_emulator_artifact "$fname" && is_tracked_artifact "$clean_spool" "$fname"; then
                        rm -f "$entry"
                        echo "  Deleted emulator artifact: ${fname}"
                    else
                        echo "Notice: Preserving non-emulator file '${fname}' in spool directory."
                    fi
                done

                # Clear manifest of deleted artifacts
                if [[ -f "$manifest" ]]; then
                    > "$manifest"
                fi
            fi
        else
            echo "Warning: Spool directory path failed safety validation. Skipping spool cleanup." >&2
        fi
    fi

    rm -f "$EMU_PID_FILE" "$EMU_LOG_FILE" "$EMU_FAULT_STATE_FILE" "$EMU_IPP_PAUSED_FILE"
    rm -rf "$EMU_LOCK_DIR" 2>/dev/null || true

    # Clean up SNMP resources if present
    if is_snmp_running || [[ -f "$SNMP_PID_FILE" ]] || [[ -f "$SNMP_STATE_FILE" ]]; then
        if ! cmd_stop_snmp; then
            echo "ERROR: Failed to safely stop SNMP emulator process during cleanup. Preserving metadata." >&2
            return 1
        fi
        rm -f "$SNMP_PID_FILE" "$SNMP_LOG_FILE" "$SNMP_STATE_FILE"
        rm -rf "$SNMP_LOCK_DIR" 2>/dev/null || true
    fi

    echo "Cleanup complete. Verified emulator resources removed."
}

# -----------------------------------------------------------------------------
# SNMP Emulator Functions
# -----------------------------------------------------------------------------

# Validate that target host interface is loopback
validate_loopback_host() {
    local host="$1"
    local clean
    clean=$(echo "$host" | tr '[:upper:]' '[:lower:]' | xargs)
    if [[ "$clean" == "localhost" || "$clean" == "127.0.0.1" || "$clean" == "::1" || "$clean" =~ ^127\. ]]; then
        return 0
    fi
    echo "ERROR: Safety violation. Host '$host' is not loopback. Only localhost / 127.0.0.1 permitted." >&2
    return 1
}

# Verify that PID belongs to an active snmp_responder process
verify_snmp_process() {
    local pid="$1"
    local expected_port="${2:-}"

    if [[ ! "$pid" =~ ^[0-9]+$ ]] || [[ "$pid" -le 0 ]]; then
        return 1
    fi

    if ! kill -0 "$pid" 2>/dev/null; then
        return 1
    fi

    local comm=""
    if [[ -f "/proc/${pid}/comm" ]]; then
        comm=$(cat "/proc/${pid}/comm" 2>/dev/null || true)
    else
        comm=$(ps -p "$pid" -o comm= 2>/dev/null || true)
    fi

    if [[ "$comm" != "snmp_responder" && "$comm" != "main" ]]; then
        return 1
    fi

    if [[ -f "/proc/${pid}/cmdline" ]]; then
        local cmdline
        cmdline=$(tr '\0' ' ' < "/proc/${pid}/cmdline" 2>/dev/null || true)
        if [[ ! "$cmdline" =~ snmp_responder ]]; then
            return 1
        fi
        if [[ -n "$expected_port" ]] && [[ ! "$cmdline" =~ -port[[:space:]=]+"$expected_port" ]] && [[ ! "$cmdline" =~ :"$expected_port" ]]; then
            return 1
        fi
    fi

    return 0
}

# Check if UDP port is in use
is_udp_port_in_use() {
    local port="$1"

    if command -v ss >/dev/null 2>&1; then
        if ss -uln "sport = :$port" 2>/dev/null | grep -q ":$port "; then
            return 0
        fi
    fi

    if command -v lsof >/dev/null 2>&1; then
        if lsof -iUDP:"$port" >/dev/null 2>&1; then
            return 0
        fi
    fi

    return 1
}

ensure_snmp_responder_binary() {
    local bin="${SCRIPT_DIR}/snmp_responder"
    local need_build=false
    if [[ ! -x "$bin" ]]; then
        need_build=true
    else
        local f
        for f in "${SCRIPT_DIR}"/*.go "${SCRIPT_DIR}"/profiles/*.json; do
            if [[ -f "$f" && "$f" -nt "$bin" ]]; then
                need_build=true
                break
            fi
        done
    fi
    if [[ "$need_build" == "true" ]]; then
        echo "Building snmp_responder..."
        (cd "$SCRIPT_DIR" && GOWORK=off go build -o snmp_responder .)
    fi
}

is_snmp_running() {
    if [[ -f "$SNMP_PID_FILE" ]]; then
        local pid
        pid=$(cat "$SNMP_PID_FILE" 2>/dev/null || true)
        if [[ -n "$pid" ]] && verify_snmp_process "$pid" "$SNMP_PORT"; then
            return 0
        fi
    fi
    return 1
}

get_snmp_pid() {
    if [[ -f "$SNMP_PID_FILE" ]]; then
        local pid
        pid=$(cat "$SNMP_PID_FILE" 2>/dev/null || true)
        if [[ -n "$pid" ]] && verify_snmp_process "$pid" "$SNMP_PORT"; then
            echo "$pid"
        fi
    fi
}

cmd_start_snmp() {
    validate_loopback_host "$SNMP_HOST" || return 1

    # Concurrency lock
    if ! mkdir "$SNMP_LOCK_DIR" 2>/dev/null; then
        local lock_age=0
        if [[ -d "$SNMP_LOCK_DIR" ]]; then
            local now_ts lock_ts
            now_ts=$(date +%s)
            lock_ts=$(stat -c %Y "$SNMP_LOCK_DIR" 2>/dev/null || echo "$now_ts")
            lock_age=$((now_ts - lock_ts))
        fi
        if [[ $lock_age -gt 15 ]]; then
            rm -rf "$SNMP_LOCK_DIR" 2>/dev/null || true
            mkdir "$SNMP_LOCK_DIR" 2>/dev/null || {
                echo "ERROR: Unable to acquire SNMP startup lock." >&2
                return 1
            }
        else
            echo "ERROR: Another SNMP startup operation is currently in progress." >&2
            return 1
        fi
    fi

    release_snmp_lock() {
        rm -rf "$SNMP_LOCK_DIR" 2>/dev/null || true
    }

    if is_snmp_running; then
        local pid running_snmp_profile
        pid=$(get_snmp_pid)
        if ! running_snmp_profile=$(get_canonical_snmp_profile); then
            echo "ERROR: SNMP printer emulator is running (PID: ${pid}), but canonical SNMP state profile cannot be inspected." >&2
            release_snmp_lock
            return 1
        fi
        if [[ "$SNMP_PROFILE_EXPLICIT" == "true" && "$running_snmp_profile" != "$EFFECTIVE_SNMP_PROFILE" ]]; then
            echo "ERROR: SNMP printer emulator is already running (PID: ${pid}) with profile '${running_snmp_profile}', which conflicts with requested profile '${EFFECTIVE_SNMP_PROFILE}'." >&2
            echo "Stop the running SNMP responder first before switching profiles." >&2
            release_snmp_lock
            return 1
        fi
        echo "SNMP printer emulator is already running (PID: ${pid}) on ${SNMP_HOST}:${SNMP_PORT} (profile: ${running_snmp_profile})"
        release_snmp_lock
        return 0
    fi

    # Clean stale PID file if present
    if [[ -f "$SNMP_PID_FILE" ]]; then
        local old_pid
        old_pid=$(cat "$SNMP_PID_FILE" 2>/dev/null || true)
        if [[ -n "$old_pid" ]] && ! kill -0 "$old_pid" 2>/dev/null; then
            rm -f "$SNMP_PID_FILE"
        fi
    fi

    # Check if UDP port is in use
    if is_udp_port_in_use "$SNMP_PORT"; then
        echo "ERROR: UDP port ${SNMP_PORT} is already in use by another process. Refusing startup." >&2
        release_snmp_lock
        return 1
    fi

    ensure_snmp_responder_binary

    local bin="${SCRIPT_DIR}/snmp_responder"
    if [[ ! -x "$bin" ]]; then
        echo "ERROR: snmp_responder binary not found or not executable at $bin" >&2
        release_snmp_lock
        return 1
    fi

    # Launch daemon in background
    local serve_args=(
        "serve"
        "-host" "$SNMP_HOST"
        "-port" "$SNMP_PORT"
        "-community" "$SNMP_COMMUNITY"
        "-state" "$SNMP_STATE_FILE"
        "-pid" "$SNMP_PID_FILE"
    )
    if [[ -n "$SNMP_PROFILE" ]]; then
        serve_args+=("-profile" "$SNMP_PROFILE")
    fi
    nohup "$bin" "${serve_args[@]}" \
        </dev/null >> "$SNMP_LOG_FILE" 2>&1 &
    local snmp_pid=$!

    # Wait up to 5 seconds for readiness
    local ready=false
    for _ in {1..50}; do
        if ! kill -0 "$snmp_pid" 2>/dev/null; then
            break
        fi
        if [[ -f "$SNMP_PID_FILE" ]] && is_udp_port_in_use "$SNMP_PORT"; then
            ready=true
            break
        fi
        sleep 0.1
    done

    if [[ "$ready" != "true" ]]; then
        echo "ERROR: SNMP responder started (PID: ${snmp_pid}), but failed readiness verification." >&2
        if [[ -f "$SNMP_LOG_FILE" ]]; then
            cat "$SNMP_LOG_FILE" >&2
        fi
        if kill -0 "$snmp_pid" 2>/dev/null; then
            kill "$snmp_pid" 2>/dev/null || true
        fi
        rm -f "$SNMP_PID_FILE"
        release_snmp_lock
        return 1
    fi

    local actual_snmp_profile
    actual_snmp_profile=$(get_canonical_snmp_profile 2>/dev/null || echo "$EFFECTIVE_SNMP_PROFILE")

    echo "SNMP printer emulator started (PID: ${snmp_pid})"
    echo "  SNMP Profile: ${actual_snmp_profile}"
    echo "  Endpoint:     ${SNMP_HOST}:${SNMP_PORT} (UDP)"
    echo "  Community:    ${SNMP_COMMUNITY}"
    echo "  State File:   ${SNMP_STATE_FILE}"
    echo "  Log File:     ${SNMP_LOG_FILE}"

    release_snmp_lock
    return 0
}

cmd_stop_snmp() {
    if [[ ! -f "$SNMP_PID_FILE" ]]; then
        echo "SNMP printer emulator is not running (no PID file)."
        return 0
    fi

    local pid
    pid=$(cat "$SNMP_PID_FILE" 2>/dev/null || true)

    if [[ -z "$pid" ]] || [[ ! "$pid" =~ ^[0-9]+$ ]]; then
        echo "Warning: PID file contains malformed PID '${pid}'. Removing invalid PID file."
        rm -f "$SNMP_PID_FILE"
        return 0
    fi

    if ! kill -0 "$pid" 2>/dev/null; then
        echo "Notice: Stale PID file (${pid}). Process is already terminated."
        rm -f "$SNMP_PID_FILE"
        return 0
    fi

    if ! verify_snmp_process "$pid" "$SNMP_PORT"; then
        echo "ERROR: PID ${pid} does not match running snmp_responder on port ${SNMP_PORT}." >&2
        echo "Refusing to signal unrelated process." >&2
        return 1
    fi

    echo "Stopping SNMP printer emulator (PID: ${pid})..."
    kill "$pid" 2>/dev/null || true

    local terminated=false
    for _ in {1..30}; do
        if ! kill -0 "$pid" 2>/dev/null; then
            terminated=true
            break
        fi
        sleep 0.1
    done

    if [[ "$terminated" != "true" ]]; then
        if verify_snmp_process "$pid" "$SNMP_PORT"; then
            echo "Process did not terminate gracefully after timeout; terminating PID ${pid}..."
            kill -9 "$pid" 2>/dev/null || true
        else
            echo "Warning: PID ${pid} changed before forced termination; aborted kill." >&2
        fi
    fi

    rm -f "$SNMP_PID_FILE"
    echo "SNMP printer emulator stopped."
    return 0
}

cmd_status_snmp() {
    if is_snmp_running; then
        local pid display_snmp_profile
        pid=$(get_snmp_pid)
        display_snmp_profile=$(get_canonical_snmp_profile 2>/dev/null || echo "unknown")
        echo "SNMP Status: RUNNING (PID: ${pid})"
        echo "  SNMP Profile: ${display_snmp_profile}"
        echo "  Endpoint:     ${SNMP_HOST}:${SNMP_PORT} (UDP)"
        echo "  Community:    ${SNMP_COMMUNITY}"
        echo "  State File:   ${SNMP_STATE_FILE}"
        echo "  Log File:     ${SNMP_LOG_FILE}"
        ensure_snmp_responder_binary
        local bin="${SCRIPT_DIR}/snmp_responder"
        if [[ -x "$bin" ]]; then
            echo ""
            if ! cmd_snmp_get; then
                return 1
            fi
        fi
        return 0
    else
        echo "SNMP Status: STOPPED"
        return 1
    fi
}

cmd_cleanup_snmp() {
    if ! cmd_stop_snmp; then
        echo "ERROR: Failed to safely stop SNMP emulator process. Refusing to remove PID or state metadata for safety." >&2
        return 1
    fi
    rm -f "$SNMP_PID_FILE" "$SNMP_LOG_FILE" "$SNMP_STATE_FILE"
    rm -rf "$SNMP_LOCK_DIR" 2>/dev/null || true
    echo "SNMP cleanup complete. Verified emulator resources removed."
    return 0
}

cmd_snmp_set() {
    ensure_snmp_responder_binary
    local args=(-state "$SNMP_STATE_FILE")
    if [[ -n "$SNMP_PROFILE" ]]; then
        args+=(-profile "$SNMP_PROFILE")
    fi
    "${SCRIPT_DIR}/snmp_responder" set "${args[@]}" "$@"
}

cmd_snmp_get() {
    ensure_snmp_responder_binary
    local args=(-state "$SNMP_STATE_FILE")
    if [[ -n "$SNMP_PROFILE" ]]; then
        args+=(-profile "$SNMP_PROFILE")
    fi
    "${SCRIPT_DIR}/snmp_responder" get "${args[@]}" "$@"
}

cmd_snmp_reset() {
    ensure_snmp_responder_binary
    local args=(-state "$SNMP_STATE_FILE")
    if [[ -n "$SNMP_PROFILE" ]]; then
        args+=(-profile "$SNMP_PROFILE")
    fi
    "${SCRIPT_DIR}/snmp_responder" reset "${args[@]}" "$@"
}

# -----------------------------------------------------------------------------
# Coordinated Fault Controller Functions (E2A: Probe-Free, Capability-Bounded)
# -----------------------------------------------------------------------------

# Live IPP query for printer-state, printer-state-reasons, and printer-is-accepting-jobs
# Exit codes: 0=parsed, 1=communication loss/timeout/unreachable, 2=required tool missing, 3=command/config/parse error
query_ipp_live_state() {
    local host="${1:-$EMU_HOST}"
    local port="${2:-$EMU_PORT}"
    local test_file="${EMU_IPP_ATTRS_TEST_FILE:-get-printer-attributes.test}"
    if ! command -v ipptool >/dev/null 2>&1 || ! command -v timeout >/dev/null 2>&1; then
        return 2
    fi
    local attrs_out rc=0
    attrs_out=$(timeout 2 ipptool -T 2 -tv "ipp://${host}:${port}/ipp/print" "$test_file" 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
        if [[ $rc -eq 124 ]] || [[ "$attrs_out" =~ Unable[[:space:]]+to[[:space:]]+connect ]] || [[ "$attrs_out" =~ Connection[[:space:]]+(refused|timed[[:space:]]+out) ]] || [[ "$attrs_out" =~ timed[[:space:]]+out ]] || [[ "$attrs_out" =~ Host[[:space:]]+is[[:space:]]+down ]] || [[ "$attrs_out" =~ No[[:space:]]+route[[:space:]]+to[[:space:]]+host ]]; then
            return 1
        fi
        echo "ERROR: ipptool inspection failed (rc=${rc}): ${attrs_out}" >&2
        return 3
    fi
    local cur_state cur_reasons cur_accepting
    cur_state=$(echo "$attrs_out" | awk '/printer-state \(enum\)/ {print $NF; exit}')
    cur_reasons=$(echo "$attrs_out" | grep "printer-state-reasons" | sed -E 's/.*=[[:space:]]*//' | tr -d ' ' | head -n 1 || true)
    cur_accepting=$(echo "$attrs_out" | awk '/printer-is-accepting-jobs \(boolean\)/ {print $NF; exit}')
    if [[ -z "$cur_state" || -z "$cur_reasons" ]]; then
        echo "ERROR: ipptool response missing required printer-state or printer-state-reasons." >&2
        return 3
    fi
    echo "${cur_state}|${cur_reasons}|${cur_accepting:-missing}"
    return 0
}

set_ipp_media_level() {
    local mode="$1" # empty | full
    local host="${2:-$EMU_HOST}"
    local port="${3:-$EMU_PORT}"
    python3 "${SCRIPT_DIR}/fault_control.py" media "$host" "$port" "$mode"
}

wait_for_ipp_reasons() {
    local expected_mode="$1" # healthy | paper-empty | printing | active-reason:<kw>
    local host="${2:-$EMU_HOST}"
    local port="${3:-$EMU_PORT}"
    local info="" cur_state="" cur_reasons=""
    for _ in {1..25}; do
        local rc=0
        info=$(query_ipp_live_state "$host" "$port") || rc=$?
        if [[ $rc -eq 0 ]]; then
            IFS='|' read -r cur_state cur_reasons _ <<< "$info"
            case "$expected_mode" in
                healthy)
                    if [[ "$cur_reasons" == "none" ]] && [[ "$cur_state" == "idle" || "$cur_state" == "3" || "$cur_state" == "processing" || "$cur_state" == "4" ]]; then
                        return 0
                    fi
                    ;;
                printing)
                    if [[ "$cur_state" == "processing" || "$cur_state" == "4" ]]; then
                        return 0
                    fi
                    ;;
                paper-empty)
                    if [[ "$cur_reasons" =~ media-empty ]]; then
                        return 0
                    fi
                    ;;
                active-reason:*)
                    local kw="${expected_mode#active-reason:}"
                    if [[ "$cur_reasons" =~ $kw ]]; then
                        return 0
                    fi
                    ;;
            esac
        elif [[ $rc -eq 2 || $rc -eq 3 ]]; then
            return "$rc"
        fi
        sleep 0.1
    done
    echo "ERROR: Live IPP observation mismatch for '${expected_mode}' (observed state='${cur_state:-unreachable}', reasons='${cur_reasons:-unknown}')." >&2
    return 1
}

is_active_processor_job() {
    if ! is_running; then
        return 1
    fi
    local ipp_pid
    ipp_pid=$(get_pid)
    if [[ -z "$ipp_pid" ]]; then
        return 1
    fi
    if [[ -n "${EMU_JOB_ACTIVE_FILE:-}" ]] && [[ -f "$EMU_JOB_ACTIVE_FILE" ]]; then
        local marker_state marker_pid marker_job
        marker_state=$(sed -n 's/^STATE=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
        marker_pid=$(sed -n 's/^PID=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
        marker_job=$(sed -n 's/^JOB_NAME=//p' "$EMU_JOB_ACTIVE_FILE" | head -n 1)
        if [[ "$marker_state" == "processing" ]] && [[ -n "$marker_pid" ]] && [[ -n "$marker_job" && "$marker_job" != "unknown" ]] && kill -0 "$marker_pid" 2>/dev/null; then
            local marker_ppid pid_cmdline pid_comm
            marker_ppid=$(ps -o ppid= -p "$marker_pid" 2>/dev/null | tr -d ' ' || true)
            pid_cmdline=$(tr '\0' ' ' < "/proc/${marker_pid}/cmdline" 2>/dev/null || true)
            pid_comm=$(cat "/proc/${marker_pid}/comm" 2>/dev/null || ps -p "$marker_pid" -o comm= 2>/dev/null || true)
            if [[ "$marker_ppid" == "$ipp_pid" ]] && { [[ "$pid_cmdline" =~ processor\.sh ]] || [[ "$pid_comm" =~ processor ]]; }; then
                return 0
            fi
        fi
    fi
    return 1
}

read_fault_control_state() {
    python3 "${SCRIPT_DIR}/fault_control.py" read "$EMU_FAULT_STATE_FILE"
}

write_fault_control_state() {
    local scenario="$1" target="$2" ipp_scen="$3" snmp_scen="$4" ipp_reasons="$5" ipp_offline="$6"
    python3 "${SCRIPT_DIR}/fault_control.py" write "$EMU_FAULT_STATE_FILE" "$scenario" "$target" "$ipp_scen" "$snmp_scen" "$ipp_reasons" "$ipp_offline"
}

# Live UDP SNMP query for .1.3.6.1.2.1.25.3.5.1.1.1 (hrPrinterStatus) and .1.3.6.1.2.1.25.3.5.1.2.1 (hrPrinterDetectedErrorState)
# Exit codes: 0=parsed, 1=observed UDP timeout, 2=snmpget missing, 3=command/config/parse error
query_snmp_live_state() {
    if ! command -v snmpget >/dev/null 2>&1; then
        return 2
    fi
    local raw rc=0
    raw=$(snmpget -On -Oe -Ox -v2c -c "$SNMP_COMMUNITY" -r 1 -t 1 "${SNMP_HOST}:${SNMP_PORT}" \
        1.3.6.1.2.1.25.3.5.1.1.1 1.3.6.1.2.1.25.3.5.1.2.1 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
        if [[ "$raw" =~ Timeout:[[:space:]]*No[[:space:]]+Response ]] || [[ "$raw" =~ No[[:space:]]+Response[[:space:]]+from ]]; then
            return 1
        fi
        echo "ERROR: snmpget inspection failed (rc=${rc}): ${raw}" >&2
        return 3
    fi
    python3 - "$raw" << 'PY'
import re, sys
raw = sys.argv[1]
lines = [ln.strip() for ln in raw.splitlines() if ln.strip()]
if len(lines) < 2:
    sys.exit(3)

STATUS_OID = ".1.3.6.1.2.1.25.3.5.1.1.1"
ERROR_OID = ".1.3.6.1.2.1.25.3.5.1.2.1"

st_val = "missing"
err_present = "false"
b0, b1 = 0, 0
seen_st = False
seen_err = False

for line in lines:
    oid, sep, rhs = line.partition(" = ")
    if not sep:
        continue
    oid = oid.strip()
    rhs = rhs.strip()
    if oid == STATUS_OID:
        seen_st = True
        if "No Such" in rhs or "Wrong Type" in rhs or rhs == "NULL":
            st_val = "missing"
        else:
            m_st = re.fullmatch(r'INTEGER:\s*(\d+)', rhs)
            if not m_st:
                sys.exit(3)
            st_val = m_st.group(1)
    elif oid == ERROR_OID:
        seen_err = True
        if "No Such" in rhs or "Wrong Type" in rhs or rhs == "NULL":
            err_present = "false"
        elif rhs in ('""', 'Hex-STRING:', 'STRING: ""', 'STRING:'):
            err_present = "false"
        elif rhs.startswith("Hex-STRING:"):
            hx = rhs.split("Hex-STRING:", 1)[1].strip().split()
            if not hx:
                err_present = "false"
            else:
                try:
                    b0 = int(hx[0], 16)
                    b1 = int(hx[1], 16) if len(hx) >= 2 else 0
                except ValueError:
                    sys.exit(3)
                if not (0 <= b0 <= 255 and 0 <= b1 <= 255):
                    sys.exit(3)
                err_present = "true"
        else:
            sys.exit(3)

if not (seen_st and seen_err):
    sys.exit(3)

flags = []
bit_names0 = [(0x80,"lowPaper"),(0x40,"noPaper"),(0x20,"lowToner"),(0x10,"noToner"),(0x08,"doorOpen"),(0x04,"jammed"),(0x02,"offline"),(0x01,"serviceRequested")]
bit_names1 = [(0x80,"inputTrayMissing"),(0x40,"outputTrayMissing"),(0x20,"markerSupplyMissing"),(0x10,"outputNearFull"),(0x08,"outputFull"),(0x04,"inputTrayEmpty"),(0x02,"overduePreventMaint")]
for mask, name in bit_names0:
    if b0 & mask: flags.append(name)
for mask, name in bit_names1:
    if b1 & mask: flags.append(name)
print(f"{st_val}|{err_present}|{b0}|{b1}|{','.join(flags)}")
PY
    local py_rc=$?
    if [[ $py_rc -ne 0 ]]; then
        return 3
    fi
    return 0
}

cmd_fault_set() {
    local scenario=""
    local target="both"
    local opt_ipp=""
    local opt_snmp=""
    local opt_counter=""
    local opt_toner=""
    local opt_drum=""

    while [[ $# -gt 0 ]]; do
        case "$1" in
            --target) target="$2"; shift 2 ;;
            --ipp) opt_ipp="$2"; shift 2 ;;
            --snmp) opt_snmp="$2"; shift 2 ;;
            --counter) opt_counter="$2"; shift 2 ;;
            --toner) opt_toner="$2"; shift 2 ;;
            --drum) opt_drum="$2"; shift 2 ;;
            --fault-state) EMU_FAULT_STATE_FILE="$2"; shift 2 ;;
            *)
                if [[ -z "$scenario" ]]; then
                    scenario="$1"; shift
                else
                    echo "Unexpected argument for fault set: $1" >&2
                    return 1
                fi
                ;;
        esac
    done

    if [[ -z "$scenario" && -z "$opt_ipp" && -z "$opt_snmp" && -z "$opt_counter" && -z "$opt_toner" && -z "$opt_drum" ]]; then
        echo "ERROR: Missing scenario name for fault set." >&2
        echo "Valid scenarios: healthy, printing, paper-empty, paper-jam, cover-open, stopped, offline, recovery, clear" >&2
        return 1
    fi

    if [[ -n "$scenario" ]]; then
        case "$scenario" in
            healthy|printing|paper-empty|paper-jam|cover-open|stopped|offline|recovery|clear) ;;
            *)
                echo "ERROR: Unknown fault scenario '${scenario}'." >&2
                echo "Valid scenarios: healthy, printing, paper-empty, paper-jam, cover-open, stopped, offline, recovery, clear" >&2
                return 1
                ;;
        esac
    fi

    case "$target" in
        both|ipp|snmp) ;;
        *)
            echo "ERROR: Invalid target '${target}'. Must be 'both', 'ipp', or 'snmp'." >&2
            return 1
            ;;
    esac

    # Reject target/override combinations that request mutation of an excluded subsystem
    if [[ "$target" == "snmp" && -n "$opt_ipp" ]]; then
        echo "ERROR: '--ipp' cannot be used with '--target snmp' (SNMP-only target excludes IPP mutations)." >&2
        return 1
    fi
    if [[ "$target" == "ipp" ]] && [[ -n "$opt_snmp" || -n "$opt_counter" || -n "$opt_toner" || -n "$opt_drum" ]]; then
        echo "ERROR: SNMP overrides (--snmp, --counter, --toner, --drum) cannot be used with '--target ipp'." >&2
        return 1
    fi

    # Serialize complete read-modify-write + subsystem mutation + postcondition verification
    local fault_lock_dir
    fault_lock_dir=$(dirname "$EMU_FAULT_STATE_FILE")
    mkdir -p "$fault_lock_dir"
    local _fault_lock_fd
    exec {_fault_lock_fd}>"${EMU_FAULT_STATE_FILE}.lock"
    if ! flock -x "$_fault_lock_fd"; then
        eval "exec ${_fault_lock_fd}>&-"
        echo "ERROR: Failed to acquire fault controller lock." >&2
        return 1
    fi
    local rc=0
    _cmd_fault_set_locked || rc=$?
    eval "exec ${_fault_lock_fd}>&-"
    return $rc
}

_cmd_fault_set_locked() {

    # Authoritative running profile checks before any mutations
    if is_running; then
        local active_ipp_profile
        if ! active_ipp_profile=$(resolve_running_ipp_profile); then
            return 1
        fi
        if [[ "$IPP_PROFILE_EXPLICIT" == "true" && "$EFFECTIVE_IPP_PROFILE" != "$active_ipp_profile" ]]; then
            echo "ERROR: Requested IPP profile '${EFFECTIVE_IPP_PROFILE}' conflicts with running IPP profile '${active_ipp_profile}'." >&2
            return 1
        fi
    fi

    if [[ "$target" == "both" || "$target" == "snmp" ]] && is_snmp_running; then
        local running_snmp_profile
        if ! running_snmp_profile=$(get_canonical_snmp_profile); then
            echo "ERROR: SNMP responder is running, but canonical SNMP state profile cannot be inspected." >&2
            return 1
        fi
        if [[ "$SNMP_PROFILE_EXPLICIT" == "true" && "$EFFECTIVE_SNMP_PROFILE" != "$running_snmp_profile" ]]; then
            echo "ERROR: Requested SNMP profile '${EFFECTIVE_SNMP_PROFILE}' conflicts with running SNMP profile '${running_snmp_profile}'." >&2
            return 1
        fi
    fi

    # Read prior control state (strict validation if file exists)
    local prev_scen="healthy" prev_ipp="healthy" prev_snmp="healthy" prev_ipp_reasons="[]" prev_ipp_off="false"
    if [[ -f "$EMU_FAULT_STATE_FILE" ]]; then
        local parsed_state
        if ! parsed_state=$(read_fault_control_state); then
            echo "ERROR: Existing fault control state '${EMU_FAULT_STATE_FILE}' is corrupt or invalid." >&2
            return 1
        fi
        IFS='|' read -r prev_scen _ prev_ipp prev_snmp prev_ipp_reasons prev_ipp_off _ <<< "$parsed_state"
    fi

    if [[ -z "$scenario" ]]; then
        scenario="$prev_scen"
    fi

    local ipp_scen="$prev_ipp"
    local snmp_scen="$prev_snmp"
    if [[ -n "$opt_ipp" ]]; then
        ipp_scen="$opt_ipp"
    elif [[ "$target" == "both" || "$target" == "ipp" ]]; then
        ipp_scen="$scenario"
    fi
    if [[ -n "$opt_snmp" ]]; then
        snmp_scen="$opt_snmp"
    elif [[ "$target" == "both" || "$target" == "snmp" ]]; then
        snmp_scen="$scenario"
    fi

    local ipp_reasons='[]' ipp_offline=false
    case "$ipp_scen" in
        healthy|recovery|clear) ipp_scen="healthy"; ipp_reasons='[]'; ipp_offline=false ;;
        printing)               ipp_reasons='[]'; ipp_offline=false ;;
        paper-empty)            ipp_reasons='["media-empty"]'; ipp_offline=false ;;
        paper-jam)              ipp_reasons='["media-jam"]'; ipp_offline=false ;;
        cover-open)             ipp_reasons='["cover-open"]'; ipp_offline=false ;;
        stopped)                ipp_reasons='["paused"]'; ipp_offline=false ;;
        offline)                ipp_offline=true; ipp_scen="$prev_ipp"; ipp_reasons="$prev_ipp_reasons" ;;
        *)
            echo "ERROR: Unknown IPP scenario '${ipp_scen}'." >&2
            return 1
            ;;
    esac

    local resolved_snmp_profile cur_hp_paper=""
    resolved_snmp_profile=$(get_canonical_snmp_profile 2>/dev/null || echo "$EFFECTIVE_SNMP_PROFILE")
    if [[ "$resolved_snmp_profile" == "hp-1020w" ]] && [[ -f "$SNMP_STATE_FILE" ]]; then
        cur_hp_paper=$(cmd_snmp_get -json 2>/dev/null | python3 -c '
import json, sys
d = json.load(sys.stdin)
if d.get("profile") == "hp-1020w":
    for e in d.get("entries", []):
        if e.get("oid") == "1.3.6.1.2.1.43.8.2.1.10.1.1" and not e.get("omitted"):
            print(e.get("value"))
            break
' 2>/dev/null || true)
    fi

    local snmp_args=()
    case "$snmp_scen" in
        healthy|recovery|clear)
            snmp_scen="healthy"
            snmp_args=(-status idle -clear-all-errors -cover-status 4 -offline false)
            if [[ "$resolved_snmp_profile" == "hp-1020w" && "$cur_hp_paper" =~ ^[0-9]+$ && "$cur_hp_paper" -gt 0 ]]; then
                snmp_args+=(-device-status 2)
            fi
            ;;
        printing)               snmp_args=(-status printing -clear-all-errors -cover-status 4 -offline false) ;;
        paper-empty)            snmp_args=(-status other -clear-all-errors -set-error no_paper -cover-status 4 -offline false) ;;
        paper-jam)              snmp_args=(-status other -clear-all-errors -set-error paper_jam -cover-status 4 -offline false) ;;
        cover-open)             snmp_args=(-status other -clear-all-errors -set-error cover_open -cover-status 3 -offline false) ;;
        stopped)                snmp_args=(-status other -offline false) ;;
        offline)                snmp_args=(-offline true) ;;
        *)
            echo "ERROR: Unknown SNMP scenario '${snmp_scen}'." >&2
            return 1
            ;;
    esac

    local active_in_processor=false
    if is_active_processor_job; then
        active_in_processor=true
    fi

    local has_owned_cups=false
    if [[ -n "$EMU_CUPS_QUEUE" ]] && lpstat -p "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
        if verify_cups_queue_ownership "$EMU_CUPS_QUEUE" >/dev/null 2>&1; then
            has_owned_cups=true
        fi
    fi

    # Verify required tools before any mutation
    if ! command -v python3 >/dev/null 2>&1; then
        echo "ERROR: Required tool 'python3' not found in PATH." >&2
        return 2
    fi
    if [[ "$target" == "both" || "$target" == "snmp" ]]; then
        if ! command -v snmpget >/dev/null 2>&1; then
            echo "ERROR: Required tool 'snmpget' not found in PATH for SNMP verification." >&2
            return 2
        fi
    fi
    if [[ "$target" == "both" || "$target" == "ipp" || -n "$opt_ipp" ]]; then
        if ! command -v ipptool >/dev/null 2>&1 || ! command -v timeout >/dev/null 2>&1; then
            echo "ERROR: Required tools 'ipptool' and 'timeout' must be in PATH for IPP verification." >&2
            return 2
        fi
    fi

    # Reject clearing to healthy when canonical HP paper inventory is explicitly 0 (requires explicit paper loading)
    if [[ "$snmp_scen" == "healthy" ]] && [[ "$target" == "both" || "$target" == "snmp" ]] && [[ -f "$SNMP_STATE_FILE" ]]; then
        if [[ "$cur_hp_paper" == "0" ]]; then
            echo "ERROR: Cannot clear fault to healthy while canonical HP paper inventory is 0 (load paper explicitly with 'snmp-set -paper-level <1..150>')." >&2
            return 1
        fi
    fi

    # Enforce native IPP & SNMP preconditions BEFORE any state/SNMP/CUPS mutation
    if [[ "$target" == "both" || "$target" == "snmp" ]]; then
        if ! is_snmp_running; then
            echo "ERROR: SNMP responder is not running; cannot apply live SNMP fault '${snmp_scen}'." >&2
            return 1
        fi
    fi
    if [[ "$target" == "both" || "$target" == "ipp" || -n "$opt_ipp" ]]; then
        if ! is_running; then
            echo "ERROR: IPP emulator is not running. Cannot apply IPP fault '${ipp_scen}'." >&2
            return 1
        fi
        if [[ "$ipp_offline" != "true" ]] && [[ "$ipp_scen" == "paper-jam" || "$ipp_scen" == "cover-open" || "$ipp_scen" == "printing" ]]; then
            if [[ "$active_in_processor" != "true" ]]; then
                echo "ERROR: IPP scenario '${ipp_scen}' is unsupported in idle context (no active genuine job in processor.sh)." >&2
                echo "Native ippeveprinter cannot represent '${ipp_scen}' without an active job or artificial print job." >&2
                echo "Use '--target snmp' for SNMP-only simulation, or inject during an active genuine job." >&2
                return 1
            fi
        fi
        if [[ "$ipp_offline" != "true" ]] && [[ "$ipp_scen" == "stopped" ]] && [[ "$active_in_processor" != "true" ]] && [[ "$has_owned_cups" != "true" ]]; then
            echo "ERROR: IPP scenario 'stopped' is unsupported in idle standalone IPP without an owned CUPS queue." >&2
            echo "Standalone ippeveprinter cannot enter native state 5 (stopped) when idle; use '--target snmp' or set up an owned CUPS queue." >&2
            return 1
        fi
        if [[ "$ipp_scen" == "healthy" ]] && [[ "$active_in_processor" == "true" ]]; then
            local live_ipp_chk=""
            live_ipp_chk=$(query_ipp_live_state "$EMU_HOST" "$EMU_PORT" 2>/dev/null || true)
            if [[ "$prev_ipp" == "paper-empty" || "$prev_ipp_reasons" =~ media-empty || "$live_ipp_chk" =~ media-empty ]]; then
                echo "ERROR: Active paper-empty recovery during an active genuine job is unsupported without restarting or completing the job." >&2
                return 1
            fi
        fi
    fi

    # Apply IPP subsystem mutations (no artificial print jobs, no engine restarts)
    if [[ "$target" == "both" || "$target" == "ipp" ]]; then
        local pid
        pid=$(get_pid)

        local _commit_lock_fd
        exec {_commit_lock_fd}>"${EMU_FAULT_STATE_FILE}.commit.lock"
        if ! flock -x "$_commit_lock_fd"; then
            eval "exec ${_commit_lock_fd}>&-"
            echo "ERROR: Failed to acquire execution commit lock." >&2
            return 1
        fi
        if ! write_fault_control_state "$scenario" "$target" "$ipp_scen" "$snmp_scen" "$ipp_reasons" "$ipp_offline"; then
            eval "exec ${_commit_lock_fd}>&-"
            echo "ERROR: Failed to persist fault control state '${EMU_FAULT_STATE_FILE}'." >&2
            return 1
        fi
        eval "exec ${_commit_lock_fd}>&-"

        if [[ "$ipp_offline" == "true" ]]; then
            if ! is_process_paused "$pid"; then
                if ! kill -STOP "$pid"; then
                    echo "ERROR: Failed to pause IPP process PID ${pid} via SIGSTOP." >&2
                    return 1
                fi
                echo "$pid" > "$EMU_IPP_PAUSED_FILE"
            fi
            local ipp_off_rc=0
            query_ipp_live_state "$EMU_HOST" "$EMU_PORT" >/dev/null 2>&1 || ipp_off_rc=$?
            if [[ $ipp_off_rc -eq 0 ]]; then
                echo "ERROR: IPP endpoint still responded after SIGSTOP on PID ${pid}." >&2
                return 1
            elif [[ $ipp_off_rc -ne 1 ]]; then
                echo "ERROR: IPP offline postcondition failed (expected communication timeout/loss rc=1, got rc=${ipp_off_rc})." >&2
                return 1
            fi
        else
            if is_process_paused "$pid" || [[ -f "$EMU_IPP_PAUSED_FILE" ]]; then
                if ! kill -CONT "$pid"; then
                    echo "ERROR: Failed to resume IPP process PID ${pid} via SIGCONT." >&2
                    return 1
                fi
                rm -f "$EMU_IPP_PAUSED_FILE"
            fi

            if [[ "$ipp_scen" == "paper-empty" ]]; then
                if ! set_ipp_media_level "empty" "$EMU_HOST" "$EMU_PORT" || ! wait_for_ipp_reasons "paper-empty" "$EMU_HOST" "$EMU_PORT"; then
                    echo "ERROR: Native IPP media depletion failed or was not observed." >&2
                    return 1
                fi
            elif [[ "$ipp_scen" == "healthy" ]]; then
                if ! set_ipp_media_level "full" "$EMU_HOST" "$EMU_PORT"; then
                    echo "ERROR: Failed to replenish native IPP media via /media." >&2
                    return 1
                fi
                if [[ "$has_owned_cups" == "true" ]]; then
                    local queue_obs
                    queue_obs=$(lpstat -p "$EMU_CUPS_QUEUE" 2>&1 | head -n 1 || true)
                    echo "Notice: Owned CUPS queue '${EMU_CUPS_QUEUE}' left unchanged (${queue_obs}; queue re-enablement is an explicit operation)." >&2
                fi
                if ! wait_for_ipp_reasons "healthy" "$EMU_HOST" "$EMU_PORT"; then
                    echo "ERROR: Native IPP recovery incomplete without engine restart (unrecoverable active-job reason remains in ippeveprinter)." >&2
                    return 1
                fi
            elif [[ "$ipp_scen" == "printing" ]]; then
                if ! wait_for_ipp_reasons "printing" "$EMU_HOST" "$EMU_PORT"; then
                    echo "ERROR: Native IPP did not observe processing(4) state." >&2
                    return 1
                fi
            elif [[ "$active_in_processor" == "true" ]]; then
                case "$ipp_scen" in
                    paper-jam)  wait_for_ipp_reasons "active-reason:media-jam" "$EMU_HOST" "$EMU_PORT" || return 1 ;;
                    cover-open) wait_for_ipp_reasons "active-reason:cover-open" "$EMU_HOST" "$EMU_PORT" || return 1 ;;
                    stopped)    wait_for_ipp_reasons "active-reason:paused" "$EMU_HOST" "$EMU_PORT" || return 1 ;;
                esac
            fi

            if [[ "$ipp_scen" == "stopped" ]] && [[ "$has_owned_cups" == "true" ]]; then
                if ! cupsdisable "$EMU_CUPS_QUEUE"; then
                    echo "ERROR: Failed to disable owned CUPS queue '${EMU_CUPS_QUEUE}'." >&2
                    return 1
                fi
                if ! lpstat -p "$EMU_CUPS_QUEUE" 2>/dev/null | grep -qi "disabled"; then
                    echo "ERROR: CUPS queue '${EMU_CUPS_QUEUE}' did not transition to disabled state." >&2
                    return 1
                fi
            fi
        fi
    else
        local _commit_lock_fd
        exec {_commit_lock_fd}>"${EMU_FAULT_STATE_FILE}.commit.lock"
        if ! flock -x "$_commit_lock_fd"; then
            eval "exec ${_commit_lock_fd}>&-"
            echo "ERROR: Failed to acquire execution commit lock." >&2
            return 1
        fi
        if ! write_fault_control_state "$scenario" "$target" "$ipp_scen" "$snmp_scen" "$prev_ipp_reasons" "$prev_ipp_off"; then
            eval "exec ${_commit_lock_fd}>&-"
            echo "ERROR: Failed to persist fault control state '${EMU_FAULT_STATE_FILE}'." >&2
            return 1
        fi
        eval "exec ${_commit_lock_fd}>&-"
    fi

    # Apply SNMP subsystem mutations and verify complete postconditions
    if [[ "$target" == "both" || "$target" == "snmp" ]]; then
        if [[ -n "$opt_counter" ]]; then snmp_args+=(-counter "$opt_counter"); fi
        if [[ -n "$opt_toner" ]]; then snmp_args+=(-toner-level "$opt_toner" -toner-max 100); fi
        if [[ -n "$opt_drum" ]]; then snmp_args+=(-drum-level "$opt_drum" -drum-max 100); fi

        if ! cmd_snmp_set "${snmp_args[@]}"; then
            echo "ERROR: Failed to update SNMP emulator state." >&2
            return 1
        fi

        if [[ "$snmp_scen" == "offline" ]]; then
            local off_rc=0
            query_snmp_live_state >/dev/null 2>&1 || off_rc=$?
            if [[ $off_rc -ne 1 ]]; then
                echo "ERROR: SNMP offline postcondition failed (expected UDP timeout rc=1, got rc=${off_rc})." >&2
                return 1
            fi
        else
            local live_snmp="" live_rc=0
            live_snmp=$(query_snmp_live_state) || live_rc=$?
            if [[ $live_rc -ne 0 ]]; then
                echo "ERROR: SNMP responder failed live UDP postcondition query (rc=${live_rc})." >&2
                return 1
            fi
            local st_v err_p b0 b1 snmp_f
            IFS='|' read -r st_v err_p b0 b1 snmp_f <<< "$live_snmp"
            if [[ "$err_p" != "true" || "$st_v" == "missing" ]]; then
                echo "ERROR: SNMP postcondition missing hrPrinterStatus (${st_v}) or error-state (${err_p})." >&2
                return 1
            fi
            case "$snmp_scen" in
                healthy)
                    if [[ "$st_v" != "3" || $((b0 | b1)) -ne 0 ]]; then
                        echo "ERROR: SNMP healthy postcondition failed (status=${st_v}, bytes=${b0}:${b1})." >&2
                        return 1
                    fi
                    if [[ "$resolved_snmp_profile" == "hp-1020w" && "$cur_hp_paper" =~ ^[0-9]+$ && "$cur_hp_paper" -gt 0 ]]; then
                        local dev_st
                        dev_st=$(snmpget -On -Oe -Oqv -v2c -c "$SNMP_COMMUNITY" -r 1 -t 2 "${SNMP_HOST}:${SNMP_PORT}" 1.3.6.1.2.1.25.3.2.1.5.1 2>/dev/null | tr -d '[:space:]' || true)
                        if [[ "$dev_st" != "2" ]]; then
                            echo "ERROR: HP SNMP healthy postcondition failed (hrDeviceStatus=${dev_st}, expected 2)." >&2
                            return 1
                        fi
                    fi
                    ;;
                printing)
                    if [[ "$st_v" != "4" ]]; then
                        echo "ERROR: SNMP printing postcondition failed (expected status=4, got ${st_v})." >&2
                        return 1
                    fi
                    ;;
                paper-empty)
                    if [[ "$st_v" != "1" || "$snmp_f" != *"noPaper"* ]]; then
                        echo "ERROR: SNMP paper-empty postcondition failed (status=${st_v}, flags=${snmp_f})." >&2
                        return 1
                    fi
                    ;;
                paper-jam)
                    if [[ "$st_v" != "1" || "$snmp_f" != *"jammed"* ]]; then
                        echo "ERROR: SNMP paper-jam postcondition failed (status=${st_v}, flags=${snmp_f})." >&2
                        return 1
                    fi
                    ;;
                cover-open)
                    if [[ "$st_v" != "1" || "$snmp_f" != *"doorOpen"* ]]; then
                        echo "ERROR: SNMP cover-open postcondition failed (status=${st_v}, flags=${snmp_f})." >&2
                        return 1
                    fi
                    ;;
                stopped)
                    if [[ "$st_v" != "1" ]]; then
                        echo "ERROR: SNMP stopped postcondition failed (expected status=1, got ${st_v})." >&2
                        return 1
                    fi
                    ;;
            esac
        fi
    fi

    echo "Coordinated Fault Injected:"
    echo "  Scenario:      ${scenario}"
    echo "  Target:        ${target}"
    echo "  IPP Intent:    ${ipp_scen} (reasons: ${ipp_reasons}, offline: ${ipp_offline})"
    echo "  SNMP Intent:   ${snmp_scen}"
    return 0
}

cmd_fault_clear() {
    cmd_fault_set healthy --target both "$@"
}

cmd_fault_status() {
    echo "============================================================"
    echo "  XeroxGo Coordinated Fault Controller Status"
    echo "============================================================"

    local scen="UNKNOWN" target="unknown" ipp_scen="unknown" snmp_scen="unknown" ipp_reasons="[]" ipp_off="unknown" updated_at="unknown"
    local control_state_status="VALID"
    if [[ ! -f "$EMU_FAULT_STATE_FILE" ]]; then
        control_state_status="MISSING"
        scen="MISSING"
    elif ! parsed_ctrl=$(read_fault_control_state); then
        control_state_status="CORRUPT"
        scen="CORRUPT"
    else
        IFS='|' read -r scen target ipp_scen snmp_scen ipp_reasons ipp_off updated_at <<< "$parsed_ctrl"
    fi

    local status_ipp_profile="$EFFECTIVE_IPP_PROFILE"
    if is_running; then
        if ! status_ipp_profile=$(resolve_running_ipp_profile); then
            return 1
        fi
    fi
    local status_snmp_profile
    status_snmp_profile=$(get_canonical_snmp_profile 2>/dev/null || echo "$EFFECTIVE_SNMP_PROFILE")

    echo "Configured Fault Intent (${control_state_status}): ${scen}"
    echo "  IPP Profile:  ${status_ipp_profile}"
    echo "  SNMP Profile: ${status_snmp_profile}"
    echo "  Target:       ${target}"
    echo "  IPP Intent:   ${ipp_scen} (reasons: ${ipp_reasons}, offline: ${ipp_off})"
    echo "  SNMP Intent:  ${snmp_scen}"
    echo "  Updated At:   ${updated_at}"
    echo ""

    echo "--- IPP Subsystem Telemetry ---"
    local ipp_running=false
    local ipp_paused=false
    local ipp_pid=""
    if is_running; then
        ipp_running=true
        ipp_pid=$(get_pid)
        if [[ -n "$ipp_pid" ]] && is_process_paused "$ipp_pid"; then
            ipp_paused=true
        fi
    fi

    local live_ipp_state="UNKNOWN"
    local live_ipp_reasons="unknown"
    local live_ipp_accepting="unknown"
    local ipp_comm="STOPPED"

    if [[ "$ipp_running" == "false" ]]; then
        echo "  IPP Emulator:  STOPPED"
    elif [[ "$ipp_paused" == "true" ]]; then
        echo "  IPP Emulator:  RUNNING (PID: ${ipp_pid}, PAUSED/OFFLINE via SIGSTOP)"
        echo "  Endpoint:      ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"
        echo "  Communication: OFFLINE (TCP socket unresponsive)"
        ipp_comm="OFFLINE"
        live_ipp_state="OFFLINE"
        live_ipp_reasons="none"
    else
        echo "  IPP Emulator:  RUNNING (PID: ${ipp_pid})"
        echo "  Endpoint:      ipp://${EMU_HOST}:${EMU_PORT}/ipp/print"
        local ipp_info ipp_rc=0
        ipp_info=$(query_ipp_live_state "$EMU_HOST" "$EMU_PORT" 2>/dev/null) || ipp_rc=$?
        if [[ $ipp_rc -eq 0 ]]; then
            ipp_comm="ONLINE"
            IFS='|' read -r live_ipp_state live_ipp_reasons live_ipp_accepting <<< "$ipp_info"
            echo "  Communication: ONLINE"
            echo "  printer-state:               ${live_ipp_state}"
            echo "  printer-state-reasons:       ${live_ipp_reasons}"
            echo "  printer-is-accepting-jobs:   ${live_ipp_accepting}"
        elif [[ $ipp_rc -eq 1 ]]; then
            ipp_comm="UNREACHABLE"
            echo "  Communication: UNREACHABLE (live IPP timeout/connection failure)"
        elif [[ $ipp_rc -eq 2 ]]; then
            ipp_comm="ERROR"
            echo "  Communication: ERROR (ipptool or timeout unavailable)"
        else
            ipp_comm="ERROR"
            echo "  Communication: ERROR (IPP command, configuration, or parse error)"
        fi
    fi

    if [[ -f "$EMU_META_FILE" ]] && command -v lpstat >/dev/null 2>&1; then
        echo "  CUPS Queue (${EMU_CUPS_QUEUE}):"
        lpstat -p "$EMU_CUPS_QUEUE" 2>&1 | sed 's/^/    /' || true
    fi
    echo ""

    echo "--- SNMP Subsystem Telemetry ---"
    local snmp_running=false
    local snmp_pid=""
    if is_snmp_running; then
        snmp_running=true
        snmp_pid=$(get_snmp_pid)
    fi

    local snmp_comm="STOPPED"
    local snmp_flags=""
    local snmp_status_val="missing"
    local snmp_error_present=false
    local snmp_b0=0 snmp_b1=0

    if [[ "$snmp_running" == "false" ]]; then
        echo "  SNMP Emulator: STOPPED"
    else
        echo "  SNMP Emulator: RUNNING (PID: ${snmp_pid})"
        echo "  Endpoint:      ${SNMP_HOST}:${SNMP_PORT} (UDP, community: ${SNMP_COMMUNITY})"
        ensure_snmp_responder_binary
        cmd_snmp_get 2>&1 | sed 's/^/  /' || true
        local live_snmp snmp_rc=0
        live_snmp=$(query_snmp_live_state) || snmp_rc=$?
        if [[ $snmp_rc -eq 0 ]]; then
            snmp_comm="ONLINE"
            IFS='|' read -r snmp_status_val err_p snmp_b0 snmp_b1 snmp_flags <<< "$live_snmp"
            snmp_error_present="$err_p"
            echo "  Live UDP SNMP: ONLINE (hrPrinterStatus=${snmp_status_val}, error_present=${snmp_error_present}, raw_bytes=$(printf '0x%02x%02x' "$snmp_b0" "$snmp_b1"), flags=${snmp_flags:-none})"
        elif [[ $snmp_rc -eq 1 ]]; then
            local state_off="false"
            state_off=$(cmd_snmp_get -json 2>/dev/null | python3 -c "import json,sys; d=json.load(sys.stdin); print('true' if d.get('offline') else 'false')" 2>/dev/null || echo "false")
            if [[ "$state_off" == "true" ]]; then
                snmp_comm="OFFLINE"
                echo "  Live UDP SNMP: OFFLINE (UDP packets dropped)"
            else
                snmp_comm="ERROR"
                echo "  Live UDP SNMP: UNREACHABLE (UDP query failed)"
            fi
        elif [[ $snmp_rc -eq 3 ]]; then
            snmp_comm="ERROR"
            echo "  Live UDP SNMP: ERROR (malformed SNMP response)"
        else
            snmp_comm="ERROR"
            echo "  Live UDP SNMP: ERROR (snmpget unavailable)"
        fi
    fi
    echo ""

    echo "--- Coordinated Telemetry Analysis ---"
    if [[ "$ipp_comm" == "STOPPED" || "$ipp_comm" == "UNREACHABLE" || "$ipp_comm" == "ERROR" || "$live_ipp_state" == "UNKNOWN" || "$live_ipp_state" == "missing" || "$live_ipp_reasons" == "missing" ]]; then
        echo "  Status: [ERROR] Native IPP telemetry unavailable or incomplete (comm=${ipp_comm}, state=${live_ipp_state}, reasons=${live_ipp_reasons})."
    elif [[ "$snmp_comm" == "STOPPED" || "$snmp_comm" == "ERROR" || "$snmp_comm" == "UNKNOWN" ]]; then
        echo "  Status: [ERROR] Live SNMP telemetry unavailable or failed (fail-closed; comm=${snmp_comm})."
    elif [[ "$control_state_status" == "CORRUPT" ]]; then
        echo "  Status: [ERROR] Fault control state is corrupt (fail-closed; refusing to confirm healthy)."
    elif [[ "$ipp_comm" == "OFFLINE" && "$snmp_comm" == "OFFLINE" ]]; then
        echo "  Status: [AGREEMENT] Both IPP and SNMP are OFFLINE (IPP TCP unresponsive, SNMP UDP dropped)."
    elif [[ "$ipp_comm" == "OFFLINE" && "$snmp_comm" == "ONLINE" ]]; then
        echo "  Status: [CONTRADICTION] IPP is OFFLINE (frozen), but SNMP reports ONLINE."
    elif [[ "$ipp_comm" == "ONLINE" && "$snmp_comm" == "OFFLINE" ]]; then
        echo "  Status: [CONTRADICTION] SNMP is OFFLINE (packet drop), but IPP reports ONLINE."
    elif [[ "$snmp_status_val" == "missing" || "$snmp_error_present" != "true" ]]; then
        echo "  Status: [UNKNOWN] SNMP is ONLINE, but hrPrinterStatus (${snmp_status_val}) or error-state telemetry (${snmp_error_present}) is missing or unusable (fail-closed)."
    else
        local ipp_jam=false ipp_cover=false ipp_empty=false ipp_paused_r=false
        if echo "$live_ipp_reasons" | grep -q "media-jam"; then ipp_jam=true; fi
        if echo "$live_ipp_reasons" | grep -q "cover-open"; then ipp_cover=true; fi
        if echo "$live_ipp_reasons" | grep -q "media-empty"; then ipp_empty=true; fi
        if echo "$live_ipp_reasons" | grep -q "paused"; then ipp_paused_r=true; fi

        local snmp_jam=false snmp_cover=false snmp_empty=false
        if echo "$snmp_flags" | grep -qiE "jam|jammed|paper_jam"; then snmp_jam=true; fi
        if echo "$snmp_flags" | grep -qiE "door|cover"; then snmp_cover=true; fi
        if echo "$snmp_flags" | grep -qiE "nopaper|no_paper|empty"; then snmp_empty=true; fi

        local snmp_nonzero=$((snmp_b0 | snmp_b1))

        # Check blocking / nonzero hardware faults BEFORE printing status so PRINTING never masks faults
        if [[ "$ipp_jam" == "true" && "$snmp_jam" == "true" ]]; then
            echo "  Status: [AGREEMENT] Both IPP and SNMP report PAPER-JAM."
        elif [[ "$ipp_cover" == "true" && "$snmp_cover" == "true" ]]; then
            echo "  Status: [AGREEMENT] Both IPP and SNMP report COVER-OPEN."
        elif [[ "$ipp_empty" == "true" && "$snmp_empty" == "true" ]]; then
            echo "  Status: [AGREEMENT] Both IPP and SNMP report PAPER-EMPTY."
        elif [[ "$ipp_jam" == "true" && "$snmp_jam" == "false" ]]; then
            echo "  Status: [CONTRADICTION] IPP reports paper-jam (${live_ipp_reasons}), but SNMP reports no paper-jam."
        elif [[ "$ipp_jam" == "false" && "$snmp_jam" == "true" ]]; then
            echo "  Status: [CONTRADICTION] SNMP reports paper-jam, but IPP reports ${live_ipp_reasons}."
        elif [[ "$ipp_cover" == "true" && "$snmp_cover" == "false" ]]; then
            echo "  Status: [CONTRADICTION] IPP reports cover-open (${live_ipp_reasons}), but SNMP reports no cover-open."
        elif [[ "$ipp_cover" == "false" && "$snmp_cover" == "true" ]]; then
            echo "  Status: [CONTRADICTION] SNMP reports cover-open, but IPP reports ${live_ipp_reasons}."
        elif [[ "$ipp_empty" == "true" && "$snmp_empty" == "false" ]]; then
            echo "  Status: [CONTRADICTION] IPP reports paper-empty (${live_ipp_reasons}), but SNMP reports no empty."
        elif [[ "$ipp_empty" == "false" && "$snmp_empty" == "true" ]]; then
            echo "  Status: [CONTRADICTION] SNMP reports paper-empty, but IPP reports ${live_ipp_reasons}."
        elif [[ "$ipp_paused_r" == "true" ]]; then
            echo "  Status: [IPP-STOPPED] IPP reports paused reason (state: ${live_ipp_state})."
        elif [[ $snmp_nonzero -ne 0 ]] || [[ "$live_ipp_reasons" != "none" ]]; then
            echo "  Status: [FAULT] Active nonzero error telemetry (IPP reasons='${live_ipp_reasons}', SNMP flags='${snmp_flags:-raw}', raw_bytes=$(printf '0x%02x%02x' "$snmp_b0" "$snmp_b1"))."
        elif [[ "$live_ipp_state" == "processing" || "$live_ipp_state" == "4" ]] && [[ "$snmp_status_val" == "4" ]]; then
            echo "  Status: [AGREEMENT] Both IPP and SNMP report PRINTING."
        elif [[ "$snmp_status_val" == "4" && "$live_ipp_state" != "processing" && "$live_ipp_state" != "4" ]]; then
            echo "  Status: [CONTRADICTION] SNMP reports PRINTING (4), but IPP state is '${live_ipp_state}'."
        elif [[ "$snmp_status_val" != "3" ]]; then
            echo "  Status: [NON-IDLE] SNMP hrPrinterStatus=${snmp_status_val} (non-idle) while IPP state='${live_ipp_state}'."
        elif [[ "$live_ipp_state" != "idle" && "$live_ipp_state" != "3" ]]; then
            echo "  Status: [NON-IDLE] IPP state='${live_ipp_state}' reasons='${live_ipp_reasons}'."
        elif [[ "$control_state_status" == "MISSING" ]]; then
            echo "  Status: [UNINITIALIZED-CONTROL] Live IPP and SNMP report clear idle telemetry, but fault control state is missing (unconfirmed)."
        else
            echo "  Status: [AGREEMENT] Both IPP and SNMP report HEALTHY / IDLE."
        fi
    fi
    echo "  Limitation note: Standalone ippeveprinter only reports states 3 (idle) and 4 (processing). State 5 (stopped) is managed via CUPS queue (cupsdisable)."
    echo "============================================================"
    return 0
}

cmd_fault() {
    local subcmd="${1:-}"
    if [[ -z "$subcmd" ]]; then
        cmd_fault_status
        return 0
    fi
    shift
    case "$subcmd" in
        set)
            cmd_fault_set "$@"
            ;;
        clear)
            cmd_fault_clear "$@"
            ;;
        status)
            cmd_fault_status "$@"
            ;;
        *)
            case "$subcmd" in
                healthy|printing|paper-empty|paper-jam|cover-open|stopped|offline|recovery|clear)
                    cmd_fault_set "$subcmd" "$@"
                    ;;
                *)
                    echo "Unknown fault subcommand: $subcmd" >&2
                    echo "Usage: $(basename "$0") fault [set|clear|status] [scenario] [options]" >&2
                    return 1
                    ;;
            esac
            ;;
    esac
}

show_help() {
    cat << EOF
Usage: $(basename "$0") [options] <command> [command-options]

IPP Emulator Commands:
  start        Start the IPP printer emulator daemon
  stop         Stop the IPP printer emulator daemon
  status       Check emulator daemon status
  setup-cups   Create a temporary CUPS driverless queue pointing to emulator
  remove-cups  Remove the temporary CUPS driverless queue (verified ownership)
  cleanup      Stop emulator, delete verified CUPS queue, and clean spool artifacts

SNMP Emulator Commands:
  start-snmp   Start the SNMPv2c printer emulator daemon
  stop-snmp    Stop the SNMPv2c printer emulator daemon
  status-snmp  Check SNMP emulator daemon status and simulated MIB values
  cleanup-snmp Stop SNMP emulator and remove PID, log, and state files
  snmp-set     Update simulated SNMP values (error bits, consumables, status, etc.)
  snmp-get     Inspect current simulated SNMP state
  snmp-reset   Reset simulated SNMP values to default healthy/idle state

Coordinated Fault Injection Commands:
  fault set <scenario> [options]  Inject coordinated fault (healthy, printing, paper-empty, paper-jam, cover-open, stopped, offline, recovery)
  fault clear                     Clear active fault and restore healthy state across IPP and SNMP
  fault status                    Show coordinated fault controller telemetry and agreement/contradiction analysis

IPP Options:
  --profile <name>           Unified emulator profile: generic (default) or hp-1020w
  -h, --host <host>          Host interface to bind (default: ${EMU_HOST})
  -p, --port <port>          Port number to bind (default: ${EMU_PORT})
  -n, --name <name>          Printer service name (default: ${EMU_NAME})
  -q, --queue <queue>        CUPS queue name (default: ${EMU_CUPS_QUEUE})
  -d, --spool-dir <dir>      Spool directory (default: ${EMU_SPOOL_DIR})

SNMP Options:
  --snmp-host <host>         SNMP host interface (loopback only, default: ${SNMP_HOST})
  --snmp-port <port>         SNMP UDP port (default: ${SNMP_PORT})
  --snmp-community <string>  SNMPv2c community (default: ${SNMP_COMMUNITY})
  --snmp-state <path>        Path to SNMP state JSON (default: ${SNMP_STATE_FILE})
  --snmp-pid <path>          Path to SNMP PID file (default: ${SNMP_PID_FILE})
  --snmp-log <path>          Path to SNMP log file (default: ${SNMP_LOG_FILE})

Fault Injection Options:
  --target <both|ipp|snmp>   Subsystem telemetry target (default: both)
  --ipp <scenario>           Explicit IPP scenario override
  --snmp <scenario>          Explicit SNMP scenario override
  --counter <N>              Explicit odometer marker count (Counter32)
  --toner <pct>              Toner level percentage (0-100)
  --drum <pct>               Drum life percentage (0-100)
  --fault-state <path>       Path to fault state JSON (default: ${EMU_FAULT_STATE_FILE})

General Options:
  --help                     Show this help message

Environment Variables:
  EMU_PROFILE, IPP_PROFILE, SNMP_PROFILE
  EMU_HOST, EMU_PORT, EMU_NAME, EMU_CUPS_QUEUE, EMU_SPOOL_DIR
  SNMP_HOST, SNMP_PORT, SNMP_COMMUNITY, SNMP_STATE_FILE, SNMP_PID_FILE
  EMU_FAULT_STATE_FILE
EOF
}

# Parse options and dispatch
COMMAND=""
COMMAND_ARGS=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        --profile)
            if [[ $# -lt 2 || -z "$2" ]]; then
                echo "ERROR: --profile requires a value (generic or hp-1020w)." >&2
                exit 1
            fi
            CLI_PROFILE="$2"
            shift 2
            ;;
        --profile=*)
            CLI_PROFILE="${1#--profile=}"
            shift
            ;;
        -h|--host)
            EMU_HOST="$2"
            shift 2
            ;;
        -p|--port)
            EMU_PORT="$2"
            shift 2
            ;;
        -n|--name)
            EMU_NAME="$2"
            shift 2
            ;;
        -q|--queue)
            EMU_CUPS_QUEUE="$2"
            shift 2
            ;;
        -d|--spool-dir)
            EMU_SPOOL_DIR="$2"
            shift 2
            ;;
        --snmp-host)
            SNMP_HOST="$2"
            shift 2
            ;;
        --snmp-port)
            SNMP_PORT="$2"
            shift 2
            ;;
        --snmp-community)
            SNMP_COMMUNITY="$2"
            shift 2
            ;;
        --snmp-state)
            SNMP_STATE_FILE="$2"
            shift 2
            ;;
        --snmp-pid)
            SNMP_PID_FILE="$2"
            shift 2
            ;;
        --snmp-log)
            SNMP_LOG_FILE="$2"
            shift 2
            ;;
        --fault-state)
            EMU_FAULT_STATE_FILE="$2"
            shift 2
            ;;
        --help)
            show_help
            exit 0
            ;;
        start|stop|status|setup-cups|remove-cups|cleanup|start-snmp|stop-snmp|status-snmp|cleanup-snmp)
            COMMAND="$1"
            shift
            ;;
        snmp-set|snmp-get|snmp-reset)
            COMMAND="$1"
            shift
            COMMAND_ARGS=("$@")
            break
            ;;
        fault|fault-set|fault-clear|fault-status)
            COMMAND="$1"
            shift
            COMMAND_ARGS=("$@")
            break
            ;;
        *)
            if [[ -z "$COMMAND" ]]; then
                COMMAND="$1"
                shift
            else
                COMMAND_ARGS+=("$1")
                shift
            fi
            ;;
    esac
done

if [[ -z "$COMMAND" ]]; then
    show_help
    exit 1
fi

resolve_profiles || exit 1

case "$COMMAND" in
    start)
        cmd_start
        ;;
    stop)
        cmd_stop
        ;;
    status)
        cmd_status
        ;;
    setup-cups)
        cmd_setup_cups
        ;;
    remove-cups)
        cmd_remove_cups "${COMMAND_ARGS[@]}"
        ;;
    verify-queue)
        cmd_verify_queue "${COMMAND_ARGS[@]}"
        ;;
    cleanup)
        cmd_cleanup
        ;;
    start-snmp)
        cmd_start_snmp
        ;;
    stop-snmp)
        cmd_stop_snmp
        ;;
    status-snmp)
        cmd_status_snmp
        ;;
    cleanup-snmp)
        cmd_cleanup_snmp
        ;;
    snmp-set)
        cmd_snmp_set "${COMMAND_ARGS[@]}"
        ;;
    snmp-get)
        cmd_snmp_get "${COMMAND_ARGS[@]}"
        ;;
    snmp-reset)
        cmd_snmp_reset "${COMMAND_ARGS[@]}"
        ;;
    fault)
        cmd_fault "${COMMAND_ARGS[@]}"
        ;;
    fault-set)
        cmd_fault_set "${COMMAND_ARGS[@]}"
        ;;
    fault-clear)
        cmd_fault_clear "${COMMAND_ARGS[@]}"
        ;;
    fault-status)
        cmd_fault_status "${COMMAND_ARGS[@]}"
        ;;
    *)
        echo "Unknown command: $COMMAND" >&2
        show_help
        exit 1
        ;;
esac
