package ui

import (
	"fmt"
	"image"
	"strings"

	xdraw "golang.org/x/image/draw"
)

// renderReviewOrderAndPayment renders the unified Review Order & Payment screen.
func renderReviewOrderAndPayment(dst *image.RGBA, state ScreenState) {
	drawContentCard(dst)

	// Title & Subtitle at top of container
	drawText(dst, faceBold48, "Review Order & Payment", 100, 175, colorTextPrimary)
	drawText(dst, faceReg22, "Review your order details and total amount below", 100, 232, colorTextSecondary)

	summary := state.OrderSummary
	if summary == nil {
		return
	}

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
	drawText(dst, faceBold24, "Total Amount Due", 1015, topY+45, colorPaymentText)

	rupees := float64(summary.TotalPricePaise) / 100.0
	priceStr := fmt.Sprintf("Rs. %.2f", rupees)
	drawText(dst, faceBold56, priceStr, 1015, topY+95, colorPaymentText)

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
		drawTextCenteredInRect(dst, faceBold20, failLabel, qrBox, topY+150, colorErrorRed)
		drawTextCenteredInRect(dst, faceReg18, retryLabel, qrBox, topY+185, colorTextSecondary)
	} else {
		genLabel, labelColor := "Generating QR...", colorTextSecondary
		if state.PINLoading {
			genLabel, labelColor = "Preparing Session...", colorPrimaryBlue
		}
		drawTextCenteredInRect(dst, faceBold20, genLabel, qrBox, topY+160, labelColor)
		drawTextCenteredInRect(dst, faceReg20, "Please wait", qrBox, topY+195, colorTextSecondary)
	}

	// Demo Checkout badge below the QR box.
	checkoutBadge := image.Rect(1460, topY+365, 1800, topY+415)
	drawPill(dst, checkoutBadge, colorCheckoutBadgeBg, colorCheckoutBadgeBorder)
	drawTextCenteredInRect(dst, faceBold18, "Demo Checkout", checkoutBadge, topY+380, colorPaymentText)

	// Expiry Timer inside Right Card at the bottom (only once a valid session exists)
	if state.TimeoutSeconds > 0 && !state.PINLoading && strings.TrimSpace(state.SessionID) != "" {
		timerStr := fmt.Sprintf("Session expires in %ds", state.TimeoutSeconds)
		drawTextCenteredInRect(dst, faceBold18, timerStr, rightCard, bottomY-45, colorErrorRed)
	}

	// Inline Error / Notice Banner if present
	if strings.TrimSpace(state.PINError) != "" {
		errPill := image.Rect(100, 850, 1820, 895)
		drawPill(dst, errPill, colorPillRedBg, colorPillRedBorder)
		errMsg := strings.TrimSpace(state.PINError)
		drawTextCenteredInRect(dst, faceBold20, errMsg, errPill, 862, colorErrorRed)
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
