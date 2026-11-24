package decoder

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"golbat/config"
	"golbat/db"
	"golbat/geo"
	"golbat/webhooks"

	"github.com/UnownHash/gohbem"
	"github.com/guregu/null/v6"
	log "github.com/sirupsen/logrus"
)

// wildPokemonDelay is how long wild Pokemon wait for encounter data before writing
const wildPokemonDelay = 30 * time.Second

// pokemonSelectColumns defines the columns for pokemon queries.
// Used by both single-row and bulk load queries to keep them in sync.
const pokemonSelectColumns = `id, pokemon_id, lat, lon, spawn_id, expire_timestamp, atk_iv, def_iv, sta_iv,
	golbat_internal, iv, move_1, move_2, gender, form, cp, level, strong, weather, costume, weight, height, size,
	display_pokemon_id, display_pokemon_form, is_ditto, pokestop_id, updated, first_seen_timestamp, changed, cell_id,
	expire_timestamp_verified, shiny, username, pvp, is_event, seen_type`

// peekPokemonRecordReadOnly acquires lock, does NOT take snapshot.
// Use for read-only checks which will not cause a backing database lookup
// Caller must use returned unlock function
func peekPokemonRecordReadOnly(encounterId uint64, caller string) (*Pokemon, func(), error) {
	if pokemon, ok := pokemonCache.Get(encounterId); ok {
		pokemon.Lock(caller)
		return pokemon, func() { pokemon.Unlock() }, nil
	}

	return nil, nil, nil
}

func loadPokemonFromDatabase(ctx context.Context, db db.DbDetails, encounterId uint64, pokemon *Pokemon) error {
	return timedDbQuery("loadPokemonFromDatabase", db.PokemonDb, func() error {
		err := db.PokemonDb.GetContext(ctx, pokemon,
			"SELECT "+pokemonSelectColumns+" FROM pokemon WHERE id = ?",
			strconv.FormatUint(encounterId, 10))
		getStatsCollector().IncDbQuery("select pokemon", err)
		return err
	})
}

// getPokemonRecordReadOnly acquires lock but does NOT take snapshot.
// Use for read-only checks, but will cause a backing database lookup
// Caller MUST call returned unlock function.
func getPokemonRecordReadOnly(ctx context.Context, db db.DbDetails, encounterId uint64, caller string) (*Pokemon, func(), error) {
	// If we are in-memory only, this is identical to peek
	if config.Config.PokemonMemoryOnly {
		return peekPokemonRecordReadOnly(encounterId, caller)
	}

	// Check cache first
	if pokemon, ok := pokemonCache.Get(encounterId); ok {
		pokemon.Lock(caller)
		return pokemon, func() { pokemon.Unlock() }, nil
	}

	dbPokemon := Pokemon{}
	err := loadPokemonFromDatabase(ctx, db, encounterId, &dbPokemon)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	dbPokemon.ClearDirty()

	// Atomically cache the loaded Pokemon - if another goroutine raced us,
	// we'll get their Pokemon and use that instead (ensuring same mutex)
	pokemon, found := pokemonCache.GetOrSetFuncTTL(encounterId, func() *Pokemon {
		// Only called if key doesn't exist - our Pokemon wins
		return &dbPokemon
	}, dbPokemon.remainingDuration(time.Now().Unix()))
	if !found {
		// Our dbPokemon won the insert. Index it out here — the GetOrSetFunc
		// closure runs under the cache's internal per-key synchronization and
		// must not take the tree mutex.
		pokemonRtreeUpdatePokemonOnGet(&dbPokemon)
	}
	pokemon.Lock(caller)
	return pokemon, func() { pokemon.Unlock() }, nil
}

// getPokemonRecordForUpdate acquires lock AND takes snapshot for webhook comparison.
// Use when modifying the Pokemon.
// Caller MUST call returned unlock function.
func getPokemonRecordForUpdate(ctx context.Context, db db.DbDetails, encounterId uint64, caller string) (*Pokemon, func(), error) {
	pokemon, unlock, err := getPokemonRecordReadOnly(ctx, db, encounterId, caller)
	if err != nil || pokemon == nil {
		return nil, nil, err
	}
	pokemon.snapshotOldValues()
	return pokemon, unlock, nil
}

// getOrCreatePokemonRecord gets existing or creates new, locked with snapshot.
// Caller MUST call returned unlock function.
func getOrCreatePokemonRecord(ctx context.Context, db db.DbDetails, encounterId uint64, caller string) (*Pokemon, func(), error) {
	// Create new Pokemon atomically - function only called if key doesn't exist
	pokemon, _ := pokemonCache.GetOrSetFunc(encounterId, func() *Pokemon {
		return &Pokemon{PokemonData: PokemonData{Id: Uint64Str(encounterId)}, newRecord: true}
	})
	pokemon.Lock(caller)

	if config.Config.PokemonMemoryOnly {
		pokemon.snapshotOldValues()
		return pokemon, func() { pokemon.Unlock() }, nil
	}

	if pokemon.newRecord {
		// We should attempt to load from database
		err := loadPokemonFromDatabase(ctx, db, encounterId, pokemon)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				pokemon.Unlock()
				return nil, nil, err
			}
		} else {
			// We loaded
			pokemon.newRecord = false
			pokemon.ClearDirty()
			pokemonRtreeUpdatePokemonOnGet(pokemon)

			// Rehydrated from DB: re-stamp the TTL (despawn-based / jittered) so the
			// entry doesn't keep the flat placeholder default — see remainingDuration.
			pokemonCache.Set(encounterId, pokemon, pokemon.remainingDuration(time.Now().Unix()))
		}
	}

	pokemon.snapshotOldValues()
	return pokemon, func() { pokemon.Unlock() }, nil
}

func savePokemonRecordAsAtTime(ctx context.Context, db db.DbDetails, pokemon *Pokemon, isEncounter, writeDB, webhook bool, now int64, username string) {
	if !pokemon.newRecord && !pokemon.IsDirty() {
		return
	}

	if pokemon.FirstSeenTimestamp == 0 {
		pokemon.FirstSeenTimestamp = uint32(now)
	}
	if pokemon.isNewRecord() && pokemon.PokemonId != 0 {
		learnerUnix, toLearner := submitDerivationModifierSighting(pokemon, now)
		if derivationEventsWriter != nil {
			ev := newDeriveEventSighting(pokemon, time.Unix(now, 0))
			ev.ToLearner, ev.LearnerUnix = toLearner, learnerUnix
			submitDerivationEvent(ev)
		}
	}

	pokemon.SetUpdated(null.IntFrom(now))
	if pokemon.isNewRecord() || pokemon.oldValues.PokemonId != pokemon.PokemonId || pokemon.oldValues.Cp != pokemon.Cp {
		pokemon.SetChanged(now)
	}

	changePvpField := false
	var pvpResults map[string][]gohbem.PokemonEntry
	// Pvp.Enabled as well as a non-nil instance: ohbem is also built for CP
	// whenever derivation is on, so its presence does not imply PVP was
	// asked for. Without this, turning PVP off would still rank, cache,
	// persist and serve — on every derived sighting, which is all of them.
	if o := ohbem.Load(); o != nil && config.Config.Pvp.Enabled {
		// Calculating PVP data - check for changes in pokemon properties that affect PVP rankings
		// For new records, always calculate; for existing, check if relevant fields changed
		shouldCalculatePvp := pokemon.AtkIv.Valid && (pokemon.isNewRecord() || pokemon.IsDirty())
		if shouldCalculatePvp {
			pvp, err := o.QueryPvPRank(int(pokemon.PokemonId),
				int(pokemon.Form.ValueOrZero()),
				int(pokemon.Costume.ValueOrZero()),
				int(pokemon.Gender.ValueOrZero()),
				int(pokemon.AtkIv.ValueOrZero()),
				int(pokemon.DefIv.ValueOrZero()),
				int(pokemon.StaIv.ValueOrZero()),
				float64(pokemon.Level.ValueOrZero()))

			if err == nil {
				pvpBytes, _ := json.Marshal(pvp)
				pokemon.Pvp = null.StringFrom(string(pvpBytes))
				changePvpField = true
				pvpResults = pvp
			}
		}
		if !pokemon.AtkIv.Valid && pokemon.isNewRecord() {
			pokemon.Pvp = null.NewString("", false)
			changePvpField = true
		}
	}

	var oldSeenType string
	if !pokemon.oldValues.SeenType.Valid {
		oldSeenType = "n/a"
	} else {
		oldSeenType = pokemon.oldValues.SeenType.ValueOrZero()
	}

	log.Debugf("Updating pokemon [%d] from %s->%s - newRecord: %t", pokemon.Id, oldSeenType, pokemon.SeenType.ValueOrZero(), pokemon.isNewRecord())

	// Capture isNewRecord before any state changes
	isNewRecord := pokemon.isNewRecord()

	if writeDB && !config.Config.PokemonMemoryOnly {
		// Prepare internal data if needed (must happen before queueing).
		//
		// Roll-marked records too, not only encounters: dittoRollMarked
		// travels in GolbatInternal and is set on a SIGHTING, before any
		// encounter exists, which is exactly when it needs persisting (an
		// encounter settles identity). A sighting has no scan history, so
		// this marshals one boolean, and only for roll-marked records.
		if config.Config.PokemonInternalToDb && (isEncounter || pokemon.dittoRollMarked) {
			pokemon.rewriteGolbatInternal()
		}

		// Debug logging happens here, before queueing
		if dbDebugEnabled {
			if isNewRecord {
				dbDebugLog("INSERT", "Pokemon", pokemon.Id.String(), pokemon.debug.fields())
			} else {
				dbDebugLog("UPDATE", "Pokemon", pokemon.Id.String(), pokemon.debug.fields())
			}
		}

		// Queue the write through the typed write-behind queue
		if pokemonQueue != nil {
			// Determine delay based on seen type
			// Wild/nearby Pokemon wait for potential encounter data, encounter writes immediately
			delay := time.Duration(0)
			// pokemon.SeenType.Valid guards the switch even though
			// SeenTypeCode's zero value is now SeenTypeCodeUnset (matches no
			// case below, so an unguarded read is harmless): belt and
			// braces, kept so the intent — an unset SeenType never delays a
			// write — stays explicit rather than relying on the sentinel.
			if pokemon.SeenType.Valid {
				switch pokemon.SeenType.Code {
				case SeenTypeCodeWild, SeenTypeCodeLureWild, SeenTypeCodeCell, SeenTypeCodeNearbyStop:
					delay = wildPokemonDelay
				}
			}
			pokemonQueue.Enqueue(pokemon.PokemonData, isNewRecord, delay)
		} else {
			// Fallback to direct write if queue not initialized
			_ = pokemonWriteDB(db, pokemon, isNewRecord)
		}
	} else {
		if dbDebugEnabled {
			dbDebugLog("MEMORY", "Pokemon", pokemon.Id.String(), pokemon.debug.fields())
		}
	}

	// Update pokemon rtree: queued through the single tree worker (ordered),
	// so this save never touches the tree mutex while holding the entity
	// lock — production dumps showed 90+ savers convoyed there behind
	// eviction drains. Scan visibility lags by worker latency (ms), well
	// inside the 1s snapshot staleness budget.
	addedToTree := false
	if isNewRecord {
		queuePokemonTreeInsert(pokemon)
		addedToTree = true
	} else if pokemon.Lat != pokemon.oldValues.Lat || pokemon.Lon != pokemon.oldValues.Lon {
		// Position changed - remove old point, add new (ordered pair)
		queuePokemonTreeRemove(uint64(pokemon.Id), pokemon.oldValues.Lat, pokemon.oldValues.Lon)
		queuePokemonTreeInsert(pokemon)
		addedToTree = true
	}

	lookupExisted := updatePokemonLookup(pokemon, changePvpField, pvpResults)
	if !lookupExisted && !addedToTree {
		// The lookup entry vanished for an existing pokemon: a cache
		// eviction fired while we held the entity lock and already removed
		// (or queued removal of) the tree point. Re-insert it so this live,
		// about-to-be-re-cached pokemon stays scannable; a queued eviction
		// delete pairs off against the older duplicate point.
		queuePokemonTreeInsert(pokemon)
	}

	// Webhooks and stats happen immediately (not queued)
	areas := MatchStatsGeofenceWithCell(pokemon.Lat, pokemon.Lon, uint64(pokemon.CellId.ValueOrZero()))
	if webhook {
		createPokemonWebhooks(ctx, db, pokemon, areas, username, now)
	}
	enqueuePokemonStatsEvent(pokemonStatsEvent{snap: pokemon.statsSnapshot(username), areas: areas, now: now})

	if dbDebugEnabled {
		pokemon.debug.reset()
	}
	pokemon.newRecord = false // After saving, it's no longer a new record
	pokemon.ClearDirty()

	pokemon.Pvp = null.NewString("", false) // Reset PVP field to avoid keeping it in memory cache

	if db.UsePokemonCache {
		pokemonCache.Set(uint64(pokemon.Id), pokemon, pokemon.remainingDuration(now))
	}
}

// pokemonWriteDB performs the actual database INSERT or UPDATE for a Pokemon
// This is called by both direct writes and the write-behind queue
func pokemonWriteDB(db db.DbDetails, pokemon *Pokemon, isNewRecord bool) error {
	ctx := context.Background()

	if isNewRecord {
		// Always include PVP field for inserts if it's set
		pvpField, pvpValue := "", ""
		if pokemon.Pvp.Valid {
			pvpField, pvpValue = "pvp, ", ":pvp, "
		}
		_, err := db.PokemonDb.NamedExecContext(ctx, fmt.Sprintf("INSERT INTO pokemon (id, pokemon_id, lat, lon,"+
			"spawn_id, expire_timestamp, atk_iv, def_iv, sta_iv, golbat_internal, iv, move_1, move_2,"+
			"gender, form, cp, level, strong, weather, costume, weight, height, size,"+
			"display_pokemon_id, display_pokemon_form, is_ditto, pokestop_id, updated, first_seen_timestamp, changed, cell_id,"+
			"expire_timestamp_verified, shiny, username, %s is_event, seen_type) "+
			"VALUES (\"%d\", :pokemon_id, :lat, :lon, :spawn_id, :expire_timestamp, :atk_iv, :def_iv, :sta_iv,"+
			":golbat_internal, :iv, :move_1, :move_2, :gender, :form, :cp, :level, :strong, :weather, :costume,"+
			":weight, :height, :size, :display_pokemon_id, :display_pokemon_form, :is_ditto, :pokestop_id, :updated,"+
			":first_seen_timestamp, :changed, :cell_id, :expire_timestamp_verified, :shiny, :username, %s :is_event,"+
			":seen_type)", pvpField, pokemon.Id, pvpValue), pokemon)

		getStatsCollector().IncDbQuery("insert pokemon", err)
		if err != nil {
			log.Errorf("insert pokemon: [%d] %s", pokemon.Id, err)
			pokemonCache.Delete(uint64(pokemon.Id))
			return err
		}
	} else {
		// Always include PVP field for updates if it's set
		pvpUpdate := ""
		if pokemon.Pvp.Valid {
			pvpUpdate = "pvp = :pvp, "
		}
		_, err := db.PokemonDb.NamedExecContext(ctx, fmt.Sprintf("UPDATE pokemon SET "+
			"pokestop_id = :pokestop_id, "+
			"spawn_id = :spawn_id, "+
			"lat = :lat, "+
			"lon = :lon, "+
			"weight = :weight, "+
			"height = :height, "+
			"size = :size, "+
			"expire_timestamp = :expire_timestamp, "+
			"updated = :updated, "+
			"pokemon_id = :pokemon_id, "+
			"move_1 = :move_1, "+
			"move_2 = :move_2, "+
			"gender = :gender, "+
			"cp = :cp, "+
			"atk_iv = :atk_iv, "+
			"def_iv = :def_iv, "+
			"sta_iv = :sta_iv, "+
			"golbat_internal = :golbat_internal,"+
			"iv = :iv,"+
			"form = :form, "+
			"level = :level, "+
			"strong = :strong, "+
			"weather = :weather, "+
			"costume = :costume, "+
			"first_seen_timestamp = :first_seen_timestamp, "+
			"changed = :changed, "+
			"cell_id = :cell_id, "+
			"expire_timestamp_verified = :expire_timestamp_verified, "+
			"display_pokemon_id = :display_pokemon_id, "+
			"display_pokemon_form = :display_pokemon_form, "+
			"is_ditto = :is_ditto, "+
			// COALESCE for the same reason as the batch upsert's seen_type
			// (writebehind_batch.go): a NULL means "this binary does not
			// recognise the stored value", not "clear it".
			"seen_type = COALESCE(:seen_type, seen_type), "+
			"shiny = :shiny, "+
			"username = :username, "+
			"%s"+
			"is_event = :is_event "+
			"WHERE id = \"%d\"", pvpUpdate, pokemon.Id), pokemon,
		)
		getStatsCollector().IncDbQuery("update pokemon", err)
		if err != nil {
			log.Errorf("Update pokemon [%d] %s", pokemon.Id, err)
			pokemonCache.Delete(uint64(pokemon.Id))
			return err
		}
	}
	return nil
}

// PokemonWebhook's IV/stat fields hold the same narrowed types as
// PokemonData rather than widening back to guregu/null's int64/float64:
// every field mirrors its storage width. The JSON a consumer receives is the
// same number either way.
type PokemonWebhook struct {
	SpawnpointId          string              `json:"spawnpoint_id"`
	PokestopId            string              `json:"pokestop_id"`
	PokestopName          *string             `json:"pokestop_name"`
	EncounterId           string              `json:"encounter_id"`
	PokemonId             int16               `json:"pokemon_id"`
	Latitude              float64             `json:"latitude"`
	Longitude             float64             `json:"longitude"`
	DisappearTime         int64               `json:"disappear_time"`
	DisappearTimeVerified bool                `json:"disappear_time_verified"`
	FirstSeen             int64               `json:"first_seen"`
	LastModifiedTime      null.Value[uint32]  `json:"last_modified_time"`
	Gender                null.Value[uint8]   `json:"gender"`
	Cp                    null.Value[uint16]  `json:"cp"`
	Form                  null.Value[uint16]  `json:"form"`
	Costume               null.Value[uint8]   `json:"costume"`
	IndividualAttack      null.Value[uint8]   `json:"individual_attack"`
	IndividualDefense     null.Value[uint8]   `json:"individual_defense"`
	IndividualStamina     null.Value[uint8]   `json:"individual_stamina"`
	PokemonLevel          null.Value[uint8]   `json:"pokemon_level"`
	Move1                 null.Value[uint16]  `json:"move_1"`
	Move2                 null.Value[uint16]  `json:"move_2"`
	Weight                null.Value[float32] `json:"weight"`
	Size                  null.Value[uint8]   `json:"size"`
	Height                null.Value[float32] `json:"height"`
	Weather               null.Value[uint8]   `json:"weather"`
	Capture1              float64             `json:"capture_1"`
	Capture2              float64             `json:"capture_2"`
	Capture3              float64             `json:"capture_3"`
	Shiny                 null.Value[bool]    `json:"shiny"`
	Username              null.String         `json:"username"`
	DisplayPokemonId      null.Value[uint16]  `json:"display_pokemon_id"`
	DisplayPokemonForm    null.Value[uint16]  `json:"display_pokemon_form"`
	IsEvent               int8                `json:"is_event"`
	SeenType              NullSeenType        `json:"seen_type"` // MarshalJSON matches null.String: a quoted string, or null
	Pvp                   json.RawMessage     `json:"pvp"`
}

func createPokemonWebhooks(ctx context.Context, db db.DbDetails, pokemon *Pokemon, areas []geo.AreaName, username string, now int64) {
	// seen_type moving into or out of an encounter type is compared as well
	// as species, weather and CP: it says whether the stats were observed.
	// With derivation on, the IVs are filled in on the first sighting, so an
	// upgrade to encounter can confirm them without moving species, weather
	// or CP, and without this the consumer would keep showing them as
	// unconfirmed for the rest of the pokemon's life. Other seen_type changes,
	// such as nearby to wild, are not news.
	//
	// So is the expiry, when the change is one a consumer acts on — see
	// expiryNewsForConsumers. A 60-minute pokemon's derived expiry is half an
	// hour early, and a consumer that never hears it moved hides a catchable
	// pokemon while the database and API show the right time.
	if pokemon.isNewRecord() ||
		pokemon.oldValues.PokemonId != pokemon.PokemonId ||
		pokemon.oldValues.Weather != pokemon.Weather ||
		pokemon.oldValues.Cp != pokemon.Cp ||
		encounteredSeenType(pokemon.oldValues.SeenType.Code) != encounteredSeenType(pokemon.SeenType.Code) ||
		pokemon.expiryNewsForConsumers(now) {

		spawnpointId := "None"
		if pokemon.SpawnId.Valid {
			spawnpointId = strconv.FormatUint(uint64(pokemon.SpawnId.ValueOrZero()), 16)
		}

		pokestopId := "None"
		if pokemon.PokestopId.Valid() {
			pokestopId = pokemon.PokestopId.String()
		}

		var pokestopName *string
		if pokemon.PokestopId.Valid() {
			pokestop, unlock, _ := getPokestopRecordReadOnly(ctx, db, pokemon.PokestopId, "createPokemonWebhooks")
			name := "Unknown"
			if pokestop != nil {
				name = pokestop.Name.ValueOrZero()
				unlock()
			}
			pokestopName = &name
		}

		var pvp json.RawMessage
		if pokemon.Pvp.Valid {
			pvp = json.RawMessage(pokemon.Pvp.ValueOrZero())
		}

		webhookUsername := resolveUsername(pokemon.Username, username)

		pokemonHook := PokemonWebhook{
			SpawnpointId:          spawnpointId,
			PokestopId:            pokestopId,
			PokestopName:          pokestopName,
			EncounterId:           pokemon.Id.String(),
			PokemonId:             pokemon.PokemonId,
			Latitude:              pokemon.Lat,
			Longitude:             pokemon.Lon,
			DisappearTime:         int64OrZero(pokemon.ExpireTimestamp),
			DisappearTimeVerified: pokemon.ExpireTimestampVerified,
			FirstSeen:             int64(pokemon.FirstSeenTimestamp),
			LastModifiedTime:      pokemon.Updated,
			Gender:                pokemon.Gender,
			Cp:                    pokemon.Cp,
			Form:                  pokemon.Form,
			Costume:               pokemon.Costume,
			IndividualAttack:      pokemon.AtkIv,
			IndividualDefense:     pokemon.DefIv,
			IndividualStamina:     pokemon.StaIv,
			PokemonLevel:          pokemon.Level,
			Move1:                 pokemon.Move1,
			Move2:                 pokemon.Move2,
			Weight:                pokemon.Weight,
			Size:                  pokemon.Size,
			Height:                pokemon.Height,
			Weather:               pokemon.Weather,
			// capture_1/2/3 have never been populated by any code path — the
			// setters existed but had no callers, and the columns were in
			// neither pokemonSelectColumns nor pokemonBatchUpsertQuery. The
			// payload keeps the fields at their long-standing value so
			// consumers see no change.
			Capture1:           0,
			Capture2:           0,
			Capture3:           0,
			Shiny:              pokemon.Shiny,
			Username:           webhookUsername,
			DisplayPokemonId:   pokemon.DisplayPokemonId,
			DisplayPokemonForm: pokemon.DisplayPokemonForm,
			IsEvent:            pokemon.IsEvent,
			SeenType:           pokemon.SeenType,
			Pvp:                pvp,
		}

		if pokemon.AtkIv.Valid && pokemon.DefIv.Valid && pokemon.StaIv.Valid {
			webhooksSender.AddMessage(webhooks.PokemonIV, pokemonHook, areas)
		} else {
			webhooksSender.AddMessage(webhooks.PokemonNoIV, pokemonHook, areas)
		}
	}
}
