# Stale Move Pools Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The derivation modifier learner detects a masterfile whose move pool for a species, form and slot is shorter than the game's, and the derive path leaves that slot's move empty until the masterfile catches up, without confusing it with an event's forced move.

**Architecture:** Each first-encounter check already reaching the learner also carries the slot's raw 31-bit roll, Golbat's pool size and the observed move's index in that pool. A new learner component (`derive_modifiers_pool.go`) keeps a per-(species, form, slot) evidence track, decides "stale" by testing which pool size explains the in-pool encounters, and publishes a small immutable index the derive path reads in `applyDerivedMoves`. Trace rows, log lines, the API, `modreplay` and `verify` see it like the other modifiers.

**Tech Stack:** Go 1.27 (`-tags go_json`), Python 3.

**Spec:** `docs/design/2026-11-17-derivation-modifiers-live-design.md` §13 (binding).

## Global Constraints

- Runs only with `[derivation_modifiers]` on (it is part of the learner); no new config key. With the learner off, `applyDerivedMoves` costs one extra atomic load and nil check.
- Thresholds (spec §13, constants in `derive_modifiers_pool.go`): out-of-pool distinct cells `modPoolOutCells = 3`; ring `modPoolRing = 16`, minimum `modPoolMinRing = 8`; candidate sizes N+1..N+4 (`modPoolMaxGrowth = 4`). Stale (rulings in the ledger): ≥ 3 out-of-pool cells, in-pool ring ≥ 8, the smallest M fits every in-pool entry, every out-of-pool ring entry lands at index ≥ N under M, and either (N ≥ 2 and N fits at most half the in-pool ring) or the out-of-pool ring is full (16). Only checks whose IVs agree are evidence. Clear after `modPoolExpiry = 48 * time.Hour` with no out-of-pool move; an unflagged track is dropped after `2 × Unseen` with no out-of-pool move.
- Key is (PokemonID, Form, slot), never zone or strong: a masterfile is global and pools do not depend on the walk.
- An encounter whose observed move equals the move of a **confirmed** move pin for the same species, form and slot (any zone, paused or not) is left out of the ring. Candidates are not consulted (a stale pool spawns many).
- `modifierEvent` stays pointer-free. Decode path: no new allocation, map or channel; `TestDerivationAdjustNoAllocs` keeps passing; add an equivalent no-alloc test for the stale lookup.
- `nextInt` here means `javarandom.(*Random).Int` exactly; `encounter.IndexFor(roll, size)` must equal it for every roll whose first draw is accepted (power-of-two sizes use `(size*roll)>>31`, others `roll % size`). Java's retry loop is ignored for the candidate test.
- Trace rows carry no account, spawn or encounter id.
- Build/test: `go test -tags go_json ./...`, `make lint`, `gofmt`, Python `python3 -m unittest discover -s tools -p 'test_*.py'` (Docker images as in CLAUDE.md). Fixtures are generated in tests; do not commit masterfile copies.

## Review Focus

- An event pin of an out-of-pool move (every other encounter lands at size N) must never flag the slot, however many pinned encounters arrive — Task 2 `TestPoolPinNotStale`.
- An event pin of an **in-pool** move (the pinned encounters fit neither N nor M) must not flag — Task 2 `TestPoolInPoolPinNotStale`.
- A stale pool and a confirmed pin on the same slot at once: pinned encounters are left out, so the slot still flags, and the derive path applies the pin, not the withhold — Task 2 `TestPoolStaleWithConfirmedPin`, Task 3 `TestStalePoolPinWins`.
- After a masterfile reload the derive path must derive again at once, before the learner sees a new encounter — Task 3 `TestStalePoolIgnoredAfterReload`.
- A Ditto's moves are its disguise's; a stale disguise pool withholds the Ditto's slot — Task 3 `TestStalePoolDittoDisguise`.

---

### Task 1: Rolls and pool sizes on every check

**Files:**
- Modify: `derive/javarandom/javarandom.go`, `derive/encounter/encounter.go`
- Modify: `decoder/derive_validation.go` (`derivedMoveResult`, `derivedMoves`)
- Modify: `decoder/derive_modifiers.go` (`modifierEvent`, `newModifierEvent`)
- Modify: `decoder/derive_events_writer.go` (`deriveEventsDeviation`, row building)
- Modify: `decoder/derive_modifiers_replay.go` (`modifierEventFromRow`)
- Modify: `config.toml.example` (learner queue note: ~1.2 MB)
- Test: `derive/javarandom/javarandom_test.go`, `derive/encounter/encounter_test.go`, `decoder/derive_events_writer_test.go`, `decoder/derive_modifiers_replay_test.go`

**Interfaces:**
- Produces:
  - `func (r *Random) IntRoll(bound int32) (val, roll int32)` — same values and state advance as `Int`; `roll` is the `Next(31)` value that produced `val` (the accepted one).
  - `func IndexFor(roll, size int32) int32` in `encounter` — `(size*roll)>>31` for a power of two, else `roll % size`.
  - `type MoveDraw struct { QuickIndex, ChargedIndex, QuickRoll, ChargedRoll int32 }` and `func (d *Draw) MoveDraw(quickPoolSize, chargedPoolSize int32) MoveDraw` (same once-only panic as `MoveIndices`; `MoveIndices` becomes a wrapper).
  - `derivedMoveResult` gains `QuickRoll, ChargedRoll int32`.
  - `modifierEvent` gains `QuickRoll, ChargedRoll int32`, `QuickPool, ChargedPool uint8` (pool sizes; 0 = unresolved), `ObsQuickIdx, ObsChargedIdx int8` (index of the observed move in Golbat's pool; `modIdxOut = -1` not in it; `modIdxNone = -2` not reported or unresolved).
  - Row fields: `quick_roll`, `charged_roll`, `quick_pool`, `charged_pool` (ints, 0 = unresolved), `obs_quick_index`, `obs_charged_index` (`*int8`, `omitempty`; -1 = not in pool; absent = none).

- [ ] **Step 1: Write the failing tests**
  - `TestIntRollMatchesInt`: for seeds 0..999 and bounds {1,2,3,4,5,6,7,8,12,16,100}, `IntRoll` on one copy and `Int` on another return the same value and leave identical state; `IndexFor(roll, bound) == val`.
  - `TestMoveDrawMatchesMoveIndices`: for 500 encounter ids, `MoveDraw(4,5)` indices equal `MoveIndices(4,5)` on a fresh `Derive`, and `IndexFor(QuickRoll, 4) == QuickIndex`.
  - `TestModifierEventCarriesPool`: a check with quick pool `[10,11,12]`, observed quick 12, charged pool `[20,21]`, observed charged 99 → event `QuickPool=3, ObsQuickIdx=2, ChargedPool=2, ObsChargedIdx=modIdxOut`; observed 0 → `modIdxNone`; rolls equal the check's.
  - `TestModReplayEventFromRow` (existing) keeps passing with the new fields round-tripped through a written row.
- [ ] **Step 2: Run them; expect FAIL (undefined symbols).** `go test -tags go_json ./derive/... ./decoder/ -run 'IntRoll|MoveDraw|ModifierEventCarriesPool|ModReplayEventFromRow'`
- [ ] **Step 3: Implement.** `MoveIndices` calls `MoveDraw`. `derivedMoves` uses `MoveDraw`. Rows write the new fields for check and deviation rows; `modifierEventFromRow` reads them (an absent `obs_*_index` → `modIdxNone`).
- [ ] **Step 4: Run the tests above and `go test -tags go_json ./derive/... ./decoder/`; expect PASS.** The golden file test may need the new fields added to `tools/testdata/derive-events-golden.jsonl` rows.
- [ ] **Step 5: Commit** `feat(decoder): checks carry move rolls, pool sizes and observed indices`

### Task 2: The stale-pool detector in the learner

**Files:**
- Create: `decoder/derive_modifiers_pool.go`
- Modify: `decoder/derive_modifiers.go` (`modifierLearner` gains `pools`; `feed` calls the detector; `check` skips opening a pin track for a stale slot), `decoder/derive_modifiers_trace.go` (two trace kinds), `decoder/derive_modifiers_runtime.go` (log lines)
- Test: `decoder/derive_modifiers_pool_test.go`

**Interfaces:**
- Consumes: Task 1's `modifierEvent` fields and `encounter.IndexFor`.
- Produces:
  - `type modPoolKey struct { PokemonID, Form int32; Slot string } (`modSlotQuick` | `modSlotCharged`)`
  - `type modPoolState struct { key modPoolKey; N, M uint8; stale bool; since, lastOut int64; outCells [modPoolOutCells]s2.CellID; nOut int; ring [modPoolRing]modPoolEntry; nRing, head int }` with `modPoolEntry struct { roll int32; idx int8 }`
  - `func (l *modifierLearner) poolFeed(ev modifierEvent, now time.Time, out []modifierTransition) []modifierTransition` — called from `feed` for every non-sighting event, before the per-dimension checks.
  - `func (l *modifierLearner) poolPrune(now time.Time)` — called from `prune`.
  - `func (l *modifierLearner) poolStale(pokemonID, form int32, slot string) bool`
  - `func (l *modifierLearner) stalePools() []modPoolSnapshot` with `modPoolSnapshot struct { PokemonID, Form int32; Slot string; N, M uint8; Since int64; InPool, OutCells int }` (for Task 3).
  - Trace kinds `modTracePoolStale`, `modTracePoolCleared` → rows `event: "pool_stale" | "pool_cleared"`, `type: "stale_pool"`, `id: "<since UTC date>-stale_pool-<species>-<form>-<slot>"`, `scope: {pokemon_id, form}` (no `strong`), `effect: {slot, pool_size: N, inferred_size: M}`, `observations` = ring entries, `contradictions` = ring entries N fits, `verdict.cells` = out-of-pool cells, `reason` (`reload` | `expired`) on clear.
  - Log lines (Info): `[DERIVE_MODIFIER] stale move pool <slot> <species>/<form>: pool <N>, encounters fit <M> (<in-pool> in pool, <cells> cells out of pool)` and `[DERIVE_MODIFIER] stale move pool <slot> <species>/<form> cleared reason=<reason>`.
  - A stale transition and a clear make the learner's state dirty so the runtime republishes (Task 3).

- [ ] **Step 1: Write the failing tests** in `derive_modifiers_pool_test.go`, generating encounters from real encounter ids with `encounter.Derive` and `MoveDraw`: a "game pool" of size G and Golbat's pool of size N; observed index = `IndexFor(roll, G)`; observed move id out of Golbat's pool when index ≥ N.
  - `TestPoolStaleDetected`: N=3, G=4, 40 encounters in ≥ 3 cells → exactly one `pool_stale` row with `pool_size 3`, `inferred_size 4`; `poolStale(...)` true.
  - `TestPoolStalePowerOfTwo`: N=4, G=5 and N=3, G=4 → stale with the right M.
  - `TestPoolPinNotStale`: N=3, game pool 3, every third encounter's slot replaced by out-of-pool move 999 (a pin), 200 encounters in 10 cells → never stale.
  - `TestPoolInPoolPinNotStale`: same with the pin an in-pool move → never stale.
  - `TestPoolStaleWithConfirmedPin`: learner holding a confirmed pin of move 999 on the slot; game pool G=4 plus pinned 999 on a third of encounters → stale.
  - `TestPoolHistoryCannotOutvote`: 100 in-pool encounters at size N before any out-of-pool one, then G=N+1 encounters → stale after the evidence threshold counted from the first out-of-pool move.
  - `TestPoolFewCellsNotStale`: all out-of-pool encounters in 2 cells → not stale.
  - `TestPoolClearOnReload`: stale, then an event with `QuickPool = 4` → `pool_cleared reason=reload`, `poolStale` false.
  - `TestPoolClearExpired`: stale, then sweeps to `lastOut + 48h + 1m` → `pool_cleared reason=expired`.
  - `TestPoolSuppressesPinCandidates`: once stale, disagreeing encounters on the slot open no `candidate`; open candidates of that slot end with reason `stale_pool`; a confirmed pin of that slot is not ended.
- [ ] **Step 2: Run them; expect FAIL.** `go test -tags go_json ./decoder/ -run 'Pool'`
- [ ] **Step 3: Implement `derive_modifiers_pool.go`.** The stale test, run after each in-pool or out-of-pool update of a non-stale track:

```go
// fits counts the ring entries IndexFor(roll, size) puts at their index.
// stale: nOut cells >= modPoolOutCells, nRing >= modPoolMinRing,
// fits(N)*2 <= nRing, and the smallest M in N+1..N+modPoolMaxGrowth with
// fits(M) == nRing.
```
  Ring entries are added only for events with `Obs*Idx >= 0` after the track exists; `ObsIdx == modIdxOut` adds the cell (distinct, capped at 3) and sets `lastOut`. Reload: an event whose pool size for the slot differs from the track's N clears (if stale) or drops the track, and the event then starts afresh.
- [ ] **Step 4: Run `go test -tags go_json ./decoder/`; expect PASS** (existing learner tests unchanged).
- [ ] **Step 5: Commit** `feat(decoder): learner detects stale move pools`

### Task 3: Withhold stale slots; publish and list them

**Files:**
- Modify: `decoder/derive_modifiers_apply.go` (stale index), `decoder/pokemon_decode.go` (`applyDerivedMoves`), `decoder/derive_modifiers_runtime.go` (`publish`, API snapshot), `routes_huma.go` (response field), `api.md`
- Test: `decoder/derive_modifiers_apply_test.go`, `decoder/derive_modifiers_runtime_test.go`, `huma_routes_test.go`

**Interfaces:**
- Consumes: Task 2's `stalePools()`, `modPoolKey`.
- Produces:
  - `var staleMovePoolIndex atomic.Pointer[map[modPoolKey]uint8]` (value: N; nil = none), stored by `publish` from `stalePools()` whenever the stale set changes.
  - `func staleMovePool(pokemonID, form int32, slot string, poolSize int) bool` — true when an entry exists and its N equals `poolSize`.
  - API: `/api/derivation/modifiers` response gains `stale_pools: [{"pokemon_id", "form", "slot", "pool_size", "inferred_size", "since" (RFC 3339), "evidence": {"in_pool", "out_of_pool_cells"}}]` (empty array when none or learner off).

- [ ] **Step 1: Write the failing tests**
  - `TestStalePoolWithholdsSlot`: index holds (P, F, quick) N=3; a record of P/F whose resolved quick pool has 3 moves gets no `Move1`, still gets `Move2`, IVs, level and size.
  - `TestStalePoolPinWins`: same plus a confirmed unpaused quick pin → `Move1` is the pin.
  - `TestStalePoolIgnoredAfterReload`: index N=3, resolved pool has 4 → `Move1` derived.
  - `TestStalePoolDittoDisguise`: a Ditto record whose disguise P/F is stale on charged → no `Move2`.
  - `TestStalePoolLookupNoAllocs`: `testing.AllocsPerRun` of `staleMovePool` with a populated index is 0.
  - Runtime test: a stale transition from the learner publishes the index and the API snapshot; a clear removes it.
  - Huma test: the endpoint returns `stale_pools` (empty array with the learner off).
- [ ] **Step 2: Run; expect FAIL.**
- [ ] **Step 3: Implement.** In `applyDerivedMoves`, after the pin/paused switches: a slot with no pin (`adj.Quick == 0`) and `staleMovePool(species, form, quick, len(moves.QuickPool))` gets `ok1 = false`; same for charged. `species, form` are the drawn ones (the disguise's for a Ditto). Document `stale_pools` in `api.md` under `GET /api/derivation/modifiers`.
- [ ] **Step 4: Run `go test -tags go_json ./decoder/ .`; expect PASS.**
- [ ] **Step 5: Commit** `feat(decoder): withhold stale move pool slots; list them in the API`

### Task 4: Replay with a masterfile, verify report, docs

**Files:**
- Modify: `decoder/masterfile.go` (`func ParseMasterFile(path string) (MasterFileData, error)` — reads and parses a file without installing it; `loadMasterFileBytes` shares the parsing), `decoder/derive_modifiers_replay.go`, `tools/modreplay/main.go` (`-masterfile`), `tools/eventreplay.py`, `CLAUDE.md` (layout line for `derive_modifiers_pool.go`), `config.toml.example` (learner text: stale pools), `docs/design/README.md` (no status change)
- Test: `decoder/derive_modifiers_replay_test.go`, `tools/test_eventreplay.py`

**Interfaces:**
- Consumes: Task 1 row fields, Task 2 trace rows.
- Produces:
  - `modreplay -masterfile FILE` (repeatable; `ModifierReplayOptions.MasterFiles []MasterFileData`): a check or deviation row without `quick_pool` gets its rolls from `encounter.Derive(encounter_id, boosted, strong, form).MoveDraw(...)` and its pool sizes and observed indices from the masterfile chosen by a forward-only cursor (files in load order; the current file if its pools reproduce, else the first later one that does), i.e. one whose pools reproduce the row's logged `derived_move_1` and `derived_move_2` (`pool[IndexFor(roll, len(pool))]`, via `movePoolsFor`); when none does (or no flag), the row carries no pool data (pool 0; the detector ignores it). So a log spanning a masterfile reload replays with both versions given. `-compare` also compares `pool_stale` and `pool_cleared`.
  - `verify`: `stale_pool` rows form modifiers whose scope matches a row by `pokemon_id` and `form` only (any zone, any `strong`); `pool_stale` acts as confirmed-and-covering, `pool_cleared` as ended, and a `start` row ends an open stale episode with reason `restart` (stale pools are in memory only). Each first encounter in scope while stale counts in the slot's dimension: published move 0 → `withheld`, published ≠ observed → `wrong`, published = observed → `correct`. No `missed`, no delays.

- [ ] **Step 1: Write the failing tests**
  - `TestModReplayMasterFileFillsOldRows`: rows written without the new fields (strip them from a simulated log), a masterfile file written by the test with a quick pool of 3, encounters generated for a game pool of 4 → replay with `-masterfile` emits `pool_stale`; without it, none. `TestModReplayMasterFilesPickByDerivedMove`: rows from before and after a pool change (derived moves logged from a 3-move and then a 4-move pool), both masterfiles given → each row resolves to its own version, the replay emits `pool_stale` then `pool_cleared reason=reload`.
  - `test_verify_stale_pool`: a `pool_stale` row for 185/0 quick, then first encounters of 185/0 in two zones, one published 0 and one published ≠ observed, then `pool_cleared` → `withheld=1 wrong=1`; an encounter after the clear is not counted. `test_verify_stale_pool_restart`: a `start` row mid-episode ends it (timeline shows `ended reason=restart`) and later encounters are not counted.
- [ ] **Step 2: Run; expect FAIL.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the full suite, `make lint`, gofmt, Python tests; expect PASS / 0 issues.**
- [ ] **Step 5: Commit** `feat(tools): replay old logs with a masterfile; verify reports stale pools`
