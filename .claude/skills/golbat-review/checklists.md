# Golbat review checklists

Each item is a question to answer *yes* for the touched code. The *why*
notes record the incident or decision behind the rule; keep them when you
edit this file, because a rule without its reason gets "simplified" away.

## §1 Entity locking and record access

- [ ] Every `get*Record*` / `Peek*Record` / `getOrCreate*Record` result's
      unlock function is called on **every** path: early returns, errors, panics
      (use `defer` unless the lock is deliberately released early).
- [ ] At most one entity lock is held at a time. Cross-entity work copies
      what it needs, unlocks, then locks the next one. This covers
      pokestop↔gym conversion and incident/pokemon reading pokestop fields.
- [ ] The access pattern fits the use. `Peek*` for read-only work that can
      tolerate a miss. `*ReadOnly` when a DB fallback is needed but there are
      no writes. `*ForUpdate` / `getOrCreate*` when the code modifies the
      entity, because only these snapshot `oldValues`. Without that snapshot,
      webhook change detection compares against garbage.
- [ ] No network I/O, webhook dispatch, channel send that can block, or
      second-entity lock while an entity lock is held. The sanctioned exception
      is the cache-miss DB load wrapped in `timedDbQuery`.
- [ ] Values the entity hands out (slices, maps, pointers to internals) are
      copied before the lock is released if callers keep them.
- [ ] Any new global lock is something the decode goroutines never contend
      on per message. *Why:* savers once convoyed 90+ deep on
      `pokemonTreeMutex`, freezing entity locks for 5–25 s.

## §2 Decode-path workers and channels

- [ ] **No blocking send from the decode path to a worker whose throughput
      can fall below the event rate.** Loss-tolerant events use a
      non-blocking send that drops and counts (`util.DropReporter`, plus a
      Prometheus counter when the loss has no self-heal). *Why:* a saturated
      worker with blocking producers caused a production fill-drain limit
      cycle, with every decoder frozen for 3–5 s about every 30 s.
- [ ] The only blocking producer is the tree writer (`rtree_evictor.go`),
      because tree mutations must not be lost. A new blocking channel needs
      the same justification written in a comment.
- [ ] All runtime pokemon R-tree mutations (insert, move as a delete+insert
      pair, rehydrate, eviction delete) go through the tree writer. Savers
      never touch `pokemonTreeMutex`. Only startup preload inserts directly.
- [ ] Enqueue order is apply order. Code that depends on ordering between
      two tree mutations enqueues them from the same goroutine, in order.
- [ ] Scan code tolerates the writer's batching: ghost points and duplicate
      ids are both possible, so matches are re-verified against the lookup
      cache and ids are deduped.
- [ ] A new worker exports its backlog through `golbat_worker_backlog` and
      has a bounded channel.
- [ ] Every goroutine has an exit path. The process-lifetime workers are
      exempt, but per-request goroutines need a bound. Raw ingest goes
      through `raw_limiter.go`, never an unbounded `go func()` per packet.

## §3 Caches and eviction callbacks

- [ ] Eviction callbacks are treated as **racy**. They run on the cache's
      dispatcher goroutine, unsynchronized with cache operations and entity
      lock holders. The pokemon callback takes the entity lock and skips if
      the entity was re-cached. The fort callbacks skip when the lookup entry
      is gone or belongs to the other fort type.
- [ ] Handlers only act on Expired/Deleted causes. Otter's Replacement and
      Overflow must not reach eviction logic. *Why:* Golbat overwrites live
      entries routinely, and a Replacement event would queue bogus tree
      deletes.
- [ ] Nothing builds a cache or reads `config.Config` from a package
      `init()`. Construction happens in `InitDataCache()` after config load.
      *Why:* the `FortInMemory` gates were once silently inactive in
      production because cache construction ran at init.
- [ ] TTLs keep their jitter (`fortCacheEntryTTL`, pokemon
      `remainingDuration`), so that a restart cohort cannot all expire in a
      single burst.
- [ ] Pokemon caches never extend TTL on read (`DisableTouchOnHit`): the TTL
      encodes the despawn time. Fort and spawnpoint caches do touch on hit.
- [ ] A save that finds its lookup entry missing re-queues the tree insert.
      This is the self-heal for the eviction/re-add race; keep it.

## §4 Entity record layout — **Pokemon changes need approval**

- [ ] Any change to `Pokemon`, `PokemonData` or `PokemonOldValues`
      (adding, removing, reordering or retyping a field) is surfaced with a
      field diff, offsets/sizes from a reflect or `unsafe.Sizeof` probe, and
      the allocator size class before and after. It must be explicitly
      approved by a maintainer and listed in the PR body under "Pokemon
      record changes". *Why:* millions of resident pokemon, and the 800→312 B
      packing work. One allocator class step (320→352) costs about 100 MB.
- [ ] `decoder/entity_sizes_test.go` pins are updated deliberately, not just
      to match the new number. Check whether the change crosses a size class
      or the 512-byte malloc-header cliff.
- [ ] Field order minimizes padding. Small fields should not be scattered
      between 8-byte fields.
- [ ] A new persisted field is wired everywhere it needs to be:
      - a setter that marks the entity dirty (and logs under `dbdebug`)
      - the `db:` tag and the column
      - the batch upsert column list
      - the preload/scan path
      - `snapshotOldValues` / `*OldValues`, if webhooks compare it
      - the R-tree `*Lookup`, if filters use it
      - API result structs, if it is exposed

      A setter that writes the field directly without the dirty flag means
      the field is never persisted.
- [ ] Any temporary diagnostic field carries a removal condition in a
      comment.

## §5 Persistence (write-behind, SQL, migrations)

- [ ] The queue receives a **value snapshot** of the `*Data` struct taken
      under the entity lock, never a pointer to live state.
- [ ] Batch SQL (`INSERT ... ON DUPLICATE KEY UPDATE`) lists every new
      column in both the insert and the update parts, and is valid
      **MariaDB**. Golbat targets MariaDB; MySQL-only syntax is a bug.
- [ ] Batches keep the deterministic key order (`KeyCompare` /
      `sortEntriesForLockOrder`), which keeps InnoDB deadlocks rare. The
      deadlock retry (1213, bounded, backoff) still works when errors are
      wrapped; `deadlock_retry_test.go` pins this.
- [ ] Migrations in `sql/` use the next number, are additive and safe on
      large tables (millions of pokemon rows), and the Go type is at least as
      wide as the column. *Why:* `FirstSeenTimestamp int16` was mapped to an
      `int unsigned` column.
- [ ] `nil` and empty are kept distinct wherever they reach the outside.
      `json.Marshal(nilSlice)` gives `null` and an empty slice gives `[]`,
      which changes what reaches the DB and webhooks (gym defenders,
      stationed pokemon). `null.*` zero values mean SQL NULL.
- [ ] Unknown enum values from the DB or a proto are handled inertly. For
      example, `SeenTypeCodeUnknown` loads, is never written back over the
      stored value, and the warning is rate-limited.
- [ ] Pokemon delay semantics hold: wild/nearby pokemon are written after
      30 s, encounter data is written immediately, and a later enqueue
      coalesces with the pending entry instead of duplicating it.
- [ ] Malformed data (an unparseable id, a structurally invalid row) is
      **skipped with a throttled error log**. It is not stored through a
      fallback representation. Accepting a non-canonical spelling is worse
      than dropping it, because it creates a second primary key.

## §6 Numeric conversions (gosec G115 is off — check by hand)

- [ ] Every narrowing conversion (`int16(...)`, `int8(...)`,
      `int32(...)`, signed↔unsigned) operates on a bounded value. Species,
      form and level qualify; timestamps, ids, cell ids and counters do not.
      Proto enums are **untrusted**: a new game version can send values
      outside the known range.
- [ ] Untrusted values are never used unvalidated as a shift count, slice
      index or array index. *Why:* an unvalidated proto enum used as a shift
      count crashed the process, from an unrecovered goroutine.
- [ ] Operator precedence is correct in bit expressions. In Go `&` and `<<`
      share a precedence level, so `b&1<<n` is `(b&1)<<n`, not `b&(1<<n)`.
      *Why:* exactly this made a ProactiveIVSwitch guard always false, so
      weather boosts were never applied.
- [ ] Unit conversions are explicit and correct: ms→s divides by 1000 once,
      and durations are not multiplied by `time.Duration` twice.
- [ ] Encounter ids are `uint64`, S2 cell ids are `uint64`, and incident
      ids are **signed** int64 in decimal. Conversions between the signed and
      unsigned forms are lossless and intentional.
- [ ] Floats are compared with a tolerance. Location-change detection uses
      the existing tolerance helpers.

## §7 Identifiers

- [ ] Fort ids are 32 lowercase hex characters plus an optional **unpadded
      decimal** suffix (`.2`, `.11`, `.16`, …). Bare ids are valid: sponsored
      forts use them. The zero `FortId` is the None sentinel and must never be
      produced by a parse. Non-canonical spellings (`.0`, `.02`, `.ff`) are
      rejected, not rewritten.
- [ ] Any change based on a census of production ids checks **shapes**
      (length and character classes per position), not just distinct values.
      *Why:* a census that grouped suffix values missed one-digit suffixes,
      and every fort carrying one was dropped in production.
- [ ] `FortId.Compare` is used only for the write-behind lock ordering.
      Nothing may assume it matches varchar sort order.
- [ ] Display ids are not treated as species: in 0.427 snapshots
      `PokemonDisplay.DisplayId` is the encounter id. Use `PokedexNumber`.

## §8 Proto and wire data

- [ ] Field semantics are checked against a **real captured payload**,
      not just the schema. Seen in 0.427 GMOs: wild pokemon with lat/lon 0,0
      (place them from the spawnpoint cell instead), a bogus identical
      `TimeTillHiddenMs`, and nearby pokemon present only in the snapshot.
- [ ] New method handling keeps the level-30 gate and `ScanParameters`
      gating (per-area process flags) where data quality depends on them.
- [ ] Switches over proto enums have an explicit plan for values that
      arrive later. A partial switch with no default is fine only when "do
      nothing" is the correct behavior for new values.
- [ ] Decode changes don't add allocation on the GMO path without
      protobench evidence (§14).

## §9 Webhooks

- [ ] Change detection compares against `oldValues` captured at lock
      acquisition, so the code path must use `*ForUpdate` / `getOrCreate*`.
- [ ] A fort EDIT fires only on a real change: name, description, image
      path (path only, not the full URL), or location within the float
      tolerance.
- [ ] The payload shape stays stable for downstream consumers. Field
      renames, type changes, or `null`↔`[]` / `0`↔absent flips are breaking
      changes and are called out.
- [ ] Area attribution uses the shared geofence matcher, and messages are
      filtered by webhook areas.
- [ ] Webhook creation happens after the save decision and never blocks on
      HTTP. The sender batches and flushes every 1 s.

## §10 API, scans and filters

- [ ] Pokemon v2/v3 `filters` keep the **fallback model**. Clauses are
      grouped by `(species, form)`, and a pokemon is matched against the most
      specific group that exists (exact id+form → id → everything else):
      OR within a group, AND within a clause. It is not a flat OR. *Why:*
      settled in #417 and documented in #420 / api.md after a reverted
      attempt to flatten it.
- [ ] If the pokemon DNF matching changes, the matcher vendored into
      `jfberry/golbat-filterc` must be re-synced. Flag this in the PR.
- [ ] Scans take the shared tree snapshot (≤1 s stale), re-verify hits
      against the live lookup cache, dedupe ids, and lock entities only for
      the final matched subset. There must be no per-request `tree.Copy()`:
      Copy mutates the source tree's COW stamp and needs the write lock.
- [ ] Changes to the gRPC `.proto` (GolbatApi) are backward compatible:
      fields are never renumbered or retyped. External clients, including a
      JS client, depend on it.
- [ ] `api.md` is updated for any request or response change.
- [ ] Scan limits and size caps still apply, and request input is
      validated before anything is allocated.
- [ ] HTTP servers keep their hardening: `ReadHeaderTimeout` and
      `IdleTimeout` are set on every `http.Server`. Request bodies are
      deliberately not time-bounded, because `/raw` payloads from slow
      devices can be large. Any new endpoint that accepts a body bounds its
      size.

## §11 Geo

- [ ] Containment uses `geo.CompiledFence` in Go, not per-row
      `ST_CONTAINS`. A point on the boundary counts as inside on both
      MariaDB and `CompiledFence`. Don't cite "OGC boundary semantics" as a
      difference between them; there isn't one. Per-row SQL containment is
      about 200× slower on large fences.
- [ ] Code tolerates the S2 fast path being nil during an async rebuild,
      falling back to compiled polygons.
- [ ] Rings are `Normalize()`d (a clockwise GeoJSON ring would otherwise
      cover the planet), and holes are honored.

## §12 Reloadable shared state

- [ ] Data read lock-free by hot paths (masterfile/Ohbem, geofences, scan
      rules) is replaced by building a **fresh** instance and swapping an
      `atomic.Pointer`, never mutated in place. *Why:* reloading Ohbem in
      place (json.Unmarshal reuses maps) caused a production
      `concurrent map read and map write` fatal. Keep Golbat's swap even if
      the library becomes safe itself.
- [ ] Reloads are serialized. Unchanged content is skipped (content hash).
      A slow async build cannot publish over a newer one (generation
      counter).
- [ ] A failing external source at boot (Koji, a remote file) degrades
      gracefully instead of failing startup, and recovers on the next reload.

## §13 Errors and logging

- [ ] Sentinels are checked with `errors.Is` / `errors.As` /
      `errors.AsType`, and errors are wrapped with `%w`. errorlint enforces
      most of this.
- [ ] Errors are handled once, either logged or returned, not both at
      every layer.
- [ ] Hot-path warnings are rate-limited (`util.DropReporter` style
      once-per-second aggregation). A per-message `log.Warnf` on a decode
      path can flood logs under bad input.
- [ ] Log lines carry the existing prefixes (`[POKEMON]`, `[DB_SLOW]`, …)
      so production log searches keep working.
- [ ] No `log.Fatal` after resources that need deferred cleanup, except at
      startup.

## §14 Performance claims

- [ ] Decode-performance changes are measured in `protobench` against the
      frozen corpus, passing the equivalence and volume gates, before they
      touch Golbat. *Why:* the opaque/lazy decode migration looked good on
      paper and measured worse. hyperpb measured well but was abandoned over
      correctness bugs.
- [ ] Other perf claims come with `benchstat` output from `-count ≥ 6`
      runs, and the numbers go in the PR or commit body.
- [ ] Hot paths (GMO decode, pokemon save, scans) don't gain allocations,
      `fmt.Sprintf` / `json.Marshal` per entity, reflection, or log calls
      without a level check.
- [ ] Memory-motivated changes report resident cost at production scale
      (bytes × entity count), not per-object deltas alone. Size-golf below
      about 100 MB needs justification against the complexity it adds.

## §15 Verification and tests

- [ ] Behavior changes and bug fixes come with a test that **fails without
      the fix**. Ask for it, or check it yourself by reverting the fix. To do
      that without touching the author's checkout, extract a copy with
      `git archive HEAD | tar -x -C <scratch dir>` and mutate the copy. Don't
      add worktrees just for this.
- [ ] Concurrency changes are run with targeted `-race` (`go test -race
      -run <Test> ./decoder/`). A whole-package `-race` run over `decoder/`
      has a known pre-existing failure in the station webhook test (it races
      the stats worker). Confirm against `origin/main` before attributing a
      race to the diff.
- [ ] Both build tag sets compile and pass: `-tags go_json` and
      `-tags "go_json dbdebug"`. CI runs both against MariaDB. If the diff
      removes conversions or changes types, check that the types match in
      **every** build variant. `grep -rl '^//go:build'` lists the variant
      files; a proto variant tag, if present, can change field types.
- [ ] Differential checks against a real database are SELECT-only.
- [ ] Dependency freshness and upgrade questions are checked on a fresh
      `origin/main`, not on the feature branch.

## §16 Docs

- [ ] An architecture change (new worker, lock, cache behavior, access
      pattern, invariant) updates `CLAUDE.md` in the same PR. CLAUDE.md is
      what every future agent and reviewer reads.
- [ ] New config keys are added to `config.toml.example` with their
      default and a comment.
- [ ] Comments record the *why*: the incident, the measurement, or the
      invariant being protected.
