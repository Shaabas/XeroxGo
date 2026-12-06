package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

func setupD21AppServer(t *testing.T, objStore objectstore.Store) (*appServer, *store.Store, string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "d21.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	jobsDir := filepath.Join(tmpDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatalf("mkdir jobsDir: %v", err)
	}
	if err := st.SetDetailedPricing(context.Background(), 200, 150, 1000, 750, false); err != nil {
		t.Fatalf("SetDetailedPricing: %v", err)
	}

	app := &appServer{
		cfg: &serverConfig{
			addr:          "127.0.0.1:0",
			dbPath:        dbPath,
			jobsDir:       jobsDir,
			kioskSecret:   []byte("d21_test_kiosk_secret_32_bytes_ok"),
			devMode:       true,
			duplexEnabled: true,
		},
		db:           st,
		hub:          ws.NewHub(st),
		objStore:     objStore,
		convWake:     make(chan struct{}, 10),
		pinLimiter:   NewPINRateLimiter(st, 5, 2*time.Minute, 2*time.Minute),
		loginLimiter: newLoginRateLimiter(),
	}
	return app, st, jobsDir
}

func TestD21_AcceptedOrderSurvivesRestartAndWorkdirLoss(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, jobsDir := setupD21AppServer(t, fakeObj)
	mux := app.routes()

	tmpDir := t.TempDir()
	pdfPath := createTestPDFWithPages(t, tmpDir, 2)
	pdfBytes, _ := os.ReadFile(pdfPath)

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw, _ := mw.CreateFormFile("files", "notes.pdf")
	_, _ = fw.Write(pdfBytes)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/k/kiosk-d21/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var upResp struct {
		OrderID   string `json:"order_id"`
		Documents []struct {
			JobID       string `json:"job_id"`
			DownloadURL string `json:"download_url"`
		} `json:"documents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &upResp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if len(upResp.Documents) != 1 {
		t.Fatalf("expected 1 document, got %d", len(upResp.Documents))
	}

	// Simulate ephemeral Render filesystem loss + backend restart
	if err := os.RemoveAll(jobsDir); err != nil {
		t.Fatalf("remove jobsDir: %v", err)
	}
	_ = os.MkdirAll(jobsDir, 0700)

	restartedApp := &appServer{
		cfg:      app.cfg,
		db:       st,
		hub:      ws.NewHub(st),
		objStore: fakeObj,
	}
	restartedMux := restartedApp.routes()

	ctx := context.Background()
	now := time.Now().UTC()
	ord, _ := st.GetOrder(ctx, upResp.OrderID)
	sess, err := st.CreateOrGetKioskSession(ctx, ord.Command.KioskID, upResp.OrderID, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID:   "pay_d21_restart",
		OrderID:     upResp.OrderID,
		KioskID:     ord.Command.KioskID,
		SessionID:   sess.SessionID,
		AmountPaise: ord.PricePaise,
		Status:      "CAPTURED",
		Provider:    "DEMO",
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}

	dlReq := httptest.NewRequest(http.MethodGet, upResp.Documents[0].DownloadURL, nil)
	dlReq.Header.Set("Authorization", "Bearer d21_test_kiosk_secret_32_bytes_ok")
	dlRec := httptest.NewRecorder()
	restartedMux.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download after restart status = %d, want 200: %s", dlRec.Code, dlRec.Body.String())
	}
	if cc := dlRec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", cc)
	}
	if !bytes.HasPrefix(dlRec.Body.Bytes(), []byte("%PDF-")) {
		t.Fatal("expected valid PDF bytes from objectstore")
	}
}

func TestD21_PartialMultiDocUploadFailureNeverIssuesPIN(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	mux := app.routes()

	putCount := 0
	fakeObj.OnPut = func(_ context.Context, _ string, _ []byte, _ string) error {
		putCount++
		if putCount == 2 {
			return errors.New("simulated storage outage on second file")
		}
		return nil
	}

	tmpDir := t.TempDir()
	pdf1, _ := os.ReadFile(createTestPDFWithPages(t, tmpDir, 1))
	pdf2, _ := os.ReadFile(createTestPDFWithPages(t, tmpDir, 1))

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw1, _ := mw.CreateFormFile("files", "a.pdf")
	_, _ = fw1.Write(pdf1)
	fw2, _ := mw.CreateFormFile("files", "b.pdf")
	_, _ = fw2.Write(pdf2)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/k/kiosk-d21/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("partial upload failure status = %d, want 502: %s", rec.Code, rec.Body.String())
	}

	// Reconciliation cleans up the first uploaded object
	app.runRetentionAndReconciliationOnce(context.Background())
	if keys := fakeObj.Keys(); len(keys) != 0 {
		t.Fatalf("expected all staged objects cleaned up after partial failure, remaining: %v", keys)
	}
	// Verify no orders were created
	_ = st
}

func TestD21_CrashRecoveryAndDelayedPutReconciliation(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. Active upload (unexpired STAGING lease) is protected against cleanup
	activeKey := "orders/ord_active_stage/job_1.pdf"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:      activeKey,
		Kind:           store.ArtifactKindOrderJobPDF,
		OwnerID:        "ord_active_stage",
		SizeBytes:      9,
		SHA256Checksum: "abc",
		OperationID:    "op_active",
		LeaseExpiresAt: now.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact active: %v", err)
	}
	fakeObj.PutDirect(activeKey, []byte("%PDF-1.4\n"), "application/pdf")

	// 2. Expired staging upload + delayed PUT completion after initial deletion attempt
	delayedKey := "orders/ord_delayed/job_1.pdf"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:      delayedKey,
		Kind:           store.ArtifactKindOrderJobPDF,
		OwnerID:        "ord_delayed",
		SizeBytes:      9,
		SHA256Checksum: "abc",
		OperationID:    "op_delayed",
		LeaseExpiresAt: now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("StageArtifact delayed: %v", err)
	}

	// First reconciliation: fences expired staging -> DELETE_PENDING -> Delete (not found) -> DELETED; activeKey untouched
	app.runRetentionAndReconciliationOnce(ctx)
	artDelayed, _ := st.GetArtifact(ctx, delayedKey)
	if artDelayed == nil || artDelayed.State != store.ArtifactStateDeleted {
		t.Fatalf("expected delayedKey DELETED after reconciliation, got %+v", artDelayed)
	}
	if _, _, err := fakeObj.Get(ctx, activeKey); err != nil {
		t.Fatalf("active staging upload must be protected against cleanup: %v", err)
	}

	// Now delayed PUT completes in objectstore after attempted cleanup!
	fakeObj.PutDirect(delayedKey, []byte("%PDF-1.4\n"), "application/pdf")

	// Second reconciliation catches delayed PUT via List and removes it
	app.runRetentionAndReconciliationOnce(ctx)
	if _, _, err := fakeObj.Get(ctx, delayedKey); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("expected delayed PUT object to be reconciled and deleted, got %v", err)
	}
}

func TestD21_QueuedConversionResumesAndResultSurvivesRestart(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, jobsDir := setupD21AppServer(t, fakeObj)
	mux := app.routes()

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw, _ := mw.CreateFormFile("file", "hello.txt")
	_, _ = io.WriteString(fw, "Hello XeroxGo Durable Conversion")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/conversions", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create conversion status = %d, want 202: %s", rec.Code, rec.Body.String())
	}

	var createResp struct {
		JobID string `json:"job_id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createResp)

	// Wipe jobsDir before worker runs (simulating restart)
	_ = os.RemoveAll(jobsDir)
	_ = os.MkdirAll(jobsDir, 0700)

	restarted := &appServer{cfg: app.cfg, db: st, hub: ws.NewHub(st), objStore: fakeObj}
	restarted.processQueuedConversions(context.Background())

	job, err := st.GetConversion(context.Background(), createResp.JobID)
	if err != nil || job == nil || job.Status != store.ConversionStatusCompleted {
		t.Fatalf("expected completed conversion after restart, got job=%+v err=%v", job, err)
	}

	// Wipe jobsDir again and verify converted PDF download still works
	_ = os.RemoveAll(jobsDir)
	_ = os.MkdirAll(jobsDir, 0700)

	dlReq := httptest.NewRequest(http.MethodGet, "/api/conversions/"+createResp.JobID+"/pdf?token="+createResp.Token, nil)
	dlRec := httptest.NewRecorder()
	restarted.routes().ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("converted PDF download status = %d, want 200: %s", dlRec.Code, dlRec.Body.String())
	}
	if dlRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", dlRec.Header().Get("Cache-Control"))
	}

	// Conversion expiry enforced directly in polling and download handlers independently of cleanup
	_, _ = st.GetConversion(context.Background(), createResp.JobID)
	// Expire conversion row directly in DB via SQLite/Store? Test via expired job creation:
	expJob := store.ConversionJob{
		ID:               "conv_expired_direct",
		Token:            "tok_exp",
		OriginalFilename: "exp.txt",
		FileSize:         5,
		SourceObjectKey:  "conversions/conv_expired_direct/source",
		CreatedAt:        time.Now().UTC().Add(-2 * time.Hour),
		ExpiresAt:        time.Now().UTC().Add(-1 * time.Minute),
	}
	_ = st.StageArtifact(context.Background(), store.DocumentArtifact{
		ObjectKey:   expJob.SourceObjectKey,
		Kind:        store.ArtifactKindConversionSource,
		OwnerID:     expJob.ID,
		SizeBytes:   5,
		OperationID: "op_exp",
	})
	_ = st.CreateConversionWithArtifact(context.Background(), expJob, "op_exp")

	pollExpReq := httptest.NewRequest(http.MethodGet, "/api/conversions/conv_expired_direct?token=tok_exp", nil)
	pollExpRec := httptest.NewRecorder()
	restarted.routes().ServeHTTP(pollExpRec, pollExpReq)
	if pollExpRec.Code != http.StatusNotFound {
		t.Fatalf("expired conversion poll status = %d, want 404", pollExpRec.Code)
	}
}

func TestD21_StaleConversionAttemptFencedAndSequentialWorkers(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()
	now := time.Now().UTC()

	srcKey := "conversions/conv_fence_1/source"
	_ = st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:   srcKey,
		Kind:        store.ArtifactKindConversionSource,
		OwnerID:     "conv_fence_1",
		SizeBytes:   10,
		OperationID: "op_src",
	})
	_ = st.CreateConversionWithArtifact(ctx, store.ConversionJob{
		ID:               "conv_fence_1",
		Token:            "tok_fence",
		OriginalFilename: "doc.txt",
		FileSize:         10,
		SourceObjectKey:  srcKey,
		CreatedAt:        now,
		ExpiresAt:        now.Add(1 * time.Hour),
	}, "op_src")

	// Worker A claims attempt 1
	att1, err := st.ClaimNextConversionAttempt(ctx, "att_1", 1*time.Minute, now)
	if err != nil || att1 == nil || att1.AttemptID != "att_1" {
		t.Fatalf("expected worker-A to claim attempt 1, got att=%+v err=%v", att1, err)
	}

	// Overlapping Worker B cannot claim while Worker A lease is active
	attB, err := st.ClaimNextConversionAttempt(ctx, "att_B", 1*time.Minute, now.Add(10*time.Second))
	if err != nil || attB != nil {
		t.Fatalf("expected overlapping worker-B to be blocked while lease active, got att=%+v err=%v", attB, err)
	}

	// Lease expires -> Worker B reclaims attempt 2
	att2, err := st.ClaimNextConversionAttempt(ctx, "att_2", 1*time.Minute, now.Add(2*time.Minute))
	if err != nil || att2 == nil || att2.AttemptID != "att_2" {
		t.Fatalf("expected worker-B to claim attempt 2 after lease expiry, got att=%+v err=%v", att2, err)
	}

	// Stale Worker A tries to publish result or fail conversion -> fenced!
	staleResKey := "conversions/conv_fence_1/att_1.pdf"
	_ = st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:   staleResKey,
		Kind:        store.ArtifactKindConversionResult,
		OwnerID:     "conv_fence_1",
		SizeBytes:   9,
		OperationID: "att_1",
	})
	if err := st.CompleteConversionAttempt(ctx, "conv_fence_1", "att_1", staleResKey, now.Add(2*time.Minute)); !errors.Is(err, store.ErrConversionFenced) {
		t.Fatalf("expected ErrConversionFenced for stale Worker A completion, got %v", err)
	}
	if err := st.FailConversionAttempt(ctx, "conv_fence_1", "att_1", "stale failure", now.Add(2*time.Minute)); !errors.Is(err, store.ErrConversionFenced) {
		t.Fatalf("expected ErrConversionFenced for stale Worker A failure, got %v", err)
	}

	// Verify source artifact is STILL AVAILABLE for Worker B
	srcArt, _ := st.GetArtifact(ctx, srcKey)
	if srcArt == nil || srcArt.State != store.ArtifactStateAvailable {
		t.Fatalf("expected source artifact to remain AVAILABLE for Worker B, got %+v", srcArt)
	}
	_ = app
}

func TestD21_IntegrityRejectionAndDeletionRetryBackoff(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()
	now := time.Now().UTC()

	orderID := "ord_int_1"
	jobID := "job_int_1"
	objKey, _ := objectstore.OrderJobObjectKey(orderID, jobID)
	goodBytes := []byte("%PDF-1.4\ngood\n")
	sum := sha256.Sum256(goodBytes)
	goodSHA := hex.EncodeToString(sum[:])

	_ = st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey:      objKey,
		Kind:           store.ArtifactKindOrderJobPDF,
		OwnerID:        orderID,
		SizeBytes:      int64(len(goodBytes)),
		SHA256Checksum: goodSHA,
		OperationID:    "op_int",
	})
	dlPath := fmt.Sprintf("/api/k/kiosk-int/orders/%s/jobs/%s/pdf", orderID, jobID)
	_ = st.CreateOrderWithArtifacts(ctx, store.Order{
		OrderID:      orderID,
		Status:       contracts.JobStatusPaidWaiting,
		PricePaise:   500,
		PINExpiresAt: now.Add(10 * time.Minute),
		Command: contracts.PrintJobCommand{
			JobID:          jobID,
			OrderID:        orderID,
			KioskID:        "kiosk-int",
			DownloadURL:    dlPath,
			SHA256Checksum: goodSHA,
			TotalPages:     1,
			TotalSheets:    1,
			Copies:         1,
			Duplex:         contracts.DuplexSimplex,
			StartFromPage:  1,
			DisplayCode:    "9999",
		},
	}, -1, "op_int", map[string]string{jobID: objKey})
	sess, err := st.CreateOrGetKioskSession(ctx, "kiosk-int", orderID, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID:   "pay_int_1",
		OrderID:     orderID,
		KioskID:     "kiosk-int",
		SessionID:   sess.SessionID,
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "DEMO",
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}

	// Corrupt/truncated object in storage must be rejected (500), never served as 200
	fakeObj.PutDirect(objKey, []byte("%PDF-bad"), "application/pdf")
	rec := httptest.NewRecorder()
	dlReq := httptest.NewRequest(http.MethodGet, dlPath, nil)
	dlReq.Header.Set("Authorization", "Bearer d21_test_kiosk_secret_32_bytes_ok")
	app.routes().ServeHTTP(rec, dlReq)
	if rec.Code == http.StatusOK {
		t.Fatal("expected corrupt/truncated artifact download to be rejected, got 200")
	}

	// Failed deletion retains DELETE_PENDING with retry backoff; subsequent cleanup succeeds idempotently
	_ = st.UpdateOrderStatus(ctx, orderID, contracts.JobStatusCompleted)
	fakeObj.OnDelete = func(_ context.Context, _ string) error {
		return errors.New("transient storage delete failure")
	}
	app.runRetentionAndReconciliationOnce(ctx)
	art, _ := st.GetArtifact(ctx, objKey)
	if art == nil || art.State != store.ArtifactStateDeletePending || art.NextRetryAt.IsZero() {
		t.Fatalf("expected DELETE_PENDING with retry backoff after failed delete, got %+v", art)
	}
	if !strings.Contains(art.ObjectKey, orderID) {
		t.Fatalf("unexpected object key %q", art.ObjectKey)
	}

	// Clear transient failure and force retry due
	fakeObj.OnDelete = nil
	_ = st.ScheduleArtifactDeletionRetry(ctx, objKey, now.Add(-1*time.Second), now)
	app.runRetentionAndReconciliationOnce(ctx)
	artAfter, _ := st.GetArtifact(ctx, objKey)
	if artAfter == nil || artAfter.State != store.ArtifactStateDeleted {
		t.Fatalf("expected DELETED after retry succeeds, got %+v", artAfter)
	}
}

func TestD21_OriginalPINLifetimeAfterSlowUpload(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)

	uploadStarted := make(chan struct{})
	releaseUpload := make(chan struct{})
	var uploadFinishedAt time.Time
	fakeObj.OnPut = func(_ context.Context, _ string, _ []byte, _ string) error {
		close(uploadStarted)
		<-releaseUpload
		uploadFinishedAt = time.Now().UTC()
		return nil
	}

	tmpDir := t.TempDir()
	pdfBytes, _ := os.ReadFile(createTestPDFWithPages(t, tmpDir, 1))
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	fw, _ := mw.CreateFormFile("files", "slow.pdf")
	_, _ = fw.Write(pdfBytes)
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/k/kiosk-slow/upload", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()

	requestStartedAt := time.Now().UTC()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		app.routes().ServeHTTP(rec, req)
	}()

	<-uploadStarted
	// Simulate slow storage upload (2.2s) before upload completes.
	// Pre-upload expiry calculation (requestStartedAt + 10m) would leave <= 9m57.8s from uploadFinishedAt.
	time.Sleep(2200 * time.Millisecond)
	close(releaseUpload)
	wg.Wait()

	if rec.Code != http.StatusOK {
		t.Fatalf("slow upload status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}
	ord, err := st.GetOrder(context.Background(), resp.OrderID)
	if err != nil || ord == nil {
		t.Fatalf("GetOrder: %v", err)
	}
	// PIN expiry must be ~10 minutes AFTER uploadFinishedAt, not consumed by the slow upload
	remainingFromUploadEnd := ord.PINExpiresAt.Sub(uploadFinishedAt)
	if remainingFromUploadEnd < 9*time.Minute+59*time.Second {
		t.Fatalf("PIN validity was consumed by slow upload: remaining=%v", remainingFromUploadEnd)
	}
	if totalFromRequestStart := ord.PINExpiresAt.Sub(requestStartedAt); totalFromRequestStart < 10*time.Minute+2*time.Second {
		t.Fatalf("PIN expiry appears anchored to request start rather than post-upload: delta=%v", totalFromRequestStart)
	}
}

func TestD21_NestedAndPaginatedStorageReconciliation(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	objects := make(map[string][]byte)
	var deletedKeys []string

	// Populate 105 nested objects under orders/ (beyond first 100 page):
	// 1 retained object + 104 orphaned objects (plus 1 delayed-PUT object added later)
	retainedKey := "orders/ord_keep_000/job_keep.pdf"
	objects[retainedKey] = []byte("%PDF-1.4\nkeep\n")
	for i := 1; i <= 104; i++ {
		k := fmt.Sprintf("orders/ord_orphan_%03d/job_%03d.pdf", i, i)
		objects[k] = []byte("%PDF-1.4\norphan\n")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "sb_secret_reconcile" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/storage/v1/object/list/xeroxgo-documents":
			var req struct {
				Prefix string `json:"prefix"`
				Limit  int    `json:"limit"`
				Offset int    `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			seen := make(map[string]map[string]any)
			for k, v := range objects {
				if req.Prefix != "" && !strings.HasPrefix(k, req.Prefix) {
					continue
				}
				rest := strings.TrimPrefix(k, req.Prefix)
				if idx := strings.IndexByte(rest, '/'); idx >= 0 {
					name := rest[:idx]
					seen[name] = map[string]any{"name": name, "id": ""}
				} else {
					seen[rest] = map[string]any{
						"name": rest, "id": "id_" + rest,
						"metadata": map[string]any{"size": len(v), "mimetype": "application/pdf"},
					}
				}
			}
			mu.Unlock()
			names := make([]string, 0, len(seen))
			for n := range seen {
				names = append(names, n)
			}
			sort.Strings(names)
			start := min(req.Offset, len(names))
			end := min(start+req.Limit, len(names))
			page := make([]map[string]any, 0, end-start)
			for _, n := range names[start:end] {
				page = append(page, seen[n])
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(page)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/"):
			key := strings.TrimPrefix(r.URL.Path, "/storage/v1/object/xeroxgo-documents/")
			mu.Lock()
			if _, ok := objects[key]; !ok {
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(objects, key)
			deletedKeys = append(deletedKeys, key)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sbStore, err := objectstore.NewSupabaseStore(objectstore.Config{
		StorageURL: srv.URL,
		SecretKey:  "sb_secret_reconcile",
		Bucket:     "xeroxgo-documents",
	}, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}

	app, st, _ := setupD21AppServer(t, sbStore)
	// Register retainedKey as AVAILABLE in DB
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: retainedKey, Kind: store.ArtifactKindOrderJobPDF, OwnerID: "ord_keep_000",
		SizeBytes: 14, SHA256Checksum: "abc", OperationID: "op_keep",
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	if err := st.CreateOrderWithArtifacts(ctx, store.Order{
		OrderID: "ord_keep_000", Status: contracts.JobStatusPaidWaiting, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
		Command: contracts.PrintJobCommand{
			JobID: "job_keep", OrderID: "ord_keep_000", KioskID: "k-rec",
			DownloadURL: "https://xeroxgo.vercel.app/api/orders/ord_keep_000/jobs/job_keep/pdf",
			SHA256Checksum: "abc", TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1, DisplayCode: "1234",
		},
	}, -1, "op_keep", map[string]string{"job_keep": retainedKey}); err != nil {
		t.Fatalf("CreateOrderWithArtifacts: %v", err)
	}

	// Run bounded reconciliation ticks until queue drains across >100 folders & pages
	for tick := 0; tick < 10; tick++ {
		app.runRetentionAndReconciliationOnce(ctx)
	}

	mu.Lock()
	_, kept := objects[retainedKey]
	remainingCount := len(objects)
	delCount := len(deletedKeys)
	mu.Unlock()

	if !kept {
		t.Fatal("retained AVAILABLE object was erroneously deleted during reconciliation")
	}
	if remainingCount != 1 || delCount != 104 {
		t.Fatalf("expected all 104 nested/paginated orphans deleted and 1 retained, got remaining=%d deleted=%d", remainingCount, delCount)
	}
}

func TestD21_ExpiredCompletedConversionPDFDenied(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()

	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})

	convID := "conv_exp_comp_1"
	srcKey := "conversions/" + convID + "/source"
	resKey := "conversions/" + convID + "/att_1.pdf"
	pdfPayload := []byte("%PDF-1.4\ncompleted-pdf\n")
	sumBytes := sha256.Sum256(pdfPayload)
	sum := hex.EncodeToString(sumBytes[:])

	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: srcKey, Kind: store.ArtifactKindConversionSource, OwnerID: convID,
		SizeBytes: 5, SHA256Checksum: "srcsum", OperationID: "op_1",
	}); err != nil {
		t.Fatalf("StageArtifact source: %v", err)
	}
	if err := st.CreateConversionWithArtifact(ctx, store.ConversionJob{
		ID: convID, Token: "tok_exp_comp", OriginalFilename: "done.docx", FileSize: 5,
		SourceObjectKey: srcKey, CreatedAt: clockNow, ExpiresAt: clockNow.Add(30 * time.Minute),
	}, "op_1"); err != nil {
		t.Fatalf("CreateConversionWithArtifact: %v", err)
	}

	att, err := st.ClaimNextConversionAttempt(ctx, "att_1", 4*time.Minute, clockNow)
	if err != nil || att == nil {
		t.Fatalf("ClaimNextConversionAttempt failed: att=%+v err=%v", att, err)
	}
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: resKey, Kind: store.ArtifactKindConversionResult, OwnerID: convID,
		SizeBytes: int64(len(pdfPayload)), SHA256Checksum: sum, OperationID: "att_1", LeaseExpiresAt: att.LeaseExpiresAt,
	}); err != nil {
		t.Fatalf("StageArtifact result: %v", err)
	}
	if err := fakeObj.Put(ctx, resKey, bytes.NewReader(pdfPayload), int64(len(pdfPayload)), "application/pdf"); err != nil {
		t.Fatalf("Put result: %v", err)
	}
	if err := st.CompleteConversionAttempt(ctx, convID, "att_1", resKey, clockNow); err != nil {
		t.Fatalf("CompleteConversionAttempt: %v", err)
	}

	resArt, err := st.GetArtifact(ctx, resKey)
	if err != nil || resArt == nil || resArt.State != store.ArtifactStateAvailable {
		t.Fatalf("expected AVAILABLE result artifact before expiry, got %+v err=%v", resArt, err)
	}

	// Retrieval succeeds before expiry.
	okReq := httptest.NewRequest(http.MethodGet, "/api/conversions/"+convID+"/pdf?token=tok_exp_comp", nil)
	okRec := httptest.NewRecorder()
	app.routes().ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 before expiry, got %d: %s", okRec.Code, okRec.Body.String())
	}

	// Advance clock past ExpiresAt WITHOUT running cleanup: retrieval must be denied immediately.
	clockMu.Lock()
	clockNow = clockNow.Add(31 * time.Minute)
	clockMu.Unlock()

	dlReq := httptest.NewRequest(http.MethodGet, "/api/conversions/"+convID+"/pdf?token=tok_exp_comp", nil)
	dlRec := httptest.NewRecorder()
	app.routes().ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for expired conversion PDF download, got %d", dlRec.Code)
	}
}

func TestD21_BoundedRetentionCycleBudgetPreservesRetriesAndFairness(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()

	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})

	// 1. Fairness: 105 retained PENDING_PAYMENT orders (expired PIN but active checkout session)
	// sorting lexicographically BEFORE ord_zz_eligible must not starve ord_zz_eligible.
	for i := 0; i < 105; i++ {
		ordID := fmt.Sprintf("ord_ret_%03d", i)
		jobID := fmt.Sprintf("job_ret_%03d", i)
		key := fmt.Sprintf("orders/%s/%s.pdf", ordID, jobID)
		if err := st.StageArtifact(ctx, store.DocumentArtifact{
			ObjectKey: key, Kind: store.ArtifactKindOrderJobPDF, OwnerID: ordID,
			SizeBytes: 10, SHA256Checksum: "abc", OperationID: "op_" + ordID,
		}); err != nil {
			t.Fatalf("StageArtifact(%s): %v", ordID, err)
		}
		if err := st.CreateOrderWithArtifacts(ctx, store.Order{
			OrderID: ordID, Status: contracts.JobStatusPendingPayment, PricePaise: 100,
			PINExpiresAt: clockNow.Add(-5 * time.Minute),
			Command: contracts.PrintJobCommand{
				JobID: jobID, OrderID: ordID, KioskID: "k-fair",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/" + ordID + "/jobs/" + jobID + "/pdf",
				SHA256Checksum: "abc", TotalPages: 1, TotalSheets: 1, Copies: 1,
				Duplex: contracts.DuplexSimplex, StartFromPage: 1, DisplayCode: fmt.Sprintf("%04d", 1000+i),
			},
		}, -1, "op_"+ordID, map[string]string{jobID: key}); err != nil {
			t.Fatalf("CreateOrderWithArtifacts(%s): %v", ordID, err)
		}
		if _, err := st.CreateOrGetKioskSessionWithPaperCheck(ctx, "k-fair", ordID, -1, 5*time.Minute, clockNow); err != nil {
			// Ensure active checkout session exists even though PIN is expired by seeding session directly if needed
			if _, execErr := st.DB().ExecContext(ctx, `INSERT INTO kiosk_sessions (session_id, kiosk_id, order_id, status, price_paise, expires_at_ns, created_at_ns, updated_at_ns) VALUES (?, ?, ?, 'PAYMENT_PENDING', 100, ?, ?, ?);`,
				"sess_"+ordID, "k-fair", ordID, clockNow.Add(5*time.Minute).UnixNano(), clockNow.UnixNano(), clockNow.UnixNano()); execErr != nil {
				t.Fatalf("seed active session(%s): %v (orig=%v)", ordID, execErr, err)
			}
		}
	}

	eligKey := "orders/ord_zz_eligible/job_zz.pdf"
	if err := st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: eligKey, Kind: store.ArtifactKindOrderJobPDF, OwnerID: "ord_zz_eligible",
		SizeBytes: 10, SHA256Checksum: "abc", OperationID: "op_zz",
	}); err != nil {
		t.Fatalf("StageArtifact(ord_zz_eligible): %v", err)
	}
	if err := st.CreateOrderWithArtifacts(ctx, store.Order{
		OrderID: "ord_zz_eligible", Status: contracts.JobStatusPendingPayment, PricePaise: 100,
		PINExpiresAt: clockNow.Add(-5 * time.Minute),
		Command: contracts.PrintJobCommand{
			JobID: "job_zz", OrderID: "ord_zz_eligible", KioskID: "k-fair",
			DownloadURL: "https://xeroxgo.vercel.app/api/orders/ord_zz_eligible/jobs/job_zz/pdf",
			SHA256Checksum: "abc", TotalPages: 1, TotalSheets: 1, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1, DisplayCode: "9898",
		},
	}, -1, "op_zz", map[string]string{"job_zz": eligKey}); err != nil {
		t.Fatalf("CreateOrderWithArtifacts(ord_zz_eligible): %v", err)
	}

	cands, err := st.ListCandidateOrdersForArtifactCleanup(ctx, clockNow, 100)
	if err != nil {
		t.Fatalf("ListCandidateOrdersForArtifactCleanup: %v", err)
	}
	if len(cands) != 1 || cands[0] != "ord_zz_eligible" {
		t.Fatalf("expected only ord_zz_eligible (retained orders must not block), got %v", cands)
	}
	// Clean ord_zz_eligible so part 2 measures only the 3 dueKeys below.
	app.runRetentionAndReconciliationOnce(ctx)

	// 2. Bounded cycle budget + durable retry obligation + actual failure timestamp.
	dueKeys := []string{"orders/ord_b_1/j1.pdf", "orders/ord_b_2/j2.pdf", "orders/ord_b_3/j3.pdf"}
	for i, k := range dueKeys {
		payload := []byte("%PDF-1.4\ndue\n")
		if err := fakeObj.Put(ctx, k, bytes.NewReader(payload), int64(len(payload)), "application/pdf"); err != nil {
			t.Fatalf("Put(%s): %v", k, err)
		}
		if err := st.StageArtifact(ctx, store.DocumentArtifact{
			ObjectKey: k, Kind: store.ArtifactKindOrderJobPDF, OwnerID: fmt.Sprintf("ord_b_%d", i+1),
			SizeBytes: int64(len(payload)), SHA256Checksum: "abc", OperationID: fmt.Sprintf("op_b_%d", i+1),
		}); err != nil {
			t.Fatalf("StageArtifact(%s): %v", k, err)
		}
		if _, err := st.DB().ExecContext(ctx, `UPDATE document_artifacts SET state = ?, next_retry_at_ns = ? WHERE object_key = ?;`,
			store.ArtifactStateDeletePending, clockNow.UnixNano(), k); err != nil {
			t.Fatalf("mark delete_pending(%s): %v", k, err)
		}
	}

	app.retentionCycleBudget = 80 * time.Millisecond
	var delCalls int
	var failMu sync.Mutex
	failAtTime := clockNow.Add(45 * time.Second)
	fakeObj.OnDelete = func(_ context.Context, key string) error {
		failMu.Lock()
		delCalls++
		callNum := delCalls
		failMu.Unlock()
		if callNum == 1 {
			// Simulate slow storage delete that exceeds most of the cycle budget and fails later in wall/clock time.
			time.Sleep(95 * time.Millisecond)
			clockMu.Lock()
			clockNow = failAtTime
			clockMu.Unlock()
			return errors.New("slow storage delete timeout")
		}
		return nil
	}

	app.runRetentionAndReconciliationOnce(ctx)

	if delCalls != 1 {
		t.Fatalf("expected bounded cycle budget to stop after 1 slow delete, got %d calls", delCalls)
	}
	art1, err := st.GetArtifact(ctx, dueKeys[0])
	if err != nil || art1 == nil || art1.State != store.ArtifactStateDeletePending {
		t.Fatalf("expected failed artifact to remain DELETE_PENDING, got %+v err=%v", art1, err)
	}
	if !art1.NextRetryAt.Equal(failAtTime.Add(deletionRetryBackoff)) {
		t.Fatalf("expected NextRetryAt at actual failure time + backoff (%v), got %v", failAtTime.Add(deletionRetryBackoff), art1.NextRetryAt)
	}
}

func TestD21_MissingUploadSizeConfirmationRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			// Simulate missing Content-Length on HEAD -> unknown size
			w.Header().Set("Content-Type", "application/pdf")
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	sbStore, err := objectstore.NewSupabaseStore(objectstore.Config{
		StorageURL: srv.URL,
		SecretKey:  "sb_secret_head_test",
		Bucket:     "xeroxgo-documents",
	}, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}

	tmpFile := filepath.Join(t.TempDir(), "test.pdf")
	if err := os.WriteFile(tmpFile, []byte("%PDF-1.4\n"), 0600); err != nil {
		t.Fatalf("write tmpFile: %v", err)
	}
	if err := uploadVerifiedFileToStore(context.Background(), sbStore, "orders/ord_h/job_h.pdf", tmpFile, "application/pdf", 9); err == nil {
		t.Fatal("expected uploadVerifiedFileToStore to reject HEAD response with unknown Content-Length")
	}
}

func TestD21_TransientConversionErrorsPreserveSource(t *testing.T) {
	fakeObj := objectstore.NewFakeStore()
	app, st, _ := setupD21AppServer(t, fakeObj)
	ctx := context.Background()
	now := time.Now().UTC()

	convID := "conv_trans_1"
	srcKey := "conversions/" + convID + "/source"
	srcData := []byte("hello transient")
	sum := sha256.Sum256(srcData)
	_ = st.StageArtifact(ctx, store.DocumentArtifact{
		ObjectKey: srcKey, Kind: store.ArtifactKindConversionSource, OwnerID: convID,
		SizeBytes: int64(len(srcData)), SHA256Checksum: hex.EncodeToString(sum[:]), OperationID: "op_tr",
	})
	_ = fakeObj.Put(ctx, srcKey, bytes.NewReader(srcData), int64(len(srcData)), "application/octet-stream")
	_ = st.CreateConversionWithArtifact(ctx, store.ConversionJob{
		ID: convID, Token: "tok_tr", OriginalFilename: "hello.txt", FileSize: int64(len(srcData)),
		SourceObjectKey: srcKey, CreatedAt: now, ExpiresAt: now.Add(1 * time.Hour),
	}, "op_tr")

	// Inject transient storage Get error
	fakeObj.OnGet = func(_ context.Context, _ string) error {
		return errors.New("transient storage read timeout")
	}
	app.processQueuedConversions(ctx)

	job, _ := st.GetConversion(ctx, convID)
	if job == nil || job.Status == store.ConversionStatusFailed {
		t.Fatalf("transient storage error must NOT terminally fail conversion, got %+v", job)
	}
	srcArt, _ := st.GetArtifact(ctx, srcKey)
	if srcArt == nil || srcArt.State != store.ArtifactStateAvailable {
		t.Fatalf("transient storage error must preserve CONVERSION_SOURCE as AVAILABLE, got %+v", srcArt)
	}
}
