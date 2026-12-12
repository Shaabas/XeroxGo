package ui

import (
	"fmt"
	"image"
	"image/color"
	"strings"
)

func renderDownloading(dst *image.RGBA, state ScreenState) {
	msg := state.Message
	if strings.TrimSpace(msg) == "" {
		msg = "Your file is being sent to the printer. This only takes a few seconds."
	}
	drawProgressHeading(dst, "Receiving Your Document...", msg)

	if strings.TrimSpace(state.Detail) != "" {
		detailPill := image.Rect(100, 345, 800, 405)
		drawPill(dst, detailPill, colorPillBlueBg, colorPillBlueBorder)
		drawText(dst, faceBold22, state.Detail, 130, 365, colorPrimaryBlue)
	}

	status := fmt.Sprintf("Getting ready: %d%% completed", state.ProgressPercent)
	drawProgressStatus(dst, state.ProgressPercent, 100, status)

	// Bigger Guidance Note (24px) - Layman's terms
	drawText(dst, faceReg24, "Printing will start automatically as soon as the file finishes loading.", 100, 640, colorTextSecondary)
}

func renderPrinting(dst *image.RGBA, state ScreenState) {
	msg := state.Message
	if strings.TrimSpace(msg) == "" {
		msg = "Your pages are printing right now. Please wait a moment..."
	}
	drawProgressHeading(dst, "Printing Your Document...", msg)

	// Counter Pill aligned in metadata row with larger font (28px Bold)
	counterText := fmt.Sprintf("Page %d of %d", state.CurrentPage, state.TotalPages)
	counterPill := image.Rect(100, 345, 360, 405)
	drawPill(dst, counterPill, colorPillBlueBg, colorPillBlueBorder)
	drawTextCenteredInRect(dst, faceBold28, counterText, counterPill, 362, colorPrimaryBlue)

	if strings.TrimSpace(state.Detail) != "" {
		detailPill := image.Rect(385, 345, 1100, 405)
		drawPill(dst, detailPill, colorBgSlate, colorBorder)
		drawText(dst, faceBold22, state.Detail, 415, 365, colorTextSecondary)
	}

	status := fmt.Sprintf("Printing: %d of %d pages completed", state.CurrentPage, state.TotalPages)
	drawProgressStatus(dst, state.CurrentPage, state.TotalPages, status)
}

func drawProgressHeading(dst *image.RGBA, title, subtitle string) {
	drawContentCard(dst)
	drawText(dst, faceBold56, title, 100, 190, colorPrimaryBlue)
	drawText(dst, faceReg32, subtitle, 100, 270, colorTextPrimary)
}

func drawProgressStatus(dst *image.RGBA, current, total int, status string) {
	drawProgressBar(dst, 100, 480, 1680, 60, current, total, colorPrimaryBlue)
	drawText(dst, faceBold32, status, 100, 575, colorTextPrimary)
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
