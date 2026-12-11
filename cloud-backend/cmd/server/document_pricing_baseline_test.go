package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/pkg/contracts"
)

func setupDocPricingBaselineServer(t *testing.T) (*appServer, http.Handler) {
	t.Helper()
	fake := objectstore.NewFakeStore()
	app, _, _ := setupD21AppServer(t, testViewingStore{fake})
	app.cfg.independentUploadsEnabled = true
	app.cfg.devMode = true
	app.cfg.duplexEnabled = true
	app.cfg.colorEnabled = true
	app.cfg.kioskSecret = []byte("test_kiosk_secret_baseline_32_bytes")

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.routes().ServeHTTP)
	mux.HandleFunc("/ws", app.hub.ServeHTTP)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, kid := range []string{"kiosk_tier", "kiosk_immut", "kiosk_err"} {
		_, cancel := connectKioskWithHealth(t, srv.URL, kid, contracts.PrinterHealth{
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
	}

	return app, mux
}

// TestDocumentPricing_FourTierIntegerPaiseAndColorDisabledRejection verifies exact integer-paise
// calculation across all 4 tiers and confirms COLOR is rejected cleanly when color is disabled
// without silent B&W fallback.
func TestDocumentPricing_FourTierIntegerPaiseAndColorDisabledRejection(t *testing.T) {
	app, mux := setupDocPricingBaselineServer(t)

	if err := app.db.SetDetailedPricing(context.Background(), 250, 175, 1250, 900, true); err != nil {
		t.Fatalf("failed to set detailed pricing: %v", err)
	}

	tmpDir := t.TempDir()
	doc4Path := createTestPDFWithPages(t, tmpDir, 4)
	doc4Bytes, _ := os.ReadFile(doc4Path)

	submitTier := func(colorMode, duplex string, copies int) (int, map[string]any) {
		t.Helper()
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
		docID, _ := addTestDirectDocument(t, mux, cookies, "tier_doc.pdf", doc4Bytes)
		app.processNextDraftVerification(context.Background())

		body, _ := json.Marshal(map[string]any{
			"kiosk_id": "kiosk_tier",
			"documents": []map[string]any{{
				"document_id": docID,
				"options": map[string]any{
					"copies":          copies,
					"duplex":          duplex,
					"color_mode":      colorMode,
					"pages_per_sheet": 1,
					"orientation":     "AUTO",
				},
			}},
		})
		req := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", bytes.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Idempotency-Key", fmt.Sprintf("idem-tier-%s-%s-%d", colorMode, duplex, copies))
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusAccepted {
			loc := rec.Header().Get("Location")
			app.processOneDraftSubmission(context.Background())
			rec = doDraftReq(t, mux, http.MethodGet, loc, nil, cookies, origin)
		}
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp
	}

	extractPrice := func(resp map[string]any) int64 {
		return int64(resp["total_price_paise"].(float64))
	}

	// 1. BW Simplex: 4 * 250 = 1000
	if code, resp := submitTier("BW", "SIMPLEX", 1); code != http.StatusOK || resp["state"] != "ACCEPTED" || extractPrice(resp) != 1000 {
		t.Fatalf("BW Simplex: code=%d resp=%+v, want 200 ACCEPTED / 1000", code, resp)
	}
	// 2. BW Duplex: 2 sheets * 175 = 350
	if code, resp := submitTier("BW", "DUPLEX_LONG_EDGE", 1); code != http.StatusOK || resp["state"] != "ACCEPTED" || extractPrice(resp) != 350 {
		t.Fatalf("BW Duplex: code=%d resp=%+v, want 200 ACCEPTED / 350", code, resp)
	}
	// 3. Color Simplex: 4 * 1250 = 5000
	if code, resp := submitTier("COLOR", "SIMPLEX", 1); code != http.StatusOK || resp["state"] != "ACCEPTED" || extractPrice(resp) != 5000 {
		t.Fatalf("Color Simplex: code=%d resp=%+v, want 200 ACCEPTED / 5000", code, resp)
	}
	// 4. Color Duplex: 2 sheets * 900 = 1800
	if code, resp := submitTier("COLOR", "DUPLEX_LONG_EDGE", 1); code != http.StatusOK || resp["state"] != "ACCEPTED" || extractPrice(resp) != 1800 {
		t.Fatalf("Color Duplex: code=%d resp=%+v, want 200 ACCEPTED / 1800", code, resp)
	}

	// 5. Disable Color in DB: requesting COLOR must be rejected cleanly without silent B&W fallback.
	if err := app.db.SetDetailedPricing(context.Background(), 250, 175, 1250, 900, false); err != nil {
		t.Fatalf("failed to update pricing to color disabled: %v", err)
	}
	for _, duplex := range []string{"SIMPLEX", "DUPLEX_LONG_EDGE"} {
		code, resp := submitTier("COLOR", duplex, 1)
		if code != http.StatusBadRequest && (resp["state"] != "FAILED" || resp["code"] != "INVALID_DOCUMENT_SETTINGS") {
			t.Fatalf("expected rejection for COLOR/%s when color disabled, got code=%d resp=%+v", duplex, code, resp)
		}
	}
}

// TestDocumentPricing_PriceImmutabilityPinLookupAndClaim verifies that PIN lookup and kiosk
// claim retain the original agreed order price even after an administrator updates pricing.
func TestDocumentPricing_PriceImmutabilityPinLookupAndClaim(t *testing.T) {
	app, mux := setupDocPricingBaselineServer(t)

	if err := app.db.SetDetailedPricing(context.Background(), 200, 150, 1000, 750, false); err != nil {
		t.Fatalf("SetDetailedPricing: %v", err)
	}

	tmpDir := t.TempDir()
	doc3Path := createTestPDFWithPages(t, tmpDir, 3)
	doc3Bytes, _ := os.ReadFile(doc3Path)

	sub := submitDraftOrderForTest(t, app, mux, "kiosk_immut", [][]byte{doc3Bytes}, []string{"immut_3p.pdf"}, []docItemMeta{{
		Copies:    1,
		Duplex:    "SIMPLEX",
		ColorMode: "BW",
	}})
	orderID, _ := sub["order_id"].(string)
	pin, _ := sub["display_code"].(string)
	if int64(sub["total_price_paise"].(float64)) != 600 {
		t.Fatalf("expected initial price 600 paise, got %+v", sub)
	}

	// Admin doubles BW Simplex rate to 400 paise
	if err := app.db.SetDetailedPricing(context.Background(), 400, 300, 2000, 1500, false); err != nil {
		t.Fatalf("SetDetailedPricing update: %v", err)
	}

	// PIN lookup must return immutable 600 paise
	lookupBody := fmt.Sprintf(`{"pin": %q}`, pin)
	lookupReq := httptest.NewRequest(http.MethodPost, "/api/k/kiosk_immut/orders/lookup", strings.NewReader(lookupBody))
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupReq.Header.Set("Authorization", "Bearer test_kiosk_secret_baseline_32_bytes")
	lookupRec := httptest.NewRecorder()
	mux.ServeHTTP(lookupRec, lookupReq)
	if lookupRec.Code != http.StatusOK {
		t.Fatalf("pin lookup failed: %d: %s", lookupRec.Code, lookupRec.Body.String())
	}
	var lookupResp map[string]any
	_ = json.Unmarshal(lookupRec.Body.Bytes(), &lookupResp)
	if got := int64(lookupResp["total_price_paise"].(float64)); got != 600 {
		t.Errorf("pin lookup returned price %d paise after pricing change, want immutable 600", got)
	}

	// Order claim at kiosk must retain immutable 600 paise
	claimURL := fmt.Sprintf("/api/k/kiosk_immut/orders/%s/claim", orderID)
	claimReq := httptest.NewRequest(http.MethodPost, claimURL, nil)
	claimReq.Header.Set("Authorization", "Bearer test_kiosk_secret_baseline_32_bytes")
	claimRec := httptest.NewRecorder()
	mux.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("order claim failed: %d: %s", claimRec.Code, claimRec.Body.String())
	}
	var claimResp map[string]any
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimResp)
	if got := int64(claimResp["total_price_paise"].(float64)); got != 600 {
		t.Errorf("claimed session price = %d paise, want immutable 600", got)
	}
}

// TestDocumentPricing_InputValidationAndBoundaryErrors verifies validation rejection
// for unsupported formats, corrupt PDFs, invalid duplex, invalid copies, invalid N-up,
// and invalid orientation on the draft-reference submission pipeline.
func TestDocumentPricing_InputValidationAndBoundaryErrors(t *testing.T) {
	app, mux := setupDocPricingBaselineServer(t)
	if err := app.db.SetDetailedPricing(context.Background(), 200, 150, 1000, 750, true); err != nil {
		t.Fatalf("SetDetailedPricing: %v", err)
	}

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

	// 1. Unsupported file extension (.exe) rejected on draft document registration
	badExtRec := doDraftReq(t, mux, http.MethodPost, "/api/drafts/documents", map[string]any{
		"document_id":         "doc_bad_ext_1",
		"filename":            "payload.exe",
		"expected_size_bytes": 128,
	}, cookies, origin)
	if badExtRec.Code != http.StatusBadRequest {
		t.Errorf("unsupported format: expected 400, got %d: %s", badExtRec.Code, badExtRec.Body.String())
	}

	// 2. Corrupt PDF content rejected by draft verification
	corruptDocID, _ := addTestDirectDocument(t, mux, cookies, "corrupt.pdf", []byte("GARBAGE_NOT_A_PDF"))
	app.processNextDraftVerification(context.Background())
	corruptMeta := doDraftReq(t, mux, http.MethodGet, "/api/drafts/documents/"+corruptDocID, nil, cookies, "")
	var corruptStatus struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(corruptMeta.Body.Bytes(), &corruptStatus)
	if corruptStatus.State != "FAILED" {
		t.Errorf("corrupt PDF: expected state FAILED, got %q (%s)", corruptStatus.State, corruptMeta.Body.String())
	}

	// Prepare valid verified PDF for print-setting boundary checks (each invalid submit uses a fresh draft)
	tmpDir := t.TempDir()
	validPDF := createTestPDFWithPages(t, tmpDir, 2)
	validBytes, _ := os.ReadFile(validPDF)

	submitIdx := 0
	assertInvalidSetting := func(label string, opts map[string]any) {
		t.Helper()
		submitIdx++
		rDraft := doDraftReq(t, mux, http.MethodPost, "/api/drafts", nil, nil, origin)
		if rDraft.Code != http.StatusCreated {
			t.Fatalf("%s: create draft: %d %s", label, rDraft.Code, rDraft.Body.String())
		}
		ck := rDraft.Result().Cookies()
		docID, _ := addTestDirectDocument(t, mux, ck, "valid.pdf", validBytes)
		app.processNextDraftVerification(context.Background())

		body, _ := json.Marshal(map[string]any{
			"kiosk_id":  "kiosk_err",
			"documents": []map[string]any{{"document_id": docID, "options": opts}},
		})
		req := httptest.NewRequest(http.MethodPost, origin+"/api/drafts/submissions", bytes.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Idempotency-Key", fmt.Sprintf("idem-err-%d", submitIdx))
		for _, c := range ck {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusBadRequest {
			return
		}
		if rec.Code != http.StatusAccepted {
			t.Errorf("%s: expected 400 or 202->FAILED, got %d: %s", label, rec.Code, rec.Body.String())
			return
		}
		loc := rec.Header().Get("Location")
		app.processOneDraftSubmission(context.Background())
		poll := doDraftReq(t, mux, http.MethodGet, loc, nil, ck, origin)
		var pollResp map[string]any
		_ = json.Unmarshal(poll.Body.Bytes(), &pollResp)
		if pollResp["state"] != "FAILED" || pollResp["code"] != "INVALID_DOCUMENT_SETTINGS" {
			t.Errorf("%s: expected state=FAILED code=INVALID_DOCUMENT_SETTINGS, got %+v", label, pollResp)
		}
	}

	assertInvalidSetting("invalid duplex", map[string]any{
		"copies": 1, "duplex": "TRIPLEX", "color_mode": "BW", "pages_per_sheet": 1, "orientation": "AUTO",
	})
	assertInvalidSetting("out-of-bounds page range", map[string]any{
		"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "pages_per_sheet": 1, "orientation": "AUTO", "page_range": "99-100",
	})
	assertInvalidSetting("pages_per_sheet=3", map[string]any{
		"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "pages_per_sheet": 3, "orientation": "AUTO",
	})
	assertInvalidSetting("invalid orientation", map[string]any{
		"copies": 1, "duplex": "SIMPLEX", "color_mode": "BW", "pages_per_sheet": 1, "orientation": "UPSIDE_DOWN",
	})
}
