package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDraft_OwnershipLifecycleAndAbsoluteExpiry(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	d, err := s.CreateCustomerDraft(ctx, "dft_1", "hash_owner_1", now, now.Add(DraftLifetime))
	if err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	if d.State != DraftStateActive {
		t.Fatalf("expected ACTIVE, got %s", d.State)
	}

	got, err := s.GetCustomerDraftByTokenHash(ctx, "hash_owner_1", now.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("GetCustomerDraftByTokenHash: %v", err)
	}
	if !got.ExpiresAt.Equal(d.ExpiresAt) {
		t.Fatalf("expiry silently changed: got %v, want %v", got.ExpiresAt, d.ExpiresAt)
	}

	if _, err := s.GetCustomerDraftByTokenHash(ctx, "hash_wrong", now.Add(30*time.Minute)); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("expected ErrDraftNotFound, got %v", err)
	}

	if _, err := s.GetCustomerDraftByTokenHash(ctx, "hash_owner_1", now.Add(DraftLifetime)); !errors.Is(err, ErrDraftExpired) {
		t.Fatalf("expected ErrDraftExpired at 2h boundary, got %v", err)
	}
}

func TestDraft_VerificationLeaseFencingRevocationAndRestartRecovery(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	if _, err := s.CreateCustomerDraft(ctx, "dft_2", "hash_2", now, now.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	sha := strings.Repeat("a", 64)
	err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                    "doc_1",
		DraftID:               "dft_2",
		OriginalFilename:      "test.pdf",
		ContentType:           "application/pdf",
		ExpectedSizeBytes:     1024,
		ExpectedSHA256:        sha,
		CurrentAttemptID:      "att_1",
		ObjectKey:             "drafts/dft_2/doc_1/att_1/source",
		ProviderAuthExpiresAt: now.Add(2 * time.Hour),
	}, now)
	if err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}

	// Foreign attempt rejected.
	if _, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_other", now); !errors.Is(err, ErrDraftDocumentConflict) {
		t.Fatalf("expected ErrDraftDocumentConflict for foreign attempt, got %v", err)
	}

	// Enqueue + duplicate enqueue idempotent.
	doc, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_1", now)
	if err != nil || doc.State != DraftDocStateVerifying {
		t.Fatalf("EnqueueDraftDocumentVerification: doc=%+v err=%v", doc, err)
	}
	doc2, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_1", now)
	if err != nil || doc2.State != DraftDocStateVerifying {
		t.Fatalf("duplicate EnqueueDraftDocumentVerification: doc=%+v err=%v", doc2, err)
	}

	// Worker 1 claims with 2m lease.
	claimed, err := s.ClaimNextDraftVerification(ctx, "lease_1", 2*time.Minute, now)
	if err != nil || claimed == nil || claimed.WorkerLeaseID != "lease_1" {
		t.Fatalf("ClaimNextDraftVerification: claimed=%+v err=%v", claimed, err)
	}

	// Stale worker cannot publish.
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_stale", 1024, sha, now.Add(10*time.Second)); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced for stale worker, got %v", err)
	}

	// Expired lease cannot publish, and worker 2 recovers after restart/lease expiry.
	afterLease := now.Add(3 * time.Minute)
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_1", 1024, sha, afterLease); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced for expired lease, got %v", err)
	}
	recovered, err := s.ClaimNextDraftVerification(ctx, "lease_2", 2*time.Minute, afterLease)
	if err != nil || recovered == nil || recovered.WorkerLeaseID != "lease_2" {
		t.Fatalf("restart recovery claim failed: recovered=%+v err=%v", recovered, err)
	}

	// Revocation during verification prevents publication.
	if err := s.RevokeDraftDocument(ctx, "dft_2", "doc_1", afterLease.Add(5*time.Second)); err != nil {
		t.Fatalf("RevokeDraftDocument: %v", err)
	}
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_2", 1024, sha, afterLease.Add(10*time.Second)); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced after revocation, got %v", err)
	}
}

func TestDraft_CleanupPreservesOutstandingAuthorizations(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	if _, err := s.CreateCustomerDraft(ctx, "dft_3", "hash_3", now, now.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	authExp := now.Add(2 * time.Hour)
	err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                    "doc_3",
		DraftID:               "dft_3",
		OriginalFilename:      "late.pdf",
		ContentType:           "application/pdf",
		ExpectedSizeBytes:     2048,
		ExpectedSHA256:        strings.Repeat("b", 64),
		CurrentAttemptID:      "att_3",
		ObjectKey:             "drafts/dft_3/doc_3/att_3/source",
		ProviderAuthExpiresAt: authExp,
	}, now)
	if err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}

	if err := s.RevokeDraftDocument(ctx, "dft_3", "doc_3", now.Add(1*time.Minute)); err != nil {
		t.Fatalf("RevokeDraftDocument: %v", err)
	}

	// While provider auth is still unexpired, attempt must NOT be deleted/discarded.
	dueBefore, err := s.ListDraftAttemptsDueForCleanup(ctx, now.Add(1*time.Hour), 50)
	if err != nil {
		t.Fatalf("ListDraftAttemptsDueForCleanup: %v", err)
	}
	if len(dueBefore) != 0 {
		t.Fatalf("expected 0 attempts due before provider auth expiry, got %d", len(dueBefore))
	}

	// After provider auth expires, attempt becomes due for cleanup.
	dueAfter, err := s.ListDraftAttemptsDueForCleanup(ctx, authExp.Add(1*time.Second), 50)
	if err != nil {
		t.Fatalf("ListDraftAttemptsDueForCleanup after expiry: %v", err)
	}
	if len(dueAfter) != 1 || dueAfter[0].AttemptID != "att_3" {
		t.Fatalf("expected [att_3], got %+v", dueAfter)
	}
}
