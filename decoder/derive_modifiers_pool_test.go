package decoder

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/golang/geo/s2"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/guregu/null/v6"

	"golbat/derive/encounter"
	"golbat/pogo"
)

// poolGen makes encounter checks of one species and form (modCheck's,
// strong unless weak) on one slot from real encounter draws, for a game
// whose pool has g moves while Golbat's has n. Golbat's pool is moves
// 101..100+n; the game's is the same with 901.. appended. With pinEvery,
// every pinEvery-th encounter shows move pin on the slot instead, at
// pinIdx in Golbat's pool (modIdxOut when not in it): an event pin replaces
// the slot after the normal draw.
type poolGen struct {
	rng      *rand.Rand
	n, g     int32
	slot     string
	weak     bool
	pinEvery int
	pin      int32
	pinIdx   int8
	count    int
}

func newPoolGen(seed uint64, slot string, n, g int32) *poolGen {
	return &poolGen{rng: rand.New(rand.NewPCG(seed, 7)), n: n, g: g, slot: slot}
}

// next is the next encounter, at ts in cell. outOfPool reports whether the
// observed move is not in Golbat's pool.
func (p *poolGen) next(ts time.Time, cell s2.CellID) (ev modifierEvent, outOfPool bool) {
	p.count++
	ev = modCheck(ts, cell)
	ev.Strong = !p.weak
	ev.PoolForm = int16(ev.Form) // the form has its own pools
	draw := encounter.Derive(p.rng.Uint64(), false, ev.Strong, ev.Form)
	md := draw.MoveDraw(p.n, p.n)
	roll := md.QuickRoll
	if p.slot == modSlotCharged {
		roll = md.ChargedRoll
	}
	derived := 101 + encounter.IndexFor(roll, p.n)
	gi := encounter.IndexFor(roll, p.g)
	obs, idx := 101+gi, int8(gi)
	if gi >= p.n {
		obs, idx = 901+gi-p.n, modIdxOut
	}
	if p.pinEvery > 0 && p.count%p.pinEvery == 0 {
		obs, idx = p.pin, p.pinIdx
	}
	agree := dimDisagree
	if obs == derived {
		agree = dimAgree
	}
	if p.slot == modSlotQuick {
		ev.QuickRoll, ev.QuickPool, ev.ObsQuickIdx, ev.ObsQuick, ev.Agree.Quick = roll, uint8(p.n), idx, obs, agree
	} else {
		ev.ChargedRoll, ev.ChargedPool, ev.ObsChargedIdx, ev.ObsCharged, ev.Agree.Charged = roll, uint8(p.n), idx, obs, agree
	}
	return ev, idx == modIdxOut
}

// poolRun feeds count encounters from p, 5 s apart from start, round-robin
// over cells, and returns the trace kinds and transitions.
func poolRun(l *modifierLearner, p *poolGen, start time.Time, count int, cells []s2.CellID) (time.Time, []modifierTransition) {
	var trs []modifierTransition
	ts := start
	for i := range count {
		ts = start.Add(time.Duration(i) * 5 * time.Second)
		ev, _ := p.next(ts, cells[i%len(cells)])
		trs = append(trs, l.feed(ev, modZone)...)
	}
	return ts, trs
}

func poolTraces(trs []modTrace, kind modTraceKind) []modTrace {
	var out []modTrace
	for _, tr := range trs {
		if tr.Kind == kind {
			out = append(out, tr)
		}
	}
	return out
}

// strongPin is the strong scope's charged-494 pin (confirmPin's).
func strongPin(t *testing.T, l *modifierLearner) *derivationModifier {
	t.Helper()
	for _, m := range l.active() {
		if m.Type == modMovePin && m.Effect.Move == 494 && m.Scope.Strong {
			return m
		}
	}
	t.Fatal("strong pin not active")
	return nil
}

func newTracingLearner() *modifierLearner {
	l := newModifierLearner(defaultModifierParams())
	l.tracing = true
	return l
}

// staleRow checks the one pool_stale row and returns it.
func staleRow(t *testing.T, l *modifierLearner, slot string, n, m int) *deriveEventsModifierRow {
	t.Helper()
	stale := poolTraces(l.takeTrace(), modTracePoolStale)
	if len(stale) != 1 {
		t.Fatalf("pool_stale rows = %d, want 1", len(stale))
	}
	row := newModifierRow(stale[0].Kind.String(), stale[0])
	if row.Event != "pool_stale" || row.Type != "stale_pool" || row.Effect["slot"] != slot ||
		row.Effect["pool_size"] != n || row.Effect["inferred_size"] != m {
		t.Fatalf("row %+v effect %v, want pool_stale %s %d→%d", row, row.Effect, slot, n, m)
	}
	return row
}

func TestPoolStaleDetected(t *testing.T) {
	l := newTracingLearner()
	p := newPoolGen(1, modSlotCharged, 3, 4)
	poolRun(l, p, modT0, 40, modWideCells(4))
	row := staleRow(t, l, modSlotCharged, 3, 4)
	if row.Scope == nil || row.Scope.PokemonID != 959 || row.Scope.Form != 3272 || row.Scope.Strong != nil {
		t.Fatalf("scope %+v, want 959/3272 without strong", row.Scope)
	}
	if row.ID != modT0.Format("2006-01-02")+"-stale_pool-959-3272-charged" {
		t.Fatalf("id %q", row.ID)
	}
	if row.Verdict == nil || row.Verdict.Cells < modPoolOutCells || row.Observations < modPoolMinRing ||
		row.Contradictions*2 > row.Observations {
		t.Fatalf("evidence %+v obs %d contra %d", row.Verdict, row.Observations, row.Contradictions)
	}
	if !l.poolStale(959, 3272, modSlotCharged) || l.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("poolStale: want charged only")
	}
	snaps := l.stalePools()
	if len(snaps) != 1 || snaps[0].N != 3 || snaps[0].M != 4 || snaps[0].Slot != modSlotCharged ||
		snaps[0].OutCells < modPoolOutCells || snaps[0].InPool < modPoolMinRing {
		t.Fatalf("stalePools %+v", snaps)
	}
	if d := l.takeDirty(); !d.pools {
		t.Fatalf("dirty %+v, want pools", d)
	}
	ns := l.takePoolNotices()
	if len(ns) != 1 || !ns[0].Stale || ns[0].Key != (modPoolKey{959, 3272, modSlotCharged}) {
		t.Fatalf("notices %+v", ns)
	}
	if got, want := formatPoolNotice(ns[0]),
		"[DERIVE_MODIFIER] stale move pool charged 959/3272: pool 3, encounters fit 4 ("; len(got) < len(want) || got[:len(want)] != want {
		t.Fatalf("log line %q", got)
	}
}

func TestPoolStalePowerOfTwo(t *testing.T) {
	for _, c := range []struct{ n, g int32 }{{4, 5}, {3, 4}, {2, 3}, {7, 8}} {
		l := newTracingLearner()
		p := newPoolGen(uint64(c.n), modSlotQuick, c.n, c.g)
		poolRun(l, p, modT0, 80, modWideCells(5))
		staleRow(t, l, modSlotQuick, int(c.n), int(c.g))
	}
}

// An event pin of a move outside the pool: every encounter that kept its
// rolled move lands where size N puts it.
func TestPoolPinNotStale(t *testing.T) {
	l := newTracingLearner()
	p := newPoolGen(3, modSlotCharged, 3, 3)
	p.pinEvery, p.pin, p.pinIdx = 3, 999, modIdxOut
	poolRun(l, p, modT0, 200, modWideCells(10))
	if l.poolStale(959, 3272, modSlotCharged) || len(poolTraces(l.takeTrace(), modTracePoolStale)) != 0 {
		t.Fatal("an out-of-pool pin flagged the slot")
	}
}

// An event pin of an in-pool move lands at its index whatever the roll: it
// fits neither N nor any M, and N still fits most of the rest.
func TestPoolInPoolPinNotStale(t *testing.T) {
	l := newTracingLearner()
	// Some out-of-pool noise in three cells opens the evidence track.
	noise := modWideCells(3)
	for i, c := range noise {
		ev := modCheck(modT0.Add(time.Duration(i)*time.Second), c, withCharged(999))
		ev.ChargedPool, ev.ObsChargedIdx, ev.ChargedRoll = 3, modIdxOut, 12345
		l.feed(ev, modZone)
	}
	p := newPoolGen(4, modSlotCharged, 3, 3)
	p.pinEvery, p.pin, p.pinIdx = 3, 101, 0
	poolRun(l, p, modT0.Add(time.Minute), 200, modWideCells(10))
	if l.poolStale(959, 3272, modSlotCharged) || len(poolTraces(l.takeTrace(), modTracePoolStale)) != 0 {
		t.Fatal("an in-pool pin flagged the slot")
	}
}

// A confirmed pin explains its own encounters: they are left out, so the
// slot still flags. The pool's encounters are not strong, so they do not
// disturb the strong scope's pin.
func TestPoolStaleWithConfirmedPin(t *testing.T) {
	for _, c := range []struct {
		name string
		idx  int8
	}{{"out of pool", modIdxOut}, {"in pool", 1}} {
		t.Run(c.name, func(t *testing.T) {
			l := newTracingLearner()
			confirmPin(t, l, modZone, modT0, modWideCells(10)...)
			p := newPoolGen(5, modSlotCharged, 3, 4)
			p.weak, p.pinEvery, p.pin, p.pinIdx = true, 3, 494, c.idx
			poolRun(l, p, modT0.Add(time.Second), 60, modWideCells(5))
			if !l.poolStale(959, 3272, modSlotCharged) {
				t.Fatal("not stale")
			}
			staleRow(t, l, modSlotCharged, 3, 4)
			if m := strongPin(t, l); m.Status != modConfirmed {
				t.Fatalf("pin %v", m.Status)
			}
		})
	}
}

// In-pool encounters from before the first out-of-pool move are never
// evidence: a long history at size N cannot outvote the new size.
func TestPoolHistoryCannotOutvote(t *testing.T) {
	l := newTracingLearner()
	cells := modWideCells(5)
	old := newPoolGen(6, modSlotQuick, 3, 3)
	end, _ := poolRun(l, old, modT0, 100, cells)
	if l.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("stale before any out-of-pool move")
	}
	p := newPoolGen(7, modSlotQuick, 3, 4)
	opened, inPool := false, 0
	for i := range 200 {
		ev, out := p.next(end.Add(time.Duration(i+1)*5*time.Second), cells[i%len(cells)])
		l.feed(ev, modZone)
		switch {
		case out:
			opened = true
		case opened:
			inPool++
		}
		if l.poolStale(959, 3272, modSlotQuick) {
			break
		}
	}
	if !l.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("never stale")
	}
	if inPool < modPoolMinRing || inPool > 3*modPoolRing {
		t.Fatalf("stale after %d in-pool encounters since the first out-of-pool move", inPool)
	}
	staleRow(t, l, modSlotQuick, 3, 4)
}

func TestPoolFewCellsNotStale(t *testing.T) {
	l := newTracingLearner()
	p := newPoolGen(8, modSlotCharged, 3, 4)
	wide, few := modWideCells(10), modWideCells(2)
	for i := range 200 {
		ts := modT0.Add(time.Duration(i) * 5 * time.Second)
		ev, out := p.next(ts, wide[i%len(wide)])
		if out {
			ev.Cell = few[i%2]
		}
		l.feed(ev, modZone)
	}
	if l.poolStale(959, 3272, modSlotCharged) {
		t.Fatal("stale with out-of-pool moves in two cells")
	}
}

// staleQuick returns a learner whose quick pool of 959/3272 (3 moves, the
// game's 4) is stale, and the last event's time.
func staleQuick(t *testing.T) (*modifierLearner, time.Time) {
	t.Helper()
	l := newTracingLearner()
	end, _ := poolRun(l, newPoolGen(9, modSlotQuick, 3, 4), modT0, 60, modWideCells(5))
	if !l.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("not stale")
	}
	l.takeTrace()
	l.takeDirty()
	l.takePoolNotices()
	return l, end
}

func clearedRow(t *testing.T, l *modifierLearner, reason string) {
	t.Helper()
	cl := poolTraces(l.takeTrace(), modTracePoolCleared)
	if len(cl) != 1 {
		t.Fatalf("pool_cleared rows = %d, want 1", len(cl))
	}
	row := newModifierRow(cl[0].Kind.String(), cl[0])
	if row.Event != "pool_cleared" || row.Reason != reason || row.Type != "stale_pool" {
		t.Fatalf("row %+v", row)
	}
	if l.poolStale(959, 3272, modSlotQuick) || len(l.stalePools()) != 0 {
		t.Fatal("still stale")
	}
	if d := l.takeDirty(); !d.pools {
		t.Fatalf("dirty %+v, want pools", d)
	}
	ns := l.takePoolNotices()
	if len(ns) != 1 || ns[0].Stale ||
		formatPoolNotice(ns[0]) != "[DERIVE_MODIFIER] stale move pool quick 959/3272 cleared reason="+reason {
		t.Fatalf("notices %+v", ns)
	}
}

func TestPoolClearOnReload(t *testing.T) {
	l, end := staleQuick(t)
	ev := modCheck(end.Add(5*time.Second), cellA)
	ev.QuickPool, ev.ObsQuickIdx, ev.QuickRoll, ev.PoolForm = 4, 0, 1, 3272
	l.feed(ev, modZone)
	clearedRow(t, l, "reload")
}

func TestPoolClearExpired(t *testing.T) {
	l, end := staleQuick(t)
	var lastOut int64
	for _, st := range l.pools {
		lastOut = st.lastOut
	}
	if lastOut == 0 || lastOut > end.Unix() {
		t.Fatalf("lastOut %d", lastOut)
	}
	l.sweep(time.Unix(lastOut, 0).Add(modPoolExpiry - time.Minute))
	if !l.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("cleared early")
	}
	l.sweep(time.Unix(lastOut, 0).Add(modPoolExpiry + time.Minute))
	clearedRow(t, l, "expired")
}

// A track that never went stale is dropped after 2 × Unseen with no
// out-of-pool move.
func TestPoolUnflaggedTrackDropped(t *testing.T) {
	l := newTracingLearner()
	ev := modCheck(modT0, cellA, withCharged(999))
	ev.ChargedPool, ev.ObsChargedIdx = 3, modIdxOut
	l.feed(ev, modZone)
	if len(l.pools) != 1 {
		t.Fatalf("tracks %d, want 1", len(l.pools))
	}
	l.sweep(modT0.Add(2*l.p.Unseen + time.Minute))
	if len(l.pools) != 0 {
		t.Fatalf("tracks %d, want 0", len(l.pools))
	}
}

// Once stale, the slot opens no move-pin candidate and its open candidates
// end (stale_pool); a confirmed pin of the slot stays.
func TestPoolSuppressesPinCandidates(t *testing.T) {
	l := newTracingLearner()
	confirmPin(t, l, modZone, modT0, modWideCells(10)...)
	p := newPoolGen(10, modSlotCharged, 3, 4)
	p.weak = true
	cells := modWideCells(5)
	var trs []modifierTransition
	i := 0
	for ; i < 400 && !l.poolStale(959, 3272, modSlotCharged); i++ {
		ev, _ := p.next(modT0.Add(time.Duration(i+1)*5*time.Second), cells[i%len(cells)])
		trs = l.feed(ev, modZone)
	}
	if !l.poolStale(959, 3272, modSlotCharged) {
		t.Fatal("never stale")
	}
	ended := 0
	for _, tr := range trs {
		if tr.State == modEnded {
			if tr.Mod.EndReason != "stale_pool" || tr.Mod.Status != modEnded || tr.Mod.Type != modMovePin {
				t.Fatalf("ended %+v", tr.Mod)
			}
			ended++
		}
	}
	if ended == 0 {
		t.Fatal("no candidate ended with the stale pool")
	}
	for _, m := range l.active() {
		if m.Type == modMovePin && m.Effect.Slot == modSlotCharged && m.Status == modCandidate {
			t.Fatalf("candidate %s survived", apiModifierID(m))
		}
	}
	if m := strongPin(t, l); m.Status != modConfirmed {
		t.Fatalf("confirmed pin %v", m.Status)
	}
	for j := range 200 {
		ev, _ := p.next(modT0.Add(time.Duration(i+j+1)*5*time.Second), cells[j%len(cells)])
		for _, tr := range l.feed(ev, modZone) {
			if tr.State == modCandidate && tr.Mod.Type == modMovePin && tr.Mod.Effect.Slot == modSlotCharged {
				t.Fatalf("candidate %s opened on a stale slot", apiModifierID(tr.Mod))
			}
		}
	}
}

func TestPoolStaleLookupNoAllocs(t *testing.T) {
	l, _ := staleQuick(t)
	if n := testing.AllocsPerRun(100, func() {
		if !l.poolStale(959, 3272, modSlotQuick) || l.poolStale(959, 3272, modSlotCharged) {
			t.Fatal("lookup")
		}
	}); n != 0 {
		t.Fatalf("allocs %v", n)
	}
}

// A ring that Golbat's size (two or more) explains for more than half its
// entries is not stale, even when a larger size explains every entry too,
// until the out-of-pool ring is full.
func TestPoolNFitsHalfNotStale(t *testing.T) {
	st := &modPoolState{N: 2, nOut: modPoolOutCells}
	for i := range modPoolRing {
		st.push(int32(i)*1000, 0) // rolls < 2^29: index 0 at sizes 2 and 4
	}
	for i := range modPoolRing - 1 {
		st.pushOut(1<<30+int32(i)*1000, 901) // index 2 at size 4: beyond the pool
	}
	if st.fits(4) != modPoolRing || !st.beyond(4) {
		t.Fatal("setup: size 4 should explain every entry")
	}
	if m, _ := st.inferred(); m != 0 {
		t.Fatalf("inferred %d, want none", m)
	}
	st.pushOut(1<<30+99, 901)
	if m, _ := st.inferred(); m != 4 {
		t.Fatalf("inferred %d with a full out-of-pool ring, want 4", m)
	}
}

// An out-of-pool roll that a candidate size puts inside Golbat's pool
// rules that size out: the next size that also explains it is chosen.
func TestPoolOutOfPoolRollMustLandBeyond(t *testing.T) {
	st := &modPoolState{N: 3, nOut: modPoolOutCells}
	for i := range modPoolRing {
		// index 0 at sizes 4 ((4r)>>31) and 5 (r % 5), but not 3 (r % 3 = 1)
		st.push(10+15*int32(i), 0)
	}
	st.pushOut(1<<30, 901) // index 2 at size 4 (inside the pool), 4 at size 5
	if st.fits(3) != 0 || st.fits(4) != modPoolRing || st.fits(5) != modPoolRing || st.beyond(4) || !st.beyond(5) {
		t.Fatal("setup")
	}
	if m, _ := st.inferred(); m != 5 {
		t.Fatalf("inferred %d, want 5", m)
	}
}

// A 1-move pool grown to 2 (2026-12-01: 771 quick) flags: its in-pool
// entries always fit size 1, so the half rule does not apply.
func TestPoolSizeOneStale(t *testing.T) {
	l := newTracingLearner()
	poolRun(l, newPoolGen(11, modSlotQuick, 1, 2), modT0, 60, modWideCells(5))
	staleRow(t, l, modSlotQuick, 1, 2)
}

// A 1-move pool with an event pin of an out-of-pool move never flags: the
// pinned rolls are random, so no size puts sixteen of them beyond the pool,
// and the kept moves' rolls do not all fit a larger size.
func TestPoolSizeOnePinNotStale(t *testing.T) {
	for seed := range uint64(20) {
		l := newTracingLearner()
		p := newPoolGen(100+seed, modSlotQuick, 1, 1)
		p.pinEvery, p.pin, p.pinIdx = 3, 999, modIdxOut
		poolRun(l, p, modT0, 200, modWideCells(10))
		if l.poolStale(959, 3272, modSlotQuick) || len(poolTraces(l.takeTrace(), modTracePoolStale)) != 0 {
			t.Fatalf("seed %d: an out-of-pool pin flagged a 1-move pool", seed)
		}
	}
}

// A 1-move pool needs a full out-of-pool ring, whatever else holds.
func TestPoolSizeOneNeedsFullOutRing(t *testing.T) {
	st := &modPoolState{N: 1, nOut: modPoolOutCells}
	for i := range modPoolMinRing {
		st.push(int32(i)*1000, 0) // index 0 at size 2
	}
	for i := range modPoolRing - 1 {
		st.pushOut(1<<30+int32(i)*1000, 901) // index 1 at size 2: beyond the pool
	}
	if m, _ := st.inferred(); m != 0 {
		t.Fatalf("inferred %d with %d out-of-pool rolls, want none", m, st.nOutRing)
	}
	st.pushOut(1<<30+99, 901)
	if m, _ := st.inferred(); m != 2 {
		t.Fatalf("inferred %d with a full out-of-pool ring, want 2", m)
	}
}

// A pool grown from 3 to 6: every in-pool entry fits 3 (r % 6 < 3 means
// r % 3 = r % 6), so only the full out-of-pool ring can flag it.
func TestPoolThreeToSixStale(t *testing.T) {
	l := newTracingLearner()
	poolRun(l, newPoolGen(13, modSlotCharged, 3, 6), modT0, 120, modWideCells(5))
	staleRow(t, l, modSlotCharged, 3, 6)
}

// The runtime logs a stale pool and its clear at Info, and republishes at
// once for either, even without a transition.
func TestPoolRuntimeLogsAndRepublishes(t *testing.T) {
	r := newModifierRuntime(defaultModifierParams(), 64)
	tick := modT0
	r.clock = func() time.Time { tick = tick.Add(time.Nanosecond); return tick }
	withModifierRuntime(t, r)
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	p := newPoolGen(9, modSlotQuick, 3, 4)
	cells := modWideCells(5)
	var end time.Time
	for i := 0; i < 400 && !r.learner.poolStale(959, 3272, modSlotQuick); i++ {
		end = modT0.Add(time.Duration(i) * 5 * time.Second)
		ev, _ := p.next(end, cells[i%len(cells)])
		r.handle(ev)
	}
	if !r.learner.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("never stale")
	}
	logged := func(prefix string) bool {
		for _, e := range hook.AllEntries() {
			if e.Level == log.InfoLevel && len(e.Message) >= len(prefix) && e.Message[:len(prefix)] == prefix {
				return true
			}
		}
		return false
	}
	if !logged("[DERIVE_MODIFIER] stale move pool quick 959/3272: pool 3, encounters fit 4 (") {
		t.Fatal("no stale log line")
	}
	before := r.lastPublish
	ev := modCheck(end.Add(5*time.Second), cellA)
	ev.QuickPool, ev.ObsQuickIdx, ev.PoolForm = 4, 0, 3272
	r.handle(ev)
	if !logged("[DERIVE_MODIFIER] stale move pool quick 959/3272 cleared reason=reload") {
		t.Fatal("no clear log line")
	}
	if !r.lastPublish.After(before) {
		t.Fatal("the clear did not republish")
	}
}

// A stale pool is published to the derive path's index and the API list; a
// clear removes both.
func TestPoolRuntimePublishesStaleIndexAndList(t *testing.T) {
	withMasterFileData(t, MasterFileData{Initialized: true, Pokemon: map[int]MasterFilePokemon{
		959: {QuickMoves: []int{1, 2}, ChargedMoves: []int{3}, Forms: map[int]MasterFileForm{
			3272: {QuickMoves: []int{101, 102, 103}, ChargedMoves: []int{268, 300}}}},
	}})
	r := newModifierRuntime(defaultModifierParams(), 64)
	tick := modT0
	r.clock = func() time.Time { tick = tick.Add(time.Nanosecond); return tick }
	withModifierRuntime(t, r)
	p := newPoolGen(9, modSlotQuick, 3, 4)
	cells := modWideCells(5)
	var end time.Time
	for i := 0; i < 400 && !r.learner.poolStale(959, 3272, modSlotQuick); i++ {
		end = modT0.Add(time.Duration(i) * 5 * time.Second)
		ev, _ := p.next(end, cells[i%len(cells)])
		r.handle(ev)
	}
	if !r.learner.poolStale(959, 3272, modSlotQuick) {
		t.Fatal("never stale")
	}
	if !staleMovePool(959, 3272, modSlotQuick, 3) || staleMovePool(959, 3272, modSlotQuick, 4) {
		t.Fatal("stale index not published")
	}
	api := GetApiDerivationModifiers(modT0)
	if len(api.StalePools) != 1 {
		t.Fatalf("stale_pools = %+v, want one", api.StalePools)
	}
	if sp := api.StalePools[0]; sp.PokemonID != 959 || sp.Form != 3272 || sp.Slot != "quick" || sp.PoolSize != 3 ||
		sp.InferredSize != 4 || sp.Since == "" || sp.Evidence.OutOfPoolCells < modPoolOutCells || sp.Evidence.InPool < modPoolMinRing {
		t.Errorf("stale pool %+v", sp)
	}
	ev := modCheck(end.Add(5*time.Second), cellA)
	ev.QuickPool, ev.ObsQuickIdx, ev.PoolForm = 4, 0, 3272
	r.handle(ev)
	if staleMovePool(959, 3272, modSlotQuick, 3) {
		t.Error("index still stale after the clear")
	}
	if api := GetApiDerivationModifiers(modT0); api.StalePools == nil || len(api.StalePools) != 0 {
		t.Errorf("stale_pools = %#v after the clear, want empty non-nil", api.StalePools)
	}
}

// sharedPoolData installs a masterfile whose species 1 (forms 10 and 11) and
// Minior (Meteor and core forms) have no form pools of their own: each
// species' forms share its pools, identity 0.
func sharedPoolData(t *testing.T) {
	t.Helper()
	types := MasterFileForm{Types: []int{1}}
	withMasterFileData(t, MasterFileData{Initialized: true, Pokemon: map[int]MasterFilePokemon{
		1: {QuickMoves: []int{214, 215, 216}, ChargedMoves: []int{90, 91, 92},
			Forms: map[int]MasterFileForm{10: types, 11: types}},
		int(pogo.HoloPokemonId_MINIOR): {QuickMoves: []int{214, 215, 216}, ChargedMoves: []int{90, 91, 92},
			Forms: map[int]MasterFileForm{
				int(pogo.PokemonDisplayProto_MINIOR_METEOR): types,
				int(pogo.PokemonDisplayProto_MINIOR_GREEN):  types,
			}},
	}})
}

// staleUnder makes the quick pool (3 moves, the game's 4) stale from
// evidence of species/form only, resolving each event's pool identity as
// the check path does, and publishes it to the derive path.
func staleUnder(t *testing.T, species, form int32) {
	t.Helper()
	draw := encounter.Derive(1, false, false, form)
	poolForm := derivedMoves(&draw, int16(species), int16(form)).PoolForm
	l := newTracingLearner()
	p := newPoolGen(9, modSlotQuick, 3, 4)
	cells := modWideCells(5)
	for i := range 120 {
		ev, _ := p.next(modT0.Add(time.Duration(i)*5*time.Second), cells[i%len(cells)])
		ev.PokemonID, ev.Form, ev.PoolForm = species, form, poolForm
		l.feed(ev, modZone)
	}
	stale := l.stalePools()
	if len(stale) != 1 {
		t.Fatalf("stale pools %+v, want one", stale)
	}
	withStalePools(t, stale...)
}

// Stale pools are keyed on the pools' identity: forms sharing a pool share
// the flag, so evidence under one form withholds another's slot.
func TestStalePoolSharedPoolIdentity(t *testing.T) {
	withDeriveIv(t, true)
	sharedPoolData(t)
	d10, d11 := encounter.Derive(1, false, false, 10), encounter.Derive(1, false, false, 11)
	if a, b := derivedMoves(&d10, 1, 10), derivedMoves(&d11, 1, 11); a.PoolForm != 0 || b.PoolForm != 0 {
		t.Fatalf("pool identity %d/%d, want 0/0", a.PoolForm, b.PoolForm)
	}
	staleUnder(t, 1, 10)
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.SetForm(null.IntFrom(11))
	p.deriveIvIfAbsent()
	if p.Move1.Valid {
		t.Errorf("form 11 Move1 = %v, want withheld (shares form 10's stale pool)", p.Move1)
	}
	if !p.Move2.Valid {
		t.Error("form 11 Move2 not derived")
	}
}

// A Minior's evidence arrives under the Meteor form; a sighting derives
// under its core form, which shares the pool.
func TestStalePoolMiniorCoreSharesMeteorPool(t *testing.T) {
	withDeriveIv(t, true)
	sharedPoolData(t)
	staleUnder(t, int32(pogo.HoloPokemonId_MINIOR), int32(pogo.PokemonDisplayProto_MINIOR_METEOR))
	p := adjRecord(int16(pogo.HoloPokemonId_MINIOR), adjLatA, adjLonA, false)
	p.SetForm(null.IntFrom(int64(pogo.PokemonDisplayProto_MINIOR_GREEN)))
	p.SetDisplayPokemonId(null.IntFrom(int64(pogo.HoloPokemonId_MINIOR)))
	p.SetDisplayPokemonForm(null.IntFrom(int64(pogo.PokemonDisplayProto_MINIOR_METEOR)))
	p.deriveIvIfAbsent()
	if p.Move1.Valid {
		t.Errorf("core Move1 = %v, want withheld (shares the Meteor form's stale pool)", p.Move1)
	}
}

// poolEvent is a quick-slot check of strong 959/3272 against a 1-move pool
// (pool identity 3272): move at idx (modIdxOut when not in it) from roll.
func poolEvent(ts time.Time, cell s2.CellID, roll, move int32, idx int8) modifierEvent {
	ev := modCheck(ts, cell)
	ev.PoolForm, ev.QuickPool, ev.QuickRoll, ev.ObsQuick, ev.ObsQuickIdx = 3272, 1, roll, move, idx
	if idx == modIdxOut {
		ev.Agree.Quick = dimDisagree
	}
	return ev
}

// Each index past Golbat's pool is one move: out-of-pool moves of two ids
// that a candidate size puts at the same index rule that size out.
func TestPoolOutOfPoolIndexOneMove(t *testing.T) {
	for _, c := range []struct {
		name  string
		moves [2]int32
		stale bool
	}{{"one move", [2]int32{901, 901}, true}, {"two moves", [2]int32{901, 902}, false}} {
		t.Run(c.name, func(t *testing.T) {
			l := newTracingLearner()
			cells := modWideCells(4)
			ts := modT0
			for i := range modPoolRing {
				ts = ts.Add(5 * time.Second)
				// index 1 at size 2: beyond the 1-move pool
				l.feed(poolEvent(ts, cells[i%len(cells)], 1<<30+int32(i)*1000, c.moves[i%2], modIdxOut), modZone)
				ts = ts.Add(5 * time.Second)
				// index 0 at size 2
				l.feed(poolEvent(ts, cells[i%len(cells)], int32(i)*1000, 101, 0), modZone)
			}
			if got := l.poolStale(959, 3272, modSlotQuick); got != c.stale {
				t.Fatalf("stale = %v, want %v", got, c.stale)
			}
		})
	}
}

// confirmChargedPin confirms the strong scope's pin of charged move, from
// checks whose pools did not resolve.
func confirmChargedPin(t *testing.T, l *modifierLearner, move int32, end time.Time) {
	t.Helper()
	cells := modWideCells(10)
	var trs []modifierTransition
	for i := range 10 {
		ts := end.Add(time.Duration(i-9) * time.Second)
		trs = append(trs, l.feed(modCheck(ts, cells[i], withCharged(move)), modZone)...)
	}
	if len(trs) != 2 || trs[1].State != modConfirmed {
		t.Fatalf("transitions %v, want candidate then confirmed", states(trs))
	}
}

// A pool grown from 1 to 2 whose appended move confirmed as a pin early:
// the pinned encounters go to the pinned ring, whose full ring of rolls all
// beyond the pool under size 2 flags the slot and ends the false pin.
func TestPoolFalsePinFromGrowth(t *testing.T) {
	l := newTracingLearner()
	confirmChargedPin(t, l, 901, modT0)
	p := newPoolGen(21, modSlotCharged, 1, 2)
	p.weak = true
	cells := modWideCells(5)
	var ended []*derivationModifier
	for i := 0; i < 400 && !l.poolStale(959, 3272, modSlotCharged); i++ {
		ev, _ := p.next(modT0.Add(time.Duration(i+1)*5*time.Second), cells[i%len(cells)])
		for _, tr := range l.feed(ev, modZone) {
			if tr.State == modEnded && tr.Mod.Status == modEnded && tr.Mod.Scope.Strong && tr.Mod.Effect.Move == 901 {
				ended = append(ended, tr.Mod)
			}
		}
	}
	if !l.poolStale(959, 3272, modSlotCharged) {
		t.Fatal("never stale")
	}
	staleRow(t, l, modSlotCharged, 1, 2)
	if len(ended) != 1 || ended[0].EndReason != "stale_pool" {
		t.Fatalf("strong pin of 901 ended %+v, want once with reason stale_pool", ended)
	}
	for _, m := range l.active() {
		if m.Type == modMovePin && m.Effect.Move == 901 && m.Status == modConfirmed {
			t.Fatalf("pin %s still confirmed", apiModifierID(m))
		}
	}
}

// A real out-of-pool pin on a third of the encounters, the game's pool
// unchanged: its rolls are unrelated to any size, so the pinned ring never
// flags the slot.
func TestPoolRealPinNotStaleViaPinnedRing(t *testing.T) {
	for _, n := range []int32{1, 3} {
		for seed := range uint64(20) {
			l := newTracingLearner()
			confirmChargedPin(t, l, 494, modT0)
			p := newPoolGen(200+seed, modSlotCharged, n, n)
			p.weak, p.pinEvery, p.pin, p.pinIdx = true, 3, 494, modIdxOut
			poolRun(l, p, modT0.Add(time.Second), 300, modWideCells(10))
			if l.poolStale(959, 3272, modSlotCharged) || len(poolTraces(l.takeTrace(), modTracePoolStale)) != 0 {
				t.Fatalf("n=%d seed %d: a real pin flagged the slot", n, seed)
			}
			if m := strongPin(t, l); m.Status != modConfirmed {
				t.Fatalf("n=%d seed %d: pin %v", n, seed, m.Status)
			}
		}
	}
}

// The API lists a stale pool only while the masterfile's pool still has the
// stale size: a reload that changed it drops the entry at once, as the
// derive path stops withholding at once.
func TestStalePoolListDropsReloaded(t *testing.T) {
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotQuick, N: 3, M: 4},
		modPoolSnapshot{PokemonID: 1, Slot: modSlotCharged, N: 3, M: 4})
	stalePoolData(t, 3, 4)
	got := GetApiDerivationModifiers(modT0).StalePools
	if len(got) != 1 || got[0].Slot != modSlotQuick {
		t.Fatalf("stale_pools %+v, want the quick pool only (charged reloaded to 4)", got)
	}
	stalePoolData(t, 4, 4)
	if got := GetApiDerivationModifiers(modT0).StalePools; got == nil || len(got) != 0 {
		t.Fatalf("stale_pools %#v after both reloaded, want empty", got)
	}
}

// A slot flagged by the ordinary path while a pin of its appended move is
// confirmed: once 16 pinned rolls all land past the pool under the inferred
// size, one move per index, the pin ends (stale_pool). A real out-of-pool
// pin on a stale slot is never ended.
func TestPoolFalsePinEndedAfterStale(t *testing.T) {
	l := newTracingLearner()
	confirmChargedPin(t, l, 901, modT0)
	p := newPoolGen(31, modSlotCharged, 3, 4)
	p.weak = true
	cells := modWideCells(5)
	pinnedAtFlag := -1
	var ended []*derivationModifier
	for i := 0; i < 400 && len(ended) == 0; i++ {
		ev, _ := p.next(modT0.Add(time.Duration(i+1)*5*time.Second), cells[i%len(cells)])
		for _, tr := range l.feed(ev, modZone) {
			if tr.State == modEnded && tr.Mod.Scope.Strong && tr.Mod.Effect.Move == 901 {
				ended = append(ended, tr.Mod)
			}
		}
		if st := l.pools[modPoolKey{959, 3272, modSlotCharged}]; pinnedAtFlag < 0 && st != nil && st.stale {
			pinnedAtFlag = st.nPinRing
		}
	}
	if pinnedAtFlag < 0 || pinnedAtFlag >= modPoolRing {
		t.Fatalf("pinned rolls when flagged = %d, want the ordinary path first (< %d)", pinnedAtFlag, modPoolRing)
	}
	staleRow(t, l, modSlotCharged, 3, 4)
	if len(ended) != 1 || ended[0].EndReason != "stale_pool" {
		t.Fatalf("pin ended %+v, want once with reason stale_pool", ended)
	}
	if st := l.pools[modPoolKey{959, 3272, modSlotCharged}]; st.nPinRing != modPoolRing {
		t.Fatalf("pin ended with %d pinned rolls, want %d", st.nPinRing, modPoolRing)
	}

	for _, c := range []struct{ n, g int32 }{{1, 3}, {1, 5}, {2, 6}, {3, 4}} {
		for seed := range uint64(20) {
			l := newTracingLearner()
			confirmChargedPin(t, l, 494, modT0)
			p := newPoolGen(300+seed, modSlotCharged, c.n, c.g)
			p.weak, p.pinEvery, p.pin, p.pinIdx = true, 3, 494, modIdxOut
			poolRun(l, p, modT0.Add(time.Second), 300, modWideCells(10))
			if !l.poolStale(959, 3272, modSlotCharged) {
				t.Fatalf("%d→%d seed %d: not stale", c.n, c.g, seed)
			}
			if !slices.ContainsFunc(l.active(), func(m *derivationModifier) bool {
				return m.Type == modMovePin && m.Effect.Move == 494 && m.Scope.Strong && m.Status == modConfirmed
			}) {
				t.Fatalf("%d→%d seed %d: the real pin was ended", c.n, c.g, seed)
			}
		}
	}
}
