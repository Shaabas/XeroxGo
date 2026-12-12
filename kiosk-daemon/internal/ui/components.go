package ui

import (
	"image"
	"image/color"

	"golang.org/x/image/font"
)

func drawContentCard(dst *image.RGBA) {
	fillRoundedRect(dst, contentCardBounds, contentCardRadius, colorCardBg)
	strokeRoundedRect(dst, contentCardBounds, contentCardRadius, contentCardBorderThickness, colorBorder)
}

func drawTextCenteredInRect(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, y int, col color.RGBA) {
	x := rect.Min.X + (rect.Dx()-measureTextWidth(face, text))/2
	drawText(dst, face, text, x, y, col)
}

// drawResultText returns the extra vertical space reserved for wrapped lines.
func drawResultText(dst *image.RGBA, title, description, instruction string, titleColor color.RGBA) int {
	drawTextBaselineCentered(dst, faceBold76, title, 960, 630, titleColor)

	descLines := wrapCenteredLines(faceReg34, description, resultTextMaxWidth)
	for i, line := range descLines {
		drawTextBaselineCentered(dst, faceReg34, line, 960, 700+i*46, colorTextMutedDark)
	}

	descOffset := max(0, len(descLines)-1) * 46
	instrLines := wrapCenteredLines(faceReg28, instruction, resultTextMaxWidth)
	for i, line := range instrLines {
		drawTextBaselineCentered(dst, faceReg28, line, 960, 768+descOffset+i*38, colorTextSecondary)
	}

	return descOffset + max(0, len(instrLines)-1)*38
}
