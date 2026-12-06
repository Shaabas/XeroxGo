package ui_ipc

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/skip2/go-qrcode"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	_ "golang.org/x/image/webp"
	"xeroxgo/pkg/contracts"
)

const (
	ScreenWidth  = 1920
	ScreenHeight = 1080
	AdCardWidth  = 1220
	AdCardHeight = 930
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

type Sink func(*image.RGBA) error

var (
	// Frontend portal.css aligned palette
	colorBgSlate         = color.RGBA{R: 248, G: 250, B: 252, A: 255} // #F8FAFC
	colorCardBg          = color.RGBA{R: 255, G: 255, B: 255, A: 255} // #FFFFFF
	colorBorder          = color.RGBA{R: 226, G: 232, B: 240, A: 255} // #E2E8F0
	colorBorderDark      = color.RGBA{R: 203, G: 213, B: 225, A: 255} // #CBD5E1
	colorPrimaryBlue     = color.RGBA{R: 37, G: 99, B: 235, A: 255}   // #2563EB
	colorAccentBlue      = colorPrimaryBlue                           // Alias for tests
	colorSuccessGreen    = color.RGBA{R: 16, G: 185, B: 129, A: 255}  // #10B981
	colorWarningAmber    = color.RGBA{R: 245, G: 158, B: 11, A: 255}  // #F59E0B
	colorErrorRed        = color.RGBA{R: 239, G: 68, B: 68, A: 255}   // #EF4444
	colorTextPrimary     = color.RGBA{R: 30, G: 41, B: 59, A: 255}    // #1E293B
	colorTextMutedDark   = color.RGBA{R: 51, G: 65, B: 85, A: 255}    // #334155 (Slate-700, dark gray)
	colorTextSecondary   = color.RGBA{R: 100, G: 116, B: 139, A: 255} // #64748B
	colorTextWhite       = color.RGBA{R: 255, G: 255, B: 255, A: 255} // #FFFFFF
	colorBarBg           = color.RGBA{R: 226, G: 232, B: 240, A: 255} // #E2E8F0
	colorPillBlueBg      = color.RGBA{R: 239, G: 246, B: 255, A: 255} // #EFF6FF
	colorPillBlueBorder  = color.RGBA{R: 191, G: 219, B: 254, A: 255} // #BFDBFE
	colorPillGreenBg     = color.RGBA{R: 236, G: 253, B: 245, A: 255} // #ECFDF5
	colorPillGreenBorder = color.RGBA{R: 167, G: 243, B: 208, A: 255} // #A7F3D0
	colorPillRedBg       = color.RGBA{R: 254, G: 242, B: 242, A: 255} // #FEF2F2
	colorPillRedBorder   = color.RGBA{R: 254, G: 202, B: 202, A: 255} // #FECACA
	colorCircleRedBg     = color.RGBA{R: 254, G: 226, B: 226, A: 255} // #FEE2E2
	colorCircleGreenBg   = color.RGBA{R: 209, G: 250, B: 229, A: 255} // #D1FAE5
	colorBlack           = color.RGBA{R: 0, G: 0, B: 0, A: 255}
)

var (
	renderMu            sync.Mutex
	nowFunc             = time.Now
	cachedFullCanvas    *image.RGBA
	cachedSlideSnapshot []*image.RGBA
)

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

// RenderTo renders the screen state directly into an existing destination buffer.
// This zero-alloc path enables 60 FPS transitions without triggering Go GC passes.
func RenderTo(dst *image.RGBA, state ScreenState) error {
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
		return renderIdle(dst, state)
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
	drawClockWidget(fullCanvas, 1880, 47, nowFunc())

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
		renderPINEntry(fullCanvas, state)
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

// AdSlide models a single promotional slide from the mobile frontend carousel.
type AdSlide struct {
	Title string
	Desc  string
	C0    color.RGBA
	C1    color.RGBA
	C2    color.RGBA
}

var defaultAdItems = []contracts.AdItem{
	{
		ID:          "default-1",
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
		ID:          "default-2",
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
		ID:          "default-3",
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

var (
	targetGeomMu sync.RWMutex
	targetGeom   = FramebufferGeometry{
		Width:        ScreenWidth,
		Height:       ScreenHeight,
		BitsPerPixel: 32,
		Stride:       ScreenWidth * 4,
	}

	adSlidesMu           sync.RWMutex
	adSlideImgs          []*image.RGBA
	scaledAdSlideImgs    []*image.RGBA
	cachedScaledIdleBase *image.RGBA
	cachedScaledIdleQR   string

	cachedQRContent string
	cachedQRImg     image.Image
	qrCacheMu       sync.Mutex

	cachedIdleBase *image.RGBA
	cachedIdleQR   string
	idleBaseMu     sync.Mutex
)

// GetTargetResolution returns the currently configured display width and height.
func GetTargetResolution() (int, int) {
	targetGeomMu.RLock()
	defer targetGeomMu.RUnlock()
	return targetGeom.Width, targetGeom.Height
}

// ComputeContentViewport returns the centered, aspect-ratio-preserving destination
// rectangle within targetW x targetH for the canonical 1920x1080 layout.
func ComputeContentViewport(targetW, targetH int) image.Rectangle {
	return computeFittedViewport(ScreenWidth, ScreenHeight, targetW, targetH)
}

func computeFittedViewport(srcW, srcH, dstW, dstH int) image.Rectangle {
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return image.Rectangle{}
	}
	if srcW == dstW && srcH == dstH {
		return image.Rect(0, 0, dstW, dstH)
	}
	scaleX := float64(dstW) / float64(srcW)
	scaleY := float64(dstH) / float64(srcH)
	scale := scaleX
	if scaleY < scale {
		scale = scaleY
	}
	vpW := int(math.Round(float64(srcW) * scale))
	vpH := int(math.Round(float64(srcH) * scale))
	if vpW < 1 {
		vpW = 1
	} else if vpW > dstW {
		vpW = dstW
	}
	if vpH < 1 {
		vpH = 1
	} else if vpH > dstH {
		vpH = dstH
	}
	offX := (dstW - vpW) / 2
	offY := (dstH - vpH) / 2
	return image.Rect(offX, offY, offX+vpW, offY+vpH)
}

func computeViewportScale(vp image.Rectangle) float64 {
	if vp.Empty() {
		return 1.0
	}
	return float64(vp.Dx()) / float64(ScreenWidth)
}

func scaleCanonicalPoint(x, y int, vp image.Rectangle, s float64) (int, int) {
	return vp.Min.X + int(math.Round(float64(x)*s)), vp.Min.Y + int(math.Round(float64(y)*s))
}

func scaleCanonicalRect(r, vp image.Rectangle, s float64) image.Rectangle {
	minX, minY := scaleCanonicalPoint(r.Min.X, r.Min.Y, vp, s)
	maxX, maxY := scaleCanonicalPoint(r.Max.X, r.Max.Y, vp, s)
	return image.Rect(minX, minY, maxX, maxY)
}

func fillLetterboxMargins(dst *image.RGBA, vp image.Rectangle) {
	b := dst.Bounds()
	if vp.Empty() {
		fillRect(dst, b, colorBlack)
		return
	}
	if vp == b {
		return
	}
	if vp.Min.Y > b.Min.Y {
		fillRect(dst, image.Rect(b.Min.X, b.Min.Y, b.Max.X, vp.Min.Y), colorBlack)
	}
	if vp.Max.Y < b.Max.Y {
		fillRect(dst, image.Rect(b.Min.X, vp.Max.Y, b.Max.X, b.Max.Y), colorBlack)
	}
	if vp.Min.X > b.Min.X {
		fillRect(dst, image.Rect(b.Min.X, vp.Min.Y, vp.Min.X, vp.Max.Y), colorBlack)
	}
	if vp.Max.X < b.Max.X {
		fillRect(dst, image.Rect(vp.Max.X, vp.Min.Y, b.Max.X, vp.Max.Y), colorBlack)
	}
}

// ConfigureTarget configures the target display resolution and pre-scales static
// bases and ad slides once at startup, guaranteeing 0 ms downscaling and 0 heap
// allocations during 60 FPS carousel animation loops on Raspberry Pi hardware.
func ConfigureTarget(geom FramebufferGeometry) {
	targetGeomMu.Lock()
	defer targetGeomMu.Unlock()

	if geom.Width <= 0 {
		geom.Width = ScreenWidth
	}
	if geom.Height <= 0 {
		geom.Height = ScreenHeight
	}
	if geom.BitsPerPixel <= 0 {
		geom.BitsPerPixel = 32
	}
	if geom.Stride <= 0 {
		geom.Stride = geom.Width * (geom.BitsPerPixel / 8)
	}

	targetGeom = geom

	idleBaseMu.Lock()
	cachedScaledIdleBase = nil
	cachedScaledIdleQR = ""
	idleBaseMu.Unlock()

	adSlidesMu.Lock()
	scaledAdSlideImgs = nil
	adSlidesMu.Unlock()

	if geom.Width != ScreenWidth || geom.Height != ScreenHeight {
		initScaledAdSlides(geom.Width, geom.Height)
	}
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

func scaleAdSlides(imgs []*image.RGBA, cardW, cardH int) []*image.RGBA {
	if cardW < 1 {
		cardW = 1
	}
	if cardH < 1 {
		cardH = 1
	}
	scaled := make([]*image.RGBA, len(imgs))
	for k := range imgs {
		img := image.NewRGBA(image.Rect(0, 0, cardW, cardH))
		xdraw.BiLinear.Scale(img, img.Bounds(), imgs[k], imgs[k].Bounds(), xdraw.Over, nil)
		scaled[k] = img
	}
	return scaled
}

func snapshotAdSlides(cardW, cardH int, isNative1080p bool) []*image.RGBA {
	adSlidesMu.RLock()
	numSlides := len(adSlideImgs)
	if numSlides == 0 {
		adSlidesMu.RUnlock()
		return nil
	}
	if isNative1080p {
		cachedSlideSnapshot = append(cachedSlideSnapshot[:0], adSlideImgs...)
		adSlidesMu.RUnlock()
		return cachedSlideSnapshot
	}
	if len(scaledAdSlideImgs) == numSlides && scaledAdSlideImgs[0] != nil &&
		scaledAdSlideImgs[0].Bounds().Dx() == cardW && scaledAdSlideImgs[0].Bounds().Dy() == cardH {
		cachedSlideSnapshot = append(cachedSlideSnapshot[:0], scaledAdSlideImgs...)
		adSlidesMu.RUnlock()
		return cachedSlideSnapshot
	}
	adSlidesMu.RUnlock()

	adSlidesMu.Lock()
	defer adSlidesMu.Unlock()
	numSlides = len(adSlideImgs)
	if numSlides == 0 {
		return nil
	}
	if len(scaledAdSlideImgs) != numSlides || scaledAdSlideImgs[0] == nil ||
		scaledAdSlideImgs[0].Bounds().Dx() != cardW || scaledAdSlideImgs[0].Bounds().Dy() != cardH {
		scaledAdSlideImgs = scaleAdSlides(adSlideImgs, cardW, cardH)
	}
	cachedSlideSnapshot = append(cachedSlideSnapshot[:0], scaledAdSlideImgs...)
	return cachedSlideSnapshot
}

func computeScaledAdCardRect(targetW, targetH int) (image.Rectangle, image.Rectangle, float64) {
	vp := ComputeContentViewport(targetW, targetH)
	s := computeViewportScale(vp)
	adCard := scaleCanonicalRect(image.Rect(40, 110, 1260, 1040), vp, s)
	return vp, adCard, s
}

// initScaledAdSlides pre-scales all promotional slides into memory buffers once for the target resolution.
func initScaledAdSlides(targetW, targetH int) {
	_, adCard, _ := computeScaledAdCardRect(targetW, targetH)

	adSlidesMu.Lock()
	defer adSlidesMu.Unlock()

	scaledAdSlideImgs = scaleAdSlides(adSlideImgs, adCard.Dx(), adCard.Dy())
}

// GetAdSlideCount returns the number of active promotional ad slides.
func GetAdSlideCount() int {
	initUIAssets()
	adSlidesMu.RLock()
	defer adSlidesMu.RUnlock()
	if len(adSlideImgs) == 0 {
		return 3
	}
	return len(adSlideImgs)
}

// GetAdSlideImage returns the pre-rendered promotional ad card image for previewing or inspection.
func GetAdSlideImage(idx int) *image.RGBA {
	initUIAssets()
	adSlidesMu.RLock()
	defer adSlidesMu.RUnlock()
	if len(adSlideImgs) == 0 || idx < 0 || idx >= len(adSlideImgs) {
		return nil
	}
	return adSlideImgs[idx]
}

// PreparedAdSet holds pre-rendered canonical 1220x930 and target-resolution slide buffers
// prepared outside the adSlidesMu publication lock.
type PreparedAdSet struct {
	slides []*image.RGBA
	scaled []*image.RGBA
}

// PreparePreparedAds prepares immutable 1220x930 and target-resolution slide buffers
// without acquiring adSlidesMu. Passing an empty slice prepares the built-in default cards.
func PreparePreparedAds(slides []*image.RGBA) PreparedAdSet {
	initUIAssets()

	var valid []*image.RGBA
	for _, s := range slides {
		if s == nil {
			continue
		}
		b := s.Bounds()
		if b.Dx() != AdCardWidth || b.Dy() != AdCardHeight {
			continue
		}
		valid = append(valid, s)
	}
	if len(valid) == 0 {
		valid = renderAdSlideItems(defaultAdItems)
	}

	targetGeomMu.RLock()
	geom := targetGeom
	targetGeomMu.RUnlock()

	var newScaled []*image.RGBA
	if geom.Width != ScreenWidth || geom.Height != ScreenHeight {
		_, adCard, _ := computeScaledAdCardRect(geom.Width, geom.Height)
		newScaled = scaleAdSlides(valid, adCard.Dx(), adCard.Dy())
	}

	return PreparedAdSet{
		slides: valid,
		scaled: newScaled,
	}
}

// PublishPreparedAds atomically swaps pre-prepared slide buffers under adSlidesMu.
func PublishPreparedAds(prepared PreparedAdSet) {
	adSlidesMu.Lock()
	adSlideImgs = prepared.slides
	scaledAdSlideImgs = prepared.scaled
	adSlidesMu.Unlock()
}

// ConfigurePreparedAds atomically swaps pre-rendered 1220x930 promotional ad slide buffers.
// Passing an empty slice restores the built-in default gradient fallback cards.
func ConfigurePreparedAds(slides []*image.RGBA) {
	PublishPreparedAds(PreparePreparedAds(slides))
}

// ConfigureAds updates the promotional ad slides dynamically in real-time.
// Pre-renders 1220x930 memory buffers for each active ad slide, ensuring zero
// CPU or memory allocation overhead during 60 FPS idle animation loops.
func ConfigureAds(items []contracts.AdItem) {
	initUIAssets()
	configureAdsInternal(items)
}

func renderAdSlideItems(items []contracts.AdItem) []*image.RGBA {
	var active []contracts.AdItem
	for _, it := range items {
		if it.IsActive {
			active = append(active, it)
		}
	}
	if len(active) == 0 {
		active = defaultAdItems
	}

	adTitleFace, adDescFace := newAdSlideFonts()
	defer func() {
		_ = adTitleFace.Close()
		_ = adDescFace.Close()
	}()

	newImgs := make([]*image.RGBA, len(active))
	for i, it := range active {
		newImgs[i] = renderSingleAdSlide(it, adTitleFace, adDescFace)
	}
	return newImgs
}

func configureAdsInternal(items []contracts.AdItem) {
	newImgs := renderAdSlideItems(items)

	targetGeomMu.RLock()
	geom := targetGeom
	targetGeomMu.RUnlock()

	var newScaled []*image.RGBA
	if geom.Width != ScreenWidth || geom.Height != ScreenHeight {
		_, adCard, _ := computeScaledAdCardRect(geom.Width, geom.Height)
		newScaled = scaleAdSlides(newImgs, adCard.Dx(), adCard.Dy())
	}

	adSlidesMu.Lock()
	adSlideImgs = newImgs
	scaledAdSlideImgs = newScaled
	adSlidesMu.Unlock()
}

func renderSingleAdSlide(ad contracts.AdItem, titleFace, descFace font.Face) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, AdCardWidth, AdCardHeight))

	// Dynamic 135-degree 3-stop Hermite gradient matching mobile portal
	c0 := parseHexColorDefault(ad.GradientC0, color.RGBA{R: 30, G: 58, B: 138, A: 255})
	c1 := parseHexColorDefault(ad.GradientC1, color.RGBA{R: 37, G: 99, B: 235, A: 255})
	c2 := parseHexColorDefault(ad.GradientC2, color.RGBA{R: 79, G: 70, B: 229, A: 255})
	fillLinearGradient135(img, img.Bounds(), c0, c1, c2)

	startX := 80
	if ad.Title != "" {
		drawText(img, titleFace, ad.Title, startX, 350, colorTextWhite)
	}
	if ad.Description != "" {
		drawText(img, descFace, ad.Description, startX, 436, color.RGBA{R: 226, G: 232, B: 240, A: 255})
	}
	return img
}

func parseHexColorDefault(hexStr string, def color.RGBA) color.RGBA {
	s := strings.TrimPrefix(hexStr, "#")
	if len(s) != 6 {
		return def
	}
	rgb, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return def
	}
	return color.RGBA{
		R: uint8(rgb >> 16),
		G: uint8(rgb >> 8),
		B: uint8(rgb),
		A: 255,
	}
}

// initAdSlides pre-renders promotional slides into memory buffers once at startup.
func initAdSlides() {
	if len(adSlideImgs) == 0 {
		configureAdsInternal(defaultAdItems)
	}
}

func getQRCodeImage(content string) (image.Image, error) {
	qrCacheMu.Lock()
	defer qrCacheMu.Unlock()
	if content == cachedQRContent && cachedQRImg != nil {
		return cachedQRImg, nil
	}
	qrBytes, err := qrcode.Encode(content, qrcode.Medium, 400)
	if err != nil {
		return nil, fmt.Errorf("failed to encode QR code: %w", err)
	}
	img, err := png.Decode(bytes.NewReader(qrBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to decode QR PNG: %w", err)
	}
	cachedQRContent = content
	cachedQRImg = img
	return img, nil
}

// getIdleBase pre-renders the static elements of the Idle screen (header, right card, QR, steps, footer).
// Subsequent frames during the carousel transition copy this in ~0.25 ms with zero heap allocations.
func getIdleBase(qrContent string) (*image.RGBA, error) {
	idleBaseMu.Lock()
	defer idleBaseMu.Unlock()

	if cachedIdleBase != nil && cachedIdleQR == qrContent {
		return cachedIdleBase, nil
	}

	base := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))

	// 1. Base clean Slate-50 background matching portal.css
	fillRect(base, base.Bounds(), colorBgSlate)

	// 2. Top floating header
	drawFloatingHeader(base)

	// 4. Right Card: Unified QR Code + PIN Entry
	rightCard := image.Rect(1280, 110, 1890, 1040)
	fillRoundedRect(base, rightCard, 24, colorCardBg)
	strokeRoundedRect(base, rightCard, 24, 2, colorBorder)

	// --- UPPER HALF: QR Code & Mobile Portal ---
	qrTitle := "Scan QR to Get Started"
	qrTitleW := measureTextWidth(faceBold28, qrTitle)
	drawText(base, faceBold28, qrTitle, rightCard.Min.X+(rightCard.Dx()-qrTitleW)/2, 142, colorTextPrimary)

	qrSub := "or visit the website link given below"
	qrSubW := measureTextWidth(faceReg18, qrSub)
	drawText(base, faceReg18, qrSub, rightCard.Min.X+(rightCard.Dx()-qrSubW)/2, 176, colorTextSecondary)

	// Crisp 294x294 QR Code inside 310x310 container box (maximizing QR fill inside the box)
	qrImg, err := getQRCodeImage(qrContent)
	if err != nil {
		return nil, err
	}

	qrBox := image.Rect(1430, 220, 1740, 530)
	strokeRoundedRect(base, qrBox, 16, 1, colorBorder)
	qrBounds := image.Rect(1438, 228, 1732, 522)
	xdraw.NearestNeighbor.Scale(base, qrBounds, qrImg, qrImg.Bounds(), draw.Over, nil)

	// Action pill under QR with website link + Lucide Globe icon
	displayLink := "https://xeroxgo.vercel.app/"
	if strings.TrimSpace(qrContent) != "" {
		cleaned := strings.TrimSpace(qrContent)
		if strings.HasPrefix(cleaned, "http://") || strings.HasPrefix(cleaned, "https://") {
			displayLink = cleaned
		} else if strings.Contains(cleaned, ".") && !strings.Contains(cleaned, " ") {
			displayLink = "https://" + cleaned
		} else {
			displayLink = cleaned
		}
	}
	if (strings.HasPrefix(displayLink, "http://") || strings.HasPrefix(displayLink, "https://")) && !strings.HasSuffix(displayLink, "/") {
		if !strings.Contains(displayLink, "?") && !strings.Contains(displayLink, "#") {
			displayLink += "/"
		}
	}
	linkW := measureTextWidth(faceBold20, displayLink)
	globeSize := 20
	globeGap := 10
	totalLinkW := globeSize + globeGap + linkW
	pillW := totalLinkW + 64 // 32px horizontal padding on left & right
	if pillW < 340 {
		pillW = 340
	}
	if pillW > 530 {
		pillW = 530
	}
	pillStartX := 1585 - pillW/2
	pillRect := image.Rect(pillStartX, 546, pillStartX+pillW, 590)
	drawPill(base, pillRect, colorPillBlueBg, colorPillBlueBorder)

	startX := pillRect.Min.X + (pillRect.Dx()-totalLinkW)/2
	globeY := pillRect.Min.Y + (pillRect.Dy()-globeSize)/2
	globeRect := image.Rect(startX, globeY, startX+globeSize, globeY+globeSize)
	drawLucideGlobe(base, globeRect)
	textX := startX + globeSize + globeGap
	textY := 555 // Exact optical center: lowercase x-height and ascenders align symmetrically with the 20px globe equator
	drawText(base, faceBold20, displayLink, textX, textY, colorPrimaryBlue)

	// --- SECTION DIVIDER: Sleek "OR" divider (generous 36px space above & below) ---
	divY := 626
	fillRect(base, image.Rect(1320, divY, 1850, divY+1), colorBorder)
	orText := "OR"
	orW := measureTextWidth(faceBold18, orText)
	fillRect(base, image.Rect(1585-orW/2-14, divY-10, 1585+orW/2+14, divY+10), colorCardBg)
	drawText(base, faceBold18, orText, 1585-orW/2, divY-8, colorTextSecondary)

	// --- LOWER HALF: Enter PIN Banner ---
	tokenCard := image.Rect(1320, 662, 1850, 734)
	fillRoundedRect(base, tokenCard, 18, colorPillBlueBg)
	strokeRoundedRect(base, tokenCard, 18, 1, colorPillBlueBorder)

	// Centered Lock Icon + "Enter your 4-digit PIN" group
	lockSize := 26
	pinMsg := "Enter your 4-digit PIN"
	msgW := measureTextWidth(faceBold24, pinMsg)
	lockGap := 14
	groupW := lockSize + lockGap + msgW

	groupStartX := tokenCard.Min.X + (tokenCard.Dx()-groupW)/2
	lockY := tokenCard.Min.Y + (tokenCard.Dy()-lockSize)/2
	lockRect := image.Rect(groupStartX, lockY, groupStartX+lockSize, lockY+lockSize)

	// Official Lucide lock (transparent background, directly on card)
	drawLucideLock(base, lockRect)

	// Single clear label centered vertically (card center Y = 698; y=684 centers faceBold24 with equal 22px top/bottom padding)
	msgX := groupStartX + lockSize + lockGap
	drawText(base, faceBold24, pinMsg, msgX, 684, colorTextPrimary)

	cachedIdleBase = base
	cachedIdleQR = qrContent
	return base, nil
}

func renderIdle(dst *image.RGBA, state ScreenState) error {
	qrContent := state.QRContent
	if strings.TrimSpace(qrContent) == "" {
		qrContent = "https://xeroxgo.vercel.app"
	}
	base, err := getIdleBase(qrContent)
	if err != nil {
		return err
	}

	targetW, targetH := dst.Bounds().Dx(), dst.Bounds().Dy()
	isNative1080p := (targetW == ScreenWidth && targetH == ScreenHeight)

	var (
		vp           image.Rectangle
		cardW, cardH int
		adCard       image.Rectangle
		srcSlides    []*image.RGBA
		s            float64
		faces        *scaledFontSet
	)

	if isNative1080p {
		vp = image.Rect(0, 0, ScreenWidth, ScreenHeight)
		copy(dst.Pix, base.Pix)
		adCard = image.Rect(40, 110, 1260, 1040)
		cardW = adCard.Dx()
		cardH = adCard.Dy()
		s = 1.0
		faces = getScaledFonts(1.0)
	} else {
		vp, adCard, s = computeScaledAdCardRect(targetW, targetH)
		vpW, vpH := vp.Dx(), vp.Dy()
		cardW = adCard.Dx()
		cardH = adCard.Dy()
		faces = getScaledFonts(s)

		idleBaseMu.Lock()
		if cachedScaledIdleBase == nil || cachedScaledIdleQR != qrContent || cachedScaledIdleBase.Bounds().Dx() != vpW || cachedScaledIdleBase.Bounds().Dy() != vpH {
			scaled := image.NewRGBA(image.Rect(0, 0, vpW, vpH))
			xdraw.BiLinear.Scale(scaled, scaled.Bounds(), base, base.Bounds(), xdraw.Over, nil)
			cachedScaledIdleBase = scaled
			cachedScaledIdleQR = qrContent
		}
		fillLetterboxMargins(dst, vp)
		if vp == dst.Bounds() && dst.Stride == cachedScaledIdleBase.Stride {
			copy(dst.Pix, cachedScaledIdleBase.Pix)
		} else {
			rowBytes := vpW * 4
			for y := 0; y < vpH; y++ {
				dstStart := (vp.Min.Y+y)*dst.Stride + vp.Min.X*4
				srcStart := y * cachedScaledIdleBase.Stride
				copy(dst.Pix[dstStart:dstStart+rowBytes], cachedScaledIdleBase.Pix[srcStart:srcStart+rowBytes])
			}
		}
		idleBaseMu.Unlock()
	}

	srcSlides = snapshotAdSlides(cardW, cardH, isNative1080p)
	numSlides := len(srcSlides)
	if numSlides == 0 {
		return nil
	}

	toIdx := (state.AdSlideIndex%numSlides + numSlides) % numSlides
	isTransition := (numSlides > 1) &&
		state.TransitionFrom >= 0 &&
		state.TransitionFrom != state.AdSlideIndex &&
		state.TransitionProg > 0.0 &&
		state.TransitionProg < 1.0

	var fromIdx int
	var offset int
	var easeProg float64

	if isTransition {
		fromIdx = (state.TransitionFrom%numSlides + numSlides) % numSlides
		p := state.TransitionProg
		if p < 0.0 {
			p = 0.0
		} else if p > 1.0 {
			p = 1.0
		}
		// Cubic Hermite smoothstep ease-in-out: e = p * p * (3 - 2 * p)
		easeProg = p * p * (3.0 - 2.0*p)
		offset = int(easeProg*float64(cardW) + 0.5)
		if offset < 0 {
			offset = 0
		} else if offset > cardW {
			offset = cardW
		}
	} else {
		fromIdx = toIdx
		offset = 0
		easeProg = 0.0
	}

	wFrom := cardW - offset
	wTo := offset

	// Blit horizontal sliding track row-by-row with assembly-optimized byte slice copies
	for y := 0; y < cardH; y++ {
		dstY := adCard.Min.Y + y
		dstRowStart := dstY*dst.Stride + adCard.Min.X*4
		dstRow := dst.Pix[dstRowStart : dstRowStart+cardW*4]
		srcYStride := y * srcSlides[0].Stride

		if wFrom > 0 {
			srcFrom := srcSlides[fromIdx].Pix[srcYStride+offset*4 : srcYStride+cardW*4]
			copy(dstRow[0:wFrom*4], srcFrom)
		}
		if wTo > 0 {
			srcTo := srcSlides[toIdx].Pix[srcYStride : srcYStride+offset*4]
			copy(dstRow[wFrom*4:cardW*4], srcTo)
		}
	}

	// Anti-aliased corner masking with rx=24 against slate background
	scaledRx := int(24.0*s + 0.5)
	if scaledRx < 2 {
		scaledRx = 2
	}
	maskCardCorners(dst, adCard, scaledRx, colorBgSlate)

	// Bottom Carousel Indicators matching mobile frontend (.banner-indicators)
	if numSlides > 1 {
		totalWidth := float64((numSlides-1)*10 + 44 + (numSlides-1)*14)
		startX := 640.0 - totalWidth/2.0
		curX := vp.Min.X + int(startX*s+0.5)
		indY := vp.Min.Y + int(955.0*s+0.5)
		indH := int(10.0*s + 0.5)
		if indH < 4 {
			indH = 4
		}
		dotR := indH / 2
		if dotR < 2 {
			dotR = 2
		}

		for k := 0; k < numSlides; k++ {
			var w int
			var alpha uint8
			if isTransition {
				if k == fromIdx {
					w = int((44.0-34.0*easeProg)*s + 0.5)
					alpha = uint8(255.0 - 140.0*easeProg + 0.5)
				} else if k == toIdx {
					w = int((10.0+34.0*easeProg)*s + 0.5)
					alpha = uint8(115.0 + 140.0*easeProg + 0.5)
				} else {
					w = int(10.0*s + 0.5)
					alpha = 115
				}
			} else {
				if k == toIdx {
					w = int(44.0*s + 0.5)
					alpha = 255
				} else {
					w = int(10.0*s + 0.5)
					alpha = 115
				}
			}
			if w < indH {
				w = indH
			}
			pill := image.Rect(curX, indY, curX+w, indY+indH)
			fillRoundedRect(dst, pill, dotR, color.RGBA{R: 255, G: 255, B: 255, A: alpha})
			curX += w + int(14.0*s+0.5)
		}
	}

	// Dynamic PIN input boxes on the right card (matching clean concept in Images 2 & 3)
	const (
		boxW    = 92
		boxH    = 96
		spacing = 20
		totalW  = 4*boxW + 3*spacing
	)
	rightCard := image.Rect(1280, 110, 1890, 1040)
	startX := rightCard.Min.X + (rightCard.Dx()-totalW)/2
	boxY := 758

	boxRadius := 16
	boxStroke := 2
	if !isNative1080p {
		boxRadius = int(math.Round(16.0 * s))
		if boxRadius < 2 {
			boxRadius = 2
		}
		boxStroke = int(math.Round(2.0 * s))
		if boxStroke < 1 {
			boxStroke = 1
		}
	}

	for i := 0; i < 4; i++ {
		bx := startX + i*(boxW+spacing)
		boxRect := image.Rect(bx, boxY, bx+boxW, boxY+boxH)
		if !isNative1080p {
			boxRect = scaleCanonicalRect(boxRect, vp, s)
		}

		if i < len(state.PINDigits) {
			fillRoundedRect(dst, boxRect, boxRadius, colorPillBlueBg)
			strokeRoundedRect(dst, boxRect, boxRadius, boxStroke, colorPrimaryBlue)
			ch := string(state.PINDigits[i])
			cW := measureTextWidth(faces.bold44, ch)
			drawX := boxRect.Min.X + (boxRect.Dx()-cW)/2
			drawY := boxRect.Min.Y + int(21.0*s+0.5)
			drawText(dst, faces.bold44, ch, drawX, drawY, colorPrimaryBlue)
		} else if i == len(state.PINDigits) {
			fillRoundedRect(dst, boxRect, boxRadius, colorCardBg)
			strokeRoundedRect(dst, boxRect, boxRadius, boxStroke, colorPrimaryBlue)
		} else {
			fillRoundedRect(dst, boxRect, boxRadius, colorCardBg)
			strokeRoundedRect(dst, boxRect, boxRadius, boxStroke, colorBorderDark)
		}
	}

	// Action / Status / Error below the 4 boxes
	btnRect := image.Rect(1320, 884, 1850, 950)
	if !isNative1080p {
		btnRect = scaleCanonicalRect(btnRect, vp, s)
	}

	if strings.TrimSpace(state.PINError) != "" {
		// Error State (matching Image 3): clean inline red message with (!) icon
		errText := state.PINError
		errW := measureTextWidth(faces.bold20, errText)
		iconW := int(32.0*s + 0.5)
		iconGap := int(10.0*s + 0.5)
		totalErrW := iconW + iconGap + errW
		startErrX := btnRect.Min.X + (btnRect.Dx()-totalErrW)/2
		errY := btnRect.Min.Y + int(22.0*s+0.5)

		// Red circle with white exclamation icon
		errCircleR := int(12.0*s + 0.5)
		if errCircleR < 2 {
			errCircleR = 2
		}
		drawCircle(dst, startErrX+int(14.0*s+0.5), btnRect.Min.Y+int(33.0*s+0.5), errCircleR, colorErrorRed)
		drawText(dst, faces.bold18, "!", startErrX+int(11.0*s+0.5), btnRect.Min.Y+int(24.0*s+0.5), colorTextWhite)

		// Red error text
		drawText(dst, faces.bold20, errText, startErrX+iconW+iconGap, errY, colorErrorRed)
	} else if state.PINLoading {
		// Loading State: soft pill
		drawPill(dst, btnRect, colorPillBlueBg, colorPillBlueBorder)
		loadMsg := "Verifying PIN with cloud..."
		lW := measureTextWidth(faces.bold22, loadMsg)
		lX := btnRect.Min.X + (btnRect.Dx()-lW)/2
		lY := btnRect.Min.Y + int(21.0*s+0.5)
		drawText(dst, faces.bold22, loadMsg, lX, lY, colorPrimaryBlue)
	} else {
		// Default / Typing State: Vivid blue pill button without ">"
		drawPill(dst, btnRect, colorPrimaryBlue, colorPrimaryBlue)
		btnLabel := "Press Enter"
		if len(state.PINDigits) > 0 {
			btnLabel = "Press Enter to Continue"
		}
		btnLabelW := measureTextWidth(faces.bold24, btnLabel)
		labelX := btnRect.Min.X + (btnRect.Dx()-btnLabelW)/2
		btnY := btnRect.Min.Y + int(21.0*s+0.5)

		drawText(dst, faces.bold24, btnLabel, labelX, btnY, colorTextWhite)
	}

	// Dynamic live clock refresh in top-right header
	clockX, clockY := 1880, 47
	if !isNative1080p {
		clockX, clockY = scaleCanonicalPoint(1880, 47, vp, s)
	}
	drawClockWidgetScaled(dst, clockX, clockY, s, faces.reg20, nowFunc())

	return nil
}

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

func renderCompleted(dst *image.RGBA, _ ScreenState) {
	// Circular success badge (#D1FAE5, diameter 264 px) centered at (960, 390)
	fillCircleAA(dst, 960, 390, 132, colorCircleGreenBg)

	// Embedded success checkmark PNG centered inside circle
	checkW := 152
	checkH := 112
	if rawSuccessCheckmarkImg != nil && !rawSuccessCheckmarkImg.Bounds().Empty() {
		cb := rawSuccessCheckmarkImg.Bounds()
		checkH = (checkW * cb.Dy()) / cb.Dx()
	}
	checkX := 960 - checkW/2
	checkY := 390 - checkH/2
	drawSuccessCheckmark(dst, image.Rect(checkX, checkY, checkX+checkW, checkY+checkH))

	// Title: Inter-Bold 76 px, #10B981, baseline y = 630
	drawTextBaselineCentered(dst, faceBold76, "Printing Finished", 960, 630, colorSuccessGreen)

	// Description: Inter-Regular 34 px, #334155, baseline y = 700
	const maxTextWidth = 1600
	descLines := wrapCenteredLines(faceReg34, "Please collect all your printed pages from the output tray.", maxTextWidth)
	descY := 700
	for i, line := range descLines {
		drawTextBaselineCentered(dst, faceReg34, line, 960, descY+i*46, colorTextMutedDark)
	}

	// Secondary instruction: Inter-Regular 28 px, #64748B, baseline y = 768
	extraDescLines := 0
	if len(descLines) > 1 {
		extraDescLines = len(descLines) - 1
	}
	instrLines := wrapCenteredLines(faceReg28, "This screen will return to the home page automatically.", maxTextWidth)
	instrY := 768 + extraDescLines*46
	for i, line := range instrLines {
		drawTextBaselineCentered(dst, faceReg28, line, 960, instrY+i*38, colorTextSecondary)
	}

	extraInstrLines := 0
	if len(instrLines) > 1 {
		extraInstrLines = len(instrLines) - 1
	}
	extraY := extraDescLines*46 + extraInstrLines*38

	// Closing message: Inter-Regular 28 px, #64748B, baseline y = 898
	drawTextBaselineCentered(dst, faceReg28, "Thank you for using XeroxGo.", 960, 898+extraY, colorTextSecondary)
}

func renderError(dst *image.RGBA, state ScreenState) {
	// Circular warning badge (#FEE2E2, diameter 264 px) centered at (960, 390)
	fillCircleAA(dst, 960, 390, 132, colorCircleRedBg)

	// Embedded warning triangle PNG centered inside circle with slight optical upward offset
	triW := 152
	triH := 130
	if rawWarningTriangleImg != nil && !rawWarningTriangleImg.Bounds().Empty() {
		wb := rawWarningTriangleImg.Bounds()
		triH = (triW * wb.Dy()) / wb.Dx()
	}
	triX := 960 - triW/2
	triY := 390 - triH/2 - 4
	drawWarningTriangle(dst, image.Rect(triX, triY, triX+triW, triY+triH))

	title := strings.TrimSpace(state.ErrorTitle)
	if title == "" {
		title = strings.TrimSpace(state.Message)
	}
	if title == "" {
		title = "Temporarily Unavailable"
	}

	desc := strings.TrimSpace(state.ErrorDescription)
	if desc == "" {
		desc = strings.TrimSpace(state.Detail)
	}
	if desc == "" {
		desc = "Printing services are currently unavailable."
	}

	instr := strings.TrimSpace(state.ErrorInstruction)
	if instr == "" {
		instr = "Please try again later."
	}

	// Title: Inter-Bold 76 px, #EF4444, baseline y = 630
	drawTextBaselineCentered(dst, faceBold76, title, 960, 630, colorErrorRed)

	// Description: Inter-Regular 34 px, #334155, baseline y = 700 (wrapped if long)
	const maxTextWidth = 1600
	descLines := wrapCenteredLines(faceReg34, desc, maxTextWidth)
	descY := 700
	for i, line := range descLines {
		drawTextBaselineCentered(dst, faceReg34, line, 960, descY+i*46, colorTextMutedDark)
	}

	// Customer instruction: Inter-Regular 28 px, #64748B, baseline y = 768 (shifted if description wrapped)
	extraDescLines := 0
	if len(descLines) > 1 {
		extraDescLines = len(descLines) - 1
	}
	instrLines := wrapCenteredLines(faceReg28, instr, maxTextWidth)
	instrY := 768 + extraDescLines*46
	for i, line := range instrLines {
		drawTextBaselineCentered(dst, faceReg28, line, 960, instrY+i*38, colorTextSecondary)
	}

	extraInstrLines := 0
	if len(instrLines) > 1 {
		extraInstrLines = len(instrLines) - 1
	}

	if code := strings.TrimSpace(state.ErrorCode); code != "" {
		extraY := extraDescLines*46 + extraInstrLines*38
		drawTextBaselineCenteredSpaced(dst, faceReg20, "ERROR CODE", 960, 858+extraY, 2.5, colorTextSecondary)
		drawTextBaselineCenteredSpaced(dst, faceBold32, code, 960, 898+extraY, 1.5, colorTextMutedDark)
	}
}

func renderPINEntry(dst *image.RGBA, state ScreenState) {
	if strings.TrimSpace(state.QRContent) == "" {
		state.QRContent = "https://xeroxgo.vercel.app"
	}
	_ = renderIdle(dst, state)
}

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

func fillRect(dst *image.RGBA, r image.Rectangle, col color.RGBA) {
	r = r.Intersect(dst.Bounds())
	if r.Empty() || col.A == 0 {
		return
	}
	if col.A == 255 {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			rowStart := y*dst.Stride + r.Min.X*4
			rowEnd := y*dst.Stride + r.Max.X*4
			for p := rowStart; p < rowEnd; p += 4 {
				dst.Pix[p+0] = col.R
				dst.Pix[p+1] = col.G
				dst.Pix[p+2] = col.B
				dst.Pix[p+3] = 255
			}
		}
		return
	}

	alpha := float64(col.A) / 255.0
	invAlpha := 1.0 - alpha
	rF := float64(col.R) * alpha
	gF := float64(col.G) * alpha
	bF := float64(col.B) * alpha

	for y := r.Min.Y; y < r.Max.Y; y++ {
		rowStart := y*dst.Stride + r.Min.X*4
		rowEnd := y*dst.Stride + r.Max.X*4
		for p := rowStart; p < rowEnd; p += 4 {
			dst.Pix[p+0] = uint8(rF + float64(dst.Pix[p+0])*invAlpha)
			dst.Pix[p+1] = uint8(gF + float64(dst.Pix[p+1])*invAlpha)
			dst.Pix[p+2] = uint8(bF + float64(dst.Pix[p+2])*invAlpha)
			dst.Pix[p+3] = 255
		}
	}
}

func strokeRect(dst *image.RGBA, r image.Rectangle, thickness int, col color.RGBA) {
	if thickness <= 0 {
		return
	}
	fillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+thickness), col)
	fillRect(dst, image.Rect(r.Min.X, r.Max.Y-thickness, r.Max.X, r.Max.Y), col)
	fillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+thickness, r.Max.Y), col)
	fillRect(dst, image.Rect(r.Max.X-thickness, r.Min.Y, r.Max.X, r.Max.Y), col)
}

func drawTextScaled(dst *image.RGBA, text string, startX, startY, scale int, col color.RGBA) {
	initUIAssets()
	var face font.Face
	switch scale {
	case 1:
		face = faceReg16
	case 2:
		face = faceReg18
	case 3:
		face = faceReg24
	case 4:
		face = faceBold36
	default:
		face = faceBold48
	}
	drawText(dst, face, text, startX, startY, col)
}

// FilePreviewSink atomically writes a 1920x1080 RGBA image to pngPath via a temporary file.
func FilePreviewSink(pngPath string) Sink {
	return func(img *image.RGBA) error {
		if strings.TrimSpace(pngPath) == "" {
			return fmt.Errorf("pngPath cannot be empty")
		}
		if img == nil {
			return fmt.Errorf("image cannot be nil")
		}

		dir := filepath.Dir(pngPath)
		dirStat, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("destination directory does not exist: %w", err)
		}
		if !dirStat.IsDir() {
			return fmt.Errorf("destination parent path is not a directory")
		}

		tmpFile, err := os.CreateTemp(dir, "preview_*.png.tmp")
		if err != nil {
			return fmt.Errorf("failed to create temporary preview file: %w", err)
		}
		tmpName := tmpFile.Name()

		cleanup := true
		defer func() {
			if cleanup {
				_ = tmpFile.Close()
				_ = os.Remove(tmpName)
			}
		}()

		if err := png.Encode(tmpFile, img); err != nil {
			return fmt.Errorf("failed to encode PNG: %w", err)
		}

		if err := tmpFile.Sync(); err != nil {
			return fmt.Errorf("failed to sync temp file: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			return fmt.Errorf("failed to close temp file: %w", err)
		}

		if err := os.Rename(tmpName, pngPath); err != nil {
			return fmt.Errorf("failed to atomically rename preview file: %w", err)
		}

		cleanup = false
		return nil
	}
}

// FramebufferGeometry holds the detected physical display dimensions and pixel layout.
type FramebufferGeometry struct {
	Width        int
	Height       int
	BitsPerPixel int
	Stride       int
}

// FBGeometry is an alias for FramebufferGeometry for test compatibility.
type FBGeometry = FramebufferGeometry

// DetectFramebufferGeometry reads geometry parameters from sysfs.
func DetectFramebufferGeometry(fbPath string) FramebufferGeometry {
	geom := FramebufferGeometry{
		Width:        1920,
		Height:       1080,
		BitsPerPixel: 32,
		Stride:       1920 * 4,
	}

	fbBase := filepath.Base(fbPath)
	sysfsDir := filepath.Join("/sys/class/graphics", fbBase)

	if sizeBytes, err := os.ReadFile(filepath.Join(sysfsDir, "virtual_size")); err == nil {
		parts := strings.Split(strings.TrimSpace(string(sizeBytes)), ",")
		if len(parts) == 2 {
			if w, werr := strconv.Atoi(parts[0]); werr == nil && w > 0 {
				geom.Width = w
			}
			if h, herr := strconv.Atoi(parts[1]); herr == nil && h > 0 {
				geom.Height = h
			}
		}
	}

	if bppBytes, err := os.ReadFile(filepath.Join(sysfsDir, "bits_per_pixel")); err == nil {
		if bpp, perr := strconv.Atoi(strings.TrimSpace(string(bppBytes))); perr == nil && bpp > 0 {
			geom.BitsPerPixel = bpp
		}
	}

	strideRead := false
	for _, name := range []string{"stride", "line_length"} {
		if strideBytes, err := os.ReadFile(filepath.Join(sysfsDir, name)); err == nil {
			if s, serr := strconv.Atoi(strings.TrimSpace(string(strideBytes))); serr == nil && s > 0 {
				geom.Stride = s
				strideRead = true
				break
			}
		}
	}
	if !strideRead {
		bytesPerPixel := geom.BitsPerPixel / 8
		if bytesPerPixel < 1 {
			bytesPerPixel = 4
		}
		geom.Stride = geom.Width * bytesPerPixel
	}

	return geom
}

// FramebufferSink returns a Sink that maps canvas to /dev/fb0 using auto-detected geometry.
func FramebufferSink(fbPath string) Sink {
	return FramebufferSinkWithGeometry(fbPath, DetectFramebufferGeometry(fbPath))
}

// FramebufferSinkWithGeometry writes canvas pixels to /dev/fb0, scaling and encoding as required.
func FramebufferSinkWithGeometry(fbPath string, geom FramebufferGeometry) Sink {
	var (
		convMu     sync.Mutex
		convBuf    []byte
		cachedFile *os.File
		cachedMmap []byte
		scaledImg  *image.RGBA
	)

	return func(img *image.RGBA) error {
		if strings.TrimSpace(fbPath) == "" {
			return fmt.Errorf("framebuffer path cannot be empty")
		}
		if img == nil {
			return fmt.Errorf("image cannot be nil")
		}

		convMu.Lock()
		defer convMu.Unlock()

		if cachedFile == nil {
			f, err := os.OpenFile(fbPath, os.O_RDWR, 0)
			if err != nil {
				return fmt.Errorf("failed to open framebuffer %s: %w", fbPath, err)
			}
			cachedFile = f

			totalBytes := geom.Stride * geom.Height
			info, sErr := cachedFile.Stat()
			if sErr == nil && (info.Mode()&os.ModeDevice != 0) && totalBytes > 0 {
				if m, mErr := syscall.Mmap(int(cachedFile.Fd()), 0, totalBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); mErr == nil {
					cachedMmap = m
				}
			}
		}

		canvasBounds := img.Bounds()
		canvasW := canvasBounds.Dx()
		canvasH := canvasBounds.Dy()

		var targetImg *image.RGBA
		if geom.Width == canvasW && geom.Height == canvasH {
			targetImg = img
		} else {
			if scaledImg == nil || scaledImg.Bounds().Dx() != geom.Width || scaledImg.Bounds().Dy() != geom.Height {
				scaledImg = image.NewRGBA(image.Rect(0, 0, geom.Width, geom.Height))
			}
			vp := computeFittedViewport(canvasW, canvasH, geom.Width, geom.Height)
			fillLetterboxMargins(scaledImg, vp)
			xdraw.BiLinear.Scale(scaledImg, vp, img, canvasBounds, xdraw.Over, nil)
			targetImg = scaledImg
		}

		targetW := geom.Width
		targetH := geom.Height

		totalBytes := geom.Stride * targetH
		if len(convBuf) < totalBytes {
			convBuf = make([]byte, totalBytes)
		}
		buf := convBuf[:totalBytes]

		switch geom.BitsPerPixel {
		case 16:
			// 4x4 Bayer matrix ordered dithering for smooth 16-bit RGB565 conversion
			bayer4 := [4][4]int{
				{0, 8, 2, 10},
				{12, 4, 14, 6},
				{3, 11, 1, 9},
				{15, 7, 13, 5},
			}
			for y := 0; y < targetH; y++ {
				rowOffset := y * geom.Stride
				srcRowOffset := y * targetImg.Stride
				bRow := bayer4[y&3]
				for x := 0; x < targetW; x++ {
					p := srcRowOffset + x*4
					d := bRow[x&3]

					// Red (5 bits, step = 8, dither range [-3, +4])
					rVal := int(targetImg.Pix[p+0]) + (d >> 1) - 3
					if rVal < 0 {
						rVal = 0
					} else if rVal > 255 {
						rVal = 255
					}

					// Green (6 bits, step = 4, dither range [-1, +2])
					gVal := int(targetImg.Pix[p+1]) + (d >> 2) - 1
					if gVal < 0 {
						gVal = 0
					} else if gVal > 255 {
						gVal = 255
					}

					// Blue (5 bits, step = 8, dither range [-3, +4])
					bVal := int(targetImg.Pix[p+2]) + (d >> 1) - 3
					if bVal < 0 {
						bVal = 0
					} else if bVal > 255 {
						bVal = 255
					}

					rgb565 := (uint16(rVal>>3) << 11) | (uint16(gVal>>2) << 5) | uint16(bVal>>3)
					destIdx := rowOffset + x*2
					buf[destIdx+0] = byte(rgb565 & 0xFF)
					buf[destIdx+1] = byte((rgb565 >> 8) & 0xFF)
				}
			}

		default:
			// Ultra-fast streaming 1D conversion if strides match width * 4
			if geom.Stride == targetW*4 && targetImg.Stride == targetW*4 {
				srcPix := targetImg.Pix
				for p := 0; p < totalBytes; p += 4 {
					buf[p+0] = srcPix[p+2] // B
					buf[p+1] = srcPix[p+1] // G
					buf[p+2] = srcPix[p+0] // R
					buf[p+3] = srcPix[p+3] // A
				}
			} else {
				for y := 0; y < targetH; y++ {
					rowOffset := y * geom.Stride
					srcRowOffset := y * targetImg.Stride
					for x := 0; x < targetW; x++ {
						p := srcRowOffset + x*4
						destIdx := rowOffset + x*4
						buf[destIdx+0] = targetImg.Pix[p+2] // B
						buf[destIdx+1] = targetImg.Pix[p+1] // G
						buf[destIdx+2] = targetImg.Pix[p+0] // R
						buf[destIdx+3] = targetImg.Pix[p+3] // A
					}
				}
			}
		}

		if cachedMmap != nil && len(cachedMmap) >= totalBytes {
			// Synchronize with hardware VBLANK on Linux framebuffer to eliminate shearing/tearing
			var crtc uint32 = 0
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, cachedFile.Fd(), 0x40044620, uintptr(unsafe.Pointer(&crtc)))
			copy(cachedMmap[:totalBytes], buf)
			return nil
		}

		if _, err := cachedFile.WriteAt(buf, 0); err != nil {
			_ = cachedFile.Close()
			cachedFile = nil
			cachedMmap = nil
			return fmt.Errorf("write framebuffer: %w", err)
		}
		return nil
	}
}
