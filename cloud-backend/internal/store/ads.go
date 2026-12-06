package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/pkg/contracts"
)

// pgAdLifecycleAdvisoryLockID is the dedicated PostgreSQL transaction-scoped advisory lock
// namespace for serializing advertisement reference mutations and AD_IMAGE deletion authorization.
// Distinct from 22615 (kiosk), 22616 (order), and 22617 (conversion_queue).
const pgAdLifecycleAdvisoryLockID = 22618

var (
	ErrAdNotFound           = errors.New("advertisement not found")
	ErrAdValidation         = errors.New("invalid advertisement payload")
	ErrAdArtifactInvalid    = errors.New("referenced advertisement image artifact is unavailable")
	ErrAdSystemCardReserved = errors.New("system default card IDs are reserved")
)

// systemDefaultAds defines the immutable 3 standard XeroxGO promo cards.
var systemDefaultAds = []contracts.AdItem{
	{
		ID:          "ad-quick-easy",
		Title:       "Quick & Easy",
		Description: "Direct UPI payment. No coins, no cash needed.",
		Type:        contracts.AdTypeGradient,
		GradientC0:  "#1E3A8A",
		GradientC1:  "#2563EB",
		GradientC2:  "#4F46E5",
		SortOrder:   1,
		IsActive:    true,
	},
	{
		ID:          "ad-high-quality",
		Title:       "High Quality Prints",
		Description: "Crisp laser documents ready in seconds.",
		Type:        contracts.AdTypeGradient,
		GradientC0:  "#065F46",
		GradientC1:  "#10B981",
		GradientC2:  "#059669",
		SortOrder:   2,
		IsActive:    true,
	},
	{
		ID:          "ad-skip-queue",
		Title:       "Skip The Queue",
		Description: "Pick up your print job with your 4-digit code.",
		Type:        contracts.AdTypeGradient,
		GradientC0:  "#581C87",
		GradientC1:  "#7C3AED",
		GradientC2:  "#D97706",
		SortOrder:   3,
		IsActive:    true,
	},
}

// GetSystemDefaultAds returns a copy of the 3 immutable system default promo cards.
func GetSystemDefaultAds() []contracts.AdItem {
	now := time.Now().UTC()
	res := make([]contracts.AdItem, len(systemDefaultAds))
	for i, ad := range systemDefaultAds {
		ad.UpdatedAt = now
		res[i] = ad
	}
	return res
}

func isSystemDefaultAdID(id string) bool {
	return id == "ad-quick-easy" || id == "ad-high-quality" || id == "ad-skip-queue"
}

func (s *Store) acquireAdLifecycleLock(ctx context.Context, tx *sql.Tx) (func(), error) {
	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1, hashtext('ad_lifecycle'));", pgAdLifecycleAdvisoryLockID); err != nil {
			return nil, fmt.Errorf("acquire ad lifecycle advisory lock: %w", err)
		}
		return func() {}, nil
	}
	s.adMu.Lock()
	return s.adMu.Unlock, nil
}

// SeedDefaultAds cleans up legacy seeded default ad IDs from the custom ads table.
// Default ads are permanent system fallbacks and are not stored in the custom ads table.
func (s *Store) SeedDefaultAds(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("seed ads: store is closed or nil")
	}
	q := s.rebind("DELETE FROM ads WHERE id IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue')")
	_, err := s.db.ExecContext(ctx, q)
	return err
}

// GetActiveAds returns all currently active custom ads.
// If no custom ads are active, it falls back to the 3 immutable system default cards.
func (s *Store) GetActiveAds(ctx context.Context) ([]contracts.AdItem, error) {
	customAds, err := s.fetchAdsQuery(ctx, "SELECT id, title, mobile_image_url, kiosk_image_url, link_url, sort_order, is_active, created_at_ns, updated_at_ns FROM ads WHERE is_active = 1 AND id NOT IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue') ORDER BY sort_order ASC, created_at_ns ASC")
	if err != nil {
		return nil, err
	}
	if len(customAds) == 0 {
		return GetSystemDefaultAds(), nil
	}
	return customAds, nil
}

// GetAllAds returns all user-configured custom ads, excluding system default cards.
func (s *Store) GetAllAds(ctx context.Context) ([]contracts.AdItem, error) {
	return s.fetchAdsQuery(ctx, "SELECT id, title, mobile_image_url, kiosk_image_url, link_url, sort_order, is_active, created_at_ns, updated_at_ns FROM ads WHERE id NOT IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue') ORDER BY sort_order ASC, created_at_ns ASC")
}

func (s *Store) fetchAdsQuery(ctx context.Context, q string) ([]contracts.AdItem, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("fetch ads: store is closed or nil")
	}

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("fetch ads: %w", err)
	}
	defer rows.Close()

	items := []contracts.AdItem{}
	for rows.Next() {
		var (
			it        contracts.AdItem
			isActive  int
			createdNs int64
			updatedNs int64
		)
		err := rows.Scan(
			&it.ID,
			&it.Title,
			&it.MobileImageURL,
			&it.KioskImageURL,
			&it.LinkURL,
			&it.SortOrder,
			&isActive,
			&createdNs,
			&updatedNs,
		)
		if err != nil {
			return nil, fmt.Errorf("fetch ads scan: %w", err)
		}
		it.IsActive = (isActive == 1)
		it.CreatedAt = time.Unix(0, createdNs).UTC()
		it.UpdatedAt = time.Unix(0, updatedNs).UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("fetch ads rows: %w", err)
	}

	return items, nil
}

func validateAdForSave(ad *contracts.AdItem) (mobileKey, kioskKey string, err error) {
	ad.ID = strings.TrimSpace(ad.ID)
	ad.Title = strings.TrimSpace(ad.Title)
	ad.MobileImageURL = strings.TrimSpace(ad.MobileImageURL)
	ad.KioskImageURL = strings.TrimSpace(ad.KioskImageURL)
	ad.LinkURL = strings.TrimSpace(ad.LinkURL)

	if ad.ID == "" {
		return "", "", fmt.Errorf("%w: id cannot be empty", ErrAdValidation)
	}
	if isSystemDefaultAdID(ad.ID) {
		return "", "", ErrAdSystemCardReserved
	}
	if ad.Title == "" {
		return "", "", fmt.Errorf("%w: title is required", ErrAdValidation)
	}
	if ad.Type != "" || strings.TrimSpace(ad.Description) != "" ||
		strings.TrimSpace(ad.GradientC0) != "" || strings.TrimSpace(ad.GradientC1) != "" || strings.TrimSpace(ad.GradientC2) != "" {
		return "", "", fmt.Errorf("%w: custom gradient and description fields are not supported", ErrAdValidation)
	}
	if ad.LinkURL != "" && !strings.HasPrefix(ad.LinkURL, "http://") && !strings.HasPrefix(ad.LinkURL, "https://") {
		return "", "", fmt.Errorf("%w: link_url must begin with http:// or https://", ErrAdValidation)
	}
	if ad.MobileImageURL != "" {
		_, key, ok := objectstore.ParseAdImageURL(ad.MobileImageURL)
		if !ok {
			return "", "", fmt.Errorf("%w: invalid mobile_image_url", ErrAdValidation)
		}
		mobileKey = key
	}
	if ad.KioskImageURL != "" {
		_, key, ok := objectstore.ParseAdImageURL(ad.KioskImageURL)
		if !ok {
			return "", "", fmt.Errorf("%w: invalid kiosk_image_url", ErrAdValidation)
		}
		kioskKey = key
	}
	if ad.IsActive && (mobileKey == "" || kioskKey == "") {
		return "", "", fmt.Errorf("%w: active advertisements require both mobile_image_url and kiosk_image_url", ErrAdValidation)
	}
	return mobileKey, kioskKey, nil
}

func (s *Store) requireAvailableAdArtifactTx(ctx context.Context, tx *sql.Tx, rawURL, key string, nowNS int64) error {
	if key == "" {
		return nil
	}
	var kind, state string
	var sizeBytes, updatedNS int64
	err := tx.QueryRowContext(ctx, s.rebind(`
SELECT kind, state, size_bytes, updated_at_ns
FROM document_artifacts
WHERE object_key = ?;
`), key).Scan(&kind, &state, &sizeBytes, &updatedNS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s not found", ErrAdArtifactInvalid, key)
		}
		return fmt.Errorf("verify ad artifact %s: %w", key, err)
	}
	if kind != ArtifactKindAdImage || state != ArtifactStateAvailable || sizeBytes <= 0 {
		return fmt.Errorf("%w: %s is %s/%s", ErrAdArtifactInvalid, key, kind, state)
	}

	cutoffNS := nowNS - int64(time.Hour)
	if updatedNS <= cutoffNS {
		var refCount int
		if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT COUNT(*)
FROM ads
WHERE mobile_image_url = ? OR kiosk_image_url = ?;
`), rawURL, rawURL).Scan(&refCount); err != nil {
			return fmt.Errorf("check ad artifact references %s: %w", key, err)
		}
		if refCount == 0 {
			return fmt.Errorf("%w: %s expired before attachment", ErrAdArtifactInvalid, key)
		}
	}
	return nil
}

func (s *Store) markUnreferencedAdImagesDeletePendingTx(ctx context.Context, tx *sql.Tx, candidateURLs []string, nowNS int64) error {
	seen := make(map[string]struct{}, len(candidateURLs))
	for _, rawURL := range candidateURLs {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		if _, dup := seen[rawURL]; dup {
			continue
		}
		seen[rawURL] = struct{}{}

		_, key, ok := objectstore.ParseAdImageURL(rawURL)
		if !ok {
			continue
		}

		var refCount int
		if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT COUNT(*)
FROM ads
WHERE mobile_image_url = ? OR kiosk_image_url = ?;
`), rawURL, rawURL).Scan(&refCount); err != nil {
			return fmt.Errorf("count ad image references for %s: %w", rawURL, err)
		}
		if refCount > 0 {
			continue
		}

		if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE object_key = ? AND kind = ? AND state = ?;
`), ArtifactStateDeletePending, nowNS, nowNS, key, ArtifactKindAdImage, ArtifactStateAvailable); err != nil {
			return fmt.Errorf("mark unreferenced ad image %s delete pending: %w", key, err)
		}
	}
	return nil
}

// SaveAd creates or updates an image-only advertisement atomically under the ad lifecycle lock.
// Referenced artwork must be AVAILABLE AD_IMAGE artifacts, and unreferenced replaced images
// are marked DELETE_PENDING.
func (s *Store) SaveAd(ctx context.Context, ad contracts.AdItem) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("save ad: store is closed or nil")
	}
	mobileKey, kioskKey, err := validateAdForSave(&ad)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save ad: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	unlock, err := s.acquireAdLifecycleLock(ctx, tx)
	if err != nil {
		return err
	}
	defer unlock()

	nowNs := s.authoritativeNow(time.Time{}).UTC().UnixNano()
	if err := s.requireAvailableAdArtifactTx(ctx, tx, ad.MobileImageURL, mobileKey, nowNs); err != nil {
		return err
	}
	if kioskKey != "" && kioskKey != mobileKey {
		if err := s.requireAvailableAdArtifactTx(ctx, tx, ad.KioskImageURL, kioskKey, nowNs); err != nil {
			return err
		}
	}

	var prevMobileURL, prevKioskURL string
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT mobile_image_url, kiosk_image_url
FROM ads
WHERE id = ?;
`), ad.ID).Scan(&prevMobileURL, &prevKioskURL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("save ad: query existing: %w", err)
	}

	activeInt := 0
	if ad.IsActive {
		activeInt = 1
	}

	q := s.rebind(`INSERT INTO ads (
        id, title, mobile_image_url, kiosk_image_url, link_url,
        sort_order, is_active, created_at_ns, updated_at_ns
    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
    ON CONFLICT(id) DO UPDATE SET
        title = excluded.title,
        mobile_image_url = excluded.mobile_image_url,
        kiosk_image_url = excluded.kiosk_image_url,
        link_url = excluded.link_url,
        sort_order = excluded.sort_order,
        is_active = excluded.is_active,
        updated_at_ns = excluded.updated_at_ns;`)

	if _, err := tx.ExecContext(
		ctx,
		q,
		ad.ID,
		ad.Title,
		ad.MobileImageURL,
		ad.KioskImageURL,
		ad.LinkURL,
		ad.SortOrder,
		activeInt,
		nowNs,
		nowNs,
	); err != nil {
		return fmt.Errorf("save ad: %w", err)
	}

	var replaced []string
	if prevMobileURL != "" && prevMobileURL != ad.MobileImageURL && prevMobileURL != ad.KioskImageURL {
		replaced = append(replaced, prevMobileURL)
	}
	if prevKioskURL != "" && prevKioskURL != ad.MobileImageURL && prevKioskURL != ad.KioskImageURL {
		replaced = append(replaced, prevKioskURL)
	}
	if err := s.markUnreferencedAdImagesDeletePendingTx(ctx, tx, replaced, nowNs); err != nil {
		return err
	}

	return tx.Commit()
}

// DeleteAd deletes an advertisement by ID under the ad lifecycle lock and marks any
// no-longer-referenced AD_IMAGE artifacts as DELETE_PENDING.
func (s *Store) DeleteAd(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("delete ad: store is closed or nil")
	}
	id = strings.TrimSpace(id)
	if isSystemDefaultAdID(id) {
		return ErrAdSystemCardReserved
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete ad: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	unlock, err := s.acquireAdLifecycleLock(ctx, tx)
	if err != nil {
		return err
	}
	defer unlock()

	var prevMobileURL, prevKioskURL string
	err = tx.QueryRowContext(ctx, s.rebind(`
SELECT mobile_image_url, kiosk_image_url
FROM ads
WHERE id = ?;
`), id).Scan(&prevMobileURL, &prevKioskURL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAdNotFound
		}
		return fmt.Errorf("delete ad: query existing: %w", err)
	}

	if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM ads WHERE id = ?;"), id); err != nil {
		return fmt.Errorf("delete ad: %w", err)
	}

	nowNs := s.authoritativeNow(time.Time{}).UTC().UnixNano()
	if err := s.markUnreferencedAdImagesDeletePendingTx(ctx, tx, []string{prevMobileURL, prevKioskURL}, nowNs); err != nil {
		return err
	}

	return tx.Commit()
}

// ReorderAds updates sort_order for multiple ads sequentially in a single transaction.
func (s *Store) ReorderAds(ctx context.Context, orderedIDs []string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("reorder ads: store is closed or nil")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reorder ads: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowNs := s.authoritativeNow(time.Time{}).UTC().UnixNano()
	q := s.rebind("UPDATE ads SET sort_order = ?, updated_at_ns = ? WHERE id = ?")
	for i, id := range orderedIDs {
		if _, err := tx.ExecContext(ctx, q, i+1, nowNs, id); err != nil {
			return fmt.Errorf("reorder ads: exec %s: %w", id, err)
		}
	}

	return tx.Commit()
}

// AuthorizeAbandonedAdImagesCleanup transitions AVAILABLE AD_IMAGE artifacts that have remained
// unattached to any advertisement for at least one hour after publication to DELETE_PENDING.
func (s *Store) AuthorizeAbandonedAdImagesCleanup(ctx context.Context, now time.Time, limit int) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store not initialized")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("abandoned ad images cleanup: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	unlock, err := s.acquireAdLifecycleLock(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer unlock()

	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()
	cutoffNS := now.UTC().Add(-1 * time.Hour).UnixNano()

	rows, err := tx.QueryContext(ctx, s.rebind(`
SELECT da.object_key
FROM document_artifacts da
WHERE da.kind = ?
  AND da.state = ?
  AND da.updated_at_ns <= ?
  AND NOT EXISTS (
      SELECT 1 FROM ads a
      WHERE a.mobile_image_url = ('/api/ads/images/' || substr(da.object_key, 5))
         OR a.kiosk_image_url = ('/api/ads/images/' || substr(da.object_key, 5))
  )
ORDER BY da.updated_at_ns ASC
LIMIT ?;
`), ArtifactKindAdImage, ArtifactStateAvailable, cutoffNS, limit)
	if err != nil {
		return 0, fmt.Errorf("abandoned ad images cleanup: query: %w", err)
	}

	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("abandoned ad images cleanup: scan: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("abandoned ad images cleanup: rows: %w", err)
	}
	_ = rows.Close()

	marked := 0
	for _, k := range keys {
		res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE object_key = ? AND kind = ? AND state = ?;
`), ArtifactStateDeletePending, nowNS, nowNS, k, ArtifactKindAdImage, ArtifactStateAvailable)
		if err != nil {
			return 0, fmt.Errorf("abandoned ad images cleanup: mark %s: %w", k, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			marked += int(n)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("abandoned ad images cleanup: commit: %w", err)
	}
	return marked, nil
}
