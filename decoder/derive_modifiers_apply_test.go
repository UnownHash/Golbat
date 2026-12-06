package decoder

import (
	"context"
	"slices"
	"testing"

	"golbat/db"
	"golbat/derive/encounter"
	"golbat/pogo"

	"github.com/golang/geo/s2"
	"github.com/guregu/null/v6"
)

const (
	adjEid = uint64(8429844873227918432)
	// London and New York: two cells in two timezones.
	adjLatA, adjLonA = 51.5007, -0.1246
	adjLatB, adjLonB = 40.7128, -74.0060
	adjZoneA         = "Europe/London"
)

var (
	adjCellA = modifierCell(0, adjLatA, adjLonA)
	adjCellB = modifierCell(0, adjLatB, adjLonB)
	// adjCellFar is ~20 km north of adjCellA, under another level-10 cell.
	adjCellFar = modifierCell(0, adjLatA+0.2, adjLonA)
)

// withModifierIndex publishes an index built from mods for one test.
func withModifierIndex(t *testing.T, mods ...*derivationModifier) *modifierIndex {
	t.Helper()
	idx := buildModifierIndex(mods)
	derivationModifierIndex.Store(idx)
	t.Cleanup(func() { derivationModifierIndex.Store(nil) })
	return idx
}

func cellSet(cells ...s2.CellID) map[s2.CellID]struct{} {
	m := make(map[s2.CellID]struct{}, len(cells))
	for _, c := range cells {
		m[c] = struct{}{}
	}
	return m
}

// zoneWideIn is some venue cells for a fixture: listed, never coverage.
func zoneWideIn() map[s2.CellID]struct{} {
	return cellSet(adjCellA, adjCellA.Next(), adjCellFar)
}

// withSpread makes m zone-wide when its zone is known (the learner judges
// zone-wide coverage itself, on the zone record; a fixture states it). Venue
// cells are never applied (design §9), so a fixture that applies is
// zone-wide whatever cells it lists.
func withSpread(m *derivationModifier) *derivationModifier {
	m.ZoneWide = m.Zone != ""
	return m
}

// excludedSet is a modifier's excluded cells.
func excludedSet(cells ...s2.CellID) map[s2.CellID]struct{} {
	m := make(map[s2.CellID]struct{}, len(cells))
	for _, c := range cells {
		m[c] = struct{}{}
	}
	return m
}

func levelMod(scope modifierScope, delta int32, zone string, in map[s2.CellID]struct{}) *derivationModifier {
	return withSpread(&derivationModifier{Type: modLevelOffset, Scope: scope, Effect: modifierEffect{Delta: delta},
		Zone: zone, Status: modConfirmed, Cells: in})
}

// adjRecord is a wild record of species 1 at lat/lon, strong or not.
func adjRecord(species int16, lat, lon float64, strong bool) *Pokemon {
	p := &Pokemon{}
	p.Id = Uint64Str(adjEid)
	p.PokemonId = species
	p.Lat, p.Lon = lat, lon
	p.SetWeather(null.IntFrom(int64(pogo.GameplayWeatherProto_NONE)))
	p.SetSeenType(SeenTypeCodeWild)
	p.SetIsStrong(null.BoolFrom(strong))
	return p
}

func TestDerivationAdjustLevelOffset(t *testing.T) {
	withDeriveIv(t, true)
	withDeriveStrong(t, true)
	withModifierIndex(t, levelMod(modifierScope{PokemonID: 1, Strong: true}, 5, adjZoneA, zoneWideIn()))
	base := encounter.Derive(adjEid, false, true, 0)

	in := adjRecord(1, adjLatA, adjLonA, true)
	in.deriveIvIfAbsent()
	if got := int32(in.Level.ValueOrZero()); got != base.Level+5 {
		t.Errorf("in-zone level = %d, want base %d + 5", got, base.Level)
	}
	if got := int32(in.AtkIv.ValueOrZero()); got != base.Attack {
		t.Errorf("in-zone atk = %d, want base %d", got, base.Attack)
	}

	out := adjRecord(1, adjLatB, adjLonB, true)
	out.deriveIvIfAbsent()
	if got := int32(out.Level.ValueOrZero()); got != base.Level {
		t.Errorf("other-zone level = %d, want base %d", got, base.Level)
	}
}

// A confirmed all-strong +5 is detected and listed but never applied: a
// strong species at base levels kept getting +5 (design §7). (The learner
// no longer produces one; modifierApplied still refuses it.)
func TestDerivationAdjustAllStrongNotApplied(t *testing.T) {
	withDeriveIv(t, true)
	withDeriveStrong(t, true)
	idx := withModifierIndex(t, levelMod(allStrongScope, 5, adjZoneA, zoneWideIn()))
	base := encounter.Derive(adjEid, false, true, 0)

	p := adjRecord(1, adjLatA, adjLonA, true)
	p.deriveIvIfAbsent()
	if got := int32(p.Level.ValueOrZero()); !p.Level.Valid || got != base.Level {
		t.Errorf("strong record level = %v, want base %d (all-strong not applied)", p.Level, base.Level)
	}
	if adj := idx.lookup(1, 0, true, adjCellA, modifierZoneOf); adj.LevelDelta != 0 || adj.Suppress {
		t.Errorf("lookup = %+v, want zero", adj)
	}
}

func TestDerivationAdjustSpeciesWinsOverAllStrong(t *testing.T) {
	withDeriveIv(t, true)
	withDeriveStrong(t, true)
	withModifierIndex(t,
		levelMod(allStrongScope, 3, adjZoneA, zoneWideIn()),
		levelMod(modifierScope{PokemonID: 1, Strong: true}, 5, adjZoneA, zoneWideIn()))
	base := encounter.Derive(adjEid, false, true, 0)

	p := adjRecord(1, adjLatA, adjLonA, true)
	p.deriveIvIfAbsent()
	if got := int32(p.Level.ValueOrZero()); got != base.Level+5 {
		t.Errorf("level = %d, want base %d + 5 (species applies, all-strong never)", got, base.Level)
	}
}

// pinMoveData is a masterfile in which species 1 has a quick and charged
// pool.
func pinMoveData(t *testing.T) {
	t.Helper()
	withMasterFileData(t, MasterFileData{
		Initialized: true,
		Pokemon: map[int]MasterFilePokemon{
			1: {QuickMoves: []int{214, 215}, ChargedMoves: []int{90, 91, 92}},
		},
	})
}

func pinMod(zone string, slot string, move int32) *derivationModifier {
	return &derivationModifier{Type: modMovePin, Scope: modifierScope{PokemonID: 1},
		Effect: modifierEffect{Slot: slot, Move: move}, Zone: zone, Status: modConfirmed,
		ZoneWide: zone != "", Cells: cellSet(adjCellA)}
}

// Pins in different slots both apply.
func TestDerivationAdjustPinsInBothSlots(t *testing.T) {
	withDeriveIv(t, true)
	pinMoveData(t)
	withModifierIndex(t, pinMod(adjZoneA, modSlotCharged, 494), pinMod(adjZoneA, modSlotQuick, 300))
	both := adjRecord(1, adjLatA, adjLonA, false)
	both.deriveIvIfAbsent()
	if both.Move1.ValueOrZero() != 300 || both.Move2.ValueOrZero() != 494 {
		t.Errorf("moves %v/%v, want pinned 300/494", both.Move1, both.Move2)
	}
}

func TestDerivationAdjustMovePin(t *testing.T) {
	withDeriveIv(t, true)
	withMasterFileData(t, MasterFileData{
		Initialized: true,
		Pokemon: map[int]MasterFilePokemon{
			1: {QuickMoves: []int{214, 215}, ChargedMoves: []int{90, 91, 92}},
		},
	})
	withModifierIndex(t, &derivationModifier{Type: modMovePin, Scope: modifierScope{PokemonID: 1},
		Effect: modifierEffect{Slot: modSlotCharged, Move: 494}, Zone: adjZoneA, Status: modConfirmed,
		ZoneWide: true})
	draw := encounter.Derive(adjEid, false, false, 0)
	want := derivedMoves(&draw, 1, 0)

	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if p.Move2.ValueOrZero() != 494 {
		t.Errorf("Move2 = %v, want pinned 494", p.Move2)
	}
	if int32(p.Move1.ValueOrZero()) != want.Move1 {
		t.Errorf("Move1 = %v, want derived %d", p.Move1, want.Move1)
	}

	observed := adjRecord(1, adjLatA, adjLonA, false)
	observed.SetMove2(null.IntFrom(90))
	observed.deriveIvIfAbsent()
	if observed.Move2.ValueOrZero() != 90 {
		t.Errorf("observed Move2 = %v, want kept 90", observed.Move2)
	}
}

func TestDerivationAdjustSizeShift(t *testing.T) {
	adj := sizeAdjust(false, map[string]sizeBoundary{
		"1/2": {Lo: 0.0119, Hi: 0.0121, HasLo: true, HasHi: true},
		"2/3": {Lo: 0.0369, Hi: 0.0371, HasLo: true, HasHi: true},
	})
	for _, tc := range []struct {
		roll float64
		want int32
		ok   bool
	}{{0.008, 1, true}, {0.03, 2, true}, {0.012, 0, false}, {0.5, 3, true}} {
		got, ok := adj.sizeClass(tc.roll, false, 0, 3)
		if got != tc.want || ok != tc.ok {
			t.Errorf("sizeClass(%v) = (%d, %v), want (%d, %v)", tc.roll, got, ok, tc.want, tc.ok)
		}
	}
	// A strong roll: only "4/5" exists.
	strong := sizeAdjust(true, map[string]sizeBoundary{"4/5": {Lo: 0.6, Hi: 0.61, HasLo: true, HasHi: true}})
	if got, ok := strong.sizeClass(0.7, true, 0, 4); got != 5 || !ok {
		t.Errorf("strong sizeClass(0.7) = (%d, %v), want (5, true)", got, ok)
	}
	if got, ok := strong.sizeClass(0.5, true, 0, 4); got != 4 || !ok {
		t.Errorf("strong sizeClass(0.5) = (%d, %v), want (4, true)", got, ok)
	}
}

func TestDerivationAdjustSizeFixedForm(t *testing.T) {
	var fixed int32
	for f := int32(1); f < 5000; f++ {
		if encounter.FormFixesSize(f) {
			fixed = f
			break
		}
	}
	if fixed == 0 {
		t.Skip("no fixed-size form")
	}
	adj := sizeAdjust(false, map[string]sizeBoundary{"1/2": {Lo: 0.0119, Hi: 0.0121, HasLo: true, HasHi: true}})
	if got, ok := adj.sizeClass(0.012, false, fixed, 4); got != 4 || !ok {
		t.Errorf("fixed form sizeClass = (%d, %v), want base (4, true)", got, ok)
	}
}

func TestDerivationAdjustUnexplainedSuppresses(t *testing.T) {
	withDeriveIv(t, true)
	withMasterFileData(t, MasterFileData{
		Initialized: true,
		Pokemon: map[int]MasterFilePokemon{
			1: {QuickMoves: []int{214, 215}, ChargedMoves: []int{90, 91, 92}},
		},
	})
	withModifierIndex(t, &derivationModifier{Type: modUnexplained, Scope: modifierScope{PokemonID: 1},
		Zone: adjZoneA, Status: modConfirmed, ZoneWide: true})

	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if p.AtkIv.Valid || p.Level.Valid || p.Size.Valid || p.Move1.Valid || p.Move2.Valid {
		t.Errorf("unexplained wrote values: atk=%v level=%v size=%v moves=%v/%v",
			p.AtkIv, p.Level, p.Size, p.Move1, p.Move2)
	}

	settled := adjRecord(1, adjLatA, adjLonA, false)
	settled.calculateIv(1, 2, 3)
	settled.deriveSizeAndMovesIfAbsent()
	if settled.Size.Valid || settled.Move1.Valid || settled.Move2.Valid {
		t.Errorf("unexplained wrote size/moves: size=%v moves=%v/%v", settled.Size, settled.Move1, settled.Move2)
	}
}

func TestDerivationAdjustCandidateIgnored(t *testing.T) {
	withDeriveIv(t, true)
	m := levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA))
	m.Status = modCandidate
	idx := withModifierIndex(t, m)
	if adj := idx.lookup(1, 0, false, adjCellA, modifierZoneOf); adj.LevelDelta != 0 {
		t.Errorf("candidate applied: %+v", adj)
	}
	base := encounter.Derive(adjEid, false, false, 0)
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if got := int32(p.Level.ValueOrZero()); got != base.Level {
		t.Errorf("level = %d, want base %d", got, base.Level)
	}
}

func TestDerivationAdjustLocalRegion(t *testing.T) {
	withDeriveIv(t, true)
	withModifierIndex(t, levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA)))
	base := encounter.Derive(adjEid, false, false, 0)

	in := adjRecord(1, adjLatA, adjLonA, false)
	in.deriveIvIfAbsent()
	if got := int32(in.Level.ValueOrZero()); got != base.Level+5 {
		t.Errorf("cellA level = %d, want base %d + 5", got, base.Level)
	}

	// The level-15 map cell takes precedence over lat/lon.
	byCell := adjRecord(1, adjLatB, adjLonB, false)
	byCell.CellId = null.ValueFrom(int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(adjLatA, adjLonA)).Parent(15)))
	if got := pokemonModifierCell(byCell); got != adjCellA {
		t.Errorf("pokemonModifierCell = %v, want %v", got, adjCellA)
	}

	out := adjRecord(1, adjLatB, adjLonB, false)
	out.deriveIvIfAbsent()
	if got := int32(out.Level.ValueOrZero()); got != base.Level {
		t.Errorf("cellB level = %d, want base %d", got, base.Level)
	}

	nowhere := adjRecord(1, 0, 0, false)
	if got := pokemonModifierCell(nowhere); got != 0 {
		t.Fatalf("pokemonModifierCell(0,0) = %v, want 0", got)
	}
	nowhere.deriveIvIfAbsent()
	if got := int32(nowhere.Level.ValueOrZero()); got != base.Level {
		t.Errorf("cell-0 level = %d, want base %d", got, base.Level)
	}
}

// TestDerivationAdjustZoneUnknownNotZoneWide: a modifier in the unknown
// zone "" is never zone-wide (design §7), so it is not applied: the index
// has nothing for it.
func TestDerivationAdjustZoneUnknownNotZoneWide(t *testing.T) {
	if idx := buildModifierIndex([]*derivationModifier{levelMod(modifierScope{PokemonID: 1}, 5, "", zoneWideIn())}); idx != nil {
		t.Errorf("zone \"\" modifier: index %+v, want nil", idx)
	}
}

func TestDerivationAdjustSkipsDitto(t *testing.T) {
	withDeriveIv(t, true)
	withModifierIndex(t, levelMod(modifierScope{PokemonID: 132}, 5, adjZoneA, cellSet(adjCellA)))

	p := adjRecord(132, adjLatA, adjLonA, false)
	p.IsDitto = true
	p.DisplayPokemonId = null.ValueFrom(uint16(16))
	if adj := p.modifierAdjust(); adj.LevelDelta != 0 || adj.Suppress || adj.adjustsSize() || adj.Quick != 0 || adj.Charged != 0 {
		t.Errorf("Ditto modifierAdjust = %+v, want zero", adj)
	}
	base := encounter.Derive(adjEid, p.statsBoosted(), false, 0)
	p.deriveIvIfAbsent()
	if got := int32(p.Level.ValueOrZero()); got != base.Level {
		t.Errorf("Ditto level = %d, want base %d", got, base.Level)
	}
}

func TestDerivationAdjustLazyZone(t *testing.T) {
	calls := 0
	zoneOf := func(s2.CellID) string { calls++; return adjZoneA }

	one := buildModifierIndex([]*derivationModifier{wideLevelMod(5, []s2.CellID{adjCellA})})
	one.lookup(2, 0, false, adjCellA, zoneOf)
	if adj := one.lookup(1, 0, false, adjCellA, zoneOf); adj.LevelDelta != 0 {
		t.Errorf("excluded cell delta = %d, want 0", adj.LevelDelta)
	}
	if calls != 0 {
		t.Errorf("zoneOf called %d times for non-matching and excluded lookups, want 0", calls)
	}

	wide := buildModifierIndex([]*derivationModifier{
		levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, zoneWideIn()),
		withSpread(&derivationModifier{Type: modMovePin, Scope: modifierScope{PokemonID: 1}, Effect: modifierEffect{Slot: modSlotQuick, Move: 7},
			Zone: adjZoneA, Status: modConfirmed, Cells: zoneWideIn()}),
	})
	adj := wide.lookup(1, 0, false, adjCellB, zoneOf)
	if calls != 1 || adj.LevelDelta != 5 || adj.Quick != 7 {
		t.Errorf("zone-wide lookup: calls %d, adj %+v; want 1 call, delta 5, quick 7", calls, adj)
	}
	wide.lookup(1, 0, false, adjCellB, zoneOf)
	if calls != 2 {
		t.Errorf("zoneOf calls = %d after two lookups, want 2", calls)
	}
}

func TestDerivationAdjustNoAllocs(t *testing.T) {
	p := adjRecord(2, adjLatA, adjLonA, false)
	derivationModifierIndex.Store(nil)
	if n := testing.AllocsPerRun(100, func() { _ = p.modifierAdjust() }); n != 0 {
		t.Errorf("nil index: %v allocs, want 0", n)
	}
	withModifierIndex(t, levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA)))
	if n := testing.AllocsPerRun(100, func() { _ = p.modifierAdjust() }); n != 0 {
		t.Errorf("non-matching index: %v allocs, want 0", n)
	}
}

func TestModifierIndexWantsSighting(t *testing.T) {
	var nilIdx *modifierIndex
	if nilIdx.wantsSighting(959, 3272, true) {
		t.Error("nil index wants a sighting")
	}
	pin := &derivationModifier{Type: modMovePin, Scope: modifierScope{PokemonID: 959, Form: 3272, Strong: true},
		Effect: modifierEffect{Slot: modSlotCharged, Move: 494}, Zone: adjZoneA, Status: modCandidate,
		ZoneWide: true, Cells: cellSet(adjCellA)}
	idx := buildModifierIndex([]*derivationModifier{pin})
	if !idx.wantsSighting(959, 3272, true) {
		t.Error("candidate scope not wanted")
	}
	if idx.wantsSighting(959, 3272, false) || idx.wantsSighting(635, 0, true) || idx.wantsSighting(635, 0, false) {
		t.Error("unrelated scope wanted")
	}
	// A candidate that covers nothing (scattered noise, a venue) is seen
	// only by its own matches: no sighting traffic for it.
	bare := *pin
	bare.ZoneWide = false
	if buildModifierIndex([]*derivationModifier{&bare}).wantsSighting(959, 3272, true) {
		t.Error("a candidate with no coverage wants sightings")
	}
	all := levelMod(allStrongScope, 5, adjZoneA, cellSet(adjCellA))
	all.Status = modCandidate
	idx = buildModifierIndex([]*derivationModifier{all})
	if idx.wantsSighting(635, 0, true) || idx.wantsSighting(635, 0, false) {
		t.Error("an all-strong modifier gates no species' sightings")
	}
	if buildModifierIndex(nil) != nil {
		t.Error("empty mods built a non-nil index")
	}
}

// sizeMod is a confirmed zone-wide size_cutoffs modifier of boundary cut
// for species 1 in adjZoneA.
func sizeMod(cut string, b sizeBoundary) *derivationModifier {
	return &derivationModifier{Type: modSizeCutoffs, Scope: modifierScope{PokemonID: 1},
		Effect: modifierEffect{Cut: cut}, Interval: b, Zone: adjZoneA, Status: modConfirmed, ZoneWide: true}
}

// sizeAdjust is the adjustment of the applied boundaries b on the strong or
// ordinary walk.
func sizeAdjust(strong bool, b map[string]sizeBoundary) derivationAdjust {
	adj := derivationAdjust{strong: strong}
	for name, iv := range b {
		i := sizeCutIndex(strong, name)
		adj.size[i] = iv
		adj.sizeSet |= 1 << i
	}
	return adj
}

// Size through deriveIvIfAbsent: adjEid's unboosted roll is ~0.733 (base
// class 3). A "3/4" interval containing it leaves size absent; a "2/3" cut
// moved above it gives class 2.
func TestDerivationAdjustSizeThroughDerive(t *testing.T) {
	withDeriveIv(t, true)
	base := encounter.For(adjEid, false, 0)
	r := base.SizeRoll
	if base.Size != 3 || r <= 0.05 || r >= 0.95 {
		t.Fatalf("adjEid roll %v class %d: test assumes a mid-range class-3 roll", r, base.Size)
	}

	withModifierIndex(t, sizeMod("3/4", sizeBoundary{Lo: r - 0.01, Hi: r + 0.01, HasLo: true, HasHi: true}))
	inside := adjRecord(1, adjLatA, adjLonA, false)
	inside.deriveIvIfAbsent()
	if inside.Size.Valid {
		t.Errorf("roll inside the moved interval: Size = %v, want absent", inside.Size)
	}
	if !inside.AtkIv.Valid {
		t.Error("IVs not derived alongside an absent size")
	}

	withModifierIndex(t, sizeMod("2/3", sizeBoundary{Lo: r + 0.01, Hi: r + 0.02, HasLo: true, HasHi: true}))
	below := adjRecord(1, adjLatA, adjLonA, false)
	below.deriveIvIfAbsent()
	if got := below.Size.ValueOrZero(); !below.Size.Valid || got != 2 {
		t.Errorf("roll below the moved cut's lo: Size = %v, want 2", below.Size)
	}

	// The settled-IV path (deriveSizeAndMovesIfAbsent) reclassifies too.
	settled := adjRecord(1, adjLatA, adjLonA, false)
	settled.calculateIv(1, 2, 3)
	settled.deriveIvIfAbsent()
	if got := settled.Size.ValueOrZero(); got != 2 {
		t.Errorf("settled IVs: Size = %v, want 2", settled.Size)
	}
}

// repopulateIv's re-derive branch applies the adjustment for the walk being
// derived (the sighting's strong flag, not the stored one).
func TestDerivationAdjustRepopulateIv(t *testing.T) {
	withDeriveIv(t, true)
	withDeriveStrong(t, true)
	withModifierIndex(t,
		levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA)),
		levelMod(modifierScope{PokemonID: 1, Strong: true}, 3, adjZoneA, cellSet(adjCellA)))

	flip := adjRecord(1, adjLatA, adjLonA, false)
	flip.calculateIv(6, 0, 11)
	flip.SetLevel(null.IntFrom(5))
	flip.repopulateIv(int64(pogo.GameplayWeatherProto_RAINY), false)
	if want := encounter.Derive(adjEid, true, false, 0).Level + 5; int32(flip.Level.ValueOrZero()) != want {
		t.Errorf("boost flip level = %v, want %d (boosted base + 5)", flip.Level, want)
	}

	// Stored ordinary, sighted strong: the strong key's +3 applies.
	turns := adjRecord(1, adjLatA, adjLonA, false)
	turns.calculateIv(6, 0, 11)
	turns.SetLevel(null.IntFrom(5))
	turns.repopulateIv(int64(pogo.GameplayWeatherProto_RAINY), true)
	if want := encounter.Derive(adjEid, true, true, 0).Level + 3; int32(turns.Level.ValueOrZero()) != want {
		t.Errorf("turning strong level = %v, want %d (strong base + 3)", turns.Level, want)
	}
}

// A confirmed unexplained modifier sends repopulateIv down the derive-off
// branch: with no scan history the stale boost state's IVs are cleared.
func TestDerivationAdjustRepopulateIvUnexplained(t *testing.T) {
	withDeriveIv(t, true)
	withModifierIndex(t, &derivationModifier{Type: modUnexplained, Scope: modifierScope{PokemonID: 1},
		Zone: adjZoneA, Status: modConfirmed, ZoneWide: true})

	p := adjRecord(1, adjLatA, adjLonA, false)
	p.calculateIv(6, 0, 11)
	p.SetLevel(null.IntFrom(5))
	p.repopulateIv(int64(pogo.GameplayWeatherProto_RAINY), false)
	if p.AtkIv.Valid || p.Level.Valid {
		t.Errorf("unexplained left atk=%v level=%v valid; want cleared as with derive_iv off", p.AtkIv, p.Level)
	}
}

// Suppression never falls through to the legacy weather estimate: a
// confirmed unexplained modifier, an old unboosted level-20 scan and no
// boosted one; the flip to boosted must leave level, IVs and CP absent, not
// write an estimate from the stored level.
func TestRepopulateIvSuppressedNeverEstimates(t *testing.T) {
	withDeriveIv(t, true)
	for name, mods := range map[string][]*derivationModifier{
		"unexplained": {{Type: modUnexplained, Scope: modifierScope{PokemonID: 1},
			Zone: adjZoneA, Status: modConfirmed, ZoneWide: true}},
	} {
		t.Run(name, func(t *testing.T) {
			withModifierIndex(t, mods...)
			p := adjRecord(1, adjLatA, adjLonA, false)
			p.SetSeenType(SeenTypeCodeEncounter)
			p.scanHistory = []*pokemonScan{{
				Weather: int32(pogo.GameplayWeatherProto_NONE),
				Level:   20, Attack: 3, Defense: 4, Stamina: 5,
			}}
			p.calculateIv(3, 4, 5)
			p.SetLevel(null.IntFrom(20))
			p.SetCp(null.IntFrom(300))

			p.repopulateIv(int64(pogo.GameplayWeatherProto_RAINY), false)

			if p.Level.Valid || p.AtkIv.Valid || p.Cp.Valid {
				t.Errorf("level=%v atk=%v cp=%v, want all absent: suppression must not estimate",
					p.Level, p.AtkIv, p.Cp)
			}
			if p.SeenType.Code != SeenTypeCodeWild {
				t.Errorf("seen_type = %v, want wild", p.SeenType.Code)
			}
		})
	}
}

// A usable scan for the new state still applies under suppression: the
// suppression withholds derived values, not observed ones.
func TestRepopulateIvSuppressedUsesAMatchingScan(t *testing.T) {
	withDeriveIv(t, true)
	withModifierIndex(t, &derivationModifier{Type: modUnexplained, Scope: modifierScope{PokemonID: 1},
		Zone: adjZoneA, Status: modConfirmed, ZoneWide: true})
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.scanHistory = []*pokemonScan{
		{Weather: int32(pogo.GameplayWeatherProto_NONE), Level: 20, Attack: 3, Defense: 4, Stamina: 5},
		{Weather: int32(pogo.GameplayWeatherProto_RAINY), Level: 27, Attack: 7, Defense: 8, Stamina: 9},
	}
	p.calculateIv(3, 4, 5)
	p.SetLevel(null.IntFrom(20))

	p.repopulateIv(int64(pogo.GameplayWeatherProto_RAINY), false)

	if p.Level.ValueOrZero() != 27 || p.AtkIv.ValueOrZero() != 7 {
		t.Errorf("level=%v atk=%v, want the boosted scan's 27/7", p.Level, p.AtkIv)
	}
}

// A wild update derives with the cell the record is being placed in, not the
// previous sighting's: a record moving from cell A (local +5 level modifier)
// to cell B gets B's values, both when the boost flip re-derives
// (repopulateIv, inside addWildPokemon) and when values are absent
// (deriveIvIfAbsent).
func TestUpdateFromWildDerivesWithThePlacedCell(t *testing.T) {
	const spawnID = int64(0x47b973e0595)
	withDeriveIv(t, true)
	seedSyncedSpawnpoint(t, spawnID)
	withModifierIndex(t, levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA)))
	cellA15 := int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(adjLatA, adjLonA)).Parent(15))
	cellB15 := int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(adjLatB, adjLonB)).Parent(15))
	wild := func(weather pogo.GameplayWeatherProto_WeatherCondition) *pogo.WildPokemonProto {
		return &pogo.WildPokemonProto{EncounterId: adjEid, SpawnPointId: "47b973e0595",
			Latitude: adjLatB, Longitude: adjLonB,
			Pokemon: &pogo.PokemonProto{PokemonId: 1,
				PokemonDisplay: &pogo.PokemonDisplayProto{WeatherBoostedCondition: weather}}}
	}

	// Derived in A, sighted in B under a boost flip.
	flip := adjRecord(1, adjLatA, adjLonA, false)
	flip.CellId = null.ValueFrom(cellA15)
	flip.deriveIvIfAbsent()
	if want := encounter.Derive(adjEid, false, false, 0).Level + 5; int32(flip.Level.ValueOrZero()) != want {
		t.Fatalf("setup: level in A = %v, want %d", flip.Level, want)
	}
	flip.updateFromWild(context.Background(), db.DbDetails{}, wild(pogo.GameplayWeatherProto_RAINY), cellB15, nil, 1700000000000, "t")
	if want := encounter.Derive(adjEid, true, false, 0).Level; int32(flip.Level.ValueOrZero()) != want {
		t.Errorf("boost flip into B: level = %v, want boosted base %d (no modifier in B)", flip.Level, want)
	}

	// No values yet, last placed in A, sighted in B.
	absent := adjRecord(1, adjLatA, adjLonA, false)
	absent.CellId = null.ValueFrom(cellA15)
	absent.updateFromWild(context.Background(), db.DbDetails{}, wild(pogo.GameplayWeatherProto_NONE), cellB15, nil, 1700000000000, "t")
	if want := encounter.Derive(adjEid, false, false, 0).Level; int32(absent.Level.ValueOrZero()) != want {
		t.Errorf("derive into B: level = %v, want base %d (no modifier in B)", absent.Level, want)
	}
}

// wideLevelMod is a confirmed zone-wide level offset for species 1 in
// adjZoneA, less excluded, listing the venue cells.
func wideLevelMod(delta int32, excluded []s2.CellID, cells ...s2.CellID) *derivationModifier {
	return &derivationModifier{Type: modLevelOffset, Scope: modifierScope{PokemonID: 1},
		Effect: modifierEffect{Delta: delta}, Zone: adjZoneA, Status: modConfirmed,
		ZoneWide: true, Excluded: excludedSet(excluded...), Cells: cellSet(cells...)}
}

// A zone-wide modifier covers its zone less its excluded cells, a listed
// venue cell among them or not.
func TestDerivationAdjustZoneWideExcludedCell(t *testing.T) {
	excl := adjCellA.Next()
	idx := buildModifierIndex([]*derivationModifier{wideLevelMod(5, []s2.CellID{adjCellA, excl}, adjCellA)})
	for _, c := range []struct {
		name string
		cell s2.CellID
		want int32
	}{
		{"zone cell", adjCellFar, 5},
		{"excluded cell", excl, 0},
		{"excluded venue cell", adjCellA, 0},
		{"other zone", adjCellB, 0},
		{"unknown cell", 0, 0},
	} {
		if adj := idx.lookup(1, 0, false, c.cell, modifierZoneOf); adj.LevelDelta != c.want {
			t.Errorf("%s: delta %d, want %d", c.name, adj.LevelDelta, c.want)
		}
	}
}

// Venue cells are never applied (design §9): a modifier that is not
// zone-wide has no index entry, its venue cells included; next to an
// applied modifier of another scope its scope is still uncovered and the
// lookup never resolves the zone for it.
func TestDerivationAdjustVenueNeverApplied(t *testing.T) {
	m := levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA))
	m.ZoneWide = false
	if idx := buildModifierIndex([]*derivationModifier{m}); idx != nil {
		t.Fatalf("venue-only modifier: index %+v, want nil", idx)
	}
	idx := buildModifierIndex([]*derivationModifier{m, levelMod(modifierScope{PokemonID: 2}, 3, adjZoneA, nil)})
	zoneOf := func(s2.CellID) string { t.Error("zoneOf called for a venue-only modifier"); return adjZoneA }
	for _, cell := range []s2.CellID{adjCellA, adjCellA.Next()} {
		if adj := idx.lookup(1, 0, false, cell, zoneOf); adj.LevelDelta != 0 {
			t.Errorf("cell %v: delta %d, want 0", cell, adj.LevelDelta)
		}
	}
	if idx.wantsSighting(1, 0, false) {
		t.Error("a venue-only modifier wants sightings")
	}
}

func TestDerivationAdjustZoneWideNoAllocs(t *testing.T) {
	excluded := make([]s2.CellID, 0, 16)
	for c := adjCellA.Next(); len(excluded) < 15; c = c.Next() {
		excluded = append(excluded, c)
	}
	excluded = append(excluded, adjCellA)
	slices.Sort(excluded)
	withModifierIndex(t, wideLevelMod(5, excluded, adjCellFar.Next()))
	for _, c := range []struct {
		name     string
		lat, lon float64
		want     int32
	}{
		{"excluded", adjLatA, adjLonA, 0},
		{"zone", adjLatA + 0.2, adjLonA, 5},
	} {
		p := adjRecord(1, c.lat, c.lon, false)
		if got := p.modifierAdjust().LevelDelta; got != c.want {
			t.Fatalf("%s: delta %d, want %d", c.name, got, c.want)
		}
		if n := testing.AllocsPerRun(100, func() { _ = p.modifierAdjust() }); n != 0 {
			t.Errorf("%s: %v allocs, want 0", c.name, n)
		}
	}
}

// withZoneCacheMax lowers the cell → zone caches' cap for one test.
func withZoneCacheMax(t *testing.T, n int) {
	t.Helper()
	prev := deriveZoneCacheMax
	deriveZoneCacheMax = n
	t.Cleanup(func() { deriveZoneCacheMax = prev })
}

// zoneCacheCells is n distinct level-14 cells in London.
func zoneCacheCells(n int) []s2.CellID {
	cells := make([]s2.CellID, 0, n)
	for c := adjCellA; len(cells) < n; c = c.Next() {
		cells = append(cells, c)
	}
	return cells
}

// The index holds only what the derive path applies: confirmed, zone-wide
// species modifiers. A confirmed modifier that is not zone-wide (transient:
// the learner ends it) has no entry, and with nothing to apply or watch the
// index is nil, so a derivation costs one atomic load.
func TestModifierIndexAppliesZoneWideOnly(t *testing.T) {
	venue := levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, cellSet(adjCellA))
	venue.ZoneWide = false
	if idx := buildModifierIndex([]*derivationModifier{venue}); idx != nil {
		t.Errorf("venue-only confirmed modifier: index %+v, want nil", idx)
	}
	cand := levelMod(modifierScope{PokemonID: 2}, 5, adjZoneA, nil)
	cand.Status = modCandidate
	idx := buildModifierIndex([]*derivationModifier{venue, cand,
		levelMod(modifierScope{PokemonID: 3}, 5, adjZoneA, nil)})
	if idx == nil {
		t.Fatal("index nil with a zone-wide confirmed modifier")
	}
	if idx.has(1, 0, false) || idx.has(2, 0, false) || !idx.has(3, 0, false) {
		t.Errorf("has: venue %v candidate %v zone-wide %v, want false false true",
			idx.has(1, 0, false), idx.has(2, 0, false), idx.has(3, 0, false))
	}
	if len(idx.confirmed) != 1 {
		t.Errorf("confirmed scopes = %d, want 1", len(idx.confirmed))
	}
	if !idx.wantsSighting(2, 0, false) || idx.wantsSighting(1, 0, false) {
		t.Error("sightings: want the zone-wide candidate's scope only")
	}
}

// Modifiers of different types on one scope combine: a level offset, a pin
// in each slot and size cutoffs all apply to one record, without
// allocating.
func TestDerivationAdjustCombinesTypes(t *testing.T) {
	size := sizeBoundary{Lo: 0.01, Hi: 0.02, HasLo: true, HasHi: true}
	withModifierIndex(t,
		levelMod(modifierScope{PokemonID: 1}, 5, adjZoneA, nil),
		pinMod(adjZoneA, modSlotQuick, 300), pinMod(adjZoneA, modSlotCharged, 494),
		sizeMod("1/2", size))
	p := adjRecord(1, adjLatA, adjLonA, false)
	adj := p.modifierAdjust()
	if adj.Suppress || adj.LevelDelta != 5 || adj.Quick != 300 || adj.Charged != 494 || adj.sizeSet != 1 || adj.size[0] != size {
		t.Errorf("adj = %+v, want delta 5, pins 300/494, moved 1/2", adj)
	}
	if n := testing.AllocsPerRun(100, func() { _ = p.modifierAdjust() }); n != 0 {
		t.Errorf("%v allocs, want 0", n)
	}
}

// The decode path's cell → zone cache is cleared before an insert would
// take it past deriveZoneCacheMax.
func TestDerivationAdjustZoneCacheCapped(t *testing.T) {
	withZoneCacheMax(t, 3)
	modifierZoneCache.Clear()
	t.Cleanup(modifierZoneCache.Clear)
	for i, c := range zoneCacheCells(7) {
		if z := modifierZoneOf(c); z != adjZoneA {
			t.Fatalf("cell %d zone %q, want %s", i, z, adjZoneA)
		}
		if n := modifierZoneCache.Size(); n > 3 {
			t.Fatalf("after %d cells: %d entries, want ≤ 3", i+1, n)
		}
		if _, ok := modifierZoneCache.Load(c); !ok {
			t.Fatalf("cell %d not cached", i)
		}
	}
}

// withStalePools publishes the stale move pool index of stale for one test.
func withStalePools(t *testing.T, stale ...modPoolSnapshot) {
	t.Helper()
	storeStalePools(stale)
	t.Cleanup(func() { storeStalePools(nil) })
}

func stalePoolData(t *testing.T, quick, charged int) {
	t.Helper()
	q, c := []int{214, 215, 216, 217}[:quick], []int{90, 91, 92, 93}[:charged]
	withMasterFileData(t, MasterFileData{Initialized: true, Pokemon: map[int]MasterFilePokemon{
		1: {QuickMoves: q, ChargedMoves: c},
	}})
}

func TestStalePoolWithholdsSlot(t *testing.T) {
	withDeriveIv(t, true)
	stalePoolData(t, 3, 3)
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotQuick, N: 3, M: 4})
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if p.Move1.Valid {
		t.Errorf("Move1 = %v, want withheld", p.Move1)
	}
	if !p.Move2.Valid || !p.Level.Valid || !p.Size.Valid || !p.AtkIv.Valid {
		t.Errorf("Move2/Level/Size/AtkIv = %v/%v/%v/%v, want all derived", p.Move2, p.Level, p.Size, p.AtkIv)
	}
}

func TestStalePoolPinWins(t *testing.T) {
	withDeriveIv(t, true)
	stalePoolData(t, 3, 3)
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotQuick, N: 3, M: 4})
	withModifierIndex(t, pinMod(adjZoneA, modSlotQuick, 300))
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if p.Move1.ValueOrZero() != 300 {
		t.Errorf("Move1 = %v, want pinned 300", p.Move1)
	}
}

func TestStalePoolIgnoredAfterReload(t *testing.T) {
	withDeriveIv(t, true)
	stalePoolData(t, 4, 3)
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotQuick, N: 3, M: 4})
	p := adjRecord(1, adjLatA, adjLonA, false)
	p.deriveIvIfAbsent()
	if !p.Move1.Valid {
		t.Error("Move1 withheld although the pool no longer has the stale size")
	}
}

func TestStalePoolDittoDisguise(t *testing.T) {
	withDeriveIv(t, true)
	stalePoolData(t, 3, 3)
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotCharged, N: 3, M: 4})
	p := adjRecord(132, adjLatA, adjLonA, false)
	p.IsDitto = true
	p.DisplayPokemonId = null.ValueFrom(uint16(1))
	draw := encounter.Derive(adjEid, p.statsBoosted(), false, 0)
	p.applyDerivedMoves(draw, derivationAdjust{})
	if p.Move2.Valid {
		t.Errorf("Move2 = %v, want withheld for the stale disguise pool", p.Move2)
	}
	if !p.Move1.Valid {
		t.Error("Move1 not derived")
	}
}

func TestStalePoolLookupNoAllocs(t *testing.T) {
	withStalePools(t, modPoolSnapshot{PokemonID: 1, Slot: modSlotQuick, N: 3, M: 4},
		modPoolSnapshot{PokemonID: 2, Form: 5, Slot: modSlotCharged, N: 2, M: 3})
	if !staleMovePool(1, 0, modSlotQuick, 3) || staleMovePool(1, 0, modSlotQuick, 4) || staleMovePool(1, 0, modSlotCharged, 3) {
		t.Fatal("lookup answers wrong")
	}
	if n := testing.AllocsPerRun(100, func() { staleMovePool(2, 5, modSlotCharged, 2) }); n != 0 {
		t.Errorf("allocs = %v, want 0", n)
	}
	storeStalePools(nil)
	if staleMovePool(1, 0, modSlotQuick, 3) {
		t.Error("stale with a nil index")
	}
}
