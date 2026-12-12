package ui

import (
	"fmt"
	"image"
	"math"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
)

type Sink func(*image.RGBA) error

var (
	renderMu         sync.Mutex
	nowFunc          = time.Now
	cachedFullCanvas *image.RGBA
)

// RenderTo renders the screen state directly into an existing destination buffer.
// This zero-alloc path enables 60 FPS transitions without triggering Go GC passes.
func RenderTo(dst *image.RGBA, state ScreenState) error {
	return renderTo(dst, state, func() time.Time { return nowFunc() })
}

// RenderPreviewTo renders using at for the header clock.
func RenderPreviewTo(dst *image.RGBA, state ScreenState, at time.Time) error {
	return renderTo(dst, state, func() time.Time { return at })
}

func renderTo(dst *image.RGBA, state ScreenState, clock func() time.Time) error {
	if dst == nil {
		return fmt.Errorf("destination buffer cannot be nil")
	}
	if err := state.Validate(); err != nil {
		return fmt.Errorf("invalid screen state: %w", err)
	}

	renderMu.Lock()
	defer renderMu.Unlock()

	initUIAssets()

	// Fast-path: Idle and PIN Entry modes render directly into dst
	if state.Mode == ModeIdle || state.Mode == ModePINEntry {
		return renderIdle(dst, state, clock)
	}

	// For non-idle modes (Downloading, Printing, Completed, Error, PaymentPending):
	var fullCanvas *image.RGBA
	if dst.Bounds().Dx() == ScreenWidth && dst.Bounds().Dy() == ScreenHeight {
		fullCanvas = dst
	} else {
		if cachedFullCanvas == nil {
			cachedFullCanvas = image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
		}
		fullCanvas = cachedFullCanvas
	}

	// 1. Base clean Slate-50 background matching portal.css
	fillRect(fullCanvas, fullCanvas.Bounds(), colorBgSlate)

	// 2. Top floating header (no background banner, no horizontal divider line, no pipe separator)
	drawFloatingHeader(fullCanvas)
	drawClockWidget(fullCanvas, 1880, 47, clock())

	// 4. Mode-specific content
	switch state.Mode {
	case ModeDownloading:
		renderDownloading(fullCanvas, state)
	case ModePrinting:
		renderPrinting(fullCanvas, state)
	case ModeCompleted:
		renderCompleted(fullCanvas, state)
	case ModeError:
		renderError(fullCanvas, state)
	case ModePINEntry:
		renderPINEntry(fullCanvas, state, clock)
	case ModePaymentPending:
		renderPaymentPending(fullCanvas, state)
	}

	if fullCanvas != dst {
		vp := ComputeContentViewport(dst.Bounds().Dx(), dst.Bounds().Dy())
		fillLetterboxMargins(dst, vp)
		xdraw.BiLinear.Scale(dst, vp, fullCanvas, fullCanvas.Bounds(), xdraw.Over, nil)
	}

	return nil
}

// Render renders a dashboard image for the given state.
// Preserves full backward-compatibility for callers and unit tests.
func Render(state ScreenState) (*image.RGBA, error) {
	targetW, targetH := GetTargetResolution()
	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	if err := RenderTo(dst, state); err != nil {
		return nil, err
	}
	return dst, nil
}

// drawClockWidget renders the top-right date and time widget (Time + Separator + Date)
// matching: "11:24 AM | Mon, Apr 28" without bolding and without a symbolic icon.
// It clears its bounding area with colorBgSlate first to prevent any overlapping or ghosting.
func drawClockWidget(dst *image.RGBA, rightX, y int, now time.Time) {
	drawClockWidgetScaled(dst, rightX, y, 1.0, faceReg20, now)
}

func drawClockWidgetScaled(dst *image.RGBA, rightX, y int, scale float64, face font.Face, now time.Time) {
	timeStr := now.Format("03:04 PM")
	dateStr := now.Format("Mon, Jan 2")

	gap := int(math.Round(10.0 * scale))
	if gap < 2 {
		gap = 2
	}

	timeW := measureTextWidth(face, timeStr)
	sepStr := "|"
	sepW := measureTextWidth(face, sepStr)
	dateW := measureTextWidth(face, dateStr)

	totalW := timeW + gap + sepW + gap + dateW
	startX := rightX - totalW

	// Clear the bounding area to prevent ghosting or overlapping with previous frames
	clearW := int(math.Round(400.0 * scale))
	clearH := int(math.Round(40.0 * scale))
	if clearW < 40 {
		clearW = 40
	}
	if clearH < 8 {
		clearH = 8
	}
	rightPad := int(math.Round(10.0 * scale))
	if rightPad < 2 {
		rightPad = 2
	}
	clearBox := image.Rect(rightX-clearW, y-clearH*2/3, rightX+rightPad, y+clearH/3)
	fillRect(dst, clearBox, colorBgSlate)

	curX := startX
	drawText(dst, face, timeStr, curX, y, colorTextPrimary)

	curX += timeW + gap
	drawText(dst, face, sepStr, curX, y, colorBorderDark)

	curX += sepW + gap
	drawText(dst, face, dateStr, curX, y, colorTextPrimary)
}

// drawFloatingHeader renders the seamless brand logo and slogan in the top header area.
// Note: Dynamic clock is intentionally rendered outside the static base cache to avoid frozen timestamps.
func drawFloatingHeader(dst *image.RGBA) {
	logoH := 46
	var logoW int
	if rawLogoImg != nil && !rawLogoImg.Bounds().Empty() {
		b := rawLogoImg.Bounds()
		logoW = (logoH * b.Dx()) / b.Dy()
	} else {
		logoW = 350
	}
	drawLogo(dst, 40, 36, logoH)
	sloganX := 40 + logoW + 28
	drawText(dst, faceReg22, "Upload, Print, Collect - It's that simple!", sloganX, 47, colorTextSecondary)
}
