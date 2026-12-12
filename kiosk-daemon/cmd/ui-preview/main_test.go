package main

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"xeroxgo/kiosk-daemon/internal/ui"
)

func TestAllFixturesRender(t *testing.T) {
	wantModes := map[ui.ScreenMode]bool{
		ui.ModeIdle: true, ui.ModePINEntry: true, ui.ModePaymentPending: true,
		ui.ModeDownloading: true, ui.ModePrinting: true, ui.ModeCompleted: true, ui.ModeError: true,
	}
	var filenames []string
	seen := make(map[string]bool)
	for _, group := range previewFixtures() {
		for _, entry := range group.fixtures {
			if err := entry.state.Validate(); err != nil {
				t.Fatalf("%s: %v", entry.name, err)
			}
			if seen[entry.name] {
				t.Fatalf("duplicate fixture %q", entry.name)
			}
			seen[entry.name] = true
			filenames = append(filenames, entry.name+".png")
			delete(wantModes, entry.state.Mode)

			checkQR := entry.state.Mode == ui.ModeIdle || entry.state.Mode == ui.ModePINEntry || entry.name == "payment-active"
			if checkQR != (entry.state.QRContent != "") {
				t.Errorf("%s: unexpected QR presence", entry.name)
			}
			if checkQR {
				payload, err := url.Parse(entry.state.QRContent)
				if err != nil || payload.Scheme != "https" || !strings.HasSuffix(payload.Hostname(), ".invalid") ||
					payload.User != nil || payload.RawQuery != "" || payload.Fragment != "" {
					t.Fatalf("%s has a non-synthetic QR payload: %q", entry.name, entry.state.QRContent)
				}
				if entry.name == "payment-active" && payload.Path != "/pay/preview-token" {
					t.Errorf("checkout path = %q", payload.Path)
				}
			}
			if (entry.state.Mode == ui.ModeIdle || entry.state.Mode == ui.ModePINEntry) && entry.state.TransitionFrom != -1 {
				t.Errorf("%s should have a static advertisement", entry.name)
			}
		}
	}
	if len(filenames) != 23 || len(wantModes) != 0 {
		t.Fatalf("got %d fixtures, missing modes %v", len(filenames), wantModes)
	}

	out := filepath.Join(t.TempDir(), "nested", "previews")
	var report bytes.Buffer
	if err := run([]string{"--out", out}, &report); err != nil {
		t.Fatal(err)
	}
	wantReport := strings.Join(filenames, "\n") + "\nGenerated 23 PNG preview(s).\n"
	if report.String() != wantReport {
		t.Fatalf("unexpected CLI report:\n%s", report.String())
	}
	files, err := os.ReadDir(out)
	if err != nil || len(files) != 23 {
		t.Fatalf("output files = %d, error = %v", len(files), err)
	}
	for _, name := range filenames {
		file, err := os.Open(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		frame, err := png.Decode(file)
		file.Close()
		if err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		if frame.Bounds() != image.Rect(0, 0, 1920, 1080) {
			t.Errorf("%s: dimensions %v", name, frame.Bounds())
		}
	}
}

func TestSelectFixtures(t *testing.T) {
	for _, tt := range []struct {
		screen, variant, pin string
		custom               bool
		names                []string
	}{
		{screen: "pin", names: []string{"pin-empty", "pin-partial", "pin-complete", "pin-verifying", "pin-invalid"}},
		{screen: "payment", variant: "payment-active", names: []string{"payment-active"}},
		{screen: "completed", variant: "completed", names: []string{"completed"}},
		{screen: "pin", custom: true, pin: "0123", names: []string{"pin-custom"}},
		{screen: "pin", custom: true, names: []string{"pin-custom"}},
	} {
		selected, err := selectFixtures(tt.screen, tt.variant, tt.pin, tt.custom)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range selected {
			names = append(names, entry.name)
			if tt.custom && (entry.state.PINDigits != tt.pin || entry.state.QRContent != portalURL) {
				t.Errorf("unexpected custom PIN fixture: %+v", entry.state)
			}
		}
		if !reflect.DeepEqual(names, tt.names) {
			t.Errorf("screen %q variant %q: got %v, want %v", tt.screen, tt.variant, names, tt.names)
		}
	}
}

func TestOtherResolutions(t *testing.T) {
	for _, tt := range []struct {
		size          string
		width, height int
	}{
		{"1366x768", 1366, 768}, {"1280x720", 1280, 720}, {"1024x768", 1024, 768}, {"2560x1440", 2560, 1440},
	} {
		t.Run(tt.size, func(t *testing.T) {
			out := t.TempDir()
			if err := run([]string{"--screen", "pin", "--pin=", "--size", tt.size, "--out", out}, io.Discard); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(filepath.Join(out, "pin-custom.png"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			cfg, err := png.DecodeConfig(file)
			if err != nil || cfg.Width != tt.width || cfg.Height != tt.height {
				t.Fatalf("PNG configuration = %+v, error = %v", cfg, err)
			}
		})
	}
}

func TestDeterministicPNGAndTimestamp(t *testing.T) {
	out := t.TempDir()
	render := func(timestamp string) []byte {
		t.Helper()
		args := []string{"--screen", "payment", "--variant", "payment-active", "--out", out}
		if timestamp != "" {
			args = append(args, "--time", timestamp)
		}
		if err := run(args, io.Discard); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(out, "payment-active.png"))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	first := render("")
	if again := render(defaultTime); !bytes.Equal(first, again) {
		t.Fatal("same timestamp did not produce identical PNG bytes")
	}
	if later := render("2026-01-02T10:31:00+05:30"); bytes.Equal(first, later) {
		t.Fatal("changing the timestamp did not change the PNG")
	}
}

func TestInvalidArguments(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--unknown"}, "flag provided but not defined"},
		{[]string{"--screen"}, "needs an argument"},
		{[]string{"completed"}, "positional argument"},
		{[]string{"--size", "800x600"}, "unsupported --size"},
		{[]string{"--screen", "status"}, "unknown --screen"},
		{[]string{"--screen", "pin", "--variant", "payment-active"}, "unknown --variant"},
		{[]string{"--variant", "pin-empty"}, "requires a specific --screen"},
		{[]string{"--screen", "pin", "--pin", "12345"}, "ASCII digits"},
		{[]string{"--screen", "pin", "--pin", "١٢"}, "ASCII digits"},
		{[]string{"--screen", "pin", "--pin", "1a"}, "ASCII digits"},
		{[]string{"--pin", "1234"}, "requires --screen pin"},
		{[]string{"--screen", "pin", "--pin=", "--variant="}, "cannot be combined"},
		{[]string{"--screen", "pin", "--pin", "1234", "--variant", "pin-empty"}, "cannot be combined"},
		{[]string{"--time", "tomorrow"}, "invalid --time"},
		{[]string{"--time", "2026-02-30T10:30:00Z"}, "invalid --time"},
		{[]string{"--time", "2026-01-01T10:30:00+24:00"}, "invalid --time"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "untouched")
			args := append([]string{"--out", out}, tt.args...)
			err := run(args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("invalid arguments touched output directory: %v", err)
			}
		})
	}
}

func TestOutputErrors(t *testing.T) {
	out := t.TempDir()
	blocker := filepath.Join(out, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--screen", "completed", "--out", blocker}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "create output directory") {
		t.Fatalf("directory error = %v", err)
	}
	if err := os.Mkdir(filepath.Join(out, "completed.png"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--screen", "completed", "--out", out}, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "write completed.png") {
		t.Fatalf("write error = %v", err)
	}
	files, err := os.ReadDir(out)
	if err != nil || len(files) != 2 {
		t.Fatalf("output failure left temporary files: %v (%v)", files, err)
	}
}

func TestHelp(t *testing.T) {
	var report bytes.Buffer
	if err := run([]string{"--help"}, &report); err != nil || !strings.Contains(report.String(), "Usage: ui-preview") {
		t.Fatalf("help = %q, error = %v", report.String(), err)
	}
}

func TestCorrectedFixtureStates(t *testing.T) {
	fixtures, err := selectFixtures("all", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	states := make(map[string]ui.ScreenState)
	for _, entry := range fixtures {
		states[entry.name] = entry.state
	}

	pin := states["pin-invalid"]
	if pin.PINDigits != "" || pin.PINError != "Invalid or expired PIN. Please try again." {
		t.Errorf("invalid PIN fixture must clear the PIN and preserve the error, got digits %q and error %q",
			pin.PINDigits, pin.PINError)
	}
	release := states["payment-release-failed"]
	if !release.PrintReleaseFailed || release.SessionID == "" || release.TimeoutSeconds <= 0 {
		t.Errorf("release failure fixture must show a session countdown, got %+v", release)
	}
	if progress := states["downloading-progress"].ProgressPercent; progress != 50 {
		t.Errorf("download fixture progress = %d, want 50", progress)
	}
}
