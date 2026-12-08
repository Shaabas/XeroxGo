package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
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

func setupLimitTestServer(t *testing.T) (*appServer, *http.ServeMux, string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	multipartTmpDir := filepath.Join(tmpDir, "multipart_tmp")
	if err := os.MkdirAll(multipartTmpDir, 0700); err != nil {
		t.Fatalf("failed to create multipart tmp dir: %v", err)
	}
	t.Setenv("TMPDIR", multipartTmpDir)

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

	return app, mux, jobsDir, multipartTmpDir
}

func assertDirEmpty(t *testing.T, dir, label string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) failed: %v", label, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected %s to be clean, found %d entries: %v", label, len(entries), names)
	}
}

// buildValidSizedPDF generates a valid 1-page PDF of exact byte size targetSize
// by padding a PDF comment immediately before the xref table and adjusting startxref.
func buildValidSizedPDF(t *testing.T, targetSize int) []byte {
	t.Helper()
	var head bytes.Buffer
	head.WriteString("%PDF-1.4\n")
	offsets := make([]int, 5) // objects 1..4

	offsets[1] = head.Len()
	head.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	offsets[2] = head.Len()
	head.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	offsets[3] = head.Len()
	head.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>\nendobj\n")

	content := "BT /F1 12 Tf 72 720 Td (Valid 50MB PDF) Tj ET\n"
	offsets[4] = head.Len()
	fmt.Fprintf(&head, "4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(content), content)

	var tail bytes.Buffer
	tail.WriteString("xref\n0 5\n0000000000 65535 f \n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&tail, "%010d 00000 n \n", offsets[i])
	}
	tail.WriteString("trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n")
	tailSuffix := "\n%%EOF\n"

	// Exact size = head.Len() + len("% " + pad + "\n") + tail.Len() + len(startxrefDigits) + len(tailSuffix)
	padLen := targetSize - head.Len() - 3 - tail.Len() - 8 - len(tailSuffix)
	if padLen < 0 {
		t.Fatalf("targetSize %d too small", targetSize)
	}
	for iter := 0; iter < 5; iter++ {
		xrefOffset := head.Len() + 3 + padLen
		xrefStr := fmt.Sprintf("%d", xrefOffset)
		totalLen := xrefOffset + tail.Len() + len(xrefStr) + len(tailSuffix)
		if totalLen == targetSize {
			var out bytes.Buffer
			out.Grow(targetSize)
			out.Write(head.Bytes())
			out.WriteString("% ")
			out.Write(bytes.Repeat([]byte("P"), padLen))
			out.WriteByte('\n')
			out.Write(tail.Bytes())
			out.WriteString(xrefStr)
			out.WriteString(tailSuffix)
			if out.Len() != targetSize {
				t.Fatalf("internal size mismatch: got %d, want %d", out.Len(), targetSize)
			}
			return out.Bytes()
		}
		padLen += targetSize - totalLen
	}
	t.Fatalf("failed to converge on targetSize %d", targetSize)
	return nil
}

// buildIncompressibleValidPDF builds a valid 1-page PDF whose embedded Image XObject
// contains incompressible pseudo-random bytes so its normalized output exceeds 50,000,000 bytes
// while the input PDF itself remains below 50,000,000 bytes.
func buildIncompressibleValidPDF(t *testing.T, streamBytes int) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	raw := make([]byte, streamBytes)
	for i := 0; i < len(raw); i += 8 {
		v := rng.Uint64()
		for j := 0; j < 8 && i+j < len(raw); j++ {
			raw[i+j] = byte(v >> (8 * j))
		}
	}

	// 1-page PDF with 1xN grayscale raw image XObject referenced by the page content stream.
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 6) // objects 1..5

	offsets[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	offsets[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	offsets[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Im1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n")

	offsets[4] = buf.Len()
	fmt.Fprintf(&buf, "4 0 obj\n<< /Type /XObject /Subtype /Image /Width 1 /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Length %d >>\nstream\n", streamBytes, streamBytes)
	buf.Write(raw)
	buf.WriteString("\nendstream\nendobj\n")

	content := "q 100 0 0 100 50 50 cm /Im1 Do Q\n"
	offsets[5] = buf.Len()
	fmt.Fprintf(&buf, "5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(content), content)

	xrefOffset := buf.Len()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	buf.WriteString("trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n")
	fmt.Fprintf(&buf, "%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

func makeMultipartReqFromBytes(t *testing.T, targetURL string, files []struct {
	field    string
	filename string
	data     []byte
}, extraFields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	for _, f := range files {
		part, err := writer.CreateFormFile(f.field, f.filename)
		if err != nil {
			t.Fatalf("CreateFormFile(%q) failed: %v", f.filename, err)
		}
		if _, err := part.Write(f.data); err != nil {
			t.Fatalf("part.Write failed: %v", err)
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

func makeMultipartReqSized(t *testing.T, targetURL string, files []struct {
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

func TestDocumentLimit_MultipartMemoryThresholdAndConversionBoundary(t *testing.T) {
	if maxDocumentMultipartMemoryBytes != 1*1024*1024 {
		t.Fatalf("expected 1 MiB multipart memory threshold, got %d", maxDocumentMultipartMemoryBytes)
	}

	_, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	// 5. Below 50 MB (> 1 MiB so it spills to multipart temp file) accepted
	reqBelow := makeMultipartReqSized(t, "/api/conversions", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "below.docx", size: 49_999_999}}, map[string]string{"kiosk_id": "kiosk-test"})
	rrBelow := httptest.NewRecorder()
	mux.ServeHTTP(rrBelow, reqBelow)
	if rrBelow.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for 49,999,999-byte docx, got %d: %s", rrBelow.Code, rrBelow.Body.String())
	}
	assertDirEmpty(t, jobsDir, "jobsDir")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after accepted conversion")

	// 6 & 8. Exactly 50,000,000 bytes + multipart overhead accepted
	reqExact := makeMultipartReqSized(t, "/api/conversions", []struct {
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
	assertDirEmpty(t, jobsDir, "jobsDir")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after exact 50MB conversion")

	// 7. 50,000,001 bytes rejected with HTTP 413 and multipart temp files cleaned up
	reqOver := makeMultipartReqSized(t, "/api/conversions", []struct {
		field    string
		filename string
		size     int
	}{{field: "file", filename: "over.docx", size: 50_000_001}}, map[string]string{"kiosk_id": "kiosk-test"})
	rrOver := httptest.NewRecorder()
	mux.ServeHTTP(rrOver, reqOver)
	if rrOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 50,000,001-byte docx, got %d: %s", rrOver.Code, rrOver.Body.String())
	}
	assertDirEmpty(t, jobsDir, "jobsDir")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after rejected conversion")
}

func TestDocumentLimit_ValidExact50MBPDF_PreviewAndUpload(t *testing.T) {
	app, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	// Generate a valid 1-page PDF of exactly 50,000,000 bytes
	exactValidPDF := buildValidSizedPDF(t, 50_000_000)
	if len(exactValidPDF) != 50_000_000 {
		t.Fatalf("expected exact 50,000,000-byte PDF, got %d", len(exactValidPDF))
	}

	// 6, 8 & 9. Preview: valid 50,000,000-byte PDF + multipart overhead succeeds with HTTP 200 and accurate metadata
	reqPrev := makeMultipartReqFromBytes(t, "/api/documents/preview", []struct {
		field    string
		filename string
		data     []byte
	}{{field: "file", filename: "exact-valid.pdf", data: exactValidPDF}}, map[string]string{
		"copies":  "1",
		"duplex":  "SIMPLEX",
		"format":  "json",
		"padding": strings.Repeat("p", 1024),
	})
	rrPrev := httptest.NewRecorder()
	mux.ServeHTTP(rrPrev, reqPrev)
	if rrPrev.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid 50,000,000-byte preview PDF, got %d: %s", rrPrev.Code, rrPrev.Body.String())
	}
	var prevResp struct {
		TotalPages  int    `json:"normalized_pages"`
		TotalSheets int    `json:"total_sheets"`
		PricePaise  int64  `json:"total_price_paise"`
		Duplex      string `json:"duplex"`
	}
	if err := json.Unmarshal(rrPrev.Body.Bytes(), &prevResp); err != nil {
		t.Fatalf("unmarshal preview JSON failed: %v", err)
	}
	if prevResp.TotalPages != 1 || prevResp.TotalSheets != 1 || prevResp.PricePaise != 300 || prevResp.Duplex != "SIMPLEX" {
		t.Fatalf("unexpected preview response for valid 50MB PDF: %+v", prevResp)
	}
	assertDirEmpty(t, jobsDir, "jobsDir after preview")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after preview")

	// 6, 8 & 9. Upload: valid 50,000,000-byte PDF + multipart overhead succeeds with HTTP 200 and persists order + artifact
	reqUp := makeMultipartReqFromBytes(t, "/api/k/kiosk-test/upload", []struct {
		field    string
		filename string
		data     []byte
	}{{field: "files", filename: "exact-valid.pdf", data: exactValidPDF}}, map[string]string{
		"copies": "1",
		"duplex": "SIMPLEX",
	})
	rrUp := httptest.NewRecorder()
	mux.ServeHTTP(rrUp, reqUp)
	if rrUp.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid 50,000,000-byte upload PDF, got %d: %s", rrUp.Code, rrUp.Body.String())
	}
	var upResp struct {
		OrderID         string `json:"order_id"`
		JobID           string `json:"job_id"`
		DisplayCode     string `json:"display_code"`
		TotalPricePaise int64  `json:"total_price_paise"`
	}
	if err := json.Unmarshal(rrUp.Body.Bytes(), &upResp); err != nil {
		t.Fatalf("unmarshal upload JSON failed: %v", err)
	}
	if upResp.OrderID == "" || upResp.JobID == "" || len(upResp.DisplayCode) != 4 || upResp.TotalPricePaise != 300 {
		t.Fatalf("unexpected upload response for valid 50MB PDF: %+v", upResp)
	}

	persistedOrder, err := app.db.GetOrder(context.Background(), upResp.OrderID)
	if err != nil || persistedOrder == nil {
		t.Fatalf("expected persisted order %q in DB, got err=%v", upResp.OrderID, err)
	}
	objStore, err := app.getObjectStore()
	if err != nil {
		t.Fatalf("getObjectStore failed: %v", err)
	}
	objKey, err := objectstore.OrderJobObjectKey(upResp.OrderID, upResp.JobID)
	if err != nil {
		t.Fatalf("OrderJobObjectKey failed: %v", err)
	}
	if info, err := objStore.Head(context.Background(), objKey); err != nil || info.SizeBytes <= 0 {
		t.Fatalf("expected uploaded object %q in object store, got err=%v info=%+v", objKey, err, info)
	}

	assertDirEmpty(t, jobsDir, "jobsDir after upload")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after upload")
}

func TestDocumentLimit_NegativeBoundariesAndCombinedOrderLimit(t *testing.T) {
	_, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	// 7 & 9. Preview: 50,000,001 bytes rejected with 413
	reqPrevOver := makeMultipartReqSized(t, "/api/documents/preview", []struct {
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

	// 7 & 9. Upload: 50,000,001 bytes rejected with 413
	reqUpOver := makeMultipartReqSized(t, "/api/k/kiosk-test/upload", []struct {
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

	// 10. Combined order payload exceeding 50 MB (two 26,000,000-byte files = 52,000,000 bytes < 50 MiB) rejected with 413
	reqCombinedOver := makeMultipartReqSized(t, "/api/k/kiosk-test/upload", []struct {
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

	assertDirEmpty(t, jobsDir, "jobsDir after negative boundary checks")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after negative boundary checks")
}

func TestDocumentLimit_OversizedGeneratedOutputRejectedInLifecycle(t *testing.T) {
	app, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	// 11. Build a valid 1-page PDF under 50,000,000 bytes (~49,999,500 bytes) containing
	// an incompressible image XObject so normalization/imposition pushes output > 50,000,000 bytes.
	inputPDF := buildIncompressibleValidPDF(t, 49_999_000)
	if len(inputPDF) >= 50_000_000 {
		t.Fatalf("test setup error: input PDF must be < 50,000,000 bytes, got %d", len(inputPDF))
	}

	req := makeMultipartReqFromBytes(t, "/api/k/kiosk-test/upload", []struct {
		field    string
		filename string
		data     []byte
	}{{field: "files", filename: "expand-on-norm.pdf", data: inputPDF}}, map[string]string{
		"copies": "1",
		"duplex": "SIMPLEX",
	})
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected HTTP 413 when normalized PDF exceeds 50 MB, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify no durable order was created and no object was uploaded to objectstore
	var orderCount int
	if err := app.db.DB().QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&orderCount); err != nil {
		t.Fatalf("query orders count failed: %v", err)
	}
	if orderCount != 0 {
		t.Fatalf("expected 0 durable orders after oversized generated PDF rejection, got %d", orderCount)
	}

	objStore, err := app.getObjectStore()
	if err != nil {
		t.Fatalf("getObjectStore failed: %v", err)
	}
	if entries, err := objStore.List(context.Background(), "orders/", 10, 0); err != nil {
		t.Fatalf("objStore.List failed: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("expected 0 uploaded objects after oversized generated PDF rejection, got %d", len(entries))
	}

	assertDirEmpty(t, jobsDir, "jobsDir after oversized generated PDF rejection")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after oversized generated PDF rejection")
}
