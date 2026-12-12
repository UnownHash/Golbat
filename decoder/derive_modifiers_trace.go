package decoder

import (
	"time"

	"github.com/golang/geo/s2"
)

// The learner's trace (design 2026-11-17 §12): with tracing on, the learner
// records each decision as a modTrace, at the point it makes it, so the
// events log shows what the learner did and why, and a replay through the
// same code reproduces it. With tracing off a hook is one bool branch.

type modTraceKind uint8

const (
	modTraceCandidate modTraceKind = iota
	modTraceConfirmed
	modTraceEnded
	modTraceZoneOn
	modTraceZoneOff
	modTracePaused
	modTraceUnpaused
	modTraceExcluded
	modTraceReadmitted
	modTraceOverflow
	modTraceInterval
	// modTracePoolStale and modTracePoolCleared are a stale move pool's
	// (derive_modifiers_pool.go): Pool is set, Mod nil.
	modTracePoolStale
	modTracePoolCleared
)

var modTraceNames = [...]string{"candidate", "confirmed", "ended", "zone_wide_on", "zone_wide_off",
	"paused", "unpaused", "excluded", "readmitted", "overflow", "interval", "pool_stale", "pool_cleared"}

// String is the trace row's event value.
func (k modTraceKind) String() string {
	if int(k) < len(modTraceNames) {
		return modTraceNames[k]
	}
	return "unknown"
}

// modSnap is a modifier's changing fields as of a trace point; the learner
// goes on to change the modifier within the same feed.
type modSnap struct {
	Status           modifierStatus
	ZoneWide, Paused bool
	Observations     int
	Contradictions   int
	Excluded         int
	SightingsApplied int
	Interval         sizeBoundary
}

func snapOf(m *derivationModifier) modSnap {
	return modSnap{Status: m.Status, ZoneWide: m.ZoneWide, Paused: m.Paused, Observations: m.Observations,
		Contradictions: m.Contradictions, Excluded: len(m.Excluded), SightingsApplied: m.SightingsApplied,
		Interval: m.Interval}
}

// modTrace is one learner decision. Mod is the learner's own modifier (its
// identity fields never change); Snap is its state at the decision. Lost is
// the end reason of an ended, or why a zone_wide_off lost coverage (a
// cleared pool's reason). Verdict is set for zone_wide_on and zone_wide_off.
// Pool is a copy of the stale pool track of a pool row, which has no Mod.
type modTrace struct {
	Kind    modTraceKind
	Mod     *derivationModifier
	Unix    int64
	Cell    s2.CellID
	Verdict modVerdict
	Lost    string
	Snap    modSnap
	Pool    *modPoolState
}

// emit appends a trace row; callers test l.tracing first.
func (l *modifierLearner) emit(k modTraceKind, m *derivationModifier, unix int64, cell s2.CellID,
	v modVerdict, lost string) {
	l.trace = append(l.trace, modTrace{Kind: k, Mod: m, Unix: unix, Cell: cell, Verdict: v, Lost: lost, Snap: snapOf(m)})
}

// takeTrace returns the decisions recorded since the last call and resets
// the list. The slice is reused: consume it before the next feed or sweep.
func (l *modifierLearner) takeTrace() []modTrace {
	out := l.trace
	l.trace = l.trace[:0]
	return out
}

// countSighting counts a first sighting of the scope in cell for each
// modifier that applies there: confirmed, covering the cell, not paused.
func (st *modScopeState) countSighting(zone string, cell s2.CellID) {
	for _, t := range st.tracks {
		if m := t.mod; m != nil && m.Status == modConfirmed && !m.Paused && m.Covers(zone, cell) {
			m.SightingsApplied++
		}
	}
}

// stateTraces is one trace per active modifier as of unix, for the per
// bucket state rows.
func (l *modifierLearner) stateTraces(unix int64) []modTrace {
	out := make([]modTrace, 0, len(l.activeTracks))
	for _, t := range l.activeTracks {
		out = append(out, modTrace{Mod: t.mod, Unix: unix, Snap: snapOf(t.mod)})
	}
	return out
}

// modTraceSpanKm is the largest distance between two of cells' centres, 0
// for fewer than two.
func modTraceSpanKm(cells []s2.CellID) float64 {
	best := 0.0
	for i, a := range cells {
		for _, b := range cells[:i] {
			if d := float64(a.Point().Distance(b.Point())) * modEarthRadiusKm; d > best {
				best = d
			}
		}
	}
	return best
}

// deriveEventsModifierRow is a learner trace row in the events log (kind
// "modifier"). The writer sets BucketS and BucketStart and clamps Ts into
// the bucket. Rows carry no account, spawn or encounter id; cells are
// level-14 tokens.
type deriveEventsModifierRow struct {
	Kind string `json:"kind"`
	Ts   int64  `json:"ts"`
	// EventTs is the learner's own time for the decision, unclamped (Ts is
	// clamped into the bucket for ordering; set by the writer).
	EventTs     int64                 `json:"event_ts"`
	BucketS     int64                 `json:"bucket_s"`
	BucketStart int64                 `json:"bucket_start"`
	Event       string                `json:"event"`
	ID          string                `json:"id,omitempty"`
	Type        string                `json:"type,omitempty"`
	Scope       *deriveEventsModScope `json:"scope,omitempty"`
	Effect      map[string]any        `json:"effect,omitempty"`
	Zone        string                `json:"zone,omitempty"`
	Status      string                `json:"status,omitempty"`
	ZoneWide    bool                  `json:"zone_wide"`
	Paused      bool                  `json:"paused"`
	Cell        string                `json:"cell,omitempty"`
	Reason      string                `json:"reason,omitempty"`
	Interval    *deriveEventsInterval `json:"interval,omitempty"`
	Verdict     *deriveEventsVerdict  `json:"verdict,omitempty"`

	Observations     int `json:"observations"`
	Contradictions   int `json:"contradictions"`
	Excluded         int `json:"excluded"`
	SightingsApplied int `json:"sightings_applied"`

	Params *deriveEventsModParams `json:"params,omitempty"`
	// Dropped is the learner events its queue dropped (runtime rows). The
	// writer's own dropped row carries the writer-side counts: events its
	// queue dropped, lines lost to a file outage, learner trace rows dropped.
	Dropped       int64 `json:"dropped,omitempty"`
	EventsDropped int64 `json:"events_dropped,omitempty"`
	LinesDropped  int64 `json:"lines_dropped,omitempty"`
	TraceDropped  int64 `json:"trace_dropped,omitempty"`
}

type deriveEventsModScope struct {
	PokemonID int32 `json:"pokemon_id"`
	Form      int32 `json:"form"`
	// Strong is always set on a modifier's row; a stale pool's scope has none.
	Strong    *bool `json:"strong,omitempty"`
	AllStrong bool  `json:"all_strong,omitempty"`
}

// deriveEventsInterval is a size boundary's interval; an unbounded end is null.
type deriveEventsInterval struct {
	Lo *float64 `json:"lo"`
	Hi *float64 `json:"hi"`
}

type deriveEventsVerdict struct {
	Fresh  int     `json:"fresh"`
	Match  int     `json:"match"`
	Cells  int     `json:"cells"`
	SpanKm float64 `json:"span_km"`
}

type deriveEventsModParams struct {
	Start   int   `json:"start"`
	Confirm int   `json:"confirm"`
	WindowS int64 `json:"window_s"`
	UnseenS int64 `json:"unseen_s"`
	// Checks is the events log mode ("deviations" or "all"); absent in older logs.
	Checks string `json:"checks,omitempty"`
}

// newModifierRow builds the row for tr under event name event. The learner's
// goroutine builds it (Mod is the learner's), then hands it to the writer.
func newModifierRow(event string, tr modTrace) *deriveEventsModifierRow {
	if tr.Pool != nil {
		return newPoolRow(event, tr)
	}
	m := tr.Mod
	strong := m.Scope.Strong
	// The effect shows the interval as of the decision.
	c := *m
	c.Interval = tr.Snap.Interval
	row := &deriveEventsModifierRow{
		Kind: "modifier", Ts: tr.Unix, Event: event,
		ID: apiModifierID(m), Type: m.Type.String(), Effect: apiModifierEffect(&c), Zone: m.Zone,
		Scope: &deriveEventsModScope{PokemonID: m.Scope.PokemonID, Form: m.Scope.Form,
			Strong: &strong, AllStrong: m.Scope.AllStrong},
		Status: tr.Snap.Status.String(), ZoneWide: tr.Snap.ZoneWide, Paused: tr.Snap.Paused,
		Reason:       tr.Lost,
		Observations: tr.Snap.Observations, Contradictions: tr.Snap.Contradictions,
		Excluded: tr.Snap.Excluded, SightingsApplied: tr.Snap.SightingsApplied,
	}
	if tr.Cell != 0 {
		row.Cell = tr.Cell.ToToken()
	}
	if tr.Kind == modTraceInterval {
		b := tr.Snap.Interval
		row.Interval = &deriveEventsInterval{}
		if b.HasLo {
			row.Interval.Lo = &b.Lo
		}
		if b.HasHi {
			row.Interval.Hi = &b.Hi
		}
	}
	if tr.Kind == modTraceZoneOn || tr.Kind == modTraceZoneOff {
		v := tr.Verdict
		row.Verdict = &deriveEventsVerdict{Fresh: v.fresh, Match: v.match, Cells: v.cells,
			SpanKm: modTraceSpanKm(v.cellList[:min(v.cells, len(v.cellList))])}
	}
	return row
}

// modifierParamsRow is the start row: the learner's thresholds and the
// events log mode (checks).
func modifierParamsRow(p modifierParams, checks string, unix int64) *deriveEventsModifierRow {
	return &deriveEventsModifierRow{Kind: "modifier", Ts: unix, Event: "start",
		Params: &deriveEventsModParams{Start: p.Start, Confirm: p.Confirm,
			WindowS: int64(p.Window / time.Second), UnseenS: int64(p.Unseen / time.Second), Checks: checks}}
}
