package world

import (
	"math"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	spellAuraIncreaseSpeed            uint32 = 31
	spellAuraIncreaseMountedSpeed     uint32 = 32
	spellAuraDecreaseSpeed            uint32 = 33
	spellAuraIncreaseSwimSpeed        uint32 = 58
	spellAuraModSpeedAlways           uint32 = 129 // SPELL_AURA_MOD_SPEED_ALWAYS (SpellAuraDefines.h:209)
	spellAuraMountedSpeedAlways       uint32 = 130
	spellAuraMountedSpeedNotStack     uint32 = 172
	spellAuraModSpeedNotStack         uint32 = 171 // SPELL_AURA_MOD_SPEED_NOT_STACK (SpellAuraDefines.h:251)
	spellAuraUseNormalMovementSpeed   uint32 = 191
	spellAuraIncreaseVehicleFlight    uint32 = 206
	spellAuraMountedFlightSpeed       uint32 = 207
	spellAuraIncreaseFlightSpeed      uint32 = 208
	spellAuraMountedFlightSpeedAlways uint32 = 209
	spellAuraVehicleSpeedAlways       uint32 = 210
	spellAuraFlightSpeedNotStack      uint32 = 211
	spellAuraMinimumSpeed             uint32 = 305
)

func (s *session) maxPositiveAuraModifier(auraType uint32) int32 {
	maxValue := int32(0)
	for _, amount := range s.auraTypeModifiers(auraType) {
		if amount > maxValue {
			maxValue = amount
		}
	}
	return maxValue
}

func (s *session) maxNegativeAuraModifier(auraType uint32) int32 {
	minValue := int32(0)
	for _, amount := range s.auraTypeModifiers(auraType) {
		if amount < minValue {
			minValue = amount
		}
	}
	return minValue
}

func (s *session) totalAuraModifier(auraType uint32) int32 {
	var total int32
	for _, amount := range s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesFiltered(auraType, nil)) {
		total += amount
	}
	return total
}

// auraModifierCandidate is one per-effect aura amount feeding the total and
// multiplier folds, carrying the owning spell ID so the Same Effect Stack
// Rule can gate the fold. Candidates are appended in aura apply order
// (loadedAuras is Slot-sorted), so first-wins tie-breaking matches C++'s
// strict-< walk over the aura-effect list.
type auraModifierCandidate struct {
	spellID uint32
	amount  int32
}

// auraModifierCandidatesFiltered resolves per-effect aura amounts exactly like
// auraTypeModifiersFiltered but keeps the owning spell ID and apply order on
// each candidate.
func (s *session) auraModifierCandidatesFiltered(auraType uint32, match func(miscValue int32) bool) []auraModifierCandidate {
	if s == nil {
		return nil
	}
	result := make([]auraModifierCandidate, 0)
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		matched := false
		usedStoredAmount := false
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != auraType || aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if match != nil && !match(effect.MiscValue) {
						continue
					}
					amount := aura.Amounts[index]
					if amount == 0 && aura.AuraType == auraType && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
						amount = int32(aura.Amount)
						usedStoredAmount = true
					}
					if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
						amount = effect.BasePoints
					}
					result = append(result, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
					matched = true
				}
			}
		}
		if !matched && aura.AuraType == auraType && (match == nil || match(aura.MiscValue)) {
			amount := int32(aura.Amount)
			if amount == 0 {
				for _, storedAmount := range aura.Amounts {
					if storedAmount != 0 {
						amount = storedAmount
						break
					}
				}
			}
			result = append(result, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
		}
	}
	return result
}

// gatedAuraModifierAmounts applies the Same Effect Stack Rule
// (SpellMgr::AddSameEffectStackRuleSpellGroups, SpellMgr.cpp:404) to a
// candidate list, mirroring the predicate forms of
// Unit::GetTotalAuraModifier / Unit::GetTotalAuraMultiplier
// (Unit.cpp:4831-4883): candidates whose spell sits in an
// EXCLUSIVE_SAME_EFFECT group for the aura type contribute only the group's
// highest-|amount| (first applied wins ties, matching C++'s strict->
// comparison walk over the aura-effect list); ungrouped candidates all apply.
// Without group data every candidate applies, which is the pre-existing
// behavior. The GetMaxPositive/Negative folds intentionally do NOT gate —
// C++ takes the max/min over all amounts with no stack-rule arm.
func (s *session) gatedAuraModifierAmounts(auraType uint32, cands []auraModifierCandidate) []int32 {
	amounts := make([]int32, 0, len(cands))
	if s == nil || s.server == nil {
		for _, c := range cands {
			amounts = append(amounts, c.amount)
		}
		return amounts
	}
	winner := make(map[uint32]int)
	for i, c := range cands {
		group := s.server.petAuraStackGroup(c.spellID, auraType)
		if group == 0 {
			amounts = append(amounts, c.amount)
			continue
		}
		if w, ok := winner[group]; !ok || absAuraAmount(c.amount) > absAuraAmount(cands[w].amount) {
			winner[group] = i
		}
	}
	for _, i := range winner {
		amounts = append(amounts, cands[i].amount)
	}
	return amounts
}

func (s *session) auraTypeModifiers(auraType uint32) []int32 {
	if s == nil {
		return nil
	}
	result := make([]int32, 0)
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		matched := false
		usedStoredAmount := false
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != auraType || aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					amount := aura.Amounts[index]
					if amount == 0 && aura.AuraType == auraType && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
						amount = int32(aura.Amount)
						usedStoredAmount = true
					}
					if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
						amount = effect.BasePoints
					}
					result = append(result, amount)
					matched = true
				}
			}
		}
		if !matched && aura.AuraType == auraType {
			amount := int32(aura.Amount)
			if amount == 0 {
				for _, storedAmount := range aura.Amounts {
					if storedAmount != 0 {
						amount = storedAmount
						break
					}
				}
			}
			result = append(result, amount)
		}
	}
	return result
}

// auraModifierCandidatesByMiscMask resolves per-effect aura amounts exactly
// like auraTypeModifiersByMiscMask (including its extra stored-amount
// substitution guard on the aura's own MiscValue) but keeps the owning spell
// ID and apply order on each candidate.
func (s *session) auraModifierCandidatesByMiscMask(auraType, miscMask uint32) []auraModifierCandidate {
	if s == nil || miscMask == 0 {
		return nil
	}
	result := make([]auraModifierCandidate, 0)
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		matched := false
		usedStoredAmount := false
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != auraType || aura.EffectMask&(1<<uint(index)) == 0 || uint32(effect.MiscValue)&miscMask == 0 {
						continue
					}
					amount := aura.Amounts[index]
					if amount == 0 && aura.AuraType == auraType && uint32(aura.MiscValue)&miscMask != 0 && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
						amount = int32(aura.Amount)
						usedStoredAmount = true
					}
					if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
						amount = effect.BasePoints
					}
					result = append(result, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
					matched = true
				}
			}
		}
		if !matched && aura.AuraType == auraType && uint32(aura.MiscValue)&miscMask != 0 {
			amount := int32(aura.Amount)
			if amount == 0 {
				for _, storedAmount := range aura.Amounts {
					if storedAmount != 0 {
						amount = storedAmount
						break
					}
				}
			}
			result = append(result, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
		}
	}
	return result
}

// gatedAuraModifierAmountsByMiscMask mirrors
// Unit::GetTotalAuraModifierByMiscMask / GetTotalAuraMultiplierByMiscMask
// (Unit.cpp:4937-4956): the same-effect-gated amounts of the aura type whose
// effect MiscValue overlaps miscMask. Every caller is a C++ Total-variant
// twin (resist, power cost, damage/healing taken/done, AoE avoidance), so the
// gate lives here rather than at each site.
func (s *session) gatedAuraModifierAmountsByMiscMask(auraType, miscMask uint32) []int32 {
	return s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesByMiscMask(auraType, miscMask))
}

func (s *session) auraTypeModifiersByMiscMask(auraType, miscMask uint32) []int32 {
	return s.gatedAuraModifierAmountsByMiscMask(auraType, miscMask)
}

func (s *session) auraMultiplier(auraType uint32) float32 {
	multiplier := float32(1)
	for _, amount := range s.gatedAuraModifierAmounts(auraType, s.auraModifierCandidatesFiltered(auraType, nil)) {
		multiplier *= 1 + float32(amount)/100
	}
	return multiplier
}

// Mounted run speed mirrors Unit::UpdateSpeed's MOVE_RUN mounted branch (Unit.cpp:8678-8694):
// max-positive 32 main mod, total-multiplier 130 stack, max-positive 172 non-stack, speed = max(stack, nonstack)
// with the main mod applied as AddPct — verified equal here. C++ gates on IsMounted() (Unit.h:932,
// UNIT_FLAG_MOUNT); this gate additionally treats MountDisplayID != 0 as mounted, so Go's display-only
// mounts (taxi legs, .modify mount) take the mounted formula where C++ would see the flag unset.
func (s *session) mountedRunSpeed() float32 {
	// A .modify speed override shadows the aura computation while active,
	// mirroring m_speed_rate (Unit::GetSpeed, Unit.cpp:8811) — including
	// a stored 0, which is an active speed-0 override (Unit.cpp:8823).
	if ov, known := s.gmSpeedOverride(moveTypeRun); known {
		return ov
	}
	main := s.maxPositiveAuraModifier(spellAuraIncreaseSpeed)
	stack := s.auraMultiplier(129)
	nonStack := float32(1) + float32(s.maxPositiveAuraModifier(spellAuraModSpeedNotStack))/100
	if s.hasAuraType(spellAuraMounted) || s.player != nil && s.player.MountDisplayID != 0 {
		main = s.maxPositiveAuraModifier(spellAuraIncreaseMountedSpeed)
		stack = s.auraMultiplier(spellAuraMountedSpeedAlways)
		nonStack = float32(1) + float32(s.maxPositiveAuraModifier(spellAuraMountedSpeedNotStack))/100
	}
	multiplier := float32(math.Max(float64(stack), float64(nonStack)))
	if main != 0 {
		multiplier *= 1 + float32(main)/100
	}
	return s.adjustMovementSpeed(7, 7*multiplier, true) * s.moveSpeedRateConfig()
}

// Mounted flight speed mirrors Unit::UpdateSpeed's MOVE_FLIGHT mounted branch (Unit.cpp:8714-8722):
// max-positive 207 main, total-multiplier 209 stack, max-positive 211 non-stack — verified equal here,
// as is the unmounted total-of-208 + total-of-206 arm below it. The
// GetVehicleBase()->UpdateSpeed(MOVE_FLIGHT) propagation rides
// sendRuntimeMovementUpdates; the creature vehicle-flight fold is
// creatureFlightSpeedRate.
// the 191 normalization snare/daze immune-mask skip is vacuous for players.
func (s *session) mountedFlightSpeed() float32 {
	// A .modify speed override shadows the aura computation while active,
	// mirroring m_speed_rate (Unit::GetSpeed, Unit.cpp:8811) — including
	// a stored 0, which is an active speed-0 override (Unit.cpp:8823).
	if ov, known := s.gmSpeedOverride(moveTypeFlight); known {
		return ov
	}
	main := s.totalAuraModifier(spellAuraIncreaseFlightSpeed) + s.totalAuraModifier(spellAuraIncreaseVehicleFlight)
	stack, nonStack := float32(1), float32(1)
	if s.hasAuraType(spellAuraMounted) || s.player != nil && s.player.MountDisplayID != 0 {
		main = s.maxPositiveAuraModifier(spellAuraMountedFlightSpeed)
		stack = s.auraMultiplier(spellAuraMountedFlightSpeedAlways)
	}
	nonStack += float32(s.maxPositiveAuraModifier(spellAuraFlightSpeedNotStack)) / 100
	multiplier := float32(math.Max(float64(stack), float64(nonStack)))
	if main != 0 {
		multiplier *= 1 + float32(main)/100
	}
	return s.adjustMovementSpeed(7, 7*multiplier, true) * s.moveSpeedRateConfig()
}

// adjustMovementSpeed mirrors the tail of Unit::UpdateSpeed
// (Unit.cpp:8756-8808) for one move type: the
// SPELL_AURA_USE_NORMAL_MOVEMENT_SPEED normalization applies only to
// RUN/SWIM/FLIGHT (the back-speed arms skip it, Unit.cpp:8718-8723), then
// the strongest slow, then the minimum-speed floor. C++ floors the speed
// RATE (min_speed = baseMinSpeed * minSpeedMod/100, baseMinSpeed = 1.0 for
// players — Unit.cpp:8797-8806), so the absolute floor scales with the
// type's base speed; and Unit::SetSpeedRate (Unit.cpp:8821-8824) clamps a
// negative rate to 0.
func (s *session) adjustMovementSpeed(base, speed float32, normalize bool) float32 {
	if normalize {
		if normalization := float32(s.maxPositiveAuraModifier(spellAuraUseNormalMovementSpeed)); normalization > 0 && speed > normalization {
			speed = normalization
		}
	}
	speed *= 1 + float32(s.maxNegativeAuraModifier(spellAuraDecreaseSpeed))/100
	if minimum := float32(s.maxPositiveAuraModifier(spellAuraMinimumSpeed)) / 100 * base; speed < minimum {
		speed = minimum
	}
	if speed < 0 {
		speed = 0
	}
	return speed
}

func ResolveMovementSpeed(speed float32, slowPercent, minimumPercent int32) float32 {
	speed *= 1 + float32(slowPercent)/100
	if minimum := float32(minimumPercent) / 100; speed < minimum {
		return minimum
	}
	return speed
}

func (s *session) movementSpeeds() [9]float32 {
	const walk, runBack, swim, swimBack, flightBack = float32(2.5), float32(4.5), float32(4.722222), float32(2.5), float32(4.5)
	swimSpeed := swim * (1 + float32(s.maxPositiveAuraModifier(spellAuraIncreaseSwimSpeed))/100)
	// UnitMoveType order (Unit.h:262): walk, run, runBack, swim, swimBack,
	// turnRate, flight, flightBack, pitchRate. (Previously flight/flightBack
	// sat at 5/6 with turnRate at 7 — misordered vs the client's parse.)
	speeds := [9]float32{
		walk,                // MOVE_WALK
		s.mountedRunSpeed(), // MOVE_RUN
		s.adjustMovementSpeed(runBack, runBack, false),   // MOVE_RUN_BACK
		s.adjustMovementSpeed(swim, swimSpeed, true),     // MOVE_SWIM
		s.adjustMovementSpeed(swimBack, swimBack, false), // MOVE_SWIM_BACK
		3.141594,               // MOVE_TURN_RATE
		s.mountedFlightSpeed(), // MOVE_FLIGHT
		s.adjustMovementSpeed(flightBack, flightBack, false), // MOVE_FLIGHT_BACK
		3.14, // MOVE_PITCH_RATE
	}
	// .modify speed overrides shadow the aura-derived values while active
	// (Unit::GetSpeed = m_speed_rate * base, Unit.cpp:8811) — including a
	// stored 0, which is an active speed-0 override (Unit.cpp:8823), not
	// an unset slot.
	for mtype := 0; mtype < len(speeds); mtype++ {
		if ov, known := s.gmSpeedOverride(mtype); known {
			speeds[mtype] = ov
		} else if mtype != moveTypeRun && mtype != moveTypeFlight {
			// Rate.MoveSpeed scales playerBaseMoveSpeed (World.cpp:603);
			// RUN/FLIGHT already scaled in mountedRun/FlightSpeed.
			speeds[mtype] *= s.moveSpeedRateConfig()
		}
	}
	return speeds
}

// attackPowerAuraMultiplier is the UNIT_MOD_ATTACK_POWER TOTAL_PCT
// group value: AuraEffect::HandleAuraModAttackPowerPercent
// (SpellAuraEffects.cpp:4088-4103) multiplies it on the apply leg via
// Unit::ApplyStatPctModifier (Unit.cpp:9237) with NO same-effect
// gate, so grouped 166s all multiply while co-active (the remove
// leg's gated rebuild is stateful and stays a documented recompute
// delta). The ranged twin (167, :4105-4123) is identical.
func (s *session) attackPowerAuraMultiplier() float32 {
	return ResolveAuraPercentMultiplier(s.auraTypeModifiers(spellAuraAttackPowerPercent))
}

func (s *session) rangedAttackPowerAuraMultiplier() float32 {
	// CLASSMASK_WAND_USERS (priest/mage/warlock): the 167 handler
	// early-returns (SpellAuraEffects.cpp:4105-4119), so the ranged
	// multiplier field never moves for them either.
	if s != nil && s.player != nil {
		if class := s.player.Class; class == 5 || class == 8 || class == 9 {
			return 1
		}
	}
	return ResolveAuraPercentMultiplier(s.auraTypeModifiers(spellAuraRangedAttackPowerPercent))
}

// rawAuraModifierSum is the ungated flat sum for the
// HandleStatFlatModifier TOTAL_VALUE handlers (aura 99/124 attack
// power, SpellAuraEffects.cpp:4065-4087): every live effect adds,
// grouped or not — unlike the GetTotalAuraModifier readers
// (playerAuraModifier), which gate.
func (s *session) rawAuraModifierSum(auraType uint32) float32 {
	var total float32
	for _, amount := range s.auraTypeModifiers(auraType) {
		total += float32(amount)
	}
	return total
}

func (s *session) damageDoneAuraMultiplier(school uint8) float32 {
	if school >= 7 {
		return 1
	}
	return ResolveAuraPercentMultiplier(s.gatedAuraModifierAmountsByMiscMask(spellAuraDamagePercentDone, 1<<school))
}

func ResolveCastSpeedMultiplier(amounts []int32) float32 {
	multiplier := float32(1)
	for _, amount := range amounts {
		if amount > 0 {
			multiplier /= 1 + float32(amount)/100
		} else if amount < 0 {
			multiplier *= 1 - float32(amount)/100
		}
	}
	return multiplier
}

func ResolveAuraPercentMultiplier(amounts []int32) float32 {
	multiplier := float32(1)
	for _, amount := range amounts {
		multiplier *= 1 + float32(amount)/100
	}
	return multiplier
}

func movementRunSpeedAura(auraType uint32) bool {
	switch auraType {
	case 31, 32, 33, 78, 129, 130, 171, 172, 191, 305:
		return true
	default:
		return false
	}
}

// movementSwimSpeedAura mirrors the swim arms of the speed handlers
// (SpellAuraEffects.cpp): HandleAuraModIncreaseSwimSpeed (58) recomputes
// SWIM only, HandleAuraModDecreaseSpeed (33) all six speeds, and
// HandleAuraModUseNormalSpeed (191) RUN/SWIM/FLIGHT. The 58 arm previously
// sat in the run set, so a swim-speed aura resent RUN (and cleared a
// .modify run override) while the swim speed itself went stale.
func movementSwimSpeedAura(auraType uint32) bool {
	return auraType == 58 || auraType == spellAuraDecreaseSpeed || auraType == spellAuraUseNormalMovementSpeed
}

// movementBackSpeedAura mirrors HandleAuraModDecreaseSpeed
// (SpellAuraEffects.cpp:3078-3083): the decrease arm is the only handler
// that recomputes the three back speeds.
func movementBackSpeedAura(auraType uint32) bool {
	return auraType == spellAuraDecreaseSpeed
}

func movementFlightSpeedAura(auraType uint32) bool {
	return auraType == spellAuraDecreaseSpeed || auraType == spellAuraUseNormalMovementSpeed || auraType >= spellAuraIncreaseVehicleFlight && auraType <= spellAuraFlightSpeedNotStack
}

func mountedFlightAuraEffects(spell wotlk.Spell) (uint8, int32, [3]int32, [3]int32, bool) {
	var mask uint8
	var mountMisc int32
	var amounts, baseAmounts [3]int32
	hasMount, hasFlightSpeed := false, false
	for index, effect := range spell.Effects {
		if effect.Effect == 0 || effect.Aura == 0 {
			continue
		}
		switch effect.Aura {
		case spellAuraMounted:
			hasMount, mountMisc = true, effect.MiscValue
			mask |= 1 << uint(index)
			amounts[index], baseAmounts[index] = effect.BasePoints, effect.BasePoints
		case spellAuraMountedFlightSpeed, spellAuraMountedFlightSpeedAlways, spellAuraFlightSpeedNotStack:
			hasFlightSpeed = true
			mask |= 1 << uint(index)
			amounts[index], baseAmounts[index] = effect.BasePoints, effect.BasePoints
		}
	}
	return mask, mountMisc, amounts, baseAmounts, hasMount && hasFlightSpeed
}

func (s *session) activeAuraHasEffect(aura *activeAura, auraType uint32) bool {
	if aura == nil || aura.Stopped {
		return false
	}
	if aura.AuraType == auraType {
		return true
	}
	if s == nil || s.server == nil || s.server.Data == nil {
		return false
	}
	spell, found, err := s.server.Data.Spell(aura.SpellID)
	if err != nil || !found {
		return false
	}
	for index, effect := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == auraType {
			return true
		}
	}
	return false
}

func (s *session) hasActiveFlightCapability() bool {
	if s == nil {
		return false
	}
	for _, aura := range s.loadedAuras() {
		if s.activeAuraHasEffect(aura, 201) || s.activeAuraHasEffect(aura, spellAuraMountedFlightSpeed) {
			return true
		}
	}
	return false
}

func movementSpeedAura(auraType uint32) bool {
	return movementRunSpeedAura(auraType) || movementSwimSpeedAura(auraType) || movementFlightSpeedAura(auraType) || movementBackSpeedAura(auraType) || auraType == 201
}

func AffectsMovementSpeedAura(auraType uint32) bool {
	return movementSpeedAura(auraType)
}

func AffectsRunSpeedAura(auraType uint32) bool { return movementRunSpeedAura(auraType) }

func AffectsFlightSpeedAura(auraType uint32) bool { return movementFlightSpeedAura(auraType) }

func ResolveMovementSpeedUpdatePlan(auraType uint32, hasFlightSpeedAura, hasFlightCapability bool) (runSpeed, swimSpeed, flightSpeed, runBackSpeed, swimBackSpeed, flightBackSpeed, canFly bool) {
	if !movementSpeedAura(auraType) {
		return false, false, false, false, false, false, false
	}
	back := movementBackSpeedAura(auraType)
	return movementRunSpeedAura(auraType), movementSwimSpeedAura(auraType), movementFlightSpeedAura(auraType) || auraType == spellAuraMounted && hasFlightSpeedAura, back, back, back, auraType == 201 || auraType == spellAuraMountedFlightSpeed
}

func (s *session) hasFlightSpeedAura() bool {
	auraTypes := []uint32{201, spellAuraIncreaseVehicleFlight, spellAuraMountedFlightSpeed, spellAuraIncreaseFlightSpeed, spellAuraMountedFlightSpeedAlways, spellAuraVehicleSpeedAlways, spellAuraFlightSpeedNotStack}
	for _, auraType := range auraTypes {
		if s.hasAuraType(auraType) {
			return true
		}
	}
	for _, aura := range s.loadedAuras() {
		for _, auraType := range auraTypes {
			if s.activeAuraHasEffect(aura, auraType) {
				return true
			}
		}
	}
	return false
}

// UnitMoveType indices (Unit.h:262), used for the forced-speed-change ACK
// bookkeeping that mirrors Player::m_forced_speed_changes (Player.h:2023).
const (
	moveTypeWalk = iota
	moveTypeRun
	moveTypeRunBack
	moveTypeSwim
	moveTypeSwimBack
	moveTypeTurnRate
	moveTypeFlight
	moveTypeFlightBack
	moveTypePitchRate
	moveTypeCount
)

// playerBaseMoveSpeed mirrors Unit::playerBaseMoveSpeed (Unit.cpp:101-112):
// the absolute base speed per UnitMoveType that m_speed_rate multiplies.
var playerBaseMoveSpeed = [9]float32{
	2.5,      // MOVE_WALK
	7.0,      // MOVE_RUN
	4.5,      // MOVE_RUN_BACK
	4.722222, // MOVE_SWIM
	2.5,      // MOVE_SWIM_BACK
	3.141594, // MOVE_TURN_RATE
	7.0,      // MOVE_FLIGHT
	4.5,      // MOVE_FLIGHT_BACK
	3.14,     // MOVE_PITCH_RATE
}

// speedForceOpcodes maps each UnitMoveType to its {SMSG_FORCE_*_SPEED_CHANGE,
// MSG_MOVE_SET_*_SPEED} pair (Unit::SetSpeedRate's moveTypeToOpcode table,
// Unit.cpp:8837-8847), covering all 9 move types like C++.
var speedForceOpcodes = [9][2]protocol.Opcode{
	moveTypeWalk:       {protocol.OpcodeSMSG_FORCE_WALK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_WALK_SPEED},
	moveTypeRun:        {protocol.OpcodeSMSG_FORCE_RUN_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_RUN_SPEED},
	moveTypeRunBack:    {protocol.OpcodeSMSG_FORCE_RUN_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_RUN_BACK_SPEED},
	moveTypeSwim:       {protocol.OpcodeSMSG_FORCE_SWIM_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_SWIM_SPEED},
	moveTypeSwimBack:   {protocol.OpcodeSMSG_FORCE_SWIM_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_SWIM_BACK_SPEED},
	moveTypeTurnRate:   {protocol.OpcodeSMSG_FORCE_TURN_RATE_CHANGE, protocol.OpcodeMSG_MOVE_SET_TURN_RATE},
	moveTypeFlight:     {protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_FLIGHT_SPEED},
	moveTypeFlightBack: {protocol.OpcodeSMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_FLIGHT_BACK_SPEED},
	moveTypePitchRate:  {protocol.OpcodeSMSG_FORCE_PITCH_RATE_CHANGE, protocol.OpcodeMSG_MOVE_SET_PITCH_RATE},
}

// setGMSpeedRate mirrors Unit::SetSpeedRate (Unit.cpp:8825-8880): the
// no-op-on-unchanged gate (against the stored override, or the live
// aura-derived rate when no override is stored), the m_speed_rate
// store (here gmSpeedRates, with gmSpeedRatesKnown so a stored 0 stays
// a live override per the Unit.cpp:8823 clamp-and-store), the
// forced-speed-change ACK registration, the SMSG_FORCE_*_SPEED_CHANGE
// to self plus MSG_MOVE_SET_*_SPEED to nearby, and the out-of-combat
// pet propagation (Unit.cpp:8854-8856).
func (s *session) setGMSpeedRate(mtype int, rate float32) {
	if s == nil || s.player == nil || mtype < 0 || mtype >= len(speedForceOpcodes) {
		return
	}
	if rate < 0 {
		rate = 0
	}
	// Update speed only on change (Unit.cpp:8827-8828). A stored 0 is a
	// live override (Unit.cpp:8823 clamps and stores it), so the gate
	// must also require the known flag — a 0 in an unset slot is not a
	// no-op, it is the first store of the override.
	if s.gmSpeedRatesKnown[mtype] {
		if s.gmSpeedRates[mtype] == rate {
			return
		}
	} else if s.movementSpeeds()[mtype] == rate*playerBaseMoveSpeed[mtype]*s.moveSpeedRateConfig() {
		// No override stored and the aura fold already sits at this
		// rate: C++ m_speed_rate equals rate, early return — but the
		// slot still stores so a later aura recompute is what clears
		// it, exactly like the single C++ slot.
		s.gmSpeedRates[mtype] = rate
		s.gmSpeedRatesKnown[mtype] = true
		s.lastEffectiveSpeeds[mtype] = rate * playerBaseMoveSpeed[mtype] * s.moveSpeedRateConfig()
		s.lastEffectiveSpeedsKnown[mtype] = true
		return
	}
	s.gmSpeedRates[mtype] = rate
	s.gmSpeedRatesKnown[mtype] = true
	// Pet propagation (Unit.cpp:8854-8856): out of combat, the pet
	// takes the player's new rate for the type.
	if s.server != nil && s.player.UnitFlags&unitFlagInCombat == 0 && s.player.PetGUID != 0 {
		if pet := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.PetGUID); pet != nil {
			s.server.setCreatureSpeedRate(pet, mtype, rate)
		}
	}
	opcodes := speedForceOpcodes[mtype]
	if opcodes[0] == 0 {
		return
	}
	s.sendRuntimeMovementSpeed(opcodes[0], opcodes[1], rate*playerBaseMoveSpeed[mtype]*s.moveSpeedRateConfig(), mtype == moveTypeRun)
}

// gmSpeedOverride returns the absolute GM-forced speed for a move type
// plus whether an override is active (Unit::GetSpeed =
// m_speed_rate[mtype] * playerBaseMoveSpeed[mtype], Unit.cpp:8811-8814).
// The bool is load-bearing: C++ SetSpeedRate stores a clamped 0
// (Unit.cpp:8823-8830), so a stored 0 is an active speed-0 override and
// must shadow the aura speed exactly like a positive rate — a bare 0
// return could not distinguish it from "no override".
func (s *session) gmSpeedOverride(mtype int) (float32, bool) {
	if s == nil || mtype < 0 || mtype >= len(s.gmSpeedRates) {
		return 0, false
	}
	if !s.gmSpeedRatesKnown[mtype] {
		return 0, false
	}
	return s.gmSpeedRates[mtype] * playerBaseMoveSpeed[mtype] * s.moveSpeedRateConfig(), true
}

// clearGMSpeedRate drops the GM override for a move type, mirroring C++
// UpdateSpeed overwriting m_speed_rate via SetSpeedRate at the end of every
// aura-driven recompute (Unit.cpp:8779).
func (s *session) clearGMSpeedRate(mtype int) {
	if s == nil || mtype < 0 || mtype >= len(s.gmSpeedRates) {
		return
	}
	s.gmSpeedRates[mtype] = 0
	s.gmSpeedRatesKnown[mtype] = false
}

// forcedSpeedMoveType maps an SMSG_FORCE_*_SPEED_CHANGE opcode to its
// UnitMoveType index (Unit::SendSpeedChange, Unit.cpp:8835).
func forcedSpeedMoveType(opcode protocol.Opcode) (int, bool) {
	switch opcode {
	case protocol.OpcodeSMSG_FORCE_WALK_SPEED_CHANGE:
		return moveTypeWalk, true
	case protocol.OpcodeSMSG_FORCE_RUN_SPEED_CHANGE:
		return moveTypeRun, true
	case protocol.OpcodeSMSG_FORCE_RUN_BACK_SPEED_CHANGE:
		return moveTypeRunBack, true
	case protocol.OpcodeSMSG_FORCE_SWIM_SPEED_CHANGE:
		return moveTypeSwim, true
	case protocol.OpcodeSMSG_FORCE_SWIM_BACK_SPEED_CHANGE:
		return moveTypeSwimBack, true
	case protocol.OpcodeSMSG_FORCE_TURN_RATE_CHANGE:
		return moveTypeTurnRate, true
	case protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE:
		return moveTypeFlight, true
	case protocol.OpcodeSMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE:
		return moveTypeFlightBack, true
	case protocol.OpcodeSMSG_FORCE_PITCH_RATE_CHANGE:
		return moveTypePitchRate, true
	}
	return 0, false
}

// forcedSpeedAckMoveType maps a CMSG_FORCE_*_SPEED_CHANGE_ACK opcode to its
// UnitMoveType index (WorldSession::HandleForceSpeedChangeAck, MovementHandler.cpp:477).
func forcedSpeedAckMoveType(opcode uint16) (int, bool) {
	switch protocol.Opcode(opcode) {
	case protocol.OpcodeCMSG_FORCE_WALK_SPEED_CHANGE_ACK:
		return moveTypeWalk, true
	case protocol.OpcodeCMSG_FORCE_RUN_SPEED_CHANGE_ACK:
		return moveTypeRun, true
	case protocol.OpcodeCMSG_FORCE_RUN_BACK_SPEED_CHANGE_ACK:
		return moveTypeRunBack, true
	case protocol.OpcodeCMSG_FORCE_SWIM_SPEED_CHANGE_ACK:
		return moveTypeSwim, true
	case protocol.OpcodeCMSG_FORCE_SWIM_BACK_SPEED_CHANGE_ACK:
		return moveTypeSwimBack, true
	case protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK:
		return moveTypeTurnRate, true
	case protocol.OpcodeCMSG_FORCE_FLIGHT_SPEED_CHANGE_ACK:
		return moveTypeFlight, true
	case protocol.OpcodeCMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE_ACK:
		return moveTypeFlightBack, true
	case protocol.OpcodeCMSG_FORCE_PITCH_RATE_CHANGE_ACK:
		return moveTypePitchRate, true
	}
	return 0, false
}

func (s *session) sendRuntimeMovementSpeed(opcode protocol.Opcode, nearbyOpcode protocol.Opcode, speed float32, run bool) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	// MotionMaster::PropagateSpeedChange (MotionMaster.cpp:522-532).
	s.playerControlSpeedPending = s.playerConfused || s.playerFleeing
	// Unit::SendSpeedChange (Unit.cpp:8852) registers every real sent forced
	// speed packet so WorldSession::HandleForceSpeedChangeAck can skip all
	// but the last ACK per type.
	if mt, ok := forcedSpeedMoveType(opcode); ok {
		// Player::m_forced_speed_changes is uint8 (Player.h:2023):
		// the counter wraps, it does not cap.
		s.forcedSpeedChanges[mt]++
		s.lastEffectiveSpeeds[mt] = speed
		s.lastEffectiveSpeedsKnown[mt] = true
	}
	self := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 9)
	self.WritePackedGUID(s.playerGUID)
	self.WriteU32(0)
	if run {
		self.WriteU8(1)
	}
	self.WriteF32(speed)
	if err := s.write(uint16(opcode), self.Bytes(), true); err != nil {
		return
	}
	s.debug("movement speed change sent", "account", s.accountName, "guid", s.playerGUID, "opcode", opcodeName(uint32(opcode)), "speed", speed, "mounted", s.hasAuraType(spellAuraMounted), "mount_display", s.player.MountDisplayID, "flight_aura_206", s.auraTypeModifiers(spellAuraIncreaseVehicleFlight), "flight_aura_207", s.auraTypeModifiers(spellAuraMountedFlightSpeed), "flight_aura_208", s.auraTypeModifiers(spellAuraIncreaseFlightSpeed), "flight_aura_209", s.auraTypeModifiers(spellAuraMountedFlightSpeedAlways), "flight_aura_211", s.auraTypeModifiers(spellAuraFlightSpeedNotStack))
	info := s.movementInfoForCreate(*s.player)
	info.Time = gameTimeMS()
	nearby := protocol.NewBuffer(64)
	writeMovementInfo(nearby, info)
	nearby.WriteF32(speed)
	// C++ player-controlled arm (Unit.cpp:8865-8874): the others leg is
	// MSG_MOVE_SET_* via SendMessageToSet(false) = visibility set, self
	// excluded (self already got the FORCE packet above).
	s.server.broadcastToVisibleSetFromSession(s, uint16(nearbyOpcode), nearby.Bytes())
}

// sendRuntimeFlightStateMode is Player::SetCanFly (Player.cpp:26852)
// driven by the 201/207 aura handlers: on a remove leg with another
// fly aura remaining the C++ handler early-returns
// (SpellAuraEffects.cpp:2636-2639, :3040) and no packet goes out at
// all; on apply the self packet goes out every call.
func (s *session) sendRuntimeFlightStateMode(remove bool) {
	if s == nil || s.player == nil {
		return
	}
	canFly := s.hasActiveFlightCapability()
	wasFlying := s.runtimeCanFly
	if remove && canFly {
		return
	}
	s.runtimeCanFly = canFly
	packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 4)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(0)
	// Player::SetCanFly (Player.cpp:26852-26872) sends the
	// SET/UNSET_CAN_FLY packet to self on every call, but the
	// MSG_MOVE_UPDATE_CAN_FLY broadcast to the set only when
	// Unit::SetCanFly actually flips the flag (Unit.cpp:13740-13753).
	if canFly {
		_ = s.write(uint16(protocol.OpcodeSMSG_MOVE_SET_CAN_FLY), packet.Bytes(), true)
		if canFly != wasFlying {
			// Unit::SetCanFly enable (Unit.cpp:13746-13747) clears
			// MOVEMENTFLAG_FALLING in the stored movement info; the
			// banked snapshot is the Go store, so clear it before the
			// broadcast banks the word.
			s.movementMu.Lock()
			s.lastMovementInfo.Flags &^= movementFalling
			s.movementMu.Unlock()
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY, 0x01000000)
		}
	} else {
		// Player::SetCanFly(false) SetFallInformation(0, z) runs on
		// every disable call, flip or not (Player.cpp:26854-26855).
		s.lastFallZ, s.lastFallTime = s.player.Z, 0
		_ = s.write(uint16(protocol.OpcodeSMSG_MOVE_UNSET_CAN_FLY), packet.Bytes(), true)
		if canFly != wasFlying {
			// Unit::SetCanFly disable (Unit.cpp:13751) removes CAN_FLY |
			// MOVEMENTFLAG_MASK_MOVING_FLY (FLYING | ASCENDING |
			// DESCENDING, UnitDefines.h:258-259); the broadcast masks
			// only the CAN_FLY bit, so clear the fly-movement bits
			// from the banked snapshot first.
			s.movementMu.Lock()
			s.lastMovementInfo.Flags &^= movementFlying | movementAscending | movementDescending
			s.movementMu.Unlock()
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY, 0)
		}
		// SpellAuraEffects.cpp:2636-2645, :3040-3047 (fly-aura remove
		// legs): SetCanFly(false) starts a fall unless gravity is
		// disabled — the true→false transition only, not every
		// UNSET_CAN_FLY send.
		if wasFlying {
			s.startFallAfterFlightLoss()
		}
	}
}

// startFallAfterFlightLoss is MotionMaster::MoveFall's player arm
// (MotionMaster.cpp:919-955): FALLING + SetFallTime(0) +
// SetFallInformation(0, z). The ground-near abort runs only when a
// ground height is available; without height data the fall still
// starts (C++ searches MAX_FALL_DISTANCE and almost always finds one).
// The rooted/stunned abort is MoveFall's own (boss_ai.go:6453 precedent:
// rooted || hasAuraType(spellAuraModStun)).
func (s *session) startFallAfterFlightLoss() {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	if last, exists := s.lastMovementInfoSnapshot(); exists && last.Flags&movementDisableGravity != 0 {
		return
	}
	if s.rooted || s.hasAuraType(spellAuraModStun) {
		return
	}
	if ground, ok := s.server.worldObjectMapHeight(s.player.Map, s.player.X, s.player.Y, s.player.Z, s.playerLiquidCollisionHeight(), true, terrainMaxFallSearch); ok && math.Abs(float64(s.player.Z-ground)) < 0.1 { // MotionMaster.cpp:922 GetMapHeight(MAX_FALL_DISTANCE)
		return
	}
	s.movementMu.Lock()
	s.lastMovementInfo.Flags |= movementFalling
	s.lastMovementInfo.FallTime = 0
	s.lastMovementInfoSet = true
	s.movementMu.Unlock()
	s.isFalling = true
	s.lastFallZ, s.lastFallTime = s.player.Z, 0
}

func (s *session) sendRuntimeMovementUpdates(auraType uint32) {
	s.sendRuntimeMovementUpdatesMode(auraType, false)
}

func (s *session) sendRuntimeMovementUpdatesMode(auraType uint32, remove bool) {
	if s == nil || s.player == nil {
		return
	}
	runSpeed, swimSpeed, flightSpeed, runBackSpeed, swimBackSpeed, flightBackSpeed, canFly := ResolveMovementSpeedUpdatePlan(auraType, s.hasFlightSpeedAura(), s.hasActiveFlightCapability())
	if canFly {
		s.sendRuntimeFlightStateMode(remove)
	}
	// C++ UpdateSpeed overwrites m_speed_rate via SetSpeedRate
	// (Unit.cpp:8779): a .modify/script override is transient and dies
	// on the next aura-driven recompute for its type. SetSpeedRate
	// then early-returns when the recomputed rate equals the stored
	// one (Unit.cpp:8827): no FORCE/MSG_MOVE_SET packet and no
	// forced-speed-change ACK registration for an unchanged type —
	// the override slot still clears either way.
	send := func(mtype int, force, nearby protocol.Opcode, run bool) {
		s.clearGMSpeedRate(mtype)
		speed := s.movementSpeeds()[mtype]
		if s.lastEffectiveSpeedsKnown[mtype] && s.lastEffectiveSpeeds[mtype] == speed {
			return
		}
		// Pet propagation (Unit.cpp:8854-8856): the aura-driven
		// SetSpeedRate propagates to the pet out of combat too,
		// before the player's own FORCE packet.
		if s.server != nil && s.player.UnitFlags&unitFlagInCombat == 0 && s.player.PetGUID != 0 {
			if pet := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.PetGUID); pet != nil {
				rate := float32(0)
				if base := playerBaseMoveSpeed[mtype] * s.moveSpeedRateConfig(); base != 0 {
					rate = speed / base
				}
				s.server.setCreatureSpeedRate(pet, mtype, rate)
			}
		}
		s.sendRuntimeMovementSpeed(force, nearby, speed, run)
	}
	if runSpeed {
		send(moveTypeRun, protocol.OpcodeSMSG_FORCE_RUN_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_RUN_SPEED, true)
	}
	if swimSpeed {
		send(moveTypeSwim, protocol.OpcodeSMSG_FORCE_SWIM_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_SWIM_SPEED, false)
	}
	if flightSpeed {
		// Unit::UpdateSpeed MOVE_FLIGHT tail (Unit.cpp:8727-8728): a
		// player on a vehicle refreshes the vehicle base's flight
		// speed too — before the player's own no-change gate, as in
		// C++ where it runs inside UpdateSpeed.
		if s.server != nil && s.player.VehicleGUID != 0 {
			if vehicle := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); vehicle != nil {
				s.server.updateCreatureSpeed(vehicle, moveTypeFlight)
			}
		}
		send(moveTypeFlight, protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_FLIGHT_SPEED, false)
	}
	if runBackSpeed {
		send(moveTypeRunBack, protocol.OpcodeSMSG_FORCE_RUN_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_RUN_BACK_SPEED, false)
	}
	if swimBackSpeed {
		send(moveTypeSwimBack, protocol.OpcodeSMSG_FORCE_SWIM_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_SWIM_BACK_SPEED, false)
	}
	if flightBackSpeed {
		send(moveTypeFlightBack, protocol.OpcodeSMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_FLIGHT_BACK_SPEED, false)
	}
}
