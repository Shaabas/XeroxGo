package main

import (
	"errors"
	"flag"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xeroxgo/kiosk-daemon/internal/ui"
)

const defaultTime = "2026-01-01T10:30:00+05:30"

// time.Parse also accepts several non-RFC3339 forms, including single-digit
// hours and out-of-range numeric offsets.
var timestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

var sizes = map[string]image.Point{
	"1920x1080": {X: 1920, Y: 1080},
	"1366x768":  {X: 1366, Y: 768},
	"1280x720":  {X: 1280, Y: 720},
	"1024x768":  {X: 1024, Y: 768},
	"2560x1440": {X: 2560, Y: 1440},
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ui-preview:", err)
		os.Exit(1)
	}
}

func run(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("ui-preview", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	screen := flags.String("screen", "all", "screen group (all, idle, pin, payment, downloading, printing, completed, error)")
	variant := flags.String("variant", "", "fixture name without .png (requires a specific screen)")
	size := flags.String("size", "1920x1080", "resolution (1920x1080, 1366x768, 1280x720, 1024x768, 2560x1440)")
	out := flags.String("out", "./ui-previews", "output directory (matching files are replaced)")
	pin := flags.String("pin", "", "custom synthetic PIN of zero to four ASCII digits (requires --screen pin)")
	timestamp := flags.String("time", defaultTime, "fixed RFC3339 display timestamp")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(output)
			fmt.Fprintln(output, "Usage: ui-preview [flags]")
			flags.PrintDefaults()
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional argument %q", flags.Arg(0))
	}
	dimensions, ok := sizes[*size]
	if !ok {
		return fmt.Errorf("unsupported --size %q", *size)
	}
	if !timestampPattern.MatchString(*timestamp) {
		return fmt.Errorf("invalid --time %q: expected an RFC3339 timestamp", *timestamp)
	}
	at, err := time.Parse(time.RFC3339, *timestamp)
	if err != nil {
		return fmt.Errorf("invalid --time: %w", err)
	}
	// Go may associate a numeric offset with time.Local. Freeze the parsed
	// offset so formatting is independent of the machine's time zone.
	_, offset := at.Zone()
	at = at.In(time.FixedZone("", offset))

	if strings.TrimSpace(*out) == "" {
		return errors.New("--out must be a nonempty directory path")
	}
	var customPIN, variantSet bool
	flags.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "pin":
			customPIN = true
		case "variant":
			variantSet = true
		}
	})
	if customPIN && variantSet {
		return errors.New("--pin cannot be combined with --variant")
	}
	fixtures, err := selectFixtures(*screen, *variant, *pin, customPIN)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(*out, 0755); err != nil {
		return fmt.Errorf("create output directory %q: %w", *out, err)
	}
	ui.ConfigureTarget(ui.FramebufferGeometry{Width: dimensions.X, Height: dimensions.Y, BitsPerPixel: 32})
	frame := image.NewRGBA(image.Rectangle{Max: dimensions})
	for _, entry := range fixtures {
		filename := entry.name + ".png"
		if err := ui.RenderPreviewTo(frame, entry.state, at); err != nil {
			return fmt.Errorf("render %s: %w", filename, err)
		}
		if err := ui.FilePreviewSink(filepath.Join(*out, filename))(frame); err != nil {
			return fmt.Errorf("write %s: %w", filename, err)
		}
		fmt.Fprintln(output, filename)
	}
	fmt.Fprintf(output, "Generated %d PNG preview(s).\n", len(fixtures))
	return nil
}

func selectFixtures(screen, variant, pin string, customPIN bool) ([]fixture, error) {
	if customPIN {
		if screen != "pin" {
			return nil, errors.New("--pin requires --screen pin")
		}
		if len(pin) > 4 || strings.Trim(pin, "0123456789") != "" {
			return nil, errors.New("--pin must contain zero to four ASCII digits")
		}
		return []fixture{{"pin-custom", pinState(pin)}}, nil
	}
	if screen == "all" && variant != "" {
		return nil, errors.New("--variant requires a specific --screen")
	}

	var selected []fixture
	for _, group := range previewFixtures() {
		if screen != "all" && screen != group.name {
			continue
		}
		if variant == "" {
			selected = append(selected, group.fixtures...)
			continue
		}
		for _, entry := range group.fixtures {
			if entry.name == variant {
				return []fixture{entry}, nil
			}
		}
		return nil, fmt.Errorf("unknown --variant %q for screen %q", variant, screen)
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("unknown --screen %q", screen)
	}
	return selected, nil
}
