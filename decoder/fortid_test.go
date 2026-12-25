package decoder

import (
	"database/sql/driver"
	"math/rand/v2"
	"strings"
	"testing"
	"unsafe"
)

// genFortIdStrings builds ids in the shapes the production census found:
// 32 lowercase hex chars, optionally followed by '.' and an unpadded
// decimal suffix. Suffixes are NOT restricted to the observed set — the
// encoding must not privilege it — but they are restricted to the observed
// *spelling*: unpadded decimal, which is the grammar ParseFortId accepts
// (see the Suffix field comment).
func genFortIdStrings(t *testing.T, n int, seed uint64) []string {
	t.Helper()
	const hexDigits = "0123456789abcdef"
	suffixes := []string{"", ".2", ".11", ".12", ".16", ".23", ".1", ".9", ".10", ".99"}
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	out := make([]string, n)
	for i := range out {
		var sb strings.Builder
		for j := 0; j < 32; j++ {
			sb.WriteByte(hexDigits[r.IntN(16)])
		}
		sb.WriteString(suffixes[r.IntN(len(suffixes))])
		out[i] = sb.String()
	}
	return out
}

// mustFortId is for tests that need a FortId from a literal.
func mustFortId(t *testing.T, s string) FortId {
	t.Helper()
	f, ok := ParseFortId(s)
	if !ok {
		t.Fatalf("mustFortId: %q is not a valid fort id", s)
	}
	return f
}

func TestFortIdSize(t *testing.T) {
	if got := unsafe.Sizeof(FortId{}); got != 17 {
		t.Fatalf("unsafe.Sizeof(FortId{}) = %d, want 17", got)
	}
}

func TestFortIdRoundTrip(t *testing.T) {
	// Real ids observed in production, including bare sponsored-fort ids.
	cases := []string{
		"3f4938f1348c2bc00973eeb715552b42",    // bare (sponsored fort)
		"5cd5bb656e03d9867dfe1f05e4d5892f",    // bare
		"0d2a2b1f8d3c4e5a6b7c8d9e0f1a2b3c.16", // pokestop/gym
		"a1b2c3d4e5f60718293a4b5c6d7e8f90.11", // pokestop/gym/station
		"deadbeefcafef00dfeedfacebadc0de5.12", // pokestop/gym/station
		"763109934ddb4d98b9e0d09726be1950.23", // station
		"0c7418e52b714481a7a1b146dd554cd7.2",  // one-digit suffix (issue: dropped as unparseable)
		"a1b2c3d4e5f60718293a4b5c6d7e8f90.9",  // one-digit, maximum
		"00000000000000000000000000000001",    // minimum nonzero bare
		"ffffffffffffffffffffffffffffffff.99", // maximum suffix
	}
	for _, s := range cases {
		f, ok := ParseFortId(s)
		if !ok {
			t.Fatalf("ParseFortId(%q) = not ok, want ok", s)
		}
		if !f.Valid() {
			t.Fatalf("ParseFortId(%q).Valid() = false, want true", s)
		}
		if got := f.String(); got != s {
			t.Fatalf("round trip %q -> %q", s, got)
		}
	}
	for _, s := range genFortIdStrings(t, 5000, 1) {
		f, ok := ParseFortId(s)
		if !ok {
			t.Fatalf("ParseFortId(%q) = not ok, want ok", s)
		}
		if got := f.String(); got != s {
			t.Fatalf("round trip %q -> %q", s, got)
		}
	}
}

func TestFortIdParseRejects(t *testing.T) {
	// Each of these must fail to parse. The empty string is the one
	// nonconforming id that exists in production today.
	bad := []string{
		"",                                     // empty (production junk row)
		"not-a-fort-id",                        // wrong shape
		"3f4938f1348c2bc00973eeb715552b4",      // 31 chars
		"3f4938f1348c2bc00973eeb715552b422",    // 33 chars
		"3f4938f1348c2bc00973eeb715552b42.",    // trailing dot only
		"3f4938f1348c2bc00973eeb715552b42.161", // three suffix digits
		"3f4938f1348c2bc00973eeb715552b42x16",  // separator not '.'
		"3F4938F1348C2BC00973EEB715552B42.16",  // uppercase hex
		"zzzz38f1348c2bc00973eeb715552b42.16",  // non-hex guid
		"3f4938f1348c2bc00973eeb715552b42.zz",  // non-digit suffix
		"3f4938f1348c2bc00973eeb715552b42.1x",  // partially non-digit suffix
		"00000000000000000000000000000000",     // all-zero bare == sentinel
		// Non-canonical spellings of a suffix Niantic writes differently.
		// Parsing these would let one fort hold two primary keys, so they
		// are rejected rather than rewritten — see TestFortIdRejectsNonCanonicalSuffixes.
		"3f4938f1348c2bc00973eeb715552b42.0",  // suffix 0 is spelled bare
		"3f4938f1348c2bc00973eeb715552b42.00", // ditto, padded
		"3f4938f1348c2bc00973eeb715552b42.02", // leading zero; Niantic writes .2
		"3f4938f1348c2bc00973eeb715552b42.ff", // hex suffix; the scheme is decimal
		"3f4938f1348c2bc00973eeb715552b42.a",  // ditto, one digit
		"00000000000000000000000000000000.00", // all-zero + non-canonical
	}
	for _, s := range bad {
		if f, ok := ParseFortId(s); ok {
			t.Fatalf("ParseFortId(%q) = (%v, true), want not ok", s, f)
		}
	}
}

func TestFortIdZeroValueIsAbsent(t *testing.T) {
	var zero FortId
	if zero.Valid() {
		t.Fatal("zero FortId must be invalid (it is the None sentinel)")
	}
	if got := zero.String(); got != "" {
		t.Fatalf("zero FortId String() = %q, want empty", got)
	}
	v, err := zero.Value()
	if err != nil {
		t.Fatalf("zero FortId Value() error: %v", err)
	}
	if v != nil {
		t.Fatalf("zero FortId Value() = %v, want nil (SQL NULL)", v)
	}
}

// The suffix is an unpadded decimal number and 0 is spelled by omitting the
// suffix entirely (Suffix field comment). Every other spelling of a value —
// ".0"/".00" for bare, ".02" for ".2" — is therefore a string Niantic does
// not emit. Parsing one would give a single fort two primary keys: it would
// enter memory under the canonical spelling and then upsert a second row.
// They are rejected instead, which routes them to the same log-and-skip path
// as any other unexpected format.
func TestFortIdRejectsNonCanonicalSuffixes(t *testing.T) {
	const guid = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
	for _, alias := range []string{guid + ".0", guid + ".00", guid + ".02", guid + ".016"} {
		if f, ok := ParseFortId(alias); ok {
			t.Errorf("ParseFortId(%q) = (%v, true); a non-canonical spelling must not parse", alias, f)
		}
	}
	// The canonical spellings it would have aliased do parse, and round trip.
	for _, s := range []string{guid, guid + ".2", guid + ".16"} {
		if got := mustFortId(t, s).String(); got != s {
			t.Errorf("round trip %q -> %q", s, got)
		}
	}
}

// ParseFortId must never produce a suffix the string form cannot hold:
// varchar(35) has room for two digits, so 99 is the ceiling. AppendText
// assumes it.
func TestFortIdSuffixNeverExceedsTwoDigits(t *testing.T) {
	for _, s := range genFortIdStrings(t, 2000, 11) {
		f := mustFortId(t, s)
		if f.Suffix > 99 {
			t.Fatalf("ParseFortId(%q).Suffix = %d, want <= 99", s, f.Suffix)
		}
	}
}

// Byte order must match varchar order: the write-behind queue's
// deterministic lock-ordering sort and any in-memory sorted iteration have
// to stay congruent with the database's ORDER BY id.
func TestFortIdCompareMatchesStringOrder(t *testing.T) {
	ids := genFortIdStrings(t, 400, 7)
	// Include ids sharing a GUID that pin the two cases where numeric order
	// and varchar order disagree: the bare form must sort before any
	// suffixed one (shorter string first), and ".16" must sort before ".2"
	// even though 16 > 2.
	ids = append(ids, ids[0][:32], ids[0][:32]+".1", ids[0][:32]+".2", ids[0][:32]+".16", ids[0][:32]+".99")

	parsed := make([]FortId, 0, len(ids)+1)
	for _, s := range ids {
		f, ok := ParseFortId(s)
		if !ok {
			t.Fatalf("ParseFortId(%q) failed", s)
		}
		parsed = append(parsed, f)
	}
	// ParseFortId never produces the zero FortId (it's the None sentinel),
	// but Compare still has to order it consistently with its string form:
	// "", a lexicographic prefix of every id here.
	ids = append(ids, "")
	parsed = append(parsed, FortId{})

	for i := range ids {
		for j := range ids {
			want := strings.Compare(ids[i], ids[j])
			if got := parsed[i].Compare(parsed[j]); got != want {
				t.Fatalf("Compare(%q, %q) = %d, want %d", ids[i], ids[j], got, want)
			}
		}
	}
}

func TestFortIdValuerScanner(t *testing.T) {
	const s = "a1b2c3d4e5f60718293a4b5c6d7e8f90.16"
	f, ok := ParseFortId(s)
	if !ok {
		t.Fatal("ParseFortId failed")
	}

	// Value must produce the exact varchar the column has always held —
	// a string, not the raw bytes. If this regressed to []byte or an
	// integer, database/sql would silently write garbage into varchar(35).
	v, err := f.Value()
	if err != nil {
		t.Fatalf("Value() error: %v", err)
	}
	got, isString := v.(string)
	if !isString {
		t.Fatalf("Value() returned %T (%v), want string", v, v)
	}
	if got != s {
		t.Fatalf("Value() = %q, want %q", got, s)
	}
	if _, err := driver.String.ConvertValue(v); err != nil {
		t.Fatalf("Value() is not a valid driver.Value: %v", err)
	}

	// Scan accepts both driver representations of a varchar.
	for _, src := range []any{s, []byte(s)} {
		var scanned FortId
		if err := scanned.Scan(src); err != nil {
			t.Fatalf("Scan(%T) error: %v", src, err)
		}
		if scanned != f {
			t.Fatalf("Scan(%T) = %v, want %v", src, scanned, f)
		}
	}

	var fromNull FortId
	if err := fromNull.Scan(nil); err != nil {
		t.Fatalf("Scan(nil) error: %v", err)
	}
	if fromNull.Valid() {
		t.Fatal("Scan(nil) must produce the invalid zero value")
	}

	// A malformed id must return an error so the caller's per-row handler
	// logs and skips it (decoder/preload.go already does exactly that).
	var bad FortId
	if err := bad.Scan("not-a-fort-id"); err == nil {
		t.Fatal("Scan of a malformed id must return an error")
	}

	// The empty string is a real production key ('' exists on one pokestop
	// row today) and must never alias the zero/absent sentinel: it has to
	// error, like any other malformed id, rather than Scan(nil)'s NULL path.
	emptyTarget := f
	if err := emptyTarget.Scan(""); err == nil {
		t.Fatal("Scan(\"\") must return an error, not silently become the sentinel")
	}
	if emptyTarget != f {
		t.Fatalf("failed Scan(\"\") mutated the receiver: %v != %v", emptyTarget, f)
	}
}

func TestFortIdTextMarshaling(t *testing.T) {
	const s = "a1b2c3d4e5f60718293a4b5c6d7e8f90.23"
	f, ok := ParseFortId(s)
	if !ok {
		t.Fatal("ParseFortId failed")
	}
	b, err := f.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText error: %v", err)
	}
	if string(b) != s {
		t.Fatalf("MarshalText = %q, want %q", b, s)
	}

	var back FortId
	if err := back.UnmarshalText([]byte(s)); err != nil {
		t.Fatalf("UnmarshalText error: %v", err)
	}
	if back != f {
		t.Fatalf("UnmarshalText = %v, want %v", back, f)
	}

	// A failed unmarshal must not partially write the receiver.
	before := f
	if err := f.UnmarshalText([]byte("garbage")); err == nil {
		t.Fatal("UnmarshalText of garbage must return an error")
	}
	if f != before {
		t.Fatalf("failed UnmarshalText mutated the receiver: %v != %v", f, before)
	}

	// The empty string is reserved (see TestFortIdValuerScanner): it must
	// not silently unmarshal to the zero/absent sentinel.
	if err := f.UnmarshalText([]byte{}); err == nil {
		t.Fatal("UnmarshalText of an empty slice must return an error")
	}
	if f != before {
		t.Fatalf("failed UnmarshalText([]byte{}) mutated the receiver: %v != %v", f, before)
	}
}

// TestFortIdPtr pins the absent-fort JSON contract at the type: a nil
// *string (JSON null) for the zero value, a pointer to the canonical
// string otherwise. Mirrors null.String.Ptr(), which every FortId field
// replaced.
func TestFortIdPtr(t *testing.T) {
	var zero FortId
	if p := zero.Ptr(); p != nil {
		t.Fatalf("zero FortId.Ptr() = %v, want nil", p)
	}

	f := mustFortId(t, "a1b2c3d4e5f60718293a4b5c6d7e8f90.16")
	p := f.Ptr()
	if p == nil {
		t.Fatal("valid FortId.Ptr() = nil, want a pointer")
	}
	if *p != f.String() {
		t.Fatalf("valid FortId.Ptr() = %q, want %q", *p, f.String())
	}
}

func TestFortIdAppendTextDoesNotAllocate(t *testing.T) {
	f, ok := ParseFortId("a1b2c3d4e5f60718293a4b5c6d7e8f90.16")
	if !ok {
		t.Fatal("ParseFortId failed")
	}
	buf := make([]byte, 0, 35)
	allocs := testing.AllocsPerRun(100, func() {
		out, err := f.AppendText(buf[:0])
		if err != nil || len(out) != 35 {
			t.Fatalf("AppendText: len=%d err=%v", len(out), err)
		}
	})
	if allocs != 0 {
		t.Fatalf("AppendText into a sized buffer allocated %v times, want 0", allocs)
	}
}
