package ws

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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
	hDowngradeAndRestore.ExecutionSafe = false                                // downgrade in another dimension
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
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ws_unack.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	kioskID := "kiosk-unack-still-conn"
	seedJob := func(ordID, pin, intentStatus string) {
		now := time.Now().UTC()
		if err := st.CreateOrder(ctx, store.Order{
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
			t.Fatalf("CreateOrder(%s): %v", ordID, err)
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

	// Initial healthy telemetry marks initialReconnectDone=true and dispatches job_unack (marked SENT, no ack sent)
	h1 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h1}); err != nil {
		t.Fatalf("write h1: %v", err)
	}
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	firstCount := received["job-ord_unack"]
	mu.Unlock()
	if firstCount != 1 {
		t.Fatalf("expected initial delivery count=1 for job-ord_unack, got %d", firstCount)
	}

	// Wait past staleSentGrace while remaining connected, then send another healthy telemetry frame
	time.Sleep(110 * time.Millisecond)
	h2 := makeAvailableHealth(time.Now().UTC())
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h2}); err != nil {
		t.Fatalf("write h2: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	secondCount := received["job-ord_unack"]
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
}
