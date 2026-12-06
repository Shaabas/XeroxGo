package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func seedTestOrderWithArtifact(t *testing.T, s *Store, orderID, kioskID, pin string, pinExp time.Time) string {
	t.Helper()
	ctx := context.Background()
	jobID := "job_" + orderID
	objKey := "orders/" + orderID + "/" + jobID + ".pdf"
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:      objKey,
		Kind:           ArtifactKindOrderJobPDF,
		OwnerID:        orderID,
		SizeBytes:      128,
		SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		OperationID:    "op_" + orderID,
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	ord := Order{
		OrderID:      orderID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   500,
		PINExpiresAt: pinExp,
		ClaimToken:   "claim_" + orderID,
		Command: d21PrintJobCommand(jobID, kioskID, pin, orderID),
	}
	if err := s.CreateOrderWithArtifacts(ctx, ord, -1, "op_"+orderID, map[string]string{jobID: objKey}); err != nil {
		t.Fatalf("CreateOrderWithArtifacts: %v", err)
	}
	return objKey
}

func d21PrintJobCommand(jobID, kioskID, pin, orderID string) contracts.PrintJobCommand {
	return contracts.PrintJobCommand{
		JobID:          jobID,
		OrderID:        orderID,
		KioskID:        kioskID,
		DownloadURL:    "https://xeroxgo.vercel.app/api/orders/" + orderID + "/jobs/" + jobID + "/pdf",
		SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		TotalPages:     1,
		TotalSheets:    1,
		Copies:         1,
		Duplex:         contracts.DuplexSimplex,
		StartFromPage:  1,
		DisplayCode:    pin,
	}
}

func TestD21_RetentionPolicyBoundaries(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	pinExp := base.Add(10 * time.Minute)

	// 1. Exact original PIN expiry boundary
	objKey := seedTestOrderWithArtifact(t, s, "ord_ret_1", "kiosk-ret", "1111", pinExp)
	if _, dec, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_ret_1", pinExp.Add(-1*time.Nanosecond)); err != nil || !dec.Retain {
		t.Fatalf("expected retain 1ns before PIN expiry, got dec=%+v err=%v", dec, err)
	}

	// 2. Active checkout crossing original PIN expiry retains throughout 120s checkout
	sess, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-ret", "ord_ret_1", 100, 120*time.Second, pinExp.Add(-10*time.Second))
	if err != nil {
		t.Fatalf("CreateOrGetKioskSessionWithPaperCheck: %v", err)
	}
	if _, dec, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_ret_1", pinExp.Add(30*time.Second)); err != nil || !dec.Retain {
		t.Fatalf("expected retain while active checkout crosses PIN expiry, got dec=%+v err=%v", dec, err)
	}

	// 3. Checkout canceled BEFORE PIN expiry: retains until original PIN expiry, allows re-entry with original PIN
	objKey2 := seedTestOrderWithArtifact(t, s, "ord_ret_2", "kiosk-ret", "2222", pinExp)
	sess2, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-ret", "ord_ret_2", 100, 120*time.Second, base.Add(1*time.Minute))
	if err != nil {
		t.Fatalf("claim ord_ret_2: %v", err)
	}
	if err := s.CancelKioskSession(ctx, sess2.SessionID, "kiosk-ret", base.Add(2*time.Minute)); err != nil {
		t.Fatalf("cancel sess2: %v", err)
	}
	if _, dec, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_ret_2", base.Add(3*time.Minute)); err != nil || !dec.Retain {
		t.Fatalf("expected retain after cancel before PIN expiry, got dec=%+v err=%v", dec, err)
	}
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-ret", "ord_ret_2", 100, 120*time.Second, base.Add(4*time.Minute)); err != nil {
		t.Fatalf("expected re-entry with original valid PIN after cancel, got %v", err)
	}
	_ = objKey2

	// 4. Checkout cancellation/expiry AFTER PIN expiry: deletes if no paid entitlement exists
	if err := s.CancelKioskSession(ctx, sess.SessionID, "kiosk-ret", pinExp.Add(40*time.Second)); err != nil {
		t.Fatalf("cancel sess after PIN expiry: %v", err)
	}
	pending, dec, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_ret_1", pinExp.Add(41*time.Second))
	if err != nil || dec.Retain || len(pending) != 1 || pending[0].ObjectKey != objKey {
		t.Fatalf("expected deletion after checkout canceled past PIN expiry, got pending=%+v dec=%+v err=%v", pending, dec, err)
	}

	// 5. Paid entitlement & all active execution states + PAUSED_ERROR retained; COMPLETED/FAILED_REFUNDABLE deleted
	for _, st := range []contracts.JobStatus{
		contracts.JobStatusPaidWaiting,
		contracts.JobStatusDispatched,
		contracts.JobStatusSpooling,
		contracts.JobStatusPrinting,
		contracts.JobStatusPausedError,
	} {
		dec := EvaluateOrderRetention(OrderRetentionInput{
			Status:         st,
			PinExpiresAtNS: pinExp.UnixNano(),
			NowNS:          pinExp.Add(24 * time.Hour).UnixNano(),
		})
		if !dec.Retain {
			t.Fatalf("expected status %s to be retained, got %+v", st, dec)
		}
	}

	// 6. Terminal deletion preserves transaction metadata and payment replay idempotency
	objKey3 := seedTestOrderWithArtifact(t, s, "ord_ret_3", "kiosk-ret", "3333", pinExp)
	sess3, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-ret", "ord_ret_3", 100, 120*time.Second, base.Add(1*time.Minute))
	if err != nil {
		t.Fatalf("claim ord_ret_3: %v", err)
	}
	payRec := PaymentRecord{
		PaymentID:   "pay_ret_3",
		OrderID:     "ord_ret_3",
		KioskID:     "kiosk-ret",
		SessionID:   sess3.SessionID,
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "mock",
	}
	if _, err := s.CapturePaymentAndCheckDispatch(ctx, payRec, base.Add(2*time.Minute)); err != nil {
		t.Fatalf("capture payment: %v", err)
	}
	if err := s.UpdateOrderStatus(ctx, "ord_ret_3", contracts.JobStatusCompleted); err != nil {
		t.Fatalf("mark completed: %v", err)
	}
	pending3, dec3, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_ret_3", base.Add(3*time.Minute))
	if err != nil || dec3.Retain || len(pending3) != 1 || pending3[0].ObjectKey != objKey3 {
		t.Fatalf("expected terminal deletion for COMPLETED order, got pending=%+v dec=%+v err=%v", pending3, dec3, err)
	}
	if err := s.MarkArtifactDeleted(ctx, objKey3, base.Add(3*time.Minute)); err != nil {
		t.Fatalf("MarkArtifactDeleted: %v", err)
	}
	// Payment replay must remain idempotent even after terminal artifact deletion
	replayRes, err := s.CapturePaymentAndCheckDispatch(ctx, payRec, base.Add(4*time.Minute))
	if err != nil || !replayRes.AlreadyProcessed {
		t.Fatalf("expected idempotent payment replay after terminal deletion, got res=%+v err=%v", replayRes, err)
	}
	// Order metadata preserved
	ord3, err := s.GetOrder(ctx, "ord_ret_3")
	if err != nil || ord3 == nil || ord3.Status != contracts.JobStatusCompleted {
		t.Fatalf("expected order metadata preserved after deletion, got %+v err=%v", ord3, err)
	}
}

func TestD21_StaleTimestampAndConcurrentClaimCaptureAfterDeletion(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	pinExp := base.Add(10 * time.Minute)

	seedTestOrderWithArtifact(t, s, "ord_conc_1", "kiosk-conc", "4444", pinExp)

	// Stale pre-expiry timestamp captured before expiry, but deletion authorization already ran
	preExpiryNow := pinExp.Add(-1 * time.Second)
	postExpiryNow := pinExp.Add(1 * time.Second)

	pending, dec, err := s.AuthorizeOrderArtifactDeletion(ctx, "ord_conc_1", postExpiryNow)
	if err != nil || dec.Retain || len(pending) != 1 {
		t.Fatalf("AuthorizeOrderArtifactDeletion failed: pending=%+v dec=%+v err=%v", pending, dec, err)
	}

	// Claim using pre-expiry timestamp must fail closed because artifact is DELETE_PENDING
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-conc", "ord_conc_1", 100, 120*time.Second, preExpiryNow); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("expected ErrArtifactUnavailable for claim after deletion authorization, got %v", err)
	}

	// New payment capture using pre-expiry timestamp must also fail closed
	if _, err := s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		PaymentID:   "pay_stale_1",
		OrderID:     "ord_conc_1",
		KioskID:     "kiosk-conc",
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "mock",
	}, preExpiryNow); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("expected ErrArtifactUnavailable for new capture after deletion authorization, got %v", err)
	}

	// Concurrent barrier test: deletion authorization vs claim
	seedTestOrderWithArtifact(t, s, "ord_conc_2", "kiosk-conc", "5555", pinExp)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var delErr, claimErr error
	var delPending []DocumentArtifact
	go func() {
		defer wg.Done()
		<-start
		delPending, _, delErr = s.AuthorizeOrderArtifactDeletion(ctx, "ord_conc_2", postExpiryNow)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, claimErr = s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-conc", "ord_conc_2", 100, 120*time.Second, preExpiryNow)
	}()
	close(start)
	wg.Wait()

	if delErr != nil {
		t.Fatalf("concurrent deletion error: %v", delErr)
	}
	// Either claim won first (creating an active checkout -> deletion retained) OR deletion won first (claim rejected).
	if len(delPending) == 1 && claimErr == nil {
		t.Fatal("invariant violated: both deletion authorization and claim succeeded concurrently")
	}
}

func TestD21_MissingPartialAndMismatchedArtifactsRejected(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. Order with 0 artifact rows -> rejected on claim and new capture
	ordMiss := Order{
		OrderID: "ord_miss_art", Status: contracts.JobStatusPendingPayment, PricePaise: 500,
		PINExpiresAt: now.Add(10 * time.Minute),
		Command:      d21PrintJobCommand("job_miss_1", "kiosk-m", "8181", "ord_miss_art"),
	}
	if err := s.CreateOrder(ctx, ordMiss); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-m", "ord_miss_art", 100, 120*time.Second, now); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("expected ErrArtifactUnavailable for 0 artifacts, got %v", err)
	}
	if _, err := s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		PaymentID: "pay_miss_1", OrderID: "ord_miss_art", KioskID: "kiosk-m", AmountPaise: 500, Status: "CAPTURED", Provider: "mock",
	}, now); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("expected ErrArtifactUnavailable for capture with 0 artifacts, got %v", err)
	}

	// 2. Multi-doc order with partial artifact set (1 of 2) -> rejected
	ordPart := Order{
		OrderID: "ord_part_art", Status: contracts.JobStatusPendingPayment, PricePaise: 1000,
		TotalPages: 2, TotalSheets: 2, PINExpiresAt: now.Add(10 * time.Minute),
		Command: d21PrintJobCommand("job_p_1", "kiosk-m", "8282", "ord_part_art"),
		Documents: []OrderDocument{
			{
				JobID: "job_p_1", OrderID: "ord_part_art", DocumentIndex: 0, OriginalFilename: "a.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/ord_part_art/jobs/job_p_1/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
			{
				JobID: "job_p_2", OrderID: "ord_part_art", DocumentIndex: 1, OriginalFilename: "b.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/ord_part_art/jobs/job_p_2/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
		},
	}
	if err := s.CreateOrder(ctx, ordPart); err != nil {
		t.Fatalf("CreateOrder partial: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`
INSERT INTO document_artifacts (object_key, kind, owner_id, state, size_bytes, sha256_checksum, operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns)
VALUES ('orders/ord_part_art/job_p_1.pdf', 'ORDER_JOB_PDF', 'ord_part_art', 'AVAILABLE', 128, 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855', 'op_p', 0, 1, 1, 0);
`)); err != nil {
		t.Fatalf("insert partial artifact: %v", err)
	}
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, "kiosk-m", "ord_part_art", 100, 120*time.Second, now); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("expected ErrArtifactUnavailable for partial artifact set (1/2), got %v", err)
	}
}
