package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func TestHub_ProgressAckOnlyAfterDurableCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "hub6b.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	orderID := "ord-ws-6b"
	jobID := "job-ws-6b"
	kioskID := "kiosk-ws-6b"
	cmd := contracts.PrintJobCommand{
		JobID:          jobID,
		OrderID:        orderID,
		DocumentIndex:  0,
		TotalDocuments: 1,
		KioskID:        kioskID,
		DisplayCode:    "4321",
		DownloadURL:    "http://localhost/doc.pdf",
		SHA256Checksum: "deadbeef",
		TotalPages:     2,
		TotalSheets:    2,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
	}
	if err := st.CreateOrder(ctx, store.Order{
		OrderID:      orderID,
		Command:      cmd,
		Status:       contracts.JobStatusDispatched,
		PricePaise:   500,
		TotalPages:   2,
		TotalSheets:  2,
		PINExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}

	hub := NewHub(st)
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?kiosk_id=" + kioskID
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// Send rejected progress (missing/unknown job) with OutcomeVersion -> must NOT receive progress_ack
	badEvt := contracts.JobProgressEvent{
		JobID:     "nonexistent-job",
		KioskID:   kioskID,
		Status:    contracts.JobStatusFailedRefundable,
		Inventory: &contracts.InventorySnapshot{EstimatedSheets: 50, InventoryCalibrated: true, InventorySeq: 1},
		Timestamp: time.Now().UTC(),
	}
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "progress", Progress: &badEvt, OutcomeVersion: 7}); err != nil {
		t.Fatalf("Write bad progress: %v", err)
	}

	// Send valid progress with OutcomeVersion -> must receive progress_ack with OutcomeVersion == 3
	goodEvt := contracts.JobProgressEvent{
		JobID:         jobID,
		KioskID:       kioskID,
		Status:        contracts.JobStatusFailedRefundable,
		PagesPrinted:  0,
		SheetsPrinted: 0,
		ErrorReason:   "download failed",
		Inventory:     &contracts.InventorySnapshot{EstimatedSheets: 50, InventoryCalibrated: true, InventorySeq: 1},
		Timestamp:     time.Now().UTC(),
	}
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "progress", Progress: &goodEvt, OutcomeVersion: 3}); err != nil {
		t.Fatalf("Write good progress: %v", err)
	}

	var ack wireMessage
	for {
		var raw json.RawMessage
		if err := wsjson.Read(ctx, conn, &raw); err != nil {
			t.Fatalf("Read: %v", err)
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if ack.Type == "progress_ack" {
			break
		}
	}

	if !ack.OK || ack.OutcomeVersion != 3 || ack.Progress == nil || ack.Progress.JobID != jobID {
		t.Fatalf("unexpected progress_ack: %+v", ack)
	}
}

func TestHub_ObsoleteSessionAndCrossKioskAckRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.Open(filepath.Join(t.TempDir(), "hub6b_obs.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	orderID := "ord-ws-obs"
	jobID := "job-ws-obs"
	kioskID := "kiosk-ws-obs"
	now := time.Now().UTC()
	if err := createWSOrderWithArtifacts(ctx, st, store.Order{
		OrderID: orderID,
		Command: contracts.PrintJobCommand{
			JobID: jobID, OrderID: orderID, DocumentIndex: 0, TotalDocuments: 1,
			KioskID: kioskID, DisplayCode: "9999", DownloadURL: "http://localhost/doc.pdf",
			SHA256Checksum: "deadbeef", TotalPages: 2, TotalSheets: 2, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Documents: []store.OrderDocument{{
			JobID: jobID, OrderID: orderID, DocumentIndex: 0,
			OriginalFilename: "doc.pdf", DownloadURL: "http://localhost/doc.pdf", SHA256Checksum: "deadbeef",
			Duplex: contracts.DuplexSimplex, ColorMode: "BW",
			TotalPages: 2, TotalSheets: 2, Copies: 1, PricePaise: 500,
		}},
		Status: contracts.JobStatusPendingPayment, PricePaise: 500, TotalPages: 2, TotalSheets: 2,
		PINExpiresAt: now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("createWSOrderWithArtifacts: %v", err)
	}
	sess, err := st.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, orderID, 50, 2*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSessionWithPaperCheck: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		OrderID:     orderID,
		PaymentID:   "pay_" + orderID,
		KioskID:     kioskID,
		SessionID:   sess.SessionID,
		Provider:    "DEMO",
		Status:      "captured",
		AmountPaise: 500,
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}
	// Mark intent SENT so it is genuinely acknowledgeable (and matches live dispatch state)
	if err := st.AuthorizeAndMarkDispatchSent(ctx, orderID, jobID, kioskID, true, func() error { return nil }); err != nil {
		t.Fatalf("AuthorizeAndMarkDispatchSent: %v", err)
	}
	initIntents, err := st.GetDispatchIntentsByOrder(ctx, orderID)
	if err != nil || len(initIntents) != 1 || initIntents[0].Status != "SENT" || initIntents[0].AcknowledgedAtNS != 0 {
		t.Fatalf("expected seeded SENT unacknowledged dispatch intent, got %+v (err=%v)", initIntents, err)
	}

	hub := NewHub(st)
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL1 := "ws" + strings.TrimPrefix(srv.URL, "http") + "?kiosk_id=" + kioskID
	conn1, _, err := websocket.Dial(ctx, wsURL1, nil)
	if err != nil {
		t.Fatalf("Dial 1: %v", err)
	}
	defer conn1.Close(websocket.StatusNormalClosure, "done")

	// Explicitly verify original session registration and capture its server-side identity
	deadline := time.Now().Add(3 * time.Second)
	var origSess *kioskSession
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		origSess = hub.sessions[kioskID]
		hub.mu.RUnlock()
		if origSess != nil && hub.IsConnected(kioskID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if origSess == nil || !hub.IsConnected(kioskID) || !hub.isActiveSession(kioskID, origSess) {
		t.Fatalf("original session failed to register cleanly on hub (origSess=%v, connected=%v)", origSess != nil, hub.IsConnected(kioskID))
	}

	// Buffer a known application frame on conn1 before session replacement.
	const bufferedType = "ui_test_buffered_frame"
	origSess.sendMu.Lock()
	writeErr := wsjson.Write(ctx, origSess.conn, wireMessage{Type: bufferedType})
	origSess.sendMu.Unlock()
	if writeErr != nil {
		t.Fatalf("buffer frame on origSess: %v", writeErr)
	}

	conn2, _, err := websocket.Dial(ctx, wsURL1, nil)
	if err != nil {
		t.Fatalf("Dial 2: %v", err)
	}
	defer conn2.Close(websocket.StatusNormalClosure, "done")

	// Wait for replacement under hub synchronization
	deadline = time.Now().Add(3 * time.Second)
	var newSess *kioskSession
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		cur := hub.sessions[kioskID]
		hub.mu.RUnlock()
		if cur != nil && cur != origSess {
			newSess = cur
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if newSess == nil {
		t.Fatal("replacement session did not supersede original session on hub")
	}
	if !origSess.inactive.Load() {
		t.Fatal("expected original session inactive flag to be true after replacement")
	}
	if hub.isActiveSession(kioskID, origSess) {
		t.Fatal("expected active-session guard to reject superseded original session")
	}
	if !hub.isActiveSession(kioskID, newSess) {
		t.Fatal("expected active-session guard to accept replacement session")
	}

	// Drain any pending application messages on conn1 within a bounded context, then verify
	// the terminal supersession close reason (PolicyViolation: "replaced by new connection").
	readCtx, readCancel := context.WithTimeout(ctx, 3*time.Second)
	defer readCancel()
	consumedBufferedFrame := false
	var readErr error
	for {
		var msg wireMessage
		err := wsjson.Read(readCtx, conn1, &msg)
		if err != nil {
			readErr = err
			break
		}
		if msg.Type == bufferedType {
			consumedBufferedFrame = true
		}
	}
	if !consumedBufferedFrame {
		t.Fatalf("expected buffered frame %q to be consumed on conn1 before close (readErr=%v)", bufferedType, readErr)
	}
	if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
		t.Fatalf("expected supersession close on conn1 before context end, got %v", readErr)
	}
	if readErr == nil || websocket.CloseStatus(readErr) != websocket.StatusPolicyViolation || !strings.Contains(readErr.Error(), "replaced by new connection") {
		t.Fatalf("expected PolicyViolation ('replaced by new connection') close on conn1, got status=%v err=%v", websocket.CloseStatus(readErr), readErr)
	}

	// Cross-kiosk connection cannot acknowledge kiosk-ws-obs's dispatch intent
	wsOther := "ws" + strings.TrimPrefix(srv.URL, "http") + "?kiosk_id=other-kiosk"
	connOther, _, err := websocket.Dial(ctx, wsOther, nil)
	if err != nil {
		t.Fatalf("Dial other: %v", err)
	}
	defer connOther.Close(websocket.StatusNormalClosure, "done")

	deadline = time.Now().Add(3 * time.Second)
	for !hub.IsConnected("other-kiosk") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !hub.IsConnected("other-kiosk") {
		t.Fatal("other-kiosk did not register on hub")
	}

	// Start active readers for connOther and conn2 so Ping/Pong synchronization barriers complete cleanly
	otherReadDone := make(chan struct{})
	go func() {
		defer close(otherReadDone)
		for {
			var m wireMessage
			if err := wsjson.Read(ctx, connOther, &m); err != nil {
				return
			}
		}
	}()
	defer func() {
		_ = connOther.CloseNow()
		<-otherReadDone
	}()

	conn2ReadDone := make(chan struct{})
	go func() {
		defer close(conn2ReadDone)
		for {
			var m wireMessage
			if err := wsjson.Read(ctx, conn2, &m); err != nil {
				return
			}
		}
	}()
	defer func() {
		_ = conn2.CloseNow()
		<-conn2ReadDone
	}()

	if err := wsjson.Write(ctx, connOther, wireMessage{
		Type: "job_ack",
		Job:  &contracts.PrintJobCommand{JobID: jobID, KioskID: kioskID},
	}); err != nil {
		t.Fatalf("write cross-kiosk job_ack: %v", err)
	}
	// Ping barrier guarantees hub's read loop has processed connOther's job_ack
	if err := connOther.Ping(ctx); err != nil {
		t.Fatalf("connOther ping barrier: %v", err)
	}

	afterCrossIntents, err := st.GetDispatchIntentsByOrder(ctx, orderID)
	if err != nil || len(afterCrossIntents) != 1 {
		t.Fatalf("GetDispatchIntentsByOrder after cross-kiosk ack: %+v (err=%v)", afterCrossIntents, err)
	}
	if afterCrossIntents[0].Status != "SENT" || afterCrossIntents[0].AcknowledgedAtNS != 0 {
		t.Fatalf("cross-kiosk ack must not mutate dispatch intent: got status=%q ackNS=%d", afterCrossIntents[0].Status, afterCrossIntents[0].AcknowledgedAtNS)
	}
	ord, err := st.GetOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if ord.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected unauthorized WS to never mutate order status, got %s", ord.Status)
	}

	// Positive control: authorized replacement session conn2 acknowledges the same job_ack
	if err := wsjson.Write(ctx, conn2, wireMessage{
		Type: "job_ack",
		Job:  &contracts.PrintJobCommand{JobID: jobID, KioskID: kioskID},
	}); err != nil {
		t.Fatalf("write authorized job_ack on conn2: %v", err)
	}
	if err := conn2.Ping(ctx); err != nil {
		t.Fatalf("conn2 ping barrier: %v", err)
	}

	afterAuthIntents, err := st.GetDispatchIntentsByOrder(ctx, orderID)
	if err != nil || len(afterAuthIntents) != 1 {
		t.Fatalf("GetDispatchIntentsByOrder after authorized ack: %+v (err=%v)", afterAuthIntents, err)
	}
	if afterAuthIntents[0].Status != "ACKNOWLEDGED" || afterAuthIntents[0].AcknowledgedAtNS == 0 {
		t.Fatalf("expected authorized job_ack on replacement session to acknowledge intent, got status=%q ackNS=%d", afterAuthIntents[0].Status, afterAuthIntents[0].AcknowledgedAtNS)
	}
	ordAfter, err := st.GetOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetOrder after authorized ack: %v", err)
	}
	if ordAfter.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected order status to remain DISPATCHED, got %s", ordAfter.Status)
	}
}

func TestHub_SendJob_FailsClosedOnMissingOrderOrIntent(t *testing.T) {
	st := newTestStore(t)
	hub := NewHub(st)
	hub.SetProductPolicy(contracts.ProductCapabilityPolicy{
		AllowDuplex: true, RequireA4: true, PaperSize: "A4", AllowMultiCopy: true,
	})
	server := httptest.NewServer(hub)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	conn, _ := connectTestKiosk(t, hub, server.URL, "kiosk-missing-ord")
	sendTestReadyHealth(ctx, t, hub, conn, "kiosk-missing-ord")

	err := hub.SendJob(ctx, contracts.PrintJobCommand{
		JobID: "job-missing-1", OrderID: "ord-missing-1", KioskID: "kiosk-missing-ord",
		DisplayCode: "1111", DownloadURL: "http://localhost/doc.pdf",
		SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		TotalPages:     1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	})
	if err == nil {
		t.Fatalf("expected SendJob to fail closed when order/dispatch intent lookup fails")
	}
}

func openWSConcurrencyStore(t *testing.T, prefix string) (*store.Store, func()) {
	t.Helper()
	if pgURL := strings.TrimSpace(os.Getenv("XEROXGO_TEST_POSTGRES_URL")); pgURL != "" {
		st, err := store.Open(pgURL)
		if err != nil {
			t.Fatalf("store.Open(postgres): %v", err)
		}
		return st, func() { _ = st.Close() }
	}
	st := newTestStore(t)
	return st, func() { _ = st.Close() }
}

func TestHub_ConcurrentDispatchAndFailureFinalization(t *testing.T) {
	st, cleanup := openWSConcurrencyStore(t, "ws_conc_disp")
	defer cleanup()
	hub := NewHub(st)
	hub.SetProductPolicy(contracts.ProductCapabilityPolicy{
		AllowDuplex: true, RequireA4: true, PaperSize: "A4", AllowMultiCopy: true,
	})
	server := httptest.NewServer(hub)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Helper to seed a 2-doc paid order for a given kioskID.
	seedOrder := func(kioskID, suffix, pin string) (string, contracts.PrintJobCommand, contracts.PrintJobCommand) {
		orderID := fmt.Sprintf("ord-%s-%d", suffix, time.Now().UnixNano())
		now := time.Now().UTC()
		docs := []store.OrderDocument{
			{JobID: orderID + "-0", OrderID: orderID, DocumentIndex: 0, OriginalFilename: "d0.pdf", TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PricePaise: 400, Status: contracts.JobStatusPendingPayment, DownloadURL: "http://localhost/0.pdf", SHA256Checksum: "0000"},
			{JobID: orderID + "-1", OrderID: orderID, DocumentIndex: 1, OriginalFilename: "d1.pdf", TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PricePaise: 400, Status: contracts.JobStatusPendingPayment, DownloadURL: "http://localhost/1.pdf", SHA256Checksum: "1111"},
		}
		cmd0 := contracts.PrintJobCommand{
			JobID: docs[0].JobID, OrderID: orderID, DocumentIndex: 0, TotalDocuments: 2,
			KioskID: kioskID, DisplayCode: pin, DownloadURL: "http://localhost/0.pdf",
			SHA256Checksum: "0000", TotalPages: 2, TotalSheets: 2, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		}
		cmd1 := contracts.PrintJobCommand{
			JobID: docs[1].JobID, OrderID: orderID, DocumentIndex: 1, TotalDocuments: 2,
			KioskID: kioskID, DisplayCode: pin, DownloadURL: "http://localhost/1.pdf",
			SHA256Checksum: "1111", TotalPages: 2, TotalSheets: 2, Copies: 1,
			Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		}
		if err := createWSOrderWithArtifacts(ctx, st, store.Order{
			OrderID: orderID, Command: cmd0, Status: contracts.JobStatusPendingPayment, PricePaise: 800,
			TotalPages: 4, TotalSheets: 4, Documents: docs, PINExpiresAt: now.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("createWSOrderWithArtifacts(%s): %v", orderID, err)
		}
		sess, err := st.CreateOrGetKioskSession(ctx, kioskID, orderID, 5*time.Minute, now)
		if err != nil {
			t.Fatalf("CreateOrGetKioskSession(%s): %v", orderID, err)
		}
		if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
			PaymentID: "pay-" + orderID, OrderID: orderID, KioskID: kioskID, SessionID: sess.SessionID,
			AmountPaise: 800, Provider: "mock", Status: "CAPTURED",
		}, now); err != nil {
			t.Fatalf("CapturePaymentAndCheckDispatch(%s): %v", orderID, err)
		}
		return orderID, cmd0, cmd1
	}

	kioskID := fmt.Sprintf("kiosk-conc-%d", time.Now().UnixNano())
	conn, _ := connectTestKiosk(t, hub, server.URL, kioskID)
	sendTestReadyHealth(ctx, t, hub, conn, kioskID)

	var mu sync.Mutex
	receivedJobs := make(map[string]bool)
	var fastAckJobID atomic.Value
	go func() {
		for {
			var m wireMessage
			if err := wsjson.Read(ctx, conn, &m); err != nil {
				return
			}
			if m.Type == "job" && m.Job != nil {
				mu.Lock()
				receivedJobs[m.Job.JobID] = true
				mu.Unlock()
				if target, _ := fastAckJobID.Load().(string); target == m.Job.JobID {
					_ = wsjson.Write(ctx, conn, wireMessage{
						Type: "job_ack",
						Job:  &contracts.PrintJobCommand{JobID: m.Job.JobID, KioskID: kioskID},
					})
				}
			}
		}
	}()

	// Case 1: Failure-first interleaving -> SendJob must reject without wire transmission and intent stays CANCELED.
	_, fCmd0, fCmd1 := seedOrder(kioskID, "failfirst", "9291")
	now := time.Now().UTC()
	if err := st.UpdateJobProgress(ctx, contracts.JobProgressEvent{
		JobID: fCmd0.JobID, KioskID: kioskID, Status: contracts.JobStatusFailedRefundable,
		ErrorReason: "jam", Timestamp: now,
	}); err != nil {
		t.Fatalf("UpdateJobProgress fail-first: %v", err)
	}
	if err := hub.SendJob(ctx, fCmd1); err == nil {
		t.Fatalf("expected failure-first SendJob to fail closed")
	}
	mu.Lock()
	if receivedJobs[fCmd1.JobID] {
		mu.Unlock()
		t.Fatalf("failure-first SendJob must never transmit wire frame for %s", fCmd1.JobID)
	}
	mu.Unlock()
	if fStatus, _, fErr := st.GetJobDispatchIntentStatus(ctx, fCmd1.JobID); fErr != nil || fStatus != "CANCELED" {
		t.Fatalf("expected failure-first intent CANCELED, got %q (err=%v)", fStatus, fErr)
	}

	// Case 2: Dispatch-first interleaving + fast acknowledgement -> SendJob succeeds and preserves ACKNOWLEDGED.
	_, _, aCmd1 := seedOrder(kioskID, "fastack", "9292")
	fastAckJobID.Store(aCmd1.JobID)
	if err := hub.SendJob(ctx, aCmd1); err != nil {
		t.Fatalf("dispatch-first SendJob with fast ack failed: %v", err)
	}
	ackDeadline := time.Now().Add(2 * time.Second)
	var ackStatus string
	var ackErr error
	for time.Now().Before(ackDeadline) {
		ackStatus, _, ackErr = st.GetJobDispatchIntentStatus(ctx, aCmd1.JobID)
		if ackErr == nil && ackStatus == "ACKNOWLEDGED" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ackErr != nil || ackStatus != "ACKNOWLEDGED" {
		t.Fatalf("expected ACKNOWLEDGED after fast ack (never regressed to SENT), got %q (err=%v)", ackStatus, ackErr)
	}

	// Case 3: Concurrent race between SendJob and UpdateJobProgress -> never transmit if SendJob returned error.
	_, cCmd0, cCmd1 := seedOrder(kioskID, "race", "9293")
	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, progErr error
	go func() {
		defer wg.Done()
		sendErr = hub.SendJob(ctx, cCmd1)
	}()
	go func() {
		defer wg.Done()
		progErr = st.UpdateJobProgress(ctx, contracts.JobProgressEvent{
			JobID: cCmd0.JobID, KioskID: kioskID, Status: contracts.JobStatusFailedRefundable,
			ErrorReason: "jam", Timestamp: time.Now().UTC(),
		})
	}()
	wg.Wait()
	if progErr != nil {
		t.Fatalf("concurrent UpdateJobProgress failed: %v", progErr)
	}
	if sendErr != nil {
		mu.Lock()
		sent := receivedJobs[cCmd1.JobID]
		mu.Unlock()
		if sent {
			t.Fatalf("wire transmission occurred despite rejected dispatch authorization: %v", sendErr)
		}
	}
	if cStatus, _, cErr := st.GetJobDispatchIntentStatus(ctx, cCmd1.JobID); cErr != nil || cStatus != "CANCELED" {
		t.Fatalf("expected post-failure intent CANCELED, got %q (err=%v)", cStatus, cErr)
	}
	if err := hub.SendJob(ctx, cCmd1); err == nil {
		t.Fatalf("expected post-failure SendJob to fail closed")
	}

	// Case 4: Transmission failure -> rolls back, leaving dispatch intent PENDING.
	_, _, tCmd1 := seedOrder(kioskID, "txfail", "9294")
	_ = conn.Close(websocket.StatusNormalClosure, "drop")
	time.Sleep(50 * time.Millisecond)
	if err := hub.SendJob(ctx, tCmd1); err == nil {
		t.Fatalf("expected SendJob on closed WS to fail")
	}
	txStatus, _, err := st.GetJobDispatchIntentStatus(ctx, tCmd1.JobID)
	if err != nil || txStatus != "PENDING" {
		t.Fatalf("expected transmission failure to leave intent PENDING, got %q (err=%v)", txStatus, err)
	}
}
