package ui_ipc

import (
	"image"
	"image/color"
	_ "image/jpeg"
	"strconv"
	"strings"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	_ "golang.org/x/image/webp"
	"xeroxgo/pkg/contracts"
)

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
	adSlidesMu          sync.RWMutex
	adSlideImgs         []*image.RGBA
	scaledAdSlideImgs   []*image.RGBA
	cachedSlideSnapshot []*image.RGBA
)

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
