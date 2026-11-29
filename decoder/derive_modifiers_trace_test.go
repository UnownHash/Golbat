package decoder

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/golang/geo/s2"
)

func traceKinds(trs []modTrace, skip ...modTraceKind) []string {
	var out []string
	for _, tr := range trs {
		if !slices.Contains(skip, tr.Kind) {
			out = append(out, tr.Kind.String())
		}
	}
	return out
}

func tracingLearner() *modifierLearner {
	l := newModifierLearner(defaultModifierParams())
	l.tracing = true
	return l
}

func TestTraceKindNames(t *testing.T) {
	want := []string{"candidate", "confirmed", "ended", "zone_wide_on", "zone_wide_off", "paused", "unpaused",
		"excluded", "readmitted", "overflow", "interval"}
	for i, w := range want {
		if got := modTraceKind(i).String(); got != w {
			t.Errorf("kind %d = %q, want %q", i, got, w)
		}
	}
}

func TestTraceLifecycle(t *testing.T) {
	l := tracingLearner()
	cells := modWideCells(12)
	confirmLevel(t, l, modT0, cells)
	trs := l.takeTrace()
	if got, want := traceKinds(trs), []string{"candidate", "zone_wide_on", "confirmed"}; !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	if v := trs[1].Verdict; v.cells < 8 || v.fresh < 10 || v.match < 10 {
		t.Fatalf("zone_wide_on verdict %+v, want cells >= 8, fresh >= 10", v)
	}
	if row := newModifierRow("zone_wide_on", trs[1]); row.Verdict == nil || row.Verdict.SpanKm < modSpreadMinKm {
		t.Fatalf("row verdict %+v, want a span of at least %v km", row.Verdict, modSpreadMinKm)
	}
	if row := newModifierRow("candidate", trs[0]); row.Verdict != nil {
		t.Fatal("a row without a verdict carries one")
	}
	ts := modT0
	feed := func(cell s2.CellID, opts ...func(*modifierEvent)) {
		ts = ts.Add(time.Second)
		l.feed(modCheck(ts, cell, opts...), modZone)
	}
	feed(cellD)
	feed(cellE)
	feed(cells[10], withLevelDelta(5))
	if got, want := traceKinds(l.takeTrace(), modTraceExcluded), []string{"paused", "unpaused"}; !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	l.sweep(ts.Add(time.Hour))
	trs = l.takeTrace()
	if got, want := traceKinds(trs), []string{"zone_wide_off", "ended"}; !slices.Equal(got, want) {
		t.Fatalf("kinds %v, want %v", got, want)
	}
	if trs[0].Lost != "unseen" || trs[1].Lost != "unseen" {
		t.Fatalf("reasons %q %q, want unseen", trs[0].Lost, trs[1].Lost)
	}
	if row := newModifierRow("ended", trs[1]); row.Reason != "unseen" || row.Status != "ended" {
		t.Fatalf("ended row reason %q status %q", row.Reason, row.Status)
	}
}

func TestTraceExcludeReadmit(t *testing.T) {
	l := tracingLearner()
	confirmLevel(t, l, modT0, modWideCells(12))
	l.takeTrace()
	l.feed(modCheck(modT0.Add(time.Second), cellD), modZone)
	trs := l.takeTrace()
	if len(trs) != 1 || trs[0].Kind != modTraceExcluded || trs[0].Cell != cellD {
		t.Fatalf("trace %v, want one excluded in cell D", traceKinds(trs))
	}
	if row := newModifierRow("excluded", trs[0]); row.Cell != cellD.ToToken() || row.Excluded != 1 {
		t.Fatalf("row cell %q excluded %d", row.Cell, row.Excluded)
	}
	l.feed(modCheck(modT0.Add(2*time.Second), cellD, withLevelDelta(5)), modZone)
	trs = l.takeTrace()
	if len(trs) != 1 || trs[0].Kind != modTraceReadmitted || trs[0].Cell != cellD {
		t.Fatalf("trace %v, want one readmitted in cell D", traceKinds(trs))
	}
}

func TestTraceOverflow(t *testing.T) {
	l := tracingLearner()
	ts := modT0
	for range 3 {
		ts = ts.Add(time.Second)
		l.feed(modCheck(ts, cellA, withLevelDelta(5)), modZone)
	}
	l.takeTrace()
	n := 0
	for ; n < 300; n++ {
		ts = ts.Add(time.Second)
		if len(l.feed(modCheck(ts, modTestCell(40.0+0.02*float64(n), -3.0)), modZone)) > 0 {
			break
		}
	}
	trs := l.takeTrace()
	count := 0
	for _, tr := range trs {
		if tr.Kind == modTraceOverflow {
			count++
		}
	}
	if count != 1 || trs[len(trs)-1].Kind != modTraceEnded || trs[len(trs)-1].Lost != "unconfirmed" {
		t.Fatalf("after %d cells: %d overflow rows, last %v, want one overflow then ended unconfirmed",
			n+1, count, traceKinds(trs[len(trs)-1:]))
	}
}

func TestTraceSizeInterval(t *testing.T) {
	l := tracingLearner()
	feedAll(l, modZone,
		modCheck(modT0, cellA, withSize(0.008, 1)),
		modCheck(modT0.Add(time.Second), cellB, withSize(0.009, 1)),
		modCheck(modT0.Add(2*time.Second), cellC, withSize(0.011, 1)),
		modCheck(modT0.Add(3*time.Second), cellA, withSize(0.015, 2)))
	if got := traceKinds(l.takeTrace(), modTraceExcluded); !slices.Contains(got, "candidate") || !slices.Contains(got, "interval") {
		t.Fatalf("opening kinds %v, want candidate and interval", got)
	}
	l.feed(modCheck(modT0.Add(4*time.Second), cellD, withSize(0.012, 1)), modZone)
	trs := l.takeTrace()
	if len(trs) != 1 || trs[0].Kind != modTraceInterval {
		t.Fatalf("trace %v, want one interval", traceKinds(trs))
	}
	row := newModifierRow("interval", trs[0])
	if row.Interval == nil || row.Interval.Lo == nil || row.Interval.Hi == nil || *row.Interval.Lo != 0.012 || *row.Interval.Hi != 0.015 {
		t.Fatalf("interval %+v, want [0.012, 0.015]", row.Interval)
	}
}

func TestTraceOffCostsNothing(t *testing.T) {
	l := newModifierLearner(defaultModifierParams())
	cells := modWideCells(12)
	confirmLevel(t, l, modT0, cells)
	l.feed(modCheck(modT0.Add(time.Second), cellD), modZone)
	l.feed(modCheck(modT0.Add(2*time.Second), cellE), modZone)
	l.sweep(modT0.Add(3 * time.Hour))
	if trs := l.takeTrace(); len(trs) != 0 {
		t.Fatalf("tracing off recorded %d rows", len(trs))
	}
	l = newModifierLearner(defaultModifierParams())
	confirmLevel(t, l, modT0, cells)
	ev := modCheck(modT0.Add(time.Second), cellD)
	l.feed(ev, modZone)
	if n := testing.AllocsPerRun(100, func() { l.feed(ev, modZone) }); n != 0 {
		t.Fatalf("steady-state feed allocates %v times, want 0", n)
	}
}

func TestTraceSightingsApplied(t *testing.T) {
	l := tracingLearner()
	cells := modWideCells(12)
	confirmLevel(t, l, modT0, cells)
	ts := modT0
	sight := func(cell s2.CellID) {
		ts = ts.Add(time.Second)
		ev := modCheck(ts, cell)
		asSighting(&ev)
		l.feed(ev, modZone)
	}
	sight(unseenCell)
	sight(cells[3])
	ts = ts.Add(time.Second)
	l.feed(modCheck(ts, cellD), modZone) // excludes D
	sight(cellD)
	ts = ts.Add(time.Second)
	l.feed(modCheck(ts, cellE), modZone) // second base check running: paused
	sight(unseenCell)
	if m := onlyActive(t, l); m.SightingsApplied != 2 || !m.Paused {
		t.Fatalf("sightings applied %d paused %v, want 2 and paused", m.SightingsApplied, m.Paused)
	}
}

// SightingsApplied is trace-only: with tracing off the learner does not count.
func TestSightingsAppliedNotCountedWithoutTracing(t *testing.T) {
	l := newModifierLearner(defaultModifierParams())
	cells := modWideCells(12)
	confirmLevel(t, l, modT0, cells)
	ev := modCheck(modT0.Add(time.Second), cells[3])
	asSighting(&ev)
	l.feed(ev, modZone)
	if m := onlyActive(t, l); m.SightingsApplied != 0 {
		t.Fatalf("sightings applied %d with tracing off, want 0", m.SightingsApplied)
	}
}

// A trace row submitted after shutdown is counted as dropped, not lost
// silently, and written as the writer's dropped row.
func TestSubmitTraceAfterShutdownCounted(t *testing.T) {
	dir := t.TempDir()
	w := newTestDeriveEventsWriter(t, dir, &testClock{t: modT0})
	w.start()
	w.shutdown()
	w.submitTrace(&deriveEventsModifierRow{Kind: "modifier", Event: "state"})
	if got := w.traceDrops.Load(); got != 1 {
		t.Fatalf("traceDrops %d after a closed-writer submit, want 1", got)
	}
}

func readTraceRows(t *testing.T, dir string, w *deriveEventsWriter) []map[string]any {
	t.Helper()
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, r := range readEventLines(t, filepath.Join(dir, "derive-events-2026-11-15.jsonl")) {
		if r["kind"] == "modifier" {
			rows = append(rows, r)
		}
	}
	return rows
}

func TestTraceRowsWritten(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{t: modT0.Add(2 * time.Hour)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	r := newModifierRuntime(defaultModifierParams(), 64)
	r.clock = func() time.Time { return modT0 }
	withModifierRuntime(t, r)
	r.setTrace(w)
	r.start()
	for i, c := range modWideCells(10) {
		r.handle(modCheck(modT0.Add(time.Duration(i)*time.Second), c, withCharged(494)))
	}
	r.sweep(modT0.Add(5 * time.Minute)) // same bucket: no state rows
	r.sweep(modT0.Add(16 * time.Minute))
	r.drops.Store(3)
	r.sweep(modT0.Add(17 * time.Minute)) // same bucket again
	r.sweep(modT0.Add(31 * time.Minute))
	r.shutdown()
	for len(w.traces) > 0 {
		w.handleTrace(<-w.traces)
	}
	rows := readTraceRows(t, dir, w)
	var events []string
	for _, row := range rows {
		events = append(events, row["event"].(string))
	}
	want := []string{"start", "candidate", "zone_wide_on", "confirmed", "state", "state", "dropped"}
	if !slices.Equal(events, want) {
		t.Fatalf("events %v, want %v", events, want)
	}
	if p := rows[0]["params"].(map[string]any); p["start"] != float64(3) || p["confirm"] != float64(10) ||
		p["window_s"] != float64(1800) || p["unseen_s"] != float64(3600) {
		t.Fatalf("start params %v", p)
	}
	m := r.learner.active()[0]
	for _, row := range rows[1:6] {
		if row["id"] != apiModifierID(m) || row["type"] != "move_pin" || row["zone"] != modZone {
			t.Fatalf("row %v: id/type/zone mismatch (want id %s)", row, apiModifierID(m))
		}
		if _, ok := row["account"]; ok {
			t.Fatal("trace row carries an account")
		}
	}
	if row := rows[4]; row["status"] != "confirmed" || row["zone_wide"] != true || row["observations"] != float64(10) ||
		row["bucket_s"] != float64(900) {
		t.Fatalf("state row %v", row)
	}
	if rows[6]["dropped"] != float64(3) {
		t.Fatalf("dropped row %v, want 3", rows[6])
	}
}

func TestTraceQueueFullDrops(t *testing.T) {
	w := newTestDeriveEventsWriter(t, t.TempDir(), &testClock{t: modT0})
	start := time.Now()
	for range 5000 {
		w.submitTrace(&deriveEventsModifierRow{Kind: "modifier", Event: "state"})
	}
	if time.Since(start) > time.Second {
		t.Fatalf("5000 submits took %v with nothing draining, want no blocking", time.Since(start))
	}
	if got := w.traceDrops.Load(); got != 5000-deriveEventsTraceQueueSize {
		t.Fatalf("dropped %d, want %d", got, 5000-deriveEventsTraceQueueSize)
	}
}

// A trace row older than the open bucket keeps the learner's time in
// event_ts; ts is the bucket start.
func TestTraceEventTsKeepsLearnerTime(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{t: modT0.Add(2 * time.Hour)}
	w := newTestDeriveEventsWriter(t, dir, clock)
	l := tracingLearner()
	confirmPin(t, l, modZone, modT0, modWideCells(10)...)
	last := l.active()[0].LastSeen
	l.takeTrace()
	// Open the writer's bucket two hours later, then end the modifier unseen.
	w.handle(agreeingEventCheck(clock.t))
	l.sweep(last.Add(time.Hour + time.Minute))
	trs := l.takeTrace()
	ended := trs[len(trs)-1]
	if ended.Kind != modTraceEnded || ended.Lost != "unseen" {
		t.Fatalf("trace %v, want an unseen end", traceKinds(trs))
	}
	w.handleTrace(newModifierRow("ended", ended))
	rows := readTraceRows(t, dir, w)
	row := rows[len(rows)-1]
	bucket := clock.t.Truncate(15 * time.Minute).Unix()
	if row["event_ts"] != float64(last.Unix()) || row["ts"] != float64(bucket) || row["bucket_start"] != float64(bucket) {
		t.Fatalf("row %v: want event_ts %d, ts and bucket_start %d", row, last.Unix(), bucket)
	}
}
