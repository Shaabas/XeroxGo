package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/pkg/contracts"
)

func TestCloudSystemAvailability_LocalCUPSAndNativeCombinations(t *testing.T) {
	app, server, st, secret := setupPaperTestServer(t)
	kioskID := "kiosk-sys-avail"
	now := time.Now().UTC()

	seedTestOrder(t, st, "ord_sys_1", kioskID, "5101", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))
	seedTestOrder(t, st, "ord_sys_2", kioskID, "5102", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))
	seedTestOrder(t, st, "ord_sys_3", kioskID, "5103", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))

	mkHealth := func(state string, nativeAdm, cupsAdm contracts.AcceptingJobsStatus) contracts.PrinterHealth {
		ts := time.Now().UTC()
		return contracts.PrinterHealth{
			Online:                 true,
			State:                  state,
			EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission:     nativeAdm,
			LocalCUPSAdmission:     cupsAdm,
			PaperTrayStatus:        "OK",
			EstimatedSheets:        100,
			ConfiguredTrayCapacity: 250,
			InventoryCalibrated:    true,
			ExecutionSafe:          true,
			TonerLevelPercent:      90,
			TonerLevelKnown:        true,
			DrumLifePercent:        95,
			DrumLifeKnown:          true,
			InputTrayLevel:         100,
			InputTrayLevelKnown:    true,
			InputTrayCapacity:      250,
			InputTrayCapacityKnown: true,
			EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(ts, contracts.DefaultTelemetryMaxAge),
			UpdatedAt:              ts,
		}
	}

	conn, cancel := connectKioskWithHealth(t, server.URL, kioskID, mkHealth("PRINTING", contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting))
	defer func() {
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	claimOrder := func(orderID string) (*http.Response, map[string]string) {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", server.URL, kioskID, orderID), nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("claim %s: %v", orderID, err)
		}
		var body map[string]string
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		return res, body
	}

	newMultipartConvertReq := func() *http.Request {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "test.txt")
		_, _ = fw.Write([]byte("hello"))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/convert?kiosk_id=%s", kioskID), &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req
	}

	// 1. PRINTING + Native ACCEPTING + Local CUPS NOT_ACCEPTING -> blocked on conversion and claim
	convRec := httptest.NewRecorder()
	app.handleCreateConversion(convRec, newMultipartConvertReq())
	if convRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for LocalCUPSAdmission=NOT_ACCEPTING, got %d: %s", convRec.Code, convRec.Body.String())
	}
	res1, body1 := claimOrder("ord_sys_1")
	if res1.StatusCode != http.StatusConflict || body1["code"] != "PRINTER_NOT_ACCEPTING" {
		t.Fatalf("expected 409 PRINTER_NOT_ACCEPTING, got %d %+v", res1.StatusCode, body1)
	}

	// 2. IDLE + Native ACCEPTING + Local CUPS UNKNOWN -> blocked with TELEMETRY_UNVERIFIED
	ctx := context.Background()
	hUnk := mkHealth("IDLE", contracts.AcceptingJobsAccepting, contracts.AcceptingJobsUnknown)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hUnk})
	time.Sleep(50 * time.Millisecond)

	res2, body2 := claimOrder("ord_sys_2")
	if res2.StatusCode != http.StatusConflict || body2["code"] != "TELEMETRY_UNVERIFIED" {
		t.Fatalf("expected 409 TELEMETRY_UNVERIFIED, got %d %+v", res2.StatusCode, body2)
	}

	// 3. PRINTING + Native NOT_ACCEPTING + Local CUPS ACCEPTING -> allowed (200 OK)
	hPrintOK := mkHealth("PRINTING", contracts.AcceptingJobsNotAccepting, contracts.AcceptingJobsAccepting)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hPrintOK})
	time.Sleep(50 * time.Millisecond)

	convRec2 := httptest.NewRecorder()
	app.handleCreateConversion(convRec2, newMultipartConvertReq())
	if convRec2.Code == http.StatusServiceUnavailable {
		t.Fatalf("did not expect 503 for PRINTING + Native NOT_ACCEPTING + Local ACCEPTING, got %d: %s", convRec2.Code, convRec2.Body.String())
	}
	res3, body3 := claimOrder("ord_sys_3")
	if res3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on claim, got %d %+v", res3.StatusCode, body3)
	}
}

func TestPaymentCapture_UnavailableTelemetry_AndDispatchPreservation(t *testing.T) {
	app, server, st, secret := setupPaperTestServer(t)
	_ = app
	ctx := context.Background()
	kioskID := "kiosk-pay-avail"
	now := time.Now().UTC()

	seedTestOrder(t, st, "ord_pay_block", kioskID, "5201", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))
	seedTestOrder(t, st, "ord_pay_ok", kioskID, "5202", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))

	mkHealth := func(cupsAdm contracts.AcceptingJobsStatus) contracts.PrinterHealth {
		ts := time.Now().UTC()
		return contracts.PrinterHealth{
			Online:                 true,
			State:                  "IDLE",
			EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
			NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
			LocalCUPSAdmission:     cupsAdm,
			PaperTrayStatus:        "OK",
			EstimatedSheets:        100,
			ConfiguredTrayCapacity: 250,
			InventoryCalibrated:    true,
			ExecutionSafe:          true,
			TonerLevelPercent:      90,
			TonerLevelKnown:        true,
			DrumLifePercent:        95,
			DrumLifeKnown:          true,
			InputTrayLevel:         100,
			InputTrayLevelKnown:    true,
			InputTrayCapacity:      250,
			InputTrayCapacityKnown: true,
			EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(ts, contracts.DefaultTelemetryMaxAge),
			UpdatedAt:              ts,
		}
	}

	conn, cancel := connectKioskWithHealth(t, server.URL, kioskID, mkHealth(contracts.AcceptingJobsAccepting))
	defer func() {
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	claimAndInitiate := func(orderID string) string {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", server.URL, kioskID, orderID), nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("claim %s failed: err=%v status=%v", orderID, err, res)
		}
		var sessResp sessionResponse
		_ = json.NewDecoder(res.Body).Decode(&sessResp)
		res.Body.Close()

		reqInit, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/sessions/%s/initiate-payment", server.URL, kioskID, sessResp.SessionID), nil)
		reqInit.Header.Set("Authorization", "Bearer "+secret)
		resInit, err := http.DefaultClient.Do(reqInit)
		if err != nil || resInit.StatusCode != http.StatusOK {
			t.Fatalf("initiate %s failed: err=%v status=%v", orderID, err, resInit)
		}
		var payResp map[string]any
		_ = json.NewDecoder(resInit.Body).Decode(&payResp)
		resInit.Body.Close()
		demoToken, _ := payResp["demo_token"].(string)
		if demoToken == "" {
			t.Fatalf("missing demo_token in %+v", payResp)
		}
		return demoToken
	}

	attBlocked := claimAndInitiate("ord_pay_block")

	// Flip LocalCUPSAdmission to NOT_ACCEPTING before payment capture
	hBad := mkHealth(contracts.AcceptingJobsNotAccepting)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hBad})
	time.Sleep(60 * time.Millisecond)

	confirmDemo := func(attemptID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/demo-pay/%s/pay", attemptID), strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		app.handleDemoPaymentSubmit(rec, req, attemptID)
		return rec
	}

	resBlocked := confirmDemo(attBlocked)
	if resBlocked.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 SERVICE_UNAVAILABLE when capturing payment on unavailable kiosk, got %d: %s", resBlocked.Code, resBlocked.Body.String())
	}
	ordBlocked, _ := st.GetOrder(ctx, "ord_pay_block")
	if ordBlocked.Status == contracts.JobStatusDispatched || ordBlocked.Status == contracts.JobStatusPaidWaiting {
		t.Fatalf("unavailable checkout must not capture payment; status=%s", ordBlocked.Status)
	}

	// Restore ACCEPTING, claim & capture ord_pay_ok, then flip to NOT_ACCEPTING and verify dispatch intent is NOT canceled
	hOK := mkHealth(contracts.AcceptingJobsAccepting)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hOK})
	time.Sleep(60 * time.Millisecond)

	attOK := claimAndInitiate("ord_pay_ok")
	resOK := confirmDemo(attOK)
	if resOK.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for healthy payment confirm, got %d: %s", resOK.Code, resOK.Body.String())
	}

	// Flip to NOT_ACCEPTING after payment capture -> authorized paid dispatch intent must remain intact (not CANCELED)
	hBad2 := mkHealth(contracts.AcceptingJobsNotAccepting)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hBad2})
	time.Sleep(80 * time.Millisecond)

	intents, err := st.GetDispatchIntentsByOrder(ctx, "ord_pay_ok")
	if err != nil {
		t.Fatalf("GetDispatchIntentsByOrder: %v", err)
	}
	if len(intents) == 0 {
		t.Fatal("expected dispatch intent for ord_pay_ok to remain non-CANCELED after admission rejection")
	}
	for _, di := range intents {
		if di.Status == "CANCELED" {
			t.Fatalf("admission rejection must not cancel authorized paid dispatch intent: %+v", di)
		}
	}

	// Replaying confirm for the already-paid attempt must remain idempotent (200 OK)
	resReplay := confirmDemo(attOK)
	if resReplay.Code != http.StatusOK {
		t.Fatalf("expected idempotent 200 OK on already-paid attempt replay, got %d: %s", resReplay.Code, resReplay.Body.String())
	}
}

func TestPaymentConfirmation_StockCommitmentAfterQR_AndFailure(t *testing.T) {
	app, server, st, secret := setupPaperTestServer(t)
	ctx := context.Background()
	kioskID := "kiosk-pay-commit"
	now := time.Now().UTC()

	seedTestOrder(t, st, "ord_commit_main", kioskID, "5301", 10, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))

	hOK := contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        15,
		ConfiguredTrayCapacity: 250,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
		TonerLevelPercent:      90,
		TonerLevelKnown:        true,
		DrumLifePercent:        95,
		DrumLifeKnown:          true,
		InputTrayLevel:         15,
		InputTrayLevelKnown:    true,
		InputTrayCapacity:      250,
		InputTrayCapacityKnown: true,
		EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, contracts.DefaultTelemetryMaxAge),
		UpdatedAt:              now,
	}
	conn, cancel := connectKioskWithHealth(t, server.URL, kioskID, hOK)
	defer func() {
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	claimOrder := func(orderID string) string {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", server.URL, kioskID, orderID), nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("claim %s failed: err=%v", orderID, err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			var errBody map[string]any
			_ = json.NewDecoder(res.Body).Decode(&errBody)
			t.Fatalf("claim %s failed: status=%d body=%+v", orderID, res.StatusCode, errBody)
		}
		var sessResp sessionResponse
		_ = json.NewDecoder(res.Body).Decode(&sessResp)
		return sessResp.SessionID
	}

	sessMain := claimOrder("ord_commit_main")
	reqInit, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/sessions/%s/initiate-payment", server.URL, kioskID, sessMain), nil)
	reqInit.Header.Set("Authorization", "Bearer "+secret)
	resInit, err := http.DefaultClient.Do(reqInit)
	if err != nil || resInit.StatusCode != http.StatusOK {
		t.Fatalf("initiate ord_commit_main failed: err=%v status=%v", err, resInit)
	}
	var payResp map[string]any
	_ = json.NewDecoder(resInit.Body).Decode(&payResp)
	resInit.Body.Close()
	demoToken, _ := payResp["demo_token"].(string)

	// Another order reserves 5 of 15 sheets (15 - 10 = 5 >= 5, so its claim succeeds),
	// and tray inventory then recalibrates to 14 sheets -> leaving 14 - 5 = 9 < 10 for ord_commit_main.
	seedTestOrder(t, st, "ord_commit_other", kioskID, "5302", 5, contracts.JobStatusPendingPayment, 1000, now.Add(15*time.Minute))
	_ = claimOrder("ord_commit_other")

	hRecal := hOK
	hRecal.EstimatedSheets = 14
	hRecal.InputTrayLevel = 14
	hRecal.InventorySeq = 2
	hRecal.UpdatedAt = time.Now().UTC()
	hRecal.EvidenceFreshness = contracts.BuildUniformEvidenceFreshness(hRecal.UpdatedAt, contracts.DefaultTelemetryMaxAge)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hRecal})
	time.Sleep(50 * time.Millisecond)

	confirmDemo := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/demo-pay/%s/pay", token), strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		app.handleDemoPaymentSubmit(rec, req, token)
		return rec
	}

	// 1. Insufficient effective stock after QR creation -> 409 INSUFFICIENT_PAPER
	recInsuff := confirmDemo(demoToken)
	if recInsuff.Code != http.StatusConflict {
		t.Fatalf("expected 409 INSUFFICIENT_PAPER after competing reservation, got %d: %s", recInsuff.Code, recInsuff.Body.String())
	}

	// Mark competing order completed so its 5-sheet commitment is freed
	if err := st.UpdateOrderStatus(ctx, "ord_commit_other", contracts.JobStatusCompleted); err != nil {
		t.Fatalf("complete ord_commit_other: %v", err)
	}

	// 2. Commitment query failure -> fails closed with 500 DATABASE_ERROR
	st.FaultInjectCommitmentQuery = errors.New("simulated commitment query failure")
	recDBErr := confirmDemo(demoToken)
	st.FaultInjectCommitmentQuery = nil
	if recDBErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 DATABASE_ERROR on commitment query failure, got %d: %s", recDBErr.Code, recDBErr.Body.String())
	}

	// 3. With fault cleared and stock sufficient -> 200 OK
	recOK := confirmDemo(demoToken)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 OK once stock sufficient and fault cleared, got %d: %s", recOK.Code, recOK.Body.String())
	}

	// 4. Subsequent unavailability must not break idempotent replay of already captured payment
	hEmpty := hOK
	hEmpty.EstimatedSheets = 0
	hEmpty.PaperTrayStatus = "EMPTY"
	hEmpty.UpdatedAt = time.Now().UTC()
	hEmpty.EvidenceFreshness = contracts.BuildUniformEvidenceFreshness(hEmpty.UpdatedAt, contracts.DefaultTelemetryMaxAge)
	_ = wsjson.Write(ctx, conn, wireMsg{Type: "health", Health: &hEmpty})
	time.Sleep(50 * time.Millisecond)

	recReplay := confirmDemo(demoToken)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("expected idempotent 200 OK replay for already-captured payment despite subsequent empty tray, got %d: %s", recReplay.Code, recReplay.Body.String())
	}
}
