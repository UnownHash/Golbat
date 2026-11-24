package decoder

import (
	"bufio"
	"cmp"
	"compress/gzip"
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

	"golbat/tz"
)

// ModifierReplayOptions are the what-if settings of a replay. A zero
// threshold is the log's start row's, else the default; From and To (zero =
// unbounded) bound the event time of the rows used, From inclusive, To
// exclusive.
type ModifierReplayOptions struct {
	Start, Confirm int
	Window, Unseen time.Duration
	From, To       time.Time
}

// ModifierReplayResult is a replay's output. Rows are the learner's trace
// rows in the events log's own format (kind "modifier"; state rows are not
// replayed). Compared counts replayed transitions matched to a logged one,
// Mismatched the replayed and logged transitions left unmatched.
type ModifierReplayResult struct {
	Rows       []json.RawMessage
	Incomplete []string
	Compared   int
	Mismatched int
}

// modReplayTolerance is how far apart in event time a replayed transition and
// its logged twin may be.
const modReplayTolerance = 60

// modReplayCompared are the events compared: the learner's transitions.
var modReplayCompared = []string{"candidate", "confirmed", "ended", "zone_wide_on", "zone_wide_off",
	"paused", "unpaused"}

// modReplayStart is a start row: the learner (re)started at unix.
type modReplayStart struct {
	unix   int64
	params *deriveEventsModParams
}

// modReplayInput is one row the replay feeds, with its time order.
type modReplayInput struct {
	unix int64
	ev   modifierEvent
	zone string
}

// ReplayModifierLog runs the real learner over the derivation events log in
// files (plain or .gz; processed in name order) and returns its trace. Check
// and deviation rows that are first encounters, and sighting rows, become
// learner events in event-time order; the learner is swept at each whole
// minute of event time crossed, as the live worker sweeps each minute. With
// compare, each replayed transition is matched to a logged one.
func ReplayModifierLog(files []string, opt ModifierReplayOptions, compare bool) (*ModifierReplayResult, error) {
	files = slices.Clone(files)
	slices.Sort(files)

	var inputs []modReplayInput
	var logged []*deriveEventsModifierRow
	var starts []modReplayStart
	var maxTs, lastEnded int64
	haveCheck, dropped, writerDropped := false, false, false
	var truncated []string
	for _, f := range files {
		rows, err := readReplayFile(f)
		if err != nil {
			return nil, err
		}
		for i, line := range rows {
			if !json.Valid(line) {
				if i == len(rows)-1 {
					truncated = append(truncated, "truncated line in "+filepath.Base(f))
					break
				}
				return nil, fmt.Errorf("%s: line %d: malformed JSON", f, i+1)
			}
			var head struct {
				Kind string `json:"kind"`
			}
			if err := json.Unmarshal(line, &head); err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			switch head.Kind {
			case "check", "deviation":
				var d deriveEventsDeviation
				if err := json.Unmarshal(line, &d); err != nil {
					return nil, fmt.Errorf("%s: %w", f, err)
				}
				haveCheck = haveCheck || head.Kind == "check"
				if d.First && modReplayInRange(d.EventTs, opt) {
					inputs = append(inputs, modReplayInput{d.EventTs, modifierEventFromRow(&d), d.Zone})
				}
			case "sighting":
				var s deriveEventsSighting
				if err := json.Unmarshal(line, &s); err != nil {
					return nil, fmt.Errorf("%s: %w", f, err)
				}
				if s.EventTs == 0 {
					s.EventTs = s.Ts
				}
				if modReplayInRange(s.EventTs, opt) {
					inputs = append(inputs, modReplayInput{s.EventTs, modifierSightingFromRow(&s), s.Zone})
				}
			case "modifier":
				var m deriveEventsModifierRow
				if err := json.Unmarshal(line, &m); err != nil {
					return nil, fmt.Errorf("%s: %w", f, err)
				}
				if m.EventTs == 0 {
					m.EventTs = m.Ts
				}
				switch m.Event {
				case "start":
					if m.Params != nil {
						starts = append(starts, modReplayStart{m.EventTs, m.Params})
					}
				case "dropped":
					dropped = dropped || m.Dropped > 0
					writerDropped = writerDropped || m.EventsDropped > 0 || m.LinesDropped > 0 || m.TraceDropped > 0
				case "ended":
					if opt.To.IsZero() || m.EventTs < opt.To.Unix() {
						lastEnded = max(lastEnded, m.EventTs)
					}
				}
				if modReplayInRange(m.EventTs, opt) {
					maxTs = max(maxTs, m.EventTs)
					logged = append(logged, &m)
				}
			}
		}
	}
	slices.SortStableFunc(inputs, func(a, b modReplayInput) int {
		switch {
		case a.unix < b.unix:
			return -1
		case a.unix > b.unix:
			return 1
		}
		return 0
	})
	// The live learner is in memory: every start row is a restart with an
	// empty learner. Rows before the first start row were fed to a learner
	// the log does not show, so they are used only with no start row at all.
	slices.SortStableFunc(starts, func(a, b modReplayStart) int { return cmp.Compare(a.unix, b.unix) })
	if len(starts) > 0 {
		inputs = slices.DeleteFunc(inputs, func(in modReplayInput) bool { return in.unix < starts[0].unix })
	}

	res := &ModifierReplayResult{}
	var params *deriveEventsModParams
	if len(starts) > 0 {
		params = starts[0].params
	}
	if params == nil {
		res.Incomplete = append(res.Incomplete, "no start row")
	}
	checks := ""
	if params != nil {
		checks = params.Checks
	}
	if (params == nil && !haveCheck) || (params != nil && checks != "all") {
		res.Incomplete = append(res.Incomplete, "checks=deviations: agreements missing")
	}
	if dropped {
		res.Incomplete = append(res.Incomplete, "learner dropped")
	}
	if writerDropped {
		res.Incomplete = append(res.Incomplete, "events log dropped")
	}
	res.Incomplete = append(res.Incomplete, truncated...)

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

	// The learner at the first input uses the latest start row at or before
	// it; later in-range start rows restart it.
	var restarts []modReplayStart
	var cur *deriveEventsModParams
	if len(inputs) > 0 {
		cur = params
		for _, st := range starts {
			switch {
			case st.unix <= inputs[0].unix:
				cur = st.params
			case modReplayInRange(st.unix, opt):
				restarts = append(restarts, st)
			}
		}
	}
	p := paramsFor(cur)
	r := &modReplay{l: newModifierLearner(p), res: res, cells: make(map[s2.CellID]struct{})}
	r.l.tracing = true
	if len(inputs) > 0 {
		r.add(modifierParamsRow(p, checks, inputs[0].unix))
		r.next = (inputs[0].unix/60 + 1) * 60
	}
	for _, in := range inputs {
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
	if len(inputs) > 0 {
		// A modifier's end is stamped with its last-seen time, and the live
		// worker swept at least until it had been unseen long enough, so
		// sweep as far as the last logged end implies (never further than
		// that evidence), and at least over the logged rows' time. Never
		// past To.
		horizon := maxTs
		if lastEnded > 0 {
			horizon = max(horizon, lastEnded+int64(max(p.Unseen, p.Window)/time.Second)+60)
		}
		horizon = (horizon + 59) / 60 * 60
		if !opt.To.IsZero() {
			horizon = min(horizon, opt.To.Unix())
		}
		r.sweepTo(horizon)
	}
	if compare {
		res.Compared, res.Mismatched = compareModifierRows(res.Rows, logged)
	}
	return res, nil
}

func modReplayInRange(unix int64, opt ModifierReplayOptions) bool {
	t := time.Unix(unix, 0)
	return (opt.From.IsZero() || !t.Before(opt.From)) && (opt.To.IsZero() || t.Before(opt.To))
}

// modReplay is a replay's learner and its bookkeeping.
type modReplay struct {
	l     *modifierLearner
	res   *ModifierReplayResult
	next  int64 // next whole minute to sweep at
	cells map[s2.CellID]struct{}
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
	data, err := json.Marshal(row)
	if err != nil {
		return // plain structs: cannot fail
	}
	r.res.Rows = append(r.res.Rows, data)
}

// compareModifierRows matches each replayed transition to an unused logged
// one with the same id and event within modReplayTolerance of event time. It
// returns the matches and the replayed and logged transitions left over.
func compareModifierRows(replayed []json.RawMessage, logged []*deriveEventsModifierRow) (compared, mismatched int) {
	used := make([]bool, len(logged))
	for _, raw := range replayed {
		var row deriveEventsModifierRow
		if json.Unmarshal(raw, &row) != nil || !slices.Contains(modReplayCompared, row.Event) {
			continue
		}
		best, bestD := -1, int64(math.MaxInt64)
		for i, l := range logged {
			if used[i] || l.Event != row.Event || l.ID != row.ID {
				continue
			}
			if d := max(l.EventTs-row.EventTs, row.EventTs-l.EventTs); d <= modReplayTolerance && d < bestD {
				best, bestD = i, d
			}
		}
		if best < 0 {
			mismatched++
			continue
		}
		used[best] = true
		compared++
	}
	for i, l := range logged {
		if !used[i] && slices.Contains(modReplayCompared, l.Event) {
			mismatched++
		}
	}
	return compared, mismatched
}

// modifierEventFromRow is the learner's event for a check or deviation row,
// the inverse of how newModifierEvent reads the check the row was made from.
func modifierEventFromRow(d *deriveEventsDeviation) modifierEvent {
	obsSize := uint8(0)
	if s := d.Observed.Size; s >= 1 && s <= 5 {
		obsSize = uint8(s)
	}
	delta := d.Observed.Level - d.Derived.Level
	return modifierEvent{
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

// modifierSightingFromRow is the learner's event for a sighting row.
func modifierSightingFromRow(s *deriveEventsSighting) modifierEvent {
	return modifierEvent{Unix: cmp.Or(s.EventTs, s.Ts), Cell: cellFromToken(s.Cell), PokemonID: s.PokemonID, Form: s.Form,
		Strong: s.Strong, Sighting: true}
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

// readReplayFile returns the non-empty lines of a plain or gzipped file.
func readReplayFile(path string) ([][]byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var in io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		defer func() { _ = gz.Close() }()
		in = gz
	}
	br := bufio.NewReaderSize(in, 1<<20)
	var out [][]byte
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			out = append(out, line)
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
}
