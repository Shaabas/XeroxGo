package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestConversionJobCRUDAndFencedLifecycle(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	srcKey := "conversions/conv_test01/source"
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:      srcKey,
		Kind:           ArtifactKindConversionSource,
		OwnerID:        "conv_test01",
		SizeBytes:      102400,
		SHA256Checksum: "abc123",
		OperationID:    "op_conv_1",
	}); err != nil {
		t.Fatalf("StageArtifact source failed: %v", err)
	}

	job := ConversionJob{
		ID:               "conv_test01",
		Token:            "tok_secret123",
		OriginalFilename: "document.docx",
		FileSize:         102400,
		SourceObjectKey:  srcKey,
		CreatedAt:        now,
		UpdatedAt:        now,
		ExpiresAt:        now.Add(1 * time.Hour),
	}

	if err := s.CreateConversionWithArtifact(ctx, job, "op_conv_1"); err != nil {
		t.Fatalf("CreateConversionWithArtifact failed: %v", err)
	}

	fetched, err := s.GetConversion(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetConversion failed: %v", err)
	}
	if fetched == nil || fetched.ID != job.ID || fetched.Token != job.Token || fetched.Status != ConversionStatusQueued {
		t.Fatalf("unexpected fetched job: %+v", fetched)
	}

	// Atomically claim queued job with unique attemptID
	claimed, err := s.ClaimNextConversionAttempt(ctx, "att_1", 4*time.Minute, now)
	if err != nil {
		t.Fatalf("ClaimNextConversionAttempt failed: %v", err)
	}
	if claimed == nil || claimed.ID != job.ID || claimed.Status != ConversionStatusProcessing || claimed.AttemptID != "att_1" {
		t.Fatalf("expected claimed job in processing state, got %+v", claimed)
	}

	// Overlapping claim returns nil while lease is active
	claimed2, err := s.ClaimNextConversionAttempt(ctx, "att_2", 4*time.Minute, now.Add(30*time.Second))
	if err != nil {
		t.Fatalf("ClaimNextConversionAttempt second call failed: %v", err)
	}
	if claimed2 != nil {
		t.Fatalf("expected nil while lease active, got %+v", claimed2)
	}

	// Stage and complete with current unexpired attempt_id
	resKey := "conversions/conv_test01/att_1.pdf"
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:      resKey,
		Kind:           ArtifactKindConversionResult,
		OwnerID:        job.ID,
		SizeBytes:      2048,
		SHA256Checksum: "def456",
		OperationID:    "att_1",
	}); err != nil {
		t.Fatalf("StageArtifact result failed: %v", err)
	}

	if err := s.CompleteConversionAttempt(ctx, job.ID, "att_1", resKey, now.Add(1*time.Minute)); err != nil {
		t.Fatalf("CompleteConversionAttempt failed: %v", err)
	}

	fetchedUpdated, err := s.GetConversion(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetConversion after update failed: %v", err)
	}
	if fetchedUpdated.Status != ConversionStatusCompleted || fetchedUpdated.ResultObjectKey != resKey {
		t.Fatalf("unexpected updated job: %+v", fetchedUpdated)
	}
}

func TestConversionLeaseExpiryAndFencing(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	srcKey := "conversions/conv_stale01/source"
	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:   srcKey,
		Kind:        ArtifactKindConversionSource,
		OwnerID:     "conv_stale01",
		SizeBytes:   50000,
		OperationID: "op_stale",
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}
	if err := s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID:               "conv_stale01",
		Token:            "tok_stale",
		OriginalFilename: "report.pptx",
		FileSize:         50000,
		SourceObjectKey:  srcKey,
		CreatedAt:        now,
		ExpiresAt:        now.Add(1 * time.Hour),
	}, "op_stale"); err != nil {
		t.Fatalf("CreateConversionWithArtifact: %v", err)
	}

	att1, err := s.ClaimNextConversionAttempt(ctx, "att_old", 1*time.Minute, now)
	if err != nil || att1 == nil {
		t.Fatalf("ClaimNextConversionAttempt att_old: %v", err)
	}

	// Expired attempt cannot publish even BEFORE another worker reclaims!
	resOld := "conversions/conv_stale01/att_old.pdf"
	_ = s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:   resOld,
		Kind:        ArtifactKindConversionResult,
		OwnerID:     "conv_stale01",
		SizeBytes:   100,
		OperationID: "att_old",
	})
	if err := s.CompleteConversionAttempt(ctx, "conv_stale01", "att_old", resOld, now.Add(2*time.Minute)); !errors.Is(err, ErrConversionFenced) {
		t.Fatalf("expected ErrConversionFenced for expired attempt before reassignment, got %v", err)
	}

	// Next worker reclaims after lease expiry
	att2, err := s.ClaimNextConversionAttempt(ctx, "att_new", 4*time.Minute, now.Add(2*time.Minute))
	if err != nil || att2 == nil || att2.AttemptID != "att_new" {
		t.Fatalf("expected reclaim with att_new, got %+v err=%v", att2, err)
	}
}

func TestConversionAuthorizeExpiredCleanup(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	_ = s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: "conversions/conv_expired/source", Kind: ArtifactKindConversionSource,
		OwnerID: "conv_expired", SizeBytes: 100, OperationID: "op_1",
	})
	_ = s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID: "conv_expired", Token: "tok_exp", OriginalFilename: "old.docx", FileSize: 100,
		SourceObjectKey: "conversions/conv_expired/source", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-1 * time.Minute),
	}, "op_1")

	_ = s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey: "conversions/conv_active/source", Kind: ArtifactKindConversionSource,
		OwnerID: "conv_active", SizeBytes: 100, OperationID: "op_2",
	})
	_ = s.CreateConversionWithArtifact(ctx, ConversionJob{
		ID: "conv_active", Token: "tok_act", OriginalFilename: "new.docx", FileSize: 100,
		SourceObjectKey: "conversions/conv_active/source", CreatedAt: now, ExpiresAt: now.Add(59 * time.Minute),
	}, "op_2")

	cleaned, err := s.AuthorizeExpiredConversionsCleanup(ctx, now)
	if err != nil || cleaned != 1 {
		t.Fatalf("expected 1 expired conversion cleaned, got %d err=%v", cleaned, err)
	}

	if gotExp, _ := s.GetConversion(ctx, "conv_expired"); gotExp != nil {
		t.Fatalf("expected conv_expired deleted, got %+v", gotExp)
	}
	if gotAct, _ := s.GetConversion(ctx, "conv_active"); gotAct == nil {
		t.Fatal("expected conv_active preserved")
	}
	artExp, _ := s.GetArtifact(ctx, "conversions/conv_expired/source")
	if artExp == nil || artExp.State != ArtifactStateDeletePending {
		t.Fatalf("expected expired source artifact marked DELETE_PENDING, got %+v", artExp)
	}
}
