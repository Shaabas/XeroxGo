package spooler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xeroxgo/kiosk-daemon/internal/state"
	"xeroxgo/pkg/contracts"
)

func TestPackageC2_PiMaintenanceInterlock_RestartRefillAndEndGuards(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "c2_pi.db")

	st, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}

	var ackMu sync.Mutex
	var acks []wireMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil {
				ackMu.Lock()
				acks = append(acks, m)
				ackMu.Unlock()
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	client, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-c2-pi", StateStore: st, CUPSQueue: "HPTank",
		CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://192.168.1.50/ipp/print\n"), nil
			}
			return []byte(""), nil
		}),
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.connMu.Lock()
	client.conn = conn
	client.connMu.Unlock()

	waitAck := func(wantLen int) wireMessage {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ackMu.Lock()
			if len(acks) >= wantLen {
				m := acks[wantLen-1]
				ackMu.Unlock()
				return m
			}
			ackMu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
		ackMu.Lock()
		defer ackMu.Unlock()
		t.Fatalf("timed out waiting for %d ack(s), got %+v", wantLen, acks)
		return wireMessage{}
	}

	// 1. Stale telemetry must reject maintenance_start.
	setHealthySnapshot(client, time.Now().UTC().Add(-20*time.Second))
	client.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-stale", MaintenanceSessionID: "maint-1", StartedBy: "attendant1",
	})
	if m := waitAck(1); m.OK {
		t.Fatalf("expected maintenance_start rejected on stale telemetry, got %+v", m)
	}

	// 2. Fresh telemetry + empty queues -> maintenance_start succeeds, invalidates calibration, renders maintenance screen.
	setHealthySnapshot(client, time.Now().UTC())
	client.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-start-1", MaintenanceSessionID: "maint-1", StartedBy: "attendant1",
	})
	if m := waitAck(2); !m.OK || m.MaintenanceState != contracts.MaintenanceActive {
		t.Fatalf("expected maintenance_start ack OK/ACTIVE, got %+v", m)
	}
	// Duplicate start for same session is idempotent.
	client.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-start-dup", MaintenanceSessionID: "maint-1", StartedBy: "attendant1",
	})
	if m := waitAck(3); !m.OK || m.MaintenanceState != contracts.MaintenanceActive {
		t.Fatalf("expected duplicate maintenance_start ack OK/ACTIVE, got %+v", m)
	}

	maint, err := st.GetMaintenanceState(ctx)
	if err != nil || maint.State != contracts.MaintenanceActive || maint.SessionID != "maint-1" {
		t.Fatalf("expected durable ACTIVE maintenance maint-1, got %+v err=%v", maint, err)
	}
	sup, _ := st.GetPaperSupplySnapshot(ctx)
	if sup.Calibrated {
		t.Fatalf("expected calibration invalidated on maintenance start, got %+v", sup)
	}

	// Verify incoming job is blocked during maintenance.
	client.handleIncomingJob(contracts.PrintJobCommand{
		JobID: "job-blocked-c2", KioskID: "kiosk-c2-pi", DisplayCode: "5555",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	})
	if j, _ := st.GetJob(ctx, "job-blocked-c2"); j != nil {
		t.Fatalf("expected job admission blocked during maintenance, got %+v", j)
	}

	// 3. Restart persistence: reopen SQLite and verify maintenance remains ACTIVE and unavailable.
	_ = st.Close()
	st2, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen state.Open: %v", err)
	}
	defer st2.Close()

	client2, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-c2-pi", StateStore: st2, CUPSQueue: "HPTank",
		CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://192.168.1.50/ipp/print\n"), nil
			}
			return []byte(""), nil
		}),
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(2): %v", err)
	}
	client2.connMu.Lock()
	client2.conn = conn
	client2.connMu.Unlock()
	setHealthySnapshot(client2, time.Now().UTC())
	snap2 := client2.CurrentHealthSnapshot(ctx)
	if !snap2.MaintenanceActive || snap2.MaintenanceSessionID != "maint-1" {
		t.Fatalf("expected maintenance preserved across restart, got %+v", snap2)
	}
	if dec := contracts.EvaluateHealthAvailability(snap2, time.Now().UTC(), DefaultTelemetryMaxAge); dec.Available || dec.Code != "MAINTENANCE_ACTIVE" {
		t.Fatalf("expected kiosk unavailable (MAINTENANCE_ACTIVE) after restart, got %+v", dec)
	}

	// 4. End without calibration or with wrong session ID must fail.
	client2.handleMaintenanceEndMessage(ctx, conn, wireMessage{
		Type: "maintenance_end", RequestID: "req-end-bad", MaintenanceSessionID: "maint-1",
	})
	if m, _ := st2.GetMaintenanceState(ctx); m.State != contracts.MaintenanceActive {
		t.Fatalf("expected maintenance_end rejected without post-start calibration, got %+v", m)
	}

	// 5. Bound calibration succeeds, wrong session end still rejected, matching session end transitions to RELEASE_PENDING (still blocked until release).
	sheets := 45
	client2.handleRefillMessage(ctx, conn, wireMessage{
		Type: "refill", RequestID: "req-refill-c2", MaintenanceSessionID: "maint-1", Sheets: &sheets,
	})
	client2.handleMaintenanceEndMessage(ctx, conn, wireMessage{
		Type: "maintenance_end", RequestID: "req-end-wrong", MaintenanceSessionID: "wrong-sess",
	})
	if m, _ := st2.GetMaintenanceState(ctx); m.State != contracts.MaintenanceActive {
		t.Fatalf("wrong session ID must not alter maintenance, got %+v", m)
	}

	client2.handleMaintenanceEndMessage(ctx, conn, wireMessage{
		Type: "maintenance_end", RequestID: "req-end-ok", MaintenanceSessionID: "maint-1",
	})
	if m, _ := st2.GetMaintenanceState(ctx); m.State != contracts.MaintenanceReleasePending || m.LastCompletedSessionID != "maint-1" {
		t.Fatalf("expected RELEASE_PENDING with completed evidence for maint-1, got %+v", m)
	}
	// Customer service and job admission MUST remain blocked during RELEASE_PENDING.
	if active, _ := client2.isMaintenanceActive(ctx); !active {
		t.Fatal("expected maintenance still active during RELEASE_PENDING")
	}

	// 6. Pi restart during RELEASE_PENDING retains interlock; stale telemetry blocks release; fresh telemetry + maintenance_release commits NONE.
	_ = st2.Close()
	st3, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen state.Open(3): %v", err)
	}
	defer st3.Close()
	client3, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-c2-pi", StateStore: st3, CUPSQueue: "HPTank",
		CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://192.168.1.50/ipp/print\n"), nil
			}
			return []byte(""), nil
		}),
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(3): %v", err)
	}
	client3.connMu.Lock()
	client3.conn = conn
	client3.connMu.Unlock()
	if m, _ := st3.GetMaintenanceState(ctx); m.State != contracts.MaintenanceReleasePending {
		t.Fatalf("expected RELEASE_PENDING preserved across Pi restart, got %+v", m)
	}

	// Stale telemetry at release commit time must reject and keep RELEASE_PENDING.
	setHealthySnapshot(client3, time.Now().UTC().Add(-20*time.Second))
	client3.handleMaintenanceReleaseMessage(ctx, conn, wireMessage{
		Type: "maintenance_release", RequestID: "req-rel-stale", MaintenanceSessionID: "maint-1",
	})
	if m, _ := st3.GetMaintenanceState(ctx); m.State != contracts.MaintenanceReleasePending {
		t.Fatalf("expected stale telemetry to block release commit, got %+v", m)
	}

	// Fresh telemetry + maintenance_release commits NONE, preserves completion evidence, and rejects delayed duplicate start for maint-1.
	setHealthySnapshot(client3, time.Now().UTC())
	client3.handleMaintenanceReleaseMessage(ctx, conn, wireMessage{
		Type: "maintenance_release", RequestID: "req-rel-ok", MaintenanceSessionID: "maint-1",
	})
	if m, _ := st3.GetMaintenanceState(ctx); m.State != contracts.MaintenanceNone || m.LastCompletedSessionID != "maint-1" {
		t.Fatalf("expected maintenance NONE with preserved LastCompletedSessionID, got %+v", m)
	}
	client3.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-dup-completed", MaintenanceSessionID: "maint-1", StartedBy: "attendant1",
	})
	if m, _ := st3.GetMaintenanceState(ctx); m.State != contracts.MaintenanceNone {
		t.Fatalf("delayed duplicate start for completed session must not reactivate, got %+v", m)
	}
}


func TestPackageC2_PiMaintenance_UnboundRefillQueueEvidenceAndNoRefundableFabrication(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "c2_pi_guards.db")

	st, err := openCalibratedTestStore(t, dbPath)
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	var ackMu sync.Mutex
	var acks []wireMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var m wireMessage
			if json.Unmarshal(data, &m) == nil {
				ackMu.Lock()
				acks = append(acks, m)
				ackMu.Unlock()
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	waitAck := func(wantLen int) wireMessage {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ackMu.Lock()
			if len(acks) >= wantLen {
				m := acks[wantLen-1]
				ackMu.Unlock()
				return m
			}
			ackMu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
		ackMu.Lock()
		defer ackMu.Unlock()
		t.Fatalf("timed out waiting for %d ack(s), got %+v", wantLen, acks)
		return wireMessage{}
	}

	// 1. Unconfigured CUPSQueue (without MockPrinter) must reject maintenance_start.
	noQueueClient, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-c2-noqueue", StateStore: st, PrinterAddr: "192.168.1.50:9100", CUPSQueue: "",
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient(noQueue): %v", err)
	}
	noQueueClient.connMu.Lock()
	noQueueClient.conn = conn
	noQueueClient.connMu.Unlock()
	setHealthySnapshot(noQueueClient, time.Now().UTC())
	noQueueClient.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-noqueue", MaintenanceSessionID: "maint-nq", StartedBy: "att1",
	})
	if m := waitAck(1); m.OK || !strings.Contains(m.Error, "CUPS queue is not configured") {
		t.Fatalf("expected unconfigured CUPS queue rejection, got %+v", m)
	}

	// 2. Activate maintenance on configured client, then verify unbound refill (no session ID) is rejected
	// and processJob does NOT fabricate FAILED_REFUNDABLE when blocked by maintenance.
	client, err := NewClient(ClientConfig{
		CloudURL: wsURL, KioskID: "kiosk-c2-guards", StateStore: st, CUPSQueue: "HPTank",
		CUPSRunner: withEmptyNativeIPPEvidence(func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "lpstat" && len(args) > 0 && args[0] == "-v" {
				return []byte("device for HPTank: ipp://192.168.1.50/ipp/print\n"), nil
			}
			return []byte(""), nil
		}),
		DownloadDir: tmpDir, IdleQRContent: "https://example.com/qr", ScreenSink: noopSink,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.connMu.Lock()
	client.conn = conn
	client.connMu.Unlock()
	setHealthySnapshot(client, time.Now().UTC())

	client.handleMaintenanceStartMessage(ctx, conn, wireMessage{
		Type: "maintenance_start", RequestID: "req-start", MaintenanceSessionID: "maint-g1", StartedBy: "att1",
	})
	if m := waitAck(2); !m.OK {
		t.Fatalf("expected maintenance_start OK, got %+v", m)
	}

	sheets := 50
	client.handleRefillMessage(ctx, conn, wireMessage{
		Type: "refill", RequestID: "req-refill-unbound", Sheets: &sheets,
	})
	if m := waitAck(3); m.OK || !strings.Contains(m.Error, "exact maintenance session ID required") {
		t.Fatalf("expected unbound refill rejected during active maintenance, got %+v", m)
	}

	// Verify processJob blocked by maintenance never emits or persists FAILED_REFUNDABLE.
	cmd := contracts.PrintJobCommand{
		JobID: "job-no-fab", OrderID: "ord-no-fab", KioskID: "kiosk-c2-guards", DisplayCode: "1234",
		DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
		TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
	}
	if err := st.SaveJob(ctx, cmd, contracts.JobStatusDispatched); err != nil {
		t.Fatalf("SaveJob: %v", err)
	}
	client.processJob(ctx, cmd)
	j, err := st.GetJob(ctx, "job-no-fab")
	if err != nil || j == nil || j.Status != contracts.JobStatusDispatched {
		t.Fatalf("expected job to remain DISPATCHED (never FAILED_REFUNDABLE) when blocked by maintenance, got %+v err=%v", j, err)
	}
}
