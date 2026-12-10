package spooler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"xeroxgo/kiosk-daemon/internal/input"
	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

func waitCondition(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func TestPINFlow_EndToEndSimulation(t *testing.T) {
	tempDir := t.TempDir()
	stateDBPath := filepath.Join(tempDir, "state.db")
	store, err := openCalibratedTestStore(t, stateDBPath)
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer store.Close()

	// Mock cloud server handling WebSocket and PIN lookup
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. PIN Lookup endpoint
		if r.URL.Path == "/api/k/kiosk-e2e/orders/lookup" {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer e2e-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			var body struct {
				PIN string `json:"pin"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}

			switch body.PIN {
			case "8899":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"order_id":          "ord_e2e_valid",
					"kiosk_id":          "kiosk-e2e",
					"status":            "PENDING_PAYMENT",
					"total_price_paise": 2400,
					"total_pages":       8,
					"total_sheets":      4,
					"copies":            1,
					"duplex":            "long_edge",
					"color_mode":        "mono",
					"pin_expires_at":    time.Now().Add(12 * time.Minute).Format(time.RFC3339),
					"seconds_remaining": 720,
				})
			case "4444":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": "invalid or expired PIN",
				})
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": "invalid or expired PIN",
				})
			}
			return
		}

		// 2. Claim Order endpoint
		if r.URL.Path == "/api/k/kiosk-e2e/orders/ord_e2e_valid/claim" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"session_id":        "sess_e2e_valid",
				"order_id":          "ord_e2e_valid",
				"kiosk_id":          "kiosk-e2e",
				"status":            "PAYMENT_PENDING",
				"total_price_paise": 2400,
				"expires_at":        time.Now().Add(120 * time.Second).Format(time.RFC3339Nano),
				"seconds_remaining": 120,
			})
			return
		}

		// 3. Initiate payment endpoint
		if r.URL.Path == "/api/k/kiosk-e2e/sessions/sess_e2e_valid/initiate-payment" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"attempt_id":   "att_e2e_valid",
				"session_id":   "sess_e2e_valid",
				"order_id":     "ord_e2e_valid",
				"amount_paise": 2400,
				"status":       "INITIATED",
				"demo_token":   "dmo_0123456789abcdef0123456789abcdef0123456789abcdef",
				"qr_payload":   "https://xeroxgo.demo/pay/dmo_0123456789abcdef0123456789abcdef0123456789abcdef",
			})
			return
		}

		// 4. Cancel session endpoint
		if strings.HasPrefix(r.URL.Path, "/api/k/kiosk-e2e/sessions/") && strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(http.StatusOK)
			return
		}

		// 5. Mock ads endpoint
		if r.URL.Path == "/api/ads" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ads":[]}`))
			return
		}

		if r.URL.Path == "/ws" {
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
			return
		}

		http.NotFound(w, r)
	}))
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	simInput := input.NewSimulatedSource(64)
	defer simInput.Close()

	screenSink := func(img *image.RGBA) error {
		return nil
	}

	cfg := ClientConfig{
		CloudURL:                 wsURL,
		KioskID:                  "kiosk-e2e",
		KioskSecret:              "e2e-secret",
		StateStore:               store,
		PrinterAddr:              "127.0.0.1:9100",
		MockHealth:               testHealthyMockHealth,
		DownloadDir:              filepath.Join(tempDir, "downloads"),
		IdleQRContent:            "https://xeroxgo.demo/k/kiosk-e2e",
		CompletedDisplayDuration: 1 * time.Second,
		ScreenSink:               screenSink,
		InputSource:              simInput,
		InactivityTimeout:        10 * time.Second,
	}
	_ = os.MkdirAll(cfg.DownloadDir, 0700)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	pinCtrl := client.PINController()
	if pinCtrl == nil {
		t.Fatalf("expected non-nil PINController on client")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = client.Run(ctx)
	}()

	if !waitCondition(5*time.Second, func() bool { return !pinCtrl.IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	// Step 1: Input valid 4-digit PIN "8899"
	simInput.EmitDigits("8899")
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetPINBuffer() == "8899" }) {
		t.Fatalf("expected buffer 8899, got %s", pinCtrl.GetPINBuffer())
	}

	// Submit PIN -> automatically claims and transitions to PAYMENT_PENDING
	simInput.EmitSubmit()
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetState() == "PAYMENT_PENDING" }) {
		t.Fatalf("expected state PAYMENT_PENDING, got %s", pinCtrl.GetState())
	}

	history := client.RenderHistory()
	if len(history) == 0 {
		t.Fatalf("expected rendered states in client history")
	}
	lastState := history[len(history)-1]

	if lastState.Mode != ui_ipc.ModePaymentPending {
		t.Errorf("expected mode PAYMENT_PENDING, got %s", lastState.Mode)
	}
	if lastState.OrderSummary == nil {
		t.Fatalf("expected non-nil OrderSummary")
	}
	if lastState.OrderSummary.OrderID != "ord_e2e_valid" {
		t.Errorf("expected orderId ord_e2e_valid, got %s", lastState.OrderSummary.OrderID)
	}
	if lastState.OrderSummary.TotalPricePaise != 2400 {
		t.Errorf("expected price 2400 paise, got %d", lastState.OrderSummary.TotalPricePaise)
	}
	if lastState.OrderSummary.TotalPages != 8 {
		t.Errorf("expected total pages 8, got %d", lastState.OrderSummary.TotalPages)
	}
	if lastState.OrderSummary.TotalSheets != 4 {
		t.Errorf("expected total sheets 4, got %d", lastState.OrderSummary.TotalSheets)
	}

	// Step 2: Cancel from checkout returns to idle
	simInput.EmitCancel()
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetState() == "IDLE" }) {
		t.Errorf("expected state IDLE after cancel, got %s", pinCtrl.GetState())
	}

	// Step 3: Input invalid PIN "4444"
	simInput.EmitDigits("4444")
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetPINBuffer() == "4444" }) {
		t.Fatalf("expected buffer 4444, got %s", pinCtrl.GetPINBuffer())
	}
	simInput.EmitSubmit()
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetPINError() != "" }) {
		t.Fatalf("expected PINError set after invalid PIN")
	}

	if pinCtrl.GetState() != "PIN_ENTRY" {
		t.Errorf("expected state PIN_ENTRY after invalid PIN, got %s", pinCtrl.GetState())
	}

	if pinCtrl.GetPINError() != "Invalid or expired PIN. Please try again." {
		t.Errorf("expected error 'Invalid or expired PIN. Please try again.', got %q", pinCtrl.GetPINError())
	}

	// Step 4: Cancel returns to IDLE
	simInput.EmitCancel()
	if !waitCondition(5*time.Second, func() bool { return pinCtrl.GetState() == "IDLE" }) {
		t.Errorf("expected state IDLE after cancel, got %s", pinCtrl.GetState())
	}
}

func TestPINFlow_KioskIsolationAndUnauthorized(t *testing.T) {
	tempDir := t.TempDir()
	store, _ := openCalibratedTestStore(t, filepath.Join(tempDir, "state.db"))
	defer store.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
			return
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer kiosk-secret-A" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/k/kiosk-A/orders/lookup" {
			// Cross-kiosk lookup forbidden
			http.Error(w, "forbidden kiosk", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"order_id": "ord_isolated",
			"kiosk_id": "kiosk-A",
			"status": "PENDING_PAYMENT",
			"total_price_paise": 500,
			"total_pages": 1,
			"total_sheets": 1,
			"copies": 1,
			"duplex": "simplex",
			"color_mode": "mono"
		}`))
	}))
	defer ts.Close()

	simInput := input.NewSimulatedSource(16)
	defer simInput.Close()

	// Configure client for kiosk-B with secret-B talking to same server
	cfgB := ClientConfig{
		CloudURL:          "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		KioskID:           "kiosk-B",
		KioskSecret:       "kiosk-secret-B", // wrong secret for server
		StateStore:        store,
		PrinterAddr:       "127.0.0.1:9100",
		MockHealth:        testHealthyMockHealth,
		DownloadDir:       filepath.Join(tempDir, "dl"),
		IdleQRContent:     "https://kiosk-b",
		ScreenSink:        func(img *image.RGBA) error { return nil },
		InputSource:       simInput,
		InactivityTimeout: 10 * time.Second,
	}
	_ = os.MkdirAll(cfgB.DownloadDir, 0700)

	clientB, err := NewClient(cfgB)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	ctrlB := clientB.PINController()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = clientB.Run(ctx) }()

	if !waitCondition(5*time.Second, func() bool { return !ctrlB.IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	simInput.EmitDigits("1234")
	if !waitCondition(5*time.Second, func() bool { return ctrlB.GetPINBuffer() == "1234" }) {
		t.Fatalf("expected buffer 1234, got %s", ctrlB.GetPINBuffer())
	}
	simInput.EmitSubmit()

	if !waitCondition(5*time.Second, func() bool { return ctrlB.GetPINError() != "" }) {
		t.Fatalf("expected PINError on auth failure")
	}

	// Must fail with authentication error and stay on PIN_ENTRY
	if ctrlB.GetState() != "PIN_ENTRY" {
		t.Errorf("expected PIN_ENTRY on auth failure, got %s", ctrlB.GetState())
	}
	if ctrlB.GetPINError() != "Kiosk authentication error. Please see attendant." {
		t.Errorf("expected auth error message, got %q", ctrlB.GetPINError())
	}
}

func TestPINFlow_ReadOnlyInvariant_NoPrintingOrPaidMutation(t *testing.T) {
	tempDir := t.TempDir()
	store, _ := openCalibratedTestStore(t, filepath.Join(tempDir, "state.db"))
	defer store.Close()

	cupsCalled := false
	var cupsMu sync.Mutex

	mockCUPS := func(ctx context.Context, queue string, cmd contracts.PrintJobCommand, pdfPath string, onPage func(int)) error {
		cupsMu.Lock()
		cupsCalled = true
		cupsMu.Unlock()
		return nil
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"order_id":          "ord_readonly",
			"kiosk_id":          "kiosk-ro",
			"status":            "PENDING_PAYMENT",
			"total_price_paise": 1000,
			"total_pages":       2,
			"total_sheets":      1,
			"copies":            1,
			"duplex":            "simplex",
			"color_mode":        "mono",
		})
	}))
	defer ts.Close()

	simInput := input.NewSimulatedSource(16)
	defer simInput.Close()

	cfg := ClientConfig{
		CloudURL:          "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		KioskID:           "kiosk-ro",
		StateStore:        store,
		PrinterAddr:       "127.0.0.1:9100",
		CUPSQueue:         "test-queue",
		MockHealth:        testHealthyMockHealth,
		MockCUPSPrint:     mockCUPS,
		DownloadDir:       filepath.Join(tempDir, "dl_ro"),
		IdleQRContent:     "https://kiosk-ro",
		ScreenSink:        func(img *image.RGBA) error { return nil },
		InputSource:       simInput,
		InactivityTimeout: 10 * time.Second,
	}
	_ = os.MkdirAll(cfg.DownloadDir, 0700)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	if !waitCondition(5*time.Second, func() bool { return !client.PINController().IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	simInput.EmitDigits("1231")
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetPINBuffer() == "1231" }) {
		t.Fatalf("expected buffer 1231, got %s", client.PINController().GetPINBuffer())
	}
	simInput.EmitSubmit()

	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetState() == "PAYMENT_PENDING" }) {
		t.Fatalf("expected state PAYMENT_PENDING, got %s", client.PINController().GetState())
	}

	// Extra submit in checkout must be ignored
	simInput.EmitSubmit()
	time.Sleep(50 * time.Millisecond)

	// CUPS print function must NEVER have been called!
	cupsMu.Lock()
	wasCalled := cupsCalled
	cupsMu.Unlock()

	if wasCalled {
		t.Errorf("INVARIANT VIOLATION: CUPS print was invoked by PIN lookup or confirmation!")
	}

	// State store should contain 0 active jobs
	job, err := store.GetJob(context.Background(), "ord_readonly")
	if err == nil && job != nil {
		t.Errorf("INVARIANT VIOLATION: order was saved to kiosk state store by PIN lookup!")
	}
}

func TestPINFlow_OrderConfirmAndUnrelatedJobProtection(t *testing.T) {
	tempDir := t.TempDir()
	st, _ := openCalibratedTestStore(t, filepath.Join(tempDir, "state.db"))
	defer st.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/k/kiosk-prot/orders/lookup":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"order_id":          "ord_prot_01",
				"kiosk_id":          "kiosk-prot",
				"status":            "PENDING_PAYMENT",
				"total_price_paise": 3000,
				"total_pages":       6,
				"total_sheets":      3,
				"copies":            1,
				"duplex":            "simplex",
				"color_mode":        "mono",
				"seconds_remaining": 600,
			})
		case r.URL.Path == "/api/k/kiosk-prot/orders/ord_prot_01/claim":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"session_id":        "sess_prot_123",
				"order_id":          "ord_prot_01",
				"kiosk_id":          "kiosk-prot",
				"status":            "PAYMENT_PENDING",
				"total_price_paise": 3000,
				"expires_at":        time.Now().Add(300 * time.Second).Format(time.RFC3339Nano),
				"seconds_remaining": 300,
			})
		case strings.HasPrefix(r.URL.Path, "/api/k/kiosk-prot/sessions/") && strings.HasSuffix(r.URL.Path, "/cancel"):
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/ws":
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	simInput := input.NewSimulatedSource(16)
	defer simInput.Close()

	cfg := ClientConfig{
		CloudURL:          "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		KioskID:           "kiosk-prot",
		KioskSecret:       "prot-secret",
		StateStore:        st,
		PrinterAddr:       "127.0.0.1:9100",
		MockHealth:        testHealthyMockHealth,
		DownloadDir:       filepath.Join(tempDir, "dl_prot"),
		IdleQRContent:     "https://kiosk-prot",
		ScreenSink:        func(img *image.RGBA) error { return nil },
		InputSource:       simInput,
		InactivityTimeout: 10 * time.Second,
		PaymentTimeout:    10 * time.Second,
	}
	_ = os.MkdirAll(cfg.DownloadDir, 0700)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	if !waitCondition(5*time.Second, func() bool { return !client.PINController().IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	// 1. Enter PIN & lookup -> automatically claims order and enters PAYMENT_PENDING
	simInput.EmitDigits("9876")
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetPINBuffer() == "9876" }) {
		t.Fatalf("expected buffer 9876, got %s", client.PINController().GetPINBuffer())
	}
	simInput.EmitSubmit()
	if !waitCondition(5*time.Second, func() bool {
		return client.PINController().GetState() == "PAYMENT_PENDING" && client.PINController().GetCurrentSession() != nil
	}) {
		t.Fatalf("expected state PAYMENT_PENDING with active session, got state=%s", client.PINController().GetState())
	}

	// Verify Payment Pending screen state
	hist := client.RenderHistory()
	if len(hist) == 0 || hist[len(hist)-1].Mode != ui_ipc.ModePaymentPending {
		t.Fatalf("expected last rendered mode PAYMENT_PENDING, got %v", hist[len(hist)-1].Mode)
	}
	if hist[len(hist)-1].SessionID != "sess_prot_123" {
		t.Errorf("expected session ID sess_prot_123, got %s", hist[len(hist)-1].SessionID)
	}

	// 3. Inject an unrelated incoming print job into the job queue
	unrelatedCmd := contracts.PrintJobCommand{
		JobID:           "job_unrelated_888",
		KioskID:         "kiosk-prot",
		DownloadURL:     "https://storage.test/dummy.pdf",
		SHA256Checksum:  "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	select {
	case client.jobQueue <- unrelatedCmd:
	default:
		t.Fatalf("failed to queue unrelated job")
	}

	// Sleep briefly to let worker process
	time.Sleep(100 * time.Millisecond)

	// Invariant: Controller MUST still be in PAYMENT_PENDING! Unrelated job must NOT clear active transaction!
	if client.PINController().GetState() != "PAYMENT_PENDING" {
		t.Errorf("INVARIANT VIOLATION: unrelated job cleared active transaction state to %s", client.PINController().GetState())
	}
	lastMode := client.currentMode
	if lastMode != ui_ipc.ModePaymentPending {
		t.Errorf("INVARIANT VIOLATION: unrelated job changed screen mode to %s", lastMode)
	}

	// 4. User cancels active transaction -> returns to IDLE
	simInput.EmitCancel()
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetState() == "IDLE" }) {
		t.Errorf("expected state IDLE after cancel, got %s", client.PINController().GetState())
	}
}

func TestPINFlow_ConfirmInitiatesPaymentAndRendersDynamicQR(t *testing.T) {
	tempDir := t.TempDir()
	st, _ := openCalibratedTestStore(t, filepath.Join(tempDir, "state.db"))
	defer st.Close()

	var initiateCalled bool
	var initiateMu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/k/kiosk-qr/orders/lookup":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"order_id":          "ord_qr_01",
				"kiosk_id":          "kiosk-qr",
				"status":            "PENDING_PAYMENT",
				"total_price_paise": 1500,
				"total_pages":       2,
				"total_sheets":      1,
				"copies":            1,
				"duplex":            "simplex",
				"color_mode":        "mono",
				"seconds_remaining": 600,
			})
		case r.URL.Path == "/api/k/kiosk-qr/orders/ord_qr_01/claim":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"session_id":        "sess_qr_789",
				"order_id":          "ord_qr_01",
				"kiosk_id":          "kiosk-qr",
				"status":            "PAYMENT_PENDING",
				"total_price_paise": 1500,
				"expires_at":        time.Now().Add(300 * time.Second).Format(time.RFC3339Nano),
				"seconds_remaining": 300,
			})
		case r.URL.Path == "/api/k/kiosk-qr/sessions/sess_qr_789/initiate-payment":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			initiateMu.Lock()
			initiateCalled = true
			initiateMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"attempt_id":   "att_qr_999",
				"session_id":   "sess_qr_789",
				"order_id":     "ord_qr_01",
				"kiosk_id":     "kiosk-qr",
				"provider":     "mock",
				"amount_paise": 1500,
				"status":       "INITIATED",
				"qr_payload":   "https://xeroxgo.demo/pay/dmo_7777888899990000aaaa111122223333bbbb444455556666",
				"demo_token":   "dmo_7777888899990000aaaa111122223333bbbb444455556666",
			})
		case strings.HasPrefix(r.URL.Path, "/api/k/kiosk-qr/sessions/") && strings.HasSuffix(r.URL.Path, "/cancel"):
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/ws":
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	simInput := input.NewSimulatedSource(16)
	defer simInput.Close()

	cfg := ClientConfig{
		CloudURL:          "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		KioskID:           "kiosk-qr",
		KioskSecret:       "qr-secret",
		StateStore:        st,
		PrinterAddr:       "127.0.0.1:9100",
		MockHealth:        testHealthyMockHealth,
		DownloadDir:       filepath.Join(tempDir, "dl_qr"),
		IdleQRContent:     "https://kiosk-qr",
		ScreenSink:        func(img *image.RGBA) error { return nil },
		InputSource:       simInput,
		InactivityTimeout: 10 * time.Second,
		PaymentTimeout:    10 * time.Second,
	}
	_ = os.MkdirAll(cfg.DownloadDir, 0700)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	if !waitCondition(5*time.Second, func() bool { return !client.PINController().IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	// 1. Enter PIN & lookup -> automatically claims and initiates payment in PAYMENT_PENDING
	simInput.EmitDigits("1122")
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetPINBuffer() == "1122" }) {
		t.Fatalf("expected buffer 1122, got %s", client.PINController().GetPINBuffer())
	}
	simInput.EmitSubmit()
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetState() == "PAYMENT_PENDING" }) {
		t.Fatalf("expected state PAYMENT_PENDING, got %s", client.PINController().GetState())
	}

	// 3. Verify that InitiatePayment was called via HTTPPINClient
	if !waitCondition(5*time.Second, func() bool {
		initiateMu.Lock()
		defer initiateMu.Unlock()
		return initiateCalled
	}) {
		t.Fatalf("InitiatePayment was not called on /sessions/sess_qr_789/initiate-payment")
	}

	// 4. Verify that dynamic QR content is delivered to the rendered screen state
	if !waitCondition(5*time.Second, func() bool {
		hist := client.RenderHistory()
		if len(hist) == 0 {
			return false
		}
		last := hist[len(hist)-1]
		return last.Mode == ui_ipc.ModePaymentPending && last.QRContent == "https://xeroxgo.demo/pay/dmo_7777888899990000aaaa111122223333bbbb444455556666"
	}) {
		hist := client.RenderHistory()
		last := hist[len(hist)-1]
		t.Fatalf("expected rendered state with dynamic QR payload, got mode=%s qr=%s error=%s", last.Mode, last.QRContent, client.PINController().GetPINError())
	}

	if client.PINController().GetPINError() != "" {
		t.Errorf("expected empty PIN error, got %q", client.PINController().GetPINError())
	}
}

func TestSpooler_ExactURLPathCorrelation(t *testing.T) {
	// isJobForActiveOrder uses explicit OrderID only (no URL-derived identity fallbacks)
	activeOrder := "ord_active_target"

	if !isJobForActiveOrder(contracts.PrintJobCommand{OrderID: activeOrder, JobID: "job_1"}, activeOrder) {
		t.Errorf("expected isJobForActiveOrder to match explicit OrderID")
	}
	if isJobForActiveOrder(contracts.PrintJobCommand{JobID: activeOrder}, activeOrder) {
		t.Errorf("expected isJobForActiveOrder to reject JobID-only match without OrderID")
	}
	if isJobForActiveOrder(contracts.PrintJobCommand{
		JobID:       "job_unique_uuid_1",
		DownloadURL: "/api/k/kiosk-1/orders/ord_active_target/jobs/job_unique_uuid_1/pdf",
	}, activeOrder) {
		t.Errorf("expected isJobForActiveOrder to reject URL-only match without explicit OrderID")
	}
	if isJobForActiveOrder(contracts.PrintJobCommand{
		OrderID:     "ord_other",
		JobID:       "job_unique_uuid_2",
		DownloadURL: "/api/k/kiosk-1/orders/ord_active_target/jobs/job_unique_uuid_2/pdf",
	}, activeOrder) {
		t.Errorf("expected isJobForActiveOrder to reject mismatched OrderID")
	}
}

func TestSpooler_CanonicalDownloadURLValidation(t *testing.T) {
	loopbackClient := &Client{
		cfg: ClientConfig{
			CloudURL: "ws://127.0.0.1:8080/ws",
			KioskID:  "kiosk-1",
		},
	}
	wssClient := &Client{
		cfg: ClientConfig{
			CloudURL: "wss://cloud.xeroxgo.demo/ws",
			KioskID:  "kiosk-1",
		},
	}
	nonLoopbackWSClient := &Client{
		cfg: ClientConfig{
			CloudURL: "ws://cloud.xeroxgo.demo/ws",
			KioskID:  "kiosk-1",
		},
	}

	validCmd := contracts.PrintJobCommand{
		KioskID:     "kiosk-1",
		OrderID:     "ord1",
		JobID:       "job1",
		DownloadURL: "/api/k/kiosk-1/orders/ord1/jobs/job1/pdf",
	}
	if got, err := loopbackClient.resolveAndValidateDownloadURL(validCmd); err != nil || got != "http://127.0.0.1:8080/api/k/kiosk-1/orders/ord1/jobs/job1/pdf" {
		t.Errorf("loopback ws->http resolution = (%q, %v)", got, err)
	}
	if got, err := wssClient.resolveAndValidateDownloadURL(validCmd); err != nil || got != "https://cloud.xeroxgo.demo/api/k/kiosk-1/orders/ord1/jobs/job1/pdf" {
		t.Errorf("wss->https resolution = (%q, %v)", got, err)
	}
	if _, err := nonLoopbackWSClient.resolveAndValidateDownloadURL(validCmd); err == nil {
		t.Errorf("expected non-loopback ws CloudURL to be rejected for authenticated download")
	}

	invalidURLs := []struct {
		name string
		cmd  contracts.PrintJobCommand
	}{
		{"empty", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: ""}},
		{"external_absolute", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "https://evil-attacker.com/api/k/kiosk-1/orders/ord1/jobs/job1/pdf"}},
		{"scheme_relative", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "//evil-attacker.com/api/k/kiosk-1/orders/ord1/jobs/job1/pdf"}},
		{"query_params", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-1/orders/ord1/jobs/job1/pdf?expires=123&sig=abc"}},
		{"fragment", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-1/orders/ord1/jobs/job1/pdf#frag"}},
		{"traversal", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-1/orders/ord1/jobs/../job1/pdf"}},
		{"wrong_kiosk", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-other/orders/ord1/jobs/job1/pdf"}},
		{"wrong_order", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-1/orders/ord2/jobs/job1/pdf"}},
		{"wrong_job", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/k/kiosk-1/orders/ord1/jobs/job2/pdf"}},
		{"legacy_signed_path", contracts.PrintJobCommand{OrderID: "ord1", JobID: "job1", DownloadURL: "/api/orders/ord1/jobs/job1/pdf"}},
	}

	for _, tc := range invalidURLs {
		if _, err := wssClient.resolveAndValidateDownloadURL(tc.cmd); err == nil {
			t.Errorf("%s: expected error for URL %q, got nil", tc.name, tc.cmd.DownloadURL)
		}
	}
}

func TestSpooler_UnrelatedJobBeforeActive_NoDeadlock(t *testing.T) {
	tempDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tempDir, "state.db"))
	if err != nil {
		t.Fatalf("failed to open state db: %v", err)
	}
	defer st.Close()

	// 1. Create a dummy test PDF
	pdfBytes := buildValidTestPDFBytes(1)
	h := sha256.Sum256(pdfBytes)
	checksum := hex.EncodeToString(h[:])

	// 2. Setup mock HTTP server for PIN lookup and PDF downloads
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/k/kiosk-deadlock-test/orders/lookup":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"order_id":          "ord_active_deadlock",
				"kiosk_id":          "kiosk-deadlock-test",
				"status":            "PENDING_PAYMENT",
				"total_price_paise": 2000,
				"total_pages":       1,
				"total_sheets":      1,
				"copies":            1,
				"duplex":            "simplex",
				"color_mode":        "mono",
				"seconds_remaining": 600,
			})
		case r.URL.Path == "/api/k/kiosk-deadlock-test/orders/ord_active_deadlock/claim":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"session_id":        "sess_deadlock_123",
				"order_id":          "ord_active_deadlock",
				"kiosk_id":          "kiosk-deadlock-test",
				"status":            "PAYMENT_PENDING",
				"total_price_paise": 2000,
				"expires_at":        time.Now().Add(300 * time.Second).Format(time.RFC3339Nano),
				"seconds_remaining": 300,
			})
		case strings.HasSuffix(r.URL.Path, "/pdf"):
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfBytes)
		case r.URL.Path == "/ws":
			if c, err := websocket.Accept(w, r, nil); err == nil {
				defer c.CloseNow()
				for {
					if _, _, rErr := c.Read(r.Context()); rErr != nil {
						return
					}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// 3. Setup mock PJL printer
	printerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("printer listener failed: %v", err)
	}
	defer printerLn.Close()

	go func() {
		for {
			conn, err := printerLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
				_, _ = c.Write([]byte("@PJL USTATUS PAGE\r\n1\r\n@PJL USTATUS JOB\r\nEND\r\n"))
			}(conn)
		}
	}()

	simInput := input.NewSimulatedSource(16)
	defer simInput.Close()

	completedJobs := make(chan string, 10)

	cfg := ClientConfig{
		CloudURL:                 "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		KioskID:                  "kiosk-deadlock-test",
		KioskSecret:              "secret-deadlock",
		StateStore:               st,
		PrinterAddr:              printerLn.Addr().String(),
		MockHealth:               testHealthyMockHealth,
		DownloadDir:              filepath.Join(tempDir, "downloads"),
		IdleQRContent:            "https://kiosk-deadlock",
		ScreenSink:               func(img *image.RGBA) error { return nil },
		InputSource:              simInput,
		InactivityTimeout:        10 * time.Second,
		PaymentTimeout:           10 * time.Second,
		CompletedDisplayDuration: 100 * time.Millisecond,
		OnJobCompleted: func(jobID string) {
			completedJobs <- jobID
		},
	}
	_ = os.MkdirAll(cfg.DownloadDir, 0700)

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	if !waitCondition(5*time.Second, func() bool { return !client.PINController().IsBlocked() }) {
		t.Fatal("timed out waiting for kiosk availability barrier to clear")
	}

	// 4. Customer enters PIN "5555" -> claims order -> PAYMENT_PENDING
	simInput.EmitDigits("5555")
	if !waitCondition(5*time.Second, func() bool { return client.PINController().GetPINBuffer() == "5555" }) {
		t.Fatalf("expected buffer 5555, got %s", client.PINController().GetPINBuffer())
	}
	simInput.EmitSubmit()
	if !waitCondition(5*time.Second, func() bool {
		return client.PINController().GetState() == "PAYMENT_PENDING" && client.PINController().GetCurrentSession() != nil
	}) {
		t.Fatalf("expected state PAYMENT_PENDING with active session, got %s", client.PINController().GetState())
	}

	// 5. Unrelated job arrives FIRST while customer is looking at QR payment screen
	unrelatedCmd := contracts.PrintJobCommand{
		JobID:           "job_unrelated_first",
		OrderID:         "ord_unrelated_other",
		KioskID:         "kiosk-deadlock-test",
		DownloadURL:     canonicalTestDownloadURL("kiosk-deadlock-test", "ord_unrelated_other", "job_unrelated_first"),
		SHA256Checksum:  checksum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	client.handleIncomingJob(unrelatedCmd)

	// Wait briefly: customer transaction must NOT be interrupted
	time.Sleep(100 * time.Millisecond)
	if client.PINController().GetState() != "PAYMENT_PENDING" {
		t.Fatalf("unrelated job interrupted active customer transaction! State is %s", client.PINController().GetState())
	}
	if !client.PINController().HasActiveTransaction() {
		t.Fatalf("expected HasActiveTransaction to remain true")
	}

	// 6. Active customer's job arrives SECOND
	activeCmd := contracts.PrintJobCommand{
		JobID:           "job_active_customer",
		OrderID:         "ord_active_deadlock",
		KioskID:         "kiosk-deadlock-test",
		DownloadURL:     canonicalTestDownloadURL("kiosk-deadlock-test", "ord_active_deadlock", "job_active_customer"),
		SHA256Checksum:  checksum,
		TotalPages:      1,
		TotalSheets:     1,
		Copies:          1,
		Duplex:          contracts.DuplexSimplex,
		StartFromPage:   1,
		SourcePageCount: 1,
		PageRange:       "all",
		PagesPerSheet:   1,
		Orientation:     "AUTO",
		ColorMode:       "BW",
	}
	client.handleIncomingJob(activeCmd)

	// 7. Verify active job completes immediately without deadlock!
	select {
	case jobID := <-completedJobs:
		if jobID != "job_active_customer" {
			t.Fatalf("expected active customer job to complete first, got %s", jobID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("DEADLOCK DETECTED: active job failed to complete within 5 seconds behind unrelated job")
	}

	// 8. Verify that after active job finishes, the deferred unrelated job is processed and completes
	select {
	case jobID := <-completedJobs:
		if jobID != "job_unrelated_first" {
			t.Fatalf("expected deferred unrelated job to complete, got %s", jobID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("TIMED OUT waiting for deferred unrelated job to be processed")
	}
}
