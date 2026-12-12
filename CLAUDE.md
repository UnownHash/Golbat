# Golbat Architecture Guide

## Overview

Golbat is a high-performance Go backend that receives raw protobuf data from Pokemon GO game clients, decodes it, maintains an in-memory cache of all game entities, persists changes to MySQL via write-behind queues, dispatches webhooks, and serves a REST/gRPC API for querying entities with spatial and attribute-based filters.

## Build, Test, Lint

- **Build:** `go build -tags go_json ./...` — the `go_json` tag is required (selects the go-json codec).
- **Test:** `go test ./decoder/` — the `decoder` package holds most logic and its `_test.go` files; `go test .` runs the root-package huma route tests. Some tests need the go-json build behavior: `go test -tags go_json ./...`.
- **Lint:** `make lint` — runs `golangci-lint run` over every package except the generated `pogo/` (linting its ~437k-line `vbase.pb.go` as a root package dominates lint time; it is still type-checked as a dependency). CI (`.github/workflows/lint.yml`) lints the same package list and enforces it (staticcheck included). Run it before pushing. Example: staticcheck `S1016` wants `ApiFoo(k)` conversion instead of a field-by-field literal when two structs have identical fields.

## Docs

- `api.md` — HTTP and gRPC API reference. Update it with any endpoint, request/response field or filter-semantics change.
- `webhooks.md` — receiver-facing webhook spec (envelope, per-type firing conditions and payloads, accepted type strings). Update it with any webhook type, payload field or trigger change.
- `docs/design/` — dated design records for significant changes (index in `docs/design/README.md`). They preserve original intent and are not kept current; code and this file are the source of truth. Add one for a change whose rationale a future maintainer would need.

## Project Layout

```
main.go              — Startup (config, DB + migrations, caches, preload), HTTP/gRPC server setup
routes.go            — gin handlers: raw ingest (/raw), v1 pokemon scan, health
routes_huma.go       — Huma (OpenAPI 3.1) /api operations; most of the HTTP API
huma_api.go          — Huma config, go-json serializer, api_secret security scheme
routes_huma_logging.go — Optional request/response body logging for Huma routes
routes_huma_draft.go — draftBadge for endpoints without stable consumers
raw_limiter.go       — Bounded raw-processing concurrency (semaphore + shed)
raw_bufpool.go       — Pooled payload buffers for base64 decoding on /raw
decode.go            — Proto method dispatcher, GMO decoder
decode_nebula.go     — Nebula-context message dispatch (decodeNebula)
decode_push_gateway.go — Push-gateway message dispatch (decodePushGateway)
grpc_server_raw.go   — gRPC raw proto receiver (SubmitRawProto)
grpc_server_api.go   — GolbatApi gRPC service (pokemon, fort, tappable) and newGrpcServer()
grpc_auth.go         — api_secret unary/stream interceptors for GolbatApi methods
grpc_stats.go        — Per-RPC debug timing log (grpc stats.Handler)
deviceList.go        — Device location cache for /api/devices
decoder/
  main.go            — Cache/queue initialization, raw data types
  preload.go         — Startup bulk load of forts, spawnpoints, tappables, incidents, station battles
  pokemon_preserve.go — Shutdown save / startup restore of memory-only pokemon
  scanarea.go        — ScanParameters and scan rule matching
  gmo_decode.go      — Batch processors (forts, pokemon, weather, stations)
  <entity>.go        — Struct definition, setters with dirty tracking
  <entity>_state.go  — CRUD: load/save/webhooks, get*Record* functions
  <entity>_decode.go — Proto → entity field mapping
  <entity>_process.go — High-level proto processing (FortDetails, encounters, etc.)
  api_<entity>.go    — API result structs, scan endpoints, DNF filters
  api_grpc_<entity>.go — proto ⇄ Api struct converters and Grpc* entry points
  api_status.go      — /api/status feature flags and effective limits
  fortid.go          — FortId value type (fort id key; string only at boundaries)
  pokemonRtree.go    — Pokemon spatial index + lookup cache
  fortRtree.go       — Fort spatial index + lookup cache
  tappableRtree.go   — Tappable spatial index + lookup cache
  fort_availability.go — Maintained max-expiry availability indexes for forts
  tappable_availability.go — Same for tappable rewards/species
  quest_conditions.go — Maintained quest option counts (reconcile, not max-expiry)
  fort_tracker.go    — In-memory fort lifecycle tracking via S2 cells (async worker)
  rtree_evictor.go   — Ordered tree-mutation worker (batched inserts/deletes)
  stats.go           — Stats aggregation worker, area stats, geofence reload
  geography.go       — Geofence loading/reload (Koji or file)
  weather_consensus.go — Multi-account weather voting before publishing a change
  weather_iv.go      — Proactive IV switching on weather change
  masterfile.go      — Masterfile (species/forms/moves) as a remote document
  remote_file.go     — Fetch + disk cache + embedded fallback for remote JSON files
  ditto_roll.go, ditto_pool_remote.go — Ditto disguise pool and marking rule
  derive_validation.go — Checks in-process encounter derivation against real encounters
  derive_events.go   — Builds one per-encounter derivation check record (per-dimension agreement)
  derive_events_writer.go — Opt-in derivation events log (`derivation_events` config): deviation rows + per-bucket summaries, async writer
  derive_modifiers.go — Derivation modifier learner: pure state machine detecting event modifiers per zone (zone-wide) and venue cell
  derive_modifiers_record.go — The learner's zone record (last 16 checks per scope, zone, dimension) and zone-wide judgement
  derive_modifiers_cover.go — The learner's excluded cells (cap scaled by zone), pause on non-matches, venue cells
  derive_modifiers_size.go — Size-cutoff modifiers in the learner (one per moved cut)
  derive_modifiers_pool.go — The learner's stale move pool detector: per species/form/slot, out-of-pool cells + in-pool (roll, index) ring infer a grown pool size
  derive_modifiers_apply.go — Immutable active-modifier index; applies confirmed modifiers to derived values
  derive_modifiers_runtime.go — Opt-in learner worker (`derivation_modifiers` config): channel, zone lookup, transition logging, index publish
  derive_modifiers_trace.go — The learner's trace (`modTrace`) and its rows in the derivation events log
  derive_modifiers_replay.go — ReplayModifierLog: runs the learner over an events log (tools/modreplay)
  spawnpoint_repair.go — Startup repair of spawnpoints stored at 0,0
  db_timing.go       — timedDbQuery alias for under-lock DB loads
  tracked_mutex.go   — Lock contention instrumentation
  writebehind/       — Write-behind queue implementation
  writebehind_batch.go — Queue initialization and batch flush SQL
ottercache/          — OtterCache: hardened adapter over otter v2 (all caches)
derive/              — Pure derivations from game ids: despawn time, encounter
                       values (java.util.Random replay in javarandom/)
webhooks/
  webhook.go         — Webhook types, config parsing, HTTP dispatch
  sender.go          — Thread-safe message batching and sending
config/              — TOML config parsing and defaults (reader.go)
db/                  — Database connection details, query helpers; timing.go
                       wraps DB calls with [DB_SLOW] logging + duration histogram
geo/                 — Geofence loading, R-tree matching; geofence_compiled.go
                       (cached-bounds point-in-polygon), s2_lookup.go (S2 cell
                       fast path for area matching)
grpc/                — Golbat's own .proto files and generated code (raw receiver,
                       GolbatApi, internal pokemon state)
pogo/                — Generated game protos (vbase); never lint or hand-edit
jsonenc/             — JSON codec switch (go-json with the go_json tag)
stats_collector/     — Prometheus metrics (no-op collector when disabled)
encounter_cache/     — Short-lived cache of encounter stats by encounter id
external/            — Pyroscope integration
tz/                  — Timezone lookup from coordinates
sql/                 — Numbered golang-migrate migrations, applied at startup
tools/               — Offline helpers (derivecheck.py summarizes [DERIVE] logs; modreplay/ runs the
                       real modifier learner over an events log (what-if thresholds, --compare;
                       -masterfile resolves move pools for rows logged without them);
                       eventreplay.py replays the derivation events log, proposing event modifiers)
util/                — Small shared helpers (DropReporter, etc.)
docs/design/         — Design records (see Docs)
```

## Raw Message Processing

### Ingest Endpoints

Messages arrive via two paths:

1. **HTTP POST `/raw`** (`routes.go`): Accepts JSON with base64-encoded protobuf payloads. Supports both Pogodroid format (array of `{payload, type}`) and standard format (object with `contents[]`, `username`, `trainerlvl`, etc.). Returns 201 immediately; processing happens in a background goroutine with a 5s per-message timeout (30s with `tuning.extended_timeout`).

2. **gRPC `SubmitRawProto`** (`grpc_server_raw.go`, `grpc/raw_receiver.proto`): Accepts `RawProtoRequest` with binary proto payloads in `Contents[]`. Same async processing pattern.

Both paths normalize method-tagged payloads into `ProtoData` structs and call `decode()`. Both also accept two other payload kinds in the same request:

- **Nebula contents** (`nebula_contents`): endpoint-addressed payloads with a typed context (e.g. an invasion's fort and incident id), normalized into `NebulaData` and routed by `decodeNebula()` (`decode_nebula.go`).
- **Push-gateway contents** (`push_contents`): marshalled `PushGatewayMessage`s with a `message_type`, routed by `decodePushGateway()` (`decode_push_gateway.go`); unknown types are skipped before unmarshalling.

Processing concurrency is bounded (`raw_limiter.go`): a semaphore of
`tuning.raw_processing_concurrency` slots (default min(4×CPU, 96)) with a
bounded parked queue (`raw_processing_queue_factor` × slots, default 32×).
When the queue is full, packets are shed with aggregated once-per-second
logging and a `golbat_raw_packets_shed_total` counter — bounded loss under
overload instead of unbounded goroutine pileup on internal locks.

### gRPC API

The same listener also serves `GolbatApi` (`grpc/api.proto`): `ScanPokemon`,
`GetPokemon`, `ScanGyms`, `ScanPokestops`, `ScanStations`, `ScanForts`,
`ScanTappables`, `GetTappable`. Each
request converts to the HTTP request struct (`decoder/api_grpc_*.go`) and runs
the same scan code as the Huma endpoint; results mirror the `Api*Result`
structs field for field (`decoder/api_grpc_parity_test.go` fails if either
side gains a field the other lacks). Auth is `api_secret` via the
`x-golbat-secret` metadata key (`grpc_auth.go`), never `raw_bearer`. Fort
scans return `FailedPrecondition` without `fort_in_memory`; tappable scans
are not gated. Server reflection
is registered so `grpcurl`/`ghz` work without proto files.

### Dispatch (`decode.go`)

`decode()` switches on `pogo.Method` to route each proto type:

- `METHOD_GET_MAP_OBJECTS` → `decodeGMO()` — the primary data source
- `METHOD_FORT_DETAILS` → individual fort/gym detail updates
- `METHOD_GYM_GET_INFO` → gym defender/detail updates
- `METHOD_ENCOUNTER` / `METHOD_DISK_ENCOUNTER` → pokemon encounter data
- `METHOD_FORT_SEARCH` → quest rewards
- `METHOD_GET_MAP_FORTS` → bulk fort name/image data
- Plus ~15 other method types (invasions, routes, tappables, weather, etc.)

Level 30+ is required for most methods to ensure data quality.

### GetMapObjects (GMO) Processing

`decodeGMO()` is the main data pipeline. It parses `GetMapObjectsOutProto` and extracts:

- **Forts** (pokestops + gyms) → `UpdateFortBatch()`
- **Wild/Nearby/Map Pokemon** → `UpdatePokemonBatch()`
- **Weather** → `UpdateClientWeatherBatch()` → triggers proactive IV switching
- **Stations** → `UpdateStationBatch()`
- **S2 Cells** → cell timestamp tracking
- **Fort removal detection** → `CheckRemovedForts()`

Processing is gated by `ScanParameters` — a set of boolean flags resolved from config scan rules based on the request's `scan_context` and geographic location. This allows different scan areas to process different entity types.

## Entity Model

### Struct Pattern

Every entity follows the same pattern:

```go
type PokestopData struct {    // Copyable data fields with db tags
    Id   FortId  `db:"id"`
    Name null.String `db:"name"`
    // ... all persisted columns
}

type Pokestop struct {
    mu TrackedMutex[FortId] `db:"-"`  // Entity-level mutex
    PokestopData                       // Embedded — copied for queue snapshots
    dirty     bool     `db:"-"`        // Needs DB write
    newRecord bool     `db:"-"`        // INSERT vs UPDATE
    oldValues PokestopOldValues `db:"-"` // Snapshot for webhook comparison
}
```

- **Setter methods** (`SetName`, `SetLat`, etc.) track dirty state and optionally log field changes when `dbDebugEnabled` is true.
- **`snapshotOldValues()`** captures current field values before modifications, used later for webhook change detection.
- The embedded `Data` struct can be copied by value for the write-behind queue without copying the mutex or internal state.

### Entities

Every entity cache is an `OtterCache` (see Caching). "Touch" is the per-cache touch-on-hit flag.

| Entity | Cache Key | Cache TTL | Touch | Queue Key | ID Type |
|--------|-----------|-----------|-------|-----------|---------|
| Pokestop | FortId | per-entry, jittered | yes | FortId | FortId |
| Gym | FortId | per-entry, jittered | yes | FortId | FortId |
| Pokemon | uint64 (encounter ID) | per-entry (despawn) | no | uint64 | uint64 |
| Station | FortId | per-entry, jittered | yes | FortId | FortId |
| Spawnpoint | int64 (spawn ID) | 60 min | yes | int64 | int64 |
| Incident | string (incident ID) | 60 min | yes | string | string |
| Weather | int64 (S2 cell ID) | 60 min | yes | — | int64 |
| Route | string (route ID) | 60 min | yes | string | string |
| Tappable | uint64 (encounter ID) | per-entry (expiry) | no | uint64 | uint64 |

## Caching

### OtterCache

Every cache uses `OtterCache[K, V]` (`ottercache/cache.go`), a hardened adapter over otter v2 (Caffeine-style: lock-free reads, hierarchical timing-wheel expiry). The adapter bakes in two non-negotiable behaviors: eviction events are re-dispatched to a single bounded-queue dispatcher goroutine (otter's default is a goroutine per event, and raw inline delivery could deadlock handlers that take entity locks), and only Expired/Deleted causes reach handlers (otter fires Replacement on overwriting live entries, which Golbat does routinely — a Replacement event reaching the eviction guards would enqueue bogus tree deletes). Per-entry TTLs ride on the value (otter has no per-call TTL); touch-on-hit is a per-cache flag choosing `ExpiryAccessingFunc` (forts, spawnpoints — reads reset the entry's own TTL, ~free via the timer wheel) vs `ExpiryWritingFunc` (pokemon — TTL encodes despawn time, must never extend on read). There is no sharding: the table is internally concurrent, and there is no shard-count setting.

**Cache construction must happen after config load.** `decoder.InitDataCache()` (idempotent) is called from `main()` once config is read — fort TTLs and eviction-callback registration depend on config, so nothing in package `init()` may build caches or read `config.Config`. Test binaries construct caches via `init_test.go` files.

Besides the entity caches above there are player, s2cell, weather-consensus and GetMapForts caches (`decoder/main.go`), the device location cache (`deviceList.go`) and the encounter stats cache (`encounter_cache/`).

### Configuration

- **Fort caches**: jittered per-entry TTL (`fortCacheEntryTTL`): ~60–70 min normally, 25–27 h when `config.Config.FortInMemory` is enabled (keeps forts resident for R-tree operations). Jitter spreads a restart cohort's expiry so downstream work (tree deletes, tracker events, DB reloads) arrives as a stream, not a burst.
- **Pokemon cache**: per-entry TTL from `remainingDuration`, `TouchOnHit: false`. A pokemon whose expiry comes from its spawnpoint (verified, or derived from the spawn id with `derive_despawn`) stays until expiry + grace (60 s verified, 5 min derived), clamped to 1 minute once at/past despawn. Others get 55–65 min with per-pokemon jitter.
- **Tappable cache**: per-entry TTL `expire_timestamp` + 60 s (1 min floor), 60 min without an expiry, no touch-on-hit (`tappableCacheTTL`); every save `Set`s it (re-caches a tappable evicted mid-save), including a clean DB-loaded one not yet indexed.
- **All other caches**: 60-minute TTL (weather consensus: 2 hours; GetMapForts: 5 minutes).

### Eviction Callbacks and the Tree Writer

Fort, pokemon and tappable caches register eviction callbacks that clean up the lookup-cache entry inline and hand the R-tree mutation to an ordered batching worker (`decoder/rtree_evictor.go`). Important facts about this path:

- Eviction callbacks arrive on each cache's single dispatcher goroutine (see `ottercache/cache.go`) and can race with saves. The pokemon callback takes the entity lock and skips cleanup if the pokemon was re-cached. The fort callback holds `fortTreeMutex` while checking the type's cache and the shared lookup. It skips cleanup if the fort is cached again, the lookup is gone, or another fort type owns the entry.
- **All runtime pokemon tree mutations go through the writer** — new-record inserts, position moves (delete+insert pairs), rehydration inserts, the eviction-race self-heal, and eviction deletes. Savers holding entity locks never touch `pokemonTreeMutex` (savers queued on it behind eviction drains and copy-on-write clones freeze every decoder; see `docs/design/2026-07-04-eviction-lock-contention.md`); only the worker and the ~1/s scan-snapshot refresh acquire it. Enqueue order is apply order; deletes match on (coords, id) so stale duplicates are no-ops; the rtree is a multiset so duplicate inserts self-correct. Startup preload uses direct inserts (pre-traffic) to avoid flooding the queue.
- **Fort saves** hold the entity lock while `storeFortIndex` takes `fortTreeMutex` to refresh the lookup on every save and update the tree on insert or move. Record deletions remove the point directly. Cache evictions queue a delete, which `flushFortTreeEvictions` skips if a live record has reclaimed the point.
- Mutations apply in batches (~512 per tree-mutex acquisition), so the tree may briefly hold a ghost point (harmless — scans consult the lookup cache) or a duplicate point for a re-added id (scan paths dedupe matched ids).
- A save that finds its lookup entry missing re-queues the tree insert (`savePokemonRecordAsAtTime`), self-healing the eviction/re-add race.

## Locking Model

### Entity-Level Mutex

Each entity instance has its own mutex (`TrackedMutex`). All access to entity fields goes through `get*Record*` functions that return `(entity, unlockFunc, error)`. The caller MUST call the returned unlock function.

### Record Access Patterns

Four access patterns, from lightest to heaviest:

1. **`Peek*Record`** — Cache-only lookup, no DB fallback. Returns locked entity or nil. Used for read-only API queries where missing data is acceptable.

2. **`get*RecordReadOnly`** — Cache lookup with DB fallback on miss. Acquires lock but does NOT snapshot old values. Used for read-only access that needs complete data.

3. **`get*RecordForUpdate`** — Calls ReadOnly internally, then snapshots old values for webhook comparison. Used when modifying an existing entity.

4. **`getOrCreate*Record`** — Atomically creates a new cache entry if absent (via `GetOrSetFunc`), then locks and loads from DB if marked as new record. Always snapshots. Used when the entity may not exist yet.

### Atomic Cache Population

`GetOrSetFunc` ensures only one goroutine creates a given cache entry. If two goroutines race to create the same entity, one wins and the other gets the winner's instance. Both then lock the same mutex, serializing their updates.

### Lock Ordering

**Never hold two entity locks simultaneously.** When multiple entities must be accessed (e.g., pokestop-to-gym conversion copying shared fields), release the first lock before acquiring the second. The pattern is: lock A → copy needed data → unlock A → lock B → apply data → unlock B.

If you must reason about lock priority (e.g., choosing which to acquire first), use this ordering by dependency:

```
1. Pokestop / Gym      (peers — never lock both at once)
2. Station
3. Incident             (references Pokestop for lat/lon/name)
4. Pokemon              (references Pokestop, Spawnpoint)
5. Spawnpoint
6. Weather
7. Route
8. Tappable
```

In practice most code only locks a single entity. The cases where two interact:
- **Incident/Pokemon save** → briefly locks Pokestop to copy lat/lon/name, then releases
- **Fort type conversion** → copies shared fields from one fort type to the other with release-between

## Write-Behind Queues

### Architecture

Each entity type has a `TypedQueue[K, T]` that batches and coalesces writes:

1. **Enqueue**: Takes a snapshot of the entity's Data struct (value copy) and adds it to a pending map keyed by entity ID. If the same entity is enqueued again before flushing, the entry is updated in-place (coalescing).

2. **Dispatch**: A processing loop checks for entries whose `ReadyAt` time has passed, moves them to a batch buffer.

3. **Flush**: When the batch reaches `BatchSize` (`tuning.write_behind_batch_size`, default 50) or `BatchTimeout` (`tuning.write_behind_batch_timeout`, default 100ms) elapses, the batch is flushed via a bulk `INSERT ... ON DUPLICATE KEY UPDATE` SQL statement. Before flushing, entries are sorted by key for deterministic lock ordering, which avoids deadlocks when two batches touch overlapping rows. Queue keys are `comparable`, not `cmp.Ordered` (`FortId` is a fixed-width struct, which no ordered constraint admits), so each queue supplies an explicit `KeyCompare func(a, b K) int` — `cmp.Compare` for scalar keys, `FortId.Compare` for fort ids. `FortId.Compare` orders identically to the varchar column, so the flush order matches the database's key order.

4. **Concurrency**: All queues share a `SharedLimiter` that caps total concurrent DB writers (`tuning.write_behind_worker_count`, default 16). This prevents overwhelming the database connection pool.

5. **Deadlock retry**: MySQL deadlock errors (1213) trigger up to 3 retries with linear backoff (50/100/150 ms).

### Pokemon Delay

Wild and nearby pokemon use a 30-second write delay (`wildPokemonDelay`). When a wild pokemon is first seen in a GMO, it's enqueued with `delay = 30s`, giving time for an encounter request to arrive with IV/CP/level data. If an encounter arrives within the window, the queue entry is updated in-place with the richer data. Encounter-sourced pokemon write immediately (delay = 0).

### Database

**Golbat targets MariaDB.** MySQL may work but is not tested. SQL syntax, migrations, and batch upsert queries are written for MariaDB compatibility.

#### Connection Split

`DbDetails` has two handles: **`PokemonDb`** for the pokemon table and **`GeneralDb`** for everything else. `main.go` currently assigns the same `*sqlx.DB` pool to both, so they share one pool (`database.max_pool`, default 100). Keep using the right handle: the pokemon write-behind queue and pokemon queries go through `PokemonDb`, so the split can be restored without touching call sites.

## Decode-Path Workers

Work that would otherwise serialize the decode goroutines (up to 96 by default) on a global
lock runs on dedicated single-worker pipelines fed by channels:

| Worker | Channel | Full-channel behavior |
|--------|---------|----------------------|
| Tree writers (`rtree_evictor.go`) | 262144 pokemon, 65536 fort/tappable | Savers: blocking send (bounded by the raw limiter). Eviction callbacks: `TryEnqueue`, drop + log (a dropped delete leaves a ghost point that scans tolerate) |
| Stats aggregation (`stats.go`) | 262144 | **Drop + count** (stats are loss-tolerant) |
| Fort tracker (`fort_tracker.go`) | 8192 | **Drop + count** (staleness needs an hour of absence) |
| Derivation modifier learner (`derive_modifiers_runtime.go`) | 16384 | **Drop + count** (learning is loss-tolerant; channel carries pointer-free `modifierEvent`) |

**Invariant: never add a blocking send from the decode path to a worker
whose throughput can fall below the event rate.** A saturated worker with
blocking producers produced a production fill-drain limit cycle (all
decoders frozen at the enqueue for 3–5s every ~30s). Loss-tolerant paths
drop and count (`util.DropReporter` aggregates to one log line/second;
stats drops and cache eviction-event drops have Prometheus counters —
the latter is the one loss with no self-heal, leaking lookup entries
until restart; tree-delete and fort-tracker drops are log-only because
scans/rescans self-heal them, and derivation-modifier learner drops are
log-only because a dropped check only delays learning — later checks
supply the evidence). The stats worker drains in
batches of 512 and takes `pokemonStatsLock` once per batch; geofence
reloads clear the stats maps via an in-band barrier event so queued
events with pre-reload area names drain into the old maps.

Worker queue depths are exported every 10s as
`golbat_worker_backlog{worker}` and warn at >50% capacity.

## Webhooks

### Types

| Config String | Webhook Type | Payload Type |
|---------------|-------------|--------------|
| `pokemon_iv` | PokemonIV | `pokemon` |
| `pokemon_no_iv` | PokemonNoIV | `pokemon` |
| `pokemon` | Both IV types | `pokemon` |
| `gym` | GymDetails | `gym_details` |
| `raid` | Raid | `raid` |
| `quest` | Quest | `quest` |
| `pokestop` | Pokestop | `pokestop` |
| `invasion` | Invasion | `invasion` |
| `weather` | Weather | `weather` |
| `fort_update` | FortUpdate | `fort_update` |
| `max_battle` | MaxBattle | `max_battle` |
| `raid_lobby` | RaidLobby | `raid_lobby` |
| `max_battle_lobby` | MaxBattleLobby | `max_battle_lobby` |
| `tappable` | Tappable | `tappable` |

`tappable` covers reward tappables only, sent when a reward type is first recorded (`rewardChanged`, set in `setRewards`); encounter tappables go out as `pokemon` webhooks. Payload follows the `pokemon` hook's field names (`webhooks.md`).

### Dispatch Flow

1. After saving an entity, the save function calls webhook creation functions (e.g., `createPokemonWebhooks`, `createGymFortWebhooks`).
2. These build a webhook payload struct and call `webhooksSender.AddMessage(type, payload, areas)`.
3. The sender accumulates messages in typed collections.
4. Every 1 second, `Flush()` sends all accumulated messages to each configured webhook endpoint as a batched JSON POST.
5. Messages are filtered by area — a webhook configured for specific areas only receives messages from matching geofences.

### Fort Change Webhooks

Fort updates (new/edit/removal) go through `CreateFortWebHooks(old, new, change)`:
- **NEW**: Sends new fort data. Triggered when `newRecord` is true.
- **EDIT**: Compares old vs new for name, description, image URL (path-only comparison), and location (with float tolerance). Only sends if actual changes detected.
- **REMOVAL**: Sends old fort data. Triggered by fort tracker stale detection.

The `oldValues` for EDIT comparison come from `snapshotOldValues()` called at lock acquisition time.

## In-Memory Fort Tracking

### Purpose

The fort tracker detects when forts are removed from the game or converted between types (pokestop ↔ gym), using S2 cell-level tracking of which forts exist.

### Data Model

```
FortTracker
  ├── cells: map[uint64]*FortTrackerCellState    // S2 cell → {lastSeen, pokestops set, gyms set}
  └── forts: map[FortId]*FortTrackerLastSeen      // fort ID → {cellId, lastSeen, isGym}
```

### Detection Flow

1. Each GMO response contains S2 cell IDs and the forts within them.
2. `CheckRemovedForts()` queues the GMO's cell contents to the tracker worker, which calls `ProcessCellUpdate()` for each cell.
3. For each cell, forts in the previous state but NOT in the current GMO are candidates for removal.
4. If a fort has been missing for longer than `staleThreshold` (`cleanup.forts_stale_threshold`, default 1 hour) and for at least `cleanup.forts_min_miss_count` cell scans (default 1), it's marked as stale and deleted via `clearFortWithLock`.
5. If a pokestop ID appears in the gym set (or vice versa), it's detected as a type conversion — the old type is marked deleted (but not removed from the tracker).

### API

- `GET /api/fort-tracker/cell/{cell_id}` — returns forts in an S2 cell
- `GET /api/fort-tracker/forts/{fort_id}` — returns a fort's cell and last-seen timestamp

## Spatial Indexes (R-trees)

### Two-Level Architecture

Pokemon, fort and tappable spatial queries use the same two-level pattern to avoid holding entity locks during search:

1. **R-tree** (`rtree.RTreeG`): Maps `[lon, lat]` points to entity IDs. Provides fast bounding-box searches.
2. **Lookup cache** (`xsync.Map`): Maps entity IDs to lightweight structs containing only the fields needed for filter matching. Lock-free concurrent reads.

This separation means a scan of 100,000 pokemon in a bounding box only touches the R-tree and lookup cache — no entity mutexes are acquired until the final step of building API results for the matched subset.

### Pokemon R-tree (`pokemonRtree.go`)

**PokemonLookup** stores: PokemonId, Form, Weather, IVs (Atk/Def/Sta), Level, CP, Gender, Size, Iv percentage, HasEncounterValues flag. Uses `-1` sentinel for missing nullable values.

**PokemonPvpLookup** stores: best PVP rank in Little/Great/Ultra leagues.

**Lifecycle**:
- Tree insert queued through the tree writer when first saved or loaded from DB on cache miss (`pokemonRtreeUpdatePokemonOnGet`); preload inserts directly (`pokemonRtreePreloadInsert`)
- Lookup entry updated synchronously on every save via `updatePokemonLookup()` which also recalculates PVP rankings
- Tree delete queued via cache eviction callback when pokemon TTL expires

### Tappable R-tree (`tappableRtree.go`)

**TappableLookup** (32 bytes, size-pinned) stores lat/lon, expiry (uint32), count, reward type (index into the 15 `LootItemProto` oneof names), item id, reward species and encounter species; `-1` = absent. Always on, no config flag.

- All runtime tree mutations go through `tappableTreeEvictor` (savers never take `tappableTreeMutex`); preload inserts directly.
- Eviction callback takes the entity lock, skips a re-cached tappable, else drops the lookup and `TryEnqueue`s the tree delete.
- `POST /api/tappable/scan`: bbox + DNF clauses over `reward_type` (names; unknown → 400), `item_id`, `reward_pokemon_id`, `pokemon_id` (negative ids → 400), `count` range (first loot item); expired tappables are skipped; limit clamped by `tuning.max_tappable_results` (default 9000, reported in `/api/status`).
- `GET /api/tappable/available`: maintained max-expiry index (`decoder/tappable_availability.go`, same helpers as fort availability) of live `(reward_type, item_id, reward_pokemon_id)` options and encounter species, observed on every index update and preload; no-expiry tappables count for 60 min. HTTP only (GolbatApi has no availability RPCs). `features.tappable_scan` in `/api/status`.

### Fort R-tree (`fortRtree.go`)

**FortLookup** stores a union of fields across all fort types: type indicator, location, power-up level, AR eligibility, plus type-specific fields:
- **Gym**: team, slots, raid level/pokemon/timestamps
- **Pokestop**: lure, quest rewards (both AR and non-AR), incident data, contest data
- **Station**: battle level/pokemon/timestamps

Enabled by `config.Config.FortInMemory`. Fort cache TTL is extended to 25–27 hours to keep entries resident.

**Incident data** on FortLookup is updated separately via `updatePokestopIncidentLookup()` because incidents load after pokestops during preload, and incident updates come through a different code path than pokestop updates.

**Fort id representation (fort scans are low-traffic today):** fort IDs are `decoder.FortId`, a 17-byte `comparable` value type (`struct{ Guid [16]byte; Suffix uint8 }`) used directly as the cache key, map key, and R-tree payload, with string conversion at the DB/JSON/webhook boundaries. Compared with string keys this avoids hashing ~35-byte strings per Load, comparing them per bucket walk, and holding ~2M pointer-carrying string objects in the R-tree for every GC mark, without a global intern table. If fort scans ever reach pokemon-like volumes, interning fort IDs to dense integers on top of the value type is the next lever. Design record: `docs/design/2026-08-18-fortid-value-type-design.md`.

### Scanning and DNF Filters

#### Pokemon Scan

Three API versions exist (V1/V2/V3), all following the same pattern:

1. Take the shared read-only tree snapshot (`refreshTreeSnapshot`, refreshed at most once per second — scans never copy the tree per request and hold no lock while searching; hits are re-verified against the live lookup cache, so ≤1s staleness only affects candidate discovery)
2. `rtree.Search(minLon, minLat, maxLon, maxLat)` to get candidate pokemon IDs
3. For each ID, load `PokemonLookup` + `PokemonPvpLookup` from lookup cache
4. Apply DNF filter matching
5. Collect matching IDs up to a configurable limit
6. For matched IDs, call `peekPokemonRecordReadOnly()` to lock and build full API results. The optional `updated_after` request field is applied here, on the locked record (`forEachLivePokemonResult`), never in the tree walk: it costs no lookup-cache bytes, and in exchange `examined`/`skipped`/`limit_reached` describe the pre-gate set. The fort collectors (`collect*Results`) apply the same gate.

**DNF filters: precedence, not a flat OR.** Clauses are grouped by the pokemon/form keys they list (`{pokemonId, form}`; no pokemon list = the "everything else" group at `{-1, -1}`). A pokemon is matched against the most specific group that exists for it:
1. Exact `{pokemonId, form}`
2. Species with any form: `{pokemonId, -1}`
3. Everything else: `{-1, -1}`

Within that group a clause matches if all its conditions hold (OR of ANDs). A less specific group never applies to a pokemon that has a more specific one: the generic group means *everything else*, which is what lets a client hide or restrict a species without enumerating the complement; a client that wants a shared clause to also apply to such a species lists it under that key too (ReactMap does). This was designed in with the DNF API (#134) and is pinned by `api_pokemon_semantics_test.go`; #414/#416 read it as a bug and were reverted — see #417 and the "Filter semantics" section of `api.md`. **Never merge groups server-side**: copying generic clauses into species buckets is O(species × generic clauses) per request before any scanning happens. Fort filters are the other model: a plain OR over every clause.

The grouping is also the performance lever: a candidate costs at most three map probes and evaluates only the applicable clauses, however many per-species rules the request carries.

#### Fort Scan

`internalGetForts()` and `internalGetFortsCombined()` follow the same pattern:

1. Take the shared fort tree snapshot (same 1s-refresh mechanism as pokemon)
2. Bounding-box search for fort IDs
3. Load `FortLookup` from lookup cache
4. Apply `isFortDnfMatch()` which checks fort type, then type-specific fields:
   - **Gym**: raid level, raid pokemon, raid expiry timestamp
   - **Pokestop**: quest rewards (unified AR/non-AR matching), incidents, lures, contests
   - **Station**: battle level, battle pokemon, battle expiry, `station_active`
     (not inactive and inside the start/end window at filter time),
     `battle_available` (the `is_battle_available` flag only). The three
     lookup fields behind these sit in `FortLookup`'s tail padding — zero
     growth, pinned by `TestFortLookupSizeUnchangedByStationAvailability`.
5. Lock and load full entity records for matched IDs

The `FortCombinedScanEndpoint` scans all three fort types in one pass and splits results by type. Each type group carries its own `limit` (clamped by `max_fort_results`); a type stops accepting matches at its limit while the walk keeps filling the others, and the walk ends when every requested type is full or the top-level `limit` (an overall cap) is hit. The response reports `examined` and `limit_reached` per type (`gyms_stats` etc.; zero for an excluded type) alongside the unchanged top-level counters; top-level `limit_reached` means any type or the overall cap was reached.

#### Fort Availability (maintained, not scanned)

The `/api/{pokestop,gym,station}/available` and combined `/api/fort/available` endpoints answer "which distinct filter options are active on any resident fort right now?" (lures, showcases, invasions, raids, battles). These are served from **maintained max-expiry indexes** (`decoder/fort_availability.go`), NOT a `fortLookupCache.Range` scan:

- Each fort update function (`updatePokestopLookup` → lures/showcases, `updatePokestopIncidentLookup` → invasions, `updateGymLookup` → raids, `updateStationLookupWithBattles` → battles) calls an `observe*` that records each active option's *latest* expiry in a small `xsync.Map[optionKey, maxExpiry]` (atomic keep-larger; already-expired observations ignored). These hooks fire during preload too, warming the maps at startup.
- Reads (`GetAvailable*`) use the strong `Map.Range` (not `RangeRelaxed`), emit keys with `exp > now`, and **prune-on-read conditionally** (`Compute` delete-if-still-`<= now`, never a blind `Delete`, so a concurrent refresh isn't dropped).
- **Quests are the exception**: a quest can be *retracted* mid-life (`RemoveQuestsWithinGeofence`, event swap) while its daily `quest_expiry` is still hours away — max-expiry is monotonic and can't retract — so quests use the `reconcile` count aggregate (`questConditionCount` / `reconcileFortQuestConditions`), never the index. `GetAvailablePokestops` sources quests from `GetAvailableQuestConditions()`.
- Accepted trade-off: no periodic reconcile sweep, so a replaced option (egg→hatch, grunt confirm) can over-report until its own expiry passes — bounded and self-healing. Design: `docs/design/2026-07-17-maintained-fort-availability-design.md`.

## Geofence Matching

Area attribution (stats, webhook filtering) matches points against Koji /
file geofences via two layers:

1. **S2 cell fast path** (`geo/s2_lookup.go`, `tuning.s2_cell_lookup`):
   fences are pre-classified into interior cells (stored at coarse levels
   10–15, looked up via parent walk) and edge cells. Interior hit → area
   names with no polygon math; edge cell or miss → fall through to layer 2.
   Loops are `Normalize()`d (CW GeoJSON rings would otherwise cover the
   planet); hole rings exclude or edge the cells they touch. The lookup is
   built **asynchronously** (takes ~1 min for large projects) — during a
   build/reload window the fast path is nil and everything uses layer 2.
2. **Compiled polygons** (`geo/geofence_compiled.go`): exact
   point-in-polygon with cached ring bounds (~5× faster than orb's
   `planar.RingContains`, which recomputes bounds per call). Differentially
   tested against orb.

Reloads (`ReadGeofences`) are serialized under a mutex, skipped entirely
when the fetched content hash is unchanged, and stale async S2 builds are
discarded via a generation counter with publication under `s2PublishMu`.
A Koji outage at boot degrades (no area matching until a successful
reload) instead of failing startup.

## Preload

Startup (`main.go`) creates the fort tracker (`InitFortTracker`), repairs spawnpoints stored at 0,0 (`RepairZeroLocationSpawnpoints`), then picks one of three loads (`decoder/preload.go`):

- **`preload = true`** → `Preload(db, fort_in_memory)`, in two phases:
  1. In parallel: non-deleted pokestops and gyms (cache, fort tracker, and the fort R-tree + lookup when `fort_in_memory`), stations (cache, plus R-tree when `fort_in_memory`), recently seen spawnpoints, and unexpired tappables (cache + tappable R-tree, always).
  2. In parallel, once phase 1 is done: non-expired station battles (need `stationCache`) and active incidents (**must follow pokestops**: `updatePokestopIncidentLookup` needs the pokestop's `FortLookup` entry).
- **`preload = false`, `fort_in_memory = true`** → `PreloadForts`: pokestops, gyms and stations in parallel with the R-tree, then station battles. No incidents, spawnpoints or tappables.
- **Neither** → `LoadFortsFromDB` loads only the fort tracker's minimal data.

Pokemon are not part of these. With `pokemon_memory_only` and `preserve_pokemon`, pokemon are written to the database on shutdown (unless skipped via the API) and `PreloadPreservedPokemon` restores the unexpired ones (cache + pokemon R-tree, direct inserts) after the preload above.
