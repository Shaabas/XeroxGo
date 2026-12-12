package ui

import (
	"image"
	"image/color"
)

const (
	ScreenWidth  = 1920
	ScreenHeight = 1080
	AdCardWidth  = 1220
	AdCardHeight = 930

	contentCardRadius          = 24
	contentCardBorderThickness = 2
	resultTextMaxWidth         = 1600
)

var (
	contentCardBounds    = image.Rect(40, 110, 1880, 1040)
	idleRightPanelBounds = image.Rect(1280, 110, 1890, 1040)
	adCardBounds         = image.Rect(40, 110, 1260, 1040)
)

var (
	colorPaymentText         = color.RGBA{R: 4, G: 120, B: 87, A: 255}    // #047857
	colorCheckoutBadgeBg     = color.RGBA{R: 209, G: 250, B: 229, A: 255} // #D1FAE5
	colorCheckoutBadgeBorder = color.RGBA{R: 167, G: 243, B: 208, A: 255} // #A7F3D0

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

// Floral header geometry uses the canonical 1920×1080 canvas. The 1.5 px
// reference separator width rounds to 2 px on the integer pixel grid.
const (
	floralHeaderMargin         = 180
	floralHeaderTop            = 60
	floralHeaderHeight         = 69
	floralLogoWidth            = 372
	floralTaglineGap           = 30
	floralTaglineSize          = 28.5
	floralClockSize            = 33
	floralClockGap             = 27
	floralClockSeparatorWidth  = 2
	floralClockSeparatorHeight = 39
)

var (
	floralHeaderBounds = image.Rect(floralHeaderMargin, floralHeaderTop, ScreenWidth-floralHeaderMargin, floralHeaderTop+floralHeaderHeight)

	colorFloralCream          = color.RGBA{R: 251, G: 245, B: 238, A: 255}  // #FBF5EE
	colorFloralEspresso       = color.RGBA{R: 89, G: 58, B: 46, A: 255}     // #593A2E
	colorFloralBrown          = color.RGBA{R: 93, G: 65, B: 54, A: 255}     // #5D4136
	colorFloralMutedBrown     = color.RGBA{R: 121, G: 89, B: 78, A: 255}    // #79594E
	colorFloralRose           = color.RGBA{R: 184, G: 74, B: 72, A: 255}    // #B84A48
	colorFloralCoralTop       = color.RGBA{R: 227, G: 124, B: 121, A: 255}  // #E37C79
	colorFloralCoralMiddle    = color.RGBA{R: 205, G: 92, B: 89, A: 255}    // #CD5C59
	colorFloralCoralBottom    = color.RGBA{R: 189, G: 76, B: 74, A: 255}    // #BD4C4A
	colorFloralSoftBlush      = color.RGBA{R: 248, G: 232, B: 227, A: 255}  // #F8E8E3
	colorFloralBlushPill      = color.RGBA{R: 245, G: 226, B: 222, A: 255}  // #F5E2DE
	colorFloralCardSurface    = color.RGBA{R: 255, G: 253, B: 251, A: 255}  // #FFFDFB
	colorFloralCardBorder     = color.NRGBA{R: 222, G: 196, B: 184, A: 148} // rgba(222,196,184,0.58)
	colorFloralInputBorder    = color.RGBA{R: 226, G: 204, B: 193, A: 255}  // #E2CCC1
	colorFloralInputActive    = color.RGBA{R: 201, G: 77, B: 74, A: 255}    // #C94D4A
	colorFloralErrorText      = color.RGBA{R: 132, G: 43, B: 48, A: 255}    // #842B30
	colorFloralErrorBlush     = color.RGBA{R: 243, G: 217, B: 214, A: 255}  // #F3D9D6
	colorFloralClockSeparator = color.NRGBA{R: 88, G: 60, B: 48, A: 122}    // rgba(88,60,48,0.48)
)
