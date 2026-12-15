package world

import (
	"math"
)

// Combat rating indices in Player.CombatRatings matching TrinityCore:
// CR_CRIT_TAKEN_MELEE = 14
// CR_CRIT_TAKEN_RANGED = 15
// CR_CRIT_TAKEN_SPELL = 16
const (
	CombatRatingCritTakenMelee  uint8 = 14
	CombatRatingCritTakenRanged uint8 = 15
	CombatRatingCritTakenSpell  uint8 = 16
)

// resilienceRatingPerPct stores the exact resilience rating required per 1.0% crit reduction
// for player levels 1 through 80, matching gtCombatRatings.dbc record entries (cr=14).
// TrinityCore: GtCombatRatingsEntry const* Rating = sGtCombatRatingsStore.LookupEntry(cr*100 + level - 1);
var resilienceRatingPerPct = [80]float32{
	14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375,
	14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375,
	14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375, 14.375,
	14.375, 14.375, 14.375, 14.375, 14.927885, 15.48077, 16.033655, 16.586538, 17.139423, 17.692308,
	18.245193, 18.798079, 19.350962, 19.903847, 20.456732, 21.009617, 21.5625, 22.115387, 22.668272, 23.221157,
	23.77404, 24.326925, 24.879808, 25.432693, 25.985579, 26.538464, 27.091347, 27.644234, 28.197117, 28.750002,
	29.841774, 31.019739, 32.294521, 33.678574, 35.186569, 36.835941, 38.647545, 40.646553, 42.86364, 45.336544,
	48.779964, 52.484921, 56.471275, 60.76041, 65.375305, 70.340721, 75.683273, 81.431602, 87.616531, 94.271225,
}

// getResilienceStats calculates:
// 1. critChanceReduction (%): reduces critical strike chance against the defender.
// 2. critDamageReduction (%): reduces critical strike damage taken by min(resilience% * 2.2, 33.0)%.
// 3. damageReduction (%): reduces all damage taken from players by min(resilience% * 2.0, 100.0)%.
// Reference: TrinityCore Unit.cpp:12357-12395, Unit.h:965-977.
func getResilienceStats(level uint8, rating uint32) (critChanceReduction float32, critDamageReduction float32, damageReduction float32) {
	if rating == 0 || level == 0 {
		return 0, 0, 0
	}
	lvlIdx := int(level) - 1
	if lvlIdx < 0 {
		lvlIdx = 0
	} else if lvlIdx >= len(resilienceRatingPerPct) {
		lvlIdx = len(resilienceRatingPerPct) - 1
	}

	scale := resilienceRatingPerPct[lvlIdx]
	if scale <= 0 {
		return 0, 0, 0
	}

	resiliencePct := float32(rating) / scale

	// 1. Crit chance reduction: resiliencePct %
	critChanceReduction = resiliencePct

	// 2. Crit damage reduction: min(resiliencePct * 2.2, 33.0)% (capped at 33.0% in 3.3.5)
	critDamageReduction = resiliencePct * 2.2
	if critDamageReduction > 33.0 {
		critDamageReduction = 33.0
	}

	// 3. All damage reduction: min(resiliencePct * 2.0, 100.0)%
	damageReduction = resiliencePct * 2.0
	if damageReduction > 100.0 {
		damageReduction = 100.0
	}

	return critChanceReduction, critDamageReduction, damageReduction
}

// getCombatRatingReduction mirrors Unit::GetCombatRatingReduction
// (Unit.cpp:12546-12557): a player reads its own rating bonus
// (Player::GetRatingBonusValue, Player.cpp:5535-5538). Like the other
// rating readers it is DBC-backed (gtCombatRatings.dbc +
// gtOCTClassCombatRatingScalar.dbc) and reads 0 while those DBCs do not
// ship; the ApplyResilience arms below deliberately keep the DBC-free
// getResilienceStats source instead.
func (s *session) getCombatRatingReduction(cr uint8) float64 {
	if s == nil || s.player == nil {
		return 0
	}
	return s.ratingBonusValue(cr)
}

// getCombatRatingReductionForCreature mirrors the pet arm of
// Unit::GetCombatRatingReduction (Unit.cpp:12548-12553): only a PET
// (IsPet, UNIT_MASK_PET — hunter/warlock/DK pets, not guardians, temp
// summons, totems or charmed creatures) reads its owner's rating bonus
// (charm resolves to the pre-charm owner, the UNIT_FIELD_SUMMONEDBY
// convention used by ownerPlayerSessionOfMotion); every other creature
// reads 0. This is narrower than ApplyResilience's victim resolution,
// which takes any player-owned creature.
func (s *session) getCombatRatingReductionForCreature(guid uint64, cr uint8) float64 {
	if s == nil || s.server == nil {
		return 0
	}
	if !motionIsPet(s.findCreatureMotion(guid)) {
		return 0
	}
	if owner := s.playerOwnerSessionOfCreature(guid); owner != nil {
		return owner.ratingBonusValue(cr)
	}
	return 0
}

// spellCritDamageReductionForCreatureMotion is the live-source twin of
// the pet arm above for the direct GetSpellCritDamageReduction callers
// (mana drain/burn, Unit.h:972): a pet victim takes its owner player's
// reduction sourced from getResilienceStats (the DBC-free curve, as in
// spellCritDamageReductionAmount); non-pets read 0.
func (srv *Server) spellCritDamageReductionForCreatureMotion(motion *creatureMotion, damage uint32) uint32 {
	if srv == nil || !motionIsPet(motion) {
		return 0
	}
	return srv.ownerPlayerSessionOfMotion(motion).spellCritDamageReductionAmount(damage)
}

// combatRatingDamageReduction mirrors Unit::GetCombatRatingDamageReduction
// (Unit.cpp:12558-12563): min(reduction*rate, cap), then CalculatePct
// (truncating for uint32). reduction is the Unit::GetCombatRatingReduction
// value (a percent); the Unit.h wrappers (965-977) fix the pairs:
// crit-damage (2.2, 33), flat damage (2.0, 100).
func combatRatingDamageReduction(reduction float64, rate, cap float32, damage uint32) uint32 {
	if damage == 0 {
		return 0
	}
	pct := float32(reduction) * rate
	if pct > cap {
		pct = cap
	}
	if pct <= 0 {
		return 0
	}
	// CalculatePct (Util.h:66-69) is float32 throughout: the base
	// converts to float32, multiply/divide in float32, truncate to
	// uint32. float64 here differed by 1 near integer boundaries.
	return uint32(float32(damage) * pct / 100.0)
}

// getCombatRatingDamageReduction mirrors Unit::GetCombatRatingDamageReduction
// (Unit.cpp:12558-12563) for this session: min(GetCombatRatingReduction(cr)
// * rate, cap), then CalculatePct via combatRatingDamageReduction. The
// Unit.h:965-977 wrappers fix the pairs: crit-damage (2.2, 33), flat
// damage (2.0, 100). The reduction is sourced from getResilienceStats,
// the DBC-free resilience curve — it deliberately does NOT call
// getCombatRatingReduction above, which is DBC-backed and reads 0 while
// gtCombatRatings.dbc does not ship; routing the live mana-drain legs
// through it would silently zero them. The two sources converge once the
// DBC ships (see the getResilienceStats note).
func (s *session) getCombatRatingDamageReduction(cr uint8, rate, cap float32, damage uint32) uint32 {
	if s == nil || s.player == nil || damage == 0 {
		return 0
	}
	if int(cr) >= len(s.player.CombatRatings) {
		return 0
	}
	rating := s.player.CombatRatings[cr]
	if rating == 0 || s.player.Level == 0 {
		return 0
	}
	reduction, _, _ := getResilienceStats(s.player.Level, rating)
	return combatRatingDamageReduction(float64(reduction), rate, cap, damage)
}

// spellCritDamageReductionAmount mirrors Unit::GetSpellCritDamageReduction
// (Unit.h:972) — GetCombatRatingDamageReduction(CR_CRIT_TAKEN_SPELL, 2.2,
// 33, damage) — for this session's ratings, sourced from
// getResilienceStats (the DBC-free resilience curve) so mana drains keep
// their reduction while gtCombatRatings.dbc does not ship; the
// ratingBonusValue twin above reads 0 without it.
func (s *session) spellCritDamageReductionAmount(damage uint32) uint32 {
	return s.getCombatRatingDamageReduction(CombatRatingCritTakenSpell, 2.2, 33, damage)
}

// applyResilienceToMeleeCritChance reduces melee/ranged crit chance against this session (in basis points, 100 bp = 1.0%).
// Reference: TrinityCore Unit::ApplyResilience (Unit.cpp:12361 / 12372).
// The full reduction subtracts with no clamp here — C++ clamps only the
// final crit chance (Unit.cpp:2898, :7213). Callers that need the
// reduction compute it as base-minus-result; callers that use the result
// as a chance clamp at the end of their own fold.
func (s *session) applyResilienceToMeleeCritChance(attackerIsPlayer bool, cr uint8, critChanceBP *int32) {
	// No <= 0 early return: Unit::ApplyResilience (Unit.cpp:12361-12395)
	// subtracts the full reduction from the float chance unconditionally,
	// even when done+flats already went negative; the caller's final
	// max(chance, 0) is the only clamp.
	if !attackerIsPlayer || s == nil || s.player == nil || critChanceBP == nil {
		return
	}
	if int(cr) >= len(s.player.CombatRatings) {
		return
	}
	rating := s.player.CombatRatings[cr]
	if rating == 0 {
		return
	}
	critRed, _, _ := getResilienceStats(s.player.Level, rating)
	reductionBP := int32(math.Round(float64(critRed * 100.0)))
	*critChanceBP -= reductionBP
}

// resilienceCritReductionPct is the float crit-chance reduction (percent
// points) this session's resilience rating grants against an attacker who
// can apply resilience: the *crit -= Get*CritChanceReduction() arm of
// Unit::ApplyResilience (Unit.cpp:12361-12395). C++ subtracts the float
// reduction with no basis-point rounding and no <= 0 early return, so the
// spell-crit paths use this directly instead of the basis-point twin
// above; the melee outcome table keeps the BP form for its int32 fold.
func (s *session) resilienceCritReductionPct(cr uint8) float64 {
	if s == nil || s.player == nil || int(cr) >= len(s.player.CombatRatings) {
		return 0
	}
	rating := s.player.CombatRatings[cr]
	if rating == 0 {
		return 0
	}
	critRed, _, _ := getResilienceStats(s.player.Level, rating)
	return float64(critRed)
}

// resilienceCritReductionPctForCreatureVictim mirrors the victim resolution
// of Unit::ApplyResilience (Unit.cpp:12342-12350) for a creature victim: a
// non-player vehicle victim takes no resilience at all (the early return
// fires before the owner lookup); otherwise the owner player's rating
// carries the reduction (wild creatures resolve to nil and skip it). Charm
// does not change the owner field (ownerPlayerSessionOfMotion).
func (srv *Server) resilienceCritReductionPctForCreatureVictim(victimKey creatureAuraKey, cr uint8) float64 {
	if srv == nil || victimKey.GUID == 0 {
		return 0
	}
	motion := srv.findCreatureMotion(victimKey.Map, victimKey.InstanceID, victimKey.GUID)
	if motion == nil || !srv.creatureVictimTakesResilience(motion) {
		return 0
	}
	return srv.ownerPlayerSessionOfMotion(motion).resilienceCritReductionPct(cr)
}

// applyResilienceToDamage reduces player damage dealt to this session according to TrinityCore Unit::ApplyResilience.
// Reference: TrinityCore Unit.cpp:12363-12368, 12374-12379, 12385-12390.
func (s *session) applyResilienceToDamage(attackerIsPlayer bool, damage *uint32, isCrit bool, cr uint8) {
	if !attackerIsPlayer || s == nil || s.player == nil || damage == nil || *damage == 0 {
		return
	}
	if int(cr) >= len(s.player.CombatRatings) {
		return
	}
	rating := s.player.CombatRatings[cr]
	if rating == 0 {
		return
	}
	reduction, _, _ := getResilienceStats(s.player.Level, rating)

	// ApplyResilience subtracts sequentially on the int32 damage, each
	// leg truncating via CalculatePct (Unit.cpp:12363-12390): crit-damage
	// (2.2, cap 33) first when crit, then flat (2.0, cap 100) on the
	// remainder. No rounding, no minimum — a capped hit can reach 0.
	if isCrit {
		*damage -= combatRatingDamageReduction(float64(reduction), 2.2, 33, *damage)
	}
	*damage -= combatRatingDamageReduction(float64(reduction), 2.0, 100, *damage)
}

// ownerPlayerSessionOfMotion resolves the player session that owns the given
// creature motion, or nil. Mirrors the C++ owner lookups behind
// Unit::CanApplyResilience (Unit.cpp:12333, GetOwnerGUID().IsPlayer()) and the
// victim side of Unit::ApplyResilience (Unit.cpp:12342-12350): charm does not
// change the C++ owner field (UNIT_FIELD_SUMMONEDBY), so a charmed unit
// resolves to its pre-charm owner, and a creature charmer resolves to nil
// (its GUID is no player GUID).
func (srv *Server) ownerPlayerSessionOfMotion(motion *creatureMotion) *session {
	if srv == nil || motion == nil {
		return nil
	}
	ownerGUID := motion.OwnerGUID
	if motion.Charmed {
		ownerGUID = motion.CharmOwnerGUID
	}
	if ownerGUID == 0 {
		return nil
	}
	return srv.findSessionByGUID(ownerGUID)
}

// playerOwnerSessionOfCreature resolves the player session that owns the
// creature with the given GUID, or nil for wild creatures. Backs both the
// caster-side Unit::CanApplyResilience gate and the victim-side pet arm of
// Unit::GetCombatRatingReduction (Unit.cpp:12548-12553). Charm does not
// change the C++ owner field (UNIT_FIELD_SUMMONEDBY), so a charmed unit
// resolves to its pre-charm owner.
func (s *session) playerOwnerSessionOfCreature(guid uint64) *session {
	if s == nil || s.server == nil || guid == 0 {
		return nil
	}
	return s.server.ownerPlayerSessionOfMotion(s.findCreatureMotion(guid))
}

// casterCanApplyResilience mirrors Unit::CanApplyResilience (Unit.cpp:12333)
// with the Player override (Player.h:1628): a player caster always applies
// resilience — the override short-circuits the Unit arm, so a player on a
// multi-passenger mount (IsVehicle in C++) still applies it. A creature
// caster applies it only when owned by a player (pets, guardians, totems)
// and not a vehicle. Charm does not change the C++ owner field
// (UNIT_FIELD_SUMMONEDBY), so a charmed unit resolves to its pre-charm owner.
func (s *session) casterCanApplyResilience(casterGUID uint64) bool {
	if s == nil || s.server == nil || casterGUID == 0 {
		return false
	}
	// C++ GetOwnerGUID().IsPlayer() / the Player override are GUID-type
	// tests, not session-resolvability tests: an offline player caster
	// still applies resilience (rating reads resolve the session later).
	if procActorIsPlayerGUID(casterGUID) {
		return true
	}
	return s.server.creatureCasterCanApplyResilience(s.findCreatureMotion(casterGUID))
}

// creatureCasterCanApplyResilience mirrors the creature arm of
// Unit::CanApplyResilience (Unit.cpp:12333): !IsVehicle() &&
// GetOwnerGUID().IsPlayer(). IsVehicle() is the UNIT_MASK_VEHICLE bit, set by
// Unit::CreateVehicleKit (Unit.cpp:12055) and cleared by
// Unit::RemoveVehicleKit (Unit.cpp:12070); Go's twin is the vehicle-kit
// registry (vehicle.go), so a motion with a live kit is a vehicle. Charm
// does not change the C++ owner field (UNIT_FIELD_SUMMONEDBY), so a charmed
// unit resolves to its pre-charm owner via ownerPlayerSessionOfMotion.
func (srv *Server) creatureCasterCanApplyResilience(motion *creatureMotion) bool {
	if srv == nil || motion == nil {
		return false
	}
	// IsPlayer() on the owner GUID is a type test (ObjectGuid::IsPlayer):
	// a pet whose owner is offline or not yet world-ready still applies
	// resilience in C++; only the rating application needs the session.
	ownerGUID := motion.OwnerGUID
	if motion.Charmed {
		ownerGUID = motion.CharmOwnerGUID
	}
	if !procActorIsPlayerGUID(ownerGUID) {
		return false
	}
	return srv.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID) == nil
}

// creatureVictimTakesResilience mirrors the victim gate of
// Unit::ApplyResilience (Unit.cpp:12342-12350): a non-player vehicle victim
// takes no resilience at all — the early return fires before the owner
// lookup. Player victims are exempt: a player on a multi-passenger mount
// counts as a vehicle in C++ but still takes resilience.
func (srv *Server) creatureVictimTakesResilience(motion *creatureMotion) bool {
	if srv == nil || motion == nil {
		return true
	}
	return srv.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID) == nil
}
