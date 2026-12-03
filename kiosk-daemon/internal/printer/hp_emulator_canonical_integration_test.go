package printer

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"xeroxgo/pkg/contracts"
)

func TestHPEmulator_CanonicalHealthQualification(t *testing.T) {
	binPath := buildOrFindSNMPResponder(t)
	tempDir := t.TempDir()
	stateFile := filepath.Join(tempDir, "hp_state.json")
	pidFile := filepath.Join(tempDir, "hp_snmp.pid")

	// Allocate an ephemeral loopback UDP port
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket failed: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()

	var srvCmd *exec.Cmd
	startResponder := func() {
		t.Helper()
		srvCmd = exec.Command(binPath, "serve",
			"-host", "127.0.0.1",
			"-port", fmt.Sprintf("%d", port),
			"-community", "public",
			"-state", stateFile,
			"-pid", pidFile,
			"-profile", "hp-1020w",
		)
		if err := srvCmd.Start(); err != nil {
			t.Fatalf("failed to start snmp_responder: %v", err)
		}
		// Wait until SNMP port responds
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: port, Community: "public", Timeout: 500 * time.Millisecond, Retries: 0}, nil)
		for {
			if obs := mon.Poll(ctx, 150); obs.Available {
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("snmp_responder did not become ready on port %d", port)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stopResponder := func() {
		if srvCmd != nil && srvCmd.Process != nil {
			_ = srvCmd.Process.Kill()
			_, _ = srvCmd.Process.Wait()
			srvCmd = nil
		}
	}
	defer stopResponder()

	runCLI := func(wantErr bool, args ...string) {
		t.Helper()
		c := exec.Command(binPath, args...)
		out, err := c.CombinedOutput()
		if wantErr && err == nil {
			t.Fatalf("expected error for %v, succeeded: %s", args, string(out))
		}
		if !wantErr && err != nil {
			t.Fatalf("command %v failed: %v (%s)", args, err, string(out))
		}
	}

	// Simulated explicit CUPS and native IPP observations (valid, explicitly attributed)
	mkCUPS := func(stateStr, reasons string) *IPPPrinterStateResult {
		now := time.Now().UTC()
		raw := fmt.Sprintf("printer-state (enum) = %s\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (1setOf keyword) = %s\n", stateStr, reasons)
		res := ParseIPPPrinterStateWithSource([]byte(raw), CapabilitySourceCUPSQueue, "XeroxGoHP1020wEmu", "ipp://localhost:631/printers/XeroxGoHP1020wEmu")
		res.EndpointReachable = true
		res.QueueAccessible = true
		res.ObservedAt = now
		return &res
	}
	mkNativeIPP := func(stateStr, reasons string) IPPPrinterStateResult {
		now := time.Now().UTC()
		raw := fmt.Sprintf("printer-state (enum) = %s\nprinter-is-accepting-jobs (boolean) = true\nprinter-state-reasons (keyword) = %s\n", stateStr, reasons)
		res := ParseIPPPrinterStateWithSource([]byte(raw), CapabilitySourceNativeIPP, "XeroxGoHP1020wEmu", "ipp://localhost:18631/ipp/print")
		res.EndpointReachable = true
		res.QueueAccessible = true
		res.ObservedAt = now
		return res
	}
	persistentMon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: port, Community: "public", Timeout: time.Second, Retries: 0}, nil)

	evalNow := func(cups *IPPPrinterStateResult, ipp IPPPrinterStateResult) ReconciledHealthResult {
		now := time.Now().UTC()
		obs := persistentMon.Poll(context.Background(), 150)
		return EvaluateCanonicalPrinterHealth(CanonicalHealthInput{
			CUPSState:              cups,
			CUPSQueried:            true,
			IPP:                    ipp,
			RequireCUPS:            true,
			RequireIPP:             true,
			RequireNativeIPP:       true,
			SNMP:                   obs,
			SNMPQueried:            true,
			RequireSNMP:            true,
			EvalTime:               now,
			MaxSourceAge:           DefaultMaxSourceAge,
			ConfiguredTrayCapacity: 150,
		})
	}

	startResponder()

	// 1. Original captured HP profile -> FAULT (hrDeviceStatus=5, noPaper, alert 801)
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.IsReady() {
		t.Fatalf("1. expected FAULT on original captured HP profile, got %s (blocking=%+v)", res.EvaluatedHealth, res.BlockingReasons)
	}

	// 2. Load 150 sheets and explicitly recover -> HEALTHY / IDLE
	runCLI(false, "set", "-state", stateFile, "-paper-level", "150", "-status", "idle", "-clear-all-errors", "-cover-status", "4", "-offline", "false", "-device-status", "2")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "IDLE" || !res.IsReady() {
		t.Fatalf("2. expected HEALTHY/IDLE after explicit recovery, got health=%s state=%s blocking=%+v", res.EvaluatedHealth, res.EffectiveState, res.BlockingReasons)
	}

	// 3. Normal print progression -> HEALTHY / PRINTING with processing observations
	runCLI(false, "commit-impression", "-state", stateFile, "-profile", "hp-1020w")
	if res := evalNow(mkCUPS("processing", "none"), mkNativeIPP("processing", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "PRINTING" || !res.Online {
		t.Fatalf("3. expected HEALTHY/PRINTING during normal print progression, got health=%s state=%s online=%v blocking=%+v", res.EvaluatedHealth, res.EffectiveState, res.Online, res.BlockingReasons)
	}
	runCLI(false, "finish-execution", "-state", stateFile, "-profile", "hp-1020w")

	// 4. Final-sheet depletion (1 -> 0) -> FAULT
	runCLI(false, "set", "-state", stateFile, "-paper-level", "1")
	runCLI(false, "commit-impression", "-state", stateFile, "-profile", "hp-1020w")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.IsReady() {
		t.Fatalf("4. expected FAULT after final-sheet depletion, got %s", res.EvaluatedHealth)
	}

	// 5. Refill and explicitly recover -> HEALTHY / IDLE
	runCLI(false, "set", "-state", stateFile, "-paper-level", "150", "-status", "idle", "-clear-all-errors", "-cover-status", "4", "-offline", "false", "-device-status", "2")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || res.EffectiveState != "IDLE" || !res.IsReady() {
		t.Fatalf("5. expected HEALTHY/IDLE after refill and recovery, got %s", res.EvaluatedHealth)
	}

	// 6. Retained CUPS paper-report reconciliation works after valid recovery (E3.4A.1)
	if res := evalNow(mkCUPS("idle", "media-empty-report,media-needed-report"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !res.IsReady() {
		t.Fatalf("6. expected HEALTHY/IDLE with retained CUPS paper-report contradicted by recovered HP SNMP + native IPP none, got %s (blocking=%+v)", res.EvaluatedHealth, res.BlockingReasons)
	}

	// 7. Independently injected device-down status -> FAULT, and ordinary mutations do not clear it
	runCLI(false, "set", "-state", stateFile, "-device-status", "5")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.IsReady() {
		t.Fatalf("7a. expected FAULT on device-status=5, got %s", res.EvaluatedHealth)
	}
	runCLI(false, "set", "-state", stateFile, "-paper-level", "140", "-status", "idle")
	runCLI(false, "commit-impression", "-state", stateFile, "-profile", "hp-1020w")
	runCLI(false, "finish-execution", "-state", stateFile, "-profile", "hp-1020w")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.IsReady() {
		t.Fatalf("7b. expected FAULT preserved after ordinary mutations, got %s", res.EvaluatedHealth)
	}

	// 8. Missing/omitted recovery-critical telemetry must not falsely establish recovery
	runCLI(false, "set", "-state", stateFile, "-omit-oid", "1.3.6.1.2.1.25.3.5.1.2.1")
	runCLI(true, "set", "-state", stateFile, "-device-status", "2")
	if res := evalNow(mkCUPS("idle", "media-empty-report,media-needed-report"), mkNativeIPP("idle", "none")); res.IsReady() {
		t.Fatalf("8a. expected not ready when error flags OID is omitted, got %s", res.EvaluatedHealth)
	}
	runCLI(false, "set", "-state", stateFile, "-unomit-oid", "1.3.6.1.2.1.25.3.5.1.2.1")

	runCLI(false, "set", "-state", stateFile, "-omit-oid", "1.3.6.1.2.1.43.8.2.1.10.1.1")
	runCLI(true, "set", "-state", stateFile, "-device-status", "2")
	if res := evalNow(mkCUPS("idle", "media-empty-report,media-needed-report"), mkNativeIPP("idle", "none")); res.IsReady() {
		t.Fatalf("8b. expected not ready when paper inventory OID is omitted, got %s", res.EvaluatedHealth)
	}
	runCLI(false, "set", "-state", stateFile, "-unomit-oid", "1.3.6.1.2.1.43.8.2.1.10.1.1")
	runCLI(false, "set", "-state", stateFile, "-device-status", "2")

	// 9. Responder restart preserves runtime state (HEALTHY / IDLE)
	stopResponder()
	startResponder()
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthHealthy || !res.IsReady() {
		t.Fatalf("9. expected HEALTHY/IDLE preserved across responder restart, got %s (blocking=%+v)", res.EvaluatedHealth, res.BlockingReasons)
	}

	// 10. Communication loss -> not ready
	runCLI(false, "set", "-state", stateFile, "-offline", "true")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.IsReady() {
		t.Fatalf("10. expected not ready on SNMP offline communication loss")
	}
	runCLI(false, "set", "-state", stateFile, "-offline", "false")

	// 11. Profile reset restores captured state -> FAULT
	runCLI(false, "reset", "-state", stateFile, "-profile", "hp-1020w")
	if res := evalNow(mkCUPS("idle", "none"), mkNativeIPP("idle", "none")); res.EvaluatedHealth != contracts.EvaluatedHealthFault || res.IsReady() {
		t.Fatalf("11. expected FAULT after profile reset to captured HP state, got %s", res.EvaluatedHealth)
	}
}
