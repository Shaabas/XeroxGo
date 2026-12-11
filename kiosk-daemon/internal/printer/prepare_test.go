package printer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"xeroxgo/pkg/contracts"
)

func writeMultiPageTestPDF(t *testing.T, dir, name string, pages int) string {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 3+pages*2)
	addObj := func(body string) {
		offsets = append(offsets, buf.Len())
		buf.WriteString(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", len(offsets), body))
	}

	addObj("<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, 0, pages)
	for i := 0; i < pages; i++ {
		pageObjNum := 4 + i*2
		kids = append(kids, fmt.Sprintf("%d 0 R", pageObjNum))
	}
	addObj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages))
	addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	for i := 0; i < pages; i++ {
		pageObjNum := 4 + i*2
		contentObjNum := pageObjNum + 1
		addObj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", contentObjNum))
		stream := fmt.Sprintf("BT /F1 24 Tf 72 720 Td (Page %d) Tj ET\n", i+1)
		addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}

	xrefOffset := buf.Len()
	buf.WriteString(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1))
	for _, off := range offsets {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset))

	outPath := filepath.Join(dir, name)
	if err := os.WriteFile(outPath, buf.Bytes(), 0600); err != nil {
		t.Fatalf("write test PDF: %v", err)
	}
	return outPath
}

func baseValidCmd(sourcePages int, pageRange string, pagesPerSheet int, duplex contracts.DuplexMode, copies, totalPages, totalSheets int) contracts.PrintJobCommand {
	return contracts.PrintJobCommand{
		JobID:           "job-prep-1",
		OrderID:         "ord-prep-1",
		SourcePageCount: sourcePages,
		PageRange:       pageRange,
		PagesPerSheet:   pagesPerSheet,
		Orientation:     "AUTO",
		ColorMode:       "BW",
		Duplex:          duplex,
		Copies:          copies,
		TotalPages:      totalPages,
		TotalSheets:     totalSheets,
	}
}

func TestPrepareSourcePDFForPrint_RealQPDF(t *testing.T) {
	dir := t.TempDir()
	src := writeMultiPageTestPDF(t, dir, "source.pdf", 8)

	t.Run("all_pages_bypass", func(t *testing.T) {
		cmd := baseValidCmd(8, "all", 1, contracts.DuplexSimplex, 1, 8, 8)
		path, cleanup, err := PrepareSourcePDFForPrint(context.Background(), src, cmd)
		if err != nil {
			t.Fatalf("PrepareSourcePDFForPrint failed: %v", err)
		}
		defer cleanup()
		if path != src {
			t.Fatalf("expected bypass returning source path %q, got %q", src, path)
		}
	})

	t.Run("identity_selection_bypass", func(t *testing.T) {
		cmd := baseValidCmd(8, "1-8", 2, contracts.DuplexSimplex, 1, 4, 4)
		path, cleanup, err := PrepareSourcePDFForPrint(context.Background(), src, cmd)
		if err != nil {
			t.Fatalf("PrepareSourcePDFForPrint failed: %v", err)
		}
		defer cleanup()
		if path != src {
			t.Fatalf("expected identity selection bypass returning %q, got %q", src, path)
		}
	})

	cases := []struct {
		name          string
		pageRange     string
		nup           int
		duplex        contracts.DuplexMode
		copies        int
		totalPages    int
		totalSheets   int
		wantExtracted int
	}{
		{"contiguous_3_to_6", "3-6", 1, contracts.DuplexSimplex, 1, 4, 4, 4},
		{"non_contiguous_1_3_5_8", "1,3,5,8", 2, contracts.DuplexLongEdge, 1, 2, 1, 4},
		{"reordered_8_3_1", "8,3,1", 1, contracts.DuplexLongEdge, 2, 3, 4, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := baseValidCmd(8, tc.pageRange, tc.nup, tc.duplex, tc.copies, tc.totalPages, tc.totalSheets)
			path, cleanup, err := PrepareSourcePDFForPrint(context.Background(), src, cmd)
			if err != nil {
				t.Fatalf("PrepareSourcePDFForPrint failed: %v", err)
			}
			if path == src {
				t.Fatalf("expected extracted temp PDF, got source path %q", path)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("expected extracted PDF to exist at %q: %v", path, err)
			}
			gotPages, err := queryPDFPageCount(context.Background(), defaultQPDFRunner, path)
			if err != nil {
				cleanup()
				t.Fatalf("query extracted PDF page count: %v", err)
			}
			if gotPages != tc.wantExtracted {
				cleanup()
				t.Fatalf("extracted page count = %d, want %d", gotPages, tc.wantExtracted)
			}
			// Verify actual selected page identities and ordering in the extracted PDF.
			if tc.name == "reordered_8_3_1" {
				qdfOut, qdfErr := exec.Command("qpdf", "--qdf", "--object-streams=disable", path, "-").CombinedOutput()
				if qdfErr != nil {
					cleanup()
					t.Fatalf("qpdf --qdf failed: %v", qdfErr)
				}
				rePage := regexp.MustCompile(`\(Page (\d+)\)`)
				matches := rePage.FindAllStringSubmatch(string(qdfOut), -1)
				var gotOrder []string
				for _, m := range matches {
					gotOrder = append(gotOrder, m[1])
				}
				if strings.Join(gotOrder, ",") != "8,3,1" {
					cleanup()
					t.Fatalf("extracted page identities/order = %v, want [8 3 1]", gotOrder)
				}
			}
			prepDir := filepath.Dir(path)
			cleanup()
			if _, err := os.Stat(prepDir); !os.IsNotExist(err) {
				t.Fatalf("expected temp dir %q to be removed on cleanup, stat err=%v", prepDir, err)
			}
		})
	}

	t.Run("source_page_count_mismatch", func(t *testing.T) {
		cmd := baseValidCmd(7, "all", 1, contracts.DuplexSimplex, 1, 7, 7)
		if _, cleanup, err := PrepareSourcePDFForPrint(context.Background(), src, cmd); err == nil {
			cleanup()
			t.Fatal("expected error for source page count mismatch, got nil")
		}
	})
}

func TestPrepareSourcePDFForPrint_RunnerFailuresAndCleanup(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.pdf")
	if err := os.WriteFile(src, []byte("%PDF-1.4\n"), 0600); err != nil {
		t.Fatalf("write dummy source: %v", err)
	}
	cmd := baseValidCmd(8, "1,3,5", 1, contracts.DuplexSimplex, 1, 3, 3)

	t.Run("extraction_failure_cleans_temp_dir", func(t *testing.T) {
		var createdTmpDir string
		runner := func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "--show-npages" {
				return []byte("8\n"), nil
			}
			createdTmpDir = filepath.Dir(args[len(args)-1])
			return nil, errors.New("qpdf boom")
		}
		_, cleanup, err := prepareSourcePDFForPrintWithRunner(context.Background(), src, cmd, runner)
		cleanup()
		if err == nil {
			t.Fatal("expected extraction failure, got nil")
		}
		if createdTmpDir == "" {
			t.Fatal("expected temp dir to have been created before extraction")
		}
		if _, statErr := os.Stat(createdTmpDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected temp dir %q to be cleaned up on failure, statErr=%v", createdTmpDir, statErr)
		}
	})

	t.Run("extracted_count_mismatch_cleans_temp_dir", func(t *testing.T) {
		var createdTmpDir string
		runner := func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "--show-npages" {
				if args[1] == src {
					return []byte("8\n"), nil
				}
				return []byte("2\n"), nil // mismatch: expected 3
			}
			createdTmpDir = filepath.Dir(args[len(args)-1])
			return nil, nil
		}
		_, cleanup, err := prepareSourcePDFForPrintWithRunner(context.Background(), src, cmd, runner)
		cleanup()
		if err == nil {
			t.Fatal("expected extracted page count mismatch error, got nil")
		}
		if _, statErr := os.Stat(createdTmpDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected temp dir %q to be cleaned up on mismatch, statErr=%v", createdTmpDir, statErr)
		}
	})

	t.Run("cancelled_during_extraction_cleans_temp_dir", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var createdTmpDir string
		runner := func(rCtx context.Context, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "--show-npages" {
				return []byte("8\n"), nil
			}
			createdTmpDir = filepath.Dir(args[len(args)-1])
			cancel()
			<-rCtx.Done()
			return nil, rCtx.Err()
		}
		_, cleanup, err := prepareSourcePDFForPrintWithRunner(ctx, src, cmd, runner)
		cleanup()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if createdTmpDir == "" {
			t.Fatal("expected temp dir to be created before cancellation")
		}
		if _, statErr := os.Stat(createdTmpDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected temp dir %q to be cleaned up on cancellation, statErr=%v", createdTmpDir, statErr)
		}
	})
}

func TestCleanupAbandonedPrepWorkspace_SafeBounds(t *testing.T) {
	jobDir := t.TempDir()
	durablePDF := filepath.Join(jobDir, "job-durable.pdf")
	stateDB := filepath.Join(jobDir, "state.db")
	unrelatedDir := filepath.Join(jobDir, "unrelated")
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "keep.txt")

	if err := os.WriteFile(durablePDF, []byte("%PDF-1.4\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateDB, []byte("sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unrelatedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	prepRoot := filepath.Join(jobDir, PrepWorkspaceDirName)
	abandonedJob := filepath.Join(prepRoot, "job-abandoned-1")
	if err := os.MkdirAll(abandonedJob, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandonedJob, "selected.pdf"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside prepRoot must NOT be followed to delete outsideFile.
	if err := os.Symlink(outsideDir, filepath.Join(prepRoot, "evil-link")); err != nil {
		t.Fatal(err)
	}

	if err := CleanupAbandonedPrepWorkspace(jobDir); err != nil {
		t.Fatalf("CleanupAbandonedPrepWorkspace failed: %v", err)
	}
	if _, err := os.Stat(abandonedJob); !os.IsNotExist(err) {
		t.Fatalf("expected abandoned prep dir removed, stat err=%v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("symlink target outside prep workspace must NOT be deleted: %v", err)
	}
	if _, err := os.Stat(durablePDF); err != nil {
		t.Fatalf("durable source PDF must NOT be deleted: %v", err)
	}
	if _, err := os.Stat(stateDB); err != nil {
		t.Fatalf("state.db must NOT be deleted: %v", err)
	}
	if _, err := os.Stat(unrelatedDir); err != nil {
		t.Fatalf("unrelated dir must NOT be deleted: %v", err)
	}
}
