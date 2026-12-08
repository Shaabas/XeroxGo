package store

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDraft_OwnershipLifecycleAndAbsoluteExpiry(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Millisecond)
	var curNow atomic.Value
	curNow.Store(baseNow)
	s.SetNowFunc(func() time.Time { return curNow.Load().(time.Time) })

	d, err := s.CreateCustomerDraft(ctx, "dft_1", "hash_owner_1", time.Time{}, baseNow.Add(DraftLifetime))
	if err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	if d.State != DraftStateActive {
		t.Fatalf("expected ACTIVE, got %s", d.State)
	}

	curNow.Store(baseNow.Add(30 * time.Minute))
	got, err := s.GetCustomerDraftByTokenHash(ctx, "hash_owner_1", time.Time{})
	if err != nil {
		t.Fatalf("GetCustomerDraftByTokenHash: %v", err)
	}
	if !got.ExpiresAt.Equal(d.ExpiresAt) {
		t.Fatalf("expiry silently changed: got %v, want %v", got.ExpiresAt, d.ExpiresAt)
	}

	if _, err := s.GetCustomerDraftByTokenHash(ctx, "hash_wrong", time.Time{}); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("expected ErrDraftNotFound, got %v", err)
	}

	curNow.Store(baseNow.Add(DraftLifetime))
	if _, err := s.GetCustomerDraftByTokenHash(ctx, "hash_owner_1", time.Time{}); !errors.Is(err, ErrDraftExpired) {
		t.Fatalf("expected ErrDraftExpired at 2h boundary, got %v", err)
	}
}

func TestDraft_VerificationLeaseFencingRevocationAndRestartRecovery(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Millisecond)
	var curNow atomic.Value
	curNow.Store(baseNow)
	s.SetNowFunc(func() time.Time { return curNow.Load().(time.Time) })

	if _, err := s.CreateCustomerDraft(ctx, "dft_2", "hash_2", time.Time{}, baseNow.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	sha := strings.Repeat("a", 64)
	err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                "doc_1",
		DraftID:           "dft_2",
		OriginalFilename:  "test.pdf",
		ContentType:       "application/pdf",
		ExpectedSizeBytes: 1024,
		ExpectedSHA256:    sha,
		CurrentAttemptID:  "att_1",
		ObjectKey:         "drafts/dft_2/doc_1/att_1/source",
		CleanupHorizonAt:  baseNow.Add(24 * time.Hour),
	}, time.Time{})
	if err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}

	// Foreign attempt rejected.
	if _, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_other", time.Time{}); !errors.Is(err, ErrDraftDocumentConflict) {
		t.Fatalf("expected ErrDraftDocumentConflict for foreign attempt, got %v", err)
	}

	// Enqueue + duplicate enqueue idempotent.
	doc, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_1", time.Time{})
	if err != nil || doc.State != DraftDocStateVerifying {
		t.Fatalf("EnqueueDraftDocumentVerification: doc=%+v err=%v", doc, err)
	}
	doc2, err := s.EnqueueDraftDocumentVerification(ctx, "dft_2", "doc_1", "att_1", time.Time{})
	if err != nil || doc2.State != DraftDocStateVerifying {
		t.Fatalf("duplicate EnqueueDraftDocumentVerification: doc=%+v err=%v", doc2, err)
	}

	// Worker 1 claims with 2m lease.
	claimed, err := s.ClaimNextDraftVerification(ctx, "lease_1", 2*time.Minute, time.Time{})
	if err != nil || claimed == nil || claimed.WorkerLeaseID != "lease_1" {
		t.Fatalf("ClaimNextDraftVerification: claimed=%+v err=%v", claimed, err)
	}

	// Stale worker cannot publish.
	curNow.Store(baseNow.Add(10 * time.Second))
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_stale", 1024, sha, time.Time{}); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced for stale worker, got %v", err)
	}

	// Expired lease cannot publish (even if pre-lock time was earlier), and worker 2 recovers after restart/lease expiry.
	curNow.Store(baseNow.Add(3 * time.Minute))
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_1", 1024, sha, baseNow); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced for expired lease, got %v", err)
	}
	recovered, err := s.ClaimNextDraftVerification(ctx, "lease_2", 2*time.Minute, time.Time{})
	if err != nil || recovered == nil || recovered.WorkerLeaseID != "lease_2" {
		t.Fatalf("restart recovery claim failed: recovered=%+v err=%v", recovered, err)
	}

	// Revocation during verification prevents publication.
	curNow.Store(baseNow.Add(3*time.Minute + 5*time.Second))
	if err := s.RevokeDraftDocument(ctx, "dft_2", "doc_1", time.Time{}); err != nil {
		t.Fatalf("RevokeDraftDocument: %v", err)
	}
	curNow.Store(baseNow.Add(3*time.Minute + 10*time.Second))
	if err := s.PublishVerifiedDraftSource(ctx, "dft_2", "doc_1", "att_1", "lease_2", 1024, sha, time.Time{}); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced after revocation, got %v", err)
	}
}

func TestDraft_PostLockClockDetectsDraftExpiryDuringLockWait(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Millisecond)
	expiresAt := baseNow.Add(1 * time.Minute)
	var curNow atomic.Value
	curNow.Store(baseNow)
	s.SetNowFunc(func() time.Time { return curNow.Load().(time.Time) })

	if _, err := s.CreateCustomerDraft(ctx, "dft_lock_exp", "hash_le", time.Time{}, expiresAt); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	sha := strings.Repeat("f", 64)
	if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                "doc_le",
		DraftID:           "dft_lock_exp",
		OriginalFilename:  "le.pdf",
		ContentType:       "application/pdf",
		ExpectedSizeBytes: 1024,
		ExpectedSHA256:    sha,
		CurrentAttemptID:  "att_le",
		ObjectKey:         "drafts/dft_lock_exp/doc_le/att_le/source",
		CleanupHorizonAt:  baseNow.Add(24 * time.Hour),
	}, time.Time{}); err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}
	if _, err := s.EnqueueDraftDocumentVerification(ctx, "dft_lock_exp", "doc_le", "att_le", time.Time{}); err != nil {
		t.Fatalf("EnqueueDraftDocumentVerification: %v", err)
	}
	if _, err := s.ClaimNextDraftVerification(ctx, "lease_le", 5*time.Minute, time.Time{}); err != nil {
		t.Fatalf("ClaimNextDraftVerification: %v", err)
	}

	// Simulate draft expiring while worker was waiting for lock (even if caller passed pre-expiry timestamp).
	curNow.Store(expiresAt.Add(1 * time.Second))
	if err := s.PublishVerifiedDraftSource(ctx, "dft_lock_exp", "doc_le", "att_le", "lease_le", 1024, sha, baseNow); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("expected ErrDraftVerificationFenced when draft expired under authoritative clock, got %v", err)
	}
}

func TestDraft_CleanupPreservesOutstandingAuthorizationsAndIdempotentDelete(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Millisecond)
	var curNow atomic.Value
	curNow.Store(baseNow)
	s.SetNowFunc(func() time.Time { return curNow.Load().(time.Time) })

	if _, err := s.CreateCustomerDraft(ctx, "dft_3", "hash_3", time.Time{}, baseNow.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	horizon := baseNow.Add(24 * time.Hour)
	err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                "doc_3",
		DraftID:           "dft_3",
		OriginalFilename:  "late.pdf",
		ContentType:       "application/pdf",
		ExpectedSizeBytes: 2048,
		ExpectedSHA256:    strings.Repeat("b", 64),
		CurrentAttemptID:  "att_3",
		ObjectKey:         "drafts/dft_3/doc_3/att_3/source",
		CleanupHorizonAt:  horizon,
	}, time.Time{})
	if err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}

	curNow.Store(baseNow.Add(1 * time.Minute))
	if err := s.RevokeDraftDocument(ctx, "dft_3", "doc_3", time.Time{}); err != nil {
		t.Fatalf("RevokeDraftDocument: %v", err)
	}

	// While cleanup horizon is still unexpired, attempt must NOT be deleted/discarded.
	curNow.Store(baseNow.Add(1 * time.Hour))
	dueBefore, err := s.ListDraftAttemptsDueForCleanup(ctx, time.Time{}, 50)
	if err != nil {
		t.Fatalf("ListDraftAttemptsDueForCleanup: %v", err)
	}
	if len(dueBefore) != 0 {
		t.Fatalf("expected 0 attempts due before cleanup horizon, got %d", len(dueBefore))
	}
	if err := s.MarkDraftAttemptDeleted(ctx, "att_3", time.Time{}); !errors.Is(err, ErrDraftDocumentConflict) {
		t.Fatalf("expected ErrDraftDocumentConflict when marking deleted before horizon, got %v", err)
	}

	// After cleanup horizon expires, attempt becomes due and MarkDraftAttemptDeleted is idempotent.
	curNow.Store(horizon.Add(1 * time.Second))
	dueAfter, err := s.ListDraftAttemptsDueForCleanup(ctx, time.Time{}, 50)
	if err != nil {
		t.Fatalf("ListDraftAttemptsDueForCleanup after expiry: %v", err)
	}
	if len(dueAfter) != 1 || dueAfter[0].AttemptID != "att_3" {
		t.Fatalf("expected [att_3], got %+v", dueAfter)
	}
	if err := s.MarkDraftAttemptDeleted(ctx, "att_3", time.Time{}); err != nil {
		t.Fatalf("MarkDraftAttemptDeleted: %v", err)
	}
	if err := s.MarkDraftAttemptDeleted(ctx, "att_3", time.Time{}); err != nil {
		t.Fatalf("second MarkDraftAttemptDeleted should be idempotent, got %v", err)
	}
}
