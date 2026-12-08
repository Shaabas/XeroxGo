package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

// TestPackageC2_E2E_RealDaemon_MaintenanceCalibrationReleaseAndMultiDocPrint exercises
// the real cloud server + real kiosk-daemon subprocess + mock printer across:
// healthy telemetry -> StartMaintenance -> admission/order block -> session-bound refill ->
// coordinated two-phase EndMaintenance/Release -> multi-document upload/claim/capture/print ->
// terminal durable outcomes and no duplicate output.
func TestPackageC2_E2E_RealDaemon_MaintenanceCalibrationReleaseAndMultiDocPrint(t *testing.T) {
	binPath := getE2EKioskDaemonBinary(t)
	app, ts, st, kSec, _ := setupMultiDocCloudTestServer(t)
	ctx := context.Background()

	kioskID := "kiosk-c2-e2e-1"
	if _, err := st.CreateKiosk(ctx, kioskID, "C2 E2E Kiosk", "Lobby", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	kioskTmpDir := t.TempDir()
	stateDB := filepath.Join(kioskTmpDir, "kiosk_state.db")
	downloadDir := filepath.Join(kioskTmpDir, "jobs")
	previewPNG := filepath.Join(kioskTmpDir, "preview.png")

	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws"
	daemonCtx, daemonCancel := context.WithTimeout(ctx, 40*time.Second)
	defer daemonCancel()

	cmd := exec.CommandContext(daemonCtx, binPath,
		"--mock-printer",
		"--cloud-url="+wsURL,
		"--kiosk-id="+kioskID,
		"--kiosk-secret="+kSec,
		"--state-db="+stateDB,
		"--download-dir="+downloadDir,
		"--preview-png="+previewPNG,
		"--simulated-stock=100",
		"--enable-keypad=false",
		"--enable-sound=false",
		"--completed-timeout=100ms",
		"--allow-color=true",
		"--allow-duplex=true",
	)
	var daemonLogs syncBuffer
	cmd.Stdout = &daemonLogs
	cmd.Stderr = &daemonLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kiosk-daemon: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
	}()

	// 1. Wait for healthy kiosk telemetry.
	waitDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(waitDeadline) {
		if _, _, _, dec := app.hub.EvaluateKioskAvailability(kioskID); dec.Available {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, _, _, dec := app.hub.EvaluateKioskAvailability(kioskID); !dec.Available {
		t.Fatalf("kiosk never became available; logs:\n%s", daemonLogs.String())
	}

	// 2. Start maintenance via real Cloud <-> Pi WebSocket protocol.
	opCtx, opCancel := context.WithTimeout(ctx, 5*time.Second)
	mActive, err := app.hub.StartMaintenance(opCtx, kioskID, "att-e2e")
	opCancel()
	if err != nil {
		t.Fatalf("StartMaintenance: %v\nlogs:\n%s", err, daemonLogs.String())
	}
	if mActive.State != contracts.MaintenanceActive || mActive.SessionID == "" {
		t.Fatalf("expected ACTIVE maintenance, got %+v", mActive)
	}

	// 3. Confirm durable admission & customer availability blocking during maintenance.
	availRes, err := http.Get(fmt.Sprintf("%s/api/k/%s/availability", ts.URL, kioskID))
	if err != nil {
		t.Fatalf("GET availability: %v", err)
	}
	var availBody struct {
		Available bool   `json:"available"`
		Code      string `json:"code"`
	}
	_ = json.NewDecoder(availRes.Body).Decode(&availBody)
	_ = availRes.Body.Close()
	if availRes.StatusCode != http.StatusOK || availBody.Available || availBody.Code != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected 200 available=false code=MAINTENANCE_ACTIVE during maintenance, got %d %+v", availRes.StatusCode, availBody)
	}
	if err := createTestOrderWithArtifacts(ctx, st, store.Order{
		OrderID: "ord-c2-blocked",
		Command: contracts.PrintJobCommand{
			JobID: "job-c2-blocked", OrderID: "ord-c2-blocked", KioskID: kioskID, DisplayCode: "1111",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); !errors.Is(err, store.ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on CreateOrder during maintenance, got %v", err)
	}

	// Unbound refill must be rejected during active maintenance.
	if err := app.hub.SendRefill(ctx, kioskID, 75); err == nil {
		t.Fatal("expected unbound SendRefill rejected during active maintenance")
	}

	// 4. Perform exact session-bound calibration (75 sheets).
	calCtx, calCancel := context.WithTimeout(ctx, 5*time.Second)
	err = app.hub.SendRefillForMaintenance(calCtx, kioskID, 75, mActive.SessionID)
	calCancel()
	if err != nil {
		t.Fatalf("SendRefillForMaintenance: %v\nlogs:\n%s", err, daemonLogs.String())
	}

	// 5. Complete coordinated two-phase release (ENDING -> RELEASE_PENDING -> NONE).
	endCtx, endCancel := context.WithTimeout(ctx, 5*time.Second)
	mDone, err := app.hub.EndMaintenance(endCtx, kioskID, mActive.SessionID)
	endCancel()
	if err != nil {
		t.Fatalf("EndMaintenance: %v\nlogs:\n%s", err, daemonLogs.String())
	}
	if mDone.State != contracts.MaintenanceNone {
		t.Fatalf("expected NONE after coordinated release, got %+v", mDone)
	}

	// Wait for availability restored with 75 sheets.
	availDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(availDeadline) {
		if _, _, _, dec := app.hub.EvaluateKioskAvailability(kioskID); dec.Available && dec.EffectiveStock == 75 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, _, _, dec := app.hub.EvaluateKioskAvailability(kioskID); !dec.Available || dec.EffectiveStock != 75 {
		t.Fatalf("expected kiosk available with 75 sheets after release, got %+v", dec)
	}

	// 6. Upload, claim, capture, and print a 2-document order on the real daemon.
	docTmpDir := t.TempDir()
	b0 := createTestPDFBytes(t, docTmpDir, 2)
	b1 := createTestPDFBytes(t, docTmpDir, 3)
	uploadResp := uploadMultiDocTestFiles(t, ts.URL, kioskID,
		[][]byte{b0, b1},
		[]string{"DocA.pdf", "DocB.pdf"},
		`[{"copies":1,"duplex":"SIMPLEX","color_mode":"BW"},{"copies":1,"duplex":"SIMPLEX","color_mode":"BW"}]`,
	)
	orderID := uploadResp["order_id"].(string)
	displayPIN := uploadResp["display_code"].(string)

	lookupReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/lookup", ts.URL, kioskID),
		strings.NewReader(fmt.Sprintf(`{"pin":%q}`, displayPIN)))
	lookupReq.Header.Set("Authorization", "Bearer "+kSec)
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupResp, err := http.DefaultClient.Do(lookupReq)
	if err != nil || lookupResp.StatusCode != http.StatusOK {
		t.Fatalf("PIN lookup failed: err=%v resp=%v", err, lookupResp)
	}
	_ = lookupResp.Body.Close()

	claimReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/k/%s/orders/%s/claim", ts.URL, kioskID, orderID), nil)
	claimReq.Header.Set("Authorization", "Bearer "+kSec)
	claimResp, err := http.DefaultClient.Do(claimReq)
	if err != nil || claimResp.StatusCode != http.StatusOK {
		t.Fatalf("order claim failed: err=%v resp=%v", err, claimResp)
	}
	var claimData map[string]interface{}
	_ = json.NewDecoder(claimResp.Body).Decode(&claimData)
	_ = claimResp.Body.Close()
	sessionID := claimData["session_id"].(string)

	capRes, err := testDirectStoreCapturePayment(ctx, app, orderID, kioskID, sessionID)
	if err != nil || !capRes.DispatchEligible {
		t.Fatalf("capture failed: res=%+v err=%v", capRes, err)
	}

	// Wait for COMPLETED order in cloud.
	compDeadline := time.Now().Add(20 * time.Second)
	var finalOrd *store.Order
	for time.Now().Before(compDeadline) {
		ord, gErr := st.GetOrder(ctx, orderID)
		if gErr == nil && ord != nil && ord.Status == contracts.JobStatusCompleted {
			finalOrd = ord
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalOrd == nil {
		t.Fatalf("order %s did not reach COMPLETED; logs:\n%s", orderID, daemonLogs.String())
	}

	cloudDocs, err := st.GetOrderDocuments(ctx, orderID)
	if err != nil || len(cloudDocs) != 2 {
		t.Fatalf("expected 2 cloud docs, got %d err=%v", len(cloudDocs), err)
	}
	for i, d := range cloudDocs {
		if d.Status != contracts.JobStatusCompleted {
			t.Fatalf("cloud doc %d status=%s, want COMPLETED", i, d.Status)
		}
	}

	// Stop daemon cleanly and verify kiosk SQLite durable state & no duplicate output.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()

	kioskDB, err := sql.Open("sqlite", stateDB)
	if err != nil {
		t.Fatalf("sql.Open(kioskDB): %v", err)
	}
	defer kioskDB.Close()

	var completedCount, totalPrintedSheets int
	if err := kioskDB.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(SUM(sheets_printed), 0) FROM jobs WHERE status = 'COMPLETED';`).Scan(&completedCount, &totalPrintedSheets); err != nil {
		t.Fatalf("query kiosk jobs: %v", err)
	}
	if completedCount != 2 || totalPrintedSheets != 5 {
		t.Fatalf("expected 2 COMPLETED jobs and 5 sheets_printed in kiosk SQLite, got count=%d sheets=%d", completedCount, totalPrintedSheets)
	}
	var estSheets int
	var mState, lastSess string
	if err := kioskDB.QueryRowContext(ctx, `SELECT estimated_sheets, maintenance_state, last_completed_maintenance_session FROM printer_state WHERE id = 1;`).Scan(&estSheets, &mState, &lastSess); err != nil {
		t.Fatalf("query printer_state: %v", err)
	}
	if estSheets != 70 || mState != contracts.MaintenanceNone || lastSess != mActive.SessionID {
		t.Fatalf("unexpected printer_state after print: sheets=%d state=%s lastSess=%s", estSheets, mState, lastSess)
	}
	if printedCount := strings.Count(daemonLogs.String(), "successfully printed"); printedCount != 2 {
		t.Fatalf("expected exactly 2 physical print completions in daemon logs, got %d", printedCount)
	}
}

func createTestPDFBytes(t *testing.T, dir string, pages int) []byte {
	t.Helper()
	p := createTestPDFWithPages(t, dir, pages)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read test pdf: %v", err)
	}
	return b
}
