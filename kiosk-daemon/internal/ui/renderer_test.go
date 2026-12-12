package ui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

// Test A — TestRenderAllModes
func TestRenderAllModes(t *testing.T) {
	testCases := []struct {
		name  string
		state ScreenState
	}{
		{
			name: "idle mode",
			state: ScreenState{
				Mode:      ModeIdle,
				QRContent: "https://kiosk.xeroxgo.edu/session/test-session-123",
				Message:   "Ready for new print job",
			},
		},
		{
			name: "downloading mode",
			state: ScreenState{
				Mode:            ModeDownloading,
				ProgressPercent: 65,
				Message:         "Fetching document from cloud...",
				Detail:          "Job ID: job-456",
			},
		},
		{
			name: "printing mode",
			state: ScreenState{
				Mode:        ModePrinting,
				CurrentPage: 3,
				TotalPages:  7,
				Message:     "Streaming pages to Brother HL-L5210DN",
				Detail:      "Job ID: job-456",
			},
		},
		{
			name: "completed mode",
			state: ScreenState{
				Mode:    ModeCompleted,
				Message: "Printing complete",
				Detail:  "All 7 pages printed",
			},
		},
		{
			name: "error mode",
			state: ScreenState{
				Mode:    ModeError,
				Message: "Printer tray 1 empty",
				Detail:  "Refill standard A4 paper to resume",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			img, err := Render(tc.state)
			if err != nil {
				t.Fatalf("Render failed for %s: %v", tc.name, err)
			}
			if img == nil {
				t.Fatalf("Render returned nil image for %s", tc.name)
			}
			expectedBounds := image.Rect(0, 0, ScreenWidth, ScreenHeight)
			if img.Bounds() != expectedBounds {
				t.Fatalf("unexpected bounds for %s: got %v, want %v", tc.name, img.Bounds(), expectedBounds)
			}
		})
	}
}

// Test B — TestRenderIdleQRCode
func TestRenderIdleQRCode(t *testing.T) {
	qrContent := "https://kiosk.xeroxgo.edu/auth/kiosk-99?token=xyz"
	state := ScreenState{
		Mode:      ModeIdle,
		QRContent: qrContent,
	}

	img, err := Render(state)
	if err != nil {
		t.Fatalf("Render(ModeIdle) failed: %v", err)
	}
	if img == nil {
		t.Fatalf("Render(ModeIdle) returned nil image")
	}
	if img.Bounds() != image.Rect(0, 0, ScreenWidth, ScreenHeight) {
		t.Fatalf("invalid canvas bounds: %v", img.Bounds())
	}

	// QR code is drawn at (1380, 210, 1780, 610)
	qrBounds := image.Rect(1380, 210, 1780, 610)
	darkCount := 0
	lightCount := 0

	for y := qrBounds.Min.Y; y < qrBounds.Max.Y; y++ {
		for x := qrBounds.Min.X; x < qrBounds.Max.X; x++ {
			c := img.RGBAAt(x, y)
			// Dark pixels (QR modules)
			if c.R < 50 && c.G < 50 && c.B < 50 && c.A == 255 {
				darkCount++
			}
			// Light pixels (QR quiet zone / white modules)
			if c.R > 200 && c.G > 200 && c.B > 200 && c.A == 255 {
				lightCount++
			}
		}
	}

	if darkCount == 0 {
		t.Fatalf("expected dark QR modules in QR region, found none")
	}
	if lightCount == 0 {
		t.Fatalf("expected light QR background/modules in QR region, found none")
	}
	if darkCount+lightCount == 0 {
		t.Fatalf("QR area was completely empty or transparent")
	}
}

// Test C — TestRenderProgressBars
func TestRenderProgressBars(t *testing.T) {
	innerW := 1556 // 1560 - 4

	// 1. Download progress monotonic increase test
	w0 := progressBarFillWidth(innerW, 0, 100)
	w50 := progressBarFillWidth(innerW, 50, 100)
	w100 := progressBarFillWidth(innerW, 100, 100)

	if w0 != 0 {
		t.Fatalf("expected 0 fill at 0%%, got %d", w0)
	}
	if w50 <= w0 {
		t.Fatalf("expected 50%% fill (%d) > 0%% fill (%d)", w50, w0)
	}
	if w100 <= w50 {
		t.Fatalf("expected 100%% fill (%d) > 50%% fill (%d)", w100, w50)
	}
	if w100 != innerW {
		t.Fatalf("expected 100%% fill to equal full inner bar width (%d), got %d", innerW, w100)
	}

	// 2. Printing page-progress bar test
	p0 := progressBarFillWidth(innerW, 0, 10)
	p5 := progressBarFillWidth(innerW, 5, 10)
	p10 := progressBarFillWidth(innerW, 10, 10)

	if p0 != 0 {
		t.Fatalf("expected 0 fill at page 0/10, got %d", p0)
	}
	if p5 <= p0 {
		t.Fatalf("expected page 5 fill (%d) > page 0 fill (%d)", p5, p0)
	}
	if p10 <= p5 {
		t.Fatalf("expected page 10 fill (%d) > page 5 fill (%d)", p10, p5)
	}
	if p10 != innerW {
		t.Fatalf("expected page 10/10 fill to equal full inner bar width (%d), got %d", innerW, p10)
	}

	// 3. Pixel verification on rendered download screens
	img0, err := Render(ScreenState{Mode: ModeDownloading, ProgressPercent: 0})
	if err != nil {
		t.Fatalf("Render 0%% failed: %v", err)
	}
	img50, err := Render(ScreenState{Mode: ModeDownloading, ProgressPercent: 50})
	if err != nil {
		t.Fatalf("Render 50%% failed: %v", err)
	}
	img100, err := Render(ScreenState{Mode: ModeDownloading, ProgressPercent: 100})
	if err != nil {
		t.Fatalf("Render 100%% failed: %v", err)
	}

	// Bar X is 140, inner bar starts at 142. Bar Y is 500, middle Y is 525.
	// At 0%: start of inner bar should be empty (colorBarBg)
	c0 := img0.RGBAAt(145, 525)
	if c0 != colorBarBg {
		t.Fatalf("expected colorBarBg at (145, 525) for 0%% progress, got %v", c0)
	}

	// At 50%: start of inner bar should be accent blue, end should be colorBarBg
	c50Start := img50.RGBAAt(145, 525)
	if c50Start != colorAccentBlue {
		t.Fatalf("expected colorAccentBlue at (145, 525) for 50%% progress, got %v", c50Start)
	}
	c50End := img50.RGBAAt(1680, 525)
	if c50End != colorBarBg {
		t.Fatalf("expected colorBarBg at (1680, 525) for 50%% progress, got %v", c50End)
	}

	// At 100%: end of inner bar should be filled with accent blue
	c100End := img100.RGBAAt(1680, 525)
	if c100End != colorAccentBlue {
		t.Fatalf("expected colorAccentBlue at (1680, 525) for 100%% progress, got %v", c100End)
	}
}

// Test D — TestRenderRejectsInvalidState
func TestRenderRejectsInvalidState(t *testing.T) {
	testCases := []struct {
		name  string
		state ScreenState
	}{
		{
			name:  "unknown mode",
			state: ScreenState{Mode: "UNKNOWN_MODE"},
		},
		{
			name:  "idle with empty QR content",
			state: ScreenState{Mode: ModeIdle, QRContent: ""},
		},
		{
			name:  "idle with whitespace-only QR content",
			state: ScreenState{Mode: ModeIdle, QRContent: "   \t\n  "},
		},
		{
			name:  "download progress below 0",
			state: ScreenState{Mode: ModeDownloading, ProgressPercent: -1},
		},
		{
			name:  "download progress above 100",
			state: ScreenState{Mode: ModeDownloading, ProgressPercent: 101},
		},
		{
			name:  "printing with zero total pages",
			state: ScreenState{Mode: ModePrinting, CurrentPage: 0, TotalPages: 0},
		},
		{
			name:  "printing with negative current page",
			state: ScreenState{Mode: ModePrinting, CurrentPage: -1, TotalPages: 5},
		},
		{
			name:  "printing with current page greater than total pages",
			state: ScreenState{Mode: ModePrinting, CurrentPage: 6, TotalPages: 5},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			img, err := Render(tc.state)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if img != nil {
				t.Fatalf("expected nil image on error for %s", tc.name)
			}
		})
	}
}

// Test E — TestRenderDeterministic
func TestRenderDeterministic(t *testing.T) {
	state := ScreenState{
		Mode:      ModeIdle,
		QRContent: "https://kiosk.xeroxgo.edu/session/deterministic-test",
		Message:   "Deterministic test message",
		Detail:    "Detail info",
	}

	img1, err1 := Render(state)
	if err1 != nil {
		t.Fatalf("Render 1 failed: %v", err1)
	}

	img2, err2 := Render(state)
	if err2 != nil {
		t.Fatalf("Render 2 failed: %v", err2)
	}

	if !bytes.Equal(img1.Pix, img2.Pix) {
		t.Fatalf("rendered images for identical state are not pixel-identical")
	}
}

// TestClockWidget_NoGhosting verifies that calling drawClockWidget multiple times
// into the same buffer with different timestamps cleanly wipes previous text and doesn't ghost.
func TestClockWidget_NoGhosting(t *testing.T) {
	buf := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	fillRect(buf, buf.Bounds(), colorBgSlate)

	t1 := time.Date(2026, 11, 20, 19, 58, 0, 0, time.Local)
	t2 := time.Date(2026, 11, 20, 20, 0, 0, 0, time.Local)

	// Render first time (e.g. 07:58 PM)
	drawClockWidget(buf, 1880, 47, t1)

	// Render second time over same buffer (e.g. 08:00 PM)
	drawClockWidget(buf, 1880, 47, t2)

	// Render into fresh buffer directly with t2
	cleanBuf := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	fillRect(cleanBuf, cleanBuf.Bounds(), colorBgSlate)
	drawClockWidget(cleanBuf, 1880, 47, t2)

	// The clock region must be pixel-identical between the reused buffer and the clean buffer
	clockRegion := image.Rect(1880-400, 47-26, 1890, 47+13)
	// Test midnight date rollover: Fri, Nov 20 -> Sat, Nov 21
	tMidnight1 := time.Date(2026, 11, 20, 23, 59, 59, 0, time.Local)
	tMidnight2 := time.Date(2026, 11, 21, 0, 0, 0, 0, time.Local)

	drawClockWidget(buf, 1880, 47, tMidnight1)
	drawClockWidget(buf, 1880, 47, tMidnight2)

	cleanBufMidnight := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	fillRect(cleanBufMidnight, cleanBufMidnight.Bounds(), colorBgSlate)
	drawClockWidget(cleanBufMidnight, 1880, 47, tMidnight2)

	for y := clockRegion.Min.Y; y < clockRegion.Max.Y; y++ {
		for x := clockRegion.Min.X; x < clockRegion.Max.X; x++ {
			c1 := buf.RGBAAt(x, y)
			c2 := cleanBufMidnight.RGBAAt(x, y)
			if c1 != c2 {
				t.Fatalf("midnight rollover mismatch at (%d, %d): reused buffer has %v, clean buffer has %v", x, y, c1, c2)
			}
		}
	}

	// Test month rollover with wide date to narrow date: Wed, Sep 30 -> Thu, Oct 1
	tMonth1 := time.Date(2026, 9, 30, 23, 59, 59, 0, time.Local)
	tMonth2 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local)

	drawClockWidget(buf, 1880, 47, tMonth1)
	drawClockWidget(buf, 1880, 47, tMonth2)

	cleanBufMonth := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	fillRect(cleanBufMonth, cleanBufMonth.Bounds(), colorBgSlate)
	drawClockWidget(cleanBufMonth, 1880, 47, tMonth2)

	for y := clockRegion.Min.Y; y < clockRegion.Max.Y; y++ {
		for x := clockRegion.Min.X; x < clockRegion.Max.X; x++ {
			c1 := buf.RGBAAt(x, y)
			c2 := cleanBufMonth.RGBAAt(x, y)
			if c1 != c2 {
				t.Fatalf("month rollover mismatch at (%d, %d): reused buffer has %v, clean buffer has %v", x, y, c1, c2)
			}
		}
	}
}

// Test F — TestFilePreviewSink
func TestFilePreviewSink(t *testing.T) {
	tmpDir := t.TempDir()
	previewPath := filepath.Join(tmpDir, "preview.png")

	sink := FilePreviewSink(previewPath)

	state := ScreenState{
		Mode:      ModeIdle,
		QRContent: "https://kiosk.xeroxgo.edu/session/preview-test",
	}
	img, err := Render(state)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}

	if err := sink(img); err != nil {
		t.Fatalf("FilePreviewSink write failed: %v", err)
	}

	// Verify output exists and is non-empty
	info, err := os.Stat(previewPath)
	if err != nil {
		t.Fatalf("preview file stat failed: %v", err)
	}
	if info.Size() == 0 {
		t.Fatalf("preview file is empty")
	}

	// Verify decoded PNG
	f, err := os.Open(previewPath)
	if err != nil {
		t.Fatalf("failed to open preview file: %v", err)
	}
	defer f.Close()

	decoded, err := png.Decode(f)
	if err != nil {
		t.Fatalf("png.Decode failed on written preview: %v", err)
	}
	if decoded.Bounds() != image.Rect(0, 0, ScreenWidth, ScreenHeight) {
		t.Fatalf("unexpected decoded bounds: %v", decoded.Bounds())
	}

	// Second write to same path
	state2 := ScreenState{
		Mode:            ModeDownloading,
		ProgressPercent: 50,
	}
	img2, err := Render(state2)
	if err != nil {
		t.Fatalf("Render 2 failed: %v", err)
	}

	if err := sink(img2); err != nil {
		t.Fatalf("FilePreviewSink second write failed: %v", err)
	}

	// Verify no temporary files remain in directory
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("failed to read temp dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 file in directory, found %d: %v", len(entries), entries)
	}
	if entries[0].Name() != "preview.png" {
		t.Fatalf("unexpected file in directory: %s", entries[0].Name())
	}
}

// Test G — TestFilePreviewSinkErrors
func TestFilePreviewSinkErrors(t *testing.T) {
	tmpDir := t.TempDir()
	validImg := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))

	// 1. Empty destination path
	sinkEmpty := FilePreviewSink("")
	if err := sinkEmpty(validImg); err == nil {
		t.Fatalf("expected error for empty pngPath, got nil")
	}

	// 2. Nil image input
	sinkValid := FilePreviewSink(filepath.Join(tmpDir, "test.png"))
	if err := sinkValid(nil); err == nil {
		t.Fatalf("expected error for nil image, got nil")
	}

	// 3. Destination in nonexistent directory
	sinkNonexistentDir := FilePreviewSink(filepath.Join(tmpDir, "nonexistent_dir", "test.png"))
	if err := sinkNonexistentDir(validImg); err == nil {
		t.Fatalf("expected error for nonexistent destination directory, got nil")
	}
}

// Test H — TestFramebufferSinkBGRA
func TestFramebufferSinkBGRA(t *testing.T) {
	tmpDir := t.TempDir()
	fbPath := filepath.Join(tmpDir, "fb0.raw")

	// Pre-create the output file to simulate existing fb0
	if err := os.WriteFile(fbPath, []byte{}, 0644); err != nil {
		t.Fatalf("failed to pre-create fb file: %v", err)
	}

	img := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))

	// Top-left pixel
	img.SetRGBA(0, 0, color.RGBA{R: 0x11, G: 0x22, B: 0x33, A: 0x44})

	// Secondary known pixel at (100, 200)
	img.SetRGBA(100, 200, color.RGBA{R: 0xAA, G: 0xBB, B: 0xCC, A: 0xDD})

	sink := FramebufferSink(fbPath)
	if err := sink(img); err != nil {
		t.Fatalf("FramebufferSink write failed: %v", err)
	}

	data, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("failed to read fb output: %v", err)
	}

	expectedLen := ScreenWidth * ScreenHeight * 4
	if len(data) != expectedLen {
		t.Fatalf("unexpected file size: got %d, want %d", len(data), expectedLen)
	}

	// Top-left pixel: expected B=0x33, G=0x22, R=0x11, A=0x44
	if data[0] != 0x33 || data[1] != 0x22 || data[2] != 0x11 || data[3] != 0x44 {
		t.Fatalf("top-left pixel mismatch: got [%x %x %x %x], want [33 22 11 44]",
			data[0], data[1], data[2], data[3])
	}

	// Coordinate (100, 200): offset = (200 * ScreenWidth + 100) * 4
	offset := (200*ScreenWidth + 100) * 4
	if data[offset+0] != 0xCC || data[offset+1] != 0xBB || data[offset+2] != 0xAA || data[offset+3] != 0xDD {
		t.Fatalf("pixel at (100, 200) mismatch: got [%x %x %x %x], want [cc bb aa dd]",
			data[offset+0], data[offset+1], data[offset+2], data[offset+3])
	}
}

// Test I — TestFramebufferSinkErrors
func TestFramebufferSinkErrors(t *testing.T) {
	tmpDir := t.TempDir()
	validImg := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))

	// 1. Empty path
	sinkEmpty := FramebufferSink("")
	if err := sinkEmpty(validImg); err == nil {
		t.Fatalf("expected error for empty fbPath, got nil")
	}

	// 2. Nil image
	sinkValid := FramebufferSink(filepath.Join(tmpDir, "dummy_fb"))
	if err := sinkValid(nil); err == nil {
		t.Fatalf("expected error for nil image, got nil")
	}

	// 3. Incorrect dimensions (not 1920x1080)
	smallImg := image.NewRGBA(image.Rect(0, 0, 800, 600))
	if err := sinkValid(smallImg); err == nil {
		t.Fatalf("expected error for 800x600 image dimensions, got nil")
	}

	// 4. Nonexistent framebuffer path (must not create file)
	nonexistentPath := filepath.Join(tmpDir, "nonexistent_fb0")
	sinkNonexistent := FramebufferSink(nonexistentPath)
	if err := sinkNonexistent(validImg); err == nil {
		t.Fatalf("expected error for nonexistent framebuffer path, got nil")
	}
	if _, statErr := os.Stat(nonexistentPath); !os.IsNotExist(statErr) {
		t.Fatalf("nonexistent framebuffer path should not have been created")
	}
}

// Test J — TestFramebufferSinkWritesCompleteImage
func TestFramebufferSinkWritesCompleteImage(t *testing.T) {
	tmpDir := t.TempDir()
	fbPath := filepath.Join(tmpDir, "fb_complete.raw")

	if err := os.WriteFile(fbPath, []byte{}, 0644); err != nil {
		t.Fatalf("failed to create fb file: %v", err)
	}

	img := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	// Fill with a deterministic pattern
	for y := 0; y < ScreenHeight; y++ {
		for x := 0; x < ScreenWidth; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(x % 256),
				G: uint8(y % 256),
				B: uint8((x + y) % 256),
				A: 255,
			})
		}
	}

	sink := FramebufferSink(fbPath)
	if err := sink(img); err != nil {
		t.Fatalf("FramebufferSink failed: %v", err)
	}

	info, err := os.Stat(fbPath)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	expectedLen := int64(ScreenWidth * ScreenHeight * 4)
	if info.Size() != expectedLen {
		t.Fatalf("file size mismatch: got %d, want %d", info.Size(), expectedLen)
	}

	// Sample check multiple rows to ensure no truncation or row skipping
	f, err := os.Open(fbPath)
	if err != nil {
		t.Fatalf("failed to open output: %v", err)
	}
	defer f.Close()

	sampleRows := []int{0, 1, 539, 1079}
	rowBuf := make([]byte, ScreenWidth*4)

	for _, row := range sampleRows {
		offset := int64(row * ScreenWidth * 4)
		n, err := f.ReadAt(rowBuf, offset)
		if err != nil {
			t.Fatalf("failed to read row %d: %v", row, err)
		}
		if n != len(rowBuf) {
			t.Fatalf("short read on row %d: got %d bytes", row, n)
		}

		// Check first and last pixel of row
		expectedB0 := uint8((0 + row) % 256)
		expectedG0 := uint8(row % 256)
		expectedR0 := uint8(0 % 256)
		expectedA0 := uint8(255)

		if rowBuf[0] != expectedB0 || rowBuf[1] != expectedG0 || rowBuf[2] != expectedR0 || rowBuf[3] != expectedA0 {
			t.Fatalf("row %d pixel 0 mismatch: got [%v %v %v %v], want [%v %v %v %v]",
				row, rowBuf[0], rowBuf[1], rowBuf[2], rowBuf[3], expectedB0, expectedG0, expectedR0, expectedA0)
		}

		lastX := ScreenWidth - 1
		lastIdx := lastX * 4
		expectedBLast := uint8((lastX + row) % 256)
		expectedGLast := uint8(row % 256)
		expectedRLast := uint8(lastX % 256)
		expectedALast := uint8(255)

		if rowBuf[lastIdx+0] != expectedBLast || rowBuf[lastIdx+1] != expectedGLast || rowBuf[lastIdx+2] != expectedRLast || rowBuf[lastIdx+3] != expectedALast {
			t.Fatalf("row %d pixel %d mismatch: got [%v %v %v %v], want [%v %v %v %v]",
				row, lastX, rowBuf[lastIdx+0], rowBuf[lastIdx+1], rowBuf[lastIdx+2], rowBuf[lastIdx+3],
				expectedBLast, expectedGLast, expectedRLast, expectedALast)
		}
	}
}

func TestFramebufferSinkRGB565Scaled(t *testing.T) {
	tmpDir := t.TempDir()
	fbPath := filepath.Join(tmpDir, "fb_720p_16bpp.raw")

	if err := os.WriteFile(fbPath, []byte{}, 0644); err != nil {
		t.Fatalf("failed to create fb file: %v", err)
	}

	geom := FBGeometry{
		Width:        1280,
		Height:       720,
		BitsPerPixel: 16,
		Stride:       2560,
	}

	// 1920x1080 canvas filled with solid red (255, 0, 0)
	img := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	for y := 0; y < ScreenHeight; y++ {
		for x := 0; x < ScreenWidth; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
		}
	}

	sink := FramebufferSinkWithGeometry(fbPath, geom)
	if err := sink(img); err != nil {
		t.Fatalf("FramebufferSinkWithGeometry failed: %v", err)
	}

	data, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}

	expectedLen := 720 * 2560
	if len(data) != expectedLen {
		t.Fatalf("file size mismatch: got %d, want %d", len(data), expectedLen)
	}

	// Red in RGB565 is 0xF800, which in little-endian bytes is [0x00, 0xF8]
	if data[0] != 0x00 || data[1] != 0xF8 {
		t.Fatalf("pixel 0 mismatch: got [%x %x], want [00 f8]", data[0], data[1])
	}
}

func TestRenderAdSlidesGradients(t *testing.T) {
	expectedCenterColors := [3]color.RGBA{
		{R: 37, G: 99, B: 235, A: 255},  // Slide 0: Center 50% Primary Blue #2563EB
		{R: 16, G: 185, B: 129, A: 255}, // Slide 1: Center 50% Emerald Green #10B981
		{R: 124, G: 58, B: 237, A: 255}, // Slide 2: Center 50% Violet #7C3AED
	}

	for i, expected := range expectedCenterColors {
		img, err := Render(ScreenState{
			Mode:         ModeIdle,
			QRContent:    "https://kiosk.test/idle",
			AdSlideIndex: i,
		})
		if err != nil {
			t.Fatalf("Render slide %d failed: %v", i, err)
		}

		// Sample along center diagonal (t = 0.5) where dx + dy = (1220 + 930) / 2 = 1075
		// e.g. dx = 700 (x = 740), dy = 375 (y = 485)
		sampledCenter := img.RGBAAt(740, 485)
		if sampledCenter != expected {
			t.Fatalf("slide %d center gradient color mismatch at (740, 485): got %v, want %v", i, sampledCenter, expected)
		}

		// Verify rounded corner masking at outer corner (40, 110) against Slate background
		cornerSample := img.RGBAAt(40, 110)
		if cornerSample != colorBgSlate {
			t.Fatalf("slide %d outer corner (40, 110) not masked with colorBgSlate: got %v, want %v", i, cornerSample, colorBgSlate)
		}
	}
}

func TestRenderAdSlideTransition(t *testing.T) {
	// Transitioning from Slide 0 (Blue gradient) to Slide 1 (Green gradient) at 50%
	img, err := Render(ScreenState{
		Mode:           ModeIdle,
		QRContent:      "https://kiosk.test/idle",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
	})
	if err != nil {
		t.Fatalf("Render transition failed: %v", err)
	}

	// At 50% transition, card width is 1203.
	// Outgoing Slide 0 occupies the left half, incoming Slide 1 occupies the right half.
	leftSample := img.RGBAAt(300, 200)
	if leftSample.B < 200 || leftSample.R > 60 {
		t.Fatalf("expected left side of transition card to be Slide 0 Blue gradient, got %v", leftSample)
	}

	rightSample := img.RGBAAt(1000, 200)
	if rightSample.G < 120 || rightSample.B > 100 {
		t.Fatalf("expected right side of transition card to be Slide 1 Green gradient, got %v", rightSample)
	}

	// Verify corner masking still intact during active transition
	cornerSample := img.RGBAAt(40, 110)
	if cornerSample != colorBgSlate {
		t.Fatalf("transition outer corner (40, 110) not masked with colorBgSlate: got %v, want %v", cornerSample, colorBgSlate)
	}
}

func TestConfigureTarget720p(t *testing.T) {
	// Configure 1280x720 target
	ConfigureTarget(FramebufferGeometry{
		Width:        1280,
		Height:       720,
		BitsPerPixel: 32,
		Stride:       1280 * 4,
	})
	defer ConfigureTarget(FramebufferGeometry{
		Width:        ScreenWidth,
		Height:       ScreenHeight,
		BitsPerPixel: 32,
		Stride:       ScreenWidth * 4,
	})

	tw, th := GetTargetResolution()
	if tw != 1280 || th != 720 {
		t.Fatalf("unexpected target resolution: got %dx%d, want 1280x720", tw, th)
	}

	img, err := Render(ScreenState{
		Mode:           ModeIdle,
		QRContent:      "https://kiosk.test/720p",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
	})
	if err != nil {
		t.Fatalf("Render 720p failed: %v", err)
	}

	expectedBounds := image.Rect(0, 0, 1280, 720)
	if img.Bounds() != expectedBounds {
		t.Fatalf("unexpected image bounds for 720p: got %v, want %v", img.Bounds(), expectedBounds)
	}

	// Verify that the left card contains Slide 0 Blue gradient and right side contains Slide 1 Green gradient
	// Scaled card: x ~ 25 to 827, y ~ 93 to 653
	leftSample := img.RGBAAt(200, 150)
	if leftSample.B < 180 || leftSample.R > 70 {
		t.Fatalf("expected left side of 720p transition card to be Slide 0 Blue, got %v", leftSample)
	}
	rightSample := img.RGBAAt(650, 150)
	if rightSample.G < 110 || rightSample.B > 110 {
		t.Fatalf("expected right side of 720p transition card to be Slide 1 Green, got %v", rightSample)
	}
}

func TestConfigureAdsDynamic(t *testing.T) {
	defer ConfigureAds(nil)

	customAds := []contracts.AdItem{
		{
			ID:          "custom-1",
			Title:       "Special Promo",
			Description: "50% off campus printing this week only.",
			Type:        contracts.AdTypeGradient,
			GradientC0:  "#7C2D12",
			GradientC1:  "#EA580C",
			GradientC2:  "#F59E0B",
			SortOrder:   1,
			IsActive:    true,
		},
		{
			ID:          "custom-2",
			Title:       "Night Owl Hours",
			Description: "Kiosks open 24/7 in library common area.",
			Type:        contracts.AdTypeGradient,
			GradientC0:  "#0F172A",
			GradientC1:  "#334155",
			GradientC2:  "#1E293B",
			SortOrder:   2,
			IsActive:    true,
		},
	}

	ConfigureAds(customAds)

	count := GetAdSlideCount()
	if count != 2 {
		t.Fatalf("expected slide count 2, got %d", count)
	}

	img0 := GetAdSlideImage(0)
	if img0 == nil {
		t.Fatal("expected non-nil image for slide 0")
	}

	img, err := Render(ScreenState{
		Mode:           ModeIdle,
		QRContent:      "https://kiosk.test/custom",
		AdSlideIndex:   0,
		TransitionFrom: -1,
	})
	if err != nil {
		t.Fatalf("Render failed with custom ads: %v", err)
	}
	if img == nil {
		t.Fatal("expected non-nil render output")
	}
}

func benchmarkRenderMode(b *testing.B, w, h int, state ScreenState) {
	ConfigureTarget(FramebufferGeometry{Width: w, Height: h, BitsPerPixel: 32, Stride: w * 4})
	defer ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})

	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if err := RenderTo(dst, state); err != nil {
		b.Fatalf("warmup RenderTo failed: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := RenderTo(dst, state); err != nil {
			b.Fatalf("RenderTo failed: %v", err)
		}
	}
}

func BenchmarkRenderIdle1080p(b *testing.B) {
	benchmarkRenderMode(b, 1920, 1080, ScreenState{
		Mode:           ModeIdle,
		QRContent:      "https://xeroxgo.vercel.app/kiosk/bench",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
	})
}

func BenchmarkRenderIdle720p(b *testing.B) {
	benchmarkRenderMode(b, 1280, 720, ScreenState{
		Mode:           ModeIdle,
		QRContent:      "https://xeroxgo.vercel.app/kiosk/bench",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
	})
}

func BenchmarkRenderPINEntry1024x768(b *testing.B) {
	benchmarkRenderMode(b, 1024, 768, ScreenState{
		Mode:      ModePINEntry,
		QRContent: "https://xeroxgo.vercel.app/kiosk/bench",
		PINDigits: "1234",
		PINError:  "Invalid PIN code. Please try again.",
	})
}

func BenchmarkRenderPrinting720p(b *testing.B) {
	benchmarkRenderMode(b, 1280, 720, ScreenState{
		Mode:        ModePrinting,
		CurrentPage: 3,
		TotalPages:  10,
		Message:     "Printing document...",
	})
}

func TestDisplayRenderingConsistency_MultiResolution(t *testing.T) {
	origNow := nowFunc
	fixedTime := time.Date(2026, 12, 3, 21, 15, 0, 0, time.UTC)
	nowFunc = func() time.Time { return fixedTime }
	defer func() {
		nowFunc = origNow
		ConfigureAds(nil)
		ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})
	}()

	resolutions := []struct {
		name      string
		w, h      int
		wantVP    image.Rectangle
		hasLetter bool
	}{
		{"1920x1080", 1920, 1080, image.Rect(0, 0, 1920, 1080), false},
		{"1366x768", 1366, 768, image.Rect(0, 0, 1365, 768), true},
		{"1280x720", 1280, 720, image.Rect(0, 0, 1280, 720), false},
		{"1024x768", 1024, 768, image.Rect(0, 96, 1024, 672), true},
		{"2560x1440", 2560, 1440, image.Rect(0, 0, 2560, 1440), false},
	}

	states := []struct {
		name        string
		singleSlide bool
		state       ScreenState
	}{
		{
			name: "idle_carousel",
			state: ScreenState{
				Mode:           ModeIdle,
				QRContent:      "https://xeroxgo.vercel.app/kiosk/ui01",
				AdSlideIndex:   0,
				TransitionFrom: -1,
			},
		},
		{
			name:        "idle_single_ad",
			singleSlide: true,
			state: ScreenState{
				Mode:           ModeIdle,
				QRContent:      "https://xeroxgo.vercel.app/kiosk/ui01",
				AdSlideIndex:   0,
				TransitionFrom: -1,
			},
		},
		{
			name: "idle_transition",
			state: ScreenState{
				Mode:           ModeIdle,
				QRContent:      "https://xeroxgo.vercel.app/kiosk/ui01",
				AdSlideIndex:   1,
				TransitionFrom: 0,
				TransitionProg: 0.5,
			},
		},
		{
			name: "pin_entry_digits",
			state: ScreenState{
				Mode:      ModePINEntry,
				QRContent: "https://xeroxgo.vercel.app/kiosk/ui01",
				PINDigits: "4829",
			},
		},
		{
			name: "pin_entry_error",
			state: ScreenState{
				Mode:      ModePINEntry,
				QRContent: "https://xeroxgo.vercel.app/kiosk/ui01",
				PINDigits: "482",
				PINError:  "Invalid PIN code. Please try again.",
			},
		},
		{
			name: "checkout",
			state: ScreenState{
				Mode: ModePaymentPending,
				OrderSummary: &OrderSummary{
					OrderID:         "ord-ui01",
					TotalPricePaise: 1500,
					TotalPages:      4,
					TotalSheets:     4,
					Copies:          1,
					Duplex:          "simplex",
					ColorMode:       "mono",
				},
				TimeoutSeconds: 45,
			},
		},
		{
			name: "printing",
			state: ScreenState{
				Mode:        ModePrinting,
				CurrentPage: 2,
				TotalPages:  4,
				Message:     "Printing your document...",
			},
		},
		{
			name: "completed",
			state: ScreenState{
				Mode:    ModeCompleted,
				Message: "Printing Complete!",
				Detail:  "Please collect your pages.",
			},
		},
		{
			name: "unavailable",
			state: ScreenState{
				Mode:    ModeError,
				Message: "Printer Unavailable",
				Detail:  "Paper tray is empty.",
			},
		},
	}

	curSingleSlide := false
	ConfigureAds(nil)

	for _, res := range resolutions {
		vp := ComputeContentViewport(res.w, res.h)
		if vp != res.wantVP {
			t.Fatalf("ComputeContentViewport(%dx%d) = %v, want %v", res.w, res.h, vp, res.wantVP)
		}

		ConfigureTarget(FramebufferGeometry{Width: res.w, Height: res.h, BitsPerPixel: 32, Stride: res.w * 4})

		for _, sc := range states {
			if sc.singleSlide != curSingleSlide {
				if sc.singleSlide {
					ConfigureAds(defaultAdItems[:1])
				} else {
					ConfigureAds(nil)
				}
				curSingleSlide = sc.singleSlide
			}

			img, err := Render(sc.state)
			if err != nil {
				t.Fatalf("Render(%s, %s) failed: %v", res.name, sc.name, err)
			}
			if img.Bounds() != image.Rect(0, 0, res.w, res.h) {
				t.Fatalf("Render(%s, %s) bounds=%v, want 0,0-%dx%d", res.name, sc.name, img.Bounds(), res.w, res.h)
			}

			// Verify letterbox/pillarbox margins are pure black when aspect ratio differs from 16:9.
			if res.hasLetter {
				if vp.Min.Y > 0 {
					if px := img.RGBAAt(res.w/2, 0); px != colorBlack {
						t.Fatalf("%s %s: expected black top letterbox at y=0, got %v", res.name, sc.name, px)
					}
					if px := img.RGBAAt(res.w/2, res.h-1); px != colorBlack {
						t.Fatalf("%s %s: expected black bottom letterbox at y=%d, got %v", res.name, sc.name, res.h-1, px)
					}
				}
				if vp.Max.X < res.w {
					if px := img.RGBAAt(res.w-1, res.h/2); px != colorBlack {
						t.Fatalf("%s %s: expected black right pillarbox at x=%d, got %v", res.name, sc.name, res.w-1, px)
					}
				}
			}

			// Verify PIN error message renders strictly inside scaled btnRect (no overlap with PIN boxes or header).
			if sc.name == "pin_entry_error" {
				s := computeViewportScale(vp)
				btnRect := scaleCanonicalRect(image.Rect(1320, 884, 1850, 950), vp, s)
				_, boxesTopY := scaleCanonicalPoint(1280, 758, vp, s)
				_, boxesBotY := scaleCanonicalPoint(1280, 758+96, vp, s)
				if btnRect.Min.Y <= boxesBotY {
					t.Fatalf("%s: btnRect.Min.Y (%d) must be below PIN boxes (%d)", res.name, btnRect.Min.Y, boxesBotY)
				}
				// Confirm no red error pixels leaked above PIN boxes.
				for y := vp.Min.Y; y < boxesTopY; y += 2 {
					for x := btnRect.Min.X; x < btnRect.Max.X; x += 2 {
						c := img.RGBAAt(x, y)
						if c.R > 210 && c.G < 90 && c.B < 90 {
							t.Fatalf("%s: red error pixel %v leaked above PIN boxes at (%d,%d)", res.name, c, x, y)
						}
					}
				}
				// Confirm red error pixels ARE present inside btnRect.
				foundRed := false
				for y := btnRect.Min.Y; y < btnRect.Max.Y && !foundRed; y++ {
					for x := btnRect.Min.X; x < btnRect.Max.X; x++ {
						c := img.RGBAAt(x, y)
						if c.R > 200 && c.G < 100 && c.B < 100 {
							foundRed = true
							break
						}
					}
				}
				if !foundRed {
					t.Fatalf("%s: expected red error pixels inside scaled btnRect %v", res.name, btnRect)
				}
			}
		}
	}
}

func TestDisplayRendering_CacheInvalidationAndPreviewFBEq(t *testing.T) {
	origNow := nowFunc
	fixedTime := time.Date(2026, 12, 3, 21, 15, 0, 0, time.UTC)
	nowFunc = func() time.Time { return fixedTime }
	defer func() {
		nowFunc = origNow
		ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})
	}()

	state := ScreenState{
		Mode:           ModePINEntry,
		QRContent:      "https://xeroxgo.vercel.app/kiosk/cache-test",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
		PINDigits:      "12",
		PINError:       "PIN expired",
	}

	// Render 1080p -> 1024x768 -> 1080p and verify 1080p output is pixel-identical before and after.
	ConfigureTarget(FramebufferGeometry{Width: 1920, Height: 1080, BitsPerPixel: 32, Stride: 1920 * 4})
	img1080A, err := Render(state)
	if err != nil {
		t.Fatalf("Render 1080p A: %v", err)
	}

	ConfigureTarget(FramebufferGeometry{Width: 1024, Height: 768, BitsPerPixel: 32, Stride: 1024 * 4})
	img1024, err := Render(state)
	if err != nil {
		t.Fatalf("Render 1024x768: %v", err)
	}
	if img1024.Bounds() != image.Rect(0, 0, 1024, 768) {
		t.Fatalf("unexpected 1024x768 bounds: %v", img1024.Bounds())
	}

	ConfigureTarget(FramebufferGeometry{Width: 1920, Height: 1080, BitsPerPixel: 32, Stride: 1920 * 4})
	img1080B, err := Render(state)
	if err != nil {
		t.Fatalf("Render 1080p B: %v", err)
	}
	if !bytes.Equal(img1080A.Pix, img1080B.Pix) {
		t.Fatalf("1080p render not pixel-identical after target dimension switch")
	}

	// Verify browser preview PNG and 32bpp BGRA framebuffer output share identical pixel content at 1366x768.
	ConfigureTarget(FramebufferGeometry{Width: 1366, Height: 768, BitsPerPixel: 32, Stride: 1366 * 4})
	rendered, err := Render(state)
	if err != nil {
		t.Fatalf("Render 1366x768: %v", err)
	}

	tmpDir := t.TempDir()
	pngPath := filepath.Join(tmpDir, "preview.png")
	fbPath := filepath.Join(tmpDir, "fb0.raw")
	if err := os.WriteFile(fbPath, []byte{}, 0644); err != nil {
		t.Fatalf("create fbPath: %v", err)
	}

	if err := FilePreviewSink(pngPath)(rendered); err != nil {
		t.Fatalf("FilePreviewSink: %v", err)
	}
	fbGeom := FramebufferGeometry{Width: 1366, Height: 768, BitsPerPixel: 32, Stride: 1366 * 4}
	if err := FramebufferSinkWithGeometry(fbPath, fbGeom)(rendered); err != nil {
		t.Fatalf("FramebufferSinkWithGeometry: %v", err)
	}

	pngFile, err := os.Open(pngPath)
	if err != nil {
		t.Fatalf("open preview png: %v", err)
	}
	defer pngFile.Close()
	decodedPNG, _, err := image.Decode(pngFile)
	if err != nil {
		t.Fatalf("decode preview png: %v", err)
	}
	fbBytes, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fbBytes: %v", err)
	}
	if len(fbBytes) != 1366*768*4 {
		t.Fatalf("fb byte len=%d, want %d", len(fbBytes), 1366*768*4)
	}
	for y := 0; y < 768; y++ {
		for x := 0; x < 1366; x++ {
			pr, pg, pb, pa := decodedPNG.At(x, y).RGBA()
			off := y*1366*4 + x*4
			fbB, fbG, fbR, fbA := fbBytes[off+0], fbBytes[off+1], fbBytes[off+2], fbBytes[off+3]
			if uint8(pr>>8) != fbR || uint8(pg>>8) != fbG || uint8(pb>>8) != fbB || uint8(pa>>8) != fbA {
				t.Fatalf("preview vs fb pixel mismatch at (%d,%d): png=(%d,%d,%d,%d) fb=(%d,%d,%d,%d)",
					x, y, uint8(pr>>8), uint8(pg>>8), uint8(pb>>8), uint8(pa>>8), fbR, fbG, fbB, fbA)
			}
		}
	}

	// Verify 16bpp RGB565 framebuffer parity at 1280x720 across all pixels within RGB565+Bayer quantization bounds.
	ConfigureTarget(FramebufferGeometry{Width: 1280, Height: 720, BitsPerPixel: 16, Stride: 1280 * 2})
	rendered720, err := Render(state)
	if err != nil {
		t.Fatalf("Render 1280x720: %v", err)
	}
	png720Path := filepath.Join(tmpDir, "preview720.png")
	fb720Path := filepath.Join(tmpDir, "fb720_16bpp.raw")
	if err := os.WriteFile(fb720Path, []byte{}, 0644); err != nil {
		t.Fatalf("create fb720Path: %v", err)
	}
	if err := FilePreviewSink(png720Path)(rendered720); err != nil {
		t.Fatalf("FilePreviewSink 720: %v", err)
	}
	fb720Geom := FramebufferGeometry{Width: 1280, Height: 720, BitsPerPixel: 16, Stride: 1280 * 2}
	if err := FramebufferSinkWithGeometry(fb720Path, fb720Geom)(rendered720); err != nil {
		t.Fatalf("FramebufferSinkWithGeometry 720: %v", err)
	}
	png720File, err := os.Open(png720Path)
	if err != nil {
		t.Fatalf("open preview720 png: %v", err)
	}
	defer png720File.Close()
	decoded720PNG, _, err := image.Decode(png720File)
	if err != nil {
		t.Fatalf("decode preview720 png: %v", err)
	}
	fb720Bytes, err := os.ReadFile(fb720Path)
	if err != nil {
		t.Fatalf("read fb720Bytes: %v", err)
	}
	if len(fb720Bytes) != 1280*720*2 {
		t.Fatalf("fb720 byte len=%d, want %d", len(fb720Bytes), 1280*720*2)
	}
	absDiff := func(a, b int) int {
		if a < b {
			return b - a
		}
		return a - b
	}
	for y := 0; y < 720; y++ {
		for x := 0; x < 1280; x++ {
			pr, pg, pb, _ := decoded720PNG.At(x, y).RGBA()
			off := y*1280*2 + x*2
			px565 := uint16(fb720Bytes[off]) | (uint16(fb720Bytes[off+1]) << 8)
			fbR := int(((px565 >> 11) & 0x1F) * 255 / 31)
			fbG := int(((px565 >> 5) & 0x3F) * 255 / 63)
			fbB := int((px565 & 0x1F) * 255 / 31)
			if absDiff(int(pr>>8), fbR) > 12 || absDiff(int(pg>>8), fbG) > 6 || absDiff(int(pb>>8), fbB) > 12 {
				t.Fatalf("720p RGB565 mismatch at (%d,%d): png=(%d,%d,%d) fb565=(%d,%d,%d)",
					x, y, pr>>8, pg>>8, pb>>8, fbR, fbG, fbB)
			}
		}
	}
}

func TestDisplayRendering_1080pBaselinePixelEquivalence(t *testing.T) {
	origNow := nowFunc
	fixedTime := time.Date(2026, 12, 3, 21, 15, 0, 0, time.UTC)
	nowFunc = func() time.Time { return fixedTime }
	ConfigureAds(nil)
	ConfigureTarget(FramebufferGeometry{Width: 1920, Height: 1080, BitsPerPixel: 32, Stride: 1920 * 4})
	defer func() {
		nowFunc = origNow
		ConfigureAds(nil)
		ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})
	}()

	expected := []struct {
		name  string
		hash  string
		state ScreenState
	}{
		{"idle", "5aa5ad3f10c9311e6507f1376bdbb2cb4ae45c97ca20a1c1ff06322270d2ad30", ScreenState{Mode: ModeIdle, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", AdSlideIndex: 0, TransitionFrom: -1}},
		{"pin_digits", "a9564c2c6fbe9ba7e0dda75cb72ef9efc3f07c5ecabe5d13faae5edef9d130c1", ScreenState{Mode: ModePINEntry, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", AdSlideIndex: 0, TransitionFrom: -1, PINDigits: "4829"}},
		{"pin_error", "8ba43eb7e2f1ebffa788685ad1ccfc29feee8f823000b4d03f479b5f4e0935a7", ScreenState{Mode: ModePINEntry, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", AdSlideIndex: 0, TransitionFrom: -1, PINDigits: "482", PINError: "Invalid PIN code. Please try again."}},
		{"pin_loading", "5f025fca6bef39e7788de2e69da69b3f7059103ff0aa5deaf4826f16623e98da", ScreenState{Mode: ModePINEntry, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", AdSlideIndex: 0, TransitionFrom: -1, PINDigits: "4829", PINLoading: true}},
		{"ad_transition", "704f3851a0d1926c4d0fc5beb854356bb68be53a842731dd2c21b3a75d02fc85", ScreenState{Mode: ModeIdle, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", AdSlideIndex: 1, TransitionFrom: 0, TransitionProg: 0.5}},
		{"checkout_with_qr", "fb95f5e06de1f264f8e01aeffdd562e5fc06c328e4cf3f28eea7d9b8b100016a", ScreenState{Mode: ModePaymentPending, QRContent: "https://xeroxgo.vercel.app/kiosk/ui01-det", OrderSummary: &OrderSummary{OrderID: "ord-ui01-det", TotalPricePaise: 1500, TotalPages: 4, TotalSheets: 4, Copies: 1, Duplex: "simplex", ColorMode: "mono"}, TimeoutSeconds: 45}},
		{"printing", "5c5586dd0fda2b473b25688bdcb02021520b3c2235d0455bd2e7ed948171685a", ScreenState{Mode: ModePrinting, CurrentPage: 2, TotalPages: 4, Message: "Printing your document..."}},
		{"completion", "560142e490e7aacb96a81b4d9ebbc289a94a06375072b69e3837bf1e5b8e9548", ScreenState{Mode: ModeCompleted, Message: "Printing Complete!", Detail: "Please collect your pages."}},
		{"unavailable", "4f8dc3a20a1db07f809979f6266e7df9fec9998e5ea602b7ffd73eecfc42ef61", ScreenState{Mode: ModeError, Message: "Printer Unavailable", Detail: "Paper tray is empty."}},
	}

	buf := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	for _, tc := range expected {
		if err := RenderTo(buf, tc.state); err != nil {
			t.Fatalf("RenderTo(%s): %v", tc.name, err)
		}
		sum := sha256.Sum256(buf.Pix)
		got := hex.EncodeToString(sum[:])
		if got != tc.hash {
			t.Fatalf("1080p baseline hash mismatch for %s: got %s, want %s", tc.name, got, tc.hash)
		}
	}
}

func TestRenderErrorScreen_ApprovedDesign(t *testing.T) {
	origNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, 12, 4, 14, 35, 0, 0, time.UTC) }
	defer func() { nowFunc = origNow }()

	buf := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	state := ScreenState{
		Mode:             ModeError,
		ErrorTitle:       "Paper Jam",
		ErrorDescription: "A paper jam has been detected inside the printer.",
		ErrorInstruction: "Please try again later.",
		ErrorCode:        "XG-101",
	}
	if err := RenderTo(buf, state); err != nil {
		t.Fatalf("RenderTo failed: %v", err)
	}

	// Verify #FEE2E2 circle at (960, 390), diameter 264 (radius 132)
	inside := buf.RGBAAt(960, 280)
	if inside != colorCircleRedBg {
		t.Fatalf("expected #FEE2E2 inside warning circle at (960,280), got %+v", inside)
	}
	outside := buf.RGBAAt(960, 240)
	if outside != colorBgSlate {
		t.Fatalf("expected #F8FAFC outside warning circle at (960,240), got %+v", outside)
	}

	// Verify red (#EF4444) title pixels exist in the title band (y=565..635) and no #1E293B title pixels
	redTitlePixels := 0
	for y := 565; y <= 635; y++ {
		for x := 600; x <= 1320; x++ {
			c := buf.RGBAAt(x, y)
			if c == colorErrorRed {
				redTitlePixels++
			}
			if c == colorTextPrimary {
				t.Fatalf("unexpected dark slate #1E293B pixel in red title band at (%d,%d)", x, y)
			}
		}
	}
	if redTitlePixels < 200 {
		t.Fatalf("expected substantial red (#EF4444) title pixels, got %d", redTitlePixels)
	}

	// Verify NO residual bottom-right error code
	for y := 1000; y < ScreenHeight; y++ {
		for x := 1500; x < ScreenWidth; x++ {
			if buf.RGBAAt(x, y) != colorBgSlate {
				t.Fatalf("unexpected residual pixel in bottom-right corner at (%d,%d)", x, y)
			}
		}
	}

	// Verify centered ERROR CODE label (#64748B) around baseline y=858
	labelPixels := 0
	for y := 838; y <= 862; y++ {
		for x := 840; x <= 1080; x++ {
			if buf.RGBAAt(x, y) == colorTextSecondary {
				labelPixels++
			}
		}
	}
	if labelPixels < 40 {
		t.Fatalf("expected centered ERROR CODE label pixels in #64748B, got %d", labelPixels)
	}

	// Verify centered XG-101 code (#334155) around baseline y=898
	codePixels := 0
	for y := 870; y <= 905; y++ {
		for x := 840; x <= 1080; x++ {
			if buf.RGBAAt(x, y) == colorTextMutedDark {
				codePixels++
			}
		}
	}
	if codePixels < 80 {
		t.Fatalf("expected centered XG-101 code pixels in #334155, got %d", codePixels)
	}

	// Verify long description & instruction wrap cleanly and shift centered code down without clipping
	longState := ScreenState{
		Mode:             ModeError,
		ErrorTitle:       "Temporarily Unavailable",
		ErrorDescription: "Printing is temporarily unavailable while the kiosk completes verification and recovers safely from an interrupted telemetry cycle.",
		ErrorInstruction: "Please try again later once service readiness has been restored.",
		ErrorCode:        "XG-201",
	}
	if err := RenderTo(buf, longState); err != nil {
		t.Fatalf("RenderTo(longState) failed: %v", err)
	}
	for y := 650; y <= 960; y++ {
		for x := 0; x < 120; x++ {
			if buf.RGBAAt(x, y) != colorBgSlate {
				t.Fatalf("long text overflowed left margin at (%d,%d)", x, y)
			}
		}
		for x := 1800; x < ScreenWidth; x++ {
			if buf.RGBAAt(x, y) != colorBgSlate {
				t.Fatalf("long text overflowed right margin at (%d,%d)", x, y)
			}
		}
	}
	wrappedCodePixels := 0
	for y := 915; y <= 960; y++ {
		for x := 840; x <= 1080; x++ {
			if buf.RGBAAt(x, y) == colorTextMutedDark {
				wrappedCodePixels++
			}
		}
	}
	if wrappedCodePixels < 80 {
		t.Fatalf("expected shifted XG-201 code pixels below wrapped description, got %d", wrappedCodePixels)
	}
}

func TestRenderCompletedScreen_ApprovedDesign(t *testing.T) {
	origNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, 12, 4, 14, 35, 0, 0, time.UTC) }
	defer func() { nowFunc = origNow }()

	buf := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	state := ScreenState{
		Mode:    ModeCompleted,
		Message: "Printing Complete!",
		Detail:  "Order #1234",
	}
	if err := RenderTo(buf, state); err != nil {
		t.Fatalf("RenderTo failed: %v", err)
	}

	// Verify #D1FAE5 circle at (960, 390), diameter 264 (radius 132)
	inside := buf.RGBAAt(960, 280)
	if inside != colorCircleGreenBg {
		t.Fatalf("expected #D1FAE5 inside success circle at (960,280), got %+v", inside)
	}
	outside := buf.RGBAAt(960, 240)
	if outside != colorBgSlate {
		t.Fatalf("expected #F8FAFC outside success circle at (960,240), got %+v", outside)
	}

	// Verify solid #10B981 checkmark pixels inside the circle
	checkPixels := 0
	for y := 320; y <= 460; y++ {
		for x := 870; x <= 1050; x++ {
			if buf.RGBAAt(x, y) == colorSuccessGreen {
				checkPixels++
			}
		}
	}
	if checkPixels < 500 {
		t.Fatalf("expected substantial solid green (#10B981) checkmark pixels, got %d", checkPixels)
	}

	// Verify green (#10B981) title pixels exist in the title band (y=565..635)
	greenTitlePixels := 0
	for y := 565; y <= 635; y++ {
		for x := 550; x <= 1370; x++ {
			if buf.RGBAAt(x, y) == colorSuccessGreen {
				greenTitlePixels++
			}
		}
	}
	if greenTitlePixels < 200 {
		t.Fatalf("expected substantial green (#10B981) title pixels, got %d", greenTitlePixels)
	}

	// Verify closing message (#64748B) around baseline y=898
	closingPixels := 0
	for y := 870; y <= 908; y++ {
		for x := 700; x <= 1220; x++ {
			if buf.RGBAAt(x, y) == colorTextSecondary {
				closingPixels++
			}
		}
	}
	if closingPixels < 80 {
		t.Fatalf("expected centered closing message pixels in #64748B around y=898, got %d", closingPixels)
	}

	// Verify no residual old card border at x=40, y=500
	if got := buf.RGBAAt(40, 500); got != colorBgSlate {
		t.Fatalf("expected #F8FAFC background without legacy card border at (40,500), got %+v", got)
	}
}

func TestConcurrentRenderConfigureAdsAndTarget(t *testing.T) {
	defer func() {
		ConfigureAds(nil)
		ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})
	}()

	resolutions := [][2]int{
		{1920, 1080},
		{1366, 768},
		{1280, 720},
		{1024, 768},
		{2560, 1440},
	}

	adSets := [][]contracts.AdItem{
		nil,
		defaultAdItems[:1],
		defaultAdItems[:2],
		defaultAdItems,
	}

	states := []ScreenState{
		{Mode: ModeIdle, QRContent: "https://xeroxgo.vercel.app/kiosk/conc", AdSlideIndex: 0, TransitionFrom: -1},
		{Mode: ModeIdle, QRContent: "https://xeroxgo.vercel.app/kiosk/conc", AdSlideIndex: 2, TransitionFrom: 0, TransitionProg: 0.45},
		{Mode: ModePINEntry, QRContent: "https://xeroxgo.vercel.app/kiosk/conc", PINDigits: "1234", PINError: "Invalid PIN"},
		{Mode: ModePINEntry, QRContent: "https://xeroxgo.vercel.app/kiosk/conc", PINDigits: "12", PINLoading: true},
		{Mode: ModePrinting, CurrentPage: 2, TotalPages: 4, Message: "Printing your document..."},
		{Mode: ModeCompleted, Message: "Printing Complete!", Detail: "Please collect your pages."},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 12; i++ {
				res := resolutions[(i+worker)%len(resolutions)]
				st := states[(i+worker)%len(states)]
				buf := image.NewRGBA(image.Rect(0, 0, res[0], res[1]))
				if err := RenderTo(buf, st); err != nil {
					errCh <- err
					return
				}
				if buf.RGBAAt(res[0]/2, res[1]/2).A != 255 {
					errCh <- os.ErrInvalid
					return
				}
			}
		}(r)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			ConfigureAds(adSets[i%len(adSets)])
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			res := resolutions[i%len(resolutions)]
			ConfigureTarget(FramebufferGeometry{Width: res[0], Height: res[1], BitsPerPixel: 32, Stride: res[0] * 4})
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent render/configure error: %v", err)
	}
}

// TestDisplayRendering_QRReadabilityAllResolutions optionally verifies rendered QR codes
// across all supported resolutions using OpenCV (cv2.QRCodeDetector) when available.
// If python3 or cv2 is not installed on the host/CI runner, the test is explicitly skipped.
func TestDisplayRendering_QRReadabilityAllResolutions(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("optional OpenCV QR decode skipped: python3 not installed")
	}
	if err := exec.Command("python3", "-c", "import cv2").Run(); err != nil {
		t.Skip("optional OpenCV QR decode skipped: python3 cv2 module unavailable")
	}

	defer ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight, BitsPerPixel: 32, Stride: ScreenWidth * 4})

	wantQR := "https://xeroxgo.vercel.app/kiosk/qr-readability"
	resolutions := [][2]int{
		{1920, 1080},
		{1366, 768},
		{1280, 720},
		{1024, 768},
		{2560, 1440},
	}

	tmpDir := t.TempDir()
	for _, res := range resolutions {
		ConfigureTarget(FramebufferGeometry{Width: res[0], Height: res[1], BitsPerPixel: 32, Stride: res[0] * 4})
		img, err := Render(ScreenState{
			Mode:           ModeIdle,
			QRContent:      wantQR,
			AdSlideIndex:   0,
			TransitionFrom: -1,
		})
		if err != nil {
			t.Fatalf("Render(%dx%d): %v", res[0], res[1], err)
		}
		pngPath := filepath.Join(tmpDir, "qr_"+filepath.Base(t.Name())+".png")
		if err := FilePreviewSink(pngPath)(img); err != nil {
			t.Fatalf("FilePreviewSink(%dx%d): %v", res[0], res[1], err)
		}
		out, err := exec.Command("python3", "-c", "import cv2,sys; d=cv2.QRCodeDetector(); v,_,_=d.detectAndDecode(cv2.imread(sys.argv[1])); print(v,end='')", pngPath).CombinedOutput()
		if err != nil {
			t.Fatalf("cv2 QR decode failed at %dx%d: %v (%s)", res[0], res[1], err, string(out))
		}
		if string(out) != wantQR {
			t.Fatalf("QR decoded mismatch at %dx%d: got %q, want %q", res[0], res[1], string(out), wantQR)
		}
	}
}

func TestFramebufferSink_AspectPreservingLetterbox(t *testing.T) {
	tmpDir := t.TempDir()
	fbPath := filepath.Join(tmpDir, "fb_1024x768.raw")
	if err := os.WriteFile(fbPath, []byte{}, 0644); err != nil {
		t.Fatalf("create fbPath: %v", err)
	}

	// 1920x1080 solid blue image written to 1024x768 32bpp BGRA framebuffer -> must letterbox top/bottom black.
	src := image.NewRGBA(image.Rect(0, 0, ScreenWidth, ScreenHeight))
	fillRect(src, src.Bounds(), colorPrimaryBlue)

	geom := FramebufferGeometry{Width: 1024, Height: 768, BitsPerPixel: 32, Stride: 1024 * 4}
	if err := FramebufferSinkWithGeometry(fbPath, geom)(src); err != nil {
		t.Fatalf("FramebufferSinkWithGeometry: %v", err)
	}

	fbBytes, err := os.ReadFile(fbPath)
	if err != nil {
		t.Fatalf("read fbBytes: %v", err)
	}
	// Top letterbox row (y=0, x=512) must be black (B=0,G=0,R=0,A=255)
	topOff := 0*geom.Stride + 512*4
	if fbBytes[topOff+0] != 0 || fbBytes[topOff+1] != 0 || fbBytes[topOff+2] != 0 || fbBytes[topOff+3] != 255 {
		t.Fatalf("expected black top letterbox pixel, got BGRA=%v", fbBytes[topOff:topOff+4])
	}
	// Center row (y=384, x=512) must be colorPrimaryBlue (B=235,G=99,R=37,A=255)
	midOff := 384*geom.Stride + 512*4
	if fbBytes[midOff+0] != colorPrimaryBlue.B || fbBytes[midOff+1] != colorPrimaryBlue.G || fbBytes[midOff+2] != colorPrimaryBlue.R {
		t.Fatalf("expected blue center pixel, got BGRA=%v", fbBytes[midOff:midOff+4])
	}
}

func TestRenderPreviewToPreservesLiveClock(t *testing.T) {
	originalClock := nowFunc
	defer func() { nowFunc = originalClock }()
	defer ConfigureTarget(FramebufferGeometry{Width: ScreenWidth, Height: ScreenHeight})

	at := time.Date(2026, 1, 1, 10, 30, 0, 0, time.UTC)
	liveAt := at
	clockCalls := 0
	nowFunc = func() time.Time {
		clockCalls++
		return liveAt
	}
	bounds := image.Rect(0, 0, 1280, 720)
	ConfigureTarget(FramebufferGeometry{Width: bounds.Dx(), Height: bounds.Dy()})

	for _, state := range []ScreenState{
		{Mode: ModeIdle, QRContent: "https://xeroxgo.invalid/", TransitionFrom: -1},
		{Mode: ModePINEntry, QRContent: "https://xeroxgo.invalid/", TransitionFrom: -1, PINDigits: "12"},
		{Mode: ModePrinting, CurrentPage: 3, TotalPages: 5},
	} {
		t.Run(string(state.Mode), func(t *testing.T) {
			liveAt = at
			clockCalls = 0
			preview, live := image.NewRGBA(bounds), image.NewRGBA(bounds)
			if err := RenderPreviewTo(preview, state, at); err != nil {
				t.Fatal(err)
			}
			if clockCalls != 0 {
				t.Fatal("preview read the live clock")
			}
			if err := RenderTo(live, state); err != nil {
				t.Fatal(err)
			}
			if clockCalls != 1 || !bytes.Equal(preview.Pix, live.Pix) {
				t.Fatal("matching preview and live clocks should produce identical pixels")
			}
			liveAt = at.Add(24*time.Hour + time.Minute)
			if err := RenderTo(live, state); err != nil {
				t.Fatal(err)
			}
			if clockCalls != 2 || bytes.Equal(preview.Pix, live.Pix) {
				t.Fatal("live rendering should read and reflect the updated clock")
			}
		})
	}
}
