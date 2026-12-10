# XeroxGo Raspberry Pi Dual-Mode Deployment

This directory contains the systemd units, environment templates, and safe mode-switching utility for running **physical (`kiosk-demo`)** and **emulator (`kiosk-emu`)** kiosk identities on the Raspberry Pi with strict isolation.

## Architecture

| Mode | Kiosk Identity | Systemd Units | Environment File | SQLite DB & Jobs | Printer / Display / Input |
| --- | --- | --- | --- | --- | --- |
| **Physical (boot default)** | `kiosk-demo` | `xeroxgo-kiosk.service` | `/etc/default/xeroxgo-kiosk` | `/var/kiosk/state.db`, `/var/kiosk/jobs` | Authoritative env config, `/dev/fb0`, `/dev/tty1` |
| **Emulator (temporary)** | `kiosk-emu` | `xeroxgo-kiosk-emu.service`, `xeroxgo-emu-ipp.service`, `xeroxgo-emu-snmp.service` | `/etc/default/xeroxgo-kiosk-emu` | `/home/xg1/xeroxgo-emu-live/state.db`, `/home/xg1/xeroxgo-emu-live/jobs` | `XeroxGoHP1020wEmu` (`localhost:18631`, SNMP `127.0.0.1:1161`), viewer `0.0.0.0:8081`, browser keyboard input (headless, no `/dev/tty1`) |

- **Mutual exclusion:** `xeroxgo-kiosk.service` and `xeroxgo-kiosk-emu.service` (plus `xeroxgo-emu-ipp.service` and `xeroxgo-emu-snmp.service`) declare `Conflicts=`, and `xeroxgo-printer` stops the opposite service before starting the target mode.
- **Boot default & runtime repair authorization:** Only `xeroxgo-kiosk.service` is enabled on boot (`xeroxgo-kiosk-emu.service`, `xeroxgo-emu-ipp.service`, and `xeroxgo-emu-snmp.service` remain disabled on boot, even when temporarily switched to `emulator`). Repair authorization uses a root-controlled runtime symlink at `/run/xeroxgo-cups-repair/active-kiosk.env` (never persisted under `/etc/default/`). Both `xeroxgo-kiosk.service` and `xeroxgo-kiosk-emu.service` establish this runtime link via `ExecStartPre=+` before accepting work, and `xeroxgo-cups-repair.service` fails closed if it is absent.
- **Trusted-network browser viewer & PIN input:** `xeroxgo-kiosk-emu.service` automatically binds the embedded browser viewer (`--preview-png=/home/xg1/xeroxgo-emu-live/screen.png`, `--viewer-addr=0.0.0.0:8081`, `--enable-browser-input=true`, `--enable-keypad=false`) when emulator mode is active, accessible directly from the trusted development network at:
  ```text
  http://10.108.99.225:8081
  ```
  - **Trusted-network restriction (`XEROXGO_VIEWER_TRUSTED_CIDR`):** All viewer routes (`/`, `/screen.png`, `/status`, `POST /input`) enforce `XEROXGO_VIEWER_TRUSTED_CIDR` against the actual remote socket IP (ignoring forwarded headers) plus loopback (`127.0.0.1`, `::1`). When `XEROXGO_VIEWER_TRUSTED_CIDR` is empty, only loopback clients are permitted; an invalid CIDR fails closed. Set `XEROXGO_VIEWER_TRUSTED_CIDR=10.108.99.0/24` (or your trusted LAN subnet) in `/etc/default/xeroxgo-kiosk-emu` for LAN browser access.
  - **Browser keyboard controls (no on-screen keypad):** Focusing the viewer page forwards key presses (`0`–`9` digits, `Enter` submit, `Backspace` delete, `C` clear, `Escape` cancel) via same-origin `POST /input` without requiring `/dev/tty1` or a physical USB keypad. Physical mode (`kiosk-demo`) never exposes the viewer or browser input and continues using `/dev/tty1`.

## Files

- `xeroxgo-kiosk.service` / `xeroxgo-kiosk.default`: Physical `kiosk-demo` unit and env template.
- `xeroxgo-kiosk-emu.service` / `xeroxgo-kiosk-emu.default`: Emulator `kiosk-emu` unit and env template.
- `xeroxgo-emu-ipp.service` / `xeroxgo-emu-snmp.service`: Systemd wrappers reusing `/home/xg1/xeroxgo-emu/start.sh`, `stop.sh`, `start_snmp.sh`, `stop_snmp.sh`, and `emu.env`.
- `xeroxgo-cups-repair.service` / `xeroxgo-cups-repair.socket`: Restricted root jam-repair helper reading `/run/xeroxgo-cups-repair/active-kiosk.env`, failing closed if absent.
- `xeroxgo-printer`: Safe dual-mode switcher (`physical`, `emulator`, `status`), reading each kiosk's env file as authoritative without hardcoded physical endpoint overrides or automatic inventory resets. Unresolved emulator jobs after a reboot do not block returning to `emulator` mode for reconciliation.
- `xeroxgo_printer_test.sh`: Focused switching, safety, mutual-exclusion, boot-default, and failure-recovery tests.

## Staged Installation Sequence on Raspberry Pi

### Prerequisites (System Packages)

The kiosk daemon requires `qpdf` for source PDF page-count verification and custom page extraction, alongside CUPS and IPP/Avahi utilities:
```bash
sudo apt-get update
sudo apt-get install -y qpdf cups-filters cups-ipp-utils
```
Verify `qpdf --version` succeeds before starting `xeroxgo-kiosk.service`.

Execute each stage in order. **STOP immediately** if any command fails or any check does not match its expected state.

### Stage 1: Pre-Stop Check of Both SQLite Databases & CUPS Queues
Check both SQLite databases and both CUPS queues **before** stopping the working kiosk:
```bash
sqlite3 -readonly /var/kiosk/state.db "SELECT COUNT(*) FROM jobs WHERE status NOT IN ('COMPLETED','FAILED_REFUNDABLE'); SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
sqlite3 -readonly /home/xg1/xeroxgo-emu-live/state.db "SELECT COUNT(*) FROM jobs WHERE status NOT IN ('COMPLETED','FAILED_REFUNDABLE'); SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
lpstat -o HPTankTest && lpstat -o XeroxGoHP1020wEmu
```
- **Stop condition:** Every SQLite count must be `0`, all commands must exit `0`, and both `lpstat -o` outputs must be empty.

### Stage 2: Stop Both Kiosk Services & Repair Units and Confirm Termination
```bash
sudo systemctl stop xeroxgo-kiosk.service xeroxgo-kiosk-emu.service xeroxgo-cups-repair.socket xeroxgo-cups-repair.service
for u in xeroxgo-kiosk.service xeroxgo-kiosk-emu.service xeroxgo-cups-repair.socket xeroxgo-cups-repair.service; do
  ! systemctl is-active --quiet "$u"
done
```
- **Stop condition:** Require successful `systemctl stop` execution and confirm every unit is inactive before proceeding.

### Stage 3: Post-Stop Recheck of Both SQLite Databases & CUPS Queues
Repeat the Stage 1 checks after stopping both kiosk services and repair units to close any admission race:
```bash
sqlite3 -readonly /var/kiosk/state.db "SELECT COUNT(*) FROM jobs WHERE status NOT IN ('COMPLETED','FAILED_REFUNDABLE'); SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
sqlite3 -readonly /home/xg1/xeroxgo-emu-live/state.db "SELECT COUNT(*) FROM jobs WHERE status NOT IN ('COMPLETED','FAILED_REFUNDABLE'); SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
lpstat -o HPTankTest && lpstat -o XeroxGoHP1020wEmu
```
- **Stop condition:** Every SQLite count must still be `0` and both `lpstat -o` outputs must be empty.

### Stage 4: Stop Manually Launched Emulators Using `emu.env` & Verify Termination
Source `/home/xg1/xeroxgo-emu/emu.env` for both stop and status verification. Both status scripts intentionally return exit code `1` when stopped; verify both the `STOPPED` output and exit code `1`, and confirm TCP port `18631` and UDP port `1161` are released before transferring ownership:
```bash
(
  set -euo pipefail
  set -a; source /home/xg1/xeroxgo-emu/emu.env; set +a
  /home/xg1/xeroxgo-emu/stop.sh
  /home/xg1/xeroxgo-emu/stop_snmp.sh

  set +e
  ipp_status=$(/home/xg1/xeroxgo-emu/status.sh 2>&1)
  ipp_rc=$?
  snmp_status=$(/home/xg1/xeroxgo-emu/status_snmp.sh 2>&1)
  snmp_rc=$?
  set -e

  [[ "$ipp_rc" -eq 1 && "$ipp_status" == "Status: STOPPED" ]]
  [[ "$snmp_rc" -eq 1 && "$snmp_status" == "SNMP Status: STOPPED" ]]

  tcp=$(ss -H -ltn 'sport = :18631')
  udp=$(ss -H -lun 'sport = :1161')
  [[ -z "$tcp" && -z "$udp" ]]
)
```
- **Stop condition:** Require `stop.sh` and `stop_snmp.sh` to exit `0`, both status scripts to output `STOPPED` with exit code `1`, and TCP `18631` / UDP `1161` to be unbound.

### Stage 5: Install Units and `xeroxgo-printer`
```bash
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-kiosk.service /etc/systemd/system/xeroxgo-kiosk.service
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-kiosk-emu.service /etc/systemd/system/xeroxgo-kiosk-emu.service
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-emu-ipp.service /etc/systemd/system/xeroxgo-emu-ipp.service
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-emu-snmp.service /etc/systemd/system/xeroxgo-emu-snmp.service
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.socket /etc/systemd/system/xeroxgo-cups-repair.socket
sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.service /etc/systemd/system/xeroxgo-cups-repair.service
sudo install -o root -g root -m 0755 deploy/rpi-os/xeroxgo-printer /usr/local/sbin/xeroxgo-printer
```

### Stage 6: Preserve & Verify Separate Env Files, Identities, and Endpoints (`0600`)
- Preserve `/etc/default/xeroxgo-kiosk`, `/var/kiosk/state.db`, and `/home/xg1/xeroxgo-emu-live/state.db`.
- Restore physical printer settings in `/etc/default/xeroxgo-kiosk` if previously pointed at the emulator.
- Create `/etc/default/xeroxgo-kiosk-emu` (`0600`, `root:root`) from `deploy/rpi-os/xeroxgo-kiosk-emu.default` with `kiosk-emu` credentials.
- Explicitly verify the exact physical and emulator identities and printer endpoints before enabling boot defaults:
```bash
sudo grep -E '^(XEROXGO_KIOSK_ID|XEROXGO_CUPS_PRINTER|XEROXGO_NATIVE_IPP_URI|XEROXGO_SNMP_TARGET|XEROXGO_SNMP_PORT)=' /etc/default/xeroxgo-kiosk
sudo grep -E '^(XEROXGO_KIOSK_ID|XEROXGO_CUPS_PRINTER|XEROXGO_NATIVE_IPP_URI|XEROXGO_SNMP_TARGET|XEROXGO_SNMP_PORT|XEROXGO_VIEWER_ADDR|XEROXGO_VIEWER_TRUSTED_CIDR)=' /etc/default/xeroxgo-kiosk-emu
```
- **Stop condition:** Confirm `kiosk-demo` and `kiosk-emu` have their exact distinct `XEROXGO_KIOSK_ID`, distinct `XEROXGO_CUPS_PRINTER`, expected IPP/SNMP endpoints, approved `XEROXGO_VIEWER_ADDR=0.0.0.0:8081` (or loopback), and explicit `XEROXGO_VIEWER_TRUSTED_CIDR` (empty for loopback-only, or trusted subnet such as `10.108.99.0/24`).

### Stage 7: Invalidate Stale Emulator-Derived Physical Calibration & Enable Boot Defaults
Because `/var/kiosk/state.db` inventory was previously calibrated against the emulator, invalidate only `is_calibrated` (matching the `InvalidatePaperCalibration` invariant; preserving `estimated_sheets` and `jobs`) and verify `is_calibrated = 0` **before** enabling services:
```bash
sudo sqlite3 /var/kiosk/state.db "UPDATE printer_state SET is_calibrated = 0, inventory_seq = inventory_seq + 1 WHERE id = 1 AND is_calibrated = 1;"
test "$(sqlite3 -readonly /var/kiosk/state.db 'SELECT is_calibrated FROM printer_state WHERE id = 1;')" = "0"
sudo systemctl daemon-reload
sudo systemctl enable xeroxgo-kiosk.service xeroxgo-cups-repair.socket
sudo systemctl disable xeroxgo-kiosk-emu.service xeroxgo-emu-ipp.service xeroxgo-emu-snmp.service
```
- **Stop condition:** Do not enable services if `is_calibrated` in `/var/kiosk/state.db` is not `0`.
- **Physical return gate:** Before returning `kiosk-demo` to customer service, count physical tray sheets and perform proper physical recalibration (`--refill=<sheets>` or attendant portal calibration).

## Switching Commands

```bash
sudo xeroxgo-printer physical
sudo xeroxgo-printer emulator
sudo xeroxgo-printer status
```

## Interrupted-Switch Recovery

If a switch fails or is interrupted, `/etc/xeroxgo-printer.switching` remains on disk and prevents either kiosk service or the repair helper from starting until resolved. Rerun `sudo xeroxgo-printer physical` or `sudo xeroxgo-printer emulator` after resolving the underlying issue.
