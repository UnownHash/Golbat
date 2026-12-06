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
// nextInt(size) of one roll, and the size grew. Per species, form and slot
// (never zone or strong: a masterfile is global), an evidence track opens at
// the first observed move outside Golbat's pool. It keeps the distinct cells
// of out-of-pool moves and a ring of the in-pool encounters seen since, as
// (roll, index in Golbat's pool), and a ring of the out-of-pool encounters'
// rolls. The slot is stale when the out-of-pool moves are spread, the ring
// is full enough, some larger size M explains every in-pool entry and puts
// every out-of-pool roll at an index Golbat's pool lacks (>= N), and either
// Golbat's size (two or more) explains at most half of the in-pool entries,
// or the out-of-pool ring is full. A 1-move pool's in-pool entries always
// fit it, as do all of a pool grown from N to 2N (neither a power of two),
// so those need the full out-of-pool ring. Only encounters
// whose IVs agree are evidence: their walk, so their move rolls, are the
// game's.

const (
	// modPoolOutCells is the distinct cells with an out-of-pool move a stale
	// pool needs (and the most a track keeps).
	modPoolOutCells = 3
	// modPoolRing is the in-pool encounters a track keeps (and the
	// out-of-pool rolls); modPoolMinRing the fewest in-pool entries a stale
	// verdict needs.
	modPoolRing    = 16
	modPoolMinRing = 8
	// modPoolMaxGrowth is the most moves an update is assumed to append: the
	// candidate sizes are N+1..N+modPoolMaxGrowth.
	modPoolMaxGrowth = 4
	// modPoolExpiry clears a stale pool with no out-of-pool move for this long.
	modPoolExpiry = 48 * time.Hour
)

// modPoolKey is one species, form and move slot (modSlotQuick |
// modSlotCharged).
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
	// outRing holds the rolls of the latest out-of-pool encounters.
	outRing           [modPoolRing]int32
	nOutRing, outHead int
}

// modPoolSnapshot is a stale pool as the runtime publishes it.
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
// Golbat's pool lacks (>= N).
func (st *modPoolState) beyond(size int32) bool {
	for _, roll := range st.outRing[:st.nOutRing] {
		if encounter.IndexFor(roll, size) < int32(st.N) {
			return false
		}
	}
	return true
}

// inferred is the smallest size in N+1..N+modPoolMaxGrowth that explains
// every in-pool ring entry and puts every out-of-pool roll beyond Golbat's
// pool, with enough spread out-of-pool evidence, when either N (two or more)
// explains at most half of the in-pool entries or the out-of-pool ring is
// full; 0 when none.
func (st *modPoolState) inferred() uint8 {
	if st.nOut < modPoolOutCells || st.nRing < modPoolMinRing {
		return 0
	}
	if st.nOutRing < modPoolRing && (st.N < 2 || st.fits(int32(st.N))*2 > st.nRing) {
		return 0
	}
	for m := int32(st.N) + 1; m <= int32(st.N)+modPoolMaxGrowth; m++ {
		if st.fits(m) == st.nRing && st.beyond(m) {
			return uint8(m)
		}
	}
	return 0
}

func (st *modPoolState) push(roll int32, idx int8) {
	st.ring[st.head] = modPoolEntry{roll, idx}
	st.head = (st.head + 1) % modPoolRing
	st.nRing = min(st.nRing+1, modPoolRing)
}

func (st *modPoolState) pushOut(roll int32) {
	st.outRing[st.outHead] = roll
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
	key := modPoolKey{ev.PokemonID, ev.Form, slot}
	st := l.pools[key]
	if st != nil && st.N != size {
		// The masterfile changed: the track's evidence is against the old pool.
		if st.stale {
			l.poolClear(st, ev.Unix, "reload")
		}
		delete(l.pools, key)
		st = nil
	}
	if idx == modIdxNone || ev.Agree.IVs != dimAgree || l.pinnedMove(key, move) {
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
		st.pushOut(roll)
		st.lastOut = max(st.lastOut, ev.Unix)
	} else {
		if st == nil {
			return out
		}
		st.push(roll, idx)
	}
	if st.stale {
		return out
	}
	m := st.inferred()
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
	// The slot's candidates can never confirm; a confirmed pin stays.
	for i := len(l.activeTracks) - 1; i >= 0; i-- {
		t := l.activeTracks[i]
		if mod := t.mod; mod.Status == modCandidate && mod.Type == modMovePin && mod.Effect.Slot == slot &&
			mod.Scope.PokemonID == key.PokemonID && mod.Scope.Form == key.Form && !mod.Scope.AllStrong {
			out = append(out, l.end(t, now, "stale_pool"))
		}
	}
	return out
}

// pinnedMove reports whether move is the move of a confirmed move pin of
// key's species, form and slot (any zone, strong or not, paused or not): the
// pin explains the encounter, which is no evidence about the pool.
func (l *modifierLearner) pinnedMove(key modPoolKey, move int32) bool {
	for _, t := range l.activeTracks {
		if m := t.mod; m.Type == modMovePin && m.Status == modConfirmed && m.Effect.Move == move &&
			m.Effect.Slot == key.Slot && m.Scope.PokemonID == key.PokemonID && m.Scope.Form == key.Form &&
			!m.Scope.AllStrong {
			return true
		}
	}
	return false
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

// poolStale reports whether the species, form and slot's pool is stale.
// Allocation-free.
func (l *modifierLearner) poolStale(pokemonID, form int32, slot string) bool {
	if l.nStale == 0 {
		return false
	}
	st := l.pools[modPoolKey{pokemonID, form, slot}]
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
