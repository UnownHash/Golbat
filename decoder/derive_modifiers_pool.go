package decoder

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang/geo/s2"

	"golbat/derive/encounter"
)

// The learner's stale move pool detector (design 2026-11-17 §13). A game
// update that appends moves to a species' pool before the masterfile has
// them makes every derived move of that slot unreliable: the slot's index is
// nextInt(size) of one roll, and the size grew. Per species, pool identity
// (the form whose masterfile entry supplied the pool, else 0: forms sharing
// a pool share the track) and slot (never zone or strong: a masterfile is
// global), an evidence track opens at the first observed move outside
// Golbat's pool. It keeps the distinct cells of out-of-pool moves and a ring
// of the in-pool encounters seen since, as (roll, index in Golbat's pool),
// and a ring of the out-of-pool encounters' (roll, move). The slot is stale
// when the out-of-pool moves are spread, the ring is full enough, some
// larger size M explains every in-pool entry and puts every out-of-pool
// roll at an index Golbat's pool lacks (>= N), one move per such index, and
// either Golbat's size (two or more) explains at most half of the in-pool
// entries, or the out-of-pool ring is full. A 1-move pool's in-pool entries
// always fit it, as do all of a pool grown from N to 2N (neither a power of
// two), so those need the full out-of-pool ring.
//
// An out-of-pool move that a confirmed pin of the slot sets goes to a third
// ring, the pinned ring (its cells still count): the pin explains it. If
// the pin is false — an appended move confirmed as a pin early in a growth —
// its rolls follow the grown size, so a full pinned ring whose rolls (with
// the out-of-pool ring's) all land past the pool under the smallest M that
// explains the in-pool entries flags the slot too and ends the pin. A real
// pin's rolls are unrelated to M. A slot flagged by the ordinary path ends
// such a pin by the same rule once its pinned ring fills. Only encounters
// whose IVs agree are
// evidence: their walk, so their move rolls, are the game's. A stale flag
// is never withdrawn by later evidence: it clears on a reload or expiry.

const (
	// modPoolOutCells is the distinct cells with an out-of-pool move a stale
	// pool needs (and the most a track keeps).
	modPoolOutCells = 3
	// modPoolRing is the in-pool encounters a track keeps (and the
	// out-of-pool and pinned ones); modPoolMinRing the fewest in-pool
	// entries a stale verdict needs.
	modPoolRing    = 16
	modPoolMinRing = 8
	// modPoolMaxGrowth is the most moves an update is assumed to append: the
	// candidate sizes are N+1..N+modPoolMaxGrowth.
	modPoolMaxGrowth = 4
	// modPoolExpiry clears a stale pool with no out-of-pool move for this long.
	modPoolExpiry = 48 * time.Hour
)

// modPoolKey is one species, pool identity (Form: the form whose
// masterfile entry supplied the pools, else 0; see movePoolsFor) and move
// slot (modSlotQuick | modSlotCharged).
type modPoolKey struct {
	PokemonID, Form int32
	Slot            string
}

// modPoolEntry is one in-pool encounter: its roll and its observed move's
// index in Golbat's pool.
type modPoolEntry struct {
	roll int32
	idx  int8
}

// modPoolState is one slot's evidence track. N is Golbat's pool size when
// it opened; M the inferred size once stale. since is when it turned stale,
// lastOut the latest out-of-pool move.
type modPoolState struct {
	key            modPoolKey
	N, M           uint8
	stale          bool
	since, lastOut int64
	outCells       [modPoolOutCells]s2.CellID
	nOut           int
	ring           [modPoolRing]modPoolEntry
	nRing, head    int
	// outRing holds the latest out-of-pool encounters; pinRing the latest
	// whose out-of-pool move is a confirmed pin's.
	outRing           [modPoolRing]modPoolOut
	nOutRing, outHead int
	pinRing           [modPoolRing]modPoolOut
	nPinRing, pinHead int
}

// modPoolOut is one out-of-pool encounter: its roll and observed move.
type modPoolOut struct {
	roll, move int32
}

// modPoolSnapshot is a stale pool as the runtime publishes it (Form is the
// pool identity, as in modPoolKey).
type modPoolSnapshot struct {
	PokemonID, Form int32
	Slot            string
	N, M            uint8
	Since           int64
	// InPool is the ring entries, OutCells the distinct out-of-pool cells.
	InPool, OutCells int
}

// modPoolNotice is a stale pool flagged (Stale) or cleared (Reason), for the
// runtime's log line.
type modPoolNotice struct {
	Key           modPoolKey
	N, M          uint8
	Stale         bool
	Reason        string // "reload" | "expired" on a clear
	InPool, Cells int
}

// fits counts the ring entries size puts at their index.
func (st *modPoolState) fits(size int32) int {
	n := 0
	for _, e := range st.ring[:st.nRing] {
		if encounter.IndexFor(e.roll, size) == int32(e.idx) {
			n++
		}
	}
	return n
}

// beyond reports whether size puts every out-of-pool roll at an index
// Golbat's pool lacks (>= N), each such index holding one move.
func (st *modPoolState) beyond(size int32) bool {
	var at [modPoolMaxGrowth]int32
	return st.landBeyond(st.outRing[:st.nOutRing], size, &at)
}

// landBeyond reports whether size puts every entry's roll at an index >= N
// with one move per index across calls sharing at (move per index past N;
// 0 = none yet): two moves at one index rule size out.
func (st *modPoolState) landBeyond(entries []modPoolOut, size int32, at *[modPoolMaxGrowth]int32) bool {
	for _, e := range entries {
		i := encounter.IndexFor(e.roll, size) - int32(st.N)
		if i < 0 || i >= modPoolMaxGrowth {
			return false
		}
		switch at[i] {
		case 0:
			at[i] = e.move
		case e.move:
		default:
			return false
		}
	}
	return true
}

// inferred is the smallest size in N+1..N+modPoolMaxGrowth that explains
// every in-pool ring entry and puts every out-of-pool roll beyond Golbat's
// pool, with enough spread out-of-pool evidence, when either N (two or more)
// explains at most half of the in-pool entries or the out-of-pool ring is
// full; 0 when none. Failing that, with the pinned ring full, the smallest
// that also puts every pinned roll beyond the pool (viaPin): a confirmed pin
// of an appended move, whose rolls a real pin's never follow.
func (st *modPoolState) inferred() (m uint8, viaPin bool) {
	if st.nOut < modPoolOutCells || st.nRing < modPoolMinRing {
		return 0, false
	}
	if st.nOutRing == modPoolRing || (st.N >= 2 && st.fits(int32(st.N))*2 <= st.nRing) {
		for m := int32(st.N) + 1; m <= int32(st.N)+modPoolMaxGrowth; m++ {
			if st.fits(m) == st.nRing && st.beyond(m) {
				return uint8(m), false
			}
		}
	}
	if st.nPinRing == modPoolRing {
		for m := int32(st.N) + 1; m <= int32(st.N)+modPoolMaxGrowth; m++ {
			var at [modPoolMaxGrowth]int32
			if st.fits(m) == st.nRing && st.landBeyond(st.outRing[:st.nOutRing], m, &at) &&
				st.landBeyond(st.pinRing[:st.nPinRing], m, &at) {
				return uint8(m), true
			}
		}
	}
	return 0, false
}

func (st *modPoolState) push(roll int32, idx int8) {
	st.ring[st.head] = modPoolEntry{roll, idx}
	st.head = (st.head + 1) % modPoolRing
	st.nRing = min(st.nRing+1, modPoolRing)
}

func (st *modPoolState) pushPinned(roll, move int32) {
	st.pinRing[st.pinHead] = modPoolOut{roll, move}
	st.pinHead = (st.pinHead + 1) % modPoolRing
	st.nPinRing = min(st.nPinRing+1, modPoolRing)
}

// pinnedHas reports whether move is in the pinned ring.
func (st *modPoolState) pinnedHas(move int32) bool {
	for _, e := range st.pinRing[:st.nPinRing] {
		if e.move == move {
			return true
		}
	}
	return false
}

func (st *modPoolState) pushOut(roll, move int32) {
	st.outRing[st.outHead] = modPoolOut{roll, move}
	st.outHead = (st.outHead + 1) % modPoolRing
	st.nOutRing = min(st.nOutRing+1, modPoolRing)
}

func (st *modPoolState) addCell(cell s2.CellID) {
	if cell == 0 || st.nOut == modPoolOutCells || slices.Contains(st.outCells[:st.nOut], cell) {
		return
	}
	st.outCells[st.nOut] = cell
	st.nOut++
}

// poolFeed updates the quick and charged tracks of ev's species and form.
// It returns out with the candidates a newly stale slot ends.
func (l *modifierLearner) poolFeed(ev modifierEvent, now time.Time, out []modifierTransition) []modifierTransition {
	out = l.poolSlot(ev, modSlotQuick, ev.QuickPool, ev.ObsQuickIdx, ev.QuickRoll, ev.ObsQuick, now, out)
	return l.poolSlot(ev, modSlotCharged, ev.ChargedPool, ev.ObsChargedIdx, ev.ChargedRoll, ev.ObsCharged, now, out)
}

func (l *modifierLearner) poolSlot(ev modifierEvent, slot string, size uint8, idx int8, roll, move int32,
	now time.Time, out []modifierTransition) []modifierTransition {
	if size == 0 { // unresolved: the index means nothing
		return out
	}
	key := modPoolKey{ev.PokemonID, int32(ev.PoolForm), slot}
	st := l.pools[key]
	if st != nil && st.N != size {
		// The masterfile changed: the track's evidence is against the old pool.
		if st.stale {
			l.poolClear(st, ev.Unix, "reload")
		}
		delete(l.pools, key)
		st = nil
	}
	if idx == modIdxNone || ev.Agree.IVs != dimAgree {
		return out
	}
	// A confirmed pin's encounters are no evidence about the pool's size
	// (the pin explains them) unless the pin is false: kept apart, in the
	// pinned ring when the pinned move is out of the pool.
	pinned := l.pinnedMove(key, ev.Form, move)
	if pinned && idx != modIdxOut {
		return out
	}
	if idx == modIdxOut {
		if st == nil {
			if l.pools == nil {
				l.pools = make(map[modPoolKey]*modPoolState)
			}
			st = &modPoolState{key: key, N: size}
			l.pools[key] = st
		}
		st.addCell(ev.Cell)
		if pinned {
			st.pushPinned(roll, move)
		} else {
			st.pushOut(roll, move)
		}
		st.lastOut = max(st.lastOut, ev.Unix)
	} else {
		if st == nil {
			return out
		}
		st.push(roll, idx)
	}
	if st.stale {
		if pinned {
			out = l.endGrowthPins(st, key, ev.Form, now, out)
		}
		return out
	}
	m, viaPin := st.inferred()
	if m == 0 {
		return out
	}
	st.stale, st.M, st.since = true, m, ev.Unix
	l.nStale++
	l.dirty.changed, l.dirty.pools = true, true
	l.poolNotices = append(l.poolNotices, st.notice(""))
	if l.tracing {
		l.emitPool(modTracePoolStale, st, ev.Unix, "")
	}
	// The slot's candidates can never confirm. A confirmed pin stays, unless
	// the pinned ring flagged the slot: then the pins of its moves are the
	// grown pool's moves, and end.
	for i := len(l.activeTracks) - 1; i >= 0; i-- {
		t := l.activeTracks[i]
		mod := t.mod
		if mod.Type != modMovePin || mod.Effect.Slot != slot || !t.samePool(key, ev.Form) {
			continue
		}
		if mod.Status == modCandidate || (viaPin && mod.Status == modConfirmed && st.pinnedHas(mod.Effect.Move)) {
			out = append(out, l.end(t, now, "stale_pool"))
		}
	}
	if !viaPin {
		out = l.endGrowthPins(st, key, ev.Form, now, out)
	}
	return out
}

// endGrowthPins ends the confirmed pins of stale slot st whose moves the
// growth explains: with the pinned ring full, every pinned roll lands past
// the pool under the inferred size, and the pinned and out-of-pool rings
// share one move per index (the pinned-ring rule). A real pin's move then
// collides with the appended move the out-of-pool ring shows at the same
// index; a false pin's move is that appended move. A slot flagged by the
// ordinary path is checked when it turns stale and on each pinned
// encounter after.
func (l *modifierLearner) endGrowthPins(st *modPoolState, key modPoolKey, form int32, now time.Time,
	out []modifierTransition) []modifierTransition {
	if st.nPinRing < modPoolRing {
		return out
	}
	var at [modPoolMaxGrowth]int32
	if !st.landBeyond(st.outRing[:st.nOutRing], int32(st.M), &at) ||
		!st.landBeyond(st.pinRing[:st.nPinRing], int32(st.M), &at) {
		return out
	}
	for i := len(l.activeTracks) - 1; i >= 0; i-- {
		t := l.activeTracks[i]
		if mod := t.mod; mod.Type == modMovePin && mod.Status == modConfirmed && mod.Effect.Slot == key.Slot &&
			t.samePool(key, form) && st.pinnedHas(mod.Effect.Move) {
			out = append(out, l.end(t, now, "stale_pool"))
		}
	}
	return out
}

// pinnedMove reports whether move is the move of a confirmed move pin of
// key's species, pools and slot (any zone, strong or not, paused or not),
// for an event of form: the pin explains the encounter.
func (l *modifierLearner) pinnedMove(key modPoolKey, form, move int32) bool {
	for _, t := range l.activeTracks {
		if m := t.mod; m.Type == modMovePin && m.Status == modConfirmed && m.Effect.Move == move &&
			m.Effect.Slot == key.Slot && t.samePool(key, form) {
			return true
		}
	}
	return false
}

// samePool reports whether t's scope draws from key's pools, for an event
// of form: the same species, and the same form or, once a resolved check
// of the scope has shown it, the same pool identity (forms sharing a pool,
// such as Minior's Meteor and core forms, share pins and stale pools).
func (t *modTrack) samePool(key modPoolKey, form int32) bool {
	s := t.key.Scope
	return s.PokemonID == key.PokemonID && !s.AllStrong &&
		(s.Form == form || (t.poolKnown && int32(t.poolForm) == key.Form))
}

// poolClear clears stale pool st at unix (the caller drops the track).
func (l *modifierLearner) poolClear(st *modPoolState, unix int64, reason string) {
	st.stale = false
	l.nStale--
	l.dirty.changed, l.dirty.pools = true, true
	l.poolNotices = append(l.poolNotices, st.notice(reason))
	if l.tracing {
		l.emitPool(modTracePoolCleared, st, unix, reason)
	}
}

func (st *modPoolState) notice(reason string) modPoolNotice {
	return modPoolNotice{Key: st.key, N: st.N, M: st.M, Stale: reason == "", Reason: reason,
		InPool: st.nRing, Cells: st.nOut}
}

// poolPrune clears the stale pools with no out-of-pool move for
// modPoolExpiry and drops the other tracks with none for 2 × Unseen. Expired
// pools clear in key order, so the log and trace are deterministic.
func (l *modifierLearner) poolPrune(now time.Time) {
	unix := now.Unix()
	var expired []*modPoolState
	for key, st := range l.pools {
		switch {
		case st.stale:
			if unix-st.lastOut > int64(modPoolExpiry/time.Second) {
				expired = append(expired, st)
			}
		case unix-st.lastOut > int64(2*l.p.Unseen/time.Second):
			delete(l.pools, key)
		}
	}
	slices.SortFunc(expired, func(a, b *modPoolState) int { return comparePoolKeys(a.key, b.key) })
	for _, st := range expired {
		l.poolClear(st, unix, "expired")
		delete(l.pools, st.key)
	}
}

func comparePoolKeys(a, b modPoolKey) int {
	return cmp.Or(cmp.Compare(a.PokemonID, b.PokemonID), cmp.Compare(a.Form, b.Form), strings.Compare(a.Slot, b.Slot))
}

// poolStale reports whether the species, pool identity (movePoolsFor) and
// slot's pool is stale. Allocation-free.
func (l *modifierLearner) poolStale(pokemonID, poolForm int32, slot string) bool {
	if l.nStale == 0 {
		return false
	}
	st := l.pools[modPoolKey{pokemonID, poolForm, slot}]
	return st != nil && st.stale
}

// stalePools lists the stale pools in key order.
func (l *modifierLearner) stalePools() []modPoolSnapshot {
	if l.nStale == 0 {
		return nil
	}
	out := make([]modPoolSnapshot, 0, l.nStale)
	for _, st := range l.pools {
		if st.stale {
			out = append(out, modPoolSnapshot{PokemonID: st.key.PokemonID, Form: st.key.Form, Slot: st.key.Slot,
				N: st.N, M: st.M, Since: st.since, InPool: st.nRing, OutCells: st.nOut})
		}
	}
	slices.SortFunc(out, func(a, b modPoolSnapshot) int {
		return comparePoolKeys(modPoolKey{a.PokemonID, a.Form, a.Slot}, modPoolKey{b.PokemonID, b.Form, b.Slot})
	})
	return out
}

// takePoolNotices returns the pools flagged or cleared since the last call
// and resets the list. The slice is reused: consume it before the next feed
// or sweep.
func (l *modifierLearner) takePoolNotices() []modPoolNotice {
	out := l.poolNotices
	l.poolNotices = l.poolNotices[:0]
	return out
}

// formatPoolNotice is the [DERIVE_MODIFIER] log line for n.
func formatPoolNotice(n modPoolNotice) string {
	if n.Stale {
		return fmt.Sprintf("[DERIVE_MODIFIER] stale move pool %s %d/%d: pool %d, encounters fit %d "+
			"(%d in pool, %d cells out of pool)", n.Key.Slot, n.Key.PokemonID, n.Key.Form, n.N, n.M, n.InPool, n.Cells)
	}
	return fmt.Sprintf("[DERIVE_MODIFIER] stale move pool %s %d/%d cleared reason=%s",
		n.Key.Slot, n.Key.PokemonID, n.Key.Form, n.Reason)
}

// emitPool appends a pool trace row with a copy of st; callers test
// l.tracing first.
func (l *modifierLearner) emitPool(k modTraceKind, st *modPoolState, unix int64, reason string) {
	c := *st
	l.trace = append(l.trace, modTrace{Kind: k, Unix: unix, Lost: reason, Pool: &c})
}

// newPoolRow builds the events log row of a pool trace.
func newPoolRow(event string, tr modTrace) *deriveEventsModifierRow {
	st := tr.Pool
	return &deriveEventsModifierRow{
		Kind: "modifier", Ts: tr.Unix, Event: event,
		ID: fmt.Sprintf("%s-stale_pool-%d-%d-%s", time.Unix(st.since, 0).UTC().Format("2006-01-02"),
			st.key.PokemonID, st.key.Form, st.key.Slot),
		Type:   "stale_pool",
		Scope:  &deriveEventsModScope{PokemonID: st.key.PokemonID, Form: st.key.Form},
		Effect: map[string]any{"slot": st.key.Slot, "pool_size": int(st.N), "inferred_size": int(st.M)},
		Reason: tr.Lost,
		Verdict: &deriveEventsVerdict{Fresh: st.nRing, Match: st.fits(int32(st.M)), Cells: st.nOut,
			SpanKm: modTraceSpanKm(st.outCells[:st.nOut])},
		Observations:   st.nRing,
		Contradictions: st.fits(int32(st.N)),
	}
}
