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
	defaultCooldown = 10 * time.Second
)

type repairServer struct {
	queue      string
	runner     printer.CommandRunner
	cooldown   time.Duration
	mu         sync.Mutex
	lastRepair time.Time
}

func newRepairServer(queue string, runner printer.CommandRunner, cooldown time.Duration) *repairServer {
	return &repairServer{
		queue:    queue,
		runner:   runner,
		cooldown: cooldown,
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
	if req.Operation != printer.CUPSRepairOpRemoveMediaJam {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: fmt.Sprintf("unsupported operation %q", req.Operation)})
		return
	}
	if len(req.ExpectedCurrentReasons) == 0 {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "expected_current_reasons is required"})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cooldown > 0 && !s.lastRepair.IsZero() && time.Since(s.lastRepair) < s.cooldown {
		writeResp(printer.CUPSRepairResponse{OK: false, Error: "repair rate limit active; retry later"})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	resp := printer.ExecuteCUPSJamRepair(ctx, s.runner, s.queue, req.ExpectedCurrentReasons)
	if resp.OK {
		s.lastRepair = time.Now()
		log.Printf("[CUPS-REPAIR] Removed %s from queue %q (before=%v, after=%v)",
			resp.RemovedReason, s.queue, resp.BeforeReasons, resp.AfterReasons)
	} else {
		log.Printf("[CUPS-REPAIR] Rejected repair on queue %q: %s", s.queue, resp.Error)
	}
	writeResp(resp)
}

func resolveTrustedQueue(configFile string) (string, error) {
	if q := strings.TrimSpace(os.Getenv("XEROXGO_CUPS_PRINTER")); q != "" {
		if !printer.ValidateCUPSQueueName(q) {
			return "", fmt.Errorf("invalid XEROXGO_CUPS_PRINTER %q", q)
		}
		return q, nil
	}
	if strings.TrimSpace(configFile) == "" {
		return "", fmt.Errorf("no trusted CUPS queue configured (XEROXGO_CUPS_PRINTER unset and --config empty)")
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

func listenSocket(socketPath string) (net.Listener, error) {
	if fdsStr := strings.TrimSpace(os.Getenv("LISTEN_FDS")); fdsStr != "" {
		if fds, err := strconv.Atoi(fdsStr); err == nil && fds >= 1 {
			f := os.NewFile(uintptr(3), "systemd-socket")
			if f != nil {
				ln, lErr := net.FileListener(f)
				_ = f.Close()
				if lErr == nil {
					return ln, nil
				}
			}
		}
	}
	if strings.TrimSpace(socketPath) == "" {
		socketPath = printer.DefaultCUPSRepairSocketPath
	}
	_ = os.Remove(socketPath)
	return net.Listen("unix", socketPath)
}

func main() {
	configFile := flag.String("config", "/etc/default/xeroxgo-kiosk", "Path to root-owned environment file containing XEROXGO_CUPS_PRINTER")
	socketPath := flag.String("socket", printer.DefaultCUPSRepairSocketPath, "Unix socket path when not using systemd socket activation")
	cooldown := flag.Duration("cooldown", defaultCooldown, "Minimum interval between successful CUPS repairs")
	flag.Parse()

	queue, err := resolveTrustedQueue(*configFile)
	if err != nil {
		log.Fatalf("[CUPS-REPAIR] Configuration error: %v", err)
	}

	ln, err := listenSocket(*socketPath)
	if err != nil {
		log.Fatalf("[CUPS-REPAIR] Failed to listen on socket: %v", err)
	}
	defer ln.Close()

	srv := newRepairServer(queue, nil, *cooldown)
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
