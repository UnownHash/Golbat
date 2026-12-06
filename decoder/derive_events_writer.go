package decoder

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// deriveEventsCellLevel is the S2 level of the only location a record
// carries. Level 14 (~1 km) matches how the game partitions regional spawn
// differences, so a regional effect is attributable to its cells. The cost:
// a shared events file reveals where encounters happened to about 1 km
// (the earlier level 10 was ~10 km).
const deriveEventsCellLevel = 14

const (
	deriveEventsFilePrefix = "derive-events-"
	deriveEventsSaltFile   = "derive-events.salt"
	deriveEventsDayLayout  = "2006-01-02"
	// deriveEventsQueueSize is the capacity of the writer's events channel.
	deriveEventsQueueSize = 65536
	// deriveEventsTraceQueueSize is the capacity of the learner trace channel.
	deriveEventsTraceQueueSize = 4096
	// deriveEventsOpenRetry is how long the writer drops lines after failing
	// to open the day's file before trying again.
	deriveEventsOpenRetry = time.Minute
)

// deriveEventsWriter owns the derivation events log: it appends one
// deviation row per check that disagreed on any dimension, and one summary
// row per (pokemon_id, form, strong, boosted, utc_offset) per bucket with
// per-dimension agreement counts — every check counts there, deviations
// included — and the bucket's first-sighting count. Files are dir/derive-events-YYYY-MM-DD.jsonl by UTC write date;
// a finished day is gzipped and files past retainDays are deleted.
//
// Everything but the background gzip runs on one goroutine (run, or a test
// calling handle/tick/close directly), so the writer's state takes no lock.
type deriveEventsWriter struct {
	dir        string
	bucket     time.Duration
	retainDays int
	// checks is "all" to write every check and sighting-to-learner row;
	// anything else writes deviations and checks whose published values
	// differ from the base derivation.
	checks string
	now    func() time.Time
	salt   []byte

	// events is drained by run; closing it makes run close the writer.
	events chan deriveEventCheck
	// traces carries the learner's trace rows; closed with events. A full
	// queue drops the row (traceDrops counts them).
	traces     chan *deriveEventsModifierRow
	traceDrops atomic.Int64
	traceDrop  util.DropReporter
	// eventsDrops counts events the full events queue dropped. With
	// traceDrops and linesLost it is reported in the bucket's writer-side
	// dropped row; reported* are the counts already written.
	eventsDrops                                       atomic.Int64
	linesLost                                         int // lines dropped, cumulative (droppedLines resets per outage)
	reportedEvents, reportedTraces, reportedLinesLost int64
	// submitMu orders submit against shutdown: submit sends under the read
	// lock and shutdown closes events under the write lock after setting
	// closed, so a send can never reach a closed channel.
	submitMu sync.RWMutex
	closed   bool
	done     chan struct{} // closed when run returns; nil if run was never started

	file *os.File
	buf  *bufio.Writer
	day  string // UTC date of file; "" when none is open

	bucketStart time.Time // zero when no bucket is open
	summaries   map[deriveEventsSummaryKey]*deriveEventsSummary

	// zones caches each deriveEventsCellLevel cell's location; locations
	// holds one per zone name, so cells in one zone share it
	// (time.LoadLocation returns a fresh copy of the zone table each call).
	// zones is cleared before an insert would take it past
	// deriveZoneCacheMax.
	zones     map[s2.CellID]*time.Location
	locations map[string]*time.Location

	// While the day's file cannot be opened or written, lines are dropped
	// and the open is retried at most once per deriveEventsOpenRetry, so a
	// missing or unwritable dir, or a full disk, logs once a minute, not
	// once per line.
	openRetryAt  time.Time // zero when not in an outage
	openFailures int       // failed opens and writes in the current outage
	droppedLines int       // lines dropped in the current outage
	buffered     int       // lines in buf not yet flushed to the file

	compressing sync.WaitGroup
}

type deriveEventsSummaryKey struct {
	PokemonID, Form int32
	Strong, Boosted bool
	UTCOffset       int32
}

type deriveEventsDimCount struct {
	OK int `json:"ok"`
	N  int `json:"n"`
}

// add counts one check: n when the dimension had an opinion, ok when it agreed.
func (c *deriveEventsDimCount) add(s dimState) {
	if s == dimNoOpinion {
		return
	}
	c.N++
	if s == dimAgree {
		c.OK++
	}
}

type deriveEventsSummary struct {
	Kind   string `json:"kind"`
	Bucket int64  `json:"bucket"`
	// BucketSeconds and BucketS are the same bucket length in seconds;
	// BucketS is the field every row carries (see deriveEventsDeviation).
	BucketSeconds int64 `json:"bucket_seconds"`
	BucketS       int64 `json:"bucket_s"`
	// FlushedAt is the unix time a summary was written early, when the
	// writer shut down with the bucket still open; zero (omitted) for a
	// bucket that ran its course. Replay orders such a summary at FlushedAt
	// rather than at the bucket's end, so buckets written after a restart
	// that shortened bucket_minutes do not replay before it. Bucket is the
	// bucket's start as the writer computed it (aligned to Go's zero time,
	// not the Unix epoch, so replay must not infer it).
	FlushedAt int64 `json:"flushed_at,omitempty"`
	PokemonID int32 `json:"pokemon_id"`
	Form      int32 `json:"form"`
	Strong    bool  `json:"strong"`
	Boosted   bool  `json:"boosted"`
	UTCOffset int32 `json:"utc_offset"`
	Checked   int   `json:"checked"`
	// Seen counts first sightings (new pokemon records) in the bucket,
	// encountered or not.
	Seen int `json:"seen"`

	IVs     deriveEventsDimCount `json:"ivs"`
	Level   deriveEventsDimCount `json:"level"`
	Size    deriveEventsDimCount `json:"size"`
	Quick   deriveEventsDimCount `json:"quick"`
	Charged deriveEventsDimCount `json:"charged"`
	// SizeRolls is [min, max] of the raw size roll, keyed by the OBSERVED
	// size class, over checks where size had an opinion and the IVs agreed.
	// When the IVs disagree the walk did not match the encounter, so its
	// roll is noise; one such roll would read as a size boundary moving.
	// Those checks still count in Size.
	SizeRolls map[string]*[2]float64 `json:"size_rolls"`
}

// deriveEventsPublished is what the record held before the encounter.
type deriveEventsPublished struct {
	IVs   bool  `json:"ivs"`
	Level int32 `json:"level"`
	Move1 int32 `json:"move_1"`
	Move2 int32 `json:"move_2"`
	Size  int32 `json:"size"`
}

// deriveEventsSighting is a first sighting sent to the learner (checks =
// "all"), with the deviation row's names for the shared fields.
type deriveEventsSighting struct {
	Kind string `json:"kind"`
	Ts   int64  `json:"ts"`
	// EventTs is the server time the learner was given (Ts is the map time,
	// clamped into the bucket); absent in older files.
	EventTs     int64  `json:"event_ts"`
	BucketS     int64  `json:"bucket_s"`
	BucketStart int64  `json:"bucket_start"`
	Zone        string `json:"zone"`
	Cell        string `json:"cell"`
	PokemonID   int32  `json:"pokemon_id"`
	Form        int32  `json:"form"`
	Strong      bool   `json:"strong"`
}

type deriveEventsDeviation struct {
	// Kind is "deviation" when a dimension disagreed, else "check".
	Kind string `json:"kind"`
	// Ts is the row's place in time order: EventTs clamped into the bucket
	// the check was counted in. A delayed check counted in a later bucket
	// gets that bucket's start, one stamped ahead of the writer's clock gets
	// the clock. Replay orders deviations by Ts and a summary at its
	// bucket's end, so a row never sorts before the summary of an earlier
	// bucket than its own.
	Ts int64 `json:"ts"`
	// EventTs is the check's own time.
	EventTs int64 `json:"event_ts"`
	// BucketS is the bucket length in seconds the row was written under
	// (summaries carry it too), so replay orders each row by its own bucket
	// when bucket_minutes changes between restarts. Absent in older files.
	BucketS int64 `json:"bucket_s"`
	// BucketStart is the start (unix seconds) of the bucket the check was
	// counted in, exactly as the writer computed it. Replay groups rows by
	// it instead of inferring an epoch-aligned start from Ts, which differs
	// whenever the bucket length does not divide the Unix epoch evenly
	// (Go truncates from its zero time). Absent in older files.
	BucketStart   int64                  `json:"bucket_start"`
	UTCOffset     int32                  `json:"utc_offset"`
	EncounterID   uint64                 `json:"encounter_id,string"` // exceeds 2^53; see derivationLogPayload
	PokemonID     int32                  `json:"pokemon_id"`
	Form          int32                  `json:"form"`
	Costume       int32                  `json:"costume"`
	Strong        bool                   `json:"strong"`
	Boosted       bool                   `json:"boosted"`
	Weather       int32                  `json:"weather"`
	Cell          string                 `json:"cell"`
	Zone          string                 `json:"zone"`     // IANA zone of the cell; "" with no cell
	SpawnID       string                 `json:"spawn_id"` // salted hash; a raw spawn id is a ~10 m S2 cell
	FirstSeen     uint32                 `json:"first_seen"`
	First         bool                   `json:"first"`
	Published     *deriveEventsPublished `json:"published,omitempty"`
	Account       string                 `json:"account"`
	Observed      derivedBranch          `json:"observed"`
	Derived       derivedBranch          `json:"derived"`
	Opposite      derivedBranch          `json:"opposite"`
	SizeRoll      float64                `json:"size_roll"`
	ObservedMove1 int32                  `json:"observed_move_1"`
	ObservedMove2 int32                  `json:"observed_move_2"`
	DerivedMove1  int32                  `json:"derived_move_1"`
	DerivedMove2  int32                  `json:"derived_move_2"`
	QuickRoll     int32                  `json:"quick_roll"`
	ChargedRoll   int32                  `json:"charged_roll"`
	QuickPool     int                    `json:"quick_pool"`                  // 0 = unresolved
	ChargedPool   int                    `json:"charged_pool"`                // 0 = unresolved
	PoolForm      *int16                 `json:"pool_form,omitempty"`         // pools' identity (movePoolsFor); absent = unresolved
	ObsQuickIdx   *int8                  `json:"obs_quick_index,omitempty"`   // -1 = not in pool; absent = none
	ObsChargedIdx *int8                  `json:"obs_charged_index,omitempty"` // -1 = not in pool; absent = none
	Move1InPool   bool                   `json:"move_1_in_pool"`
	Move2InPool   bool                   `json:"move_2_in_pool"`
	Agree         struct {
		IVs     string `json:"ivs"`
		Level   string `json:"level"`
		Size    string `json:"size"`
		Quick   string `json:"quick"`
		Charged string `json:"charged"`
	} `json:"agree"`
}

func (s dimState) label() string {
	switch s {
	case dimAgree:
		return "agree"
	case dimDisagree:
		return "disagree"
	default:
		return "none"
	}
}

// newDeriveEventsWriter creates dir if needed, loads or creates the account
// salt, deletes files past retention and gzips plain files left from earlier
// days. A bucket under one minute becomes 15 minutes and retainDays under
// one becomes 14. The day's file is opened on the first write.
func newDeriveEventsWriter(dir string, bucket time.Duration, retainDays int,
	now func() time.Time) (*deriveEventsWriter, error) {
	if bucket < time.Minute {
		bucket = 15 * time.Minute
	}
	if retainDays < 1 {
		retainDays = 14
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("derivation events dir: %w", err)
	}
	salt, err := loadDeriveEventsSalt(filepath.Join(dir, deriveEventsSaltFile))
	if err != nil {
		return nil, err
	}
	w := &deriveEventsWriter{
		dir: dir, bucket: bucket, retainDays: retainDays, now: now, salt: salt,
		events:    make(chan deriveEventCheck, deriveEventsQueueSize),
		traces:    make(chan *deriveEventsModifierRow, deriveEventsTraceQueueSize),
		summaries: make(map[deriveEventsSummaryKey]*deriveEventsSummary),
		zones:     make(map[s2.CellID]*time.Location),
		locations: make(map[string]*time.Location),
	}
	w.prune()
	w.removeGzipTemps()
	today := now().UTC().Format(deriveEventsDayLayout)
	for _, f := range w.listFiles() {
		if f.plain && f.day < today {
			w.compressAsync(f.path)
		}
	}
	return w, nil
}

// loadDeriveEventsSalt reads the hex salt at path, creating 16 random bytes
// there if the file does not exist.
func loadDeriveEventsSalt(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, fmt.Errorf("derivation events salt: %w", err)
		}
		if err := os.WriteFile(path, []byte(hex.EncodeToString(salt)+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("derivation events salt: %w", err)
		}
		return salt, nil
	}
	if err != nil {
		return nil, fmt.Errorf("derivation events salt: %w", err)
	}
	salt, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(salt) == 0 {
		return nil, fmt.Errorf("derivation events salt %s: not a hex string", path)
	}
	return salt, nil
}

// accountHash is the first 12 hex chars of sha256(salt ‖ username): stable
// per account within one dir, unlinkable to the username without the salt.
func (w *deriveEventsWriter) accountHash(username string) string {
	return w.saltedHash(username)
}

// spawnHash is accountHash's scheme over the decimal spawn id, "" for 0. A
// Golbat spawn id is an S2 level-20 cell id (~10 m), so the raw id would
// locate the encounter far more precisely than the record's level-14 cell.
func (w *deriveEventsWriter) spawnHash(id int64) string {
	if id == 0 {
		return ""
	}
	return w.saltedHash(strconv.FormatInt(id, 10))
}

// saltedHash is the first 12 hex chars of sha256(salt ‖ s), "" for "".
func (w *deriveEventsWriter) saltedHash(s string) string {
	if s == "" {
		return ""
	}
	h := sha256.New()
	h.Write(w.salt)
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// run handles events until the channel is closed, flushing an idle bucket
// once a minute, then closes the writer.
func (w *deriveEventsWriter) run() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	traces := w.traces
	for {
		select {
		case row, ok := <-traces:
			if !ok {
				traces = nil
				continue
			}
			w.handleTrace(row)
		case ev, ok := <-w.events:
			if !ok {
				// Write the trace rows queued so far (shutdown closes the
				// trace channel too, after refusing further submits).
				for drained := false; !drained; {
					select {
					case row, ok := <-w.traces:
						if !ok {
							drained = true
						} else {
							w.handleTrace(row)
						}
					default:
						drained = true
					}
				}
				if err := w.close(); err != nil {
					log.Warnf("[DERIVE_EVENTS] close: %v", err)
				}
				return
			}
			w.handle(ev)
		case <-ticker.C:
			w.tick()
		}
	}
}

// handle counts ev in its bucket's summary and, if it deviates, writes its
// deviation row; a sighting only counts in Seen. An event for a later bucket flushes the current one first;
// one for an earlier bucket (cross-goroutine skew) counts in the current one.
// One stamped after the writer's clock (a sighting's client or map time
// running ahead) is bucketed at the writer's clock, so it cannot flush the
// open bucket early or open one in the future.
func (w *deriveEventsWriter) handle(ev deriveEventCheck) {
	at := ev.Time
	if now := w.now(); at.After(now) {
		at = now
	}
	w.enterBucket(at)

	cell, zone, offset := w.locate(ev)
	key := deriveEventsSummaryKey{ev.PokemonID, ev.Form, ev.Strong, ev.Boosted, offset}
	s := w.summaries[key]
	if s == nil {
		s = &deriveEventsSummary{Kind: "summary", PokemonID: ev.PokemonID, Form: ev.Form,
			Strong: ev.Strong, Boosted: ev.Boosted, UTCOffset: offset,
			SizeRolls: make(map[string]*[2]float64)}
		w.summaries[key] = s
	}
	if ev.Sighting {
		s.Seen++
		if w.checks == "all" && ev.ToLearner {
			evTs := ev.LearnerUnix
			if evTs == 0 {
				evTs = ev.Time.Unix()
			}
			w.writeLine(&deriveEventsSighting{Kind: "sighting", Ts: w.rowTs(at), EventTs: evTs, BucketS: int64(w.bucket / time.Second),
				BucketStart: w.bucketStart.Unix(), Zone: zone, Cell: cell,
				PokemonID: ev.PokemonID, Form: ev.Form, Strong: ev.Strong})
		}
		return
	}
	s.Checked++
	s.IVs.add(ev.Agree.IVs)
	s.Level.add(ev.Agree.Level)
	s.Size.add(ev.Agree.Size)
	s.Quick.add(ev.Agree.Quick)
	s.Charged.add(ev.Agree.Charged)
	if ev.Agree.Size != dimNoOpinion && ev.Agree.IVs == dimAgree {
		class := strconv.Itoa(int(ev.Check.Observed.Size))
		roll := ev.Check.SizeRoll
		if r := s.SizeRolls[class]; r == nil {
			s.SizeRolls[class] = &[2]float64{roll, roll}
		} else {
			r[0], r[1] = min(r[0], roll), max(r[1], roll)
		}
	}

	if ev.Agree.Deviates() || w.checks == "all" || ev.publishedDiffers() {
		w.writeLine(w.deviationRow(ev, w.rowTs(at), cell, zone, offset))
	}
}

// enterBucket opens the bucket holding at (already capped at the clock),
// first flushing the current one when at is in a later one.
func (w *deriveEventsWriter) enterBucket(at time.Time) {
	b := at.UTC().Truncate(w.bucket)
	if !w.bucketStart.IsZero() && b.After(w.bucketStart) {
		w.flushBucket(false)
	}
	if w.bucketStart.IsZero() {
		w.bucketStart = b
	}
}

// handleTrace writes a learner trace row in the bucket of its time, capped
// at the clock like a check, with its bucket fields and an ordering ts
// clamped into the bucket.
func (w *deriveEventsWriter) handleTrace(row *deriveEventsModifierRow) {
	row.EventTs = row.Ts
	at := time.Unix(row.Ts, 0)
	if now := w.now(); at.After(now) {
		at = now
	}
	w.enterBucket(at)
	row.Ts = w.rowTs(at)
	row.BucketS, row.BucketStart = int64(w.bucket/time.Second), w.bucketStart.Unix()
	w.writeLine(row)
}

// rowTs is at (an event time capped at the clock) as a row's ordering time:
// a delayed check (before the open bucket) is counted in the open bucket, so
// its row starts there.
func (w *deriveEventsWriter) rowTs(at time.Time) int64 {
	if at.Before(w.bucketStart) {
		at = w.bucketStart
	}
	return at.Unix()
}

// deviationRow builds ev's deviation row; ts is its ordering time, inside the
// bucket ev was counted in (see deriveEventsDeviation.Ts).
func (w *deriveEventsWriter) deviationRow(ev deriveEventCheck, ts int64, cell, zone string, offset int32) *deriveEventsDeviation {
	c := ev.Check
	d := &deriveEventsDeviation{
		Ts: ts, EventTs: ev.Time.Unix(), BucketS: int64(w.bucket / time.Second), BucketStart: w.bucketStart.Unix(), UTCOffset: offset, EncounterID: ev.EncounterID,
		PokemonID: ev.PokemonID, Form: ev.Form, Costume: ev.Costume,
		Strong: ev.Strong, Boosted: ev.Boosted, Weather: ev.Weather, Cell: cell, Zone: zone, First: ev.First,
		SpawnID: w.spawnHash(ev.SpawnID), FirstSeen: ev.FirstSeen, Account: w.accountHash(ev.Account),
		Observed: newDerivedBranch(c.Observed), Derived: newDerivedBranch(c.Derived),
		Opposite: newDerivedBranch(c.Opposite), SizeRoll: c.SizeRoll,
		ObservedMove1: c.Move1, ObservedMove2: c.Move2,
		DerivedMove1: c.Moves.Move1, DerivedMove2: c.Moves.Move2,
		Move1InPool: deriveEventsInPool(c.Moves, c.Moves.QuickPool, c.Move1),
		Move2InPool: deriveEventsInPool(c.Moves, c.Moves.ChargedPool, c.Move2),
	}
	if c.Moves.Resolved {
		d.QuickRoll, d.ChargedRoll = c.Moves.QuickRoll, c.Moves.ChargedRoll
		d.QuickPool, d.ChargedPool = len(c.Moves.QuickPool), len(c.Moves.ChargedPool)
		pf := c.Moves.PoolForm
		d.PoolForm = &pf
		if i := modPoolIndex(c.Moves.QuickPool, c.Move1); i != modIdxNone {
			d.ObsQuickIdx = &i
		}
		if i := modPoolIndex(c.Moves.ChargedPool, c.Move2); i != modIdxNone {
			d.ObsChargedIdx = &i
		}
	}
	if ev.Agree.Deviates() {
		d.Kind = "deviation"
	} else {
		d.Kind = "check"
	}
	if pub := ev.Published; pub.Valid {
		d.Published = &deriveEventsPublished{IVs: pub.IVs, Level: pub.Level, Move1: pub.Move1, Move2: pub.Move2, Size: pub.Size}
	}
	d.Agree.IVs, d.Agree.Level, d.Agree.Size = ev.Agree.IVs.label(), ev.Agree.Level.label(), ev.Agree.Size.label()
	d.Agree.Quick, d.Agree.Charged = ev.Agree.Quick.label(), ev.Agree.Charged.label()
	return d
}

// deriveEventsInPool is false only on evidence: resolved pools and a
// reported move that is not in its pool.
func deriveEventsInPool(moves derivedMoveResult, pool []int, move int32) bool {
	return !moves.Resolved || move == 0 || moveInPool(pool, move)
}

// locate returns ev's deriveEventsCellLevel cell token, its IANA zone name and
// UTC offset in minutes. The cell is the parent of the server's level-15 map
// cell; lat/lon is used only when there is no valid cell id. With neither,
// the answer is ("", "", 0).
func (w *deriveEventsWriter) locate(ev deriveEventCheck) (string, string, int32) {
	cell := modifierCell(ev.CellID, ev.Lat, ev.Lon)
	if cell == 0 {
		return "", "", 0
	}
	loc, ok := w.zones[cell]
	if !ok {
		centre := s2.LatLngFromPoint(cell.Point())
		loc = w.location(tz.SearchTimezone(centre.Lat.Degrees(), centre.Lng.Degrees()))
		if len(w.zones) >= deriveZoneCacheMax {
			clear(w.zones)
		}
		w.zones[cell] = loc
	}
	_, offset := ev.Time.In(loc).Zone()
	return cell.ToToken(), loc.String(), int32(offset / 60)
}

// unknownZone is the UTC-offset location used when a cell's zone name is
// empty or does not load. Its name is "", so rows record zone "" (unknown),
// never a real UTC zone, as the learner's zone is "" when unknown.
var unknownZone = time.FixedZone("", 0)

// location returns the shared *time.Location for a zone name, unknownZone
// for "" or a name that does not load.
func (w *deriveEventsWriter) location(name string) *time.Location {
	if name == "" {
		return unknownZone
	}
	loc, ok := w.locations[name]
	if !ok {
		var err error
		if loc, err = time.LoadLocation(name); err != nil {
			loc = unknownZone
		}
		w.locations[name] = loc
	}
	return loc
}

// tick flushes the open bucket once the clock has passed its end, so an idle
// period still produces its summary.
func (w *deriveEventsWriter) tick() {
	if !w.bucketStart.IsZero() && !w.now().Before(w.bucketStart.Add(w.bucket)) {
		w.flushBucket(false)
	}
}

// flushBucket writes the open bucket's summaries (sorted by key, for stable
// output) and flushes the file buffer. early marks a shutdown flush of a
// bucket still open: its summaries carry flushed_at.
func (w *deriveEventsWriter) flushBucket(early bool) {
	w.writeDropRow()
	keys := make([]deriveEventsSummaryKey, 0, len(w.summaries))
	for k := range w.summaries {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b deriveEventsSummaryKey) int {
		return cmp.Or(cmp.Compare(a.PokemonID, b.PokemonID), cmp.Compare(a.Form, b.Form),
			boolCompare(a.Strong, b.Strong), boolCompare(a.Boosted, b.Boosted),
			cmp.Compare(a.UTCOffset, b.UTCOffset))
	})
	// A bucket whose end has passed is complete, however it came to be
	// flushed, so only one cut short is marked.
	now := w.now()
	early = early && now.Before(w.bucketStart.Add(w.bucket))
	for _, k := range keys {
		s := w.summaries[k]
		s.Bucket, s.BucketSeconds = w.bucketStart.Unix(), int64(w.bucket/time.Second)
		s.BucketS = s.BucketSeconds
		if early {
			s.FlushedAt = now.Unix()
		}
		w.writeLine(s)
	}
	clear(w.summaries)
	w.bucketStart = time.Time{}
	w.flushFile()
}

// writeDropRow writes the writer-side drops since the last row (events the
// full queue dropped, lines lost to a file outage, trace rows dropped) as a
// "dropped" row in the open bucket (opening one if none is), so a log that
// lost rows says so even with the learner off. The row's own file write can
// be lost too; a later row reports what is then pending.
func (w *deriveEventsWriter) writeDropRow() {
	ev, tr, ln := w.eventsDrops.Load(), w.traceDrops.Load(), int64(w.linesLost)
	if ev == w.reportedEvents && tr == w.reportedTraces && ln == w.reportedLinesLost {
		return
	}
	if w.bucketStart.IsZero() {
		w.enterBucket(w.now())
	}
	row := &deriveEventsModifierRow{Kind: "modifier", Ts: w.bucketStart.Unix(), EventTs: w.now().Unix(), Event: "dropped",
		BucketS: int64(w.bucket / time.Second), BucketStart: w.bucketStart.Unix(),
		EventsDropped: ev - w.reportedEvents, TraceDropped: tr - w.reportedTraces,
		LinesDropped: ln - w.reportedLinesLost}
	w.reportedEvents, w.reportedTraces, w.reportedLinesLost = ev, tr, ln
	w.writeLine(row)
}

// flushFile writes the buffered lines to the file. On an error it gives
// the file up (see writeFailed).
func (w *deriveEventsWriter) flushFile() {
	if w.buf == nil {
		return
	}
	if err := w.buf.Flush(); err != nil {
		w.writeFailed(err)
		return
	}
	w.buffered = 0
}

// writeFailed handles a write or flush error. bufio errors are sticky, so
// the buffer could never write again: the file is closed, its unflushed
// lines are counted as dropped and the day's file is reopened after
// deriveEventsOpenRetry, as for a failed open, so a transient error such as
// ENOSPC recovers. A line cut short by the error stays in the file; the
// reader skips undecodable lines.
func (w *deriveEventsWriter) writeFailed(err error) {
	name := w.file.Name()
	w.droppedLines += w.buffered
	w.linesLost += w.buffered
	_ = w.closeFile() // fails with the same sticky error; the fd is still released
	w.openFailures++
	w.openRetryAt = w.now().Add(deriveEventsOpenRetry)
	log.Warnf("[DERIVE_EVENTS] write %s: %v (%d lines dropped so far; reopening in %s)",
		name, err, w.droppedLines, deriveEventsOpenRetry)
}

func boolCompare(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}

// close flushes the open bucket and closes the file. Safe to call again.
func (w *deriveEventsWriter) close() error {
	w.flushBucket(true)
	return w.closeFile()
}

func (w *deriveEventsWriter) closeFile() error {
	if w.file == nil {
		return nil
	}
	err := errors.Join(w.buf.Flush(), w.file.Close())
	w.file, w.buf, w.day, w.buffered = nil, nil, "", 0
	return err
}

// writeLine appends v as one JSON line to the file for the current UTC date,
// rolling over to a new day's file first if the date has changed.
func (w *deriveEventsWriter) writeLine(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		log.Warnf("[DERIVE_EVENTS] marshal: %v", err)
		return
	}
	today := w.now().UTC().Format(deriveEventsDayLayout)
	if w.day != today {
		if !w.openRetryAt.IsZero() && w.now().Before(w.openRetryAt) {
			w.droppedLines++
			w.linesLost++
			return
		}
		w.rollover(today)
	}
	if w.buf == nil {
		w.droppedLines++
		w.linesLost++
		return
	}
	w.buffered++
	if _, err := w.buf.Write(append(data, '\n')); err != nil {
		w.writeFailed(err)
	}
}

// rollover closes the previous day's file, gzips it in the background,
// applies retention and opens today's file for append.
func (w *deriveEventsWriter) rollover(today string) {
	if w.file != nil {
		prev := w.file.Name()
		if err := w.closeFile(); err != nil {
			log.Warnf("[DERIVE_EVENTS] close %s: %v", prev, err)
		}
		w.compressAsync(prev)
		w.prune()
	}
	path := filepath.Join(w.dir, deriveEventsFilePrefix+today+".jsonl")
	// MkdirAll again so a dir deleted or remounted after startup recovers.
	err := os.MkdirAll(w.dir, 0o755)
	var f *os.File
	if err == nil {
		f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	}
	if err != nil {
		w.openFailures++
		w.openRetryAt = w.now().Add(deriveEventsOpenRetry)
		log.Warnf("[DERIVE_EVENTS] open %s: %v (%d lines dropped so far; retrying in %s)",
			path, err, w.droppedLines, deriveEventsOpenRetry)
		return
	}
	if !w.openRetryAt.IsZero() {
		log.Infof("[DERIVE_EVENTS] opened %s after %d failed attempts; %d lines dropped",
			path, w.openFailures, w.droppedLines)
		w.openRetryAt, w.openFailures, w.droppedLines = time.Time{}, 0, 0
	}
	w.file, w.buf, w.day = f, bufio.NewWriter(f), today
}

type deriveEventsFile struct {
	path, day string
	plain     bool
}

// listFiles returns the dir's dated event files; anything else is ignored.
func (w *deriveEventsWriter) listFiles() []deriveEventsFile {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		log.Warnf("[DERIVE_EVENTS] list %s: %v", w.dir, err)
		return nil
	}
	var files []deriveEventsFile
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), deriveEventsFilePrefix)
		if !ok || e.IsDir() {
			continue
		}
		day, plain := strings.CutSuffix(rest, ".jsonl")
		if !plain {
			if day, ok = strings.CutSuffix(rest, ".jsonl.gz"); !ok {
				continue
			}
		}
		if _, err := time.Parse(deriveEventsDayLayout, day); err != nil {
			continue
		}
		files = append(files, deriveEventsFile{filepath.Join(w.dir, e.Name()), day, plain})
	}
	return files
}

// removeGzipTemps deletes the .gz.tmp files a gzip interrupted by a crash
// left behind. The plain file is removed only after its gzip is complete,
// so it is still there and is recompressed.
func (w *deriveEventsWriter) removeGzipTemps() {
	temps, err := filepath.Glob(filepath.Join(w.dir, deriveEventsFilePrefix+"*.gz.tmp"))
	if err != nil {
		log.Warnf("[DERIVE_EVENTS] list %s: %v", w.dir, err)
		return
	}
	for _, p := range temps {
		if err := os.Remove(p); err != nil {
			log.Warnf("[DERIVE_EVENTS] remove %s: %v", p, err)
		}
	}
}

// prune deletes event files dated more than retainDays before today.
func (w *deriveEventsWriter) prune() {
	cutoff := w.now().UTC().AddDate(0, 0, -w.retainDays).Format(deriveEventsDayLayout)
	for _, f := range w.listFiles() {
		if f.day < cutoff {
			if err := os.Remove(f.path); err != nil {
				log.Warnf("[DERIVE_EVENTS] remove %s: %v", f.path, err)
			}
		}
	}
}

func (w *deriveEventsWriter) compressAsync(path string) {
	w.compressing.Add(1)
	go func() {
		defer w.compressing.Done()
		if err := gzipDeriveEventsFile(path); err != nil {
			log.Warnf("[DERIVE_EVENTS] gzip %s: %v", path, err)
		}
	}()
}

// waitCompress waits for background gzips to finish (tests).
func (w *deriveEventsWriter) waitCompress() { w.compressing.Wait() }

// gzipDeriveEventsFile writes path+".gz" via a temporary file and rename, and
// removes path only once the gzip is complete.
func gzipDeriveEventsFile(path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }() // read-only; nothing to lose
	tmp := path + ".gz.tmp"
	dst, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(dst)
	_, err = io.Copy(zw, src)
	if err = errors.Join(err, zw.Close(), dst.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Remove(path)
}

// derivationEventsWriter is the process-wide writer; nil means the log is
// disabled. It is set once by InitDerivationEvents at startup, before any
// encounter is decoded, and not written afterwards.
var derivationEventsWriter *deriveEventsWriter

var deriveEventsDrops util.DropReporter

// InitDerivationEvents starts the derivation events log if
// config.Config.DerivationEvents.Enabled. It is a no-op when disabled; on
// error it returns it (the caller logs) and leaves the log disabled — a bad events dir must not
// stop Golbat.
func InitDerivationEvents() error {
	cfg := config.Config.DerivationEvents
	if !cfg.Enabled {
		return nil
	}
	w, err := newDeriveEventsWriter(cfg.Dir, time.Duration(cfg.BucketMinutes)*time.Minute,
		cfg.RetainDays, time.Now)
	if err != nil {
		return err
	}
	w.checks = cfg.Checks
	w.start()
	derivationEventsWriter = w
	log.Infof("[DERIVE_EVENTS] writing to %s", cfg.Dir)
	return nil
}

// FlushDerivationEvents stops accepting events, waits for the writer to
// drain its queue, write the open bucket and close its file. It is a no-op
// when the log is disabled, and safe to call twice.
func FlushDerivationEvents() {
	if w := derivationEventsWriter; w != nil {
		w.shutdown()
	}
}

// wantsDeriveEventCheck reports whether an encounter's events check record
// has a consumer: the events log takes every check, the modifier learner a
// spawn's first encounter only (firstEncounter is false with the learner
// off).
func wantsDeriveEventCheck(firstEncounter bool) bool {
	return derivationEventsWriter != nil || firstEncounter
}

// submitDerivationEvent hands ev to the writer without ever blocking the
// decode path. It is a no-op when the log is disabled or shutting down; a
// full queue drops the event, reported at most once a second.
func submitDerivationEvent(ev deriveEventCheck) {
	if w := derivationEventsWriter; w != nil {
		w.submit(ev)
	}
}

// start runs the writer's loop on its own goroutine.
func (w *deriveEventsWriter) start() {
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		w.run()
	}()
}

// submit queues ev without blocking; see submitDerivationEvent.
func (w *deriveEventsWriter) submit(ev deriveEventCheck) {
	w.submitMu.RLock()
	defer w.submitMu.RUnlock()
	if w.closed {
		return
	}
	select {
	case w.events <- ev:
	default:
		w.eventsDrops.Add(1)
		deriveEventsDrops.Report(func(dropped int64) {
			log.Warnf("[DERIVE_EVENTS] dropped %d events (queue full)", dropped)
		})
	}
}

// submitTrace queues a learner trace row without ever blocking the learner;
// a full queue (or a closed writer) drops it, counted in traceDrops and
// reported at most once a second.
func (w *deriveEventsWriter) submitTrace(row *deriveEventsModifierRow) {
	w.submitMu.RLock()
	defer w.submitMu.RUnlock()
	if w.closed {
		w.traceDrops.Add(1)
		return
	}
	select {
	case w.traces <- row:
	default:
		w.traceDrops.Add(1)
		w.traceDrop.Report(func(dropped int64) {
			log.Warnf("[DERIVE_EVENTS] dropped %d learner trace rows (queue full)", dropped)
		})
	}
}

// shutdown refuses further submits, closes the channels (making run drain
// and close the writer) and waits for run to finish. Idempotent.
func (w *deriveEventsWriter) shutdown() {
	w.submitMu.Lock()
	if !w.closed {
		w.closed = true
		close(w.events)
		close(w.traces)
	}
	w.submitMu.Unlock()
	if w.done != nil {
		<-w.done
	}
}
