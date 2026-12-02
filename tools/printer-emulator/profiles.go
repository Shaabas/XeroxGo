package main

import (
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/gosnmp/gosnmp"
)

//go:embed profiles/*.json
var embeddedProfiles embed.FS

// Supported immutable profile identifiers.
const (
	ProfileGeneric = "generic"
	ProfileHP1020W = "hp-1020w"
)

// Supported ASN.1 types in canonical OID entries.
const (
	TypeInteger          = "Integer"
	TypeCounter32        = "Counter32"
	TypeTimeTicks        = "TimeTicks"
	TypeOctetString      = "OctetString"
	TypeObjectIdentifier = "ObjectIdentifier"
	TypeIpAddress        = "IpAddress"
)

// OIDEntry represents one canonical typed OID in the simulated MIB.
type OIDEntry struct {
	OID     string `json:"oid"`
	Type    string `json:"type"`
	Value   any    `json:"value,omitempty"`
	Hex     string `json:"hex,omitempty"`
	Omitted bool   `json:"omitted,omitempty"`
}

// RuntimeState is the single canonical state persisted to snmp_state.json.
type RuntimeState struct {
	Profile string     `json:"profile"`
	Offline bool       `json:"offline,omitempty"`
	Entries []OIDEntry `json:"entries"`
}

type profileFile struct {
	Profile     string     `json:"profile"`
	Description string     `json:"description,omitempty"`
	Entries     []OIDEntry `json:"entries"`
}

// SupportedProfiles returns the list of embedded profile names.
func SupportedProfiles() []string {
	return []string{ProfileGeneric, ProfileHP1020W}
}

// IsValidProfile reports whether name is a known profile identifier.
func IsValidProfile(name string) bool {
	return name == ProfileGeneric || name == ProfileHP1020W
}

// LoadProfile loads an immutable embedded profile and returns a validated RuntimeState.
func LoadProfile(name string) (RuntimeState, error) {
	if name == "" {
		name = ProfileGeneric
	}
	if !IsValidProfile(name) {
		return RuntimeState{}, fmt.Errorf("unknown profile %q (supported: %s)", name, strings.Join(SupportedProfiles(), ", "))
	}
	raw, err := embeddedProfiles.ReadFile("profiles/" + name + ".json")
	if err != nil {
		return RuntimeState{}, fmt.Errorf("read embedded profile %q: %w", name, err)
	}
	var pf profileFile
	if err := json.Unmarshal(raw, &pf); err != nil {
		return RuntimeState{}, fmt.Errorf("parse embedded profile %q: %w", name, err)
	}
	if pf.Profile != name {
		return RuntimeState{}, fmt.Errorf("profile file %q declares mismatched profile %q", name, pf.Profile)
	}
	st := RuntimeState{
		Profile: pf.Profile,
		Entries: pf.Entries,
	}
	if err := st.NormalizeAndValidate(); err != nil {
		return RuntimeState{}, fmt.Errorf("invalid embedded profile %q: %w", name, err)
	}
	return st, nil
}

// Clone returns an independent deep copy of RuntimeState.
func (s RuntimeState) Clone() RuntimeState {
	c := RuntimeState{
		Profile: s.Profile,
		Offline: s.Offline,
	}
	if s.Entries != nil {
		c.Entries = make([]OIDEntry, len(s.Entries))
		copy(c.Entries, s.Entries)
	}
	return c
}

// NormalizeAndValidate validates all OIDs, types, value ranges, and duplicates,
// and sorts Entries in numeric lexicographic OID order.
func (s *RuntimeState) NormalizeAndValidate() error {
	if !IsValidProfile(s.Profile) {
		return fmt.Errorf("invalid or missing profile %q", s.Profile)
	}
	seen := make(map[string]struct{}, len(s.Entries))
	for i := range s.Entries {
		normOID, err := validateAndNormalizeEntry(&s.Entries[i])
		if err != nil {
			return fmt.Errorf("entry[%d] (%s): %w", i, s.Entries[i].OID, err)
		}
		if _, exists := seen[normOID]; exists {
			return fmt.Errorf("duplicate OID %q", normOID)
		}
		seen[normOID] = struct{}{}
		s.Entries[i].OID = normOID
	}
	sort.Slice(s.Entries, func(i, j int) bool {
		return compareOIDs(s.Entries[i].OID, s.Entries[j].OID) < 0
	})
	return nil
}

// parseAndNormalizeOID validates an OID against ASN.1 first/second arc rules,
// minimum arc count (>= 2), and uint32 arc bounds, normalizing leading zeros.
func parseAndNormalizeOID(oid string) (string, []uint32, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(oid), ".")
	if trimmed == "" {
		return "", nil, fmt.Errorf("empty OID")
	}
	segs := strings.Split(trimmed, ".")
	if len(segs) < 2 {
		return "", nil, fmt.Errorf("OID %q must have at least 2 arcs", oid)
	}
	parts := make([]uint32, len(segs))
	normSegs := make([]string, len(segs))
	for i, s := range segs {
		if s == "" {
			return "", nil, fmt.Errorf("empty arc in OID %q", oid)
		}
		for j := 0; j < len(s); j++ {
			if s[j] < '0' || s[j] > '9' {
				return "", nil, fmt.Errorf("invalid character in arc %q of OID %q", s, oid)
			}
		}
		v, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return "", nil, fmt.Errorf("invalid arc %q in OID %q: %w", s, oid, err)
		}
		parts[i] = uint32(v)
		normSegs[i] = strconv.FormatUint(v, 10)
	}
	if parts[0] > 2 {
		return "", nil, fmt.Errorf("OID %q first arc %d exceeds ASN.1 max 2", oid, parts[0])
	}
	if (parts[0] == 0 || parts[0] == 1) && parts[1] > 39 {
		return "", nil, fmt.Errorf("OID %q second arc %d exceeds ASN.1 max 39 for first arc %d", oid, parts[1], parts[0])
	}
	return strings.Join(normSegs, "."), parts, nil
}

func validateAndNormalizeEntry(e *OIDEntry) (string, error) {
	norm, _, err := parseAndNormalizeOID(e.OID)
	if err != nil {
		return "", err
	}
	e.OID = norm

	switch e.Type {
	case TypeInteger:
		if e.Hex != "" {
			return "", fmt.Errorf("Integer cannot specify hex")
		}
		if e.Value == nil {
			return "", fmt.Errorf("Integer requires a value")
		}
		v, err := toInt32(e.Value)
		if err != nil {
			return "", fmt.Errorf("invalid Integer value: %w", err)
		}
		e.Value = v

	case TypeCounter32, TypeTimeTicks:
		if e.Hex != "" {
			return "", fmt.Errorf("%s cannot specify hex", e.Type)
		}
		if e.Value == nil {
			return "", fmt.Errorf("%s requires a value", e.Type)
		}
		v, err := toUint32(e.Value)
		if err != nil {
			return "", fmt.Errorf("invalid %s value: %w", e.Type, err)
		}
		e.Value = v

	case TypeOctetString:
		if e.Hex != "" {
			if e.Value != nil {
				return "", fmt.Errorf("OctetString cannot specify both value and hex")
			}
			cleanHex := strings.ReplaceAll(strings.TrimSpace(e.Hex), " ", "")
			b, err := hex.DecodeString(cleanHex)
			if err != nil {
				return "", fmt.Errorf("invalid OctetString hex %q: %w", e.Hex, err)
			}
			e.Hex = strings.ToLower(hex.EncodeToString(b))
			e.Value = nil
		} else if e.Value == nil {
			e.Value = ""
		} else {
			s, ok := e.Value.(string)
			if !ok {
				return "", fmt.Errorf("OctetString value must be string, got %T", e.Value)
			}
			e.Value = s
		}

	case TypeObjectIdentifier:
		if e.Hex != "" {
			return "", fmt.Errorf("ObjectIdentifier cannot specify hex")
		}
		s, ok := e.Value.(string)
		if !ok {
			return "", fmt.Errorf("ObjectIdentifier value must be string, got %T", e.Value)
		}
		target, _, err := parseAndNormalizeOID(s)
		if err != nil {
			return "", fmt.Errorf("invalid ObjectIdentifier value %q: %w", s, err)
		}
		e.Value = target

	case TypeIpAddress:
		if e.Hex != "" {
			return "", fmt.Errorf("IpAddress cannot specify hex")
		}
		s, ok := e.Value.(string)
		if !ok {
			return "", fmt.Errorf("IpAddress value must be string, got %T", e.Value)
		}
		ip := net.ParseIP(s)
		if ip == nil || ip.To4() == nil {
			return "", fmt.Errorf("invalid IPv4 IpAddress %q", s)
		}
		e.Value = ip.To4().String()

	default:
		return "", fmt.Errorf("unsupported ASN.1 type %q", e.Type)
	}
	return norm, nil
}

func toInt32(v any) (int, error) {
	switch x := v.(type) {
	case int:
		if x < math.MinInt32 || x > math.MaxInt32 {
			return 0, fmt.Errorf("out of int32 range: %d", x)
		}
		return x, nil
	case int64:
		if x < math.MinInt32 || x > math.MaxInt32 {
			return 0, fmt.Errorf("out of int32 range: %d", x)
		}
		return int(x), nil
	case uint32:
		if x > math.MaxInt32 {
			return 0, fmt.Errorf("out of int32 range: %d", x)
		}
		return int(x), nil
	case float64:
		if math.Trunc(x) != x || x < math.MinInt32 || x > math.MaxInt32 {
			return 0, fmt.Errorf("invalid int32 float: %v", x)
		}
		return int(x), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}

func toUint32(v any) (uint32, error) {
	switch x := v.(type) {
	case uint32:
		return x, nil
	case int:
		if x < 0 || int64(x) > math.MaxUint32 {
			return 0, fmt.Errorf("out of uint32 range: %d", x)
		}
		return uint32(x), nil
	case int64:
		if x < 0 || x > math.MaxUint32 {
			return 0, fmt.Errorf("out of uint32 range: %d", x)
		}
		return uint32(x), nil
	case float64:
		if math.Trunc(x) != x || x < 0 || x > math.MaxUint32 {
			return 0, fmt.Errorf("invalid uint32 float: %v", x)
		}
		return uint32(x), nil
	default:
		return 0, fmt.Errorf("expected unsigned integer, got %T", v)
	}
}

// ToPDU converts a validated OIDEntry into a gosnmp.SnmpPDU.
func (e OIDEntry) ToPDU() (gosnmp.SnmpPDU, error) {
	name := "." + normalizeOID(e.OID)
	switch e.Type {
	case TypeInteger:
		v, err := toInt32(e.Value)
		if err != nil {
			return gosnmp.SnmpPDU{}, err
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.Integer, Value: v}, nil
	case TypeCounter32:
		v, err := toUint32(e.Value)
		if err != nil {
			return gosnmp.SnmpPDU{}, err
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.Counter32, Value: v}, nil
	case TypeTimeTicks:
		v, err := toUint32(e.Value)
		if err != nil {
			return gosnmp.SnmpPDU{}, err
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.TimeTicks, Value: v}, nil
	case TypeOctetString:
		b, err := e.OctetBytes()
		if err != nil {
			return gosnmp.SnmpPDU{}, err
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.OctetString, Value: b}, nil
	case TypeObjectIdentifier:
		s, ok := e.Value.(string)
		if !ok {
			return gosnmp.SnmpPDU{}, fmt.Errorf("invalid ObjectIdentifier value %T", e.Value)
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.ObjectIdentifier, Value: "." + normalizeOID(s)}, nil
	case TypeIpAddress:
		s, ok := e.Value.(string)
		if !ok {
			return gosnmp.SnmpPDU{}, fmt.Errorf("invalid IpAddress value %T", e.Value)
		}
		return gosnmp.SnmpPDU{Name: name, Type: gosnmp.IPAddress, Value: s}, nil
	default:
		return gosnmp.SnmpPDU{}, fmt.Errorf("unsupported ASN.1 type %q", e.Type)
	}
}

// OctetBytes returns the raw byte slice for an OctetString entry.
func (e OIDEntry) OctetBytes() ([]byte, error) {
	if e.Hex != "" {
		return hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(e.Hex), " ", ""))
	}
	if e.Value == nil {
		return []byte{}, nil
	}
	s, ok := e.Value.(string)
	if !ok {
		return nil, fmt.Errorf("OctetString value is %T", e.Value)
	}
	return []byte(s), nil
}

// buildActiveMIB converts non-omitted canonical entries into a numerically sorted PDU slice.
func (s RuntimeState) buildActiveMIB() []gosnmp.SnmpPDU {
	pdus := make([]gosnmp.SnmpPDU, 0, len(s.Entries))
	for _, e := range s.Entries {
		if e.Omitted {
			continue
		}
		pdu, err := e.ToPDU()
		if err != nil {
			continue
		}
		pdus = append(pdus, pdu)
	}
	return pdus
}
