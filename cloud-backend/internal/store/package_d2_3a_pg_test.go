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

	pubTime := time.Now().UTC().Add(-2 * time.Hour)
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
	var saveErr error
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
		_, _ = s.AuthorizeAbandonedAdImagesCleanup(ctx, time.Now().UTC(), 100)
	}()
	wg.Wait()

	mArt, _ := s.GetArtifact(ctx, mKey)
	if saveErr == nil {
		if mArt == nil || mArt.State != ArtifactStateAvailable {
			t.Fatalf("PG SaveAd succeeded but %s is %+v", mKey, mArt)
		}
		if err := s.DeleteAd(ctx, adID); err != nil {
			t.Fatalf("DeleteAd(%s): %v", adID, err)
		}
		mAfter, _ := s.GetArtifact(ctx, mKey)
		if mAfter == nil || mAfter.State != ArtifactStateDeletePending {
			t.Fatalf("PG DeleteAd should mark %s DELETE_PENDING, got %+v", mKey, mAfter)
		}
	} else {
		if !errors.Is(saveErr, ErrAdArtifactInvalid) {
			t.Fatalf("unexpected PG SaveAd error: %v", saveErr)
		}
		if mArt == nil || mArt.State != ArtifactStateDeletePending {
			t.Fatalf("PG cleanup won race, expected DELETE_PENDING, got %+v", mArt)
		}
	}
}
