#!/usr/bin/env python3
"""Canonical structured fault-control and ippeveprinter /media helper for XeroxGo emulator."""
import json
import os
import re
import sys
import tempfile
import urllib.parse
import urllib.request
from datetime import datetime, timezone

VALID_SCENARIOS = {
    "healthy", "printing", "paper-empty", "paper-jam",
    "cover-open", "stopped", "offline", "recovery", "clear",
}
VALID_TARGETS = {"both", "ipp", "snmp"}
VALID_IPP_REASONS = {
    "media-jam", "cover-open", "media-empty",
    "input-tray-missing", "toner-empty", "paused",
}
EXPECTED_SCENARIO_REASONS = {
    "healthy": set(),
    "recovery": set(),
    "clear": set(),
    "printing": set(),
    "paper-empty": {"media-empty"},
    "paper-jam": {"media-jam"},
    "cover-open": {"cover-open"},
    "stopped": {"paused"},
}


def validate_payload(data: dict) -> dict:
    if not isinstance(data, dict):
        raise ValueError("fault control state must be a JSON object")
    required = ("scenario", "target", "ipp_scenario", "snmp_scenario", "ipp_reasons", "ipp_offline", "updated_at")
    for k in required:
        if k not in data:
            raise ValueError(f"missing required field: {k}")
    if data["scenario"] not in VALID_SCENARIOS or data["target"] not in VALID_TARGETS:
        raise ValueError("invalid scenario or target")
    if data["ipp_scenario"] not in VALID_SCENARIOS or data["snmp_scenario"] not in VALID_SCENARIOS:
        raise ValueError("invalid subsystem scenario")
    reasons = data["ipp_reasons"]
    if not isinstance(reasons, list) or not all(isinstance(x, str) and x in VALID_IPP_REASONS for x in reasons):
        raise ValueError("invalid or disallowed ipp_reasons")
    if len(set(reasons)) != len(reasons):
        raise ValueError("duplicate ipp_reasons")
    if not isinstance(data["ipp_offline"], bool):
        raise ValueError("invalid ipp_offline")
    if not isinstance(data["updated_at"], str) or not data["updated_at"]:
        raise ValueError("invalid updated_at")
    ipp_scen = data["ipp_scenario"]
    if not data["ipp_offline"] and ipp_scen in EXPECTED_SCENARIO_REASONS:
        if set(reasons) != EXPECTED_SCENARIO_REASONS[ipp_scen]:
            raise ValueError(f"contradictory ipp_reasons {reasons} for ipp_scenario '{ipp_scen}'")
    return data


def load_and_validate(path: str) -> dict:
    if not os.path.isfile(path):
        raise FileNotFoundError(path)
    with open(path, "r", encoding="utf-8") as f:
        data = json.load(f)
    return validate_payload(data)


def cmd_read(path: str) -> int:
    try:
        d = load_and_validate(path)
    except FileNotFoundError:
        return 2
    except Exception as exc:
        sys.stderr.write(f"ERROR: Corrupt fault control state '{path}': {exc}\n")
        return 1
    print(
        f"{d['scenario']}|{d['target']}|{d['ipp_scenario']}|{d['snmp_scenario']}|"
        f"{json.dumps(d['ipp_reasons'])}|{str(d['ipp_offline']).lower()}|{d['updated_at']}"
    )
    return 0


def cmd_reasons(path: str) -> int:
    try:
        d = load_and_validate(path)
    except FileNotFoundError:
        return 2
    except Exception as exc:
        sys.stderr.write(f"ERROR: Corrupt fault control state '{path}': {exc}\n")
        return 1
    for r in d["ipp_reasons"]:
        print(r)
    return 0


def cmd_write(args: list[str]) -> int:
    path, scen, tgt, ipp_scen, snmp_scen, reasons_raw, ipp_off_raw = args
    reasons = json.loads(reasons_raw)
    if not isinstance(reasons, list) or not all(isinstance(x, str) for x in reasons):
        raise ValueError("invalid ipp_reasons")
    payload = validate_payload({
        "scenario": scen,
        "target": tgt,
        "ipp_scenario": ipp_scen,
        "snmp_scenario": snmp_scen,
        "ipp_reasons": reasons,
        "ipp_offline": ipp_off_raw.lower() == "true",
        "updated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    })
    parent = os.path.dirname(os.path.abspath(path))
    os.makedirs(parent, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".fault_state_", dir=parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as tf:
            json.dump(payload, tf, indent=2)
            tf.write("\n")
            tf.flush()
            os.fsync(tf.fileno())
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)
    return 0


def cmd_media(host: str, port: str, mode: str) -> int:
    base = f"http://{host}:{port}/media"
    html = urllib.request.urlopen(base, timeout=3).read().decode("utf-8", "replace")
    params = {}
    for m in re.finditer(r'<select\s+name="([^"]+)">(.*?)</select>', html, re.S):
        name, body = m.group(1), m.group(2)
        if name.startswith("level"):
            if mode == "empty":
                params[name] = "0"
            else:
                pos_val = None
                for opt in re.finditer(r'<option(?:\s+value="([^"]*)")?[^>]*>(.*?)</option>', body, re.S):
                    val = opt.group(1) if opt.group(1) is not None else re.sub(r"<[^>]+>", "", opt.group(2)).strip()
                    try:
                        if int(val) > 0:
                            pos_val = val
                            break
                    except ValueError:
                        pass
                params[name] = pos_val or "125"
        else:
            sel = re.search(r"<option[^>]*selected[^>]*>(.*?)</option>", body, re.S)
            val = re.sub(r"<[^>]+>", "", sel.group(1)).strip() if sel else ""
            params[name] = "" if val == "None" else val
    if not params:
        sys.stderr.write("ERROR: /media form did not expose tray controls.\n")
        return 1
    urllib.request.urlopen(base + "?" + urllib.parse.urlencode(params), timeout=3).read()
    return 0


if __name__ == "__main__":
    op = sys.argv[1]
    if op == "read":
        sys.exit(cmd_read(sys.argv[2]))
    elif op == "reasons":
        sys.exit(cmd_reasons(sys.argv[2]))
    elif op == "write":
        sys.exit(cmd_write(sys.argv[2:9]))
    elif op == "media":
        sys.exit(cmd_media(sys.argv[2], sys.argv[3], sys.argv[4]))
    sys.exit(1)
