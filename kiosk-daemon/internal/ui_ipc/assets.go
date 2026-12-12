package ui_ipc

import (
	"bytes"
	_ "embed"
	"image"
	"image/png"
	"math"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

//go:embed assets/Inter-Regular.ttf
var fontRegularBytes []byte

//go:embed assets/Inter-Bold.ttf
var fontBoldBytes []byte

//go:embed assets/logo.png
var logoPNGBytes []byte

//go:embed assets/lucide_globe.png
var lucideGlobePNGBytes []byte

//go:embed assets/lucide_lock.png
var lucideLockPNGBytes []byte

//go:embed assets/warning_triangle.png
var warningTrianglePNGBytes []byte

//go:embed assets/success_checkmark.png
var successCheckmarkPNGBytes []byte

var (
	assetsOnce sync.Once

	rawLogoImg             image.Image
	rawGlobeImg            image.Image
	rawLockImg             image.Image
	rawWarningTriangleImg  image.Image
	rawSuccessCheckmarkImg image.Image

	parsedFontReg  *opentype.Font
	parsedFontBold *opentype.Font

	scaledFontsMu    sync.Mutex
	cachedFontScale  float64
	cachedScaledFont *scaledFontSet

	faceReg16 font.Face
	faceReg18 font.Face
	faceReg20 font.Face
	faceReg22 font.Face
	faceReg24 font.Face
	faceReg28 font.Face
	faceReg32 font.Face
	faceReg34 font.Face

	faceBold18 font.Face
	faceBold20 font.Face
	faceBold22 font.Face
	faceBold24 font.Face
	faceBold28 font.Face
	faceBold32 font.Face
	faceBold36 font.Face
	faceBold44 font.Face
	faceBold48 font.Face
	faceBold56 font.Face
	faceBold76 font.Face
)

func initUIAssets() {
	assetsOnce.Do(func() {
		// 1. Parse Inter TTF fonts
		fReg, err := opentype.Parse(fontRegularBytes)
		if err != nil {
			panic("failed to parse Inter-Regular: " + err.Error())
		}
		fBold, err := opentype.Parse(fontBoldBytes)
		if err != nil {
			panic("failed to parse Inter-Bold: " + err.Error())
		}
		parsedFontReg = fReg
		parsedFontBold = fBold

		makeFace := func(f *opentype.Font, size float64) font.Face {
			face, err := opentype.NewFace(f, &opentype.FaceOptions{
				Size:    size,
				DPI:     72,
				Hinting: font.HintingFull,
			})
			if err != nil {
				panic("failed to create face: " + err.Error())
			}
			return face
		}

		faceReg16 = makeFace(fReg, 16)
		faceReg18 = makeFace(fReg, 18)
		faceReg20 = makeFace(fReg, 20)
		faceReg22 = makeFace(fReg, 22)
		faceReg24 = makeFace(fReg, 24)
		faceReg28 = makeFace(fReg, 28)
		faceReg32 = makeFace(fReg, 32)
		faceReg34 = makeFace(fReg, 34)

		faceBold18 = makeFace(fBold, 18)
		faceBold20 = makeFace(fBold, 20)
		faceBold22 = makeFace(fBold, 22)
		faceBold24 = makeFace(fBold, 24)
		faceBold28 = makeFace(fBold, 28)
		faceBold32 = makeFace(fBold, 32)
		faceBold36 = makeFace(fBold, 36)
		faceBold44 = makeFace(fBold, 44)
		faceBold48 = makeFace(fBold, 48)
		faceBold56 = makeFace(fBold, 56)
		faceBold76 = makeFace(fBold, 76)

		// 2. Decode Assets
		if len(logoPNGBytes) > 0 {
			if img, err := png.Decode(bytes.NewReader(logoPNGBytes)); err == nil {
				rawLogoImg = img
			}
		}
		if len(lucideGlobePNGBytes) > 0 {
			if img, err := png.Decode(bytes.NewReader(lucideGlobePNGBytes)); err == nil {
				rawGlobeImg = img
			}
		}
		if len(lucideLockPNGBytes) > 0 {
			if img, err := png.Decode(bytes.NewReader(lucideLockPNGBytes)); err == nil {
				rawLockImg = img
			}
		}
		if len(warningTrianglePNGBytes) > 0 {
			if img, err := png.Decode(bytes.NewReader(warningTrianglePNGBytes)); err == nil {
				rawWarningTriangleImg = img
			}
		}
		if len(successCheckmarkPNGBytes) > 0 {
			if img, err := png.Decode(bytes.NewReader(successCheckmarkPNGBytes)); err == nil {
				rawSuccessCheckmarkImg = img
			}
		}

		// 3. Pre-render solid-color ad slide cards for zero-latency carousel transitions
		initAdSlides()
	})
}

type scaledFontSet struct {
	reg20  font.Face
	bold18 font.Face
	bold20 font.Face
	bold22 font.Face
	bold24 font.Face
	bold44 font.Face
}

func getScaledFonts(scale float64) *scaledFontSet {
	initUIAssets()
	if math.Abs(scale-1.0) < 1e-6 {
		return &scaledFontSet{
			reg20:  faceReg20,
			bold18: faceBold18,
			bold20: faceBold20,
			bold22: faceBold22,
			bold24: faceBold24,
			bold44: faceBold44,
		}
	}

	scaledFontsMu.Lock()
	defer scaledFontsMu.Unlock()

	if cachedScaledFont != nil && math.Abs(cachedFontScale-scale) < 1e-6 {
		return cachedScaledFont
	}

	makeScaled := func(f *opentype.Font, baseSize float64) font.Face {
		sz := baseSize * scale
		if sz < 4 {
			sz = 4
		}
		face, err := opentype.NewFace(f, &opentype.FaceOptions{
			Size:    sz,
			DPI:     72,
			Hinting: font.HintingFull,
		})
		if err != nil {
			panic("failed to create scaled face: " + err.Error())
		}
		return face
	}

	cachedScaledFont = &scaledFontSet{
		reg20:  makeScaled(parsedFontReg, 20),
		bold18: makeScaled(parsedFontBold, 18),
		bold20: makeScaled(parsedFontBold, 20),
		bold22: makeScaled(parsedFontBold, 22),
		bold24: makeScaled(parsedFontBold, 24),
		bold44: makeScaled(parsedFontBold, 44),
	}
	cachedFontScale = scale
	return cachedScaledFont
}

// newAdSlideFonts creates dedicated local font.Face instances for advertisement rendering
// so ConfigureAds never shares mutable opentype.Face state with concurrent screen rendering.
// Caller must ensure initUIAssets() has already initialized parsedFontBold and parsedFontReg.
func newAdSlideFonts() (titleFace font.Face, descFace font.Face) {
	var err error
	titleFace, err = opentype.NewFace(parsedFontBold, &opentype.FaceOptions{
		Size:    56,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		panic("failed to create ad title face: " + err.Error())
	}
	descFace, err = opentype.NewFace(parsedFontReg, &opentype.FaceOptions{
		Size:    28,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		panic("failed to create ad desc face: " + err.Error())
	}
	return titleFace, descFace
}
