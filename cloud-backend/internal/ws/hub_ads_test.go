package ws

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

func TestD23b_HubSyncAds_ConnectAndBroadcastSerialized(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "hub_ads.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	for idx, key := range []string{
		"ads/0123456789abcdef0123456789abcdef.png",
		"ads/fedcba9876543210fedcba9876543210.png",
	} {
		opID := fmt.Sprintf("op-hub-ad-%d", idx)
		owner := fmt.Sprintf("owner-hub-%d", idx)
		if err := st.StageArtifact(ctx, store.DocumentArtifact{
			ObjectKey:      key,
			Kind:           store.ArtifactKindAdImage,
			OwnerID:        owner,
			SizeBytes:      128,
			SHA256Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			OperationID:    opID,
			LeaseExpiresAt: time.Now().UTC().Add(5 * time.Minute),
		}); err != nil {
			t.Fatalf("StageArtifact(%s): %v", key, err)
		}
		if err := st.PublishArtifact(ctx, key, store.ArtifactKindAdImage, owner, opID, 128, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", time.Now().UTC()); err != nil {
			t.Fatalf("PublishArtifact(%s): %v", key, err)
		}
	}

	initialAd := contracts.AdItem{
		ID:             "ad-initial",
		Title:          "Initial",
		MobileImageURL: "/api/ads/images/0123456789abcdef0123456789abcdef.png",
		KioskImageURL:  "/api/ads/images/0123456789abcdef0123456789abcdef.png",
		SortOrder:      1,
		IsActive:       true,
	}
	if err := st.SaveAd(ctx, initialAd); err != nil {
		t.Fatalf("SaveAd(initial): %v", err)
	}

	hub := NewHub(st)
	defer hub.Close()

	srv := httptest.NewServer(hub)
	defer srv.Close()

	conn, _ := connectTestKiosk(t, hub, srv.URL, "kiosk-ad-order")
	defer conn.CloseNow()

	// Mutate DB and broadcast concurrently with initial connection sync_ads.
	updatedAd := contracts.AdItem{
		ID:             "ad-updated",
		Title:          "Updated",
		MobileImageURL: "/api/ads/images/fedcba9876543210fedcba9876543210.png",
		KioskImageURL:  "/api/ads/images/fedcba9876543210fedcba9876543210.png",
		SortOrder:      1,
		IsActive:       true,
	}
	if err := st.DeleteAd(ctx, initialAd.ID); err != nil {
		t.Fatalf("DeleteAd: %v", err)
	}
	if err := st.SaveAd(ctx, updatedAd); err != nil {
		t.Fatalf("SaveAd(updated): %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Pass a stale caller snapshot; Hub must read authoritative updatedAd from DB.
		hub.BroadcastSyncAds(ctx, []contracts.AdItem{initialAd})
	}()

	var lastAds []contracts.AdItem
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		var msg wireMessage
		if err := wsjson.Read(readCtx, conn, &msg); err != nil {
			break
		}
		if msg.Type == "sync_ads" {
			lastAds = msg.Ads
			if len(lastAds) == 1 && lastAds[0].ID == updatedAd.ID {
				break
			}
		}
	}
	wg.Wait()

	if len(lastAds) != 1 || lastAds[0].ID != updatedAd.ID {
		t.Fatalf("expected final sync_ads to reflect latest DB state (%s), got %+v", updatedAd.ID, lastAds)
	}

	// Drain any second sync_ads message if both connect and broadcast sent updatedAd.
	drainCtx, drainCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer drainCancel()
	for {
		var msg wireMessage
		if err := wsjson.Read(drainCtx, conn, &msg); err != nil {
			break
		}
		if msg.Type == "sync_ads" && (len(msg.Ads) != 1 || msg.Ads[0].ID != updatedAd.ID) {
			t.Fatalf("expected no stale sync_ads (%s) after updatedAd, got %+v", initialAd.ID, msg.Ads)
		}
	}

	// Close store so GetActiveAds fails; BroadcastSyncAds must NOT fall back to stale caller snapshot.
	_ = st.Close()
	hub.BroadcastSyncAds(ctx, []contracts.AdItem{initialAd})

	shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer shortCancel()
	var unexpected wireMessage
	if err := wsjson.Read(shortCtx, conn, &unexpected); err == nil && unexpected.Type == "sync_ads" {
		t.Fatalf("expected no sync_ads broadcast when authoritative GetActiveAds fails, got %+v", unexpected)
	}
}
