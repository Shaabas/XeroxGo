package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func TestDraftSubmissionLifecycle(t *testing.T) {
	ctx := context.Background()
	fake := objectstore.NewFakeStore()
	app, db, jobsDir := setupD21AppServer(t, fake)
	app.cfg.independentUploadsEnabled = true
	h := app.routes()
	const origin = "https://xeroxgo.example"
	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, origin)
	cookies := root.Result().Cookies()
	if root.Code != 201 {
		t.Fatal(root.Body.String())
	}
	var draft struct {
		ID string `json:"draft_id"`
	}
	if err := json.Unmarshal(root.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	docKeys := map[string]string{}
	add := func(filename string, data []byte, pages int) string {
		t.Helper()
		hash := sha256.Sum256(data)
		r := doDraftReq(t, h, "POST", "/api/drafts/documents", map[string]any{"filename": filename, "expected_size_bytes": len(data), "expected_sha256": hex.EncodeToString(hash[:]), "content_type": "application/pdf"}, cookies, origin)
		var fields map[string]any
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &fields) != nil {
			t.Fatalf("admit: %d %s", r.Code, r.Body)
		}
		id, key := fields["document_id"].(string), fields["object_key"].(string)
		docKeys[id] = key
		fake.PutDirect(key, data, "application/pdf")
		r = doDraftReq(t, h, "POST", "/api/drafts/documents/"+id+"/complete", map[string]string{"attempt_id": fields["attempt_id"].(string)}, cookies, origin)
		if r.Code != 202 {
			t.Fatalf("complete: %d %s", r.Code, r.Body)
		}
		app.processNextDraftVerification(ctx)
		metadata := doDraftReq(t, h, "GET", "/api/drafts/documents/"+id, nil, cookies, "")
		var status struct {
			PageCount int    `json:"page_count"`
			URL       string `json:"source_pdf_url"`
		}
		if metadata.Code != 200 || json.Unmarshal(metadata.Body.Bytes(), &status) != nil || status.PageCount != pages {
			t.Fatalf("source metadata: %d %s", metadata.Code, metadata.Body)
		}
		preview := doDraftReq(t, h, "GET", status.URL, nil, cookies, "")
		if preview.Code != 200 || !bytes.HasPrefix(preview.Body.Bytes(), []byte("%PDF")) {
			t.Fatalf("source preview: %d", preview.Code)
		}
		if anonymous := doDraftReq(t, h, "GET", status.URL, nil, nil, ""); anonymous.Code != 401 {
			t.Fatalf("source access without owner: %d", anonymous.Code)
		}
		return id
	}
	one := add("first.pdf", buildValidSizedPDF(t, 49_999_999), 1)
	data := createTestPDFBytes(t, t.TempDir(), 2)
	two := add("second.pdf", data, 2)
	image := add("photo.png", encodeTestPNG(60, 40), 1)
	var docx bytes.Buffer
	archive := zip.NewWriter(&docx)
	for path, content := range map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels":         `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Office source PDF test</w:t></w:r></w:p></w:body></w:document>`,
	} {
		entry, err := archive.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	office := add("notes.docx", docx.Bytes(), 1)
	preparedImage, err := db.GetDraftSourcePDF(ctx, draft.ID, image)
	if err != nil || preparedImage.Key == docKeys[image] {
		t.Fatalf("prepared image: %+v %v", preparedImage, err)
	}
	preparedOffice, err := db.GetDraftSourcePDF(ctx, draft.ID, office)
	if err != nil || preparedOffice.Key == docKeys[office] {
		t.Fatalf("prepared Office input: %+v %v", preparedOffice, err)
	}
	body := `{"kiosk_id":"test-kiosk","documents":[{"document_id":"` + one + `","options":{"copies":2}},{"document_id":"` + two + `"},{"document_id":"` + image + `"},{"document_id":"` + office + `"}]}`
	submit := func(key, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", origin+"/api/drafts/submissions", strings.NewReader(payload))
		req.Header.Set("Origin", origin)
		req.Header.Set("Idempotency-Key", key)
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	first := submit("first", body)
	if first.Code != 202 {
		t.Fatalf("first: %d %s", first.Code, first.Body)
	}
	path := first.Header().Get("Location")
	if retry := submit("first", body); retry.Header().Get("Location") != path || retry.Code != 202 {
		t.Fatal("identical request did not replay")
	}
	if retry := submit("first", strings.Replace(body, "copies\":2", "copies\":1", 1)); retry.Code != 409 {
		t.Fatal("changed request did not conflict")
	}
	if retry := submit("other", body); retry.Code != 409 {
		t.Fatal("competing request did not conflict")
	}
	bad := bytes.Clone(data)
	bad[len(bad)-1] ^= 1
	fake.PutDirect(docKeys[two], bad, "application/pdf")
	var uploads []string
	fake.OnPut = func(_ context.Context, key string, _ []byte, _ string) error {
		uploads = append(uploads, key)
		return nil
	}
	assertClean := func() {
		t.Helper()
		if err := filepath.WalkDir(jobsDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				t.Errorf("unexpected retained temporary file %s", path)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	fake.OnGet = func(_ context.Context, key string) error {
		if key == docKeys[two] {
			assertClean()
			if len(uploads) != 1 {
				t.Errorf("first document must be uploaded before downloading second: %v", uploads)
			}
		}
		return nil
	}
	app.processOneDraftSubmission(ctx)
	poll := func(location string) *httptest.ResponseRecorder {
		return doDraftReq(t, h, "GET", location, nil, cookies, "")
	}
	if response := poll(path); !strings.Contains(response.Body.String(), "failed integrity check") {
		t.Fatal(response.Body.String())
	}
	assertClean()
	if len(uploads) != 1 {
		t.Fatalf("expected one staged artifact before failure: %v", uploads)
	}
	artifact, err := db.GetArtifact(ctx, uploads[0])
	if err != nil || artifact == nil || artifact.State != store.ArtifactStateDeletePending {
		t.Fatalf("failed submission artifact: %+v %v", artifact, err)
	}
	if order, err := db.GetOrder(ctx, artifact.OwnerID); order != nil || err != nil {
		t.Fatalf("failed submission created an order: %+v %v", order, err)
	}
	fake.OnGet = nil
	fake.OnPut = nil
	fake.PutDirect(docKeys[two], data, "application/pdf")

	// Two concurrent new keys can acquire only one pending slot.
	var wg sync.WaitGroup
	keys := []string{"second", "third"}
	results := make([]*httptest.ResponseRecorder, 2)
	for i, key := range keys {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = submit(key, body) }()
	}
	wg.Wait()
	if results[0].Code != 202 {
		results[0], results[1] = results[1], results[0]
		keys[0], keys[1] = keys[1], keys[0]
	}
	if results[0].Code != 202 || results[1].Code != 409 {
		t.Fatalf("codes %d and %d", results[0].Code, results[1].Code)
	}
	path = results[0].Header().Get("Location")

	// Expire a lease held by a worker that stopped before publishing.
	stale, err := db.ClaimDraftSubmission(ctx, "stopped-worker", time.Nanosecond)
	if err != nil || stale == nil {
		t.Fatalf("claim: %+v %v", stale, err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(app.cfg.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app.db = db
	app.hub = ws.NewHub(db)
	preparedReads := map[string]int{}
	fake.OnGet = func(_ context.Context, key string) error { preparedReads[key]++; return nil }
	if !app.processOneDraftSubmission(ctx) {
		t.Fatal("worker did not recover expired lease")
	}
	response := poll(path)
	if files, err := os.ReadDir(jobsDir); err != nil || len(files) != 0 {
		t.Fatalf("workspace not cleaned after success: %v %v", files, err)
	}
	var accepted struct {
		State   string
		Order   string    `json:"order_id"`
		PIN     string    `json:"display_code"`
		Expires time.Time `json:"pin_expires_at"`
		Price   int       `json:"total_price_paise"`
		Token   string    `json:"recovery_token"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &accepted); err != nil || accepted.State != "ACCEPTED" || accepted.Price != 1200 || accepted.Token == "" || accepted.PIN == "" || time.Until(accepted.Expires) < 9*time.Minute {
		t.Fatalf("accepted: %s %v", response.Body, err)
	}
	ord, err := db.GetOrder(ctx, accepted.Order)
	if err != nil || len(ord.Documents) != 4 || ord.Documents[0].Copies != 2 {
		t.Fatalf("order %+v %v", ord, err)
	}
	if preparedReads[preparedImage.Key] != 1 || preparedReads[preparedOffice.Key] != 1 {
		t.Fatalf("order did not reuse converted PDFs: %v", preparedReads)
	}
	if preparedReads[docKeys[image]] != 0 || preparedReads[docKeys[office]] != 0 {
		t.Fatalf("redundant original-object download for converted documents: %v", preparedReads)
	}
	if ord.Documents[2].OriginalFilename != "photo.png" || ord.Documents[3].OriginalFilename != "notes.docx" {
		t.Fatalf("original filenames lost: %+v", ord.Documents)
	}
	if err = db.FailDraftSubmission(ctx, stale, "SOURCE_UNAVAILABLE", "stale failure"); err != nil {
		t.Fatal(err)
	}
	if after := poll(path); after.Body.String() != response.Body.String() {
		t.Fatal("stale worker altered accepted result")
	}
	if retry := submit(keys[0], body); retry.Code != 200 || retry.Body.String() != response.Body.String() {
		t.Fatalf("accepted retry changed the receipt: %d %s", retry.Code, retry.Body)
	}
	if retry := submit("fourth", body); retry.Code != 409 {
		t.Fatal("accepted draft permitted another submission")
	}
	if err = db.RevokeCustomerDraft(ctx, draft.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if preview := doDraftReq(t, h, "GET", "/api/drafts/documents/"+image+"/source.pdf", nil, cookies, ""); preview.Code != 401 {
		t.Fatalf("revoked preview: %d", preview.Code)
	}
	if err = db.AuthorizeDraftSourcePDFCleanup(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if artifact, err := db.GetArtifact(ctx, preparedImage.Key); err != nil || artifact.State != store.ArtifactStateDeletePending {
		t.Fatalf("revoked prepared artifact: %+v %v", artifact, err)
	}
	ord, err = db.GetOrder(ctx, accepted.Order)
	if err != nil || ord.ClaimToken != accepted.Token || !ord.PINExpiresAt.Equal(accepted.Expires) {
		t.Fatalf("revocation altered order: %+v %v", ord, err)
	}
}

func TestDraftSubmission_EarlyRejectionStructuredCodesAndAvailability(t *testing.T) {
	ctx := context.Background()
	fake := objectstore.NewFakeStore()
	app, db, _ := setupD21AppServer(t, fake)
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = false
	h := app.routes()
	const origin = "https://xeroxgo.example"

	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, origin)
	if root.Code != 201 {
		t.Fatalf("create draft: %d %s", root.Code, root.Body.String())
	}
	cookies := root.Result().Cookies()
	var draft struct {
		ID string `json:"draft_id"`
	}
	if err := json.Unmarshal(root.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}

	pdfBytes := createTestPDFBytes(t, t.TempDir(), 1)
	pdfHash := sha256.Sum256(pdfBytes)
	pdfHex := hex.EncodeToString(pdfHash[:])
	var docIDs []string
	copiesPerDoc := []int{12, 12, 12, 12, 11} // 59 total sheets across 5 documents
	for i := 0; i < 5; i++ {
		admit := doDraftReq(t, h, "POST", "/api/drafts/documents", map[string]any{
			"filename":            "doc.pdf",
			"expected_size_bytes": len(pdfBytes),
			"expected_sha256":     pdfHex,
			"content_type":        "application/pdf",
		}, cookies, origin)
		if admit.Code != 201 {
			t.Fatalf("admit %d: %d %s", i, admit.Code, admit.Body.String())
		}
		var ab map[string]any
		_ = json.Unmarshal(admit.Body.Bytes(), &ab)
		docID := ab["document_id"].(string)
		attID := ab["attempt_id"].(string)
		objKey := ab["object_key"].(string)
		if err := fake.Put(ctx, objKey, bytes.NewReader(pdfBytes), int64(len(pdfBytes)), "application/pdf"); err != nil {
			t.Fatal(err)
		}
		comp := doDraftReq(t, h, "POST", "/api/drafts/documents/"+docID+"/complete", map[string]any{"attempt_id": attID}, cookies, origin)
		if comp.Code != 202 {
			t.Fatalf("complete %d: %d", i, comp.Code)
		}
		app.processNextDraftVerification(ctx)
		docIDs = append(docIDs, docID)
	}

	docsPayload := make([]map[string]any, 0, len(docIDs))
	for i, id := range docIDs {
		docsPayload = append(docsPayload, map[string]any{
			"document_id": id,
			"options": map[string]any{
				"copies":          copiesPerDoc[i],
				"duplex":          "SIMPLEX",
				"color_mode":      "BW",
				"page_range":      "",
				"orientation":     "AUTO",
				"pages_per_sheet": 1,
			},
		})
	}
	subBody := map[string]any{"kiosk_id": "kiosk-demo", "documents": docsPayload}

	app.hub = ws.NewHub(db)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()

	submitWithKey := func(key string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(subBody)
		req := httptest.NewRequest(http.MethodPost, "https://xeroxgo.example/api/drafts/submissions", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("Idempotency-Key", key)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	submitAndRun := func(key string) (int, map[string]any) {
		rec := submitWithKey(key)
		if rec.Code != 202 && rec.Code != 200 {
			return rec.Code, nil
		}
		loc := rec.Header().Get("Location")
		app.processOneDraftSubmission(ctx)
		pollRec := doDraftReq(t, h, "GET", loc, nil, cookies, "")
		var body map[string]any
		_ = json.Unmarshal(pollRec.Body.Bytes(), &body)
		return pollRec.Code, body
	}

	mkHealthy := func(sheets int) contracts.PrinterHealth {
		now := time.Now().UTC()
		return contracts.PrinterHealth{
			Online:                 true,
			State:                  "IDLE",
			EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
			LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
			PaperTrayStatus:        "OK",
			EstimatedSheets:        sheets,
			ConfiguredTrayCapacity: 250,
			InventoryCalibrated:    true,
			ExecutionSafe:          true,
			TonerLevelKnown:        true,
			TonerLevelPercent:      90,
			DrumLifeKnown:          true,
			DrumLifePercent:        95,
			EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, contracts.DefaultTelemetryMaxAge),
			UpdatedAt: now,
		}
	}

	getCalls := 0
	putCalls := 0
	fake.OnGet = func(_ context.Context, _ string) error { getCalls++; return nil }
	fake.OnPut = func(_ context.Context, _ string, _ []byte, _ string) error { putCalls++; return nil }

	// 1. Unavailable kiosk (PRINTER_OFFLINE) rejected in early feasibility before any object download/upload or artifact staging.
	code, res := submitAndRun("sub-offline-1")
	if code != 200 || res["state"] != "FAILED" || res["code"] != "PRINTER_OFFLINE" {
		t.Fatalf("expected PRINTER_OFFLINE failure, got status=%d body=%+v", code, res)
	}
	if getCalls != 0 || putCalls != 0 {
		t.Fatalf("early offline rejection performed expensive object transfer: gets=%d puts=%d", getCalls, putCalls)
	}
	var artifactCount int
	if err := db.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM document_artifacts WHERE kind=?", store.ArtifactKindOrderJobPDF).Scan(&artifactCount); err != nil || artifactCount != 0 {
		t.Fatalf("expected 0 order artifacts after early rejection, got %d (err=%v)", artifactCount, err)
	}

	// 2. Connect healthy kiosk with only 30 sheets; 59-sheet order must be rejected with INSUFFICIENT_PAPER before any normalization/staging.
	connLow, cancelLow := connectKioskWithHealth(t, srv.URL, "kiosk-demo", mkHealthy(30))
	code, res = submitAndRun("sub-paper-1")
	cancelLow()
	_ = connLow.CloseNow()
	time.Sleep(50 * time.Millisecond)
	if code != 200 || res["state"] != "FAILED" || res["code"] != "INSUFFICIENT_PAPER" {
		t.Fatalf("expected INSUFFICIENT_PAPER failure, got status=%d body=%+v", code, res)
	}
	if getCalls != 0 || putCalls != 0 {
		t.Fatalf("early 59-sheet insufficient paper rejection performed expensive object transfer: gets=%d puts=%d", getCalls, putCalls)
	}
	if err := db.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM document_artifacts WHERE kind=?", store.ArtifactKindOrderJobPDF).Scan(&artifactCount); err != nil || artifactCount != 0 {
		t.Fatalf("expected 0 order artifacts after early insufficient paper rejection, got %d (err=%v)", artifactCount, err)
	}

	// 3. Availability change after early validation is caught at final acceptance.
	connRace, cancelRace := connectKioskWithHealth(t, srv.URL, "kiosk-demo", mkHealthy(100))
	disconnectedMidFlight := false
	fake.OnGet = func(_ context.Context, _ string) error {
		getCalls++
		if !disconnectedMidFlight {
			disconnectedMidFlight = true
			cancelRace()
			_ = connRace.CloseNow()
			time.Sleep(50 * time.Millisecond)
		}
		return nil
	}
	code, res = submitAndRun("sub-race-offline")
	fake.OnGet = func(_ context.Context, _ string) error { getCalls++; return nil }
	if code != 200 || res["state"] != "FAILED" || res["code"] != "PRINTER_OFFLINE" {
		t.Fatalf("expected final acceptance PRINTER_OFFLINE after mid-flight disconnect, got status=%d body=%+v", code, res)
	}

	// 4. Reconnect with 100 sheets: 59-sheet order succeeds; duplicate submission key cannot create duplicate order.
	connOK, cancelOK := connectKioskWithHealth(t, srv.URL, "kiosk-demo", mkHealthy(100))
	defer func() {
		cancelOK()
		_ = connOK.CloseNow()
	}()
	code, res = submitAndRun("sub-accept-59")
	if code != 200 || res["state"] != "ACCEPTED" || int(res["total_sheets"].(float64)) != 59 {
		t.Fatalf("expected ACCEPTED 59-sheet order, got status=%d body=%+v", code, res)
	}
	dupRec := submitWithKey("sub-accept-59")
	if dupRec.Code != 200 {
		t.Fatalf("expected idempotent 200 on duplicate key, got %d %s", dupRec.Code, dupRec.Body.String())
	}
	var orderCount int
	if err := db.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM orders").Scan(&orderCount); err != nil || orderCount != 1 {
		t.Fatalf("expected exactly 1 order after duplicate submission, got %d (err=%v)", orderCount, err)
	}
}

func TestDraftSubmission_SixUpAndStorageTimeoutFailures(t *testing.T) {
	ctx := context.Background()
	fake := objectstore.NewFakeStore()
	app, db, _ := setupD21AppServer(t, fake)
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = false
	h := app.routes()
	const origin = "https://xeroxgo.example"

	srv := httptest.NewServer(h)
	defer srv.Close()

	now := time.Now().UTC()
	conn, cancel := connectKioskWithHealth(t, srv.URL, "kiosk-demo", contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        50,
		ConfiguredTrayCapacity: 250,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
		TonerLevelKnown:        true,
		TonerLevelPercent:      90,
		DrumLifeKnown:          true,
		DrumLifePercent:        95,
		EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, contracts.DefaultTelemetryMaxAge),
		UpdatedAt:              now,
	})
	defer func() {
		cancel()
		_ = conn.CloseNow()
	}()

	root := doDraftReq(t, h, "POST", "/api/drafts", nil, nil, origin)
	if root.Code != 201 {
		t.Fatalf("create draft: %d", root.Code)
	}
	cookies := root.Result().Cookies()

	sixPagePDF := createTestPDFBytes(t, t.TempDir(), 6)
	hash := sha256.Sum256(sixPagePDF)
	admit := doDraftReq(t, h, "POST", "/api/drafts/documents", map[string]any{
		"filename":            "six.pdf",
		"expected_size_bytes": len(sixPagePDF),
		"expected_sha256":     hex.EncodeToString(hash[:]),
		"content_type":        "application/pdf",
	}, cookies, origin)
	if admit.Code != 201 {
		t.Fatalf("admit: %d %s", admit.Code, admit.Body.String())
	}
	var ab map[string]any
	_ = json.Unmarshal(admit.Body.Bytes(), &ab)
	docID := ab["document_id"].(string)
	if err := fake.Put(ctx, ab["object_key"].(string), bytes.NewReader(sixPagePDF), int64(len(sixPagePDF)), "application/pdf"); err != nil {
		t.Fatal(err)
	}
	comp := doDraftReq(t, h, "POST", "/api/drafts/documents/"+docID+"/complete", map[string]any{"attempt_id": ab["attempt_id"].(string)}, cookies, origin)
	if comp.Code != 202 {
		t.Fatalf("complete: %d", comp.Code)
	}
	app.processNextDraftVerification(ctx)

	subBody := map[string]any{
		"kiosk_id": "kiosk-demo",
		"documents": []map[string]any{{
			"document_id": docID,
			"options": map[string]any{
				"copies":          1,
				"duplex":          "SIMPLEX",
				"color_mode":      "BW",
				"page_range":      "",
				"orientation":     "AUTO",
				"pages_per_sheet": 6,
			},
		}},
	}
	submitKey := func(key string) string {
		raw, _ := json.Marshal(subBody)
		req := httptest.NewRequest("POST", "https://xeroxgo.example/api/drafts/submissions", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("Idempotency-Key", key)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 202 {
			t.Fatalf("submit %s: %d %s", key, rec.Code, rec.Body.String())
		}
		return rec.Header().Get("Location")
	}

	// 1. Temporary storage failure -> FAILED with TEMPORARY_UNAVAILABLE (not stuck in PROCESSING)
	fake.OnGet = func(_ context.Context, _ string) error { return errors.New("storage timeout") }
	locStorage := submitKey("sub-storage-err")
	app.processOneDraftSubmission(ctx)
	fake.OnGet = nil
	pollStorage := doDraftReq(t, h, "GET", locStorage, nil, cookies, "")
	var bodyStorage map[string]any
	_ = json.Unmarshal(pollStorage.Body.Bytes(), &bodyStorage)
	if bodyStorage["state"] != "FAILED" || bodyStorage["code"] != "TEMPORARY_UNAVAILABLE" {
		t.Fatalf("expected FAILED/TEMPORARY_UNAVAILABLE on storage error, got %+v", bodyStorage)
	}

	// 2. Worker deadline expiry -> FAILED with PROCESSING_TIMEOUT (not DOCUMENT_PROCESSING_FAILED)
	locTimeout := submitKey("sub-deadline-err")
	subClaimed, err := db.ClaimDraftSubmission(ctx, "lease-timeout", time.Minute)
	if err != nil || subClaimed == nil {
		t.Fatalf("claim failed: %v %+v", err, subClaimed)
	}
	expiredCtx, expiredCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer expiredCancel()
	codeTimeout, msgTimeout := app.processDraftSubmission(expiredCtx, subClaimed)
	if codeTimeout != "PROCESSING_TIMEOUT" || msgTimeout == "" {
		t.Fatalf("expected PROCESSING_TIMEOUT, got code=%q msg=%q", codeTimeout, msgTimeout)
	}
	if err := db.FailDraftSubmission(ctx, subClaimed, codeTimeout, msgTimeout); err != nil {
		t.Fatalf("FailDraftSubmission failed: %v", err)
	}
	pollTimeout := doDraftReq(t, h, "GET", locTimeout, nil, cookies, "")
	var bodyTimeout map[string]any
	_ = json.Unmarshal(pollTimeout.Body.Bytes(), &bodyTimeout)
	if bodyTimeout["state"] != "FAILED" || bodyTimeout["code"] != "PROCESSING_TIMEOUT" {
		t.Fatalf("expected FAILED/PROCESSING_TIMEOUT, got %+v", bodyTimeout)
	}

	// 3. Successful 6-up draft submission (6 pages / 6-up = 1 sheet)
	locSix := submitKey("sub-six-up-ok")
	app.processOneDraftSubmission(ctx)
	pollSix := doDraftReq(t, h, "GET", locSix, nil, cookies, "")
	var bodySix map[string]any
	_ = json.Unmarshal(pollSix.Body.Bytes(), &bodySix)
	if bodySix["state"] != "ACCEPTED" || int(bodySix["total_sheets"].(float64)) != 1 {
		t.Fatalf("expected ACCEPTED 6-up 1-sheet order, got %+v", bodySix)
	}
}
