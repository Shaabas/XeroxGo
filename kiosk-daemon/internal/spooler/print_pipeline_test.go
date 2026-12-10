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
	if err := st.ResetPaperTray(ctx, 50); err != nil {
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

	// 3 content sides, 2 duplex copies => 4 total sheets (2 sheets/copy).
	cmd := contracts.PrintJobCommand{
		JobID: "job-prog-1", OrderID: "ord-prog-1", KioskID: "kiosk-prog",
		SourcePageCount: 3, PageRange: "all", PagesPerSheet: 1, Orientation: "AUTO",
		ColorMode: "BW", Duplex: contracts.DuplexLongEdge, Copies: 2,
		TotalPages: 3, TotalSheets: 4, StartFromPage: 1,
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusPrinting); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}

	pages, sheets := 0, 0
	// Sheet 1 (copy 1 sheet 1) => pages=2, sheets=1
	if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 1, &pages, &sheets) {
		t.Fatal("recordPhysicalSheetProgress(1) failed")
	}
	if pages != 2 || sheets != 1 {
		t.Fatalf("after sheet 1: got pages=%d sheets=%d, want 2, 1", pages, sheets)
	}
	// Sheet 2 (copy 1 complete) => pages=3, sheets=2
	if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 2, &pages, &sheets) {
		t.Fatal("recordPhysicalSheetProgress(2) failed")
	}
	if pages != 3 || sheets != 2 {
		t.Fatalf("after sheet 2: got pages=%d sheets=%d, want 3, 2", pages, sheets)
	}
	// Sheet 3 (copy 2 sheet 1) => pages stays 3 (monotonic), sheets=3
	if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 3, &pages, &sheets) {
		t.Fatal("recordPhysicalSheetProgress(3) failed")
	}
	if pages != 3 || sheets != 3 {
		t.Fatalf("after sheet 3: got pages=%d sheets=%d, want 3, 3", pages, sheets)
	}
	// Sheet 4 (copy 2 complete) => pages=3, sheets=4
	if !client.recordPhysicalSheetProgress(ctx, cmd, "Job", 1, 0, true, 4, &pages, &sheets) {
		t.Fatal("recordPhysicalSheetProgress(4) failed")
	}
	if pages != 3 || sheets != 4 {
		t.Fatalf("after sheet 4: got pages=%d sheets=%d, want 3, 4", pages, sheets)
	}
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
