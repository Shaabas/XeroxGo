package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func TestD22_AuthenticatedDownload_AuthOwnershipStatesAndRetention(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()
	now := time.Now().UTC()

	kioskID := "kiosk-d22-auth"
	kioskSecret := "d21_test_kiosk_secret_32_bytes_ok"
	orderID := "ord_d22_1"
	jobID := "job_d22_1"
	objKey, err := objectstore.OrderJobObjectKey(orderID, jobID)
	if err != nil {
		t.Fatalf("OrderJobObjectKey: %v", err)
	}
	pdfPayload := []byte("%PDF-1.4\n1 0 obj<</Type/Catalog>>endobj\n%%EOF\n")
	sum := sha256.Sum256(pdfPayload)
	pdfSHA := hex.EncodeToString(sum[:])

	fakeObj.PutDirect(objKey, pdfPayload, "application/pdf")
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:      objKey,
		Kind:           store.ArtifactKindOrderJobPDF,
		OwnerID:        orderID,
		SizeBytes:      int64(len(pdfPayload)),
		SHA256Checksum: pdfSHA,
		OperationID:    "op_d22_1",
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	// Seed order older than 24 hours (30 hours old) to prove expiry-free stable downloads while active.
	dlPath := fmt.Sprintf("/api/k/%s/orders/%s/jobs/%s/pdf", kioskID, orderID, jobID)
	if err := st.CreateOrderWithArtifacts(ctx, store.Order{
		OrderID:      orderID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   500,
		CreatedAt:    now.Add(-30 * time.Hour),
		PINExpiresAt: now.Add(10 * time.Minute),
		Command: contracts.PrintJobCommand{
			JobID:          jobID,
			OrderID:        orderID,
			KioskID:        kioskID,
			DownloadURL:    dlPath,
			SHA256Checksum: pdfSHA,
			TotalPages:     1,
			TotalSheets:    1,
			Copies:         1,
			Duplex:         contracts.DuplexSimplex,
			StartFromPage:  1,
			DisplayCode:    "4321",
		},
	}, -1, "op_d22_1", map[string]string{jobID: objKey}); err != nil {
		t.Fatalf("CreateOrderWithArtifacts: %v", err)
	}

	mux := app.routes()

	// 1. Missing and wrong credentials rejected (401); missing kioskSecret config fails closed (503).
	reqNoAuth := httptest.NewRequest(http.MethodGet, dlPath, nil)
	recNoAuth := httptest.NewRecorder()
	mux.ServeHTTP(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: got %d, want 401", recNoAuth.Code)
	}

	reqBadAuth := httptest.NewRequest(http.MethodGet, dlPath, nil)
	reqBadAuth.Header.Set("Authorization", "Bearer wrong-kiosk-secret")
	recBadAuth := httptest.NewRecorder()
	mux.ServeHTTP(recBadAuth, reqBadAuth)
	if recBadAuth.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth: got %d, want 401", recBadAuth.Code)
	}

	savedSecret := app.cfg.kioskSecret
	app.cfg.kioskSecret = nil
	reqUnconf := httptest.NewRequest(http.MethodGet, dlPath, nil)
	reqUnconf.Header.Set("Authorization", "Bearer "+kioskSecret)
	recUnconf := httptest.NewRecorder()
	mux.ServeHTTP(recUnconf, reqUnconf)
	app.cfg.kioskSecret = savedSecret
	if recUnconf.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured kiosk secret: got %d, want 503", recUnconf.Code)
	}

	// 2. Unpaid order denied (403).
	doAuthGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+kioskSecret)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("unpaid order: got %d, want 403", rec.Code)
	}

	// 3. Unreleased PAID_WAITING order denied (403).
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID:   "pay_d22_1",
		OrderID:     orderID,
		KioskID:     kioskID,
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "DEMO",
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch(no session): %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("unreleased PAID_WAITING order: got %d, want 403", rec.Code)
	}

	// 4. Authorize dispatch via real session + ReleasePaidOrder transition -> 200 OK even >24h old.
	sess, err := st.CreateOrGetKioskSession(ctx, kioskID, orderID, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}
	if _, err := st.ReleasePaidOrder(ctx, kioskID, orderID, sess.SessionID, now); err != nil {
		t.Fatalf("ReleasePaidOrder: %v", err)
	}
	for _, stExec := range []contracts.JobStatus{contracts.JobStatusDispatched, contracts.JobStatusSpooling, contracts.JobStatusPrinting} {
		if err := st.UpdateOrderStatus(ctx, orderID, stExec); err != nil {
			t.Fatalf("UpdateOrderStatus(%s): %v", stExec, err)
		}
		for _, intentSt := range []string{"PENDING", "SENT", "ACKNOWLEDGED"} {
			if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET status = ? WHERE job_id = ?;`, intentSt, jobID); err != nil {
				t.Fatalf("update intent(%s): %v", intentSt, err)
			}
			rec := doAuthGet(dlPath)
			if rec.Code != http.StatusOK {
				t.Fatalf("active exec (%s/%s): got %d, want 200: %s", stExec, intentSt, rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
				t.Fatalf("Cache-Control = %q, want private, no-store", cc)
			}
			if !bytes.Equal(rec.Body.Bytes(), pdfPayload) {
				t.Fatalf("downloaded PDF bytes mismatch for %s/%s", stExec, intentSt)
			}
		}
	}

	// 4b. Missing, empty, mismatched, pending, canceled, expired, and unknown dispatch sessions are denied (403).
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET session_id = '' WHERE job_id = ?;`, jobID); err != nil {
		t.Fatalf("clear intent session_id: %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("empty dispatch session_id: got %d, want 403", rec.Code)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET session_id = 'sess_missing' WHERE job_id = ?;`, jobID); err != nil {
		t.Fatalf("set missing intent session_id: %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("missing dispatch session: got %d, want 403", rec.Code)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET session_id = ? WHERE job_id = ?;`, sess.SessionID, jobID); err != nil {
		t.Fatalf("restore intent session_id: %v", err)
	}

	// Mismatched order_id or kiosk_id on kiosk_sessions denied (403).
	if _, err := st.DB().ExecContext(ctx, `
INSERT INTO kiosk_sessions (session_id, kiosk_id, order_id, status, price_paise, expires_at_ns, created_at_ns, updated_at_ns)
VALUES ('sess_wrong_kiosk', 'kiosk-other', ?, 'COMPLETED', 500, ?, ?, ?);`,
		orderID, now.Add(5*time.Minute).UnixNano(), now.UnixNano(), now.UnixNano()); err != nil {
		t.Fatalf("insert mismatched kiosk session: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET session_id = 'sess_wrong_kiosk' WHERE job_id = ?;`, jobID); err != nil {
		t.Fatalf("point intent to mismatched kiosk session: %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("mismatched kiosk session: got %d, want 403", rec.Code)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET session_id = ? WHERE job_id = ?;`, sess.SessionID, jobID); err != nil {
		t.Fatalf("restore intent session_id: %v", err)
	}

	for _, badSessStatus := range []string{"PAYMENT_PENDING", "PAID", "ACTIVE", "CANCELED", "EXPIRED", "UNKNOWN_STATUS"} {
		if _, err := st.DB().ExecContext(ctx, `UPDATE kiosk_sessions SET status = ? WHERE session_id = ?;`, badSessStatus, sess.SessionID); err != nil {
			t.Fatalf("set session %s: %v", badSessStatus, err)
		}
		if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
			t.Fatalf("invalidated/non-completed session (%s): got %d, want 403", badSessStatus, rec.Code)
		}
	}
	// Completed session remains downloadable even after its original checkout deadline has passed.
	if _, err := st.DB().ExecContext(ctx, `UPDATE kiosk_sessions SET status = ?, expires_at_ns = ? WHERE session_id = ?;`,
		string(store.KioskSessionCompleted), now.Add(-1*time.Hour).UnixNano(), sess.SessionID); err != nil {
		t.Fatalf("restore session COMPLETED past checkout deadline: %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusOK {
		t.Fatalf("completed session past checkout deadline: got %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// 4c. Terminal document status is denied even if order status is still active (403).
	if _, err := st.DB().ExecContext(ctx, `UPDATE order_documents SET status = 'COMPLETED' WHERE job_id = ?;`, jobID); err != nil {
		t.Fatalf("set doc COMPLETED: %v", err)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("terminal document status: got %d, want 403", rec.Code)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE order_documents SET status = 'DISPATCHED' WHERE job_id = ?;`, jobID); err != nil {
		t.Fatalf("restore doc DISPATCHED: %v", err)
	}

	// 5. Cross-kiosk, cross-order, cross-job requests rejected (403/404).
	if rec := doAuthGet(fmt.Sprintf("/api/k/kiosk-other/orders/%s/jobs/%s/pdf", orderID, jobID)); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-kiosk: got %d, want 403", rec.Code)
	}
	if rec := doAuthGet(fmt.Sprintf("/api/k/%s/orders/ord_other/jobs/%s/pdf", kioskID, jobID)); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("cross-order: got %d, want 403/404", rec.Code)
	}
	if rec := doAuthGet(fmt.Sprintf("/api/k/%s/orders/%s/jobs/job_other/pdf", kioskID, orderID)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-job: got %d, want 404", rec.Code)
	}

	// 6. Terminal, canceled, paused, and unknown execution states are denied (403).
	for _, deniedStatus := range []string{
		"CANCELED",
		string(contracts.JobStatusPausedError),
		string(contracts.JobStatusCompleted),
		string(contracts.JobStatusFailedRefundable),
		"FAILED",
		"UNKNOWN_STATE",
	} {
		if _, err := st.DB().ExecContext(ctx, `UPDATE orders SET status = ? WHERE order_id = ?;`, deniedStatus, orderID); err != nil {
			t.Fatalf("set order status %s: %v", deniedStatus, err)
		}
		if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
			t.Fatalf("denied status %s: got %d, want 403", deniedStatus, rec.Code)
		}
	}

	// Restore DISPATCHED to verify artifact integrity / deletion-pending / deleted / missing denials.
	if err := st.UpdateOrderStatus(ctx, orderID, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("restore DISPATCHED: %v", err)
	}

	// 7. Corrupt artifact in storage rejected (non-200).
	fakeObj.PutDirect(objKey, []byte("%PDF-corrupt"), "application/pdf")
	if rec := doAuthGet(dlPath); rec.Code == http.StatusOK {
		t.Fatal("expected corrupt artifact to be denied, got 200")
	}
	fakeObj.PutDirect(objKey, pdfPayload, "application/pdf")

	// 8. Missing object in storage rejected (404).
	_ = fakeObj.Delete(ctx, objKey)
	if rec := doAuthGet(dlPath); rec.Code != http.StatusNotFound {
		t.Fatalf("missing storage object: got %d, want 404", rec.Code)
	}
	fakeObj.PutDirect(objKey, pdfPayload, "application/pdf")

	// 9. DELETE_PENDING and DELETED artifact states rejected (404).
	for _, artState := range []string{store.ArtifactStateDeletePending, store.ArtifactStateDeleted} {
		if _, err := st.DB().ExecContext(ctx, `UPDATE document_artifacts SET state = ? WHERE object_key = ?;`, artState, objKey); err != nil {
			t.Fatalf("set artifact state %s: %v", artState, err)
		}
		if rec := doAuthGet(dlPath); rec.Code != http.StatusNotFound {
			t.Fatalf("artifact state %s: got %d, want 404", artState, rec.Code)
		}
	}

	// 10. Concurrent cancellation cannot produce inconsistent authorization or 500s.
	if _, err := st.DB().ExecContext(ctx, `UPDATE document_artifacts SET state = ? WHERE object_key = ?;`, store.ArtifactStateAvailable, objKey); err != nil {
		t.Fatalf("restore artifact AVAILABLE: %v", err)
	}
	var wg sync.WaitGroup
	errCh := make(chan string, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				rec := doAuthGet(dlPath)
				switch rec.Code {
				case http.StatusOK:
					if !bytes.Equal(rec.Body.Bytes(), pdfPayload) {
						errCh <- "200 response returned corrupt payload"
					}
				case http.StatusForbidden, http.StatusNotFound:
				default:
					errCh <- fmt.Sprintf("unexpected status %d during concurrent cancel", rec.Code)
				}
			}
		}()
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE orders SET status = 'CANCELED' WHERE order_id = ?;`, orderID); err != nil {
		t.Fatalf("cancel order concurrently: %v", err)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	if rec := doAuthGet(dlPath); rec.Code != http.StatusForbidden {
		t.Fatalf("post-cancel download: got %d, want 403", rec.Code)
	}
}

func TestD22_StableCanonicalPathsAcrossMultiDocAndRedispatch(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()

	tmpDir := t.TempDir()
	pdf1, _ := os.ReadFile(createTestPDFWithPages(t, tmpDir, 1))
	pdf2, _ := os.ReadFile(createTestPDFWithPages(t, tmpDir, 2))

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw1, _ := mw.CreateFormFile("files", "doc1.pdf")
	_, _ = fw1.Write(pdf1)
	fw2, _ := mw.CreateFormFile("files", "doc2.pdf")
	_, _ = fw2.Write(pdf2)
	metaJSON, _ := json.Marshal([]map[string]any{
		{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"},
		{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"},
	})
	_ = mw.WriteField("metadata", string(metaJSON))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/k/kiosk-d22-multi/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload failed: %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	docsBefore, err := st.GetOrderDocuments(ctx, resp.OrderID)
	if err != nil || len(docsBefore) != 2 {
		t.Fatalf("GetOrderDocuments: len=%d err=%v", len(docsBefore), err)
	}
	if docsBefore[0].DownloadURL == docsBefore[1].DownloadURL {
		t.Fatalf("multi-doc DownloadURLs must be distinct, got %q", docsBefore[0].DownloadURL)
	}
	want0 := fmt.Sprintf("/api/k/kiosk-d22-multi/orders/%s/jobs/%s/pdf", resp.OrderID, docsBefore[0].JobID)
	want1 := fmt.Sprintf("/api/k/kiosk-d22-multi/orders/%s/jobs/%s/pdf", resp.OrderID, docsBefore[1].JobID)
	if docsBefore[0].DownloadURL != want0 || docsBefore[1].DownloadURL != want1 {
		t.Fatalf("unexpected canonical DownloadURLs: got (%q, %q), want (%q, %q)",
			docsBefore[0].DownloadURL, docsBefore[1].DownloadURL, want0, want1)
	}

	// Simulate payment + dispatch + redispatch (ResetStaleUnacknowledgedDispatchIntents) -> DownloadURLs unchanged.
	now := time.Now().UTC()
	sess, err := st.CreateOrGetKioskSession(ctx, "kiosk-d22-multi", resp.OrderID, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}
	ord, _ := st.GetOrder(ctx, resp.OrderID)
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID:   "pay_d22_multi",
		OrderID:     resp.OrderID,
		KioskID:     "kiosk-d22-multi",
		SessionID:   sess.SessionID,
		AmountPaise: ord.PricePaise,
		Status:      "captured",
		Provider:    "DEMO",
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}
	_ = st.MarkDispatchIntentSent(ctx, docsBefore[0].JobID)
	_, _ = st.ResetStaleUnacknowledgedDispatchIntents(ctx, "kiosk-d22-multi", now.Add(time.Minute).UnixNano())

	docsAfter, err := st.GetOrderDocuments(ctx, resp.OrderID)
	if err != nil || len(docsAfter) != 2 {
		t.Fatalf("GetOrderDocuments after redispatch: %v", err)
	}
	if docsAfter[0].DownloadURL != want0 || docsAfter[1].DownloadURL != want1 {
		t.Fatalf("DownloadURL changed across redispatch: got (%q, %q), want (%q, %q)",
			docsAfter[0].DownloadURL, docsAfter[1].DownloadURL, want0, want1)
	}

	// Verify actual redispatched commands retain the identical canonical DownloadURL.
	redispatched, err := st.GetPendingDispatchOrders(ctx, "kiosk-d22-multi")
	if err != nil {
		t.Fatalf("GetPendingDispatchOrders: %v", err)
	}
	if len(redispatched) != 2 {
		t.Fatalf("expected 2 redispatched commands, got %d", len(redispatched))
	}
	if redispatched[0].DownloadURL != want0 || redispatched[1].DownloadURL != want1 {
		t.Fatalf("redispatched DownloadURLs mismatch: got (%q, %q), want (%q, %q)",
			redispatched[0].DownloadURL, redispatched[1].DownloadURL, want0, want1)
	}

	// Simulate backend restart by reopening the durable store and mounting a fresh appServer.
	stRestarted, err := store.Open(app.cfg.dbPath)
	if err != nil {
		t.Fatalf("store.Open after restart: %v", err)
	}
	defer func() { _ = stRestarted.Close() }()
	appRestarted := &appServer{
		cfg:          app.cfg,
		db:           stRestarted,
		hub:          ws.NewHub(stRestarted),
		objStore:     fakeObj,
		convWake:     make(chan struct{}, 10),
		pinLimiter:   NewPINRateLimiter(stRestarted, 5, 2*time.Minute, 2*time.Minute),
		loginLimiter: newLoginRateLimiter(),
	}
	restartedMux := appRestarted.routes()
	for idx, dlURL := range []string{want0, want1} {
		dlReq := httptest.NewRequest(http.MethodGet, dlURL, nil)
		dlReq.Header.Set("Authorization", "Bearer "+string(app.cfg.kioskSecret))
		dlRec := httptest.NewRecorder()
		restartedMux.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("restarted download[%d] (%s): got %d, want 200: %s", idx, dlURL, dlRec.Code, dlRec.Body.String())
		}
		if len(dlRec.Body.Bytes()) == 0 {
			t.Fatalf("restarted download[%d] returned empty body", idx)
		}
	}
}
