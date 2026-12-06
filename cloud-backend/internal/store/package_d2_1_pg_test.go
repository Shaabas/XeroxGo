package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestD21_PG_CleanupVsClaimCaptureAndStaleTimestamps(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	kioskID := fmt.Sprintf("kiosk-pg-d21-%d", suffix)
	base := time.Now().UTC().Truncate(time.Second)
	pinExp := base.Add(10 * time.Minute)

	// 1. Concurrent cleanup vs claim under PG advisory locks (22616 -> 22615)
	ordID := fmt.Sprintf("ord_pg_conc_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordID, kioskID, "7171", pinExp)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var delPending []DocumentArtifact
	var delErr, claimErr error
	go func() {
		defer wg.Done()
		<-start
		delPending, _, delErr = s.AuthorizeOrderArtifactDeletion(ctx, ordID, pinExp.Add(1*time.Second))
	}()
	go func() {
		defer wg.Done()
		<-start
		_, claimErr = s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 100, 120*time.Second, pinExp.Add(-1*time.Second))
	}()
	close(start)
	wg.Wait()

	if delErr != nil {
		t.Fatalf("PG AuthorizeOrderArtifactDeletion error: %v", delErr)
	}
	if len(delPending) == 1 && claimErr == nil {
		t.Fatal("PG invariant violated: both deletion authorization and claim succeeded concurrently")
	}

	// 1b. Concurrent cleanup vs payment capture under PG advisory lock (22616)
	ordCap := fmt.Sprintf("ord_pg_cap_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordCap, kioskID, "7172", pinExp)
	startCap := make(chan struct{})
	var wgCap sync.WaitGroup
	wgCap.Add(2)
	var capDelPending []DocumentArtifact
	var capDelErr, capPayErr error
	go func() {
		defer wgCap.Done()
		<-startCap
		capDelPending, _, capDelErr = s.AuthorizeOrderArtifactDeletion(ctx, ordCap, pinExp.Add(1*time.Second))
	}()
	go func() {
		defer wgCap.Done()
		<-startCap
		_, capPayErr = s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
			PaymentID:   fmt.Sprintf("pay_pg_conc_%d", suffix),
			OrderID:     ordCap,
			KioskID:     kioskID,
			AmountPaise: 500,
			Status:      "CAPTURED",
			Provider:    "mock",
		}, pinExp.Add(-1*time.Second))
	}()
	close(startCap)
	wgCap.Wait()
	if capDelErr != nil {
		t.Fatalf("PG AuthorizeOrderArtifactDeletion(ordCap) error: %v", capDelErr)
	}
	if len(capDelPending) == 1 && capPayErr == nil {
		t.Fatal("PG invariant violated: both deletion authorization and payment capture succeeded concurrently")
	}

	// 1c. Authoritative post-lock expiry check under PG lock contention (even when cleanup has NOT yet executed):
	// An operation arriving before expiry that blocks on lock 22616 must be rejected when time advances past expiry.
	var clockMu sync.Mutex
	clockNow := base
	s.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})
	defer s.SetNowFunc(nil)

	ordLock := fmt.Sprintf("ord_pg_lockexp_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordLock, kioskID, "7173", pinExp)

	ordCapLock := fmt.Sprintf("ord_pg_caplock_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordCapLock, kioskID, "7174", pinExp)
	capSess, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordCapLock, 100, 30*time.Second, base)
	if err != nil {
		t.Fatalf("CreateOrGetKioskSessionWithPaperCheck(ordCapLock): %v", err)
	}

	lockTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx lock holder: %v", err)
	}
	if _, err := lockTx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22616, hashtext($1));", ordLock); err != nil {
		_ = lockTx.Rollback()
		t.Fatalf("acquire lock 22616(ordLock): %v", err)
	}
	if _, err := lockTx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22616, hashtext($1));", ordCapLock); err != nil {
		_ = lockTx.Rollback()
		t.Fatalf("acquire lock 22616(ordCapLock): %v", err)
	}

	// Launch session claim AND checkout payment capture while clockNow is BEFORE expiry; both block on lock 22616.
	var wgLock sync.WaitGroup
	wgLock.Add(2)
	var sessLockErr, payLockErr error
	go func() {
		defer wgLock.Done()
		_, sessLockErr = s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordLock, 100, 120*time.Second, base)
	}()
	go func() {
		defer wgLock.Done()
		_, payLockErr = s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
			PaymentID:   fmt.Sprintf("pay_pg_lockexp_%d", suffix),
			OrderID:     ordCapLock,
			KioskID:     kioskID,
			SessionID:   capSess.SessionID,
			AmountPaise: 500,
			Status:      "CAPTURED",
			Provider:    "mock",
		}, base)
	}()

	time.Sleep(100 * time.Millisecond)
	clockMu.Lock()
	clockNow = pinExp.Add(1 * time.Second) // past both ordLock.PINExpiresAt and capSess.ExpiresAt
	clockMu.Unlock()
	if err := lockTx.Commit(); err != nil {
		t.Fatalf("commit lock holder: %v", err)
	}
	wgLock.Wait()

	if !errors.Is(sessLockErr, ErrOrderExpired) {
		t.Fatalf("PG expected ErrOrderExpired for post-lock expired session claim (cleanup not run), got %v", sessLockErr)
	}
	if !errors.Is(payLockErr, ErrSessionExpired) {
		t.Fatalf("PG expected ErrSessionExpired for post-lock expired checkout payment capture (cleanup not run), got %v", payLockErr)
	}
	s.SetNowFunc(nil)

	// 2. Isolate scenario with explicit clock state:
	//    - Beyond PIN expiry: ErrOrderExpired takes precedence over artifact availability.
	//    - Pre-expiry clock after deletion authorization: DELETE_PENDING artifact guard rejects claim and capture with ErrArtifactUnavailable.
	ordStale := fmt.Sprintf("ord_pg_stale_%d", suffix)
	seedTestOrderWithArtifact(t, s, ordStale, kioskID, "7272", pinExp)

	clockMu.Lock()
	clockNow = pinExp.Add(1 * time.Second)
	clockMu.Unlock()
	s.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	})

	pending, _, err := s.AuthorizeOrderArtifactDeletion(ctx, ordStale, pinExp.Add(1*time.Second))
	if err != nil || len(pending) != 1 {
		t.Fatalf("PG AuthorizeOrderArtifactDeletion(ordStale) failed: pending=%d err=%v", len(pending), err)
	}
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordStale, 100, 120*time.Second, pinExp.Add(-5*time.Second)); !errors.Is(err, ErrOrderExpired) {
		t.Fatalf("PG expected ErrOrderExpired precedence when clock is past PIN expiry, got %v", err)
	}

	clockMu.Lock()
	clockNow = pinExp.Add(-5 * time.Second)
	clockMu.Unlock()
	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordStale, 100, 120*time.Second, pinExp.Add(-5*time.Second)); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for DELETE_PENDING artifact claim before expiry, got %v", err)
	}
	if _, err := s.CapturePaymentAndCheckDispatch(ctx, PaymentRecord{
		PaymentID:   fmt.Sprintf("pay_pg_stale_%d", suffix),
		OrderID:     ordStale,
		KioskID:     kioskID,
		AmountPaise: 500,
		Status:      "CAPTURED",
		Provider:    "mock",
	}, pinExp.Add(-5*time.Second)); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for DELETE_PENDING artifact capture before expiry, got %v", err)
	}
	s.SetNowFunc(nil)
}

func TestD21_PG_MissingAndPartialArtifactSetsRejected(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	kioskID := fmt.Sprintf("kiosk-pg-part-%d", suffix)
	now := time.Now().UTC()

	// Order with 2 documents, but only 1 artifact registered (partial artifact set)
	ordID := fmt.Sprintf("ord_pg_partial_%d", suffix)
	job1 := "job_pg_1_" + ordID
	job2 := "job_pg_2_" + ordID
	ord := Order{
		OrderID:      ordID,
		Status:       contracts.JobStatusPendingPayment,
		PricePaise:   1000,
		TotalPages:   2,
		TotalSheets:  2,
		PINExpiresAt: now.Add(10 * time.Minute),
		Command:      d21PrintJobCommand(job1, kioskID, "7373", ordID),
		Documents: []OrderDocument{
			{
				JobID: job1, OrderID: ordID, DocumentIndex: 0, OriginalFilename: "a.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/" + ordID + "/jobs/" + job1 + "/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
			{
				JobID: job2, OrderID: ordID, DocumentIndex: 1, OriginalFilename: "b.pdf",
				DownloadURL: "https://xeroxgo.vercel.app/api/orders/" + ordID + "/jobs/" + job2 + "/pdf",
				SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex, PricePaise: 500,
			},
		},
	}
	if err := s.CreateOrder(ctx, ord); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	// Seed only job1 artifact (missing job2)
	key1 := fmt.Sprintf("orders/%s/%s.pdf", ordID, job1)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: key1, Kind: ArtifactKindOrderJobPDF, OwnerID: ordID,
		SizeBytes: 128, SHA256Checksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", OperationID: "op_p1",
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE document_artifacts SET state = ? WHERE object_key = ?`), ArtifactStateAvailable, key1); err != nil {
		t.Fatalf("publish partial artifact: %v", err)
	}

	if _, err := s.CreateOrGetKioskSessionWithPaperCheck(ctx, kioskID, ordID, 100, 120*time.Second, now); !errors.Is(err, ErrArtifactUnavailable) {
		t.Fatalf("PG expected ErrArtifactUnavailable for partial artifact set, got %v", err)
	}
}

func TestD21_PG_ConversionClaimCompletionAndCleanupCoordination(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()
	now := time.Now().UTC()

	convID := fmt.Sprintf("conv_pg_%d", suffix)
	srcKey := fmt.Sprintf("conversions/%s/source", convID)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: srcKey, Kind: ArtifactKindConversionSource, OwnerID: convID,
		SizeBytes: 100, SHA256Checksum: "abc", OperationID: "op_pg_c",
	}); err != nil {
		t.Fatalf("StageArtifact source: %v", err)
	}
	if err := s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID: convID, Token: "tok_pg", OriginalFilename: "doc.docx", FileSize: 100,
		SourceObjectKey: srcKey, CreatedAt: now, ExpiresAt: now.Add(1 * time.Hour),
	}, "op_pg_c"); err != nil {
		t.Fatalf("CreateConversionWithArtifact: %v", err)
	}

	att, err := s.ClaimNextConversionAttempt(ctx, "att_pg_1", 4*time.Minute, now)
	if err != nil || att == nil || att.AttemptID != "att_pg_1" {
		t.Fatalf("PG ClaimNextConversionAttempt failed: att=%+v err=%v", att, err)
	}

	resKey := fmt.Sprintf("conversions/%s/att_pg_1.pdf", convID)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: resKey, Kind: ArtifactKindConversionResult, OwnerID: convID,
		SizeBytes: 200, SHA256Checksum: "def", OperationID: "att_pg_1", LeaseExpiresAt: att.LeaseExpiresAt,
	}); err != nil {
		t.Fatalf("StageArtifact result: %v", err)
	}
	if err := s.CompleteConversionAttempt(ctx, convID, "att_pg_1", resKey, now.Add(10*time.Second)); err != nil {
		t.Fatalf("PG CompleteConversionAttempt failed: %v", err)
	}

	// Concurrent completion vs expired-conversion cleanup under queue lock (22617)
	convConc := fmt.Sprintf("conv_pg_conc_%d", suffix)
	srcConc := fmt.Sprintf("conversions/%s/source", convConc)
	resConc := fmt.Sprintf("conversions/%s/att_conc.pdf", convConc)
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: srcConc, Kind: ArtifactKindConversionSource, OwnerID: convConc,
		SizeBytes: 100, SHA256Checksum: "abc", OperationID: "op_pg_cc",
	}); err != nil {
		t.Fatalf("StageArtifact srcConc: %v", err)
	}
	if err := s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID: convConc, Token: "tok_pg_cc", OriginalFilename: "conc.docx", FileSize: 100,
		SourceObjectKey: srcConc, CreatedAt: now, ExpiresAt: now.Add(1 * time.Minute),
	}, "op_pg_cc"); err != nil {
		t.Fatalf("CreateConversionWithArtifact(convConc): %v", err)
	}
	attConc, err := s.ClaimNextConversionAttempt(ctx, "att_conc", 4*time.Minute, now)
	if err != nil || attConc == nil {
		t.Fatalf("PG ClaimNextConversionAttempt(convConc): att=%+v err=%v", attConc, err)
	}
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: resConc, Kind: ArtifactKindConversionResult, OwnerID: convConc,
		SizeBytes: 200, SHA256Checksum: "def", OperationID: "att_conc", LeaseExpiresAt: attConc.LeaseExpiresAt,
	}); err != nil {
		t.Fatalf("StageArtifact resConc: %v", err)
	}

	var convClockMu sync.Mutex
	initialConvTime := now.Add(10 * time.Second)
	convNow := initialConvTime
	s.SetNowFunc(func() time.Time {
		convClockMu.Lock()
		defer convClockMu.Unlock()
		return convNow
	})
	defer s.SetNowFunc(nil)

	qLockTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx queue lock: %v", err)
	}
	if _, err := qLockTx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext('conversion_queue'));"); err != nil {
		_ = qLockTx.Rollback()
		t.Fatalf("acquire lock 22617: %v", err)
	}

	var wgConv sync.WaitGroup
	wgConv.Add(2)
	var compErr, cleanErr error
	var cleanCount int
	go func() {
		defer wgConv.Done()
		compErr = s.CompleteConversionAttempt(ctx, convConc, "att_conc", resConc, initialConvTime)
	}()
	go func() {
		defer wgConv.Done()
		cleanCount, cleanErr = s.AuthorizeExpiredConversionsCleanup(ctx, now.Add(2*time.Hour))
	}()
	time.Sleep(100 * time.Millisecond)
	convClockMu.Lock()
	convNow = now.Add(2 * time.Minute) // past convConc.ExpiresAt
	convClockMu.Unlock()
	if err := qLockTx.Commit(); err != nil {
		t.Fatalf("commit queue lock: %v", err)
	}
	wgConv.Wait()

	if cleanErr != nil {
		t.Fatalf("PG AuthorizeExpiredConversionsCleanup error: %v", cleanErr)
	}
	if !errors.Is(compErr, ErrConversionFenced) {
		t.Fatalf("PG expected ErrConversionFenced when completion contends past expiry, got %v", compErr)
	}
	if cleanCount < 1 {
		t.Fatalf("PG expected expired conversion cleanup count >= 1, got %d", cleanCount)
	}

	// Advance authoritative clock past convID.ExpiresAt (now + 1h) before final cleanup assertion.
	convClockMu.Lock()
	convNow = now.Add(2 * time.Hour)
	convClockMu.Unlock()

	cleaned, err := s.AuthorizeExpiredConversionsCleanup(ctx, now.Add(2*time.Hour))
	if err != nil || cleaned < 1 {
		t.Fatalf("PG AuthorizeExpiredConversionsCleanup(convID) failed: cleaned=%d err=%v", cleaned, err)
	}
	resArt, err := s.GetArtifact(ctx, resKey)
	if err != nil || resArt == nil || resArt.State != ArtifactStateDeletePending {
		t.Fatalf("PG expected result artifact DELETE_PENDING after expired cleanup, got %+v err=%v", resArt, err)
	}
}
