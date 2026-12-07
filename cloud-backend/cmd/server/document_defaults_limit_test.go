package main

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
)

func setupLimitTestServer(t *testing.T) (*appServer, *http.ServeMux, string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "limit_test.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	jobsDir := filepath.Join(tmpDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatalf("failed to create jobs dir: %v", err)
	}

	cfg := &serverConfig{
		addr:          "localhost:0",
		dbPath:        dbPath,
		jobsDir:       jobsDir,
		devMode:       true,
		duplexEnabled: true,
	}

	hub := ws.NewHub(s)
	app := &appServer{
		cfg:      cfg,
		db:       s,
		hub:      hub,
		convWake: make(chan struct{}, 10),
	}

	_ = s.SetDetailedPricing(context.Background(), 300, 500, 800, 1000, false)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversions", app.handleCreateConversion)
	mux.HandleFunc("/api/documents/preview", app.handleDocumentPreview)
	mux.HandleFunc("/api/k/", app.handleUpload)

	return app, mux, jobsDir
}

func makeMultipartReq(t *testing.T, targetURL string, files []struct {
	field    string
	filename string
	size     int
}, extraFields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	for _, f := range files {
		part, err := writer.CreateFormFile(f.field, f.filename)
		if err != nil {
			t.Fatalf("CreateFormFile(%q) failed: %v", f.filename, err)
		}
		chunk := bytes.Repeat([]byte("A"), 64*1024)
		remaining := f.size
		for remaining > 0 {
			n := len(chunk)
			if remaining < n {
				n = remaining
			}
			if _, err := part.Write(chunk[:n]); err != nil {
				t.Fatalf("part.Write failed: %v", err)
			}
			remaining -= n
		}
	}

	for k, v := range extraFields {
		if err := writer.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%q) failed: %v", k, v)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, targetURL, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestDocumentLimit_ConversionBoundaryWithMultipartOverhead(t *testing.T) {
	_, mux, jobsDir := setupLimitTestServer(t)

	// 5. Below 50 MB accepted
	reqBelow := makeMultipartReq(t, "/api/conversions", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "below.docx", size: 49_999_999}}, map[string]string{"kiosk_id": "kiosk-test"})
	rrBelow := httptest.NewRecorder()
	mux.ServeHTTP(rrBelow, reqBelow)
	if rrBelow.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for 49,999,999-byte docx, got %d: %s", rrBelow.Code, rrBelow.Body.String())
	}

	// 6 & 8. Exactly 50,000,000 bytes + multipart overhead accepted
	reqExact := makeMultipartReq(t, "/api/conversions", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "exact.docx", size: 50_000_000}}, map[string]string{
		"kiosk_id": "kiosk-test",
		"padding":  strings.Repeat("x", 1024),
	})
	rrExact := httptest.NewRecorder()
	mux.ServeHTTP(rrExact, reqExact)
	if rrExact.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for exactly 50,000,000-byte docx with multipart overhead, got %d: %s", rrExact.Code, rrExact.Body.String())
	}

	// 7. 50,000,001 bytes rejected with HTTP 413
	reqOver := makeMultipartReq(t, "/api/conversions", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "over.docx", size: 50_000_001}}, map[string]string{"kiosk_id": "kiosk-test"})
	rrOver := httptest.NewRecorder()
	mux.ServeHTTP(rrOver, reqOver)
	if rrOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001-byte docx, got %d: %s", rrOver.Code, rrOver.Body.String())
	}

	// Verify no temp dirs left behind in jobsDir
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatalf("ReadDir(jobsDir) failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected jobsDir to be clean after conversion requests, found %d entries", len(entries))
	}
}

func TestDocumentLimit_PreviewAndUploadConsistentBoundaries(t *testing.T) {
	_, mux, jobsDir := setupLimitTestServer(t)

	// 8 & 9. Preview: 50,000,000 bytes + multipart overhead is NOT rejected with 413
	reqPrevExact := makeMultipartReq(t, "/api/documents/preview", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "exact.pdf", size: 50_000_000}}, map[string]string{
		"copies":  "1",
		"duplex":  "SIMPLEX",
		"padding": strings.Repeat("p", 1024),
	})
	rrPrevExact := httptest.NewRecorder()
	mux.ServeHTTP(rrPrevExact, reqPrevExact)
	if rrPrevExact.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("preview must not reject exactly 50,000,000-byte document with 413: %s", rrPrevExact.Body.String())
	}

	// 7 & 9. Preview: 50,000,001 bytes IS rejected with 413
	reqPrevOver := makeMultipartReq(t, "/api/documents/preview", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "over.pdf", size: 50_000_001}}, map[string]string{
		"copies": "1",
		"duplex": "SIMPLEX",
	})
	rrPrevOver := httptest.NewRecorder()
	mux.ServeHTTP(rrPrevOver, reqPrevOver)
	if rrPrevOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001-byte preview document, got %d: %s", rrPrevOver.Code, rrPrevOver.Body.String())
	}

	// 8 & 9. Upload: 50,000,000 bytes + multipart overhead is NOT rejected with 413
	reqUpExact := makeMultipartReq(t, "/api/k/kiosk-test/upload", []struct {
		field    string
		filename string
		size     int
	}{{field: "files", filename: "exact.pdf", size: 50_000_000}}, map[string]string{
		"copies": "1",
		"duplex": "SIMPLEX",
	})
	rrUpExact := httptest.NewRecorder()
	mux.ServeHTTP(rrUpExact, reqUpExact)
	if rrUpExact.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("upload must not reject exactly 50,000,000-byte document with 413: %s", rrUpExact.Body.String())
	}

	// 7 & 9. Upload: 50,000,001 bytes IS rejected with 413
	reqUpOver := makeMultipartReq(t, "/api/k/kiosk-test/upload", []struct {
		field    string
		filename string
		size     int
	}{{field: "files", filename: "over.pdf", size: 50_000_001}}, map[string]string{
		"copies": "1",
		"duplex": "SIMPLEX",
	})
	rrUpOver := httptest.NewRecorder()
	mux.ServeHTTP(rrUpOver, reqUpOver)
	if rrUpOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001-byte upload document, got %d: %s", rrUpOver.Code, rrUpOver.Body.String())
	}

	// 10. Combined order payload exceeding 50 MB (two 26,000,000-byte files = 52,000,000 bytes < 50 MiB) is rejected with 413
	reqCombinedOver := makeMultipartReq(t, "/api/k/kiosk-test/upload", []struct {
		field    string
		filename string
		size     int
	}{
		{field: "files", filename: "a.pdf", size: 26_000_000},
		{field: "files", filename: "b.pdf", size: 26_000_000},
	}, map[string]string{
		"metadata": `[{"copies":1,"duplex":"SIMPLEX","color_mode":"BW","orientation":"AUTO","pages_per_sheet":1},{"copies":1,"duplex":"SIMPLEX","color_mode":"BW","orientation":"AUTO","pages_per_sheet":1}]`,
	})
	rrCombinedOver := httptest.NewRecorder()
	mux.ServeHTTP(rrCombinedOver, reqCombinedOver)
	if rrCombinedOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for combined 52,000,000-byte order payload, got %d: %s", rrCombinedOver.Code, rrCombinedOver.Body.String())
	}

	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatalf("ReadDir(jobsDir) failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected jobsDir to be clean after preview/upload requests, found %d entries", len(entries))
	}
}

func TestDocumentLimit_OversizedGeneratedArtifactRejectedBeforeUpload(t *testing.T) {
	tmpDir := t.TempDir()
	jobsDir := filepath.Join(tmpDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}

	// 11a. prepareInputPDF rejects > 50,000,000-byte input and cleans up temp file
	overReader := bytes.NewReader(bytes.Repeat([]byte("B"), 50_000_001))
	_, err := prepareInputPDF(context.Background(), overReader, "oversized.pdf", jobsDir, "test_in_*", 1)
	if !errors.Is(err, objectstore.ErrTooLarge) {
		t.Fatalf("expected objectstore.ErrTooLarge from prepareInputPDF, got %v", err)
	}
	entries, _ := os.ReadDir(jobsDir)
	if len(entries) != 0 {
		t.Fatalf("expected jobsDir to be clean after ErrTooLarge, found %d entries", len(entries))
	}

	// 11b. Generated PDF exceeding 50,000,000 bytes is rejected by computeFileSizeAndSHA256 and uploadVerifiedFileToStore before objectstore Put
	generatedPath := filepath.Join(tmpDir, "generated_oversized.pdf")
	f, err := os.Create(generatedPath)
	if err != nil {
		t.Fatalf("os.Create failed: %v", err)
	}
	if err := f.Truncate(50_000_001); err != nil {
		_ = f.Close()
		t.Fatalf("Truncate failed: %v", err)
	}
	_ = f.Close()

	if _, _, err := computeFileSizeAndSHA256(generatedPath); !errors.Is(err, objectstore.ErrTooLarge) {
		t.Fatalf("expected objectstore.ErrTooLarge from computeFileSizeAndSHA256, got %v", err)
	}

	objStore, err := objectstore.NewLocalStore(filepath.Join(tmpDir, "store"))
	if err != nil {
		t.Fatalf("NewLocalStore failed: %v", err)
	}
	objKey := "orders/ord_test/job_oversized.pdf"
	if err := uploadVerifiedFileToStore(context.Background(), objStore, objKey, generatedPath, "application/pdf", 50_000_001); !errors.Is(err, objectstore.ErrTooLarge) {
		t.Fatalf("expected objectstore.ErrTooLarge from uploadVerifiedFileToStore, got %v", err)
	}
	if _, err := objStore.Head(context.Background(), objKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("oversized generated PDF must not be uploaded to object store (Head err=%v)", err)
	}
}
