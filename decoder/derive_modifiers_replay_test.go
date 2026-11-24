package decoder

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
