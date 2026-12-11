package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/pkg/contracts"
)

func setupLimitTestServer(t *testing.T) (*appServer, http.Handler, string, string) {
	t.Helper()
	multipartTmpDir := filepath.Join(t.TempDir(), "multipart_tmp")
	if err := os.MkdirAll(multipartTmpDir, 0700); err != nil {
		t.Fatalf("failed to create multipart tmp dir: %v", err)
	}
	t.Setenv("TMPDIR", multipartTmpDir)

	fake := objectstore.NewFakeStore()
	app, _, jobsDir := setupD21AppServer(t, testViewingStore{fake})
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = true
	app.cfg.duplexEnabled = true

	if err := app.db.SetDetailedPricing(context.Background(), 300, 500, 800, 1000, false); err != nil {
		t.Fatalf("SetDetailedPricing: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.routes().ServeHTTP)
	mux.HandleFunc("/ws", app.hub.ServeHTTP)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, cancel := connectKioskWithHealth(t, srv.URL, "kiosk-test", contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        100,
		ConfiguredTrayCapacity: 250,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
	})
	t.Cleanup(cancel)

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

	// Below 50 MB (> 1 MiB so it spills to multipart temp file) accepted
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

	// Exactly 50,000,000 bytes + multipart overhead accepted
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

	// 50,000,001 bytes rejected with HTTP 413 and multipart temp files cleaned up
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

func TestDocumentLimit_ValidExact50MBPDF_DraftUploadAndSubmit(t *testing.T) {
	app, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	exactValidPDF := buildValidSizedPDF(t, 50_000_000)
	if len(exactValidPDF) != 50_000_000 {
		t.Fatalf("expected exact 50,000,000-byte PDF, got %d", len(exactValidPDF))
	}

	sub := submitDraftOrderForTest(t, app, mux, "kiosk-test", [][]byte{exactValidPDF}, []string{"exact-valid.pdf"}, []docItemMeta{{
		Copies:    1,
		Duplex:    "SIMPLEX",
		ColorMode: "BW",
	}})
	orderID, _ := sub["order_id"].(string)
	if orderID == "" {
		t.Fatalf("missing order_id in submission response: %+v", sub)
	}
	if got := int64(sub["total_price_paise"].(float64)); got != 300 {
		t.Fatalf("expected total_price_paise=300 for valid 50MB 1-page PDF, got %d", got)
	}

	ord, err := app.db.GetOrder(context.Background(), orderID)
	if err != nil || ord == nil || len(ord.Documents) != 1 {
		t.Fatalf("GetOrder(%s) failed: ord=%+v err=%v", orderID, ord, err)
	}
	objStore, err := app.getObjectStore()
	if err != nil {
		t.Fatalf("getObjectStore failed: %v", err)
	}
	if info, err := objStore.Head(context.Background(), ord.Documents[0].ObjectKey); err != nil || info.SizeBytes != 50_000_000 {
		t.Fatalf("expected 50MB object %q in object store, got err=%v info=%+v", ord.Documents[0].ObjectKey, err, info)
	}

	assertDirEmpty(t, jobsDir, "jobsDir after exact 50MB draft submit")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after exact 50MB draft submit")
}

func TestDocumentLimit_NegativeBoundariesAndCombinedOrderLimit(t *testing.T) {
	app, mux, jobsDir, multipartTmpDir := setupLimitTestServer(t)

	const origin = "https://xeroxgo.example"
	root := doDraftReq(t, mux, http.MethodPost, "/api/drafts", nil, nil, origin)
	if root.Code != http.StatusCreated {
		t.Fatalf("create draft: %d %s", root.Code, root.Body.String())
	}
	cookies := root.Result().Cookies()
	var draft struct {
		ID string `json:"draft_id"`
	}
	_ = json.Unmarshal(root.Body.Bytes(), &draft)

	// 1. Single document > 50,000,000 bytes rejected on draft document registration with 413
	recOver := doDraftReq(t, mux, http.MethodPost, "/api/drafts/documents", map[string]any{
		"document_id":         "doc_over_50mb_1",
		"filename":            "over.pdf",
		"expected_size_bytes": 50_000_001,
	}, cookies, origin)
	if recOver.Code != http.StatusBadRequest && recOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 400/413 for 50,000,001-byte draft document, got %d: %s", recOver.Code, recOver.Body.String())
	}

	// 2. Combined order payload exceeding 50,000,000 bytes (two 26,000,000-byte PDFs = 52,000,000 bytes) rejected on submit
	pdf26M := buildValidSizedPDF(t, 26_000_000)
	sum := sha256.Sum256(pdf26M)
	_ = hex.EncodeToString(sum[:])

	doc1ID, _ := addTestDirectDocument(t, mux, cookies, "a.pdf", pdf26M)
	app.processNextDraftVerification(context.Background())
	doc2ID, _ := addTestDirectDocument(t, mux, cookies, "b.pdf", pdf26M)
	app.processNextDraftVerification(context.Background())

	subBody, _ := json.Marshal(map[string]any{
		"kiosk_id": "kiosk-test",
		"documents": []map[string]any{
			{"document_id": doc1ID, "options": map[string]any{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "pages_per_sheet": 1, "orientation": "AUTO"}},
			{"document_id": doc2ID, "options": map[string]any{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "pages_per_sheet": 1, "orientation": "AUTO"}},
		},
	})
	subReq := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", bytes.NewReader(subBody))
	subReq.Header.Set("Origin", origin)
	subReq.Header.Set("Idempotency-Key", "idem-combined-over-1")
	for _, ck := range cookies {
		subReq.AddCookie(ck)
	}
	recCombined := httptest.NewRecorder()
	mux.ServeHTTP(recCombined, subReq)
	if recCombined.Code == http.StatusAccepted {
		loc := recCombined.Header().Get("Location")
		app.processOneDraftSubmission(context.Background())
		poll := doDraftReq(t, mux, http.MethodGet, loc, nil, cookies, origin)
		if strings.Contains(poll.Body.String(), `"ACCEPTED"`) {
			t.Fatalf("expected combined 52,000,000-byte submission to be rejected, got ACCEPTED: %s", poll.Body.String())
		}
	} else if recCombined.Code != http.StatusRequestEntityTooLarge && recCombined.Code != http.StatusBadRequest {
		t.Fatalf("expected 413/400 for combined 52,000,000-byte draft submission, got %d: %s", recCombined.Code, recCombined.Body.String())
	}

	assertDirEmpty(t, jobsDir, "jobsDir after negative boundary checks")
	assertDirEmpty(t, multipartTmpDir, "multipartTmpDir after negative boundary checks")
}
