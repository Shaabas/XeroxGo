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

func TestD23a_PG_AdLifecycleLockAndCleanupSerialization(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()

	mHex := fmt.Sprintf("%032x", suffix)
	kHex := fmt.Sprintf("%032x", suffix+1)
	mKey := "ads/" + mHex + ".png"
	kKey := "ads/" + kHex + ".jpg"
	mURL := "/api/ads/images/" + mHex + ".png"
	kURL := "/api/ads/images/" + kHex + ".jpg"

	now := time.Now().UTC()
	pubTime := now.Add(-30 * time.Minute)
	for _, item := range []struct {
		key string
		id  string
		op  string
	}{
		{mKey, mHex, fmt.Sprintf("op-pg-m-%d", suffix)},
		{kKey, kHex, fmt.Sprintf("op-pg-k-%d", suffix)},
	} {
		if err := s.StageArtifact(ctx, DocumentArtifact{
			ObjectKey:      item.key,
			Kind:           ArtifactKindAdImage,
			OwnerID:        item.id,
			SizeBytes:      128,
			SHA256Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			OperationID:    item.op,
			LeaseExpiresAt: now.Add(5 * time.Minute),
		}); err != nil {
			t.Fatalf("StageArtifact(%s): %v", item.key, err)
		}
		if err := s.PublishArtifact(ctx, item.key, ArtifactKindAdImage, item.id, item.op, 128, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", pubTime); err != nil {
			t.Fatalf("PublishArtifact(%s): %v", item.key, err)
		}
	}

	adID := fmt.Sprintf("ad-pg-%d", suffix)
	var wg sync.WaitGroup
	wg.Add(2)
	var saveErr, cleanupErr error
	go func() {
		defer wg.Done()
		saveErr = s.SaveAd(ctx, contracts.AdItem{
			ID:             adID,
			Title:          "PG Concurrent Ad",
			MobileImageURL: mURL,
			KioskImageURL:  kURL,
			IsActive:       true,
		})
	}()
	go func() {
		defer wg.Done()
		_, cleanupErr = s.AuthorizeAbandonedAdImagesCleanup(ctx, now.Add(2*time.Hour), 100)
	}()
	wg.Wait()

	if cleanupErr != nil {
		t.Fatalf("AuthorizeAbandonedAdImagesCleanup failed: %v", cleanupErr)
	}

	mArt, mErr := s.GetArtifact(ctx, mKey)
	if mErr != nil {
		t.Fatalf("GetArtifact(%s): %v", mKey, mErr)
	}
	kArt, kErr := s.GetArtifact(ctx, kKey)
	if kErr != nil {
		t.Fatalf("GetArtifact(%s): %v", kKey, kErr)
	}

	if saveErr == nil {
		if mArt == nil || mArt.State != ArtifactStateAvailable {
			t.Fatalf("PG SaveAd succeeded but %s is %+v", mKey, mArt)
		}
		if kArt == nil || kArt.State != ArtifactStateAvailable {
			t.Fatalf("PG SaveAd succeeded but %s is %+v", kKey, kArt)
		}
		if err := s.DeleteAd(ctx, adID); err != nil {
			t.Fatalf("DeleteAd(%s): %v", adID, err)
		}
		mAfter, err := s.GetArtifact(ctx, mKey)
		if err != nil || mAfter == nil || mAfter.State != ArtifactStateDeletePending {
			t.Fatalf("PG DeleteAd should mark %s DELETE_PENDING, got %+v (err=%v)", mKey, mAfter, err)
		}
		kAfter, err := s.GetArtifact(ctx, kKey)
		if err != nil || kAfter == nil || kAfter.State != ArtifactStateDeletePending {
			t.Fatalf("PG DeleteAd should mark %s DELETE_PENDING, got %+v (err=%v)", kKey, kAfter, err)
		}
	} else {
		if !errors.Is(saveErr, ErrAdArtifactInvalid) {
			t.Fatalf("unexpected PG SaveAd error: %v", saveErr)
		}
		if mArt == nil || mArt.State != ArtifactStateDeletePending {
			t.Fatalf("PG cleanup won race, expected %s DELETE_PENDING, got %+v", mKey, mArt)
		}
		if kArt == nil || kArt.State != ArtifactStateDeletePending {
			t.Fatalf("PG cleanup won race, expected %s DELETE_PENDING, got %+v", kKey, kArt)
		}
	}
}

func TestD23a_PG_PublishArtifact_ProductionClockContention(t *testing.T) {
	s := getTestPostgresStore(t)
	s.SetNowFunc(nil)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()

	hexID := fmt.Sprintf("%032x", suffix+99)
	key := "ads/" + hexID + ".png"
	opID := fmt.Sprintf("op-pg-prod-%d", suffix)
	start := time.Now().UTC()

	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:      key,
		Kind:           ArtifactKindAdImage,
		OwnerID:        hexID,
		SizeBytes:      128,
		SHA256Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OperationID:    opID,
		LeaseExpiresAt: start.Add(80 * time.Millisecond),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	blockerTx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := blockerTx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1, hashtext('ad_lifecycle'));", pgAdLifecycleAdvisoryLockID); err != nil {
		_ = blockerTx.Rollback()
		t.Fatalf("acquire advisory lock: %v", err)
	}

	pubErrCh := make(chan error, 1)
	go func() {
		pubErrCh <- s.PublishArtifact(ctx, key, ArtifactKindAdImage, hexID, opID, 128, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", start)
	}()

	time.Sleep(130 * time.Millisecond)
	if err := blockerTx.Commit(); err != nil {
		t.Fatalf("commit blockerTx: %v", err)
	}

	pubErr := <-pubErrCh
	if !errors.Is(pubErr, ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict on PG when lease expires under advisory lock contention, got %v", pubErr)
	}
}

func TestD23a_PG_PublishArtifact_RowLockContentionWithoutAdvisoryLock(t *testing.T) {
	s := getTestPostgresStore(t)
	s.SetNowFunc(nil)
	ctx := context.Background()
	suffix := time.Now().UTC().UnixNano()

	hexID := fmt.Sprintf("%032x", suffix+199)
	key := "ads/" + hexID + ".png"
	opID := fmt.Sprintf("op-pg-row-%d", suffix)
	start := time.Now().UTC()

	if err := s.StageArtifact(ctx, DocumentArtifact{
		ObjectKey:      key,
		Kind:           ArtifactKindAdImage,
		OwnerID:        hexID,
		SizeBytes:      128,
		SHA256Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OperationID:    opID,
		LeaseExpiresAt: start.Add(80 * time.Millisecond),
	}); err != nil {
		t.Fatalf("StageArtifact: %v", err)
	}

	// Hold only the document_artifacts row lock (FOR UPDATE) without acquiring the advertisement advisory lock.
	blockerTx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	var lockedKey string
	if err := blockerTx.QueryRowContext(ctx, "SELECT object_key FROM document_artifacts WHERE object_key = $1 FOR UPDATE;", key).Scan(&lockedKey); err != nil {
		_ = blockerTx.Rollback()
		t.Fatalf("lock artifact row: %v", err)
	}

	pubErrCh := make(chan error, 1)
	go func() {
		pubErrCh <- s.PublishArtifact(ctx, key, ArtifactKindAdImage, hexID, opID, 128, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", start)
	}()

	time.Sleep(130 * time.Millisecond)
	if err := blockerTx.Commit(); err != nil {
		t.Fatalf("commit blockerTx: %v", err)
	}

	pubErr := <-pubErrCh
	if !errors.Is(pubErr, ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict on PG when lease expires while waiting for FOR UPDATE row lock, got %v", pubErr)
	}
}
