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

	var gotAuth string
	var redirectMode atomic.Bool
	cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectMode.Load() {
			http.Redirect(w, r, evilServer.URL+"/steal", http.StatusFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer d22-kiosk-secret" {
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
		JobID:          "job-d22-1",
		OrderID:        "ord-d22-1",
		KioskID:        "kiosk-d22",
		DownloadURL:    canonicalTestDownloadURL("kiosk-d22", "ord-d22-1", "job-d22-1"),
		SHA256Checksum: pdfSHA,
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}

	// 1. Authenticated download succeeds with Bearer header.
	destPath := filepath.Join(tmpDir, "ok.pdf")
	if err := client.downloadAndVerify(context.Background(), cmd, destPath); err != nil {
		t.Fatalf("authenticated downloadAndVerify failed: %v", err)
	}
	if gotAuth != "Bearer d22-kiosk-secret" {
		t.Fatalf("expected Authorization Bearer header, got %q", gotAuth)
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
