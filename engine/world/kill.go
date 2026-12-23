package world

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	creatureTypeCritter         uint32 = 8
	creatureTypeTotem           uint32 = 11
	creatureFlagExtraNoXPAtKill uint32 = 0x00000040
)

// creatureFlagExtraGuard mirrors CREATURE_FLAG_EXTRA_GUARD
// (CreatureData.h:52). The GuardAI::Permissible gate (GuardAI.cpp:29-35).
const creatureFlagExtraGuard uint32 = 0x00008000

// creatureFlagExtraTrigger mirrors CREATURE_FLAG_EXTRA_TRIGGER
// (CreatureData.h:44): trigger creatures never fight (ThreatReference::
// FlagsAllowFighting, ThreatManager.cpp:84-86).
const creatureFlagExtraTrigger uint32 = 0x00000080

// creatureFlagExtraTauntDiminish mirrors CREATURE_FLAG_EXTRA_TAUNT_DIMINISH
// (CreatureData.h:56): only creatures carrying this flag take the
// 0.65/0.4225/0.274625 taunt duration ladder
// (Unit::ApplyDiminishingToDuration, Unit.cpp:9064-9082), consumed by
// diminishingTargetForMotion (diminishing.go).
const creatureFlagExtraTauntDiminish uint32 = 0x00080000

// spellAttr0CastableWhileDead mirrors SPELL_ATTR0_CASTABLE_WHILE_DEAD
// (SharedDefines.h:435): the UnitAI::FillAISpellInfo AICOND_DIE gate
// (UnitAI.cpp:196) bridged in onCreatureKilled.
const spellAttr0CastableWhileDead uint32 = 0x00800000

// unitDynFlagLootable marks a corpse lootable in UNIT_FIELD_DYNAMIC_FLAGS.
const unitDynFlagLootable uint32 = 0x00000001

// unitDynFlagTapped mirrors UNIT_DYNFLAG_TAPPED (SharedDefines.h:3130):
// set by Creature::SetLootRecipient on the first player-attributed hit.
const unitDynFlagTapped uint32 = 0x00000004

// unitDynFlagTappedByPlayer mirrors UNIT_DYNFLAG_TAPPED_BY_PLAYER
// (SharedDefines.h): the client reads TAPPED without this bit as "tapped by
// someone else" and grays the target frame, so the tap owner and its group
// must receive both bits (Unit::BuildValuesUpdate, Unit.cpp:13653-13670).
const unitDynFlagTappedByPlayer uint32 = 0x00000008

// unitDynFlagSpecialInfo mirrors UNIT_DYNFLAG_SPECIALINFO
// (SharedDefines.h:3132): set by AuraEffect::HandleAuraEmpathy
// (SpellAuraEffects.cpp:4792-4806) on a beast carrying an empathy
// aura; the UF_FLAG_SPECIAL_INFO rows then reach the aura's caster
// (Unit.cpp:13827-13840). Derived from the live aura set, like
// unitDynFlagTrackUnit, never stored.
const unitDynFlagSpecialInfo uint32 = 0x00000010

// unitDynFlagDead mirrors UNIT_DYNFLAG_DEAD (SharedDefines.h:3133):
// the feign-death corpse flag (AuraEffect::HandleFeignDeath).
const unitDynFlagDead uint32 = 0x00000020

// unitDynFlagReferAFriend mirrors UNIT_DYNFLAG_REFER_A_FRIEND
// (SharedDefines.h:3134): set on resurrect (Player.cpp:4694-4697) and at
// login (Player.cpp:18090) when the session is a recruiter or has a
// recruiter id.
const unitDynFlagReferAFriend uint32 = 0x00000040

// unitDynFlagTrackUnit mirrors UNIT_DYNFLAG_TRACK_UNIT (SharedDefines.h:3129):
// set by AuraEffect::HandleAuraModStalked (SpellAuraEffects.cpp) on a unit
// carrying a live 68-effect aura (Hunter's Mark etc.).
const unitDynFlagTrackUnit uint32 = 0x00000002

// creatureFlagExtraNoPlayerDamageReq mirrors
// CREATURE_FLAG_EXTRA_NO_PLAYER_DAMAGE_REQ (CreatureData.h:58): the
// creature needs no player damage for kill credit.
const creatureFlagExtraNoPlayerDamageReq uint32 = 0x00200000

// recordCreatureTap mirrors the tap block of Unit::DealDamage
// (Unit.cpp:872-876): the first player-attributed damage sets the loot
// recipient (Creature::SetLootRecipient, Creature.cpp:1328-1355 — the
// charmer/owner-resolved player GUID plus group, UNIT_DYNFLAG_TAPPED;
// a non-player, non-vehicle attacker taps nothing, Creature.cpp:1342-1347)
// and lowers m_PlayerDamageReq (Creature::LowerPlayerDamageReq,
// Creature.cpp:1577-1582, capped at the pre-hit health) — but only when the
// attacker counts: the !attacker / IsControlledByPlayer / player-temp-summon
// gate (Unit.cpp:873-876). countsForDamageReq carries that gate: true for
// player, pet, and player-controlled/charm attackers; false for
// wild-creature damage (shield retaliation, shared damage), which in C++
// leaves the requirement standing. Call with motionMu held. Returns true
// when the tap is newly set — the caller broadcasts the dynamic-flags
// update after unlocking. A zero tap playerGUID (the C++ !attacker leg)
// lowers the requirement but sets no recipient.
func (s *Server) recordCreatureTap(motion *creatureMotion, playerGUID, groupID uint64, damage, healthBefore uint32, countsForDamageReq bool) bool {
	if motion == nil {
		return false
	}
	newlyTapped := false
	if playerGUID != 0 && motion.TapPlayerGUID == 0 {
		motion.TapPlayerGUID = playerGUID
		motion.TapGroupID = groupID
		motion.DynamicFlags |= unitDynFlagTapped
		newlyTapped = true
	}
	if countsForDamageReq {
		dealt := damage
		if healthBefore < damage {
			dealt = healthBefore
		}
		if motion.PlayerDamageReq > dealt {
			motion.PlayerDamageReq -= dealt
		} else {
			motion.PlayerDamageReq = 0
		}
	}
	return newlyTapped
}

// tapAttackerAttribution resolves the C++ tap attribution for recursive
// damage paths (damage-shield retaliation, shared damage) whose attacker is
// not the direct session: Creature::SetLootRecipient (Creature.cpp:1342-1347)
// taps nothing for a non-player, non-vehicle attacker — the recipient is the
// attacker's charmer/owner player or the player itself — and the
// LowerPlayerDamageReq arm (Unit.cpp:872-876) counts only a null attacker,
// a player-controlled attacker (Unit.cpp:6056 minions; 6219/6259/6265 player
// charms — Player.cpp:389 sets m_ControlledByPlayer for players), or a temp
// summon with a player summoner. A creature-charmed attacker
// (Unit.cpp:6224/6271) is not player-controlled: the owner lookup below
// yields nothing and the hit neither taps nor lowers the requirement.
// Returns the tap player (0 = no tap), its group, and whether the hit
// lowers the damage requirement. Callers hold motionMu; the owner session
// lookup follows the in-tree findSessionByGUID-under-motionMu precedent
// (rage.go).
func (s *Server) tapAttackerAttribution(attackerGUID uint64, attackerSess *session, attackerMotion *creatureMotion) (tapPlayer, tapGroup uint64, counts bool) {
	if attackerGUID == 0 {
		// Unit.cpp:874 !attacker leg: no recipient, but the requirement lowers.
		return 0, 0, true
	}
	if attackerSess != nil && attackerSess.player != nil {
		return attackerSess.playerGUID, attackerSess.groupID, true
	}
	if attackerMotion == nil {
		return 0, 0, false
	}
	// Player-controlled attacker (pet, player charm) or temp summon: the tap
	// player is the controlling/summoning player via the motion's OwnerGUID.
	if attackerMotion.UnitFlags&unitFlagPlayerControlled != 0 || attackerMotion.TempSummonLifetime > 0 {
		if owner := s.findSessionByGUID(attackerMotion.OwnerGUID); owner != nil && owner.player != nil {
			return owner.playerGUID, owner.groupID, true
		}
	}
	return 0, 0, false
}

// creatureRespawn records when a killed spawn restores its health.
type creatureRespawn struct {
	GUID       uint32
	At         time.Time
	Health     uint32
	Entry      uint32
	Map        uint32
	InstanceID uint32
	X, Y, Z    float32
	// CorpseRemoveAt is the Creature::Update CORPSE-branch removal time
	// (Creature.cpp:799: m_corpseRemoveTime reached -> RemoveCorpse(false)):
	// death + m_corpseDelay, rank-configured (Creature.cpp:1153-1165).
	// CorpseRemoved marks the removal as applied; the record itself must
	// survive until At, because respawn still revives from it.
	CorpseRemoveAt time.Time
	CorpseRemoved  bool
	// CorpseDelay is the rank-mapped corpse-decay delay in seconds and
	// RespawnDelay the spawntimesecs value the record was scheduled
	// with; both feed applyAllLootRemovedFromCorpse's shortening/push
	// math without a DB read at release time.
	CorpseDelay  uint32
	RespawnDelay uint32
}

// creatureCorpseDelaySeconds maps a template rank to its corpse-decay
// delay (Creature::LoadCreatureFromDB rank switch, Creature.cpp:1152-1165,
// CONFIG_CORPSE_DECAY_* defaults in World.cpp:1165-1169; rank enum in
// SharedDefines.h:2764-2769). Unknown ranks fall back to NORMAL.
func (s *Server) creatureCorpseDelaySeconds(ctx context.Context, entry uint32) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 {
		return 60
	}
	var rank int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(rank, 0) FROM creature_template WHERE entry = ?", entry).Scan(&rank); err != nil {
		return 60
	}
	switch rank {
	case 1, 2, 4:
		return 300
	case 3:
		return 3600
	default:
		return 60
	}
}

// creatureCorpseRemoved reports whether a spawn's corpse-removal phase has
// been applied: its respawn record exists and is flagged removed. A spawn
// with no record (never killed, or already respawned) is not removed.
func (s *Server) creatureCorpseRemoved(dbGUID, mapID, instanceID uint32) bool {
	if s == nil {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if respawn, ok := s.creatureRespawns[dbGUID]; ok && respawn.CorpseRemoved {
		return true
	}
	for key, respawns := range s.instanceCreatureRespawns {
		if key.MapID != mapID || key.InstanceID != instanceID {
			continue
		}
		if respawn, ok := respawns[dbGUID]; ok && respawn.CorpseRemoved {
			return true
		}
	}
	return false
}

// creatureInvisibleDueToDespawn runs Creature::IsInvisibleDueToDespawn
// (Creature.cpp:1936-1948) for a spell-gate creature target: not alive,
// not dying, and the corpse-remove time reached. Go has no isDying
// window (death sets Health 0 at once), and the corpse-remove time is
// the respawn record's applied removal phase (processCreatureCorpseRemovals
// flags it at CorpseRemoveAt; persisted rows load already removed).
// Corpse-present dead targets stay visible, as in C++. Temp summons
// never carry a respawn record (their corpses ride expiry/unsummon),
// and pets/vehicles never carry the 0xF130 creature high bits, so both
// stay out. The low-24 decode is the in-tree world-GUID twin
// (chain_targets.go, combat.go). Callers must not hold motionMu:
// creatureCorpseRemoved takes it.
func (s *Server) creatureInvisibleDueToDespawn(tm *creatureMotion) bool {
	if s == nil || tm == nil || tm.Health != 0 || tm.IsTempSummon || uint16(tm.GUID>>48) != 0xF130 {
		return false
	}
	return s.creatureCorpseRemoved(uint32(tm.GUID&0xFFFFFF), tm.Map, tm.InstanceID)
}

// corpseRemovalBroadcastMap resolves the map clients actually see a corpse
// on. A transport passenger's respawn record stores the DB map (the
// template transport-map id), but the motion lives on the transport's
// current continent map (reviveTransportPassengerRespawn precedent), so
// the destroy broadcast must go there, not to the transport-map id.
func (s *Server) corpseRemovalBroadcastMap(respawn creatureRespawn) (uint32, uint32) {
	if s == nil || respawn.InstanceID != 0 {
		return respawn.Map, respawn.InstanceID
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport != nil && transport.TransportMapID == respawn.Map {
			return transport.Spawn.Map, 0
		}
	}
	return respawn.Map, 0
}

// removeCreatureCorpseNow ports the direct Creature::RemoveCorpse(true,
// true) call (Creature.cpp:380-440, defaults at Creature.h:252) for a Lua
// creature object. The gate is a pending, not-yet-removed respawn record
// for the motion's DB guid (low 24 bits of the world GUID) with the motion
// still dead — the getDeathState() != CORPSE early return; live,
// already-removed, and respawned motions are no-ops. A dead temp summon
// carries no record and takes the UnSummon leg below instead (Creature.cpp:
// 435-438). The record is marked removed BEFORE firing ev26, so a
// re-entrant RemoveCorpse from a handler is a no-op, and the setSpawnTime
// respawn push max(now + finalDelay, At) is applied — unlike the sweep
// below, which is the Update-driven setSpawnTime=false path and
// deliberately discards delay rewrites. The destroy broadcast and loot
// clear mirror the sweep's post-fire steps.
func (s *Server) removeCreatureCorpseNow(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	dbGUID := uint32(motion.GUID & 0x00FFFFFF)
	now := time.Now()
	s.motionMu.Lock()
	var record creatureRespawn
	var instanceKey instanceAdmissionKey
	var inInstance bool
	found := false
	if respawn, ok := s.creatureRespawns[dbGUID]; ok && !respawn.CorpseRemoved {
		record, found = respawn, true
	}
	if !found {
		for key, respawns := range s.instanceCreatureRespawns {
			if respawn, ok := respawns[dbGUID]; ok && !respawn.CorpseRemoved && respawn.Map == motion.Map && respawn.InstanceID == motion.InstanceID {
				record, instanceKey, inInstance, found = respawn, key, true, true
				break
			}
		}
	}
	if motion.Health != 0 {
		s.motionMu.Unlock()
		return
	}
	if !found {
		s.motionMu.Unlock()
		if motion.IsTempSummon {
			// Creature::RemoveCorpse (Creature.cpp:431-438, non-compat
			// leg): ai->CorpseRemoved runs first, then a TempSummon
			// unsummons instead of AddObjectToRemoveList — a direct Lua
			// RemoveCorpse on a dead temp summon (no respawn record)
			// otherwise no-ops here while C++ removes it at once.
			// CorpseRemoved receives m_respawnDelay even for temp
			// summons (Creature.cpp:429); the rewrite is discarded.
			delay := uint32(300)
			if motion.RespawnDelayKnown {
				delay = motion.RespawnDelaySec
			}
			_ = s.fireCreatureCorpseRemoved(ctx, motion, delay)
			s.smartCorpseRemoved(ctx, motion, delay)
			s.despawnCreatureMotion(ctx, motion.Map, motion.InstanceID, motion.GUID)
		}
		return
	}
	record.CorpseRemoved = true
	if inInstance {
		s.instanceCreatureRespawns[instanceKey][dbGUID] = record
	} else {
		s.creatureRespawns[dbGUID] = record
	}
	s.motionMu.Unlock()
	finalDelay := s.fireCreatureCorpseRemoved(ctx, motion, record.RespawnDelay)
	s.smartCorpseRemoved(ctx, motion, record.RespawnDelay)
	pushed := now.Add(time.Duration(finalDelay) * time.Second)
	if !pushed.After(record.At) {
		// SaveRespawnTime runs unconditionally in the setSpawnTime arm
		// (Creature.cpp:433-439), even when max() keeps the old time.
		s.saveCreatureRespawnRow(ctx, dbGUID, record.At, record.Map, record.InstanceID)
	}
	if pushed.After(record.At) {
		s.motionMu.Lock()
		if inInstance {
			if respawn, ok := s.instanceCreatureRespawns[instanceKey][dbGUID]; ok {
				respawn.At = pushed
				s.instanceCreatureRespawns[instanceKey][dbGUID] = respawn
			}
		} else if respawn, ok := s.creatureRespawns[dbGUID]; ok {
			respawn.At = pushed
			s.creatureRespawns[dbGUID] = respawn
		}
		s.motionMu.Unlock()
		s.saveCreatureRespawnRow(ctx, dbGUID, pushed, record.Map, record.InstanceID)
	}
	broadcastMap, instanceID := s.corpseRemovalBroadcastMap(record)
	rawGUID := creatureWorldGUID(record.GUID, record.Entry)
	// RemoveCorpse calls DestroyForNearbyPlayers directly
	// (Creature.cpp:396, not via RemoveFromWorld), so
	// IsDuringRemoveFromWorld is false and onDeath=0; the fan-out
	// runs at the creature's visibility range and effective phase,
	// charmer skipped.
	s.motionMu.Lock()
	farVisible, distType, charmerGUID, ownReach := motion.FarVisible, motion.VisibilityDistType, motion.CharmerGUID, motion.combatReachOrDefault()
	s.motionMu.Unlock()
	s.destroyForNearbyPlayers(broadcastMap, instanceID, rawGUID, record.X, record.Y, record.Z, s.creatureEffectivePhaseMask(motion), s.creatureVisibilityRange(broadcastMap, farVisible, distType), ownReach, false, charmerGUID)
	s.clearLootState(broadcastMap, instanceID, rawGUID)
	if broadcastMap != record.Map {
		s.clearLootState(record.Map, instanceID, rawGUID)
	}
	s.finishCreatureCorpseRemoval(ctx, motion, dbGUID)
}

// finishCreatureCorpseRemoval is the Creature::RemoveCorpse tail the
// kept-motion model still owes: the DEAD death-state transition
// (Creature.cpp:388 compat arm; the non-compat object is deleted, so
// DEAD is the closest kept-motion state) and, in respawn-compatibility
// mode, RemoveAllAuras, the falling stop, and the relocation to the
// respawn position with home re-seated (Creature.cpp:390-424;
// transport-passenger coordinate rewrite stays with the revive path).
func (s *Server) finishCreatureCorpseRemoval(ctx context.Context, motion *creatureMotion, dbGUID uint32) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID := motion.Map, motion.InstanceID
	spawnX, spawnY, spawnZ, spawnO := motion.SpawnX, motion.SpawnY, motion.SpawnZ, motion.SpawnO
	s.motionMu.Unlock()
	compat := s.spawnGroupCompatModeFor(ctx, spawnTypeCreature, dbGUID, mapID, instanceID)
	if compat {
		spawnZ, _ = s.updateAllowedPositionZForMotion(motion, spawnX, spawnY, spawnZ)
	}
	s.motionMu.Lock()
	motion.DeathState = creatureDeathDead
	if compat {
		motion.Falling = false
		motion.FallingFar = false
		motion.ScriptMoveFalling = false
		motion.HomeX, motion.HomeY, motion.HomeZ, motion.HomeO = spawnX, spawnY, spawnZ, spawnO
		motion.X, motion.Y, motion.Z, motion.Orientation = spawnX, spawnY, spawnZ, spawnO
	}
	s.motionMu.Unlock()
	if compat {
		s.clearCreatureAuras(creatureAuraKeyForMotion(motion))
	}
}

// activeGroupRollGUIDs reports a live group-loot roll on the corpse:
// Creature::Update's CORPSE arm runs the group-loot timer in an
// else-if ahead of corpse removal (Creature.cpp:787-806), so removal
// waits until the roll resolves.
func (s *Server) activeGroupRollGUIDs() map[uint64]struct{} {
	if s == nil {
		return nil
	}
	s.lootMu.Lock()
	defer s.lootMu.Unlock()
	guids := make(map[uint64]struct{}, len(s.groupRolls))
	for key := range s.groupRolls {
		guids[key.Object.GUID] = struct{}{}
	}
	return guids
}

// processCreatureCorpseRemovals applies the Creature::Update CORPSE branch
// (Creature.cpp:799) to due corpses: at death + corpseDelay the corpse
// object leaves the world (non-compat mode: AddObjectToRemoveList after
// ai->CorpseRemoved; compat mode: DEAD + loot.clear + relocation). Go has
// no object removal, so the sweep broadcasts SMSG_DESTROY_OBJECT (the
// Despawn precedent), clears the loot window (the loot.clear leg), and
// flags the record so nearby-create paths stop re-creating the corpse.
// The motion and the respawn record are deliberately kept: respawn timing
// is untouched (records at/past At are skipped — respawn wins when both
// come due on the same tick) and the transport revive path still revives
// the live motion in place at At.
func (s *Server) processCreatureCorpseRemovals(ctx context.Context, now time.Time) {
	if s == nil {
		return
	}
	type removal struct {
		respawn creatureRespawn
	}
	due := make([]removal, 0, 8)
	rollGUIDs := s.activeGroupRollGUIDs()
	s.motionMu.Lock()
	for guid, respawn := range s.creatureRespawns {
		if respawn.CorpseRemoved || respawn.CorpseRemoveAt.IsZero() || !now.After(respawn.CorpseRemoveAt) || !now.Before(respawn.At) {
			continue
		}
		if _, rolling := rollGUIDs[creatureWorldGUID(respawn.GUID, respawn.Entry)]; rolling {
			continue
		}
		respawn.CorpseRemoved = true
		s.creatureRespawns[guid] = respawn
		due = append(due, removal{respawn: respawn})
	}
	for _, respawns := range s.instanceCreatureRespawns {
		for guid, respawn := range respawns {
			if respawn.CorpseRemoved || respawn.CorpseRemoveAt.IsZero() || !now.After(respawn.CorpseRemoveAt) || !now.Before(respawn.At) {
				continue
			}
			if _, rolling := rollGUIDs[creatureWorldGUID(respawn.GUID, respawn.Entry)]; rolling {
				continue
			}
			respawn.CorpseRemoved = true
			respawns[guid] = respawn
			due = append(due, removal{respawn: respawn})
		}
	}
	s.motionMu.Unlock()
	for _, item := range due {
		broadcastMap, instanceID := s.corpseRemovalBroadcastMap(item.respawn)
		rawGUID := creatureWorldGUID(item.respawn.GUID, item.respawn.Entry)
		// Creature::RemoveCorpse (Creature.cpp:393/429) fires
		// ai->CorpseRemoved here, after the Update CORPSE branch
		// reaches the removal time — not at death, where Go used to
		// fire it. The Update-driven call passes setSpawnTime=false
		// (Creature.cpp:433-439), so a script's delay rewrite has no
		// respawn effect in the normal flow and is discarded; the
		// direct RemoveCorpse(true) callers have no Go analog.
		// Records whose respawn already won (At reached first) never
		// reach this sweep, matching the single-motion model: once
		// revived there is no corpse left to remove.
		corpseMotion := s.findCreatureMotion(broadcastMap, instanceID, rawGUID)
		if corpseMotion != nil {
			_ = s.fireCreatureCorpseRemoved(ctx, corpseMotion, item.respawn.RespawnDelay)
			s.smartCorpseRemoved(ctx, corpseMotion, item.respawn.RespawnDelay)
		}
		// Creature::RemoveCorpse (Creature.cpp:393) calls
		// DestroyForNearbyPlayers directly (onDeath=0, not via
		// RemoveFromWorld); without a motion the phase/range fall back to
		// PHASEMASK_NORMAL / map range inside the helper.
		var corpsePhase uint32
		var corpseRadius float64
		var charmerGUID uint64
		var ownReach float32
		if corpseMotion != nil {
			corpsePhase = s.creatureEffectivePhaseMask(corpseMotion)
			s.motionMu.Lock()
			corpseRadius = s.creatureVisibilityRange(broadcastMap, corpseMotion.FarVisible, corpseMotion.VisibilityDistType)
			charmerGUID = corpseMotion.CharmerGUID
			ownReach = corpseMotion.combatReachOrDefault()
			s.motionMu.Unlock()
		}
		s.destroyForNearbyPlayers(broadcastMap, instanceID, rawGUID, item.respawn.X, item.respawn.Y, item.respawn.Z, corpsePhase, corpseRadius, ownReach, false, charmerGUID)
		s.clearLootState(broadcastMap, instanceID, rawGUID)
		if broadcastMap != item.respawn.Map {
			s.clearLootState(item.respawn.Map, instanceID, rawGUID)
		}
		if corpseMotion != nil {
			s.finishCreatureCorpseRemoval(ctx, corpseMotion, item.respawn.GUID)
		}
	}
}

// lootedCorpseDecaySeconds is the AllLootRemovedFromCorpse removal
// offset (Creature.cpp:2844): uint32(m_corpseDelay *
// RATE_CORPSE_DECAY_LOOTED), float32 arithmetic truncated toward zero.
// A non-positive rate reads 0 (the C++ conversion of a negative product
// is undefined; no shipped config sets one).
func lootedCorpseDecaySeconds(corpseDelay uint32, rate float64) uint32 {
	if rate <= 0 {
		return 0
	}
	return uint32(float32(corpseDelay) * float32(rate))
}

// applyCorpseDecay applies one AllLootRemovedFromCorpse shortening to a
// respawn record (Creature.cpp:2835-2847): removal moves to now +
// corpseDelay * RATE_CORPSE_DECAY_LOOTED (now itself for skinning loot,
// which despawns on the next update) and respawn pushes to max(new
// removal + respawnDelay, old respawn). The assignment is unconditional
// once the corpse-remove time is still ahead — looting late in the decay
// window extends the removal past the original time, exactly as C++
// writes m_corpseRemoveTime without a shortening check, and a zero
// corpse delay removes at once.
func applyCorpseDecay(respawn *creatureRespawn, now time.Time, skinning bool, decayRate float64) {
	if respawn == nil || respawn.CorpseRemoved || respawn.CorpseRemoveAt.IsZero() || !respawn.CorpseRemoveAt.After(now) {
		return
	}
	var newRemove time.Time
	if skinning {
		newRemove = now
	} else {
		newRemove = now.Add(time.Duration(lootedCorpseDecaySeconds(respawn.CorpseDelay, decayRate)) * time.Second)
	}
	respawn.CorpseRemoveAt = newRemove
	if pushed := newRemove.Add(time.Duration(respawn.RespawnDelay) * time.Second); pushed.After(respawn.At) {
		respawn.At = pushed
	}
}

// applyAllLootRemovedFromCorpse ports Creature::AllLootRemovedFromCorpse
// (Creature.cpp:2827-2847) for a fully-looted corpse release: the corpse
// removal shortens to now + corpseDelay * RATE_CORPSE_DECAY_LOOTED
// (Rate.Corpse.Decay.Looted, default 0.5, World.cpp:604) and respawn
// pushes to max(new removal +
// respawnDelay, old respawn). The record lookup is itself the dead
// gate: only deaths create a record, so a live pickpocketed creature's
// release is a no-op here. Called from the DoLootRelease fully-looted
// leg via clearCreatureLoot.
func (s *Server) applyAllLootRemovedFromCorpse(now time.Time, dbGUID, mapID, instanceID uint32, skinning bool) {
	if s == nil || dbGUID == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if instanceID != 0 {
		for key, respawns := range s.instanceCreatureRespawns {
			if key.MapID != mapID || key.InstanceID != instanceID {
				continue
			}
			if r, ok := respawns[dbGUID]; ok {
				applyCorpseDecay(&r, now, skinning, s.Config.RateCorpseDecayLooted)
				respawns[dbGUID] = r
			}
		}
		return
	}
	if r, ok := s.creatureRespawns[dbGUID]; ok {
		applyCorpseDecay(&r, now, skinning, s.Config.RateCorpseDecayLooted)
		s.creatureRespawns[dbGUID] = r
	}
}

// xpTable mirrors TDB 3.3.5a `player_xp_for_level`; preferred from the world
// DB when populated (per-dialect SQL), otherwise this reference curve.
var xpCurve = [81]uint32{
	0, 400, 900, 1400, 2000, 2700, 3400, 4200, 5100, 6100, 7200,
	8400, 9700, 11100, 12600, 14200, 15900, 17700, 19600, 21600, 23800,
	26100, 28500, 31000, 33600, 36300, 39100, 42000, 45000, 48100, 51300,
	54700, 58200, 61800, 65600, 69500, 73600, 77800, 82200, 86800, 91600,
	96600, 101800, 107200, 112800, 118600, 124500, 130600, 136900, 143400, 150100,
	157000, 164100, 171400, 178900, 186600, 194500, 202700, 211000, 219600, 228400,
	237400, 246700, 256200, 266000, 276100, 286400, 297000, 307900, 319000, 330400,
	342100, 354000, 366200, 378700, 391500, 404700, 418200, 432000, 446200, 0,
}

var (
	xpTableMu   sync.RWMutex
	xpTableRows []uint32
	xpTableInit bool
)

func (s *Server) xpForLevel(ctx context.Context, level uint32) uint32 {
	if level == 0 || level >= uint32(len(xpCurve)) {
		return 0
	}
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		xpTableMu.RLock()
		ready := xpTableInit && xpTableRows != nil
		rows := xpTableRows
		xpTableMu.RUnlock()
		if !ready {
			loaded := make([]uint32, len(xpCurve))
			copy(loaded, xpCurve[:])
			query := "SELECT Level, Experience FROM player_xp_for_level"
			if result, err := s.WorldStore.DB.QueryContext(ctx, query); err == nil {
				for result.Next() {
					var level, experience int64
					if result.Scan(&level, &experience) == nil && level > 0 && level < int64(len(loaded)) {
						loaded[level] = uint32(experience)
					}
				}
				result.Close()
				any := false
				for _, v := range loaded {
					if v != 0 {
						any = true
						break
					}
				}
				if !any {
					copy(loaded, xpCurve[:])
				}
			}
			xpTableMu.Lock()
			xpTableRows = loaded
			xpTableInit = true
			xpTableMu.Unlock()
			rows = loaded
		}
		if rows != nil {
			return rows[level]
		}
	}
	return xpCurve[level]
}

// baseXPForLevel loads exploration_basexp (TC's _baseXPTable) for the kill
// XP formula; falls back to the curve above when the table has no row.
func (s *Server) baseXPForLevel(ctx context.Context, level uint32) uint32 {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return xpCurve[level]
	}
	var base int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT basexp FROM exploration_basexp WHERE level = ?", level).Scan(&base); err != nil || base <= 0 {
		fallback := xpCurve[level]
		if fallback == 0 {
			return 0
		}
		return fallback / 100
	}
	return uint32(base)
}

// creatureScaledXPRatio reads MinCreatureScaledXPRatio (World.cpp:757)
// with a nil-server default of 0, the C++ code default.
func creatureScaledXPRatio(s *Server) int {
	if s == nil {
		return 0
	}
	return s.Config.MinCreatureScaledXpRatio
}

// grayLevel ports Formulas::XP::GetGrayLevel.
func grayLevel(playerLevel uint32) uint32 {
	switch {
	case playerLevel <= 5:
		return 0
	case playerLevel <= 39:
		return playerLevel - 5 - playerLevel/10
	case playerLevel <= 59:
		return playerLevel - 1 - playerLevel/5
	default:
		return playerLevel - 9
	}
}

// xpBoostActiveToday ports the IsXPBoostActive gate of boosted_xp.cpp: the
// XP.Boost.Daymask bit for today's weekday must be set (1 = Sunday, matching
// tm_wday from TimeBreakdown, i.e. Go's time.Weekday numbering).
func xpBoostActiveToday(daymask uint32) bool {
	return daymask&(1<<uint(time.Now().Weekday())) != 0
}

// zeroDifference ports Formulas::XP::GetZeroDifference.
func zeroDifference(playerLevel uint32) uint32 {
	switch {
	case playerLevel < 8:
		return 5
	case playerLevel < 10:
		return 6
	case playerLevel < 12:
		return 7
	case playerLevel < 16:
		return 8
	case playerLevel < 20:
		return 9
	case playerLevel < 30:
		return 11
	case playerLevel < 40:
		return 12
	case playerLevel < 45:
		return 13
	case playerLevel < 50:
		return 14
	case playerLevel < 55:
		return 15
	case playerLevel < 60:
		return 16
	default:
		return 17
	}
}

// killXPGain ports Formulas::XP::BaseGain for solo kills.
func (s *Server) killXPGain(ctx context.Context, playerLevel, mobLevel uint32) uint32 {
	baseExp := s.baseXPForLevel(ctx, mobLevel)
	if baseExp == 0 {
		return 0
	}
	var gain uint32
	if mobLevel >= playerLevel {
		levelDiff := mobLevel - playerLevel
		if levelDiff > 4 {
			levelDiff = 4
		}
		gain = ((playerLevel*5+baseExp)*(20+levelDiff)/10 + 1) / 2
	} else if mobLevel > grayLevel(playerLevel) {
		zd := zeroDifference(playerLevel)
		gain = (playerLevel*5 + baseExp) * (zd + mobLevel - playerLevel) / zd
	}
	// Formulas::XP::BaseGain (Formulas.h:160-164): a nonzero
	// MinCreatureScaledXPRatio floors the gain at the mob-level scaled
	// minimum, so gray mobs still grant XP.
	if ratio := creatureScaledXPRatio(s); ratio > 0 {
		if minGain := (mobLevel*5 + baseExp) * uint32(ratio) / 100; minGain > gain {
			gain = minGain
		}
	}
	return gain
}

func ResolveGroupXPRate(count uint32, raid bool) float32 {
	if raid || count <= 2 {
		return 1
	}
	switch count {
	case 3:
		return 1.166
	case 4:
		return 1.3
	default:
		return 1.4
	}
}

func ResolveGroupXPShare(baseXP, playerLevel, sumLevel, maxLevel, maxNonGrayLevel uint32, groupRate float32) uint32 {
	if baseXP == 0 || playerLevel == 0 || sumLevel == 0 || maxNonGrayLevel == 0 || playerLevel > maxNonGrayLevel {
		return 0
	}
	rate := groupRate * float32(playerLevel) / float32(sumLevel)
	share := float32(baseXP) * rate
	if maxLevel != maxNonGrayLevel {
		return uint32(share/2) + 1
	}
	return uint32(share)
}

// creatureIsRacialLeader mirrors Creature::IsRacialLeader (Creature.h:95):
// the creature_template.RacialLeader flag drives the "HK: Leader" honor arm
// of Player::RewardHonor on creature kills.
func (sv *Server) creatureIsRacialLeader(ctx context.Context, entry uint32) bool {
	if sv == nil || sv.WorldStore == nil || sv.WorldStore.DB == nil || entry == 0 {
		return false
	}
	var racialLeader int64
	if err := sv.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(RacialLeader, 0) FROM creature_template WHERE entry = ?", entry).Scan(&racialLeader); err != nil {
		return false
	}
	return racialLeader != 0
}

func (s *Server) adjustCreatureKillXP(ctx context.Context, target combatTarget, creatureEntry, baseXP uint32) uint32 {
	if s == nil || baseXP == 0 {
		return 0
	}
	var creatureType, rank, flagsExtra int64
	experienceModifier := float64(1)
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0), COALESCE(rank, 0), COALESCE(ExperienceModifier, 1), COALESCE(flags_extra, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&creatureType, &rank, &experienceModifier, &flagsExtra)
	}
	// Creature::CanGiveExperience (Creature.cpp:3416-3422): critter
	// is the template type, but pet and totem are the unit-type-mask
	// bits (Unit.h:839-841) — a DB-spawned type-11 creature that is
	// not a Totem object still gives XP, and a summoned totem whose
	// template type is not 11 (lightwell) does not. PetID alone is
	// the IsPet twin; the owner link is not part of the mask.
	if uint32(creatureType) == creatureTypeCritter || uint32(flagsExtra)&creatureFlagExtraNoXPAtKill != 0 {
		return 0
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(target.Map, target.InstanceID, target.GUID)
	isPetOrTotem := motion != nil && (motionIsPet(motion) || motion.IsTotem)
	s.motionMu.Unlock()
	if isPetOrTotem {
		return 0
	}
	multiplier := float32(1)
	var isDungeon, isBattleground bool
	if s.Data != nil {
		if mapInfo, found, err := s.Data.Map(target.Map); err == nil && found {
			isDungeon, isBattleground = mapInfo.IsDungeon(), mapInfo.IsBattleground()
		}
	}
	if rank != 0 && rank != 4 { // CREATURE_ELITE_NORMAL=0, CREATURE_ELITE_RARE=4: isElite() (Creature.cpp:2344) excludes RARE
		if isDungeon {
			multiplier *= 2.75
		} else {
			multiplier *= 2
		}
	}
	multiplier *= float32(experienceModifier)
	if isBattleground {
		multiplier *= float32(s.Config.XPRateBattlegroundKill)
	} else {
		multiplier *= float32(s.Config.XPRateKill)
	}
	return uint32(float32(baseXP) * multiplier)
}

func ResolveGroupXPMapEligibility(memberMap, rewardMap, memberInstance, rewardInstance uint32) bool {
	return memberMap == rewardMap && memberInstance == rewardInstance
}

// ResolveGroupXPDistance is WorldObject::GetDistance(obj)
// (Object.cpp:1169-1173): exact distance minus both combat reaches,
// clamped at 0. A zero reach is real (corpse/gameobject anchor,
// Object.h:313) and is not defaulted.
func ResolveGroupXPDistance(distance, memberReach, rewardReach float64) float64 {
	return adjustedDistance3D(distance, memberReach, rewardReach)
}

func ResolveNpcBotXPGain(xp uint32, botCount, reduction uint8) uint32 {
	if botCount <= 1 || reduction == 0 {
		return xp
	}
	rate := 100 - int(botCount-1)*int(reduction)
	if rate < 10 {
		rate = 10
	}
	return xp * uint32(rate) / 100
}

func (s *session) applyNpcBotXPReduction(xp uint32) uint32 {
	if xp == 0 || s == nil || s.server == nil || s.server.Features == nil || s.server.Features.NPCBots == nil {
		return xp
	}
	return ResolveNpcBotXPGain(xp, s.server.runtimeNpcBotCountByOwner(s.playerGUID), uint8(s.server.Config.NPCBots.XPReduction))
}

func (s *Server) atGroupKillRewardDistance(member *session, target combatTarget, dungeon bool, rewardInstance uint32) bool {
	if s == nil || member == nil || member.player == nil || !ResolveGroupXPMapEligibility(member.player.Map, target.Map, member.player.InstanceID, rewardInstance) {
		return false
	}
	// Player::IsAtGroupRewardDistance (Player.cpp:24165-24166) anchors
	// on the member's corpse while dead, not the ghost position.
	ax, ay, az := groupRewardAnchorPos(member)
	distance := ResolveGroupXPDistance(distance3D(ax, ay, az, target.X, target.Y, target.Z), groupRewardAnchorReach(member), float64(target.CombatReach))
	return dungeon || distance <= s.Config.MaxGroupXPDistance
}

func (s *session) experienceAuraMultiplier() float32 {
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil {
		return 1
	}
	modifiers := make([]PetFocusModifier, 0)
	type effectKey struct {
		SpellID uint32
		Effect  uint8
	}
	seen := make(map[effectKey]struct{})
	appendSpell := func(spellID uint32, spell wotlk.Spell, mask uint8, current *activeAura) {
		for index, effect := range spell.Effects {
			if effect.Effect == 0 || effect.Aura != 200 || mask&(1<<uint(index)) == 0 {
				continue
			}
			key := effectKey{SpellID: spellID, Effect: uint8(index)}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			amount := effect.BasePoints
			if current != nil {
				amount = current.Amounts[index]
				if amount == 0 && current.AuraType == effect.Aura && current.Amount != 0 {
					amount = int32(current.Amount)
				}
				if amount == 0 && current.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
					amount = effect.BasePoints
				}
			}
			modifiers = append(modifiers, PetFocusModifier{SpellID: spellID, Effect: uint8(index), AuraType: effect.Aura, Amount: amount, StackGroup: s.server.petAuraStackGroup(spellID, effect.Aura)})
		}
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
			appendSpell(aura.SpellID, spell, aura.EffectMask, aura)
		}
	}
	for _, learned := range s.player.Spells {
		if !learned.Active || learned.Disabled {
			continue
		}
		if spell, found, err := s.server.Data.Spell(learned.ID); err == nil && found && spell.Attributes&spellAttributePassive != 0 {
			appendSpell(learned.ID, spell, 0x07, nil)
		}
	}
	sort.SliceStable(modifiers, func(i, j int) bool {
		if modifiers[i].SpellID != modifiers[j].SpellID {
			return modifiers[i].SpellID < modifiers[j].SpellID
		}
		return modifiers[i].Effect < modifiers[j].Effect
	})
	return ResolveAuraPercentMultiplierByType(modifiers, spellAuraIncreaseXPPercent)
}

func (s *session) rewardCreatureKillXP(ctx context.Context, target combatTarget, creatureEntry, mobLevel uint32) {
	if s == nil || s.server == nil || s.player == nil || mobLevel == 0 {
		return
	}
	// Target map flags: shared by the group-rate gate and the racial-leader
	// honor arm below.
	targetMapIsDungeon, targetMapIsRaid, targetMapIsBattleground := false, false, false
	if s.server.Data != nil {
		if mapInfo, found, err := s.server.Data.Map(target.Map); err == nil && found {
			targetMapIsDungeon, targetMapIsRaid, targetMapIsBattleground = mapInfo.IsDungeon(), mapInfo.IsRaid(), mapInfo.IsBattleground()
		}
	}
	// KillRewarder (KillRewarder.cpp:78-86): the kill counts as PvP
	// when the victim's charmer or owner is a player and it is not a
	// vehicle. Off battlegrounds a PvP victim grants no XP,
	// reputation or kill credit at all (_InitXP :121-129, _RewardPlayer
	// :210-222, _RewardGroup :238) — the group rate, the dungeon rep
	// rate and the rep loop below all sit behind that gate. Pets are
	// already excluded by both entry paths; the live case is
	// player-owned non-pet creatures (charmed creatures, totems,
	// guardians) killed by a raid group in a raid map.
	victimIsPvP := false
	if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
		charmerOrOwner := motion.CharmerGUID
		if charmerOrOwner == 0 {
			charmerOrOwner = motion.OwnerGUID
		}
		if charmerOrOwner != 0 && s.server.findSessionByGUID(charmerOrOwner) != nil && s.server.getVehicleKit(target.Map, target.InstanceID, target.GUID) == nil {
			victimIsPvP = true
		}
	}
	if victimIsPvP && !targetMapIsBattleground {
		return
	}
	// KillRewarder::_InitXP (KillRewarder.cpp:121-129): on battlegrounds
	// the XP init is computed regardless of vehicle (the vehicle arm
	// zeroes it only off battlegrounds); off battlegrounds a
	// vehicle-mounted killer zeroes the XP init while honor, reputation
	// and kill credit still fire.
	vehicleNoXP := s.player.VehicleGUID != 0 && !targetMapIsBattleground
	// KillRewarder::_RewardReputation (KillRewarder.cpp:179-184): skipped on
	// battlegrounds and when the victim disables reputation gain
	// (Creature::IsReputationGainDisabled, Creature.h:321).
	var killRep *onkillReputation
	if !targetMapIsBattleground && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		repDisabled := false
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.motionMu.Lock()
			repDisabled = motion.DisableReputationGain
			s.server.motionMu.Unlock()
		}
		if !repDisabled {
			killRep, _ = loadOnkillReputation(ctx, s.server.WorldStore.DB, creatureEntry)
		}
	}
	group := s.server.getGroup(s.groupID)
	if group == nil {
		if !vehicleNoXP {
			baseXP := s.server.killXPGain(ctx, uint32(s.player.Level), mobLevel)
			xp := s.server.adjustCreatureKillXP(ctx, target, creatureEntry, baseXP)
			if xp > 0 {
				xp = uint32(float32(xp) * s.experienceAuraMultiplier())
				xp = s.applyNpcBotXPReduction(xp)
				if xp > 0 {
					s.grantXPWithVictimGroup(ctx, xp, target.GUID, false)
				}
			}
		}
		// KillRewarder::_RewardHonor (KillRewarder.cpp:134-138): the
		// npcbot honor arm (Player.cpp:6950) and the racial-leader
		// arm also fire for solo kills; the arms are exclusive in
		// C++ order.
		if motion := s.botHonorVictim(target, targetMapIsBattleground); motion != nil {
			s.grantBotHonor(ctx, target, motion, 1)
		} else if s.racialLeaderHonorEligible(ctx, target, creatureEntry, targetMapIsBattleground) {
			s.grantRacialLeaderHonor(ctx, target.GUID, 1)
		}
		// KillRewarder::_RewardReputation (KillRewarder.cpp:179-184,
		// _RewardPlayer KillRewarder.cpp:218-222): solo rate is 1.0.
		if killRep != nil {
			s.rewardKillReputation(ctx, killRep, mobLevel, 1.0, target.Map)
		}
		return
	}
	s.server.groupsMu.RLock()
	members := append([]groupMember(nil), group.Members...)
	isRaidGroup := group.IsRaid
	s.server.groupsMu.RUnlock()
	type recipient struct {
		session *session
		level   uint32
	}
	recipients := make([]recipient, 0, len(members))
	seen := make(map[uint64]struct{}, len(members))
	count, sumLevel, maxLevel, maxNonGrayLevel := uint32(0), uint32(0), uint32(0), uint32(0)
	addRecipient := func(member *session, killer bool) {
		if member == nil || member.player == nil || !member.worldReady.Load() {
			return
		}
		guid := member.playerGUID
		if _, exists := seen[guid]; exists {
			return
		}
		seen[guid] = struct{}{}
		if !killer && !s.server.atGroupKillRewardDistance(member, target, targetMapIsDungeon, s.player.InstanceID) {
			return
		}
		// KillRewarder::_InitGroupData (KillRewarder.cpp:99-128): the killer
		// is counted even when dead; every other member must be alive
		// (IsAlive — dead and ghost alike are excluded).
		if !killer && member.isDeadOrGhost() {
			return
		}
		level := uint32(member.player.Level)
		if level == 0 {
			return
		}
		recipients = append(recipients, recipient{session: member, level: level})
		count++
		sumLevel += level
		if level > maxLevel {
			maxLevel = level
		}
		if mobLevel > grayLevel(level) && level > maxNonGrayLevel {
			maxNonGrayLevel = level
		}
	}
	// KillRewarder::_RewardGroup 3.1.3 (KillRewarder.cpp:248-256): reputation
	// rewards every member within reward distance, dead members included
	// ("Even dead players and corpses are rewarded", KillRewarder.cpp:182) —
	// unlike XP, which skips them. The killer is always a rep recipient.
	repRecipients := make([]recipient, 0, len(members))
	repSeen := make(map[uint64]struct{}, len(members))
	addRepRecipient := func(member *session, killer bool) {
		if member == nil || member.player == nil || !member.worldReady.Load() {
			return
		}
		guid := member.playerGUID
		if _, exists := repSeen[guid]; exists {
			return
		}
		if level := uint32(member.player.Level); level > 0 {
			if killer || s.server.atGroupKillRewardDistance(member, target, targetMapIsDungeon, s.player.InstanceID) {
				repSeen[guid] = struct{}{}
				repRecipients = append(repRecipients, recipient{session: member, level: level})
			}
		}
	}
	killerFound := false
	for _, member := range members {
		isKiller := member.GUID == s.playerGUID
		if isKiller {
			killerFound = true
		}
		ms := s.server.findSessionByGUID(member.GUID)
		addRecipient(ms, isKiller)
		addRepRecipient(ms, isKiller)
	}
	if !killerFound {
		addRecipient(s, true)
		addRepRecipient(s, true)
	}
	// KillRewarder::_RewardGroup (KillRewarder.cpp:236-256): the honor arm
	// runs even when the victim is gray for every member — a null
	// _maxNotGrayMember still enters the reward loop off battlegrounds.
	if motion := s.botHonorVictim(target, targetMapIsBattleground); motion != nil {
		for _, member := range recipients {
			member.session.grantBotHonor(ctx, target, motion, count)
		}
	} else if s.racialLeaderHonorEligible(ctx, target, creatureEntry, targetMapIsBattleground) {
		for _, member := range recipients {
			member.session.grantRacialLeaderHonor(ctx, target.GUID, count)
		}
	}
	groupRate := float32(1)
	if !targetMapIsBattleground {
		groupRate = ResolveGroupXPRate(count, targetMapIsRaid && isRaidGroup)
	}
	if !vehicleNoXP {
		// KillRewarder::_RewardGroup (KillRewarder.cpp:227-237): the
		// group reward proceeds off battlegrounds whenever _maxLevel
		// is nonzero, even when the XP init is zero (gray victim or
		// zeroed base XP) — reputation, honor and kill credit still
		// fire via _RewardPlayer. Only the XP loop itself is gated
		// on a nonzero init, so the zero-XP arms fall through to the
		// reputation loop below. _maxLevel == 0 (no counted member)
		// still skips the whole reward, matching `if (_maxLevel)`.
		if count == 0 || sumLevel == 0 {
			return
		}
		if maxNonGrayLevel != 0 {
			baseXP := s.server.killXPGain(ctx, maxNonGrayLevel, mobLevel)
			baseXP = s.server.adjustCreatureKillXP(ctx, target, creatureEntry, baseXP)
			if baseXP != 0 {
				for _, member := range recipients {
					// KillRewarder::_RewardXP (KillRewarder.cpp:142-151): a dead
					// member's share is zeroed in the group case — no XP is granted,
					// but the member already counted in the denominators above.
					if member.session.isDeadOrGhost() {
						continue
					}
					share := ResolveGroupXPShare(baseXP, member.level, sumLevel, maxLevel, maxNonGrayLevel, groupRate)
					if share == 0 {
						continue
					}
					share = uint32(float32(share) * member.session.experienceAuraMultiplier())
					share = member.session.applyNpcBotXPReduction(share)
					if share > 0 {
						member.session.grantXPWithVictimGroup(ctx, share, target.GUID, true)
					}
				}
			}
		}
	}
	// KillRewarder::_RewardReputation (KillRewarder.cpp:179-184,
	// _RewardPlayer KillRewarder.cpp:218-222): the group rate is
	// _groupRate * level / _sumLevel, 1.0 in dungeons.
	if killRep != nil && sumLevel > 0 {
		for _, member := range repRecipients {
			rate := groupRate * float32(member.level) / float32(sumLevel)
			if targetMapIsDungeon {
				rate = 1.0
			}
			member.session.rewardKillReputation(ctx, killRep, mobLevel, rate, target.Map)
		}
	}
}

// petVictimRewardExploit is Unit::Kill's exploit arm (Unit.cpp:11203):
// creature->IsPet() && creature->GetOwnerGUID().IsPlayer(). IsPet is
// motionIsPet (PetID != 0 — summon pets carry PetType 0, so a PetType
// test misses warlock/DK pets, and a hunter-pet-only test would also
// suppress rewards for creature-owned pets, whose owner GUID is a
// creature GUID and earns normally in C++). GetOwnerGUID is
// UNIT_FIELD_SUMMONEDBY (motionOwnerGUID), which charm never rewrites.
func petVictimRewardExploit(motion *creatureMotion) bool {
	return motionIsPet(motion) && procActorIsPlayerGUID(motionOwnerGUID(motion))
}

// charmerOrOwnerSession resolves a creature attacker's
// GetCharmerOrOwnerPlayerOrPlayerItself player arm (Unit.h:1170:
// IsCharmed ? GetCharmerGUID() : GetOwnerGUID()) to its online
// session; a wild creature or an offline owner resolves nil, as
// ObjectAccessor::GetPlayer does in C++.
func (s *Server) charmerOrOwnerSession(motion *creatureMotion) *session {
	if s == nil || motion == nil {
		return nil
	}
	guid := motion.OwnerGUID
	if motion.Charmed {
		guid = motion.CharmerGUID
	}
	if guid == 0 {
		return nil
	}
	sess := s.findSessionByGUID(guid)
	if sess == nil || sess.player == nil {
		return nil
	}
	return sess
}

// creatureKillClaims is the per-death once-guard for the creature
// funnel, mirroring Unit::Kill's !victim->GetHealth() early return
// (Unit.cpp:11156-11157): Go callers zero the health before the
// funnel, so health cannot distinguish the first call from a repeat
// of the same death. The claim is taken at the funnel head and
// cleared when the creature respawns (the respawn sweeps and
// reseatRespawnedEntry), so the next incarnation's kill proceeds.
// A script/spell resurrection or heal-to-alive that bypasses the
// respawn sweeps does not clear it — that residual matches the
// latch's respawn-only clearing contract.
type creatureKillClaimKey struct {
	mapID, instanceID uint32
	guid              uint64
}

var creatureKillClaims = struct {
	sync.Mutex
	at map[creatureKillClaimKey]bool
}{at: make(map[creatureKillClaimKey]bool)}

func claimCreatureKill(mapID, instanceID uint32, guid uint64) bool {
	key := creatureKillClaimKey{mapID: mapID, instanceID: instanceID, guid: guid}
	creatureKillClaims.Lock()
	defer creatureKillClaims.Unlock()
	if creatureKillClaims.at[key] {
		return false
	}
	creatureKillClaims.at[key] = true
	return true
}

func clearCreatureKillClaim(mapID, instanceID uint32, guid uint64) {
	creatureKillClaims.Lock()
	delete(creatureKillClaims.at, creatureKillClaimKey{mapID: mapID, instanceID: instanceID, guid: guid})
	creatureKillClaims.Unlock()
}

// onCreatureKilled runs the full death chain for a melee kill: XP and
// level-ups, lootable corpse flag, respawn scheduling and quest credit.
// killer is the killing creature motion, or nil when the attacker is the
// player session s itself.
func (s *session) onCreatureKilled(ctx context.Context, target combatTarget, killer *creatureMotion) {
	if s.player == nil {
		return
	}
	// Unit::Kill's `player` resolution (Unit.cpp:11164-11204), captured
	// before any hook below can mutate the tap: it starts as the
	// attacker's charmer/owner player or the attacker itself — session
	// s on every funnel path — and, only when the damage requirement
	// is met, is overwritten by the corpse's loot recipient (the
	// first-hit tapper, resolved online-only like
	// Creature::GetLootRecipient's FindConnectedPlayer) when the
	// tapper is in the victim's map; a cross-map tapper substitutes
	// the first in-map member of the tap group, and with no such
	// member (or no group, or an offline tapper) s stands. The
	// player-owned-pet-victim exploit arm then suppresses only the
	// reward block, not this resolution, so the pet-KilledUnit and
	// battleground tails below still key on rewardPlayer. The
	// killing-blow criteria and the KILL proc stay on s, the killer.
	rewardPlayer := s
	killDamageReqMet := true
	killPetVictim := false
	if s.server != nil {
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.motionMu.Lock()
			tapPlayerGUID, tapGroupID := motion.TapPlayerGUID, motion.TapGroupID
			if motion.FlagsExtra&creatureFlagExtraNoPlayerDamageReq == 0 && motion.PlayerDamageReq != 0 {
				killDamageReqMet = false
			}
			if petVictimRewardExploit(motion) {
				killPetVictim = true
			}
			s.server.motionMu.Unlock()
			if killDamageReqMet && tapPlayerGUID != 0 {
				if tap := s.server.findSessionByGUID(tapPlayerGUID); tap != nil && tap.player != nil {
					if tap.player.Map == target.Map && tap.player.InstanceID == target.InstanceID {
						rewardPlayer = tap
					} else if grp := s.server.getGroup(tapGroupID); grp != nil {
						for _, member := range grp.Members {
							ms := s.server.findSessionByGUID(member.GUID)
							if ms != nil && ms.player != nil && ms.player.Map == target.Map && ms.player.InstanceID == target.InstanceID {
								rewardPlayer = ms
								break
							}
						}
					}
				}
			}
		}
	}
	// Unit::Kill once-guard (Unit.cpp:11156-11157): a repeat funnel
	// call for the same death (health already zeroed by the first
	// caller) must not re-run rewards, loot or hooks. The first call
	// for a death proceeds even though health is already 0.
	// Player-owned-pet victims are exempt: their reward block is
	// already suppressed by the exploit arm, and pet revive/resummon
	// bypasses the respawn sweeps that clear the claim, so claiming
	// would strand the pet's next death.
	if !killPetVictim && !claimCreatureKill(target.Map, target.InstanceID, target.GUID) {
		return
	}
	// ThreatManager::RemoveMeFromThreatLists (ThreatManager.cpp:690-697):
	// C++ setDeathState(JUST_DIED) runs CombatStop (Unit.cpp:8901-8907),
	// which pairs ClearAllThreat (the dead unit's own table — cleared and
	// SMSG_THREAT_CLEAR-broadcast by every kill path before this call)
	// with dropping the dead unit as a victim from every other threat
	// table. Fires before the post-kill dispatch below, matching the C++
	// order (threat teardown inside setDeathState ahead of Kill's
	// post-processing, Unit.cpp:11320-11324). All six kill paths funnel
	// through here, so this one call covers melee, spell, DoT, and both
	// pet kill sites.
	if s.server != nil {
		s.server.removeThreatVictimFromAllLists(target.Map, target.InstanceID, target.GUID)
		// Unit::setDeathState (Unit.cpp:8901-8907) -> Unit::CombatStop
		// (Unit.cpp:5774) -> Creature::SetTarget (Creature.cpp:3221): death
		// clears the visual target — dead mobs must not keep a stare
		// target (Creature.cpp:2094). Ahead of the JustDied script hooks
		// like C++.
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			// Creature::setDeathState(JUST_DIED) (Creature.cpp:2092-2093):
			// the spell focus is released without delay and the delayed
			// re-target is cancelled, ahead of the visual-target clear
			// below (Creature.cpp:2094) — a dead creature never
			// re-acquires.
			s.server.creatureReleaseSpellFocus(motion, 0, false, time.Now())
			s.server.creatureDoNotReacquireSpellFocusTarget(motion)
			s.server.clearCreatureVisualTarget(motion)
			// Creature::setDeathState(JUST_DIED) (Creature.cpp:2100):
			// setActive(false) — a dead boss leaves m_activeNonPlayers
			// and stops updating player-free.
			motion.Active = false
			// Creature::setDeathState JUST_DIED (Creature.cpp:2108-2111):
			// a flying or hovering creature that dies out of water
			// falls (MoveFall) after clearing hover and gravity-disable;
			// the fall precedes Unit::setDeathState (and its ExitVehicle
			// leg), so it runs before the interrupt/unseat arms below.
			s.server.creatureDeathFallLeg(motion)
		}
		// Unit::setDeathState (Unit.cpp:8909-8911): any combo points
		// pointed at the dying unit are lost — every holder's bank is
		// cleared (ClearComboPointHolders).
		s.server.clearComboPointHoldersInScope(target.GUID, target.Map, target.InstanceID)
		// Unit::setDeathState (Unit.cpp:8909-8911): a non-melee cast in
		// flight is interrupted here, ahead of the JustDied hooks below
		// — the session funnel's setDeathState leg, matching
		// clearCreatureDeathState on the paths that skip this funnel.
		// The owner/no-owner arms are exclusive, so no kill runs both.
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.interruptCreatureCastsOnRemove(motion)
		}
		// Unit::setDeathState (Unit.cpp:8915-8916): ExitVehicle — a
		// dying passenger leaves its base's kit (Vehicle::RemovePassenger,
		// Vehicle.cpp:498-543), with the exit-position relocate and fall
		// in removeCreatureVehicleSeat. The session kill funnel (melee,
		// auto-shot, GM .die) never ran this leg — its setDeathState twin
		// inlined the visual/combo/interrupt/instance arms but not the
		// unseat — so a passenger killed by a session blow kept its seat
		// until the base died or the kit dropped. The spell/pet/creature
		// funnels unseat through clearCreatureDeathState, and the seat
		// free is idempotent, so no kill runs it twice. Runs after the
		// interrupt leg, as in C++ (:8909-8911 interrupt, :8915-8916
		// ExitVehicle), ahead of the JustDied hooks below.
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil && motion.VehicleGUID != 0 {
			s.server.removeCreatureVehicleSeat(ctx, target.Map, target.InstanceID, target.GUID, motion.VehicleGUID)
		}
		// Unit::setDeathState (Unit.cpp:8919-8920): UnsummonAllTotems
		// + RemoveAllControlled — a creature owner dying in combat
		// releases everything it controls (its totems unsummon via
		// the controlled sweep's totem leg, charmed units uncharm,
		// owned summons despawn) after ExitVehicle and ahead of the
		// JustDied hooks below. The scripted death-state twin
		// (applyCreatureDeathState) already sweeps; the combat
		// funnels are exclusive with it and with
		// clearCreatureDeathState (the owner/no-owner arms), so no
		// kill sweeps twice, and a boss JustDied DespawnAll over
		// already-released summons is a no-op overlap.
		s.server.sweepDepartingCreatureControlled(ctx, target.Map, target.InstanceID, target.GUID)
		// Unit::setDeathState (Unit.cpp:8956): the JUST_DIED arm calls
		// zoneScript->OnUnitDeath — the instance fire, ahead of the
		// JustDied hooks below. This is the owner arm of the single
		// fire (the no-owner arm fires in clearCreatureDeathState).
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.triggerInstanceUnitDeath(ctx, motion)
			// BattlefieldWG::OnUnitDeath rides the same setDeathState
			// zone-script fire (BattlefieldWG.cpp:999-1005).
			s.server.onWGUnitDeath(motion)
			s.server.stampCreatureCorpseFields(motion)
		}
		// Unit::Kill's party-kill broadcast (Unit.cpp:11206-11240): inside
		// the reward block (damage requirement met, no player-owned-pet
		// victim), the reward player's group receives SMSG_PARTYKILLLOG
		// {rewardPlayer, victim} — rewardPlayer is the loot recipient
		// resolved at the funnel head, not necessarily the killer; a
		// solo reward player gets it direct, plus the no-group-looter
		// SMSG_LOOT_LIST for the creature via SendMessageToSet. The
		// group looter election itself stays lazy at loot-open
		// (loot.go), keyed on the loot-owner record written below.
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			if killDamageReqMet && !killPetVictim {
				killLog := protocol.NewBuffer(16)
				killLog.WriteU64(rewardPlayer.playerGUID)
				killLog.WriteU64(target.GUID)
				if rewardPlayer.groupID != 0 {
					s.server.broadcastToGroup(rewardPlayer.groupID, uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes())
				} else {
					_ = rewardPlayer.write(uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes(), true)
					noLooter := protocol.NewBuffer(10)
					noLooter.WriteU64(target.GUID)
					noLooter.WriteU8(0)
					noLooter.WriteU8(0)
					_ = rewardPlayer.write(uint16(protocol.OpcodeSMSG_LOOT_LIST), noLooter.Bytes(), true)
					s.server.broadcastToVisibleSetFromSession(rewardPlayer, uint16(protocol.OpcodeSMSG_LOOT_LIST), noLooter.Bytes())
				}
			}
		}
	}
	creatureEntry := uint32((target.GUID >> 24) & 0xFFFFFF)
	guid := uint32(target.GUID & 0x00FFFFFF)
	now := time.Now()

	// Unit::Kill's dungeon instance-binding block (Unit.cpp:11404-11425):
	// an INSTANCE_BIND-flagged creature killed in a raid/heroic dungeon
	// permanently binds every player in the instance (and their group).
	s.maybePermBindInstance(ctx, target, creatureEntry)

	// KillRewarder::Reward step 5 (KillRewarder.cpp:285-288): a
	// dungeon-boss kill credits the instance encounter mask. Reward
	// itself only runs inside Unit::Kill's reward block
	// (Unit.cpp:11208: isRewardAllowed && player && player != victim),
	// so a failed damage requirement, a player-owned-pet victim, or a
	// reward player resolved off the victim's map (cross-map attacker
	// nulled at Unit.cpp:11159-11160 with no in-map tapper) credits
	// no encounter.
	if killDamageReqMet && !killPetVictim && rewardPlayer.player != nil &&
		rewardPlayer.player.Map == target.Map && rewardPlayer.player.InstanceID == target.InstanceID {
		s.creditDungeonEncounterKill(ctx, target, creatureEntry)
	}

	// Eluna CREATURE_EVENT_ON_DIED (4), with the event-23 On_Reset pre-fire
	// (Eluna::JustDied, CreatureHooks.cpp:143-152). The motion is already
	// at Health 0 with the lootable flag set by every kill path, matching
	// C++ firing after death registration (Unit.cpp:11391).
	if s.server != nil {
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3), both Unit::Kill arms,
			// ahead of ai->JustDied (event 4): the pet arm precedes the
			// branch arm in C++ (Unit.cpp:11324-11335 before 11385-11387)
			// but observes no flag-dependent state, so both fire here.
			victim := s.server.luaMotionCreature(motion)
			// Pet arm (Unit.cpp:11324-11335): player->GetPet()->AI()->
			// KilledUnit(victim), where player is the reward player
			// resolved at the funnel head — the tapper's pet, not the
			// killer's, when the two differ. When the killer is the
			// reward player's own pet this fires on the killer itself,
			// on top of the branch arm below: C++'s double
			// pet->AI()->KilledUnit(victim) dispatch.
			if pet := rewardPlayer.livePetMotion(); pet != nil {
				s.server.fireCreatureTargetDied(ctx, pet, victim)
				s.server.smartKilledUnit(ctx, pet, target.GUID)
			}
			if killer != nil {
				// Branch arm: attacker->AI()->KilledUnit(victim), after the
				// lootable flag the caller already set (Unit.cpp:11385-11387).
				s.server.fireCreatureTargetDied(ctx, killer, victim)
				s.server.smartKilledUnit(ctx, killer, target.GUID)
			}
			// SmartAI::JustDied (SmartAI.cpp:570-575): ProcessEventsFor
			// (SMART_EVENT_DEATH, killer) — Unit::Kill's JustDied leg
			// (Unit.cpp:11389-11391, after the KilledUnit arm, before the
			// Eluna Died fire below). The dispatch no-ops for non-SmartAI
			// victims (smartStateFor returns nil).
			// killer is the killing creature motion, or nil when the
			// session itself dealt the blow — the killer GUID is the
			// session's on a player kill.
			deathKillerGUID := s.playerGUID
			if killer != nil && killer.GUID != 0 {
				deathKillerGUID = killer.GUID
			}
			s.server.smartJustDied(ctx, motion, deathKillerGUID)
			s.fireCreatureDied(ctx, motion)
			// Death clears the assistance state with the engagement: the
			// flag re-arms at the next engage (the Unit::AttackStop reset
			// twin, Unit.cpp:5783) and the pending delayed assist dies.
			motion.AlreadyCallAssistance = false
			// Creature::setDeathState (Creature.cpp:2102) clears the
			// searched-assistance flag with the engagement.
			motion.AlreadySearchedAssistance = false
			motion.AssistAt = time.Time{}
			motion.AssistVictim = 0
			motion.Assistants = nil
			motion.AssistQueue = nil
			// BossAI::_JustDied (ScriptedCreature.cpp:512-518): native death
			// hook after the Eluna event-23/4 fire, matching the
			// Eluna-first/native-second order used at respawn (kill.go:865).
			if motion.BossAI != nil {
				motion.BossAI.OnDied(ctx, s.server, motion)
				// CreatureAI::JustDied(Unit* killer) (UnitAI.h:292): the
				// killer-aware arm runs only for direct player kills —
				// killer is nil here exactly when the session itself
				// dealt the blow, and a pet/creature killer is
				// TYPEID_UNIT in C++, which killer-filtering scripts
				// reject.
				if killer == nil {
					if killerAware, ok := motion.BossAI.(killerAwareDeath); ok {
						killerAware.OnDiedByKiller(ctx, s.server, motion, s.playerGUID)
					}
				}
			}
			// CombatAI::JustDied (CombatAI.cpp:68-73): AICOND_DIE spells —
			// castable-while-dead per UnitAI::FillAISpellInfo
			// (SPELL_ATTR0_CASTABLE_WHILE_DEAD, UnitAI.cpp:196) — are cast
			// at the killer, triggered. The passive/infinite-duration
			// (AICOND_AGGRO) and scheduled (AICOND_COMBAT) arms have no
			// bridge: Go casts every template spell through the same
			// combat-tick rotation. Packet-only via castCreatureSpell (no
			// damage application on this path).
			killerGUID := s.playerGUID
			if killer != nil && killer.GUID != 0 {
				killerGUID = killer.GUID
			}
			s.server.fireCreatureDeathCast(ctx, motion, killerGUID)
			// GuardAI::JustDied (GuardAI.cpp:72-76) ->
			// Creature::SendZoneUnderAttackMessage (Creature.cpp:2706-2712):
			// a guard slain by a player broadcasts SMSG_ZONE_UNDER_ATTACK
			// with the guard's area id to the killer's opposite team.
			// Guards ride CREATURE_FLAG_EXTRA_GUARD (0x8000); s is the
			// kill-attributed session (the C++ charmer/owner-player arm).
			if motion.FlagsExtra&creatureFlagExtraGuard != 0 && s.player != nil {
				_, areaID := s.server.zoneAndAreaID(motion.Map, motion.X, motion.Y, motion.Z, 0)
				s.server.broadcastZoneUnderAttack(effectiveTeamFor(s.player), areaID)
			}
			// Unit::Kill's SummonedCreatureDies leg
			// (Unit.cpp:11393-11401): the owner-path twin of the
			// no-owner fire in creatureInstaKillVictim — a dead
			// TempSummon notifies its creature summoner's AI
			// (SUMMONED_UNIT_DIES, 82), right after the JustDied
			// hooks above. TDB 26091: 7 rows.
			s.server.smartSummonedUnitDies(ctx, motion)
		}
	}

	if s.server != nil {
		standardGUID := creatureWorldGUID(guid, creatureEntry)
		// Unit::Kill (Unit.cpp:11244, 11376-11381): the kill-time fill
		// starts from a cleared loot — a stale pickpocket window's state
		// must not survive into the corpse window — and the
		// UNIT_DYNFLAG_LOOTABLE decision is re-evaluated from the fresh
		// fill, so motion.Looted resets for the new corpse. The loot
		// owner is (re)written below, after this clear.
		s.server.clearLootState(target.Map, target.InstanceID, target.GUID, standardGUID)
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.motionMu.Lock()
			motion.PreDeathLooted = motion.Looted && motion.PetID == 0
			motion.Looted = false
			s.server.motionMu.Unlock()
		}
	}

	// XP with the reference gray/zero-difference curve.
	mobLevel := uint32(target.Level)
	if mobLevel == 0 && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var fallbackLevel int64
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(maxlevel, 0), minlevel, 1) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&fallbackLevel)
		if fallbackLevel > 0 {
			mobLevel = uint32(fallbackLevel)
		}
	}
	if mobLevel == 0 {
		mobLevel = 1
	}
	// creatureType backs the KILL-proc critter gate below and the
	// KILL_CREATURE_TYPE achievement credit further down; one query serves
	// both.
	var creatureType uint32
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&creatureType)
	}
	if s.server != nil {
		standardGUID := creatureWorldGUID(guid, creatureEntry)
		// Unit::Kill (Unit.cpp:11169-11204): the damage requirement
		// (IsDamageEnoughForLootingAndReward) gates the loot recipient —
		// a failed requirement clears it (SetLootRecipient(nullptr)) —
		// while the player-pet exploit arm gates only the reward block
		// (PARTY_KILL, loot generation, XP). The loot owner is the
		// first-hit tapper (DealDamage, Unit.cpp:872-876), not the
		// killer; the killer fallback covers tap-less kills (GM
		// commands) and an offline tapper, whose recipient C++ cannot
		// resolve (FindConnectedPlayer) so the reward block's group
		// looter election runs on the killer's group instead. The
		// gates themselves were captured at the funnel head
		// (killDamageReqMet / killPetVictim).
		tapPlayer, tapGroup := s.playerGUID, s.groupID
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil && motion.TapPlayerGUID != 0 {
			if tap := s.server.findSessionByGUID(motion.TapPlayerGUID); tap != nil && tap.player != nil {
				tapPlayer, tapGroup = motion.TapPlayerGUID, motion.TapGroupID
			}
		}
		if !killDamageReqMet {
			// Unit::Kill (Unit.cpp:11172-11175): a failed requirement
			// clears the loot recipient (SetLootRecipient(nullptr),
			// Creature.cpp:1330-1338) — the corpse sheds LOOTABLE|TAPPED.
			// The kill paths already broadcast the corpse flags before
			// this gate ran, so re-broadcast the cleared value.
			if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
				s.server.motionMu.Lock()
				motion.TapPlayerGUID, motion.TapGroupID = 0, 0
				// Same escort-state clear as the world path above: the
				// respawned incarnation is not escorting.
				motion.EscortPlayerGUID = 0
				motion.EscortPaused = false
				// Same FollowerAI-state clear: the follow leader,
				// state bitmask and quest die with the old
				// incarnation (ScriptedFollowerAI.h: the AI object
				// dies with the creature).
				motion.FollowLeaderGUID = 0
				motion.FollowState = 0
				motion.FollowQuestID = 0
				motion.DynamicFlags &^= unitDynFlagTapped | unitDynFlagLootable
				flags := motion.DynamicFlags
				s.server.motionMu.Unlock()
				s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{unitFieldDynamicFlags: flags})
			}
		}
		if killDamageReqMet {
			s.server.lootMu.Lock()
			if s.server.creatureLootOwners == nil {
				s.server.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
			}
			owner := lootOwnerState{PlayerGUID: tapPlayer, GroupID: tapGroup}
			s.server.creatureLootOwners[lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}] = owner
			s.server.creatureLootOwners[lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: standardGUID}] = owner
			s.server.lootMu.Unlock()
		} else {
			// Player::SendLoot (Player.cpp:8805-8810): with the recipient
			// cleared, every open answers LOOT_ERROR_DIDNT_KILL. Go's
			// creatureLootAllowed defaults an absent owner record to
			// allowed, so the denial is recorded explicitly — a zero
			// owner matches no player GUID and hides the sparkle via
			// creatureLootSparkleVisible, mirroring the missing
			// UNIT_DYNFLAG_LOOTABLE. Skinning still works: openSkinningLoot
			// overwrites the owner with the skinner (SetLootRecipient, Player.cpp:8841).
			s.server.lootMu.Lock()
			if s.server.creatureLootOwners == nil {
				s.server.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
			}
			denied := lootOwnerState{}
			s.server.creatureLootOwners[lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}] = denied
			s.server.creatureLootOwners[lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: standardGUID}] = denied
			s.server.lootMu.Unlock()
		}
		if killDamageReqMet && !killPetVictim {
			// RewardPlayerAndGroupAtKill (Unit.cpp:11275) keys on the
			// reward player: XP, reputation, honor and the group
			// fan-out all resolve from rewardPlayer, not the killer.
			rewardPlayer.rewardCreatureKillXP(ctx, target, creatureEntry, mobLevel)
		}

		// Unit::Kill (Unit.cpp:11277-11297): after the reward, the KILL
		// proc legs fire, then the per-kill GET_KILLING_BLOWS criteria —
		// both keyed on the killer, never the reward player. The
		// pet/totem arm (Unit.cpp:11279-11284) procs the OWNER with
		// (KILL, NONE) and is NOT critter-gated; pet/totem kills already
		// run on the owner session s here, so this one KILL event is
		// that arm. The general arm (Unit.cpp:11286-11287) procs the
		// attacker itself with (KILL, KILLED) and IS gated on the
		// victim not being a critter (creatureTypeCritter = 8,
		// SharedDefines.h:2668): a player attacker reaches it through
		// this same call, a creature attacker through the
		// fireCreatureAuraProcLoop leg below.
		ownerKillProc := killer != nil && (killer.PetID != 0 || killer.IsTotem)
		if ownerKillProc || creatureType != creatureTypeCritter {
			// Player::isHonorOrXPTarget (Player.cpp:24064-24083): the
			// creature must be above the killer's gray level and not a
			// critter or totem — the critter term stays even on the
			// ungated owner arm.
			honorTarget := s.player != nil && creatureType != creatureTypeCritter && (mobLevel > grayLevel(uint32(s.player.Level)) || creatureScaledXPRatio(s.server) > 0) && !s.server.isTotemGUID(target.GUID)
			s.procKillAuraTriggers(ctx, target.GUID, s.playerGUID, procFlagKill, honorTarget)
		}
		// Unit::Kill (Unit.cpp:11283-11290): the general-arm KILL leg on
		// the killer creature's own auras (pet and wild-creature killers —
		// the player-attacker KILL leg fired above), plus the victim-side
		// KILLED and DEATH legs on the victim creature's own auras. C++
		// order: owner arm (above), general arm (KILL on attacker, KILLED
		// on victim), DEATH on victim, then the killing-blow criteria. The
		// general arm is gated on the victim not being a critter; the DEATH
		// leg is unconditional. The victim motion still holds its auras
		// here (clearCreatureAuras runs below); the two spells.go kill paths
		// that cleared auras pre-kill simply evaluate empty sets.
		if killer != nil && creatureType != creatureTypeCritter {
			s.server.fireCreatureAuraProcLoop(ctx, killer, target.GUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      killer.GUID,
			})
		}
		if victim := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); victim != nil {
			killerGUID := s.playerGUID
			if killer != nil {
				killerGUID = killer.GUID
			}
			if creatureType != creatureTypeCritter {
				// Unit::ProcSkillsAndAuras(attacker, victim, PROC_FLAG_KILL,
				// PROC_FLAG_KILLED, ...) (Unit.cpp:11287): the KILLED
				// event's actor is the killer, not the victim — the
				// victim-GUID actor here misrouted the proc actor leg
				// (scriptAuraProcCast's 52723 caster) and the action-target
				// side test on every KILLED evaluation.
				s.server.fireCreatureAuraProcLoop(ctx, victim, killerGUID, procEventInfo{
					typeMask:       procFlagKilled,
					spellTypeMask:  procSpellTypeMaskAll,
					spellPhaseMask: procSpellPhaseNone,
					hitMask:        procHitNone,
					actorGUID:      killerGUID,
				})
			}
			s.server.fireCreatureAuraProcLoop(ctx, victim, target.GUID, procEventInfo{
				typeMask:       procFlagDeath,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      victim.GUID,
			})
		}
		// GET_KILLING_BLOWS (Unit.cpp:11293-11297) credits the attacker's
		// charmer/owner player, not the funnel session: when s is merely
		// the tapper (share/split damage, a wild creature's killing blow
		// on a tapped corpse) s earns nothing, and a pet/charmed killer
		// credits its owner/charmer even when s is someone else. A nil
		// killer motion is the player-attacker convention (s itself).
		if killer == nil {
			s.creditKillingBlowCriteria(nil)
		} else if criteriaPlayer := s.server.charmerOrOwnerSession(killer); criteriaPlayer != nil {
			criteriaPlayer.creditKillingBlowCriteria(nil)
		}

		// Boss_Announcer::OnCreatureKill (Custom/cs_worldboss_kill_announce.cpp:20-32):
		// fires from Unit::Kill's ScriptMgr hook block (Unit.cpp:11468-11482),
		// after the achievement-credit block, only when the attacker is a
		// player (killer == nil here — a non-nil killer motion means a pet or
		// creature landed the blow, where C++ attacker->ToPlayer() is null
		// and the hook never fires) and the victim is a world boss
		// (Creature::isWorldBoss, Creature.cpp:2353-2359: type_flags &
		// CREATURE_TYPE_FLAG_BOSS_MOB, 0x4, SharedDefines.h:2731, and
		// !IsPet() — the killPetVictim gate above).
		// Broadcasts via World::SendServerMessage(SERVER_MSG_STRING, msg, 0)
		// (World.cpp:3074), bridged by broadcastServerMessageAll; the killer
		// link mirrors ChatHandler::playerLink (Chat.h:119). The companion
		// OnUpdateZone arm (area 420 run-speed set,
		// cs_worldboss_kill_announce.cpp:32-46) is bridged in Lua
		// (lua_scripts/world/worldboss_kill_announce.lua, event 27) via
		// the player SetSpeed bridge — only the SendServerMessage lines
		// are commented out in C++, the SetSpeed is live.
		if killer == nil && !killPetVictim && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var bossName string
			var typeFlags uint32
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(name, ''), COALESCE(type_flags, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&bossName, &typeFlags); err == nil && typeFlags&0x4 != 0 {
				killerLink := "|cffffffff|Hplayer:" + s.player.Name + "|h[" + s.player.Name + "]|h|r"
				s.server.broadcastServerMessageAll(serverMessageString, "|CFF64FF64World Boss |CFFFFFFFF["+bossName+"]|r|CFF64FF64 has been slain by|r "+killerLink+"|CFF64FF64.")
			}
		}

		if target.InstanceID == 0 {
			if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				_, _ = s.server.WorldStore.DB.ExecContext(ctx, "UPDATE creature SET curhealth = 0 WHERE guid = ?", guid)
			}
			// Respawn at full health: target.Health is stale (captured before
			// the killing blow) and 0 at death; C++ respawn restores max via
			// SetSpawnHealth.
			s.server.scheduleCreatureRespawn(ctx, guid, uint32(math.Max(float64(target.MaxHealth), 1)), now)
		} else {
			s.server.scheduleInstanceCreatureRespawn(ctx, target, uint32(math.Max(float64(target.MaxHealth), 1)), now)
		}
		// Unit::Kill's corpse-flag arm (Unit.cpp:11376-11382): only a
		// non-pet corpse earns UNIT_DYNFLAG_LOOTABLE, and only when its
		// loot is not already fully taken (!loot.isLooted(), Loot.h:236);
		// an empty-loot corpse runs AllLootRemovedFromCorpse instead.
		// Go fills loot lazily at open, so the fresh fill's emptiness
		// is only partly knowable here: the deterministically-empty
		// subset (creatureFreshLootDeterministicallyEmpty) takes the
		// AllLootRemoved arm, while a chance-rolled-empty corpse keeps
		// the sparkle until opened — the lazy-fill residual. A failed
		// damage requirement already shed LOOTABLE|TAPPED with the
		// cleared recipient above; this broadcast must not re-add them.
		corpseDynFlags := uint32(unitDynFlagLootable)
		emptyCorpseLoot := false
		var corpseMotion *creatureMotion
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			corpseMotion = motion
			s.server.motionMu.Lock()
			corpseDynFlags = motion.DynamicFlags
			lootMode := uint32(motion.LootMode)
			hunterPet := motion.PetID != 0 && motion.OwnerGUID != 0 && motion.PetType == petTypeHunter
			isPet := motion.PetID != 0
			s.server.motionMu.Unlock()
			switch {
			case hunterPet:
				// Pet::setDeathState CORPSE (Pet.cpp:568-574): hunter-pet
				// corpses are non-lootable — SetUInt32Value(UNIT_DYNAMIC_FLAGS,
				// UNIT_DYNFLAG_NONE) — and non-skinnable (the skinnable clear
				// rides the pet-death arm block below).
				corpseDynFlags = 0
			case isPet || killPetVictim:
				corpseDynFlags &^= unitDynFlagLootable
			case !killDamageReqMet:
				corpseDynFlags &^= unitDynFlagTapped | unitDynFlagLootable
			case s.server.creatureFreshLootDeterministicallyEmpty(ctx, creatureEntry, lootMode):
				corpseDynFlags &^= unitDynFlagLootable
				emptyCorpseLoot = true
			default:
				corpseDynFlags |= unitDynFlagLootable
			}
			s.server.motionMu.Lock()
			motion.DynamicFlags = corpseDynFlags
			if emptyCorpseLoot {
				motion.Looted = true
			}
			s.server.motionMu.Unlock()
		}
		s.server.broadcastCreatureValuesUpdateInInstance(target.Map, target.InstanceID, target.GUID, map[int]uint32{
			unitFieldHealth:       0,
			unitFieldDynamicFlags: corpseDynFlags,
		})
		if emptyCorpseLoot && corpseMotion != nil {
			// Creature::AllLootRemovedFromCorpse (Creature.cpp:2827-2847)
			// for the empty fresh fill: the skinnable flag when a
			// skinning template exists and loot rights are held, plus
			// the corpse-decay shortening on the respawn record the
			// schedule above just created (a no-op if the pre-death
			// pickpocket shortening already landed on the same value).
			s.server.applyAllLootRemovedFromCorpse(now, guid, target.Map, target.InstanceID, false)
			s.maybeSetMotionSkinnable(corpseMotion, target.Map, target.InstanceID, target.GUID, standardGUID)
		}
	}

	if s.server != nil {
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			// Unit::setDeathState JUST_DIED (Unit.cpp:8927):
			// ClearAllReactives for every unit — the owner arm;
			// clearCreatureDeathState carries the no-owner arm.
			// Idempotent with the hunter-pet corpse arm.
			s.server.clearCreatureAllReactives(motion)
			s.server.applyHunterPetCorpseArm(motion)
		}
	}

	// Quest kill credit rides RewardPlayerAndGroupAtKill
	// (KillRewarder::_RewardKillCredit, KillRewarder.cpp:186-195):
	// RequiredNpcOrGo entries plus KillCredit templates, shared with
	// the reward player's group at reward distance — and, like the
	// rest of the reward block, only when the damage requirement is
	// met and the victim is not a player-owned pet.
	if killDamageReqMet && !killPetVictim {
		rewardPlayer.grantCreatureKillQuestCredit(ctx, creatureEntry, creatureType, target)
	}
	// Complete raid criteria when in a raid group
	if s.groupID != 0 && s.server != nil {
		if grp := s.server.getGroup(s.groupID); grp != nil && grp.IsRaid {
			s.updateAchievementCriteria(criteriaTypeCompleteRaid, uint32(len(grp.Members)), 1)
		}
	}
	// Mal'Ganis defeated (Heroic & Normal CoT: Stratholme, entry 26533)
	if creatureEntry == 26533 {
		s.updateAchievementCriteria(criteriaTypeMalGanisDefeated, creatureEntry, 1)
	}

	// Clear any active auras/DoTs ticking on this creature
	if s.server != nil {
		// AuraEffect::HandleChannelDeathItem remove-by-death leg
		// (SpellAuraEffects.cpp:4690): 86 auras on the dying creature
		// (Drain Soul) grant their items to the aura casters; runs before
		// the strip, mirroring RemoveAllAurasOnDeath's remove-mode.
		key := creatureAuraKeyForTarget(target)
		s.server.auraMu.Lock()
		var deathAuras []*activeAura
		for _, aura := range s.server.activeCreatureAuras[key] {
			deathAuras = append(deathAuras, aura)
		}
		s.server.auraMu.Unlock()
		var tapPlayerGUID, tapGroupID uint64
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			tapPlayerGUID, tapGroupID = motion.TapPlayerGUID, motion.TapGroupID
		}
		s.server.grantChannelDeathItems(ctx, deathAuras, mobLevel, true, tapPlayerGUID, tapGroupID, creatureType == creatureTypeCritter || s.server.isTotemGUID(target.GUID))
		// RemoveAllAurasOnDeath (Unit.cpp): death-persistent auras
		// (SPELL_ATTR3_DEATH_PERSISTENT) survive the strip.
		s.server.clearCreatureAurasOnDeath(key)
	}

	// Unit::Kill battleground tail (Unit.cpp:11444-11455): player &&
	// InBattleground -> bg->HandleKillUnit(creature, player), keyed on
	// the reward player resolved at the funnel head and not gated on
	// the reward block. bgData.InstanceID is the Go mirror
	// (Player.h:1906: bgInstanceID != 0); map presence alone is not
	// the gate (see handleNoFunnelBattlegroundKill).
	// Alterac Valley (Map 30) creature kills (Generals, Captains, Mine bosses)
	if s.server != nil && rewardPlayer.player != nil && rewardPlayer.bgData.InstanceID != 0 && (rewardPlayer.player.Map == 30 || rewardPlayer.hasActiveBGMap(30)) {
		s.server.handleAVCreatureKilled(rewardPlayer, creatureEntry)
	}

	// Strand of the Ancients (Map 607) creature kills (Demolishers)
	if s.server != nil && rewardPlayer.player != nil && rewardPlayer.bgData.InstanceID != 0 && (rewardPlayer.player.Map == 607 || rewardPlayer.hasActiveBGMap(607)) {
		s.server.handleSACreatureKilled(rewardPlayer, creatureEntry)
	}

	// Isle of Conquest (Map 628) creature kills (Bosses & Vehicles)
	if s.server != nil && rewardPlayer.player != nil && rewardPlayer.bgData.InstanceID != 0 && (rewardPlayer.player.Map == 628 || rewardPlayer.hasActiveBGMap(628)) {
		s.server.handleICCreatureKilled(rewardPlayer, creatureEntry)
	}

	// TempSummon corpse/dead legs at death time (TemporarySummon.cpp:66-170):
	// the in-range passes only observe summons near players, so an
	// out-of-range corpse previously started its type-5 timer late (first
	// observation) and a type-1/4 corpse lingered to the prune. This
	// funnel runs wherever the kill happened, so run the dead legs
	// here: types 1/4 unsummon at once, type 5 starts its timer at
	// death; other types leave the corpse to the prune, as
	// checkDeadTempSummon holds. Kills outside this funnel
	// (creature-killed summons) keep the first-observation stamp as
	// fallback. Placed last so every kill broadcast, loot write, and
	// reward above still sees the corpse.
	if s.server != nil {
		if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
			s.server.checkDeadTempSummon(ctx, motion, now)
		}
	}
}

// creatureFreshLootDeterministicallyEmpty reports whether the kill-time
// loot fill (Unit.cpp:11244-11258) is empty for every possible roll:
// a zero loot mode fills nothing (money is skipped and every template
// row is mode-filtered out), money cannot roll when maxGold is zero
// (Loot::generateMoneyLoot, Loot.cpp:433-444), and no item can roll
// when lootid is zero or names no creature_loot_template row whose
// LootMode intersects the creature's mode. Any doubt — a missing
// template, a schema without the LootMode column that still has rows,
// a query error — answers false, so a corpse that might hold loot
// keeps its LOOTABLE sparkle; chance-rolled emptiness is unknowable
// until Go's lazy fill at loot-open.
func (s *Server) creatureFreshLootDeterministicallyEmpty(ctx context.Context, creatureEntry, lootMode uint32) bool {
	if lootMode == 0 {
		return true
	}
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	wdb := s.WorldStore.DB
	var lootID, maxGold int64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(lootid, 0), COALESCE(maxGold, 0) FROM creature_template WHERE entry = ? LIMIT 1", creatureEntry).Scan(&lootID, &maxGold); err != nil {
		return false
	}
	if maxGold > 0 {
		return false
	}
	if lootID == 0 {
		return true
	}
	var rows int64
	if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature_loot_template WHERE Entry = ? AND (COALESCE(LootMode, 1) & ?) != 0", lootID, lootMode).Scan(&rows); err != nil {
		// Schema without the LootMode column: any row at all counts as
		// possibly-lootable.
		if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature_loot_template WHERE Entry = ?", lootID).Scan(&rows); err != nil {
			return false
		}
	}
	return rows == 0
}

// fireCreatureDeathCast is the CombatAI::JustDied AICOND_DIE leg
// (CombatAI.cpp:68-73; the condition itself is UnitAI::FillAISpellInfo,
// UnitAI.cpp:196: a template spell is AICOND_DIE exactly when it carries
// SPELL_ATTR0_CASTABLE_WHILE_DEAD). The dead creature casts those
// template spells at the killer, triggered, packet-only — no damage
// application, as on the funnel path. The funnel path and every
// no-funnel death chain share it so the leg cannot drift between
// paths again.
func (s *Server) fireCreatureDeathCast(ctx context.Context, dead *creatureMotion, killerGUID uint64) {
	if s == nil || dead == nil {
		return
	}
	if len(dead.Spells) == 0 && s.WorldStore != nil && s.WorldStore.DB != nil {
		dead.Spells = s.loadCreatureSpells(ctx, dead.Entry)
	}
	if len(dead.Spells) > 0 && s.Data != nil {
		for _, spellID := range dead.Spells {
			if spellInfo, found, err := s.Data.Spell(spellID); err == nil && found && spellInfo.Attributes&spellAttr0CastableWhileDead != 0 {
				s.castCreatureSpellTriggered(ctx, dead, spellID, killerGUID)
			}
		}
	}
}

// fireGuardDeathBroadcast is the GuardAI::JustDied leg
// (GuardAI.cpp:72-76) for the no-funnel death chains: a guard slain
// by a player broadcasts SMSG_ZONE_UNDER_ATTACK with the guard's area
// id to the killer's opposite team (Creature::SendZoneUnderAttackMessage,
// Creature.cpp:2706-2712). The killer resolves through
// GetCharmerOrOwnerPlayerOrPlayerItself (Object.cpp:2226-2232): a
// creature killer counts only via its charmer/owner player, and only
// when that player is loaded — an online session in Go. A
// wild-creature killer, or a player-owned killer whose owner is
// offline, resolves to nil and broadcasts nothing; the funnel path
// keeps its own session-player gate (a player killer has no motion).
func (s *Server) fireGuardDeathBroadcast(dead, killer *creatureMotion) {
	if s == nil || dead == nil || killer == nil {
		return
	}
	if dead.FlagsExtra&creatureFlagExtraGuard == 0 {
		return
	}
	// GetCharmerOrOwnerPlayerOrPlayerItself is charmer-first
	// (Object.cpp:2226-2232): a charmed killer counts through its
	// charmer player, not only an owned one through its owner.
	ownerGUID := creatureCharmerOrOwnerGUID(killer)
	if ownerGUID == 0 {
		return
	}
	owner := s.findSessionByGUID(ownerGUID)
	if owner == nil || owner.player == nil {
		return
	}
	_, areaID := s.zoneAndAreaID(dead.Map, dead.X, dead.Y, dead.Z, 0)
	s.broadcastZoneUnderAttack(effectiveTeamFor(owner.player), areaID)
}

// recordCreatureKillLoot is the Unit::Kill loot leg (Unit.cpp:11169-11267)
// for the no-funnel death chains: creature loot is filled at kill time,
// never at loot-open (Player.cpp:8805, "for creature, loot is filled
// when creature is killed"), and only inside the reward block - an
// online player must own the kill, either as the corpse's tapper or as
// the killer's charmer/owner player (Creature::GetLootRecipient uses
// FindConnectedPlayer, Creature.cpp:1314-1319, so an offline tapper or
// owner counts for nothing). Go fills lazily at open, so the kill-time
// legs are the stale-loot clear plus the owner/denial record the funnel
// writes: a cleared pickpocket window must not survive into the corpse
// window, a tapper/owner-owned corpse fills for its owner at open, and
// a player-less corpse records an explicit denial (the funnel's
// damage-requirement denial arm, including the TAPPED|LOOTABLE flag
// clear and re-broadcast) instead of defaulting to allowed. The damage
// requirement is the funnel's own gate (NO_PLAYER_DAMAGE_REQ flag or a
// zero requirement). The group-member fallback for an off-map recipient
// (Unit.cpp:11182-11195) is not modeled on this path (the funnel
// resolves it). XP,
// party-kill and group-looter election stay funnel-only.
func (s *Server) recordCreatureKillLoot(victim, killer *creatureMotion) {
	if s == nil || victim == nil {
		return
	}
	targetGUID := victim.GUID
	guid := uint32(targetGUID & 0x00FFFFFF)
	entry := uint32((targetGUID >> 24) & 0xFFFFFF)
	standardGUID := creatureWorldGUID(guid, entry)
	s.clearLootState(victim.Map, victim.InstanceID, targetGUID, standardGUID)
	s.motionMu.Lock()
	victim.PreDeathLooted = victim.Looted && victim.PetID == 0
	victim.Looted = false
	s.motionMu.Unlock()
	damageReqMet := true
	if victim.FlagsExtra&creatureFlagExtraNoPlayerDamageReq == 0 && victim.PlayerDamageReq != 0 {
		damageReqMet = false
	}
	var ownerGUID, ownerGroup uint64
	if victim.TapPlayerGUID != 0 {
		if tap := s.findSessionByGUID(victim.TapPlayerGUID); tap != nil && tap.player != nil {
			ownerGUID, ownerGroup = victim.TapPlayerGUID, victim.TapGroupID
		}
	}
	if ownerGUID == 0 && killer != nil && killer.OwnerGUID != 0 {
		if own := s.findSessionByGUID(killer.OwnerGUID); own != nil && own.player != nil {
			ownerGUID, ownerGroup = own.playerGUID, own.groupID
		}
	}
	if !damageReqMet || ownerGUID == 0 {
		s.motionMu.Lock()
		victim.TapPlayerGUID, victim.TapGroupID = 0, 0
		victim.DynamicFlags &^= unitDynFlagTapped | unitDynFlagLootable
		flags := victim.DynamicFlags
		s.motionMu.Unlock()
		s.broadcastCreatureValuesUpdateInInstance(victim.Map, victim.InstanceID, targetGUID, map[int]uint32{unitFieldDynamicFlags: flags})
		s.lootMu.Lock()
		if s.creatureLootOwners == nil {
			s.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
		}
		denied := lootOwnerState{}
		s.creatureLootOwners[lootObjectKey{MapID: victim.Map, InstanceID: victim.InstanceID, GUID: targetGUID}] = denied
		s.creatureLootOwners[lootObjectKey{MapID: victim.Map, InstanceID: victim.InstanceID, GUID: standardGUID}] = denied
		s.lootMu.Unlock()
		return
	}
	s.lootMu.Lock()
	if s.creatureLootOwners == nil {
		s.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
	}
	owner := lootOwnerState{PlayerGUID: ownerGUID, GroupID: ownerGroup}
	s.creatureLootOwners[lootObjectKey{MapID: victim.Map, InstanceID: victim.InstanceID, GUID: targetGUID}] = owner
	s.creatureLootOwners[lootObjectKey{MapID: victim.Map, InstanceID: victim.InstanceID, GUID: standardGUID}] = owner
	s.lootMu.Unlock()
}

// grantCreatureKillReward is the Unit::Kill reward leg (Unit.cpp:11199-11267)
// for the no-funnel death chains. The block is NOT player-killer-gated:
// `player` starts as the killer's charmer/owner player
// (attacker->GetCharmerOrOwnerPlayerOrPlayerItself, Object.cpp:2226-2232)
// and is overwritten by the corpse's loot recipient when one exists, so a
// wild creature's killing blow still rewards an online tapper, and a
// player-owned killer still rewards its online owner. A wild killer with
// no online tapper or owner resolves to nil and rewards nothing. The
// gates are the funnel's: the damage requirement
// (IsDamageEnoughForLootingAndReward) and the player-owned-pet-victim
// exploit arm (Unit.cpp:11199-11204) — the latter also suppresses the
// PARTYKILLLOG, which the funnel never needs to gate because pet victims
// never reach it. The group-looter election stays lazy at loot-open
// (loot.go), as in the funnel; the off-map recipient group-member
// fallback (Unit.cpp:11182-11195) is not modeled on this path (the
// funnel resolves it; the loot leg above likewise skips it).
// Quest kill credit rides the same RewardPlayerAndGroupAtKill call
// (KillRewarder::_RewardKillCredit, KillRewarder.cpp:186-195) via the
// funnel's grantCreatureKillQuestCredit twin, after the XP arm; the
// instance-bind leg is NOT folded in here — Unit.cpp:11404-11425 runs
// outside the reward gate (no damage/pet-victim check), so it gets its
// own helper and call site below.
// Placed after recordCreatureKillLoot at each site: the loot leg already
// resolved the same owner, and on the denial path the damage gate below
// returns before the cleared tap can fall back to the killer's owner.
func (s *Server) grantCreatureKillReward(ctx context.Context, victim, killer *creatureMotion) {
	if s == nil || victim == nil {
		return
	}
	if victim.FlagsExtra&creatureFlagExtraNoPlayerDamageReq == 0 && victim.PlayerDamageReq != 0 {
		return
	}
	if petVictimRewardExploit(victim) {
		return
	}
	var player *session
	if victim.TapPlayerGUID != 0 {
		player = s.findSessionByGUID(victim.TapPlayerGUID)
	}
	if player == nil && killer != nil && killer.OwnerGUID != 0 {
		player = s.findSessionByGUID(killer.OwnerGUID)
	}
	if player == nil || player.player == nil {
		return
	}
	killLog := protocol.NewBuffer(16)
	killLog.WriteU64(player.playerGUID)
	killLog.WriteU64(victim.GUID)
	if player.groupID != 0 {
		s.broadcastToGroup(player.groupID, uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes())
	} else {
		_ = player.write(uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes(), true)
		noLooter := protocol.NewBuffer(10)
		noLooter.WriteU64(victim.GUID)
		noLooter.WriteU8(0)
		noLooter.WriteU8(0)
		_ = player.write(uint16(protocol.OpcodeSMSG_LOOT_LIST), noLooter.Bytes(), true)
		s.broadcastToVisibleSetFromSession(player, uint16(protocol.OpcodeSMSG_LOOT_LIST), noLooter.Bytes())
	}
	creatureEntry := uint32((victim.GUID >> 24) & 0xFFFFFF)
	mobLevel := uint32(victim.Level)
	if mobLevel == 0 && s.WorldStore != nil && s.WorldStore.DB != nil {
		var fallbackLevel int64
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(maxlevel, 0), minlevel, 1) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&fallbackLevel)
		if fallbackLevel > 0 {
			mobLevel = uint32(fallbackLevel)
		}
	}
	if mobLevel == 0 {
		mobLevel = 1
	}
	player.rewardCreatureKillXP(ctx, combatTarget{GUID: victim.GUID, Map: victim.Map, InstanceID: victim.InstanceID, X: victim.X, Y: victim.Y, Z: victim.Z, CombatReach: victim.CombatReach}, creatureEntry, mobLevel)
	var creatureType uint32
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&creatureType)
	}
	player.grantCreatureKillQuestCredit(ctx, creatureEntry, creatureType, combatTarget{GUID: victim.GUID, Map: victim.Map, InstanceID: victim.InstanceID, X: victim.X, Y: victim.Y, Z: victim.Z, CombatReach: victim.CombatReach})
}

// bindInstanceOnNoFunnelKill is the Unit::Kill dungeon instance-binding
// leg (Unit.cpp:11404-11425) for the no-funnel death chains, kept separate
// from grantCreatureKillReward because C++ runs it outside the reward
// block: no damage-requirement or pet-victim gate, only a
// player-attributed kill of an INSTANCE_BIND-flagged creature in a raid
// or heroic dungeon. Attribution is the ATTACKER's charmer/owner player
// (attacker->GetCharmerOrOwnerPlayerOrPlayerItself, or attacker == victim
// for a suicide), NOT the reward player — a wild killer with an online
// tapper still binds nothing, and an owner-gone killer binds nothing
// (C++'s offline-owner bind is a @todo there, unimplemented here too).
// Callers place it after grantCreatureKillReward: C++ runs the bind block
// after JustDied (Unit.cpp:11391 vs :11404) and the reward block precedes
// it. The non-raid/non-heroic arm only extends the save's reset time,
// which Go's read-only resettime model does not schedule (as in
// maybePermBindInstance, the funnel twin whose dungeon/flag/difficulty
// checks this mirrors).
func (s *Server) bindInstanceOnNoFunnelKill(ctx context.Context, victim, killer *creatureMotion) {
	if s == nil || victim == nil || killer == nil || victim.InstanceID == 0 {
		return
	}
	if killer.GUID != victim.GUID {
		attackerPlayer := s.findSessionByGUID(killer.OwnerGUID)
		if attackerPlayer == nil {
			attackerPlayer = s.findSessionByGUID(killer.CharmerGUID)
		}
		if attackerPlayer == nil {
			return
		}
	}
	if s.Data == nil {
		return
	}
	mapEntry, found, mapErr := s.Data.Map(victim.Map)
	if mapErr != nil || !found || !mapEntry.IsDungeon() {
		return
	}
	if s.CharactersStore == nil || s.CharactersStore.DB == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var difficulty uint32
	if err := s.CharactersStore.DB.QueryRowContext(ctx, "SELECT difficulty FROM instance WHERE id = ?", victim.InstanceID).Scan(&difficulty); err != nil {
		return
	}
	creatureEntry := uint32((victim.GUID >> 24) & 0xFFFFFF)
	var flagsExtra uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT flags_extra FROM creature_template WHERE entry = ?", creatureEntry).Scan(&flagsExtra); err != nil {
		return
	}
	if !(mapEntry.IsRaid() || difficulty == 1) {
		return
	}
	if flagsExtra&0x1 == 0 {
		return
	}
	s.permBindAllPlayers(ctx, victim.Map, victim.InstanceID, difficulty)
}

// creditNoFunnelKillingBlow is the Unit::Kill killing-blow achievement
// leg (Unit.cpp:11293-11297) for the no-funnel death chains:
// UpdateAchievementCriteria(ACHIEVEMENT_CRITERIA_TYPE_GET_KILLING_BLOWS)
// fires on every kill for the attacker's charmer/owner player
// (attacker->GetCharmerOrOwnerPlayerOrPlayerItself, Object.cpp:2226-2232),
// for creature victims as well as player victims. Unlike the reward leg
// the victim's tapper plays no part, and unlike the bind leg there is no
// attacker == victim suicide arm: a wild killer credits nobody, and an
// owner-gone killer credits nobody (C++ ObjectAccessor::GetPlayer returns
// nil offline). Resolution is C++-exact (Unit.h:1170: IsCharmed ?
// GetCharmerGUID() : GetOwnerGUID()); the victim is a creature motion,
// so the session method takes nil, the funnel's convention (kill.go:975).
// C++ runs the leg before setDeathState so criteria_data aura rules can
// still read the victim's auras; Go's credit reads no victim state, and
// the funnel itself credits after its death-state clears, so the tail
// placement after bindInstanceOnNoFunnelKill is behavior-identical.
func (s *Server) creditNoFunnelKillingBlow(killer *creatureMotion) {
	if s == nil || killer == nil {
		return
	}
	guid := killer.OwnerGUID
	if killer.Charmed {
		guid = killer.CharmerGUID
	}
	player := s.findSessionByGUID(guid)
	if player == nil || player.player == nil {
		return
	}
	player.creditKillingBlowCriteria(nil)
}

// handleNoFunnelBattlegroundKill is the Unit::Kill battleground tail
// (Unit.cpp:11451+) for the no-funnel death chains: player &&
// InBattleground -> bg->HandleKillUnit(creature victim, player). The
// funnel already runs this tail via its map dispatch (AV 30, SA 607,
// IC 628); no no-funnel chain did. Attribution is the same Kill-level
// player as creditNoFunnelKillingBlow (attacker->
// GetCharmerOrOwnerPlayerOrPlayerItself, Unit.h:1170: IsCharmed ?
// CharmerGUID : OwnerGUID) - a wild killer resolves to no session and
// an owner-gone killer likewise, C++-correct. Only AV, IC, and SA
// override HandleKillUnit in C++ (Battleground.h:428 base is empty;
// WSG, AB, and EOTS have no override), so the dispatch mirrors the
// funnel's three maps and the per-BG handlers re-gate on the session
// map. Both dispatch sites gate on bgData.InstanceID != 0, the direct
// InBattleground mirror (Player.h:1906: bgInstanceID != 0). The queue
// check (sessionInBattlegroundType, Status InProgress) is NOT used:
// C++'s GetBattleground() nil arm reduces to GetBattlegroundId() == 0
// (Player.cpp: GetBattleground), i.e. the same instance id, and queue
// status is player queue bookkeeping, not the BG instance's status
// (AV/IC gate on that separately via Winner; SA has no status gate in
// C++). Map presence alone would fire for a player standing on a BG
// map with no BG instance (GM teleport / post-leave), where C++ fires
// nothing; the manager-lookup-miss half of GetBattleground() has no Go
// equivalent (per-map state is getOrCreate), recorded as residual.
func (s *Server) handleNoFunnelBattlegroundKill(victim, killer *creatureMotion) {
	if s == nil || victim == nil || killer == nil {
		return
	}
	guid := killer.OwnerGUID
	if killer.Charmed {
		guid = killer.CharmerGUID
	}
	player := s.findSessionByGUID(guid)
	if player == nil || player.player == nil {
		return
	}
	if player.bgData.InstanceID == 0 {
		return
	}
	// Independent ifs, not a switch: C++ dispatches on the killer's
	// battleground, and a slot holder's victim entry is BG-specific,
	// so each handler's own entry switch makes cross-firing inert.
	if player.player.Map == AVMapID || player.hasActiveBGMap(AVMapID) {
		s.handleAVCreatureKilled(player, victim.Entry)
	}
	if player.player.Map == SAMapID || player.hasActiveBGMap(SAMapID) {
		s.handleSACreatureKilled(player, victim.Entry)
	}
	if player.player.Map == ICMapID || player.hasActiveBGMap(ICMapID) {
		s.handleICCreatureKilled(player, victim.Entry)
	}
}

// clearCreatureDeathState is the Unit::setDeathState (Unit.cpp:8901-8911)
// leg for the no-funnel death chains: setDeathState runs CombatStop,
// which clears the visual target (AttackStop -> Creature::SetTarget,
// Unit.cpp:5774/Creature.cpp:2094) and the combo-point holders
// (ClearComboPointHolders), and the AttackStop reset (Unit.cpp:5783)
// drops the once-per-engagement assistance latch with its pending
// delayed assist — the funnel's kill.go:699-704 and :776-779 twins.
// C++ runs setDeathState ahead of KilledUnit/JustDied (Unit.cpp:11320
// vs :11324-11387), so callers place this after the threat-victim
// drop and before the event-3/4 hooks, matching the funnel's
// pre-hook visual/combo position.
// creatureDeathFallLeg is the falling leg of Creature::setDeathState
// (Creature.cpp:2108-2111): needsFalling is (IsFlying() || IsHovering())
// && !IsUnderWater(); SetHover(false, false) and
// SetDisableGravity(false, false) run unconditionally, and a creature
// that needs falling gets MotionMaster::MoveFall. IsFlying is the
// FLYING | DISABLE_GRAVITY movement bits (Unit.h:1644) — FLYING the
// moving-fly bit, not CAN_FLY — read from the acked/raw words plus
// the gravity latch, and IsUnderWater is the all-liquids Unit version
// (Unit.cpp:3281-3284). The helper owns the hover/gravity clears: callers
// must not clear them first, or the broadcasts below never fire. A
// grounded flyer needs no fall — the launch gates on a drop of 0.1yd or
// more (MotionMaster.cpp:934-936) — and an underwater death sinks in
// place. The fall launches with allowDead: kill funnels run at Health 0.
// Callers must not hold motionMu.
func (s *Server) creatureDeathFallLeg(dead *creatureMotion) {
	if s == nil || dead == nil {
		return
	}
	s.motionMu.Lock()
	wasFlying := dead.GravityDisabled || dead.MoveFlagsRaw&movementFlying != 0 ||
		dead.MovementInfoSet && dead.MovementInfo.Flags&movementFlying != 0
	wasHovering := dead.Hovering
	wasGravityDisabled := dead.GravityDisabled
	mapID, instanceID, guid := dead.Map, dead.InstanceID, dead.GUID
	x, y, z, phase := dead.X, dead.Y, dead.Z, dead.PhaseMask
	dead.Hovering = false
	dead.GravityDisabled = false
	syncCreatureMovementInfoFlag(dead, movementHover, false)
	syncCreatureMovementInfoFlag(dead, movementDisableGravity, false)
	s.motionMu.Unlock()
	if wasHovering || wasGravityDisabled {
		// Creature::SetHover/SetDisableGravity fold the animation
		// tier even on the death path (Creature.cpp:3030-3037,
		// :3110-3117); the hover Z fold stays skipped (isDying).
		s.creatureFoldAnimationTier(dead)
	}
	if wasHovering {
		s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_HOVER, phase)
	}
	if wasGravityDisabled {
		s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_ENABLE, phase)
	}
	if !wasFlying && !wasHovering {
		return
	}
	if s.mapUnitIsUnderWater(mapID, x, y, z) {
		return
	}
	ground, groundOK := s.mapHeight(mapID, x, y, z, true, terrainMaxFallSearch)
	if !groundOK {
		return
	}
	s.launchCreatureFallSplineAllowDead(dead, x, y, ground, 0, true)
}

// applyHunterPetCorpseArm is Pet::setDeathState's CORPSE arm
// (Pet.cpp:566-588) for hunter pets: non-skinnable corpse, one
// happiness level lost (unsigned-clamped) unless battleground/arena,
// combo reactives cleared (Unit.cpp:8927). No-op for non-hunter-pets.
func (s *Server) applyHunterPetCorpseArm(motion *creatureMotion) {
	if s == nil || motion == nil || motion.PetID == 0 || motion.OwnerGUID == 0 || motion.PetType != petTypeHunter {
		return
	}
	bgOrArena := false
	if s.Data != nil {
		if mapInfo, found, err := s.Data.Map(motion.Map); err == nil && found {
			bgOrArena = mapInfo.IsBattleground() || mapInfo.IsBattleArena()
		}
	}
	s.motionMu.Lock()
	motion.DynamicFlags = 0
	motion.UnitFlags &^= unitFlagSkinnable
	if !bgOrArena {
		if motion.Powers[4] > petHappinessLevelSize {
			motion.Powers[4] -= petHappinessLevelSize
		} else {
			motion.Powers[4] = 0
		}
		motion.Happiness = motion.Powers[4]
	}
	happiness, unitFlags := motion.Powers[4], motion.UnitFlags
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{
		unitFieldPower1 + 4:   happiness,
		unitFieldFlags:        unitFlags,
		unitFieldDynamicFlags: 0,
	})
	s.clearHunterPetReactives(motion)
}

// stampCreatureCorpseFields is the Unit::setDeathState JUST_DIED
// field arm (Unit.cpp:8950-8953) for the combat kill funnels:
// DeathState CORPSE (Creature::setDeathState promotes), current
// power zeroed, emote state zeroed — with the values broadcast.
func (s *Server) stampCreatureCorpseFields(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.DeathState = creatureDeathCorpse
	values := map[int]uint32{unitFieldNPCEmoteState: 0}
	if motion.PowerType < uint32(len(motion.Powers)) {
		motion.Powers[motion.PowerType] = 0
		values[unitFieldPower1+int(motion.PowerType)] = 0
	}
	motion.EmoteState = 0
	motion.EmoteStateKnown = true
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, values)
}

func (s *Server) clearCreatureDeathState(dead *creatureMotion) {
	if s == nil || dead == nil {
		return
	}
	// Creature::setDeathState JUST_DIED (Creature.cpp:2108-2111): a
	// flying or hovering creature that dies out of water falls to the
	// ground (MoveFall), after clearing hover and gravity-disable. The
	// fall precedes Unit::setDeathState (and its ExitVehicle leg), so it
	// runs first here; the helper below owns the flag clears and the
	// fall launch.
	s.creatureDeathFallLeg(dead)
	// Unit::setDeathState (Unit.cpp:8915): ExitVehicle — a dying
	// passenger leaves its base's kit (Vehicle::RemovePassenger,
	// Vehicle.cpp:498-543). The funnel's aura strip only ejects the
	// dying base's passengers (clearCreatureAurasOnDeath); a creature
	// passenger has no ride aura in Go, so without this leg its seat
	// stayed listed on the base after death. All callers run after the
	// motion lock is released, matching the helper's lock order.
	if dead.VehicleGUID != 0 {
		s.removeCreatureVehicleSeat(context.Background(), dead.Map, dead.InstanceID, dead.GUID, dead.VehicleGUID)
	}
	// Unit::setDeathState (Unit.cpp:8919-8920): UnsummonAllTotems +
	// RemoveAllControlled, after ExitVehicle and ahead of the
	// JustDied hooks the callers fire next — the no-owner arm of
	// the onCreatureKilled sweep (the funnels are exclusive, so no
	// kill sweeps twice; a boss JustDied DespawnAll over
	// already-released summons is a no-op overlap).
	s.sweepDepartingCreatureControlled(context.Background(), dead.Map, dead.InstanceID, dead.GUID)
	s.clearCreatureVisualTarget(dead)
	s.clearComboPointHoldersInScope(dead.GUID, dead.Map, dead.InstanceID)
	// Creature::setDeathState(JUST_DIED) (Creature.cpp:2100):
	// setActive(false) — a dead boss leaves m_activeNonPlayers and
	// stops updating player-free.
	dead.Active = false
	// Unit::setDeathState (Unit.cpp:8909-8911) interrupts a non-melee
	// cast in flight; the cancel packets broadcast like every other
	// InterruptNonMeleeSpells clear, ahead of the JustDied hooks the
	// callers fire next (C++ order: setDeathState at :11320, hooks
	// at :11324+).
	s.interruptCreatureCastsOnRemove(dead)
	dead.AlreadyCallAssistance = false
	// Creature::setDeathState (Creature.cpp:2102) clears the
	// searched-assistance flag with the engagement.
	dead.AlreadySearchedAssistance = false
	dead.AssistAt = time.Time{}
	dead.AssistVictim = 0
	dead.Assistants = nil
	dead.AssistQueue = nil
	// Unit::setDeathState (Unit.cpp:8956): the JUST_DIED arm calls
	// zoneScript->OnUnitDeath — the instance fire, ahead of the
	// JustDied hooks the callers fire next. Every clearCreatureDeathState
	// caller skips onCreatureKilled, so this is the no-owner arm of the
	// single fire (the owner arm fires in onCreatureKilled).
	// Unit::setDeathState JUST_DIED (Unit.cpp:8927): ClearAllReactives
	// for every unit — the no-owner arm; onCreatureKilled carries the
	// owner arm, applyCreatureDeathState the scripted one. Idempotent
	// with the hunter-pet corpse arm below.
	s.clearCreatureAllReactives(dead)
	s.triggerInstanceUnitDeath(context.Background(), dead)
	// BattlefieldWG::OnUnitDeath rides the same setDeathState zone-script
	// fire (BattlefieldWG.cpp:999-1005).
	s.onWGUnitDeath(dead)
	s.stampCreatureCorpseFields(dead)
	s.applyHunterPetCorpseArm(dead)
}

// firePVPKillHook fires Eluna PLAYER_EVENT_ON_KILL_PLAYER (6):
// Eluna::OnPVPKill (PlayerHooks.cpp:155-161), (event, killer, killed), void
// (CallAllFunctions). Unit::Kill tail (Unit.cpp:11466-11480): attacker and
// victim are both players. No victim != attacker guard in C++.
func (s *Server) firePVPKillHook(ctx context.Context, killer, victim *session) {
	if s == nil || killer == nil || victim == nil {
		return
	}
	killer.triggerPlayerEvent(ctx, scripting.PlayerEventKillPlayer, killer.luaPlayer(), victim.luaPlayer())
}

// fireCreatureKillHook fires Eluna PLAYER_EVENT_ON_KILL_CREATURE (7):
// Eluna::OnCreatureKill (PlayerHooks.cpp:163-169), (event, killer, killed),
// void (CallAllFunctions). Unit::Kill tail: attacker is a player, victim a
// creature. Pet/wild-creature attackers fire nothing in C++
// (attacker->ToPlayer() is nil), so only direct-player-attacker sites call this.
func (s *Server) fireCreatureKillHook(ctx context.Context, killer *session, victim *creatureMotion) {
	if s == nil || killer == nil || victim == nil {
		return
	}
	killer.triggerPlayerEvent(ctx, scripting.PlayerEventKillCreature, killer.luaPlayer(), s.luaMotionCreature(victim))
}

// fireKilledByCreatureHook fires Eluna PLAYER_EVENT_ON_KILLED_BY_CREATURE (8):
// Eluna::OnPlayerKilledByCreature (PlayerHooks.cpp:171-177),
// (event, killer, killed), void (CallAllFunctions). Unit::Kill tail: attacker
// is a creature, victim a player. For pet kills C++ pushes the pet itself
// (attacker->ToCreature()), not the owner.
func (s *Server) fireKilledByCreatureHook(ctx context.Context, killer *creatureMotion, victim *session) {
	if s == nil || killer == nil || victim == nil {
		return
	}
	victim.triggerPlayerEvent(ctx, scripting.PlayerEventKilledByCreature, s.luaMotionCreature(killer), victim.luaPlayer())
}

// fireGiveXPHook fires Eluna PLAYER_EVENT_ON_GIVE_XP (12): Eluna::OnGiveXP
// (PlayerHooks.cpp:228-252), (event, player, amount, victim), where each
// handler's numeric return rewrites amount for the next handler
// (ReplaceArgument). Player::GiveXP (Player.cpp:2658) fires it after the
// dead/no-XP-gain/loot-recipient guards, before the max-level early return
// and before the AutoBalance/xp_boost PlayerScript hooks, so the Go call
// sits in grantXPWithVictimGroup right after those guards. The victim is the kill target
// creature object, or nil for quest/exploration XP (C++ pushes a nil Unit).
func (s *session) fireGiveXPHook(ctx context.Context, amount uint32, victimGUID uint64) uint32 {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return amount
	}
	var victim any
	if victimGUID != 0 && s.player != nil {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, victimGUID); motion != nil {
			victim = s.server.luaMotionCreature(motion)
		} else {
			victim = s.server.findPlayer(victimGUID)
		}
	}
	args := []any{scripting.PlayerEventGiveXP, s.luaPlayer(), amount, victim}
	_, err := s.server.Features.Scripts.TriggerPlayerEventUpdated(ctx, scripting.PlayerEventGiveXP, args, func(returns []any) {
		if len(returns) == 0 {
			return
		}
		if n, ok := returns[0].(float64); ok {
			if n < 0 {
				amount = 0
			} else {
				amount = uint32(int64(n))
			}
			args[2] = amount
		}
	})
	if err != nil {
		s.debug("lua give-xp hook failed", "account", s.accountName, "error", err)
	}
	return amount
}

// fireLevelChangedHook fires Eluna PLAYER_EVENT_ON_LEVEL_CHANGE (13):
// Eluna::OnLevelChanged (PlayerHooks.cpp:179-185), (event, player, oldLevel),
// void (CallAllFunctions). Player::GiveLevel (Player.cpp:2787) fires it once
// per level gained, after the level-up processing; the GM .character level
// path goes through GiveLevel for online targets (cs_character.cpp), so it
// fires from the Go level-up loop and handleCharacterLevel alike.
func (s *session) fireLevelChangedHook(ctx context.Context, oldLevel uint8) {
	if s == nil {
		return
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLevelChange, s.luaPlayer(), oldLevel)
}

// grantXP applies XP with repeated level-ups and updates the client fields.
func (s *session) grantXP(ctx context.Context, amount uint32) {
	s.grantXPWithVictim(ctx, amount, 0)
}

// grantXPWithVictim applies XP with combat log SMSG_LOG_XPGAIN, repeated level-ups, and client field updates.
func (s *session) grantXPWithVictim(ctx context.Context, amount uint32, victimGUID uint64) {
	if s == nil {
		return
	}
	s.grantXPWithVictimGroup(ctx, amount, victimGUID, s.groupID != 0)
}

func (s *session) grantXPWithVictimGroup(ctx context.Context, amount uint32, victimGUID uint64, grouped bool) {
	if s.player == nil || amount == 0 {
		return
	}
	// Player::GiveXP (Player.cpp:2642-2656): the dead, NO_XP_GAIN and
	// loot-recipient guards run before OnGivePlayerXP, so a gated grant
	// fires no hook below. The dead arm excepts battleground members
	// (GetBattlegroundId, Player.h:1908); the group path already zeroes
	// dead shares upstream (KillRewarder::_RewardXP IsAlive arm), so the
	// exception only bites solo and non-kill grants. The loot arm is
	// creature-only (TYPEID_UNIT) and reads the tap model
	// (Creature::hasLootRecipient, Creature.h:218); an unresolvable victim
	// fails open — C++ always holds the victim object at GiveXP time, so
	// a missing motion is a Go-model gap, not a no-recipient arm.
	if s.isDeadOrGhost() && s.bgData.InstanceID == 0 {
		return
	}
	if s.player.PlayerFlags&playerFlagNoXPGain != 0 {
		return
	}
	if victimGUID != 0 {
		if motion := s.findCreatureMotion(victimGUID); motion != nil && motion.TapPlayerGUID == 0 && motion.TapGroupID == 0 {
			return
		}
	}
	// Eluna::OnGiveXP (PlayerHooks.cpp:228): fires before the PlayerScript
	// hooks below; a numeric handler return rewrites the amount.
	amount = s.fireGiveXPHook(ctx, amount, victimGUID)
	if amount == 0 {
		return
	}
	// AutoBalance_PlayerScript::OnGiveXP (AutoBalance.cpp): dungeon kill XP
	// scales by current/max instance players. The C++ arm is not gated on
	// AutoBalance.enable, only on victim && DungeonScaleDownXP.
	if victimGUID != 0 && s.server.Config.AutoBalance.DungeonScaleDownXP {
		amount = s.server.autoBalanceScaleDungeonXP(ctx, s, amount)
		if amount == 0 {
			return
		}
	}
	// xp_boost_PlayerScript::OnGiveXP (boosted_xp.cpp:40-46): when the
	// XP.Boost.Daymask bit for today's weekday is set (1 = Sunday, matching
	// tm_wday), the XP amount is multiplied by XP.Boost.Rate with the C++
	// uint32 *= float truncation. Fires after the AutoBalance hook: the
	// CMake script-module glob orders Custom before World, so the Custom
	// module's OnGiveXP runs first in FOREACH_SCRIPT order.
	if daymask := s.server.Config.XPBoostDaymask; daymask != 0 && xpBoostActiveToday(daymask) {
		amount = uint32(float64(amount) * s.server.Config.XPBoostRate)
		if amount == 0 {
			return
		}
	}
	petXP := amount
	if grouped {
		petXP /= 2
	}
	grantPetXP := func() {
		if victimGUID != 0 {
			s.giveHunterPetXP(ctx, petXP)
		}
	}
	maxPlayerLevel := uint8(s.server.Config.MaxPlayerLevel)
	if s.player.Level >= maxPlayerLevel {
		grantPetXP()
		return
	}
	// Player::GiveXP (Player.cpp:2665-2673): a recruit-a-friend link triples
	// the grant (bonus_xp = 2 * xp, kill and non-kill XP alike); RaF does
	// NOT stack with rested experience — the rested arm (which also drains
	// the rest bonus) only runs without the link.
	recruitAFriend := s.getsRecruitAFriendBonus(true)
	bonusXP := uint32(0)
	if victimGUID != 0 {
		if recruitAFriend {
			bonusXP = 2 * amount
		} else {
			if s.player.RestBonus > 0 {
				bonusXP = uint32(s.player.RestBonus)
				if bonusXP > amount {
					bonusXP = amount
				}
			}
			s.setRestBonus(s.player, s.player.RestBonus-float32(bonusXP), nextLevelXPFor(s.server, ctx, s.player.Level))
		}
	} else if recruitAFriend {
		bonusXP = 2 * amount
	}
	totalXP := amount + bonusXP

	// SMSG_LOG_XPGAIN (0x1D0): victimGUID (8), totalXP (4), type (1), [baseXP (4), groupRate (4)], rafBonus (1)
	xpLog := protocol.NewBuffer(22)
	xpLog.WriteU64(victimGUID)
	xpLog.WriteU32(totalXP)
	if victimGUID != 0 {
		xpLog.WriteU8(0)       // 0 = kill XP
		xpLog.WriteU32(amount) // base XP
		xpLog.WriteF32(1.0)    // group rate
	} else {
		xpLog.WriteU8(1) // 1 = non-kill XP (quest, exploration)
	}
	// Player::SendLogXPGain (Player.cpp:2637): the RaF flag tells the
	// client the grant already includes the recruit-a-friend bonus.
	if recruitAFriend {
		xpLog.WriteU8(1)
	} else {
		xpLog.WriteU8(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_LOG_XPGAIN), xpLog.Bytes(), true)

	s.player.XP += totalXP
	for s.player.Level < maxPlayerLevel {
		needed := s.server.xpForLevel(ctx, uint32(s.player.Level))
		if needed == 0 || s.player.XP < needed {
			break
		}
		s.player.XP -= needed
		s.applyLevelUp(ctx, s.player.MaxHealth, s.player.MaxPowers[0])
	}
	s.sendPlayerUpdate()
	grantPetXP()
}

// spawnGroupCompatModeFor resolves Creature::m_respawnCompatibilityMode
// (Creature.cpp:1705): the spawn's group carries SPAWNGROUP_FLAG_
// COMPATIBILITY_MODE (SpawnData.h:50). Unlisted spawns are group 0 (no
// compat flag); a load failure fails open to non-compat, matching the
// spawn-group cache's degrade path.
func (s *Server) spawnGroupCompatModeFor(ctx context.Context, spawnType uint8, spawnID, mapID, instanceID uint32) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	_, tmpl, _ := s.spawnGroupOfMember(ctx, s.WorldStore.DB, spawnType, spawnID, mapID, instanceID)
	return tmpl != nil && tmpl.Flags&spawnGroupFlagCompat != 0
}

// dynamicRespawnScalingDelay is the arithmetic core of Map::
// ApplyDynamicModeRespawnScaling (Map.cpp:3333-3361): the delay scales
// down by rate/playerCount, floored at the configured minimum, and only
// when there is actually someone to scale for. A zero count, a factor at
// or above 1, or a delay already at/below the minimum all leave the delay
// untouched, in C++ order.
func dynamicRespawnScalingDelay(delay uint32, rate float64, minimum uint32, playerCount uint32) uint32 {
	if playerCount == 0 {
		return delay
	}
	adjustFactor := rate / float64(playerCount)
	if adjustFactor >= 1.0 {
		return delay
	}
	if delay <= minimum {
		return delay
	}
	scaled := uint32(math.Ceil(float64(delay) * adjustFactor))
	if scaled < minimum {
		return minimum
	}
	return scaled
}

// dynamicModeRespawnDelay mirrors Map::ApplyDynamicModeRespawnScaling
// (Map.cpp:3333-3361): it runs only when Respawn.DynamicMode is 1
// (World.cpp:1319, default 0), never on battleground or arena maps, and
// only for spawns whose group carries SPAWNGROUP_FLAG_DYNAMIC_SPAWN_RATE.
// The zone player count is the live session count on this (map, instance,
// zone) — the Go twin of Map::_zonePlayerCountMap (Map.cpp:752-766,
// maintained on every player zone change); the object's zone is its live
// m_zoneId (Object.cpp:1097-1100), so callers pass the current position,
// not the spawn position, and zone 0 counts like any other zone
// (Map.cpp:764 increments unconditionally). The rate/minimum pair is per
// spawn type (Map.cpp:3340-3347): creature keys for creatures, gameobject
// keys for gameobjects. The count runs only on the flagged+enabled path,
// so the default-off mode costs nothing per kill.
func (s *Server) dynamicModeRespawnDelay(ctx context.Context, spawnType uint8, mapID, instanceID, spawnID uint32, x, y, z float32, delay uint32) uint32 {
	if s == nil || s.Config.RespawnDynamicMode != 1 || isBattlegroundMap(mapID) {
		return delay
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return delay
	}
	_, tmpl, _ := s.spawnGroupOfMember(ctx, s.WorldStore.DB, spawnType, spawnID, mapID, instanceID)
	if tmpl == nil || tmpl.Flags&spawnGroupFlagDynamicSpawnRate == 0 {
		return delay
	}
	zoneID, _ := s.zoneAndAreaID(mapID, x, y, z, 0)
	var playerCount uint32
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID && sess.player.Zone == zoneID {
			playerCount++
		}
	}
	s.sessionsMu.RUnlock()
	rate, minimum := s.Config.RespawnDynamicRateCreature, uint32(s.Config.RespawnDynamicMinimumCreature)
	if spawnType == spawnTypeGameObject {
		rate, minimum = s.Config.RespawnDynamicRateGameObject, uint32(s.Config.RespawnDynamicMinimumGameObject)
	}
	return dynamicRespawnScalingDelay(delay, rate, minimum, playerCount)
}

// scheduleCreatureRespawn stores spawn health to restore after
// creature.spawntimesecs like Map::AddToActiveMap respawn handling.
func (s *Server) scheduleCreatureRespawn(ctx context.Context, guid, health uint32, now time.Time) {
	if guid == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var rawSeconds int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(spawntimesecs, 0) FROM creature WHERE guid = ?", guid).Scan(&rawSeconds); err != nil || rawSeconds < 0 {
		rawSeconds = 0
	}
	var entry, mapID int64
	var x, y, z float64
	_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT id, map, position_x, position_y, position_z FROM creature WHERE guid = ?", guid).Scan(&entry, &mapID, &x, &y, &z)
	// The dying motion carries the live instance and position the
	// dynamic-respawn scaling reads (Map::_zonePlayerCountMap is
	// per-Map-instance, Map.cpp:752-766; the zone is the live m_zoneId).
	// This path's callers pass only the DB guid, so resolve the motion
	// across instances of the spawn map, preferring the base map; the
	// respawn record itself stays base-map keyed below.
	motion := s.findCreatureMotionAnyInstance(uint32(mapID), creatureWorldGUID(guid, uint32(entry)))
	instanceID := uint32(0)
	liveX, liveY, liveZ := float32(x), float32(y), float32(z)
	if motion != nil {
		s.motionMu.Lock()
		instanceID = motion.InstanceID
		liveX, liveY, liveZ = motion.X, motion.Y, motion.Z
		s.motionMu.Unlock()
	}
	// SetRespawnDelay override: setDeathState reads the live m_respawnDelay
	// field, not the DB row, so a scripted override replaces the
	// spawntimesecs value before the dungeon-boss/zero arms below.
	overrideKnown := false
	if motion != nil {
		s.motionMu.Lock()
		if motion.RespawnDelayKnown {
			rawSeconds = int64(motion.RespawnDelaySec)
			overrideKnown = true
		}
		s.motionMu.Unlock()
	}
	// Creature::Create (Creature.cpp:1146-1147) zeroes a dungeon boss's
	// m_respawnDelay on a dungeon map over the DB spawntimesecs; only a
	// SetRespawnDelay override (above) re-arms it.
	if !overrideKnown && s.creatureCreateRespawnDelayZero(ctx, uint32(entry), uint32(mapID)) {
		rawSeconds = 0
	}
	if rawSeconds == 0 && s.autoBalanceIsDungeonBoss(ctx, uint32(entry)) {
		// Creature::setDeathState JUST_DIED (Creature.cpp:2085-2093): a
		// dungeon boss (Creature::IsDungeonBoss, Creature.h:112 — the
		// instance_encounters kill-credit set behind
		// CREATURE_FLAG_EXTRA_DUNGEON_BOSS) with no respawn delay never
		// respawns; the old NULLIF(...,0)->300 default resurrected it
		// after 5 minutes.
		return
	}
	seconds := rawSeconds
	if seconds <= 0 {
		seconds = 300
	}
	// Map::ApplyDynamicModeRespawnScaling (Map.cpp:3333): the scaling
	// runs on the effective delay — after the SetRespawnDelay override
	// above and the 300s default. C++ scales m_respawnDelay, which the
	// override already replaced; a 0 delay scales to itself.
	seconds = int64(s.dynamicModeRespawnDelay(ctx, spawnTypeCreature, uint32(mapID), instanceID, guid, liveX, liveY, liveZ, uint32(seconds)))
	// Creature::RemoveCorpse (Creature.cpp:393/429) is the sole
	// CREATURE_EVENT_ON_CORPSE_REMOVED (26) fire site; it now fires from
	// processCreatureCorpseRemovals at removal time, not here. The
	// Unit::DealDamageNotPlayer arm (Unit.cpp:11376-11381) runs
	// AllLootRemovedFromCorpse at death when the victim's loot is already
	// fully taken (a pickpocketed creature): the stash captured by
	// recordCreatureKillLoot/onCreatureKilled shortens this record's
	// removal to death + corpseDelay * RATE_CORPSE_DECAY_LOOTED, with
	// the respawn push of
	// applyAllLootRemovedFromCorpse.
	corpseDelay := s.creatureCorpseDelaySeconds(ctx, uint32(entry))
	preDeathLooted := false
	if motion != nil {
		s.motionMu.Lock()
		preDeathLooted = motion.PreDeathLooted
		motion.PreDeathLooted = false
		// SMART_ACTION_SET_CORPSE_DELAY (116): the motion override
		// replaces the rank default (Creature.h:93, m_corpseDelay
		// read at Creature.cpp:2068/2080).
		if motion.CorpseDelayOverrideSet {
			corpseDelay = motion.CorpseDelayOverride
		}
		s.motionMu.Unlock()
	}
	// Creature::setDeathState JUST_DIED (Creature.cpp:2077-2093): a
	// compatibility-mode spawn respawns at death + delay + corpse delay;
	// a normal spawn at death + delay. The pre-death-looted push below
	// can only shorten the compat time to corpseRemoveAt + delay, which
	// is still earlier than death + delay + corpseDelay, so the compat
	// time stands — the C++ RemoveCorpse max() arm (Creature.cpp:429).
	compat := s.spawnGroupCompatModeFor(ctx, spawnTypeCreature, guid, uint32(mapID), instanceID)
	corpseRemoveAt := now.Add(time.Duration(corpseDelay) * time.Second)
	respawnAt := now.Add(time.Duration(seconds) * time.Second)
	if compat {
		respawnAt = respawnAt.Add(time.Duration(corpseDelay) * time.Second)
	}
	if preDeathLooted {
		corpseRemoveAt = now.Add(time.Duration(lootedCorpseDecaySeconds(corpseDelay, s.Config.RateCorpseDecayLooted)) * time.Second)
		if pushed := corpseRemoveAt.Add(time.Duration(seconds) * time.Second); pushed.After(respawnAt) {
			respawnAt = pushed
		}
	}
	s.motionMu.Lock()
	if s.creatureRespawns == nil {
		s.creatureRespawns = make(map[uint32]creatureRespawn)
	}
	if existing, ok := s.creatureRespawns[guid]; ok && respawnAt.After(existing.At) {
		// Map::AddRespawnInfo (Map.cpp:3153-3175): a later respawn time
		// never replaces a pending earlier one — the escort-start queue
		// (queueEscortRespawnTime) pins the respawn to start+delay even
		// if the NPC dies first, and the dropped save writes no row.
		// The corpse fields still refresh from this death: the corpse
		// removes at death+corpseDelay and the revive restores health.
		existing.CorpseRemoveAt = corpseRemoveAt
		existing.CorpseRemoved = false
		existing.Health = health
		existing.CorpseDelay = corpseDelay
		existing.RespawnDelay = uint32(seconds)
		s.creatureRespawns[guid] = existing
		s.motionMu.Unlock()
	} else {
		s.creatureRespawns[guid] = creatureRespawn{GUID: guid, At: respawnAt, Health: health, Entry: uint32(entry), Map: uint32(mapID), X: float32(x), Y: float32(y), Z: float32(z), CorpseRemoveAt: corpseRemoveAt, CorpseDelay: corpseDelay, RespawnDelay: uint32(seconds)}
		s.motionMu.Unlock()
		s.saveCreatureRespawnRow(ctx, guid, respawnAt, uint32(mapID), 0)
	}
}

// reseatRespawnedEntry reverts a scripted UpdateEntry transform when the
// creature respawns: C++ Creature::Respawn re-inits from the DB row
// (Creature::LoadCreatureFromDB -> InitEntry(original entry),
// Creature.cpp:2156-2215), so a transform never survives death. The latch
// is cleared so the idle sweep re-affirms DB values again.
func (s *Server) reseatRespawnedEntry(ctx context.Context, motion *creatureMotion, dbEntry uint32) {
	if motion != nil {
		// Respawn re-arms the Unit::Kill once-guard for the new
		// incarnation (see creatureKillClaims); this helper runs on
		// every respawn path, including the GM .respawn arm.
		clearCreatureKillClaim(motion.Map, motion.InstanceID, motion.GUID)
	}
	if s == nil || motion == nil || dbEntry == 0 {
		return
	}
	s.motionMu.Lock()
	overridden := motion.EntryOverride
	s.motionMu.Unlock()
	if !overridden {
		return
	}
	if s.seatCreatureEntry(ctx, motion, dbEntry, true) {
		s.motionMu.Lock()
		motion.EntryOverride = false
		s.motionMu.Unlock()
	}
}

// respawnCreatureRerollLevel mirrors the Creature::Respawn SelectLevel leg
// (Creature.cpp:2181): a respawned creature re-rolls urand(minlevel,
// maxlevel) like the spawn roll (Creature::SelectLevel, :1489-1498, via
// selectCreatureLevel). C++ Respawn calls SelectLevel alone — no
// UpdateLevelDependantStats — so only the level moves; MaxHealth, damage
// and armor stay at the previous incarnation's values. The roll runs after
// reseatRespawnedEntry, matching C++ order (UpdateEntry(original) :2178
// precedes SelectLevel :2181), and LevelKnown latches the roll so the sweep
// does not re-affirm the template maxlevel over it (the motionForLocked
// spawn-roll pattern). Returns the rolled level, 0 without a live motion.
func (s *Server) respawnCreatureRerollLevel(ctx context.Context, motion *creatureMotion) uint32 {
	if s == nil || motion == nil {
		return 0
	}
	s.motionMu.Lock()
	entry, level := motion.Entry, motion.Level
	s.motionMu.Unlock()
	if entry == 0 {
		return level
	}
	st := s.loadCreatureStats(ctx, entry)
	rolled := selectCreatureLevel(st.MinLevel, st.Level)
	s.motionMu.Lock()
	motion.Level = rolled
	motion.LevelKnown = rolled != st.Level
	s.motionMu.Unlock()
	return rolled
}

// resetCreaturePickpocketRestore mirrors the Creature::Respawn
// ResetPickPocketRefillTimer leg (Creature.cpp:2175, Creature.h:213):
// the refill timestamp dies with the old incarnation, so the respawned
// creature can be pickpocketed again at once.
func (s *Server) resetCreaturePickpocketRestore(mapID, instanceID uint32, guid uint64) {
	// Every respawn path runs this helper with the respawn key, so
	// it also re-arms the Unit::Kill once-guard (creatureKillClaims)
	// even when no live motion was reseated.
	clearCreatureKillClaim(mapID, instanceID, guid)
	if s == nil {
		return
	}
	s.lootMu.Lock()
	// The stamp lives under both guid forms (cast target and standard);
	// callers pass either, so delete by spawn counter (low 24 bits) on
	// this map/instance.
	for key := range s.pickpocketLootRestore {
		if key.MapID == mapID && key.InstanceID == instanceID && uint32(key.GUID&0x00FFFFFF) == uint32(guid&0x00FFFFFF) {
			delete(s.pickpocketLootRestore, key)
		}
	}
	s.lootMu.Unlock()
}

func (s *Server) scheduleInstanceCreatureRespawn(ctx context.Context, target combatTarget, health uint32, now time.Time) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || target.InstanceID == 0 {
		return
	}
	guid := uint32(target.GUID & 0x00FFFFFF)
	if guid == 0 {
		return
	}
	entry := uint32(target.GUID>>24) & 0x00FFFFFF
	var rawSeconds int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(spawntimesecs, 0) FROM creature WHERE guid = ?", guid).Scan(&rawSeconds); err != nil || rawSeconds < 0 {
		rawSeconds = 0
	}
	var spawnEntry int64
	var mapID int64
	var x, y, z float64
	_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT id, map, position_x, position_y, position_z FROM creature WHERE guid = ?", guid).Scan(&spawnEntry, &mapID, &x, &y, &z)
	if spawnEntry <= 0 {
		spawnEntry = int64(entry)
	}
	// SetRespawnDelay override, same live-field read as the world path.
	overrideKnown := false
	if m := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); m != nil {
		s.motionMu.Lock()
		if m.RespawnDelayKnown {
			rawSeconds = int64(m.RespawnDelaySec)
			overrideKnown = true
		}
		s.motionMu.Unlock()
	}
	if !overrideKnown && s.creatureCreateRespawnDelayZero(ctx, uint32(spawnEntry), target.Map) {
		rawSeconds = 0
	}
	neverRespawn := rawSeconds == 0 && s.autoBalanceIsDungeonBoss(ctx, uint32(spawnEntry))
	// Creature::setDeathState JUST_DIED (Creature.cpp:2077-2085): a dungeon
	// boss (Creature::IsDungeonBoss, Creature.h:112) with no respawn delay
	// never respawns in the instance; C++ stores
	// numeric_limits<time_t>::max() via SaveRespawnTime (Creature.cpp:2090).
	// Go used to return here with no record and no row, so after a restart
	// the boss streamed alive in the reused instance (instance kills never
	// write curhealth=0, unlike the world path); the record below now
	// carries the far-future time instead.
	seconds := rawSeconds
	if seconds <= 0 {
		seconds = 300
	}
	// Map::ApplyDynamicModeRespawnScaling, same as the world path above.
	seconds = int64(s.dynamicModeRespawnDelay(ctx, spawnTypeCreature, target.Map, target.InstanceID, guid, target.X, target.Y, target.Z, uint32(seconds)))
	// Corpse-removed hook and DealDamage pickpocket arm: same as the
	// world path above (Creature::RemoveCorpse; Unit.cpp:11376-11381).
	corpseDelay := s.creatureCorpseDelaySeconds(ctx, uint32(spawnEntry))
	preDeathLooted := false
	if motion := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
		s.motionMu.Lock()
		preDeathLooted = motion.PreDeathLooted
		motion.PreDeathLooted = false
		// SMART_ACTION_SET_CORPSE_DELAY (116): the motion override
		// replaces the rank default (Creature.h:93, m_corpseDelay
		// read at Creature.cpp:2068/2080).
		if motion.CorpseDelayOverrideSet {
			corpseDelay = motion.CorpseDelayOverride
		}
		s.motionMu.Unlock()
	}
	// Compatibility-mode respawn time, same as the world path above
	// (Creature.cpp:2077-2093): death + delay + corpse delay.
	compat := s.spawnGroupCompatModeFor(ctx, spawnTypeCreature, guid, target.Map, target.InstanceID)
	corpseRemoveAt := now.Add(time.Duration(corpseDelay) * time.Second)
	respawnAt := now.Add(time.Duration(seconds) * time.Second)
	if compat {
		respawnAt = respawnAt.Add(time.Duration(corpseDelay) * time.Second)
	}
	if preDeathLooted {
		corpseRemoveAt = now.Add(time.Duration(lootedCorpseDecaySeconds(corpseDelay, s.Config.RateCorpseDecayLooted)) * time.Second)
		if pushed := corpseRemoveAt.Add(time.Duration(seconds) * time.Second); pushed.After(respawnAt) {
			respawnAt = pushed
		}
	}
	respawnDelay := uint32(seconds)
	if neverRespawn {
		respawnAt = now.AddDate(100, 0, 0)
		respawnDelay = 0
	}
	key := instanceAdmissionKey{MapID: target.Map, InstanceID: target.InstanceID}
	s.motionMu.Lock()
	if s.instanceCreatureRespawns == nil {
		s.instanceCreatureRespawns = make(map[instanceAdmissionKey]map[uint32]creatureRespawn)
	}
	if s.instanceCreatureRespawns[key] == nil {
		s.instanceCreatureRespawns[key] = make(map[uint32]creatureRespawn)
	}
	if existing, ok := s.instanceCreatureRespawns[key][guid]; ok && respawnAt.After(existing.At) {
		// Map::AddRespawnInfo (Map.cpp:3153-3175): a later respawn time
		// never replaces a pending earlier one — the escort-start queue
		// (queueEscortRespawnTime) pins the respawn to start+delay even
		// if the NPC dies first, and the dropped save writes no row.
		// The corpse fields still refresh from this death.
		existing.CorpseRemoveAt = corpseRemoveAt
		existing.CorpseRemoved = false
		existing.Health = health
		existing.CorpseDelay = corpseDelay
		existing.RespawnDelay = respawnDelay
		s.instanceCreatureRespawns[key][guid] = existing
		s.motionMu.Unlock()
	} else {
		s.instanceCreatureRespawns[key][guid] = creatureRespawn{GUID: guid, At: respawnAt, Health: health, Entry: uint32(spawnEntry), Map: target.Map, InstanceID: target.InstanceID, X: float32(x), Y: float32(y), Z: float32(z), CorpseRemoveAt: corpseRemoveAt, CorpseDelay: corpseDelay, RespawnDelay: respawnDelay}
		s.motionMu.Unlock()
		s.saveCreatureRespawnRow(ctx, guid, respawnAt, target.Map, target.InstanceID)
	}
}

// overrideCreatureRespawnTime rewrites a pending respawn record's time —
// the SMART_ACTION_FORCE_DESPAWN forceRespawnTimer leg: C++
// ForcedDespawn with a nonzero timer saves respawnTime = now + timer
// (Creature.cpp:2258-2261), replacing the spawntimesecs-derived time.
// A no-op when no record is pending (temp summons carry none, and C++
// drops the timer for them too).
func (s *Server) overrideCreatureRespawnTime(ctx context.Context, dbGUID, mapID, instanceID uint32, at time.Time) {
	found := false
	s.motionMu.Lock()
	if instanceID == 0 {
		if rec, ok := s.creatureRespawns[dbGUID]; ok {
			rec.At = at
			s.creatureRespawns[dbGUID] = rec
			found = true
		}
	} else if respawns, ok := s.instanceCreatureRespawns[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]; ok {
		if rec, ok := respawns[dbGUID]; ok {
			rec.At = at
			respawns[dbGUID] = rec
			found = true
		}
	}
	s.motionMu.Unlock()
	if found {
		s.saveCreatureRespawnRow(ctx, dbGUID, at, mapID, instanceID)
	}
}

// setCreatureRespawnTime is Creature::SetRespawnTime (Creature.cpp:2744-2747):
// m_respawnTime = respawn ? GameTime::GetGameTime() + respawn : 0. A nonzero
// respawn upserts the pending respawn record at now + respawn; zero means
// "now" (C++ GetRespawnTimeEx clamps 0 up to now, so the next CheckRespawn
// revives a dead creature). An existing record keeps its death-path fields
// and only moves At, like the C++ time-only write; a missing record is
// seeded from the live motion. The respawn sweep deletes a record whose
// creature is alive, so upserting for a live creature never respawns a
// duplicate — the record only fires if the creature dies first. The sole
// in-tree C++ caller (self-linked respawn, Creature.cpp:748) stays inline
// in checkRespawnLinkedDeferral, which works on records, not motions.
func (s *Server) setCreatureRespawnTime(ctx context.Context, motion *creatureMotion, respawn uint32) {
	if s == nil || motion == nil {
		return
	}
	dbGUID := uint32(motion.GUID & 0x00FFFFFF)
	if dbGUID == 0 {
		return
	}
	at := time.Now()
	if respawn > 0 {
		at = at.Add(time.Duration(respawn) * time.Second)
	}
	s.motionMu.Lock()
	mapID, instanceID := motion.Map, motion.InstanceID
	if rec, ok := s.creatureRespawns[dbGUID]; ok && rec.Map == mapID && rec.InstanceID == instanceID {
		rec.At = at
		s.creatureRespawns[dbGUID] = rec
		s.motionMu.Unlock()
		s.saveCreatureRespawnRow(ctx, dbGUID, at, mapID, instanceID)
		return
	}
	if instanceID != 0 {
		key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
		if respawns, ok := s.instanceCreatureRespawns[key]; ok {
			if rec, ok := respawns[dbGUID]; ok {
				rec.At = at
				respawns[dbGUID] = rec
				s.motionMu.Unlock()
				s.saveCreatureRespawnRow(ctx, dbGUID, at, mapID, instanceID)
				return
			}
		}
	}
	x, y, z := motion.X, motion.Y, motion.Z
	health := motion.MaxHealth
	entry := motion.Entry
	s.motionMu.Unlock()
	if health == 0 {
		health = 1
	}
	rec := creatureRespawn{
		GUID: dbGUID, At: at, Health: health, Entry: entry,
		Map: mapID, InstanceID: instanceID, X: x, Y: y, Z: z,
		CorpseDelay:  s.creatureCorpseDelaySeconds(ctx, entry),
		RespawnDelay: s.creatureRespawnDelaySeconds(ctx, mapID, instanceID, motion.GUID),
	}
	s.motionMu.Lock()
	if instanceID == 0 {
		if s.creatureRespawns == nil {
			s.creatureRespawns = make(map[uint32]creatureRespawn)
		}
		s.creatureRespawns[dbGUID] = rec
	} else {
		key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
		if s.instanceCreatureRespawns == nil {
			s.instanceCreatureRespawns = make(map[instanceAdmissionKey]map[uint32]creatureRespawn)
		}
		if s.instanceCreatureRespawns[key] == nil {
			s.instanceCreatureRespawns[key] = make(map[uint32]creatureRespawn)
		}
		s.instanceCreatureRespawns[key][dbGUID] = rec
	}
	s.motionMu.Unlock()
	s.saveCreatureRespawnRow(ctx, dbGUID, at, mapID, instanceID)
}

// saveRespawnRow mirrors Map::SaveRespawnInfoDB (Map.cpp:4486-4495,
// CHAR_REP_RESPAWN): REPLACE the respawn-table row for one spawn,
// type first (SPAWN_TYPE_CREATURE 0 / SPAWN_TYPE_GAMEOBJECT 1), then
// spawnId, respawnTime, mapId, instanceId. Best-effort like the other
// schedule-path writes; a failed write degrades to in-memory-only.
func (s *Server) saveRespawnRow(ctx context.Context, spawnType int, guid uint32, at time.Time, mapID, instanceID uint32) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || guid == 0 {
		return
	}
	_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_REP_RESPAWN", spawnType, guid, at.Unix(), mapID, instanceID)
}

// saveCreatureRespawnRow is saveRespawnRow for one creature. The row
// is the restart half of the in-memory record: without it a creature
// dead at shutdown keeps only its curhealth=0 row, which the motion
// sweep skips, so it would stay dead forever.
func (s *Server) saveCreatureRespawnRow(ctx context.Context, guid uint32, at time.Time, mapID, instanceID uint32) {
	s.saveRespawnRow(ctx, spawnTypeCreature, guid, at, mapID, instanceID)
}

// deleteRespawnRow mirrors Map::DeleteRespawnInfoFromDB
// (Map.cpp:3241-3249, CHAR_DEL_RESPAWN) for one spawn row.
func (s *Server) deleteRespawnRow(ctx context.Context, spawnType int, guid uint32, mapID, instanceID uint32) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || guid == 0 {
		return
	}
	_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_RESPAWN", spawnType, guid, mapID, instanceID)
}

// deleteCreatureRespawnRow is deleteRespawnRow for one creature row.
func (s *Server) deleteCreatureRespawnRow(ctx context.Context, guid uint32, mapID, instanceID uint32) {
	s.deleteRespawnRow(ctx, spawnTypeCreature, guid, mapID, instanceID)
}

// insertCreatureRespawnRecord mirrors Map::AddRespawnInfo (Map.cpp:3153)
// plus the Map::SaveRespawnTime DB half (Map.cpp:4475-4484): the record
// lands in the world or instance map by its InstanceID and its saved row
// is written — unless a pending record already carries an earlier time,
// in which case the pending time stands (earliest wins: a later request
// is dropped, an earlier-or-equal one replaces) and neither the record
// nor the row is touched.
func (s *Server) insertCreatureRespawnRecord(ctx context.Context, rec creatureRespawn) {
	if s == nil || rec.GUID == 0 {
		return
	}
	s.motionMu.Lock()
	if rec.InstanceID == 0 {
		if s.creatureRespawns == nil {
			s.creatureRespawns = make(map[uint32]creatureRespawn)
		}
		if existing, ok := s.creatureRespawns[rec.GUID]; ok && rec.At.After(existing.At) {
			s.motionMu.Unlock()
			return
		}
		s.creatureRespawns[rec.GUID] = rec
	} else {
		key := instanceAdmissionKey{MapID: rec.Map, InstanceID: rec.InstanceID}
		if s.instanceCreatureRespawns == nil {
			s.instanceCreatureRespawns = make(map[instanceAdmissionKey]map[uint32]creatureRespawn)
		}
		if s.instanceCreatureRespawns[key] == nil {
			s.instanceCreatureRespawns[key] = make(map[uint32]creatureRespawn)
		}
		if existing, ok := s.instanceCreatureRespawns[key][rec.GUID]; ok && rec.At.After(existing.At) {
			s.motionMu.Unlock()
			return
		}
		s.instanceCreatureRespawns[key][rec.GUID] = rec
	}
	s.motionMu.Unlock()
	s.saveCreatureRespawnRow(ctx, rec.GUID, rec.At, rec.Map, rec.InstanceID)
}

// queueEscortRespawnTime mirrors the SaveRespawnTime(GetRespawnDelay())
// leg at the head of EscortAI::Start (ScriptedEscortAI.cpp:283-286) and
// FollowerAI::StartFollow (ScriptedFollowerAI.cpp:161-164): with
// CONFIG_RESPAWN_DYNAMIC_ESCORTNPC set and SPAWNGROUP_FLAG_ESCORTQUESTNPC
// on the spawn's group, starting the escort queues a respawn from the
// point it starts, so a restart mid-escort still revives the NPC at
// start+delay — the row is what Map::LoadRespawnTimes reads back, and
// the Go load half is loadCreatureRespawnTimes. The gates run in C++
// order: creature data, config, group flag. SaveRespawnTime's own early
// returns (summon, no spawn id, no DB row) ride the dbSpawned check,
// the Despawn precedent for GetCreatureData(). The seeded record carries
// CorpseRemoved=false, so the live spawn keeps streaming
// (creatureCorpseRemoved gates on that flag) and processCreatureRespawns
// drops it at due time while the NPC is alive, exactly like
// Map::CheckRespawn's alive arm; a death before then keeps the queued
// time via the AddRespawnInfo rule in the schedule paths. The compat
// quirk (Creature.cpp:2545-2552): compat mode ignores the passed
// forceDelay and writes m_respawnTime as-is — the pending queued time,
// or 0 for a live creature that never queued one. A 0 row is a delete
// at the next load (Map::SaveRespawnTime respawnTime==0), and the death
// path already wrote the row whenever a time is pending, so the compat
// arm is a no-op here: no in-memory touch (C++ writes straight to the
// DB, never AddRespawnInfo) and no rewrite of a row that already
// carries the pending time. A zero delay falls through to m_respawnTime
// (Creature.cpp:2555), 0 for a live creature, which deletes any pending
// respawn (Map::SaveRespawnTime respawnTime==0 -> RemoveRespawnTime).
func (s *Server) queueEscortRespawnTime(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil || !s.Config.RespawnDynamicEscortNPC {
		return
	}
	s.motionMu.Lock()
	guid, entry, mapID, instanceID := motion.GUID, motion.Entry, motion.Map, motion.InstanceID
	health, homeX, homeY, homeZ := motion.MaxHealth, motion.HomeX, motion.HomeY, motion.HomeZ
	corpseDelayOverride, corpseDelayOverrideSet := motion.CorpseDelayOverride, motion.CorpseDelayOverrideSet
	s.motionMu.Unlock()
	dbGUID := uint32(guid & 0x00FFFFFF)
	if dbGUID == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var one int
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM creature WHERE guid = ?", dbGUID).Scan(&one); err != nil {
		return
	}
	_, tmpl, _ := s.spawnGroupOfMember(ctx, s.WorldStore.DB, spawnTypeCreature, dbGUID, mapID, instanceID)
	if tmpl == nil || tmpl.Flags&spawnGroupFlagEscortQuestNPC == 0 {
		return
	}
	if s.spawnGroupCompatModeFor(ctx, spawnTypeCreature, dbGUID, mapID, instanceID) {
		return
	}
	delay := s.creatureRespawnDelaySeconds(ctx, mapID, instanceID, guid)
	if delay == 0 {
		s.spawnGroupClearCreatureRespawn(ctx, mapID, instanceID, dbGUID)
		return
	}
	if health == 0 {
		health = 1
	}
	// SMART_ACTION_SET_CORPSE_DELAY (116): the live motion's
	// override replaces the rank default, like the death paths.
	corpseDelay := s.creatureCorpseDelaySeconds(ctx, entry)
	if corpseDelayOverrideSet {
		corpseDelay = corpseDelayOverride
	}
	s.insertCreatureRespawnRecord(ctx, creatureRespawn{
		GUID: dbGUID, At: time.Now().Add(time.Duration(delay) * time.Second),
		Health: health, Entry: entry, Map: mapID, InstanceID: instanceID,
		X: homeX, Y: homeY, Z: homeZ,
		CorpseDelay: corpseDelay, RespawnDelay: delay,
	})
}

// deleteRespawnRowsForInstance mirrors Map::DeleteRespawnTimesInDB
// (Map.cpp:4527, CHAR_DEL_ALL_RESPAWNS) for one (map, instance) pair:
// the rows go with the unloaded instance (InstanceSaveMgr.cpp:621),
// and the in-memory instance records for that key go with them; the
// gameobject half (timers, hidden state) dies in
// unloadInstanceRuntimeState beside this.
func (s *Server) deleteRespawnRowsForInstance(ctx context.Context, mapID, instanceID uint32) {
	if s == nil {
		return
	}
	s.motionMu.Lock()
	delete(s.instanceCreatureRespawns, instanceAdmissionKey{MapID: mapID, InstanceID: instanceID})
	s.motionMu.Unlock()
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_ALL_RESPAWNS", mapID, instanceID)
}

// cleanupExpiredInstanceSaves mirrors InstanceSaveManager::LoadInstances
// (InstanceSaveMgr.cpp:266-290): at the first world tick, before
// loadCreatureRespawnTimes seeds records, delete instance saves whose
// own resettime passed or whose map/difficulty global reset passed,
// their character/group binds, and respawn rows orphaned by the delete
// (plus pre-existing orphans, including group binds whose group row is
// gone). Deleting the instance row first is what
// keeps admissions from reusing an expired save: the bind queries join
// the instance table, and a login left without a row falls back via
// recoverLoginInstanceMapFailure. C++ additionally drops binds for
// missing characters/groups and zeroes stale corpse/character
// instance ids; Go tracks no corpse instance id and character deletion
// already cascades its binds, so the character arm is vacuous here, while
// the missing-group arm runs below. Runtime
// expiry while the server runs stays unmodeled: Go keeps no reset
// scheduler (resettime is read-only), so only startup expiry is
// covered, matching the C++ server-down-across-a-reset case.
func (s *Server) cleanupExpiredInstanceSaves(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	now := time.Now().Unix()
	rows, err := s.CharactersStore.DB.QueryContext(ctx, `SELECT i.id, i.map FROM instance i
		LEFT JOIN instance_reset ir ON ir.mapid = i.map AND ir.difficulty = i.difficulty
		WHERE (i.resettime > 0 AND i.resettime < ?) OR (ir.resettime IS NOT NULL AND ir.resettime < ?)`, now, now)
	if err != nil {
		return
	}
	expired := make(map[uint32]uint32)
	for rows.Next() {
		var id, mapID int64
		if err := rows.Scan(&id, &mapID); err != nil || id <= 0 || id > int64(^uint32(0)) {
			continue
		}
		if _, ok := expired[uint32(id)]; !ok {
			expired[uint32(id)] = uint32(mapID)
		}
	}
	rows.Close()
	for id, mapID := range expired {
		_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_INSTANCE_BY_INSTANCE", id)
		_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_CHAR_INSTANCE_BY_INSTANCE", id)
		_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_GROUP_INSTANCE_BY_INSTANCE", id)
		s.deleteRespawnRowsForInstance(ctx, mapID, id)
	}
	_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM respawn WHERE instanceId > 0 AND instanceId NOT IN (SELECT id FROM instance)")
	_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_instance WHERE instance > 0 AND instance NOT IN (SELECT id FROM instance)")
	_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM group_instance WHERE instance > 0 AND instance NOT IN (SELECT id FROM instance)")
	_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM group_instance USING group_instance LEFT JOIN `groups` AS g ON group_instance.guid = g.guid WHERE g.guid IS NULL")
}

// loadCreatureRespawnTimes mirrors Map::LoadRespawnTimes (Map.cpp:4497):
// rows saved by saveCreatureRespawnRow seed the in-memory respawn maps
// at the first world tick, so a creature dead at shutdown revives at
// its remaining time. CorpseRemoveAt stays zero with CorpseRemoved
// set: Go persists no creature corpses (C++ LoadCorpseData covers
// player corpses only), so the corpse is already gone and
// buildNearbyCreatureUpdates skips the spawn via creatureCorpseRemoved
// until At. Rows for spawns that no longer exist are ignored like
// C++'s spawn-exists check. A stored respawnTime of 0 routes
// through Map::SaveRespawnTime's delete arm (Map.cpp:4463-4468):
// no record is seeded (RemoveRespawnTime with no live info and
// alwaysDeleteFromDB=false leaves the row itself in place). A row
// duplicating a live record follows AddRespawnInfo (Map.cpp:
// 3163-3170): an earlier-or-equal loaded time replaces the record
// (DeleteRespawnInfo deletes the DB row and the startup arm does
// not re-save it), a later one is dropped. Past-due rows revive on
// the next tick, matching C++ loading a past respawnTime.
func (s *Server) loadCreatureRespawnTimes(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT spawnId, respawnTime, mapId, instanceId FROM respawn WHERE type = 0 ORDER BY spawnId")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spawnID, respawnTime, mapID, instanceID int64
		if err := rows.Scan(&spawnID, &respawnTime, &mapID, &instanceID); err != nil || spawnID <= 0 || respawnTime == 0 {
			continue
		}
		var entry int64
		var x, y, z float64
		var rawSeconds int64
		if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT id, position_x, position_y, position_z, COALESCE(spawntimesecs, 0) FROM creature WHERE guid = ?", spawnID).Scan(&entry, &x, &y, &z, &rawSeconds); err != nil || entry <= 0 {
			continue
		}
		stats := s.loadCreatureStats(ctx, uint32(entry))
		health := stats.Health
		if health == 0 {
			health = 1
		}
		seconds := rawSeconds
		if seconds <= 0 {
			seconds = 300
		}
		rec := creatureRespawn{
			GUID: uint32(spawnID), At: time.Unix(respawnTime, 0), Health: health,
			Entry: uint32(entry), Map: uint32(mapID), InstanceID: uint32(instanceID),
			X: float32(x), Y: float32(y), Z: float32(z),
			CorpseRemoved: true, CorpseDelay: s.creatureCorpseDelaySeconds(ctx, uint32(entry)), RespawnDelay: uint32(seconds),
		}
		s.motionMu.Lock()
		replaced := false
		if rec.InstanceID == 0 {
			if s.creatureRespawns == nil {
				s.creatureRespawns = make(map[uint32]creatureRespawn)
			}
			if existing, ok := s.creatureRespawns[rec.GUID]; !ok || !rec.At.After(existing.At) {
				replaced = ok
				s.creatureRespawns[rec.GUID] = rec
			}
		} else {
			key := instanceAdmissionKey{MapID: rec.Map, InstanceID: rec.InstanceID}
			if s.instanceCreatureRespawns == nil {
				s.instanceCreatureRespawns = make(map[instanceAdmissionKey]map[uint32]creatureRespawn)
			}
			if s.instanceCreatureRespawns[key] == nil {
				s.instanceCreatureRespawns[key] = make(map[uint32]creatureRespawn)
			}
			if existing, ok := s.instanceCreatureRespawns[key][rec.GUID]; !ok || !rec.At.After(existing.At) {
				replaced = ok
				s.instanceCreatureRespawns[key][rec.GUID] = rec
			}
		}
		s.motionMu.Unlock()
		if replaced {
			s.deleteCreatureRespawnRow(ctx, rec.GUID, rec.Map, rec.InstanceID)
		}
	}
}

// processCreatureRespawns restores expired spawns; called from world tick.
// Reference: Creature::Respawn (Creature.cpp:2156-2215). The C++ force,
// entry re-selection (UpdateEntry/random display gender), MotionMaster
// re-init, pool membership, and corpse-removal/despawn legs have no Go
// analog — no corpse objects, no spawn pools, no MotionMaster, and Lua
// CREATURE_EVENT_ON_SPAWN (5) is the AI re-init point. The SelectLevel
// re-roll (Creature.cpp:2181) runs in respawnCreatureRerollLevel, the
// react-state re-init rides the ReactStateKnown reset (the sweep
// re-derives it), and ai->Reset() runs as BossAI.OnReset below. Respawn
// otherwise restores the recorded spawn health/position and clears the
// combat flags; the motion's own threat
// table is already empty from the death chain (cleared at the kill site,
// and the dead unit was dropped from everyone else's table by
// removeThreatVictimFromAllLists), so no threat reset is needed here.
// The respawn gates run here before the revive, in C++ order (inactive
// spawn group, alive instance, linked master). Non-compat spawns follow
// Map::CheckRespawn (Map.cpp:3034-3121): an inactive group or an alive
// instance deletes the respawn (respawnTime = 0), a linked master defers
// by urand(5,15)s. Compat-mode spawns follow the Creature::Update DEAD
// branch instead (Creature.cpp:724-770): an inactive group delays by
// urand(4,7)s and a linked master defers by urand(5,60)s. The pool arm
// (Map.cpp:3047,3106-3117) has no Go model (no pool manager) and stays
// unmodeled; see the checkpoint.
// checkRespawnLinkedDeferral ports the linked-respawn arm of Map::CheckRespawn
// (Map.cpp:3088-3104) and its compat twin in Creature::Update
// (Creature.cpp:741-767) for creature dependents (linkType 0, the
// LINKED_RESPAWN_CREATURE_TO_CREATURE row in ObjectMgr::LoadLinkedRespawn;
// a creature dependent on a gameobject master, linkType 1, reads the
// master's GetGORespawnTime twin gameObjectRespawnTime). It returns
// (newAt, ok): ok=false means no link row or an unresolvable lookup, and
// the caller proceeds with the revive; otherwise the caller re-inserts
// the record at newAt — a never-respawning master parks it far in the
// future, matching C++ respawnTime = numeric_limits<time_t>::max()
// (Map.cpp:3095-3096), it does not delete the respawn. Callers must not
// hold motionMu: the never-respawn arm reads the master motion under it.
func (s *Server) checkRespawnLinkedDeferral(ctx context.Context, respawn creatureRespawn, now time.Time, pendingAt map[respawnPendingKey]time.Time, compat bool) (time.Time, bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return time.Time{}, false
	}
	var linkedGuid uint32
	var linkType uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT linkedGuid, linkType FROM linked_respawn WHERE guid = ? AND linkType IN (0, 1) LIMIT 1", respawn.GUID).Scan(&linkedGuid, &linkType); err != nil || linkedGuid == 0 {
		return time.Time{}, false
	}
	if linkType == 1 {
		masterAt := s.gameObjectRespawnTime(respawn.Map, respawn.InstanceID, linkedGuid)
		if masterAt.IsZero() {
			return time.Time{}, false
		}
		base := now
		if masterAt.After(now) {
			base = masterAt
		}
		offset := 5 + rand.Intn(11)
		if compat {
			offset = 5 + rand.Intn(56)
		}
		return base.Add(time.Duration(offset) * time.Second), true
	}
	if linkedGuid == respawn.GUID {
		// Self-linked: C++ stores now + WEEK ("never respawn, save something in DB").
		return now.Add(7 * 24 * time.Hour), true
	}
	if masterAt, ok := pendingAt[respawnPendingKey{MapID: respawn.Map, InstanceID: respawn.InstanceID, GUID: linkedGuid}]; ok {
		// Set us to check again shortly after the linked unit:
		// urand(5, 15) on the Map queue (Map.cpp:3100), urand(5, MINUTE)
		// in compat mode (Creature.cpp:753).
		base := now
		if masterAt.After(now) {
			base = masterAt
		}
		offset := 5 + rand.Intn(11)
		if compat {
			offset = 5 + rand.Intn(56)
		}
		return base.Add(time.Duration(offset) * time.Second), true
	}
	// No pending master record: C++ GetCreatureRespawnTime is 0 when the master
	// is alive (proceed), and max when the master is a never-respawning dungeon
	// boss (block forever). Tell them apart via the master motion + table row;
	// any other dead-without-record master fails open to the revive.
	var masterEntry uint32
	var rawSeconds int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT id, COALESCE(spawntimesecs, 0) FROM creature WHERE guid = ?", linkedGuid).Scan(&masterEntry, &rawSeconds); err != nil || masterEntry == 0 {
		return time.Time{}, false
	}
	if (rawSeconds == 0 || s.creatureCreateRespawnDelayZero(ctx, masterEntry, respawn.Map)) && s.autoBalanceIsDungeonBoss(ctx, masterEntry) {
		s.motionMu.Lock()
		master := s.findCreatureMotionLocked(respawn.Map, respawn.InstanceID, creatureWorldGUID(linkedGuid, masterEntry))
		dead := master != nil && master.Health == 0
		s.motionMu.Unlock()
		if dead {
			return now.AddDate(100, 0, 0), true
		}
	}
	return time.Time{}, false
}

// checkRespawnSpawnGroupInactive is the spawn-group predicate both
// respawn mechanisms open with (Map.cpp:3040, Creature.cpp:734): the
// spawn's group is inactive on this (map, instance). A spawn with no
// group row reads active (C++ always carries a group id; the Go sweep
// has no row for ungrouped spawns), and a load failure fails open to
// the revive. Callers must not hold motionMu: ensureSpawnGroups takes
// spawnGroupMu, and the activity check reads it.
func (s *Server) checkRespawnSpawnGroupInactive(ctx context.Context, respawn creatureRespawn) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	if err := s.ensureSpawnGroups(ctx, s.WorldStore.DB); err != nil {
		return false
	}
	s.spawnGroupMu.RLock()
	groupID, ok := s.spawnGroupMemberGroup[spawnGroupMemberKey{Type: spawnTypeCreature, SpawnID: respawn.GUID}]
	tmpl := s.spawnGroupTemplates[groupID]
	active := true
	if ok && tmpl != nil {
		active = s.spawnGroupIsActiveLocked(respawn.Map, respawn.InstanceID, tmpl)
	}
	s.spawnGroupMu.RUnlock()
	return !active
}

// checkRespawnGates runs the due-respawn gates in C++ order — inactive
// spawn group, alive instance, linked master — and reports the outcome:
// proceed=true revives now; proceed=false with a zero newAt deletes the
// respawn; proceed=false with a nonzero newAt re-inserts it at newAt,
// saving the DB row only when saveRow (Map::ProcessRespawns' reschedule
// arm saves, Map.cpp:3302-3303; the compat group delay does not,
// Creature.cpp:734-737). Compat-mode spawns delay on an inactive group
// where the Map queue deletes (Map.cpp:3040-3044). An alive instance
// deletes in both: C++ exempts an escorting instance and spawns a
// second copy alongside it (Map.cpp:3065-3072), but Go's motion map is
// keyed by world GUID and cannot hold the duplicate, so the respawn is
// dropped rather than resetting the escorting motion in place. A
// linked master defers (checkRespawnLinkedDeferral).
func (s *Server) checkRespawnGates(ctx context.Context, respawn creatureRespawn, now time.Time, pendingAt map[respawnPendingKey]time.Time, alive bool) (newAt time.Time, saveRow, proceed bool) {
	compat := s.spawnGroupCompatModeFor(ctx, spawnTypeCreature, respawn.GUID, respawn.Map, respawn.InstanceID)
	if s.checkRespawnSpawnGroupInactive(ctx, respawn) {
		if compat {
			return now.Add(time.Duration(4+rand.Intn(4)) * time.Second), false, false
		}
		return time.Time{}, false, false
	}
	if alive {
		return time.Time{}, false, false
	}
	if newAt, ok := s.checkRespawnLinkedDeferral(ctx, respawn, now, pendingAt, compat); ok {
		return newAt, true, false
	}
	return time.Time{}, false, true
}

// respawnPendingKey scopes a pending respawn time to its map instance:
// C++ respawn queues are per-Map, so a master pending in another
// instance never defers a dependent here.
type respawnPendingKey struct {
	MapID      uint32
	InstanceID uint32
	GUID       uint32
}

// FollowerAI STATE_FOLLOW_* bitmask (ScriptedFollowerAI.h:25-33).
const (
	followStateInProgress = 0x001
	followStatePaused     = 0x002
	followStateComplete   = 0x004
	followStatePreEvent   = 0x008
	followStatePostEvent  = 0x010
)

// IsEscorted mirrors CreatureAI::IsEscorted via ScriptedEscortAI
// (ScriptedEscortAI.h:58): the escort-player GUID is non-empty.
// FollowerAI::IsEscorted (ScriptedFollowerAI.h:52) is the same
// predicate on the follow state — HasFollowState(INPROGRESS) — so a
// following creature counts as escorted too.
func (m *creatureMotion) IsEscorted() bool {
	return m != nil && (m.EscortPlayerGUID != 0 || m.FollowState&followStateInProgress != 0)
}

func (s *Server) processCreatureRespawns(ctx context.Context, now time.Time) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	// Map::_respawnCheckTimer (Map.cpp:784-790, ctor 0 at :285): the
	// first update processes, then checks run at most every
	// Respawn.MinCheckIntervalMS. C++ timers are per map; Go's single
	// sweep takes one global gate.
	if interval := time.Duration(s.Config.RespawnMinCheckIntervalMS) * time.Millisecond; interval > 0 && !s.lastRespawnCheck.IsZero() && now.Sub(s.lastRespawnCheck) < interval {
		return
	}
	s.lastRespawnCheck = now
	s.motionMu.Lock()
	due := make([]creatureRespawn, 0, 8)
	type instanceRespawn struct {
		key     instanceAdmissionKey
		respawn creatureRespawn
	}
	instanceDue := make([]instanceRespawn, 0, 8)
	// Snapshot pending times before due collection deletes them, so a master
	// due on the same tick still defers its dependent (its linkedTime is at
	// most now, so the deferral base is now + urand(5, 15)).
	pendingAt := make(map[respawnPendingKey]time.Time, len(s.creatureRespawns)+8)
	for guid, respawn := range s.creatureRespawns {
		pendingAt[respawnPendingKey{MapID: respawn.Map, InstanceID: respawn.InstanceID, GUID: guid}] = respawn.At
	}
	for key, respawns := range s.instanceCreatureRespawns {
		for guid, respawn := range respawns {
			pendingAt[respawnPendingKey{MapID: key.MapID, InstanceID: key.InstanceID, GUID: guid}] = respawn.At
		}
	}
	for guid, respawn := range s.creatureRespawns {
		if !now.Before(respawn.At) {
			due = append(due, respawn)
			delete(s.creatureRespawns, guid)
		}
	}
	for key, respawns := range s.instanceCreatureRespawns {
		for guid, respawn := range respawns {
			if !now.Before(respawn.At) {
				instanceDue = append(instanceDue, instanceRespawn{key: key, respawn: respawn})
				delete(respawns, guid)
			}
		}
		if len(respawns) == 0 {
			delete(s.instanceCreatureRespawns, key)
		}
	}
	s.motionMu.Unlock()
	// Map::ProcessRespawns pops the respawn heap earliest-first
	// (Map.cpp:3281-3284); map iteration order would let a dependent
	// process ahead of its master on the same tick.
	sort.Slice(due, func(i, j int) bool { return due[i].At.Before(due[j].At) })
	sort.Slice(instanceDue, func(i, j int) bool { return instanceDue[i].respawn.At.Before(instanceDue[j].respawn.At) })
	for _, respawn := range due {
		if respawn.Entry != 0 {
			rawGUID := creatureWorldGUID(respawn.GUID, respawn.Entry)
			s.motionMu.Lock()
			alive := false
			if m := s.findCreatureMotionLocked(respawn.Map, 0, rawGUID); m != nil && m.Health > 0 {
				alive = true
			}
			s.motionMu.Unlock()
			if newAt, saveRow, proceed := s.checkRespawnGates(ctx, respawn, now, pendingAt, alive); !proceed {
				if newAt.IsZero() {
					s.deleteCreatureRespawnRow(ctx, respawn.GUID, respawn.Map, respawn.InstanceID)
					continue
				}
				s.motionMu.Lock()
				if s.creatureRespawns == nil {
					s.creatureRespawns = make(map[uint32]creatureRespawn)
				}
				respawn.At = newAt
				s.creatureRespawns[respawn.GUID] = respawn
				s.motionMu.Unlock()
				if saveRow {
					s.saveCreatureRespawnRow(ctx, respawn.GUID, newAt, respawn.Map, respawn.InstanceID)
				}
				continue
			}
		}
		if _, err := s.WorldStore.DB.ExecContext(ctx, "UPDATE creature SET curhealth = ? WHERE guid = ?", respawn.Health, respawn.GUID); err != nil {
			continue
		}
		s.deleteCreatureRespawnRow(ctx, respawn.GUID, respawn.Map, respawn.InstanceID)
		if respawn.Entry != 0 {
			rawGUID := creatureWorldGUID(respawn.GUID, respawn.Entry)
			var motion *creatureMotion
			s.motionMu.Lock()
			if m := s.findCreatureMotionLocked(respawn.Map, 0, rawGUID); m != nil {
				motion = m
				motion.Health = respawn.Health
				motion.DeathState = creatureDeathAlive
				motion.UnitFlags &^= unitFlagSkinnable
				motion.MaxHealth = respawn.Health
				motion.BaseMaxHealth = respawn.Health
				motion.X, motion.Y, motion.Z = respawn.X, respawn.Y, respawn.Z
				motion.InCombat, motion.TargetGUID, motion.Moving = false, 0, false
				motion.Looted = false
				// Creature::Respawn re-inits from the DB row: the scripted
				// respawn-delay override and the searched-assistance flag
				// die with the old incarnation (fresh C++ Creature).
				motion.RespawnDelayKnown = false
				motion.RespawnDelaySec = 0
				motion.AlreadySearchedAssistance = false
				// Creature::Respawn re-inits from the DB row (fresh C++
				// Creature): the scripted faction/flags/level/dynamic-
				// flags/phase latches die with the old incarnation, as
				// the JustRespawned death-state arm already does — the
				// sweep then re-affirms template values on next tick.
				motion.NPCFlagsKnown = false
				motion.FactionKnown = false
				motion.UnitFlagsKnown = false
				motion.LevelKnown = false
				motion.DynamicFlagsKnown = false
				motion.PhaseMaskKnown = false
				motion.ReactStateKnown = false
				// Respawn UpdateEntry(m_originalEntry) re-seats CanDualWield
				// from the template (Creature.cpp:2180, :585) ahead of
				// ai->Reset(); a scripted override dies at respawn.
				motion.DualWieldOverrideSet = false
				// Creature::JUST_RESPAWNED (Creature.cpp:2121-2125):
				// SetLootRecipient(nullptr) + ResetPlayerDamageReq().
				motion.TapPlayerGUID, motion.TapGroupID = 0, 0
				// Creature::Respawn re-inits from the DB row (fresh C++
				// Creature): the escort-player GUID dies with the old
				// incarnation, so a respawned escort NPC is not escorting
				// until an escort starts again.
				motion.EscortPlayerGUID = 0
				motion.EscortPaused = false
				// Same FollowerAI-state clear: the follow leader,
				// state bitmask and quest die with the old
				// incarnation (ScriptedFollowerAI.h: the AI object
				// dies with the creature).
				motion.FollowLeaderGUID = 0
				motion.FollowState = 0
				motion.FollowQuestID = 0
				motion.PlayerDamageReq = respawn.Health / 2
				// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2152)
				// re-runs LoadCreaturesAddon: the death leg zeroed the mount
				// display and emote, so the addon legs re-seed here, and the
				// hover Z re-bumps from the raw record position (C++ re-raises
				// via the SetHover fold on respawn).
				addon := s.loadCreatureAddonRow(ctx, respawn.GUID, respawn.Entry)
				applyCreatureAddonToMotion(motion, addon)
				motion.Z = respawn.Z + s.creatureHoverSpawnOffset(respawn.Map, respawn.X, respawn.Y, respawn.Z, motion.MoveGround, motion.MoveFlight, motion.HoverHeight, motion.FlagsExtra, addon.Bytes1)
			}
			s.motionMu.Unlock()
			broadcastMap := respawn.Map
			if motion == nil {
				if revived, revivedMap := s.reviveTransportPassengerRespawn(ctx, respawn); revived != nil {
					motion = revived
					broadcastMap = revivedMap
				}
			}
			s.reseatRespawnedEntry(ctx, motion, respawn.Entry)
			clearCreatureKillClaim(respawn.Map, 0, rawGUID)
			clearCreatureKillClaim(broadcastMap, 0, rawGUID)
			rolledLevel := s.respawnCreatureRerollLevel(ctx, motion)
			s.resetCreaturePickpocketRestore(broadcastMap, 0, rawGUID)
			s.clearLootState(broadcastMap, 0, rawGUID)
			respawnValues := map[int]uint32{unitFieldHealth: respawn.Health, unitFieldDynamicFlags: 0}
			if rolledLevel > 0 {
				respawnValues[unitFieldLevel] = rolledLevel
			}
			s.broadcastCreatureValuesUpdateInInstance(broadcastMap, 0, rawGUID, respawnValues)
			// Eluna CREATURE_EVENT_ON_SPAWN (5), with the event-23 On_Reset
			// pre-fire (Eluna::JustRespawned, CreatureHooks.cpp:210-216).
			if motion != nil {
				// Respawn Vehicle::Reset ejects all passengers and
				// reinstalls every accessory fresh (InstallAllAccessories(false)).
				s.resetVehicleKitOnRespawn(ctx, motion)
				// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2152)
				// re-runs LoadCreaturesAddon inside setDeathState, ahead
				// of ai->Reset() and the JustAppeared trigger — so the
				// auras re-apply here, before the spawn hooks below.
				s.reapplyCreatureAddonAuras(ctx, motion)
				s.fireCreatureSpawned(ctx, motion)
				// Creature::Respawn (Creature.cpp:2198): ai->Reset() runs on
				// every respawn — the instance path already calls OnReset;
				// the world path needs the same arm (Eluna-first, matching
				// ElunaCreatureAI::JustAppeared calling sEluna before
				// ScriptedAI::JustAppeared).
				if motion.BossAI != nil {
					motion.BossAI.OnReset(ctx, s, motion)
				}
				// BossAI::_Reset (ScriptedCreature.cpp:499-510): the
				// respawn reset restores the default loot mode (Creature::
				// Respawn, Creature.cpp:2198, runs ai->Reset()); the Lua
				// On_Reset pre-fire above runs ahead of it, as in evade.
				motion.LootMode = lootModeDefault
			}
		}
	}
	for _, item := range instanceDue {
		respawn := item.respawn
		s.motionMu.Lock()
		motion := s.findCreatureMotionLocked(item.key.MapID, item.key.InstanceID, creatureWorldGUID(respawn.GUID, respawn.Entry))
		alive := motion != nil && motion.Health > 0
		s.motionMu.Unlock()
		if newAt, saveRow, proceed := s.checkRespawnGates(ctx, respawn, now, pendingAt, alive); !proceed {
			if newAt.IsZero() {
				s.deleteCreatureRespawnRow(ctx, respawn.GUID, respawn.Map, respawn.InstanceID)
				continue
			}
			s.motionMu.Lock()
			if s.instanceCreatureRespawns == nil {
				s.instanceCreatureRespawns = make(map[instanceAdmissionKey]map[uint32]creatureRespawn)
			}
			if s.instanceCreatureRespawns[item.key] == nil {
				s.instanceCreatureRespawns[item.key] = make(map[uint32]creatureRespawn)
			}
			respawn.At = newAt
			s.instanceCreatureRespawns[item.key][respawn.GUID] = respawn
			s.motionMu.Unlock()
			if saveRow {
				s.saveCreatureRespawnRow(ctx, respawn.GUID, newAt, respawn.Map, respawn.InstanceID)
			}
			continue
		}
		s.motionMu.Lock()
		motion = s.findCreatureMotionLocked(item.key.MapID, item.key.InstanceID, creatureWorldGUID(respawn.GUID, respawn.Entry))
		if motion != nil {
			motion.Health, motion.MaxHealth, motion.DynamicFlags = respawn.Health, respawn.Health, 0
			motion.DeathState = creatureDeathAlive
			motion.UnitFlags &^= unitFlagSkinnable
			motion.X, motion.Y, motion.Z = respawn.X, respawn.Y, respawn.Z
			motion.InCombat, motion.Evading, motion.TargetGUID, motion.Moving = false, false, 0, false
			motion.Looted = false
			// Creature::Respawn re-inits from the DB row: same override /
			// searched-flag clear as the world path above.
			motion.RespawnDelayKnown = false
			motion.RespawnDelaySec = 0
			motion.AlreadySearchedAssistance = false
			// Creature::Respawn re-inits from the DB row (fresh C++
			// Creature): the scripted faction/flags/level/dynamic-
			// flags/phase latches die with the old incarnation, as
			// the JustRespawned death-state arm already does.
			motion.NPCFlagsKnown = false
			motion.FactionKnown = false
			motion.UnitFlagsKnown = false
			motion.LevelKnown = false
			motion.DynamicFlagsKnown = false
			motion.PhaseMaskKnown = false
			motion.ReactStateKnown = false
			motion.DualWieldOverrideSet = false // Respawn UpdateEntry re-seat (Creature.cpp:2180, :585)
			motion.Refreshed = now
			// Creature::JUST_RESPAWNED (Creature.cpp:2121-2125):
			// SetLootRecipient(nullptr) + ResetPlayerDamageReq().
			motion.TapPlayerGUID, motion.TapGroupID = 0, 0
			motion.DynamicFlags &^= unitDynFlagTapped | unitDynFlagLootable
			motion.PlayerDamageReq = respawn.Health / 2
			// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2152)
			// re-runs LoadCreaturesAddon: the death leg zeroed the mount
			// display and emote, so the addon legs re-seed here, and the
			// hover Z re-bumps from the raw record position (C++ re-raises
			// via the SetHover fold on respawn).
			addon := s.loadCreatureAddonRow(ctx, respawn.GUID, respawn.Entry)
			applyCreatureAddonToMotion(motion, addon)
			motion.Z = respawn.Z + s.creatureHoverSpawnOffset(respawn.Map, respawn.X, respawn.Y, respawn.Z, motion.MoveGround, motion.MoveFlight, motion.HoverHeight, motion.FlagsExtra, addon.Bytes1)
		}
		s.motionMu.Unlock()
		s.reseatRespawnedEntry(ctx, motion, respawn.Entry)
		clearCreatureKillClaim(item.key.MapID, item.key.InstanceID, creatureWorldGUID(respawn.GUID, respawn.Entry))
		rolledLevel := s.respawnCreatureRerollLevel(ctx, motion)
		s.resetCreaturePickpocketRestore(item.key.MapID, item.key.InstanceID, creatureWorldGUID(respawn.GUID, respawn.Entry))
		s.clearLootState(item.key.MapID, item.key.InstanceID, creatureWorldGUID(respawn.GUID, respawn.Entry))
		if motion != nil {
			// Respawn Vehicle::Reset ejects all passengers and
			// reinstalls every accessory fresh (InstallAllAccessories(false)).
			s.resetVehicleKitOnRespawn(ctx, motion)
			// Eluna CREATURE_EVENT_ON_SPAWN (5), with the event-23 On_Reset
			// pre-fire (Eluna::JustRespawned, CreatureHooks.cpp:210-216) —
			// ahead of the native boss reset, matching ElunaCreatureAI::
			// JustAppeared calling sEluna before ScriptedAI::JustAppeared.
			// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2152)
			// re-runs LoadCreaturesAddon inside setDeathState, ahead of
			// ai->Reset() and the JustAppeared trigger — so the auras
			// re-apply here, before the spawn hooks below.
			s.reapplyCreatureAddonAuras(ctx, motion)
			s.fireCreatureSpawned(ctx, motion)
			if motion.BossAI != nil {
				motion.BossAI.OnReset(ctx, s, motion)
			}
			// BossAI::_Reset (ScriptedCreature.cpp:499-510): the respawn
			// reset restores the default loot mode (Creature::Respawn,
			// Creature.cpp:2198, runs ai->Reset()); the Lua On_Reset
			// pre-fire above runs ahead of it, as in evade.
			motion.LootMode = lootModeDefault
			respawnValues := map[int]uint32{unitFieldHealth: motion.Health, unitFieldDynamicFlags: 0}
			if rolledLevel > 0 {
				respawnValues[unitFieldLevel] = rolledLevel
			}
			s.broadcastCreatureValuesUpdateInInstance(item.key.MapID, item.key.InstanceID, motion.GUID, respawnValues)
		}
		s.deleteCreatureRespawnRow(ctx, respawn.GUID, respawn.Map, respawn.InstanceID)
	}
}

// creditQuestKills advances RequiredNpcOrGo objectives for quests in the
// log, sending SMSG_QUESTUPDATE_ADD_KILL per TC
// Player::KilledMonster / SendQuestUpdateAddCreatureOrGo.
func (s *session) creditPlayerKillQuest(ctx context.Context) {
	if s == nil || s.player == nil || s.bgData.InstanceID != 0 || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	for slot, entry := range s.player.QuestLog {
		if entry.QuestID == 0 || entry.State != 0 {
			continue
		}
		var required, zone, questType, questFlags int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RequiredPlayerKills, ZoneOrSort, QuestType, COALESCE(Flags, 0) FROM quest_template WHERE ID = ?", entry.QuestID).Scan(&required, &zone, &questType, &questFlags); err != nil || required <= 0 || zone != int64(s.player.Zone) || int64(entry.PlayerCount) >= required || !s.questAllowedInRaid(uint32(questType), uint32(questFlags)) {
			continue
		}
		entry.PlayerCount++
		entry.Counters[0] = entry.PlayerCount
		s.player.QuestLog[slot] = entry
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_queststatus SET playercount = ? WHERE guid = ? AND quest = ?", entry.PlayerCount, s.playerGUID, entry.QuestID)
		packet := protocol.NewBuffer(12)
		packet.WriteU32(entry.QuestID)
		packet.WriteU32(uint32(entry.PlayerCount))
		packet.WriteU32(uint32(required))
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTUPDATE_ADD_PVP_KILL), packet.Bytes(), true)
		s.sendPlayerQuestLogUpdate(slot)
		if s.questObjectivesComplete(ctx, entry.QuestID, entry) {
			// Player::KilledPlayerCreditForQuest (Player.cpp:16723):
			// completion runs through Player::CompleteQuest — C++ sends
			// no SMSG_QUESTUPDATE_COMPLETE here (Player::SendQuestComplete
			// fires only from Player::AreaExploredOrEventHappens,
			// Player.cpp:16518), so none rides along.
			s.completeQuest(ctx, entry.QuestID)
		}
		break
	}
}

func (s *session) questAllowedInRaid(questType, flags uint32) bool {
	if s == nil || s.player == nil || s.server == nil {
		return true
	}
	groupRaid := false
	if s.groupID != 0 {
		if group := s.server.findGroupByID(s.groupID); group != nil {
			groupRaid = group.IsRaid
		}
	}
	return QuestAllowedInRaid(questType, flags, s.player.RaidDifficulty, groupRaid, s.server.Config.QuestIgnoreRaid)
}

// grantCreatureKillQuestCredit runs the KillRewarder kill-credit leg
// (KillRewarder.cpp:183-191, 236-256): kill credit is skipped on
// battleground maps (the _isBattleGround arm); solo, the killer is
// credited directly; in a group every member at group reward distance
// shares the credit (the killer is always in range), gated on
// alive-or-no-corpse (Player::RewardPlayerAndGroupAtEvent,
// Player.cpp:24132-24158 — same map and instance, corpse-anchored,
// dungeon-always, else within MaxGroupXPDistance /
// CONFIG_GROUP_XP_DISTANCE).
// grantCreatureKillQuestCredit runs KillRewarder::_RewardKillCredit
// (KillRewarder.cpp:186-195) per rewarded member: the KilledMonster fan-out
// plus the KILL_CREATURE_TYPE achievement criteria (which C++ fires for every
// group member in the reward loop, not just the killer). The alive-or-
// corpse-unreleased gate is Player.cpp:24152's IsAlive() || !GetCorpse().
func (s *session) grantCreatureKillQuestCredit(ctx context.Context, creatureEntry, creatureType uint32, target combatTarget) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	if s.server.Data != nil {
		if mapInfo, found, err := s.server.Data.Map(target.Map); err == nil && found && mapInfo.IsBattleground() {
			return
		}
	}
	// KillRewarder::_isPvP (KillRewarder.cpp:80-85): a victim whose
	// charmer or owner is a player (charmed creature, guardian,
	// totem — player-owned pets never reach the reward block) and
	// which is not a vehicle grants no kill credit off battlegrounds
	// (_RewardPlayer, KillRewarder.cpp:210-222; the battleground arm
	// is already excluded above). The XP/reputation twin of this gate
	// lives in rewardCreatureKillXP; the owner test is the GUID type
	// (ObjectGuid::IsPlayer), not session resolvability.
	if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID); motion != nil {
		charmerOrOwner := motion.CharmerGUID
		if charmerOrOwner == 0 {
			charmerOrOwner = motionOwnerGUID(motion)
		}
		if procActorIsPlayerGUID(charmerOrOwner) && s.server.getVehicleKit(target.Map, target.InstanceID, target.GUID) == nil {
			return
		}
	}
	if s.groupID == 0 {
		s.creditQuestKills(ctx, creatureEntry, target.GUID)
		s.updateAchievementCriteria(criteriaTypeKillCreatureType, creatureType, 1)
		return
	}
	inDungeon := s.isDungeonMap(target.Map)
	credited := false
	for _, m := range s.server.getGroupSessions(s.groupID) {
		if m == nil || m.player == nil {
			continue
		}
		if m == s {
			credited = true
		} else {
			if m.player.Map != target.Map || m.player.InstanceID != target.InstanceID {
				continue
			}
			mx, my, mz := groupRewardAnchorPos(m)
			if !inDungeon && adjustedDistance3D(distance3D(mx, my, mz, target.X, target.Y, target.Z), groupRewardAnchorReach(m), float64(target.CombatReach)) > s.server.Config.MaxGroupXPDistance {
				continue
			}
		}
		// Quest objectives update only for alive members or dead members
		// whose corpse is not yet released (Player.cpp:24152).
		if m.isDeadOrGhost() && m.player.hasCorpse {
			continue
		}
		m.creditQuestKills(ctx, creatureEntry, target.GUID)
		m.updateAchievementCriteria(criteriaTypeKillCreatureType, creatureType, 1)
	}
	if !credited {
		s.creditQuestKills(ctx, creatureEntry, target.GUID)
		s.updateAchievementCriteria(criteriaTypeKillCreatureType, creatureType, 1)
	}
}

// creditQuestKills runs Player::KilledMonster (Player.cpp:16624): the
// KillCredit1/2 template fan-out, each fanned-out entry running the full
// Player::KilledMonsterCredit (Player.cpp:16637) in turn.
func (s *session) creditQuestKills(ctx context.Context, creatureEntry uint32, victimGUID uint64) {
	if s.player == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	// KillCredit templates redirect credit to another entry.
	var credits [2]int64
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(KillCredit1, 0), COALESCE(KillCredit2, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&credits[0], &credits[1])
	entries := []uint32{creatureEntry}
	for _, credit := range credits {
		if credit > 0 {
			entries = append(entries, uint32(credit))
		}
	}
	for _, entry := range entries {
		s.creditQuestMonsterCredit(ctx, entry, victimGUID)
	}
}

// creditQuestMonsterCredit runs Player::KilledMonsterCredit
// (Player.cpp:16636) for one entry: the timed achievement starts FIRST,
// then the KILL_CREATURE criterion, then the quest loop. It carries no
// KillCredit template fan-out — that belongs to KilledMonster
// (Player.cpp:16624) via creditQuestKills — so the spell-effect, Lua and
// smart-script direct-credit callers land exactly one entry's credit.
func (s *session) creditQuestMonsterCredit(ctx context.Context, entry uint32, victimGUID uint64) {
	if s.player == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	// The killed creature's motion rides the kill criteria so
	// DATA_TYPE_SCRIPT gates can read the target's AI GetData slots
	// (boss-file achievement OnCheck: boss_auriaya.cpp,
	// boss_sjonnir.cpp, boss_king_dred.cpp); nil when the victim is
	// not a live creature motion (DB-side credit callers pass 0).
	victim := s.findCreatureMotion(victimGUID)
	s.startTimedAchievement(timedTypeCreature, entry)
	s.updateAchievementCriteriaWithCreatureTarget(criteriaTypeKillCreature, entry, 1, victim)
	s.creditQuestObjectiveEntries(ctx, []uint32{entry}, victimGUID, false)
}

// creditQuestGOActivation runs Player::KillCreditGO (Player.cpp:16757): the
// CAST-flag arm for gameobject-activate objectives (negative
// RequiredNpcOrGo entries) — no KillCredit template fan-out and no
// raid-group gate (C++ has neither here).
func (s *session) creditQuestGOActivation(ctx context.Context, goEntry uint32, guid uint64) {
	if s.player == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	s.creditQuestObjectiveEntries(ctx, []uint32{goEntry}, guid, true)
}

// creditQuestObjectiveEntries is the shared Player::KilledMonsterCredit /
// Player::KillCreditGO quest loop. goActivate selects the sign of the
// matched RequiredNpcOrGo objectives (negative for gameobject-activate,
// positive for kill credit — each C++ arm skips the other's sign) and the
// SMSG_QUESTUPDATE_ADD_KILL entry form: creature entries are sent raw while
// gameobject ids go out as (-id)|0x80000000
// (Player::SendQuestUpdateAddCreatureOrGo, Player.cpp:17104-17107). The KILL
// and CAST special flags are load-computed from the same nonzero
// RequiredNpcOrGo columns (ObjectMgr.cpp:5004), so objective matching makes
// them vacuous here. The raid-group gate
// (!GetGroup() || !GetGroup()->isRaidGroup() ||
// qInfo->IsAllowedInRaid(GetMap()->GetDifficulty()), Player.cpp:16655)
// applies to kill credit only.
func (s *session) creditQuestObjectiveEntries(ctx context.Context, entries []uint32, guid uint64, goActivate bool) {
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		entry := s.player.QuestLog[slot]
		if entry.QuestID == 0 {
			continue
		}
		// Player::KilledMonsterCredit (Player.cpp:16655) and KillCreditGO
		// (Player.cpp:16757) credit INCOMPLETE quests only; a failed or
		// completed quest's counters never advance.
		if entry.State != 0 {
			continue
		}
		var reqIDs, reqCounts [4]int64
		var questType, questFlags int64
		err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RequiredNpcOrGo1, RequiredNpcOrGo2, RequiredNpcOrGo3, RequiredNpcOrGo4, RequiredNpcOrGoCount1, RequiredNpcOrGoCount2, RequiredNpcOrGoCount3, RequiredNpcOrGoCount4, QuestType, COALESCE(Flags, 0) FROM quest_template WHERE ID = ?", entry.QuestID).Scan(&reqIDs[0], &reqIDs[1], &reqIDs[2], &reqIDs[3], &reqCounts[0], &reqCounts[1], &reqCounts[2], &reqCounts[3], &questType, &questFlags)
		if err != nil {
			continue
		}
		if !goActivate && !s.questAllowedInRaid(uint32(questType), uint32(questFlags)) {
			continue
		}
		progressed := false
		for objective := 0; objective < 4; objective++ {
			required := uint32(reqCounts[objective])
			reqID := reqIDs[objective]
			if required == 0 || reqID == 0 {
				continue
			}
			var want, packetEntry uint32
			if goActivate {
				if reqID > 0 {
					continue
				}
				want = uint32(-reqID)
				packetEntry = want | 0x80000000
			} else {
				if reqID < 0 {
					continue
				}
				want = uint32(reqID)
				packetEntry = want
			}
			match := false
			for _, e := range entries {
				if e == want {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			if uint32(entry.Counters[objective]) >= required {
				continue
			}
			entry.Counters[objective]++
			progressed = true
			update := protocol.NewBuffer(24)
			update.WriteU32(entry.QuestID)
			update.WriteU32(packetEntry)
			update.WriteU32(uint32(entry.Counters[objective]))
			update.WriteU32(required)
			update.WriteU64(guid)
			_ = s.write(uint16(protocol.OpcodeSMSG_QUESTUPDATE_ADD_KILL), update.Bytes(), true)
			countColumn := "mobcount" + string(rune('1'+objective))
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_queststatus SET "+countColumn+" = ? WHERE guid = ? AND quest = ?", int64(entry.Counters[objective]), s.playerGUID, entry.QuestID)
		}
		if !progressed {
			continue
		}
		s.player.QuestLog[slot] = entry
		s.sendPlayerQuestLogUpdate(slot)
		if s.questObjectivesComplete(ctx, entry.QuestID, entry) {
			// Player::KilledMonsterCredit (Player.cpp:16636): completion
			// runs through Player::CompleteQuest — C++ sends no
			// SMSG_QUESTUPDATE_COMPLETE here (Player::SendQuestComplete
			// fires only from Player::AreaExploredOrEventHappens,
			// Player.cpp:16518), so none rides along.
			entry.State = questCompleteStateFlag(questStatusComplete)
			s.player.QuestLog[slot] = entry
			s.completeQuest(ctx, entry.QuestID)
		}
	}
}

// questObjectivesComplete checks kill and item objectives against the log
// entry and character inventory.
func (s *session) questObjectivesComplete(ctx context.Context, questID uint32, entry questLogEntry) bool {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var reqIDs, reqCounts [4]int64
	var itemIDs, itemCounts [6]int64
	var requiredPlayerKills, timeLimit, requiredMoney, repFaction, repValue int64
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RequiredNpcOrGo1, RequiredNpcOrGo2, RequiredNpcOrGo3, RequiredNpcOrGo4, RequiredNpcOrGoCount1, RequiredNpcOrGoCount2, RequiredNpcOrGoCount3, RequiredNpcOrGoCount4, RequiredItemId1, RequiredItemId2, RequiredItemId3, RequiredItemId4, RequiredItemId5, RequiredItemId6, RequiredItemCount1, RequiredItemCount2, RequiredItemCount3, RequiredItemCount4, RequiredItemCount5, RequiredItemCount6, RequiredPlayerKills, TimeLimit, RewOrReqMoney, RepObjectiveFaction, RepObjectiveValue FROM quest_template WHERE ID = ?", questID).Scan(&reqIDs[0], &reqIDs[1], &reqIDs[2], &reqIDs[3], &reqCounts[0], &reqCounts[1], &reqCounts[2], &reqCounts[3], &itemIDs[0], &itemIDs[1], &itemIDs[2], &itemIDs[3], &itemIDs[4], &itemIDs[5], &itemCounts[0], &itemCounts[1], &itemCounts[2], &itemCounts[3], &itemCounts[4], &itemCounts[5], &requiredPlayerKills, &timeLimit, &requiredMoney, &repFaction, &repValue)
	if err != nil {
		return false
	}
	var specialFlags int64
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
	for objective := 0; objective < 4; objective++ {
		if reqCounts[objective] > 0 && uint32(entry.Counters[objective]) < uint32(reqCounts[objective]) {
			return false
		}
	}
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		for index := 0; index < 6; index++ {
			if itemIDs[index] == 0 || itemCounts[index] == 0 {
				continue
			}
			var have int64
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ?", s.playerGUID, itemIDs[index]).Scan(&have)
			if have < itemCounts[index] {
				return false
			}
		}
	}
	if requiredPlayerKills > 0 && int64(entry.PlayerCount) < requiredPlayerKills || timeLimit > 0 && entry.Timer == 0 || specialFlags&0x02 != 0 && !entry.Explored {
		return false
	}
	if requiredMoney < 0 && (s.player == nil || int64(s.player.Money) < -requiredMoney) {
		return false
	}
	if repFaction > 0 && s.player != nil {
		standing := int64(0)
		for _, reputation := range s.player.Reputations {
			if int64(reputation.FactionID) == repFaction {
				standing = int64(totalReputationStanding(reputation))
				break
			}
		}
		if standing < repValue {
			return false
		}
	}
	return true
}

// handleEffectKillCredit processes SPELL_EFFECT_KILL_CREDIT (90).
// Mirrors TrinityCore Spell::EffectKillCreditPersonal (SpellEffects.cpp:5253-5261):
// effect 90 credits the single target player via Player::KilledMonsterCredit
// (Player.cpp:16636) — no group iteration, no Burn Body special-case (those
// belong to effect 134, handleEffectKillCreditGroup).
func (s *session) handleEffectKillCredit(ctx context.Context, targetGUID uint64, miscValue int32) {
	if s == nil || s.player == nil {
		return
	}
	var entry uint32
	if miscValue > 0 {
		entry = uint32(miscValue)
	}
	if entry == 0 {
		return
	}

	// Spell::EffectKillCreditPersonal requires a player unit target
	// (SpellEffects.cpp:5258).
	targetSess := s.resolveKillCreditTarget(targetGUID)
	if targetSess == nil {
		return
	}
	targetSess.grantKillCreditMonster(ctx, entry, 0)
}

// resolveKillCreditTarget resolves the player session for a kill-credit
// target GUID: the caster's own session when the target is the caster or
// unset, else the online session holding that player GUID.
func (s *session) resolveKillCreditTarget(targetGUID uint64) *session {
	var targetSess *session
	if targetGUID == 0 || targetGUID == s.playerGUID {
		targetSess = s
	} else if s.server != nil {
		targetSess = s.server.findSessionByGUID(targetGUID)
	}
	if targetSess == nil || targetSess.player == nil {
		return nil
	}
	return targetSess
}

// grantKillCreditMonster runs Player::KilledMonsterCredit (Player.cpp:16636):
// the timed achievement and the KILL_CREATURE criterion run before the quest
// loop for the single entry — no KillCredit template fan-out (that is
// KilledMonster's, Player.cpp:16624). The real_entry-via-creature-GUID arm
// is vacuous here — C++ passes the player target as pRewardSource, so
// creature_guid is empty and real_entry == entry.
func (m *session) grantKillCreditMonster(ctx context.Context, entry uint32, targetGUID uint64) {
	m.creditQuestMonsterCredit(ctx, entry, targetGUID)
}

// handleEffectKillCreditGroup processes SPELL_EFFECT_KILL_CREDIT group variant (134).
// Mirrors TrinityCore Spell::EffectKillCredit (SpellEffects.cpp:5264-5280)
// plus the Player::RewardPlayerAndGroupAtEvent (Player.cpp:24132-24158) and
// Player::KilledMonsterCredit (Player.cpp:16636) tails it calls.
// creatureEntry is the effect's MiscValue, with the Burn Body (42793)
// special-case entry 24008 (Fallen Combatant). Grouped: every member at
// Player::IsAtGroupRewardDistance of the target player (same map and
// instance, dungeon-always, else within MaxGroupXPDistance /
// CONFIG_GROUP_XP_DISTANCE, dead members anchored on their corpse via
// groupRewardAnchorPos — Player.cpp:24165-24166) gets the credit, but only
// while alive or not yet released (Player.cpp:24152). Solo: the target
// player gets it directly.
func (s *session) handleEffectKillCreditGroup(ctx context.Context, targetGUID uint64, spellID uint32, miscValue int32) {
	if s == nil || s.player == nil {
		return
	}
	entry := uint32(0)
	if miscValue > 0 {
		entry = uint32(miscValue)
	}
	if entry == 0 && spellID == 42793 { // Burn Body
		entry = 24008 // Fallen Combatant
	}
	if entry == 0 {
		return
	}

	// Spell::EffectKillCredit requires a player unit target
	// (SpellEffects.cpp:5269).
	targetSess := s.resolveKillCreditTarget(targetGUID)
	if targetSess == nil {
		return
	}

	if targetSess.groupID == 0 || targetSess.server == nil {
		targetSess.grantKillCreditMonster(ctx, entry, 0)
		return
	}
	tx, ty, tz := targetSess.player.X, targetSess.player.Y, targetSess.player.Z
	dungeon := targetSess.isDungeonMap(targetSess.player.Map)
	for _, m := range targetSess.server.getGroupSessions(targetSess.groupID) {
		if m == nil || m.player == nil {
			continue
		}
		if m.player.Map != targetSess.player.Map || m.player.InstanceID != targetSess.player.InstanceID {
			continue
		}
		mx, my, mz := groupRewardAnchorPos(m)
		if !dungeon && adjustedDistance3D(distance3D(mx, my, mz, tx, ty, tz), groupRewardAnchorReach(m), float64(targetSess.player.CombatReach)) > targetSess.server.Config.MaxGroupXPDistance {
			continue
		}
		if m.isDeadOrGhost() && m.player.hasCorpse {
			continue
		}
		m.grantKillCreditMonster(ctx, entry, 0)
	}
}

// applyLevelUp runs one Player::GiveLevel step (Player.cpp:2694-2795): the
// level increment, reach-level criteria, stat recalculation, SMSG_LEVELUP_INFO
// with health/power/stat deltas, skill/talent updates, pet sync, level-reward
// mail, DB persist, and the level-changed hook. oldHP/oldMana are the
// pre-level MaxHealth/MaxPowers[0] used for the packet deltas.
func (s *session) applyLevelUp(ctx context.Context, oldHP, oldMana uint32) {
	oldStats := s.player.Stats
	oldLevel := s.player.Level
	s.player.Level++
	// Player::GiveLevel (Player.cpp:2747) calls InitGlyphsForLevel on
	// every level-up, so crossing 15/30/50/70/80 unlocks glyph slots
	// immediately instead of waiting for a relog. GlyphsEnabled is
	// recomputed from 0, matching the C++ SET (not OR) semantics.
	s.player.GlyphsEnabled = 0
	s.loadGlyphFields(s.player)
	// Player::GiveLevel (Player.cpp:2745) recomputes free points via
	// InitTalentForLevel, so a script-set override is dropped and the
	// derived new-level total reads back.
	s.player.FreeTalentPointsOverrideSet = false
	// InitTalentForLevel calls SetFreeTalentPoints(talentPointsForLevel -
	// used) on the normal arm (Player.cpp:2833) — fire event 16 with the
	// new-level total.
	s.fireTalentPointsChanged(ctx)
	// Player::GiveLevel (Player.cpp:2730) zeroes the level played-time
	// counter; flush the lazy accumulator first so pre-level-up seconds
	// stay on the old level instead of leaking into the new one.
	s.updatePlayedTime(time.Now())
	s.player.LevelPlayedTime = 0
	s.setAchievementCriteria(criteriaTypeReachLevel, uint32(s.player.Level), uint32(s.player.Level))
	// AutoBalance_PlayerScript::OnLevelChanged (AutoBalance.cpp).
	s.autoBalanceOnLevelChanged()
	_ = s.calculatePlayerStats(ctx, s.player)
	s.player.Health = s.player.MaxHealth
	if len(s.player.MaxPowers) > 0 {
		s.player.Powers[0] = s.player.MaxPowers[0]
	}
	healthDelta := uint32(0)
	if s.player.MaxHealth > oldHP {
		healthDelta = s.player.MaxHealth - oldHP
	}
	manaDelta := uint32(0)
	if s.player.MaxPowers[0] > oldMana {
		manaDelta = s.player.MaxPowers[0] - oldMana
	}
	// SMSG_LEVELUP_INFO: 56 bytes (level, healthDelta, 7 powerDeltas, 5 statDeltas)
	levelPacket := protocol.NewBuffer(56)
	levelPacket.WriteU32(uint32(s.player.Level))
	levelPacket.WriteU32(healthDelta)
	levelPacket.WriteU32(manaDelta) // PowerDelta[0] (Mana)
	for i := 1; i < 7; i++ {
		levelPacket.WriteU32(0) // PowerDelta[1..6]
	}
	for i := 0; i < 5; i++ {
		statDelta := uint32(0)
		if s.player.Stats[i] > oldStats[i] {
			statDelta = s.player.Stats[i] - oldStats[i]
		}
		levelPacket.WriteU32(statDelta) // StatDelta[0..4]: Str, Agi, Sta, Int, Spi
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_LEVELUP_INFO), levelPacket.Bytes(), true)
	// Player::GiveLevel (Player.cpp:2736, 2751-2752): UpdateSkillsForLevel
	// rescales level-range skill maxes (and maximizes values under
	// AlwaysMaxSkillForLevel / the ALWAYS_MAX_VALUE flag), and
	// AlwaysMaxWeaponSkill maximizes all weapon skills on level-up. A
	// defense value change refreshes the defense bonuses.
	defenseChanged := s.updateSkillsForLevel(ctx, s.player)
	if s.server != nil && s.server.Config.AlwaysMaxWeaponSkill {
		if s.maximizeWeaponSkillsToMax(ctx, s.player) {
			defenseChanged = true
		}
	}
	if defenseChanged {
		_ = s.calculatePlayerStats(ctx, s.player)
		s.sendPlayerUpdate()
	}
	if s.player.Level >= 10 {
		_ = s.sendTalentsInfo(false)
	}
	s.updatePetOnLevelUp(ctx)
	// Reference: Player::GiveLevel mails level rewards from mail_level_reward
	// (Player.cpp:2768) once per reached level.
	s.sendLevelUpMail(ctx, s.player.Level)
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET level = ?, xp = ?, health = ? WHERE guid = ?", s.player.Level, s.player.XP, s.player.Health, s.playerGUID)
		for _, sk := range s.player.Skills {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_skills SET max = ? WHERE guid = ? AND skill = ?", sk.Max, s.playerGUID, sk.Skill)
		}
	}
	// Player::GiveLevel (Player.cpp:2787): OnPlayerLevelChanged fires once
	// per level gained, after the level-up processing.
	s.fireLevelChangedHook(ctx, oldLevel)
}
