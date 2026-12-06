// Package encounter answers what a wild encounter's values are, given its
// encounter id and whether it was weather boosted.
package encounter

import "golbat/derive/javarandom"

// Size classes, matching HoloPokemonSize.
const (
	SizeXXS int32 = 1
	SizeXS  int32 = 2
	SizeM   int32 = 3
	SizeXL  int32 = 4
	SizeXXL int32 = 5
)

// EncounterXor is the value the game uses to salt the encounter seed. Only the
// low 48 bits have any effect.
const EncounterXor = 0x18ADE5CD737B

// formSizes: Pumpkaboo and Gourgeist display a size fixed by their form
// rather than the ordinary rolled class. Keys are PokemonDisplayProto form
// enum values.
var formSizes = map[int32]int32{
	2641: SizeXS, 2642: SizeM, 2643: SizeXL, 2644: SizeXXL,
	2645: SizeXS, 2646: SizeM, 2647: SizeXL, 2648: SizeXXL,
}

// FormFixesSize reports whether form displays a size fixed by the form
// (formSizes) rather than the rolled class. For such a form Draw.Size is the
// override and says nothing about SizeRoll.
func FormFixesSize(form int32) bool {
	_, ok := formSizes[form]
	return ok
}

type Values struct {
	Attack  int32
	Defense int32
	Stamina int32
	Level   int32
	Size    int32
}

// Draw is one encounter's derivation: the Values (embedded), the
// Ditto-candidate roll, and the generator state MoveIndices continues from.
// Every field is comparable, so two Draws compare directly.
type Draw struct {
	Values

	// DittoRoll is the encounter's 3rd advance read as nextFloat — the
	// primitive and the value the game's Ditto-candidate rule inspects.
	// Free: Next(bits) advances the LCG identically whatever bits is, so
	// reading 24 of them costs no more than discarding the advance.
	DittoRoll float32

	// SizeRoll is the raw nextDouble in [0,1) the size class was cut from,
	// set on both walks (For and ForStrong), including for a form whose size
	// is fixed (FormFixesSize), where Size ignores it. The derivation events
	// log reads it to detect an event moving the size cut points: classifying
	// SizeRoll with the ordinary cuts and comparing to the observed size
	// shows a shifted cutoff that Size alone cannot.
	SizeRoll float64

	// gen is the live generator, positioned immediately after the size roll:
	// where MoveIndices continues from, and reachable without a pool size.
	gen javarandom.Random

	// moveIndicesDrawn guards MoveIndices against a second call.
	moveIndicesDrawn bool
}

// For derives one encounter's Values in a single walk, returning a Draw that
// MoveIndices continues. Pure: same inputs, same output.
func For(encounterID uint64, weatherBoosted bool, form int32) Draw {
	r := javarandom.New(encounterID ^ EncounterXor)

	// Advances 1 and 2 do not contribute to these values, but each one
	// advances the generator and so must be taken.
	r.Next(1)
	r.Next(1)
	// Advance 3 plays no part in Values either; it is read as nextFloat to
	// become DittoRoll.
	dittoRoll := r.Float()

	var floor, span, levelBonus int32
	if weatherBoosted {
		floor, span, levelBonus = 4, 12, 5
	} else {
		floor, span, levelBonus = 0, 16, 0
	}

	v := Values{
		Attack:  r.Int(span) + floor,
		Defense: r.Int(span) + floor,
		Stamina: r.Int(span) + floor,
		Level:   r.Int(30) + 1 + levelBonus,
	}
	var sizeRoll float64
	v.Size, sizeRoll = size(r, form)

	return Draw{
		Values:    v,
		DittoRoll: dittoRoll,
		SizeRoll:  sizeRoll,
		gen:       *r,
	}
}

// ForStrong derives a strong (mighty) encounter's Values. The walk is
// For's with two more leading advances, IVs drawn from 13..15 whatever the
// weather, a level of 36..40, or 41..45 when weather boosted, and a size of
// XL or XXL only (strongSize).
//
// Every bound is the same in both weather branches, so the branches advance
// the generator identically: IVs, size and the move indices agree across
// them and the boosted level is the unboosted one plus 5.
//
// The move indices continue the walk as for an ordinary encounter and match
// where the game draws them. An event can fix (pin) a strong species' move,
// often outside its pool. A pin is a server override applied after the
// normal walk: the walk is unchanged and no draw is skipped or shifted, so
// every other value still matches (2026-11-15: forced charged moves, with
// IVs, level, size and the quick move all agreeing). Such moves are wrong
// until an encounter corrects them, as event moves are for ordinary spawns;
// checkDerivation logs them and the derivation modifier learner pins them.
//
// Checked against a scanner export of GO Wild Area 2025 (44,078 strong
// encounters) and two further datasets.
func ForStrong(encounterID uint64, weatherBoosted bool, form int32) Draw {
	r := javarandom.New(encounterID ^ EncounterXor)

	r.Next(1)
	r.Next(1)
	// Read as For reads it, so DittoRoll means the same thing on every Draw;
	// nothing consults it for a strong encounter.
	dittoRoll := r.Float()
	r.Next(1)
	r.Next(1)

	levelBase := int32(36)
	if weatherBoosted {
		levelBase = 41
	}

	v := Values{
		Attack:  r.Int(3) + 13,
		Defense: r.Int(3) + 13,
		Stamina: r.Int(3) + 13,
		Level:   r.Int(5) + levelBase,
	}
	var sizeRoll float64
	v.Size, sizeRoll = strongSize(r, form)

	return Draw{
		Values:    v,
		DittoRoll: dittoRoll,
		SizeRoll:  sizeRoll,
		gen:       *r,
	}
}

// strongSizeCut splits a strong encounter's size roll: XL below it, XXL at
// or above. Observed bracket 0.799975..0.800014 over 44,392 encounters, with
// no exception.
const strongSizeCut = 0.8

// strongSize is size for a strong encounter: the same draws, but only XL or
// XXL. A form with a fixed size keeps it, as for an ordinary encounter; no
// strong Pumpkaboo or Gourgeist has been observed to confirm that either way.
// It also returns the raw roll.
func strongSize(r *javarandom.Random, form int32) (int32, float64) {
	r.Gaussian()
	roll := r.Double()
	rolled := ClassifySize(roll, true)
	if override, ok := formSizes[form]; ok {
		return override, roll
	}
	return rolled, roll
}

// Derive is For or ForStrong, chosen by whether the encounter is strong.
func Derive(encounterID uint64, weatherBoosted bool, strong bool, form int32) Draw {
	if strong {
		return ForStrong(encounterID, weatherBoosted, form)
	}
	return For(encounterID, weatherBoosted, form)
}

// dittoCandidateAdvanceIndex is the generator advance (1-based) the Ditto
// candidate rule reads. For captures the same advance as Draw.DittoRoll.
const dittoCandidateAdvanceIndex = 3

// DittoCandidateRoll reads advance dittoCandidateAdvanceIndex of one
// encounter's PRNG stream as nextFloat (a single next(24)): the one advance
// the game's Ditto candidate rule reads.
//
// The index is empirical, not specified: candidates predicted from advance 3
// were confirmed in game, and it agrees with Golbat's own cross-boost Ditto
// detection on every encounter that detection could resolve. Published
// descriptions of this rule name advance 2. They are wrong; do not change it.
//
// It uses a fresh generator, so it cannot disturb a derivation in progress.
// It is the roll-only path, 3 advances against For's ~15, for a caller with
// no Draw that wants nothing else from the encounter. A caller that also
// needs Values or moves should call For and read Draw.DittoRoll.
func DittoCandidateRoll(encounterID uint64) float32 {
	r := javarandom.New(encounterID ^ EncounterXor)

	var roll float32
	for i := 0; i < dittoCandidateAdvanceIndex; i++ {
		roll = r.Float()
	}
	return roll
}

// size returns the size class and the raw roll it was cut from.
func size(r *javarandom.Random, form int32) (int32, float64) {
	// The Gaussian draw is discarded, but it advances the generator a variable
	// number of times and so must be taken before the size roll.
	r.Gaussian()

	// nextDouble, not nextFloat: the size roll is the full 53-bit draw, and
	// it consumes two advances.
	roll := r.Double()
	rolled := classifySize(roll)

	if override, ok := formSizes[form]; ok {
		return override, roll
	}
	return rolled, roll
}

// MoveIndices draws the quick- and charged-move pool indices, continuing the
// walk For began rather than re-seeding. Pool sizes arrive as plain ints
// because this package knows nothing of golbat's masterfile; resolving them,
// including for an unknown species or one with no moves, is the caller's job.
// They must be positive, as javarandom.Int panics on a bound <= 0.
//
// It consumes generator state, so it may be called at most once per Draw and
// panics on a second call. The state a second draw would need is spent, and
// returning the first call's indices would look correct for whatever sizes
// the caller passed. A fresh pair of indices needs a fresh Draw.
func (d *Draw) MoveIndices(quickPoolSize, chargedPoolSize int32) (quickIndex, chargedIndex int32) {
	m := d.MoveDraw(quickPoolSize, chargedPoolSize)
	return m.QuickIndex, m.ChargedIndex
}

// MoveDraw is one encounter's move draw: the pool indices and the raw
// Next(31) rolls they were cut from.
type MoveDraw struct {
	QuickIndex, ChargedIndex int32
	QuickRoll, ChargedRoll   int32
}

// IndexFor is the pool index a roll gives for a pool of size: multiply-shift
// for a power of two, else the remainder. It is exact for the accepted roll
// of a draw; a rejected roll never reaches a caller.
func IndexFor(roll, size int32) int32 {
	if size&(size-1) == 0 {
		return int32((int64(size) * int64(roll)) >> 31)
	}
	return roll % size
}

// MoveDraw is MoveIndices that also returns the rolls; the same once-only
// rule applies.
func (d *Draw) MoveDraw(quickPoolSize, chargedPoolSize int32) MoveDraw {
	if d.moveIndicesDrawn {
		panic("encounter: MoveIndices called twice on the same Draw")
	}
	d.moveIndicesDrawn = true
	var m MoveDraw
	m.QuickIndex, m.QuickRoll = d.gen.IntRoll(quickPoolSize)
	m.ChargedIndex, m.ChargedRoll = d.gen.IntRoll(chargedPoolSize)
	return m
}

// ClassifySize is the size class the game's cuts give roll, for a strong
// encounter (XL or XXL, cut at strongSizeCut) or an ordinary one. It
// ignores any form-fixed size.
func ClassifySize(roll float64, strong bool) int32 {
	if !strong {
		return classifySize(roll)
	}
	if roll < strongSizeCut {
		return SizeXL
	}
	return SizeXXL
}

// classifySize maps a roll in [0,1) to a size class. Separate from size so
// the boundaries can be tested directly: a live encounter's roll almost never
// lands between two of them, so a drift here would otherwise ship unnoticed.
//
// These cut points hold for every species outside events. A size event
// shifts them — one Rattata bonus moved the two lower cuts from 0.004 and
// 0.029 to 0.012 and 0.037 — and the derivation does not model events, so
// sizes derived during one can be a class off.
func classifySize(roll float64) int32 {
	switch {
	case roll < 0.004:
		return SizeXXS
	case roll < 0.029:
		return SizeXS
	case roll < 0.971:
		return SizeM
	case roll < 0.996:
		return SizeXL
	default:
		return SizeXXL
	}
}
