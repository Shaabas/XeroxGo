package ui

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

	extraY := drawResultText(dst, "Printing Finished",
		"Please collect all your printed pages from the output tray.",
		"This screen will return to the home page automatically.", colorSuccessGreen)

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

	extraY := drawResultText(dst, title, desc, instr, colorErrorRed)

	if code := strings.TrimSpace(state.ErrorCode); code != "" {
		drawTextBaselineCenteredSpaced(dst, faceReg20, "ERROR CODE", 960, 858+extraY, 2.5, colorTextSecondary)
		drawTextBaselineCenteredSpaced(dst, faceBold32, code, 960, 898+extraY, 1.5, colorTextMutedDark)
	}
}
