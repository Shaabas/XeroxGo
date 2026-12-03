package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
		{"plus sign in arc", OIDEntry{OID: "1.3.+6.1", Type: TypeInteger, Value: 1}},
		{"single arc OID", OIDEntry{OID: "1", Type: TypeInteger, Value: 1}},
		{"first arc > 2", OIDEntry{OID: "3.1.2", Type: TypeInteger, Value: 1}},
		{"second arc > 39 under arc 1", OIDEntry{OID: "1.40.1", Type: TypeInteger, Value: 1}},
		{"unsupported type", OIDEntry{OID: "1.3.6.1.1", Type: "Gauge99", Value: 1}},
		{"negative Counter32", OIDEntry{OID: "1.3.6.1.1", Type: TypeCounter32, Value: -1}},
		{"nil Integer", OIDEntry{OID: "1.3.6.1.1", Type: TypeInteger, Value: nil}},
		{"Integer with hex", OIDEntry{OID: "1.3.6.1.1", Type: TypeInteger, Value: 1, Hex: "01"}},
		{"OctetString value+hex", OIDEntry{OID: "1.3.6.1.1", Type: TypeOctetString, Value: "", Hex: "40"}},
		{"bad ObjectIdentifier arc", OIDEntry{OID: "1.3.6.1.1", Type: TypeObjectIdentifier, Value: "1.40.1"}},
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

	// Leading-zero normalization for OID name and ObjectIdentifier value
	normSt := RuntimeState{
		Profile: ProfileGeneric,
		Entries: []OIDEntry{
			{OID: ".01.03.006.01.02.01.01.02.00", Type: TypeObjectIdentifier, Value: ".01.03.06.01.04.01.11.02.03.09.01"},
		},
	}
	if err := normSt.NormalizeAndValidate(); err != nil {
		t.Fatalf("leading-zero normalization failed: %v", err)
	}
	if normSt.Entries[0].OID != "1.3.6.1.2.1.1.2.0" {
		t.Errorf("expected normalized OID 1.3.6.1.2.1.1.2.0, got %s", normSt.Entries[0].OID)
	}
	if normSt.Entries[0].Value != "1.3.6.1.4.1.11.2.3.9.1" {
		t.Errorf("expected normalized ObjectIdentifier value, got %v", normSt.Entries[0].Value)
	}

	// Reject numeric-equivalent duplicate OIDs (leading zeros)
	dup := RuntimeState{
		Profile: ProfileGeneric,
		Entries: []OIDEntry{
			{OID: "1.3.6.1.2.1.1.1.0", Type: TypeOctetString, Value: "a"},
			{OID: "01.03.06.1.2.1.1.1.0", Type: TypeOctetString, Value: "b"},
		},
	}
	if err := dup.NormalizeAndValidate(); err == nil {
		t.Errorf("expected numeric-equivalent duplicate OID error")
	}

	// Reject invalid index component counts for named reindex
	if err := normSt.reindexColumnPrefix([]string{oidSubtreeHRPrinter + "."}, "1", "2.1", 1); err == nil {
		t.Errorf("expected error for 2-arc printer-index")
	}
	if err := normSt.reindexColumnPrefix([]string{oidSubtreePrtMarker + "."}, "1.1", "2", 2); err == nil {
		t.Errorf("expected error for 1-arc marker-index")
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

	// Sparse supplies (1.1 toner, 1.5 OPC, 1.2 absent), all alert 1.10 columns, input unit/status, and enterprise identity/firmware
	resp2, err := v2.Get([]string{
		"1.3.6.1.2.1.43.8.2.1.8.1.1",
		"1.3.6.1.2.1.43.8.2.1.11.1.1",
		"1.3.6.1.2.1.43.11.1.1.4.1.1",
		"1.3.6.1.2.1.43.11.1.1.5.1.1",
		"1.3.6.1.2.1.43.11.1.1.6.1.1",
		"1.3.6.1.2.1.43.11.1.1.7.1.1",
		"1.3.6.1.2.1.43.11.1.1.8.1.1",
		"1.3.6.1.2.1.43.11.1.1.9.1.1",
		"1.3.6.1.2.1.43.11.1.1.5.1.2",
		"1.3.6.1.2.1.43.11.1.1.4.1.5",
		"1.3.6.1.2.1.43.11.1.1.5.1.5",
		"1.3.6.1.2.1.43.11.1.1.6.1.5",
		"1.3.6.1.2.1.43.11.1.1.7.1.5",
		"1.3.6.1.2.1.43.11.1.1.8.1.5",
		"1.3.6.1.2.1.43.11.1.1.9.1.5",
		"1.3.6.1.2.1.43.18.1.1.2.1.10",
		"1.3.6.1.2.1.43.18.1.1.3.1.10",
		"1.3.6.1.2.1.43.18.1.1.4.1.10",
		"1.3.6.1.2.1.43.18.1.1.5.1.10",
		"1.3.6.1.2.1.43.18.1.1.6.1.10",
		"1.3.6.1.2.1.43.18.1.1.7.1.10",
		"1.3.6.1.2.1.43.18.1.1.8.1.10",
		"1.3.6.1.2.1.43.18.1.1.9.1.10",
		"1.3.6.1.4.1.11.2.3.9.1.1.3.0",
		"1.3.6.1.4.1.11.2.3.9.4.2.1.1.3.5.0",
		"1.3.6.1.4.1.11.2.3.9.4.2.1.1.20.7.2.0",
		"1.3.6.1.4.1.11.2.3.9.4.2.1.4.1.2.5.0",
		"1.3.6.1.4.1.11.2.4.3.1.2.0",
		"1.3.6.1.4.1.11.2.4.3.1.10.0",
		"1.3.6.1.4.1.99999.1.0",
	})
	if err != nil {
		t.Fatalf("Get HP supplies/alerts/enterprise: %v", err)
	}
	if resp2.Variables[0].Value.(int) != 8 || resp2.Variables[1].Value.(int) != 9 {
		t.Errorf("input unit/status want 8/9, got %v/%v", resp2.Variables[0].Value, resp2.Variables[1].Value)
	}
	if resp2.Variables[2].Value.(int) != 3 || resp2.Variables[3].Value.(int) != 3 ||
		string(resp2.Variables[4].Value.([]byte)) != " HP W1580A" ||
		resp2.Variables[5].Value.(int) != 19 || resp2.Variables[6].Value.(int) != 100 || resp2.Variables[7].Value.(int) != 93 {
		t.Errorf("toner 1.1 mismatch: %+v", resp2.Variables[2:8])
	}
	if resp2.Variables[8].Type != gosnmp.NoSuchInstance {
		t.Errorf("supply 1.2 must be absent (NoSuchInstance), got %v", resp2.Variables[8].Type)
	}
	if resp2.Variables[9].Value.(int) != 3 || resp2.Variables[10].Value.(int) != 9 ||
		string(resp2.Variables[11].Value.([]byte)) != " HP " ||
		resp2.Variables[12].Value.(int) != 19 || resp2.Variables[13].Value.(int) != 100 || resp2.Variables[14].Value.(int) != 0 {
		t.Errorf("OPC 1.5 mismatch: %+v", resp2.Variables[9:15])
	}
	if resp2.Variables[15].Value.(int) != 3 || resp2.Variables[16].Value.(int) != 3 ||
		resp2.Variables[17].Value.(int) != 8 || resp2.Variables[18].Value.(int) != 3 ||
		resp2.Variables[19].Value.(int) != 41900 || resp2.Variables[20].Value.(int) != 801 ||
		string(resp2.Variables[21].Value.([]byte)) != "TRAY EMPTY" ||
		resp2.Variables[22].Type != gosnmp.Integer || resp2.Variables[22].Value.(int) != 0 {
		t.Errorf("alert 1.10 mismatch: %+v", resp2.Variables[15:23])
	}
	if string(resp2.Variables[23].Value.([]byte)) != "Ready" || string(resp2.Variables[27].Value.([]byte)) != "Ready" {
		t.Errorf("expected contradictory HP Ready, got %s / %s", resp2.Variables[23].Value, resp2.Variables[27].Value)
	}
	if !bytes.Equal(resp2.Variables[24].Value.([]byte), []byte{0x01, 0x15, '2', '0', '2', '1', '1', '1', '1', '6'}) {
		t.Errorf("expected formatter FW bytes, got %x", resp2.Variables[24].Value)
	}
	if !bytes.Equal(resp2.Variables[25].Value.([]byte), []byte{0x01, 0x15, '1', '1', '5', '0', '0'}) {
		t.Errorf("expected DC controller FW bytes, got %x", resp2.Variables[25].Value)
	}
	if resp2.Variables[26].Value.(int) != 68544 || string(resp2.Variables[28].Value.([]byte)) != "381V6A" {
		t.Errorf("expected enterprise counter/product 68544/381V6A, got %v / %s", resp2.Variables[26].Value, resp2.Variables[28].Value)
	}
	if resp2.Variables[29].Type != gosnmp.NoSuchObject {
		t.Errorf("expected NoSuchObject for unknown OID 1.3.6.1.4.1.99999.1.0, got %v", resp2.Variables[29].Type)
	}

	// SNMPv1 error semantics: missing OID in GET and GETNEXT -> NoSuchName, ErrorIndex=2, original varbinds preserved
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
	if v1Resp.Version != gosnmp.Version1 || v1Resp.Error != gosnmp.NoSuchName || v1Resp.ErrorIndex != 2 ||
		len(v1Resp.Variables) != 2 || normalizeOID(v1Resp.Variables[0].Name) != "1.3.6.1.2.1.1.2.0" {
		t.Errorf("expected SNMPv1 Get NoSuchName ErrorIndex=2 with original varbinds, got %+v", v1Resp)
	}
	v1Next, err := v1.GetNext([]string{"1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.99999.0"})
	if err != nil {
		t.Fatalf("SNMPv1 GetNext: %v", err)
	}
	if v1Next.Version != gosnmp.Version1 || v1Next.Error != gosnmp.NoSuchName || v1Next.ErrorIndex != 2 ||
		len(v1Next.Variables) != 2 || normalizeOID(v1Next.Variables[1].Name) != "1.3.6.1.4.1.99999.0" {
		t.Errorf("expected SNMPv1 GetNext NoSuchName ErrorIndex=2 with original varbinds, got %+v", v1Next)
	}

	// GETBULK EndOfMibView retains last lexicographic successor OID name
	lastOID := normalizeOID(store.GetState().Entries[len(store.GetState().Entries)-1].OID)
	bulkResp, err := v2.GetBulk([]string{oidSysDescr, "1.3.6.1.4.1.11.2.4.3.1.9"}, 1, 3)
	if err != nil {
		t.Fatalf("GetBulk mixed end-of-MIB: %v", err)
	}
	if len(bulkResp.Variables) != 3 {
		t.Fatalf("expected 3 variables (1 non-repeater + 1 successor + 1 EndOfMibView), got %d", len(bulkResp.Variables))
	}
	if normalizeOID(bulkResp.Variables[1].Name) != lastOID {
		t.Errorf("expected repeater[0] successor %q, got %+v", lastOID, bulkResp.Variables[1])
	}
	if bulkResp.Variables[2].Type != gosnmp.EndOfMibView || normalizeOID(bulkResp.Variables[2].Name) != lastOID {
		t.Errorf("expected EndOfMibView retaining last successor %q, got %+v", lastOID, bulkResp.Variables[2])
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

func TestCLI_ValidationRolloverOmissionAndSubprocessConcurrency(t *testing.T) {
	tempDir := t.TempDir()
	bin := filepath.Join(tempDir, "snmp_responder_testbin")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build snmp_responder failed: %v\n%s", err, out)
	}

	stateFile := filepath.Join(tempDir, "cli_state.json")
	if out, err := exec.Command(bin, "reset", "-state", stateFile, "-profile", "generic").CombinedOutput(); err != nil {
		t.Fatalf("reset failed: %v\n%s", err, out)
	}

	// Invalid CLI inputs must fail and leave previous state intact
	badArgs := [][]string{
		{"set", "-state", stateFile, "-counter", "-5"},
		{"set", "-state", stateFile, "-counter", "4294967296"},
		{"set", "-state", stateFile, "-counter-inc", "0"},
		{"set", "-state", stateFile, "-counter-inc", "-1"},
		{"set", "-state", stateFile, "-uptime", "-1"},
		{"set", "-state", stateFile, "-uptime", "4294967296"},
		{"set", "-state", stateFile, "-offline", "maybe"},
		{"set", "-state", stateFile, "-marker-omit-life", "bogus"},
		{"set", "-state", stateFile, "-status", "6"},
		{"set", "-state", stateFile, "-status", "stopped"},
		{"set", "-state", stateFile, "-profile", "hp-1020w", "-counter", "10"},
	}
	for _, args := range badArgs {
		if out, err := exec.Command(bin, args...).CombinedOutput(); err == nil {
			t.Errorf("expected error for args %v, got success:\n%s", args, out)
		}
	}

	// Verify counter remained 1000 after all failed mutations
	stCheck, err := NewStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	sCheck := stCheck.GetState()
	if sCheck.findEntry(oidPrtMarkerLifeCount).Value.(uint32) != 1000 {
		t.Fatalf("failed mutations altered counter!")
	}

	// Intentional Counter32 rollover: 4294967295 + 2 -> 1
	if out, err := exec.Command(bin, "set", "-state", stateFile, "-counter", "4294967295").CombinedOutput(); err != nil {
		t.Fatalf("set max uint32 failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "set", "-state", stateFile, "-counter-inc", "2").CombinedOutput(); err != nil {
		t.Fatalf("counter-inc rollover failed: %v\n%s", err, out)
	}
	stRoll, _ := NewStateStore(stateFile, ProfileGeneric)
	sRoll := stRoll.GetState()
	if got := sRoll.findEntry(oidPrtMarkerLifeCount).Value.(uint32); got != 1 {
		t.Errorf("expected Counter32 rollover to 1, got %d", got)
	}

	// Omission state must be preserved when updating entry value
	if out, err := exec.Command(bin, "set", "-state", stateFile, "-omit-oid", oidPrtMarkerLifeCount).CombinedOutput(); err != nil {
		t.Fatalf("omit-oid failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin, "set", "-state", stateFile, "-counter", "2000").CombinedOutput(); err != nil {
		t.Fatalf("set counter while omitted failed: %v\n%s", err, out)
	}
	stOmit, _ := NewStateStore(stateFile, ProfileGeneric)
	sOmit := stOmit.GetState()
	eOmit := sOmit.findEntry(oidPrtMarkerLifeCount)
	if !eOmit.Omitted || eOmit.Value.(uint32) != 2000 {
		t.Errorf("expected Omitted=true and Value=2000, got %+v", eOmit)
	}

	// Concurrent CLI subprocesses against one shared state file
	if out, err := exec.Command(bin, "reset", "-state", stateFile, "-profile", "generic").CombinedOutput(); err != nil {
		t.Fatalf("reset before concurrency test failed: %v\n%s", err, out)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := exec.Command(bin, "set", "-state", stateFile, "-counter-inc", "1").CombinedOutput(); err != nil {
				t.Errorf("concurrent CLI set failed: %v\n%s", err, out)
			}
		}()
	}
	wg.Wait()

	stConc, _ := NewStateStore(stateFile, ProfileGeneric)
	sConc := stConc.GetState()
	if got := sConc.findEntry(oidPrtMarkerLifeCount).Value.(uint32); got != 1010 {
		t.Errorf("expected counter 1010 after 10 concurrent CLI increments, got %d", got)
	}
}

func TestStateStore_IdenticalMtimeAndFailClosed(t *testing.T) {
	tempDir := t.TempDir()
	stateFile := filepath.Join(tempDir, "reload.json")
	store, err := NewStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "reload.pid"))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	infoBefore, err := os.Stat(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	// Modify counter via separate store, then force identical mtime
	otherStore, err := NewStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatal(err)
	}
	if err := otherStore.UpdateState(func(s *RuntimeState) error {
		s.findEntry(oidPrtMarkerLifeCount).Value = uint32(4321)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stateFile, infoBefore.ModTime(), infoBefore.ModTime()); err != nil {
		t.Fatal(err)
	}

	store.ReloadIfChanged()
	st, err := store.GetStateChecked()
	if err != nil {
		t.Fatalf("GetStateChecked: %v", err)
	}
	if st.findEntry(oidPrtMarkerLifeCount).Value.(uint32) != 4321 {
		t.Errorf("expected ReloadIfChanged to detect content change despite identical mtime, got %v", st.findEntry(oidPrtMarkerLifeCount).Value)
	}

	// Corrupt state file -> server must fail closed (no stale healthy response)
	if err := os.WriteFile(stateFile, []byte("{corrupt"), 0644); err != nil {
		t.Fatal(err)
	}
	v2 := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 250 * time.Millisecond, Retries: 0,
	}
	_ = v2.Connect()
	defer v2.Conn.Close()
	if _, err := v2.Get([]string{oidSysDescr}); err == nil {
		t.Errorf("expected fail-closed timeout when state file is corrupt")
	}

	// Restore valid state -> server recovers
	if _, err := otherStore.Reset(ProfileGeneric); err != nil {
		t.Fatal(err)
	}
	resp, err := v2.Get([]string{oidPrtMarkerLifeCount})
	if err != nil || resp.Variables[0].Value.(uint) != 1000 {
		t.Errorf("expected recovery after valid state restored, got %+v (err=%v)", resp, err)
	}
}

func TestReadOnlyGet_MissingAndCorruptFailClosed(t *testing.T) {
	tempDir := t.TempDir()
	bin := filepath.Join(tempDir, "snmp_responder_ro")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build snmp_responder failed: %v\n%s", err, out)
	}

	stateFile := filepath.Join(tempDir, "ro_state.json")
	store, err := NewStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "ro.pid"))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()

	v2 := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 250 * time.Millisecond, Retries: 0,
	}
	if err := v2.Connect(); err != nil {
		t.Fatal(err)
	}
	defer v2.Conn.Close()

	// 1. Remove runtime state file
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	// 2. Confirm SNMP fails closed
	if _, err := v2.Get([]string{oidSysDescr}); err == nil {
		t.Fatalf("expected SNMP fail-closed timeout after state removal")
	}
	// 3. Invoke read-only `get` -> must fail AND leave file absent
	if out, err := exec.Command(bin, "get", "-state", stateFile, "-json").CombinedOutput(); err == nil {
		t.Fatalf("expected `get` on missing state to fail, got:\n%s", out)
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("read-only `get` recreated missing state file (err=%v)", err)
	}

	// 4. Write corrupt JSON -> `get` must fail without modifying file
	corrupt := []byte("{corrupt-json")
	if err := os.WriteFile(stateFile, corrupt, 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "get", "-state", stateFile, "-json").CombinedOutput(); err == nil {
		t.Fatalf("expected `get` on corrupt state to fail, got:\n%s", out)
	}
	afterCorrupt, _ := os.ReadFile(stateFile)
	if !bytes.Equal(afterCorrupt, corrupt) {
		t.Fatalf("read-only `get` modified corrupt state file")
	}

	// 5. Explicit reset restores valid state and responder recovers
	if out, err := exec.Command(bin, "reset", "-state", stateFile, "-profile", "generic").CombinedOutput(); err != nil {
		t.Fatalf("explicit reset failed: %v\n%s", err, out)
	}
	resp, err := v2.Get([]string{oidPrtMarkerLifeCount})
	if err != nil || resp.Variables[0].Value.(uint) != 1000 {
		t.Errorf("expected recovery after reset, got %+v (err=%v)", resp, err)
	}
}

func TestMissingObjectClassification_NoSuchObjectVsNoSuchInstance(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewStateStore(filepath.Join(tempDir, "hp_cls.json"), ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	if err := store.UpdateState(func(s *RuntimeState) error {
		s.findEntry(oidPrtMarkerLifeCount).Omitted = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "cls.pid"))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	v2 := &gosnmp.GoSNMP{
		Target: "127.0.0.1", Port: uint16(srv.Port()), Community: "public",
		Version: gosnmp.Version2c, Timeout: 2 * time.Second, Retries: 0,
	}
	if err := v2.Connect(); err != nil {
		t.Fatal(err)
	}
	defer v2.Conn.Close()

	resp, err := v2.Get([]string{
		"1.3.6.1.2.1.43.11.1.1.5.1.2",     // absent instance of existing supply column -> NoSuchInstance
		"1.3.6.1.2.1.43.11.1.1.99.1.1",    // unknown table column -> NoSuchObject
		"1.3.6.1.2.1.1.1.1",               // missing instance of known scalar (.0) -> NoSuchInstance
		oidPrtMarkerLifeCount,             // explicitly omitted captured OID -> NoSuchInstance
		"1.3.6.1.4.1.11.2.3.9.1.1.99.0",   // unknown enterprise OID -> NoSuchObject
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	want := []gosnmp.Asn1BER{
		gosnmp.NoSuchInstance,
		gosnmp.NoSuchObject,
		gosnmp.NoSuchInstance,
		gosnmp.NoSuchInstance,
		gosnmp.NoSuchObject,
	}
	for i, w := range want {
		if resp.Variables[i].Type != w {
			t.Errorf("var[%d] (%s): got %v, want %v", i, resp.Variables[i].Name, resp.Variables[i].Type, w)
		}
	}
}

func TestErrorBytes_InvalidTypeOrEmptyNotHealthy(t *testing.T) {
	stEmpty, err := LoadProfile(ProfileGeneric)
	if err != nil {
		t.Fatal(err)
	}
	if err := stEmpty.upsertEntry(OIDEntry{OID: oidHrPrinterDetectedErrorState, Type: TypeOctetString, Value: ""}); err != nil {
		t.Fatal(err)
	}
	sumEmpty := BuildDerivedSummary(stEmpty)
	if sumEmpty.ErrorStatePresent {
		t.Errorf("empty error payload must not report ErrorStatePresent=true")
	}

	stWrongType, err := LoadProfile(ProfileGeneric)
	if err != nil {
		t.Fatal(err)
	}
	if err := stWrongType.upsertEntry(OIDEntry{OID: oidHrPrinterDetectedErrorState, Type: TypeInteger, Value: 0}); err != nil {
		t.Fatal(err)
	}
	sumWrong := BuildDerivedSummary(stWrongType)
	if sumWrong.ErrorStatePresent {
		t.Errorf("wrong ASN.1 type for error payload must not report ErrorStatePresent=true")
	}
}

func TestResetAndProfileMutationSerialization(t *testing.T) {
	tempDir := t.TempDir()
	bin := filepath.Join(tempDir, "snmp_responder_ser")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build snmp_responder failed: %v\n%s", err, out)
	}
	stateFile := filepath.Join(tempDir, "ser.json")
	if out, err := exec.Command(bin, "reset", "-state", stateFile, "-profile", "generic").CombinedOutput(); err != nil {
		t.Fatalf("initial reset failed: %v\n%s", err, out)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = exec.Command(bin, "set", "-state", stateFile, "-counter-inc", "1").Run()
		}()
		go func() {
			defer wg.Done()
			if out, err := exec.Command(bin, "reset", "-state", stateFile).CombinedOutput(); err != nil {
				t.Errorf("concurrent reset failed: %v\n%s", err, out)
			}
		}()
	}
	wg.Wait()

	// Final state on disk must be valid and belong to generic profile
	store, err := OpenExistingStateStore(stateFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("state corrupted after concurrent set/reset: %v", err)
	}
	if store.GetState().Profile != ProfileGeneric {
		t.Errorf("expected generic profile, got %q", store.GetState().Profile)
	}
}

func TestCommitHPImpression_AtomicProgressionAndFailClosed(t *testing.T) {
	tempDir := t.TempDir()
	stateFile := filepath.Join(tempDir, "hp_exec.json")

	// Reset to immutable hp-1020w profile (tray level=-2, max=150, counter=68544, unit=7)
	store, err := NewStateStore(stateFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}

	// 1. Uninitialized paper level (-2) must fail closed without advancing counter
	if _, err := store.CommitHPImpression(ProfileHP1020W); err == nil {
		t.Fatalf("expected CommitHPImpression to fail on uninitialized paper level -2")
	}

	// 2. Load 2 sheets, set status=idle(3), clear noPaper, commit 2 impressions -> counter 68546, paper 0, atomic noPaper on final sheet
	if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		if err := st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 3}); err != nil {
			return err
		}
		if err := st.writeErrorBytes(0, 0, false); err != nil {
			return err
		}
		return st.upsertEntry(OIDEntry{OID: oidPrtInputCurrentLevel, Type: TypeInteger, Value: 2})
	}); err != nil {
		t.Fatalf("load paper failed: %v", err)
	}
	r1, err := store.CommitHPImpression(ProfileHP1020W)
	if err != nil || r1.Counter != 68545 || r1.PaperLevel != 1 {
		t.Fatalf("impression 1 mismatch: res=%+v err=%v", r1, err)
	}
	r2, err := store.CommitHPImpression(ProfileHP1020W)
	if err != nil || r2.Counter != 68546 || r2.PaperLevel != 0 {
		t.Fatalf("impression 2 mismatch (final sheet allowed): res=%+v err=%v", r2, err)
	}
	stAfterFinal := store.GetState()
	if b0, _, ok := stAfterFinal.errorBytes(); !ok || (b0&FlagNoPaper) == 0 {
		t.Fatalf("expected immediate noPaper bit after committing final sheet, got b0=0x%02x ok=%v", b0, ok)
	}

	// 3. Third impression at 0 sheets must return errPaperEmpty, atomically set noPaper+status=1, and leave counter at 68546
	if _, err := store.CommitHPImpression(ProfileHP1020W); err != errPaperEmpty {
		t.Fatalf("expected errPaperEmpty at 0 sheets, got %v", err)
	}
	reloaded, err := OpenExistingStateStore(stateFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("OpenExistingStateStore failed: %v", err)
	}
	reloadedState := reloaded.GetState()
	if v, _ := toUint32(reloadedState.findEntry(oidPrtMarkerLifeCount).Value); v != 68546 {
		t.Fatalf("counter changed on failed impression: got %d, want 68546", v)
	}
	if b0, _, ok := reloadedState.errorBytes(); !ok || (b0&FlagNoPaper) == 0 {
		t.Fatalf("expected noPaper error bit after depletion, got b0=0x%02x ok=%v", b0, ok)
	}

	// 4. Blocking faults (jammed, noToner, outputFull, markerSupplyMissing, unrecognized bit) prevent commit
	for _, tc := range []struct {
		name string
		b0   byte
		b1   byte
	}{
		{"jammed", FlagJammed, 0},
		{"noToner", FlagNoToner, 0},
		{"outputFull", 0, FlagOutputFull},
		{"markerSupplyMissing", 0, FlagMarkerSupplyMissing},
		{"unrecognizedBit", 0, 0x01},
	} {
		if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
			_ = st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 3})
			_ = st.upsertEntry(OIDEntry{OID: oidPrtInputCurrentLevel, Type: TypeInteger, Value: 10})
			return st.writeErrorBytes(tc.b0, tc.b1, tc.b1 != 0)
		}); err != nil {
			t.Fatalf("set %s failed: %v", tc.name, err)
		}
		if _, err := store.CommitHPImpression(ProfileHP1020W); err == nil {
			t.Fatalf("expected CommitHPImpression to fail when %s is active", tc.name)
		}
	}

	// 6. Wrong tray unit (!= 8) and non-ready hrPrinterStatus=1 (stopped) are rejected
	if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		_ = st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 3})
		_ = st.writeErrorBytes(0, 0, false)
		return st.upsertEntry(OIDEntry{OID: oidPrtInputDimUnit, Type: TypeInteger, Value: 3})
	}); err != nil {
		t.Fatalf("set tray unit failed: %v", err)
	}
	if _, err := store.CommitHPImpression(ProfileHP1020W); err == nil {
		t.Fatalf("expected CommitHPImpression to fail for tray unit != 8")
	}
	if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		_ = st.upsertEntry(OIDEntry{OID: oidPrtInputDimUnit, Type: TypeInteger, Value: 8})
		return st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 1})
	}); err != nil {
		t.Fatalf("set stopped status failed: %v", err)
	}
	if _, err := store.CommitHPImpression(ProfileHP1020W); err == nil {
		t.Fatalf("expected CommitHPImpression to fail for stopped hrPrinterStatus=1")
	}

	// 7. Counter32 rollover (4294967295 -> 0), printing->idle FinishHPExecution, and controlled interruption
	if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		_ = st.upsertEntry(OIDEntry{OID: oidHrPrinterStatus, Type: TypeInteger, Value: 3})
		_ = st.upsertEntry(OIDEntry{OID: oidPrtInputDimUnit, Type: TypeInteger, Value: 8})
		_ = st.writeErrorBytes(0, 0, false)
		return st.upsertEntry(OIDEntry{OID: oidPrtMarkerLifeCount, Type: TypeCounter32, Value: ^uint32(0)})
	}); err != nil {
		t.Fatalf("set max uint32 failed: %v", err)
	}
	rRoll, err := store.CommitHPImpression(ProfileHP1020W)
	if err != nil || rRoll.Counter != 0 || rRoll.PaperLevel != 9 {
		t.Fatalf("Counter32 rollover mismatch: res=%+v err=%v", rRoll, err)
	}
	st1 := store.GetState()
	if stVal, _ := toInt32(st1.findEntry(oidHrPrinterStatus).Value); stVal != 4 {
		t.Fatalf("expected hrPrinterStatus=4 (printing) after commit, got %d", stVal)
	}
	if err := store.FinishHPExecution(ProfileHP1020W, false); err != nil {
		t.Fatalf("FinishHPExecution failed: %v", err)
	}
	st2 := store.GetState()
	if stVal, _ := toInt32(st2.findEntry(oidHrPrinterStatus).Value); stVal != 3 {
		t.Fatalf("expected hrPrinterStatus=3 (idle) after FinishHPExecution, got %d", stVal)
	}

	// 7. Generic profile rejected
	genFile := filepath.Join(tempDir, "gen.json")
	genStore, err := NewStateStore(genFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore generic failed: %v", err)
	}
	if _, err := genStore.CommitHPImpression(ProfileHP1020W); err == nil {
		t.Fatalf("expected generic profile to fail CommitHPImpression")
	}
}

func readReloadedState(t *testing.T, store *StateStore) RuntimeState {
	t.Helper()
	store.ReloadIfChanged()
	return store.GetState()
}

func assertHPPaperAlertPresent(t *testing.T, st RuntimeState, wantPresent bool) {
	t.Helper()
	found := 0
	for _, want := range hpPaperEmptyAlertEntries {
		e := st.findEntry(want.OID)
		if e != nil {
			found++
			if wantPresent {
				if e.Type != want.Type || fmt.Sprintf("%v", e.Value) != fmt.Sprintf("%v", want.Value) {
					t.Fatalf("alert OID %s mismatch: got (%s, %v), want (%s, %v)", want.OID, e.Type, e.Value, want.Type, want.Value)
				}
			}
		}
	}
	if wantPresent && found != len(hpPaperEmptyAlertEntries) {
		t.Fatalf("expected all %d HP paper-empty alert OIDs present, found %d", len(hpPaperEmptyAlertEntries), found)
	}
	if !wantPresent && found != 0 {
		t.Fatalf("expected 0 HP paper-empty alert OIDs present, found %d", found)
	}
}

func TestHPPaperAlertLifecycle(t *testing.T) {
	tempDir := t.TempDir()
	hpState := filepath.Join(tempDir, "hp_alert.json")
	store, err := NewStateStore(hpState, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}

	// 1. Original HP profile fidelity: initial captured state has 0x40 + alert 1.10
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// Add an unrelated alert row 1.11 and an unrelated omitted OID to verify preservation
	if err := store.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		if err := st.upsertEntry(OIDEntry{OID: "1.3.6.1.2.1.43.18.1.1.7.1.11", Type: TypeInteger, Value: 999}); err != nil {
			return err
		}
		if err := st.upsertEntry(OIDEntry{OID: "1.3.6.1.2.1.43.18.1.1.8.1.11", Type: TypeOctetString, Value: "UNRELATED ALERT"}); err != nil {
			return err
		}
		return st.upsertEntry(OIDEntry{OID: "1.3.6.1.4.1.99999.2.0", Type: TypeInteger, Value: 42, Omitted: true})
	}); err != nil {
		t.Fatalf("seed unrelated alert failed: %v", err)
	}

	// 2. Loading 150 sheets alone must NOT conceal active no_paper fault
	cmdSet([]string{"-state", hpState, "-paper-level", "150"})
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// 3. Clearing errors after loading 150 sheets removes complete 1.10 row, preserves unrelated alert & omitted OID
	cmdSet([]string{"-state", hpState, "-status", "idle", "-clear-all-errors"})
	stCleared := readReloadedState(t, store)
	assertHPPaperAlertPresent(t, stCleared, false)
	if e := stCleared.findEntry("1.3.6.1.2.1.43.18.1.1.7.1.11"); e == nil {
		t.Fatalf("expected unrelated alert 1.11 preserved")
	}
	if e := stCleared.findEntry("1.3.6.1.4.1.99999.2.0"); e == nil || !e.Omitted {
		t.Fatalf("expected unrelated omitted OID preserved")
	}

	// Repeated clearance is idempotent
	cmdSet([]string{"-state", hpState, "-status", "idle", "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, store), false)

	// 4. SNMP GET / WALK visibility when cleared vs active
	srv, err := NewServer("127.0.0.1", 0, "public", store, filepath.Join(tempDir, "hp_alert.pid"))
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start failed: %v", err)
	}
	defer srv.Stop()
	client := &gosnmp.GoSNMP{
		Target:    "127.0.0.1",
		Port:      uint16(srv.Port()),
		Community: "public",
		Version:   gosnmp.Version2c,
		Timeout:   2 * time.Second,
		Retries:   1,
	}
	if err := client.Connect(); err != nil {
		t.Fatalf("SNMP Connect failed: %v", err)
	}
	defer client.Conn.Close()

	// Walk prtAlertTable while cleared: 1.10 must be absent, 1.11 present
	walkedCleared := map[string]bool{}
	if err := client.Walk(oidSubtreePrtAlert, func(pdu gosnmp.SnmpPDU) error {
		walkedCleared[normalizeOID(pdu.Name)] = true
		return nil
	}); err != nil {
		t.Fatalf("SNMP Walk cleared failed: %v", err)
	}
	if walkedCleared["1.3.6.1.2.1.43.18.1.1.8.1.10"] || !walkedCleared["1.3.6.1.2.1.43.18.1.1.8.1.11"] {
		t.Fatalf("unexpected cleared walk state: %+v", walkedCleared)
	}
	getCleared, err := client.Get([]string{"1.3.6.1.2.1.43.18.1.1.7.1.10", "1.3.6.1.2.1.43.18.1.1.8.1.10"})
	if err != nil || getCleared.Variables[0].Type != gosnmp.NoSuchInstance || getCleared.Variables[1].Type != gosnmp.NoSuchInstance {
		t.Fatalf("expected NoSuchInstance for cleared 1.10 GET, got err=%v vars=%+v", err, getCleared)
	}

	// 5. Explicit paper-empty injection with positive inventory (150) + unrelated door_open flag
	cmdSet([]string{"-state", hpState, "-status", "other", "-set-error", "no_paper,door_open"})
	cmdSet([]string{"-state", hpState, "-status", "other", "-set-error", "no_paper,door_open"}) // idempotent repeat
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// Walk prtAlertTable while active: 1.10 must be visible
	walkedActive := map[string]bool{}
	if err := client.Walk(oidSubtreePrtAlert, func(pdu gosnmp.SnmpPDU) error {
		walkedActive[normalizeOID(pdu.Name)] = true
		return nil
	}); err != nil {
		t.Fatalf("SNMP Walk active failed: %v", err)
	}
	if !walkedActive["1.3.6.1.2.1.43.18.1.1.7.1.10"] || !walkedActive["1.3.6.1.2.1.43.18.1.1.8.1.10"] {
		t.Fatalf("expected 1.10 visible in active walk: %+v", walkedActive)
	}

	// Clearing only no_paper preserves unrelated door_open flag and removes 1.10
	cmdSet([]string{"-state", hpState, "-clear-error", "no_paper"})
	stDoorOnly := readReloadedState(t, store)
	assertHPPaperAlertPresent(t, stDoorOnly, false)
	if b0, _, _ := stDoorOnly.errorBytes(); b0&FlagDoorOpen == 0 {
		t.Fatalf("expected unrelated door_open flag preserved, got b0=0x%02x", b0)
	}
	cmdSet([]string{"-state", hpState, "-status", "idle", "-clear-all-errors"})

	// 6. Final-sheet consumption (1 -> 0) atomically establishes 1.10
	cmdSet([]string{"-state", hpState, "-paper-level", "1"})
	resLast, err := store.CommitHPImpression(ProfileHP1020W)
	if err != nil || resLast.PaperLevel != 0 {
		t.Fatalf("expected final sheet commit 1->0, got res=%+v err=%v", resLast, err)
	}
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// Zero inventory with -clear-all-errors must NOT remove 1.10
	cmdSet([]string{"-state", hpState, "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// Attempted impression with zero inventory retains 1.10 and returns errPaperEmpty
	if _, err := store.CommitHPImpression(ProfileHP1020W); !errors.Is(err, errPaperEmpty) {
		t.Fatalf("expected errPaperEmpty on 0 sheets, got %v", err)
	}
	assertHPPaperAlertPresent(t, readReloadedState(t, store), true)

	// 7. Refill and recovery removes 1.10 and persists across StateStore restart
	cmdSet([]string{"-state", hpState, "-paper-level", "150"})
	cmdSet([]string{"-state", hpState, "-status", "idle", "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, store), false)

	restartedStore, err := NewStateStore(hpState, ProfileHP1020W)
	if err != nil {
		t.Fatalf("restart NewStateStore failed: %v", err)
	}
	assertHPPaperAlertPresent(t, restartedStore.GetState(), false)

	// 8. Profile reset restores original captured state including 1.10
	if _, err := restartedStore.Reset(ProfileHP1020W); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	assertHPPaperAlertPresent(t, restartedStore.GetState(), true)

	// 9. Generic profile isolation: no_paper / paper-level 0 never creates HP alert 1.10
	genFile := filepath.Join(tempDir, "gen_alert.json")
	genStore, err := NewStateStore(genFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore generic failed: %v", err)
	}
	cmdSet([]string{"-state", genFile, "-status", "other", "-set-error", "no_paper"})
	assertHPPaperAlertPresent(t, readReloadedState(t, genStore), false)

	// 10. Unknown (-2) and omitted inventory must NOT clear an existing alert
	unkFile := filepath.Join(tempDir, "hp_unknown_inv.json")
	unkStore, err := NewStateStore(unkFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore unknown inv failed: %v", err)
	}
	// Initial hp-1020w has paper=-2 (unknown) and 0x40; clearing error flags with unknown inventory must preserve alert 1.10
	cmdSet([]string{"-state", unkFile, "-status", "idle", "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, unkStore), true)

	// Omitted inventory with active alert and cleared error flags must preserve alert 1.10
	cmdSet([]string{"-state", unkFile, "-paper-level", "150", "-set-error", "no_paper"})
	cmdSet([]string{"-state", unkFile, "-omit-oid", oidPrtInputCurrentLevel})
	cmdSet([]string{"-state", unkFile, "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, unkStore), true)

	// 11. Unavailable/omitted error flags must NOT clear an existing alert even with positive inventory
	unavailFlagsFile := filepath.Join(tempDir, "hp_unavail_flags.json")
	unavailFlagsStore, err := NewStateStore(unavailFlagsFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore unavail flags failed: %v", err)
	}
	cmdSet([]string{"-state", unavailFlagsFile, "-omit-oid", "1.3.6.1.2.1.25.3.5.1.2.1"})
	cmdSet([]string{"-state", unavailFlagsFile, "-paper-level", "150"})
	assertHPPaperAlertPresent(t, readReloadedState(t, unavailFlagsStore), true)

	// 12. Zero-inventory CommitHPImpression starting with an absent alert must establish 1.10 without incrementing odometer
	zeroAbsentFile := filepath.Join(tempDir, "hp_zero_absent.json")
	zeroAbsentStore, err := NewStateStore(zeroAbsentFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore zero absent failed: %v", err)
	}
	// Clear normally with 150 sheets, then set paper=0 and strip 1.10 manually to simulate absent alert
	cmdSet([]string{"-state", zeroAbsentFile, "-paper-level", "150", "-status", "idle", "-clear-all-errors"})
	if err := zeroAbsentStore.UpdateExistingStateForProfile(ProfileHP1020W, func(st *RuntimeState) error {
		if err := st.upsertEntry(OIDEntry{OID: oidPrtInputCurrentLevel, Type: TypeInteger, Value: 0}); err != nil {
			return err
		}
		return st.writeErrorBytes(0, 0, false)
	}); err != nil {
		t.Fatalf("seed zero-absent state failed: %v", err)
	}
	assertHPPaperAlertPresent(t, readReloadedState(t, zeroAbsentStore), false)
	lifeBefore := uint32(0)
	stBeforeZero := readReloadedState(t, zeroAbsentStore)
	if e := stBeforeZero.findEntry(oidPrtMarkerLifeCount); e != nil {
		lifeBefore, _ = toUint32(e.Value)
	}
	if _, err := zeroAbsentStore.CommitHPImpression(ProfileHP1020W); !errors.Is(err, errPaperEmpty) {
		t.Fatalf("expected errPaperEmpty on zero-inventory impression, got %v", err)
	}
	stAfterZero := readReloadedState(t, zeroAbsentStore)
	assertHPPaperAlertPresent(t, stAfterZero, true)
	if e := stAfterZero.findEntry(oidPrtMarkerLifeCount); e == nil {
		t.Fatalf("missing odometer after zero-inventory impression")
	} else if lifeAfter, _ := toUint32(e.Value); lifeAfter != lifeBefore {
		t.Fatalf("odometer must not increment on zero-inventory impression: before=%d after=%d", lifeBefore, lifeAfter)
	}

	// 13. inputTrayEmpty (Byte 1) flag independently establishes and clears 1.10
	trayEmptyFile := filepath.Join(tempDir, "hp_tray_empty_flag.json")
	trayEmptyStore, err := NewStateStore(trayEmptyFile, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore tray empty failed: %v", err)
	}
	cmdSet([]string{"-state", trayEmptyFile, "-paper-level", "150", "-status", "idle", "-clear-all-errors"})
	assertHPPaperAlertPresent(t, readReloadedState(t, trayEmptyStore), false)
	cmdSet([]string{"-state", trayEmptyFile, "-set-error", "input_tray_empty"})
	assertHPPaperAlertPresent(t, readReloadedState(t, trayEmptyStore), true)
	cmdSet([]string{"-state", trayEmptyFile, "-clear-error", "input_tray_empty"})
	assertHPPaperAlertPresent(t, readReloadedState(t, trayEmptyStore), false)
}

func TestHPDeviceStatusRecovery(t *testing.T) {
	tempDir := t.TempDir()
	hpState := filepath.Join(tempDir, "hp_dev_status.json")
	store, err := NewStateStore(hpState, ProfileHP1020W)
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}

	readDevStatus := func() int {
		st := readReloadedState(t, store)
		e := st.findEntry("1.3.6.1.2.1.25.3.2.1.5.1")
		if e == nil {
			t.Fatalf("missing hrDeviceStatus.1")
		}
		v, err := toInt32(e.Value)
		if err != nil {
			t.Fatalf("invalid hrDeviceStatus.1: %v", err)
		}
		return v
	}

	// 1. Original captured HP profile has hrDeviceStatus=5 (down)
	if got := readDevStatus(); got != 5 {
		t.Fatalf("expected initial hrDeviceStatus=5, got %d", got)
	}

	// 2. Explicit recovery requires valid positive paper inventory and cleared blocking SNMP faults
	if err := store.UpdateStateForProfile(ProfileHP1020W, func(s *RuntimeState) error {
		cur := s.findEntry(oidPrtInputCurrentLevel)
		if cur == nil {
			return fmt.Errorf("missing paper level")
		}
		return nil
	}); err != nil {
		t.Fatalf("check failed: %v", err)
	}

	// Attempt via subprocess snmp_responder set -device-status 2 while paper=-2 and 0x40 are active -> must fail
	binOut := filepath.Join(tempDir, "snmp_responder_test_bin")
	buildCmd := exec.Command("go", "build", "-o", binOut, ".")
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v (%s)", err, string(out))
	}

	runSet := func(wantErr bool, args ...string) {
		t.Helper()
		fullArgs := append([]string{"set", "-state", hpState}, args...)
		c := exec.Command(binOut, fullArgs...)
		out, err := c.CombinedOutput()
		if wantErr && err == nil {
			t.Fatalf("expected error for set %v, succeeded: %s", args, string(out))
		}
		if !wantErr && err != nil {
			t.Fatalf("unexpected error for set %v: %v (%s)", args, err, string(out))
		}
	}

	// Fails while paper=-2 and noPaper=0x40
	runSet(true, "-device-status", "2")
	// Fails with paper=150 but noPaper=0x40 still active
	runSet(true, "-paper-level", "150", "-device-status", "2")
	// Fails with paper=0 and cleared errors
	runSet(true, "-paper-level", "0", "-clear-all-errors", "-device-status", "2")

	// Succeeds atomically with positive paper (150) and cleared errors
	runSet(false, "-paper-level", "150", "-status", "idle", "-clear-all-errors", "-cover-status", "4", "-offline", "false", "-device-status", "2")
	if got := readDevStatus(); got != 2 {
		t.Fatalf("expected hrDeviceStatus=2 after explicit recovery, got %d", got)
	}

	// 3. Offline -> explicit combined recovery, and attempted recovery while offline leaves persisted state unchanged
	runSet(false, "-offline", "true")
	runSet(true, "-status", "printing", "-device-status", "2") // must reject without committing -status printing
	stAfterFailOffline := readReloadedState(t, store)
	if !stAfterFailOffline.Offline {
		t.Fatalf("expected Offline=true preserved after failed recovery")
	}
	if v, _ := toInt32(stAfterFailOffline.findEntry(oidHrPrinterStatus).Value); v != 3 {
		t.Fatalf("expected hrPrinterStatus=3 preserved after failed atomic recovery, got %d", v)
	}
	// Combined -offline false -device-status 2 succeeds atomically
	runSet(false, "-offline", "false", "-device-status", "2")
	stAfterCombined := readReloadedState(t, store)
	if stAfterCombined.Offline {
		t.Fatalf("expected Offline=false after combined recovery")
	}
	if got := readDevStatus(); got != 2 {
		t.Fatalf("expected hrDeviceStatus=2 after combined recovery, got %d", got)
	}

	// Failed recovery with paper=0 must not partially commit -status idle or -clear-all-errors
	runSet(false, "-paper-level", "0", "-status", "other", "-set-error", "no_paper")
	runSet(true, "-status", "idle", "-clear-all-errors", "-device-status", "2")
	stAfterFailZero := readReloadedState(t, store)
	if v, _ := toInt32(stAfterFailZero.findEntry(oidHrPrinterStatus).Value); v != 1 {
		t.Fatalf("expected hrPrinterStatus=1 preserved after failed zero-paper recovery, got %d", v)
	}
	if b0, _, _ := stAfterFailZero.errorBytes(); b0&FlagNoPaper == 0 {
		t.Fatalf("expected noPaper flag preserved after failed zero-paper recovery, got 0x%02x", b0)
	}
	runSet(false, "-paper-level", "150", "-status", "idle", "-clear-all-errors", "-device-status", "2")

	// 3b. Both coverOpen (3) and interlockOpen (5) must block hrDeviceStatus=2 recovery
	runSet(false, "-device-status", "5", "-cover-status", "3")
	runSet(true, "-device-status", "2")
	if got := readDevStatus(); got != 5 {
		t.Fatalf("expected hrDeviceStatus=5 preserved while coverOpen (3), got %d", got)
	}
	runSet(false, "-cover-status", "5")
	runSet(true, "-device-status", "2")
	if got := readDevStatus(); got != 5 {
		t.Fatalf("expected hrDeviceStatus=5 preserved while interlockOpen (5), got %d", got)
	}
	runSet(false, "-cover-status", "4", "-device-status", "2")
	if got := readDevStatus(); got != 2 {
		t.Fatalf("expected hrDeviceStatus=2 after closing cover/interlock, got %d", got)
	}

	// 4. Independent device-down injection persists across ordinary mutations
	runSet(false, "-device-status", "5")
	if got := readDevStatus(); got != 5 {
		t.Fatalf("expected hrDeviceStatus=5 after injection, got %d", got)
	}
	runSet(false, "-paper-level", "120", "-status", "idle")
	if got := readDevStatus(); got != 5 {
		t.Fatalf("ordinary set must not clear hrDeviceStatus=5, got %d", got)
	}
	if _, err := store.CommitHPImpression(ProfileHP1020W); err != nil {
		t.Fatalf("CommitHPImpression failed: %v", err)
	}
	if err := store.FinishHPExecution(ProfileHP1020W, false); err != nil {
		t.Fatalf("FinishHPExecution failed: %v", err)
	}
	runSet(false, "-restart")
	if got := readDevStatus(); got != 5 {
		t.Fatalf("CommitHPImpression/FinishHPExecution/restart must not clear hrDeviceStatus=5, got %d", got)
	}

	// 5. Intentional OID omission is preserved
	runSet(false, "-omit-oid", "1.3.6.1.2.1.25.3.2.1.5.1")
	stOmit := readReloadedState(t, store)
	if e := stOmit.findEntry("1.3.6.1.2.1.25.3.2.1.5.1"); e == nil || !e.Omitted {
		t.Fatalf("expected hrDeviceStatus.1 omission preserved")
	}

	// 6. Profile reset restores exact captured hrDeviceStatus=5 and non-omitted state
	if _, err := store.Reset(ProfileHP1020W); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	stReset := readReloadedState(t, store)
	eReset := stReset.findEntry("1.3.6.1.2.1.25.3.2.1.5.1")
	if eReset == nil || eReset.Omitted {
		t.Fatalf("expected un-omitted hrDeviceStatus.1 after reset")
	}
	if v, _ := toInt32(eReset.Value); v != 5 {
		t.Fatalf("expected hrDeviceStatus=5 after reset, got %d", v)
	}

	// 7. Generic profile isolation
	genFile := filepath.Join(tempDir, "gen_dev.json")
	genStore, err := NewStateStore(genFile, ProfileGeneric)
	if err != nil {
		t.Fatalf("NewStateStore generic failed: %v", err)
	}
	cGen := exec.Command(binOut, "set", "-state", genFile, "-status", "idle", "-clear-all-errors")
	if out, err := cGen.CombinedOutput(); err != nil {
		t.Fatalf("generic set failed: %v (%s)", err, string(out))
	}
	stGen := readReloadedState(t, genStore)
	if e := stGen.findEntry("1.3.6.1.2.1.25.3.2.1.5.1"); e != nil {
		t.Fatalf("expected generic profile not to introduce hp hrDeviceStatus.1")
	}
}
