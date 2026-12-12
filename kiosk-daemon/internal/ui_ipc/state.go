package ui_ipc

import (
	"fmt"
	"strings"
)

type ScreenMode string

const (
	ModeIdle           ScreenMode = "IDLE"
	ModePINEntry       ScreenMode = "PIN_ENTRY"
	ModePaymentPending ScreenMode = "PAYMENT_PENDING"
	ModeDownloading    ScreenMode = "DOWNLOADING"
	ModePrinting       ScreenMode = "PRINTING"
	ModeCompleted      ScreenMode = "COMPLETED"
	ModeError          ScreenMode = "ERROR"
)

// OrderSummary holds the safe, authoritative order details displayed on the kiosk screen.
type OrderSummary struct {
	OrderID         string
	TotalPricePaise int64
	TotalPages      int
	TotalSheets     int
	Copies          int
	Duplex          string // "simplex", "long_edge", "short_edge"
	ColorMode       string // "mono", "color"
}

type ScreenState struct {
	Mode            ScreenMode
	QRContent       string
	Message         string
	Detail          string
	ProgressPercent int
	CurrentPage     int
	TotalPages      int
	PrinterModel    string
	AdSlideIndex    int     // 0: Quick & Easy, 1: High Quality Prints, 2: Skip The Queue
	TransitionFrom  int     // -1 if static; 0, 1, or 2 if transitioning from that slide
	TransitionProg  float64 // 0.0 to 1.0 progress of slide transition

	// PIN entry & transaction state (Phase PIN-2 & PIN-3)
	PINDigits          string        // Current buffer (0 to 4 numeric characters)
	PINLoading         bool          // True while cloud lookup is in progress
	PINError           string        // User-facing sanitized error message
	PINErrorRetry      bool          // Explicit controller-provided eligibility for Confirm retry
	PrintReleaseFailed bool          // True when paid-order physical print release failed (no Confirm retry)
	OrderSummary       *OrderSummary // Authoritative order details when lookup succeeds
	SessionID          string        // Active transaction session ID (Phase PIN-3)
	TimeoutSeconds     int           // Countdown seconds before returning to idle screen

	// Dedicated error screen presentation (UI-01)
	ErrorTitle       string
	ErrorDescription string
	ErrorInstruction string
	ErrorCode        string
}

// Validate checks that the ScreenState has valid mode and range values.
func (state ScreenState) Validate() error {
	switch state.Mode {
	case ModeIdle:
		if strings.TrimSpace(state.QRContent) == "" {
			return fmt.Errorf("idle mode: QRContent cannot be empty or whitespace-only")
		}
	case ModeDownloading:
		if state.ProgressPercent < 0 || state.ProgressPercent > 100 {
			return fmt.Errorf("downloading mode: ProgressPercent must be between 0 and 100, got %d", state.ProgressPercent)
		}
	case ModePrinting:
		if state.TotalPages < 1 {
			return fmt.Errorf("printing mode: TotalPages must be >= 1, got %d", state.TotalPages)
		}
		if state.CurrentPage < 0 || state.CurrentPage > state.TotalPages {
			return fmt.Errorf("printing mode: CurrentPage must be between 0 and TotalPages (%d), got %d", state.TotalPages, state.CurrentPage)
		}
	case ModeCompleted:
		// Valid
	case ModeError:
		// Valid
	case ModePINEntry:
		if len(state.PINDigits) > 4 {
			return fmt.Errorf("pin_entry mode: PINDigits length cannot exceed 4 digits, got %d", len(state.PINDigits))
		}
	case ModePaymentPending:
		if state.OrderSummary == nil {
			return fmt.Errorf("payment_pending mode: OrderSummary cannot be nil")
		}
		if state.OrderSummary.TotalPages < 1 {
			return fmt.Errorf("payment_pending mode: TotalPages must be >= 1, got %d", state.OrderSummary.TotalPages)
		}
		if state.OrderSummary.TotalSheets < 1 {
			return fmt.Errorf("payment_pending mode: TotalSheets must be >= 1, got %d", state.OrderSummary.TotalSheets)
		}
		if state.OrderSummary.Copies < 1 {
			return fmt.Errorf("payment_pending mode: Copies must be >= 1, got %d", state.OrderSummary.Copies)
		}
	default:
		return fmt.Errorf("unsupported screen mode: %q", state.Mode)
	}
	return nil
}
