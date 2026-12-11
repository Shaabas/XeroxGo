package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestIsConflictingDuplicate_PrintPlanFields(t *testing.T) {
	base := contracts.PrintJobCommand{
		JobID:           "job-dup-1",
		OrderID:         "ord-dup-1",
		KioskID:         "kiosk-01",
		SHA256Checksum:  "abc",
		SourcePageCount: 8,
		PageRange:       "1-4",
		PagesPerSheet:   2,
		Orientation:     "PORTRAIT",
		ColorMode:       "BW",
		Duplex:          contracts.DuplexSimplex,
		Copies:          1,
		TotalPages:      2,
		TotalSheets:     2,
		StartFromPage:   1,
	}

	if isConflictingDuplicate(base, base) {
		t.Fatal("identical commands must not conflict")
	}

	cases := []struct {
		name   string
		mutate func(*contracts.PrintJobCommand)
	}{
		{"source_page_count", func(c *contracts.PrintJobCommand) { c.SourcePageCount = 9 }},
		{"page_range", func(c *contracts.PrintJobCommand) { c.PageRange = "5-8" }},
		{"pages_per_sheet", func(c *contracts.PrintJobCommand) { c.PagesPerSheet = 4 }},
		{"orientation", func(c *contracts.PrintJobCommand) { c.Orientation = "LANDSCAPE" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alt := base
			tc.mutate(&alt)
			if !isConflictingDuplicate(base, alt) {
				t.Fatalf("expected conflict when %s differs", tc.name)
			}
		})
	}
}

func TestProcessJob_PreparationFailure_DoesNotInvokeLP_AndFailsOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "prep_fail.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 50); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	// Serve a valid 1-page PDF while the command claims 2 source pages.
	pdfBytes := buildValidTestPDFBytes(1)
	sum := sha256.Sum256(pdfBytes)
	pdfSum := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer srv.Close()

	var cupsCalled atomic.Bool
	client, err := NewClient(ClientConfig{
		CloudURL:      wsURLFromHTTP(srv.URL),
		KioskID:       "kiosk-prep-fail",
		KioskSecret:   "secret",
		StateStore:    st,
		DownloadDir:   filepath.Join(tmpDir, "jobs"),
		IdleQRContent: "https://xeroxgo.test/idle",
		CUPSQueue:     "MockQueue",
		ScreenSink:    func(*image.RGBA) error { return nil },
		MockCUPSPrint: func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
			cupsCalled.Store(true)
			return nil
		},
		MockHealth: func(ctx context.Context, sheets int) contracts.PrinterHealth {
			return testHealthyMockHealth(ctx, sheets)
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	cmd0 := contracts.PrintJobCommand{
		JobID:           "job-prep-fail-0",
		OrderID:         "ord-prep-fail",
		DocumentIndex:   0,
		TotalDocuments:  2,
		KioskID:         "kiosk-prep-fail",
		DownloadURL:     canonicalTestDownloadURL("kiosk-prep-fail", "ord-prep-fail", "job-prep-fail-0"),
		SHA256Checksum:  pdfSum,
		SourcePageCount: 2,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
		Duplex:          contracts.DuplexSimplex,
		Copies:          1,
		TotalPages:      2,
		TotalSheets:     2,
		StartFromPage:   1,
	}
	cmd1 := contracts.PrintJobCommand{
		JobID:           "job-prep-fail-1",
		OrderID:         "ord-prep-fail",
		DocumentIndex:   1,
		TotalDocuments:  2,
		KioskID:         "kiosk-prep-fail",
		DownloadURL:     canonicalTestDownloadURL("kiosk-prep-fail", "ord-prep-fail", "job-prep-fail-1"),
		SHA256Checksum:  pdfSum,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
		Duplex:          contracts.DuplexSimplex,
		Copies:          1,
		TotalPages:      1,
		TotalSheets:     1,
		StartFromPage:   1,
	}
	if err := st.SaveJob(ctx, cmd0, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob cmd0: %v", err)
	}
	if err := st.SaveJob(ctx, cmd1, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob cmd1: %v", err)
	}

	client.processJob(ctx, cmd0)

	if cupsCalled.Load() {
		t.Fatal("CUPS/lp must NOT be invoked when PDF preparation fails")
	}
	j0, err := st.GetJob(ctx, cmd0.JobID)
	if err != nil || j0 == nil {
		t.Fatalf("GetJob cmd0: %v", err)
	}
	if j0.Status != contracts.JobStatusFailedRefundable || j0.SubmittedToPrinter {
		t.Fatalf("expected definitely-unsubmitted FAILED_REFUNDABLE for cmd0, got status=%s submitted=%v", j0.Status, j0.SubmittedToPrinter)
	}
	j1, err := st.GetJob(ctx, cmd1.JobID)
	if err != nil || j1 == nil {
		t.Fatalf("GetJob cmd1: %v", err)
	}
	if j1.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected sibling cmd1 to fail-closed as FAILED_REFUNDABLE, got %s", j1.Status)
	}
}

func TestRecordPhysicalSheetProgress_CopyAware(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "copy_prog.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 100); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-prog", StateStore: st,
		DownloadDir: filepath.Join(tmpDir, "jobs"), IdleQRContent: "https://xeroxgo.test/idle",
		CUPSQueue: "MockQueue", ScreenSink: func(*image.RGBA) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	t.Run("10_sides_3_duplex_copies_5_of_15_not_100_percent", func(t *testing.T) {
		cmd := contracts.PrintJobCommand{
			JobID: "job-prog-10x3", OrderID: "ord-prog-10x3", KioskID: "kiosk-prog",
			SourcePageCount: 10, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
			ColorMode: "BW", Duplex: contracts.DuplexLongEdge, Copies: 3,
			TotalPages: 10, TotalSheets: 15, StartFromPage: 1,
		}
		if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		pages, sheets := 0, 0
		for s := 1; s <= 15; s++ {
			prevPages := pages
			if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, s, &pages, &sheets) {
				t.Fatalf("recordPhysicalSheetProgress(%d) failed", s)
			}
			if sheets != s {
				t.Fatalf("sheet %d: got sheets=%d, want %d", s, sheets, s)
			}
			if pages < prevPages || pages > cmd.TotalPages {
				t.Fatalf("sheet %d: non-monotonic or out-of-range pages=%d (prev=%d, total=%d)", s, pages, prevPages, cmd.TotalPages)
			}
			if s == 5 {
				if pages >= cmd.TotalPages {
					t.Fatalf("at 5 of 15 sheets (copy 1 end), pages=%d must be < TotalPages=%d", pages, cmd.TotalPages)
				}
				if pct := jobProgressPercent(sheets, cmd.TotalSheets); pct != 33 {
					t.Fatalf("at 5 of 15 sheets, progress=%d%%, want 33%% (must not be 100%%)", pct)
				}
			}
			if s == 10 && pages >= cmd.TotalPages {
				t.Fatalf("at 10 of 15 sheets (copy 2 end), pages=%d must be < TotalPages=%d", pages, cmd.TotalPages)
			}
		}
		if pages != cmd.TotalPages || sheets != cmd.TotalSheets {
			t.Fatalf("final: got pages=%d sheets=%d, want %d, %d", pages, sheets, cmd.TotalPages, cmd.TotalSheets)
		}
		if pct := jobProgressPercent(sheets, cmd.TotalSheets); pct != 100 {
			t.Fatalf("final progress=%d%%, want 100%%", pct)
		}
	})

	t.Run("3_sides_2_duplex_copies_monotonic_normalized", func(t *testing.T) {
		cmd := contracts.PrintJobCommand{
			JobID: "job-prog-3x2", OrderID: "ord-prog-3x2", KioskID: "kiosk-prog",
			SourcePageCount: 3, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
			ColorMode: "BW", Duplex: contracts.DuplexLongEdge, Copies: 2,
			TotalPages: 3, TotalSheets: 4, StartFromPage: 1,
		}
		if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}

		wantPages := []int{0, 1, 2, 3}
		wantPct := []int{25, 50, 75, 100}
		pages, sheets := 0, 0
		for i, s := range []int{1, 2, 3, 4} {
			if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, s, &pages, &sheets) {
				t.Fatalf("recordPhysicalSheetProgress(%d) failed", s)
			}
			if pages != wantPages[i] || sheets != s {
				t.Fatalf("sheet %d: got pages=%d sheets=%d, want %d, %d", s, pages, sheets, wantPages[i], s)
			}
			if pct := jobProgressPercent(sheets, cmd.TotalSheets); pct != wantPct[i] {
				t.Fatalf("sheet %d: got progress=%d%%, want %d%%", s, pct, wantPct[i])
			}
		}
	})

	t.Run("single_copy_simplex_and_duplex", func(t *testing.T) {
		simplexCmd := contracts.PrintJobCommand{
			JobID: "job-prog-1x-simplex", OrderID: "ord-prog-1x-simplex", KioskID: "kiosk-prog",
			SourcePageCount: 3, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
			ColorMode: "BW", Duplex: contracts.DuplexSimplex, Copies: 1,
			TotalPages: 3, TotalSheets: 3, StartFromPage: 1,
		}
		if err := st.SaveJob(ctx, simplexCmd, contracts.JobStatusPrinting); err != nil {
			t.Fatalf("SaveJob simplex: %v", err)
		}
		pages, sheets := 0, 0
		for s := 1; s <= 3; s++ {
			if !client.recordPhysicalSheetProgress(ctx, simplexCmd, "Job", 1, 0, true, s, &pages, &sheets) {
				t.Fatalf("simplex recordPhysicalSheetProgress(%d) failed", s)
			}
			if pages != s || sheets != s {
				t.Fatalf("simplex sheet %d: got pages=%d sheets=%d, want %d, %d", s, pages, sheets, s, s)
			}
		}

		duplexCmd := contracts.PrintJobCommand{
			JobID: "job-prog-1x-duplex", OrderID: "ord-prog-1x-duplex", KioskID: "kiosk-prog",
			SourcePageCount: 3, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
			ColorMode: "BW", Duplex: contracts.DuplexLongEdge, Copies: 1,
			TotalPages: 3, TotalSheets: 2, StartFromPage: 1,
		}
		if err := st.SaveJob(ctx, duplexCmd, contracts.JobStatusPrinting); err != nil {
			t.Fatalf("SaveJob duplex: %v", err)
		}
		pages, sheets = 0, 0
		if !client.recordPhysicalSheetProgress(ctx, duplexCmd, "Job", 1, 0, true, 1, &pages, &sheets) {
			t.Fatal("duplex sheet 1 failed")
		}
		if pages != 2 || sheets != 1 || jobProgressPercent(sheets, duplexCmd.TotalSheets) != 50 {
			t.Fatalf("duplex sheet 1: got pages=%d sheets=%d pct=%d, want 2, 1, 50", pages, sheets, jobProgressPercent(sheets, duplexCmd.TotalSheets))
		}
		if !client.recordPhysicalSheetProgress(ctx, duplexCmd, "Job", 1, 0, true, 2, &pages, &sheets) {
			t.Fatal("duplex sheet 2 failed")
		}
		if pages != 3 || sheets != 2 || jobProgressPercent(sheets, duplexCmd.TotalSheets) != 100 {
			t.Fatalf("duplex sheet 2: got pages=%d sheets=%d pct=%d, want 3, 2, 100", pages, sheets, jobProgressPercent(sheets, duplexCmd.TotalSheets))
		}
	})

	t.Run("recovery_with_persisted_progress", func(t *testing.T) {
		cmd := contracts.PrintJobCommand{
			JobID: "job-prog-rec", OrderID: "ord-prog-rec", KioskID: "kiosk-prog",
			SourcePageCount: 10, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
			ColorMode: "BW", Duplex: contracts.DuplexLongEdge, Copies: 3,
			TotalPages: 10, TotalSheets: 15, StartFromPage: 1,
		}
		if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
			t.Fatalf("SaveJob: %v", err)
		}
		// Persist partial progress at sheet 5 (copy 1 end: 3 of 10 normalized pages, 5 of 15 sheets = 33%)
		pages, sheets := 0, 0
		if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 5, &pages, &sheets) {
			t.Fatal("initial recordPhysicalSheetProgress(5) failed")
		}
		stored, err := st.GetJob(ctx, cmd.JobID)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if stored.PagesPrinted != 3 || stored.SheetsPrinted != 5 {
			t.Fatalf("persisted progress: got pages=%d sheets=%d, want 3, 5", stored.PagesPrinted, stored.SheetsPrinted)
		}
		if pct := jobProgressPercent(stored.SheetsPrinted, stored.Command.TotalSheets); pct != 33 {
			t.Fatalf("resumed progress percent=%d%%, want 33%%", pct)
		}

		// Resume from persisted progress and advance to sheets 8 and 15
		resumedPages, resumedSheets := stored.PagesPrinted, stored.SheetsPrinted
		if !client.recordPhysicalSheetProgress(ctx, stored.Command, "Job", stored.Command.StartFromPage, 0, true, 8, &resumedPages, &resumedSheets) {
			t.Fatal("resumed recordPhysicalSheetProgress(8) failed")
		}
		if resumedPages != 5 || resumedSheets != 8 {
			t.Fatalf("resumed sheet 8: got pages=%d sheets=%d, want 5, 8", resumedPages, resumedSheets)
		}
		if !client.recordPhysicalSheetProgress(ctx, stored.Command, "Job", stored.Command.StartFromPage, 0, true, 15, &resumedPages, &resumedSheets) {
			t.Fatal("resumed recordPhysicalSheetProgress(15) failed")
		}
		if resumedPages != 10 || resumedSheets != 15 {
			t.Fatalf("resumed sheet 15: got pages=%d sheets=%d, want 10, 15", resumedPages, resumedSheets)
		}
	})
}

func TestProcessJob_BlocksFreshSubmissionWhenPriorProgressOrStartFromPageGT1(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "guard_fresh.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()
	if err := st.ResetPaperTray(ctx, 50); err != nil {
		t.Fatalf("ResetPaperTray: %v", err)
	}

	var cupsCalled atomic.Bool
	client, err := NewClient(ClientConfig{
		CloudURL: "ws://127.0.0.1:8080/ws", KioskID: "kiosk-guard", StateStore: st,
		DownloadDir: filepath.Join(tmpDir, "jobs"), IdleQRContent: "https://xeroxgo.test/idle",
		CUPSQueue:  "MockQueue",
		ScreenSink: func(*image.RGBA) error { return nil },
		MockCUPSPrint: func(context.Context, string, contracts.PrintJobCommand, string, func(int)) error {
			cupsCalled.Store(true)
			return nil
		},
		MockHealth: func(c context.Context, sheets int) contracts.PrinterHealth {
			return testHealthyMockHealth(c, sheets)
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	cmd := contracts.PrintJobCommand{
		JobID: "job-guard-start2", OrderID: "ord-guard-start2", KioskID: "kiosk-guard",
		DownloadURL:     "/api/k/kiosk-guard/orders/ord-guard-start2/jobs/job-guard-start2/pdf",
		SHA256Checksum:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SourcePageCount: 3, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
		ColorMode: "BW", Duplex: contracts.DuplexSimplex, Copies: 1,
		TotalPages: 3, TotalSheets: 3, StartFromPage: 2,
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	client.processJob(ctx, cmd)
	if cupsCalled.Load() {
		t.Fatal("fresh submission must NOT call CUPS when StartFromPage > 1")
	}
	got, _ := st.GetJob(ctx, cmd.JobID)
	if got == nil || got.Status != contracts.JobStatusFailedRefundable {
		t.Fatalf("expected FAILED_REFUNDABLE for StartFromPage > 1, got %+v", got)
	}
}
