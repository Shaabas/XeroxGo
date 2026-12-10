package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"xeroxgo/pkg/contracts"
)

func TestD22_KioskDownload_BearerAuthRedirectRejectionAndDeduplication(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "d22.db")
	st, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	var evilHit atomic.Bool
	evilServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilServer.Close()

	pdfBytes := []byte("%PDF-1.4\nd22-auth-pdf\n")
	sum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sum[:])

	var gotAuth atomic.Value
	var redirectMode atomic.Bool
	cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectMode.Load() {
			http.Redirect(w, r, evilServer.URL+"/steal", http.StatusFound)
			return
		}
		authHeader := r.Header.Get("Authorization")
		gotAuth.Store(authHeader)
		if authHeader != "Bearer d22-kiosk-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer cloudServer.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:      wsURLFromHTTP(cloudServer.URL),
		KioskID:       "kiosk-d22",
		KioskSecret:   "d22-kiosk-secret",
		StateStore:    st,
		CUPSQueue:     "MockPrinter",
		DownloadDir:   tmpDir,
		IdleQRContent: "https://xeroxgo.test/qr",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	cmd := contracts.PrintJobCommand{
		JobID:           "job-d22-1",
		OrderID:         "ord-d22-1",
		KioskID:         "kiosk-d22",
		DownloadURL:     canonicalTestDownloadURL("kiosk-d22", "ord-d22-1", "job-d22-1"),
		SHA256Checksum:  pdfSHA,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}

	// 1. Authenticated download succeeds with Bearer header.
	destPath := filepath.Join(tmpDir, "ok.pdf")
	if err := client.downloadAndVerify(context.Background(), cmd, destPath); err != nil {
		t.Fatalf("authenticated downloadAndVerify failed: %v", err)
	}
	if authVal, _ := gotAuth.Load().(string); authVal != "Bearer d22-kiosk-secret" {
		t.Fatalf("expected Authorization Bearer header, got %q", authVal)
	}

	// 2. Redirect is rejected and NEVER leaks credentials to evilServer.
	redirectMode.Store(true)
	if err := client.downloadAndVerify(context.Background(), cmd, filepath.Join(tmpDir, "redir.pdf")); err == nil {
		t.Fatal("expected redirect to be rejected, got nil")
	}
	if evilHit.Load() {
		t.Fatal("credential leak risk: redirect target was contacted")
	}
	redirectMode.Store(false)

	// 3. Strict duplicate-command comparison including DownloadURL remains intact.
	ctx := context.Background()
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	diffURLCmd := cmd
	diffURLCmd.DownloadURL = "/api/k/kiosk-d22/orders/ord-d22-1/jobs/job-d22-other/pdf"
	if !isConflictingDuplicate(cmd, diffURLCmd) {
		t.Fatal("expected DownloadURL mismatch to be detected by duplicate-command comparison")
	}
}

func TestD22_HandleIncomingJob_AdmissionSafeguardsAndExplicitOrderID(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "d22_admission.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:      "ws://127.0.0.1:1/ws",
		KioskID:       "kiosk-d22",
		KioskSecret:   "d22-kiosk-secret",
		StateStore:    st,
		CUPSQueue:     "MockPrinter",
		DownloadDir:   tmpDir,
		IdleQRContent: "https://xeroxgo.test/qr",
		ScreenSink:    noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	validSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	baseCmd := contracts.PrintJobCommand{
		JobID:           "job-bad-1",
		OrderID:         "ord-bad-1",
		KioskID:         "kiosk-d22",
		DownloadURL:     canonicalTestDownloadURL("kiosk-d22", "ord-bad-1", "job-bad-1"),
		SHA256Checksum:  validSHA,
		TotalPages:      4,
		TotalSheets:     4,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 4,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}

	cases := []struct {
		name   string
		mutate func(c *contracts.PrintJobCommand)
	}{
		{name: "missing_order_id", mutate: func(c *contracts.PrintJobCommand) { c.OrderID = "" }},
		{name: "short_checksum", mutate: func(c *contracts.PrintJobCommand) { c.SHA256Checksum = "abcd" }},
		{name: "non_hex_checksum", mutate: func(c *contracts.PrintJobCommand) { c.SHA256Checksum = "zzzz" + validSHA[4:] }},
		{name: "zero_total_pages", mutate: func(c *contracts.PrintJobCommand) { c.TotalPages = 0 }},
		{name: "zero_total_sheets", mutate: func(c *contracts.PrintJobCommand) { c.TotalSheets = 0 }},
		{name: "zero_copies", mutate: func(c *contracts.PrintJobCommand) { c.Copies = 0 }},
		{name: "start_from_page_zero", mutate: func(c *contracts.PrintJobCommand) { c.StartFromPage = 0 }},
		{name: "start_from_page_exceeds_total", mutate: func(c *contracts.PrintJobCommand) { c.StartFromPage = 5 }},
		{name: "unsupported_duplex", mutate: func(c *contracts.PrintJobCommand) { c.Duplex = contracts.DuplexMode("INVALID_DUPLEX") }},
	}

	ctx := context.Background()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseCmd
			c.JobID = "job-reject-" + tc.name
			if tc.name != "missing_order_id" {
				c.DownloadURL = canonicalTestDownloadURL("kiosk-d22", c.OrderID, c.JobID)
			}
			_ = i
			tc.mutate(&c)
			client.handleIncomingJob(c)
			if persisted, err := st.GetJob(ctx, c.JobID); err == nil && persisted != nil {
				t.Fatalf("malformed command %s was durably admitted: %+v", tc.name, persisted)
			}
		})
	}
}
