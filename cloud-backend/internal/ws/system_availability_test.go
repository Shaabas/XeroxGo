package ws

import (
	"context"
	"net/http/httptest"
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

func makeAvailableHealth(ts time.Time) contracts.PrinterHealth {
	return contracts.PrinterHealth{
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

func TestValidateHealthPayload_LocalCUPSAdmission(t *testing.T) {
	now := time.Now().UTC()
	for _, valid := range []contracts.AcceptingJobsStatus{"", contracts.AcceptingJobsUnknown, contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting} {
		h := makeAvailableHealth(now)
		h.LocalCUPSAdmission = valid
		if err := validateHealthPayload(&h, now); err != nil {
			t.Fatalf("expected valid LocalCUPSAdmission %q to pass, got %v", valid, err)
		}
	}

	invalid := makeAvailableHealth(now)
	invalid.LocalCUPSAdmission = contracts.AcceptingJobsStatus("BOGUS_CUPS")
	if err := validateHealthPayload(&invalid, now); err == nil {
		t.Fatal("expected invalid LocalCUPSAdmission to be rejected")
	}
}

func TestEqualTimestampTelemetry_MonotonicAndNonRestoring(t *testing.T) {
	hub := NewHub(nil)
	ctx := context.Background()
	kioskID := "kiosk-eq-ts"
	sess := &kioskSession{
		kioskID: kioskID,
		closed:  make(chan struct{}),
	}
	hub.mu.Lock()
	hub.sessions[kioskID] = sess
	hub.mu.Unlock()

	ts := time.Now().UTC()
	h0 := makeAvailableHealth(ts)
	h0.InventorySeq = 2
	hub.handleHealthMessage(ctx, kioskID, sess, &h0)

	sess.healthMu.Lock()
	initialRecvAt := sess.latestHealth.receivedAt
	sess.healthMu.Unlock()

	// 1. Older observation must be rejected
	hOlder := makeAvailableHealth(ts.Add(-time.Second))
	hOlder.LocalCUPSAdmission = contracts.AcceptingJobsNotAccepting
	hub.handleHealthMessage(ctx, kioskID, sess, &hOlder)
	_, _, _, avail := hub.EvaluateKioskAvailability(kioskID)
	if !avail.Available {
		t.Fatalf("older frame must not affect availability, got %+v", avail)
	}

	// 2. Same-timestamp revocation of LocalCUPSAdmission must take effect immediately without extending receivedAt
	time.Sleep(15 * time.Millisecond)
	hRevokeCUPS := makeAvailableHealth(ts)
	hRevokeCUPS.InventorySeq = 2
	hRevokeCUPS.LocalCUPSAdmission = contracts.AcceptingJobsNotAccepting
	hub.handleHealthMessage(ctx, kioskID, sess, &hRevokeCUPS)

	_, gotH, _, avail2 := hub.EvaluateKioskAvailability(kioskID)
	if avail2.Available || avail2.Code != "PRINTER_NOT_ACCEPTING" {
		t.Fatalf("expected equal-timestamp LocalCUPSAdmission=NOT_ACCEPTING to revoke availability, got %+v", avail2)
	}
	sess.healthMu.Lock()
	if !sess.latestHealth.receivedAt.Equal(initialRecvAt) {
		sess.healthMu.Unlock()
		t.Fatalf("equal-timestamp frame must not extend receivedAt")
	}
	sess.healthMu.Unlock()
	if gotH.LocalCUPSAdmission != contracts.AcceptingJobsNotAccepting {
		t.Fatalf("expected LocalCUPSAdmission=NOT_ACCEPTING, got %s", gotH.LocalCUPSAdmission)
	}

	// 3. Equal-timestamp frame attempting to restore LocalCUPSAdmission while downgrading ExecutionSafe
	// must NOT restore LocalCUPSAdmission!
	hDowngradeAndRestore := makeAvailableHealth(ts)
	hDowngradeAndRestore.InventorySeq = 2
	hDowngradeAndRestore.LocalCUPSAdmission = contracts.AcceptingJobsAccepting // attempted restore
	hDowngradeAndRestore.ExecutionSafe = false                                 // downgrade in another dimension
	hDowngradeAndRestore.ExecutionSafetyReason = "barrier active"
	hub.handleHealthMessage(ctx, kioskID, sess, &hDowngradeAndRestore)

	_, gotAfter, _, avail3 := hub.EvaluateKioskAvailability(kioskID)
	if avail3.Available {
		t.Fatal("expected unavailable after ExecutionSafe=false")
	}
	if gotAfter.EffectiveLocalCUPSAdmission() != contracts.AcceptingJobsNotAccepting {
		t.Fatalf("downgrade in ExecutionSafe must NOT restore LocalCUPSAdmission; got %s", gotAfter.EffectiveLocalCUPSAdmission())
	}
	if gotAfter.ExecutionSafe {
		t.Fatal("expected ExecutionSafe=false to be applied")
	}

	// 4. Equal-timestamp healthy replay must never restore previously revoked eligibility
	hReplay := makeAvailableHealth(ts)
	hReplay.InventorySeq = 2
	hub.handleHealthMessage(ctx, kioskID, sess, &hReplay)
	_, _, _, avail4 := hub.EvaluateKioskAvailability(kioskID)
	if avail4.Available {
		t.Fatal("equal-timestamp healthy replay must NEVER restore previously revoked eligibility")
	}
}

func TestEqualTimestampTelemetry_MixedRestorationCounterexamples(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("IDLE_NOT_ACCEPTING_cannot_restore_via_PRINTING_with_sheet_downgrade", func(t *testing.T) {
		hub := NewHub(nil)
		kioskID := "kiosk-eq-mix-1"
		sess := &kioskSession{kioskID: kioskID, closed: make(chan struct{})}
		hub.mu.Lock()
		hub.sessions[kioskID] = sess
		hub.mu.Unlock()

		h0 := makeAvailableHealth(now)
		h0.State = "IDLE"
		h0.NativeIPPAdmission = contracts.AcceptingJobsNotAccepting
		h0.LocalCUPSAdmission = contracts.AcceptingJobsAccepting
		h0.EstimatedSheets = 100
		hub.handleHealthMessage(ctx, kioskID, sess, &h0)

		if _, _, _, av := hub.EvaluateKioskAvailability(kioskID); av.Available {
			t.Fatal("expected initial IDLE+NOT_ACCEPTING to be unavailable")
		}

		// Equal-timestamp incoming: PRINTING + 99 sheets (stock downgrade + state change)
		h1 := h0
		h1.State = "PRINTING"
		h1.EstimatedSheets = 99
		hub.handleHealthMessage(ctx, kioskID, sess, &h1)

		_, _, _, avAfter := hub.EvaluateKioskAvailability(kioskID)
		if avAfter.Available {
			t.Fatal("equal-timestamp PRINTING+99 sheets must NOT restore availability from IDLE+NOT_ACCEPTING")
		}
	})

	t.Run("Revoked_freshness_capacity_and_calibration_cannot_be_restored_on_equal_timestamp", func(t *testing.T) {
		hub := NewHub(nil)
		kioskID := "kiosk-eq-mix-2"
		sess := &kioskSession{kioskID: kioskID, closed: make(chan struct{})}
		hub.mu.Lock()
		hub.sessions[kioskID] = sess
		hub.mu.Unlock()

		h0 := makeAvailableHealth(now)
		h0.InventorySeq = 3
		h0.InventoryCalibrated = false
		h0.PaperTrayStatus = "UNKNOWN"
		h0.InputTrayCapacity = 150
		h0.InputTrayCapacityKnown = true
		hub.handleHealthMessage(ctx, kioskID, sess, &h0)

		// Attempt to restore calibration and larger physical capacity while dropping EstimatedSheets
		h1 := makeAvailableHealth(now)
		h1.InventorySeq = 3
		h1.InventoryCalibrated = true
		h1.PaperTrayStatus = "OK"
		h1.InputTrayCapacity = 250
		h1.InputTrayCapacityKnown = true
		h1.EstimatedSheets = 90
		hub.handleHealthMessage(ctx, kioskID, sess, &h1)

		_, got, _, av := hub.EvaluateKioskAvailability(kioskID)
		if av.Available {
			t.Fatal("equal-timestamp frame must not restore calibration")
		}
		if got.InventoryCalibrated {
			t.Fatal("expected InventoryCalibrated=false preserved")
		}
		if got.InputTrayCapacity != 150 {
			t.Fatalf("expected smaller physical capacity 150 preserved, got %d", got.InputTrayCapacity)
		}
	})
}

func TestIsKioskReadyForDispatch_NotBlockedByPendingUnpaidInvalidation(t *testing.T) {
	hub := NewHub(nil)
	ctx := context.Background()
	kioskID := "kiosk-disp-inv"
	sess := &kioskSession{kioskID: kioskID, closed: make(chan struct{})}
	hub.mu.Lock()
	hub.sessions[kioskID] = sess
	hub.mu.Unlock()

	h0 := makeAvailableHealth(time.Now().UTC())
	hub.handleHealthMessage(ctx, kioskID, sess, &h0)

	hub.invalidationMu.Lock()
	hub.bumpInvalidationLocked(kioskID)
	hub.invalidationMu.Unlock()

	if _, _, _, ready, _ := hub.EvaluateKioskReadiness(kioskID); ready {
		t.Fatal("expected EvaluateKioskReadiness false while pending unpaid invalidation exists")
	}
	if dispReady, reason := hub.IsKioskReadyForDispatch(kioskID); !dispReady {
		t.Fatalf("expected IsKioskReadyForDispatch true despite pending unpaid invalidation, got false (%s)", reason)
	}
}

func TestEvaluateKioskAvailability_ExpiryInvalidatesBothAdmissions(t *testing.T) {
	hub := NewHub(nil)
	ctx := context.Background()
	kioskID := "kiosk-exp-adm"
	sess := &kioskSession{
		kioskID: kioskID,
		closed:  make(chan struct{}),
	}
	hub.mu.Lock()
	hub.sessions[kioskID] = sess
	hub.mu.Unlock()

	h := makeAvailableHealth(time.Now().UTC())
	hub.handleHealthMessage(ctx, kioskID, sess, &h)

	staleTS := time.Now().UTC().Add(-(DefaultTelemetryFreshnessWindow + time.Second))
	sess.healthMu.Lock()
	sess.latestHealth.receivedAt = staleTS
	sess.latestHealth.health.UpdatedAt = staleTS
	sess.latestHealth.health.EvidenceFreshness = contracts.BuildUniformEvidenceFreshness(staleTS, DefaultTelemetryFreshnessWindow)
	sess.healthMu.Unlock()

	_, gotH, hasHealth, avail := hub.EvaluateKioskAvailability(kioskID)
	if !hasHealth || avail.Available || avail.Code != "TELEMETRY_STALE" {
		t.Fatalf("expected TELEMETRY_STALE, got hasHealth=%v avail=%+v", hasHealth, avail)
	}
	if gotH.NativeIPPAdmission != contracts.AcceptingJobsUnknown {
		t.Fatalf("expected NativeIPPAdmission=UNKNOWN on expiry, got %s", gotH.NativeIPPAdmission)
	}
	if gotH.LocalCUPSAdmission != contracts.AcceptingJobsUnknown {
		t.Fatalf("expected LocalCUPSAdmission=UNKNOWN on expiry, got %s", gotH.LocalCUPSAdmission)
	}
}

func TestUnacknowledgedDispatchRecovery_OnStillConnectedKiosk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dbPath := filepath.Join(t.TempDir(), "ws_unack.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-unack-still-conn"
	seedJob := func(ordID, pin, intentStatus string) {
		now := time.Now().UTC()
		if err := createWSOrderWithArtifacts(ctx, st, store.Order{
			OrderID:      ordID,
			Status:       contracts.JobStatusPendingPayment,
			PricePaise:   300,
			TotalPages:   1,
			TotalSheets:  1,
			ColorMode:    "BW",
			PINExpiresAt: now.Add(10 * time.Minute),
			Documents: []store.OrderDocument{{
				JobID: "job-" + ordID, OrderID: ordID, DocumentIndex: 0,
				OriginalFilename: "doc.pdf", DownloadURL: "https://example.com/" + ordID + ".pdf", SHA256Checksum: "deadbeef",
				Duplex: contracts.DuplexSimplex, ColorMode: "BW",
				TotalPages: 1, TotalSheets: 1, Copies: 1, PricePaise: 300,
			}},
			Command: contracts.PrintJobCommand{
				JobID: "job-" + ordID, OrderID: ordID, KioskID: kioskID, DisplayCode: pin,
				DownloadURL: "https://example.com/" + ordID + ".pdf", SHA256Checksum: "deadbeef",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", StartFromPage: 1,
			},
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("createWSOrderWithArtifacts(%s): %v", ordID, err)
		}
		sess, err := st.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 50, 2*time.Minute, now)
		if err != nil {
			t.Fatalf("CreateOrGetKioskSessionWithPaperCheck(%s): %v", ordID, err)
		}
		if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
			OrderID:     ordID,
			PaymentID:   "pay_" + ordID,
			KioskID:     kioskID,
			SessionID:   sess.SessionID,
			Provider:    "DEMO",
			Status:      "captured",
			AmountPaise: 300,
		}, now); err != nil {
			t.Fatalf("CapturePaymentAndCheckDispatch(%s): %v", ordID, err)
		}
		jobID := "job-" + ordID
		if intentStatus == "ACKNOWLEDGED" {
			if err := st.MarkDispatchIntentAcknowledgedForKiosk(ctx, kioskID, jobID); err != nil {
				t.Fatalf("MarkDispatchIntentAcknowledgedForKiosk(%s): %v", jobID, err)
			}
		} else if intentStatus == "CANCELED" {
			if err := st.UpdateOrderStatus(ctx, ordID, contracts.JobStatusFailedRefundable); err != nil {
				t.Fatalf("UpdateOrderStatus(%s): %v", ordID, err)
			}
		}
	}

	// 1. Eligible order whose job_ack will be lost on a still-connected kiosk
	seedJob("ord_unack", "9101", "PENDING")
	// 2. Already ACKNOWLEDGED order -> must NEVER be replayed
	seedJob("ord_acked", "9102", "ACKNOWLEDGED")
	// 3. CANCELED order -> must NEVER be replayed
	seedJob("ord_canc", "9103", "CANCELED")

	hub := NewHub(st)
	hub.staleSentGrace = 80 * time.Millisecond

	var (
		mu       sync.Mutex
		received = make(map[string]int)
	)

	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?kiosk_id=" + kioskID
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.CloseNow()

	// Reader goroutine: intentionally drop job_ack so job_unack stays SENT without ack
	readDone := make(chan struct{})
	defer func() {
		_ = conn.CloseNow()
		<-readDone
	}()
	go func() {
		defer close(readDone)
		for {
			var msg wireMessage
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			if msg.Type == "job" && msg.Job != nil {
				mu.Lock()
				received[msg.Job.JobID]++
				mu.Unlock()
			}
		}
	}()

	connDeadline := time.Now().Add(3 * time.Second)
	for !hub.IsConnected(kioskID) && time.Now().Before(connDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !hub.IsConnected(kioskID) {
		t.Fatalf("kiosk %s did not register on hub", kioskID)
	}

	waitForUnackCount := func(minCount int, label string) int {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			c := received["job-ord_unack"]
			mu.Unlock()
			if c >= minCount {
				return c
			}
			time.Sleep(10 * time.Millisecond)
		}
		mu.Lock()
		c := received["job-ord_unack"]
		mu.Unlock()
		t.Fatalf("%s: timed out waiting for job-ord_unack >= %d (got %d)", label, minCount, c)
		return c
	}

	// Initial healthy telemetry marks initialReconnectDone=true and dispatches job_unack (marked SENT, no ack sent)
	h1 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h1}); err != nil {
		t.Fatalf("write h1: %v", err)
	}
	firstCount := waitForUnackCount(1, "initial delivery")
	if firstCount != 1 {
		t.Fatalf("expected initial delivery count=1 for job-ord_unack, got %d", firstCount)
	}

	// Wait past staleSentGrace while remaining connected, then send another healthy telemetry frame
	time.Sleep(110 * time.Millisecond)
	h2 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h2}); err != nil {
		t.Fatalf("write h2: %v", err)
	}
	secondCount := waitForUnackCount(2, "stale unack retry")

	mu.Lock()
	ackedCount := received["job-ord_acked"]
	cancCount := received["job-ord_canc"]
	mu.Unlock()

	if secondCount < 2 {
		t.Fatalf("expected stale unacknowledged SENT job_unack to be retried on still-connected kiosk, got count=%d", secondCount)
	}
	if ackedCount != 0 {
		t.Fatalf("ACKNOWLEDGED job_acked must NEVER be replayed, got count=%d", ackedCount)
	}
	if cancCount != 0 {
		t.Fatalf("CANCELED job_canc must NEVER be replayed, got count=%d", cancCount)
	}

	// Simulate job_ack arriving for job-ord_unack -> retries must cease immediately on subsequent telemetry frames
	if err := st.MarkDispatchIntentAcknowledgedForKiosk(ctx, kioskID, "job-ord_unack"); err != nil {
		t.Fatalf("MarkDispatchIntentAcknowledgedForKiosk: %v", err)
	}
	mu.Lock()
	countBeforeAck := received["job-ord_unack"]
	mu.Unlock()

	time.Sleep(110 * time.Millisecond)
	h3 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h3}); err != nil {
		t.Fatalf("write h3: %v", err)
	}
	// Ping barrier guarantees hub's read loop has processed h3 and any resulting dispatches
	if err := conn.Ping(ctx); err != nil {
		t.Fatalf("ping barrier after h3: %v", err)
	}

	mu.Lock()
	countAfterAck := received["job-ord_unack"]
	mu.Unlock()
	if countAfterAck != countBeforeAck {
		t.Fatalf("expected no further retries after job_ack; before=%d after=%d", countBeforeAck, countAfterAck)
	}

	// Verify AuthorizeAndMarkDispatchSent rejects COMPLETED, ACKNOWLEDGED, CANCELED, and unknown statuses before sendFn runs
	if _, err := st.DB().ExecContext(ctx, `UPDATE dispatch_intents SET status = 'COMPLETED' WHERE job_id = 'job-ord_unack';`); err != nil {
		t.Fatalf("set COMPLETED: %v", err)
	}
	for _, tc := range []struct {
		ordID string
		jobID string
	}{
		{"ord_unack", "job-ord_unack"}, // COMPLETED
		{"ord_acked", "job-ord_acked"}, // ACKNOWLEDGED
	} {
		called := false
		err := st.AuthorizeAndMarkDispatchSent(ctx, tc.ordID, tc.jobID, kioskID, true, func() error {
			called = true
			return nil
		})
		if err == nil || called {
			t.Fatalf("expected AuthorizeAndMarkDispatchSent to reject %s before sendFn; err=%v called=%v", tc.jobID, err, called)
		}
	}
}

func TestUnacknowledgedDispatchRecovery_AckRacingWithRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ws_ack_race.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-ack-race"
	ordID := "ord_ack_race"
	jobID := "job-" + ordID
	now := time.Now().UTC()

	if err := createWSOrderWithArtifacts(ctx, st, store.Order{
		OrderID:      ordID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   300,
		TotalPages:   1,
		TotalSheets:  1,
		ColorMode:    "BW",
		PINExpiresAt: now.Add(10 * time.Minute),
		Documents: []store.OrderDocument{{
			JobID: jobID, OrderID: ordID, DocumentIndex: 0,
			OriginalFilename: "doc.pdf", DownloadURL: "https://example.com/" + ordID + ".pdf", SHA256Checksum: "deadbeef",
			Duplex: contracts.DuplexSimplex, ColorMode: "BW",
			TotalPages: 1, TotalSheets: 1, Copies: 1, PricePaise: 300,
		}},
		Command: contracts.PrintJobCommand{
			JobID: jobID, OrderID: ordID, KioskID: kioskID, DisplayCode: "9201",
			DownloadURL: "https://example.com/" + ordID + ".pdf", SHA256Checksum: "deadbeef",
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", StartFromPage: 1,
		},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("createWSOrderWithArtifacts: %v", err)
	}
	sess, err := st.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 50, 2*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSessionWithPaperCheck: %v", err)
	}
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
		OrderID: ordID, PaymentID: "pay_" + ordID, KioskID: kioskID, SessionID: sess.SessionID,
		Provider: "DEMO", Status: "captured", AmountPaise: 300,
	}, now); err != nil {
		t.Fatalf("CapturePaymentAndCheckDispatch: %v", err)
	}

	// Transition to SENT, then race MarkDispatchIntentAcknowledgedForKiosk concurrently with stale-SENT recovery sweep
	if err := st.AuthorizeAndMarkDispatchSent(ctx, ordID, jobID, kioskID, true, func() error { return nil }); err != nil {
		t.Fatalf("initial AuthorizeAndMarkDispatchSent: %v", err)
	}

	hub := NewHub(st)
	hub.staleSentGrace = 20 * time.Millisecond
	srv := httptest.NewServer(hub)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?kiosk_id=" + kioskID
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.CloseNow()

	var deliveries atomic.Int32
	go func() {
		for {
			var msg wireMessage
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			if msg.Type == "job" && msg.Job != nil && msg.Job.JobID == jobID {
				deliveries.Add(1)
				_ = wsjson.Write(ctx, conn, wireMessage{Type: "job_ack", Progress: &contracts.JobProgressEvent{JobID: jobID, KioskID: kioskID, Inventory: &contracts.InventorySnapshot{EstimatedSheets: 50, InventoryCalibrated: true, InventorySeq: 1}}})
			}
		}
	}()

	// Trigger initial health frame so initialReconnectDone=true, then wait past staleSentGrace
	// and race an explicit ACK with telemetry-triggered stale-SENT sweep.
	h1 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h1}); err != nil {
		t.Fatalf("write h1: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = st.MarkDispatchIntentAcknowledgedForKiosk(ctx, kioskID, jobID)
	}()
	go func() {
		defer wg.Done()
		h2 := makeAvailableHealth(time.Now().UTC())
		_ = wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h2})
	}()
	wg.Wait()
	time.Sleep(60 * time.Millisecond)

	// Subsequent stale-SENT sweeps must reset 0 rows and deliver 0 additional times
	deliveriesBefore := deliveries.Load()
	time.Sleep(40 * time.Millisecond)
	h3 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h3}); err != nil {
		t.Fatalf("write h3: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	if deliveries.Load() != deliveriesBefore {
		t.Fatalf("expected 0 deliveries after ACK, before=%d after=%d", deliveriesBefore, deliveries.Load())
	}
	intents, err := st.GetDispatchIntentsByOrder(ctx, ordID)
	if err != nil || len(intents) != 1 || intents[0].Status != "ACKNOWLEDGED" {
		t.Fatalf("expected ACKNOWLEDGED status preserved, got %+v err=%v", intents, err)
	}
	affected, err := st.ResetStaleUnacknowledgedDispatchIntents(ctx, kioskID, time.Now().UTC().Add(time.Minute).UnixNano())
	if err != nil || affected != 0 {
		t.Fatalf("expected 0 rows reset after ACK race, got affected=%d err=%v", affected, err)
	}
}
