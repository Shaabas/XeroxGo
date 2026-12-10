package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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
