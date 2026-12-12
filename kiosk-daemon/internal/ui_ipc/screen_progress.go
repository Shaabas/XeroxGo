package ui_ipc

import (
	"fmt"
	"image"
	"image/color"
	"strings"
)

func renderDownloading(dst *image.RGBA, state ScreenState) {
	card := image.Rect(40, 110, 1880, 1040)
	fillRoundedRect(dst, card, 24, colorCardBg)
	strokeRoundedRect(dst, card, 24, 2, colorBorder)

	// Bigger Title (56px) - Layman's terms
	drawText(dst, faceBold56, "Receiving Your Document...", 100, 190, colorPrimaryBlue)

	msg := state.Message
	if strings.TrimSpace(msg) == "" {
		msg = "Your file is being sent to the printer. This only takes a few seconds."
	}
	// Bigger Subtitle (32px)
	drawText(dst, faceReg32, msg, 100, 270, colorTextPrimary)

	if strings.TrimSpace(state.Detail) != "" {
		detailPill := image.Rect(100, 345, 800, 405)
		drawPill(dst, detailPill, colorPillBlueBg, colorPillBlueBorder)
		drawText(dst, faceBold22, state.Detail, 130, 365, colorPrimaryBlue)
	}

	// Progress Bar: 1680x60 at Y: 480
	drawProgressBar(dst, 100, 480, 1680, 60, state.ProgressPercent, 100, colorPrimaryBlue)

	// Bigger Progress Status (32px Bold)
	pctText := fmt.Sprintf("Getting ready: %d%% completed", state.ProgressPercent)
	drawText(dst, faceBold32, pctText, 100, 575, colorTextPrimary)

	// Bigger Guidance Note (24px) - Layman's terms
	drawText(dst, faceReg24, "Printing will start automatically as soon as the file finishes loading.", 100, 640, colorTextSecondary)
}

func renderPrinting(dst *image.RGBA, state ScreenState) {
	card := image.Rect(40, 110, 1880, 1040)
	fillRoundedRect(dst, card, 24, colorCardBg)
	strokeRoundedRect(dst, card, 24, 2, colorBorder)

	// Bigger Title (56px) - Layman's terms
	drawText(dst, faceBold56, "Printing Your Document...", 100, 190, colorPrimaryBlue)

	msg := state.Message
	if strings.TrimSpace(msg) == "" {
		msg = "Your pages are printing right now. Please wait a moment..."
	}
	// Bigger Subtitle (32px)
	drawText(dst, faceReg32, msg, 100, 270, colorTextPrimary)

	// Counter Pill aligned in metadata row with larger font (28px Bold)
	counterText := fmt.Sprintf("Page %d of %d", state.CurrentPage, state.TotalPages)
	counterPill := image.Rect(100, 345, 360, 405)
	drawPill(dst, counterPill, colorPillBlueBg, colorPillBlueBorder)
	cW := measureTextWidth(faceBold28, counterText)
	drawText(dst, faceBold28, counterText, counterPill.Min.X+(counterPill.Dx()-cW)/2, 362, colorPrimaryBlue)

	if strings.TrimSpace(state.Detail) != "" {
		detailPill := image.Rect(385, 345, 1100, 405)
		drawPill(dst, detailPill, colorBgSlate, colorBorder)
		drawText(dst, faceBold22, state.Detail, 415, 365, colorTextSecondary)
	}

	// Progress Bar: 1680x60 at Y: 480
	drawProgressBar(dst, 100, 480, 1680, 60, state.CurrentPage, state.TotalPages, colorPrimaryBlue)

	// Bigger Progress Status (32px Bold) - Layman's terms
	subProgress := fmt.Sprintf("Printing: %d of %d pages completed", state.CurrentPage, state.TotalPages)
	drawText(dst, faceBold32, subProgress, 100, 575, colorTextPrimary)
}

func progressBarFillWidth(innerBarWidth, current, total int) int {
	if innerBarWidth <= 0 || total <= 0 || current <= 0 {
		return 0
	}
	if current >= total {
		return innerBarWidth
	}
	return (innerBarWidth * current) / total
}

func drawProgressBar(dst *image.RGBA, x, y, width, height, current, total int, fillColor color.RGBA) {
	outerRect := image.Rect(x, y, x+width, y+height)
	fillRect(dst, outerRect, colorBarBg)
	strokeRect(dst, outerRect, 2, colorBorder)

	innerW := width - 4
	innerH := height - 4
	fillW := progressBarFillWidth(innerW, current, total)
	if fillW > 0 {
		fillRect(dst, image.Rect(x+2, y+2, x+2+fillW, y+2+innerH), fillColor)
	}
}
