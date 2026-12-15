package world

import (
	"context"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Shared Unit:: movement-flag and facing helpers (Unit.cpp:13313-13806).
// The Lua bridges used to inline these bodies once per surface (handler,
// session-creature, SmartAI); the helpers below are the single Unit-level
// twin each bridge now calls, with the C++ early-out and flag transitions.

// creatureNearTeleportTo is Unit::NearTeleportTo (Unit.cpp:13332-13346)
// for a creature motion, with Unit::SendTeleportPacket
// (Unit.cpp:13348-13389) folded in, in C++ order: DisableSpline, the
// MSG_MOVE_TELEPORT broadcast (built from the unit's own m_movementInfo
// relocated to the destination, transport offset recomputed against the
// direct transport, centered on the pre-teleport position),
// UpdatePosition(pos, true), then UpdateObjectVisibility (forced, the
// Unit.h:1456 default). The packet's ACK leg is player-only in C++
// (m_unitMovedByMe is only ever set for players, Unit.h:1761), so a
// creature sends no ACK even when possessed or driven. An invalid
// destination still kills the spline, broadcasts the packet carrying
// the bad coords, and marks visibility — only UpdatePosition's
// IsValidMapCoord gate (Unit.cpp:13394) refuses the relocation itself.
// No movement-aura strip: DisableSpline finalizes the spline and
// creature Unit::Update skips InterruptMovementBasedAuras when
// finalized (Unit.cpp:477-482), so MOVE/TURNING auras survive. Returns
// whether the relocation ran. The motion is re-resolved under
// motionMu; callers pass the motion they hold.
func (s *Server) creatureNearTeleportTo(ctx context.Context, motion *creatureMotion, x, y, z, o float32) bool {
	if s == nil || motion == nil {
		return false
	}
	valid := validMovementPosition(x, y, z, o)
	o = normalizeOrientation(o)
	s.motionMu.Lock()
	m, ok := s.motionMapLocked(motion.Map, motion.InstanceID)[motion.GUID]
	if !ok || m == nil {
		s.motionMu.Unlock()
		return false
	}
	// Unit::DisableSpline (Unit.cpp:572-576), called first by
	// NearTeleportTo (Unit.cpp:13334): the in-flight spline dies and
	// MOVEMENTFLAG_SPLINE_ENABLED|MOVEMENTFLAG_FORWARD clear from
	// m_movementInfo before SendTeleportPacket builds its packet.
	m.Moving = false
	m.MovementInfo.Flags &^= movementSplineEnabled | movementForward
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	phase := m.PhaseMask
	originX, originY := m.X, m.Y
	vehicleGUID, stampedGUID, seat := m.VehicleGUID, m.TransportGUID, m.TransportSeat
	// Unit::SendTeleportPacket (Unit.cpp:13353-13355) copies the unit's
	// own m_movementInfo and relocates only the position — the acked
	// flags/time/transport of a mover creature (possessed, or a driven
	// vehicle base), not a fresh zero-flags packet. The motion store is
	// that info's home; a never-moved creature keeps the fresh packet:
	// Go maintains no engine-side movement-flags word for creatures
	// (MoveSplineInit sets them in C++), so the store is the only
	// faithful source. BuildMovementPacket always stamps current game
	// time; the stored ack time must not ride.
	packetInfo := movementInfo{Time: s.gameTimeMilliseconds(), X: x, Y: y, Z: z, Orientation: o}
	if m.MovementInfoSet {
		packetInfo = m.MovementInfo
		packetInfo.X, packetInfo.Y, packetInfo.Z, packetInfo.Orientation = x, y, z, o
		packetInfo.Time = gameTimeMS()
	}
	// UpdatePosition(pos, true) (Unit.cpp:13343): teleport forces
	// relocated, so valid coords apply unconditionally; an invalid
	// destination leaves the position untouched.
	finalX, finalY := originX, originY
	if valid {
		m.X, m.Y, m.Z, m.Orientation = x, y, z, o
		finalX, finalY = x, y
	}
	s.motionMu.Unlock()
	// Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631): the base's
	// m_movementInfo.flags2 carries the DBC-mapped bits from kit
	// creation, so the teleport packet built from it carries them on
	// both arms above. After the Unlock: the kit lookup takes vehicleMu.
	if kit := s.getVehicleKit(mapID, instanceID, guid); kit != nil {
		packetInfo.Flags2 |= kit.BaseMovementFlags2
	}
	// SendTeleportPacket's transport leg (Unit.cpp:13356-13367): the
	// destination's offset against the direct transport recomputes
	// (CalculatePassengerOffset); teleportingTransport is false on
	// every NearTeleportTo call. GetDirectTransport is the vehicle kit
	// while seated, else the MO transport (Unit.cpp:12119-12124) —
	// NearTeleportTo does not exit a creature's vehicle — so the leg
	// resolves from the motion's stamps, not only the acked packet: a
	// never-mover passenger still carries its transport block.
	if direct, attached := s.creatureDirectTransport(mapID, instanceID, vehicleGUID, stampedGUID, seat); attached && direct.GUID != 0 {
		ox, oy, oz, oo := direct.calculatePassengerOffset(x, y, z, o)
		packetInfo.Flags |= movementOnTransport
		packetInfo.Transport = &transportMovement{GUID: direct.GUID, X: ox, Y: oy, Z: oz, Orientation: oo, Seat: direct.Seat}
	} else if packetInfo.Transport == nil {
		packetInfo.Flags &^= movementOnTransport
	}
	_, nearby := buildTeleportMovementPackets(guid, packetInfo)
	s.broadcastCreatureTeleportMovement(mapID, instanceID, guid, x, y, z, originX, originY, nearby, phase)
	if valid {
		s.syncCreatureVehiclePassengers(m)
	}
	// Unit::NearTeleportTo's tail (Unit.cpp:13344):
	// UpdateObjectVisibility() with the forced default (Unit.h:1456),
	// at the unit's final position.
	s.updateUnitVisibility(ctx, mapID, instanceID, guid, finalX, finalY, true)
	return valid
}

// syncCreatureMovementInfoFlag mirrors a movement-flag flip into the
// acked MovementInfo word when one is stored. C++ keeps a single
// m_movementInfo flag word; Go splits the latch bools from the acked
// packet, so a mover (possessed/driven) creature's teleport/heartbeat
// word would otherwise carry the stale bit. Caller holds motionMu.
func syncCreatureMovementInfoFlag(motion *creatureMotion, bit uint32, on bool) {
	if !motion.MovementInfoSet {
		return
	}
	if on {
		motion.MovementInfo.Flags |= bit
	} else {
		motion.MovementInfo.Flags &^= bit
	}
}

// creatureSetWalk is Unit::SetWalk (Unit.cpp:13700-13710) as overridden by
// Creature::SetWalk (Creature.cpp:3012-3021): no-op false when unchanged,
// else flip MOVEMENTFLAG_WALKING and broadcast
// SMSG_SPLINE_MOVE_SET_WALK_MODE / SET_RUN_MODE (packed GUID only).
// Returns whether the flag changed.
func (s *Server) creatureSetWalk(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.Walking == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.Walking = enable
	syncCreatureMovementInfoFlag(motion, movementWalking, enable)
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetSwim is Unit::SetSwim (Unit.cpp:13728-13738) as overridden
// by Creature::SetSwim (Creature.cpp:3049-3061): no-op false when
// unchanged, else flip MOVEMENTFLAG_SWIMMING and broadcast
// SMSG_SPLINE_MOVE_START_SWIM / STOP_SWIM (packed GUID only). C++
// skips the packet when the move spline is uninitialized; the Go
// movement model has no splines, so the broadcast always goes,
// matching the SetHover/SetCanFly broadcast-leg precedent.
func (s *Server) creatureSetSwim(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.Swimming == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.Swimming = enable
	syncCreatureMovementInfoFlag(motion, movementSwimming, enable)
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_STOP_SWIM
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_START_SWIM
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetCanFly is Unit::SetCanFly (Unit.cpp:13740-13753) as overridden
// by Creature::SetCanFly (Creature.cpp:3063-3075): no-op false when
// unchanged; on enable add MOVEMENTFLAG_CAN_FLY and clear
// MOVEMENTFLAG_FALLING; on disable remove CAN_FLY and
// MOVEMENTFLAG_MASK_MOVING_FLY (FLYING|ASCENDING|DESCENDING,
// UnitDefines.h:258-259) from the acked MovementInfo word and the
// .debug moveflags raw store, the two Go homes for those bits.
// Broadcasts
// SMSG_SPLINE_MOVE_SET_FLYING / UNSET_FLYING (packed GUID only); no
// animation-tier fold (Creature.cpp:3063-3075 carries none).
func (s *Server) creatureSetCanFly(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.Flying == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.Flying = enable
	syncCreatureMovementInfoFlag(motion, movementCanFly, enable)
	if enable {
		// Unit::SetCanFly(true) clears FALLING (Unit.cpp:13748).
		motion.Falling = false
		motion.MoveFlagsRaw &^= movementFalling
		syncCreatureMovementInfoFlag(motion, movementFalling, false)
	} else {
		// Unit::SetCanFly(false) clears MASK_MOVING_FLY (:13751).
		maskMovingFly := movementFlying | movementAscending | movementDescending
		syncCreatureMovementInfoFlag(motion, maskMovingFly, false)
		motion.MoveFlagsRaw &^= maskMovingFly
	}
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_FLYING
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_FLYING
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetDisableGravity is Unit::SetDisableGravity
// (Unit.cpp:13712-13726) as overridden by Creature::SetDisableGravity
// (Creature.cpp:3023-3047): no-op false when unchanged; on enable add
// MOVEMENTFLAG_DISABLE_GRAVITY and clear MOVEMENTFLAG_FALLING; on disable
// remove DISABLE_GRAVITY only. The animation-tier fold
// (Creature.cpp:3030-3037) rides along via creatureFoldAnimationTier, then
// SMSG_SPLINE_MOVE_GRAVITY_DISABLE / ENABLE (packed GUID only,
// Creature.cpp:3040-3045). C++ skips the packet when the move spline is
// uninitialized; the Go movement model has no splines, so the broadcast
// always goes. packetOnly/updateAnimationTier are not modeled: at
// Creature level packetOnly would bypass the early-false, skip the
// flag write, and still fold tier + send the packet
// (Creature.cpp:3025) — its only C++ caller is the unported svala
// intro (boss_svala.cpp:333), and no caller passes
// updateAnimationTier=false.
func (s *Server) creatureSetDisableGravity(motion *creatureMotion, disable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.GravityDisabled == disable {
		s.motionMu.Unlock()
		return false
	}
	motion.GravityDisabled = disable
	syncCreatureMovementInfoFlag(motion, movementDisableGravity, disable)
	if disable {
		// Unit::SetDisableGravity(true) clears FALLING (Unit.cpp:13720).
		motion.Falling = false
		motion.MoveFlagsRaw &^= movementFalling
		syncCreatureMovementInfoFlag(motion, movementFalling, false)
	}
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	// Creature::SetDisableGravity folds the animation tier before the
	// packet (Creature.cpp:3030-3037, then :3040-3045).
	s.creatureFoldAnimationTier(motion)
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_ENABLE
	if disable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_DISABLE
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetFeatherFall is Unit::SetFeatherFall (Unit.cpp:13767-13777) as
// overridden by Creature::SetFeatherFall (Creature.cpp:3091-3103): no-op
// false when unchanged, else flip MOVEMENTFLAG_FALLING_SLOW and broadcast
// SMSG_SPLINE_MOVE_FEATHER_FALL / SMSG_SPLINE_MOVE_NORMAL_FALL (packed GUID only).
// C++ skips the packet when the move spline is uninitialized; the Go
// movement model has no splines, so the broadcast always goes, matching
// the SetSwim broadcast-leg precedent.
func (s *Server) creatureSetFeatherFall(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.FeatherFalling == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.FeatherFalling = enable
	syncCreatureMovementInfoFlag(motion, movementFallingSlow, enable)
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_NORMAL_FALL
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_FEATHER_FALL
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetWaterWalking is Unit::SetWaterWalking
// (Unit.cpp:13755-13765) as overridden by Creature::SetWaterWalking
// (Creature.cpp:3077-3089): no-op false when unchanged, else flip
// MOVEMENTFLAG_WATERWALKING and broadcast SMSG_SPLINE_MOVE_WATER_WALK /
// SMSG_SPLINE_MOVE_LAND_WALK (packed GUID only). C++ skips the packet
// when the move spline is uninitialized; the Go movement model has no
// splines, so the broadcast always goes, matching the SetSwim
// broadcast-leg precedent. The packetOnly parameter is ignored at Unit
// level, as in C++; no caller passes it.
func (s *Server) creatureSetWaterWalking(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.WaterWalking == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.WaterWalking = enable
	syncCreatureMovementInfoFlag(motion, movementWaterWalking, enable)
	mapID, instanceID, x, y, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID
	phase := motion.PhaseMask
	s.motionMu.Unlock()
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_LAND_WALK
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_WATER_WALK
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureSetHover is Unit::SetHover (Unit.cpp:13779-13805) as
// overridden by Creature::SetHover (Creature.cpp:3105-3127): no-op
// false when unchanged; else flip MOVEMENTFLAG_HOVER, run the
// hover-height Z fold (creatureHoverHeightFold, creatures.go), fold
// the animation tier (Creature.cpp:3110-3117 via
// creatureFoldAnimationTier), then broadcast
// SMSG_SPLINE_MOVE_SET_HOVER / UNSET_HOVER (packed GUID only). C++
// skips the packet when the move spline is uninitialized; the Go
// movement model has no splines, so the broadcast always goes,
// matching the SetSwim broadcast-leg precedent. The packetOnly /
// updateAnimationTier parameters are ignored at Unit level, as in
// C++; no caller passes them.
func (s *Server) creatureSetHover(motion *creatureMotion, enable bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	if motion.Hovering == enable {
		s.motionMu.Unlock()
		return false
	}
	motion.Hovering = enable
	syncCreatureMovementInfoFlag(motion, movementHover, enable)
	mapID, instanceID, x, y, z, o, guid := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.Orientation, motion.GUID
	phase := motion.PhaseMask
	hoverHeight := motion.HoverHeight
	s.motionMu.Unlock()
	s.creatureHoverHeightFold(motion, enable, mapID, instanceID, x, y, z, o, guid, hoverHeight)
	// Creature::SetHover folds the animation tier before the packet
	// (Creature.cpp:3110-3117, then :3121-3126).
	s.creatureFoldAnimationTier(motion)
	opcode := protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_HOVER
	if enable {
		opcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_HOVER
	}
	s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, opcode, phase)
	return true
}

// creatureUpdateOrientation is Unit::UpdateOrientation
// (Unit.cpp:13434-13440): the server-side orientation write only
// (SetOrientation, normalized to [0, 2pi)), then the vehicle-passenger
// relocate when this unit is a vehicle base. No client broadcast.
func (s *Server) creatureUpdateOrientation(motion *creatureMotion, ori float32) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.Orientation = normalizeOrientation(ori)
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, o := motion.X, motion.Y, motion.Z, motion.Orientation
	s.motionMu.Unlock()
	// Unit::UpdateOrientation relocates passengers when the unit is a
	// vehicle (Unit.cpp:13438-13439); relocatePassengers no-ops without
	// a kit, which is the IsVehicle() false leg.
	s.relocatePassengers(mapID, instanceID, guid, x, y, z, o)
}

// creatureUpdateHeight is Unit::UpdateHeight (Unit.cpp:13442-13447): the
// server-side height write only (Relocate with X/Y unchanged), then the
// vehicle-passenger relocate when this unit is a vehicle base. No client
// broadcast.
func (s *Server) creatureUpdateHeight(motion *creatureMotion, newZ float32) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.Z = newZ
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, o := motion.X, motion.Y, motion.Z, motion.Orientation
	s.motionMu.Unlock()
	// Unit::UpdateHeight relocates passengers when the unit is a vehicle
	// (Unit.cpp:13445-13446); relocatePassengers no-ops without a kit.
	s.relocatePassengers(mapID, instanceID, guid, x, y, z, o)
}

// creatureSetInFront is Unit::SetInFront (Unit.cpp:13663-13667): face the
// target's absolute angle (atan2, normalized to [0, 2pi)) with a raw
// orientation-slot write — no packet, no spline, no movement check —
// gated on HasUnitState(UNIT_STATE_CANNOT_TURN) via creatureCannotTurn.
// The gate runs before the motionMu take: creatureUnitStateHas locks
// motionMu internally, so it must not nest under it.
func (s *Server) creatureSetInFront(motion *creatureMotion, tx, ty float32) {
	if s == nil || motion == nil {
		return
	}
	if s.creatureCannotTurn(motion) {
		return
	}
	s.motionMu.Lock()
	angle := float32(math.Atan2(float64(ty-motion.Y), float64(tx-motion.X)))
	motion.Orientation = normalizeOrientation(angle)
	s.motionMu.Unlock()
}

// creatureSetFacingTo is Unit::SetFacingTo (Unit.cpp:13669-13684): the
// in-place turn to an orientation — the logical slot write plus the
// in-place broadcastMonsterMove turn packet (start == dest, the
// Final_Angle arm, 1ms: the zero-length spline takes minimal_duration,
// MoveSpline.cpp:104,145-149). The C++ IsStopped()/movespline-
// Finalized() gate has no spline model in Go; the Moving/MoveEnds
// proxy plus the UNIT_STATE_MOVING mask bits and the rotate window
// stand in for it, bypassed when force is true — and force defaults
// TRUE in C++ (Unit.h:1135-1136), so only explicit-false internal
// callers (spell focus, attack-state facing) ever see the gate. On a
// transport (MOVEMENTFLAG_ONTRANSPORT with a trans GUID) C++ calls
// DisableTransportPathTransformations (:13677-13678), so ori is a
// transport-frame angle: the packet's Final_Angle carries it as given
// and the unit's world orientation is the direct transport's
// orientation plus ori. Returns whether the turn ran.
func (s *Server) creatureSetFacingTo(motion *creatureMotion, ori float32, force bool) bool {
	return s.creatureSetFacing(motion, ori, force, true)
}

// creatureSetFacing is the shared SetFacingTo/SetFacingToObject launch.
// transportFrame selects the SetFacingTo reading of ori above; the
// SetFacingToObject arm passes a world angle for the slot write, but
// its packet facing is transport-local when on a transport: with
// transformations enabled SetFacing subtracts the transport
// orientation (MoveSplineInit.cpp:221-226), where SetFacingTo's
// DisableTransportPathTransformations leaves ori as given. The
// packet start/dest ride world coords like every other transport
// spline launch in the tree (the local-coords frame is a systemic
// residual, not this launch's alone). A CANNOT_TURN unit still gets
// the packet but its server orientation is pinned
// (UpdateSplinePosition, Unit.cpp:555-556).
func (s *Server) creatureSetFacing(motion *creatureMotion, ori float32, force, transportFrame bool) bool {
	if s == nil || motion == nil {
		return false
	}
	ori = normalizeOrientation(ori)
	now := time.Now()
	s.motionMu.Lock()
	if !force && (motion.Moving || now.Before(motion.MoveEnds) ||
		motion.ScriptUnitState&(unitStateRoamingMove|unitStateConfusedMove|unitStateFleeingMove|unitStateChaseMove|unitStateFollowMove|unitStateFollowFormationMove) != 0 ||
		(!motion.RotateUntil.IsZero() && now.Before(motion.RotateUntil))) {
		s.motionMu.Unlock()
		return false
	}
	mapID, instID := motion.Map, motion.InstanceID
	vehicleGUID, stampedGUID, seat := motion.VehicleGUID, motion.TransportGUID, motion.TransportSeat
	transGUID := creatureTransGUID(motion)
	s.motionMu.Unlock()
	worldOri := ori
	packetOri := ori
	if transGUID != 0 {
		if direct, ok := s.creatureDirectTransport(mapID, instID, vehicleGUID, stampedGUID, seat); ok && direct.GUID != 0 {
			if transportFrame {
				worldOri = normalizeOrientation(direct.Orientation + ori)
			} else {
				packetOri = normalizeOrientation(ori - direct.Orientation)
			}
		}
	}
	cannotTurn := s.creatureCannotTurn(motion)
	s.motionMu.Lock()
	if !cannotTurn {
		motion.Orientation = worldOri
	}
	guid := motion.GUID
	phase := motion.PhaseMask
	x, y, z := motion.X, motion.Y, motion.Z
	s.motionMu.Unlock()
	s.broadcastMonsterMoveInInstance(mapID, instID, guid, x, y, z, x, y, z, 1, false, packetOri, true, phase, transGUID)
	if !cannotTurn {
		// The spline tick's UpdatePosition relocates a vehicle base's
		// passengers when the base turns.
		s.relocatePassengers(mapID, instID, guid, x, y, z, worldOri)
	}
	return true
}

// creatureSetFacingToObject is Unit::SetFacingToObject
// (Unit.cpp:13685-13699): the in-place turn to the absolute angle of a
// target point. The transport leg differs from SetFacingTo in C++ (no
// DisableTransportPathTransformations call): the angle is a world
// angle even on a transport, so it rides creatureSetFacing's world
// arm (slot world, packet transport-local) rather than the
// transport-frame one.
func (s *Server) creatureSetFacingToObject(motion *creatureMotion, tx, ty float32, force bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	mx, my := motion.X, motion.Y
	s.motionMu.Unlock()
	angle := float32(math.Atan2(float64(ty-my), float64(tx-mx)))
	return s.creatureSetFacing(motion, angle, force, false)
}

// playerIsFalling is Player::IsFalling (Player.h:920), which HIDES the
// non-virtual Unit::IsFalling (Unit.h:1645) for every caller holding a
// Player*: GetPositionZ() < m_lastFallZ, not the movement flags. Lua
// PlayerMethods::IsFalling and LFGMgr's falling gate both hold a
// Player*, so both read this Z-test; Unit*-holding callers
// (PathGenerator) read the flag form instead.
func (s *session) playerIsFalling() bool {
	return s != nil && s.player != nil && s.player.Z < s.lastFallZ
}

// playerCanSwim is Unit::CanSwim (Unit.cpp:13318-13330) for a player.
// CanSwim is virtual and Creature::CanSwim (Creature.h:105) overrides
// it, so the Unit flag chain only ever executes for players — creature
// sites read creatureCanSwimMotion, never this chain: the
// PLAYER_CONTROLLED arm always allows, but a MOD_FACTION aura can clear
// PLAYER_CONTROLLED on a player (SpellAuraEffects.cpp:4815-4819, applied
// in player_auras.go), after which the chain continues — the FLAGS_2 leg
// can deny, and the RENAME|SWIMMING flags decide (a player is never a
// pet, so the IsPet leg is vacuous here). The unit flags are the live
// UNIT_FIELD_FLAGS words on the player state.
func playerCanSwim(unitFlags, unitFlags2 uint32) bool {
	if unitFlags&unitFlagCannotSwim != 0 {
		return false
	}
	if unitFlags&unitFlagPlayerControlled != 0 {
		return true
	}
	if unitFlags2&unitFlag2SwimDeny != 0 {
		return false
	}
	return unitFlags&(unitFlagRename|unitFlagSwimming) != 0
}

// creatureSendClearTarget is Unit::SendClearTarget (Unit.cpp:13574-13579)
// for a creature motion: SMSG_BREAK_TARGET with the unit's own packed GUID,
// broadcast to the visibility set. It rides sendPassengerClearTarget's
// fan-out (the unit's GetVisibilityRange + phase filter), the general
// SendMessageToSet twin.
func (s *Server) creatureSendClearTarget(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	farVisible, distType := motion.FarVisible, motion.VisibilityDistType
	s.motionMu.Unlock()
	s.sendPassengerClearTarget(mapID, instanceID, guid, x, y, z, phase, s.creatureVisibilityRange(mapID, farVisible, distType))
}
