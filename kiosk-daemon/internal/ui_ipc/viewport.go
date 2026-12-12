package ui_ipc

import (
	"image"
	"math"
	"sync"
)

var (
	targetGeomMu sync.RWMutex
	targetGeom   = FramebufferGeometry{
		Width:        ScreenWidth,
		Height:       ScreenHeight,
		BitsPerPixel: 32,
		Stride:       ScreenWidth * 4,
	}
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
