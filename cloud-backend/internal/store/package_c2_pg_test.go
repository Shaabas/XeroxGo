package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestPackageC2_DurableMaintenanceBlocksAllTransactionBoundaries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st := openTestStore(t)
	defer st.Close()

	now := time.Now().UTC()
	kioskID := fmt.Sprintf("kiosk-c2-tx-%d", now.UnixNano())
	if _, err := st.CreateKiosk(ctx, kioskID, "C2 TX Kiosk", "Floor 1", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	// Pre-create an unpaid order + session and a PAID_WAITING order (then complete them before starting maintenance).
	ordCapture := fmt.Sprintf("ord-c2-cap-%d", now.UnixNano())
	if err := createTestOrder(ctx, st, Order{
		OrderID: ordCapture,
		Command: contracts.PrintJobCommand{
			JobID: "job-" + ordCapture, OrderID: ordCapture, KioskID: kioskID, DisplayCode: "1111",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("a", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder(ordCapture): %v", err)
	}
	sessCap, err := st.CreateOrGetKioskSession(ctx, kioskID, ordCapture, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}

	// Start durable maintenance (cancels unpaid sessions; blocks new reservations/captures/dispatches).
	if err := st.CancelActiveUnpaidSessionsForKiosk(ctx, kioskID, now); err != nil {
		t.Fatalf("CancelActiveUnpaidSessionsForKiosk: %v", err)
	}
	if _, err := st.BeginMaintenanceStart(ctx, kioskID, "maint-tx-1", "op-tx-1", "admin", 10); err != nil {
		t.Fatalf("BeginMaintenanceStart: %v", err)
	}

	// 1. CreateOrder must fail with ErrMaintenanceConflict.
	if err := createTestOrder(ctx, st, Order{
		OrderID: "ord-blocked-create-" + kioskID,
		Command: contracts.PrintJobCommand{
			JobID: "job-blocked-create-" + kioskID, OrderID: "ord-blocked-create-" + kioskID, KioskID: kioskID, DisplayCode: "2222",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("b", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: now.Add(10 * time.Minute),
	}); !errors.Is(err, ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on CreateOrder, got %v", err)
	}

	// 2. CreateOrGetKioskSession must fail with ErrMaintenanceConflict.
	if _, err := st.CreateOrGetKioskSession(ctx, kioskID, ordCapture, 5*time.Minute, now); !errors.Is(err, ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on CreateOrGetKioskSession, got %v", err)
	}

	// 3. CapturePaymentAndCheckDispatch must fail with ErrMaintenanceConflict.
	if _, err := st.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		PaymentID:   "pay-" + ordCapture,
		OrderID:     ordCapture,
		KioskID:     kioskID,
		SessionID:   sessCap.SessionID,
		AmountPaise: 200,
		Status:      "CAPTURED",
		Provider:    "demo",
	}, now); !errors.Is(err, ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on CapturePaymentAndCheckDispatch, got %v", err)
	}

	// 4. ReleasePaidOrder must fail with ErrMaintenanceConflict.
	if _, err := st.ReleasePaidOrder(ctx, kioskID, ordCapture, sessCap.SessionID, now); !errors.Is(err, ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on ReleasePaidOrder, got %v", err)
	}

	// 5. AuthorizeAndMarkDispatchSent must fail with ErrMaintenanceConflict.
	if err := st.AuthorizeAndMarkDispatchSent(ctx, ordCapture, "job-"+ordCapture, kioskID, true, func() error {
		t.Fatal("sendFn must not run during maintenance")
		return nil
	}); !errors.Is(err, ErrMaintenanceConflict) {
		t.Fatalf("expected ErrMaintenanceConflict on AuthorizeAndMarkDispatchSent, got %v", err)
	}
}

func TestPackageC2_ConcurrentMaintenanceStartVsPaymentCapture(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st := openTestStore(t)
	defer st.Close()

	now := time.Now().UTC()
	kioskID := fmt.Sprintf("kiosk-c2-race-%d", now.UnixNano())
	if _, err := st.CreateKiosk(ctx, kioskID, "C2 Race Kiosk", "Floor 2", true); err != nil {
		t.Fatalf("CreateKiosk: %v", err)
	}

	ordID := fmt.Sprintf("ord-c2-race-%d", now.UnixNano())
	if err := createTestOrder(ctx, st, Order{
		OrderID: ordID,
		Command: contracts.PrintJobCommand{
			JobID: "job-" + ordID, OrderID: ordID, KioskID: kioskID, DisplayCode: "3333",
			DownloadURL: "http://127.0.0.1:1/a.pdf", SHA256Checksum: strings.Repeat("c", 64),
			TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, StartFromPage: 1,
		},
		Status: contracts.JobStatusPendingPayment, TotalPages: 1, TotalSheets: 1, PricePaise: 200,
		PINExpiresAt: now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	sess, err := st.CreateOrGetKioskSession(ctx, kioskID, ordID, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSession: %v", err)
	}

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var maintErr, capErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startGate
		_, maintErr = st.BeginMaintenanceStart(ctx, kioskID, "maint-race-1", "op-race-1", "att1", 10)
	}()
	go func() {
		defer wg.Done()
		<-startGate
		_, capErr = st.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
			PaymentID:   "pay-" + ordID,
			OrderID:     ordID,
			KioskID:     kioskID,
			SessionID:   sess.SessionID,
			AmountPaise: 200,
			Status:      "CAPTURED",
			Provider:    "demo",
		}, now)
	}()
	close(startGate)
	wg.Wait()

	// Both cannot succeed simultaneously: either maintenance blocks capture, or capture blocks maintenance.
	if maintErr == nil && capErr == nil {
		t.Fatalf("mutual exclusion violated: both BeginMaintenanceStart and CapturePaymentAndCheckDispatch succeeded")
	}
	if maintErr != nil && capErr != nil {
		t.Fatalf("unexpected dual failure: maintErr=%v capErr=%v", maintErr, capErr)
	}
}
