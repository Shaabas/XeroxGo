package ui_ipc

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	xdraw "golang.org/x/image/draw"
)

// FramebufferGeometry holds the detected physical display dimensions and pixel layout.
type FramebufferGeometry struct {
	Width        int
	Height       int
	BitsPerPixel int
	Stride       int
}

// FBGeometry is an alias for FramebufferGeometry for test compatibility.
type FBGeometry = FramebufferGeometry

// DetectFramebufferGeometry reads geometry parameters from sysfs.
func DetectFramebufferGeometry(fbPath string) FramebufferGeometry {
	geom := FramebufferGeometry{
		Width:        1920,
		Height:       1080,
		BitsPerPixel: 32,
		Stride:       1920 * 4,
	}

	fbBase := filepath.Base(fbPath)
	sysfsDir := filepath.Join("/sys/class/graphics", fbBase)

	if sizeBytes, err := os.ReadFile(filepath.Join(sysfsDir, "virtual_size")); err == nil {
		parts := strings.Split(strings.TrimSpace(string(sizeBytes)), ",")
		if len(parts) == 2 {
			if w, werr := strconv.Atoi(parts[0]); werr == nil && w > 0 {
				geom.Width = w
			}
			if h, herr := strconv.Atoi(parts[1]); herr == nil && h > 0 {
				geom.Height = h
			}
		}
	}

	if bppBytes, err := os.ReadFile(filepath.Join(sysfsDir, "bits_per_pixel")); err == nil {
		if bpp, perr := strconv.Atoi(strings.TrimSpace(string(bppBytes))); perr == nil && bpp > 0 {
			geom.BitsPerPixel = bpp
		}
	}

	strideRead := false
	for _, name := range []string{"stride", "line_length"} {
		if strideBytes, err := os.ReadFile(filepath.Join(sysfsDir, name)); err == nil {
			if s, serr := strconv.Atoi(strings.TrimSpace(string(strideBytes))); serr == nil && s > 0 {
				geom.Stride = s
				strideRead = true
				break
			}
		}
	}
	if !strideRead {
		bytesPerPixel := geom.BitsPerPixel / 8
		if bytesPerPixel < 1 {
			bytesPerPixel = 4
		}
		geom.Stride = geom.Width * bytesPerPixel
	}

	return geom
}

// FramebufferSink returns a Sink that maps canvas to /dev/fb0 using auto-detected geometry.
func FramebufferSink(fbPath string) Sink {
	return FramebufferSinkWithGeometry(fbPath, DetectFramebufferGeometry(fbPath))
}

// FramebufferSinkWithGeometry writes canvas pixels to /dev/fb0, scaling and encoding as required.
func FramebufferSinkWithGeometry(fbPath string, geom FramebufferGeometry) Sink {
	var (
		convMu     sync.Mutex
		convBuf    []byte
		cachedFile *os.File
		cachedMmap []byte
		scaledImg  *image.RGBA
	)

	return func(img *image.RGBA) error {
		if strings.TrimSpace(fbPath) == "" {
			return fmt.Errorf("framebuffer path cannot be empty")
		}
		if img == nil {
			return fmt.Errorf("image cannot be nil")
		}

		convMu.Lock()
		defer convMu.Unlock()

		if cachedFile == nil {
			f, err := os.OpenFile(fbPath, os.O_RDWR, 0)
			if err != nil {
				return fmt.Errorf("failed to open framebuffer %s: %w", fbPath, err)
			}
			cachedFile = f

			totalBytes := geom.Stride * geom.Height
			info, sErr := cachedFile.Stat()
			if sErr == nil && (info.Mode()&os.ModeDevice != 0) && totalBytes > 0 {
				if m, mErr := syscall.Mmap(int(cachedFile.Fd()), 0, totalBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); mErr == nil {
					cachedMmap = m
				}
			}
		}

		canvasBounds := img.Bounds()
		canvasW := canvasBounds.Dx()
		canvasH := canvasBounds.Dy()

		var targetImg *image.RGBA
		if geom.Width == canvasW && geom.Height == canvasH {
			targetImg = img
		} else {
			if scaledImg == nil || scaledImg.Bounds().Dx() != geom.Width || scaledImg.Bounds().Dy() != geom.Height {
				scaledImg = image.NewRGBA(image.Rect(0, 0, geom.Width, geom.Height))
			}
			vp := computeFittedViewport(canvasW, canvasH, geom.Width, geom.Height)
			fillLetterboxMargins(scaledImg, vp)
			xdraw.BiLinear.Scale(scaledImg, vp, img, canvasBounds, xdraw.Over, nil)
			targetImg = scaledImg
		}

		targetW := geom.Width
		targetH := geom.Height

		totalBytes := geom.Stride * targetH
		if len(convBuf) < totalBytes {
			convBuf = make([]byte, totalBytes)
		}
		buf := convBuf[:totalBytes]

		switch geom.BitsPerPixel {
		case 16:
			// 4x4 Bayer matrix ordered dithering for smooth 16-bit RGB565 conversion
			bayer4 := [4][4]int{
				{0, 8, 2, 10},
				{12, 4, 14, 6},
				{3, 11, 1, 9},
				{15, 7, 13, 5},
			}
			for y := 0; y < targetH; y++ {
				rowOffset := y * geom.Stride
				srcRowOffset := y * targetImg.Stride
				bRow := bayer4[y&3]
				for x := 0; x < targetW; x++ {
					p := srcRowOffset + x*4
					d := bRow[x&3]

					// Red (5 bits, step = 8, dither range [-3, +4])
					rVal := int(targetImg.Pix[p+0]) + (d >> 1) - 3
					if rVal < 0 {
						rVal = 0
					} else if rVal > 255 {
						rVal = 255
					}

					// Green (6 bits, step = 4, dither range [-1, +2])
					gVal := int(targetImg.Pix[p+1]) + (d >> 2) - 1
					if gVal < 0 {
						gVal = 0
					} else if gVal > 255 {
						gVal = 255
					}

					// Blue (5 bits, step = 8, dither range [-3, +4])
					bVal := int(targetImg.Pix[p+2]) + (d >> 1) - 3
					if bVal < 0 {
						bVal = 0
					} else if bVal > 255 {
						bVal = 255
					}

					rgb565 := (uint16(rVal>>3) << 11) | (uint16(gVal>>2) << 5) | uint16(bVal>>3)
					destIdx := rowOffset + x*2
					buf[destIdx+0] = byte(rgb565 & 0xFF)
					buf[destIdx+1] = byte((rgb565 >> 8) & 0xFF)
				}
			}

		default:
			// Ultra-fast streaming 1D conversion if strides match width * 4
			if geom.Stride == targetW*4 && targetImg.Stride == targetW*4 {
				srcPix := targetImg.Pix
				for p := 0; p < totalBytes; p += 4 {
					buf[p+0] = srcPix[p+2] // B
					buf[p+1] = srcPix[p+1] // G
					buf[p+2] = srcPix[p+0] // R
					buf[p+3] = srcPix[p+3] // A
				}
			} else {
				for y := 0; y < targetH; y++ {
					rowOffset := y * geom.Stride
					srcRowOffset := y * targetImg.Stride
					for x := 0; x < targetW; x++ {
						p := srcRowOffset + x*4
						destIdx := rowOffset + x*4
						buf[destIdx+0] = targetImg.Pix[p+2] // B
						buf[destIdx+1] = targetImg.Pix[p+1] // G
						buf[destIdx+2] = targetImg.Pix[p+0] // R
						buf[destIdx+3] = targetImg.Pix[p+3] // A
					}
				}
			}
		}

		if cachedMmap != nil && len(cachedMmap) >= totalBytes {
			// Synchronize with hardware VBLANK on Linux framebuffer to eliminate shearing/tearing
			var crtc uint32 = 0
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, cachedFile.Fd(), 0x40044620, uintptr(unsafe.Pointer(&crtc)))
			copy(cachedMmap[:totalBytes], buf)
			return nil
		}

		if _, err := cachedFile.WriteAt(buf, 0); err != nil {
			_ = cachedFile.Close()
			cachedFile = nil
			cachedMmap = nil
			return fmt.Errorf("write framebuffer: %w", err)
		}
		return nil
	}
}
