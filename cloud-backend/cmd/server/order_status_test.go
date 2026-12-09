package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func TestOrderStatusTracksAllDocumentsAndPersistedOrderState(t *testing.T) {
	app, db, _ := setupD21AppServer(t, nil)
	ctx := context.Background()
	const id = "ord_tracking"
	const kiosk = "kiosk_tracking"
	now := time.Now().UTC()
	order := store.Order{OrderID: id, Status: contracts.JobStatusPendingPayment, PricePaise: 1200, TotalPages: 5, TotalSheets: 4}
	order.PINExpiresAt = now.Add(-time.Minute)
	order.ClaimToken = "original-recovery-entitlement"
	order.Command = contracts.PrintJobCommand{JobID: "job_tracking_one", OrderID: id, KioskID: kiosk, DisplayCode: "0123", Copies: 1, TotalPages: 5, TotalSheets: 4, Duplex: contracts.DuplexSimplex, StartFromPage: 1, DownloadURL: "/test.pdf"}
	order.Documents = []store.OrderDocument{
		{JobID: "job_tracking_one", OrderID: id, DocumentIndex: 0, OriginalFilename: "first.pdf", PricePaise: 600, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex, DownloadURL: "/first.pdf", Status: contracts.JobStatusPaidWaiting},
		{JobID: "job_tracking_two", OrderID: id, DocumentIndex: 1, OriginalFilename: "second.pdf", PricePaise: 600, TotalPages: 3, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexLongEdge, DownloadURL: "/second.pdf", Status: contracts.JobStatusPaidWaiting},
	}
	if err := createTestOrderWithArtifacts(ctx, db, order); err != nil {
		t.Fatal(err)
	}
	read := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		app.handleOrderStatus(rec, httptest.NewRequest(http.MethodGet, "/api/orders/"+id+"/status", nil))
		return rec
	}
	check := func(status contracts.JobStatus, completed, pages, sheets int) store.OrderTrackingSnapshot {
		t.Helper()
		rec := read(id)
		var got store.OrderTrackingSnapshot
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatalf("status HTTP %d: %s", rec.Code, rec.Body)
		}
		if got.Status != status || got.CompletedDocuments != completed || got.TotalDocuments != 2 || got.TotalPages != 5 || got.TotalSheets != 4 ||
			got.PagesPrinted != pages || got.SheetsPrinted != sheets || !got.PINExpired || got.SecondsRemaining != 0 {
			t.Fatalf("unexpected snapshot: %+v", got)
		}
		return got
	}
	advance := func(job string, status contracts.JobStatus, pages, sheets int, reason string) {
		t.Helper()
		now = now.Add(time.Second)
		if err := db.UpdateJobProgress(ctx, contracts.JobProgressEvent{JobID: job, KioskID: kiosk, Status: status, PagesPrinted: pages, SheetsPrinted: sheets, ErrorReason: reason, Timestamp: now}); err != nil {
			t.Fatal(err)
		}
	}
	check(contracts.JobStatusPendingPayment, 0, 0, 0)
	if err := db.UpdateOrderStatus(ctx, id, contracts.JobStatusPaidWaiting); err != nil {
		t.Fatal(err)
	}
	check(contracts.JobStatusPaidWaiting, 0, 0, 0)
	advance("job_tracking_one", contracts.JobStatusCompleted, 2, 2, "")
	check(contracts.JobStatusPaidWaiting, 1, 2, 2)
	advance("job_tracking_two", contracts.JobStatusPrinting, 1, 1, "")
	check(contracts.JobStatusPrinting, 1, 3, 3)
	advance("job_tracking_two", contracts.JobStatusPausedError, 1, 1, "paper jam")
	paused := check(contracts.JobStatusPausedError, 1, 3, 3)
	if len(paused.DocumentFaults) != 1 || paused.DocumentFaults[0].DocumentIndex != 1 || paused.ErrorReason != "paper jam" {
		t.Fatalf("later document fault missing: %+v", paused)
	}
	advance("job_tracking_two", contracts.JobStatusCompleted, 3, 2, "")
	completed := check(contracts.JobStatusCompleted, 2, 5, 4)
	if !completed.CanStartNewOrder {
		t.Fatal("completed order must allow starting another order")
	}
	if len(completed.DocumentFaults) != 0 || completed.ErrorReason != "" {
		t.Fatalf("stale fault on complete order: %+v", completed)
	}
	persisted, err := db.GetOrder(ctx, id)
	if err != nil || persisted.ClaimToken != order.ClaimToken {
		t.Fatalf("status reads changed recovery entitlement: %+v %v", persisted, err)
	}
	if missing := read("missing"); missing.Code != 404 {
		t.Fatalf("missing order HTTP %d", missing.Code)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if failed := read(id); failed.Code != 503 {
		t.Fatalf("database failure HTTP %d", failed.Code)
	}
}

func TestOrderStatusReplacementAfterPINExpiry(t *testing.T) {
	for _, scenario := range []string{"no session", "canceled", "expired", "captured"} {
		t.Run(scenario, func(t *testing.T) {
			app, db, _ := newTestPINServer(t, "")
			ctx := context.Background()
			const orderID, kioskID = "ord_replacement", "kiosk_tracking"
			now := time.Now().UTC().Truncate(time.Second)
			db.SetNowFunc(func() time.Time { return now })
			pinExpiry := now.Add(time.Minute)
			order := createTestOrder(t, db, orderID, "job_replacement", kioskID, "0123", contracts.JobStatusPendingPayment, pinExpiry)
			check := func(status contracts.JobStatus, pinExpired, canReplace bool) {
				t.Helper()
				rec := httptest.NewRecorder()
				app.handleOrderStatus(rec, httptest.NewRequest(http.MethodGet, "/api/orders/"+orderID+"/status", nil))
				var got struct {
					Status           contracts.JobStatus `json:"status"`
					PINExpired       bool                `json:"pin_expired"`
					CanStartNewOrder *bool               `json:"can_start_new_order"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK ||
					got.Status != status || got.PINExpired != pinExpired || got.CanStartNewOrder == nil || *got.CanStartNewOrder != canReplace {
					t.Fatalf("at %s, want status %s, expired %t, replacement %t; got HTTP %d: %s", now, status, pinExpired, canReplace, rec.Code, rec.Body)
				}
			}

			check(contracts.JobStatusPendingPayment, false, false)
			if scenario == "no session" {
				now = pinExpiry
				check(contracts.JobStatusPendingPayment, true, true)
				return
			}
			session, err := db.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, orderID, 20, kioskCheckoutSessionDuration, now)
			if err != nil {
				t.Fatal(err)
			}
			if !session.ExpiresAt.After(pinExpiry) {
				t.Fatalf("session expiry %s must be after PIN expiry %s", session.ExpiresAt, pinExpiry)
			}
			now = pinExpiry
			check(contracts.JobStatusPendingPayment, true, false)

			switch scenario {
			case "canceled":
				if err := db.CancelKioskSession(ctx, session.SessionID, kioskID, now); err != nil {
					t.Fatal(err)
				}
				check(contracts.JobStatusPendingPayment, true, true)
			case "expired":
				now = session.ExpiresAt.Add(-time.Nanosecond)
				check(contracts.JobStatusPendingPayment, true, false)
				now = session.ExpiresAt
				check(contracts.JobStatusPendingPayment, true, true)
			case "captured":
				now = pinExpiry.Add(time.Second)
				capture, err := db.CapturePaymentAndCheckDispatch(ctx, store.PaymentRecord{
					PaymentID: "pay_replacement", OrderID: orderID, KioskID: kioskID, SessionID: session.SessionID,
					AmountPaise: order.PricePaise, Provider: "test_fixture", Status: "captured",
				}, now)
				if err != nil || !capture.DispatchEligible {
					t.Fatalf("valid checkout should accept payment after PIN expiry: %+v, %v", capture, err)
				}
				check(contracts.JobStatusDispatched, false, false)
			}
		})
	}
}
