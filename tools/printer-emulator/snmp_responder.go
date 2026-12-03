package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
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
	oidPrtInputDimUnit             = "1.3.6.1.2.1.43.8.2.1.8.1.1"
	oidPrtInputMaxCapacity         = "1.3.6.1.2.1.43.8.2.1.9.1.1"
	oidPrtInputCurrentLevel        = "1.3.6.1.2.1.43.8.2.1.10.1.1"
	oidPrtMarkerCounterUnit        = "1.3.6.1.2.1.43.10.2.1.3.1.1"
	oidSubtreePrtSupplies          = "1.3.6.1.2.1.43.11.1.1"
	oidPrtSupplyTypePrefix         = "1.3.6.1.2.1.43.11.1.1.5."
	oidPrtSupplyMaxPrefix          = "1.3.6.1.2.1.43.11.1.1.8."
	oidPrtSupplyLevelPrefix        = "1.3.6.1.2.1.43.11.1.1.9."
	oidSubtreePrtAlert             = "1.3.6.1.2.1.43.18.1.1"
	oidHrDeviceStatusPrefix        = "1.3.6.1.2.1.25.3.2.1.5."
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
	if norm, _, err := parseAndNormalizeOID(oid); err == nil {
		return norm
	}
	return strings.TrimPrefix(strings.TrimSpace(oid), ".")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func compareOIDs(oidA, oidB string) int {
	_, a, errA := parseAndNormalizeOID(oidA)
	_, b, errB := parseAndNormalizeOID(oidB)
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
			// Preserve omission state when updating an existing entry value.
			entry.Omitted = s.Entries[i].Omitted
			s.Entries[i] = entry
			return nil
		}
	}
	s.Entries = append(s.Entries, entry)
	return nil
}

var hpPaperEmptyAlertEntries = []OIDEntry{
	{OID: "1.3.6.1.2.1.43.18.1.1.2.1.10", Type: TypeInteger, Value: 3},
	{OID: "1.3.6.1.2.1.43.18.1.1.3.1.10", Type: TypeInteger, Value: 3},
	{OID: "1.3.6.1.2.1.43.18.1.1.4.1.10", Type: TypeInteger, Value: 8},
	{OID: "1.3.6.1.2.1.43.18.1.1.5.1.10", Type: TypeInteger, Value: 3},
	{OID: "1.3.6.1.2.1.43.18.1.1.6.1.10", Type: TypeInteger, Value: 41900},
	{OID: "1.3.6.1.2.1.43.18.1.1.7.1.10", Type: TypeInteger, Value: 801},
	{OID: "1.3.6.1.2.1.43.18.1.1.8.1.10", Type: TypeOctetString, Value: "TRAY EMPTY"},
	{OID: "1.3.6.1.2.1.43.18.1.1.9.1.10", Type: TypeInteger, Value: 0},
}

// syncHPPaperEmptyAlert keeps the canonical HP 1.10 prtAlertTable row ("TRAY EMPTY", code 801)
// synchronized with the active paper-empty condition. It establishes the row when valid
// evidence confirms paper depletion, removes it only when valid positive inventory and
// valid error flags confirm recovery, and preserves the existing alert state otherwise.
func (s *RuntimeState) syncHPPaperEmptyAlert() error {
	if s.Profile != ProfileHP1020W {
		return nil
	}
	b0, b1, flagsValid := s.errorBytes()
	paperEmptyFlagActive := flagsValid && ((b0&FlagNoPaper) != 0 || (b1&FlagInputTrayEmpty) != 0)

	paperZero := false
	paperPositiveValid := false
	if curEntry := s.findEntry(oidPrtInputCurrentLevel); curEntry != nil && !curEntry.Omitted && curEntry.Type == TypeInteger {
		if val, err := toInt32(curEntry.Value); err == nil {
			if val == 0 {
				paperZero = true
			} else if val > 0 {
				paperPositiveValid = true
			}
		}
	}

	if paperEmptyFlagActive || paperZero {
		for _, entry := range hpPaperEmptyAlertEntries {
			if err := s.upsertEntry(entry); err != nil {
				return err
			}
		}
		return nil
	}

	if !(flagsValid && paperPositiveValid) {
		return nil
	}

	filtered := s.Entries[:0]
	for _, entry := range s.Entries {
		isHPPaperAlertOID := false
		for _, target := range hpPaperEmptyAlertEntries {
			if entry.OID == target.OID {
				isHPPaperAlertOID = true
				break
			}
		}
		if !isHPPaperAlertOID {
			filtered = append(filtered, entry)
		}
	}
	s.Entries = filtered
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

func validateIndexArcs(idx string, expectedArcs int) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(idx), ".")
	if trimmed == "" {
		return "", fmt.Errorf("empty index")
	}
	segs := strings.Split(trimmed, ".")
	if len(segs) != expectedArcs {
		return "", fmt.Errorf("index %q must have %d arc(s), got %d", idx, expectedArcs, len(segs))
	}
	normSegs := make([]string, len(segs))
	for i, s := range segs {
		if s == "" {
			return "", fmt.Errorf("empty arc in index %q", idx)
		}
		for j := 0; j < len(s); j++ {
			if s[j] < '0' || s[j] > '9' {
				return "", fmt.Errorf("invalid character in index %q", idx)
			}
		}
		v, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return "", fmt.Errorf("invalid arc in index %q: %w", idx, err)
		}
		normSegs[i] = strconv.FormatUint(v, 10)
	}
	return strings.Join(normSegs, "."), nil
}

func (s *RuntimeState) reindexColumnPrefix(colPrefixes []string, oldIdx, newIdx string, expectedArcs int) error {
	normNew, err := validateIndexArcs(newIdx, expectedArcs)
	if err != nil {
		return err
	}
	if oldIdx == "" || oldIdx == normNew {
		return nil
	}
	for i := range s.Entries {
		for _, p := range colPrefixes {
			if strings.HasPrefix(s.Entries[i].OID, p) && strings.HasSuffix(s.Entries[i].OID, "."+oldIdx) {
				rem := strings.TrimPrefix(s.Entries[i].OID, p)
				if dot := strings.IndexByte(rem, '.'); dot > 0 && rem[dot+1:] == oldIdx {
					s.Entries[i].OID = p + rem[:dot+1] + normNew
				}
			}
		}
	}
	return nil
}

func (s RuntimeState) errorBytes() (byte, byte, bool) {
	idx := s.firstIndexWithPrefix(oidHrPrinterErrorPrefix)
	if idx == "" {
		return 0, 0, false
	}
	e := s.findEntry(oidHrPrinterErrorPrefix + idx)
	if e == nil || e.Omitted || e.Type != TypeOctetString {
		return 0, 0, false
	}
	b, err := e.OctetBytes()
	if err != nil || len(b) == 0 {
		return 0, 0, false
	}
	var b0, b1 byte
	b0 = b[0]
	if len(b) > 1 {
		b1 = b[1]
	}
	return b0, b1, true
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
	mu       sync.RWMutex
	path     string
	state    RuntimeState
	lastHash [32]byte
	loadErr  error
}

func NewStateStore(path, expectedProfile string) (*StateStore, error) {
	store := &StateStore{path: path}
	if err := store.loadOrInit(expectedProfile); err != nil {
		return nil, err
	}
	return store, nil
}

// OpenExistingStateStore opens and validates an existing runtime state file
// strictly read-only. It never creates, initializes, or modifies disk state.
func OpenExistingStateStore(path, expectedProfile string) (*StateStore, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("malformed state JSON in %q: %w", path, err)
	}
	if err := st.NormalizeAndValidate(); err != nil {
		return nil, fmt.Errorf("invalid state in %q: %w", path, err)
	}
	if expectedProfile != "" && st.Profile != expectedProfile {
		return nil, fmt.Errorf("profile mismatch: state file %q uses %q, requested %q", path, st.Profile, expectedProfile)
	}
	return &StateStore{path: path, state: st, lastHash: sum}, nil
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

func (s *StateStore) loadFromDiskLocked(expectedProfile string) (RuntimeState, [32]byte, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return RuntimeState{}, [32]byte{}, err
	}
	sum := sha256.Sum256(raw)
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return RuntimeState{}, [32]byte{}, fmt.Errorf("malformed state JSON in %q: %w", s.path, err)
	}
	if err := st.NormalizeAndValidate(); err != nil {
		return RuntimeState{}, [32]byte{}, fmt.Errorf("invalid state in %q: %w", s.path, err)
	}
	if expectedProfile != "" && st.Profile != expectedProfile {
		return RuntimeState{}, [32]byte{}, fmt.Errorf("profile mismatch: state file %q uses %q, requested %q (use reset -profile %s to switch)", s.path, st.Profile, expectedProfile, expectedProfile)
	}
	return st, sum, nil
}

func (s *StateStore) loadOrInit(expectedProfile string) error {
	return s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		st, sum, err := s.loadFromDiskLocked(expectedProfile)
		if err == nil {
			s.state = st
			s.lastHash = sum
			s.loadErr = nil
			return nil
		}
		if !os.IsNotExist(err) {
			s.loadErr = err
			return err
		}

		initState, err := LoadProfile(expectedProfile)
		if err != nil {
			return err
		}
		s.state = initState
		s.loadErr = nil
		return s.saveLocked()
	})
}

func (s *StateStore) ReloadIfChanged() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		s.mu.Lock()
		s.loadErr = err
		s.mu.Unlock()
		return
	}
	sum := sha256.Sum256(raw)
	s.mu.RLock()
	unchanged := sum == s.lastHash && s.loadErr == nil
	s.mu.RUnlock()
	if unchanged {
		return
	}

	if lockErr := s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		st, diskSum, err := s.loadFromDiskLocked("")
		if err != nil {
			s.loadErr = err
			return err
		}
		s.state = st
		s.lastHash = diskSum
		s.loadErr = nil
		return nil
	}); lockErr != nil {
		s.mu.Lock()
		s.loadErr = lockErr
		s.mu.Unlock()
	}
}

func (s *StateStore) GetState() RuntimeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Clone()
}

func (s *StateStore) GetStateChecked() (RuntimeState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.loadErr != nil {
		return RuntimeState{}, s.loadErr
	}
	return s.state.Clone(), nil
}

func (s *StateStore) UpdateState(fn func(*RuntimeState) error) error {
	return s.UpdateStateForProfile("", fn)
}

func (s *StateStore) UpdateExistingStateForProfile(expectedProfile string, fn func(*RuntimeState) error) error {
	return s.updateStateWithLock(expectedProfile, false, fn)
}

func (s *StateStore) UpdateStateForProfile(expectedProfile string, fn func(*RuntimeState) error) error {
	return s.updateStateWithLock(expectedProfile, true, fn)
}

func (s *StateStore) updateStateWithLock(expectedProfile string, allowInit bool, fn func(*RuntimeState) error) error {
	return s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		if st, sum, err := s.loadFromDiskLocked(expectedProfile); err == nil {
			s.state = st
			s.lastHash = sum
			s.loadErr = nil
		} else if !allowInit || !os.IsNotExist(err) {
			s.loadErr = err
			return err
		} else {
			initState, initErr := LoadProfile(expectedProfile)
			if initErr != nil {
				return initErr
			}
			s.state = initState
			s.loadErr = nil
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

func (s *StateStore) Reset(requestedProfile string) (RuntimeState, error) {
	var result RuntimeState
	err := s.withFileLock(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()

		targetProfile := requestedProfile
		if targetProfile == "" {
			if st, _, err := s.loadFromDiskLocked(""); err == nil {
				targetProfile = st.Profile
			} else if os.IsNotExist(err) {
				targetProfile = ProfileGeneric
			} else {
				return err
			}
		}
		fresh, err := LoadProfile(targetProfile)
		if err != nil {
			return err
		}
		s.state = fresh
		s.loadErr = nil
		if err := s.saveLocked(); err != nil {
			return err
		}
		result = s.state.Clone()
		return nil
	})
	return result, err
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
	s.lastHash = sha256.Sum256(data)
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

var knownStandardTables = []struct {
	entryPrefix string
	indexArcs   int
}{
	{"1.3.6.1.2.1.1.9.1.", 1},  // sysORTable
	{"1.3.6.1.2.1.25.3.2.1.", 1}, // hrDeviceTable
	{"1.3.6.1.2.1.25.3.5.1.", 1}, // hrPrinterTable
	{"1.3.6.1.2.1.43.5.1.1.", 1}, // prtGeneralTable
	{"1.3.6.1.2.1.43.5.2.1.", 2}, // prtStorageRefTable
	{"1.3.6.1.2.1.43.5.3.1.", 2}, // prtDeviceRefTable
	{"1.3.6.1.2.1.43.6.1.1.", 2}, // prtCoverTable
	{"1.3.6.1.2.1.43.7.1.1.", 2}, // prtLocalizationTable
	{"1.3.6.1.2.1.43.8.2.1.", 2}, // prtInputTable
	{"1.3.6.1.2.1.43.9.2.1.", 2}, // prtOutputTable
	{"1.3.6.1.2.1.43.10.2.1.", 2}, // prtMarkerTable
	{"1.3.6.1.2.1.43.11.1.1.", 2}, // prtMarkerSuppliesTable
	{"1.3.6.1.2.1.43.12.1.1.", 2}, // prtMarkerColorantTable
	{"1.3.6.1.2.1.43.13.4.1.", 2}, // prtMediaPathTable
	{"1.3.6.1.2.1.43.15.1.1.", 2}, // prtInterpreterTable
	{"1.3.6.1.2.1.43.18.1.1.", 2}, // prtAlertTable
}

// isKnownObjectInState reports whether normOID identifies a known object in the
// loaded profile/state (returning NoSuchInstance instead of NoSuchObject):
//   - An exact match (e.g. an explicitly omitted captured OID),
//   - A scalar instance mismatch for a captured ".0" scalar (e.g. ".1" instead of ".0"), or
//   - An instance under an exact standard table column prefix present in the profile.
// Capture-only profiles cannot enumerate MIB columns absent from the physical
// walk, nor unknown enterprise OIDs; those return NoSuchObject.
func isKnownObjectInState(state RuntimeState, normOID string) bool {
	for _, e := range state.Entries {
		if e.OID == normOID {
			return true
		}
		// Standard table column prefix with exact index arc count
		matchedTable := false
		for _, tbl := range knownStandardTables {
			if !strings.HasPrefix(e.OID, tbl.entryPrefix) {
				continue
			}
			matchedTable = true
			rem := strings.TrimPrefix(e.OID, tbl.entryPrefix)
			colDot := strings.IndexByte(rem, '.')
			if colDot <= 0 {
				break
			}
			colPrefix := tbl.entryPrefix + rem[:colDot+1]
			if strings.HasPrefix(normOID, colPrefix) {
				reqIdx := strings.TrimPrefix(normOID, colPrefix)
				if _, err := validateIndexArcs(reqIdx, tbl.indexArcs); err == nil {
					return true
				}
			}
			break
		}
		if matchedTable {
			continue
		}
		// Scalar ".0" object: e.g. 1.3.6.1.2.1.1.1.0 -> base "1.3.6.1.2.1.1.1."
		if strings.HasSuffix(e.OID, ".0") {
			base := strings.TrimSuffix(e.OID, "0")
			if strings.HasPrefix(normOID, base) {
				reqIdx := strings.TrimPrefix(normOID, base)
				if _, err := validateIndexArcs(reqIdx, 1); err == nil {
					return true
				}
			}
		}
	}
	return false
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
		state, stateErr := srv.store.GetStateChecked()
		if stateErr != nil {
			log.Printf("SNMP fail-closed: invalid or missing runtime state: %v", stateErr)
			continue
		}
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
				normReq := normalizeOID(pdu.Name)
				if found := findExactPDU(activeMIB, normReq); found != nil {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{
						Name: pdu.Name, Type: found.Type, Value: found.Value,
					})
				} else if packet.Version == gosnmp.Version1 {
					if resp.Error == gosnmp.NoError {
						resp.Error = gosnmp.NoSuchName
						resp.ErrorIndex = uint8(i + 1)
					}
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.Null})
				} else if isKnownObjectInState(state, normReq) {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.NoSuchInstance})
				} else {
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: pdu.Name, Type: gosnmp.NoSuchObject})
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

		// Per RFC 1157, when an SNMPv1 GetResponse carries a non-zero error-status,
		// preserve the original request variable bindings.
		if packet.Version == gosnmp.Version1 && resp.Error != gosnmp.NoError {
			origVars := make([]gosnmp.SnmpPDU, len(packet.Variables))
			for i, v := range packet.Variables {
				origVars[i] = gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.Null, Value: nil}
			}
			resp.Variables = origVars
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
					Name: "." + lastOIDs[i], Type: gosnmp.EndOfMibView,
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
	case "idle":
		return 3, nil
	case "printing":
		return 4, nil
	case "warmup":
		return 5, nil
	default:
		v, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || v < 1 || v > 5 {
			return 0, fmt.Errorf("invalid hrPrinterStatus %q (must be 1..5 or other|unknown|idle|printing|warmup)", s)
		}
		return v, nil
	}
}

func parseStrictBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q (expected true/false/1/0)", s)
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
	Profile           string     `json:"profile"`
	Offline           bool       `json:"offline"`
	HrPrinterStatus   int        `json:"hr_printer_status"`
	ErrorStatePresent bool       `json:"error_state_present"`
	ErrorByte0        byte       `json:"error_byte_0"`
	ErrorByte1        byte       `json:"error_byte_1"`
	ErrorFlags        []string   `json:"error_flags"`
	ActiveErrorBits   string     `json:"active_error_bits"`
	Entries           []OIDEntry `json:"entries"`
}

func BuildDerivedSummary(s RuntimeState) DerivedSummary {
	b0, b1, errPresent := s.errorBytes()
	flags := decodeErrorFlags(b0, b1)
	if flags == nil {
		flags = []string{}
	}
	activeStr := "none"
	if !errPresent {
		activeStr = "missing"
	} else if len(flags) > 0 {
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
		Profile:           s.Profile,
		Offline:           s.Offline,
		HrPrinterStatus:   stVal,
		ErrorStatePresent: errPresent,
		ErrorByte0:        b0,
		ErrorByte1:        b1,
		ErrorFlags:        flags,
		ActiveErrorBits:   activeStr,
		Entries:           s.Entries,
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
		fmt.Fprintf(os.Stderr, "Usage: %s <serve|get|set|reset|commit-impression> [options]\n", os.Args[0])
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
	case "commit-impression":
		cmdCommitImpression(os.Args[2:])
	case "finish-execution":
		cmdFinishExecution(os.Args[2:])
	case "check-execution-ready":
		cmdCheckExecutionReady(os.Args[2:])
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

	store, err := OpenExistingStateStore(*stateFile, *profile)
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
	status := fs.String("status", "", "hrPrinterStatus (other, unknown, idle, printing, warmup, or 1-5)")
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
	paperLevel := fs.Int("paper-level", -999, "Synthetic paper tray level (0..max capacity)")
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
	coverStatus := fs.Int("cover-status", -1, "Set cover status (3=coverOpen, 4=coverClosed, 5=interlockOpen)")
	deviceStatus := fs.Int("device-status", -1, "Set hrDeviceStatus (1=unknown, 2=running, 3=warning, 4=testing, 5=down)")
	uptime := fs.Int64("uptime", -1, "Set sysUpTime in 10ms ticks")
	restart := fs.Bool("restart", false, "Simulate printer restart (resets sysUpTime to 0)")
	offline := fs.String("offline", "", "Simulate communication loss (true/false)")
	setOID := fs.String("set-oid", "", "Generic typed OID mutation: <oid>=<type>:<value>")
	_ = fs.Parse(args)
	provided := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		provided[f.Name] = true
	})

	store, err := NewStateStore(*stateFile, *profile)
	if err != nil {
		log.Fatalf("Failed to load state: %v", err)
	}

	err = store.UpdateStateForProfile(*profile, func(s *RuntimeState) error {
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
			b0, b1, _ := s.errorBytes()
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

		if provided["counter"] {
			if *counter < 0 || *counter > math.MaxUint32 {
				return fmt.Errorf("invalid -counter %d (must be 0..%d)", *counter, uint64(math.MaxUint32))
			}
			mIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if mIdx == "" {
				mIdx = "1.1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtMarkerLifePrefix + mIdx, Type: TypeCounter32, Value: uint32(*counter)}); err != nil {
				return err
			}
		}
		if provided["counter-inc"] {
			if *counterInc <= 0 || *counterInc > math.MaxUint32 {
				return fmt.Errorf("invalid -counter-inc %d (must be 1..%d)", *counterInc, uint64(math.MaxUint32))
			}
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
			// Intentional Counter32 modulo-2^32 rollover per RFC 2578 section 7.1.6.
			nextVal := cur + uint32(*counterInc)
			if err := s.upsertEntry(OIDEntry{OID: oidPrtMarkerLifePrefix + mIdx, Type: TypeCounter32, Value: nextVal}); err != nil {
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
			dIdx := s.supplyIndexByType(9)
			if dIdx == "" {
				return fmt.Errorf("no OPC/drum supply (type 9) present in profile")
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

		if provided["paper-level"] {
			maxEntry := s.findEntry(oidPrtInputMaxCapacity)
			if maxEntry == nil || maxEntry.Omitted || maxEntry.Type != TypeInteger {
				return fmt.Errorf("canonical tray capacity (%s) is missing or invalid", oidPrtInputMaxCapacity)
			}
			maxCap, err := toInt32(maxEntry.Value)
			if err != nil || maxCap <= 0 {
				return fmt.Errorf("invalid canonical tray capacity: %v", maxEntry.Value)
			}
			curEntry := s.findEntry(oidPrtInputCurrentLevel)
			if curEntry == nil || curEntry.Omitted || curEntry.Type != TypeInteger {
				return fmt.Errorf("canonical tray level (%s) is missing or invalid", oidPrtInputCurrentLevel)
			}
			if *paperLevel < 0 || *paperLevel > maxCap {
				return fmt.Errorf("invalid -paper-level %d (must be 0..%d)", *paperLevel, maxCap)
			}
			if err := s.upsertEntry(OIDEntry{OID: oidPrtInputCurrentLevel, Type: TypeInteger, Value: *paperLevel}); err != nil {
				return err
			}
		}

		if *clearAllErrors || *setError != "" || *clearError != "" || *errorByte0 != "" || *errorByte1 != "" || *paperLevel != -999 {
			if err := s.syncHPPaperEmptyAlert(); err != nil {
				return err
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
			if err := s.reindexColumnPrefix([]string{oidSubtreeHRPrinter + ".", oidSubtreePrtGeneral + "."}, oldIdx, *printerIndex, 1); err != nil {
				return err
			}
		}
		if *markerIndex != "" {
			oldIdx := s.firstIndexWithPrefix(oidPrtMarkerLifePrefix)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtMarker + "."}, oldIdx, *markerIndex, 2); err != nil {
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
			omit, err := parseStrictBool(*markerOmitLife)
			if err != nil {
				return fmt.Errorf("invalid -marker-omit-life: %w", err)
			}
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
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtSupplies + "."}, oldIdx, *supplyIndex, 2); err != nil {
				return err
			}
		}
		if *drumIndex != "" {
			oldIdx := s.supplyIndexByType(9)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtSupplies + "."}, oldIdx, *drumIndex, 2); err != nil {
				return err
			}
		}
		if *coverIndex != "" {
			oldIdx := s.firstIndexWithPrefix(oidPrtCoverStatusPrefix)
			if err := s.reindexColumnPrefix([]string{oidSubtreePrtCover + "."}, oldIdx, *coverIndex, 2); err != nil {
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
		if provided["uptime"] {
			if *uptime < 0 || *uptime > math.MaxUint32 {
				return fmt.Errorf("invalid -uptime %d (must be 0..%d)", *uptime, uint64(math.MaxUint32))
			}
			if err := s.upsertEntry(OIDEntry{OID: oidSysUpTime, Type: TypeTimeTicks, Value: uint32(*uptime)}); err != nil {
				return err
			}
		} else if *restart {
			if err := s.upsertEntry(OIDEntry{OID: oidSysUpTime, Type: TypeTimeTicks, Value: uint32(0)}); err != nil {
				return err
			}
		}
		if *offline != "" {
			b, err := parseStrictBool(*offline)
			if err != nil {
				return fmt.Errorf("invalid -offline: %w", err)
			}
			s.Offline = b
		}
		if provided["device-status"] {
			if *deviceStatus < 1 || *deviceStatus > 5 {
				return fmt.Errorf("invalid -device-status %d (must be 1..5)", *deviceStatus)
			}
			if s.Profile == ProfileHP1020W && *deviceStatus == 2 {
				if s.Offline {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w while SNMP responder is offline")
				}
				curPaperEntry := s.findEntry(oidPrtInputCurrentLevel)
				if curPaperEntry == nil || curPaperEntry.Omitted || curPaperEntry.Type != TypeInteger {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w without valid positive paper inventory")
				}
				curPaper, err := toInt32(curPaperEntry.Value)
				if err != nil || curPaper <= 0 {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w with non-positive paper inventory (%v)", curPaperEntry.Value)
				}
				b0Cur, b1Cur, flagsValid := s.errorBytes()
				if !flagsValid || (b0Cur&^nonBlockingB0) != 0 || (b1Cur&^nonBlockingB1) != 0 {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w while blocking SNMP error flags are active")
				}
				pIdx := s.firstIndexWithPrefix(oidHrPrinterStatusPrefix)
				if pIdx == "" {
					pIdx = "1"
				}
				prtEntry := s.findEntry(oidHrPrinterStatusPrefix + pIdx)
				if prtEntry == nil || prtEntry.Omitted || prtEntry.Type != TypeInteger {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w with missing or omitted hrPrinterStatus")
				}
				prtVal, err := toInt32(prtEntry.Value)
				if err != nil || (prtVal != 3 && prtVal != 4 && prtVal != 5) {
					return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w while hrPrinterStatus=%v", prtEntry.Value)
				}
				for _, entry := range s.Entries {
					if strings.HasPrefix(entry.OID, oidPrtCoverStatusPrefix) && !entry.Omitted && entry.Type == TypeInteger {
						if covVal, err := toInt32(entry.Value); err == nil && (covVal == 3 || covVal == 5) {
							return fmt.Errorf("cannot set hrDeviceStatus=2 (running) on hp-1020w while cover or interlock is open (prtCoverStatus=%d)", covVal)
						}
					}
				}
			}
			dIdx := s.firstIndexWithPrefix(oidHrDeviceStatusPrefix)
			if dIdx == "" {
				dIdx = "1"
			}
			if err := s.upsertEntry(OIDEntry{OID: oidHrDeviceStatusPrefix + dIdx, Type: TypeInteger, Value: *deviceStatus}); err != nil {
				return err
			}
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

	store := &StateStore{path: *stateFile}
	fresh, err := store.Reset(*profile)
	if err != nil {
		log.Fatalf("Failed to reset state: %v", err)
	}
	fmt.Printf("State reset to immutable profile %q.\n", fresh.Profile)
	printState(fresh, os.Stdout)
}

type ImpressionCommitResult struct {
	Profile    string `json:"profile"`
	Counter    uint32 `json:"counter"`
	PaperLevel int    `json:"paper_level"`
	PaperMax   int    `json:"paper_max"`
}

var errPaperEmpty = fmt.Errorf("paper tray inventory is empty (0 sheets)")

const (
	nonBlockingB0 = FlagLowPaper | FlagLowToner
	nonBlockingB1 = FlagOutputNearFull | FlagOverduePreventMaint
)

func validateHPExecutionPreconditions(st *RuntimeState) (byte, byte, error) {
	if st.Profile != ProfileHP1020W {
		return 0, 0, fmt.Errorf("synthetic impression commit requires profile %q, got %q", ProfileHP1020W, st.Profile)
	}
	if st.Offline {
		return 0, 0, fmt.Errorf("execution blocked: SNMP state is offline")
	}
	stEntry := st.findEntry(oidHrPrinterStatus)
	if stEntry == nil || stEntry.Omitted || stEntry.Type != TypeInteger {
		return 0, 0, fmt.Errorf("execution blocked: hrPrinterStatus (%s) missing or invalid", oidHrPrinterStatus)
	}
	stVal, err := toInt32(stEntry.Value)
	if err != nil || (stVal != 3 && stVal != 4) {
		return 0, 0, fmt.Errorf("execution blocked: hrPrinterStatus=%d is not ready/printing", stVal)
	}
	b0, b1, errPresent := st.errorBytes()
	if !errPresent {
		return 0, 0, fmt.Errorf("execution blocked: hrPrinterDetectedErrorState (%s) missing or invalid", oidHrPrinterDetectedErrorState)
	}
	if (b0 &^ nonBlockingB0) != 0 || (b1 &^ nonBlockingB1) != 0 {
		return 0, 0, fmt.Errorf("execution blocked: active SNMP error bits [0x%02x, 0x%02x]", b0, b1)
	}
	return b0, b1, nil
}

func (s *StateStore) CommitHPImpression(expectedProfile string) (ImpressionCommitResult, error) {
	var res ImpressionCommitResult
	var depleted bool
	err := s.UpdateExistingStateForProfile(expectedProfile, func(st *RuntimeState) error {
		curPaperEntry := st.findEntry(oidPrtInputCurrentLevel)
		if curPaperEntry != nil && !curPaperEntry.Omitted && curPaperEntry.Type == TypeInteger {
			if cp, cpErr := toInt32(curPaperEntry.Value); cpErr == nil && cp == 0 && st.Profile == ProfileHP1020W && !st.Offline {
				b0Cur, b1Cur, errPresent := st.errorBytes()
				if errPresent && (b0Cur&^(nonBlockingB0|FlagNoPaper)) == 0 && (b1Cur&^nonBlockingB1) == 0 {
					depleted = true
					if err := st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 1}); err != nil {
						return err
					}
					if err := st.writeErrorBytes(b0Cur|FlagNoPaper, b1Cur, b1Cur != 0); err != nil {
						return err
					}
					return st.syncHPPaperEmptyAlert()
				}
			}
		}
		b0, b1, err := validateHPExecutionPreconditions(st)
		if err != nil {
			return err
		}

		unitEntry := st.findEntry(oidPrtMarkerCounterUnit)
		if unitEntry == nil || unitEntry.Omitted || unitEntry.Type != TypeInteger {
			return fmt.Errorf("canonical marker counter unit (%s) missing or invalid", oidPrtMarkerCounterUnit)
		}
		unitVal, err := toInt32(unitEntry.Value)
		if err != nil || unitVal != 7 {
			return fmt.Errorf("unsupported marker counter unit %d (expected 7=impressions)", unitVal)
		}

		lifeEntry := st.findEntry(oidPrtMarkerLifeCount)
		if lifeEntry == nil || lifeEntry.Omitted || lifeEntry.Type != TypeCounter32 {
			return fmt.Errorf("canonical marker lifetime counter (%s) missing or invalid", oidPrtMarkerLifeCount)
		}
		curCounter, err := toUint32(lifeEntry.Value)
		if err != nil {
			return fmt.Errorf("invalid canonical marker lifetime counter: %w", err)
		}

		dimEntry := st.findEntry(oidPrtInputDimUnit)
		if dimEntry == nil || dimEntry.Omitted || dimEntry.Type != TypeInteger {
			return fmt.Errorf("canonical tray unit (%s) missing or invalid", oidPrtInputDimUnit)
		}
		dimVal, err := toInt32(dimEntry.Value)
		if err != nil || dimVal != 8 {
			return fmt.Errorf("unsupported tray unit %d (expected 8=sheets)", dimVal)
		}
		maxEntry := st.findEntry(oidPrtInputMaxCapacity)
		if maxEntry == nil || maxEntry.Omitted || maxEntry.Type != TypeInteger {
			return fmt.Errorf("canonical tray capacity (%s) missing or invalid", oidPrtInputMaxCapacity)
		}
		maxCap, err := toInt32(maxEntry.Value)
		if err != nil || maxCap <= 0 {
			return fmt.Errorf("invalid canonical tray capacity: %v", maxEntry.Value)
		}

		curPaperEntry = st.findEntry(oidPrtInputCurrentLevel)
		if curPaperEntry == nil || curPaperEntry.Omitted || curPaperEntry.Type != TypeInteger {
			return fmt.Errorf("canonical paper inventory (%s) missing or omitted", oidPrtInputCurrentLevel)
		}
		curPaper, err := toInt32(curPaperEntry.Value)
		if err != nil {
			return fmt.Errorf("invalid canonical paper inventory: %v", curPaperEntry.Value)
		}
		if curPaper == 0 {
			// Atomically record paper depletion (status=other, noPaper=0x40) without overwriting concurrent faults
			depleted = true
			if err := st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 1}); err != nil {
				return err
			}
			if err := st.writeErrorBytes(b0|FlagNoPaper, b1, b1 != 0); err != nil {
				return err
			}
			return st.syncHPPaperEmptyAlert()
		}
		if curPaper < 0 || curPaper > maxCap {
			return fmt.Errorf("canonical paper inventory %d is uninitialized or out of bounds (1..%d)", curPaper, maxCap)
		}

		nextCounter := curCounter + 1 // Intentional uint32 Counter32 rollover
		nextPaper := curPaper - 1

		if nextPaper == 0 {
			// Final available sheet committed: atomically establish zero inventory and paper-empty telemetry
			if err := st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 1}); err != nil {
				return err
			}
			if err := st.writeErrorBytes(b0|FlagNoPaper, b1, b1 != 0); err != nil {
				return err
			}
		} else {
			if err := st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 4}); err != nil {
				return err
			}
		}
		if err := st.upsertEntry(OIDEntry{OID: oidPrtMarkerLifeCount, Type: TypeCounter32, Value: nextCounter}); err != nil {
			return err
		}
		if err := st.upsertEntry(OIDEntry{OID: oidPrtInputCurrentLevel, Type: TypeInteger, Value: nextPaper}); err != nil {
			return err
		}
		if err := st.syncHPPaperEmptyAlert(); err != nil {
			return err
		}
		res = ImpressionCommitResult{
			Profile:    st.Profile,
			Counter:    nextCounter,
			PaperLevel: nextPaper,
			PaperMax:   maxCap,
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	if depleted {
		return res, errPaperEmpty
	}
	return res, nil
}

func (s *StateStore) FinishHPExecution(expectedProfile string, interrupted bool) error {
	return s.UpdateExistingStateForProfile(expectedProfile, func(st *RuntimeState) error {
		if _, _, err := validateHPExecutionPreconditions(st); err != nil {
			// Preserve independently injected fault / offline / depleted state without overwriting
			return nil
		}
		curPaperEntry := st.findEntry(oidPrtInputCurrentLevel)
		if curPaperEntry == nil || curPaperEntry.Omitted || curPaperEntry.Type != TypeInteger {
			return nil
		}
		curPaper, err := toInt32(curPaperEntry.Value)
		if err != nil || curPaper <= 0 {
			return nil
		}
		stEntry := st.findEntry(oidHrPrinterStatus)
		if stEntry != nil && !stEntry.Omitted {
			if stVal, err := toInt32(stEntry.Value); err == nil && stVal == 4 {
				target := 3
				if interrupted {
					target = 1 // Controlled interruption: leave printing(4) without claiming idle(3)
				}
				return st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: target})
			}
		}
		return nil
	})
}

func cmdFinishExecution(args []string) {
	fs := flag.NewFlagSet("finish-execution", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", ProfileHP1020W, "Expected printer profile")
	interrupted := fs.Bool("interrupted", false, "Job ended via controlled interruption")
	_ = fs.Parse(args)

	store, err := OpenExistingStateStore(*stateFile, *profile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: Failed to open existing SNMP state: %v\n", err)
		os.Exit(1)
	}
	if err := store.FinishHPExecution(*profile, *interrupted); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: Failed to finish synthetic execution state: %v\n", err)
		os.Exit(1)
	}
}

func cmdCheckExecutionReady(args []string) {
	fs := flag.NewFlagSet("check-execution-ready", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", ProfileHP1020W, "Expected printer profile")
	_ = fs.Parse(args)

	store, err := OpenExistingStateStore(*stateFile, *profile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: Failed to open existing SNMP state: %v\n", err)
		os.Exit(1)
	}
	st := store.GetState()
	if _, _, err := validateHPExecutionPreconditions(&st); err != nil {
		fmt.Fprintf(os.Stderr, "BLOCKED: %v\n", err)
		os.Exit(1)
	}
}

func cmdCommitImpression(args []string) {
	fs := flag.NewFlagSet("commit-impression", flag.ExitOnError)
	stateFile := fs.String("state", "snmp_state.json", "Path to JSON state file")
	profile := fs.String("profile", ProfileHP1020W, "Expected printer profile")
	_ = fs.Parse(args)

	store, err := OpenExistingStateStore(*stateFile, *profile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: Failed to open existing SNMP state: %v\n", err)
		os.Exit(1)
	}
	res, err := store.CommitHPImpression(*profile)
	if err != nil {
		if err == errPaperEmpty {
			fmt.Fprintf(os.Stderr, "PAPER_EMPTY: %v\n", err)
			os.Exit(4)
		}
		fmt.Fprintf(os.Stderr, "ERROR: Synthetic impression commit failed: %v\n", err)
		os.Exit(1)
	}
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
}
