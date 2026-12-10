package printplan

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"xeroxgo/pkg/contracts"
)

const (
	OrientationAuto      = "AUTO"
	OrientationPortrait  = "PORTRAIT"
	OrientationLandscape = "LANDSCAPE"

	ColorModeBW    = "BW"
	ColorModeColor = "COLOR"
)

// Options specifies the print settings used to build a canonical print plan.
type Options struct {
	Copies        int
	Duplex        contracts.DuplexMode
	ColorMode     string
	PageRange     string
	Orientation   string // "AUTO", "PORTRAIT", "LANDSCAPE" (defaults to "AUTO")
	PagesPerSheet int    // 1, 2, 4, 6 (defaults to 1 if <= 0)
}

// Plan represents the canonical, validated print plan for a single document.
// All quantities are expected print-plan values derived from source metadata
// and print options, distinct from observed hardware counters.
type Plan struct {
	SourcePageCount             int
	AllPages                    bool
	SelectedPages               []int // nil when AllPages is true; canonical 1-based sequence otherwise
	SelectedPageCount           int
	PagesPerSheet               int
	Orientation                 string
	ColorMode                   string
	Duplex                      contracts.DuplexMode
	Copies                      int
	ContentSidesPerCopy         int
	PhysicalSheetsPerCopy       int
	ExpectedTotalContentSides   int
	ExpectedTotalPhysicalSheets int
	ExpectedUnusedDuplexBacks   int
}

// ValidatePagesPerSheet validates supported N-up values (1, 2, 4, 6; <= 0 defaults to 1).
func ValidatePagesPerSheet(nup int) (int, error) {
	if nup <= 0 {
		return 1, nil
	}
	switch nup {
	case 1, 2, 4, 6:
		return nup, nil
	default:
		return 0, fmt.Errorf("invalid pages_per_sheet %d: only 1, 2, 4, and 6 are supported", nup)
	}
}

// ValidateOrientation validates supported orientation values ("AUTO", "PORTRAIT", "LANDSCAPE"; empty defaults to "AUTO").
func ValidateOrientation(orientation string) (string, error) {
	norm := strings.ToUpper(strings.TrimSpace(orientation))
	if norm == "" {
		return OrientationAuto, nil
	}
	switch norm {
	case OrientationAuto, OrientationPortrait, OrientationLandscape:
		return norm, nil
	default:
		return "", fmt.Errorf("invalid orientation %q: only AUTO, PORTRAIT, and LANDSCAPE are supported", orientation)
	}
}

// ValidateColorMode validates supported color modes ("BW", "COLOR"; empty defaults to "BW").
func ValidateColorMode(colorMode string) (string, error) {
	norm := strings.ToUpper(strings.TrimSpace(colorMode))
	if norm == "" {
		return ColorModeBW, nil
	}
	switch norm {
	case ColorModeBW, ColorModeColor:
		return norm, nil
	default:
		return "", fmt.Errorf("invalid color_mode %q: only BW and COLOR are supported", colorMode)
	}
}

// ParsePageRange parses and validates custom page ranges like "1-5", "1,3,5", "1-3,7"
// against maxPages. It returns the 1-based page indices in the order specified, deduplicated.
func ParsePageRange(rangeStr string, maxPages int) ([]int, error) {
	rangeStr = strings.TrimSpace(rangeStr)
	if maxPages < 1 {
		return nil, fmt.Errorf("invalid document page count: %d", maxPages)
	}
	if rangeStr == "" || strings.EqualFold(rangeStr, "all") {
		pages := make([]int, maxPages)
		for i := 0; i < maxPages; i++ {
			pages[i] = i + 1
		}
		return pages, nil
	}

	parts := strings.Split(rangeStr, ",")
	var result []int
	seen := make(map[int]bool)

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("empty segment in page range")
		}

		if strings.Contains(part, "-") {
			segs := strings.Split(part, "-")
			if len(segs) != 2 {
				return nil, fmt.Errorf("invalid range syntax %q", part)
			}
			startStr := strings.TrimSpace(segs[0])
			endStr := strings.TrimSpace(segs[1])
			if startStr == "" || endStr == "" {
				return nil, fmt.Errorf("invalid range syntax %q", part)
			}

			start, err := strconv.Atoi(startStr)
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q: %w", startStr, err)
			}
			end, err := strconv.Atoi(endStr)
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q: %w", endStr, err)
			}

			if start < 1 {
				return nil, fmt.Errorf("page number %d is invalid (must be >= 1)", start)
			}
			if start > end {
				return nil, fmt.Errorf("invalid page range %d-%d: start exceeds end", start, end)
			}
			if end > maxPages {
				return nil, fmt.Errorf("page %d in range exceeds document page count of %d", end, maxPages)
			}

			for p := start; p <= end; p++ {
				if !seen[p] {
					seen[p] = true
					result = append(result, p)
				}
			}
		} else {
			p, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("invalid page number %q: %w", part, err)
			}
			if p < 1 {
				return nil, fmt.Errorf("page number %d is invalid (must be >= 1)", p)
			}
			if p > maxPages {
				return nil, fmt.Errorf("page number %d exceeds document page count of %d", p, maxPages)
			}
			if !seen[p] {
				seen[p] = true
				result = append(result, p)
			}
		}
	}

	if len(result) == 0 {
		return nil, errors.New("no pages selected")
	}

	return result, nil
}

// ImposedSides calculates imposed content sides per copy from contentPages and nup
// using overflow-safe ceiling division.
func ImposedSides(contentPages, nup int) (int, error) {
	if contentPages <= 0 {
		return 0, errors.New("content page count must be positive")
	}
	validNup, err := ValidatePagesPerSheet(nup)
	if err != nil {
		return 0, err
	}
	return 1 + (contentPages-1)/validNup, nil
}

// PhysicalSheetsPerCopy computes physical paper sheets per copy from imposedSides and duplex mode.
func PhysicalSheetsPerCopy(imposedSides int, duplex contracts.DuplexMode) (int, error) {
	if imposedSides <= 0 {
		return 0, errors.New("imposed sides must be positive")
	}
	switch duplex {
	case contracts.DuplexSimplex:
		return imposedSides, nil
	case contracts.DuplexLongEdge, contracts.DuplexShortEdge:
		return imposedSides/2 + imposedSides%2, nil
	default:
		return 0, fmt.Errorf("unsupported duplex mode %q", duplex)
	}
}

// CalculatePhysicalSheets computes total physical paper sheets from imposedSides,
// duplex mode, and copy count using canonical XeroxGo accounting rules.
func CalculatePhysicalSheets(imposedSides int, duplex contracts.DuplexMode, copies int) (int, error) {
	if copies <= 0 {
		return 0, errors.New("imposed sides and copies must be positive")
	}
	sheetsPerCopy, err := PhysicalSheetsPerCopy(imposedSides, duplex)
	if err != nil {
		return 0, err
	}
	if sheetsPerCopy > math.MaxInt/copies {
		return 0, errors.New("arithmetic overflow calculating total sheets")
	}
	return sheetsPerCopy * copies, nil
}

// Build validates sourcePageCount and print options and returns the canonical print plan.
// For all-page selection ("" or "all"), AllPages is true and SelectedPages remains nil.
func Build(sourcePageCount int, opts Options) (Plan, error) {
	if sourcePageCount <= 0 {
		return Plan{}, errors.New("source page count must be positive")
	}
	if opts.Copies <= 0 {
		return Plan{}, fmt.Errorf("copies must be at least 1, got %d", opts.Copies)
	}
	nup, err := ValidatePagesPerSheet(opts.PagesPerSheet)
	if err != nil {
		return Plan{}, err
	}
	orientation, err := ValidateOrientation(opts.Orientation)
	if err != nil {
		return Plan{}, err
	}
	colorMode, err := ValidateColorMode(opts.ColorMode)
	if err != nil {
		return Plan{}, err
	}

	trimmedRange := strings.TrimSpace(opts.PageRange)
	allPages := trimmedRange == "" || strings.EqualFold(trimmedRange, "all")
	var selectedPages []int
	selectedCount := sourcePageCount
	if !allPages {
		selectedPages, err = ParsePageRange(trimmedRange, sourcePageCount)
		if err != nil {
			return Plan{}, fmt.Errorf("invalid page range %q: %w", trimmedRange, err)
		}
		selectedCount = len(selectedPages)
	}

	contentSidesPerCopy, err := ImposedSides(selectedCount, nup)
	if err != nil {
		return Plan{}, err
	}
	sheetsPerCopy, err := PhysicalSheetsPerCopy(contentSidesPerCopy, opts.Duplex)
	if err != nil {
		return Plan{}, err
	}
	if contentSidesPerCopy > math.MaxInt/opts.Copies {
		return Plan{}, errors.New("arithmetic overflow calculating total content sides")
	}
	if sheetsPerCopy > math.MaxInt/opts.Copies {
		return Plan{}, errors.New("arithmetic overflow calculating total sheets")
	}

	unusedBacks := 0
	if opts.Duplex != contracts.DuplexSimplex && contentSidesPerCopy%2 != 0 {
		unusedBacks = opts.Copies
	}

	return Plan{
		SourcePageCount:             sourcePageCount,
		AllPages:                    allPages,
		SelectedPages:               selectedPages,
		SelectedPageCount:           selectedCount,
		PagesPerSheet:               nup,
		Orientation:                 orientation,
		ColorMode:                   colorMode,
		Duplex:                      opts.Duplex,
		Copies:                      opts.Copies,
		ContentSidesPerCopy:         contentSidesPerCopy,
		PhysicalSheetsPerCopy:       sheetsPerCopy,
		ExpectedTotalContentSides:   contentSidesPerCopy * opts.Copies,
		ExpectedTotalPhysicalSheets: sheetsPerCopy * opts.Copies,
		ExpectedUnusedDuplexBacks:   unusedBacks,
	}, nil
}
