package printer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"xeroxgo/pkg/contracts"
	"xeroxgo/pkg/contracts/printplan"
)

const (
	qpdfCommandTimeout   = 2 * time.Minute
	PrepWorkspaceDirName = ".xeroxgo-qpdf-prep"
)

type qpdfRunner func(ctx context.Context, args ...string) ([]byte, error)

func defaultQPDFRunner(ctx context.Context, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, qpdfCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "qpdf", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("qpdf %v failed: %w: %s", args, err, errMsg)
		}
		return nil, fmt.Errorf("qpdf %v failed: %w", args, err)
	}
	return stdout.Bytes(), nil
}

// PrepareSourcePDFForPrint validates the print command against the verified source PDF,
// returns sourcePath directly for all-page jobs, or extracts only the validated selected
// pages into an isolated temporary PDF using qpdf.
// The returned cleanup function is always non-nil and idempotent.
func PrepareSourcePDFForPrint(ctx context.Context, sourcePath string, cmd contracts.PrintJobCommand) (string, func(), error) {
	return prepareSourcePDFForPrintWithRunner(ctx, sourcePath, cmd, defaultQPDFRunner)
}

func prepareSourcePDFForPrintWithRunner(ctx context.Context, sourcePath string, cmd contracts.PrintJobCommand, run qpdfRunner) (string, func(), error) {
	noop := func() {}
	if run == nil {
		run = defaultQPDFRunner
	}
	if strings.TrimSpace(sourcePath) == "" {
		return "", noop, fmt.Errorf("source PDF path is required")
	}
	if err := ctx.Err(); err != nil {
		return "", noop, err
	}

	plan, err := printplan.ValidateCommand(cmd)
	if err != nil {
		return "", noop, fmt.Errorf("invalid print command: %w", err)
	}

	actualSourcePages, err := queryPDFPageCount(ctx, run, sourcePath)
	if err != nil {
		return "", noop, fmt.Errorf("inspect source PDF page count: %w", err)
	}
	if actualSourcePages != plan.SourcePageCount {
		return "", noop, fmt.Errorf("source PDF page count mismatch: got %d, expected %d", actualSourcePages, plan.SourcePageCount)
	}

	if plan.AllPages {
		return sourcePath, noop, nil
	}
	if len(plan.SelectedPages) == 0 {
		return "", noop, fmt.Errorf("canonical print plan has no selected pages")
	}

	pageExpr := formatQPDFPageList(plan.SelectedPages)
	parentDir := filepath.Dir(sourcePath)
	if strings.TrimSpace(parentDir) == "" || parentDir == "." {
		parentDir = os.TempDir()
	}
	prepRoot, err := ensureSafePrepWorkspace(parentDir)
	if err != nil {
		return "", noop, err
	}
	tmpDir, err := os.MkdirTemp(prepRoot, "job-*")
	if err != nil {
		return "", noop, fmt.Errorf("create temp preparation dir: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(tmpDir)
	}

	extractedPath := filepath.Join(tmpDir, "selected.pdf")
	if _, err := run(ctx, sourcePath, "--pages", ".", pageExpr, "--", extractedPath); err != nil {
		cleanup()
		return "", noop, fmt.Errorf("extract selected pages with qpdf: %w", err)
	}

	extractedPages, err := queryPDFPageCount(ctx, run, extractedPath)
	if err != nil {
		cleanup()
		return "", noop, fmt.Errorf("inspect extracted PDF page count: %w", err)
	}
	if extractedPages != plan.SelectedPageCount {
		cleanup()
		return "", noop, fmt.Errorf("extracted PDF page count mismatch: got %d, expected %d", extractedPages, plan.SelectedPageCount)
	}

	return extractedPath, cleanup, nil
}

func queryPDFPageCount(ctx context.Context, run qpdfRunner, pdfPath string) (int, error) {
	out, err := run(ctx, "--show-npages", pdfPath)
	if err != nil {
		return 0, err
	}
	countStr := strings.TrimSpace(string(out))
	count, err := strconv.Atoi(countStr)
	if err != nil || count < 1 {
		return 0, fmt.Errorf("invalid qpdf page count %q", countStr)
	}
	return count, nil
}

func formatQPDFPageList(pages []int) string {
	parts := make([]string, len(pages))
	for i, p := range pages {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ",")
}

func ensureSafePrepWorkspace(jobDir string) (string, error) {
	prepRoot := filepath.Join(jobDir, PrepWorkspaceDirName)
	if info, err := os.Lstat(prepRoot); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symlinked preparation workspace %q", prepRoot)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("preparation workspace path %q is not a directory", prepRoot)
		}
		return prepRoot, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat preparation workspace %q: %w", prepRoot, err)
	}
	if err := os.MkdirAll(prepRoot, 0700); err != nil {
		return "", fmt.Errorf("create preparation workspace %q: %w", prepRoot, err)
	}
	return prepRoot, nil
}

// CleanupAbandonedPrepWorkspace removes leftover qpdf preparation subdirectories beneath
// downloadDir/.xeroxgo-qpdf-prep at daemon startup before workers begin, without following symlinks
// or touching durable source PDFs, SQLite state, or unrelated files.
func CleanupAbandonedPrepWorkspace(downloadDir string) error {
	if strings.TrimSpace(downloadDir) == "" {
		return nil
	}
	prepRoot := filepath.Join(downloadDir, PrepWorkspaceDirName)
	info, err := os.Lstat(prepRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat preparation workspace %q: %w", prepRoot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to clean symlinked preparation workspace %q", prepRoot)
	}
	if !info.IsDir() {
		return fmt.Errorf("preparation workspace %q is not a directory", prepRoot)
	}

	entries, err := os.ReadDir(prepRoot)
	if err != nil {
		return fmt.Errorf("read preparation workspace %q: %w", prepRoot, err)
	}
	for _, entry := range entries {
		entryPath := filepath.Join(prepRoot, entry.Name())
		eInfo, lerr := os.Lstat(entryPath)
		if lerr != nil {
			continue
		}
		// Never follow symlinks; remove only the symlink entry itself if present.
		if eInfo.Mode()&os.ModeSymlink != 0 {
			if rerr := os.Remove(entryPath); rerr != nil {
				return fmt.Errorf("remove symlink %q in preparation workspace: %w", entryPath, rerr)
			}
			continue
		}
		if rerr := os.RemoveAll(entryPath); rerr != nil {
			return fmt.Errorf("remove abandoned preparation entry %q: %w", entryPath, rerr)
		}
	}
	return nil
}
