package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Standard MIB OIDs and subtree prefixes (RFC 1213, RFC 2790, RFC 3805).
const (
	oidSysDescr                    = "1.3.6.1.2.1.1.1.0"
	oidSysObjectID                 = "1.3.6.1.2.1.1.2.0"
	oidSysUpTime                   = "1.3.6.1.2.1.1.3.0"
	oidHrPrinterStatusPrefix       = "1.3.6.1.2.1.25.3.5.1.1."
	oidHrPrinterErrorPrefix        = "1.3.6.1.2.1.25.3.5.1.2."
	oidSubtreeHRPrinter            = "1.3.6.1.2.1.25.3.5.1"
	oidSubtreePrtGeneral           = "1.3.6.1.2.1.43.5.1.1"
	oidPrtGeneralNamePrefix        = "1.3.6.1.2.1.43.5.1.1.16."
	oidSubtreePrtCover             = "1.3.6.1.2.1.43.6.1.1"
	oidPrtCoverStatusPrefix        = "1.3.6.1.2.1.43.6.1.1.3."
	oidSubtreePrtMarker            = "1.3.6.1.2.1.43.10.2.1"
	oidPrtMarkerUnitPrefix         = "1.3.6.1.2.1.43.10.2.1.3."
	oidPrtMarkerLifePrefix         = "1.3.6.1.2.1.43.10.2.1.4."
	oidSubtreePrtSupplies          = "1.3.6.1.2.1.43.11.1.1"
	oidPrtSupplyTypePrefix         = "1.3.6.1.2.1.43.11.1.1.5."
	oidPrtSupplyMaxPrefix          = "1.3.6.1.2.1.43.11.1.1.8."
	oidPrtSupplyLevelPrefix        = "1.3.6.1.2.1.43.11.1.1.9."
	oidSubtreePrtAlert             = "1.3.6.1.2.1.43.18.1.1"
	oidHrPrinterStatus             = "1.3.6.1.2.1.25.3.5.1.1.1"
	oidHrPrinterDetectedErrorState = "1.3.6.1.2.1.25.3.5.1.2.1"
	oidPrtMarkerLifeCount          = "1.3.6.1.2.1.43.10.2.1.4.1.1"
)

// RFC 2790 hrPrinterDetectedErrorState bitmasks (byte 0 & byte 1).
const (
	FlagLowPaper            byte = 0x80
	FlagNoPaper             byte = 0x40
	FlagLowToner            byte = 0x20
	FlagNoToner             byte = 0x10
	FlagDoorOpen            byte = 0x08
	FlagJammed              byte = 0x04
	FlagOffline             byte = 0x02
	FlagServiceRequested    byte = 0x01
	FlagInputTrayMissing    byte = 0x80
	FlagOutputTrayMissing   byte = 0x40
	FlagMarkerSupplyMissing byte = 0x20
	FlagOutputNearFull      byte = 0x10
	FlagOutputFull          byte = 0x08
	FlagInputTrayEmpty      byte = 0x04
	FlagOverduePreventMaint byte = 0x02
)

func normalizeOID(oid string) string {
	return strings.TrimPrefix(strings.TrimSpace(oid), ".")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseOIDParts(oid string) ([]uint32, error) {
	norm := normalizeOID(oid)
	if norm == "" {
		return nil, fmt.Errorf("empty OID")
	}
	segs := strings.Split(norm, ".")
	parts := make([]uint32, len(segs))
	for i, s := range segs {
		if s == "" {
			return nil, fmt.Errorf("empty arc in OID %q", oid)
		}
		v, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid arc %q in OID %q: %w", s, oid, err)
		}
		parts[i] = uint32(v)
	}
	return parts, nil
}

func compareOIDs(oidA, oidB string) int {
	a, errA := parseOIDParts(oidA)
	b, errB := parseOIDParts(oidB)
	if errA != nil || errB != nil {
		return strings.Compare(normalizeOID(oidA), normalizeOID(oidB))
	}
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// -----------------------------------------------------------------------------
// Canonical OID Mutation Helpers
// -----------------------------------------------------------------------------

func (s *RuntimeState) findEntry(oid string) *OIDEntry {
	norm := normalizeOID(oid)
	for i := range s.Entries {
		if s.Entries[i].OID == norm {
			return &s.Entries[i]
		}
	}
	return nil
}

func (s *RuntimeState) upsertEntry(entry OIDEntry) error {
	if _, err := validateAndNormalizeEntry(&entry); err != nil {
		return err
	}
	for i := range s.Entries {
		if s.Entries[i].OID == entry.OID {
			s.Entries[i] = entry
			return nil
		}
	}
	s.Entries = append(s.Entries, entry)
	return nil
}

func (s RuntimeState) firstIndexWithPrefix(prefix string) string {
	for _, e := range s.Entries {
		if strings.HasPrefix(e.OID, prefix) {
			return strings.TrimPrefix(e.OID, prefix)
		}
	}
	return ""
}

func (s RuntimeState) supplyIndexByType(wanted ...int) string {
	for _, e := range s.Entries {
		if !strings.HasPrefix(e.OID, oidPrtSupplyTypePrefix) {
			continue
		}
		v, err := toInt32(e.Value)
		if err != nil {
			continue
		}
		for _, w := range wanted {
			if v == w {
				return strings.TrimPrefix(e.OID, oidPrtSupplyTypePrefix)
			}
		}
	}
	return ""
}

func (s *RuntimeState) reindexColumnPrefix(colPrefixes []string, oldIdx, newIdx string) error {
	if oldIdx == "" || newIdx == "" || oldIdx == newIdx {
		return nil
	}
	if _, err := parseOIDParts(newIdx); err != nil {
		return fmt.Errorf("invalid index %q: %w", newIdx, err)
	}
	for i := range s.Entries {
		for _, p := range colPrefixes {
			if strings.HasPrefix(s.Entries[i].OID, p) && strings.HasSuffix(s.Entries[i].OID, "."+oldIdx) {
				// Ensure exact match of <colPrefix>.<col>.<oldIdx>
				rem := strings.TrimPrefix(s.Entries[i].OID, p)
				if dot := strings.IndexByte(rem, '.'); dot > 0 && rem[dot+1:] == oldIdx {
					s.Entries[i].OID = p + rem[:dot+1] + newIdx
				}
			}
		}
	}
	return nil
}

func (s RuntimeState) errorBytes() (byte, byte) {
	idx := s.firstIndexWithPrefix(oidHrPrinterErrorPrefix)
	if idx == "" {
		return 0, 0
	}
	e := s.findEntry(oidHrPrinterErrorPrefix + idx)
	if e == nil || e.Omitted {
		return 0, 0
	}
	b, err := e.OctetBytes()
	if err != nil {
		return 0, 0
	}
	var b0, b1 byte
	if len(b) > 0 {
		b0 = b[0]
	}
	if len(b) > 1 {
		b1 = b[1]
	}
	return b0, b1
}

func (s *RuntimeState) writeErrorBytes(b0, b1 byte, forceTwoBytes bool) error {
	idx := s.firstIndexWithPrefix(oidHrPrinterErrorPrefix)
	if idx == "" {
		idx = "1"
	}
	oid := oidHrPrinterErrorPrefix + idx
	existingLen := 2
	if e := s.findEntry(oid); e != nil {
		if b, err := e.OctetBytes(); err == nil && len(b) == 1 && !forceTwoBytes && b1 == 0 {
			existingLen = 1
		}
	}
	var payload []byte
	if existingLen == 1 {
		payload = []byte{b0}
	} else {
		payload = []byte{b0, b1}
	}
	return s.upsertEntry(OIDEntry{
		OID: oid, Type: TypeOctetString, Hex: fmt.Sprintf("%x", payload),
	})
}

func decodeErrorFlags(b0, b1 byte) []string {
	var flags []string
	checks := []struct {
		b    byte
		mask byte
		name string
	}{
		{b0, FlagLowPaper, "lowPaper"},
		{b0, FlagNoPaper, "noPaper"},
		{b0, FlagLowToner, "lowToner"},
		{b0, FlagNoToner, "noToner"},
		{b0, FlagDoorOpen, "doorOpen"},
		{b0, FlagJammed, "jammed"},
		{b0, FlagOffline, "offline"},
		{b0, FlagServiceRequested, "serviceRequested"},
		{b1, FlagInputTrayMissing, "inputTrayMissing"},
		{b1, FlagOutputTrayMissing, "outputTrayMissing"},
		{b1, FlagMarkerSupplyMissing, "markerSupplyMissing"},
		{b1, FlagOutputNearFull, "outputNearFull"},
		{b1, FlagOutputFull, "outputFull"},
		{b1, FlagInputTrayEmpty, "inputTrayEmpty"},
		{b1, FlagOverduePreventMaint, "overduePreventMaint"},
	}
	for _, c := range checks {
		if c.b&c.mask != 0 {
			flags = append(flags, c.name)
		}
	}
	return flags
}

// -----------------------------------------------------------------------------
// StateStore (Serialized Read-Modify-Write + Atomic File Persistence)
// -----------------------------------------------------------------------------

type StateStore struct {
	mu      sync.RWMutex
	path    string
	state   RuntimeState
	lastMod time.Time
}

func NewStateStore(path, expectedProfile string) (*StateStore, error) {
	store := &StateStore{path: path}
	if err := store.loadOrInit(expectedProfile); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *StateStore) withFileLock(fn func() error) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	lockFile, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire flock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s *StateStore) loadFromDiskLocked(expectedProfile string) (RuntimeState, time.Time, error) {
	info, err := os.Stat(s.path)
	if err != nil {
		return RuntimeState{}, time.Time{}, err
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return RuntimeState{}, time.Time{}, err
	}
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return RuntimeState{}, time.Time{}, fmt.Errorf("malformed state JSON in %q: %w", s.path, err)
	}
	if err := st.NormalizeAndValidate(); err != nil {
		return RuntimeState{}, time.Time{}, fmt.Errorf("invalid state in %q: %w", s.path, err)
	}
	if expectedProfile != "" && st.Profile != expectedProfile {
		return RuntimeState{}, time.Time{}, fmt.Errorf("profile mismatch: state file %q uses %q, requested %q (use reset -profile %s to switch)", s.path, st.Profile, expectedProfile, expectedProfile)
	}
	return st, info.ModTime(), nil
}

func (s *StateStore) loadOrInit(expectedProfile string) error {
	return s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		st, mod, err := s.loadFromDiskLocked(expectedProfile)
		if err == nil {
			s.state = st
			s.lastMod = mod
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}

		initState, err := LoadProfile(expectedProfile)
		if err != nil {
			return err
		}
		s.state = initState
		return s.saveLocked()
	})
}

func (s *StateStore) ReloadIfChanged() {
	info, err := os.Stat(s.path)
	if err != nil {
		return
	}
	s.mu.RLock()
	unchanged := !info.ModTime().After(s.lastMod)
	s.mu.RUnlock()
	if unchanged {
		return
	}

	_ = s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		st, mod, err := s.loadFromDiskLocked("")
		if err != nil {
			return err
		}
		s.state = st
		s.lastMod = mod
		return nil
	})
}

func (s *StateStore) GetState() RuntimeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Clone()
}

func (s *StateStore) UpdateState(fn func(*RuntimeState) error) error {
	return s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		if st, mod, err := s.loadFromDiskLocked(""); err == nil {
			s.state = st
			s.lastMod = mod
		} else if !os.IsNotExist(err) {
			return err
		}

		next := s.state.Clone()
		if err := fn(&next); err != nil {
			return err
		}
		if err := next.NormalizeAndValidate(); err != nil {
			return err
		}
		prev := s.state
		s.state = next
		if err := s.saveLocked(); err != nil {
			s.state = prev
			return err
		}
		return nil
	})
}

func (s *StateStore) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".snmp_state_*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if info, err := os.Stat(s.path); err == nil {
		s.lastMod = info.ModTime()
	}
	return nil
}

// -----------------------------------------------------------------------------
// UDP SNMPv1 / SNMPv2c Server
// -----------------------------------------------------------------------------

type Server struct {
	host      string
	port      int
	community string
	store     *StateStore
	pidFile   string
	conn      net.PacketConn
	stopCh    chan struct{}
	stopped   sync.WaitGroup
}

func NewServer(host string, port int, community string, store *StateStore, pidFile string) (*Server, error) {
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("security violation: refusing to bind SNMP emulator to non-loopback host %q", host)
	}
	return &Server{
		host: host, port: port, community: community, store: store, pidFile: pidFile,
		stopCh: make(chan struct{}),
	}, nil
}

func (srv *Server) Start() error {
	addr := fmt.Sprintf("%s:%d", srv.host, srv.port)
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("failed to bind UDP %s: %w", addr, err)
	}
	srv.conn = conn
	if udpAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		srv.port = udpAddr.Port
	}
	if srv.pidFile != "" {
		if err := writePID(srv.pidFile); err != nil {
			_ = srv.conn.Close()
			return fmt.Errorf("failed to write PID file: %w", err)
		}
	}
	srv.stopped.Add(1)
	go srv.listenLoop()
	return nil
}

func (srv *Server) Port() int { return srv.port }

func (srv *Server) Stop() {
	select {
	case <-srv.stopCh:
		return
	default:
		close(srv.stopCh)
	}
	if srv.conn != nil {
		_ = srv.conn.Close()
	}
	srv.stopped.Wait()
	if srv.pidFile != "" {
		_ = os.Remove(srv.pidFile)
	}
}

func findExactPDU(mib []gosnmp.SnmpPDU, normOID string) *gosnmp.SnmpPDU {
	for i := range mib {
		if normalizeOID(mib[i].Name) == normOID {
			return &mib[i]
		}
	}
	return nil
}

func findNextPDU(mib []gosnmp.SnmpPDU, normOID string) *gosnmp.SnmpPDU {
	for i := range mib {
		if compareOIDs(normalizeOID(mib[i].Name), normOID) > 0 {
			return &mib[i]
		}
	}
	return nil
}

func (srv *Server) listenLoop() {
	defer srv.stopped.Done()
	buf := make([]byte, 8192)
	g := &gosnmp.GoSNMP{Version: gosnmp.Version2c}

	for {
		select {
		case <-srv.stopCh:
			return
		default:
		}

		_ = srv.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, remoteAddr, err := srv.conn.ReadFrom(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			select {
			case <-srv.stopCh:
				return
			default:
				continue
			}
		}

		srv.store.ReloadIfChanged()
		state := srv.store.GetState()
		if state.Offline {
			continue
		}

		packet, err := g.SnmpDecodePacket(buf[:n])
		if err != nil || packet.Community != srv.community {
			continue
		}
		if packet.Version != gosnmp.Version1 && packet.Version != gosnmp.Version2c {
			continue
		}
		if packet.Version == gosnmp.Version1 && packet.PDUType == gosnmp.GetBulkRequest {
			continue
		}
		if packet.PDUType != gosnmp.GetRequest &&
			packet.PDUType != gosnmp.GetNextRequest &&
			packet.PDUType != gosnmp.GetBulkRequest {
			continue
		}

		activeMIB := state.buildActiveMIB()
		resp := &gosnmp.SnmpPacket{
			Version:   packet.Version,
			Community: packet.Community,
			PDUType:   gosnmp.GetResponse,
			RequestID: packet.RequestID,
			Error:     gosnmp.NoError,
			Variables: make([]gosnmp.SnmpPDU, 0, len(packet.Variables)),
		}

		switch packet.PDUType {
		case gosnmp.GetRequest:
			for i, pdu := range packet.Variables {
				if found := findExactPDU(activeMIB, normalizeOID(pdu.Name)); found != nil {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{
						Name: pdu.Name, Type: found.Type, Value: found.Value,
					})
				} else if packet.Version == gosnmp.Version1 {
					if resp.Error == gosnmp.NoError {
						resp.Error = gosnmp.NoSuchName
						resp.ErrorIndex = uint8(i + 1)
					}
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.Null})
				} else {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.NoSuchInstance})
				}
			}

		case gosnmp.GetNextRequest:
			for i, pdu := range packet.Variables {
				if succ := findNextPDU(activeMIB, normalizeOID(pdu.Name)); succ != nil {
					resp.Variables = append(resp.Variables, *succ)
				} else if packet.Version == gosnmp.Version1 {
					if resp.Error == gosnmp.NoError {
						resp.Error = gosnmp.NoSuchName
						resp.ErrorIndex = uint8(i + 1)
					}
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.Null})
				} else {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.EndOfMibView})
				}
			}

		case gosnmp.GetBulkRequest:
			handleGetBulk(packet, activeMIB, resp)
		}

		outBytes, err := resp.MarshalMsg()
		if err != nil {
			continue
		}
		_, _ = srv.conn.WriteTo(outBytes, remoteAddr)
	}
}

func handleGetBulk(packet *gosnmp.SnmpPacket, activeMIB []gosnmp.SnmpPDU, resp *gosnmp.SnmpPacket) {
	const (
		maxBulkRepetitions       = 50
		maxBulkResponseVariables = 128
	)
	nr := int(packet.NonRepeaters)
	if nr < 0 {
		nr = 0
	}
	if nr > len(packet.Variables) {
		nr = len(packet.Variables)
	}
	maxRep := int(packet.MaxRepetitions)
	if maxRep < 0 {
		maxRep = 0
	}
	if maxRep > maxBulkRepetitions {
		maxRep = maxBulkRepetitions
	}

	for i := 0; i < nr && len(resp.Variables) < maxBulkResponseVariables; i++ {
		pdu := packet.Variables[i]
		if succ := findNextPDU(activeMIB, normalizeOID(pdu.Name)); succ != nil {
			resp.Variables = append(resp.Variables, *succ)
		} else {
			resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.EndOfMibView})
		}
	}

	repeaters := len(packet.Variables) - nr
	if repeaters <= 0 || maxRep == 0 {
		return
	}
	lastOIDs := make([]string, repeaters)
	for i := 0; i < repeaters; i++ {
		lastOIDs[i] = normalizeOID(packet.Variables[nr+i].Name)
	}
	for r := 0; r < maxRep && len(resp.Variables) < maxBulkResponseVariables; r++ {
		allEnd := true
		for i := 0; i < repeaters && len(resp.Variables) < maxBulkResponseVariables; i++ {
			if succ := findNextPDU(activeMIB, lastOIDs[i]); succ != nil {
				allEnd = false
				resp.Variables = append(resp.Variables, *succ)
				lastOIDs[i] = normalizeOID(succ.Name)
			} else {
				resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{
					Name: packet.Variables[nr+i].Name, Type: gosnmp.EndOfMibView,
				})
			}
		}
		if allEnd {
			break
		}
	}
}

func writePID(pidPath string) error {
	if err := os.MkdirAll(filepath.Dir(pidPath), 0755); err != nil {
		return err
	}
	return os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0644)
}

// -----------------------------------------------------------------------------
// CLI Helpers & Derived Inspection
// -----------------------------------------------------------------------------

func parseErrorFlag(name string) (int, byte, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "lowpaper", "low-paper", "low_paper":
		return 0, FlagLowPaper, true
	case "nopaper", "no-paper", "no_paper":
		return 0, FlagNoPaper, true
	case "lowtoner", "low-toner", "low_toner":
		return 0, FlagLowToner, true
	case "notoner", "no-toner", "no_toner":
		return 0, FlagNoToner, true
	case "dooropen", "door-open", "door_open", "coveropen", "cover-open", "cover_open":
		return 0, FlagDoorOpen, true
	case "jammed", "jam", "mediajam", "media-jam", "media_jam", "paperjam", "paper-jam", "paper_jam":
		return 0, FlagJammed, true
	case "offline":
		return 0, FlagOffline, true
	case "servicerequested", "service-requested", "service_requested":
		return 0, FlagServiceRequested, true
	case "inputtraymissing", "input-tray-missing", "input_tray_missing":
		return 1, FlagInputTrayMissing, true
	case "outputtraymissing", "output-tray-missing", "output_tray_missing":
		return 1, FlagOutputTrayMissing, true
	case "markersupplymissing", "marker-supply-missing", "marker_supply_missing":
		return 1, FlagMarkerSupplyMissing, true
	case "outputnearfull", "output-near-full", "output_near_full":
		return 1, FlagOutputNearFull, true
	case "outputfull", "output-full", "output_full":
		return 1, FlagOutputFull, true
	case "inputtrayempty", "input-tray-empty", "input_tray_empty":
		return 1, FlagInputTrayEmpty, true
	case "overduepreventmaint", "overdue-prevent-maint", "overdue_prevent_maint":
		return 1, FlagOverduePreventMaint, true
	default:
		return 0, 0, false
	}
}

func parseStatusString(s string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "other":
		return 1, nil
	case "unknown":
		return 2, nil
	case "idle", "ready":
		return 3, nil
	case "printing", "busy":
		return 4, nil
	case "warmup":
		return 5, nil
	case "error", "down", "stopped":
		return 1, nil
	default:
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > 7 {
			return 0, fmt.Errorf("invalid printer status %q", s)
		}
		return v, nil
	}
}

func parseTypedOIDSpec(spec string) (OIDEntry, error) {
	eq := strings.IndexByte(spec, '=')
	if eq <= 0 {
		return OIDEntry{}, fmt.Errorf("expected <oid>=<type>:<value>, got %q", spec)
	}
	oid := normalizeOID(spec[:eq])
	rest := spec[eq+1:]
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		return OIDEntry{}, fmt.Errorf("expected <oid>=<type>:<value>, got %q", spec)
	}
	typ := rest[:colon]
	valStr := rest[colon+1:]

	e := OIDEntry{OID: oid, Type: typ}
	switch typ {
	case TypeInteger:
		v, err := strconv.ParseInt(valStr, 10, 32)
		if err != nil {
			return OIDEntry{}, fmt.Errorf("invalid Integer %q: %w", valStr, err)
		}
		e.Value = int(v)
	case TypeCounter32, TypeTimeTicks:
		v, err := strconv.ParseUint(valStr, 10, 32)
		if err != nil {
			return OIDEntry{}, fmt.Errorf("invalid %s %q: %w", typ, valStr, err)
		}
		e.Value = uint32(v)
	case TypeOctetString:
		if strings.HasPrefix(valStr, "hex:") {
			e.Hex = strings.TrimPrefix(valStr, "hex:")
		} else {
			e.Value = valStr
		}
	case TypeObjectIdentifier, TypeIpAddress:
		e.Value = valStr
	default:
		return OIDEntry{}, fmt.Errorf("unsupported type %q", typ)
	}
	if _, err := validateAndNormalizeEntry(&e); err != nil {
		return OIDEntry{}, err
	}
	return e, nil
}

// DerivedSummary is emitted by `snmp_responder get -json` so shell callers do not
// duplicate error-bit decoding or read raw internal state schema fields.
type DerivedSummary struct {
	Profile         string     `json:"profile"`
	Offline         bool       `json:"offline"`
	HrPrinterStatus int        `json:"hr_printer_status"`
	ErrorByte0      byte       `json:"error_byte_0"`
	ErrorByte1      byte       `json:"error_byte_1"`
	ErrorFlags      []string   `json:"error_flags"`
	ActiveErrorBits string     `json:"active_error_bits"`
	Entries         []OIDEntry `json:"entries"`
}

func BuildDerivedSummary(s RuntimeState) DerivedSummary {
	b0, b1 := s.errorBytes()
	flags := decodeErrorFlags(b0, b1)
	if flags == nil {
		flags = []string{}
	}
	activeStr := "none"
	if len(flags) > 0 {
		activeStr = strings.Join(flags, ",")
	}
	stVal := 0
	if idx := s.firstIndexWithPrefix(oidHrPrinterStatusPrefix); idx != "" {
		if e := s.findEntry(oidHrPrinterStatusPrefix + idx); e != nil && !e.Omitted {
			if v, err := toInt32(e.Value); err == nil {
				stVal = v
			}
		}
	}
	return DerivedSummary{
		Profile:         s.Profile,
		Offline:         s.Offline,
		HrPrinterStatus: stVal,
		ErrorByte0:      b0,
		ErrorByte1:      b1,
		ErrorFlags:      flags,
		ActiveErrorBits: activeStr,
		Entries:         s.Entries,
	}
}

func formatStatusName(v int) string {
	switch v {
	case 1:
		return "OTHER"
	case 2:
		return "UNKNOWN"
	case 3:
		return "IDLE"
	case 4:
		return "PRINTING"
	case 5:
		return "WARMUP"
	default:
		return "OTHER"
	}
}

func printState(state RuntimeState, w io.Writer) {
	sum := BuildDerivedSummary(state)
	fmt.Fprintf(w, "SNMP Emulator State (profile=%s):\n", sum.Profile)
	fmt.Fprintf(w, "  Offline:     %v\n", sum.Offline)
	fmt.Fprintf(w, "  Status:      %s (%d)\n", formatStatusName(sum.HrPrinterStatus), sum.HrPrinterStatus)
	fmt.Fprintf(w, "  ErrorBytes:  [0x%02x, 0x%02x] (%s)\n", sum.ErrorByte0, sum.ErrorByte1, sum.ActiveErrorBits)
	if e := state.findEntry(oidSysDescr); e != nil {
		fmt.Fprintf(w, "  SysDescr:    %v\n", e.Value)
	}
	if e := state.findEntry(oidSysObjectID); e != nil {
		fmt.Fprintf(w, "  SysObjectID: %v\n", e.Value)
	}
	if e := state.findEntry(oidSysUpTime); e != nil {
		fmt.Fprintf(w, "  SysUpTime:   %v\n", e.Value)
	}
	if mIdx := state.firstIndexWithPrefix(oidPrtMarkerLifePrefix); mIdx != "" {
		if e := state.findEntry(oidPrtMarkerLifePrefix + mIdx); e != nil {
			fmt.Fprintf(w, "  Marker[%s]:  life=%v omitted=%v\n", mIdx, e.Value, e.Omitted)
		}
	}
	for _, e := range state.Entries {
		if strings.HasPrefix(e.OID, oidPrtSupplyLevelPrefix) {
			idx := strings.TrimPrefix(e.OID, oidPrtSupplyLevelPrefix)
			maxV := any("?")
			if m := state.findEntry(oidPrtSupplyMaxPrefix + idx); m != nil {
				maxV = m.Value
			}
			fmt.Fprintf(w, "  Supply[%s]:  level=%v/%v omitted=%v\n", idx, e.Value, maxV, e.Omitted)
		}
	}
}

// -----------------------------------------------------------------------------
// CLI Entry Points
// -----------------------------------------------------------------------------

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <serve|get|set|reset> [options]\n", os.Args[0])
		os.Exit(1)
	}
	switch os.Args[1] {
	case "serve":
		cmdServe(os.Args[2:])
	case "get":
		cmdGet(os.Args[2:])
	case "set":
		cmdSet(os.Args[2:])
	case "reset":
		cmdReset(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q\n", os.Args[1])
		os.Exit(1)
	}
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("host", "127.0.0.1", "Host/interface to bind (must be loopback)")
	port := fs.Int("port", 1161, "UDP port to listen on (0 for dynamic port)")
	community := fs.String("community", "public", "SNMP community string")
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	pidFile := fs.String("pid", "snmp_responder.pid", "Path to PID file")
	portFile := fs.String("port-file", "", "Optional path to write assigned port number")
	profile := fs.String("profile", "", "Printer profile (generic, hp-1020w)")
	_ = fs.Parse(args)

	if !isLoopbackHost(*host) {
		log.Fatalf("Safety violation: refusing to bind to non-loopback host '%s'", *host)
	}
	store, err := NewStateStore(*stateFile, *profile)
	if err != nil {
		log.Fatalf("Failed to initialize state store: %v", err)
	}
	srv, err := NewServer(*host, *port, *community, store, *pidFile)
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}
	if err := srv.Start(); err != nil {
		log.Fatalf("Failed to start SNMP responder: %v", err)
	}
	if *portFile != "" {
		_ = os.WriteFile(*portFile, []byte(fmt.Sprintf("%d\n", srv.Port())), 0644)
	}
	log.Printf("SNMPv1/v2c printer emulator running on %s:%d (profile: %s, community: %s)", *host, srv.Port(), store.GetState().Profile, *community)

	sigCh := make(chan os.Signal, 1)
	signal.Ignore(syscall.SIGHUP)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("Received signal %s, shutting down SNMP responder...", sig)
	srv.Stop()
	if *portFile != "" {
		_ = os.Remove(*portFile)
	}
}

func cmdGet(args []string) {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", "", "Expected printer profile")
	jsonOutput := fs.Bool("json", false, "Output derived JSON summary")
	_ = fs.Parse(args)

	store, err := NewStateStore(*stateFile, *profile)
	if err != nil {
		log.Fatalf("Failed to read state: %v", err)
	}
	state := store.GetState()
	if *jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(BuildDerivedSummary(state))
		return
	}
	printState(state, os.Stdout)
}

func cmdSet(args []string) {
	fs := flag.NewFlagSet("set", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", "", "Expected printer profile")
	status := fs.String("status", "", "Printer status (idle, printing, warmup, error, offline, unknown or 1-7)")
	setError := fs.String("set-error", "", "Comma-separated error flag(s) to activate")
	clearError := fs.String("clear-error", "", "Comma-separated error flag(s) to clear")
	clearAllErrors := fs.Bool("clear-all-errors", false, "Clear all active error flags")
	errorByte0 := fs.String("error-byte0", "", "Raw byte 0 value (hex 0x.. or int)")
	errorByte1 := fs.String("error-byte1", "", "Raw byte 1 value (hex 0x.. or int)")
	counter := fs.Int64("counter", -1, "Set marker life counter")
	counterInc := fs.Int64("counter-inc", 0, "Increment marker life counter")
	tonerLevel := fs.Int("toner-level", -999, "Toner level")
	tonerMax := fs.Int("toner-max", -999, "Toner max capacity")
	drumLevel := fs.Int("drum-level", -999, "Drum/OPC level")
	drumMax := fs.Int("drum-max", -999, "Drum/OPC max capacity")
	omitOID := fs.String("omit-oid", "", "OID to omit")
	unomitOID := fs.String("unomit-oid", "", "OID to restore")
	clearOmitted := fs.Bool("clear-omitted", false, "Restore all omitted OIDs")
	sysDescr := fs.String("sys-descr", "", "Set sysDescr value")
	sysObjectID := fs.String("sys-object-id", "", "Set sysObjectID value")
	printerName := fs.String("printer-name", "", "Set prtGeneralPrinterName value")
	printerIndex := fs.String("printer-index", "", "Re-index hrPrinter/prtGeneral entries (e.g. 2)")
	markerIndex := fs.String("marker-index", "", "Re-index prtMarker entries (e.g. 2.1)")
	markerUnit := fs.Int("marker-unit", -1, "Set primary marker counter unit")
	markerOmitLife := fs.String("marker-omit-life", "", "Omit marker life count OID (true/false)")
	supplyIndex := fs.String("supply-index", "", "Re-index primary toner supply (e.g. 2.1)")
	drumIndex := fs.String("drum-index", "", "Re-index OPC/drum supply (e.g. 2.2)")
	clearSupplies := fs.Bool("clear-supplies", false, "Omit all supply OIDs")
	restoreSupplies := fs.Bool("restore-supplies", false, "Restore all supply OIDs")
	coverIndex := fs.String("cover-index", "", "Re-index prtCover entries (e.g. 2.1)")
	coverStatus := fs.Int("cover-status", -1, "Set cover status (3=coverOpen, 4=coverClosed)")
	uptime := fs.Int64("uptime", -1, "Set sysUpTime in 10ms ticks")
	restart := fs.Bool("restart", false, "Simulate printer restart (resets sysUpTime to 0)")
	offline := fs.String("offline", "", "Simulate communication loss (true/false)")
	setOID := fs.String("set-oid", "", "Generic typed OID mutation: <oid>=<type>:<value>")
	_ = fs.Parse(args)

	store, err := NewStateStore(*stateFile, *profile)
	if err != nil {
		log.Fatalf("Failed to load state: %v", err)
	}

	err = store.UpdateState(func(s *RuntimeState) error {
		if *status != "" {
			st, err := parseStatusString(*status)
			if err != nil {
				return err
			}
			idx := s.firstIndexWithPrefix(oidHrPrinterStatusPrefix)
			if idx == "" {
				idx = "1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidHrPrinterStatusPrefix + idx, Type: TypeInteger, Value: st}); err != nil {
				return err
			}
		}

		if *clearAllErrors || *setError != "" || *clearError != "" || *errorByte0 != "" || *errorByte1 != "" {
			b0, b1 := s.errorBytes()
			forceTwo := false
			if *clearAllErrors {
				b0, b1 = 0, 0
			}
			if *setError != "" {
				for _, item := range strings.Split(*setError, ",") {
					bIdx, mask, ok := parseErrorFlag(item)
					if !ok {
						return fmt.Errorf("unknown error flag %q", item)
					}
					if bIdx == 0 {
						b0 |= mask
					} else {
						b1 |= mask
						forceTwo = true
					}
				}
			}
			if *clearError != "" {
				for _, item := range strings.Split(*clearError, ",") {
					bIdx, mask, ok := parseErrorFlag(item)
					if !ok {
						return fmt.Errorf("unknown error flag %q", item)
					}
					if bIdx == 0 {
						b0 &^= mask
					} else {
						b1 &^= mask
					}
				}
			}
			if *errorByte0 != "" {
				v, err := parseByteArg(*errorByte0)
				if err != nil {
					return fmt.Errorf("invalid error-byte0: %w", err)
				}
				b0 = v
			}
			if *errorByte1 != "" {
				v, err := parseByteArg(*errorByte1)
				if err != nil {
					return fmt.Errorf("invalid error-byte1: %w", err)
				}
				b1 = v
				forceTwo = true
			}
			if err := s.writeErrorBytes(b0, b1, forceTwo); err != nil {
				return err
			}
		}

		if *counter >= 0 {
			mIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if mIdx == "" {
				mIdx = "1.1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtMarkerLifePrefix + mIdx, Type: TypeCounter32, Value: uint32(*counter)}); err != nil {
				return err
			}
		}
		if *counterInc > 0 {
			mIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if mIdx == "" {
				mIdx = "1.1"
			}
			var cur uint32
			if e := s.findEntry(oidPrtMarkerLifePrefix + mIdx); e != nil {
				if v, err := toUint32(e.Value); err == nil {
					cur = v
				}
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtMarkerLifePrefix + mIdx, Type: TypeCounter32, Value: cur + uint32(*counterInc)}); err != nil {
				return err
			}
		}

		if *tonerLevel != -999 || *tonerMax != -999 {
			tIdx := s.supplyIndexByType(3)
			if tIdx == "" {
				return fmt.Errorf("no toner supply (type 3) present in profile")
			}
			if *tonerLevel != -999 {
				if err := s.upsertEntry(OIDEntry{OID: oidPrtSupplyLevelPrefix + tIdx, Type: TypeInteger, Value: *tonerLevel}); err != nil {
					return err
				}
			}
			if *tonerMax != -999 {
				if err := s.upsertEntry(OIDEntry{OID: oidPrtSupplyMaxPrefix + tIdx, Type: TypeInteger, Value: *tonerMax}); err != nil {
					return err
				}
			}
		}

		if *drumLevel != -999 || *drumMax != -999 {
			dIdx := s.supplyIndexByType(9, 15)
			if dIdx == "" {
				return fmt.Errorf("no OPC/drum supply (type 9/15) present in profile")
			}
			if *drumLevel != -999 {
				if err := s.upsertEntry(OIDEntry{OID: oidPrtSupplyLevelPrefix + dIdx, Type: TypeInteger, Value: *drumLevel}); err != nil {
					return err
				}
			}
			if *drumMax != -999 {
				if err := s.upsertEntry(OIDEntry{OID: oidPrtSupplyMaxPrefix + dIdx, Type: TypeInteger, Value: *drumMax}); err != nil {
					return err
				}
			}
		}

		if *clearOmitted {
			for i := range s.Entries {
				s.Entries[i].Omitted = false
			}
		}
		if *omitOID != "" {
			norm := normalizeOID(*omitOID)
			if e := s.findEntry(norm); e != nil {
				e.Omitted = true
			}
		}
		if *unomitOID != "" {
			norm := normalizeOID(*unomitOID)
			if e := s.findEntry(norm); e != nil {
				e.Omitted = false
			}
		}

		if *sysDescr != "" {
			if err := s.upsertEntry(OIDEntry{OID: oidSysDescr, Type: TypeOctetString, Value: *sysDescr}); err != nil {
				return err
			}
		}
		if *sysObjectID != "" {
			if err := s.upsertEntry(OIDEntry{OID: oidSysObjectID, Type: TypeObjectIdentifier, Value: *sysObjectID}); err != nil {
				return err
			}
		}
		if *printerName != "" {
			idx := s.firstIndexWithPrefix(oidPrtGeneralNamePrefix)
			if idx == "" {
				idx = "1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtGeneralNamePrefix + idx, Type: TypeOctetString, Value: *printerName}); err != nil {
				return err
			}
		}

		if *printerIndex != "" {
			oldIdx := s.firstIndexWithPrefix(oidHrPrinterStatusPrefix)
			if err := s.reindexColumnPrefix([]string{oidSubtreeHRPrinter + ".", oidSubtreePrtGeneral + "."}, oldIdx, *printerIndex); err != nil {
				return err
			}
		}
		if *markerIndex != "" {
			oldIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtMarker + "."}, oldIdx, *markerIndex); err != nil {
				return err
			}
		}
		if *markerUnit >= 0 {
			mIdx := s.firstIndexWithPrefix(oidPrtMarkerUnitPrefix)
			if mIdx == "" {
				mIdx = "1.1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtMarkerUnitPrefix + mIdx, Type: TypeInteger, Value: *markerUnit}); err != nil {
				return err
			}
		}
		if *markerOmitLife != "" {
			omit := strings.EqualFold(*markerOmitLife, "true") || *markerOmitLife == "1"
			mIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if mIdx != "" {
				if e := s.findEntry(oidPrtMarkerLifePrefix + mIdx); e != nil {
					e.Omitted = omit
				}
			}
		}
		if *clearSupplies {
			for i := range s.Entries {
				if strings.HasPrefix(s.Entries[i].OID, oidSubtreePrtSupplies+".") {
					s.Entries[i].Omitted = true
				}
			}
		}
		if *restoreSupplies {
			for i := range s.Entries {
				if strings.HasPrefix(s.Entries[i].OID, oidSubtreePrtSupplies+".") {
					s.Entries[i].Omitted = false
				}
			}
		}
		if *supplyIndex != "" {
			oldIdx := s.supplyIndexByType(3)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtSupplies + "."}, oldIdx, *supplyIndex); err != nil {
				return err
			}
		}
		if *drumIndex != "" {
			oldIdx := s.supplyIndexByType(9, 15)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtSupplies + "."}, oldIdx, *drumIndex); err != nil {
				return err
			}
		}
		if *coverIndex != "" {
			oldIdx := s.firstIndexWithPrefix(oidPrtCoverStatusPrefix)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtCover + "."}, oldIdx, *coverIndex); err != nil {
				return err
			}
		}
		if *coverStatus >= 0 {
			cIdx := s.firstIndexWithPrefix(oidPrtCoverStatusPrefix)
			if cIdx == "" {
				cIdx = "1.1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtCoverStatusPrefix + cIdx, Type: TypeInteger, Value: *coverStatus}); err != nil {
				return err
			}
		}
		if *uptime >= 0 {
			if err := s.upsertEntry(OIDEntry{OID: oidSysUpTime, Type: TypeTimeTicks, Value: uint32(*uptime)}); err != nil {
				return err
			}
		} else if *restart {
			if err := s.upsertEntry(OIDEntry{OID: oidSysUpTime, Type: TypeTimeTicks, Value: uint32(0)}); err != nil {
				return err
			}
		}
		if *offline != "" {
			s.Offline = strings.EqualFold(*offline, "true") || *offline == "1"
		}
		if *setOID != "" {
			entry, err := parseTypedOIDSpec(*setOID)
			if err != nil {
				return err
			}
			if err := s.upsertEntry(entry); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Fatalf("Failed to update state: %v", err)
	}
	printState(store.GetState(), os.Stdout)
}

func parseByteArg(s string) (byte, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseUint(s[2:], 16, 8)
		return byte(v), err
	}
	v, err := strconv.ParseUint(s, 10, 8)
	return byte(v), err
}

func cmdReset(args []string) {
	fs := flag.NewFlagSet("reset", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", "", "Profile to reset to (defaults to existing state's profile or generic)")
	_ = fs.Parse(args)

	targetProfile := *profile
	if targetProfile == "" {
		if existing, err := NewStateStore(*stateFile, ""); err == nil {
			targetProfile = existing.GetState().Profile
		} else if os.IsNotExist(err) {
			targetProfile = ProfileGeneric
		} else {
			log.Fatalf("Failed to read state store: %v", err)
		}
	}

	fresh, err := LoadProfile(targetProfile)
	if err != nil {
		log.Fatalf("Failed to load profile %q: %v", targetProfile, err)
	}
	store := &StateStore{path: *stateFile}
	err = store.withFileLock(func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.state = fresh
		return store.saveLocked()
	})
	if err != nil {
		log.Fatalf("Failed to reset state: %v", err)
	}
	fmt.Printf("State reset to immutable profile %q.\n", fresh.Profile)
	printState(store.GetState(), os.Stdout)
}
