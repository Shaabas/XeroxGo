package printer

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"xeroxgo/pkg/contracts"
)

type fakeSnmpSession struct {
	getFunc   func(oids []string) (*gosnmp.SnmpPacket, error)
	walkFunc  func(rootOid string, walkFn gosnmp.WalkFunc) error
	closeFunc func() error
	closed    bool
	gotOIDs   []string
}

func (f *fakeSnmpSession) Get(oids []string) (*gosnmp.SnmpPacket, error) {
	f.gotOIDs = append([]string(nil), oids...)
	if f.getFunc != nil {
		return f.getFunc(oids)
	}
	return nil, errors.New("getFunc not implemented")
}

func (f *fakeSnmpSession) Walk(rootOid string, walkFn gosnmp.WalkFunc) error {
	if f.walkFunc != nil {
		return f.walkFunc(rootOid, walkFn)
	}
	return nil
}

func (f *fakeSnmpSession) Close() error {
	f.closed = true
	if f.closeFunc != nil {
		return f.closeFunc()
	}
	return nil
}

func floatPtrTest(v float64) *float64 {
	return &v
}

func TestDecodeErrorBitmask(t *testing.T) {
	t.Run("empty_slice_returns_zero_flags", func(t *testing.T) {
		flags := DecodeErrorBitmask(nil)
		if flags != (PrinterErrorFlags{}) {
			t.Errorf("expected empty flags for nil input, got %+v", flags)
		}
		flags = DecodeErrorBitmask([]byte{})
		if flags != (PrinterErrorFlags{}) {
			t.Errorf("expected empty flags for empty slice, got %+v", flags)
		}
	})

	t.Run("individual_byte0_bits", func(t *testing.T) {
		tests := []struct {
			name   string
			b0     byte
			verify func(PrinterErrorFlags) bool
		}{
			{"LowPaper_0x80", 0x80, func(f PrinterErrorFlags) bool { return f.LowPaper }},
			{"NoPaper_0x40", 0x40, func(f PrinterErrorFlags) bool { return f.NoPaper }},
			{"LowToner_0x20", 0x20, func(f PrinterErrorFlags) bool { return f.LowToner }},
			{"NoToner_0x10", 0x10, func(f PrinterErrorFlags) bool { return f.NoToner }},
			{"DoorOpen_0x08", 0x08, func(f PrinterErrorFlags) bool { return f.DoorOpen }},
			{"Jammed_0x04", 0x04, func(f PrinterErrorFlags) bool { return f.Jammed }},
			{"Offline_0x02", 0x02, func(f PrinterErrorFlags) bool { return f.Offline }},
			{"ServiceRequested_0x01", 0x01, func(f PrinterErrorFlags) bool { return f.ServiceRequested }},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				flags := DecodeErrorBitmask([]byte{tc.b0})
				if !tc.verify(flags) {
					t.Errorf("expected flag for 0x%02X to be true, got %+v", tc.b0, flags)
				}
			})
		}
	})

	t.Run("individual_byte1_bits", func(t *testing.T) {
		tests := []struct {
			name   string
			b1     byte
			verify func(PrinterErrorFlags) bool
		}{
			{"InputTrayMissing_0x80", 0x80, func(f PrinterErrorFlags) bool { return f.InputTrayMissing }},
			{"OutputTrayMissing_0x40", 0x40, func(f PrinterErrorFlags) bool { return f.OutputTrayMissing }},
			{"MarkerSupplyMissing_0x20", 0x20, func(f PrinterErrorFlags) bool { return f.MarkerSupplyMissing }},
			{"OutputNearFull_0x10", 0x10, func(f PrinterErrorFlags) bool { return f.OutputNearFull }},
			{"OutputFull_0x08", 0x08, func(f PrinterErrorFlags) bool { return f.OutputFull }},
			{"InputTrayEmpty_0x04", 0x04, func(f PrinterErrorFlags) bool { return f.InputTrayEmpty }},
			{"OverduePreventMaint_0x02", 0x02, func(f PrinterErrorFlags) bool { return f.OverduePreventMaint }},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				flags := DecodeErrorBitmask([]byte{0x00, tc.b1})
				if !tc.verify(flags) {
					t.Errorf("expected flag for byte1 0x%02X to be true, got %+v", tc.b1, flags)
				}
			})
		}
	})

	t.Run("combined_bits_and_immutability", func(t *testing.T) {
		orig := []byte{0x40 | 0x04, 0x08 | 0x04} // NoPaper + Jammed, OutputFull + InputTrayEmpty
		copyBuf := append([]byte(nil), orig...)

		flags := DecodeErrorBitmask(orig)
		if !flags.NoPaper || !flags.Jammed || !flags.OutputFull || !flags.InputTrayEmpty {
			t.Errorf("missing expected combined flags: %+v", flags)
		}
		if flags.DoorOpen || flags.LowPaper || flags.Offline {
			t.Errorf("unexpected extra flags set: %+v", flags)
		}

		_ = DecodeErrorBitmask(orig)
		if !bytes.Equal(orig, copyBuf) {
			t.Errorf("input slice modified: got %v, want %v", orig, copyBuf)
		}
	})
}

func TestDynamicSNMP_StatusAndErrorBitmaskMapping(t *testing.T) {
	now := time.Now().UTC()

	statusTests := []struct {
		statusVal int
		wantState string
		wantFault bool
	}{
		{3, "IDLE", false},
		{4, "PRINTING", false},
		{5, "WARMING_UP", false},
		{1, "UNKNOWN", false},
		{2, "UNKNOWN", false},
	}

	for _, tc := range statusTests {
		probe := &SNMPProbeResult{
			TargetHost: "10.0.0.10",
			Printers: []SNMPPrinterDevice{{
				Index:        "1",
				DeviceStatus: 2,
				Status:       tc.statusVal,
			}},
		}
		obs := EvaluateSNMPProbe(probe, 200, now)
		if obs.Health.State != tc.wantState {
			t.Errorf("statusVal=%d State = %s, want %s", tc.statusVal, obs.Health.State, tc.wantState)
		}
		if obs.HasBlockingFault != tc.wantFault {
			t.Errorf("statusVal=%d HasBlockingFault = %v, want %v", tc.statusVal, obs.HasBlockingFault, tc.wantFault)
		}
	}

	bitTests := []struct {
		name         string
		errorBytes   []byte
		wantTray     string
		wantCover    bool
		wantJam      bool
		wantBinFull  bool
		wantFault    bool
	}{
		{"low_paper", []byte{0x80}, "LOW", false, false, false, false},
		{"no_paper", []byte{0x40}, "EMPTY", false, false, false, true},
		{"low_toner", []byte{0x20}, "OK", false, false, false, false},
		{"no_toner", []byte{0x10}, "OK", false, false, false, true},
		{"door_open", []byte{0x08}, "OK", true, false, false, true},
		{"paper_jam", []byte{0x04}, "OK", false, true, false, true},
		{"service_requested", []byte{0x01}, "OK", false, false, false, false},
		{"output_bin_full", []byte{0x00, 0x08}, "OK", false, false, true, true},
		{"input_tray_empty_byte1", []byte{0x00, 0x04}, "EMPTY", false, false, false, true},
		{"door_open_and_jam", []byte{0x08 | 0x04}, "OK", true, true, false, true},
	}

	for _, tc := range bitTests {
		t.Run(tc.name, func(t *testing.T) {
			flags := DecodeErrorBitmask(tc.errorBytes)
			probe := &SNMPProbeResult{
				TargetHost: "10.0.0.10",
				Printers: []SNMPPrinterDevice{{
					Index:        "1",
					DeviceStatus: 2,
					Status:       3,
					ErrorRaw:     tc.errorBytes,
					ErrorFlags:   flags,
				}},
			}
			obs := EvaluateSNMPProbe(probe, 250, now)
			if obs.Health.PaperTrayStatus != tc.wantTray {
				t.Errorf("PaperTrayStatus = %s, want %s", obs.Health.PaperTrayStatus, tc.wantTray)
			}
			if obs.Health.CoverOpen != tc.wantCover {
				t.Errorf("CoverOpen = %v, want %v", obs.Health.CoverOpen, tc.wantCover)
			}
			if obs.Health.PaperJam != tc.wantJam {
				t.Errorf("PaperJam = %v, want %v", obs.Health.PaperJam, tc.wantJam)
			}
			if obs.Health.OutputBinFull != tc.wantBinFull {
				t.Errorf("OutputBinFull = %v, want %v", obs.Health.OutputBinFull, tc.wantBinFull)
			}
			if obs.HasBlockingFault != tc.wantFault {
				t.Errorf("HasBlockingFault = %v, want %v", obs.HasBlockingFault, tc.wantFault)
			}
		})
	}
}

func TestDynamicSNMP_MonitorErrorAndSessionLifecycle(t *testing.T) {
	t.Run("uses_estimated_sheets", func(t *testing.T) {
		session := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				if normalizeOID(rootOid) == oidSubtreeHRPrinter {
					return walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.2", Type: gosnmp.Integer, Value: 3})
				}
				return nil
			},
		}
		mon := NewSNMPMonitor(DefaultSNMPConfig(), func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return session, nil
		})
		obs := mon.Poll(context.Background(), 173)
		if !obs.Available || obs.Health.EstimatedSheets != 173 {
			t.Fatalf("expected Available=true and EstimatedSheets=173, got %+v", obs)
		}
		if !session.closed {
			t.Fatal("expected SNMP session closed after Poll")
		}
	})

	t.Run("connect_and_context_failures_fail_closed", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		monCancel := NewSNMPMonitor(DefaultSNMPConfig(), func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return &fakeSnmpSession{}, nil
		})
		obsCancel := monCancel.Poll(cancelCtx, 180)
		if obsCancel.Available || obsCancel.Health.Online || obsCancel.Health.State != "OFFLINE" {
			t.Fatalf("expected unavailable OFFLINE on canceled context, got %+v", obsCancel)
		}

		monErr := NewSNMPMonitor(DefaultSNMPConfig(), func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return nil, errors.New("connection refused")
		})
		obsErr := monErr.Poll(context.Background(), 210)
		if obsErr.Available || obsErr.Health.Online || !strings.Contains(obsErr.Error, "connection refused") {
			t.Fatalf("expected unavailable connection refused error, got %+v", obsErr)
		}
	})

	t.Run("closes_session_even_on_corrupt_get", func(t *testing.T) {
		session := &fakeSnmpSession{
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				return nil, errors.New("corrupt response")
			},
		}
		mon := NewSNMPMonitor(DefaultSNMPConfig(), func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return session, nil
		})
		obs := mon.Poll(context.Background(), 250)
		if obs.Available {
			t.Fatalf("expected Available=false on empty/corrupt SNMP responses")
		}
		if !session.closed {
			t.Error("expected session closed after failure")
		}
	})
}

func TestPollHardwareTelemetry(t *testing.T) {
	ctx := context.Background()

	t.Run("valid_telemetry_with_jam_and_dynamic_lifecount", func(t *testing.T) {
		packet := &gosnmp.SnmpPacket{
			Error: gosnmp.NoError,
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  oidHrPrinterStatus,
					Type:  gosnmp.Integer,
					Value: 3, // IDLE
				},
				{
					Name:  oidHrPrinterDetectedErrorState,
					Type:  gosnmp.OctetString,
					Value: []byte{0x04}, // JAMMED (bit 5)
				},
			},
		}

		session := &fakeSnmpSession{
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				return packet, nil
			},
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				if rootOid == oidSubtreePrtMarker {
					_ = walkFn(gosnmp.SnmpPDU{Name: "1.3.6.1.2.1.43.10.2.1.3.2.3", Type: gosnmp.Integer, Value: 8})
					_ = walkFn(gosnmp.SnmpPDU{Name: "1.3.6.1.2.1.43.10.2.1.4.2.3", Type: gosnmp.Counter32, Value: uint32(68544)})
				}
				return nil
			},
		}
		factory := func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return session, nil
		}

		telem := pollHardwareTelemetryWithFactory(ctx, SNMPConfig{}, factory)
		if !telem.Online {
			t.Fatal("expected telemetry Online = true")
		}
		if telem.StatusState != "IDLE" {
			t.Errorf("StatusState = %q, want IDLE", telem.StatusState)
		}
		if !telem.HasFlags {
			t.Fatal("expected HasFlags = true")
		}
		if !telem.Flags.Jammed {
			t.Errorf("expected Flags.Jammed = true for 0x04")
		}
		if !telem.HasLife {
			t.Fatal("expected HasLife = true")
		}
		if telem.LifeCount != 68544 {
			t.Errorf("LifeCount = %d, want 68544", telem.LifeCount)
		}
		if telem.CounterIndex != "2.3" || telem.CounterUnit != 8 {
			t.Errorf("expected dynamic CounterIndex=2.3, CounterUnit=8, got %q / %d", telem.CounterIndex, telem.CounterUnit)
		}
		if !session.closed {
			t.Error("expected session to be closed")
		}
	})

	t.Run("no_fixed_1_1_fallback_when_marker_table_unavailable", func(t *testing.T) {
		packet := &gosnmp.SnmpPacket{
			Error: gosnmp.NoError,
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  oidHrPrinterStatus,
					Type:  gosnmp.Integer,
					Value: 4, // PRINTING
				},
				{
					Name:  oidHrPrinterDetectedErrorState,
					Type:  gosnmp.OctetString,
					Value: []byte{0x08}, // DoorOpen (bit 4, 0x08)
				},
				{
					Name:  oidPrtMarkerLifeCount,
					Type:  gosnmp.Counter32,
					Value: uint32(99999),
				},
			},
		}

		callCount := 0
		session := &fakeSnmpSession{
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				callCount++
				return packet, nil
			},
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				return errors.New("marker table walk unsupported")
			},
		}
		factory := func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return session, nil
		}

		telem := pollHardwareTelemetryWithFactory(ctx, SNMPConfig{}, factory)
		if !telem.Online {
			t.Fatal("expected telemetry Online = true")
		}
		if telem.StatusState != "PRINTING" {
			t.Errorf("StatusState = %q, want PRINTING", telem.StatusState)
		}
		if !telem.Flags.DoorOpen {
			t.Errorf("expected Flags.DoorOpen = true")
		}
		if telem.HasLife {
			t.Error("expected HasLife = false (must not fall back to fixed 1.1)")
		}
		if callCount != 1 {
			t.Errorf("expected 1 Get call (no 1.1 fallback), got %d", callCount)
		}
	})

	t.Run("canceled_context", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()

		telem := pollHardwareTelemetryWithFactory(cancelCtx, SNMPConfig{}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return &fakeSnmpSession{}, nil
		})
		if telem.Online {
			t.Error("expected Online = false for canceled context")
		}
	})

	t.Run("connection_failure", func(t *testing.T) {
		telem := pollHardwareTelemetryWithFactory(ctx, SNMPConfig{}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return nil, errors.New("network unreachable")
		})
		if telem.Online {
			t.Error("expected Online = false on connection error")
		}
	})
}

func TestEvaluateSNMPProbe_PaperPresenceEvidence(t *testing.T) {
	now := time.Now().UTC()

	mkProbe := func(inputs []SNMPInputTray, flags PrinterErrorFlags) *SNMPProbeResult {
		return &SNMPProbeResult{
			TargetHost: "127.0.0.1",
			Printers: []SNMPPrinterDevice{{
				Index:        "1",
				DeviceStatus: 2,
				Status:       3,
				ErrorRaw:     []byte{0x00},
				ErrorFlags:   flags,
			}},
			Inputs: inputs,
		}
	}

	t.Run("positive_numeric_level", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe([]SNMPInputTray{{
			Index: "1.1", MaxCapacity: 150, CurrentLevel: 120, LevelKnown: true, CapacityKnown: true,
		}}, PrinterErrorFlags{}), 150, now)
		if !obs.InputTrayLevelKnown || obs.InputTrayLevel != 120 || obs.InputTrayPaperPresence != SNMPPaperPresenceKnownPositive {
			t.Fatalf("unexpected obs: known=%v lvl=%d presence=%s", obs.InputTrayLevelKnown, obs.InputTrayLevel, obs.InputTrayPaperPresence)
		}
	})

	t.Run("minus_three_at_least_one_unit", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe([]SNMPInputTray{{
			Index: "1.1", MaxCapacity: 150, CurrentLevel: -3, LevelKnown: false, CapacityKnown: true,
		}}, PrinterErrorFlags{}), 150, now)
		if obs.InputTrayLevelKnown || obs.InputTrayLevel > 0 {
			t.Fatalf("must not represent -3 as known numeric level, got known=%v lvl=%d", obs.InputTrayLevelKnown, obs.InputTrayLevel)
		}
		if obs.InputTrayPaperPresence != SNMPPaperPresenceAtLeastOne || obs.Health.PaperTrayStatus != "OK" {
			t.Fatalf("expected AT_LEAST_ONE/OK, got presence=%s tray=%s", obs.InputTrayPaperPresence, obs.Health.PaperTrayStatus)
		}
	})

	t.Run("zero_empty", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe([]SNMPInputTray{{
			Index: "1.1", MaxCapacity: 150, CurrentLevel: 0, LevelKnown: true, CapacityKnown: true,
		}}, PrinterErrorFlags{}), 150, now)
		if obs.InputTrayPaperPresence != SNMPPaperPresenceEmpty || !obs.HasBlockingFault || obs.Health.PaperTrayStatus != "EMPTY" {
			t.Fatalf("expected EMPTY/blocking, got presence=%s blocking=%v tray=%s", obs.InputTrayPaperPresence, obs.HasBlockingFault, obs.Health.PaperTrayStatus)
		}
	})

	for _, tc := range []struct {
		name   string
		inputs []SNMPInputTray
	}{
		{"minus_one_other", []SNMPInputTray{{Index: "1.1", CurrentLevel: -1, LevelKnown: false}}},
		{"minus_two_unknown", []SNMPInputTray{{Index: "1.1", CurrentLevel: -2, LevelKnown: false}}},
		{"missing_inputs", nil},
		{"malformed_negative", []SNMPInputTray{{Index: "1.1", CurrentLevel: -99, LevelKnown: false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := EvaluateSNMPProbe(mkProbe(tc.inputs, PrinterErrorFlags{}), 150, now)
			if obs.InputTrayLevelKnown || obs.InputTrayPaperPresence != SNMPPaperPresenceInsufficient {
				t.Fatalf("%s: expected INSUFFICIENT and known=false, got presence=%s known=%v", tc.name, obs.InputTrayPaperPresence, obs.InputTrayLevelKnown)
			}
		})
	}

	t.Run("contradictory_empty_tray_prevents_presence", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe([]SNMPInputTray{
			{Index: "1.1", CurrentLevel: -3, LevelKnown: false},
			{Index: "1.2", CurrentLevel: 0, LevelKnown: true},
		}, PrinterErrorFlags{}), 150, now)
		if obs.InputTrayPaperPresence != SNMPPaperPresenceEmpty || !obs.HasBlockingFault {
			t.Fatalf("expected contradictory empty tray to yield EMPTY/blocking, got presence=%s blocking=%v", obs.InputTrayPaperPresence, obs.HasBlockingFault)
		}
	})

	t.Run("discovery_and_cached_polling_preserve_minus_three", func(t *testing.T) {
		var levelPDU gosnmp.SnmpPDU
		levelPDU = gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Integer, Value: -3}
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				switch strings.TrimPrefix(rootOid, ".") {
				case "1.3.6.1.2.1.25.3.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: 2})
				case "1.3.6.1.2.1.25.3.5.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: 3})
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: []byte{0x00}})
				case "1.3.6.1.2.1.43.8.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
					_ = walkFn(levelPDU)
				}
				return nil
			},
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				vars := make([]gosnmp.SnmpPDU, 0, len(oids))
				for _, oid := range oids {
					norm := strings.TrimPrefix(oid, ".")
					switch norm {
					case "1.3.6.1.2.1.25.3.2.1.5.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 2})
					case "1.3.6.1.2.1.25.3.5.1.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
					case "1.3.6.1.2.1.25.3.5.1.2.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
					case "1.3.6.1.2.1.43.8.2.1.9.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
					case "1.3.6.1.2.1.43.8.2.1.10.1.1":
						vars = append(vars, levelPDU)
					default:
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
					}
				}
				return &gosnmp.SnmpPacket{Variables: vars}, nil
			},
		}
		mon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: 1161}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return sess, nil
		})
		// 1st poll: discovery walk
		obs1 := mon.Poll(context.Background(), 150)
		if obs1.InputTrayPaperPresence != SNMPPaperPresenceAtLeastOne || obs1.InputTrayLevelKnown {
			t.Fatalf("discovery poll: expected AT_LEAST_ONE and known=false, got presence=%s known=%v", obs1.InputTrayPaperPresence, obs1.InputTrayLevelKnown)
		}
		// 2nd poll: cached Get
		obs2 := mon.Poll(context.Background(), 150)
		if obs2.InputTrayPaperPresence != SNMPPaperPresenceAtLeastOne || obs2.InputTrayLevelKnown {
			t.Fatalf("cached poll: expected AT_LEAST_ONE and known=false, got presence=%s known=%v", obs2.InputTrayPaperPresence, obs2.InputTrayLevelKnown)
		}
		// Malformed level on cached Get -> INSUFFICIENT
		levelPDU = gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.OctetString, Value: []byte("bad")}
		obs3 := mon.Poll(context.Background(), 150)
		if obs3.InputTrayPaperPresence != SNMPPaperPresenceInsufficient || obs3.InputTrayLevelKnown {
			t.Fatalf("malformed cached poll: expected INSUFFICIENT and known=false, got presence=%s known=%v", obs3.InputTrayPaperPresence, obs3.InputTrayLevelKnown)
		}
	})

	t.Run("strict_tray_level_validation_discovery_and_cached_polling", func(t *testing.T) {
		// Verify pduToPrtInputCurrentLevel rejects non-Integer ASN.1 types, unsigned representations,
		// overflow, and out-of-range negatives while preserving valid Integer32 levels & sentinels.
		wrappedMinusThree := uint64(math.MaxUint64 - 2) // int64(wrappedMinusThree) == -3
		if v, ok := pduToInt64(gosnmp.SnmpPDU{Type: gosnmp.Counter64, Value: uint64(42)}); !ok || v != 42 {
			t.Fatalf("expected generic pduToInt64 Counter64 behavior preserved, got v=%d ok=%v", v, ok)
		}

		badPDUs := []struct {
			name string
			pdu  gosnmp.SnmpPDU
		}{
			{"counter64_wrapping_to_minus3", gosnmp.SnmpPDU{Type: gosnmp.Counter64, Value: wrappedMinusThree}},
			{"counter32_4294967293", gosnmp.SnmpPDU{Type: gosnmp.Counter32, Value: uint32(4294967293)}},
			{"gauge32_150", gosnmp.SnmpPDU{Type: gosnmp.Gauge32, Value: uint32(150)}},
			{"timeticks_100", gosnmp.SnmpPDU{Type: gosnmp.TimeTicks, Value: uint32(100)}},
			{"octet_string", gosnmp.SnmpPDU{Type: gosnmp.OctetString, Value: []byte("-3")}},
			{"integer_with_uint64_value", gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: wrappedMinusThree}},
			{"integer_overflow_above_int32", gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int64(math.MaxInt32) + 1}},
			{"integer_out_of_range_minus4", gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int(-4)}},
			{"integer_underflow_min_int32", gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int64(math.MinInt32)}},
		}
		for _, tc := range badPDUs {
			if v, ok := pduToPrtInputCurrentLevel(tc.pdu); ok {
				t.Fatalf("%s: expected rejection, got v=%d ok=true", tc.name, v)
			}
		}

		goodPDUs := []struct {
			pdu  gosnmp.SnmpPDU
			want int64
		}{
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int(-3)}, -3},
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int32(-2)}, -2},
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int64(-1)}, -1},
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int(0)}, 0},
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int(150)}, 150},
			{gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int64(math.MaxInt32)}, math.MaxInt32},
		}
		for _, tc := range goodPDUs {
			if v, ok := pduToPrtInputCurrentLevel(tc.pdu); !ok || v != tc.want {
				t.Fatalf("expected valid level %d, got v=%d ok=%v", tc.want, v, ok)
			}
		}

		// End-to-end discovery walk + cached polling with Counter64 wrapping to -3:
		// must NEVER fabricate AT_LEAST_ONE in either path.
		levelPDU := gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Counter64, Value: wrappedMinusThree}
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				switch strings.TrimPrefix(rootOid, ".") {
				case "1.3.6.1.2.1.25.3.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: 2})
				case "1.3.6.1.2.1.25.3.5.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: 3})
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: []byte{0x00}})
				case "1.3.6.1.2.1.43.8.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
					_ = walkFn(levelPDU)
				}
				return nil
			},
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				vars := make([]gosnmp.SnmpPDU, 0, len(oids))
				for _, oid := range oids {
					norm := strings.TrimPrefix(oid, ".")
					switch norm {
					case "1.3.6.1.2.1.25.3.2.1.5.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 2})
					case "1.3.6.1.2.1.25.3.5.1.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
					case "1.3.6.1.2.1.25.3.5.1.2.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
					case "1.3.6.1.2.1.43.8.2.1.9.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
					case "1.3.6.1.2.1.43.8.2.1.10.1.1":
						vars = append(vars, levelPDU)
					default:
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
					}
				}
				return &gosnmp.SnmpPacket{Variables: vars}, nil
			},
		}
		mon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: 1161}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return sess, nil
		})
		// 1st poll: discovery walk with Counter64(-3 wrap) -> INSUFFICIENT
		obsDisc := mon.Poll(context.Background(), 150)
		if obsDisc.InputTrayPaperPresence != SNMPPaperPresenceInsufficient || obsDisc.InputTrayLevelKnown {
			t.Fatalf("discovery Counter64 wrap: expected INSUFFICIENT and known=false, got presence=%s known=%v", obsDisc.InputTrayPaperPresence, obsDisc.InputTrayLevelKnown)
		}
		// 2nd poll: cached Get with Counter64(-3 wrap) -> INSUFFICIENT
		obsCached := mon.Poll(context.Background(), 150)
		if obsCached.InputTrayPaperPresence != SNMPPaperPresenceInsufficient || obsCached.InputTrayLevelKnown {
			t.Fatalf("cached Counter64 wrap: expected INSUFFICIENT and known=false, got presence=%s known=%v", obsCached.InputTrayPaperPresence, obsCached.InputTrayLevelKnown)
		}
	})
}

func TestWalkPrtAlertTable_StrictVerification(t *testing.T) {
	t.Run("empty_successful_walk", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error { return nil },
		}
		alerts, err := walkPrtAlertTable(sess)
		if err != nil || len(alerts) != 0 {
			t.Fatalf("expected nil err and 0 alerts, got err=%v alerts=%+v", err, alerts)
		}
	})

	t.Run("complete_valid_nonblocking_alert_row", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 4})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 26})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.8.1.1", Type: gosnmp.OctetString, Value: []byte("toner low")})
				return nil
			},
		}
		alerts, err := walkPrtAlertTable(sess)
		if err != nil || len(alerts) != 1 || alerts[0].Severity != 4 {
			t.Fatalf("expected nil err and 1 warning alert, got err=%v alerts=%+v", err, alerts)
		}
	})

	t.Run("active_critical_alert", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 3})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 8})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.8.1.1", Type: gosnmp.OctetString, Value: []byte("Clear jam and then press [OK].")})
				return nil
			},
		}
		alerts, err := walkPrtAlertTable(sess)
		if err != nil || len(alerts) != 1 || alerts[0].Severity != 3 {
			t.Fatalf("expected nil err and 1 critical alert, got err=%v alerts=%+v", err, alerts)
		}
	})

	t.Run("partial_walk_followed_by_error_preserves_alerts_and_fails_verification", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 3})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 8})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.8.1.1", Type: gosnmp.OctetString, Value: []byte("Clear jam and then press [OK].")})
				return errors.New("snmp walk error mid-table")
			},
		}
		alerts, err := walkPrtAlertTable(sess)
		if err == nil {
			t.Fatal("expected error on partial walk failure")
		}
		if len(alerts) != 1 || alerts[0].Severity != 3 {
			t.Fatalf("expected partial blocking alert preserved despite error, got %+v", alerts)
		}
	})

	t.Run("malformed_severity_rejected", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 99})
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 8})
				return nil
			},
		}
		if _, err := walkPrtAlertTable(sess); err == nil {
			t.Fatal("expected error for malformed severity 99")
		}
	})

	t.Run("row_missing_classification_info_rejected", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 4})
				return nil
			},
		}
		if _, err := walkPrtAlertTable(sess); err == nil {
			t.Fatal("expected error for alert row missing code and description")
		}
	})

	t.Run("row_represented_only_by_time_column_rejected", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.9.1.1", Type: gosnmp.TimeTicks, Value: uint32(12345)})
				return nil
			},
		}
		if _, err := walkPrtAlertTable(sess); err == nil {
			t.Fatal("expected error for alert row represented only by prtAlertTime")
		}
	})

	t.Run("row_represented_only_by_location_or_group_index_rejected", func(t *testing.T) {
		for _, oid := range []string{
			".1.3.6.1.2.1.43.18.1.1.5.1.1", // prtAlertGroupIndex
			".1.3.6.1.2.1.43.18.1.1.6.1.1", // prtAlertLocation
		} {
			sess := &fakeSnmpSession{
				walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
					_ = walkFn(gosnmp.SnmpPDU{Name: oid, Type: gosnmp.Integer, Value: 1})
					return nil
				},
			}
			if _, err := walkPrtAlertTable(sess); err == nil {
				t.Fatalf("expected error for alert row represented only by %s", oid)
			}
		}
	})

	t.Run("targeted_poll_alert_walk_timeout_preserves_critical_alerts_and_marks_unavailable", func(t *testing.T) {
		var walkTimeout atomic.Bool
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				switch strings.TrimPrefix(rootOid, ".") {
				case "1.3.6.1.2.1.25.3.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.2.1.5.1", Type: gosnmp.Integer, Value: 2})
				case "1.3.6.1.2.1.25.3.5.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.1.1", Type: gosnmp.Integer, Value: 3})
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.25.3.5.1.2.1", Type: gosnmp.OctetString, Value: []byte{0x00}})
				case "1.3.6.1.2.1.43.8.2.1":
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.9.1.1", Type: gosnmp.Integer, Value: 150})
					_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.8.2.1.10.1.1", Type: gosnmp.Integer, Value: 100})
				case "1.3.6.1.2.1.43.18.1.1":
					if walkTimeout.Load() {
						_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 3})
						_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.7.1.1", Type: gosnmp.Integer, Value: 8})
						_ = walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.8.1.1", Type: gosnmp.OctetString, Value: []byte("Clear jam and then press [OK].")})
						return errors.New("request timeout")
					}
				}
				return nil
			},
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				vars := make([]gosnmp.SnmpPDU, 0, len(oids))
				for _, oid := range oids {
					norm := strings.TrimPrefix(oid, ".")
					switch norm {
					case "1.3.6.1.2.1.25.3.2.1.5.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 2})
					case "1.3.6.1.2.1.25.3.5.1.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
					case "1.3.6.1.2.1.25.3.5.1.2.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
					case "1.3.6.1.2.1.43.8.2.1.9.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 150})
					case "1.3.6.1.2.1.43.8.2.1.10.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 100})
					default:
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
					}
				}
				return &gosnmp.SnmpPacket{Variables: vars}, nil
			},
		}
		mon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: 1161}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return sess, nil
		})
		// 1st poll caches targeted plan
		obs1 := mon.Poll(context.Background(), 150)
		if !obs1.Available || !obs1.AlertTableVerified {
			t.Fatalf("expected 1st poll Available=true and AlertTableVerified=true, got %+v", obs1)
		}
		// 2nd poll: targeted alert walk observes critical jam alert then times out
		walkTimeout.Store(true)
		obs2 := mon.Poll(context.Background(), 150)
		if obs2.Available || obs2.AlertTableVerified || obs2.Health.Online {
			t.Fatalf("expected unavailable/unverified/offline on alert timeout, got avail=%v verified=%v online=%v",
				obs2.Available, obs2.AlertTableVerified, obs2.Health.Online)
		}
		if len(obs2.Alerts) != 1 || !obs2.HasBlockingFault || !obs2.Health.PaperJam {
			t.Fatalf("expected critical jam alert preserved despite walk timeout, got alerts=%+v blocking=%v jam=%v",
				obs2.Alerts, obs2.HasBlockingFault, obs2.Health.PaperJam)
		}
	})

	t.Run("walk_limit_exceeded_rejected", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				for i := 0; i < 600; i++ {
					if err := walkFn(gosnmp.SnmpPDU{Name: ".1.3.6.1.2.1.43.18.1.1.2.1.1", Type: gosnmp.Integer, Value: 4}); err != nil {
						return err
					}
				}
				return nil
			},
		}
		if _, err := walkPrtAlertTable(sess); err == nil {
			t.Fatal("expected error when walk exceeds maxAlertWalkPDUs")
		}
	})

	t.Run("fallback_or_unsupported_alert_table_not_verified", func(t *testing.T) {
		sess := &fakeSnmpSession{
			walkFunc: func(rootOid string, walkFn gosnmp.WalkFunc) error {
				return errors.New("walk unsupported")
			},
			getFunc: func(oids []string) (*gosnmp.SnmpPacket, error) {
				vars := make([]gosnmp.SnmpPDU, 0, len(oids))
				for _, oid := range oids {
					norm := strings.TrimPrefix(oid, ".")
					switch norm {
					case "1.3.6.1.2.1.25.3.5.1.1.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.Integer, Value: 3})
					case "1.3.6.1.2.1.25.3.5.1.2.1":
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.OctetString, Value: []byte{0x00}})
					default:
						vars = append(vars, gosnmp.SnmpPDU{Name: "." + norm, Type: gosnmp.NoSuchObject})
					}
				}
				return &gosnmp.SnmpPacket{Variables: vars}, nil
			},
		}
		mon := NewSNMPMonitor(SNMPConfig{Target: "127.0.0.1", Port: 1161}, func(ctx context.Context, cfg SNMPConfig) (DynamicSNMPSession, error) {
			return sess, nil
		})
		obs := mon.Poll(context.Background(), 150)
		if obs.AlertTableVerified {
			t.Fatal("expected AlertTableVerified=false in fallback/unsupported walk mode")
		}
	})
}

func TestEvaluateSNMPProbe_ServiceRequestedSeverity(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	mkProbe := func(devStatus, prtStatus int, errBytes []byte, alerts ...SNMPAlert) *SNMPProbeResult {
		return &SNMPProbeResult{
			TargetHost:         "169.254.83.201",
			AlertTableVerified: true,
			Alerts:             alerts,
			Printers: []SNMPPrinterDevice{{
				Index:        "1",
				DeviceStatus: devStatus,
				Status:       prtStatus,
				ErrorRaw:     errBytes,
				ErrorFlags:   DecodeErrorBitmask(errBytes),
			}},
		}
	}

	hasWarningCode := func(reasons []contracts.HealthReason, code, src string) bool {
		for _, r := range reasons {
			if r.Code == code && r.Source == src {
				return true
			}
		}
		return false
	}
	hasFaultCode := func(reasons []contracts.HealthReason, code string) bool {
		for _, r := range reasons {
			if r.Code == code {
				return true
			}
		}
		return false
	}

	t.Run("running_idle_0x00_healthy", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(2, 3, []byte{0x00}), 15, now)
		if obs.HasBlockingFault || obs.Health.State != "IDLE" || !obs.Health.Online {
			t.Fatalf("unexpected state: fault=%v state=%s online=%v", obs.HasBlockingFault, obs.Health.State, obs.Health.Online)
		}
		if len(obs.Warnings) != 0 {
			t.Fatalf("expected no warnings, got %+v", obs.Warnings)
		}
	})

	t.Run("warning_idle_0x01_nonblocking_warning", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 3, []byte{0x01}), 15, now)
		if obs.HasBlockingFault || len(obs.BlockingFaults) != 0 {
			t.Fatalf("expected no blocking fault, got %+v", obs.BlockingFaults)
		}
		if obs.Health.State != "IDLE" || !obs.Health.Online {
			t.Fatalf("expected IDLE/online, got state=%s online=%v", obs.Health.State, obs.Health.Online)
		}
		if !obs.ErrorFlags.ServiceRequested {
			t.Fatal("expected raw ServiceRequested flag preserved")
		}
		if !hasWarningCode(obs.Warnings, "snmp_service_requested", "snmp") {
			t.Fatalf("expected snmp_service_requested warning, got %+v", obs.Warnings)
		}
	})

	t.Run("warning_printing_0x01_nonblocking_warning", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 4, []byte{0x01}), 15, now)
		if obs.HasBlockingFault || len(obs.BlockingFaults) != 0 {
			t.Fatalf("expected no blocking fault, got %+v", obs.BlockingFaults)
		}
		if obs.Health.State != "PRINTING" || !obs.Health.Online {
			t.Fatalf("expected PRINTING/online, got state=%s online=%v", obs.Health.State, obs.Health.Online)
		}
		if !hasWarningCode(obs.Warnings, "snmp_service_requested", "snmp") {
			t.Fatalf("expected snmp_service_requested warning, got %+v", obs.Warnings)
		}
	})

	t.Run("down_other_0x01_blocking_fault_without_redundant_reason", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(5, 1, []byte{0x01}), 15, now)
		if !obs.HasBlockingFault || obs.Health.State != "ERROR" {
			t.Fatalf("expected blocking ERROR, got fault=%v state=%s", obs.HasBlockingFault, obs.Health.State)
		}
		if !hasFaultCode(obs.BlockingFaults, "snmp_device_down") {
			t.Fatalf("expected snmp_device_down, got %+v", obs.BlockingFaults)
		}
		if hasFaultCode(obs.BlockingFaults, "snmp_service_requested") {
			t.Fatalf("expected no redundant snmp_service_requested blocking reason, got %+v", obs.BlockingFaults)
		}
	})

	t.Run("service_request_with_jam_0x05_blocking", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 3, []byte{0x05}), 15, now)
		if !obs.HasBlockingFault || obs.Health.State != "ERROR" || !obs.Health.PaperJam {
			t.Fatalf("expected blocking paper jam, got %+v", obs.Health)
		}
		if !hasFaultCode(obs.BlockingFaults, "paper_jam") {
			t.Fatalf("expected paper_jam fault, got %+v", obs.BlockingFaults)
		}
	})

	t.Run("service_request_with_no_paper_0x41_blocking", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 3, []byte{0x41}), 15, now)
		if !obs.HasBlockingFault || obs.Health.State != "ERROR" || obs.Health.PaperTrayStatus != "EMPTY" {
			t.Fatalf("expected blocking paper empty, got %+v", obs.Health)
		}
		if !hasFaultCode(obs.BlockingFaults, "paper_empty") {
			t.Fatalf("expected paper_empty fault, got %+v", obs.BlockingFaults)
		}
	})

	t.Run("service_request_with_cover_open_0x09_blocking", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 3, []byte{0x09}), 15, now)
		if !obs.HasBlockingFault || obs.Health.State != "ERROR" || !obs.Health.CoverOpen {
			t.Fatalf("expected blocking cover open, got %+v", obs.Health)
		}
		if !hasFaultCode(obs.BlockingFaults, "cover_open") {
			t.Fatalf("expected cover_open fault, got %+v", obs.BlockingFaults)
		}
	})

	t.Run("service_request_with_critical_alert_blocking", func(t *testing.T) {
		obs := EvaluateSNMPProbe(mkProbe(3, 3, []byte{0x01}, SNMPAlert{
			Index:       "1",
			Severity:    3,
			Code:        1,
			GroupName:   "marker",
			CodeName:    "other",
			Description: "fuser unit failure",
		}), 15, now)
		if !obs.HasBlockingFault || obs.Health.State != "ERROR" {
			t.Fatalf("expected blocking critical alert, got fault=%v state=%s", obs.HasBlockingFault, obs.Health.State)
		}
	})

	t.Run("service_request_missing_unknown_or_contradictory_status_unverified", func(t *testing.T) {
		cases := []struct {
			name      string
			devStatus int
			prtStatus int
		}{
			{"running_idle", 2, 3},
			{"unknown_idle", 1, 3},
			{"missing_idle", 0, 3},
			{"warning_other", 3, 1},
			{"warning_unknown", 3, 2},
			{"warning_warmup", 3, 5},
			{"warning_missing", 3, 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				obs := EvaluateSNMPProbe(mkProbe(tc.devStatus, tc.prtStatus, []byte{0x01}), 15, now)
				if obs.HasBlockingFault {
					t.Fatalf("expected no blocking fault for unverified combo, got %+v", obs.BlockingFaults)
				}
				if obs.Health.State != "UNKNOWN" {
					t.Fatalf("expected UNKNOWN state for unverified combo, got %q", obs.Health.State)
				}
				if hasWarningCode(obs.Warnings, "snmp_service_requested", "snmp") {
					t.Fatalf("must not emit noncritical warning for unverified combo, got %+v", obs.Warnings)
				}
			})
		}
	})
}
