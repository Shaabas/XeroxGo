package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
)

func startTestHelperWithInterlock(t *testing.T, queue string, cooldown time.Duration, interlockFile string, runner printer.CommandRunner) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "repair.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	srv := newRepairServer(queue, runner, cooldown, interlockFile)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.handleConn(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return sockPath
}

func startTestHelper(t *testing.T, queue string, cooldown time.Duration, runner printer.CommandRunner) string {
	return startTestHelperWithInterlock(t, queue, cooldown, "", runner)
}

func TestRepairHelper_SecurityBoundaryAndValidation(t *testing.T) {
	t.Run("removes_only_media_jam_and_preserves_warnings", func(t *testing.T) {
		var repaired atomic.Bool
		var lpadminArgs []string
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ipptool":
				if repaired.Load() {
					return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = toner-low-warning,wifi-not-configured-report\n"), nil
				}
				return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-jam-error,toner-low-warning,wifi-not-configured-report\n"), nil
			case "lpstat":
				return []byte(""), nil
			case "lpadmin":
				lpadminArgs = append([]string(nil), args...)
				repaired.Store(true)
				return []byte(""), nil
			}
			return nil, fmt.Errorf("unexpected command %s", name)
		}

		sock := startTestHelper(t, "HPTankTest", 0, runner)
		resp, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{
			"media-jam-error", "toner-low-warning", "wifi-not-configured-report",
		})
		if err != nil || !resp.OK {
			t.Fatalf("expected repair success, got resp=%+v err=%v", resp, err)
		}
		if resp.RemovedReason != "media-jam-error" {
			t.Fatalf("expected removed media-jam-error, got %q", resp.RemovedReason)
		}
		joinedArgs := strings.Join(lpadminArgs, " ")
		if !strings.Contains(joinedArgs, "printer-state-reasons=toner-low-warning,wifi-not-configured-report") {
			t.Fatalf("expected lpadmin to preserve warnings, got %v", lpadminArgs)
		}
	})

	t.Run("writes_none_when_no_other_reasons_remain", func(t *testing.T) {
		var repaired atomic.Bool
		var lpadminArgs []string
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ipptool":
				if repaired.Load() {
					return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), nil
				}
				return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), nil
			case "lpstat":
				return []byte(""), nil
			case "lpadmin":
				lpadminArgs = append([]string(nil), args...)
				repaired.Store(true)
				return []byte(""), nil
			}
			return nil, fmt.Errorf("unexpected command %s", name)
		}

		sock := startTestHelper(t, "HPTankTest", 0, runner)
		resp, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"})
		if err != nil || !resp.OK {
			t.Fatalf("expected repair success, got resp=%+v err=%v", resp, err)
		}
		if strings.Join(lpadminArgs, " ") != "-p HPTankTest -o printer-state-reasons=none" {
			t.Fatalf("expected printer-state-reasons=none, got %v", lpadminArgs)
		}
	})

	t.Run("rejects_unknown_operation_and_unknown_fields_and_oversized_request", func(t *testing.T) {
		sock := startTestHelper(t, "HPTankTest", 0, func(ctx context.Context, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected command execution: %s", name)
			return nil, nil
		})

		sendRaw := func(raw string) printer.CUPSRepairResponse {
			conn, err := net.Dial("unix", sock)
			if err != nil {
				t.Fatalf("dial failed: %v", err)
			}
			defer conn.Close()
			_, _ = conn.Write([]byte(raw))
			if uc, ok := conn.(*net.UnixConn); ok {
				_ = uc.CloseWrite()
			}
			var resp printer.CUPSRepairResponse
			if err := json.NewDecoder(conn).Decode(&resp); err != nil {
				t.Fatalf("decode failed: %v", err)
			}
			return resp
		}

		if r := sendRaw(`{"operation":"arbitrary_cmd","expected_queue":"HPTankTest","expected_current_reasons":["media-jam-error"]}`); r.OK {
			t.Fatal("expected unknown operation to be rejected")
		}
		if r := sendRaw(`{"operation":"remove_retained_media_jam","expected_queue":"HPTankTest","expected_current_reasons":["media-jam-error"],"queue":"EvilQueue"}`); r.OK {
			t.Fatal("expected unknown field 'queue' to be rejected")
		}
		if r := sendRaw(`{"operation":"remove_retained_media_jam","expected_queue":"HPTankTest","expected_current_reasons":["media-jam-error"]}{"extra":1}`); r.OK {
			t.Fatal("expected trailing JSON content to be rejected")
		}
		oversized := strings.Repeat("a", 5000)
		if r := sendRaw(`{"operation":"remove_retained_media_jam","expected_queue":"HPTankTest","expected_current_reasons":["` + oversized + `"]}`); r.OK {
			t.Fatal("expected oversized request to be rejected")
		}
	})

	t.Run("rejects_changed_reasons_and_active_queue_and_persisting_jam_and_rate_limit", func(t *testing.T) {
		var mode atomic.Int32
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ipptool":
				if mode.Load() == 2 {
					return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), nil
				}
				return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = media-jam-error,cover-open-error\n"), nil
			case "lpstat":
				if mode.Load() == 1 {
					return []byte("HPTankTest-218 root 1024 Fri 04 Dec 2026\n"), nil
				}
				return []byte(""), nil
			case "lpadmin":
				return []byte(""), nil
			}
			return nil, nil
		}

		sock := startTestHelper(t, "HPTankTest", 0, runner)
		// Queue identity mismatch (e.g. stale helper configuration vs switched daemon queue)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "XeroxGoHP1020wEmu", []string{"media-jam-error", "cover-open-error"}); err == nil || !strings.Contains(err.Error(), "queue identity mismatch") {
			t.Fatalf("expected queue identity mismatch rejection, got %v", err)
		}
		// Changed reasons before mutation
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"}); err == nil {
			t.Fatal("expected changed reason set to be rejected")
		}
		// Active CUPS job
		mode.Store(1)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error", "cover-open-error"}); err == nil {
			t.Fatal("expected active CUPS job to be rejected")
		}
		// Post-repair jam persists
		mode.Store(2)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"}); err == nil {
			t.Fatal("expected persistent media-jam-error after lpadmin to fail verification")
		}
	})

	t.Run("rate_limits_tight_loop_repairs", func(t *testing.T) {
		var repaired atomic.Bool
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "ipptool":
				if repaired.Load() {
					return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = none\n"), nil
				}
				return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = media-jam-error\n"), nil
			case "lpstat":
				return []byte(""), nil
			case "lpadmin":
				repaired.Store(true)
				return []byte(""), nil
			}
			return nil, nil
		}
		sock := startTestHelper(t, "HPTankTest", 10*time.Second, runner)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"}); err != nil {
			t.Fatalf("first repair failed: %v", err)
		}
		repaired.Store(false)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"}); err == nil || !strings.Contains(err.Error(), "rate limit") {
			t.Fatalf("expected rate limit rejection on immediate second repair, got %v", err)
		}
	})

	t.Run("rate_limits_failed_mutation_attempts_too", func(t *testing.T) {
		runner := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return []byte("printer-state (enum) = idle\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = cover-open-error\n"), nil
		}
		sock := startTestHelper(t, "HPTankTest", 10*time.Second, runner)
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"cover-open-error"}); err == nil {
			t.Fatal("expected first invalid repair to fail")
		}
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"cover-open-error"}); err == nil || !strings.Contains(err.Error(), "rate limit") {
			t.Fatalf("expected rate limit on immediate retry after failed mutation, got %v", err)
		}
	})

	t.Run("resolveTrustedQueue_validates_config_and_permissions", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "env")
		_ = os.WriteFile(cfg, []byte("XEROXGO_CUPS_PRINTER=HPTankTest\n"), 0600)
		q, err := resolveTrustedQueue(cfg)
		if err != nil || q != "HPTankTest" {
			t.Fatalf("expected HPTankTest, got %q err=%v", q, err)
		}
		worldWritable := filepath.Join(t.TempDir(), "world")
		_ = os.WriteFile(worldWritable, []byte("XEROXGO_CUPS_PRINTER=HPTankTest\n"), 0666)
		_ = os.Chmod(worldWritable, 0666)
		if _, err := resolveTrustedQueue(worldWritable); err == nil {
			t.Fatal("expected group/world-writable config to be rejected")
		}
		badCfg := filepath.Join(t.TempDir(), "bad")
		_ = os.WriteFile(badCfg, []byte("XEROXGO_CUPS_PRINTER=bad;rm -rf\n"), 0600)
		if _, err := resolveTrustedQueue(badCfg); err == nil {
			t.Fatal("expected invalid queue name to be rejected")
		}
	})

	t.Run("rejects_repair_when_switch_interlock_active", func(t *testing.T) {
		interlock := filepath.Join(t.TempDir(), "xeroxgo-printer.switching")
		if err := os.WriteFile(interlock, []byte("switching\n"), 0o644); err != nil {
			t.Fatalf("write interlock failed: %v", err)
		}
		sock := startTestHelperWithInterlock(t, "HPTankTest", 0, interlock, func(ctx context.Context, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected command execution while switch interlock active: %s", name)
			return nil, nil
		})
		if _, err := printer.RequestCUPSJamRepair(context.Background(), sock, "HPTankTest", []string{"media-jam-error"}); err == nil || !strings.Contains(err.Error(), "interlock") {
			t.Fatalf("expected interlock rejection, got %v", err)
		}
	})
}
