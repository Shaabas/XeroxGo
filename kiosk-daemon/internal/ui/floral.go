package ui

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
)

//go:embed assets/floral_background.jpg
var floralBackgroundJPEG []byte

//go:embed assets/floral_logo.png
var floralLogoPNG []byte

//go:embed assets/floral_success_checkmark.png
var floralSuccessPNG []byte

//go:embed assets/floral_warning_triangle.png
var floralWarningPNG []byte

//go:embed assets/Inter-Medium.ttf
var floralMediumTTF []byte

//go:embed assets/Inter-SemiBold.ttf
var floralSemiboldTTF []byte

var (
	floralAssetsOnce                                     sync.Once
	floralBackground                                     *image.RGBA
	floralHeaderBase                                     *image.RGBA
	floralLogo, floralSuccess, floralWarning             image.Image
	floralTaglineFace, floralClockFace, floralMediumFace font.Face
)

const floralTagline = "Upload, Print, Collect - It's that simple!"

// initFloralAssets follows the existing once-only asset initialization pattern.
// The floral assets are initialized on demand while current screens use their
// existing assets and caches.
func initFloralAssets() {
	floralAssetsOnce.Do(func() {
		artwork, err := jpeg.Decode(bytes.NewReader(floralBackgroundJPEG))
		if err != nil {
			panic(fmt.Errorf("decode floral background: %w", err))
		}
		decodePNG := func(name string, data []byte) image.Image {
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				panic(fmt.Errorf("decode floral %s: %w", name, err))
			}
			return img
		}
		floralLogo = decodePNG("logo", floralLogoPNG)
		floralSuccess = decodePNG("success checkmark", floralSuccessPNG)
		floralWarning = decodePNG("warning triangle", floralWarningPNG)

		medium, err := opentype.Parse(floralMediumTTF)
		if err != nil {
			panic(fmt.Errorf("parse Inter Medium: %w", err))
		}
		semibold, err := opentype.Parse(floralSemiboldTTF)
		if err != nil {
			panic(fmt.Errorf("parse Inter Semibold: %w", err))
		}
		makeFace := func(parsed *opentype.Font, size float64) font.Face {
			face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
			if err != nil {
				panic(fmt.Errorf("create floral Inter face at %g px: %w", size, err))
			}
			return face
		}
		floralTaglineFace = makeFace(semibold, floralTaglineSize)
		floralClockFace = makeFace(semibold, floralClockSize)
		floralMediumFace = makeFace(medium, 39) // 26 px result text in the reference.

		floralBackground = prepareFloralBackground(artwork, ScreenWidth, ScreenHeight)
		floralHeaderBase = image.NewRGBA(floralHeaderBounds)
		draw.Draw(floralHeaderBase, floralHeaderBounds, floralBackground, floralHeaderBounds.Min, draw.Src)
		logoHeight := (floralLogoWidth*floralLogo.Bounds().Dy() + floralLogo.Bounds().Dx()/2) / floralLogo.Bounds().Dx()
		logoTop := floralHeaderTop + (floralHeaderHeight-logoHeight)/2
		logoRect := image.Rect(floralHeaderMargin, logoTop, floralHeaderMargin+floralLogoWidth, logoTop+logoHeight)
		xdraw.BiLinear.Scale(floralHeaderBase, logoRect, floralLogo, floralLogo.Bounds(), draw.Over, nil)
		drawText(floralHeaderBase, floralTaglineFace, floralTagline,
			logoRect.Max.X+floralTaglineGap, floralHeaderTextY(floralTaglineFace), colorFloralMutedBrown)
	})
}

// prepareFloralBackground fits the entire 16:9 artwork into the output viewport.
// Callers keep the prepared image for reuse.
func prepareFloralBackground(artwork image.Image, width, height int) *image.RGBA {
	background := image.NewRGBA(image.Rect(0, 0, width, height))
	viewport := ComputeContentViewport(width, height)
	fillLetterboxMargins(background, viewport)
	xdraw.BiLinear.Scale(background, viewport, artwork, artwork.Bounds(), draw.Src, nil)
	return background
}

// drawFloralBackground copies the prepared background into a canonical canvas.
// Scale the finished frame with the existing viewport path for other targets.
func drawFloralBackground(dst *image.RGBA) {
	initFloralAssets()
	draw.Draw(dst, floralBackground.Bounds(), floralBackground, image.Point{}, draw.Src)
}

func floralHeaderTextY(face font.Face) int {
	return floralHeaderTop + (floralHeaderHeight-face.Metrics().Height.Ceil())/2
}

// drawFloralHeader restores the static header artwork before drawing the clock.
// The destination is canonical and the caller holds renderMu for font access.
func drawFloralHeader(dst *image.RGBA, at time.Time) {
	initFloralAssets()
	draw.Draw(dst, floralHeaderBounds, floralHeaderBase, floralHeaderBounds.Min, draw.Src)

	clockTime := at.Format("3:04 PM")
	clockDate := at.Format("Mon, Jan 2")
	dateX := floralHeaderBounds.Max.X - measureTextWidth(floralClockFace, clockDate)
	dividerX := dateX - floralClockGap - floralClockSeparatorWidth
	timeX := dividerX - floralClockGap - measureTextWidth(floralClockFace, clockTime)
	y := floralHeaderTextY(floralClockFace)
	drawText(dst, floralClockFace, clockTime, timeX, y, colorFloralEspresso)
	dividerY := floralHeaderTop + (floralHeaderHeight-floralClockSeparatorHeight)/2
	divider := image.Rect(dividerX, dividerY, dividerX+floralClockSeparatorWidth, dividerY+floralClockSeparatorHeight)
	draw.Draw(dst, divider, image.NewUniform(colorFloralClockSeparator), image.Point{}, draw.Over)
	drawText(dst, floralClockFace, clockDate, dateX, y, colorFloralEspresso)
}
