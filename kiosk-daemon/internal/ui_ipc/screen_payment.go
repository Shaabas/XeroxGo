package ui_ipc

import (
	"fmt"
	"image"
	"image/color"
	"strings"

	xdraw "golang.org/x/image/draw"
)

// renderReviewOrderAndPayment renders the unified Review Order & Payment screen.
func renderReviewOrderAndPayment(dst *image.RGBA, state ScreenState) {
	card := image.Rect(40, 110, 1880, 1040)
	fillRoundedRect(dst, card, 24, colorCardBg)
	strokeRoundedRect(dst, card, 24, 2, colorBorder)

	// Title & Subtitle at top of container
	drawText(dst, faceBold48, "Review Order & Payment", 100, 175, colorTextPrimary)
	drawText(dst, faceReg22, "Review your order details and total amount below", 100, 232, colorTextSecondary)

	summary := state.OrderSummary
	if summary == nil {
		return
	}

	colorEmeraldGreen := color.RGBA{R: 4, G: 120, B: 87, A: 255}

	topY := 320
	cardH := 510
	bottomY := topY + cardH

	// 1. LEFT CARD: Order Details (NO separators, Order ID at top!)
	leftCard := image.Rect(100, topY, 940, bottomY)
	fillRoundedRect(dst, leftCard, 20, colorBgSlate)
	strokeRoundedRect(dst, leftCard, 20, 2, colorBorder)

	drawText(dst, faceBold28, "Order Details", 140, topY+45, colorTextPrimary)

	duplexDesc := "Single-sided (Simplex)"
	if summary.Duplex == "long_edge" || summary.Duplex == "short_edge" {
		duplexDesc = "Double-sided (Duplex)"
	}
	colorDesc := "Black & White (Mono)"
	if strings.ToLower(summary.ColorMode) == "color" {
		colorDesc = "Full Color"
	}
	copiesDesc := fmt.Sprintf("%d copy", summary.Copies)
	if summary.Copies > 1 {
		copiesDesc = fmt.Sprintf("%d copies", summary.Copies)
	}

	specs := []struct {
		label string
		val   string
	}{
		{"Order ID", summary.OrderID},
		{"Total Document Pages", fmt.Sprintf("%d pages", summary.TotalPages)},
		{"Physical Sheets to Print", fmt.Sprintf("%d sheets (A4 Plain)", summary.TotalSheets)},
		{"Copies Requested", copiesDesc},
		{"Print Sides", duplexDesc},
		{"Color Mode", colorDesc},
	}

	yRow := topY + 105
	rowSpacing := 62
	for _, sp := range specs {
		drawText(dst, faceReg22, sp.label, 140, yRow, colorTextSecondary)
		vW := measureTextWidth(faceBold22, sp.val)
		drawText(dst, faceBold22, sp.val, 900-vW, yRow, colorTextPrimary)
		yRow += rowSpacing
	}

	// 2. RIGHT CARD: Total Amount Due (Same Width 840px, Same Height 510px)
	rightCard := image.Rect(980, topY, 1820, bottomY)
	fillRoundedRect(dst, rightCard, 20, colorPillGreenBg)
	strokeRoundedRect(dst, rightCard, 20, 2, colorPillGreenBorder)

	// Left portion: Price & Verification note
	drawText(dst, faceBold24, "Total Amount Due", 1015, topY+45, colorEmeraldGreen)

	rupees := float64(summary.TotalPricePaise) / 100.0
	priceStr := fmt.Sprintf("Rs. %.2f", rupees)
	drawText(dst, faceBold56, priceStr, 1015, topY+95, colorEmeraldGreen)

	drawText(dst, faceReg20, "incl. of all taxes", 1015, topY+175, colorTextSecondary)

	// Status note
	drawText(dst, faceReg18, "Printing begins automatically once", 1015, topY+255, colorTextSecondary)
	drawText(dst, faceReg18, "payment is verified.", 1015, topY+285, colorTextSecondary)

	// Right portion: Dynamic UPI QR Code
	qrBox := image.Rect(1475, topY+35, 1785, topY+345) // 310x310
	fillRoundedRect(dst, qrBox, 16, colorCardBg)
	strokeRoundedRect(dst, qrBox, 16, 1, colorBorder)

	if strings.TrimSpace(state.QRContent) != "" {
		qrImg, err := getQRCodeImage(state.QRContent)
		if err == nil && qrImg != nil {
			qrTarget := image.Rect(1490, topY+50, 1770, topY+330) // 280x280
			xdraw.NearestNeighbor.Scale(dst, qrTarget, qrImg, qrImg.Bounds(), xdraw.Over, nil)
		}
	} else if strings.TrimSpace(state.PINError) != "" {
		failLabel, retryLabel := paymentPendingErrorLabels(state)
		fW := measureTextWidth(faceBold20, failLabel)
		drawText(dst, faceBold20, failLabel, qrBox.Min.X+(qrBox.Dx()-fW)/2, topY+150, colorErrorRed)
		rW := measureTextWidth(faceReg18, retryLabel)
		drawText(dst, faceReg18, retryLabel, qrBox.Min.X+(qrBox.Dx()-rW)/2, topY+185, colorTextSecondary)
	} else if state.PINLoading {
		genLabel := "Preparing Session..."
		gW := measureTextWidth(faceBold20, genLabel)
		drawText(dst, faceBold20, genLabel, qrBox.Min.X+(qrBox.Dx()-gW)/2, topY+160, colorPrimaryBlue)
		waitLabel := "Please wait"
		wW := measureTextWidth(faceReg20, waitLabel)
		drawText(dst, faceReg20, waitLabel, qrBox.Min.X+(qrBox.Dx()-wW)/2, topY+195, colorTextSecondary)
	} else {
		genLabel := "Generating QR..."
		gW := measureTextWidth(faceBold20, genLabel)
		drawText(dst, faceBold20, genLabel, qrBox.Min.X+(qrBox.Dx()-gW)/2, topY+160, colorTextSecondary)
		waitLabel := "Please wait"
		wW := measureTextWidth(faceReg20, waitLabel)
		drawText(dst, faceReg20, waitLabel, qrBox.Min.X+(qrBox.Dx()-wW)/2, topY+195, colorTextSecondary)
	}

	// Matching Mint-Green Demo Checkout Pill below QR box
	upiPill := image.Rect(1460, topY+365, 1800, topY+415)
	pillBg := color.RGBA{R: 209, G: 250, B: 229, A: 255}     // Mint green accent #D1FAE5
	pillBorder := color.RGBA{R: 167, G: 243, B: 208, A: 255} // Emerald border #A7F3D0
	drawPill(dst, upiPill, pillBg, pillBorder)
	upiText := "Demo Checkout"
	upiW := measureTextWidth(faceBold18, upiText)
	drawText(dst, faceBold18, upiText, upiPill.Min.X+(upiPill.Dx()-upiW)/2, topY+380, colorEmeraldGreen)

	// Expiry Timer inside Right Card at the bottom (only once a valid session exists)
	if state.TimeoutSeconds > 0 && !state.PINLoading && strings.TrimSpace(state.SessionID) != "" {
		timerStr := fmt.Sprintf("Session expires in %ds", state.TimeoutSeconds)
		timW := measureTextWidth(faceBold18, timerStr)
		timerY := bottomY - 45
		timerX := rightCard.Min.X + (rightCard.Dx()-timW)/2
		drawText(dst, faceBold18, timerStr, timerX, timerY, colorErrorRed)
	}

	// Inline Error / Notice Banner if present
	if strings.TrimSpace(state.PINError) != "" {
		errPill := image.Rect(100, 850, 1820, 895)
		drawPill(dst, errPill, colorPillRedBg, colorPillRedBorder)
		errMsg := strings.TrimSpace(state.PINError)
		eW := measureTextWidth(faceBold20, errMsg)
		drawText(dst, faceBold20, errMsg, errPill.Min.X+(errPill.Dx()-eW)/2, 862, colorErrorRed)
	}

	// Centered cancel instruction in gray text where buttons used to be
	cancelText := "Press 'Esc' to Cancel checkout"
	cW := measureTextWidth(faceReg22, cancelText)
	cancelX := (ScreenWidth - cW) / 2
	cancelY := 935
	drawText(dst, faceReg22, cancelText, cancelX, cancelY, colorTextSecondary)
}

func paymentPendingErrorLabels(state ScreenState) (string, string) {
	if state.PrintReleaseFailed {
		return "Print Release Failed", "Press Esc to return"
	}
	if state.PINErrorRetry {
		return "QR Unavailable", "Press Confirm to retry"
	}
	return "QR Unavailable", "Press Esc to return"
}

func renderPaymentPending(dst *image.RGBA, state ScreenState) {
	renderReviewOrderAndPayment(dst, state)
}
