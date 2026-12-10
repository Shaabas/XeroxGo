package pdf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"xeroxgo/pkg/contracts"
)

type NormalizedResult struct {
	TotalPages     int
	TotalSheets    int
	PaddedPages    int
	SHA256Checksum string
}

// NormalizeOptions specifies the parameters for normalizing a PDF print job.
type NormalizeOptions struct {
	Copies        int
	Duplex        contracts.DuplexMode
	ColorMode     string
	PageRange     string
	Orientation   string // "AUTO", "PORTRAIT", "LANDSCAPE" (defaults to "AUTO")
	PagesPerSheet int    // 1, 2, 4, 6 (defaults to 1 if <= 0)
}

var pdfToPDFCandidates = []string{
	"/usr/lib/cups/filter/pdftopdf",
	"/usr/libexec/cups/filter/pdftopdf",
	"pdftopdf",
}

// FindPDFToPDF locates the pdftopdf filter executable on the host system.
func FindPDFToPDF() (string, error) {
	for _, c := range pdfToPDFCandidates {
		if filepath.IsAbs(c) {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				return c, nil
			}
		} else {
			if p, err := exec.LookPath(c); err == nil {
				return p, nil
			}
		}
	}
	return "", errors.New("pdftopdf executable not found in standard CUPS filter locations")
}

// isPDFLandscape inspects the first page of the PDF to determine if its orientation is landscape (width > height).
func isPDFLandscape(ctx context.Context, pdfPath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "pdfinfo", "-f", "1", "-l", "1", pdfPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("pdfinfo failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	lines := strings.Split(string(out), "\n")
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "Page") && strings.Contains(l, "size:") {
			parts := strings.Fields(l)
			for i, p := range parts {
				if p == "size:" && i+3 < len(parts) {
					w, errW := strconv.ParseFloat(parts[i+1], 64)
					h, errH := strconv.ParseFloat(parts[i+3], 64)
					if errW == nil && errH == nil {
						return w > h, nil
					}
				}
			}
		}
	}
	return false, errors.New("unable to determine page size from pdfinfo")
}

// ImposePDF executes N-up imposition and orientation normalization on an input PDF using pdftopdf.
// Supported N-up values: 1, 2, 4, 6.
// Supported orientations: "AUTO", "PORTRAIT", "LANDSCAPE".
func ImposePDF(ctx context.Context, inputPath, outputPath string, nup int, orientation string) error {
	if ctx == nil {
		return errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if nup <= 0 {
		nup = 1
	}
	if nup != 1 && nup != 2 && nup != 4 && nup != 6 {
		return fmt.Errorf("invalid pages_per_sheet %d: only 1, 2, 4, and 6 are supported", nup)
	}

	orientation = strings.ToUpper(strings.TrimSpace(orientation))
	if orientation == "" {
		orientation = "AUTO"
	}
	if orientation != "AUTO" && orientation != "PORTRAIT" && orientation != "LANDSCAPE" {
		return fmt.Errorf("invalid orientation %q: only AUTO, PORTRAIT, and LANDSCAPE are supported", orientation)
	}

	bin, err := FindPDFToPDF()
	if err != nil {
		return fmt.Errorf("pdftopdf required for imposition: %w", err)
	}

	optsSlice := []string{"media=A4", fmt.Sprintf("number-up=%d", nup)}
	switch orientation {
	case "LANDSCAPE":
		optsSlice = append(optsSlice, "orientation-requested=4")
	case "PORTRAIT":
		optsSlice = append(optsSlice, "orientation-requested=3")
	}
	optionsStr := strings.Join(optsSlice, " ")

	outFile, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("failed to create imposition output file: %w", err)
	}
	defer outFile.Close()

	// pdftopdf <job-id> <user> <title> <copies> "<options>" [filename]
	cmd := exec.CommandContext(ctx, bin, "1", "xeroxgo", "imposition", "1", optionsStr, inputPath)
	cmd.Stdout = outFile
	var errBuf strings.Builder
	cmd.Stderr = &errBuf

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("pdftopdf imposition failed: %s: %w", strings.TrimSpace(errBuf.String()), err)
	}

	return nil
}

// ParsePageRange parses and validates custom page ranges like "1-5", "1,3,5", "1-3,7"
// against the maximum available pages in the document.
// It returns the 1-based page indices in the order specified, deduplicated.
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

// ExtractPageRange extracts a subset of pages into outputPath using qpdf,
// preserving the exact requested page order.
func ExtractPageRange(ctx context.Context, inputPath, outputPath string, pages []int) error {
	if ctx == nil {
		return errors.New("context must not be nil")
	}
	if len(pages) == 0 {
		return errors.New("pages slice must not be empty")
	}

	pageStrs := make([]string, len(pages))
	for i, p := range pages {
		pageStrs[i] = strconv.Itoa(p)
	}
	rangeArg := strings.Join(pageStrs, ",")

	cmd := exec.CommandContext(ctx, "qpdf", inputPath, "--pages", inputPath, rangeArg, "--", outputPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("qpdf page extraction failed: %s: %w", strings.TrimSpace(string(out)), err)
	}

	return nil
}

func NormalizeAndCount(
	ctx context.Context,
	inputPath, outputPath string,
	copies int,
	duplex contracts.DuplexMode,
) (*NormalizedResult, error) {
	return NormalizeAndCountWithOptions(ctx, inputPath, outputPath, NormalizeOptions{
		Copies:    copies,
		Duplex:    duplex,
		ColorMode: "BW",
	})
}

// NormalizeAndCountMode normalizes an input PDF and counts its pages and physical sheets,
// supporting both monochrome ("BW") and full-color ("COLOR") color spaces.
func NormalizeAndCountMode(
	ctx context.Context,
	inputPath, outputPath string,
	copies int,
	duplex contracts.DuplexMode,
	colorMode string,
) (*NormalizedResult, error) {
	return NormalizeAndCountWithOptions(ctx, inputPath, outputPath, NormalizeOptions{
		Copies:    copies,
		Duplex:    duplex,
		ColorMode: colorMode,
	})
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
		return 0, fmt.Errorf("unsupported pages_per_sheet value: %d", nup)
	}
}

// ImposedSides calculates imposed output sides from contentPages and nup using overflow-safe ceiling division.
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

// CalculatePhysicalSheets computes physical paper sheets from imposed sides,
// duplex mode, and copy count using canonical XeroxGo accounting rules.
func CalculatePhysicalSheets(imposedSides int, duplex contracts.DuplexMode, copies int) (int, error) {
	if imposedSides <= 0 || copies <= 0 {
		return 0, errors.New("imposed sides and copies must be positive")
	}
	var sheetsPerCopy int
	switch duplex {
	case contracts.DuplexSimplex:
		sheetsPerCopy = imposedSides
	case contracts.DuplexLongEdge, contracts.DuplexShortEdge:
		sheetsPerCopy = imposedSides/2 + imposedSides%2
	default:
		return 0, fmt.Errorf("unsupported duplex mode %q", duplex)
	}
	if sheetsPerCopy > math.MaxInt/copies {
		return 0, errors.New("arithmetic overflow calculating total sheets")
	}
	return sheetsPerCopy * copies, nil
}

// EstimateRequiredSheets calculates required physical sheets from a verified
// source PDF page count and print options without invoking subprocesses.
func EstimateRequiredSheets(rawTotalPages int, opts NormalizeOptions) (int, error) {
	if rawTotalPages <= 0 {
		return 0, errors.New("source page count must be positive")
	}
	contentPages := rawTotalPages
	if trimmedRange := strings.TrimSpace(opts.PageRange); trimmedRange != "" && !strings.EqualFold(trimmedRange, "all") {
		selectedPages, err := ParsePageRange(trimmedRange, rawTotalPages)
		if err != nil {
			return 0, fmt.Errorf("invalid page range %q: %w", trimmedRange, err)
		}
		contentPages = len(selectedPages)
	}
	imposedSides, err := ImposedSides(contentPages, opts.PagesPerSheet)
	if err != nil {
		return 0, err
	}
	return CalculatePhysicalSheets(imposedSides, opts.Duplex, opts.Copies)
}

// NormalizeAndCountWithOptions normalizes an input PDF according to options,
// supporting custom page ranges, duplex blank padding, and physical sheet calculations.
func NormalizeAndCountWithOptions(
	ctx context.Context,
	inputPath, outputPath string,
	opts NormalizeOptions,
) (*NormalizedResult, error) {
	// Step 1: Validate arguments and filesystem paths
	if ctx == nil {
		return nil, errors.New("context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inputPath == "" {
		return nil, errors.New("inputPath must not be empty")
	}
	if outputPath == "" {
		return nil, errors.New("outputPath must not be empty")
	}
	if opts.Copies < 1 {
		return nil, fmt.Errorf("copies must be at least 1, got %d", opts.Copies)
	}

	nup := opts.PagesPerSheet
	if nup <= 0 {
		nup = 1
	}
	if nup != 1 && nup != 2 && nup != 4 && nup != 6 {
		return nil, fmt.Errorf("invalid pages_per_sheet %d: only 1, 2, 4, and 6 are supported", nup)
	}

	orientation := strings.ToUpper(strings.TrimSpace(opts.Orientation))
	if orientation == "" {
		orientation = "AUTO"
	}
	if orientation != "AUTO" && orientation != "PORTRAIT" && orientation != "LANDSCAPE" {
		return nil, fmt.Errorf("invalid orientation %q: only AUTO, PORTRAIT, and LANDSCAPE are supported", opts.Orientation)
	}

	switch opts.Duplex {
	case contracts.DuplexSimplex, contracts.DuplexLongEdge, contracts.DuplexShortEdge:
	default:
		return nil, fmt.Errorf("invalid duplex mode: %q", opts.Duplex)
	}

	inputInfo, err := os.Stat(inputPath)
	if err != nil {
		return nil, fmt.Errorf("input file stat failed: %w", err)
	}
	if !inputInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("input path is not a regular file: %s", inputPath)
	}

	absInput, err := filepath.Abs(inputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve absolute input path: %w", err)
	}
	absOutput, err := filepath.Abs(outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve absolute output path: %w", err)
	}

	if filepath.Clean(absInput) == filepath.Clean(absOutput) {
		return nil, errors.New("input and output paths identify the same file")
	}

	if outputInfo, err := os.Stat(outputPath); err == nil {
		if os.SameFile(inputInfo, outputInfo) {
			return nil, errors.New("input and output paths identify the same file")
		}
	}

	if err := ValidateUnencryptedPDF(ctx, inputPath); err != nil {
		return nil, err
	}

	// Step 3: Count raw pages of input PDF
	cmdRawPages := exec.CommandContext(ctx, "qpdf", "--show-npages", inputPath)
	outRawPages, errRawPages := cmdRawPages.CombinedOutput()
	if errRawPages != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to count pages of input PDF: %s: %w", strings.TrimSpace(string(outRawPages)), errRawPages)
	}
	rawTotalPages, err := strconv.Atoi(strings.TrimSpace(string(outRawPages)))
	if err != nil || rawTotalPages <= 0 {
		return nil, fmt.Errorf("invalid raw page count %q: %w", strings.TrimSpace(string(outRawPages)), err)
	}

	// Step 4: Handle page range selection
	workingInputPath := inputPath
	contentPages := rawTotalPages

	if trimmedRange := strings.TrimSpace(opts.PageRange); trimmedRange != "" && !strings.EqualFold(trimmedRange, "all") {
		selectedPages, err := ParsePageRange(trimmedRange, rawTotalPages)
		if err != nil {
			return nil, fmt.Errorf("invalid page range %q: %w", trimmedRange, err)
		}

		// Check if extraction is needed (subset of pages or reordered)
		needsExtraction := len(selectedPages) != rawTotalPages
		if !needsExtraction {
			for i, p := range selectedPages {
				if p != i+1 {
					needsExtraction = true
					break
				}
			}
		}

		if needsExtraction {
			tmpExtracted, err := os.CreateTemp("", "xeroxgo_range_*.pdf")
			if err != nil {
				return nil, fmt.Errorf("failed to create temp file for page extraction: %w", err)
			}
			tmpExtractedName := tmpExtracted.Name()
			_ = tmpExtracted.Close()
			defer os.Remove(tmpExtractedName)

			if err := ExtractPageRange(ctx, inputPath, tmpExtractedName, selectedPages); err != nil {
				return nil, fmt.Errorf("failed to extract selected pages: %w", err)
			}
			workingInputPath = tmpExtractedName
		}
		contentPages = len(selectedPages)
	}

	// Step 5: Apply N-Up imposition and explicit orientation if requested
	imposedSides := contentPages
	if nup > 1 || orientation != "AUTO" {
		tmpImposed, err := os.CreateTemp("", "xeroxgo_imposed_*.pdf")
		if err != nil {
			return nil, fmt.Errorf("failed to create temp file for imposition: %w", err)
		}
		tmpImposedName := tmpImposed.Name()
		_ = tmpImposed.Close()
		defer os.Remove(tmpImposedName)

		if err := ImposePDF(ctx, workingInputPath, tmpImposedName, nup, orientation); err != nil {
			return nil, fmt.Errorf("imposition failed: %w", err)
		}

		// Count pages of imposed PDF
		cmdImposedPages := exec.CommandContext(ctx, "qpdf", "--show-npages", tmpImposedName)
		outImposedPages, errImposedPages := cmdImposedPages.CombinedOutput()
		if errImposedPages != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("failed to count pages of imposed PDF: %s: %w", strings.TrimSpace(string(outImposedPages)), errImposedPages)
		}
		actualImposedPages, err := strconv.Atoi(strings.TrimSpace(string(outImposedPages)))
		if err != nil || actualImposedPages <= 0 {
			return nil, fmt.Errorf("invalid imposed page count %q: %w", strings.TrimSpace(string(outImposedPages)), err)
		}

		expectedImposedPages, err := ImposedSides(contentPages, nup)
		if err != nil {
			return nil, err
		}
		if actualImposedPages != expectedImposedPages {
			return nil, fmt.Errorf("imposed page count mismatch: expected %d (from %d content pages / %d-up), got %d", expectedImposedPages, contentPages, nup, actualImposedPages)
		}

		workingInputPath = tmpImposedName
		imposedSides = actualImposedPages
	}

	// Step 6: Determine duplex blank padding requirement
	// In duplex mode, odd-page imposed sheets must end on an even boundary so that
	// subsequent copies begin on a fresh physical sheet and the last sheet has a blank back.
	needsDuplexPadding := (opts.Duplex != contracts.DuplexSimplex) && (imposedSides%2 != 0)

	// Step 7: Normalize the PDF with Ghostscript
	colorStrategy := "-sColorConversionStrategy=Gray"
	processModel := "-dProcessColorModel=/DeviceGray"
	if strings.ToUpper(strings.TrimSpace(opts.ColorMode)) == "COLOR" {
		colorStrategy = "-sColorConversionStrategy=LeaveColorUnchanged"
		processModel = "-dProcessColorModel=/DeviceRGB"
	}

	gsArgs := []string{
		"-dSAFER",
		"-sDEVICE=pdfwrite",
		"-dCompatibilityLevel=1.7",
		"-dPDFSETTINGS=/prepress",
		colorStrategy,
		processModel,
	}

	isLandscape := false
	if nup > 1 || orientation != "AUTO" {
		if land, err := isPDFLandscape(ctx, workingInputPath); err == nil {
			isLandscape = land
		}
	}

	if isLandscape {
		gsArgs = append(gsArgs,
			"-dDEVICEWIDTHPOINTS=842",
			"-dDEVICEHEIGHTPOINTS=595",
			"-dFIXEDMEDIA",
			"-dPDFFitPage",
		)
	} else {
		gsArgs = append(gsArgs,
			"-sPAPERSIZE=a4",
			"-dFIXEDMEDIA",
			"-dPDFFitPage",
		)
	}

	gsArgs = append(gsArgs,
		"-dNOPAUSE",
		"-dQUIET",
		"-dBATCH",
		"-sOutputFile="+outputPath,
		workingInputPath,
	)
	if needsDuplexPadding {
		gsArgs = append(gsArgs, "-c", "showpage")
	}

	cmdGS := exec.CommandContext(ctx, "gs", gsArgs...)
	outGS, errGS := cmdGS.CombinedOutput()
	if errGS != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("ghostscript normalization failed: %s: %w", strings.TrimSpace(string(outGS)), errGS)
	}

	// Step 8: Verify output page count
	cmdPages := exec.CommandContext(ctx, "qpdf", "--show-npages", outputPath)
	var stdoutPages, stderrPages strings.Builder
	cmdPages.Stdout = &stdoutPages
	cmdPages.Stderr = &stderrPages
	if err := cmdPages.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("qpdf --show-npages failed: %s: %w", strings.TrimSpace(stderrPages.String()), err)
	}

	actualOutputPages, err := strconv.Atoi(strings.TrimSpace(stdoutPages.String()))
	if err != nil {
		return nil, fmt.Errorf("failed to parse normalized page count %q: %w", stdoutPages.String(), err)
	}

	expectedOutputPages := imposedSides
	if needsDuplexPadding {
		expectedOutputPages++
	}
	if actualOutputPages != expectedOutputPages {
		return nil, fmt.Errorf("normalized page count mismatch: expected %d, got %d", expectedOutputPages, actualOutputPages)
	}

	// Step 9: Calculate physical sheets
	totalSheets, err := CalculatePhysicalSheets(imposedSides, opts.Duplex, opts.Copies)
	if err != nil {
		return nil, err
	}

	// Step 10: Compute the SHA-256 checksum of the normalized output file
	f, err := os.Open(outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open normalized output file for checksum: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, fmt.Errorf("failed to compute checksum of normalized output file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("failed to close normalized output file: %w", err)
	}

	checksum := hex.EncodeToString(h.Sum(nil))

	// Step 11: Return the authoritative result
	return &NormalizedResult{
		TotalPages:     imposedSides,
		TotalSheets:    totalSheets,
		PaddedPages:    actualOutputPages,
		SHA256Checksum: checksum,
	}, nil
}

// ValidateUnencryptedPDF checks the PDF structure and rejects encrypted input.
func ValidateUnencryptedPDF(ctx context.Context, inputPath string) error {
	// Step 2: Validate PDF structure using qpdf
	cmdCheck := exec.CommandContext(ctx, "qpdf", "--check", inputPath)
	outCheck, errCheck := cmdCheck.CombinedOutput()
	if errCheck != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(errCheck, &exitErr) {
			if exitErr.ExitCode() != 3 {
				return fmt.Errorf("qpdf --check failed (exit code %d): %s: %w", exitErr.ExitCode(), strings.TrimSpace(string(outCheck)), errCheck)
			}
			// Exit status 3 is warning-only; accepted per specification
		} else {
			return fmt.Errorf("failed to execute qpdf --check: %s: %w", strings.TrimSpace(string(outCheck)), errCheck)
		}
	}

	cmdEnc := exec.CommandContext(ctx, "qpdf", "--is-encrypted", inputPath)
	outEnc, errEnc := cmdEnc.CombinedOutput()
	if errEnc == nil {
		// Exit code 0 means the PDF is encrypted
		return fmt.Errorf("pdf is encrypted: %s", inputPath)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErrEnc *exec.ExitError
	if errors.As(errEnc, &exitErrEnc) {
		if exitErrEnc.ExitCode() != 2 {
			// Exit code 2 means not encrypted; any other code is an error
			return fmt.Errorf("qpdf --is-encrypted failed (exit code %d): %s: %w", exitErrEnc.ExitCode(), strings.TrimSpace(string(outEnc)), errEnc)
		}
	} else {
		return fmt.Errorf("failed to execute qpdf --is-encrypted: %s: %w", strings.TrimSpace(string(outEnc)), errEnc)
	}

	return nil
}
