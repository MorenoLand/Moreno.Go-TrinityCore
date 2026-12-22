package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Combat rating indices for melee/ranged matching TrinityCore SharedDefines.h:1760-1790
const (
	CombatRatingWeaponSkill         uint8 = 0  // CR_WEAPON_SKILL
	CombatRatingDefenseSkill        uint8 = 1  // CR_DEFENSE_SKILL
	CombatRatingDodge               uint8 = 2  // CR_DODGE
	CombatRatingParry               uint8 = 3  // CR_PARRY
	CombatRatingBlock               uint8 = 4  // CR_BLOCK
	CombatRatingHitMelee            uint8 = 5  // CR_HIT_MELEE
	CombatRatingHitRanged           uint8 = 6  // CR_HIT_RANGED
	CombatRatingCritMelee           uint8 = 8  // CR_CRIT_MELEE
	CombatRatingCritRanged          uint8 = 9  // CR_CRIT_RANGED
	CombatRatingHasteMelee          uint8 = 17 // CR_HASTE_MELEE
	CombatRatingHasteRanged         uint8 = 18 // CR_HASTE_RANGED
	CombatRatingWeaponSkillMainhand uint8 = 20 // CR_WEAPON_SKILL_MAINHAND
	CombatRatingWeaponSkillOffhand  uint8 = 21 // CR_WEAPON_SKILL_OFFHAND
	CombatRatingWeaponSkillRanged   uint8 = 22 // CR_WEAPON_SKILL_RANGED
	CombatRatingExpertise           uint8 = 23 // CR_EXPERTISE
	CombatRatingArmorPenetration    uint8 = 24 // CR_ARMOR_PENETRATION
)

// getMeleeHitPct returns the bonus melee hit percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HIT_MELEE)
// (Player.cpp:5535) via GetRatingMultiplier (Player.cpp:5518-5532): the
// gtCombatRatings curve times the class scalar, not a linear level scaling
// (the gt curve is strongly non-linear: e.g. spell hit is 12.62 per 1% at
// level 70 versus 26.23 at level 80).
func (s *session) getMeleeHitPct() float64 {
	return s.ratingBonusValue(CombatRatingHitMelee)
}

// ratingBonusValue mirrors Player::GetRatingBonusValue through the shared
// playerCombatRatingBonus helper (gtCombatRatings + class scalar, level
// clamped to GT_MAX_LEVEL there). Level 0 keeps the file's standing fallback
// to 80: GetLevel() never yields 0 in C++, so the fallback only guards
// unloaded state.
func (s *session) ratingBonusValue(cr uint8) float64 {
	if s == nil || s.player == nil {
		return 0
	}
	lvl := s.player.Level
	if lvl == 0 {
		lvl = 80
	}
	return float64(s.playerCombatRatingBonus(s.player, lvl, int(cr)))
}

// getRangedHitPct returns the bonus ranged hit percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HIT_RANGED)
// (Player.cpp:5535) via GetRatingMultiplier (Player.cpp:5518-5532).
func (s *session) getRangedHitPct() float64 {
	return s.ratingBonusValue(CombatRatingHitRanged)
}

// getMeleeCritFromAgility returns the melee crit percentage contributed by Agility.
// Mirrors TrinityCore Player::GetMeleeCritFromAgility (Player.cpp:5432):
// crit = critBase + GetStat(STAT_AGILITY)*critRatio, *100, using the
// gtChanceToMeleeCritBase (index = class-1) and gtChanceToMeleeCrit
// (index = (class-1)*100 + level-1, level clamped to 100) tables.
func (s *session) getMeleeCritFromAgility() float64 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	classID := uint32(s.player.Class)
	level := uint32(s.player.Level)
	if level > 100 {
		level = 100
	}
	base, found, err := s.server.Data.GtChanceToMeleeCritBase(classID)
	if err != nil || !found {
		return 0
	}
	ratio, found, err := s.server.Data.GtChanceToMeleeCrit(classID, level)
	if err != nil || !found {
		return 0
	}
	agi := float64(s.player.Stats[1]) // STAT_AGILITY = 1
	return (float64(base) + agi*float64(ratio)) * 100.0
}

// dodgeBaseByClass and critToDodgeByClass are the per-class tables from
// Player::GetDodgeFromAgility (Player.cpp:5451-5482). The 12th slot is the
// unused class index (C++ MAX_CLASSES=12, SharedDefines.h:143).
var dodgeBaseByClass = [...]float64{
	0.036640, 0.034943, -0.040873, 0.020957, 0.034178, 0.036640,
	0.021080, 0.036587, 0.024211, 0, 0.056097, 0,
}
var critToDodgeByClass = [...]float64{
	0.85 / 1.15, 1 / 1.15, 1.11 / 1.15, 2 / 1.15, 1 / 1.15, 0.85 / 1.15,
	1.60 / 1.15, 1 / 1.15, 0.97 / 1.15, 0, 2 / 1.15, 0,
}

// getDodgeFromAgility returns the diminishing (gear agility) and
// non-diminishing (base) dodge percentage contributions from Agility.
// Mirrors TrinityCore Player::GetDodgeFromAgility (Player.cpp:5449):
// dodgeRatio = GtChanceToMeleeCrit at (class-1)*100 + level-1 with level
// clamped to GT_MAX_LEVEL; base_agility = GetCreateStat(STAT_AGILITY) *
// GetPctModifierValue(UNIT_MOD_STAT_START + STAT_AGILITY, BASE_PCT).
// Go stores the create stats in BaseStats (same player_levelstats source as
// C++ GetCreateStat); the BASE_PCT multiplier is the aura-80 ungated
// apply-leg product from auraStatMods (HandleModPercentStat,
// SpellAuraEffects.cpp:3415-3450) — it was previously dropped, so an
// 80-agility aura wrongly counted its whole gain as diminishing.
func (s *session) getDodgeFromAgility(state *playerState) (diminishing, nondiminishing float64) {
	if s == nil || s.server == nil || s.server.Data == nil || state == nil {
		return 0, 0
	}
	classID := uint32(state.Class)
	level := uint32(state.Level)
	if level > 100 {
		level = 100
	}
	if classID == 0 || classID > 12 {
		return 0, 0
	}
	ratio, found, err := s.server.Data.GtChanceToMeleeCrit(classID, level)
	if err != nil || !found {
		return 0, 0
	}
	_, statBaseMult, _, _, _, _ := s.auraStatMods(0)
	baseAgility := float64(state.BaseStats[1]) * float64(statBaseMult[statAgilityIndex])
	bonusAgility := float64(state.Stats[1]) - baseAgility
	idx := classID - 1
	diminishing = 100.0 * bonusAgility * float64(ratio) * critToDodgeByClass[idx]
	nondiminishing = 100.0 * (dodgeBaseByClass[idx] + baseAgility*float64(ratio)*critToDodgeByClass[idx])
	return diminishing, nondiminishing
}

// getSpellCritFromIntellect returns the spell crit percentage contributed by Intellect.
// Mirrors TrinityCore Player::GetSpellCritFromIntellect (Player.cpp:5502):
// crit = critBase + GetStat(STAT_INTELLECT)*critRatio, *100, using the
// gtChanceToSpellCritBase (index = class-1) and gtChanceToSpellCrit
// (index = (class-1)*100 + level-1, level clamped to 100) tables; missing
// entries return 0 like the C++ nullptr check.
func (s *session) getSpellCritFromIntellect(state *playerState) float64 {
	if s == nil || s.server == nil || s.server.Data == nil || state == nil {
		return 0
	}
	classID := uint32(state.Class)
	level := uint32(state.Level)
	if level > 100 {
		level = 100
	}
	base, found, err := s.server.Data.GtChanceToSpellCritBase(classID)
	if err != nil || !found {
		return 0
	}
	ratio, found, err := s.server.Data.GtChanceToSpellCrit(classID, level)
	if err != nil || !found {
		return 0
	}
	intellect := float64(state.Stats[3]) // STAT_INTELLECT = 3
	return (float64(base) + intellect*float64(ratio)) * 100.0
}

// getMeleeCritPct returns the bonus melee crit percentage from Agility and gear rating.
// Mirrors TrinityCore Player::GetMeleeCritFromAgility and Player::GetRatingBonusValue(CR_CRIT_MELEE).
func (s *session) getMeleeCritPct() float64 {
	if s == nil || s.player == nil {
		return 0
	}

	// 1. Agility contribution
	critPct := s.getMeleeCritFromAgility()

	// 2. Melee Crit Rating (CR_CRIT_MELEE = 8) via GetRatingBonusValue.
	critPct += s.ratingBonusValue(CombatRatingCritMelee)
	return critPct
}

// getRangedCritPct returns the bonus ranged crit percentage from Agility and gear rating.
// Mirrors TrinityCore Player::UpdateAllCritPercentages (StatSystem.cpp:668):
// RANGED_CRIT_PERCENTAGE's PCT_MOD is set to GetMeleeCritFromAgility() — the
// same Gt-table value as melee crit, not a separate agility ratio.
func (s *session) getRangedCritPct() float64 {
	if s == nil || s.player == nil {
		return 0
	}

	// 1. Agility contribution for ranged: same Gt-table value as melee crit
	critPct := s.getMeleeCritFromAgility()

	// 2. Ranged Crit Rating (CR_CRIT_RANGED = 9) via GetRatingBonusValue.
	critPct += s.ratingBonusValue(CombatRatingCritRanged)
	return critPct
}

// getMeleeHastePct returns the melee haste percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HASTE_MELEE)
// (Player.cpp:5535) via GetRatingMultiplier (Player.cpp:5518-5532).
func (s *session) getMeleeHastePct() float64 {
	return s.ratingBonusValue(CombatRatingHasteMelee)
}

// getRangedHastePct returns the ranged haste percentage from gear rating.
// Mirrors TrinityCore Player::GetRatingBonusValue(CR_HASTE_RANGED)
// (Player.cpp:5535) via GetRatingMultiplier (Player.cpp:5518-5532).
func (s *session) getRangedHastePct() float64 {
	return s.ratingBonusValue(CombatRatingHasteRanged)
}

// getHastedMeleeSpeed modifies base attack speed by melee haste.
// Mirrors Unit::GetAttackTime (Unit.cpp:8609-8613) over the
// m_modAttackSpeedPct product (Unit::ApplyAttackTimePercentMod,
// Unit.cpp:10847-10864): the gear-rating leg (Player::ApplyRatingMod,
// Player.cpp:5607-5616) divides the interval, while the aura arms multiply
// it by the ApplyAttackTimePercentMod interval factor
// (attackTimeAuraFactor: 100/(100+amount) for haste, (100-amount)/100 for
// slows) — SPELL_AURA_MOD_ATTACKSPEED (9, base attack only, stacking),
// SPELL_AURA_MOD_MELEE_HASTE (138, base+offhand, exclusive-same-effect
// gate), SPELL_AURA_MOD_MELEE_RANGED_HASTE (192, all three attack
// types, stacking), and SPELL_AURA_MELEE_SLOW (193) /
// SPELL_AURA_MOD_SPEED_SLOW_ALL (252) (base+offhand, exclusive-same-effect
// gate vs other 193s, combatSlowLiveAmounts). Folds read the live aura map,
// so apply/merge/remove need no recalc hook; creature targets have no Go
// model (player-only fold, same standing queue as the other aura arms).
func (s *session) getHastedMeleeSpeed(baseSpeed time.Duration, offhand bool) time.Duration {
	divisor := 1.0 + s.getMeleeHastePct()/100.0
	factor := s.attackSpeedAuraFactor(spellAuraModMeleeRangedHaste)
	factor *= s.meleeHaste138Factor()
	factor *= attackTimeAuraFactor(s.combatSlowLiveAmounts())
	if !offhand {
		factor *= s.attackSpeedAuraFactor(spellAuraModAttackSpeed)
	}
	if divisor == 1 && factor == 1 {
		return baseSpeed
	}
	hasted := float64(baseSpeed) / divisor * factor
	if hasted < 0 {
		hasted = 0
	}
	return time.Duration(hasted)
}

// getHastedRangedSpeed modifies base ranged attack speed by ranged haste.
// Same m_modAttackSpeedPct model as getHastedMeleeSpeed: the gear-rating
// leg divides the interval, while the aura arms multiply it by the
// ApplyAttackTimePercentMod interval factor (attackTimeAuraFactor) —
// SPELL_AURA_MOD_RANGED_HASTE (140), SPELL_AURA_HASTE_RANGED (218, same
// handler as 140), SPELL_AURA_MOD_RANGED_AMMO_HASTE (141, player-only in
// C++ too), SPELL_AURA_MOD_MELEE_RANGED_HASTE (192), and
// SPELL_AURA_MELEE_SLOW (193) / SPELL_AURA_MOD_SPEED_SLOW_ALL (252)
// (ranged arm of HandleModCombatSpeedPct, combatSlowLiveAmounts).
// rangedAttackSpeedPct is m_modAttackSpeedPct[RANGED_ATTACK]
// (Object.cpp:2470): the same divisor/factor composition
// getHastedRangedSpeed applies to the swing interval, as a bare
// multiplier for ModSpellCastTime/ModSpellDurationTime.
func (s *session) rangedAttackSpeedPct() float64 {
	divisor := 1.0 + s.getRangedHastePct()/100.0
	factor := s.attackSpeedAuraFactor(spellAuraModRangedHaste)
	factor *= s.attackSpeedAuraFactor(spellAuraHasteRanged)
	factor *= s.attackSpeedAuraFactor(spellAuraRangedAmmoHaste)
	factor *= s.attackSpeedAuraFactor(spellAuraModMeleeRangedHaste)
	factor *= attackTimeAuraFactor(s.combatSlowLiveAmounts())
	return factor / divisor
}

func (s *session) getHastedRangedSpeed(baseSpeed time.Duration) time.Duration {
	divisor := 1.0 + s.getRangedHastePct()/100.0
	factor := s.attackSpeedAuraFactor(spellAuraModRangedHaste)
	factor *= s.attackSpeedAuraFactor(spellAuraHasteRanged)
	factor *= s.attackSpeedAuraFactor(spellAuraRangedAmmoHaste)
	factor *= s.attackSpeedAuraFactor(spellAuraModMeleeRangedHaste)
	factor *= attackTimeAuraFactor(s.combatSlowLiveAmounts())
	if divisor == 1 && factor == 1 {
		return baseSpeed
	}
	hasted := float64(baseSpeed) / divisor * factor
	if hasted < 0 {
		hasted = 0
	}
	return time.Duration(hasted)
}

// swingTimerState remembers the swing interval the combat tick last saw
// so a haste change mid-swing can rescale the remaining time the way
// Unit::ApplyAttackTimePercentMod does (Unit.cpp:10847-10864). base is
// the pristine attack time the interval was computed from; interval is
// the effective (hasted) interval the swing gate used.
type swingTimerState struct {
	base     time.Duration
	interval time.Duration
}

// rescaleSwingTimerOnHasteChange is the timestamp-model twin of
// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864): C++ preserves
// the remaining-time fraction (m_attackTimer / current hasted interval)
// across the modifier change, so a haste gain does not swing
// immediately and a slow does not over-delay. Go recomputes the hasted
// interval from the last-swing stamp each tick, so without this the
// remaining time shifts by the full interval delta instead. oldInterval
// and newInterval are the effective intervals before/after the change;
// last is shifted so the elapsed fraction of the old interval becomes
// the same elapsed fraction of the new one. A timer already past its
// old interval stays ready (remaining 0, C++ timer 0).
func rescaleSwingTimerOnHasteChange(last *time.Time, oldInterval, newInterval time.Duration, now time.Time) {
	if last == nil || last.IsZero() || oldInterval <= 0 || newInterval <= 0 || oldInterval == newInterval {
		return
	}
	elapsed := now.Sub(*last)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed >= oldInterval {
		*last = now.Add(-newInterval)
		return
	}
	*last = now.Add(-time.Duration(float64(newInterval) * float64(elapsed) / float64(oldInterval)))
}

// rescaleSwingTimers rescales each timer in lasts against the stored
// interval when the base is unchanged and the interval moved, then
// records the current pair. A base change (weapon swap) skips the
// rescale — C++ does not run ApplyAttackTimePercentMod there — and only
// re-seats the stored pair. Timers sharing one interval rescale
// together against the single stored interval; arms whose intervals
// diverge (aura 9 scales BASE_ATTACK only) carry separate states.
func (st *swingTimerState) rescaleSwingTimers(lasts []*time.Time, base, interval time.Duration, now time.Time) {
	if st.interval != 0 && st.base == base && st.interval != interval {
		for _, last := range lasts {
			rescaleSwingTimerOnHasteChange(last, st.interval, interval, now)
		}
	}
	st.base, st.interval = base, interval
}

// Mirrors TrinityCore Player::UpdateExpertise (StatSystem.cpp:872-897):
// rating converted to points plus the SPELL_AURA_MOD_EXPERTISE (120) fold,
// each aura effect gated by SpellInfo::IsItemFitToSpellRequirements on the
// weapon for that attack type (playerAuraModifierWeaponFit — the
// CheckAttackFitToAuraRequirement arm, Player.cpp:7945-7954), clamped at 0.
// C++ returns early for RANGED_ATTACK without updating any field, so the
// ranged leg is 0 (matching GetExpertiseDodgeOrParryReduction's default arm).
func (s *session) getExpertise(ctx context.Context, attackType protocol.WeaponAttackType) float64 {
	if s == nil || s.player == nil || attackType == protocol.RangedAttack {
		return 0
	}
	// StatSystem.cpp:877 truncates the rating bonus to int32 before the aura
	// sum; the stored field is uint32, so the total stays integral and the
	// /4.0 reduction below matches GetExpertiseDodgeOrParryReduction exactly.
	expertise := float32(int32(s.ratingBonusValue(CombatRatingExpertise)))
	expertise += s.playerAuraModifierWeaponFit(ctx, spellAuraModExpertise, attackType)
	if expertise < 0 {
		return 0
	}
	return float64(expertise)
}

// getExpertiseDodgeParryReductionPct returns the percentage reduction to defender dodge and parry chances
// for an attack type. Each 1.0 point of expertise skill reduces target dodge and parry chance by 0.25% (25 basis points).
// Mirrors TrinityCore Player::GetExpertiseDodgeOrParryReduction (Player.cpp:5540):
// BASE_ATTACK reads PLAYER_EXPERTISE, OFF_ATTACK reads PLAYER_OFFHAND_EXPERTISE,
// anything else (ranged) returns 0.
func (s *session) getExpertiseDodgeParryReductionPct(ctx context.Context, attackType protocol.WeaponAttackType) float64 {
	return s.getExpertise(ctx, attackType) * 0.25
}

// getArmorPenPct returns the armor penetration percentage (0.0 to 100.0%):
// the gear-rating bonus plus the SPELL_AURA_MOD_ARMOR_PENETRATION_PCT (280)
// aura fold. Mirrors Unit::CalcArmorReducedDamage (Unit.cpp:1655-1675):
// arpPct = GetRatingBonusValue(CR_ARMOR_PENETRATION) +
// GetTotalAuraModifier(280, aura's spell fits the weapon used for the
// attack — IsItemFitToSpellRequirements), clamped to [0, 100].
func (s *session) getArmorPenPct(ctx context.Context, attType protocol.WeaponAttackType) float64 {
	if s == nil || s.player == nil {
		return 0
	}
	ratingPct := s.ratingBonusValue(CombatRatingArmorPenetration)
	var auraPct float64
	for _, amt := range s.damageDoneAuraAmounts(ctx, spellAuraModArmorPenetrationPct, 0, attType) {
		auraPct += float64(amt)
	}
	arpPct := ratingPct + auraPct
	if arpPct < 0 {
		arpPct = 0
	}
	if arpPct > 100.0 {
		arpPct = 100.0
	}
	return arpPct
}
