package viewer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xeroxgo/kiosk-daemon/internal/audio"
	"xeroxgo/kiosk-daemon/internal/input"
)

func TestViewerServer_LifecycleAndEndpoints(t *testing.T) {
	tmpDir := t.TempDir()
	pngPath := filepath.Join(tmpDir, "screen.png")

	// Write mock PNG
	testPNGBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00}
	if err := os.WriteFile(pngPath, testPNGBytes, 0644); err != nil {
		t.Fatalf("failed to write test png: %v", err)
	}

	cfg := Config{
		Addr:        "127.0.0.1:0",
		PreviewPNG:  pngPath,
		SoundPlayer: audio.NewPlayer(true),
		KioskID:     "kiosk-test",
	}

	server, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go server.Start(ctx)

	baseURL := "http://" + server.Addr()

	// 1. Test GET / (HTML index)
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET / returned %d, want %d", resp.StatusCode, http.StatusOK)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "XeroxGo Kiosk Live Monitor") {
		t.Errorf("GET / missing expected title in HTML")
	}

	// 2. Test GET /screen.png
	respPNG, err := http.Get(baseURL + "/screen.png")
	if err != nil {
		t.Fatalf("GET /screen.png failed: %v", err)
	}
	defer respPNG.Body.Close()

	if respPNG.StatusCode != http.StatusOK {
		t.Errorf("GET /screen.png returned %d, want %d", respPNG.StatusCode, http.StatusOK)
	}
	if ct := respPNG.Header.Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %s, want image/png", ct)
	}
	if cc := respPNG.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %s, want no-store", cc)
	}
	pngData, _ := io.ReadAll(respPNG.Body)
	if len(pngData) != len(testPNGBytes) {
		t.Errorf("pngData len = %d, want %d", len(pngData), len(testPNGBytes))
	}

	// 3. Test GET /chime.wav
	respWAV, err := http.Get(baseURL + "/chime.wav")
	if err != nil {
		t.Fatalf("GET /chime.wav failed: %v", err)
	}
	defer respWAV.Body.Close()

	if respWAV.StatusCode != http.StatusOK {
		t.Errorf("GET /chime.wav returned %d, want %d", respWAV.StatusCode, http.StatusOK)
	}
	if ct := respWAV.Header.Get("Content-Type"); ct != "audio/wav" {
		t.Errorf("Content-Type = %s, want audio/wav", ct)
	}

	// 4. Test GET /status
	respStatus, err := http.Get(baseURL + "/status")
	if err != nil {
		t.Fatalf("GET /status failed: %v", err)
	}
	defer respStatus.Body.Close()

	var st map[string]interface{}
	if err := json.NewDecoder(respStatus.Body).Decode(&st); err != nil {
		t.Fatalf("failed to decode /status JSON: %v", err)
	}
	if st["kiosk_id"] != "kiosk-test" {
		t.Errorf("kiosk_id = %v, want kiosk-test", st["kiosk_id"])
	}
	if st["preview_ready"] != true {
		t.Errorf("preview_ready = %v, want true", st["preview_ready"])
	}

	// 4b. Test NotifyJobCompleted via /status
	server.NotifyJobCompleted("job-chime-999")
	respStatus2, err := http.Get(baseURL + "/status")
	if err != nil {
		t.Fatalf("GET /status after NotifyJobCompleted failed: %v", err)
	}
	defer respStatus2.Body.Close()
	var st2 map[string]interface{}
	if err := json.NewDecoder(respStatus2.Body).Decode(&st2); err != nil {
		t.Fatalf("failed to decode /status JSON: %v", err)
	}
	if st2["last_completed_job_id"] != "job-chime-999" {
		t.Errorf("last_completed_job_id = %v, want job-chime-999", st2["last_completed_job_id"])
	}
	if completedAt, ok := st2["last_completed_at"].(float64); !ok || completedAt <= 0 {
		t.Errorf("last_completed_at = %v, want positive timestamp", st2["last_completed_at"])
	}

	// 5. Test 404 for arbitrary path
	resp404, err := http.Get(baseURL + "/other_file.txt")
	if err != nil {
		t.Fatalf("GET /other_file.txt failed: %v", err)
	}
	defer resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for arbitrary path, got %d", resp404.StatusCode)
	}
}

func TestViewerServer_MissingPreviewFileFallback(t *testing.T) {
	tmpDir := t.TempDir()
	nonExistentPath := filepath.Join(tmpDir, "missing.png")

	server, err := NewServer(Config{
		Addr:       "127.0.0.1:0",
		PreviewPNG: nonExistentPath,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.Start(ctx)

	baseURL := "http://" + server.Addr()

	resp, err := http.Get(baseURL + "/screen.png")
	if err != nil {
		t.Fatalf("GET /screen.png failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /screen.png with missing file returned %d, want 200 transparent fallback", resp.StatusCode)
	}
	if statusHeader := resp.Header.Get("X-XeroxGo-Status"); statusHeader != "waiting_for_frame" {
		t.Errorf("X-XeroxGo-Status = %s, want waiting_for_frame", statusHeader)
	}
}

func TestViewerServer_TrustedCIDRAndSpoofedForwardedHeaders(t *testing.T) {
	tmpDir := t.TempDir()
	pngPath := filepath.Join(tmpDir, "screen.png")

	// 1. Invalid CIDR must fail closed
	if _, err := NewServer(Config{
		Addr:        "127.0.0.1:0",
		PreviewPNG:  pngPath,
		TrustedCIDR: "not-a-cidr",
	}); err == nil {
		t.Fatal("expected error for invalid TrustedCIDR, got nil")
	}

	// 2. Empty TrustedCIDR permits loopback only, ignoring X-Forwarded-For
	sLoop, err := NewServer(Config{
		Addr:       "127.0.0.1:0",
		PreviewPNG: pngPath,
	})
	if err != nil {
		t.Fatalf("NewServer loopback failed: %v", err)
	}
	defer sLoop.Close()

	reqRemote := httptest.NewRequest(http.MethodGet, "/status", nil)
	reqRemote.RemoteAddr = "10.108.99.50:51234"
	reqRemote.Host = "10.108.99.225:8081"
	reqRemote.Header.Set("X-Forwarded-For", "127.0.0.1")
	recRemote := httptest.NewRecorder()
	sLoop.httpServer.Handler.ServeHTTP(recRemote, reqRemote)
	if recRemote.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback when TrustedCIDR is empty, got %d", recRemote.Code)
	}

	reqLocal := httptest.NewRequest(http.MethodGet, "/status", nil)
	reqLocal.RemoteAddr = "127.0.0.1:51234"
	reqLocal.Host = "127.0.0.1:8081"
	recLocal := httptest.NewRecorder()
	sLoop.httpServer.Handler.ServeHTTP(recLocal, reqLocal)
	if recLocal.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback, got %d", recLocal.Code)
	}

	// 3. Explicit TrustedCIDR permits subnet + loopback, rejects outside subnet and DNS-rebinding Host
	sLAN, err := NewServer(Config{
		Addr:        "127.0.0.1:0",
		PreviewPNG:  pngPath,
		TrustedCIDR: "10.108.99.0/24",
	})
	if err != nil {
		t.Fatalf("NewServer LAN failed: %v", err)
	}
	defer sLAN.Close()

	for _, tc := range []struct {
		remote string
		host   string
		path   string
		want   int
	}{
		{"127.0.0.1:40000", "127.0.0.1:8081", "/status", http.StatusOK},
		{"[::1]:40000", "localhost:8081", "/status", http.StatusOK},
		{"10.108.99.42:40000", "10.108.99.225:8081", "/status", http.StatusOK},
		{"10.108.99.42:40000", "rebind.evil.example:8081", "/", http.StatusForbidden},
		{"10.108.99.42:40000", "rebind.evil.example:8081", "/status", http.StatusForbidden},
		{"10.108.99.42:40000", "rebind.evil.example:8081", "/screen.png", http.StatusForbidden},
		{"10.108.100.42:40000", "10.108.99.225:8081", "/status", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.RemoteAddr = tc.remote
		req.Host = tc.host
		rec := httptest.NewRecorder()
		sLAN.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("remote %s host %s path %s: got %d, want %d", tc.remote, tc.host, tc.path, rec.Code, tc.want)
		}
	}
}

func TestViewerServer_BrowserInputValidationOrderingAndQueueFull(t *testing.T) {
	tmpDir := t.TempDir()
	pngPath := filepath.Join(tmpDir, "screen.png")

	// 1. Disabled when InputSink is nil
	sDisabled, err := NewServer(Config{
		Addr:       "127.0.0.1:0",
		PreviewPNG: pngPath,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer sDisabled.Close()

	reqDis := httptest.NewRequest(http.MethodPost, "/input", strings.NewReader(`{"key":"1"}`))
	reqDis.RemoteAddr = "127.0.0.1:50000"
	reqDis.Host = "127.0.0.1:8081"
	reqDis.Header.Set("Origin", "http://127.0.0.1:8081")
	reqDis.Header.Set("Content-Type", "application/json")
	recDis := httptest.NewRecorder()
	sDisabled.httpServer.Handler.ServeHTTP(recDis, reqDis)
	if recDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when browser input is disabled, got %d", recDis.Code)
	}

	// 2. Enabled with SimulatedSource
	sink := input.NewSimulatedSource(16)
	defer sink.Close()
	sEnabled, err := NewServer(Config{
		Addr:        "127.0.0.1:0",
		PreviewPNG:  pngPath,
		TrustedCIDR: "10.108.99.0/24",
		InputSink:   sink,
	})
	if err != nil {
		t.Fatalf("NewServer enabled failed: %v", err)
	}
	defer sEnabled.Close()

	postInput := func(remote, host, origin, secSite, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/input", strings.NewReader(body))
		req.RemoteAddr = remote
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if secSite != "" {
			req.Header.Set("Sec-Fetch-Site", secSite)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		sEnabled.httpServer.Handler.ServeHTTP(rec, req)
		return rec
	}

	// Same-origin / DNS-rebinding / Content-Type / body-limit / CORS rejections
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "", "", "application/json", `{"key":"1"}`); r.Code != http.StatusForbidden {
		t.Errorf("missing Origin: got %d, want 403", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "https://10.108.99.225:8081", "", "application/json", `{"key":"1"}`); r.Code != http.StatusForbidden {
		t.Errorf("https Origin: got %d, want 403", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://evil.example", "", "application/json", `{"key":"1"}`); r.Code != http.StatusForbidden {
		t.Errorf("cross-origin: got %d, want 403", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "rebind.evil.example:8081", "http://rebind.evil.example:8081", "", "application/json", `{"key":"1"}`); r.Code != http.StatusForbidden {
		t.Errorf("DNS rebinding host: got %d, want 403", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "cross-site", "application/json", `{"key":"1"}`); r.Code != http.StatusForbidden {
		t.Errorf("Sec-Fetch-Site cross-site: got %d, want 403", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "text/plain", `{"key":"1"}`); r.Code != http.StatusUnsupportedMediaType {
		t.Errorf("non-JSON Content-Type: got %d, want 415", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "", `{"key":"1"}`); r.Code != http.StatusUnsupportedMediaType {
		t.Errorf("missing Content-Type: got %d, want 415", r.Code)
	}
	oversized := `{"key":"` + strings.Repeat("1", 300) + `"}`
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "application/json", oversized); r.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: got %d, want 413", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "application/json", `{"key":"a"}`); r.Code != http.StatusBadRequest {
		t.Errorf("unsupported key: got %d, want 400", r.Code)
	}
	if r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "application/json", `{"key":"1","extra":1}`); r.Code != http.StatusBadRequest {
		t.Errorf("unknown field JSON: got %d, want 400", r.Code)
	}

	// Valid sequence preserves FIFO ordering and sets no CORS headers
	seq := []string{"4", "2", "Backspace", "9", "Enter", "c", "Escape"}
	for _, k := range seq {
		r := postInput("10.108.99.10:5000", "10.108.99.225:8081", "http://10.108.99.225:8081", "same-origin", "application/json; charset=utf-8", `{"key":"`+k+`"}`)
		if r.Code != http.StatusAccepted {
			t.Fatalf("key %q: got %d (%s), want 202", k, r.Code, r.Body.String())
		}
		if r.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("unexpected CORS header on /input response")
		}
	}

	want := []struct {
		typ   input.ActionType
		digit rune
	}{
		{input.ActionDigit, '4'},
		{input.ActionDigit, '2'},
		{input.ActionBackspace, 0},
		{input.ActionDigit, '9'},
		{input.ActionSubmit, 0},
		{input.ActionClear, 0},
		{input.ActionCancel, 0},
	}
	for i, w := range want {
		ev := <-sink.Events()
		if ev.Type != w.typ || ev.Digit != w.digit {
			t.Fatalf("event[%d] = (%v, %q), want (%v, %q)", i, ev.Type, ev.Digit, w.typ, w.digit)
		}
	}

	// 3. Full input queue returns 503 instead of dropping silently
	smallSink := input.NewSimulatedSource(1)
	defer smallSink.Close()
	sSmall, err := NewServer(Config{
		Addr:       "127.0.0.1:0",
		PreviewPNG: pngPath,
		InputSink:  smallSink,
	})
	if err != nil {
		t.Fatalf("NewServer small failed: %v", err)
	}
	defer sSmall.Close()

	sendSmall := func(k string) int {
		req := httptest.NewRequest(http.MethodPost, "/input", strings.NewReader(`{"key":"`+k+`"}`))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = "127.0.0.1:8081"
		req.Header.Set("Origin", "http://127.0.0.1:8081")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		sSmall.httpServer.Handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if code1 := sendSmall("1"); code1 != http.StatusAccepted {
		t.Fatalf("first event into capacity-1 queue: got %d, want 202", code1)
	}
	if code2 := sendSmall("2"); code2 != http.StatusServiceUnavailable {
		t.Fatalf("second event into full queue: got %d, want 503", code2)
	}

	// 4. Viewer HTML checks res.ok, halts on failure, and alerts the user
	for _, needle := range []string{"!res.ok", "inputHalted", "alert("} {
		if !strings.Contains(viewerHTML, needle) {
			t.Errorf("viewerHTML missing expected failure-handling snippet %q", needle)
		}
	}
}
