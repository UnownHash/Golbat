package decoder

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang/geo/s2"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"golbat/derive/encounter"
)

// testClock is an injectable clock the writer reads through now().
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func newTestDeriveEventsWriter(t *testing.T, dir string, clock *testClock) *deriveEventsWriter {
	t.Helper()
	w, err := newDeriveEventsWriter(dir, 15*time.Minute, 14, clock.now)
	if err != nil {
		t.Fatalf("newDeriveEventsWriter: %v", err)
	}
	return w
}

// agreeingEventCheck is a check that agrees on every dimension, at ts.
func agreeingEventCheck(ts time.Time) deriveEventCheck {
	v := encounter.Values{Attack: 13, Defense: 13, Stamina: 15, Level: 38, Size: 4}
	return deriveEventCheck{
		Time:        ts,
		EncounterID: 15812345678901234567,
		PokemonID:   959,
		Form:        3272,
		Weather:     5,
		Strong:      true,
		Lat:         51.5,
		Lon:         -0.12,
		Account:     "SecretTrainerName",
		Check: derivationCheck{
			Observed: v, Derived: v, Opposite: encounter.Values{Attack: 15, Defense: 15, Stamina: 15, Level: 43, Size: 3},
			SizeRoll: 0.9734,
			Moves:    derivedMoveResult{Move1: 350, Move2: 494, QuickPool: []int{350}, ChargedPool: []int{494, 268}, Resolved: true},
			Move1:    350, Move2: 494,
		},
		Agree: dimAgreement{IVs: dimAgree, Level: dimAgree, Size: dimAgree, Quick: dimAgree, Charged: dimAgree},
	}
}

// readEventLines parses every JSON line of a plain or gzipped events file.
func readEventLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	var r interface{ Read([]byte) (int, error) } = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			t.Fatalf("gzip %s: %v", path, err)
		}
		r = gz
	}
	var rows []map[string]any
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		var row map[string]any
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatalf("bad line %q: %v", sc.Text(), err)
		}
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return rows
}

func eventsFile(dir string, day time.Time) string {
	return filepath.Join(dir, "derive-events-"+day.UTC().Format("2006-01-02")+".jsonl")
}

func rowsOfKind(rows []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, r := range rows {
		if r["kind"] == kind {
			out = append(out, r)
		}
	}
	return out
}

func TestDeriveEventsWriterDeviationRow(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 3, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	ev := agreeingEventCheck(clock.t)
	ev.Check.Move2 = 999 // outside the charged pool
	ev.Agree.Charged = dimDisagree
	w.handle(ev)
	if err := w.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	path := eventsFile(dir, clock.t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{`"lat"`, `"lon"`, "SecretTrainerName", "51.5", "-0.12"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("file contains %s:\n%s", banned, raw)
		}
	}
	devs := rowsOfKind(readEventLines(t, path), "deviation")
	if len(devs) != 1 {
		t.Fatalf("got %d deviation rows, want 1", len(devs))
	}
	d := devs[0]
	if d["move_2_in_pool"] != false || d["move_1_in_pool"] != true {
		t.Errorf("in_pool = %v/%v, want true/false", d["move_1_in_pool"], d["move_2_in_pool"])
	}
	if got := d["agree"].(map[string]any); got["charged"] != "disagree" || got["ivs"] != "agree" {
		t.Errorf("agree = %v", got)
	}
	if d["encounter_id"] != "15812345678901234567" {
		t.Errorf("encounter_id = %v", d["encounter_id"])
	}
	if d["observed_move_2"] != 999.0 || d["derived_move_2"] != 494.0 {
		t.Errorf("moves = %v / %v", d["observed_move_2"], d["derived_move_2"])
	}
	if obs := d["observed"].(map[string]any); obs["level"] != 38.0 || obs["size"] != 4.0 {
		t.Errorf("observed = %v", obs)
	}
	if acct, _ := d["account"].(string); len(acct) != 12 {
		t.Errorf("account = %q, want 12 hex chars", acct)
	}
	if d["ts"] != float64(clock.t.Unix()) || d["size_roll"] != 0.9734 {
		t.Errorf("ts/size_roll = %v/%v", d["ts"], d["size_roll"])
	}
}

func TestDeriveEventsWriterSummaryCounts(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 1, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	for i, roll := range []float64{0.9712, 0.9958, 0.9800} {
		ev := agreeingEventCheck(clock.t.Add(time.Duration(i) * time.Minute))
		ev.Check.SizeRoll = roll
		w.handle(ev)
	}
	dev := agreeingEventCheck(clock.t.Add(4 * time.Minute))
	dev.Check.Observed.Level = 40
	dev.Check.Observed.Size = 5
	dev.Check.SizeRoll = 0.9991
	dev.Agree.Level = dimDisagree
	dev.Agree.Size = dimDisagree
	w.handle(dev)

	clock.t = clock.t.Add(15 * time.Minute)
	w.handle(agreeingEventCheck(clock.t)) // next bucket: flushes the first
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	sums := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary")
	if len(sums) != 2 {
		t.Fatalf("got %d summaries, want 2", len(sums))
	}
	s := sums[0]
	if s["bucket"] != float64(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC).Unix()) || s["bucket_seconds"] != 900.0 {
		t.Errorf("bucket = %v/%v", s["bucket"], s["bucket_seconds"])
	}
	if s["bucket_s"] != 900.0 {
		t.Errorf("summary bucket_s = %v, want 900", s["bucket_s"])
	}
	if s["checked"] != 4.0 {
		t.Errorf("checked = %v, want 4", s["checked"])
	}
	if lv := s["level"].(map[string]any); lv["ok"] != 3.0 || lv["n"] != 4.0 {
		t.Errorf("level = %v, want ok 3 n 4", lv)
	}
	if iv := s["ivs"].(map[string]any); iv["ok"] != 4.0 || iv["n"] != 4.0 {
		t.Errorf("ivs = %v", iv)
	}
	rolls := s["size_rolls"].(map[string]any)
	if r4 := rolls["4"].([]any); r4[0] != 0.9712 || r4[1] != 0.9958 {
		t.Errorf("size_rolls[4] = %v", r4)
	}
	if r5 := rolls["5"].([]any); r5[0] != 0.9991 || r5[1] != 0.9991 {
		t.Errorf("size_rolls[5] = %v", r5)
	}
	if s["pokemon_id"] != 959.0 || s["form"] != 3272.0 || s["strong"] != true || s["boosted"] != false {
		t.Errorf("key = %v", s)
	}
	if sums[1]["checked"] != 1.0 {
		t.Errorf("second summary checked = %v", sums[1]["checked"])
	}
}

// A first sighting counts only in seen: a bucket of sightings alone writes
// a summary with checked 0, and sightings never touch the dimension counts.
func TestDeriveEventsWriterSightingsCountSeen(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 1, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	w.handle(agreeingEventCheck(clock.t))
	for i := range 3 {
		ev := agreeingEventCheck(clock.t.Add(time.Duration(i) * time.Minute))
		ev.Sighting = true
		w.handle(ev)
	}
	other := agreeingEventCheck(clock.t)
	other.PokemonID, other.Form, other.Strong, other.Sighting = 19, 0, false, true
	w.handle(other)
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	sums := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary")
	if len(sums) != 2 {
		t.Fatalf("got %d summaries, want 2", len(sums))
	}
	rat, tink := sums[0], sums[1] // sorted by pokemon_id
	if rat["pokemon_id"] != 19.0 || rat["seen"] != 1.0 || rat["checked"] != 0.0 {
		t.Errorf("sighting-only summary = %v", rat)
	}
	if lv := rat["level"].(map[string]any); lv["n"] != 0.0 {
		t.Errorf("sighting counted as a check: level = %v", lv)
	}
	if tink["seen"] != 3.0 || tink["checked"] != 1.0 {
		t.Errorf("seen/checked = %v/%v, want 3/1", tink["seen"], tink["checked"])
	}
	if lv := tink["level"].(map[string]any); lv["n"] != 1.0 {
		t.Errorf("level = %v, want n 1", lv)
	}
}

// A check whose IVs disagree means the walk did not match the encounter, so
// its size roll is noise: it is still counted in size ok/n but must not
// reach size_rolls, where one stray roll would look like a size boundary
// moving back.
func TestDeriveEventsWriterSizeRollsSkipIVDisagree(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 1, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	ok := agreeingEventCheck(clock.t)
	ok.Check.SizeRoll = 0.85
	w.handle(ok)
	noise := agreeingEventCheck(clock.t.Add(time.Minute))
	noise.Check.Observed.Attack = 1
	noise.Check.Observed.Size = 4
	noise.Check.SizeRoll = 0.72
	noise.Agree.IVs = dimDisagree
	noise.Agree.Size = dimDisagree
	w.handle(noise)
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	sums := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary")
	if len(sums) != 1 {
		t.Fatalf("got %d summaries, want 1", len(sums))
	}
	s := sums[0]
	if sz := s["size"].(map[string]any); sz["ok"] != 1.0 || sz["n"] != 2.0 {
		t.Errorf("size = %v, want ok 1 n 2", sz)
	}
	rolls := s["size_rolls"].(map[string]any)
	if len(rolls) != 1 {
		t.Errorf("size_rolls = %v, want only the IV-agreeing roll", rolls)
	}
	if r := rolls["4"].([]any); r[0] != 0.85 || r[1] != 0.85 {
		t.Errorf("size_rolls = %v, want [0.85 0.85]", rolls)
	}
}

func TestDeriveEventsWriterTickFlushesIdleBucket(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 1, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.handle(agreeingEventCheck(clock.t))

	w.tick() // bucket not over yet
	if _, err := os.Stat(eventsFile(dir, clock.t)); err == nil {
		if rows := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary"); len(rows) != 0 {
			t.Fatalf("summary written before bucket end")
		}
	}
	clock.t = time.Date(2026, 11, 15, 10, 15, 0, 0, time.UTC)
	w.tick()
	if rows := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary"); len(rows) != 1 {
		t.Fatalf("got %d summaries after tick, want 1", len(rows))
	}
	_ = w.close()
}

func TestDeriveEventsWriterDayRollover(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 14, 23, 59, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	yesterday := clock.t
	w.handle(deviatingEventCheck(clock.t))

	clock.t = time.Date(2026, 11, 15, 0, 1, 0, 0, time.UTC)
	w.handle(deviatingEventCheck(clock.t))
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	w.waitCompress()

	if _, err := os.Stat(eventsFile(dir, yesterday)); !os.IsNotExist(err) {
		t.Errorf("yesterday's plain file still exists (err %v)", err)
	}
	if rows := readEventLines(t, eventsFile(dir, yesterday)+".gz"); len(rows) == 0 {
		t.Errorf("yesterday's gzip is empty")
	}
	if _, err := os.Stat(eventsFile(dir, clock.t)); err != nil {
		t.Errorf("today's plain file: %v", err)
	}
}

func TestDeriveEventsWriterAppendsAndCompressesLeftovers(t *testing.T) {
	dir := t.TempDir()
	today := time.Date(2026, 11, 15, 10, 1, 0, 0, time.UTC)
	old := today.AddDate(0, 0, -3)
	if err := os.WriteFile(eventsFile(dir, today), []byte(`{"kind":"summary","checked":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(eventsFile(dir, old), []byte(`{"kind":"summary","checked":2}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	clock := &testClock{today}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.handle(agreeingEventCheck(today))
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	w.waitCompress()

	if rows := readEventLines(t, eventsFile(dir, today)); len(rows) < 2 {
		t.Errorf("today's file has %d lines, want 2+", len(rows))
	}
	if _, err := os.Stat(eventsFile(dir, old)); !os.IsNotExist(err) {
		t.Errorf("old plain file still exists (err %v)", err)
	}
	if rows := readEventLines(t, eventsFile(dir, old)+".gz"); len(rows) != 1 || rows[0]["checked"] != 2.0 {
		t.Errorf("old gzip rows = %v", rows)
	}
}

func TestDeriveEventsWriterRetention(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 14, 23, 59, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock) // retainDays 14
	today := time.Date(2026, 11, 15, 0, 1, 0, 0, time.UTC)
	expired := eventsFile(dir, today.AddDate(0, 0, -15)) + ".gz"
	kept := eventsFile(dir, today.AddDate(0, 0, -14)) + ".gz"
	for _, p := range []string{expired, kept} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.handle(deviatingEventCheck(clock.t))
	clock.t = today
	w.handle(deviatingEventCheck(clock.t)) // rollover
	_ = w.close()
	w.waitCompress()

	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Errorf("%s not deleted (err %v)", expired, err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("%s deleted: %v", kept, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "derive-events.salt")); err != nil {
		t.Errorf("salt file removed: %v", err)
	}
}

// deviatingEventCheck is agreeingEventCheck with a level deviation, so it is
// written as soon as it is handled.
func deviatingEventCheck(ts time.Time) deriveEventCheck {
	ev := agreeingEventCheck(ts)
	ev.Agree.Level = dimDisagree
	return ev
}

// onlyDeviation writes one deviating ev and returns its row.
func onlyDeviation(t *testing.T, ev deriveEventCheck) map[string]any {
	t.Helper()
	dir := t.TempDir()
	clock := &testClock{ev.Time}
	w := newTestDeriveEventsWriter(t, dir, clock)
	ev.Agree.Level = dimDisagree
	w.handle(ev)
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	devs := rowsOfKind(readEventLines(t, eventsFile(dir, ev.Time)), "deviation")
	if len(devs) != 1 {
		t.Fatalf("got %d deviations, want 1", len(devs))
	}
	return devs[0]
}

func TestDeriveEventsUTCOffsetUnknownLocation(t *testing.T) {
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC))
	ev.CellID, ev.Lat, ev.Lon = 0, 0, 0
	d := onlyDeviation(t, ev)
	if d["utc_offset"] != 0.0 || d["cell"] != "" {
		t.Errorf("utc_offset/cell = %v/%q, want 0/\"\"", d["utc_offset"], d["cell"])
	}
}

func TestDeriveEventsCellFromServerCell(t *testing.T) {
	// A level-15 cell in Tokyo; lat/lon point at London.
	l15 := s2.CellIDFromLatLng(s2.LatLngFromDegrees(35.68, 139.76)).Parent(15)
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC))
	ev.CellID = int64(l15)
	d := onlyDeviation(t, ev)
	if want := l15.Parent(14).ToToken(); d["cell"] != want { // level 14 pinned: regional spawn partition
		t.Errorf("cell = %v, want %s", d["cell"], want)
	}
	if d["utc_offset"] != 540.0 {
		t.Errorf("utc_offset = %v, want 540 (Asia/Tokyo)", d["utc_offset"])
	}
}

func TestDeriveEventsCellCoarserThanLevelFallsBack(t *testing.T) {
	// A level-12 cell id cannot yield a level-14 parent: lat/lon is used.
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC))
	ev.CellID = int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(35.68, 139.76)).Parent(12))
	d := onlyDeviation(t, ev)
	if want := s2.CellIDFromLatLng(s2.LatLngFromDegrees(51.5, -0.12)).Parent(14).ToToken(); d["cell"] != want {
		t.Errorf("cell = %v, want %s (lat/lon fallback)", d["cell"], want)
	}
}

func TestDeriveEventsUTCOffsetLondonSummer(t *testing.T) {
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC))
	ev.CellID, ev.Lat, ev.Lon = 0, 51.5, -0.12
	d := onlyDeviation(t, ev)
	if d["utc_offset"] != 60.0 {
		t.Errorf("utc_offset = %v, want 60", d["utc_offset"])
	}
	want := s2.CellIDFromLatLng(s2.LatLngFromDegrees(51.5, -0.12)).Parent(deriveEventsCellLevel).ToToken()
	if d["cell"] != want {
		t.Errorf("cell = %v, want %s", d["cell"], want)
	}
}

func TestDeriveEventsAccountHashStable(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w1 := newTestDeriveEventsWriter(t, dir, clock)
	a, b := w1.accountHash("trainer"), w1.accountHash("trainer")
	if len(a) != 12 || a != b {
		t.Fatalf("hashes %q %q, want equal 12-char", a, b)
	}
	if w1.accountHash("") != "" {
		t.Errorf("empty username hashed")
	}
	if w1.accountHash("other") == a {
		t.Errorf("different usernames collide")
	}
	_ = w1.close()

	w2 := newTestDeriveEventsWriter(t, dir, clock)
	if got := w2.accountHash("trainer"); got != a {
		t.Errorf("second writer hash %q, want %q (salt not reused)", got, a)
	}
	_ = w2.close()
	other := newTestDeriveEventsWriter(t, t.TempDir(), clock)
	if other.accountHash("trainer") == a {
		t.Errorf("fresh salt produced the same hash")
	}
	_ = other.close()
}

func TestDeriveEventsWriterInitBadDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newDeriveEventsWriter(file, 15*time.Minute, 14, time.Now); err == nil {
		t.Fatal("want error for a dir that is a regular file")
	}
}

func TestDeriveEventsWriterClampsSettings(t *testing.T) {
	w, err := newDeriveEventsWriter(t.TempDir(), 30*time.Second, 0, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if w.bucket != 15*time.Minute || w.retainDays != 14 {
		t.Errorf("bucket/retain = %v/%d, want 15m/14", w.bucket, w.retainDays)
	}
	_ = w.close()
}

func TestDeriveEventsWriterRunDrainsChannel(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	done := make(chan struct{})
	go func() { w.run(); close(done) }()
	w.events <- agreeingEventCheck(clock.t)
	close(w.events)
	<-done // run closes the writer on channel close
	if rows := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary"); len(rows) != 1 {
		t.Errorf("got %d summaries after run, want 1", len(rows))
	}
}

func TestDeriveEventsWriterOpenFailureThrottled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "events")
	clock := &testClock{time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	// Replace the dir with a regular file: neither MkdirAll nor the open can
	// succeed until it is restored.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		w.handle(deviatingEventCheck(clock.t))
	}
	if w.openFailures != 1 || w.droppedLines != 50 {
		t.Fatalf("openFailures/droppedLines = %d/%d, want 1/50 (one attempt per window)",
			w.openFailures, w.droppedLines)
	}

	// Restored, but still inside the retry window: still dropping.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	clock.t = clock.t.Add(30 * time.Second)
	w.handle(deviatingEventCheck(clock.t))
	if w.openFailures != 1 || w.droppedLines != 51 {
		t.Fatalf("retried inside the window: openFailures/droppedLines = %d/%d", w.openFailures, w.droppedLines)
	}

	// Past the window: the open is retried, recreates the dir and succeeds.
	clock.t = clock.t.Add(deriveEventsOpenRetry)
	w.handle(deviatingEventCheck(clock.t))
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if w.openFailures != 0 || w.droppedLines != 0 {
		t.Errorf("outage not reset: %d/%d", w.openFailures, w.droppedLines)
	}
	if devs := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "deviation"); len(devs) != 1 {
		t.Errorf("got %d deviations after recovery, want 1", len(devs))
	}
}

func TestSubmitDerivationEventDisabledIsNoop(t *testing.T) {
	prev := derivationEventsWriter
	derivationEventsWriter = nil
	t.Cleanup(func() { derivationEventsWriter = prev })
	submitDerivationEvent(agreeingEventCheck(time.Unix(1_700_000_000, 0)))
	FlushDerivationEvents() // also a no-op
}

func TestSubmitDerivationEventDropsWhenFull(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, t.TempDir(), clock)
	w.events = make(chan deriveEventCheck, 1) // no reader
	prev := derivationEventsWriter
	derivationEventsWriter = w
	t.Cleanup(func() { derivationEventsWriter = prev })
	deriveEventsDrops.Reset()
	hook := logtest.NewGlobal()
	t.Cleanup(func() {
		hook.Reset()
		log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 3 {
			submitDerivationEvent(agreeingEventCheck(clock.t))
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("submit blocked on a full queue")
	}
	// One event fits; the first drop is reported immediately after Reset.
	if len(w.events) != 1 {
		t.Fatalf("queued = %d, want 1", len(w.events))
	}
	var logged bool
	for _, e := range hook.AllEntries() {
		logged = logged || strings.Contains(e.Message, "[DERIVE_EVENTS] dropped")
	}
	if !logged {
		t.Fatal("drop was not reported")
	}
}

func TestDerivationEventsFlushDrainsAndLateSubmitIsSafe(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{t: time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.start()
	prev := derivationEventsWriter
	derivationEventsWriter = w
	t.Cleanup(func() { derivationEventsWriter = prev })

	submitDerivationEvent(agreeingEventCheck(clock.t))
	FlushDerivationEvents()
	submitDerivationEvent(agreeingEventCheck(clock.t)) // must not panic
	FlushDerivationEvents()                            // idempotent

	data, err := os.ReadFile(filepath.Join(dir, "derive-events-2026-11-15.jsonl"))
	if err != nil {
		t.Fatalf("read events file: %v", err)
	}
	if !strings.Contains(string(data), `"kind":"summary"`) {
		t.Fatalf("flush did not write the summary: %s", data)
	}
}

// A Golbat spawn id is an S2 level-20 cell (~10 m), so the raw id would
// locate an encounter far more precisely than the level-14 cell: it is
// written as a salted hash, like the account.
func TestDeriveEventsSpawnIDHashed(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 3, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	spawn := int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(51.501, -0.141)).Parent(20))
	for i, id := range []int64{spawn, spawn, 0} {
		ev := deviatingEventCheck(clock.t.Add(time.Duration(i) * time.Second))
		ev.SpawnID = id
		w.handle(ev)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	path := eventsFile(dir, clock.t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), strconv.FormatInt(spawn, 10)) {
		t.Errorf("file contains the raw spawn id %d:\n%s", spawn, raw)
	}
	devs := rowsOfKind(readEventLines(t, path), "deviation")
	if len(devs) != 3 {
		t.Fatalf("got %d deviations, want 3", len(devs))
	}
	a, _ := devs[0]["spawn_id"].(string)
	b, _ := devs[1]["spawn_id"].(string)
	if len(a) != 12 || a != b {
		t.Errorf("spawn_id hashes %v / %v, want equal 12-char strings", devs[0]["spawn_id"], devs[1]["spawn_id"])
	}
	if devs[2]["spawn_id"] != "" {
		t.Errorf("spawn_id 0 = %v, want \"\"", devs[2]["spawn_id"])
	}
}

// Cells in one zone share one *time.Location: time.LoadLocation returns a
// fresh copy each call, so caching it per cell would hold one zone table
// per cell.
func TestDeriveEventsZoneSharedAcrossCells(t *testing.T) {
	clock := &testClock{time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, t.TempDir(), clock)
	defer func() { _ = w.close() }()

	var cells []s2.CellID
	for _, ll := range [][2]float64{{51.5, -0.12}, {51.45, -0.3}} {
		ev := agreeingEventCheck(clock.t)
		ev.Lat, ev.Lon = ll[0], ll[1]
		w.locate(ev)
		cells = append(cells, s2.CellIDFromLatLng(s2.LatLngFromDegrees(ll[0], ll[1])).Parent(deriveEventsCellLevel))
	}
	if cells[0] == cells[1] {
		t.Fatal("test points share a cell")
	}
	a, b := w.zones[cells[0]], w.zones[cells[1]]
	if a == nil || a.String() != "Europe/London" || a != b {
		t.Errorf("zones = %p (%v) / %p (%v), want one shared Europe/London", a, a, b, b)
	}
}

// A write error is sticky in bufio, so the writer gives up the file, drops
// what was buffered and reopens after the open-retry throttle: a transient
// ENOSPC recovers instead of losing every later line.
func TestDeriveEventsWriterRecoversFromWriteError(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	w.handle(deviatingEventCheck(clock.t)) // opens the file; one line buffered
	if w.file == nil {
		t.Fatal("file not opened")
	}
	_ = w.file.Close()   // every later write to it fails
	w.flushBucket(false) // deviation + summary buffered; the flush fails
	if w.file != nil || w.buf != nil {
		t.Fatal("writer kept the failed file")
	}
	if w.droppedLines != 2 || !w.openRetryAt.Equal(clock.t.Add(deriveEventsOpenRetry)) {
		t.Fatalf("droppedLines/openRetryAt = %d/%v, want 2/%v", w.droppedLines, w.openRetryAt,
			clock.t.Add(deriveEventsOpenRetry))
	}

	clock.t = clock.t.Add(30 * time.Second)
	w.handle(deviatingEventCheck(clock.t)) // inside the throttle: dropped
	if w.droppedLines != 3 || w.file != nil {
		t.Fatalf("droppedLines = %d, file %v; want 3, none", w.droppedLines, w.file)
	}

	clock.t = clock.t.Add(deriveEventsOpenRetry)
	w.handle(deviatingEventCheck(clock.t)) // reopens and writes
	if err := w.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if w.droppedLines != 0 || !w.openRetryAt.IsZero() {
		t.Errorf("outage not reset: %d/%v", w.droppedLines, w.openRetryAt)
	}
	if devs := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "deviation"); len(devs) != 1 {
		t.Errorf("got %d deviations after recovery, want 1", len(devs))
	}
}

// A crash mid-gzip leaves a .gz.tmp beside the still-present plain file;
// startup removes it (the plain file is recompressed).
func TestDeriveEventsWriterRemovesOrphanGzipTemp(t *testing.T) {
	dir := t.TempDir()
	today := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	withPlain := eventsFile(dir, today.AddDate(0, 0, -2))
	orphan := eventsFile(dir, today.AddDate(0, 0, -3)) + ".gz.tmp" // its plain file is gone
	if err := os.WriteFile(withPlain, []byte(`{"kind":"summary","checked":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{withPlain + ".gz.tmp", orphan} {
		if err := os.WriteFile(p, []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w := newTestDeriveEventsWriter(t, dir, &testClock{today})
	w.waitCompress()
	_ = w.close()

	for _, p := range []string{withPlain + ".gz.tmp", orphan} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s not removed (err %v)", p, err)
		}
	}
	if rows := readEventLines(t, withPlain+".gz"); len(rows) != 1 {
		t.Errorf("recompressed rows = %v", rows)
	}
}

// Every deviation carries the bucket start the writer computed, a summary
// written by a normal flush has none of flushed_at, and the one written at
// shutdown carries the shutdown time.
func TestDeriveEventsWriterBucketMetadata(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 8, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	dev := agreeingEventCheck(clock.t)
	dev.Agree.Level = dimDisagree
	w.handle(dev)
	clock.t = clock.t.Add(10 * time.Minute) // 10:18, next bucket: flushes the first
	dev2 := agreeingEventCheck(clock.t)
	dev2.Agree.Level = dimDisagree
	w.handle(dev2)
	clock.t = clock.t.Add(time.Minute) // shutdown at 10:19
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	rows := readEventLines(t, eventsFile(dir, clock.t))
	devs, sums := rowsOfKind(rows, "deviation"), rowsOfKind(rows, "summary")
	if len(devs) != 2 || len(sums) != 2 {
		t.Fatalf("got %d deviations, %d summaries", len(devs), len(sums))
	}
	at := func(h, m int) float64 { return float64(time.Date(2026, 11, 15, h, m, 0, 0, time.UTC).Unix()) }
	if devs[0]["bucket_start"] != at(10, 0) || devs[1]["bucket_start"] != at(10, 15) {
		t.Errorf("deviation bucket_start = %v, %v", devs[0]["bucket_start"], devs[1]["bucket_start"])
	}
	if _, ok := sums[0]["flushed_at"]; ok {
		t.Errorf("a normal flush wrote flushed_at: %v", sums[0]["flushed_at"])
	}
	if sums[1]["flushed_at"] != at(10, 19) {
		t.Errorf("shutdown summary flushed_at = %v, want %v", sums[1]["flushed_at"], at(10, 19))
	}
}

// deriveEventsGolden is the writer output tools/test_eventreplay.py reads,
// pinning the file format both sides depend on.
const deriveEventsGolden = "../tools/testdata/derive-events-golden.jsonl"

// TestDeriveEventsGolden compares a small real output (one deviation, one
// summary with size_rolls) with the committed golden byte for byte. Set
// GOLBAT_WRITE_GOLDEN=1 to rewrite the golden after an intended format
// change. The salt and clock are fixed, so the output is deterministic.
func TestDeriveEventsGolden(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "derive-events.salt"),
		[]byte("00112233445566778899aabbccddeeff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	dev := agreeingEventCheck(clock.t)
	dev.SpawnID = int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(51.501, -0.141)).Parent(20))
	dev.FirstSeen = uint32(clock.t.Unix() - 120)
	dev.Check.Observed.Level = 40
	dev.Check.Move2 = 999 // outside the charged pool
	dev.Agree.Level, dev.Agree.Charged = dimDisagree, dimDisagree
	w.handle(dev)
	ok := agreeingEventCheck(clock.t.Add(time.Minute))
	ok.Check.SizeRoll = 0.9801
	w.handle(ok)
	seen := agreeingEventCheck(clock.t.Add(2 * time.Minute))
	seen.Sighting = true
	w.handle(seen)
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(eventsFile(dir, clock.t))
	if err != nil {
		t.Fatal(err)
	}

	if os.Getenv("GOLBAT_WRITE_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(deriveEventsGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(deriveEventsGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", deriveEventsGolden)
		return
	}
	want, err := os.ReadFile(deriveEventsGolden)
	if err != nil {
		t.Fatalf("%v (GOLBAT_WRITE_GOLDEN=1 writes it)", err)
	}
	if string(got) != string(want) {
		t.Errorf("writer output differs from %s (GOLBAT_WRITE_GOLDEN=1 rewrites it after an intended change)\ngot:\n%s\nwant:\n%s",
			deriveEventsGolden, got, want)
	}
}

// A check stamped after the writer's clock (a client clock running ahead) is
// bucketed at the writer's clock: it must not flush the open bucket early
// or open one in the future.
func TestDeriveEventsWriterClampsFutureEvent(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 11, 15, 10, 3, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	w.handle(agreeingEventCheck(clock.t))
	w.handle(agreeingEventCheck(clock.t.Add(3 * time.Hour)))
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	sums := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "summary")
	if len(sums) != 1 {
		t.Fatalf("got %d summaries, want 1 (the future check in the current bucket)", len(sums))
	}
	if s := sums[0]; s["bucket"] != float64(time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC).Unix()) || s["checked"] != 2.0 {
		t.Errorf("summary bucket %v checked %v, want the 10:00 bucket with 2", s["bucket"], s["checked"])
	}
}

// The encounter path builds the events check record only when something
// consumes it: the events log, or the learner for a spawn's first encounter
// (firstEncounter already implies the learner is on). With the learner on, a
// repeat encounter and no events log builds nothing.
func TestWantsDeriveEventCheck(t *testing.T) {
	prev := derivationEventsWriter
	t.Cleanup(func() { derivationEventsWriter = prev })

	derivationEventsWriter = nil
	if wantsDeriveEventCheck(false) {
		t.Error("no events log, not a first encounter: built a record nothing uses")
	}
	if !wantsDeriveEventCheck(true) {
		t.Error("first encounter: the learner needs the record")
	}
	derivationEventsWriter = &deriveEventsWriter{}
	if !wantsDeriveEventCheck(false) {
		t.Error("events log on: every check is logged")
	}
}

// A deviation row's ts lies inside the bucket it is counted in, so replay,
// which orders by ts and puts a summary at its bucket's end, never steps back
// across a summary. event_ts keeps the check's own time. The Codex sequence:
// a deviation at 10:14:59, the 10:00 bucket closed by one at 10:15:01, then a
// delayed check stamped 10:14:58 (counted in the 10:15 bucket) and one from a
// client clock running ahead (counted at the writer's clock).
func TestDeriveEventsWriterDeviationTsInsideItsBucket(t *testing.T) {
	dir := t.TempDir()
	at := func(m, s int) time.Time { return time.Date(2026, 11, 15, 10, m, s, 0, time.UTC) }
	clock := &testClock{at(14, 59)}
	w := newTestDeriveEventsWriter(t, dir, clock)

	w.handle(deviatingEventCheck(at(14, 59)))
	clock.t = at(15, 1)
	w.handle(deviatingEventCheck(at(15, 1)))
	w.handle(deviatingEventCheck(at(14, 58)))
	w.handle(deviatingEventCheck(at(15, 1).Add(time.Hour)))
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	devs := rowsOfKind(readEventLines(t, eventsFile(dir, clock.t)), "deviation")
	type row struct{ ts, eventTs int64 }
	var got []row
	for _, d := range devs {
		got = append(got, row{int64(d["ts"].(float64)), int64(d["event_ts"].(float64))})
	}
	want := []row{
		{at(14, 59).Unix(), at(14, 59).Unix()},
		{at(15, 1).Unix(), at(15, 1).Unix()},
		{at(15, 0).Unix(), at(14, 58).Unix()},               // delayed: the bucket's start
		{at(15, 1).Unix(), at(15, 1).Add(time.Hour).Unix()}, // ahead: the writer's clock
	}
	if !slices.Equal(got, want) {
		t.Errorf("deviation (ts, event_ts) = %v, want %v", got, want)
	}
}

// The writer's cell → location map is cleared before an insert would take
// it past deriveZoneCacheMax.
func TestDeriveEventsZoneCacheCapped(t *testing.T) {
	withZoneCacheMax(t, 3)
	clock := &testClock{time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, t.TempDir(), clock)
	defer func() { _ = w.close() }()
	for i, c := range zoneCacheCells(7) {
		ev := agreeingEventCheck(clock.t)
		ev.CellID = int64(c.ChildBeginAtLevel(15))
		if tok, _, off := w.locate(ev); tok != c.Parent(deriveEventsCellLevel).ToToken() || off != 60 {
			t.Fatalf("cell %d: %s %d, want %s +60", i, tok, off, c.Parent(deriveEventsCellLevel).ToToken())
		}
		if len(w.zones) > 3 {
			t.Fatalf("after %d cells: %d entries, want ≤ 3", i+1, len(w.zones))
		}
	}
}

// writeEvents runs evs through a writer in the given checks mode and returns
// the rows of its day's file.
func writeEvents(t *testing.T, checks string, evs ...deriveEventCheck) []map[string]any {
	t.Helper()
	dir := t.TempDir()
	clock := &testClock{time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.checks = checks
	for _, ev := range evs {
		w.handle(ev)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	return readEventLines(t, eventsFile(dir, clock.t))
}

func TestEventsCheckRowsAll(t *testing.T) {
	clock := time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)
	ev := agreeingEventCheck(clock)
	ev.First = true
	rows := rowsOfKind(writeEvents(t, "all", ev), "check")
	if len(rows) != 1 {
		t.Fatalf("got %d check rows, want 1", len(rows))
	}
	if rows[0]["zone"] != "Europe/London" || rows[0]["first"] != true {
		t.Errorf("zone %v first %v, want Europe/London true", rows[0]["zone"], rows[0]["first"])
	}
	if _, ok := rows[0]["published"]; ok {
		t.Error("published present without a captured value")
	}
}

func TestEventsCheckRowsDeviationsMode(t *testing.T) {
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC))
	rows := writeEvents(t, "deviations", ev)
	if len(rows) != 1 || rows[0]["kind"] != "summary" || rows[0]["checked"] != 1.0 {
		t.Errorf("rows %v, want only the summary with checked 1", rows)
	}
}

func publishedLikeBase(ev deriveEventCheck) publishedValues {
	return publishedValues{Valid: true, IVs: true, Level: ev.Check.Derived.Level,
		Move1: ev.Check.Moves.Move1, Move2: ev.Check.Moves.Move2, Size: ev.Check.Derived.Size}
}

func TestEventsPublishedDiffWritten(t *testing.T) {
	now := time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)
	ev := agreeingEventCheck(now)
	ev.Published = publishedLikeBase(ev)
	ev.Published.Level += 5
	rows := rowsOfKind(writeEvents(t, "deviations", ev), "check")
	if len(rows) != 1 {
		t.Fatalf("got %d check rows, want 1", len(rows))
	}
	pub, _ := rows[0]["published"].(map[string]any)
	if pub["level"] != float64(ev.Check.Derived.Level+5) || pub["ivs"] != true {
		t.Errorf("published %v, want level derived+5", pub)
	}

	same := agreeingEventCheck(now)
	same.Published = publishedLikeBase(same)
	if rows := writeEvents(t, "deviations", same); len(rows) != 1 {
		t.Errorf("published equal to base wrote %d rows, want only the summary", len(rows))
	}
	// Each other dimension counts too.
	for name, mut := range map[string]func(*publishedValues){
		"move1": func(p *publishedValues) { p.Move1 = 0 },
		"move2": func(p *publishedValues) { p.Move2++ },
		"size":  func(p *publishedValues) { p.Size = 0 },
	} {
		e := agreeingEventCheck(now)
		e.Published = publishedLikeBase(e)
		mut(&e.Published)
		if len(rowsOfKind(writeEvents(t, "deviations", e), "check")) != 1 {
			t.Errorf("%s differing wrote no check row", name)
		}
	}
	// Size with no opinion is not compared.
	e := agreeingEventCheck(now)
	e.Agree.Size = dimNoOpinion
	e.Published = publishedLikeBase(e)
	e.Published.Size = 0
	if len(rowsOfKind(writeEvents(t, "deviations", e), "check")) != 0 {
		t.Error("size without an opinion wrote a check row")
	}
}

func TestEventsPublishedWithheldWritten(t *testing.T) {
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC))
	ev.Published = publishedLikeBase(ev)
	ev.Published.IVs = false
	if len(rowsOfKind(writeEvents(t, "deviations", ev), "check")) != 1 {
		t.Error("withheld IVs wrote no check row")
	}
}

func TestEventsPublishedAbsentForNewRecord(t *testing.T) {
	ev := agreeingEventCheck(time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC))
	rows := rowsOfKind(writeEvents(t, "all", ev), "check")
	if len(rows) != 1 {
		t.Fatalf("got %d rows", len(rows))
	}
	if _, ok := rows[0]["published"]; ok {
		t.Error("published written for a check without captured values")
	}
}

func TestEventsSightingRow(t *testing.T) {
	now := time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)
	s := agreeingEventCheck(now)
	s.Sighting, s.ToLearner = true, true
	rows := writeEvents(t, "all", s)
	got := rowsOfKind(rows, "sighting")
	if len(got) != 1 || got[0]["zone"] != "Europe/London" || got[0]["pokemon_id"] != 959.0 ||
		got[0]["strong"] != true || got[0]["bucket_s"] != 900.0 {
		t.Errorf("sighting rows %v", got)
	}
	if rowsOfKind(rows, "summary")[0]["seen"] != 1.0 {
		t.Error("sighting not counted in seen")
	}
	s.ToLearner = false
	rows = writeEvents(t, "all", s)
	if len(rowsOfKind(rows, "sighting")) != 0 || rowsOfKind(rows, "summary")[0]["seen"] != 1.0 {
		t.Error("sighting not sent to the learner wrote a row or was not counted")
	}
	s.ToLearner = true
	if rows := writeEvents(t, "deviations", s); len(rowsOfKind(rows, "sighting")) != 0 {
		t.Error("deviations mode wrote a sighting row")
	}
}

// An unknown zone (empty lookup, failed load, or no cell) is written as "",
// never "UTC"; a real zone keeps its IANA name.
func TestEventsZoneUnknownIsEmpty(t *testing.T) {
	now := time.Date(2026, 7, 15, 10, 3, 0, 0, time.UTC)
	clock := &testClock{now}
	w := newTestDeriveEventsWriter(t, t.TempDir(), clock)
	defer func() { _ = w.close() }()

	ev := agreeingEventCheck(now)
	if _, zone, _ := w.locate(ev); zone != "Europe/London" {
		t.Errorf("zone %q, want Europe/London", zone)
	}
	if loc := w.location(""); loc.String() != "" {
		t.Errorf("empty lookup gives zone %q, want empty", loc)
	}
	if loc := w.location("Not/AZone"); loc.String() != "" {
		t.Errorf("unloadable zone gives %q, want empty", loc)
	}
	ev.Lat, ev.Lon = 10, 10
	cell := s2.CellIDFromLatLng(s2.LatLngFromDegrees(10, 10)).Parent(deriveEventsCellLevel)
	w.zones[cell] = w.location("")
	if tok, zone, off := w.locate(ev); tok == "" || zone != "" || off != 0 {
		t.Errorf("unknown zone: %q %q %d, want a cell, zone empty, offset 0", tok, zone, off)
	}
	if tok, zone, _ := w.locate(deriveEventCheck{Time: now}); tok != "" || zone != "" {
		t.Errorf("no cell: %q %q", tok, zone)
	}
}
