package spooler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

const (
	maxAdImageBytes       = 5 * 1024 * 1024 // 5 MiB
	maxAdImageDimension   = 4096
	maxAdImagePixels      = 8_000_000
	maxAdSlides           = 20
	adImageRequestTimeout = 5 * time.Second
	adManifestPrepTimeout = 15 * time.Second
)

var canonicalAdImagePathRE = regexp.MustCompile(`^/api/ads/images/[0-9a-f]{32}\.(png|jpg|webp)$`)

// validateCanonicalAdImagePath validates that rawPath is an exact canonical
// /api/ads/images/{32-lowercase-hex}.{png|jpg|webp} path without traversal,
// encoding, query parameters, fragments, or absolute URL components.
func validateCanonicalAdImagePath(rawPath string) (string, error) {
	if rawPath == "" {
		return "", errors.New("empty advertisement image path")
	}
	if strings.ContainsAny(rawPath, "?#%\\") || strings.Contains(rawPath, "..") || strings.Contains(rawPath, "//") {
		return "", fmt.Errorf("unsafe advertisement image path: %q", rawPath)
	}
	if !canonicalAdImagePathRE.MatchString(rawPath) {
		return "", fmt.Errorf("non-canonical advertisement image path: %q", rawPath)
	}
	return rawPath, nil
}

// resolveAdImageURL resolves a canonical relative advertisement image path against
// the configured CloudURL origin (wss -> https, ws -> http for loopback only).
func resolveAdImageURL(cloudURL, rawImagePath string) (string, error) {
	cleanPath, err := validateCanonicalAdImagePath(rawImagePath)
	if err != nil {
		return "", err
	}
	trimmedCloud := strings.TrimSpace(cloudURL)
	if trimmedCloud == "" {
		return "", errors.New("empty cloud URL")
	}
	parsed, err := url.Parse(trimmedCloud)
	if err != nil || parsed.Host == "" {
		return "", fmt.Errorf("invalid cloud URL: %q", cloudURL)
	}

	var targetScheme string
	switch strings.ToLower(parsed.Scheme) {
	case "wss", "https":
		targetScheme = "https"
	case "ws", "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("insecure cloud URL scheme %q is permitted only for loopback hosts", parsed.Scheme)
		}
		targetScheme = "http"
	default:
		return "", fmt.Errorf("unsupported cloud URL scheme: %q", parsed.Scheme)
	}

	resolved := url.URL{
		Scheme: targetScheme,
		Host:   parsed.Host,
		Path:   cleanPath,
	}
	return resolved.String(), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newPublicAdHTTPClient(base *http.Client) *http.Client {
	var transport http.RoundTripper
	if base != nil {
		transport = base.Transport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   adImageRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are not permitted for advertisement images")
		},
	}
}

// downloadAndPrepareAdImage fetches, validates, decodes, and cover-crops a single
// advertisement image into an immutable 1220x930 RGBA buffer.
func downloadAndPrepareAdImage(ctx context.Context, client *http.Client, targetURL string) (*image.RGBA, error) {
	reqCtx, cancel := context.WithTimeout(ctx, adImageRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build ad image request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch ad image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected ad image status %d", resp.StatusCode)
	}
	if resp.ContentLength > maxAdImageBytes {
		return nil, fmt.Errorf("ad image content-length %d exceeds limit %d", resp.ContentLength, maxAdImageBytes)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAdImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read ad image body: %w", err)
	}
	if len(data) > maxAdImageBytes {
		return nil, fmt.Errorf("ad image size exceeds %d bytes", maxAdImageBytes)
	}

	return decodeAndCoverCropAdImage(data)
}

func decodeAndCoverCropAdImage(data []byte) (*image.RGBA, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode ad image config: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("invalid ad image dimensions %dx%d", cfg.Width, cfg.Height)
	}
	if cfg.Width > maxAdImageDimension || cfg.Height > maxAdImageDimension {
		return nil, fmt.Errorf("ad image dimensions %dx%d exceed max %d", cfg.Width, cfg.Height, maxAdImageDimension)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxAdImagePixels {
		return nil, fmt.Errorf("ad image pixel count %d exceeds max %d", int64(cfg.Width)*int64(cfg.Height), maxAdImagePixels)
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode ad image: %w", err)
	}

	return coverCropAdImage(src, ui_ipc.AdCardWidth, ui_ipc.AdCardHeight), nil
}

// coverCropAdImage proportionally scales and center-crops src to fill dstW x dstH
// without aspect-ratio distortion.
func coverCropAdImage(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	srcW := sb.Dx()
	srcH := sb.Dy()

	cropRect := sb
	if srcW*dstH > dstW*srcH {
		// Source is wider than destination aspect ratio: crop horizontally.
		cropW := int(math.Round(float64(srcH) * float64(dstW) / float64(dstH)))
		if cropW < 1 {
			cropW = 1
		}
		if cropW > srcW {
			cropW = srcW
		}
		x0 := sb.Min.X + (srcW-cropW)/2
		cropRect = image.Rect(x0, sb.Min.Y, x0+cropW, sb.Max.Y)
	} else if srcW*dstH < dstW*srcH {
		// Source is taller than destination aspect ratio: crop vertically.
		cropH := int(math.Round(float64(srcW) * float64(dstH) / float64(dstW)))
		if cropH < 1 {
			cropH = 1
		}
		if cropH > srcH {
			cropH = srcH
		}
		y0 := sb.Min.Y + (srcH-cropH)/2
		cropRect = image.Rect(sb.Min.X, y0, sb.Max.X, y0+cropH)
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), src, cropRect, xdraw.Src, nil)
	return dst
}

// handleSyncAds enqueues the latest advertisement manifest for asynchronous
// preparation without blocking the WebSocket reader or holding renderMu.
func (c *Client) handleSyncAds(ads []contracts.AdItem) {
	cloned := make([]contracts.AdItem, len(ads))
	copy(cloned, ads)

	c.adPrepMu.Lock()
	c.adPrepGen++
	c.adPrepPending = cloned
	c.adPrepHasPending = true
	if c.adPrepCancel != nil {
		c.adPrepCancel()
	}
	c.adPrepMu.Unlock()

	select {
	case c.adPrepWake <- struct{}{}:
	default:
	}
}

func (c *Client) adPrepWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.adPrepWake:
		}

		for {
			if ctx.Err() != nil {
				return
			}

			c.adPrepMu.Lock()
			if !c.adPrepHasPending {
				c.adPrepMu.Unlock()
				break
			}
			manifest := c.adPrepPending
			gen := c.adPrepGen
			c.adPrepPending = nil
			c.adPrepHasPending = false
			prepTimeout := adManifestPrepTimeout
			if c.adManifestTimeout > 0 {
				prepTimeout = c.adManifestTimeout
			}
			prepCtx, prepCancel := context.WithTimeout(ctx, prepTimeout)
			c.adPrepCancel = prepCancel
			c.adPrepMu.Unlock()

			slides := c.prepareManifestSlides(prepCtx, manifest)
			prepErr := prepCtx.Err()
			prepCancel()
			if ctx.Err() != nil {
				c.adPrepMu.Lock()
				c.adPrepCancel = nil
				c.adPrepMu.Unlock()
				return
			}
			// If canceled by anything other than deadline expiry (e.g., supersession),
			// skip publication; current-manifest deadline expiry still publishes any
			// completed slides (or default gradients if none succeeded).
			if prepErr != nil && !errors.Is(prepErr, context.DeadlineExceeded) {
				c.adPrepMu.Lock()
				c.adPrepCancel = nil
				c.adPrepMu.Unlock()
				continue
			}

			// Complete target-resolution scaling outside the publication boundary.
			prepared := ui_ipc.PreparePreparedAds(slides)

			if c.onBeforeAdPublish != nil {
				c.onBeforeAdPublish()
			}

			c.renderMu.Lock()
			c.adPrepMu.Lock()
			c.adPrepCancel = nil
			superseded := (gen != c.adPrepGen) || c.adPrepHasPending
			var publishedGen uint64
			if !superseded && ctx.Err() == nil {
				c.currentModeMu.Lock()
				ui_ipc.PublishPreparedAds(prepared)
				c.adSlideIndex = 0
				c.adSlideGen++
				publishedGen = c.adSlideGen
				c.currentModeMu.Unlock()
			}
			c.adPrepMu.Unlock()
			c.renderMu.Unlock()

			if superseded || ctx.Err() != nil {
				continue
			}

			c.onAdSlidesUpdated(ctx, publishedGen)
		}
	}
}

func (c *Client) prepareManifestSlides(ctx context.Context, manifest []contracts.AdItem) []*image.RGBA {
	if len(manifest) == 0 {
		return nil
	}
	httpClient := newPublicAdHTTPClient(c.cfg.HTTPClient)
	var prepared []*image.RGBA

	for _, ad := range manifest {
		if ctx.Err() != nil {
			break
		}
		if !ad.IsActive {
			continue
		}
		targetURL, err := resolveAdImageURL(c.cfg.CloudURL, ad.KioskImageURL)
		if err != nil {
			log.Printf("[SPOOLER] Skipping advertisement %q: %v", ad.ID, err)
			continue
		}
		img, err := downloadAndPrepareAdImage(ctx, httpClient, targetURL)
		if err != nil {
			log.Printf("[SPOOLER] Skipping advertisement %q image load: %v", ad.ID, err)
			continue
		}
		prepared = append(prepared, img)
		if len(prepared) >= maxAdSlides {
			break
		}
	}
	return prepared
}

func (c *Client) onAdSlidesUpdated(ctx context.Context, expectedAdGen uint64) {
	_ = c.renderIdleAdFrame(ctx, ui_ipc.ScreenState{
		Mode:           ui_ipc.ModeIdle,
		QRContent:      c.cfg.IdleQRContent,
		Message:        "Ready to print",
		AdSlideIndex:   0,
		TransitionFrom: -1,
		TransitionProg: 1.0,
	}, expectedAdGen)
}
