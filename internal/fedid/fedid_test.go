package fedid

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

func decodeULID(t *testing.T, s string) (ms uint64, rnd [10]byte) {
	t.Helper()
	var hi, lo uint64
	for i := range len(s) {
		v := uint64(strings.IndexByte(crockford, s[i]))
		hi = hi<<5 | lo>>59
		lo = lo<<5 | v
	}
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], hi)
	binary.BigEndian.PutUint64(b[8:], lo)
	copy(rnd[:], b[6:])
	return binary.BigEndian.Uint64(b[:8]) >> 16, rnd
}

func TestNewULIDEncodesTimestampAndIsValid(t *testing.T) {
	now := time.UnixMilli(1796911430123)
	a, b := NewULID(now), NewULID(now)
	if !ValidULID(a) || !ValidULID(b) {
		t.Fatalf("generated invalid ULIDs %q %q", a, b)
	}
	if a == b {
		t.Fatalf("two ULIDs in the same millisecond collided: %q", a)
	}
	if ms, _ := decodeULID(t, a); ms != 1796911430123 {
		t.Fatalf("decoded timestamp = %d, want 1796911430123", ms)
	}
	if a[:10] != b[:10] {
		t.Fatalf("same millisecond must share the 10-char time prefix: %q vs %q", a, b)
	}
	if zero := encodeULID([16]byte{}); zero != "00000000000000000000000000" {
		t.Fatalf("zero ULID = %q", zero)
	}
	var allOnes [16]byte
	for i := range allOnes {
		allOnes[i] = 0xff
	}
	if got := encodeULID(allOnes); got != "7ZZZZZZZZZZZZZZZZZZZZZZZZZ" {
		t.Fatalf("max ULID = %q", got)
	}
}

func TestDeterministicULIDIsStableAndValid(t *testing.T) {
	a, b, c := DeterministicULID("seed-1"), DeterministicULID("seed-1"), DeterministicULID("seed-2")
	if a != b || a == c || !ValidULID(a) || !ValidULID(c) {
		t.Fatalf("deterministic ULIDs: %q %q %q", a, b, c)
	}
}

func TestParseUserAndRefs(t *testing.T) {
	cases := []struct {
		id   string
		ok   bool
		name string
		dom  string
	}{
		{"alice@site-a.example", true, "alice", "site-a.example"},
		{"local-user_1.x@127.0.0.1:8448", true, "local-user_1.x", "127.0.0.1:8448"},
		{"alice@Site-A.example", false, "", ""},
		{"al ice@site-a.example", false, "", ""},
		{"alice@site-a.example@x", false, "", ""},
		{"@site-a.example", false, "", ""},
		{"alice@", false, "", ""},
		{strings.Repeat("a", 65) + "@site-a.example", false, "", ""},
		{"alice@site-a.example:0", false, "", ""},
		{"alice@-bad.example", false, "", ""},
		{"alice/../x@site-a.example", false, "", ""},
	}
	for _, tc := range cases {
		name, dom, err := ParseUser(tc.id)
		if (err == nil) != tc.ok || name != tc.name || dom != tc.dom {
			t.Errorf("ParseUser(%q) = %q, %q, %v; want ok=%v", tc.id, name, dom, err, tc.ok)
		}
	}

	room := NewRoomID("site-b.example", time.Now())
	if _, dom, err := ParseULIDRef(room); err != nil || dom != "site-b.example" {
		t.Fatalf("ParseULIDRef(%q) = %q, %v", room, dom, err)
	}
	for _, bad := range []string{"01J9Z8K7M6N5P4Q3R2S1T0VWX@site-b.example", "81J9Z8K7M6N5P4Q3R2S1T0VWXY@site-b.example", "01j9z8k7m6n5p4q3r2s1t0vwxy@site-b.example", "01J9Z8K7M6N5P4Q3R2S1T0VWXY"} {
		if _, _, err := ParseULIDRef(bad); err == nil {
			t.Errorf("ParseULIDRef(%q) accepted an invalid id", bad)
		}
	}
	if Domain("x@site-a.example") != "site-a.example" || Domain("nodomain") != "" {
		t.Fatal("Domain extraction mismatch")
	}
}

func TestKeyID(t *testing.T) {
	dom, kid, err := ParseKeyID(KeyID("site-a.example", "ed25519-2026-12"))
	if err != nil || dom != "site-a.example" || kid != "ed25519-2026-12" {
		t.Fatalf("ParseKeyID round trip = %q %q %v", dom, kid, err)
	}
	for _, bad := range []string{"site-a.example", "site-a.example#", "#kid", "SITE.example#kid", "site-a.example#k/id"} {
		if _, _, err := ParseKeyID(bad); err == nil {
			t.Errorf("ParseKeyID(%q) accepted an invalid key id", bad)
		}
	}
}
