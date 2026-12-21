package world

import (
	"context"
	"sort"
)

// nearestTargetCandidate is one unit in the SelectNearestTarget pool:
// a player session or a creature motion on the caller's map/instance,
// snapshotted before the gate evaluation so no lock is held across
// the faction/detect helpers (findSessionByGUID takes sessionsMu,
// which is never taken under motionMu).
type nearestTargetCandidate struct {
	guid       uint64
	isPlayer   bool
	x, y, z    float32
	reach      float32
	unitFlags  uint32
	faction    uint32
	creatureTp uint32
	level      uint32
	dead       bool
	isGM       bool
	evading    bool
	feignDeath bool
	detected   int32
	sess       *session
	motion     *creatureMotion
	adjDist    float32 // GetDistance: exact 3D minus both reaches, floored at 0
	exactDist  float32
}

// selectNearestTargetCandidates snapshots the unit pool on the
// caller's map/instance: every world-ready player session plus every
// creature motion except the caller itself. C++ visits grid cells
// (Cell::VisitAllObjects); Go has no grid, so the whole instance is
// the search space and the distance gate does the narrowing — the
// smartTargets precedent.
func (s *Server) selectNearestTargetCandidates(caller *creatureMotion) []nearestTargetCandidate {
	if s == nil || caller == nil {
		return nil
	}
	ownReach := caller.combatReachOrDefault()
	var out []nearestTargetCandidate
	s.sessionsMu.RLock()
	var sessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil &&
			sess.player.Map == caller.Map && sess.player.InstanceID == caller.InstanceID {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		pl := sess.player
		reach := pl.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		exact := float32(distance3D(caller.X, caller.Y, caller.Z, pl.X, pl.Y, pl.Z))
		adj := exact - ownReach - reach
		if adj < 0 {
			adj = 0
		}
		out = append(out, nearestTargetCandidate{
			guid: sess.playerGUID, isPlayer: true,
			x: pl.X, y: pl.Y, z: pl.Z, reach: reach,
			unitFlags: pl.UnitFlags | unitFlagPlayerControlled,
			faction:   sess.effectiveFactionTemplate(pl.Race),
			level:     uint32(pl.Level),
			dead:      (pl.Health == 0 && pl.MaxHealth > 0) || pl.PlayerFlags&playerFlagGhost != 0,
			isGM:      (pl.ExtraFlags&playerExtraGMOn != 0) || (pl.PlayerFlags&playerFlagGM != 0),
			detected:  sess.totalAuraModifier(spellAuraModDetectedRange),
			sess:      sess, adjDist: adj, exactDist: exact,
		})
	}
	s.motionMu.Lock()
	for guid, m := range s.motionMapLocked(caller.Map, caller.InstanceID) {
		if m == nil || guid == caller.GUID || m.GUID != guid {
			continue
		}
		reach := m.combatReachOrDefault()
		exact := float32(distance3D(caller.X, caller.Y, caller.Z, m.X, m.Y, m.Z))
		adj := exact - ownReach - reach
		if adj < 0 {
			adj = 0
		}
		out = append(out, nearestTargetCandidate{
			guid: m.GUID, x: m.X, y: m.Y, z: m.Z, reach: reach,
			unitFlags: m.UnitFlags, faction: m.Faction,
			creatureTp: m.CreatureType, level: m.Level,
			dead: m.Health == 0, evading: m.Evading,
			feignDeath: m.UnitFlags2&unitFlag2FeignDeath != 0,
			motion:     m, adjDist: adj, exactDist: exact,
		})
	}
	s.motionMu.Unlock()
	// The C++ check narrows m_range to each accepted unit's
	// GetDistance, so the winner is the reach-adjusted nearest among
	// gate-passing units regardless of visit order (equal adjusted
	// distances never replace: IsInDist is strict). Sorting by
	// adjusted distance (GUID tie-break for determinism) and taking
	// the first gate-passing candidate is that same winner.
	sort.Slice(out, func(i, j int) bool {
		if out[i].adjDist != out[j].adjDist {
			return out[i].adjDist < out[j].adjDist
		}
		return out[i].guid < out[j].guid
	})
	return out
}

// creatureValidAttackTarget is WorldObject::IsValidAttackTarget
// (Object.cpp:2930-3080) in its no-spell form for a creature caller
// against one snapshotted candidate. The flag/dead/GM/immunity arms
// run inline; the faction tail reuses the explicit-target twins
// (creatureAttackPlayerPasses / creatureAttackCreaturePasses).
// DELTAS: UNIT_STATE_UNATTACKABLE has no Go state; CanSeeOrDetect
// rides the phase gate plus the sight invisibility/stealth legs
// (sight-range, ghost-team and vehicle-accessory legs stay out, as
// on the spell-gate path); forced reputation ranks have no model.
func (s *Server) creatureValidAttackTarget(caller *creatureMotion, cand nearestTargetCandidate) bool {
	if s == nil || caller == nil || cand.guid == 0 || cand.guid == caller.GUID {
		return false
	}
	if cand.isGM {
		return false
	}
	// CanSeeOrDetect (Object.cpp:2952-2955): phase first, then the
	// invisibility/stealth detect legs.
	if cand.isPlayer {
		if s.spellGateCreatureNeverSeesPlayer(caller, cand.sess) {
			return false
		}
		if s.creatureSightInvisibilityBlocked(caller, cand.sess) {
			return false
		}
		if !s.creatureSightCanDetectStealthOfPlayer(caller, cand.sess, cand.exactDist) {
			return false
		}
	} else {
		if cand.motion == nil || s.spellGateCreatureNeverSeesCreature(caller, cand.motion) {
			return false
		}
		if !s.creatureSightCanDetectCreature(caller, cand.motion) {
			return false
		}
	}
	if cand.dead {
		return false
	}
	if cand.unitFlags&unitFlagNotSelectable != 0 {
		return false
	}
	if cand.unitFlags&(unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return false
	}
	callerPC := caller.UnitFlags&unitFlagPlayerControlled != 0
	candPC := cand.unitFlags&unitFlagPlayerControlled != 0
	if !callerPC && cand.unitFlags&unitFlagImmuneToNPC != 0 {
		return false
	}
	if !candPC && caller.UnitFlags&unitFlagImmuneToNPC != 0 {
		return false
	}
	if callerPC && cand.unitFlags&unitFlagImmuneToPC != 0 {
		return false
	}
	if candPC && caller.UnitFlags&unitFlagImmuneToPC != 0 {
		return false
	}
	// Faction tail. The affecting player is the caller's player
	// charmer/owner when player-controlled (GetAffectingPlayer).
	var attacker *session
	if callerPC {
		ownerGUID := caller.CharmerGUID
		if ownerGUID == 0 {
			ownerGUID = caller.OwnerGUID
		}
		if ownerGUID != 0 && procActorIsPlayerGUID(ownerGUID) {
			attacker = s.findSessionByGUID(ownerGUID)
		}
	}
	if cand.isPlayer {
		// TREAT_AS_RAID_UNIT caller arm (Object.cpp:3055-3057): the
		// CvC early return never fires against a player, so a
		// raid-unit caller selects no player.
		if caller.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0 {
			return false
		}
		return s.creatureAttackPlayerPasses(caller, attacker, cand.sess)
	}
	return s.creatureAttackCreaturePasses(caller, attacker, cand.motion)
}

// selectNearestTarget mirrors Creature::SelectNearestTarget
// (Creature.cpp:2362-2372) with NearestHostileUnitCheck
// (GridNotifiers.h:1162-1190): the nearest hostile unit within dist
// (0 reads MAX_VISIBILITY_DISTANCE = SIZE_OF_GRIDS = 533.3333,
// ObjectDefines.h:28, GridDefines.h:38), regardless of threat list.
// The range gate is IsWithinDistInMap (strict, both combat reaches
// added, InSamePhase inside the phase leg of IsValidAttackTarget's
// CanSeeOrDetect); the winner is the reach-adjusted nearest.
func (s *Server) selectNearestTarget(caller *creatureMotion, dist float32, playerOnly bool) (uint64, bool) {
	if dist == 0 {
		dist = 533.3333
	}
	for _, cand := range s.selectNearestTargetCandidates(caller) {
		if cand.adjDist >= dist {
			break
		}
		if playerOnly && !cand.isPlayer {
			continue
		}
		if !s.creatureValidAttackTarget(caller, cand) {
			continue
		}
		return cand.guid, cand.isPlayer
	}
	return 0, false
}

// selectNearestTargetInAttackDistance mirrors
// Creature::SelectNearestTargetInAttackDistance (Creature.cpp:
// 2375-2388) with NearestHostileUnitInAttackDistanceCheck
// (GridNotifiers.h:1192-1226): dist beyond MAX_VISIBILITY_DISTANCE
// resets to ATTACK_DISTANCE (5.0, ObjectDefines.h:25); a positive
// dist forces the IsValidAttackTarget arm, dist 0 runs
// CanStartAttack(u, false) over an unbounded range. CanSeeOrDetect
// gates both arms (inside IsValidAttackTarget on the forced arm,
// explicit on the CanStartAttack arm, whose twin carries no detect
// leg of its own).
func (s *Server) selectNearestTargetInAttackDistance(ctx context.Context, caller *creatureMotion, dist float32) (uint64, bool) {
	if dist > 533.3333 {
		dist = 5.0
	}
	force := dist != 0
	rangeLimit := dist
	if !force {
		rangeLimit = 9999
	}
	for _, cand := range s.selectNearestTargetCandidates(caller) {
		if cand.adjDist >= rangeLimit {
			break
		}
		if force {
			if !s.creatureValidAttackTarget(caller, cand) {
				continue
			}
			return cand.guid, cand.isPlayer
		}
		target := creatureAttackTarget{
			ok: true, isPlayer: cand.isPlayer, guid: cand.guid,
			level: cand.level, detected: cand.detected,
			x: cand.x, y: cand.y, z: cand.z,
			unitFlags: cand.unitFlags, faction: cand.faction,
			creatureType:     cand.creatureTp,
			playerControlled: cand.unitFlags&unitFlagPlayerControlled != 0,
			dead:             cand.dead, isGM: cand.isGM,
			feignDeath: cand.feignDeath, evading: cand.evading,
			combatReach: cand.reach, sess: cand.sess, victim: cand.motion,
		}
		if cand.isPlayer && cand.sess != nil && cand.sess.player != nil {
			target.pos = playerPos{
				Map: caller.Map, InstanceID: caller.InstanceID,
				X: cand.x, Y: cand.y, Z: cand.z, GUID: cand.guid,
				Race: cand.sess.player.Race, Class: cand.sess.player.Class,
				Level:           cand.sess.player.Level,
				FactionTemplate: cand.faction,
				Reputations:     playerReputationMap(cand.sess.player.Reputations),
				Sess:            cand.sess,
			}
			target.feignDeath = cand.sess.hasAuraType(spellAuraFeignDeath)
		}
		if !s.creatureCanStartAttack(ctx, caller, target, false) {
			continue
		}
		// Explicit CanSeeOrDetect (GridNotifiers.h:1208-1209).
		if cand.isPlayer {
			if s.spellGateCreatureNeverSeesPlayer(caller, cand.sess) ||
				s.creatureSightInvisibilityBlocked(caller, cand.sess) ||
				!s.creatureSightCanDetectStealthOfPlayer(caller, cand.sess, cand.exactDist) {
				continue
			}
		} else if cand.motion == nil || s.spellGateCreatureNeverSeesCreature(caller, cand.motion) ||
			!s.creatureSightCanDetectCreature(caller, cand.motion) {
			continue
		}
		return cand.guid, cand.isPlayer
	}
	return 0, false
}

// luaNearestTargetObject resolves a selector verdict to the Lua unit
// object: the player object for a player pick, the motion creature
// object for a creature pick, nil when nothing was selected.
func (s *Server) luaNearestTargetObject(caller *creatureMotion, guid uint64, isPlayer bool) any {
	if guid == 0 || caller == nil {
		return nil
	}
	if isPlayer {
		if player := s.findPlayer(guid); player != nil {
			return player
		}
		return nil
	}
	if target := s.findCreatureMotion(caller.Map, caller.InstanceID, guid); target != nil {
		return s.luaMotionCreature(target)
	}
	return nil
}
