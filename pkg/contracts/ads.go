package contracts

import "time"

type AdType string

const (
	AdTypeGradient AdType = "gradient"
	AdTypeImage    AdType = "image"
)

type AdItem struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	MobileImageURL string    `json:"mobile_image_url,omitempty"`
	KioskImageURL  string    `json:"kiosk_image_url,omitempty"`
	LinkURL        string    `json:"link_url,omitempty"`
	SortOrder      int       `json:"sort_order"`
	IsActive       bool      `json:"is_active"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`

	// Built-in system gradient fallback fields only (never stored for custom ads).
	Type        AdType `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	GradientC0  string `json:"gradient_c0,omitempty"` // #RRGGBB
	GradientC1  string `json:"gradient_c1,omitempty"`
	GradientC2  string `json:"gradient_c2,omitempty"`
}

