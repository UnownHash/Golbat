package decoder

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golbat/derive/encounter"
)

// replayCheck is a first encounter at cell index i of cells, at ts; delta is
// the observed level minus the derived one.
func replayCheck(ts time.Time, cell int, cells []int64, delta int32) deriveEventCheck {
	ev := agreeingEventCheck(ts)
	ev.First = true
	ev.Lat, ev.Lon = 0, 0
	ev.CellID = cells[cell]
	ev.Check.Derived.Level = 38
	ev.Check.Observed = encounter.Values{Attack: 13, Defense: 13, Stamina: 15, Level: 38 + delta, Size: 4}
	if delta != 0 {
		ev.Agree.Level = dimDisagree
	}
	return ev
}

// simulateModifierLog runs a zone-wide +5 event through the real runtime and
// writer, synchronously on an injected clock, sweeping at whole minutes of
// event time as the replay does, and returns the log's directory.
func simulateModifierLog(t *testing.T, checks string) string {
	t.Helper()
	return simulateModifierLogWith(t, checks, false)
}

// simulateModifierLogWith is simulateModifierLog; with sightings, a first
// sighting of the scope arrives minutes after the last check, its map
// time ten minutes before the server time the learner gets, and keeps the
// modifier alive until later than without it.
func simulateModifierLogWith(t *testing.T, checks string, sightings bool) string {
	t.Helper()
	dir := t.TempDir()
	clock := &testClock{modT0}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.checks = checks
	rt := newModifierRuntime(defaultModifierParams(), 1)
	rt.clock = clock.now
	rt.setTrace(w)
	drain := func() (ended bool) {
		for {
			select {
			case row := <-w.traces:
				w.handleTrace(row)
				ended = ended || row.Event == "ended"
			default:
				return ended
			}
		}
	}
	w.handleTrace(modifierParamsRow(rt.learner.p, checks, modT0.Unix()))

	var cells []int64
	for _, c := range modWideCells(12) {
		cells = append(cells, int64(c))
	}
	type step struct {
		cell  int
		delta int32
	}
	// 10 matches confirm; two agreements pause; a match unpauses; more matches.
	steps := []step{{0, 5}, {1, 5}, {2, 5}, {3, 5}, {4, 5}, {5, 5}, {6, 5}, {7, 5}, {8, 5}, {9, 5},
		{10, 0}, {11, 0}, {10, 5}, {0, 5}, {1, 5}, {2, 5}, {3, 5}, {4, 5}, {5, 5}}
	ts := modT0
	for _, s := range steps {
		ts = ts.Add(time.Second)
		clock.t = ts
		ev := replayCheck(ts, s.cell, cells, s.delta)
		w.handle(ev)
		rt.handle(newModifierEvent(ev))
		drain()
	}
	if sightings {
		// Two minutes on, a first sighting whose map time is ten minutes
		// before the server time the learner gets: its row's ts, clamped to
		// the bucket start, is before the modifier confirmed.
		clock.t = ts.Add(2 * time.Minute)
		s := agreeingEventCheck(clock.t.Add(-10 * time.Minute))
		s.Sighting, s.ToLearner, s.LearnerUnix = true, true, clock.t.Unix()
		s.Lat, s.Lon, s.CellID = 0, 0, cells[0]
		w.handle(s)
		me := newModifierEvent(s)
		me.Unix = s.LearnerUnix
		rt.handle(me)
		drain()
		ts = clock.t
	}
	// Sweep each whole minute until the modifier has ended unseen.
	for m := ts.Truncate(time.Minute).Add(time.Minute); ; m = m.Add(time.Minute) {
		if m.After(ts.Add(3 * time.Hour)) {
			t.Fatal("modifier never ended")
		}
		clock.t = m
		rt.sweep(m)
		if drain() {
			break
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func replayFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, deriveEventsFilePrefix+"*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no events files in %s: %v", dir, err)
	}
	return files
}

func replayEventTs(t *testing.T, rows []json.RawMessage, event string) (int64, bool) {
	t.Helper()
	for _, r := range rows {
		var row deriveEventsModifierRow
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		if row.Event == event {
			return row.EventTs, true
		}
	}
	return 0, false
}

func TestModReplayReproducesTrace(t *testing.T) {
	dir := simulateModifierLog(t, "all")
	res, err := ReplayModifierLog(replayFiles(t, dir), ModifierReplayOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Mismatched != 0 || res.Compared < 6 {
		t.Fatalf("compared %d mismatched %d, want >= 6 and 0 (incomplete %v)", res.Compared, res.Mismatched, res.Incomplete)
	}
	if len(res.Incomplete) != 0 {
		t.Fatalf("incomplete %v", res.Incomplete)
	}
}

// Sightings carry the learner's own (server) time: one whose map time (the
// row's ts, clamped to the bucket) is before the modifier confirmed still
// counts in sightings_applied as the live learner counted it.
func TestModReplayReproducesTraceWithSightings(t *testing.T) {
	dir := simulateModifierLogWith(t, "all", true)
	files := replayFiles(t, dir)
	res, err := ReplayModifierLog(files, ModifierReplayOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Mismatched != 0 || res.Compared < 6 {
		t.Fatalf("compared %d mismatched %d, want >= 6 and 0 (incomplete %v)", res.Compared, res.Mismatched, res.Incomplete)
	}
	applied := func(rows []map[string]any) any {
		for _, r := range rows {
			if r["kind"] == "modifier" && r["event"] == "ended" {
				return r["sightings_applied"]
			}
		}
		return nil
	}
	var replayed []map[string]any
	for _, raw := range res.Rows {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		replayed = append(replayed, m)
	}
	logged := readEventLines(t, files[0])
	if l, r := applied(logged), applied(replayed); l != 1.0 || r != l {
		t.Fatalf("sightings_applied on ended: logged %v replayed %v, want 1 in both", l, r)
	}
}

// Every start row is a restart: a learner that saw 6 matches before one and
// 6 after never confirms (10 needed), and rows before the first start row
// are not fed.
func TestModReplayRestartResetsLearner(t *testing.T) {
	cells := []int64{}
	for _, c := range modWideCells(12) {
		cells = append(cells, int64(c))
	}
	write := func(preFirstStart bool) []string {
		dir := t.TempDir()
		clock := &testClock{modT0}
		w := newTestDeriveEventsWriter(t, dir, clock)
		w.checks = "all"
		ts, fed := modT0, 0
		feed := func(n int) {
			for i := fed; i < fed+n; i++ {
				ts = ts.Add(time.Second)
				clock.t = ts
				w.handle(replayCheck(ts, i%len(cells), cells, 5))
			}
			fed += n
		}
		if preFirstStart {
			feed(12) // would confirm on its own
		}
		clock.t = ts.Add(time.Second)
		ts = clock.t
		w.handleTrace(modifierParamsRow(defaultModifierParams(), "all", ts.Unix()))
		feed(6)
		clock.t = ts.Add(time.Second)
		ts = clock.t
		w.handleTrace(modifierParamsRow(defaultModifierParams(), "all", ts.Unix())) // restart
		feed(6)
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
		return replayFiles(t, dir)
	}
	for _, pre := range []bool{false, true} {
		res, err := ReplayModifierLog(write(pre), ModifierReplayOptions{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := replayEventTs(t, res.Rows, "confirmed"); ok {
			t.Errorf("pre=%v: confirmed across a restart or from rows before the first start", pre)
		}
		if _, ok := replayEventTs(t, res.Rows, "candidate"); !ok {
			t.Errorf("pre=%v: no candidate row", pre)
		}
	}
}

// A replay with To set does not sweep past To: a modifier not yet unseen at
// To has not ended, though the log has its end hours later.
func TestModReplayTailBoundedByTo(t *testing.T) {
	files := replayFiles(t, simulateModifierLog(t, "all"))
	full, err := ReplayModifierLog(files, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := replayEventTs(t, full.Rows, "ended"); !ok {
		t.Fatal("full replay has no ended row")
	}
	res, err := ReplayModifierLog(files, ModifierReplayOptions{To: modT0.Add(30 * time.Second)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if ts, ok := replayEventTs(t, res.Rows, "ended"); ok {
		t.Fatalf("replay bounded to To has an ended row at %d", ts)
	}
}

// Writer-side drops (events queue, lines lost to an outage, trace rows) are
// written as a dropped row and make a replay incomplete.
func TestModReplayWriterDropsIncomplete(t *testing.T) {
	clock := &testClock{modT0}
	dir := t.TempDir()
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.handleTrace(modifierParamsRow(defaultModifierParams(), "all", modT0.Unix()))
	w.eventsDrops.Add(4)
	w.traceDrops.Add(2)
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	files := replayFiles(t, dir)
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, line := range strings.Split(string(data), "\n") {
		var row deriveEventsModifierRow
		if json.Unmarshal([]byte(line), &row) == nil && row.Event == "dropped" {
			found = row.EventsDropped == 4 && row.TraceDropped == 2
		}
	}
	if !found {
		t.Fatalf("no dropped row with events_dropped 4 and trace_dropped 2 in:\n%s", data)
	}
	res, err := ReplayModifierLog(files, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Incomplete, "events log dropped") {
		t.Errorf("incomplete %v lacks %q", res.Incomplete, "events log dropped")
	}
	if slices.Contains(res.Incomplete, "learner dropped") {
		t.Errorf("incomplete %v blames the learner", res.Incomplete)
	}
}

func TestModReplayWhatIf(t *testing.T) {
	dir := simulateModifierLog(t, "all")
	files := replayFiles(t, dir)
	base, err := ReplayModifierLog(files, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	was, ok := replayEventTs(t, base.Rows, "confirmed")
	if !ok {
		t.Fatal("baseline replay has no confirmed row")
	}
	res, err := ReplayModifierLog(files, ModifierReplayOptions{Confirm: 14}, false)
	if err != nil {
		t.Fatal(err)
	}
	now, ok := replayEventTs(t, res.Rows, "confirmed")
	if !ok {
		t.Fatal("no confirmed row with confirm 14")
	}
	if now <= was {
		t.Fatalf("confirmed at %d with confirm 14, want after %d", now, was)
	}
}

func TestModReplayWarnsIncomplete(t *testing.T) {
	clock := &testClock{modT0}
	dir := t.TempDir()
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.handle(deviatingEventCheck(modT0))
	// A check row written for a published difference does not make a
	// deviations-mode log complete.
	pub := agreeingEventCheck(modT0.Add(time.Second))
	pub.Published = publishedLikeBase(pub)
	pub.Published.Level += 5
	w.handle(pub)
	w.handleTrace(modifierParamsRow(defaultModifierParams(), "deviations", modT0.Unix()))
	w.handleTrace(&deriveEventsModifierRow{Kind: "modifier", Ts: modT0.Unix(), Event: "dropped", Dropped: 3})
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayModifierLog(replayFiles(t, dir), ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"checks=deviations: agreements missing", "learner dropped"} {
		if !slices.Contains(res.Incomplete, want) {
			t.Errorf("incomplete %v lacks %q", res.Incomplete, want)
		}
	}
}

func TestModReplayEventFromRow(t *testing.T) {
	ev := replayCheck(modT0, 3, []int64{0, 0, 0, int64(modWideCells(4)[3])}, 5)
	ev.Check.Move1, ev.Check.Move2 = 200, 494
	ev.Check.Moves = derivedMoveResult{Resolved: true, QuickPool: []int{100, 200}, ChargedPool: []int{300, 400, 500},
		QuickRoll: 77, ChargedRoll: 88}
	ev.Agree.Charged = dimDisagree
	ev.Agree.Size = dimNoOpinion
	w := newTestDeriveEventsWriter(t, t.TempDir(), &testClock{modT0})
	cell, zone, offset := w.locate(ev)
	data, err := json.Marshal(w.deviationRow(ev, modT0.Unix(), cell, zone, offset))
	if err != nil {
		t.Fatal(err)
	}
	var row deriveEventsDeviation
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if got, want := modifierEventFromRow(&row), newModifierEvent(ev); got != want {
		t.Fatalf("event from row %+v, want %+v", got, want)
	}
}

func TestModReplayTruncatedLastLine(t *testing.T) {
	dir := simulateModifierLog(t, "all")
	f := replayFiles(t, dir)[0]
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(dir, "a-truncated.jsonl")
	if err := os.WriteFile(ok, append(data, []byte(`{"kind":"check","ts":1,"event_ts`)...), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayModifierLog([]string{ok}, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatalf("truncated last line aborted the replay: %v", err)
	}
	if !slices.Contains(res.Incomplete, "truncated line in a-truncated.jsonl") {
		t.Fatalf("incomplete %v lacks the truncation reason", res.Incomplete)
	}
	bad := filepath.Join(dir, "b-bad.jsonl")
	if err := os.WriteFile(bad, []byte("{not json\n"+string(data)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayModifierLog([]string{bad}, ModifierReplayOptions{}, false); err == nil {
		t.Fatal("a malformed line before the last did not fail the replay")
	}
}

// An input whose event time is further behind the newest read than the
// reorder buffer holds is fed out of order and reported.
func TestModReplayReportsLateInput(t *testing.T) {
	dir := simulateModifierLog(t, "all")
	f := replayFiles(t, dir)[0]
	// The earliest first encounter again, after one well past the newest:
	// by then everything up to the newest has been fed.
	var early, newer []byte
	for _, line := range strings.Split(string(mustRead(t, f)), "\n") {
		if !strings.Contains(line, `"first":true`) {
			continue
		}
		if early == nil {
			early = []byte(line)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		m["event_ts"] = m["event_ts"].(float64) + 2*modReplayReorder
		newer, _ = json.Marshal(m)
	}
	if early == nil {
		t.Fatal("no first-encounter row in the simulated log")
	}
	data := append(mustRead(t, f), newer...)
	data = append(append(append(data, '\n'), early...), '\n')
	p := filepath.Join(dir, "late.jsonl")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayModifierLog([]string{p}, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Incomplete, func(s string) bool { return strings.HasPrefix(s, "1 inputs more than") }) {
		t.Fatalf("incomplete %v lacks the late input", res.Incomplete)
	}
}

// The second pass reads no further than the first did: lines appended to a
// file still being written are not read.
func TestEachReplayLineLimit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.jsonl")
	if err := os.WriteFile(p, []byte("{\"a\":1}\n\n{\"b\":2}\n{\"c\":"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	var lasts []bool
	collect := func(line []byte, _ int, last bool) error {
		got = append(got, strings.TrimSpace(string(line)))
		lasts = append(lasts, last)
		return nil
	}
	if _, err := eachReplayLine(p, 17, collect); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{`{"a":1}`, `{"b":2}`}) || !slices.Equal(lasts, []bool{false, true}) {
		t.Fatalf("lines %q last %v", got, lasts)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A logged transition the replay does not reproduce, and a replayed one the
// log lacks, are both listed.
func TestModReplayListsUnmatched(t *testing.T) {
	dir := simulateModifierLog(t, "all")
	f := replayFiles(t, dir)[0]
	var kept []string
	removed := ""
	for _, line := range strings.Split(string(mustRead(t, f)), "\n") {
		if removed == "" && strings.Contains(line, `"event":"confirmed"`) {
			removed = line
			continue
		}
		kept = append(kept, line)
	}
	if removed == "" {
		t.Fatal("no confirmed row in the simulated log")
	}
	var row deriveEventsModifierRow
	if err := json.Unmarshal([]byte(removed), &row); err != nil {
		t.Fatal(err)
	}
	// The same transition, logged an hour away: unmatched both ways.
	row.EventTs += 3600
	moved, _ := json.Marshal(row)
	p := filepath.Join(dir, "unmatched.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(append(kept, string(moved)), "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayModifierLog([]string{p}, ModifierReplayOptions{}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []ModifierReplayUnmatched{
		{false, row.EventTs - 3600, "confirmed", row.ID},
		{true, row.EventTs, "confirmed", row.ID},
	}
	if res.Mismatched != 2 || !slices.Equal(res.Unmatched, want) {
		t.Fatalf("mismatched %d unmatched %+v, want %+v", res.Mismatched, res.Unmatched, want)
	}
}

// A candidate past its deadline ends at the first sweep after it: at a whole
// minute by default, at SweepPhase past one when set.
func TestModReplaySweepPhase(t *testing.T) {
	cells := []int64{}
	for _, c := range modWideCells(3) { // too few cells to go zone-wide
		cells = append(cells, int64(c))
	}
	dir := t.TempDir()
	clock := &testClock{modT0}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.checks = "all"
	w.handleTrace(modifierParamsRow(defaultModifierParams(), "all", modT0.Unix()))
	for i := 0; i <= 15; i++ { // a match every 10 minutes, past the 2 h deadline
		ts := modT0.Add(time.Duration(i)*10*time.Minute + 7*time.Second)
		clock.t = ts
		w.handle(replayCheck(ts, i%len(cells), cells, 5))
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []time.Duration{0, 47 * time.Second} {
		res, err := ReplayModifierLog(replayFiles(t, dir), ModifierReplayOptions{SweepPhase: phase}, false)
		if err != nil {
			t.Fatal(err)
		}
		var ended []int64
		for _, raw := range res.Rows {
			var row deriveEventsModifierRow
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.Event == "ended" && row.Reason == "unconfirmed" {
				ended = append(ended, row.EventTs)
			}
		}
		if len(ended) == 0 {
			t.Fatalf("phase %s: no unconfirmed end", phase)
		}
		if got := time.Duration(ended[0]%60) * time.Second; got != phase {
			t.Errorf("phase %s: ended at %ds past the minute", phase, ended[0]%60)
		}
	}
}

func TestUntilNextSweepAligned(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 4, 47, 300_000_000, time.UTC)
	if got, want := untilNextSweep(now, time.Minute), 12*time.Second+700*time.Millisecond; got != want {
		t.Fatalf("until next sweep %s, want %s", got, want)
	}
	if got := untilNextSweep(now.Truncate(time.Minute), time.Minute); got != time.Minute {
		t.Fatalf("on the minute: until next sweep %s, want 1m", got)
	}
}

// poolLogPhase is a run of first encounters of strong 959/3272 logged by a
// Golbat whose quick pool had n moves (101..100+n) while the game's had g.
type poolLogPhase struct {
	n, g  int32
	count int
}

// poolLogCharged is the charged pool in every phase.
var poolLogCharged = []int{268, 300}

// simulatePoolLog writes the phases' encounters (5 s apart, round-robin over
// five cells, every dimension but the quick move agreeing) with the
// writer, then strips the pool fields as a log from before them lacks them,
// and returns the files.
func simulatePoolLog(t *testing.T, seed uint64, phases ...poolLogPhase) []string {
	t.Helper()
	dir := t.TempDir()
	clock := &testClock{modT0}
	w := newTestDeriveEventsWriter(t, dir, clock)
	w.checks = "all"
	w.handleTrace(modifierParamsRow(defaultModifierParams(), "all", modT0.Unix()))
	rng := rand.New(rand.NewPCG(seed, 7))
	cells := modWideCells(5)
	ts := modT0
	i := 0
	for _, ph := range phases {
		quick := make([]int, ph.n)
		for k := range quick {
			quick[k] = 101 + k
		}
		for range ph.count {
			ts = ts.Add(5 * time.Second)
			clock.t = ts
			ev := agreeingEventCheck(ts)
			ev.EncounterID, ev.Boosted, ev.First = rng.Uint64(), false, true
			ev.Lat, ev.Lon, ev.CellID = 0, 0, int64(cells[i%len(cells)])
			i++
			draw := encounter.Derive(ev.EncounterID, false, ev.Strong, ev.Form)
			md := draw.MoveDraw(ph.n, int32(len(poolLogCharged)))
			gi := encounter.IndexFor(md.QuickRoll, ph.g)
			obs := 101 + gi
			if gi >= ph.n {
				obs = 901 + gi - ph.n
			}
			ev.Check.Moves = derivedMoveResult{Move1: int32(quick[md.QuickIndex]),
				Move2: int32(poolLogCharged[md.ChargedIndex]), QuickRoll: md.QuickRoll, ChargedRoll: md.ChargedRoll,
				QuickPool: quick, ChargedPool: poolLogCharged, Resolved: true}
			ev.Check.Move1, ev.Check.Move2 = obs, ev.Check.Moves.Move2
			if obs != ev.Check.Moves.Move1 {
				ev.Agree.Quick = dimDisagree
			}
			w.handle(ev)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	files := replayFiles(t, dir)
	for _, f := range files {
		var out []byte
		for _, row := range readEventLines(t, f) {
			for _, k := range []string{"quick_roll", "charged_roll", "quick_pool", "charged_pool", "pool_form",
				"obs_quick_index", "obs_charged_index"} {
				delete(row, k)
			}
			line, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			out = append(append(out, line...), '\n')
		}
		plain := strings.TrimSuffix(f, ".gz")
		if plain != f {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(plain, out, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return replayFiles(t, dir)
}

// writePoolMasterFile writes a masterfile whose 959/3272 has quick moves
// 101..100+n and the charged pool, and parses it.
func writePoolMasterFile(t *testing.T, n int) MasterFileData {
	t.Helper()
	quick := make([]int, n)
	for k := range quick {
		quick[k] = 101 + k
	}
	data, err := json.Marshal(map[string]any{"pokemon": map[string]any{"959": map[string]any{
		"name": "Test", "types": []int{1}, "quick_moves": quick, "charged_moves": poolLogCharged,
		"forms": map[string]any{"3272": map[string]any{"types": []int{1}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "masterfile.json")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	mf, err := ParseMasterFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return mf
}

// replayPoolEvents is the replay's pool rows as "event reason".
func replayPoolEvents(t *testing.T, rows []json.RawMessage) []string {
	t.Helper()
	var out []string
	for _, r := range rows {
		var row deriveEventsModifierRow
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		if row.Type == "stale_pool" {
			out = append(out, strings.TrimSpace(row.Event+" "+row.Reason))
		}
	}
	return out
}

// Rows written before the pool fields get them from a given masterfile:
// with it the replay finds the stale pool, without it nothing.
func TestModReplayMasterFileFillsOldRows(t *testing.T) {
	files := simulatePoolLog(t, 9, poolLogPhase{n: 3, g: 4, count: 60})
	if strings.Contains(string(mustRead(t, files[0])), `"quick_pool"`) {
		t.Fatal("pool fields not stripped")
	}
	before := getMasterFileData()
	mf := writePoolMasterFile(t, 3)
	res, err := ReplayModifierLog(files, ModifierReplayOptions{MasterFiles: []MasterFileData{mf}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := replayPoolEvents(t, res.Rows); !slices.Equal(got, []string{"pool_stale"}) {
		t.Fatalf("with the masterfile: pool rows %q, want [pool_stale]", got)
	}
	// -compare covers pool rows: the log has none, so the replayed
	// pool_stale is unmatched.
	res, err = ReplayModifierLog(files, ModifierReplayOptions{MasterFiles: []MasterFileData{mf}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Unmatched, func(u ModifierReplayUnmatched) bool {
		return !u.Logged && u.Event == "pool_stale" && strings.Contains(u.ID, "-stale_pool-959-0-quick")
	}) {
		t.Fatalf("compare unmatched %+v lacks the replayed pool_stale", res.Unmatched)
	}
	res, err = ReplayModifierLog(files, ModifierReplayOptions{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := replayPoolEvents(t, res.Rows); len(got) != 0 {
		t.Fatalf("without a masterfile: pool rows %q, want none", got)
	}
	if after := getMasterFileData(); after.Initialized != before.Initialized || len(after.Pokemon) != len(before.Pokemon) {
		t.Fatal("ParseMasterFile or the replay installed the masterfile")
	}
}

// A log spanning a masterfile reload replays with both versions: each row
// resolves to the version its logged derived moves came from, so the pool
// turns stale under the old one and clears on the reload.
func TestModReplayMasterFilesPickByDerivedMove(t *testing.T) {
	files := simulatePoolLog(t, 9, poolLogPhase{n: 3, g: 4, count: 60}, poolLogPhase{n: 4, g: 4, count: 20})
	mf3, mf4 := writePoolMasterFile(t, 3), writePoolMasterFile(t, 4)
	res, err := ReplayModifierLog(files, ModifierReplayOptions{MasterFiles: []MasterFileData{mf3, mf4}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := replayPoolEvents(t, res.Rows); !slices.Equal(got, []string{"pool_stale", "pool_cleared reload"}) {
		t.Fatalf("pool rows %q, want [pool_stale, pool_cleared reload]", got)
	}

	// Row by row: old rows resolve to the old file; a new row the old file
	// also reproduces stays on it until the first that only the new one
	// does, and every row after that resolves to the new one.
	rows := poolLogRows(t, files)
	if len(rows) != 80 {
		t.Fatalf("%d rows, want 80", len(rows))
	}
	mfs := []MasterFileData{mf3, mf4}
	stripped := slices.Clone(rows)
	sizes := resolvePoolSizes(t, rows, mfs)
	moved := -1
	for i, d := range rows {
		want := uint8(3)
		if i >= 60 {
			if moved < 0 && encounter.IndexFor(d.QuickRoll, 3) != encounter.IndexFor(d.QuickRoll, 4) {
				moved = i
			}
			if moved >= 0 {
				want = 4
			}
		}
		if sizes[i] != want {
			t.Fatalf("row %d: quick pool %d, want %d (moved at %d)", i, sizes[i], want, moved)
		}
	}
	if moved < 0 {
		t.Fatal("no new row only the new file reproduces")
	}
	d := stripped[0]
	d.DerivedMove1 = 999
	newModReplayPools(mfs).fill(&d)
	if ev := modifierEventFromRow(&d); ev.QuickPool != 0 || ev.ObsQuickIdx != modIdxNone {
		t.Fatalf("a row no file reproduces got pools %+v", ev)
	}
	d = stripped[0]
	d.DerivedMove1, d.DerivedMove2 = 0, 0
	newModReplayPools(mfs).fill(&d)
	if ev := modifierEventFromRow(&d); ev.QuickPool != 0 {
		t.Fatal("a row with no derived moves fit a file")
	}
}

// poolLogRows is the check and deviation rows of a simulated pool log.
func poolLogRows(t *testing.T, files []string) []deriveEventsDeviation {
	t.Helper()
	var rows []deriveEventsDeviation
	for _, f := range files {
		for _, m := range readEventLines(t, f) {
			if m["kind"] != "check" && m["kind"] != "deviation" {
				continue
			}
			data, _ := json.Marshal(m)
			var d deriveEventsDeviation
			if err := json.Unmarshal(data, &d); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, d)
		}
	}
	return rows
}

// resolvePoolSizes resolves rows in place, in order as the replay does, and
// returns each one's quick pool size (0 = unresolved), checking the
// observed index.
func resolvePoolSizes(t *testing.T, rows []deriveEventsDeviation, mfs []MasterFileData) []uint8 {
	t.Helper()
	p := newModReplayPools(mfs)
	sizes := make([]uint8, len(rows))
	for i := range rows {
		d := &rows[i]
		if modifierEventFromRow(d).QuickPool != 0 {
			t.Fatalf("row %d: pool before filling", i)
		}
		p.fill(d)
		ev := modifierEventFromRow(d)
		sizes[i] = ev.QuickPool
		if ev.QuickPool == 0 {
			continue
		}
		if ev.ChargedPool != 2 {
			t.Fatalf("row %d: charged pool %d, want 2", i, ev.ChargedPool)
		}
		if want := modPoolIndex(firstN(ev.QuickPool), d.ObservedMove1); ev.ObsQuickIdx != want {
			t.Fatalf("row %d: observed quick index %d, want %d", i, ev.ObsQuickIdx, want)
		}
	}
	return sizes
}

// A newer file that is itself stale: rows derived from it often fit the
// older file too, and must not go back to it (a size change is a reload to
// the detector). Given oldest first, the old pool is flagged, cleared on the
// reload, and the new pool flagged with no further clear.
func TestModReplayMasterFilesForwardOnly(t *testing.T) {
	const seed = 9
	files := simulatePoolLog(t, seed, poolLogPhase{n: 3, g: 4, count: 60}, poolLogPhase{n: 4, g: 5, count: 300})
	mf3, mf4 := writePoolMasterFile(t, 3), writePoolMasterFile(t, 4)
	res, err := ReplayModifierLog(files, ModifierReplayOptions{MasterFiles: []MasterFileData{mf3, mf4}}, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res.Rows {
		var row deriveEventsModifierRow
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		if row.Type == "stale_pool" {
			got = append(got, fmt.Sprintf("%s %s %v", row.Event, row.Reason, row.Effect["pool_size"]))
		}
	}
	want := []string{"pool_stale  3", "pool_cleared reload 3", "pool_stale  4"}
	if !slices.Equal(got, want) {
		t.Fatalf("pool rows %q, want %q", got, want)
	}
	if len(res.Incomplete) != 0 {
		t.Fatalf("incomplete %v", res.Incomplete)
	}

	rows := poolLogRows(t, files)
	sizes := resolvePoolSizes(t, rows, []MasterFileData{mf3, mf4})
	moved := slices.Index(sizes[60:], 4)
	if moved < 0 {
		t.Fatal("no phase-2 row resolved to 4")
	}
	for i := 60 + moved; i < len(sizes); i++ {
		if sizes[i] != 4 {
			t.Fatalf("row %d resolved to %d after a phase-2 row resolved to 4 (row %d)", i, sizes[i], 60+moved)
		}
	}

	// Newest first: a seed whose first row only the old file reproduces, so
	// the cursor passes over the new file before it resolved a row.
	s := uint64(1)
	for ; ; s++ {
		rng := rand.New(rand.NewPCG(s, 7))
		draw := encounter.Derive(rng.Uint64(), false, true, 3272)
		roll := draw.MoveDraw(3, 2).QuickRoll
		if encounter.IndexFor(roll, 3) != encounter.IndexFor(roll, 4) {
			break
		}
	}
	files = simulatePoolLog(t, s, poolLogPhase{n: 3, g: 4, count: 60}, poolLogPhase{n: 4, g: 5, count: 300})
	res, err = ReplayModifierLog(files, ModifierReplayOptions{MasterFiles: []MasterFileData{mf4, mf3}}, false)
	if err != nil {
		t.Fatal(err)
	}
	note := "masterfile 1 resolved no row before a later one did (give -masterfile oldest first)"
	if !slices.Contains(res.Incomplete, note) {
		t.Fatalf("incomplete %v lacks %q", res.Incomplete, note)
	}
}

func firstN(n uint8) []int {
	out := make([]int, n)
	for k := range out {
		out[k] = 101 + k
	}
	return out
}

// -compare matches a pool event only with one of the same sizes: a logged
// 3→5 is not the replayed 3→4.
func TestModReplayCompareMatchesPoolSizes(t *testing.T) {
	files := simulatePoolLog(t, 9, poolLogPhase{n: 3, g: 4, count: 60})
	opt := ModifierReplayOptions{MasterFiles: []MasterFileData{writePoolMasterFile(t, 3)}}
	res, err := ReplayModifierLog(files, opt, false)
	if err != nil {
		t.Fatal(err)
	}
	var stale *deriveEventsModifierRow
	for _, r := range res.Rows {
		var row deriveEventsModifierRow
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		if row.Event == "pool_stale" {
			stale = &row
		}
	}
	if stale == nil || stale.Effect["inferred_size"] != float64(4) {
		t.Fatalf("replayed pool_stale %+v, want 3→4", stale)
	}
	for _, c := range []struct {
		inferred int
		matched  bool
	}{{4, true}, {5, false}} {
		logged := *stale
		logged.Effect = map[string]any{"slot": "quick", "pool_size": 3, "inferred_size": c.inferred}
		line, err := json.Marshal(&logged)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		f := filepath.Join(dir, filepath.Base(files[0]))
		if err := os.WriteFile(f, append(append(mustRead(t, files[0]), line...), '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := ReplayModifierLog([]string{f}, opt, true)
		if err != nil {
			t.Fatal(err)
		}
		unmatched := slices.ContainsFunc(res.Unmatched, func(u ModifierReplayUnmatched) bool {
			return u.Event == "pool_stale"
		})
		if unmatched == c.matched {
			t.Errorf("logged 3→%d: unmatched %+v, want matched %v", c.inferred, res.Unmatched, c.matched)
		}
	}
}
