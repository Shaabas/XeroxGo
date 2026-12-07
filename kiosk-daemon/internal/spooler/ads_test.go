package spooler

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xeroxgo/kiosk-daemon/internal/input"
	"xeroxgo/kiosk-daemon/internal/printer"
	"xeroxgo/kiosk-daemon/internal/ui_ipc"
	"xeroxgo/pkg/contracts"
)

const (
	testAdHash1 = "0123456789abcdef0123456789abcdef"
	testAdHash2 = "fedcba9876543210fedcba9876543210"
)

func encodeSolidPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeSolidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func buildMinimalSyntheticPNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{137, 80, 78, 71, 13, 10, 26, 10}) // PNG signature
	var ihdr bytes.Buffer
	_ = binary.Write(&ihdr, binary.BigEndian, w)
	_ = binary.Write(&ihdr, binary.BigEndian, h)
	ihdr.Write([]byte{8, 2, 0, 0, 0}) // 8-bit RGB
	_ = binary.Write(&buf, binary.BigEndian, uint32(13))
	buf.WriteString("IHDR")
	buf.Write(ihdr.Bytes())
	_ = binary.Write(&buf, binary.BigEndian, uint32(0)) // dummy CRC (not checked by png.DecodeConfig)
	return buf.Bytes()
}

func TestD23b_ResolveAdImageURL_AndUnsafeRejection(t *testing.T) {
	p1 := "/api/ads/images/" + testAdHash1 + ".png"
	p2 := "/api/ads/images/" + testAdHash2 + ".webp"

	got, err := resolveAdImageURL("wss://cloud.xeroxgo.test/ws", p1)
	if err != nil {
		t.Fatalf("wss resolution failed: %v", err)
	}
	if got != "https://cloud.xeroxgo.test"+p1 {
		t.Fatalf("unexpected wss resolved URL: %s", got)
	}

	gotLoop, err := resolveAdImageURL("ws://127.0.0.1:8080/ws", p2)
	if err != nil {
		t.Fatalf("loopback ws resolution failed: %v", err)
	}
	if gotLoop != "http://127.0.0.1:8080"+p2 {
		t.Fatalf("unexpected loopback resolved URL: %s", gotLoop)
	}

	if _, err := resolveAdImageURL("ws://remote.example.com:8080/ws", p1); err == nil {
		t.Fatalf("expected non-loopback ws:// cloud URL to be rejected")
	}

	unsafePaths := []string{
		"",
		"https://evil.test" + p1,
		"//" + "evil.test" + p1,
		"/api/ads/images/../secret.png",
		"/api/ads/images/" + testAdHash1 + ".png?x=1",
		"/api/ads/images/" + testAdHash1 + ".png#frag",
		"/api/ads/images/%30123456789abcdef0123456789abcdef.png",
		"/api/ads/images/" + testAdHash1 + ".gif",
		"/api/ads/images/short.png",
	}
	for _, bad := range unsafePaths {
		if _, err := resolveAdImageURL("wss://cloud.xeroxgo.test/ws", bad); err == nil {
			t.Fatalf("expected unsafe path %q to be rejected", bad)
		}
	}
}

func TestD23b_AdImageValidation_RedirectsSecretsAndLimits(t *testing.T) {
	p1 := "/api/ads/images/" + testAdHash1 + ".png"

	var sawAuthHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Kiosk-Secret") != "" {
			sawAuthHeader.Store(true)
		}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, p1, http.StatusFound)
		case "/fail":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/oversized":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bytes.Repeat([]byte("A"), maxAdImageBytes+10))
		case "/bad-dims":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(buildMinimalSyntheticPNGHeader(5000, 100))
		case "/too-many-pixels":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(buildMinimalSyntheticPNGHeader(3000, 3000)) // 9M > 8M
		case "/malformed":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("not an image"))
		case p1:
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(encodeSolidPNG(t, 200, 150, color.RGBA{R: 10, G: 120, B: 220, A: 255}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	httpClient := newPublicAdHTTPClient(nil)
	ctx := context.Background()

	// Valid public fetch must not carry auth headers.
	img, err := downloadAndPrepareAdImage(ctx, httpClient, srv.URL+p1)
	if err != nil {
		t.Fatalf("expected valid PNG to succeed: %v", err)
	}
	if img.Bounds().Dx() != ui_ipc.AdCardWidth || img.Bounds().Dy() != ui_ipc.AdCardHeight {
		t.Fatalf("unexpected prepared dimensions: %v", img.Bounds())
	}
	if sawAuthHeader.Load() {
		t.Fatalf("public ad image request must not include Authorization or X-Kiosk-Secret")
	}

	for _, ep := range []string{"/redirect", "/fail", "/oversized", "/bad-dims", "/too-many-pixels", "/malformed"} {
		if _, err := downloadAndPrepareAdImage(ctx, httpClient, srv.URL+ep); err == nil {
			t.Fatalf("expected %s to fail validation", ep)
		}
	}
}

func TestD23b_CoverCropWithoutDistortion(t *testing.T) {
	// Wide 2440x930 image: center 1220x930 is green, left/right wings are red.
	wide := image.NewRGBA(image.Rect(0, 0, 2440, 930))
	for y := 0; y < 930; y++ {
		for x := 0; x < 2440; x++ {
			if x >= 610 && x < 1830 {
				wide.SetRGBA(x, y, color.RGBA{R: 0, G: 200, B: 0, A: 255})
			} else {
				wide.SetRGBA(x, y, color.RGBA{R: 220, G: 0, B: 0, A: 255})
			}
		}
	}
	croppedWide := coverCropAdImage(wide, ui_ipc.AdCardWidth, ui_ipc.AdCardHeight)
	if croppedWide.Bounds().Dx() != ui_ipc.AdCardWidth || croppedWide.Bounds().Dy() != ui_ipc.AdCardHeight {
		t.Fatalf("unexpected wide crop bounds: %v", croppedWide.Bounds())
	}
	edgePix := croppedWide.RGBAAt(10, 465)
	if edgePix.G < 180 || edgePix.R > 20 {
		t.Fatalf("expected center green region preserved without red wings, got %+v", edgePix)
	}

	// Tall 1220x1860 image: center 1220x930 is blue, top/bottom bands are red.
	tall := image.NewRGBA(image.Rect(0, 0, 1220, 1860))
	for y := 0; y < 1860; y++ {
		for x := 0; x < 1220; x++ {
			if y >= 465 && y < 1395 {
				tall.SetRGBA(x, y, color.RGBA{R: 0, G: 0, B: 220, A: 255})
			} else {
				tall.SetRGBA(x, y, color.RGBA{R: 220, G: 0, B: 0, A: 255})
			}
		}
	}
	croppedTall := coverCropAdImage(tall, ui_ipc.AdCardWidth, ui_ipc.AdCardHeight)
	if croppedTall.Bounds().Dx() != ui_ipc.AdCardWidth || croppedTall.Bounds().Dy() != ui_ipc.AdCardHeight {
		t.Fatalf("unexpected tall crop bounds: %v", croppedTall.Bounds())
	}
	topPix := croppedTall.RGBAAt(610, 10)
	if topPix.B < 180 || topPix.R > 20 {
		t.Fatalf("expected center blue region preserved without red bands, got %+v", topPix)
	}
}

func TestD23b_KioskAdWorker_NonBlockingLatestWinsAndEmptyReset(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	pSlow := "/api/ads/images/" + testAdHash1 + ".png"
	pFast := "/api/ads/images/" + testAdHash2 + ".jpg"
	slowPNG := encodeSolidPNG(t, 400, 300, color.RGBA{R: 200, G: 20, B: 20, A: 255})
	fastJPG := encodeSolidJPEG(t, 400, 300, color.RGBA{R: 20, G: 40, B: 220, A: 255})

	slowStarted := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})
	var sawSecretHeader atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/ads/images/") && r.Header.Get("Authorization") != "" {
			sawSecretHeader.Store(true)
		}
		switch r.URL.Path {
		case pSlow:
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(slowPNG)
		case pFast:
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fastJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer close(releaseSlow)

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_worker.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	client, err := NewClient(ClientConfig{
		CloudURL:             wsURL,
		KioskID:              "kiosk-ads",
		KioskSecret:          "super-secret-token",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- client.Run(runCtx)
	}()

	// Enqueue slow manifest #1: handleSyncAds must return immediately without blocking.
	start := time.Now()
	client.handleSyncAds([]contracts.AdItem{
		{ID: "slow-1", KioskImageURL: pSlow, MobileImageURL: pFast, IsActive: true},
	})
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("handleSyncAds blocked for %v; expected immediate return", elapsed)
	}

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for slow ad download to start")
	}

	// Supersede with manifest #2 (uses KioskImageURL pFast, ignoring MobileImageURL pSlow).
	client.handleSyncAds([]contracts.AdItem{
		{ID: "fast-2", KioskImageURL: pFast, MobileImageURL: pSlow, IsActive: true},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ui_ipc.GetAdSlideCount() == 1 {
			img := ui_ipc.GetAdSlideImage(0)
			if img != nil && img.RGBAAt(610, 465).B > 150 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ui_ipc.GetAdSlideCount() != 1 {
		t.Fatalf("expected 1 prepared slide from superseding manifest, got %d", ui_ipc.GetAdSlideCount())
	}
	if pix := ui_ipc.GetAdSlideImage(0).RGBAAt(610, 465); pix.B <= 150 {
		t.Fatalf("expected blue JPEG from KioskImageURL, got %+v", pix)
	}
	if sawSecretHeader.Load() {
		t.Fatalf("advertisement request leaked Authorization header")
	}

	// Empty manifest resets custom advertisements back to the 3 default gradient cards.
	client.handleSyncAds(nil)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ui_ipc.GetAdSlideCount() == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ui_ipc.GetAdSlideCount() != 3 {
		t.Fatalf("expected empty manifest to restore 3 default gradient cards, got %d", ui_ipc.GetAdSlideCount())
	}

	runCancel()
	<-runDone
}

func TestD23b_AdUpdateDoesNotOverwriteNonIdleOrFaultScreens(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_barrier.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	var renderedMu sync.Mutex
	var renderedModes []ui_ipc.ScreenMode

	client, err := NewClient(ClientConfig{
		CloudURL:             "ws://127.0.0.1:1/ws",
		KioskID:              "kiosk-barrier",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.cfg.ScreenSink = nil // prevent ScreenSink writes, inspect renderHistory instead
	_ = client.renderScreen(ui_ipc.ScreenState{Mode: ui_ipc.ModePrinting, Message: "Printing"})

	checkNoIdleRender := func(label string) {
		t.Helper()
		client.renderHistoryMu.Lock()
		before := len(client.renderHistory)
		client.renderHistoryMu.Unlock()

		client.currentModeMu.Lock()
		gen := client.adSlideGen
		client.currentModeMu.Unlock()
		client.onAdSlidesUpdated(context.Background(), gen)

		client.renderHistoryMu.Lock()
		after := len(client.renderHistory)
		if after > before {
			for _, s := range client.renderHistory[before:] {
				renderedMu.Lock()
				renderedModes = append(renderedModes, s.Mode)
				renderedMu.Unlock()
				if s.Mode == ui_ipc.ModeIdle {
					client.renderHistoryMu.Unlock()
					t.Fatalf("%s: ad update must not render ModeIdle", label)
				}
			}
		}
		client.renderHistoryMu.Unlock()
	}

	// 1. Printing mode
	checkNoIdleRender("printing_mode")

	// 2. PIN / payment mode
	client.currentModeMu.Lock()
	client.currentMode = ui_ipc.ModePINEntry
	client.currentModeMu.Unlock()
	checkNoIdleRender("pin_mode")

	// 3. Idle mode WITH active job
	client.currentModeMu.Lock()
	client.currentMode = ui_ipc.ModeIdle
	client.currentModeMu.Unlock()
	client.activeMu.Lock()
	client.activeJobs["job-active"] = true
	client.activeMu.Unlock()
	checkNoIdleRender("active_job")
	client.activeMu.Lock()
	delete(client.activeJobs, "job-active")
	client.activeMu.Unlock()

	// 4. Idle mode WITH hardware fault
	client.faultMu.Lock()
	client.hardwareFault = true
	client.faultReason = "paper jam"
	client.faultMu.Unlock()
	checkNoIdleRender("hardware_fault")

	_ = fmt.Sprintf("checked %d modes", len(renderedModes))
}

func TestD23b_KioskAdWorker_UpdateBetweenPreparationAndPublication(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	p1 := "/api/ads/images/" + testAdHash1 + ".png"
	p2 := "/api/ads/images/" + testAdHash2 + ".jpg"
	png1 := encodeSolidPNG(t, 400, 300, color.RGBA{R: 220, G: 20, B: 20, A: 255})
	jpg2 := encodeSolidJPEG(t, 400, 300, color.RGBA{R: 20, G: 200, B: 40, A: 255})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case p1:
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png1)
		case p2:
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpg2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_race_pub.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	client, err := NewClient(ClientConfig{
		CloudURL:             wsURL,
		KioskID:              "kiosk-pub-race",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	var injected atomic.Bool
	hookDone := make(chan struct{})
	client.onBeforeAdPublish = func() {
		if injected.CompareAndSwap(false, true) {
			client.handleSyncAds([]contracts.AdItem{
				{ID: "ad-2", KioskImageURL: p2, IsActive: true},
			})
			close(hookDone)
		}
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- client.Run(runCtx)
	}()

	client.handleSyncAds([]contracts.AdItem{
		{ID: "ad-1", KioskImageURL: p1, IsActive: true},
	})

	select {
	case <-hookDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for onBeforeAdPublish hook")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ui_ipc.GetAdSlideCount() == 1 {
			img := ui_ipc.GetAdSlideImage(0)
			if img != nil && img.RGBAAt(610, 465).G > 150 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	img := ui_ipc.GetAdSlideImage(0)
	if ui_ipc.GetAdSlideCount() != 1 || img == nil || img.RGBAAt(610, 465).G <= 150 {
		t.Fatalf("expected green slide from ad-2 to win over superseded ad-1")
	}

	runCancel()
	<-runDone
}

func TestD23b_ConcurrentAdRefreshAndCarousel_NeverOverwritesActiveModes(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_concurrent_guard.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:             "ws://127.0.0.1:1/ws",
		KioskID:              "kiosk-conc-guard",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Put screen into active PIN mode and race concurrent ad refreshes & carousel frames
	// against mode transitions (PIN -> Payment -> Printing -> Error).
	protectedModes := []ui_ipc.ScreenMode{
		ui_ipc.ModePINEntry,
		ui_ipc.ModePaymentPending,
		ui_ipc.ModePrinting,
		ui_ipc.ModeError,
	}

	var wg sync.WaitGroup
	stopCh := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			m := protectedModes[i%len(protectedModes)]
			_ = client.renderScreen(ui_ipc.ScreenState{Mode: m, Message: "Protected"})
			i++
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			client.currentModeMu.Lock()
			gen := client.adSlideGen
			client.currentModeMu.Unlock()

			client.onAdSlidesUpdated(context.Background(), gen)
			_ = client.renderIdleAdFrame(context.Background(), ui_ipc.ScreenState{
				Mode:           ui_ipc.ModeIdle,
				QRContent:      client.cfg.IdleQRContent,
				Message:        "Ready to print",
				AdSlideIndex:   0,
				TransitionFrom: 1,
				TransitionProg: 0.5,
			}, gen)
			_ = client.renderIdleAdFrame(context.Background(), ui_ipc.ScreenState{
				Mode:           ui_ipc.ModeIdle,
				QRContent:      client.cfg.IdleQRContent,
				Message:        "Ready to print",
				AdSlideIndex:   0,
				TransitionFrom: -1,
				TransitionProg: 1.0,
			}, gen)
		}
		close(stopCh)
	}()

	wg.Wait()

	client.renderHistoryMu.Lock()
	defer client.renderHistoryMu.Unlock()
	for _, s := range client.renderHistory {
		if s.Mode == ui_ipc.ModeIdle {
			t.Fatalf("guarded ad refresh/carousel rendered ModeIdle over active protected modes")
		}
	}
}

func TestD23b_PINControllerAndAdRender_NoDeadlockAndPINRetainsOwnership(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_pin_race.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	simInput := input.NewSimulatedSource(64)
	defer simInput.Close()

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for {
				if _, _, err := c.Read(r.Context()); err != nil {
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http") + "/ws"

	client, err := NewClient(ClientConfig{
		CloudURL:             wsURL,
		KioskID:              "kiosk-pin-ad-race",
		KioskSecret:          "secret",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		InputSource:          simInput,
		InactivityTimeout:    10 * time.Second,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	runCtx, runCancel := context.WithTimeout(context.Background(), 4*time.Second)
	runDone := make(chan error, 1)
	go func() {
		runDone <- client.Run(runCtx)
	}()
	defer func() {
		runCancel()
		<-runDone
	}()

	// Wait for initial healthy startup readiness and PIN controller availability propagation.
	readyForPIN := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ready, _, _ := client.isServiceReadyForIdle(runCtx)
		pinCtrl := client.PINController()
		if ready && pinCtrl != nil && !pinCtrl.IsBlocked() {
			readyForPIN = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !readyForPIN {
		t.Fatalf("timed out waiting for service readiness and PIN controller availability")
	}

	// Send keypad input to enter PIN transaction while concurrently driving ad refreshes.
	simInput.EmitDigits("1")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if client.PINController() != nil && client.PINController().HasActiveTransaction() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if client.PINController() == nil || !client.PINController().HasActiveTransaction() {
		t.Fatalf("expected PIN controller to enter active transaction")
	}

	client.renderHistoryMu.Lock()
	historyStart := len(client.renderHistory)
	client.renderHistoryMu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		simInput.EmitDigits("23")
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			client.currentModeMu.Lock()
			gen := client.adSlideGen
			client.currentModeMu.Unlock()
			client.onAdSlidesUpdated(runCtx, gen)
		}
	}()

	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("deadlock detected racing PIN input against ad rendering")
	}

	if !client.PINController().HasActiveTransaction() {
		t.Fatalf("expected PIN controller to retain active transaction")
	}
	client.currentModeMu.Lock()
	mode := client.currentMode
	client.currentModeMu.Unlock()
	if mode != ui_ipc.ModePINEntry {
		t.Fatalf("expected screen mode to remain ModePINEntry, got %s", mode)
	}

	client.renderHistoryMu.Lock()
	for _, s := range client.renderHistory[historyStart:] {
		if s.Mode == ui_ipc.ModeIdle {
			client.renderHistoryMu.Unlock()
			t.Fatalf("ad refresh rendered ModeIdle while PIN transaction was active")
		}
	}
	client.renderHistoryMu.Unlock()
}

func TestD23b_AdPublicationDuringCarouselTransition_DropsOlderFrames(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_carousel_gen.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	client, err := NewClient(ClientConfig{
		CloudURL:             "ws://127.0.0.1:1/ws",
		KioskID:              "kiosk-carousel-gen",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	client.currentModeMu.Lock()
	client.currentMode = ui_ipc.ModeIdle
	oldGen := client.adSlideGen
	client.currentModeMu.Unlock()

	// Publish a newer slide generation while a carousel transition from oldGen is in flight.
	newSlide := image.NewRGBA(image.Rect(0, 0, ui_ipc.AdCardWidth, ui_ipc.AdCardHeight))
	prepared := ui_ipc.PreparePreparedAds([]*image.RGBA{newSlide})
	client.renderMu.Lock()
	client.currentModeMu.Lock()
	ui_ipc.PublishPreparedAds(prepared)
	client.adSlideIndex = 0
	client.adSlideGen++
	client.currentModeMu.Unlock()
	client.renderMu.Unlock()

	client.renderHistoryMu.Lock()
	before := len(client.renderHistory)
	client.renderHistoryMu.Unlock()

	// Both intermediate and final frames carrying oldGen must be dropped.
	_ = client.renderIdleAdFrame(context.Background(), ui_ipc.ScreenState{
		Mode:           ui_ipc.ModeIdle,
		QRContent:      client.cfg.IdleQRContent,
		Message:        "Ready to print",
		AdSlideIndex:   1,
		TransitionFrom: 0,
		TransitionProg: 0.5,
	}, oldGen)
	_ = client.renderIdleAdFrame(context.Background(), ui_ipc.ScreenState{
		Mode:           ui_ipc.ModeIdle,
		QRContent:      client.cfg.IdleQRContent,
		Message:        "Ready to print",
		AdSlideIndex:   1,
		TransitionFrom: -1,
		TransitionProg: 1.0,
	}, oldGen)

	client.renderHistoryMu.Lock()
	after := len(client.renderHistory)
	client.renderHistoryMu.Unlock()
	if after != before {
		t.Fatalf("expected older-generation carousel frames to be dropped, got %d new renders", after-before)
	}
}

func TestD23b_ManifestTimeout_PublishesPartialOrRestoresDefaultGradients(t *testing.T) {
	defer ui_ipc.ConfigurePreparedAds(nil)

	pGood := "/api/ads/images/" + testAdHash1 + ".png"
	pHang := "/api/ads/images/" + testAdHash2 + ".png"
	goodPNG := encodeSolidPNG(t, 400, 300, color.RGBA{R: 15, G: 180, B: 90, A: 255})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pGood:
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(goodPNG)
		case pHang:
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	st, err := openCalibratedTestStore(t, filepath.Join(tmpDir, "ads_timeout.db"))
	if err != nil {
		t.Fatalf("openCalibratedTestStore: %v", err)
	}
	defer st.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	client, err := NewClient(ClientConfig{
		CloudURL:             wsURL,
		KioskID:              "kiosk-timeout",
		StateStore:           st,
		CUPSQueue:            "DCPT310",
		DownloadDir:          tmpDir,
		IdleQRContent:        "https://example.com/qr",
		IdleCarouselInterval: 10 * time.Second,
		HealthPollInterval:   10 * time.Second,
		ScreenSink:           noopSink,
		MockHealth:           testHealthyMockHealth,
		CapabilityPolicy:     &printer.PrinterCapabilityPolicy{AllowColor: true, AllowDuplex: true, RequireA4: true, AllowMultiCopy: true},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.adManifestTimeout = 150 * time.Millisecond

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- client.Run(runCtx)
	}()

	// 1. Publish 1 valid custom slide.
	client.handleSyncAds([]contracts.AdItem{
		{ID: "ad-good", KioskImageURL: pGood, IsActive: true},
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ui_ipc.GetAdSlideCount() == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ui_ipc.GetAdSlideCount() != 1 {
		t.Fatalf("expected 1 custom slide before timeout test, got %d", ui_ipc.GetAdSlideCount())
	}

	// 2. Replace with a manifest whose image request times out: must restore 3 default gradient cards.
	client.handleSyncAds([]contracts.AdItem{
		{ID: "ad-hang", KioskImageURL: pHang, IsActive: true},
	})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ui_ipc.GetAdSlideCount() == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ui_ipc.GetAdSlideCount() != 3 {
		t.Fatalf("expected timed-out manifest with 0 valid slides to restore 3 default gradients, got %d", ui_ipc.GetAdSlideCount())
	}

	runCancel()
	<-runDone
}
