package world

import (
	"context"
	"math"
	"math/rand"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Combat rating indices for spells matching TrinityCore SharedDefines.h:1760-1790
const (
	CombatRatingHitSpell      uint8 = 7  // CR_HIT_SPELL
	CombatRatingCritSpell     uint8 = 10 // CR_CRIT_SPELL
	CombatRatingHasteSpell    uint8 = 19 // CR_HASTE_SPELL
	CombatRatingHitTakenSpell uint8 = 13 // CR_HIT_TAKEN_SPELL
)

// spellRatingHitPct converts a hit rating to percent using the same
// Gt-based divisor as getSpellHitPct (26.231995 rating = 1% at level 80).
func spellRatingHitPct(rating float64, level uint8) float64 {
	if rating <= 0 {
		return 0
	}
	lvl := float64(level)
	if lvl <= 0 {
		lvl = 80
	}
	ratingPerPct := 26.231995 * (lvl / 80.0)
	if ratingPerPct < 5.0 {
		ratingPerPct = 5.0
	}
	return rating / ratingPerPct
}

// getSpellHastePct returns the spell haste percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HASTE_SPELL) (Player.cpp:8800).
func (s *session) getSpellHastePct() float64 {
	if s == nil || s.player == nil {
		return 0
	}
	rating := float64(s.player.CombatRatings[CombatRatingHasteSpell])
	if rating <= 0 {
		return 0
	}
	lvl := float64(s.player.Level)
	if lvl <= 0 {
		lvl = 80
	}
	// At level 80: 32.789989 rating = 1.0% spell haste (from gtCombatRatings.dbc)
	ratingPerPct := 32.789989 * (lvl / 80.0)
	if ratingPerPct < 5.0 {
		ratingPerPct = 5.0
	}
	return rating / ratingPerPct
}

// getSpellHitPct returns the bonus spell hit percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HIT_SPELL) (Player.cpp:8800).
func (s *session) getSpellHitPct() float64 {
	if s == nil || s.player == nil {
		return 0
	}
	rating := float64(s.player.CombatRatings[CombatRatingHitSpell])
	hit := spellRatingHitPct(rating, s.player.Level)
	// Player::UpdateSpellHitChances (StatSystem.cpp:860-864):
	// m_modSpellHitChance = aura 55 sum + CR_HIT_SPELL rating bonus.
	hit += float64(s.playerAuraModifier(spellAuraModSpellHitChance))
	return hit
}

// spellHitTableBonus mirrors the caster/victim aura and rating legs of
// WorldObject::MagicSpellHitResult (Object.cpp:2544-2561) folded into the
// base level-diff hit table: the aura-55 + CR_HIT_SPELL caster leg (via
// getSpellHitPct), the caster-side school-masked 199 leg, the victim-side
// school-masked 186 leg, the victim-side 160 AoE-avoidance leg (AoE spells
// only), and the victim player's CR_HIT_TAKEN_SPELL rating leg.
// Documented deltas: the mechanic/debuff-resist and deflect rolls,
// creature-victim 186/160 auras (no misc-masked creature aura sum), the
// SPELLMOD_RESIST_MISS_CHANCE arm on the periodic-tick path
// (persistentAreaTickMissed has no caster session) — on the player-cast
// paths it folds the level-diff base at the call sites via
// magicSpellHitResultFromBase (Object.cpp:2534-2536).
func (s *session) spellHitTableBonus(spell wotlk.Spell, targetSess *session) float64 {
	bonusHit := s.getSpellHitPct()
	bonusHit += float64(s.playerAuraModifierByMiscMask(spellAuraModIncreasesSpellPctToHit, int32(spell.SchoolMask)))
	if targetSess != nil && targetSess.player != nil {
		bonusHit += float64(targetSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellHitChance, int32(spell.SchoolMask)))
		bonusHit -= spellRatingHitPct(float64(targetSess.player.CombatRatings[CombatRatingHitTakenSpell]), targetSess.player.Level)
		if isAreaEnemySpell(spell) {
			bonusHit -= float64(targetSess.playerAuraModifier(spellAuraModAoeAvoidance))
		}
	}
	return bonusHit
}

// calculateSpellHitChance calculates the chance [0.0, 1.0] for a spell to hit the target,
// based on caster level, target level, whether target is a player or creature, and caster's Spell Hit Rating.
// Base table mirrors WorldObject::MagicSpellHitResult (Object.cpp:2528-2532)
// plus the m_modSpellHitChance leg (aura 55 + rating via getSpellHitPct);
// the 199/186/160/rating-taken legs live in spellHitTableBonus on the full
// cast paths, and the SPELLMOD_RESIST_MISS_CHANCE fold has no spell context
// on this damage-shield-only roll.
func (s *session) calculateSpellHitChance(targetLevel uint8, isTargetPlayer bool) float64 {
	if s == nil || s.player == nil {
		return 1.0
	}
	casterLevel := s.player.Level
	if casterLevel == 0 {
		casterLevel = 80
	}
	if targetLevel == 0 {
		targetLevel = casterLevel
	}

	levelDiff := int(targetLevel) - int(casterLevel)
	lchance := 11.0
	if isTargetPlayer {
		lchance = 7.0
	}
	// WorldObject::MagicSpellHitResult (Object.cpp:2528-2532): 96 - leveldif
	// below 3 (so a lower-level target raises the base above 96), then
	// 94 - (leveldif-2)*lchance (7 PvP, 11 PvE; an 83 boss vs 80 is 83%).
	hitChance := 100.0
	if levelDiff < 3 {
		hitChance = 96.0 - float64(levelDiff)
	} else {
		hitChance = 94.0 - float64(levelDiff-2)*lchance
	}

	// Add spell hit percentage from gear rating (CombatRatingHitSpell = 7)
	hitChance += s.getSpellHitPct()

	// C++ clamps with RoundToInterval(HitChance, 0, 10000) (Object.cpp:2557):
	// a fully-negative table is a guaranteed miss, no 1% floor.
	if hitChance > 100.0 {
		hitChance = 100.0
	}
	if hitChance < 0.0 {
		hitChance = 0.0
	}

	return hitChance / 100.0
}

// rollSpellHit rolls whether a spell hits or misses the target.
func (s *session) rollSpellHit(targetLevel uint8, isTargetPlayer bool) bool {
	chance := s.calculateSpellHitChance(targetLevel, isTargetPlayer)
	return rand.Float64() < chance
}

// calculateSpellCastTime mirrors TrinityCore SpellInfo::CalcCastTime
// (SpellInfo.cpp:3091) plus WorldObject::ModSpellCastTime (Object.cpp:2448):
// the SpellCastTimes.dbc base is multiplied by the cast-speed modifier
// (UNIT_MOD_CAST_SPEED = 1/(1+hastePct/100), fed by CR_HASTE_SPELL rating
// via Player::ApplyCastTimePercentMod — Player.cpp:5621), then non-auto-repeat
// ranged spells with ATTR0_REQ_AMMO gain +500ms (SpellInfo.cpp:3102).
// Haste skips ATTR0_ABILITY / ATTR0_TRADESPELL / ATTR3_NO_DONE_BONUS spells
// and, for players, spells with no spell family name (Object.cpp:2462-2468).
// Player spell mods (SPELLMOD_CASTING_TIME) apply to the base before the
// haste multiplier (Object.cpp:2455, ahead of Object.cpp:2462).
// Noted gaps (not stubs): the ranged-attack-speed
// branch (m_modAttackSpeedPct[RANGED_ATTACK], Object.cpp:2470) has no Go
// ranged-haste infra, so that branch is a no-op here.
func (s *session) calculateSpellCastTime(spell wotlk.Spell) uint32 {
	baseCastTime := int32(0)
	if s.server != nil && s.server.Data != nil && spell.CastingTimeIndex > 0 {
		if value, ok, err := s.server.Data.SpellCastTime(spell.CastingTimeIndex); err == nil && ok && value > 0 {
			baseCastTime = int32(value)
		}
	}
	if baseCastTime == 0 {
		return 0
	}
	castTime := s.applySpellMod(spell, spellModCastingTime, baseCastTime)
	reqAmmo := spell.Attributes&spellAttr0ReqAmmo != 0 && spell.AttributesEx1&spellAttr2AutorepeatFlag == 0
	switch {
	case s.player != nil && spell.Attributes&(spellAttr0Ability|spellAttr0Tradespell) == 0 && spell.AttributesEx3&spellAttr3NoDoneBonus == 0 && spell.SpellFamilyName != 0:
		// Unit::CanInstantCast (Object.cpp:2468), set by
		// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3904-3919):
		// an SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK (65) effect with amount
		// >= 1000 flags the unit for instant casts, ahead of the haste
		// multiplier. C++ re-evaluates on aura remove (the flag clears
		// unless another >=1000 effect remains); Go reads the live aura set
		// on every cast, so no cached flag can go stale.
		if s.hasInstantCastAura() {
			// No early return: SpellInfo::CalcCastTime
			// (SpellInfo.cpp:3102) adds the REQ_AMMO +500 AFTER
			// ModSpellCastTime, so an instant-zeroed ranged cast still
			// costs 500ms; the +500 arm below runs for it.
			castTime = 0
		} else {
			// AuraEffect::HandleModCombatSpeedPct's cast-time arm
			// (SpellAuraEffects.cpp:3962/3967) via Unit::ApplyCastTimePercentMod
			// (Unit.cpp:10867): live 193/252 effects multiply UNIT_MOD_CAST_SPEED
			// (combatSlowCastFactor), composing with the rating-haste divisor.
			if slowFactor := s.combatSlowCastFactor(); slowFactor != 1 {
				castTime = int32(float64(castTime) * slowFactor)
			}
			// AuraEffect::HandleModCastingSpeed's sub-1000 arm
			// (SpellAuraEffects.cpp:3929-3936): live 65/216 effects multiply
			// UNIT_MOD_CAST_SPEED (castingSpeedCastFactor), composing with the
			// combat-slow and rating-haste legs.
			if castFactor := s.castingSpeedCastFactor(); castFactor != 1 {
				castTime = int32(float64(castTime) * castFactor)
			}
			if hastePct := s.getSpellHastePct(); hastePct > 0 {
				castTime = int32(float64(castTime) / (1.0 + hastePct/100.0))
			}
		}
	case reqAmmo:
		// Ranged-attack-speed branch (Object.cpp:2470) — no Go ranged-haste infra, no-op.
	case len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3881 && s.hasAura(67556):
		castTime = 500 // cooking with Chef Hat (Object.cpp:2471)
	}
	if reqAmmo {
		castTime += 500
	}
	if castTime < 0 {
		return 0
	}
	return uint32(castTime)
}

// hasInstantCastAura mirrors Unit::CanInstantCast (Unit.h:1674): true when
// the player carries an SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK (65) effect
// with amount >= 1000 (AuraEffect::HandleModCastingSpeed,
// SpellAuraEffects.cpp:3904-3919). Amounts below 1000 take the normal
// cast-speed percent path and do not trigger the flag.
func (s *session) hasInstantCastAura() bool {
	for _, amount := range s.auraTypeModifiers(spellAuraCastingSpeedNotStack) {
		if amount >= 1000 {
			return true
		}
	}
	return false
}

// calculateSpellCritChance resolves the probability [0.0, 1.0] of a spell critical strike.
// Mirrors TrinityCore Player::UpdateSpellCritChance (StatSystem.cpp:819):
// school 0 (SPELL_SCHOOL_NORMAL) is zeroed; other schools sum the Gt-table
// Intellect contribution (Player::GetSpellCritFromIntellect, Player.cpp:5502),
// SPELL_AURA_MOD_SPELL_CRIT_CHANCE (57) and SPELL_AURA_MOD_CRIT_PCT (290),
// the school-masked SPELL_AURA_MOD_SPELL_CRIT_CHANCE_SCHOOL (71) term, and the
// CR_CRIT_SPELL rating bonus. isPeriodic selects the periodic-tick done side
// (Aura::CalcPeriodicCritChance, SpellAuras.cpp:494-502); the direct-spell
// done side runs through Unit::SpellCritChanceDone (Unit.cpp:7167-7214).
func (s *session) calculateSpellCritChance(targetGUID uint64, schoolMask uint8, spell wotlk.Spell, isPeriodic bool) float64 {
	if s == nil || s.player == nil {
		return 0.05
	}

	// Physical schools never crit via spell crit.
	if schoolMask == 1 {
		return 0
	}

	// 1. Intellect contribution from the Gt tables (includes the class base
	// crit from gtChanceToSpellCritBase.dbc): crit = critBase +
	// GetStat(STAT_INTELLECT)*critRatio, *100.
	critPct := s.getSpellCritFromIntellect(s.player)

	// 2. Flat aura bonuses.
	critPct += float64(s.playerAuraModifier(spellAuraModSpellCritChance))
	critPct += float64(s.playerAuraModifier(spellAuraModCritPct))

	// 3. School-specific aura bonus (Unit.cpp:4937: effect MiscValue & school mask).
	critPct += float64(s.playerAuraModifierByMiscMask(spellAuraModSpellCritChanceSchool, int32(schoolMask)))

	lvl := float64(s.player.Level)
	if lvl <= 0 {
		lvl = 80
	}

	// 4. Spell Crit Rating (CR_CRIT_SPELL = 10): 45.905987 rating per 1.0% crit at level 80
	rating := float64(s.player.CombatRatings[CombatRatingCritSpell])
	if rating > 0 {
		ratingPerPct := 45.905987 * (lvl / 80.0)
		if ratingPerPct < 5.0 {
			ratingPerPct = 5.0
		}
		critPct += rating / ratingPerPct
	}

	// 4b. Caster spell mods (Unit::SpellCritChanceDone, Unit.cpp:7207-7211):
	// SPELLMOD_CRITICAL_CHANCE folds into the done chance before the taken
	// side (resilience) runs, so PCT mods multiply the pre-resilience base
	// exactly as in C++. C++ bakes this once at aura apply for periodic
	// ticks (Aura::SaveCasterInfo); Go recomputes per tick, which matches
	// the baked value while the caster's mods are unchanged.
	critPct = s.applySpellModFloat(spell, spellModCriticalChance, critPct)

	// 5. Defender resilience reduction (in PvP)
	critPct = s.applyTakenCritResilience(targetGUID, critPct)

	if critPct < 0 {
		critPct = 0
	}
	if critPct > 100 {
		critPct = 100
	}

	return critPct / 100.0
}

// applyTakenCritResilience mirrors the resilience arm of
// Unit::SpellCritChanceTaken (Unit.cpp:7234-7235): the victim's resilience
// reduces the crit-chance base, in percent units. Extracted from
// calculateSpellCritChance so the INHERIT_CRIT_FROM_AURA seed path
// (directSpellCritChance) can run the same taken arm on the inherited base.
func (s *session) applyTakenCritResilience(targetGUID uint64, chancePct float64) float64 {
	if s == nil || s.server == nil || targetGUID == 0 || targetGUID == s.playerGUID {
		return chancePct
	}
	if vicSess := s.server.findSessionByGUID(targetGUID); vicSess != nil {
		critBP := int32(math.Round(chancePct * 100))
		vicSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenSpell, &critBP)
		chancePct = float64(critBP) / 100.0
	}
	return chancePct
}

// playerAuraModifierByMiscMask sums the active amounts of auras of the given
// type whose MiscValue overlaps miscMask.
// Mirrors TrinityCore Unit::GetTotalAuraModifierByMiscMask (Unit.cpp:4937):
// (effect MiscValue & miscMask) != 0.
func (s *session) playerAuraModifierByMiscMask(auraType uint32, miscMask int32) float32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var total float32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			if effect.MiscValue&miscMask == 0 {
				continue
			}
			total += float32(aura.Amounts[index])
		}
	}
	return total
}

// auraTypeModifiersFiltered returns per-effect amounts of the given aura type
// for which match(effect MiscValue) is true. It mirrors
// Unit::GetTotalAuraModifierByMiscMask (Unit.cpp:4937) when match tests the
// mask overlap, and Unit::GetTotalAuraModifierByMiscValue (Unit.cpp:4977-4985)
// when match tests equality. The structure follows auraTypeModifiers in
// movement_speed.go: per-effect amounts from loadedAuras via the DBC spell
// effects, with the stored single-amount fallback.
func (s *session) auraTypeModifiersFiltered(auraType uint32, match func(miscValue int32) bool) []int32 {
	cands := s.auraModifierCandidatesFiltered(auraType, match)
	result := make([]int32, 0, len(cands))
	for _, c := range cands {
		result = append(result, c.amount)
	}
	return result
}

// maxPositiveAuraModifierByMiscMask mirrors Unit::GetMaxPositiveAuraModifierByMiscMask
// (Unit.cpp:4945): the largest positive amount of the given aura type whose
// effect MiscValue overlaps miscMask, 0 when none.
func (s *session) maxPositiveAuraModifierByMiscMask(auraType uint32, miscMask int32) int32 {
	maxValue := int32(0)
	for _, amount := range s.auraTypeModifiersFiltered(auraType, func(miscValue int32) bool {
		return miscValue&miscMask != 0
	}) {
		if amount > maxValue {
			maxValue = amount
		}
	}
	return maxValue
}

// maxNegativeAuraModifierByMiscValue mirrors
// Unit::GetMaxNegativeAuraModifierByMiscValue (Unit.cpp:4987-4995): the
// most-negative amount of the given aura type whose effect MiscValue equals
// miscValue (0 when no negative amount exists).
func (s *session) maxNegativeAuraModifierByMiscValue(auraType uint32, miscValue int32) int32 {
	minValue := int32(0)
	for _, amount := range s.auraTypeModifiersFiltered(auraType, func(mv int32) bool {
		return mv == miscValue
	}) {
		if amount < minValue {
			minValue = amount
		}
	}
	return minValue
}

// totalAuraModifierByMiscValue mirrors Unit::GetTotalAuraModifierByMiscValue
// (Unit.cpp:4977-4985): the same-effect-gated sum of amounts of the given
// aura type whose effect MiscValue equals miscValue.
func (s *session) totalAuraModifierByMiscValue(auraType uint32, miscValue int32) int32 {
	var total int32
	for _, amount := range s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesFiltered(auraType, func(mv int32) bool {
		return mv == miscValue
	})) {
		total += amount
	}
	return total
}

// totalAuraModifierByMechanicMask mirrors the SPELL_AURA_MECHANIC_DURATION_MOD
// (232) arm of WorldObject::ModSpellDuration (Object.cpp:2376-2381): the sum of
// amounts of the aura type whose effect MiscValue names a mechanic inside
// mechanicMask (the AuraEffect predicate is mechanicMask & (1 << miscValue)).
func (s *session) totalAuraModifierByMechanicMask(auraType uint32, mechanicMask uint32) int32 {
	var total int32
	for _, amount := range s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesFiltered(auraType, func(mv int32) bool {
		return mv >= 0 && mv < 32 && mechanicMask&(1<<uint32(mv)) != 0
	})) {
		total += amount
	}
	return total
}

// maxNegativeAuraModifierByMechanicMask mirrors the
// SPELL_AURA_MECHANIC_DURATION_MOD_NOT_STACK (234) arm of
// WorldObject::ModSpellDuration (Object.cpp:2381): the most-negative amount
// among the mechanic-gated effects of the aura type (0 when none is negative).
func (s *session) maxNegativeAuraModifierByMechanicMask(auraType uint32, mechanicMask uint32) int32 {
	minValue := int32(0)
	for _, amount := range s.auraTypeModifiersFiltered(auraType, func(mv int32) bool {
		return mv >= 0 && mv < 32 && mechanicMask&(1<<uint32(mv)) != 0
	}) {
		if amount < minValue {
			minValue = amount
		}
	}
	return minValue
}

// hasAuraTypeWithMiscValue mirrors Unit::HasAuraTypeWithMiscvalue: true when
// any live effect of the aura type carries the given misc value.
func (s *session) hasAuraTypeWithMiscValue(auraType uint32, miscValue int32) bool {
	return len(s.auraTypeModifiersFiltered(auraType, func(mv int32) bool {
		return mv == miscValue
	})) > 0
}

// hasAuraTypeWithAmount mirrors Unit::HasAuraTypeWithValue (Unit.cpp:4698):
// true when any live effect of the aura type has amount == value. This is the
// gate Player::Regenerate uses for SPELL_AURA_PREVENT_REGENERATE_POWER
// (Player.cpp:2123) — the DBC amount carries the power index (e.g. Aura of
// Despair 62692's effect has no value, i.e. amount 0 = POWER_MANA), not the
// misc value.
func (s *session) hasAuraTypeWithAmount(auraType uint32, value int32) bool {
	for _, amount := range s.auraTypeModifiers(auraType) {
		if amount == value {
			return true
		}
	}
	return false
}

// rollSpellCrit rolls whether the spell achieves a critical strike.
// C++ Unit::SpellCritChanceDone (Unit.cpp:7167-7170): direct (non-periodic)
// spells without SPELL_ATTR0_CU_CAN_CRIT never crit.
func (s *session) rollSpellCrit(targetGUID uint64, schoolMask uint8, spell wotlk.Spell) bool {
	if spell.Attributes&spellAttr0CuCanCrit == 0 {
		return false
	}
	return rand.Float64() < s.calculateSpellCritChance(targetGUID, schoolMask, spell, false)
}

// directSpellCritChance is the full direct-spell crit probability: the
// CU_CAN_CRIT gate, the done side (calculateSpellCritChance), and the
// victim-side taken arms below. Mirrors Spell::DoEffectOnLaunchTarget
// (Spell.cpp:7784-7788): the m_spellValue->CriticalChance seed
// (SPELLVALUE_CRIT_CHANCE, carried here as inheritCritBase in probability
// units, 0 = unset) replaces the SpellCritChanceDone leg, then
// SpellCritChanceTaken runs on top. The m_attackType routing from
// SpellInfo::GetAttackType (SpellInfo.cpp:1266)
// applies: melee/ranged-DmgClass spells use the weapon-crit done leg
// (Unit::GetUnitCriticalChanceDone, Unit.cpp:2819) and the
// GetUnitCriticalChanceTaken victim leg (Unit.cpp:2846); SPELL_DAMAGE_CLASS_NONE
// spells never crit (both legs return 0).
func (s *session) directSpellCritChance(ctx context.Context, target combatTarget, isPlayerVictim bool, schoolMask uint8, spell wotlk.Spell, inheritCritBase float64) float64 {
	if spell.Attributes&spellAttr0CuCanCrit == 0 {
		return 0
	}
	switch spell.DefenseType {
	case spellDamageClassMelee, spellDamageClassRanged:
		return s.directWeaponCritChance(ctx, target, isPlayerVictim, schoolMask, spell)
	case spellDamageClassMagic:
		chance := inheritCritBase
		if chance == 0 {
			chance = s.calculateSpellCritChance(target.GUID, schoolMask, spell, false)
		} else {
			// Spell::DoEffectOnLaunchTarget (Spell.cpp:7782-7788): the
			// SPELLVALUE_CRIT_CHANCE seed (stored percent/100 at :7890)
			// replaces the done leg, but the taken arms still run on top —
			// resilience here (Unit::SpellCritChanceTaken, Unit.cpp:7234-7235),
			// the 179/197 victim auras below. A zero seed falls back to the
			// done leg exactly like C++'s if (!critChance). The
			// melee/ranged-DmgClass seed arm (GetUnitCriticalChanceTaken on
			// the inherited base) has no Go model and stays unbridged.
			chance = s.applyTakenCritResilience(target.GUID, chance*100) / 100.0
		}
		// Unit::SpellCritChanceTaken ends max(chance, 0) (Unit.cpp:7213):
		// the resilience reduction is unclamped, so the sum clamps here.
		total := chance + s.directSpellTakenCritBonus(ctx, target, isPlayerVictim, schoolMask, spell)
		if total < 0 {
			total = 0
		}
		return total
	default:
		return 0
	}
}

// rollDirectSpellCrit rolls a direct-spell crit including the victim taken arms.
func (s *session) rollDirectSpellCrit(ctx context.Context, target combatTarget, isPlayerVictim bool, schoolMask uint8, spell wotlk.Spell, inheritCritBase float64) bool {
	return rand.Float64() < s.directSpellCritChance(ctx, target, isPlayerVictim, schoolMask, spell, inheritCritBase)
}

// spellWeaponAttackType mirrors SpellInfo::GetAttackType (SpellInfo.cpp:1266-1290),
// the m_attackType the spell constructor derives for DoEffectOnLaunchTarget's
// crit legs (Spell.cpp:7786-7787). MELEE-DmgClass spells use the offhand when
// SPELL_ATTR3_REQ_OFFHAND is set; RANGED-DmgClass spells use the ranged attack
// when they are ranged-weapon spells; other spells use the ranged attack only
// for auto-repeat (wands), else the base attack.
func spellWeaponAttackType(spell wotlk.Spell) protocol.WeaponAttackType {
	switch spell.DefenseType {
	case spellDamageClassMelee:
		if spell.AttributesEx3&spellAttr3ReqOffhand != 0 {
			return protocol.OffAttack
		}
		return protocol.BaseAttack
	case spellDamageClassRanged:
		if isRangedWeaponSpell(spell) {
			return protocol.RangedAttack
		}
		return protocol.BaseAttack
	default:
		if spell.AttributesEx1&spellAttr2AutorepeatFlag != 0 {
			return protocol.RangedAttack
		}
		return protocol.BaseAttack
	}
}

// directWeaponCritChance is the full direct-spell crit probability for
// SPELL_DAMAGE_CLASS_MELEE/RANGED spells: the weapon-crit done leg plus the
// GetUnitCriticalChanceTaken victim leg (Unit.cpp:7200-7201, 7378-7386).
func (s *session) directWeaponCritChance(ctx context.Context, target combatTarget, isPlayerVictim bool, schoolMask uint8, spell wotlk.Spell) float64 {
	if s == nil {
		return 0
	}
	attackType := spellWeaponAttackType(spell)
	chance := s.directWeaponCritChanceDone(ctx, spell, schoolMask, attackType)
	return s.directWeaponCritChanceTaken(ctx, target, isPlayerVictim, spell, attackType, chance)
}

// directWeaponCritChanceDone mirrors the MELEE/RANGED arms of
// Unit::SpellCritChanceDone (Unit.cpp:7196-7211): GetUnitCriticalChanceDone
// (Unit.cpp:2819-2844) plus the school-masked
// SPELL_AURA_MOD_SPELL_CRIT_CHANCE_SCHOOL (71) term, then
// SPELLMOD_CRITICAL_CHANCE via the spell-mod owner, clamped at zero.
// For players the weapon-crit basis is the derived PLAYER_*_CRIT_PERCENTAGE
// field selected by attack type; the flat aura terms (52/290) already ride
// inside that field (UpdateCritPercentage, StatSystem.cpp:624, via
// UpdateWeaponDependentCritAuras — calculatePlayerStats bakes the gated 52
// and the 290 into the stored fields), so they are NOT re-added here:
// C++ counts each once. The weapon-skill term (0.04%/skill vs max for
// level) has no Go model and stays a residual.
func (s *session) directWeaponCritChanceDone(ctx context.Context, spell wotlk.Spell, schoolMask uint8, attackType protocol.WeaponAttackType) float64 {
	if s == nil || s.player == nil {
		return 0
	}
	var chance float64
	switch attackType {
	case protocol.OffAttack:
		chance = float64(s.player.OffhandCrit)
	case protocol.RangedAttack:
		chance = float64(s.player.RangedCrit)
	default:
		chance = float64(s.player.MeleeCrit)
	}
	// The 52/290 flat terms ride inside the stored PLAYER_*_CRIT_PERCENTAGE
	// fields already (see the function comment); re-adding them here
	// double-counted them — C++ SpellCritChanceDone counts each once
	// (Unit.cpp:7196-7211 + StatSystem.cpp:624).
	chance += float64(s.playerAuraModifierByMiscMask(spellAuraModSpellCritChanceSchool, int32(schoolMask)))
	chance = s.applySpellModFloat(spell, spellModCriticalChance, chance)
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// creatureSpellCritChanceTaken mirrors the victim-side arms of
// Unit::SpellCritChanceTaken (Unit.cpp:7228-7240) for creature-cast direct
// spells, returning the full crit chance (done + taken), never negative.
// SPELL_DAMAGE_CLASS_MAGIC, non-positive only: the victim's 179 (school-
// masked) runs BEFORE the resilience reduction, which uses CR_CRIT_TAKEN_SPELL,
// and the victim's 197 folds in AFTER (Unit.cpp:7230-7239) — resilience is a
// flat subtractive reduction (Unit.cpp:12384), so the order is load-bearing.
// SPELL_DAMAGE_CLASS_MELEE/RANGED take the Unit::GetUnitCriticalChanceTaken
// leg (Unit.cpp:2858-2901): victim flat 187/188 by attack type
// (SpellInfo::GetAttackType via spellWeaponAttackType), victim 308 filtered
// by the caster GUID, resilience with the melee/ranged taken rating, victim
// 197 post-resilience (no positivity gate on this leg), then the weapon-skill
// vs defense-skill bonus (5/level by construction, same convention as
// directWeaponCritChanceTaken). The Rend and Tear / Victory Rush caster arms
// (Unit.cpp:7353-7376) read the caster's dummy auras — creature casters never
// carry them, so they stay unbridged. canResilience gates
// Unit::CanApplyResilience (Unit.cpp:12333); the reduction itself runs on
// player victims directly and on creature victims through the owner session
// (Unit.cpp:12342-12350 — wild creatures resolve to nil and skip it). The
// taken arms run even when
// the done chance is zero (Spell::DoEffectOnLaunchTarget, Spell.cpp:7782-7790
// runs the taken fold unconditionally) — there is no done-gate before them;
// the non-critting-spell early zero above keeps that unconditional fold from
// making CU_CAN_CRIT-less spells crittable.
func (srv *Server) creatureSpellCritChanceTaken(doneChance float64, vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool, casterGUID uint64, casterLevel, victimLevel uint32, schoolMask uint8, spell wotlk.Spell, canResilience bool) float64 {
	if srv == nil {
		return doneChance
	}
	// Unit::SpellCritChanceTaken (Unit.cpp:7229-7231): direct (non-periodic)
	// spells without SPELL_ATTR0_CU_CAN_CRIT never crit — the whole chance
	// zeroes out before any taken arm runs. Both Go call sites are direct
	// damage, so the isPeriodic leg has no bridge.
	if spell.Attributes&spellAttr0CuCanCrit == 0 {
		return 0
	}
	chance := doneChance * 100.0
	// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim owned
	// by a player takes the owner's resilience — combat ratings live on
	// player sessions only, so the owner session carries the reduction.
	// Charm does not change the C++ owner field (UNIT_FIELD_SUMMONEDBY):
	// a charmed pet victim resolves to its pre-charm owner, and a
	// creature charmer resolves to nil — wild creatures skip it.
	resilSess := vicSess
	if !isPlayerVictim && srv != nil {
		// Unit::ApplyResilience (Unit.cpp:12342-12343): a non-player
		// vehicle victim takes no resilience at all — the early return
		// fires before the owner lookup below.
		if motion := srv.findCreatureMotion(victimKey.Map, victimKey.InstanceID, victimKey.GUID); motion != nil && srv.creatureVictimTakesResilience(motion) {
			resilSess = srv.ownerPlayerSessionOfMotion(motion)
		}
	}
	applyChanceResilience := func(cr uint8) {
		if !canResilience || resilSess == nil {
			return
		}
		critBP := int32(math.Round(chance * 100))
		resilSess.applyResilienceToMeleeCritChance(true, cr, &critBP)
		chance = float64(critBP) / 100.0
	}
	takenFlat := func(auraType uint32) float64 {
		if isPlayerVictim && vicSess != nil {
			return float64(vicSess.playerAuraModifier(auraType))
		}
		return float64(creatureAuraModifierSum(srv, victimKey, auraType))
	}
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if !spellIsPositive(spell) {
			if isPlayerVictim && vicSess != nil {
				chance += float64(vicSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellCritChance, int32(schoolMask)))
			} else {
				for _, amt := range creatureAuraModifiersByMiscMask(srv, victimKey, spellAuraModAttackerSpellCritChance, uint32(schoolMask)) {
					chance += float64(amt)
				}
			}
			applyChanceResilience(CombatRatingCritTakenSpell)
			chance += takenFlat(spellAuraModAttackerSpellAndWeaponCritChance)
		}
		// Unit::SpellCritChanceTaken (Unit.cpp:7332-7336, 7390-7397): the
		// scripted/custom arms sit outside the !IsPositive block, so the
		// creature-victim level suppression and the gated 308 arm run for
		// positive spells too. The scripted arms need a player caster's
		// override-class-script auras and stay unbridged for creature
		// casters; suppression is creature-victim-only, like C++.
		if casterGUID != 0 {
			if !isPlayerVictim {
				chance -= float64(int32(victimLevel)-int32(casterLevel)) * 0.7
			}
			if isPlayerVictim && vicSess != nil {
				chance += vicSess.victimCritChanceForCasterGated(casterGUID, spell)
			} else if !isPlayerVictim {
				chance += creatureVictimCritChanceForCasterGated(srv, victimKey, casterGUID, spell)
			}
		}
	case spellDamageClassMelee, spellDamageClassRanged:
		attackType := spellWeaponAttackType(spell)
		flatAura := uint32(spellAuraModAttackerMeleeCritChance)
		if attackType == protocol.RangedAttack {
			flatAura = spellAuraModAttackerRangedCritChance
		}
		chance += takenFlat(flatAura)
		if isPlayerVictim && vicSess != nil {
			chance += vicSess.victimCritChanceForCaster(casterGUID)
		} else {
			chance += creatureVictimCritChanceForCaster(srv, victimKey, casterGUID)
		}
		cr := uint8(CombatRatingCritTakenMelee)
		if attackType == protocol.RangedAttack {
			cr = CombatRatingCritTakenRanged
		}
		applyChanceResilience(cr)
		chance += takenFlat(spellAuraModAttackerSpellAndWeaponCritChance)
		// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2861): the skill arm
		// reads the victim's defense skill minus the attacker weapon
		// skill. A creature attacker reads 5/level for its own weapon
		// skill; a player victim reads the real defense skill
		// (GetDefenseSkillValue, Unit.cpp:2638 — max when the caster is
		// player-controlled, which is exactly the canResilience gate).
		skillDiff := (int32(victimLevel) - int32(casterLevel)) * 5
		if isPlayerVictim && vicSess != nil {
			skillDiff = int32(vicSess.defenseSkillValue(canResilience)) - int32(casterLevel)*5
		}
		if isPlayerVictim {
			chance += -float64(skillDiff) * 0.04
		} else {
			chance += -float64(skillDiff) * 0.12
			if skillDiff >= 15 {
				chance -= 3.0
			}
		}
	default:
		return doneChance
	}
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// creatureCritDamageAuraMultiplier mirrors the creature half of the
// SPELL_AURA_MOD_CRIT_DAMAGE_BONUS (163) arm in
// Unit::SpellCriticalDamageBonus (Unit.cpp:7428): the product of
// (1 + amount/100) over the caster's 163 auras whose effect misc mask
// intersects the spell school.
func creatureCritDamageAuraMultiplier(srv *Server, key creatureAuraKey, schoolMask uint32) float64 {
	mult := 1.0
	if srv == nil || srv.Data == nil || key.GUID == 0 || schoolMask == 0 {
		return mult
	}
	for _, amt := range creatureAuraModifiersByMiscMask(srv, key, spellAuraModCritDamageBonus, schoolMask) {
		mult *= 1.0 + float64(amt)/100.0
	}
	return mult
}

// creatureCritPercentVersus mirrors the SPELL_AURA_MOD_CRIT_PERCENT_VERSUS
// (169) arm in Unit::SpellCriticalDamageBonus (Unit.cpp:7431): the sum of the
// caster's 169-aura amounts whose effect misc mask intersects the victim's
// creature-type mask.
func creatureCritPercentVersus(srv *Server, key creatureAuraKey, victimCreatureTypeMask uint32) int32 {
	if srv == nil || srv.Data == nil || key.GUID == 0 || victimCreatureTypeMask == 0 {
		return 0
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	var total int32
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritPercentVersus {
				continue
			}
			if uint32(effect.MiscValue)&victimCreatureTypeMask == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 {
				amount = effect.BasePoints
			}
			total += amount
		}
	}
	return total
}

// creatureSpellCriticalDamageBonus mirrors Unit::SpellCriticalDamageBonus
// (Unit.cpp:7411-7449) for creature casters: base 50% (the melee/ranged 100%
// arm lives in creatureSpellWeaponCritDamageBonus), the caster's 163
// multiplier product by school misc mask, and the caster's 169 sum by the
// victim's creature-type mask, folded as AddPct over the bonus before the
// bonus rejoins the damage (Unit.cpp:7433-7435). modOwner is the caster's
// Unit::GetSpellModOwner() — the owner player session for player-owned
// creature casters, nil for wild creatures; its SPELLMOD_CRIT_DAMAGE_BONUS
// folds into the net bonus only when the base damage exceeds it (Unit.cpp:
// 7436-7442 — the int32->uint32 wrap means a negative net bonus skips the
// arm, mirrored by the net >= 0 guard). The pre-existing nil-session
// convention carried the base only.
func (srv *Server) creatureSpellCriticalDamageBonus(casterKey creatureAuraKey, schoolMask uint32, damage uint32, victimCreatureTypeMask uint32, spell wotlk.Spell, modOwner *session) uint32 {
	critBonus := int64(damage) + int64(damage)/2
	if srv != nil {
		critMod := (creatureCritDamageAuraMultiplier(srv, casterKey, schoolMask) - 1.0) * 100.0
		critMod += float64(creatureCritPercentVersus(srv, casterKey, victimCreatureTypeMask))
		if critBonus != 0 && critMod != 0 {
			// AddPct(int32 base, float pct): base += int32(float32(base) * pct / 100).
			critBonus += int64(float32(critBonus) * float32(critMod) / 100.0)
		}
	}
	if modOwner != nil {
		net := critBonus - int64(damage)
		if net >= 0 && int64(damage) > net {
			critBonus = int64(damage) + int64(modOwner.applySpellMod(spell, spellModCritDamageBonus, int32(net)))
		}
	}
	if critBonus < 0 {
		return 0
	}
	return uint32(critBonus)
}

// creatureSpellWeaponCritDamageBonus mirrors the MELEE/RANGED arm of
// Unit::CalculateSpellDamageTaken (Unit.cpp:1045-1062) for creature casters:
// the bonus starts at the base damage, the owner's SPELLMOD_CRIT_DAMAGE_BONUS
// folds into that copy via the caster's GetSpellModOwner() (Unit.cpp:1048-1050;
// modOwner nil-safe — wild creatures keep the unmodified base), then the
// victim's 203/204 crit-damage auras by attack type, the caster's 163
// multiplier by school mask, and the caster's 169 sum by the victim's
// creature-type mask fold as one percent add over the total (AddPct,
// Unit.cpp:1059-1061). The npcbot legs stay unbridged — the pre-existing
// nil-session convention carried the double only.
func (srv *Server) creatureSpellWeaponCritDamageBonus(casterKey creatureAuraKey, victimKey creatureAuraKey, vicSess *session, isPlayerVictim bool, schoolMask uint32, damage uint32, spell wotlk.Spell, victimCreatureTypeMask uint32, modOwner *session) uint32 {
	// Unit.cpp:1046-1050: crit_bonus starts at the base damage and the
	// owner's spell mod folds into that copy (applySpellMod is nil-receiver
	// safe, returning the base unchanged for wild casters).
	critBonus := int64(modOwner.applySpellMod(spell, spellModCritDamageBonus, int32(damage)))
	total := int64(damage) + critBonus
	if srv != nil {
		var critPctDamageMod float64
		auraType := uint32(spellAuraModAttackerMeleeCritDmg)
		if spellWeaponAttackType(spell) == protocol.RangedAttack {
			auraType = spellAuraModAttackerRangedCritDmg
		}
		if isPlayerVictim && vicSess != nil {
			for _, amount := range vicSess.auraTypeModifiersFiltered(auraType, func(int32) bool { return true }) {
				critPctDamageMod += float64(amount)
			}
		} else {
			critPctDamageMod += float64(creatureAuraModifierSum(srv, victimKey, auraType))
		}
		critPctDamageMod += (creatureCritDamageAuraMultiplier(srv, casterKey, schoolMask) - 1.0) * 100.0
		critPctDamageMod += float64(creatureCritPercentVersus(srv, casterKey, victimCreatureTypeMask))
		if critPctDamageMod != 0 {
			// AddPct(int32 base, float pct): base += int32(float32(base) * pct / 100).
			total += int64(float32(total) * float32(critPctDamageMod) / 100.0)
		}
	}
	if total < 0 {
		return 0
	}
	return uint32(total)
}

// creatureCritPercentVersusMultiplier mirrors the
// SPELL_AURA_MOD_CRIT_PERCENT_VERSUS (169) arm in
// Unit::SpellCriticalHealingBonus (Unit.cpp:7464-7468): unlike the damage
// bonus, where 169 is a sum, the healing bonus multiplies the crit bonus by
// GetTotalAuraMultiplierByMiscMask over the victim's creature-type mask.
func creatureCritPercentVersusMultiplier(srv *Server, key creatureAuraKey, victimCreatureTypeMask uint32) float64 {
	mult := 1.0
	if srv == nil || srv.Data == nil || key.GUID == 0 || victimCreatureTypeMask == 0 {
		return mult
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritPercentVersus {
				continue
			}
			if uint32(effect.MiscValue)&victimCreatureTypeMask == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 {
				amount = effect.BasePoints
			}
			mult *= 1.0 + float64(amount)/100.0
		}
	}
	return mult
}

// creatureCriticalHealingAmountMultiplier mirrors the
// SPELL_AURA_MOD_CRITICAL_HEALING_AMOUNT (50) tail of
// Unit::SpellCriticalHealingBonus (Unit.cpp:7477): every 50 aura multiplies,
// with no misc-mask gate.
func creatureCriticalHealingAmountMultiplier(srv *Server, key creatureAuraKey) float64 {
	mult := 1.0
	if srv == nil || srv.Data == nil || key.GUID == 0 {
		return mult
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCriticalHealingAmount {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 {
				amount = effect.BasePoints
			}
			mult *= 1.0 + float64(amount)/100.0
		}
	}
	return mult
}

// creatureSpellCriticalHealingBonus mirrors Unit::SpellCriticalHealingBonus
// (Unit.cpp:7453-7479) for creature casters: melee/ranged-DmgClass heals take
// a 100% bonus, everything else 50%. The 169 arm runs only when applyVersus
// is set (the direct-heal hit arm passes a null victim in C++,
// Spell.cpp:2507, so both direct sites pass false), and the 50 tail
// multiplies the total. The old nil-session call carried only the base.
func (srv *Server) creatureSpellCriticalHealingBonus(casterKey creatureAuraKey, heal uint32, victimCreatureTypeMask uint32, dmgClass uint32, applyVersus bool) uint32 {
	critBonus := int64(heal) / 2
	if dmgClass == spellDamageClassMelee || dmgClass == spellDamageClassRanged {
		critBonus = int64(heal)
	}
	if srv != nil && applyVersus && victimCreatureTypeMask != 0 {
		critBonus = int64(float64(critBonus) * creatureCritPercentVersusMultiplier(srv, casterKey, victimCreatureTypeMask))
	}
	damage := int64(heal)
	if critBonus > 0 {
		damage += critBonus
	}
	if srv != nil {
		damage = int64(float32(damage) * float32(creatureCriticalHealingAmountMultiplier(srv, casterKey)))
	}
	if damage < 0 {
		return 0
	}
	return uint32(damage)
}

// creatureMeleeCritDamageBonus mirrors the MELEE_HIT_CRIT leg of
// Unit::CalculateMeleeDamage (Unit.cpp:1302-1319) for creature attackers:
// after the x2, AddPct the victim's MOD_ATTACKER_MELEE_CRIT_DAMAGE (203)
// total, the attacker's MOD_CRIT_DAMAGE_BONUS (163) product by the NORMAL
// school mask of a white swing, and the attacker's MOD_CRIT_PERCENT_VERSUS
// (169) sum by the victim's creature-type mask. The old creature and pet
// swing twins doubled only.
func (srv *Server) creatureMeleeCritDamageBonus(attackerKey, victimKey creatureAuraKey, vicSess *session, isPlayerVictim bool, victimCreatureTypeMask uint32, damage uint32) uint32 {
	if damage == 0 {
		return damage
	}
	var mod float64
	if isPlayerVictim && vicSess != nil {
		mod += float64(vicSess.totalAuraModifier(spellAuraModAttackerMeleeCritDmg))
	} else {
		mod += float64(creatureAuraModifierSum(srv, victimKey, spellAuraModAttackerMeleeCritDmg))
	}
	mod += (creatureCritDamageAuraMultiplier(srv, attackerKey, spellSchoolMaskNormal) - 1.0) * 100.0
	mod += float64(creatureCritPercentVersus(srv, attackerKey, victimCreatureTypeMask))
	if mod != 0 {
		nd := float64(damage) * (1 + mod/100)
		if nd < 0 {
			nd = 0
		}
		damage = uint32(nd)
	}
	return damage
}

// directWeaponCritChanceTaken mirrors the MELEE/RANGED arms of
// Unit::SpellCritChanceTaken for direct spells: the Rend and Tear /
// Victory Rush caster class arms (Unit.cpp:7353-7376), then
// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2846-2880) — flat victim
// SPELL_AURA_MOD_ATTACKER_MELEE/RANGED_CRIT_CHANCE (187/188) by attack type,
// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) on the victim, matched to auras
// the attacker cast (no IsAffectedOnSpell gate on this path, per the C++
// lambda), resilience with the melee/ranged taken rating, then SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE
// (197) applied after resilience with no positivity gate (unlike the MAGIC
// leg). The defense-skill vs weapon-skill bonus has no Go weapon-skill model
// and stays a residual; the chance is clamped at zero like C++.
func (s *session) directWeaponCritChanceTaken(ctx context.Context, target combatTarget, isPlayerVictim bool, spell wotlk.Spell, attackType protocol.WeaponAttackType, doneChance float64) float64 {
	if s == nil || s.server == nil {
		return doneChance
	}
	chance := doneChance * 100.0
	// Custom crit by class (Unit.cpp:7353-7376) — MELEE DmgClass only.
	if spell.DefenseType == spellDamageClassMelee {
		switch spell.SpellFamilyName {
		case spellFamilyDruid:
			// Rend and Tear (Unit.cpp:7357-7364): Ferocious Bite
			// (family flags[0] & 0x800000, icon 1680) on a bleeding target
			// gains the caster's eff-1 dummy aura amount (icon 2859).
			if spell.SpellFamilyFlags[0]&0x00800000 != 0 && spell.SpellIconID == 1680 &&
				s.targetHasAuraState(ctx, target.GUID, auraStateBleeding, spell) {
				if amt, ok := s.dummyAuraAmountByIconEffIndex(spellFamilyDruid, 2859, 1); ok {
					chance += float64(amt)
				}
			}
		case spellFamilyWarrior:
			// Victory Rush (Unit.cpp:7368-7375): glyph 58382 eff 0.
			if spell.SpellFamilyFlags[1]&0x100 != 0 {
				if amt, ok := s.auraEffectAmount(58382, 0); ok {
					chance += float64(amt)
				}
			}
		}
	}
	var flatAura uint32 = spellAuraModAttackerMeleeCritChance
	if attackType == protocol.RangedAttack {
		flatAura = spellAuraModAttackerRangedCritChance
	}
	if isPlayerVictim {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			chance += float64(vicSess.playerAuraModifier(flatAura))
			chance += vicSess.victimCritChanceForCaster(s.playerGUID)
			bp := int32(math.Round(chance * 100))
			cr := CombatRatingCritTakenMelee
			if attackType == protocol.RangedAttack {
				cr = CombatRatingCritTakenRanged
			}
			vicSess.applyResilienceToMeleeCritChance(true, cr, &bp)
			chance = float64(bp) / 100.0
			chance += float64(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance))
		}
	} else {
		key := creatureAuraKeyForTarget(target)
		chance += float64(creatureAuraModifierSum(s.server, key, flatAura))
		chance += creatureVictimCritChanceForCaster(s.server, key, s.playerGUID)
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim
		// owned by a player takes the owner's crit-chance reduction — a
		// player caster always applies it (Player.h:1628). The 197 total
		// folds in after resilience (Unit.cpp:2885), like the player arm.
		if vm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && s.server.creatureVictimTakesResilience(vm) {
			if ownerSess := s.server.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
				bp := int32(math.Round(chance * 100))
				cr := CombatRatingCritTakenMelee
				if attackType == protocol.RangedAttack {
					cr = CombatRatingCritTakenRanged
				}
				ownerSess.applyResilienceToMeleeCritChance(true, cr, &bp)
				chance = float64(bp) / 100.0
			}
		}
		chance += float64(creatureAuraModifierSum(s.server, key, spellAuraModAttackerSpellAndWeaponCritChance))
	}
	// Skill-diff arm (Unit.cpp:2889-2895): crit suppression from the
	// victim-defense minus attacker-weapon skill gap, applied after the
	// resilience and spell-and-weapon arms. A player victim reads the
	// real defense skill (GetDefenseSkillValue, Unit.cpp:2638 — max in
	// PvP, and the attacker here is a player); a creature victim reads
	// 5/level.
	if s.player != nil {
		victimDefenseSkill := int32(target.Level) * 5
		if isPlayerVictim {
			if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
				victimDefenseSkill = int32(vicSess.defenseSkillValue(true))
			}
		}
		targetControlled := isPlayerVictim
		if !targetControlled {
			if vm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
				targetControlled = creatureIsPlayerControlled(vm)
			}
		}
		skillDiff := victimDefenseSkill - s.weaponSkillValue(ctx, attackType, targetControlled)
		if isPlayerVictim {
			chance += -float64(skillDiff) * 0.04
		} else {
			chance += -float64(skillDiff) * 0.12
			if skillDiff >= 15 {
				chance -= 3.0
			}
		}
	}
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// victimCritChanceForCaster mirrors the SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER
// (308) arm inside Unit::GetUnitCriticalChanceTaken (Unit.cpp:2862-2866): the
// sum of the VICTIM's 308-aura amounts whose CasterGUID is the attacker's
// GUID. The C++ method runs on the victim (this), so the lambda matches auras
// cast BY the attacker — not the attacker's own auras. This path has no
// IsAffectedOnSpell gate (the magic leg's post-switch arm at
// Unit.cpp:7390-7397 does, and stays unbridged).
func (s *session) victimCritChanceForCaster(attackerGUID uint64) float64 {
	if s == nil || s.server == nil || s.server.Data == nil || attackerGUID == 0 {
		return 0
	}
	var total float64
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 || aura.CasterGUID != attackerGUID {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritChanceForCaster {
				continue
			}
			total += float64(aura.Amounts[index])
		}
	}
	return total
}

// creatureVictimCritChanceForCaster mirrors the creature half of the
// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) arm in
// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2862-2866): the sum of the victim
// creature's 308-aura amounts whose CasterGUID is the attacker's GUID, with
// the same victim-side semantics as victimCritChanceForCaster.
func creatureVictimCritChanceForCaster(srv *Server, key creatureAuraKey, attackerGUID uint64) float64 {
	if srv == nil || srv.Data == nil || key.GUID == 0 || attackerGUID == 0 {
		return 0
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	var total float64
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 || aura.CasterGUID != attackerGUID {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritChanceForCaster {
				continue
			}
			total += float64(aura.Amounts[index])
		}
	}
	return total
}

// victimCritChanceForCasterGated mirrors the post-switch 308 arm of
// Unit::SpellCritChanceTaken (Unit.cpp:7390-7397): the victim's
// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER auras whose CasterGUID is the
// caster's GUID and whose aura spell affects the crit spell
// (AuraEffect::IsAffectedOnSpell, SpellAuraEffects.cpp:848). Unlike the
// melee/ranged arm inside GetUnitCriticalChanceTaken (bridged by
// victimCritChanceForCaster), this arm carries the IsAffectedOnSpell gate
// and fires for the MAGIC arm only — the melee/ranged arms already folded
// it inside GetUnitCriticalChanceTaken (Unit.cpp:7391-7392).
func (s *session) victimCritChanceForCasterGated(casterGUID uint64, spell wotlk.Spell) float64 {
	if s == nil || s.server == nil || s.server.Data == nil || casterGUID == 0 {
		return 0
	}
	var total float64
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 || aura.CasterGUID != casterGUID {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritChanceForCaster {
				continue
			}
			if !spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
				continue
			}
			total += float64(aura.Amounts[index])
		}
	}
	return total
}

// creatureVictimCritChanceForCasterGated mirrors the creature half of the
// post-switch 308 arm (Unit.cpp:7390-7397): the victim creature's
// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER auras whose CasterGUID is the
// caster's GUID and whose aura spell affects the crit spell
// (AuraEffect::IsAffectedOnSpell), with the same semantics as
// victimCritChanceForCasterGated.
func creatureVictimCritChanceForCasterGated(srv *Server, key creatureAuraKey, casterGUID uint64, spell wotlk.Spell) float64 {
	if srv == nil || srv.Data == nil || key.GUID == 0 || casterGUID == 0 {
		return 0
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	var total float64
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 || aura.CasterGUID != casterGUID {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraModCritChanceForCaster {
				continue
			}
			if !spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
				continue
			}
			total += float64(aura.Amounts[index])
		}
	}
	return total
}

// dummyAuraAmountByIconEffIndex mirrors Unit::GetDummyAuraEffect(family,
// icon, effIndex) (Unit.cpp:4540-4543 -> 4510-4522): the first live DUMMY
// aura on the caster whose spell matches family+icon (with no family flags
// set) at exactly the given effect index.
func (s *session) dummyAuraAmountByIconEffIndex(family, iconID uint32, effIndex int) (int32, bool) {
	if s.server == nil || s.server.Data == nil || effIndex < 0 {
		return 0, false
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != family || auraSpell.SpellIconID != iconID {
			continue
		}
		if auraSpell.SpellFamilyFlags[0] != 0 || auraSpell.SpellFamilyFlags[1] != 0 || auraSpell.SpellFamilyFlags[2] != 0 {
			continue
		}
		if effIndex >= len(aura.Amounts) || effIndex >= len(auraSpell.Effects) || aura.EffectMask&(1<<uint(effIndex)) == 0 {
			continue
		}
		eff := auraSpell.Effects[effIndex]
		if !spellEffectIsAuraEffect(eff) || eff.Aura != spellAuraDummy {
			continue
		}
		amount := aura.Amounts[effIndex]
		if amount == 0 {
			amount = eff.BasePoints
		}
		return amount, true
	}
	return 0, false
}

// directSpellTakenCritBonus mirrors the MAGIC arm of Unit::SpellCritChanceTaken
// (Unit.cpp:7228-7240, 7242-7397) for direct (non-periodic) spells cast by the
// session: the victim's SPELL_AURA_MOD_ATTACKER_SPELL_CRIT_CHANCE (179,
// school-masked) and SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE
// (197, unfiltered) — non-positive spells only, like C++ (Unit.cpp:7228) — the
// scripted taken arms (Shatter, Glyph of Shadowburn, Renewed Hope, Glyph of
// Fire Blast, Improved Faerie Fire, Starfire/Insect Swarm, Exorcism, Lava
// Burst — Unit.cpp:7242-7341, which sit outside the !IsPositive block and
// fire for positive spells too), the creature-victim level suppression
// (Unit.cpp:7332-7336), and the SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308)
// fold with the caster-GUID + IsAffectedOnSpell gate (Unit.cpp:7390-7397).
// The MELEE/RANGED DmgClass arms live in directWeaponCritChanceTaken instead
// (C++ takes the GetUnitCriticalChanceTaken leg there, never the magic arms).
// C++ applies 179 before resilience and 197 after; both are flat additions
// and Go's resilience leg already ran inside calculateSpellCritChance, so the
// post-resilience fold here is arithmetically identical. A forced crit
// (Exorcism, Lava Burst — C++ returns 100.0f) returns 1.0, which always wins
// the roll in rollDirectSpellCrit.
func (s *session) directSpellTakenCritBonus(ctx context.Context, target combatTarget, isPlayerVictim bool, schoolMask uint8, spell wotlk.Spell) float64 {
	if s == nil || s.server == nil {
		return 0
	}
	positive := spellIsPositive(spell)
	bonus := float64(0)
	if isPlayerVictim {
		vicSess := s.server.findSessionByGUID(target.GUID)
		if vicSess == nil {
			return 0
		}
		if !positive {
			bonus += float64(vicSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellCritChance, int32(schoolMask)))
			bonus += float64(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance))
		}
		stateMask := vicSess.unitAuraStateMask()
		scriptBonus, forceCrit := s.scriptedTakenCritBonusCore(ctx, target.GUID, spell, true, scriptedTakenCritVictim{
			frozen:        stateMask&(1<<(auraStateFrozen-1)) != 0,
			hasFlameShock: s.victimHasFlameShockByCaster(ctx, target.GUID, s.playerGUID),
			aura197Total:  int32(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)),
			healthless35:  stateMask&(1<<(auraStateHealthless35Pct-1)) != 0,
			faerieFire:    stateMask&(1<<(auraStateFaerieFire-1)) != 0,
		})
		if forceCrit {
			return 1.0
		}
		bonus += scriptBonus
		bonus += vicSess.victimCritChanceForCasterGated(s.playerGUID, spell)
	} else {
		key := creatureAuraKeyForTarget(target)
		victim197 := creatureAuraModifierSum(s.server, key, spellAuraModAttackerSpellAndWeaponCritChance)
		if !positive {
			for _, amt := range creatureAuraModifiersByMiscMask(s.server, key, spellAuraModAttackerSpellCritChance, uint32(schoolMask)) {
				bonus += float64(amt)
			}
			bonus += float64(victim197)
		}
		stateMask := s.creatureAuraStateMask(key, target)
		scriptBonus, forceCrit := s.scriptedTakenCritBonusCore(ctx, target.GUID, spell, true, scriptedTakenCritVictim{
			frozen:        stateMask&(1<<(auraStateFrozen-1)) != 0,
			hasFlameShock: s.victimHasFlameShockByCaster(ctx, target.GUID, s.playerGUID),
			aura197Total:  int32(victim197),
			healthless35:  stateMask&(1<<(auraStateHealthless35Pct-1)) != 0,
			faerieFire:    stateMask&(1<<(auraStateFaerieFire-1)) != 0,
		})
		if forceCrit {
			return 1.0
		}
		bonus += scriptBonus
		// Unit::SpellCritChanceTaken (Unit.cpp:7332-7336): a creature victim
		// suppresses crit by 0.7% per level above the caster; a negative
		// levelDiff boosts it, like C++.
		if s.player != nil {
			bonus -= float64(int32(target.Level)-int32(s.player.Level)) * 0.7
		}
		bonus += creatureVictimCritChanceForCasterGated(s.server, key, s.playerGUID, spell)
	}
	return bonus / 100.0
}

// creatureSpellCritChanceDone mirrors the creature arms of
// Unit::SpellCritChanceDone (Unit.cpp:7167-7212). Wild mobs can't crit with
// spells (Unit.cpp:7169-7172 — the TYPEID_UNIT && !GetSpellModOwner() &&
// !IsNPCBotOrPet() early return); callers pass canCrit only for
// player-influenced casters (pets, charmed motions — the Go OwnerGUID != 0
// convention). Direct (non-periodic) spells without
// SPELL_ATTR0_CU_CAN_CRIT never crit. SPELL_DAMAGE_CLASS_MAGIC with the
// physical school never crits; the done leg is m_baseSpellCritChance
// (Unit.cpp:371 base 5, with SPELL_AURA_MOD_SPELL_CRIT_CHANCE (57) and
// SPELL_AURA_MOD_CRIT_PCT (290) folded into it at aura apply,
// SpellAuraEffects.cpp:3852/3879 — summed live here) plus
// SPELL_AURA_MOD_SPELL_CRIT_CHANCE_SCHOOL (71) by school misc mask.
// MELEE/RANGED-DmgClass spells ride the
// GetUnitCriticalChanceDone creature arm (Unit.cpp:2836-2844): 5% unless
// CREATURE_FLAG_EXTRA_NO_CRIT, plus 52/290, plus the 71 school-masked sum.
// SPELL_DAMAGE_CLASS_NONE never crits. Returns a fraction, never negative.
func (s *Server) creatureSpellCritChanceDone(key creatureAuraKey, noCritExtra bool, schoolMask uint8, spell wotlk.Spell, spellKnown bool) float64 {
	if s == nil || !spellKnown || spell.Attributes&spellAttr0CuCanCrit == 0 {
		return 0
	}
	chance := float64(0)
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if schoolMask&spellSchoolMaskNormal != 0 {
			return 0
		}
		chance = 5
		chance += float64(s.creatureAuraTypeSum(key, spellAuraModSpellCritChance))
		chance += float64(s.creatureAuraTypeSum(key, spellAuraModCritPct))
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, spellAuraModSpellCritChanceSchool, uint32(schoolMask)) {
			chance += float64(amt)
		}
	case spellDamageClassMelee, spellDamageClassRanged:
		if !noCritExtra {
			chance = 5
		}
		chance += float64(s.creatureAuraTypeSum(key, spellAuraModWeaponCritPercent))
		chance += float64(s.creatureAuraTypeSum(key, spellAuraModCritPct))
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, spellAuraModSpellCritChanceSchool, uint32(schoolMask)) {
			chance += float64(amt)
		}
	default:
		return 0
	}
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// tickCritChance mirrors the chance arm of AuraEffect::GetCritChanceFor
// (SpellAuraEffects.cpp:843-846) as used by the periodic tick handlers
// (HandlePeriodicDamageAurasTick, HandlePeriodicHealAurasTick): the caster's
// spell-crit chance done (baked into the aura's crit chance in C++ via
// Aura::CalcPeriodicCritChance, SpellAuras.cpp:494-502 — gated here by
// canPeriodicTickCrit) plus the victim's SPELL_AURA_MOD_ATTACKER_SPELL_CRIT_CHANCE
// taken modifier, minus resilience crit-chance reduction (folded into
// calculateSpellCritChance).
// takenCritBonusPct carries the victim-side modifier in percent points (0 for
// positive spells, where C++ skips the taken arm). The scripted taken arms
// (Shatter, Glyph of Shadowburn, Renewed Hope, Glyph of Fire Blast,
// Improved Faerie Fire, Starfire/Insect Swarm, Exorcism, Lava Burst) ride in
// takenCritBonusPct via tickScriptedTakenCritBonus at the tick call sites;
// the remaining arms (Shiv poisons, Flash of Light/Sacred Shield, Rend and
// Tear, Victory Rush) and SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) have
// no Go model and stay unbridged.
func (s *session) tickCritChance(targetGUID uint64, schoolMask uint8, spell wotlk.Spell, takenCritBonusPct float64) float64 {
	chance := 0.0
	// Aura::CalcPeriodicCritChance (SpellAuras.cpp:494-502): the done side
	// is zero unless the aura may periodic-crit. The victim-side taken arms
	// still apply on top — C++ bakes a zero done chance and the scripted
	// taken arms (Lava Burst, Shatter, ...) can still force the crit.
	if s != nil && s.canPeriodicTickCrit(spell) {
		chance = s.calculateSpellCritChance(targetGUID, schoolMask, spell, true)
	}
	chance += takenCritBonusPct / 100.0
	if chance < 0 {
		chance = 0
	}
	return chance
}

// periodicCritChanceForAura mirrors Aura::SaveCasterInfo (SpellAuras.cpp:504-510):
// the aura stores Aura::CalcPeriodicCritChance (SpellAuras.cpp:494-502) at
// apply, and the tick rolls the stored chance via AuraEffect::GetCritChanceFor
// (SpellAuraEffects.cpp:843-846) even when the caster is gone
// (SpellAuraEffects.cpp:5173, 5388). Stored as a percent, like C++
// _casterInfo.CritChance; the live cast path previously left it zero, so a
// departed caster's ticks never critted.
func (s *session) periodicCritChanceForAura(spell wotlk.Spell, targetGUID uint64, schoolMask uint8) float32 {
	if s == nil || !s.canPeriodicTickCrit(spell) {
		return 0
	}
	return float32(s.calculateSpellCritChance(targetGUID, schoolMask, spell, true) * 100)
}

// nullCasterTickCritChance mirrors the Unit::SpellCritChanceTaken
// (Unit.cpp:7216-7345) null-caster arm behind AuraEffect::GetCritChanceFor
// (SpellAuraEffects.cpp:843-846): the aura's stored crit chance
// (Aura::CalcPeriodicCritChance, SpellAuras.cpp:494-502 — populated at apply
// by periodicCritChanceForAura) plus the victim-side 179/197 terms, which
// C++ applies only to non-positive spells (Unit.cpp:7228). Every
// caster-gated leg — the scripted taken arms, resilience, level suppression
// and MOD_CRIT_CHANCE_FOR_CASTER (Unit.cpp:7241, 7390) — is skipped, so a
// periodic tick still rolls (and can crit) when its caster is gone.
func nullCasterTickCritChance(storedCritPct float32, spell wotlk.Spell, spellKnown bool, victimMod179, victimMod197 float64) float64 {
	chance := float64(storedCritPct) / 100.0
	if spellKnown && !spellIsPositive(spell) {
		chance += (victimMod179 + victimMod197) / 100.0
	}
	if chance < 0 {
		chance = 0
	}
	return chance
}

// canPeriodicTickCrit mirrors Aura::CanPeriodicTickCrit (SpellAuras.cpp:475-491):
// a periodic aura's ticks crit only when the spell allows it.
// SPELL_ATTR2_CANT_CRIT blocks outright; SPELL_ATTR4_INHERIT_CRIT_FROM_AURA
// passes through; a SPELL_AURA_ABILITY_PERIODIC_CRIT (286) aura on the caster
// affecting the spell opens it; Rupture (rogue, icon 500) is hardcoded.
// C++ evaluates this once at aura apply (Aura::SaveCasterInfo); Go evaluates
// per tick, matching while the caster's auras are unchanged.
func (s *session) canPeriodicTickCrit(spell wotlk.Spell) bool {
	if spell.AttributesEx1&spellAttr2CantCrit != 0 {
		return false
	}
	if spell.AttributesEx4&spellAttr4InheritCritFromAura != 0 {
		return true
	}
	if s != nil && s.server != nil && s.server.Data != nil {
		for _, aura := range s.loadedAuras() {
			if aura == nil || aura.Stopped {
				continue
			}
			auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for index, effect := range auraSpell.Effects {
				if effect.Aura != spellAuraAbilityPeriodicCrit || aura.EffectMask&(1<<uint(index)) == 0 {
					continue
				}
				if spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
					return true
				}
			}
		}
	}
	if spell.SpellIconID == 500 && spell.SpellFamilyName == spellFamilyRogue {
		return true
	}
	return false
}

// scriptedTakenCritVictim carries the victim-side inputs for the scripted
// taken-crit arms shared by the direct-spell and periodic-tick paths.
type scriptedTakenCritVictim struct {
	frozen, hasFlameShock, healthless35, faerieFire bool
	aura197Total                                    int32
}

// tickScriptedTakenCritBonus is the periodic-tick entry point of the shared
// scripted taken-crit core (scriptedTakenCritBonusCore); the direct-spell
// path calls the core from directSpellTakenCritBonus with victim state
// derived from the hit target.
func (s *session) tickScriptedTakenCritBonus(ctx context.Context, targetGUID uint64, spell wotlk.Spell, tickKnown bool, victimFrozen, victimHasFlameShock bool, victimAura197Total int32, victimHealthless35, victimFaerieFire bool) (float64, bool) {
	return s.scriptedTakenCritBonusCore(ctx, targetGUID, spell, tickKnown, scriptedTakenCritVictim{
		frozen:        victimFrozen,
		hasFlameShock: victimHasFlameShock,
		aura197Total:  victimAura197Total,
		healthless35:  victimHealthless35,
		faerieFire:    victimFaerieFire,
	})
}

// scriptedTakenCritBonusCore mirrors the scripted taken-side arms of
// Unit::SpellCritChanceTaken (Unit.cpp:7242-7341): Shatter, Glyph of
// Shadowburn, Renewed Hope, Glyph of Fire Blast, Improved Faerie Fire,
// Starfire/Insect Swarm, Flash of Light/Sacred Shield, Exorcism, Lava Burst.
// Unlike the 179/197 taken terms, these sit outside the !IsPositive block
// (Unit.cpp:7242) and fire for positive spells too — which is exactly how
// the Flash of Light arm reaches its positive-only spell. Returns the bonus
// in percent points and whether the hit is a forced crit (Exorcism, Lava
// Burst — C++ returns 100.0f).
// The remaining arms stay unbridged as verified no-bridges. Shiv poisons
// (Unit.cpp:7308-7310): the arm sits inside the MAGIC-DmgClass case and
// requires the caster's current generic spell to be Shiv (5938) at
// evaluation time — but Shiv is DefenseType MELEE (wowdb spell 5938 lists
// "Damage Type: Melee"), so its own direct cast takes the
// GetUnitCriticalChanceTaken leg and never the MAGIC scripted section, and
// periodic poison ticks evaluate after the instant Shiv cast finished.
func (s *session) scriptedTakenCritBonusCore(ctx context.Context, targetGUID uint64, spell wotlk.Spell, spellKnown bool, vs scriptedTakenCritVictim) (float64, bool) {
	bonus := 0.0
	if s == nil || s.server == nil || s.server.Data == nil || !spellKnown {
		return bonus, false
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraOverrideClassScripts {
				continue
			}
			switch effect.MiscValue {
			case 849, 910, 911: // Shatter
				// AuraEffect::IsAffectedOnSpell gate (Unit.cpp:7242-7244)
				// plus the frozen-state check (Unit.cpp:7262-7264).
				if !vs.frozen || !spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
					continue
				}
				switch effect.MiscValue {
				case 911:
					bonus += 50
				case 910:
					bonus += 34
				default:
					bonus += 17
				}
			case 7917: // Glyph of Shadowburn
				// IsAffectedOnSpell gate (Unit.cpp:7242-7244) plus the
				// healthless-35% state check (Unit.cpp:7267-7268).
				if vs.healthless35 && spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
					bonus += float64(aura.Amounts[index])
				}
			case 7997, 7998: // Renewed Hope
				// Unit.cpp:7267-7269: HasAura(6788) runs on the victim
				// (this), not the caster — Weakened Soul on the target.
				if spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) && s.targetHasAura(ctx, targetGUID, 6788) {
					bonus += float64(aura.Amounts[index])
				}
			}
		}
	}
	// Custom crit by class (Unit.cpp:7279-7313).
	switch spell.SpellFamilyName {
	case spellFamilyMage:
		// Glyph of Fire Blast (Unit.cpp:7283-7288): the tick spell is Fire
		// Blast (SpellFamilyFlags[0] == 0x2 exactly, SpellIconID 12) and the
		// victim is stunned or knocked out.
		if spell.SpellFamilyFlags[0] == 0x2 && spell.SpellIconID == 12 &&
			s.targetHasAuraWithMechanic(ctx, targetGUID, (1<<mechanicStun)|(1<<mechanicKnockout)) {
			if amt, ok := s.auraEffectAmount(56369, 0); ok {
				bonus += float64(amt)
			}
		}
	case spellFamilyDruid:
		// Improved Faerie Fire (Unit.cpp:7293-7296): cumulative with the
		// Starfire arm below — C++ does not break between them.
		if vs.faerieFire {
			if amt, ok := s.dummyAuraAmountByIcon(spellFamilyDruid, 109); ok {
				bonus += float64(amt)
			}
		}
		// Starfire / Improved Insect Swarm (Unit.cpp:7300-7306).
		if spell.SpellFamilyFlags[0]&0x4 != 0 && spell.SpellIconID == 1485 {
			if amt, ok := s.dummyAuraAmountByIcon(spellFamilyDruid, 1771); ok &&
				s.targetHasFamilyAuraEffect(ctx, targetGUID, spellAuraPeriodicDamage, spellFamilyDruid, 0x2) {
				bonus += float64(amt)
			}
		}
	case spellFamilyPaladin:
		// Flash of Light (Unit.cpp:7314-7320): +crit when the victim
		// carries Sacred Shield (58597) effect 1 cast by the victim
		// themself (GetAuraEffect(58597, 1, GetGUID())).
		if spell.SpellFamilyFlags[0]&0x40000000 != 0 {
			if amt, ok := s.targetAuraEffectAmountByCaster(ctx, targetGUID, 58597, 1, targetGUID); ok {
				bonus += float64(amt)
			}
		} else if spell.Category == 19 {
			// Exorcism (Unit.cpp:7321-7327): guaranteed crit against demons
			// and undead. The creature-type mask resolves lazily — only a
			// Category-19 tick spell can reach it.
			if mask, _ := s.targetCreatureTypeMask(ctx, targetGUID); mask&creatureTypeMaskDemonOrUndead != 0 {
				return bonus, true
			}
		}
	}
	// Lava Burst (Unit.cpp:7316-7324): guaranteed crit when the victim
	// carries the caster's Flame Shock and the victim's
	// MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE total exceeds -100.
	if spell.SpellFamilyName == spellFamilyShaman && spell.SpellFamilyFlags[1]&0x1000 != 0 &&
		vs.hasFlameShock && vs.aura197Total > -100 {
		return bonus, true
	}
	return bonus, false
}

// Crit-bonus aura types (SpellAuraDefines.h:50,243,249,283,284).
const (
	spellAuraModCriticalHealingAmount uint32 = 50  // SPELL_AURA_MOD_CRITICAL_HEALING_AMOUNT
	spellAuraModCritDamageBonus       uint32 = 163 // SPELL_AURA_MOD_CRIT_DAMAGE_BONUS
	spellAuraModCritPercentVersus     uint32 = 169 // SPELL_AURA_MOD_CRIT_PERCENT_VERSUS
	spellAuraModAttackerMeleeCritDmg  uint32 = 203 // SPELL_AURA_MOD_ATTACKER_MELEE_CRIT_DAMAGE (victim auras)
	spellAuraModAttackerRangedCritDmg uint32 = 204 // SPELL_AURA_MOD_ATTACKER_RANGED_CRIT_DAMAGE (victim auras)
)

// critDamageTalentRanks lists every rank of the passive crit-damage talents.
// The bonus amounts come from the DBC (Go holds no passive aura instances),
// misc-matched against the crit spell's school like any other 163 aura.
var critDamageTalentRanks = map[uint32]bool{
	17873: true, 17875: true, 17876: true, 17877: true, 17959: true, // Ruin ranks 1-5
	15047: true, 15062: true, 15061: true, 15059: true, 15058: true, // Ice Shards ranks 1-5
	16089: true,              // Elemental Fury
	35578: true, 35581: true, // Spell Power ranks 1-2
}

// critDamageMetaGemSpells are the +3% critical damage meta-gem bonus spells
// (Chaotic Skyflare Diamond / Relentless Earthsiege Diamond and kin).
var critDamageMetaGemSpells = map[uint32]bool{26297: true, 44795: true, 55341: true, 28557: true}

// critDamageAuraMultiplier mirrors the GetTotalAuraMultiplierByMiscMask
// (SPELL_AURA_MOD_CRIT_DAMAGE_BONUS, schoolMask) leg of
// Unit::SpellCriticalDamageBonus (Unit.cpp:7428): the product of
// (1 + amount/100) over the caster's 163 auras whose misc mask intersects the
// spell school — gated by the Same Effect Stack Rule (Unit.cpp:4872) like
// every other Total fold — with the passive crit-damage talents folded in
// from DBC amounts and each active +3% meta gem folded in multiplicatively.
func (s *session) critDamageAuraMultiplier(schoolMask uint32) float64 {
	mult := 1.0
	if s == nil || s.player == nil {
		return mult
	}
	s.castMu.Lock()
	gemCount := 0
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		if critDamageMetaGemSpells[aura.SpellID] {
			gemCount++
		}
	}
	s.castMu.Unlock()
	cands := s.auraModifierCandidatesFiltered(spellAuraModCritDamageBonus, func(miscValue int32) bool {
		return schoolMask != 0 && uint32(miscValue)&schoolMask != 0
	})
	// Meta-gem auras ride the fixed +3% leg, never the 163 fold.
	kept := cands[:0]
	for _, c := range cands {
		if !critDamageMetaGemSpells[c.spellID] {
			kept = append(kept, c)
		}
	}
	for _, amount := range s.gatedAuraModifierAmounts(spellAuraModCritDamageBonus, kept) {
		mult *= 1.0 + float64(amount)/100.0
	}
	for i := 0; i < gemCount; i++ {
		mult *= 1.03
	}
	mult *= s.critDamageTalentMultiplier(schoolMask)
	return mult
}

// critDamageTalentMultiplier folds the passive crit-damage talents into the
// 163 product: each learned rank contributes (1 + DBC amount/100) when its
// misc mask intersects the spell school, mirroring what C++ reads had the
// passive aura been applied (Unit.cpp:7428).
func (s *session) critDamageTalentMultiplier(schoolMask uint32) float64 {
	mult := 1.0
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return mult
	}
	for _, learned := range s.player.Spells {
		if !learned.Active || learned.Disabled || !critDamageTalentRanks[learned.ID] {
			continue
		}
		spell, found, err := s.server.Data.Spell(learned.ID)
		if err != nil || !found {
			continue
		}
		for i := range spell.Effects {
			eff := &spell.Effects[i]
			if eff.Aura != spellAuraModCritDamageBonus {
				continue
			}
			if schoolMask != 0 && uint32(eff.MiscValue)&schoolMask != 0 {
				mult *= 1.0 + float64(eff.CalcValue())/100.0
			}
		}
	}
	return mult
}

type versusAuraAmount struct {
	misc   int32
	amount int32
}

// casterVersusAuras collects the caster's live 169
// (MOD_CRIT_PERCENT_VERSUS) auras; the victim-mask match happens in the
// callers so the mask is only resolved when such an aura exists.
func (s *session) casterVersusAuras() []versusAuraAmount {
	if s == nil || s.player == nil {
		return nil
	}
	var auras []versusAuraAmount
	s.castMu.Lock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraModCritPercentVersus {
			continue
		}
		auras = append(auras, versusAuraAmount{misc: aura.MiscValue, amount: int32(aura.Amount)})
	}
	s.castMu.Unlock()
	return auras
}

// spellCriticalDamageBonus mirrors Unit::SpellCriticalDamageBonus
// (Unit.cpp:7410-7449): base 50% bonus on the default DmgClass (melee/ranged
// DmgClass spells take the 100% weapon arm in spellWeaponCritDamageBonus —
// callers route DefenseType 2/3 away from this function), the 163 aura product by school misc mask, the
// additive 169 versus arm by victim creature-type mask, then
// SPELLMOD_CRIT_DAMAGE_BONUS on the bonus when it is non-negative but below
// the base damage (Unit.cpp:7438-7442; the C++ uint32 cast means a negative
// bonus skips the mod).
func (s *session) spellCriticalDamageBonus(ctx context.Context, spell wotlk.Spell, damage uint32, targetGUID uint64) uint32 {
	if s == nil || s.player == nil {
		return damage + damage/2
	}
	critBonus := int64(damage) + int64(damage)/2
	auraMult := s.critDamageAuraMultiplier(spell.SchoolMask)
	critMod := (auraMult - 1.0) * 100.0
	if versus := s.casterVersusAuras(); len(versus) > 0 {
		mask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
		for _, a := range versus {
			if mask != 0 && uint32(a.misc)&mask != 0 {
				critMod += float64(a.amount)
			}
		}
	}
	if critBonus != 0 {
		// AddPct(int32 base, float pct): base += int32(float32(base) * pct / 100).
		critBonus += int64(float32(critBonus) * float32(critMod) / 100.0)
	}
	bonus := critBonus - int64(damage)
	if bonus >= 0 && bonus < int64(damage) {
		bonus = int64(s.applySpellMod(spell, spellModCritDamageBonus, int32(bonus)))
	}
	if total := int64(damage) + bonus; total > 0 {
		return uint32(total)
	}
	return 0
}

// spellWeaponCritDamageBonus mirrors the melee/ranged arm of
// Unit::CalculateSpellDamageTaken (Unit.cpp:1023-1040): for
// SPELL_DAMAGE_CLASS_MELEE/RANGED spells the crit bonus is the full damage
// again (100%), unlike the magic leg's SpellCriticalDamageBonus half. The
// SPELLMOD_CRIT_DAMAGE_BONUS lands on the bonus (no uint32-cast gate here —
// that gate belongs to SpellCriticalDamageBonus only), then the victim's 203
// (melee) / 204 (ranged) auras, the caster's 163 multiplier by school mask,
// and the caster's 169 sum by victim creature-type mask fold in as one
// percent add over the total (AddPct). Callers must have already gated on
// DefenseType 2/3 and no SPELL_ATTR4_FIXED_DAMAGE.
func (s *session) spellWeaponCritDamageBonus(ctx context.Context, spell wotlk.Spell, damage uint32, target combatTarget, isPlayerVictim bool) uint32 {
	if s == nil || s.player == nil {
		return damage + damage
	}
	critBonus := int64(s.applySpellMod(spell, spellModCritDamageBonus, int32(damage)))
	total := int64(damage) + critBonus
	var critPctDamageMod float64
	auraType := spellAuraModAttackerMeleeCritDmg
	if spellWeaponAttackType(spell) == protocol.RangedAttack {
		auraType = spellAuraModAttackerRangedCritDmg
	}
	if isPlayerVictim {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			for _, amount := range vicSess.auraTypeModifiersFiltered(auraType, func(int32) bool { return true }) {
				critPctDamageMod += float64(amount)
			}
		}
	} else {
		critPctDamageMod += float64(creatureAuraModifierSum(s.server, creatureAuraKeyForTarget(target), auraType))
	}
	critPctDamageMod += (s.critDamageAuraMultiplier(spell.SchoolMask) - 1.0) * 100.0
	if versus := s.casterVersusAuras(); len(versus) > 0 {
		mask, _ := s.targetCreatureTypeMask(ctx, target.GUID)
		for _, a := range versus {
			if mask != 0 && uint32(a.misc)&mask != 0 {
				critPctDamageMod += float64(a.amount)
			}
		}
	}
	if critPctDamageMod != 0 {
		// AddPct(int32 base, float pct): base += int32(float32(base) * pct / 100).
		total += int64(float32(total) * float32(critPctDamageMod) / 100.0)
	}
	if total < 0 {
		return 0
	}
	return uint32(total)
}

// criticalHealingAmountMultiplier mirrors the GetTotalAuraMultiplier
// (SPELL_AURA_MOD_CRITICAL_HEALING_AMOUNT) tail of
// Unit::SpellCriticalHealingBonus (Unit.cpp:7477): every 50 aura multiplies,
// with no misc-mask gate.
func (s *session) criticalHealingAmountMultiplier() float64 {
	mult := 1.0
	if s == nil || s.player == nil {
		return mult
	}
	s.castMu.Lock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraModCriticalHealingAmount {
			continue
		}
		mult *= 1.0 + float64(int32(aura.Amount))/100.0
	}
	s.castMu.Unlock()
	return mult
}

// spellCriticalHealingBonus mirrors Unit::SpellCriticalHealingBonus
// (Unit.cpp:7453-7479): melee/ranged-DmgClass heals take a 100% bonus,
// everything else 50% (damage/2). The 169 (MOD_CRIT_PERCENT_VERSUS) arm
// runs only when the C++ caller passes a victim: the direct-heal hit arm
// (Spell.cpp:2507) passes nullptr so versus is skipped there (applyVersus
// false), while the periodic tick (SpellAuraEffects.cpp:5391) passes the
// target. The 163/talent/meta damage arms do NOT apply to heals.
func (s *session) spellCriticalHealingBonus(ctx context.Context, heal uint32, targetGUID uint64, dmgClass uint32, applyVersus bool) uint32 {
	critBonus := int64(heal) / 2
	if dmgClass == spellDamageClassMelee || dmgClass == spellDamageClassRanged {
		critBonus = int64(heal)
	}
	if s == nil || s.player == nil {
		if critBonus > 0 {
			return heal + uint32(critBonus)
		}
		return heal
	}
	if applyVersus {
		if versus := s.casterVersusAuras(); len(versus) > 0 && targetGUID != 0 {
			mask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
			versusMult := 1.0
			for _, a := range versus {
				if mask != 0 && uint32(a.misc)&mask != 0 {
					versusMult *= 1.0 + float64(a.amount)/100.0
				}
			}
			if versusMult != 1.0 {
				critBonus = int64(float64(critBonus) * versusMult)
			}
		}
	}
	damage := int64(heal)
	if critBonus > 0 {
		damage += critBonus
	}
	// int32(float(damage) * multiplier), truncation toward zero.
	damage = int64(float32(damage) * float32(s.criticalHealingAmountMultiplier()))
	if damage < 0 {
		return 0
	}
	return uint32(damage)
}
