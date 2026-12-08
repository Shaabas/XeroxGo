package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPostgresDrafts_ConcurrentRevocationAndRLSHardening(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// 1. Verify RLS is enabled on all three new draft tables.
	for _, tbl := range []string{"customer_drafts", "draft_documents", "draft_upload_attempts"} {
		var rlsEnabled bool
		err := s.db.QueryRowContext(ctx, `
SELECT relrowsecurity FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relname = $1;
`, tbl).Scan(&rlsEnabled)
		if err != nil {
			t.Fatalf("check RLS on %s: %v", tbl, err)
		}
		if !rlsEnabled {
			t.Fatalf("expected RLS enabled on %s", tbl)
		}

		for _, role := range []string{"anon", "authenticated"} {
			var roleExists bool
			_ = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&roleExists)
			if !roleExists {
				continue
			}
			var hasPriv bool
			if err := s.db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, 'SELECT')", role, tbl).Scan(&hasPriv); err != nil {
				t.Fatalf("check privilege %s on %s: %v", role, tbl, err)
			}
			if hasPriv {
				t.Fatalf("expected role %s to have no SELECT privilege on %s", role, tbl)
			}
		}
	}

	// 2. Concurrent publication vs revocation under PostgreSQL advisory/row locks.
	draftID := "dft_pg_" + time.Now().Format("150405.000000")
	docID := "doc_pg_" + time.Now().Format("150405.000000")
	attID := "att_pg_" + time.Now().Format("150405.000000")
	sha := strings.Repeat("c", 64)

	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+draftID, now, now.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                docID,
		DraftID:           draftID,
		OriginalFilename:  "pg.pdf",
		ContentType:       "application/pdf",
		ExpectedSizeBytes: 1024,
		ExpectedSHA256:    sha,
		CurrentAttemptID:  attID,
		ObjectKey:         "drafts/" + draftID + "/" + docID + "/" + attID + "/source",
		CleanupHorizonAt:  now.Add(DraftConservativeCleanupHorizon),
	}, now); err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}
	if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, docID, attID, now); err != nil {
		t.Fatalf("EnqueueDraftDocumentVerification: %v", err)
	}
	claimed, err := s.ClaimNextDraftVerification(ctx, "lease_pg", 2*time.Minute, now)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextDraftVerification: claimed=%+v err=%v", claimed, err)
	}

	var wg sync.WaitGroup
	var pubErr, revErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		pubErr = s.PublishVerifiedDraftSource(ctx, draftID, docID, attID, "lease_pg", 1024, sha, now.Add(1*time.Second))
	}()
	go func() {
		defer wg.Done()
		revErr = s.RevokeDraftDocument(ctx, draftID, docID, now.Add(1*time.Second))
	}()
	wg.Wait()

	if revErr != nil {
		t.Fatalf("RevokeDraftDocument failed: %v", revErr)
	}
	if pubErr != nil && !errors.Is(pubErr, ErrDraftVerificationFenced) {
		t.Fatalf("unexpected PublishVerifiedDraftSource error: %v", pubErr)
	}

	finalDoc, err := s.GetDraftDocumentForOwner(ctx, draftID, docID)
	if err != nil {
		t.Fatalf("GetDraftDocumentForOwner: %v", err)
	}
	if finalDoc.State != DraftDocStateRevoked {
		t.Fatalf("expected final authoritative state REVOKED after concurrent revocation, got %s", finalDoc.State)
	}
}

func TestPostgresDrafts_ClaimVsRevocation(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	sha := strings.Repeat("d", 64)

	for i := 0; i < 5; i++ {
		suffix := fmt.Sprintf("%d_%d", time.Now().UnixNano(), i)
		draftID := "dft_cvr_" + suffix
		docID := "doc_cvr_" + suffix
		attID := "att_cvr_" + suffix

		if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+draftID, now, now.Add(DraftLifetime)); err != nil {
			t.Fatalf("CreateCustomerDraft: %v", err)
		}
		if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
			ID:                docID,
			DraftID:           draftID,
			OriginalFilename:  "cvr.pdf",
			ContentType:       "application/pdf",
			ExpectedSizeBytes: 1024,
			ExpectedSHA256:    sha,
			CurrentAttemptID:  attID,
			ObjectKey:         "drafts/" + draftID + "/" + docID + "/" + attID + "/source",
			CleanupHorizonAt:  now.Add(DraftConservativeCleanupHorizon),
		}, now); err != nil {
			t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
		}
		if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, docID, attID, now); err != nil {
			t.Fatalf("EnqueueDraftDocumentVerification: %v", err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var claimed *DraftDocument
		var claimErr, revErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			claimed, claimErr = s.ClaimNextDraftVerification(ctx, "lease_cvr_"+suffix, 2*time.Minute, now)
		}()
		go func() {
			defer wg.Done()
			<-start
			revErr = s.RevokeDraftDocument(ctx, draftID, docID, now)
		}()
		close(start)
		wg.Wait()

		if claimErr != nil {
			t.Fatalf("ClaimNextDraftVerification error: %v", claimErr)
		}
		if revErr != nil {
			t.Fatalf("RevokeDraftDocument error: %v", revErr)
		}

		// Regardless of which won the lock, final state must be REVOKED and publication must fail.
		finalDoc, err := s.GetDraftDocumentForOwner(ctx, draftID, docID)
		if err != nil {
			t.Fatalf("GetDraftDocumentForOwner: %v", err)
		}
		if finalDoc.State != DraftDocStateRevoked {
			t.Fatalf("expected REVOKED, got %s", finalDoc.State)
		}
		if claimed != nil && claimed.ID == docID {
			if err := s.PublishVerifiedDraftSource(ctx, draftID, docID, attID, claimed.WorkerLeaseID, 1024, sha, now.Add(1*time.Second)); !errors.Is(err, ErrDraftVerificationFenced) {
				t.Fatalf("expected ErrDraftVerificationFenced after revocation, got %v", err)
			}
		}
	}
}

func TestPostgresDrafts_AdmissionVsExpiry(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	sha := strings.Repeat("e", 64)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	draftID := "dft_ave_" + suffix
	expiresAt := now.Add(1 * time.Second)
	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+draftID, now, expiresAt); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}

	atExpiry := expiresAt
	s.SetNowFunc(func() time.Time { return atExpiry })
	start := make(chan struct{})
	var wg sync.WaitGroup
	var admitErr, expErr error
	docID := "doc_ave_" + suffix
	attID := "att_ave_" + suffix
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		admitErr = s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
			ID:                docID,
			DraftID:           draftID,
			OriginalFilename:  "ave.pdf",
			ContentType:       "application/pdf",
			ExpectedSizeBytes: 1024,
			ExpectedSHA256:    sha,
			CurrentAttemptID:  attID,
			ObjectKey:         "drafts/" + draftID + "/" + docID + "/" + attID + "/source",
			CleanupHorizonAt:  atExpiry.Add(DraftConservativeCleanupHorizon),
		}, time.Time{})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, expErr = s.ExpireStaleCustomerDrafts(ctx, time.Time{})
	}()
	close(start)
	wg.Wait()

	if expErr != nil {
		t.Fatalf("ExpireStaleCustomerDrafts error: %v", expErr)
	}
	if !errors.Is(admitErr, ErrDraftExpired) {
		t.Fatalf("expected ErrDraftExpired on admission at expiry, got %v", admitErr)
	}
	if _, err := s.GetDraftDocumentForOwner(ctx, draftID, docID); !errors.Is(err, ErrDraftDocumentNotFound) {
		t.Fatalf("expected no document persisted for expired draft, got %v", err)
	}
}

func TestPostgresDrafts_ConcurrentCleanupAndRevocation(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	s.SetNowFunc(func() time.Time { return now })
	sha := strings.Repeat("f", 64)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	draftID := "dft_ccr_" + suffix
	docID := "doc_ccr_" + suffix
	attID := "att_ccr_" + suffix

	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+draftID, time.Time{}, now.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                docID,
		DraftID:           draftID,
		OriginalFilename:  "ccr.pdf",
		ContentType:       "application/pdf",
		ExpectedSizeBytes: 1024,
		ExpectedSHA256:    sha,
		CurrentAttemptID:  attID,
		ObjectKey:         "drafts/" + draftID + "/" + docID + "/" + attID + "/source",
		CleanupHorizonAt:  now.Add(-1 * time.Minute), // elapsed horizon
	}, time.Time{}); err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}
	if err := s.RevokeDraftDocument(ctx, draftID, docID, time.Time{}); err != nil {
		t.Fatalf("RevokeDraftDocument: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var delErr, revErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		delErr = s.MarkDraftAttemptDeleted(ctx, attID, time.Time{})
	}()
	go func() {
		defer wg.Done()
		<-start
		revErr = s.RevokeCustomerDraft(ctx, draftID, time.Time{})
	}()
	close(start)
	wg.Wait()

	if delErr != nil {
		t.Fatalf("MarkDraftAttemptDeleted failed: %v", delErr)
	}
	if revErr != nil {
		t.Fatalf("RevokeCustomerDraft failed: %v", revErr)
	}

	finalDoc, err := s.GetDraftDocumentForOwner(ctx, draftID, docID)
	if err != nil {
		t.Fatalf("GetDraftDocumentForOwner: %v", err)
	}
	if finalDoc.State != DraftDocStateDeleted {
		t.Fatalf("expected DELETED, got %s", finalDoc.State)
	}
}
