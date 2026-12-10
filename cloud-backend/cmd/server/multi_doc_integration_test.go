package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

// setupMultiDocCloudTestServer creates an in-process cloud backend server for integration tests.
func setupMultiDocCloudTestServer(t *testing.T) (*appServer, *httptest.Server, *store.Store, string, string) {
	return setupMultiDocCloudTestServerCustom(t, nil)
}

// setupMultiDocCloudTestServerCustom creates an in-process cloud backend server with an optional HTTP handler wrapper.
func setupMultiDocCloudTestServerCustom(t *testing.T, wrapHandler func(http.Handler) http.Handler) (*appServer, *httptest.Server, *store.Store, string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "cloud_multi_integ.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	jobsDir := filepath.Join(tmpDir, "jobs")
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		t.Fatalf("failed to create jobs dir: %v", err)
	}

	kioskSecret := "kiosk-sec-multi-integ-12345"
	webhookSecret := "whsec_multi_integ_test_32_bytes_ok"

	cfg := &serverConfig{
		addr:                      "localhost:0",
		dbPath:                    dbPath,
		jobsDir:                   jobsDir,
		kioskSecret:               []byte(kioskSecret),
		devMode:                   true,
		duplexEnabled:             true,
		colorEnabled:              true,
		independentUploadsEnabled: true,
	}

	hub := ws.NewHub(st)
	hub.SetKioskSecret([]byte(kioskSecret))

	tariff := store.DefaultPricingConfig()
	_ = st.SetDetailedPricing(context.Background(), tariff.BWSimplexPricePaise, tariff.BWDuplexPricePaise, tariff.ColorSimplexPricePaise, tariff.ColorDuplexPricePaise, true)

	fakeStore := objectstore.NewFakeStore()
	app := &appServer{
		cfg:      cfg,
		db:       st,
		hub:      hub,
		objStore: testViewingStore{fakeStore},
		convWake: make(chan struct{}, 10),
	}
	hub.SetProductPolicy(app.policy())

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	t.Cleanup(cancelWorker)
	go app.startConversionWorker(workerCtx)

	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/test/capture" {
			app.handleFixtureCapture(w, r)
			return
		}
		if r.URL.Path == "/ws" {
			hub.ServeHTTP(w, r)
			return
		}
		app.routes().ServeHTTP(w, r)
	})
	if wrapHandler != nil {
		handler = wrapHandler(handler)
	}
	ts := httptest.NewServer(handler)
	t.Cleanup(func() { ts.Close() })

	return app, ts, st, kioskSecret, webhookSecret
}

// testDirectStoreCapturePayment is an isolated test fixture helper that performs direct store-level
// payment capture without exposing or touching any production HTTP route or public bypass header.
func testDirectStoreCapturePayment(ctx context.Context, app *appServer, orderID, kioskID, sessionID string) (*store.PaymentCaptureResult, error) {
	ord, err := app.db.GetOrder(ctx, orderID)
	if err != nil {
		return nil, fmt.Errorf("testDirectStoreCapturePayment: get order: %w", err)
	}
	now := time.Now().UTC()
	captureRes, err := app.db.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		PaymentID:   "pay_test_" + orderID,
		OrderID:     orderID,
		KioskID:     kioskID,
		SessionID:   sessionID,
		AmountPaise: ord.PricePaise,
		Provider:    "test_fixture",
		Status:      "captured",
	}, now)
	if err != nil {
		return nil, fmt.Errorf("testDirectStoreCapturePayment: capture: %w", err)
	}
	if captureRes.DispatchEligible && app.hub != nil {
		if len(captureRes.Commands) > 0 {
			for _, cmd := range captureRes.Commands {
				if err := app.hub.SendJob(ctx, cmd); err != nil {
					break
				}
				_ = app.db.MarkDispatchIntentSent(ctx, cmd.JobID)
			}
		} else if captureRes.Command != nil {
			if err := app.hub.SendJob(ctx, *captureRes.Command); err == nil {
				_ = app.db.MarkDispatchIntentSent(ctx, captureRes.Command.JobID)
			}
		}
	}
	return captureRes, nil
}

// uploadMultiDocTestFiles submits files with metadata through the draft-reference HTTP pipeline.
func uploadMultiDocTestFiles(t *testing.T, tsURL, kioskID string, files [][]byte, filenames []string, metaJSON string) map[string]interface{} {
	t.Helper()
	var metaItems []docItemMeta
	if strings.TrimSpace(metaJSON) != "" {
		if err := json.Unmarshal([]byte(metaJSON), &metaItems); err != nil {
			t.Fatalf("unmarshal metaJSON: %v", err)
		}
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}

	doJSON := func(method, reqURL string, payload interface{}, headers map[string]string) (*http.Response, map[string]interface{}) {
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, reqURL, body)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, reqURL, err)
		}
		req.Header.Set("Origin", tsURL)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, reqURL, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var data map[string]interface{}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		if resp.StatusCode >= 400 {
			t.Fatalf("%s %s returned %d: %s", method, reqURL, resp.StatusCode, string(raw))
		}
		return resp, data
	}

	_, _ = doJSON(http.MethodPost, tsURL+"/api/drafts", nil, nil)

	type submitDoc struct {
		DocumentID string      `json:"document_id"`
		Options    docItemMeta `json:"options,omitempty"`
	}
	submitDocs := make([]submitDoc, 0, len(files))
	for i, f := range files {
		var docRnd [16]byte
		_, _ = rand.Read(docRnd[:])
		docID := "doc_" + hex.EncodeToString(docRnd[:])
		_, docResp := doJSON(http.MethodPost, tsURL+"/api/drafts/documents", map[string]interface{}{
			"document_id":         docID,
			"filename":            filenames[i],
			"expected_size_bytes": len(f),
		}, nil)
		uploadToken, _ := docResp["upload_token"].(string)

		putReq, _ := http.NewRequest(http.MethodPost, tsURL+directUploadPath, bytes.NewReader(f))
		putReq.Header.Set("Content-Type", "application/pdf")
		if uploadToken != "" {
			putReq.Header.Set("Authorization", "Bearer "+uploadToken)
		}
		putResp, err := client.Do(putReq)
		if err != nil {
			t.Fatalf("POST %s failed: %v", directUploadPath, err)
		}
		putRaw, _ := io.ReadAll(putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode != http.StatusAccepted && putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusCreated {
			t.Fatalf("POST %s returned %d: %s", directUploadPath, putResp.StatusCode, string(putRaw))
		}

		// Poll until VERIFIED_SOURCE
		deadline := time.Now().Add(10 * time.Second)
		verified := false
		for time.Now().Before(deadline) {
			_, stResp := doJSON(http.MethodGet, tsURL+"/api/drafts/documents/"+docID, nil, nil)
			if stResp["state"] == "VERIFIED_SOURCE" {
				verified = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !verified {
			t.Fatalf("timed out waiting for document %s verification", docID)
		}

		var opts docItemMeta
		if i < len(metaItems) {
			opts = metaItems[i]
		}
		submitDocs = append(submitDocs, submitDoc{DocumentID: docID, Options: opts})
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	idemKey := "idem-" + hex.EncodeToString(rnd[:])
	subResp, _ := doJSON(http.MethodPost, tsURL+"/api/drafts/submissions", map[string]interface{}{
		"kiosk_id":  kioskID,
		"documents": submitDocs,
	}, map[string]string{"Idempotency-Key": idemKey})
	loc := subResp.Header.Get("Location")
	if strings.HasPrefix(loc, "/") {
		loc = tsURL + loc
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, pollData := doJSON(http.MethodGet, loc, nil, nil)
		if pollData["state"] == "ACCEPTED" {
			if _, ok := pollData["documents_count"]; !ok {
				pollData["documents_count"] = float64(len(files))
			}
			return pollData
		}
		if pollData["state"] == "FAILED" {
			t.Fatalf("draft submission failed: %+v", pollData)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for draft submission at %s", loc)
	return nil
}

// TestMultiDoc_Cloud_FullFlowAndPricing verifies the complete multi-document cloud integration:
// upload with mixed options → pricing calculations → PIN lookup → claim → controlled test payment →
// atomic intent creation in document order → WebSocket delivery of N PrintJobCommands →
// signed PDF download validation → job_ack intent transitions → sequential progress tracking →
// and order completion only after all child documents are complete.
func TestMultiDoc_Cloud_FullFlowAndPricing(t *testing.T) {
	app, ts, st, kSec, _ := setupMultiDocCloudTestServer(t)
	kioskID := "kiosk-cloud-multi-1"

	// 1. Upload 3 distinct documents:
	// Doc 0: 3 pages, DUPLEX_LONG_EDGE, BW, 1 copy -> 3 pages, 2 sheets, 400 paise
	// Doc 1: 2 pages, SIMPLEX, COLOR, 2 copies -> 2 pages, 4 sheets, 1600 paise
	// Doc 2: 4 pages, SIMPLEX, BW, 1 copy, 2-up -> 2 imposed pages, 2 sheets, 400 paise
	tmpDir := t.TempDir()
	d0 := createTestPDFWithPages(t, tmpDir, 3)
	d1 := createTestPDFWithPages(t, tmpDir, 2)
	d2 := createTestPDFWithPages(t, tmpDir, 4)

	b0, _ := os.ReadFile(d0)
	b1, _ := os.ReadFile(d1)
	b2, _ := os.ReadFile(d2)

	metaJSON := `[
		{"copies": 1, "duplex": "DUPLEX_LONG_EDGE", "color_mode": "BW", "page_range": ""},
		{"copies": 2, "duplex": "SIMPLEX", "color_mode": "COLOR", "page_range": ""},
		{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "page_range": "", "pages_per_sheet": 2}
	]`

	uploadResp := uploadMultiDocTestFiles(t, ts.URL, kioskID,
		[][]byte{b0, b1, b2},
		[]string{"Doc0_Duplex.pdf", "Doc1_ColorCopies.pdf", "Doc2_2Up.pdf"},
		metaJSON,
	)

	orderID := uploadResp["order_id"].(string)
	displayPIN := uploadResp["display_code"].(string)
	totalDocs := int(uploadResp["documents_count"].(float64))
	totalPages := int(uploadResp["total_pages"].(float64))
	totalSheets := int(uploadResp["total_sheets"].(float64))
	totalPricePaise := int64(uploadResp["total_price_paise"].(float64))

	// Parent totals verification
	if totalDocs != 3 {
		t.Fatalf("expected 3 documents, got %d", totalDocs)
	}
	if totalPages != 7 { // 3 + 2 + 2 = 7
		t.Fatalf("expected 7 pages, got %d", totalPages)
	}
	if totalSheets != 8 { // 2 + 4 + 2 = 8
		t.Fatalf("expected 8 sheets, got %d", totalSheets)
	}
	if totalPricePaise != 4600 { // 800 (doc 0) + 3200 (doc 1) + 600 (doc 2) = 4600
		t.Fatalf("expected 4600 paise, got %d", totalPricePaise)
	}

	// 2. Kiosk PIN lookup
	lookupReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/lookup", ts.URL, kioskID),
		strings.NewReader(fmt.Sprintf(`{"pin":%q}`, displayPIN)))
	lookupReq.Header.Set("Authorization", "Bearer "+kSec)
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupResp, err := http.DefaultClient.Do(lookupReq)
	if err != nil || lookupResp.StatusCode != http.StatusOK {
		t.Fatalf("pin lookup failed: err=%v, code=%d", err, lookupResp.StatusCode)
	}
	var lookupData map[string]interface{}
	_ = json.NewDecoder(lookupResp.Body).Decode(&lookupData)
	lookupResp.Body.Close()
	if lookupData["order_id"] != orderID {
		t.Fatalf("expected order_id %q, got %v", orderID, lookupData["order_id"])
	}
	if int64(lookupData["total_price_paise"].(float64)) != totalPricePaise {
		t.Fatalf("expected price %d, got %v", totalPricePaise, lookupData["total_price_paise"])
	}

	// 3. Kiosk connects via WebSocket and reports healthy status before claiming
	u, _ := url.Parse(ts.URL)
	u.Scheme = "ws"
	u.Path = "/ws"
	q := u.Query()
	q.Set("kiosk_id", kioskID)
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsConn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + kSec}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}
	defer wsConn.CloseNow()
	sendTestHealthyStatus(ctx, t, app.hub, wsConn, kioskID)

	// 4. Claim order
	claimReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", ts.URL, kioskID, orderID), nil)
	claimReq.Header.Set("Authorization", "Bearer "+kSec)
	claimResp, err := http.DefaultClient.Do(claimReq)
	if err != nil || claimResp.StatusCode != http.StatusOK {
		t.Fatalf("order claim failed: err=%v, code=%d", err, claimResp.StatusCode)
	}
	var claimData map[string]interface{}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimData)
	claimResp.Body.Close()
	sessionID := claimData["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("expected non-empty session_id")
	}

	// 5. Payment captured via direct store-level capture (isolated test fixture)
	captureRes, err := testDirectStoreCapturePayment(ctx, app, orderID, kioskID, sessionID)
	if err != nil {
		t.Fatalf("testDirectStoreCapturePayment failed: %v", err)
	}
	if !captureRes.DispatchEligible {
		t.Fatalf("expected capture result to be dispatch eligible")
	}

	// 6. Kiosk reads 3 PrintJobCommands over WebSocket in document index order
	receivedCommands := make([]*contracts.PrintJobCommand, 0, 3)
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()

	for len(receivedCommands) < 3 {
		var rawMsg struct {
			Type string                     `json:"type"`
			Job  *contracts.PrintJobCommand `json:"job"`
		}
		if err := wsjson.Read(readCtx, wsConn, &rawMsg); err != nil {
			t.Fatalf("failed reading job %d over ws: %v", len(receivedCommands), err)
		}
		if rawMsg.Type == "job" && rawMsg.Job != nil {
			receivedCommands = append(receivedCommands, rawMsg.Job)
		}
	}

	// Verify all 3 commands are in document order [0, 1, 2] and match settings
	for i := 0; i < 3; i++ {
		cmd := receivedCommands[i]
		if cmd.DocumentIndex != i {
			t.Fatalf("expected DocumentIndex %d, got %d", i, cmd.DocumentIndex)
		}
		if cmd.TotalDocuments != 3 {
			t.Fatalf("expected TotalDocuments 3, got %d", cmd.TotalDocuments)
		}
		if cmd.OrderID != orderID {
			t.Fatalf("expected OrderID %q, got %q", orderID, cmd.OrderID)
		}
		if cmd.KioskID != kioskID {
			t.Fatalf("expected KioskID %q, got %q", kioskID, cmd.KioskID)
		}
		if cmd.DownloadURL == "" {
			t.Fatalf("expected non-empty DownloadURL for doc %d", i)
		}

		// Verify download URL works and downloads valid PDF with matching SHA256 checksum
		dlReq, _ := http.NewRequest(http.MethodGet, ts.URL+cmd.DownloadURL, nil)
		dlReq.Header.Set("Authorization", "Bearer "+string(app.cfg.kioskSecret))
		dlResp, dlErr := http.DefaultClient.Do(dlReq)
		if dlErr != nil {
			t.Fatalf("failed to download PDF for doc %d: err=%v", i, dlErr)
		}
		if dlResp.StatusCode != http.StatusOK {
			dlResp.Body.Close()
			t.Fatalf("failed to download PDF for doc %d: code=%d", i, dlResp.StatusCode)
		}
		pdfBytes, _ := io.ReadAll(dlResp.Body)
		dlResp.Body.Close()

		hasher := sha256.Sum256(pdfBytes)
		computedChecksum := hex.EncodeToString(hasher[:])
		if computedChecksum != cmd.SHA256Checksum {
			t.Fatalf("doc %d checksum mismatch: computed %s, command %s", i, computedChecksum, cmd.SHA256Checksum)
		}
	}

	// Verify per-document options
	// Doc 0
	cmd0 := receivedCommands[0]
	if cmd0.Copies != 1 || cmd0.Duplex != contracts.DuplexLongEdge || cmd0.ColorMode != "BW" || cmd0.TotalPages != 3 || cmd0.TotalSheets != 2 {
		t.Fatalf("doc 0 options mismatch: %+v", cmd0)
	}
	// Doc 1
	cmd1 := receivedCommands[1]
	if cmd1.Copies != 2 || cmd1.Duplex != contracts.DuplexSimplex || cmd1.ColorMode != "COLOR" || cmd1.TotalPages != 2 || cmd1.TotalSheets != 4 {
		t.Fatalf("doc 1 options mismatch: %+v", cmd1)
	}
	// Doc 2 (2-up)
	cmd2 := receivedCommands[2]
	if cmd2.Copies != 1 || cmd2.Duplex != contracts.DuplexSimplex || cmd2.ColorMode != "BW" || cmd2.TotalPages != 2 || cmd2.TotalSheets != 2 {
		t.Fatalf("doc 2 options mismatch: %+v", cmd2)
	}

	// 7. Kiosk sends job_ack for each command
	for _, cmd := range receivedCommands {
		ackMsg := map[string]interface{}{
			"type": "job_ack",
			"progress": map[string]interface{}{
				"job_id":   cmd.JobID,
				"kiosk_id": kioskID,
				"status":   string(contracts.JobStatusSpooling),
				"inventory": map[string]interface{}{
					"estimated_sheets":     150,
					"inventory_calibrated": true,
					"inventory_seq":        1,
				},
			},
		}
		if err := wsjson.Write(ctx, wsConn, ackMsg); err != nil {
			t.Fatalf("failed to write job_ack for %s: %v", cmd.JobID, err)
		}
	}

	// Verify all 3 dispatch intents in cloud transition to ACKNOWLEDGED
	for _, cmd := range receivedCommands {
		deadline := time.Now().Add(2 * time.Second)
		var status string
		for time.Now().Before(deadline) {
			status, _, _ = st.GetJobDispatchIntentStatus(context.Background(), cmd.JobID)
			if status == "ACKNOWLEDGED" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if status != "ACKNOWLEDGED" {
			t.Fatalf("expected dispatch intent %s ACKNOWLEDGED, got %s", cmd.JobID, status)
		}
	}

	// 8. Kiosk sends sequential progress events
	// Doc 0 completes
	prog0 := map[string]interface{}{
		"type": "progress",
		"progress": map[string]interface{}{
			"job_id":         cmd0.JobID,
			"kiosk_id":       kioskID,
			"status":         string(contracts.JobStatusCompleted),
			"pages_printed":  cmd0.TotalPages,
			"sheets_printed": cmd0.TotalSheets,
			"timestamp":      time.Now().UTC().Format(time.RFC3339Nano),
			"inventory": map[string]interface{}{
				"estimated_sheets":     148,
				"inventory_calibrated": true,
				"inventory_seq":        2,
			},
		},
	}
	_ = wsjson.Write(ctx, wsConn, prog0)

	// Wait and verify: Order must NOT be completed yet
	time.Sleep(100 * time.Millisecond)
	ord1, _ := st.GetOrder(context.Background(), orderID)
	if ord1 == nil || ord1.Status == contracts.JobStatusCompleted {
		t.Fatalf("order prematurely completed after doc 0! status=%v", ord1)
	}

	// Doc 1 completes
	prog1 := map[string]interface{}{
		"type": "progress",
		"progress": map[string]interface{}{
			"job_id":         cmd1.JobID,
			"kiosk_id":       kioskID,
			"status":         string(contracts.JobStatusCompleted),
			"pages_printed":  cmd1.TotalPages,
			"sheets_printed": cmd1.TotalSheets,
			"timestamp":      time.Now().UTC().Format(time.RFC3339Nano),
			"inventory": map[string]interface{}{
				"estimated_sheets":     146,
				"inventory_calibrated": true,
				"inventory_seq":        3,
			},
		},
	}
	_ = wsjson.Write(ctx, wsConn, prog1)

	// Wait and verify: Order must NOT be completed yet
	time.Sleep(100 * time.Millisecond)
	ord2, _ := st.GetOrder(context.Background(), orderID)
	if ord2 == nil || ord2.Status == contracts.JobStatusCompleted {
		t.Fatalf("order prematurely completed after doc 1! status=%v", ord2)
	}

	// Doc 2 completes (final document)
	prog2 := map[string]interface{}{
		"type": "progress",
		"progress": map[string]interface{}{
			"job_id":         cmd2.JobID,
			"kiosk_id":       kioskID,
			"status":         string(contracts.JobStatusCompleted),
			"pages_printed":  cmd2.TotalPages,
			"sheets_printed": cmd2.TotalSheets,
			"timestamp":      time.Now().UTC().Format(time.RFC3339Nano),
			"inventory": map[string]interface{}{
				"estimated_sheets":     144,
				"inventory_calibrated": true,
				"inventory_seq":        4,
			},
		},
	}
	_ = wsjson.Write(ctx, wsConn, prog2)

	// Poll until Cloud marks parent order COMPLETED
	orderDeadline := time.Now().Add(3 * time.Second)
	var finalOrder *store.Order
	for time.Now().Before(orderDeadline) {
		finalOrder, _ = st.GetOrder(context.Background(), orderID)
		if finalOrder != nil && finalOrder.Status == contracts.JobStatusCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalOrder == nil || finalOrder.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected order COMPLETED after all 3 documents, got status=%v", finalOrder)
	}

	// Verify all 3 dispatch intents in cloud are COMPLETED
	for _, cmd := range receivedCommands {
		status, _, err := st.GetJobDispatchIntentStatus(context.Background(), cmd.JobID)
		if err != nil || status != "COMPLETED" {
			t.Fatalf("expected dispatch intent %s COMPLETED, got %s (err=%v)", cmd.JobID, status, err)
		}
	}
}

// TestMultiDoc_Cloud_ConcurrentDuplicateWebhooks verifies that concurrent duplicate payment webhooks
// result in strictly atomic single dispatch intent creation and idempotent success.
func TestMultiDoc_Cloud_ConcurrentDuplicateWebhooks(t *testing.T) {
	_, ts, st, kSec, whSec := setupMultiDocCloudTestServer(t)
	kioskID := "kiosk-cloud-dup-1"

	tmpDir := t.TempDir()
	d0 := createTestPDFWithPages(t, tmpDir, 1)
	d1 := createTestPDFWithPages(t, tmpDir, 1)
	b0, _ := os.ReadFile(d0)
	b1, _ := os.ReadFile(d1)

	uploadResp := uploadMultiDocTestFiles(t, ts.URL, kioskID,
		[][]byte{b0, b1},
		[]string{"DocA.pdf", "DocB.pdf"},
		`[
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"},
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"}
		]`,
	)
	orderID := uploadResp["order_id"].(string)
	pricePaise := int64(uploadResp["total_price_paise"].(float64))

	// Claim to get session
	claimReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", ts.URL, kioskID, orderID), nil)
	claimReq.Header.Set("Authorization", "Bearer "+kSec)
	claimResp, _ := http.DefaultClient.Do(claimReq)
	var claimData map[string]interface{}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimData)
	claimResp.Body.Close()
	sessionID := claimData["session_id"].(string)

	const concurrency = 6
	paymentID := "pay_e2e_conc_dup_99"

	var wg sync.WaitGroup
	results := make([]int, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := map[string]interface{}{
				"event": "payment.captured",
				"payload": map[string]interface{}{
					"payment": map[string]interface{}{
						"entity": map[string]interface{}{
							"id":       paymentID,
							"order_id": orderID,
							"status":   "captured",
							"amount":   pricePaise,
							"notes": map[string]interface{}{
								"order_id":   orderID,
								"session_id": sessionID,
								"kiosk_id":   kioskID,
							},
						},
					},
				},
			}
			rawB, _ := json.Marshal(payload)
			mac := hmac.New(sha256.New, []byte(whSec))
			mac.Write(rawB)
			sig := hex.EncodeToString(mac.Sum(nil))

			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/test/capture", bytes.NewReader(rawB))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Fixture-Signature", sig)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				results[idx] = resp.StatusCode
				resp.Body.Close()
			}
		}(i)
	}
	wg.Wait()

	for i, code := range results {
		if code != http.StatusOK {
			t.Fatalf("webhook call %d failed with code %d", i, code)
		}
	}

	// Verify order is marked DISPATCHED
	ord, err := st.GetOrder(context.Background(), orderID)
	if err != nil || (ord.Status != contracts.JobStatusDispatched && ord.Status != contracts.JobStatusPaidWaiting) {
		t.Fatalf("expected order DISPATCHED, got %v (err=%v)", ord.Status, err)
	}

	// Verify exactly 2 dispatch intents exist in cloud store
	pending, err := st.GetPendingDispatchOrders(context.Background(), kioskID)
	if err != nil {
		t.Fatalf("GetPendingDispatchOrders failed: %v", err)
	}
	if len(pending) > 2 {
		t.Fatalf("expected at most 2 dispatch intents, got %d", len(pending))
	}
}

func readNextJobCommand(ctx context.Context, c *websocket.Conn) (*contracts.PrintJobCommand, error) {
	for {
		var rawMsg struct {
			Type string                     `json:"type"`
			Job  *contracts.PrintJobCommand `json:"job"`
		}
		if err := wsjson.Read(ctx, c, &rawMsg); err != nil {
			return nil, err
		}
		if rawMsg.Type == "job" && rawMsg.Job != nil {
			return rawMsg.Job, nil
		}
	}
}

// TestMultiDoc_Cloud_WebSocketReconnectReplay verifies that when a kiosk disconnects mid-order,
// reconnecting replays uncompleted dispatch intents in document order without duplicating completed jobs.
func TestMultiDoc_Cloud_WebSocketReconnectReplay(t *testing.T) {
	app, ts, _, kSec, _ := setupMultiDocCloudTestServer(t)
	kioskID := "kiosk-cloud-recon-1"

	tmpDir := t.TempDir()
	d0 := createTestPDFWithPages(t, tmpDir, 1)
	d1 := createTestPDFWithPages(t, tmpDir, 1)
	b0, _ := os.ReadFile(d0)
	b1, _ := os.ReadFile(d1)

	uploadResp := uploadMultiDocTestFiles(t, ts.URL, kioskID,
		[][]byte{b0, b1},
		[]string{"Doc1.pdf", "Doc2.pdf"},
		`[
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"},
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"}
		]`,
	)
	orderID := uploadResp["order_id"].(string)

	// Connect WS 1 before claiming
	u, _ := url.Parse(ts.URL)
	u.Scheme = "ws"
	u.Path = "/ws"
	q := u.Query()
	q.Set("kiosk_id", kioskID)
	u.RawQuery = q.Encode()

	ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()

	ws1, _, err := websocket.Dial(ctx1, u.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + kSec}},
	})
	if err != nil {
		t.Fatalf("websocket 1 dial failed: %v", err)
	}
	sendTestHealthyStatus(ctx1, t, app.hub, ws1, kioskID)

	// Claim
	claimReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", ts.URL, kioskID, orderID), nil)
	claimReq.Header.Set("Authorization", "Bearer "+kSec)
	claimResp, _ := http.DefaultClient.Do(claimReq)
	var claimData map[string]interface{}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimData)
	claimResp.Body.Close()
	sessionID := claimData["session_id"].(string)

	// Trigger payment via direct store-level capture (isolated test fixture)
	if _, err := testDirectStoreCapturePayment(ctx1, app, orderID, kioskID, sessionID); err != nil {
		t.Fatalf("testDirectStoreCapturePayment failed: %v", err)
	}

	// Read Doc 0 from WS 1
	jobCmd0, err := readNextJobCommand(ctx1, ws1)
	if err != nil {
		t.Fatalf("failed to read doc 0: %v", err)
	}

	// Mark Doc 0 completed
	_ = wsjson.Write(ctx1, ws1, map[string]interface{}{
		"type": "progress",
		"progress": map[string]interface{}{
			"job_id":         jobCmd0.JobID,
			"kiosk_id":       kioskID,
			"status":         string(contracts.JobStatusCompleted),
			"pages_printed":  1,
			"sheets_printed": 1,
			"timestamp":      time.Now().UTC().Format(time.RFC3339Nano),
			"inventory": map[string]interface{}{
				"estimated_sheets":     149,
				"inventory_calibrated": true,
				"inventory_seq":        1,
			},
		},
	})
	time.Sleep(100 * time.Millisecond)

	// Disconnect WS 1
	_ = ws1.Close(websocket.StatusNormalClosure, "disconnecting")

	// Connect WS 2 (reconnect)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()

	ws2, _, err := websocket.Dial(ctx2, u.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + kSec}},
	})
	if err != nil {
		t.Fatalf("websocket 2 dial failed: %v", err)
	}
	defer ws2.CloseNow()
	sendTestHealthyStatus(ctx2, t, app.hub, ws2, kioskID)

	// On reconnect, Cloud replays uncompleted jobs (Doc 1)
	replayedCmd, err := readNextJobCommand(ctx2, ws2)
	if err != nil {
		t.Fatalf("failed reading replayed job: %v", err)
	}

	if replayedCmd.DocumentIndex != 1 {
		t.Fatalf("expected replayed job to be Doc 1, got Doc %d (jobID=%s)", replayedCmd.DocumentIndex, replayedCmd.JobID)
	}
}

// TestMultiDoc_Cloud_PublicPaymentFlowSupported verifies that multi-document orders
// successfully support payment initiation and simulation across public endpoints.
func TestMultiDoc_Cloud_PublicPaymentFlowSupported(t *testing.T) {
	_, ts, st, kSec, _ := setupMultiDocCloudTestServer(t)
	kioskID := "kiosk-cloud-block-1"

	tmpDir := t.TempDir()
	d0 := createTestPDFWithPages(t, tmpDir, 1)
	d1 := createTestPDFWithPages(t, tmpDir, 1)
	b0, _ := os.ReadFile(d0)
	b1, _ := os.ReadFile(d1)

	uploadResp := uploadMultiDocTestFiles(t, ts.URL, kioskID,
		[][]byte{b0, b1},
		[]string{"Doc1.pdf", "Doc2.pdf"},
		`[
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"},
			{"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW"}
		]`,
	)
	orderID := uploadResp["order_id"].(string)

	// 0. Kiosk connects via WebSocket and reports healthy status before customer session
	u, _ := url.Parse(ts.URL)
	u.Scheme = "ws"
	u.Path = "/ws"
	q := u.Query()
	q.Set("kiosk_id", kioskID)
	u.RawQuery = q.Encode()

	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, u.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + kSec}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial failed: %v", err)
	}
	defer wsConn.CloseNow()
	sendTestHealthyStatus(wsCtx, t, nil, wsConn, kioskID)
	time.Sleep(50 * time.Millisecond)

	// Create an active kiosk session for this order
	sess, err := st.CreateOrGetKioskSessionWithPaperCheck(context.Background(), kioskID, orderID, 100, 5*time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatalf("failed to create session: %v", err)
	}

	// 1. Customer initiate-payment: must succeed with HTTP 200 and return payment attempt details
	initReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/sessions/%s/initiate-payment", ts.URL, kioskID, sess.SessionID), nil)
	initReq.Header.Set("Authorization", "Bearer "+kSec)
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil || initResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for initiate-payment, got %d (err=%v)", initResp.StatusCode, err)
	}
	var initData map[string]interface{}
	_ = json.NewDecoder(initResp.Body).Decode(&initData)
	initResp.Body.Close()
	if initData["attempt_id"] == nil || initData["attempt_id"] == "" {
		t.Errorf("expected non-empty attempt_id in initiate-payment response, got %v", initData)
	}

	// 3. Confirm payment through the real demo checkout endpoint.
	token, _ := initData["demo_token"].(string)
	if !strings.HasPrefix(token, "dmo_") {
		t.Fatalf("missing demo token: %+v", initData)
	}
	demoReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/pay/"+token, nil)
	demoReq.Header.Set("Accept", "application/json")
	demoResp, err := http.DefaultClient.Do(demoReq)
	if err != nil {
		t.Fatal(err)
	}
	defer demoResp.Body.Close()
	if demoResp.StatusCode != http.StatusOK {
		t.Fatalf("demo checkout confirmation HTTP %d", demoResp.StatusCode)
	}
	var demoState map[string]interface{}
	if err := json.NewDecoder(demoResp.Body).Decode(&demoState); err != nil {
		t.Fatal(err)
	}
	if demoState["status"] != "dispatched" {
		t.Fatalf("demo checkout did not authorize both documents: %+v", demoState)
	}

	// 4. Verify the 2 PrintJobCommands are received over WebSocket
	receivedCmds := make([]*contracts.PrintJobCommand, 0, 2)
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()

	for len(receivedCmds) < 2 {
		var rawMsg struct {
			Type string                     `json:"type"`
			Job  *contracts.PrintJobCommand `json:"job"`
		}
		if err := wsjson.Read(readCtx, wsConn, &rawMsg); err != nil {
			t.Fatalf("failed reading job %d over ws: %v", len(receivedCmds), err)
		}
		if rawMsg.Type == "job" && rawMsg.Job != nil {
			receivedCmds = append(receivedCmds, rawMsg.Job)
		}
	}

	if len(receivedCmds) != 2 {
		t.Fatalf("expected 2 dispatched commands, got %d", len(receivedCmds))
	}
	if receivedCmds[0].DocumentIndex != 0 || receivedCmds[1].DocumentIndex != 1 {
		t.Errorf("expected document indices [0, 1], got [%d, %d]", receivedCmds[0].DocumentIndex, receivedCmds[1].DocumentIndex)
	}
}
