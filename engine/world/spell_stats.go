package world

import (
	"context"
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
// Documented deltas: the mechanic/debuff-resist and deflect rolls (the
// callers run them), the SPELLMOD_RESIST_MISS_CHANCE arm on the periodic-tick path
// (persistentAreaTickMissed has no caster session) — on the player-cast
// paths it folds the level-diff base at the call sites via
// magicSpellHitResultFromBase (Object.cpp:2534-2536).
func (s *session) spellHitTableBonus(spell wotlk.Spell, targetSess *session, targetGUID uint64) float64 {
	bonusHit := s.getSpellHitPct()
	bonusHit += float64(s.playerAuraModifierByMiscMask(spellAuraModIncreasesSpellPctToHit, int32(spell.SchoolMask)))
	if targetSess != nil && targetSess.player != nil {
		bonusHit += float64(targetSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellHitChance, int32(spell.SchoolMask)))
		bonusHit -= spellRatingHitPct(float64(targetSess.player.CombatRatings[CombatRatingHitTakenSpell]), targetSess.player.Level)
		if isAreaEnemySpell(spell) {
			bonusHit -= float64(targetSess.playerAuraModifier(spellAuraModAoeAvoidance))
		}
	} else if s.server != nil && s.player != nil && targetGUID != 0 {
		// Creature victim: the 186/160 legs run for any victim type
		// (Object.cpp:2543-2549); only the rating leg is player-gated.
		key := creatureAuraKeyForPlayer(*s.player, targetGUID)
		for _, amount := range s.server.creatureAuraTypeAmountsByMiscMask(key, spellAuraModAttackerSpellHitChance, uint32(spell.SchoolMask)) {
			bonusHit += float64(amount)
		}
		if isAreaEnemySpell(spell) {
			bonusHit -= float64(s.server.creatureAuraTypeSum(key, spellAuraModAoeAvoidance))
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
// The ranged-attack-speed branch (m_modAttackSpeedPct[RANGED_ATTACK],
// Object.cpp:2470) folds rangedAttackSpeedPct.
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
		// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3904-3919,
		// the shared 65/216 handler): a SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK
		// (65) or SPELL_AURA_HASTE_SPELLS (216) effect with amount
		// >= 1000 flags the unit for instant casts, ahead of the haste
		// multiplier. Deliberate deviation: C++ re-evaluates on aura
		// remove scanning ONLY 65 effects (SpellAuraEffects.cpp:
		// 3910-3920), so removing a >=1000 effect while a >=1000 216
		// remains clears the flag there; Go reads the live aura set
		// (both types) on every cast, so no cached flag can go stale
		// and that removal quirk is not reproduced.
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
			if hastePct := s.getSpellHastePct(); hastePct != 0 && hastePct > -100 {
				castTime = int32(float64(castTime) / (1.0 + hastePct/100.0))
			}
		}
	case reqAmmo:
		// Ranged-attack-speed branch (Object.cpp:2469-2470):
		// castTime *= m_modAttackSpeedPct[RANGED_ATTACK].
		castTime = int32(float32(castTime) * float32(s.rangedAttackSpeedPct()))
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
// the player carries a SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK (65) or
// SPELL_AURA_HASTE_SPELLS (216) effect with amount >= 1000 — both types
// share AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3893-3936),
// whose >=1000 arm sets the instant-cast flag. Amounts below 1000 take the
// normal cast-speed percent path and do not trigger the flag.
func (s *session) hasInstantCastAura() bool {
	for _, auraType := range []uint32{spellAuraCastingSpeedNotStack, spellAuraHasteSpells} {
		for _, amount := range s.auraTypeModifiers(auraType) {
			if amount >= 1000 {
				return true
			}
		}
	}
	return false
}

// normalizeSpellSchoolMask mirrors the SpellMgr load fixup
// (SpellMgr.cpp:2831-2833): a hybrid school mask (NORMAL plus any magic
// school) has the NORMAL bit stripped at load, so every downstream C++
// consumer sees the magic-only mask. Go keeps the raw DBC mask on the
// spell row, so crit paths normalize before the NORMAL gate and before
// the school-masked 71/179 aura legs.
func normalizeSpellSchoolMask(schoolMask uint8) uint8 {
	if schoolMask&spellSchoolMaskNormal != 0 && schoolMask&0x7E != 0 {
		return schoolMask &^ spellSchoolMaskNormal
	}
	return schoolMask
}

// firstSchoolInMask mirrors GetFirstSchoolInMask (SharedDefines.h:350):
// the lowest set school bit's index, SPELL_SCHOOL_NORMAL (0) for an empty
// mask.
func firstSchoolInMask(schoolMask uint8) int {
	for school := 0; school < 7; school++ {
		if schoolMask&(1<<uint(school)) != 0 {
			return school
		}
	}
	return 0
}

// levelForTargetCreature mirrors Creature::GetLevelForTarget
// (Creature.cpp:2849-2860): a world boss (type_flags BOSS_MOB, not a pet —
// Creature::isWorldBoss, Creature.cpp:2353) reads as the opponent's level
// + CONFIG_WORLD_BOSS_LEVEL_DIFF (WorldBossLevelDiff, World.cpp:1121,
// default 3) through the C++ uint16 store, then clamped to [1, 255] — a
// negative diff that wraps the uint16 reads 255, as in C++. Every other
// creature reads its own level (Unit.h:845 identity). A nil motion
// (unresolvable victim) falls back to the caller's victimLevel; a nil
// server reads the default diff.
func (s *Server) levelForTargetCreature(motion *creatureMotion, opponentLevel, victimLevel uint32) uint32 {
	if motion == nil || motion.TypeFlags&creatureTypeFlagBossMob == 0 || motionIsPet(motion) {
		return victimLevel
	}
	diff := int32(3)
	if s != nil {
		diff = s.Config.WorldBossLevelDiff
	}
	level := uint16(int32(uint8(opponentLevel)) + diff)
	if level < 1 {
		return 1
	}
	if level > 255 {
		return 255
	}
	return uint32(level)
}

// spellCanCritWithCustomAttr reports the SPELL_ATTR0_CU_CAN_CRIT state
// SpellMgr::LoadSpellInfoCustomAttributes leaves on a spell: the
// spell_custom_attr DB bits are ORed into AttributesCu first
// (SpellMgr.cpp:2646), the per-effect arm sets the bit for
// crit-capable effects (:2688), and the later pass clears it for
// SPELL_ATTR2_CANT_CRIT spells (:2917-2918) — so a DB preset of
// 0x80 makes a spell with no crit-capable effect crittable, but
// never overrides CANT_CRIT. Go's spell row carries only the
// computed per-effect/clear/inherit bit (initializeSpellCanCrit);
// the DB preset rides getSpellCustomAttr and is ORed in here, with
// the CANT_CRIT clear re-applied ahead of it. A nil server reads the
// default custom attrs (getSpellCustomAttr's nil arm).
func spellCanCritWithCustomAttr(srv *Server, spell wotlk.Spell) bool {
	if spell.AttributesEx1&spellAttr2CantCrit != 0 {
		return false
	}
	if spell.AttributesCu&spellAttr0CuCanCrit != 0 {
		return true
	}
	return srv.getSpellCustomAttr(spell.ID)&spellAttr0CuCanCrit != 0
}

// calculateSpellCritChance resolves the DONE-side probability [0.0, 1.0]
// of a spell critical strike: Unit::SpellCritChanceDone
// (Unit.cpp:7167-7214) for a player caster. The victim-side taken arms
// (179, resilience, 197, scripted, suppression, 308) live in
// directSpellTakenCritChance / creatureSpellCritChanceTaken and, for
// periodic ticks, at the tick sites — C++ stores this done value alone
// (Aura::CalcPeriodicCritChance, SpellAuras.cpp:494-502) and runs
// SpellCritChanceTaken per tick, so resilience and the [0,100] clamp do
// NOT belong here; only the Done max(chance, 0) applies
// (Unit.cpp:7213). isPeriodic lifts the SPELL_ATTR0_CU_CAN_CRIT gate
// (Unit.cpp:7176), like C++.
func (s *session) calculateSpellCritChance(schoolMask uint8, spell wotlk.Spell, isPeriodic bool) float64 {
	if s == nil || s.player == nil {
		return 0
	}
	if !isPeriodic && !spellCanCritWithCustomAttr(s.server, spell) {
		return 0
	}
	switch spell.DefenseType {
	case spellDamageClassMagic:
		mask := normalizeSpellSchoolMask(schoolMask)
		// Unit.cpp:7186-7189: a NORMAL-school magic spell's base is 0
		// (the SPELLMOD_CRITICAL_CHANCE tail below still applies);
		// any other school reads the stored PLAYER_SPELL_CRIT_PERCENTAGE1
		// + first-school field. The stored field already folds the
		// intellect contribution, the flat 57/290 terms, the 71 term for
		// that single school, and the CR_CRIT_SPELL rating bonus
		// (Player::UpdateSpellCritChance, StatSystem.cpp:819; Go twin
		// calculatePlayerStats, player_state.go:3243-3251) — recomputing
		// any of those legs live here would double-count them.
		critPct := 0.0
		if mask&spellSchoolMaskNormal == 0 {
			critPct = float64(s.player.SpellCrit[firstSchoolInMask(mask)])
		}
		// SPELLMOD_CRITICAL_CHANCE (Unit.cpp:7207-7211) folds into the
		// done chance, ahead of every taken arm.
		critPct = s.applySpellModFloat(spell, spellModCriticalChance, critPct)
		if critPct < 0 {
			critPct = 0
		}
		return critPct / 100.0
	case spellDamageClassMelee, spellDamageClassRanged:
		// Unit.cpp:7196-7201: weapon-crit done leg plus the 71 term.
		// Periodic melee/ranged spells (Rupture) store this leg too
		// (Aura::CalcPeriodicCritChance passes GetAttackType()).
		return s.directWeaponCritChanceDone(context.Background(), spell, schoolMask, spellWeaponAttackType(spell))
	default:
		// SPELL_DAMAGE_CLASS_NONE never crits (Unit.cpp:7204-7206).
		return 0
	}
}

// playerAuraModifierByMiscMask sums the active amounts of auras of the given
// type whose MiscValue overlaps miscMask.
// Mirrors TrinityCore Unit::GetTotalAuraModifierByMiscMask (Unit.cpp:4937):
// (effect MiscValue & miscMask) != 0, through the same-effect-gated fold —
// the raw sum read the grouped effects in full.
func (s *session) playerAuraModifierByMiscMask(auraType uint32, miscMask int32) float32 {
	if s == nil {
		return 0
	}
	var total float32
	for _, amount := range s.auraTypeModifiersByMiscMask(auraType, uint32(miscMask)) {
		total += float32(amount)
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
// (Unit.cpp:4957): the largest positive amount of the given aura type whose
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

// maxNegativeAuraModifierByMiscMask mirrors Unit::GetMaxNegativeAuraModifierByMiscMask
// (Unit.cpp:4967): the most-negative amount of the given aura type whose
// effect MiscValue overlaps miscMask, 0 when none.
func (s *session) maxNegativeAuraModifierByMiscMask(auraType uint32, miscMask int32) int32 {
	minValue := int32(0)
	for _, amount := range s.auraTypeModifiersFiltered(auraType, func(miscValue int32) bool {
		return miscValue&miscMask != 0
	}) {
		if amount < minValue {
			minValue = amount
		}
	}
	return minValue
}

// maxNegativeAuraModifierByMiscValue mirrors
// Unit::GetMaxNegativeAuraModifierByMiscValue (Unit.cpp:5007-5015): the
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

// maxPositiveAuraModifierByMiscValue mirrors Unit::GetMaxPositiveAuraModifierByMiscValue
// (Unit.cpp:4997): the largest positive amount of the given aura type whose
// effect MiscValue equals miscValue, 0 when none.
func (s *session) maxPositiveAuraModifierByMiscValue(auraType uint32, miscValue int32) int32 {
	maxValue := int32(0)
	for _, amount := range s.auraTypeModifiersFiltered(auraType, func(mv int32) bool {
		return mv == miscValue
	}) {
		if amount > maxValue {
			maxValue = amount
		}
	}
	return maxValue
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

// auraMultiplierByMiscValue mirrors Unit::GetTotalAuraMultiplierByMiscValue
// (Unit.cpp:4987): the product of (1 + amount/100) over the same-effect-gated
// amounts of the given aura type whose effect MiscValue equals miscValue.
func (s *session) auraMultiplierByMiscValue(auraType uint32, miscValue int32) float32 {
	multiplier := float32(1)
	for _, amount := range s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesFiltered(auraType, func(mv int32) bool {
		return mv == miscValue
	})) {
		multiplier *= 1 + float32(amount)/100
	}
	return multiplier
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
	if s == nil || !spellCanCritWithCustomAttr(s.server, spell) {
		return 0
	}
	switch spell.DefenseType {
	case spellDamageClassMelee, spellDamageClassRanged:
		// Spell::DoEffectOnLaunchTarget (Spell.cpp:7782-7788): a
		// nonzero SPELLVALUE_CRIT_CHANCE seed replaces the weapon
		// done leg too (damage and heal alike — the crit roll is
		// shared), and SpellCritChanceTaken's MELEE/RANGED arm
		// (Rend and Tear / Victory Rush + GetUnitCriticalChanceTaken,
		// Unit.cpp:7353-7386) runs on the seed.
		if inheritCritBase != 0 {
			return s.directWeaponCritChanceTaken(ctx, target, isPlayerVictim, spell, spellWeaponAttackType(spell), inheritCritBase)
		}
		return s.directWeaponCritChance(ctx, target, isPlayerVictim, schoolMask, spell)
	case spellDamageClassMagic:
		// Spell::DoEffectOnLaunchTarget (Spell.cpp:7782-7788): the
		// SPELLVALUE_CRIT_CHANCE seed (stored percent/100 at :7890)
		// replaces the done leg, but the taken arms still run on top of
		// it — 179, then resilience, then 197, inside
		// directSpellTakenCritChance. A zero seed falls back to the done
		// leg exactly like C++'s if (!critChance).
		done := inheritCritBase
		if done == 0 {
			done = s.calculateSpellCritChance(schoolMask, spell, false)
		}
		return s.directSpellTakenCritChance(ctx, target, isPlayerVictim, schoolMask, spell, done*100)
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
	chance += float64(s.playerAuraModifierByMiscMask(spellAuraModSpellCritChanceSchool, int32(normalizeSpellSchoolMask(schoolMask))))
	chance = s.applySpellModFloat(spell, spellModCriticalChance, chance)
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// victimGUIDForCrit resolves the victim GUID for the scripted arms:
// player victims pass an empty victimKey, so their session carries it.
func victimGUIDForCrit(vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool) uint64 {
	if isPlayerVictim {
		if vicSess != nil {
			return vicSess.playerGUID
		}
		return 0
	}
	return victimKey.GUID
}

// creatureAuraSnapshot copies a creature's live aura list under auraMu,
// the snapshot convention the creatureVictimCritChanceForCaster scans use.
func (srv *Server) creatureAuraSnapshot(key creatureAuraKey) []*activeAura {
	if srv == nil || key.GUID == 0 {
		return nil
	}
	srv.auraMu.Lock()
	auras := srv.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	srv.auraMu.Unlock()
	return copies
}

// critVictimCreatureTypeMask resolves Unit::GetCreatureTypeMask
// (Unit.cpp:9153) for the Exorcism scripted arm without a caster session:
// player victims read the shapeshift/race mask, creature victims the
// template type row (entry from the motion, else the runtime GUID).
func (srv *Server) critVictimCreatureTypeMask(vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool, victimMotion *creatureMotion) uint32 {
	if isPlayerVictim {
		if vicSess == nil {
			return 0
		}
		return vicSess.playerCreatureTypeMask(vicSess.player)
	}
	entry := uint32(0)
	if victimMotion != nil {
		entry = victimMotion.Entry
	}
	if entry == 0 {
		entry = uint32(victimKey.GUID>>24) & 0xFFFFFF
	}
	if entry == 0 || srv == nil || srv.WorldStore == nil || srv.WorldStore.DB == nil {
		return 0
	}
	var creatureType int64
	if err := srv.WorldStore.DB.QueryRowContext(context.Background(), "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType); err != nil {
		return 0
	}
	return creatureTypeMaskOf(uint32(uint8(creatureType)))
}

// creatureSpellCritChanceTaken mirrors the victim-side arms of
// Unit::SpellCritChanceTaken (Unit.cpp:7228-7408) for creature-cast direct
// spells, returning the full crit chance (done + taken), never negative.
// SPELL_DAMAGE_CLASS_MAGIC, non-positive only: the victim's 179 (school-
// masked) runs BEFORE the resilience reduction, which uses CR_CRIT_TAKEN_SPELL,
// and the victim's 197 folds in AFTER (Unit.cpp:7230-7239) — resilience is a
// flat subtractive reduction (Unit.cpp:12384), so the order is load-bearing.
// The scripted arms (Unit.cpp:7242-7341) run outside the !IsPositive block
// off the caster creature's own aura snapshot (scriptedTakenCritBonusCore),
// then creature-victim level suppression (GetLevelForTarget, so a world-
// boss victim reads casterLevel+3) and the gated 308 fold.
// SPELL_DAMAGE_CLASS_MELEE/RANGED take the Rend and Tear / Victory Rush
// caster arms (Unit.cpp:7353-7376) and then the
// Unit::GetUnitCriticalChanceTaken leg (Unit.cpp:2858-2901): victim flat
// 187/188 by attack type (SpellInfo::GetAttackType via
// spellWeaponAttackType), victim 308 filtered by the caster GUID,
// resilience with the melee/ranged taken rating, victim 197
// post-resilience (no positivity gate on this leg), then the weapon-skill
// vs defense-skill bonus. canResilience gates Unit::CanApplyResilience
// (Unit.cpp:12333); the reduction itself runs on player victims directly
// and on creature victims through the owner session
// (Unit.cpp:12342-12350 — wild creatures resolve to nil and skip it, and a
// non-player vehicle victim takes none at all). The taken arms run even
// when the done chance is zero (Spell::DoEffectOnLaunchTarget,
// Spell.cpp:7782-7790 runs the taken fold unconditionally) — there is no
// done-gate before them; the non-critting-spell early zero above keeps
// that unconditional fold from making CU_CAN_CRIT-less spells crittable.
func (srv *Server) creatureSpellCritChanceTaken(doneChance float64, vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool, casterGUID uint64, casterLevel, victimLevel uint32, schoolMask uint8, spell wotlk.Spell, canResilience bool) float64 {
	return srv.creatureSpellCritChanceTakenEx(doneChance, vicSess, victimKey, isPlayerVictim, casterGUID, casterLevel, victimLevel, schoolMask, spell, canResilience, false)
}

// creatureSpellCritChanceTakenEx is creatureSpellCritChanceTaken with the
// Unit::SpellCritChanceTaken isPeriodic flag (Unit.cpp:7216): periodic
// ticks lift the SPELL_ATTR0_CU_CAN_CRIT gate (Unit.cpp:7220-7222), the
// done chance is the aura's stored apply-time chance
// (AuraEffect::GetCritChanceFor, SpellAuraEffects.cpp:843-846), and the
// taken arms below run per tick exactly as on the direct path.
func (srv *Server) creatureSpellCritChanceTakenEx(doneChance float64, vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool, casterGUID uint64, casterLevel, victimLevel uint32, schoolMask uint8, spell wotlk.Spell, canResilience, isPeriodic bool) float64 {
	if srv == nil {
		return doneChance
	}
	// Unit::SpellCritChanceTaken (Unit.cpp:7220-7222): direct
	// (non-periodic) spells without SPELL_ATTR0_CU_CAN_CRIT never crit —
	// the whole chance zeroes out before any taken arm runs. Periodic
	// ticks lift the gate.
	if !isPeriodic && !spellCanCritWithCustomAttr(srv, spell) {
		return 0
	}
	chance := doneChance * 100.0
	mask := normalizeSpellSchoolMask(schoolMask)
	// Victim/caster motions and aura snapshots: the caster shares the
	// victim's map/instance (player victims pass an empty victimKey, so
	// their session carries the map), which is how every call site
	// resolves the caster creature.
	var victimMotion, casterMotion *creatureMotion
	casterKey := creatureAuraKey{GUID: casterGUID}
	if isPlayerVictim {
		if vicSess != nil && vicSess.player != nil {
			casterKey.Map = vicSess.player.Map
			casterKey.InstanceID = vicSess.player.InstanceID
		}
	} else {
		casterKey.Map = victimKey.Map
		casterKey.InstanceID = victimKey.InstanceID
		victimMotion = srv.findCreatureMotion(victimKey.Map, victimKey.InstanceID, victimKey.GUID)
	}
	if casterGUID != 0 {
		casterMotion = srv.findCreatureMotion(casterKey.Map, casterKey.InstanceID, casterGUID)
	}
	// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim owned
	// by a player takes the owner's resilience — combat ratings live on
	// player sessions only, so the owner session carries the reduction.
	// Charm does not change the C++ owner field (UNIT_FIELD_SUMMONEDBY):
	// a charmed pet victim resolves to its pre-charm owner, and a
	// creature charmer resolves to nil — wild creatures skip it. A
	// non-player vehicle victim takes no resilience at all — the early
	// return fires before the owner lookup.
	resilSess := vicSess
	if !isPlayerVictim {
		resilSess = nil
		if victimMotion != nil && srv.creatureVictimTakesResilience(victimMotion) {
			resilSess = srv.ownerPlayerSessionOfMotion(victimMotion)
		}
	}
	applyChanceResilience := func(cr uint8) {
		if canResilience {
			chance -= resilSess.resilienceCritReductionPct(cr)
		}
	}
	takenFlat := func(auraType uint32) float64 {
		if isPlayerVictim && vicSess != nil {
			return float64(vicSess.playerAuraModifier(auraType))
		}
		return float64(creatureAuraModifierSum(srv, victimKey, auraType))
	}
	victimAuras := func() []*activeAura {
		if isPlayerVictim {
			if vicSess != nil {
				return vicSess.loadedAuras()
			}
			return nil
		}
		return srv.creatureAuraSnapshot(victimKey)
	}
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if !spellIsPositive(spell) {
			if isPlayerVictim && vicSess != nil {
				chance += float64(vicSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellCritChance, int32(mask)))
			} else {
				for _, amt := range creatureAuraModifiersByMiscMask(srv, victimKey, spellAuraModAttackerSpellCritChance, uint32(mask)) {
					chance += float64(amt)
				}
			}
			applyChanceResilience(CombatRatingCritTakenSpell)
			chance += takenFlat(spellAuraModAttackerSpellAndWeaponCritChance)
		}
		// Scripted arms, suppression and the gated 308 sit outside the
		// !IsPositive block (Unit.cpp:7241-7397) and need a caster.
		if casterGUID != 0 {
			var stateMask uint32
			if isPlayerVictim && vicSess != nil {
				stateMask = vicSess.unitAuraStateMask()
			} else if !isPlayerVictim {
				var health, maxHealth uint32
				if victimMotion != nil {
					health, maxHealth = victimMotion.Health, victimMotion.MaxHealth
				}
				stateMask = srv.creatureAuraStateMaskFor(victimKey, health, maxHealth)
			}
			vAuras := victimAuras()
			scriptBonus, forceCrit, forceZero := scriptedTakenCritBonusCore(srv, spell, true,
				srv.creatureAuraSnapshot(casterKey), vAuras, scriptedTakenCritVictim{
					frozen:           stateMask&(1<<(auraStateFrozen-1)) != 0,
					hasFlameShock:    flameShockByCaster(srv, vAuras, casterGUID),
					aura197Total:     int32(takenFlat(spellAuraModAttackerSpellAndWeaponCritChance)),
					healthless35:     stateMask&(1<<(auraStateHealthless35Pct-1)) != 0,
					faerieFire:       stateMask&(1<<(auraStateFaerieFire-1)) != 0,
					creatureTypeMask: srv.critVictimCreatureTypeMask(vicSess, victimKey, isPlayerVictim, victimMotion),
					victimGUID:       victimGUIDForCrit(vicSess, victimKey, isPlayerVictim),
				})
			if forceCrit {
				return 1.0
			}
			if forceZero {
				chance = 0
			} else {
				chance += scriptBonus
			}
			if !isPlayerVictim {
				// Spell crit suppression (Unit.cpp:7332-7336) reads
				// GetLevelForTarget(caster): a world-boss victim
				// suppresses as casterLevel+3.
				chance -= float64(int32(srv.levelForTargetCreature(victimMotion, casterLevel, victimLevel))-int32(casterLevel)) * 0.7
			}
			if isPlayerVictim && vicSess != nil {
				chance += vicSess.victimCritChanceForCasterGated(casterGUID, spell)
			} else if !isPlayerVictim {
				chance += creatureVictimCritChanceForCasterGated(srv, victimKey, casterGUID, spell)
			}
		}
	case spellDamageClassMelee, spellDamageClassRanged:
		// Custom crit by class (Unit.cpp:7353-7376) — MELEE DmgClass only,
		// off the caster creature's aura snapshot.
		if spell.DefenseType == spellDamageClassMelee && casterGUID != 0 {
			casterAuras := srv.creatureAuraSnapshot(casterKey)
			switch spell.SpellFamilyName {
			case spellFamilyDruid:
				// Rend and Tear (Unit.cpp:7357-7364).
				var stateMask uint32
				if isPlayerVictim && vicSess != nil {
					stateMask = vicSess.unitAuraStateMask()
				} else if !isPlayerVictim {
					var health, maxHealth uint32
					if victimMotion != nil {
						health, maxHealth = victimMotion.Health, victimMotion.MaxHealth
					}
					stateMask = srv.creatureAuraStateMaskFor(victimKey, health, maxHealth)
				}
				if spell.SpellFamilyFlags[0]&0x00800000 != 0 && spell.SpellIconID == 1680 &&
					stateMask&(1<<(auraStateBleeding-1)) != 0 {
					if amt, ok := dummyAuraAmountFromAuras(srv, casterAuras, spellFamilyDruid, 2859, 1); ok {
						chance += float64(amt)
					}
				}
			case spellFamilyWarrior:
				// Victory Rush (Unit.cpp:7368-7375): glyph 58382 eff 0.
				if spell.SpellFamilyFlags[1]&0x100 != 0 {
					if amt, ok := auraEffectAmountFromAuras(casterAuras, 58382, 0); ok {
						chance += float64(amt)
					}
				}
			}
		}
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
		// Skill arm (Unit.cpp:2861-2895): victim defense skill minus
		// attacker weapon skill. A creature attacker's weapon skill is
		// GetMaxSkillValueForLevel(victim) (Unit.cpp:2955) — a world-boss
		// attacker reads victimLevel+3. A player victim reads the CURRENT
		// defense skill (GetDefenseSkillValue, Unit.cpp:2638-2646: max
		// only against a player attacker, and a pet attacker is still
		// TYPEID_UNIT). A creature victim's defense is
		// GetMaxSkillValueForLevel(attacker) — a world-boss victim reads
		// casterLevel+3.
		attackerSkill := int32(srv.levelForTargetCreature(casterMotion, victimLevel, casterLevel)) * 5
		var victimDefenseSkill int32
		if isPlayerVictim && vicSess != nil {
			victimDefenseSkill = int32(vicSess.defenseSkillValue(false))
		} else {
			victimDefenseSkill = int32(srv.levelForTargetCreature(victimMotion, casterLevel, victimLevel)) * 5
		}
		skillDiff := victimDefenseSkill - attackerSkill
		if isPlayerVictim {
			chance += -float64(skillDiff) * 0.04
		} else {
			chance += -float64(skillDiff) * 0.12
			if skillDiff >= 15 {
				chance -= 3.0
			}
		}
	default:
		// SPELL_DAMAGE_CLASS_NONE never crits (Unit.cpp:7388-7390).
		return 0
	}
	// ApplyBotCritMultiplierAll tail (Unit.cpp:7403-7404,
	// bot_ai.cpp:5157-5162): a bot caster adds its crit stat again
	// for every damage class (class multiplier leg stay-out with
	// the bot class AIs). Known-leg lower bound; blademaster +0.
	if casterMotion != nil {
		chance += srv.creatureCritChancePct(casterMotion)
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
// creature-type mask, through the same-effect-gated
// GetTotalAuraModifierByMiscMask fold (Unit.cpp:4937-4946) — the raw sum
// read the grouped effects in full.
func creatureCritPercentVersus(srv *Server, key creatureAuraKey, victimCreatureTypeMask uint32) int32 {
	if srv == nil || srv.Data == nil || key.GUID == 0 || victimCreatureTypeMask == 0 {
		return 0
	}
	var total int32
	for _, amount := range creatureAuraModifiersByMiscMask(srv, key, spellAuraModCritPercentVersus, victimCreatureTypeMask) {
		total += amount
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
	return srv.creatureSpellCriticalDamageBonusEx(casterKey, schoolMask, damage, victimCreatureTypeMask, spell, modOwner, spellDamageClassMagic)
}

// creatureSpellCriticalDamageBonusEx is creatureSpellCriticalDamageBonus
// with the spell's DmgClass: periodic ticks call SpellCriticalDamageBonus
// for every DmgClass (SpellAuraEffects.cpp:5175), so a melee/ranged
// periodic takes the 100% bonus (Unit.cpp:7417-7427) without the victim
// 203/204 legs of the direct weapon arm.
func (srv *Server) creatureSpellCriticalDamageBonusEx(casterKey creatureAuraKey, schoolMask uint32, damage uint32, victimCreatureTypeMask uint32, spell wotlk.Spell, modOwner *session, dmgClass uint32) uint32 {
	critBonus := int64(damage) + int64(damage)/2
	if dmgClass == spellDamageClassMelee || dmgClass == spellDamageClassRanged {
		critBonus = int64(damage) * 2
	}
	if srv != nil {
		critMod := (creatureCritDamageAuraMultiplier(srv, casterKey, normalizeSchoolMask(schoolMask)) - 1.0) * 100.0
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
			// GetTotalAuraModifier (Unit.cpp:1053-1056): same-effect-gated
			// per-effect fold, like the creature-victim sum beside it.
			critPctDamageMod += float64(vicSess.totalAuraModifier(auraType))
		} else {
			critPctDamageMod += float64(creatureAuraModifierSum(srv, victimKey, auraType))
		}
		critPctDamageMod += (creatureCritDamageAuraMultiplier(srv, casterKey, normalizeSchoolMask(schoolMask)) - 1.0) * 100.0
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
// GetTotalAuraMultiplierByMiscMask over the victim's creature-type mask,
// with the Same Effect Stack Rule applied like the predicate form it
// delegates to (Unit.cpp:4860-4883) — the raw product read the grouped
// effects in full.
func creatureCritPercentVersusMultiplier(srv *Server, key creatureAuraKey, victimCreatureTypeMask uint32) float64 {
	mult := 1.0
	if srv == nil || srv.Data == nil || key.GUID == 0 || victimCreatureTypeMask == 0 {
		return mult
	}
	for _, amount := range creatureAuraModifiersByMiscMask(srv, key, spellAuraModCritPercentVersus, victimCreatureTypeMask) {
		mult *= 1.0 + float64(amount)/100.0
	}
	return mult
}

// creatureCriticalHealingAmountMultiplier mirrors the
// SPELL_AURA_MOD_CRITICAL_HEALING_AMOUNT (50) tail of
// Unit::SpellCriticalHealingBonus (Unit.cpp:7477): every 50 aura multiplies,
// with no misc-mask gate, through the same-effect-gated predicate-free
// GetTotalAuraMultiplier fold (Unit.cpp:4860-4883) — the raw product read
// the grouped effects in full.
func creatureCriticalHealingAmountMultiplier(srv *Server, key creatureAuraKey) float64 {
	mult := 1.0
	if srv == nil || srv.Data == nil || key.GUID == 0 {
		return mult
	}
	for _, amount := range creatureAuraModifiersUnmasked(srv, key, spellAuraModCriticalHealingAmount) {
		mult *= 1.0 + float64(amount)/100.0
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
			cr := CombatRatingCritTakenMelee
			if attackType == protocol.RangedAttack {
				cr = CombatRatingCritTakenRanged
			}
			chance -= vicSess.resilienceCritReductionPct(cr)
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
		cr := CombatRatingCritTakenMelee
		if attackType == protocol.RangedAttack {
			cr = CombatRatingCritTakenRanged
		}
		chance -= s.server.resilienceCritReductionPctForCreatureVictim(key, cr)
		chance += float64(creatureAuraModifierSum(s.server, key, spellAuraModAttackerSpellAndWeaponCritChance))
	}
	// Skill-diff arm (Unit.cpp:2889-2895): crit suppression from the
	// victim-defense minus attacker-weapon skill gap, applied after the
	// resilience and spell-and-weapon arms. A player victim reads the
	// real defense skill (GetDefenseSkillValue, Unit.cpp:2638 — max in
	// PvP, and the attacker here is a player); a creature victim reads
	// GetMaxSkillValueForLevel(attacker) — 5/level, with a world-boss
	// victim at casterLevel+3 (Creature::GetLevelForTarget).
	if s.player != nil {
		victimDefenseSkill := int32(target.Level) * 5
		if !isPlayerVictim {
			vm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID)
			victimDefenseSkill = int32(s.server.levelForTargetCreature(vm, uint32(s.player.Level), uint32(target.Level))) * 5
		}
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
// Unit.cpp:7390-7397 does — victimCritChanceForCasterGated). The fold is
// GetTotalAuraModifier (Unit.cpp:2862), so the Same Effect Stack Rule
// gates grouped 308 effects — the raw sum double-counted them.
func (s *session) victimCritChanceForCaster(attackerGUID uint64) float64 {
	if s == nil || s.server == nil || s.server.Data == nil || attackerGUID == 0 {
		return 0
	}
	var cands []auraModifierCandidate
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
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	var total float64
	for _, amt := range s.gatedAuraModifierAmounts(spellAuraModCritChanceForCaster, cands) {
		total += float64(amt)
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
	var cands []auraModifierCandidate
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
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	var total float64
	for _, amt := range gatedCreatureAuraModifierAmounts(srv, spellAuraModCritChanceForCaster, cands) {
		total += float64(amt)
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
	// GetTotalAuraModifier with the caster/affected predicate
	// (Unit.cpp:7393): same-effect gated like the ungated twin.
	var cands []auraModifierCandidate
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
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	var total float64
	for _, amt := range s.gatedAuraModifierAmounts(spellAuraModCritChanceForCaster, cands) {
		total += float64(amt)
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
	var cands []auraModifierCandidate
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
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	var total float64
	for _, amt := range gatedCreatureAuraModifierAmounts(srv, spellAuraModCritChanceForCaster, cands) {
		total += float64(amt)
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
		// BasePoints substitution only on an unpopulated record
		// (the tree-wide aura-amount convention): apply stamps
		// BaseAmounts[effIndex] = eff.BasePoints, so a populated
		// legitimately-zero amount (BasePoints -1, CalcValue 0)
		// stays 0 instead of reading -1.
		if amount == 0 && effIndex < len(aura.BaseAmounts) && aura.BaseAmounts[effIndex] == 0 && eff.BasePoints != -1 {
			amount = eff.BasePoints
		}
		return amount, true
	}
	return 0, false
}

// directSpellTakenCritChance mirrors the MAGIC arm of
// Unit::SpellCritChanceTaken (Unit.cpp:7228-7408) for direct
// (non-periodic) spells cast by the session, folding the taken arms onto
// the done chance (percent points in, probability out): non-positive
// spells only, the victim's SPELL_AURA_MOD_ATTACKER_SPELL_CRIT_CHANCE
// (179, school-masked) BEFORE the resilience reduction
// (CR_CRIT_TAKEN_SPELL; a player victim's own rating, a creature
// victim's owner rating with the vehicle exemption —
// Unit::ApplyResilience, Unit.cpp:12342-12350; no self-target skip, C++
// applies a player's own resilience against their own non-positive
// spell), then SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197,
// unfiltered) AFTER it. The scripted taken arms (Shatter, Glyph of
// Shadowburn, Renewed Hope, Glyph of Fire Blast, Improved Faerie Fire,
// Starfire/Insect Swarm, Flash of Light/Sacred Shield, Exorcism, Lava
// Burst, Shiv poisons — Unit.cpp:7242-7341) sit outside the !IsPositive
// block and fire for positive spells too; a forced crit (Exorcism, Lava
// Burst — C++ returns 100.0f) returns 1.0, and the Shiv arm zeroes the
// running chance before the creature-victim level suppression
// (Unit.cpp:7332-7336, GetLevelForTarget so a world-boss victim reads
// casterLevel+3) and the SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) fold
// (Unit.cpp:7390-7397). Ends max(chance, 0) with no upper clamp
// (Unit.cpp:7407). The MELEE/RANGED DmgClass arms live in
// directWeaponCritChanceTaken instead (C++ takes the
// GetUnitCriticalChanceTaken leg there, never the magic arms).
func (s *session) directSpellTakenCritChance(ctx context.Context, target combatTarget, isPlayerVictim bool, schoolMask uint8, spell wotlk.Spell, donePct float64) float64 {
	if s == nil || s.server == nil {
		if donePct < 0 {
			return 0
		}
		return donePct / 100.0
	}
	chance := donePct
	mask := normalizeSpellSchoolMask(schoolMask)
	positive := spellIsPositive(spell)
	var vicSess *session
	var victimAuras []*activeAura
	var victim197 int32
	var stateMask uint32
	if isPlayerVictim {
		vicSess = s.server.findSessionByGUID(target.GUID)
		if vicSess != nil {
			victimAuras = vicSess.loadedAuras()
			victim197 = int32(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance))
			stateMask = vicSess.unitAuraStateMask()
			if !positive {
				chance += float64(vicSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellCritChance, int32(mask)))
				chance -= vicSess.resilienceCritReductionPct(CombatRatingCritTakenSpell)
				chance += float64(victim197)
			}
		}
	} else {
		key := creatureAuraKeyForTarget(target)
		victimAuras = s.server.creatureAuraSnapshot(key)
		victim197 = creatureAuraModifierSum(s.server, key, spellAuraModAttackerSpellAndWeaponCritChance)
		stateMask = s.creatureAuraStateMask(key, target)
		if !positive {
			for _, amt := range creatureAuraModifiersByMiscMask(s.server, key, spellAuraModAttackerSpellCritChance, uint32(mask)) {
				chance += float64(amt)
			}
			chance -= s.server.resilienceCritReductionPctForCreatureVictim(key, CombatRatingCritTakenSpell)
			chance += float64(victim197)
		}
	}
	typeMask, _ := s.targetCreatureTypeMask(ctx, target.GUID)
	scriptBonus, forceCrit, forceZero := scriptedTakenCritBonusCore(s.server, spell, true,
		s.loadedAuras(), victimAuras, scriptedTakenCritVictim{
			frozen:           stateMask&(1<<(auraStateFrozen-1)) != 0,
			hasFlameShock:    flameShockByCaster(s.server, victimAuras, s.playerGUID),
			aura197Total:     victim197,
			healthless35:     stateMask&(1<<(auraStateHealthless35Pct-1)) != 0,
			faerieFire:       stateMask&(1<<(auraStateFaerieFire-1)) != 0,
			creatureTypeMask: typeMask,
			victimGUID:       target.GUID,
			hasCurrentShiv:   s.hasCurrentSpell(5938),
		})
	if forceCrit {
		return 1.0
	}
	if forceZero {
		chance = 0
	} else {
		chance += scriptBonus
	}
	if !isPlayerVictim {
		// Spell crit suppression (Unit.cpp:7332-7336): a creature victim
		// suppresses crit by 0.7% per level above the caster, reading
		// GetLevelForTarget(caster) — a world-boss victim suppresses as
		// casterLevel+3; a negative levelDiff boosts it, like C++.
		if s.player != nil {
			vm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID)
			victimLevel := s.server.levelForTargetCreature(vm, uint32(s.player.Level), uint32(target.Level))
			chance -= float64(int32(victimLevel)-int32(s.player.Level)) * 0.7
		}
		chance += creatureVictimCritChanceForCasterGated(s.server, creatureAuraKeyForTarget(target), s.playerGUID, spell)
	} else if vicSess != nil {
		chance += vicSess.victimCritChanceForCasterGated(s.playerGUID, spell)
	}
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// hasCurrentSpell mirrors Unit::FindCurrentSpellBySpellId
// (Unit.cpp:3227-3233) over the Go current-spell slots: the generic cast
// (activeCast, !Cancelled) then the channel (activeChannel, !Stopped) —
// the takingContextForActiveSpell slot convention.
// CURRENT_MELEE_SPELL / CURRENT_AUTOREPEAT_SPELL have no Go state.
func (s *session) hasCurrentSpell(spellID uint32) bool {
	if s == nil {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	if cast := s.activeCast; cast != nil && !cast.Cancelled && cast.SpellID == spellID {
		return true
	}
	if channel := s.activeChannel; channel != nil && !channel.Stopped && channel.SpellID == spellID {
		return true
	}
	return false
}

// creatureSpellCritChanceDone mirrors the creature arms of
// Unit::SpellCritChanceDone (Unit.cpp:7167-7212), including the
// modOwner SPELLMOD_CRITICAL_CHANCE tail and the max(chance, 0) clamp
// inside (Unit.cpp:7209-7213) — callers must NOT re-apply either. Wild
// mobs can't crit with spells (Unit.cpp:7169-7172 — the TYPEID_UNIT &&
// !GetSpellModOwner() && !IsNPCBotOrPet() early return); callers gate
// on a resolved modOwner for player-influenced casters (pets, charmed
// motions). Direct (non-periodic) spells without
// SPELL_ATTR0_CU_CAN_CRIT never crit. SPELL_DAMAGE_CLASS_MAGIC with the
// physical school has base 0 (Unit.cpp:7185-7186 — no 57/290/71 legs)
// but still takes the spellmod tail; otherwise the done leg is
// m_baseSpellCritChance
// (Unit.cpp:371 base 5, with SPELL_AURA_MOD_SPELL_CRIT_CHANCE (57) and
// SPELL_AURA_MOD_CRIT_PCT (290) folded into it at aura apply,
// SpellAuraEffects.cpp:3852/3879 — summed live here) plus
// SPELL_AURA_MOD_SPELL_CRIT_CHANCE_SCHOOL (71) by school misc mask.
// MELEE/RANGED-DmgClass spells ride the
// GetUnitCriticalChanceDone creature arm (Unit.cpp:2836-2844): 5% plus
// 52/290, all three zeroed by CREATURE_FLAG_EXTRA_NO_CRIT (the flag gates
// the whole GetUnitCriticalChanceDone body), plus the 71 school-masked
// sum, which SpellCritChanceDone adds outside that gate
// (Unit.cpp:7199-7200) and so survives NO_CRIT.
// SPELL_DAMAGE_CLASS_NONE never crits. Returns a fraction, never negative.
func (s *Server) creatureSpellCritChanceDone(key creatureAuraKey, noCritExtra bool, schoolMask uint8, spell wotlk.Spell, spellKnown bool, modOwner *session) float64 {
	if s == nil || !spellKnown || !spellCanCritWithCustomAttr(s, spell) {
		return 0
	}
	chance := float64(0)
	mask := normalizeSpellSchoolMask(schoolMask)
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if mask&spellSchoolMaskNormal == 0 {
			chance = 5
			// 57/290 fold into m_baseSpellCritChance raw at apply
			// (SpellAuraEffects.cpp:3852,3879) — no same-effect gate.
			for _, amt := range s.creatureAuraAmountsByType(key, spellAuraModSpellCritChance) {
				chance += float64(amt)
			}
			for _, amt := range s.creatureAuraAmountsByType(key, spellAuraModCritPct) {
				chance += float64(amt)
			}
			// The 71 school term sits inside the non-NORMAL creature
			// branch (Unit.cpp:7191-7195); a NORMAL-school magic
			// spell's base stays 0 ahead of the spellmod tail.
			for _, amt := range creatureAuraModifiersByMiscMask(s, key, spellAuraModSpellCritChanceSchool, uint32(mask)) {
				chance += float64(amt)
			}
		}
	case spellDamageClassMelee, spellDamageClassRanged:
		if !noCritExtra {
			// GetUnitCriticalChanceDone npcbot arm (Unit.cpp:2842-2844)
			// via SpellCritChanceDone (:7199-7200): bot crit stat
			// replaces the 5% base (blademaster 0).
			chance = 5
			if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil {
				chance += float64(s.creatureBotCritAdjustBP(m)) / 100
			}
			chance += float64(s.creatureAuraTypeSum(key, spellAuraModWeaponCritPercent))
			chance += float64(s.creatureAuraTypeSum(key, spellAuraModCritPct))
		}
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, spellAuraModSpellCritChanceSchool, uint32(mask)) {
			chance += float64(amt)
		}
	default:
		return 0
	}
	// SPELLMOD_CRITICAL_CHANCE tail (Unit.cpp:7209-7211) before the
	// max(chance, 0) clamp (:7213) — clamping the base first would
	// discard negative legs a positive mod offsets.
	if modOwner != nil && modOwner.player != nil {
		chance = modOwner.applySpellModFloat(spell, spellModCriticalChance, chance)
	}
	if chance < 0 {
		chance = 0
	}
	return chance / 100.0
}

// tickCritChance mirrors the chance arm of AuraEffect::GetCritChanceFor
// (SpellAuraEffects.cpp:843-846) as used by the periodic tick handlers
// (HandlePeriodicDamageAurasTick, HandlePeriodicHealAurasTick): the done
// side is the aura's stored apply-time crit chance
// (Aura::CalcPeriodicCritChance, SpellAuras.cpp:494-502, stored by
// Aura::SaveCasterInfo at apply — done only, no resilience, no [0,100]
// clamp), plus the victim-side taken fold the tick call sites assemble in
// takenCritBonusPct: for MAGIC non-positive spells 179, minus the
// resilience reduction (resilienceCritReductionPct /
// resilienceCritReductionPctForCreatureVictim — C++ runs
// SpellCritChanceTaken per tick, so resilience is a tick-time leg, never
// baked into the stored chance), plus 197; then the scripted arms via
// tickScriptedTakenCritBonus, creature-victim suppression, and the gated
// 308. The done side is NOT re-evaluated live: a 286
// (SPELL_AURA_ABILITY_PERIODIC_CRIT) aura gained or lost mid-duration
// must not flip eligibility, and a gear/buff change must not move the
// chance — C++ freezes both at apply. Ends max(chance, 0), no upper
// clamp (Unit.cpp:7407).
func (s *session) tickCritChance(storedCritPct float32, takenCritBonusPct float64) float64 {
	chance := float64(storedCritPct) / 100.0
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
	return float32(s.calculateSpellCritChance(schoolMask, spell, true) * 100)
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
	// SPELL_DAMAGE_CLASS_NONE never crits (Unit.cpp:7388-7390), stored
	// chance included.
	if spellKnown && spell.DefenseType != spellDamageClassMagic &&
		spell.DefenseType != spellDamageClassMelee && spell.DefenseType != spellDamageClassRanged {
		return 0
	}
	chance := float64(storedCritPct) / 100.0
	// The 179/197 fold is the MAGIC arm only (Unit.cpp:7228-7239);
	// MELEE/RANGED taken is caster-gated whole (Unit.cpp:7385-7386), so a
	// null-caster melee/ranged tick rolls the stored chance bare.
	if spellKnown && spell.DefenseType == spellDamageClassMagic && !spellIsPositive(spell) {
		chance += (victimMod179 + victimMod197) / 100.0
	}
	if chance < 0 {
		chance = 0
	}
	return chance
}

// periodicTickCritChance mirrors AuraEffect::GetCritChanceFor
// (SpellAuraEffects.cpp:843-846) for a player caster: the aura's stored
// apply-time done chance (percent) folded through the full
// Unit::SpellCritChanceTaken (Unit.cpp:7216-7408, isPeriodic lifting the
// CU_CAN_CRIT gate) by DmgClass — MAGIC takes the 179 / resilience / 197
// / scripted / suppression / gated-308 arms (directSpellTakenCritChance),
// MELEE/RANGED the weapon taken fold (187/188, ungated 308, melee/ranged
// resilience rating, 197, skill — directWeaponCritChanceTaken), and
// SPELL_DAMAGE_CLASS_NONE never crits. schoolMask is the aura's school
// mask (the C++ GetSchoolMask input); the 179 leg normalizes it. An
// unknown spell row (data gap; C++ always has the row) keeps the stored
// chance plus the caller's unknownTakenBonus assembly.
func (s *session) periodicTickCritChance(ctx context.Context, target combatTarget, isPlayerVictim bool, storedCritPct float32, spell wotlk.Spell, spellKnown bool, schoolMask uint8, unknownTakenBonus float64) float64 {
	if !spellKnown {
		return s.tickCritChance(storedCritPct, unknownTakenBonus)
	}
	switch spell.DefenseType {
	case spellDamageClassMagic:
		return s.directSpellTakenCritChance(ctx, target, isPlayerVictim, schoolMask, spell, float64(storedCritPct))
	case spellDamageClassMelee, spellDamageClassRanged:
		return s.directWeaponCritChanceTaken(ctx, target, isPlayerVictim, spell, spellWeaponAttackType(spell), float64(storedCritPct)/100.0)
	default:
		return 0
	}
}

// periodicTickCritChanceCreatureCaster is the creature-caster twin of
// periodicTickCritChance: the stored chance folded through
// creatureSpellCritChanceTakenEx with isPeriodic set, so the scripted
// arms, gated/ungated 308, resilience (canResilience =
// Unit::CanApplyResilience on the caster motion) and level suppression
// run off the live creature caster instead of the null-caster arm.
// casterLevel/victimLevel feed the suppression and weapon-skill legs
// (levelForTargetCreature resolves world-boss victims inside).
func (srv *Server) periodicTickCritChanceCreatureCaster(storedCritPct float32, vicSess *session, victimKey creatureAuraKey, isPlayerVictim bool, casterGUID uint64, casterLevel, victimLevel uint32, schoolMask uint8, spell wotlk.Spell, spellKnown, canResilience bool, unknownTakenBonus float64) float64 {
	if !spellKnown {
		chance := float64(storedCritPct)/100.0 + unknownTakenBonus/100.0
		if chance < 0 {
			chance = 0
		}
		return chance
	}
	return srv.creatureSpellCritChanceTakenEx(float64(storedCritPct)/100.0, vicSess, victimKey, isPlayerVictim, casterGUID, casterLevel, victimLevel, schoolMask, spell, canResilience, true)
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
// taken-crit arms shared by the direct-spell, creature-cast and
// periodic-tick paths.
type scriptedTakenCritVictim struct {
	frozen, hasFlameShock, healthless35, faerieFire bool
	aura197Total                                    int32
	creatureTypeMask                                uint32
	victimGUID                                      uint64
	hasCurrentShiv                                  bool
}

// tickScriptedTakenCritBonus is the periodic-tick entry point of the shared
// scripted taken-crit core (scriptedTakenCritBonusCore); the direct-spell
// path calls the core from directSpellTakenCritChance and the creature
// path from creatureSpellCritChanceTaken, both with victim state derived
// from the hit target.
func (s *session) tickScriptedTakenCritBonus(ctx context.Context, targetGUID uint64, spell wotlk.Spell, tickKnown bool, victimFrozen, victimHasFlameShock bool, victimAura197Total int32, victimHealthless35, victimFaerieFire bool) (float64, bool) {
	if s == nil || s.server == nil {
		return 0, false
	}
	typeMask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
	bonus, forceCrit, forceZero := scriptedTakenCritBonusCore(s.server, spell, tickKnown,
		s.loadedAuras(), s.victimAurasForLookup(ctx, targetGUID), scriptedTakenCritVictim{
			frozen:           victimFrozen,
			hasFlameShock:    victimHasFlameShock,
			aura197Total:     victimAura197Total,
			healthless35:     victimHealthless35,
			faerieFire:       victimFaerieFire,
			creatureTypeMask: typeMask,
			victimGUID:       targetGUID,
			hasCurrentShiv:   s.hasCurrentSpell(5938),
		})
	if forceZero {
		// Shiv (Unit.cpp:7308-7310) zeroes the running chance; the tick
		// fold only carries a bonus, so swamp it — the tick sites add
		// suppression/308 into the same bonus before tickCritChance
		// clamps at zero. Practically unreachable on a tick (Shiv is
		// instant; its poison ticks evaluate after it finished), exact
		// on the direct path where the caller zeroes the running chance.
		return -10000, false
	}
	return bonus, forceCrit
}

// flameShockByCaster mirrors the Lava Burst victim query
// (Unit.cpp:7315-7321): GetAuraEffect(SPELL_AURA_PERIODIC_DAMAGE,
// SPELLFAMILY_SHAMAN, 0x10000000, 0, 0, casterGUID) over a victim aura
// snapshot — the session twin is victimHasFlameShockByCaster.
func flameShockByCaster(srv *Server, victimAuras []*activeAura, casterGUID uint64) bool {
	if srv == nil || srv.Data == nil {
		return false
	}
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if auraSpell.SpellFamilyName != spellFamilyShaman || auraSpell.SpellFamilyFlags[0]&0x10000000 == 0 {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if spellEffectIsAuraEffect(eff) && eff.Aura == spellAuraPeriodicDamage {
				return true
			}
		}
	}
	return false
}

// dummyAuraAmountFromAuras mirrors Unit::GetDummyAuraEffect(family, icon,
// effIndex) (Unit.cpp:4540-4543 -> 4510-4522) over an aura snapshot: the
// first live DUMMY aura whose spell matches family+icon (with no family
// flags set) at exactly the given effect index. The session twin is
// dummyAuraAmountByIconEffIndex.
func dummyAuraAmountFromAuras(srv *Server, auras []*activeAura, family, iconID uint32, effIndex int) (int32, bool) {
	if srv == nil || srv.Data == nil || effIndex < 0 {
		return 0, false
	}
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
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
		// BasePoints substitution only on an unpopulated record
		// (the tree-wide aura-amount convention): apply stamps
		// BaseAmounts[effIndex] = eff.BasePoints, so a populated
		// legitimately-zero amount (BasePoints -1, CalcValue 0)
		// stays 0 instead of reading -1.
		if amount == 0 && effIndex < len(aura.BaseAmounts) && aura.BaseAmounts[effIndex] == 0 && eff.BasePoints != -1 {
			amount = eff.BasePoints
		}
		return amount, true
	}
	return 0, false
}

// auraEffectAmountFromAuras mirrors Unit::GetAuraEffect(spellId, effIndex)
// (Unit.h:1290, no caster filter) over an aura snapshot.
func auraEffectAmountFromAuras(auras []*activeAura, spellID uint32, effIndex int) (int32, bool) {
	for _, aura := range auras {
		if aura == nil || aura.Stopped || aura.SpellID != spellID {
			continue
		}
		if effIndex < 0 || effIndex >= len(aura.Amounts) || aura.EffectMask&(1<<uint(effIndex)) == 0 {
			continue
		}
		return aura.Amounts[effIndex], true
	}
	return 0, false
}

// victimHasAuraSpell mirrors Unit::HasAura(spellId) over a victim aura
// snapshot.
func victimHasAuraSpell(victimAuras []*activeAura, spellID uint32) bool {
	for _, aura := range victimAuras {
		if aura != nil && !aura.Stopped && aura.SpellID == spellID {
			return true
		}
	}
	return false
}

// victimHasAuraMechanic mirrors Unit::HasAuraWithMechanic (Unit.cpp:4728)
// over a victim aura snapshot: spell-level mechanic or any live effect
// mechanic in the mask. The session twin is targetHasAuraWithMechanic.
func victimHasAuraMechanic(srv *Server, victimAuras []*activeAura, mechanicMask uint32) bool {
	if srv == nil || srv.Data == nil {
		return false
	}
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if auraSpell.Mechanic != 0 && mechanicMask&(1<<auraSpell.Mechanic) != 0 {
			return true
		}
		for index, eff := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 || eff.Effect == 0 || eff.Mechanic == 0 {
				continue
			}
			if mechanicMask&(1<<eff.Mechanic) != 0 {
				return true
			}
		}
	}
	return false
}

// victimHasFamilyAuraEffect mirrors Unit::GetAuraEffect(auraType, family,
// familyFlags0, 0, 0) (Unit.cpp:4524-4541) over a victim aura snapshot.
// The session twin is targetHasFamilyAuraEffect.
func victimHasFamilyAuraEffect(srv *Server, victimAuras []*activeAura, auraType, family, familyFlags0 uint32) bool {
	if srv == nil || srv.Data == nil {
		return false
	}
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if auraSpell.SpellFamilyName != family || auraSpell.SpellFamilyFlags[0]&familyFlags0 == 0 {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if spellEffectIsAuraEffect(eff) && eff.Aura == auraType {
				return true
			}
		}
	}
	return false
}

// scriptedTakenCritBonusCore mirrors the scripted taken-side arms of
// Unit::SpellCritChanceTaken (Unit.cpp:7242-7341): Shatter, Glyph of
// Shadowburn, Renewed Hope, Glyph of Fire Blast, Improved Faerie Fire,
// Starfire/Insect Swarm, Shiv poisons, Flash of Light/Sacred Shield,
// Exorcism, Lava Burst. Unlike the 179/197 taken terms, these sit outside
// the !IsPositive block (Unit.cpp:7242) and fire for positive spells too
// — which is exactly how the Flash of Light arm reaches its positive-only
// spell. The caster-side aura source is a snapshot, so player casters
// (loadedAuras) and creature casters (creatureAuraSnapshot) share the
// core; C++ reads the caster's override-class-script auras either way.
// Returns the bonus in percent points, whether the hit is a forced crit
// (Exorcism, Lava Burst — C++ returns 100.0f), and whether the running
// chance zeroes (Shiv-applied poisons, Unit.cpp:7308-7310 — the caller
// zeroes its running total, then suppression/308 still fold on top).
func scriptedTakenCritBonusCore(srv *Server, spell wotlk.Spell, spellKnown bool, casterAuras, victimAuras []*activeAura, vs scriptedTakenCritVictim) (float64, bool, bool) {
	bonus := 0.0
	if srv == nil || srv.Data == nil || !spellKnown {
		return bonus, false, false
	}
	// HasAuraState(flag, spellInfo, caster) (Unit.cpp:5946-5954): a
	// caster SPELL_AURA_ABILITY_IGNORE_AURASTATE (262) effect affecting
	// the spell makes the state query succeed unconditionally — the
	// Shatter frozen (Unit.cpp:7261) and Glyph of Shadowburn
	// healthless-35 (Unit.cpp:7267) arms are the two spell+caster
	// queries in this core (faerie-fire/bleeding are no-arg queries
	// and take no bypass).
	if auraStateBypassApplies(casterAuras, func(spellID uint32) (wotlk.Spell, bool) {
		granting, found, err := srv.Data.Spell(spellID)
		return granting, err == nil && found
	}, spell, -1) {
		vs.frozen = true
		vs.healthless35 = true
	}
	for _, aura := range casterAuras {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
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
				if spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) && victimHasAuraSpell(victimAuras, 6788) {
					bonus += float64(aura.Amounts[index])
				}
			}
		}
	}
	// Custom crit by class (Unit.cpp:7279-7341).
	switch spell.SpellFamilyName {
	case spellFamilyMage:
		// Glyph of Fire Blast (Unit.cpp:7283-7288): the spell is Fire
		// Blast (SpellFamilyFlags[0] == 0x2 exactly, SpellIconID 12) and
		// the victim is stunned or knocked out.
		if spell.SpellFamilyFlags[0] == 0x2 && spell.SpellIconID == 12 &&
			victimHasAuraMechanic(srv, victimAuras, (1<<mechanicStun)|(1<<mechanicKnockout)) {
			if amt, ok := auraEffectAmountFromAuras(casterAuras, 56369, 0); ok {
				bonus += float64(amt)
			}
		}
	case spellFamilyDruid:
		// Improved Faerie Fire (Unit.cpp:7293-7296): cumulative with the
		// Starfire arm below — C++ does not break between them.
		if vs.faerieFire {
			if amt, ok := dummyAuraAmountFromAuras(srv, casterAuras, spellFamilyDruid, 109, 0); ok {
				bonus += float64(amt)
			}
		}
		// Starfire / Improved Insect Swarm (Unit.cpp:7300-7306).
		if spell.SpellFamilyFlags[0]&0x4 != 0 && spell.SpellIconID == 1485 {
			if amt, ok := dummyAuraAmountFromAuras(srv, casterAuras, spellFamilyDruid, 1771, 0); ok &&
				victimHasFamilyAuraEffect(srv, victimAuras, spellAuraPeriodicDamage, spellFamilyDruid, 0x2) {
				bonus += float64(amt)
			}
		}
	case spellFamilyRogue:
		// Shiv-applied poisons can't crit (Unit.cpp:7308-7310): the
		// poison spell evaluates while Shiv (5938) is the caster's
		// current spell. Creature casters carry no current-spell slot
		// in Go, so hasCurrentShiv is player-session only.
		if vs.hasCurrentShiv {
			return 0, false, true
		}
	case spellFamilyPaladin:
		// Flash of Light (Unit.cpp:7314-7320): +crit when the victim
		// carries Sacred Shield (58597) effect 1 cast by the victim
		// themself (GetAuraEffect(58597, 1, GetGUID())).
		if spell.SpellFamilyFlags[0]&0x40000000 != 0 {
			for _, aura := range victimAuras {
				if aura == nil || aura.Stopped || aura.SpellID != 58597 || aura.CasterGUID != vs.victimGUID {
					continue
				}
				if 1 < len(aura.Amounts) && aura.EffectMask&(1<<1) != 0 {
					bonus += float64(aura.Amounts[1])
					break
				}
			}
		} else if spell.Category == 19 {
			// Exorcism (Unit.cpp:7321-7327): guaranteed crit against
			// demons and undead.
			if vs.creatureTypeMask&creatureTypeMaskDemonOrUndead != 0 {
				return bonus, true, false
			}
		}
	}
	// Lava Burst (Unit.cpp:7316-7324): guaranteed crit when the victim
	// carries the caster's Flame Shock and the victim's
	// MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE total exceeds -100.
	if spell.SpellFamilyName == spellFamilyShaman && spell.SpellFamilyFlags[1]&0x1000 != 0 &&
		vs.hasFlameShock && vs.aura197Total > -100 {
		return bonus, true, false
	}
	return bonus, false, false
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

// playerCritPercentVersus mirrors the SPELL_AURA_MOD_CRIT_PERCENT_VERSUS
// (169) sum in Unit::SpellCriticalDamageBonus (Unit.cpp:7431):
// GetTotalAuraModifierByMiscMask over the victim's creature-type mask —
// the same-effect-gated per-effect fold the creature twin
// (creatureCritPercentVersus) runs. The raw activeAuras scan it replaces
// read one stored amount per aura record, missing grouped effects and
// 169 effects riding a multi-effect aura whose primary type differs.
// The candidate pre-check keeps the victim type-mask lookup (a DB read
// for creature victims) off casts with no 169 aura at all.
func (s *session) playerCritPercentVersus(ctx context.Context, targetGUID uint64) int32 {
	if s == nil || s.player == nil || targetGUID == 0 {
		return 0
	}
	if len(s.auraModifierCandidatesFiltered(spellAuraModCritPercentVersus, nil)) == 0 {
		return 0
	}
	mask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
	if mask == 0 {
		return 0
	}
	var total int32
	for _, amount := range s.auraTypeModifiersByMiscMask(spellAuraModCritPercentVersus, mask) {
		total += amount
	}
	return total
}

// playerCritPercentVersusMultiplier mirrors the 169 arm in
// Unit::SpellCriticalHealingBonus (Unit.cpp:7464-7468):
// GetTotalAuraMultiplierByMiscMask over the victim's creature-type mask,
// same-effect gated per effect like creatureCritPercentVersusMultiplier.
func (s *session) playerCritPercentVersusMultiplier(ctx context.Context, targetGUID uint64) float64 {
	if s == nil || s.player == nil || targetGUID == 0 {
		return 1.0
	}
	if len(s.auraModifierCandidatesFiltered(spellAuraModCritPercentVersus, nil)) == 0 {
		return 1.0
	}
	mask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
	if mask == 0 {
		return 1.0
	}
	mult := 1.0
	for _, amount := range s.auraTypeModifiersByMiscMask(spellAuraModCritPercentVersus, mask) {
		mult *= 1.0 + float64(amount)/100.0
	}
	return mult
}

// spellCriticalDamageBonus mirrors Unit::SpellCriticalDamageBonus
// (Unit.cpp:7410-7449): melee/ranged-DmgClass spells take a 100% bonus,
// everything else 50% (Unit.cpp:7417-7427) — direct melee/ranged hits
// route to spellWeaponCritDamageBonus instead (the
// CalculateSpellDamageTaken arm, Unit.cpp:1037-1062, adds the victim
// 203/204 legs this function lacks), but periodic ticks call this
// function for every DmgClass (SpellAuraEffects.cpp:5175), so a melee
// periodic (Rupture) crits for double here. Then the 163 aura product by
// school misc mask, the additive 169 versus arm by victim creature-type
// mask, then SPELLMOD_CRIT_DAMAGE_BONUS on the bonus when it is
// non-negative but below the base damage (Unit.cpp:7438-7442; the C++
// uint32 cast means a negative bonus skips the mod). dmgClass is the
// spell's DefenseType, passed like the healing twin so synthetic-spell
// callers keep the 50% default.
func (s *session) spellCriticalDamageBonus(ctx context.Context, spell wotlk.Spell, damage uint32, targetGUID uint64, dmgClass uint32) uint32 {
	bonus := int64(damage) / 2
	if dmgClass == spellDamageClassMelee || dmgClass == spellDamageClassRanged {
		bonus = int64(damage)
	}
	if s == nil || s.player == nil {
		return uint32(int64(damage) + bonus)
	}
	critBonus := int64(damage) + bonus
	auraMult := s.critDamageAuraMultiplier(normalizeSchoolMask(spell.SchoolMask))
	critMod := (auraMult - 1.0) * 100.0
	critMod += float64(s.playerCritPercentVersus(ctx, targetGUID))
	if critBonus != 0 {
		// AddPct(int32 base, float pct): base += int32(float32(base) * pct / 100).
		critBonus += int64(float32(critBonus) * float32(critMod) / 100.0)
	}
	bonus = critBonus - int64(damage)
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
			// GetTotalAuraModifier (Unit.cpp:1053-1056): same-effect-gated
			// per-effect fold, like the creature-victim sum beside it.
			critPctDamageMod += float64(vicSess.totalAuraModifier(auraType))
		}
	} else {
		critPctDamageMod += float64(creatureAuraModifierSum(s.server, creatureAuraKeyForTarget(target), auraType))
	}
	critPctDamageMod += (s.critDamageAuraMultiplier(normalizeSchoolMask(spell.SchoolMask)) - 1.0) * 100.0
	critPctDamageMod += float64(s.playerCritPercentVersus(ctx, target.GUID))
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
// with no misc-mask gate. The fold runs through the same-effect-gated
// per-effect twin (auraMultiplier), matching the C++ stack-rule arm.
func (s *session) criticalHealingAmountMultiplier() float64 {
	if s == nil || s.player == nil {
		return 1.0
	}
	return float64(s.auraMultiplier(spellAuraModCriticalHealingAmount))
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
	if applyVersus && targetGUID != 0 {
		if versusMult := s.playerCritPercentVersusMultiplier(ctx, targetGUID); versusMult != 1.0 {
			critBonus = int64(float64(critBonus) * versusMult)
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
