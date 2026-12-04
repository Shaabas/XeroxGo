package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"xeroxgo/kiosk-daemon/internal/printer"
)

const (
	maxReqBytes     = 4096
	maxRespBytes    = 8192
	defaultCooldown = 10 * time.Second
)

type repairServer struct {
	queue         string
	runner        printer.CommandRunner
	cooldown      time.Duration
	interlockFile string
	mu            sync.Mutex
	lastRepair    time.Time
}

func newRepairServer(queue string, runner printer.CommandRunner, cooldown time.Duration, interlockFile string) *repairServer {
	return &repairServer{
		queue:         queue,
		runner:        runner,
		cooldown:      cooldown,
		interlockFile: interlockFile,
	}
}

func (s *repairServer) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	writeResp := func(resp printer.CUPSRepairResponse) {
		data, err := json.Marshal(resp)
		if err != nil {
			data = []byte(`{"ok":false,"error":"internal marshal error"}`)
		}
		if len(data)+1 > maxRespBytes {
			data = []byte(`{"ok":false,"error":"response exceeds 8192 byte limit"}`)
		}
		_, _ = conn.Write(append(data, '\n'))
	}

	rawReq, err := io.ReadAll(io.LimitReader(conn, maxReqBytes+1))
	if err != nil {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: fmt.Sprintf("read error: %v", err)})
		return
	}
	if len(rawReq) > maxReqBytes {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "request exceeds 4096 byte limit"})
		return
	}

	var req printer.CUPSRepairRequest
	dec := json.NewDecoder(strings.NewReader(string(rawReq)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: fmt.Sprintf("invalid JSON request: %v", err)})
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "unexpected trailing content after JSON request"})
		return
	}
	if req.Operation != printer.CUPSRepairOpRemoveMediaJam {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: fmt.Sprintf("unsupported operation %q", req.Operation)})
		return
	}
	if !printer.ValidateCUPSQueueName(strings.TrimSpace(req.ExpectedQueue)) {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "expected_queue is required and must be a valid queue name"})
		return
	}
	if len(req.ExpectedCurrentReasons) == 0 {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "expected_current_reasons is required"})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(s.interlockFile) != "" {
		if _, err := os.Stat(s.interlockFile); err == nil {
			writeResp(printer.CUPSRepairResponse{OK: false, Error: "printer switch interlock active; repair forbidden"})
			return
		} else if !os.IsNotExist(err) {
			writeResp(printer.CUPSRepairResponse{OK: false, Error: fmt.Sprintf("failed to verify switch interlock: %v", err)})
			return
		}
	}

	if s.cooldown > 0 && !s.lastRepair.IsZero() && time.Since(s.lastRepair) < s.cooldown {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "repair rate limit active; retry later"})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	s.lastRepair = time.Now()
	resp := printer.ExecuteCUPSJamRepair(ctx, s.runner, s.queue, req.ExpectedQueue, req.ExpectedCurrentReasons)
	if resp.OK {
		log.Printf("[CUPS-REPAIR] Removed %s from queue %q (before=%v, after=%v)",
			resp.RemovedReason, s.queue, resp.BeforeReasons, resp.AfterReasons)
	} else {
		log.Printf("[CUPS-REPAIR] Rejected repair on queue %q: %s", s.queue, resp.Error)
	}
	writeResp(resp)
}

func resolveTrustedQueue(configFile string) (string, error) {
	if strings.TrimSpace(configFile) == "" {
		return "", fmt.Errorf("trusted --config path is required")
	}
	info, err := os.Stat(configFile)
	if err != nil {
		return "", fmt.Errorf("failed to stat trusted config %s: %w", configFile, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("trusted config %s is not a regular file", configFile)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("trusted config %s has unsafe writable permissions %o", configFile, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		euid := uint32(os.Geteuid())
		if st.Uid != 0 && st.Uid != euid {
			return "", fmt.Errorf("trusted config %s has untrusted owner uid %d", configFile, st.Uid)
		}
	}

	if q := strings.TrimSpace(os.Getenv("XEROXGO_CUPS_PRINTER")); q != "" {
		if !printer.ValidateCUPSQueueName(q) {
			return "", fmt.Errorf("invalid XEROXGO_CUPS_PRINTER %q", q)
		}
		return q, nil
	}

	f, err := os.Open(configFile)
	if err != nil {
		return "", fmt.Errorf("failed to open trusted config %s: %w", configFile, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "XEROXGO_CUPS_PRINTER=") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "XEROXGO_CUPS_PRINTER="))
			val = strings.Trim(val, `"'`)
			if !printer.ValidateCUPSQueueName(val) {
				return "", fmt.Errorf("invalid XEROXGO_CUPS_PRINTER %q in %s", val, configFile)
			}
			return val, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("failed reading %s: %w", configFile, err)
	}
	return "", fmt.Errorf("XEROXGO_CUPS_PRINTER not found in %s", configFile)
}

func listenSystemdSocket() (net.Listener, error) {
	fdsStr := strings.TrimSpace(os.Getenv("LISTEN_FDS"))
	fds, err := strconv.Atoi(fdsStr)
	if err != nil || fds < 1 {
		return nil, fmt.Errorf("systemd socket activation required (LISTEN_FDS=%q)", fdsStr)
	}
	f := os.NewFile(uintptr(3), "systemd-socket")
	if f == nil {
		return nil, fmt.Errorf("failed to open systemd socket fd 3")
	}
	ln, lErr := net.FileListener(f)
	_ = f.Close()
	if lErr != nil {
		return nil, fmt.Errorf("failed to create listener from systemd socket: %w", lErr)
	}
	return ln, nil
}

func main() {
	configFile := flag.String("config", "/etc/default/xeroxgo-kiosk", "Path to root-owned environment file containing XEROXGO_CUPS_PRINTER")
	cooldown := flag.Duration("cooldown", defaultCooldown, "Minimum interval between CUPS repair attempts")
	interlockFile := flag.String("interlock", "/etc/xeroxgo-printer.switching", "Path to persistent printer-switch interlock file")
	flag.Parse()

	queue, err := resolveTrustedQueue(*configFile)
	if err != nil {
		log.Fatalf("[CUPS-REPAIR] Configuration error: %v", err)
	}

	ln, err := listenSystemdSocket()
	if err != nil {
		log.Fatalf("[CUPS-REPAIR] %v", err)
	}
	defer ln.Close()

	srv := newRepairServer(queue, nil, *cooldown, *interlockFile)
	log.Printf("[CUPS-REPAIR] Listening for queue %q", queue)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		srv.handleConn(conn)
	}
}
