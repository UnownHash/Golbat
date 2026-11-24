package config

import (
	"time"

	"golbat/geo"
)

type configDefinition struct {
	Port                    int        `koanf:"port"`
	GrpcPort                int        `koanf:"grpc_port"`
	Webhooks                []Webhook  `koanf:"webhooks"`
	Database                database   `koanf:"database"`
	Logging                 logging    `koanf:"logging"`
	Pyroscope               pyroscope  `koanf:"pyroscope"`
	Prometheus              Prometheus `koanf:"prometheus"`
	PokemonMemoryOnly       bool       `koanf:"pokemon_memory_only"`
	PokemonInternalToDb     bool       `koanf:"pokemon_internal_to_db"`
	PreserveInMemoryPokemon bool       `koanf:"preserve_pokemon"` // Save/restore pokemon cache on shutdown/startup
	StoreUsername           bool       `koanf:"store_username"`   // Persist the reporting account on the pokemon row (default off)
	Preload                 bool       `koanf:"preload"`          // Pre-load forts, stations, spawnpoints into cache on startup
	FortInMemory            bool       `koanf:"fort_in_memory"`   // Keep forts in memory with rtree for spatial lookups
	// DittoDerivation: mark a sighting as a Ditto when its encounter id
	// derives one (see derive/encounter's DittoCandidateRoll and
	// decoder.dittoCandidateThreshold), rather than waiting for a real
	// encounter to confirm it via cross-boost scan history. Default true; it
	// exists to switch the derivation off if the game's algorithm changes.
	DittoDerivation bool `koanf:"ditto_derivation"`
	// DittoPool overrides the published disguise pool when non-empty. Each
	// entry is "<species>" or "<species>:<form>"; a bare species means that
	// species' NORMAL form and form 0. See config.toml.example and InitDittoPool.
	DittoPool []string `koanf:"ditto_pool"`
	// DeriveIv: fill IVs, level, size and moves on a sighting by replaying the
	// game's own PRNG from the encounter id, instead of leaving them absent
	// until a real encounter arrives. Default true. Turning it off restores
	// stock behaviour for those fields; despawn-time derivation is separate
	// and unaffected.
	DeriveIv bool `koanf:"derive_iv"`
	// DeriveStrong: with DeriveIv on, also derive strong (mighty) Pokemon's
	// IVs, level, size and moves, whose walk differs from an ordinary
	// encounter's (encounter.ForStrong). Default true. Off
	// leaves a strong Pokemon's values absent until a real encounter, as
	// before; checkDerivation still scores the walk either way.
	DeriveStrong bool `koanf:"derive_strong"`
	// DeriveDespawn: give a pokemon or tappable at a spawnpoint with no
	// observed despawn second an unverified expiry derived from its spawn id,
	// instead of the 20-minute guess. Default true; it exists to switch the
	// derivation off if the game's algorithm changes. Observed despawn
	// seconds are used either way.
	DeriveDespawn bool `koanf:"derive_despawn"`
	// DerivationLog: emit one [DERIVE] line for each encounter where the
	// derivation disagrees with what the game reported, or the Ditto signals
	// disagree with each other. Off by default: it is an analysis corpus, not
	// operational output.
	// The Prometheus derivation_* counters and the [DITTO] unknown-disguise
	// warning are independent of this and always on.
	DerivationLog bool `koanf:"derivation_log"`
	// DerivationEvents: opt-in on-disk log of derivation deviations and
	// per-bucket agreement summaries, separate from DerivationLog.
	DerivationEvents derivationEvents `koanf:"derivation_events"`
	// DerivationModifiers: opt-in live learner that detects event modifiers
	// (level offset, forced move, moved size cuts) from encounter checks and
	// applies confirmed ones to derived values. Inert unless DeriveIv is on.
	DerivationModifiers derivationModifiers `koanf:"derivation_modifiers"`
	Cleanup             cleanup             `koanf:"cleanup"`
	RawBearer           string              `koanf:"raw_bearer"`
	ApiSecret           string              `koanf:"api_secret"`
	ApiDocs             bool                `koanf:"api_docs"` // Serve /docs, /openapi.json and /schemas (no secret required)
	Pvp                 pvp                 `koanf:"pvp"`
	Koji                koji                `koanf:"koji"`
	Tuning              tuning              `koanf:"tuning"`
	Weather             weather             `koanf:"weather"`
	ScanRules           []scanRule          `koanf:"scan_rules"`
	StatsIntervals      statsIntervals      `koanf:"stats_intervals"`
}

func (configDefinition configDefinition) GetWebhookInterval() time.Duration {
	// not currently configurable.
	return time.Second
}

func (configDefinition configDefinition) GetWebhooks() []Webhook {
	return configDefinition.Webhooks
}

func (configDefinition configDefinition) GetPrometheus() Prometheus {
	return configDefinition.Prometheus
}

type koji struct {
	Url         string `koanf:"url"`
	BearerToken string `koanf:"bearer_token"`
}

// derivationEvents configures the derivation events log: JSON-lines files, one
// per UTC day, holding each deviation plus per-bucket agreement summaries.
type derivationEvents struct {
	Enabled       bool   `koanf:"enabled"`
	Dir           string `koanf:"dir"`            // output directory, default "logs"
	BucketMinutes int    `koanf:"bucket_minutes"` // summary bucket width, default 15
	RetainDays    int    `koanf:"retain_days"`    // days of files kept, default 14
	// Checks is "deviations" (default: deviation rows, and checks whose
	// published values differ from the base derivation) or "all" (every
	// check, plus a sighting row per first sighting sent to the learner).
	Checks string `koanf:"checks"`
}

// derivationModifiers configures the derivation modifier learner
// (docs/design/2026-11-17-derivation-modifiers-live-design.md).
type derivationModifiers struct {
	Enabled bool `koanf:"enabled"`
	// Start deviations within WindowSeconds open a candidate; Confirm of them
	// confirm it once it covers its zone (more than half of the zone's last
	// 16 checks, at least Confirm of them) or venue cells. Both at most 16.
	// The former end and zone_wide_cells keys are ignored with a warning.
	Start   int `koanf:"start"`   // default 3
	Confirm int `koanf:"confirm"` // default 10
	// WindowSeconds bounds how far apart pending deviations may be;
	// UnseenSeconds ends a modifier whose scope was not seen where it covers.
	WindowSeconds int `koanf:"window_seconds"` // default 1800
	UnseenSeconds int `koanf:"unseen_seconds"` // default 3600
}

type cleanup struct {
	Pokemon             bool  `koanf:"pokemon"`
	Quests              bool  `koanf:"quests"`
	Incidents           bool  `koanf:"incidents"`
	StationBattles      bool  `koanf:"station_battles"`
	Tappables           bool  `koanf:"tappables"`
	Stats               bool  `koanf:"stats"`
	StatsDays           int   `koanf:"stats_days"`
	DeviceHours         int   `koanf:"device_hours"`
	FortsStaleThreshold int64 `koanf:"forts_stale_threshold"` // seconds, default 3600 (1 hour)
	FortsMinMissCount   int   `koanf:"forts_min_miss_count"`  // consecutive cell-scan misses before staleness (default 1)
}

type Webhook struct {
	Url              string            `koanf:"url"`
	Types            []string          `koanf:"types"`
	Areas            []string          `koanf:"areas"`
	ExcludeAreas     []string          `koanf:"exclude_areas"`
	Headers          []string          `koanf:"headers"`
	HeaderMap        map[string]string `koanf:"-"`
	AreaNames        []geo.AreaName    `koanf:"-"`
	ExcludeAreaNames []geo.AreaName    `koanf:"-"`
}

type pvp struct {
	Enabled               bool   `koanf:"enabled"`
	IncludeHundosUnderCap bool   `koanf:"include_hundos_under_cap"`
	LevelCaps             []int  `koanf:"level_caps"`
	RankingComparator     string `koanf:"ranking_comparator"`
}

type pyroscope struct {
	ApplicationName      string `koanf:"application_name"`
	ServerAddress        string `koanf:"server_address"`
	BasicAuthUser        string `koanf:"basic_auth_user"`
	BasicAuthPassword    string `koanf:"basic_auth_password"`
	Logger               bool   `koanf:"logger"`
	MutexProfileFraction int    `koanf:"mutex_profile_fraction"`
	BlockProfileRate     int    `koanf:"block_profile_rate"`

	// Deprecated
	ApiKey string `koanf:"api_key"`
}

type Prometheus struct {
	Enabled        bool      `koanf:"enabled"`
	Token          string    `koanf:"token"`
	BucketSize     []float64 `koanf:"bucket_size"`
	LiveStats      bool      `koanf:"live_stats"`
	LiveStatsSleep int       `koanf:"live_stats_sleep"`
}

type logging struct {
	Debug bool `koanf:"debug"`
	// ApiRequestLogging logs the raw request/response bodies of every Huma-served
	// /api endpoint. Independent of Debug because these bodies can be very large;
	// off by default, enable only when debugging a specific caller.
	ApiRequestLogging bool `koanf:"api_request_logging"`
	SaveLogs          bool `koanf:"save_logs"`
	MaxSize           int  `koanf:"max_size"`
	MaxBackups        int  `koanf:"max_backups"`
	MaxAge            int  `koanf:"max_age"`
	Compress          bool `koanf:"compress"`
}

type database struct {
	Addr     string `koanf:"address"`
	User     string `koanf:"user"`
	Password string `koanf:"password"`
	Db       string `koanf:"db"`
	MaxPool  int    `koanf:"max_pool"`
}

type tuning struct {
	ExtendedTimeout                bool    `koanf:"extended_timeout"`
	MaxPokemonResults              int     `koanf:"max_pokemon_results"`
	MaxFortResults                 int     `koanf:"max_fort_results"`
	MaxTappableResults             int     `koanf:"max_tappable_results"`
	MaxPokemonDistance             float64 `koanf:"max_pokemon_distance"`
	ProfileRoutes                  bool    `koanf:"profile_routes"`
	ProfileContention              bool    `koanf:"profile_contention"` // Enable mutex/block profiling (has overhead)
	MaxConcurrentProactiveIVSwitch int     `koanf:"max_concurrent_proactive_iv_switch"`
	ReduceUpdates                  bool    `koanf:"reduce_updates"`
	WriteBehindStartupDelay        int     `koanf:"write_behind_startup_delay"`  // seconds, default: 120
	WriteBehindWorkerCount         int     `koanf:"write_behind_worker_count"`   // concurrent writers, default: 16
	WriteBehindBatchSize           int     `koanf:"write_behind_batch_size"`     // entries per batch, default: 50
	WriteBehindBatchTimeoutMs      int     `koanf:"write_behind_batch_timeout"`  // max wait for batch in ms, default: 100
	S2CellLookup                   bool    `koanf:"s2_cell_lookup"`              // Pre-compute S2 cell lookup for faster geofence matching. Trades memory (~60x geofence file size) for ~7x faster lookups, default: false
	RawProcessingConcurrency       int     `koanf:"raw_processing_concurrency"`  // max concurrent raw-proto processing goroutines; 0 = auto (4x CPUs, capped at 96), -1 = unlimited
	RawProcessingQueueFactor       int     `koanf:"raw_processing_queue_factor"` // parked decode queue cap, as a multiple of the concurrency limit; 0 = default (32). Sized to ride out brief DB stalls without shedding.
	SlowDbQueryMs                  int     `koanf:"slow_db_query_ms"`            // log [DB_SLOW] for entity queries and write-behind batch flushes slower than this (ms); 0 = default (1000), -1 = disabled
	GoGCPercent                    int     `koanf:"gogc_percent"`                // runtime GC target percent (Go default 100). Higher = fewer GC cycles, more peak heap: cost ~1/(1+n/100). Large-RAM instances with big live heaps can win 10%+ CPU at 300-400. 0 = leave Go default.
	GoMemLimitMiB                  int     `koanf:"go_mem_limit_mib"`            // runtime soft memory limit (GOMEMLIMIT), MiB. 0 = off.
}

type scanRule struct {
	Areas                    []string       `koanf:"areas"`
	AreaNames                []geo.AreaName `koanf:"-"`
	ScanContext              []string       `koanf:"context"`
	ProcessPokemon           *bool          `koanf:"pokemon"`
	ProcessWilds             *bool          `koanf:"wild_pokemon"`
	ProcessNearby            *bool          `koanf:"nearby_pokemon"`
	ProcessNearbyCell        *bool          `koanf:"nearby_cell_pokemon"`
	ProcessWeather           *bool          `koanf:"weather"`
	ProcessCells             *bool          `koanf:"cells"`
	ProcessPokestops         *bool          `koanf:"pokestops"`
	ProcessGyms              *bool          `koanf:"gyms"`
	ProcessStations          *bool          `koanf:"stations"`
	ProcessTappables         *bool          `koanf:"tappables"`
	ProactiveIVSwitching     *bool          `koanf:"proactive_iv_switching"`
	ProactiveIVSwitchingToDB *bool          `koanf:"proactive_iv_switching_to_db"`
}

type weather struct {
	ProactiveIVSwitching     bool `koanf:"proactive_iv_switching"`
	ProactiveIVSwitchingToDB bool `koanf:"proactive_iv_switching_to_db"`
}

type statsIntervals struct {
	PokemonStatsIntervalMinutes  int `koanf:"pokemon_stats_interval_minutes"`
	PokemonCountIntervalMinutes  int `koanf:"pokemon_count_interval_minutes"`
	RaidStatsIntervalMinutes     int `koanf:"raid_stats_interval_minutes"`
	InvasionStatsIntervalMinutes int `koanf:"invasion_stats_interval_minutes"`
	QuestStatsIntervalMinutes    int `koanf:"quest_stats_interval_minutes"`
}

var Config configDefinition
