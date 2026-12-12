package main

import "xeroxgo/kiosk-daemon/internal/ui"

const (
	portalURL   = "https://xeroxgo.invalid/"
	checkoutURL = "https://xeroxgo.invalid/pay/preview-token"
)

type fixture struct {
	name  string
	state ui.ScreenState
}

type screenGroup struct {
	name     string
	fixtures []fixture
}

func pinState(digits string) ui.ScreenState {
	return ui.ScreenState{
		Mode: ui.ModePINEntry, QRContent: portalURL, TransitionFrom: -1, PINDigits: digits,
	}
}

func previewFixtures() []screenGroup {
	pinVerifying := pinState("1234")
	pinVerifying.PINLoading = true
	pinInvalid := pinState("")
	pinInvalid.PINError = "Invalid or expired PIN. Please try again."

	summary := &ui.OrderSummary{
		OrderID: "preview-order", TotalPricePaise: 2500, TotalPages: 5,
		TotalSheets: 3, Copies: 1, Duplex: "long_edge", ColorMode: "mono",
	}
	preparing := ui.ScreenState{Mode: ui.ModePaymentPending, OrderSummary: summary, PINLoading: true}
	generating := ui.ScreenState{
		Mode: ui.ModePaymentPending, OrderSummary: summary, SessionID: "preview-session", TimeoutSeconds: 120,
	}
	active := generating
	active.QRContent, active.TimeoutSeconds = checkoutURL, 95
	// Synthetic renderer-only diagnostic state. Production checkout expiration returns to idle.
	terminal := generating
	terminal.PINError = "Print session expired. Please press Esc and try again."
	terminal.TimeoutSeconds = 0
	retryable := generating
	retryable.PINError = "Failed to load payment QR. Press Confirm to retry."
	retryable.PINErrorRetry = true
	releaseFailed := generating
	releaseFailed.PINError = "Unable to release print job. Please ask attendant for assistance."
	releaseFailed.PrintReleaseFailed = true

	return []screenGroup{
		{"idle", []fixture{
			{"idle-default", ui.ScreenState{Mode: ui.ModeIdle, QRContent: portalURL, TransitionFrom: -1}},
			{"idle-alternate-ad", ui.ScreenState{Mode: ui.ModeIdle, QRContent: portalURL, TransitionFrom: -1, AdSlideIndex: 1}},
		}},
		{"pin", []fixture{
			{"pin-empty", pinState("")},
			{"pin-partial", pinState("12")},
			{"pin-complete", pinState("1234")},
			{"pin-verifying", pinVerifying},
			{"pin-invalid", pinInvalid},
		}},
		{"payment", []fixture{
			{"payment-preparing", preparing},
			{"payment-generating-qr", generating},
			{"payment-active", active},
			{"payment-retryable-error", retryable},
			{"payment-terminal-error", terminal},
			{"payment-release-failed", releaseFailed},
		}},
		{"downloading", []fixture{
			{"downloading-start", ui.ScreenState{Mode: ui.ModeDownloading}},
			{"downloading-progress", ui.ScreenState{Mode: ui.ModeDownloading, ProgressPercent: 50}},
			{"downloading-finished", ui.ScreenState{Mode: ui.ModeDownloading, ProgressPercent: 100}},
		}},
		{"printing", []fixture{
			{"printing-start", ui.ScreenState{Mode: ui.ModePrinting, TotalPages: 5, PrinterModel: "Preview Printer"}},
			{"printing-progress", ui.ScreenState{Mode: ui.ModePrinting, CurrentPage: 3, TotalPages: 5, PrinterModel: "Preview Printer"}},
			{"printing-final-page", ui.ScreenState{Mode: ui.ModePrinting, CurrentPage: 5, TotalPages: 5, PrinterModel: "Preview Printer"}},
		}},
		{"completed", []fixture{
			{"completed", ui.ScreenState{Mode: ui.ModeCompleted}},
		}},
		{"error", []fixture{
			{"error-unavailable", errorState("Temporarily Unavailable", "Printing services are currently unavailable.", "XG-301")},
			{"error-paper-jam", errorState("Paper Jam", "A paper jam has been detected inside the printer.", "XG-101")},
			{"error-paper-empty", errorState("Out of Paper", "The printer has run out of paper.", "XG-102")},
		}},
	}
}

// These sample fault snapshots use the diagnostic codes and copy in spooler/error_presentation.go.
func errorState(title, description, code string) ui.ScreenState {
	return ui.ScreenState{
		Mode: ui.ModeError, Message: title, Detail: description,
		ErrorTitle: title, ErrorDescription: description, ErrorCode: code,
		ErrorInstruction: "Please try again later.",
	}
}
