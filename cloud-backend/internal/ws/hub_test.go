package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hub_test.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

func sampleOrder(orderID, jobID, kioskID string) store.Order {
	return store.Order{
		OrderID: orderID,
		Command: contracts.PrintJobCommand{
			JobID:          jobID,
			KioskID:        kioskID,
			DisplayCode:    "C123",
			DownloadURL:    "http://example.com/pdf.pdf",
			SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			TotalPages:     10,
			TotalSheets:    5,
			Copies:         1,
			Duplex:         contracts.DuplexSimplex,
			StartFromPage:  1,
		},
		Status:     contracts.JobStatusDispatched,
		PricePaise: 1000,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
}

func connectTestKiosk(t *testing.T, hub *Hub, serverURL, kioskID string) (*websocket.Conn, context.CancelFunc) {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("invalid server URL: %v", err)
	}
	u.Scheme = "ws"
	u.Path = "/ws"
	q := u.Query()
	q.Set("kiosk_id", kioskID)
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := websocket.Dial(ctx, u.String(), nil)
	if err != nil {
		cancel()
		t.Fatalf("websocket.Dial failed for %s: %v", kioskID, err)
	}

	t.Cleanup(func() {
		_ = conn.Close(websocket.StatusNormalClosure, "test cleanup")
		cancel()
	})

	if hub != nil {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if hub.IsConnected(kioskID) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	return conn, cancel
}

func sendTestReadyHealth(ctx context.Context, t *testing.T, hub *Hub, conn *websocket.Conn, kioskID string) {
	t.Helper()
	now := time.Now().UTC()
	h := contracts.PrinterHealth{
		Online:                 true,
		State:                  "IDLE",
		EvaluatedHealth:        contracts.EvaluatedHealthHealthy,
		NativeIPPAdmission:     contracts.AcceptingJobsAccepting,
		LocalCUPSAdmission:     contracts.AcceptingJobsAccepting,
		PaperTrayStatus:        "OK",
		EstimatedSheets:        250,
		ConfiguredTrayCapacity: 250,
		InventoryCalibrated:    true,
		ExecutionSafe:          true,
		TonerLevelPercent:      90,
		TonerLevelKnown:        true,
		DrumLifePercent:        95,
		DrumLifeKnown:          true,
		InputTrayLevel:         -1,
		InputTrayCapacity:      -1,
		UpdatedAt:              now,
		EvidenceFreshness:      contracts.BuildUniformEvidenceFreshness(now, DefaultTelemetryFreshnessWindow),
	}
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &h}); err != nil {
		t.Fatalf("failed to write test ready health: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ready, _ := hub.IsKioskReadyForDispatch(kioskID); ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("kiosk %s did not become ready after sending valid health", kioskID)
}

func readJobMessage(ctx context.Context, t *testing.T, conn *websocket.Conn) wireMessage {
	t.Helper()
	for {
		var msg wireMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("failed to read from websocket: %v", err)
		}
		if msg.Type == "sync_ads" {
			continue
		}
		return msg
	}
}

// Test A — TestHubRegistersAndSendsJob
func TestHubRegistersAndSendsJob(t *testing.T) {
	_ = newTestStore(t)
	hub := NewHub(nil)
	hub.SetProductPolicy(contracts.ProductCapabilityPolicy{
		AllowDuplex:    true,
		RequireA4:      true,
		PaperSize:      "A4",
		AllowMultiCopy: true,
	})
	server := httptest.NewServer(hub)
	defer server.Close()

	conn, _ := connectTestKiosk(t, hub, server.URL, "kiosk-001")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sendTestReadyHealth(ctx, t, hub, conn, "kiosk-001")

	cmd := contracts.PrintJobCommand{
		JobID:          "job-test-001",
		KioskID:        "kiosk-001",
		DisplayCode:    "A42B",
		DownloadURL:    "https://storage.xeroxgo.edu/files/job-test-001.pdf",
		SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		TotalPages:     5,
		TotalSheets:    3,
		Copies:         1,
		Duplex:         contracts.DuplexLongEdge,
		StartFromPage:  1,
	}

	if err := hub.SendJob(ctx, cmd); err != nil {
		t.Fatalf("hub.SendJob failed: %v", err)
	}

	received := readJobMessage(ctx, t, conn)

	if received.Type != "job" {
		t.Fatalf("expected message type 'job', got %q", received.Type)
	}
	if received.Job == nil {
		t.Fatalf("received nil Job payload")
	}
	if *received.Job != cmd {
		t.Fatalf("received job command mismatch: got %+v, want %+v", *received.Job, cmd)
	}
}

// Test B — TestHubPersistsProgress
func TestHubPersistsProgress(t *testing.T) {
	db := newTestStore(t)
	hub := NewHub(db)
	hub.SetProductPolicy(contracts.ProductCapabilityPolicy{
		AllowDuplex:    true,
		RequireA4:      true,
		PaperSize:      "A4",
		AllowMultiCopy: true,
	})
	server := httptest.NewServer(hub)
	defer server.Close()

	// Seed cloud order
	ord := sampleOrder("order-p-1", "job-p-1", "kiosk-p-1")
	if err := db.CreateOrder(context.Background(), ord); err != nil {
		t.Fatalf("failed to create seed order: %v", err)
	}

	conn, _ := connectTestKiosk(t, hub, server.URL, "kiosk-p-1")

	ts := time.Date(2026, time.October, 21, 14, 0, 0, 0, time.UTC)
	progressMsg := wireMessage{
		Type: "progress",
		Progress: &contracts.JobProgressEvent{
			JobID:         "job-p-1",
			KioskID:       "kiosk-p-1",
			Status:        contracts.JobStatusPrinting,
			PagesPrinted:  3,
			SheetsPrinted: 2,
			Inventory:     &contracts.InventorySnapshot{EstimatedSheets: 48, InventoryCalibrated: true, InventorySeq: 1},
			Timestamp:     ts,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := wsjson.Write(ctx, conn, progressMsg); err != nil {
		t.Fatalf("failed to write progress event: %v", err)
	}

	// Poll store until progress is persisted
	var persisted *contracts.JobProgressEvent
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p, err := db.GetJobProgress(ctx, "job-p-1")
		if err == nil && p != nil {
			persisted = p
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if persisted == nil {
		t.Fatalf("timed out waiting for progress to be persisted in db")
	}
	if persisted.Status != contracts.JobStatusPrinting || persisted.PagesPrinted != 3 {
		t.Fatalf("persisted progress mismatch: %+v", persisted)
	}
}

// Test C — TestHubRejectsMismatchedKioskProgress
func TestHubRejectsMismatchedKioskProgress(t *testing.T) {
	db := newTestStore(t)
	hub := NewHub(db)
	hub.SetProductPolicy(contracts.ProductCapabilityPolicy{
		AllowDuplex:    true,
		RequireA4:      true,
		PaperSize:      "A4",
		AllowMultiCopy: true,
	})
	server := httptest.NewServer(hub)
	defer server.Close()

	// Seed order for kiosk-002
	ord := sampleOrder("order-m-2", "job-m-2", "kiosk-002")
	if err := db.CreateOrder(context.Background(), ord); err != nil {
		t.Fatalf("failed to create seed order: %v", err)
	}

	// Connect as kiosk-001
	conn, _ := connectTestKiosk(t, hub, server.URL, "kiosk-001")

	// Try to submit progress claiming to be for kiosk-002
	ts := time.Now().UTC()
	progressMsg := wireMessage{
		Type: "progress",
		Progress: &contracts.JobProgressEvent{
			JobID:         "job-m-2",
			KioskID:       "kiosk-002", // Mismatch with kiosk-001 connection
			Status:        contracts.JobStatusPrinting,
			PagesPrinted:  1,
			SheetsPrinted: 1,
			Inventory:     &contracts.InventorySnapshot{EstimatedSheets: 49, InventoryCalibrated: true, InventorySeq: 1},
			Timestamp:     ts,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := wsjson.Write(ctx, conn, progressMsg); err != nil {
		t.Fatalf("failed to write progress message: %v", err)
	}

	// Give server time to process and verify db is not updated
	time.Sleep(100 * time.Millisecond)

	p, err := db.GetJobProgress(ctx, "job-m-2")
	if err != nil {
		t.Fatalf("GetJobProgress failed: %v", err)
	}
	if p != nil {
		t.Fatalf("mismatched progress was unexpectedly persisted in db: %+v", p)
	}
}

// Test D — TestHubTracksLatestHealth
func TestHubTracksLatestHealth(t *testing.T) {
	hub := NewHub(nil)
	server := httptest.NewServer(hub)
	defer server.Close()

	conn, _ := connectTestKiosk(t, hub, server.URL, "kiosk-health-1")

	t1 := time.Now().UTC()
	health1 := contracts.PrinterHealth{
		Online:              true,
		State:               "IDLE",
		EvaluatedHealth:     contracts.EvaluatedHealthHealthy,
		PaperTrayStatus:     "OK",
		EstimatedSheets:     200,
		InventoryCalibrated: true,
		ExecutionSafe:       true,
		TonerLevelPercent:   85,
		TonerLevelKnown:     true,
		DrumLifePercent:     90,
		DrumLifeKnown:       true,
		UpdatedAt:           t1,
		EvidenceFreshness:   contracts.BuildUniformEvidenceFreshness(t1, DefaultTelemetryFreshnessWindow),
	}

	t2 := t1.Add(time.Millisecond)
	health2 := contracts.PrinterHealth{
		Online:              true,
		State:               "PRINTING",
		EvaluatedHealth:     contracts.EvaluatedHealthHealthy,
		PaperTrayStatus:     "LOW",
		EstimatedSheets:     190,
		InventoryCalibrated: true,
		ExecutionSafe:       true,
		TonerLevelPercent:   84,
		TonerLevelKnown:     true,
		DrumLifePercent:     89,
		DrumLifeKnown:       true,
		UpdatedAt:           t2,
		EvidenceFreshness:   contracts.BuildUniformEvidenceFreshness(t2, DefaultTelemetryFreshnessWindow),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Send observation 1
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &health1}); err != nil {
		t.Fatalf("failed to write health1: %v", err)
	}

	// Send observation 2
	if err := wsjson.Write(ctx, conn, wireMessage{Type: "health", Health: &health2}); err != nil {
		t.Fatalf("failed to write health2: %v", err)
	}

	// Poll until health2 is reflected
	deadline := time.Now().Add(2 * time.Second)
	var latest contracts.PrinterHealth
	var ok bool
	for time.Now().Before(deadline) {
		latest, ok = hub.LatestHealth("kiosk-health-1")
		if ok && latest.State == "PRINTING" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if !ok || latest.State != "PRINTING" || latest.PaperTrayStatus != "LOW" {
		t.Fatalf("expected latest health to be health2, got %+v (ok=%v)", latest, ok)
	}

	// Unknown kiosk returns false
	_, exists := hub.LatestHealth("kiosk-unknown")
	if exists {
		t.Fatalf("expected false for unknown kiosk, got true")
	}
}

// Test E — TestHubSendJobUnavailable
func TestHubSendJobUnavailable(t *testing.T) {
	hub := NewHub(nil)
	cmd := contracts.PrintJobCommand{
		JobID:         "job-1",
		KioskID:       "kiosk-offline",
		DownloadURL:   "http://example.com/file.pdf",
		TotalPages:    1,
		TotalSheets:   1,
		Copies:        1,
		Duplex:        contracts.DuplexSimplex,
		StartFromPage: 1,
	}

	err := hub.SendJob(context.Background(), cmd)
	if err == nil {
		t.Fatalf("expected error sending job to offline kiosk, got nil")
	}
}

// Test F — TestHubConnectionCleanup
func TestHubConnectionCleanup(t *testing.T) {
	hub := NewHub(nil)
	server := httptest.NewServer(hub)
	defer server.Close()

	conn, cancelConn := connectTestKiosk(t, hub, server.URL, "kiosk-cleanup-1")

	cmd := contracts.PrintJobCommand{
		JobID:         "job-cleanup-1",
		KioskID:       "kiosk-cleanup-1",
		DownloadURL:   "http://example.com/file.pdf",
		TotalPages:    1,
		TotalSheets:   1,
		Copies:        1,
		Duplex:        contracts.DuplexSimplex,
		StartFromPage: 1,
	}

	ctx := context.Background()
	sendTestReadyHealth(ctx, t, hub, conn, "kiosk-cleanup-1")

	// Verify job can be sent while connected
	if err := hub.SendJob(ctx, cmd); err != nil {
		t.Fatalf("SendJob failed while connected: %v", err)
	}

	// Close connection from client
	_ = conn.Close(websocket.StatusNormalClosure, "client closing")
	cancelConn()

	// Poll until SendJob reports unavailable
	deadline := time.Now().Add(2 * time.Second)
	cleanedUp := false
	for time.Now().Before(deadline) {
		err := hub.SendJob(ctx, cmd)
		if err != nil {
			cleanedUp = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if !cleanedUp {
		t.Fatalf("hub connection was not cleaned up after client disconnect")
	}
}

// Test G — TestHubConcurrentConnections
func TestHubConcurrentConnections(t *testing.T) {
	hub := NewHub(nil)
	server := httptest.NewServer(hub)
	defer server.Close()

	conn1, _ := connectTestKiosk(t, hub, server.URL, "kiosk-A")
	conn2, _ := connectTestKiosk(t, hub, server.URL, "kiosk-B")
	sendTestReadyHealth(context.Background(), t, hub, conn1, "kiosk-A")
	sendTestReadyHealth(context.Background(), t, hub, conn2, "kiosk-B")

	cmdA := contracts.PrintJobCommand{
		JobID:         "job-A",
		KioskID:       "kiosk-A",
		DownloadURL:   "http://example.com/a.pdf",
		TotalPages:    1,
		TotalSheets:   1,
		Copies:        1,
		Duplex:        contracts.DuplexSimplex,
		StartFromPage: 1,
	}

	cmdB := contracts.PrintJobCommand{
		JobID:         "job-B",
		KioskID:       "kiosk-B",
		DownloadURL:   "http://example.com/b.pdf",
		TotalPages:    2,
		TotalSheets:   2,
		Copies:        1,
		Duplex:        contracts.DuplexSimplex,
		StartFromPage: 1,
	}

	var wg sync.WaitGroup
	wg.Add(2)

	errChan := make(chan error, 2)

	go func() {
		defer wg.Done()
		if err := hub.SendJob(context.Background(), cmdA); err != nil {
			errChan <- err
		}
	}()

	go func() {
		defer wg.Done()
		if err := hub.SendJob(context.Background(), cmdB); err != nil {
			errChan <- err
		}
	}()

	wg.Wait()
	close(errChan)

	for err := range errChan {
		t.Fatalf("SendJob concurrent failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	msgA := readJobMessage(ctx, t, conn1)
	if msgA.Job == nil || msgA.Job.JobID != "job-A" {
		t.Fatalf("conn1 received wrong message: %+v", msgA)
	}

	msgB := readJobMessage(ctx, t, conn2)
	if msgB.Job == nil || msgB.Job.JobID != "job-B" {
		t.Fatalf("conn2 received wrong message: %+v", msgB)
	}
}

func TestHubKioskAuthentication(t *testing.T) {
	hub := NewHub(nil)
	secret := []byte("super-secret-kiosk-token-1234")
	hub.SetKioskSecret(secret)

	server := httptest.NewServer(http.HandlerFunc(hub.ServeHTTP))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("invalid server url: %v", err)
	}
	u.Scheme = "ws"
	u.Path = "/ws"

	t.Run("Authorized via Bearer header", func(t *testing.T) {
		q := u.Query()
		q.Set("kiosk_id", "kiosk-auth-header")
		targetURL := *u
		targetURL.RawQuery = q.Encode()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		opts := &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer super-secret-kiosk-token-1234"},
			},
		}
		conn, _, err := websocket.Dial(ctx, targetURL.String(), opts)
		if err != nil {
			t.Fatalf("expected successful connection with valid bearer token, got: %v", err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	})

	t.Run("Authorized via query param token", func(t *testing.T) {
		q := u.Query()
		q.Set("kiosk_id", "kiosk-auth-query")
		q.Set("token", "super-secret-kiosk-token-1234")
		targetURL := *u
		targetURL.RawQuery = q.Encode()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		conn, _, err := websocket.Dial(ctx, targetURL.String(), nil)
		if err != nil {
			t.Fatalf("expected successful connection with valid query token, got: %v", err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	})

	t.Run("Rejected with invalid secret", func(t *testing.T) {
		q := u.Query()
		q.Set("kiosk_id", "kiosk-invalid")
		q.Set("token", "wrong-token")
		targetURL := *u
		targetURL.RawQuery = q.Encode()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, resp, err := websocket.Dial(ctx, targetURL.String(), nil)
		if err == nil {
			t.Fatalf("expected error for invalid token, but dial succeeded")
		}
		if resp != nil && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", resp.StatusCode)
		}
	})

	t.Run("Rejected when secret omitted", func(t *testing.T) {
		q := u.Query()
		q.Set("kiosk_id", "kiosk-missing-secret")
		targetURL := *u
		targetURL.RawQuery = q.Encode()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, resp, err := websocket.Dial(ctx, targetURL.String(), nil)
		if err == nil {
			t.Fatalf("expected error for missing token, but dial succeeded")
		}
		if resp != nil && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 Unauthorized, got %d", resp.StatusCode)
		}
	})
}
