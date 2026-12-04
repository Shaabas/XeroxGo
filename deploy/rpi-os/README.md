# XeroxGo Raspberry Pi Deployment & Printer Switching

This directory contains the systemd unit, environment defaults, and safe printer-switching utility for the Raspberry Pi `kiosk-demo` installation.

## Files

- `xeroxgo-kiosk.service`: Systemd unit for `/home/xg1/xeroxgo-kiosk`, preserving `/dev/fb0` (optional when headless via `-/dev/fb0`), `/dev/tty1` keypad access, and `/var/kiosk` state. Passes `--cups-printer`, `--native-ipp-uri`, `--snmp-target`, and `--snmp-port`, and enforces `ConditionPathExists=!/etc/xeroxgo-printer.switching`.
- `xeroxgo-kiosk.default`: Default `/etc/default/xeroxgo-kiosk` template for the physical HP LaserJet Tank 1020w (`HPTankTest`, `ipp://10.42.0.210:631/ipp/print`, SNMP `10.42.0.210:161`).
- `xeroxgo-printer`: Safe switching utility (`emulator`, `physical <sheets>`, `status`).
- `xeroxgo_printer_test.sh`: Focused shell test suite for `xeroxgo-printer`.

## Printer Switching Commands

```bash
sudo xeroxgo-printer emulator
sudo xeroxgo-printer physical <sheets>
sudo xeroxgo-printer status
```

- `emulator` validates the isolated HP emulator (`XeroxGoHP1020wEmu`, `ipp://localhost:18631/ipp/print`, SNMP `127.0.0.1:1161`) as `xg1`, requires canonical `HEALTHY / IDLE` telemetry, reads its live SNMP paper inventory, stops `xeroxgo-kiosk.service` gracefully, rechecks durable SQLite and CUPS state, sets `/etc/xeroxgo-printer.switching`, updates `/etc/default/xeroxgo-kiosk` atomically (preserving secrets), calibrates `/var/kiosk/state.db` via `--refill`, clears the interlock, restarts `xeroxgo-kiosk.service`, and verifies `MainPID` process arguments.
- `physical <sheets>` verifies live physical IPP and SNMP reachability and switches back to `HPTankTest` with an explicit integer sheet count (`0..150`).
- `status` is strictly read-only.

## Interrupted-Switch Recovery

If a switch fails or is interrupted after stopping the daemon (for example due to calibration failure or power loss), `/etc/xeroxgo-printer.switching` remains on disk and prevents `xeroxgo-kiosk.service` from starting with inconsistent configuration or inventory. To recover safely, resolve the underlying cause and rerun:

```bash
sudo xeroxgo-printer emulator
# or:
sudo xeroxgo-printer physical <sheets>
```

## Restricted CUPS Jam Repair Helper

To allow the unprivileged `xg1` kiosk daemon (`NoNewPrivileges=true`, `ProtectSystem=strict`) to clear a retained `media-jam-error` from local CUPS `printer-state-reasons` after physical recovery is independently verified, install the root-owned helper and systemd socket:

1. Build the ARM64 helper binary from repository root:
   ```bash
   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o /tmp/xeroxgo-cups-repair-helper ./kiosk-daemon/cmd/cups-repair-helper
   ```
2. Install binary and systemd units as `root`:
   ```bash
   sudo install -o root -g root -m 0755 /tmp/xeroxgo-cups-repair-helper /usr/local/sbin/xeroxgo-cups-repair-helper
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.socket /etc/systemd/system/xeroxgo-cups-repair.socket
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-cups-repair.service /etc/systemd/system/xeroxgo-cups-repair.service
   sudo install -o root -g root -m 0644 deploy/rpi-os/xeroxgo-kiosk.service /etc/systemd/system/xeroxgo-kiosk.service
   ```
3. Enable and start the socket (the service activates on demand):
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now xeroxgo-cups-repair.socket
   ```

The socket `/run/xeroxgo-cups-repair/repair.sock` is owned by `xg1:xg1` (`0660`). The helper resolves the permitted CUPS queue solely from root-owned `/etc/default/xeroxgo-kiosk` (`XEROXGO_CUPS_PRINTER`), accepts only `remove_retained_media_jam`, verifies local idle/empty-queue/reason-set preconditions before mutation, removes only `media-jam-error`, and verifies the post-repair CUPS state.
