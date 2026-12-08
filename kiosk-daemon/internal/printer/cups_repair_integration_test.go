package printer

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecuteCUPSJamRepair_RealIsolatedCUPS(t *testing.T) {
	cupsdPath := "/usr/sbin/cupsd"
	if _, err := os.Stat(cupsdPath); err != nil {
		t.Skip("skipping real CUPS integration test: /usr/sbin/cupsd not available")
	}
	for _, tool := range []string{"lpadmin", "lpstat", "ipptool"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("skipping real CUPS integration test: %s not available", tool)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	serverAddr := fmt.Sprintf("127.0.0.1:%d", port)

	tmp := t.TempDir()
	for _, sub := range []string{"cache", "spool", "logs", "run/certs", "ppd", "interfaces"} {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o755); err != nil {
			t.Fatalf("mkdir %s failed: %v", sub, err)
		}
	}
	for _, emptyFile := range []string{"printers.conf", "classes.conf", "subscriptions.conf"} {
		if err := os.WriteFile(filepath.Join(tmp, emptyFile), nil, 0o644); err != nil {
			t.Fatalf("write %s failed: %v", emptyFile, err)
		}
	}

	cupsFilesConf := fmt.Sprintf(`ServerRoot %s
StateDir %s
CacheDir %s
RequestRoot %s
TempDir %s
DocumentRoot /usr/share/cups/doc
ErrorLog %s
AccessLog %s
PageLog %s
`, tmp, filepath.Join(tmp, "run"), filepath.Join(tmp, "cache"), filepath.Join(tmp, "spool"), filepath.Join(tmp, "spool"),
		filepath.Join(tmp, "logs/error_log"), filepath.Join(tmp, "logs/access_log"), filepath.Join(tmp, "logs/page_log"))

	cupsdConf := fmt.Sprintf(`LogLevel info
Listen %s
DefaultAuthType None
<Location />
  Order allow,deny
  Allow localhost
</Location>
<Location /admin>
  Order allow,deny
  Allow localhost
</Location>
`, serverAddr)

	filesConfPath := filepath.Join(tmp, "cups-files.conf")
	cupsdConfPath := filepath.Join(tmp, "cupsd.conf")
	if err := os.WriteFile(filesConfPath, []byte(cupsFilesConf), 0o644); err != nil {
		t.Fatalf("write cups-files.conf failed: %v", err)
	}
	if err := os.WriteFile(cupsdConfPath, []byte(cupsdConf), 0o644); err != nil {
		t.Fatalf("write cupsd.conf failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cupsdLogPath := filepath.Join(tmp, "logs/cupsd.log")
	cupsdLogFile, err := os.Create(cupsdLogPath)
	if err != nil {
		t.Fatalf("create cupsd.log failed: %v", err)
	}
	cupsdCmd := exec.CommandContext(ctx, cupsdPath, "-s", filesConfPath, "-c", cupsdConfPath, "-f")
	cupsdCmd.Stdout = cupsdLogFile
	cupsdCmd.Stderr = cupsdLogFile
	if err := cupsdCmd.Start(); err != nil {
		_ = cupsdLogFile.Close()
		t.Fatalf("failed to start isolated cupsd: %v", err)
	}
	_ = cupsdLogFile.Close()
	t.Cleanup(func() {
		if cupsdCmd.Process != nil {
			_ = cupsdCmd.Process.Kill()
			_ = cupsdCmd.Wait()
		}
	})

	readCupsdDiagnostics := func() string {
		cupsdOutBytes, _ := os.ReadFile(cupsdLogPath)
		errLogBytes, _ := os.ReadFile(filepath.Join(tmp, "logs/error_log"))
		return fmt.Sprintf("cupsd output:\n%s\ncupsd error_log:\n%s", string(cupsdOutBytes), string(errLogBytes))
	}

	runner := func(rCtx context.Context, name string, args ...string) ([]byte, error) {
		var finalArgs []string
		switch name {
		case "lpstat", "lpadmin", "lp", "cupsdisable", "cupsenable", "cancel":
			finalArgs = append([]string{"-h", serverAddr}, args...)
		case "ipptool":
			for _, a := range args {
				if strings.HasPrefix(a, "ipp://localhost:631/") {
					a = "ipp://" + serverAddr + "/" + strings.TrimPrefix(a, "ipp://localhost:631/")
				} else if strings.HasPrefix(a, "ipp://localhost/") {
					a = "ipp://" + serverAddr + "/" + strings.TrimPrefix(a, "ipp://localhost/")
				}
				finalArgs = append(finalArgs, a)
			}
		default:
			finalArgs = args
		}
		cmd := exec.CommandContext(rCtx, name, finalArgs...)
		cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
		out, cErr := cmd.CombinedOutput()
		if cErr != nil {
			t.Logf("cmd %s %v failed: %v\noutput:\n%s", name, finalArgs, cErr, string(out))
		}
		return out, cErr
	}

	ready := false
	var lastReadyOut []byte
	var lastReadyErr error
	for i := 0; i < 40; i++ {
		out, err := runner(ctx, "lpstat", "-r")
		lastReadyOut = out
		lastReadyErr = err
		if err == nil && strings.TrimSpace(string(out)) == "scheduler is running" {
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("isolated cupsd did not become ready on %s (last lpstat err=%v out=%q)\n%s",
			serverAddr, lastReadyErr, strings.TrimSpace(string(lastReadyOut)), readCupsdDiagnostics())
	}

	const queue = "DisposableTestQueue"
	ppdPath := filepath.Join(tmp, "test.ppd")
	minimalPPD := `*PPD-Adobe: "4.3"
*FormatVersion: "4.3"
*FileVersion: "1.0"
*LanguageVersion: English
*LanguageEncoding: ISOLatin1
*PCFileName: "TEST.PPD"
*Manufacturer: "Test"
*Product: "(Test)"
*ModelName: "Test Printer"
*ShortNickName: "Test"
*NickName: "Test Printer"
*PSVersion: "(3010.000) 0"
*LanguageLevel: "3"
*ColorDevice: False
*DefaultColorSpace: Gray
*OpenUI *PageSize/Media Size: PickOne
*DefaultPageSize: A4
*PageSize A4/A4: "<</PageSize[595 842]>>setpagedevice"
*CloseUI: *PageSize
*OpenUI *PageRegion/PageRegion: PickOne
*DefaultPageRegion: A4
*PageRegion A4/A4: "<</PageSize[595 842]>>setpagedevice"
*CloseUI: *PageRegion
*DefaultImageableArea: A4
*ImageableArea A4/A4: "0 0 595 842"
*DefaultPaperDimension: A4
*PaperDimension A4/A4: "595 842"
`
	if err := os.WriteFile(ppdPath, []byte(minimalPPD), 0o644); err != nil {
		t.Fatalf("write minimal PPD failed: %v", err)
	}
	if out, err := runner(ctx, "lpadmin", "-p", queue, "-E", "-v", "file:///dev/null", "-P", ppdPath); err != nil {
		t.Fatalf("failed to create disposable queue: %v (%s)\n%s", err, string(out), readCupsdDiagnostics())
	}

	// 1. Seed retained media-jam-error + legitimate warnings, then run ExecuteCUPSJamRepair
	if out, err := runner(ctx, "lpadmin", "-p", queue, "-o", "printer-state-reasons=media-jam-error,toner-low-warning,wifi-not-configured-report"); err != nil {
		t.Fatalf("failed to seed reasons: %v (%s)", err, string(out))
	}
	resp := ExecuteCUPSJamRepair(ctx, runner, queue, queue, []string{"media-jam-error", "toner-low-warning", "wifi-not-configured-report"})
	if !resp.OK || resp.RemovedReason != "media-jam-error" {
		t.Fatalf("expected real CUPS repair success, got %+v", resp)
	}

	after, err := QueryIPPPrinterState(ctx, runner, queue)
	if err != nil {
		t.Fatalf("QueryIPPPrinterState after repair failed: %v", err)
	}
	if after.State != IPPPrinterStateIdle || after.AcceptingJobs != AcceptingJobsAccepting {
		t.Fatalf("expected queue idle/accepting after repair, got state=%s accepting=%s", after.State, after.AcceptingJobs)
	}
	if !reasonSetsEqual(after.RawReasons, []string{"toner-low-warning", "wifi-not-configured-report"}) {
		t.Fatalf("expected unrelated warnings preserved, got %v", after.RawReasons)
	}
	if devURI, err := DiscoverQueueDeviceURI(ctx, runner, queue); err != nil || (devURI != "file:///dev/null" && devURI != "///dev/null") {
		t.Fatalf("expected device-uri file:///dev/null unchanged, got %q (err=%v)", devURI, err)
	}

	// 2. Seed media-jam-error only -> Verify replacement with "none"
	if out, err := runner(ctx, "lpadmin", "-p", queue, "-o", "printer-state-reasons=media-jam-error"); err != nil {
		t.Fatalf("failed to seed single jam reason: %v (%s)", err, string(out))
	}
	respNone := ExecuteCUPSJamRepair(ctx, runner, queue, queue, []string{"media-jam-error"})
	if !respNone.OK {
		t.Fatalf("expected single-reason repair to succeed, got %+v", respNone)
	}
	afterNone, err := QueryIPPPrinterState(ctx, runner, queue)
	if err != nil {
		t.Fatalf("QueryIPPPrinterState(none) failed: %v", err)
	}
	if len(afterNone.RawReasons) != 0 {
		t.Fatalf("expected empty RawReasons (none) after single-reason repair, got %v", afterNone.RawReasons)
	}

	// 3. Reject when local preconditions fail (queue stopped via cupsdisable, or unrelated reason, or queue mismatch)
	if out, err := runner(ctx, "lpadmin", "-p", queue, "-o", "printer-state-reasons=media-jam-error,cover-open-error"); err != nil {
		t.Fatalf("failed to seed cover-open-error: %v (%s)", err, string(out))
	}
	if r := ExecuteCUPSJamRepair(ctx, runner, queue, queue, []string{"media-jam-error", "cover-open-error"}); r.OK {
		t.Fatal("expected rejection when unrelated blocking reason cover-open-error is present")
	}
	if r := ExecuteCUPSJamRepair(ctx, runner, queue, "OtherQueue", []string{"media-jam-error", "cover-open-error"}); r.OK {
		t.Fatal("expected rejection on queue identity mismatch")
	}
	if out, err := runner(ctx, "lpadmin", "-p", queue, "-o", "printer-state-reasons=media-jam-error"); err != nil {
		t.Fatalf("failed to seed jam before cupsdisable: %v (%s)", err, string(out))
	}
	if out, err := runner(ctx, "cupsdisable", queue); err != nil {
		t.Fatalf("cupsdisable failed: %v (%s)", err, string(out))
	}
	if r := ExecuteCUPSJamRepair(ctx, runner, queue, queue, []string{"media-jam-error"}); r.OK {
		t.Fatal("expected rejection when local CUPS queue is stopped")
	}

	// 4. Validate controlled QueryNativeIPPActiveJobs against real isolated cupsd
	jobsEmpty := QueryNativeIPPActiveJobs(ctx, runner, fmt.Sprintf("ipp://%s/printers/%s", serverAddr, queue))
	if !jobsEmpty.Verified || len(jobsEmpty.OutstandingJobIDs) != 0 {
		t.Fatalf("expected real cupsd Get-Jobs empty queue Verified=true, got %+v", jobsEmpty)
	}
	samplePDF := filepath.Join(tmp, "sample.ps")
	if err := os.WriteFile(samplePDF, []byte("%!PS-Adobe-3.0\nshowpage\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write sample.ps failed: %v", err)
	}
	if out, err := runner(ctx, "lp", "-d", queue, "-o", "job-hold-until=indefinite", samplePDF); err != nil {
		t.Fatalf("lp hold failed: %v (%s)", err, string(out))
	}
	jobsHeld := QueryNativeIPPActiveJobs(ctx, runner, fmt.Sprintf("ipp://%s/printers/%s", serverAddr, queue))
	if !jobsHeld.Verified || len(jobsHeld.OutstandingJobIDs) != 1 {
		t.Fatalf("expected real cupsd Get-Jobs to detect 1 held job, got %+v", jobsHeld)
	}
}
