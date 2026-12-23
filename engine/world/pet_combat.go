package world

import (
	"context"
	"log"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	protocol "github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	petPowerTypeHealth            uint32 = 0xFFFFFFFE
	petSpellFailedCasterAuraState uint8  = 22
	petSpellFailedNoPower         uint8  = 85
	petSpellFailedUnknown         uint8  = 187
	// petFollowDist is PET_FOLLOW_DIST (PetDefines.h:85): the pet's follow
	// destination sits this far plus both combat reaches from the owner
	// (WorldObject::GetNearPoint, Object.cpp:3307).
	petFollowDist float32 = 1.0
	// petFollowRangeTolerance is FOLLOW_RANGE_TOLERANCE
	// (FollowMovementGenerator.h:31): the follow spline launches only once
	// the pet is past follow distance + this tolerance.
	petFollowRangeTolerance float32 = 1.0
)

func ResolvePetSpellPowerCost(spell wotlk.Spell, maxPower, maxHealth uint32) uint32 {
	if spell.PowerType == petPowerTypeHealth {
		maxPower = maxHealth
	}
	cost := uint64(spell.ManaCost) + uint64(maxPower)*uint64(spell.ManaCostPct)/100
	if cost > uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(cost)
}

func PetCanPaySpell(spell wotlk.Spell, current, maxPower, maxHealth uint32) bool {
	cost := ResolvePetSpellPowerCost(spell, maxPower, maxHealth)
	if spell.PowerType == petPowerTypeHealth {
		return current > cost
	}
	return current >= cost
}

// petCanPayFullCost is the PetCanPaySpell predicate over a precomputed
// full cost (petSpellPowerCost): health-as-power needs current strictly
// above the cost (Spell::CheckPower, Spell.cpp:6651-6656), other powers
// need current at or above it (Spell.cpp:6673-6674).
func petCanPayFullCost(spell wotlk.Spell, current, cost uint32) bool {
	if spell.PowerType == petPowerTypeHealth {
		return current > cost
	}
	return current >= cost
}

// petSpellPowerCost mirrors SpellInfo::CalcPowerCost (SpellInfo.cpp:3154-3241)
// for pet casters: the ResolvePetSpellPowerCost base (flat ManaCost plus the
// ManaCostPercentage of max power), the pet's own
// SPELL_AURA_MOD_POWER_COST_SCHOOL flat add (73) and
// MOD_POWER_COST_SCHOOL_PCT multiplier (72) by first school, and the owner's
// SPELLMOD_COST (GetSpellModOwner returns the owner player for pets,
// Object.cpp:2251-2258; the session here is the owner). C++ order: flat,
// then spellmod, then the multiplier; pets are player-controlled so the NPC
// scaler never runs, and the Shiv attack-time leg stays out (no attack-time
// input on the pet path). Drain-all-power spells cost the current power, as
// in C++ (SpellInfo.cpp:3161-3174). Callers compute this outside motionMu:
// the aura sums read under auraMu, which the tree never nests inside motionMu.
func (s *session) petSpellPowerCost(motion *creatureMotion, spell wotlk.Spell, current, maximum uint32) uint32 {
	if motion == nil {
		return 0
	}
	if spell.AttributesEx&spellAttr1DrainAllPower != 0 {
		if spell.PowerType != petPowerTypeHealth && spell.PowerType >= 7 {
			return 0
		}
		return current
	}
	cost := int32(ResolvePetSpellPowerCost(spell, maximum, motion.MaxHealth))
	var school uint32
	for i := uint32(0); i < 7; i++ {
		if spell.SchoolMask&(1<<i) != 0 {
			school = i
			break
		}
	}
	if s != nil && s.server != nil {
		for _, mod := range s.server.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(motion), spellAuraModPowerCostSchool, 1<<school) {
			cost += mod
		}
	}
	// WorldObject::GetSpellModOwner (Object.cpp:2246-2261) resolves a
	// spellmod owner only for pet/totem casters: a possessed wild
	// creature has none, so the charmer's SPELLMOD_COST must not discount
	// its power cost. True pets resolve to their owner session, unchanged.
	if s != nil {
		if modOwner := s.server.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID); modOwner != nil {
			cost = modOwner.applySpellMod(spell, spellModCost, cost)
		}
	}
	var pct int32
	if s != nil && s.server != nil {
		for _, mod := range s.server.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(motion), spellAuraModPowerCostSchoolPct, 1<<school) {
			pct += mod
		}
	}
	cost = int32(float64(cost) * (1.0 + float64(pct)/100.0))
	if cost < 0 {
		cost = 0
	}
	return uint32(cost)
}

func petSpellPowerState(motion *creatureMotion, powerType uint32) (uint32, uint32, int, bool, bool) {
	if motion == nil {
		return 0, 0, 0, false, false
	}
	if powerType == petPowerTypeHealth {
		return motion.Health, motion.MaxHealth, unitFieldHealth, true, true
	}
	if powerType >= uint32(len(motion.Powers)) {
		return 0, 0, 0, false, false
	}
	return motion.Powers[powerType], motion.MaxPowers[powerType], unitFieldPower1 + int(powerType), true, false
}

func (s *session) checkPetSpellPower(motion *creatureMotion, spell wotlk.Spell, castCount uint8, actionBar bool) bool {
	if s == nil || s.server == nil || motion == nil {
		return false
	}
	s.server.motionMu.Lock()
	current, maximum, _, valid, healthPower := petSpellPowerState(motion, spell.PowerType)
	s.server.motionMu.Unlock()
	if !valid {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spell.ID, petSpellFailedUnknown), true)
		return false
	}
	if cost := s.petSpellPowerCost(motion, spell, current, maximum); !petCanPayFullCost(spell, current, cost) {
		failure := petSpellFailedNoPower
		if healthPower {
			failure = petSpellFailedCasterAuraState
		}
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spell.ID, failure), true)
		return false
	}
	return true
}

// petSpellPowerAffordable is the silent twin of checkPetSpellPower for the
// autocast pre-filter: the CheckPower arm of Spell::CheckPetCast
// (Spell.cpp:6238-6243) as CanAutoCast runs it (Spell.cpp:6506), with no
// failure packet. C++ filters an unaffordable spell out of
// targetSpellStore before the random pick; without this the pick is wasted
// on a spell whose takePetSpellPower leg reports SMSG_PET_CAST_FAILED to
// the owner, a packet C++ never sends for autocast. Same cost function,
// same lock order (power state under motionMu, cost outside it — the aura
// sums read under auraMu, which the tree never nests inside motionMu).
func (s *session) petSpellPowerAffordable(motion *creatureMotion, spell wotlk.Spell) bool {
	if s == nil || s.server == nil || motion == nil {
		return false
	}
	s.server.motionMu.Lock()
	current, maximum, _, valid, _ := petSpellPowerState(motion, spell.PowerType)
	s.server.motionMu.Unlock()
	if !valid {
		return false
	}
	cost := s.petSpellPowerCost(motion, spell, current, maximum)
	return petCanPayFullCost(spell, current, cost)
}

func (s *session) takePetSpellPower(motion *creatureMotion, spell wotlk.Spell, castCount uint8, ignoreCost bool) (uint32, bool, bool) {
	if s == nil || s.server == nil || motion == nil {
		return 0, false, false
	}
	s.server.motionMu.Lock()
	current, maximum, field, valid, healthPower := petSpellPowerState(motion, spell.PowerType)
	s.server.motionMu.Unlock()
	if !valid {
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_CAST_FAILED), buildCastFailed(castCount, spell.ID, petSpellFailedUnknown), true)
		return 0, false, false
	}
	cost := uint32(0)
	if !ignoreCost {
		cost = s.petSpellPowerCost(motion, spell, current, maximum)
	}
	// Re-lock for the atomic pay-check-plus-drain: the cost above reads
	// aura state under auraMu, which the tree never nests inside motionMu,
	// so only the check and the drain hold motionMu.
	s.server.motionMu.Lock()
	current, _, _, valid, _ = petSpellPowerState(motion, spell.PowerType)
	if !valid {
		s.server.motionMu.Unlock()
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_CAST_FAILED), buildCastFailed(castCount, spell.ID, petSpellFailedUnknown), true)
		return 0, false, false
	}
	if !ignoreCost && !petCanPayFullCost(spell, current, cost) {
		s.server.motionMu.Unlock()
		failure := petSpellFailedNoPower
		if healthPower {
			failure = petSpellFailedCasterAuraState
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_CAST_FAILED), buildCastFailed(castCount, spell.ID, failure), true)
		return 0, false, false
	}
	if cost > 0 {
		current -= cost
		if healthPower {
			motion.Health = current
		} else {
			motion.Powers[spell.PowerType] = current
			if spell.PowerType == 0 {
				motion.Mana = current
				// Spell::TakePower (Spell.cpp:4868-4870): spending mana
				// starts the five-second timer that suppresses
				// Creature::Regenerate's mana arm (Unit.cpp:11074).
				motion.LastManaUse = time.Now()
			}
		}
	}
	s.server.motionMu.Unlock()
	if cost > 0 {
		s.server.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{field: current})
	}
	return current, !healthPower, true
}

// Pet Action and Reaction constants mirroring TrinityCore PetDefines.h
const (
	PetCommandStay    uint8 = 0
	PetCommandFollow  uint8 = 1
	PetCommandAttack  uint8 = 2
	PetCommandAbandon uint8 = 3

	PetReactPassive    uint8 = 0
	PetReactDefensive  uint8 = 1
	PetReactAggressive uint8 = 2
)

// onPetCommandAttack handles ordering the pet to attack a specific target.
// Mirrors TrinityCore PetAI::AttackStart (PetAI.cpp:115).
func (s *Server) onPetCommandAttack(ctx context.Context, mapID, instanceID uint32, petGUID uint64, targetGUID uint64) {
	if s == nil || petGUID == 0 || targetGUID == 0 {
		return
	}
	// Eluna CREATURE_EVENT_ON_PRE_COMBAT (10): ElunaCreatureAI::AttackStart
	// (ElunaCreatureAI.h:143-148) fires (event, creature, target) before the
	// attack starts; a boolean true vetoes ScriptedAI::AttackStart — the
	// engage below. C++ fires it whenever a script drives AI()->AttackStart
	// on an Eluna-driven creature (ScriptedCreature.cpp:650,
	// SmartScript.cpp, CreatureMethods.h:1246, FleeingMovementGenerator.
	// cpp:266); in Go the only script-driven attack-start is the pet attack
	// command (the PetAI::AttackStart twin), so the hook fires here, ahead of
	// the GM gate the way UnitAI::AttackStart's me->Attack precedes the
	// Unit::Attack GM leg. Fires unlocked: handlers re-enter the motion
	// registry.
	motion := s.findCreatureMotion(mapID, instanceID, petGUID)
	if motion == nil {
		return
	}
	if s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnPreCombat, s.luaUnitObjectForGUID(mapID, instanceID, targetGUID)) {
		return
	}
	// Unit::Attack GM leg (Unit.cpp:5664-5668) via PetAI::AttackStart: a pet
	// cannot be ordered onto a GM-mode or GM-invisible player; the command is
	// dropped without engaging, like the failed Attack in C++.
	if s.gmAttackTargetBlocked(targetGUID) {
		return
	}
	// PetAI::CanAttack owner-selected-unit arm (PetAI.cpp:525-535): the
	// owner's current selection, read before the motion lock
	// (handleSetSelection banks it on the session, chat.go:55-62). The
	// explicit attack order reaches _AttackStart directly
	// (PetHandler.cpp:210), bypassing AttackStart's victim-alive guard,
	// so a switch onto the selected unit is allowed mid-fight.
	ownerSelection := uint64(0)
	var ownerSess *session
	if ownerSess = s.findSessionByGUID(motion.OwnerGUID); ownerSess != nil {
		ownerSelection = ownerSess.selection
	}
	// PetHandler.cpp COMMAND_ATTACK (PetHandler.cpp:191): the owner must
	// be able to attack the target themselves
	// (owner->IsValidAttackTarget) or the order is dropped — the
	// hostility tail (friendly refusal, reputation/at-war, duel/FFA,
	// PvP terms, Object.cpp:3028-3080) via playerExplicitAttackPasses
	// with the owner as caster. The GM leg above still carries the
	// GM arm and the dead/flag/detect arms stay with the pursuit tick:
	// no player-caster flag/detect helper exists for this site.
	if ownerSess != nil && !s.playerExplicitAttackPasses(ownerSess, targetGUID) {
		return
	}
	s.motionMu.Lock()
	enteredCombat := false
	refused := false
	var switchedFrom uint64
	var switchX, switchY, switchZ float32
	var switchPhase uint32
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil && motion.Health > 0 {
		// PetAI::AttackStart (PetAI.cpp:254-257): the command never
		// switches the pet off a live victim — except through the
		// CanAttack owner-selected-unit arm (PetAI.cpp:525-535): a
		// mid-fight switch is allowed when the owner selected this
		// target and ordered the attack. The defensive twins carry
		// the same refusal guard, but they carry no attack order, so
		// the arm cannot fire there — this site is where it lives.
		// TargetGUID != 0 && InCombat is the live-victim proxy the
		// pet tick maintains: its disengage clears both together on
		// victim death/loss (petCombatPursuitAndAttack).
		if motion.TargetGUID != 0 && motion.InCombat && (ownerSelection == 0 || targetGUID != ownerSelection) {
			refused = true
		}
		// PetAI::CanAttack returning arm (PetAI.cpp:514-515) via
		// _AttackStart (PetAI.cpp:268): a pet returning to its owner
		// on a follow command cannot start an attack.
		if !refused && motion.PetReturning && motion.PetCommand == PetCommandFollow {
			refused = true
		}
		if !refused {
			enteredCombat = !motion.InCombat
			// PetHandler.cpp COMMAND_ATTACK (PetHandler.cpp:198):
			// the order AttackStops the old victim before _AttackStart
			// switches — Unit::AttackStop emits SMSG_ATTACK_STOP
			// (Unit.cpp:5763-5789). The stop broadcasts after the
			// unlock, from the position captured here.
			if motion.TargetGUID != 0 && motion.TargetGUID != targetGUID {
				switchedFrom = motion.TargetGUID
				switchX, switchY, switchZ = motion.X, motion.Y, motion.Z
				switchPhase = motion.PhaseMask
			}
			motion.TargetGUID = targetGUID
			motion.InCombat = true
			motion.PetCommand = PetCommandAttack
			// DoAttack clears the charm flags (PetAI.cpp:420-421): an
			// attack order ends any return-to-owner in progress, and
			// clears IsAtStay — the pet leaves stay to chase, and the
			// stay-return arm re-sets it on arrival (or the epsilon gate
			// in the stay branch when the pet never moved).
			motion.PetReturning = false
			motion.PetAtStay = false
			motion.Moving = true
		}
	}
	s.motionMu.Unlock()
	if refused {
		return
	}
	if switchedFrom != 0 {
		stopPkt := buildAttackStop(petGUID, switchedFrom, false)
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, switchX, switchY, switchZ, switchPhase)
	}
	// Eluna CREATURE_EVENT_ON_ENTER_COMBAT (1): C++ PetAI::AttackStart
	// reaches it via ElunaCreatureAI::JustEngagedWith for
	// binding-carrying pets (CreatureHooks.cpp:105-113). Fires only on
	// fresh engages (enteredCombat), after the unlock — Lua handlers lock
	// motionMu on demand.
	if enteredCombat {
		s.firePetEnterCombat(ctx, motion, targetGUID)
	}
}

// onPetCommandFollow handles recalling the pet back to follow the owner.
// HandlePetActionHelper COMMAND_FOLLOW (PetHandler.cpp:165-176):
// AttackStop + MoveFollow + IsReturning(true).
func (s *Server) onPetCommandFollow(ctx context.Context, mapID, instanceID uint32, petGUID uint64) {
	if s == nil || petGUID == 0 {
		return
	}
	s.motionMu.Lock()
	var leftMotion *creatureMotion
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil {
		if motion.InCombat {
			leftMotion = motion
		}
		motion.TargetGUID = 0
		motion.InCombat = false
		// HandlePetActionHelper COMMAND_FOLLOW (PetHandler.cpp:165-176)
		// sets IsReturning(true) on every follow click,
		// unconditionally — the HandleReturnMovement guard
		// (PetAI.cpp:392-402, only when !IsFollowing() &&
		// !IsReturning()) is the UpdateAI no-victim path, not the
		// click path. The arrival MovementInform arm clears it
		// (updatePetMotion §4). A follow click supersedes any stay
		// order (IsAtStay(false) on the click); the recorded stay
		// position is moot under COMMAND_FOLLOW, so the disengage
		// restore falls back to follow instead of returning to a
		// stale stay point.
		motion.PetReturning = true
		motion.PetCommand = PetCommandFollow
		motion.PetStaySet = false
		motion.PetAtStay = false
		motion.Moving = false
		if motion.ThreatMgr != nil {
			motion.ThreatMgr.ClearThreat()
		}
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset (23) twin:
	// the recall drops a live pet out of combat (PetAI::DoRecall leg).
	if leftMotion != nil {
		s.firePetLeaveCombat(ctx, leftMotion)
	}
}

// onPetCommandStay handles ordering the pet to stay at its current position.
// PetHandler.cpp HandlePetActionHelper COMMAND_STAY:151-162 clears the
// motion and sets the stay command state but does NOT stop the attack — the
// pet keeps its victim and keeps swinging while the victim stays in melee
// range (PetAI::UpdateAI:84-89, bridged in petCombatPursuitAndAttack's
// stay arm). Go used to clear TargetGUID/InCombat/threat here, which
// disengaged the pet outright; the victim now survives until NeedToStop or
// death clears it. The click also records the stay position
// (CharmInfo::SaveStayPosition, PetHandler.cpp:161): the spline final
// destination at click time — Go teleports motion positions to the
// spline destination on launch, so the current position is that
// destination — and sets IsAtStay (PetHandler.cpp:159); the stay branch
// in updatePetMotion returns the pet here when combat ends.
func (s *Server) onPetCommandStay(mapID, instanceID uint32, petGUID uint64) {
	if s == nil || petGUID == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil {
		motion.PetCommand = PetCommandStay
		motion.PetStayX, motion.PetStayY, motion.PetStayZ = motion.X, motion.Y, motion.Z
		motion.PetStaySet = true
		motion.PetAtStay = true
		// A stay click ends any return-to-owner (HandleReturnMovement
		// switches to the stay arm, PetAI.cpp:377-390).
		motion.PetReturning = false
		motion.Moving = false
	}
}

// onPetSetReaction updates the pet's reaction state (passive, defensive, aggressive).
func (s *Server) onPetSetReaction(ctx context.Context, mapID, instanceID uint32, petGUID uint64, reactState uint8, source *session) {
	if s == nil || petGUID == 0 {
		return
	}
	var stopVictim uint64
	var leftMotion *creatureMotion
	s.motionMu.Lock()
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil {
		motion.PetReact = reactState
		if motion.Charmed {
			// C++ has ONE react field (PetHandler.cpp:269 writes
			// SetReactState): a charmed creature's bar change must
			// move ReactState too, or the passive arm / bar byte
			// keep reading the charm-forced passive.
			motion.ReactState = reactState
			motion.ReactStateKnown = true
		}
		if reactState == PetReactPassive {
			// PetHandler.cpp:263-264: the REACT_PASSIVE arm calls
			// pet->AttackStop() — a pet mid-command-attack disengages
			// too, where the old PetCommand != Attack carve-out kept it
			// attacking. Unit::AttackStop (Unit.cpp:5763-5789) emits
			// SMSG_ATTACK_STOP (broadcast to the set) only when an
			// attack was actually in progress.
			stopVictim = motion.TargetGUID
			if motion.InCombat {
				leftMotion = motion
			}
			motion.TargetGUID = 0
			motion.InCombat = false
			motion.Moving = false
		}
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset (23) twin: the
	// passive switch drops a live pet out of combat. Fires after the
	// unlock — Lua handlers lock motionMu on demand.
	if leftMotion != nil {
		s.firePetLeaveCombat(ctx, leftMotion)
	}
	if stopVictim != 0 {
		stopPkt := buildAttackStop(petGUID, stopVictim, false)
		// Unit::AttackStop -> SendMeleeAttackStop (Unit.cpp:2402-2404) uses
		// SendMessageToSet(&data, true): the broadcast reaches the nearby
		// set including the sender — the old whole-instance broadcast was
		// too wide and skipped the owner.
		if leftMotion != nil {
			s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, leftMotion.Map, leftMotion.InstanceID, leftMotion.X, leftMotion.Y, leftMotion.Z, source)
		} else {
			s.broadcastToNearby(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, source)
		}
		if source != nil {
			_ = source.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, true)
		}
	}
}

// petCommandOnSpellCast mirrors the CharmInfo clears at the top of the
// pet action-bar spell arm (PetHandler.cpp:304-310): the pet leaves its
// stay/follow/return states and enters command-attack as if the owner
// clicked 'attack'. Returns the previous command so the failure path can
// restore it (PetHandler.cpp:380-382).
func (s *Server) petCommandOnSpellCast(mapID, instanceID uint32, petGUID uint64) uint8 {
	if s == nil || petGUID == 0 {
		return PetCommandStay
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion := s.motionMapLocked(mapID, instanceID)[petGUID]
	if motion == nil {
		return PetCommandStay
	}
	prev := motion.PetCommand
	motion.PetCommand = PetCommandAttack
	// DoAttack clears the charm flags (PetAI.cpp:420-421): a
	// spell-cast attack order ends any return-to-owner in progress.
	// The spell arm also clears IsAtStay (PetHandler.cpp:304-310).
	motion.PetReturning = false
	motion.PetAtStay = false
	return prev
}

// restorePetCommand restores the pet's command state after a failed
// action-bar spell cast (PetHandler.cpp:380-382: SetIsCommandAttack(false);
// the AI resets the rest after a successful AttackStart).
func (s *Server) restorePetCommand(mapID, instanceID uint32, petGUID uint64, prev uint8) {
	if s == nil || petGUID == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil {
		motion.PetCommand = prev
	}
}

// switchPetVictim mirrors the forced victim switch after SPELL_CAST_OK in
// the pet action-bar spell arm (PetHandler.cpp:351-365): PetAI::AttackStart
// onto the spell's unit target when it differs from the current victim.
func (s *Server) switchPetVictim(ctx context.Context, mapID, instanceID uint32, petGUID, targetGUID uint64) {
	if s == nil || petGUID == 0 || targetGUID == 0 {
		return
	}
	s.motionMu.Lock()
	var engagedMotion *creatureMotion
	if motion := s.motionMapLocked(mapID, instanceID)[petGUID]; motion != nil {
		if !motion.InCombat {
			engagedMotion = motion
		}
		motion.TargetGUID = targetGUID
		motion.InCombat = true
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_ENTER_COMBAT (1): a victim switch onto an
	// idle pet is a fresh engage (ElunaCreatureAI::JustEngagedWith twin);
	// a mid-fight switch fires no new event, matching C++.
	if engagedMotion != nil {
		s.firePetEnterCombat(ctx, engagedMotion, targetGUID)
	}
}

// onPetToggleAutocast enables or disables auto-cast for a pet spell.
func (s *Server) onPetToggleAutocast(mapID, instanceID uint32, petGUID uint64, spellID uint32, enable bool) {
	if s == nil || petGUID == 0 || spellID == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion := s.motionMapLocked(mapID, instanceID)[petGUID]
	if motion == nil {
		return
	}
	if motion.PetID != 0 {
		// Pet::ToggleAutocast (Pet.cpp:1792-1827): the spell must be
		// autocastable (SpellInfo::IsAutocastable, SpellInfo.cpp:
		// 1101-1108 — not passive and without
		// SPELL_ATTR1_UNAUTOCASTABLE_BY_PET) and known by the pet;
		// otherwise the toggle is ignored.
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(spellID); err != nil || !found ||
				spell.Attributes&spellAttributePassive != 0 ||
				spell.AttributesEx&spellAttr1UnautocastableByPet != 0 {
				return
			}
		}
		known := false
		for _, sp := range motion.Spells {
			if sp == spellID {
				known = true
				break
			}
		}
		if !known {
			return
		}
	} else {
		// CharmInfo::ToggleCreatureAutocast (Unit.cpp:10104-10112):
		// the only spell gate is passive, and the flip lands only on
		// a _charmspells entry — a possess-initialized creature (no
		// _charmspells), a spell past the first MAX_SPELL_CHARM
		// template slots, or another rank of a charm spell toggles
		// nothing, while an unautocastable charm spell set to
		// ACT_ENABLED on the bar does autocast (PetAI reads
		// _charmspells ACT_ENABLED entries, Creature.cpp:2973-2979).
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(spellID); err != nil || !found ||
				spell.Attributes&spellAttributePassive != 0 {
				return
			}
		}
		member := false
		for _, id := range motion.CharmSpellIDs {
			if id == spellID {
				member = true
				break
			}
		}
		if !member {
			return
		}
	}

	foundIdx := -1
	for i, sp := range motion.AutocastSpells {
		if sp == spellID {
			foundIdx = i
			break
		}
	}
	if enable && foundIdx == -1 {
		motion.AutocastSpells = append(motion.AutocastSpells, spellID)
	} else if !enable && foundIdx != -1 {
		motion.AutocastSpells = append(motion.AutocastSpells[:foundIdx], motion.AutocastSpells[foundIdx+1:]...)
	}
}

// luaUnitObjectForGUID resolves a GUID to the Lua object Eluna pushes for a
// hook argument: an online player session becomes the player object, a live
// creature motion becomes the creature object, anything else is nil (Eluna
// pushes nullptr). It mirrors the target resolution in
// fireCreatureSpellHitTarget (boss_ai.go).
func (s *Server) luaUnitObjectForGUID(mapID, instanceID uint32, guid uint64) any {
	if s == nil || guid == 0 {
		return nil
	}
	if ts := s.findSessionByGUID(guid); ts != nil && ts.player != nil {
		return ts.luaPlayer()
	}
	if tm := s.findCreatureMotion(mapID, instanceID, guid); tm != nil {
		return s.luaMotionCreature(tm)
	}
	return nil
}

// luaUnitObjectForGUIDSameMap is luaUnitObjectForGUID with the
// ObjectAccessor::GetUnit map scope (ObjectAccessor.cpp:187-215):
// a player owner/charmer-or-owner on another map/instance resolves
// nil, as does a creature motion outside the map/instance registry.
// The GetOwner bridges (Object.cpp:2203-2206) ride this; the
// charmer-pointer twins keep the unscoped luaUnitObjectForGUID.
func (s *Server) luaUnitObjectForGUIDSameMap(mapID, instanceID uint32, guid uint64) any {
	if s == nil || guid == 0 {
		return nil
	}
	if ts := s.findSessionByGUID(guid); ts != nil && ts.player != nil {
		if ts.player.Map != mapID || ts.player.InstanceID != instanceID {
			return nil
		}
		return ts.luaPlayer()
	}
	if tm := s.findCreatureMotion(mapID, instanceID, guid); tm != nil {
		return s.luaMotionCreature(tm)
	}
	return nil
}

// controlledMinionInCombat is the Unit::UpdatePetCombatState scan
// (Unit.cpp:8992-9008): any m_Controlled minion in combat. The
// UNIT_FLAG_PET_IN_COMBAT wire bit derives from it in the values
// builders instead of a maintained flag word, so the C++ call sites
// (SetMinion/SetCharm tails, Unit.cpp:6181/6289, and CombatManager::
// UpdateOwnerCombatState's master leg, CombatManager.cpp:414-415, plus
// RemoveAllControlled's clear, Unit.cpp:6402) need no Go twins — every
// build re-derives from the live minion set, and death/despawn/dismiss
// clear the bit at the next build exactly as the maintained flag would.
// IsInCombat is the UNIT_FLAG_IN_COMBAT bit (Unit.h:1049); Go's twin is
// the InCombat latch OR that bit in the stored flag word (the pets.go
// convention — a script/template-set bit counts, like C++). A dead
// minion never counts: C++ purges its combat refs on death, clearing
// the flag, so a stale latch on a corpse must not hold the owner's bit.
// DELTAS: a charmed PLAYER minion has no motion record and is missed
// (player charm is unmodeled — lua_player GetCharmerGUID reads 0), and
// controlled motions on another map/instance are missed (C++ walks
// pointers; in practice charm/minion bonds break on map change).
func (s *Server) controlledMinionInCombat(mapID, instanceID uint32, guid uint64) bool {
	if s == nil || guid == 0 {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return s.controlledMinionInCombatLocked(mapID, instanceID, guid)
}

func (s *Server) controlledMinionInCombatLocked(mapID, instanceID uint32, guid uint64) bool {
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m != nil && m.Health > 0 && (m.InCombat || m.UnitFlags&unitFlagInCombat != 0) && motionControlledBy(m, guid) {
			return true
		}
	}
	return false
}

// controlledMinionInCombatTry is controlledMinionInCombat for values
// builders that may run under motionMu: ok=false when the lock is
// held, and the caller leaves the bit unfolded for that one packet
// (the tick reconciler pushes the correct value within a tick).
func (s *Server) controlledMinionInCombatTry(mapID, instanceID uint32, guid uint64) (inCombat, ok bool) {
	if s == nil || guid == 0 {
		return false, true
	}
	if !s.motionMu.TryLock() {
		return false, false
	}
	defer s.motionMu.Unlock()
	return s.controlledMinionInCombatLocked(mapID, instanceID, guid), true
}

// petChasingTarget is the PetAI leg of UNIT_FLAG_PET_IN_COMBAT: on a
// player pet (and a charmed creature, which runs PetAI via
// Unit::UpdateCharmAI, Unit.cpp:9884) the bit means "actively going
// after a target" — set by PetAI::DoAttack on a successful Attack
// (PetAI.cpp:415), cleared by HandleReturnMovement (PetAI.cpp:405).
// UpdatePetCombatState asserts !IsPet for exactly this split
// (Unit.cpp:8994). Go maintains no stored bit, so the chasing state
// derives from the live target: a pet/charmed motion with a victim it
// is not returning from. A script/template-set stored bit also counts
// while not returning (C++ SetFlag persists until the return clear).
// DELTA: a non-pet guardian without a PetID stamp (no controllable-
// guardian mask twin) takes only the minion-scan leg below, where C++
// PetAI::Permissible (PetAI.cpp:34-43) would give a controllable
// guardian the chasing leg too.
func petChasingTarget(motion *creatureMotion) bool {
	if motion == nil || motion.Health == 0 || motion.PetReturning {
		return false
	}
	if !motionIsPet(motion) && !motion.Charmed {
		return false
	}
	return motion.TargetGUID != 0 || motion.UnitFlags&unitFlagPetInCombat != 0
}

// unitPetInCombatFlag is the full UNIT_FLAG_PET_IN_COMBAT value for a
// unit (UnitDefines.h:135): the PetAI chasing leg for pets/charmed
// creatures OR the UpdatePetCombatState minion scan for every other
// unit — creature owners included (a boss whose guardian add is in
// combat carries the bit in C++, SetMinion/CombatManager call sites
// make no player-only distinction). motion may be nil (a player, or a
// creature with no live motion); the scan leg still applies by guid.
func (s *Server) unitPetInCombatFlag(mapID, instanceID uint32, guid uint64, motion *creatureMotion) bool {
	if petChasingTarget(motion) {
		return true
	}
	return s.controlledMinionInCombat(mapID, instanceID, guid)
}

// foldPetInCombatFlag sets or clears the derived UNIT_FLAG_PET_IN_COMBAT
// bit over a stored flag word.
func foldPetInCombatFlag(flags uint32, inCombat bool) uint32 {
	if inCombat {
		return flags | unitFlagPetInCombat
	}
	return flags &^ unitFlagPetInCombat
}

// updatePetCombatFlags is the push leg of the derived flag: C++
// SetFlag/RemoveFlag in UpdatePetCombatState (and PetAI::DoAttack /
// HandleReturnMovement) mark UNIT_FIELD_FLAGS dirty, so viewers see
// the flip on the next update tick. Derivation at build time alone
// would leave the client bit stale until some unrelated values build,
// so the world tick reconciles the derived value against the last
// pushed one per player/creature and broadcasts a flags update on a
// flip — minion enter/leave combat, death, despawn, dismiss and
// charm changes all surface within one tick, like the dirty-field
// broadcast. The owner set is the motionControlledBy inversion (a
// controlled minion in combat marks its charmer and, for Minion
// shapes, its owner), computed in one pass per instance instead of a
// scan per unit.
func (s *Server) updatePetCombatFlags() {
	if s == nil {
		return
	}
	type playerRef struct {
		sess     *session
		guid     uint64
		mapID    uint32
		instance uint32
		flags    uint32
	}
	s.sessionsMu.RLock()
	players := make([]playerRef, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			players = append(players, playerRef{sess, sess.player.GUID, sess.player.Map, sess.player.InstanceID, sess.player.UnitFlags})
		}
	}
	s.sessionsMu.RUnlock()

	type creatureRef struct {
		mapID    uint32
		instance uint32
		guid     uint64
		flags    uint32
	}
	var creatures []creatureRef
	ownerSets := make(map[instanceAdmissionKey]map[uint64]bool)
	s.motionMu.Lock()
	for key, motions := range s.instanceCreatureMotion {
		owners := make(map[uint64]bool)
		for _, m := range motions {
			if m == nil || m.Health == 0 || !(m.InCombat || m.UnitFlags&unitFlagInCombat != 0) {
				continue
			}
			if m.CharmerGUID != 0 {
				owners[m.CharmerGUID] = true
			}
			if motionIsMinionShape(m) {
				if owner := motionOwnerGUID(m); owner != 0 {
					owners[owner] = true
				}
			}
		}
		ownerSets[key] = owners
		for _, m := range motions {
			if m == nil {
				continue
			}
			derived := owners[m.GUID] || petChasingTarget(m)
			if derived != m.petCombatFlagSent {
				m.petCombatFlagSent = derived
				creatures = append(creatures, creatureRef{key.MapID, key.InstanceID, m.GUID, m.UnitFlags})
			}
		}
	}
	s.motionMu.Unlock()

	for _, c := range creatures {
		s.broadcastCreatureValuesUpdateInInstance(c.mapID, c.instance, c.guid, map[int]uint32{unitFieldFlags: c.flags})
	}
	for _, p := range players {
		derived := ownerSets[instanceAdmissionKey{MapID: p.mapID, InstanceID: p.instance}][p.guid]
		if derived != p.sess.petCombatFlagSent {
			p.sess.petCombatFlagSent = derived
			p.sess.sendPlayerValuesUpdate(map[int]uint32{unitFieldFlags: p.flags})
		}
	}
}

// minionsByEntry mirrors Unit::GetAllMinionsByEntry (Unit.cpp:6184-6194):
// the owner's m_Controlled members with the entry that IsSummon().
// m_Controlled membership is the Minion-subclass shape (PetID pet,
// IsMinion/IsGuardian/IsTotem/IsPuppet stamps — SetMinion inserts only
// Minion shapes, TemporarySummon.cpp:359; SetCharm inserts charmed
// units, Unit.cpp:6240) under either the owner leg (motionOwnerGUID,
// charm-proof) or the charmer leg; the shape gate is the IsSummon()
// leg, so pure TempSummons (Lua/SmartAI adds, default-leg spell
// summons — never in m_Controlled) and charmed wild victims stay out,
// while pets and totems list. No health gate: C++ keeps dead minions
// in m_Controlled until despawn and IsAIEnabled (Unit.h:762) is only a
// nil-AI check, so a dead motion still lists and the cast path fizzles
// it, like C++ Spell::CheckCast on a dead caster. GUID-sorted for
// determinism (the GetCreaturesInGrid convention); the C++
// m_Controlled order is insertion order. Backs the lich-pet aura proc
// (spell_generic.cpp:1893-1920).
func (s *Server) minionsByEntry(mapID, instanceID uint32, ownerGUID uint64, entry uint32) []*creatureMotion {
	if s == nil || ownerGUID == 0 {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	var found []*creatureMotion
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m.GUID == ownerGUID || m.Entry != entry ||
			!(m.PetID != 0 || m.IsMinion || m.IsGuardian || m.IsTotem || m.IsPuppet) ||
			(motionOwnerGUID(m) != ownerGUID && m.CharmerGUID != ownerGUID) {
			continue
		}
		found = append(found, m)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].GUID < found[j].GUID })
	return found
}

// removeAllMinionsByEntry mirrors Unit::RemoveAllMinionsByEntry
// (Unit.cpp): every IsSummon minion of the owner with the entry is
// despawned, GUID order (the minionsByEntry order), through the
// shared despawnCreatureMotion path (destroy broadcast, temp-summon
// event-20 leg, respawn bookkeeping). A minion already gone reads
// as a no-op inside the despawn.
func (s *Server) removeAllMinionsByEntry(ctx context.Context, mapID, instanceID uint32, ownerGUID uint64, entry uint32) {
	if s == nil {
		return
	}
	owner := s.findSessionByGUID(ownerGUID)
	for _, m := range s.minionsByEntry(mapID, instanceID, ownerGUID, entry) {
		// Unit::RemoveFromWorld minion leg (Unit.cpp:6137-6139, reached via
		// TempSummon::UnSummon from RemoveAllMinionsByEntry, Unit.cpp:6196):
		// unsummoning a minion created by a cooldown-started-on-event spell
		// releases the owner's infinity cooldown via SendCooldownEvent.
		// Read the creating spell before the despawn, like the
		// expireTempSummonGuardian twin; a zero value means no creating
		// spell and no release.
		if owner != nil && m.PetID != 0 && s.CharactersStore != nil && s.CharactersStore.DB != nil && s.Data != nil {
			var createdBySpell int64
			if err := s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", m.PetID, ownerGUID).Scan(&createdBySpell); err == nil && createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) {
				if minionSpell, found, serr := s.Data.Spell(uint32(createdBySpell)); serr == nil && found && s.spellIsCooldownStartedOnEvent(minionSpell) {
					owner.sendSpellCooldownEvent(minionSpell)
				}
			}
		}
		// Pet::UnSummon routes to Pet::Remove(PET_SAVE_NOT_IN_SLOT)
		// (TemporarySummon.cpp:270-275): the row pet leaves through the
		// owner session's unsummon, not the generic despawn.
		if m.PetID != 0 && owner != nil && owner.player != nil && owner.player.PetGUID == m.GUID {
			owner.unsummonPet(ctx, petSaveNotInSlot)
			continue
		}
		s.despawnCreatureMotion(ctx, m.Map, m.InstanceID, m.GUID)
	}
}

// motionInControlledSet is the Unit::m_Controlled membership test
// (Unit.h:762): SetCharm inserts charmed units (Unit.cpp:6240, wild
// victims included, no shape gate) and SetMinion inserts Minion shapes
// only (TemporarySummon.cpp:359 — PetID pet, IsMinion/IsGuardian/
// IsTotem/IsPuppet stamps) under the owner leg (motionOwnerGUID, the
// charm-proof UNIT_FIELD_SUMMONEDBY read). A pure TempSummon carrying
// only OwnerGUID is in neither set in C++ and stays out.
func motionInControlledSet(m *creatureMotion, ownerGUID uint64) bool {
	if m == nil || ownerGUID == 0 || m.GUID == ownerGUID {
		return false
	}
	if m.CharmerGUID == ownerGUID {
		return true
	}
	return motionOwnerGUID(m) == ownerGUID &&
		(m.PetID != 0 || m.IsMinion || m.IsGuardian || m.IsTotem || m.IsPuppet)
}

// controlledUnits mirrors the Unit::m_Controlled iteration (Unit.h:762):
// every creature motion in the same map+instance in the owner's
// controlled set (motionInControlledSet), GUID-sorted. Callers apply
// the C++ predicate (alive, type, distance).
func (s *Server) controlledUnits(mapID, instanceID uint32, ownerGUID uint64) []*creatureMotion {
	if s == nil || ownerGUID == 0 {
		return nil
	}
	botTotems := s.botTotemGUIDSet()
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	var found []*creatureMotion
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if !motionInControlledSet(m, ownerGUID) || botTotems[m.GUID] {
			continue
		}
		found = append(found, m)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].GUID < found[j].GUID })
	return found
}

// firstControlledGUID mirrors Unit::GetFirstControlled (Unit.cpp:6367):
// the charmed unit first, else the SUMMON-slot unit. Go conflates the
// SUMMON slot with PetGUID (known carry), so a guardian occupying the
// slot reads as the pet. A stale CharmedGUID whose motion no longer
// resolves falls through to the pet, like GetCharmed returning null.
// DELTA: a creature owner returns 0 — Go keeps no creature-side
// CharmedGUID/SUMMON-slot state to resolve (carry); a charmed player
// has no motion and likewise falls through to the pet.
func (s *Server) firstControlledGUID(mapID, instanceID uint32, ownerGUID uint64) uint64 {
	if s == nil || ownerGUID == 0 {
		return 0
	}
	sess := s.findSessionByGUID(ownerGUID)
	if sess == nil || sess.player == nil {
		return 0
	}
	if guid := sess.player.CharmedGUID; guid != 0 && s.findCreatureMotion(mapID, instanceID, guid) != nil {
		return guid
	}
	if guid := sess.player.PetGUID; guid != 0 && s.findCreatureMotion(mapID, instanceID, guid) != nil {
		return guid
	}
	return 0
}

// removeAllControlled mirrors Unit::RemoveAllControlled (Unit.cpp:6378):
// a player owner stops casting charm first (StopCastingCharm), then the
// controlled set drains — a charmed unit loses its charm auras
// (RemoveCharmAuras types 6/2/177 plus MOD_POSSESS_PET, with the
// force-uncharm fallback for an aura-less charm; a puppet despawns,
// the StopCastingCharm puppet leg), an owned summon unsummons (the
// PetGUID pet through unsummonPet NOT_IN_SLOT, a slotted totem through
// destroyTotemGUID, anything else through despawnCreatureMotion).
// Snapshot-repeat-until-empty, bounded: a release can cascade (totem
// minions, charm-remove summons), and a unit that refuses to leave
// breaks the loop instead of spinning. The C++ TC_LOG_FATAL tail
// (pet/minion/charm GUID still set) is a log line here; a stale
// CharmedGUID whose motion is gone clears instead. Map-scoped: a
// controlled unit on another map/instance is missed (C++ walks
// pointers) and the fatal-check log names the leftover.
func (s *Server) removeAllControlled(ctx context.Context, mapID, instanceID uint32, ownerGUID uint64) {
	if s == nil || ownerGUID == 0 {
		return
	}
	ownerSess := s.findSessionByGUID(ownerGUID)
	if ownerSess != nil && ownerSess.player != nil {
		ownerSess.stopCastingCharm(ctx)
	}
	// Bot totems are not in the master player's controlled list or
	// summon slots (TemporarySummon.cpp:205-211, :341-360): master
	// death/logout/teleport must not unsummon them — Totem::Update
	// keys on the bot creator's death instead (Totem.cpp:41-52),
	// swept in sweepDepartingCreatureControlled.
	botTotems := s.botTotemGUIDSet()
	for iter := 0; iter < 64; iter++ {
		type controlledUnit struct {
			guid    uint64
			charmed bool
			puppet  bool
			totem   bool
		}
		var batch []controlledUnit
		s.motionMu.Lock()
		for _, m := range s.motionMapLocked(mapID, instanceID) {
			if motionInControlledSet(m, ownerGUID) && !botTotems[m.GUID] {
				batch = append(batch, controlledUnit{guid: m.GUID, charmed: m.CharmerGUID == ownerGUID, puppet: m.IsPuppet, totem: m.IsTotem})
			}
		}
		s.motionMu.Unlock()
		if len(batch) == 0 {
			break
		}
		sort.Slice(batch, func(i, j int) bool { return batch[i].guid < batch[j].guid })
		progress := false
		for _, unit := range batch {
			// Re-check membership: an earlier release in this batch
			// (totem cascade, charm-remove) may already have taken it.
			m := s.findCreatureMotion(mapID, instanceID, unit.guid)
			if m == nil {
				progress = true
				continue
			}
			s.motionMu.Lock()
			still := motionInControlledSet(m, ownerGUID)
			charmed := m.CharmerGUID == ownerGUID
			s.motionMu.Unlock()
			if !still {
				progress = true
				continue
			}
			switch {
			case charmed && unit.puppet:
				s.despawnCreatureMotion(ctx, mapID, instanceID, unit.guid)
			case charmed:
				key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: unit.guid}
				for _, auraType := range charmAuraTypes {
					s.removeCreatureAurasByType(key, auraType)
				}
				s.uncharmCreature(key, ownerGUID)
			case ownerSess != nil && ownerSess.player != nil && ownerSess.player.PetGUID == unit.guid:
				// Pet::UnSummon routes to Pet::Remove
				// (PET_SAVE_NOT_IN_SLOT) (TemporarySummon.cpp:270-275).
				ownerSess.unsummonPet(ctx, petSaveNotInSlot)
			case unit.totem && ownerSess != nil && ownerSess.player != nil && ownerSess.totemSlotForGUID(unit.guid) >= 0:
				ownerSess.destroyTotemGUID(uint8(ownerSess.totemSlotForGUID(unit.guid)), unit.guid)
			default:
				s.despawnCreatureMotion(ctx, mapID, instanceID, unit.guid)
				if ownerSess != nil && ownerSess.player != nil && ownerSess.player.CritterGUID == unit.guid {
					ownerSess.deleteCritterRow(ctx, ownerSess.player.CritterPetID)
					ownerSess.player.CritterGUID = 0
					ownerSess.player.CritterPetID = 0
					ownerSess.sendPlayerUpdate()
				}
			}
			if after := s.findCreatureMotion(mapID, instanceID, unit.guid); after == nil {
				progress = true
			} else {
				s.motionMu.Lock()
				progress = progress || !motionInControlledSet(after, ownerGUID)
				s.motionMu.Unlock()
			}
		}
		if !progress {
			s.debug("removeAllControlled: controlled set did not drain", "owner", ownerGUID, "remaining", len(batch))
			break
		}
	}
	if ownerSess == nil || ownerSess.player == nil {
		return
	}
	// Unit.cpp:6393-6398 fatal-check analog.
	if guid := ownerSess.player.PetGUID; guid != 0 {
		s.debug("removeAllControlled: pet GUID still set", "owner", ownerGUID, "pet", guid)
	}
	if guid := ownerSess.player.CharmedGUID; guid != 0 {
		if s.findCreatureMotion(mapID, instanceID, guid) == nil {
			ownerSess.player.CharmedGUID = 0
			ownerSess.sendPlayerUpdate()
		} else {
			s.debug("removeAllControlled: charmed GUID still set", "owner", ownerGUID, "charmed", guid)
		}
	}
	if guid := ownerSess.player.CritterGUID; guid != 0 {
		s.debug("removeAllControlled: critter GUID still set", "owner", ownerGUID, "critter", guid)
	}
}

// attackersOf mirrors Unit::getAttackers (Unit.h): the GUIDs of the units
// with this unit as victim — creature motions whose current victim is
// the unit plus player sessions whose attackTarget is the unit, in the
// same map+instance, GUID-sorted and deduplicated (m_attackers is a
// std::set, Unit.cpp:5617-5625). Membership is current-victim based in
// both engines: a threat holder attacking someone else does not read
// here in C++ either. DELTA: motion.TargetGUID is also the threat
// reseat victim, so a creature that AttackStop()ed can re-read as an
// attacker after a threat reseat without a fresh Attack().
func (s *Server) attackersOf(mapID, instanceID uint32, guid uint64) []uint64 {
	if s == nil || guid == 0 {
		return nil
	}
	var found []uint64
	s.motionMu.Lock()
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m.GUID != guid && m.TargetGUID == guid {
			found = append(found, m.GUID)
		}
	}
	s.motionMu.Unlock()
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		if sess.attackTarget == guid && sess.playerGUID != 0 && sess.playerGUID != guid {
			found = append(found, sess.playerGUID)
		}
	}
	s.sessionsMu.RUnlock()
	sort.Slice(found, func(i, j int) bool { return found[i] < found[j] })
	out := found[:0]
	for _, guid := range found {
		if len(out) == 0 || out[len(out)-1] != guid {
			out = append(out, guid)
		}
	}
	return out
}

// combatRefPartners approximates the CombatManager ref set of a unit
// (CombatManager.h:110-112): everyone in a combat relationship with it,
// from the Go model — its own threat entries, owners whose threat
// table carries it, current attackers, and (for a player) its own
// attackTarget. GUID-sorted, deduplicated, self excluded.
func (s *Server) combatRefPartners(mapID, instanceID uint32, guid uint64) []uint64 {
	if s == nil || guid == 0 {
		return nil
	}
	seen := map[uint64]bool{guid: true}
	var out []uint64
	add := func(other uint64) {
		if other != 0 && !seen[other] {
			seen[other] = true
			out = append(out, other)
		}
	}
	for _, attacker := range s.attackersOf(mapID, instanceID, guid) {
		add(attacker)
	}
	if sess := s.findSessionByGUID(guid); sess != nil {
		add(sess.attackTarget)
	}
	s.motionMu.Lock()
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m == nil || m.ThreatMgr == nil {
			continue
		}
		if m.GUID == guid {
			for _, entry := range m.ThreatMgr.SortedEntries() {
				add(entry.VictimGUID)
			}
		} else if m.ThreatMgr.HasVictim(guid) {
			add(m.GUID)
		}
	}
	s.motionMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// attackerForHelper is Unit::getAttackerForHelper (Unit.cpp:5627-5647):
// engaged gate, then the current victim (a pet/possessed unit's
// commanded victim only when a combat ref with it exists), then the
// ref fallback in C++ priority — own PvP refs, charmer/owner PvP refs,
// own PvE refs, owner PvE refs. PvP means both sides player-controlled
// (CombatManager.cpp:220-230). The C++ pick is unordered_map::begin()
// (arbitrary); Go picks the lowest GUID in the tier, documented. No
// dead/range/visibility filtering, matching C++.
func (s *Server) attackerForHelper(mapID, instanceID uint32, guid uint64) uint64 {
	if s == nil || guid == 0 {
		return 0
	}
	var victim, owner uint64
	engaged, petOrPossessed := false, false
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		victim = sess.attackTarget
		engaged = victim != 0 || sess.player.UnitFlags&unitFlagInCombat != 0
	} else if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		s.motionMu.Lock()
		victim, engaged = motion.TargetGUID, motion.InCombat
		// Unit::getAttackerForHelper (Unit.cpp:5633): the combat-ref
		// requirement keys on IsPet || GetPlayerMovingMe — plain charm
		// never SetMovedUnit, so only a possessed motion qualifies.
		petOrPossessed = motionIsPet(motion) || motion.Possessed
		owner = motion.CharmerGUID
		if owner == 0 {
			owner = motion.OwnerGUID
		}
		s.motionMu.Unlock()
	} else {
		return 0
	}
	if !engaged {
		return 0
	}
	ownRefs := s.combatRefPartners(mapID, instanceID, guid)
	if victim != 0 {
		if !petOrPossessed {
			return victim
		}
		for _, ref := range ownRefs {
			if ref == victim {
				return victim
			}
		}
	}
	pick := func(refs []uint64, ownerGUID uint64, wantPvP bool) uint64 {
		ownerPC := s.threatVictimIsPlayerControlled(mapID, instanceID, ownerGUID)
		for _, ref := range refs {
			isPvP := ownerPC && s.threatVictimIsPlayerControlled(mapID, instanceID, ref)
			if isPvP == wantPvP {
				return ref
			}
		}
		return 0
	}
	if got := pick(ownRefs, guid, true); got != 0 {
		return got
	}
	var ownerRefs []uint64
	if owner != 0 {
		ownerRefs = s.combatRefPartners(mapID, instanceID, owner)
		if got := pick(ownerRefs, owner, true); got != 0 {
			return got
		}
	}
	if got := pick(ownRefs, guid, false); got != 0 {
		return got
	}
	if owner != 0 {
		return pick(ownerRefs, owner, false)
	}
	return 0
}

// petReceiveEmote is PetAI::ReceiveEmote (PetAI.cpp:548-572): a DK ghoul
// answers its owner's /cower, /angry, /glare and /soothe with an emote
// command — OMNICAST_GHOUL on cower/soothe, the stun pose on angry/glare.
// The owner gate (GetOwnerGUID), the pet gate (IsPet(): PetID != 0 —
// a guardian ghoul shares entry 26125 but is no Pet) and the ghoul
// gate (IsPetGhoul: entry 26125, TemporarySummon.h:26,81) all apply;
// the Risen Ally (30230) is not a ghoul and takes no arm. Unit::HandleEmoteCommand (Unit.cpp:1610-
// 1616) sends SMSG_EMOTE (u32 emote + u64 guid) to the visibility set,
// the PerformEmote twin. ChatHandler.cpp:740-742 fires AI()->ReceiveEmote
// for any creature target with an AI, so this arm rides the same dispatch
// as the Lua ev8 + SmartAI arms in handleTextEmote.
func (s *Server) petReceiveEmote(motion *creatureMotion, playerGUID uint64, textEmote uint32) {
	if s == nil || motion == nil || playerGUID == 0 {
		return
	}
	s.motionMu.Lock()
	entry, ownerGUID := motion.Entry, motion.OwnerGUID
	petID := motion.PetID
	guid, mapID, instanceID := motion.GUID, motion.Map, motion.InstanceID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	s.motionMu.Unlock()
	if entry != 26125 || petID == 0 || ownerGUID == 0 || ownerGUID != playerGUID {
		return
	}
	var emote uint32
	switch textEmote {
	case 28, 134: // TEXT_EMOTE_COWER, TEXT_EMOTE_SOOTHE (SharedDefines.h:1706,1812)
		emote = 434 // EMOTE_ONESHOT_OMNICAST_GHOUL (SharedDefines.h:2071)
	case 3, 46: // TEXT_EMOTE_ANGRY, TEXT_EMOTE_GLARE (SharedDefines.h:1681,1724)
		emote = 64 // EMOTE_STATE_STUN (SharedDefines.h:1983)
	default:
		return
	}
	pkt := protocol.NewBuffer(12)
	pkt.WriteU32(emote)
	pkt.WriteU64(guid)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), pkt.Bytes(), mapID, instanceID, x, y, z, phase)
}

// triggerPetDefensive triggers the owner's controlled creatures into attack
// mode when the owner either attacks (assist) or takes damage (defend).
// Mirrors TrinityCore PetAI::OwnerAttackedBy / PetAI::OwnerAttacked
// (PetAI.cpp:240-310) and the base CreatureAI::OnOwnerCombatInteraction
// (CreatureAI.cpp:126-133): both fire for every non-passive controlled
// creature with no live victim, regardless of react state or command —
// defensive-only/follow-only gating is not in the C++.
// (PetAI::_AttackStart: stay-commanded pets attack without chasing.)
//
// hookEvent is the Eluna creature hook fired for each pet that engages,
// with the other party as the extra argument, or 0 for no hook:
// CREATURE_EVENT_ON_OWNER_ATTACKED (12, Eluna::OwnerAttacked,
// CreatureHooks.cpp:323-329, fired from Unit::Attack and Spell::_cast) when
// the owner is the attacker, CREATURE_EVENT_ON_OWNER_ATTACKED_AT (13,
// Eluna::OwnerAttackedBy, CreatureHooks.cpp:314-321, fired from
// Unit::DealDamage, Unit.cpp:728-733) when the owner is the victim. A true
// return vetoes that pet's engage, mirroring the C++
// `if (!sEluna->OwnerAttacked(...)) ScriptedAI::OwnerAttacked(...)` gate
// over the default engage. The hook fires outside the motion lock (handlers
// re-enter it, see the enter-combat hook); the engage re-validates under the
// lock, so a pet that died, despawned, or gained a victim in between is
// skipped. Only engaging pets fire the hook: C++ fires it ahead of the
// default's guards, but Go's controlled creatures are PetAI-modeled (the
// hook has no PetAI call chain), so the hook gates the PetAI engage.
func (s *Server) triggerPetDefensive(ctx context.Context, mapID, instanceID uint32, ownerGUID, targetGUID uint64, hookEvent int) {
	if s == nil || ownerGUID == 0 || targetGUID == 0 || ownerGUID == targetGUID {
		return
	}
	// PetAI::CanAttack stay leg (PetAI.cpp:518-519) needs the target's
	// position before either motionMu pass below — resolved once here,
	// outside both locks, so the per-pet range test never takes a
	// session/motion lookup under motionMu.
	tx, ty, tz, tReach, tFound := s.petTargetPosition(mapID, instanceID, targetGUID)
	var cands []uint64
	s.motionMu.Lock()
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m.OwnerGUID != ownerGUID || m.Health == 0 {
			continue
		}
		// PetAI::OwnerAttackedBy / PetAI::OwnerAttacked: passive pets don't
		// do anything; a pet with a live victim does not disengage
		// (PetAI::AttackStart's victim-alive guard).
		if m.PetReact == PetReactPassive {
			continue
		}
		if m.TargetGUID != 0 && m.InCombat {
			continue
		}
		// PetAI::CanAttack returning arm (PetAI.cpp:514-515) via
		// _AttackStart (PetAI.cpp:268): a pet returning to its owner
		// on a follow command cannot start an attack.
		if m.PetReturning && m.PetCommand == PetCommandFollow {
			continue
		}
		// PetAI::CanAttack stay leg (PetAI.cpp:518-519) via _AttackStart
		// (PetAI.cpp:268): a stay-commanded pet engages only a target
		// within melee range; out of range it never acquires the victim
		// (an explicit attack order replaces Stay with PetCommandAttack
		// in Go, so IsCommandAttack never reaches this gate).
		if m.PetCommand == PetCommandStay && tFound && float32(distance3D(m.X, m.Y, m.Z, tx, ty, tz)) > float32(calcMeleeRange(m.CombatReach, tReach)) {
			continue
		}
		cands = append(cands, m.GUID)
	}
	s.motionMu.Unlock()
	vetoed := make(map[uint64]bool, len(cands))
	if hookEvent != 0 {
		for _, guid := range cands {
			m := s.findCreatureMotion(mapID, instanceID, guid)
			if m == nil {
				vetoed[guid] = true
				continue
			}
			if s.fireCreatureLuaEvent(ctx, m, hookEvent, s.luaUnitObjectForGUID(mapID, instanceID, targetGUID)) {
				vetoed[guid] = true
			}
		}
	}
	s.motionMu.Lock()
	type petEngage struct {
		motion     *creatureMotion
		targetGUID uint64
	}
	var entered []petEngage
	for _, guid := range cands {
		if vetoed[guid] {
			continue
		}
		m := s.motionMapLocked(mapID, instanceID)[guid]
		if m == nil || m.OwnerGUID != ownerGUID || m.Health == 0 {
			continue
		}
		if m.PetReact == PetReactPassive {
			continue
		}
		if m.TargetGUID != 0 && m.InCombat {
			continue
		}
		// PetAI::CanAttack returning arm (PetAI.cpp:514-515) via
		// _AttackStart (PetAI.cpp:268): a pet returning to its owner
		// on a follow command cannot start an attack.
		if m.PetReturning && m.PetCommand == PetCommandFollow {
			continue
		}
		// PetAI::CanAttack stay leg (PetAI.cpp:518-519), re-validated
		// at engage time like every guard above it.
		if m.PetCommand == PetCommandStay && tFound && float32(distance3D(m.X, m.Y, m.Z, tx, ty, tz)) > float32(calcMeleeRange(m.CombatReach, tReach)) {
			continue
		}
		if !m.InCombat {
			entered = append(entered, petEngage{motion: m, targetGUID: targetGUID})
		}
		m.TargetGUID = targetGUID
		m.InCombat = true
		m.Moving = m.PetCommand != PetCommandStay
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_ENTER_COMBAT (1): defensive pets engage via
	// PetAI::OwnerAttackedBy / OwnerAttacked (PetAI.cpp); binding-carrying
	// pets reach it through ElunaCreatureAI::JustEngagedWith. Fires only
	// for fresh engages, after the unlock.
	for _, e := range entered {
		s.growlPetSelfEngage(e.motion)
		s.firePetEnterCombat(ctx, e.motion, e.targetGUID)
	}
}

// triggerPetOwnerAttacked mirrors PetAI::OwnerAttacked (PetAI.cpp:292-312),
// called from Spell::_cast (Spell.cpp:3293-3304): when a player casts a
// harmful spell (DmgClass != SPELL_DAMAGE_CLASS_NONE, which is
// spellEntry->DefenseType in this TrinityCore version, SpellInfo.cpp:856),
// every controlled creature's AI is told the owner attacked the explicit unit
// target. Passive pets ignore the call, and a pet with a live victim does
// not disengage (PetAI::AttackStart's victim-alive guard); other pets start
// attacking the target. Go pets are creature motions with OwnerGUID set, so
// the motion-map scan replaces the m_Controlled loop; the DmgClass != NONE
// gate keeps non-damaging spells such as Hunter's Mark from triggering the
// pet (Spell.cpp:3301-3302).
//
// Eluna CREATURE_EVENT_ON_OWNER_ATTACKED (12, Eluna::OwnerAttacked,
// CreatureHooks.cpp:323-329) fires for each engaging pet ahead of the
// engage, with the spell target as the extra argument: the virtual
// OwnerAttacked call in Spell::_cast routes through ElunaCreatureAI for
// binding-carrying pets. A true return vetoes that pet's engage, mirroring
// the C++ `if (!sEluna->OwnerAttacked(...)) ScriptedAI::OwnerAttacked(...)`
// gate. The hook fires outside the motion lock (handlers re-enter it); the
// engage re-validates under the lock.
func (s *Server) triggerPetOwnerAttacked(ctx context.Context, mapID, instanceID uint32, ownerGUID, targetGUID uint64) {
	if s == nil || ownerGUID == 0 || targetGUID == 0 || ownerGUID == targetGUID {
		return
	}
	// PetAI::CanAttack stay leg (PetAI.cpp:518-519) needs the target's
	// position before either motionMu pass below — resolved once here,
	// outside both locks, so the per-pet range test never takes a
	// session/motion lookup under motionMu.
	tx, ty, tz, tReach, tFound := s.petTargetPosition(mapID, instanceID, targetGUID)
	var cands []uint64
	s.motionMu.Lock()
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m.OwnerGUID != ownerGUID || m.Health == 0 {
			continue
		}
		// PetAI::OwnerAttacked: passive pets don't do anything.
		if m.PetReact == PetReactPassive {
			continue
		}
		// PetAI::AttackStart: prevent the pet from disengaging from its
		// current target.
		if m.TargetGUID != 0 && m.InCombat {
			continue
		}
		// PetAI::CanAttack returning arm (PetAI.cpp:514-515) via
		// _AttackStart (PetAI.cpp:268): a pet returning to its owner
		// on a follow command cannot start an attack.
		if m.PetReturning && m.PetCommand == PetCommandFollow {
			continue
		}
		// PetAI::CanAttack stay leg (PetAI.cpp:518-519) via _AttackStart
		// (PetAI.cpp:268): a stay-commanded pet engages only a target
		// within melee range; out of range it never acquires the victim
		// (an explicit attack order replaces Stay with PetCommandAttack
		// in Go, so IsCommandAttack never reaches this gate).
		if m.PetCommand == PetCommandStay && tFound && float32(distance3D(m.X, m.Y, m.Z, tx, ty, tz)) > float32(calcMeleeRange(m.CombatReach, tReach)) {
			continue
		}
		cands = append(cands, m.GUID)
	}
	s.motionMu.Unlock()
	vetoed := make(map[uint64]bool, len(cands))
	for _, guid := range cands {
		m := s.findCreatureMotion(mapID, instanceID, guid)
		if m == nil {
			vetoed[guid] = true
			continue
		}
		if s.fireCreatureLuaEvent(ctx, m, scripting.CreatureEventOnOwnerAttacked, s.luaUnitObjectForGUID(mapID, instanceID, targetGUID)) {
			vetoed[guid] = true
		}
	}
	s.motionMu.Lock()
	var entered []*creatureMotion
	for _, guid := range cands {
		if vetoed[guid] {
			continue
		}
		m := s.motionMapLocked(mapID, instanceID)[guid]
		if m == nil || m.OwnerGUID != ownerGUID || m.Health == 0 {
			continue
		}
		if m.PetReact == PetReactPassive {
			continue
		}
		if m.TargetGUID != 0 && m.InCombat {
			continue
		}
		// PetAI::CanAttack returning arm (PetAI.cpp:514-515) via
		// _AttackStart (PetAI.cpp:268): a pet returning to its owner
		// on a follow command cannot start an attack.
		if m.PetReturning && m.PetCommand == PetCommandFollow {
			continue
		}
		// PetAI::CanAttack stay leg (PetAI.cpp:518-519), re-validated
		// at engage time like every guard above it.
		if m.PetCommand == PetCommandStay && tFound && float32(distance3D(m.X, m.Y, m.Z, tx, ty, tz)) > float32(calcMeleeRange(m.CombatReach, tReach)) {
			continue
		}
		if !m.InCombat {
			entered = append(entered, m)
		}
		m.TargetGUID = targetGUID
		m.InCombat = true
		// PetAI::DoAttack chase=false (PetAI.cpp:433-447): a
		// stay-commanded pet engages in place (MoveIdle), so Moving
		// stays false — the triggerPetDefensive form, not an
		// unconditional true (the next pursuit tick corrected this
		// transiently, but anything reading Moving between the trigger
		// and the tick saw a chase that never happens).
		m.Moving = m.PetCommand != PetCommandStay
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_ENTER_COMBAT (1): pets engage via
	// PetAI::OwnerAttacked (PetAI.cpp:292-312); binding-carrying pets
	// reach it through ElunaCreatureAI::JustEngagedWith. Fresh engages
	// only, fired after the unlock.
	for _, m := range entered {
		s.growlPetSelfEngage(m)
		s.firePetEnterCombat(ctx, m, targetGUID)
	}
}

// checkTempSummonExpiry twins the TempSummon::Update timed arms
// (TemporarySummon.cpp:66-170). TEMPSUMMON_TIMED_DESPAWN (2) decrements
// UNCONDITIONALLY — even in combat — and fires at spawn+lifetime
// (TemporarySummon.cpp:80-89). The TIMED_OR_DEAD (0) / TIMED_OR_CORPSE (1)
// / TIMED_DESPAWN_OUT_OF_COMBAT (3) arms freeze the timer while the
// summon is in combat: m_timer is reset to m_lifetime on every Update
// tick in combat (TemporarySummon.cpp:91-106, 133-168), so the expiry
// only runs once the summon leaves combat. The corpse/dead legs (4/5/6)
// never run a live timer here: types 1/4 unsummon at corpse and type 5
// runs its timer only while dead (checkDeadTempSummon below), while the
// spell-summon path only produces type 2.
// Returns true when the timer fired and the guardian was unsummoned — the
// caller must stop driving the motion.
func (s *Server) checkTempSummonExpiry(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	// TempSummon::Update default arm (TemporarySummon.cpp:174-177): an
	// unknown type unsummons and logs on the first tick. Pet motions
	// are not temp summons here and never reach it.
	if motion.IsTempSummon && motion.TempSummonType > 7 {
		log.Printf("temporary summoned creature (entry: %d) has unknown type %d", motion.Entry, motion.TempSummonType+1)
		s.expireTempSummonGuardian(ctx, motion)
		return true
	}
	if motion.TempSummonLifetime <= 0 && motion.TempSummonExpiresAt.IsZero() {
		return false
	}
	// The corpse/dead legs (4/5/6) and MANUAL (7) carry no live timer:
	// type 5's lifetime stamp (summon bridge) must not arm this check.
	if motion.TempSummonType > 3 {
		return false
	}
	switch motion.TempSummonType {
	case 0, 1, 3:
		s.motionMu.Lock()
		inCombat := motion.InCombat
		s.motionMu.Unlock()
		if inCombat {
			s.motionMu.Lock()
			motion.TempSummonExpiresAt = now.Add(motion.TempSummonLifetime)
			s.motionMu.Unlock()
			return false
		}
	}
	if now.Before(motion.TempSummonExpiresAt) {
		return false
	}
	s.expireTempSummonGuardian(ctx, motion)
	return true
}

// checkDeadTempSummon runs the TempSummon::Update corpse/dead arms
// (TemporarySummon.cpp:66-170) for a dead temp summon — Go has no
// DEAD-vs-CORPSE split, so Health 0 is the corpse state and the
// 10-minute TTL prune is the corpse-removal (DEAD-state) twin:
//   - TIMED_OR_CORPSE (1) and CORPSE_DESPAWN (4) unsummon at corpse,
//     so a dead summon of either type vanishes at once instead of
//     leaving a lootable corpse until the prune.
//   - CORPSE_TIMED_DESPAWN (5) runs its InitStats duration while dead:
//     the kill funnel (onCreatureKilled tail) stamps
//     TempSummonExpiresAt at death for funneled kills; the
//     first-observation stamp below is the fallback for kills outside
//     that funnel (creature-killed summons), and a later observation
//     past it unsummons; a zero lifetime unsummons at once, matching
//     m_timer 0 <= diff on the first CORPSE tick. A surviving type-5
//     observation stamps Refreshed, so an actively observed corpse
//     persists to its timer instead of pruning at 10 minutes; an
//     unobserved corpse still prunes, as before.
//   - TIMED_OR_DEAD (0), TIMED_DESPAWN (2), TIMED_DESPAWN_OUT_OF_COMBAT
//     (3), DEAD_DESPAWN (6) and MANUAL (7) leave the corpse to the
//     prune (C++ unsummons them only at DEAD state or UnSummon).
//
// Dead motions other than surviving type-5 observations never stamp
// Refreshed here, so the prune still removes the types left behind. Returns true when the summon was unsummoned.
func (s *Server) checkDeadTempSummon(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil || motion.Health != 0 {
		return false
	}
	s.motionMu.Lock()
	live := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID) == motion
	s.motionMu.Unlock()
	if !live {
		return false
	}
	// Totem::Update (Totem.cpp:55-58): a dead totem unsummons on the
	// next update whatever its summon type — slotted/no-slot motions
	// carry no IsTempSummon stamp, and the timed type-2 corpse legs
	// below would otherwise leave every killed totem standing (and
	// pulsing) until duration expiry or the corpse prune.
	if motion.IsTotem {
		s.unsummonTotemMotion(ctx, motion)
		return true
	}
	if !motion.IsTempSummon {
		return false
	}
	// Puppet::Update (TemporarySummon.cpp:471-483): a dead puppet
	// unsummons whatever its summon type; the despawn funnel runs the
	// possess/charm release the guardian expiry lacks.
	if motion.IsPuppet {
		s.despawnCreatureMotion(ctx, motion.Map, motion.InstanceID, motion.GUID)
		return true
	}
	switch motion.TempSummonType {
	case 0:
		// TIMED_OR_DEAD corpse arm (TemporarySummon.cpp:157-168): the
		// timer resets to the full lifetime while not alive, so a
		// revived summon does not expire on a stale deadline.
		if motion.TempSummonLifetime > 0 {
			motion.TempSummonExpiresAt = now.Add(motion.TempSummonLifetime)
		}
	case 2, 3:
		// TIMED / TIMED_OUT_OF_COMBAT keep counting in CORPSE
		// (TemporarySummon.cpp:83-106 has no alive gate; type 3 still
		// resets while in combat), so a killed timed summon
		// unsummons at its expiry instead of lingering to the prune.
		if motion.TempSummonType == 3 && motion.InCombat {
			motion.TempSummonExpiresAt = now.Add(motion.TempSummonLifetime)
			motion.Refreshed = now
			return false
		}
		if motion.TempSummonExpiresAt.IsZero() {
			if motion.TempSummonLifetime <= 0 {
				return false
			}
			motion.TempSummonExpiresAt = now.Add(motion.TempSummonLifetime)
		}
		if !now.Before(motion.TempSummonExpiresAt) {
			s.expireTempSummonGuardian(ctx, motion)
			return true
		}
		motion.Refreshed = now
	case 1, 4:
		s.expireTempSummonGuardian(ctx, motion)
		return true
	case 5:
		if motion.TempSummonLifetime <= 0 {
			s.expireTempSummonGuardian(ctx, motion)
			return true
		}
		if motion.TempSummonExpiresAt.IsZero() {
			motion.TempSummonExpiresAt = now.Add(motion.TempSummonLifetime)
		}
		if !now.Before(motion.TempSummonExpiresAt) {
			s.expireTempSummonGuardian(ctx, motion)
			return true
		}
		motion.Refreshed = now
	default:
		// Unknown type: the Update default arm unsummons + logs
		// (TemporarySummon.cpp:174-177), dead or alive.
		if motion.TempSummonType > 7 {
			log.Printf("temporary summoned creature (entry: %d) has unknown type %d", motion.Entry, motion.TempSummonType+1)
			s.expireTempSummonGuardian(ctx, motion)
			return true
		}
	}
	return false
}

// expireTempSummonGuardian is the TempSummon::UnSummon twin
// (TemporarySummon.cpp:250-304) for timed guardians: the client object is
// destroyed, the motion removed, and the character_pet row deleted — C++
// TempSummons are never saved, so expiry must leave no row for a
// login/logout resummon to resurrect. Robust to a missing owner session:
// the server-side teardown proceeds and the owner's PetGUID cleanup is
// skipped when the owner is offline.
func (s *Server) expireTempSummonGuardian(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	// A totem's expiry is Totem::UnSummon, not TempSummon::UnSummon:
	// no SummonedCreatureDespawn event, and the owner/group/cooldown
	// legs run (expireSessionNoSlotTotem).
	if motion.IsTotem {
		s.unsummonTotemMotion(ctx, motion)
		return
	}
	// TempSummon::UnSummon pet leg (TemporarySummon.cpp:270-275):
	// Pet::Remove(PET_SAVE_NOT_IN_SLOT) saves the row, never deletes
	// it, and fires no SummonedCreatureDespawn.
	if motionIsPet(motion) && motion.OwnerGUID != 0 {
		if os := s.findSessionByGUID(motion.OwnerGUID); os != nil && os.player != nil && os.player.PetGUID == motion.GUID {
			os.unsummonPet(ctx, petSaveNotInSlot)
			return
		}
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	vehicleGUID := motion.VehicleGUID
	tx, ty, tz := motion.X, motion.Y, motion.Z
	ownerGUID, petID := motion.OwnerGUID, motion.PetID
	s.motionMu.Lock()
	if s.findCreatureMotionLocked(mapID, instanceID, guid) != motion {
		s.motionMu.Unlock()
		return
	}
	s.motionMu.Unlock()
	// TempSummon::UnSummon (TemporarySummon.cpp:274-298) fires
	// SummonedCreatureDespawn on the summoner while the summon is
	// still in world, before AddObjectToRemoveList; player owners
	// have no creature hook, so the motion lookup skips them.
	if ownerMotion := s.findCreatureMotion(mapID, instanceID, ownerGUID); ownerMotion != nil {
		s.fireCreatureSummoned(ctx, ownerMotion, scripting.CreatureEventOnSummonedCreatureDespawn, motion)
		s.smartSummonDespawned(ctx, ownerMotion, motion)
	}
	s.motionMu.Lock()
	if s.findCreatureMotionLocked(mapID, instanceID, guid) != motion {
		s.motionMu.Unlock()
		return
	}
	delete(s.motionMapLocked(mapID, instanceID), guid)
	s.motionMu.Unlock()
	if vehicleGUID != 0 {
		if kit := s.getVehicleKit(mapID, instanceID, vehicleGUID); kit != nil {
			if seatID, _, _, ok := kit.RemovePassenger(guid); ok {
				// Vehicle::RemovePassenger (Vehicle.cpp:538-539) fires
				// OnRemovePassenger for creature bases only; a player
				// base stays silent per the C++ TYPEID_UNIT gate.
				if base := s.findCreatureMotion(mapID, instanceID, vehicleGUID); base != nil {
					// Vehicle::RemovePassenger (Vehicle.cpp:536-539):
					// the AI PassengerBoarded(false) call precedes
					// the OnRemovePassenger script hook.
					s.smartPassengerBoarded(ctx, base, guid, seatID, false)
					s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(base), s.luaMotionCreature(motion))
				}
				// Vehicle::RemovePassenger (Vehicle.cpp:508-509):
				// freeing a usable seat restores the base's
				// spell-click flag.
				s.syncVehicleBaseNPCFlag(mapID, instanceID, vehicleGUID)
			}
		}
	}
	// TempSummon::UnSummon reaches CleanupBeforeRemoveFromMap
	// (Unit.cpp:9826-9829) via the remove list, so a cast in flight
	// cancels ahead of destroy — type 2 fires even in combat.
	s.interruptCreatureCastsOnRemove(motion)
	s.unregisterCreatureTotemGUID(guid)
	s.clearCreatureAuras(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid})
	destroyBuf := protocol.NewBuffer(9)
	destroyBuf.WriteU64(guid)
	destroyBuf.WriteU8(0)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), destroyBuf.Bytes(), mapID, instanceID, tx, ty, tz, motion.PhaseMask)
	// Minion::RemoveFromWorld (TemporarySummon.cpp:367) reaches the
	// Unit::SetMinion remove-arm (Unit.cpp:6137-6139) below: a guardian
	// created by a cooldown-started-on-event spell releases the owner's
	// infinity cooldown via SendCooldownEvent. Read the creating spell
	// before the row is deleted.
	var createdBySpell int64
	if s.CharactersStore != nil && s.CharactersStore.DB != nil && petID != 0 {
		cdb := s.CharactersStore.DB
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, ownerGUID).Scan(&createdBySpell)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_pet WHERE id = ? AND owner = ?", petID, ownerGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ?", petID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_aura WHERE guid = ?", petID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell_cooldown WHERE guid = ?", petID)
	}
	if owner := s.findSessionByGUID(ownerGUID); owner != nil {
		owner.removeOwnerPetAuraSourcesOnPetChange(ctx, guid)
		if owner.player != nil && owner.player.PetGUID == guid {
			owner.player.PetGUID = 0
			owner.player.PetNumber = 0
			owner.sendPlayerUpdate()
			buf := protocol.NewBuffer(8)
			buf.WriteU64(0)
			_ = owner.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		}
		// Unit::SetMinion remove-arm (Unit.cpp:6137-6139): removing a
		// minion created by a cooldown-started-on-event spell releases
		// the owner's infinity cooldown via SendCooldownEvent. The
		// unsummonPet twin (pets.go) covers dismissal; this is the
		// expiry/death leg the park at spawnPet (pets.go) had no release
		// for — without it the onHold entry leaked as infinity until
		// logout and the spell stayed uncastable in-session.
		if createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) && s.Data != nil {
			if minionSpell, found, serr := s.Data.Spell(uint32(createdBySpell)); serr == nil && found && s.spellIsCooldownStartedOnEvent(minionSpell) {
				owner.sendSpellCooldownEvent(minionSpell)
			}
		}
	}
	s.fireServerDeleteCreature(ctx, motion)
}

// updatePetMotion is the per-tick AI driver for active player pets.
func (s *Server) updatePetMotion(ctx context.Context, motion *creatureMotion, players []playerPos, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	// REACTIVE_WOLVERINE_BITE expiry (Unit::UpdateReactives,
	// Unit.cpp:10796-10799): the 4s reactive timer clears the hunter
	// pet's combo points when it lapses — C++ runs UpdateReactives
	// on the unit update (Unit.cpp:463), not behind PetAI's owner /
	// combat gates, so the sweep sits at the tick head, ahead of the
	// OwnerGUID gate and the owner lookup below. (The stepCreatureMotion
	// gates ahead of the pet diversion — dead/transport/possessed/
	// vehicle/Lua-veto returns — still precede it; C++ has none.)
	// motionMu discipline matches the old pursuit-path sweep: the
	// latch clears under the lock, the combo clear (which locks
	// internally) runs after the unlock.
	s.motionMu.Lock()
	wolverineExpired := motion.PetType == petTypeHunter && !motion.wolverineUntil.IsZero() && !now.Before(motion.wolverineUntil)
	if wolverineExpired {
		motion.wolverineUntil = time.Time{}
	}
	s.motionMu.Unlock()
	if wolverineExpired {
		s.clearCreatureComboPoints(motion)
	}
	if motion.OwnerGUID == 0 {
		return
	}
	// TempSummon::Update timed arms (TemporarySummon.cpp:66-170): the
	// guardian despawn sweep. A fired timer ends the motion's tick.
	if s.checkTempSummonExpiry(ctx, motion, now) {
		return
	}

	var owner *playerPos
	for i := range players {
		if players[i].GUID == motion.OwnerGUID && players[i].Map == motion.Map && players[i].InstanceID == motion.InstanceID {
			owner = &players[i]
			break
		}
	}
	if owner == nil && motion.Charmed {
		// Creature-charmed creature: PetAI::OnCharmed MoveFollows the
		// charmer regardless of charmer type (PetAI.cpp:640-645), but
		// the players list only carries player owners — synthesize
		// the owner row from the charmer creature's motion so the
		// follow leg runs instead of the owner-absent freeze below.
		// Assist legs stay passive-gated (charm forces REACT_PASSIVE);
		// Sess is nil and every owner.Sess read below is guarded.
		if cm := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.OwnerGUID); cm != nil {
			owner = &playerPos{Map: cm.Map, InstanceID: cm.InstanceID, X: cm.X, Y: cm.Y, Z: cm.Z, GUID: cm.GUID, IsDead: cm.Health == 0}
		}
	}
	if owner == nil || owner.IsDead || owner.Map != motion.Map {
		if motion.InCombat {
			motion.InCombat = false
			// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset (23):
			// an ownerless pet stops attacking (PetAI owner-absent arm).
			// Tick path: motionMu is not held here.
			s.firePetLeaveCombat(ctx, motion)
		}
		motion.TargetGUID = 0
		motion.Moving = false
		return
	}

	// PetAI::UpdateAI tail (PetAI.cpp:226-228) refreshes RUN/WALK/FLIGHT
	// every tick ("to prevent dropping too far behind and despawning").
	// WALK is a no-op in C++ (Unit::UpdateSpeed returns early, Unit.cpp:
	// 8679) and FLIGHT is read live in Go (creatureFlightSpeedRate), so
	// the RUN+FLIGHT refresh below is the whole leg. It must run per tick,
	// not just on pet aura events: the minion-follow borrow folds the
	// owner's live rate, so an owner who mounts up leaves the pet's
	// banked RunSpeed stale until the next pet aura event, and the pet
	// falls behind instead of catching up. The DB-row sweep's refresh
	// never reaches pets (PetID motions are excluded from its set).
	s.refreshCreatureRunSpeedMotionFrom(motion, speedClearPetTick, speedClearPetTick)
	// An idle pet carries no chase generator; the next DoAttack starts fresh.
	if !motion.InCombat || motion.TargetGUID == 0 {
		motion.ChaseTargetKnown = false
	}

	// 1. Pet Stay Command
	if motion.PetCommand == PetCommandStay {
		if motion.InCombat && motion.TargetGUID != 0 {
			s.petCombatPursuitAndAttack(ctx, motion, owner, now)
			return
		}
		// HandleReturnMovement COMMAND_STAY arm (PetAI.cpp:377-390):
		// a stay-commanded pet that is not at stay and not already
		// returning walks back to the recorded stay point with a
		// MovePoint; the POINT_MOTION_TYPE MovementInform arm
		// (PetAI.cpp:448-458) clears the return and sets IsAtStay
		// on arrival. Go teleports the position to the spline
		// destination on launch, so the tick after launch the pet
		// is already there and the positional arrival check below
		// clears the return (the follow standing-branch inform
		// twin, §4 — but positional, not angle-gated: the point
		// inform fires on landing regardless of angle). A pet
		// interrupted mid-return by combat re-launches on the
		// next quiet tick: the arrival test is positional, so a
		// fight that dragged the pet off the point does not
		// strand it at stay.
		if !motion.PetAtStay && motion.PetStaySet {
			stayDist := float32(distance3D(motion.X, motion.Y, motion.Z, motion.PetStayX, motion.PetStayY, motion.PetStayZ))
			if stayDist <= 0.1 {
				motion.PetReturning = false
				motion.PetAtStay = true
				motion.Moving = false
				return
			}
			speed := motion.RunSpeed
			if speed < 0.001 {
				// MoveSplineInit::Launch validation (MoveSpline.cpp:210)
				// rejects a sub-0.001 velocity — no spline launches;
				// the pet stands and the return retries next tick.
				motion.Moving = false
				return
			}
			motion.PetReturning = true
			fromX, fromY, fromZ, duration := stampCreatureDirectSpline(motion, motion.PetStayX, motion.PetStayY, motion.PetStayZ, speed, now)
			s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, motion.PetStayX, motion.PetStayY, motion.PetStayZ, duration, false, 0, false, motion.PhaseMask, motion.TransportGUID)
		}
		// PetAI::UpdateAI victimless branch (PetAI.cpp:94-111): a pet at
		// stay (or aggressive) re-runs SelectNextTarget every tick — its
		// own attacker first, then the owner's attacker, then the owner's
		// victim. The C++ gate is aggressive OR IsAtStay (:95), not
		// IsAtStay alone: an aggressive stay pet still returning to its
		// stay point re-runs selection too. A defensive stay pet
		// re-engages this way when the owner gains a new attacker after
		// the pet's victim died; an aggressive stay pet also auto-selects
		// the nearest hostile (the :349-354 tail, via findNearbyPetHostile,
		// which section 1's early return otherwise leaves unreachable
		// for stay pets).
		if (motion.PetAtStay || motion.PetReact == PetReactAggressive) && motion.TargetGUID == 0 && !motion.InCombat && motion.PetReact != PetReactPassive {
			if next := s.petSelectNextTarget(motion, owner.GUID); next != 0 && s.petStayCanEngage(motion, next) {
				// AttackStart -> CanAttack stay leg (PetAI.cpp:518-519):
				// a stay pet engages only within melee range; DoAttack
				// chase=false keeps it at stay (MoveIdle), so Moving
				// stays false. A target outside melee range is refused
				// here and the aggressive tail below does not run for
				// it — C++ AttackStart refuses inside _AttackStart and
				// UpdateAI moves on (PetAI.cpp:100-105).
				motion.TargetGUID = next
				motion.InCombat = true
				s.firePetEnterCombat(ctx, motion, next)
				if motion.PetReact == PetReactAggressive && owner.Sess != nil {
					owner.Sess.sendPetSelfEngageGrowl(motion.GUID)
				}
				s.petCombatPursuitAndAttack(ctx, motion, owner, now)
			} else if next == 0 && motion.PetReact == PetReactAggressive && !motion.PetReturning {
				if hostileGUID := s.findNearbyPetHostile(motion, players); hostileGUID != 0 && s.petStayCanEngage(motion, hostileGUID) {
					// DoAttack chase=false (PetAI.cpp:433-447): the
					// stay pet engages in place (MoveIdle).
					motion.TargetGUID = hostileGUID
					motion.InCombat = true
					motion.Moving = false
					s.firePetEnterCombat(ctx, motion, hostileGUID)
					if owner.Sess != nil {
						owner.Sess.sendPetSelfEngageGrowl(motion.GUID)
					}
					s.petCombatPursuitAndAttack(ctx, motion, owner, now)
				}
			}
		}
		return
	}

	// 2. Pet in Combat (either via CommandAttack or Defensive/Aggressive aggro)
	if motion.InCombat && motion.TargetGUID != 0 {
		s.petCombatPursuitAndAttack(ctx, motion, owner, now)
		return
	}

	// 3. Pet Aggressive Reaction: PetAI::SelectNextTarget's aggressive arm
	// (PetAI.cpp:349-354) — nearest hostile in the pet's aggro range.
	// The arm is suppressed while the pet is returning to its owner
	// (PetAI.cpp:351: !IsReturning() || IsFollowing() || IsAtStay();
	// a follow-commanded returning pet is neither following nor at
	// stay, so no auto-select until the arrival inform clears it).
	// The IsAtStay leg means a stay-commanded pet DOES auto-select
	// once it is at stay — the old PetCommand != Stay exclusion
	// wrongly silenced aggressive stay pets outright.
	if motion.PetReact == PetReactAggressive && (!motion.PetReturning || motion.PetAtStay) {
		hostileGUID := s.findNearbyPetHostile(motion, players)
		if hostileGUID != 0 {
			motion.TargetGUID = hostileGUID
			motion.InCombat = true
			motion.Moving = true
			// Eluna CREATURE_EVENT_ON_ENTER_COMBAT (1): an aggressive
			// pet's auto-aggro engage (PetAI aggressive reaction arm).
			// Tick path: motionMu is not held here.
			s.firePetEnterCombat(ctx, motion, hostileGUID)
			if owner.Sess != nil {
				owner.Sess.sendPetSelfEngageGrowl(motion.GUID)
			}
			s.petCombatPursuitAndAttack(ctx, motion, owner, now)
			return
		}
	}

	// 4. Follow Owner
	if motion.PetCommand == PetCommandFollow {
		// PositionOkay measures GetExactDistSq — 3D — as stepScriptFollow
		// does; the old 2D hypot understated the distance whenever owner
		// and pet sat at different Z, so a pet below a flying owner could
		// sit idle inside the 2D stop range while C++ kept re-pathing.
		dist := float32(distance3D(motion.X, motion.Y, motion.Z, owner.X, owner.Y, owner.Z))
		// Follow stop/resume distances use both combat reaches
		// (GetNearPoint / PositionOkay, Object.cpp:3307 /
		// FollowMovementGenerator.cpp:43-50).
		ownerReach := float32(1.5)
		if owner.Sess != nil && owner.Sess.player != nil && owner.Sess.player.CombatReach > 0 {
			ownerReach = owner.Sess.player.CombatReach
		}
		petReach := motion.CombatReach
		if petReach <= 0 {
			petReach = 1.5
		}
		ownerOrient := float32(0)
		if owner.Sess != nil && owner.Sess.player != nil {
			ownerOrient = owner.Sess.player.Orientation
		}
		relAngle := math.Atan2(float64(motion.Y-owner.Y), float64(motion.X-owner.X)) - float64(ownerOrient)
		for relAngle < 0 {
			relAngle += 2 * math.Pi
		}
		for relAngle >= 2*math.Pi {
			relAngle -= 2 * math.Pi
		}
		// The ChaseAngle gates only the check-timer inform
		// (FollowMovementGenerator.cpp:96-104: PositionOkay with
		// the _angle arg); the re-path check (:117-119) passes NO
		// angle, so it is distance-only — in range at a bad angle
		// C++ stands still, it does not re-path. The arrival
		// clear in the standing branch below waits for the angle:
		// the spline-finalize inform (:110-116) fires on landing
		// regardless of angle, but a pet standing in range at a
		// bad angle with no spline in flight gets no inform in
		// C++ until the angle resolves.
		followAngleDiff := math.Abs(relAngle - math.Pi/2)
		if followAngleDiff > math.Pi {
			followAngleDiff = 2*math.Pi - followAngleDiff
		}
		followAngleOkay := followAngleDiff <= math.Pi/4
		if dist > 45.0 {
			// Teleport directly to owner if too far
			motion.X = owner.X + 1.5
			motion.Y = owner.Y + 1.5
			motion.Z = owner.Z
			if owner.Sess != nil && owner.Sess.player != nil {
				motion.Orientation = owner.Sess.player.Orientation
			}
			motion.Moving = false
			s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
		} else if dist > petFollowDist+petFollowRangeTolerance+ownerReach+petReach {
			// Run to catch up with owner.
			// FollowMovementGenerator (FollowMovementGenerator.cpp:57-140):
			// the pet holds ChaseAngle(PI/2, PI/4) relative to the owner
			// (PET_FOLLOW_ANGLE, PetDefines.h:85; GetFollowAngle, Unit.h:1655):
			// its current relative angle is kept while inside [PI/4, 3PI/4]
			// and clamped to the nearer bound otherwise
			// (FollowMovementGenerator.cpp:122-135). The destination is the
			// near point at PET_FOLLOW_DIST plus both combat reaches
			// (WorldObject::GetNearPoint, Object.cpp:3307). The walk-when-the-
			// owner-walks arm (init.SetWalk(target->IsWalking()),
			// FollowMovementGenerator.cpp:165) reads the owner's WALKING
			// bit from its last movement packet, as stepScriptFollow does.
			// init.SetFacing(target->GetOrientation())
			// (FollowMovementGenerator.cpp:156) faces the pet at the owner's
			// orientation for the whole spline. The stop distance is the
			// combat reaches + PET_FOLLOW_DIST (PositionOkay,
			// FollowMovementGenerator.cpp:43-50) with the launch hysteresis
			// adding FOLLOW_RANGE_TOLERANCE. The 45-yard teleport above has no
			// C++ arm — a Go pragmatism (the generator would keep running
			// indefinitely), documented here rather than bridged.
			const followAngleCenter = math.Pi / 2
			const followAngleTol = math.Pi / 4
			upperBound, lowerBound := followAngleCenter+followAngleTol, followAngleCenter-followAngleTol
			chosenAngle := relAngle
			if relAngle < lowerBound || relAngle > upperBound {
				diffUpper := relAngle - upperBound
				for diffUpper < 0 {
					diffUpper += 2 * math.Pi
				}
				diffLower := lowerBound - relAngle
				for diffLower < 0 {
					diffLower += 2 * math.Pi
				}
				if diffUpper < diffLower {
					chosenAngle = upperBound
				} else {
					chosenAngle = lowerBound
				}
			}
			absAngle := float64(ownerOrient) + chosenAngle
			// GetNearPoint2D hover shrink (Object.cpp:3254-3263):
			// the summed reaches shrink by the owner/pet hover delta.
			ownerHover := float32(0)
			if owner.Sess != nil {
				ownerHover = playerHoverOffset(owner.Sess.player)
			}
			nearDist := float64(petFollowDist + nearPointEffectiveReach(ownerReach+petReach, ownerHover-motionHoverOffset(motion)))
			destX := owner.X + float32(nearDist*math.Cos(absAngle))
			destY := owner.Y + float32(nearDist*math.Sin(absAngle))
			// FollowMovementGenerator.cpp:140: the follow destination is
			// target->GetNearPoint, so the ring point takes the LoS
			// sweep (Object.cpp:3272-3309).
			destX, destY = s.sweepNearPointLOS(motion.Map, owner.X, owner.Y, owner.Z, float32(nearDist), float32(absAngle))
			destZ := owner.Z
			ownerWalking := false
			if owner.Sess != nil {
				if mi, ok := owner.Sess.lastMovementInfoSnapshot(); ok {
					ownerWalking = mi.Flags&movementWalking != 0
				}
			}
			speed := creatureSplineVelocityExplicit(motion, ownerWalking)
			if speed < 0.001 {
				// MoveSplineInit::Launch -> MoveSplineInitArgs::Validate
				// (MoveSpline.cpp:210): velocity below 0.001 fails validation —
				// no spline is launched and no SMSG_MONSTER_MOVE is sent. A
				// zero-speed pet (e.g. 100%-slowed run speed) stands still
				// instead of sprinting to its owner at base run speed — the old
				// `speed = 7.0` fallback fabricated a leg C++ would reject.
				// FollowMovementGenerator::Update retries each tick, so this is
				// a per-tick stand-still, not a stuck state.
				motion.Moving = false
			} else {
				motion.Orientation = ownerOrient
				// MoveSpline duration is the spline path length over
				// velocity (MoveSpline.cpp) — the single-point path runs
				// pet to destination, not pet to owner center: dist
				// overstates it by up to the near-point offset
				// (petFollowDist + both reaches). Same distance3D-to-dest
				// form as the pet chase leg below.
				fromX, fromY, fromZ, duration := stampCreatureDirectSpline(motion, destX, destY, destZ, speed, now)
				s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, destX, destY, destZ, duration, ownerWalking, ownerOrient, true, motion.PhaseMask, motion.TransportGUID)
			}
		} else {
			// In range: the pet stands. The arrival clear is the
			// PetAI::MovementInform FOLLOW arm twin (PetAI.cpp:465-475):
			// it fires on the check-timer inform
			// (FollowMovementGenerator.cpp:96-104, distance AND
			// angle) or the spline-finalize inform (:110-116, on
			// landing regardless of angle — a re-path always lands
			// inside the band, so the next tick clears). In range
			// at a bad angle with no spline in flight C++ informs
			// nothing yet, so the clear waits for the angle here. No Lua event fires for it: charmed
			// creatures get PetAI, not ElunaCreatureAI
			// (Unit.cpp:9884), so C++ Eluna never sees a pet inform.
			motion.Moving = false
			if followAngleOkay {
				motion.PetReturning = false
			}
		}
	}
}

// findNearbyPetHostile ports PetAI::SelectNextTarget's aggressive arm
// (PetAI.cpp:349-354) via Creature::SelectNearestHostileUnitInAggroRange
// (Creature.cpp:3181-3191) and its NearestHostileUnitInAggroRangeCheck
// predicate (GridNotifiers.h:1228-1261): IsHostileTo, 3D distance within
// the per-target Creature::GetAggroRange (Creature.cpp:3130-3174 — 20
// minus the target-minus-pet level difference, clamped [10, 45], plus
// both detect-range aura terms, via creatureAggroRange),
// IsValidAttackTarget, line of sight, and no civilians. The distance
// leg is IsWithinDistInMap (Object.h:357 defaults): 3D, same phase,
// and both combat reaches added to the aggro range. The nearest
// passing candidate wins across players and creatures; the old fixed
// 15.0 yd 2D scan ignored its players argument, used any-different-faction
// instead of IsHostileTo, and returned the first map-iteration hit with
// no LOS/valid-target/civilian checks. The creature loop runs under
// motionMu and uses factionTemplatesHostile directly (the creature leg
// of creatureHostileToTarget — findCreatureMotion would self-deadlock
// under the lock); the player loop runs before the lock is taken.
func (s *Server) findNearbyPetHostile(pet *creatureMotion, players []playerPos) uint64 {
	ownDetect := s.creatureAuraTypeSum(creatureAuraKeyForMotion(pet), spellAuraModDetectRange)
	bestGUID := uint64(0)
	bestDist := float32(0)
	consider := func(guid uint64, level uint32, targetDetected int32, targetReach, x, y, z float32) {
		aggroRange := creatureAggroRange(pet, level, ownDetect, targetDetected)
		dist := float32(distance3D(x, y, z, pet.X, pet.Y, pet.Z))
		if dist >= aggroRange+pet.combatReachOrDefault()+targetReach || (bestGUID != 0 && dist >= bestDist) {
			return
		}
		if !s.hasLineOfSight(pet.Map, pet.X, pet.Y, pet.Z, x, y, z) {
			return
		}
		bestGUID, bestDist = guid, dist
	}
	for _, p := range players {
		if p.Map != pet.Map || p.InstanceID != pet.InstanceID || p.GUID == 0 || p.IsGM || p.IsDead {
			continue
		}
		if !s.creatureHostileToTarget(pet, p.GUID) {
			continue
		}
		if p.Sess != nil && p.Sess.player != nil {
			if s.creatureSightInvisibilityBlocked(pet, p.Sess) {
				continue
			}
			if dist := float32(distance3D(p.X, p.Y, p.Z, pet.X, pet.Y, pet.Z)); !s.creatureSightCanDetectStealthOfPlayer(pet, p.Sess, dist) {
				continue
			}
			if playerSightVictimBlocked(pet, p.Sess.player.UnitFlags, p.Sess.player.UnitFlags&unitFlagPlayerControlled != 0) {
				continue
			}
		}
		if p.Sess != nil && luaRangePhase(pet.PhaseMask)&luaRangePhase(p.Sess.currentPlayerPhaseMask()) == 0 {
			continue
		}
		targetDetected := int32(0)
		targetReach := float32(1.5)
		if p.Sess != nil {
			targetDetected = p.Sess.totalAuraModifier(spellAuraModDetectedRange)
			if p.Sess.player != nil && p.Sess.player.CombatReach > 0 {
				targetReach = p.Sess.player.CombatReach
			}
		}
		consider(p.GUID, uint32(p.Level), targetDetected, targetReach, p.X, p.Y, p.Z)
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for guid, m := range s.motionMapLocked(pet.Map, pet.InstanceID) {
		if guid == pet.GUID || m == nil || m.Health == 0 || m.InstanceID != pet.InstanceID || luaRangePhase(m.PhaseMask)&luaRangePhase(pet.PhaseMask) == 0 {
			continue
		}
		if m.FlagsExtra&0x2 != 0 {
			continue
		}
		if !s.factionTemplatesHostile(pet.Faction, m.Faction) {
			continue
		}
		if creatureSightVictimBlocked(pet, m) {
			continue
		}
		if creatureCharmerOrOwnerGUID(m) != pet.GUID &&
			(creatureSightGhostBlocked(pet, m) || !s.creatureSightCanDetectCreature(pet, m)) {
			continue
		}
		consider(guid, s.levelForTargetCreature(m, pet.Level, m.Level), s.creatureAuraTypeSum(creatureAuraKeyForMotion(m), spellAuraModDetectedRange), m.combatReachOrDefault(), m.X, m.Y, m.Z)
	}
	return bestGUID
}

// petCarrionFeederCorpseNear ports spell_hun_pet_carrion_feeder::
// CheckIfCorpseNear (spell_hunter.cpp:984-1001): a nearby dead enemy
// unit within the spell's hostile max range
// (SpellInfo::GetMaxRange(false) = SpellRange MaxHostile, no spellmod
// fold — the check passes no caster or spell). The C++ predicate is
// AnyDeadUnitSpellTargetInRangeCheck (GridNotifiers.cpp:423-437): a dead
// creature, or a dead non-ghost player (player corpses ride the Corpse
// arm; Go has no standalone corpse objects, so a Health-0 player
// without the ghost flag is the twin), hostile to the caster
// (TARGET_CHECK_ENEMY: totems excluded, IsValidAttackTarget for
// non-corpse targets — Go models the hostility core via
// creatureHostileToTarget, the IsHostileTo twin) and within range
// (IsWithinDistInMap carries both combat reaches, the
// checkCreatureSpellRange convention). Candidates are snapshotted
// under the map locks, then tested after release — the hostility
// check takes the locks itself.
func (s *Server) petCarrionFeederCorpseNear(motion *creatureMotion, spell wotlk.Spell) bool {
	if s == nil || s.Data == nil || motion == nil {
		return false
	}
	rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok {
		return false
	}
	maxRange := float64(rangeEntry.MaxHostile)
	petReach := float64(motion.combatReachOrDefault())
	type deadUnit struct {
		guid    uint64
		x, y, z float32
		reach   float32
	}
	var candidates []deadUnit
	s.motionMu.Lock()
	for guid, tm := range s.motionMapLocked(motion.Map, motion.InstanceID) {
		if tm == nil || guid == motion.GUID || tm.Health != 0 {
			continue
		}
		candidates = append(candidates, deadUnit{guid: guid, x: tm.X, y: tm.Y, z: tm.Z, reach: tm.combatReachOrDefault()})
	}
	s.motionMu.Unlock()
	s.sessionsMu.RLock()
	for ts := range s.sessions {
		if ts == nil || !ts.authed || !ts.worldReady.Load() || ts.player == nil {
			continue
		}
		p := ts.player
		if p.Map != motion.Map || p.InstanceID != motion.InstanceID {
			continue
		}
		if p.Health != 0 || p.PlayerFlags&playerFlagGhost != 0 {
			continue
		}
		reach := p.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		candidates = append(candidates, deadUnit{guid: p.GUID, x: p.X, y: p.Y, z: p.Z, reach: reach})
	}
	s.sessionsMu.RUnlock()
	for _, c := range candidates {
		if s.isTotemGUID(c.guid) {
			continue
		}
		if !s.creatureHostileToTarget(motion, c.guid) {
			continue
		}
		if distance3D(motion.X, motion.Y, motion.Z, c.x, c.y, c.z) <= maxRange+petReach+float64(c.reach) {
			return true
		}
	}
	return false
}

// consumeKillCommandStack ports spell_hun_kill_command_pet::HandleProc
// (spell_hunter.cpp:677-690): a Kill Command-empowered pet attack consumes
// one 58914 stack and one of the owner's 34027 stacks (PreventDefaultAction
// skips the default charge drop). The hunter-side 34027 aura is unmodeled
// in Go, so only the pet-side stack is tracked.
func consumeKillCommandStack(motion *creatureMotion) {
	if motion != nil && motion.KillCommandStacks > 0 {
		motion.KillCommandStacks--
	}
}

// petSelectNextTarget ports PetAI::SelectNextTarget (PetAI.cpp:253-283):
// after the pet's victim dies, the pet retargets — its own attacker first
// (so it doesn't drag a bunch of targets to the owner), then the owner's
// attacker, then the owner's victim. Passive pets do no next-target
// selection, and attackers under breakable-by-damage crowd control are
// skipped (PetAI.cpp:258-260, 266-268). The aggressive auto-select tail
// has no bridge — Go pets never auto-acquire (documented in the aggro
// audit) — and the owner's victim leg folds into the owner-attacker scan:
// Go tracks no separate owner-victim, a creature the owner is fighting
// carries the owner as its target/threat victim in this model.
func (s *Server) petSelectNextTarget(motion *creatureMotion, ownerGUID uint64) uint64 {
	// The passive gate is HasReactState(REACT_PASSIVE) (PetAI.cpp:324,
	// Creature.cpp:1200): C++ has one react field, Go splits it — a real
	// pet or charmed creature reads the bar state (PetReact), anything
	// else (guardian summon, totem, critter) reads ReactState. PetReact
	// is never stamped on summons, so gating on it alone read every
	// guardian as passive and killed the SelectVictim helper leg.
	if s == nil || motion == nil {
		return 0
	}
	if motion.PetID != 0 || motion.Charmed {
		if motion.PetReact == PetReactPassive {
			return 0
		}
	} else if isCreaturePassive(motion) {
		return 0
	}
	var petAttackers, ownerAttackers []uint64
	var petPlayerAttackers, ownerPlayerAttackers []uint64
	s.motionMu.Lock()
	for guid, m := range s.motionMapLocked(motion.Map, motion.InstanceID) {
		if m == nil || guid == motion.GUID || m.Health == 0 || !m.InCombat {
			continue
		}
		if m.TargetGUID == motion.GUID {
			petAttackers = append(petAttackers, guid)
		} else if ownerGUID != 0 && m.TargetGUID == ownerGUID {
			ownerAttackers = append(ownerAttackers, guid)
		}
	}
	s.motionMu.Unlock()
	// Unit::getAttackerForHelper (Unit.cpp:5627-5644) picks PvP combat
	// refs before PvE refs, the pet's refs before the owner's — the
	// motion-map scan above only sees creature (PvE) attackers, so a
	// player beating on the pet or the owner was invisible here and a
	// defensive pet stood idle. A player's attackTarget is the Go PvP-ref
	// twin (Unit::Attack victim, set on attack start, cleared on attack
	// stop/death); a spell-only attacker with no attackTarget has no Go
	// model — there is no combat-ref index — and is missed the same way
	// petAttackerForHelperTarget documents.
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess == nil || sess.player == nil || sess.player.Map != motion.Map || sess.player.InstanceID != motion.InstanceID {
			continue
		}
		if sess.playerGUID == ownerGUID || sess.player.Health == 0 || sess.isDeadOrGhost() {
			continue
		}
		if sess.attackTarget == motion.GUID {
			petPlayerAttackers = append(petPlayerAttackers, sess.playerGUID)
		} else if ownerGUID != 0 && sess.attackTarget == ownerGUID {
			ownerPlayerAttackers = append(ownerPlayerAttackers, sess.playerGUID)
		}
	}
	s.sessionsMu.RUnlock()
	for _, guid := range petPlayerAttackers {
		if sess := s.findSessionByGUID(guid); sess != nil && !s.petVictimHasBreakableCC(motion, guid, true, sess) {
			return guid
		}
	}
	for _, guid := range ownerPlayerAttackers {
		if sess := s.findSessionByGUID(guid); sess != nil && !s.petVictimHasBreakableCC(motion, guid, true, sess) {
			return guid
		}
	}
	for _, candidates := range [][]uint64{petAttackers, ownerAttackers} {
		for _, guid := range candidates {
			if !s.petVictimHasBreakableCC(motion, guid, false, nil) {
				return guid
			}
		}
	}
	// PetAI::SelectNextTarget owner-victim leg (PetAI.cpp:335-337): the
	// owner's victim is returned — but PetAI::CanAttack
	// (PetAI.cpp:510) refuses a breakable-by-damage crowd-control target
	// unless the attack is a command attack, and no Go AttackStart
	// equivalent gates the auto re-engage paths that call this function
	// (pursuit KilledUnit, stay re-engage, summon victim death, Lua
	// SelectVictim), so the :510 gate lands here: a CC'd owner-victim is
	// skipped and selection falls through to 0. The explicit command
	// path (onPetCommandAttack) never calls this function, so
	// IsCommandAttack() is true by construction there and the leg does
	// not apply. The owner's attackTarget is the in-tree GetVictim twin
	// (petAttackerForHelperTarget); a dead or ghost target resolves to
	// no victim. This is the KilledUnit re-engage (PetAI.cpp:232-248):
	// a pet whose victim died re-engages what its owner is still
	// fighting instead of disengaging — previously petSelectNextTarget
	// returned 0 here and the pet walked home while the owner fought on.
	if ownerSess := s.findSessionByGUID(ownerGUID); ownerSess != nil && ownerSess.attackTarget != 0 {
		victimGUID := ownerSess.attackTarget
		if victimGUID != motion.GUID {
			if sess := s.findSessionByGUID(victimGUID); sess != nil && sess.player != nil {
				if !sess.isDeadOrGhost() && sess.player.Health > 0 && !s.petVictimHasBreakableCC(motion, victimGUID, true, sess) {
					return victimGUID
				}
			} else {
				s.motionMu.Lock()
				vm := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, victimGUID)
				s.motionMu.Unlock()
				if vm != nil && vm.Health > 0 && !s.petVictimHasBreakableCC(motion, victimGUID, false, nil) {
					return victimGUID
				}
			}
		}
	}
	return 0
}

// petChaseDistance is Creature::GetPetChaseDistance (Creature.cpp:2981-2997):
// the max GetMaxRange over the pet's auto-cast spells whose recovery time is
// zero and whose range entry is neither Self (1) nor Combat Range (2). A
// melee pet has no such spell and reads 0.
func (s *Server) petChaseDistance(motion *creatureMotion) float32 {
	if s == nil || s.Data == nil || motion == nil || len(motion.AutocastSpells) == 0 {
		return 0
	}
	var chase float32
	for _, spellID := range motion.AutocastSpells {
		if spellID == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		// SpellInfo::GetRecoveryTime (SpellInfo.cpp:3149-3152) is the max
		// of RecoveryTime and CategoryRecoveryTime.
		recoveryTime := spell.RecoveryTime
		if spell.CategoryRecoveryTime > recoveryTime {
			recoveryTime = spell.CategoryRecoveryTime
		}
		if recoveryTime != 0 {
			continue
		}
		rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
		if err != nil || !ok || rangeEntry.ID == 1 || rangeEntry.ID == 2 {
			continue
		}
		// SpellInfo::GetMaxRange() with no caster and no spell: the
		// hostile [0] max, with no SPELLMOD_RANGE term
		// (SpellInfo.cpp:3061-3075).
		if maxRange := float32(spellDBCMaxRange(false, rangeEntry)); maxRange > chase {
			chase = maxRange
		}
	}
	return chase
}

// petTargetPosition resolves a pet engage target's live position and
// combat reach — player sessions directly, creature motions under
// motionMu. Unresolvable targets report found=false; callers fail open
// and let the pursuit tick disengage on the missing victim.
func (s *Server) petTargetPosition(mapID, instanceID uint32, targetGUID uint64) (x, y, z, reach float32, found bool) {
	if s == nil || targetGUID == 0 {
		return 0, 0, 0, 1.5, false
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		reach = ts.player.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		return ts.player.X, ts.player.Y, ts.player.Z, reach, true
	}
	s.motionMu.Lock()
	vm := s.findCreatureMotionLocked(mapID, instanceID, targetGUID)
	if vm == nil {
		s.motionMu.Unlock()
		return 0, 0, 0, 1.5, false
	}
	x, y, z = vm.X, vm.Y, vm.Z
	reach = vm.CombatReach
	s.motionMu.Unlock()
	if reach <= 0 {
		reach = 1.5
	}
	return x, y, z, reach, true
}

// petStayCanEngage ports the PetAI::CanAttack stay leg (PetAI.cpp:518-519):
// a stay-commanded pet engages only a target within melee range (or on an
// explicit attack order, which Go models as PetCommandAttack, not Stay).
// Unresolvable targets fail open — the pursuit tick disengages on a missing
// victim — so the gate never refuses an engage the tick would keep.
func (s *Server) petStayCanEngage(motion *creatureMotion, targetGUID uint64) bool {
	if s == nil || motion == nil || targetGUID == 0 {
		return false
	}
	x, y, z, reach, found := s.petTargetPosition(motion.Map, motion.InstanceID, targetGUID)
	if !found {
		return true
	}
	return float32(distance3D(motion.X, motion.Y, motion.Z, x, y, z)) <= float32(calcMeleeRange(motion.CombatReach, reach))
}

// petNeedToStopDisengage runs the PetAI::StopAttack disengage sequence
// (PetAI.cpp:583-601) shared by the NeedToStop arms: clear the victim
// and combat state, drop a command-attack order, and let the next tick's
// follow arm return the pet (HandleReturnMovement analog). It is the
// owner-distance arm's inline twin, factored so the charmed-victim and
// validity arms reuse the identical sequence instead of a third copy.
// Tick path: motionMu is not held here.
func (s *Server) petNeedToStopDisengage(ctx context.Context, motion *creatureMotion, targetGUID uint64) {
	if s == nil || motion == nil {
		return
	}
	motion.TargetGUID = 0
	leftCombat := motion.InCombat
	motion.InCombat = false
	motion.Moving = false
	if leftCombat {
		// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset (23):
		// the StopAttack drops combat.
		s.firePetLeaveCombat(ctx, motion)
	}
	if motion.PetCommand == PetCommandAttack {
		// The C++ command state survives the attack order
		// (PetHandler.cpp COMMAND_ATTACK sets only IsCommandAttack;
		// COMMAND_STAY is untouched), so a stay-commanded pet returns
		// to stay on disengage instead of following — HandleReturnMovement's
		// stay arm (PetAI.cpp:377-390) runs the return; PetAtStay stays
		// false (cleared on the attack order) until the stay branch
		// re-sets it on arrival. A follow click clears the stay record,
		// so only a live stay order restores here.
		if motion.PetStaySet {
			motion.PetCommand = PetCommandStay
		} else {
			motion.PetCommand = PetCommandFollow
		}
	}
	if motion.PetCommand == PetCommandFollow {
		// StopAttack with no next target returns via HandleReturnMovement
		// (PetAI.cpp:392-402): the follow arm sets IsReturning (DoAttack
		// cleared IsFollowing, :420-421), so the pet walks back before
		// the aggressive arm may re-engage it (:351).
		motion.PetReturning = true
	}
	stopPkt := buildAttackStop(motion.GUID, targetGUID, false)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
}

// petCombatPursuitAndAttack handles pathing towards and attacking the pet's target.
func (s *Server) petCombatPursuitAndAttack(ctx context.Context, motion *creatureMotion, owner *playerPos, now time.Time) {
	// Look up target
	targetGUID := motion.TargetGUID
	var targetX, targetY, targetZ float32
	var targetHealth, targetArmor uint32
	var targetLevel uint8
	var victimReach float32 = 1.5
	targetFound := false
	isTargetPlayer := false
	var targetSess *session
	var victimMotion *creatureMotion
	var victimCreatureType uint32

	// Check if target is player
	if pSess := s.findSessionByGUID(targetGUID); pSess != nil && pSess.player != nil {
		targetFound = true
		isTargetPlayer = true
		targetSess = pSess
		targetX, targetY, targetZ = pSess.player.X, pSess.player.Y, pSess.player.Z
		targetHealth = pSess.player.Health
		targetArmor = pSess.player.Armor
		targetLevel = pSess.player.Level
		if pSess.player.CombatReach > 0 {
			victimReach = pSess.player.CombatReach
		}
	} else {
		// Check if target is creature
		s.motionMu.Lock()
		cMotion := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, targetGUID)
		if cMotion != nil {
			targetFound = true
			victimMotion = cMotion
			victimCreatureType = uint32(cMotion.CreatureType)
			targetX, targetY, targetZ = creatureSplinePosition(cMotion, now)
			targetHealth = cMotion.Health
			targetArmor = cMotion.Armor
			targetLevel = uint8(cMotion.Level)
			if cMotion.CombatReach > 0 {
				victimReach = cMotion.CombatReach
			}
		}
		s.motionMu.Unlock()
	}

	// PetAI::NeedToStop validity arm (PetAI.cpp:580): the victim-side
	// legs of WorldObject::IsValidAttackTarget (Object.cpp:2930-3080)
	// evaluated per tick — the hostility tail runs below via
	// creatureExplicitAttackPasses, after the dead gate. A player victim
	// fails on the GM leg (Object.cpp:2949-2951, ExtraFlags twin of
	// gmAttackTargetBlocked), the NOT_SELECTABLE/NON_ATTACKABLE flag set
	// and immunity pairings (Object.cpp:2977-3003, via
	// playerSightVictimBlocked), and CanSeeOrDetect invisibility
	// (Object.cpp:2956-2962, no LOS: C++ checks detect ranges only).
	// A creature victim fails the same flag/immunity set plus the
	// CanDetect leg (creatureSightCanDetectCreature) — read after the
	// unlock, the MoveInLOS scan's pattern (creaturemotion.go:8926),
	// never under motionMu: the detect seer resolves through
	// findCreatureMotion, which would deadlock on the held lock. The
	// sight helper's non-combat-pet leg (CreatureType 12, CanStartAttack
	// Creature.cpp:1971-1973) is NOT an IsValidAttackTarget arm, so it
	// is carved out: a pet ordered onto a non-combat pet keeps
	// attacking it, as in C++.
	victimInvalid := false
	if targetFound && isTargetPlayer && targetSess != nil && targetSess.player != nil {
		if targetSess.player.ExtraFlags&(playerExtraGMInvisible|playerExtraGMOn) != 0 {
			victimInvalid = true
		} else if playerSightVictimBlocked(motion, targetSess.player.UnitFlags, targetSess.player.UnitFlags&unitFlagPlayerControlled != 0) {
			victimInvalid = true
		} else if s.creatureSightInvisibilityBlocked(motion, targetSess) ||
			!s.creatureSightCanDetectStealthOfPlayer(motion, targetSess, float32(distance3D(motion.X, motion.Y, motion.Z, targetSess.player.X, targetSess.player.Y, targetSess.player.Z))) {
			victimInvalid = true
		}
	}
	if targetFound && !isTargetPlayer && victimMotion != nil && victimCreatureType != 12 {
		if creatureSightVictimBlocked(motion, victimMotion) || !s.creatureSightCanDetectCreature(motion, victimMotion) {
			victimInvalid = true
		}
	}

	// If target is missing or dead, disengage
	// The ghost leg mirrors WorldObject::IsValidAttackTarget's "can't attack
	// dead" (Object.cpp:2935-2937): ghosts carry Health=1 in Go (death.go:473)
	// but IsAlive() is false in C++ (deathState CORPSE).
	if !targetFound || targetHealth == 0 || (isTargetPlayer && targetSess != nil && targetSess.isDeadOrGhost()) {
		// PetAI::KilledUnit (PetAI.cpp:232-248): when the victim DIED (not
		// merely lost), the pet AttackStops and tries SelectNextTarget
		// before returning — its own attacker first, then the owner's
		// attacker, then the owner's victim — instead of disengaging.
		if targetFound && targetHealth == 0 && owner != nil {
			// PetAI::KilledUnit re-engages through AttackStart
			// (PetAI.cpp:232-248 -> :254-272), so the CanAttack stay
			// leg (PetAI.cpp:518-519) gates a stay-commanded pet's
			// re-engage on melee range, and DoAttack chase=false
			// (PetAI.cpp:433-447) keeps it in place (MoveIdle).
			if next := s.petSelectNextTarget(motion, owner.GUID); next != 0 && (motion.PetCommand != PetCommandStay || s.petStayCanEngage(motion, next)) {
				stopPkt := buildAttackStop(motion.GUID, targetGUID, false)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				motion.TargetGUID = next
				motion.InCombat = true
				motion.Moving = motion.PetCommand != PetCommandStay
				startPkt := buildAttackStart(motion.GUID, next)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				s.growlPetSelfEngage(motion)
				return
			}
		}
		motion.TargetGUID = 0
		leftCombat := motion.InCombat
		motion.InCombat = false
		s.stopCreatureSpline(motion)
		if leftCombat {
			// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset (23):
			// PetAI::KilledUnit victim-lost arm with no next target.
			// Tick path: motionMu is not held here.
			s.firePetLeaveCombat(ctx, motion)
		}
		if motion.PetCommand == PetCommandAttack {
			// The C++ command state survives the attack order
			// (PetHandler.cpp COMMAND_ATTACK sets only
			// IsCommandAttack; COMMAND_STAY is untouched), so a
			// stay-commanded pet returns to stay on disengage
			// instead of following — HandleReturnMovement's stay
			// arm (PetAI.cpp:377-390) runs the return; PetAtStay
			// stays false (cleared on the attack order) until the
			// stay branch re-sets it on arrival. A follow click
			// clears the stay record, so only a live stay order
			// restores here.
			if motion.PetStaySet {
				motion.PetCommand = PetCommandStay
			} else {
				motion.PetCommand = PetCommandFollow
			}
		}
		if motion.PetCommand == PetCommandFollow {
			// KilledUnit with no next target returns via
			// HandleReturnMovement (PetAI.cpp:392-402): the follow
			// arm sets IsReturning (DoAttack cleared IsFollowing,
			// :420-421), so the pet walks back before the
			// aggressive arm may re-engage it (:351).
			motion.PetReturning = true
		}
		stopPkt := buildAttackStop(motion.GUID, targetGUID, false)
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		return
	}

	// PetAI::NeedToStop (PetAI.cpp:569-581) charmed-victim and validity
	// arms: a charmed pet whose victim is its charmer stops attacking,
	// and so does a pet whose victim is no longer a valid attack target
	// (victimInvalid above, plus the hostility tail — friendly refusal,
	// reputation/at-war, contested-guard, duel/FFA and PvP terms,
	// Object.cpp:3028-3080 — via creatureExplicitAttackPasses with the
	// owner's session as the affecting player). CanAttack
	// (PetAI.cpp:483-540) never calls IsValidAttackTarget, so this
	// per-tick check is the only enforcement point: a victim that
	// becomes invalid mid-fight otherwise keeps being attacked until it
	// dies or despawns. The UNIT_STATE_UNATTACKABLE arm has no Go model
	// (no such state) and the sanctuary arm none creature-side, so both
	// stay unmodeled; the event-driven ValidateAttackersAndOwnTarget
	// sweep (Unit.cpp:5791-5807, on immunity-flag sets) has no Go model
	// at all.
	var ownerSess *session
	if owner != nil {
		ownerSess = owner.Sess
	}
	if (motion.Charmed && motion.TargetGUID == motion.CharmerGUID) || victimInvalid || !s.creatureExplicitAttackPasses(motion, ownerSess, targetGUID) {
		s.petNeedToStopDisengage(ctx, motion, targetGUID)
		return
	}

	// PetAI::NeedToStop owner-distance arm (PetAI.cpp:575-578): a pet stops
	// attacking when it strays beyond the owner's visibility range minus 10
	// yards. The owner is a player, so GetVisibilityRange is the map
	// range (Object.cpp:1534-1542; Map::InitVisibilityDistance by map
	// type, Map.cpp:308-313). The charmed-victim arm (PetAI.cpp:572-573)
	// and the validity arm (:580) run above this block, ahead of the
	// distance check as in C++ NeedToStop's order.
	if owner != nil {
		visRange := float32(100)
		if s != nil {
			visRange = float32(s.visibilityRangeForMap(owner.Map))
		}
		liveX, liveY, liveZ := creatureSplinePosition(motion, now)
		if ownerDist := float32(distance3D(owner.X, owner.Y, owner.Z, liveX, liveY, liveZ)); ownerDist >= visRange-10.0 {
			// PetAI::StopAttack (PetAI.cpp:583-601): clear the victim and
			// combat state, drop a command-attack order, and let the next
			// tick's follow arm return the pet (HandleReturnMovement analog).
			motion.TargetGUID = 0
			leftCombat := motion.InCombat
			motion.InCombat = false
			s.stopCreatureSpline(motion)
			if leftCombat {
				// Eluna CREATURE_EVENT_ON_LEAVE_COMBAT (2) + On_Reset
				// (23): the out-of-range StopAttack drops combat.
				// Tick path: motionMu is not held here.
				s.firePetLeaveCombat(ctx, motion)
			}
			if motion.PetCommand == PetCommandAttack {
				// The C++ command state survives the attack order
				// (PetHandler.cpp COMMAND_ATTACK sets only
				// IsCommandAttack; COMMAND_STAY is untouched), so a
				// stay-commanded pet returns to stay on disengage
				// instead of following — HandleReturnMovement's stay
				// arm (PetAI.cpp:377-390) runs the return; PetAtStay
				// stays false (cleared on the attack order) until the
				// stay branch re-sets it on arrival. A follow click
				// clears the stay record, so only a live stay order
				// restores here.
				if motion.PetStaySet {
					motion.PetCommand = PetCommandStay
				} else {
					motion.PetCommand = PetCommandFollow
				}
			}
			if motion.PetCommand == PetCommandFollow {
				// StopAttack with no next target returns via
				// HandleReturnMovement (PetAI.cpp:392-402): the follow
				// arm sets IsReturning (DoAttack cleared IsFollowing,
				// :420-421), so the pet walks back before the
				// aggressive arm may re-engage it (:351).
				motion.PetReturning = true
			}
			stopPkt := buildAttackStop(motion.GUID, targetGUID, false)
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
			return
		}
	}

	// The generator updates ahead of the AI (Unit::Update before
	// Creature::Update's AI()->UpdateAI); a stay order holds MoveIdle.
	if motion.PetCommand == PetCommandStay {
		s.stopCreatureSpline(motion)
		motion.ChaseTargetKnown = false
	} else {
		s.stepPetChase(motion, &playerPos{Map: motion.Map, InstanceID: motion.InstanceID, X: targetX, Y: targetY, Z: targetZ, GUID: targetGUID, Sess: targetSess}, victimMotion, victimReach, now)
	}
	liveX, liveY, liveZ := creatureSplinePosition(motion, now)
	dist := float32(distance3D(liveX, liveY, liveZ, targetX, targetY, targetZ))
	// UnitAI::DoMeleeAttackIfReady (UnitAI.cpp:61-83) swings only inside
	// Unit::IsWithinMeleeRange (Unit.cpp:599-618): both combat reaches +
	// 4/3, floored at NOMINAL_MELEE_RANGE (5.0), in 3D — the same contact
	// test the wild-creature tick uses (calcMeleeRange). The old hardcoded
	// 3.5-yard 2D band made pets chase closer than C++ before swinging.
	meleeRange := float32(calcMeleeRange(motion.CombatReach, victimReach))

	// PetAI::UpdateAI breakable-CC arm (PetAI.cpp:74-80): when the victim
	// carries a breakable-by-damage crowd-control aura the pet must not
	// break it — the tick's melee swing and autocast are suppressed, but
	// the pet stays in combat and its chase motion (independent of
	// UpdateAI) continues, so pursuit movement below is unaffected.
	ccHoldAttacks := s.petVictimHasBreakableCC(motion, targetGUID, isTargetPlayer, targetSess)
	if ccHoldAttacks {
		// PetAI.cpp:74-80 InterruptNonMeleeSpells half: a pending
		// cast-time pet cast (L8 deferral) is interrupted, not just
		// suppressed — the token move drops the fire timer and the
		// CastingUntil clear drops the UNIT_STATE_CASTING window.
		s.cancelPendingCreatureCast(motion)
		motion.CastingUntil = time.Time{}
	}

	if dist > meleeRange {
		if motion.PetCommand == PetCommandStay {
			// PetAI::UpdateAI COMMAND_STAY arm (PetAI.cpp:84-89): a
			// stay-commanded pet only swings when the victim is within
			// melee range — out of range it holds position with no swing,
			// no chase, and no enemy autocast (C++ enemy-targeted autocast
			// also gates on CanAttack, PetAI.cpp:144-150). An explicit
			// attack order replaces Stay with PetCommandAttack in Go, so
			// the C++ stay+command-attack chase arm is subsumed by the
			// chase leg below. The victim is kept: C++ keeps it until
			// NeedToStop or death clears it.
			// PetAI::UpdateAI COMMAND_STAY arm (PetAI.cpp:84-95) skips
			// only the melee swing out of range — the autocast block
			// (:114-196) still runs below it, so a stay pet holding
			// out of melee range still casts self/friendly autocast
			// spells (Spirit Mend, Devour Magic on a debuffed ally);
			// the enemy legs stay CanAttack-gated, hence allowEnemy=false.
			// Previously this return skipped autocast entirely.
			if !ccHoldAttacks && len(motion.AutocastSpells) > 0 {
				s.executePetAutocast(ctx, motion, targetGUID, now, false)
			}
			return
		}
	} else {
		// Melee attack (suppressed by the breakable-CC arm above).
		// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864): the
		// pet's swing interval is UNIT_FIELD_BASEATTACKTIME scaled by the
		// live attack-time auras (9/138/192/193/252) — creatureAttackTimeFactor
		// is the field twin. The damage-field speed legs
		// (executePetMeleeAttack, petPhysicalDamageRange) stay on the
		// pristine base: C++ GetAttackTime divides the scaled field by
		// m_modAttackSpeedPct, which the same call scales identically.
		attackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactor(creatureAuraKeyForMotion(motion))) * time.Millisecond
		if attackTime <= 0 {
			attackTime = 2 * time.Second
		}
		// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864): a
		// haste change mid-swing preserves the remaining-time
		// fraction — rescale each arm before the ready check, the
		// wild-creature swing gate verbatim (creaturemotion.go):
		// aura 9 scales BASE_ATTACK only, so the offhand timer
		// rescales on its own state/interval.
		offhandAttackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(motion), true)) * time.Millisecond
		if offhandAttackTime <= 0 {
			offhandAttackTime = 2 * time.Second
		}
		motion.swingState.rescaleSwingTimers([]*time.Time{&motion.LastAttack}, time.Duration(motion.AttackTime)*time.Millisecond, attackTime, now)
		motion.offhandSwingState.rescaleSwingTimers([]*time.Time{&motion.LastOffhandAttack}, time.Duration(motion.AttackTime)*time.Millisecond, offhandAttackTime, now)
		if !ccHoldAttacks {
			if motion.LastAttack.IsZero() || now.Sub(motion.LastAttack) >= attackTime {
				s.executePetMeleeAttack(ctx, motion, owner.Sess, targetGUID, isTargetPlayer, targetSess, targetHealth, targetArmor, targetLevel, targetX, targetY, targetZ, now)
				motion.LastAttack = now
			}
		}
	}
	// PetAI::UpdateAI autocast (PetAI.cpp:96-196): the leg runs every tick —
	// not gated on melee range (ranged pet spells fire while chasing; the
	// per-spell range check is the CanAutoCast pre-filter inside
	// executePetAutocast) and with no fixed throttle (gated on the pet
	// GCD + per-spell cooldown inside executePetAutocast,
	// PetAI.cpp:124-131). Suppressed by the breakable-CC arm above,
	// like the swing.
	if !ccHoldAttacks && len(motion.AutocastSpells) > 0 {
		s.executePetAutocast(ctx, motion, targetGUID, now, true)
	}
}

// stepPetChase is ChaseMovementGenerator::Update for the ChaseRange(0, D) +
// ChaseAngle chase PetAI::DoAttack installs (PetAI.cpp:430-433).
func (s *Server) stepPetChase(motion *creatureMotion, victim *playerPos, victimMotion *creatureMotion, victimReach float32, now time.Time) {
	if s.creatureChasePaused(motion, now) {
		s.stopCreatureSpline(motion)
		motion.ChaseTargetKnown = false
		return
	}
	inFlight := motion.Moving && now.Before(motion.MoveEnds)
	// A charge, leap or point leg holds the slot; the chase re-initializes
	// after it (Reset, ChaseMovementGenerator.cpp:87-92).
	if motion.Moving && motion.ScriptMoveType != 0 && motion.ScriptMoveType != movementGeneratorChase {
		motion.ChaseTargetKnown = false
		if inFlight {
			return
		}
		motion.ScriptMoveType = 0
	}
	victimOrient := float32(0)
	if victim.Sess != nil && victim.Sess.player != nil {
		victimOrient = victim.Sess.player.Orientation
	} else if victimMotion != nil {
		victimOrient = victimMotion.Orientation
	}
	mutualChase := victimMotion != nil && (victimMotion.ScriptChaseTargetGUID == motion.GUID || (victimMotion.InCombat && victimMotion.TargetGUID == motion.GUID))
	// ChaseRange(0, D) (MovementDefines.cpp:26) with every bound raised by
	// the hitbox sum (ChaseMovementGenerator.cpp:116-120).
	chaseDistance := s.petChaseDistance(motion)
	hitboxSum := motion.combatReachOrDefault() + victimReach
	minTolerance := min(float32(0.5), chaseDistance/2)
	minRange, minTarget := hitboxSum, minTolerance+hitboxSum
	maxRange, maxTarget := chaseDistance+hitboxSum, max(chaseDistance-0.5, minTolerance)+hitboxSum
	// ChaseAngle(PI, PI/4) for a melee pet; ChaseAngle(0, 2*PI) for a ranged
	// one, whose tolerance passes every bearing.
	chaseAngle := float32(math.Pi)
	gateAngle := &chaseAngle
	if chaseDistance > 0 {
		chaseAngle, gateAngle = 0, nil
	}
	if mutualChase {
		gateAngle = nil
	}
	x, y, z := creatureSplinePosition(motion, now)
	if inFlight && s.chasePositionOkay(motion, x, y, z, victim, victimOrient, nil, &maxTarget, gateAngle) {
		s.stopCreatureSpline(motion)
		setCreatureCannotReachTarget(motion, false, now)
		s.creatureSetInFront(motion, victim.X, victim.Y)
		return
	}
	chaseMoving := inFlight && motion.ScriptMoveType == movementGeneratorChase
	if motion.Moving && !inFlight {
		motion.Moving = false
		if motion.ScriptMoveType == movementGeneratorChase {
			motion.ScriptMoveType = 0
			setCreatureCannotReachTarget(motion, false, now)
			s.creatureSetInFront(motion, victim.X, victim.Y)
		}
	}
	if motion.ChaseTargetKnown && motion.ChaseTX == victim.X && motion.ChaseTY == victim.Y && motion.ChaseTZ == victim.Z && motion.ChaseTO == victimOrient && motion.ChaseMutual == mutualChase {
		return
	}
	motion.ChaseTX, motion.ChaseTY, motion.ChaseTZ, motion.ChaseTO = victim.X, victim.Y, victim.Z, victimOrient
	motion.ChaseTargetKnown, motion.ChaseMutual = true, mutualChase
	if !chaseMoving && s.chasePositionOkay(motion, x, y, z, victim, victimOrient, &minRange, &maxRange, gateAngle) {
		return
	}
	if !s.creatureSightAccessiblePlaceOK(motion, victim.X, victim.Y, victim.Z) {
		setCreatureCannotReachTarget(motion, true, now)
		s.stopCreatureSpline(motion)
		return
	}
	moveToward := distance3D(x, y, z, victim.X, victim.Y, victim.Z) > float64(maxRange)
	radius, angle := minTarget, normalizeScriptAngle(victimOrient+chaseAngle)
	if moveToward {
		radius = maxTarget
	}
	if mutualChase {
		angle = float32(math.Atan2(float64(y-victim.Y), float64(x-victim.X)))
	}
	points, ok := s.chasePath(motion, victim, victimMotion, !moveToward || !mutualChase, radius, angle, hitboxSum)
	if !ok {
		setCreatureCannotReachTarget(motion, true, now)
		s.stopCreatureSpline(motion)
		return
	}
	setCreatureCannotReachTarget(motion, false, now)
	facing := float32(math.Atan2(float64(victim.Y-y), float64(victim.X-x)))
	walk := !motionIsPet(motion) && chaseWalk(motion)
	s.launchCreaturePolySpline(motion, points, walk, movementGeneratorChase, facing, true, creatureSplineVelocityExplicit(motion, walk), now, 0)
}

// executePetMeleeAttack conducts the pet's physical swing on the target.
// owner is the pet owner's session (from the pet tick's owner lookup); it
// runs the full death chain on a creature kill.
func (s *Server) executePetMeleeAttack(ctx context.Context, motion *creatureMotion, owner *session, targetGUID uint64, isTargetPlayer bool, targetSess *session, targetHealth, targetArmor uint32, targetLevel uint8, targetX, targetY, targetZ float32, now time.Time) {
	// Unit::AttackerStateUpdate's head gate (Unit.cpp:2133-2140), the
	// PetAI::UpdateAI -> DoMeleeAttackIfReady (UnitAI.cpp:61-83) twin of
	// the wild-creature swing gate: a pacified pet, or one under
	// UNIT_STATE_CANNOT_AUTOATTACK (Unit.h:253: CONTROLLED | CHARGING |
	// CASTING), never swings, and a swing through a wall never fires.
	// The flag alone misses aura-only pacifies: the creature aura
	// pipeline never sets UNIT_FLAG_PACIFIED on MOD_PACIFY apply, so the
	// live MOD_PACIFY (25) / MOD_PACIFY_SILENCE (60) aura arms carry the
	// check, the creature-swing precedent. A blocked swing still stamps
	// the interval — the caller sets LastAttack after this call returns
	// (resetAttackTimer runs after AttackerStateUpdate returns,
	// UnitAI.cpp:72-73).
	pacified := motion.UnitFlags&unitFlagPacified != 0 ||
		len(s.creatureCasterAuraEffectsByType(motion, spellAuraModPacify)) > 0 ||
		len(s.creatureCasterAuraEffectsByType(motion, spellAuraModPacifySilence)) > 0
	liveX, liveY, liveZ := creatureSplinePosition(motion, now)
	if pacified || s.creatureCannotAutoAttack(motion, now) || !s.creatureLOSToVictim(motion, liveX, liveY, liveZ, targetGUID, targetX, targetY, targetZ) {
		return
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141-2142): AtTargetAttacked
	// engages the victim with the attacker ahead of the outcome roll — a
	// missed swing still pulls the victim into combat — and the victim's
	// charmer-or-owner engages too (Unit.cpp:8971-8973,
	// engageAttackedTargetOwner); then the attacker's own
	// MELEE_ATTACK-interrupt auras drop (a MELEE_ATTACK-interrupt aura
	// on the pet, such as Prowl stealth, does not survive its swings).
	// The wild-creature swing arm, verbatim.
	if isTargetPlayer && targetSess != nil && targetSess.player != nil {
		markPlayerInCombat(ctx, targetSess, motion.GUID)
	} else {
		s.triggerCreatureAggro(ctx, targetGUID, motion.GUID, true)
		s.engageAttackedTargetOwner(ctx, targetGUID, motion.GUID)
	}
	// AtTargetAttacked PvP arm (Unit.cpp:8983-8990): a pet/charmed
	// attacker flags its owner-player.
	s.flagTargetAttackedContestedPvP(motion.GUID, targetGUID, motion.Map, motion.InstanceID)
	s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagMeleeAttack)
	// Unit::AttackerStateUpdate (Unit.cpp:2147-2148): a creature turns
	// to face its victim on every swing unless possessed or
	// UNIT_FLAG2_DISABLE_TURN — the wild-creature swing arm, verbatim.
	if motion.UnitFlags&unitFlagPossessed == 0 && motion.UnitFlags2&unitFlag2DisableTurn == 0 && (!motion.Moving || !now.Before(motion.MoveEnds)) {
		faceAngle := float32(math.Atan2(float64(targetY-motion.Y), float64(targetX-motion.X)))
		if faceAngle < 0 {
			faceAngle += 2 * math.Pi
		}
		motion.Orientation = faceAngle
	}
	// GetMeleeHitRedirectTarget (Unit.cpp:2156): the victim's
	// ADD_CASTER_HIT_TRIGGER magnet takes the swing instead
	// (Intervene); AtTargetAttacked/facing ran on the original
	// victim, matching C++ order.
	if redirectGUID, ok := s.serverMeleeHitRedirect(ctx, motion, targetGUID); ok && redirectGUID != targetGUID {
		if ms := s.findSessionByGUID(redirectGUID); ms != nil && ms.player != nil {
			targetGUID, isTargetPlayer, targetSess = redirectGUID, true, ms
			targetHealth, targetArmor, targetLevel = ms.player.Health, ms.player.Armor, ms.player.Level
			targetX, targetY, targetZ = ms.player.X, ms.player.Y, ms.player.Z
		} else if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, redirectGUID); vm != nil {
			s.motionMu.Lock()
			targetGUID, isTargetPlayer, targetSess = redirectGUID, false, nil
			targetHealth, targetArmor, targetLevel = vm.Health, vm.Armor, uint8(vm.Level)
			targetX, targetY, targetZ = vm.X, vm.Y, vm.Z
			s.motionMu.Unlock()
		}
	}
	// Unit::CalculateDamage (Unit.cpp:2383): urand over
	// [uint32(min), uint32(max)] — discrete uniform, both ends inclusive,
	// so the integer max is reachable (a continuous float roll can never
	// land on it).
	damage := uint32(motion.MinDamage)
	if motion.MaxDamage > motion.MinDamage {
		loI, hiI := uint32(motion.MinDamage), uint32(motion.MaxDamage)
		damage = loI + uint32(rand.Intn(int(hiI-loI)+1))
	}
	if damage < 1 {
		damage = 1
	}

	// Guardian::UpdateDamagePhysical (StatSystem.cpp:1479-1554) composes
	// the pet's UNIT_FIELD_MINDAMAGE/MAXDAMAGE as
	// ((AP/14*att_speed + bonusDamage + weapon) + TOTAL_VALUE) * TOTAL_PCT,
	// then the hunter-pet happiness multiplier and the 61682/61683
	// MOD_ATTACKSPEED reduction scale the whole composed range — the
	// petPhysicalDamageRange composition. TOTAL_VALUE is the flat aura-13
	// leg (Unit::UpdateDamageDoneMods, Unit.cpp:9344-9372) and TOTAL_PCT
	// the gated 79 NORMAL-school product (Unit::UpdateDamagePctDoneMods,
	// Unit.cpp:9380-9416; pets swing BASE_ATTACK only, so no 122/0.5 leg).
	// CalculateMeleeDamage's addPctMods (Unit.cpp:1231-1237) drops the
	// TOTAL_PCT fold for an elemental damage school and re-derives through
	// Creature::CalculateMinMaxDamage, which carries neither the happiness
	// nor the bonusDamage/debuff legs; flat 13 rides either way.
	petKey := creatureAuraKeyForMotion(motion)
	swingSchool := s.creatureMeleeDamageSchoolMask(ctx, motion)
	composed := float64(damage)
	if total, _, _, _ := s.petGuardianAttackPower(owner, motion); total != 0 {
		speed := float64(motion.AttackTime) / 1000
		if speed <= 0 {
			speed = 2
		}
		composed += total / 14 * speed
	}
	composed += float64(s.creatureAuraDamageDoneFlat(petKey))
	if swingSchool&spellSchoolMaskNormal != 0 {
		composed += petGuardianBonusDamage(owner, motion)
		composed *= s.creatureAuraDamageDonePct(petKey)
		if motion.PetType == petTypeHunter {
			composed *= float64(petHappinessDamageMod(motion.Powers[4]))
		}
		composed *= s.petWeaponDamageSpeedDebuffPct(petKey)
	}
	if composed <= 0 {
		damage = 0
	} else {
		damage = uint32(composed)
	}
	if damage > 0 {
		damage = s.meleeDamageBonusDoneCreature(ctx, motion, nil, damage, protocol.BaseAttack, swingSchool, targetGUID)
	}
	if damage > 0 {
		ignoreResist := creatureAuraModifiersByMiscMask(s, creatureAuraKeyForMotion(motion), spellAuraModIgnoreTargetResist, swingSchool)
		damage, _ = s.applyMeleeDamageTaken(damage, swingSchool, ignoreResist, targetGUID, combatTarget{
			GUID: targetGUID, Map: motion.Map, InstanceID: motion.InstanceID,
		}, false, true)
	}

	// NpcBot white-attack multiplier (Unit.cpp:1243-1250): a bot pet
	// (IsNPCBotOrPet) scales by NpcBot.Mult.Damage.Physical after
	// MeleeDamageBonusTaken, before armor.
	damage = s.applyBotDamageMultiplier(motion.FlagsExtra, spellSchoolMaskNormal, damage)
	if swingSchool&spellSchoolMaskNormal != 0 && targetArmor > 0 {
		armor := float64(targetArmor)
		if !isTargetPlayer {
			if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil {
				armor = s.liveCreatureArmor(creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, vm, float64(targetArmor))
			}
		}
		if armor < 0 {
			armor = 0
		}
		if armor > 0 {
			// The pet's 123/269 ignore-resist arms run on the auto-swing
			// path (Unit.cpp:1632-1650, null spellInfo).
			armor = s.creatureIgnoreTargetResistArmor(creatureAuraKeyForMotion(motion), armor)
			damage = calcArmorReducedDamage(armor, uint8(motion.Level), targetLevel, damage)
		}
	}

	victimDodgeBP := int32(-1)
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance read the victim's
	// PLAYER_PARRY_PERCENTAGE / PLAYER_BLOCK_PERCENTAGE (Unit.cpp:2712/2788);
	// -1 keeps the legacy 5%-base fallback.
	victimParryBP := int32(-1)
	victimBlockBP := int32(-1)
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the victim-side
	// crit-taken arms — victimFlatCritTakenBP is the pre-resilience
	// SPELL_AURA_MOD_ATTACKER_MELEE_CRIT_CHANCE (187) total plus the
	// caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) total;
	// victimSpellWeaponCritBP is the post-resilience
	// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197) total.
	// The pet attacker can apply resilience (Unit::CanApplyResilience,
	// Unit.cpp:12333: owner is a player), so critReductionBP reduces the
	// 500 + flat resilience base for player victims (and for pet victims
	// through the owner's rating, per ApplyResilience's owner lookup).
	var critReductionBP, victimFlatCritTakenBP, victimSpellWeaponCritBP int32
	// Unit::GetUnitCriticalChanceDone's creature arm (Unit.cpp:2836-2844):
	// 5% base + SPELL_AURA_MOD_WEAPON_CRIT_PERCENT (52) +
	// SPELL_AURA_MOD_CRIT_PCT (290) from the pet's creature aura store,
	// gated on !CREATURE_FLAG_EXTRA_NO_CRIT (0x20000) — the flag zeroes the
	// whole base, so the adjustment is -500 flat and the aura totals are dropped.
	attackerCritAdjustBP := s.creatureAuraTypeSum(petKey, spellAuraModWeaponCritPercent)*100 +
		s.creatureAuraTypeSum(petKey, spellAuraModCritPct)*100
	if motion.FlagsExtra&0x00020000 != 0 {
		attackerCritAdjustBP = -500
	}
	if isTargetPlayer && targetSess != nil && targetSess.player != nil {
		victimDodgeBP = int32(math.Round(float64(targetSess.player.DodgePercentage) * 100))
		victimParryBP = int32(math.Round(float64(targetSess.player.ParryPercentage) * 100))
		victimBlockBP = int32(math.Round(float64(targetSess.player.BlockPercentage) * 100))
	}
	// Unit::RollMeleeOutcomeAgainst (Unit.cpp:2213-2232) +
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance victim arms
	// (Unit.cpp:2708/2777). Player victims parry (a weapon — modeled as level
	// >= 10, matching the wild-creature path) and block (CanBlock + Block >
	// 0); their own SPELL_AURA_MOD_PARRY_PERCENT (47) /
	// SPELL_AURA_MOD_BLOCK_PERCENT (51) totals add to the 5% base. Nobody can
	// parry or block a pet attacking from behind, and players can't dodge
	// from behind either (Unit.cpp:2213-2217) — SPELL_AURA_IGNORE_HIT_DIRECTION
	// (288) exempts the victim. A victim mid cast-bar cast cannot avoid
	// (Unit.cpp:2219-2224; the UNIT_STATE_CONTROLLED half has no Go
	// unit-state model, stays unbridged).
	canParry := false
	canBlock := false
	canDodge := true
	var victimParryBonusBP, victimBlockBonusBP, victimDodgeBonusBP int32
	if isTargetPlayer && targetSess != nil && targetSess.player != nil {
		// Unit::GetUnitParryChance (Unit.cpp:2712-2716): a player victim
		// parries only with the learned skill (CanParry) — see the
		// creaturemotion twin. Level 0 is an unloaded record and keeps
		// the legacy allow.
		canParry = targetSess.player.Level == 0 || targetSess.player.CanParry
		canBlock = targetSess.player.CanBlock && targetSess.player.Block > 0
		victimParryBonusBP = targetSess.totalAuraModifier(spellAuraModParryPercent) * 100
		victimBlockBonusBP = targetSess.totalAuraModifier(spellAuraModBlockPercent) * 100
		// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2861-2875): the 187
		// total and the caster-matched 308 total join the resilience base
		// (critDone + flats, Unit.cpp:2871); 197 applies after resilience.
		victimFlatCritTakenBP = int32(math.Round(float64(targetSess.playerAuraModifier(spellAuraModAttackerMeleeCritChance))*100)) +
			int32(math.Round(targetSess.victimCritChanceForCaster(motion.GUID)*100))
		resilBaseBP := int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP
		targetSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
		critReductionBP = int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP - resilBaseBP
		victimSpellWeaponCritBP = int32(math.Round(float64(targetSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)) * 100))
		if attackerInFront := hasInArc(targetSess.player.Orientation, targetSess.player.X, targetSess.player.Y, liveX, liveY, math.Pi); !attackerInFront && !targetSess.hasAuraType(spellAuraIgnoreHitDirection) {
			canParry = false
			canBlock = false
			canDodge = false
		}
		if targetSess.isNonMeleeSpellCast() || victimIsControlled(s, true, targetSess, combatTarget{}) {
			// Unit::RollMeleeOutcomeAgainst's casting/cc'd victim arm
			// (Unit.cpp:2238-2242): a victim mid cast-bar/channel/
			// auto-shot or controlled (confused/stunned/fleeing —
			// the 5/7/12 aura
			// twin) cannot parry/block/dodge.
			canParry = false
			canBlock = false
			canDodge = false
		}
	}
	// Unit::RollMeleeOutcomeAgainst's casting/cc'd victim arm
	// (Unit.cpp:2238-2242) for creature victims: the cast half bridges via
	// motion.CastingUntil, the CONTROLLED half via the 5/7/12 aura twin
	// (victimIsControlled).
	if !isTargetPlayer {
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil && (time.Now().Before(vm.CastingUntil) || victimIsControlled(s, false, nil, combatTarget{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID})) {
			canParry = false
			canBlock = false
			canDodge = false
		}
	}
	// Creature victims parry (5% base + 47) and block (5% base + 51) when the
	// attacker is in the front arc — 288 exempts — unless the template
	// carries CREATURE_FLAG_EXTRA_NO_PARRY (0x4) / NO_BLOCK (0x10). Totems
	// never avoid.
	if !isTargetPlayer {
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil && !s.isTotemGUID(targetGUID) {
			victimKey := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}
			// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the victim's
			// SPELL_AURA_MOD_DODGE_PERCENT (49) total adds to the 5% base
			// (dodge is not arc-gated for creatures).
			victimDodgeBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModDodgePercent)*100 + s.creatureDodgeBonusBP(vm)
			// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the
			// victim's 187 total and caster-matched 308 total are
			// pre-resilience; ApplyResilience no-ops for a creature victim
			// without a player owner — the pet-victim case (owner lookup,
			// Unit.cpp:12346) is handled below once the owner is known;
			// 197 applies after resilience.
			victimFlatCritTakenBP = creatureAuraModifierSum(s, victimKey, spellAuraModAttackerMeleeCritChance)*100 +
				int32(math.Round(creatureVictimCritChanceForCaster(s, victimKey, motion.GUID)*100))
			victimSpellWeaponCritBP = creatureAuraModifierSum(s, victimKey, spellAuraModAttackerSpellAndWeaponCritChance) * 100
			inFront := hasInArc(vm.Orientation, vm.X, vm.Y, liveX, liveY, math.Pi) ||
				s.creatureAuraTypeSum(victimKey, spellAuraIgnoreHitDirection) != 0
			// The casting/CC kill above (Unit.cpp:2238-2242) must not
			// be undone by this block re-enabling parry/block.
			avoidKilled := time.Now().Before(vm.CastingUntil) || victimIsControlled(s, false, nil, combatTarget{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID})
			// Creature::CanParry npcbot gate (Creature.cpp:3656,
			// Unit.cpp:2738-2740).
			if inFront && vm.FlagsExtra&0x00000004 == 0 && !avoidKilled && s.creatureCanParry(vm) {
				canParry = true
				victimParryBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModParryPercent)*100 + s.creatureParryBonusBP(vm)
			}
			if inFront && vm.FlagsExtra&0x00000010 == 0 && !avoidKilled {
				canBlock = true
				victimBlockBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModBlockPercent) * 100
				// GetUnitBlockChance's npcbot arm (Unit.cpp:2803-2804)
				// replaces the 5% base with the bot block stat (0 for
				// non-blocking classes, spellbreaker +90); aura 51 and
				// skill still add.
				victimBlockBonusBP += s.creatureBlockBonusBP(vm)
			}
			// Creature::CanDodge npcbot gate (Creature.cpp:3661,
			// Unit.cpp:2678-2680) and the bot-victim behind-arc
			// dodge kill — player rules (Unit.cpp:2225-2227).
			if !s.creatureCanDodge(vm) || (!inFront && vm.FlagsExtra&creatureFlagExtraNPCBot != 0) {
				canDodge = false
			}
		}
	}
	// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the whole creature arm
	// is gated on !victim->IsTotem() — totems never dodge.
	if !isTargetPlayer && s.isTotemGUID(targetGUID) {
		canDodge = false
	}
	// The glancing victim gate excludes pets (Unit.cpp:2276-2279); pets
	// glance like players on the attacker side (Unit.cpp:2276).
	isPetVictim := false
	if !isTargetPlayer {
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil {
			// No glancing blows on NPCBots or their pets
			// (Unit.cpp:2273-2275, IsNPCBotOrPet).
			isPetVictim = vm.OwnerGUID != 0 || vm.FlagsExtra&npcbotCreatureFlagMask != 0
			// Unit::ApplyResilience's owner lookup (Unit.cpp:12342-12351):
			// a player-owned pet victim takes crit-chance reduction from the
			// owner's resilience rating, against an attacker that can apply
			// it (the pet's owner is a player, Unit.cpp:12333). A non-player
			// vehicle victim takes no resilience (Unit.cpp:12342-12343).
			if isPetVictim && vm.OwnerGUID != 0 && s.creatureVictimTakesResilience(vm) {
				if ownerSess := s.findSessionByGUID(vm.OwnerGUID); ownerSess != nil {
					resilBaseBP := int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP
					ownerSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
					critReductionBP = int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP - resilBaseBP
				}
			}
		}
	}
	// Unit::RollMeleeOutcomeAgainst's sitting-victim arm (Unit.cpp:2246-2247):
	// a non-standing player victim always takes a crit when the attacker
	// has nonzero crit chance.
	victimSitting := isTargetPlayer && targetSess != nil && targetSess.player != nil && !unitIsStandState(targetSess.player.StandState)
	attackerExpertiseBP := s.creatureExpertiseReductionBP(petKey)
	// Unit::GetDefenseSkillValue (Unit.cpp:2638): the attacker is a pet
	// (TYPEID_UNIT), so a player victim reads the CURRENT defense skill;
	// the miss term reads GetMissPercentageFromDefense (StatSystem.cpp:729).
	var victimDefenseSkill, victimMissFromDefenseBP int32
	if isTargetPlayer && targetSess != nil {
		victimDefenseSkill = int32(targetSess.defenseSkillValue(false))
		victimMissFromDefenseBP = targetSess.missPercentageFromDefenseBP()
	} else if !isTargetPlayer {
		// GetCreatureDefense (Creature.cpp:3716) pet-swing twin:
		// crit-taken skill arm (Unit.cpp:2861) and
		// GetUnitMissChance's creature arm (:2770-2771).
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil {
			victimDefenseSkill = int32(s.creatureDefense(vm))
			victimMissFromDefenseBP = s.creatureDefenseMissBP(vm)
		}
	}
	// Unit::MeleeSpellMissChance (Unit.cpp:12425-12459) pet-attacker legs:
	// CanDualWield via the offhand flag (Unit.cpp:489-495), attacker
	// SPELL_AURA_MOD_HIT_CHANCE (54) and victim
	// SPELL_AURA_MOD_ATTACKER_MELEE_HIT_CHANCE (184) totals.
	hitBonusBP := s.creatureAuraTypeSum(petKey, spellAuraModHitChance) * 100
	if isTargetPlayer && targetSess != nil {
		hitBonusBP += targetSess.totalAuraModifier(spellAuraModAttackerMeleeHitChance) * 100
	} else if !isTargetPlayer {
		hitBonusBP += s.creatureAuraTypeSum(creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, spellAuraModAttackerMeleeHitChance) * 100
	}
	outcome, hitInfo, targetState := rollMeleeOutcome(uint8(motion.Level), targetLevel, true, isTargetPlayer, isPetVictim, false, false, victimSitting, motion.canDualWield(), canBlock, canParry, canDodge, critReductionBP, hitBonusBP, 0, attackerExpertiseBP, victimDodgeBP, s.creatureDodgeReductionBP(petKey)+s.creatureEnemyDodgeBP(petKey), attackerExpertiseBP, victimParryBonusBP, victimBlockBonusBP, victimParryBP, victimBlockBP, victimDodgeBonusBP, victimFlatCritTakenBP, victimSpellWeaponCritBP, attackerCritAdjustBP, victimDefenseSkill, victimMissFromDefenseBP)
	if isTargetPlayer && targetSess != nil {
		// Unit::CalculateMeleeDamage (Unit.cpp:1209-1223): the physical
		// immune check runs on any victim ahead of the outcome roll.
		if targetSess.isImmuneToDamage(swingSchool) {
			outcome = protocol.MeleeHitImmune
			// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the
			// immune arm sets HITINFO_NORMALSWING (0), not MISS.
			hitInfo = protocol.HitInfoNormalSwing
			targetState = protocol.VictimStateIsImmune
		}
	} else if !isTargetPlayer {
		if creatureImmuneToDamage(s, creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, swingSchool) {
			outcome = protocol.MeleeHitImmune
			// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the
			// immune arm sets HITINFO_NORMALSWING (0), not MISS.
			hitInfo = protocol.HitInfoNormalSwing
			targetState = protocol.VictimStateIsImmune
		} else if s.isCreatureEvadingInInstance(motion.Map, motion.InstanceID, targetGUID) {
			// Unit::RollMeleeOutcomeAgainst (Unit.cpp:2191-2192): a creature
			// victim in evade mode evades all melee swings.
			outcome = protocol.MeleeHitEvade
			// Unit::CalculateMeleeDamage (Unit.cpp:1272-1277): the evade
			// arm sets HITINFO_MISS | HITINFO_SWINGNOHITSOUND.
			hitInfo = protocol.HitInfoMiss | protocol.HitInfoSwingNoHitSound
			targetState = protocol.VictimStateEvades
		}
	}
	// Pet attackers read the dodge/parry-reduction arms from their creature
	// aura store (Unit::GetUnitDodgeChance / Unit::GetUnitParryChance,
	// Unit.cpp:2694-2703/2756-2759): the SPELL_AURA_MOD_COMBAT_RESULT_CHANCE
	// (248, VICTIMSTATE_DODGE) + SPELL_AURA_MOD_ENEMY_DODGE (251) totals ride
	// the dodge leg, and the SPELL_AURA_MOD_EXPERTISE (240)/4.0 total rides
	// both the dodge and parry legs. The victim-side crit-taken arms
	// (187/308 pre-resilience, 197 post-resilience, plus resilience itself —
	// the pet's owner is a player, Unit::CanApplyResilience) ride the roll
	// above.
	// The roll's player/pet-attacker flag is true here: pets glance like
	// players (Unit.cpp:2276) and, being player-controlled, never crush
	// (Unit.cpp:2311).
	blocked := uint32(0)
	switch outcome {
	case protocol.MeleeHitMiss, protocol.MeleeHitDodge, protocol.MeleeHitParry, protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		damage = 0
	case protocol.MeleeHitBlock:
		// Unit::CalculateMeleeDamage MELEE_HIT_BLOCK arm (Unit.cpp:1340-1376).
		var blockValue uint32
		var critChance int32
		if isTargetPlayer && targetSess != nil {
			blockValue, critChance = targetSess.shieldBlockParams()
		} else {
			blockValue = s.creatureShieldBlockValueFor(motion.Map, motion.InstanceID, targetGUID, uint32(targetLevel))
			critChance = s.creatureAuraTypeSum(creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, spellAuraModBlockCritChance)
		}
		var fullBlock bool
		blocked, fullBlock = applyShieldBlockValue(blockValue, critChance, damage)
		damage -= blocked
		if fullBlock {
			targetState = protocol.VictimStateBlocks
		}
	case protocol.MeleeHitGlancing:
		// Unit::CalculateMeleeDamage glancing leg (Unit.cpp:1377-1397) —
		// pets glance like players (Unit.cpp:2276).
		damage = glancingReducedDamage(damage, uint8(motion.Level), targetLevel)
	case protocol.MeleeHitCrit:
		// Hunter-pet attacker reactive (Unit.cpp:10334-10338): a crit
		// banks a combo point on the victim and arms the 4000ms
		// REACTIVE_WOLVERINE_BITE window; expiry clears the bank.
		if motion.PetType == petTypeHunter {
			s.grantCreatureComboPoints(motion, targetGUID, 1)
			s.motionMu.Lock()
			motion.wolverineUntil = now.Add(reactiveTimerStart)
			s.motionMu.Unlock()
		}
		damage *= 2
		// Unit::CalculateMeleeDamage MELEE_HIT_CRIT leg (Unit.cpp:1302-1319):
		// the victim's 203, the attacker's 163 product by the NORMAL
		// school mask, and the attacker's 169 sum by the victim's
		// creature-type mask AddPct after the doubling, ahead of the
		// resilience reduction below. The old twin doubled only.
		{
			var victimMask uint32
			if isTargetPlayer && targetSess != nil && targetSess.player != nil {
				victimMask = targetSess.playerCreatureTypeMask(targetSess.player)
			} else if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil {
				victimMask = creatureTypeMaskOf(uint32(uint8(vm.CreatureType)))
			}
			damage = s.creatureMeleeCritDamageBonus(petKey, creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, targetSess, isTargetPlayer, victimMask, damage)
		}
	}

	// Unit::CalculateMeleeDamage resilience tail (Unit.cpp:1418-1427):
	// the flat damage reduction applies on EVERY hit, not just crits —
	// the crit flag only selects the crit-damage reduction arm — ahead of
	// absorbs. A pet attacker is player-owned, so its victim's resilience
	// applies; player victims only here.
	if damage > 0 {
		if isTargetPlayer && targetSess != nil && owner != nil {
			targetSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
		}
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a player-owned
		// pet victim takes the owner's damage resilience too, behind the
		// same caster gate (Unit.cpp:12333); a non-player vehicle victim
		// takes none.
		if !isTargetPlayer && s.creatureCasterCanApplyResilience(motion) {
			if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil && s.creatureVictimTakesResilience(vm) {
				if ownerSess := s.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
					ownerSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
				}
			}
		}
	}

	// Unit::CalculateMeleeDamage CalcAbsorbResist tail (Unit.cpp:1435-1452):
	// absorbs soak the component ahead of the attack-state update — the
	// creature twin's block, verbatim in shape; the pet swings NORMAL
	// school only, so the single component carries it. absorbedDmg rides
	// the rage legs below (Unit.cpp:915-924: damage + absorbed).
	absorbedDmg := uint32(0)
	if damage > 0 {
		bypass := absorbIgnoreBypass(damage, s.creatureAbsorbIgnorePct(petKey, swingSchool))
		if isTargetPlayer && targetSess != nil {
			absorbed, rem := targetSess.applyAbsorptionShields(damage-bypass, uint8(swingSchool))
			absorbedDmg = absorbed
			damage = rem + bypass
			if rem == 0 && absorbed > 0 && bypass == 0 {
				hitInfo |= protocol.HitInfoFullAbsorb
			} else if absorbed > 0 {
				hitInfo |= protocol.HitInfoPartialAbsorb
			}
		} else if !isTargetPlayer {
			victimKey := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}
			absorbed, rem := s.applyCreatureAbsorptionShields(victimKey, damage-bypass, 1)
			absorbedDmg = absorbed
			damage = rem + bypass
			if rem == 0 && absorbed > 0 && bypass == 0 {
				hitInfo |= protocol.HitInfoFullAbsorb
			} else if absorbed > 0 {
				hitInfo |= protocol.HitInfoPartialAbsorb
			}
		}
	}

	// Unit::DealDamageMods (Unit.cpp:686-694) + DealMeleeDamage
	// (Unit.cpp:1471-1478): an in-flight victim takes no melee damage —
	// Mods zeroes it and folds it into absorb; DealMeleeDamage returns
	// before the damage legs, the parry haste and the shields, while the
	// ASU is still sent and procs still run.
	victimInFlight := isTargetPlayer && targetSess != nil && targetSess.inFlight
	if victimInFlight {
		absorbedDmg += damage
		damage = 0
	}

	// Unit::SendAttackStateUpdate reports the full damage with overkill
	// separate (Unit.cpp:5448-5449) — the ASU damage is never clamped to
	// the victim's health; the lethal arms below branch on the same
	// unclamped value.
	overkill := uint32(0)
	if damage >= targetHealth {
		overkill = damage - targetHealth
	}

	// Unit::DealMeleeDamage (Unit.cpp:1480-1510): when the victim parries,
	// its next attack is hastened — the 20%/60% remaining bands come from
	// the pristine swing (GetAttackTime divides the scaled field by
	// m_modAttackSpeedPct, which ApplyAttackTimePercentMod scales
	// identically), while the remaining time is the live aura-scaled timer
	// (GetAttackTime*m). So bands stay pristine; only the remaining uses
	// the victim's hasted swing. A dual-wielding victim hastens the
	// off-hand timer instead when its remaining time is shorter
	// (Unit.cpp:1487-1498), and an in-flight victim takes no parry haste
	// (DealMeleeDamage returns first, Unit.cpp:1471-1478).
	if targetState == protocol.VictimStateParry && !victimInFlight {
		if isTargetPlayer && targetSess != nil && targetSess.player != nil {
			vMainSpeed := time.Duration(targetSess.player.AttackTime) * time.Millisecond
			if vMainSpeed <= 0 {
				vMainSpeed = 2 * time.Second
			}
			vSwing := targetSess.getHastedMeleeSpeed(vMainSpeed, false)
			elapsed := now.Sub(targetSess.lastSwing)
			if elapsed < vSwing {
				rem := vSwing - elapsed
				offRem := time.Duration(-1)
				var vOffSpeed, vOffSwing time.Duration
				if targetSess.haveOffhandWeapon() && !targetSess.lastOffhandSwing.IsZero() {
					vOffSpeed = time.Duration(targetSess.player.OffhandAttackTime) * time.Millisecond
					if vOffSpeed <= 0 {
						vOffSpeed = 2 * time.Second
					}
					vOffSwing = targetSess.getHastedMeleeSpeed(vOffSpeed, true)
					if offElapsed := now.Sub(targetSess.lastOffhandSwing); offElapsed < vOffSwing {
						offRem = vOffSwing - offElapsed
					}
				}
				if offRem >= 0 && offRem < rem {
					offHasted := calcParryHastedRemaining(offRem, vOffSpeed)
					targetSess.lastOffhandSwing = now.Add(-(vOffSwing - offHasted))
				} else {
					hasted := calcParryHastedRemaining(rem, vMainSpeed)
					targetSess.lastSwing = now.Add(-(vSwing - hasted))
				}
			}
		} else if !isTargetPlayer {
			s.motionMu.Lock()
			if vm := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, targetGUID); vm != nil {
				if vm.FlagsExtra&creatureFlagExtraNoParryHasten == 0 {
					cSpeed := time.Duration(vm.AttackTime) * time.Millisecond
					if cSpeed <= 0 {
						cSpeed = 2 * time.Second
					}
					cSwing := time.Duration(float64(cSpeed) * s.creatureAttackTimeFactor(creatureAuraKeyForMotion(vm)))
					// Aura 9 scales BASE_ATTACK only (SpellAuraEffects.cpp:3980),
					// so the offhand remaining reads its own arm's interval.
					cOffSwing := time.Duration(float64(cSpeed) * s.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(vm), true))
					elapsed := now.Sub(vm.LastAttack)
					if elapsed < cSwing {
						rem := cSwing - elapsed
						// Unit::DealMeleeDamage (Unit.cpp:1487-1496) is
						// either/or: the OFF_ATTACK timer takes the haste
						// only when its remaining time is shorter than the
						// base timer's (haveOffhandWeapon() && offtime <
						// basetime); otherwise only the base timer is cut.
						offRem := time.Duration(-1)
						if vm.canDualWield() && !vm.LastOffhandAttack.IsZero() {
							if offElapsed := now.Sub(vm.LastOffhandAttack); offElapsed < cOffSwing {
								offRem = cOffSwing - offElapsed
							}
						}
						if offRem >= 0 && offRem < rem {
							offHasted := calcParryHastedRemaining(offRem, cSpeed)
							vm.LastOffhandAttack = now.Add(-(cOffSwing - offHasted))
						} else {
							hasted := calcParryHastedRemaining(rem, cSpeed)
							vm.LastAttack = now.Add(-(cSwing - hasted))
						}
					}
				}
			}
			s.motionMu.Unlock()
		}
	}

	// Unit::DealDamage (Unit.cpp:789-813): rage from damage dealt for
	// a POWER_RAGE pet (scripted SetPowerType; stock pets are
	// focus/energy/mana), main-hand factor doubled on crit. Skipped
	// when DealDamage is not reached, for in-flight victims, and for
	// god victims (the :735 return precedes the leg).
	switch outcome {
	case protocol.MeleeHitNormal, protocol.MeleeHitCrit, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing, protocol.MeleeHitBlock:
		if damage+absorbedDmg > 0 && !victimInFlight && !(isTargetPlayer && targetSess != nil && targetSess.godCheatActive()) {
			factor := uint32(float32(motion.AttackTime) / 1000.0 * 3.5)
			if outcome == protocol.MeleeHitCrit {
				factor *= 2
			}
			s.motionMu.Lock()
			next, changed := s.addCreatureRageDealtLocked(motion, motion.Level, damage+absorbedDmg, factor)
			s.motionMu.Unlock()
			if changed {
				s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldPower1 + powerRage: next})
			}
		}
	}

	asuPkt := protocol.BuildAttackerStateUpdateFull(motion.GUID, targetGUID, []protocol.AttackerStateUpdateDamage{{SchoolMask: swingSchool, Damage: damage, Absorb: absorbedDmg}}, overkill, hitInfo, targetState, blocked)
	if isTargetPlayer && targetSess != nil {
		// Unit::SendAttackStateUpdate: SendMessageToSet on the attacker — the
		// pet's visibility set; the pet has no session leg.
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE), asuPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD negates the damage
		// after the attacker-state update (sent pre-DealDamage in C++).
		// shieldGateDamage keeps the pre-god value for the damage-shield
		// gate below (Unit.cpp:1555).
		shieldGateDamage := damage
		damage = targetSess.negateGodModeDamage(damage)
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060): split-damage auras
		// (81/153) redirect part of the damage to the aura's caster, ahead
		// of the 300 share leg.
		if owner != nil && damage > 0 {
			damage = owner.server.splitDamageToCaster(ctx, targetGUID, true, creatureAuraKey{}, motion.GUID, damage, 1)
		}
		// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
		if owner != nil && damage > 0 {
			owner.splitShareDamagePct(ctx, targetGUID, true, creatureAuraKey{}, motion.GUID, damage, 1)
		}
		// Unit::DealDamage (Unit.cpp:869-870): HIGHEST_HIT_RECEIVED fires
		// for any damage to a player victim, pet attackers included.
		targetSess.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
		// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
		// creatures are signaled OwnerAttackedBy on any non-DoT damage —
		// DealDamage is reached when the swing carries damage or absorb,
		// but never for an in-flight victim (DealMeleeDamage returns
		// first, Unit.cpp:1471-1478).
		if (shieldGateDamage > 0 || absorbedDmg > 0) && !victimInFlight {
			s.triggerPetDefensive(ctx, targetSess.player.Map, targetSess.player.InstanceID, targetGUID, motion.GUID, scripting.CreatureEventOnOwnerAttackedAt)
		}
		// Duel defeat (Unit.cpp:825-853, 957-973): a pet is controlled by its owner
		// (GetControllingPlayer, Unit.cpp:5996) — the blow lands as a duel
		// defeat when the owner is the victim's duel opponent; a lethal blow
		// from anyone else's pet kills and interrupts instead.
		var petOwnerGUID uint64
		if owner != nil && owner.player != nil {
			petOwnerGUID = owner.playerGUID
		}
		if duelDefeatOnDamage(targetSess, petOwnerGUID, damage, targetHealth) {
			// Duel defeat consumed the hit — loser at 1 HP, duel complete.
		} else if damage >= targetHealth {
			targetSess.player.Health = 0
			targetSess.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((motion.GUID>>24)&0xFFFFFF), 1)
			// GetCharmerOrOwnerPlayerOrPlayerItself (Unit.cpp:11164) resolves a
			// player-owned pet to its owner: PvP death.
			targetSess.killPlayer(ctx, owner, true, true)
			// Unit::Kill's PROC_FLAG_KILL leg (Unit.cpp:11283-11290) on
			// the pet attacker's own auras: killPlayer fires the owner
			// player's KILL leg (death.go), never the pet actor's — the
			// boss_ai spell-site twin.
			s.fireCreatureMeleeAuraProcs(ctx, motion, targetGUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      motion.GUID,
			})
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): the attacker is the
			// pet — C++ Unit::Kill fires the pet arm (the owner's pet is the
			// attacker itself) AND the player-victim branch arm, i.e. two
			// dispatches with the pet (Unit.cpp pet arm + 11359-11361).
			s.fireCreatureTargetDied(ctx, motion, targetSess.luaPlayer())
			s.fireCreatureTargetDied(ctx, motion, targetSess.luaPlayer())
			// SmartAI::KilledUnit, same double dispatch (Unit.cpp pet arm
			// + 11359-11361): the pet takes both arms on itself.
			s.smartKilledUnit(ctx, motion, targetSess.playerGUID)
			s.smartKilledUnit(ctx, motion, targetSess.playerGUID)
		} else {
			targetSess.player.Health -= damage
			// Unit::DealDamage (Unit.cpp:742-747, 896-897): absorbed
			// damage strips TAKE_DAMAGE-interrupt auras (the removal runs
			// before the !damage early-return); a non-lethal hit strips
			// DIRECT_DAMAGE-interrupt auras alongside. Neither strips on
			// a miss (no damage, no absorb) or an in-flight swing
			// (DealMeleeDamage returns before DealDamage, Unit.cpp:1471).
			if damage > 0 {
				targetSess.procDamageAuras(true, damage)
			} else if absorbedDmg > 0 && !victimInFlight {
				targetSess.procDamageAuras(false)
			}
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage
			// received. Skipped when DealDamage is not reached (no damage
			// or absorb) and for in-flight victims (Unit.cpp:1471-1478).
			if (damage > 0 || absorbedDmg > 0) && !victimInFlight {
				targetSess.grantRageFromDamageTaken(ctx, damage+absorbedDmg)
			}
			// Unit::DealDamage (Unit.cpp:906-913): random durability loss on
			// HIT TAKEN — the victim is a player.
			targetSess.rollDurabilityLossOnHit(ctx, damage)
			// Unit::DealDamage (Unit.cpp:934-952): pushback — pet melee
			// carries no spellProto, so the victim's cast/channel is always
			// delayed on damage > 0, like the C++ null-spellProto path.
			if damage > 0 {
				targetSess.delayCurrentCast()
				targetSess.delayCurrentChannel()
			}
			targetSess.sendPlayerUpdate()
		}
		// Unit::AttackerStateUpdate's ProcSkillsAndAuras tail (Unit.cpp:2169):
		// after DealMeleeDamage the pet's own auras evaluate the done-side
		// melee event — ProcAttacker = PROC_FLAG_DONE_MELEE_AUTO_ATTACK |
		// PROC_FLAG_DONE_MAINHAND_ATTACK (Unit.cpp:1194; pets swing
		// BASE_ATTACK only), PROC_SPELL_TYPE_NONE, PROC_SPELL_PHASE_NONE,
		// outcome-derived hit mask (pet melee has no block roll). Runs on
		// both arms regardless of outcome or lethality, matching C++ (the
		// call is unconditional after DealMeleeDamage); the trigger spell
		// targets the victim.
		s.fireCreatureAuraProcLoop(ctx, motion, targetGUID, procEventInfo{
			typeMask:       procFlagDoneMeleeAutoAttack | procFlagDoneMainhandAttack,
			schoolMask:     swingSchool,
			spellTypeMask:  procSpellTypeNone,
			spellPhaseMask: procSpellPhaseNone,
			hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, 0),
			actorGUID:      motion.GUID,
			damage:         damage,
		})
		// The victim leg of the same call: the player victim's own
		// Taken-side proc auras fire on the melee event
		// (PROC_FLAG_TAKEN_MELEE_AUTO_ATTACK, Unit.cpp:1195), the
		// trigger spell targeting the pet attacker.
		targetSess.procVictimAuraTriggers(ctx, motion.GUID, outcome, hitInfo, targetState, blocked, damage)
		// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the player victim's
		// SPELL_AURA_DAMAGE_SHIELD (15) effects strike the pet attacker
		// after a damaging melee hit, gated on the pre-god damage (see
		// shieldGateDamage above).
		if shieldGateDamage > 0 {
			s.applyDamageShieldRetaliation(ctx,
				damageShieldSide{sess: targetSess, isPlayer: true},
				damageShieldSide{key: creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}},
				shieldGateDamage)
		}
	} else {
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060): split-damage auras
		// (81/153) redirect part of the damage to the aura's caster, ahead
		// of the 300 share leg.
		if owner != nil && damage > 0 {
			damage = owner.server.splitDamageToCaster(ctx, targetGUID, false, creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, motion.GUID, damage, 1)
		}
		// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
		if owner != nil && damage > 0 {
			owner.splitShareDamagePct(ctx, targetGUID, false, creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}, motion.GUID, damage, 1)
		}
		// Unit::SendAttackStateUpdate: the pet attacker's visibility set, not
		// the whole instance.
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE), asuPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		var killedTarget combatTarget
		var killed bool
		var killX, killY, killZ float32
		var killPhase uint32
		var pendingValues map[int]uint32
		// SmartAI DAMAGED (32) / DAMAGED_TARGET (33) fire ahead of the lock
		// (smartDamagedPreLock): the attacker is the pet motion (no SmartAI,
		// so 33 is a no-op); the victim resolves by GUID. Gated on the
		// DealDamage-reached condition — a missed swing carries no damage
		// and no absorb, so no DamageTaken hooks, no tap and no threat
		// (Unit::AttackerStateUpdate: the ASU is sent; DealDamage is not
		// reached).
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil && (damage > 0 || absorbedDmg > 0) {
			s.smartDamagedPreLock(ctx, vm, motion, motion.GUID, targetGUID, damage)
		}
		s.motionMu.Lock()
		cMotion := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, targetGUID)
		if cMotion != nil && (damage > 0 || absorbedDmg > 0) {
			if cMotion.BossAI == nil {
				cMotion.BossAI = getBossAIForCreature(cMotion, cMotion.ScriptName)
			}
			// Unit::DealDamage (Unit.cpp:701-704): pet damage fires the
			// victim's DamageTaken like any attacker; the pet motion
			// carries no BossAI, so the DamageDealt leg is a documented
			// no-fire (C++ PetAI::DamageDealt is a base no-op).
			fireDealDamageAIHooks(ctx, s, cMotion, motion, motion.GUID, targetGUID, &damage)
			// Unit::DealDamage tap block (Unit.cpp:872-876): pet damage
			// taps for the owner (Creature::SetLootRecipient's
			// GetCharmerOrOwnerPlayerOrPlayerItself).
			var tapPlayer, tapGroup uint64
			if owner != nil && owner.player != nil {
				tapPlayer, tapGroup = owner.playerGUID, owner.groupID
			}
			newlyTapped := s.recordCreatureTap(cMotion, tapPlayer, tapGroup, damage, cMotion.Health, true)
			// Unit::DealDamage (Unit.cpp:905-906): the victim's threat
			// manager adds threat for the attacker — the pet, not its
			// owner. The add runs even on the killing blow (C++ order);
			// the death branch below clears the table right after.
			// AddThreat takes the attacker's own school multipliers (no
			// spell, so the NORMAL mask), mirroring the player melee
			// twin (combat.go) — a pet carrying a MOD_THREAT aura
			// multiplies its melee threat the same way.
			if cMotion.ThreatMgr == nil {
				cMotion.ThreatMgr = NewThreatManager(cMotion)
			}
			threat := float32(damage) * s.creatureThreatMultiplier(cMotion.Map, cMotion.InstanceID, motion.GUID, 1)
			s.creatureAddThreat(cMotion, motion.GUID, threat, true, nil, motion)
			consumeKillCommandStack(motion)
			if damage >= cMotion.Health {
				// Snapshot the pre-kill target for the death chain, like the
				// player swing path's getCombatTarget-before-damage.
				killedTarget = combatTarget{
					GUID:       cMotion.GUID,
					Map:        cMotion.Map,
					InstanceID: cMotion.InstanceID,
					X:          cMotion.X,
					Y:          cMotion.Y,
					Z:          cMotion.Z,
					Health:     cMotion.Health,
					MaxHealth:  cMotion.MaxHealth,
					Level:      uint8(cMotion.Level),
				}
				killX, killY, killZ = cMotion.X, cMotion.Y, cMotion.Z
				killPhase = cMotion.PhaseMask
				cMotion.Health = 0
				cMotion.DynamicFlags |= unitDynFlagLootable
				cMotion.InCombat = false
				cMotion.TargetGUID = 0
				cMotion.Moving = false
				if cMotion.ThreatMgr != nil {
					cMotion.ThreatMgr.ClearThreat()
				}
				// The corpse keeps TAPPED when the tap survived to death
				// (Unit.cpp:11172-11175), so broadcast the real flags.
				pendingValues = map[int]uint32{unitFieldHealth: 0, unitFieldDynamicFlags: cMotion.DynamicFlags}
				killed = true
			} else {
				cMotion.Health -= damage
				healthUpdate := map[int]uint32{unitFieldHealth: cMotion.Health}
				// Unit::DealDamage (Unit.cpp:915-924): rage from damage received.
				if next, changed := s.addCreatureRageLocked(cMotion, cMotion.Level, damage+absorbedDmg); changed {
					healthUpdate[unitFieldPower1+powerRage] = next
				}
				if newlyTapped {
					healthUpdate[unitFieldDynamicFlags] = cMotion.DynamicFlags
				}
				pendingValues = healthUpdate
			}
		}
		s.motionMu.Unlock()
		if pendingValues != nil {
			s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, targetGUID, pendingValues)
		}
		if killed {
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): pet attacker → pet arm
			// + branch arm double dispatch (Unit.cpp pet arm + 11385-11387),
			// fired after the lootable flag, ahead of event 4 — all inside
			// the full death chain below (XP/loot/respawn/event 4), matching
			// the pet-spell kill path and C++ Unit::Kill.
			s.stopCreatureMotionInInstance(motion.Map, motion.InstanceID, targetGUID, killX, killY, killZ)
			s.broadcastThreatClearInInstance(motion.Map, motion.InstanceID, killX, killY, killZ, targetGUID, killPhase)
			if owner != nil && owner.player != nil {
				owner.onCreatureKilled(ctx, killedTarget, motion)
			} else if victim := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); victim != nil {
				// Owner session gone mid-tick: the full chain needs the
				// owner's session, so keep the pre-existing minimal
				// registration (health zero + lootable flag broadcast above)
				// and the event-3 double dispatch.
				// Unit::setDeathState(JUST_DIED) -> RemoveAllAurasOnDeath
				// (Unit.cpp): the death aura strip runs even on this minimal
				// path — ahead of the KilledUnit/JustDied hooks, matching
				// the C++ order (strip at Unit.cpp:11320, hooks at
				// 11324-11387). The 86 channel-death-item leg
				// (SpellAuraEffects.cpp:4690) rides ahead of the strip, and
				// death-persistent auras survive it, mirroring
				// onCreatureKilled's strip.
				// Unit::Kill's KILL/KILLED/DEATH proc legs (Unit.cpp:11257-11279)
				// fire before the strip, while the victim's auras are still
				// present — the boss_ai no-owner precedent: KILL on the
				// pet attacker's auras, KILLED on the victim's, DEATH on the
				// victim's; the KILL/KILLED legs gate on the victim not
				// being a critter, DEATH is unconditional. The pet/totem-
				// owner arm (Unit.cpp:11257-11263) stays vacuous here: the
				// attacker is the pet itself, and its owner unit is gone
				// with the session — no owner bearer exists to proc.
				if victim.CreatureType != creatureTypeCritter {
					s.fireCreatureMeleeAuraProcs(ctx, motion, targetGUID, procEventInfo{
						typeMask:       procFlagKill,
						spellTypeMask:  procSpellTypeMaskAll,
						spellPhaseMask: procSpellPhaseNone,
						hitMask:        procHitNone,
						actorGUID:      motion.GUID,
					})
					s.fireCreatureMeleeAuraProcs(ctx, victim, motion.GUID, procEventInfo{
						typeMask:       procFlagKilled,
						spellTypeMask:  procSpellTypeMaskAll,
						spellPhaseMask: procSpellPhaseNone,
						hitMask:        procHitNone,
						actorGUID:      motion.GUID,
					})
				}
				s.fireCreatureMeleeAuraProcs(ctx, victim, targetGUID, procEventInfo{
					typeMask:       procFlagDeath,
					spellTypeMask:  procSpellTypeMaskAll,
					spellPhaseMask: procSpellPhaseNone,
					hitMask:        procHitNone,
					actorGUID:      victim.GUID,
				})
				deathKey := creatureAuraKeyForMotion(victim)
				s.auraMu.Lock()
				var deathAuras []*activeAura
				for _, aura := range s.activeCreatureAuras[deathKey] {
					deathAuras = append(deathAuras, aura)
				}
				s.auraMu.Unlock()
				s.grantChannelDeathItems(ctx, deathAuras, victim.Level, true, victim.TapPlayerGUID, victim.TapGroupID, victim.CreatureType == creatureTypeCritter || victim.IsTotem)
				s.clearCreatureAurasOnDeath(deathKey)
				// ThreatManager::RemoveMeFromThreatLists (ThreatManager.cpp:690-697):
				// this path skips onCreatureKilled, so the death-side victim
				// drop must run here — otherwise the dead creature stays a
				// victim in every other table on the map/instance.
				s.removeThreatVictimFromAllLists(motion.Map, motion.InstanceID, targetGUID)
				// Unit::setDeathState (Unit.cpp:8901-8911) clears — the funnel leg,
				// fired here because this branch skips onCreatureKilled.
				s.clearCreatureDeathState(victim)
				s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(victim))
				s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(victim))
				// SmartAI::KilledUnit (SmartAI.cpp:578-581): the pet-arm
				// double dispatch (Unit.cpp:11324-11335 pet arm +
				// 11385-11387 branch arm) — the pet killer takes both
				// arms on itself, like the owner path's funnel; this
				// owner-gone branch previously fired only the Eluna
				// event-3 twin, so SMART_EVENT_KILL never fired here.
				if motion.OwnerGUID != 0 {
					s.smartKilledUnit(ctx, motion, targetGUID)
				}
				s.smartKilledUnit(ctx, motion, targetGUID)
				// SmartAI::JustDied (SmartAI.cpp:570-575): ProcessEventsFor
				// (SMART_EVENT_DEATH, killer) — Unit::Kill's JustDied leg
				// (Unit.cpp:11389-11391, after the KilledUnit arm, before the
				// Eluna Died fire below). The dispatch no-ops for non-SmartAI
				// victims (smartStateFor returns nil).
				s.smartJustDied(ctx, victim, motion.GUID)
				// Unit::Kill's SummonedCreatureDies leg (Unit.cpp:11393-11401):
				// right after ai->JustDied, a dead TempSummon notifies its
				// creature summoner's AI (SUMMONED_UNIT_DIES, 82); no-ops
				// unless the victim is a TempSummon.
				s.smartSummonedUnitDies(ctx, victim)
				// BossAI::_JustDied (ScriptedCreature.cpp:512-518): this
				// path skips onCreatureKilled, so the death hooks must fire
				// here — Lua 23+4 first (Eluna parity, kill.go:772), then
				// the native hook. Lua-scripted bosses keep their
				// summon cleanup on the event-4 fire (e.g. vancleef's
				// blackguards) even when the pet owner is gone mid-tick.
				// luaPlayer() is nil-safe for the gone owner; the killer
				// arg is informational on this path. When the owner is nil
				// outright no session twin exists, so the fire runs through
				// the server twin with the pet motion as killer — the
				// boss_ai no-owner precedent — instead of dropping event 4.
				if owner != nil {
					owner.fireCreatureDied(ctx, victim)
				} else {
					s.fireCreatureDiedByCreature(ctx, victim, motion)
				}
				if victim.BossAI != nil {
					victim.BossAI.OnDied(ctx, s, victim)
				}
				// CombatAI::JustDied (CombatAI.cpp:68-73): the AICOND_DIE death cast
				// at the pet killer — the funnel leg, fired here because this
				// branch skips onCreatureKilled.
				s.fireCreatureDeathCast(ctx, victim, motion.GUID)
				// GuardAI::JustDied (GuardAI.cpp:72-76): the zone-under-attack
				// leg, resolved through the pet motion's owner player —
				// an owner-gone pet broadcasts nothing (C++ has no pet
				// with an offline owner to resolve).
				s.fireGuardDeathBroadcast(victim, motion)
				// Unit::Kill loot leg (Unit.cpp:11169-11267): kill-time loot state
				// for this no-funnel chain - see recordCreatureKillLoot.
				s.recordCreatureKillLoot(victim, motion)
				// Unit::Kill reward leg (Unit.cpp:11199-11267) — the funnel leg,
				// fired here because this branch skips onCreatureKilled.
				s.grantCreatureKillReward(ctx, victim, motion)
				// Unit::Kill dungeon instance-binding block (Unit.cpp:11404-11425) — the funnel leg,
				// fired here because this path skips onCreatureKilled.
				s.bindInstanceOnNoFunnelKill(ctx, victim, motion)
				// Unit::Kill killing-blow achievement leg (Unit.cpp:11293-11297) — the funnel leg,
				// fired here because this branch skips onCreatureKilled; an owner-gone
				// pet resolves to no session, so this no-ops, C++-correct.
				s.creditNoFunnelKillingBlow(motion)
				// Unit::Kill battleground tail (Unit.cpp:11451+) - the funnel leg,
				// fired here because this branch skips onCreatureKilled.
				s.handleNoFunnelBattlegroundKill(victim, motion)
				// Creature::RemoveCorpse schedules the respawn for every death
				// (boss_ai.go precedent: the owner path gets it from
				// onCreatureKilled); placed ahead of the dead-leg stamp, so the
				// respawn legs run before the stamp like on that path.
				if victim.InstanceID == 0 {
					s.scheduleCreatureRespawn(ctx, uint32(targetGUID&0x00FFFFFF), uint32(math.Max(float64(victim.MaxHealth), 1)), time.Now())
				} else {
					s.scheduleInstanceCreatureRespawn(ctx, killedTarget, uint32(math.Max(float64(victim.MaxHealth), 1)), time.Now())
				}
				// TempSummon corpse/dead legs: the owner-session funnel
				// is skipped on this path, so stamp here, placed last
				// after the event-3/hook legs (the taken-side proc leg
				// below no-ops on the stripped/removed motion).
				s.checkDeadTempSummon(ctx, victim, time.Now())
			}
		}
		// Unit::DealMeleeDamage's victim leg (Unit.cpp:1194-1195): a pet's
		// BASE_ATTACK swing fires the creature victim's own taken-side proc
		// auras with PROC_FLAG_TAKEN_MELEE_AUTO_ATTACK, the trigger spell
		// targeting the pet attacker — the creature-side twin of the wild
		// path's procVictimAuraTriggers leg (creaturemotion.go) and the
		// player twin here (procs.go:2113). Runs after the damage legs
		// regardless of outcome (miss/dodge/parry/evade/immune carry the
		// outcome-derived hit mask, like the wild path's twin); on lethal
		// blows the victim's auras were stripped in the death chain, so
		// the event evaluates an empty set (net no-op). The pet's own
		// done-side melee leg (Unit.cpp:2169) fires after the taken-side
		// leg below.
		if victimMotion := s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); victimMotion != nil {
			s.fireCreatureAuraProcLoop(ctx, victimMotion, motion.GUID, procEventInfo{
				typeMask:       takenMeleeTypeMask(damage),
				schoolMask:     swingSchool,
				spellTypeMask:  procSpellTypeNone,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, 0),
				actorGUID:      motion.GUID,
				damage:         damage,
			})
		}
		// Unit::AttackerStateUpdate's ProcSkillsAndAuras tail (Unit.cpp:2169):
		// the pet's own done-side melee leg — the creature-victim twin of
		// the player-branch leg above. Fires regardless of outcome or
		// lethality; the pet's auras are unaffected by the victim's death.
		s.fireCreatureAuraProcLoop(ctx, motion, targetGUID, procEventInfo{
			typeMask:       procFlagDoneMeleeAutoAttack | procFlagDoneMainhandAttack,
			schoolMask:     swingSchool,
			spellTypeMask:  procSpellTypeNone,
			spellPhaseMask: procSpellPhaseNone,
			hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, 0),
			actorGUID:      motion.GUID,
			damage:         damage,
		})
		// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the creature victim's
		// SPELL_AURA_DAMAGE_SHIELD (15) effects strike the pet attacker
		// after a damaging melee hit. (The pet path models no absorb arm,
		// so the gate is the post-armor damage.)
		if damage > 0 {
			s.applyDamageShieldRetaliation(ctx,
				damageShieldSide{key: creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: targetGUID}},
				damageShieldSide{key: creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}},
				damage)
		}
	}
}

// petCanAutoCastTarget mirrors the aura-stack precheck of Spell::CanAutoCast
// (Spell.cpp:6461-6505): before a pet fires an autocast spell, C++ verifies
// the target does not already carry the same spell or a stack-rule-exclusive
// peer of any of the spell's aura effects — same spell ID, an EXCLUSIVE
// group peer, an EXCLUSIVE_FROM_SAME_CASTER peer from this caster, or an
// EXCLUSIVE_HIGHEST peer whose amount meets or beats this spell's base
// points (abs(BasePoints) <= abs(peer amount)). EXCLUSIVE_SAME_EFFECT
// carries no false arm in C++ ("further checks not necessary for autocast
// logic"). Go's executePetAutocast fired the spell unconditionally, so pets
// re-cast buffs onto already-buffed allies (and re-applied exclusive
// debuffs) every tick. The CheckPetCast / SelectSpellTargets containment
// tail of CanAutoCast (Spell.cpp:6506-6523) rides executePetAutocast's
// pre-filter: the power arm (petSpellPowerAffordable), the strict-range
// arm (checkCreatureSpellRange, the backstop's twin), and the self-cast
// containment arm (isSelfCastOnly → pet-self candidate only). The
// mid-cast and dead-owner arms need no pre-filter — the backstop fizzles
// them silently with no consumption, so the tick outcome matches C++'s
// whole-block skip. This is the aura-stack precheck only: target
// validity (CanAutoCast's SelectSpellTargets containment) rides the
// caller's pre-filter — petSpellCanTargetEnemy for the enemy leg, the
// ally-set membership for the friendly scan.
func (s *Server) petCanAutoCastTarget(ctx context.Context, owner *session, caster *creatureMotion, spell wotlk.Spell, targetGUID uint64) bool {
	if s == nil || s.Data == nil || caster == nil || targetGUID == 0 {
		return true
	}
	hasAuraEffect := false
	for _, eff := range spell.Effects {
		if spellEffectIsAuraEffect(eff) {
			hasAuraEffect = true
			break
		}
	}
	if !hasAuraEffect {
		return true
	}
	type auraPeer struct {
		spellID    uint32
		casterGUID uint64
		amounts    [3]int32
		mask       uint8
	}
	var peers []auraPeer
	if sess := s.findSessionByGUID(targetGUID); sess != nil && sess.player != nil {
		sess.castMu.Lock()
		for _, a := range sess.activeAuras {
			if a == nil || a.Stopped {
				continue
			}
			peers = append(peers, auraPeer{a.SpellID, a.CasterGUID, a.Amounts, a.EffectMask})
		}
		sess.castMu.Unlock()
	} else if owner != nil {
		if target, ok := owner.getCombatTarget(ctx, targetGUID); ok {
			s.auraMu.Lock()
			for _, a := range s.activeCreatureAuras[creatureAuraKeyForTarget(target)] {
				if a == nil || a.Stopped {
					continue
				}
				peers = append(peers, auraPeer{a.SpellID, a.CasterGUID, a.Amounts, a.EffectMask})
			}
			s.auraMu.Unlock()
		}
	}
	ownFirst := s.spellFirstRank(spell.ID)
	for _, eff := range spell.Effects {
		if !spellEffectIsAuraEffect(eff) {
			continue
		}
		ownBP := absAuraAmount(eff.BasePoints)
		for _, p := range peers {
			exSpell, found, err := s.Data.Spell(p.spellID)
			if err != nil || !found {
				continue
			}
			for index, exEff := range exSpell.Effects {
				if index >= 8 || exEff.Aura != eff.Aura {
					continue
				}
				if p.mask&(1<<uint(index)) == 0 {
					continue
				}
				if p.spellID == spell.ID {
					return false
				}
				switch s.spellGroupStackRule(ownFirst, s.spellFirstRank(p.spellID)) {
				case spellGroupStackRuleExclusive:
					return false
				case spellGroupStackRuleExclusiveSameCaster:
					if caster.GUID == p.casterGUID {
						return false
					}
				case spellGroupStackRuleExclusiveHighest:
					if ownBP <= absAuraAmount(p.amounts[index]) {
						return false
					}
				}
			}
		}
	}
	return true
}

// petAttackerForHelperTarget mirrors the victim legs of
// Unit::getAttackerForHelper (Unit.cpp:5627-5644) as PetAI.cpp:149-151
// calls them: the pet's own attacker first, then the owner's. The pet
// leg is the engaged victim — IsEngaged gates (Unit.cpp:5628-5629) and,
// for a pet, the victim returns only when the pet is in combat with it
// (:5631-5633); Go's motion.InCombat is the engaged twin and the
// caller runs autocast only on the live-victim path, so a non-zero
// petVictim here is already that victim. The CombatManager fallback
// (PvP refs, then owner PvP refs, then PvE refs, then owner PvE refs,
// :5636-5643) has no Go model — there is no combat-ref index — so an
// engaged pet with no victim, or an owner who is attacked but never
// attacked back, yields no enemy here and the spell falls through to
// the ally scan, where C++ would have cast on the ref target instead.
// The owner leg reads the owner's attackTarget (Unit::Attack victim,
// set on attack start, cleared on attack stop/death); a dead or ghost
// target resolves to no enemy.
func (s *Server) petAttackerForHelperTarget(ctx context.Context, motion *creatureMotion, owner *session, petVictim uint64) uint64 {
	// PetAI::UpdateAI (PetAI.cpp:149-151): pet->getAttackerForHelper(),
	// else owner->getAttackerForHelper() — the shared attackerForHelper
	// twin, so the pet victim leg carries the IsInCombatWith gate and
	// the ref fallback reaches an owner who is attacked but never
	// attacked back. The dead/ghost filter stays: CanAutoCast rejects
	// a dead enemy downstream in C++ too.
	_ = petVictim
	var target uint64
	if motion != nil {
		target = s.attackerForHelper(motion.Map, motion.InstanceID, motion.GUID)
	}
	if target == 0 && owner != nil && owner.player != nil {
		target = s.attackerForHelper(owner.player.Map, owner.player.InstanceID, owner.playerGUID)
	}
	if target == 0 || owner == nil {
		return 0
	}
	if tgt, ok := owner.getCombatTarget(ctx, target); !ok || tgt.Health == 0 {
		return 0
	}
	if sess := s.findSessionByGUID(target); sess != nil && sess.player != nil && sess.isDeadOrGhost() {
		return 0
	}
	return target
}

// petSpellCanTargetEnemy is the SelectSpellTargets containment twin for
// Spell::CanAutoCast's enemy leg (Spell.cpp:6506-6523): the enemy is a
// valid candidate only when some live effect would select it. An effect
// selects an enemy unit when its implicit target carries
// TARGET_CHECK_ENEMY in the SpellImplicitTargetInfo table
// (SpellInfo.cpp:218-330: 2 NEARBY_ENEMY, 6 TARGET_ENEMY, 15/16
// SRC/DEST_AREA_ENEMY, 24/54/104 CONE_ENEMY), when it targets the
// wire unit with no faction filter (25 TARGET_ANY —
// WorldObjectSpellTargetCheck's default arm, Spell.cpp:8364-8366, runs
// no faction check), or when it targets a dest at the enemy (28
// DYNOBJ_ENEMY, 53 DEST_TARGET_ENEMY — the ExplicitTargetMask
// DEST_LOCATION arm makes CanAutoCast return true outright,
// Spell.cpp:6517-6519). A SPELL_EFFECT_JUMP_DEST effect likewise
// targets its dest at the enemy (Leap's TARGET_DEST_CASTER_FRONT_LEAP,
// 55). Anything else — TARGET_ALLY/PARTY/RAID, caster, pet — never
// selects the enemy, so a friendly buff can never enter the pool on
// the victim.
func petSpellCanTargetEnemy(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.Effect == spellEffectJumpDest {
			return true
		}
		for _, target := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			switch target {
			case 2, 6, 15, 16, 24, 25, 28, 53, 54, 104:
				return true
			}
		}
	}
	return false
}

// executePetAutocast mirrors PetAI::UpdateAI's autocast block
// (PetAI.cpp:96-188): every autocast slot is evaluated, spells held by the
// global cooldown (SpellHistory::HasGlobalCooldown) or still cooling down
// (SpellHistory::IsReady) are skipped, and ONE eligible candidate is picked
// at random (urand over targetSpellStore) and cast non-triggered. Go
// previously fired only AutocastSpells[0] every tick with no cooldown or
// GCD gate, so multi-spell pets never rotated and on-cooldown spells were
// re-cast freely.
// Positive spells (SpellInfo::IsPositive, SpellInfo.cpp:1205-1208 — the
// SPELL_ATTR0_CU_NEGATIVE flag, not the per-effect fold) take the
// CanBeUsedInCombat in-combat gate (PetAI.cpp:133-137): skipped while the
// pet is neither in combat nor commanded to attack. Their enemy-first
// targeting (pet attacker, then owner attacker, PetAI.cpp:142-156) rides
// petAttackerForHelperTarget: the pet's engaged victim (the caller's
// live-victim targetGUID) then the owner's attackTarget; the
// CombatManager PvP/PvE-ref fallback (Unit.cpp:5636-5643) has no Go
// model and yields no enemy. An enemy candidate only enters the pool
// when the spell can target an enemy (petSpellCanTargetEnemy, the
// CanAutoCast containment twin), so friendly buffs never land on the
// victim. Per the C++ positivity classifier applied to the known
// pet-spell universe (defaultPetSpells/defaultHunterPetSpells, pets.go),
// Ghoul Leap (47482, JUMP_DEST) is the only positive enemy-targetable
// pet spell — every other enemy-targeted pet spell classifies negative
// (damage/taunt/CC/root/dispel) and every other positive one is
// self/friendly-targeted — so in practice the enemy leg fires for Leap
// (and now also on the owner's attacker, PetAI.cpp:150-151). The
// _allySet scan (PetAI.cpp:160-176) is the strip-20 port (pet+owner+
// group by GUID order, computed fresh per tick). SPELL_EFFECT_JUMP_DEST
// spells target enemies only (PetAI.cpp:158-160) and never fall through
// to the ally scan.
// Offensive spells take the victim leg (PetAI.cpp:183-190): the caller
// guarantees a live victim in combat, and CanBeUsedInCombat gates. The
// Spell::CanAutoCast aura-stack precheck rides petCanAutoCastTarget, and
// the containment tail rides the pre-filter in the loop below (power,
// strict range, self-cast).
func (s *Server) executePetAutocast(ctx context.Context, motion *creatureMotion, targetGUID uint64, now time.Time, allowEnemy bool) {
	if s == nil || motion == nil || len(motion.AutocastSpells) == 0 || s.Data == nil {
		return
	}
	owner := s.findSessionByGUID(motion.OwnerGUID)
	if owner == nil {
		return
	}
	// WorldObject::GetSpellModOwner (Object.cpp:2246-2261): the range
	// pre-filter below runs the backstop's CheckRange twin, which folds
	// the owner's SPELLMOD_RANGE — resolved the same way the backstop
	// does, so a possessed wild caster takes no mod owner.
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	type petAutocastCandidate struct {
		spell  wotlk.Spell
		target uint64
	}
	var candidates []petAutocastCandidate
	for _, spellID := range motion.AutocastSpells {
		if spellID == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		// PetAI.cpp:124-131 — HasGlobalCooldown / IsReady.
		if s.petGlobalCooldownActive(motion, spell, now) {
			continue
		}
		if !s.petSpellCooldownReady(motion, spell, now) {
			continue
		}
		// Spell::CanAutoCast (Spell.cpp:6506) — the CheckPetCast power
		// arm (Spell.cpp:6238-6243), filtered silently before the
		// random pick: an unaffordable spell never enters
		// targetSpellStore in C++.
		if !owner.petSpellPowerAffordable(motion, spell) {
			continue
		}
		// Spell::CanAutoCast containment (Spell.cpp:6509-6522): a
		// self-cast-only spell's target list is {caster}, so no
		// non-self target ever passes — except the pet itself, which
		// C++ scans as an ally (PetAI::UpdateAllies inserts the pet's
		// own GUID into _allySet, PetAI.cpp:600-622). Ground-targeted
		// spells skip containment outright (6509-6510: the dest is
		// placed on top of the intended target anyway); no containment
		// arm beyond self-cast is expressible here, since Go targets
		// the combat target / owner directly. The range arm below is
		// the CheckPetCast → CheckCast(true) strict-range leg
		// (Spell.cpp:6254, 6529-6578): the backstop's twin, reused so
		// the pre-filter verdict can never differ from the cast-time
		// one, and an out-of-range spell leaves the pool for an
		// in-range one instead of wasting the pick.
		selfCast := isSelfCastOnly(spell)
		usableInCombat := spell.Attributes&spellAttr0CantUsedInCombat == 0
		if spell.AttributesCu&spellAttr0CuNegativeMask == 0 {
			// Positive spell (PetAI.cpp:132-181).
			if usableInCombat && !motion.InCombat && motion.PetCommand != PetCommandAttack {
				continue
			}
			if selfCast {
				if s.petCanAutoCastTarget(ctx, owner, motion, spell, motion.GUID) {
					candidates = append(candidates, petAutocastCandidate{spell: spell, target: motion.GUID})
				}
				continue
			}
			// PetAI.cpp:142-156 — enemy first: the pet's attacker, then
			// the owner's (getAttackerForHelper, Unit.cpp:5627-5644).
			// petSpellCanTargetEnemy is the CanAutoCast containment twin
			// (Spell.cpp:6506-6523): without it a friendly buff would
			// pass the aura-stack/range pre-filter on the victim and
			// land on an enemy C++ never selects. usableInCombat rides
			// here because Go only runs autocast on the in-combat path,
			// where C++ CheckPetCast fails a CANT_USED_IN_COMBAT spell.
			spellUsed := false
			if allowEnemy {
				if enemyTarget := s.petAttackerForHelperTarget(ctx, motion, owner, targetGUID); enemyTarget != 0 && usableInCombat &&
					petSpellCanTargetEnemy(spell) &&
					s.petCanAutoCastTarget(ctx, owner, motion, spell, enemyTarget) &&
					s.checkCreatureSpellRange(motion, spell, enemyTarget, modOwner) {
					candidates = append(candidates, petAutocastCandidate{spell: spell, target: enemyTarget})
					spellUsed = true
				}
			}
			jumpToEnemy := false
			for _, eff := range spell.Effects {
				if eff.Effect == spellEffectJumpDest {
					jumpToEnemy = true
					break
				}
			}
			if jumpToEnemy {
				// PetAI.cpp:158-160 — pets must only jump to target:
				// a jump spell with no enemy never falls through to
				// the ally scan.
				continue
			}
			if spellUsed {
				continue
			}
			// PetAI.cpp:160-176 — the friendly scan over _allySet
			// (UpdateAllies, PetAI.cpp:600-622): the pet itself, the
			// owner when ungrouped, or the same-subgroup group members
			// in the owner's map when grouped — the owner is skipped by
			// the group loop (:615-616), so a grouped pet never buffs
			// its owner through this scan. _allySet is a std::set, so
			// the scan runs in GUID order and the first ally passing
			// CanAutoCast wins. Go computes the set fresh per tick
			// instead of caching it on the 10s UpdateAllies timer —
			// same membership, never stale.
			allies := []uint64{motion.GUID}
			if _, partyMembers, _, inGroup := owner.friendlyGroupSnapshot(); inGroup {
				for guid := range partyMembers {
					if guid == motion.OwnerGUID {
						continue
					}
					member := s.findSessionByGUID(guid)
					if member == nil || member.player == nil || owner.player == nil || member.player.Map != owner.player.Map || member.player.InstanceID != owner.player.InstanceID { // PetAI.cpp:627: Target->IsInMap(owner), anchored on the owner, not the pet
						continue
					}
					allies = append(allies, guid)
				}
			} else if ownerGUID := motion.OwnerGUID; ownerGUID != 0 {
				allies = append(allies, ownerGUID)
			}
			sort.Slice(allies, func(i, j int) bool { return allies[i] < allies[j] })
			for _, allyGUID := range allies {
				if s.petCanAutoCastTarget(ctx, owner, motion, spell, allyGUID) &&
					s.checkCreatureSpellRange(motion, spell, allyGUID, modOwner) {
					candidates = append(candidates, petAutocastCandidate{spell: spell, target: allyGUID})
					break
				}
			}
		} else if allowEnemy && !selfCast && targetGUID != 0 && motion.InCombat && usableInCombat &&
			s.petCanAutoCastTarget(ctx, owner, motion, spell, targetGUID) &&
			s.checkCreatureSpellRange(motion, spell, targetGUID, modOwner) {
			candidates = append(candidates, petAutocastCandidate{spell: spell, target: targetGUID})
		}
	}
	if len(candidates) == 0 {
		return
	}
	// PetAI.cpp:191-196 — urand(0, targetSpellStore.size() - 1).
	pick := candidates[rand.Intn(len(candidates))]
	owner.executePetSpell(ctx, motion, pick.spell, 0, protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: pick.target})
}

// petVictimHasBreakableCC bridges the PetAI::UpdateAI breakable-CC arm
// (PetAI.cpp:74-80): when the victim carries a breakable-by-damage
// crowd-control aura, the pet interrupts its non-melee casts and skips the
// rest of the tick — it must not exit combat and must not break the CC.
// The InterruptNonMeleeSpells half cancels the pet's pending cast-time
// cast (CastingUntil + token, L8) at the caller; the channeled-spell
// half (the CURRENT_CHANNELED_SPELL outer gate and the channeled
// self-exclusion) stays unmodeled — no pet channel-interrupt bridge — so
// the arm reduces to the tick-skip plus the cancel the caller applies.
// Covers player and creature victims via the shared
// breakableCCAuraPresent scan.
func (s *Server) petVictimHasBreakableCC(motion *creatureMotion, targetGUID uint64, isTargetPlayer bool, targetSess *session) bool {
	if s == nil || motion == nil || targetGUID == 0 {
		return false
	}
	if isTargetPlayer {
		if targetSess == nil {
			return false
		}
		return breakableCCAuraPresent(targetSess.activeAuras)
	}
	s.motionMu.Lock()
	victim := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, targetGUID)
	s.motionMu.Unlock()
	if victim == nil {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	return breakableCCAuraPresent(s.activeCreatureAuras[creatureAuraKeyForMotion(victim)])
}

func (s *session) executePetSpell(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, castCount uint8, target protocol.SpellTargetData) bool {
	return s.executePetSpellWithOptions(ctx, motion, spell, castCount, target, false)
}

// petAreaVictimPos resolves the pet spell's wire target to a position for
// the area-selection twin's DEST-ref center fallback. getCombatTarget
// resolves both player victims (pet autocast at its attack target) and
// creature-motion victims; the twin's `seen` map uses the wire GUID to
// exclude the explicit target from the area hits.
func (s *session) petAreaVictimPos(ctx context.Context, motion *creatureMotion, targetGUID uint64) *playerPos {
	if s == nil || s.server == nil || motion == nil || targetGUID == 0 {
		return nil
	}
	if target, ok := s.getCombatTarget(ctx, targetGUID); ok {
		return &playerPos{Map: target.Map, InstanceID: target.InstanceID, X: target.X, Y: target.Y, Z: target.Z, GUID: targetGUID, Sess: s.server.findSessionByGUID(targetGUID)}
	}
	return nil
}

// checkPetSpellCheckTarget is the pet-caster twin of the explicit-target
// SpellInfo::CheckTarget block in Spell::CheckCast (Spell.cpp:5372 —
// CheckTarget(m_caster, target, implicit=false) for a creature caster).
// C++ relative order: between the conditions block (5337-5348) and the
// behind/facing arms (5379-5384); runs for triggered casts too (no C++
// triggered exemption). Returns false when the cast must fizzle. Only
// arms with a Go motion model are bridged; the rest are documented
// below, matching the player path (spells.go) where it bridged them.
// The client-initiated gauntlet (pets.go checkPetSpellTarget) already
// sends fail codes for the CANT_TARGET_SELF and GM/invisibility arms;
// this is the shared backstop for AI and triggered pet casts, which
// fizzle silently like the other CheckCast twins here.
func (s *session) checkPetSpellCheckTarget(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, targetGUID uint64, explicitUnitTarget bool) bool {
	if s == nil || motion == nil {
		return true
	}
	// C++ only enters the block for m_targets.GetUnitTarget() != null.
	if !explicitUnitTarget {
		return true
	}
	// A gameobject guid in the unit slot is not a unit target: C++
	// carries the GO guid separately, so GetUnitTarget() is null and
	// this block is never entered (Spell.cpp:5370). Without this, the
	// arms below resolve the GO guid through getCombatTarget's
	// low-24-bit DB leg or the guid-entry template leg and can fizzle
	// the cast on an unrelated creature's death, type, or auras.
	if uint16(targetGUID>>48) == 0xF110 {
		return true
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1637-1638):
	// SPELL_ATTR1_CANT_TARGET_SELF with caster == target.
	if spell.AttributesEx&spellAttr1CantTargetSelf != 0 && targetGUID == motion.GUID {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1641-1642): the CanSeeOrDetect
	// visibility gate. C++ CanDetect (Object.cpp:1664-1680) routes pets
	// through their master's detection ("Pets don't have detection, they
	// use the detection of their masters"), so the controller session's
	// detect core is the exact twin: canDetectStealthOf +
	// canDetectInvisibilityOfPlayer, with the seer position, level and
	// arcs as the seer read, matching C++'s seer = controller
	// (GetCharmerOrOwner, charmer first).
	// Implicit is false for a creature caster (Spell.cpp:5372), so no
	// stealth exemption. Self targets pass automatically (a creature
	// GUID never resolves to a session); creature targets judge through petSeerSpellGateVisibleToCreature
	// on the session-seer leg and through the charmer motion's live aura
	// sums on the creature-charmer leg; CAN_TARGET_INVISIBLE
	// exempts. Sight-range and vehicle-accessory never run (distanceCheck defaults false) and the despawn leg runs in the wrappers (creatureInvisibleDueToDespawn); the GM and ghost legs run in the wrappers.
	if spell.AttributesEx6&spellAttr6CanTargetInvisible == 0 && s.server != nil {
		// Seer is the single charmer-first controller unit (Object.cpp:
		// 1664-1680, GetCharmerOrOwner), mirroring the wild twin: a
		// charmed pet judges through its charmer session, not the owner
		// session driving the cast; a creature charmer resolves to no
		// session, so the seer there is the charmer motion and the gate
		// judges through its live creature-aura detect sums
		// (wildCreatureCanDetectTarget). An unresolvable charmer motion
		// still fails open.
		seer := s
		var charmerMotion *creatureMotion
		if motion.CharmerGUID != 0 {
			if cs := s.server.findSessionByGUID(motion.CharmerGUID); cs != nil {
				seer = cs
			} else {
				seer = nil
				if targetGUID != motion.GUID {
					charmerMotion = s.server.findCreatureMotion(motion.Map, motion.InstanceID, motion.CharmerGUID)
				}
			}
		}
		if seer != nil {
			if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
				if !s.server.petSeerSpellGateVisibleToPlayer(motion, seer, ts) {
					return false
				}
			} else if targetGUID != motion.GUID {
				if tm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); tm != nil && uint16(targetGUID>>48) != 0xF110 {
					if !s.server.petSeerSpellGateVisibleToCreature(motion, seer, tm) {
						return false
					}
				}
			}
		} else if charmerMotion != nil {
			if !s.server.creatureSeerSpellGateVisibleTarget(charmerMotion, targetGUID) {
				return false
			}
		}
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1650-1651):
	// SPELL_ATTR1_CANT_TARGET_IN_COMBAT with an in-combat target. The
	// half rides unitTargetPetInCombat.
	if spell.AttributesEx&spellAttr1CantTargetInCombat != 0 && (s.unitTargetInCombat(targetGUID) || s.unitTargetPetInCombat(targetGUID)) {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1654-1662):
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, between in-combat (1650) and the
	// player-caster block in C++ order, outside the caster != target
	// block, so self targets judge it too. Reuses the gauntlet read
	// verbatim: a player target's ghost bit (PlayerFlags, the
	// triggered-funnel read); creature targets carry no ghost aura
	// state and read false, as on the funnel. A ghost-only spell
	// rejects a non-ghost target; any other spell rejects a ghost
	// target. Unresolvable targets fail open, like the dead gate.
	if s.server != nil {
		targetGhost := false
		targetResolves := false
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			targetGhost = ts.player.PlayerFlags&playerFlagGhost != 0
			targetResolves = true
		} else if _, ok := s.getCombatTarget(ctx, targetGUID); ok {
			targetResolves = true
		}
		if targetResolves {
			if spell.AttributesEx3&spellAttr3OnlyTargetGhosts != 0 {
				if !targetGhost {
					return false
				}
			} else if targetGhost {
				return false
			}
		}
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1667-1692): the CANT_TARGET_TAPPED,
	// PICKPOCKET and DISARM arms sit inside C++'s
	// `caster->GetTypeId() == TYPEID_PLAYER` block — vacuous for a pet
	// caster, so they are correctly absent here.
	// SpellInfo::CheckTarget (SpellInfo.cpp:1697-1710): corpse targets —
	// no Go corpse-target model on the pet path; documented no-bridge.
	// SpellInfo::CheckTarget (SpellInfo.cpp:1712-1713):
	// SPELL_ATTR3_ONLY_TARGET_PLAYERS with a non-player target.
	if spell.AttributesEx3&spellAttr3OnlyTargetPlayers != 0 {
		if _, isPlayer := s.targetCreatureTypeMask(ctx, targetGUID); !isPlayer {
			return false
		}
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1715-1716): dead targets fail
	// unless the spell allows them (IsAllowingDeadTarget, 1177).
	// Unresolvable targets fail open, like the LOS arms below.
	if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
		// C++ IsAlive() is false for ghosts too (deathState CORPSE);
		// ghosts carry Health=1 in Go (death.go:473), so the health
		// read alone misses them — the session ghost read closes it,
		// mirroring the completion net. The ghost arm above already
		// fails ghost targets for non-ghost spells; this leg is what
		// fails a ghost-only spell on a ghost target that does not
		// allow dead targets.
		if (tgt.Health == 0 || s.ghostAttackTargetBlocked(targetGUID)) && !spellAllowsDeadTarget(spell) {
			return false
		}
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1718-1720): the implicit-only
	// crowd-control gate is vacuous — C++ passes implicit=false for
	// creature casters. (SpellInfo.cpp:1723 UNIT_FLAG_NOT_SELECTABLE is
	// commented out in C++; vacant.)
	// SpellInfo::CheckTarget (SpellInfo.cpp:1728): target creature-type
	// gate, ahead of the aura-state/aura-spell gates in C++ order.
	if failReason := s.checkTargetCreatureType(ctx, spell, targetGUID); failReason != 0 {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1736-1743): GM-mode /
	// GM-invisibility, firing only for non-positive spells
	// (GetAffectingPlayer() || !IsPositive()). GetAffectingPlayer
	// (Object.cpp:2235) is the charmer-or-owner chain's player, so a
	// charmed caster's gate reads its charmer session, not the
	// pre-charm owner; every reachable pet-path entry runs on the
	// owner/charmer session, so the GUID legs always hold today and
	// the condition keeps the arm C++-exact for ownerless motions.
	// Self-targets are exempt (unitTarget != caster).
	if targetGUID != motion.GUID && (s.server.creatureAffectingPlayerSession(motion) != nil || !spellIsPositive(spell)) && s.server.gmAttackTargetBlocked(targetGUID) {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1745-1747): in-flight targets.
	if s.explicitTargetFlyingBlocked(spell, targetGUID) {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1757-1766): target aura-state
	// requirements. C++ skips both arms for vehicle casters and when the
	// target is the caster's charmer/owner. The exemption is a single
	// unit, charmer-first (Unit.h:1175, IsCharmed() ? GetCharmer() :
	// GetOwner()) — not owner-or-banked-owner: CharmOwnerGUID is the
	// banked pre-charm owner, so a charmed pet exempts its charmer and
	// no longer its original owner. Documented delta: targetHasAuraState
	// filters per-caster attributed auras on the owner's GUID, while
	// pet-applied auras record the pet's motion GUID as caster.
	charmerOrOwner := motion.OwnerGUID
	if motion.CharmerGUID != 0 {
		charmerOrOwner = motion.CharmerGUID
	}
	charmerExempt := targetGUID == charmerOrOwner
	if !charmerExempt {
		if spell.TargetAuraState != 0 && !s.targetHasAuraState(ctx, targetGUID, spell.TargetAuraState, spell) {
			return false
		}
		if spell.ExcludeTargetAuraState != 0 && s.targetHasAuraState(ctx, targetGUID, spell.ExcludeTargetAuraState, spell) {
			return false
		}
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1769-1773): target aura-spell
	// requirements (no charmer exemption in C++). The aura-spell ids
	// resolve through SpellMgr::GetSpellIdForDifficulty
	// (SpellMgr.cpp:178-225), as C++ does at SpellInfo.cpp:1769-1772;
	// the caster is the pet motion, so the mode reads from its map.
	if spell.TargetAuraSpell != 0 && !s.targetHasAura(ctx, targetGUID, s.server.spellIDForDifficulty(spell.TargetAuraSpell, motion.Map, motion.InstanceID)) {
		return false
	}
	if spell.ExcludeTargetAuraSpell != 0 && s.targetHasAura(ctx, targetGUID, s.server.spellIDForDifficulty(spell.ExcludeTargetAuraSpell, motion.Map, motion.InstanceID)) {
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1776-1778):
	// SPELL_AURA_PREVENT_RESURRECTION — the last arm, after the
	// aura-spell gates. Reuses the completion twin verbatim:
	// spellHasResurrectEffect (SELF_RESURRECT, RESURRECT,
	// RESURRECT_NEW) plus targetHasPreventResurrectionAura (player
	// session aura-type list, creature live aura scan; unresolvable
	// targets pass). No self exemption in C++.
	if spellHasResurrectEffect(spell) && s.targetHasPreventResurrectionAura(ctx, targetGUID) {
		return false
	}
	return true
}

// guardianBonusSpellDamage mirrors Guardian::GetBonusDamage as maintained by
// Guardian::UpdateAttackPowerAndDamage (StatSystem.cpp:1425-1457) plus the
// Guardian::InitStatsForLevel default-arm entries UpdateAttackPowerAndDamage
// never overwrites (Pet.cpp:1013, 1062, 1078, 1086): the flat
// spell bonus a guardian pet folds into the advertised benefit in
// Unit::SpellDamageBonusDone (Unit.cpp:6681-6683) and
// Unit::SpellHealingBonusDone (Unit.cpp:7558-7561). The session is the
// guardian's owner player; C++ keeps only the finished int32, so the helper
// returns the truncated value exactly as SetBonusDamage stores it. The
// hunter-pet Wild Hunt talent mod (StatSystem.cpp:1406-1418) reads the pet's
// spellbook via petWildHuntTalent below.
// petWildHuntMod returns the hunter-pet Wild Hunt talent multiplier from
// Guardian::UpdateAttackPowerAndDamage (StatSystem.cpp:1406-1418): 1.0 plus
// CalculatePct(1.0, Effects[1].CalcValue()) when the pet's spellbook carries
// 62758 (rank 1, checked first per C++) or 62762 (rank 2) — shared by the
// SetBonusDamage spell arm and the bonusAP attack-power arm.
func (s *session) petWildHuntMod(motion *creatureMotion) float32 {
	mod := float32(1)
	if motion == nil {
		return mod
	}
	if talent := s.petWildHuntTalent(s.petNumberForGUID(motion.GUID)); talent != 0 &&
		s.server != nil && s.server.Data != nil {
		if tspell, found, terr := s.server.Data.Spell(talent); terr == nil && found && len(tspell.Effects) > 1 {
			mod += float32(tspell.Effects[1].CalcValue()) / 100
		}
	}
	return mod
}

// warlockDemonSpellPowerMax mirrors the owner-spell-power read shared by the
// warlock-demon arms of Guardian::UpdateAttackPowerAndDamage
// (StatSystem.cpp:1442-1449): max(owner fire, owner shadow damage-done bonus),
// floored at 0 — the SetBonusDamage arm takes 0.15 of it, the bonusAP arm
// 0.57 of it.
func (s *session) warlockDemonSpellPowerMax() int32 {
	if s == nil || s.player == nil {
		return 0
	}
	fire := s.player.SpellDamagePositive[2] - s.player.SpellDamageNegative[2]
	shadow := s.player.SpellDamagePositive[5] - s.player.SpellDamageNegative[5]
	maximum := fire
	if shadow > maximum {
		maximum = shadow
	}
	if maximum < 0 {
		maximum = 0
	}
	return maximum
}

// petWildHuntTalent returns the Wild Hunt talent spell the pet's spellbook
// carries — 62758 (rank 1, checked first per C++) or 62762 (rank 2) — or 0.
// StatSystem.cpp:1408-1412 reads ToPet()->m_spells; Go's pet_spell table is
// the spellbook twin (learnPetTalent inserts talent spells keyed by pet
// number, resetPetTalentsAtLogin removes them).
func (s *session) petWildHuntTalent(petNumber uint32) uint32 {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || petNumber == 0 {
		return 0
	}
	for _, id := range []uint32{62758, 62762} {
		var spell uint32
		if err := s.server.CharactersStore.DB.QueryRowContext(context.Background(), "SELECT spell FROM pet_spell WHERE guid = ? AND spell = ?", petNumber, id).Scan(&spell); err == nil && spell != 0 {
			return spell
		}
	}
	return 0
}

func (s *session) guardianBonusSpellDamage(motion *creatureMotion) int32 {
	if s == nil || s.player == nil || motion == nil {
		return 0
	}
	// Unit.cpp:6681/7558: GetBonusDamage rides only for
	// HasUnitTypeMask(UNIT_MASK_GUARDIAN) casters. IsGuardian is the
	// stamped mask bit; motionIsPet covers pet motions minted before
	// the stamp (Pet : Guardian in C++ regardless).
	if !motion.IsGuardian && !motionIsPet(motion) {
		return 0
	}
	switch {
	case motion.PetType == petTypeHunter:
		// IsHunterPet (StatSystem.cpp:1425): owner ranged AP * 0.1287 * mod,
		// mod from petWildHuntMod (the Wild Hunt talent,
		// StatSystem.cpp:1408-1415). The stamina (StatSystem.cpp:1237-1241)
		// arm has no Go model; the bonusAP (0.22) arm now rides
		// petGuardianAttackPower on the melee path.
		return int32(s.totalAttackPowerValue(true) * 0.1287 * s.petWildHuntMod(motion))
	case motion.Entry == 26125 || motion.Entry == 30230:
		// IsPetGhoul / IsRisenAlly (TemporarySummon.h:81-82,
		// StatSystem.cpp:1428-1430): owner base AP * 0.1287.
		return int32(s.totalAttackPowerValue(false) * 0.1287)
	case motion.Entry == 29264:
		// IsSpiritWolf (TemporarySummon.h:85, StatSystem.cpp:1432-1439):
		// owner base AP * 0.31, 0.61 when the owner carries the Glyph of
		// Feral Spirit (StatSystem.cpp:1434-1435 checks
		// GetAuraEffect(63271, 0)). Go applies glyph auras into the owner's
		// live aura set at login (player_auras.go), so s.hasAura is the
		// exact predicate.
		mult := float32(0.31)
		if s.hasAura(63271) {
			mult = 0.61
		}
		return int32(s.totalAttackPowerValue(false) * mult)
	case motion.Entry == 15438:
		// Fire elemental (Pet.cpp:1013, Guardian::InitStatsForLevel
		// default arm): owner SpellBaseDamageBonusDone(FIRE) * 0.5.
		// UpdateAttackPowerAndDamage's else-if chain
		// (StatSystem.cpp:1403-1457) has no arm for this entry, so
		// the InitStats value stands; Go has no stored
		// m_bonusSpellDamage, so the arm reads the owner live like
		// the recomputed arms above.
		return int32(float32(s.spellBaseDamageBonusDone(1<<2)) * 0.5)
	case motion.Entry == 31216:
		// Mirror Image (Pet.cpp:1062): owner
		// SpellBaseDamageBonusDone(FROST) * 0.33, InitStats-set
		// like the fire elemental above.
		return int32(float32(s.spellBaseDamageBonusDone(1<<4)) * 0.33)
	case motion.Entry == 27829:
		// Ebon Gargoyle (Pet.cpp:1078): owner melee
		// GetTotalAttackPowerValue(BASE_ATTACK) * 0.5.
		return int32(s.totalAttackPowerValue(false) * 0.5)
	case motion.Entry == 28017:
		// Bloodworms (Pet.cpp:1086): owner melee
		// GetTotalAttackPowerValue(BASE_ATTACK) * 0.006.
		return int32(s.totalAttackPowerValue(false) * 0.006)
	case motion.PetType == petTypeSummon && s.player.Class == 9:
		// IsPet warlock demon (StatSystem.cpp:1442-1449):
		// warlockDemonSpellPowerMax() * 0.15.
		return int32(float32(s.warlockDemonSpellPowerMax()) * 0.15)
	case motion.Entry == 510:
		// ENTRY_WATER_ELEMENTAL (StatSystem.cpp:1185, 1452-1457): owner
		// frost damage-done bonus * 0.4, floored at 0.
		frost := s.player.SpellDamagePositive[4] - s.player.SpellDamageNegative[4]
		if frost < 0 {
			frost = 0
		}
		return int32(float32(frost) * 0.4)
	}
	return 0
}

// petGuardianAttackPower mirrors Guardian::UpdateAttackPowerAndDamage's AP
// composition (StatSystem.cpp:1386-1477) for the pet's BASE_ATTACK path:
// BASE_VALUE = val + bonusAP with val = 2*GetStat(STAT_STRENGTH)-20
// (imp: GetStat(STAT_STRENGTH)-10, StatSystem.cpp:1397-1400), then the
// unit-mod fold (flatBASE * pctBASE + flatTOTAL) * pctTOTAL — BASE_PCT has no
// guardian feeder (1.0), flatTOTAL is the aura-99 fold, pctTOTAL the aura-166
// fold. owner is the pet's owner session; a nil owner (offline) keeps the val
// and aura arms — C++ computes val unconditionally and only the bonusAP arms
// need the owner. The water elemental (510) takes no bonusAP arm in C++
// (spell bonus only), so it lands in the val-only default.
// petOwnerAuraSnapshot carries the owner-aura reads feeding the pet stat
// composition, resolved before a motionMu span: totalAttackPowerValue and
// auraEffectAmount both take the owner's castMu via loadedAuras.
type petOwnerAuraSnapshot struct {
	meleeAP, rangedAP float32
	animalHandlerAmt  int32
	animalHandlerOK   bool
}

func (s *session) petOwnerAuraSnapshot() petOwnerAuraSnapshot {
	if s == nil {
		return petOwnerAuraSnapshot{}
	}
	amt, ok := s.auraEffectAmount(34453, 1)
	return petOwnerAuraSnapshot{meleeAP: s.totalAttackPowerValue(false), rangedAP: s.totalAttackPowerValue(true), animalHandlerAmt: amt, animalHandlerOK: ok}
}

func (s *Server) petGuardianAttackPower(owner *session, motion *creatureMotion) (total, base float64, flat int32, mult float64) {
	var snap petOwnerAuraSnapshot
	if owner != nil {
		snap = owner.petOwnerAuraSnapshot()
	}
	return s.petGuardianAttackPowerWithOwnerAura(owner, motion, snap)
}

// petGuardianAttackPowerWithOwnerAura is petGuardianAttackPower with the
// owner-aura reads supplied pre-resolved, so callers holding motionMu take
// no castMu inside the span; the remaining aura folds read creature auras
// under auraMu, the established motionMu->auraMu order.
func (s *Server) petGuardianAttackPowerWithOwnerAura(owner *session, motion *creatureMotion, snap petOwnerAuraSnapshot) (total, base float64, flat int32, mult float64) {
	if motion == nil {
		return 0, 0, 0, 0
	}
	// GetStat(STAT_STRENGTH) is the aura-fed stat plus the ghoul/risen
	// owner-strength bonus Guardian::UpdateStats adds before SetStat
	// (StatSystem.cpp:1204-1218; the commented-out arm at :1228 is the
	// non-ghoul 0.3 variant). SetStat truncates and clamps at 0
	// (Object.cpp:764-770).
	str := s.petGuardianStat(creatureAuraKeyForMotion(motion), motion, 0)
	if owner != nil && owner.player != nil && len(owner.player.Stats) > 0 {
		str += float64(owner.player.Stats[0]) * owner.petOwnerStrengthScale(motion.Entry)
	}
	if str < 0 {
		str = 0
	}
	str = float64(int32(str))
	val := 2*str - 20
	if motion.Entry == 416 { // ENTRY_IMP (StatSystem.cpp:1180)
		val = str - 10
	}
	var bonusAP float64
	if owner != nil {
		switch {
		case motion.PetType == petTypeHunter:
			// StatSystem.cpp:1405-1424: owner ranged AP * 0.22 * Wild Hunt
			// mod; Animal Handler (34453) EFFECT_1 pcts both bonusAP and
			// val (AddPct on each).
			bonusAP = float64(snap.rangedAP) * 0.22 * float64(owner.petWildHuntMod(motion))
			if snap.animalHandlerOK {
				bonusAP *= 1 + float64(snap.animalHandlerAmt)/100
				val *= 1 + float64(snap.animalHandlerAmt)/100
			}
		case motion.Entry == 26125 || motion.Entry == 30230:
			// IsPetGhoul / IsRisenAlly (StatSystem.cpp:1428-1430): owner
			// base AP * 0.22.
			bonusAP = float64(snap.meleeAP) * 0.22
		case motion.Entry == 29264:
			// IsSpiritWolf (StatSystem.cpp:1432-1439): owner base AP * 0.31,
			// 0.61 with the owner's Glyph of Feral Spirit (63271).
			m := 0.31
			if owner.hasAura(63271) {
				m = 0.61
			}
			bonusAP = float64(snap.meleeAP) * m
		case motion.PetType == petTypeSummon && owner.player != nil && owner.player.Class == 9:
			// IsPet warlock demon (StatSystem.cpp:1442-1449):
			// max(owner fire, owner shadow) * 0.57.
			bonusAP = float64(owner.warlockDemonSpellPowerMax()) * 0.57
		}
	}
	base = val + bonusAP
	key := creatureAuraKeyForMotion(motion)
	flat = s.creatureAuraAttackPowerFlat(key)
	pct := s.creatureAuraAttackPowerPct(key)
	mult = pct - 1
	// GetTotalAttackPowerValue (Unit.cpp:9517-9524) reads the int32
	// fields back: UNIT_FIELD_ATTACK_POWER is (int32)base_attPower
	// and _MODS (int32)attPowerMod (StatSystem.cpp:1471-1472), so
	// base truncates before the sum; only the pre-multiplier sum
	// floors at 0, the pct product itself is unfloored.
	if ap := int32(base) + flat; ap >= 0 {
		total = float64(ap) * pct
	}
	return total, base, flat, mult
}

// petPhysicalDamageRange mirrors Guardian::UpdateDamagePhysical
// (StatSystem.cpp:1479-1554), which rewrites UNIT_FIELD_MINDAMAGE/MAXDAMAGE
// on the pet: mindamage = ((flat(BASE of UNIT_MOD_DAMAGE_MAINHAND) +
// AP/14*att_speed + bonusDamage + weapon_mindamage) * base_pct + total_value)
// * total_pct, then the hunter-pet happiness arm and the 61682/61683
// MOD_ATTACKSPEED reduction. For guardians flat(BASE) and base_pct have no
// feeders (only TOTAL_VALUE via UpdateDamageDoneMods and TOTAL_PCT via
// UpdateDamagePctDoneMods write the mod), so the composition is
// ((AP/14*speed + bonusDamage + weaponRange) + flat13) * pct79. bonusDamage
// is the treant 0.09 x owner nature bonus (entry 1964) and the fire
// elemental 0.4 x owner fire bonus (entry 15438), positive-only, owner a
// player. The AP term reuses petGuardianAttackPower's total (the
// GetTotalAttackPowerValue twin), so strength/99/166 auras feed the fields
// through the UpdateAttackPowerAndDamage tail like C++. owner is the pet's
// owner session; it may be nil (offline owner), in which case the owner
// bonus arms read 0 — the weapon/AP/aura legs are owner-independent.
func (s *Server) petPhysicalDamageRange(owner *session, motion *creatureMotion) (mindmg, maxdmg float64) {
	var snap petOwnerAuraSnapshot
	if owner != nil {
		snap = owner.petOwnerAuraSnapshot()
	}
	return s.petPhysicalDamageRangeWithOwnerAura(owner, motion, snap)
}

// petPhysicalDamageRangeWithOwnerAura is petPhysicalDamageRange with the
// owner-aura reads supplied pre-resolved, for callers holding motionMu.
func (s *Server) petPhysicalDamageRangeWithOwnerAura(owner *session, motion *creatureMotion, snap petOwnerAuraSnapshot) (mindmg, maxdmg float64) {
	if motion == nil {
		return 0, 0
	}
	total, _, _, _ := s.petGuardianAttackPowerWithOwnerAura(owner, motion, snap)
	speed := float64(motion.AttackTime) / 1000
	if speed <= 0 {
		speed = 2
	}
	base := total/14*speed + petGuardianBonusDamage(owner, motion)
	key := creatureAuraKeyForMotion(motion)
	flat := float64(s.creatureAuraDamageDoneFlat(key))
	pct := s.creatureAuraDamageDonePct(key)
	mindmg = (base + float64(motion.MinDamage) + flat) * pct
	maxdmg = (base + float64(motion.MaxDamage) + flat) * pct
	if motion.PetType == petTypeHunter {
		happy := float64(petHappinessDamageMod(motion.Powers[4]))
		mindmg *= happy
		maxdmg *= happy
	}
	debuff := s.petWeaponDamageSpeedDebuffPct(key)
	mindmg *= debuff
	maxdmg *= debuff
	return mindmg, maxdmg
}

// petGuardianBonusDamage mirrors the bonusDamage arm of
// Guardian::UpdateDamagePhysical (StatSystem.cpp:1484-1497): force of nature
// treants (entry 1964) add 9% of the owner's nature damage-done bonus and
// greater fire elementals (entry 15438) add 40% of the owner's fire bonus,
// each only when the owner is a player and the bonus is positive. Go has no
// temp-summon motions (item-9 parked), so the arms only fire if such a
// motion ever exists — they are entry-gated exactly like C++.
func petGuardianBonusDamage(owner *session, motion *creatureMotion) float64 {
	if owner == nil || owner.player == nil || motion == nil {
		return 0
	}
	var bonus int32
	switch motion.Entry {
	case 1964: // ENTRY_TREANT
		bonus = owner.player.SpellDamagePositive[3] - owner.player.SpellDamageNegative[3]
		if bonus > 0 {
			return float64(bonus) * 0.09
		}
	case 15438: // ENTRY_FIRE_ELEMENTAL
		bonus = owner.player.SpellDamagePositive[2] - owner.player.SpellDamageNegative[2]
		if bonus > 0 {
			return float64(bonus) * 0.4
		}
	}
	return 0
}

// petWeaponDamageSpeedDebuffPct mirrors the @todo-marked legacy arm inside
// Guardian::UpdateDamagePhysical (StatSystem.cpp:1536-1550): MOD_ATTACKSPEED
// auras from spells 61682/61683 reduce the pet's weapon damage fields by
// AddPct(mindamage, -amount) each. Callers must not hold auraMu.
func (s *Server) petWeaponDamageSpeedDebuffPct(key creatureAuraKey) float64 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 1.0
	}
	factor := 1.0
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.SpellID != 61682 && aura.SpellID != 61683 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModAttackSpeed {
				continue
			}
			if index < len(aura.Amounts) {
				factor *= 1 - float64(aura.Amounts[index])/100
			}
		}
	}
	s.auraMu.Unlock()
	return factor
}

// petCoeffModOwner resolves the SPELLMOD_BONUS_MULTIPLIER owner for a
// pet-path caster: GetSpellModOwner (Object.cpp:2246-2266) is the owner
// player only for a true pet or totem — a guardian/temp-summon has no
// mod owner, so the owner's bonus multiplier must not fold into its
// coefficient. s is the owner's session on this path.
func (s *session) petCoeffModOwner(motion *creatureMotion) *session {
	if motion != nil && (motionIsPet(motion) || motion.IsTotem) {
		return s
	}
	return nil
}

// petSpellDoneCoefficient is the pet-path twin of
// Server.creatureSpellDoneCoefficient: same coefficient selection, with
// the bonus-multiplier spellmod gated on pet/totem mod ownership and the
// non-pet instant-cast 3500 default arm for guardians.
func (s *session) petSpellDoneCoefficient(motion *creatureMotion, spell wotlk.Spell, effIndex int, isDot, heal bool) float64 {
	if s == nil || s.server == nil {
		return 0
	}
	return s.server.creatureSpellDoneCoefficient(motion, spell, effIndex, isDot, heal, s.petCoeffModOwner(motion))
}

// petGuardianDoneDamageBonus mirrors the advertised-benefit fold of
// Unit::SpellDamageBonusDone (Unit.cpp:6679-6683, 6725-6731): the pet's own
// SPELL_AURA_MOD_DAMAGE_DONE (13) school-gated fold
// (SpellBaseDamageBonusDone, Unit.cpp:7134-7136) plus the guardian's
// GetBonusDamage(), then DoneTotal += int32(DoneAdvertisedBenefit * coeff *
// factorMod) runs per damage effect. The ATTR3_NO_DONE_BONUS gate
// (Unit.cpp:6604-6605) and the DmgClass-NONE early-out — which fires only
// when no spell_bonus_data row exists (Unit.cpp:6705-6709) — are honored.
// The victim's SPELL_AURA_MOD_DAMAGE_TAKEN (14) arm (Unit.cpp:6682) is per
// victim and folds at the petDamageFor call site. The owner's flat
// OVERRIDE_CLASS_SCRIPTS set and the pet's own MOD_FLAT_SPELL_DAMAGE_VERSUS
// (180) arm (Unit.cpp:6617-6647) ride DoneTotal flat via
// petDoneFlatClassScripts/petDoneFlatVersus at the call sites. The remaining
// DoneTotal/DoneTotalMod legs (Impurity, AP arms, pct mods) stay unbridged
// on the pet path.
func (s *session) petGuardianDoneDamageBonus(motion *creatureMotion, spell wotlk.Spell) int32 {
	return s.petGuardianDoneDamageBonusWithVictim14(motion, spell, 0)
}

// petGuardianDoneDamageBonusWithVictim14 is petGuardianDoneDamageBonus
// with the per-victim SPELL_AURA_MOD_DAMAGE_TAKEN (14) arm folded into
// DoneAdvertisedBenefit before the coefficient truncation, exactly like
// C++ (Unit.cpp:6681-6683, 6725-6727): one
// int32((base13 + victim14 + guardian) * coeff) per effect — splitting
// the victim-14 arm into its own truncating fold lost the fractional
// cross terms.
func (s *session) petGuardianDoneDamageBonusWithVictim14(motion *creatureMotion, spell wotlk.Spell, victim14 int32) int32 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return 0
	}
	if _, hasRow := s.spellBonusRow(spell.ID); !hasRow && spell.DefenseType == spellDamageClassNone {
		return 0
	}
	// Hybrid NORMAL strip (SpellMgr.cpp:2830-2835): the 13 fold reads
	// the stripped school mask, like every C++ GetSchoolMask consumer.
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	// Unit::SpellDamageBonusDone (Unit.cpp:6679-6683): the advertised benefit
	// starts at SpellBaseDamageBonusDone — for a non-player caster that is
	// the pet's own SPELL_AURA_MOD_DAMAGE_DONE (13) school-gated fold
	// (Unit.cpp:7134-7136, GetTotalAuraModifierByMiscMask excludes misc-0)
	// — then the victim's 14 arm and the guardian's GetBonusDamage()
	// ride on top, all before the single coefficient truncation.
	advertised := s.guardianBonusSpellDamage(motion) + victim14
	if s != nil && s.server != nil && motion != nil {
		for _, amt := range creatureAuraModifiersByMiscMask(s.server, creatureAuraKeyForMotion(motion), spellAuraModDamageDone, uint32(spell.SchoolMask)) {
			advertised += amt
		}
	}
	if advertised == 0 {
		return 0
	}
	var total int32
	for i, effect := range spell.Effects {
		switch effect.Effect {
		case spellEffectSchoolDamage, spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage, spellEffectWeaponDamage, spellEffectNormalizedWeaponDmg:
			// EffectSchoolDamage takes the done leg only when
			// damage > 0 (SpellEffects.cpp:782).
			if effect.CalcValueForLevel(spell, uint32(motion.Level)) <= 0 {
				continue
			}
			total += int32(float64(advertised) * s.petSpellDoneCoefficient(motion, spell, i, false, false))
		case spellEffectHealthLeech:
			// EffectHealthLeech returns only on damage < 0
			// (SpellEffects.cpp:1518), so a zero-value leech
			// effect still takes its advertised-coeff leg.
			if effect.CalcValueForLevel(spell, uint32(motion.Level)) < 0 {
				continue
			}
			total += int32(float64(advertised) * s.petSpellDoneCoefficient(motion, spell, i, false, false))
		}
	}
	return total
}

// petDoneFlatClassScripts mirrors the done-scripted-mod arm of
// Unit::SpellDamageBonusDone (Unit.cpp:6617-6637) for a guardian pet caster:
// the flat OVERRIDE_CLASS_SCRIPTS set (4418/4554/4555/5142/5147/5148/6008/8627)
// is taken from the OWNER (Unit.cpp:6617-6618; s is the owner's session),
// added flat to DoneTotal without a coefficient leg, ahead of the pct leg.
// The ATTR3_NO_DONE_BONUS gate sits above it (Unit.cpp:6604-6605).
func (s *session) petDoneFlatClassScripts(spell wotlk.Spell) int32 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return 0
	}
	// Unit.cpp:6617-6637: GetTotalAuraModifier with the
	// affected-on-spell + misc predicate — the Same Effect Stack Rule
	// gates the filtered subset (Unit.cpp:4831-4856), like every
	// total-modifier fold; the raw sum double-counted grouped auras.
	return gatedOverrideFlatDamage(s.server, s.overrideClassScriptAuras(spell))
}

// petDoneFlatClassScriptsForMotion is petDoneFlatClassScripts with the
// script source resolved owner-or-self from the caster motion
// (Unit.cpp:6617-6618): a player owner reads its session, a creature
// owner its creature store, and a wild/unresolvable owner the caster's
// own store. s is only the fallback owner session for a motion whose
// owner GUID was never stamped.
func (s *session) petDoneFlatClassScriptsForMotion(motion *creatureMotion, spell wotlk.Spell) int32 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return 0
	}
	if s == nil || s.server == nil || motion == nil {
		return s.petDoneFlatClassScripts(spell)
	}
	src := s.server.creatureOwnerOrSelfScriptSource(motion, spell, s)
	return gatedOverrideFlatDamage(s.server, src.override)
}

// petDoneFlatVersus mirrors the MOD_FLAT_SPELL_DAMAGE_VERSUS arm of
// Unit::SpellDamageBonusDone (Unit.cpp:6646-6647) for a guardian pet caster:
// the pet's own aura-180 flat by the victim's creature-type mask, added flat
// to DoneTotal (no coefficient leg), skipped under
// SPELL_ATTR6_LIMIT_PCT_DAMAGE_MODS. Per victim like the aura-14 arm; the
// ATTR3_NO_DONE_BONUS gate sits above it (Unit.cpp:6604-6605).
func (s *session) petDoneFlatVersus(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, targetGUID uint64) int32 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return 0
	}
	if spell.AttributesEx6&spellAttr6LimitPctDamageMods != 0 {
		return 0
	}
	if s == nil || s.server == nil || motion == nil {
		return 0
	}
	var flat int32
	// targetCreatureTypeMask's second return is isPlayer, not ok:
	// creature victims return (mask, false) and must still fire.
	if typMask, _ := s.targetCreatureTypeMask(ctx, targetGUID); typMask != 0 {
		for _, amt := range creatureAuraModifiersByMiscMask(s.server, creatureAuraKeyForMotion(motion), auraModFlatSpellDamageVersus, typMask) {
			flat += amt
		}
	}
	return flat
}

// petDamagePctDone mirrors Unit::SpellDamagePctDone (Unit.cpp:6738-7050) for a
// guardian pet caster: the pet's own SPELL_AURA_MOD_DAMAGE_PERCENT_DONE (79)
// school arm (Unit.cpp:6771-6779, non-player twin), the versus
// (Unit.cpp:6783) and versus-aurastate (Unit.cpp:6786-6791) arms on the pet's
// auras, then the scripted table (Unit.cpp:6797-7050) via
// creatureCasterDamagePctClassScripts: OVERRIDE from owner-or-self
// (Unit.cpp:6794-6795), family switch from the caster, Shadow Bite
// (Unit.cpp:7019-7022) inside DoneTotalMod before the mod-owner
// SPELLMOD tail (Unit.cpp:6731-6734). A totem motion recurses to its actual
// owner first (Unit.cpp:6752-6756), mirroring creatureSpellDamagePctDone.
// Spells with SPELL_ATTR3_NO_DONE_BONUS or
// SPELL_ATTR6_LIMIT_PCT_DAMAGE_MODS skip the leg (Unit.cpp:6744-6749). The rank
// spell-damage mod (Unit.cpp:6765-6766) applies to non-pet creatures only
// (guardians on this path included, true pets excluded);
// the family arms inside the shared table read the caster pet's auras
// (creatureCasterDamagePctClassScripts), with the Ice Lance glyph/level,
// Glacier Rot disease and Shadow Bite owner exceptions.
func (s *session) petDamagePctDone(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, targetGUID uint64, target combatTarget) float64 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 || spell.AttributesEx6&spellAttr6LimitPctDamageMods != 0 {
		return 1.0
	}
	if motion != nil && motion.IsTotem && s != nil && s.server != nil {
		// Totems recurse to the actual owner (Unit.cpp:6752-6756):
		// a player owner takes the player funnel, a creature owner
		// the creature funnel; an unstamped owner GUID falls back
		// to s, the owner session on this path
		// (creatureOwnerOrSelfScriptSource precedent). No
		// resolvable owner: fall through to the totem's own legs.
		ownerGUID, ownerSess, ownerMotion := s.server.creatureActualOwner(motion)
		if ownerGUID == 0 && s.player != nil {
			ownerSess = s
		}
		if ownerSess != nil {
			return ownerSess.spellDamagePctDone(ctx, spell, targetGUID, target)
		}
		if ownerMotion != nil {
			return s.server.creatureSpellDamagePctDone(ctx, ownerMotion, spell, targetGUID)
		}
	}
	// Hybrid NORMAL strip (SpellMgr.cpp:2830-2835) for the 79 school
	// fold and the class-script table's school reads.
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	mod := 1.0
	// Rank arm (Unit.cpp:6765-6766): a non-pet creature caster — a
	// guardian/temp-summon on this path — scales by GetSpellDamageMod;
	// true pets are excluded. creatureSpellDamageRankMod carries the
	// pet/totem/ATTR3/LIMIT gates.
	if s != nil && s.server != nil && motion != nil {
		mod *= s.server.creatureSpellDamageRankMod(motion, spell)
	}
	if s != nil && s.server != nil && motion != nil {
		key := creatureAuraKeyForMotion(motion)
		if key.GUID != 0 {
			schoolMask := uint32(spell.SchoolMask)
			for _, amt := range creatureAuraModifiersByMiscMask(s.server, key, auraModDamagePercentDone, schoolMask) {
				mod *= 1 + float64(amt)/100
			}
			// Second return is isPlayer, not ok (creature victims
			// return false); the mask alone gates the arm.
			if typMask, _ := s.targetCreatureTypeMask(ctx, targetGUID); typMask != 0 {
				for _, amt := range creatureAuraModifiersByMiscMask(s.server, key, auraModDamageDoneVersus, typMask) {
					mod *= 1 + float64(amt)/100
				}
			}
			// Unit.cpp:6786-6791 + 4858-4883: the HasAuraState(misc)
			// predicate (no spellProto/caster — no
			// ABILITY_IGNORE_AURASTATE bypass, no per-caster
			// filter) runs FIRST, and the Same Effect Stack Rule
			// gates only the predicate-matching subset.
			var versusState []classScriptAura
			for _, ae := range petAuraTypeMiscAmountsRaw(s.server, key, auraModDamageDoneVersusAurastate) {
				if s.targetHasAuraStateNoArg(ctx, targetGUID, uint32(ae.misc)) {
					versusState = append(versusState, ae)
				}
			}
			for _, ae := range s.sameEffectGatedMiscAmounts(auraModDamageDoneVersusAurastate, versusState) {
				mod *= 1 + float64(ae.amount)/100
			}
		}
	}
	if s == nil {
		return mod
	}
	// Override table from owner-or-self, family switch from the
	// caster (Unit.cpp:6794-7050) — spellDamagePctClassScripts read
	// both from the owner session.
	mod = s.server.creatureCasterDamagePctClassScripts(motion, spell, targetGUID, mod, s)
	return mod
}

// petAuraTypeMiscAmounts is the creature-key twin of auraTypeMiscAmounts
// with the Same Effect Stack Rule applied to the whole set — for the
// no-predicate GetTotalAuraMultiplier callers (136 healing pct,
// Unit.cpp:7656). Predicate callers (303 versus-aurastate,
// Unit.cpp:6786-6791) must filter petAuraTypeMiscAmountsRaw by their
// predicate first and gate only the matching subset
// (Unit.cpp:4858-4883); gating the whole set first can crown a grouped
// winner whose predicate fails and drop a matching runner-up.
func petAuraTypeMiscAmounts(server *Server, key creatureAuraKey, auraType uint32) []classScriptAura {
	raw := petAuraTypeMiscAmountsRaw(server, key, auraType)
	if server == nil {
		return raw
	}
	return (&session{server: server}).sameEffectGatedMiscAmounts(auraType, raw)
}

// petAuraTypeMiscAmountsRaw is the raw creature-key scan behind
// petAuraTypeMiscAmounts: live (misc, amount) pairs for every effect of
// the given aura type on the pet, ungated.
func petAuraTypeMiscAmountsRaw(server *Server, key creatureAuraKey, auraType uint32) []classScriptAura {
	var out []classScriptAura
	if server == nil || server.Data == nil || key.GUID == 0 {
		return nil
	}
	server.auraMu.Lock()
	auras := server.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	server.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if !spellEffectIsAuraEffect(eff) || eff.Aura != auraType {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == auraType && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && eff.BasePoints != -1 {
				amount = eff.BasePoints
			}
			out = append(out, classScriptAura{spellID: aura.SpellID, misc: eff.MiscValue, amount: amount})
		}
	}
	return out
}

// petHealingPctDone mirrors Unit::SpellHealingPctDone (Unit.cpp:7634-7711) for
// a guardian pet caster: the pet's own SPELL_AURA_MOD_HEALING_DONE_PERCENT
// (136) fold plus the owner-scoped OVERRIDE_CLASS_SCRIPTS table. Spells with
// SPELL_ATTR3_NO_DONE_BONUS, SPELL_ATTR6_LIMIT_PCT_HEALING_MODS, or of the
// potion family skip the leg (Unit.cpp:7642-7651). The totem redirect
// (Unit.cpp:7637-7639) has no pet twin — a guardian is never a totem. The
// leech/funnel zeroing (Unit.cpp:7607-7619) kills only the flat DoneTotal;
// the percent leg still applies (Unit.cpp:7612), so spellHealingDoneZeroed
// does not gate this fold. C++ reads the class scripts from the owner
// (Unit.cpp:7661), and s is the owner's session.
func (s *session) petHealingPctDone(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victimGUID uint64) float64 {
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 || spell.AttributesEx6&spellAttr6LimitPctHealingMods != 0 ||
		spell.SpellFamilyName == spellFamilyPotion {
		return 1.0
	}
	mod := 1.0
	// Unit.cpp:7656: GetTotalAuraMultiplier applies no misc mask — every live
	// effect of the aura type folds multiplicatively.
	if s != nil && s.server != nil && s.server.Data != nil && motion != nil {
		if key := creatureAuraKeyForMotion(motion); key.GUID != 0 {
			for _, ae := range petAuraTypeMiscAmounts(s.server, key, auraModHealingDonePercent) {
				mod *= 1 + float64(ae.amount)/100
			}
		}
	}
	if s == nil {
		return mod
	}
	addPct := func(amt int32) { mod *= 1 + float64(amt)/100 } // AddPct fold
	for _, ae := range s.overrideClassScriptAuras(spell) {
		switch ae.misc {
		case 21, 6935, 6918: // Test of Faith — victim below 50% health
			// HealthBelowPct(50) (Unit.h:872): health <
			// CountPctFromMaxHealth(50) = trunc(maxHealth/2) —
			// health*2 < maxHealth fires one point early on odd
			// max health.
			if target, ok := s.getCombatTarget(ctx, victimGUID); ok && target.MaxHealth > 0 &&
				target.Health < target.MaxHealth/2 {
				addPct(ae.amount)
			}
		case 7798: // Glyph of Regrowth — victim carries Rejuvenation/Regrowth
			if petHealTargetHasAura(s, ctx, victimGUID, spellAuraPeriodicHeal, spellFamilyDruid, 0x40, 0, 0) {
				addPct(ae.amount)
			}
		case 8477: // Nourish Heal Boost — step percent per own HoT stack on the victim
			step := ae.amount
			boost := int32(0)
			if s.server != nil && s.server.Data != nil && motion != nil {
				// Unit.cpp:7678-7694: the victim auras must be cast by the
				// healer — the pet's GUID, not the owner's.
				for _, aura := range s.victimAurasForLookup(ctx, victimGUID) {
					if aura == nil || aura.Stopped || aura.CasterGUID != motion.GUID {
						continue
					}
					aspell, found, err := s.server.Data.Spell(aura.SpellID)
					if err != nil || !found || aspell.SpellFamilyName != spellFamilyDruid {
						continue
					}
					if aspell.SpellFamilyFlags[1]&0x10 == 0 && aspell.SpellFamilyFlags[0]&0x50 == 0 {
						continue
					}
					st := int32(aura.StackCount)
					if st == 0 {
						st = 1
					}
					boost += step * st
				}
			}
			addPct(boost)
		case 7871: // Glyph of Lesser Healing Wave — victim carries Earth Shield
			if petHealTargetHasAura(s, ctx, victimGUID, spellAuraDummy, spellFamilyShaman, 0, 0x400, 0) {
				addPct(ae.amount)
			}
		}
	}
	return mod
}

// petHealTargetHasAura is the victim-side twin of session.hasAuraOfType for a
// pet heal target (player session or creature): the victim's live auras are
// scanned for an effect of the given aura type whose spell is of the given
// family with at least one of the non-zero flag words matching the spell's
// SpellFamilyFlags (flag96::HasFlag, Util.h:401-404).
func petHealTargetHasAura(s *session, ctx context.Context, victimGUID uint64, auraType, familyName, flag0, flag1, flag2 uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return false
	}
	for _, aura := range s.victimAurasForLookup(ctx, victimGUID) {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != familyName {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || !spellEffectIsAuraEffect(effect) || effect.Aura != auraType ||
				aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if flag0 != 0 && auraSpell.SpellFamilyFlags[0]&flag0 != 0 {
				return true
			}
			if flag1 != 0 && auraSpell.SpellFamilyFlags[1]&flag1 != 0 {
				return true
			}
			if flag2 != 0 && auraSpell.SpellFamilyFlags[2]&flag2 != 0 {
				return true
			}
		}
	}
	return false
}

// petApBonusDoneFlat mirrors the ap_bonus/ap_dot_bonus arm of
// Unit::SpellDamageBonusDone (Unit.cpp:6684-6706) and
// Unit::SpellHealingBonusDone (Unit.cpp:7568-7581) for a guardian pet
// caster: with a spell_bonus_data row, the ap_bonus/ap_dot_bonus
// coefficient scales APbonus — the victim's
// SPELL_AURA_MELEE_ATTACK_POWER_ATTACKER_BONUS (165) auras plus the pet's
// total attack power (petGuardianAttackPower, the GetTotalAttackPowerValue
// twin) — by the stack. The Impurity ApCoeffMod arm (Unit.cpp:7523-7548,
// 6649-6679) is nil for a guardian caster — C++ gates it on the caster
// being a player — so the coefficient modifier is 1.0. A ranged-weapon
// non-melee spell switches both legs to the ranged twins
// (Unit.cpp:6688/7567): the victim's
// SPELL_AURA_RANGED_ATTACK_POWER_ATTACKER_BONUS (127) auras plus the
// pet's ranged attack power (petRangedAttackPower).
func (s *session) petApBonusDoneFlat(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victimGUID uint64, victim combatTarget, isDot bool, stack uint32, forDamage bool) int32 {
	// ATTR3_NO_DONE_BONUS gates the damage arm only (Unit.cpp:6603-6605);
	// SpellHealingBonusDone has no ATTR3 early-out, so the heal arm
	// (forDamage=false) keeps its AP leg.
	if forDamage && spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return 0
	}
	if s == nil || s.server == nil || motion == nil {
		return 0
	}
	bonus, ok := s.spellBonusRow(spell.ID)
	if !ok {
		return 0
	}
	coeff := bonus.apDirect
	if isDot {
		coeff = bonus.apDot
	}
	if coeff <= 0 {
		return 0
	}
	if stack == 0 {
		stack = 1
	}
	// Unit.cpp:6688: attType is RANGED_ATTACK only for a ranged-weapon
	// spell whose DmgClass is not MELEE.
	ranged := isRangedWeaponSpell(spell) && spell.DefenseType != spellDamageClassMelee
	victimBonusAura := uint32(spellAuraMeleeAttackPowerAttackerBonus)
	if ranged {
		victimBonusAura = uint32(spellAuraRangedAttackPowerAttackerBonus)
	}
	ap := float64(s.swingVictimAuraSum(victimGUID, victim, victimBonusAura, 0, false))
	if ranged {
		ap += s.petRangedAttackPower(ctx, motion)
	} else if motion.IsGuardian || motionIsPet(motion) {
		// Guardian::UpdateAttackPowerAndDamage composition — only a
		// UNIT_MASK_GUARDIAN caster's BASE_VALUE is val+bonusAP.
		if total, _, _, _ := s.server.petGuardianAttackPower(s, motion); total != 0 {
			ap += total
		}
	} else {
		// Owned non-guardian (and wild) creature: GetTotalAttackPowerValue
		// is the caster creature's own total (class-level base + aura
		// folds), never the guardian strength formula.
		ap += s.server.creatureBaseAttackPower(ctx, motion)
	}
	return int32(coeff * float64(stack) * ap)
}

// petRangedAttackPower mirrors Unit::GetTotalAttackPowerValue
// (RANGED_ATTACK) (Unit.cpp:9509-9515) for a pet/guardian caster:
// Guardian::UpdateAttackPowerAndDamage returns early for ranged
// (StatSystem.cpp:1388-1389), so the ranged fields keep the creature
// load values — creature_classlevelstats.rangedattackpower as
// BASE_VALUE (Creature.cpp:1550) plus the aura-124 flat TOTAL_VALUE
// and aura-167 percent TOTAL_PCT handler folds
// (SpellAuraEffects.cpp:4075-4087, 4105-4119; the wand-user carve-out
// is player-class gated and never applies to a creature), floored at
// zero like the C++ field read.
func (s *session) petRangedAttackPower(ctx context.Context, motion *creatureMotion) float64 {
	if s == nil || s.server == nil {
		return 0
	}
	return s.server.creatureRangedAttackPower(ctx, motion)
}

// creatureRangedAttackPower is the Server-level twin of
// petRangedAttackPower, shared by the wild/owned creature AP arm
// (combat.go creatureSpellDamageDoneFlat): a non-guardian creature's
// ranged fields likewise keep the creature load values plus the
// aura-124/167 folds (Creature::LoadFromDB rangedattackpower
// BASE_VALUE, Creature.cpp:1550).
func (s *Server) creatureRangedAttackPower(ctx context.Context, motion *creatureMotion) float64 {
	if s == nil || motion == nil {
		return 0
	}
	var ap int64
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		var class uint8
		_ = s.WorldStore.DB.QueryRowContext(ctx, `SELECT unit_class FROM creature_template WHERE entry = ?`, motion.Entry).Scan(&class)
		_ = s.WorldStore.DB.QueryRowContext(ctx, `SELECT rangedattackpower FROM creature_classlevelstats WHERE level = ? AND class = ?`, motion.Level, class).Scan(&ap)
	}
	key := creatureAuraKeyForMotion(motion)
	if key.GUID != 0 && s.Data != nil {
		mult := 1.0
		for _, aura := range s.creatureAuraSnapshot(key) {
			if aura == nil || aura.Stopped || aura.EffectMask == 0 {
				continue
			}
			auraSpell, found, err := s.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for index, effect := range auraSpell.Effects {
				if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
					continue
				}
				switch effect.Aura {
				case spellAuraModRangedAttackPower:
					ap += int64(aura.Amounts[index])
				case spellAuraRangedAttackPowerPercent:
					mult *= 1 + float64(aura.Amounts[index])/100
				}
			}
		}
		if ap < 0 {
			return 0
		}
		return float64(ap) * mult
	}
	if ap < 0 {
		return 0
	}
	return float64(ap)
}

// petGuardianDoneHealingBonus mirrors the full advertised-benefit fold of
// Unit::SpellHealingBonusDone (Unit.cpp:7490-7605) for a guardian caster:
// DoneAdvertisedBenefit = SpellBaseHealingBonusDone (the pet's own
// SPELL_AURA_MOD_HEALING_DONE auras, Unit.cpp:7552/7764-7771) + the victim's
// SPELL_AURA_MOD_HEALING auras (Unit.cpp:7554) + the guardian's GetBonusDamage()
// (Unit.cpp:7558-7561), applied as int32(benefit * coeff * factorMod)
// (Unit.cpp:7599-7605). The potion-family gate (Unit.cpp:7494-7496) and the
// DmgClass-NONE early-out (Unit.cpp:7583-7587) are honored, and leech /
// health-funnel spells zero the whole DoneTotal after the fold
// (Unit.cpp:7607-7619, via spellHealingDoneZeroed). Impurity (Unit.cpp:7523-7548)
// is correctly nil for a guardian caster — C++ gates the arm on the caster
// being a player. The ap_bonus/ap_dot_bonus arms (Unit.cpp:7568-7581) ride
// petApBonusDoneFlat below — the pet's total attack power comes from
// petGuardianAttackPower (the GetTotalAttackPowerValue twin). The percent leg (SpellHealingPctDone) rides the call
// site via petHealingPctDone. The coefficient's level-penalty factor reads the
// pet's motion level (spellHealingDoneCoefficientCasterLevel), matching C++'s
// caster-level read in Unit::CalculateSpellpowerCoefficientLevelPenalty.
func (s *session) petGuardianDoneHealingBonus(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, effIndex int, victimGUID uint64, isDot bool, stack uint32) int32 {
	if s == nil || motion == nil {
		return 0
	}
	// Hybrid NORMAL strip (SpellMgr.cpp:2830-2835): the 135/115 misc-mask
	// folds read the stripped school mask, like every C++ GetSchoolMask
	// consumer — callers do not all pre-normalize.
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	if spellHealingDoneZeroed(spell) {
		return 0
	}
	if spell.SpellFamilyName == spellFamilyPotion {
		return 0
	}
	if _, hasRow := s.spellBonusRow(spell.ID); !hasRow && spell.DefenseType == spellDamageClassNone {
		return 0
	}
	if stack == 0 {
		stack = 1
	}
	// Unit.cpp:7505-7519: the flat OVERRIDE_CLASS_SCRIPTS arms (Increased
	// Rejuvenation Healing 4415, Increased Lesser Healing Wave 4953, LK Arena
	// Savage Totem of the Third Wind 3736) come from the owner — s is the
	// owner's session. They land in DoneTotal after the advertised x
	// coefficient fold, so they survive even when the advertised benefit is 0
	// (C++ adds them before the DoneAdvertisedBenefit check).
	flat := int32(0)
	for _, ae := range s.overrideClassScriptAuras(spell) {
		switch ae.misc {
		case 4415, 4953, 3736:
			flat += ae.amount
		}
	}
	schoolMask := uint32(spell.SchoolMask)
	advertised := s.guardianBonusSpellDamage(motion)
	advertised += s.petHealingDoneAuraModifier(motion, schoolMask)
	advertised += s.healVictimModHealing(ctx, victimGUID, schoolMask)
	// Unit.cpp:7568-7581: the ap_bonus/ap_dot_bonus arm rides DoneTotal
	// flat beside the advertised fold (no coefficient leg).
	var victim combatTarget
	if ct, ok := s.getCombatTarget(ctx, victimGUID); ok {
		victim = ct
	}
	apArm := s.petApBonusDoneFlat(ctx, motion, spell, victimGUID, victim, isDot, stack, false)
	if advertised == 0 && flat == 0 && apArm == 0 {
		return 0
	}
	return int32(float64(advertised)*s.petSpellDoneCoefficient(motion, spell, effIndex, isDot, true)*float64(stack)) + flat + apArm
}

// signedDoneCompose mirrors the composition tail of
// Unit::SpellDamageBonusDone / SpellHealingBonusDone (Unit.cpp:6729-6736,
// 7612-7632): the flat DoneTotal legs sum signed against the base amount,
// the pct leg multiplies (base + total), the mod-owner spellmod folds
// last, and the clamp to zero happens once — per-leg clamping discarded
// negative legs that later positive legs would have offset (and vice
// versa). applySpellmod=false is the DmgClass-NONE-no-row / potion
// early-out shape: pct only, never the spellmod tail.
func signedDoneCompose(spell wotlk.Spell, base uint32, flat int32, pct float64, modOwner *session, op uint8, applySpellmod bool) uint32 {
	tmp := float64(int32(base)+flat) * pct
	if applySpellmod {
		tmp = modOwner.applySpellModFloat(spell, op, tmp)
	}
	if tmp < 0 {
		return 0
	}
	return uint32(tmp)
}

// petPeriodicApplyDoneLegs mirrors the apply-time done leg in
// AuraEffect::CalculateAmount (SpellAuraEffects.cpp:505-518): for unit auras a
// PERIODIC_DAMAGE (3) / PERIODIC_LEECH (53) effect's amount is
// caster->SpellDamageBonusDone(victim, spell, amount, DOT, effIndex, donePct)
// and a PERIODIC_HEAL (8) effect's is caster->SpellHealingBonusDone(victim,
// spell, amount, DOT, effIndex, donePct), with donePct the per-target pct leg
// (Aura::SaveCasterInfo runs per aura instance, SpellAuras.cpp:521-525).
// PERIODIC_DAMAGE_PERCENT (89), OBS_MOD_HEALTH (20) and
// PERIODIC_TRIGGER_SPELL (23) carry no done leg (SpellAuraEffects.cpp:498-507).
// The pet cast path applied raw CalcValueForLevel amounts, so pet DoTs/HoTs
// carried no done leg at all (C++ runs done legs per tick only for
// DYNOBJ_AURA_TYPE, SpellAuraEffects.cpp:5145; unit auras bake at
// apply — re-running them per tick would double-count).
func (s *session) petPeriodicApplyDoneLegs(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, effIndex int, targetGUID uint64, target combatTarget, amount uint32) uint32 {
	if s == nil || motion == nil || effIndex < 0 || effIndex >= len(spell.Effects) {
		return amount
	}
	// Hybrid NORMAL strip (SpellMgr.cpp:2830-2835) for every school
	// read below (13/14 folds, pct legs, healing fold).
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	_, hasBonusRow := s.spellBonusRow(spell.ID)
	dmgClassNone := spell.DefenseType == spellDamageClassNone
	// The DmgClassNONE-no-row early-out (Unit.cpp:6707-6710, 7583-7587)
	// applies only the pct leg — no flat DoneTotal, never the
	// SPELLMOD_DOT tail. Composition is signed with one clamp
	// (signedDoneCompose).
	applyFlatAndSpellmod := hasBonusRow || !dmgClassNone
	modOwner := s.server.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	switch spell.Effects[effIndex].Aura {
	case spellAuraPeriodicDamage, spellAuraPeriodicLeech:
		// Unit::SpellDamageBonusDone (Unit.cpp:6602-6734).
		if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
			return amount
		}
		// Unit.cpp:6600: !victim returns pdamage untouched. The
		// heal arm below has no such gate (SpellHealingBonusDone,
		// Unit.cpp:7487, dereferences the victim), so only the
		// damage/leech arm early-returns.
		if target.GUID != targetGUID && (s.server == nil || !s.server.creatureVictimResolvable(motion, targetGUID)) {
			return amount
		}
		var flat int32
		if applyFlatAndSpellmod {
			// DoneAdvertisedBenefit: the pet's own SPELL_AURA_MOD_DAMAGE_DONE
			// (13) school fold (Unit.cpp:7134-7136, misc-0 excluded) plus the
			// guardian's GetBonusDamage (Unit.cpp:6681-6683), with the
			// per-victim SPELL_AURA_MOD_DAMAGE_TAKEN (14) arm (Unit.cpp:6682).
			advertised := s.guardianBonusSpellDamage(motion)
			if s.server != nil {
				for _, amt := range creatureAuraModifiersByMiscMask(s.server, creatureAuraKeyForMotion(motion), spellAuraModDamageDone, uint32(spell.SchoolMask)) {
					advertised += amt
				}
			}
			advertised += s.victimDamageTakenFlat(spell, targetGUID, target)
			if advertised != 0 {
				flat += int32(float64(advertised) * s.petSpellDoneCoefficient(motion, spell, effIndex, true, false))
			}
			// Unit::SpellDamageBonusDone (Unit.cpp:6617-6647): the flat
			// scripted arms ride DoneTotal flat (no coefficient leg) — the
			// owner's OVERRIDE_CLASS_SCRIPTS set plus the pet's own
			// MOD_FLAT_SPELL_DAMAGE_VERSUS by victim type.
			flat += s.petDoneFlatClassScriptsForMotion(motion, spell)
			flat += s.petDoneFlatVersus(ctx, motion, spell, targetGUID)
			// Unit::SpellDamageBonusDone (Unit.cpp:6684-6706): the
			// ap_dot_bonus arm rides DoneTotal flat beside the advertised
			// fold (no coefficient leg); the bake-at-apply aura carries
			// stack 1 like the advertised fold above.
			flat += s.petApBonusDoneFlat(ctx, motion, spell, targetGUID, target, true, 1, true)
		}
		return signedDoneCompose(spell, amount, flat, s.petDamagePctDone(ctx, motion, spell, targetGUID, target), modOwner, spellModDot, applyFlatAndSpellmod)
	case spellAuraPeriodicHeal:
		// Unit::SpellHealingBonusDone (Unit.cpp:7487-7632): potion spells
		// take no bonus at all (Unit.cpp:7494-7496); there is no
		// ATTR3_NO_DONE_BONUS gate on the heal path.
		if spell.SpellFamilyName == spellFamilyPotion {
			return amount
		}
		var flat int32
		if applyFlatAndSpellmod {
			// The flat fold (petGuardianDoneHealingBonus, dot coefficient,
			// stack 1) is zeroed for leech/funnel spells
			// (Unit.cpp:7605-7610) — the pct leg and the SPELLMOD_DOT tail
			// still apply (Unit.cpp:7612, 7624-7626).
			flat = s.petGuardianDoneHealingBonus(ctx, motion, spell, effIndex, targetGUID, true, 1)
		}
		amount = signedDoneCompose(spell, amount, flat, s.petHealingPctDone(ctx, motion, spell, targetGUID), modOwner, spellModDot, applyFlatAndSpellmod)
		return amount
	default:
		return amount
	}
}

// petHealingDoneAuraModifier mirrors the pet-caster leg of
// Unit::SpellBaseHealingBonusDone (Unit.cpp:7764-7771): the guardian's own
// SPELL_AURA_MOD_HEALING_DONE (135) auras fold into the advertised benefit
// with the C++-exact misc gate — an unset misc applies to every school,
// otherwise the misc mask must intersect the spell's school mask. The
// player-only spellpower/of-stat/of-AP legs never apply to a guardian.
func (s *session) petHealingDoneAuraModifier(motion *creatureMotion, schoolMask uint32) int32 {
	var total int32
	if s == nil || s.server == nil || s.server.Data == nil || motion == nil {
		return total
	}
	key := creatureAuraKeyForMotion(motion)
	if key.GUID == 0 {
		return total
	}
	s.server.auraMu.Lock()
	auras := s.server.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.server.auraMu.Unlock()
	// Same Effect Stack Rule (Unit.cpp:4831-4883) via the gated creature
	// fold, like creatureHealingDoneFlat's 135 arm — the raw sum
	// double-counted grouped auras.
	var cands []auraModifierCandidate
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range auraSpell.Effects {
			if index >= len(aura.Amounts) || !spellEffectIsAuraEffect(effect) ||
				effect.Aura != auraModHealingDone || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			misc := uint32(effect.MiscValue)
			if misc != 0 && misc&schoolMask == 0 {
				continue
			}
			amt := aura.Amounts[index]
			// Stored-amount fallback: a misc-0 effect already passed
			// the gate above (unset misc applies to every school), so
			// no misc&schoolMask conjunct here — it under-read misc-0
			// 135 auras vs the player twin.
			if amt == 0 && aura.AuraType == auraModHealingDone && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amt = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amt == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amt = effect.BasePoints
			}
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: amt})
		}
	}
	for _, amt := range gatedCreatureAuraModifierAmounts(s.server, auraModHealingDone, cands) {
		total += amt
	}
	return total
}

// healVictimModHealing mirrors the victim leg of Unit::SpellHealingBonusDone
// (Unit.cpp:7554): the victim's SPELL_AURA_MOD_HEALING (115, Amplify/Dampen
// Magic) auras raise the caster's advertised benefit per school. C++ gates on
// (misc & schoolMask) != 0 (Unit.cpp:4937-4945), so misc-0 auras never fire —
// the shared misc-mask helpers already carry that gate.
func (s *session) healVictimModHealing(ctx context.Context, victimGUID uint64, schoolMask uint32) int32 {
	if s == nil || victimGUID == 0 || schoolMask == 0 {
		return 0
	}
	if victimGUID == s.playerGUID {
		var total int32
		for _, amt := range s.auraTypeModifiersByMiscMask(auraModHealing, schoolMask) {
			total += amt
		}
		return total
	}
	if s.server == nil {
		return 0
	}
	if ps := s.server.findSessionByGUID(victimGUID); ps != nil && ps.player != nil {
		var total int32
		for _, amt := range ps.auraTypeModifiersByMiscMask(auraModHealing, schoolMask) {
			total += amt
		}
		return total
	}
	if target, ok := s.getCombatTarget(ctx, victimGUID); ok {
		var total int32
		for _, amt := range creatureAuraModifiersByMiscMask(s.server, creatureAuraKeyForTarget(target), auraModHealing, schoolMask) {
			total += amt
		}
		return total
	}
	return 0
}

// petTriggerSpellSpecialCase mirrors the 64-only LAUNCH_TARGET
// special-cases switch of Spell::EffectTriggerSpell (SpellEffects.cpp:838-966)
// for a pet caster, following the twin's creatureTriggerSpellLaunchTarget
// arms. It returns true when the trigger is fully handled for this target
// (Sayge skip, Brittle/Mercurial stack, Demonic Empowerment strip, or a
// Replenish leg), so the caller skips the plain triggered cast for that
// target; it returns false when the plain leg must still run (a
// non-special trigger, a Replenish trigger from another parent, and Mirror
// Image, whose glyph leg falls through to the normal cast). The switch
// runs only for effect 64, never for 142. No pet spellbook carries any of
// these parents (Sayge fortune spells are Darkmoon NPC spells, Mirror
// Image and Demonic Empowerment are player spells, Brittle/Mercurial are
// item spells, Replenish parents are creature/quest spells), so every leg
// here is currently inert on the pet path — the mirror exists so the pet
// path stays C++-exact if a pet spellbook ever gains one. Pet-cast legs
// recurse natively via executePetSpellWithOptions (a twin call would switch
// the triggered spell's execution path); target-cast legs (Demonic
// Empowerment invisibility, Replenish self-cast) ride the twin/session
// helpers, the same routing the force-cast leg uses for pet targets.
func (s *session) petTriggerSpellSpecialCase(ctx context.Context, motion *creatureMotion, spellID uint32, effect wotlk.SpellEffect, targetGUID uint64) bool {
	if s == nil || s.server == nil || motion == nil || targetGUID == 0 {
		return false
	}
	switch effect.TriggerSpell {
	case triggerSaygesDarkFortune:
		return true
	case triggerMirrorImageSpell:
		if s.server.creatureHasAura(motion, spellGlyphOfMirrorImage) {
			if copies, found, err := s.server.Data.Spell(spellMirrorImageCopies); err == nil && found {
				s.executePetSpellWithOptions(ctx, motion, copies, 0, protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnitWireMask, UnitGUID: motion.GUID}, true)
			}
		}
		return false
	case triggerBrittleArmorSpell, triggerMercurialShieldSpell:
		auraSpellID := uint32(spellBrittleArmorAura)
		if effect.TriggerSpell == triggerMercurialShieldSpell {
			auraSpellID = spellMercurialShieldAura
		}
		auraSpell, found, err := s.server.Data.Spell(auraSpellID)
		if err != nil || !found {
			return true
		}
		for i := uint32(0); i < auraSpell.StackAmount; i++ {
			s.executePetSpellWithOptions(ctx, motion, auraSpell, 0, protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnitWireMask, UnitGUID: targetGUID}, true)
		}
		return true
	case triggerReplenishLifeSpell:
		if spellID != spellReplenishLife {
			return false
		}
		if targetGUID == motion.GUID {
			return true
		}
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			if ts.player.MaxHealth == 0 {
				return true
			}
			bp0 := int32(0.01 * float64(ts.player.MaxHealth) * float64(effect.BasePoints))
			ts.castSpellDirectWithOverrides(ctx, triggerReplenishLifeSpell, targetGUID, false, map[int]int32{0: bp0}, 0, nil, 0)
		} else if tm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); tm != nil && tm.MaxHealth != 0 {
			bp0 := int32(0.01 * float64(tm.MaxHealth) * float64(effect.BasePoints))
			s.server.castCreatureSpellInternalWithBasePoints(ctx, tm, triggerReplenishLifeSpell, tm.GUID, true, map[int]int32{0: bp0}, nil, false, 0, 0)
		}
		return true
	case triggerReplenishManaSpell:
		if spellID != spellReplenishMana {
			return false
		}
		if targetGUID == motion.GUID {
			return true
		}
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			ts.castSpellDirectWithOverrides(ctx, triggerReplenishManaSpell, targetGUID, false, map[int]int32{0: effect.BasePoints}, 0, nil, 0)
		} else if tm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); tm != nil {
			s.server.castCreatureSpellInternalWithBasePoints(ctx, tm, triggerReplenishManaSpell, tm.GUID, true, map[int]int32{0: effect.BasePoints}, nil, false, 0, 0)
		}
		return true
	case triggerDemonicEmpowerSuccub:
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			ts.removeTargetMovementImpairingAuras(ctx, targetGUID, true)
			ts.removeTargetAurasByType(ctx, targetGUID, spellAuraModStalked)
			ts.removeTargetAurasByType(ctx, targetGUID, spellAuraModStun)
			ts.castSpellDirect(ctx, spellLesserInvisibility, targetGUID)
		} else if tm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); tm != nil {
			s.server.removeCreatureMovementImpairingAuras(tm, true)
			// Demonic Empowerment (SpellEffects.cpp:905-911) strips
			// MOD_STALKED + MOD_STUN from any unitTarget, not just
			// players — the creature leg was missing both. Kept
			// explicit here (and at boss_ai.go:8216-8217): C++
			// issues them as separate RemoveAurasByType calls, not
			// as part of RemoveMovementImpairingAuras (Unit.cpp:4193).
			key := creatureAuraKeyForMotion(tm)
			s.server.removeCreatureAurasByType(key, spellAuraModStalked)
			s.server.removeCreatureAurasByType(key, spellAuraModStun)
			s.server.castCreatureSpellInternal(ctx, tm, spellLesserInvisibility, tm.GUID, true)
		}
		return true
	}
	return false
}

// petDestTrajOptions builds the creature-destination trajectory input for
// a pet cast from its client target: speed/elevation plus the client
// source and destination when the packet carried them. Triggered casts
// have already had those fields stripped at the top of
// executePetSpellWithOptions, so they resolve with zero input.
func petDestTrajOptions(motion *creatureMotion, target protocol.SpellTargetData) creatureDestTraj {
	opts := creatureDestTraj{Speed: target.TrajSpeed, Elevation: target.TrajElevation}
	if target.Flags&protocol.SpellTargetFlagSourceLocation != 0 {
		opts.HasSrc = true
		opts.SrcX, opts.SrcY, opts.SrcZ = target.Source.X, target.Source.Y, target.Source.Z
	}
	if target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		opts.HasSeed = true
		opts.SeedX, opts.SeedY, opts.SeedZ = target.Destination.X, target.Destination.Y, target.Destination.Z
	}
	return opts
}

// petEnemyConeKeeps reports whether guid takes one effect's enemy leg on
// the pet path: a cone-leg effect on a mixed area+cone spell hits only
// cone-selected units (boss-ai/inline bossConeEffectTargets precedent);
// every other effect keeps the flat area list.
func petEnemyConeKeeps(guid uint64, eff wotlk.SpellEffect, part bossConePartition, coneSet map[uint64]struct{}) bool {
	if !part.enemyActive || !effectHasEnemyConeLeg(eff) {
		return true
	}
	_, ok := coneSet[guid]
	return ok
}

// petSpellTargetTimeDelayMs mirrors Spell::AddUnitTarget's TimeDelay arm
// (Spell.cpp:2157-2184) for a pet caster: floor(dist / Speed * 1000) from
// the pet's own position, 5yd minimum, 0 for a self-cast (m_caster ==
// target skips the distance leg). spellTargetTimeDelayMs measures from the
// owner's position; a pet stands elsewhere, so the pet path needs its own
// origin.
func (s *session) petSpellTargetTimeDelayMs(ctx context.Context, spell wotlk.Spell, motion *creatureMotion, targetGUID uint64) int {
	if targetGUID == motion.GUID {
		return 0
	}
	dist := float32(20.0)
	if target, ok := s.getCombatTarget(ctx, targetGUID); ok {
		dx := target.X - motion.X
		dy := target.Y - motion.Y
		dz := target.Z - motion.Z
		computedDist := float32(pointDistance(math.Sqrt(float64(dx*dx+dy*dy+dz*dz)), float64(motion.CombatReach))) // Spell.cpp:2160 caster-reach leg
		if computedDist > 5.0 {
			dist = computedDist
		} else {
			dist = 5.0
		}
	}
	return int(math.Floor(float64(dist) / float64(spell.Speed) * 1000.0))
}

// petDelayedWavePlan groups a pet cast's targets into arrival waves
// (Spell::handle_delayed, Spell.cpp:3629-3697): sorted unique per-target
// TimeDelays, with the per-GUID delay map. A reflected entry takes the
// half return trip (Spell.cpp:2184); the pet list holds reflector GUIDs,
// so reflectedSet keys the reflected entries directly. Nil when the spell
// has a destination (single_missile, Spell.cpp:3656) or no targets carry
// a delay.
func (s *session) petDelayedWavePlan(ctx context.Context, spell wotlk.Spell, motion *creatureMotion, target protocol.SpellTargetData, hitTargets []uint64, filtered map[int][]uint64, reflectedSet map[uint64]bool) ([]int, map[uint64]int) {
	if target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		return nil, nil
	}
	delay := make(map[uint64]int)
	add := func(list []uint64) {
		for _, guid := range list {
			if guid == 0 {
				continue
			}
			if _, ok := delay[guid]; ok {
				continue
			}
			d := s.petSpellTargetTimeDelayMs(ctx, spell, motion, guid)
			if reflectedSet[guid] {
				d += d >> 1
			}
			delay[guid] = d
		}
	}
	add(hitTargets)
	for _, list := range filtered {
		add(list)
	}
	if len(delay) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(delay))
	times := make([]int, 0, len(delay))
	for _, d := range delay {
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			times = append(times, d)
		}
	}
	sort.Ints(times)
	return times, delay
}

// petDelayMomentMs mirrors Spell::m_delayMoment for a pet caster
// (Spell::SelectSpellTargets, Spell.cpp:838-839;
// CalculateDelayMomentForDst, Spell.cpp:839-855): the dst delay
// overrides the per-target minimum when the spell has a destination —
// it is not minimized against it. The traj branch divides the 2D
// pet->dst distance by the horizontal speed (m_speed * cos(elevation));
// the non-traj branch uses the spell's DBC speed over the 3D pet->dst
// distance. The traj source is the pet's live position (m_src defaults
// to the caster; the pet path carries no ReadSrc refinement — the
// player twin's, spells.go spellDelayMomentMs). Per-target delays only
// apply when the spell has DBC speed (Spell.cpp:2156), and the pet
// itself is skipped (m_caster != target).
func (s *session) petDelayMomentMs(ctx context.Context, spell wotlk.Spell, motion *creatureMotion, target protocol.SpellTargetData, hitTargets []uint64) uint64 {
	var delayMoment uint64
	if target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		if target.TrajSpeed != 0 {
			speedXY := float64(target.TrajSpeed) * math.Cos(float64(target.TrajElevation))
			if speedXY > 0 {
				dx := float64(target.Destination.X - motion.X)
				dy := float64(target.Destination.Y - motion.Y)
				dist2d := math.Sqrt(dx*dx + dy*dy)
				delayMoment = uint64(math.Floor(dist2d / speedXY * 1000.0))
			}
		} else if spell.Speed > 0 {
			dx := float64(target.Destination.X - motion.X)
			dy := float64(target.Destination.Y - motion.Y)
			dz := float64(target.Destination.Z - motion.Z)
			dist := math.Sqrt(dx*dx + dy*dy + dz*dz)
			delayMoment = uint64(math.Floor(dist / float64(spell.Speed) * 1000.0))
		}
	}
	// Spell::SelectSpellTargets (Spell.cpp:838-839): a nonzero dst delay
	// replaces m_delayMoment outright — with single_missile (HasDst,
	// Spell.cpp:3656) every target lands on the first delayed tick, so the
	// per-target minimum never applies to a dst spell.
	if delayMoment != 0 {
		return delayMoment
	}
	if spell.Speed > 0 {
		for _, ht := range hitTargets {
			if ht == motion.GUID {
				continue
			}
			tdm := s.petSpellTargetTimeDelayMs(ctx, spell, motion, ht)
			if tdm < 0 {
				continue
			}
			if delayMoment == 0 || uint64(tdm) < delayMoment {
				delayMoment = uint64(tdm)
			}
		}
	}
	return delayMoment
}

// scheduleDeferredPetCast arms the fire timer for a deferred pet cast-time
// cast (Spell::prepare, Spell.cpp:3174-3206: START at t0, _cast at
// t0+casttime), the pet twin of scheduleDeferredTwinCast: the callback
// re-looks-up the motion and drops the cast when the motion is gone or
// dead, or the token moved (a newer cast, an interrupt, an evade, or a
// combat stop), then re-enters the pet execute path with deferredFire so
// the fire-time gates re-run (C++ _cast re-runs CheckCast) without
// deferring again. The owner session is re-derived at fire time — the
// commanding session may have logged out — and a missing owner drops
// the cast.
func (s *session) scheduleDeferredPetCast(motion *creatureMotion, spell wotlk.Spell, castCount uint8, target protocol.SpellTargetData, castMs uint32, token uint64) {
	if s == nil || s.server == nil || motion == nil || castMs == 0 {
		return
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	time.AfterFunc(time.Duration(castMs)*time.Millisecond, func() {
		motion2 := s.server.findCreatureMotion(mapID, instanceID, guid)
		if motion2 == nil || motion2.Health == 0 || motion2.PendingCastToken != token {
			return
		}
		motion2.PendingCastSpellID = 0
		motion2.CastingUntil = time.Time{}
		owner := s.server.spellModOwnerSession(mapID, instanceID, guid)
		if owner == nil {
			return
		}
		owner.executePetSpellWithOptionsDeferred(context.Background(), motion2, spell, castCount, target, false, true)
	})
}

func (s *session) executePetSpellWithOptions(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, castCount uint8, target protocol.SpellTargetData, triggered bool) bool {
	return s.executePetSpellWithOptionsDeferred(ctx, motion, spell, castCount, target, triggered, false)
}

func (s *session) executePetSpellWithOptionsDeferred(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, castCount uint8, target protocol.SpellTargetData, triggered bool, deferredFire bool) bool {
	if s == nil || s.server == nil || motion == nil {
		return false
	}
	// WorldObject::GetSpellModOwner (Object.cpp:2246-2261): only
	// pet/totem casters resolve to an owner player — a possessed wild
	// creature has no mod owner, so every spellmod fold below runs
	// against this session (nil-safe: a nil owner returns the base
	// value) instead of the charmer's mods. True pets resolve to
	// their owner session, unchanged.
	petModOwner := s.server.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	// Spell::_cast head (Spell.cpp:3323) sets the taking spell for the cast,
	// so every modOwner->ApplySpellMod leg of this cast (range, duration,
	// cost, GCD, jump targets) registers its owner aura on the cast's
	// m_appliedMods — the registry the mod-owner proc arm reads at proc
	// time (Unit.cpp:10395-10408). The window is the cast's own: nested
	// triggered pet casts push their own context, and the registry is
	// threaded explicitly to the proc sites (never read as "current", so
	// an unrelated live window on the owner session — e.g. a channel —
	// cannot leak into a standalone damage call). A nil owner (possessed
	// wild caster) takes no window, matching C++'s null modOwner.
	var petTaking *spellModTakingContext
	if petModOwner != nil {
		petModOwner.beginSpellModTaking()
		petTaking = petModOwner.spellModTakingCurrent()
		defer petModOwner.endSpellModTaking()
	}
	// Triggered pet spells are built from the explicit unit target only:
	// C++ EffectTriggerSpell casts the triggered spell without the parent
	// packet's trajectory or destination, so the parent target copy that
	// trigger recursion passes in must not seed the dest-family arms or
	// the traj arm. Client-originated casts keep their fields (the
	// aura-triggered client cast in pets.go arrives here with triggered
	// set, so it keeps today's seed-only behavior for traj).
	if triggered {
		target.TrajSpeed = 0
		target.TrajElevation = 0
		target.Flags &^= protocol.SpellTargetFlagDestLocation | protocol.SpellTargetFlagSourceLocation
		target.Destination = protocol.SpellTargetLocation{}
		target.Source = protocol.SpellTargetLocation{}
		// The stripped src/dest drop their transport associations with
		// the positions: a stale offset would re-derive a zeroed Source
		// at the arrival twin (SpellCastTargets::Update, Spell.cpp:480-491).
		target.DestTransportGUID = 0
		target.DestTransportOffset = [3]float32{}
		target.SrcTransportGUID = 0
		target.SrcTransportOffset = [3]float32{}
	}
	targetGUID := target.UnitGUID
	explicitUnitTarget := targetGUID != 0
	if targetGUID == 0 {
		targetGUID = motion.GUID
	}
	// Spell::CheckCast gates (Spell.cpp:5177-5496) for a pet caster: the
	// pet is a creatureMotion, so the creature-caster twins apply unchanged
	// (boss_ai.go). C++ relative order: the shapeshift leg (5247), the
	// SPELL_AURA_BLOCK_SPELL_FAMILY leg (5277-5278) and the caster-state
	// block (5298-5314) precede the conditions block (5337-5348), which
	// precedes the explicit-target CheckTarget block (5353-5377), the
	// behind/facing arms (5379-5384), the unit-target
	// line-of-sight arm (5391-5401), the dest line-of-sight arm (5403-5409),
	// the spell-focus arm (5477-5481), and CheckRange (5496) last. All of
	// them precede the power drain (TakePower, Spell.cpp:3449 runs after
	// CheckCast), so a failing gate fizzles the cast before
	// takePetSpellPower. The !triggered gate mirrors the creature path
	// (TRIGGERED_IGNORE_SHAPESHIFT / TRIGGERED_IGNORE_CASTER_AURASTATE);
	// conditions, behind/facing, LOS, focus and range run for triggered
	// casts too, like C++ (no triggered exemption).
	// Spell::CheckCast head arms (Spell.cpp:5177-5232), the twin of the
	// creature path (boss_ai.go), ahead of the shapeshift leg in C++
	// order: the death arm (5177, non-triggered only with the twin's
	// passive/castable-while-dead exemptions — Go's triggered flag cannot
	// split aura-triggered casts, so triggered casts keep the permissive
	// reading), the spell-history/cooldown arm (5207-5221, category
	// ignored for triggered casts via the twin's ignore flag), the
	// cheat-spell arm (5225, no triggered exemption) and the GCD arm
	// (5231, non-triggered only — Go's triggered models
	// TRIGGERED_IGNORE_GCD). The client gauntlets (pets.go) and the
	// autocast pre-filter already run the death/cooldown/GCD arms on
	// their paths, but the autocast pick and the triggered-spell
	// recursion below reach here with no gauntlet, and no gauntlet runs
	// the cheat arm at all — so these are the shared backstop, and a
	// failing gate fizzles before takePetSpellPower like the rest.
	// Spell::CheckPetCast (Spell.cpp:6213-6225) arms ahead of the
	// CheckCast(true) tail: C++ runs CheckPetCast in the client
	// handlers and CanAutoCast, never inside prepare, so the
	// backstop carries its arms for the non-gauntlet entries
	// (autocast picks, login replay) and as a second net for client
	// casts. Both arms are non-triggered only: TRIGGERED_IGNORE_CAST_IN_PROGRESS
	// (0x20) rides TRIGGERED_FULL_MASK, which Go's triggered models,
	// and triggered casts bypass CheckPetCast entirely (CastSpell ->
	// prepare -> CheckCast). The CASTING-state arm's cast-time half reads
	// the CastingUntil stamp the deferral below sets (L8: Firebolt 3110
	// is a 2s cast, Seduction 6358 1.5s — pet casts no longer resolve
	// instantly); a live channeled spell holds UNIT_STATE_CASTING
	// (Unit.cpp:3107), read here via creatureChannelLive; interrupt
	// clears the stamp, expiry is by timestamp. The dead-owner arm
	// reads the owner session (every non-triggered backstop entry runs
	// on it); the IsGhouled() exemption rides
	// playerHasAuraSpell(spellRaiseAlly 46619), the gauntlet's twin
	// (Unit::IsGhouled, Unit.cpp:8896-8898). A failing gate fizzles
	// silently, the backstop convention — the gauntlet reports failures
	// on client casts.
	if !triggered && s.server.creatureChannelLive(motion) {
		return true
	}
	if !triggered && time.Now().Before(motion.CastingUntil) {
		return true
	}
	if !triggered && s.isDeadOrGhost() && !s.playerHasAuraSpell(spellRaiseAlly) {
		return true
	}
	if !triggered && motion.Health == 0 && spell.Attributes&spellAttr0Passive == 0 && spell.Attributes&spellAttr0CastableWhileDead == 0 {
		return true
	}
	if !s.server.creatureSpellHistoryReady(motion, spell, triggered) {
		return true
	}
	if !s.server.creatureCheatSpellPreCast(motion, spell) {
		return true
	}
	// Spell::CheckCast GCD arm (Spell.cpp:5227) is strict-only, and
	// _cast re-runs CheckCast(false) — so the deferred fire skips it:
	// the GCD this cast triggered at t0 must not block its own fire
	// (a sub-1.5s cast-time pet spell would otherwise self-fizzle).
	if !triggered && !deferredFire && s.server.petGlobalCooldownActive(motion, spell, time.Now()) {
		return true
	}
	if !triggered {
		if !s.server.checkCreatureSpellShapeshift(motion, spell) {
			return true
		}
		if !s.server.checkCreatureSpellFamilyBlocked(motion, spell) {
			return true
		}
		if !s.server.checkCreatureSpellCasterState(motion, spell) {
			return true
		}
	}
	if !s.server.checkCreatureSpellCastConditions(ctx, motion, spell.ID, targetGUID) {
		return true
	}
	// SpellInfo::CheckExplicitTarget null-target arm (SpellInfo.cpp:1784-1790):
	// a spell whose explicit target mask needs a target fizzles when none
	// was provided. The client-initiated gauntlet (pets.go) already covers
	// this via Spell::CheckPetCast (Spell.cpp:6230-6235,
	// SPELL_FAILED_BAD_IMPLICIT_TARGETS); this is the shared backstop for
	// AI and triggered pet casts. C++ relative order: CheckExplicitTarget
	// (5365) precedes CheckTarget (5372).
	if !explicitUnitTarget && spellNeedsExplicitUnitTarget(spell) {
		return true
	}
	// SpellInfo::CheckExplicitTarget faction arms (SpellInfo.cpp:1793-1811):
	// the enemy/ally/party/raid/minipet/passenger verdict on the explicit
	// unit target. C++ relative order: CheckExplicitTarget (5365) runs
	// ahead of CheckTarget (5372). The pet's affecting player is the
	// driving session — the owner session, or the charmer session for
	// a player-charmed pet (charm apply rewrites OwnerGUID to the
	// charmer, creaturemotion.go). Only truly explicit targets reach the faction block — C++
	// returns before it when no target was sent (1784-1790, bridged above).
	if explicitUnitTarget && !s.server.checkCreatureExplicitTargetFaction(motion, s, spell, targetGUID) {
		return true
	}
	// SpellInfo::CheckTarget on the explicit unit target (Spell.cpp:5372),
	// between the conditions block and the behind/facing arms in C++
	// relative order. Runs for triggered casts too (no C++ triggered
	// exemption on this block).
	if !s.checkPetSpellCheckTarget(ctx, motion, spell, targetGUID, explicitUnitTarget) {
		return true
	}
	if !s.server.checkCreatureSpellBehindFacing(motion, spell, targetGUID) {
		return true
	}
	// Spell::SelectSpellTargets (Spell.cpp:3410) runs ahead of CheckCast in
	// C++'s Spell::prepare, so the dest-family resolution lands before the
	// LOS gates here; the same values feed the GO packet write below.
	dx, dy, dz, hasDest, destFailed, destSnapshots := s.server.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, motion, spell, targetGUID, petDestTrajOptions(motion, target))
	if destFailed {
		return true
	}
	// A gameobject guid is not a unit target in C++ (Spell.cpp:5370),
	// so the unit-target LOS arm never runs for it; without this,
	// aiThreatUnitPos's findCreatureMotionLocked low+entry leg can
	// LOS-check an unrelated creature sharing the GO guid's bits.
	if targetGUID != 0 && targetGUID != motion.GUID && uint16(targetGUID>>48) != 0xF110 &&
		spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
		spell.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
		if x, y, z, _, _, found := s.server.aiThreatUnitPos(motion, targetGUID, nil, true); found {
			if !s.server.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, x, y, z) {
				return true
			}
		}
	}
	if hasDest &&
		spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
		spell.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
		if !s.server.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, dx, dy, dz) {
			return true
		}
	}
	// Spell::CheckCast pet-presence arm (Spell.cpp:5410-5432): any effect
	// with TargetA == TARGET_UNIT_PET (5) needs the caster's guardian pet
	// (Unit::GetGuardianPet). The npcbot arm is vacuous (no npcbot model);
	// pet motions carry no guardian pet, so the first such effect fizzles
	// the cast — SPELL_FAILED_NO_PET (or SPELL_FAILED_DONT_REPORT when
	// triggered by an aura; both fizzle silently here since the AI path
	// has no client to report to). C++ relative order: after the dest-LOS
	// arm (5400), ahead of the arena arm (5439). Runs for triggered casts
	// too (no C++ triggered exemption).
	if spellFirstEffectTargetsUnitPet(spell) {
		return true
	}
	// Spell::CheckCast arena arm (Spell.cpp:5439-5447): the arm carries no
	// caster-type gate — ATTR4_NOT_USABLE_IN_ARENA, or a recovery time over
	// 10 minutes without ATTR4_USABLE_IN_ARENA, fails on battle-arena maps
	// for pet casters too. (The 01:24 "vacuous" claim was wrong: the arm has
	// no player gate.) The battleground-only arm (5434-5437) and the mounted
	// arm (5464-5474) are TYPEID_PLAYER-gated, vacuous on the pet path.
	// GetRecoveryTime = max(RecoveryTime, CategoryRecoveryTime)
	// (SpellInfo.cpp:3149-3152); the map-entry-must-exist shape mirrors the
	// creature path and the C++ sMapStore lookup. Runs for triggered casts
	// too (no C++ triggered exemption).
	recoveryTime := spell.RecoveryTime
	if spell.CategoryRecoveryTime > recoveryTime {
		recoveryTime = spell.CategoryRecoveryTime
	}
	if spell.AttributesEx4&spellAttr4NotUsableInArena != 0 ||
		(recoveryTime > 10*60*1000 && spell.AttributesEx4&spellAttr4UsableInArena == 0) {
		if entry, found, err := s.server.Data.Map(motion.Map); err == nil && found && entry.IsBattleArena() {
			return true
		}
	}
	if !s.server.checkMotionSpellCheckLocation(ctx, motion, spell) {
		return true
	}
	if !s.server.motionSpellFocusFound(ctx, motion, spell) {
		return true
	}
	// WorldObject::GetSpellModOwner (Object.cpp:2246-2261) resolves a
	// spellmod owner only for pet/totem casters: a possessed wild
	// creature has none, so the charmer's SPELLMOD_RANGE must not stretch
	// its range. True pets resolve to their owner session, unchanged.
	if !s.server.checkCreatureSpellRange(motion, spell, targetGUID, petModOwner) {
		return true
	}
	// Spell::CheckCast CheckCasterAuras arm (Spell.cpp:5509): after
	// CheckPower on the creature path (boss_ai.go). Go's triggered models
	// TRIGGERED_IGNORE_CASTER_AURAS, so triggered pet casts skip the gate.
	if !triggered {
		if !s.server.checkCreatureCasterAuras(motion, spell) {
			return true
		}
	}
	// SPELL_EFFECT_DISPEL pre-cast arm (Spell.cpp:5540-5562, the
	// nothing-to-dispel / sanctuary gate): the creature-caster twin
	// (creatureDispelPreCast, dispel.go) applies to pet casters too — C++
	// gates on Unit::ToUnit, not on TYPEID_PLAYER — and the
	// !IsTriggered() gate is inside the twin. Placed before
	// takePetSpellPower like the creature path (a failing CheckCast gate
	// never drains power in C++).
	if !s.server.creatureDispelPreCast(motion, spell, targetGUID, triggered) {
		return true
	}
	// Player-gated cases of the Spell::CheckCast per-effect switch
	// (Spell.cpp:5565-5804), the twin of the creature path: LEARN_SPELL,
	// LEARN_PET_SPELL, APPLY_GLYPH, FEED_PET and SKINNING all fail for
	// a non-player caster, and OPEN_LOCK fails when its TargetA is a
	// gameobject or gameobject item. Placed after the dispel arm and
	// before the summon arm, matching C++ case order.
	if !s.server.creaturePlayerOnlyEffectPreCast(motion, spell, targetGUID) {
		return true
	}
	// Summon-family arms (Spell.cpp:5805-5946), same twin: SUMMON_PLAYER /
	// SUMMON_RAF_FRIEND fail for non-player casters; CREATE_TAMED_PET
	// needs a player target without an existing pet; SUMMON /
	// SUMMON_PET fizzle while the caster has a charmed unit, their
	// GetPetGUID legs staying vacuous (no pet-slot model). No IsTriggered
	// gate guards the summon block in C++, so these legs run for
	// triggered casts too. Placed after the dispel arm and before the
	// steal arm, matching C++ CheckCast case order.
	if !s.server.creatureSummonPreCast(motion, spell, targetGUID) {
		return true
	}
	// SPELL_EFFECT_STEAL_BENEFICIAL_BUFF arm (Spell.cpp:5957-5984),
	// same twin: a target carrying no stealable aura fizzles. No
	// !IsTriggered() gate, so it runs for triggered casts too. Placed
	// after the summon arm, matching C++ CheckCast order.
	if !s.server.creatureStealPreCast(motion, spell, targetGUID) {
		return true
	}
	// Root gates of the Spell::CheckCast per-effect switch, same twin:
	// CHARGE, LEAP_BACK and JUMP/JUMP_DEST fail while the caster is
	// rooted; the CHARGE leg alone skips on triggered casts (passed
	// through, per TRIGGERED_IGNORE_CASTER_AURAS). Placed after the
	// steal arm, ahead of the aura arms below.
	if !s.server.creatureRootedEffectPreCast(motion, spell, triggered) {
		return true
	}
	// Aura-name cases of the Spell::CheckCast switch
	// (Spell.cpp:6046-6121), same twin shape: MOD_POSSESS_PET fails for
	// a non-player caster, MOD_POSSESS / MOD_CHARM / AOE_CHARM run the
	// caster charmer/charmed-unit gates plus the target mounted/charmer /
	// owner-player/level gates (vehicle leg stays out: no vehicle-kit
	// model on motions), and RANGED_ATTACK_POWER_ATTACKER_BONUS fails
	// with no unit target or a target friendly to the caster. Placed
	// after the effect-switch arms, matching C++ loop order, ahead of
	// the stealth-break arm.
	if !s.server.creaturePossessPetAuraPreCast(motion, spell) {
		return true
	}
	if !s.server.creatureCharmPreCast(motion, spell, targetGUID) {
		return true
	}
	if !s.server.creatureRangedAPBonusPreCast(motion, spell, targetGUID) {
		return true
	}
	// Spell::CheckCast aura-bounced tail (Spell.cpp:6155-6162), same
	// twin: a spell whose every effect is an aura effect, not targeting
	// an area, fizzles when the unit target already carries a strictly
	// more powerful aura of the same type under an EXCLUSIVE_HIGHEST
	// spell-group stack rule. Placed after the aura-name arms,
	// matching C++ loop order, ahead of the stealth-break arm. This is
	// distinct from the _cast DR recheck below (Unit::HasStrongerAuraWithDR),
	// which the pet path already runs.
	if !s.server.creatureAuraBouncedPreCast(motion, spell, targetGUID) {
		return true
	}
	// Spell::CheckCast combo-point tail arm (Spell.cpp:6186-6209), same
	// twin: the gate reads the motion bank, like the wild-creature twin;
	// triggered pet casts skip it via the full mask.
	if !s.server.creatureComboPointsPreCast(motion, spell, targetGUID, triggered) {
		return true
	}
	// spell_hun_pet_carrion_feeder::CheckIfCorpseNear
	// (spell_hunter.cpp:984-1001): the OnCheckCast arm — a corpse-near
	// search for a dead enemy unit within the spell's hostile max
	// range, else SPELL_FAILED_NO_EDIBLE_CORPSES. The script CheckCast
	// runs at the end of Spell::CheckCast, so the gate lands here after
	// the combo-points tail, ahead of the prepare stealth-break arm; a
	// failing gate fizzles before power, cooldown and GCD like the
	// rest. Runs for triggered casts too (no C++ triggered exemption
	// on the script hook).
	if spell.ID == 54044 && !s.server.petCarrionFeederCorpseNear(motion, spell) {
		return true
	}
	// Spell::prepare stealth-break arm (Spell.cpp:3180-3191, gated by
	// TRIGGERED_IGNORE_AURA_INTERRUPT_FLAGS 0x100): a non-triggered pet
	// cast of a stealth-breaking spell (SpellInfo::IsBreakingStealth,
	// SpellInfo.cpp:1244-1247 == !SPELL_ATTR1_NOT_BREAK_STEALTH) drops
	// the pet's AURA_INTERRUPT_FLAG_CAST auras at cast start, ahead of
	// SendSpellStart in C++; any unit-target effect additionally drops
	// AURA_INTERRUPT_FLAG_SPELL_ATTACK auras (the player path's
	// spellEffectTargetsUnit approximation, spells.go:3076). Go's
	// triggered models TRIGGERED_FULL_MASK (0x0007FFFF), which carries
	// both TRIGGERED_CAST_DIRECTLY (0x80) and
	// TRIGGERED_IGNORE_AURA_INTERRUPT_FLAGS, so triggered casts skip the
	// arm — including the trigger-spell recursion below, whose parent
	// cast already broke stealth. C++ relative order: after the
	// CheckCast gates above, ahead of the _cast arms (the
	// lost-explicit-target arm below), matching the creature path.
	if !triggered && spell.AttributesEx&spellAttr1NotBreakStealth == 0 {
		s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagCast)
		for _, eff := range spell.Effects {
			if spellEffectTargetsUnit(eff.Effect) {
				s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagSpellAttack)
				break
			}
		}
	}
	// Spell::_cast lost-explicit-target arm (Spell.cpp:3287-3291, reached
	// via UpdatePointers at 3280): an explicit object target that no
	// longer resolves cancels the cast — no GO packet, no power drain, no
	// cooldown. The creature-path twin (creatureCastTargetResolves,
	// boss_ai.go) covers pet motions too. Self casts and target-less casts
	// are exempt (GetObjectTargetGUID()==0 skips the arm), matching the
	// creature path's guard. Runs for triggered casts too — the arm has
	// no triggered gate. C++ tests the loss before CheckCast; the pet
	// path collapses prepare+_cast, so it lands here after the CheckCast
	// gates and before the _cast arms, like the creature path.
	if targetGUID != 0 && targetGUID != motion.GUID && !s.server.creatureCastTargetResolves(ctx, motion, targetGUID) {
		return true
	}
	// Spell::_cast diminishing-returns recheck (Spell.cpp:3378-3399,
	// Unit::HasStrongerAuraWithDR, Unit.cpp:4744-4762): after CheckCast,
	// before SelectSpellTargets/TakePower — a crowd-control spell whose
	// DR-adjusted duration would land shorter than an already-active aura
	// of the same DR group on the target bounces
	// (SPELL_FAILED_AURA_BOUNCED). The session twin
	// (spellDiminishingBounced, spells.go) bridges player and creature
	// targets against their own Unit::m_Diminishing store. The twin's non-triggered
	// DR group is C++-exact here: C++ keys on m_triggeredByAuraSpell,
	// which the pet path never sets (effect-triggered casts have it null,
	// pet AI casts are not aura-triggered).
	if s.spellDiminishingBounced(spell, targetGUID) {
		return true
	}
	// Spell::_cast creature SetInFront leg (Spell.cpp:3402-3406,
	// Unit::SetInFront, Unit.cpp:13663-13667): a creature caster with a
	// resolving non-empty combat target that isn't possessed faces it
	// before SelectSpellTargets. Keys on the pet's combat target
	// (GetTarget), not the spell target, like the creature path. The
	// UNIT_STATE_CANNOT_TURN gate rides creatureCannotTurn (no
	// motionMu/auraMu held in this arm); the angle mirrors
	// Unit::GetAbsoluteAngle (atan2 normalized to [0, 2pi), same as the
	// distract bridge).
	if motion.TargetGUID != 0 && motion.UnitFlags&unitFlagPossessed == 0 && !s.server.creatureCannotTurn(motion) {
		if tx, ty, ok := s.server.creatureUnitTargetPos(motion, motion.TargetGUID); ok {
			angle := float32(math.Atan2(float64(ty-motion.Y), float64(tx-motion.X)))
			if angle < 0 {
				angle += 2 * math.Pi
			}
			motion.Orientation = angle
		}
	}
	// Spell::SelectExplicitTargets magic-redirect arm (Spell.cpp:724-757)
	// via Spell::SelectSpellTargets (Spell.cpp:761, run in _cast at
	// 3410): no caster-type gate — it runs for pet casts too, after the
	// DR recheck and SetInFront and ahead of TakePower (3449). A live
	// Grounding Totem magnet on the victim pulls the cast onto the totem
	// and consumes the magnet, like the creature path
	// (boss_ai.go). The redirect precedes the dest-family arms inside
	// SelectSpellTargets, so the destination re-resolves on the
	// redirected target; the LOS gates above keep the pre-redirect
	// resolution (C++ evaluates them at CheckCast time, before the
	// redirect). Runs for triggered casts too (no C++ triggered
	// exemption on SelectExplicitTargets).
	if redirectGUID, ok := s.server.creatureGroundingTotemRedirect(ctx, motion, spell, targetGUID); ok {
		preRedirectTargetGUID := targetGUID
		targetGUID = redirectGUID
		target.UnitGUID = redirectGUID
		var destFailed bool
		redirectTraj := petDestTrajOptions(motion, target)
		redirectTraj.HasSeedTarget = true
		redirectTraj.SeedTargetGUID = preRedirectTargetGUID
		dx, dy, dz, hasDest, destFailed, destSnapshots = s.server.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, motion, spell, targetGUID, redirectTraj)
		if destFailed {
			return true
		}
	}
	// Spell::SelectExplicitTargets melee/ranged-redirect arm
	// (Spell.cpp:743-748): a MELEE/RANGED-damage-class pet spell with
	// an explicit unit target redirects through the victim's
	// ADD_CASTER_HIT_TRIGGER magnet, like the creature paths; the
	// destination re-resolves on the redirected target.
	if redirectGUID, ok := s.server.creatureMeleeHitRedirect(ctx, motion, spell, s, targetGUID); ok {
		preRedirectTargetGUID := targetGUID
		targetGUID = redirectGUID
		target.UnitGUID = redirectGUID
		var destFailed bool
		redirectTraj := petDestTrajOptions(motion, target)
		redirectTraj.HasSeedTarget = true
		redirectTraj.SeedTargetGUID = preRedirectTargetGUID
		dx, dy, dz, hasDest, destFailed, destSnapshots = s.server.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, motion, spell, targetGUID, redirectTraj)
		if destFailed {
			return true
		}
	}
	// Spell::prepare cast-time deferral (Spell.cpp:3174-3206): a
	// non-triggered pet cast with a cast time sends SMSG_SPELL_START at
	// t0 and fires _cast at t0+casttime — the pet twin of the creature
	// deferral (boss_ai.go). Triggered casts stay instant (C++
	// TRIGGERED_CAST_DIRECTLY, Spell.cpp:3171, casts directly without
	// a timer). The GCD triggers at t0, right after START
	// (Spell.cpp:3194-3197); power and cooldown run at fire time
	// (_cast), so the t0 run's only other side effect is the
	// CastingUntil stamp — the UNIT_STATE_CASTING window CheckPetCast
	// reads.
	if !triggered && !deferredFire {
		if castMs := s.server.creatureAISpellCastTimeMs(motion, spell); castMs > 0 {
			startTarget := finalizeSessionSrcTarget(spell, spellGoPacketTarget(spell, target), target.Flags&protocol.SpellTargetFlagSourceLocation != 0, motion.X, motion.Y, motion.Z)
			schoolMask, mechanicMask := s.server.creatureSpellImmunityMasks(creatureAuraKeyForMotion(motion))
			s.server.sendCreatureSpellStart(motion, targetGUID, protocol.BuildSpellStartWithPower(motion.GUID, motion.GUID, castCount, spell.ID, creatureStartCastFlags(spell, schoolMask, mechanicMask), castMs, startTarget, nil, s.server.creatureSpellAmmoData(ctx, motion), spellStartImmunities(schoolMask, mechanicMask)))
			now := time.Now()
			motion.CastingUntil = now.Add(time.Duration(castMs) * time.Millisecond)
			motion.CastingMoveAllowed = spellIsMoveAllowedChannel(spell)
			if isChanneledSpell(spell) {
				motion.ChannelStartAt = now.Add(time.Duration(castMs) * time.Millisecond)
			}
			s.server.triggerPetGlobalCooldown(motion, spell, now)
			s.server.cancelPendingCreatureCast(motion)
			motion.PendingCastSpellID = spell.ID
			s.scheduleDeferredPetCast(motion, spell, castCount, target, castMs, motion.PendingCastToken)
			return true
		}
	}
	remainingPower, hasRemainingPower, ok := s.takePetSpellPower(motion, spell, castCount, triggered)
	if !ok {
		return true
	}
	hitTargets := []uint64{targetGUID}
	// Per-arm GO effect masks (Spell.cpp:2193 AddGOTarget EffectMask), threaded from the selection legs below.
	goEffectMasks := make(map[uint64]uint32)
	noteGOEffectMask := func(guid uint64, mask uint32) {
		if guid != 0 && mask != 0 {
			goEffectMasks[guid] |= mask
		}
	}
	wireGOMask := spellGOWireEffectMask(spell)
	nearbyGOMask := spellGOListArmEffectMask(spell, implicitTargetGONearbyEntry)
	if uint16(targetGUID>>48) == 0xF110 {
		noteGOEffectMask(targetGUID, wireGOMask)
	}
	// Spell::SelectImplicitAreaTargets (Spell.cpp:1227): pet casts run the
	// full target selection in C++ — an area AoE applies to every enemy unit
	// in the area, not just the wire target. The motion-anchored twin
	// (creatureAIAreaEnemyPlayers) finds the extra enemy players and the
	// creature-motion twin (creatureAIAreaEnemyCreatures) the extra enemy
	// creatures; the wire victim is excluded from both results, and their
	// GUIDs extend the GO packet hit list below.
	var areaHits []*playerPos
	var areaCreatureHits []uint64
	var areaAllyHits []*playerPos
	var areaAllyCreatureHits []uint64
	var areaAllyChecks map[uint64]uint8
	// Spell::SelectImplicitAreaTargets reads the RUNNING destination at
	// arm time (Spell.cpp:1275-1282), not the spell-final one: the area
	// legs below center on their legs' arm-time destinations
	// (creatureAreaArmTimeDestSnapshot over the resolver's per-effect
	// slots) — the pet twin of the boss-ai arm-time centers. The seed is
	// the client destination when the packet carries one and the mask
	// needs it (the resolver's traj seed), else the InitExplicit seed.
	petSeedX, petSeedY, petSeedZ, petSeeded := s.server.creatureInitExplicitSeed(ctx, motion, spell, targetGUID)
	if petSeeded && target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		petSeedX, petSeedY, petSeedZ = target.Destination.X, target.Destination.Y, target.Destination.Z
	}
	petEntryCenters := creatureAreaLegCenters(spell, destSnapshots, petSeedX, petSeedY, petSeedZ, petSeeded, isEntryAreaTargetType, func(t uint32) bool { return t == implicitTargetDestAreaEntry })
	petGOCenters := creatureAreaLegCenters(spell, destSnapshots, petSeedX, petSeedY, petSeedZ, petSeeded, func(t uint32) bool { return t == implicitTargetGOSrcArea || t == implicitTargetGODestArea }, func(t uint32) bool { return t == implicitTargetGODestArea })
	petEnemyAreaDestX, petEnemyAreaDestY, petEnemyAreaDestZ, petEnemyAreaHasDest := dx, dy, dz, hasDest
	if cx, cy, cz, has, found := creatureFirstDestAreaCenter(spell, destSnapshots, petSeedX, petSeedY, petSeedZ, petSeeded, isAreaEnemyTargetType, func(t uint32) bool { return t == 16 }); found {
		petEnemyAreaDestX, petEnemyAreaDestY, petEnemyAreaDestZ, petEnemyAreaHasDest = cx, cy, cz, has
	}
	petAllyAreaDestX, petAllyAreaDestY, petAllyAreaDestZ, petAllyAreaHasDest := dx, dy, dz, hasDest
	if cx, cy, cz, has, found := creatureFirstDestAreaCenter(spell, destSnapshots, petSeedX, petSeedY, petSeedZ, petSeeded, isFriendlyAreaTargetType, friendlyAreaDestCentered); found {
		petAllyAreaDestX, petAllyAreaDestY, petAllyAreaDestZ, petAllyAreaHasDest = cx, cy, cz, has
	}
	if isAreaEnemySpell(spell) || hasFriendlyAreaEffect(spell) || hasAreaAuraAllyEffect(spell) || isEntryAreaSpell(spell) || hasRefCenteredAreaEffect(spell) {
		if victimPos := s.petAreaVictimPos(ctx, motion, targetGUID); victimPos != nil {
			if isAreaEnemySpell(spell) {
				areaHits, areaCreatureHits = s.server.creatureAIAreaEnemyTargets(ctx, motion, spell, victimPos, petEnemyAreaDestX, petEnemyAreaDestY, petEnemyAreaDestZ, petEnemyAreaHasDest)
			}
			if hasFriendlyAreaEffect(spell) {
				areaAllyHits, areaAllyCreatureHits, areaAllyChecks = s.server.creatureAIAreaAllyTargets(ctx, motion, spell, victimPos, s, petAllyAreaDestX, petAllyAreaDestY, petAllyAreaDestZ, petAllyAreaHasDest)
			}
			if isEntryAreaSpell(spell) {
				// Spell::SelectImplicitAreaTargets (Spell.cpp:1227):
				// entry-area (7/8) legs select every entry-matched unit
				// in the area — the creature twin of the session
				// spellEntryAreaTargets — joining the area slices so
				// the nearby-pick filter below drops the pick from
				// them like the other legs.
				entryPlayers, entryCreatures := s.server.creatureAIAreaEntryTargetsWithCenters(ctx, motion, spell, targetGUID, dx, dy, dz, hasDest, petEntryCenters)
				areaHits = append(areaHits, entryPlayers...)
				areaCreatureHits = append(areaCreatureHits, entryCreatures...)
			}
		}
		// Spell::SelectImplicitAreaTargets (Spell.cpp:1227) ref-centered
		// legs (37/61), the pet twin of the boss-ai block: centered on
		// the explicit target (targetGUID here, pre-nearby and
		// post-redirect), not the caster. Picks join the ally slices
		// with ref-only check bits (petAreaAllyWantedMask maps 37 to the
		// ref-party bit and 61 to the ref-raid bit), so the bit-gated
		// ally legs fire only the ref effects on them, and the
		// nearby-pick filter below drops picks from them like the
		// other area families.
		if hasRefCenteredAreaEffect(spell) {
			refPlayers, refCreatures, refChecks := s.server.creatureRefCenteredAreaTargets(ctx, motion, spell, targetGUID)
			if len(refPlayers) > 0 || len(refCreatures) > 0 {
				if areaAllyChecks == nil {
					areaAllyChecks = make(map[uint64]uint8)
				}
			}
			for _, refHit := range refPlayers {
				if refHit != nil {
					areaAllyHits = append(areaAllyHits, refHit)
					areaAllyChecks[refHit.GUID] |= refChecks[refHit.GUID]
				}
			}
			for _, refCreatureGUID := range refCreatures {
				areaAllyCreatureHits = append(areaAllyCreatureHits, refCreatureGUID)
				areaAllyChecks[refCreatureGUID] |= refChecks[refCreatureGUID]
			}
		}
	}
	for _, areaHit := range areaHits {
		hitTargets = append(hitTargets, areaHit.GUID)
	}
	hitTargets = append(hitTargets, areaCreatureHits...)
	for _, areaHit := range areaAllyHits {
		hitTargets = append(hitTargets, areaHit.GUID)
	}
	hitTargets = append(hitTargets, areaAllyCreatureHits...)
	// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for a pet
	// caster, the pet twin of the castCreatureSpellInternal arm
	// (boss_ai.go): TARGET_UNIT_NEARBY_ENTRY (38) /
	// TARGET_GAMEOBJECT_NEARBY_ENTRY (40) / TARGET_UNIT_NEARBY_ENEMY (2) /
	// TARGET_UNIT_NEARBY_PARTY (3) / TARGET_UNIT_NEARBY_ALLY (4) /
	// TARGET_UNIT_NEARBY_RAID (58)
	// replace the wire hit list with the nearest matched targets, and a
	// miss on any fails the cast (Spell.cpp:1111) — return true, the pet
	// path's silent-fizzle convention like the destFailed arm above. The
	// packet's explicit target (target) stays the wire target,
	// mirroring C++ m_targets. All legs select independently (Spell.cpp:761-900): a spell
	// carrying several of 38, 40, 2 and 3/4/58 takes each pick, and a miss on any
	// fails the cast (:1111). Area hits from
	// other effects stay: C++ runs each effect's selection
	// independently (Spell.cpp:761-900), so the nearby pick replaces
	// only the wire slot, and the pick drops out of the area lists
	// so no leg hits it twice. The unit pick retargets the wire legs
	// (targetGUID); a 40-only pick retargets them too — unit legs resolve
	// via getCombatTarget and safely skip a GO guid
	// (executePetSpellDamage no-ops on unresolvable GUIDs), so no
	// unit leg lands on the gameobject.
	// Family picks for the chain anchor below: the nearby block's
	// targetGUID precedence (entry > hostile > friendly) is not
	// the winning chain effect's own pick (creatureChainFamilyPick).
	var chainUnitPick, chainHostilePick, chainFriendlyPick uint64
	if isEntryNearbySpell(spell) || isGONearbyEntrySpell(spell) || isHostileNearbySpell(spell) || isFriendlyNearbySpell(spell) {
		var unitPick, goPick, hostilePick, friendlyPick uint64
		unitOK, goOK, hostileOK, friendlyOK := true, true, true, true
		if isEntryNearbySpell(spell) {
			unitPick, unitOK = s.server.creatureEntryNearbyTarget(ctx, motion, spell)
		}
		if isGONearbyEntrySpell(spell) {
			goPick, goOK = s.server.creatureEntryNearbyGOTarget(ctx, motion, spell)
		}
		if isHostileNearbySpell(spell) {
			hostilePick, hostileOK = s.server.creatureHostileNearbyTarget(ctx, motion, spell)
		}
		if isFriendlyNearbySpell(spell) {
			friendlyPick, friendlyOK = s.server.creatureFriendlyNearbyTarget(ctx, motion, spell)
		}
		if !unitOK || !goOK || !hostileOK || !friendlyOK {
			return true
		}
		chainUnitPick, chainHostilePick, chainFriendlyPick = unitPick, hostilePick, friendlyPick
		targetGUID = unitPick
		if isHostileNearbySpell(spell) && !isEntryNearbySpell(spell) {
			targetGUID = hostilePick
		}
		if isFriendlyNearbySpell(spell) && !isEntryNearbySpell(spell) && !isHostileNearbySpell(spell) {
			targetGUID = friendlyPick
		}
		if isGONearbyEntrySpell(spell) && !isEntryNearbySpell(spell) && !isHostileNearbySpell(spell) && !isFriendlyNearbySpell(spell) {
			targetGUID = goPick
		}
		keptAreaHits := make([]*playerPos, 0, len(areaHits))
		for _, areaHit := range areaHits {
			if areaHit != nil && areaHit.GUID != unitPick && areaHit.GUID != goPick && areaHit.GUID != hostilePick && areaHit.GUID != friendlyPick {
				keptAreaHits = append(keptAreaHits, areaHit)
			}
		}
		areaHits = keptAreaHits
		keptAreaCreatureHits := make([]uint64, 0, len(areaCreatureHits))
		for _, areaCreatureGUID := range areaCreatureHits {
			if areaCreatureGUID != unitPick && areaCreatureGUID != goPick && areaCreatureGUID != hostilePick && areaCreatureGUID != friendlyPick {
				keptAreaCreatureHits = append(keptAreaCreatureHits, areaCreatureGUID)
			}
		}
		areaCreatureHits = keptAreaCreatureHits
		keptAreaAllyHits := make([]*playerPos, 0, len(areaAllyHits))
		for _, areaHit := range areaAllyHits {
			if areaHit != nil && areaHit.GUID != unitPick && areaHit.GUID != goPick && areaHit.GUID != hostilePick && areaHit.GUID != friendlyPick {
				keptAreaAllyHits = append(keptAreaAllyHits, areaHit)
			}
		}
		areaAllyHits = keptAreaAllyHits
		keptAreaAllyCreatureHits := make([]uint64, 0, len(areaAllyCreatureHits))
		for _, areaCreatureGUID := range areaAllyCreatureHits {
			if areaCreatureGUID != unitPick && areaCreatureGUID != goPick && areaCreatureGUID != hostilePick && areaCreatureGUID != friendlyPick {
				keptAreaAllyCreatureHits = append(keptAreaAllyCreatureHits, areaCreatureGUID)
			}
		}
		areaAllyCreatureHits = keptAreaAllyCreatureHits
		delete(areaAllyChecks, unitPick)
		delete(areaAllyChecks, goPick)
		delete(areaAllyChecks, hostilePick)
		delete(areaAllyChecks, friendlyPick)
		hitTargets = nil
		if isEntryNearbySpell(spell) {
			hitTargets = append(hitTargets, unitPick)
		}
		if isHostileNearbySpell(spell) {
			hitTargets = append(hitTargets, hostilePick)
		}
		if isFriendlyNearbySpell(spell) {
			hitTargets = append(hitTargets, friendlyPick)
		}
		if isGONearbyEntrySpell(spell) {
			hitTargets = append(hitTargets, goPick)
			noteGOEffectMask(goPick, nearbyGOMask)
		}
		for _, areaHit := range areaHits {
			hitTargets = append(hitTargets, areaHit.GUID)
		}
		hitTargets = append(hitTargets, areaCreatureHits...)
		for _, areaHit := range areaAllyHits {
			hitTargets = append(hitTargets, areaHit.GUID)
		}
		hitTargets = append(hitTargets, areaAllyCreatureHits...)
	}
	// Spell::SelectImplicitConeTargets (Spell.cpp:1176) for a pet caster:
	// friendly-cone (59/60) legs join the ally lists like the area-ally
	// legs above — a player cone target joins areaAllyHits, a creature
	// cone target joins areaAllyCreatureHits, and a static spawn target
	// rides the packet only (the anchor-static convention). Previously a
	// pet cone spell hit the wire target only. The twin's per-leg bits
	// ride areaAllyChecks, so each effect's leg sees only its own leg's
	// targets (petAreaAllyWantedMask maps 59/60 to the cone bits); area
	// members carry no cone bits, so a mixed area+cone spell does not
	// over-hit its area members on cone effects.
	if isFriendlyConeSpell(spell) {
		if areaAllyChecks == nil {
			areaAllyChecks = make(map[uint64]uint8)
		}
		coneTargets, coneBits := s.server.creatureFriendlyConeTargets(ctx, motion, spell)
		for _, coneGUID := range coneTargets {
			if coneGUID == 0 {
				continue
			}
			alreadyHit := false
			for _, hitGUID := range hitTargets {
				if hitGUID == coneGUID {
					alreadyHit = true
					break
				}
			}
			if alreadyHit {
				continue
			}
			if pickSess := s.server.findSessionByGUID(coneGUID); pickSess != nil && pickSess.player != nil {
				p := pickSess.player
				areaAllyHits = append(areaAllyHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
				areaAllyChecks[coneGUID] = coneBits[coneGUID]
				hitTargets = append(hitTargets, coneGUID)
			} else if s.server.findCreatureMotion(motion.Map, motion.InstanceID, coneGUID) != nil {
				areaAllyCreatureHits = append(areaAllyCreatureHits, coneGUID)
				areaAllyChecks[coneGUID] = coneBits[coneGUID]
				hitTargets = append(hitTargets, coneGUID)
			} else {
				hitTargets = append(hitTargets, coneGUID)
			}
		}
	}
	// Enemy-cone (24/54/104) twin of the friendly-cone block above:
	// the enemy-area sweep already joins cone members into areaHits /
	// areaCreatureHits, so nothing joins hitTargets here — the capture
	// exists only for the per-effect partition below. Active when
	// another area family rides the spell (boss-ai/inline precedent);
	// a pure-cone spell needs no filter. The set mirrors the capture
	// so the per-effect legs filter by membership instead of
	// rebuilding the sweep.
	petConePart := bossConePartition{}
	var petEnemyConeSet map[uint64]struct{}
	if isEnemyConeSpell(spell) {
		petConePart.enemyTargets = s.server.creatureEnemyConeTargets(ctx, motion, spell)
		petConePart.enemyActive = hasEnemyNonConeAreaEffect(spell) || hasFriendlyAreaEffect(spell) || isEntryAreaSpell(spell) || hasRefCenteredAreaEffect(spell) || isFriendlyConeSpell(spell)
		if petConePart.enemyActive {
			petEnemyConeSet = make(map[uint64]struct{}, len(petConePart.enemyTargets))
			for _, coneGUID := range petConePart.enemyTargets {
				petEnemyConeSet[coneGUID] = struct{}{}
			}
		}
	}
	// Spell::SelectImplicitAreaTargets (Spell.cpp:1227) +
	// SelectImplicitConeTargets (Spell.cpp:1176) for a pet caster: GO-area
	// (51/52) and GO-cone (108) legs join the hit list like the unit area
	// legs above, via the creature twins (go_area_cone_targets.go) — the
	// pet path previously selected no GO targets, so a pet GO-area/cone
	// spell named no gameobject in its GO packet. Placement mirrors the
	// inline path: after the nearby rebuild above, which would have
	// dropped legs appended before it, and ahead of the chain arm below
	// (area/cone selection never chains, and the pet chain anchor is
	// targetGUID, so these legs cannot move it). GO GUIDs take no unit leg
	// below, like the nearby GO pick above — the GO arms run the
	// dispatch-ahead-of-damage block below, like the twin and inline paths —
	// and ride the GO packet only;
	// the verdict passes already treat an unresolvable GUID as a hit, and
	// the aura-scaling pass drops them only under the same full-mask
	// shape the twin drops them under, so no new downstream hazard class
	// arrives with these legs.
	if isGOAreaSpell(spell) || isGOConeSpell(spell) {
		appendPetGOGUID := func(goGUID uint64) {
			if goGUID == 0 {
				return
			}
			for _, hitGUID := range hitTargets {
				if hitGUID == goGUID {
					return
				}
			}
			hitTargets = append(hitTargets, goGUID)
		}
		if isGOAreaSpell(spell) {
			areaTargets, areaMasks := s.server.creatureGOAreaTargetsWithMasksAndCenters(ctx, motion, spell, spell.ID, hasDest, dx, dy, dz, targetGUID, petGOCenters)
			for _, goGUID := range areaTargets {
				appendPetGOGUID(goGUID)
			}
			for guid, mask := range areaMasks {
				noteGOEffectMask(guid, mask)
			}
		}
		if isGOConeSpell(spell) {
			coneTargets, coneMasks := s.server.creatureGOConeTargetsWithMasks(ctx, motion, spell, spell.ID)
			for _, goGUID := range coneTargets {
				appendPetGOGUID(goGUID)
			}
			for guid, mask := range coneMasks {
				noteGOEffectMask(guid, mask)
			}
		}
	}
	// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) for a pet
	// caster: chain selection runs out of the nearby pick (Spell.cpp:1173)
	// and the explicit object target (Spell.cpp:1575); the twin (boss_ai.go)
	// and the inline path (creaturemotion.go) already jump, but the pet path
	// never did, so a pet chain spell hit the wire target only. Anchor is
	// the winning effect's own primary (player convention, 09ec730a): a
	// TARGET-object winner anchors on target.UnitGUID — the post-redirect wire
	// target, which the nearby block never rewrites even as it moves targetGUID
	// to the pick — while a NEARBY winner anchors on its own
	// pick (creatureChainNearbyPick), falling back to its family's
	// pick, then targetGUID; a genuine scoped-pick miss fails the cast
	// (Spell.cpp:1111) instead, an unknown miss keeps the fallback.
	// The owner session is the spell-mod owner for pets (C++ GetSpellModOwner),
	// so the SPELLMOD_JUMP_TARGETS fold runs here where the twin passes nil.
	// Jumps join hitTargets ahead of the reflect/miss verdicts below so each
	// rolls its own verdict like the primary target, and dedupe against
	// hitTargets (AddUnitTarget, Spell.cpp:2152). Runs for triggered casts
	// too: SelectSpellTargets carries no IsTriggered gate.
	var chainHits []uint64
	var chainHitsByEffect = make(map[int][]uint64)
	var chainEffectMask uint32
	if targetGUID != 0 {
		if jumps, isChainHeal, checkType, effectMask := chainSpellJumps(petModOwner, spell); jumps > 0 {
			chainEffectMask = effectMask
			anchor := targetGUID
			winTarget := uint32(0)
			for i, eff := range spell.Effects {
				if effectMask == 1<<uint(i) {
					winTarget = eff.ImplicitTargetA
					if !chainSelectionEligibleTarget(winTarget) {
						winTarget = eff.ImplicitTargetB
					}
					break
				}
			}
			switch winTarget {
			case 6, 21, 25, 35, 45, 57, 90, 95:
				// TARGET-object legs anchor strictly on the wire target
				// (Spell.cpp:1558-1560): a wire-0 leg keeps anchor 0
				// (searches nothing) instead of chaining from the nearby
				// pick or caster fallback left in targetGUID.
				anchor = target.UnitGUID
			case 2, 3, 4, 38, 58:
				if pick, status := s.server.creatureChainNearbyPick(ctx, motion, spell, spell.ID, effectMask, winTarget); status == nearbyPickGenuineMiss {
					return true
				} else if status == nearbyPickFound {
					anchor = pick
				} else if pick, ok := creatureChainFamilyPick(winTarget, chainUnitPick, chainHostilePick, chainFriendlyPick); ok {
					anchor = pick
				}
			}
			for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, anchor, jumps, isChainHeal, checkType, effectMask) {
				if jumpGUID == 0 {
					continue
				}
				alreadyHit := false
				for _, hitGUID := range hitTargets {
					if hitGUID == jumpGUID {
						alreadyHit = true
						break
					}
				}
				if alreadyHit {
					continue
				}
				chainHits = append(chainHits, jumpGUID)
				hitTargets = append(hitTargets, jumpGUID)
			}
		}
		// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) runs per
		// effect, so a non-winning ChainTarget > 1 effect chains from its
		// own primary with its own check type, conditions, and jump count
		// (Spell.cpp:1173/1582), not from the winning effect's list: a
		// TARGET-object effect anchors on the wire target, a NEARBY effect
		// on its own scoped pick (creatureChainNearbyPick, that effect's
		// check type + conditions). The winning effect is skipped: its
		// jumps are already listed. Jumps join hitTargets deduped
		// (AddUnitTarget, Spell.cpp:2152) ahead of the verdicts below, and
		// a non-winning nearby pick joins too (C++ adds the nearby primary
		// earlier, Spell.cpp:1036); a genuine scoped-pick miss fails the
		// cast (Spell.cpp:1111), an unknown miss chains nothing. The owner session is
		// the spell-mod owner for pets (C++ GetSpellModOwner), so the
		// SPELLMOD_JUMP_TARGETS fold runs here like the winning block.
		_, _, _, winMask := chainSpellJumps(petModOwner, spell)
		for i, eff := range spell.Effects {
			if eff.Effect == 0 && eff.Aura == 0 {
				continue
			}
			chainTarget := uint32(0)
			if chainSelectionEligibleTarget(eff.ImplicitTargetA) {
				chainTarget = eff.ImplicitTargetA
			} else if chainSelectionEligibleTarget(eff.ImplicitTargetB) {
				chainTarget = eff.ImplicitTargetB
			} else {
				continue
			}
			if winMask == 1<<uint(i) {
				continue
			}
			modded := petModOwner.applySpellMod(spell, spellModJumpTargets, int32(eff.ChainTargets))
			if modded <= 1 {
				continue
			}
			anchor := targetGUID
			switch chainTarget {
			case 6, 21, 25, 35, 45, 57, 90, 95:
				// Same wire-only anchor as the winning block above
				// (Spell.cpp:1558-1560).
				anchor = target.UnitGUID
			case 2, 3, 4, 38, 58:
				pick, status := s.server.creatureChainNearbyPick(ctx, motion, spell, spell.ID, 1<<uint(i), chainTarget)
				if status == nearbyPickGenuineMiss {
					return true
				}
				if status != nearbyPickFound || pick == 0 {
					continue
				}
				anchor = pick
				pickInList := false
				for _, guid := range hitTargets {
					if guid == pick {
						pickInList = true
						break
					}
				}
				if !pickInList {
					hitTargets = append(hitTargets, pick)
				}
			}
			var ownHits []uint64
			for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, anchor, uint32(modded-1), chainTarget == spellImplicitTargetChainHealAlly, chainCheckType(chainTarget), 1<<uint(i)) {
				if jumpGUID == 0 {
					continue
				}
				alreadyHit := false
				for _, hitGUID := range hitTargets {
					if hitGUID == jumpGUID {
						alreadyHit = true
						break
					}
				}
				if alreadyHit {
					continue
				}
				ownHits = append(ownHits, jumpGUID)
				hitTargets = append(hitTargets, jumpGUID)
			}
			// A second TARGET-object leg searches here too: DEFAULT never
			// marks the effect processed (Spell.cpp:866-900), so the B leg's
			// chain arm runs beside A's with its own check type; the mixed
			// second legs follow below.
			if targetObjectTarget(chainTarget) && targetObjectTarget(eff.ImplicitTargetB) && eff.ImplicitTargetB != chainTarget {
				// Wire-only anchor (Spell.cpp:1558-1560): a wire-0
				// object second leg searches nothing instead of chaining
				// from the nearby pick or caster fallback in targetGUID.
				secondAnchor := target.UnitGUID
				for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, secondAnchor, uint32(modded-1), eff.ImplicitTargetB == spellImplicitTargetChainHealAlly, chainCheckType(eff.ImplicitTargetB), 1<<uint(i)) {
					if jumpGUID == 0 {
						continue
					}
					alreadyHit := false
					for _, hitGUID := range hitTargets {
						if hitGUID == jumpGUID {
							alreadyHit = true
							break
						}
					}
					if alreadyHit {
						continue
					}
					ownHits = append(ownHits, jumpGUID)
					hitTargets = append(hitTargets, jumpGUID)
				}
			}
			// A mixed second leg searches here too: a DEFAULT first slot never
			// marks the effect processed, and a DEFAULT second slot still runs
			// even when the first slot is NEARBY (Spell.cpp:866-900), so an
			// A-object+B-nearby effect chains its nearby leg from its own
			// scoped pick with its own check type, and an A-nearby+B-object
			// effect chains its object leg from the wire target. NEARBY+NEARBY
			// pairs stay out: a NEARBY first slot marks the effect processed,
			// so the second NEARBY slot never runs (same :866-900 arm).
			if targetObjectTarget(chainTarget) && nearbyUnitTarget(eff.ImplicitTargetB) && eff.ImplicitTargetB != chainTarget {
				if pick, status := s.server.creatureChainNearbyPick(ctx, motion, spell, spell.ID, 1<<uint(i), eff.ImplicitTargetB); status == nearbyPickGenuineMiss {
					return true
				} else if status == nearbyPickFound && pick != 0 {
					pickInList := false
					for _, guid := range hitTargets {
						if guid == pick {
							pickInList = true
							break
						}
					}
					if !pickInList {
						hitTargets = append(hitTargets, pick)
					}
					for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, pick, uint32(modded-1), eff.ImplicitTargetB == spellImplicitTargetChainHealAlly, chainCheckType(eff.ImplicitTargetB), 1<<uint(i)) {
						if jumpGUID == 0 {
							continue
						}
						alreadyHit := false
						for _, hitGUID := range hitTargets {
							if hitGUID == jumpGUID {
								alreadyHit = true
								break
							}
						}
						if alreadyHit {
							continue
						}
						ownHits = append(ownHits, jumpGUID)
						hitTargets = append(hitTargets, jumpGUID)
					}
				}
			}
			if nearbyUnitTarget(chainTarget) && targetObjectTarget(eff.ImplicitTargetB) && eff.ImplicitTargetB != chainTarget {
				// Wire-only anchor (Spell.cpp:1558-1560): a wire-0
				// object second leg searches nothing instead of chaining
				// from the nearby pick or caster fallback in targetGUID.
				secondAnchor := target.UnitGUID
				for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, secondAnchor, uint32(modded-1), eff.ImplicitTargetB == spellImplicitTargetChainHealAlly, chainCheckType(eff.ImplicitTargetB), 1<<uint(i)) {
					if jumpGUID == 0 {
						continue
					}
					alreadyHit := false
					for _, hitGUID := range hitTargets {
						if hitGUID == jumpGUID {
							alreadyHit = true
							break
						}
					}
					if alreadyHit {
						continue
					}
					ownHits = append(ownHits, jumpGUID)
					hitTargets = append(hitTargets, jumpGUID)
				}
			}
			chainHitsByEffect[i] = ownHits
		}
		// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) runs per
		// leg, so a winning effect carrying one TARGET-object leg and one
		// NEARBY leg chains from both primaries (Spell.cpp:758-779 selects
		// TargetA and TargetB separately, each ending in its own chain arm
		// at :1173/:1575) — the winning block above searched only the first
		// eligible leg (A else B), and the non-winning loop skips the winner.
		// The second leg's jumps join the winner's shared list (chainHits)
		// and hitTargets deduped; a nearby second pick joins hitTargets
		// like the non-winning loop's pick, and a genuine scoped-pick
		// miss fails the cast (Spell.cpp:1111); an unknown miss or wire
		// victim chains nothing (no family-pick fallback; the object leg
		// anchors strictly on the wire target, never on a nearby pick).
		if jumps, _, _, winMask := chainSpellJumps(petModOwner, spell); jumps > 0 {
			if secondTarget, ok := winningSecondChainLeg(spell, winMask); ok {
				anchor := uint64(0)
				if targetObjectTarget(secondTarget) {
					anchor = target.UnitGUID
				} else {
					pick, status := s.server.creatureChainNearbyPick(ctx, motion, spell, spell.ID, winMask, secondTarget)
					if status == nearbyPickGenuineMiss {
						return true
					}
					if status == nearbyPickFound && pick != 0 {
						anchor = pick
						pickInList := false
						for _, guid := range hitTargets {
							if guid == pick {
								pickInList = true
								break
							}
						}
						if !pickInList {
							hitTargets = append(hitTargets, pick)
						}
					}
				}
				if anchor != 0 {
					for _, jumpGUID := range s.server.spellSearchChainTargetsForMotion(ctx, motion, spell, spell.ID, anchor, jumps, secondTarget == spellImplicitTargetChainHealAlly, chainCheckType(secondTarget), winMask) {
						if jumpGUID == 0 {
							continue
						}
						alreadyHit := false
						for _, hitGUID := range hitTargets {
							if hitGUID == jumpGUID {
								alreadyHit = true
								break
							}
						}
						if alreadyHit {
							continue
						}
						chainHits = append(chainHits, jumpGUID)
						hitTargets = append(hitTargets, jumpGUID)
					}
				}
			}
		}
	}
	// Per-effect chain lists for the legs below: the winning effect keeps
	// the shared list, every other chain effect takes its own search.
	chainHitsForEffect := func(ei int) []uint64 {
		if chainEffectMask&(1<<uint(ei)) != 0 {
			return chainHits
		}
		return chainHitsByEffect[ei]
	}
	// Spell::SelectImplicitChannelTargets (Spell.cpp:980-1032) for a pet
	// caster: TARGET_UNIT_CHANNEL_TARGET (77) adds the live channel's
	// object unit to the hit list, independent of the wire target — the
	// twin's leg (boss_ai.go). Runs after the chain leg above so no
	// rebuild drops it, and ahead of aura scaling and the verdicts below
	// so the channel target rolls its own verdict. petChannelHitGUID
	// carries it to the damage leg below: the wire leg there covers
	// targetGUID only and the area legs cover area-selected enemies only.
	var petChannelHitGUID uint64
	if !isChanneledSpell(spell) && spellHasUnitChannelTarget(spell) {
		if channelGUID, ok := s.server.creatureChannelUnitTarget(motion); ok {
			alreadyHit := false
			for _, guid := range hitTargets {
				if guid == channelGUID {
					alreadyHit = true
					break
				}
			}
			if !alreadyHit {
				hitTargets = append(hitTargets, channelGUID)
				petChannelHitGUID = channelGUID
			}
		}
	}
	// Spell::SelectSpellTargets (Spell.cpp:758-900) selects per effect, so a
	// TARGET-object effect (6/21/25/35/45/57/90/95) adds the wire unit primary
	// via SelectImplicitTargetObjectTargets (Spell.cpp:1558-1580) even when a
	// sibling effect is nearby: the object arm runs regardless of ChainTarget
	// (SelectImplicitChainTargets, Spell.cpp:1582, no-ops at ChainTarget 1
	// after the AddUnitTarget, and excludes the primary from its candidates
	// at higher ChainTarget). The nearby block above nils hitTargets and
	// replaces it with the picks, with no area-leg rescue on this path, so
	// a plain or chain TARGET-object primary was dropped from the GO packet,
	// the verdicts, and the per-hit legs below, which all iterate hitTargets.
	// The rejoin mirrors the twin port: a primary already in the list keeps
	// its place (it equals a pick), otherwise it joins ahead of the
	// aura-scaling arm and the verdict passes below and rolls like any
	// implicit target. A GO wire primary joins hitTargets the same way under the AddGOTarget arm
	// (Spell.cpp:2193), deduped (C++ merges the effect mask on a duplicate): it rides the
	// aura-scaling and verdict passes like a GO-nearby pick, which resolve no session or motion
	// for it, and lands in the GO packet.
	if (isEntryNearbySpell(spell) || isGONearbyEntrySpell(spell) || isHostileNearbySpell(spell) || isFriendlyNearbySpell(spell)) && spellHasTargetObjectEffect(spell) {
		anchor := target.UnitGUID
		if anchor != 0 && uint16(anchor>>48) != 0xF110 {
			primaryInList := false
			for _, guid := range hitTargets {
				if guid == anchor {
					primaryInList = true
					break
				}
			}
			if !primaryInList {
				hitTargets = append(hitTargets, anchor)
			}
		}
		if anchor != 0 && uint16(anchor>>48) == 0xF110 {
			goInList := false
			for _, guid := range hitTargets {
				if guid == anchor {
					goInList = true
					break
				}
			}
			if !goInList {
				hitTargets = append(hitTargets, anchor)
				noteGOEffectMask(anchor, wireGOMask)
			}
		}
	}
	// Spell::SelectImplicitCasterObjectTargets (Spell.cpp:1500-1556) for a
	// pet caster, the twin of the castCreatureSpellInternal arm:
	// caster-reference unit legs (1/27/92/94/96-103) join hitTargets so
	// the verdicts, the packet and the hitTargets-riding legs below see
	// them; the per-effect legs below take their own caster legs from
	// this map (the petObjectWireLeg pattern). Runs after the nearby
	// replacement and the TARGET-object rejoin above so no rebuild drops
	// it, and ahead of the aura-scaling arm below. Deduped against
	// hitTargets (AddUnitTarget, Spell.cpp:2152).
	petCasterObjectTargets := s.server.creatureCasterObjectTargets(motion, spell)
	for i := range spell.Effects {
		for _, casterGUID := range petCasterObjectTargets[i] {
			inList := false
			for _, guid := range hitTargets {
				if guid == casterGUID {
					inList = true
					break
				}
			}
			if !inList {
				hitTargets = append(hitTargets, casterGUID)
			}
		}
	}
	// Spell::prepare aura-scaling arm (Spell.cpp:3040-3056) + the AddUnitTarget
	// min-level arm (Spell.cpp:2115-2150) + the SelectTargets removal leg
	// (Spell.cpp:807-830) for a pet caster. The fill arm gates on
	// IsControlledByPlayer(), which holds on this path: the pet path serves
	// player-owned pets only (driven by the owner session), mirroring the
	// minion leg (Unit.cpp:6056). The cast row is the pristine DBC row, so
	// the basepoint-equality gate is exact via spellAuraScaleMask(spell,
	// spell, true). Triggered pet casts model TRIGGERED_FULL_MASK
	// (0x0007FFFF, SpellDefines.h:153), which carries
	// TRIGGERED_IGNORE_AURA_SCALING (0x10), so the arm is skipped for
	// triggered casts. Targets failing the min-level check drop out of the
	// hit list ahead of the GO packet (SelectSpellTargets at Spell.cpp:3410
	// precedes SendSpellGo at 4338); when none remain the cast fails with
	// SPELL_FAILED_LOWLEVEL (807-830) — silent here, the AI path has no
	// client to report to. The downrank map feeds the aura application below
	// (PreprocessSpellHit scaleAura, Spell.cpp:2780-2795).
	var petAuraScaleDownranks map[uint64]wotlk.Spell
	if !triggered && s.server != nil && s.server.Data != nil {
		if mask := spellAuraScaleMask(spell, spell, true); mask != 0 {
			var failed bool
			hitTargets, petAuraScaleDownranks, failed = s.applyPetAuraScaling(ctx, spell, motion.GUID, mask, hitTargets)
			if failed {
				return true
			}
			// Chain jumps dropped by the min-level arm above leave chainHits too.
			if len(chainHits) > 0 || len(chainHitsByEffect) > 0 {
				kept := make(map[uint64]struct{}, len(hitTargets))
				for _, guid := range hitTargets {
					kept[guid] = struct{}{}
				}
				pruned := chainHits[:0]
				for _, guid := range chainHits {
					if _, ok := kept[guid]; ok {
						pruned = append(pruned, guid)
					}
				}
				chainHits = pruned
				for ei, jumps := range chainHitsByEffect {
					keptJumps := jumps[:0]
					for _, guid := range jumps {
						if _, ok := kept[guid]; ok {
							keptJumps = append(keptJumps, guid)
						}
					}
					chainHitsByEffect[ei] = keptJumps
				}
			}
		}
	}
	// Spell::SelectSpellTargets dest-family arms (Spell.cpp:3410) for a pet
	// caster: the same server-side destination resolution the wild-creature
	// path bridges (resolveCreatureSpellDestination) — C++ runs the full
	// SelectSpellTargets for pet casts too, seeding m_targets at the caster
	// (CheckDst, Spell.cpp:6523) and writing it into SendSpellGo
	// (Spell.cpp:4338). The implicit arms overwrite any client-supplied
	// destination, so the resolved position replaces it.
	// Spell::SelectSpellTargets dest-family arms (Spell.cpp:3410) for a pet
	// caster: the same server-side destination resolution the wild-creature
	// path bridges (resolveCreatureSpellDestination), computed above ahead
	// of the CheckCast gates — C++ runs the full SelectSpellTargets for
	// pet casts too, seeding m_targets at the caster (CheckDst,
	// Spell.cpp:6523) and writing it into SendSpellGo (Spell.cpp:4338).
	// The implicit arms overwrite any client-supplied destination, so the
	// resolved position replaces it.
	if hasDest {
		target.Flags |= protocol.SpellTargetFlagDestLocation
		target.Destination = protocol.SpellTargetLocation{X: dx, Y: dy, Z: dz}
	}
	// Spell::AddUnitTarget reflect arm (Spell.cpp:2152, 2174-2188) for a
	// pet caster: a victim whose reflect roll succeeds becomes a REFLECT
	// miss and the spell returns to the pet (PreprocessTarget /
	// DoEffectOnLaunchTarget, Spell.cpp:2350, 7740-7743 — the pet is the
	// return trip's _spellHitTarget). Runs ahead of SendSpellGo like C++
	// (AddUnitTarget precedes 4338). Each reflected target produces its
	// own return trip on the pet. The ProcReflectDelayed arm
	// (Spell.cpp:2181) fires the reflector's taken-side procs at missile
	// arrival — a creature reflector runs the creature proc loop
	// (procCreatureReflectTakenAuraTriggers) on the same timer.
	// SpellHitResult immune head (Object.cpp:2617-2627) for a pet
	// caster: the server creature-caster immune verdict, which precedes
	// evade and reflect in C++ order, so an immune target never rolls
	// (or consumes) a reflect aura and reports IMMUNE, not REFLECT or
	// EVADE. Runs ahead of the reflect pass below, like the
	// castCreatureSpellInternal twin (boss_ai.go).
	immuneSet := map[uint64]bool{}
	for _, guid := range hitTargets {
		if guid == 0 {
			continue
		}
		if s.server.serverCreatureSpellImmuneVerdict(ctx, motion, spell, guid) {
			immuneSet[guid] = true
		}
	}
	reflectedSet := map[uint64]bool{}
	evadedSet := map[uint64]bool{}
	type petReflectTrip struct {
		victimGUID uint64
		status     uint8
	}
	var reflectTrips []petReflectTrip
	for _, guid := range hitTargets {
		if guid == 0 || reflectedSet[guid] || immuneSet[guid] {
			continue
		}
		reflected, evaded, status := s.petSpellReflectVerdict(ctx, motion, spell, guid)
		if evaded {
			evadedSet[guid] = true
			continue
		}
		if reflected {
			reflectedSet[guid] = true
			reflectTrips = append(reflectTrips, petReflectTrip{victimGUID: guid, status: status})
		}
	}
	var missStatus []protocol.SpellMissStatus
	// Spell::AddUnitTarget (Spell.cpp:2152) rolls the hit result BEFORE
	// SendSpellGo, so the GO packet's miss list carries magic misses too:
	// the verdict pass below runs the same roll the funnel used to run
	// after the packet, and a verdict-missed target rides MissStatus,
	// never packetHits. Reflected/evaded/immune targets keep their own
	// entries and the pet itself never rolls (return trips take no
	// miss roll).
	petMissVerdicts := make(map[uint64]uint8, len(hitTargets))
	for _, guid := range hitTargets {
		if reflectedSet[guid] || evadedSet[guid] {
			continue
		}
		if immuneSet[guid] {
			petMissVerdicts[guid] = protocol.SpellMissImmune
			continue
		}
		if guid == motion.GUID {
			continue
		}
		if tgt, ok := s.getCombatTarget(ctx, guid); ok {
			verdict := s.petSpellMissVerdict(ctx, motion, tgt, spell.ID)
			// IMMUNE2 upgrade (Spell.cpp:2108-2112, 4491-4492):
			// a target that survived the table but is immune to
			// every effect reports IMMUNE2 in the GO miss list, like
			// the castCreatureSpellInternal twin (boss_ai.go). It
			// joins immuneSet, so the effect legs below skip it
			// (EffectMask == 0 applies nothing); the reflect pass
			// already ran, so a reflecting IMMUNE2 target still
			// reports REFLECT, matching the creature path.
			if verdict == protocol.SpellMissNone && s.server.serverCreatureFullyEffectImmuneVerdict(ctx, motion, spell, guid) {
				verdict = protocol.SpellMissImmune2
				immuneSet[guid] = true
			}
			petMissVerdicts[guid] = verdict
		}
	}
	// Spell::PreprocessSpellHit NON_ATTACKABLE recheck (Spell.cpp:2740-2741)
	// for a delayed pet spell: a clean target carrying the flag misses as
	// EVADE unless its charmer/owner is the pet. It joins evadedSet, so the
	// GO miss list appended below, the assist/strip loops and every effect
	// leg skip it. Self, reflected, evaded, immune and miss-verdict targets
	// never reach PreprocessSpellHit in C++ (null _spellHitTarget), so they
	// are excluded here, matching the creature-path twin.
	if spell.Speed > 0 {
		for _, guid := range hitTargets {
			if guid == 0 || guid == motion.GUID || reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || petMissVerdicts[guid] != protocol.SpellMissNone {
				continue
			}
			if s.server.serverSpellNonAttackableEvade(motion.Map, motion.InstanceID, motion.GUID, spell, guid) {
				evadedSet[guid] = true
			}
		}
	}
	// Spell::SendSpellGo (Spell.cpp:4494-4507): only MISS_NONE targets ride
	// HitTargets — reflected victims and the return-trip caster report
	// through MissStatus (REFLECT + ReflectStatus), never as hits.
	packetHits := make([]uint64, 0, len(hitTargets))
	for _, guid := range hitTargets {
		if reflectedSet[guid] || evadedSet[guid] {
			continue
		}
		if verdict := petMissVerdicts[guid]; verdict != protocol.SpellMissNone {
			missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: verdict})
			continue
		}
		packetHits = append(packetHits, guid)
	}
	for guid := range evadedSet {
		missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: protocol.SpellMissEvade})
	}
	for _, trip := range reflectTrips {
		missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: trip.victimGUID, Reason: protocol.SpellMissReflect, ReflectStatus: trip.status})
		// ProcReflectDelayed (Spell.cpp:2181) fires the reflector's
		// taken-side auras at outbound-missile arrival — for a creature
		// reflector the same event runs the creature proc loop
		// (procCreatureReflectTakenAuraTriggers); the charge was already
		// spent at roll time (petSpellReflectVerdict, the synchronous
		// path's arrival equivalent), so the timer fires the proc only.
		reflectorGUID := trip.victimGUID
		// ProcReflectDelayed fires at the target's TimeDelay
		// (Spell.cpp:2181), measured from the caster — the pet, not its
		// owner (the player helper measures from s.player and returns 0
		// for the owner).
		delayMs := s.petSpellTargetTimeDelayMs(ctx, spell, motion, trip.victimGUID)
		// The creature key resolves now, while the cast ctx is live; the
		// motion itself resolves at fire time (a despawned reflector's
		// event dies with it).
		var reflectCreatureKey creatureAuraKey
		if tgt, ok := s.getCombatTarget(ctx, reflectorGUID); ok {
			reflectCreatureKey = creatureAuraKeyForTarget(tgt)
		}
		time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
			if s.server == nil {
				return
			}
			// ProcReflectDelayed::Execute (Spell.cpp:2077-2078): the arrival
			// proc is skipped when the original caster no longer resolves
			// (ObjectAccessor::GetUnit null arm) — a despawned pet's event
			// dies with it.
			if s.server.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID) == nil {
				return
			}
			if rsess := s.server.findSessionByGUID(reflectorGUID); rsess != nil {
				rsess.procSpellReflectTakenAuraTriggers(context.Background(), motion.GUID, spell, triggered)
				return
			}
			if reflectCreatureKey.GUID != 0 {
				if rm := s.server.findCreatureMotion(reflectCreatureKey.Map, reflectCreatureKey.InstanceID, reflectorGUID); rm != nil {
					s.server.procCreatureReflectTakenAuraTriggers(context.Background(), rm, motion.GUID, spell, triggered)
				}
			}
		})
	}
	// Spell::PreprocessTarget (Spell.cpp:2350) and DoSpellHitOnUnit
	// (Spell.cpp:7740-7743): a non-NONE ReflectResult nulls _spellHitTarget,
	// so no unit resolves and the caster takes nothing — the reflector's
	// entry rides MissStatus in the GO packet, but no effect leg runs for
	// it. Only clean (NONE) reflects retarget the return trip to the pet.
	reflectNulled := make(map[uint64]bool, len(reflectTrips))
	for _, trip := range reflectTrips {
		if trip.status != protocol.SpellMissNone {
			reflectNulled[trip.victimGUID] = true
		}
	}
	// resolveReflectTarget maps a reflected victim to the pet for the
	// effect legs below — the return trip's _spellHitTarget is the caster
	// (Spell.cpp:2350, 7740-7743), so damage, heal, dispel, aura and
	// trigger effects all land on the pet instead of the reflector. A
	// nulled victim (non-NONE ReflectResult) resolves to 0 and every
	// effect leg below skips it.
	resolveReflectTarget := func(guid uint64) uint64 {
		if reflectNulled[guid] || evadedSet[guid] {
			return 0
		}
		if reflectedSet[guid] {
			return motion.GUID
		}
		return guid
	}
	// Spell::TargetInfo::PreprocessTarget (Spell.cpp:2347-2351) and
	// DoTargetSpellHit (Spell.cpp:2405): a miss (MISS/RESIST/DEFLECT/
	// DODGE/PARRY/BLOCK, like IMMUNE/IMMUNE2) nulls _spellHitTarget, so
	// no HIT_TARGET effect leg runs for it — heal, trigger, dispel,
	// dispel-mechanic, insta-kill and aura alike. Reflected targets
	// carry no miss verdict (the verdict pass skips them), so clean
	// reflects still retarget their legs to the pet above; a target
	// with no verdict entry (self, unknown) is a hit, as before.
	missedTarget := func(guid uint64) bool {
		return petMissVerdicts[guid] != protocol.SpellMissNone
	}
	// Cast-time pet casts send SMSG_SPELL_START and defer on the L8
	// queue ahead of this arm, so no deferral applies here — this is
	// the post-GO channel stamp.
	// Spell::handle_immediate channel-state arm (Spell.cpp:3569-3596),
	// the pet twin of the castCreatureSpellInternal stamp: SendChannelStart
	// precedes HandleLaunchPhase, so the stamp lands here, ahead of the
	// launch arms below — a 76/106 spell triggered by this channel spell
	// resolves against it. Channeled spells carry no cast time, so the
	// L8 deferral stamps no CastingUntil for them; the window is the
	// DBC duration from this cast alone; the channel
	// object is the caster when the cast has a destination, else the
	// explicit unit target (self when none was supplied).
	if isChanneledSpell(spell) && s.server != nil && s.server.Data != nil {
		if dur, ok, derr := s.server.Data.SpellDuration(spell.DurationIndex, 1); derr == nil && ok && dur > 0 {
			channelObj := target.UnitGUID
			if channelObj == 0 {
				channelObj = targetGUID
			}
			if hasDest {
				channelObj = motion.GUID
			}
			channelUntil := time.Now().Add(time.Duration(dur) * time.Millisecond)
			stampCreatureChannel(motion, spell.ID, channelObj, hasDest, dx, dy, dz, channelUntil)
			// Spell::handle_immediate channel arms (Spell.cpp:3569-3596),
			// the pet twin of the castCreatureSpellInternal stamp
			// (boss_ai.go): a channeled cast holds UNIT_STATE_CASTING
			// (Unit.cpp:3107, CURRENT_CHANNELED_SPELL arm, unconditional)
			// for the channel duration on top of the cast time — the
			// cast-time stamp above covers only the cast time, and
			// most pet channels are instant-cast, so without this
			// extension CastingUntil expires at GO and every
			// CastingUntil-only reader (UNIT_STATE_CASTING query,
			// victim-side casting gates, chase casting pause)
			// misreads a channeling pet as not casting. The stamp
			// lands here, at the post-GO channel stamp, so the cast
			// time already elapsed under the deferral; channelUntil
			// is the DBC duration from fire time, the deferredFire
			// arm of the twin. The instant-cast channel takes no
			// cast-time stamp, so CastingMoveAllowed refreshes here
			// too, or the bool would go stale from a prior cast.
			if channelUntil.After(motion.CastingUntil) {
				motion.CastingUntil = channelUntil
			}
			motion.CastingMoveAllowed = spellIsMoveAllowedChannel(spell)
			motion.ChannelStartAt = time.Now()
		}
	}
	// SpellScript OnObjectAreaTargetSelect (Spell.cpp:1227) for a pet
	// caster: the creature-path twin (boss_ai.go:3231) — the hook fires
	// per selecting effect ahead of the launch arms, so the rewritten
	// lists are what every effect arm below sees. Gated inside
	// fireSpellTargetSelects on a registered hook: nil when none is
	// registered, so the arms keep the flat lists untouched and the
	// petConePart.filtered map stays nil.
	if filtered := s.server.fireSpellTargetSelects(ctx, motion, spell.ID, s.server.luaCreatureSpellObject(motion, spell.ID, targetGUID), spell, hitTargets, petConePart); len(filtered) > 0 {
		petConePart.filtered = filtered
	}
	// Spell::HandleLaunchPhase (Spell.cpp:3465, ahead of SendSpellGo at
	// 3468) for a pet caster: the LAUNCH arms, placed ahead of the GO
	// packet like the inline pre-pass (creaturemotion.go) — the twin
	// runs them after its packet, but C++ launches before GO, and the
	// verdicts above are all computed pre-packet, so the pre-packet
	// position is available here. Interrupt 68 (LAUNCH_TARGET,
	// SpellEffects.cpp:3511) + charge 96 (LAUNCH_TARGET movement; its
	// HIT attack leg is player-caster-only) + charge-dest 149 (LAUNCH,
	// :4528) + jump 41 (LAUNCH_TARGET, :1159) + jump-dest 42 (LAUNCH,
	// :1179) ride their twins. The reflected map mirrors the inline
	// launch map: reflectedSet keys at None, trip statuses overriding
	// — a clean reflect retargets charge to the pet, a bounced reflect
	// skips, and interrupt skips every reflected target (its twin
	// never retargets: pet/creature victims carry no in-flight
	// casts). Previously a pet-cast spell carrying any of these
	// effects interrupted, charged or moved nothing server-side
	// (non-pet creature casts ride the twin).
	launchReflected := make(map[uint64]uint8, len(reflectedSet))
	for guid := range reflectedSet {
		launchReflected[guid] = protocol.SpellMissNone
	}
	for _, trip := range reflectTrips {
		launchReflected[trip.victimGUID] = trip.status
	}
	for i := range spell.Effects {
		switch spell.Effects[i].Effect {
		case spellEffectInterruptCast:
			s.server.creatureEffectInterruptCast(ctx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
		case spellEffectCharge:
			s.server.creatureEffectCharge(ctx, motion, spell, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
		case spellEffectChargeDest:
			s.server.creatureEffectChargeDest(ctx, motion, hasDest, dx, dy, dz)
		case spellEffectJump:
			s.server.creatureEffectJump(ctx, motion, spell, i, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
		case spellEffectJumpDest:
			s.server.creatureEffectJumpDest(ctx, motion, spell, i, hasDest, dx, dy, dz)
		case spellEffectApplyAura:
			// spell_warl_seduction::HandleDummy
			// (spell_warlock.cpp:1125-1135): the EFFECT_0 APPLY_AURA
			// OnEffectLaunchTarget arm — the succubus is a pet, so its
			// casts ride this twin, not castCreatureSpellInternal; the
			// creature-path twin sits in the boss_ai.go LAUNCH
			// pre-pass. DORMANT until Spell.dbc ships the 6358 record.
			if spell.ID == 6358 && i == 0 {
				s.server.creatureEffectSeduction(ctx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
	}
	stamp := gameTimeMS()
	castFlags := uint32(spellCastFlagGo)
	if triggered && castCount == 0 {
		castFlags |= spellCastFlagPending
	}
	if spell.StartRecoveryTime == 0 {
		castFlags |= protocol.SpellCastFlagNoGCD
	}
	var power *uint32
	if hasRemainingPower {
		castFlags |= protocol.SpellCastFlagPowerLeftSelf
		power = &remainingPower
	}
	// Spell::IsNeedSendToClient (Spell.cpp:7543-7547), the twin of the
	// creature path (boss_ai.go): a triggered cast with no visual, not
	// channeled, and no speed sends no GO packet — non-triggered casts
	// always send (the final || term: !triggeredByAuraSpell &&
	// !IsTriggered, and Go's triggered covers both aura-triggered and
	// directly-triggered casts). Previously the pet path sent the packet
	// unconditionally, so an invisible triggered pet spell announced a
	// cast the client never sees in C++. The skip covers both writes
	// (owner + nearby broadcast, the two halves of C++ SendSpellGo); the
	// rest of _cast still runs below — cooldown, spell_linked, procs —
	// like the twin.
	if !triggered || spell.SpellVisual[0] != 0 || spell.SpellVisual[1] != 0 || isChanneledSpell(spell) || spell.Speed > 0 {
		// Per-effect GO mask (Spell.cpp:2193, :4512), pet-path twin of the
		// player-path filter.
		packetHits = s.server.filterGOPacketTargetsByEffectMaskWithMasks(ctx, motion.Map, motion.InstanceID, spell, target, packetHits, goEffectMasks)
		// The client pet target's source flag is the packet flag, but C++
		// writes the GO packet from m_targets after InitExplicitTargets
		// (RemoveSrc, Spell.cpp:726) and the TARGET_SRC_CASTER arm
		// (Spell.cpp:931) — the same final-HasSrc rule the session
		// resolver applies to its returned target. Applied to the GO
		// copy only, so the cast's own target struct keeps the packet
		// flag the traj arm already consumed.
		// Spell::SendSpellGo (Spell.cpp:4369-4373): the missile-trajectory
		// block carries Pitch = the client-supplied elevation and
		// TravelTime = m_delayMoment — the pet twin of the player path's
		// goExtras arm (spells.go:14297). The nearby broadcast carries
		// the same block: SendSpellGo writes one packet per observer.
		var petGoExtras protocol.SpellGoTrailerExtras
		if target.TrajSpeed != 0 {
			castFlags |= protocol.SpellCastFlagAdjustMissile
			petGoExtras.Trajectory = &protocol.SpellGoMissileTrajectory{
				Pitch:      target.TrajElevation,
				TravelTime: uint32(s.petDelayMomentMs(ctx, spell, motion, target, hitTargets)),
			}
		}
		goTarget := finalizeSessionSrcTarget(spell, spellGoPacketTarget(spell, target), target.Flags&protocol.SpellTargetFlagSourceLocation != 0, motion.X, motion.Y, motion.Z)
		goPacket := protocol.BuildSpellGoWithPower(motion.GUID, motion.GUID, castCount, spell.ID, castFlags, stamp, packetHits, missStatus, goTarget, power, petGoExtras)
		if err := s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPacket, true); err != nil {
			return false
		}
		nearbyPacket := protocol.BuildSpellGoWithPower(motion.GUID, motion.GUID, castCount, spell.ID, castFlags&^protocol.SpellCastFlagPowerLeftSelf, stamp, packetHits, missStatus, goTarget, nil, petGoExtras)
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELL_GO), nearbyPacket, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, s)
		// Twin of the boss_ai.go arm: Spell::handle_immediate
		// (Spell.cpp:3493) sends MSG_CHANNEL_START after SendSpellGo
		// (:3468) for channeled casts. Unlike SMSG_SPELL_START, this
		// packet has no client-sent equivalent, so the pet START
		// exemption does not extend to it: observers learn of a pet
		// channel only from this broadcast.
		if isChanneledSpell(spell) && s.server != nil && s.server.Data != nil {
			if dur, ok, derr := s.server.Data.SpellDuration(spell.DurationIndex, 1); derr == nil && ok && (dur > 0 || dur == -1) {
				channelPkt := protocol.BuildChannelStart(motion.GUID, spell.ID, uint32(dur))
				_ = s.write(uint16(protocol.OpcodeMSG_CHANNEL_START), channelPkt, true)
				s.server.broadcastToVisibleSet(uint16(protocol.OpcodeMSG_CHANNEL_START), channelPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, s)
			}
		}
	}
	// spell_gen_dungeon_credit AfterHit (spell_generic.cpp:1553-1580),
	// pet-path twin of the creature funnels: once per cast, on the
	// first live hit — the single call is the _handled latch. The
	// reflected map mirrors the launch map (reflectedSet keys at None,
	// trip statuses overriding); placed outside the packet if above so
	// an invisible triggered cast still credits.
	// Spell::_cast (Spell.cpp:3473-3500): the delayed-vs-immediate branch.
	// (Speed > 0 && !channeled) takes the delayed path — the missile flies
	// and handle_delayed runs the HIT phase at arrival — so the effect
	// section below runs as runPetEffects, now or at the GetDelayMoment
	// (Spell.cpp:2167-2168) arrival tick. The _cast tail after it
	// (cooldown, spell_linked, modOwner, cast-phase procs) runs at cast
	// time on both branches, like the player twin.
	runPetEffects := func(effCtx context.Context, firstWave bool) {
		// spell_gen_dungeon_credit AfterHit carries a _handled once-per-cast
		// latch (spell_generic.cpp:1553-1580): the credit fires on the first
		// delayed tick only, not once per wave.
		if firstWave {
			s.server.maybeCreditDungeonEncounterSpellCast(effCtx, motion, spell.ID, hitTargets, launchReflected, evadedSet, immuneSet, petMissVerdicts)
		}
		// Spell::EffectActivateObject (SpellEffects.cpp:3938) +
		// EffectGameObjectDamage (:5424) + EffectGameObjectRepair (:5439) +
		// EffectGameObjectSetDestructionState (:5450) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// the GO arms over the GO GUIDs in hitTargets (the nearby-entry pick
		// plus the GO-area/cone legs above join hitTargets ahead of dispatch;
		// a wire GO GUID rides the same filter). Unit GUIDs in hitTargets
		// take no leg in the twins. None of the four gates on a player caster
		// in C++ — unlike open-lock 33, which returns on a non-player caster
		// (SpellEffects.cpp:1953-1957) and stays out on this path.
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectActivateObject:
				s.server.creatureEffectActivateObjectMasked(effCtx, motion, target, spell.Effects[i], i, hitTargets, goEffectMasks)
			case spellEffectGameObjectDamage:
				s.server.creatureEffectGameObjectDamageMasked(effCtx, motion, spell, spell.ID, target, spell.Effects[i], i, hitTargets, goEffectMasks)
			case spellEffectGameObjectRepair:
				s.server.creatureEffectGameObjectRepairMasked(effCtx, motion, spell, spell.ID, target, spell.Effects[i], i, hitTargets, goEffectMasks)
			case spellEffectGameObjectSetDestructionState:
				s.server.creatureEffectGameObjectSetDestructionStateMasked(effCtx, motion, target, spell.Effects[i], i, hitTargets, goEffectMasks)
			}
		}
		// Per-target waves (Spell::handle_delayed, Spell.cpp:3651-3655):
		// _handle_immediate_phase runs on the FIRST delayed tick only,
		// ahead of that tick's target recheck — so the HANDLE_HIT dest
		// legs below (summon/transmitted, once per cast) fire on wave 1
		// and never repeat on later waves.
		if firstWave {
			// Spell::EffectSummonType (SpellEffects.cpp:2194) + EffectSummonObject
			// (:4215) + EffectSummonObjectWild (:3552) + EffectTransmitted (:4927)
			// on the pet path, same dispatch-ahead-of-damage position as the
			// inline block: all four are SPELL_EFFECT_HANDLE_HIT arms, once per
			// cast on the caster, not per hit target (the summon-type helper
			// itself keeps only the 28 effect). Previously a pet-cast spell
			// carrying any of these effects summoned or transmitted nothing
			// server-side (non-pet creature casts ride the twin).
			for i := range spell.Effects {
				switch spell.Effects[i].Effect {
				case spellEffectTransmitted:
					s.server.creatureEffectTransmitted(effCtx, motion, creatureEffectDestTarget(target, motion, i, destSnapshots), spell, spell.Effects[i])
				}
			}
			s.server.creatureEffectSummonType(effCtx, motion, spell, destSnapshots)
			// Spell::EffectSummonPet (SpellEffects.cpp:3017) on the pet path,
			// same dispatch-ahead-of-damage position as the summon-type block:
			// the HIT arm, once per cast on the caster — a pet caster is never
			// a player, so C++ always takes the ownerless SummonGuardian leg
			// (properties 67) via the shared helper; the totem owner-player leg
			// stays out inside it. Previously a pet-cast spell carrying effect
			// 56 summoned nothing server-side.
			s.server.creatureEffectSummonPet(effCtx, motion, spell, hasDest, dx, dy, dz)
			for i := range spell.Effects {
				switch spell.Effects[i].Effect {
				case spellEffectSummonObjectSlot1, spellEffectSummonObjectSlot2, spellEffectSummonObjectSlot3, spellEffectSummonObjectSlot4:
					s.server.creatureEffectSummonObject(effCtx, motion, spell, spell.Effects[i], i, hasDest, destSnapshots)
				case spellEffectSummonObjectWild:
					s.server.creatureEffectSummonObjectWild(effCtx, motion, spell, spell.Effects[i], i, hasDest, destSnapshots)
				}
			}
		}
		// Spell::EffectCreateTamedPet (SpellEffects.cpp:5362) on the pet
		// path, same dispatch-ahead-of-damage position as the summon-type
		// block: the HIT_TARGET arm, once per hit target — the unit target
		// must be a hunter player with no current pet, and the pet is
		// created from the effect's MiscValue entry at the target's level
		// (Unit::CreateTamedPetFrom, Unit.cpp:11103, takes the target's
		// level). Delegation goes to the TARGET's session, not the caster's
		// owner session: handleCreateTamedPet gates on target == session
		// player, so routing through the owner session would fail every
		// real case (the owner already holds the casting pet) and could
		// never reach another hunter target. Missed, evaded, immune and
		// reflected targets take no leg — a reflected tame retargets to
		// the casting pet, which fails the player gate in C++ anyway.
		// Previously a pet-cast spell carrying effect 153 created nothing
		// server-side.
		for i := range spell.Effects {
			if spell.Effects[i].Effect != spellEffectCreateTamedPet {
				continue
			}
			for _, guid := range bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart) {
				if guid == 0 || immuneSet[guid] || evadedSet[guid] || reflectedSet[guid] || missedTarget(guid) {
					continue
				}
				if ts := s.server.findSessionByGUID(guid); ts != nil {
					ts.handleCreateTamedPet(effCtx, spell.ID, guid, spell.Effects[i])
				}
			}
		}
		// Spell::EffectPersistentAreaAura (SpellEffects.cpp:1738) on the
		// pet path, same dispatch-ahead-of-damage position as the twin and
		// inline blocks: the HIT arm, once per cast — the helper itself
		// keeps only the last 27 effect, matching C++'s early return on
		// earlier ones. Previously a pet-cast spell carrying effect 27
		// spawned no dynobj server-side (non-pet creature casts ride the
		// twin). The center reads back out of the resolved destination
		// above (caster position when the spell carries no dest-family
		// target, like the twin).
		// The DynObj centers on the 27 effect's own m_destTargets slot
		// (Spell.cpp:789, 5159), not the spell-final destination: a
		// dest-family effect after the 27 effect must not move it.
		// Per-target waves (Spell::handle_delayed, Spell.cpp:3651-3655):
		// _handle_immediate_phase runs on the first delayed tick only, so
		// this HIT arm fires on wave 1, not once per wave.
		if firstWave {
			dynHasDest, dynX, dynY, dynZ := persistentAreaAuraDest(spell, destSnapshots)
			s.server.creatureEffectPersistentAreaAura(effCtx, motion, spell, dynHasDest, dynX, dynY, dynZ)
		}

		// Spell::EffectTriggerMissileSpell (SpellEffects.cpp:996) on the pet
		// path, same dispatch-ahead-of-damage position as the twin and
		// inline blocks: the HIT_TARGET per-target leg fires only when the
		// triggered spell needs to be triggered by the caster, over
		// hitTargets (wire + area + chain + GO picks, like the twin's list);
		// the once-per-cast HIT leg fires unless the triggered spell needs
		// the caster AND the effect provides a unit target. Both legs cast
		// natively via executePetSpellWithOptions — a twin call would switch
		// the triggered spell's execution path. The self-trigger guard
		// matches the trigger-spell arm. The 148 with-value base-point
		// override patches the local triggered-spell copy (Data.Spell
		// builds a fresh Spell per lookup, like the twin's WithBasePoints
		// variant, so no pet WithBasePoints entry point is needed): flat
		// effects take the value, rolled effects take value-1 so the nested
		// CalcValue re-roll lands on it. The explicit-dest leg rides the
		// recursion's internal dest resolution for dest-family triggered
		// spells, and the caster-unit leg is the launchTarget fallback
		// below. Previously a pet-cast spell carrying effect 32/148
		// triggered nothing server-side.
		for i := range spell.Effects {
			effect := spell.Effects[i]
			if effect.Effect != spellEffectTriggerMissile && effect.Effect != spellEffectTriggerMissileWithValue {
				continue
			}
			if effect.TriggerSpell == 0 || effect.TriggerSpell == spell.ID {
				continue
			}
			triggered, found, err := s.server.Data.Spell(effect.TriggerSpell)
			if err != nil || !found {
				continue
			}
			needsCaster := spellNeedsToBeTriggeredByCaster(triggered, spell)
			castTriggered := func(triggerTarget protocol.SpellTargetData) {
				if effect.Effect == spellEffectTriggerMissileWithValue {
					damage := effect.CalcValueForLevel(spell, uint32(motion.Level))
					for j, bp := range []int32{damage, damage, damage} {
						if j < len(triggered.Effects) {
							if triggered.Effects[j].DieSides == 0 {
								triggered.Effects[j].BasePoints = bp
							} else {
								triggered.Effects[j].BasePoints = bp - 1
							}
						}
					}
				}
				s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
			}
			if needsCaster {
				for _, guid := range bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart) {
					if rt := resolveReflectTarget(guid); rt != 0 && !immuneSet[guid] && !missedTarget(guid) {
						triggerTarget := target
						triggerTarget.UnitGUID = rt
						castTriggered(triggerTarget)
					}
				}
			}
			if needsCaster && spellEffectProvidedTargetMask(effect)&targetFlagUnitMask != 0 {
				continue
			}
			// The once-per-cast HIT leg (SpellEffects.cpp:1024): the
			// per-target leg above fires per due target; this one fires
			// once, on the first delayed tick (_handle_immediate_phase,
			// Spell.cpp:3651-3655).
			if firstWave {
				launchTarget := target
				if launchTarget.UnitGUID == 0 {
					launchTarget.UnitGUID = motion.GUID
				}
				castTriggered(launchTarget)
			}
		}
		// Spell::EffectTriggerRitualOfSummoning (SpellEffects.cpp:1106) on the pet
		// path, same dispatch-ahead-of-damage position as the twin and inline
		// blocks: the HIT arm, once per cast — finish() the parent spell, then
		// cast the effect's TriggerSpell non-triggered with no target. Go has
		// no in-flight pet spell object to finish (pet casts resolve
		// instantly), and the zero target is the null-target stand-in: a
		// UnitGUID of 0 defaults to the caster with explicitUnitTarget false,
		// so the explicit-target gates are skipped, per the player path's
		// effect-initiated-cast convention (handleEffectTriggerRitualOfSummoning).
		// The cast rides the pet path natively — a twin call would switch the
		// triggered spell's execution path, like the trigger-missile arm
		// above. The self-trigger guard matches the trigger-spell arms.
		// Previously a pet-cast spell carrying effect 151 triggered nothing
		// server-side.
		// Per-target waves (Spell::handle_delayed, Spell.cpp:3651-3655):
		// _handle_immediate_phase runs on the first delayed tick only, so
		// this HIT arm fires on wave 1, not once per wave.
		if firstWave {
			for i := range spell.Effects {
				effect := spell.Effects[i]
				if effect.Effect != spellEffectTriggerRitualOfSummoning {
					continue
				}
				if effect.TriggerSpell == 0 || effect.TriggerSpell == spell.ID {
					continue
				}
				triggered, found, err := s.server.Data.Spell(effect.TriggerSpell)
				if err != nil || !found {
					continue
				}
				s.executePetSpellWithOptions(effCtx, motion, triggered, 0, protocol.SpellTargetData{}, false)
			}
		}
		// Spell::EffectForceCast (SpellEffects.cpp:1048) on the pet path,
		// same dispatch-ahead-of-damage position as the twin and inline
		// blocks: the HIT_TARGET arm, one force-cast per hit target — the
		// hit TARGET casts the triggered spell on the pet (unitTarget->
		// CastSpell(m_caster, ...)), via the twin, which carries the 140
		// damage specials, the 72298 self-cast, the 141 base-point
		// override and the 52463/52349 self-cast legs. The reflected map
		// mirrors the insta-kill arm below (trips only: every reflected
		// GUID rides a trip, so the map covers reflectedSet). A pet target
		// rides the twin's creature-motion leg (castCreatureSpellInternal)
		// — the same routing a wild caster force-casting a pet takes;
		// re-routing a forced pet cast onto the pet path is out of this
		// strip's scope. Previously a pet-cast spell carrying effect
		// 140/141/160 force-cast nothing server-side.
		forceReflected := make(map[uint64]uint8, len(reflectTrips))
		for _, trip := range reflectTrips {
			forceReflected[trip.victimGUID] = trip.status
		}
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectForceCast, spellEffectForceCastWithValue, spellEffectForceCast2:
				s.server.creatureEffectForceCast(effCtx, motion, spell, spell.ID, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), forceReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// Spell::EffectThreat (SpellEffects.cpp:3470) + EffectTaunt (:3131) +
		// EffectTeleportUnits (:1199) + EffectKnockBack (:4552) +
		// EffectResurrect (:4270) + EffectResurrectNew (:246) + EffectLeap
		// (:4334) + EffectTeleUnitsFaceCaster (:2618) + EffectPullTowards
		// (:4667) + EffectPullTowardsDest (:4697) + EffectDistract (:2547)
		// + EffectSanctuary (:3757) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// all twelve are SPELL_EFFECT_HANDLE_HIT_TARGET arms riding their
		// twins, with the launch reflected map (reflectedSet keys at None,
		// trip statuses overriding — every reflected GUID rides a trip, so
		// it matches the force-cast map). Previously a pet-cast spell
		// carrying any of these effects added no threat, taunted,
		// teleported, knocked back, resurrected, leapt, pulled, distracted
		// or sanctuaried nothing server-side (non-pet creature casts ride
		// the twin). Self-resurrect 94 and resurrect-pet 109 stay out:
		// player-caster-only in C++, like the twin.
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectThreat:
				s.server.creatureEffectThreat(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectAttackMe:
				s.server.creatureEffectTaunt(effCtx, motion, spell.ID, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectTeleportUnits:
				s.server.creatureEffectTeleportUnits(effCtx, motion, hasDest, dx, dy, dz, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectKnockBack, spellEffectKnockBackDest:
				s.server.creatureEffectKnockBack(effCtx, motion, spell, spell.Effects[i], hasDest, dx, dy, dz, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectResurrect:
				s.server.creatureEffectResurrect(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectResurrectNew:
				s.server.creatureEffectResurrectNew(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectLeap:
				s.server.creatureEffectLeap(effCtx, motion, hasDest, dx, dy, dz, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectTeleportUnitsFaceCaster:
				s.server.creatureEffectTeleUnitsFaceCaster(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectPullTowards:
				s.server.creatureEffectPullTowards(effCtx, motion, spell.Effects[i].MiscValue, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectPullTowardsDest:
				s.server.creatureEffectPullTowardsDest(effCtx, motion, hasDest, dx, dy, dz, spell.Effects[i].MiscValue, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectDistract:
				s.server.creatureEffectDistract(effCtx, motion, spell, spell.Effects[i], hasDest, dx, dy, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectSanctuary:
				s.server.creatureEffectSanctuary(effCtx, motion, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// Spell::EffectQuestComplete (SpellEffects.cpp:4371) +
		// EffectQuestClear (:4611) + EffectQuestFail (:5283) +
		// EffectQuestStart (:5294) + EffectReputation (:4349) +
		// EffectAddHonor (:2661) + EffectKillCreditPersonal (:5253) +
		// EffectKillCredit (:5264) + EffectSkillStep (:2637) +
		// EffectEnvironmentalDMG (:306) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// all are SPELL_EFFECT_HANDLE_HIT_TARGET arms riding their twins,
		// with the launch reflected map. The quest/reputation/kill-credit/
		// skill-step legs run on the player hit target's own session via
		// the helpers. Previously a pet-cast spell carrying any of these
		// effects completed, failed, started, credited, honored or
		// skilled nothing server-side (non-pet creature casts ride the
		// twin).
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectQuestComplete, spellEffectQuestClear, spellEffectQuestFail, spellEffectQuestStart:
				s.server.creatureEffectQuest(effCtx, motion, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectReputation:
				s.server.creatureEffectReputation(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectAddHonor:
				s.server.creatureEffectAddHonor(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectKillCredit, spellEffectKillCreditGroup:
				s.server.creatureEffectKillCredit(effCtx, motion, spell.ID, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectSkillStep:
				s.server.creatureEffectSkillStep(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectEnvironmentalDamage:
				s.server.creatureEffectEnvironmentalDamage(effCtx, motion, spell, spell.ID, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// Spell::EffectCreateItem (SpellEffects.cpp:1679) + EffectCreateItem2
		// (:1688) + EffectLearnSpell (:2406) + EffectPlaySound (:5578) +
		// EffectPlayMusic (:5537) + EffectSendTaxi (:4656) +
		// EffectDiscoverTaxi (:5390) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// all are SPELL_EFFECT_HANDLE_HIT_TARGET arms riding their twins,
		// with the launch reflected map. Previously a pet-cast spell
		// carrying any of these effects created, taught, sounded or
		// taxied nothing server-side (non-pet creature casts ride the
		// twin).
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectCreateItem, spellEffectCreateItem2:
				s.server.creatureEffectCreateItem(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectLearnSpell:
				s.server.creatureEffectLearnSpell(effCtx, motion, spell.ID, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectPlaySound, spellEffectPlayMusic:
				s.server.creatureEffectPlaySoundMusic(motion, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectSendTaxi, spellEffectDiscoverTaxi:
				s.server.creatureEffectTaxi(effCtx, motion, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// Spell::EffectLearnPetSpell (SpellEffects.cpp:3105) +
		// EffectDismissPet (:4201) + EffectInebriate (:4143) +
		// EffectRenamePet (:5525) + EffectActivateSpec (:5567) +
		// EffectDurabilityDamage (:4857) + EffectDurabilityDamagePCT
		// (:4886) + EffectBind + EffectEnchantHeldItem +
		// EffectUnlearnSpecialization + EffectCreateRandomItem +
		// EffectUntrainTalents + EffectTalentSpecCount on the pet path,
		// same dispatch-ahead-of-damage position as the twin and inline
		// blocks: all are SPELL_EFFECT_HANDLE_HIT_TARGET arms riding their
		// twins, with the launch reflected map; force-deselect 93 rides
		// the caster leg in the same loop (HANDLE_HIT, once per effect),
		// like the twin. Previously a pet-cast spell carrying any of these
		// effects dismissed, inebriated, renamed, specced, bound,
		// enchanted, untrained or deselected nothing server-side
		// (non-pet creature casts ride the twin).
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectLearnPetSpell:
				s.server.creatureEffectLearnPetSpell(effCtx, motion, spell.ID, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectDismissPet:
				s.server.creatureEffectDismissPet(effCtx, motion, spell.ID, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectInebriate:
				s.server.creatureEffectInebriate(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectAllowRenamePet:
				s.server.creatureEffectAllowRenamePet(effCtx, motion, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectTalentSpecSelect:
				s.server.creatureEffectTalentSpecSelect(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectDurabilityDamage, spellEffectDurabilityDamagePct:
				s.server.creatureEffectDurabilityDamage(effCtx, motion, spell, spell.ID, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectBind:
				s.server.creatureEffectBind(effCtx, motion, spell.Effects[i], hasDest, dx, dy, dz, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectEnchantHeldItem:
				s.server.creatureEffectEnchantHeldItem(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectUnlearnSpecialization:
				s.server.creatureEffectUnlearnSpecialization(effCtx, motion, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectCreateRandomItem:
				s.server.creatureEffectCreateRandomItem(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectUntrainTalents:
				s.server.creatureEffectUntrainTalents(effCtx, motion, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectTalentSpecCount:
				s.server.creatureEffectTalentSpecCount(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectForceDeselect:
				// HIT-only (SpellEffects.cpp:4396): _handle_immediate_phase
				// runs on the first delayed tick only (Spell.cpp:3651-3655).
				if firstWave {
					s.server.creatureEffectForceDeselect(effCtx, motion)
				}
			}
		}
		// Spell::EffectScriptEffect (SpellEffects.cpp:3604) on the pet
		// path, same dispatch-ahead-of-damage position as the twin and
		// inline blocks: the HIT_TARGET arm riding its twin, with the
		// launch reflected map. Expected inert for real pet casts: the
		// twin's three arms are spell-ID-gated to boss/NPC spells
		// (Onyxia 22539-series, Brutallus 45141/45151, Coyote/Blood
		// Parrot 52173/60243) no pet spellbook carries, and the
		// ScriptsStart tail has no Go SpellScript bridge — the call is
		// the harmless mirror of the twin, covering only the
		// pathological case of a pet somehow carrying one of these IDs.
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectScriptEffect:
				s.server.creatureEffectScriptEffect(effCtx, motion, spell.ID, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// Spell::EffectDummy (SpellEffects.cpp:792) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// the HIT_TARGET arm riding its twin, with the launch reflected
		// map. The twin fires the Eluna dummy hooks here; the pet path
		// carries no Eluna dummy dispatch, so this loop is the Go
		// SpellScript home for pet-cast dummy spells only — 54044 Carrion
		// Feeder and 53478 Last Stand (pet), whose ev4 Lua ports can never
		// fire (executePetSpellWithOptions has no fireSpellEffectHit site;
		// the 53478 Lua handler is removed with this tick). Per hit target
		// like C++ (each invocation casts on the caster, so a multi-target
		// dummy would cast once per hit target); the 54044 corpse gate
		// already ran at CheckCast above.
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectDummy:
				for _, guid := range bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart) {
					if guid == 0 || evadedSet[guid] || immuneSet[guid] || petMissVerdicts[guid] != protocol.SpellMissNone {
						continue
					}
					if status, isReflected := launchReflected[guid]; isReflected {
						if status != protocol.SpellMissNone {
							continue
						}
						guid = motion.GUID
					}
					switch spell.ID {
					case 54044:
						// spell_hun_pet_carrion_feeder::HandleDummy
						// (spell_hunter.cpp:1003-1007): EFFECT_0 DUMMY —
						// the pet casts the triggered meal 54045 on
						// itself, non-triggered in C++ (the false arg).
						if i == 0 {
							s.server.castCreatureSpellInternal(effCtx, motion, 54045, motion.GUID, false)
						}
					case 53478:
						// spell_hun_last_stand_pet::HandleDummy
						// (spell_hunter.cpp:720-726): EFFECT_0 DUMMY —
						// the pet casts the triggered heal 53479 on
						// itself with BP0 = 30% of its max health
						// (CountPctFromMaxHealth).
						if i == 0 {
							bp0 := int32(motion.MaxHealth) * 30 / 100
							s.server.castCreatureSpellInternalWithBasePoints(effCtx, motion, 53479, motion.GUID, true, map[int]int32{0: bp0}, nil, false, 0, 0)
						}
					}
				}
			}
		}
		// Spell::EffectHealMaxHealth (SpellEffects.cpp:3488) + EffectEnergize
		// (:1775) + EffectEnergizePct (:1847) + EffectPowerDrain (:1265) +
		// EffectPowerBurn (:1352) + EffectRemoveAura (:5611) +
		// EffectModifyThreatPercent (:4915) on the pet path, same
		// dispatch-ahead-of-damage position as the twin and inline blocks:
		// the HIT_TARGET arms riding their twins, with the launch
		// reflected map. The twin/inline vs pet parity census this tick
		// found these seven handled on both other paths and nowhere on
		// the pet path (the pet post-damage loop covers heal 10/75/136
		// but not 67, and no pet file calls the energize, power-take,
		// remove-aura or modify-threat helpers). None of the seven C++
		// arms gates on a player caster (target-alive/power gates ride
		// the twins). The burn damage leg stays out like the twin's:
		// drained x value multiplier into TargetInfo.Damage has no
		// amount-based damage applier on this path — the damage arms
		// are effect-value-driven — so only the power take, the Mana
		// Burn cap, the caster gain and the take-target-power log land.
		for i := range spell.Effects {
			switch spell.Effects[i].Effect {
			case spellEffectHealMaxHealth:
				s.server.creatureEffectHealMaxHealth(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectEnergize:
				s.server.creatureEffectEnergize(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectEnergizePct:
				s.server.creatureEffectEnergizePct(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectPowerDrain:
				s.server.creatureEffectPowerDrain(effCtx, motion, spell, spell.Effects[i], i, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectPowerBurn:
				s.server.creatureEffectPowerBurn(effCtx, motion, spell, spell.Effects[i], i, bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectRemoveAura:
				s.server.creatureEffectRemoveAura(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			case spellEffectModifyThreatPercent:
				s.server.creatureEffectModifyThreatPercent(effCtx, motion, spell, spell.Effects[i], bossConeEffectTargetsFiltered(i, spell.Effects[i], hitTargets, petConePart), launchReflected, evadedSet, immuneSet, petMissVerdicts)
			}
		}
		// petObjectWireLeg returns the explicit wire target for a
		// TARGET-object effect (6/21/25/35/45/57/90/95,
		// SelectImplicitTargetObjectTargets, Spell.cpp:1558-1580) when the
		// nearby block moved the wire leg to its pick: the plain-primary
		// rejoin above puts the wire target in hitTargets (packet, verdicts,
		// threat, strip, assist and the hitTargets-riding legs), but the
		// pet-native legs below key their wire leg on targetGUID — the
		// nearby pick after the nearby block — so a nearby+TARGET-object
		// spell's wire target took no damage/heal/dispel/aura leg at all.
		// The gate is exactly the divergence: without a nearby leg
		// targetGUID still is the wire target (or the caster fallback on a
		// wire-0 cast, where target.UnitGUID is 0), and a pick equal to
		// the wire needs no second leg. A GO wire takes no unit leg.
		petObjectWireLeg := func(eff wotlk.SpellEffect) uint64 {
			if wire := target.UnitGUID; wire != 0 && uint16(wire>>48) != 0xF110 && wire != targetGUID && (targetObjectTarget(eff.ImplicitTargetA) || targetObjectTarget(eff.ImplicitTargetB)) {
				return wire
			}
			return 0
		}
		// The damage leg below is cast-wide (one creatureSpellDamage value),
		// not per effect, so its object-wire leg is resolved once here: any
		// damage effect carrying a TARGET-object leg earns the wire a hit.
		damageObjectWire := uint64(0)
		for _, eff := range spell.Effects {
			switch eff.Effect {
			case spellEffectSchoolDamage, spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage, spellEffectWeaponDamage, spellEffectNormalizedWeaponDmg:
				if wire := petObjectWireLeg(eff); wire != 0 {
					damageObjectWire = wire
				}
			}
		}
		// The damage leg is cast-wide, so its caster-object legs resolve once
		// here like damageObjectWire: any damage effect carrying a
		// caster-reference leg earns its resolved unit a hit. Deduped across
		// effects (AddUnitTarget, Spell.cpp:2152) and against the wire hit
		// and the object wire above, so no target takes the damage twice.
		var damageCasterWires []uint64
		for i, eff := range spell.Effects {
			switch eff.Effect {
			case spellEffectSchoolDamage, spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage, spellEffectWeaponDamage, spellEffectNormalizedWeaponDmg:
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID == targetGUID || casterGUID == damageObjectWire {
						continue
					}
					dup := false
					for _, g := range damageCasterWires {
						if g == casterGUID {
							dup = true
							break
						}
					}
					if !dup {
						damageCasterWires = append(damageCasterWires, casterGUID)
					}
				}
			}
		}
		damage, _, hasDamage := creatureSpellDamage(ctx, s.server, spell, motion.Level, true, nil, motion)
		// Spell::SelectImplicitAreaTargets effect-mask rule (Spell.cpp:866-897):
		// an area-selected target takes only the effects that selected it, so
		// the damage leg fans out to the area hits only when a damage effect
		// itself selects the area — a single-target damage effect on a spell
		// whose aura or heal effect sweeps the area must not damage the
		// whole area. The wire target always takes the leg, like before.
		damageAreaEnemy := false
		for _, eff := range spell.Effects {
			if eff.Effect == 0 {
				continue
			}
			switch eff.Effect {
			case spellEffectSchoolDamage, spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage, spellEffectWeaponDamage, spellEffectNormalizedWeaponDmg:
				if isAreaEnemyTargetType(eff.ImplicitTargetA) || isAreaEnemyTargetType(eff.ImplicitTargetB) {
					damageAreaEnemy = true
				}
			}
		}
		// Whole-spell damage union (bossConeKindSet precedent): when every
		// damage effect carries a cone leg of the active family, the grouped
		// damage fan-out below hits cone members only; otherwise it keeps
		// the flat area list.
		damageConeSet := bossConeKindSet(spell, bossConeDamageEffect, petConePart)
		if hasDamage {
			// Signed DoneTotal composition (Unit.cpp:6729-6736): the flat
			// legs sum signed against the base damage, the pct leg
			// multiplies (base + total), the SPELLMOD_DAMAGE tail folds
			// last and the clamp happens once (signedDoneCompose). A
			// DmgClass-NONE spell without a spell_bonus_data row takes
			// only the pct leg — no flat, no spellmod (Unit.cpp:6705-6709).
			_, hasBonusRow := s.spellBonusRow(spell.ID)
			applyFlatAndSpellmod := hasBonusRow || spell.DefenseType != spellDamageClassNone
			var castFlat int32
			if applyFlatAndSpellmod {
				// The advertised-benefit fold (13 + victim 14 +
				// guardian, Unit.cpp:6681-6683) is per victim and
				// truncates once, so it folds inside petDamageFor
				// via petGuardianDoneDamageBonusWithVictim14.
				// Unit::SpellDamageBonusDone (Unit.cpp:6617-6637): the flat
				// done-scripted-mod arm — the owner's OVERRIDE_CLASS_SCRIPTS
				// set — rides DoneTotal flat, victim-independent like the
				// advertised fold above. (The per-victim 180 arm folds
				// inside petDamageFor.)
				castFlat += s.petDoneFlatClassScriptsForMotion(motion, spell)
			}
			schoolMask := uint8(spell.SchoolMask)
			if schoolMask == 0 {
				schoolMask = 1
			}
			// Unit::SpellDamagePctDone (Unit.cpp:6738-7050): the done percent
			// multiplier is per victim in C++ (the versus and class-script arms
			// read the victim), so the pet's school/versus arms plus the
			// owner-scoped class-script table fold per target here, after the
			// flat DoneTotal above (C++ order: (pdamage + DoneTotal) * DoneTotalMod).
			petDamageFor := func(victimGUID uint64) uint32 {
				target, _ := s.getCombatTarget(effCtx, victimGUID)
				// Unit.cpp:6600: !victim returns pdamage untouched
				// — no flat, pct or spellmod leg (the
				// creatureSpellDamageBonusDone pattern, combat.go).
				if target.GUID != victimGUID && (s.server == nil || !s.server.creatureVictimResolvable(motion, victimGUID)) {
					return damage
				}
				flat := castFlat
				if applyFlatAndSpellmod {
					// Unit::SpellDamageBonusDone (Unit.cpp:6681-6683,
					// 6725-6727): DoneAdvertisedBenefit = 13 fold +
					// victim's SPELL_AURA_MOD_DAMAGE_TAKEN (14,
					// Amplify/Dampen Magic) + guardian bonus, then ONE
					// int32(benefit * coeff) per effect — the
					// weapon-damage gate inside victimDamageTakenFlat
					// keeps 14 off the melee-taken side (Unit.cpp:7996).
					var v14 int32
					if target.GUID != 0 {
						v14 = s.victimDamageTakenFlat(spell, victimGUID, target)
					}
					flat += s.petGuardianDoneDamageBonusWithVictim14(motion, spell, v14)
				}
				if applyFlatAndSpellmod && target.GUID != 0 {
					// Unit::SpellDamageBonusDone (Unit.cpp:6646-6647): the pet's
					// own MOD_FLAT_SPELL_DAMAGE_VERSUS (180) arm by the victim's
					// creature-type mask rides DoneTotal flat per victim, ahead
					// of the pct leg like the aura-14 arm.
					flat += s.petDoneFlatVersus(effCtx, motion, spell, victimGUID)
					// Unit::SpellDamageBonusDone (Unit.cpp:6684-6706): the
					// ap_bonus arm rides DoneTotal flat per victim, ahead of
					// the pct leg; the direct cast path carries stack 1.
					flat += s.petApBonusDoneFlat(effCtx, motion, spell, victimGUID, target, false, 1, true)
				}
				pct := s.petDamagePctDone(effCtx, motion, spell, victimGUID, target)
				// Unit::SpellDamageBonusDone (Unit.cpp:6731-6734): the mod-owner's
				// SPELLMOD_DAMAGE fold applies to the damage total after the
				// pct leg — the cast loop carries direct damage effects only,
				// so the op is SPELLMOD_DAMAGE (the DoT tick path is the dot twin).
				return signedDoneCompose(spell, damage, flat, pct, petModOwner, spellModDamage, applyFlatAndSpellmod)
			}
			if rt := resolveReflectTarget(targetGUID); rt != 0 {
				reflectorGUID := uint64(0)
				if reflectedSet[targetGUID] {
					reflectorGUID = targetGUID
				}
				missVerdict, hasMissVerdict := petMissVerdicts[targetGUID]
				s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
			}
			// The 77 channel target takes its own damage hit on the same
			// shape: the wire leg above covers targetGUID only and the area
			// legs below cover area-selected enemies only, so a channel
			// target that is neither would otherwise take the dispatch legs
			// (hitTargets) but no damage. Already in hitTargets, so its
			// verdicts ran with the rest.
			if petChannelHitGUID != 0 {
				if rt := resolveReflectTarget(petChannelHitGUID); rt != 0 {
					reflectorGUID := uint64(0)
					if reflectedSet[petChannelHitGUID] {
						reflectorGUID = petChannelHitGUID
					}
					missVerdict, hasMissVerdict := petMissVerdicts[petChannelHitGUID]
					s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
				}
			}
			// The TARGET-object wire leg on the channel leg's shape: a
			// nearby+TARGET-object damage spell's wire target rides
			// hitTargets (packet, verdicts) but the wire leg above hits
			// the nearby pick, so without this the wire took no damage.
			if damageObjectWire != 0 {
				if rt := resolveReflectTarget(damageObjectWire); rt != 0 {
					reflectorGUID := uint64(0)
					if reflectedSet[damageObjectWire] {
						reflectorGUID = damageObjectWire
					}
					missVerdict, hasMissVerdict := petMissVerdicts[damageObjectWire]
					s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
				}
			}
			// The caster-object legs on the wire leg's shape: each resolved
			// caster unit of a damage effect takes its own hit, with its own
			// reflect/miss verdicts (already rolled through hitTargets).
			for _, casterGUID := range damageCasterWires {
				if rt := resolveReflectTarget(casterGUID); rt != 0 {
					reflectorGUID := uint64(0)
					if reflectedSet[casterGUID] {
						reflectorGUID = casterGUID
					}
					missVerdict, hasMissVerdict := petMissVerdicts[casterGUID]
					s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
				}
			}
			// SelectImplicitAreaTargets (Spell.cpp:1227): each area-selected
			// enemy takes its own hit — the per-target miss roll, resistance,
			// absorb and kill legs run per target inside
			// executePetSpellDamage, matching DoTargetSpellHit per target.
			if damageAreaEnemy {
				for _, areaHit := range areaHits {
					if damageConeSet != nil {
						if _, ok := damageConeSet[areaHit.GUID]; !ok {
							continue
						}
					}
					if rt := resolveReflectTarget(areaHit.GUID); rt != 0 {
						reflectorGUID := uint64(0)
						if reflectedSet[areaHit.GUID] {
							reflectorGUID = areaHit.GUID
						}
						missVerdict, hasMissVerdict := petMissVerdicts[areaHit.GUID]
						s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
					}
				}
			}
			// SelectImplicitAreaTargets (Spell.cpp:1227): the area-selected
			// enemy creatures take their own hits too — executePetSpellDamage
			// is GUID-generic (getCombatTarget resolves motions; the taken
			// side runs the creature twin), and the reflect/evade verdicts
			// above already ran for these GUIDs through hitTargets, so a
			// reflected creature hit lands on the pet and an evaded one
			// resolves to 0 and skips, exactly like the player area hits.
			if damageAreaEnemy {
				for _, areaCreatureGUID := range areaCreatureHits {
					if damageConeSet != nil {
						if _, ok := damageConeSet[areaCreatureGUID]; !ok {
							continue
						}
					}
					if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 {
						reflectorGUID := uint64(0)
						if reflectedSet[areaCreatureGUID] {
							reflectorGUID = areaCreatureGUID
						}
						missVerdict, hasMissVerdict := petMissVerdicts[areaCreatureGUID]
						s.executePetSpellDamage(effCtx, motion, rt, spell.ID, petDamageFor(rt), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
					}
				}
			}
			// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624): a chain
			// damage effect jumps to each chain target with the per-jump falloff
			// (DoEffectOnLaunchTarget, Spell.cpp:7771-7774; CalcDamageMultiplier,
			// SpellInfo.cpp:537-544). The grouped damage leg above only fans out to
			// area-selected targets, so chain jumps take no damage without this leg.
			for ei, eff := range spell.Effects {
				chainJumps := chainHitsForEffect(ei)
				if len(chainJumps) == 0 {
					continue
				}
				switch eff.Effect {
				case spellEffectSchoolDamage, spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage, spellEffectWeaponDamage, spellEffectNormalizedWeaponDmg:
				default:
					continue
				}
				chainMult := petModOwner.applySpellModFloat(spell, spellModDamageMultiplier, float64(eff.ChainAmplitude)*100.0) / 100.0
				for jumpIdx, chainGUID := range chainJumps {
					if rt := resolveReflectTarget(chainGUID); rt != 0 {
						reflectorGUID := uint64(0)
						if reflectedSet[chainGUID] {
							reflectorGUID = chainGUID
						}
						missVerdict, hasMissVerdict := petMissVerdicts[chainGUID]
						s.executePetSpellDamage(effCtx, motion, rt, spell.ID, chainScaledAmount(petDamageFor(rt), chainMult, jumpIdx+1), schoolMask, triggered, reflectorGUID, missVerdict, hasMissVerdict, petTaking)
					}
				}
			}
		}
		if !hasDamage {
			// Reflect return trip for a spell with no damage effect: the
			// damage leg never runs, but DoDamageAndTriggers still runs its
			// tail per TargetInfo (Spell.cpp:2565-2575 !hasDamage branch,
			// 2609-2652) — NODAMAGE procs, the reflector stand-up, the
			// SpellHitTarget hook with the pet as _spellHitTarget, and the
			// per-hit trigger consumer. The proc mask is REFLECT alone:
			// the return trip's MissCondition stays REFLECT into the no-damage
			// arm (Spell.cpp:2565-2575, createProcHitMask Unit.cpp:10179-10247),
			// matching the inline twin. Only clean (NONE) reflects: a nulled
			// trip resolves no _spellHitTarget (Spell.cpp:2350) and runs
			// nothing. The leech leg needs no arm here — a zero-damage trip
			// has a zero leech basis.
			zeroSchoolMask := uint8(spell.SchoolMask)
			if zeroSchoolMask == 0 {
				zeroSchoolMask = 1
			}
			for _, trip := range reflectTrips {
				if reflectNulled[trip.victimGUID] {
					continue
				}
				if spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
					typeMask := spellDamageProcTypeMask(spell) | spellDamageTakenProcTypeMask(spell)
					if typeMask != 0 {
						spellCopy := spell
						reflEv := procEventInfo{
							typeMask:       typeMask,
							schoolMask:     uint32(zeroSchoolMask),
							spellTypeMask:  procSpellTypeNoDmgHeal,
							spellPhaseMask: procSpellPhaseHit,
							hitMask:        procHitReflect,
							triggered:      triggered,
							eventSpell:     &spellCopy,
							actorGUID:      motion.GUID,
							damage:         0,
						}
						s.server.fireCreatureAuraProcLoop(effCtx, motion, motion.GUID, reflEv)
						// The reflected trip shares the original cast's Spell
						// object in C++, so its m_appliedMods are this cast's
						// registry — the mod-owner arm runs here too.
						s.server.firePetModOwnerAuraProcs(effCtx, motion, motion.GUID, reflEv, petTaking)
					}
				}
				s.server.standPetReflectReflectorUp(motion, trip.victimGUID, spell)
				// Return-trip target-side leg (Spell.cpp:2629): the
				// reflected spell's _spellHitTarget is the caster
				// itself, so its own SPELLHIT event fires ahead of
				// the caster-side leg.
				s.server.smartSpellHit(effCtx, motion, motion.GUID, spell.ID)
				s.server.fireCreatureSpellHitTarget(effCtx, motion, motion.GUID, spell.ID)
				s.server.fireCreatureHitTriggers(effCtx, motion, spell, spell.ID, []uint64{motion.GUID})
			}
		}
		// Spell::PreprocessSpellHit (Spell.cpp:2743-2744) HITBYSPELL arm for a
		// pet caster, ahead of the assist loop below and the HIT_TARGET effect
		// loop: a valid-attack-target hit strips the victim's pre-existing
		// HITBYSPELL-flagged auras at hit time, before any effect — the
		// boss_ai twin's position. The damage arms' strip (excepting the
		// hitting spell) stays as damage-time coverage for standalone
		// funnels, but on this path it now only sees auras applied by
		// earlier effects of the same cast. Verdict gates mirror the assist
		// loop, plus the reflect legs: a clean reflect retargets to the pet
		// (dropped by the helper's self gate, but the original victim must
		// not be stripped, so reflected GUIDs skip outright like the
		// boss_ai twin) and a nulled reflect has no _spellHitTarget at all.
		// No exception: C++ strips pre-existing auras of every spell here,
		// including the hitting spell's own.
		stripSeen := make(map[uint64]bool, len(hitTargets))
		for _, hitGUID := range hitTargets {
			if hitGUID == 0 || stripSeen[hitGUID] || immuneSet[hitGUID] || evadedSet[hitGUID] || reflectedSet[hitGUID] || reflectNulled[hitGUID] || missedTarget(hitGUID) {
				continue
			}
			stripSeen[hitGUID] = true
			s.server.stripHitBySpellAurasForCreatureCaster(motion, hitGUID)
		}
		// Spell::PreprocessSpellHit friendly-assist arms (Spell.cpp:2752-2765),
		// per hit target ahead of the HIT_TARGET effect loop below: the
		// contested-PvP leg runs first (C++ order), flagging the owner
		// contested when the friendly target carries ATTACK_PLAYER, then the
		// 2761 forward runs for a friendly in-combat target by a spell with
		// initial aggro, forwarding 0.0 threat from the original caster (the
		// pet motion here) and, for a player-controlled caster, inheriting
		// the target's combat states. The verdict gates mirror
		// PreprocessTarget (Spell.cpp:2347-2351): missed, immune and evaded
		// targets have no _spellHitTarget, and a clean reflect retargets the
		// arms to the pet itself, which the caster!=target gates inside both
		// helpers then drop. Dedupe mirrors C++'s m_UniqueTargetInfo
		// iteration; GO targets fail the friendly gate inside the helpers.
		// Heal-effect targets ride this loop too (hitTargets includes the
		// friendly picks), so the contested leg covers pet heals with no
		// second call site; the standalone Devour Magic heal (dispel.go) is a
		// direct heal application, not a spell hit, so it takes none.
		assistSeen := make(map[uint64]bool, len(hitTargets))
		for _, hitGUID := range hitTargets {
			if hitGUID == 0 || assistSeen[hitGUID] || immuneSet[hitGUID] || evadedSet[hitGUID] || missedTarget(hitGUID) {
				continue
			}
			assistSeen[hitGUID] = true
			if armTarget := resolveReflectTarget(hitGUID); armTarget != 0 {
				s.server.flagPetAssistContestedPvP(s, motion, armTarget)
				s.server.forwardPetAssistThreat(motion, armTarget, spell)
			}
		}
		// Spell::HandleThreatSpells (Spell.cpp:5096-5151) for a pet caster: the
		// _handle_immediate head (Spell.cpp:3718) runs before the HIT_TARGET
		// effect loop below, over ALL unique targets — hits and misses alike
		// (Spell.cpp:5123). Missed, immune, evaded and reflected targets take
		// the zero leg (reflect trips ride MissStatus with REFLECT, so the
		// reflector keeps the entry). The AP twin is the guardian leg for true
		// pets and the classlevelstats leg for possessed wild casters
		// (spell_threat.go); the spellmod owner is the petModOwner resolved at
		// the cast head.
		{
			attackPower := func() float64 {
				if motion.PetID != 0 && motion.OwnerGUID != 0 {
					total, _, _, _ := s.server.petGuardianAttackPower(s, motion)
					return total
				}
				return s.server.creatureBaseAttackPower(effCtx, motion)
			}
			s.server.handleCreatureSpellInitialThreat(effCtx, motion, spell, attackPower, petModOwner, hitTargets, func(guid uint64) bool {
				return immuneSet[guid] || evadedSet[guid] || reflectedSet[guid] || petMissVerdicts[guid] != protocol.SpellMissNone
			})
		}
		// Spell::DoSpellEffectHit (Spell.cpp:2842): one first-merge marker map
		// per cast, keyed by target GUID — the pet funnel's per-effect sweep
		// shares it across effects so only the first aura effect per
		// (cast, target) runs the ModStackAmount merge.
		petCastMerged := make(map[uint64]struct{})
		petCastFresh := make(map[petCastFreshKey]struct{})
		for i, effect := range spell.Effects {
			if effect.Effect == spellEffectHeal || effect.Effect == spellEffectHealMechanical || effect.Effect == spellEffectHealPct {
				// Spell::PreprocessTarget (Spell.cpp:2350): a non-NONE
				// ReflectResult nulls _spellHitTarget, so the heal leg never
				// runs for the nulled victim (resolveReflectTarget returns 0).
				// DoTargetSpellHit runs the leg per TargetInfo (Spell.cpp:2405),
				// so the wire target below plus the area-selected targets take
				// it when this heal effect itself selects the area (same
				// effect-mask rule as the aura leg below).
				applyHeal := func(origGUID uint64, chainJump int) {
					victimGUID := resolveReflectTarget(origGUID)
					if victimGUID == 0 {
						return
					}
					if immuneSet[origGUID] {
						return
					}
					if missedTarget(origGUID) {
						return
					}
					// Spell::EffectHeal / EffectHealMechanical / EffectHealPct
					// (SpellEffects.cpp:1393/1495/1513): damage < 0 heals nothing —
					// the uint32 wrap must never turn a negative rolled value into
					// a huge heal. The old raw 105 here was
					// SPELL_EFFECT_SUMMON_OBJECT_SLOT2 (SharedDefines.h:916), not
					// SPELL_EFFECT_HEAL_MECHANICAL (75) — summon-object spells were
					// being healed.
					healValue := effect.CalcValueForLevel(spell, uint32(motion.Level))
					if healValue > 0 {
						heal := uint32(healValue)
						if effect.Effect == spellEffectHealPct {
							// Spell::EffectHealPct (SpellEffects.cpp:1477-1492):
							// the effect value is a percentage of the TARGET's max
							// health (Unit::CountPctFromMaxHealth), not a flat
							// amount — like the player path at spells.go:10110.
							healTarget, ok := s.getCombatTarget(effCtx, victimGUID)
							if !ok || healTarget.MaxHealth == 0 {
								return
							}
							heal = uint32(uint64(healTarget.MaxHealth) * uint64(healValue) / 100)
						}
						// Unit::SpellHealingBonusDone (Unit.cpp:7487-7632):
						// potion-family spells return the raw amount
						// (Unit.cpp:7494-7496); DmgClass-NONE without a
						// bonus row takes only the pct leg, never the
						// SPELLMOD_DAMAGE tail (Unit.cpp:7583-7587).
						// Otherwise the guardian's GetBonusDamage() rides
						// the heal advertised benefit into the per-effect
						// DoneTotal (direct coefficient, stack 1), the
						// SpellHealingPctDone leg multiplies
						// (healamount + DoneTotal), and the mod-owner
						// SPELLMOD_DAMAGE tail folds last — signed, one
						// clamp (signedDoneCompose). The leech/funnel
						// zeroing kills only the flat leg.
						if spell.SpellFamilyName != spellFamilyPotion {
							_, hasBonusRow := s.spellBonusRow(spell.ID)
							applySpellmod := hasBonusRow || spell.DefenseType != spellDamageClassNone
							flat := s.petGuardianDoneHealingBonus(effCtx, motion, spell, i, victimGUID, false, 1)
							pct := s.petHealingPctDone(effCtx, motion, spell, victimGUID)
							heal = signedDoneCompose(spell, heal, flat, pct, petModOwner, spellModDamage, applySpellmod)
						}
						if chainJump >= 0 {
							chainMult := petModOwner.applySpellModFloat(spell, spellModDamageMultiplier, float64(effect.ChainAmplitude)*100.0) / 100.0
							heal = chainScaledAmount(heal, chainMult, chainJump)
						}
						s.executePetSpellHeal(effCtx, motion, victimGUID, spell.ID, heal, triggered, petTaking)
					}
				}
				applyHeal(targetGUID, -1)
				if wire := petObjectWireLeg(effect); wire != 0 {
					applyHeal(wire, -1)
				}
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID != targetGUID && casterGUID != petObjectWireLeg(effect) {
						applyHeal(casterGUID, -1)
					}
				}
				if isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB) {
					for _, areaHit := range areaHits {
						if !petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						applyHeal(areaHit.GUID, -1)
					}
					for _, areaCreatureGUID := range areaCreatureHits {
						if !petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						applyHeal(areaCreatureGUID, -1)
					}
				}
				if wanted := petAreaAllyWantedMask(effect.ImplicitTargetA, effect.ImplicitTargetB); wanted != 0 {
					for _, areaHit := range areaAllyHits {
						if areaAllyChecks[areaHit.GUID]&wanted != 0 {
							applyHeal(areaHit.GUID, -1)
						}
					}
					for _, areaCreatureGUID := range areaAllyCreatureHits {
						if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
							applyHeal(areaCreatureGUID, -1)
						}
					}
				}
				if chainJumps := chainHitsForEffect(i); len(chainJumps) > 0 {
					for jumpIdx, chainGUID := range chainJumps {
						applyHeal(chainGUID, jumpIdx+1)
					}
				}
			}
			if (effect.Effect == spellEffectTriggerSpell || effect.Effect == spellEffectTriggerSpellWithValue) && effect.TriggerSpell != 0 && effect.TriggerSpell != spell.ID {
				if triggered, found, err := s.server.Data.Spell(effect.TriggerSpell); err == nil && found {
					// SpellEffects.cpp:989-992 — the 142 with-value arm passes the
					// 142 effect's CalcValue as every triggered effect's base
					// point (twin convention via WithBasePoints); the 148 pet
					// precedent patches the local triggered copy the same way
					// (Data.Spell builds a fresh Spell per lookup, so the patch
					// touches no shared record): flat effects take the value,
					// rolled effects take value-1 so the nested CalcValue
					// re-roll lands on it. The C++ special-cases switch is
					// 64-only, so 142 rides the plain legs below like 64, and
					// each 64 leg below consults petTriggerSpellSpecialCase
					// before the plain cast.
					if effect.Effect == spellEffectTriggerSpellWithValue {
						damage := effect.CalcValueForLevel(spell, uint32(motion.Level))
						for j, bp := range []int32{damage, damage, damage} {
							if j < len(triggered.Effects) {
								if triggered.Effects[j].DieSides == 0 {
									triggered.Effects[j].BasePoints = bp
								} else {
									triggered.Effects[j].BasePoints = bp - 1
								}
							}
						}
					}
					// Spell::EffectTriggerSpell LAUNCH_TARGET/LAUNCH split (SpellEffects.cpp:823, Spell.cpp:7687): the per-target legs below are the LAUNCH_TARGET arm, so their plain cast runs only when the triggered spell needs to be triggered by the caster (SpellInfo.cpp:1052); the once-per-cast LAUNCH leg after them covers the rest. The 64-only special-cases switch still runs per target above the needsCaster gate, like C++ (the switch precedes the LAUNCH_TARGET needsCaster return).
					needsCaster := spellNeedsToBeTriggeredByCaster(triggered, spell)
					// Spell.cpp:2350 — a nulled reflect victim or an evaded wire
					// target resolves no _spellHitTarget, so the trigger leg
					// does not fire for it; immune and missed wire targets
					// likewise take no leg (PreprocessTarget, Spell.cpp:2347-2351).
					// DoTargetSpellHit runs the leg per TargetInfo (Spell.cpp:2405),
					// so the area-selected targets take it too when this trigger
					// effect itself selects the area (effect-mask merge rule,
					// Spell.cpp:866-897). The wire gates are a condition, not a
					// continue, so a gated wire target never skips the area legs.
					if !reflectNulled[target.UnitGUID] && !evadedSet[target.UnitGUID] && !immuneSet[target.UnitGUID] && !missedTarget(target.UnitGUID) {
						triggerTarget := target
						if reflectedSet[target.UnitGUID] {
							triggerTarget.UnitGUID = motion.GUID
						}
						if effect.Effect == spellEffectTriggerSpell && s.petTriggerSpellSpecialCase(effCtx, motion, spell.ID, effect, triggerTarget.UnitGUID) {
							// handled by the 64-only special-cases switch; no plain leg for this target
						} else if needsCaster {
							s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
						}
					}
					if isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB) {
						areaTrigger := func(origGUID uint64) {
							if rt := resolveReflectTarget(origGUID); rt != 0 && !immuneSet[origGUID] && !missedTarget(origGUID) {
								triggerTarget := target
								triggerTarget.UnitGUID = rt
								if effect.Effect == spellEffectTriggerSpell && s.petTriggerSpellSpecialCase(effCtx, motion, spell.ID, effect, triggerTarget.UnitGUID) {
									// handled by the 64-only special-cases switch; no plain leg for this target
								} else if needsCaster {
									s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
								}
							}
						}
						for _, areaHit := range areaHits {
							if petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) {
								areaTrigger(areaHit.GUID)
							}
						}
						for _, areaCreatureGUID := range areaCreatureHits {
							if petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) {
								areaTrigger(areaCreatureGUID)
							}
						}
					}
					if wanted := petAreaAllyWantedMask(effect.ImplicitTargetA, effect.ImplicitTargetB); wanted != 0 {
						for _, areaHit := range areaAllyHits {
							if areaAllyChecks[areaHit.GUID]&wanted != 0 {
								if rt := resolveReflectTarget(areaHit.GUID); rt != 0 && !immuneSet[areaHit.GUID] && !missedTarget(areaHit.GUID) {
									triggerTarget := target
									triggerTarget.UnitGUID = rt
									if effect.Effect == spellEffectTriggerSpell && s.petTriggerSpellSpecialCase(effCtx, motion, spell.ID, effect, triggerTarget.UnitGUID) {
										// handled by the 64-only special-cases switch; no plain leg for this target
									} else if needsCaster {
										s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
									}
								}
							}
						}
						for _, areaCreatureGUID := range areaAllyCreatureHits {
							if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
								if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 && !immuneSet[areaCreatureGUID] && !missedTarget(areaCreatureGUID) {
									triggerTarget := target
									triggerTarget.UnitGUID = rt
									if effect.Effect == spellEffectTriggerSpell && s.petTriggerSpellSpecialCase(effCtx, motion, spell.ID, effect, triggerTarget.UnitGUID) {
										// handled by the 64-only special-cases switch; no plain leg for this target
									} else if needsCaster {
										s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
									}
								}
							}
						}
					}
					if chainJumps := chainHitsForEffect(i); len(chainJumps) > 0 {
						for _, chainGUID := range chainJumps {
							if rt := resolveReflectTarget(chainGUID); rt != 0 && !immuneSet[chainGUID] && !missedTarget(chainGUID) {
								triggerTarget := target
								triggerTarget.UnitGUID = rt
								if effect.Effect == spellEffectTriggerSpell && s.petTriggerSpellSpecialCase(effCtx, motion, spell.ID, effect, triggerTarget.UnitGUID) {
									// handled by the 64-only special-cases switch; no plain leg for this target
								} else if needsCaster {
									s.executePetSpellWithOptions(effCtx, motion, triggered, 0, triggerTarget, true)
								}
							}
						}
					}
					// Spell::EffectTriggerSpell LAUNCH arm (SpellEffects.cpp:823, HandleLaunchPhase Spell.cpp:7687) on the pet path, mirroring the twin's once-per-cast leg: fires unless the per-target arm owns the effect (needs-caster plus a unit target on this effect). The LAUNCH arm never runs the 64-only special-cases switch, so this is a plain cast, and it is verdict-independent (the launch phase runs ahead of hit resolution) on the raw cast target, falling back to the caster like the twin's launchTarget; the 142 base-point patch above already landed on the local triggered copy.
					if !(needsCaster && spellEffectProvidedTargetMask(effect)&targetFlagUnitMask != 0) {
						launchTarget := target
						if launchTarget.UnitGUID == 0 {
							launchTarget.UnitGUID = motion.GUID
						}
						s.executePetSpellWithOptions(effCtx, motion, triggered, 0, launchTarget, true)
					}
				}
			}
			if effect.Effect == spellEffectDispel {
				if rt := resolveReflectTarget(targetGUID); rt != 0 && !immuneSet[targetGUID] && !missedTarget(targetGUID) {
					s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[targetGUID])
				}
				if wire := petObjectWireLeg(effect); wire != 0 {
					if rt := resolveReflectTarget(wire); rt != 0 && !immuneSet[wire] && !missedTarget(wire) {
						s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[wire])
					}
				}
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID != targetGUID && casterGUID != petObjectWireLeg(effect) {
						if rt := resolveReflectTarget(casterGUID); rt != 0 && !immuneSet[casterGUID] && !missedTarget(casterGUID) {
							s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[casterGUID])
						}
					}
				}
				if isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB) {
					// DoTargetSpellHit runs the leg per TargetInfo (Spell.cpp:2405);
					// the area legs run only when this dispel effect itself selects
					// the area (effect-mask merge rule, Spell.cpp:866-897).
					for _, areaHit := range areaHits {
						if !petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						if rt := resolveReflectTarget(areaHit.GUID); rt != 0 && !immuneSet[areaHit.GUID] && !missedTarget(areaHit.GUID) {
							s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[areaHit.GUID])
						}
					}
					for _, areaCreatureGUID := range areaCreatureHits {
						if !petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 && !immuneSet[areaCreatureGUID] && !missedTarget(areaCreatureGUID) {
							s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[areaCreatureGUID])
						}
					}
				}
				if wanted := petAreaAllyWantedMask(effect.ImplicitTargetA, effect.ImplicitTargetB); wanted != 0 {
					for _, areaHit := range areaAllyHits {
						if areaAllyChecks[areaHit.GUID]&wanted != 0 {
							if rt := resolveReflectTarget(areaHit.GUID); rt != 0 && !immuneSet[areaHit.GUID] && !missedTarget(areaHit.GUID) {
								s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[areaHit.GUID])
							}
						}
					}
					for _, areaCreatureGUID := range areaAllyCreatureHits {
						if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
							if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 && !immuneSet[areaCreatureGUID] && !missedTarget(areaCreatureGUID) {
								s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[areaCreatureGUID])
							}
						}
					}
				}
				if chainJumps := chainHitsForEffect(i); len(chainJumps) > 0 {
					for _, chainGUID := range chainJumps {
						if rt := resolveReflectTarget(chainGUID); rt != 0 && !immuneSet[chainGUID] && !missedTarget(chainGUID) {
							s.executePetSpellDispel(effCtx, motion, rt, spell, effect, reflectedSet[chainGUID])
						}
					}
				}
			}
			if effect.Effect == spellEffectDispelMechanic {
				// Spell::EffectDispelMechanic (SpellEffects.cpp:4733-4756):
				// the pet path's dispel arm handled only effect 38 — 108
				// fell to the unhandled arm and did nothing, while C++
				// dispatches it per unit target (SpellEffects.cpp:177) and the
				// player path bridges it (spells.go case 108). Reflection
				// maps the victim to the pet like the 38 arm above
				// (Spell.cpp:2350, 7740-7743); a nulled victim skips it.
				if rt := resolveReflectTarget(targetGUID); rt != 0 && !immuneSet[targetGUID] && !missedTarget(targetGUID) {
					s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
				}
				if wire := petObjectWireLeg(effect); wire != 0 {
					if rt := resolveReflectTarget(wire); rt != 0 && !immuneSet[wire] && !missedTarget(wire) {
						s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
					}
				}
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID != targetGUID && casterGUID != petObjectWireLeg(effect) {
						if rt := resolveReflectTarget(casterGUID); rt != 0 && !immuneSet[casterGUID] && !missedTarget(casterGUID) {
							s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
						}
					}
				}
				if isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB) {
					for _, areaHit := range areaHits {
						if !petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						if rt := resolveReflectTarget(areaHit.GUID); rt != 0 && !immuneSet[areaHit.GUID] && !missedTarget(areaHit.GUID) {
							s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
						}
					}
					for _, areaCreatureGUID := range areaCreatureHits {
						if !petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) {
							continue
						}
						if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 && !immuneSet[areaCreatureGUID] && !missedTarget(areaCreatureGUID) {
							s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
						}
					}
				}
				if wanted := petAreaAllyWantedMask(effect.ImplicitTargetA, effect.ImplicitTargetB); wanted != 0 {
					for _, areaHit := range areaAllyHits {
						if areaAllyChecks[areaHit.GUID]&wanted != 0 {
							if rt := resolveReflectTarget(areaHit.GUID); rt != 0 && !immuneSet[areaHit.GUID] && !missedTarget(areaHit.GUID) {
								s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
							}
						}
					}
					for _, areaCreatureGUID := range areaAllyCreatureHits {
						if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
							if rt := resolveReflectTarget(areaCreatureGUID); rt != 0 && !immuneSet[areaCreatureGUID] && !missedTarget(areaCreatureGUID) {
								s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
							}
						}
					}
				}
				if chainJumps := chainHitsForEffect(i); len(chainJumps) > 0 {
					for _, chainGUID := range chainJumps {
						if rt := resolveReflectTarget(chainGUID); rt != 0 && !immuneSet[chainGUID] && !missedTarget(chainGUID) {
							s.handleEffectDispelMechanic(effCtx, rt, spell, effect)
						}
					}
				}
			}
			if effect.Effect == spellEffectInstaKill {
				// Spell::EffectInstaKill (SpellEffects.cpp:274-296) for a pet
				// caster: the HIT_TARGET arm, previously missing on this path
				// entirely — an effect-1 pet spell killed nothing. C++ runs it
				// per hit target (DoProcessTargetContainer, Spell.cpp:3555-
				// 3566), so the wire victim plus the area-selected victims
				// all take it, unlike the heal/dispel/aura arms above which
				// only model the wire target. The shared creature-caster twin
				// (boss_ai.go) carries the gates, the INSTAKILLLOG fan-out
				// and the kill funnels; its reflected map retargets landed
				// reflects to the pet (Spell.cpp:2350) and skips bounced
				// and evaded victims, matching the damage leg's
				// resolveReflectTarget. Runs after the damage leg above —
				// the pet path's grouped-effect approximation, like the
				// other arms in this loop.
				reflected := make(map[uint64]uint8, len(reflectTrips))
				for _, trip := range reflectTrips {
					reflected[trip.victimGUID] = trip.status
				}
				evaded := make(map[uint64]bool, len(evadedSet))
				for guid := range evadedSet {
					evaded[guid] = true
				}
				// Spell::SelectImplicitAreaTargets effect-mask rule
				// (Spell.cpp:866-897): the insta-kill applies to the wire target
				// plus only the area targets this effect itself selects —
				// the old hitTargets pass killed every area target of every
				// other effect too, including the new ally area hits.
				instaTargets := []uint64{targetGUID}
				if wire := petObjectWireLeg(effect); wire != 0 {
					instaTargets = append(instaTargets, wire)
				}
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID != targetGUID && casterGUID != petObjectWireLeg(effect) {
						instaTargets = append(instaTargets, casterGUID)
					}
				}
				if isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB) {
					for _, areaHit := range areaHits {
						if petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) {
							instaTargets = append(instaTargets, areaHit.GUID)
						}
					}
					for _, areaCreatureGUID := range areaCreatureHits {
						if petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) {
							instaTargets = append(instaTargets, areaCreatureGUID)
						}
					}
				}
				if wanted := petAreaAllyWantedMask(effect.ImplicitTargetA, effect.ImplicitTargetB); wanted != 0 {
					for _, areaHit := range areaAllyHits {
						if areaAllyChecks[areaHit.GUID]&wanted != 0 {
							instaTargets = append(instaTargets, areaHit.GUID)
						}
					}
					for _, areaCreatureGUID := range areaAllyCreatureHits {
						if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
							instaTargets = append(instaTargets, areaCreatureGUID)
						}
					}
				}
				instaTargets = append(instaTargets, chainHitsForEffect(i)...)
				s.server.creatureEffectInstaKill(effCtx, motion, spell.ID, instaTargets, reflected, evaded, immuneSet, petMissVerdicts)
			}
			if effect.Effect == spellEffectApplyAura || effect.Effect == spellEffectApplyAreaAuraParty || effect.Effect == spellEffectApplyAreaAuraRaid || effect.Effect == spellEffectApplyAreaAuraPet || effect.Effect == spellEffectApplyAreaAuraFriend || effect.Effect == spellEffectApplyAreaAuraEnemy || effect.Effect == spellEffectApplyAreaAuraOwner {
				// Spell::PreprocessSpellHit scaleAura leg (Spell.cpp:2780-2795):
				// a target whose aura scales takes the aura from the
				// rank-appropriate row — duration entry, basepoints and effect
				// row all come from it, like hitInfo.AuraBasePoints.
				auraSpell, auraEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, targetGUID)
				durationMs := petAuraDuration(s.server, auraSpell, motion)
				// OnObjectAreaTargetSelect gate (Spell.cpp:1227): when a hook
				// rewrote this effect's target list, only the hook's targets
				// take the aura — the area-ally fan-out below would otherwise
				// buff the whole party (53434/24604 keep caster+owner only,
				// spell_hunter.cpp:1505-1506). Nil when no hook fired, so the
				// leg keeps its flat lists untouched.
				var auraAllowed map[uint64]struct{}
				if list, ok := petConePart.filtered[i]; ok {
					auraAllowed = make(map[uint64]struct{}, len(list))
					for _, guid := range list {
						auraAllowed[guid] = struct{}{}
					}
				}
				auraTargetKept := func(guid uint64) bool {
					if auraAllowed == nil {
						return true
					}
					_, ok := auraAllowed[guid]
					return ok
				}
				// Spell.cpp:2350 — a nulled reflect victim, an immune wire
				// target, or a missed wire target takes no wire leg, but the
				// gates are a condition, not a continue: each area target is
				// its own TargetInfo (Spell.cpp:2405) and still takes the
				// area legs below.
				// SPELL_EFFECT_APPLY_AREA_AURA_OWNER (143) never lands via
				// the hit path at all (UnitAura::FillTargetMap OWNER arm,
				// SpellAuras.cpp:2705-2715, selects the charmer/owner only,
				// radius-gated; static applications strip non-eff-6 bits):
				// a self-targeted 58818 must not self-apply to the pet, and
				// an owner-targeted 143 must not apply ungated either — the
				// owner leg below is the sole 143 path, radius-gated.
				if victimGUID := resolveReflectTarget(targetGUID); victimGUID != 0 && !immuneSet[targetGUID] && !missedTarget(targetGUID) && auraTargetKept(targetGUID) && effect.Effect != spellEffectApplyAreaAuraOwner {
					var victim combatTarget
					if ct, ok := s.getCombatTarget(effCtx, victimGUID); ok {
						victim = ct
					}
					amount := uint32(auraEffect.CalcValueForLevel(auraSpell, uint32(motion.Level)))
					// AuraEffect::CalculateAmount (SpellAuraEffects.cpp:505-518):
					// the periodic done leg bakes at apply for unit auras.
					amount = s.petPeriodicApplyDoneLegs(effCtx, motion, auraSpell, i, victimGUID, victim, amount)
					if s.applyPetAura(effCtx, motion, auraSpell, auraEffect, victimGUID, durationMs, amount, petCastMerged, petCastFresh) {
						s.server.recordCreatureChannelHitTarget(motion, spell, victimGUID)
					}
				}
				if wire := petObjectWireLeg(effect); wire != 0 && auraTargetKept(wire) {
					wSpell, wEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, wire)
					wDurationMs := petAuraDuration(s.server, wSpell, motion)
					if wVictimGUID := resolveReflectTarget(wire); wVictimGUID != 0 && !immuneSet[wire] && !missedTarget(wire) {
						var wVictim combatTarget
						if ct, ok := s.getCombatTarget(effCtx, wVictimGUID); ok {
							wVictim = ct
						}
						wAmount := uint32(wEffect.CalcValueForLevel(wSpell, uint32(motion.Level)))
						wAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, wSpell, i, wVictimGUID, wVictim, wAmount)
						if s.applyPetAura(effCtx, motion, wSpell, wEffect, wVictimGUID, wDurationMs, wAmount, petCastMerged, petCastFresh) {
							s.server.recordCreatureChannelHitTarget(motion, spell, wVictimGUID)
						}
					}
				}
				for _, casterGUID := range petCasterObjectTargets[i] {
					if casterGUID == targetGUID || casterGUID == petObjectWireLeg(effect) || !auraTargetKept(casterGUID) || (effect.Effect == spellEffectApplyAreaAuraOwner && casterGUID == motion.GUID) {
						continue
					}
					cSpell, cEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, casterGUID)
					cDurationMs := petAuraDuration(s.server, cSpell, motion)
					if cVictimGUID := resolveReflectTarget(casterGUID); cVictimGUID != 0 && !immuneSet[casterGUID] && !missedTarget(casterGUID) {
						var cVictim combatTarget
						if ct, ok := s.getCombatTarget(effCtx, cVictimGUID); ok {
							cVictim = ct
						}
						cAmount := uint32(cEffect.CalcValueForLevel(cSpell, uint32(motion.Level)))
						cAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, cSpell, i, cVictimGUID, cVictim, cAmount)
						if s.applyPetAura(effCtx, motion, cSpell, cEffect, cVictimGUID, cDurationMs, cAmount, petCastMerged, petCastFresh) {
							s.server.recordCreatureChannelHitTarget(motion, spell, cVictimGUID)
						}
					}
				}
				// SPELL_EFFECT_APPLY_AREA_AURA_ENEMY (129, SharedDefines.h:940):
				// an enemy area aura applies to every unit the area selection
				// picked — the wire target above plus the extra area hits. The
				// old raw 27 was SPELL_EFFECT_PERSISTENT_AREA_AURA, which C++
				// routes through DynamicObject (no pet-path bridge), never
				// per-target application.
				// A plain ApplyAura effect with an area-enemy target selects the same area (Spell.cpp:1227).
				if (effect.Effect == spellEffectApplyAreaAuraEnemy || effect.Effect == spellEffectApplyAura) && (isAreaEnemyTargetType(effect.ImplicitTargetA) || isAreaEnemyTargetType(effect.ImplicitTargetB)) {
					for _, areaHit := range areaHits {
						if !petEnemyConeKeeps(areaHit.GUID, effect, petConePart, petEnemyConeSet) || !auraTargetKept(areaHit.GUID) {
							continue
						}
						aSpell, aEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, areaHit.GUID)
						aDurationMs := petAuraDuration(s.server, aSpell, motion)
						aVictimGUID := resolveReflectTarget(areaHit.GUID)
						if aVictimGUID == 0 || immuneSet[areaHit.GUID] || missedTarget(areaHit.GUID) {
							continue
						}
						var aVictim combatTarget
						if ct, ok := s.getCombatTarget(effCtx, aVictimGUID); ok {
							aVictim = ct
						}
						aAmount := uint32(aEffect.CalcValueForLevel(aSpell, uint32(motion.Level)))
						aAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, aSpell, i, aVictimGUID, aVictim, aAmount)
						if s.applyPetAura(effCtx, motion, aSpell, aEffect, aVictimGUID, aDurationMs, aAmount, petCastMerged, petCastFresh) {
							s.server.recordCreatureChannelHitTarget(motion, spell, aVictimGUID)
						}
					}
					// SelectImplicitAreaTargets (Spell.cpp:1227): the
					// area-selected enemy creatures take the area aura
					// too — applyPetAura is GUID-generic (creature
					// targets land in the creature aura store), and the
					// downrank map above already covers these GUIDs
					// through hitTargets.
					for _, areaCreatureGUID := range areaCreatureHits {
						if !petEnemyConeKeeps(areaCreatureGUID, effect, petConePart, petEnemyConeSet) || !auraTargetKept(areaCreatureGUID) {
							continue
						}
						aSpell, aEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, areaCreatureGUID)
						aDurationMs := petAuraDuration(s.server, aSpell, motion)
						aVictimGUID := resolveReflectTarget(areaCreatureGUID)
						if aVictimGUID == 0 || immuneSet[areaCreatureGUID] || missedTarget(areaCreatureGUID) {
							continue
						}
						var aVictim combatTarget
						if ct, ok := s.getCombatTarget(effCtx, aVictimGUID); ok {
							aVictim = ct
						}
						aAmount := uint32(aEffect.CalcValueForLevel(aSpell, uint32(motion.Level)))
						aAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, aSpell, i, aVictimGUID, aVictim, aAmount)
						if s.applyPetAura(effCtx, motion, aSpell, aEffect, aVictimGUID, aDurationMs, aAmount, petCastMerged, petCastFresh) {
							s.server.recordCreatureChannelHitTarget(motion, spell, aVictimGUID)
						}
					}
				}
				applyAllyAura := func(origGUID uint64) {
					if !auraTargetKept(origGUID) {
						return
					}
					aSpell, aEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, origGUID)
					aDurationMs := petAuraDuration(s.server, aSpell, motion)
					aVictimGUID := resolveReflectTarget(origGUID)
					if aVictimGUID == 0 || immuneSet[origGUID] || missedTarget(origGUID) {
						return
					}
					var aVictim combatTarget
					if ct, ok := s.getCombatTarget(effCtx, aVictimGUID); ok {
						aVictim = ct
					}
					aAmount := uint32(aEffect.CalcValueForLevel(aSpell, uint32(motion.Level)))
					aAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, aSpell, i, aVictimGUID, aVictim, aAmount)
					if s.applyPetAura(effCtx, motion, aSpell, aEffect, aVictimGUID, aDurationMs, aAmount, petCastMerged, petCastFresh) {
						s.server.recordCreatureChannelHitTarget(motion, spell, aVictimGUID)
					}
				}
				if wanted := petAreaAllyWantedMaskForEffect(effect); wanted != 0 {
					for _, areaHit := range areaAllyHits {
						if areaAllyChecks[areaHit.GUID]&wanted != 0 {
							applyAllyAura(areaHit.GUID)
						}
					}
					for _, areaCreatureGUID := range areaAllyCreatureHits {
						if areaAllyChecks[areaCreatureGUID]&wanted != 0 {
							applyAllyAura(areaCreatureGUID)
						}
					}
				}
				// SPELL_EFFECT_APPLY_AREA_AURA_PET (119) / OWNER (143):
				// UnitAura::FillTargetMap (SpellAuras.cpp:2705-2715)
				// pushes the aura owner itself for PET, then falls through
				// to the OWNER arm — the owner's charmer/owner when within
				// the effect's CalcRadius. The caster leg above already
				// covers the pet (tgtA=1 resolves to it in
				// petCasterObjectTargets); this leg adds the charmer/owner,
				// which no implicit-target sweep ever selects. Radius is
				// CalcRadius with no max-range fallback
				// (SpellInfo.cpp:551-574); the pet-path ally legs keep
				// their own fallback convention.
				if effect.Effect == spellEffectApplyAreaAuraPet || effect.Effect == spellEffectApplyAreaAuraOwner {
					ownerGUID := motion.CharmerGUID
					if ownerGUID == 0 {
						ownerGUID = motion.OwnerGUID
					}
					if ownerGUID != 0 && ownerGUID != motion.GUID && ownerGUID != petObjectWireLeg(effect) && (effect.Effect == spellEffectApplyAreaAuraOwner || ownerGUID != targetGUID) {
						ownerRadius := float32(0)
						if s.server.Data != nil {
							if value, ok, err := s.server.Data.SpellRadius(effect.RadiusIndex, uint32(motion.Level)); err == nil && ok {
								if modOwner := s.server.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID); modOwner != nil {
									value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
								}
								ownerRadius = applyCastRadiusMod(spell, value)
							}
						}
						var ownerX, ownerY, ownerZ float32
						ownerFound := false
						if ownerSess := s.server.findSessionByGUID(ownerGUID); ownerSess != nil && ownerSess.player != nil && ownerSess.player.Map == motion.Map && ownerSess.player.InstanceID == motion.InstanceID {
							ownerX, ownerY, ownerZ = ownerSess.player.X, ownerSess.player.Y, ownerSess.player.Z
							ownerFound = true
						} else if ownerMotion := s.server.findCreatureMotion(motion.Map, motion.InstanceID, ownerGUID); ownerMotion != nil {
							ownerX, ownerY, ownerZ = ownerMotion.X, ownerMotion.Y, ownerMotion.Z
							ownerFound = true
						}
						if ownerFound && distance3D(motion.X, motion.Y, motion.Z, ownerX, ownerY, ownerZ) <= float64(ownerRadius) {
							applyAllyAura(ownerGUID)
						}
					}
				}
				if chainJumps := chainHitsForEffect(i); len(chainJumps) > 0 {
					for _, chainGUID := range chainJumps {
						cSpell, cEffect := petAuraRankRow(spell, i, petAuraScaleDownranks, chainGUID)
						cDurationMs := petAuraDuration(s.server, cSpell, motion)
						cVictimGUID := resolveReflectTarget(chainGUID)
						if cVictimGUID == 0 || immuneSet[chainGUID] || missedTarget(chainGUID) || !auraTargetKept(chainGUID) {
							continue
						}
						var cVictim combatTarget
						if ct, ok := s.getCombatTarget(effCtx, cVictimGUID); ok {
							cVictim = ct
						}
						cAmount := uint32(cEffect.CalcValueForLevel(cSpell, uint32(motion.Level)))
						cAmount = s.petPeriodicApplyDoneLegs(effCtx, motion, cSpell, i, cVictimGUID, cVictim, cAmount)
						if s.applyPetAura(effCtx, motion, cSpell, cEffect, cVictimGUID, cDurationMs, cAmount, petCastMerged, petCastFresh) {
							s.server.recordCreatureChannelHitTarget(motion, spell, cVictimGUID)
						}
					}
				}
			}
		}
	}
	// Spell::_cast (Spell.cpp:3473-3500) delayed branch, pet-path twin of
	// finishSpellCast: Speed > 0 and not channeled defers the HIT phase to
	// the per-target wave ticks (each TargetInfo at its own TimeDelay,
	// handle_delayed, Spell.cpp:3629-3697) — a dst spell lands every
	// target on the first tick (single_missile, Spell.cpp:3656); a
	// reflected primary takes the return trip (outbound + half,
	// Spell.cpp:2184). Each arrival tick revalidates the hit list
	// (handle_delayed, Spell.cpp:3645-3663) and drops the cast when the
	// pet despawned mid-flight (despawned pet's event dies — the
	// ProcReflectDelayed arm's precedent above).
	if spell.Speed > 0 && !isChanneledSpell(spell) {
		// SpellEvent's first DELAYED tick fires at m_delayMoment
		// (Spell.cpp:7640-7646). petDelayMomentMs carries the dst
		// override (SelectSpellTargets :838-839) and skips the pet in
		// the minimum (AddUnitTarget's m_caster != target leg,
		// Spell.cpp:2156-2169), where the old hand-rolled loop let a
		// self hit zero the delay outright.
		timeDelayMs := int(s.petDelayMomentMs(ctx, spell, motion, target, hitTargets))
		if timeDelayMs <= 0 {
			// No resolved hit targets: fall back to the explicit target's
			// travel time.
			timeDelayMs = s.petSpellTargetTimeDelayMs(ctx, spell, motion, targetGUID)
		}
		// Spell::handle_delayed (Spell.cpp:3656): single_missile — a
		// destination spell processes EVERY TargetInfo on the first tick
		// regardless of TimeDelay, so the return-trip leg never applies
		// here; the reflected primary lands with the rest at the dst
		// delay. Without a dst the reflected primary takes the return
		// trip (outbound + half, Spell.cpp:2184).
		singleMissile := target.Flags&protocol.SpellTargetFlagDestLocation != 0
		if reflectedSet[targetGUID] && !singleMissile {
			travelMs := s.petSpellTargetTimeDelayMs(ctx, spell, motion, targetGUID)
			timeDelayMs = travelMs + (travelMs >> 1)
		}
		// Spell::cancel's DELAYED arm (Spell.cpp:3220-3225) needs a
		// handle on the in-flight missile: register the arrival timer
		// on the session BEFORE arming it, so the closure can never
		// fire before its entry exists. Pet casts carry no client
		// castID — executePetSpellWithOptions has no castID parameter,
		// neither do its callers (pets.go, pet AI, login replay), and
		// s.activeCast is the owner's own cast — so the key is minted
		// here as the lowest free uint8 slot in delayedCasts. One entry
		// covers the whole wave chain; each wave re-arms entry.timer
		// under castMu, and the teleport/logout/interrupt cancel arms
		// stop it (interruptDelayedCasts).
		registerPetMissile := func() (*delayedCastEntry, uint8) {
			entry := &delayedCastEntry{spellID: spell.ID, pet: true}
			s.castMu.Lock()
			defer s.castMu.Unlock()
			if s.delayedCasts == nil {
				s.delayedCasts = make(map[uint8]*delayedCastEntry)
			}
			for id := 0; id < 256; id++ {
				if _, taken := s.delayedCasts[uint8(id)]; !taken {
					s.delayedCasts[uint8(id)] = entry
					return entry, uint8(id)
				}
			}
			return nil, 0
		}
		// petMissileAlive is the arrival-tick entry check (player-twin
		// shape, spells.go): a cancelled entry returns false and the
		// wave never runs. The final wave — or a despawned pet's dead
		// chain — drops the entry, like the player arrival closure. A
		// nil entry (no free registry slot) runs unregistered, the bare
		// timer shape.
		petMissileAlive := func(entry *delayedCastEntry, castID uint8, final bool) bool {
			if entry == nil {
				return true
			}
			s.castMu.Lock()
			defer s.castMu.Unlock()
			if s.delayedCasts[castID] != entry {
				return false
			}
			if final {
				delete(s.delayedCasts, castID)
			}
			return true
		}
		// Per-target waves (Spell::handle_delayed, Spell.cpp:3629-3697):
		// without a destination each TargetInfo lands at its own
		// TimeDelay — due targets on this tick, the rest re-planned at
		// GetDelayStart() + next_time (SpellEvent::Execute,
		// Spell.cpp:7596-7650) — instead of the whole cast landing at
		// m_delayMoment. The single timer below stays the HasDst
		// (single_missile) or empty-plan fallback.
		waveTimes, waveDelay := s.petDelayedWavePlan(ctx, spell, motion, target, hitTargets, petConePart.filtered, reflectedSet)
		if len(waveTimes) > 0 {
			snapHitTargets := hitTargets
			snapFiltered := petConePart.filtered
			snapAreaHits := areaHits
			snapAreaCreatureHits := areaCreatureHits
			snapAreaAllyHits := areaAllyHits
			snapAreaAllyCreatureHits := areaAllyCreatureHits
			snapChainHits := chainHits
			snapChainHitsByEffect := chainHitsByEffect
			missileEntry, missileCastID := registerPetMissile()
			var armPetWave func(idx int, delayMs int)
			armPetWave = func(idx int, delayMs int) {
				// Arm under castMu: the entry check, the timer
				// creation and the entry.timer write are atomic
				// against the cancel path's entry.timer read, so a
				// cancel either lands before the arm (no arm) or
				// stops the armed timer — never a bare timer with a
				// live entry.
				s.castMu.Lock()
				if missileEntry != nil && s.delayedCasts[missileCastID] != missileEntry {
					s.castMu.Unlock()
					return
				}
				timer := time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
					if s.server == nil || s.server.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID) == nil {
						// Despawned pet's event dies (the
						// ProcReflectDelayed arm's precedent): drop
						// the entry so the slot frees and no later
						// wave arms.
						petMissileAlive(missileEntry, missileCastID, true)
						return
					}
					if !petMissileAlive(missileEntry, missileCastID, idx == len(waveTimes)-1) {
						return
					}
					// Spell::handle_delayed (Spell.cpp:3640): the delayed
					// phase re-arms the taking window on the SAME Spell
					// object, so each wave tick pushes the captured cast
					// context; the deferred end mirrors the tail
					// (Spell.cpp:3697). Player-twin shape, spells.go.
					if petModOwner != nil && petTaking != nil {
						petModOwner.pushSpellModTaking(petTaking)
						defer petModOwner.endSpellModTaking()
					}
					// Spell::handle_delayed (Spell.cpp:3631): UpdatePointers
					// re-derives the dest from the transport's current
					// position on EVERY delayed tick. The player arrival
					// calls relocateSpellTargetDest once (spells.go); the
					// pet arrival does it per wave. A transport dest is
					// always HasDst, so on this branch the relocate is a
					// no-op (DestTransportGUID is only set with a dest)
					// and the real landing is the single-timer branch
					// below — but the call keeps the tick faithful if
					// that ever changes. dx/dy/dz track the dest by the
					// same delta so dest-based effects follow it. The src
					// re-derives on the same tick (SpellCastTargets::Update,
					// Spell.cpp:480-491); a transport src is always HasSrc,
					// so on this branch it is a no-op the same way.
					prevDest := target.Destination
					target = s.server.relocateSpellTargetDest(target)
					target = s.server.relocateSpellTargetSrc(target)
					if hasDest {
						dx += target.Destination.X - prevDest.X
						dy += target.Destination.Y - prevDest.Y
						dz += target.Destination.Z - prevDest.Z
					}
					tOffset := waveTimes[idx]
					// DoTargetSpellHit (Spell.cpp:2403) reconstructs the
					// launch time as GameTimeMS - TimeDelay per target:
					// each wave anchors on its own t_offset, so the
					// sanctuary/death arms compare against the cast-time
					// launch, not the first wave's.
					waveLaunchMs := gameTimeMS() - uint32(tOffset)
					// Spell::handle_delayed (Spell.cpp:3665-3671) moves
					// every due TargetInfo out of m_UniqueTargetInfo —
					// the per-effect area/chain lists are TargetInfos
					// too, not just the wire list — so the wave scopes
					// them all to the due set: an area/chain member due
					// on a later wave takes nothing on this one, and a
					// member dropped by revalidation takes nothing at
					// all. Every area/chain GUID rides hitTargets, so
					// the wave plan already carries its delay.
					hitTargets = s.revalidateDelayedHitTargets(context.Background(), spell, spellDelayedWaveDue(snapHitTargets, waveDelay, tOffset), waveLaunchMs, len(reflectedSet) > 0, 0, motion.GUID, reflectedSet, launchReflected)
					// An empty-but-present key narrows the effect to
					// nothing this wave (bossConeEffectTargetsFiltered);
					// dropping the key would fall back to the wave's
					// cone derivation over the due hit list.
					dueFiltered := make(map[int][]uint64, len(snapFiltered))
					for effectIdx, list := range snapFiltered {
						dueFiltered[effectIdx] = spellDelayedWaveDue(list, waveDelay, tOffset)
					}
					petConePart.filtered = dueFiltered
					areaHits = spellDelayedWaveDuePos(snapAreaHits, waveDelay, tOffset)
					areaCreatureHits = spellDelayedWaveDue(snapAreaCreatureHits, waveDelay, tOffset)
					areaAllyHits = spellDelayedWaveDuePos(snapAreaAllyHits, waveDelay, tOffset)
					areaAllyCreatureHits = spellDelayedWaveDue(snapAreaAllyCreatureHits, waveDelay, tOffset)
					chainHits = spellDelayedWaveDue(snapChainHits, waveDelay, tOffset)
					dueChainByEffect := make(map[int][]uint64, len(snapChainHitsByEffect))
					for effectIdx, jumps := range snapChainHitsByEffect {
						dueChainByEffect[effectIdx] = spellDelayedWaveDue(jumps, waveDelay, tOffset)
					}
					chainHitsByEffect = dueChainByEffect
					runPetEffects(context.Background(), idx == 0)
					if idx < len(waveTimes)-1 {
						armPetWave(idx+1, waveTimes[idx+1]-waveTimes[idx])
					}
				})
				if missileEntry != nil {
					missileEntry.timer = timer
				}
				s.castMu.Unlock()
			}
			armPetWave(0, waveTimes[0])
		} else if timeDelayMs > 0 {
			launchMs := gameTimeMS() - uint32(timeDelayMs)
			missileEntry, missileCastID := registerPetMissile()
			timer := time.AfterFunc(time.Duration(timeDelayMs)*time.Millisecond, func() {
				if s.server == nil || s.server.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID) == nil {
					petMissileAlive(missileEntry, missileCastID, true)
					return
				}
				if !petMissileAlive(missileEntry, missileCastID, true) {
					return
				}
				// Spell::handle_delayed (Spell.cpp:3640): the delayed phase
				// re-arms the taking window on the SAME Spell object — the
				// cast-phase m_appliedMods registrations survive, so the
				// arrival tick pushes the captured cast context instead of
				// opening a fresh registry. The launch window closed when
				// executePetSpellWithOptions returned, so without this the
				// effect-time ApplySpellMod legs (damage, chain multiplier,
				// crit chance) would read a nil window: PCT crit/GCD mods
				// gated on cast-time registration would be skipped and
				// arrival-time mods would never register into the cast's
				// registry. The deferred end mirrors the tail
				// (Spell.cpp:3697). Player-twin shape, spells.go:20637.
				if petModOwner != nil && petTaking != nil {
					petModOwner.pushSpellModTaking(petTaking)
					defer petModOwner.endSpellModTaking()
				}
				// Spell::m_hitMask (Spell.cpp:2603): no reset here — the
				// pet path never reads s.castProcHitMask (its proc
				// helpers carry per-target masks; the FINISH/CAST-phase
				// readers run on the player path only), so there is
				// nothing to save/restore around the arrival effects.
				// Spell::handle_delayed (Spell.cpp:3631): UpdatePointers
				// re-derives the dest from the transport's current
				// position at missile arrival, so a delayed dest lands
				// where the transport is now, not where it was at cast.
				// The src is re-derived the same way
				// (SpellCastTargets::Update, Spell.cpp:480-491).
				prevDest := target.Destination
				target = s.server.relocateSpellTargetDest(target)
				target = s.server.relocateSpellTargetSrc(target)
				if hasDest {
					dx += target.Destination.X - prevDest.X
					dy += target.Destination.Y - prevDest.Y
					dz += target.Destination.Z - prevDest.Z
				}
				// Pet-shape revalidation: the pet list holds reflector GUIDs
				// (the retarget happens at effect time), so the launch
				// reflected set identifies reflected entries and the pet
				// GUID is the caster for the PreprocessSpellHit arms
				// (immunity/evade read the pet, death/sanctuary read the
				// reflector). reflectSourceGUID is unused in this shape —
				// there is no caster-GUID entry to remap — so it stays 0.
				hitTargets = s.revalidateDelayedHitTargets(context.Background(), spell, hitTargets, launchMs, len(reflectedSet) > 0, 0, motion.GUID, reflectedSet, launchReflected)
				runPetEffects(context.Background(), true)
			})
			if missileEntry != nil {
				s.castMu.Lock()
				if s.delayedCasts[missileCastID] == missileEntry {
					missileEntry.timer = timer
				}
				s.castMu.Unlock()
			}
		} else {
			runPetEffects(ctx, true)
		}
	} else {
		runPetEffects(ctx, true)
	}
	if !triggered {
		now := time.Now()
		s.recordPetSpellCooldown(motion, spell, now)
		// Spell::prepare (Spell.cpp:3197): a non-triggered cast triggers
		// the global cooldown unless TRIGGERED_IGNORE_GCD — Go's
		// triggered models TRIGGERED_FULL_MASK, which carries it. A
		// deferred fire skips this: its GCD already triggered at t0,
		// in the prepare deferral above.
		if !deferredFire {
			s.server.triggerPetGlobalCooldown(motion, spell, now)
		}
	}
	// Spell::_cast spell_linked_spell tail (Spell.cpp:3503-3512): type-0 rows
	// fire at cast completion for pet casters too — the twin is shared with
	// the creature path (pets are creature motions, and the linked cast is
	// triggered, so the pet/creature path split is inert there). No
	// triggered exemption in C++, so this runs for triggered casts as well.
	s.server.fireCreatureSpellLinkedTriggers(ctx, motion, spell.ID, targetGUID)
	// Spell::_cast modOwner tail (Spell.cpp:3514-3522): the cheat-cooldown
	// reset on the owner's session. No triggered exemption in C++.
	s.resetPetSpellCooldownCheat(motion, spell.ID)
	// Spell::_cast "Handle procs on cast" tail (Spell.cpp:3525-3545): the
	// PHASE_CAST proc leg fires for pet casters too — C++ runs
	// Unit::ProcSkillsAndAuras on m_originalCaster (the pet motion here),
	// with no triggered exemption. Pet self-buffs land in
	// activeCreatureAuras under creatureAuraKeyForMotion(motion):
	// getCombatTarget resolves the pet through findCreatureMotionLocked,
	// carrying the motion's Map/InstanceID with the pet GUID, and the pet
	// cast-aura key (pets.go) is the same {Map, InstanceID, petGUID} —
	// so the shared creature proc loop scans the right index. Placed
	// after the modOwner arm, matching the C++ tail order
	// (spell_linked -> modOwner -> procs).
	s.server.fireCreatureCastPhaseAuraProcs(ctx, motion, spell.ID, triggered)
	return true
}

func casterLevel(motion *creatureMotion) uint32 {
	if motion == nil || motion.Level == 0 {
		return 1
	}
	return motion.Level
}

// applyPetAuraScaling mirrors the AddUnitTarget ScaleAura arm
// (Spell.cpp:2115-2150) and the SelectTargets removal leg (Spell.cpp:807-830)
// for a pet caster. casterGUID is the pet's own GUID — the C++ self-cast
// exemption keys on m_caster, not on the pet's owner. For every hit target
// other than the caster whose effect mask is exactly the aura-scale mask,
// the target passes the min-level check when targetLevel+10 reaches the
// first rank's SpellLevel; failing targets drop from the hit list, and when
// every target is dropped the cast fails with SPELL_FAILED_LOWLEVEL
// (Spell.cpp:827-830), reported via failed. Targets whose level cannot be
// resolved are kept unscaled. Passing lower-level targets are recorded in
// the returned map with their downranked spell row — the PreprocessSpellHit
// scaleAura leg (Spell.cpp:2780-2795) that applies the aura with the
// rank-appropriate SpellInfo and basepoints.
func (s *session) applyPetAuraScaling(ctx context.Context, spell wotlk.Spell, casterGUID uint64, mask uint8, hitTargets []uint64) ([]uint64, map[uint64]wotlk.Spell, bool) {
	var targetMask uint8
	for i := range spell.Effects {
		if spell.Effects[i].Effect != 0 {
			targetMask |= 1 << uint(i)
		}
	}
	var firstLevel uint32
	if s.server != nil && s.server.Data != nil {
		if fr, found, _ := s.server.Data.Spell(s.server.spellFirstRank(spell.ID)); found {
			firstLevel = fr.SpellLevel
		}
	}
	downranks := make(map[uint64]wotlk.Spell)
	kept := make([]uint64, 0, len(hitTargets))
	for _, guid := range hitTargets {
		if guid == 0 || guid == casterGUID || targetMask != mask {
			kept = append(kept, guid)
			continue
		}
		level, ok := s.auraScaleTargetLevel(ctx, guid)
		if !ok || uint32(level)+10 < firstLevel {
			continue
		}
		if s.server != nil {
			if ds, ok := s.server.spellAuraRankForLevel(spell.ID, level); ok && ds.ID != spell.ID {
				downranks[guid] = ds
			}
		}
		kept = append(kept, guid)
	}
	if len(hitTargets) > 0 && len(kept) == 0 {
		return nil, nil, true
	}
	return kept, downranks, false
}

// petAuraRankRow mirrors the Spell::PreprocessSpellHit scaleAura leg
// (Spell.cpp:2780-2795) on the pet path: a target whose aura scales takes
// the aura from the rank-appropriate row. The spellAuraRankForLevel twin
// already enforced the effect-type match across all three effects, falling
// back to the cast row on mismatch, so the downrank row is safe to index
// directly.
func petAuraRankRow(spell wotlk.Spell, effectIdx int, downranks map[uint64]wotlk.Spell, targetGUID uint64) (wotlk.Spell, wotlk.SpellEffect) {
	if ds, ok := downranks[targetGUID]; ok {
		return ds, ds.Effects[effectIdx]
	}
	return spell, spell.Effects[effectIdx]
}

// petAuraDuration resolves the DBC duration for one pet-path aura
// application from the (possibly downranked) spell row, mirroring the
// Aura::CalcMaxDuration duration-entry leg (SpellAuras.cpp:871-886).
func petAuraDuration(s *Server, spell wotlk.Spell, motion *creatureMotion) uint32 {
	var comboPoints int32
	if motion != nil {
		comboPoints = int32(motion.comboPoints)
	}
	if s != nil {
		if duration, found := calcSpellDuration(s.Data, spell, comboPoints); found && duration > 0 {
			return uint32(duration)
		}
	}
	return 0
}

// petCastFreshKey keys the fresh-record marker by spell as well as target:
// one deferred pet execution can apply several spells (weapon-proc,
// chain, area legs) to the same target, and a suppressed later effect of
// one spell must roll back only that spell's record — never a
// pre-existing record of another spell.
type petCastFreshKey struct {
	spellID    uint32
	targetGUID uint64
}

func (s *session) applyPetAura(ctx context.Context, caster *creatureMotion, spell wotlk.Spell, effect wotlk.SpellEffect, targetGUID uint64, durationMs, amount uint32, castMerged map[uint64]struct{}, castFresh map[petCastFreshKey]struct{}) bool {
	return s.applyPetAuraWithSource(ctx, caster, spell, effect, targetGUID, durationMs, int32(amount), ownerPetAuraKey{}, 0, false, castMerged, castFresh)
}

func (s *session) applyPetAuraWithSource(ctx context.Context, caster *creatureMotion, spell wotlk.Spell, effect wotlk.SpellEffect, targetGUID uint64, durationMs uint32, amount int32, source ownerPetAuraKey, sourceDamage int32, removeOnChange bool, castMerged map[uint64]struct{}, castFresh map[petCastFreshKey]struct{}) bool {
	if s == nil || s.server == nil || caster == nil || targetGUID == 0 {
		return false
	}
	// Spell::CheckEffectTarget charm arm (Spell.cpp:7395-7412) at
	// AddUnitTarget time (Spell.cpp:2097-2100) — see checkEffectTargetCharm.
	// Pet casts are direct spell hits; no persistent-area-aura application
	// flows through this funnel.
	if !s.checkEffectTargetCharm(spell, effect, caster.GUID, targetGUID) {
		return false
	}
	effectMask, recalculateMask := PetAuraEffectMask(spell), uint8(0)
	var amounts, baseAmounts [3]int32
	for index, candidate := range spell.Effects {
		if effectMask&(1<<uint(index)) == 0 {
			continue
		}
		bit := uint8(1 << uint(index))
		amounts[index], baseAmounts[index] = candidate.CalcValueForLevel(spell, uint32(caster.Level)), candidate.BasePoints
		if candidate == effect {
			amounts[index] = amount
		}
		if auraEffectCanBeRecalculated(candidate.Aura) {
			recalculateMask |= bit
		}
	}
	if effectMask == 0 {
		return false
	}
	positive := !isHarmfulAura(effect.Aura)
	// Aura::SaveCasterInfo / CalcPeriodicCritChance
	// (SpellAuras.cpp:494-510): the stored crit chance is the
	// spell-mod owner's SpellCritChanceDone (periodic), gated by
	// CanPeriodicTickCrit(modOwner) — a guardian/wild caster has no
	// mod owner and stores 0. periodicCritChanceForAura carries the
	// gate and the percent units the player apply sites store
	// (calculateSpellCritChance(mask, spell, true) * 100). Computed
	// before either target lock is taken.
	var critChance float32
	if modOwner := s.server.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID); modOwner != nil {
		critChance = modOwner.periodicCritChanceForAura(spell, targetGUID, uint8(normalizeSchoolMask(spell.SchoolMask)))
	}
	periodMs := effect.AuraPeriod
	if periodMs == 0 && (effect.Aura == 3 || effect.Aura == 8 || effect.Aura == 23 || effect.Aura == 24 || effect.Aura == 89) {
		periodMs = 3000
	}
	// AuraEffect::CalculatePeriodic (SpellAuraEffects.cpp:596-599): a pet
	// caster's SPELLMOD_ACTIVATION_TIME mods fold through the spellmod owner
	// (the pet's owner; nil for a possessed wild caster). The haste legs read
	// the pet's own UNIT_MOD_CAST_SPEED, which has no Go model.
	if periodMs > 0 {
		modOwner := s.server.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
		periodMs = uint32(max(modOwner.applySpellMod(spell, spellModActivationTime, int32(periodMs)), 1))
	}
	// Spell::PreprocessSpellHit diminishing leg (Spell.cpp:2796-2835)
	// for a pet cast: the source resolves through the pet's owner
	// (Unit.cpp:9046-9062), so a player-owned pet's CC takes the PvP
	// duration cap and diminishes on player and creature targets alike
	// (DRTYPE_ALL on wild creatures, DRTYPE_PLAYER on DR-affected
	// targets, taunt ladder on TAUNT_DIMINISH creatures). Once per
	// cast; owner-pet-aura applies (source.SpellID != 0) are AddAura
	// legs and take no preprocess. Pet casts are not aura-triggered,
	// so the non-triggered group variant applies.
	var drGroup DiminishingGroup
	drPreprocessed := false
	var drTargetMotion *creatureMotion
	if !positive && source.SpellID == 0 {
		drLaterEffect := false
		if castMerged != nil {
			if _, merged := castMerged[targetGUID]; merged {
				if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
					if rec := ts.activeAuras[spell.ID]; rec != nil && rec.DRGroup != DiminishingNone {
						drLaterEffect = true
						durationMs = rec.DurationMs
					}
				} else {
					key := creatureAuraKey{Map: caster.Map, InstanceID: caster.InstanceID, GUID: targetGUID}
					s.server.auraMu.Lock()
					if rec := s.server.activeCreatureAuras[key][spell.ID]; rec != nil && rec.DRGroup != DiminishingNone {
						drLaterEffect = true
						durationMs = rec.DurationMs
					}
					s.server.auraMu.Unlock()
				}
			}
		}
		if !drLaterEffect {
			drPreprocessed = true
			var ok bool
			if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
				drGroup, durationMs, ok = ts.diminishingPreprocessPlayer(spell, durationMs, s.server.diminishingSource(caster.Map, caster.InstanceID, caster.GUID), false)
			} else if drTargetMotion = s.server.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID); drTargetMotion != nil {
				drGroup, durationMs, ok = s.server.creatureDiminishingPreprocess(drTargetMotion, spell, durationMs, caster.GUID, false)
			} else {
				ok = true
			}
			if !ok {
				// Diminished to 0: SPELL_MISS_IMMUNE
				// (Spell.cpp:2832-2835); the incr already ran.
				return false
			}
		}
	}
	if durationMs > 0 {
		mechMask := spellMechanicMaskByEffectMask(spell, spellWholeAuraEffectMask(spell))
		dispel := int32(spell.DispelType)
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			durationMs = applyModSpellDuration(durationMs, spell, positive,
				ts.totalAuraModifierByMechanicMask(spellAuraMechanicDurationMod, mechMask),
				ts.maxNegativeAuraModifierByMechanicMask(spellAuraMechanicDurationModNotStack, mechMask),
				ts.totalAuraModifierByMiscValue(spellAuraModDurationByDispel, dispel),
				ts.maxNegativeAuraModifierByMiscValue(spellAuraModDurationByDispelNotStack, dispel))
			durationMs = ts.modSpellDurationPositiveLegs(durationMs, spell, positive, caster.GUID == targetGUID)
		} else {
			targetKey := creatureAuraKey{Map: caster.Map, InstanceID: caster.InstanceID, GUID: targetGUID}
			var total232 int32
			for _, amount := range creatureAuraModifiersByMechanicMask(s.server, targetKey, spellAuraMechanicDurationMod, mechMask) {
				total232 += amount
			}
			durationMs = applyModSpellDuration(durationMs, spell, positive, total232,
				creatureMaxNegativeAuraModifierByMechanicMask(s.server, targetKey, spellAuraMechanicDurationModNotStack, mechMask),
				s.server.creatureAuraTypeSumByMisc(targetKey, spellAuraModDurationByDispel, dispel),
				creatureMaxNegativeAuraModifierByMiscValue(s.server, targetKey, spellAuraModDurationByDispelNotStack, dispel))
		}
	}
	if targetSess := s.server.findSessionByGUID(targetGUID); targetSess != nil && targetSess.player != nil {
		// Aura::_casterInfo.ApplyResilience (SpellAuras.cpp:450): captured at
		// aura creation from the live caster's Unit::CanApplyResilience, read
		// at every periodic tick (SpellAuras.h:167). Computed before castMu.
		applyResilience := s.casterCanApplyResilience(caster.GUID)
		targetSess.castMu.Lock()
		if targetSess.activeAuras == nil {
			targetSess.activeAuras = make(map[uint32]*activeAura)
		}
		if targetSess.auras == nil {
			targetSess.auras = make(map[uint32]struct{})
		}
		if targetSess.auraSlots == nil {
			targetSess.auraSlots = make(map[uint32]uint8)
		}
		// Unit::IsHighestExclusiveAura (Unit.cpp:13991): a fresh aura whose
		// effect is strictly lower than an existing EXCLUSIVE_HIGHEST peer
		// is never applied (SpellAuras.cpp:696, addUnit=false; Unit.cpp:3648
		// removes it before the no-stack purge). Evaluated before the
		// same-spell replacement below so a suppressed pet cast keeps the
		// existing aura.
		highest := s.server.exclusiveHighestVerdict(spell, effect, amount, targetGUID, targetSess.activeAuras, false, nil)
		if highest.suppressed {
			targetSess.castMu.Unlock()
			// Whole-aura suppression (Unit.cpp:13991, :3648): a later effect
			// of this cast is strictly lower than an EXCLUSIVE_HIGHEST peer,
			// so the aura never applies — an earlier effect of the same cast
			// already created the record, roll it back. Only a record this
			// cast created is removed; a pre-existing record stays (its
			// refresh was already merged). The earlier effect's no-stack
			// purges and wire packets stand — C++ runs none of them — so
			// this is a removal of the wrongly-applied aura, not a full
			// pre-scan; the pre-scan shape (boss_ai.go) is unreachable here
			// because this funnel takes one effect per call.
			if castFresh != nil {
				if _, ok := castFresh[petCastFreshKey{spell.ID, targetGUID}]; ok {
					delete(castFresh, petCastFreshKey{spell.ID, targetGUID})
					targetSess.removeAura(spell.ID)
				}
			}
			return false
		}
		if previous := targetSess.activeAuras[spell.ID]; previous != nil && !previous.Stopped && !auraReplacesExistingCaster(spell, previous, caster.GUID, 0, false) {
			// Spell::DoSpellEffectHit (Spell.cpp:2842): only the first aura
			// effect per (cast, target) runs the merge — later effects only
			// AddStaticApplication, refreshing their own basepoints/amounts.
			// Go's per-effect sweep would otherwise run the ModStackAmount(+1)
			// merge once per aura effect, so a re-cast of a stackable
			// multi-effect pet aura would reach max stacks N× too fast, and
			// the trailing effect's scalar refresh would overwrite the
			// ticking effect's amount. The applyAuraToTarget twin of this
			// arm (spells.go:41310) and the serverApply twin (boss_ai.go:10307)
			// carry the same firstMerge gate; a nil map keeps the old
			// always-first-merge behavior for single-effect callers.
			firstMerge := true
			if castMerged != nil {
				if _, ok := castMerged[targetGUID]; ok {
					firstMerge = false
				} else {
					castMerged[targetGUID] = struct{}{}
				}
			}
			if !firstMerge {
				refreshLaterAuraEffectBasepoints(previous, spell, effect, uint32(amount))
				newEffectBit := previous.EffectMask&spellEffectMask(spell, effect) == 0
				previous.EffectMask |= spellEffectMask(spell, effect)
				targetSess.castMu.Unlock()
				if newEffectBit {
					// Control handler -> SetControlled
					// (SpellAuraEffects.cpp:2803-2845), the session
					// merge twin, through the mask-gated helper.
					targetSess.applyPlayerControlAuraEffect(effect.Aura)
				}
				return true
			}
			// Unit::_TryStackingOrRefreshingExistingAura (Unit.cpp:3326) -> Aura::ModStackAmount(+1)
			// (SpellAuras.cpp:1030): a re-cast by the same pet merges into the existing aura
			// instead of replacing it — one more stack, clamped to the spell's stack amount
			// (1 when not stackable), charges reset to max, duration refreshed, amounts
			// recalculated from the new cast's basepoints at the new stack. The old
			// replace-here arm reset a stackable aura to a single stack on every re-cast.
			maxStack := int32(spell.StackAmount)
			if maxStack == 0 {
				maxStack = 1
			}
			cur := int32(previous.StackCount)
			if cur == 0 {
				cur = 1
			}
			if cur++; cur > maxStack {
				cur = maxStack
			}
			stackCount := uint8(cur)
			previous.StackCount = stackCount
			previous.RemainingCharges = s.server.calcAuraMaxCharges(spell, targetSess.player.Map, targetSess.player.InstanceID, caster.GUID)
			refreshAuraEffectBasepoints(previous, spell, effect, uint32(amount))
			previous.DurationMs = durationMs
			// SetDiminishGroup on refresh (Spell.cpp:2882); no stack move.
			if drPreprocessed {
				previous.DRGroup = drGroup
			}
			previous.RemainingMs = durationMs
			previous.DurationUpdatedAt = time.Now()
			// Spell.cpp:2854 resetPeriodicTimer gate, same as the player-cast merge:
			// a stackable re-cast keeps the periodic countdown, a non-stackable
			// direct re-cast restarts it.
			resetPeriodic := spell.StackAmount < 2 && s.triggeredNoProcEvents == 0
			if previous.Timer != nil {
				previous.Timer.Stop()
				previous.Timer = nil
			}
			previous.PeriodMs = periodMs
			previous.TickCount = 0
			if resetPeriodic && previous.TickTimer != nil {
				previous.TickTimer.Stop()
				previous.TickTimer = nil
			}
			if auraUpkeepNeeded(spell) {
				targetSess.scheduleAuraUpkeepLocked(previous)
			}
			slot, effectMask := previous.Slot, previous.EffectMask
			targetSess.castMu.Unlock()
			// Control-handler merge leg: mask-gated, so a refresh of
			// an installed state re-sends nothing.
			targetSess.applyPlayerControlAuraEffect(effect.Aura)
			if resetPeriodic && previous.PeriodMs > 0 {
				targetSess.schedulePlayerPeriodicTickInitial(previous, previous.PeriodMs, periodicTickInitialDelay(spell, previous.PeriodMs))
			}
			if durationMs > 0 && durationMs < 18000000 {
				targetSess.castMu.Lock()
				previous.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() { targetSess.expirePlayerAura(spell.ID) })
				targetSess.castMu.Unlock()
			}
			wireStack := stackCount
			if spell.StackAmount == 0 && spell.ProcCharges > 0 {
				wireStack = previous.RemainingCharges
			}
			wireMax, wireDuration := auraWireDurations(spell, durationMs, durationMs)
			packet := protocol.BuildAuraUpdateWithStackEffect(targetGUID, caster.GUID, slot, spell.ID, false, positive, wireMax, wireDuration, previous.StoredCasterLevel, wireStack, effectMask)
			_ = targetSess.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet, true)
			s.server.broadcastToVisibleSetFromSession(targetSess, uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet)
			return true
		}
		if previous := targetSess.activeAuras[spell.ID]; previous != nil {
			previous.Stopped = true
			if previous.Timer != nil {
				previous.Timer.Stop()
			}
			if previous.TickTimer != nil {
				previous.TickTimer.Stop()
			}
			s.server.unregisterSingleCastAura(previous)
			if previous.DRGroup != DiminishingNone {
				targetSess.applyDiminishingAura(previous.DRGroup, false)
				previous.DRGroup = DiminishingNone
			}
		}
		slot, found := targetSess.auraSlots[spell.ID]
		if !found {
			// Visible-aura slot (AuraApplication::_Init,
			// SpellAuras.cpp:69-78): the first free slot, like the
			// sibling player apply paths — the len() stamp collided
			// with a live aura's slot once one had been removed.
			used := make(map[uint8]bool)
			for _, sl := range targetSess.auraSlots {
				used[sl] = true
			}
			// AuraApplication::_Init (SpellAuras.cpp:69-78) scans 0..MAX_AURAS-1
			// (255); 255 is the no-slot sentinel when the table is full.
			freeSlot := uint8(255)
			for sl := uint8(0); sl < 255; sl++ {
				if !used[sl] {
					freeSlot = sl
					break
				}
			}
			slot = freeSlot
			targetSess.auraSlots[spell.ID] = slot
		}
		aura := &activeAura{SpellID: spell.ID, DispelType: spell.DispelType, Mechanic: spell.Mechanic, AuraType: effect.Aura, EffectMask: effectMask, RecalculateMask: recalculateMask, CasterGUID: caster.GUID, TargetGUID: targetGUID, SchoolMask: spell.SchoolMask, MiscValue: effect.MiscValue, Amount: uint32(amount), Amounts: amounts, ApplyResilience: applyResilience, CritChance: critChance, BaseAmounts: baseAmounts, DurationMs: durationMs, PeriodMs: periodMs, RemainingMs: durationMs, Slot: slot, Positive: positive, CasterLevel: uint8(casterLevel(caster)), StoredCasterLevel: uint8(casterLevel(caster)), AuraInterruptFlags: spell.AuraInterruptFlags, TriggerSpell: effect.TriggerSpell, StackAmount: spell.StackAmount, HideDuration: spell.AttributesEx5&spellAttr5HideDuration != 0, StackCount: 1, OwnerPetAura: source.SpellID != 0, OwnerPetAuraSourceSpell: source.SpellID, OwnerPetAuraSourceEffect: source.EffectIndex, OwnerPetAuraSourceDamage: sourceDamage, OwnerPetAuraRemoveOnChange: removeOnChange, DRGroup: drGroup}
		targetSess.activeAuras[spell.ID] = aura
		if aura.DRGroup != DiminishingNone {
			targetSess.applyDiminishingAura(aura.DRGroup, true)
		}
		// Spell::DoSpellEffectHit (Spell.cpp:2842): the fresh apply marks
		// this (cast, target) merged, so the next effect of the same cast
		// takes the later-effect arm instead of the full merge — the
		// applyAuraToTarget twin of this mark (spells.go:41716).
		if castMerged != nil {
			castMerged[targetGUID] = struct{}{}
		}
		// The fresh marker lets a later effect's whole-aura suppress
		// (Unit.cpp:13991) roll this record back; a merge never sets it.
		if castFresh != nil {
			castFresh[petCastFreshKey{spell.ID, targetGUID}] = struct{}{}
		}
		targetSess.auras[spell.ID] = struct{}{}
		// Unit::_AddAura single-target dance (Unit.cpp:3397-3420).
		var scPurge []singleCastEntry
		if spellIsSingleTarget(spell) {
			scPurge = s.server.registerSingleCastAura(spell, aura)
		}
		// Unit::_RemoveNoStackAurasDueToAura (Unit.cpp:3640): pet casts run
		// the same no-stack purge as player casts — the rank-chain term
		// (Aura::CanStackWith, SpellAuras.cpp:1994-2004), the spell-group
		// exclusive terms (SpellAuras.cpp:1924-1932), the spell-specific
		// exclusivity gates (SpellAuras.cpp:1914-1921), the EXCLUSIVE_HIGHEST
		// comparisons (Unit.cpp:13991), and the _AddAura single-target
		// dance (Unit.cpp:3397-3420) — keyed by the casting creature's
		// GUID, not the owner's.
		purgeIDs := s.server.rankChainNoStackPurge(spell, caster.GUID, aura.ItemGUID, targetSess.activeAuras)
		purgeIDs = append(purgeIDs, s.server.spellGroupNoStackPurge(spell, caster.GUID, targetSess.activeAuras)...)
		purgeIDs = append(purgeIDs, s.server.spellSpecificNoStackPurge(spell, caster.GUID, targetSess.activeAuras)...)
		purgeIDs = append(purgeIDs, s.server.singleTargetNoStackPurge(spell, caster.GUID, targetSess.activeAuras)...)
		if targetSess.player != nil {
			purgeIDs = append(purgeIDs, s.server.controlVehicleNoStackPurge(spell, caster.GUID, targetSess.activeAuras, s.server.getVehicleKit(targetSess.player.Map, targetSess.player.InstanceID, targetGUID))...)
		}
		purgeIDs = append(purgeIDs, highest.purge...)
		targetSess.castMu.Unlock()
		// No-stack purge on apply: AURA_REMOVE_BY_DEFAULT, not BY_EXPIRE.
		for _, purgeID := range purgeIDs {
			targetSess.removeAura(purgeID.spellID)
		}
		for _, e := range scPurge {
			s.expireSingleCastEntry(e)
		}
		// Pet-cast twin of the player apply funnel's immunity arms, per
		// fresh-apply effect (merges never re-run the C++ handlers):
		// SpellInfo::ApplyAllSpellImmunitiesTo dispel arms
		// (SpellInfo.cpp:2860-2920) plus the HandleAuraModSchoolImmunity
		// flag arms and UNIT_FLAG_IMMUNE set (SpellAuraEffects.cpp:3185-3199).
		dispelAurasOnImmunityApply(targetSess, spell, effect)
		if effect.Aura == spellAuraSchoolImmunity && (effect.MiscValue == spellSchoolMaskNormal ||
			(spell.AttributesEx&spellAttr1DispelAurasOnImmunity != 0 &&
				spell.AttributesEx1&spellAttr2DamageReducedShield != 0)) {
			targetSess.removeAurasWithInterruptFlags(auraInterruptFlagImmuneOrLostSelection)
		}
		if effect.Aura == spellAuraSchoolImmunity && targetSess.player != nil {
			targetSess.player.UnitFlags |= unitFlagImmune
			targetSess.sendPlayerUnitFlagsUpdate()
			if targetSess.server != nil {
				targetSess.server.suppressThreatForSchoolImmuneVictim(targetSess.player.Map, targetSess.player.InstanceID, targetSess.playerGUID, targetSess.isImmuneToDamage(spellSchoolMaskNormal))
			}
		}
		// AuraEffect::HandleAuraModDmgImmunity (SpellAuraEffects.cpp:3211-3212):
		// a fresh 40 effect re-evaluates threat suppression on the
		// target's attackers; only the 39 handler sets UNIT_FLAG_IMMUNE.
		// The gate folds the live 40 misc mask, so a NORMAL-covering
		// 40 effect suppresses exactly like a 39 one.
		if effect.Aura == spellAuraDamageImmunity && targetSess.player != nil {
			if targetSess.server != nil {
				targetSess.server.suppressThreatForSchoolImmuneVictim(targetSess.player.Map, targetSess.player.InstanceID, targetSess.playerGUID, targetSess.isImmuneToDamage(spellSchoolMaskNormal))
			}
		}
		// The control handlers (SpellAuraEffects.cpp:2803-2845) ->
		// Unit::SetControlled on a fresh pet-cast effect, through the
		// mask-gated funnel helper (spells.go): stun/root/fear/confuse
		// reach the player dispatch bodies. The remove leg rides
		// targetSess.removeAura -> removeAuraWithMode's per-state
		// dispatch (spells.go), so no pet-side remove twin is needed.
		targetSess.applyPlayerControlAuraEffect(effect.Aura)
		// AuraEffect::HandleModConfuse (SpellAuraEffects.cpp:2812) and
		// HandleAuraModStun (:2834): a fresh confuse or breakable-stun
		// effect re-evaluates threat suppression on the target's
		// attackers (see suppressThreatForControlledVictim).
		if (effect.Aura == spellAuraModConfuse || effect.Aura == spellAuraModStun) && targetSess.player != nil {
			controlled := targetSess.hasAuraType(spellAuraModConfuse)
			if !controlled {
				targetSess.castMu.Lock()
				controlled = breakableStunAuraPresent(targetSess.activeAuras)
				targetSess.castMu.Unlock()
			}
			if targetSess.server != nil {
				targetSess.server.suppressThreatForControlledVictim(targetSess.player.Map, targetSess.player.InstanceID, targetSess.playerGUID, controlled)
			}
		}
		wireMax, wireDuration := auraWireDurations(spell, durationMs, durationMs)
		packet := protocol.BuildAuraUpdateWithStackEffect(targetGUID, caster.GUID, slot, spell.ID, false, positive, wireMax, wireDuration, aura.StoredCasterLevel, 1, aura.EffectMask)
		_ = targetSess.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet, true)
		s.server.broadcastToVisibleSetFromSession(targetSess, uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet)
		if periodMs > 0 {
			targetSess.schedulePlayerPeriodicTickInitial(aura, periodMs, periodicTickInitialDelay(spell, periodMs))
		}
		if durationMs > 0 && durationMs < 18000000 {
			aura.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() { targetSess.expirePlayerAura(spell.ID) })
		}
		return true
	}
	target, ok := s.getCombatTarget(ctx, targetGUID)
	if !ok || target.Health == 0 {
		return false
	}
	targetKey := creatureAuraKeyForTarget(target)
	// AuraEffect::HandleAuraModScale (SpellAuraEffects.cpp:2139): a
	// MOD_SCALE/MOD_SCALE_2 application or amount refresh recomputes
	// the target's object scale (Unit::RecalculateObjectScale,
	// Unit.cpp:10593-10598). The remove path (spells.go) already
	// recalculates; the add path never did (strip-95 U14 residual).
	// Called only after auraMu is released: the recalc takes motionMu
	// briefly, then auraMu for the live aura sum.
	recalculateScale := func() {
		if effect.Aura != spellAuraModScale && effect.Aura != spellAuraModScale2 {
			return
		}
		if motion := s.server.findCreatureMotion(targetKey.Map, targetKey.InstanceID, targetGUID); motion != nil {
			s.server.recalculateCreatureObjectScale(motion)
		}
	}
	// Aura::_casterInfo.ApplyResilience (SpellAuras.cpp:450): captured at
	// aura creation from the live caster's Unit::CanApplyResilience.
	// Computed before auraMu is taken.
	applyResilience := s.casterCanApplyResilience(caster.GUID)
	s.server.auraMu.Lock()
	if s.server.activeCreatureAuras == nil {
		s.server.activeCreatureAuras = make(map[creatureAuraKey]map[uint32]*activeAura)
	}
	if s.server.activeCreatureAuras[targetKey] == nil {
		s.server.activeCreatureAuras[targetKey] = make(map[uint32]*activeAura)
	}
	if s.server.creatureAuras == nil {
		s.server.creatureAuras = make(map[creatureAuraKey]map[uint32]struct{})
	}
	if s.server.creatureAuras[targetKey] == nil {
		s.server.creatureAuras[targetKey] = make(map[uint32]struct{})
	}
	// Unit::IsHighestExclusiveAura (Unit.cpp:13991): a fresh aura whose
	// effect is strictly lower than an existing EXCLUSIVE_HIGHEST peer
	// is never applied (SpellAuras.cpp:696, addUnit=false; Unit.cpp:3648
	// removes it before the no-stack purge).
	highest := s.server.exclusiveHighestVerdict(spell, effect, amount, targetGUID, s.server.activeCreatureAuras[targetKey], false, nil)
	if highest.suppressed {
		s.server.auraMu.Unlock()
		// Whole-aura suppression (Unit.cpp:13991, :3648): see the
		// player-target branch above — roll back a record an earlier
		// effect of this cast created; a pre-existing record stays.
		if castFresh != nil {
			if _, ok := castFresh[petCastFreshKey{spell.ID, targetGUID}]; ok {
				delete(castFresh, petCastFreshKey{spell.ID, targetGUID})
				s.server.removeCreatureAura(targetKey, spell.ID)
			}
		}
		return false
	}
	// Unit::_TryStackingOrRefreshingExistingAura (Unit.cpp:3326) -> Aura::ModStackAmount(+1)
	// (SpellAuras.cpp:1030): a re-cast by the same pet merges into the existing aura
	// instead of replacing it — one more stack, clamped to the spell's stack amount
	// (1 when not stackable), charges reset to max, duration refreshed, amounts
	// recalculated from the new cast's basepoints at the new stack. The old
	// replace-here arm reset a stackable aura to a single stack on every re-cast.
	// A previous aura from another caster keeps the replace path below (C++ finds
	// no same-caster aura to merge into, and the no-stack purge removes it) —
	// unless the shared auraReplacesExistingCaster rule keeps the merge (a
	// spell that stacks on one slot with different casters, a multi-slot,
	// channeled, periodic or enchant-proc-different-item re-cast, where C++
	// keeps both instances and Go's one record merges).
	if previous := s.server.activeCreatureAuras[targetKey][spell.ID]; previous != nil && !previous.Stopped && !auraReplacesExistingCaster(spell, previous, caster.GUID, 0, false) {
		// Spell::DoSpellEffectHit (Spell.cpp:2842): only the first aura
		// effect per (cast, target) runs the merge — the applyAuraToTarget
		// creature-branch twin of this arm (spells.go:42474). Later effects
		// only refresh their own basepoints/amounts; the derived-stat
		// recompute still runs, since it re-derives from the live amounts.
		firstMerge := true
		if castMerged != nil {
			if _, ok := castMerged[targetGUID]; ok {
				firstMerge = false
			} else {
				castMerged[targetGUID] = struct{}{}
			}
		}
		if !firstMerge {
			refreshLaterAuraEffectBasepoints(previous, spell, effect, uint32(amount))
			newEffectBit := previous.EffectMask&spellEffectMask(spell, effect) == 0
			previous.EffectMask |= spellEffectMask(spell, effect)
			s.server.auraMu.Unlock()
			s.server.recomputeCreatureDerivedOnAuraAmountChange(targetKey, spell.ID)
			if newEffectBit {
				// Control handler -> SetControlled
				// (SpellAuraEffects.cpp:2803-2845), through the
				// mask-gated funnel helper.
				if m := s.server.findCreatureMotion(targetKey.Map, targetKey.InstanceID, targetGUID); m != nil {
					s.server.applyCreatureControlAuraEffect(m, effect.Aura)
				}
			}
			recalculateScale()
			return true
		}
		maxStack := int32(spell.StackAmount)
		if maxStack == 0 {
			maxStack = 1
		}
		cur := int32(previous.StackCount)
		if cur == 0 {
			cur = 1
		}
		if cur++; cur > maxStack {
			cur = maxStack
		}
		stackCount := uint8(cur)
		previous.StackCount = stackCount
		previous.RemainingCharges = s.server.calcAuraMaxCharges(spell, targetKey.Map, targetKey.InstanceID, caster.GUID)
		refreshAuraEffectBasepoints(previous, spell, effect, uint32(amount))
		previous.DurationMs = durationMs
		// SetDiminishGroup on refresh (Spell.cpp:2882); no stack move.
		if drPreprocessed {
			previous.DRGroup = drGroup
		}
		previous.RemainingMs = durationMs
		previous.DurationUpdatedAt = time.Now()
		// Spell.cpp:2854 resetPeriodicTimer gate, same as the player-cast merge:
		// a stackable re-cast keeps the periodic countdown, a non-stackable
		// direct re-cast restarts it. The upkeep chain is left running: C++
		// RefreshDuration re-arms the 1s m_timeCla clock, and this path has
		// no upkeep scheduler of its own.
		resetPeriodic := spell.StackAmount < 2 && s.triggeredNoProcEvents == 0
		if previous.Timer != nil {
			previous.Timer.Stop()
			previous.Timer = nil
		}
		previous.PeriodMs = periodMs
		previous.TickCount = 0
		if resetPeriodic && previous.TickTimer != nil {
			previous.TickTimer.Stop()
			previous.TickTimer = nil
		}
		slot := previous.Slot
		s.server.auraMu.Unlock()
		s.server.recomputeCreatureDerivedOnAuraAmountChange(targetKey, spell.ID)
		// Control-handler merge leg: mask-gated, so a refresh of an
		// installed state re-sends nothing.
		if m := s.server.findCreatureMotion(targetKey.Map, targetKey.InstanceID, targetGUID); m != nil {
			s.server.applyCreatureControlAuraEffect(m, effect.Aura)
		}
		if resetPeriodic && previous.PeriodMs > 0 {
			s.scheduleCreaturePeriodicTickInitial(previous, previous.PeriodMs, periodicTickInitialDelay(spell, previous.PeriodMs))
		}
		if durationMs > 0 && durationMs < 18000000 {
			previous.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() { s.expireCreatureAura(targetKey, spell.ID, slot) })
		}
		wireMax, wireDuration := auraWireDurations(spell, durationMs, durationMs)
		packet := protocol.BuildAuraUpdateWithStackEffect(targetGUID, caster.GUID, slot, spell.ID, false, positive, wireMax, wireDuration, previous.StoredCasterLevel, stackCount, previous.EffectMask)
		_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet, true)
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet)
		recalculateScale()
		return true
	}
	// Same-spell replacement (Unit::_TryStackingOrRefreshingExistingAura,
	// Unit.cpp:3326): the old aura instance is removed before the new one is
	// inserted — expireCreatureAura matches by spell ID, so a stale duration
	// timer would delete the replacement early, and a stale tick timer would
	// keep firing the orphaned struct. Mirrors the player-target branch above.
	if previous := s.server.activeCreatureAuras[targetKey][spell.ID]; previous != nil {
		previous.Stopped = true
		if previous.Timer != nil {
			previous.Timer.Stop()
		}
		if previous.TickTimer != nil {
			previous.TickTimer.Stop()
		}
		s.server.unregisterSingleCastAura(previous)
		if previous.DRGroup != DiminishingNone {
			s.server.creatureApplyDiminishingAuraLocked(drTargetMotion, previous.DRGroup, false)
			previous.DRGroup = DiminishingNone
		}
	}
	// Visible-aura slot (AuraApplication::_Init, SpellAuras.cpp:69-78):
	// a re-application reuses the stopped record's slot, a fresh apply
	// takes the first free slot — the len() stamp collided once auras
	// had been removed.
	slot := s.server.firstFreeCreatureAuraSlot(targetKey)
	if previous := s.server.activeCreatureAuras[targetKey][spell.ID]; previous != nil {
		slot = previous.Slot
	}
	// Application-order stamp (Unit::RestoreDisplayId, Unit.cpp:10609):
	// a re-application keeps the previous record's stamp — C++ refreshes
	// the same Aura in place — a fresh apply takes a new one.
	applySeq := s.server.nextAuraApplySeq()
	if prev := s.server.activeCreatureAuras[targetKey][spell.ID]; prev != nil && prev.ApplySeq != 0 {
		applySeq = prev.ApplySeq
	}
	aura := &activeAura{SpellID: spell.ID, DispelType: spell.DispelType, Mechanic: spell.Mechanic, AuraType: effect.Aura, EffectMask: effectMask, RecalculateMask: recalculateMask, CasterGUID: caster.GUID, TargetGUID: targetGUID, TargetKey: targetKey, SchoolMask: spell.SchoolMask, MiscValue: effect.MiscValue, Amount: uint32(amount), Amounts: amounts, ApplyResilience: applyResilience, CritChance: critChance, BaseAmounts: baseAmounts, DurationMs: durationMs, PeriodMs: periodMs, RemainingMs: durationMs, Slot: slot, ApplySeq: applySeq, Positive: positive, CasterLevel: uint8(casterLevel(caster)), StoredCasterLevel: uint8(casterLevel(caster)), AuraInterruptFlags: spell.AuraInterruptFlags, TriggerSpell: effect.TriggerSpell, StackAmount: spell.StackAmount, HideDuration: spell.AttributesEx5&spellAttr5HideDuration != 0, StackCount: 1, OwnerPetAura: source.SpellID != 0, OwnerPetAuraSourceSpell: source.SpellID, OwnerPetAuraSourceEffect: source.EffectIndex, OwnerPetAuraSourceDamage: sourceDamage, OwnerPetAuraRemoveOnChange: removeOnChange, DRGroup: drGroup}
	s.server.activeCreatureAuras[targetKey][spell.ID] = aura
	s.server.creatureApplyDiminishingAuraLocked(drTargetMotion, aura.DRGroup, true)
	// Spell::DoSpellEffectHit (Spell.cpp:2842): the fresh apply marks this
	// (cast, target) merged — the serverApply twin of this mark
	// (boss_ai.go:10437).
	if castMerged != nil {
		castMerged[targetGUID] = struct{}{}
	}
	// The fresh marker lets a later effect's whole-aura suppress
	// (Unit.cpp:13991) roll this record back; a merge never sets it.
	if castFresh != nil {
		castFresh[petCastFreshKey{spell.ID, targetGUID}] = struct{}{}
	}
	s.server.creatureAuras[targetKey][spell.ID] = struct{}{}
	// Unit::_AddAura single-target dance (Unit.cpp:3397-3420).
	var scPurge []singleCastEntry
	if spellIsSingleTarget(spell) {
		scPurge = s.server.registerSingleCastAura(spell, aura)
	}
	// Unit::_RemoveNoStackAurasDueToAura (Unit.cpp:3640): pet casts run
	// the same no-stack purge as player casts — the rank-chain term
	// (Aura::CanStackWith, SpellAuras.cpp:1994-2004), the spell-group
	// exclusive terms (SpellAuras.cpp:1924-1932), the spell-specific
	// exclusivity gates (SpellAuras.cpp:1914-1921), the EXCLUSIVE_HIGHEST
	// comparisons (Unit.cpp:13991), and the _AddAura single-target
	// dance (Unit.cpp:3397-3420) — keyed by the casting creature's
	// GUID, not the owner's.
	purge := s.server.rankChainNoStackPurge(spell, caster.GUID, aura.ItemGUID, s.server.activeCreatureAuras[targetKey])
	purge = append(purge, s.server.spellGroupNoStackPurge(spell, caster.GUID, s.server.activeCreatureAuras[targetKey])...)
	purge = append(purge, s.server.spellSpecificNoStackPurge(spell, caster.GUID, s.server.activeCreatureAuras[targetKey])...)
	purge = append(purge, s.server.singleTargetNoStackPurge(spell, caster.GUID, s.server.activeCreatureAuras[targetKey])...)
	purge = append(purge, s.server.controlVehicleNoStackPurge(spell, caster.GUID, s.server.activeCreatureAuras[targetKey], s.server.getVehicleKit(targetKey.Map, targetKey.InstanceID, targetKey.GUID))...)
	purge = append(purge, highest.purge...)
	s.server.auraMu.Unlock()
	// No-stack purge on apply: AURA_REMOVE_BY_DEFAULT, not BY_EXPIRE.
	for _, p := range purge {
		s.server.removeCreatureAura(targetKey, p.spellID)
	}
	for _, e := range scPurge {
		s.expireSingleCastEntry(e)
	}
	// Pet-cast twin of the creature apply funnel's immunity arms, per
	// fresh-apply effect (merges never re-run the C++ handlers):
	// SpellInfo::ApplyAllSpellImmunitiesTo dispel arms
	// (SpellInfo.cpp:2860-2920) plus the HandleAuraModSchoolImmunity
	// flag arms and UNIT_FLAG_IMMUNE set (SpellAuraEffects.cpp:3185-3199).
	s.server.dispelCreatureAurasOnImmunityApply(targetKey, spell, effect)
	if effect.Aura == spellAuraSchoolImmunity {
		if motion := s.findCreatureMotion(targetGUID); motion != nil {
			if effect.MiscValue == spellSchoolMaskNormal ||
				(spell.AttributesEx&spellAttr1DispelAurasOnImmunity != 0 &&
					spell.AttributesEx1&spellAttr2DamageReducedShield != 0) {
				s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagImmuneOrLostSelection)
			}
			motion.UnitFlags |= unitFlagImmune
			s.server.broadcastCreatureValuesUpdateInInstance(targetKey.Map, targetKey.InstanceID, targetGUID, map[int]uint32{unitFieldFlags: motion.UnitFlags})
			s.server.suppressThreatForSchoolImmuneVictim(targetKey.Map, targetKey.InstanceID, targetGUID, creatureImmuneToDamage(s.server, targetKey, spellSchoolMaskNormal))
		}
	}
	// AuraEffect::HandleAuraModDmgImmunity (SpellAuraEffects.cpp:3211-3212):
	// a fresh 40 effect re-evaluates threat suppression on the target's
	// attackers; only the 39 handler sets UNIT_FLAG_IMMUNE. The gate folds
	// the live 40 misc mask, so a NORMAL-covering 40 effect suppresses
	// exactly like a 39 one. No victim-motion lookup: the fan-out runs on
	// the attackers' lists, not the victim's motion.
	if effect.Aura == spellAuraDamageImmunity {
		s.server.suppressThreatForSchoolImmuneVictim(targetKey.Map, targetKey.InstanceID, targetGUID, creatureImmuneToDamage(s.server, targetKey, spellSchoolMaskNormal))
	}
	// The control handlers (SpellAuraEffects.cpp:2803-2845) ->
	// Unit::SetControlled on a fresh pet-cast effect, through the
	// mask-gated funnel helper (spells.go).
	if m := s.server.findCreatureMotion(targetKey.Map, targetKey.InstanceID, targetGUID); m != nil {
		s.server.applyCreatureControlAuraEffect(m, effect.Aura)
	}
	// AuraEffect::HandleModConfuse (SpellAuraEffects.cpp:2812) and
	// HandleAuraModStun (:2834): a fresh confuse or breakable-stun effect
	// re-evaluates threat suppression on the target's attackers (see
	// suppressThreatForControlledVictim).
	if effect.Aura == spellAuraModConfuse || effect.Aura == spellAuraModStun {
		controlled := s.server.creatureHasLiveAuraEffectType(targetKey, spellAuraModConfuse)
		if !controlled {
			s.server.auraMu.Lock()
			controlled = breakableStunAuraPresent(s.server.activeCreatureAuras[targetKey])
			s.server.auraMu.Unlock()
		}
		s.server.suppressThreatForControlledVictim(targetKey.Map, targetKey.InstanceID, targetGUID, controlled)
	}
	// Guardian::UpdateStats on pet aura apply (StatSystem.cpp:1266-1282 via
	// Unit::UpdateUnitMod -> UpdateStats, Unit.cpp:9304-9310): the pet-cast
	// path runs the same stat-aura recompute as the player-cast path —
	// the trigger gates on the spell's 29/137 effects and on motionIsPet.
	s.server.recomputePetDerivedOnStatAuraChange(targetKey, spell.ID, true, nil)
	// Guardian::UpdateAttackPowerAndDamage on the same apply
	// (StatSystem.cpp:1274 / Unit.cpp:9336-9337): a strength, 99 or 166
	// aura landing on a pet rewrites its AP unit fields.
	s.server.recomputePetAttackPowerOnAuraChange(targetKey, spell.ID)
	// Guardian::UpdateDamagePhysical on the same apply (Unit.cpp:9335,
	// StatSystem.cpp:1479-1554): a 13/79 NORMAL-misc aura landing on a pet
	// rewrites UNIT_FIELD_MINDAMAGE/MAXDAMAGE (the strength/AP arms ride
	// the recomputePetAttackPowerOnAuraChange tail above).
	s.server.recomputePetDamageFieldsOnAuraChange(targetKey, spell.ID)
	// Guardian::UpdateArmor / Creature::UpdateArmor on the same apply
	// (StatSystem.cpp:1317-1330, 1018-1022): a direct armor aura (22/83/
	// 101/142/143, NORMAL misc) rewrites UNIT_FIELD_RESISTANCES (armor).
	s.server.recomputeCreatureArmorOnAuraChange(targetKey, spell.ID)
	wireMax, wireDuration := auraWireDurations(spell, durationMs, durationMs)
	packet := protocol.BuildAuraUpdateWithStackEffect(targetGUID, caster.GUID, slot, spell.ID, false, positive, wireMax, wireDuration, aura.StoredCasterLevel, 1, aura.EffectMask)
	_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet, true)
	s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet)
	if periodMs > 0 {
		s.scheduleCreaturePeriodicTickInitial(aura, periodMs, periodicTickInitialDelay(spell, periodMs))
	}
	if durationMs > 0 && durationMs < 18000000 {
		aura.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() { s.expireCreatureAura(targetKey, spell.ID, slot) })
	}
	recalculateScale()
	return true
}

// creatureApplyHealAbsorb mirrors Unit::CalcHealAbsorb (Unit.cpp:2067-2113)
// over the creature aura store: the target's 301
// (SPELL_AURA_SCHOOL_HEAL_ABSORB) shields whose misc mask covers the heal's
// school consume the heal in slot order, each shield decremented by what it
// took; shields drained to zero are removed after the loop (the C++
// existExpired leg). The player-side twin is applyHealAbsorb.
func (s *Server) creatureApplyHealAbsorb(key creatureAuraKey, schoolMask, heal uint32) uint32 {
	if s == nil || heal == 0 || key.GUID == 0 {
		return 0
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	var exhausted []uint32
	var absorbed uint32
	s.auraMu.Lock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraSchoolHealAbsorb || absorbed >= heal {
			continue
		}
		if aura.MiscValue&int32(schoolMask) == 0 {
			continue
		}
		if aura.Amount == 0 {
			exhausted = append(exhausted, aura.SpellID)
			continue
		}
		take := aura.Amount
		if take > heal-absorbed {
			take = heal - absorbed
		}
		aura.Amount -= take
		absorbed += take
		if aura.Amount == 0 {
			exhausted = append(exhausted, aura.SpellID)
		}
	}
	s.auraMu.Unlock()
	for _, id := range exhausted {
		s.removeCreatureAuraWithMode(key, id, auraRemoveByEnemySpell)
	}
	return absorbed
}

// petCritModOwner resolves GetSpellModOwner (Object.cpp:2246-2261) for
// a pet crit roll: a charmed pet's mod owner is its PRE-CHARM owner —
// charm does not change the C++ owner field (UNIT_FIELD_SUMMONEDBY),
// but Go's charm overwrites OwnerGUID with the charmer and banks the
// original in CharmOwnerGUID, so spellModOwnerSession would resolve
// the charmer (or nil for a creature charmer). Uncharmed casters keep
// the shared resolution. (The general fix belongs in
// spellModOwnerSession/spellModOwnerSessionForMotion, dispel.go.)
func (s *Server) petCritModOwner(caster *creatureMotion) *session {
	if s == nil || caster == nil {
		return nil
	}
	if caster.Charmed && caster.PetID != 0 {
		if caster.CharmOwnerGUID == 0 {
			return nil
		}
		if os := s.findSessionByGUID(caster.CharmOwnerGUID); os != nil && os.player != nil {
			return os
		}
		return nil
	}
	return s.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
}

func (s *session) executePetSpellHeal(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID, heal uint32, triggered bool, taking *spellModTakingContext) {
	if s == nil || s.server == nil || caster == nil {
		return
	}
	rawHeal := heal
	target, ok := s.getCombatTarget(ctx, uint64(targetGUID))
	if !ok || target.Health == 0 {
		return
	}
	if ts := s.server.findSessionByGUID(target.GUID); ts != nil && ts.isDeadOrGhost() {
		return
	}
	// Spell.cpp:2563-2579: a done-side amount of zero takes the no-damage
	// arm, not silence; the health-gain legs below are skipped.
	if heal == 0 {
		s.firePetSpellZeroHealProcs(ctx, caster, targetGUID, spellID, triggered, taking)
		return
	}
	// Unit::SpellHealingBonusTaken (Unit.cpp:7714-7759) runs on every
	// EffectHeal ahead of the crit roll (SpellEffects.cpp:1466):
	// MOD_HEALING_PCT, the Nourish 1.2x leg and MOD_HEALING_RECEIVED
	// (caster-matched against the pet's GUID) — previously the raw amount
	// healed. Direct heals are HEAL type, so the MOD_HOT_PCT leg is off
	// (dotType=false). The SpellHealingBonusDone done legs ride the pet
	// cast site in executePetSpellWithOptions (flat advertised fold with
	// the guardian bonus arm, AP arms and OVERRIDE_CLASS_SCRIPTS arms via
	// petGuardianDoneHealingBonus; the SpellHealingPctDone leg; the
	// SPELLMOD_DAMAGE tail) — only the taken leg remains here.
	targetSess := s.server.findSessionByGUID(target.GUID)
	var absorbMask uint32
	if s.server.Data != nil {
		if hs, found, err := s.server.Data.Spell(spellID); err == nil && found {
			absorbMask = uint32(hs.SchoolMask)
		}
	}
	if targetSess != nil && targetSess.player != nil {
		heal = s.healingTakenBonus(targetSess, caster.GUID, spellID, heal, false)
	} else if s.server.Data != nil {
		if hs, found, err := s.server.Data.Spell(spellID); err == nil && found {
			heal = creatureHealingTakenBonus(s.server, creatureAuraKeyForTarget(target), caster.GUID, hs, true, heal, false)
		}
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2505-2513): the
	// crit bonus folds into the heal BEFORE HealBySpell's
	// CalcHealAbsorb, so the absorb shields eat the crit-inflated
	// amount. Unit::SpellCritChanceDone (Unit.cpp:7167-7212) creature
	// arm on direct heals (Spell::DoEffectOnLaunchTarget,
	// Spell.cpp:7782-7790): pets may crit heals. Positive spells skip
	// the 179/197 taken arms in C++ (Unit.cpp:7228-7240) but keep the
	// 308/scripted/level arms; the bonus rides
	// Unit::SpellCriticalHealingBonus via the nil-session base (the
	// periodic-tick sites use the same convention).
	isCrit := false
	if s.server != nil && s.server.Data != nil {
		if hs, found, err := s.server.Data.Spell(spellID); err == nil && found {
			// Unit::SpellCritChanceDone (Unit.cpp:7169-7172): a wild
			// creature with no spell-mod owner never crits — the done
			// chance stays zero for a possessed wild caster; a pet's
			// mod owner is its owner session.
			chance := 0.0
			if modOwner := s.server.petCritModOwner(caster); modOwner != nil {
				// SPELLMOD_CRITICAL_CHANCE + max(0) fold inside
				// creatureSpellCritChanceDone (Unit.cpp:7209-7213);
				// DmgClass-NONE returns 0 before the spellmod tail
				// (Unit.cpp:7204-7206), so no fabricated crit.
				chance = s.server.creatureSpellCritChanceDone(creatureAuraKeyForMotion(caster), caster.FlagsExtra&0x20000 != 0, uint8(hs.SchoolMask), hs, true, modOwner)
			}
			// Taken fold (Spell.cpp:7782-7790): positive heals skip the
			// 179/197/resilience arms, but the 308 gated arm, scripted
			// arms and creature-victim level suppression still compose.
			if targetSess != nil && targetSess.player != nil {
				chance = s.server.creatureSpellCritChanceTaken(chance, targetSess, creatureAuraKey{}, true, caster.GUID, caster.Level, uint32(targetSess.player.Level), uint8(hs.SchoolMask), hs, s.server.creatureCasterCanApplyResilience(caster))
			} else {
				chance = s.server.creatureSpellCritChanceTaken(chance, nil, creatureAuraKeyForTarget(target), false, caster.GUID, caster.Level, uint32(target.Level), uint8(hs.SchoolMask), hs, s.server.creatureCasterCanApplyResilience(caster))
			}
			isCrit = chance > 0 && rand.Float64() < chance
			if isCrit {
				heal = s.server.creatureSpellCriticalHealingBonus(creatureAuraKeyForMotion(caster), heal, 0, hs.DefenseType, false)
			}
		}
	}
	// Unit::HealBySpell (Unit.cpp:6561-6570): CalcHealAbsorb consumes
	// the target's 301 heal-absorb shields ahead of DealHeal and the
	// heal log. No AutoBalance scale: the ModifyHealRecieved hook
	// (Unit.cpp:6565-6567) modifies an addhealth copy that is never
	// written back to healInfo, so the hook is dead in C++.
	var absorbed uint32
	if targetSess != nil && targetSess.player != nil {
		absorbed = targetSess.applyHealAbsorb(absorbMask, heal)
	} else {
		absorbed = s.server.creatureApplyHealAbsorb(creatureAuraKeyForTarget(target), absorbMask, heal)
	}
	heal -= absorbed
	// Unit::DealHeal (Unit.cpp:6299-6304): the victim AI's HealReceived and
	// the healer AI's HealDone fire ahead of the health gain on the
	// pre-clamp addhealth — the C++ hook takes addhealth by reference, so
	// it may still adjust the amount. Player victims carry no AI model in
	// Go, so the received leg fires only for creature victims.
	var victimMotion *creatureMotion
	if targetSess == nil || targetSess.player == nil {
		victimMotion = s.findCreatureMotion(target.GUID)
	}
	fireDealHealAIHooks(ctx, s.server, victimMotion, caster, caster.GUID, target.GUID, &heal)
	overheal := uint32(0)
	if uint64(target.Health)+uint64(heal) > uint64(target.MaxHealth) {
		overheal = uint32(uint64(target.Health) + uint64(heal) - uint64(target.MaxHealth))
	}
	// Effective heal for the Spell.cpp:2514 forward: the actual gain,
	// floored at zero if the target already sits above max health.
	effectiveHeal := heal
	if overheal >= effectiveHeal {
		effectiveHeal = 0
	} else {
		effectiveHeal -= overheal
	}
	packet := buildSpellHealLog(target.GUID, caster.GUID, spellID, heal, overheal, absorbed, isCrit)
	// Unit::SendHealSpellLog (Unit.cpp:6546-6558) fires after DealHeal
	// (Unit.cpp:6568-6569) and fans out via SendMessageToSet on the
	// healer: the caster creature's visibility set keyed on its
	// phase, the owner and heal target included only in-set. Each
	// branch below sends it after its health write.
	if targetSess != nil && targetSess.player != nil {
		// SetHealth death guard (Unit.cpp:9556-9562): a death
		// landing during absorb/hooks sticks.
		if targetSess.player.Health == 0 || targetSess.isDeadOrGhost() {
			heal = 0
		}
		newHealth := targetSess.player.Health + heal
		if maxHealth := targetSess.effectiveMaxHealth(); newHealth > maxHealth {
			newHealth = maxHealth
		}
		targetSess.player.Health = newHealth
		targetSess.sendPlayerUpdate()
		s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), packet, caster.Map, caster.InstanceID, caster.X, caster.Y, caster.Z, caster.PhaseMask)
		// Spell.cpp:2514: ForwardThreatForAssistingMe(caster,
		// effectiveHeal * 0.5) runs after HealBySpell, before the proc
		// pass; the 0.5 fold lives inside the helper.
		s.server.distributeCreatureHealingThreat(ctx, caster.Map, caster.InstanceID, caster.GUID, targetGUID, effectiveHeal, spellID, false)
		s.firePetSpellHealProcs(ctx, caster, targetGUID, spellID, triggered, isCrit, rawHeal, effectiveHeal, taking)
		return
	}
	s.server.motionMu.Lock()
	targetMotion := s.server.findCreatureMotionLocked(target.Map, target.InstanceID, target.GUID)
	if targetMotion != nil && targetMotion.Health > 0 {
		newHealth := targetMotion.Health + heal
		if newHealth > targetMotion.MaxHealth {
			newHealth = targetMotion.MaxHealth
		}
		targetMotion.Health = newHealth
	}
	s.server.motionMu.Unlock()
	if targetMotion != nil {
		s.server.broadcastCreatureValuesUpdateInInstance(targetMotion.Map, targetMotion.InstanceID, targetMotion.GUID, map[int]uint32{unitFieldHealth: targetMotion.Health})
	}
	s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), packet, caster.Map, caster.InstanceID, caster.X, caster.Y, caster.Z, caster.PhaseMask)
	// Spell.cpp:2514: same forward as the player branch, on the
	// effective heal, ahead of the proc pass.
	s.server.distributeCreatureHealingThreat(ctx, caster.Map, caster.InstanceID, caster.GUID, targetGUID, effectiveHeal, spellID, false)
	s.firePetSpellHealProcs(ctx, caster, targetGUID, spellID, triggered, isCrit, rawHeal, effectiveHeal, taking)
}

// firePetSpellZeroHealProcs runs the no-damage proc arm for a pet-cast
// direct heal whose done-side amount zeroed out (Spell.cpp:2563-2579):
// with m_healing == 0 and no damage, DoDamageAndTriggers fires
// ProcSkillsAndAuras with PROC_SPELL_TYPE_NO_DMG_HEAL instead of the
// heal event, on both sides, with PROC_HIT_NORMAL. The player path's
// zero-heal twin (spells.go) does the same; the done side here runs the
// pet caster's own auras plus the mod-owner arm, the taken side the
// victim's session helper for player victims and the creature loop for
// creature victims. A self-heal is not excluded: the heal twin fires
// done+taken on the same list. Mixed heal+damage spells keep the
// split-model behavior of the nonzero legs (each leg fires its own
// event); the damage leg's event is unaffected.
func (s *session) firePetSpellZeroHealProcs(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID uint32, triggered bool, taking *spellModTakingContext) {
	if s == nil || s.server == nil || s.server.Data == nil || caster == nil {
		return
	}
	if victim := s.server.findSessionByGUID(targetGUID); victim != nil && victim.player != nil && victim.procDeep > 0 {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found || spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	ev := procEventInfo{
		typeMask:       spellNoDmgHealProcTypeMask(spell, spellDamageNoDmgPositive(spell)),
		schoolMask:     uint32(schoolMask),
		spellTypeMask:  procSpellTypeNoDmgHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        procHitNormal,
		triggered:      triggered,
		eventSpell:     &spellCopy,
		actorGUID:      caster.GUID,
	}
	if ev.typeMask != procFlagNone {
		s.server.fireCreatureAuraProcLoop(ctx, caster, targetGUID, ev)
		s.server.firePetModOwnerAuraProcs(ctx, caster, targetGUID, ev, taking)
	}
	if victim := s.server.findSessionByGUID(targetGUID); victim != nil && victim.player != nil {
		victim.procSpellNoDmgHealTakenAuraTriggers(ctx, caster.GUID, spellID, triggered, 0)
	} else {
		targetMotion := s.server.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID)
		if targetMotion == nil {
			if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
				targetMotion = s.server.findCreatureMotion(tgt.Map, tgt.InstanceID, targetGUID)
			}
		}
		if targetMotion != nil {
			if takenMask := spellNoDmgHealTakenProcTypeMask(spell, spellDamageNoDmgPositive(spell)); takenMask != procFlagNone {
				takenEv := ev
				takenEv.typeMask = takenMask
				s.server.fireCreatureAuraProcLoop(ctx, targetMotion, caster.GUID, takenEv)
			}
		}
	}
}

// petSpellReflectVerdict mirrors the AddUnitTarget reflect arm
// (Spell.cpp:2152, 2174-2188; WorldObject::SpellHitResult,
// Object.cpp:2617-2648) for a pet caster. The victim rolls the reflect arm:
// player victims via checkSpellReflection, creature victims via
// creatureCheckSpellReflection — C++ offers reflect to any Unit victim,
// not just players. The offer gate is spellReflectOffered with the owner
// session standing in for the pet's friendly relations (a pet shares its
// owner's faction template, so IsFriendlyTo matches). The this == victim
// early-out (Object.cpp:2633) sits ahead of the canReflect arm, so a
// pet self-cast never reflects. On success the second return is the
// return-trip ReflectResult (Spell.cpp:2178): the pet's own
// SpellHitResult with canReflect=false, which can only report IMMUNE —
// the immune arms precede the this == victim short-circuit, and the
// magic hit/resist roll sits behind it and never runs. A non-NONE
// status nulls the return trip (Spell.cpp:2350, 7740-7743): the GO
// packet still reports REFLECT with the status, but the pet takes
// nothing.
// The evaded return reports a creature victim in evade mode:
// WorldObject::SpellHitResult (Object.cpp:2637-2639) returns
// SPELL_MISS_EVADE ahead of the reflect roll, so an evading creature
// never rolls (or consumes) its reflect aura.
func (s *session) petSpellReflectVerdict(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, targetGUID uint64) (reflected bool, evaded bool, status uint8) {
	if s == nil || s.server == nil || motion == nil || targetGUID == 0 || targetGUID == motion.GUID {
		return false, false, protocol.SpellMissNone
	}
	if s.server.findSessionByGUID(targetGUID) == nil && s.player != nil && s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, targetGUID) {
		return false, true, protocol.SpellMissNone
	}
	if !spellCanBeReflected(spell) {
		return false, false, protocol.SpellMissNone
	}
	targetSess := s.server.findSessionByGUID(targetGUID)
	offered := false
	if targetSess != nil {
		offered = spellReflectOffered(spell, s, targetGUID, targetSess)
	} else {
		var targetFaction uint32
		if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
			targetFaction = tgt.Faction
		}
		offered = s.creatureReflectOffered(spell, targetFaction)
	}
	if !offered {
		return false, false, protocol.SpellMissNone
	}
	reflected = false
	if targetSess != nil {
		reflected = targetSess.checkSpellReflection(spell)
		if reflected {
			// Synchronous pet path: the C++ ProcReflectDelayed arm
			// (Spell.cpp:2181) would fire at TimeDelay, but this path
			// applies everything synchronously — the charge is spent
			// here, the arrival equivalent.
			targetSess.consumeReflectAuraCharge()
		}
	} else {
		if s.player != nil && s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, targetGUID) {
			return false, true, protocol.SpellMissNone
		}
		var key creatureAuraKey
		if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
			key = creatureAuraKeyForTarget(tgt)
		}
		reflected = s.server.creatureCheckSpellReflection(key, spell)
		if reflected {
			s.server.consumeCreatureReflectAuraCharge(key)
		}
	}
	if !reflected {
		return false, false, protocol.SpellMissNone
	}
	if s.creatureTargetImmuneToSpell(ctx, motion.GUID, spell, s, motion.Faction) {
		return true, false, protocol.SpellMissImmune
	}
	if spellHasOnlyDamageEffects(spell) && creatureImmuneToDamageSpell(s.server, creatureAuraKeyForMotion(motion), spell, spell.SchoolMask) {
		return true, false, protocol.SpellMissImmune
	}
	return true, false, protocol.SpellMissNone
}

// firePetModOwnerAuraProcs runs the mod-owner arm of
// Unit::TriggerAurasProcOnEvent (Unit.cpp:10395-10408) for a pet spell
// proc event: "needed for example for Cobra Strikes, pet does the attack,
// but aura is on owner". When the triggering spell is non-nil and the
// caster's spell-mod owner (GetSpellModOwner, Object.cpp:2246-2261 — a
// true pet resolves to its owner player, a possessed wild creature to
// nil) differs from the caster, the owner's auras whose base sits in the
// triggering spell's m_appliedMods join the triggering set, evaluated
// against the same event. The registry is the threaded taking context
// of this cast — never the owner's live "current" window, so a foreign
// window (a channel, an unrelated cast) cannot leak in through a
// standalone damage call, which passes nil and correctly evaluates
// nothing. Trigger spells fire from the owner session, matching the
// session loop's caster model for the owner's own auras; the taken side
// is untouched (the arm is self-trigger only).
func (s *Server) firePetModOwnerAuraProcs(ctx context.Context, caster *creatureMotion, triggerTargetGUID uint64, ev procEventInfo, taking *spellModTakingContext) {
	if s == nil || caster == nil || taking == nil || ev.eventSpell == nil {
		return
	}
	modOwner := s.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
	if modOwner == nil {
		return
	}
	modOwner.procAuraTriggerLoopFiltered(ctx, triggerTargetGUID, ev, func(aura *activeAura) bool {
		return modOwner.spellModTakingApplied(taking, aura)
	})
}

// firePetSpellDoneSideProcs evaluates the done-side proc leg of
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586) on the pet
// caster's own auras: Unit::ProcSkillsAndAuras(caster, unitTarget, ...) with
// the m_procAttacker prefill (Spell.cpp:1999-2056 via
// spellDamageProcTypeMask), PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT.
// It runs on every damage-dealing hit — misses and fully absorbed hits
// return before the damage legs, matching the taken-side placement. The
// canEffectTrigger gate (Spell.cpp:2440-2442) reduces to the attr3
// CANT_TRIGGER_PROC check: the CanExecuteTriggersOnHit arm folds into the
// pet path's non-zero-effect model and the creature path carries no CanProc
// reader. The reflect return trip (target == caster) is excluded — its
// bridge already fires the combined done+taken event on the pet's auras.
// On an immune hit the damage arm ASSIGNS PROC_HIT_IMMUNE (Spell.cpp:2540-
// 2546), so the done-side mask is IMMUNE, not the rolled crit.
func (s *session) firePetSpellDoneSideProcs(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID uint32, schoolMask uint8, triggered, isCrit, immune bool, taking *spellModTakingContext) {
	if s == nil || s.server == nil || s.server.Data == nil || caster == nil || targetGUID == caster.GUID {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found || spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	spellCopy := spell
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581): the
	// done-side proc event's hit mask carries the rolled crit
	// (targetInfo.IsCrit, Spell.cpp:7790), or IMMUNE on an immune hit
	// (the damage arm's assignment, Spell.cpp:2540-2546).
	hitMask := procHitNormal
	if immune {
		hitMask = procHitImmune
	} else if isCrit {
		hitMask = procHitCritical
	}
	ev := procEventInfo{
		typeMask:       spellDamageProcTypeMask(spellCopy),
		schoolMask:     uint32(schoolMask),
		spellTypeMask:  procSpellTypeDamage,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      triggered,
		eventSpell:     &spellCopy,
		actorGUID:      caster.GUID,
	}
	s.server.fireCreatureAuraProcLoop(ctx, caster, targetGUID, ev)
	// Unit::TriggerAurasProcOnEvent's mod-owner arm (Unit.cpp:10395-10408)
	// runs on the same event, after the pet's own auras, before any
	// target-side evaluation — there is no target side on this arm.
	s.server.firePetModOwnerAuraProcs(ctx, caster, targetGUID, ev, taking)
}

// firePetSpellHealProcs evaluates the heal proc leg of
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2496-2513, 2581-2586)
// for a pet direct heal: with m_healing > 0 the spell is positive by
// construction, so the done-side mask is the spellHealProcTypeMask
// positivity fallback (magic/none damage class) with PROC_SPELL_TYPE_HEAL
// / PROC_SPELL_PHASE_HIT and the crit-conditional hit mask, fired after
// HealBySpell like the player twin. The mod-owner arm
// (Unit.cpp:10395-10408) runs on the same event after the pet's own auras,
// ahead of the taken side; a nil taking (the standalone dispel heal) means
// no cast registry, so the arm evaluates nothing, matching the cobra tick.
// The taken side mirrors the player twin: the victim's session runs
// procSpellHealTakenAuraTriggers, a creature victim runs its own auras
// against the taken-side mask. Unlike the damage done side, a self-heal
// is NOT excluded — C++ fires done and taken on the same list, as the
// player self-heal twin does. The whole pass is skipped when a player
// victim sits inside its own proc evaluation (the canEffectTrigger
// CanProc gate, Spell.cpp:2440-2442); creature victims carry no procDeep
// model, matching the damage path.
func (s *session) firePetSpellHealProcs(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID uint32, triggered, isCrit bool, rawHeal uint32, effectiveHeal uint32, taking *spellModTakingContext) {
	if s == nil || s.server == nil || s.server.Data == nil || caster == nil || rawHeal == 0 {
		return
	}
	if victim := s.server.findSessionByGUID(targetGUID); victim != nil && victim.player != nil && victim.procDeep > 0 {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found || spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellHealProcTypeMask(spell)
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	hitMask := procHitNormal
	if isCrit {
		hitMask = procHitCritical
	}
	spellCopy := spell
	ev := procEventInfo{
		typeMask:       typeMask,
		schoolMask:     uint32(schoolMask),
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      triggered,
		eventSpell:     &spellCopy,
		actorGUID:      caster.GUID,
		heal:           rawHeal,
		effectiveHeal:  effectiveHeal,
	}
	s.server.fireCreatureAuraProcLoop(ctx, caster, targetGUID, ev)
	s.server.firePetModOwnerAuraProcs(ctx, caster, targetGUID, ev, taking)
	if victim := s.server.findSessionByGUID(targetGUID); victim != nil && victim.player != nil {
		victim.procSpellHealTakenAuraTriggers(ctx, caster.GUID, spellID, rawHeal, effectiveHeal, isCrit, triggered, 0)
	} else {
		targetMotion := s.server.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID)
		if targetMotion == nil {
			if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
				targetMotion = s.server.findCreatureMotion(tgt.Map, tgt.InstanceID, targetGUID)
			}
		}
		if targetMotion != nil {
			if takenMask := spellHealTakenProcTypeMask(spell); takenMask != procFlagNone {
				takenEv := ev
				takenEv.typeMask = takenMask
				s.server.fireCreatureAuraProcLoop(ctx, targetMotion, caster.GUID, takenEv)
			}
		}
	}
}

// firePetSpellMissNodmgProcs fires the no-damage proc arm for a missed
// pet-cast direct hit: the launch loop's twin (spells.go) for the pet
// path, which returned before every proc site on hitInfo 0x01. C++
// DoProcessTargetContainer runs DoDamageAndTriggers once per TargetInfo
// including misses (Spell.cpp:3561-3571); a missed target's m_damage stays
// 0, so it lands on the no-damage arm (Spell.cpp:2560-2575) with
// createProcHitMask on the fresh damageInfo carrying the miss kind
// (Unit.cpp:10179-10247). The done side fires on the pet caster's own
// auras with the done-side positivity fallback; the taken side fires on
// the victim -- the session helper for player victims, the creature twin
// for creature/pet/vehicle victims resolved through the motion map. The
// explicit-effects carve-out mirrors the launch loop (CanExecuteTriggersOnHit
// needs a non-zero effect mask, Spell.cpp:8164-8174; a pet miss kind is
// never IMMUNE, so no IMMUNE carve-out applies), and a player victim inside
// its own proc evaluation fires nothing on either side (the launch loop's
// procDeep gate). Return trips never reach this arm: the miss roll is gated
// on target != caster, so missKind stays NONE there.
func (s *session) firePetSpellMissNodmgProcs(ctx context.Context, caster *creatureMotion, target combatTarget, spellID uint32, miss uint8, triggered bool, taking *spellModTakingContext) {
	if s == nil || s.server == nil || s.server.Data == nil || caster == nil || miss == protocol.SpellMissNone {
		return
	}
	if target.GUID == caster.GUID {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found || spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	if spellHasHealEffect(spell) {
		return
	}
	hasExplicitEffects := false
	for _, eff := range spell.Effects {
		if eff.Effect == 0 && eff.Aura == 0 {
			continue
		}
		hasExplicitEffects = true
		break
	}
	if !hasExplicitEffects {
		return
	}
	if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.procDeep > 0 {
		return
	}
	spellCopy := spell
	if typeMask := spellNoDmgHealProcTypeMask(spell, spellDamageNoDmgPositive(spell)); typeMask != procFlagNone {
		schoolMask := spell.SchoolMask
		if schoolMask == 0 {
			schoolMask = 1
		}
		ev := procEventInfo{
			typeMask:       typeMask,
			schoolMask:     uint32(schoolMask),
			spellTypeMask:  procSpellTypeNoDmgHeal,
			spellPhaseMask: procSpellPhaseHit,
			hitMask:        spellNoDmgMissProcHitMask(miss, false, false),
			triggered:      triggered,
			eventSpell:     &spellCopy,
			actorGUID:      caster.GUID,
		}
		s.server.fireCreatureAuraProcLoop(ctx, caster, target.GUID, ev)
		// Mod-owner arm (Unit.cpp:10395-10408), same event, ahead of the
		// taken-side evaluation below — the arm is self-trigger only.
		s.server.firePetModOwnerAuraProcs(ctx, caster, target.GUID, ev, taking)
	}
	if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
		victim.procSpellDamageNoDmgTakenAuraTriggers(ctx, caster.GUID, spellID, miss, false, triggered, false, 0)
	} else if high := uint16(target.GUID >> 48); high == 0xF130 || high == 0xF140 || high == 0xF150 {
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.fireCreatureMissNodmgTakenProcs(ctx, motion, caster.GUID, spellCopy, miss, triggered, 0)
		}
	}
}

// countDoTsByCaster mirrors Unit::GetDoTsByCaster (Unit.cpp:4808-4832): the
// number of SPELL_AURA_PERIODIC_DAMAGE (3) /
// SPELL_AURA_PERIODIC_DAMAGE_PERCENT (89) aura effects applied to the victim
// whose caster is ownerGUID. C++ counts per AuraEffect, so each masked
// periodic effect of an aura counts separately here too.
func (s *Server) countDoTsByCaster(target combatTarget, ownerGUID uint64) uint32 {
	if s == nil || s.Data == nil || target.GUID == 0 || ownerGUID == 0 {
		return 0
	}
	isDotEffect := func(aura *activeAura, effect wotlk.SpellEffect, index int) bool {
		if aura == nil || aura.Stopped || aura.CasterGUID != ownerGUID {
			return false
		}
		if aura.EffectMask&(1<<uint(index)) == 0 {
			return false
		}
		return effect.Aura == spellAuraPeriodicDamage || effect.Aura == spellAuraPeriodicDamagePercent
	}
	countEffects := func(auras map[uint32]*activeAura) uint32 {
		var n uint32
		for _, aura := range auras {
			if aura == nil {
				continue
			}
			spell, found, err := s.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for index, effect := range spell.Effects {
				if isDotEffect(aura, effect, index) {
					n++
				}
			}
		}
		return n
	}
	if victim := s.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
		victim.castMu.Lock()
		n := countEffects(victim.activeAuras)
		victim.castMu.Unlock()
		return n
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[creatureAuraKeyForTarget(target)]
	copies := make(map[uint32]*activeAura, len(auras))
	for id, aura := range auras {
		copies[id] = aura
	}
	s.auraMu.Unlock()
	return countEffects(copies)
}

// applyPetHealthLeechHeal mirrors Spell::EffectHealthLeech
// (SpellEffects.cpp:1513-1553) for a pet caster: the caster heals for the
// damage the target actually lost (leechDealt — post-absorb, overkill
// excluded, captured at the damage-log site) times the effect's
// CalcValueMultiplier (SpellInfo.cpp:528-536). The SpellHealingBonusDone
// percent leg (136 auras + mod-owner SPELLMOD_DAMAGE, Unit.cpp:7505-7632)
// and the SpellHealingBonusTaken direct arms (Unit.cpp:7714-7759) fold on
// the caster's own aura store ahead of the absorb — same as the inline twin
// (creature_area_targets.go). The self-heal runs through
// Unit::HealBySpell — CalcHealAbsorb ahead of the health gain, then
// the heal log (Unit.cpp:6569) fanning out from the caster's
// visibility set — under the C++ caster-alive gate
// (SpellEffects.cpp:1542). HealBySpell's ModifyHealRecieved hook is
// dead in C++ (Unit.cpp:6565-6567 modifies a copy never written
// back), so no AutoBalance scale rides the heal. No threat:
// Unit::DealHeal carries no threat leg.
func (s *Server) applyPetHealthLeechHeal(caster *creatureMotion, spellID uint32, schoolMask uint8, leechDealt uint32) {
	if s == nil || s.Data == nil || caster == nil || leechDealt == 0 {
		return
	}
	leechSpell, found, err := s.Data.Spell(spellID)
	if err != nil || !found || !spellHasEffect(leechSpell, spellEffectHealthLeech) {
		return
	}
	leechIdx := -1
	for i := range leechSpell.Effects {
		if leechSpell.Effects[i].Effect == spellEffectHealthLeech {
			leechIdx = i
			break
		}
	}
	if leechIdx < 0 {
		return
	}
	// SpellEffectInfo::CalcValueMultiplier (SpellInfo.cpp:528-536): the
	// caster mod-owner's SPELLMOD_VALUE_MULTIPLIER folds via
	// GetSpellModOwner — the pet's owner player
	// (Object.cpp:2246-2261).
	modOwner := s.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
	multiplier := calcValueMultiplier(leechSpell, leechIdx, modOwner)
	heal := effectValueMultiplied(leechDealt, multiplier)
	if heal == 0 {
		return
	}
	// Unit::SpellHealingBonusDone (Unit.cpp:7505-7632): for HEALTH_LEECH
	// spells the flat DoneTotal is zeroed (Unit.cpp:7605-7610), so only
	// the DoneTotalMod percent leg survives — the caster's 136 fold plus
	// the owner's scripted arms — followed by the mod-owner
	// SPELLMOD_DAMAGE fold, potion/NONE-gated (creatureLeechHealDoneLegs).
	heal = s.creatureLeechHealDoneLegs(context.Background(), caster, leechSpell, heal)
	// Unit::SpellHealingBonusTaken (Unit.cpp:7714-7759): the direct-heal
	// arms — MOD_HEALING_PCT min/max and the caster-matched
	// MOD_HEALING_RECEIVED — on the caster's own aura store.
	heal = creatureHealingTakenBonus(s, creatureAuraKeyForMotion(caster), caster.GUID, leechSpell, true, heal, false)
	absorbed := s.creatureApplyHealAbsorb(creatureAuraKeyForMotion(caster), uint32(schoolMask), heal)
	netHeal := heal - absorbed
	overheal := uint32(0)
	alive := false
	s.motionMu.Lock()
	if live := s.findCreatureMotionLocked(caster.Map, caster.InstanceID, caster.GUID); live != nil && live.Health > 0 {
		alive = true
		if live.MaxHealth > 0 && uint64(live.Health)+uint64(netHeal) > uint64(live.MaxHealth) {
			overheal = uint32(uint64(live.Health) + uint64(netHeal) - uint64(live.MaxHealth))
		}
		live.Health += netHeal
		if live.MaxHealth > 0 && live.Health > live.MaxHealth {
			live.Health = live.MaxHealth
		}
	}
	s.motionMu.Unlock()
	if alive {
		logPkt := buildSpellHealLog(caster.GUID, caster.GUID, spellID, netHeal, overheal, absorbed, false)
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), logPkt, caster.Map, caster.InstanceID, caster.X, caster.Y, caster.Z, caster.PhaseMask)
	}
}

// standPetReflectReflectorUp runs the DoDamageAndTriggers stand-up arm
// (Spell.cpp:2609-2617) for a pet-path reflect return trip: C++ stands
// TargetInfo::unit — the reflector, resolved from TargetGUID — not
// _spellHitTarget (the pet, PreprocessTarget Spell.cpp:2350). Gated on
// the C++ arms: not friendly to the pet caster, and non-positive or
// dispel-effect. A player reflector stands via its session, a creature
// reflector via standCreatureMotionUp.
func (s *Server) standPetReflectReflectorUp(caster *creatureMotion, reflectorGUID uint64, spell wotlk.Spell) {
	if s == nil || caster == nil || reflectorGUID == 0 || spell.ID == 0 {
		return
	}
	if spellIsPositive(spell) && !spellHasEffect(spell, spellEffectDispel) {
		return
	}
	if s.creatureFriendlyToTarget(caster, reflectorGUID) {
		return
	}
	if rsess := s.findSessionByGUID(reflectorGUID); rsess != nil && rsess.player != nil {
		rsess.standPlayerUp()
		return
	}
	if tm := s.findCreatureMotion(caster.Map, caster.InstanceID, reflectorGUID); tm != nil {
		s.standCreatureMotionUp(tm)
	}
}

// executePetSpellDamage deals one pet-cast spell hit. reflectorGUID is the
// reflecting victim's GUID on a reflect return trip (the damage target is
// the pet itself), or 0 on a direct hit.
// executePetSpellZeroDamageTail runs the Spell::TargetInfo::DoDamageAndTriggers
// tail for a pet-spell hit whose entry damage is zero (Spell.cpp:2560-2575
// !hasHealing && !hasDamage branch): C++ takes that branch when m_damage is
// zero on entry — a damage-effect spell whose computed damage folded to zero
// — and still runs NODAMAGE procs, the stand-up arm, the SpellHitTarget
// hook and the per-hit trigger consumer. The old entry guard returned
// silently, so such a hit ran none of them, unlike both the !hasDamage
// return-trip branch in executePetSpellWithOptions and the fully-mitigated
// arm inside executePetSpellDamage (whose pre-mitigation m_damage > 0 keeps
// the DAMAGE proc type and the TAKEN_DAMAGE flag — both dropped here, since
// entry-zero has neither). No damage log (C++ logs only in the hasDamage
// branch), no health/threat/tap/strip legs (no DealDamage call on this
// branch), no leech (zero basis). Evaded victims never reach here: the
// call sites skip them via resolveReflectTarget, and the miss roll inside
// this function is a damage>0 arm, so no miss model applies on entry zero.
// The done-side proc leg is skipped for ordinary direct hits, matching the
// standing model (no done-side model for ordinary hits); the self-hit
// return trip fires the combined done+taken loop below, like the !hasDamage
// return-trip branch.
func (s *session) executePetSpellZeroDamageTail(ctx context.Context, caster *creatureMotion, target combatTarget, spellID uint32, schoolMask uint8, triggered bool, reflectorGUID uint64) {
	if s == nil || s.server == nil || s.server.Data == nil || caster == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	spellCopy := spell
	// createProcHitMask (Unit.cpp:10179-10247) on the no-damage arm
	// (Spell.cpp:2565-2575): a reflected TargetInfo's MissCondition
	// stays SPELL_MISS_REFLECT, so the switch returns PROC_HIT_REFLECT
	// alone; ordinary zero-damage hits (MissCondition NONE) take the
	// NONE arm's normal bit. reflectorGUID marks the return trip.
	zeroTripHitMask := procHitNormal
	if reflectorGUID != 0 {
		zeroTripHitMask = procHitReflect
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
		if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil && victim.procDeep == 0 {
			victim.procAuraTriggerLoop(ctx, caster.GUID, procEventInfo{
				typeMask:       spellDamageTakenProcTypeMask(spellCopy),
				schoolMask:     uint32(schoolMask),
				spellTypeMask:  procSpellTypeNoDmgHeal,
				spellPhaseMask: procSpellPhaseHit,
				hitMask:        zeroTripHitMask,
				triggered:      triggered,
				eventSpell:     &spellCopy,
				actorGUID:      caster.GUID,
				damage:         0,
			})
		} else if targetMotion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); targetMotion != nil {
			typeMask := spellDamageTakenProcTypeMask(spellCopy)
			if target.GUID == caster.GUID {
				typeMask = spellDamageProcTypeMask(spellCopy) | typeMask
			}
			if typeMask != 0 {
				s.server.fireCreatureAuraProcLoop(ctx, targetMotion, caster.GUID, procEventInfo{
					typeMask:       typeMask,
					schoolMask:     uint32(schoolMask),
					spellTypeMask:  procSpellTypeNoDmgHeal,
					spellPhaseMask: procSpellPhaseHit,
					hitMask:        zeroTripHitMask,
					triggered:      triggered,
					eventSpell:     &spellCopy,
					actorGUID:      caster.GUID,
					damage:         0,
				})
			}
		}
	}
	if reflectorGUID != 0 {
		s.server.standPetReflectReflectorUp(caster, reflectorGUID, spellCopy)
	} else if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
		if !spellIsPositive(spellCopy) || spellHasEffect(spellCopy, spellEffectDispel) {
			victim.standPlayerUp()
		}
	} else if targetMotion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); targetMotion != nil {
		if (!spellIsPositive(spellCopy) || spellHasEffect(spellCopy, spellEffectDispel)) && !s.server.creatureFriendlyToTarget(caster, target.GUID) {
			s.server.standCreatureMotionUp(targetMotion)
		}
	}
	if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
		s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
		s.server.fireCreatureHitTriggers(ctx, caster, spellCopy, spellID, []uint64{target.GUID})
	} else if targetMotion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); targetMotion != nil {
		s.server.fireCreatureLuaEvent(ctx, targetMotion, scripting.CreatureEventOnHitBySpell, s.server.luaMotionCreature(caster), spellID)
		s.server.smartSpellHit(ctx, targetMotion, caster.GUID, spellID)
		s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
		s.server.fireCreatureHitTriggers(ctx, caster, spellCopy, spellID, []uint64{target.GUID})
	}
}

// petSpellMissVerdict rolls WorldObject::SpellHitResult
// (Object.cpp:2617-2663) for one pet-cast spell target: MELEE/RANGED
// spells dispatch to the server creature-caster melee table
// (serverCreatureMeleeMissVerdict), MAGIC spells roll MagicSpellHitResult
// (Object.cpp:2534-2604) — the level-diff base with the pet's
// SPELL_AURA_MOD_SPELL_HIT_CHANCE (55) sum and the owner player's
// SPELLMOD_RESIST_MISS_CHANCE fold, then the 178 debuff-resist arm and
// the 287 deflect arm — the same three arms the
// funnel used to roll after the GO packet. Spell::AddUnitTarget
// (Spell.cpp:2152) rolls before SendSpellGo, so the verdict pass in
// executePetSpellWithOptions runs it ahead of the packet and the funnel
// consumes it instead of re-rolling.
func (s *session) petSpellMissVerdict(ctx context.Context, caster *creatureMotion, target combatTarget, spellID uint32) uint8 {
	if s == nil || s.server == nil || caster == nil {
		return protocol.SpellMissNone
	}
	isPlayerVictim := s.server.findSessionByGUID(target.GUID) != nil
	bonusHit := float64(s.server.creatureAuraSpellHitSum(creatureAuraKeyForMotion(caster)))
	baseHit := int32(magicSpellHitBase(uint8(maxUint32(caster.Level, 1)), target.Level, isPlayerVictim))
	var petSpell wotlk.Spell
	petSpellKnown := false
	if s.server.Data != nil {
		if ps, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			petSpell, petSpellKnown = ps, true
		}
	}
	// DmgClass dispatch (SpellHitResult, Object.cpp:2648-2658): a
	// MELEE/RANGED pet spell rolls MeleeSpellHitResult, not the magic
	// table below — the server creature-caster twin re-based on the pet
	// motion, which carries the head early-outs (IGNORE_HIT_RESULT,
	// self, positive-friendly). Delta: the twin's miss chance carries no
	// SPELLMOD_RESIST_MISS_CHANCE fold (creature-caster convention).
	if target.GUID == caster.GUID {
		return protocol.SpellMissNone
	}
	if petSpellKnown {
		for _, amount := range s.server.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(caster), spellAuraModIncreasesSpellPctToHit, uint32(petSpell.SchoolMask)) {
			bonusHit += float64(amount)
		}
		if ts := s.server.findSessionByGUID(target.GUID); ts != nil && ts.player != nil {
			bonusHit += float64(ts.playerAuraModifierByMiscMask(spellAuraModAttackerSpellHitChance, int32(petSpell.SchoolMask)))
			bonusHit -= float64(int32(spellRatingHitPct(float64(ts.player.CombatRatings[CombatRatingHitTakenSpell]), ts.player.Level)))
			if isAreaEnemySpell(petSpell) {
				bonusHit -= float64(ts.totalAuraModifier(spellAuraModAoeAvoidance))
			}
		} else if tm := s.server.findCreatureMotion(caster.Map, caster.InstanceID, target.GUID); tm != nil {
			if tm.Health == 0 && petSpell.DefenseType == spellDamageClassMagic {
				return protocol.SpellMissNone
			}
			for _, amount := range s.server.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(tm), spellAuraModAttackerSpellHitChance, uint32(petSpell.SchoolMask)) {
				bonusHit += float64(amount)
			}
			if isAreaEnemySpell(petSpell) {
				bonusHit -= float64(s.server.creatureAuraTypeSum(creatureAuraKeyForMotion(tm), spellAuraModAoeAvoidance))
			}
		}
	}
	if petSpellKnown && (petSpell.DefenseType == spellDamageClassMelee || petSpell.DefenseType == spellDamageClassRanged) {
		return s.server.serverCreatureMeleeMissVerdict(ctx, caster, petSpell, target.GUID)
	}
	// SpellHitResult head (Object.cpp:2645-2647): IGNORE_HIT_RESULT
	// spells never miss, on any DmgClass leg.
	if petSpellKnown && petSpell.AttributesEx3&spellAttr3IgnoreHitResult != 0 {
		return protocol.SpellMissNone
	}
	// SpellHitResult positive arm (Object.cpp:2631-2632): a positive
	// spell never misses a non-hostile target. The MELEE/RANGED leg
	// above carries the same arm inside the melee twin; the magic leg
	// below lacked it, so a pet buff on a friendly target could roll
	// MISS. Friendly-proxy per the creature-path convention: a neutral
	// target still rolls, where C++ returns NONE.
	if petSpellKnown && spellIsPositive(petSpell) && s.server.creatureFriendlyToTarget(caster, target.GUID) {
		return protocol.SpellMissNone
	}
	// SpellHitResult DmgClass dispatch (Object.cpp:2658-2659): a
	// NONE-DmgClass spell never rolls the hit table — no MISS, RESIST or
	// DEFLECT. MELEE/RANGED already returned through the melee twin above.
	if petSpellKnown && petSpell.DefenseType != spellDamageClassMagic {
		return protocol.SpellMissNone
	}
	if petSpellKnown {
		modOwner := s.server.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
		baseHit = modOwner.applySpellMod(petSpell, spellModResistMissChance, baseHit)
	}
	if miss := magicSpellHitResultFromBase(float64(baseHit), bonusHit); miss != protocol.SpellMissNone {
		return miss
	}
	if petSpellKnown {
		if s.spellMechanicResisted(ctx, petSpell, target.GUID, s.server.findSessionByGUID(target.GUID)) {
			return protocol.SpellMissResist
		}
		if s.spellDebuffResisted(ctx, petSpell, target.GUID, s.server.findSessionByGUID(target.GUID)) {
			return protocol.SpellMissResist
		}
		if s.spellDeflectedByVictim(ctx, target.GUID, s.server.findSessionByGUID(target.GUID), caster.X, caster.Y) {
			return protocol.SpellMissDeflect
		}
	}
	return protocol.SpellMissNone
}

func (s *session) executePetSpellDamage(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID, damage uint32, schoolMask uint8, triggered bool, reflectorGUID uint64, missVerdict uint8, hasMissVerdict bool, taking *spellModTakingContext) {
	if s == nil || s.server == nil || caster == nil {
		return
	}
	target, ok := s.getCombatTarget(ctx, targetGUID)
	// Ghost leg mirrors WorldObject::IsValidAttackTarget's "can't attack dead"
	// (Object.cpp:2935-2937): ghosts carry Health=1 in Go.
	if !ok || target.Health == 0 || s.ghostAttackTargetBlocked(targetGUID) {
		return
	}
	if damage == 0 {
		// Spell::PreprocessSpellHit (Spell.cpp:2743-2744) HITBYSPELL arm for
		// a pet caster: a non-damaging hit still strips the victim's
		// HITBYSPELL-flagged auras at hit time — the zero-damage tail
		// below runs no strip, and the damage arms' strip never fires
		// here. Missed hits and reflect return trips stay out (the
		// return trip's effective target is the caster itself).
		// Excepting the hitting spell: the pre-effect loop in
		// executePetSpellWithOptions already stripped pre-existing
		// auras on the main path, so this leg must not strip a
		// just-applied own aura from an earlier effect — the
		// damage-arm rule, extended to the zero-damage tail.
		if reflectorGUID == 0 && (!hasMissVerdict || missVerdict == protocol.SpellMissNone) {
			s.server.stripHitBySpellAurasForCreatureCaster(caster, targetGUID, spellID)
		}
		s.executePetSpellZeroDamageTail(ctx, caster, target, spellID, schoolMask, triggered, reflectorGUID)
		return
	}
	isPlayerVictim := s.server.findSessionByGUID(target.GUID) != nil
	hitInfo := uint32(0)
	resisted := uint32(0)
	absorbed := uint32(0)
	// Unit::CalculateSpellDamageTaken block arm (Unit.cpp:1013-1062): the
	// melee/ranged-DmgClass block subtraction lands post-crit, pre-resilience
	// on the pet path too.
	blocked := uint32(0)
	fullBlock := false
	missKind := protocol.SpellMissNone
	if hasMissVerdict && missVerdict != protocol.SpellMissNone {
		// Pre-GO verdict (Spell::AddUnitTarget, Spell.cpp:2152) consumed
		// here instead of a second roll: the GO packet already reported
		// this target's miss, so the funnel must agree with it.
		missKind = missVerdict
		damage = 0
		hitInfo = 0x01
	}
	if target.GUID != caster.GUID && !hasMissVerdict {
		// WorldObject::MagicSpellHitResult (Object.cpp:2555): the caster's
		// m_modSpellHitChance arm runs for any unit caster — the pet's live
		// SPELL_AURA_MOD_SPELL_HIT_CHANCE (55) sum (AuraEffect::
		// HandleModSpellHitChance's creature arm) folds in here in percent
		// units. Player-cast pet buffs land in the creature aura store, so
		// the fold sees them; victim-side 186/160 arms stay parked (no
		// misc-masked creature aura sum), same as the player path.
		bonusHit := float64(0)
		if s.server != nil {
			bonusHit = float64(s.server.creatureAuraSpellHitSum(creatureAuraKeyForMotion(caster)))
		}
		// WorldObject::MagicSpellHitResult (Object.cpp:2534-2536): the
		// SPELLMOD_RESIST_MISS_CHANCE arm runs on the pet's mod owner —
		// the owner player (Object.cpp:2246-2261); nil for a possessed
		// wild caster — folding the int32 level-diff base before the
		// aura legs.
		baseHit := int32(magicSpellHitBase(uint8(maxUint32(caster.Level, 1)), target.Level, isPlayerVictim))
		var petSpell wotlk.Spell
		petSpellKnown := false
		if s.server != nil && s.server.Data != nil {
			if ps, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
				petSpell, petSpellKnown = ps, true
				modOwner := s.server.spellModOwnerSession(caster.Map, caster.InstanceID, caster.GUID)
				baseHit = modOwner.applySpellMod(petSpell, spellModResistMissChance, baseHit)
			}
		}
		// SpellHitResult immune head (Object.cpp:2617-2627) on the
		// fallback roll: no-GO backlash casts still resolve
		// AddUnitTarget verdicts in C++, so an immune backlash target
		// reports IMMUNE here instead of rolling the table.
		if petSpellKnown && s.server.serverCreatureSpellImmuneVerdict(ctx, caster, petSpell, targetGUID) {
			missKind = protocol.SpellMissImmune
			damage = 0
			hitInfo = 0x01
		} else if petSpellKnown && spellIsPositive(petSpell) && s.server.creatureFriendlyToTarget(caster, targetGUID) {
			// SpellHitResult positive arm (Object.cpp:2631-2632):
			// no roll on a non-hostile target.
		} else if petSpellKnown && (petSpell.DefenseType == spellDamageClassMelee || petSpell.DefenseType == spellDamageClassRanged) {
			if miss := s.server.serverCreatureMeleeMissVerdict(ctx, caster, petSpell, targetGUID); miss != protocol.SpellMissNone {
				missKind = miss
				damage = 0
				hitInfo = 0x01
			}
		} else if petSpellKnown && petSpell.DefenseType == spellDamageClassNone {
			// SpellHitResult (Object.cpp:2658-2659): a NONE-DmgClass spell
			// never rolls the hit table — no MISS, RESIST or DEFLECT.
		} else if miss := magicSpellHitResultFromBase(float64(baseHit), bonusHit); miss != protocol.SpellMissNone {
			missKind = miss
			damage = 0
			hitInfo = 0x01
		} else if petSpellKnown {
			// WorldObject::MagicSpellHitResult (Object.cpp:2585-2592): the
			// SPELL_AURA_MOD_DEBUFF_RESISTANCE (178) arm runs for pet-cast
			// spells too (pet debuff spells carry aura effects).
			if s.spellDebuffResisted(ctx, petSpell, targetGUID, s.server.findSessionByGUID(target.GUID)) {
				missKind = protocol.SpellMissResist
				damage = 0
				hitInfo = 0x01
			} else if s.spellDeflectedByVictim(ctx, targetGUID, s.server.findSessionByGUID(target.GUID), caster.X, caster.Y) {
				// WorldObject::MagicSpellHitResult (Object.cpp:2597-2604):
				// the SPELL_AURA_DEFLECT_SPELLS (287) arm runs for
				// pet-cast spells too (any unit caster).
				missKind = protocol.SpellMissDeflect
				damage = 0
				hitInfo = 0x01
			}
		}
	}
	// Unit::CalculateAOEAvoidance (Unit.cpp:12397-12404) via
	// Spell::DoEffectOnLaunchTarget (Spell.cpp:7759): a pet caster's
	// GUID IsAnyTypeCreature, so area-effect damage takes both the
	// victim's 229 product and the 310 creature-caster arm, ahead of
	// the taken pipeline.
	if damage > 0 && s.server.Data != nil {
		if aoeSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found && spellHasAreaDamageEffect(aoeSpell) && aoeSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
			if isPlayerVictim {
				if victim := s.server.findSessionByGUID(target.GUID); victim != nil {
					damage = calculateAOEAvoidance(damage, victim.auraTypeModifiersByMiscMask(spellAuraModAoeDamageAvoidance, uint32(schoolMask)), victim.auraTypeModifiersByMiscMask(spellAuraModCreatureAoeDamageAvoidance, uint32(schoolMask)), caster.GUID)
				}
			} else {
				victimKey := creatureAuraKeyForTarget(target)
				damage = calculateAOEAvoidance(damage, creatureAuraModifiersByMiscMask(s.server, victimKey, spellAuraModAoeDamageAvoidance, uint32(schoolMask)), creatureAuraModifiersByMiscMask(s.server, victimKey, spellAuraModCreatureAoeDamageAvoidance, uint32(schoolMask)), caster.GUID)
			}
		}
	}
	// Unit::CalculateSpellDamageTaken (Unit.cpp:987-1132): the victim-side
	// taken pct legs run on every direct hit ahead of the armor arm —
	// Spell::EffectSchoolDMG folds Unit::SpellDamageBonusTaken
	// (Unit.cpp:7052) on the direct-damage roll. The identity early-out
	// is damagetype == DIRECT_DAMAGE (0, weapon damage — Unit.h:313),
	// NOT SPELL_DIRECT_DAMAGE (1), so direct spell damage takes the
	// fold. The Ex twins carry the creature caster by GUID: the
	// from-caster multiplier (Unit.cpp:7100-7108) keys on caster.GUID
	// and the Sanctified Wrath clawback (Unit.cpp:7110-7123) reads the
	// pet's own MOD_IGNORE_TARGET_RESIST (269) amounts from the
	// creature aura store via casterIgnoreResistAmounts.
	if damage > 0 && s.server != nil && s.server.Data != nil {
		if takenSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			ignoreResist := casterIgnoreResistAmounts(s.server, caster.Map, caster.InstanceID, caster.GUID, uint32(schoolMask))
			if isPlayerVictim {
				if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
					damage = spellDamageBonusTakenEx(damage, takenSpell, uint32(schoolMask), victim, caster.GUID, ignoreResist, 1.0, 0)
				}
			} else {
				damage = creatureSpellDamageBonusTakenEx(s.server, damage, takenSpell, uint32(schoolMask), creatureAuraKeyForTarget(target), caster.GUID, ignoreResist, 1.0, 0)
			}
		}
	}
	var petResistInput spellResistInput
	// GetCreatureResistanceBonus (Creature.cpp:3720) bot-victim leg
	// (Unit.cpp:1796-1797); a player victim resolves no motion.
	petResistInput.victimResistBonus = s.server.creatureResistanceBonusByGUID(target.Map, target.InstanceID, targetGUID)
	petPenetration := uint32(0)
	var petSpell wotlk.Spell
	petSpellKnown := false
	if s.server != nil && s.server.Data != nil {
		if sp, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			petSpell, petSpellKnown = sp, true
		}
	}
	if petSpellKnown {
		petResistInput.ignoreResistances = petSpell.AttributesEx4&spellAttr4IgnoreResistances != 0
		petResistInput.binary = petSpell.AttributesCu&spellAttr0CuBinarySpell != 0
		petResistInput.hybrid = petSpell.SchoolMask&spellSchoolMaskNormal != 0 && petSpell.SchoolMask&0x7E != 0
		// Unit.cpp:1786-1789: pets inherit the spell-mod owner's (the
		// calling session is the owner's) 123-term and spell penetration.
		petResistInput.targetResistMod = s.casterTargetResistMod(uint32(schoolMask))
		if s.player != nil && caster.OwnerGUID != 0 && caster.OwnerGUID == s.playerGUID {
			petPenetration = s.player.SpellPenetration
		}
	}
	if damage > 0 && schoolMask&spellSchoolMaskNormal != 0 {
		// Unit::CalculateSpellDamageTaken (Unit.cpp:1002-1006): the
		// physical-school armor arm runs for pet casters too. A null
		// spellInfo runs the arm in C++, so an unknown spell runs it here;
		// the 270 affect gate needs the spell row and is skipped then.
		// Hybrid (melee+magic) spells skip this arm: C++ strips the NORMAL
		// bit at load (SpellMgr.cpp:2830), so IsDamageReducedByArmor is
		// false for them, and the armor comparison moves into
		// CalcSpellResistedDamage (Unit.cpp:1764-1770) — which runs even
		// under CU_IGNORE_ARMOR.
		armorSpell := petSpell
		armorSpellKnown := petSpellKnown
		// The victim's live pet armor fold (Guardian::UpdateArmor,
		// StatSystem.cpp:1316-1330): pet victims fold their aura legs
		// here like the melee/ranged/spell damage paths do.
		armorValue := float64(target.Armor)
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, targetGUID); tm != nil {
			armorValue = s.server.liveCreatureArmor(creatureAuraKeyForTarget(target), tm, float64(target.Armor))
		}
		armor := s.server.creatureIgnoreTargetResistArmorForSpell(creatureAuraKeyForMotion(caster), armorValue, armorSpell, armorSpellKnown)
		// Hybrid spells skip this arm (the figure is computed post-crit at
		// the resist call); the hybrid leg runs even under CU_IGNORE_ARMOR.
		// SPELL_ATTR4_FIXED_DAMAGE skips the whole taken-mitigation block
		// (Unit.cpp:999-1000), like the player twin.
		if !petResistInput.hybrid && (!armorSpellKnown || armorSpell.Attributes&spellAttr0CUIgnoreArmor == 0) && (!armorSpellKnown || armorSpell.AttributesEx4&spellAttr4FixedDamage == 0) {
			damage = calcArmorReducedDamage(armor, uint8(maxUint32(caster.Level, 1)), target.Level, damage)
		}
	}
	// NpcBot spell multiplier (Unit.cpp:1014-1022, 1088-1095): an
	// IsNPCBotOrPet caster scales post-armor, pre-crit, inside the
	// SPELL_ATTR4_FIXED_DAMAGE guard; NORMAL school takes the
	// physical mod, MAGIC the spell mod.
	if damage > 0 && petSpellKnown && petSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
		damage = s.server.applyBotDamageMultiplier(caster.FlagsExtra, uint32(schoolMask), damage)
	}
	// Unit::SpellCritChanceDone (Unit.cpp:7167-7212) creature arm: pets may
	// crit with spells (the IsNPCBotOrPet exception to the "mobs can't crit"
	// rule). The crit bonus sits in the CalculateSpellDamageTaken DmgClass
	// switch (Unit.cpp:1023-1040), post-armor, pre-resilience — so the roll
	// and bonus land here, ahead of the resist leg and the resilience arm.
	// DoEffectOnLaunchTarget rolls crit per TargetInfo with no self-target
	// exclusion (Spell.cpp:7782-7790), so a reflect return trip (target ==
	// caster) rolls like any other hit.
	isCrit := false
	// SPELL_ATTR4_FIXED_DAMAGE skips the whole taken-mitigation block
	// (Unit.cpp:999-1000): a fixed-damage spell never rolls or lands a
	// crit — the roll, the bonus and the log crit bit all sit inside the
	// DmgClass switch the guard wraps.
	if damage > 0 && s.server != nil && s.server.Data != nil && !(petSpellKnown && petSpell.AttributesEx4&spellAttr4FixedDamage != 0) {
		if critSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			// Unit::SpellCritChanceDone (Unit.cpp:7169-7172): a wild
			// creature with no spell-mod owner never crits — the done
			// chance stays zero for a possessed wild caster, and the
			// taken fold below composes on that zero like C++.
			chance := 0.0
			// Spell::DoEffectOnLaunchTarget (Spell.cpp:7782-7790): the taken
			// fold runs unconditionally — no done-gate before it.
			// Unit::SpellCritChanceDone (Unit.cpp:7209-7210): the
			// owner's SPELLMOD_CRITICAL_CHANCE folds in via
			// GetSpellModOwner() — the pet's mod owner, nil for a
			// possessed wild caster.
			if modOwner := s.server.petCritModOwner(caster); modOwner != nil {
				// SPELLMOD_CRITICAL_CHANCE + max(0) fold inside
				// creatureSpellCritChanceDone; DmgClass-NONE returns
				// 0 before the spellmod tail, and the Taken fold
				// below is skipped for NONE, so a NONE spell cannot
				// roll a spellmod-fabricated crit on this path.
				chance = s.server.creatureSpellCritChanceDone(creatureAuraKeyForMotion(caster), caster.FlagsExtra&0x20000 != 0, schoolMask, critSpell, true, modOwner)
			}
			if critSpell.DefenseType == spellDamageClassMagic || critSpell.DefenseType == spellDamageClassMelee || critSpell.DefenseType == spellDamageClassRanged {
				// Unit::SpellCritChanceTaken (Unit.cpp:7228-7240):
				// MAGIC takes 179 pre-resilience and 197 post, the
				// resilience crit-chance reduction runs when the pet's
				// owner is a player (CanApplyResilience,
				// Unit.cpp:12333 — the pre-charm owner: a creature-charmed
				// pet resolves to nil and skips the reduction), and
				// MELEE/RANGED take the
				// GetUnitCriticalChanceTaken leg (Unit.cpp:2858-2901).
				// Caster-side scripted arms (Shatter 849/910/911 etc.)
				// read the caster creature's aura snapshot inside
				// creatureSpellCritChanceTaken (scriptedTakenCritBonusCore).
				var vicSess *session
				if isPlayerVictim {
					vicSess = s.server.findSessionByGUID(target.GUID)
				}
				chance = s.server.creatureSpellCritChanceTaken(chance, vicSess, creatureAuraKeyForTarget(target), isPlayerVictim, caster.GUID, caster.Level, uint32(target.Level), schoolMask, critSpell, s.server.creatureCasterCanApplyResilience(caster))
			}
			isCrit = chance > 0 && rand.Float64() < chance
			if isCrit {
				// Unit::SpellCriticalDamageBonus (Unit.cpp:7411-7449) /
				// the melee/ranged arm (Unit.cpp:1045-1062): the pet's
				// 163/169 crit-damage auras now fold from the creature
				// store (the old nil-session call carried only the base
				// half/double), plus the victim's 203/204 on the
				// melee/ranged arm.
				mask, _ := s.targetCreatureTypeMask(ctx, targetGUID)
				var vicSess *session
				if isPlayerVictim {
					vicSess = s.server.findSessionByGUID(target.GUID)
				}
				// The pet's GetSpellModOwner() is its owner — the calling
				// session — so the owner's SPELLMOD_CRIT_DAMAGE_BONUS folds
				// into both crit-bonus arms.
				if critSpell.DefenseType == spellDamageClassMagic {
					damage = s.server.creatureSpellCriticalDamageBonus(creatureAuraKeyForMotion(caster), uint32(schoolMask), damage, mask, critSpell, s)
				} else {
					damage = s.server.creatureSpellWeaponCritDamageBonus(creatureAuraKeyForMotion(caster), creatureAuraKeyForTarget(target), vicSess, isPlayerVictim, uint32(schoolMask), damage, critSpell, mask, s)
				}
				hitInfo |= 0x02
			}
		}
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2527-2535): the
	// IsImmunedToDamage check is the FIRST arm of the damage block -
	// ahead of CalculateSpellDamageTaken (Spell.cpp:2538), so ahead of
	// the block, resilience, resist and absorb legs below. On immune the
	// damage zeroes and NO damage-log packet is sent ("no packet found
	// in sniffs"); DealSpellDamage never runs, so no hooks, strips,
	// leech or shield consumption fire. C++ gates the check on
	// m_damage > 0 - a miss never consults immunity.
	if damage > 0 && petSpellKnown {
		immuneToDmg := false
		if isPlayerVictim {
			if vs := s.server.findSessionByGUID(target.GUID); vs != nil && vs.player != nil {
				immuneToDmg = vs.isImmuneToDamageSpell(petSpell, uint32(schoolMask))
			}
		} else if s.findCreatureMotion(target.GUID) != nil {
			immuneToDmg = creatureImmuneToDamageSpell(s.server, creatureAuraKeyForTarget(target), petSpell, uint32(schoolMask))
		}
		if immuneToDmg {
			// Reflect return trip: C++ still runs the stand-up, hook
			// and trigger legs on an immune hit (DoDamageAndTriggers gates
			// them only on MissCondition != EVADE and a non-null
			// _spellHitTarget) — only the damage pipeline returns nothing.
			// The proc loop runs too, ahead of those legs (Spell.cpp:2581
			// precedes 2609): the damage arm's immunity check ASSIGNS
			// PROC_HIT_IMMUNE (Spell.cpp:2540-2546), and the TAKEN_DAMAGE
			// flag is ORed only by the non-immune else arm, so an immune
			// return trip carries IMMUNE with no TAKEN_DAMAGE flag.
			// A direct immune hit runs the same DoDamageAndTriggers tail
			// on the victim (Spell.cpp:2581-2652): the proc loop with
			// the IMMUNE mask and no TAKEN_DAMAGE flag (the damage arm
			// bypasses the TAKEN_DAMAGE OR), then the stand-up, hook
			// and trigger legs — only the damage pipeline returns
			// nothing, so no log, hooks, strips, threat or leech fire.
			if target.GUID == caster.GUID {
				if spell, found, err := s.server.Data.Spell(spellID); err == nil && found && spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
					typeMask := spellDamageProcTypeMask(spell) | spellDamageTakenProcTypeMask(spell)
					if typeMask != 0 {
						spellCopy := spell
						s.server.fireCreatureAuraProcLoop(ctx, caster, caster.GUID, procEventInfo{
							typeMask:       typeMask,
							schoolMask:     uint32(schoolMask),
							spellTypeMask:  procSpellTypeDamage,
							spellPhaseMask: procSpellPhaseHit,
							hitMask:        procHitImmune,
							triggered:      triggered,
							eventSpell:     &spellCopy,
							actorGUID:      caster.GUID,
							damage:         0,
						})
					}
				}
			}
			if reflectorGUID == 0 && target.GUID != caster.GUID {
				if isPlayerVictim {
					if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil && victim.procDeep == 0 {
						victim.procSpellHitTakenAuraTriggers(ctx, caster.GUID, spellID, true, true, false, false, isCrit, 0, 0, triggered, false, 0, false, false)
					}
				} else if targetMotion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); targetMotion != nil {
					if spell, found, err := s.server.Data.Spell(spellID); err == nil && found && spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
						typeMask := spellDamageTakenProcTypeMask(spell)
						if typeMask != 0 {
							spellCopy := spell
							s.server.fireCreatureAuraProcLoop(ctx, targetMotion, caster.GUID, procEventInfo{
								typeMask:       typeMask,
								schoolMask:     uint32(schoolMask),
								spellTypeMask:  procSpellTypeDamage,
								spellPhaseMask: procSpellPhaseHit,
								hitMask:        procHitImmune,
								triggered:      triggered,
								eventSpell:     &spellCopy,
								actorGUID:      caster.GUID,
								damage:         0,
							})
						}
					}
				}
				s.firePetSpellDoneSideProcs(ctx, caster, target.GUID, spellID, schoolMask, triggered, isCrit, true, taking)
			}
			if reflectorGUID != 0 {
				s.server.standPetReflectReflectorUp(caster, reflectorGUID, petSpell)
				// Return-trip target-side leg (Spell.cpp:2629): the
				// reflected spell's _spellHitTarget is the caster
				// itself, so its own SPELLHIT event fires ahead of
				// the caster-side leg.
				s.server.smartSpellHit(ctx, caster, caster.GUID, spellID)
				s.server.fireCreatureSpellHitTarget(ctx, caster, caster.GUID, spellID)
				s.server.fireCreatureHitTriggers(ctx, caster, petSpell, spellID, []uint64{caster.GUID})
			} else if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
				if !spellIsPositive(petSpell) || spellHasEffect(petSpell, spellEffectDispel) {
					victim.standPlayerUp()
				}
				s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
				s.server.fireCreatureHitTriggers(ctx, caster, petSpell, spellID, []uint64{target.GUID})
			} else if targetMotion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); targetMotion != nil {
				if (!spellIsPositive(petSpell) || spellHasEffect(petSpell, spellEffectDispel)) && !s.server.creatureFriendlyToTarget(caster, target.GUID) {
					s.server.standCreatureMotionUp(targetMotion)
				}
				s.server.fireCreatureLuaEvent(ctx, targetMotion, scripting.CreatureEventOnHitBySpell, s.server.luaMotionCreature(caster), spellID)
				s.server.smartSpellHit(ctx, targetMotion, caster.GUID, spellID)
				s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
				s.server.fireCreatureHitTriggers(ctx, caster, petSpell, spellID, []uint64{target.GUID})
			}
			return
		}
	}
	// Unit::CalculateSpellDamageTaken block arm (Unit.cpp:1013-1062) with
	// Unit::isSpellBlocked (Unit.cpp:2412-2430): melee/ranged-DmgClass
	// physical-school spells can be blocked from a pet caster — the block
	// chance and shield value are victim-side. Runs post-crit and
	// pre-resilience, matching the C++ arm order; the block roll and the
	// crit roll are independent Bernoulli trials in C++, so Go's order is
	// damage-exact. A creature victim mid cast-bar blocks (the player
	// path's mid-cast gate has no creature cast-bar model — same delta as
	// the player path's documented gaps).
	if damage > 0 && s.server != nil && s.server.Data != nil {
		if blockSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			var vicSess *session
			if isPlayerVictim {
				vicSess = s.server.findSessionByGUID(target.GUID)
			}
			if b, ok := s.server.spellTakenBlockAmountFrom(target, isPlayerVictim, vicSess, blockSpell, damage, uint8(maxUint32(caster.Level, 1)), caster.X, caster.Y); ok {
				blocked = b
				damage -= b
				fullBlock = blocked > 0 && damage == 0
			}
		}
	}
	// Unit::CalculateSpellDamageTaken (Unit.cpp:1079-1080): the
	// MELEE/RANGED-DmgClass arm reduces by the melee/ranged taken
	// rating, not the spell one.
	resilCR := uint8(CombatRatingCritTakenSpell)
	if resilSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found && resilSpell.DefenseType != spellDamageClassMagic {
		if spellWeaponAttackType(resilSpell) == protocol.RangedAttack {
			resilCR = CombatRatingCritTakenRanged
		} else {
			resilCR = CombatRatingCritTakenMelee
		}
	}
	// Unit::CalculateSpellDamageTaken (Unit.cpp:1079, 1105): the resilience
	// arm runs only when the caster CanApplyResilience() (Unit.cpp:12333) —
	// the pet's owner must be a player (pre-charm owner) and the pet must
	// not be a vehicle — and SPELL_ATTR4_FIXED_DAMAGE skips the whole
	// taken-mitigation block (Unit.cpp:999-1000). The absorb leg below is
	// NOT resilience-gated in C++ and stays outside the gate.
	casterCanResil := s.server.creatureCasterCanApplyResilience(caster) && (!petSpellKnown || petSpell.AttributesEx4&spellAttr4FixedDamage == 0)
	if isPlayerVictim {
		if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil {
			if casterCanResil {
				victim.applyResilienceToDamage(true, &damage, isCrit, resilCR)
			}
		}
	} else if targetMotion := s.findCreatureMotion(target.GUID); targetMotion != nil && s.server.creatureVictimTakesResilience(targetMotion) {
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim
		// owned by a player takes the owner's damage resilience — same
		// crit + damage reduction arms as the player-victim call above,
		// still behind the caster's CanApplyResilience gate. A non-player
		// vehicle victim takes none (Unit.cpp:12342-12343).
		if ownerSess := s.server.ownerPlayerSessionOfMotion(targetMotion); ownerSess != nil && casterCanResil {
			ownerSess.applyResilienceToDamage(true, &damage, isCrit, resilCR)
		}
	}
	// ModifySpellDamageTaken: the AutoBalance damage multiplier scales the
	// post-resilience damage, ahead of the resist/absorb tail
	// (Unit.cpp:1114-1115) — the creature-twin precedent
	// (creature_area_targets.go:2484).
	damage = s.server.autoBalanceModifyDealDamageOnMap(caster, target.Map, damage)
	preResistDmg := damage
	if damage > 0 && schoolMask > 1 {
		// AuraEffect::HandleAuraModResistance (SpellAuraEffects.cpp:3255):
		// the live 22 flat amounts fold into a pet victim's resistances.
		resistances := s.server.petFoldedResistances(creatureAuraKeyForTarget(target), target.Resistances)
		// Unit::CalcSpellResistedDamage (Unit.cpp:1764-1770): the hybrid
		// armor figure is evaluated on the CalcAbsorbResist entry damage
		// (post-resilience here), like the C++ leg inside DealDamage.
		if petResistInput.hybrid {
			armorValue := float64(target.Armor)
			if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, targetGUID); tm != nil {
				armorValue = s.server.liveCreatureArmor(creatureAuraKeyForTarget(target), tm, float64(target.Armor))
			}
			armor := s.server.creatureIgnoreTargetResistArmorForSpell(creatureAuraKeyForMotion(caster), armorValue, petSpell, petSpellKnown)
			petResistInput.hybridArmorReduced = calcArmorReducedDamage(armor, uint8(maxUint32(caster.Level, 1)), target.Level, damage)
		}
		resisted, damage = calcMagicSpellResistance(damage, schoolMask, resistances, uint8(maxUint32(caster.Level, 1)), target.Level, !isPlayerVictim, false, s.server.creatureIgnoreResistPctForSpell(creatureAuraKeyForMotion(caster), petSpell, petSpellKnown, uint32(schoolMask)), petResistInput, petPenetration)
	}
	if isPlayerVictim {
		if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil && damage > 0 {
			// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): max(194 misc-masked pct, 245 ability pct affecting the cast spell) of the damage bypasses the victim's shields. C++ takes the pct on the pre-resist entry damage (:1853) and re-adds it after the absorb loops (:1975); the pool is the post-resist damage less the bypass, floored at zero (ModifyDamage clamp, Unit.cpp:194-196).
			bypass := absorbIgnoreBypass(preResistDmg, s.server.creatureAbsorbIgnorePctForSpell(creatureAuraKeyForMotion(caster), uint32(schoolMask), spellID))
			pool := damage
			if bypass > pool {
				pool = 0
			} else {
				pool -= bypass
			}
			absorbed, damage = victim.applyAbsorptionShields(pool, schoolMask)
			damage += bypass
		}
	}
	if !isPlayerVictim && damage > 0 {
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): shield absorbs on a
		// creature victim soak pet spell damage, matching the player
		// funnel's creature arm (spells.go:15360); the attacker's 194/245
		// bypass pct folds the pet's creature aura key.
		bypass := absorbIgnoreBypass(preResistDmg, s.server.creatureAbsorbIgnorePctForSpell(creatureAuraKeyForMotion(caster), uint32(schoolMask), spellID))
		pool := damage
		if bypass > pool {
			pool = 0
		} else {
			pool -= bypass
		}
		absorbed, damage = s.server.applyCreatureAbsorptionShields(creatureAuraKeyForTarget(target), pool, schoolMask)
		damage += bypass
	}
	// Unit::CalculateSpellDamageTaken (Unit.cpp:1127-1131): the HitInfo
	// absorb/resist bits — full when the pre-resist damage is wholly
	// absorbed/resisted, partial otherwise — computed here from the
	// CalcAbsorbResist entry damage, ahead of the damage log below.
	if absorbed > 0 {
		if preResistDmg-absorbed == 0 {
			hitInfo |= protocol.HitInfoFullAbsorb
		} else {
			hitInfo |= protocol.HitInfoPartialAbsorb
		}
	}
	if resisted > 0 {
		if preResistDmg-resisted == 0 {
			hitInfo |= protocol.HitInfoFullResist
		} else {
			hitInfo |= protocol.HitInfoPartialResist
		}
	}
	overkill := uint32(0)
	if damage >= target.Health {
		overkill = damage - target.Health
	}
	// Spell::EffectHealthLeech leech basis (SpellEffects.cpp:1539-1540):
	// the damage the target actually lost — post-absorb, overkill
	// excluded — captured before the damage legs mutate health; the
	// caster-heal arm lands at the end of this function with the other
	// cast-completion legs, mirroring the inline twin
	// (creature_area_targets.go). The basis is the pre-DealDamage
	// damage: the C++ effect runs in the HIT_TARGET phase
	// (Spell.cpp:2909), ahead of DealDamage's CHEAT_GOD return
	// (Unit.cpp:735-737), so a god-cheat victim still feeds the heal —
	// the damage log below likewise carries the pre-negation amount.
	leechDealt := damage - overkill
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2524-2545): the
	// damage log lives inside the m_damage > 0 arm — a miss never logs
	// (its GO miss entry reports it, now that the verdict rolls before
	// SendSpellGo like C++ AddUnitTarget). Fully-mitigated hits still
	// log: their pre-mitigation damage was > 0, so the arm ran.
	if hitInfo&0x01 == 0 {
		logPacket := buildSpellNonMeleeDamageLog(target.GUID, caster.GUID, spellID, damage, overkill, schoolMask, absorbed, resisted, hitInfo, blocked)
		// SendMessageToSet on the pet caster: fan out from the pet's
		// position/phase; the owner receives it only in range.
		s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPacket, caster.Map, caster.InstanceID, caster.X, caster.Y, caster.Z, caster.PhaseMask)
	}
	if damage == 0 {
		// A missed or deflected hit never reaches Unit::DealDamage in C++
		// (hitInfo 0x01 returns above). A zero-damage hit that reaches the
		// damage block — fully absorbed, or fully resisted inside
		// CalcSpellResistedDamage (Unit.cpp:1704-1770 can roll 10/10) —
		// still runs DealDamage's pre-return legs (Spell.cpp:2548 calls
		// DealSpellDamage on the pre-mitigation damage>0 arm): the AI
		// hooks and the TAKE_DAMAGE strip fire; only tap, threat and
		// engage are skipped at the !damage return (Unit.cpp:814-818).
		// The AI hooks arm (Unit.cpp:700-704) is C++-true here too and fires
		// ahead of the god return and the strips — the player arm fires it
		// like the creature arm below.
		if hitInfo&0x01 != 0 {
			s.firePetSpellMissNodmgProcs(ctx, caster, target, spellID, missKind, triggered, taking)
			return
		}
		if isPlayerVictim {
			// Unit::DealDamage (Unit.cpp:700-704): the DamageTaken/DamageDealt
			// AI hooks fire at the top of DealDamage on every non-miss hit —
			// ahead of the CHEAT_GOD return (Unit.cpp:735-737) and the strip
			// arms (Unit.cpp:738+). The victim is a player (no BossAI leg)
			// and the pet motion carries no BossAI, so both legs are
			// documented no-fires today (pet_combat.go convention); the call
			// holds the hook point like the creature arm below.
			if s.server != nil && caster != nil {
				// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
				// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of
				// the lock — the actions take motionMu
				// (smartDamagedPreLock). The victim is a player and the
				// pet attacker carries no SmartAI, so both legs are
				// no-fires; the call holds the fire point.
				s.server.smartDamagedPreLock(ctx, nil, caster, caster.GUID, target.GUID, damage)
				s.server.motionMu.Lock()
				fireDealDamageAIHooks(ctx, s.server, nil, caster, caster.GUID, target.GUID, &damage)
				s.server.motionMu.Unlock()
			}
			// Unit::DealDamage (Unit.cpp:739-747): the TAKE_DAMAGE-interrupt
			// strip runs before the !damage early-return — a fully resisted
			// or absorbed hit strips too (Spell.cpp:2548 calls
			// DealSpellDamage on the pre-mitigation damage>0 arm). Like the
			// non-zero arm's procSpellDirectDamageAuras twin, the strip is
			// skipped for SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS spells and
			// excludes the damaging spell's own auras; the DIRECT_DAMAGE
			// strip (Unit.cpp:897-898, past the !damage return) does not
			// run here. The HITBYSPELL strip DOES run here, excepting the
			// hitting spell: Spell::PreprocessSpellHit (Spell.cpp:2743-2744)
			// strips it at spell-hit time on every non-miss hit — including
			// fully absorbed/resisted ones — and the pet funnel never models
			// the hit arm, so the damage-time path is its only coverage for
			// other spells' auras; excepting the hitting spell keeps a spell's
			// own just-applied HITBYSPELL aura out of its own damage leg. The absorbed-gated legs
			// below (Unit.cpp:749-761, 814-818: ABORT_ON_DMG abort and
			// absorbed rage, both keyed on cleanDamage->absorbed_damage)
			// stay gated; the god arm above returns before all of these
			// in C++.
			if s.server != nil {
				if victim := s.server.findSessionByGUID(target.GUID); victim != nil && victim.player != nil && !victim.godCheatActive() {
					if tickDamageBreaksAuras(s.server, spellID) {
						victim.removeAurasWithInterruptFlags(auraInterruptFlagTakeDamage, spellID)
					}
					victim.removeAurasWithInterruptFlags(auraInterruptFlagHitBySpell, spellID)
					if absorbed > 0 {
						victim.grantRageFromDamageTaken(ctx, absorbed)
						victim.interruptAbsorbedCast()
					}
				}
			}
			return
		}
		// Unit::DealDamage (Unit.cpp:700-703): the DamageTaken/DamageDealt AI
		// hooks fire at the top of DealDamage on every non-miss hit — a fully
		// resisted zero-damage hit notifies the AI too, not just absorbed
		// ones (Spell.cpp:2548 calls DealSpellDamage on the pre-mitigation
		// damage>0 arm).
		// The pre-return legs (Unit.cpp:814-818) then grant absorbed rage
		// (absorbed-gated, like C++'s cleanDamage->absorbed_damage check) and
		// return before the tap, threat and engage legs, like C++.
		var tm *creatureMotion
		var pendingRage map[int]uint32
		var pendingRX, pendingRY, pendingRZ float32
		var pendingRPhase uint32
		if s.server != nil {
			// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
			// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of the
			// lock — the actions take motionMu (smartDamagedPreLock).
			s.server.smartDamagedPreLock(ctx, s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID), caster, caster.GUID, target.GUID, damage)
			s.server.motionMu.Lock()
			if m := s.server.findCreatureMotionLocked(target.Map, target.InstanceID, target.GUID); m != nil {
				tm = m
				if tm.BossAI == nil {
					tm.BossAI = getBossAIForCreature(tm, tm.ScriptName)
				}
				fireDealDamageAIHooks(ctx, s.server, tm, caster, caster.GUID, tm.GUID, &damage)
				if absorbed > 0 {
					if next, changed := s.server.addCreatureRageLocked(tm, tm.Level, absorbed); changed {
						pendingRage = map[int]uint32{unitFieldPower1 + powerRage: next}
						pendingRX, pendingRY, pendingRZ, pendingRPhase = tm.X, tm.Y, tm.Z, tm.PhaseMask
					}
				}
			}
			s.server.motionMu.Unlock()
			if pendingRage != nil {
				s.server.broadcastCreatureValuesUpdateAtInInstance(target.Map, target.InstanceID, target.GUID, pendingRage, pendingRX, pendingRY, pendingRZ, pendingRPhase)
			}
			// Unit::DealDamage (Unit.cpp:739-747): the TAKE_DAMAGE strip runs
			// before the !damage early-return for any non-NODAMAGE hit — a
			// fully resisted or absorbed pet-spell hit strips the creature
			// victim's TAKE_DAMAGE auras too, attr4-gated and excepting the
			// hitting spell's own aura. Runs after the unlock: the aura
			// remove path re-resolves the motion (findCreatureMotion) and
			// must not run under motionMu (damage_shield.go convention). The
			// DIRECT_DAMAGE strip (Unit.cpp:897-898) lives past the !damage
			// return and does not run on the zero arm. The HITBYSPELL strip
			// does, excepting the hitting spell: Spell::PreprocessSpellHit
			// (Spell.cpp:2743-2744) strips it at hit time on every non-miss
			// spell hit and the pet funnel never models the hit arm, so the
			// damage-time path is its only coverage for other spells' auras.
			if tm != nil {
				if tickDamageBreaksAuras(s.server, spellID) {
					s.server.removeCreatureAurasWithInterruptFlags(tm, auraInterruptFlagTakeDamage, spellID)
				}
				s.server.removeCreatureAurasWithInterruptFlags(tm, auraInterruptFlagHitBySpell, spellID)
			}
			// Reflect return trip, fully mitigated: C++ still runs the
			// DoDamageAndTriggers tail (Spell.cpp:2581-2652) — the damage
			// proc loop (m_damage > 0 pre-mitigation, so DAMAGE type with a
			// zero post-mitigation amount), the reflector stand-up, the
			// SpellHitTarget hook with the pet as _spellHitTarget, and the
			// per-hit trigger consumer. The proc mask is REFLECT alone
			// (createProcHitMask's miss arm, Unit.cpp:10179-10247): a
			// reflected trip never re-enters the normal/critical arm,
			// however it mitigated. The leech leg needs no arm: a
			// zero-damage trip has a zero leech basis.
			if reflectorGUID != 0 && tm != nil && tm.Health != 0 {
				if hitSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
					if hitSpell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
						typeMask := spellDamageProcTypeMask(hitSpell) | spellDamageTakenProcTypeMask(hitSpell) | procFlagTakenDamage
						if typeMask != 0 {
							spellCopy := hitSpell
							s.server.fireCreatureAuraProcLoop(ctx, caster, caster.GUID, procEventInfo{
								typeMask:       typeMask,
								schoolMask:     uint32(schoolMask),
								spellTypeMask:  procSpellTypeDamage,
								spellPhaseMask: procSpellPhaseHit,
								hitMask:        procHitReflect,
								triggered:      triggered,
								eventSpell:     &spellCopy,
								actorGUID:      caster.GUID,
								damage:         0,
							})
						}
					}
					s.server.standPetReflectReflectorUp(caster, reflectorGUID, hitSpell)
					// Return-trip target-side leg (Spell.cpp:2629): the
					// reflected spell's _spellHitTarget is the caster
					// itself, so its own SPELLHIT event fires ahead of
					// the caster-side leg.
					s.server.smartSpellHit(ctx, caster, caster.GUID, spellID)
					s.server.fireCreatureSpellHitTarget(ctx, caster, caster.GUID, spellID)
					s.server.fireCreatureHitTriggers(ctx, caster, hitSpell, spellID, []uint64{caster.GUID})
				}
			}
		}
		return
	}
	if isPlayerVictim {
		victim := s.server.findSessionByGUID(target.GUID)
		if victim == nil || victim.player == nil {
			return
		}
		// Unit::DealDamage (Unit.cpp:700-704): the DamageTaken/DamageDealt AI
		// hooks fire at the top of DealDamage on every non-miss hit, ahead of
		// the CHEAT_GOD return (Unit.cpp:735-737). Same documented-no-fire
		// legs as the zero arm (player victim, pet motion with no BossAI).
		if s.server != nil && caster != nil {
			// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
			// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of the
			// lock — the actions take motionMu (smartDamagedPreLock).
			// The victim is a player and the pet attacker carries no
			// SmartAI, so both legs are no-fires; the call holds the
			// fire point.
			s.server.smartDamagedPreLock(ctx, nil, caster, caster.GUID, target.GUID, damage)
			s.server.motionMu.Lock()
			fireDealDamageAIHooks(ctx, s.server, nil, caster, caster.GUID, target.GUID, &damage)
			s.server.motionMu.Unlock()
		}
		// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD negates the damage
		// after the spell damage log (sent pre-DealDamage in C++); the taken
		// proc event below still carries the pre-negation amount — C++'s god
		// skip lives inside DealDamage, after the DamageInfo is built
		// (Spell.cpp:2539-2549).
		procEventDamage := damage
		damage = victim.negateGodModeDamage(damage)
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060): split-damage auras
		// (81/153) redirect part of the damage to the aura's caster, ahead
		// of the 300 share leg.
		if damage > 0 {
			damage = s.server.splitDamageToCaster(ctx, target.GUID, true, creatureAuraKey{}, caster.GUID, damage, uint32(schoolMask))
		}
		// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
		if damage > 0 {
			s.splitShareDamagePct(ctx, target.GUID, true, creatureAuraKey{}, caster.GUID, damage, uint32(schoolMask))
		}
		// Unit::DealDamage (Unit.cpp:869-870): HIGHEST_HIT_RECEIVED fires
		// for any damage to a player victim, pet-caster spells included.
		victim.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
		// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
		// creatures are signaled OwnerAttackedBy on any non-DoT damage.
		s.server.triggerPetDefensive(ctx, victim.player.Map, victim.player.InstanceID, target.GUID, caster.GUID, scripting.CreatureEventOnOwnerAttackedAt)
		// Duel defeat (Unit.cpp:825-853, 957-973): a pet is controlled by its
		// owner (s is the owner session here; GetControllingPlayer,
		// Unit.cpp:5996) — the blow lands as a duel defeat when the owner is
		// the victim's duel opponent; a lethal blow from anyone else's pet
		// kills and interrupts instead.
		if duelDefeatOnDamage(victim, s.playerGUID, damage, victim.player.Health) {
			// Duel defeat consumed the hit — loser at 1 HP, duel complete.
		} else if damage >= victim.player.Health {
			victim.player.Health = 0
			victim.sendPlayerUpdate()
			// Unit::Kill (Unit.cpp:11455-11458): attacker is a creature (the
			// pet) → KILLED_BY_CREATURE with the pet's entry.
			victim.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((caster.GUID>>24)&0xFFFFFF), 1)
			// The pet spell's killer resolves to the pet's owner player.
			victim.killPlayer(ctx, s, true, true)
			// Unit::Kill (Unit.cpp:11283-11290): the PROC_FLAG_KILL leg fires
			// for the killing-blow unit regardless of source — the owner-
			// player leg runs inside killPlayer (death.go); the pet creature
			// itself is a second killer and its own aura procs fire here,
			// before the KilledUnit AI dispatches below (C++ order: the proc
			// calls at 11285-11290 precede the AI hooks at 11359-11361).
			s.server.fireCreatureMeleeAuraProcs(ctx, caster, target.GUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      caster.GUID,
			})
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): the attacker is the
			// pet — C++ Unit::Kill fires the pet arm (the owner's pet is the
			// attacker itself) AND the player-victim branch arm, i.e. two
			// dispatches with the pet (Unit.cpp pet arm + 11359-11361).
			s.server.fireCreatureTargetDied(ctx, caster, victim.luaPlayer())
			s.server.fireCreatureTargetDied(ctx, caster, victim.luaPlayer())
			// SmartAI::KilledUnit, same double dispatch (Unit.cpp pet arm
			// + 11359-11361): the pet takes both arms on itself.
			s.server.smartKilledUnit(ctx, caster, victim.playerGUID)
			s.server.smartKilledUnit(ctx, caster, victim.playerGUID)
		} else {
			victim.player.Health -= damage
			// Unit::DealDamage (Unit.cpp:896-897): pet spells land as
			// SPELL_DIRECT_DAMAGE (DealSpellDamage, Unit.cpp:1157), so a
			// non-lethal hit strips DIRECT_DAMAGE-interrupt auras alongside
			// the TAKE_DAMAGE strip — the absorbed arm above (742-747) only
			// ran the TAKE_DAMAGE half.
			victim.procSpellDirectDamageAuras(spellID, damage)
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage received.
			victim.grantRageFromDamageTaken(ctx, damage)
			// Unit::DealDamage (Unit.cpp:906-913): random durability loss on
			// HIT TAKEN — the victim is a player.
			victim.rollDurabilityLossOnHit(ctx, damage)
			// Unit::DealDamage (Unit.cpp:934-952): pushback — the pet spell's
			// attributes gate the delay like any direct-damage spell.
			if damage > 0 && s.spellDamagePushesBack(spellID, victim.playerGUID) {
				victim.delayCurrentCast()
				victim.delayCurrentChannel()
			}
			victim.sendPlayerUpdate()
		}
		// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586):
		// Unit::ProcSkillsAndAuras (Unit.cpp:5355-5366) fires the victim-
		// side half with the taken pre-fill plus PROC_FLAG_TAKEN_DAMAGE
		// ORed by the damage arm (Spell.cpp:2545) — the player victim's
		// own auras evaluate the hit as a taken-proc event
		// (PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT; Unit.cpp:
		// 10385-10418). The canEffectTrigger gate (Spell.cpp:2440-2442):
		// SPELL_ATTR3_CANT_TRIGGER_PROC never reaches the loop (checked
		// inside procSpellHitTakenAuraTriggers), the m_procDeep recursion
		// guard is the victim session's procDeep (Unit::CanProc,
		// Unit.h:1609), and the CanExecuteTriggersOnHit(EffectMask) arm
		// folds into the non-zero-effect model — the pet path applies
		// every non-zero effect to every hit target. Runs after the
		// damage legs on both the lethal and non-lethal arms — C++ fires
		// the call after DealSpellDamage regardless of the victim's death.
		// Hit detail: misses (hitInfo 0x01) return before this branch, so
		// the mask follows the createProcHitMask nullification arms;
		// pet spell crits roll at the
		// taken-leg site above (Unit::SpellCritChanceDone, Unit.cpp:7167).
		if victim.procDeep == 0 {
			victim.procSpellHitTakenAuraTriggers(ctx, caster.GUID, spellID, true, false, resisted > 0 && procEventDamage == 0, absorbed > 0 && procEventDamage == 0, isCrit, absorbed, procEventDamage, triggered, false, 0, blocked > 0, fullBlock)
		}
		// The pet caster's done-side leg (DoDamageAndTriggers, Spell.cpp:2581)
		// runs after the taken side on both the lethal and non-lethal arms.
		s.firePetSpellDoneSideProcs(ctx, caster, target.GUID, spellID, schoolMask, triggered, isCrit, false, taking)
		// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2609-2617): a
		// non-friendly non-positive (or dispel-effect) spell hit stands
		// the target up. The EVADE-miss arm is vacuous — misses zero the
		// damage above and return early, so every hit reaching this site
		// is a non-evade hit — and the friendly gate rides the path (pet
		// spells target hostiles), matching the inline twin
		// (creature_area_targets.go:441-447).
		//
		// Spell::TargetInfo::DoDamageAndTriggers AI legs (Spell.cpp:2639-
		// 2650): the caster-side SpellHitTarget Eluna hook fires for pet
		// casters too — the pet is a creature motion with AI hooks, a
		// third hit site alongside castCreatureSpellInternal and the
		// inline path.
		//
		// Spell::DoTriggersOnSpellHit (Spell.cpp:2652/2913-2957): the
		// per-hit trigger consumer — the ADD_TARGET_TRIGGER snapshot
		// plus the spell_linked type-1 rows — runs per hit target after
		// the damage and proc legs, ahead of the _cast tail, so it fires
		// here on the pet path too.
		if hitSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
			if !spellIsPositive(hitSpell) || spellHasEffect(hitSpell, spellEffectDispel) {
				victim.standPlayerUp()
			}
			s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
			s.server.fireCreatureHitTriggers(ctx, caster, hitSpell, spellID, []uint64{target.GUID})
		}
		// Spell::EffectHealthLeech (SpellEffects.cpp:1513-1553) for a pet
		// caster: the caster-heal arm for this hit's leech basis, at the
		// cast-completion position like the inline twin
		// (creature_area_targets.go:484-519).
		s.server.applyPetHealthLeechHeal(caster, spellID, schoolMask, leechDealt)
		return
	}
	// Unit::CalcAbsorbResist (Unit.cpp:1977-2060): split-damage auras (81/153)
	// redirect part of the damage to the aura's caster, ahead of the 300
	// share leg.
	if damage > 0 {
		damage = s.server.splitDamageToCaster(ctx, target.GUID, false, creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, caster.GUID, damage, uint32(schoolMask))
	}
	// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
	if damage > 0 {
		s.splitShareDamagePct(ctx, target.GUID, false, creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, caster.GUID, damage, uint32(schoolMask))
	}
	// ThreatManager::AddThreat step-1 gate (ThreatManager.cpp:311-317):
	// probed pre-lock for the motion==nil tail path (conservative:
	// NO_INITIAL_AGGRO gates here) and refined in the threat block
	// below with the true pre-damage engagement state.
	threatGated := s.spellDamageStep1Gate(spellID, false)
	formationFreshEngage := false
	// Reflect return trip: EffectHealthLeech runs in the effect dispatch
	// (DoProcessTargetContainer, Spell.cpp:3555-3566) ahead of
	// DoDamageAndTriggers, so the pet heals for the damage it is about
	// to take — before the health mutation below, not as a tail. That
	// order is observable here because caster == victim: a leech heal
	// can keep a would-be-lethal trip non-lethal, and the MaxHealth cap
	// applies to the pre-damage health. The basis is the direct-hit
	// leechDealt (post-absorb damage actually lost, overkill excluded);
	// the tail leech call below is skipped when this pre-heal ran.
	leechPreHealed := false
	if reflectorGUID != 0 && leechDealt > 0 {
		s.server.applyPetHealthLeechHeal(caster, spellID, schoolMask, leechDealt)
		leechPreHealed = true
	}
	// The threat block below runs under motionMu, so the spell-mod owner
	// and its SPELLMOD_THREAT fold resolve here: spellModOwnerSession
	// takes motionMu via findCreatureMotion — a self-deadlock under the
	// span for pet casters — and the fold takes the owner's castMu.
	threatModOwner := s.server.spellModOwnerSessionForMotion(caster)
	threatModFlat, threatModMul, threatModOK := threatModOwner.precomputeSpellModThreatFold(ctx, spellID, float32(damage))
	// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
	// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of the lock —
	// the actions take motionMu (smartDamagedPreLock).
	s.server.smartDamagedPreLock(ctx, s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID), caster, caster.GUID, target.GUID, damage)
	s.server.motionMu.Lock()
	targetMotion := s.server.findCreatureMotionLocked(target.Map, target.InstanceID, target.GUID)
	newlyTapped := false
	rageChanged := false
	var rageNext uint32
	var switchStart pendingAttackStart
	var switchHighest pendingHighestThreatUpdate
	var clearThreat pendingThreatClear
	if targetMotion != nil {
		if targetMotion.BossAI == nil {
			targetMotion.BossAI = getBossAIForCreature(targetMotion, targetMotion.ScriptName)
		}
		// Unit::DealDamage (Unit.cpp:701-704): pet spell damage fires the
		// victim's DamageTaken like any attacker; the pet motion carries
		// no BossAI, so the DamageDealt leg is a documented no-fire (C++
		// PetAI::DamageDealt is a base no-op).
		fireDealDamageAIHooks(ctx, s.server, targetMotion, caster, caster.GUID, targetMotion.GUID, &damage)
		// Unit::DealDamage tap block (Unit.cpp:872-876): pet spell
		// damage taps for the owner (GetCharmerOrOwnerPlayerOrPlayerItself).
		tapPlayer := s.playerGUID
		if caster != nil && caster.OwnerGUID != 0 {
			tapPlayer = caster.OwnerGUID
		}
		newlyTapped = s.server.recordCreatureTap(targetMotion, tapPlayer, s.groupID, damage, targetMotion.Health, true)
		if damage >= targetMotion.Health {
			targetMotion.Health = 0
			targetMotion.DynamicFlags |= unitDynFlagLootable
			targetMotion.InCombat = false
			targetMotion.TargetGUID = 0
			targetMotion.Moving = false
			if targetMotion.ThreatMgr != nil {
				targetMotion.ThreatMgr.ClearThreat()
			}
			// ThreatManager::ClearAllThreat always sends SendClearAllThreatToClients
			// (ThreatManager.cpp:483-490) — every other death path pairs the
			// ClearThreat with the SMSG_THREAT_CLEAR broadcast; the pet-spell
			// kill path omitted it, leaving client threat UIs stale.
			clearThreat = pendingThreatClear{creature: targetMotion.GUID, mapID: targetMotion.Map, instanceID: targetMotion.InstanceID, x: targetMotion.X, y: targetMotion.Y, z: targetMotion.Z, phase: targetMotion.PhaseMask}
		} else {
			targetMotion.Health -= damage
			// Unit::DealDamage's threat add runs on the victim's pre-damage
			// engagement state for the step-1 gate (ThreatManager.cpp:315-317):
			// capture it before the funnel's own engagement set.
			wasInCombat := targetMotion.InCombat
			if targetMotion.ThreatMgr == nil {
				targetMotion.ThreatMgr = NewThreatManager(targetMotion)
			}
			dist := distance3D(caster.X, caster.Y, caster.Z, targetMotion.X, targetMotion.Y, targetMotion.Z)
			inMelee := inMeleeThreatRange(targetMotion.CombatReach, caster.CombatReach, dist)
			// Unit::DealDamage (Unit.cpp:906) calls AddThreat with the
			// default args (ignoreModifiers=false, ignoreRedirects=false):
			// the amount folds the spell_threat-row pctMod, the attacker's
			// SPELLMOD_THREAT mods and school multipliers
			// (ThreatManager::CalculateModifiedThreat, ThreatManager.cpp:606),
			// and the caster's redirect registry applies on top
			// (splitThreatRedirects).
			// WorldObject::GetSpellModOwner (Object.cpp:2246-2261): only
			// pet/totem casters resolve to an owner player, so a possessed
			// wild creature's threat takes no charmer SPELLMOD_THREAT.
			// True pets resolve to their owner session, unchanged.
			threat, step1Gate := s.damageThreatAmountWithPrecomputedMod(ctx, spellID, uint32(schoolMask), float32(damage), wasInCombat, caster, threatModFlat, threatModMul, threatModOK)
			// ThreatManager::AddThreat step 1 (ThreatManager.cpp:311-317)
			// returns before SetInCombatWith: a gated spell neither adds
			// threat nor engages the victim. Every other arm — including
			// zero-damage hits — engages: "threat implies combat"
			// (ThreatManager.cpp:366-368).
			threatGated = step1Gate
			if !step1Gate {
				targetMotion.InCombat = true
			}
			// The threat arm is skipped for units that cannot have a threat
			// list (ThreatManager::AddThreat's !CanHaveThreatList() early leg,
			// ThreatManager.cpp:328-339): no redirect consumption, no victim
			// switch — combat state alone is kept. A zero amount still runs
			// AddThreat (the ref is created with 0 threat and the victim leg
			// runs — Unit::EngageWithTarget seeds 0.0f the same way); only the
			// redirect split is skipped (amount > 0.0f gate, ThreatManager.cpp:348).
			passive := isCreaturePassive(targetMotion)
			if !step1Gate && targetMotion.ThreatMgr.OwnerCanHaveThreatList() {
				var switched bool
				var newVictim uint64
				if threat > 0 {
					var rSwitched bool
					var rVictim uint64
					threat, rSwitched, rVictim = s.splitThreatRedirects(targetMotion, threat)
					switched, newVictim = s.server.creatureAddThreat(targetMotion, caster.GUID, threat, inMelee, nil, caster)
					if rSwitched {
						switched, newVictim = true, rVictim
					}
				} else {
					switched, newVictim = s.server.creatureAddThreat(targetMotion, caster.GUID, 0, inMelee, nil, caster)
				}
				if switched && newVictim != targetMotion.TargetGUID {
					targetMotion.TargetGUID = newVictim
					entries := targetMotion.ThreatMgr.SortedEntriesAvailable()
					switchHighest = pendingHighestThreatUpdate{creature: targetMotion.GUID, highest: newVictim, mapID: targetMotion.Map, instanceID: targetMotion.InstanceID, x: targetMotion.X, y: targetMotion.Y, z: targetMotion.Z, list: entries, phase: targetMotion.PhaseMask}
					if !passive {
						switchStart = pendingAttackStart{creature: targetMotion.GUID, victim: newVictim, mapID: targetMotion.Map, instanceID: targetMotion.InstanceID, x: targetMotion.X, y: targetMotion.Y, z: targetMotion.Z, phase: targetMotion.PhaseMask}
					}
				} else {
					targetMotion.TargetGUID = targetMotion.ThreatMgr.GetCurrentVictim()
				}
			}
			// Creature::AtEngage (Creature.cpp:3435-3436, 3446-3447): a fresh
			// pet-spell-damage engage dismounts and re-homes (Unit::
			// DealDamage :906 AddThreat -> JustStartedThreateningMe ->
			// EngagementStart). The tail triggerCreatureAggro below cannot
			// fire them, since InCombat is already true by then.
			if !wasInCombat && !step1Gate {
				creatureAtEngage(targetMotion)
				formationFreshEngage = true
			}
			consumeKillCommandStack(caster)
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage received;
			// rage_damage folds the absorbed amount (Unit.cpp:919).
			if next, changed := s.server.addCreatureRageLocked(targetMotion, targetMotion.Level, damage+absorbed); changed {
				rageNext, rageChanged = next, true
			}
		}
	}
	s.server.motionMu.Unlock()
	s.server.broadcastPendingThreatClears(clearThreat)
	s.server.broadcastPendingHighestThreatUpdates(switchHighest)
	s.server.broadcastPendingAttackStarts(switchStart)
	if targetMotion == nil {
		return
	}
	if targetMotion.Health == 0 {
		// Unit::DealDamage (Unit.cpp:738-748 + :882-889): the TAKE_DAMAGE
		// strip fires before the lethal check, so the lethal arm strips it
		// too — attr4-gated, excepting the hitting spell's aura, plus the
		// HITBYSPELL strip (Spell.cpp:2743-2744, every non-miss spell hit).
		// The DIRECT_DAMAGE strip (Unit.cpp:897) sits inside the non-lethal
		// else and never fires on a lethal hit — Kill's death cleanup owns
		// those auras — so the lethal arm must not run it.
		s.server.procCreatureLethalDamageAuras(creatureAuraKeyForMotion(targetMotion), spellID, damage, targetMotion.MaxHealth)
		s.server.stopCreatureMotionInInstance(targetMotion.Map, targetMotion.InstanceID, targetMotion.GUID, targetMotion.X, targetMotion.Y, targetMotion.Z)
		// The corpse keeps TAPPED when the tap survived to death
		// (Unit.cpp:11172-11175), so broadcast the real flags.
		s.server.broadcastCreatureValuesUpdateInInstance(targetMotion.Map, targetMotion.InstanceID, targetMotion.GUID, map[int]uint32{unitFieldHealth: 0, unitFieldDynamicFlags: targetMotion.DynamicFlags})
		s.onCreatureKilled(ctx, target, caster)
	} else {
		healthUpdate := map[int]uint32{unitFieldHealth: targetMotion.Health}
		if newlyTapped {
			healthUpdate[unitFieldDynamicFlags] = targetMotion.DynamicFlags
		}
		if rageChanged {
			healthUpdate[unitFieldPower1+powerRage] = rageNext
		}
		s.server.broadcastCreatureValuesUpdateInInstance(targetMotion.Map, targetMotion.InstanceID, targetMotion.GUID, healthUpdate)
		// Unit::DealDamage (Unit.cpp:743-748 + 897-898): the TAKE_DAMAGE
		// strip (attr4-gated, excepting the hitting spell's aura) and the
		// DIRECT_DAMAGE strip, plus the breakable-CC drain — the same twin
		// the player-cast path runs at spells.go:15784. The zero-damage arm
		// above runs only the TAKE_DAMAGE half.
		s.server.procCreatureDirectDamageAuras(creatureAuraKeyForMotion(targetMotion), spellID, damage, targetMotion.MaxHealth)
		// The step-1 gate skips victim engagement
		// (ThreatManager.cpp:311-317) — without this guard the tail
		// aggro call would re-engage a victim C++ leaves unengaged.
		if formationFreshEngage {
			// AtEngage's formation leg (Creature.cpp:3451-3452);
			// the engage target is the pet caster, not its owner.
			s.server.memberEngagingTarget(ctx, targetMotion, caster.GUID)
		}
		if !threatGated {
			s.server.triggerCreatureAggro(ctx, targetMotion.GUID, caster.OwnerGUID, true)
			s.server.engageAttackedTargetOwner(ctx, targetMotion.GUID, caster.GUID)
			// AtTargetAttacked PvP arm (Unit.cpp:8983-8990) for the
			// pet spell hit.
			s.server.flagTargetAttackedContestedPvP(caster.GUID, targetMotion.GUID, targetMotion.Map, targetMotion.InstanceID)
		}
	}
	// The pet caster's done-side leg (DoDamageAndTriggers, Spell.cpp:2581)
	// runs after the taken side on both the lethal and non-lethal arms —
	// C++ fires ProcSkillsAndAuras after DealSpellDamage even when the blow
	// kills. The self-hit is excluded (the return-trip bridge below already
	// fires the combined done+taken event on the pet's auras).
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586):
	// Unit::ProcSkillsAndAuras (Unit.cpp:5355-5366) fires the victim-side
	// half with the taken pre-fill plus PROC_FLAG_TAKEN_DAMAGE ORed by
	// the damage arm (Spell.cpp:2545) — the creature victim's own auras
	// evaluate the hit as a taken-proc event (PROC_SPELL_TYPE_DAMAGE,
	// PROC_SPELL_PHASE_HIT; Unit.cpp:10385-10418). Mirrors the
	// player-victim branch's taken leg above: runs after the damage legs
	// on both the lethal and non-lethal arms, the hit mask follows the crit roll and the createProcHitMask nullification arms
	// (misses return early above), the attr3 arm checked inline (the
	// creature loop has no attr3 gate), and the trigger spell targeting
	// the pet attacker. The self-hit is excluded — the return-trip
	// bridge below already fires the combined done+taken event there.
	// createProcHitMask (Unit.cpp:10227-10246): a fully absorbed,
	// fully resisted, or fully blocked hit carries no normal/critical
	// bit, and a partial block adds the block bit — the same helper
	// the periodic ticks and the player path already use. Immune
	// hits return before this site, so no immune arm is needed.
	procHitMask := spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, isCrit, absorbed, false)
	if fullBlock {
		procHitMask = (procHitMask & procHitFullResist) | procHitBlock | procHitFullBlock
		if absorbed > 0 {
			procHitMask |= procHitAbsorb
		}
	} else if blocked > 0 {
		procHitMask |= procHitBlock
	}
	if target.GUID != caster.GUID {
		if spell, found, err := s.server.Data.Spell(spellID); err == nil && found && spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
			typeMask := spellDamageTakenProcTypeMask(spell) | procFlagTakenDamage
			if typeMask != 0 {
				spellCopy := spell
				s.server.fireCreatureAuraProcLoop(ctx, targetMotion, caster.GUID, procEventInfo{
					typeMask:       typeMask,
					schoolMask:     uint32(schoolMask),
					spellTypeMask:  procSpellTypeDamage,
					spellPhaseMask: procSpellPhaseHit,
					hitMask:        procHitMask,
					triggered:      triggered,
					eventSpell:     &spellCopy,
					actorGUID:      caster.GUID,
					damage:         damage,
				})
			}
		}
	}
	s.firePetSpellDoneSideProcs(ctx, caster, target.GUID, spellID, schoolMask, triggered, isCrit, false, taking)
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586) on the
	// reflect return trip: the pet is both caster and _spellHitTarget
	// (Spell.cpp:2350), so its own auras evaluate the hit with the
	// done-side prefill, the taken-side prefill plus PROC_FLAG_TAKEN_DAMAGE
	// (Spell.cpp:2545) — the same parked self-proc leg as the inline
	// path. Only the self-hit (target == caster) runs it here: the pet
	// path has no done-side model for ordinary hits (standing gap), and
	// the return trip is the one hit whose victim is the pet itself.
	// Non-lethal only — C++ strips the caster's auras in Unit::Kill before
	// DoDamageAndTriggers runs, so a lethal return trip evaluates an empty
	// set (net no-op).
	if targetMotion.Health != 0 && target.GUID == caster.GUID {
		// createProcHitMask (Unit.cpp:10179-10247) on the return trip:
		// MissCondition stays SPELL_MISS_REFLECT into DoDamageAndTriggers
		// (Spell.cpp:2544), so the switch returns PROC_HIT_REFLECT
		// alone — no normal/critical bit even when the trip crit.
		// Immune trips return before this site, so no immune arm.
		returnTripHitMask := procHitReflect
		if spell, found, err := s.server.Data.Spell(spellID); err == nil && found && spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
			typeMask := spellDamageProcTypeMask(spell) | spellDamageTakenProcTypeMask(spell) | procFlagTakenDamage
			if typeMask != 0 {
				spellCopy := spell
				s.server.fireCreatureAuraProcLoop(ctx, caster, caster.GUID, procEventInfo{
					typeMask:       typeMask,
					schoolMask:     uint32(schoolMask),
					spellTypeMask:  procSpellTypeDamage,
					spellPhaseMask: procSpellPhaseHit,
					hitMask:        returnTripHitMask,
					triggered:      triggered,
					eventSpell:     &spellCopy,
					actorGUID:      caster.GUID,
					damage:         damage,
				})
			}
		}
	}
	// Spell::TargetInfo::DoDamageAndTriggers AI legs (Spell.cpp:2629-
	// 2650) + Spell::DoTriggersOnSpellHit (Spell.cpp:2652/2913-2957) on
	// the creature-victim arm: the Eluna SpellHit hook (2629-2638, on the
	// victim creature's AI — the _spellHitTarget->ToCreature() gate, which
	// the creature-victim arm satisfies by construction) ahead of the
	// SpellHitTarget hook (2639-2650), then the per-hit trigger consumer,
	// mirroring the player-victim arm above. Misses return early above
	// (hitInfo 0x01), so every hit reaching this site is a non-miss, the
	// C++ _spellHitTarget-null arm. The stand-up leg (Spell.cpp:2609-2617)
	// runs inline below for the creature victim via standCreatureMotionUp;
	// the player-victim arm stands players above (the inline twin stands
	// players only, creature_area_targets.go:441-447).
	if hitSpell, found, perr := s.server.Data.Spell(spellID); perr == nil && found {
		// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2609-2617): a
		// non-friendly non-positive (or dispel-effect) spell hit stands
		// the target up — ahead of the AI legs below, matching C++ order
		// (2609 precedes 2629). On a reflect return trip the stood unit
		// is the reflector (TargetInfo::unit, resolved from TargetGUID),
		// not the pet _spellHitTarget — the helper carries the C++ gates
		// for that case. Misses return early above (damage == 0).
		if reflectorGUID != 0 {
			s.server.standPetReflectReflectorUp(caster, reflectorGUID, hitSpell)
		} else if !spellIsPositive(hitSpell) || spellHasEffect(hitSpell, spellEffectDispel) {
			if target.GUID != 0 && !s.server.creatureFriendlyToTarget(caster, target.GUID) {
				s.server.standCreatureMotionUp(targetMotion)
			}
		}
		s.server.fireCreatureLuaEvent(ctx, targetMotion, scripting.CreatureEventOnHitBySpell, s.server.luaMotionCreature(caster), spellID)
		s.server.smartSpellHit(ctx, targetMotion, caster.GUID, spellID)
		s.server.fireCreatureSpellHitTarget(ctx, caster, target.GUID, spellID)
		s.server.fireCreatureHitTriggers(ctx, caster, hitSpell, spellID, []uint64{target.GUID})
	}
	// Spell::EffectHealthLeech (SpellEffects.cpp:1513-1553) for a pet
	// caster on the creature-victim arm: the caster-heal arm for this
	// hit's leech basis, at the cast-completion position like the
	// player-victim arm above and the inline twin. Skipped on a return
	// trip: the pre-heal above already healed for this hit.
	if !leechPreHealed {
		s.server.applyPetHealthLeechHeal(caster, spellID, schoolMask, leechDealt)
	}
}
