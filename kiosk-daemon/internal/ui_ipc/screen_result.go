package ui_ipc

import (
	"image"
	"strings"
)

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
