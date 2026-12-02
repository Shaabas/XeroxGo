package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
)

func TestCompareOIDs(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want int
	}{
		{"identical", "1.3.6.1.2.1", "1.3.6.1.2.1", 0},
		{"identical with leading dot", ".1.3.6.1.2.1", "1.3.6.1.2.1", 0},
		{"prefix", "1.3.6.1", "1.3.6.1.2", -1},
		{"suffix", "1.3.6.1.2", "1.3.6.1", 1},
		{"numeric vs lexicographical 1.2 < 1.10", "1.3.6.1.2.1.43.10.2.1.4.1.2", "1.3.6.1.2.1.43.10.2.1.4.1.10", -1},
		{"numeric vs lexicographical 1.10 > 1.2", "1.3.6.1.2.1.43.10.2.1.4.1.10", "1.3.6.1.2.1.43.10.2.1.4.1.2", 1},
		{"column ordering col 3 < col 4", "1.3.6.1.2.1.43.10.2.1.3.1.1", "1.3.6.1.2.1.43.10.2.1.4.1.1", -1},
		{"subtrees 25 < 43", "1.3.6.1.2.1.25.3.5.1.1.1", "1.3.6.1.2.1.43.10.2.1.3.1.1", -1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareOIDs(tc.a, tc.b); got != tc.want {
				t.Errorf("compareOIDs(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestBuildActiveMIB_SortingAndOmission(t *testing.T) {
	st, err := LoadProfile(ProfileGeneric)
	if err != nil {
		t.Fatalf("LoadProfile(generic): %v", err)
	}
	e := st.findEntry(oidPrtMarkerLifeCount)
	if e == nil {
		t.Fatalf("expected %s in generic profile", oidPrtMarkerLifeCount)
	}
	e.Omitted = true

	pdus := st.buildActiveMIB()
	for i := 0; i < len(pdus)-1; i++ {
		if cmp := compareOIDs(pdus[i].Name, pdus[i+1].Name); cmp >= 0 {
			t.Fatalf("active MIB not sorted: [%d] %s vs [%d] %s (cmp=%d)", i, pdus[i].Name, i+1, pdus[i+1].Name, cmp)
		}
	}
	for _, p := range pdus {
		if normalizeOID(p.Name) == oidPrtMarkerLifeCount {
			t.Errorf("omitted OID %s found in active MIB", oidPrtMarkerLifeCount)
		}
	}

	// Restore and verify it returns
	e.Omitted = false
	pdus2 := st.buildActiveMIB()
	if findExactPDU(pdus2, oidPrtMarkerLifeCount) == nil {
		t.Errorf("restored OID %s missing from active MIB", oidPrtMarkerLifeCount)
	}
}

func TestCanonicalState_TypesValidationAndRejection(t *testing.T) {
	st := RuntimeState{
		Profile: ProfileGeneric,
		Entries: []OIDEntry{
			{OID: "1.3.6.1.2.1.1.1.0", Type: TypeOctetString, Value: ""},
			{OID: "1.3.6.1.2.1.1.2.0", Type: TypeObjectIdentifier, Value: "1.3.6.1.4.1.11.2.3.9.1"},
			{OID: "1.3.6.1.2.1.1.3.0", Type: TypeTimeTicks, Value: uint32(0)},
			{OID: "1.3.6.1.2.1.25.3.5.1.2.1", Type: TypeOctetString, Hex: "40"},
			{OID: "1.3.6.1.2.1.43.8.2.1.10.1.1", Type: TypeInteger, Value: -2},
			{OID: "1.3.6.1.2.1.43.10.2.1.4.1.1", Type: TypeCounter32, Value: uint32(68544)},
			{OID: "1.3.6.1.4.1.11.2.4.3.5.2.0", Type: TypeIpAddress, Value: "127.0.0.1"},
		},
	}
	if err := st.NormalizeAndValidate(); err != nil {
		t.Fatalf("expected valid canonical state, got %v", err)
	}
	pdus := st.buildActiveMIB()
	if len(pdus) != 7 {
		t.Fatalf("expected 7 PDUs, got %d", len(pdus))
	}
	if got := findExactPDU(pdus, "1.3.6.1.2.1.43.8.2.1.10.1.1").Value.(int); got != -2 {
		t.Errorf("expected negative Integer -2, got %d", got)
	}
	if got := findExactPDU(pdus, "1.3.6.1.2.1.1.1.0").Value.([]byte); len(got) != 0 {
		t.Errorf("expected empty OctetString, got %x", got)
	}
	if got := findExactPDU(pdus, "1.3.6.1.2.1.25.3.5.1.2.1").Value.([]byte); !bytes.Equal(got, []byte{0x40}) {
		t.Errorf("expected binary OctetString [0x40], got %x", got)
	}

	// Reject invalid cases
	badCases := []struct {
		name  string
		entry OIDEntry
	}{
		{"malformed OID", OIDEntry{OID: "1.3.abc", Type: TypeInteger, Value: 1}},
		{"unsupported type", OIDEntry{OID: "1.3.6.1.1", Type: "Gauge99", Value: 1}},
		{"negative Counter32", OIDEntry{OID: "1.3.6.1.1", Type: TypeCounter32, Value: -1}},
		{"bad IpAddress", OIDEntry{OID: "1.3.6.1.1", Type: TypeIpAddress, Value: "not-an-ip"}},
		{"bad hex", OIDEntry{OID: "1.3.6.1.1", Type: TypeOctetString, Hex: "zz"}},
	}
	for _, bc := range badCases {
		t.Run(bc.name, func(t *testing.T) {
			bad := RuntimeState{Profile: ProfileGeneric, Entries: []OIDEntry{bc.entry}}
			if err := bad.NormalizeAndValidate(); err == nil {
				t.Errorf("expected validation error for %s", bc.name)
			}
		})
	}

	// Reject duplicate OIDs
	dup := RuntimeState{
		Profile: ProfileGeneric,
		Entries: []OIDEntry{
			{OID: "1.3.6.1.2.1.1.1.0", Type: TypeOctetString, Value: "a"},
			{OID: ".1.3.6.1.2.1.1.1.0", Type: TypeOctetString, Value: "b"},
		},
	}
	if err := dup.NormalizeAndValidate(); err == nil {
		t.Errorf("expected duplicate OID error")
	}
}

func TestStateStore_PersistenceConcurrencyAndProfileMismatch(t *testing.T) {
	tempDir := t.TempDir()
	stateFile := filepath.Join(tempDir, "snmp_state.json")

	store, err := NewStateStore(stateFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore(hp-1020w): %v", err)
	}

	// Mismatched profile must be rejected without overwriting
	if _, err := NewStateStore(stateFile, ProfileGeneric); err == nil {
		t.Fatalf("expected profile mismatch error when opening hp-1020w state as generic")
	}

	// Malformed JSON must be rejected without overwriting
	badFile := filepath.Join(tempDir, "bad.json")
	if err := os.WriteFile(badFile, []byte("{corrupt"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStateStore(badFile, ""); err == nil {
		t.Fatalf("expected malformed JSON error")
	}

	// Concurrent UpdateState calls must not lose updates
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.UpdateState(func(s *RuntimeState) error {
				e := s.findEntry(oidPrtMarkerLifeCount)
				v, _ := toUint32(e.Value)
				e.Value = v + 1
				return nil
			}); err != nil {
				t.Errorf("concurrent UpdateState failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// Reopen from disk to verify restart persistence
	reopened, err := NewStateStore(stateFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	reopenedState := reopened.GetState()
	got := reopenedState.findEntry(oidPrtMarkerLifeCount).Value.(uint32)
	if got != 68544+16 {
		t.Errorf("expected counter %d after 16 concurrent increments, got %d", 68544+16, got)
	}
}

func TestStateStore_DeepCopyAndImmutability(t *testing.T) {
	tempDir := t.TempDir()
	stateFile := filepath.Join(tempDir, "state.json")
	store, err := NewStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("failed to init store: %v", err)
	}

	st1 := store.GetState()
	st1.findEntry(oidPrtMarkerLifeCount).Value = uint32(99999)
	st1.findEntry(oidSysUpTime).Value = uint32(0)

	st2 := store.GetState()
	if got := st2.findEntry(oidPrtMarkerLifeCount).Value.(uint32); got == 99999 {
		t.Errorf("GetState() leaked mutable Entries slice reference")
	}
	if got := st2.findEntry(oidSysUpTime).Value.(uint32); got == 0 {
		t.Errorf("GetState() leaked sysUpTime mutation")
	}
}

func TestServer_RealUDPWalk(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewStateStore(filepath.Join(tempDir, "state.json"), ProfileGeneric)
	if err != nil {
		t.Fatalf("failed to init store: %v", err)
	}
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "server.pid"))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	client := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 2 * time.Second, Retries: 0,
	}
	if err := client.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Conn.Close()

	// Verify corrected generic enumerations (OPC type=9, unit=19)
	resp, err := client.Get([]string{
		oidSysDescr,
		"1.3.6.1.2.1.43.11.1.1.5.1.2",
		"1.3.6.1.2.1.43.11.1.1.7.1.1",
		"1.3.6.1.2.1.43.11.1.1.7.1.2",
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(resp.Variables[0].Value.([]byte)) != "Xerox WorkCentre 3025 (Test Emulator)" {
		t.Errorf("unexpected sysDescr: %s", resp.Variables[0].Value)
	}
	if resp.Variables[1].Value.(int) != 9 {
		t.Errorf("expected generic OPC supply type 9, got %v", resp.Variables[1].Value)
	}
	if resp.Variables[2].Value.(int) != 19 || resp.Variables[3].Value.(int) != 19 {
		t.Errorf("expected generic supply unit 19, got %v / %v", resp.Variables[2].Value, resp.Variables[3].Value)
	}

	var allWalked []gosnmp.SnmpPDU
	if err := client.Walk("1.3.6.1.2.1", func(pdu gosnmp.SnmpPDU) error {
		allWalked = append(allWalked, pdu)
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(allWalked) < 10 {
		t.Fatalf("expected full generic MIB walk, got %d PDUs", len(allWalked))
	}
}

func TestServer_RealUDP_GetBulk(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewStateStore(filepath.Join(tempDir, "state.json"), ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "server.pid"))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	client := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 2 * time.Second, Retries: 0,
	}
	if err := client.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Conn.Close()

	resp, err := client.GetBulk([]string{oidSysDescr, oidSubtreePrtMarker}, 1, 3)
	if err != nil {
		t.Fatalf("GetBulk: %v", err)
	}
	if len(resp.Variables) < 2 || normalizeOID(resp.Variables[0].Name) != oidSysObjectID {
		t.Errorf("unexpected GetBulk response: %+v", resp.Variables)
	}
	respEnd, err := client.GetBulk([]string{"1.3.6.1.4.1.99999"}, 0, 5)
	if err != nil || len(respEnd.Variables) == 0 || respEnd.Variables[0].Type != gosnmp.EndOfMibView {
		t.Errorf("expected EndOfMibView, got %+v (err=%v)", respEnd.Variables, err)
	}
}

func TestServer_HP1020W_LiveUDPFidelityAndSNMPv1(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewStateStore(filepath.Join(tempDir, "hp.json"), ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore(hp-1020w): %v", err)
	}
	if _, err := NewServer("0.0.0.0", 0, "public", store, ""); err == nil {
		t.Fatalf("expected loopback safety error for 0.0.0.0")
	}

	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "hp.pid"))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	v2 := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 2 * time.Second, Retries: 0,
	}
	if err := v2.Connect(); err != nil {
		t.Fatalf("Connect v2c: %v", err)
	}
	defer v2.Conn.Close()

	// Independent expected values from Diagnostics PDF (not loaded from profile JSON)
	resp, err := v2.Get([]string{
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.25.3.2.1.5.1",
		"1.3.6.1.2.1.25.3.2.1.6.1",
		"1.3.6.1.2.1.25.3.5.1.1.1",
		"1.3.6.1.2.1.25.3.5.1.2.1",
		"1.3.6.1.2.1.43.6.1.1.2.1.1",
		"1.3.6.1.2.1.43.6.1.1.3.1.1",
		"1.3.6.1.2.1.43.8.2.1.9.1.1",
		"1.3.6.1.2.1.43.8.2.1.10.1.1",
		"1.3.6.1.2.1.43.9.2.1.4.1.1",
		"1.3.6.1.2.1.43.9.2.1.5.1.1",
		"1.3.6.1.2.1.43.10.2.1.3.1.1",
		"1.3.6.1.2.1.43.10.2.1.4.1.1",
		"1.3.6.1.2.1.43.10.2.1.5.1.1",
	})
	if err != nil {
		t.Fatalf("Get HP core OIDs: %v", err)
	}
	if normalizeOID(resp.Variables[0].Value.(string)) != "1.3.6.1.4.1.11.2.3.9.1" {
		t.Errorf("sysObjectID mismatch: %v", resp.Variables[0].Value)
	}
	if resp.Variables[1].Value.(int) != 5 {
		t.Errorf("hrDeviceStatus.1 want 5, got %v", resp.Variables[1].Value)
	}
	if resp.Variables[2].Value.(uint) != 4 {
		t.Errorf("hrDeviceErrors.1 want 4, got %v", resp.Variables[2].Value)
	}
	if resp.Variables[3].Value.(int) != 1 {
		t.Errorf("hrPrinterStatus.1 want 1, got %v", resp.Variables[3].Value)
	}
	if !bytes.Equal(resp.Variables[4].Value.([]byte), []byte{0x40}) {
		t.Errorf("hrPrinterDetectedErrorState.1 want [0x40], got %x", resp.Variables[4].Value)
	}
	if string(resp.Variables[5].Value.([]byte)) != "Printer Cover" || resp.Variables[6].Value.(int) != 4 {
		t.Errorf("cover mismatch: %v / %v", resp.Variables[5].Value, resp.Variables[6].Value)
	}
	if resp.Variables[7].Value.(int) != 150 || resp.Variables[8].Value.(int) != -2 {
		t.Errorf("input tray mismatch: %v / %v", resp.Variables[7].Value, resp.Variables[8].Value)
	}
	if resp.Variables[9].Value.(int) != 125 || resp.Variables[10].Value.(int) != -2 {
		t.Errorf("output tray mismatch: %v / %v", resp.Variables[9].Value, resp.Variables[10].Value)
	}
	if resp.Variables[11].Value.(int) != 7 || resp.Variables[12].Value.(uint) != 68544 || resp.Variables[13].Value.(uint) != 0 {
		t.Errorf("marker mismatch: unit=%v life=%v poweron=%v", resp.Variables[11].Value, resp.Variables[12].Value, resp.Variables[13].Value)
	}

	// Sparse supplies (1.1 toner, 1.5 OPC, 1.2 absent), alert 1.10, and contradictory HP Ready
	resp2, err := v2.Get([]string{
		"1.3.6.1.2.1.43.11.1.1.5.1.1",
		"1.3.6.1.2.1.43.11.1.1.6.1.1",
		"1.3.6.1.2.1.43.11.1.1.9.1.1",
		"1.3.6.1.2.1.43.11.1.1.5.1.2",
		"1.3.6.1.2.1.43.11.1.1.5.1.5",
		"1.3.6.1.2.1.43.11.1.1.6.1.5",
		"1.3.6.1.2.1.43.11.1.1.9.1.5",
		"1.3.6.1.2.1.43.18.1.1.7.1.10",
		"1.3.6.1.2.1.43.18.1.1.8.1.10",
		"1.3.6.1.2.1.43.18.1.1.9.1.10",
		"1.3.6.1.4.1.11.2.3.9.1.1.3.0",
		"1.3.6.1.4.1.11.2.3.9.4.2.1.1.20.7.2.0",
	})
	if err != nil {
		t.Fatalf("Get HP supplies/alerts/enterprise: %v", err)
	}
	if resp2.Variables[0].Value.(int) != 3 || string(resp2.Variables[1].Value.([]byte)) != " HP W1580A" || resp2.Variables[2].Value.(int) != 93 {
		t.Errorf("toner 1.1 mismatch: %+v", resp2.Variables[:3])
	}
	if resp2.Variables[3].Type != gosnmp.NoSuchInstance {
		t.Errorf("supply 1.2 must be absent (NoSuchInstance), got %v", resp2.Variables[3].Type)
	}
	if resp2.Variables[4].Value.(int) != 9 || string(resp2.Variables[5].Value.([]byte)) != " HP " || resp2.Variables[6].Value.(int) != 0 {
		t.Errorf("OPC 1.5 mismatch: %+v", resp2.Variables[4:7])
	}
	if resp2.Variables[7].Value.(int) != 801 || string(resp2.Variables[8].Value.([]byte)) != "TRAY EMPTY" || resp2.Variables[9].Value.(int) != 0 {
		t.Errorf("alert 1.10 mismatch: %+v", resp2.Variables[7:10])
	}
	if string(resp2.Variables[10].Value.([]byte)) != "Ready" {
		t.Errorf("expected contradictory HP Ready, got %s", resp2.Variables[10].Value)
	}
	if !bytes.Equal(resp2.Variables[11].Value.([]byte), []byte{0x01, 0x15, '1', '1', '5', '0', '0'}) {
		t.Errorf("expected DC controller FW bytes, got %x", resp2.Variables[11].Value)
	}

	// SNMPv1 error semantics: missing OID -> NoSuchName + ErrorIndex=2
	v1 := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version1, Timeout: 2 * time.Second, Retries: 0,
	}
	if err := v1.Connect(); err != nil {
		t.Fatalf("Connect v1: %v", err)
	}
	defer v1.Conn.Close()
	v1Resp, err := v1.Get([]string{"1.3.6.1.2.1.1.2.0", "1.3.6.1.2.1.43.11.1.1.5.1.2"})
	if err != nil {
		t.Fatalf("SNMPv1 Get: %v", err)
	}
	if v1Resp.Version != gosnmp.Version1 || v1Resp.Error != gosnmp.NoSuchName || v1Resp.ErrorIndex != 2 {
		t.Errorf("expected SNMPv1 NoSuchName ErrorIndex=2, got version=%v err=%v idx=%d", v1Resp.Version, v1Resp.Error, v1Resp.ErrorIndex)
	}

	// Wrong community -> timeout (no response)
	badComm := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "wrong",
		Version: gosnmp.Version2c, Timeout: 200 * time.Millisecond, Retries: 0,
	}
	_ = badComm.Connect()
	defer badComm.Conn.Close()
	if _, err := badComm.Get([]string{oidSysDescr}); err == nil {
		t.Errorf("expected timeout for wrong community")
	}

	// Offline -> packet drop
	if err := store.UpdateState(func(s *RuntimeState) error { s.Offline = true; return nil }); err != nil {
		t.Fatal(err)
	}
	v2Short := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 200 * time.Millisecond, Retries: 0,
	}
	_ = v2Short.Connect()
	defer v2Short.Conn.Close()
	if _, err := v2Short.Get([]string{oidSysDescr}); err == nil {
		t.Errorf("expected timeout when offline=true")
	}
}
