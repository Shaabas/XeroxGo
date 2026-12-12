package ui

import (
	"bytes"
	"image"
	"testing"
)

func TestDrawTextCenteredInRectRounding(t *testing.T) {
	initUIAssets()
	const label = "Preview"
	bounds := image.Rect(0, 0, 420, 90)
	width := measureTextWidth(faceBold20, label)
	for _, tc := range []struct {
		name  string
		slack int
		wantX int
	}{
		{"five pixels of space", 5, 52},
		{"five pixels of overflow", -5, 48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rect := image.Rect(50, 5, 50+width+tc.slack, 80)
			want, got := image.NewRGBA(bounds), image.NewRGBA(bounds)
			drawText(want, faceBold20, label, tc.wantX, 27, colorTextPrimary)
			drawTextCenteredInRect(got, faceBold20, label, rect, 27, colorTextPrimary)
			if !bytes.Equal(want.Pix, got.Pix) {
				t.Fatalf("centered text should match drawing at (%d, 27)", tc.wantX)
			}
		})
	}
}
