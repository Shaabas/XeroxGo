# XeroxGo Raspberry Pi Dual-Mode Deployment

This directory contains the systemd units, environment templates, and safe mode-switching utility for running **physical (`kiosk-demo`)** and **emulator (`kiosk-emu`)** kiosk identities on the Raspberry Pi with strict isolation.

## Architecture

| Mode | Kiosk Identity | Systemd Units | Environment File | SQLite DB & Jobs | Printer / Display / Input |
| --- | --- | --- | --- | --- | --- |
| **Physical (boot default)** | `kiosk-demo` | `xeroxgo-kiosk.service` | `/etc/default/xeroxgo-kiosk` | `/var/kiosk/state.db`, `/var/kiosk/jobs` | Authoritative env config, `/dev/fb0`, `/dev/tty1` |
| **Emulator (temporary)** | `kiosk-emu` | `xeroxgo-kiosk-emu.service`, `xeroxgo-emu-ipp.service`, `xeroxgo-emu-snmp.service` | `/etc/default/xeroxgo-kiosk-emu` | `/home/xg1/xeroxgo-emu-live/state.db`, `/home/xg1/xeroxgo-emu-live/jobs` | `XeroxGoHP1020wEmu` (`localhost:18631`, SNMP `127.0.0.1:1161`), viewer `127.0.0.1:8081`, `/dev/tty1` |

- **Mutual exclusion:** `xeroxgo-kiosk.service` and `xeroxgo-kiosk-emu.service` (plus `xeroxgo-emu-ipp.service` and `xeroxgo-emu-snmp.service`) declare `Conflicts=`, and `xeroxgo-printer` stops the opposite service before starting the target mode.
- **Boot default & repair authorization:** Only `xeroxgo-kiosk.service` is enabled on boot. On every physical boot, `xeroxgo-kiosk.service` runs `ExecStartPre=+/bin/ln -sfn /etc/default/xeroxgo-kiosk /etc/default/xeroxgo-kiosk-active` before starting the daemon, ensuring CUPS jam-repair authorization never persists from a previous emulator session across reboot.
- **Trusted read-only browser viewer & PIN input:** `xeroxgo-kiosk-emu.service` binds the **read-only** browser viewer (`--preview-png=/home/xg1/xeroxgo-emu-live/screen.png`, `--viewer-addr=127.0.0.1:8081`) to loopback only. Access it over an SSH tunnel:
  ```bash
  ssh -N -L 8081:127.0.0.1:8081 xg1@10.108.99.225
  # Then open http://127.0.0.1:8081 in a local browser (read-only)
  ```
  There is **no browser keypad**; `/dev/tty1` (`--enable-keypad=true --keypad-device=/dev/tty1`) requires a local keyboard or USB keypad attached to the Pi.

## Files

- `xeroxgo-kiosk.service` / `xeroxgo-kiosk.default`: Physical `kiosk-demo` unit and env template.
- `xeroxgo-kiosk-emu.service` / `xeroxgo-kiosk-emu.default`: Emulator `kiosk-emu` unit and env template.
- `xeroxgo-emu-ipp.service` / `xeroxgo-emu-snmp.service`: Systemd wrappers reusing `/home/xg1/xeroxgo-emu/start.sh`, `stop.sh`, `start_snmp.sh`, `stop_snmp.sh`, and `emu.env`.
- `xeroxgo-cups-repair.service` / `xeroxgo-cups-repair.socket`: Restricted root jam-repair helper reading `/etc/default/xeroxgo-kiosk-active`, which points to the active kiosk's env file.
- `xeroxgo-printer`: Safe dual-mode switcher (`physical`, `emulator`, `status`), reading each kiosk's env file as authoritative without hardcoded physical endpoint overrides or automatic inventory resets.
- `xeroxgo_printer_test.sh`: Focused switching, safety, mutual-exclusion, boot-default, and failure-recovery tests.

## Safe Installation Sequence on Raspberry Pi

1. **Verify no outstanding jobs or pending outcomes** in both SQLite databases and CUPS queues (read-only):
   ```bash
   sqlite3 -readonly /var/kiosk/state.db "SELECT status, COUNT(*) FROM jobs GROUP BY status; SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
   sqlite3 -readonly /home/xg1/xeroxgo-emu-live/state.db "SELECT status, COUNT(*) FROM jobs GROUP BY status; SELECT COUNT(*) FROM jobs WHERE outcome_version > outcome_synced_version;"
   lpstat -o HPTankTest; lpstat -o XeroxGoHP1020wEmu
   ```
2. **Stop existing kiosk and manually managed emulator processes** (preserving `/var/kiosk/state.db`, `/home/xg1/xeroxgo-emu-live/state.db`, jobs, and credentials) so systemd owns the emulator lifecycle:
   ```bash
   sudo systemctl stop xeroxgo-kiosk.service xeroxgo-cups-repair.socket xeroxgo-cups-repair.service
   /home/xg1/xeroxgo-emu/stop.sh || true
   /home/xg1/xeroxgo-emu/stop_snmp.sh || true
   ```
3. **Install units and `xeroxgo-printer`:**
   ```bash
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-kiosk.service /etc/systemd/system/xeroxgo-kiosk.service
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-kiosk-emu.service /etc/systemd/system/xeroxgo-kiosk-emu.service
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-emu-ipp.service /etc/systemd/system/xeroxgo-emu-ipp.service
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-emu-snmp.service /etc/systemd/system/xeroxgo-emu-snmp.service
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.socket /etc/systemd/system/xeroxgo-cups-repair.socket
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.service /etc/systemd/system/xeroxgo-cups-repair.service
   sudo install -o root -g root -m 0755 deploy/rpi-os/xeroxgo-printer /usr/local/sbin/xeroxgo-printer
   ```
4. **Restore/verify separate env files (`0600`) and boot defaults:**
   - Ensure `/etc/default/xeroxgo-kiosk` holds `kiosk-demo` physical printer configuration and credentials (restore physical queue/IPP/SNMP if previously pointed at emulator).
   - Ensure `/etc/default/xeroxgo-kiosk-emu` holds `kiosk-emu` emulator configuration and credentials (see `xeroxgo-kiosk-emu.default`).
   ```bash
   sudo ln -sfn /etc/default/xeroxgo-kiosk /etc/default/xeroxgo-kiosk-active
   sudo systemctl daemon-reload
   sudo systemctl enable xeroxgo-kiosk.service xeroxgo-cups-repair.socket
   sudo systemctl disable xeroxgo-kiosk-emu.service xeroxgo-emu-ipp.service xeroxgo-emu-snmp.service
   ```
5. **Physical recalibration requirement:** Because `/var/kiosk/state.db` inventory was previously calibrated against the emulator, **preserve existing DBs and perform proper physical tray recalibration** (via `--refill=<sheets>` or attendant refill after counting physical tray sheets) before returning `kiosk-demo` to customer service.

## Switching Commands

```bash
sudo xeroxgo-printer physical
sudo xeroxgo-printer emulator
sudo xeroxgo-printer status
```

## Interrupted-Switch Recovery

If a switch fails or is interrupted, `/etc/xeroxgo-printer.switching` remains on disk and prevents either kiosk service or the repair helper from starting until resolved. Rerun `sudo xeroxgo-printer physical` or `sudo xeroxgo-printer emulator` after resolving the underlying issue.
