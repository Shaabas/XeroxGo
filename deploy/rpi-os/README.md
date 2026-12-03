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
