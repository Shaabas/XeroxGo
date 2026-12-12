package ui

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
	"time"

	"golang.org/x/image/font"
)

func TestFloralArtwork(t *testing.T) {
	const wantHash = "345398a7a6b95f6c28d5a859d360b17ef95e231ee392a9b8274e508116e1a2a5"
	if got := fmt.Sprintf("%x", sha256.Sum256(floralBackgroundJPEG)); len(floralBackgroundJPEG) != 391322 || got != wantHash {
		t.Fatalf("embedded JPEG: %d bytes, SHA-256 %s", len(floralBackgroundJPEG), got)
	}
	img, err := jpeg.Decode(bytes.NewReader(floralBackgroundJPEG))
	if err != nil {
		t.Fatal(err)
	}
	if want := image.Rect(0, 0, 1344, 756); img.Bounds() != want {
		t.Fatalf("JPEG bounds = %v, want %v", img.Bounds(), want)
	}

	initFloralAssets()
	for _, tc := range []struct {
		name string
		img  image.Image
		size image.Point
		ink  []color.RGBA
	}{
		{"logo", floralLogo, image.Pt(1543, 194), []color.RGBA{colorFloralEspresso, colorFloralRose}},
		{"success", floralSuccess, image.Pt(448, 328), []color.RGBA{colorFloralRose}},
		{"warning", floralWarning, image.Pt(608, 520), []color.RGBA{colorFloralErrorText}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.img.Bounds().Size() != tc.size {
				t.Fatalf("size = %v, want %v", tc.img.Bounds().Size(), tc.size)
			}
			img, ok := tc.img.(*image.NRGBA)
			if !ok {
				t.Fatal("expected decoded transparent PNG")
			}
			transparent := false
			opaqueColors := make(map[color.RGBA]bool)
			for i := 0; i < len(img.Pix); i += 4 {
				p := img.Pix[i : i+4]
				if p[3] == 0 {
					transparent = true
				}
				if p[3] == 255 {
					opaqueColors[color.RGBA{R: p[0], G: p[1], B: p[2], A: p[3]}] = true
				}
			}
			if !transparent {
				t.Fatal("PNG lacks transparent pixels")
			}
			for _, ink := range tc.ink {
				if !opaqueColors[ink] {
					t.Errorf("no opaque pixel with expected color %v", ink)
				}
			}
		})
	}
}

func TestFloralFacesAndHeaderGeometry(t *testing.T) {
	renderMu.Lock()
	defer renderMu.Unlock()
	initFloralAssets()

	for _, face := range []font.Face{floralTaglineFace, floralClockFace, floralMediumFace} {
		if face == nil || face.Metrics().Height <= 0 || measureTextWidth(face, "XeroxGo") <= 0 {
			t.Fatal("floral font face failed to initialize")
		}
	}
	if want := image.Rect(180, 60, 1740, 129); floralHeaderBounds != want || floralHeaderBase.Bounds() != want {
		t.Fatalf("header bounds = %v, cached bounds = %v, want %v", floralHeaderBounds, floralHeaderBase.Bounds(), want)
	}
	if floralLogoWidth != 372 || floralTaglineGap != 30 || floralClockGap != 27 ||
		floralTaglineSize != 28.5 || floralClockSize != 33 ||
		floralClockSeparatorWidth != 2 || floralClockSeparatorHeight != 39 {
		t.Fatal("floral header dimensions differ from the canonical reference")
	}

	// Verify the maximum combination of label widths over a calendar cycle.
	maxTimeWidth, maxDateWidth := 0, 0
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for minute := 0; minute < 24*60; minute++ {
		label := at.Add(time.Duration(minute) * time.Minute).Format("3:04 PM")
		maxTimeWidth = max(maxTimeWidth, measureTextWidth(floralClockFace, label))
	}
	for day := 0; day < 366*7; day++ {
		label := at.AddDate(0, 0, day).Format("Mon, Jan 2")
		maxDateWidth = max(maxDateWidth, measureTextWidth(floralClockFace, label))
	}
	clockLeft := floralHeaderBounds.Max.X - maxTimeWidth - maxDateWidth - 2*floralClockGap - floralClockSeparatorWidth
	taglineRight := floralHeaderBounds.Min.X + floralLogoWidth + floralTaglineGap + measureTextWidth(floralTaglineFace, floralTagline)
	if gap := clockLeft - taglineRight; gap < 39 {
		t.Fatalf("longest clock would leave only %d px between groups, want at least 39", gap)
	}
}

func TestFloralClockRedraw(t *testing.T) {
	renderMu.Lock()
	defer renderMu.Unlock()

	long := time.Date(2026, 9, 30, 23, 59, 0, 0, time.UTC)
	short := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	bounds := image.Rect(0, 0, ScreenWidth, ScreenHeight)
	reused, fresh := image.NewRGBA(bounds), image.NewRGBA(bounds)
	drawFloralBackground(reused)
	drawFloralBackground(fresh)

	drawFloralHeader(reused, long)
	drawFloralHeader(fresh, short)
	if bytes.Equal(reused.Pix, fresh.Pix) {
		t.Fatal("different clock values rendered identically")
	}
	drawFloralHeader(reused, short)
	drawFloralHeader(reused, short)
	if !bytes.Equal(reused.Pix, fresh.Pix) {
		t.Fatal("clock redraw left stale pixels or accumulated alpha")
	}
	for y := 0; y < ScreenHeight; y++ {
		for x := 0; x < ScreenWidth; x++ {
			if !image.Pt(x, y).In(floralHeaderBounds) && reused.RGBAAt(x, y) != floralBackground.RGBAAt(x, y) {
				t.Fatalf("header modified the artwork outside its bounds at (%d, %d)", x, y)
			}
		}
	}
	staticLogoPoint := floralHeaderBounds.Min.Add(image.Pt(20, 2))
	if reused.RGBAAt(staticLogoPoint.X, staticLogoPoint.Y) != floralHeaderBase.RGBAAt(staticLogoPoint.X, staticLogoPoint.Y) {
		t.Fatal("clock redraw changed the static header")
	}
}

func TestFloralBackgroundFitsViewport(t *testing.T) {
	initFloralAssets()
	if floralBackground.Bounds() != image.Rect(0, 0, 1920, 1080) {
		t.Fatalf("canonical background bounds = %v", floralBackground.Bounds())
	}
	fitted := prepareFloralBackground(floralBackground, 1024, 768)
	wide := prepareFloralBackground(floralBackground, 1024, 576)
	viewport := image.Rect(0, 96, 1024, 672)
	crop := image.NewRGBA(wide.Bounds())
	draw.Draw(crop, crop.Bounds(), fitted, viewport.Min, draw.Src)
	if !bytes.Equal(crop.Pix, wide.Pix) {
		t.Fatal("letterboxed artwork differs from the full 16:9 view")
	}
	for _, point := range []image.Point{{0, 95}, {1023, 95}, {0, 672}, {1023, 672}} {
		if got := fitted.RGBAAt(point.X, point.Y); got != colorBlack {
			t.Errorf("expected black letterbox at %v, got %v", point, got)
		}
	}
}
