package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"xeroxgo/pkg/contracts"
)

func init() {
	// Use minimum bcrypt cost in tests for speed and to avoid timing out in CI with -race
	bcryptCost = bcrypt.MinCost
}

func TestAdsAndAdminAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_ads.db")

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// 1. Test SeedDefaultAds
	if err := s.SeedDefaultAds(ctx); err != nil {
		t.Fatalf("SeedDefaultAds failed: %v", err)
	}
	ads, err := s.GetActiveAds(ctx)
	if err != nil {
		t.Fatalf("GetActiveAds failed: %v", err)
	}
	if len(ads) != 3 {
		t.Fatalf("expected 3 default ads, got %d", len(ads))
	}
	if ads[0].Title != "Quick & Easy" {
		t.Errorf("expected first ad to be 'Quick & Easy', got %q", ads[0].Title)
	}

	// 2. Test BootstrapStaffAdmin & LoginStaff
	if err := s.BootstrapStaffAdmin(ctx, "admin", "secret123456"); err != nil {
		t.Fatalf("BootstrapStaffAdmin failed: %v", err)
	}
	if _, _, _, err := s.LoginStaff(ctx, "admin", "wrongpassword"); err == nil {
		t.Fatalf("LoginStaff with wrong password should fail")
	}

	// 3. Test Sessions via LoginStaff
	staffUser, token, expiresAt, err := s.LoginStaff(ctx, "admin", "secret123456")
	if err != nil || token == "" || staffUser == nil || staffUser.Role != StaffRoleAdmin {
		t.Fatalf("LoginStaff failed: err=%v, user=%+v", err, staffUser)
	}
	if expiresAt.Before(time.Now()) {
		t.Fatalf("session already expired")
	}

	user, err := s.ValidateStaffSession(ctx, token)
	if err != nil || user == nil || user.Username != "admin" {
		t.Fatalf("ValidateStaffSession failed: err=%v, user=%+v", err, user)
	}

	if err := s.RevokeStaffSession(ctx, token); err != nil {
		t.Fatalf("RevokeStaffSession failed: %v", err)
	}
	if _, err := s.ValidateStaffSession(ctx, token); err == nil {
		t.Fatalf("token should be invalid after revoke")
	}

	// 4. Test SaveAd & Reorder & Fallback Behavior
	// Before any custom ad is added, GetAllAds must be 0 and GetActiveAds must be the 3 defaults.
	allAdsBefore, err := s.GetAllAds(ctx)
	if err != nil {
		t.Fatalf("GetAllAds failed: %v", err)
	}
	if len(allAdsBefore) != 0 {
		t.Fatalf("expected 0 custom ads before save, got %d", len(allAdsBefore))
	}

	// Seed published AD_IMAGE artifacts for custom image-only ads.
	img1URL := "/api/ads/images/0123456789abcdef0123456789abcdef.png"
	img2URL := "/api/ads/images/fedcba9876543210fedcba9876543210.jpg"
	for idx, key := range []string{
		"ads/0123456789abcdef0123456789abcdef.png",
		"ads/fedcba9876543210fedcba9876543210.jpg",
	} {
		opID := fmt.Sprintf("op-ad-%d", idx)
		owner := fmt.Sprintf("owner-%d", idx)
		if err := s.StageArtifact(ctx, DocumentArtifact{
			ObjectKey:      key,
			Kind:           ArtifactKindAdImage,
			OwnerID:        owner,
			SizeBytes:      128,
			SHA256Checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			OperationID:    opID,
			LeaseExpiresAt: time.Now().UTC().Add(5 * time.Minute),
		}); err != nil {
			t.Fatalf("StageArtifact(%s): %v", key, err)
		}
		if err := s.PublishArtifact(ctx, key, ArtifactKindAdImage, owner, opID, 128, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", time.Now().UTC()); err != nil {
			t.Fatalf("PublishArtifact(%s): %v", key, err)
		}
	}

	newAd1 := contracts.AdItem{
		ID:             "ad-custom-1",
		Title:          "Special Event",
		MobileImageURL: img1URL,
		KioskImageURL:  img2URL,
		SortOrder:      1,
		IsActive:       true,
	}
	if err := s.SaveAd(ctx, newAd1); err != nil {
		t.Fatalf("SaveAd failed: %v", err)
	}

	newAd2 := contracts.AdItem{
		ID:             "ad-custom-2",
		Title:          "Campus Fest",
		MobileImageURL: img1URL,
		KioskImageURL:  img2URL,
		SortOrder:      2,
		IsActive:       true,
	}
	if err := s.SaveAd(ctx, newAd2); err != nil {
		t.Fatalf("SaveAd 2 failed: %v", err)
	}

	allAds, err := s.GetAllAds(ctx)
	if err != nil {
		t.Fatalf("GetAllAds failed: %v", err)
	}
	if len(allAds) != 2 {
		t.Fatalf("expected 2 custom ads, got %d", len(allAds))
	}

	// Active ads must now be strictly the custom ads; default cards have disappeared.
	activeWithCustom, err := s.GetActiveAds(ctx)
	if err != nil {
		t.Fatalf("GetActiveAds failed: %v", err)
	}
	if len(activeWithCustom) != 2 {
		t.Fatalf("expected 2 active custom ads (defaults disappeared), got %d", len(activeWithCustom))
	}

	// Reorder
	if err := s.ReorderAds(ctx, []string{"ad-custom-2", "ad-custom-1"}); err != nil {
		t.Fatalf("ReorderAds failed: %v", err)
	}
	reordered, err := s.GetActiveAds(ctx)
	if err != nil {
		t.Fatalf("GetActiveAds failed: %v", err)
	}
	if reordered[0].ID != "ad-custom-2" {
		t.Errorf("expected first ad after reorder to be 'ad-custom-2', got %s", reordered[0].ID)
	}

	// Attempting to delete default card must fail
	if err := s.DeleteAd(ctx, "ad-quick-easy"); err == nil {
		t.Fatalf("DeleteAd on default card should fail")
	}

	// Delete both custom ads
	if err := s.DeleteAd(ctx, "ad-custom-1"); err != nil {
		t.Fatalf("DeleteAd custom 1 failed: %v", err)
	}
	if err := s.DeleteAd(ctx, "ad-custom-2"); err != nil {
		t.Fatalf("DeleteAd custom 2 failed: %v", err)
	}

	// When all custom ads are deleted, GetActiveAds must immediately fall back to the 3 defaults!
	fallbackAds, err := s.GetActiveAds(ctx)
	if err != nil {
		t.Fatalf("GetActiveAds after delete failed: %v", err)
	}
	if len(fallbackAds) != 3 {
		t.Fatalf("expected fallback to 3 default ads, got %d", len(fallbackAds))
	}
	if fallbackAds[0].Title != "Quick & Easy" {
		t.Errorf("expected fallback first ad to be 'Quick & Easy', got %q", fallbackAds[0].Title)
	}

	// Deleting an already-deleted ad returns ErrAdNotFound.
	if err := s.DeleteAd(ctx, "ad-custom-1"); err == nil {
		t.Fatalf("expected ErrAdNotFound on duplicate DeleteAd")
	}
}

func TestUpdateStaffPasswordRevokesSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_auth.db")

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	if err := s.BootstrapStaffAdmin(ctx, "admin", "initialpwd12"); err != nil {
		t.Fatalf("BootstrapStaffAdmin failed: %v", err)
	}

	// Create session via LoginStaff
	_, token, _, err := s.LoginStaff(ctx, "admin", "initialpwd12")
	if err != nil {
		t.Fatalf("LoginStaff failed: %v", err)
	}
	if user, err := s.ValidateStaffSession(ctx, token); err != nil || user.Username != "admin" {
		t.Fatalf("session should be valid initially: %v", err)
	}

	// Password < 12 characters should fail
	if err := s.UpdateStaffPassword(ctx, "admin", "initialpwd12", "short"); err == nil {
		t.Fatalf("expected error for password < 12 characters")
	}

	// Update password with valid length
	if err := s.UpdateStaffPassword(ctx, "admin", "initialpwd12", "newstrongpwd123"); err != nil {
		t.Fatalf("UpdateStaffPassword failed: %v", err)
	}

	// Session must now be revoked
	if _, err := s.ValidateStaffSession(ctx, token); err == nil {
		t.Fatalf("session should be revoked after password update")
	}

	// Old password must fail
	if _, _, _, err := s.LoginStaff(ctx, "admin", "initialpwd12"); err == nil {
		t.Fatalf("old password should fail")
	}

	// New password must succeed
	if _, _, _, err := s.LoginStaff(ctx, "admin", "newstrongpwd123"); err != nil {
		t.Fatalf("new password should succeed: %v", err)
	}
}

