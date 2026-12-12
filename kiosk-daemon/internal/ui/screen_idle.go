package ui

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
)

var (
	cachedScaledIdleBase *image.RGBA
	cachedScaledIdleQR   string
)

var (
	cachedIdleBase *image.RGBA
	cachedIdleQR   string
	idleBaseMu     sync.Mutex
)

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

func renderIdle(dst *image.RGBA, state ScreenState, clock func() time.Time) error {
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
	drawClockWidgetScaled(dst, clockX, clockY, s, faces.reg20, clock())

	return nil
}

func renderPINEntry(dst *image.RGBA, state ScreenState, clock func() time.Time) {
	if strings.TrimSpace(state.QRContent) == "" {
		state.QRContent = "https://xeroxgo.vercel.app"
	}
	_ = renderIdle(dst, state, clock)
}
