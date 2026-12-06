package decoder

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"container/heap"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/golang/geo/s2"

	"golbat/derive/encounter"
	"golbat/tz"
)

// ModifierReplayOptions are the what-if settings of a replay. A zero
// threshold is the log's start row's, else the default; From and To (zero =
// unbounded) bound the event time of the rows used, From inclusive, To
// exclusive.
//
// SweepPhase shifts the replay's sweeps from whole minutes of event time to
// that many seconds past each minute. The live worker sweeps at whole
// minutes; a log written before it did swept at its start time's phase
// (the second at which the live run's ended-unconfirmed rows fall).
//
// MasterFiles fill the pool data of check and deviation rows written before
// it was logged (no quick_pool): see modReplayPools. Give every version the
// log spans, in load order (oldest first); without one such rows carry no
// pool data and the stale pool detector ignores them.
type ModifierReplayOptions struct {
	Start, Confirm int
	Window, Unseen time.Duration
	From, To       time.Time
	SweepPhase     time.Duration
	MasterFiles    []MasterFileData
}

// ModifierReplayResult is a replay's output. Rows are the learner's trace
// rows in the events log's own format (kind "modifier"; state rows are not
// replayed), collected by ReplayModifierLog only; StreamModifierLog hands
// each to its emit instead and only counts them in RowCount. Compared counts
// replayed transitions matched to a logged one, Mismatched the replayed and
// logged transitions left unmatched.
type ModifierReplayResult struct {
	Rows       []json.RawMessage
	RowCount   int
	Incomplete []string
	Compared   int
	Mismatched int
	// Unmatched are the mismatched transitions, in time order: each a
	// replayed one with no logged twin, or a logged one never replayed.
	Unmatched []ModifierReplayUnmatched
}

// ModifierReplayUnmatched is one transition the compare left unmatched.
type ModifierReplayUnmatched struct {
	Logged    bool // in the log, not replayed; else replayed, not in the log
	Unix      int64
	Event, ID string
}

// modReplayTolerance is how far apart in event time a replayed transition and
// its logged twin may be.
const modReplayTolerance = 60

// modReplayReorder is how far behind the latest event time read an input is
// held before it is fed: rows are written in arrival order, so event time is
// only nearly sorted. An input arriving later than this is fed out of order
// and reported.
const modReplayReorder = 10 * 60

// modReplayCompared are the events compared: the learner's transitions.
var modReplayCompared = []string{"candidate", "confirmed", "ended", "zone_wide_on", "zone_wide_off",
	"paused", "unpaused", "pool_stale", "pool_cleared"}

// modReplayStart is a start row: the learner (re)started at unix.
type modReplayStart struct {
	unix   int64
	params *deriveEventsModParams
}

// modReplayInput is one row the replay feeds, with its time order (seq is
// the read order, which breaks ties as a stable sort would).
type modReplayInput struct {
	unix int64
	seq  int64
	ev   modifierEvent
	zone string
}

// modReplayTr is a transition kept for the compare. sizes is a pool
// event's (pool size, inferred size); zero for the others.
type modReplayTr struct {
	unix      int64
	event, id string
	sizes     [2]int
}

// newModReplayTr is row's transition for the compare.
func newModReplayTr(row *deriveEventsModifierRow) modReplayTr {
	tr := modReplayTr{unix: row.EventTs, event: row.Event, id: row.ID}
	if row.Type == "stale_pool" {
		tr.sizes = [2]int{modReplayEffectInt(row.Effect["pool_size"]), modReplayEffectInt(row.Effect["inferred_size"])}
	}
	return tr
}

// modReplayEffectInt is an effect number: an int as built, a float64 as
// read back from JSON.
func modReplayEffectInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return 0
}

// modReplayQueue is a min-heap of inputs by (unix, seq).
type modReplayQueue []modReplayInput

func (q modReplayQueue) Len() int { return len(q) }
func (q modReplayQueue) Less(i, j int) bool {
	return q[i].unix < q[j].unix || (q[i].unix == q[j].unix && q[i].seq < q[j].seq)
}
func (q modReplayQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *modReplayQueue) Push(x any)   { *q = append(*q, x.(modReplayInput)) }
func (q *modReplayQueue) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// modReplayScan is what the first pass reads: the learner's own rows.
type modReplayScan struct {
	starts                            []modReplayStart
	logged                            []modReplayTr // compared transitions in range
	maxTs, lastEnded                  int64
	haveCheck, dropped, writerDropped bool
	size                              map[string]int64 // bytes read per file
}

var (
	modReplayKindModifier  = []byte(`"kind":"modifier"`)
	modReplayKindCheck     = []byte(`"kind":"check"`)
	modReplayKindDeviation = []byte(`"kind":"deviation"`)
	modReplayKindSighting  = []byte(`"kind":"sighting"`)
	modReplayFirst         = []byte(`"first":true`)
	modReplayQuickPool     = []byte(`"quick_pool"`)
)

// ReplayModifierLog is StreamModifierLog with the rows collected in Rows.
func ReplayModifierLog(files []string, opt ModifierReplayOptions, compare bool) (*ModifierReplayResult, error) {
	var rows []json.RawMessage
	res, err := StreamModifierLog(files, opt, compare, func(row []byte) error {
		rows = append(rows, row)
		return nil
	})
	if res != nil {
		res.Rows = rows
	}
	return res, err
}

// StreamModifierLog runs the real learner over the derivation events log in
// files (plain or .gz; processed in name order) and hands each trace row to
// emit (a fresh slice it may keep). Check and deviation rows that are first
// encounters, and sighting rows, become learner events in event-time order;
// the learner is swept at each whole minute of event time crossed, as the
// live worker sweeps each minute. With compare, each replayed transition is
// matched to a logged one.
//
// Memory does not grow with the log: a first pass reads only the learner's
// own rows (start, dropped, transitions), a second streams the inputs
// through a reorder buffer of modReplayReorder of event time. The second
// pass reads no more of each file than the first did, so a file still being
// written is read the same both times.
func StreamModifierLog(files []string, opt ModifierReplayOptions, compare bool, emit func([]byte) error) (*ModifierReplayResult, error) {
	files = slices.Clone(files)
	slices.Sort(files)

	sc, err := scanModifierLog(files, opt)
	if err != nil {
		return nil, err
	}
	// The live learner is in memory: every start row is a restart with an
	// empty learner. Rows before the first start row were fed to a learner
	// the log does not show, so they are used only with no start row at all.
	slices.SortStableFunc(sc.starts, func(a, b modReplayStart) int { return cmp.Compare(a.unix, b.unix) })

	res := &ModifierReplayResult{}
	var params *deriveEventsModParams
	if len(sc.starts) > 0 {
		params = sc.starts[0].params
	}
	if params == nil {
		res.Incomplete = append(res.Incomplete, "no start row")
	}
	checks := ""
	if params != nil {
		checks = params.Checks
	}
	if (params == nil && !sc.haveCheck) || (params != nil && checks != "all") {
		res.Incomplete = append(res.Incomplete, "checks=deviations: agreements missing")
	}
	if sc.dropped {
		res.Incomplete = append(res.Incomplete, "learner dropped")
	}
	if sc.writerDropped {
		res.Incomplete = append(res.Incomplete, "events log dropped")
	}

	paramsFor := func(row *deriveEventsModParams) modifierParams {
		p := defaultModifierParams()
		if row != nil {
			p = modifierParams{Start: row.Start, Confirm: row.Confirm,
				Window: time.Duration(row.WindowS) * time.Second, Unseen: time.Duration(row.UnseenS) * time.Second}
		}
		if opt.Start > 0 {
			p.Start = opt.Start
		}
		if opt.Confirm > 0 {
			p.Confirm = opt.Confirm
		}
		if opt.Window > 0 {
			p.Window = opt.Window
		}
		if opt.Unseen > 0 {
			p.Unseen = opt.Unseen
		}
		return p
	}

	r := &modReplay{res: res, emit: emit, compare: compare, cells: make(map[s2.CellID]struct{})}
	pools := newModReplayPools(opt.MasterFiles)
	phase := ((int64(opt.SweepPhase/time.Second) % 60) + 60) % 60
	maxTs := sc.maxTs
	var p modifierParams
	var restarts []modReplayStart
	started := false
	var lastFed int64
	late := 0
	feed := func(in modReplayInput) {
		if len(sc.starts) > 0 && in.unix < sc.starts[0].unix {
			return
		}
		if !started {
			// The learner at the first input uses the latest start row at or
			// before it; later in-range start rows restart it.
			started = true
			cur := params
			for _, st := range sc.starts {
				switch {
				case st.unix <= in.unix:
					cur = st.params
				case modReplayInRange(st.unix, opt):
					restarts = append(restarts, st)
				}
			}
			p = paramsFor(cur)
			r.l = newModifierLearner(p)
			r.l.tracing = true
			r.add(modifierParamsRow(p, checks, in.unix))
			r.next = ((in.unix-phase)/60+1)*60 + phase
		}
		if in.unix < lastFed {
			late++
		}
		lastFed = max(lastFed, in.unix)
		for len(restarts) > 0 && restarts[0].unix <= in.unix {
			r.sweepTo(restarts[0].unix)
			p = paramsFor(restarts[0].params)
			r.l = newModifierLearner(p)
			r.l.tracing = true
			clear(r.cells)
			r.add(modifierParamsRow(p, checks, restarts[0].unix))
			restarts = restarts[1:]
		}
		r.sweepTo(in.unix)
		r.drain(r.l.feed(in.ev, r.zone(in.ev.Cell, in.zone)))
		maxTs = max(maxTs, in.unix)
	}

	var q modReplayQueue
	var seq, newest int64
	push := func(in modReplayInput) {
		in.seq = seq
		seq++
		heap.Push(&q, in)
		newest = max(newest, in.unix)
		for q.Len() > 0 && q[0].unix <= newest-modReplayReorder && r.err == nil {
			feed(heap.Pop(&q).(modReplayInput))
		}
	}
	for _, f := range files {
		truncated, err := eachReplayLine(f, sc.size[f], func(line []byte, n int, last bool) error {
			bad := func() error {
				if last {
					return errModReplayTruncated
				}
				return fmt.Errorf("%s: line %d: malformed JSON", f, n)
			}
			isCheck := bytes.Contains(line, modReplayKindCheck) || bytes.Contains(line, modReplayKindDeviation)
			switch {
			case isCheck && bytes.Contains(line, modReplayFirst):
				var d deriveEventsDeviation
				if json.Unmarshal(line, &d) != nil {
					return bad()
				}
				if (d.Kind == "check" || d.Kind == "deviation") && d.First && modReplayInRange(d.EventTs, opt) {
					if len(opt.MasterFiles) > 0 && !bytes.Contains(line, modReplayQuickPool) {
						pools.fill(&d)
					}
					push(modReplayInput{unix: d.EventTs, ev: modifierEventFromRow(&d), zone: d.Zone})
				}
			case bytes.Contains(line, modReplayKindSighting):
				var s deriveEventsSighting
				if json.Unmarshal(line, &s) != nil {
					return bad()
				}
				if s.Kind != "sighting" {
					break
				}
				if s.EventTs == 0 {
					s.EventTs = s.Ts
				}
				if modReplayInRange(s.EventTs, opt) {
					push(modReplayInput{unix: s.EventTs, ev: modifierSightingFromRow(&s), zone: s.Zone})
				}
			default:
				if !json.Valid(line) {
					return bad()
				}
			}
			return r.err
		})
		if err != nil {
			return nil, err
		}
		if truncated {
			res.Incomplete = append(res.Incomplete, "truncated line in "+filepath.Base(f))
		}
	}
	for q.Len() > 0 && r.err == nil {
		feed(heap.Pop(&q).(modReplayInput))
	}
	if r.err != nil {
		return nil, r.err
	}
	res.Incomplete = append(res.Incomplete, pools.notes...)
	if late > 0 {
		res.Incomplete = append(res.Incomplete,
			fmt.Sprintf("%d inputs more than %ds out of event-time order, fed late", late, modReplayReorder))
	}
	if started {
		// A modifier's end is stamped with its last-seen time, and the live
		// worker swept at least until it had been unseen long enough, so
		// sweep as far as the last logged end implies (never further than
		// that evidence), and at least over the logged rows' time. Never
		// past To.
		horizon := maxTs
		if sc.lastEnded > 0 {
			horizon = max(horizon, sc.lastEnded+int64(max(p.Unseen, p.Window)/time.Second)+60)
		}
		horizon = (horizon-phase+59)/60*60 + phase
		if !opt.To.IsZero() {
			horizon = min(horizon, opt.To.Unix())
		}
		r.sweepTo(horizon)
	}
	if r.err != nil {
		return nil, r.err
	}
	if compare {
		res.Compared, res.Unmatched = compareModifierRows(r.replayed, sc.logged)
		res.Mismatched = len(res.Unmatched)
	}
	return res, nil
}

// errModReplayTruncated ends a file's lines at a malformed last line.
var errModReplayTruncated = fmt.Errorf("truncated last line")

// scanModifierLog is the first pass: the learner's own rows, whether any
// check row exists, and how many bytes of each file were read.
func scanModifierLog(files []string, opt ModifierReplayOptions) (*modReplayScan, error) {
	sc := &modReplayScan{size: make(map[string]int64, len(files))}
	for _, f := range files {
		n, err := countReplayFile(f, func(line []byte) {
			if !bytes.Contains(line, modReplayKindModifier) {
				if !sc.haveCheck && bytes.Contains(line, modReplayKindCheck) {
					sc.haveCheck = true
				}
				return
			}
			var m deriveEventsModifierRow
			if json.Unmarshal(line, &m) != nil || m.Kind != "modifier" {
				return // the second pass reports it
			}
			if m.EventTs == 0 {
				m.EventTs = m.Ts
			}
			switch m.Event {
			case "start":
				if m.Params != nil {
					sc.starts = append(sc.starts, modReplayStart{m.EventTs, m.Params})
				}
			case "dropped":
				sc.dropped = sc.dropped || m.Dropped > 0
				sc.writerDropped = sc.writerDropped || m.EventsDropped > 0 || m.LinesDropped > 0 || m.TraceDropped > 0
			case "ended":
				if opt.To.IsZero() || m.EventTs < opt.To.Unix() {
					sc.lastEnded = max(sc.lastEnded, m.EventTs)
				}
			}
			if modReplayInRange(m.EventTs, opt) {
				sc.maxTs = max(sc.maxTs, m.EventTs)
				if slices.Contains(modReplayCompared, m.Event) {
					sc.logged = append(sc.logged, newModReplayTr(&m))
				}
			}
		})
		if err != nil {
			return nil, err
		}
		sc.size[f] = n
	}
	return sc, nil
}

func modReplayInRange(unix int64, opt ModifierReplayOptions) bool {
	t := time.Unix(unix, 0)
	return (opt.From.IsZero() || !t.Before(opt.From)) && (opt.To.IsZero() || t.Before(opt.To))
}

// modReplay is a replay's learner and its bookkeeping.
type modReplay struct {
	l        *modifierLearner
	res      *ModifierReplayResult
	emit     func([]byte) error
	err      error // emit's first error; the replay stops
	compare  bool
	replayed []modReplayTr
	next     int64 // next whole minute to sweep at
	cells    map[s2.CellID]struct{}
}

// zone is the zone the learner sees for cell: the row's, else the zone at the
// cell's centre; the learner is told of each cell as the live worker does.
func (r *modReplay) zone(cell s2.CellID, rowZone string) string {
	if cell == 0 {
		return rowZone
	}
	if rowZone == "" {
		centre := s2.LatLngFromPoint(cell.Point())
		rowZone = tz.SearchTimezone(centre.Lat.Degrees(), centre.Lng.Degrees())
	}
	if _, ok := r.cells[cell]; !ok {
		if len(r.cells) >= deriveZoneCacheMax {
			clear(r.cells)
			r.l.cellsForgotten()
		}
		r.cells[cell] = struct{}{}
		r.l.cellSeen(rowZone)
	}
	return rowZone
}

// sweepTo sweeps at every whole minute up to and including unix.
func (r *modReplay) sweepTo(unix int64) {
	for ; r.next != 0 && r.next <= unix; r.next += 60 {
		r.drain(r.l.sweep(time.Unix(r.next, 0).UTC()))
	}
}

func (r *modReplay) drain(_ []modifierTransition) {
	r.l.takePoolNotices() // logged by the live runtime only
	for _, tr := range r.l.takeTrace() {
		row := newModifierRow(tr.Kind.String(), tr)
		row.EventTs = row.Ts
		r.add(row)
	}
}

func (r *modReplay) add(row *deriveEventsModifierRow) {
	if row.EventTs == 0 {
		row.EventTs = row.Ts
	}
	if r.compare && slices.Contains(modReplayCompared, row.Event) {
		r.replayed = append(r.replayed, newModReplayTr(row))
	}
	r.res.RowCount++
	if r.err != nil {
		return
	}
	data, err := json.Marshal(row)
	if err != nil {
		return // plain structs: cannot fail
	}
	r.err = r.emit(data)
}

// compareModifierRows matches each replayed transition to an unused logged
// one with the same id and event (and, for a pool event, the same pool and
// inferred sizes) within modReplayTolerance of event time. It
// returns the matches and the replayed and logged transitions left over, in
// time order.
func compareModifierRows(replayed, logged []modReplayTr) (compared int, unmatched []ModifierReplayUnmatched) {
	// Logged transitions by (id, event), in log order.
	type key struct {
		id, event string
		sizes     [2]int
	}
	byKey := make(map[key][]int)
	for i, l := range logged {
		k := key{l.id, l.event, l.sizes}
		byKey[k] = append(byKey[k], i)
	}
	used := make([]bool, len(logged))
	for _, row := range replayed {
		best, bestD := -1, int64(math.MaxInt64)
		for _, i := range byKey[key{row.id, row.event, row.sizes}] {
			l := logged[i]
			if used[i] {
				continue
			}
			if d := max(l.unix-row.unix, row.unix-l.unix); d <= modReplayTolerance && d < bestD {
				best, bestD = i, d
			}
		}
		if best < 0 {
			unmatched = append(unmatched, ModifierReplayUnmatched{false, row.unix, row.event, row.id})
			continue
		}
		used[best] = true
		compared++
	}
	for i, l := range logged {
		if !used[i] {
			unmatched = append(unmatched, ModifierReplayUnmatched{true, l.unix, l.event, l.id})
		}
	}
	slices.SortStableFunc(unmatched, func(a, b ModifierReplayUnmatched) int { return cmp.Compare(a.Unix, b.Unix) })
	return compared, unmatched
}

// modifierEventFromRow is the learner's event for a check or deviation row,
// the inverse of how newModifierEvent reads the check the row was made from.
func modifierEventFromRow(d *deriveEventsDeviation) modifierEvent {
	obsSize := uint8(0)
	if s := d.Observed.Size; s >= 1 && s <= 5 {
		obsSize = uint8(s)
	}
	delta := d.Observed.Level - d.Derived.Level
	qIdx, cIdx := modIdxNone, modIdxNone
	if d.ObsQuickIdx != nil {
		qIdx = *d.ObsQuickIdx
	}
	if d.ObsChargedIdx != nil {
		cIdx = *d.ObsChargedIdx
	}
	// A row from before pool_form was logged keys its pools on its form, as
	// the learner then did.
	poolForm := int16(d.Form)
	if d.PoolForm != nil {
		poolForm = *d.PoolForm
	}
	return modifierEvent{
		PoolForm:  poolForm,
		QuickRoll: d.QuickRoll, ChargedRoll: d.ChargedRoll,
		QuickPool: uint8(min(d.QuickPool, math.MaxUint8)), ChargedPool: uint8(min(d.ChargedPool, math.MaxUint8)),
		ObsQuickIdx: qIdx, ObsChargedIdx: cIdx,
		Unix:       d.EventTs,
		Cell:       cellFromToken(d.Cell),
		SizeRoll:   d.SizeRoll,
		PokemonID:  d.PokemonID,
		Form:       d.Form,
		ObsQuick:   d.ObservedMove1,
		ObsCharged: d.ObservedMove2,
		LevelDelta: int8(min(max(delta, math.MinInt8), math.MaxInt8)),
		ObsSize:    obsSize,
		Agree: dimAgreement{IVs: dimStateFromLabel(d.Agree.IVs), Level: dimStateFromLabel(d.Agree.Level),
			Size: dimStateFromLabel(d.Agree.Size), Quick: dimStateFromLabel(d.Agree.Quick),
			Charged: dimStateFromLabel(d.Agree.Charged)},
		Strong: d.Strong,
	}
}

// modReplayPools resolves the pool data of rows written before it was
// logged from the masterfiles, given in load order (oldest first). A row
// takes the current file when its pools for the row's (displayed) species
// and form reproduce the row's logged derived moves (each slot with a
// derived move logged must be pool[IndexFor(roll, len(pool))]); otherwise
// the first later file that does, which becomes current; otherwise no pool
// data. The cursor never moves back: a row from a newer file often also
// fits an older one (the roll can give the same move under both sizes), and
// sending it back would look like a reload to the detector. A file passed
// over without resolving a row is noted: the files were likely given out of
// order.
type modReplayPools struct {
	files []MasterFileData
	cur   int
	used  []bool
	notes []string
}

func newModReplayPools(files []MasterFileData) *modReplayPools {
	return &modReplayPools{files: files, used: make([]bool, len(files))}
}

// fill sets d's move rolls, pool sizes and observed indices from the file
// that resolves it. The rolls are recomputed from the encounter id, the walk
// and the form (Java's retry loop ignored). A row with no derived move is
// left without pool data.
func (p *modReplayPools) fill(d *deriveEventsDeviation) {
	if len(p.files) == 0 || (d.DerivedMove1 == 0 && d.DerivedMove2 == 0) {
		return
	}
	draw := encounter.Derive(d.EncounterID, d.Boosted, d.Strong, d.Form)
	md := draw.MoveDraw(1, 1) // one Next(31) per slot, the rolls
	for j := p.cur; j < len(p.files); j++ {
		if !setRowPools(d, p.files[j], md) {
			continue
		}
		for k := p.cur; k < j; k++ {
			if !p.used[k] {
				p.notes = append(p.notes, fmt.Sprintf(
					"masterfile %d resolved no row before a later one did (give -masterfile oldest first)", k+1))
			}
		}
		p.cur, p.used[j] = j, true
		return
	}
}

// setRowPools sets d's pool data from mf when mf's pools reproduce d's
// logged derived moves under md's rolls, and reports whether they did.
func setRowPools(d *deriveEventsDeviation, mf MasterFileData, md encounter.MoveDraw) bool {
	quick, charged, poolForm, ok := movePoolsFor(mf, int16(d.PokemonID), int16(d.Form))
	fits := func(pool []int, roll, move int32) bool {
		return move == 0 || pool[encounter.IndexFor(roll, int32(len(pool)))] == int(move)
	}
	if !ok || !fits(quick, md.QuickRoll, d.DerivedMove1) || !fits(charged, md.ChargedRoll, d.DerivedMove2) {
		return false
	}
	d.QuickRoll, d.ChargedRoll = md.QuickRoll, md.ChargedRoll
	d.QuickPool, d.ChargedPool = len(quick), len(charged)
	d.PoolForm = &poolForm
	d.ObsQuickIdx, d.ObsChargedIdx = nil, nil
	if i := modPoolIndex(quick, d.ObservedMove1); i != modIdxNone {
		d.ObsQuickIdx = &i
	}
	if i := modPoolIndex(charged, d.ObservedMove2); i != modIdxNone {
		d.ObsChargedIdx = &i
	}
	return true
}

// modifierSightingFromRow is the learner's event for a sighting row.
func modifierSightingFromRow(s *deriveEventsSighting) modifierEvent {
	return modifierEvent{Unix: cmp.Or(s.EventTs, s.Ts), Cell: cellFromToken(s.Cell), PokemonID: s.PokemonID, Form: s.Form,
		Strong: s.Strong, Sighting: true, ObsQuickIdx: modIdxNone, ObsChargedIdx: modIdxNone}
}

// cellFromToken is the cell of a level-14 token, 0 for "" or an invalid one.
func cellFromToken(tok string) s2.CellID {
	if tok == "" {
		return 0
	}
	c := s2.CellIDFromToken(tok)
	if !c.IsValid() {
		return 0
	}
	return c
}

func dimStateFromLabel(s string) dimState {
	switch s {
	case "agree":
		return dimAgree
	case "disagree":
		return dimDisagree
	}
	return dimNoOpinion
}

// openReplayFile opens a plain or gzipped file for reading.
func openReplayFile(path string) (io.Reader, func(), error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, nil, err
	}
	if !strings.HasSuffix(path, ".gz") {
		return f, func() { _ = f.Close() }, nil
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return gz, func() { _ = gz.Close(); _ = f.Close() }, nil
}

// countReplayFile calls fn with each non-empty line of a plain or gzipped
// file (valid only during the call) and returns the bytes read.
func countReplayFile(path string, fn func(line []byte)) (int64, error) {
	in, closeFn, err := openReplayFile(path)
	if err != nil {
		return 0, err
	}
	defer closeFn()
	br := bufio.NewReaderSize(in, 1<<20)
	var n int64
	for {
		line, err := br.ReadBytes('\n')
		n += int64(len(line))
		if len(bytes.TrimSpace(line)) > 0 {
			fn(line)
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
	}
}

// eachReplayLine calls fn with each non-empty line among the first limit
// bytes of a plain or gzipped file, its line number and whether it is the
// last. fn returning errModReplayTruncated on the last line reports the file
// truncated; any other error stops the read.
func eachReplayLine(path string, limit int64, fn func(line []byte, n int, last bool) error) (truncated bool, err error) {
	in, closeFn, err := openReplayFile(path)
	if err != nil {
		return false, err
	}
	defer closeFn()
	br := bufio.NewReaderSize(io.LimitReader(in, limit), 1<<20)
	next := func() ([]byte, error) {
		line, err := br.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if err == io.EOF && len(line) == 0 {
			return nil, io.EOF
		}
		return line, nil
	}
	cur, err := next()
	for n := 1; err == nil; n++ {
		var ahead []byte
		ahead, err = next()
		if err != nil && err != io.EOF {
			return false, err
		}
		if len(bytes.TrimSpace(cur)) > 0 {
			switch ferr := fn(cur, n, err == io.EOF); {
			case ferr == errModReplayTruncated:
				return true, nil
			case ferr != nil:
				return false, ferr
			}
		}
		cur = ahead
	}
	if err == io.EOF {
		return false, nil
	}
	return false, err
}
