package world

import (
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// UNIT_STATE_CONTROLLED (Unit.h:251) is CONFUSED | STUNNED | FLEEING —
// ROOT is not in it, so SetControlled apply CastStops for stun, confuse
// and fear, but not for root.
const unitStateControlled = unitStateStunned | unitStateConfused | unitStateFleeing

// castStopCreature is the CastStop leg Unit::SetControlled (Unit.cpp:11492)
// and Unit::SetStunned (Unit.cpp:11616) share: interrupt the non-melee
// casts, and when no arm reports, clear the plain CastingUntil gate and
// the pending cast (the interrupt helper only clears state for arms it
// reports). Takes no lock across the interrupt itself.
func (s *Server) castStopCreature(m *creatureMotion) {
	if s == nil || m == nil {
		return
	}
	interrupted := s.interruptCreatureNonMeleeCasts(m)
	s.motionMu.Lock()
	if len(interrupted) == 0 {
		m.CastingUntil = time.Time{}
		s.cancelPendingCreatureCast(m)
	}
	s.motionMu.Unlock()
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(m, arm)
	}
}

// sendCreatureMeleeAttackStop is the SendMeleeAttackStop leg of
// Unit::SetControlled (Unit.cpp:11528, :11545) for CONFUSED and FLEEING
// apply: SMSG_ATTACK_STOP to the visible set, without dropping the
// victim — C++ only clears the MELEE_ATTACKING bit, the victim stays
// for the clear-side restore. Sent even with no victim:
// SendMeleeAttackStop defaults its victim to null (Unit.h:827), so the
// stop names no victim even when the creature still has a target.
func (s *Server) sendCreatureMeleeAttackStop(m *creatureMotion) {
	if s == nil || m == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	x, y, z, phase := m.X, m.Y, m.Z, m.PhaseMask
	s.motionMu.Unlock()
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(guid, 0, false), mapID, instanceID, x, y, z, phase)
}

// setControlledCreature mirrors Unit::SetControlled (Unit.cpp:11484-11564)
// for creatures. Apply early-returns on an already-set state, CastStops
// for CONTROLLED states, adds the state bit, then runs the per-state leg
// with its stun gates (ROOT/CONFUSED skip while stunned, FLEEING skips
// while stunned or confused); CONFUSED/FLEEING also stop the melee swing.
// Remove early-returns while the matching MOD_* aura holds the state
// (ROOT additionally while seated on a vehicle or movement-template
// rooted), clears the bit, runs the per-state clear leg, then re-applies
// any state an aura still holds (ApplyControlStatesIfNeeded).
func (s *Server) setControlledCreature(m *creatureMotion, apply bool, state uint32) {
	if s == nil || m == nil {
		return
	}
	if apply {
		if s.creatureUnitStateHas(m, state) {
			return
		}
		if state&unitStateControlled != 0 {
			s.castStopCreature(m)
		}
		s.creatureUnitStateAdd(m, state)
		switch state {
		case unitStateStunned:
			s.setStunnedCreature(m, true)
		case unitStateRoot:
			if !s.creatureUnitStateHas(m, unitStateStunned) {
				s.setRootedCreature(m, true)
			}
		case unitStateConfused:
			if !s.creatureUnitStateHas(m, unitStateStunned) {
				// ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
				// (Unit.cpp:11507) ahead of SendMeleeAttackStop:
				// the inverted suppression latch is that bit.
				s.motionMu.Lock()
				m.MeleeAttackSuppressed = true
				s.motionMu.Unlock()
				s.sendCreatureMeleeAttackStop(m)
				s.setCreatureConfused(m, true)
			}
		case unitStateFleeing:
			if !s.creatureUnitStateHas(m, unitStateStunned|unitStateConfused) {
				// ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
				// (Unit.cpp:11516), the confused arm's twin.
				s.motionMu.Lock()
				m.MeleeAttackSuppressed = true
				s.motionMu.Unlock()
				s.sendCreatureMeleeAttackStop(m)
				s.setCreatureFeared(m, true)
			}
		}
		return
	}
	key := creatureAuraKeyForMotion(m)
	switch state {
	case unitStateStunned:
		if s.creatureHasAuraType(key, spellAuraModStun) {
			return
		}
		s.creatureUnitStateClear(m, state)
		s.setStunnedCreature(m, false)
	case unitStateRoot:
		s.motionMu.Lock()
		vehicleGUID, moveRooted := m.VehicleGUID, m.MoveRooted
		s.motionMu.Unlock()
		if s.creatureHasAuraType(key, spellAuraModRoot) || vehicleGUID != 0 || moveRooted {
			return
		}
		s.creatureUnitStateClear(m, state)
		s.setRootedCreature(m, false)
	case unitStateConfused:
		if s.creatureHasAuraType(key, spellAuraModConfuse) {
			return
		}
		s.creatureUnitStateClear(m, state)
		s.restoreCreatureMeleeAttacking(m, unitStateFleeing)
		s.setCreatureConfused(m, false)
	case unitStateFleeing:
		if s.creatureHasAuraType(key, spellAuraModFear) {
			return
		}
		s.creatureUnitStateClear(m, state)
		s.restoreCreatureMeleeAttacking(m, unitStateConfused)
		s.setCreatureFeared(m, false)
	default:
		return
	}
	s.applyControlStatesIfNeededCreature(m)
}

// restoreCreatureMeleeAttacking is the remove-side twin of the
// dispatch apply arms' ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
// (Unit.cpp:11507, :11516). C++ SetControlled remove re-adds nothing:
// the bit returns on the next Attack(victim, true) toggle
// (Unit.cpp:5691-5696) and AttackerStateUpdate never gates on it
// (UNIT_STATE_CANNOT_AUTOATTACK does, Unit.h:253). Go's inverted
// latch DOES gate the swing (creaturemotion.go melee arm), so
// leaving it set would silence the creature past the fear/confuse
// until a re-engage reset; the restore here is that re-engage,
// gated on the other control state not still holding. The latch
// has other owners (Attack(victim, false), lua_unit_combat.go) with
// no refcount, so a pre-existing script suppression is not
// distinguishable and this restore clears it too -- the minimal
// safe leg until the slot grows an owner count.
func (s *Server) restoreCreatureMeleeAttacking(m *creatureMotion, otherState uint32) {
	if s == nil || m == nil || s.creatureUnitStateHas(m, otherState) {
		return
	}
	s.motionMu.Lock()
	m.MeleeAttackSuppressed = false
	s.motionMu.Unlock()
}

// applyControlStatesIfNeededCreature mirrors
// Unit::ApplyControlStatesIfNeeded (Unit.cpp:11566-11580): a unit state
// may already be cleared while its aura still holds it, so each state
// is re-applied when the state bit or the matching aura type is present.
func (s *Server) applyControlStatesIfNeededCreature(m *creatureMotion) {
	if s == nil || m == nil {
		return
	}
	key := creatureAuraKeyForMotion(m)
	if s.creatureUnitStateHas(m, unitStateStunned) || s.creatureHasAuraType(key, spellAuraModStun) {
		s.setStunnedCreature(m, true)
	}
	if s.creatureUnitStateHas(m, unitStateRoot) || s.creatureHasAuraType(key, spellAuraModRoot) {
		s.setRootedCreature(m, true)
	}
	if s.creatureUnitStateHas(m, unitStateConfused) || s.creatureHasAuraType(key, spellAuraModConfuse) {
		s.setCreatureConfusedForce(m)
	}
	if s.creatureUnitStateHas(m, unitStateFleeing) || s.creatureHasAuraType(key, spellAuraModFear) {
		s.setCreatureFearedForce(m)
	}
}

// stopCreatureSpline is the StopMoving leg of Unit::SetStunned /
// Unit::SetRooted (Unit.cpp:11600, :11665): halt the in-flight spline
// at the current position (the SMSG_MONSTER_MOVE stop broadcast).
func (s *Server) stopCreatureSpline(m *creatureMotion) {
	if s == nil || m == nil {
		return
	}
	s.motionMu.Lock()
	// ClearUnitState(UNIT_STATE_MOVING) (Unit.cpp:10501) drops the
	// script-added _MOVE bits whether or not a spline is in flight —
	// StopMoving clears the state unconditionally, the spline stop is
	// the conditional half. The live bits fold from Moving.
	m.ScriptUnitState &^= unitStateRoamingMove | unitStateConfusedMove | unitStateFleeingMove | unitStateChaseMove | unitStateFollowMove | unitStateFollowFormationMove
	if !m.Moving {
		s.motionMu.Unlock()
		return
	}
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	phase, transportGUID := m.PhaseMask, m.TransportGUID
	// UpdateSplinePosition (Unit.cpp:10508-10509): halt at the current
	// interpolated point, not the launch destination in m.X/Y/Z.
	now := time.Now()
	finalized := !now.Before(m.MoveEnds)
	x, y, z := creatureSplinePosition(m, now)
	m.X, m.Y, m.Z = x, y, z
	m.Moving = false
	m.MoveEnds = time.Time{}
	if m.ScriptMoveType == movementGeneratorChase {
		m.ScriptMoveType = 0
	}
	s.motionMu.Unlock()
	// A finalized spline stops with no packet (Unit.cpp:10504).
	if !finalized {
		s.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
	}
}

// setStunnedCreature is the Unit::SetStunned body (Unit.cpp:11582-11647)
// for creatures: the state slot itself is owned by setControlledCreature
// (creatureUnitStateAdd/Clear), this is the flag / target / movement /
// packet leg. Apply clears the visual target, sets UNIT_FLAG_STUNNED,
// stops the spline and sends SMSG_SPLINE_MOVE_ROOT, then CastStops.
// Remove restores the victim target while alive, keeps the flag when
// the charmer/owner player is mounted (a disabled pet interface), and
// sends SMSG_SPLINE_MOVE_UNROOT only while not rooted.
func (s *Server) setStunnedCreature(m *creatureMotion, apply bool) {
	if s == nil || m == nil {
		return
	}
	if apply {
		s.motionMu.Lock()
		if m.RootTimes > 0 {
			m.RootTimes++
		}
		m.UnitFlags |= unitFlagStunned
		m.UnitFlagsKnown = true
		mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
		x, y, z, phase := m.X, m.Y, m.Z, m.PhaseMask
		flags := m.UnitFlags
		s.motionMu.Unlock()
		s.clearCreatureVisualTarget(m)
		s.stopCreatureSpline(m)
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldFlags: flags})
		s.sendCreatureSplineMoveRoot(mapID, instanceID, guid, x, y, z, phase)
		s.castStopCreature(m)
		return
	}
	s.motionMu.Lock()
	alive := m.Health > 0
	victim := uint64(0)
	if alive {
		if m.ThreatMgr != nil {
			victim = m.ThreatMgr.GetCurrentVictim()
		}
		if victim == 0 {
			victim = m.TargetGUID
		}
	}
	ownerGUID := creatureCharmerOrOwnerGUID(m)
	s.motionMu.Unlock()
	// Don't remove UNIT_FLAG_STUNNED for a pet when its owner is mounted
	// (disabled pet interface, Unit.cpp:11624-11626). C++ IsMounted is
	// the UNIT_FLAG_MOUNT flag read (Unit.h:932), not the mounted aura.
	mounted := false
	if ownerGUID != 0 {
		if owner := s.findSessionByGUID(ownerGUID); owner != nil && owner.player != nil &&
			owner.player.UnitFlags&unitFlagMount != 0 {
			mounted = true
		}
	}
	s.motionMu.Lock()
	if !mounted {
		m.UnitFlags &^= unitFlagStunned
		m.UnitFlagsKnown = true
	}
	flags := m.UnitFlags
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	x, y, z, phase := m.X, m.Y, m.Z, m.PhaseMask
	s.motionMu.Unlock()
	if victim != 0 {
		// SetTarget(GetCurrentVictim) is the virtual Creature::SetTarget:
		// a live spell focus diverts it (Creature.cpp:3223-3224).
		s.motionMu.Lock()
		visual := creatureSetTargetLocked(m, victim)
		s.motionMu.Unlock()
		if visual {
			s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
				map[int]uint32{unitFieldTarget: uint32(victim), unitFieldTarget + 1: uint32(victim >> 32)})
		}
	}
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
		map[int]uint32{unitFieldFlags: flags})
	if !s.creatureUnitStateHas(m, unitStateRoot) {
		// ++m_rootTimes (Unit.cpp:11635): the player packet writes
		// the incremented counter; creatures send no counter, but
		// the per-unit counter increments on unroot regardless.
		s.motionMu.Lock()
		m.RootTimes++
		s.motionMu.Unlock()
		s.sendCreatureSplineMoveUnroot(mapID, instanceID, guid, x, y, z, phase)
	}
}

// setRootedCreature is the Unit::SetRooted body (Unit.cpp:11649-11699)
// for creatures: the state slot itself is owned by setControlledCreature,
// this is the movement / packet leg. Apply stops the spline and sends
// SMSG_SPLINE_MOVE_ROOT. Remove sends SMSG_SPLINE_MOVE_UNROOT only while
// not stunned.
func (s *Server) setRootedCreature(m *creatureMotion, apply bool) {
	if s == nil || m == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	x, y, z, phase := m.X, m.Y, m.Z, m.PhaseMask
	if apply {
		if m.RootTimes > 0 {
			m.RootTimes++
		}
	}
	s.motionMu.Unlock()
	if apply {
		s.stopCreatureSpline(m)
		s.sendCreatureSplineMoveRoot(mapID, instanceID, guid, x, y, z, phase)
		return
	}
	if !s.creatureUnitStateHas(m, unitStateStunned) {
		// ++m_rootTimes (Unit.cpp:11686), the SetStunned unroot
		// twin: counter maintained even though the creature
		// spline packet carries none.
		s.motionMu.Lock()
		m.RootTimes++
		s.motionMu.Unlock()
		s.sendCreatureSplineMoveUnroot(mapID, instanceID, guid, x, y, z, phase)
	}
}

// sendForcedRootMovement sends SMSG_FORCE_MOVE_ROOT / UNROOT with the
// m_rootTimes counter (Unit.cpp:11604-11607, :11632-11635): on apply the
// counter increments only while already nonzero, on unroot it always
// increments first, so the first root after connect sends counter 0.
func (s *session) sendForcedRootMovement(opcode uint16, isUnroot bool) {
	if s == nil || s.player == nil {
		return
	}
	if isUnroot || s.rootTimes > 0 {
		s.rootTimes++
	}
	packet := protocol.NewBuffer(12)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(s.rootTimes)
	_ = s.write(opcode, packet.Bytes(), true)
	// SendMessageToSet(&data, true) (Unit.cpp:11607, :11635, :11668,
	// :11686): the visible set gets the same packet, the self leg
	// above is the include-self half.
	if s.server != nil {
		s.server.broadcastToVisibleSetFromSession(s, opcode, packet.Bytes())
	}
}

// setStunnedPlayer is the Unit::SetStunned body (Unit.cpp:11582-11647)
// for players, shared by the SetControlled dispatch and the stun-aura
// apply/remove legs. Apply clears the selection, sets UNIT_FLAG_STUNNED
// and the rooted slot, stands the player up, CastStops, and sends
// SMSG_FORCE_MOVE_ROOT with the counted counter. Remove restores the
// victim selection while alive, clears the flag, and sends
// SMSG_FORCE_MOVE_UNROOT (counter always incremented) only while no
// root aura, script root, or script-mask ROOT bit (Lua AddUnitState)
// still holds the player — the rooted slot itself is not consulted,
// it is the stun's own root (C++ SetStunned gates on HasUnitState(ROOT),
// Unit.cpp:11629).
func (s *session) setStunnedPlayer(apply bool) {
	if s == nil || s.player == nil {
		return
	}
	if apply {
		// C++ order (Unit.cpp:11586-11616): target clear, flag,
		// RemoveUnitMovementFlag(MASK_MOVING) + ROOT, StopMoving,
		// stand, the FORCE_MOVE_ROOT packet, then CastStop last.
		s.player.Selection = 0
		s.selection = 0
		s.player.UnitFlags |= unitFlagStunned
		s.rooted = true
		s.rootedBitCleared = false
		s.stripPlayerMovingFlags()
		s.stopPlayerScriptSpline()
		s.setStandState(0) // UNIT_STAND_STATE_STAND
		s.sendForcedRootMovement(uint16(protocol.OpcodeSMSG_FORCE_MOVE_ROOT), false)
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		s.sendPlayerUpdate()
		return
	}
	if s.player.Health > 0 && s.attackTarget != 0 {
		s.player.Selection = s.attackTarget
		s.selection = s.attackTarget
	}
	s.player.UnitFlags &^= unitFlagStunned
	if !s.hasAuraType(spellAuraModRoot) && !s.rootedByScript && s.scriptUnitState&unitStateRoot == 0 {
		s.rooted = false
		s.sendForcedRootMovement(uint16(protocol.OpcodeSMSG_FORCE_MOVE_UNROOT), true)
	}
	s.sendPlayerUpdate()
}

// setRootedPlayer is the Unit::SetRooted body (Unit.cpp:11649-11699) for
// players, shared by the SetControlled dispatch and the root-aura
// apply/remove legs. The rootedByScript marker is owned by
// session.setRooted (characters.go, the Lua SetRooted / vehicle /
// sit / logout entry), not here, so the aura path never
// claims a script root. Apply sets the rooted slot and sends
// SMSG_FORCE_MOVE_ROOT with the counted counter. Remove sends
// SMSG_FORCE_MOVE_UNROOT (counter always incremented) only while not
// stunned; while stunned the root is held and the slot stays set until
// the stun clears.
func (s *session) setRootedPlayer(apply bool) {
	if s == nil || s.player == nil {
		return
	}
	if apply {
		// C++ order (Unit.cpp:11653-11679): RemoveUnitMovementFlag
		// (MASK_MOVING) + ROOT, StopMoving, then the packet.
		s.rooted = true
		s.rootedBitCleared = false
		s.stripPlayerMovingFlags()
		s.stopPlayerScriptSpline()
		s.sendForcedRootMovement(uint16(protocol.OpcodeSMSG_FORCE_MOVE_ROOT), false)
		s.sendPlayerUpdate()
		return
	}
	// While stunned the root is held and the slot stays set until the
	// stun clears; while a script root is held the unroot belongs to
	// the script's own clear, not this one.
	if s.playerUnitStateHas(unitStateStunned) || s.rootedByScript {
		return
	}
	s.rooted = false
	s.sendForcedRootMovement(uint16(protocol.OpcodeSMSG_FORCE_MOVE_UNROOT), true)
	s.sendPlayerUpdate()
}

// setPlayerControlLeg is the shared player target/control leg of
// Unit::SetConfused (Unit.cpp:11734-11757) and Unit::SetFeared
// (Unit.cpp:11700-11732): both clear the target on apply and, for a
// player, block/allow control via m_playerMovingMe->SetClientControl
// (Unit.cpp:11729-11731, :11754-11756; Player.cpp:24239-24272,
// SMSG_CLIENT_CONTROL_UPDATE), which runs whether or not the mover
// is alive. A player's m_playerMovingMe is the player itself
// (Player.cpp:366) or null while the player moves another unit
// (Unit::SetMovedUnit, Unit.cpp:10172-10177) -- a charmer never
// becomes a player target's mover in C++, and Go has no
// charmer-as-mover slot to wire. On clear the victim target
// restores only while alive (the IsAlive gate, Unit.cpp:11716,
// :11743), ahead of the client-control allow, and the allow itself
// is forced false while FLEEING|CONFUSED still holds
// (Player.cpp:24252-24253): control returns only on the last such
// state leaving. The generator/flag legs ride
// setPlayerConfusedFearedLeg below; this leg stays the shared
// half the aura funnel's direct callers (spells.go) already use.
func (s *session) setPlayerControlLeg(apply bool) {
	if s == nil || s.player == nil {
		return
	}
	// Unit::SetMovedUnit (Unit.cpp:10172-10177): possessing/driving
	// cleared this player's own m_playerMovingMe, so the fear/confuse
	// SetClientControl arm is null-gated and sends nothing then.
	movedByMe := s.possessedCreatureGUID() != 0 || s.controlsVehicle()
	if apply {
		s.player.Selection = 0
		s.selection = 0
		if !movedByMe {
			s.sendClientControl(s.playerGUID, false)
		}
		return
	}
	if s.player.Health > 0 && s.attackTarget != 0 {
		s.player.Selection = s.attackTarget
		s.selection = s.attackTarget
	}
	if !movedByMe {
		allowMove := !s.playerUnitStateHas(unitStateFleeing | unitStateConfused)
		s.sendClientControl(s.playerGUID, allowMove)
	}
}

// playerFearAuraCaster is the player twin of creatureFearAuraCaster:
// the caster of a live SPELL_AURA_MOD_FEAR effect on the session
// (Unit::SetFeared reads fearAuras.front()->GetCasterGUID(),
// Unit.cpp:11707-11709). The activeAuras map makes the pick
// arbitrary among several fear casters, the creature leg's
// front-of-list approximation.
func (s *session) playerFearAuraCaster() (uint64, bool) {
	if s == nil || s.player == nil {
		return 0, false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.server != nil && s.server.auraHasEffectType(aura, spellAuraModFear) {
			return aura.CasterGUID, true
		}
		if aura.AuraType == spellAuraModFear {
			return aura.CasterGUID, true
		}
	}
	return 0, false
}

// setPlayerConfusedFearedLeg is the state-aware player body of
// Unit::SetConfused / Unit::SetFeared (Unit.cpp:11734-11757,
// :11700-11732) the SetControlled dispatch and
// ApplyControlStatesIfNeeded run: the shared target/control leg
// plus the generator and UNIT_FLAG legs. Confused arms the
// playerConfused hop slot (lua_player_spline.go stepPlayerConfused,
// the ConfusedMovementGenerator twin) with UNIT_FLAG_CONFUSED
// (ConfusedMovementGenerator.cpp:52); the slot replaces chase/
// follow (one ACTIVE generator). Feared resolves the fear aura's
// caster, else getAttackerForHelper (Unit.cpp:11710-11711), and
// launches the single flee spline (playerFleeDestination, the Lua
// MoveFleeing delta: C++ repaths continuously, Go launches once)
// with UNIT_FLAG_FLEEING (FleeingMovementGenerator.cpp:57); no
// resolvable enemy means MoveFleeing returns early
// (MotionMaster.cpp:620-621) and neither spline nor flag installs.
// The flee duration leg (untimed with a fear aura, the 7000ms
// CONFIG_CREATURE_FAMILY_FLEE_DELAY timed leg without) rides the
// spline stamp type only -- no player flee slot repaths or
// finalizes on expiry, so a timed leg's flag clears only on the
// dispatch remove. A dead player installs no generator or flag
// (DoInitialize returns first) but the target/control leg already
// ran. Clear drops the flag and, for confused, the hop slot
// (Remove(CONFUSED_MOTION_TYPE)); an in-flight hop/flee spline
// finishes, the creature clear legs' shape. The flee clear's
// MoveTargetedHome arm is creature-only in C++
// (Unit.cpp:11721-11722), so no player home leg exists here.
func (s *session) setPlayerConfusedFearedLeg(apply bool, state uint32) {
	if s == nil || s.player == nil {
		return
	}
	if apply {
		s.setPlayerControlLeg(true)
		if s.player.Health == 0 {
			return
		}
		switch state {
		case unitStateConfused:
			s.player.UnitFlags |= unitFlagConfused
			s.playerChaseTargetGUID = 0
			s.playerChaseDist = 0
			s.playerChaseAngle = 0
			s.playerFollowTargetGUID = 0
			s.playerFollowDist = 0
			s.playerFollowAngle = 0
			s.playerConfused = true
			s.playerConfusedWaitUntil = time.Time{}
			s.sendPlayerUpdate()
		case unitStateFleeing:
			moveType := uint32(movementGeneratorFleeing)
			enemyGUID, hasFear := s.playerFearAuraCaster()
			if !hasFear {
				moveType = movementGeneratorTimedFleeing
			}
			if enemyGUID == 0 && s.server != nil {
				enemyGUID = s.server.attackerForHelper(s.player.Map, s.player.InstanceID, s.playerGUID)
			}
			if enemyGUID == 0 || s.server == nil {
				return
			}
			enemyX, enemyY, _, ok := s.server.unitPositionByGUID(s.player.Map, s.player.InstanceID, enemyGUID)
			if !ok {
				return
			}
			s.player.UnitFlags |= unitFlagFleeing
			s.clearPlayerScriptMoveSlots()
			destX, destY, destZ := playerFleeDestination(s.player.X, s.player.Y, s.player.Z, enemyX, enemyY)
			s.launchPlayerScriptSpline(destX, destY, destZ, false, moveType)
			s.sendPlayerUpdate()
		}
		return
	}
	switch state {
	case unitStateConfused:
		s.player.UnitFlags &^= unitFlagConfused
		s.playerConfused = false
		s.playerConfusedWaitUntil = time.Time{}
	case unitStateFleeing:
		s.player.UnitFlags &^= unitFlagFleeing
	}
	s.setPlayerControlLeg(false)
	s.sendPlayerUpdate()
}

// setControlledPlayer mirrors Unit::SetControlled (Unit.cpp:11484-11564)
// for players: the creature twin's dispatch with the player legs
// (SetStunned/SetRooted bodies above, the control/target leg for
// CONFUSED/FLEEING). The vehicle arm of the ROOT remove guard is the
// player VehicleGUID; the movement-template arm has no player twin.
func (s *session) setControlledPlayer(apply bool, state uint32) {
	if s == nil || s.player == nil {
		return
	}
	if apply {
		if s.playerUnitStateHas(state) {
			return
		}
		if state&unitStateControlled != 0 {
			s.interruptCurrentCast()
			s.interruptCurrentChannel()
			s.cancelAutoRepeatOnInterrupt()
		}
		s.playerUnitStateAdd(state)
		switch state {
		case unitStateStunned:
			s.setStunnedPlayer(true)
		case unitStateRoot:
			if !s.playerUnitStateHas(unitStateStunned) {
				s.setRootedPlayer(true)
			}
		case unitStateConfused:
			if !s.playerUnitStateHas(unitStateStunned) {
				// ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
				// (Unit.cpp:11507): the inverted suppression latch.
				// SendMeleeAttackStop (Unit.cpp:11508) defaults its
				// victim to null -- the stop names no victim even
				// though the player still has an attack target.
				s.meleeAttackSuppressed = true
				_ = s.sendAttackStop(0, false)
				s.setPlayerConfusedFearedLeg(true, state)
			}
		case unitStateFleeing:
			if !s.playerUnitStateHas(unitStateStunned | unitStateConfused) {
				// ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
				// (Unit.cpp:11516) and the same null-victim
				// SendMeleeAttackStop (Unit.cpp:11517) as above.
				s.meleeAttackSuppressed = true
				_ = s.sendAttackStop(0, false)
				s.setPlayerConfusedFearedLeg(true, state)
			}
		}
		return
	}
	switch state {
	case unitStateStunned:
		if s.hasAuraType(spellAuraModStun) {
			return
		}
		s.playerUnitStateClear(state)
		s.setStunnedPlayer(false)
	case unitStateRoot:
		if s.hasAuraType(spellAuraModRoot) || s.player.VehicleGUID != 0 {
			return
		}
		s.playerUnitStateClear(state)
		s.rootedByScript = false
		s.setRootedPlayer(false)
	case unitStateConfused:
		if s.hasAuraType(spellAuraModConfuse) {
			return
		}
		s.playerUnitStateClear(state)
		s.restorePlayerMeleeAttacking(unitStateFleeing)
		s.setPlayerConfusedFearedLeg(false, state)
	case unitStateFleeing:
		if s.hasAuraType(spellAuraModFear) {
			return
		}
		s.playerUnitStateClear(state)
		s.restorePlayerMeleeAttacking(unitStateConfused)
		s.setPlayerConfusedFearedLeg(false, state)
	default:
		return
	}
	s.applyControlStatesIfNeededPlayer()
}

// restorePlayerMeleeAttacking is the player twin of
// restoreCreatureMeleeAttacking: the remove-side restore of the
// dispatch apply arms' ClearUnitState(UNIT_STATE_MELEE_ATTACKING)
// (Unit.cpp:11507, :11516), gated on the other control state not
// still holding, with the same other-owner caveat (the
// Attack(victim, false) toggle, lua_unit_combat.go, shares the
// latch with no refcount).
func (s *session) restorePlayerMeleeAttacking(otherState uint32) {
	if s == nil || s.playerUnitStateHas(otherState) {
		return
	}
	s.meleeAttackSuppressed = false
}

// applyControlStatesIfNeededPlayer mirrors
// Unit::ApplyControlStatesIfNeeded (Unit.cpp:11566-11580) for players.
func (s *session) applyControlStatesIfNeededPlayer() {
	if s == nil || s.player == nil {
		return
	}
	if s.playerUnitStateHas(unitStateStunned) || s.hasAuraType(spellAuraModStun) {
		s.setStunnedPlayer(true)
	}
	if s.playerUnitStateHas(unitStateRoot) || s.hasAuraType(spellAuraModRoot) {
		s.setRootedPlayer(true)
	}
	if s.playerUnitStateHas(unitStateConfused) || s.hasAuraType(spellAuraModConfuse) {
		s.setPlayerConfusedFearedLeg(true, unitStateConfused)
	}
	if s.playerUnitStateHas(unitStateFleeing) || s.hasAuraType(spellAuraModFear) {
		s.setPlayerConfusedFearedLeg(true, unitStateFleeing)
	}
}
