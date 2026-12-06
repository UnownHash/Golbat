package decoder

import (
	"encoding/json"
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
