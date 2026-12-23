package world

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	creatureFlagExtraNoParryHasten = 0x00000008
	// CREATURE_FLAG_EXTRA_USE_OFFHAND_ATTACK (CreatureData.h:48):
	// creature swings OFF_ATTACK — Creature::UpdateEntry sets
	// CanDualWield from it (Creature.cpp:539/585).
	creatureFlagExtraUseOffhandAttack = 0x00000800
	// CREATURE_FLAG_EXTRA_NO_TAUNT (CreatureData.h:45): creature is immune
	// to taunt auras and the ATTACK_ME effect — Creature::ApplySpellImmune
	// rows at Creature.cpp:634-638.
	creatureFlagExtraNoTaunt = 0x00000100
	// CREATURE_FLAG_EXTRA_NO_MOVE_FLAGS_UPDATE (CreatureData.h:46):
	// creature won't update movement flags — Creature::
	// UpdateMovementFlags returns early for it, so scripts own the
	// swim/fly/gravity flags outright.
	creatureFlagExtraNoMoveFlagsUpdate = 0x00000200
	// CREATURE_FLAG_EXTRA_IGNORE_PATHFINDING (CreatureData.h:66):
	// Creature::Create (Creature.cpp:1180-1181) adds
	// UNIT_STATE_IGNORE_PATHFINDING at creation.
	creatureFlagExtraIgnorePathfinding = 0x20000000
	// CREATURE_FLAG_EXTRA_IMMUNITY_KNOCKBACK (CreatureData.h:67):
	// Creature.cpp:1184-1187 applies IMMUNITY_EFFECT KNOCK_BACK +
	// KNOCK_BACK_DEST.
	creatureFlagExtraImmunityKnockback = 0x40000000
	attackDisplayDelay                 = 200 * time.Millisecond
	// MAX_SHEATH_STATE (UnitDefines.h:98): sheath states run 0 (unarmed) to
	// 2 (ranged); HandleSetSheathedOpcode (CombatHandler.cpp) rejects anything
	// at or past this value.
	maxSheathState = 3
	// Sheath states (UnitDefines.h:93-97) for Player::SetSheath's virtual
	// item slot switch (Player.cpp:9655-9682).
	sheathStateUnarmed = 0
	sheathStateMelee   = 1
	sheathStateRanged  = 2
)

// canDualWield is Unit::CanDualWield (Unit.h:794) for a creature motion:
// the live SetCanDualWield slot (Creature.cpp:1785-1789) when a script arm
// set it, else the template flags_extra USE_OFFHAND_ATTACK bit InitEntry /
// UpdateEntry seat it from (Creature.cpp:539/585). haveOffhandWeapon for a
// non-player is exactly this (Unit.cpp:489-495).
func (m *creatureMotion) canDualWield() bool {
	if m == nil {
		return false
	}
	if m.DualWieldOverrideSet {
		return m.DualWieldOverride
	}
	return m.FlagsExtra&creatureFlagExtraUseOffhandAttack != 0
}

// haveOffhandWeapon checks if the player has an offhand weapon equipped.
func (s *session) haveOffhandWeapon() bool {
	if s == nil || s.player == nil {
		return false
	}
	// Unit::haveOffhandWeapon (Unit.cpp:489-495) via GetWeaponForAttack
	// (Player.cpp:10083-10109): slot 16 must hold a weapon-class item
	// that is not broken — the 1.0/2.0 Min/MaxOffhandDamage and 2000ms
	// OffhandAttackTime defaults are seeded for every player and never
	// read as an off-hand weapon. IsInFeralForm() returns nil there, so
	// a shapeshifted druid has no off-hand weapon either.
	return s.player.HasOffhandWeapon && !s.player.isInFeralForm()
}

// calcParryHastedRemaining computes new remaining attack swing time when a defender parries,
// matching TrinityCore Unit.cpp:1480-1510.
// If remaining time is <= 20% of weapon speed, it is unchanged.
// If remaining time is between 20% and 60%, it is set to 20%.
// If remaining time is > 60%, it is reduced by 40% (2 * 20%).
func calcParryHastedRemaining(remaining, attackTime time.Duration) time.Duration {
	if attackTime <= 0 || remaining <= 0 {
		return remaining
	}
	percent20 := attackTime / 5
	percent60 := 3 * percent20
	if remaining > percent20 && remaining <= percent60 {
		return percent20
	}
	if remaining > percent60 {
		hasted := remaining - 2*percent20
		if hasted < percent20 {
			return percent20
		}
		return hasted
	}
	return remaining
}

type combatTarget struct {
	GUID        uint64
	Map         uint32
	InstanceID  uint32
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	Health      uint32
	MaxHealth   uint32
	Armor       uint32
	Resistances [7]uint32
	MinDamage   float32
	MaxDamage   float32
	Level       uint8
	UnitFlags   uint32
	FlagsExtra  uint32
	Faction     uint32
	CombatReach float32
}

// calcMeleeRange computes maximum melee attack distance between attacker and target,
// matching TrinityCore Unit::GetMeleeRange (Unit.cpp:614-618):
// max(attacker.CombatReach + target.CombatReach + 4.0/3.0, NOMINAL_MELEE_RANGE)
// (NOMINAL_MELEE_RANGE = 5.0f; the 1.5 defaults mirror the engine's default
// combat reach). Boundary matches: C++ IsWithinMeleeRangeAt tests
// distsq <= maxdist*maxdist (Unit.cpp:611), Go tests dist <= calcMeleeRange.
// Audit notes (Unit::IsWithinCombatRange 583-597 / IsWithinMeleeRangeAt 599-612
// / GetMeleeRange 614-618 / resetAttackTimer 571-575 / Player::Update melee
// block Player.cpp:1116-1180):
//   - Unit::IsWithinCombatRange (dist2compare + both combat reaches, 3D,
//     strict <) is the AI spell-range predicate (UnitAI::DoSpellAttackIfReady,
//     UnitAI.cpp:88-100). The DoCast victim arm instead runs Spell::CheckRange
//     (exact 3D center distance vs GetMinMaxRange), bridged by
//     aiDoCastVictimInRange (creaturemotion.go) — the old gate's
//     calcMeleeRange +4/3 and 5.0 floor overshoot is closed.
//   - IsWithinMeleeRangeAt's Position overload (predicted-position test) has
//     no Go analog; Go always measures from live positions.
//   - C++ applies no range slop on the swing gate; Go adds +2.0 (updatePlayerCombat,
//     handleAttackSwing) as lag compensation — a deliberate delta.
//   - resetAttackTimer multiplies by m_modAttackSpeedPct (SPELL_AURA_MOD_MELEE_HASTE
//     / MOD_RANGED_HASTE via Unit::applyAttackTimePercentMod, Unit.cpp:10851-10864);
//     Go folds the aura legs into the swing interval via attackTimeAuraFactor
//     (melee_stats.go / aura_haste.go, sign-branched per ApplyAttackTimePercentMod;
//     the creature twin is creatureAttackTimeFactor, creature_auras.go:1709).
//     The rating-only claim that used to stand here was stale.
//   - The m_attackTimer init (Unit.cpp:316-318, all zero) means the first swing
//     fires on the next update tick; Go's handleAttackSwing likewise never
//     swings — it only sets the victim (Unit::Attack never swings, and this
//     tree has no ResetAttackTimer call in it), so the first swing also
//     lands on the next 100ms tick via updatePlayerCombat. A same-victim
//     T re-press is a no-op, exactly like C++ returning false.
//   - C++ delays the offhand timer only for non-players
//     (Unit.cpp:5743, GetTypeId() != TYPEID_PLAYER), so Go applies no
//     offhand delay on attack start either.
func calcMeleeRange(attackerReach, victimReach float32) float64 {
	if attackerReach <= 0 {
		attackerReach = 1.5
	}
	if victimReach <= 0 {
		victimReach = 1.5
	}
	rangeVal := float64(attackerReach + victimReach + 4.0/3.0)
	if rangeVal < 5.0 {
		return 5.0
	}
	return rangeVal
}

// inMeleeThreatRange is the positional melee test for the threat-switch gate,
// matching the per-candidate Unit::IsWithinMeleeRange check C++
// ThreatManager::ReselectVictim applies (Unit::IsWithinMeleeRangeAt 599-612 /
// GetMeleeRange 614-618): both combat reaches + 4/3, floored at
// NOMINAL_MELEE_RANGE.
func inMeleeThreatRange(attackerReach, victimReach float32, dist float64) bool {
	return dist <= calcMeleeRange(attackerReach, victimReach)
}

// combatTargetByGUID is the Server-level twin of (*session).getCombatTarget
// for callers with no player session (creature casters): the online-player
// leg, the tracked-motion leg on the given map/instance, then the
// world-store DB leg. The session method delegates here so the lookup stays
// single-sourced.
func (s *Server) combatTargetByGUID(ctx context.Context, mapID, instanceID uint32, guid uint64) (combatTarget, bool) {
	if s == nil {
		return combatTarget{}, false
	}
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	// Check if target is an online player (e.g. duel opponent or PvP target).
	// Map::GetPlayer (Map.cpp:4380-4383) is ObjectAccessor::GetPlayer:
	// in-world AND on this map/instance — a player who ported away
	// does not resolve as a combat target here.
	if playerSess := s.findSessionByGUID(guid); playerSess != nil && playerSess.player != nil && playerSess.player.Map == mapID && playerSess.player.InstanceID == instanceID {
		reach := playerSess.player.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		return combatTarget{
			GUID:        guid,
			Map:         playerSess.player.Map,
			InstanceID:  playerSess.player.InstanceID,
			X:           playerSess.player.X,
			Y:           playerSess.player.Y,
			Z:           playerSess.player.Z,
			Orientation: playerSess.player.Orientation,
			Health:      playerSess.player.Health,
			MaxHealth:   playerSess.player.MaxHealth,
			Armor:       playerSess.player.Armor,
			Resistances: playerSess.player.Resistances,
			MinDamage:   playerSess.player.MinDamage,
			MaxDamage:   playerSess.player.MaxDamage,
			Level:       playerSess.player.Level,
			UnitFlags:   playerSess.player.UnitFlags,
			FlagsExtra:  0,
			Faction:     0,
			CombatReach: reach,
		}, true
	}
	s.motionMu.Lock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		if motion != nil {
			reach := motion.CombatReach
			if reach <= 0 {
				reach = 1.5
			}
			target := combatTarget{
				GUID:        guid,
				Map:         motion.Map,
				InstanceID:  motion.InstanceID,
				X:           motion.X,
				Y:           motion.Y,
				Z:           motion.Z,
				Orientation: motion.Orientation,
				Health:      motion.Health,
				MaxHealth:   motion.MaxHealth,
				Armor:       motion.Armor,
				Resistances: motion.Resistances,
				MinDamage:   motion.MinDamage,
				MaxDamage:   motion.MaxDamage,
				Level:       uint8(motion.Level),
				UnitFlags:   motion.UnitFlags,
				FlagsExtra:  motion.FlagsExtra,
				Faction:     motion.Faction,
				CombatReach: reach,
			}
			s.motionMu.Unlock()
			return target, true
		}
	}
	s.motionMu.Unlock()

	target, err := s.loadCombatTargetForInstance(ctx, guid, mapID, instanceID)
	if err != nil {
		return combatTarget{}, false
	}
	return target, true
}

// getCombatTarget is the session-rooted entry point: the combat-target
// lookup on the session player's map/instance, delegating to the
// Server-level twin.
func (s *session) getCombatTarget(ctx context.Context, guid uint64) (combatTarget, bool) {
	if s == nil || s.player == nil || s.server == nil {
		return combatTarget{}, false
	}
	return s.server.combatTargetByGUID(ctx, s.player.Map, s.player.InstanceID, guid)
}

// getCombatTargetOnMap resolves a combat target on an explicit map/instance —
// the getCombatTarget twin for server-armed ticks, whose carrier session has
// no player to supply the map. When the maps coincide (every player-armed
// tick) the result is identical.
func (s *session) getCombatTargetOnMap(ctx context.Context, mapID, instanceID uint32, guid uint64) (combatTarget, bool) {
	if s == nil || s.server == nil {
		return combatTarget{}, false
	}
	return s.server.combatTargetByGUID(ctx, mapID, instanceID, guid)
}

// getCombatTargetForAura resolves a periodic-tick target on the aura's own
// map/instance, via getCombatTargetOnMap.
func (s *session) getCombatTargetForAura(ctx context.Context, aura *activeAura) (combatTarget, bool) {
	if s == nil || aura == nil {
		return combatTarget{}, false
	}
	key := aura.TargetKey
	return s.getCombatTargetOnMap(ctx, key.Map, key.InstanceID, aura.TargetGUID)
}

// gmAttackTargetBlocked mirrors the player-target legs of
// WorldObject::IsValidAttackTarget (Object.cpp:2945-2947): a target in GM mode
// (PLAYER_EXTRA_GM_ON, the "can't attack GMs" leg) or GM invisibility (the
// "can't attack invisible" visibility leg) cannot be attacked. The melee swing
// path reaches it via HandleAttackSwingOpcode's IsValidAttackTarget gate
// (CombatHandler.cpp), the pet attack command via PetAI::AttackStart into
// Unit::Attack's GM leg (Unit.cpp:5664-5668), and directed pet spell casts via
// SpellInfo::CheckTarget (SpellInfo.cpp:1736-1743). Creature targets never
// match: findSessionByGUID returns nil for them.
func (s *Server) gmAttackTargetBlocked(guid uint64) bool {
	if s == nil || guid == 0 {
		return false
	}
	targetSess := s.findSessionByGUID(guid)
	if targetSess == nil || targetSess.player == nil {
		return false
	}
	flags := targetSess.player.ExtraFlags
	return flags&playerExtraGMInvisible != 0 || flags&playerExtraGMOn != 0
}

// ghostAttackTargetBlocked mirrors the "can't attack dead" leg of
// WorldObject::IsValidAttackTarget (Object.cpp:2935-2937):
// ((!bySpell || !bySpell->IsAllowingDeadTarget()) && unitTarget &&
// !unitTarget->IsAlive()) rejects the target. Ghosts carry Health=1 in Go
// (buildPlayerRepop, death.go:473) but IsAlive() is false in C++
// (deathState CORPSE), so the Health==0 dead gates miss them. Creature
// targets never match: dead creatures report Health==0 through
// getCombatTarget, and no ghost flag exists on creature motions.
func (s *session) ghostAttackTargetBlocked(guid uint64) bool {
	if s == nil || s.server == nil || guid == 0 {
		return false
	}
	if vicSess := s.server.findSessionByGUID(guid); vicSess != nil && vicSess.player != nil {
		return vicSess.isDeadOrGhost()
	}
	return false
}

// startAttackOn mirrors the tail of C++ Unit::Attack (Unit.cpp:5650-5760) as
// bridged in handleAttackSwing: it records the victim and emits
// SMSG_ATTACK_START to the caster and nearby players. It is for
// server-driven attack starts (e.g. Spell::EffectCharge's HIT_TARGET arm,
// SpellEffects.cpp:4520-4525) where the target has already passed spell
// target validation, so the CMSG gates are not re-run.
func (s *session) startAttackOn(ctx context.Context, victim uint64) {
	if s == nil || s.player == nil || victim == 0 {
		return
	}
	if s.attackTarget != 0 && s.attackTarget == victim {
		return
	}
	if s.attackTarget != 0 && s.attackTarget != victim {
		// Unit::Attack (Unit.cpp:5707-5711) switches target with only
		// InterruptSpell(CURRENT_MELEE_SPELL) — no SendMeleeAttackStop;
		// the stop packet belongs to AttackStop, not a switch.
		s.cancelNextSwingSpell()
	}
	s.attackTarget = victim
	s.meleeAttackSuppressed = false
	s.lastCombatTime = time.Now()
	if s.player.UnitFlags&unitFlagInCombat == 0 {
		markPlayerInCombat(ctx, s, victim)
		s.sendPlayerUpdate()
	}
	startPayload := buildAttackStart(s.playerGUID, victim)
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), startPayload, true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_START), startPayload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
	// Unit::Attack's controlled-pet notify (Unit.cpp:5752-5760) fires for
	// spell-driven attack starts too (EffectCharge calls Attack directly,
	// SpellEffects.cpp:4520-4525).
	s.notifyPetsOwnerAttacked(ctx, victim)
}

func (s *session) handleAttackSwing(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if s.isDeadOrGhost() {
		s.attackTarget = 0
		return true
	}
	if s.player.UnitFlags&(unitFlagConfused|unitFlagFleeing) != 0 || s.hasAuraType(spellAuraCharm) {
		s.attackTarget = 0
		return true
	}
	reader := protocol.NewReader(payload)
	// CombatPackets.cpp:21-24: CMSG_ATTACK_SWING carries the victim as a
	// packed ObjectGuid (mask byte + non-zero bytes), not a full u64.
	victim, err := reader.ReadPackedGUID()
	if err != nil {
		s.debug("attack rejected", "account", s.accountName, "error", err)
		return true
	}
	target, ok := s.getCombatTarget(ctx, victim)
	if !ok {
		// CombatHandler.cpp:31-36: a CMSG_ATTACKSWING naming a unit the
		// server cannot resolve answers SMSG_ATTACK_STOP with an empty
		// victim guid (WorldSession::SendAttackStop(nullptr)); the packet
		// goes to the session only, not the surrounding set.
		_ = s.sendAttackStopSelf(0)
		return true
	}
	// WorldObject::IsValidAttackTarget (Object.cpp:2936-2938): attacking
	// yourself is never valid; the handler answers with SMSG_ATTACK_STOP
	// (HandleAttackSwingOpcode, CombatHandler.cpp:40-43).
	if victim == s.playerGUID {
		return s.sendAttackStopSelf(victim) == nil
	}
	// WorldObject::IsValidAttackTarget GM/invisibility legs (Object.cpp:2945-2947)
	// via HandleAttackSwingOpcode (CombatHandler.cpp): a GM-mode or GM-invisible
	// player target rejects CMSG_ATTACK_SWING with SMSG_ATTACK_STOP. C++ checks
	// IsValidAttackTarget before Unit::Attack, so this gate sits ahead of the
	// dead-target reject and of Unit::Attack's own GM leg (Unit.cpp:5664-5668).
	if s.server != nil && s.server.gmAttackTargetBlocked(victim) {
		return s.sendAttackStopSelf(victim) == nil
	}
	if target.Health == 0 {
		// CombatHandler.cpp:40-43: a dead target fails IsValidAttackTarget and
		// answers SMSG_ATTACK_STOP via SendAttackStop(enemy). The
		// SMSG_ATTACKSWING_DEADTARGET sender (Player::SendAttackSwingDeadTarget,
		// Player.cpp:20585) has no callers in this revision, so C++ never
		// emits that packet on this path.
		return s.sendAttackStopSelf(victim) == nil
	}
	// WorldObject::IsValidAttackTarget's "can't attack dead" leg
	// (Object.cpp:2935-2937): ghosts model IsAlive()==false with Health=1,
	// so the dead-target gate above misses them. C++ answers an
	// IsValidAttackTarget failure with SendAttackStop (HandleAttackSwingOpcode,
	// CombatHandler.cpp:40-43), not the dead-target packet (whose sender,
	// Player::SendAttackSwingDeadTarget, has no callers in this revision).
	if s.ghostAttackTargetBlocked(victim) {
		return s.sendAttackStopSelf(victim) == nil
	}
	if creatureCombatDisabled(target.UnitFlags, target.FlagsExtra) {
		return s.sendAttackStopSelf(victim) == nil
	}
	// WorldObject::IsValidAttackTarget's remaining flag arms for the melee
	// (bySpell=null) path (Object.cpp:2982): the bundle is
	// NON_ATTACKABLE | TAXI_FLIGHT | NOT_ATTACKABLE_1 | NON_ATTACKABLE_2.
	// creatureCombatDisabled covers NON_ATTACKABLE (0x2); the two static
	// terms NOT_ATTACKABLE_1 (0x80) and NON_ATTACKABLE_2 (0x10000, aura 93's
	// flag, written at runtime on player victims at spells.go) reject here.
	// TAXI_FLIGHT (0x100000) and the UNIT_STATE_UNATTACKABLE state arm
	// (Object.cpp:2939-2941) ride the live TaxiPath flag: MoveTaxiFlight is
	// TYPEID_PLAYER-only, so a session with a live taxi path is an
	// in-flight victim C++ rejects before Unit::Attack.
	if target.UnitFlags&(unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return s.sendAttackStopSelf(victim) == nil
	}
	if s.server != nil {
		if victimSess := s.server.findSessionByGUID(victim); victimSess != nil && victimSess.player != nil && victimSess.player.TaxiPath != "" {
			return s.sendAttackStopSelf(victim) == nil
		}
	}
	if target.Map != s.player.Map {
		return s.sendAttackStopSelf(victim) == nil
	}
	// WorldObject::IsValidAttackTarget (Object.cpp:3026-3027): friendly
	// targets reject with SMSG_ATTACK_STOP, checked in both directions
	// (IsFriendlyTo(target) || target->IsFriendlyTo(this)).
	if s.attackTargetFriendlyToPlayer(victim, target) {
		return s.sendAttackStopSelf(victim) == nil
	}
	// CombatHandler.cpp:47-56: a passenger may start a melee swing only when
	// their vehicle seat carries VEHICLE_SEAT_FLAG_CAN_ATTACK; otherwise the
	// swing is rejected with SMSG_ATTACK_STOP before Unit::Attack is reached.
	if s.player.VehicleGUID != 0 && s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			if _, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID); seatInfo != nil && !seatInfo.HasFlag(wotlk.VehicleSeatFlagCanAttack) {
				return s.sendAttackStopSelf(victim) == nil
			}
		}
	}
	// Unit::Attack (Unit.cpp:5660-5662): a mounted player cannot attack — the
	// call returns false silently (no packet), so this sits after the handler's
	// AttackStop gates and ahead of the attack tail.
	if s.isPlayerMounted() {
		s.attackTarget = 0
		return true
	}
	// Unit::Attack (Unit.cpp:5664-5676): a creature victim that is evading
	// rejects silently — no packet, no attack-state change. (The GM-victim
	// leg is already answered above via IsValidAttackTarget.)
	if s.server != nil && s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, victim) {
		return true
	}
	// Unit::Attack (Unit.cpp:5680-5683): remove SPELL_AURA_MOD_UNATTACKABLE at
	// attack (non-interruptible stun auras that still forbid attacking are
	// stripped here); this runs before the same-target no-op below.
	if s.hasAuraType(spellAuraModUnattackable) {
		s.removeAurasByType(spellAuraModUnattackable)
	}
	// C++ Unit::Attack (Unit.cpp:5650-5760): re-pressing T on the current
	// victim while melee-attacking is a no-op (returns false, no packet);
	// it never swings and never touches the attack timer. Swings come
	// only from the update loop when the timer expires (m_attackTimer
	// starts at 0, so the first swing lands on the next tick). Go
	// previously swung immediately on every CMSG_ATTACKSWING, letting
	// clients spam T to bypass weapon speed entirely.
	if s.attackTarget != 0 && s.attackTarget == victim {
		return true
	}
	if s.attackTarget != 0 {
		// Unit::Attack (Unit.cpp:5701-5708): switching target interrupts
		// CURRENT_MELEE_SPELL — the queued next-swing spell never lands on
		// the new target — but sends no SMSG_ATTACK_STOP for the old
		// target; the switch is announced by the SMSG_ATTACK_START below.
		s.cancelNextSwingSpell()
	}
	s.attackTarget = victim
	s.meleeAttackSuppressed = false
	s.lastCombatTime = time.Now()
	if s.player != nil && s.player.UnitFlags&unitFlagInCombat == 0 {
		markPlayerInCombat(ctx, s, victim)
		s.sendPlayerUpdate()
	}
	s.debug("attack started", "account", s.accountName, "guid", victim)
	startPayload := buildAttackStart(s.playerGUID, victim)
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), startPayload, true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_START), startPayload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
	s.notifyPetsOwnerAttacked(ctx, victim)
	return true
}

// ownerAttackTargetValid mirrors the owner->IsValidAttackTarget(TargetUnit)
// gate on the pet attack command (PetHandler.cpp HandlePetActionHelper
// COMMAND_ATTACK:203-207): the order drops silently unless the owner — the
// session player for every player-controlled pet — passes
// WorldObject::IsValidAttackTarget (bySpell=null, Object.cpp:2930+) on the
// named target. It carries the same static arms as the CMSG_ATTACKSWING
// twin (GM/invisibility, dead/ghost, NON_ATTACKABLE bundle, taxi/
// UNIT_STATE_UNATTACKABLE, cross-map) plus the arms the swing path lacks:
// the self-target leg (Object.cpp:2938, this==target) and the
// "can't attack friendly targets" verdict (Object.cpp:3031, via the
// explicit-enemy faction gate with the session player as attacker).
// No-model deltas: CanSeeOrDetect visibility, the IsImmuneToNPC/PC legs,
// and TREAT_AS_RAID_UNIT. For charmed wild creatures C++ skips the gate
// (GetOwner is null); Go applies the owner verdict, a documented
// over-strictness on that path.
func (s *session) ownerAttackTargetValid(ctx context.Context, targetGUID uint64) bool {
	if s == nil || s.player == nil || targetGUID == 0 || targetGUID == s.playerGUID {
		return false
	}
	target, ok := s.getCombatTarget(ctx, targetGUID)
	if !ok {
		// PetHandler.cpp:210-213: an unresolvable unit target drops the
		// order before any engage or AI reaction (ObjectAccessor::GetUnit
		// nil arm).
		return false
	}
	if s.server != nil && s.server.gmAttackTargetBlocked(targetGUID) {
		return false
	}
	if target.Health == 0 || s.ghostAttackTargetBlocked(targetGUID) {
		return false
	}
	if creatureCombatDisabled(target.UnitFlags, target.FlagsExtra) {
		return false
	}
	if target.UnitFlags&(unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return false
	}
	if s.server != nil {
		if victimSess := s.server.findSessionByGUID(targetGUID); victimSess != nil && victimSess.player != nil && victimSess.player.TaxiPath != "" {
			return false
		}
	}
	if target.Map != s.player.Map {
		return false
	}
	return !s.explicitTargetFactionBlocked(wotlk.Spell{}, targetFlagUnitEnemy, targetGUID, target)
}

// godCheatActive reports whether this session's player carries the CHEAT_GOD
// flag (.cheat god, commands.go).
func (s *session) godCheatActive() bool {
	return s != nil && s.player != nil && s.player.ActiveCheats&cheatGod != 0
}

// negateGodModeDamage mirrors Unit::DealDamage's CHEAT_GOD arm (Unit.cpp:735-737):
// a player victim with the god cheat takes no damage — DealDamage returns 0
// before the aura-interrupt, share-damage, rage, duel, achievement, and
// kill/health legs. Every player-victim damage application site zeroes through
// here (melee, ranged, direct spell, periodic, pet, creature), and
// environmentalDamage (movement.go) does too, because C++
// Player::EnvironmentalDamage routes through Unit::DealDamage (Player.cpp:784),
// which also covers the HandleFall zeroing (Player.cpp:25390). It is applied
// after the victim-side hooks (procs, combat logs) because in C++ those fire
// ahead of DealDamage as well (DealMeleeDamage procs, SMSG_SPELLNONMELEEDAMAGELOG
// / periodic aura log precede the DealDamage call).
func (s *session) negateGodModeDamage(damage uint32) uint32 {
	if s.godCheatActive() {
		return 0
	}
	return damage
}

// hitTriggerAura is one victim-side SPELL_AURA_ADD_CASTER_HIT_TRIGGER (111)
// aura effect eligible for the melee redirect: the magnet is the aura's
// caster GUID and chance is the effect amount (roll_chance_i percent).
type hitTriggerAura struct {
	spellID    uint32
	chance     int32
	magnet     uint64
	aura       *activeAura
	owner      *session // player victim; nil for creature victims
	creaKey    creatureAuraKey
	isCreature bool
}

// sortHitTriggerAuras orders collected 111 effects by aura application
// sequence, mirroring the AuraEffectList walk in
// Unit::GetMeleeHitRedirectTarget (Unit.cpp:6351-6352): the first
// eligible effect whose roll succeeds wins, so map iteration order must
// not decide between competing magnets. Player auras carry no ApplySeq
// stamp (spells.go) and keep their collected order under the stable
// sort.
func sortHitTriggerAuras(auras []hitTriggerAura) {
	sort.SliceStable(auras, func(i, j int) bool {
		return auras[i].aura.ApplySeq < auras[j].aura.ApplySeq
	})
}

// victimHitTriggerAuras collects the victim's 111 aura effects, player or
// creature victim, mirroring victim->GetAuraEffectsByType(
// SPELL_AURA_ADD_CASTER_HIT_TRIGGER) (Unit.cpp:6351). Per-effect aura kinds
// come from the DBC like targetAuraEffectsByType (spells.go).
func (s *session) victimHitTriggerAuras(victimGUID uint64) []hitTriggerAura {
	var out []hitTriggerAura
	collect := func(spellID uint32, aura *activeAura, owner *session, key creatureAuraKey, isCreature bool) {
		if aura == nil || aura.Stopped || aura.CasterGUID == 0 {
			return
		}
		for i := 0; i < 3; i++ {
			if aura.EffectMask&(1<<uint(i)) == 0 {
				continue
			}
			t := aura.AuraType
			if sp, found, _ := s.server.Data.Spell(spellID); found && i < len(sp.Effects) {
				t = sp.Effects[i].Aura
			}
			if t != spellAuraAddCasterHitTrigger {
				continue
			}
			out = append(out, hitTriggerAura{spellID: spellID, chance: aura.Amounts[i], magnet: aura.CasterGUID, aura: aura, owner: owner, creaKey: key, isCreature: isCreature})
		}
	}
	if vs := s.server.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		vs.castMu.Lock()
		for id, aura := range vs.activeAuras {
			collect(id, aura, vs, creatureAuraKey{}, false)
		}
		vs.castMu.Unlock()
	} else if s.player != nil {
		key := creatureAuraKeyForPlayer(*s.player, victimGUID)
		s.server.auraMu.Lock()
		for id, aura := range s.server.activeCreatureAuras[key] {
			collect(id, aura, nil, key, true)
		}
		s.server.auraMu.Unlock()
	}
	sortHitTriggerAuras(out)
	return out
}

// hitTriggerAuraUsingCharges mirrors Aura::IsUsingCharges
// (SpellAuras.cpp:442, 964-985): DropCharge/ModCharges is a no-op on an
// aura that is not using charges, so a charge-less 111 aura
// (ProcCharges 0) survives every redirect it causes. The live flag is
// the authority where creation stamps it; RemainingCharges > 0 covers
// creation paths that stamp the count without the flag (the boss-ai
// creature-aura record). Deriving from CalcMaxCharges instead would
// wrongly resurrect an aura whose charges were explicitly set to 0
// (SetCharges clears m_isUsingCharges, SpellAuras.cpp:941-949), which
// reads as flag-clear with a zero count here.
func hitTriggerAuraUsingCharges(a *activeAura) bool {
	return a != nil && (a.UsingCharges || a.RemainingCharges > 0)
}

// dropHitTriggerCharge mirrors the DropCharge(AURA_REMOVE_BY_EXPIRE) on a
// successful redirect (Unit.cpp:6359): one charge is consumed and the aura
// is removed at zero charges; a charge-less aura is untouched
// (hitTriggerAuraUsingCharges). The removals lock internally, so the charge
// decrement runs under the map lock first and removal after release.
func (s *session) dropHitTriggerCharge(ht hitTriggerAura) {
	if ht.isCreature {
		s.server.auraMu.Lock()
		remove := false
		if m := s.server.activeCreatureAuras[ht.creaKey]; m != nil {
			if a, ok := m[ht.spellID]; ok && a == ht.aura && !a.Stopped {
				if hitTriggerAuraUsingCharges(a) {
					if a.RemainingCharges > 0 {
						a.RemainingCharges--
					}
					remove = a.RemainingCharges == 0
				}
			}
		}
		s.server.auraMu.Unlock()
		if remove {
			s.server.removeCreatureAura(ht.creaKey, ht.spellID)
		}
		return
	}
	vs := ht.owner
	if vs == nil {
		return
	}
	vs.castMu.Lock()
	remove := false
	if a, ok := vs.activeAuras[ht.spellID]; ok && a == ht.aura && !a.Stopped {
		if hitTriggerAuraUsingCharges(a) {
			if a.RemainingCharges > 0 {
				a.RemainingCharges--
			}
			remove = a.RemainingCharges == 0
		}
	}
	vs.castMu.Unlock()
	if remove {
		vs.removeAura(ht.spellID)
	}
}

// meleeRedirectAttackFlagsBlocked mirrors the unit-flag and immunity
// arms of WorldObject::IsValidAttackTarget (Object.cpp:2972-3003) for a
// redirect magnet: the NON_ATTACKABLE | TAXI_FLIGHT | NOT_ATTACKABLE_1 |
// NON_ATTACKABLE_2 bundle always refuses, NOT_SELECTABLE refuses unless
// the spell carries SPELL_ATTR6_CAN_TARGET_UNTARGETABLE, and the
// IsImmuneToNPC/IsImmuneToPC legs key on both sides'
// UNIT_FLAG_PLAYER_CONTROLLED bits, skipped only for a positive spell
// carrying SPELL_ATTR6_ASSIST_IGNORE_IMMUNE_FLAG. A nil spell is the
// auto-attack arm (bySpell null), so no attribute exemption applies.
func meleeRedirectAttackFlagsBlocked(attackerFlags, magnetFlags uint32, spell *wotlk.Spell) bool {
	if magnetFlags&(unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return true
	}
	if magnetFlags&unitFlagNotSelectable != 0 &&
		(spell == nil || spell.AttributesEx6&spellAttr6CanTargetUntargetable == 0) {
		return true
	}
	if spell != nil && spell.AttributesCu&spellAttr0CuNegativeMask == 0 &&
		spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag != 0 {
		return false
	}
	attackerPC := attackerFlags&unitFlagPlayerControlled != 0
	magnetPC := magnetFlags&unitFlagPlayerControlled != 0
	if !attackerPC && magnetFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if !magnetPC && attackerFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if attackerPC && magnetFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	if magnetPC && attackerFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	return false
}

// meleeHitRedirectGUID mirrors the auto-attack arm of
// Unit::AttackerStateUpdate (Unit.cpp:2130-2156) via
// Unit::GetMeleeHitRedirectTarget (Unit.cpp:6349-6363) with a null
// spellInfo. The ranged auto-attack path never redirects
// (Unit.cpp:2146-2147 "ignore ranged case").
func (s *session) meleeHitRedirectGUID(ctx context.Context, victimGUID uint64) (uint64, bool) {
	return s.meleeHitRedirectSpellGUID(ctx, victimGUID, nil)
}

// meleeHitRedirectSpellGUID mirrors Unit::GetMeleeHitRedirectTarget
// (Unit.cpp:6349-6363) for a player attacker: while the victim carries
// a SPELL_AURA_ADD_CASTER_HIT_TRIGGER (111) aura — Warrior Intervene
// (3411) / hunter-pet Intervene (53476), 100% chance, 1 charge — the
// hit is redirected onto the aura's caster (the magnet) when the
// magnet passes IsValidAttackTarget(magnet, spellInfo), stands within
// LOS of the attacker (magnet->IsWithinLOSInMap(this)), and, for a
// non-nil spell (the SPELL_DAMAGE_CLASS_MELEE/RANGED arm of
// Spell::SelectExplicitTargets, Spell.cpp:743-748), CheckExplicitTarget
// and CheckTarget(false); the roll_chance_i(amount) roll then consumes
// one charge on success. A magnet failing any gate is skipped without
// a roll or charge drop, and the walk continues to the next 111
// effect, as in C++. A self-cast 111 (magnet == victim) still rolls
// and drops its charge and returns the victim GUID with ok=true; the
// caller substitution is then a no-op. The magnet must resolve live on
// the attacker's map/instance (C++ GetCaster is a same-map lookup; a
// despawned or cross-map caster reads null).
func (s *session) meleeHitRedirectSpellGUID(ctx context.Context, victimGUID uint64, spell *wotlk.Spell) (uint64, bool) {
	if s == nil || s.server == nil || s.player == nil || victimGUID == 0 {
		return 0, false
	}
	for _, ht := range s.victimHitTriggerAuras(victimGUID) {
		if ht.magnet == 0 || ht.magnet == s.playerGUID {
			continue
		}
		magnet, ok := s.getCombatTarget(ctx, ht.magnet)
		if !ok || magnet.Map != s.player.Map || magnet.InstanceID != s.player.InstanceID {
			continue
		}
		magnetSess := s.server.findSessionByGUID(ht.magnet)
		var magnetMotion *creatureMotion
		if magnetSess == nil || magnetSess.player == nil {
			magnetMotion = s.findCreatureMotion(ht.magnet)
			if magnetMotion == nil {
				continue
			}
		}
		// IsValidAttackTarget dead arm (Object.cpp:2968-2970):
		// IsAllowingDeadTarget exempts; ghosts carry Health=1, so the
		// session read joins the health read for player magnets.
		if spell == nil || !spellAllowsDeadTarget(*spell) {
			dead := magnet.Health == 0
			if magnetSess != nil && magnetSess.player != nil {
				dead = dead || magnetSess.isDeadOrGhost()
			}
			if dead {
				continue
			}
		}
		// IsValidAttackTarget GM/invisibility arm (Object.cpp:2945-2947).
		if s.server.gmAttackTargetBlocked(ht.magnet) {
			continue
		}
		if meleeRedirectAttackFlagsBlocked(s.player.UnitFlags, magnet.UnitFlags, spell) {
			continue
		}
		// UNIT_STATE_UNATTACKABLE (Object.cpp:2942-2943) rides the live
		// taxi path for player magnets, like the swing gate.
		if magnetSess != nil && magnetSess.player != nil && magnetSess.player.TaxiPath != "" {
			continue
		}
		// IsValidAttackTarget hostility verdict (Object.cpp:3022-3080):
		// friendly refusal both directions, at-war term for creature
		// magnets, duel/PvP-flag/sanctuary tail for player magnets.
		if !s.server.playerExplicitAttackPasses(s, ht.magnet) {
			continue
		}
		// IsValidAttackTarget visibility arm (Object.cpp:2955-2965):
		// CanSeeOrDetect, exempted by SPELL_ATTR6_CAN_TARGET_INVISIBLE.
		if spell == nil || spell.AttributesEx6&spellAttr6CanTargetInvisible == 0 {
			if magnetSess != nil && magnetSess.player != nil {
				if !s.playerSeerSpellGateVisibleToPlayer(magnetSess) {
					continue
				}
			} else if !s.server.playerSeerSpellGateVisibleToCreature(s, magnetMotion) {
				continue
			}
		}
		if !s.server.hasLineOfSight(s.player.Map, magnet.X, magnet.Y, magnet.Z, s.player.X, s.player.Y, s.player.Z) {
			continue
		}
		if spell != nil {
			// CheckExplicitTarget (SpellInfo.cpp:1782-1816) on the
			// magnet: the unit-block bundle plus the faction verdict
			// for the spell's explicit mask (Targets OR the implicit
			// mask, SpellInfo.cpp:3347). A failure skips the magnet;
			// it never fails the cast.
			if spellTargetUnitBlocked(*spell, magnet.UnitFlags, magnet.FlagsExtra, false) {
				continue
			}
			explicitMask := spell.Targets | spellExplicitUnitTargetMask(*spell)
			if s.explicitTargetFactionBlocked(*spell, explicitMask, ht.magnet, magnet) {
				continue
			}
			if !s.meleeRedirectCheckTargetPasses(ctx, *spell, ht.magnet, magnetSess) {
				continue
			}
		}
		// roll_chance_i(amount): Random.h:59-62, chance > irand(0, 99).
		if ht.chance <= 0 || rand.IntN(100) >= int(ht.chance) {
			continue
		}
		s.dropHitTriggerCharge(ht)
		return ht.magnet, true
	}
	return 0, false
}

// meleeRedirectCheckTargetPasses mirrors the SpellInfo::CheckTarget
// (SpellInfo.cpp:1635-1780, implicit=false) arms not already covered
// by the IsValidAttackTarget gate in meleeHitRedirectSpellGUID (dead,
// GM/invisibility, visibility): cant-target-self, cant-target-in-combat,
// only-target-players, creature-type, in-flight, and the target
// aura-state/aura-spell arms. The tapped, pickpocket, disarm, ghost-only
// and prevent-resurrection arms stay out: no melee/ranged redirect
// spell reaches them through a live 111 magnet in the Go model.
func (s *session) meleeRedirectCheckTargetPasses(ctx context.Context, spell wotlk.Spell, magnetGUID uint64, magnetSess *session) bool {
	if spell.AttributesEx&spellAttr1CantTargetSelf != 0 && magnetGUID == s.playerGUID {
		return false
	}
	if spell.AttributesEx&spellAttr1CantTargetInCombat != 0 &&
		(s.unitTargetInCombat(magnetGUID) || s.unitTargetPetInCombat(magnetGUID)) {
		return false
	}
	if spell.AttributesEx3&spellAttr3OnlyTargetPlayers != 0 &&
		(magnetSess == nil || magnetSess.player == nil) {
		return false
	}
	if s.checkTargetCreatureType(ctx, spell, magnetGUID) != 0 {
		return false
	}
	if s.explicitTargetFlyingBlocked(spell, magnetGUID) {
		return false
	}
	if spell.TargetAuraState != 0 && !s.targetHasAuraState(ctx, magnetGUID, spell.TargetAuraState, spell) {
		return false
	}
	if spell.ExcludeTargetAuraState != 0 && s.targetHasAuraState(ctx, magnetGUID, spell.ExcludeTargetAuraState, spell) {
		return false
	}
	if spell.TargetAuraSpell != 0 && !s.targetHasAura(ctx, magnetGUID, s.spellDifficultyID(spell.TargetAuraSpell)) {
		return false
	}
	if spell.ExcludeTargetAuraSpell != 0 && s.targetHasAura(ctx, magnetGUID, s.spellDifficultyID(spell.ExcludeTargetAuraSpell)) {
		return false
	}
	return true
}

// serverVictimHitTriggerAuras is the Server-level twin of
// victimHitTriggerAuras (Unit.cpp:6351): the victim's
// SPELL_AURA_ADD_CASTER_HIT_TRIGGER (111) aura effects, player victim via
// the session's activeAuras, creature victim via the server's
// activeCreatureAuras keyed by the caster's map/instance plus the victim
// GUID — the same key the session twin builds from the attacker's
// player state.
func (s *Server) serverVictimHitTriggerAuras(m *creatureMotion, victimGUID uint64) []hitTriggerAura {
	var out []hitTriggerAura
	collect := func(spellID uint32, aura *activeAura, owner *session, key creatureAuraKey, isCreature bool) {
		if aura == nil || aura.Stopped || aura.CasterGUID == 0 {
			return
		}
		for i := 0; i < 3; i++ {
			if aura.EffectMask&(1<<uint(i)) == 0 {
				continue
			}
			t := aura.AuraType
			if sp, found, _ := s.Data.Spell(spellID); found && i < len(sp.Effects) {
				t = sp.Effects[i].Aura
			}
			if t != spellAuraAddCasterHitTrigger {
				continue
			}
			out = append(out, hitTriggerAura{spellID: spellID, chance: aura.Amounts[i], magnet: aura.CasterGUID, aura: aura, owner: owner, creaKey: key, isCreature: isCreature})
		}
	}
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		vs.castMu.Lock()
		for id, aura := range vs.activeAuras {
			collect(id, aura, vs, creatureAuraKey{}, false)
		}
		vs.castMu.Unlock()
	} else if m != nil {
		key := creatureAuraKey{Map: m.Map, InstanceID: m.InstanceID, GUID: victimGUID}
		s.auraMu.Lock()
		for id, aura := range s.activeCreatureAuras[key] {
			collect(id, aura, nil, key, true)
		}
		s.auraMu.Unlock()
	}
	sortHitTriggerAuras(out)
	return out
}

// dropHitTriggerCharge on the Server mirrors the session twin's
// DropCharge(AURA_REMOVE_BY_EXPIRE) arm (Unit.cpp:6359) without an
// attacker session: one charge is consumed and the aura is removed at
// zero charges; a charge-less aura is untouched
// (hitTriggerAuraUsingCharges). The removals lock internally, so the charge decrement
// runs under the map lock first and removal after release.
func (s *Server) dropHitTriggerCharge(ht hitTriggerAura) {
	if ht.isCreature {
		s.auraMu.Lock()
		remove := false
		if mm := s.activeCreatureAuras[ht.creaKey]; mm != nil {
			if a, ok := mm[ht.spellID]; ok && a == ht.aura && !a.Stopped {
				if hitTriggerAuraUsingCharges(a) {
					if a.RemainingCharges > 0 {
						a.RemainingCharges--
					}
					remove = a.RemainingCharges == 0
				}
			}
		}
		s.auraMu.Unlock()
		if remove {
			s.removeCreatureAura(ht.creaKey, ht.spellID)
		}
		return
	}
	vs := ht.owner
	if vs == nil {
		return
	}
	vs.castMu.Lock()
	remove := false
	if a, ok := vs.activeAuras[ht.spellID]; ok && a == ht.aura && !a.Stopped {
		if hitTriggerAuraUsingCharges(a) {
			if a.RemainingCharges > 0 {
				a.RemainingCharges--
			}
			remove = a.RemainingCharges == 0
		}
	}
	vs.castMu.Unlock()
	if remove {
		vs.removeAura(ht.spellID)
	}
}

// creatureMeleeHitRedirect mirrors the SPELL_DAMAGE_CLASS_MELEE/RANGED
// arm of Spell::SelectExplicitTargets (Spell.cpp:743-748) via
// Unit::GetMeleeHitRedirectTarget (Unit.cpp:6349-6363) for a creature
// caster. attacker is the caster's affecting player session (nil for a
// wild caster; derived from the motion when nil).
func (s *Server) creatureMeleeHitRedirect(ctx context.Context, m *creatureMotion, spell wotlk.Spell, attacker *session, victimGUID uint64) (uint64, bool) {
	return s.creatureMeleeHitRedirectCore(ctx, m, &spell, attacker, victimGUID)
}

// serverMeleeHitRedirect mirrors the auto-attack arm of
// Unit::AttackerStateUpdate (Unit.cpp:2155-2156) via
// Unit::GetMeleeHitRedirectTarget (Unit.cpp:6349-6363) with a null
// spellInfo, for a creature or pet attacker swinging at victimGUID.
// The affecting player (pet/charmed attacker) is derived from the
// motion, so the PvP/sanctuary and at-war arms run without the caller
// resolving a session. ok=true with the victim GUID itself is the
// self-cast 111 case: the charge was consumed and the substitution is
// a no-op.
func (s *Server) serverMeleeHitRedirect(ctx context.Context, attacker *creatureMotion, victimGUID uint64) (uint64, bool) {
	return s.creatureMeleeHitRedirectCore(ctx, attacker, nil, nil, victimGUID)
}

// creatureMeleeHitRedirectCore is the shared
// Unit::GetMeleeHitRedirectTarget (Unit.cpp:6349-6363) walk for a
// creature attacker: each SPELL_AURA_ADD_CASTER_HIT_TRIGGER (111)
// effect on the victim, in application order, redirects onto its
// caster (the magnet) when the magnet passes
// IsValidAttackTarget(magnet, spellInfo), stands within LOS of the
// attacker (magnet->IsWithinLOSInMap(this)), and, for a non-nil spell,
// CheckExplicitTarget and CheckTarget(false); the
// roll_chance_i(amount) roll then consumes one charge on success. A
// magnet failing any gate is skipped without a roll or charge drop.
// The spell arm first runs the SelectExplicitTargets head gate
// (Spell.cpp:728-748): MELEE/RANGED damage class and an explicit mask
// carrying TARGET_FLAG_UNIT_ENEMY, or plain TARGET_FLAG_UNIT with an
// unfriendly target. The magnet must resolve live on the attacker's
// map/instance (C++ GetCaster is a same-map lookup).
func (s *Server) creatureMeleeHitRedirectCore(ctx context.Context, m *creatureMotion, spell *wotlk.Spell, attacker *session, victimGUID uint64) (uint64, bool) {
	if s == nil || m == nil || victimGUID == 0 {
		return 0, false
	}
	if spell != nil {
		if spell.DefenseType != spellDamageClassMelee && spell.DefenseType != spellDamageClassRanged {
			return 0, false
		}
		explicitMask := spell.Targets | spellExplicitUnitTargetMask(*spell)
		if explicitMask&targetFlagUnitEnemy == 0 {
			if explicitMask&targetFlagUnit == 0 || s.creatureFriendlyToTarget(m, victimGUID) {
				return 0, false
			}
		}
	}
	if attacker == nil {
		attacker = s.creatureAffectingPlayerSession(m)
	}
	for _, ht := range s.serverVictimHitTriggerAuras(m, victimGUID) {
		if ht.magnet == 0 || ht.magnet == m.GUID {
			continue
		}
		var magnetSess *session
		var magnetMotion *creatureMotion
		var mx, my, mz float32
		var magnetFlags, magnetHealth uint32
		if ts := s.findSessionByGUID(ht.magnet); ts != nil && ts.player != nil {
			if ts.player.Map != m.Map || ts.player.InstanceID != m.InstanceID {
				continue
			}
			magnetSess = ts
			mx, my, mz = ts.player.X, ts.player.Y, ts.player.Z
			magnetFlags, magnetHealth = ts.player.UnitFlags, ts.player.Health
		} else if tm := s.findCreatureMotion(m.Map, m.InstanceID, ht.magnet); tm != nil {
			magnetMotion = tm
			mx, my, mz = tm.X, tm.Y, tm.Z
			magnetFlags, magnetHealth = tm.UnitFlags, tm.Health
		} else {
			continue
		}
		// IsValidAttackTarget dead arm (Object.cpp:2968-2970):
		// IsAllowingDeadTarget exempts; ghosts carry Health=1, so the
		// session read joins the health read for player magnets.
		if spell == nil || !spellAllowsDeadTarget(*spell) {
			dead := magnetHealth == 0
			if magnetSess != nil {
				dead = dead || magnetSess.isDeadOrGhost()
			}
			if dead {
				continue
			}
		}
		// IsValidAttackTarget GM/invisibility arm (Object.cpp:2945-2947).
		if s.gmAttackTargetBlocked(ht.magnet) {
			continue
		}
		if meleeRedirectAttackFlagsBlocked(m.UnitFlags, magnetFlags, spell) {
			continue
		}
		// UNIT_STATE_UNATTACKABLE (Object.cpp:2942-2943) rides the live
		// taxi path for player magnets, like the swing gate.
		if magnetSess != nil && magnetSess.player.TaxiPath != "" {
			continue
		}
		// IsValidAttackTarget hostility verdict (Object.cpp:3022-3080):
		// CvC hostile-either-direction for wild pairs, friendly refusal
		// plus at-war/contested terms against player-owned magnets,
		// and the duel/PvP-flag/sanctuary tail when both sides are
		// player-controlled (pet attacker, player or pet magnet).
		if !s.creatureExplicitAttackPasses(m, attacker, ht.magnet) {
			continue
		}
		// IsValidAttackTarget visibility arm (Object.cpp:2955-2965) on
		// the auto-attack path; the spell path runs it inside
		// CheckTarget below, with the CAN_TARGET_INVISIBLE exemption.
		if spell == nil && !s.creatureMeleeRedirectVisible(m, attacker, ht.magnet, magnetSess, magnetMotion) {
			continue
		}
		if !s.hasLineOfSightSpellCheck(m.Map, m.X, m.Y, m.Z, mx, my, mz) {
			continue
		}
		if spell != nil {
			// CheckExplicitTarget (SpellInfo.cpp:1782-1816) and
			// CheckTarget(false) (SpellInfo.cpp:1635-1780) on the
			// magnet. A failure skips the magnet; it never fizzles
			// the cast.
			if !s.checkCreatureExplicitTargetFaction(m, attacker, *spell, ht.magnet) {
				continue
			}
			if !s.checkCreatureSpellCheckTarget(ctx, m, *spell, ht.magnet) {
				continue
			}
		}
		// roll_chance_i(amount): Random.h:59-62, chance > irand(0, 99).
		if ht.chance <= 0 || rand.IntN(100) >= int(ht.chance) {
			continue
		}
		s.dropHitTriggerCharge(ht)
		return ht.magnet, true
	}
	return 0, false
}

// creatureMeleeRedirectVisible mirrors the CanSeeOrDetect arm of
// IsValidAttackTarget (Object.cpp:2955-2965) for a creature attacker's
// auto-attack redirect: a controlled attacker judges detect through
// its affecting player session (CanDetect routing, Object.cpp:1664-1680)
// or controller motion, a wild attacker through its own detect sums —
// the seer split checkCreatureSpellCheckTarget runs for the spell arm.
func (s *Server) creatureMeleeRedirectVisible(m *creatureMotion, attacker *session, magnetGUID uint64, magnetSess *session, magnetMotion *creatureMotion) bool {
	if attacker != nil && attacker.player != nil {
		if magnetSess != nil {
			return s.controlledCreatureSeerSpellGateVisibleToPlayer(m, attacker, magnetSess)
		}
		if magnetMotion != nil {
			return s.controlledCreatureSeerSpellGateVisibleToCreature(m, attacker, magnetMotion)
		}
		return true
	}
	controllerGUID := m.CharmerGUID
	if controllerGUID == 0 {
		controllerGUID = m.OwnerGUID
	}
	if controllerGUID != 0 && controllerGUID != m.GUID {
		if cm := s.findCreatureMotion(m.Map, m.InstanceID, controllerGUID); cm != nil {
			return s.creatureSeerSpellGateVisibleTarget(cm, magnetGUID)
		}
	}
	return s.creatureSeerSpellGateVisibleTarget(m, magnetGUID)
}

// creatureShieldBlockValue is Creature::GetShieldBlockValue
// (Creature.cpp:2715-2728) for non-bot creatures: GetLevel()/2 +
// GetStat(STAT_STRENGTH)/20. The aura legs (flat 158 add, then the 150-pct
// product) live only in the bot_AI branch, which is vacuous in Go — no live
// BotAI exists (npcbots.go:605) — so plain creatures take no aura legs.
// Creature strength has no template feeder (UpdateLevelDependantStats
// sets no primary stat): GetStat(STAT_STRENGTH) is the pet attribute bank
// plus the aura-29/137 fold, which petGuardianStat already computes.
func creatureShieldBlockValue(level uint32, strength float64) uint32 {
	value := level / 2
	if strength > 0 {
		value += uint32(strength / 20)
	}
	return value
}

// creatureShieldBlockValueFor resolves the victim motion for the STR leg;
// an unresolvable victim keeps the level/2 term alone.
func (s *Server) creatureShieldBlockValueFor(mapID, instanceID uint32, guid uint64, level uint32) uint32 {
	var strength float64
	if s != nil {
		if vm := s.findCreatureMotion(mapID, instanceID, guid); vm != nil {
			strength = s.petGuardianStat(creatureAuraKeyForMotion(vm), vm, 0)
		}
	}
	return creatureShieldBlockValue(level, strength)
}

// swingBlockValue folds the victim-side inputs of the MELEE_HIT_BLOCK arm of
// Unit::CalculateMeleeDamage (Unit.cpp:1340-1376): the victim's shield block
// value — Player::GetShieldBlockValue (Player.cpp:5426-5430) for player
// victims, Creature::GetShieldBlockValue (Creature.cpp:2715) for creature
// victims (the same fold spellTakenBlockAmount uses)
// — plus the SPELL_AURA_MOD_BLOCK_CRIT_CHANCE (253) total feeding
// Unit::isBlockCritical (Unit.cpp:2432-2437).
func (s *session) swingBlockValue(target combatTarget, isPlayerVictim bool) (uint32, int32) {
	var blockValue uint32
	var critChance int32
	if isPlayerVictim {
		if s.server != nil {
			if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
				blockValue, critChance = vicSess.shieldBlockParams()
			}
		}
	} else if s.server != nil {
		blockValue = s.server.creatureShieldBlockValueFor(target.Map, target.InstanceID, target.GUID, uint32(target.Level))
		critChance = creatureAuraModifierSum(s.server, creatureAuraKeyForTarget(target), spellAuraModBlockCritChance)
	}
	return blockValue, critChance
}

// shieldBlockParams bundles the player-victim inputs of the MELEE_HIT_BLOCK
// arm: getShieldBlockValue (Player::GetShieldBlockValue, Player.cpp:5426-5430)
// and the 253 aura total for Unit::isBlockCritical (Unit.cpp:2432-2437).
func (s *session) shieldBlockParams() (uint32, int32) {
	blockValue := s.getShieldBlockValue()
	var critChance int32
	for _, amount := range s.auraTypeModifiersFiltered(spellAuraModBlockCritChance, func(int32) bool { return true }) {
		critChance += amount
	}
	return blockValue, critChance
}

// applyShieldBlockValue runs the MELEE_HIT_BLOCK consumption arm
// (Unit.cpp:1340-1376): the block value doubles on a block-crit roll
// (Unit::isBlockCritical, Unit.cpp:2432-2437); a full block zeroes the damage
// and reports true so the caller sets VICTIMSTATE_BLOCKS, a partial block
// just subtracts. The spell block arm (Unit.cpp:1060-1077) shares the same
// semantics, so the ranged white path reuses this too.
func applyShieldBlockValue(blockValue uint32, critChance int32, damage uint32) (uint32, bool) {
	if critChance > 0 && rand.IntN(100) < int(critChance) {
		blockValue += blockValue
	}
	if blockValue >= damage {
		return damage, true
	}
	return blockValue, false
}

// glancingReducedDamage mirrors the MELEE_HIT_GLANCING arm of
// Unit::CalculateMeleeDamage (Unit.cpp:1377-1397): the reduction is
// irand(leveldif*10-10, leveldif*10) percent with leveldif capped at 3 —
// ~25% average vs +3-level targets, not a flat 25%.
func glancingReducedDamage(damage uint32, attackerLevel, victimLevel uint8) uint32 {
	// Unit.cpp:1390-1394 multiplies the component — a 0 component stays 0,
	// and the uint32 product can yield 0 on a small component too, so no
	// floor is applied (the old <1 clamp resurrected 0-damage glances).
	if damage == 0 {
		return 0
	}
	leveldif := int32(victimLevel) - int32(attackerLevel)
	if leveldif > 3 {
		leveldif = 3
	}
	reduction := leveldif*10 - 10 + int32(rand.IntN(11))
	reduced := uint32((1.0 - float64(reduction)/100.0) * float64(damage))
	return reduced
}

func (s *session) executeMeleeSwing(ctx context.Context, target combatTarget, attType protocol.WeaponAttackType, extraAttack bool) {
	if s.player == nil || s.isDeadOrGhost() || target.Health == 0 {
		return
	}
	// Unit::AttackerStateUpdate's head gate (Unit.cpp:2133-2140): a
	// pacified attacker, or one under UNIT_STATE_CANNOT_AUTOATTACK
	// (Unit.h:253: CONTROLLED | CHARGING | CASTING), never swings, and
	// a swing through a wall never fires — the gate sits ahead of
	// AtTargetAttacked, the on-next-swing slot and the redirect, as in
	// C++. CASTING is already gated by the tick caller
	// (updatePlayerCombat's nonMeleeCastInProgress arm, Player.cpp:1118)
	// but the extra-attack spend path (consumeExtraAttacks) bypasses
	// it, so the gate lives here where every swing funnels through;
	// the caller's timer stamp stands (resetAttackTimer runs after
	// AttackerStateUpdate returns, Player.cpp:1157), and
	// consumeExtraAttacks restores lastSwing around the call.
	// CONTROLLED (Unit.h:251: CONFUSED | STUNNED | FLEEING) bridges via
	// the 5/7/12 aura twin (victimIsControlled) plus the script
	// confused and fleeing slots; CHARGING has no Go model, so that leg stays open.
	if s.player.UnitFlags&unitFlagPacified != 0 || s.nonMeleeCastInProgress() || s.playerConfused || s.playerFleeing || victimIsControlled(s.server, true, s, combatTarget{}) {
		return
	}
	if s.server != nil && !s.server.hasLineOfSight(s.player.Map, s.player.X, s.player.Y, s.player.Z, target.X, target.Y, target.Z) {
		return
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141): AtTargetAttacked(victim,
	// true) fires at the top of every swing — ahead of the next-swing-spell
	// slot, the redirect, and the outcome roll — so the victim engages even
	// on a miss. On a critter that engagement fires
	// CritterAI::JustEngagedWith -> flee (PassiveAI.cpp:76-79), bridged in
	// triggerCritterFlee. (The old T-press site was wrong: C++ Unit::Attack
	// (5650-5760) never engages the victim for player attackers — the
	// critter used to bolt before the first swing could land.)
	if s.server != nil && s.player != nil {
		s.server.triggerCritterFlee(ctx, target, s.player.X, s.player.Y, s.player.GUID)
	}
	// Unit::AtTargetAttacked (Unit.cpp:2141, 8983-8990) PvP arm: the swing
	// fires it ahead of the outcome roll, so a miss flags too. The helper
	// resolves the victim's owner-player (a player victim, or a
	// pet/charmed creature) and skips wild creatures and duel opponents;
	// the attacker here is always the player session, and the redirect
	// below runs after the arm, as in C++ (Unit.cpp:2155-2156).
	if s.server != nil && s.player != nil {
		s.server.flagTargetAttackedContestedPvP(s.playerGUID, target.GUID, s.player.Map, s.player.InstanceID)
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141-2142): AtTargetAttacked then
	// RemoveAurasWithInterruptFlags(AURA_INTERRUPT_FLAG_MELEE_ATTACK) fires
	// at the top of every swing, ahead of the next-swing-spell slot.
	s.removeAurasWithInterruptFlags(auraInterruptFlagMeleeAttack)
	// Unit::AttackerStateUpdate (Unit.cpp:2151-2152): "melee attack spell cast
	// at main hand attack only - no normal melee dmg dealt" — a queued
	// on-next-swing spell (CURRENT_MELEE_SPELL slot) fires in place of the
	// normal main-hand swing damage. Off-hand swings never consume it, and
	// neither do extra attacks (HandleProcExtraAttackFor passes
	// extra=true, Unit.cpp:2180-2187) — the slot stays queued for the next
	// regular swing.
	if attType == protocol.BaseAttack && !extraAttack {
		if q := s.takeNextSwingSpell(); q != nil {
			s.finishNextSwingCast(ctx, q)
			return
		}
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2155-2156): "attack can be
	// redirected to another target" — the ADD_CASTER_HIT_TRIGGER (111)
	// magnet leg runs before the damage calc, after the on-next-swing
	// spell slot is consumed (a queued spell fires in place of the swing
	// with no redirect).
	if redirectGUID, ok := s.meleeHitRedirectGUID(ctx, target.GUID); ok {
		if redirected, ok := s.getCombatTarget(ctx, redirectGUID); ok && redirected.Health > 0 {
			target = redirected
		}
	}
	now := time.Now()
	var minDmg, maxDmg float32
	var attTime uint32

	if attType == protocol.OffAttack {
		s.lastOffhandSwing = now
		minDmg = s.player.MinOffhandDamage
		maxDmg = s.player.MaxOffhandDamage
		attTime = s.player.OffhandAttackTime
	} else {
		s.lastSwing = now
		minDmg = s.player.MinDamage
		maxDmg = s.player.MaxDamage
		attTime = s.player.AttackTime
	}

	// Unit::CalculateMeleeDamage's second component (Unit.cpp:1227-1260):
	// only players roll one (i > 0 breaks for creatures), and only the
	// weapon's Damage[1] row feeds it — raw proto damage, no AP or
	// flat/pct folds (Player::CalculateMinMaxDamage, StatSystem.cpp:517-530).
	// UpdateDamagePhysical sums both rows into MINDAMAGE/MAXDAMAGE
	// (StatSystem.cpp:62-92), so the component-0 range below subtracts
	// the raw second range back out; the school (Player.cpp:7832-7838:
	// 1 << Damage[damageIndex].DamageType) decides its armor/resist/
	// absorb treatment downstream. No 0.5 off-hand halving on the second
	// component: its CalculateMinMaxDamage arm ignores mods entirely.
	secondMin, secondMax := float32(0), float32(0)
	secondSchool := uint32(spellSchoolMaskNormal)
	primarySchool := s.player.MainhandDamageSchool
	if attType == protocol.OffAttack {
		secondMin, secondMax, secondSchool = s.player.MinOffhandSecondDamage, s.player.MaxOffhandSecondDamage, s.player.OffhandSecondDamageSchool
		primarySchool = s.player.OffhandDamageSchool
	} else {
		secondMin, secondMax, secondSchool = s.player.MinSecondDamage, s.player.MaxSecondDamage, s.player.SecondDamageSchool
	}
	if secondSchool == 0 {
		secondSchool = spellSchoolMaskNormal
	}
	if primarySchool == 0 {
		primarySchool = spellSchoolMaskNormal
	}
	// MeleeDamageBonusTaken keys its 14/87 arms on
	// attacker->GetMeleeDamageSchoolMask() with default args
	// (Unit.cpp:8162/8176): the MAINHAND primary school, even for
	// off-hand components; only the 269 clawback reads the
	// component school.
	mainhandSchool := s.player.MainhandDamageSchool
	if mainhandSchool == 0 {
		mainhandSchool = spellSchoolMaskNormal
	}
	if secondMax > 0 && maxDmg > secondMax {
		minDmg -= secondMin
		maxDmg -= secondMax
		if minDmg < 0 {
			minDmg = 0
		}
	}

	damage := uint32(20 + int(s.player.Level)*5)
	// absorbedDmg carries the pre-absorb portion for the rage-from-damage
	// legs (Unit.cpp:789-924): the dealt leg uses post-absorb damage while the
	// received leg adds the absorbed amount back. absorbed/absorbed2 are the
	// per-component absorbed amounts for the attacker-state-update packet
	// (Unit::SendAttackStateUpdate, Unit.cpp:5442-5500).
	absorbedDmg := uint32(0)
	var absorbed, absorbed2 uint32
	// Unit::CalculateDamage (Unit.cpp:2377-2383): urand over [min, max]
	// with min == max returning min — the roll runs on an equal range
	// too, so the condition is >=, not >. A 0/0 row (a disarmed
	// off-hand/ranged weapon, StatSystem.cpp:571-580) rolls 0 with no AP
	// leg — the disarm arm returns before the AP fold — so the AP term
	// below is gated on a non-zero range.
	if maxDmg >= minDmg {
		attSpeed := float64(attTime) / 1000.0
		if attSpeed <= 0 {
			attSpeed = 2.0
		}
		// Unit::CalculateMinMaxDamage (StatSystem.cpp:549-552): the AP leg
		// is GetTotalAttackPowerValue(attType)/14 * attackPowerMod, where
		// attackPowerMod = max(GetAPMultiplier, 0.25) (Unit.cpp:11034). The
		// live aura folds (99/166/268) ride totalAttackPowerValue — the
		// plain AttackPower field misses every aura-driven AP change.
		if attSpeed < 0.25 {
			attSpeed = 0.25
		}
		apBonus := 0.0
		if minDmg > 0 || maxDmg > 0 {
			apBonus = (float64(s.totalAttackPowerValue(false)) * attSpeed) / 14.0
		}
		variance := float64(maxDmg - minDmg)
		baseDmg := float64(minDmg)
		if variance > 0 {
			baseDmg += rand.Float64() * variance
		}
		damage = uint32(baseDmg + apBonus)
		// Unit::CalculateMinMaxDamage (StatSystem.cpp:553-556) with the
		// aura legs Unit::UpdateDamageDoneMods / UpdateDamagePctDoneMods
		// (Unit.cpp:9334-9416): ((weapon + AP/14) * basePct + flat13) *
		// pct79 (* pct122 offhand, and the UNIT_MOD_DAMAGE_OFFHAND 0.5
		// from Unit.cpp:353 rides the same TOTAL_PCT). Go models no damage
		// BASE_PCT (always 1.0 in C++ too — nothing writes it), so it drops
		// out. The flat and pct folds are per attack type with the
		// CheckAttackFitToAuraRequirement weapon-fit gate.
		// Unit::CalculateMeleeDamage (Unit.cpp:1236-1237) then runs
		// MeleeDamageBonusDone / MeleeDamageBonusTaken on the (offhand-halved)
		// weapon base: Done's APbonus/creature flat lands after the halving
		// and before the versus product (Unit.cpp:8061-8068), then Taken's
		// flat/pct arms (Unit.cpp:8154-8271).
		// CalculateMeleeDamage (Unit.cpp:1231-1237): addPctMods is the
		// component school's NORMAL bit — an elemental primary drops
		// the TOTAL_PCT fold (79 NORMAL + 122 + the 0.5 off-hand
		// factor, StatSystem.cpp:556) and takes MeleeDamageBonusDone's
		// 79 max-leg instead; the flat 13/enchant TOTAL_VALUE rides
		// either way.
		pct := 1.0
		if primarySchool&spellSchoolMaskNormal != 0 {
			pct = s.meleeDamageDonePctMod(ctx, attType)
			if attType == protocol.OffAttack {
				pct *= 0.5
			}
		}
		done := (float64(damage) + float64(s.meleeDamageDoneFlat(ctx, attType)) + s.meleeEnchantDamageFlat(ctx, attType)) * pct
		if done < 0 {
			done = 0
		}
		damage = s.meleeDamageBonusDonePlayer(ctx, nil, uint32(done), attType, primarySchool, target.GUID, target)
		damage, _ = s.meleeWeaponDamageTaken(ctx, damage, primarySchool, mainhandSchool, target.GUID, target, false, true)
	}

	// Apply target armor damage reduction
	armor := float64(target.Armor)
	if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
		armor = s.server.liveCreatureArmor(creatureAuraKeyForTarget(target), tm, float64(target.Armor))
	}
	if armor < 0 {
		armor = 0
	}
	if armor > 0 && primarySchool&spellSchoolMaskNormal != 0 {
		// The 123/269 ignore-resist arms run ahead of the ArP leg on the
		// auto-swing path (Unit.cpp:1632-1650, null spellInfo).
		// IsDamageReducedByArmor (Unit.cpp:1618-1622): elemental
		// primaries skip armor entirely.
		armor = s.ignoreTargetResistArmorSwing(armor)
		damage = calcArmorReducedDamage(armor, s.player.Level, target.Level, damage, s.getArmorPenPct(ctx, attType))
	}
	// No floor to 1: Unit::CalcArmorReducedDamage can return 0
	// (Unit.cpp:1627+), and DealMeleeDamage then skips DealDamage
	// (Unit.cpp:1513-1515) — an armor-zeroed swing deals nothing, taps
	// via AtTargetAttacked, and fires no damage legs.

	// Second weapon-damage component (Unit.cpp:1227-1260): a raw proto
	// roll only — no AP, no flat/pct folds — then MeleeDamageBonusDone /
	// Taken with its own school and armor only when the school is
	// physical (IsDamageReducedByArmor, Unit.cpp:1618-1622). The
	// versus legs are school-independent and ride along; the 0.5
	// off-hand penalty stays out (see above).
	damage2 := uint32(0)
	// C++ rolls urand(min,max) (Unit.cpp:1234): a fixed min==max second
	// row still produces the component.
	if secondMax >= secondMin && secondMax > 0 && secondMin >= 0 {
		raw2 := float64(secondMin)
		if variance := float64(secondMax - secondMin); variance > 0 {
			raw2 += rand.Float64() * variance
		}
		// damageIndex != 0 is raw proto only (StatSystem.cpp:520-530):
		// no flat 13, no pct 79 fold — MeleeDamageBonusDone's own legs
		// (59/AP flat duplicated per component, 79 max-leg iff the
		// second school is non-NORMAL, 168/303) are the whole fold.
		damage2 = s.meleeDamageBonusDonePlayer(ctx, nil, uint32(raw2), attType, secondSchool, target.GUID, target)
		// The 14/87 taken arms filter by the attacker's MAINHAND
		// primary school (Unit.cpp:8162/8176) — only the 269
		// clawback reads the component school.
		damage2, _ = s.meleeWeaponDamageTaken(ctx, damage2, secondSchool, mainhandSchool, target.GUID, target, false, true)
		if secondSchool&spellSchoolMaskNormal != 0 && armor > 0 {
			damage2 = calcArmorReducedDamage(armor, s.player.Level, target.Level, damage2, s.getArmorPenPct(ctx, attType))
		}
	}

	isPlayerVictim := s.server != nil && s.server.findSessionByGUID(target.GUID) != nil
	// Unit::RollMeleeOutcomeAgainst (Unit.cpp:2276-2279): pets can never be
	// glancing victims — Go pet motions carry OwnerGUID.
	isPetVictim := false
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
			isPetVictim = tm.OwnerGUID != 0
		}
	}
	outcome := protocol.MeleeHitNormal
	hitInfo := protocol.HitInfoAffectsVictim
	targetState := protocol.VictimStateHit

	isDualWielding := s.haveOffhandWeapon()
	canBlock := false
	// Creature victims parry at any level (Unit::GetUnitParryChance, Unit.cpp:2722-2728,
	// has no level gate); the front-arc, NO_PARRY-flag and totem arms below clear it.
	canParry := true
	canDodge := true
	var critReductionBP int32
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the victim-side
	// crit-taken arms. victimFlatCritTakenBP carries the pre-resilience
	// SPELL_AURA_MOD_ATTACKER_MELEE/RANGED_CRIT_CHANCE (187/188) total plus the
	// caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) total;
	// victimSpellWeaponCritBP carries the post-resilience
	// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197) total.
	var victimFlatCritTakenBP, victimSpellWeaponCritBP int32
	victimDodgeBP := int32(-1)
	// The attacker's melee crit bonus (GetUnitCriticalChanceDone's player arm,
	// Unit.cpp:2823-2834) folds into the resilience base below: C++ applies
	// ApplyResilience to critDone + the 187/308 flats (Unit.cpp:2871).
	// The done chance is the stored PLAYER_*_CRIT_PERCENTAGE field, not
	// agility+rating alone — the field also carries the Gt base and the
	// 52/290 flat auras.
	critBonusBP := s.storedCritBonusBP(attType)
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance read the victim's
	// PLAYER_PARRY_PERCENTAGE / PLAYER_BLOCK_PERCENTAGE (Unit.cpp:2712/2788);
	// -1 keeps the legacy 5%-base fallback.
	victimParryBP := int32(-1)
	victimBlockBP := int32(-1)
	var vicSess *session
	var victimDefenseSkill, victimMissFromDefenseBP int32
	if isPlayerVictim && s.server != nil {
		vicSess = s.server.findSessionByGUID(target.GUID)
		if vicSess != nil && vicSess.player != nil {
			canBlock = vicSess.player.CanBlock && vicSess.player.Block > 0
			// Unit::GetUnitParryChance (Unit.cpp:2712-2716): a player
			// victim parries only with the learned skill — CanParry,
			// set by SPELL_EFFECT_PARRY (SpellEffects.cpp:4316) — and
			// without it neither the PLAYER_PARRY_PERCENTAGE arm nor
			// the skill arm fires. The creature twin gates the same
			// way (creaturemotion.go:10126); creature victims parry at
			// any level, so the gate is player-victim only. Level 0 is
			// an unloaded record and keeps the legacy allow.
			if vicSess.player.Level != 0 && !vicSess.player.CanParry {
				canParry = false
			}
			// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2861-2875): the
			// victim's SPELL_AURA_MOD_ATTACKER_MELEE_CRIT_CHANCE (187) total
			// and the caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER
			// (308) total join the resilience base; resilience reduces
			// critDone + those flats, and
			// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197)
			// applies after it.
			victimFlatCritTakenBP = int32(math.Round(float64(vicSess.playerAuraModifier(spellAuraModAttackerMeleeCritChance))*100)) +
				int32(math.Round(vicSess.victimCritChanceForCaster(s.playerGUID)*100))
			resilBaseBP := int32(500) + critBonusBP + victimFlatCritTakenBP
			vicSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
			critReductionBP = int32(500) + critBonusBP + victimFlatCritTakenBP - resilBaseBP
			victimSpellWeaponCritBP = int32(math.Round(float64(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)) * 100))
			// Gt-based dodge (Unit::GetUnitDodgeChance reads the victim's
			// PLAYER_DODGE_PERCENTAGE, Unit.cpp:2667).
			victimDodgeBP = int32(math.Round(float64(vicSess.player.DodgePercentage) * 100))
			victimParryBP = int32(math.Round(float64(vicSess.player.ParryPercentage) * 100))
			victimBlockBP = int32(math.Round(float64(vicSess.player.BlockPercentage) * 100))
			// Unit::GetDefenseSkillValue (Unit.cpp:2638): PvP reads the
			// victim's MAX defense skill; the miss term reads
			// GetMissPercentageFromDefense (StatSystem.cpp:729).
			victimDefenseSkill = int32(vicSess.defenseSkillValue(true))
			victimMissFromDefenseBP = vicSess.missPercentageFromDefenseBP()
		}
	}

	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance (Unit.cpp:2708/2777):
	// the victim's own SPELL_AURA_MOD_PARRY_PERCENT (47) /
	// SPELL_AURA_MOD_BLOCK_PERCENT (51) totals add to the 5% base. A player
	// victim's fold is read here; the creature-victim fold lands below, once
	// the front-arc resolution is known.
	var victimParryBonusBP, victimBlockBonusBP, victimDodgeBonusBP int32
	if isPlayerVictim && vicSess != nil {
		victimParryBonusBP = vicSess.totalAuraModifier(spellAuraModParryPercent) * 100
		victimBlockBonusBP = vicSess.totalAuraModifier(spellAuraModBlockPercent) * 100
	}

	// Positional defense checks (TrinityCore Unit::RollMeleeOutcomeAgainst):
	// A defender can only parry or block attacks from within their front 180° arc (M_PI).
	// Player victims cannot dodge attacks from behind. (NPCs can dodge from behind).
	// SPELL_AURA_IGNORE_HIT_DIRECTION (288) exempts the victim from the
	// behind-arc kill (Unit.cpp:2213: canParryOrBlock carries the HasAuraType
	// arm; player-victim dodge from behind rides canParryOrBlock).
	attackerInFront := hasInArc(target.Orientation, target.X, target.Y, s.player.X, s.player.Y, math.Pi)
	ignoreHitDirection := false
	if isPlayerVictim && vicSess != nil {
		ignoreHitDirection = vicSess.hasAuraType(spellAuraIgnoreHitDirection)
	} else if !isPlayerVictim && s.server != nil && s.player != nil {
		key := creatureAuraKeyForPlayer(*s.player, target.GUID)
		s.server.auraMu.Lock()
		for _, aura := range s.server.activeCreatureAuras[key] {
			if aura != nil && !aura.Stopped && aura.AuraType == spellAuraIgnoreHitDirection {
				ignoreHitDirection = true
				break
			}
		}
		s.server.auraMu.Unlock()
	}
	if !attackerInFront && !ignoreHitDirection {
		canBlock = false
		canParry = false
		if isPlayerVictim {
			canDodge = false
		}
	}

	// Creature victims parry (5% base + 47) and block (5% base + 51) when the
	// attacker is in the front arc (Unit::RollMeleeOutcomeAgainst,
	// Unit.cpp:2213-2232) — unless the template carries
	// CREATURE_FLAG_EXTRA_NO_PARRY (0x4) / NO_BLOCK (0x10). Totems never
	// avoid. The behind-arc kill above already handled the arc leg for parry.
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && !s.server.isTotemGUID(target.GUID) {
			victimKey := creatureAuraKeyForTarget(target)
			if tm.FlagsExtra&0x00000004 != 0 {
				canParry = false
			} else {
				victimParryBonusBP = s.server.creatureAuraTypeSum(victimKey, spellAuraModParryPercent)*100 + s.server.creatureParryBonusBP(tm)
			}
			// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the
			// victim's SPELL_AURA_MOD_ATTACKER_MELEE_CRIT_CHANCE (187) total
			// and caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308)
			// total are pre-resilience; SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197)
			// applies after resilience. Unit::ApplyResilience
			// (Unit.cpp:12342-12350) no-ops for a creature victim without
			// a player owner, but a player-owned pet victim takes the
			// owner's crit-chance reduction.
			victimFlatCritTakenBP = creatureAuraModifierSum(s.server, victimKey, spellAuraModAttackerMeleeCritChance)*100 +
				int32(math.Round(creatureVictimCritChanceForCaster(s.server, victimKey, s.playerGUID)*100))
			victimSpellWeaponCritBP = creatureAuraModifierSum(s.server, victimKey, spellAuraModAttackerSpellAndWeaponCritChance) * 100
			if tm.OwnerGUID != 0 && s.server.creatureVictimTakesResilience(tm) {
				if ownerSess := s.server.ownerPlayerSessionOfMotion(tm); ownerSess != nil {
					resilBaseBP := int32(500) + critBonusBP + victimFlatCritTakenBP
					ownerSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
					critReductionBP = int32(500) + critBonusBP + victimFlatCritTakenBP - resilBaseBP
				}
			}
			// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the victim's
			// SPELL_AURA_MOD_DODGE_PERCENT (49) total adds to the 5% base for
			// creature victims (totems gated above, like the parry arm).
			victimDodgeBonusBP = s.server.creatureAuraTypeSum(victimKey, spellAuraModDodgePercent)*100 + s.server.creatureDodgeBonusBP(tm)
			if (attackerInFront || ignoreHitDirection) && tm.FlagsExtra&0x00000010 == 0 {
				canBlock = true
				victimBlockBonusBP = s.server.creatureAuraTypeSum(victimKey, spellAuraModBlockPercent) * 100
				// GetUnitBlockChance's npcbot arm (Unit.cpp:2803-2804)
				// replaces the 5% base with the bot block stat (0 for
				// non-blocking classes, spellbreaker +90); the aura-51
				// and skill arms still add (Unit.cpp:2805-2817).
				victimBlockBonusBP += s.server.creatureBlockBonusBP(tm)
			}
			// Creature::CanParry/CanDodge npcbot gates (Creature.cpp
			// :3656/:3661): GetUnitParryChance/GetUnitDodgeChance
			// return 0 outright for a bot that cannot parry/dodge
			// (Unit.cpp:2678-2680, 2738-2740), and a bot victim
			// attacked from behind cannot dodge at all — player
			// rules (Unit.cpp:2225-2227).
			if !s.server.creatureCanParry(tm) {
				canParry = false
			}
			if !s.server.creatureCanDodge(tm) || (!attackerInFront && !ignoreHitDirection && tm.FlagsExtra&creatureFlagExtraNPCBot != 0) {
				canDodge = false
			}
			// GetCreatureDefense (Creature.cpp:3716) via
			// GetDefenseSkillValue's bot arm (Unit.cpp:2650-2651):
			// the crit-taken skill arm (:2861) and crushing min-arm
			// (:2310) read it, and GetUnitMissChance's creature arm
			// (:2770-2771) adds (defense - level*5)*0.04% miss.
			// Non-bot creature defense is 5*level, so both terms
			// are exact there and lower bounds for bots.
			victimDefenseSkill = int32(s.server.creatureDefense(tm))
			victimMissFromDefenseBP = s.server.creatureDefenseMissBP(tm)
			// No glancing blows on NPCBots or their pets
			// (Unit.cpp:2273-2275, IsNPCBotOrPet).
			if tm.FlagsExtra&npcbotCreatureFlagMask != 0 {
				isPetVictim = true
			}
		}
	}
	// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the whole creature arm
	// is gated on !victim->IsTotem() — totems never dodge.
	if !isPlayerVictim && s.server != nil && s.server.isTotemGUID(target.GUID) {
		canDodge = false
		canParry = false
	}

	// A victim mid cast or CC'd (confused/stunned/fleeing) cannot
	// dodge/parry/block (Unit.cpp:2238-2242:
	// victim->IsNonMeleeSpellCast(false) || victim->HasUnitState(UNIT_STATE_CONTROLLED);
	// isNonMeleeSpellCast is the Go analog of the cast half — cast-bar,
	// channeled, and autorepeat (Unit.cpp:3207-3208) — and the
	// CONTROLLED half bridges via the 5/7/12 aura twin (victimIsControlled).
	// Creature victims bridge the cast half via motion.CastingUntil.
	if isPlayerVictim && vicSess != nil && (vicSess.isNonMeleeSpellCast() || victimIsControlled(s.server, true, vicSess, target)) {
		canDodge = false
		canParry = false
		canBlock = false
	}
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && (time.Now().Before(tm.CastingUntil) || victimIsControlled(s.server, false, nil, target)) {
			canDodge = false
			canParry = false
			canBlock = false
		}
	}

	if s.player.Level > 0 {
		hitBonusBP := int32(math.Round(s.getMeleeHitPct() * 100))
		expertiseBP := int32(math.Round(s.getExpertiseDodgeParryReductionPct(ctx, attType) * 100))
		// SPELL_AURA_MOD_HIT_CHANCE (54) on the attacker and
		// SPELL_AURA_MOD_ATTACKER_MELEE_HIT_CHANCE (184) on the victim fold
		// into the miss roll at percent scale (Unit::MeleeSpellMissChance,
		// Unit.cpp:12425).
		hitBonusBP += s.totalAuraModifier(spellAuraModHitChance) * 100
		hitBonusBP += victimAttackerHitChanceBP(s, target.GUID, isPlayerVictim, spellAuraModAttackerMeleeHitChance)
		// The attacker's SPELL_AURA_MOD_COMBAT_RESULT_CHANCE (248) dodge
		// reduction (Unit.cpp:2694-2695) and the ungated
		// SPELL_AURA_MOD_ENEMY_DODGE (251) aura sum (Unit.cpp:2697-2698) —
		// the same arms meleeSpellHitResult carries for melee spells.
		dodgeReductionBP := (s.totalAuraModifierByMiscValue(spellAuraModCombatResultChance, victimStateDodge) + s.totalAuraModifier(spellAuraModEnemyDodge)) * 100
		// Unit::RollMeleeOutcomeAgainst's sitting-victim arm (Unit.cpp:2246-2247):
		// a non-standing player victim always takes a crit when the attacker
		// has nonzero crit chance. player.StandState is the Go analog of
		// UNIT_FIELD_BYTES_1 stand state (0 = stand).
		victimSitting := isPlayerVictim && vicSess != nil && vicSess.player != nil && !unitIsStandState(vicSess.player.StandState)
		// Unit::GetWeaponSkillValue (Unit.cpp:2907): the attacker's weapon
		// skill for the roll's skill-diff arms; PvP reads the max skill
		// when the victim is a player or a player-controlled creature.
		targetControlledByPlayer := isPlayerVictim
		if !targetControlledByPlayer && s.server != nil {
			if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
				targetControlledByPlayer = creatureIsPlayerControlled(tm)
			}
		}
		outcome, hitInfo, targetState = rollMeleeOutcome(s.player.Level, target.Level, true, isPlayerVictim, isPetVictim, false, true, victimSitting, isDualWielding, canBlock, canParry, canDodge, critReductionBP, hitBonusBP, critBonusBP, expertiseBP, victimDodgeBP, dodgeReductionBP, expertiseBP, victimParryBonusBP, victimBlockBonusBP, victimParryBP, victimBlockBP, victimDodgeBonusBP, victimFlatCritTakenBP, victimSpellWeaponCritBP, 0, victimDefenseSkill, victimMissFromDefenseBP, s.weaponSkillValue(ctx, attType, targetControlledByPlayer))
	}
	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			// Unit::CalculateMeleeDamage (Unit.cpp:1209-1223): IS_IMMUNE
			// needs immunity to BOTH component schools (immunedMask ==
			// (1<<0)|(1<<1)) — physical-only immunity with an elemental
			// second row still lets that component through.
			if vicSess.isImmuneToDamage(primarySchool) && vicSess.isImmuneToDamage(secondSchool) {
				outcome = protocol.MeleeHitImmune
				// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the
				// immune arm sets HITINFO_NORMALSWING (0), not MISS.
				hitInfo = protocol.HitInfoNormalSwing
				targetState = protocol.VictimStateIsImmune
			}
		}
	} else if !isPlayerVictim && s.server != nil {
		// Unit::CalculateMeleeDamage (Unit.cpp:1209-1223): the immune check
		// runs on any victim ahead of the outcome roll — IS_IMMUNE needs
		// immunity to both component schools (see above), ahead of the
		// evade leg below.
		if creatureImmuneToDamage(s.server, creatureAuraKeyForTarget(target), primarySchool) && creatureImmuneToDamage(s.server, creatureAuraKeyForTarget(target), secondSchool) {
			outcome = protocol.MeleeHitImmune
			// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the
			// immune arm sets HITINFO_NORMALSWING (0), not MISS.
			hitInfo = protocol.HitInfoNormalSwing
			targetState = protocol.VictimStateIsImmune
		} else if s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, target.GUID) {
			outcome = protocol.MeleeHitEvade
			// Unit::CalculateMeleeDamage (Unit.cpp:1272-1277): the evade
			// arm sets HITINFO_MISS | HITINFO_SWINGNOHITSOUND.
			hitInfo = protocol.HitInfoMiss | protocol.HitInfoSwingNoHitSound
			targetState = protocol.VictimStateEvades
		}
	}
	// Per-component immunity (Unit.cpp:1209-1223): a victim immune to the
	// second component's school alone zeroes that component, not the swing;
	// both-immune is already the IS_IMMUNE outcome above.
	if damage2 > 0 && secondSchool != spellSchoolMaskNormal && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			if vicSess.isImmuneToDamage(secondSchool) {
				damage2 = 0
			}
		} else if creatureImmuneToDamage(s.server, creatureAuraKeyForTarget(target), secondSchool) {
			damage2 = 0
		}
	}
	// The mirror arm: a victim immune to the primary school alone
	// zeroes the primary component only — the second component still lands.
	if damage > 0 && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			if vicSess.isImmuneToDamage(primarySchool) {
				damage = 0
			}
		} else if creatureImmuneToDamage(s.server, creatureAuraKeyForTarget(target), primarySchool) {
			damage = 0
		}
	}
	if attType == protocol.OffAttack {
		hitInfo |= protocol.HitInfoOffHand
	}
	blocked := uint32(0)

	switch outcome {
	case protocol.MeleeHitMiss, protocol.MeleeHitDodge, protocol.MeleeHitParry, protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		damage = 0
		damage2 = 0
	case protocol.MeleeHitBlock:
		// Unit::CalculateMeleeDamage MELEE_HIT_BLOCK arm (Unit.cpp:1340-1376):
		// one shield-block value, doubled on a block crit (rolled once),
		// consumed component by component, comp0 first; a full block zeroes
		// damage and reports VICTIMSTATE_BLOCKS only when both components
		// are consumed.
		blockValue, critChance := s.swingBlockValue(target, isPlayerVictim)
		if critChance > 0 && rand.IntN(100) < int(critChance) {
			blockValue += blockValue
		}
		blocked = min(blockValue, damage)
		damage -= blocked
		if remaining := blockValue - blocked; remaining > 0 && damage2 > 0 {
			blocked2 := min(remaining, damage2)
			blocked += blocked2
			damage2 -= blocked2
		}
		if damage == 0 && damage2 == 0 {
			targetState = protocol.VictimStateBlocks
		}
	case protocol.MeleeHitCrit:
		damage *= 2
		// Unit::CalculateMeleeDamage crit leg (Unit.cpp:1302-1319): the
		// 203/204 + 163 + 169 arms AddPct after the doubling, ahead of the
		// resilience reduction below. The x2 and the bonus run per
		// component, the 163 fold on each component's school.
		damage = s.meleeCritDamageBonusForSchool(ctx, damage, target.GUID, target, false, primarySchool)
		damage2 *= 2
		damage2 = s.meleeCritDamageBonusForSchool(ctx, damage2, target.GUID, target, false, secondSchool)
	case protocol.MeleeHitGlancing:
		// Unit::CalculateMeleeDamage glancing leg (Unit.cpp:1377-1397).
		damage = glancingReducedDamage(damage, s.player.Level, target.Level)
		damage2 = glancingReducedDamage(damage2, s.player.Level, target.Level)
	case protocol.MeleeHitCrushing:
		damage = uint32(float64(damage) * 1.5)
		damage2 = uint32(float64(damage2) * 1.5)
	}

	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			vicSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
			if damage2 > 0 {
				vicSess.applyResilienceToDamage(true, &damage2, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
			}
			if damage > 0 || damage2 > 0 {
				// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): the attacker's
				// MOD_TARGET_ABSORB_SCHOOL (194) pct of damage bypasses absorbs.
				// The absorb runs per component on its own school
				// (Unit.cpp:1435-1452); the HitInfo merge (Unit.cpp:1455-1470)
				// reports FULL only when comp0 is fully absorbed and comp1
				// is not partially absorbed, PARTIAL when comp0 is partial —
				// the comp1 flags drop entirely in that last case.
				absorbFull0, absorbPart0, absorbFull1, absorbPart1 := false, false, false, false
				if damage > 0 {
					bypass := absorbIgnoreBypass(damage, s.absorbIgnorePct(primarySchool))
					var remaining uint32
					absorbed, remaining = vicSess.applyAbsorptionShields(damage-bypass, uint8(primarySchool))
					absorbedDmg = absorbed
					damage = remaining + bypass
					absorbFull0 = remaining == 0 && absorbed > 0 && bypass == 0
					absorbPart0 = absorbed > 0 && !absorbFull0
				}
				if damage2 > 0 {
					bypass2 := absorbIgnoreBypass(damage2, s.absorbIgnorePct(secondSchool))
					var remaining2 uint32
					absorbed2, remaining2 = vicSess.applyAbsorptionShields(damage2-bypass2, uint8(secondSchool))
					absorbedDmg += absorbed2
					damage2 = remaining2 + bypass2
					absorbFull1 = remaining2 == 0 && absorbed2 > 0 && bypass2 == 0
					absorbPart1 = absorbed2 > 0 && !absorbFull1
				}
				if absorbFull0 {
					if absorbPart1 {
						hitInfo |= protocol.HitInfoPartialAbsorb
					} else {
						hitInfo |= protocol.HitInfoFullAbsorb
					}
				} else if absorbPart0 {
					hitInfo |= protocol.HitInfoPartialAbsorb
				}
			}
		}
	} else if !isPlayerVictim && s.server != nil && (damage > 0 || damage2 > 0) {
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim
		// owned by a player takes the owner's damage resilience ahead of
		// absorbs, same as the player-victim arm above; a non-player
		// vehicle victim takes none.
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && s.server.creatureVictimTakesResilience(tm) {
			if ownerSess := s.server.ownerPlayerSessionOfMotion(tm); ownerSess != nil {
				ownerSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
				if damage2 > 0 {
					ownerSess.applyResilienceToDamage(true, &damage2, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
				}
			}
		}
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): the attacker's
		// MOD_TARGET_ABSORB_SCHOOL (194) pct of damage bypasses absorbs.
		// Per-component absorb on each component's school, same HitInfo
		// merge as the player-victim arm above (Unit.cpp:1455-1470).
		absorbFull0, absorbPart0, absorbFull1, absorbPart1 := false, false, false, false
		if damage > 0 {
			bypass := absorbIgnoreBypass(damage, s.absorbIgnorePct(primarySchool))
			var remaining uint32
			absorbed, remaining = s.server.applyCreatureAbsorptionShields(creatureAuraKeyForTarget(target), damage-bypass, uint8(primarySchool))
			damage = remaining + bypass
			absorbFull0 = remaining == 0 && absorbed > 0 && bypass == 0
			absorbPart0 = absorbed > 0 && !absorbFull0
		}
		if damage2 > 0 {
			bypass2 := absorbIgnoreBypass(damage2, s.absorbIgnorePct(secondSchool))
			var remaining2 uint32
			absorbed2, remaining2 = s.server.applyCreatureAbsorptionShields(creatureAuraKeyForTarget(target), damage2-bypass2, uint8(secondSchool))
			damage2 = remaining2 + bypass2
			absorbFull1 = remaining2 == 0 && absorbed2 > 0 && bypass2 == 0
			absorbPart1 = absorbed2 > 0 && !absorbFull1
		}
		if absorbFull0 {
			if absorbPart1 {
				hitInfo |= protocol.HitInfoPartialAbsorb
			} else {
				hitInfo |= protocol.HitInfoFullAbsorb
			}
		} else if absorbPart0 {
			hitInfo |= protocol.HitInfoPartialAbsorb
		}
	}

	// Unit::DealDamageMods (Unit.cpp:686-694): a victim in flight (or
	// dead, or evading) takes no melee damage — Mods zeroes the damage
	// and folds it into absorb per component, ahead of the attack-state
	// update. DealMeleeDamage then returns early (Unit.cpp:1471-1478),
	// so no parry haste, no damage legs and no rage — but the ASU is
	// still sent and ProcSkillsAndAuras still runs (Unit.cpp:2164-2169).
	victimInFlight := isPlayerVictim && vicSess != nil && vicSess.inFlight
	if victimInFlight {
		absorbed += damage
		absorbed2 += damage2
		absorbedDmg += damage + damage2
		damage, damage2 = 0, 0
	}

	// Unit::DealMeleeDamage (Unit.cpp:1513-1523): the two components are
	// dealt separately per school, but every downstream leg (rage, overkill,
	// the ASU packet, procs, DealDamage) reads the summed total.
	damage += damage2

	// Unit::DealDamage (Unit.cpp:789-813): rage from damage dealt — direct
	// weapon damage only, attacker POWER_RAGE, attacker != victim. Ranged
	// attacks never grant it (Unit.cpp:806-807, RANGED_ATTACK breaks with no
	// RewardRage). weaponSpeedHitFactor = attackTime/1000 * 3.5 (main) or 1.75
	// (offhand), doubled on crit. Miss/dodge/parry outcomes grant nothing
	// (C++ never reaches DealDamage for them); a fully absorbed hit still
	// grants the factor leg, matching C++ (the leg is not damage-gated).
	switch outcome {
	case protocol.MeleeHitNormal, protocol.MeleeHitCrit, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing, protocol.MeleeHitBlock:
		// Unit::DealDamage (Unit.cpp:695, 789-813): rage_damage =
		// damage + absorbed, per component — the dealt leg reads the
		// summed post-absorb damage plus the absorbed total. The leg
		// is skipped entirely when neither is present: C++ never
		// reaches DealDamage for a swing with no damage, absorb or
		// resist (Unit.cpp:1513-1515), so an armor-zeroed hit grants
		// no factor rage — and an in-flight victim grants none either,
		// since DealMeleeDamage returns before DealDamage (Unit.cpp:1471).
		if playerPowerType(s.player) == powerRage && damage+absorbedDmg > 0 && !victimInFlight && !(vicSess != nil && vicSess.godCheatActive()) {
			factor := uint32(float32(attTime) / 1000.0 * 3.5)
			if attType == protocol.OffAttack {
				factor = uint32(float32(attTime) / 1000.0 * 1.75)
			}
			if outcome == protocol.MeleeHitCrit {
				factor *= 2
			}
			if pts := s.server.rewardRagePoints(uint32(s.player.Level), damage+absorbedDmg, factor, true, s.rageFromDamageDealtPct(), false); pts > 0 {
				s.adjustSpellPower(ctx, s.playerGUID, powerRage, int64(pts))
			}
		}
	}

	// Handle parry haste: if defender parried, haste defender's next attack!
	// Matching TrinityCore Unit.cpp:1480-1510: the 20%/60% bands come from
	// the pristine swing (GetAttackTime divides the scaled field by
	// m_modAttackSpeedPct, which ApplyAttackTimePercentMod scales
	// identically), while the remaining time is the live aura-scaled timer
	// (GetAttackTime*m). So bands stay pristine; only the remaining uses
	// the victim's hasted swing. An in-flight victim takes no parry haste
	// (DealMeleeDamage returns before the arm, Unit.cpp:1471-1478).
	if targetState == protocol.VictimStateParry && s.server != nil && !victimInFlight {
		if playerVictim := s.server.findSessionByGUID(target.GUID); playerVictim != nil && playerVictim.player != nil {
			vMainSpeed := time.Duration(playerVictim.player.AttackTime) * time.Millisecond
			if vMainSpeed <= 0 {
				vMainSpeed = 2 * time.Second
			}
			vSwing := playerVictim.getHastedMeleeSpeed(vMainSpeed, false)
			elapsed := now.Sub(playerVictim.lastSwing)
			if elapsed < vSwing {
				rem := vSwing - elapsed
				// Unit::DealMeleeDamage (Unit.cpp:1487-1498): a
				// dual-wielding victim hastens the OFF-hand timer
				// instead when its remaining time is shorter than the
				// base timer's (haveOffhandWeapon() && offtime <
				// basetime) — the bands read the off-hand attack
				// time, not the base time.
				offRem := time.Duration(-1)
				var vOffSpeed, vOffSwing time.Duration
				if playerVictim.haveOffhandWeapon() && !playerVictim.lastOffhandSwing.IsZero() {
					vOffSpeed = time.Duration(playerVictim.player.OffhandAttackTime) * time.Millisecond
					if vOffSpeed <= 0 {
						vOffSpeed = 2 * time.Second
					}
					vOffSwing = playerVictim.getHastedMeleeSpeed(vOffSpeed, true)
					if offElapsed := now.Sub(playerVictim.lastOffhandSwing); offElapsed < vOffSwing {
						offRem = vOffSwing - offElapsed
					}
				}
				if offRem >= 0 && offRem < rem {
					offHasted := calcParryHastedRemaining(offRem, vOffSpeed)
					playerVictim.lastOffhandSwing = now.Add(-(vOffSwing - offHasted))
				} else {
					hasted := calcParryHastedRemaining(rem, vMainSpeed)
					playerVictim.lastSwing = now.Add(-(vSwing - hasted))
				}
			}
		} else {
			s.server.motionMu.Lock()
			if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.GUID); motion != nil {
				if motion.FlagsExtra&creatureFlagExtraNoParryHasten == 0 {
					cSpeed := time.Duration(motion.AttackTime) * time.Millisecond
					if cSpeed <= 0 {
						cSpeed = 2 * time.Second
					}
					cSwing := time.Duration(float64(cSpeed) * s.server.creatureAttackTimeFactor(creatureAuraKeyForMotion(motion)))
					// Aura 9 scales BASE_ATTACK only (SpellAuraEffects.cpp:3980),
					// so the offhand remaining reads its own arm's interval.
					cOffSwing := time.Duration(float64(cSpeed) * s.server.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(motion), true))
					elapsed := now.Sub(motion.LastAttack)
					if elapsed < cSwing {
						rem := cSwing - elapsed
						// Unit::HandleParry (Unit.cpp:1484-1496) is either/or:
						// the OFF_ATTACK timer takes the haste only when its
						// remaining time is shorter than the base timer's
						// (haveOffhandWeapon() && offtime < basetime);
						// otherwise only the base timer is cut. An unseeded
						// offhand stamp falls through to the base arm — at
						// engage C++ holds offtime at base + 50%, longer than
						// basetime — and an expired offhand timer is a C++
						// no-op (0 remaining takes neither band).
						offRem := time.Duration(-1)
						if motion.canDualWield() && !motion.LastOffhandAttack.IsZero() {
							if offElapsed := now.Sub(motion.LastOffhandAttack); offElapsed < cOffSwing {
								offRem = cOffSwing - offElapsed
							}
						}
						if offRem >= 0 && offRem < rem {
							offHasted := calcParryHastedRemaining(offRem, cSpeed)
							motion.LastOffhandAttack = now.Add(-(cOffSwing - offHasted))
						} else {
							hasted := calcParryHastedRemaining(rem, cSpeed)
							motion.LastAttack = now.Add(-(cSwing - hasted))
						}
					}
				}
			}
			s.server.motionMu.Unlock()
		}
	}

	overkill := uint32(0)
	// Unit::SendAttackStateUpdate (Unit.cpp:5448-5449): overkill is the
	// full damage minus the target's health, clamped at 0 — with no
	// health>0 guard, so an already-dead target reports the full
	// damage as overkill.
	if damage >= target.Health {
		overkill = damage - target.Health
	}
	// Unit::SendAttackStateUpdate (Unit.cpp:5442-5500): the packet carries the
	// per-component post-absorb damage plus the absorb arrays — damage was
	// summed with damage2 above (DealMeleeDamage summed-total convention),
	// so the comp0 damage is the difference; resist is 0, the melee swing
	// path has no resist model (the CalcAbsorbResist resist leg is unported).
	asuPayload := protocol.BuildAttackerStateUpdateFull(s.playerGUID, target.GUID, []protocol.AttackerStateUpdateDamage{
		{SchoolMask: spellSchoolMaskNormal, Damage: damage - damage2, Absorb: absorbed},
		{SchoolMask: secondSchool, Damage: damage2, Absorb: absorbed2},
	}, overkill, hitInfo, targetState, blocked)
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE), asuPayload, true)
	if s.server != nil {
		// Unit::SendAttackStateUpdate (Unit.cpp): SendMessageToSet on the
		// attacker — the attacker's visibility set.
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE), asuPayload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}

	// Attacker enters combat on swing
	if s.player != nil && s.player.UnitFlags&unitFlagInCombat == 0 {
		markPlayerInCombat(ctx, s, target.GUID)
	}
	s.lastCombatTime = time.Now()

	// Trigger weapon enchantment and trinket procs on hit (TrinityCore Unit::ProcDamageAndSpellFor)
	s.procWeaponEnchantments(ctx, target, attType, outcome)
	s.procItemAndTrinketEffects(ctx, target, attType, outcome)
	s.procAuraTriggers(ctx, target, attType, outcome, hitInfo, targetState, blocked, damage)

	// Unit::ProcSkillsAndReactives (Unit.cpp:10280-10351): dodge/parry/block
	// avoidance arms the victim's reactive aura states (Revenge/Counterattack
	// usability), and a warrior's dodged swing banks the Overpower combo
	// point + 4000ms window.
	if vicSess != nil {
		vicSess.procReactiveVictimArms(outcome)
	}
	s.procReactiveAttackerArms(target.GUID, outcome)

	// Unit::ProcSkillsAndReactives skill arm (Unit.cpp:10260-10279): a
	// player swinging at a creature raises the weapon skill on a normal,
	// missed or fully-resisted swing.
	s.procMeleeSkillGain(ctx, target, attType, meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked))

	if s.server != nil {
		s.server.triggerPetDefensive(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, target.GUID, scripting.CreatureEventOnOwnerAttacked)
	}

	// If target is an online player (e.g. duel opponent or PvP)
	if s.server != nil {
		if playerSess := s.server.findSessionByGUID(target.GUID); playerSess != nil && playerSess.player != nil {
			// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD negates the damage
			// before the lethal / non-lethal legs (duel defeat included).
			// shieldGateDamage keeps the pre-god value: C++ DealMeleeDamage
			// gates the damage-shield block on damageInfo->Damages (post-
			// absorb, pre-god — the god early-return never zeroes Damages),
			// so a god-mode victim's shields still strike (Unit.cpp:1555).
			shieldGateDamage := damage
			damage = playerSess.negateGodModeDamage(damage)
			// Unit::DealDamage (Unit.cpp:815-819): rage from fully absorbed
			// damage — the god arm above returns before this leg in C++,
			// and so does DealMeleeDamage for an in-flight victim
			// (Unit.cpp:1471-1478): no DealDamage, no absorbed rage.
			if damage == 0 && absorbedDmg > 0 && !playerSess.godCheatActive() && !victimInFlight {
				playerSess.grantRageFromDamageTaken(ctx, absorbedDmg)
				// Unit::DealDamage (Unit.cpp:742-747): absorbed damage still
				// strips TAKE_DAMAGE-interrupt auras — the removal runs before
				// the !damage early-return.
				playerSess.procDamageAuras(false)
				// Unit::DealDamage (Unit.cpp:749-761): fully absorbed non-DoT
				// damage aborts ABORT_ON_DMG casts (attacker != victim holds —
				// melee vs another player).
				playerSess.interruptAbsorbedCast()
			}
			// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
			// creatures are signaled OwnerAttackedBy on any non-DoT damage
			// — DealDamage is reached when the swing carries damage or
			// absorb (pre-god: the god return at :735 runs after the
			// signal), but never for an in-flight victim (DealMeleeDamage
			// returns first, Unit.cpp:1471-1478).
			if s.server != nil && (shieldGateDamage > 0 || absorbedDmg > 0) && !victimInFlight {
				s.server.triggerPetDefensive(ctx, s.player.Map, s.player.InstanceID, target.GUID, s.playerGUID, scripting.CreatureEventOnOwnerAttackedAt)
			}
			if playerSess.player.UnitFlags&unitFlagInCombat == 0 {
				markPlayerInCombat(ctx, playerSess, s.playerGUID)
			}
			playerSess.lastCombatTime = time.Now()
			// Victim-side aura procs on the melee event (TrinityCore
			// Unit.cpp:1194-1198 — ProcVictim = PROC_FLAG_TAKEN_MELEE_AUTO_ATTACK),
			// before the victim-side damage application, mirroring C++ proc
			// ordering; the trigger spell targets the attacker.
			playerSess.procVictimAuraTriggers(ctx, s.playerGUID, outcome, hitInfo, targetState, blocked, damage)
			if damage > 0 {
				// Unit::CalcAbsorbResist (Unit.cpp:1977-2060):
				// SPELL_AURA_SPLIT_DAMAGE (81/153) redirects part of the
				// damage to the aura's caster. Runs inside DealDamage, ahead
				// of the health reduction below.
				damage = s.server.splitDamageToCaster(ctx, target.GUID, true, creatureAuraKey{}, s.playerGUID, damage, 1)
				// Unit::DealDamage (Unit.cpp:766-788):
				// SPELL_AURA_SHARE_DAMAGE_PCT copies CalculatePct(damage,
				// amount) to the aura's caster. Runs inside DealDamage, ahead
				// of the health reduction below.
				s.splitShareDamagePct(ctx, target.GUID, true, creatureAuraKey{}, s.playerGUID, damage, 1)
				// Unit::DealDamage (Unit.cpp:855-877): the arena damage score
				// and the killer achievement arms (DAMAGE_DONE capped at the
				// victim's pre-damage health — no overkill credit, and
				// HIGHEST_HIT_DEALT) fire on any player-attacker damage, plus
				// the victim-side HIGHEST_HIT_RECEIVED arm.
				s.server.updateArenaDamageScore(s, damage)
				s.server.addBGScore(s, func(score *bgPlayerScore) { score.DamageDone += damage }) // BattlegroundScore twin of the arena line above (Unit.cpp:855-877)
				victimHealth := playerSess.player.Health
				s.updateCriteria(criteriaTypeDamageDone, min(damage, victimHealth), 0, criteriaRef{player: playerSess})
				s.setAchievementCriteria(criteriaTypeHighestHitDealt, 0, damage)
				playerSess.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
				// Duel defeat (Unit.cpp:825-853, 957-973): any damage >=
				// health-1 on a duelist ends the duel — the clamped hit
				// leaves the loser at 1 HP.
				if duelDefeatOnDamage(playerSess, s.playerGUID, damage, victimHealth) {
					playerSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, victimHealth-1)
				} else if victimHealth > 0 && damage >= victimHealth {
					playerSess.player.Health = 0
					playerSess.sendPlayerUpdate()
					playerSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, victimHealth)
					s.server.creditHonorableKill(s, playerSess)
					// Unit::Kill (Unit.cpp:11341-11343): the attacker is a player.
					playerSess.killPlayer(ctx, s, true, true)
					// Eluna PLAYER_EVENT_ON_KILL_PLAYER (6): Unit::Kill tail
					// (Unit.cpp:11466-11480), attacker and victim players.
					s.server.firePVPKillHook(ctx, s, playerSess)
					// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): C++ Unit::Kill
					// pet arm — attacker is the player (player = attacker
					// itself), so only the attacker's live pet gets
					// KilledUnit(victim) (Unit.cpp:11324-11335).
					if pet := s.livePetMotion(); pet != nil {
						s.server.fireCreatureTargetDied(ctx, pet, playerSess.luaPlayer())
						// SmartAI::KilledUnit pet arm (Unit.cpp:11324-11335):
						// the attacker is the player, so only its live pet
						// takes KilledUnit(victim).
						s.server.smartKilledUnit(ctx, pet, playerSess.playerGUID)
					}
					_ = s.sendAttackStop(target.GUID, true)
					s.attackTarget = 0
				} else {
					playerSess.player.Health -= damage
					// Unit::DealDamage (Unit.cpp:915-924): rage from damage
					// received — damage + absorbed for the conversion.
					playerSess.grantRageFromDamageTaken(ctx, damage+absorbedDmg)
					// Unit::DealDamage (Unit.cpp:906-913, 925-931): random
					// durability loss — HIT TAKEN on the player victim and
					// HIT DONE on the player attacker, rolled independently.
					playerSess.rollDurabilityLossOnHit(ctx, damage)
					s.rollDurabilityLossOnHit(ctx, damage)
					playerSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, damage)
					playerSess.delayCurrentCast()
					playerSess.delayCurrentChannel()
					playerSess.procDamageAuras(true, damage)
					playerSess.sendPlayerUpdate()
				}
			}
			// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the victim's
			// SPELL_AURA_DAMAGE_SHIELD (15) effects strike the attacker
			// after a damaging melee hit. Gated on the pre-god post-absorb
			// damage (see shieldGateDamage above): C++ checks
			// Damages[0]+Damages[1] after DealDamage ran CalcAbsorbResist,
			// so a fully absorbed hit triggers nothing, but god-mode
			// negation does not stop the shields.
			if shieldGateDamage > 0 {
				s.server.applyDamageShieldRetaliation(ctx,
					damageShieldSide{sess: playerSess, isPlayer: true},
					damageShieldSide{sess: s, isPlayer: true},
					shieldGateDamage)
			}
			return
		}
	}

	if damage == 0 {
		// Unit::DealDamage (Unit.cpp:815-819): rage from fully
		// absorbed damage, creature victim arm (the player-victim
		// arm ran above).
		if !isPlayerVictim && absorbedDmg > 0 && s.server != nil {
			s.server.grantCreatureRageFromDamageTaken(creatureAuraKeyForTarget(target), uint32(target.Level), absorbedDmg)
		}
		if s.server != nil && (isPlayerVictim || !s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, target.GUID)) {
			s.server.triggerCreatureAggro(ctx, target.GUID, s.playerGUID, true)
			s.server.engageAttackedTargetOwner(ctx, target.GUID, s.playerGUID)
		}
		// Unit::AtTargetAttacked (Unit.cpp:2141, 8983-8990) taps on every
		// swing, ahead of the outcome roll — a missed, dodged, parried,
		// evaded or immune first swing still claims the loot rights.
		// (recordCreatureTap takes motionMu; the damage arms below hold
		// it already, this arm does not.)
		if !isPlayerVictim && s.server != nil {
			s.server.motionMu.Lock()
			if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.GUID); motion != nil {
				s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, 0, motion.Health, true)
			}
			s.server.motionMu.Unlock()
		}
		return
	}

	// Eluna CREATURE_EVENT_ON_DAMAGE_TAKEN (9): fires before damage apply;
	// handlers may rewrite damage via the second return (Unit::DealDamage,
	// Unit.cpp:697-702). The damage==0 arm above already returned,
	// matching C++ skipping DealDamage when damage, absorb and resist
	// are all zero (Unit.cpp:1513) and paying the absorbed-rage leg
	// (:815-819) when absorb alone carried the swing.
	if s.server != nil {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, target.GUID); motion != nil {
			damage = s.server.fireCreatureDamageTaken(ctx, motion, s.luaPlayer(), damage)
		}
	}

	// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
	if damage > 0 {
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060):
		// SPELL_AURA_SPLIT_DAMAGE (81/153) redirects part of the damage to
		// the aura's caster, ahead of the 300 share leg.
		damage = s.server.splitDamageToCaster(ctx, target.GUID, false, creatureAuraKeyForTarget(target), s.playerGUID, damage, 1)
		s.splitShareDamagePct(ctx, target.GUID, false, creatureAuraKeyForTarget(target), s.playerGUID, damage, 1)
	}

	// Unit::DealDamage (Unit.cpp:699-704): the AI hooks fire at the top of
	// DealDamage — ahead of the lethal leg — on every path, including killing
	// blows. Fired under motionMu: the hook arms mutate motion
	// state directly. The lethal leg decides on the post-hook damage against
	// the locked motion health (the pre-lock snapshot is stale once hooks
	// run); when the motion is gone the snapshot decides, as before.
	// The DAMAGED (32) / DAMAGED_TARGET (33) SmartAI fire runs here,
	// ahead of the lock — the actions take motionMu (smartDamagedPreLock).
	s.server.smartDamagedPreLock(ctx, s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, target.GUID), nil, s.playerGUID, target.GUID, damage)
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.GUID)
	if motion != nil {
		if motion.BossAI == nil {
			motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
		}
		fireDealDamageAIHooks(ctx, s.server, motion, nil, s.playerGUID, motion.GUID, &damage)
	}
	victimHealth := target.Health
	if motion != nil {
		victimHealth = motion.Health
	}
	// Unit::DealDamage vehicle-mounted duel leg (Unit.cpp:837-853): a blow
	// that would leave a ridden vehicle at health-1 ends the rider's mounted
	// duel instead — the hit is consumed, skipping the health legs below.
	if motion != nil {
		if defeat, ok := checkVehicleDuelDefeat(s, motion, s.playerGUID, damage, victimHealth); ok {
			s.server.motionMu.Unlock()
			s.server.completeVehicleDuelDefeat(defeat)
			return
		}
	}
	// Unit::RemoveAurasWithInterruptFlags channel leg (Unit.cpp:4165-4170):
	// melee damage breaks a live channel whose ChannelInterruptFlags carry
	// TAKE_DAMAGE or DIRECT_DAMAGE; no damaging spell, so except is 0.
	brokenChannel := s.server.breakCreatureChannelOnDamage(motion, 0, true)
	if damage >= victimHealth {
		// Target dies
		corpseFlags := unitDynFlagLootable
		if motion != nil {
			// Unit::DealDamage tap block (Unit.cpp:872-876): the killing
			// blow taps and lowers the damage requirement when untapped.
			s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, damage, motion.Health, true)
			s.server.clearInstanceEncounter(motion)
			motion.Health = 0
			motion.DynamicFlags |= unitDynFlagLootable
			// The corpse keeps TAPPED when the tap survived to death
			// (C++ clears it only on a failed damage requirement,
			// Unit.cpp:11172-11175), so broadcast the real flags.
			corpseFlags = motion.DynamicFlags
			motion.InCombat = false
			motion.TargetGUID = 0
			motion.Moving = false
			if motion.ThreatMgr != nil {
				motion.ThreatMgr.ClearThreat()
			}
		}
		s.server.motionMu.Unlock()

		s.server.stopCreatureMotionInInstance(target.Map, target.InstanceID, target.GUID, target.X, target.Y, target.Z)
		s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
			unitFieldHealth:       0,
			unitFieldDynamicFlags: corpseFlags,
		})
		threatPhase := uint32(0)
		if motion != nil {
			threatPhase = motion.PhaseMask
		}
		s.server.broadcastThreatClearInInstance(target.Map, target.InstanceID, target.X, target.Y, target.Z, target.GUID, threatPhase)
		s.server.sendCreatureInterrupts(motion, brokenChannel)
		_ = s.sendAttackStop(target.GUID, true)
		s.attackTarget = 0
		s.onCreatureKilled(ctx, target, nil)
		// Eluna PLAYER_EVENT_ON_KILL_CREATURE (7): Unit::Kill tail
		// (Unit.cpp:11466-11480), attacker is the player.
		if s.server != nil {
			if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
				s.server.fireCreatureKillHook(ctx, s, motion)
			}
		}
		s.debug("target slain by auto-attack", "account", s.accountName, "guid", target.GUID)
	} else {
		newHealth := victimHealth - damage
		rageChanged := false
		var rageNext, rageMapID, rageInstanceID uint32
		var rageGUID uint64
		newlyTapped := false
		tappedFlags := uint32(0)
		var switchStart pendingAttackStart
		var switchHighest pendingHighestThreatUpdate
		if motion != nil {
			// Unit::DealDamage (Unit.cpp:701-704): the AI hooks fired above
			// on the mutable damage ahead of the tap/health/threat/rage
			// legs; a hook-adjusted damage flows into all of them. Threshold
			// arms (VanCleef's HealthBelowPct quotes) therefore evaluate the
			// pre-hit health, as in C++.
			newHealth = motion.Health - damage
			// Unit::DealDamage tap block (Unit.cpp:872-876): first
			// player-attributed hit claims the loot rights, every hit
			// lowers the damage requirement.
			if s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, damage, motion.Health, true) {
				newlyTapped = true
				tappedFlags = motion.DynamicFlags
			}
			motion.Health = newHealth
			// Unit::DealDamage (Unit.cpp:900-907): the evade leash's
			// last-damaged stamp — direct damage with damage > 0 resets it;
			// DoT ticks never stamp (the tick funnel skips this), and
			// player-owned victims (minions) are excluded from the arm.
			// The damage-shield-aura exclusion is vacuous: Go models no
			// shield-retaliation damage funnel.
			if damage > 0 && motion.OwnerGUID == 0 {
				motion.LastDamaged = now
			}
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage received
			// (creature victims; damage + absorbed — the old comment
			// claiming no absorbed model here was wrong, the absorb
			// blocks above track absorbedDmg on this path).
			if next, changed := s.server.addCreatureRageLocked(motion, motion.Level, damage+absorbedDmg); changed {
				rageChanged, rageNext = true, next
				rageMapID, rageInstanceID, rageGUID = motion.Map, motion.InstanceID, motion.GUID
			}
			if motion.ThreatMgr == nil {
				motion.ThreatMgr = NewThreatManager(motion)
			}
			dist := distance3D(s.player.X, s.player.Y, s.player.Z, motion.X, motion.Y, motion.Z)
			inMelee := inMeleeThreatRange(motion.CombatReach, s.player.CombatReach, dist)
			threat := float32(damage) * s.getThreatMultiplier(primarySchool)
			// Unit::DealDamage (Unit.cpp:906) calls AddThreat with default
			// args (ignoreRedirects=false): the caster's redirect registry
			// applies to damage threat. The whole arm is skipped for units
			// that cannot have a threat list — ThreatManager::AddThreat's
			// !CanHaveThreatList() early leg (ThreatManager.cpp:328-339)
			// runs before redirect consumption in C++, so the redirect
			// split and the victim switch are gated here too; combat state
			// alone is kept (the aggro path below sets InCombat).
			if motion.ThreatMgr.OwnerCanHaveThreatList() {
				threat, rSwitched, rVictim := s.splitThreatRedirects(motion, threat)
				wasInCombat := motion.InCombat
				passive := isCreaturePassive(motion)
				switched, newVictim := s.server.creatureAddThreat(motion, s.playerGUID, threat, inMelee, s, nil)
				if rSwitched {
					switched, newVictim = true, rVictim
				}
				if switched && newVictim != motion.TargetGUID {
					motion.TargetGUID = newVictim
					entries := motion.ThreatMgr.SortedEntriesAvailable()
					switchHighest = pendingHighestThreatUpdate{creature: motion.GUID, highest: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, list: entries, phase: motion.PhaseMask}
					if wasInCombat && !passive {
						switchStart = pendingAttackStart{creature: motion.GUID, victim: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask}
					}
				}
			}
		}
		s.server.motionMu.Unlock()
		s.server.broadcastPendingHighestThreatUpdates(switchHighest)
		s.server.broadcastPendingAttackStarts(switchStart)

		s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
			unitFieldHealth: newHealth,
		})
		if rageChanged {
			s.server.broadcastCreatureValuesUpdateInInstance(rageMapID, rageInstanceID, rageGUID, map[int]uint32{
				unitFieldPower1 + powerRage: rageNext,
			})
		}
		if newlyTapped {
			// New tap: the client grays the name via UNIT_DYNFLAG_TAPPED.
			s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
				unitFieldDynamicFlags: tappedFlags,
			})
		}
		// Unit::DealDamage (Unit.cpp:925-931): random durability loss on
		// HIT DONE — the attacker is the player. It takes motionMu.
		s.rollDurabilityLossOnHit(ctx, damage)
		s.server.sendCreatureInterrupts(motion, brokenChannel)
		s.server.procCreatureDirectDamageAuras(creatureAuraKeyForTarget(target), 0, damage, target.MaxHealth)
		s.server.triggerCreatureAggro(ctx, target.GUID, s.playerGUID, true)
		s.server.engageAttackedTargetOwner(ctx, target.GUID, s.playerGUID)
		// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
		// creatures are signaled OwnerAttackedBy on any non-DoT damage.
		// Fires here, after the lock — triggerPetDefensive takes motionMu
		// itself — on any damaging hit including the killing blow, which
		// is why it sits outside the lethal/non-lethal arms above.
		if s.server != nil && damage > 0 {
			s.server.triggerPetDefensive(ctx, s.player.Map, s.player.InstanceID, target.GUID, s.playerGUID, scripting.CreatureEventOnOwnerAttackedAt)
		}
		// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the creature victim's
		// SPELL_AURA_DAMAGE_SHIELD (15) effects strike the attacker after a
		// damaging melee hit (post-absorb damage; no god arm on this path).
		if damage > 0 {
			s.server.applyDamageShieldRetaliation(ctx,
				damageShieldSide{key: creatureAuraKeyForTarget(target)},
				damageShieldSide{sess: s, isPlayer: true},
				damage)
		}
	}
}

// takeAmmo mirrors Spell::TakeAmmo (Spell.cpp:4875-4909): it consumes one
// count of ammo for a ranged-attack spell and reports (consumed, outOfAmmo).
// The attack-type gate (m_attackType != RANGED_ATTACK, Spell.cpp:4880) is the
// C++-exact predicate DmgClass == SPELL_DAMAGE_CLASS_RANGED (Go
// spell.DefenseType, SpellInfo.cpp:856) plus IsRangedWeaponSpell — so a
// channeled hunter-family spell with DmgClass NONE (e.g. Tame Beast) consumes
// nothing, matching C++. The player-only arm is vacuous (session casters are
// players). The weapon legs use Player::GetWeaponForAttack(RANGED_ATTACK) =
// EQUIPMENT_SLOT_RANGED (17), following the checkSpellRangedWeaponCast slot
// query: no weapon, a broken weapon (Item::IsBroken, Item.h:105), or a wand
// all return early with no consumption (Spell.cpp:4884-4887). Thrown weapons
// (InventoryType INVTYPE_THROWN, matched here by subclass) lose one count
// when stackable, or one durability point when Stackable == 1
// (ItemTemplate::GetMaxStackSize == 1, ItemTemplate.h:686-689; C++
// DurabilityPointLossForEquipSlot). Otherwise PLAYER_AMMO_ID's item loses one
// count (outOfAmmo when the last count goes or the item is gone, mirroring
// the CheckItems empty-ammo PLAYER_AMMO_ID = 0 leg at Spell.cpp:7174).
func (s *session) takeAmmo(ctx context.Context, spell wotlk.Spell) (consumed, outOfAmmo bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false, false
	}
	if spell.DefenseType != spellDamageClassRanged || !spellIsRangedWeaponSpell(spell) {
		return false, false
	}
	cdb := s.server.CharactersStore.DB
	var instanceGUID, itemEntry int64
	if err := cdb.QueryRowContext(ctx,
		`SELECT ii.guid, ii.itemEntry FROM character_inventory ci
		JOIN item_instance ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot = ? LIMIT 1`,
		s.playerGUID, int64(equipSlotRanged)).Scan(&instanceGUID, &itemEntry); err != nil || itemEntry <= 0 {
		return false, false
	}
	weapon, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(itemEntry))
	if !ok {
		return false, false
	}
	var durability int64
	if err := cdb.QueryRowContext(ctx,
		`SELECT COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`,
		instanceGUID).Scan(&durability); err == nil && weapon.MaxDurability > 0 && durability == 0 {
		return false, false
	}
	if weapon.SubClass == itemSubclassWeaponWand {
		return false, false
	}
	if weapon.SubClass == itemSubclassWeaponThrown {
		var count int64
		if err := cdb.QueryRowContext(ctx,
			`SELECT COALESCE(count, 0) FROM item_instance WHERE guid = ? LIMIT 1`,
			instanceGUID).Scan(&count); err != nil || count <= 0 {
			return false, true
		}
		if weapon.Stackable == 1 {
			// Player::DurabilityPointsLoss (Player.cpp:4960): clamped at
			// zero; a no-durability item (max 0, current 0) is a silent
			// no-op — the C++ broken-item arm above already handled
			// MaxDurability > 0 && current == 0.
			if durability == 0 {
				return false, false
			}
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", durability-1, instanceGUID)
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			return true, false
		}
		if count <= 1 {
			// Spell::TakeAmmo destroys the last thrown weapon via
			// DestroyItemCount (Spell.cpp:4902), so its final unit fires
			// ITEM_EVENT_ON_REMOVE (5); a partial stack only decrements
			// and never fires.
			s.fireItemRemoveHook(ctx, uint64(instanceGUID))
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ?", instanceGUID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", instanceGUID)
			s.adjustQuestItemCount(ctx, uint32(itemEntry), 1, false)
			return true, true
		}
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = count - 1 WHERE guid = ?", instanceGUID)
		s.adjustQuestItemCount(ctx, uint32(itemEntry), 1, false)
		return true, false
	}
	ammoEntry := s.player.AmmoID
	if ammoEntry == 0 {
		return false, true
	}
	var itemGUID, count int64
	err := cdb.QueryRowContext(ctx, "SELECT ii.guid, ii.count FROM character_inventory ci JOIN item_instance ii ON ci.item = ii.guid WHERE ci.guid = ? AND ii.itemEntry = ? AND ii.count > 0 LIMIT 1", s.playerGUID, ammoEntry).Scan(&itemGUID, &count)
	if err != nil {
		// The ammo row is gone (mirrors the CheckItems empty-ammo
		// PLAYER_AMMO_ID = 0 leg, Spell.cpp:7173); clear the id AND the
		// derived DPS like the last-count arm below — otherwise the stale
		// AmmoDPS bonus survives with no ammo equipped.
		s.player.AmmoID = 0
		s.player.AmmoDPS = 0
		_ = s.calculatePlayerStats(ctx, s.player)
		s.sendPlayerUpdate()
		return false, true
	}
	if count <= 1 {
		// Spell::TakeAmmo destroys the last ammo unit via DestroyItemCount
		// (Spell.cpp:4906), so it fires ITEM_EVENT_ON_REMOVE (5) exactly
		// like the thrown last-count arm above.
		s.fireItemRemoveHook(ctx, uint64(itemGUID))
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ?", itemGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
		s.adjustQuestItemCount(ctx, ammoEntry, 1, false)
		s.player.AmmoID = 0
		// Player::RemoveAmmo (Player.cpp:12118-12126) clears the derived
		// m_ammoDPS alongside PLAYER_AMMO_ID — same as the empty-row arm
		// above; otherwise the stale AmmoDPS bonus survives the last shot.
		s.player.AmmoDPS = 0
		_ = s.calculatePlayerStats(ctx, s.player)
		s.sendPlayerUpdate()
		return true, true
	}
	_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = count - 1 WHERE guid = ?", itemGUID)
	s.adjustQuestItemCount(ctx, ammoEntry, 1, false)
	return true, false
}

func (s *session) executeRangedAttack(ctx context.Context, target combatTarget, spellID uint32, castID uint8) {
	if s.player == nil || s.isDeadOrGhost() || target.Health == 0 {
		return
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141): AtTargetAttacked(victim,
	// true) fires ahead of the ranged early-out (Unit.cpp:2144) too — a
	// shot engages the victim just like a melee swing. On a critter that
	// engagement fires CritterAI::JustEngagedWith -> flee
	// (PassiveAI.cpp:76-79), bridged in triggerCritterFlee.
	if s.server != nil && s.player != nil {
		s.server.triggerCritterFlee(ctx, target, s.player.X, s.player.Y, s.player.GUID)
		// AtTargetAttacked (Unit.cpp:8969-8991) pre-roll arms, as on
		// the melee swing: PvP flag, engage (+ owner), tap — a missed
		// shot still engages/taps/flags.
		s.server.flagTargetAttackedContestedPvP(s.playerGUID, target.GUID, s.player.Map, s.player.InstanceID)
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil && vicSess.player != nil {
			markPlayerInCombat(ctx, vicSess, s.playerGUID)
		} else if !s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, target.GUID) {
			s.server.triggerCreatureAggro(ctx, target.GUID, s.playerGUID, true)
			s.server.engageAttackedTargetOwner(ctx, target.GUID, s.playerGUID)
			s.server.motionMu.Lock()
			if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.GUID); motion != nil {
				s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, 0, motion.Health, true)
			}
			s.server.motionMu.Unlock()
		}
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141-2144): the MELEE_ATTACK strip
	// fires ahead of the ranged early-out, so shots break these auras too.
	s.removeAurasWithInterruptFlags(auraInterruptFlagMeleeAttack)
	now := time.Now()
	s.lastRangedSwing = now

	// Per-swing TakeAmmo for Auto Shot (Spell 75) (TC Spell::TakeAmmo,
	// Spell.cpp:4875): consume one ammo (or one thrown weapon) per swing;
	// when the last count goes the auto-repeat stops with
	// SPELL_FAILED_NO_AMMO, matching the C++ next-swing CheckCast failure.
	// A wand/broken/missing ranged weapon or a non-ranged attack type
	// consumes nothing and the repeat keeps firing, per TakeAmmo's
	// early-return arms.
	if spellID == 75 {
		if spell, found, serr := s.server.Data.Spell(spellID); found && serr == nil {
			if _, outOfAmmo := s.takeAmmo(ctx, spell); outOfAmmo {
				s.autoRepeatSpell = 0
				s.autoRepeatTarget = 0
				s.sendAutoRepeatCancel(s.playerGUID)
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(1, spellID, 75), true) // SPELL_FAILED_NO_AMMO = 75
			}
		}
	}

	// Visual: broadcast SMSG_SPELL_GO (TC Spell::SendSpellGo)
	castTimeStamp := uint32(now.UnixMilli())
	hitTargets := []uint64{target.GUID}
	spellTarget := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnitWireMask, UnitGUID: target.GUID}
	// SendSpellGo (Spell.cpp:4292/4295/4297/4316/4325): PENDING is
	// EXCLUDED here — the predicate skips auto-repeat ranged spells, and
	// this swing is one (Unit.cpp:3056 re-fire). POWER_LEFT_SELF applies
	// for the player caster when the resolved spell's power is not
	// health; NO_GCD (:4325) has no caster gate, so it applies when the
	// resolved spell has no start recovery time; AMMO (:4295) applies
	// when the resolved spell carries REQ_AMMO or CU_NEEDS_AMMO_DATA,
	// with the ammo block from spellGoAmmoData; ADJUST_MISSILE (:4316)
	// stays off — the swing target is built fresh with no packet traj
	// speed (HasTraj is m_speed != 0, Spell.h:198), and the C++ re-fire
	// reuses the original unit-targeted auto-repeat targets, which
	// carry no trajectory speed either. An unresolved spell carries
	// neither new flag. CastID rides the caller: the initial client-cast
	// shot carries the client's count (SpellHandler.cpp:445), the loop
	// re-fire carries 0 (Unit.cpp:3056 Spell, m_cast_count init Spell.cpp:602).
	castFlags := spellCastFlagGo
	var remainingPower *uint32
	var goExtras protocol.SpellGoTrailerExtras
	if s.server != nil && s.server.Data != nil {
		if spellInfo, found, err := s.server.Data.Spell(spellID); err == nil && found {
			spellTarget = finalizeSessionSrcTarget(spellInfo, spellGoPacketTarget(spellInfo, spellTarget), false, s.player.X, s.player.Y, s.player.Z)
			if spellInfo.PowerType != 0xFFFFFFFE && int(spellInfo.PowerType) < len(s.player.Powers) {
				castFlags |= protocol.SpellCastFlagPowerLeftSelf
				power := s.player.Powers[spellInfo.PowerType]
				remainingPower = &power
			}
			if spellInfo.StartRecoveryTime == 0 {
				castFlags |= protocol.SpellCastFlagNoGCD
			}
			if spellInfo.Attributes&spellAttr0ReqAmmo != 0 || spellInfo.AttributesCu&spellAttr0CUNeedsAmmoData != 0 {
				castFlags |= protocol.SpellCastFlagAmmo
				goExtras.Ammo = s.spellGoAmmoData(ctx)
			}
		}
	}
	goPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, castID, spellID, castFlags, castTimeStamp, hitTargets, nil, spellTarget, remainingPower, goExtras)
	_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, true)
	if s.server != nil {
		nearbyPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, castID, spellID, castFlags&^protocol.SpellCastFlagPowerLeftSelf, castTimeStamp, hitTargets, nil, spellTarget, nil, goExtras)
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELL_GO), nearbyPkt, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
		s.server.triggerPetDefensive(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, target.GUID, scripting.CreatureEventOnOwnerAttacked)
	}

	// Outcome: ranged attacks can be dodged or blocked, but cannot be parried (TC rollMeleeOutcome)
	isPlayerVictim := s.server != nil && s.server.findSessionByGUID(target.GUID) != nil
	// Glancing victims exclude pets (Unit.cpp:2276-2279).
	isPetVictim := false
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
			isPetVictim = tm.OwnerGUID != 0
		}
	}
	canBlock := false
	canDodge := true
	var critReductionBP int32
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the victim-side
	// crit-taken arms — victimFlatCritTakenBP is the pre-resilience
	// SPELL_AURA_MOD_ATTACKER_RANGED_CRIT_CHANCE (188) total plus the
	// caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) total;
	// victimSpellWeaponCritBP is the post-resilience
	// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197) total.
	var victimFlatCritTakenBP, victimSpellWeaponCritBP int32
	var victimDefenseSkill, victimMissFromDefenseBP int32
	// The attacker's ranged crit bonus (GetUnitCriticalChanceDone's player
	// arm, Unit.cpp:2830-2832) folds into the resilience base: C++ applies
	// ApplyResilience to critDone + the 188/308 flats (Unit.cpp:2871).
	// The done chance is the stored PLAYER_RANGED_CRIT_PERCENTAGE field,
	// not agility+rating alone (see the melee site above).
	critBonusBP := s.storedCritBonusBP(protocol.RangedAttack)
	victimDodgeBP := int32(-1)
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance read the victim's
	// PLAYER_PARRY_PERCENTAGE / PLAYER_BLOCK_PERCENTAGE (Unit.cpp:2712/2788);
	// -1 keeps the legacy 5%-base fallback.
	victimParryBP := int32(-1)
	victimBlockBP := int32(-1)
	// Unit::GetUnitBlockChance (Unit.cpp:2777): the victim's own
	// SPELL_AURA_MOD_BLOCK_PERCENT (51) total adds to the 5% base.
	// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the victim's
	// SPELL_AURA_MOD_DODGE_PERCENT (49) total adds to the 5% base.
	var victimBlockBonusBP, victimDodgeBonusBP int32
	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil && vicSess.player != nil {
			canBlock = vicSess.player.CanBlock && vicSess.player.Block > 0
			// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2861-2875): the
			// victim's SPELL_AURA_MOD_ATTACKER_RANGED_CRIT_CHANCE (188)
			// total and the caster-matched
			// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) total join the
			// resilience base (critDone + flats, Unit.cpp:2871);
			// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197)
			// applies after resilience.
			victimFlatCritTakenBP = int32(math.Round(float64(vicSess.playerAuraModifier(spellAuraModAttackerRangedCritChance))*100)) +
				int32(math.Round(vicSess.victimCritChanceForCaster(s.playerGUID)*100))
			resilBaseBP := int32(500) + critBonusBP + victimFlatCritTakenBP
			vicSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenRanged, &resilBaseBP)
			critReductionBP = int32(500) + critBonusBP + victimFlatCritTakenBP - resilBaseBP
			victimSpellWeaponCritBP = int32(math.Round(float64(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)) * 100))
			victimDodgeBP = int32(math.Round(float64(vicSess.player.DodgePercentage) * 100))
			victimParryBP = int32(math.Round(float64(vicSess.player.ParryPercentage) * 100))
			victimBlockBP = int32(math.Round(float64(vicSess.player.BlockPercentage) * 100))
			victimBlockBonusBP = vicSess.totalAuraModifier(spellAuraModBlockPercent) * 100
			// Unit::GetDefenseSkillValue (Unit.cpp:2638): PvP reads the
			// victim's MAX defense skill; the miss term reads
			// GetMissPercentageFromDefense (StatSystem.cpp:729).
			victimDefenseSkill = int32(vicSess.defenseSkillValue(true))
			victimMissFromDefenseBP = vicSess.missPercentageFromDefenseBP()
		}
	}
	// Creature victims (Unit.cpp:2676-2681): 49 total adds to the 5% dodge
	// base. Ranged attacks never parry and creatures never block ranged
	// (canBlock stays false), so only the dodge fold is wired here.
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && !s.server.isTotemGUID(target.GUID) {
			victimDodgeBonusBP = s.server.creatureAuraTypeSum(creatureAuraKeyForTarget(target), spellAuraModDodgePercent)*100 + s.server.creatureDodgeBonusBP(tm)
			// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the
			// victim's SPELL_AURA_MOD_ATTACKER_RANGED_CRIT_CHANCE (188)
			// total and caster-matched
			// SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER (308) total are
			// pre-resilience; SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197)
			// applies after resilience. Unit::ApplyResilience
			// (Unit.cpp:12342-12350) no-ops for a creature victim without
			// a player owner, but a player-owned pet victim takes the
			// owner's crit-chance reduction.
			victimKey := creatureAuraKeyForTarget(target)
			victimFlatCritTakenBP = creatureAuraModifierSum(s.server, victimKey, spellAuraModAttackerRangedCritChance)*100 +
				int32(math.Round(creatureVictimCritChanceForCaster(s.server, victimKey, s.playerGUID)*100))
			victimSpellWeaponCritBP = creatureAuraModifierSum(s.server, victimKey, spellAuraModAttackerSpellAndWeaponCritChance) * 100
			if tm.OwnerGUID != 0 && s.server.creatureVictimTakesResilience(tm) {
				if ownerSess := s.server.ownerPlayerSessionOfMotion(tm); ownerSess != nil {
					resilBaseBP := int32(500) + critBonusBP + victimFlatCritTakenBP
					ownerSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenRanged, &resilBaseBP)
					critReductionBP = int32(500) + critBonusBP + victimFlatCritTakenBP - resilBaseBP
				}
			}
		}
		// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the whole creature
		// arm is gated on !victim->IsTotem() — totems never dodge.
		if s.server.isTotemGUID(target.GUID) {
			canDodge = false
		}
	}
	// Ranged attacks ride Unit::RollMeleeOutcomeAgainst's positional arms
	// (Unit.cpp:2213-2217): no parry (canParry stays false), and
	// SPELL_AURA_IGNORE_HIT_DIRECTION (288) exempts the victim from the
	// behind-arc kill — the melee path's ignoreHitDirection twin.
	ignoreHitDirection := false
	if s.server != nil && s.player != nil {
		if isPlayerVictim {
			if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
				ignoreHitDirection = vicSess.hasAuraType(spellAuraIgnoreHitDirection)
			}
		} else {
			key := creatureAuraKeyForPlayer(*s.player, target.GUID)
			s.server.auraMu.Lock()
			for _, aura := range s.server.activeCreatureAuras[key] {
				if aura != nil && !aura.Stopped && aura.AuraType == spellAuraIgnoreHitDirection {
					ignoreHitDirection = true
					break
				}
			}
			s.server.auraMu.Unlock()
		}
	}
	attackerInFront := hasInArc(target.Orientation, target.X, target.Y, s.player.X, s.player.Y, math.Pi)
	if !attackerInFront && !ignoreHitDirection {
		canBlock = false
		if isPlayerVictim {
			canDodge = false
		}
	}
	// Creature::CanDodge npcbot gate + bot behind-arc dodge kill
	// (Creature.cpp:3661, Unit.cpp:2225-2227), ranged twin of the
	// melee arm.
	if !isPlayerVictim && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
			if !s.server.creatureCanDodge(tm) || (!attackerInFront && !ignoreHitDirection && tm.FlagsExtra&creatureFlagExtraNPCBot != 0) {
				canDodge = false
			}
			// GetCreatureDefense (Creature.cpp:3716) ranged twin of
			// the melee arm: crit-taken skill arm (Unit.cpp:2861)
			// and GetUnitMissChance's creature arm (:2770-2771).
			victimDefenseSkill = int32(s.server.creatureDefense(tm))
			victimMissFromDefenseBP = s.server.creatureDefenseMissBP(tm)
			if tm.FlagsExtra&npcbotCreatureFlagMask != 0 {
				isPetVictim = true
			}
		}
	}
	// Unit::RollMeleeOutcomeAgainst's casting/cc'd victim arm
	// (Unit.cpp:2238-2242) applies to ranged attacks too: a victim that is
	// casting or controlled (confused/stunned/fleeing) cannot dodge/block.
	// Player victims bridge the cast half via isNonMeleeSpellCast
	// (cast-bar, channel, autorepeat) and the CONTROLLED half via the
	// 5/7/12 aura twin; creature victims bridge the cast half via
	// motion.CastingUntil.
	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil && (vicSess.isNonMeleeSpellCast() || victimIsControlled(s.server, true, vicSess, target)) {
			canBlock = false
			canDodge = false
		}
	} else if s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && (time.Now().Before(tm.CastingUntil) || victimIsControlled(s.server, false, nil, target)) {
			canBlock = false
			canDodge = false
		}
	}
	hitBonusBP := int32(math.Round(s.getRangedHitPct() * 100))
	// Player::GetExpertiseDodgeOrParryReduction (Player.cpp:5540) returns 0
	// for RANGED_ATTACK — expertise never reduces dodge/parry on ranged
	// attacks (Unit::RollRangedOutcomeAgainst has no expertise arm).
	expertiseBP := int32(math.Round(s.getExpertiseDodgeParryReductionPct(ctx, protocol.RangedAttack) * 100))
	// SPELL_AURA_MOD_HIT_CHANCE (54) on the attacker and
	// SPELL_AURA_MOD_ATTACKER_RANGED_HIT_CHANCE (185) on the victim fold
	// into the miss roll at percent scale (Unit::MeleeSpellMissChance,
	// Unit.cpp:12425).
	hitBonusBP += s.totalAuraModifier(spellAuraModHitChance) * 100
	hitBonusBP += victimAttackerHitChanceBP(s, target.GUID, isPlayerVictim, spellAuraModAttackerRangedHitChance)
	// Ranged attacks dodge through the same RollMeleeOutcomeAgainst dodge
	// arm (Unit.cpp:2255-2262, no attack-type gate), so the attacker's
	// SPELL_AURA_MOD_COMBAT_RESULT_CHANCE (248) dodge reduction
	// (Unit.cpp:2694-2695) and the ungated SPELL_AURA_MOD_ENEMY_DODGE (251)
	// sum (Unit.cpp:2697-2698) apply here like the melee site above.
	dodgeReductionBP := (s.totalAuraModifierByMiscValue(spellAuraModCombatResultChance, victimStateDodge) + s.totalAuraModifier(spellAuraModEnemyDodge)) * 100
	// Unit::RollMeleeOutcomeAgainst's sitting-victim arm (Unit.cpp:2246-2247):
	// a non-standing player victim always takes a crit when the attacker
	// has nonzero crit chance.
	victimSitting := false
	if isPlayerVictim && s.server != nil {
		if vs := s.server.findSessionByGUID(target.GUID); vs != nil && vs.player != nil && !unitIsStandState(vs.player.StandState) {
			victimSitting = true
		}
	}
	// Unit::GetWeaponSkillValue (Unit.cpp:2907): the attacker's ranged
	// weapon skill for the roll's skill-diff arms (see the melee site).
	targetControlledByPlayer := isPlayerVictim
	if !targetControlledByPlayer && s.server != nil {
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
			targetControlledByPlayer = creatureIsPlayerControlled(tm)
		}
	}
	outcome, _, _ := rollMeleeOutcome(s.player.Level, target.Level, true, isPlayerVictim, isPetVictim, false, false, victimSitting, s.haveOffhandWeapon(), canBlock, false, canDodge, critReductionBP, hitBonusBP, critBonusBP, expertiseBP, victimDodgeBP, dodgeReductionBP, expertiseBP, 0, victimBlockBonusBP, victimParryBP, victimBlockBP, victimDodgeBonusBP, victimFlatCritTakenBP, victimSpellWeaponCritBP, 0, victimDefenseSkill, victimMissFromDefenseBP, s.weaponSkillValue(ctx, protocol.RangedAttack, targetControlledByPlayer))
	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			if vicSess.isImmuneToDamage(1) {
				outcome = protocol.MeleeHitImmune
			}
		}
	} else if !isPlayerVictim && s.server != nil {
		// Unit::CalculateMeleeDamage (Unit.cpp:1209-1223): the physical
		// immune check runs on any victim ahead of the outcome roll, so a
		// pet/creature victim with NORMAL-school damage immunity reports
		// IS_IMMUNE, ahead of the evade leg below — the melee twin of
		// this arm; the ranged path previously checked players only.
		if creatureImmuneToDamage(s.server, creatureAuraKeyForTarget(target), 1) {
			outcome = protocol.MeleeHitImmune
		} else if s.server.isCreatureEvadingInInstance(s.player.Map, s.player.InstanceID, target.GUID) {
			outcome = protocol.MeleeHitEvade
		}
	}

	minDmg := s.player.MinRangedDamage
	maxDmg := s.player.MaxRangedDamage
	if maxDmg < minDmg || minDmg <= 0 {
		// Player::CalculateMinMaxDamage (StatSystem.cpp:571-580): a
		// disarmed ranged attack rolls 0/0, not the 1/2 base fallback
		// (that fallback is the main-hand-only BASE_MINDAMAGE arm).
		if s.player.UnitFlags2&unitFlag2DisarmRanged != 0 {
			minDmg = 0
			maxDmg = 0
		} else {
			minDmg = 1.0
			maxDmg = 2.0
		}
	}
	// Unit::CalculateMeleeDamage with RANGED_ATTACK (Unit.cpp:1236-1237):
	// MeleeDamageBonusDone's APbonus/creature flat lands after the weapon
	// base and before the versus product, then MeleeDamageBonusTaken's
	// flat/pct arms (87 + Sanctified Wrath ride here on the white path).
	// Player::CalculateMinMaxDamage (StatSystem.cpp:552, 590-591): the AP
	// leg GetTotalAttackPowerValue(RANGED_ATTACK)/14 * attackPowerMod rides
	// baked into UNIT_FIELD_MIN/MAXRANGEDDAMAGE, re-baked by
	// Player::UpdateAttackPowerAndDamage(true) on every AP change. Go bakes
	// the term at stat-calc time from the base RangedAttackPower field
	// (player_state.go) and never re-bakes on aura changes (124/166/167/
	// 212), so the live-vs-baked delta re-syncs it here; the ammo-DPS leg
	// cancels out of the delta.
	rangedSpeedMod := float64(s.player.RangedAttackTime) / 1000.0
	if rangedSpeedMod <= 0 {
		rangedSpeedMod = 2.0
	}
	if rangedSpeedMod < 0.25 {
		rangedSpeedMod = 0.25
	}
	rangedAPDelta := (float64(s.totalAttackPowerValue(true)) - float64(int32(s.player.RangedAttackPower))) / 14.0 * rangedSpeedMod
	// EffectWeaponDmg tail (SpellEffects.cpp:3458-3466): the auto-shot
	// spell proto rides MeleeDamageBonusDone (school leg keyed on the
	// spell school, class scripts affected-on-spell), then
	// MeleeDamageBonusTaken — its 14/87 arms key on the MAINHAND
	// primary school (Unit.cpp:8162/8176, default args), the 269
	// clawback on the spell school. addPctMods (SpellEffects.cpp:3414)
	// drops the TOTAL_PCT fold for a non-NORMAL or ATTR6 spell school;
	// the flat TOTAL_VALUE rides either way.
	var rangedSpell *wotlk.Spell
	rangedSchool := uint32(spellSchoolMaskNormal)
	if s.server != nil && s.server.Data != nil {
		if spellInfo, found, err := s.server.Data.Spell(spellID); err == nil && found {
			rangedSpell = &spellInfo
			rangedSchool = normalizeSchoolMask(spellInfo.SchoolMask)
		}
	}
	rangedPct := 1.0
	if rangedSchool&spellSchoolMaskNormal != 0 && (rangedSpell == nil || rangedSpell.AttributesEx6&spellAttr6LimitPctDamageMods == 0) {
		rangedPct = s.meleeDamageDonePctMod(ctx, protocol.RangedAttack)
	}
	done := (float64(minDmg) + float64(rand.Float32()*(maxDmg-minDmg)) + rangedAPDelta + float64(s.meleeDamageDoneFlat(ctx, protocol.RangedAttack)) + s.meleeEnchantDamageFlat(ctx, protocol.RangedAttack)) *
		rangedPct
	if done < 0 {
		done = 0
	}
	mainhandSchool := s.player.MainhandDamageSchool
	if mainhandSchool == 0 {
		mainhandSchool = spellSchoolMaskNormal
	}
	damage := s.meleeDamageBonusDonePlayer(ctx, rangedSpell, uint32(done), protocol.RangedAttack, rangedSchool, target.GUID, target)
	damage, _ = s.meleeWeaponDamageTaken(ctx, damage, rangedSchool, mainhandSchool, target.GUID, target, true, true)
	// Unit::CalculateMeleeDamage with RANGED_ATTACK (Unit.cpp:1216-1262):
	// the armor reduction runs in the pre-roll damage loop — Done, Taken,
	// armor, then the outcome roll and the crit doubling (Unit.cpp:1302-1319).
	// The melee white path already follows this order; the ranged path had
	// armor after the crit switch (armor was eating the crit bonus).
	schoolMask := uint8(1) // Physical default
	if s.server != nil && s.server.Data != nil {
		if spellInfo, found, err := s.server.Data.Spell(spellID); err == nil && found && spellInfo.SchoolMask != 0 {
			schoolMask = uint8(spellInfo.SchoolMask)
		}
	}
	// Apply target armor damage reduction for physical ranged attacks
	armor := float64(target.Armor)
	if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil {
		armor = s.server.liveCreatureArmor(creatureAuraKeyForTarget(target), tm, float64(target.Armor))
	}
	if armor < 0 {
		armor = 0
	}
	if schoolMask == 1 && armor > 0 && damage > 0 {
		// The 123/269 ignore-resist arms run ahead of the ArP leg on the
		// ranged auto-attack path (Unit.cpp:1632-1650, null spellInfo).
		armor = s.ignoreTargetResistArmorSwing(armor)
		damage = calcArmorReducedDamage(armor, s.player.Level, target.Level, damage, s.getArmorPenPct(ctx, protocol.RangedAttack))
	}
	// No floor to 1: Unit::CalcArmorReducedDamage can return 0
	// (Unit.cpp:1627+); an armor-zeroed shot deals nothing.

	blocked := uint32(0)
	switch outcome {
	case protocol.MeleeHitMiss, protocol.MeleeHitDodge, protocol.MeleeHitParry, protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		damage = 0
	case protocol.MeleeHitBlock:
		// The ranged white path mirrors Unit::CalculateMeleeDamage with
		// RANGED_ATTACK — the same block arm as the melee site above
		// (Unit.cpp:1340-1376; the spell block arm at Unit.cpp:1060-1077
		// shares the semantics). Only player victims can block ranged
		// (canBlock stays false for creatures), so this always resolves
		// through the victim's shield block value.
		blockValue, critChance := s.swingBlockValue(target, isPlayerVictim)
		blocked, _ = applyShieldBlockValue(blockValue, critChance, damage)
		damage -= blocked
	case protocol.MeleeHitCrit:
		damage *= 2
		// Unit::CalculateMeleeDamage crit leg (Unit.cpp:1302-1319): the
		// 203/204 + 163 + 169 arms AddPct after the doubling, ahead of the
		// resilience reduction below.
		damage = s.meleeCritDamageBonus(ctx, damage, target.GUID, target, true)
	case protocol.MeleeHitGlancing:
		// Unit::CalculateMeleeDamage glancing leg (Unit.cpp:1377-1397) — the
		// outcome roll has no attack-type gate on glancing, so a ranged
		// swing can glance too.
		damage = glancingReducedDamage(damage, s.player.Level, target.Level)
	}

	// Unit::ProcSkillsAndReactives (Unit.cpp:10253-10352) has no attType
	// gate: DONE_RANGED_AUTO is in MELEE_BASED_TRIGGER_MASK, so a dodged
	// ranged shot arms the warrior attacker's Overpower window too, and
	// a dodged/blocked shot arms AURA_STATE_DEFENSE on the victim.
	// Ranged attacks never parry (rollMeleeOutcome comment above), so the
	// parry arm cannot fire here.
	s.procReactiveAttackerArms(target.GUID, outcome)
	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			vicSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenRanged)
			vicSess.procReactiveVictimArms(outcome)
		}
	} else if !isPlayerVictim && s.server != nil && damage > 0 {
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a creature victim
		// owned by a player takes the owner's damage resilience ahead of
		// absorbs, same as the player-victim arm above; a non-player
		// vehicle victim takes none.
		if tm := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); tm != nil && s.server.creatureVictimTakesResilience(tm) {
			if ownerSess := s.server.ownerPlayerSessionOfMotion(tm); ownerSess != nil {
				ownerSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenRanged)
			}
		}
	}

	absorbed := uint32(0)
	if isPlayerVictim && s.server != nil && damage > 0 {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil {
			// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): the attacker's
			// MOD_TARGET_ABSORB_SCHOOL (194) / MOD_TARGET_ABILITY_ABSORB_SCHOOL
			// (245, affecting this spell) pct of damage bypasses absorbs.
			bypass := absorbIgnoreBypass(damage, s.absorbIgnorePctForSpell(uint32(schoolMask), spellID))
			absorbed, damage = vicSess.applyAbsorptionShields(damage-bypass, schoolMask)
			damage += bypass
		}
	} else if !isPlayerVictim && s.server != nil && damage > 0 {
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): the attacker's
		// MOD_TARGET_ABSORB_SCHOOL (194) / MOD_TARGET_ABILITY_ABSORB_SCHOOL
		// (245, affecting this spell) pct of damage bypasses absorbs.
		bypass := absorbIgnoreBypass(damage, s.absorbIgnorePctForSpell(uint32(schoolMask), spellID))
		absorbed, damage = s.server.applyCreatureAbsorptionShields(creatureAuraKeyForTarget(target), damage-bypass, schoolMask)
		damage += bypass
	}

	overkill := uint32(0)
	// Unit::SendSpellNonMeleeDamageLog (Unit.cpp:5306-5307): overkill is
	// the damage minus the target's health, clamped at 0 — with no
	// health>0 guard, so an already-dead target reports the full
	// damage as overkill.
	if damage >= target.Health {
		overkill = damage - target.Health
	}
	// CalculateSpellDamageTaken HitInfo (Unit.cpp:1038 crit, :1127-1131
	// absorb bits — FULL only when the post-absorb damage is 0, so a
	// bypass remainder reads PARTIAL) and the blocked amount ride the
	// log; resist has no ranged leg in Go yet.
	rangedHitInfo := uint32(0)
	if outcome == protocol.MeleeHitCrit {
		rangedHitInfo |= 0x02 // SPELL_HIT_TYPE_CRIT
	}
	if absorbed > 0 {
		if damage == 0 {
			rangedHitInfo |= protocol.HitInfoFullAbsorb
		} else {
			rangedHitInfo |= protocol.HitInfoPartialAbsorb
		}
	}
	logPkt := buildSpellNonMeleeDamageLog(target.GUID, s.playerGUID, spellID, damage, overkill, schoolMask, absorbed, 0, rangedHitInfo, blocked)
	_ = s.write(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}

	if s.player.UnitFlags&unitFlagInCombat == 0 {
		markPlayerInCombat(ctx, s, target.GUID)
		s.sendPlayerUpdate()
	}
	s.lastCombatTime = now

	// Ranged auto-attack aura procs on the done side (TrinityCore
	// Spell::TargetInfo::DoDamageAndTriggers, Spell.cpp:2427-2540 — the
	// auto-shot/wand arm of Spell::prepareDataForTriggerSystem,
	// Spell.cpp:2018-2034); the trigger spell targets the victim.
	s.procRangedAutoAttackAuraTriggers(ctx, target.GUID, spellID, outcome, absorbed, blocked, damage)

	// Unit::ProcSkillsAndReactives skill arm (Unit.cpp:10260-10279):
	// a player ranged swing at a creature raises the ranged weapon
	// skill on a normal, missed or fully-resisted shot. A fully
	// absorbed shot suppresses the NORMAL bit (createProcHitMask's
	// damageNullified leg, Unit.cpp:10234-10243).
	skillHitInfo := uint32(0)
	if damage == 0 && absorbed > 0 {
		skillHitInfo = uint32(protocol.HitInfoFullAbsorb)
	}
	s.procMeleeSkillGain(ctx, target, protocol.RangedAttack, rangedAutoProcHitMask(outcome, skillHitInfo, protocol.VictimStateHit, blocked))

	if isPlayerVictim && s.server != nil {
		if vicSess := s.server.findSessionByGUID(target.GUID); vicSess != nil && vicSess.player != nil {
			// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD negates the damage
			// before the lethal / non-lethal legs (arena score included).
			damage = vicSess.negateGodModeDamage(damage)
			// Unit::DealDamage (Unit.cpp:815-819): rage from fully absorbed
			// damage — the god arm above returns before this leg in C++.
			if damage == 0 && absorbed > 0 && !vicSess.godCheatActive() {
				vicSess.grantRageFromDamageTaken(ctx, absorbed)
				// Unit::DealDamage (Unit.cpp:742-747): absorbed damage still
				// strips TAKE_DAMAGE-interrupt auras — the removal runs before
				// the !damage early-return.
				vicSess.procDamageAuras(false)
				// Unit::DealDamage (Unit.cpp:749-761): fully absorbed non-DoT
				// damage aborts ABORT_ON_DMG casts (attacker != victim holds —
				// ranged vs another player).
				vicSess.interruptAbsorbedCast()
			}
			if vicSess.player.UnitFlags&unitFlagInCombat == 0 {
				markPlayerInCombat(ctx, vicSess, s.playerGUID)
			}
			vicSess.lastCombatTime = now
			// Victim-side aura procs on the ranged auto-attack event
			// (TrinityCore Spell.cpp:2020/2032 — ProcVictim =
			// PROC_FLAG_TAKEN_RANGED_AUTO_ATTACK), before the victim-side
			// damage application, mirroring the melee ordering; the trigger
			// spell targets the attacker.
			vicSess.procRangedVictimAuraTriggers(ctx, s.playerGUID, spellID, outcome, absorbed, blocked, damage)
			if damage > 0 {
				// Unit::CalcAbsorbResist (Unit.cpp:1977-2060):
				// SPELL_AURA_SPLIT_DAMAGE (81/153) redirects part of the
				// damage to the aura's caster, ahead of the 300 share leg.
				damage = s.server.splitDamageToCaster(ctx, target.GUID, true, creatureAuraKey{}, s.playerGUID, damage, uint32(schoolMask))
				// Unit::DealDamage (Unit.cpp:766-788):
				// SPELL_AURA_SHARE_DAMAGE_PCT copies CalculatePct(damage,
				// amount) to the aura's caster. Runs inside DealDamage, ahead
				// of the health reduction below.
				s.splitShareDamagePct(ctx, target.GUID, true, creatureAuraKey{}, s.playerGUID, damage, uint32(schoolMask))
				// Unit::DealDamage (Unit.cpp:855-877): the arena damage score
				// and the killer/victim achievement arms fire on player
				// ranged damage exactly like the melee leg; DAMAGE_DONE and
				// TOTAL_DAMAGE_RECEIVED are capped at pre-damage health.
				s.server.updateArenaDamageScore(s, damage)
				s.server.addBGScore(s, func(score *bgPlayerScore) { score.DamageDone += damage }) // BattlegroundScore twin of the arena line above (Unit.cpp:855-877)
				victimHealth := vicSess.player.Health
				s.updateCriteria(criteriaTypeDamageDone, min(damage, victimHealth), 0, criteriaRef{player: vicSess})
				s.setAchievementCriteria(criteriaTypeHighestHitDealt, 0, damage)
				vicSess.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
				// Duel defeat (Unit.cpp:825-853, 957-973): any damage >=
				// health-1 on a duelist ends the duel — the clamped hit
				// leaves the loser at 1 HP.
				if duelDefeatOnDamage(vicSess, s.playerGUID, damage, victimHealth) {
					vicSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, victimHealth-1)
				} else if victimHealth > 0 && damage >= victimHealth {
					// Arena killing blows are credited by the killPlayer
					// tail below (creditArenaKillingBlow), not here: an
					// inline credit would double-count now that melee,
					// spell, and pet kills credit through the same tail.
					vicSess.player.Health = 0
					vicSess.sendPlayerUpdate()
					vicSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, victimHealth)
					if s.server != nil {
						s.server.creditHonorableKill(s, vicSess)
					}
					// Unit::Kill (Unit.cpp:11341-11343): the attacker is a player.
					vicSess.killPlayer(ctx, s, true, true)
					// Eluna PLAYER_EVENT_ON_KILL_PLAYER (6): Unit::Kill tail
					// (Unit.cpp:11466-11480), attacker and victim players.
					s.server.firePVPKillHook(ctx, s, vicSess)
					// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): C++ Unit::Kill
					// pet arm — attacker is the player, so only the
					// attacker's live pet gets KilledUnit(victim)
					// (Unit.cpp:11324-11335).
					if pet := s.livePetMotion(); pet != nil {
						s.server.fireCreatureTargetDied(ctx, pet, vicSess.luaPlayer())
						// SmartAI::KilledUnit pet arm (Unit.cpp:11324-11335):
						// the attacker is the player, so only its live pet
						// takes KilledUnit(victim).
						s.server.smartKilledUnit(ctx, pet, vicSess.playerGUID)
					}
					// WG HandleKill rides killPlayer's tail (death.go);
					// a second call here double-credited promotion.
					s.autoRepeatSpell = 0
					s.autoRepeatTarget = 0
					s.sendAutoRepeatCancel(s.playerGUID)
				} else {
					vicSess.player.Health -= damage
					// Unit::DealDamage (Unit.cpp:915-924): rage from damage
					// received — damage + absorbed for the conversion.
					vicSess.grantRageFromDamageTaken(ctx, damage+absorbed)
					// Unit::DealDamage (Unit.cpp:906-913, 925-931): random
					// durability loss — HIT TAKEN on the player victim and
					// HIT DONE on the player attacker, rolled independently.
					vicSess.rollDurabilityLossOnHit(ctx, damage)
					s.rollDurabilityLossOnHit(ctx, damage)
					vicSess.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, damage)
					vicSess.delayCurrentCast()
					vicSess.delayCurrentChannel()
					vicSess.procSpellDirectDamageAuras(spellID, damage)
					vicSess.sendPlayerUpdate()
				}
			}
		}
		return
	}

	// Eluna CREATURE_EVENT_ON_DAMAGE_TAKEN (9): fires before damage apply;
	// handlers may rewrite damage via the second return (Unit::DealDamage,
	// Unit.cpp:697-702). Fired after the damage log, matching C++ sending
	// the log before DealDamage (Spell.cpp:2542). Skipped when damage and
	// absorb are both zero, matching C++ skipping DealDamage when damage,
	// absorb and resist are all zero (Unit.cpp:1513); the ranged path has
	// no resist model, so the remaining zero-damage cases are the skipped
	// ones. Player victims return above; the motion lookup nil-guards
	// anything else.
	if s.server != nil && (damage > 0 || absorbed > 0) {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, target.GUID); motion != nil {
			damage = s.server.fireCreatureDamageTaken(ctx, motion, s.luaPlayer(), damage)
		}
	}

	// Unit::CalcAbsorbResist (Unit.cpp:1977-2060):
	// SPELL_AURA_SPLIT_DAMAGE (81/153) redirects part of the damage to the
	// aura's caster, ahead of the 300 share leg.
	if damage > 0 {
		damage = s.server.splitDamageToCaster(ctx, target.GUID, false, creatureAuraKeyForTarget(target), s.playerGUID, damage, uint32(schoolMask))
	}
	// Unit::DealDamage (Unit.cpp:766-788): SPELL_AURA_SHARE_DAMAGE_PCT.
	if damage > 0 {
		s.splitShareDamagePct(ctx, target.GUID, false, creatureAuraKeyForTarget(target), s.playerGUID, damage, uint32(schoolMask))
	}

	// Unit::DealDamage (Unit.cpp:699-704): the AI hooks fire at the top of
	// DealDamage — ahead of the lethal leg — on every path, including killing
	// blows. Fired under motionMu: the hook arms mutate motion
	// state directly. The lethal leg decides on the post-hook damage against
	// the locked motion health (the pre-lock snapshot is stale once hooks
	// run); when the motion is gone the snapshot decides, as before.
	// The DAMAGED (32) / DAMAGED_TARGET (33) SmartAI fire runs here,
	// ahead of the lock — the actions take motionMu (smartDamagedPreLock).
	s.server.smartDamagedPreLock(ctx, s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, target.GUID), nil, s.playerGUID, target.GUID, damage)
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.GUID)
	if motion != nil {
		if motion.BossAI == nil {
			motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
		}
		fireDealDamageAIHooks(ctx, s.server, motion, nil, s.playerGUID, motion.GUID, &damage)
	}
	victimHealth := target.Health
	if motion != nil {
		victimHealth = motion.Health
	}
	// Unit::DealDamage vehicle-mounted duel leg (Unit.cpp:837-853): a blow
	// that would leave a ridden vehicle at health-1 ends the rider's mounted
	// duel instead — the hit is consumed, skipping the health legs below.
	if motion != nil {
		if defeat, ok := checkVehicleDuelDefeat(s, motion, s.playerGUID, damage, victimHealth); ok {
			s.server.motionMu.Unlock()
			s.server.completeVehicleDuelDefeat(defeat)
			return
		}
	}
	// Unit::RemoveAurasWithInterruptFlags channel leg (Unit.cpp:4165-4170):
	// the auto-shot strike breaks a live channel whose ChannelInterruptFlags
	// carry TAKE_DAMAGE or DIRECT_DAMAGE, excepting the shot's own channel.
	brokenChannel := s.server.breakCreatureChannelOnDamage(motion, spellID, true)
	if damage >= victimHealth {
		// Target dies
		corpseFlags := unitDynFlagLootable
		if motion != nil {
			s.server.clearInstanceEncounter(motion)
			// Unit::DealDamage tap block (Unit.cpp:872-876): the killing
			// blow taps and lowers the damage requirement when untapped.
			s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, damage, motion.Health, true)
			motion.Health = 0
			motion.DynamicFlags |= unitDynFlagLootable
			// The corpse keeps TAPPED when the tap survived to death
			// (C++ clears it only on a failed damage requirement,
			// Unit.cpp:11172-11175), so broadcast the real flags.
			corpseFlags = motion.DynamicFlags
			motion.InCombat = false
			motion.TargetGUID = 0
			motion.Moving = false
			if motion.ThreatMgr != nil {
				motion.ThreatMgr.ClearThreat()
			}
		}
		s.server.motionMu.Unlock()

		s.server.stopCreatureMotionInInstance(target.Map, target.InstanceID, target.GUID, target.X, target.Y, target.Z)
		s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
			unitFieldHealth:       0,
			unitFieldDynamicFlags: corpseFlags,
		})
		threatPhase := uint32(0)
		if motion != nil {
			threatPhase = motion.PhaseMask
		}
		s.server.broadcastThreatClearInInstance(target.Map, target.InstanceID, target.X, target.Y, target.Z, target.GUID, threatPhase)
		s.server.sendCreatureInterrupts(motion, brokenChannel)
		s.autoRepeatSpell = 0
		s.autoRepeatTarget = 0
		s.sendAutoRepeatCancel(s.playerGUID)
		s.onCreatureKilled(ctx, target, nil)
		// Eluna PLAYER_EVENT_ON_KILL_CREATURE (7): Unit::Kill tail
		// (Unit.cpp:11466-11480), attacker is the player.
		if s.server != nil {
			if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
				s.server.fireCreatureKillHook(ctx, s, motion)
			}
		}
		s.debug("target slain", "account", s.accountName, "guid", target.GUID)
	} else {
		if motion != nil && motion.Evading {
			s.server.motionMu.Unlock()
			s.server.sendCreatureInterrupts(motion, brokenChannel)
			return
		}
		newHealth := target.Health - damage
		rageChanged := false
		var rageNext, rageMapID, rageInstanceID uint32
		var rageGUID uint64
		newlyTapped := false
		tappedFlags := uint32(0)
		var switchStart pendingAttackStart
		var switchHighest pendingHighestThreatUpdate
		if motion != nil {
			// Unit::DealDamage (Unit.cpp:701-704): the AI hooks fired above
			// on the mutable damage ahead of the tap/health/threat/rage
			// legs; a hook-adjusted damage flows into all of them. Threshold
			// arms (VanCleef's HealthBelowPct quotes) therefore evaluate the
			// pre-hit health, as in C++.
			newHealth = motion.Health - damage
			// Unit::DealDamage tap block (Unit.cpp:872-876).
			if s.server.recordCreatureTap(motion, s.playerGUID, s.groupID, damage, motion.Health, true) {
				newlyTapped = true
				tappedFlags = motion.DynamicFlags
			}
			motion.Health = newHealth
			// Unit::DealDamage (Unit.cpp:900-907): the evade leash's
			// last-damaged stamp — direct damage with damage > 0 resets it;
			// DoT ticks never stamp (the tick funnel skips this), and
			// player-owned victims (minions) are excluded from the arm.
			if damage > 0 && motion.OwnerGUID == 0 {
				motion.LastDamaged = now
			}
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage received
			// (creature victims; damage + absorbed — the ranged path
			// tracks it as `absorbed` above, same as the melee twin).
			if next, changed := s.server.addCreatureRageLocked(motion, motion.Level, damage+absorbed); changed {
				rageChanged, rageNext = true, next
				rageMapID, rageInstanceID, rageGUID = motion.Map, motion.InstanceID, motion.GUID
			}
			if motion.ThreatMgr == nil {
				motion.ThreatMgr = NewThreatManager(motion)
			}
			threat := float32(damage) * s.getThreatMultiplier(uint32(schoolMask))
			// Unit::DealDamage (Unit.cpp:906) calls AddThreat with default
			// args (ignoreRedirects=false): the caster's redirect registry
			// applies to damage threat. The whole arm is skipped for units
			// that cannot have a threat list — ThreatManager::AddThreat's
			// !CanHaveThreatList() early leg (ThreatManager.cpp:328-339)
			// runs before redirect consumption in C++; combat state alone
			// is kept (the aggro path below sets InCombat).
			if motion.ThreatMgr.OwnerCanHaveThreatList() {
				threat, rSwitched, rVictim := s.splitThreatRedirects(motion, threat)
				dist := distance3D(s.player.X, s.player.Y, s.player.Z, motion.X, motion.Y, motion.Z)
				inMelee := inMeleeThreatRange(motion.CombatReach, s.player.CombatReach, dist)
				wasInCombat := motion.InCombat
				passive := isCreaturePassive(motion)
				switched, newVictim := s.server.creatureAddThreat(motion, s.playerGUID, threat, inMelee, s, nil)
				if rSwitched {
					switched, newVictim = true, rVictim
				}
				if switched && newVictim != motion.TargetGUID {
					motion.TargetGUID = newVictim
					entries := motion.ThreatMgr.SortedEntriesAvailable()
					switchHighest = pendingHighestThreatUpdate{creature: motion.GUID, highest: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, list: entries, phase: motion.PhaseMask}
					if wasInCombat && !passive {
						switchStart = pendingAttackStart{creature: motion.GUID, victim: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask}
					}
				}
			}
		}
		s.server.motionMu.Unlock()
		s.server.broadcastPendingHighestThreatUpdates(switchHighest)
		s.server.broadcastPendingAttackStarts(switchStart)
		// Unit::DealDamage (Unit.cpp:925-931): random durability loss on
		// HIT DONE — the attacker is the player. It takes motionMu.
		s.rollDurabilityLossOnHit(ctx, damage)
		s.server.sendCreatureInterrupts(motion, brokenChannel)

		s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
			unitFieldHealth: newHealth,
		})
		if rageChanged {
			s.server.broadcastCreatureValuesUpdateInInstance(rageMapID, rageInstanceID, rageGUID, map[int]uint32{
				unitFieldPower1 + powerRage: rageNext,
			})
		}
		if newlyTapped {
			// New tap: the client grays the name via UNIT_DYNFLAG_TAPPED.
			s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
				unitFieldDynamicFlags: tappedFlags,
			})
		}
		s.server.triggerCreatureAggro(ctx, target.GUID, s.playerGUID, true)
		s.server.engageAttackedTargetOwner(ctx, target.GUID, s.playerGUID)
	}
}

func (s *session) handleAttackStop() bool {
	if !s.playerLoaded {
		return true
	}
	victim := s.attackTarget
	s.attackTarget = 0
	if victim == 0 {
		// Unit::AttackStop (Unit.cpp:5763-5766): a CMSG_ATTACKSTOP arriving while
		// not attacking returns false before SendMeleeAttackStop and before the
		// CURRENT_MELEE_SPELL interrupt — no packet, no swing-slot cancel. Go
		// previously emitted SMSG_ATTACK_STOP with an empty victim every time.
		return true
	}
	// Unit::AttackStop (Unit.cpp:5778) interrupts CURRENT_MELEE_SPELL — the
	// queued on-next-swing spell (Heroic Strike et al.) never lands after a
	// stop; Go's nextSwing model is that slot (server.go:494).
	s.cancelNextSwingSpell()
	if err := s.sendAttackStop(victim, false); err != nil {
		s.debug("attack stop failed", "account", s.accountName, "error", err)
		return false
	}
	s.debug("attack stopped", "account", s.accountName, "guid", victim)
	return true
}

// hasPvPCombat approximates CombatManager::HasPvPCombat
// (CombatManager.cpp:182-190): a live PvP ref exists, where a ref is PvP
// when both sides are player-controlled (CombatManager.cpp:220-230). Go
// has no ref set, so the combatRefPartners approximation stands in: any
// partner that is a player or a player-controlled motion counts.
// Suppressed refs (SuppressPvPCombat) have no Go model.
func (s *session) hasPvPCombat() bool {
	if s == nil || s.server == nil || s.player == nil {
		return false
	}
	for _, partner := range s.server.combatRefPartners(s.player.Map, s.player.InstanceID, s.playerGUID) {
		if sess := s.server.findSessionByGUID(partner); sess != nil && sess.player != nil {
			return true
		}
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, partner); motion != nil {
			for _, controller := range []uint64{motion.CharmerGUID, motion.OwnerGUID} {
				if controller != 0 {
					if sess := s.server.findSessionByGUID(controller); sess != nil && sess.player != nil {
						return true
					}
				}
			}
		}
	}
	return false
}

// stopPvPCombatForSanctuary is the Player::UpdateArea sanctuary arm
// (Player.cpp:7177-7183): entering a sanctuary area combat-stops WITH
// pets (includingCast=false) when not duelling and in PvP combat. Only
// the entering player stops in C++; the opponent's attack on them ends
// through CombatStop's RemoveAllAttackers leg, and their own InCombat
// flag rides the ref-end delta.
func (s *session) stopPvPCombatForSanctuary(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.duelPartner != 0 {
		return
	}
	if !s.hasPvPCombat() {
		return
	}
	s.combatStopWithPets(ctx, false)
	s.sendPlayerUpdate()
}

// validateAttackersAndOwnTarget mirrors Unit::ValidateAttackersAndOwnTarget
// (Unit.cpp:5791-5807), called from Player::UpdateArea on FFA-arena exit
// (Player.cpp:7171): every attacker for whom this player is no longer a
// valid attack target stops attacking, and the player's own victim is
// dropped when it is no longer a valid target. Threat is untouched —
// C++ stops the attack only; the threat lists keep their entries.
// Creature attackers are re-checked with creatureHostileToPlayer and
// player attackers with the swing gate (ownerAttackTargetValid, whose
// both-FFA arm is what the FFA exit closes); only the ones that now
// fail stop, never every attacker.
func (s *session) validateAttackersAndOwnTarget(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	srv := s.server
	mapID, instanceID, guid := s.player.Map, s.player.InstanceID, s.playerGUID
	var creatureAttackers []uint64
	srv.motionMu.Lock()
	for mGUID, m := range srv.motionMapLocked(mapID, instanceID) {
		if m == nil || m.TargetGUID != guid {
			continue
		}
		creatureAttackers = append(creatureAttackers, mGUID)
	}
	srv.motionMu.Unlock()
	for _, attackerGUID := range creatureAttackers {
		m := srv.findCreatureMotion(mapID, instanceID, attackerGUID)
		if m == nil || srv.creatureHostileToPlayer(m, s) {
			continue
		}
		srv.motionMu.Lock()
		if m.TargetGUID != guid {
			srv.motionMu.Unlock()
			continue
		}
		m.TargetGUID = 0
		m.MeleeAttackSuppressed = false
		m.AlreadyCallAssistance = false
		srv.motionMu.Unlock()
		stopPkt := buildAttackStop(attackerGUID, guid, false)
		srv.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, attackerGUID)
		if fresh := srv.findCreatureMotion(mapID, instanceID, attackerGUID); fresh != nil {
			srv.clearCreatureVisualTarget(fresh)
		}
	}
	srv.sessionsMu.RLock()
	var players []*session
	for sess := range srv.sessions {
		if sess == nil || sess == s || !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID || sess.attackTarget != guid {
			continue
		}
		players = append(players, sess)
	}
	srv.sessionsMu.RUnlock()
	for _, sess := range players {
		if sess.attackTarget != guid || sess.ownerAttackTargetValid(ctx, guid) {
			continue
		}
		sess.attackTarget = 0
		sess.meleeAttackSuppressed = false
		sess.cancelNextSwingSpell()
		_ = sess.sendAttackStop(guid, false)
	}
	if s.attackTarget != 0 && !s.ownerAttackTargetValid(ctx, s.attackTarget) {
		victim := s.attackTarget
		s.attackTarget = 0
		s.meleeAttackSuppressed = false
		s.cancelNextSwingSpell()
		_ = s.sendAttackStop(victim, false)
	}
}

// applySheathState is the Player::SetSheath body (Player.cpp:9655-9682)
// shared by the sheath opcode and the Lua bridge: the sheath state sets
// the three UNIT_VIRTUAL_ITEM_SLOT_ID values (weapon entries shown on
// the model) before the sheath byte itself; UNARMED clears all three.
// The weapons come from GetWeaponForAttack(useable=true), so a broken
// weapon or a druid in feral form shows nothing (Player.cpp:10083-10109);
// sheathing a melee weapon burns one charge of its temporary enchantment
// (Player::SetVirtualItemSlot, Player.cpp:9635-9653).
func (s *session) applySheathState(ctx context.Context, state uint32) {
	var slots [3]uint32
	var weaponGUIDs [2]uint64
	if s.player == nil || !s.player.isInFeralForm() {
		switch state {
		case sheathStateMelee:
			weaponGUIDs[0], slots[0] = s.equippedWeaponInstance(ctx, 15, true) // EQUIPMENT_SLOT_MAINHAND
			weaponGUIDs[1], slots[1] = s.equippedWeaponInstance(ctx, 16, true) // EQUIPMENT_SLOT_OFFHAND
		case sheathStateRanged:
			_, slots[2] = s.equippedWeaponInstance(ctx, 17, true) // EQUIPMENT_SLOT_RANGED
		}
	}
	if state == sheathStateMelee {
		for _, guid := range weaponGUIDs {
			s.burnSheathTempEnchantCharge(ctx, guid)
		}
	}
	s.player.SheathState = uint8(state)
	s.player.VirtualItemSlots = slots
	s.sendPlayerUpdate()
}

// burnSheathTempEnchantCharge mirrors the charge leg of
// Player::SetVirtualItemSlot (Player.cpp:9635-9653): sheathing a weapon
// consumes one charge of its temporary enchantment (TEMP_ENCHANTMENT_SLOT,
// fields 3-5 of the item_instance enchantments column); the last charge
// removes the enchant's effects and clears the slot. No temp enchant or
// zero charges burns nothing.
func (s *session) burnSheathTempEnchantCharge(ctx context.Context, itemGUID uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 || ctx == nil {
		return
	}
	var encStr string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ? LIMIT 1`, int64(itemGUID)).Scan(&encStr); err != nil {
		return
	}
	fields := strings.Fields(encStr)
	if len(fields) <= 5 {
		return
	}
	tempID, _ := strconv.ParseUint(fields[3], 10, 32)
	if tempID == 0 {
		return
	}
	charges, _ := strconv.ParseUint(fields[5], 10, 32)
	if charges == 0 {
		return
	}
	if charges > 1 {
		fields[5] = strconv.FormatUint(charges-1, 10)
	} else {
		fields[3], fields[4], fields[5] = "0", "0", "0"
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET enchantments = ? WHERE guid = ?`, strings.Join(fields, " "), int64(itemGUID))
	if charges == 1 {
		s.syncEquipmentCache(ctx)
	}
}

func (s *session) handleSetSheathed(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	reader := protocol.NewReader(payload)
	state, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// HandleSetSheathedOpcode (CombatHandler.cpp:73-78): sheath states at or
	// past MAX_SHEATH_STATE are logged and dropped without touching state.
	if state >= maxSheathState {
		s.debug("unknown sheath state rejected", "account", s.accountName, "state", state)
		return true
	}
	s.applySheathState(ctx, state)
	s.debug("sheath state changed", "account", s.accountName, "state", state)
	return true
}

// sendAttackSwingCancelAttack mirrors Player::SendAttackSwingCancelAttack
// (Player.cpp:20580-20583): the empty SMSG_CANCEL_COMBAT (0x14E) sent
// directly to the player when a forced attack cancel lands — Unit::CombatStop
// (Unit.cpp:5817), Unit::StopAttackFaction (Unit.cpp:13492), and the feign
// death dungeon arm (SpellAuraEffects.cpp:2213,2276).
func (s *session) sendAttackSwingCancelAttack() {
	if s == nil {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_CANCEL_COMBAT), nil, true)
}

// sendAttackSwingNotInRange mirrors Player::SendAttackSwingNotInRange
// (Player.cpp:20590-20593): the empty SMSG_ATTACK_SWING_NOT_IN_RANGE (0x145)
// sent directly to the player from the Player::Update melee block
// (Player.cpp:1133).
func (s *session) sendAttackSwingNotInRange() {
	if s == nil {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_SWING_NOT_IN_RANGE), nil, true)
}

// sendAttackSwingBadFacingAttack mirrors Player::SendAttackSwingBadFacingAttack
// (Player.cpp:20595-20598): the empty SMSG_ATTACK_SWING_BAD_FACING (0x146)
// sent directly to the player from the Player::Update melee block
// (Player.cpp:1143).
func (s *session) sendAttackSwingBadFacingAttack() {
	if s == nil {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_SWING_BAD_FACING), nil, true)
}

// sendAttackSwingDeadTarget mirrors Player::SendAttackSwingDeadTarget
// (Player.cpp:20585-20588): the empty SMSG_ATTACK_SWING_DEAD_TARGET (0x148)
// sent directly to the player. No callers in C++ in this revision; no Go
// call site — kept for parity only.
func (s *session) sendAttackSwingDeadTarget() {
	if s == nil {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_SWING_DEAD_TARGET), nil, true)
}

// sendAutoRepeatCancel mirrors Player::SendAutoRepeatCancel
// (Player.cpp:20600-20605): the cancel names the unit whose auto-repeat
// stopped — the interrupting player for the Unit::InterruptSpell arm
// (Unit.cpp:3155, passing this), the totem for the unsummon arm
// (Totem.cpp:153) — and fans out via SendMessageToSet, so the owner and
// every nearby player learn the repeat ended.
func (s *session) sendAutoRepeatCancel(targetGUID uint64) {
	if s == nil || s.player == nil {
		return
	}
	buf := protocol.NewBuffer(9)
	buf.WritePackedGUID(targetGUID)
	payload := buf.Bytes()
	_ = s.write(uint16(protocol.OpcodeSMSG_CANCEL_AUTO_REPEAT), payload, true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_CANCEL_AUTO_REPEAT), payload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
}

func (s *session) sendAttackStop(victim uint64, nowDead bool) error {
	payload := buildAttackStop(s.playerGUID, victim, nowDead)
	_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), payload, true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_STOP), payload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
	return nil
}

// sendAttackStopSelf is WorldSession::SendAttackStop (CombatHandler.cpp:82-85):
// a session-only SMSG_ATTACK_STOP. The swing handler's IsValidAttackTarget
// rejects answer the client alone, never the surrounding set; the
// broadcast twin above stays for genuine stops (death, AttackStop) per the
// tree's broadcast convention.
func (s *session) sendAttackStopSelf(victim uint64) error {
	return s.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(s.playerGUID, victim, false), true)
}

// attackTargetFriendlyToPlayer mirrors the friendly-target arm of
// WorldObject::IsValidAttackTarget (Object.cpp:3026-3027): a target the
// player is friendly to — in either direction — rejects CMSG_ATTACKSWING.
func (s *session) attackTargetFriendlyToPlayer(victim uint64, target combatTarget) bool {
	if s == nil || s.player == nil || s.server == nil {
		return false
	}
	if victimSess := s.server.findSessionByGUID(victim); victimSess != nil && victimSess.player != nil {
		return s.isFriendlyToTarget(victim, victimSess)
	}
	if target.Faction == 0 {
		return false
	}
	playerTpl, found := s.factionTemplateEntry(s.effectiveFactionTemplate(s.player.Race))
	if !found {
		return false
	}
	creatureTpl, found := s.factionTemplateEntry(target.Faction)
	if !found {
		return false
	}
	return factionTemplateFriendlyTo(playerTpl, creatureTpl) || factionTemplateFriendlyTo(creatureTpl, playerTpl)
}

// notifyPetsOwnerAttacked ports the controlled-pet notify in Unit::Attack
// (Unit.cpp:5752-5760): starting a melee attack tells every controlled pet
// via PetAI::OwnerAttacked (PetAI.cpp:295-314) — a live, non-passive pet
// whose current victim is not alive assists the owner (AttackStart). Go's
// AttackStart twin is onPetCommandAttack.
func (s *session) notifyPetsOwnerAttacked(ctx context.Context, victim uint64) {
	if s == nil || s.server == nil || s.player == nil || s.player.PetGUID == 0 || victim == 0 {
		return
	}
	motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	if motion == nil || motion.Health == 0 || motion.PetReact == PetReactPassive {
		return
	}
	if motion.TargetGUID != 0 {
		victimAlive := false
		if targetSess := s.server.findSessionByGUID(motion.TargetGUID); targetSess != nil && targetSess.player != nil {
			victimAlive = targetSess.player.Health > 0
		} else if targetMotion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, motion.TargetGUID); targetMotion != nil {
			victimAlive = targetMotion.Health > 0
		}
		if victimAlive {
			return
		}
	}
	// PetAI::OwnerAttacked DoAttack growl (PetAI.cpp:408-418) fires
	// before onPetCommandAttack stamps command-attack, which would
	// suppress it via IsCommandAttack.
	s.server.growlPetSelfEngage(motion)
	s.server.onPetCommandAttack(ctx, s.player.Map, s.player.InstanceID, s.player.PetGUID, victim)
}

func buildAttackStart(attacker, victim uint64) []byte {
	// CombatPackets.cpp:26-32 + ObjectGuid.cpp:70-74: AttackStart writes
	// both guids as raw little-endian uint64s (operator<< writes the raw
	// value), NOT packed guids — SMSG_ATTACK_STOP below is the packed
	// one (its ctor takes GetPackGUID, CombatPackets.cpp:35-42).
	packet := protocol.NewBuffer(16)
	packet.WriteU64(attacker)
	packet.WriteU64(victim)
	return packet.Bytes()
}

func buildAttackStop(attacker, victim uint64, nowDead bool) []byte {
	packet := protocol.NewBuffer(24)
	packet.WritePackedGUID(attacker)
	packet.WritePackedGUID(victim)
	if nowDead {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	return packet.Bytes()
}

// calcArmorReducedDamage computes physical damage reduction based on victim armor,
// attacker level (the reduction curve), victim level (the armor-penetration
// cap), and optional attacker armor penetration percentage (ArP).
// Matching TrinityCore Unit::CalcArmorReducedDamage (Unit.cpp:1600-1700).
func calcArmorReducedDamage(armor float64, attackerLevel uint8, victimLevel uint8, damage uint32, armorPenPct ...float64) uint32 {
	if armor <= 0 || damage == 0 {
		return damage
	}
	levelModifier := float64(attackerLevel)
	if levelModifier < 1 {
		levelModifier = 1
	}
	if levelModifier > 59.0 {
		levelModifier += 4.5 * (levelModifier - 59.0)
	}

	effectiveArmor := armor
	if len(armorPenPct) > 0 && armorPenPct[0] > 0 {
		arp := armorPenPct[0]
		if arp > 100.0 {
			arp = 100.0
		}
		// Unit.cpp:1666-1675: the penetration cap keys on the VICTIM's
		// level, not the attacker's (levelModifier above feeds only the
		// reduction curve): maxArmorPen = 400 + 85*victimLevel below 60,
		// plus 4.5*85*(victimLevel-59) above; capped at
		// min((armor + maxArmorPen)/3, armor), then armor -=
		// CalculatePct(capped, arpPct).
		vLvl := float64(victimLevel)
		if vLvl < 1 {
			vLvl = 1
		}
		var maxArmorPen float64
		if vLvl < 60 {
			maxArmorPen = 400 + 85*vLvl
		} else {
			maxArmorPen = 400 + 85*vLvl + 4.5*85*(vLvl-59)
		}
		capped := math.Min((armor+maxArmorPen)/3.0, armor)
		effectiveArmor -= capped * (arp / 100.0)
		if effectiveArmor < 0 {
			effectiveArmor = 0
		}
	}

	damageReduction := 0.1 * effectiveArmor / (8.5*levelModifier + 40.0)
	damageReduction /= (1.0 + damageReduction)
	if damageReduction < 0 {
		damageReduction = 0
	} else if damageReduction > 0.75 {
		damageReduction = 0.75
	}
	// Unit.cpp:1700: uint32(std::ceil(std::max(damage * (1.0f -
	// damageReduction), 0.0f))) — ceil, not round; with damage >= 1 and
	// damageReduction <= 0.75 the result is >= 1 by construction.
	return uint32(math.Ceil(math.Max(float64(damage)*(1.0-damageReduction), 0.0)))
}

type creatureStats struct {
	Level             uint32
	MinLevel          uint32
	Health            uint32
	MaxHealth         uint32
	Mana              uint32
	UnitClass         uint32
	Armor             uint32
	Resistances       [7]uint32
	MinDamage         float32
	MaxDamage         float32
	WeaponMinDamage   float32 // the part of MinDamage and MaxDamage a disarm drops
	WeaponMaxDamage   float32
	AttackPower       float32
	AttackPowerDamage float32 // melee damage per attack power point
	DmgSchool         uint32  // creature_template.dmgschool (Creature.cpp:602 SetMeleeDamageSchool; Pet.cpp:879)
	AttackTime        uint32
	RangedAttackTime  uint32 // creature_template.RangeAttackTime (Creature.cpp:589, SetAttackTime(RANGED_ATTACK)); the shoot-fallback value for creature/pet StartCooldown (SpellHistory.cpp:308-311)
	BoundingRadius    float32
	CombatReach       float32
	UnitFlags         uint32
	FlagsExtra        uint32
	TypeFlags         uint32
	Rank              uint32 // creature_template.rank (SharedDefines.h CreatureEliteType); feeds Creature::isElite (Creature.cpp:2344-2350)
	NPCFlags          uint32 // creature_template.npcflag; live value behind Lua CreatureMethods::GetNPCFlags/SetNPCFlags (UNIT_NPC_FLAGS)
	CanFly            bool
	MoveGround        uint32  // creature_template_movement.Ground (ObjectMgr.cpp field 44); missing row keeps the C++ default Run=1, so the query COALESCEs to 1
	MoveSwim          bool    // creature_template_movement.Swim (field 45); missing row keeps the C++ default true, so the query COALESCEs to 1
	MoveChase         uint32  // creature_template_movement.Chase (CreatureData.h:96-100); 0=Run, 1=CanWalk, 2=AlwaysWalk; missing row keeps the C++ default Run=0
	MoveRandom        uint32  // creature_template_movement.Random (CreatureData.h:103-108); 0=Walk, 1=CanRun, 2=AlwaysRun; missing row keeps the C++ default Walk=0
	MoveFlight        uint32  // creature_template_movement.Flight (CreatureData.h:87-94); 0=None, 1=DisableGravity, 2=CanFly; feeds the per-tick UpdateMovementFlags fly leg
	MoveRooted        bool    // creature_template_movement.Rooted (CreatureData.h:129 IsRooted, ObjectMgr.cpp:465 field 47); C++ default false; the animation-tier fold guard
	HoverHeight       float32 // creature_template.HoverHeight (Creature.cpp:537 UNIT_FIELD_HOVERHEIGHT); C++ DB default 1.0; feeds the UpdateMovementFlags isInAir hover tolerance
	ReactState        uint8
	ReactStateKnown   bool
	// CreatureType mirrors creature_template.type (SharedDefines.h creature
	// types; 8 = critter, CritterAI::Permissible, PassiveAI.cpp:95-100).
	CreatureType uint32
	// AIName mirrors creature_template.AIName, used by the TurretAI arms
	// (CombatAI.cpp:231-265) and the critter/passive react mapping.
	AIName string
	// ScriptName mirrors creature_template.ScriptName: Creature::GetScriptName
	// (Creature.cpp:2867) and GetScriptId (Creature.cpp:2872-2879) read it,
	// with the spawn row's ScriptName preferred (see the motion banking
	// sites in creaturemotion.go and the lazy branch below).
	ScriptName string
	Name       string // creature_template.name (Creature::InitEntry SetName, Creature.cpp:525)
	// MechanicImmuneMask / SpellSchoolImmuneMask mirror the
	// creature_template columns feeding Creature::LoadTemplateImmunities
	// (Creature.cpp:2279-2313): bit (i-1) of MechanicImmuneMask is an
	// IMMUNITY_MECHANIC row for mechanic i; bit i of SpellSchoolImmuneMask
	// is an IMMUNITY_SCHOOL row for school i.
	MechanicImmuneMask    uint32
	SpellSchoolImmuneMask uint32
	// Scale mirrors creature_template.scale: the template base for the
	// object-scale twin (Creature::GetNativeObjectScale,
	// Creature.cpp:3195-3198) and Lua CreatureMethods::GetScale.
	Scale float32
	// Model mirrors creature_template.modelid1: the template-native
	// display (Creature::GetNativeDisplayId, Creature.cpp), init into
	// the motion DisplayID at creation and read by Lua
	// CreatureMethods::GetDisplayId until a SetDisplayId override lands.
	Model uint32
	// VehicleID mirrors creature_template.VehicleId: a nonzero value makes
	// C++ CreateFromProto (Creature.cpp:1657) call CreateVehicleKit, so
	// the creature IsVehicle() from spawn (Unit::CreateVehicleKit,
	// Unit.cpp:12047-12057 returns false without a Vehicle.dbc entry).
	VehicleID uint32
	// RegenHealth mirrors creature_template.RegenHealth: C++ seeds
	// _regenerateHealth from it at creation (Creature.cpp:559), so a
	// RegenHealth=0 template never regens (CanRegenerateHealth,
	// Creature.h:285); motionForLocked seeds RegenHealthDisabled from it.
	RegenHealth bool
}

// selectCreatureLevel mirrors Creature::SelectLevel (Creature.cpp:1489-1498):
// level = urand(minlevel, maxlevel) with the template bounds normalized
// the std::min/std::max way; a zero min clamps to 1 (the UpdateEntry
// twin's guard, lua_creature_events.go).
func selectCreatureLevel(minLevel, maxLevel uint32) uint32 {
	lo, hi := minLevel, maxLevel
	if lo > hi {
		lo, hi = hi, lo
	}
	if lo < 1 {
		lo = 1
	}
	if hi < lo {
		hi = lo
	}
	if lo == hi {
		return lo
	}
	return lo + uint32(rand.IntN(int(hi-lo)+1))
}

// creatureRankHealthMod mirrors Creature::_GetHealthMod (Creature.cpp:1558-1577):
// the rank-selected Rate.Creature.*.HP value (World.cpp:570-574, defaults 1.0).
// Rank order is CreatureEliteType (SharedDefines.h): Normal 0, Elite 1,
// RAREELITE 2, WORLDBOSS 3, RARE 4; an unknown rank falls through to the elite
// rate, matching the C++ default arm. The configured rate is verbatim, like
// creatureRankSpellDamageMod: config.Default/Load seed 1.0 for an unset key
// and NewServer defaults the whole Config, so a non-positive value here is
// an operator-set rate, exactly what C++ getRate returns — clamping it to 1
// silently overrode an explicit 0/negative rate.
func (s *Server) creatureRankHealthMod(rank uint32) float64 {
	if s == nil {
		return 1
	}
	switch rank {
	case 0:
		return s.Config.RateCreatureNormalHP
	case 1:
		return s.Config.RateCreatureEliteHP
	case 2:
		return s.Config.RateCreatureRareEliteHP
	case 3:
		return s.Config.RateCreatureWorldBossHP
	case 4:
		return s.Config.RateCreatureRareHP
	default:
		return s.Config.RateCreatureEliteHP
	}
}

// creatureRankDamageMod mirrors Creature::_GetDamageMod (Creature.cpp:1583-1601):
// the rank-selected Rate.Creature.*.Damage value (World.cpp:565-569, defaults 1.0).
// Verbatim like creatureRankHealthMod: an operator-set 0/negative rate stands.
func (s *Server) creatureRankDamageMod(rank uint32) float64 {
	if s == nil {
		return 1
	}
	switch rank {
	case 0:
		return s.Config.RateCreatureNormalDamage
	case 1:
		return s.Config.RateCreatureEliteDamage
	case 2:
		return s.Config.RateCreatureRareEliteDamage
	case 3:
		return s.Config.RateCreatureWorldBossDamage
	case 4:
		return s.Config.RateCreatureRareDamage
	default:
		return s.Config.RateCreatureEliteDamage
	}
}

// creatureRankSpellDamageMod mirrors Creature::GetSpellDamageMod (Creature.cpp:1602-1620):
// the rank-selected Rate.Creature.*.SpellDamage value (World.cpp:575-579, defaults 1.0).
// The configured rate is verbatim (L6): config.Default/Load seed 1.0 for an
// unset key and NewServer defaults the whole Config, so a non-positive value
// here is an operator-set rate, exactly what C++ GetFloatConfig returns —
// clamping it to 1 silently overrode an explicit 0/negative rate.
func (s *Server) creatureRankSpellDamageMod(rank uint32) float64 {
	if s == nil {
		return 1
	}
	switch rank {
	case 0:
		return s.Config.RateCreatureNormalSpellDamage
	case 1:
		return s.Config.RateCreatureEliteSpellDamage
	case 2:
		return s.Config.RateCreatureRareEliteSpellDamage
	case 3:
		return s.Config.RateCreatureWorldBossSpellDamage
	case 4:
		return s.Config.RateCreatureRareSpellDamage
	default:
		return s.Config.RateCreatureEliteSpellDamage
	}
}

// creatureSpellDamageRankMod is the rank arm of Unit::SpellDamagePctDone
// (Unit.cpp:6766) for a non-pet creature caster, reached via
// SpellDamageBonusDone (Unit.cpp:6617): DoneTotalMod *= GetSpellDamageMod(rank).
// It returns 1.0 for pets (IsPet() excluded, Unit.cpp:6765-6766; the pet path
// is petDamagePctDone) and spells with SPELL_ATTR3_NO_DONE_BONUS /
// SPELL_ATTR6_LIMIT_PCT_DAMAGE_MODS (Unit.cpp:6744-6750). A totem with a
// resolvable owner recurses to the owner before this arm
// (Unit.cpp:6752-6756), so it reads 1.0 here; an ownerless totem falls
// through to its own legs and takes the rank arm like any non-pet
// creature — no blanket totem exclusion. The rest of the pct-done
// pipeline rides creatureSpellDamagePctDone below; this is the
// independent rank factor only.
func (s *Server) creatureSpellDamageRankMod(m *creatureMotion, spell wotlk.Spell) float64 {
	if s == nil || m == nil || motionIsPet(m) {
		return 1
	}
	if m.IsTotem {
		if _, ownerSess, ownerMotion := s.creatureActualOwner(m); ownerSess != nil || ownerMotion != nil {
			return 1
		}
	}
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 || spell.AttributesEx6&spellAttr6LimitPctDamageMods != 0 {
		return 1
	}
	return s.creatureRankSpellDamageMod(m.Rank)
}

// creatureDefaultSpellCoefficient mirrors Unit::CalculateDefaultCoefficient
// (Unit.cpp:11012-11040) for a creature caster, including the
// GetCastingTimeForBonus instant-cast arm (Unit.cpp:10882-10887): a non-pet
// creature spell whose effective casting time (CalcCastTime, or the duration
// for a channel) is 0 gets a 3500ms base — coefficient 1.0 x DotFactor —
// instead of the 1500ms clamp the player/pet path takes. heal applies the
// x1.88 healing factor (Unit.cpp:7592). The non-instant arm reuses the
// session twin's distribution logic (server-only reads) via a bare session.
func (s *Server) creatureDefaultSpellCoefficient(m *creatureMotion, spell wotlk.Spell, isDot, heal bool) float64 {
	dotFactor := 1.0
	duration := s.spellInfoDuration(spell)
	if isDot {
		if !isChanneledSpell(spell) && duration > 0 {
			dotFactor = float64(duration) / 15000.0
		}
		if ticks := s.serverSpellMaxTicks(spell); ticks > 0 {
			dotFactor /= float64(ticks)
		}
	}
	var castingTime uint32
	if isChanneledSpell(spell) {
		castingTime = uint32(duration)
	} else if s != nil {
		castingTime = (&session{server: s}).calcCastTimeForBonus(spell)
	}
	var coeff float64
	if castingTime == 0 && m != nil && !motionIsPet(m) && m.FlagsExtra&npcbotCreatureFlagMask == 0 {
		coeff = dotFactor // 3500 / 3500
	} else if s != nil {
		coeff = (&session{server: s}).defaultSpellDamageCoefficient(spell, isDot)
	}
	if heal {
		coeff *= 1.88
	}
	return coeff
}

// creatureSpellDoneCoefficient mirrors the coefficient selection of
// Unit::SpellDamageBonusDone / SpellHealingBonusDone (Unit.cpp:6693-6724,
// 7576-7605) for a creature caster: the spell_bonus_data row wins over the
// DBC EffectBonusCoefficient, a negative value falls back to the default
// coefficient (with the non-pet instant-cast 3500 arm), the level-penalty
// factor reads the caster motion's level, and SPELLMOD_BONUS_MULTIPLIER
// folds only through a non-nil modOwner — GetSpellModOwner is nil for a
// guardian/wild creature (Object.cpp:2246-2266), so the owner's bonus
// multiplier must not leak into guardian casts.
func (s *Server) creatureSpellDoneCoefficient(m *creatureMotion, spell wotlk.Spell, effIndex int, isDot, heal bool, modOwner *session) float64 {
	coeff := -1.0
	if effIndex >= 0 && effIndex < len(spell.Effects) {
		coeff = float64(spell.Effects[effIndex].BonusCoefficient)
	}
	if bonus, ok := s.spellBonusData(spell.ID); ok {
		c := bonus.direct
		if isDot {
			c = bonus.dot
		}
		if c < 0 {
			c = s.creatureDefaultSpellCoefficient(m, spell, isDot, heal)
		}
		coeff = c
	} else if coeff < 0 {
		coeff = s.creatureDefaultSpellCoefficient(m, spell, isDot, heal)
	}
	var level uint32
	if m != nil {
		level = m.Level
	}
	if modOwner != nil {
		coeff = modOwner.applySpellModFloat(spell, spellModBonusMultiplier, coeff*100) / 100
	}
	return coeff * spellCoefficientLevelFactor(spell, level)
}

// creatureVictimResolvable reports whether victimGUID resolves to a live
// unit (player session or creature motion on the caster's map/instance) —
// the !victim leg of Unit::SpellDamageBonusDone / SpellDamagePctDone
// (Unit.cpp:6600, 6741): an unresolvable victim takes no done leg at all.
func (s *Server) creatureVictimResolvable(m *creatureMotion, victimGUID uint64) bool {
	if s == nil || m == nil || victimGUID == 0 {
		return false
	}
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		return true
	}
	return s.findCreatureMotion(m.Map, m.InstanceID, victimGUID) != nil
}

// creatureVictimHealthLevel resolves the victim's health/max/level for the
// scripted pct arms (Test of Faith, Merciless Combat, Drain Soul, Ice
// Lance glyph). ok=false when the victim does not resolve.
func (s *Server) creatureVictimHealthLevel(m *creatureMotion, victimGUID uint64) (health, maxHealth, level uint32, ok bool) {
	if s == nil || m == nil || victimGUID == 0 {
		return 0, 0, 0, false
	}
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		return vs.player.Health, vs.player.MaxHealth, uint32(vs.player.Level), true
	}
	if vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID); vm != nil {
		return vm.Health, vm.MaxHealth, vm.Level, true
	}
	return 0, 0, 0, false
}

// creatureVictimAuras snapshots the victim's live auras (player session or
// creature store) for the scripted pct predicates.
func (s *Server) creatureVictimAuras(m *creatureMotion, victimGUID uint64) []*activeAura {
	if s == nil || m == nil || victimGUID == 0 {
		return nil
	}
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		return vs.loadedAuras()
	}
	vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID)
	if vm == nil {
		return nil
	}
	key := creatureAuraKeyForMotion(vm)
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	out := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		out = append(out, aura)
	}
	return out
}

// creatureVictimHasAuraStateNoArg mirrors victim->HasAuraState(misc) with
// no spellProto/caster (Unit.cpp:6787, 5946-5970): the
// ABILITY_IGNORE_AURASTATE bypass and the per-caster filter both require a
// caster, so the raw UNIT_FIELD_AURASTATE bit decides — a per-caster state
// granted by any caster reads true. This is the 303 versus-aurastate
// predicate; the spell/caster-filtered creatureSpellTargetHasAuraState is
// the CheckTarget read and must not serve here.
func (s *Server) creatureVictimHasAuraStateNoArg(m *creatureMotion, victimGUID uint64, state uint32) bool {
	if s == nil || m == nil || state == auraStateNone || victimGUID == 0 {
		return false
	}
	bit := uint32(1) << (state - 1)
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		return vs.unitAuraStateMask()&bit != 0
	}
	vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID)
	if vm == nil {
		return false
	}
	return s.creatureAuraStateMaskFor(creatureAuraKeyForMotion(vm), vm.Health, vm.MaxHealth)&bit != 0
}

// creatureActualOwner resolves the caster's actual owner
// (Unit::GetOwner, Object.cpp:2203-2206 — the UNIT_FIELD_SUMMONEDBY
// read, motionOwnerGUID, charm-proof) as a player session or a
// creature motion, separate from the spell-mod owner
// (GetSpellModOwner, pet/totem-only): a guardian/temp-summon's owner
// and a creature-cast totem's owner resolve here even though their
// spell-mod owner is nil. Both nil means GetOwner() is null (no owner,
// or the owner is not in the world) and owner-or-self reads self.
func (s *Server) creatureActualOwner(m *creatureMotion) (ownerGUID uint64, ownerSess *session, ownerMotion *creatureMotion) {
	if s == nil || m == nil {
		return 0, nil, nil
	}
	ownerGUID = motionOwnerGUID(m)
	if ownerGUID == 0 {
		return 0, nil, nil
	}
	// ObjectAccessor::GetUnit is map/instance scoped: an owner player on
	// another map/instance reads null, like the creature-owner leg below.
	if sess := s.findSessionByGUID(ownerGUID); sess != nil && sess.player != nil &&
		sess.player.Map == m.Map && sess.player.InstanceID == m.InstanceID {
		return ownerGUID, sess, nil
	}
	return ownerGUID, nil, s.findCreatureMotion(m.Map, m.InstanceID, ownerGUID)
}

// creatureScriptSource is the resolved owner-or-self script source
// (Unit.cpp:6617, 6794, 7506, 7659: Unit const* owner = GetOwner() ?
// GetOwner() : this) for a creature caster: the OVERRIDE_CLASS_SCRIPTS
// list from the player owner's session, the creature owner's store, or
// the caster's own store when wild / the owner is unresolvable, plus
// the effective owner's identity for the owner-read exceptions (Ice
// Lance glyph/level, Glacier Rot diseases).
type creatureScriptSource struct {
	override    []classScriptAura
	ownerGUID   uint64
	ownerSess   *session
	ownerMotion *creatureMotion // nil when ownerSess carries the owner
	ownerLevel  uint32
}

// creatureOwnerOrSelfScriptSource resolves creatureScriptSource for m.
// fallbackOwner serves only a motion whose owner GUID was never stamped
// (the pet path's owner session); a stamped-but-unresolvable owner
// reads self, like C++ GetOwner() == nullptr.
func (s *Server) creatureOwnerOrSelfScriptSource(m *creatureMotion, spell wotlk.Spell, fallbackOwner *session) creatureScriptSource {
	if s == nil || m == nil {
		return creatureScriptSource{}
	}
	ownerGUID, ownerSess, ownerMotion := s.creatureActualOwner(m)
	if ownerGUID == 0 && fallbackOwner != nil && fallbackOwner.player != nil {
		return creatureScriptSource{
			override:   fallbackOwner.overrideClassScriptAuras(spell),
			ownerGUID:  fallbackOwner.playerGUID,
			ownerSess:  fallbackOwner,
			ownerLevel: uint32(fallbackOwner.player.Level),
		}
	}
	if ownerSess != nil {
		return creatureScriptSource{
			override:   ownerSess.overrideClassScriptAuras(spell),
			ownerGUID:  ownerGUID,
			ownerSess:  ownerSess,
			ownerLevel: uint32(ownerSess.player.Level),
		}
	}
	if ownerMotion != nil {
		return creatureScriptSource{
			override:    s.creatureOverrideClassScriptAuras(creatureAuraKeyForMotion(ownerMotion), spell),
			ownerGUID:   ownerGUID,
			ownerMotion: ownerMotion,
			ownerLevel:  ownerMotion.Level,
		}
	}
	return creatureScriptSource{
		override:    s.creatureOverrideClassScriptAuras(creatureAuraKeyForMotion(m), spell),
		ownerGUID:   m.GUID,
		ownerMotion: m,
		ownerLevel:  m.Level,
	}
}

// gatedOverrideFlatDamage sums the flat done-scripted OVERRIDE set
// (Unit.cpp:6617-6637) through the Same Effect Stack Rule:
// GetTotalAuraModifier's predicate is affected-on-spell (already
// filtered by the override scan) plus the misc set, and grouped
// candidates contribute only the strongest (Unit.cpp:4831-4856).
func gatedOverrideFlatDamage(server *Server, override []classScriptAura) int32 {
	var filtered []classScriptAura
	for _, ae := range override {
		switch ae.misc {
		case 4418, 4554, 4555, 5142, 5147, 5148, 6008, 8627:
			filtered = append(filtered, ae)
		}
	}
	var flat int32
	for _, ae := range (&session{server: server}).sameEffectGatedMiscAmounts(auraOverrideClassScripts, filtered) {
		flat += ae.amount
	}
	return flat
}

// healingFlatScriptedSum sums the flat healing OVERRIDE arms
// (Unit.cpp:7505-7519). C++ loops the owner's list raw here — no
// GetTotalAuraModifier, so no same-effect gating.
func healingFlatScriptedSum(override []classScriptAura) int32 {
	var flat int32
	for _, ae := range override {
		switch ae.misc {
		case 4415, 4953, 3736:
			flat += ae.amount
		}
	}
	return flat
}

// creatureOverrideClassScriptAuras is the creature-store twin of
// session.overrideClassScriptAuras: the caster's own live
// SPELL_AURA_OVERRIDE_CLASS_SCRIPTS effects whose granting spell is
// affected on spell (AuraEffect::IsAffectedOnSpell). C++ reads the scripts
// from owner-or-self (Unit.cpp:6618, 6794, 7506, 7659), so a wild creature
// (no owner) reads its own store; an owned creature reads the owner's
// session via the existing session table instead.
func (s *Server) creatureOverrideClassScriptAuras(key creatureAuraKey, spell wotlk.Spell) []classScriptAura {
	if s == nil || s.Data == nil || key.GUID == 0 {
		return nil
	}
	s.auraMu.Lock()
	auras := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		auras = append(auras, aura)
	}
	s.auraMu.Unlock()
	var out []classScriptAura
	for _, aura := range auras {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		// Mirror session.overrideClassScriptAuras exactly: live
		// effect-0 amount, then the stored-amount leg, then the raw
		// DBC base (BasePoints -1 is the no-value sentinel).
		eff0 := int32(0)
		if len(auraSpell.Effects) > 0 {
			if len(aura.Amounts) > 0 {
				eff0 = aura.Amounts[0]
			}
			if eff0 == 0 && len(aura.BaseAmounts) > 0 && aura.BaseAmounts[0] == 0 {
				eff0 = int32(aura.Amount)
			}
			if eff0 == 0 && len(aura.BaseAmounts) > 0 && aura.BaseAmounts[0] == 0 && auraSpell.Effects[0].BasePoints != -1 {
				eff0 = auraSpell.Effects[0].BasePoints
			}
		}
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if !spellEffectIsAuraEffect(eff) || eff.Aura != auraOverrideClassScripts {
				continue
			}
			if !spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, eff.SpellClassMask, spell) {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == auraOverrideClassScripts && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && eff.BasePoints != -1 {
				amount = eff.BasePoints
			}
			out = append(out, classScriptAura{spellID: aura.SpellID, misc: eff.MiscValue, amount: amount, eff0: eff0})
		}
	}
	return out
}

// creatureCasterAuraEffectAmount reads one live aura effect amount from
// the creature store by spell id + effect index (Unit::GetAuraEffect
// spell-id arm), falling back to the DBC base on a zero stored amount.
func (s *Server) creatureCasterAuraEffectAmount(key creatureAuraKey, spellID uint32, effIndex int) (int32, bool) {
	if s == nil || s.Data == nil || key.GUID == 0 || effIndex < 0 {
		return 0, false
	}
	s.auraMu.Lock()
	aura := s.activeCreatureAuras[key][spellID]
	s.auraMu.Unlock()
	if aura == nil || aura.Stopped || effIndex >= len(aura.Amounts) || aura.EffectMask&(1<<uint(effIndex)) == 0 {
		return 0, false
	}
	amount := aura.Amounts[effIndex]
	if amount == 0 {
		if asp, found, err := s.Data.Spell(spellID); err == nil && found && effIndex < len(asp.Effects) {
			amount = asp.Effects[effIndex].BasePoints
		}
	}
	return amount, true
}

// creatureFloatDoneCompose is the float composition tail of
// Unit::SpellDamageBonusDone / SpellHealingBonusDone (Unit.cpp:6729-6735,
// 7619-7628): tmpDamage stays float through the mod-owner spellmod and the
// clamp/truncation run once, at the return. applySpellmod=false is the
// DmgClass-NONE-no-row / potion shape: pct only, never the spellmod tail.
func creatureFloatDoneCompose(spell wotlk.Spell, base uint32, flat int32, pct float64, modOwner *session, op uint8, applySpellmod bool, botMult float64) uint32 {
	tmp := float64(int32(base)+flat) * pct
	if applySpellmod && modOwner != nil {
		tmp = modOwner.applySpellModFloat(spell, op, tmp)
	}
	// NpcBot healing multiplier (Unit.cpp:7627-7629, bot_ai.cpp:5155):
	// after the spellmod, before the clamp/trunc; 1 for non-bot
	// casters and for the damage compose caller.
	tmp *= botMult
	if tmp < 0 {
		tmp = 0
	}
	return uint32(tmp)
}

// creatureSpellDamagePctDone mirrors Unit::SpellDamagePctDone
// (Unit.cpp:6738-7050) for a creature caster over the creature aura store:
// the rank arm (non-pet only, Unit.cpp:6765-6766), the school
// MOD_DAMAGE_PERCENT_DONE (79) arm (Unit.cpp:6771-6779, non-player twin),
// versus (168, Unit.cpp:6783) and versus-aurastate (303,
// Unit.cpp:6786-6791), then the owner-scoped OVERRIDE_CLASS_SCRIPTS / family
// table when the caster has a player owner (Unit.cpp:6794-6795 — a guardian
// reads its owner's scripts); a wild creature reads its own store
// (owner-or-self). Totems recurse to the owner when one exists
// (Unit.cpp:6752-6756) and fall through to their own legs otherwise.
// ATTR3 / LIMIT_PCT skip the leg (Unit.cpp:6744-6749); an unresolvable
// victim returns 1.0 (Unit.cpp:6741).
func (s *Server) creatureSpellDamagePctDone(ctx context.Context, m *creatureMotion, spell wotlk.Spell, victimGUID uint64) float64 {
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 || spell.AttributesEx6&spellAttr6LimitPctDamageMods != 0 {
		return 1.0
	}
	if s == nil || m == nil {
		return 1.0
	}
	// Unit.cpp:6741: !victim returns 1.0 — no done leg at all.
	if !s.creatureVictimResolvable(m, victimGUID) {
		return 1.0
	}
	if m.IsTotem {
		// Actual owner, not spell-mod owner: a creature-cast totem
		// recurses into the creature funnel on its owner motion
		// (Unit.cpp:6752-6756), a player totem into the player
		// funnel. No resolvable owner: fall through to the totem's
		// own legs (rank arm included).
		_, ownerSess, ownerMotion := s.creatureActualOwner(m)
		if ownerSess != nil {
			target, _ := ownerSess.getCombatTarget(ctx, victimGUID)
			return ownerSess.spellDamagePctDone(ctx, spell, victimGUID, target)
		}
		if ownerMotion != nil {
			return s.creatureSpellDamagePctDone(ctx, ownerMotion, spell, victimGUID)
		}
	}
	mod := s.creatureSpellDamageRankMod(m, spell)
	key := creatureAuraKeyForMotion(m)
	if key.GUID != 0 {
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, auraModDamagePercentDone, uint32(spell.SchoolMask)) {
			mod *= 1 + float64(amt)/100
		}
		if typMask, _ := s.creatureTargetCreatureTypeMask(ctx, m, victimGUID); typMask != 0 {
			for _, amt := range creatureAuraModifiersByMiscMask(s, key, auraModDamageDoneVersus, typMask) {
				mod *= 1 + float64(amt)/100
			}
		}
		// 303 versus-aurastate (Unit.cpp:6786-6791 + 4858-4883):
		// the predicate is victim->HasAuraState(misc) with NO
		// spell/caster — no ABILITY_IGNORE_AURASTATE bypass, no
		// per-caster filter — and it runs FIRST; the Same Effect
		// Stack Rule gates only the predicate-matching subset.
		var versusState []classScriptAura
		for _, ae := range petAuraTypeMiscAmountsRaw(s, key, auraModDamageDoneVersusAurastate) {
			if s.creatureVictimHasAuraStateNoArg(m, victimGUID, uint32(ae.misc)) {
				versusState = append(versusState, ae)
			}
		}
		for _, ae := range (&session{server: s}).sameEffectGatedMiscAmounts(auraModDamageDoneVersusAurastate, versusState) {
			mod *= 1 + float64(ae.amount)/100
		}
	}
	// Scripted arms: OVERRIDE table from owner-or-self, family switch
	// from the caster (Unit.cpp:6794-7050), for wild, player-owned and
	// creature-owned casters alike.
	return s.creatureCasterDamagePctClassScripts(m, spell, victimGUID, mod, nil)
}

// creatureCasterDamagePctClassScripts mirrors the scripted arms of
// Unit::SpellDamagePctDone (Unit.cpp:6794-7050) for a creature caster:
// the OVERRIDE_CLASS_SCRIPTS misc table reads owner-or-self
// (Unit.cpp:6794 — player owner session, creature owner store, or the
// caster's own store when wild), while the family switch reads the
// CASTER (dummy/glyph auras on the caster, victim queries matched by
// the caster GUID). The owner-read exceptions are Ice Lance
// glyph/level (Unit.cpp:6920), Glacier Rot diseases by owner
// (Unit.cpp:7043) and Shadow Bite DoTs by owner (Unit.cpp:7020).
// fallbackOwner is the pet path's owner session for an unstamped
// motion. Victim predicates mirror the session table
// (spellDamagePctClassScripts) with the creature as caster.
func (s *Server) creatureCasterDamagePctClassScripts(m *creatureMotion, spell wotlk.Spell, victimGUID uint64, mod float64, fallbackOwner *session) float64 {
	key := creatureAuraKeyForMotion(m)
	src := s.creatureOwnerOrSelfScriptSource(m, spell, fallbackOwner)
	addPct := func(amt int32) { mod *= 1 + float64(amt)/100 }
	victimAuras := s.creatureVictimAuras(m, victimGUID)
	victimHealthless35 := s.creatureSpellTargetHasAuraState(m, spell, victimGUID, auraStateHealthless35Pct)
	for _, ae := range src.override {
		switch ae.misc {
		case 4920, 4919, 6917, 6926, 6928: // Molten Fury / Death's Embrace (victim side)
			if victimHealthless35 {
				addPct(ae.amount)
			}
		case 6916, 6925, 6927: // Death's Embrace (caster side)
			if s.creatureCasterHasAuraState(m, spell, auraStateHealthless20Pct) {
				addPct(ae.amount)
			}
		case 5481: // Starfire Bonus: Moonfire on the victim
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyDruid, 0x200002, 0, 0, 0); ok {
				addPct(ae.amount)
			}
		case 7277: // Tundra Stalker / Merciless Combat
			iconID := uint32(0)
			if s.Data != nil {
				if asp, found, err := s.Data.Spell(ae.spellID); err == nil && found {
					iconID = asp.SpellIconID
				}
			}
			if iconID == 2656 { // Merciless Combat: !HealthAbovePct(35)
				if health, maxHealth, _, ok := s.creatureVictimHealthLevel(m, victimGUID); ok && maxHealth > 0 &&
					uint64(health)*100 <= uint64(maxHealth)*35 {
					addPct(ae.amount)
				}
			} else if s.creatureSpellTargetHasAura(m, victimGUID, 55095) { // Frost Fever
				addPct(ae.amount)
			}
		case 7293: // Rage of Rivendare: rank*2% with a DK disease on the victim
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyDeathKnight, 0, 0x02000000, 0, 0); ok {
				rank := uint32(1)
				if s.Data != nil {
					if cost, err := s.Data.TalentSpellCost(ae.spellID); err == nil && cost > 0 {
						rank = cost
					}
				}
				addPct(int32(rank * 2))
			}
		case 7377: // Twisted Faith: Shadow Word: Pain on the victim
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyPriest, 0x8000, 0, 0, m.GUID); ok {
				addPct(ae.amount)
			}
		case 7598, 7599, 7600, 7601, 7602: // Marked for Death: Hunter's Mark
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraModStalked, spellFamilyHunter, 0x400, 0, 0, 0); ok {
				addPct(ae.amount)
			}
		case 6427, 6428, 6579, 6580: // Dirty Deeds (6579/6580 spell-funnel only)
			if victimHealthless35 {
				addPct(-ae.eff0)
			}
		case 4992, 4993: // Soul Siphon: step x affliction-dot stacks, capped
			addPct(s.creatureSoulSiphonPct(victimAuras, ae, m.Level))
		}
	}
	switch spell.SpellFamilyName {
	case spellFamilyMage:
		if spell.SpellIconID == 186 { // Ice Lance
			if s.creatureSpellTargetHasAuraState(m, spell, victimGUID, auraStateFrozen) {
				// Glyph of Ice Lance (56377) + level read the OWNER
				// (Unit.cpp:6920: owner->HasAura, victim level >
				// owner level), not the caster.
				hasGlyph := false
				if src.ownerSess != nil {
					hasGlyph = src.ownerSess.hasAura(56377)
				} else if src.ownerMotion != nil {
					_, hasGlyph = s.creatureCasterAuraEffectAmount(creatureAuraKeyForMotion(src.ownerMotion), 56377, 0)
				}
				if hasGlyph {
					if _, _, victimLevel, ok := s.creatureVictimHealthLevel(m, victimGUID); ok && victimLevel > src.ownerLevel {
						mod *= 4.0
					} else {
						mod *= 3.0
					}
				} else {
					mod *= 3.0
				}
			}
		}
		// Torment the Weak: victim snared/slowed + icon-3263 DUMMY
		// aura. C++ scans GetAuraEffectsByType(SPELL_AURA_DUMMY) by
		// icon only (Unit.cpp:6935-6943) — the dummy spell's family
		// is not read, unlike GetDummyAuraEffect's other callers.
		if spell.SpellFamilyFlags[0]&0x20600021 != 0 || spell.SpellFamilyFlags[1]&0x9000 != 0 {
			if s.creatureVictimHasAuraWithMechanic(victimAuras, (1<<mechanicSnare)|(1<<mechanicSlowAttack)) {
				if amt, ok := s.creatureDummyAuraAmountByIconAnyFamily(key, 3263, 0); ok {
					addPct(amt)
				}
			}
		}
	case spellFamilyPriest:
		if spell.SpellFamilyFlags[0]&0x800000 != 0 { // Mind Flay
			if amt, ok := s.creatureCasterAuraEffectAmount(key, 55687, 0); ok {
				if _, has := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyPriest, 0x8000, 0, 0, m.GUID); has {
					addPct(amt)
				}
			}
			// Twisted Faith Mind Flay part: OVERRIDE icon 2848 eff1.
			if amt, ok := s.creatureAuraEffectAmountByFamilyIcon(key, auraOverrideClassScripts, spellFamilyPriest, 2848, 1); ok {
				if _, has := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyPriest, 0x8000, 0, 0, m.GUID); has {
					addPct(amt)
				}
			}
		} else if spell.SpellFamilyFlags[0]&0x80 != 0 { // Smite
			if amt, ok := s.creatureCasterAuraEffectAmount(key, 55692, 0); ok {
				if _, has := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyPriest, 0x100000, 0, 0, m.GUID); has {
					addPct(amt)
				}
			}
		} else if spell.SpellFamilyFlags[1]&0x2 != 0 { // Shadow Word: Death
			if amt, ok := s.creatureCasterAuraEffectAmount(key, 55682, 1); ok &&
				s.creatureVictimHasAuraStateNoArg(m, victimGUID, auraStateHealthless35Pct) {
				addPct(amt)
			}
		}
	case spellFamilyDruid:
		if spell.SpellFamilyFlags[0]&0x100 != 0 { // Thorns: Brambles (ranked 16836)
			s.auraMu.Lock()
			casterAuras := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
			for _, aura := range s.activeCreatureAuras[key] {
				casterAuras = append(casterAuras, aura)
			}
			s.auraMu.Unlock()
			if amt, ok := s.rankedAuraEffectAmount(casterAuras, 16836, 0, 0); ok {
				addPct(amt)
			}
		}
	case spellFamilyWarlock:
		if spell.SpellFamilyFlags[1]&0x20040 != 0 { // Fire and Brimstone
			// HasAuraState(CONFLAGRATE, nullptr, this): per-caster
			// filter runs, the spell bypass does not — the filtered
			// twin with a zero spell carries exactly that shape only
			// if it skips the bypass; creatureSpellTargetHasAuraState
			// runs the bypass on the real spell, so read the victim
			// auras directly for a conflagrate-state aura by self.
			if s.creatureVictimHasPerCasterAuraState(victimAuras, auraStateConflagrate, m.GUID) {
				if amt, ok := s.creatureDummyAuraAmountByIconEffIndex(key, spellFamilyWarlock, 3173, 0); ok {
					addPct(amt)
				}
			}
		}
		if spell.SpellFamilyFlags[0]&0x4000 != 0 { // Drain Soul
			if health, maxHealth, _, ok := s.creatureVictimHealthLevel(m, victimGUID); ok && maxHealth > 0 &&
				float64(health)/float64(maxHealth) <= 0.25 {
				mod *= 4.0
			}
		}
	case spellFamilyPaladin:
		if spell.SpellFamilyFlags[1]&0x400000 != 0 && spell.SpellIconID == 2292 {
			for _, aura := range victimAuras {
				if aura == nil || aura.Stopped || aura.CasterGUID != m.GUID {
					continue
				}
				if aura.SpellID == 31803 || aura.SpellID == 53742 {
					stacks := int32(aura.StackCount)
					if stacks == 0 {
						stacks = 1
					}
					addPct(10 * stacks)
					break
				}
			}
		}
	case spellFamilyHunter:
		if spell.SpellFamilyFlags[1]&0x1 != 0 { // Steady Shot glyph
			if amt, ok := s.creatureCasterAuraEffectAmount(key, 56826, 0); ok {
				if _, has := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyHunter, 0x4000, 0, 0, m.GUID); has {
					addPct(amt)
				}
			}
		}
	case spellFamilyDeathKnight:
		if spell.SpellFamilyFlags[0]&0x2 != 0 { // Icy Touch: Improved Icy Touch
			if amt, ok := s.creatureDummyAuraAmountByIconEffIndex(key, spellFamilyDeathKnight, 2721, 0); ok {
				addPct(amt)
			}
		}
		if spell.SpellFamilyFlags[0]&0x2 != 0 || spell.SpellFamilyFlags[1]&0x6 != 0 { // Glacier Rot
			// Glacier Rot dummy reads the caster; the diseases read
			// the OWNER (Unit.cpp:7043: GetDiseasesByCaster(owner)).
			if amt, ok := s.creatureDummyAuraAmountByIconEffIndex(key, spellFamilyDeathKnight, 196, 0); ok &&
				s.creatureVictimDiseasesByCaster(victimAuras, src.ownerGUID) > 0 {
				addPct(amt)
			}
		}
	}
	// Shadow Bite (Unit.cpp:7019-7022): a true pet's warlock spell
	// gains 15% per DoT the victim carries from the pet's owner
	// (GetOwnerGUID, the summoned-by read).
	if motionIsPet(m) && spell.SpellFamilyName == spellFamilyWarlock && spell.SpellFamilyFlags[1]&0x00400000 != 0 {
		ownerGUID := motionOwnerGUID(m)
		if ownerGUID == 0 && fallbackOwner != nil {
			ownerGUID = fallbackOwner.playerGUID
		}
		target := combatTarget{GUID: victimGUID, Map: m.Map, InstanceID: m.InstanceID}
		if dots := s.countDoTsByCaster(target, ownerGUID); dots > 0 {
			mod *= 1 + float64(dots)*0.15
		}
	}
	return mod
}

// creatureSoulSiphonPct is the creature-victim twin of soulSiphonPct
// (Unit.cpp:6809-6833) over a victim aura snapshot.
func (s *Server) creatureSoulSiphonPct(victimAuras []*activeAura, ae classScriptAura, casterLevel uint32) int32 {
	if s == nil || s.Data == nil {
		return 0
	}
	maxPercent := ae.amount
	// Unit.cpp:6819: stepPercent is CalculateSpellDamage(spellInfo,
	// EFFECT_0) — the granting spell's effect-0 CalcValue at the
	// CASTER's level, not the live effect-0 aura amount (ae.eff0).
	stepPercent := int32(0)
	if grant, found, err := s.Data.Spell(ae.spellID); err == nil && found && len(grant.Effects) > 0 {
		stepPercent = grant.Effects[0].CalcValueForLevel(grant, casterLevel)
	}
	if maxPercent <= 0 || stepPercent <= 0 {
		return 0
	}
	var modPercent int32
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if auraSpell.SpellFamilyName != spellFamilyWarlock ||
			(auraSpell.SpellFamilyFlags[1]&0x0004071B == 0 && auraSpell.SpellFamilyFlags[0]&0x8044C402 == 0) {
			continue
		}
		stacks := int32(aura.StackCount)
		if stacks <= 0 {
			stacks = 1
		}
		modPercent += stepPercent * stacks
		if modPercent >= maxPercent {
			modPercent = maxPercent
			break
		}
	}
	return modPercent
}

// creatureVictimHasAuraWithMechanic mirrors Unit::HasAuraWithMechanic
// (Unit.cpp:4727-4742) over a victim aura snapshot.
func (s *Server) creatureVictimHasAuraWithMechanic(victimAuras []*activeAura, mechanicMask uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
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

// creatureVictimHasPerCasterAuraState mirrors the per-caster leg of
// Unit::HasAuraState(flag, nullptr, caster) (Unit.cpp:5957-5965): a
// per-caster state aura on the victim applied by casterGUID.
func (s *Server) creatureVictimHasPerCasterAuraState(victimAuras []*activeAura, state uint32, casterGUID uint64) bool {
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			continue
		}
		if spellAuraStateOf(s, aura.SpellID) == state {
			return true
		}
	}
	return false
}

// creatureVictimDiseasesByCaster mirrors Unit::GetDiseasesByCaster
// (Unit.cpp:4776) over a victim aura snapshot: per-effect count of
// PERIODIC_DAMAGE / LINKED disease effects cast by casterGUID.
func (s *Server) creatureVictimDiseasesByCaster(victimAuras []*activeAura, casterGUID uint64) uint32 {
	if s == nil || s.Data == nil {
		return 0
	}
	var diseases uint32
	for _, aura := range victimAuras {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.DispelType != dispelDisease {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if !spellEffectIsAuraEffect(eff) {
				continue
			}
			if eff.Aura == spellAuraPeriodicDamage || eff.Aura == spellAuraLinked {
				diseases++
			}
		}
	}
	return diseases
}

// creatureAuraEffectAmountByFamilyIcon is the creature-store twin of
// session.auraEffectAmountByFamilyIcon: first live effect of auraType
// whose spell matches family+icon with no family flags, at effIndex.
func (s *Server) creatureAuraEffectAmountByFamilyIcon(key creatureAuraKey, auraType, family, iconID uint32, effIndex int) (int32, bool) {
	if s == nil || s.Data == nil || key.GUID == 0 || effIndex < 0 {
		return 0, false
	}
	s.auraMu.Lock()
	auras := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		auras = append(auras, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range auras {
		if aura == nil || aura.Stopped || aura.EffectMask&(1<<uint(effIndex)) == 0 {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != family || auraSpell.SpellIconID != iconID {
			continue
		}
		if auraSpell.SpellFamilyFlags[0] != 0 || auraSpell.SpellFamilyFlags[1] != 0 || auraSpell.SpellFamilyFlags[2] != 0 {
			continue
		}
		if effIndex >= len(aura.Amounts) || effIndex >= len(auraSpell.Effects) {
			continue
		}
		eff := auraSpell.Effects[effIndex]
		if !spellEffectIsAuraEffect(eff) || eff.Aura != auraType {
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

// creatureDummyAuraAmountByIconAnyFamily is
// creatureDummyAuraAmountByIconEffIndex (lua_aura.go) without the
// spell-family gate: Unit::SpellDamagePctDone's Torment the Weak arm
// scans SPELL_AURA_DUMMY effects by icon alone (Unit.cpp:6935-6943),
// so a non-mage dummy aura carrying icon 3263 still counts. The
// no-family-flags and exact-effect-index gates of the family twin
// are kept, scoping the change to the family read only.
func (s *Server) creatureDummyAuraAmountByIconAnyFamily(key creatureAuraKey, iconID uint32, effIndex int) (int32, bool) {
	if s == nil || s.Data == nil || key.GUID == 0 || effIndex < 0 {
		return 0, false
	}
	s.auraMu.Lock()
	auras := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		auras = append(auras, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellIconID != iconID {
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

// creatureVictimDamageTakenFlat is the Server-level twin of
// session.victimDamageTakenFlat: the victim's SPELL_AURA_MOD_DAMAGE_TAKEN
// (14) advertised-benefit arm (Unit.cpp:6682), skipped for weapon-damage
// spells (Unit.cpp:7996).
func (s *Server) creatureVictimDamageTakenFlat(m *creatureMotion, spell wotlk.Spell, victimGUID uint64) int32 {
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	if s == nil || m == nil || spell.SchoolMask == 0 || (spellHasWeaponDamageEffect(spell) && !spellHasSchoolOrLeechDamage(spell)) {
		return 0
	}
	var total int32
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		for _, amt := range vs.auraTypeModifiersByMiscMask(auraModDamageTaken, spell.SchoolMask) {
			total += amt
		}
		return total
	}
	if vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID); vm != nil {
		for _, amt := range creatureAuraModifiersByMiscMask(s, creatureAuraKeyForMotion(vm), auraModDamageTaken, spell.SchoolMask) {
			total += amt
		}
	}
	return total
}

// creatureSpellDamageDoneFlat mirrors the DoneTotal accumulation of
// Unit::SpellDamageBonusDone (Unit.cpp:6612-6728) for a creature caster:
// the advertised benefit — the caster's own MOD_DAMAGE_DONE (13) school
// fold (SpellBaseDamageBonusDone, Unit.cpp:7134-7136), the victim's
// MOD_DAMAGE_TAKEN (14) arm and the guardian GetBonusDamage arm
// (Unit.cpp:6681-6683, owner session required) — scaled per damage effect
// by the done coefficient, plus the flat owner OVERRIDE_CLASS_SCRIPTS set,
// the caster's MOD_FLAT_SPELL_DAMAGE_VERSUS (180) arm and the owner's
// ap_bonus arm. effIndex >= 0 selects the single-effect coefficient (the
// C++ per-effect call); effIndex < 0 aggregates over the spell's
// school-damage/leech effects (weapon-damage effects never call
// SpellDamageBonusDone in C++). The wild-creature AP arm scales the
// victim's 165/127 attacker-bonus sum plus creatureBaseAttackPower; the
// Impurity arm is player-only in C++.
func (s *Server) creatureSpellDamageDoneFlat(ctx context.Context, m *creatureMotion, spell wotlk.Spell, victimGUID uint64, effIndex int, isDot bool) int32 {
	spell.SchoolMask = normalizeSchoolMask(spell.SchoolMask)
	if s == nil || m == nil {
		return 0
	}
	// Unit.cpp:6600: !victim returns pdamage untouched, so the flat leg
	// contributes nothing for an unresolvable victim.
	if !s.creatureVictimResolvable(m, victimGUID) {
		return 0
	}
	// Actual owner (GetOwner), separate from spell-mod owner: a
	// guardian/temp-summon's player owner resolves here even though
	// its spell-mod owner is nil, and a charmed caster's owner is the
	// summoned-by unit, not the charmer.
	_, owner, _ := s.creatureActualOwner(m)
	modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
	advertised := int32(0)
	for _, amt := range creatureAuraModifiersByMiscMask(s, creatureAuraKeyForMotion(m), spellAuraModDamageDone, uint32(spell.SchoolMask)) {
		advertised += amt
	}
	// SpellBaseDamageBonusDone npcbot arm (Unit.cpp:7138-7140): bot
	// spell power joins the advertised benefit on magic schools
	// (SPELL_SCHOOL_MASK_MAGIC 0x7E).
	if spell.SchoolMask&0x7E != 0 {
		advertised += int32(s.creatureSpellPower(m))
	}
	advertised += s.creatureVictimDamageTakenFlat(m, spell, victimGUID)
	// Guardian GetBonusDamage (Unit.cpp:6681-6683) rides whenever the
	// caster is UNIT_MASK_GUARDIAN and its player owner resolves,
	// regardless of spell-mod ownership (guardianBonusSpellDamage
	// carries the mask gate). A creature/offline owner leaves the
	// stored bonusDamage unmodeled (C++ sets it only from a player
	// owner, StatSystem.cpp:1395).
	if owner != nil {
		advertised += owner.guardianBonusSpellDamage(m)
	}
	var flat int32
	if advertised != 0 {
		if effIndex >= 0 {
			flat += int32(float64(advertised) * s.creatureSpellDoneCoefficient(m, spell, effIndex, isDot, false, modOwner))
		} else {
			// Aggregate over the spell's damage effects. Weapon-damage
			// effects never call SpellDamageBonusDone in C++
			// (EffectWeaponDmg, SpellEffects.cpp:3171, runs the melee
			// funnel), so they contribute no advertised leg; a
			// zero/negative CalcValue damage effect still takes its
			// flat leg (C++ calls per effect regardless of base).
			for i, effect := range spell.Effects {
				switch effect.Effect {
				case spellEffectSchoolDamage, spellEffectHealthLeech:
					flat += int32(float64(advertised) * s.creatureSpellDoneCoefficient(m, spell, i, isDot, false, modOwner))
				}
			}
		}
	}
	// Flat scripted set from owner-or-self unconditional
	// (Unit.cpp:6617-6618): wild reads its own store, player-owned
	// the owner's session, creature-owned the owner's store —
	// same-effect gated (gatedOverrideFlatDamage).
	flat += gatedOverrideFlatDamage(s, s.creatureOwnerOrSelfScriptSource(m, spell, nil).override)
	if spell.AttributesEx6&spellAttr6LimitPctDamageMods == 0 {
		if typMask, _ := s.creatureTargetCreatureTypeMask(ctx, m, victimGUID); typMask != 0 {
			for _, amt := range creatureAuraModifiersByMiscMask(s, creatureAuraKeyForMotion(m), auraModFlatSpellDamageVersus, typMask) {
				flat += amt
			}
		}
	}
	// AP arm (Unit.cpp:6684-6706): with a spell_bonus_data row,
	// ap_bonus/ap_dot_bonus scales APbonus — the victim's 165/127
	// attacker-bonus auras (attType ranged only for a ranged-weapon
	// spell whose DmgClass is not melee, Unit.cpp:6688) plus the
	// caster's GetTotalAttackPowerValue(attType). The Impurity
	// ApCoeffMod arm is player-only (Unit.cpp:6653).
	if bonus, ok := s.spellBonusData(spell.ID); ok {
		coeff := bonus.apDirect
		if isDot {
			coeff = bonus.apDot
		}
		if coeff > 0 {
			ranged := isRangedWeaponSpell(spell) && spell.DefenseType != spellDamageClassMelee
			victimBonusAura := uint32(spellAuraMeleeAttackPowerAttackerBonus)
			if ranged {
				victimBonusAura = uint32(spellAuraRangedAttackPowerAttackerBonus)
			}
			var ap float64
			if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
				for _, amt := range vs.gatedAuraModifierAmounts(victimBonusAura, vs.auraModifierCandidatesFiltered(victimBonusAura, nil)) {
					ap += float64(amt)
				}
			} else if vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID); vm != nil {
				ap += float64(creatureAuraModifierSum(s, creatureAuraKeyForMotion(vm), victimBonusAura))
			}
			switch {
			case ranged:
				// Ranged fields keep the creature load values plus
				// aura-124/167 folds for every creature caster
				// (Guardian ranged update early-returns,
				// StatSystem.cpp:1388-1389).
				ap += s.creatureRangedAttackPower(ctx, m)
			case m.IsGuardian || motionIsPet(m):
				// Guardian composition (val + owner bonusAP); a nil
				// owner session keeps the val/aura arms.
				if total, _, _, _ := s.petGuardianAttackPower(owner, m); total != 0 {
					ap += total
				}
			default:
				// Wild or owned non-guardian: the caster creature's
				// own total attack power, not the guardian formula.
				ap += s.creatureBaseAttackPower(ctx, m)
			}
			flat += int32(coeff * ap)
		}
	}
	return flat
}

// creatureMeleeDamageSchoolMask mirrors Creature::GetMeleeDamageSchoolMask
// (Creature.h:164): 1 << template dmgschool (Creature.cpp:602, pet
// twin Pet.cpp:879), replaced by a script SetMeleeDamageSchool
// override when one is stamped on the motion.
func (s *Server) creatureMeleeDamageSchoolMask(ctx context.Context, m *creatureMotion) uint32 {
	if m == nil {
		return spellSchoolMaskNormal
	}
	if m.MeleeDamageSchoolOverride != 0 {
		return m.MeleeDamageSchoolOverride
	}
	if s == nil || m.Entry == 0 {
		return spellSchoolMaskNormal
	}
	school := s.loadCreatureStats(ctx, m.Entry).DmgSchool
	if school > 6 {
		return spellSchoolMaskNormal
	}
	return uint32(1) << school
}

// meleeDamageBonusDoneCreature mirrors Unit::MeleeDamageBonusDone
// (Unit.cpp:7996-8153) for a creature/pet attacker: flat 59 by victim
// creature-type mask, APbonus (victim 165/127 + attacker 102/131 by
// type mask) / 14 * attackTime/1000 (GetAPMultiplier non-player arm,
// Unit.cpp:11036-11037), the non-NORMAL school 79 product (ATTR6
// gates this leg only), versus 168, versus-aurastate 303 (no-arg
// HasAuraState, same-effect gated), the OVERRIDE_CLASS_SCRIPTS melee
// table from owner-or-self (a nil spellProto fires none) and Glacier
// Rot. Float32 compose, >= 0 clamp, zero pdamage returns 0.
func (s *Server) meleeDamageBonusDoneCreature(ctx context.Context, m *creatureMotion, spell *wotlk.Spell, damage uint32, attType protocol.WeaponAttackType, damageSchoolMask uint32, victimGUID uint64) uint32 {
	if s == nil || m == nil || damage == 0 || victimGUID == 0 {
		return 0
	}
	key := creatureAuraKeyForMotion(m)
	typMask, _ := s.creatureTargetCreatureTypeMask(ctx, m, victimGUID)
	var flat int32
	if typMask != 0 {
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, spellAuraModDamageDoneCreature, typMask) {
			flat += amt
		}
	}
	bonusAura, versusAura := uint32(spellAuraMeleeAttackPowerAttackerBonus), uint32(spellAuraModMeleeAttackPowerVersus)
	attackTime := m.AttackTime
	if attType == protocol.RangedAttack {
		bonusAura, versusAura = uint32(spellAuraRangedAttackPowerAttackerBonus), uint32(spellAuraModRangedAttackPowerVersus)
		attackTime = m.RangedAttackTime
	}
	var apBonus int32
	if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
		for _, amt := range vs.gatedAuraModifierAmounts(bonusAura, vs.auraModifierCandidatesFiltered(bonusAura, nil)) {
			apBonus += amt
		}
	} else if vm := s.findCreatureMotion(m.Map, m.InstanceID, victimGUID); vm != nil {
		apBonus += creatureAuraModifierSum(s, creatureAuraKeyForMotion(vm), bonusAura)
	}
	if typMask != 0 {
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, versusAura, typMask) {
			apBonus += amt
		}
	}
	if apBonus != 0 {
		flat += int32(float32(apBonus) / 14.0 * (float32(attackTime) / 1000.0))
	}
	schoolMask := damageSchoolMask
	if spell != nil {
		schoolMask = normalizeSchoolMask(spell.SchoolMask)
	}
	mod := float32(1)
	if schoolMask&spellSchoolMaskNormal == 0 && (spell == nil || spell.AttributesEx6&spellAttr6LimitPctDamageMods == 0) {
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, auraModDamagePercentDone, schoolMask) {
			mod *= 1 + float32(amt)/100
		}
	}
	if typMask != 0 {
		for _, amt := range creatureAuraModifiersByMiscMask(s, key, auraModDamageDoneVersus, typMask) {
			mod *= 1 + float32(amt)/100
		}
	}
	var versusState []classScriptAura
	for _, ae := range petAuraTypeMiscAmountsRaw(s, key, auraModDamageDoneVersusAurastate) {
		if s.creatureVictimHasAuraStateNoArg(m, victimGUID, uint32(ae.misc)) {
			versusState = append(versusState, ae)
		}
	}
	for _, ae := range (&session{server: s}).sameEffectGatedMiscAmounts(auraModDamageDoneVersusAurastate, versusState) {
		mod *= 1 + float32(ae.amount)/100
	}
	if spell != nil {
		addPct := func(amt int32) { mod *= 1 + float32(amt)/100 }
		src := s.creatureOwnerOrSelfScriptSource(m, *spell, nil)
		victimAuras := s.creatureVictimAuras(m, victimGUID)
		for _, ae := range src.override {
			switch ae.misc {
			case 7277:
				iconID := uint32(0)
				if s.Data != nil {
					if asp, found, err := s.Data.Spell(ae.spellID); err == nil && found {
						iconID = asp.SpellIconID
					}
				}
				if iconID == 2656 {
					if health, maxHealth, _, ok := s.creatureVictimHealthLevel(m, victimGUID); ok && maxHealth > 0 &&
						uint64(health)*100 <= uint64(maxHealth)*35 {
						addPct(ae.amount)
					}
				} else if s.creatureSpellTargetHasAura(m, victimGUID, 55095) {
					addPct(ae.amount)
				}
			case 7293:
				if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicDamage, spellFamilyDeathKnight, 0, 0x02000000, 0, 0); ok {
					rank := uint32(1)
					if s.Data != nil {
						if cost, err := s.Data.TalentSpellCost(ae.spellID); err == nil && cost > 0 {
							rank = cost
						}
					}
					addPct(int32(rank * 2))
				}
			case 7598, 7599, 7600, 7601, 7602:
				if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraModStalked, spellFamilyHunter, 0x400, 0, 0, 0); ok {
					addPct(ae.amount)
				}
			case 6427, 6428:
				if s.creatureSpellTargetHasAuraState(m, *spell, victimGUID, auraStateHealthless35Pct) {
					addPct(-ae.eff0)
				}
			}
		}
		if spell.SpellFamilyName == spellFamilyDeathKnight &&
			(spell.SpellFamilyFlags[0]&0x2 != 0 || spell.SpellFamilyFlags[1]&0x6 != 0) {
			if amt, ok := s.creatureDummyAuraAmountByIconEffIndex(key, spellFamilyDeathKnight, 196, 0); ok &&
				s.creatureVictimDiseasesByCaster(victimAuras, src.ownerGUID) > 0 {
				addPct(amt)
			}
		}
	}
	tmp := float32(int32(damage)+flat) * mod
	if tmp < 0 {
		tmp = 0
	}
	return uint32(tmp)
}

// weaponSpellDamageDoneCreature is the EffectWeaponDmg done tail
// (SpellEffects.cpp:3458-3466) for a creature/pet caster:
// SPELLMOD_DAMAGE (mod owner) first, then MeleeDamageBonusDone.
func (s *Server) weaponSpellDamageDoneCreature(ctx context.Context, m *creatureMotion, spell wotlk.Spell, damage uint32, victimGUID uint64) uint32 {
	if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
		tmp := modOwner.applySpellModFloat(spell, spellModDamage, float64(damage))
		if tmp < 0 {
			tmp = 0
		}
		damage = uint32(tmp)
	}
	return s.meleeDamageBonusDoneCreature(ctx, m, &spell, damage, spellWeaponAttackType(spell), normalizeSchoolMask(spell.SchoolMask), victimGUID)
}

// creatureSpellDamageDoneSplit runs the per-component done funnels
// for an aggregated creature cast: the school/leech component
// through SpellDamageBonusDone, the weapon component through
// EffectWeaponDmg's melee funnel, merging like C++ m_damage. The
// components come from creatureSpellDamageComponents; a zero school
// component still takes its flat leg when the spell carries a
// school/leech effect (C++ calls per effect regardless of base),
// and a zero weapon component returns 0 from the melee funnel.
func (s *Server) creatureSpellDamageDoneSplit(ctx context.Context, m *creatureMotion, spell wotlk.Spell, totalBase, weaponBase uint32, victimGUID uint64) (doneTotal, doneWeapon uint32) {
	schoolBase := totalBase - weaponBase
	if spellHasSchoolOrLeechDamage(spell) {
		doneTotal = s.creatureSpellDamageBonusDone(ctx, m, spell, schoolBase, victimGUID, -1, false)
	}
	if spellHasWeaponDamageEffect(spell) {
		doneWeapon = s.weaponSpellDamageDoneCreature(ctx, m, spell, weaponBase, victimGUID)
		doneTotal += doneWeapon
	}
	if !spellHasSchoolOrLeechDamage(spell) && !spellHasWeaponDamageEffect(spell) {
		doneTotal = s.creatureSpellDamageBonusDone(ctx, m, spell, totalBase, victimGUID, -1, false)
	}
	return doneTotal, doneWeapon
}

// creatureSpellDamageBonusDone mirrors Unit::SpellDamageBonusDone
// (Unit.cpp:6598-6736) for a creature caster: ATTR3 returns the raw damage,
// a DmgClass-NONE spell without a spell_bonus_data row takes only the pct
// leg (Unit.cpp:6705-6709, no flat, no spellmod), otherwise
// (pdamage + DoneTotal) * DoneTotalMod with the mod-owner SPELLMOD tail
// (nil for guardian/wild casters). Totems recurse to the owner
// (Unit.cpp:6606-6610). effIndex < 0 aggregates the flat leg over the
// spell's damage effects for the cast-wide direct-damage sites.
func (s *Server) creatureSpellDamageBonusDone(ctx context.Context, m *creatureMotion, spell wotlk.Spell, damage uint32, victimGUID uint64, effIndex int, isDot bool) uint32 {
	if s == nil || m == nil {
		return damage
	}
	// EffectWeaponDmg dispatch (SpellEffects.cpp:3466), the creature
	// twin of spellDamageBonusDone's: a weapon effect (or a
	// weapon-only aggregated cast) takes the melee funnel, never
	// the spell funnel — no rank mod, advertised, flat scripts,
	// 180 or AP-coeff legs, no ATTR3 gate. Mixed aggregated casts
	// split at the call sites via creatureSpellDamageDoneSplit.
	if !isDot && ((effIndex >= 0 && effIndex < len(spell.Effects) && spellEffectIsWeaponDamage(spell.Effects[effIndex].Effect)) ||
		(effIndex < 0 && spellHasWeaponDamageEffect(spell) && !spellHasSchoolOrLeechDamage(spell))) {
		if !s.creatureVictimResolvable(m, victimGUID) {
			return damage
		}
		return s.weaponSpellDamageDoneCreature(ctx, m, spell, damage, victimGUID)
	}
	if spell.AttributesEx3&spellAttr3NoDoneBonus != 0 {
		return damage
	}
	// Unit.cpp:6600: !victim returns pdamage untouched.
	if !s.creatureVictimResolvable(m, victimGUID) {
		return damage
	}
	if m.IsTotem {
		// Actual owner, not spell-mod owner (Unit.cpp:6606-6610): a
		// player owner takes the player funnel with the caller's real
		// effIndex; a creature owner recurses into this funnel on the
		// owner motion. Ownerless falls through to the totem's own
		// legs.
		_, ownerSess, ownerMotion := s.creatureActualOwner(m)
		if ownerSess != nil {
			return ownerSess.spellDamageBonusDone(ctx, spell, true, damage, victimGUID, effIndex, isDot, 1)
		}
		if ownerMotion != nil {
			return s.creatureSpellDamageBonusDone(ctx, ownerMotion, spell, damage, victimGUID, effIndex, isDot)
		}
	}
	pct := s.creatureSpellDamagePctDone(ctx, m, spell, victimGUID)
	if _, hasRow := s.spellBonusData(spell.ID); !hasRow && spell.DefenseType == spellDamageClassNone {
		if tmp := float64(damage) * pct; tmp > 0 {
			return uint32(tmp)
		}
		return 0
	}
	flat := s.creatureSpellDamageDoneFlat(ctx, m, spell, victimGUID, effIndex, isDot)
	// Unit.cpp:6729-6735: tmpDamage stays float through the spellmod;
	// clamp/truncation run once, at the return — never an int clamp
	// ahead of the spellmod.
	op := uint8(spellModDamage)
	if isDot {
		op = spellModDot
	}
	return creatureFloatDoneCompose(spell, damage, flat, pct, s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID), op, true, 1)
}

// creatureHealingPctScripted folds the scripted arms of
// Unit::SpellHealingPctDone (Unit.cpp:7659-7705) over an
// owner-or-self OVERRIDE list: Test of Faith reads
// HealthBelowPct(50) = health < trunc(maxHealth/2) (Unit.h:872), and
// the Nourish HoTs must be cast by the healer (casterGUID — the
// totem-recursion owner GUID when the owner funnel serves).
func (s *Server) creatureHealingPctScripted(m *creatureMotion, spell wotlk.Spell, victimGUID uint64, override []classScriptAura, casterGUID uint64, pct float64) float64 {
	addPct := func(amt int32) { pct *= 1 + float64(amt)/100 }
	victimAuras := s.creatureVictimAuras(m, victimGUID)
	for _, ae := range override {
		switch ae.misc {
		case 21, 6935, 6918: // Test of Faith — victim below 50% health
			if health, maxHealth, _, ok := s.creatureVictimHealthLevel(m, victimGUID); ok && maxHealth > 0 &&
				health < maxHealth/2 {
				addPct(ae.amount)
			}
		case 7798: // Glyph of Regrowth — victim carries Rejuvenation/Regrowth
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraPeriodicHeal, spellFamilyDruid, 0x40, 0, 0, 0); ok {
				addPct(ae.amount)
			}
		case 8477: // Nourish Heal Boost — step per own HoT stack on the victim
			boost := int32(0)
			if s.Data != nil {
				for _, aura := range victimAuras {
					if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
						continue
					}
					aspell, found, err := s.Data.Spell(aura.SpellID)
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
					boost += ae.amount * st
				}
			}
			addPct(boost)
		case 7871: // Glyph of Lesser Healing Wave — victim carries Earth Shield
			if _, ok := s.familyAuraEffectSpellID(victimAuras, spellAuraDummy, spellFamilyShaman, 0, 0x400, 0, 0); ok {
				addPct(ae.amount)
			}
		}
	}
	return pct
}

// creatureHealingPctDone mirrors Unit::SpellHealingPctDone
// (Unit.cpp:7634-7711) for a creature caster: ATTR3/LIMIT_PCT/potion gate
// the leg, the caster's 136 fold is same-effect gated, and the scripted
// arms read owner-or-self (Unit.cpp:7659) — the player owner's auras for
// an owned creature, the creature owner's store, or the caster's own
// store when wild. Totems recurse to the actual owner when one exists
// (Unit.cpp:7636-7639) and fall through to their own legs otherwise.
func (s *Server) creatureHealingPctDone(ctx context.Context, m *creatureMotion, spell wotlk.Spell, victimGUID uint64) float64 {
	if s == nil || m == nil || spell.AttributesEx3&spellAttr3NoDoneBonus != 0 ||
		spell.AttributesEx6&spellAttr6LimitPctHealingMods != 0 ||
		spell.SpellFamilyName == spellFamilyPotion {
		return 1.0
	}
	if m.IsTotem {
		_, ownerSess, ownerMotion := s.creatureActualOwner(m)
		if ownerSess != nil {
			if vs := s.findSessionByGUID(victimGUID); vs != nil && vs.player != nil {
				return ownerSess.spellHealingPctDone(spell, vs)
			}
			// Creature victim: the owner recursion folds the OWNER's
			// 136 + scripted arms (Unit.cpp:7636-7639), not the
			// totem's 136 — petHealingPctDone read the totem motion's
			// 136 fold here. Nourish HoTs match the owner GUID.
			pct := 1.0
			for _, amt := range ownerSess.gatedAuraModifierAmounts(auraModHealingDonePercent, ownerSess.auraModifierCandidatesFiltered(auraModHealingDonePercent, nil)) {
				pct *= 1 + float64(amt)/100
			}
			return s.creatureHealingPctScripted(m, spell, victimGUID, ownerSess.overrideClassScriptAuras(spell), ownerSess.playerGUID, pct)
		}
		if ownerMotion != nil {
			return s.creatureHealingPctDone(ctx, ownerMotion, spell, victimGUID)
		}
		// No owner: fall through to the totem's own legs
		// (Unit.cpp:7636-7639 recurses only with a non-null owner).
	}
	pct := 1.0
	for _, ae := range petAuraTypeMiscAmounts(s, creatureAuraKeyForMotion(m), auraModHealingDonePercent) {
		pct *= 1 + float64(ae.amount)/100
	}
	src := s.creatureOwnerOrSelfScriptSource(m, spell, nil)
	return s.creatureHealingPctScripted(m, spell, victimGUID, src.override, m.GUID, pct)
}

// creaturePeriodicApplyDoneLegs mirrors the apply-time done leg in
// AuraEffect::CalculateAmount (SpellAuraEffects.cpp:505-518) for a
// creature caster: PERIODIC_DAMAGE / PERIODIC_LEECH amounts take
// SpellDamageBonusDone (DOT), PERIODIC_HEAL amounts take
// SpellHealingBonusDone (DOT) — flat 135/victim-115/scripted fold, pct
// leg, mod-owner SPELLMOD_DOT tail, potion/NONE gated. Dynobj auras bake
// per tick instead (SpellAuraEffects.cpp:5145); callers gate those out.
func (s *Server) creaturePeriodicApplyDoneLegs(ctx context.Context, m *creatureMotion, spell wotlk.Spell, effIndex int, targetGUID uint64, amount uint32) uint32 {
	if s == nil || m == nil || effIndex < 0 || effIndex >= len(spell.Effects) {
		return amount
	}
	switch spell.Effects[effIndex].Aura {
	case spellAuraPeriodicDamage, spellAuraPeriodicLeech:
		return s.creatureSpellDamageBonusDone(ctx, m, spell, amount, targetGUID, effIndex, true)
	case spellAuraPeriodicHeal:
		if spell.SpellFamilyName == spellFamilyPotion {
			return amount
		}
		if m.IsTotem {
			// Totem recursion to the actual owner
			// (Unit.cpp:7489-7492) with the caller's real effIndex:
			// player owner takes the player healing funnel (owner
			// advertised/scripted/AP/pct/spellmod), creature owner
			// recurses here on the owner motion. Ownerless falls
			// through to the totem's own legs.
			_, ownerSess, ownerMotion := s.creatureActualOwner(m)
			if ownerSess != nil {
				if vs := s.findSessionByGUID(targetGUID); vs != nil && vs.player != nil {
					return ownerSess.spellHealingBonusDone(spell, amount, vs, effIndex, true, 1)
				}
				var victimKey creatureAuraKey
				var health, maxHealth uint32
				if vm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); vm != nil {
					victimKey = creatureAuraKeyForMotion(vm)
					health, maxHealth = vm.Health, vm.MaxHealth
				}
				return ownerSess.spellHealingBonusDoneCreatureVictim(ctx, spell, amount, victimKey, targetGUID, health, maxHealth, effIndex, true, 1)
			}
			if ownerMotion != nil {
				return s.creaturePeriodicApplyDoneLegs(ctx, ownerMotion, spell, effIndex, targetGUID, amount)
			}
		}
		_, hasRow := s.spellBonusData(spell.ID)
		applyFlatAndSpellmod := hasRow || spell.DefenseType != spellDamageClassNone
		var flat int32
		if applyFlatAndSpellmod {
			// Branch on owner PRESENCE, not the flat value: a zero
			// owner fold is a real result and must not re-fold the
			// creature legs (double-counting 135/115/scripted).
			ownerFolded := false
			if _, owner, _ := s.creatureActualOwner(m); owner != nil {
				// Owner-scoped fold: 135/115 advertised, guardian
				// bonus (regardless of spell-mod ownership),
				// scripted flat and ap_dot arms together.
				flat = owner.petGuardianDoneHealingBonus(ctx, m, spell, effIndex, targetGUID, true, 1)
				ownerFolded = true
			}
			if !ownerFolded {
				modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
				var victimSess *session
				var victimKey creatureAuraKey
				if vs := s.findSessionByGUID(targetGUID); vs != nil && vs.player != nil {
					victimSess = vs
				} else if vm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); vm != nil {
					victimKey = creatureAuraKeyForMotion(vm)
				}
				// DOT form: dot coefficient + ap_dot arm + stack
				// factor (Unit.cpp:7568-7605), not the direct-heal
				// fold.
				flat = s.creatureHealingDoneFlatEx(creatureAuraKeyForMotion(m), m.Level, spell, spell.Effects[effIndex], victimSess, victimKey, modOwner, true, 1)
				// Caller-side scripted arms: creatureHealingDoneFlatEx
				// reads them only from the spell-mod owner, so a
				// wild / creature-owned / ownerless caster's
				// owner-or-self set (Unit.cpp:7505-7519) rides here.
				// Skipped when the mod owner IS the actual owner
				// (already folded inside) and under the leech/funnel
				// DoneTotal zeroing (Unit.cpp:7607-7619).
				if !spellHealingDoneZeroed(spell) {
					src := s.creatureOwnerOrSelfScriptSource(m, spell, nil)
					if src.ownerSess == nil || src.ownerSess != modOwner {
						flat += healingFlatScriptedSum(src.override)
					}
				}
			}
		}
		modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
		return creatureFloatDoneCompose(spell, amount, flat, s.creatureHealingPctDone(ctx, m, spell, targetGUID), modOwner, spellModDot, applyFlatAndSpellmod, s.botHealingConfigMultiplier(m.FlagsExtra))
	default:
		return amount
	}
}

// creatureLeechHealDoneLegs mirrors the surviving SpellHealingBonusDone
// legs for a HEALTH_LEECH self-heal (Unit.cpp:7487-7632): the flat
// DoneTotal is zeroed (Unit.cpp:7605-7610), so only DoneTotalMod applies —
// the caster's 136 fold plus the owner-scoped scripted arms
// (Unit.cpp:7656-7705, owner = GetOwner()) — followed by the mod-owner
// spellmod tail (SPELLMOD_DAMAGE direct, SPELLMOD_DOT periodic). Potion-family spells return the raw heal
// (Unit.cpp:7494-7496); DmgClass-NONE without a bonus row takes only the
// pct leg, never the spellmod (Unit.cpp:7583-7587); ATTR3/LIMIT_PCT gate
// the pct leg (Unit.cpp:7642-7651). The 136 fold is same-effect gated
// like every GetTotalAuraMultiplier read (Unit.cpp:4831-4883).
func (s *Server) creatureLeechHealDoneLegs(ctx context.Context, m *creatureMotion, spell wotlk.Spell, heal uint32) uint32 {
	return s.creatureLeechHealDoneLegsEx(ctx, m, spell, heal, false)
}

// creatureLeechHealDoneLegsEx is creatureLeechHealDoneLegs with the
// damage type explicit: a periodic leech tick (DOT) takes the
// SPELLMOD_DOT tail, a direct HEALTH_LEECH the SPELLMOD_DAMAGE tail
// (Unit.cpp:7624-7626). Sibling periodic-leech sites call the Ex form.
func (s *Server) creatureLeechHealDoneLegsEx(ctx context.Context, m *creatureMotion, spell wotlk.Spell, heal uint32, isDot bool) uint32 {
	if s == nil || m == nil || spell.SpellFamilyName == spellFamilyPotion {
		return heal
	}
	pct := s.creatureHealingPctDone(ctx, m, spell, m.GUID)
	_, hasRow := s.spellBonusData(spell.ID)
	applySpellmod := hasRow || spell.DefenseType != spellDamageClassNone
	modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
	op := uint8(spellModDamage)
	if isDot {
		op = spellModDot
	}
	return creatureFloatDoneCompose(spell, heal, 0, pct, modOwner, op, applySpellmod, s.botHealingConfigMultiplier(m.FlagsExtra))
}

func (s *Server) loadCreatureStats(ctx context.Context, entry uint32) creatureStats {
	if s != nil {
		s.statsMu.RLock()
		if s.creatureStatsCache != nil {
			if st, ok := s.creatureStatsCache[entry]; ok {
				s.statsMu.RUnlock()
				return st
			}
		}
		s.statsMu.RUnlock()
	}
	return s.loadCreatureStatsAtLevel(ctx, entry, 0)
}

// loadCreatureStatsAtLevel is loadCreatureStats computed at a rolled spawn
// level (Creature::SelectLevel, Creature.cpp:1489-1498): level 0 means the
// template maxlevel (the cached path); a nonzero level re-derives the
// level-dependent stats at that level and bypasses the per-entry cache,
// which keys template stats only.
func (s *Server) loadCreatureStatsAtLevel(ctx context.Context, entry uint32, level uint32) creatureStats {
	if s == nil {
		return creatureStats{
			Level:            1,
			Health:           100,
			MaxHealth:        100,
			Armor:            10,
			MinDamage:        1.0,
			MaxDamage:        2.0,
			AttackTime:       2000,
			RangedAttackTime: 2000,
			BoundingRadius:   0.306349,
			CombatReach:      1.5,
			ReactState:       creatureReactAggressive,
			Scale:            1,
			MoveGround:       1,
			RegenHealth:      true,
			MoveSwim:         true,
			MoveChase:        0,
			MoveRandom:       0,
		}
	}
	stats := creatureStats{
		Level:            1,
		Health:           100,
		MaxHealth:        100,
		Armor:            10,
		MinDamage:        1.0,
		MaxDamage:        2.0,
		AttackTime:       2000,
		RangedAttackTime: 2000,
		BoundingRadius:   0.306349,
		CombatReach:      1.5,
		ReactState:       creatureReactAggressive,
		Scale:            1,
		MoveGround:       1,
		RegenHealth:      true,
		MoveSwim:         true,
		MoveChase:        0,
		MoveRandom:       0,
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return stats
	}

	var maxlevel, unitClass, exp, baseAttackTime, rangeAttackTime, unitFlags, flagsExtra, typeFlags, npcFlags, flight, moveGround, moveSwim, moveChase, moveRandom, moveRooted, minlevel int64
	var rank int64
	var creatureType int64
	var mechanicImmuneMask, spellSchoolImmuneMask int64
	var healthMod, manaMod, armorMod, damageMod, baseVariance, templateScale float64
	var modelid1 int64
	var vehicleID int64
	var hoverHeight float64
	var regenHealth int64
	var dmgSchool int64
	var scriptName string
	var templateName string

	row := s.WorldStore.DB.QueryRowContext(ctx, `SELECT 
		COALESCE(maxlevel, 1), 
		COALESCE(minlevel, 1),
		COALESCE(unit_class, 1), 
		COALESCE(exp, 0), 
		COALESCE(BaseAttackTime, 2000), 
		COALESCE(RangeAttackTime, 2000), 
		COALESCE(HealthModifier, 1.0), 
		COALESCE(ManaModifier, 1.0),
		COALESCE(ArmorModifier, 1.0), 
		COALESCE(DamageModifier, 1.0),
		COALESCE(ct.unit_flags, 0),
		COALESCE(ct.flags_extra, 0),
		COALESCE(ct.type_flags, 0),
		COALESCE(ct.rank, 0),
		COALESCE(ct.npcflag, 0),
		COALESCE(ctm.Flight, 0),
		COALESCE(ctm.Ground, 1),
		COALESCE(ctm.Swim, 1),
		COALESCE(ctm.Chase, 0),
		COALESCE(ctm.Random, 0),
		COALESCE(ctm.Rooted, 0),
		COALESCE(ct.type, 0),
		COALESCE(ct.mechanic_immune_mask, 0),
		COALESCE(ct.spell_school_immune_mask, 0),
		COALESCE(ct.BaseVariance, 1.0),
		COALESCE(ct.scale, 1.0),
		COALESCE(ct.modelid1, 0),
		COALESCE(ct.VehicleId, 0),
		COALESCE(ct.HoverHeight, 1.0),
		COALESCE(ct.RegenHealth, 1),
		COALESCE(ct.dmgschool, 0),
		COALESCE(ct.ScriptName, ''),
		COALESCE(ct.name, '')
		FROM creature_template ct LEFT JOIN creature_template_movement ctm ON ctm.CreatureId = ct.entry WHERE ct.entry = ?`, entry)
	if err := row.Scan(&maxlevel, &minlevel, &unitClass, &exp, &baseAttackTime, &rangeAttackTime, &healthMod, &manaMod, &armorMod, &damageMod, &unitFlags, &flagsExtra, &typeFlags, &rank, &npcFlags, &flight, &moveGround, &moveSwim, &moveChase, &moveRandom, &moveRooted, &creatureType, &mechanicImmuneMask, &spellSchoolImmuneMask, &baseVariance, &templateScale, &modelid1, &vehicleID, &hoverHeight, &regenHealth, &dmgSchool, &scriptName, &templateName); err != nil {
		return stats
	}
	if reactState, known, aiName := s.loadCreatureReaction(ctx, entry); known {
		stats.ReactState = reactState
		stats.ReactStateKnown = true
		stats.AIName = aiName
	}
	stats.CreatureType = uint32(uint8(creatureType)) // template type is uint8 (ObjectMgr.cpp:562)
	stats.Rank = uint32(rank)
	stats.Scale = float32(templateScale)
	stats.Model = uint32(modelid1)
	stats.VehicleID = uint32(vehicleID)
	stats.RegenHealth = regenHealth != 0
	if dmgSchool >= 0 && dmgSchool <= 6 {
		stats.DmgSchool = uint32(dmgSchool)
	}
	stats.ScriptName = scriptName
	stats.Name = templateName

	if maxlevel < 1 {
		maxlevel = 1
	}
	if minlevel < 1 {
		minlevel = 1
	}
	stats.MinLevel = uint32(minlevel)
	// Creature::SelectLevel (Creature.cpp:1489-1498) rolls the spawn level;
	// the classlevelstats lookup and fallbacks below read the rolled level.
	levelForStats := maxlevel
	if level > 0 {
		levelForStats = int64(level)
	}
	if unitClass <= 0 {
		unitClass = 1
	}
	if baseAttackTime <= 0 {
		baseAttackTime = 2000
	}
	if rangeAttackTime <= 0 {
		rangeAttackTime = 2000
	}
	if healthMod <= 0 {
		healthMod = 1.0
	}
	if armorMod <= 0 {
		armorMod = 1.0
	}
	if damageMod <= 0 {
		damageMod = 1.0
	}
	// ObjectMgr::LoadCreatureTemplate (ObjectMgr.cpp:1200): the template
	// ModDamage carries the rank fold (Creature::_GetDamageMod,
	// Creature.cpp:1583-1601) from load; 1.0 under default rates.
	damageMod *= s.creatureRankDamageMod(uint32(rank))

	stats.Level = uint32(levelForStats)
	stats.UnitClass = uint32(unitClass)
	stats.AttackTime = uint32(baseAttackTime)
	stats.RangedAttackTime = uint32(rangeAttackTime)
	stats.UnitFlags = uint32(unitFlags)
	stats.FlagsExtra = uint32(flagsExtra)
	stats.TypeFlags = uint32(typeFlags)
	stats.NPCFlags = uint32(npcFlags)
	stats.CanFly = flight != 0
	stats.MoveFlight = uint32(flight)
	stats.HoverHeight = float32(hoverHeight)
	stats.MoveGround = uint32(moveGround)
	stats.MoveSwim = moveSwim != 0
	stats.MoveChase = uint32(moveChase)
	stats.MoveRandom = uint32(moveRandom)
	stats.MoveRooted = moveRooted != 0
	stats.MechanicImmuneMask = uint32(mechanicImmuneMask)
	stats.SpellSchoolImmuneMask = uint32(spellSchoolImmuneMask)

	// Fallback values based on level
	fallbackHealth := uint32(levelForStats * 30)
	if fallbackHealth < 42 {
		fallbackHealth = 42
	}
	stats.Health = fallbackHealth
	stats.MaxHealth = fallbackHealth
	stats.Armor = uint32(levelForStats * 10)
	attSpeed := float32(baseAttackTime) / 1000.0
	stats.MinDamage = float32(levelForStats) * 0.75 * attSpeed
	stats.MaxDamage = float32(levelForStats) * 1.25 * attSpeed

	// Query creature_classlevelstats
	var basehp0, basehp1, basehp2, basearmor, basemana, attackPower int64
	var dmgBase, dmgExp1, dmgExp2 float64
	err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT
		basehp0, basehp1, basehp2, basearmor, basemana, damage_base, damage_exp1, damage_exp2, attackpower
		FROM creature_classlevelstats WHERE level = ? AND class = ?`, levelForStats, unitClass).
		Scan(&basehp0, &basehp1, &basehp2, &basearmor, &basemana, &dmgBase, &dmgExp1, &dmgExp2, &attackPower)
	if err == nil {
		if basemana > 0 && manaMod > 0 {
			stats.Mana = uint32(math.Ceil(float64(basemana) * manaMod))
		}
		var selectedHP int64
		var selectedDmg float64
		switch {
		case exp >= 2:
			selectedHP = basehp2
			selectedDmg = dmgExp2
		case exp == 1:
			selectedHP = basehp1
			selectedDmg = dmgExp1
		default:
			selectedHP = basehp0
			selectedDmg = dmgBase
		}
		if selectedHP > 0 {
			hp := uint32(math.Ceil(float64(selectedHP) * healthMod))
			// Creature::UpdateLevelDependantStats (Creature.cpp:1506-1511):
			// health = uint32(basehp * _GetHealthMod(rank)) — the ceiled
			// value times the rank rate, truncated to uint32.
			hp = uint32(float64(hp) * s.creatureRankHealthMod(uint32(rank)))
			if hp > 0 {
				stats.Health = hp
				stats.MaxHealth = hp
			}
		}
		if basearmor > 0 {
			stats.Armor = uint32(math.Ceil(float64(basearmor) * armorMod))
		}
		if selectedDmg > 0 {
			// Creature::CalculateMinMaxDamage (StatSystem.cpp:1161-1173):
			// baseValue = GetFlatModifierValue(UNIT_MOD_DAMAGE_MAINHAND,
			// BASE_VALUE) + (GetTotalAttackPowerValue(BASE_ATTACK) / 14) *
			// BaseVariance * GetAPMultiplier(BASE_ATTACK, false). At load
			// the flat BASE_VALUE is 0 (Creature::UpdateLevelDependantStats,
			// Creature.cpp:1535-1548, writes the weapon fields directly and
			// parks the classlevelstats AttackPower on UNIT_MOD_ATTACK_POWER
			// instead); the AP multiplier for creatures is GetAttackTime /
			// 1000 with no 0.25 floor (the floor is Player-only,
			// StatSystem.cpp:549). dmgMultiplier = ModDamage (the rank fold
			// at ObjectMgr.cpp:1200 rides damageMod, applied above); basePct /
			// totalValue / totalPct are 1 / 0 / 1 without auras — the live
			// aura arms ride the swing path, and a live AP-aura change would
			// re-run UpdateDamagePhysical in C++ (unbridged here; the
			// load-time value is baked).
			ap := float64(attackPower)
			if ap < 0 {
				ap = 0
			}
			apBonus := ap / 14.0 * baseVariance * (float64(baseAttackTime) / 1000.0)
			minDmg := (selectedDmg + apBonus) * damageMod
			maxDmg := (selectedDmg*1.5 + apBonus) * damageMod
			if minDmg > 0 {
				stats.MinDamage = float32(minDmg)
				stats.MaxDamage = float32(maxDmg)
				stats.WeaponMinDamage, stats.WeaponMaxDamage = float32(selectedDmg*damageMod), float32(selectedDmg*1.5*damageMod)
				stats.AttackPower, stats.AttackPowerDamage = float32(ap), float32(baseVariance*float64(baseAttackTime)/14000*damageMod)
			}
		}
	}
	if stats.MinDamage < 1.0 {
		stats.MinDamage = 1.0
	}
	if stats.MaxDamage < stats.MinDamage {
		stats.MaxDamage = stats.MinDamage + 1.0
	}

	var modelBoundingRadius, modelCombatReach sql.NullFloat64
	_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT cmi.BoundingRadius, cmi.CombatReach FROM creature_template ct JOIN creature_model_info cmi ON ct.modelid1 = cmi.DisplayID WHERE ct.entry = ?", entry).Scan(&modelBoundingRadius, &modelCombatReach)
	// Creature::SetObjectScale (Creature.cpp:3199-3207) / SetDisplayId
	// (Creature.cpp:3210-3217): reach and bounding radius are the model
	// values times the object scale (template scale at spawn, Creature.cpp:535).
	reachScale := stats.Scale
	if reachScale <= 0 {
		reachScale = 1
	}
	if modelBoundingRadius.Valid && modelBoundingRadius.Float64 > 0 {
		stats.BoundingRadius = float32(modelBoundingRadius.Float64) * reachScale
	}
	if modelCombatReach.Valid && modelCombatReach.Float64 > 0 {
		stats.CombatReach = float32(modelCombatReach.Float64) * reachScale
	}

	// ObjectMgr::LoadCreatureTemplateResistances (ObjectMgr.cpp:614-656):
	// creature_template_resistance rows seat resistance[school] for
	// schools 1..6 (NORMAL and out-of-range rows are load errors in C++);
	// Creature::UpdateEntry writes them via SetStatFlatModifier
	// (Creature.cpp:603-608). A missing table leaves zeros.
	if rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT School, Resistance FROM creature_template_resistance WHERE CreatureID = ?", entry); err == nil {
		for rows.Next() {
			var school, resistance int64
			if err := rows.Scan(&school, &resistance); err == nil && school >= 1 && school < int64(len(stats.Resistances)) && resistance > 0 {
				stats.Resistances[school] = uint32(resistance)
			}
		}
		rows.Close()
	}
	if level == 0 {
		s.statsMu.Lock()
		if s.creatureStatsCache == nil {
			s.creatureStatsCache = make(map[uint32]creatureStats)
		}
		s.creatureStatsCache[entry] = stats
		s.statsMu.Unlock()
	}

	return stats
}

func (s *Server) loadCreatureReaction(ctx context.Context, entry uint32) (uint8, bool, string) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return creatureReactAggressive, false, ""
	}
	var creatureType, npcFlags, flagsExtra int64
	var aiName string
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0), COALESCE(npcflag, 0), COALESCE(flags_extra, 0), COALESCE(AIName, '') FROM creature_template WHERE entry = ?", entry).Scan(&creatureType, &npcFlags, &flagsExtra, &aiName); err != nil {
		return creatureReactAggressive, false, ""
	}
	return creatureReactState(uint32(creatureType), uint32(npcFlags), uint32(flagsExtra), aiName), true, aiName
}

// loadCombatTargetForInstance is the Server-level twin of
// (*session).loadCombatTarget: the world-store DB leg of the combat-target
// lookup, spawning a tracked motion for the row on the given map/instance
// when none exists. The session method delegates here so the query stays
// single-sourced.
func (s *Server) loadCombatTargetForInstance(ctx context.Context, guid uint64, mapID, instanceID uint32) (combatTarget, error) {
	var target combatTarget
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return target, fmt.Errorf("world store DB not initialized")
	}
	var low, entry, rowMapID int64
	var curHealth sql.NullInt64
	lowGUID := uint32(guid & 0x00FFFFFF)
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, c.curhealth FROM creature AS c WHERE c.guid = ?", lowGUID).Scan(&low, &entry, &rowMapID, &target.X, &target.Y, &target.Z, &curHealth); err != nil {
		return target, err
	}
	target.GUID = creatureWorldGUID(uint32(low), uint32(entry))
	target.Map = uint32(rowMapID)
	// The motion is spawned under (mapID, instanceID) below when no tracked
	// motion exists, so the fallback target must carry the same instance —
	// downstream lookups key on (Map, InstanceID, GUID) and a 0 InstanceID
	// silently missed the motion in instances.
	target.InstanceID = instanceID

	var ori sql.NullFloat64
	{
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT c.orientation FROM creature AS c WHERE c.guid = ?", lowGUID).Scan(&ori)
		if ori.Valid {
			target.Orientation = float32(ori.Float64)
		}
	}

	st := s.loadCreatureStats(ctx, uint32(entry))
	target.UnitFlags = st.UnitFlags
	target.FlagsExtra = st.FlagsExtra
	_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(faction, 0) FROM creature_template WHERE entry = ?", uint32(entry)).Scan(&target.Faction)
	target.Armor = st.Armor
	target.Resistances = st.Resistances
	target.MinDamage = st.MinDamage
	target.MaxDamage = st.MaxDamage
	target.Level = uint8(st.Level)
	target.MaxHealth = st.MaxHealth
	target.CombatReach = st.CombatReach
	if curHealth.Valid {
		if curHealth.Int64 > 0 {
			// Creature::SetSpawnHealth (Creature.cpp:1819-1843): the DB
			// curhealth scales by the rank health mod (min 1) unless the
			// template regenerates, when spawn health is MaxHealth — the
			// sweep's creatureSpawnHealth twin.
			target.Health = creatureSpawnHealth(st.RegenHealth, uint32(curHealth.Int64), st.MaxHealth, s.creatureRankHealthMod(st.Rank))
		} else {
			target.Health = st.Health
		}
	} else {
		target.Health = st.Health
	}
	if target.MaxHealth > 0 && target.Health > target.MaxHealth {
		target.Health = target.MaxHealth
	}

	var freshMotion *creatureMotion
	s.motionMu.Lock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, target.GUID); motion != nil {
		target.X, target.Y, target.Z, target.Orientation = motion.X, motion.Y, motion.Z, motion.Orientation
		target.UnitFlags, target.FlagsExtra = motion.UnitFlags, motion.FlagsExtra
		target.Health = motion.Health
		if motion.Armor > 0 {
			target.Armor = motion.Armor
		}
		target.Resistances = motion.Resistances
		if motion.MinDamage > 0 {
			target.MinDamage = motion.MinDamage
			target.MaxDamage = motion.MaxDamage
		}
		if motion.CombatReach > 0 {
			target.CombatReach = motion.CombatReach
		} else {
			motion.CombatReach = target.CombatReach
		}
	} else {
		// Creature::Create (Creature.cpp:1105) runs LoadCreaturesAddon
		// at spawn, so this materialization seeds the addon legs and
		// the hover Z bump like the motionForLocked fresh branch; the
		// DB-row target.Z above is raw.
		s.applyCreatureMovementOverride(ctx, &st, lowGUID)
		addon := s.loadCreatureAddonRow(ctx, lowGUID, uint32(entry))
		combatZ := target.Z + s.creatureHoverSpawnOffset(target.Map, target.X, target.Y, target.Z, st.MoveGround, st.MoveFlight, st.HoverHeight, st.FlagsExtra, addon.Bytes1)
		motion := &creatureMotion{
			GUID:               target.GUID,
			DisplayID:          st.Model, // native template display (Creature::GetNativeDisplayId); Lua SetDisplayId overrides via DisplayIDKnown
			NativeDisplayID:    st.Model, // UNIT_FIELD_NATIVEDISPLAYID init: same template model
			LootMode:           lootModeDefault,
			Entry:              uint32(entry),
			Map:                target.Map,
			InstanceID:         instanceID,
			HomeX:              target.X,
			HomeY:              target.Y,
			HomeZ:              combatZ,
			X:                  target.X,
			Y:                  target.Y,
			Z:                  combatZ,
			Speed:              2.5,
			RunSpeed:           7.0,
			UnitFlags:          target.UnitFlags,
			FlagsExtra:         target.FlagsExtra,
			TypeFlags:          st.TypeFlags,
			Rank:               st.Rank,
			CreatureType:       st.CreatureType,
			UnitClass:          st.UnitClass,
			MoveGround:         st.MoveGround,
			MoveSwim:           st.MoveSwim,
			MoveChase:          st.MoveChase,
			MoveRandom:         st.MoveRandom,
			MoveFlight:         st.MoveFlight,
			MoveRooted:         st.MoveRooted,
			ScriptRooted:       st.MoveRooted, // Creature::LoadTemplateRoot (Creature.cpp:1845-1848): a rooted movement template roots the creature at materialization
			MoveKnown:          true,
			CanFly:             st.CanFly,
			HoverHeight:        st.HoverHeight,
			MechanicImmuneMask: st.MechanicImmuneMask,
			Health:             target.Health,
			// Creature::ResetPlayerDamageReq (Creature.h:324): GetHealth()/2.
			PlayerDamageReq:  target.Health / 2,
			MaxHealth:        target.MaxHealth,
			Armor:            target.Armor,
			Resistances:      target.Resistances,
			MinDamage:        target.MinDamage,
			MaxDamage:        target.MaxDamage,
			Level:            uint32(target.Level),
			AttackTime:       st.AttackTime,
			RangedAttackTime: st.RangedAttackTime,
			CombatReach:      target.CombatReach,
			// Creature::RegenerateHealth template leg (Creature.cpp:559).
			RegenHealthDisabled: !st.RegenHealth,
			Refreshed:           time.Now(),
		}
		applyCreatureAddonToMotion(motion, addon)
		// Creature::UpdateLevelDependantStats (Creature.cpp:1519-1530):
		// SetCreateMana runs for every class; only paladin/mage get the
		// max-mana field set at full power (0 hides the bar otherwise).
		motion.BaseMaxPowers[0] = st.Mana
		if st.UnitClass == 2 || st.UnitClass == 8 {
			motion.MaxPowers[0] = st.Mana
			motion.Powers[0] = st.Mana
			motion.MaxMana = st.Mana
			motion.Mana = st.Mana
		}
		motions := s.motionMapLocked(target.Map, instanceID)
		motions[target.GUID] = motion
		if guid != target.GUID {
			motions[guid] = motion
		}
		// Creature::CreateFromProto (Creature.cpp:1657) twin, same as
		// the motionForLocked fresh-motion branch: this else branch runs
		// only when no tracked motion exists, so a template VehicleId
		// creates the kit on first materialization, gated on a
		// Vehicle.dbc entry like Unit::CreateVehicleKit.
		if st.VehicleID != 0 && s.Data != nil {
			if _, ok, err := s.Data.Vehicle(st.VehicleID); err == nil && ok {
				if kit := s.createVehicleKit(target.Map, instanceID, target.GUID, st.VehicleID, uint32(entry), false); kit != nil {
					s.applyVehicleCtorNPCFlag(motion, kit)
					applyVehicleDisplayPower(motion, kit)
				}
			}
		}
		freshMotion = motion
	}
	s.motionMu.Unlock()
	// Creature::AIM_Initialize (Creature.cpp:1085, AddToWorld): the
	// fresh kit's Reset() arms ApplyAllImmunities — same twin as the
	// motionFor call site, after the lock is released.
	if freshMotion != nil {
		s.applyVehicleImmunities(freshMotion)
	}
	return target, nil
}

// loadCombatTarget is the session-rooted entry point: the world-store DB
// leg of the combat-target lookup on the session player's map/instance.
func (s *session) loadCombatTarget(ctx context.Context, guid uint64) (combatTarget, error) {
	if s == nil || s.player == nil || s.server == nil {
		return combatTarget{}, fmt.Errorf("world store DB not initialized")
	}
	return s.server.loadCombatTargetForInstance(ctx, guid, s.player.Map, s.player.InstanceID)
}

// unitFactionID is GetFactionTemplateEntry()->Faction for a unit GUID:
// the reputation faction id behind its faction template (creature
// motion.Faction / player effective template are template ids, not
// faction ids). 0 when unresolvable.
func (sv *Server) unitFactionID(mapID, instanceID uint32, guid uint64) uint32 {
	if sv == nil || guid == 0 || sv.Data == nil {
		return 0
	}
	var templateID uint32
	if sess := sv.findSessionByGUID(guid); sess != nil && sess.player != nil {
		templateID = sess.effectiveFactionTemplate(sess.player.Race)
	} else if motion := sv.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		sv.motionMu.Lock()
		templateID = motion.Faction
		sv.motionMu.Unlock()
	}
	if templateID == 0 {
		return 0
	}
	tpl, found, err := sv.Data.FactionTemplate(templateID)
	if err != nil || !found {
		return 0
	}
	return tpl.Faction
}

// creatureAttackStop is Unit::AttackStop (Unit.cpp:5763-5789) for a
// creature motion: clear the victim and broadcast SMSG_ATTACK_STOP.
// Threat and combat state stay — AttackStop alone removes neither.
func (sv *Server) creatureAttackStop(mapID, instanceID uint32, motion *creatureMotion) {
	if sv == nil || motion == nil {
		return
	}
	sv.motionMu.Lock()
	victim := motion.TargetGUID
	motion.TargetGUID = 0
	motion.MeleeAttackSuppressed = false
	sv.motionMu.Unlock()
	if victim == 0 {
		return
	}
	sv.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(motion.GUID, victim, false), mapID, instanceID, motion.GUID)
	sv.clearCreatureVisualTarget(motion)
}

// stopAttacksForFaction is Unit::StopAttackFaction (Unit.cpp:13480-
// 13530) for the player session, recursing into controlled minions.
// factionID is a reputation faction id, compared against each unit's
// GetFactionTemplateEntry()->Faction (unitFactionID). The npcbot leg
// stays out (no bot entities); the PvE-ref EndCombat leg rides the
// combatRefPartners approximation (mutual threat removal, no AI leave
// hooks — Go has no ref objects).
func (s *session) stopAttacksForFaction(ctx context.Context, factionID uint32) {
	if s == nil || s.player == nil || factionID == 0 || s.server == nil {
		return
	}
	s.server.unitStopAttackFaction(s.player.Map, s.player.InstanceID, s.playerGUID, factionID)
}

func (sv *Server) unitStopAttackFaction(mapID, instanceID uint32, guid uint64, factionID uint32) {
	if sv == nil || guid == 0 || factionID == 0 {
		return
	}
	sess := sv.findSessionByGUID(guid)
	var motion *creatureMotion
	if sess == nil || sess.player == nil {
		sess = nil
		motion = sv.findCreatureMotion(mapID, instanceID, guid)
		if motion == nil {
			return
		}
	}
	// Own victim leg (:13482-13494).
	var victim uint64
	if sess != nil {
		victim = sess.attackTarget
	} else {
		sv.motionMu.Lock()
		victim = motion.TargetGUID
		sv.motionMu.Unlock()
	}
	if victim != 0 && sv.unitFactionID(mapID, instanceID, victim) == factionID {
		if sess != nil {
			_ = sess.handleAttackStop()
			if sess.isNonMeleeSpellCast() {
				sess.interruptCurrentCast()
				sess.interruptCurrentChannel()
				sess.cancelAutoRepeatOnInterrupt()
			}
			sess.sendAttackSwingCancelAttack()
		} else {
			sv.creatureAttackStop(mapID, instanceID, motion)
			sv.interruptCreatureCast(motion)
		}
	}
	// Attackers leg (:13496-13506): AttackStop only, no threat or
	// combat-state clearing.
	for _, attackerGUID := range sv.attackersOf(mapID, instanceID, guid) {
		if sv.unitFactionID(mapID, instanceID, attackerGUID) != factionID {
			continue
		}
		if as := sv.findSessionByGUID(attackerGUID); as != nil && as.player != nil {
			_ = as.handleAttackStop()
		} else if am := sv.findCreatureMotion(mapID, instanceID, attackerGUID); am != nil {
			sv.creatureAttackStop(mapID, instanceID, am)
		}
	}
	// PvE combat refs leg (:13508-13513): EndCombat approximation —
	// mutual threat removal for faction-matching partners.
	for _, partnerGUID := range sv.combatRefPartners(mapID, instanceID, guid) {
		if sv.unitFactionID(mapID, instanceID, partnerGUID) != factionID {
			continue
		}
		sv.motionMu.Lock()
		if pm := sv.findCreatureMotionLocked(mapID, instanceID, partnerGUID); pm != nil && pm.ThreatMgr != nil {
			pm.ThreatMgr.RemoveThreat(guid)
		}
		if motion != nil && motion.ThreatMgr != nil {
			motion.ThreatMgr.RemoveThreat(partnerGUID)
		}
		sv.motionMu.Unlock()
	}
	// Controlled minions recurse (:13515-13516).
	for _, minion := range sv.controlledUnits(mapID, instanceID, guid) {
		sv.unitStopAttackFaction(mapID, instanceID, minion.GUID, factionID)
	}
}

func distance3D(x1, y1, z1, x2, y2, z2 float32) float64 {
	dx := float64(x1 - x2)
	dy := float64(y1 - y2)
	dz := float64(z1 - z2)
	return math.Sqrt(dx*dx + dy*dy + dz*dz)
}

// distance2D mirrors WorldObject::_IsWithinDist with is3D=false
// (Object.cpp:1166 — IsInDist2d): the trade range checks
// (TradeHandler.cpp:271/695, TRADE_DISTANCE) compare X/Y only.
func distance2D(x1, y1, x2, y2 float32) float64 {
	dx := float64(x1 - x2)
	dy := float64(y1 - y2)
	return math.Sqrt(dx*dx + dy*dy)
}

// creatureDodgeReductionBP returns the creature attacker's total
// SPELL_AURA_MOD_COMBAT_RESULT_CHANCE (248) amount with
// MiscValue == VICTIMSTATE_DODGE (Unit.cpp:2694-2695), scaled to basis points
// for rollMeleeOutcome's dodge leg (the C++ arm is percent-scale and both
// melee roll sites scale the result by 100, Unit.cpp:2206/2589).
func (s *Server) creatureDodgeReductionBP(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 {
		return 0
	}
	var total int32
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != spellAuraModCombatResultChance || aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.MiscValue != victimStateDodge {
						continue
					}
					if amount := aura.Amounts[index]; amount != 0 {
						total += amount
					}
				}
				continue
			}
		}
		if aura.AuraType == spellAuraModCombatResultChance && aura.MiscValue == victimStateDodge {
			total += int32(aura.Amount)
		}
	}
	s.auraMu.Unlock()
	return total * 100
}

// creatureEnemyDodgeBP returns the creature attacker's total ungated
// SPELL_AURA_MOD_ENEMY_DODGE (251) amount (Unit.cpp:2697-2698), scaled to
// basis points for rollMeleeOutcome's dodge leg, alongside
// creatureDodgeReductionBP (the C++ arm is percent-scale and the melee roll
// site scales the result by 100, Unit.cpp:2206).
func (s *Server) creatureEnemyDodgeBP(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 {
		return 0
	}
	var total int32
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != spellAuraModEnemyDodge || aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if amount := aura.Amounts[index]; amount != 0 {
						total += amount
					}
				}
				continue
			}
		}
		if aura.AuraType == spellAuraModEnemyDodge {
			total += int32(aura.Amount)
		}
	}
	s.auraMu.Unlock()
	return total * 100
}

// creatureExpertiseReductionBP returns the creature attacker's total
// SPELL_AURA_MOD_EXPERTISE (240) amount scaled to basis points for
// rollMeleeOutcome's dodge and parry legs. C++ reduces BOTH dodge
// (Unit::GetUnitDodgeChance, Unit.cpp:2700-2703) and parry
// (Unit::GetUnitParryChance, Unit.cpp:2756-2759) by
// GetTotalAuraModifier(240)/4.0f percent for non-player attackers, so the
// value rides expertiseBP ([3]), which the roll subtracts from dodge and
// which parryExpertiseBP ([6]) defaults to; the [6] slot at the creature
// call site carries the same value and is now redundant but kept for
// positional stability.
func (s *Server) creatureExpertiseReductionBP(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 {
		return 0
	}
	return s.creatureAuraTypeSum(key, spellAuraModExpertise) * 25
}

// rollMeleeOutcome implements TrinityCore's single-roll melee attack table:
// MISS > DODGE > PARRY > GLANCING > BLOCK > CRIT > CRUSHING > HIT
// Reference: Unit::RollMeleeOutcomeAgainst (Unit.cpp:2189-2320).
// Optional modifiers:
// victimAttackerHitChanceBP sums the victim's
// SPELL_AURA_MOD_ATTACKER_MELEE_HIT_CHANCE (184) /
// SPELL_AURA_MOD_ATTACKER_RANGED_HIT_CHANCE (185) debuffs in basis points —
// the Unit::MeleeSpellMissChance victim arm (Unit.cpp:12425) folds them into
// the attacker's miss chance at percent scale.
func victimAttackerHitChanceBP(s *session, targetGUID uint64, isPlayerVictim bool, auraType uint32) int32 {
	if s == nil || s.server == nil {
		return 0
	}
	var total int32
	if isPlayerVictim {
		if vs := s.server.findSessionByGUID(targetGUID); vs != nil {
			total = vs.totalAuraModifier(auraType)
		}
	} else if s.player != nil {
		total = s.server.creatureAuraTypeSum(creatureAuraKeyForPlayer(*s.player, targetGUID), auraType)
	}
	return total * 100
}

// [0] critReductionBP (from defender resilience)
// [1] hitBonusBP (from attacker hit rating)
// [2] critBonusBP (the attacker's crit-done chance minus the 500 base:
// the stored PLAYER_*_CRIT_PERCENTAGE field for player attackers,
// agility+rating when the fields were never derived)
// [3] expertiseBP (reduces defender dodge and parry). Player attackers
// pass GetExpertiseDodgeParryReductionPct (Player::GetExpertiseDodgeOrParryReduction,
// Player.cpp:5540; 0 for ranged); creature attackers pass
// creatureExpertiseReductionBP (C++ reduces both dodge and parry by
// GetTotalAuraModifier(240)/4.0f percent for non-player attackers,
// Unit.cpp:2700-2703 and 2756-2759).
// [4] victimDodgeBP (see below)
// [5] attackerDodgeReductionBP: the attacker's
// SPELL_AURA_MOD_COMBAT_RESULT_CHANCE (248, MiscValue == VICTIMSTATE_DODGE)
// total in basis points — C++ GetUnitDodgeChance (Unit.cpp:2694-2695) adds the
// attacker's 248 total to the victim's dodge chance (Go's caller folds it in
// as attackerDodgeReductionBP for the shared leg).
// percent-scale aura amount to the percent-scale chance, and both melee roll
// sites scale the result by 100 (Unit.cpp:2206, 2589), so the Go basis-point
// table adds amount*100.
// [6] parryExpertiseBP (optional): parry-only expertise reduction in basis
// points — C++ Unit::GetUnitParryChance's creature arm
// (GetTotalAuraModifier(SPELL_AURA_MOD_EXPERTISE)/4.0f, Unit.cpp:2756-2759).
// The dodge twin (Unit.cpp:2700-2703) now rides [3]; absent, it defaults
// to [3], matching the player arm where GetExpertiseDodgeOrParryReduction
// covers both.
// [7] victimParryBonusBP (optional): the creature victim's
// SPELL_AURA_MOD_PARRY_PERCENT (47) total in basis points — C++
// GetUnitParryChance adds the victim's 47 total to the 5% base
// (Unit.cpp). Absent means none.
// [8] victimBlockBonusBP (optional): the creature victim's
// SPELL_AURA_MOD_BLOCK_PERCENT (51) total in basis points — C++
// GetUnitBlockChance adds the victim's 51 total to the 5% base
// (Unit.cpp). Absent means none.
// [11] victimDodgeBonusBP (optional): the creature victim's
// SPELL_AURA_MOD_DODGE_PERCENT (49) total in basis points — C++
// GetUnitDodgeChance adds the victim's 49 total to the 5% base
// (Unit.cpp:2676-2681). Absent means none. (Slots [9]/[10] are the player
// victim's derived parry/block percentages.)
// [12] victimFlatCritTakenBP (optional): the victim's pre-resilience crit-taken
// flat in basis points — SPELL_AURA_MOD_ATTACKER_MELEE/RANGED_CRIT_CHANCE
// (187/188) total plus the caster-matched SPELL_AURA_MOD_CRIT_CHANCE_FOR_CASTER
// (308) total (Unit::GetUnitCriticalChanceTaken, Unit.cpp:2861-2867). C++ adds
// these before ApplyResilience, so callers fold them into the resilience base
// when computing [0]. Signed; absent means none.
// [13] victimSpellWeaponCritBP (optional): the victim's
// SPELL_AURA_MOD_ATTACKER_SPELL_AND_WEAPON_CRIT_CHANCE (197) total in basis
// points — C++ applies it after resilience (Unit.cpp:2875). Signed; absent
// means none.
// [14] attackerCritAdjustBP (optional): signed adjustment to the 5% crit base
// in basis points — non-player attackers add their
// SPELL_AURA_MOD_WEAPON_CRIT_PERCENT (52) + SPELL_AURA_MOD_CRIT_PCT (290)
// totals (Unit::GetUnitCriticalChanceDone, Unit.cpp:2839-2842), and
// CREATURE_FLAG_EXTRA_NO_CRIT (0x20000) zeroes the whole base, so callers pass
// -500 plus the aura totals. Absent means none (player/pet callers).
// meleeCritChanceAgainstBP composes Unit::GetUnitCriticalChanceAgainst
// (Unit.cpp:2901-2905) in basis points, exactly like rollMeleeOutcome's
// crit arm below: the 5% base, the victim-type skill arm (player
// -skillDiff*0.04%, creature -skillDiff*0.12% minus 3% when
// skillDiff>=15), the attacker's crit bonus, the victim-side 187/188+308
// flat (pre-resilience), the resilience reduction, the 197 total
// (post-resilience) and the creature 52/290 adjustment (NO_CRIT zeroes
// the base, -500). Clamped at zero like C++. Callers gather the arms
// from the same helpers the melee rolls use, so the bridge and the
// roll can never drift apart.
func meleeCritChanceAgainstBP(attackerLevel, victimLevel uint8, isPlayerVictim bool, critBonusBP, victimFlatCritTakenBP, victimSpellWeaponCritBP, critReductionBP, attackerCritAdjustBP int32, victimDefenseSkill uint32, attackerWeaponSkill int32) int32 {
	if attackerLevel == 0 {
		attackerLevel = 1
	}
	if victimLevel == 0 {
		victimLevel = 1
	}
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2861): the miss-style
	// skill arm reads victimMaxSkillValueForLevel - attackerWeaponSkill,
	// and the defense-skill arm reads the victim's defense skill
	// (Unit::GetDefenseSkillValue, Unit.cpp:2638) minus the attacker
	// weapon skill — a player victim's defense rating lowers the crit
	// chance taken. attackerWeaponSkill is the caller's
	// GetWeaponSkillValue (Unit.cpp:2907); 0 is legitimate (off-hand with
	// no weapon), so callers always pass a real value here.
	skillDiff := int32(victimLevel)*5 - attackerWeaponSkill
	if victimDefenseSkill > 0 {
		skillDiff = int32(victimDefenseSkill) - attackerWeaponSkill
	}
	critChance := int32(500)
	if isPlayerVictim {
		critChance -= skillDiff * 4
	} else {
		critChance -= skillDiff * 12
		if skillDiff >= 15 {
			critChance -= 300
		}
	}
	// critBonusBP is the done chance minus the 500 base (see the roll
	// above); it adds unconditionally, like C++.
	critChance += critBonusBP
	if victimFlatCritTakenBP != 0 {
		critChance += victimFlatCritTakenBP
	}
	if critReductionBP > 0 {
		critChance -= critReductionBP
	}
	if victimSpellWeaponCritBP != 0 {
		critChance += victimSpellWeaponCritBP
	}
	if attackerCritAdjustBP != 0 {
		critChance += attackerCritAdjustBP
	}
	if critChance < 0 {
		critChance = 0
	}
	return critChance
}

// defenseSkillValue mirrors Unit::GetDefenseSkillValue (Unit.cpp:2638-2656)
// for a player victim: in PvP (player attacker) GetMaxSkillValue(95),
// otherwise the current skill value, plus the CR_DEFENSE_SKILL rating
// bonus in both cases. A missing skill row on the non-PvP arm reads as
// max (5/level) rather than 0, so an unloaded skill table can never
// inflate crit taken.
// Creature victims read GetMaxSkillValueForLevel = 5*level, which the
// melee roll already models, so call sites only pass this for players.
func (s *session) defenseSkillValue(vsPlayerAttacker bool) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	level := s.player.Level
	if level == 0 {
		level = 1
	}
	maxSkill := uint32(level) * 5
	var base uint32
	if vsPlayerAttacker {
		// Unit.cpp:2642-2644: PvP reads GetMaxSkillValue(SKILL_DEFENSE)
		// — stored max plus temp/permanent bonuses — not 5*level.
		base = uint32(s.playerSkillMaxValue(95))
	} else {
		base = s.getSkillValue(95)
		if base == 0 {
			base = maxSkill
		}
	}
	return base + uint32(s.ratingBonusValue(CombatRatingDefenseSkill))
}

// playerSkillMaxValue mirrors Player::GetMaxSkillValue (Player.cpp:6257):
// the stored max plus the temporary and permanent bonuses, clamped at 0.
// A missing skill row returns 0, like C++ (no max-fallback here, unlike
// defenseSkillValue above).
func (s *session) playerSkillMaxValue(skillID uint32) int32 {
	if s == nil || s.player == nil {
		return 0
	}
	for _, skill := range s.player.Skills {
		if uint32(skill.Skill) == skillID {
			temp, talent := s.skillAuraBonus(skillID)
			total := int32(skill.Max) + int32(int16(skill.Bonus)) + temp + talent
			if total < 0 {
				return 0
			}
			return total
		}
	}
	return 0
}

// weaponSkillValue mirrors Unit::GetWeaponSkillValue (Unit.cpp:2907-2956)
// for a player attacker: the current weapon skill for attType (the max
// skill in PvP, i.e. when the target is controlled by a player, and in
// feral form), plus the CR_WEAPON_SKILL rating and the per-attack-type
// weapon-skill rating. A missing off-hand/ranged weapon reads 0 for those
// attacks; base attack without a weapon reads the unarmed skill. The
// weapon lookup uses the non-disarm leg on purpose: C++
// GetWeaponForAttack(attType, true) gates only on broken weapons and feral
// form (Player.cpp:10083-10109), so a disarmed attacker keeps its weapon
// skill value.
func (s *session) weaponSkillValue(ctx context.Context, attType protocol.WeaponAttackType, targetControlledByPlayer bool) int32 {
	if s == nil || s.player == nil {
		return 0
	}
	level := s.player.Level
	if level == 0 {
		level = 1
	}
	maxSkill := int32(level) * 5
	if s.player.isInFeralForm() {
		// C++ order (Unit.cpp:2912-2919): GetWeaponForAttack(useable)
		// is null in feral form, so the attType != BASE_ATTACK &&
		// !item arm returns 0 before the feral max-skill arm —
		// only base attack reads the maximized feral skill.
		if attType != protocol.BaseAttack {
			return 0
		}
		return maxSkill
	}
	slot := uint8(equipSlotMainhand)
	if attType == protocol.OffAttack {
		slot = uint8(equipSlotOffhand)
	} else if attType == protocol.RangedAttack {
		slot = uint8(equipSlotRanged)
	}
	skillID := skillUnarmed
	if instanceGUID, entry := s.equippedWeaponInstance(ctx, slot, false); entry != 0 {
		if tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, entry); ok {
			broken := false
			if tmpl.MaxDurability > 0 && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				var durability int64
				if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`, instanceGUID).Scan(&durability); err == nil && durability == 0 {
					broken = true
				}
			}
			if broken {
				if attType != protocol.BaseAttack {
					return 0
				}
			} else {
				// A subclass that trains no skill maps to 0, and
				// Player::GetSkillValue(0) is 0 (Player.cpp:6240) —
				// not the unarmed fallback, which only applies when
				// there is no item at all.
				skillID = weaponSkillForSubClass(tmpl.SubClass)
			}
		}
	} else if attType != protocol.BaseAttack {
		return 0
	}
	var value int32
	if targetControlledByPlayer {
		value = s.playerSkillMaxValue(skillID)
	} else {
		value = s.playerSkillTotalValue(skillID)
	}
	value += int32(uint32(s.ratingBonusValue(CombatRatingWeaponSkill)))
	switch attType {
	case protocol.BaseAttack:
		value += int32(uint32(s.ratingBonusValue(CombatRatingWeaponSkillMainhand)))
	case protocol.OffAttack:
		value += int32(uint32(s.ratingBonusValue(CombatRatingWeaponSkillOffhand)))
	case protocol.RangedAttack:
		value += int32(uint32(s.ratingBonusValue(CombatRatingWeaponSkillRanged)))
	}
	return value
}

// storedCritBonusBP is the white-roll crit-done term from the derived
// PLAYER_*_CRIT_PERCENTAGE fields (Unit::GetUnitCriticalChanceDone,
// Unit.cpp:2819-2857): the stored field already folds the Gt base, the
// agility term, the crit rating and the 52/290 flat auras, so the roll's
// hardcoded 500 base must not be added on top of it. The result is the
// roll's critBonusBP (done minus the 500 base); when the fields were
// never derived (no Gt data) it falls back to the legacy agility+rating
// term so white crit keeps its 5% base.
func (s *session) storedCritBonusBP(attType protocol.WeaponAttackType) int32 {
	if s == nil || s.player == nil {
		return 0
	}
	var stored float32
	var legacy float64
	switch attType {
	case protocol.OffAttack:
		stored = s.player.OffhandCrit
		legacy = s.getMeleeCritPct()
	case protocol.RangedAttack:
		stored = s.player.RangedCrit
		legacy = s.getRangedCritPct()
	default:
		stored = s.player.MeleeCrit
		legacy = s.getMeleeCritPct()
	}
	if stored > 0 {
		return int32(math.Round(float64(stored)*100)) - 500
	}
	return int32(math.Round(legacy * 100))
}

// index = class-1); shared with the dodge percentage's inline twin.
var missDiminishingK = [...]float32{0.956, 0.956, 0.988, 0.988, 0.983, 0.956, 0.988, 0.983, 0.983, 0, 0.972}

// missPercentageFromDefenseBP mirrors Player::GetMissPercentageFromDefense
// (StatSystem.cpp:729-737): the nondiminishing leg is (current defense
// skill - max skill) * 0.04%, the diminishing leg is the defense-rating
// bonus * 0.04% run through CalculateDiminishingReturns (StatSystem.cpp:
// 692-711) with miss_cap 16.0 (StatSystem.cpp:714-727). Zero when the
// victim has no above-cap defense.
func (s *session) missPercentageFromDefenseBP() int32 {
	if s == nil || s.player == nil {
		return 0
	}
	level := s.player.Level
	if level == 0 {
		level = 1
	}
	maxSkill := uint32(level) * 5
	skill := s.getSkillValue(95)
	if skill == 0 {
		skill = maxSkill
	}
	nondiminishing := float64(int32(skill)-int32(maxSkill)) * 0.04
	diminishing := s.ratingBonusValue(CombatRatingDefenseSkill) * 0.04
	if diminishing <= 0 {
		return int32(math.Round(nondiminishing * 100))
	}
	classIdx := int(s.player.Class) - 1
	if classIdx < 0 || classIdx >= len(missDiminishingK) {
		return int32(math.Round(nondiminishing * 100))
	}
	k := float64(missDiminishingK[classIdx])
	result := 16.0*diminishing/(diminishing+16.0*k) + nondiminishing
	return int32(math.Round(result * 100))
}

// critTakenBP gathers the victim-side arms of
// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880) for the unit
// behind victimGUID: the pre-resilience 187/188+308 flat and the
// post-resilience 197 total, both in basis points, plus whether the
// victim is a player, its level and its session (nil for creatures).
// An unresolvable victim reads zero arms at level 1, so the bridge
// answers 0 rather than failing the handler.
func (srv *Server) critTakenBP(attackerGUID, victimGUID uint64, mapID, instanceID uint32, ranged bool) (flatBP, weaponBP int32, isPlayerVictim bool, victimLevel uint8, victimSess *session) {
	if srv == nil || victimGUID == 0 {
		return 0, 0, false, 1, nil
	}
	if vicSess := srv.findSessionByGUID(victimGUID); vicSess != nil && vicSess.player != nil {
		flatMod := uint32(spellAuraModAttackerMeleeCritChance)
		if ranged {
			flatMod = spellAuraModAttackerRangedCritChance
		}
		flatBP = int32(math.Round(float64(vicSess.playerAuraModifier(flatMod))*100)) +
			int32(math.Round(vicSess.victimCritChanceForCaster(attackerGUID)*100))
		weaponBP = int32(math.Round(float64(vicSess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)) * 100))
		return flatBP, weaponBP, true, vicSess.player.Level, vicSess
	}
	if m := srv.findCreatureMotion(mapID, instanceID, victimGUID); m != nil {
		key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: victimGUID}
		flatMod := uint32(spellAuraModAttackerMeleeCritChance)
		if ranged {
			flatMod = spellAuraModAttackerRangedCritChance
		}
		flatBP = creatureAuraModifierSum(srv, key, flatMod)*100 +
			int32(math.Round(creatureVictimCritChanceForCaster(srv, key, attackerGUID)*100))
		weaponBP = creatureAuraModifierSum(srv, key, spellAuraModAttackerSpellAndWeaponCritChance) * 100
		return flatBP, weaponBP, false, uint8(m.Level), nil
	}
	return 0, 0, false, 1, nil
}

func rollMeleeOutcome(attackerLevel, victimLevel uint8, isPlayerOrPetAttacker, isPlayerVictim, isPetVictim, attackerNoCrush, attackerCanCrush, victimSitting bool, isDualWielding bool, canBlock, canParry, canDodge bool, modifiers ...int32) (protocol.MeleeHitOutcome, uint32, uint8) {
	if attackerLevel == 0 {
		attackerLevel = 1
	}
	if victimLevel == 0 {
		victimLevel = 1
	}

	var critReductionBP, hitBonusBP, critBonusBP, expertiseBP int32
	if len(modifiers) > 0 {
		critReductionBP = modifiers[0]
	}
	if len(modifiers) > 1 {
		hitBonusBP = modifiers[1]
	}
	if len(modifiers) > 2 {
		critBonusBP = modifiers[2]
	}
	if len(modifiers) > 3 {
		expertiseBP = modifiers[3]
	}
	// Optional 5th modifier: the victim's Gt-based dodge percentage in basis
	// points (PLAYER_DODGE_PERCENTAGE). Present only when the victim is a
	// player whose derived stats are known; -1 keeps the legacy fallback.
	victimDodgeBP := int32(-1)
	if len(modifiers) > 4 {
		victimDodgeBP = modifiers[4]
	}
	// Optional 6th modifier: the attacker's MOD_COMBAT_RESULT_CHANCE dodge
	// reduction in basis points (Unit.cpp:2694-2695); absent means none.
	attackerDodgeReductionBP := int32(0)
	if len(modifiers) > 5 {
		attackerDodgeReductionBP = modifiers[5]
	}
	// Optional 7th modifier: the parry-only expertise reduction in basis
	// points. For non-player attackers C++ reduces parry by
	// GetTotalAuraModifier(SPELL_AURA_MOD_EXPERTISE, 240)/4.0f percent
	// (Unit::GetUnitParryChance, Unit.cpp:2756-2759); since
	// GetUnitDodgeChance carries the same creature arm (Unit.cpp:2700-2703),
	// creature call sites now pass the value in [3] as well and this slot
	// carries the identical value for positional stability. The player arm
	// folds expertise into expertiseBP for both dodge and parry, so the
	// default is expertiseBP.
	parryExpertiseBP := expertiseBP
	if len(modifiers) > 6 {
		parryExpertiseBP = modifiers[6]
	}
	// Optional 8th/9th modifiers: the creature victim's SPELL_AURA_MOD_PARRY_PERCENT
	// (47) / SPELL_AURA_MOD_BLOCK_PERCENT (51) totals in basis points —
	// C++ GetUnitParryChance / GetUnitBlockChance add the victim's 47/51
	// total to the 5% base (Unit.cpp). Absent means none.
	victimParryBonusBP := int32(0)
	if len(modifiers) > 7 {
		victimParryBonusBP = modifiers[7]
	}
	victimBlockBonusBP := int32(0)
	if len(modifiers) > 8 {
		victimBlockBonusBP = modifiers[8]
	}
	// Optional 12th modifier: the creature victim's SPELL_AURA_MOD_DODGE_PERCENT
	// (49) total in basis points — C++ GetUnitDodgeChance adds the victim's 49
	// total to the 5% base (Unit.cpp:2676-2681). Absent means none.
	victimDodgeBonusBP := int32(0)
	if len(modifiers) > 11 {
		victimDodgeBonusBP = modifiers[11]
	}
	// Optional 10th/11th modifiers: the player victim's derived
	// PLAYER_PARRY_PERCENTAGE / PLAYER_BLOCK_PERCENTAGE in basis points.
	// These already fold base 5%, the defense-skill term, aura 47/51 and the
	// rating (Player::UpdateParryPercentage / UpdateBlockPercentage), so the
	// legs below must not add victimParryBonusBP / victimBlockBonusBP again
	// for player victims. -1 keeps the legacy 5%-base fallback.
	victimParryBP := int32(-1)
	if len(modifiers) > 9 {
		victimParryBP = modifiers[9]
	}
	victimBlockBP := int32(-1)
	if len(modifiers) > 10 {
		victimBlockBP = modifiers[10]
	}
	// Optional 13th/14th/15th modifiers: the victim-side crit-taken arms from
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880) — the pre-resilience
	// 187/188+308 flat [12], the post-resilience 197 total [13] — and the
	// attacker's crit-base adjustment [14] (creature 52/290 auras, NO_CRIT
	// zeroes the base). All signed basis points; absent means none.
	// [15] is the player victim's defense skill (Unit.cpp:2638) for the
	// crit leg and the crushing min-arm; [16] is the player victim's miss
	// chance from defense (StatSystem.cpp:729) in basis points for the
	// miss leg.
	victimFlatCritTakenBP := int32(0)
	if len(modifiers) > 12 {
		victimFlatCritTakenBP = modifiers[12]
	}
	victimSpellWeaponCritBP := int32(0)
	if len(modifiers) > 13 {
		victimSpellWeaponCritBP = modifiers[13]
	}
	attackerCritAdjustBP := int32(0)
	if len(modifiers) > 14 {
		attackerCritAdjustBP = modifiers[14]
	}
	// Optional 16th modifier: the victim's defense skill in skill
	// points (Unit::GetDefenseSkillValue, Unit.cpp:2638-2656) — the crit
	// leg (Unit.cpp:2861) and the crushing min-arm (Unit.cpp:2310-2320)
	// read defense skill, not 5/level. Absent or 0 keeps the 5/level
	// model; non-bot creature victims never pass it (defense is
	// 5*level there), bot victims pass GetCreatureDefense
	// (Creature.cpp:3716).
	victimDefenseSkill := int32(0)
	if len(modifiers) > 15 {
		victimDefenseSkill = modifiers[15]
	}
	// Optional 17th modifier: the victim's miss chance from defense
	// in basis points — a player victim's
	// GetMissPercentageFromDefense (StatSystem.cpp:729-737), a bot
	// victim's GetUnitMissChance creature arm (Unit.cpp:2770-2771).
	// Absent means none; non-bot creature victims never pass it
	// (their arm is exactly 0).
	victimMissFromDefenseBP := int32(0)
	if len(modifiers) > 16 {
		victimMissFromDefenseBP = modifiers[16]
	}
	// Optional 18th modifier: the attacker's weapon skill in skill
	// points (Unit::GetWeaponSkillValue, Unit.cpp:2907). Absent means
	// 5/level, which is exact for creature attackers (GetWeaponSkillValue
	// returns GetMaxSkillValueForLevel there); player attackers pass the
	// real value. 0 is a legitimate value (off-hand with no weapon), so
	// presence is the length check, not the value.
	attackerWeaponSkill := int32(attackerLevel) * 5
	if len(modifiers) > 17 {
		attackerWeaponSkill = modifiers[17]
	}

	// Weapon skill difference: victimMaxSkillValueForLevel (5/level) minus
	// the attacker's weapon skill (Unit::GetWeaponSkillValue, Unit.cpp:2907;
	// modifier [17] when the caller passes it, else 5/level, exact for
	// creature attackers). The miss/dodge/parry/block arms read this diff
	// (Unit.cpp:12433/2657/2708/2777); the crit arm reads the victim's
	// defense skill instead ([15], Unit.cpp:2861) below.
	skillDiff := int32(victimLevel)*5 - attackerWeaponSkill

	// 1. Miss chance: TrinityCore Unit::MeleeSpellMissChance (Unit.cpp:12408).
	var missChance int32
	if isPlayerVictim {
		// Unit::GetUnitMissChance (Unit.cpp:2762): 5% base plus the
		// victim's GetMissPercentageFromDefense term ([16], StatSystem.
		// cpp:729-737) — above-cap defense skill and defense rating make
		// attackers miss more. The final clamp below covers a negative
		// term (defense skill below max).
		// Skill arm (Unit.cpp:12433-12436): diff = victimMaxSkill -
		// attackerWeaponSkill; diff>0 adds diff*0.04%, else diff*0.02%
		// (percent) = 4/2 basis points per skill point.
		missChance = 500 + victimMissFromDefenseBP
		// Dual-wield +19% (Unit.cpp:12425-12426); no scaling on this arm.
		if isDualWielding {
			missChance += 1900
		}
		if skillDiff > 0 {
			missChance += skillDiff * 4
		} else {
			missChance += skillDiff * 2
		}
	} else {
		// PvE against creatures (Unit.cpp:12438-12444): diff>10 adds
		// 1% + (diff-10)*0.4%, else diff*0.1% (percent). The base is
		// GetUnitMissChance (Unit.cpp:2762-2774), whose creature arm
		// adds (defense - level*5)*0.04% ([16]/[17] bot leg).
		missChance = 500 + victimMissFromDefenseBP
		if skillDiff > 10 {
			missChance += 100 + (skillDiff-10)*40
		} else {
			missChance += skillDiff * 10
		}
		// Dual-wield +19% (Unit.cpp:12425-12426) lands BEFORE the
		// low-level scaling below in C++ order, so it is scaled too.
		if isDualWielding {
			missChance += 1900
		}
		// Low level mob scaling matching TC: if victimLevel < 10, missChance *= victimLevel / 10
		if victimLevel < 10 {
			missChance = int32(float64(missChance) * (float64(victimLevel) / 10.0))
		}
	}
	// Unit::MeleeSpellMissChance (Unit.cpp:12449-12459) subtracts the
	// m_modMelee/RangedHitChance, aura-54 and victim-184/185 sums
	// unconditionally - a negative hit bonus raises the miss chance.
	missChance -= hitBonusBP
	if missChance < 0 {
		missChance = 0
	}

	// 2. Dodge chance: TrinityCore Unit::GetUnitDodgeChance (Unit.cpp:2657).
	// For player victims the chance is the victim's Gt-based, diminished
	// PLAYER_DODGE_PERCENTAGE (Player::GetDodgeFromAgility, Player.cpp:5449)
	// plus 0.04% per point of defense-skill difference against the attacker
	// (5 skill per level = 20 basis points per level).
	dodgeChance := int32(0)
	if canDodge {
		if isPlayerVictim && victimDodgeBP >= 0 {
			dodgeChance = victimDodgeBP
			dodgeChance += skillDiff * 4
		} else {
			// Creature victims (Unit.cpp:2676-2681): 5% + aura 49 +
			// skillDiff*0.1% (diff<=10) or 1% + (diff-10)*0.1% (diff>10) —
			// both arms reduce to skillDiff*10 basis points.
			dodgeChance = 500 + victimDodgeBonusBP + skillDiff*10
		}
		if expertiseBP > 0 {
			dodgeChance -= expertiseBP
		}
		// Reduce the victim's dodge chance by the attacker's
		// SPELL_AURA_MOD_COMBAT_RESULT_CHANCE (248) auras with
		// MiscValue == VICTIMSTATE_DODGE (Unit.cpp:2694-2695).
		dodgeChance += attackerDodgeReductionBP
		if dodgeChance < 0 {
			dodgeChance = 0
		}
	}

	// 3. Parry chance: TrinityCore Unit::GetUnitParryChance (Unit.cpp:2708).
	parryChance := int32(0)
	if canParry {
		if isPlayerVictim && victimParryBP >= 0 {
			// PLAYER_PARRY_PERCENTAGE already folds base 5%, the
			// defense-skill term, aura 47 and parry rating
			// (Player::UpdateParryPercentage); the roll-time skill arm is
			// 0.04*skillDiff percent (Unit.cpp:2714).
			parryChance = victimParryBP + skillDiff*4
		} else {
			// Creature victims (Unit.cpp:2722-2728): 5% + aura 47 +
			// skillDiff*0.1% (diff<=10) or 1% + (diff-10)*1.6% (diff>10).
			parryChance = 500 + victimParryBonusBP
			if skillDiff <= 10 {
				parryChance += skillDiff * 10
			} else {
				parryChance += 100 + (skillDiff-10)*160
			}
		}
		if parryExpertiseBP > 0 {
			parryChance -= parryExpertiseBP
		}
		if parryChance < 0 {
			parryChance = 0
		}
	}

	// 4. Glancing blow: players/pets against higher level mobs; pets can
	// never be the victim (Unit.cpp:2276-2279:
	// victim->GetTypeId() != TYPEID_PLAYER && !victim->IsPet()), and
	// neither can NPCBots or their pets (Unit.cpp:2273-2275,
	// IsNPCBotOrPet) — callers fold both into isPetVictim.
	glancingChance := int32(0)
	if isPlayerOrPetAttacker && !isPlayerVictim && !isPetVictim && victimLevel > attackerLevel {
		glancingChance = 600 + (int32(victimLevel)-int32(attackerLevel))*600
		if glancingChance > 4000 {
			glancingChance = 4000
		}
	}

	// 5. Block chance: TrinityCore Unit::GetUnitBlockChance (Unit.cpp:2777).
	blockChance := int32(0)
	if canBlock {
		if isPlayerVictim && victimBlockBP >= 0 {
			// PLAYER_BLOCK_PERCENTAGE already folds base 5%, the
			// defense-skill term, aura 51 and block rating
			// (Player::UpdateBlockPercentage, StatSystem.cpp:601); the
			// roll-time skill arm is 0.04*skillDiff percent (Unit.cpp:2796).
			blockChance = victimBlockBP + skillDiff*4
		} else {
			// Creature victims (Unit.cpp:2804-2807): 5% + aura 51 +
			// skillDiff*0.1% (diff<=10) or 1% + (diff-10)*0.1% (diff>10) —
			// both arms reduce to 50*leveldif basis points.
			blockChance = 500 + victimBlockBonusBP + skillDiff*10
		}
		if blockChance < 0 {
			blockChance = 0
		}
	}

	// 6. Crit chance: TrinityCore Unit::GetUnitCriticalChanceTaken
	// (Unit.cpp:2858). The victim-type skill arms:
	// player: -skillDiff*0.04% (Unit.cpp:2889);
	// creature: -skillDiff*0.12%, minus 3% when skillDiff>=15 (Unit.cpp:2890-2894).
	// The skillDiff here is the defense-skill one (Unit.cpp:2861): a
	// player victim's defense skill ([15]) replaces 5*leveldif — defense
	// rating lowers crit taken. The attacker side is the weapon skill
	// ([17] when passed, else 5/level).
	critSkillDiff := skillDiff
	if victimDefenseSkill > 0 {
		critSkillDiff = victimDefenseSkill - attackerWeaponSkill
	}
	critChance := int32(500)
	if isPlayerVictim {
		critChance -= critSkillDiff * 4
	} else {
		critChance -= critSkillDiff * 12
		if critSkillDiff >= 15 {
			critChance -= 300
		}
	}
	// critBonusBP is the done chance minus the 500 base (the stored
	// PLAYER_*_CRIT_PERCENTAGE field for player attackers, Unit.cpp:2819);
	// it can be negative when the stored field is below 5%, so it adds
	// unconditionally — C++ adds the done chance as-is and clamps only the
	// final sum (Unit.cpp:2898).
	critChance += critBonusBP
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the victim-side
	// 187/188 + 308 flat is added before resilience, the 197 total after it,
	// then the defense-skill arm above; the roll clamps at zero like C++.
	if victimFlatCritTakenBP != 0 {
		critChance += victimFlatCritTakenBP
	}
	if critReductionBP > 0 {
		critChance -= critReductionBP
	}
	if victimSpellWeaponCritBP != 0 {
		critChance += victimSpellWeaponCritBP
	}
	if attackerCritAdjustBP != 0 {
		critChance += attackerCritAdjustBP
	}
	if critChance < 0 {
		critChance = 0
	}

	// 7. Crushing blow (Unit.cpp:2310-2331): the gate is
	// GetLevelForTarget(victim) >= victim->GetLevelForTarget(this)+4 with
	// !IsControlledByPlayer() and no victim-type gate at all — players are
	// NOT controlled by a player (m_ControlledByPlayer is only set on
	// minions/charms, Unit.cpp:6056/6219), so a player 4+ levels above the
	// victim crushes too (genuine pre-4.0.1 behavior), and mob-vs-pet
	// victims crush as well. attackerCanCrush carries the !IsControlledByPlayer
	// half plus the melee-table-only leg (ranged attacks never enter
	// RollMeleeOutcomeAgainst — DealMeleeDamage returns early for
	// RANGED_ATTACK, Unit.cpp:1206-1214 — so the ranged-white path passes
	// false); pets are controlled and can never crush. tmp =
	// attackerMaxSkillValueForLevel - min(victimDefenseSkill,
	// victimMaxSkillValueForLevel) clamped to >= 20, then tmp*200 - 1500. A
	// player victim's defense skill ([15]) feeds the min arm — defense
	// rating lowers the crushing chance; creature victims read 5*level,
	// so the min arm is vacuous for them. CREATURE_FLAG_EXTRA_NO_CRUSH
	// (0x20, CreatureData.h:42) bars the attacker from crushing
	// (Unit.cpp:2312).
	crushingChance := int32(0)
	if attackerCanCrush && !attackerNoCrush && attackerLevel >= victimLevel+4 {
		skillDiff := int32(attackerLevel-victimLevel) * 5
		if victimDefenseSkill > 0 {
			capped := victimDefenseSkill
			if capped > int32(victimLevel)*5 {
				capped = int32(victimLevel) * 5
			}
			skillDiff = int32(attackerLevel)*5 - capped
		}
		if skillDiff < 20 {
			skillDiff = 20
		}
		crushingChance = skillDiff*200 - 1500
	}

	roll := rand.IntN(10000)
	sum := int32(0)

	// 1. MISS
	sum += missChance
	if roll < int(sum) {
		return protocol.MeleeHitMiss, protocol.HitInfoMiss, protocol.VictimStateIntact
	}

	// 1a. Sitting player victims always take a crit when the attacker has
	// nonzero crit chance (Unit.cpp:2246-2247: "always crit against a sitting
	// target (except 0 crit chance)") — checked after the miss roll, before
	// the dodge/parry/glancing/block arms.
	if isPlayerVictim && victimSitting && critChance > 0 {
		return protocol.MeleeHitCrit, protocol.HitInfoAffectsVictim | protocol.HitInfoCriticalHit, protocol.VictimStateHit
	}

	// 2. DODGE
	sum += dodgeChance
	if roll < int(sum) {
		return protocol.MeleeHitDodge, protocol.HitInfoAffectsVictim, protocol.VictimStateDodge
	}

	// 3. PARRY
	if parryChance > 0 {
		sum += parryChance
		if roll < int(sum) {
			return protocol.MeleeHitParry, protocol.HitInfoAffectsVictim, protocol.VictimStateParry
		}
	}

	// 4. GLANCING
	if glancingChance > 0 {
		sum += glancingChance
		if roll < int(sum) {
			return protocol.MeleeHitGlancing, protocol.HitInfoAffectsVictim | protocol.HitInfoGlancing, protocol.VictimStateHit
		}
	}

	// 5. BLOCK
	if blockChance > 0 {
		sum += blockChance
		if roll < int(sum) {
			return protocol.MeleeHitBlock, protocol.HitInfoAffectsVictim | protocol.HitInfoBlock, protocol.VictimStateHit
		}
	}

	// 6. CRIT
	if critChance > 0 {
		sum += critChance
		if roll < int(sum) {
			return protocol.MeleeHitCrit, protocol.HitInfoAffectsVictim | protocol.HitInfoCriticalHit, protocol.VictimStateHit
		}
	}

	// 7. CRUSHING
	if crushingChance > 0 {
		sum += crushingChance
		if roll < int(sum) {
			return protocol.MeleeHitCrushing, protocol.HitInfoAffectsVictim | protocol.HitInfoCrushing, protocol.VictimStateHit
		}
	}

	return protocol.MeleeHitNormal, protocol.HitInfoAffectsVictim, protocol.VictimStateHit
}

func buildAttackerStateUpdate(attacker, victim uint64, damage, overkill uint32) []byte {
	return protocol.BuildAttackerStateUpdate(attacker, victim, damage, overkill, protocol.HitInfoAffectsVictim, protocol.VictimStateHit, 0)
}

// handleDuelAccepted processes CMSG_DUEL_ACCEPTED (0x16C).
// Reference: WorldSession::HandleDuelAcceptedOpcode (DuelHandler.cpp:25-51).
func (s *session) handleDuelAccepted(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// DuelHandler.cpp:27-28: no duel, the acceptor is the initiator, or the
	// duel already left DUEL_STATE_CHALLENGED -> silent return. The
	// IN_PROGRESS leg (DuelTeam != 0, set when the 3s countdown elapses) has
	// no duelCountdown equivalent — without it a duplicate accept re-armed
	// the countdown mid-duel.
	if s.duelPartner == 0 || s.duelInitiator || s.duelCountdown || s.player.DuelTeam != 0 {
		return true
	}
	var partner *session
	if s.server != nil {
		partner = s.server.findSessionByGUID(s.duelPartner)
	}
	// DuelHandler.cpp:31-32: recvPacket >> guid — a raw 8-byte read, not
	// packed; the arbiter GUID on the wire must match the opponent's
	// PLAYER_DUEL_ARBITER (both sides share the flag object, so the
	// local copy is the equivalent check).
	r := protocol.NewReader(payload)
	arbiterGUID, err := r.ReadU64()
	if err != nil || arbiterGUID != s.player.DuelArbiter {
		return true
	}
	// DuelHandler.cpp:44-45: StartTime = now + 3, state -> DUEL_STATE_COUNTDOWN.
	s.duelCountdown = true
	if partner != nil {
		partner.duelCountdown = true
	}
	buf := protocol.NewBuffer(4)
	buf.WriteU32(3000) // 3000ms duel countdown
	_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_COUNTDOWN), buf.Bytes(), true)
	if partner != nil {
		_ = partner.write(uint16(protocol.OpcodeSMSG_DUEL_COUNTDOWN), buf.Bytes(), true)
	}

	// Initialize arbiter coordinates if not yet set
	if s.duelArbiterX == 0 && s.duelArbiterY == 0 && partner != nil && partner.player != nil {
		midX := s.player.X + (partner.player.X-s.player.X)/2
		midY := s.player.Y + (partner.player.Y-s.player.Y)/2
		midZ := s.player.Z
		s.duelArbiterX, s.duelArbiterY, s.duelArbiterZ = midX, midY, midZ
		partner.duelArbiterX, partner.duelArbiterY, partner.duelArbiterZ = midX, midY, midZ
	}

	// Player::UpdateDuelFlag (Player.cpp:20785-20797): COUNTDOWN elapsed ->
	// OnPlayerDuelStart hook, PLAYER_DUEL_TEAM 1/2, state IN_PROGRESS. (The
	// hook has no Go dispatch bridge; see the duel_reset audit.)
	partnerGUID := s.duelPartner
	time.AfterFunc(3*time.Second, func() {
		if s.player == nil || !s.duelCountdown || s.duelPartner != partnerGUID {
			return
		}
		// Player::UpdateDuelFlag (Player.cpp:20785-20797): the OnPlayerDuelStart
		// hook fires when the countdown elapses, before PLAYER_DUEL_TEAM 1/2
		// are assigned. Eluna arg order is (event, player1, player2) = (this, opponent).
		if partner != nil && partner.player != nil && partner.duelPartner == s.playerGUID {
			s.triggerPlayerEvent(context.Background(), scripting.PlayerEventDuelStart, s.luaPlayer(), partner.luaPlayer())
		}
		s.duelCountdown = false
		s.duelStartedAt = time.Now()
		s.player.DuelTeam = 1
		s.sendPlayerUpdate()
		if partner != nil && partner.player != nil && partner.duelPartner == s.playerGUID {
			partner.duelCountdown = false
			partner.duelStartedAt = s.duelStartedAt
			partner.player.DuelTeam = 2
			partner.sendPlayerUpdate()
		}
	})
	return true
}

// handleDuelCancelled processes CMSG_DUEL_CANCELLED (0x16D).
// Reference: WorldSession::HandleDuelCancelledOpcode (DuelHandler.cpp:53-74).
func (s *session) handleDuelCancelled(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// DuelHandler.cpp:55-57: C++ reads a raw 8-byte guid from the wire even
	// though it is unused — a short packet throws and the duel is left
	// untouched, so the read comes before the state checks.
	r := protocol.NewReader(payload)
	if _, err := r.ReadU64(); err != nil {
		return true
	}
	// DuelHandler.cpp:59-60: no duel requested or already completed -> silent
	// return (no SMSG_DUEL_COMPLETE).
	if s.duelPartner == 0 {
		return true
	}
	// Player surrendered in an active duel using /forfeit (TC: HandleDuelCancelledOpcode:62-69)
	if s.player.DuelTeam != 0 {
		// CombatStopWithPets(true) on both duelists (DuelHandler.cpp:68-69),
		// surrendering player first: non-melee + autorepeat interrupt,
		// AttackStop, RemoveAllAttackers, SMSG_CANCEL_COMBAT, in-combat
		// clear, and the full per-minion CombatStop(true) leg.
		s.combatStopWithPets(ctx, true)
		if s.server != nil {
			if partner := s.server.findSessionByGUID(s.duelPartner); partner != nil {
				partner.combatStopWithPets(ctx, true)
			}
		}
		// DuelHandler.cpp:68: the surrendering player casts 7267 (beg) on
		// themselves BEFORE DuelComplete(DUEL_WON). The damage-win path
		// casts it the same way at its own call site (Unit.cpp:972, in
		// duelDefeatOnDamage); DuelComplete itself only casts 52852
		// (victory cheer) on the winner (Player.cpp:7398-7400).
		s.castVisualSpell(7267)
		s.endDuel(true, s.duelPartner, false)
		return true
	}
	s.endDuel(false, 0, false)
	return true
}

// combatStopWithPets mirrors Unit::CombatStopWithPets (Unit.cpp:5828-5845) for
// a player session: the owner's CombatStop (Unit.cpp:5809-5826, the own attack
// stop + out-of-combat flag) plus the same stop for every controlled unit
// (m_Controlled: the PetGUID pet, charmed creatures and other minions via
// motionControlledBy). The npcbot leg (Unit.cpp:5835-5846) stays out: Go
// has npcbot config but no bot entities to stop. includingCast interrupts
// non-melee casts and autorepeat,
// matching CombatStop(true); false leaves casts alone.
func (s *session) combatStopWithPets(ctx context.Context, includingCast bool) {
	if s == nil || s.player == nil {
		return
	}
	if includingCast {
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
	}
	// Unit::AttackStop (Unit.cpp:5763-5789) sends SMSG_ATTACK_STOP only when
	// an attack was actually in progress.
	if victim := s.attackTarget; victim != 0 {
		s.attackTarget = 0
		s.meleeAttackSuppressed = false
		_ = s.sendAttackStop(victim, false)
	}
	s.cancelNextSwingSpell()
	// Unit::CombatStop (Unit.cpp:5815): RemoveAllAttackers — every attacker
	// of this unit stops attacking it, ahead of the cancel packet.
	if s.server != nil {
		s.server.removeCreatureAttackers(s.player.Map, s.player.InstanceID, s.playerGUID)
	}
	// Unit::CombatStop (Unit.cpp:5817): the forced attack cancel goes to
	// every player unconditionally, whether or not a swing was in flight.
	s.sendAttackSwingCancelAttack()
	if s.server != nil {
		// EndAllPvECombat (CombatManager.cpp:344-351):
		// RemoveMeFromThreatLists — creatures holding threat without
		// targeting the player must not re-engage after the stop.
		s.server.removeThreatVictimFromAllLists(s.player.Map, s.player.InstanceID, s.playerGUID)
	}
	markPlayerOutOfCombat(ctx, s)
	if s.server != nil {
		// Unit::CombatStopWithPets (Unit.cpp:5832-5833): each controlled
		// unit runs CombatStop(includingCast) the same way. The pet legs
		// after it cover a pet motion the controlled enumeration missed
		// (OwnerGUID unstamped); both are no-ops when it was enumerated.
		s.server.stopControlledCreatureAttacks(s.player.Map, s.player.InstanceID, s.playerGUID, includingCast)
		s.stopOwnPetAttacks()
		if s.player.PetGUID != 0 {
			s.server.removeCreatureAttackers(s.player.Map, s.player.InstanceID, s.player.PetGUID)
		}
	}
}

// DuelCompleteType mirrors TrinityCore's DuelCompleteType enum.
type DuelCompleteType uint8

const (
	DuelInterrupted DuelCompleteType = 0
	DuelWon         DuelCompleteType = 1
	DuelFled        DuelCompleteType = 2
)

// buildDuelWinner builds SMSG_DUEL_WINNER (0x16B).
// Reference: Player::DuelComplete (Player.cpp:7353-7358).
func buildDuelWinner(fled bool, winnerName, loserName string) []byte {
	packet := protocol.NewBuffer(1 + len(winnerName) + 1 + len(loserName) + 1)
	if fled {
		packet.WriteU8(1)
	} else {
		packet.WriteU8(0)
	}
	packet.WriteCString(winnerName)
	packet.WriteCString(loserName)
	return packet.Bytes()
}

// castVisualSpell broadcasts SMSG_SPELL_GO for instant non-combat visual spells (e.g. kneel 7267, victory cheer 52852).
func (s *session) castVisualSpell(spellID uint32) {
	if s == nil || s.player == nil {
		return
	}
	target := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: s.playerGUID}
	// SendSpellGo (Spell.cpp:4292/4295/4297/4316/4325): every call site
	// casts triggered (Unit.cpp:972, DuelHandler.cpp:71, Player.cpp:7399,
	// Battleground.cpp:318), so PENDING applies and CastID is 0 (Spell.cpp:4331/602); POWER_LEFT_SELF applies
	// for the player caster when the resolved spell's power is not health
	// (login-effect 836 precedent, characters.go); NO_GCD (:4325) has no
	// caster gate, so it applies when the resolved spell has no start
	// recovery time; AMMO (:4295) applies when the resolved spell carries
	// REQ_AMMO or CU_NEEDS_AMMO_DATA, with the ammo block from
	// spellGoAmmoData (no packet ctx here, so the data query runs only
	// when the attribute gate fires); ADJUST_MISSILE (:4316) stays off —
	// the hand-built target carries no packet traj speed (HasTraj is
	// m_speed != 0, Spell.h:198). An unresolved spell keeps PENDING
	// only — the flag without power bytes would corrupt parsing.
	castFlags := spellCastFlagGo | spellCastFlagPending
	var remainingPower *uint32
	var goExtras protocol.SpellGoTrailerExtras
	castTimeStamp := uint32(time.Now().UnixMilli())
	if s.server != nil && s.server.Data != nil {
		if spellInfo, found, err := s.server.Data.Spell(spellID); err == nil && found {
			target = finalizeSessionSrcTarget(spellInfo, spellGoPacketTarget(spellInfo, target), false, s.player.X, s.player.Y, s.player.Z)
			if spellInfo.PowerType != 0xFFFFFFFE && int(spellInfo.PowerType) < len(s.player.Powers) {
				castFlags |= protocol.SpellCastFlagPowerLeftSelf
				power := s.player.Powers[spellInfo.PowerType]
				remainingPower = &power
			}
			if spellInfo.StartRecoveryTime == 0 {
				castFlags |= protocol.SpellCastFlagNoGCD
			}
			if spellInfo.Attributes&spellAttr0ReqAmmo != 0 || spellInfo.AttributesCu&spellAttr0CUNeedsAmmoData != 0 {
				castFlags |= protocol.SpellCastFlagAmmo
				goExtras.Ammo = s.spellGoAmmoData(context.Background())
			}
		}
	}
	castPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags, castTimeStamp, []uint64{s.playerGUID}, nil, target, remainingPower, goExtras)
	_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), castPkt, true)
	if s.server != nil {
		nearbyPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags&^protocol.SpellCastFlagPowerLeftSelf, castTimeStamp, []uint64{s.playerGUID}, nil, target, nil, goExtras)
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELL_GO), nearbyPkt, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
}

// checkDuelBounds checks distance to duel arbiter (flag).
// > 50yd sends SMSG_DUEL_OUTOFBOUNDS and starts 10s timer.
// <= 40yd sends SMSG_DUEL_INBOUNDS and resets timer.
// > 10s out of bounds ends duel as fled.
// Reference: Player::CheckDuelOutOfBounds (Player.cpp:7290-7321).
func (s *session) checkDuelBounds() {
	if s == nil || s.player == nil || s.duelPartner == 0 || s.player.DuelArbiter == 0 || s.server.gameObjectState(s.player.Map, s.player.InstanceID, s.player.DuelArbiter) == nil {
		return
	}
	dist := distance3D(s.player.X, s.player.Y, s.player.Z, s.duelArbiterX, s.duelArbiterY, s.duelArbiterZ) - float64(inspectCombatReach(s.player))
	now := time.Now()
	if s.duelOutOfBounds.IsZero() {
		if dist > 50.0 {
			s.duelOutOfBounds = now.Add(10 * time.Second)
			_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_OUTOFBOUNDS), []byte{}, true)
			partner := s.duelPartner
			time.AfterFunc(10*time.Second, func() {
				if s.player != nil && s.duelPartner == partner && !s.duelOutOfBounds.IsZero() && time.Now().After(s.duelOutOfBounds) {
					s.checkDuelBounds()
				}
			})
		}
	} else {
		if dist <= 40.0 {
			s.duelOutOfBounds = time.Time{}
			_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_INBOUNDS), []byte{}, true)
		} else if now.After(s.duelOutOfBounds) {
			s.endDuel(false, s.duelPartner, true)
		}
	}
}

// clearDuelComboPointsAgainst ports the combo-point cleanup of
// Player::DuelComplete (Player.cpp:7421-7427): banked combo points are lost
// when the combo target's GetControllingPlayer is the duel opponent — the
// opponent themselves or any creature they control (pet, guardian, charmed
// unit), resolved through controllingPlayerGUID. A nil receiver or opponent
// is a no-op, so the offline-partner path stays safe.
func (s *session) clearDuelComboPointsAgainst(opponent *session) {
	if s == nil || s.player == nil || opponent == nil || opponent.player == nil || s.comboTargetGUID == 0 {
		return
	}
	if s.controllingPlayerGUID(s.comboTargetGUID) == opponent.playerGUID {
		s.clearSessionComboPoints()
	}
}

// endDuel cleans up duel flags, clears arbiter/team, and emits SMSG_DUEL_COMPLETE and SMSG_DUEL_WINNER.
// Reference: Player::DuelComplete (Player.cpp:7328-7442).
// The OnPlayerDuelEnd hook fires as Eluna event 11 below, and the
// CONFIG_HONOR_AFTER_DUEL and DK quest 12733 arms are ported in the won leg.
// The duel call sites run the full CombatStopWithPets(true) before
// DuelComplete, so no combat-stop leg lives here.
func (s *session) endDuel(won bool, winnerGUID uint64, fled bool) {
	partnerGUID := s.duelPartner
	var partner *session
	if partnerGUID != 0 && s.server != nil {
		partner = s.server.findSessionByGUID(partnerGUID)
	}

	duelEnded := won || fled
	completeResult := uint8(0)
	if duelEnded {
		completeResult = 1
	}

	buf := protocol.NewBuffer(1)
	buf.WriteU8(completeResult)
	_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_COMPLETE), buf.Bytes(), true)
	if partner != nil {
		_ = partner.write(uint16(protocol.OpcodeSMSG_DUEL_COMPLETE), buf.Bytes(), true)
	}

	// Player::DuelComplete (Player.cpp:7360): the interrupted arm fires
	// OnPlayerDuelEnd after SMSG_DUEL_COMPLETE, before any state cleanup.
	// C++ fires (opponent, this, type); the won/fled arm fires below after
	// the SMSG_DUEL_WINNER broadcast, matching the packet order there.
	if !duelEnded {
		s.triggerPlayerEvent(context.Background(), scripting.PlayerEventDuelEnd, luaPlayerOrNil(partner), s.luaPlayer(), uint8(DuelInterrupted))
	}

	// Player::DuelComplete (Player.cpp:7432-7435): each duelist loses
	// banked combo points when the combo target is controlled by the
	// opponent — the opponent themselves or their pet.
	s.clearDuelComboPointsAgainst(partner)
	partner.clearDuelComboPointsAgainst(s)

	if duelEnded && winnerGUID != 0 {
		var winnerSess, loserSess *session
		if s.playerGUID == winnerGUID {
			winnerSess = s
			loserSess = partner
		} else {
			winnerSess = partner
			loserSess = s
		}

		winnerName := ""
		loserName := ""
		if winnerSess != nil && winnerSess.player != nil {
			winnerName = winnerSess.player.Name
		}
		if loserSess != nil && loserSess.player != nil {
			loserName = loserSess.player.Name
		}

		winnerPkt := buildDuelWinner(fled, winnerName, loserName)
		_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_WINNER), winnerPkt, true)
		if partner != nil {
			_ = partner.write(uint16(protocol.OpcodeSMSG_DUEL_WINNER), winnerPkt, true)
		}
		if s.server != nil && s.player != nil {
			s.server.sessionsMu.RLock()
			for target := range s.server.sessions {
				if target == s || target == partner || !target.authed || !target.worldReady.Load() || target.player == nil {
					continue
				}
				if target.player.Map == s.player.Map && target.player.InstanceID == s.player.InstanceID &&
					distance3D(target.player.X, target.player.Y, target.player.Z, s.player.X, s.player.Y, s.player.Z) <= 100.0 {
					_ = target.write(uint16(protocol.OpcodeSMSG_DUEL_WINNER), winnerPkt, true)
				}
			}
			s.server.sessionsMu.RUnlock()
		}

		// Spells: Winner casts 52852 (Victory cheer)
		// Player::DuelComplete (Player.cpp:7360): OnPlayerDuelEnd fires after
		// the SMSG_DUEL_WINNER broadcast, before the victory spell and the
		// achievements/honor below. C++ fires (opponent, this, type) from the
		// loser's DuelComplete — (winner, loser, type) — matching the Hooks.h
		// (event, winner, loser, type) contract.
		duelEndType := DuelWon
		if fled {
			duelEndType = DuelFled
		}
		s.triggerPlayerEvent(context.Background(), scripting.PlayerEventDuelEnd, luaPlayerOrNil(winnerSess), luaPlayerOrNil(loserSess), uint8(duelEndType))
		if winnerSess != nil {
			winnerSess.castVisualSpell(52852)
			winnerSess.updateAchievementCriteria(criteriaTypeWinDuel, 0, 1)
			// Honor points after duel (Player.cpp:7388-7390): the DUEL_WON
			// arm (not DUEL_FLED) grants the winner HonorPointsAfterDuel
			// honor via RewardHonor(nullptr, 1, amount). The /forfeit path
			// above completes as DUEL_WON (DuelHandler.cpp:71), so the
			// winner takes the honor there too.
			if !fled && s.server != nil {
				if amount := s.server.Config.HonorPointsAfterDuel; amount > 0 {
					winnerSess.rewardHonorPoints(context.Background(), amount)
				}
			}
			// Player::DuelComplete DUEL_WON arm (Player.cpp:7385-7387):
			// credit for quest Death's Challenge (12733) — the loser is a
			// death knight and the winner has the quest incomplete, so the
			// winner casts 52994 on themselves.
			if !fled && loserSess != nil && loserSess.player != nil && loserSess.player.Class == classDeathKnight {
				if status, _ := winnerSess.characterQuestStatus(context.Background(), 12733); status == questStatusIncomplete {
					winnerSess.castSpellDirect(context.Background(), 52994, winnerSess.playerGUID)
				}
			}
		}
		// 7267 (beg) is NOT cast here: DuelHandler.cpp:68 casts it on the
		// surrendering player, and Unit.cpp:972 casts it on the damage-win
		// loser — both at their own call sites before DuelComplete(DUEL_WON).
		if loserSess != nil {
			loserSess.updateAchievementCriteria(criteriaTypeLoseDuel, 0, 1)
		}
	}

	// Player::DuelComplete DUEL_FLED arm (Player.cpp:7363-7379): same-team
	// duelists both stop attacking; across teams only the sides that are
	// not PvP-flagged stop — two PvP-flagged enemies keep fighting. The
	// won/interrupted legs stop both (their C++ call sites combat-stop
	// before DuelComplete).
	if fled && partner != nil && s.player != nil && partner.player != nil && effectiveTeamFor(s.player) != effectiveTeamFor(partner.player) {
		s.clearDuelStateWithStops(partner, s.player.PVPFlags&pvpFlagPvP == 0, partner.player.PVPFlags&pvpFlagPvP == 0)
	} else {
		s.clearDuelState(partner)
	}
}

// interruptDuel mirrors Player::DuelComplete(DUEL_INTERRUPTED)
// (Player.cpp:7328-7358): SMSG_DUEL_COMPLETE carries the not-completed flag
// and no SMSG_DUEL_WINNER / win-lose achievement legs run — only the state
// cleanup. Reached from Unit::Kill when a duelist dies to anyone other than
// the duel opponent (Unit.cpp:11359-11365).
func (s *session) interruptDuel() {
	partnerGUID := s.duelPartner
	var partner *session
	if partnerGUID != 0 && s.server != nil {
		partner = s.server.findSessionByGUID(partnerGUID)
	}
	// Unit::Kill (Unit.cpp:11359-11365): before the interrupt completes, both
	// duelists' combat stops WITH pets — CombatStopWithPets(true) interrupts
	// non-melee casts and drops pet attacks on both sides. This arm is not
	// gated by Spirit of Redemption in C++: it runs at the original death even
	// when the victim's cast interrupt above was deferred, so both calls stay
	// ungated here (the interrupt helpers are no-ops when nothing is active).
	if partner != nil {
		partner.combatStopWithPets(context.Background(), true)
	}
	s.combatStopWithPets(context.Background(), true)
	buf := protocol.NewBuffer(1)
	buf.WriteU8(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_DUEL_COMPLETE), buf.Bytes(), true)
	if partner != nil {
		_ = partner.write(uint16(protocol.OpcodeSMSG_DUEL_COMPLETE), buf.Bytes(), true)
	}
	// Unit::Kill (Unit.cpp:11363-11368): the duelist killed by anyone other
	// than the duel opponent completes as DUEL_INTERRUPTED — DuelComplete
	// fires the hook after SMSG_DUEL_COMPLETE, before state cleanup.
	s.triggerPlayerEvent(context.Background(), scripting.PlayerEventDuelEnd, luaPlayerOrNil(partner), s.luaPlayer(), uint8(DuelInterrupted))
	// Player::DuelComplete (Player.cpp:7421-7427): the combo-point cleanup
	// runs for every type, interrupted included.
	s.clearDuelComboPointsAgainst(partner)
	partner.clearDuelComboPointsAgainst(s)
	s.clearDuelState(partner)
}

// duelDefeatOnDamage mirrors the duel legs of Unit::DealDamage
// (Unit.cpp:825-853 + 957-973): any damage >= health-1 on a dueling player
// ends the duel. attackerPlayerGUID is the blow's GetControllingPlayer()
// (Unit.cpp:5996) — the attacker's own GUID for players, the owner's GUID for
// pets and charmed creatures, 0 for wild creatures. Environmental damage never
// reaches here: with no attacker C++ returns before the health legs
// (Unit.cpp:828-830).
// A blow from the duel opponent (or its controlled creature) is capped to
// health-1 and completes the duel as won; a lethal blow from anyone else is
// NOT consumed — the caller runs its normal kill path, which interrupts the
// duel (Unit::Kill, Unit.cpp:11363-11368). Exactly-health-1 damage from a
// non-opponent still completes the duel as won, since C++ sets duel_hasEnded
// regardless of the attacker. Damage of 0 never reaches the duel leg (the
// !damage early-return precedes it). Returns true when the duel leg consumed
// the hit and the caller must skip its normal health/kill legs.
func duelDefeatOnDamage(victim *session, attackerPlayerGUID uint64, damage, health uint32) bool {
	if victim == nil || victim.player == nil || victim.duelPartner == 0 || victim.player.DuelTeam == 0 {
		return false
	}
	if damage == 0 || health == 0 || damage+1 < health {
		return false
	}
	if attackerPlayerGUID != victim.duelPartner && damage >= health {
		return false
	}
	victim.player.Health = 1
	// Unit::DealDamage (Unit.cpp:918-923): the surviving-victim rage
	// leg pays on the clamped damage (health-1) before the duel
	// completes at :957-973. The absorbed addend is not carried into
	// this helper; attacker == victim (environmental self-damage)
	// pays nothing, matching the :919 gate.
	if attackerPlayerGUID != victim.playerGUID && health > 1 {
		victim.grantRageFromDamageTaken(context.Background(), health-1)
	}
	victim.sendPlayerUpdate()
	if victim.server != nil {
		opp := victim.server.findSessionByGUID(victim.duelPartner)
		if opp == nil {
			opp = victim
		}
		// Unit.cpp:969-970: the duel-win path combat-stops both duelists
		// (CombatStopWithPets(true) — non-melee interrupt, attack stop, pet
		// stop) before the beg cast and DuelComplete, exactly like the
		// /forfeit path in HandleDuelCancelledOpcode.
		opp.combatStopWithPets(context.Background(), true)
		victim.combatStopWithPets(context.Background(), true)
		// Unit.cpp:972: the damage-win path casts 7267 (beg) on the loser
		// before DuelComplete(DUEL_WON), same as the /forfeit arm
		// (DuelHandler.cpp:68); the cast lives at the call sites, never
		// inside DuelComplete.
		victim.castVisualSpell(7267)
		opp.endDuel(true, victim.duelPartner, false)
	}
	return true
}

// controllingPlayerGUID mirrors Unit::GetControllingPlayer (Unit.cpp:5996) for
// duel/ownership gates. The C++ walk recurses through
// GetCharmerOrOwnerGUID (Unit.h:1170: charmer while charmed, else owner)
// before the ToPlayer terminal, so an owned player resolves to its owner,
// not itself, and a creature with no charmer/owner resolves to 0, never
// itself. Each master resolves through ObjectAccessor::GetUnit from the
// current unit, so a master on another map/instance (or gone) ends the
// walk at 0; the visited set guards against a cyclic owner/charmer
// record. DELTA: Go stores no player charmer, so a charmed player's
// charmer leg cannot resolve; the owner leg (SummonedByGUID) does.
func (s *session) controllingPlayerGUID(guid uint64) uint64 {
	if s == nil || s.server == nil || guid == 0 {
		return 0
	}
	visited := map[uint64]bool{}
	var mapID, instanceID uint32
	located := false
	for guid != 0 && !visited[guid] {
		visited[guid] = true
		if ps := s.server.findSessionByGUID(guid); ps != nil && ps.player != nil {
			if located && (ps.player.Map != mapID || ps.player.InstanceID != instanceID) {
				return 0
			}
			mapID, instanceID, located = ps.player.Map, ps.player.InstanceID, true
			if ps.player.SummonedByGUID == 0 {
				return guid
			}
			guid = ps.player.SummonedByGUID
			continue
		}
		var m *creatureMotion
		if located {
			m = s.server.findCreatureMotion(mapID, instanceID, guid)
		} else {
			m = s.findCreatureMotion(guid)
		}
		if m == nil {
			return 0
		}
		mapID, instanceID, located = m.Map, m.InstanceID, true
		master := unitControllerGUID(m.Charmed, m.CharmerGUID, m.OwnerGUID)
		if master == 0 {
			return 0
		}
		guid = master
	}
	return 0
}

// checkVehicleDuelDefeat + completeVehicleDuelDefeat mirror the vehicle-mounted duel leg of
// Unit::DealDamage (Unit.cpp:837-853 + 957-973): a blow that would leave a
// ridden vehicle at health-1 ends the rider's mounted duel. victim->IsVehicle()
// is the vehicle kit on the victim motion; victim->GetCharmer() is the
// CAN_CONTROL seat's passenger (VehicleKit.CharmerGUID); the duel->IsMounted
// latch is session.duelMounted (SpellEffects.cpp:3866-3868, spell 62875).
// The opponent (or its controlled creature, via GetControllingPlayer) clamps
// the hit to health-1; a non-opponent's exactly-health-1 hit still completes
// the duel as won, while its lethal hit falls through to the kill path (which
// interrupts the duel via Unit::Kill, Unit.cpp:11359-11365). The vehicle is
// left at 1 HP, both duelists combat-stop, the rider casts the beg visual
// (7267), and DuelComplete(DUEL_WON) runs. The check's bool reports whether
// the leg consumed the hit. The check caller must hold motionMu and skip
// its normal health legs; the tail runs after the lock drops.
// Damage of 0 never reaches the leg (the !damage early-return precedes it).
// vehicleDuelDefeat captures a vehicle-mounted duel defeat decided under
// motionMu: the check mutates the ridden motion, the tail broadcasts, so
// the two halves must not share the lock.
type vehicleDuelDefeat struct {
	mapID, instanceID uint32
	guid              uint64
	x, y, z           float32
	phase             uint32
	riderGUID         uint64
	partnerGUID       uint64
}

func checkVehicleDuelDefeat(s *session, motion *creatureMotion, attackerPlayerGUID uint64, damage, health uint32) (vehicleDuelDefeat, bool) {
	if s == nil || s.server == nil || motion == nil {
		return vehicleDuelDefeat{}, false
	}
	kit := s.server.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID)
	if kit == nil {
		return vehicleDuelDefeat{}, false
	}
	rider := s.server.findSessionByGUID(kit.CharmerGUID())
	if rider == nil || rider.player == nil || rider.duelPartner == 0 || !rider.duelMounted {
		return vehicleDuelDefeat{}, false
	}
	if damage == 0 || health == 0 || damage+1 < health {
		return vehicleDuelDefeat{}, false
	}
	if attackerPlayerGUID != rider.duelPartner && damage >= health {
		return vehicleDuelDefeat{}, false
	}
	motion.Health = 1
	return vehicleDuelDefeat{
		mapID: motion.Map, instanceID: motion.InstanceID, guid: motion.GUID,
		x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask,
		riderGUID: kit.CharmerGUID(), partnerGUID: rider.duelPartner,
	}, true
}

func (s *Server) completeVehicleDuelDefeat(d vehicleDuelDefeat) {
	if s == nil {
		return
	}
	s.broadcastCreatureValuesUpdateAtInInstance(d.mapID, d.instanceID, d.guid, map[int]uint32{unitFieldHealth: 1}, d.x, d.y, d.z, d.phase)
	rider := s.findSessionByGUID(d.riderGUID)
	if rider == nil || rider.player == nil {
		return
	}
	opp := s.findSessionByGUID(d.partnerGUID)
	if opp == nil {
		opp = rider
	}
	// Unit.cpp:966-972: the duel-win path combat-stops both duelists
	// (CombatStopWithPets(true)) before the beg cast and DuelComplete,
	// exactly like the plain arm above.
	opp.combatStopWithPets(context.Background(), true)
	rider.combatStopWithPets(context.Background(), true)
	rider.castVisualSpell(7267)
	opp.endDuel(true, d.partnerGUID, false)
}

// removeDuelAuras strips the harmful auras the opponent applied since the duel began (Player.cpp:7406-7425).
func (s *session) removeDuelAuras(opponent *session) {
	if s == nil || s.player == nil || opponent == nil {
		return
	}
	for _, aura := range s.loadedAuras() {
		if aura != nil && !aura.Stopped && !aura.Positive && aura.CasterGUID == opponent.playerGUID && !aura.AppliedAt.Before(s.duelStartedAt) {
			s.removeAura(aura.SpellID)
		}
	}
}

// clearDuelState performs the shared end-of-duel cleanup: attack stops and
// field resets on both duelists.
func (s *session) clearDuelState(partner *session) {
	s.clearDuelStateWithStops(partner, true, true)
}

// clearDuelStateWithStops is the attack-stop half of clearDuelState with
// per-side stops: Unit::AttackStop (Unit.cpp:5763-5789) sends
// SMSG_ATTACK_STOP only when an attack is actually in progress, so a side
// with no target sends nothing instead of a victim-0 stop.
func (s *session) clearDuelStateWithStops(partner *session, stopSelf, stopPartner bool) {
	s.removeDuelAuras(partner)
	partner.removeDuelAuras(s)
	if stopSelf {
		if s.attackTarget != 0 {
			_ = s.sendAttackStop(s.attackTarget, false)
		}
		s.attackTarget = 0
	}
	if partner != nil && stopPartner {
		if partner.attackTarget != 0 {
			_ = partner.sendAttackStop(partner.attackTarget, false)
		}
		partner.attackTarget = 0
	}

	// Clean up fields on s
	if s.player != nil {
		s.server.despawnDynamicGameObjectInInstance(s.player.Map, s.player.InstanceID, s.player.DuelArbiter)
		s.player.DuelArbiter = 0
		s.player.DuelTeam = 0
		s.sendPlayerUpdate()
	}
	s.duelPartner = 0
	s.duelInitiator = false
	s.duelCountdown = false
	s.duelStartedAt = time.Time{}
	s.duelMounted = false
	s.duelOutOfBounds = time.Time{}

	// Clean up fields on partner
	if partner != nil {
		if partner.player != nil {
			partner.player.DuelArbiter = 0
			partner.player.DuelTeam = 0
			partner.sendPlayerUpdate()
		}
		partner.duelPartner = 0
		partner.duelInitiator = false
		partner.duelCountdown = false
		partner.duelStartedAt = time.Time{}
		partner.duelMounted = false
		partner.duelOutOfBounds = time.Time{}
	}
}

// resolveCombatOther resolves a combat counterpart GUID to the Lua object
// Eluna pushes as the enemy argument: an online player session first, then
// a live creature motion, else nil (the Push((Unit*)nullptr) twin) when
// the counterpart is offline, despawned, or a non-unit GUID.
func (s *Server) resolveCombatOther(mapID, instanceID uint32, guid uint64) any {
	if s == nil || guid == 0 {
		return nil
	}
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		return s.luaMotionCreature(motion)
	}
	if player := s.findPlayer(guid); player != nil {
		return player
	}
	return nil
}

// markPlayerInCombat sets the player's UNIT_FLAG_IN_COMBAT bit and fires
// Eluna PLAYER_EVENT_ON_ENTER_COMBAT (33), (event, player, enemy), on the
// false->true transition only: CombatManager::NotifyAICombat
// (CombatManager.cpp:363) fires when a combat reference is created, and
// Go has no ref model, so the flag transition is the first-ref twin.
// Callers keep their own update packet; the enemy resolves through the
// counterpart GUID and may be nil.
func markPlayerInCombat(ctx context.Context, sess *session, otherGUID uint64) {
	if sess == nil || sess.player == nil || sess.player.UnitFlags&unitFlagInCombat != 0 {
		return
	}
	sess.player.UnitFlags |= unitFlagInCombat
	var other any
	if sess.server != nil {
		other = sess.server.resolveCombatOther(sess.player.Map, sess.player.InstanceID, otherGUID)
	}
	sess.triggerPlayerEvent(ctx, scripting.PlayerEventEnterCombat, sess.luaPlayer(), other)
}

// markPlayerOutOfCombat clears the player's UNIT_FLAG_IN_COMBAT bit and
// fires Eluna PLAYER_EVENT_ON_LEAVE_COMBAT (34), (event, player), on the
// true->false transition only: CombatManager reference teardown
// (CombatManager.cpp:88-337) fires when the last reference ends, and Go
// has no ref model, so the flag transition is the last-ref twin.
// Callers keep their own update packet.
func markPlayerOutOfCombat(ctx context.Context, sess *session) {
	if sess == nil || sess.player == nil || sess.player.UnitFlags&unitFlagInCombat == 0 {
		return
	}
	sess.player.UnitFlags &^= unitFlagInCombat
	// Unit::AtExitCombat (Unit.cpp:8964-8968): the sole C++ caller is
	// CombatManager::UpdateOwnerCombatState, which runs it on every
	// true->false combat-state flip — so the LEAVE_COMBAT aura strip
	// lives here at the flip gate, not at individual exit sites
	// (sanctuary, combatStopWithPets, Lua ClearInCombat, GM stop,
	// idle-timeout sweep all flip through here).
	sess.removeAurasWithInterruptFlags(auraInterruptFlagLeaveCombat)
	sess.triggerPlayerEvent(ctx, scripting.PlayerEventLeaveCombat, sess.luaPlayer())
	// Player::AtExitCombat (Player.cpp:24567-24569) flushes the banked
	// potion cooldown with no spell in flight (UpdatePotionCooldown()).
	sess.updatePotionCooldownFromItem(ctx)
	// Player::AtExitCombat (Player.cpp:24573-24577): Death Knight rune
	// grace windows reset on leaving combat. This lives at the flip gate
	// (not in stopPlayerCombat) because CombatManager::UpdateOwnerCombatState
	// runs AtExitCombat on every true->false flip, and every exit path
	// (sanctuary, combatStopWithPets, Lua ClearInCombat, GM stop,
	// idle-timeout sweep) flips through here.
	if sess.player.Class == classDeathKnight && sess.runes != nil {
		for i := range sess.runes.graceStartMs {
			sess.runes.graceStartMs[i] = -1
			sess.runes.lastGraceMs[i] = 0
		}
	}
}

// isInCombat mirrors Unit::IsInCombat.
func (s *session) isInCombat() bool {
	if s == nil || s.player == nil {
		return false
	}
	return s.attackTarget != 0 || (s.player.UnitFlags&unitFlagInCombat != 0)
}
