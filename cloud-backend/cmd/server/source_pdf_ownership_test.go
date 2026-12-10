package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func TestPhase2C_SourceOwnershipTransferCleanupAndDownloadAuth(t *testing.T) {
	ctx := context.Background()
	fake := objectstore.NewFakeStore()
	app, db, _ := setupD21AppServer(t, testViewingStore{fake})
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = false
	app.cfg.devMode = false

	pdfBytes := []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	pdfSumRaw := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(pdfSumRaw[:])

	convBytes := []byte("%PDF-1.4\n1 0 obj<< /Type /Catalog >>endobj\ntrailer<<>>\n%%EOF\n")
	convSumRaw := sha256.Sum256(convBytes)
	convSHA := hex.EncodeToString(convSumRaw[:])

	// Connect healthy kiosk
	app.hub = ws.NewHub(db)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()

	now := time.Now().UTC()
	conn, cancel := connectKioskWithHealth(t, srv.URL, "kiosk-demo", contracts.PrinterHealth{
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

	h := app.routes()
	origin := "https://xeroxgo.example"
	createDraft := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, origin)
	if createDraft.Code != http.StatusCreated {
		t.Fatalf("create draft: %d %s", createDraft.Code, createDraft.Body.String())
	}
	cookies := createDraft.Result().Cookies()
	var draftResp struct {
		ID string `json:"draft_id"`
	}
	_ = json.Unmarshal(createDraft.Body.Bytes(), &draftResp)

	// Doc 1: Original uploaded PDF (under drafts/...)
	docPDF := "doc_orig_pdf"
	origPDFKey := "drafts/" + draftResp.ID + "/" + docPDF + "/att_orig_1/source"
	fake.PutDirect(origPDFKey, pdfBytes, "application/pdf")
	if err := db.CreateDraftDocumentAndAttempt(ctx, store.DraftDocument{
		ID: docPDF, DraftID: draftResp.ID, OriginalFilename: "orig.pdf", ContentType: "application/pdf",
		ExpectedSizeBytes: int64(len(pdfBytes)), ExpectedSHA256: pdfSHA, CurrentAttemptID: "att_orig_1",
		ObjectKey: origPDFKey, CleanupHorizonAt: now.Add(24 * time.Hour),
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueDraftDocumentVerification(ctx, draftResp.ID, docPDF, "att_orig_1", now); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.ClaimNextDraftVerification(ctx, "lease_orig", time.Minute, now); err != nil || claimed == nil {
		t.Fatalf("claim orig: %+v %v", claimed, err)
	}
	if err := db.PublishVerifiedDraftSource(ctx, draftResp.ID, docPDF, "att_orig_1", "lease_orig", int64(len(pdfBytes)), pdfSHA, now, store.DraftSourcePDF{
		Key: origPDFKey, Size: int64(len(pdfBytes)), SHA: pdfSHA, Pages: 4,
	}); err != nil {
		t.Fatal(err)
	}

	// Doc 2: Converted Office PDF (original under drafts/..., converted result under conversions/...)
	docConv := "doc_conv_docx"
	origDocxKey := "drafts/" + draftResp.ID + "/" + docConv + "/att_conv_1/source"
	convPDFKey := "conversions/" + docConv + "/result.pdf"
	fake.PutDirect(origDocxKey, []byte("PK-docx-bytes"), "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	fake.PutDirect(convPDFKey, convBytes, "application/pdf")
	if err := db.CreateDraftDocumentAndAttempt(ctx, store.DraftDocument{
		ID: docConv, DraftID: draftResp.ID, OriginalFilename: "notes.docx",
		ContentType:       "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		ExpectedSizeBytes: 13, ExpectedSHA256: strings.Repeat("a", 64), CurrentAttemptID: "att_conv_1",
		ObjectKey: origDocxKey, CleanupHorizonAt: now.Add(-time.Minute),
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueDraftDocumentVerification(ctx, draftResp.ID, docConv, "att_conv_1", now); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.ClaimNextDraftVerification(ctx, "lease_conv", time.Minute, now); err != nil || claimed == nil {
		t.Fatalf("claim conv: %+v %v", claimed, err)
	}
	if err := db.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: convPDFKey, Kind: store.ArtifactKindConversionResult, OwnerID: docConv,
		SizeBytes: int64(len(convBytes)), SHA256Checksum: convSHA, OperationID: "lease_conv", LeaseExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PublishVerifiedDraftSource(ctx, draftResp.ID, docConv, "att_conv_1", "lease_conv", 13, strings.Repeat("a", 64), now, store.DraftSourcePDF{
		Key: convPDFKey, Size: int64(len(convBytes)), SHA: convSHA, Pages: 3,
	}); err != nil {
		t.Fatal(err)
	}
	// Capture pre-transfer snapshot of the original PDF upload attempt (VERIFIED_SOURCE) for delayed stale-cleanup testing.
	attOrigBeforeTransfer, err := db.GetDraftAttemptByObjectKey(ctx, origPDFKey)
	if err != nil || attOrigBeforeTransfer == nil || attOrigBeforeTransfer.State != store.DraftDocStateVerifiedSource {
		t.Fatalf("expected pre-transfer VERIFIED_SOURCE attempt, got %+v %v", attOrigBeforeTransfer, err)
	}

	// Verify zero storage Get/Put/Delete calls during metadata-only order acceptance
	var getCalls, putCalls, delCalls int
	fake.OnGet = func(_ context.Context, _ string) error { getCalls++; return nil }
	fake.OnPut = func(_ context.Context, _ string, _ []byte, _ string) error { putCalls++; return nil }
	fake.OnDelete = func(_ context.Context, _ string) error { delCalls++; return nil }

	subBody := map[string]any{
		"kiosk_id": "kiosk-demo",
		"documents": []map[string]any{
			{"document_id": docPDF, "options": map[string]any{"copies": 2, "duplex": "SIMPLEX", "color_mode": "BW", "page_range": "2-4", "orientation": "PORTRAIT", "pages_per_sheet": 2}},
			{"document_id": docConv, "options": map[string]any{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "page_range": "", "orientation": "AUTO", "pages_per_sheet": 1}},
		},
	}
	raw, _ := json.Marshal(subBody)
	subReq := httptest.NewRequest(http.MethodPost, "https://xeroxgo.example/api/drafts/submissions", strings.NewReader(string(raw)))
	subReq.Header.Set("Content-Type", "application/json")
	subReq.Header.Set("Origin", origin)
	subReq.Header.Set("Idempotency-Key", "idem-phase2c-1")
	for _, c := range cookies {
		subReq.AddCookie(c)
	}
	subRec := httptest.NewRecorder()
	h.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", subRec.Code, subRec.Body.String())
	}
	loc := subRec.Header().Get("Location")
	app.processOneDraftSubmission(ctx)

	if getCalls != 0 || putCalls != 0 || delCalls != 0 {
		t.Fatalf("expected zero storage I/O during acceptance, got get=%d put=%d del=%d", getCalls, putCalls, delCalls)
	}
	fake.OnGet, fake.OnPut, fake.OnDelete = nil, nil, nil

	pollRec := doDraftReq(t, h, http.MethodGet, loc, nil, cookies, "")
	var accepted struct {
		State   string `json:"state"`
		OrderID string `json:"order_id"`
		PIN     string `json:"display_code"`
		Pages   int    `json:"total_pages"`
		Sheets  int    `json:"total_sheets"`
		Price   int64  `json:"total_price_paise"`
	}
	_ = json.Unmarshal(pollRec.Body.Bytes(), &accepted)
	if accepted.State != "ACCEPTED" || accepted.OrderID == "" {
		t.Fatalf("expected ACCEPTED, got %s", pollRec.Body.String())
	}
	// Doc 1: range 2-4 (3 pages) at 2-up = 2 content sides/copy * 2 copies = 4 sheets (800 paise)
	// Doc 2: 3 pages at 1-up = 3 content sides/copy * 1 copy = 3 sheets (600 paise)
	// Total pages (content sides sum) = 5, Total sheets = 7, Price = 1400 paise
	if accepted.Pages != 5 || accepted.Sheets != 7 || accepted.Price != 1400 {
		t.Fatalf("unexpected plan quantities: %+v", accepted)
	}

	// Verify public order JSON does NOT expose private object_key
	ord, err := db.GetOrder(ctx, accepted.OrderID)
	if err != nil || len(ord.Documents) != 2 {
		t.Fatalf("GetOrder: %+v %v", ord, err)
	}
	ordJSON, _ := json.Marshal(ord)
	if strings.Contains(string(ordJSON), origPDFKey) || strings.Contains(string(ordJSON), convPDFKey) {
		t.Fatalf("private object_key leaked in Order JSON: %s", string(ordJSON))
	}
	if ord.Documents[0].ObjectKey != origPDFKey || ord.Documents[0].SourcePageCount != 4 || ord.Documents[0].SHA256Checksum != pdfSHA {
		t.Fatalf("doc 0 metadata mismatch: %+v", ord.Documents[0])
	}
	if ord.Documents[1].ObjectKey != convPDFKey || ord.Documents[1].SourcePageCount != 3 || ord.Documents[1].SHA256Checksum != convSHA {
		t.Fatalf("doc 1 metadata mismatch: %+v", ord.Documents[1])
	}

	// Verify ownership transfer in DB
	attOrig, err := db.GetDraftAttemptByObjectKey(ctx, origPDFKey)
	if err != nil || attOrig == nil || attOrig.State != store.DraftAttemptStateTransferred {
		t.Fatalf("expected TRANSFERRED state for original PDF attempt, got %+v %v", attOrig, err)
	}
	artOrig, err := db.GetArtifact(ctx, origPDFKey)
	if err != nil || artOrig == nil || artOrig.Kind != store.ArtifactKindOrderJobPDF || artOrig.OwnerID != accepted.OrderID || artOrig.State != store.ArtifactStateAvailable {
		t.Fatalf("expected ORDER_JOB_PDF AVAILABLE for original PDF, got %+v %v", artOrig, err)
	}
	artConv, err := db.GetArtifact(ctx, convPDFKey)
	if err != nil || artConv == nil || artConv.Kind != store.ArtifactKindOrderJobPDF || artConv.OwnerID != accepted.OrderID || artConv.State != store.ArtifactStateAvailable {
		t.Fatalf("expected ORDER_JOB_PDF AVAILABLE for converted PDF, got %+v %v", artConv, err)
	}

	// Verify cleanup safety: expire & revoke draft, run AuthorizeDraftSourcePDFCleanup, ListDraftAttemptsDueForCleanup,
	// stale deletePendingDraftAttempts, and reconcileBucketQueue!
	if _, err := db.ExpireStaleCustomerDrafts(ctx, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeCustomerDraft(ctx, draftResp.ID, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.AuthorizeDraftSourcePDFCleanup(ctx, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	attOrigAfter, _ := db.GetDraftAttemptByObjectKey(ctx, origPDFKey)
	if attOrigAfter.State != store.DraftAttemptStateTransferred {
		t.Fatalf("draft expiry/revocation overwrote TRANSFERRED state: %+v", attOrigAfter)
	}
	due, err := db.ListDraftAttemptsDueForCleanup(ctx, now.Add(3*time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.ObjectKey == origPDFKey {
			t.Fatalf("transferred original PDF attempt must never appear in ListDraftAttemptsDueForCleanup")
		}
	}
	// Stale candidate safety: using the pre-transfer snapshot (captured when state was VERIFIED_SOURCE),
	// delayed cleanup after ownership transfer must NOT delete the promoted object.
	app.deletePendingDraftAttempts(ctx, ctx, fake, []store.DraftUploadAttempt{*attOrigBeforeTransfer})
	if _, _, err := fake.Get(ctx, origPDFKey); err != nil {
		t.Fatalf("stale cleanup candidate deleted transferred object %s: %v", origPDFKey, err)
	}
	// Meanwhile, original non-PDF upload (origDocxKey) IS due and IS deleted!
	app.deletePendingDraftAttempts(ctx, ctx, fake, due)
	if _, _, err := fake.Get(ctx, origDocxKey); err == nil {
		t.Fatalf("expected original non-PDF %s to be cleaned up", origDocxKey)
	}

	// Reconciler safety: reconcileBucketQueue under both drafts/ and conversions/ preserves both transferred order PDFs
	queue := []reconcileCursor{{prefix: "drafts/", offset: 0}, {prefix: "conversions/", offset: 0}}
	app.reconcileBucketQueue(ctx, fake, &queue, 10, objectstore.IsDocumentKey, now.Add(4*time.Hour))
	if _, _, err := fake.Get(ctx, origPDFKey); err != nil {
		t.Fatalf("reconciler deleted transferred drafts/ PDF: %v", err)
	}
	if _, _, err := fake.Get(ctx, convPDFKey); err != nil {
		t.Fatalf("reconciler deleted transferred conversions/ PDF: %v", err)
	}

	// Kiosk claim, payment, and download authorization
	sess, err := db.CreateOrGetKioskSession(ctx, "kiosk-demo", accepted.OrderID, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID: "pay_phase2c_1", OrderID: accepted.OrderID, KioskID: "kiosk-demo",
		SessionID: sess.SessionID, AmountPaise: accepted.Price, Provider: "DEMO", Status: "CAPTURED",
	}, now); err != nil {
		t.Fatal(err)
	}

	// Cross-order / cross-kiosk rejection
	if _, _, err := db.AuthorizeKioskJobDownload(ctx, "wrong-kiosk", accepted.OrderID, ord.Documents[0].JobID, now); err == nil {
		t.Fatal("expected wrong kiosk rejection")
	}
	if _, _, err := db.AuthorizeKioskJobDownload(ctx, "kiosk-demo", "wrong-order", ord.Documents[0].JobID, now); err == nil {
		t.Fatal("expected wrong order rejection")
	}

	// Valid HTTP kiosk downloads serve exact transferred source PDFs (drafts/ and conversions/)
	for idx, expectedBody := range [][]byte{pdfBytes, convBytes} {
		dlReq := httptest.NewRequest(http.MethodGet, ord.Documents[idx].DownloadURL, nil)
		dlReq.Header.Set("Authorization", "Bearer "+string(app.cfg.kioskSecret))
		dlRec := httptest.NewRecorder()
		h.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("download doc %d: %d %s", idx, dlRec.Code, dlRec.Body.String())
		}
		if dlRec.Body.String() != string(expectedBody) {
			t.Fatalf("download doc %d body mismatch", idx)
		}
	}

	// Complete order at now+5h (BEFORE the 24h original upload cleanup horizon):
	// converted PDF may be deleted, but original PDF under drafts/ must NOT be deleted before its 24h horizon!
	for _, d := range ord.Documents {
		if err := db.UpdateJobProgress(ctx, contracts.JobProgressEvent{
			JobID: d.JobID, KioskID: "kiosk-demo", Status: contracts.JobStatusCompleted,
			PagesPrinted: d.TotalPages, SheetsPrinted: d.TotalSheets, Timestamp: now.Add(5 * time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	beforeHorizon := now.Add(5 * time.Hour)
	dueBefore, decBefore, err := db.AuthorizeOrderArtifactDeletion(ctx, accepted.OrderID, beforeHorizon)
	if err != nil || decBefore.Retain {
		t.Fatalf("AuthorizeOrderArtifactDeletion(beforeHorizon): decision=%+v err=%v", decBefore, err)
	}
	if len(dueBefore) != 1 || dueBefore[0].ObjectKey != convPDFKey {
		t.Fatalf("expected only converted PDF due before upload horizon, got %+v", dueBefore)
	}
	app.deletePendingArtifactsInBucket(ctx, ctx, fake, dueBefore, objectstore.IsDocumentKey)
	if _, _, err := fake.Get(ctx, origPDFKey); err != nil {
		t.Fatalf("original PDF deleted before its 24h upload cleanup horizon: %v", err)
	}
	if _, _, err := fake.Get(ctx, convPDFKey); err == nil {
		t.Fatalf("expected converted PDF %s to be deleted after order completion", convPDFKey)
	}

	// After the 24h upload cleanup horizon, original PDF becomes eligible and is deleted cleanly
	retentionTime := now.Add(25 * time.Hour)
	db.SetNowFunc(func() time.Time { return retentionTime })
	defer db.SetNowFunc(nil)
	dueArts, decision, err := db.AuthorizeOrderArtifactDeletion(ctx, accepted.OrderID, retentionTime)
	if err != nil || decision.Retain {
		t.Fatalf("AuthorizeOrderArtifactDeletion: decision=%+v err=%v", decision, err)
	}
	app.deletePendingArtifactsInBucket(ctx, ctx, fake, dueArts, objectstore.IsDocumentKey)
	if _, _, err := fake.Get(ctx, origPDFKey); err == nil {
		t.Fatalf("expected order retention cleanup to delete %s after horizon", origPDFKey)
	}
	attOrigFinal, _ := db.GetDraftAttemptByObjectKey(ctx, origPDFKey)
	if attOrigFinal.State != store.DraftDocStateDeleted || attOrigFinal.ObjectDeletedAt.IsZero() {
		t.Fatalf("expected transferred attempt to be marked DELETED after order cleanup, got %+v", attOrigFinal)
	}
}

func TestPhase2C_AvailabilityChangeBetweenFeasibilityAndAcceptance(t *testing.T) {
	ctx := context.Background()
	fake := objectstore.NewFakeStore()
	app, db, _ := setupD21AppServer(t, testViewingStore{fake})
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = false
	h := app.routes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			app.hub.ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	kioskConn, cancelKiosk := connectKioskWithHealth(t, srv.URL, "kiosk-avail-race", contracts.PrinterHealth{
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
		UpdatedAt:              time.Now().UTC(),
	})
	defer cancelKiosk()

	const origin = "https://xeroxgo.example"
	root := doDraftReq(t, h, http.MethodPost, "/api/drafts", nil, nil, origin)
	if root.Code != http.StatusCreated {
		t.Fatalf("create draft failed: %d %s", root.Code, root.Body.String())
	}
	cookies := root.Result().Cookies()

	pdfBytes := buildValidSizedPDF(t, 1024)
	docID, objKey := addTestDirectDocument(t, h, cookies, "race.pdf", pdfBytes)
	app.processNextDraftVerification(ctx)

	// Deterministically disconnect kiosk after early feasibility passes and before final availability/acceptance.
	hookTriggered := false
	app.beforeFinalAvailabilityFn = func() {
		hookTriggered = true
		_ = kioskConn.Close(websocket.StatusNormalClosure, "kiosk disconnected")
		cancelKiosk()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, condErr := app.checkPrinterCondition("kiosk-avail-race"); condErr != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	subReq := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", strings.NewReader(`{"kiosk_id":"kiosk-avail-race","documents":[{"document_id":"`+docID+`"}]}`))
	subReq.Header.Set("Origin", origin)
	subReq.Header.Set("Idempotency-Key", "idem-avail-race")
	for _, ck := range cookies {
		subReq.AddCookie(ck)
	}
	subRec := httptest.NewRecorder()
	h.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusAccepted {
		t.Fatalf("submit failed: %d %s", subRec.Code, subRec.Body.String())
	}
	loc := subRec.Header().Get("Location")
	app.processOneDraftSubmission(ctx)

	if !hookTriggered {
		t.Fatal("expected beforeReserveCommitFn to trigger between early feasibility and final acceptance")
	}

	pollRec := doDraftReq(t, h, http.MethodGet, loc, nil, cookies, origin)
	if pollRec.Code != http.StatusOK {
		t.Fatalf("poll failed: %d %s", pollRec.Code, pollRec.Body.String())
	}
	var subStatus map[string]interface{}
	_ = json.Unmarshal(pollRec.Body.Bytes(), &subStatus)
	if subStatus["state"] != "FAILED" {
		t.Fatalf("expected FAILED submission after kiosk disconnect before acceptance, got %+v", subStatus)
	}
	// Source attempt must remain VERIFIED_SOURCE (not TRANSFERRED) and no order created.
	att, err := db.GetDraftAttemptByObjectKey(ctx, objKey)
	if err != nil || att == nil || att.State != store.DraftDocStateVerifiedSource {
		t.Fatalf("expected source attempt to remain VERIFIED_SOURCE, got %+v %v", att, err)
	}
}
