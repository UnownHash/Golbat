package decoder

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/geo/s2"
	log "github.com/sirupsen/logrus"

	"golbat/config"
	"golbat/tz"
	"golbat/util"
)

// The derivation modifier learner's runtime (design §6–7): one goroutine
// owns the modifierLearner, fed by a channel from the encounter check and,
// while a scope has an active modifier, its first sightings. It logs every
// transition (a candidate's coming and its unconfirmed end at Debug, the
// rest at Info) and republishes derivationModifierIndex and the API snapshot
// after a transition or a shrink of a confirmed modifier's coverage
// (zone-wide lost, a cell excluded, paused, a size interval moved) at once,
// and after growth (zone-wide gained, a cell readmitted, a pause lifted) or
// an evidence-only change at most once per deriveModifiersEvidenceInterval. A publish re-clones only the modifiers
// changed since the last one. A move pool turning stale or clearing
// (derive_modifiers_pool.go) is logged at Info and republishes at once.
// State is in memory only.

// deriveModifiersQueueSize is the learner's channel capacity: 16384
// pointer-free events, ~1 MB, never scanned by the GC.
const deriveModifiersQueueSize = 16384

// deriveModifiersSweepInterval is how often the worker ends unseen
// modifiers and prunes idle tracks when no event arrives.
const deriveModifiersSweepInterval = time.Minute

// deriveModifiersEvidenceInterval is the least time between two
// republishes for growth and evidence-only changes, which can come with
// every event.
const deriveModifiersEvidenceInterval = time.Second

// modifierRuntime is the learner goroutine's state. Everything but the
// channel and the submit guard is owned by run (or a test calling handle).
type modifierRuntime struct {
	learner *modifierLearner
	// sweepInterval is run's sweep period (deriveModifiersSweepInterval;
	// tests shorten it before start).
	sweepInterval time.Duration
	// clock times evidence-only republishes (time.Now; tests replace it).
	clock func() time.Time
	// evidencePending: a growth or evidence-only change is not yet
	// published; lastPublish is when the index and snapshot were last
	// rebuilt.
	evidencePending bool
	lastPublish     time.Time
	// published maps each active modifier (the learner's own) to its last
	// published copy and that copy's version: an unchanged modifier's copy
	// is reused. clones counts the copies made (tests).
	published map[*derivationModifier]publishedModifier
	clones    int

	events chan modifierEvent
	// writer receives the learner trace (nil: tracing off). drops counts
	// the events submit dropped; lastDrops is the count a dropped row last
	// reported, lastBucket the writer bucket of the last sweep.
	writer     *deriveEventsWriter
	drops      atomic.Int64
	lastDrops  int64
	lastBucket time.Time
	// submitMu orders submit against shutdown, as in deriveEventsWriter.
	submitMu sync.RWMutex
	closed   bool
	done     chan struct{} // closed when run returns; nil if never started

	// zoneOf maps a level-14 cell to its index in zoneNames; zoneNames[0]
	// is "" (unknown). zoneIndex is the reverse, so cells share one name.
	// Cleared before an insert would take it past deriveZoneCacheMax. Each
	// cell added is counted for its zone in the learner (cellSeen), which
	// scales the excluded-cell cap by the cells seen in the zone.
	zoneOf    map[s2.CellID]uint16
	zoneNames []string
	zoneIndex map[string]uint16
}

func newModifierRuntime(p modifierParams, queueSize int) *modifierRuntime {
	return &modifierRuntime{
		learner:       newModifierLearner(p),
		sweepInterval: deriveModifiersSweepInterval,
		clock:         time.Now,
		events:        make(chan modifierEvent, queueSize),
		zoneOf:        make(map[s2.CellID]uint16),
		zoneNames:     []string{""},
		zoneIndex:     map[string]uint16{"": 0},
	}
}

// publishedModifier is a published, immutable copy of a modifier as of
// version.
type publishedModifier struct {
	version uint64
	mod     *derivationModifier
}

// derivationModifierLearnerOn reports whether the learner runs. It is set
// once by InitDerivationModifiers at startup, before any encounter is
// decoded, and read by the submit sites.
var derivationModifierLearnerOn bool

// derivationModifierRuntime is the running learner; nil when off. Set
// alongside derivationModifierLearnerOn.
var derivationModifierRuntime *modifierRuntime

// modifierSnapshot is what the API lists: copies of the active (candidate
// and confirmed) modifiers and the all-strong summaries derived from them.
type modifierSnapshot struct {
	active, summaries []*derivationModifier
}

// derivationModifierSnapshot is refreshed with the index; nil = none.
var derivationModifierSnapshot atomic.Pointer[modifierSnapshot]

// derivationStalePools is the stale pool list for the API; nil = none.
// Immutable once stored.
var derivationStalePools atomic.Pointer[[]modPoolSnapshot]

var deriveModifierDrops util.DropReporter

// activeDerivationModifiers returns the active modifiers as of the last
// transition. The modifiers are shared and must not be modified.
func activeDerivationModifiers() []*derivationModifier {
	if p := derivationModifierSnapshot.Load(); p != nil {
		return p.active
	}
	return nil
}

// storeModifierSnapshot publishes the API snapshot of active (published
// copies) with its all-strong summaries.
func storeModifierSnapshot(active []*derivationModifier) {
	if len(active) == 0 {
		derivationModifierSnapshot.Store(nil)
		return
	}
	derivationModifierSnapshot.Store(&modifierSnapshot{active: active, summaries: allStrongSummaries(active)})
}

// allStrongSummaries reports, per zone and delta, the strong species-scope
// level offsets active in two or more species as one all-strong level
// offset (design §8): detection only, never in the index, never applied.
// It is confirmed when at least two of its species are, else a candidate;
// it starts at its earliest species' start, sums their evidence, and covers
// what they cover together (zone-wide if one of them is, their venue
// cells; no excluded cells). Sorted by zone, then delta.
func allStrongSummaries(active []*derivationModifier) []*derivationModifier {
	type key struct {
		zone  string
		delta int32
	}
	type group struct {
		mods    []*derivationModifier
		species map[modifierScope]struct{}
	}
	groups := map[key]*group{}
	for _, m := range active {
		if m.Type != modLevelOffset || m.Scope.AllStrong || !m.Scope.Strong {
			continue
		}
		k := key{m.Zone, m.Effect.Delta}
		g := groups[k]
		if g == nil {
			g = &group{species: map[modifierScope]struct{}{}}
			groups[k] = g
		}
		g.mods = append(g.mods, m)
		g.species[m.Scope] = struct{}{}
	}
	var out []*derivationModifier
	for k, g := range groups {
		if len(g.species) < 2 {
			continue
		}
		s := &derivationModifier{Type: modLevelOffset, Scope: allStrongScope,
			Effect: modifierEffect{Delta: k.delta}, Zone: k.zone, Status: modCandidate,
			Cells: map[s2.CellID]struct{}{}}
		confirmed := 0
		for i, m := range g.mods {
			if i == 0 || m.Start.Before(s.Start) {
				s.Start = m.Start
			}
			if m.Status == modConfirmed {
				confirmed++
			}
			s.Observations += m.Observations
			s.Contradictions += m.Contradictions
			s.ZoneWide = s.ZoneWide || m.ZoneWide
			for c := range m.Cells {
				s.Cells[c] = struct{}{}
			}
		}
		if confirmed >= 2 {
			s.Status = modConfirmed
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b *derivationModifier) int {
		return cmp.Or(strings.Compare(a.Zone, b.Zone), cmp.Compare(a.Effect.Delta, b.Effect.Delta))
	})
	return out
}

// modifierParamsFromConfig converts the config's thresholds, rejecting
// values the learner cannot work with.
func modifierParamsFromConfig() (modifierParams, error) {
	c := config.Config.DerivationModifiers
	p := modifierParams{Start: c.Start, Confirm: c.Confirm,
		Window: time.Duration(c.WindowSeconds) * time.Second, Unseen: time.Duration(c.UnseenSeconds) * time.Second}
	// Confirm is judged on the zone record, which holds modRecordSize checks.
	if p.Start < 1 || p.Confirm < p.Start || p.Confirm > modRecordSize || p.Window <= 0 || p.Unseen <= 0 {
		return p, fmt.Errorf("invalid thresholds start=%d confirm=%d window_seconds=%d unseen_seconds=%d "+
			"(want 1 ≤ start ≤ confirm ≤ %d, the rest > 0)",
			c.Start, c.Confirm, c.WindowSeconds, c.UnseenSeconds, modRecordSize)
	}
	return p, nil
}

// InitDerivationModifiers starts the learner when
// config.Config.DerivationModifiers.Enabled and DeriveIv are both on. With
// DeriveIv off it warns and stays off; on invalid thresholds it returns the
// error (the caller logs) and stays off.
func InitDerivationModifiers() error {
	if !config.Config.DerivationModifiers.Enabled {
		return nil
	}
	if !config.Config.DeriveIv {
		log.Warnf("[DERIVE_MODIFIER] derivation_modifiers needs derive_iv; learner not started")
		return nil
	}
	p, err := modifierParamsFromConfig()
	if err != nil {
		return err
	}
	r := newModifierRuntime(p, deriveModifiersQueueSize)
	r.setTrace(derivationEventsWriter)
	r.start()
	derivationModifierRuntime = r
	derivationModifierLearnerOn = true
	log.Infof("[DERIVE_MODIFIER] learner started (start=%d confirm=%d window=%s unseen=%s)",
		p.Start, p.Confirm, p.Window, p.Unseen)
	return nil
}

// FlushDerivationModifiers stops accepting events and waits for the worker
// to drain its queue. A no-op when the learner is off; safe to call twice.
func FlushDerivationModifiers() {
	if r := derivationModifierRuntime; r != nil {
		r.shutdown()
	}
}

// submitDerivationModifierEvent hands ev to the learner without ever
// blocking the decode path. A no-op when the learner is off or shutting
// down; a full queue drops the event, reported at most once a second.
//
// ev.Unix is overwritten with the server's clock: the learner's windows and
// unseen ends run on one clock, and a client or map timestamp (a sighting's
// save time) can run ahead — one future-stamped sighting once ended every
// modifier.
func submitDerivationModifierEvent(ev modifierEvent) bool {
	if r := derivationModifierRuntime; r != nil {
		ev.Unix = time.Now().Unix()
		return r.submit(ev)
	}
	return false
}

// submitDerivationModifierSighting sends a new record's first sighting to
// the learner, only when its scope has an active zone-wide modifier (it feeds that modifier's last-seen time). With none it costs one
// atomic load and sends nothing. The save path calls it only when
// derivationModifierLearnerOn, so a learner that is off costs a branch.
// It returns the server time the learner was given and whether the sighting
// was sent.
func submitDerivationModifierSighting(p *Pokemon, now int64) (int64, bool) {
	r := derivationModifierRuntime
	if !derivationModifierLearnerOn || r == nil {
		return 0, false
	}
	if !derivationModifierIndex.Load().wantsSighting(int32(p.PokemonId), int32(p.Form.ValueOrZero()),
		p.IsStrong.ValueOrZero()) {
		return 0, false
	}
	// now (the sighting's map time) is replaced by the server clock.
	ev := newModifierEvent(newDeriveEventSighting(p, time.Unix(now, 0)))
	ev.Unix = time.Now().Unix()
	return ev.Unix, r.submit(ev)
}

// QueueLen reports the learner's backlog for metrics.
func (r *modifierRuntime) QueueLen() int { return len(r.events) }

// setTrace makes the learner trace its decisions to w (nil: off). Call it
// before start.
func (r *modifierRuntime) setTrace(w *deriveEventsWriter) {
	r.writer = w
	r.learner.tracing = w != nil
}

func (r *modifierRuntime) start() {
	if r.writer != nil {
		now := r.clock()
		r.writer.submitTrace(modifierParamsRow(r.learner.p, r.writer.checks, now.Unix()))
		r.lastBucket = now.UTC().Truncate(r.writer.bucket)
	}
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		r.run()
	}()
}

// run feeds events until the channel is closed, sweeping at each whole
// sweepInterval of wall time.
func (r *modifierRuntime) run() {
	timer := time.NewTimer(untilNextSweep(time.Now(), r.sweepInterval))
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-r.events:
			if !ok {
				return
			}
			r.handle(ev)
		case now := <-timer.C:
			r.sweep(now)
			timer.Reset(untilNextSweep(time.Now(), r.sweepInterval))
		}
	}
}

// untilNextSweep is the wait from now to the next whole interval of wall
// time. Sweeps are aligned (whole minutes) rather than counted from start,
// because a sweep can end a candidate (its deadline) between two checks: a
// replay, which sweeps at whole minutes of event time, then sees the same
// ends between the same checks. Re-aligning on every sweep also follows a
// stepped wall clock.
func untilNextSweep(now time.Time, interval time.Duration) time.Duration {
	return now.Truncate(interval).Add(interval).Sub(now)
}

// handle feeds one event in its cell's zone.
func (r *modifierRuntime) handle(ev modifierEvent) {
	r.publish(r.learner.feed(ev, r.zone(ev.Cell)))
	r.drainTrace()
}

// sweep ends the unseen modifiers as of now, and when the writer's bucket
// has changed since the last sweep writes the bucket's state rows.
func (r *modifierRuntime) sweep(now time.Time) {
	r.publish(r.learner.sweep(now))
	r.drainTrace()
	if r.writer == nil {
		return
	}
	b := now.UTC().Truncate(r.writer.bucket)
	last := r.lastBucket
	r.lastBucket = b
	if last.IsZero() || b.Equal(last) {
		return
	}
	for _, tr := range r.learner.stateTraces(now.Unix()) {
		r.writer.submitTrace(newModifierRow("state", tr))
	}
	if d := r.drops.Load(); d > r.lastDrops {
		r.writer.submitTrace(&deriveEventsModifierRow{Kind: "modifier", Ts: now.Unix(), Event: "dropped",
			Dropped: d - r.lastDrops})
		r.lastDrops = d
	}
}

// drainTrace hands the learner's decisions since the last call to the
// writer as rows.
func (r *modifierRuntime) drainTrace() {
	if r.writer == nil {
		return
	}
	for _, tr := range r.learner.takeTrace() {
		r.writer.submitTrace(newModifierRow(tr.Kind.String(), tr))
	}
}

// zone is the IANA timezone at cell's centre, "" for cell 0 or an unknown
// zone, cached per cell.
func (r *modifierRuntime) zone(cell s2.CellID) string {
	if cell == 0 {
		return ""
	}
	if i, ok := r.zoneOf[cell]; ok {
		return r.zoneNames[i]
	}
	centre := s2.LatLngFromPoint(cell.Point())
	name := tz.SearchTimezone(centre.Lat.Degrees(), centre.Lng.Degrees())
	i, ok := r.zoneIndex[name]
	if !ok {
		i = uint16(len(r.zoneNames)) // ~600 IANA zones: never overflows
		r.zoneNames = append(r.zoneNames, name)
		r.zoneIndex[name] = i
	}
	if len(r.zoneOf) >= deriveZoneCacheMax {
		clear(r.zoneOf)
		r.learner.cellsForgotten()
	}
	r.zoneOf[cell] = i
	r.learner.cellSeen(name)
	return name
}

// publish logs trs and republishes the index and the snapshot from the
// learner's active modifiers: at once after a transition or a coverage
// shrink, else, for growth or an evidence-only change (now or earlier,
// unpublished), once deriveModifiersEvidenceInterval has passed since the
// last publish. With nothing changed it returns without reading the clock.
func (r *modifierRuntime) publish(trs []modifierTransition) {
	for _, n := range r.learner.takePoolNotices() {
		log.Info(formatPoolNotice(n))
	}
	for _, tr := range trs {
		if modifierTransitionQuiet(tr) {
			if log.IsLevelEnabled(log.DebugLevel) {
				log.Debug(formatModifierTransition(tr))
			}
			continue
		}
		log.Info(formatModifierTransition(tr))
	}
	d := r.learner.takeDirty()
	if len(trs) == 0 && !d.shrink && !d.pools {
		r.evidencePending = r.evidencePending || d.changed
		if !r.evidencePending || r.clock().Sub(r.lastPublish) < deriveModifiersEvidenceInterval {
			return
		}
	}
	r.evidencePending, r.lastPublish = false, r.clock()
	active := r.activeCopies()
	derivationModifierIndex.Store(buildModifierIndex(active))
	storeModifierSnapshot(active)
	storeStalePools(r.learner.stalePools())
}

// activeCopies returns published copies of the learner's active modifiers,
// reusing the previous copy of each modifier whose version is unchanged
// (copies are immutable once published; the index and the snapshot share
// them), and a changed modifier's previous cell set when its cells are
// unchanged, and forgetting the modifiers no longer active.
func (r *modifierRuntime) activeCopies() []*derivationModifier {
	tracks := r.learner.activeTracks
	out := make([]*derivationModifier, 0, len(tracks))
	next := make(map[*derivationModifier]publishedModifier, len(tracks))
	for _, t := range tracks {
		m := t.mod
		p, ok := r.published[m]
		if !ok || p.version != m.version {
			p = publishedModifier{version: m.version, mod: m.cloneSharing(p.mod)}
			r.clones++
		}
		next[m] = p
		out = append(out, p.mod)
	}
	r.published = next
	return out
}

// modifierTransitionQuiet reports whether tr is logged at Debug: a
// candidate forming or ending unconfirmed, which scattered noise does all
// day.
func modifierTransitionQuiet(tr modifierTransition) bool {
	return tr.State == modCandidate || (tr.State == modEnded && tr.Mod.EndReason == "unconfirmed")
}

// formatModifierTransition is the [DERIVE_MODIFIER] log line for tr.
// region is the number of venue cells (listed, not coverage), or zone-wide
// with the excluded and the venue cells it has: "zone-wide less 1 plus 3
// cells", then "paused" when it is.
func formatModifierTransition(tr modifierTransition) string {
	m := tr.Mod
	region := strconv.Itoa(len(m.Cells)) + " cells"
	if m.ZoneWide {
		region = "zone-wide"
		if n := len(m.Excluded); n > 0 {
			region += " less " + strconv.Itoa(n)
		}
		if n := len(m.Cells); n > 0 {
			region += " plus " + strconv.Itoa(n) + " cells"
		}
		if m.Paused {
			region += " paused"
		}
	}
	line := fmt.Sprintf("[DERIVE_MODIFIER] %s %s %s scope=%s zone=%s region=%s obs=%d contra=%d",
		tr.State, m.Type, formatModifierEffect(m), formatModifierScope(m.Scope), m.Zone, region,
		m.Observations, m.Contradictions)
	if tr.State == modEnded {
		line += " reason=" + m.EndReason
	}
	return line
}

func formatModifierScope(s modifierScope) string {
	if s.AllStrong {
		return "all-strong"
	}
	out := strconv.Itoa(int(s.PokemonID)) + "/" + strconv.Itoa(int(s.Form))
	if s.Strong {
		out += "/strong"
	}
	return out
}

// formatModifierEffect renders a modifier's payload: delta=+N, <slot>=<move>,
// cuts=<boundary>:<lo>..<hi> (an unbounded end left empty), or "-".
func formatModifierEffect(m *derivationModifier) string {
	switch m.Type {
	case modLevelOffset:
		return fmt.Sprintf("delta=%+d", m.Effect.Delta)
	case modMovePin:
		return m.Effect.Slot + "=" + strconv.Itoa(int(m.Effect.Move))
	case modSizeCutoffs:
		var lo, hi string
		if b := m.Interval; b.HasLo {
			lo = strconv.FormatFloat(b.Lo, 'f', 4, 64)
		}
		if b := m.Interval; b.HasHi {
			hi = strconv.FormatFloat(b.Hi, 'f', 4, 64)
		}
		return "cuts=" + m.Effect.Cut + ":" + lo + ".." + hi
	}
	return "-"
}

// submit queues ev without blocking; see submitDerivationModifierEvent.
// submit queues ev, reporting whether it was queued (false: closed or full).
func (r *modifierRuntime) submit(ev modifierEvent) bool {
	r.submitMu.RLock()
	defer r.submitMu.RUnlock()
	if r.closed {
		return false
	}
	select {
	case r.events <- ev:
		return true
	default:
		r.drops.Add(1)
		deriveModifierDrops.Report(func(dropped int64) {
			log.Warnf("[DERIVE_MODIFIER] dropped %d events (queue full)", dropped)
		})
		return false
	}
}

// shutdown refuses further submits, closes the channel (run drains it and
// returns) and waits for run. Idempotent.
func (r *modifierRuntime) shutdown() {
	r.submitMu.Lock()
	if !r.closed {
		r.closed = true
		close(r.events)
	}
	r.submitMu.Unlock()
	if r.done != nil {
		<-r.done
	}
}
