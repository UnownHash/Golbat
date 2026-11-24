# Derivation Modifiers Diagnostics Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** With `[derivation_events]` on, the log lets us verify after an event what the learner decided and which published values were wrong, and re-run the learner's own code on the same input to evaluate new rules.

**Architecture:** Three additions to the events log, all written by the existing writer goroutine: richer check rows (`first`, `zone`, `published`, optional agreements and learner sightings), a learner trace (kind `modifier`) fed from the learner goroutine through its own non-blocking queue, and two readers: `tools/modreplay` (Go, drives the real learner) and `eventreplay.py verify` (report).

**Tech Stack:** Go 1.27 (`-tags go_json`), `github.com/golang/geo/s2`, Python 3.

**Spec:** `docs/design/2026-11-17-derivation-modifiers-live-design.md` §12 (binding).

## Global Constraints

- Both features stay opt-in; with `[derivation_events]` off nothing new runs anywhere; with the learner off no trace rows exist.
- Decode path: no new channel, send, map or allocation; only copying record fields into the `deriveEventCheck` already built. `modifierEvent` unchanged (pointer-free, ≤ 64 bytes). `TestDerivationAdjustNoAllocs` keeps passing.
- Learner: with tracing off, no trace work (one bool branch per would-be row). Trace sends never block the learner (drop and count via `util.DropReporter`).
- Privacy unchanged: cells are level-14 tokens, account and spawn id salted hashes; trace rows carry no account, spawn or encounter id.
- Existing readers keep working: `eventreplay.py`'s current modes ignore row kinds `check`, `sighting`, `modifier`; the golden file's existing rows are unchanged except added fields.
- `checks` config: `"deviations"` (default) or `"all"`; any other value is a config error at startup.
- Build/test: `go test -tags go_json ./...`, `make lint` (Docker `golang:1.27`, `golangci/golangci-lint:latest`), Python `python3 -m unittest discover -s tools -p 'test_*.py'`. Disk is tight: no large fixtures; tests generate input in memory or under `t.TempDir()`.

## Review Focus

- An agreement on a record whose published level was the event's (+5) while the encounter shows base must produce a row in `deviations` mode (that is the wrong-value evidence) — Task 1 test `TestEventsPublishedDiffWritten`.
- A record first seen by this encounter message (new record) has nothing published: no `published` field — Task 1 test `TestEventsPublishedAbsentForNewRecord`.
- Replay of a log with learner drops or `checks = "deviations"` must say its input is incomplete instead of silently diverging — Task 3 test `TestModReplayWarnsIncomplete`.
- A trace queue full under an exclusion storm must not stall the learner — Task 2 test `TestTraceQueueFullDrops`.
- A verify report on a log without trace rows (learner off) still reports nothing wrong and says no trace was found — Task 4 test `test_verify_without_trace`.

---

### Task 1: Check rows — `first`, `zone`, `published`, agreements and sightings

**Files:**
- Modify: `config/config.go` (`derivationEvents.Checks string koanf:"checks"`), `config/reader.go` (default `"deviations"`, validation), `config.toml.example` (`[derivation_events]` text: `checks`, volume note: about 1 KB of JSON per check before the daily gzip).
- Modify: `decoder/derive_events.go` (`deriveEventCheck`), `decoder/pokemon_decode.go` (`addEncounterPokemon` ~2066), `decoder/pokemon_state.go` (~153), `decoder/derive_modifiers_runtime.go` (`submitDerivationModifierSighting` returns bool), `decoder/derive_events_writer.go` (rows, `zone`).
- Modify: `tools/eventreplay.py` (skip new kinds), `tools/testdata/derive-events-golden.jsonl` (added fields).
- Test: `decoder/derive_events_writer_test.go`, `decoder/derive_events_test.go`, `decoder/pokemon_decode_test.go` (or the existing encounter-gate test file), `tools/test_eventreplay.py`.

**Interfaces:**
- Produces:
  - `type publishedValues struct { Valid, IVs bool; Level, Move1, Move2, Size int32 }` (0 = absent) in `derive_events.go`; `deriveEventCheck` gains `First bool`, `Published publishedValues`, `ToLearner bool` (sightings: the learner was sent it).
  - `func (p *Pokemon) publishedBefore() publishedValues` — the record's IV presence, level, moves, size as they stand.
  - `deriveEventsDeviation` gains `Zone string json:"zone"`, `First bool json:"first"`, `Published *deriveEventsPublished json:"published,omitempty"` with `deriveEventsPublished{IVs bool json:"ivs"; Level, Move1, Move2, Size int32 json:"level","move_1","move_2","size"}`. Kind is `"deviation"` when `Agree.Deviates()`, else `"check"`.
  - `type deriveEventsSighting struct { Kind "sighting"; Ts, BucketS, BucketStart int64; Zone, Cell string; PokemonID, Form int32; Strong bool }` with the deviation row's JSON names.
  - `func submitDerivationModifierSighting(p *Pokemon, now int64) bool` (true when sent).
  - `deriveEventsWriter.checks` mode; `locate` returns the zone name too: `func (w *deriveEventsWriter) locate(ev deriveEventCheck) (cell string, zone string, offset int32)`.

- [ ] **Step 1: Write failing tests**
  - `TestEventsCheckRowsAll`: writer in `"all"` mode, one agreeing check → one row `kind:"check"` with `zone` set (e.g. a cell in `Europe/London` gives `"Europe/London"`) and `first` copied from the event.
  - `TestEventsCheckRowsDeviationsMode`: same check in `"deviations"` mode → no row; summary counts unchanged.
  - `TestEventsPublishedDiffWritten`: `"deviations"` mode, agreeing check with `Published{Valid:true, IVs:true, Level: derived+5, …}` → one `check` row whose `published.level` is derived+5; with `Published` equal to the base derivation in every dimension → no row.
  - `TestEventsPublishedWithheldWritten`: agreeing check, `Published{Valid:true, IVs:false}` while derived IVs exist → row written (withheld counts as differing).
  - `TestEventsPublishedAbsentForNewRecord`: encounter of a record with `newRecord` true → `Published.Valid` false → no `published` field in the row.
  - `TestEncounterFirstAndPublished` (decode test): a record saved with derived level 20, then its first encounter: the event built has `First` true and `Published.Level` 20; a second encounter has `First` false and `Published.Valid` false. With the learner off and the log on, `First` is still computed.
  - `TestEventsSightingRow`: `"all"` mode, sighting with `ToLearner` true → one `sighting` row; `ToLearner` false or `"deviations"` mode → none; `seen` counted either way.
  - `TestConfigDerivationEventsChecks`: `checks = "bogus"` fails config validation; absent → `"deviations"`.
  - Python `test_new_kinds_ignored`: a file with `check`, `sighting`, `modifier` rows replays to the same transitions as without them.
- [ ] **Step 2: Run them; they fail** (`go test -tags go_json ./decoder/ ./config/ -run 'Events|Encounter|Config'`; Python as above).
- [ ] **Step 3: Implement.**
  - Compute the first-encounter gate when `derivationEventsWriter != nil || derivationModifierLearnerOn`; submit to the learner only when the learner is on (unchanged behaviour). Capture `publishedBefore()` right after the gate, before the setters, only when the record is not new and the gate is true.
  - "Differs from base": IVs absent while `Check.Derived` has IVs, or level, a reported move slot, or size (when size has an opinion) not equal to `Check.Derived`/`Check.Moves`. Absent published moves or size where the derivation has a value count as differing.
  - Sighting: call the learner submit first, then pass its result as `ToLearner` to the writer's sighting.
- [ ] **Step 4: Run tests, gofmt, lint; pass.** Update the golden file (added fields only) and `config.toml.example`.
- [ ] **Step 5: Commit** `feat(decoder): events log rows carry first, zone, published values; optional agreements`.

### Task 2: Learner trace

**Files:**
- Create: `decoder/derive_modifiers_trace.go` (trace kinds, learner hooks' record type, row building), `decoder/derive_modifiers_trace_test.go`.
- Modify: `decoder/derive_modifiers.go`, `_record.go`, `_cover.go`, `_size.go` (hook calls), `decoder/derive_modifiers_runtime.go` (drain trace after each feed/sweep, start row, per-bucket state, drops), `decoder/derive_events_writer.go` (trace queue and rows; per-bucket `state` flush), `api.md` (none: API unchanged), `config.toml.example` (one line: trace written when both are on).

**Interfaces:**
- Consumes: Task 1's `locate` (not needed for trace; zone is the modifier's).
- Produces:
  - `type modTraceKind uint8` with `modTraceCandidate, modTraceConfirmed, modTraceEnded, modTraceZoneOn, modTraceZoneOff, modTracePaused, modTraceUnpaused, modTraceExcluded, modTraceReadmitted, modTraceOverflow, modTraceInterval`; `String()` gives the row's `event` value: `candidate, confirmed, ended, zone_wide_on, zone_wide_off, paused, unpaused, excluded, readmitted, overflow, interval`.
  - `type modTrace struct { Kind modTraceKind; Mod *derivationModifier; Unix int64; Cell s2.CellID; Verdict modVerdict; Lost string }` — learner-side; appended only when `l.tracing`.
  - `modVerdict` gains `fresh, match, cells int` (filled by `judge`, no extra pass).
  - `func (l *modifierLearner) takeTrace() []modTrace` (returns and resets; slice reused).
  - `derivationModifier` gains `SightingsApplied int` (a first sighting in a cell it `Covers` while confirmed and not paused; evidence-only, not versioned).
  - Writer: `func (w *deriveEventsWriter) submitTrace(row *deriveEventsModifierRow)` — non-blocking on `traces chan *deriveEventsModifierRow` (capacity 4096), drops reported by a `util.DropReporter`.
  - `type deriveEventsModifierRow struct` with JSON: `kind:"modifier"`, `ts`, `bucket_s`, `bucket_start`, `event`, `id` (`apiModifierID`), `type`, `scope` (`pokemon_id`, `form`, `strong`, or `all_strong`), `effect` (`apiModifierEffect`), `zone`, `status`, `zone_wide`, `paused`, `cell` (token, omitempty), `reason` (ended: end reason; zone_wide_off: lost reason; omitempty), `interval` (`lo`, `hi`, omitempty), `verdict` (`fresh`, `match`, `cells`, `span_km`, omitempty), `observations`, `contradictions`, `excluded` (count), `sightings_applied`, `params` (`start`, `confirm`, `window_s`, `unseen_s`; `start` row only), `dropped` (`dropped` row only).
  - Events: `start` (learner start), the eleven kinds above, `state` (per bucket per active modifier), `dropped` (per bucket, learner-queue drops since the last).

- [ ] **Step 1: Write failing tests** (pure learner with `tracing` on, fed synthetic events like the existing tests):
  - `TestTraceLifecycle`: a zone-wide +5 confirms, pauses after two base checks, unpauses on a match, ends → kinds in order `candidate, zone_wide_on, confirmed, paused, unpaused, zone_wide_off, ended`, the `zone_wide_on` verdict's `cells` ≥ 8 and `fresh` ≥ 10.
  - `TestTraceExcludeReadmit`: base check in cell D → `excluded` with cell D; a match in D → `readmitted` with D; an overflow test case → `overflow`.
  - `TestTraceSizeInterval`: an accepted roll that narrows a boundary → `interval` with the new lo/hi.
  - `TestTraceOffCostsNothing`: `tracing` false → `takeTrace()` empty after a full lifecycle, and `testing.AllocsPerRun` of a steady-state feed (an agreement on an existing record) is 0.
  - `TestTraceSightingsApplied`: two sightings in a covered cell, one in an excluded cell, one while paused → `SightingsApplied` 2.
  - Runtime/writer: `TestTraceRowsWritten`: runtime with a writer in a temp dir; a confirm writes `start` then rows with `id` equal to `apiModifierID`; a bucket flush writes one `state` row per active modifier and a `dropped` row only when drops > 0.
  - `TestTraceQueueFullDrops`: writer not draining, 5000 trace rows submitted → submit never blocks (test completes under 1 s), drops counted.
- [ ] **Step 2: Run them; they fail.**
- [ ] **Step 3: Implement.** Hook points: `open` (candidate), `settle`/`end` (confirmed, ended), `judgeZone` (zone on/off, with verdict and lost), `missed`/`matched` (paused/unpaused, only on change), `exclude`/`readmit`/overflow, `sizeRoll` where the shared interval changes. `span_km` is computed only when building a row (max pairwise distance of the verdict's matching cells; the learner passes the cells it already collected — add `cellList [modRecordSize]s2.CellID` to the verdict only when tracing, else leave zero). Runtime: `learner.tracing = derivationEventsWriter != nil` at start; after each `feed`/`sweep`, convert `takeTrace()` to rows and `submitTrace`; write `start` on start. `state` rows: on each sweep, when the writer's bucket (`derivationEventsWriter.bucket`, truncated as the writer does) has changed since the last sweep, the runtime sends one `state` row per active modifier and a `dropped` row if its drop count rose.
- [ ] **Step 4: Run tests, gofmt, lint; pass.**
- [ ] **Step 5: Commit** `feat(decoder): learner trace in the derivation events log`.

### Task 3: `tools/modreplay` — run the real learner on a log

**Files:**
- Create: `decoder/derive_modifiers_replay.go` (exported entry point), `decoder/derive_modifiers_replay_test.go`, `tools/modreplay/main.go`.
- Modify: `CLAUDE.md` (layout: `tools/modreplay`), `docs/design/README.md` only if it lists tools.

**Interfaces:**
- Consumes: Task 1 row fields (`kind`, `event_ts`, `first`, `zone`, `cell`, `agree`, `observed`, `derived`, `size_roll`, `observed_move_*`, `strong`, `pokemon_id`, `form`), Task 2 rows and `deriveEventsModifierRow`.
- Produces:
  - `type ModifierReplayOptions struct { Start, Confirm int; Window, Unseen time.Duration; From, To time.Time }` (zero thresholds = the `start` row's params, else defaults).
  - `type ModifierReplayResult struct { Rows []json.RawMessage /* trace rows, same format */; Incomplete []string /* reasons */; Compared, Mismatched int }`
  - `func ReplayModifierLog(files []string, opt ModifierReplayOptions, compare bool) (*ModifierReplayResult, error)` — reads plain or `.gz` files, orders input rows by `event_ts`, feeds `deviation`/`check` rows with `first:true` and `sighting` rows as `modifierEvent`s (zone from the row, else `tz.SearchTimezone` of the cell centre), runs `learner.sweep` at each whole minute of event time crossed, collects the trace. With `compare`, matches each replayed transition row (`candidate`, `confirmed`, `ended`, `zone_wide_on/off`, `paused`, `unpaused`) to a logged one with the same `id` and `event` within 60 s and counts the rest as mismatched.
  - `tools/modreplay`: `modreplay [-start N -confirm N -window D -unseen D -from T -to T -compare] FILES...` → trace rows as JSON lines on stdout, summary and `Incomplete` reasons on stderr; exit 1 on read errors.
- [ ] **Step 1: Write failing tests** (in `decoder`, generating a log with the real writer and learner in `t.TempDir()`):
  - `TestModReplayReproducesTrace`: run a simulated zone-wide +5 event (spread over 12 cells, ≥ 10 km) through the runtime with the writer in `"all"` mode; replay the files with `compare` → `Mismatched` 0 and `Compared` ≥ 6.
  - `TestModReplayWhatIf`: same log with `Confirm` 14 → the `confirmed` row is later than the logged one (or absent).
  - `TestModReplayWarnsIncomplete`: a `"deviations"`-mode log → `Incomplete` contains `"checks=deviations: agreements missing"`; a log with a `dropped` row → contains `"learner dropped"`.
  - `TestModReplayEventFromRow`: a row decoded back to `modifierEvent` equals `newModifierEvent` of the check that produced it (`LevelDelta`, `ObsSize`, moves, `SizeRoll`, `Agree`, cell).
- [ ] **Step 2: Run them; they fail.**
- [ ] **Step 3: Implement** the entry point and the thin `main.go` (flag parsing, `ReplayModifierLog`, print). Input files are processed in name order, each file's rows sorted by `event_ts` (stable).
- [ ] **Step 4: Run tests, gofmt, lint; pass.** `go build -tags go_json ./tools/modreplay`.
- [ ] **Step 5: Commit** `feat(tools): modreplay runs the learner on a derivation events log`.

### Task 4: `eventreplay.py verify` report

**Files:**
- Modify: `tools/eventreplay.py` (a `verify` subcommand), `tools/test_eventreplay.py`.

**Interfaces:**
- Consumes: Task 1 rows (`check`/`deviation` with `published`, `zone`, `first`), Task 2 `modifier` rows.
- Produces: `def verify(records: Iterator[dict]) -> VerifyReport` and `def print_verify(report, out)`; CLI `eventreplay.py verify FILES... [--json]`. `VerifyReport` per modifier id: `timeline` (events with time), `confirm_delay_s` (first logged deviation with the same scope, zone and effect at or after the `candidate` row's start → `confirmed`), `end_delay_s` (last logged match before `ended` → `ended`), and per dimension `correct`, `wrong`, `withheld`, `missed`; plus `sightings_applied` (last `state` row) and report-level `incomplete` reasons (no `modifier` rows; `dropped` rows; `checks` mode inferred from the absence of `check` rows).
- Classification for a first-encounter row in a modifier's scope and zone, at a time it was confirmed, not paused and its cell not excluded (from the trace): `published` value equals the observed one and differs from base → `correct`; differs from the observed → `wrong`; absent where base exists → `withheld`. A first-encounter row showing the effect while no modifier applied (before `confirmed`, while paused, or in an excluded cell) → `missed`.
- [ ] **Step 1: Write failing tests** with hand-built records: `test_verify_correct_and_wrong` (a confirmed +5: one check published 25 observed 25 base 20 → correct; one published 25 observed 20 → wrong); `test_verify_withheld_while_paused`; `test_verify_missed_before_confirm`; `test_verify_delays` (`confirm_delay_s` and `end_delay_s` exact); `test_verify_without_trace` (no `modifier` rows → empty modifiers, `incomplete` says no trace).
- [ ] **Step 2: Run them; they fail.**
- [ ] **Step 3: Implement.** Reuse `read_records` ordering; excluded cells and pause windows are replayed from the trace rows in time order.
- [ ] **Step 4: Run Python tests; pass.**
- [ ] **Step 5: Commit** `feat(tools): eventreplay verify reports what the learner applied`.
