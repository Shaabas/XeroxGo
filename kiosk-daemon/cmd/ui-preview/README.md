# Native kiosk UI preview CLI

Run from the repository root. The preview command uses the production Go renderer and saves PNGs directly. Open the files in an image viewer to review them. It needs no kiosk daemon, framebuffer, cloud connection, database, or printer.

```sh
# All 23 previews at 1920x1080
go run ./kiosk-daemon/cmd/ui-preview

# All variants in one screen group
go run ./kiosk-daemon/cmd/ui-preview --screen pin

# One specific fixture (use its filename stem)
go run ./kiosk-daemon/cmd/ui-preview --screen payment --variant payment-active

# One custom PIN preview at 1280x720
go run ./kiosk-daemon/cmd/ui-preview --screen pin --pin 0123 --size 1280x720 --out /tmp/xeroxgo-previews

# Set the header clock explicitly
go run ./kiosk-daemon/cmd/ui-preview --screen completed --time 2026-02-14T16:20:00+05:30
```

The screen groups are `all`, `idle`, `pin`, `payment`, `downloading`, `printing`, `completed`, and `error`. Supported sizes are `1920x1080`, `1366x768`, `1280x720`, `1024x768`, and `2560x1440`. Use `--pin` with `--screen pin` and omit `--variant`. Custom PINs take zero to four ASCII digits and render as `pin-custom.png`.

The command creates the output directory if needed. The default is `./ui-previews`, relative to the current directory. Existing files with matching filenames are replaced. The header clock uses a fixed timestamp of `2026-01-01T10:30:00+05:30` unless overridden with `--time`.

The fixtures contain synthetic data. Use only synthetic custom PINs. All sample QR payloads use the reserved `.invalid` domain, including the demo checkout preview.

`payment-terminal-error` is a synthetic renderer-only diagnostic fixture for terminal error branch coverage. Production checkout expiration returns to idle.
