package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"xeroxgo/pkg/contracts"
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

// SeedDefaultAds cleans up legacy seeded default ad IDs from the custom ads table.
// Default ads are now permanent system fallbacks and not stored as custom ads.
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
	customAds, err := s.fetchAdsQuery(ctx, "SELECT id, title, description, ad_type, image_url, gradient_c0, gradient_c1, gradient_c2, link_url, sort_order, is_active, updated_at_ns FROM ads WHERE is_active = 1 AND id NOT IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue') ORDER BY sort_order ASC, created_at_ns ASC")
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
	return s.fetchAdsQuery(ctx, "SELECT id, title, description, ad_type, image_url, gradient_c0, gradient_c1, gradient_c2, link_url, sort_order, is_active, updated_at_ns FROM ads WHERE id NOT IN ('ad-quick-easy', 'ad-high-quality', 'ad-skip-queue') ORDER BY sort_order ASC, created_at_ns ASC")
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
			adTypeStr string
			isActive  int
			updatedNs int64
		)
		err := rows.Scan(
			&it.ID,
			&it.Title,
			&it.Description,
			&adTypeStr,
			&it.ImageURL,
			&it.GradientC0,
			&it.GradientC1,
			&it.GradientC2,
			&it.LinkURL,
			&it.SortOrder,
			&isActive,
			&updatedNs,
		)
		if err != nil {
			return nil, fmt.Errorf("fetch ads scan: %w", err)
		}
		it.Type = contracts.AdType(adTypeStr)
		it.IsActive = (isActive == 1)
		it.UpdatedAt = time.Unix(0, updatedNs).UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("fetch ads rows: %w", err)
	}

	return items, nil
}

// SaveAd creates or updates an ad item.
func (s *Store) SaveAd(ctx context.Context, ad contracts.AdItem) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("save ad: store is closed or nil")
	}
	if strings.TrimSpace(ad.ID) == "" {
		return fmt.Errorf("save ad: id cannot be empty")
	}
	if isSystemDefaultAdID(ad.ID) {
		return fmt.Errorf("system default card IDs are reserved and cannot be modified")
	}
	if strings.TrimSpace(ad.Title) == "" {
		return fmt.Errorf("save ad: title cannot be empty")
	}

	if ad.Type == "" {
		ad.Type = contracts.AdTypeGradient
	}
	if ad.GradientC0 == "" {
		ad.GradientC0 = "#1E3A8A"
	}
	if ad.GradientC1 == "" {
		ad.GradientC1 = "#2563EB"
	}
	if ad.GradientC2 == "" {
		ad.GradientC2 = "#4F46E5"
	}

	nowNs := time.Now().UTC().UnixNano()
	activeInt := 0
	if ad.IsActive {
		activeInt = 1
	}

	// Use standard SQLite/Postgres UPSERT syntax
	q := s.rebind(`INSERT INTO ads (
        id, title, description, ad_type, image_url,
        gradient_c0, gradient_c1, gradient_c2, link_url,
        sort_order, is_active, created_at_ns, updated_at_ns
    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
    ON CONFLICT(id) DO UPDATE SET
        title = excluded.title,
        description = excluded.description,
        ad_type = excluded.ad_type,
        image_url = excluded.image_url,
        gradient_c0 = excluded.gradient_c0,
        gradient_c1 = excluded.gradient_c1,
        gradient_c2 = excluded.gradient_c2,
        link_url = excluded.link_url,
        sort_order = excluded.sort_order,
        is_active = excluded.is_active,
        updated_at_ns = excluded.updated_at_ns;`)

	_, err := s.db.ExecContext(
		ctx,
		q,
		ad.ID,
		ad.Title,
		ad.Description,
		string(ad.Type),
		ad.ImageURL,
		ad.GradientC0,
		ad.GradientC1,
		ad.GradientC2,
		ad.LinkURL,
		ad.SortOrder,
		activeInt,
		nowNs,
		nowNs,
	)
	if err != nil {
		return fmt.Errorf("save ad: %w", err)
	}
	return nil
}

// DeleteAd deletes an ad by ID.
func (s *Store) DeleteAd(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("delete ad: store is closed or nil")
	}
	if isSystemDefaultAdID(id) {
		return fmt.Errorf("system default cards are permanent and cannot be deleted")
	}
	q := s.rebind("DELETE FROM ads WHERE id = ?")
	_, err := s.db.ExecContext(ctx, q, id)
	return err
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
	defer tx.Rollback()

	nowNs := time.Now().UTC().UnixNano()
	q := s.rebind("UPDATE ads SET sort_order = ?, updated_at_ns = ? WHERE id = ?")
	for i, id := range orderedIDs {
		if _, err := tx.ExecContext(ctx, q, i+1, nowNs, id); err != nil {
			return fmt.Errorf("reorder ads: exec %s: %w", id, err)
		}
	}

	return tx.Commit()
}

