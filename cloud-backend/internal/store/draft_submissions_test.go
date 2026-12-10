package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestDraftSubmissionFinalizeTransaction(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "submit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testDraftSubmissionFinalize(t, s)
}

func TestPostgresDraftSubmissionFinalizeTransaction(t *testing.T) {
	testDraftSubmissionFinalize(t, getTestPostgresStore(t))
}

func testDraftSubmissionFinalize(t *testing.T, s *Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	suffix := fmt.Sprint(now.UnixNano())
	draftID, docID, attemptID := "dft_"+suffix, "doc_"+suffix, "att_"+suffix
	sum := strings.Repeat("b", 64)
	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+suffix, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	doc := DraftDocument{ID: docID, DraftID: draftID, OriginalFilename: "source.pdf", ExpectedSizeBytes: 1024, ExpectedSHA256: sum, CurrentAttemptID: attemptID, ObjectKey: "drafts/" + draftID + "/" + docID + "/" + attemptID + "/source"}
	if err := s.CreateDraftDocumentAndAttempt(ctx, doc, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, docID, attemptID, now); err != nil {
		t.Fatal(err)
	}
	const worker = "submission-fixture-worker"
	claimed, err := s.ClaimNextDraftVerification(ctx, worker, time.Minute, now)
	if err != nil || claimed == nil || claimed.ID != docID {
		t.Fatalf("claim source: %+v %v", claimed, err)
	}
	if err := s.PublishVerifiedDraftSource(ctx, draftID, docID, attemptID, worker, 1024, sum, now,
		DraftSourcePDF{Key: doc.ObjectKey, Size: 1024, SHA: sum, Pages: 1}); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		sub *DraftSubmission
		err error
	}
	results := make(chan outcome, 2)
	for _, key := range []string{"one", "two"} {
		go func() {
			sub, err := s.SubmitDraft(ctx, DraftSubmission{ID: "sub_" + key + suffix, DraftID: draftID, Key: key, Payload: "{}", Documents: []string{docID}})
			results <- outcome{sub, err}
		}()
	}
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, ErrDraftSubmissionConflict) {
		t.Fatalf("concurrent admission: %v, %v", winner.err, loser.err)
	}
	sub := winner.sub

	if _, err = s.db.ExecContext(ctx, s.rebind("UPDATE draft_submissions SET lease=?,lease_until_ns=? WHERE id=?"), "current", now.Add(time.Hour).UnixNano(), sub.ID); err != nil {
		t.Fatal(err)
	}
	sub.Lease = "old"
	orderID, jobID, kioskID := "ord_"+suffix, "job_"+suffix, "kiosk_"+suffix
	src, err := s.GetDraftSourcePDF(ctx, draftID, docID)
	if err != nil {
		t.Fatal(err)
	}
	key := src.Key
	order := Order{OrderID: orderID, Status: contracts.JobStatusPendingPayment, PINExpiresAt: now.Add(10 * time.Minute), TotalPages: 1, TotalSheets: 1, ClaimToken: "claim_" + suffix,
		Command:   contracts.PrintJobCommand{OrderID: orderID, JobID: jobID, KioskID: kioskID, DisplayCode: "1000", Copies: 1, StartFromPage: 1, TotalPages: 1, TotalSheets: 1, Duplex: contracts.DuplexSimplex},
		Documents: []OrderDocument{{OrderID: orderID, JobID: jobID, OriginalFilename: "source.pdf", DownloadURL: "/print.pdf", ObjectKey: key, SHA256Checksum: sum, SourcePageCount: 1, TotalPages: 1, TotalSheets: 1, Copies: 1, Duplex: contracts.DuplexSimplex}}}
	keys := map[string]string{jobID: key}
	assertRollback := func() {
		t.Helper()
		var count int
		for _, query := range []string{"SELECT COUNT(*) FROM orders WHERE order_id=?", "SELECT COUNT(*) FROM pin_reservations WHERE order_id=?"} {
			if err := s.db.QueryRowContext(ctx, s.rebind(query), orderID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("rollback count %d: %v", count, err)
			}
		}
		artifact, err := s.GetArtifact(ctx, key)
		if err != nil || artifact != nil {
			t.Fatalf("expected no order artifact after rollback, got %+v: %v", artifact, err)
		}
		att, err := s.GetDraftAttemptByObjectKey(ctx, key)
		if err != nil || att == nil || att.State == DraftAttemptStateTransferred {
			t.Fatalf("expected non-transferred attempt after rollback, got %+v: %v", att, err)
		}
	}
	if err = s.FinalizeDraftSubmission(ctx, sub, order, 1, "op", keys, 10*time.Minute); !errors.Is(err, ErrDraftSubmissionConflict) {
		t.Fatalf("stale finalization: %v", err)
	}
	assertRollback()
	sub.Lease = "current"
	if err = s.FinalizeDraftSubmission(ctx, sub, order, 0, "op", keys, 10*time.Minute); !errors.Is(err, ErrInsufficientPaper) {
		t.Fatalf("stock finalization: %v", err)
	}
	assertRollback()
	if err = s.FinalizeDraftSubmission(ctx, sub, order, 1, "op", map[string]string{jobID: key + ".missing"}, 10*time.Minute); !errors.Is(err, ErrDraftSubmissionConflict) {
		t.Fatalf("mismatched key finalization: %v", err)
	}
	assertRollback()
	s.SetNowFunc(func() time.Time { return now.Add(time.Hour) })
	if err = s.FinalizeDraftSubmission(ctx, sub, order, 1, "op", keys, 10*time.Minute); !errors.Is(err, ErrDraftExpired) {
		t.Fatalf("expired draft finalization: %v", err)
	}
	s.SetNowFunc(nil)
	assertRollback()
	if err = s.RevokeDraftDocument(ctx, draftID, docID, now); err != nil {
		t.Fatal(err)
	}
	if err = s.FinalizeDraftSubmission(ctx, sub, order, 1, "op", keys, 10*time.Minute); !errors.Is(err, ErrDraftSubmissionConflict) {
		t.Fatalf("revoked finalization: %v", err)
	}
	assertRollback()
}

func TestPhase2C_StoreTransferValidationRollbackHorizonAndConcurrency(t *testing.T) {
	ctx := context.Background()
	s, cleanup := openConcurrencyTestStore(t, "phase2c")
	defer cleanup()

	now := time.Now().UTC()
	sum1 := strings.Repeat("a", 64)
	sum2 := strings.Repeat("b", 64)
	suffix := fmt.Sprintf("%d", now.UnixNano())

	setupVerifiedPair := func(tag string) (draftID, doc1, doc2, key1, key2 string, sub *DraftSubmission) {
		draftID = "dft_" + tag + "_" + suffix
		doc1 = "doc1_" + tag + "_" + suffix
		doc2 = "doc2_" + tag + "_" + suffix
		att1 := "att1_" + tag + "_" + suffix
		att2 := "att2_" + tag + "_" + suffix
		key1 = "drafts/" + draftID + "/" + doc1 + "/" + att1 + "/source"
		key2Orig := "drafts/" + draftID + "/" + doc2 + "/" + att2 + "/source"
		key2 = "conversions/" + doc2 + "/result.pdf"

		if _, err := s.CreateCustomerDraft(ctx, draftID, "owner_"+tag, now, now.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
			ID: doc1, DraftID: draftID, OriginalFilename: "one.pdf", ContentType: "application/pdf",
			ExpectedSizeBytes: 1024, ExpectedSHA256: sum1, CurrentAttemptID: att1, ObjectKey: key1,
			CleanupHorizonAt: now.Add(24 * time.Hour),
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, doc1, att1, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimNextDraftVerification(ctx, "lease1_"+tag, time.Minute, now); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishVerifiedDraftSource(ctx, draftID, doc1, att1, "lease1_"+tag, 1024, sum1, now, DraftSourcePDF{
			Key: key1, Size: 1024, SHA: sum1, Pages: 2,
		}); err != nil {
			t.Fatal(err)
		}

		if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
			ID: doc2, DraftID: draftID, OriginalFilename: "two.docx", ContentType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			ExpectedSizeBytes: 512, ExpectedSHA256: sum2, CurrentAttemptID: att2, ObjectKey: key2Orig,
			CleanupHorizonAt: now.Add(24 * time.Hour),
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, doc2, att2, now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimNextDraftVerification(ctx, "lease2_"+tag, time.Minute, now); err != nil {
			t.Fatal(err)
		}
		if err := s.StageArtifact(ctx, DocumentArtifact{
			ObjectKey: key2, Kind: ArtifactKindConversionResult, OwnerID: doc2,
			SizeBytes: 2048, SHA256Checksum: sum2, OperationID: "lease2_" + tag, LeaseExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishVerifiedDraftSource(ctx, draftID, doc2, att2, "lease2_"+tag, 512, sum2, now, DraftSourcePDF{
			Key: key2, Size: 2048, SHA: sum2, Pages: 3,
		}); err != nil {
			t.Fatal(err)
		}

		var err error
		sub, err = s.SubmitDraft(ctx, DraftSubmission{
			ID: "sub_" + tag + "_" + suffix, DraftID: draftID, Key: "k_" + tag, Payload: "{}", Documents: []string{doc1, doc2},
		})
		if err != nil {
			t.Fatal(err)
		}
		sub, err = s.ClaimDraftSubmission(ctx, "sub_lease_"+tag, time.Minute)
		if err != nil || sub == nil {
			t.Fatalf("claim sub: %+v %v", sub, err)
		}
		return draftID, doc1, doc2, key1, key2, sub
	}

	// 1. Original source metadata mismatch + non-VERIFIED_SOURCE attempt + second-doc rollback
	draftA, doc1A, doc2A, key1A, key2A, subA := setupVerifiedPair("meta")
	ordA := Order{
		OrderID: "ord_meta_" + suffix, Status: contracts.JobStatusPendingPayment, TotalPages: 5, TotalSheets: 5, ClaimToken: "tok_meta_" + suffix,
		Command: contracts.PrintJobCommand{OrderID: "ord_meta_" + suffix, JobID: "j1_" + suffix, KioskID: "k_test", DisplayCode: "1111", Copies: 1, StartFromPage: 1, TotalPages: 5, TotalSheets: 5, Duplex: contracts.DuplexSimplex},
		Documents: []OrderDocument{
			{OrderID: "ord_meta_" + suffix, JobID: "j1_" + suffix, DocumentIndex: 0, OriginalFilename: "one.pdf", DownloadURL: "/1.pdf", ObjectKey: key1A, SHA256Checksum: sum1, SourcePageCount: 2, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex},
			{OrderID: "ord_meta_" + suffix, JobID: "j2_" + suffix, DocumentIndex: 1, OriginalFilename: "two.docx", DownloadURL: "/2.pdf", ObjectKey: key2A, SHA256Checksum: sum2, SourcePageCount: 3, TotalPages: 3, TotalSheets: 3, Copies: 1, Duplex: contracts.DuplexSimplex},
		},
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("UPDATE draft_documents SET actual_size_bytes = 999 WHERE id = ?"), doc1A); err != nil {
		t.Fatal(err)
	}
	if err := s.FinalizeDraftSubmission(ctx, subA, ordA, 10, "op_meta_1", nil, 10*time.Minute); !errors.Is(err, ErrDraftSubmissionConflict) {
		t.Fatalf("expected conflict on actual_size_bytes mismatch, got: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("UPDATE draft_documents SET actual_size_bytes = 1024 WHERE id = ?"), doc1A); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("UPDATE document_artifacts SET state = ? WHERE object_key = ?"), ArtifactStateDeletePending, key2A); err != nil {
		t.Fatal(err)
	}
	if err := s.FinalizeDraftSubmission(ctx, subA, ordA, 10, "op_meta_2", nil, 10*time.Minute); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict on doc2 failure, got: %v", err)
	}
	if att1, _ := s.GetDraftAttemptByObjectKey(ctx, key1A); att1 == nil || att1.State != DraftDocStateVerifiedSource {
		t.Fatalf("doc1 attempt must remain VERIFIED_SOURCE after doc2 rollback, got: %+v", att1)
	}
	if art1, _ := s.GetArtifact(ctx, key1A); art1 != nil {
		t.Fatalf("doc1 artifact must not exist after doc2 rollback, got: %+v", art1)
	}
	_ = doc2A
	_ = draftA

	// 2. Concurrent RevokeCustomerDraft vs FinalizeDraftSubmission (deterministic barrier)
	draftB, _, _, key1B, key2B, subB := setupVerifiedPair("race")
	ordB := Order{
		OrderID: "ord_race_" + suffix, Status: contracts.JobStatusPendingPayment, TotalPages: 5, TotalSheets: 5, ClaimToken: "tok_race_" + suffix,
		Command: contracts.PrintJobCommand{OrderID: "ord_race_" + suffix, JobID: "j1r_" + suffix, KioskID: "k_test", DisplayCode: "2222", Copies: 1, StartFromPage: 1, TotalPages: 5, TotalSheets: 5, Duplex: contracts.DuplexSimplex},
		Documents: []OrderDocument{
			{OrderID: "ord_race_" + suffix, JobID: "j1r_" + suffix, DocumentIndex: 0, OriginalFilename: "one.pdf", DownloadURL: "/1.pdf", ObjectKey: key1B, SHA256Checksum: sum1, SourcePageCount: 2, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex},
			{OrderID: "ord_race_" + suffix, JobID: "j2r_" + suffix, DocumentIndex: 1, OriginalFilename: "two.docx", DownloadURL: "/2.pdf", ObjectKey: key2B, SHA256Checksum: sum2, SourcePageCount: 3, TotalPages: 3, TotalSheets: 3, Copies: 1, Duplex: contracts.DuplexSimplex},
		},
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var finErr, revErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		finErr = s.FinalizeDraftSubmission(ctx, subB, ordB, 10, "op_race", nil, 10*time.Minute)
	}()
	go func() {
		defer wg.Done()
		<-start
		revErr = s.RevokeCustomerDraft(ctx, draftB, now)
	}()
	close(start)
	wg.Wait()
	if revErr != nil {
		t.Fatalf("RevokeCustomerDraft unexpected error: %v", revErr)
	}
	if finErr == nil {
		if att, _ := s.GetDraftAttemptByObjectKey(ctx, key1B); att == nil || att.State != DraftAttemptStateTransferred {
			t.Fatalf("expected TRANSFERRED after finalize win, got %+v", att)
		}
		if art, _ := s.GetArtifact(ctx, key1B); art == nil || art.State != ArtifactStateAvailable {
			t.Fatalf("expected AVAILABLE artifact after finalize win, got %+v", art)
		}
	} else {
		if ord, _ := s.GetOrder(ctx, ordB.OrderID); ord != nil {
			t.Fatalf("order must not exist when revoke wins, got %+v", ord)
		}
		if art, _ := s.GetArtifact(ctx, key1B); art != nil {
			t.Fatalf("artifact must not exist when revoke wins, got %+v", art)
		}
	}

	// 3. Order retention before vs after upload cleanup horizon + idempotent MarkArtifactDeleted
	_, _, _, key1C, key2C, subC := setupVerifiedPair("hor")
	ordC := Order{
		OrderID: "ord_hor_" + suffix, Status: contracts.JobStatusPendingPayment, TotalPages: 5, TotalSheets: 5, ClaimToken: "tok_hor_" + suffix,
		Command: contracts.PrintJobCommand{OrderID: "ord_hor_" + suffix, JobID: "j1h_" + suffix, KioskID: "k_test", DisplayCode: "3333", Copies: 1, StartFromPage: 1, TotalPages: 5, TotalSheets: 5, Duplex: contracts.DuplexSimplex},
		Documents: []OrderDocument{
			{OrderID: "ord_hor_" + suffix, JobID: "j1h_" + suffix, DocumentIndex: 0, OriginalFilename: "one.pdf", DownloadURL: "/1.pdf", ObjectKey: key1C, SHA256Checksum: sum1, SourcePageCount: 2, TotalPages: 2, TotalSheets: 2, Copies: 1, Duplex: contracts.DuplexSimplex},
			{OrderID: "ord_hor_" + suffix, JobID: "j2h_" + suffix, DocumentIndex: 1, OriginalFilename: "two.docx", DownloadURL: "/2.pdf", ObjectKey: key2C, SHA256Checksum: sum2, SourcePageCount: 3, TotalPages: 3, TotalSheets: 3, Copies: 1, Duplex: contracts.DuplexSimplex},
		},
	}
	if err := s.FinalizeDraftSubmission(ctx, subC, ordC, 10, "op_hor", nil, 10*time.Minute); err != nil {
		t.Fatalf("finalize ordC: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("UPDATE orders SET status = ? WHERE order_id = ?"), string(contracts.JobStatusCompleted), ordC.OrderID); err != nil {
		t.Fatal(err)
	}
	beforeHorizon := now.Add(1 * time.Hour)
	dueBefore, decBefore, err := s.AuthorizeOrderArtifactDeletion(ctx, ordC.OrderID, beforeHorizon)
	if err != nil || decBefore.Retain {
		t.Fatalf("expected non-retain decision, got %+v %v", decBefore, err)
	}
	if len(dueBefore) != 1 || dueBefore[0].ObjectKey != key2C {
		t.Fatalf("expected only converted PDF %q due before horizon, got %+v", key2C, dueBefore)
	}
	if art1, _ := s.GetArtifact(ctx, key1C); art1 == nil || art1.State != ArtifactStateAvailable {
		t.Fatalf("original PDF must remain AVAILABLE before cleanup horizon, got %+v", art1)
	}
	// MarkArtifactDeleted must NOT finalize a transferred attempt while the artifact is still AVAILABLE.
	if err := s.MarkArtifactDeleted(ctx, key1C, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("MarkArtifactDeleted while AVAILABLE: %v", err)
	}
	if attStillTransferred, _ := s.GetDraftAttemptByObjectKey(ctx, key1C); attStillTransferred == nil || attStillTransferred.State != DraftAttemptStateTransferred || !attStillTransferred.ObjectDeletedAt.IsZero() {
		t.Fatalf("transferred attempt must remain TRANSFERRED while artifact is AVAILABLE, got %+v", attStillTransferred)
	}

	afterHorizon := now.Add(25 * time.Hour)
	dueAfter, _, err := s.AuthorizeOrderArtifactDeletion(ctx, ordC.OrderID, afterHorizon)
	if err != nil || len(dueAfter) != 2 {
		t.Fatalf("expected both artifacts DELETE_PENDING after horizon, got %+v %v", dueAfter, err)
	}
	if err := s.MarkArtifactDeleted(ctx, key1C, afterHorizon); err != nil {
		t.Fatalf("first MarkArtifactDeleted: %v", err)
	}
	if err := s.MarkArtifactDeleted(ctx, key1C, afterHorizon); err != nil {
		t.Fatalf("idempotent second MarkArtifactDeleted: %v", err)
	}
	if attFinal, _ := s.GetDraftAttemptByObjectKey(ctx, key1C); attFinal == nil || attFinal.State != DraftDocStateDeleted || attFinal.ObjectDeletedAt.IsZero() {
		t.Fatalf("expected DELETED attempt after MarkArtifactDeleted, got %+v", attFinal)
	}
}
