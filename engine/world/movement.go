package world

import (
	"context"
	"encoding/hex"
	"math"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	movementOnTransport     uint32 = 0x00000200
	movementFalling         uint32 = 0x00001000
	movementSwimming        uint32 = 0x00200000
	movementFlying          uint32 = 0x02000000
	movementSplineElevation uint32 = 0x04000000
	movementRoot            uint32 = 0x00000800
	movementDisableGravity  uint32 = 0x00000400
	movementCanFly          uint32 = 0x01000000
	movementWaterWalking    uint32 = 0x10000000
	movementFallingSlow     uint32 = 0x20000000
	movementHover           uint32 = 0x40000000
	movementSplineEnabled   uint32 = 0x08000000 // MOVEMENTFLAG_SPLINE_ENABLED (UnitDefines.h:245), used for flight paths
	// maskMoving ports MOVEMENTFLAG_MASK_MOVING (UnitDefines.h:250-254).
	maskMoving                      = movementForward | movementBackward | movementStrafeLeft | movementStrafeRight | movementFalling | movementFallingFar | movementAscending | movementDescending | movementSplineElevation
	movementPlayerStatusMask        = movementDisableGravity | movementRoot | movementCanFly | movementWaterWalking | movementFallingSlow | movementHover
	movementForward          uint32 = 0x00000001
	movementBackward         uint32 = 0x00000002
	movementWalking          uint32 = 0x00000100 // MOVEMENTFLAG_WALKING (UnitDefines.h:226)
	movementStrafeLeft       uint32 = 0x00000004
	movementStrafeRight      uint32 = 0x00000008
	movementTurnLeft         uint32 = 0x00000010
	movementTurnRight        uint32 = 0x00000020
	movementPitchUp          uint32 = 0x00000040
	movementPitchDown        uint32 = 0x00000080
	movementFallingFar       uint32 = 0x00002000
	movementAscending        uint32 = 0x00400000
	movementDescending       uint32 = 0x00800000
	movement2Pitch           uint16 = 0x00000020
	movement2Interpolated    uint16 = 0x00000400
	maxPositionCoordinate           = 17066.166015625 // MAP_HALFSIZE - 0.5 (GridDefines.h:216-218, IsValidMapCoord bound)
)

// movement2NoStrafe..movement2AlwaysAllowPitching port the MovementFlags2
// half of Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631): the
// Vehicle.dbc flags map onto the base's m_movementInfo.flags2 at kit
// creation. Values are UnitDefines.h:273-278.
const (
	movement2NoStrafe            uint16 = 0x00000001 // MOVEMENTFLAG2_NO_STRAFE
	movement2NoJumping           uint16 = 0x00000002 // MOVEMENTFLAG2_NO_JUMPING
	movement2FullSpeedTurning    uint16 = 0x00000008 // MOVEMENTFLAG2_FULL_SPEED_TURNING
	movement2FullSpeedPitching   uint16 = 0x00000010 // MOVEMENTFLAG2_FULL_SPEED_PITCHING
	movement2AlwaysAllowPitching uint16 = 0x00000020 // MOVEMENTFLAG2_ALWAYS_ALLOW_PITCHING
)

type movementInfo struct {
	GUID            uint64
	Flags           uint32
	Flags2          uint16
	Time            uint32
	X               float32
	Y               float32
	Z               float32
	Orientation     float32
	Transport       *transportMovement
	Pitch           float32
	HasPitch        bool
	FallTime        uint32
	Jump            [4]float32
	HasJump         bool
	SplineElevation float32
	HasSpline       bool
}

type transportMovement struct {
	GUID        uint64
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	Time        uint32
	Seat        int8
	Time2       uint32
	HasTime2    bool
}

type nearTeleportDestination struct {
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	Movement    movementInfo
}

// pendingTeleportRequest is one deferred Player::TeleportTo call: the
// destination + options TeleportTo saved while the session was inside
// a delay window (m_teleport_dest / m_teleport_options, Player.h:2497-2498).
// near marks a NearTeleportTo request, which re-enters nearTeleportMove
// at drain time instead of teleportToOptions.
type pendingTeleportRequest struct {
	mapID           uint32
	x, y, z         float32
	orientation     float32
	stayOnTransport bool
	teleToSpell     bool
	notLeaveCombat  bool
	notUnsummonPet  bool
	near            bool
}

func buildTeleportMovementPackets(guid uint64, info movementInfo) ([]byte, []byte) {
	info.GUID = guid
	self := protocol.NewBuffer(64)
	self.WritePackedGUID(guid)
	self.WriteU32(0)
	writeRawMovementInfo(self, info)
	nearby := protocol.NewBuffer(64)
	nearby.WritePackedGUID(guid)
	writeRawMovementInfo(nearby, info)
	return self.Bytes(), nearby.Bytes()
}

// gameTimeMilliseconds is GameTime::GetGameTimeMS (GameTime.cpp:41-44):
// ms since application start, the gameTimeMS epoch. The old
// worldTimeStartedAt epoch offset creature-path movement timestamps
// from player-path ones for the same unit, and a zero-value Server
// emitted time 0.
func (s *Server) gameTimeMilliseconds() uint32 {
	return gameTimeMS()
}

func (s *Server) broadcastTeleportMovement(source *session, payload []byte, x, y, z float32) {
	if s == nil || source == nil || source.player == nil || !source.worldReady.Load() || s.visibilityRangeForMap(source.player.Map) <= 0 {
		return
	}
	mapID, instanceID := source.player.Map, source.player.InstanceID
	sx, sy := source.player.X, source.player.Y
	distance := s.visibilityRangeForMap(source.player.Map)
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID || target.player.InstanceID != instanceID || !canSeePlayer(target, source) {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if target.sess.player == nil {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the monster-move helper): a bound
		// observer receives the viewpoint's teleport packet when the
		// viewpoint sits near the mover's old position, not only when
		// the observer's body does — the packet center (the pre-ack
		// source position) is unchanged. Unresolvable viewpoints fail
		// open to the body coords, preserving the old gate exactly.
		rx, ry := target.sess.player.X, target.sess.player.Y
		if target.farsight != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight); ok {
				rx, ry = vx, vy
			}
		}
		if math.Hypot(float64(rx-sx), float64(ry-sy)) > distance {
			continue
		}
		if err := target.sess.write(uint16(protocol.OpcodeMSG_MOVE_TELEPORT), payload, true); err != nil {
			target.sess.debug("teleport movement broadcast failed", "account", target.sess.accountName, "guid", source.playerGUID, "error", err)
		}
	}
	// Player-target teleport re-stream (see reStreamFarsightObservers):
	// a teleported player is a viewpoint target like a walking one, but
	// its teleports never pass through handleMovement, so observers bound
	// to it never re-streamed at the destination. Forced: a teleport is a
	// discontinuity, not a walk step, so the 30yd anchor gate does not
	// apply. Same-map only — the far branch never calls this helper.
	s.reStreamFarsightObservers(mapID, instanceID, true, source.playerGUID, x, y, z, true)
}

// broadcastCreatureTeleportMovement pushes a prebuilt MSG_MOVE_TELEPORT
// payload for a creature (packed GUID + raw movement info, the
// Unit::SendTeleportPacket shape, Unit.cpp:13348) to every session whose
// player shares the creature's map/instance and stands within visibility
// distance of the broadcast center (centerX, centerY) — the mover's
// pre-teleport position, since C++ sends the packet before relocating
// (Unit.cpp:13342,13388). (x, y, z) is the destination, used for the
// farsight re-stream. It is the creature twin of
// broadcastTeleportMovement, which centers on a player session.
func (s *Server) broadcastCreatureTeleportMovement(mapID, instanceID uint32, guid uint64, x, y, z, centerX, centerY float32, payload []byte, phase uint32) {
	if s == nil || s.visibilityRangeForMap(mapID) <= 0 {
		return
	}
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID})
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, target := range targets {
		if target.sess.player == nil {
			continue
		}
		if phase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the monster-move helper): a bound
		// observer receives the viewpoint creature's teleport packet when
		// the viewpoint sits near the broadcast center, not only when
		// the observer's body does. Unresolvable viewpoints fail open to
		// the body coords.
		rx, ry := target.sess.player.X, target.sess.player.Y
		if target.farsight != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight); ok {
				rx, ry = vx, vy
			}
		}
		if math.Hypot(float64(rx-centerX), float64(ry-centerY)) > distance {
			continue
		}
		if err := target.sess.write(uint16(protocol.OpcodeMSG_MOVE_TELEPORT), payload, true); err != nil {
			target.sess.debug("creature teleport movement broadcast failed", "account", target.sess.accountName, "error", err)
		}
	}
	// Creature-target teleport re-stream (see reStreamFarsightObservers):
	// the teleported creature is the bound observer's viewpoint, and its
	// teleports never pass through the spline arm, so stationary objects
	// near the destination never arrived. Forced: a teleport is a
	// discontinuity, not a walk step, so the 30yd anchor gate does not
	// apply.
	s.reStreamFarsightObservers(mapID, instanceID, true, guid, x, y, z, true)
}

// broadcastCreatureSplineMove pushes a SMSG_SPLINE_MOVE_* packet carrying
// only the creature's packed GUID (the Creature::SetDisableGravity /
// Creature::SetHover shape, Creature.cpp:3040-3045/3121-3126) to every
// session whose player shares the creature's map/instance and stands within
// visibility distance of the creature. It is the gravity/hover twin of
// broadcastCreatureTeleportMovement, which reuses the same targeting loop
// for a different movement packet.
func (s *Server) broadcastCreatureSplineMove(mapID, instanceID uint32, x, y float32, guid uint64, opcode protocol.Opcode, phase uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(packedGUIDSize(guid))
	buf.WritePackedGUID(guid)
	payload := buf.Bytes()
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	targets := make([]*session, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, target)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, target := range targets {
		if target.player == nil {
			continue
		}
		if phase&target.currentPlayerPhaseMask() == 0 {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the teleport/monster-move helpers): a
		// bound observer receives the viewpoint creature's spline-move
		// packet when the viewpoint sits near the creature, not only
		// when the observer's body does. Unresolvable viewpoints fail
		// open to the body coords, preserving the old gate exactly.
		// The packet carries no new position, so no re-stream fires:
		// gravity/hover/fly/swim flips do not relocate the creature.
		rx, ry := target.player.X, target.player.Y
		if target.player.SeerGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.player.GUID, target.player.SeerGUID); ok {
				rx, ry = vx, vy
			}
		}
		if math.Hypot(float64(rx-x), float64(ry-y)) > distance {
			continue
		}
		if err := target.write(uint16(opcode), payload, true); err != nil {
			target.debug("creature spline-move broadcast failed", "account", target.accountName, "guid", guid, "opcode", uint32(opcode), "error", err)
		}
	}
}

// broadcastFlightSplineSync pushes a SMSG_FLIGHT_SPLINE_SYNC packet
// (Unit::UpdateSplineMovement, Unit.cpp:515-524: WriteSplineSync float +
// packed GUID) to every session whose player shares the creature's
// map/instance and stands within visibility distance of the creature.
// Same targeting loop as broadcastCreatureSplineMove (phase mask, seer
// distance leg); only cyclic splines send it, on the 5s spline-sync
// timer, so the client stays in step with a spline that never lands.
func (s *Server) broadcastFlightSplineSync(mapID, instanceID uint32, x, y float32, guid uint64, fraction float32, phase uint32) {
	if s == nil {
		return
	}
	payload := buildFlightSplineSync(guid, fraction)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	targets := make([]*session, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, target)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, target := range targets {
		if target.player == nil {
			continue
		}
		if phase&target.currentPlayerPhaseMask() == 0 {
			continue
		}
		rx, ry := target.player.X, target.player.Y
		if target.player.SeerGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.player.GUID, target.player.SeerGUID); ok {
				rx, ry = vx, vy
			}
		}
		if math.Hypot(float64(rx-x), float64(ry-y)) > distance {
			continue
		}
		if err := target.write(uint16(protocol.OpcodeSMSG_FLIGHT_SPLINE_SYNC), payload, true); err != nil {
			target.debug("flight spline-sync broadcast failed", "account", target.accountName, "guid", guid, "opcode", uint32(protocol.OpcodeSMSG_FLIGHT_SPLINE_SYNC), "error", err)
		}
	}
}

// nearTeleportMove performs a server-initiated same-map near teleport: it
// stages the destination for the client's MSG_MOVE_TELEPORT ack (which
// applies the position, mirroring handleMoveTeleportAck) and pushes the
// movement packets to the caster and nearby players. It is the same-map
// branch of teleportTo (commands.go) without its combat, selection, pet,
// and zone side effects, for spell effects that reposition the caster
// without a full teleport (e.g. Spell::EffectCharge).
// keepTransport carries the C++ transport arm: true is Unit::NearTeleportTo
// (Unit.cpp:13338, TELE_TO_NOT_LEAVE_TRANSPORT — the passenger stays and
// the packet carries the destination's recomputed transport offset, as in
// SendTeleportPacket) and the spline arms that never call TeleportTo at
// all (MoveCharge, JumpTo), so they never detach either; false is a plain
// Player::TeleportTo (ScriptedAI::DoTeleportPlayer, NOT_LEAVE_COMBAT only),
// which removes the passenger ahead of the branch (Player.cpp:1711-1716).
// An unresolvable transport falls back to detaching, as in teleportToOptions.
// exitVehicle distinguishes the NearTeleportTo arm (Player::TeleportTo
// exits the vehicle first, Player.cpp:1703-1704, after its validity
// gates and before the delay-window save) from the spline arms, which
// keep the seat. Callers that already exited (Lua TeleportNear) and
// the delay-window drain (exit ran at the original call) pass false.
func (s *session) nearTeleportMove(x, y, z, orientation float32, keepTransport, exitVehicle bool) {
	if s == nil || s.player == nil {
		return
	}
	if exitVehicle {
		// TeleportTo's validity gates (Player.cpp:1663-1701) precede
		// the vehicle exit: an invalid destination teleports nothing
		// and keeps the seat.
		if !validMovementPosition(x, y, z, orientation) {
			return
		}
		s.exitVehicle(context.Background())
	}
	// Player::TeleportTo (Player.cpp:1730-1740, via Unit::NearTeleportTo,
	// Unit.cpp:13332-13338): inside a delay window the teleport only
	// saves its destination and returns — the drain after the window
	// re-enters here with the depth at zero.
	if s.delayTeleportDepth > 0 {
		s.pendingTeleport = &pendingTeleportRequest{mapID: s.player.Map, x: x, y: y, z: z, orientation: orientation, stayOnTransport: keepTransport, near: true}
		return
	}
	// Unit::NearTeleportTo (Unit.cpp:13332-13338) calls DisableSpline:
	// a script spline in flight is finalized by the teleport, not left
	// to expire — the packet-drop gate and GetMovementType stop
	// reporting it at once.
	s.clearPlayerScriptSplineStamp()
	movement := s.movementInfoForCreate(*s.player)
	movement.GUID = s.playerGUID
	movement.Flags &= movementPlayerStatusMask
	if s.server != nil {
		movement.Time = s.server.gameTimeMilliseconds()
	}
	movement.X, movement.Y, movement.Z, movement.Orientation = x, y, z, orientation
	movement.FallTime, movement.Jump, movement.HasJump = 0, [4]float32{}, false
	movement.SplineElevation, movement.HasSpline = 0, false
	movement.HasPitch = movement.Flags&(movementSwimming|movementFlying) != 0 || movement.Flags2&movement2Pitch != 0
	movement.Flags &^= movementOnTransport
	movement.Transport = nil
	if keepTransport && s.server != nil {
		// Unit::SendTeleportPacket (Unit.cpp:13356-13367) recomputes
		// the transport offset against GetDirectTransport — the
		// vehicle while seated, else the MO transport — and the
		// packet keeps the movement info's transport GUID and seat.
		// Resolving only MO spawns here detached a vehicle rider in
		// the packet, and the ack then cleared its transport stamp
		// while VehicleGUID stayed set.
		if direct, attached := s.server.playerDirectTransport(s.player); attached && direct.GUID != 0 {
			movement.Flags |= movementOnTransport
			movement.Transport = &transportMovement{GUID: direct.GUID, Seat: direct.Seat}
			movement.Transport.X, movement.Transport.Y, movement.Transport.Z, movement.Transport.Orientation = direct.calculatePassengerOffset(x, y, z, orientation)
		}
	}
	s.nearTeleportPending = true
	s.nearTeleportDest = nearTeleportDestination{X: x, Y: y, Z: z, Orientation: orientation, Movement: movement}
	selfPacket, nearbyPacket := buildTeleportMovementPackets(s.playerGUID, movement)
	_ = s.write(uint16(protocol.OpcodeMSG_MOVE_TELEPORT_ACK), selfPacket, true)
	if s.server != nil {
		s.server.broadcastTeleportMovement(s, nearbyPacket, x, y, z)
	}
}

func (s *session) handleMoveTeleportAck(ctx context.Context, payload []byte) bool {
	if s == nil || !s.playerLoaded || s.player == nil {
		return true
	}
	b := protocol.NewReader(payload)
	guid, err := b.ReadPackedGUID()
	if err != nil {
		return true
	}
	if _, err := b.ReadU32(); err != nil {
		return true
	}
	if _, err := b.ReadU32(); err != nil {
		return true
	}
	// MovementHandler.cpp:220-223 — plMover =
	// _player->GetUnitBeingMoved()->ToPlayer() is null while driving a
	// vehicle or possessing a creature, so the ack is dropped; the
	// mover-GUID check below alone would accept a forged ack carrying
	// the player GUID.
	if s.controlsVehicle() || s.possessedCreatureGUID() != 0 {
		return true
	}
	if !s.nearTeleportPending || guid != s.playerGUID {
		return true
	}
	dest := s.nearTeleportDest
	s.nearTeleportPending = false
	s.nearTeleportDest = nearTeleportDestination{}
	oldZone := s.player.Zone
	oldOrientation := s.player.Orientation
	destO := normalizeOrientation(dest.Orientation)
	s.player.X, s.player.Y, s.player.Z, s.player.Orientation = dest.X, dest.Y, dest.Z, destO
	if s.server != nil {
		// PlayerRelocation's UpdateObjectVisibility(false) mark
		// (Map.cpp:1110) on the ack relocation.
		s.server.updateUnitVisibility(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, dest.X, dest.Y, false)
	}
	// A near-teleporting base keeps its kit (only far teleports eject at
	// initiation), so the kit's position follows the acked destination
	// the same way the walking arm syncs it on packets; a ridden kit is
	// untouched here — its base, not the acking passenger, owns it.
	if s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID); kit != nil {
			kit.setPosition(dest.X, dest.Y, dest.Z, destO)
		}
		// UpdatePosition(dest, true) runs Map::PlayerRelocation
		// (Map.cpp:1095), which fans out through
		// Vehicle::RelocatePassengers when the player is a vehicle
		// base; the walking arm already does this on packets, but
		// the ack never did, so passengers seated on the player's
		// kit sat at the origin coords until the base's next packet.
		// No ridden-kit fan-out belongs here: the ack's mover is the
		// player itself (a driven vehicle's ack is dropped in C++,
		// MovementHandler.cpp:232, ToPlayer() null), and a
		// passenger's own UpdatePosition never moves its base's
		// other seats — the ridden base's own relocation owns them.
		s.server.relocatePassengers(s.player.Map, s.player.InstanceID, s.playerGUID, dest.X, dest.Y, dest.Z, destO)
	}
	// HandleMoveTeleportAck (MovementHandler.cpp:232) applies the destination
	// via UpdatePosition(dest, true), which forces _positionUpdateInfo.Relocated
	// (Unit.cpp:13418-13423); the next world tick then strips
	// AURA_INTERRUPT_FLAG_MOVE auras — and AURA_INTERRUPT_FLAG_TURNING when the
	// orientation changed — via Unit::InterruptMovementBasedAuras
	// (Unit.cpp:476-479, 562-570). Go has no world tick, so the strip rides
	// the ack.
	// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570) strips MOVE only
	// when the unit is not on a vehicle — a passenger re-boarded before the
	// ack keeps its MOVE auras; TURNING strips regardless of vehicle.
	if s.player.VehicleGUID == 0 {
		s.removeAurasWithInterruptFlags(auraInterruptFlagMove)
	}
	if unitTurned(oldOrientation, dest.Orientation) {
		s.removeAurasWithInterruptFlags(auraInterruptFlagTurning)
	}
	if dest.Movement.Flags&movementOnTransport != 0 && dest.Movement.Transport != nil {
		s.player.TransportGUID = dest.Movement.Transport.GUID
		s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = dest.Movement.Transport.X, dest.Movement.Transport.Y, dest.Movement.Transport.Z, dest.Movement.Transport.Orientation
		s.player.TransportSeat = dest.Movement.Transport.Seat
	} else {
		s.player.TransportGUID = 0
		s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = 0, 0, 0, 0
		s.player.TransportSeat = -1 // TransportInfo::Reset (MovementInfo.h:40)
	}
	s.isMoving, s.isFalling, s.isFallingFar = false, false, false
	s.lastFallZ, s.lastFallTime = dest.Z, 0
	s.setLastMovementInfo(dest.Movement)
	s.updateZoneAndArea(ctx, true)
	// MovementHandler.cpp:240-248 (HandleMoveTeleportAck): after a
	// zone-changing near teleport, a hostile-zone landing earns Honorless
	// Target (2479, triggered); a friendly-zone landing clears PvP
	// immediately and cancels the toggle-off countdown
	// (Player::UpdatePvP(false,false), Player.cpp:22196-22200) — the same
	// arm as the far-teleport ack.
	if s.player.Zone != oldZone {
		if s.pvpHostile {
			s.castSpellDirect(ctx, 2479, s.playerGUID)
		} else if s.player.PVPFlags&0x01 != 0 && s.player.PlayerFlags&playerFlagInPVP == 0 {
			s.clearPvPState()
		}
	}
	if s.worldReady.Load() {
		s.refreshNearbyObjects(ctx)
	}
	s.resummonTemporaryPet(ctx)
	// MovementHandler.cpp:255 (HandleMoveTeleportAck): the delayed
	// operations fire at the end of the ack, after the pet resummon —
	// the same tail as the far ack. A same-map entry-point teleport
	// (a sim player never standing on the BG map) reaches this ack
	// instead of completeWorldPort, so the BG restores fire here.
	s.processDelayedOperations(ctx)
	return true
}

// handleMoveSetCanFlyAck mirrors WorldSession::HandleMoveSetCanFlyAckOpcode
// (MiscHandler.cpp:1384-1398): the client acknowledges a can-fly toggle, and
// the server applies the reported movement flags to the mover's canonical
// movement info. Only flags are copied, not flags2 — matching C++.
func (s *session) handleMoveSetCanFlyAck(payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	b := protocol.NewReader(payload)
	// Truncated reads are dropped, never close: C++ ByteBufferPositionException
	// is caught in WorldSession::Update (WorldSession.cpp:425-430) as "Skipped packet".
	if _, err := b.ReadPackedGUID(); err != nil {
		s.debug("set can fly ack rejected", "account", s.accountName, "reason", "malformed guid")
		return true
	}
	if _, err := b.ReadU32(); err != nil {
		s.debug("set can fly ack rejected", "account", s.accountName, "reason", "malformed unk")
		return true
	}
	info, err := readMovementInfo(b)
	if err != nil {
		s.debug("set can fly ack rejected", "account", s.accountName, "reason", "malformed movement", "error", err)
		return true
	}
	// MiscHandler.cpp:1393: the trailing unk2 float is skipped BEFORE the
	// flag copy — a packet truncated here throws in C++ and the flags are
	// never applied, so a short read must drop without copying.
	if _, err := b.ReadF32(); err != nil {
		s.debug("set can fly ack rejected", "account", s.accountName, "reason", "malformed unk2")
		return true
	}
	// The copied flags come from the sanitizing ReadMovementInfo in C++, so
	// the ack runs the same anti-cheat pass before the copy.
	info.Flags = s.sanitizeMovementFlags(info.Flags)
	// MiscHandler.cpp:1398 copies to GetUnitBeingMoved()->m_movementInfo.flags,
	// so while driving the acked flags belong to the vehicle's kit store and
	// while possessing to the creature motion's store — never the player
	// store. The falling sync below stays player-gated: s.isFalling is the
	// player's own state, and the mover's falling state rides its store.
	possessedGUID := s.possessedCreatureGUID()
	possessedMover := possessedGUID != 0
	if s.controlsVehicle() {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
				kit.setMovementFlags(info.Flags)
			}
		}
	} else if possessedMover {
		if s.server != nil {
			s.server.setCreatureMovementFlags(s.player.Map, s.player.InstanceID, possessedGUID, info.Flags)
		}
	} else {
		s.movementMu.Lock()
		s.lastMovementInfo.Flags = info.Flags
		s.movementMu.Unlock()
	}
	// MiscHandler.cpp:1398 — the acked flags become the mover's
	// m_movementInfo.flags, so Unit::IsFalling reads them until the next
	// movement packet; the knockback/not-active arms already sync them,
	// and this copy left them stale the same way (a can-fly ack clearing
	// FALLING still left an LFG teleport or logout wrongly denied, and
	// one setting it wrongly allowed). Gated on the player mover above:
	// a driving player's can-fly ack updates the vehicle's flags only.
	if !s.controlsVehicle() && !possessedMover {
		s.isFalling = info.Flags&movementFalling != 0
		s.isFallingFar = info.Flags&movementFallingFar != 0
		// Same single-word model for the can-fly latch and the
		// player status latches: the acked (sanitized) word is what
		// the next SetCanFly/SetHover early-false reads in C++.
		s.runtimeCanFly = info.Flags&movementCanFly != 0
		s.player.WaterWalking = info.Flags&movementWaterWalking != 0
		s.player.FeatherFalling = info.Flags&movementFallingSlow != 0
		s.player.Hovering = info.Flags&movementHover != 0
	}
	return true
}

func (s *session) handleMovement(ctx context.Context, opcode uint32, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// The instance-validity reset lives at the worldport ack
	// (MovementHandler.cpp:67-68, completeWorldPort), not here.
	b := protocol.NewReader(payload)
	guid, err := b.ReadPackedGUID()
	if err != nil {
		s.debug("movement rejected", "account", s.accountName, "reason", "malformed guid", "opcode", opcode)
		return true
	}
	// MovementHandler.cpp:294-298 — movement packets are dropped while the
	// mover's spline is not finalized. In Go that state is a taxi flight
	// (the arrival position is pinned at flight start and the flight spline
	// is server-driven), so mid-flight client movement is dropped like C++
	// drops it — never applied, never rebroadcast. The script-spline half
	// of the same gate is the next check below. MovementHandler.cpp:269
	// gates the teleport-pending drop on plrMover (plrMover &&
	// IsBeingTeleported()), so only packets from the player mover drop:
	// a possessed mover — plrMover null — is exempt, and so is a driven
	// vehicle, whose mover is the creature base, not the player. The
	// player's taxi flight is not the mover's spline either. Passenger
	// packets still carry the player GUID, so a teleport-pending
	// passenger still drops like C++'s plrMover arm.
	if (s.nearTeleportPending || s.farTeleportPending || s.inFlight) && guid == s.playerGUID {
		return true
	}
	// MovementHandler.cpp:294-298, script-spline half: a live player
	// script spline (launchPlayerScriptSpline / launchPlayerJumpSpline,
	// stamped in playerScriptMoveEnds) is a MoveSplineInit::Launch, so
	// the mover's spline is unfinalized until it lands and movement
	// packets from the player mover drop. Mover-scoped like the gate
	// above: a driven vehicle or possessed creature is a different
	// mover with its own (unmodeled) spline, so only player-GUID
	// packets drop. Knockback arms nothing here — the player arms of
	// Unit::KnockbackFrom / Unit::JumpTo send SMSG_MOVE_KNOCK_BACK
	// with no server spline (Unit.cpp:12510-12544, 12950-12972), so
	// C++ Finalized() stays true through a knockback. Charge does
	// launch a spline (MotionMaster::MoveCharge player arm,
	// MotionMaster.cpp:704-711) and handleEffectCharge arms the same
	// stamp for its flight window.
	if guid == s.playerGUID && !s.controlsVehicle() && s.possessedCreatureGUID() == 0 {
		if _, live := s.playerScriptMoveTypeNow(); live {
			return true
		}
	}
	// Mover resolution (MovementHandler.cpp:261): the tamper check runs
	// against mover = _player->GetUnitBeingMoved(), not the player. Boarding
	// a CAN_CONTROL seat charms the creature base (CHARM_TYPE_VEHICLE,
	// Unit.cpp:11878, gated on a unit base, Vehicle.cpp:871-873) and hands
	// the client its control (Player::SetClientControl ->
	// SetMovedUnit(vehicle), Player.cpp:24239-24272), so the driver's
	// movement packets carry the vehicle GUID. The old player-GUID-only
	// check rejected every one of them, freezing driven vehicles
	// server-side: the vehicle never moved and passengers never relocated.
	vehicleMover := s.controlsVehicle()
	moverGUID := s.playerGUID
	// MovementHandler.cpp:261 — mover is _player->GetUnitBeingMoved(),
	// which a possess hands to the creature (Player::SetClientControl ->
	// SetMovedUnit, Player.cpp:24239-24272), so a possessing player's
	// packets carry the creature GUID; plain charm never calls
	// SetClientControl, so only Possessed motions qualify (the
	// knockback-ack twin already resolves the same GUID).
	possessedMover := false
	possessedGUID := uint64(0)
	if vehicleMover {
		moverGUID = s.player.VehicleGUID
	} else if pg := s.possessedCreatureGUID(); pg != 0 {
		possessedMover = true
		possessedGUID = pg
		moverGUID = pg
	}
	if guid != moverGUID {
		prefix := payload
		if len(prefix) > 24 {
			prefix = prefix[:24]
		}
		s.debug("movement rejected", "account", s.accountName, "reason", "mover mismatch", "guid", guid, "expected", moverGUID, "prefix", hex.EncodeToString(prefix))
		return true
	}
	info, err := readMovementInfo(b)
	if err != nil {
		s.debug("movement rejected", "account", s.accountName, "reason", "malformed movement", "opcode", opcode, "error", err)
		return true
	}
	info.GUID = guid
	if !validMovementPosition(info.X, info.Y, info.Z, info.Orientation) {
		s.debug("movement rejected", "account", s.accountName, "reason", "invalid position", "guid", guid)
		return true
	}
	// MovementHandler.cpp:307 — the stale-packet distance runs against
	// the mover's position, which for a possessed mover is the creature's
	// motion coords, not the possessing player's. For a driven vehicle the
	// driver coords suffice: every vehicle-mover packet relocates the
	// driver to the previous packet's base coords plus the seat offset, so
	// the check compares against a point within one seat offset (plus one
	// packet of travel) of the base — far below the 533.33 threshold, and
	// the genuine pre-teleport stale packet still reads nowhere near it.
	moverX, moverY := s.player.X, s.player.Y
	if possessedMover && s.server != nil {
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, possessedGUID); motion != nil {
			moverX, moverY = motion.X, motion.Y
		}
		s.server.motionMu.Unlock()
	}
	if info.Flags&movementOnTransport != 0 && info.Transport != nil {
		// MovementHandler.cpp:307-311 — drop packets broadcast before a
		// teleport: the reported world position is nowhere near the server's.
		if math.Hypot(float64(info.X-moverX), float64(info.Y-moverY)) > terrainGridSize {
			s.debug("movement rejected", "account", s.accountName, "reason", "stale transport packet", "opcode", opcode)
			return true
		}
		// MovementHandler.cpp:312-318 — transports size limited: the client
		// reports the passenger's offset relative to the transport here, so an
		// offset past the deck (or the zeppelin-leave glitch that arrives with
		// absolute continent coordinates) is a tampered packet.
		if math.Abs(float64(info.Transport.X)) > 75 || math.Abs(float64(info.Transport.Y)) > 75 || math.Abs(float64(info.Transport.Z)) > 75 {
			s.debug("movement rejected", "account", s.accountName, "reason", "transport offset out of bounds", "opcode", opcode)
			return true
		}
		// MovementHandler.cpp:319-324 — the world position plus the
		// transport-relative offset must still be a valid map coordinate.
		if !validMovementPosition(info.X+info.Transport.X, info.Y+info.Transport.Y, info.Z+info.Transport.Z, info.Orientation+info.Transport.Orientation) {
			s.debug("movement rejected", "account", s.accountName, "reason", "transport combined position invalid", "opcode", opcode)
			return true
		}
	}
	info.Flags = s.sanitizeMovementFlags(info.Flags)
	// Unit::isMoving (Unit.h:1641) is HasUnitMovementFlag(MOVEMENTFLAG_MASK_MOVING)
	// (UnitDefines.h:250-254): forward/backward/strafe/falling/falling-far/
	// ascending/descending/spline-elevation. Turning alone is not moving
	// (MASK_TURNING is separate), and a falling-far (knocked-back) or
	// ascending/descending player counts as moving for the
	// SPELL_INTERRUPT_FLAG_MOVEMENT legs.
	isMove := info.Flags&(movementForward|movementBackward|movementStrafeLeft|movementStrafeRight|movementFalling|movementFallingFar|movementAscending|movementDescending|movementSplineElevation) != 0
	// MovementHandler.cpp:261/389 — the generic path assigns the packet to
	// the MOVER's m_movementInfo, so while driving (mover = vehicle) the
	// player's own flags are untouched: the cached IsFalling/isMoving
	// state and the movement-interrupt/auto-repeat legs below run only
	// for player-mover packets, and a falling/moving vehicle leaves the
	// driver's cached flags exactly as C++ leaves them.
	if !vehicleMover && !possessedMover {
		s.isMoving = isMove
		if isMove {
			// Break casts/channels with SPELL_INTERRUPT_FLAG_MOVEMENT.
			s.interruptSpellsOnMovement()
		}
		// No rooted/controlled reject here: HandleMovementOpcodes carries no
		// such gate (MovementHandler.cpp:423 even carries a @todo noting rooted
		// packets are not discarded) — the packet is applied and rebroadcast.
		isFalling := (info.Flags & movementFalling) != 0
		if opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND) {
			isFalling = false
		} else if opcode == uint32(protocol.OpcodeMSG_MOVE_JUMP) {
			isFalling = true
		}
		s.isFalling = isFalling
		s.isFallingFar = info.Flags&movementFallingFar != 0
		if isMove {
			// Movement interrupts land via interruptSpellsOnMovement above,
			// which gates on SPELL_INTERRUPT_FLAG_MOVEMENT (Spell::update,
			// Spell.cpp:3814-3831) — including the IsMoveAllowedChannel
			// channeled exemption. No unconditional interrupt here: C++
			// never breaks a cast whose InterruptFlags lack the movement bit.
			if s.autoRepeatSpell != 0 && s.autoRepeatSpell != 75 {
				s.autoRepeatSpell = 0
				s.autoRepeatTarget = 0
				s.sendAutoRepeatCancel(s.playerGUID)
			}
		}
	}
	// Vehicle passengers may only turn their own orientation when the seat
	// carries VEHICLE_SEAT_FLAG_ALLOW_TURNING (DBCEnums.h:462); an orientation
	// change on such a seat breaks auras with AURA_INTERRUPT_FLAG_TURNING
	// (0x10, SpellDefines.h:51), and a turn on a locked seat is ignored so
	// the server orientation stands. MovementHandler.cpp:390-402.
	// MovementHandler.cpp:386-402 — a vehicle passenger's movement packet
	// returns after the orientation leg: no UpdatePosition for the passenger.
	// A seat with CanControl is the C++ vehicle mover instead: its packets
	// drive the vehicle and relocate every passenger, so it keeps the full
	// path below.
	// MovementHandler.cpp:381-388 builds and broadcasts the movement packet
	// BEFORE the vehicle block, so a locked seat's broadcast and stored
	// movement info carry the client-reported orientation even though the
	// server orientation stands. Snapshot the pre-lock info for the
	// broadcast/storage below; the seat-lock overwrite on info stays
	// internal to Go's vehicle-mover model.
	broadcastInfo := info
	vehiclePassenger := false
	// The vehicle-mover path skips the passenger orientation leg: the
	// packet describes the vehicle, not the driver.
	if !vehicleMover && s.player.VehicleGUID != 0 && s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			if _, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID); seatInfo != nil {
				if seatInfo.HasFlag(wotlk.VehicleSeatFlagAllowTurning) {
					// MovementHandler.cpp:392-405 compares orientations
					// exactly here (no UpdatePosition fuzzy turn test).
					if info.Orientation != s.player.Orientation {
						// On a turning seat the reported orientation is
						// applied to the mover (mover->SetOrientation); the
						// passenger path returns before UpdatePosition, so
						// the orientation apply must not depend on the gated
						// bulk position apply below.
						s.player.Orientation = normalizeOrientation(info.Orientation)
						s.removeAurasWithInterruptFlags(auraInterruptFlagTurning)
					}
				} else {
					info.Orientation = s.player.Orientation
				}
				vehiclePassenger = !seatInfo.CanControl()
			}
		}
	}
	// A sitting player stands on any move or turn input (MovementHandler.cpp:404-405;
	// Unit::IsSitState, Unit.cpp:10542-10549 — SIT(1), SIT_CHAIR(2) and the
	// SIT_LOW/MEDIUM/HIGH_CHAIR(4/5/6) variants. The chairs are set server-side
	// (barber chairs, gameobjects.go), so they never arrive via the stand-state
	// opcode gate but must still stand here. SLEEP(3) is not a sit state.
	// Gated on not being a vehicle passenger, matching the C++ vehicle
	// block's early return. Unit::SetStandState (Unit.cpp:10557-10569) strips
	// AURA_INTERRUPT_FLAG_NOT_SEATED on the stand and sends
	// SMSG_STANDSTATE_UPDATE to the player directly.
	standState := s.player.StandState
	isSitState := standState == 1 || standState == 2 || (standState >= 4 && standState <= 6)
	if !possessedMover && s.player.VehicleGUID == 0 && isSitState &&
		info.Flags&(movementForward|movementBackward|movementStrafeLeft|movementStrafeRight|movementFalling|movementFallingFar|movementAscending|movementDescending|movementSplineElevation|movementTurnLeft|movementTurnRight|movementPitchUp|movementPitchDown) != 0 {
		s.setStandState(0)
		s.sendPlayerUpdate()
	}
	// MovementHandler.cpp:386-402 — a vehicle passenger's movement packet
	// returns after the orientation leg above: no UpdatePosition, no zone
	// update, no transport attachment, no passenger relocation, no duel
	// bounds. The passenger rides the vehicle; the client-reported
	// position is rebroadcast below but never becomes canonical.
	if vehicleMover {
		// The vehicle is the mover (MovementHandler.cpp:261-439 with
		// plrMover == null): the vehicle block's early return does not
		// apply (mover->GetVehicle() is null for the base itself), so the
		// vehicle takes UpdatePosition — CreatureRelocation fans the move
		// out to every passenger (Map.cpp:1136) — and every plrMover-gated
		// arm below (sit-state clear, fall info, undermap void damage,
		// transport attach, swim state) is skipped.
		// MovementHandler.cpp:344-350 — the stray-flag strip runs only
		// when the mover has neither transport nor vehicle: a vehicle base
		// riding a transport (motion TransportGUID, set for transport-map
		// spawn passengers) or seated in another vehicle keeps the flag,
		// and so does a packet naming a real transport gameobject. The
		// common driven vehicle has neither, so it still strips exactly
		// as before; no attach leg rides the kept flag (plrMover-gated
		// in C++, skipped for movers here).
		if info.Flags&movementOnTransport != 0 {
			keepTransport := false
			if s.server != nil {
				s.server.motionMu.Lock()
				if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); motion != nil {
					keepTransport = motion.TransportGUID != 0 || motion.VehicleGUID != 0
				}
				s.server.motionMu.Unlock()
				if !keepTransport && info.Transport != nil {
					_, keepTransport = s.server.transportSpawnForGUID(info.Transport.GUID)
				}
			}
			if !keepTransport {
				info.Flags &^= movementOnTransport
				info.Transport = nil
				broadcastInfo.Flags &^= movementOnTransport
				broadcastInfo.Transport = nil
			}
		}
		if s.server != nil {
			// MovementHandler.cpp:404 — mover->UpdatePosition runs for the
			// vehicle base itself (its GetVehicle() is null, so the
			// vehicle block's early return does not apply); the kit
			// position below is not the base's server-side coords, so
			// write the motion too, unlocked before the relocate like
			// the possessed branch (relocate locks motionMu itself).
			s.server.motionMu.Lock()
			motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
			turned, relocated := true, true
			onVehicle := false
			baseX, baseY, baseZ, baseO := info.X, info.Y, info.Z, normalizeOrientation(info.Orientation)
			if motion != nil {
				// Unit::UpdatePosition (Unit.cpp:13401-13418) for the base:
				// sub-threshold deltas drop, orientation normalizes, and
				// _positionUpdateInfo feeds the aura strip below. A
				// driven base can itself be seated (GetVehicle()
				// non-null), which gates the MOVE strip.
				turned = unitTurned(motion.Orientation, info.Orientation)
				relocated = unitRelocated(motion.X, motion.Y, motion.Z, info.X, info.Y, info.Z)
				if relocated {
					motion.X, motion.Y, motion.Z = info.X, info.Y, info.Z
				}
				if relocated || turned {
					motion.Orientation = baseO
				}
				baseX, baseY, baseZ, baseO = motion.X, motion.Y, motion.Z, motion.Orientation
				onVehicle = motion.VehicleGUID != 0
			}
			s.server.motionMu.Unlock()
			if motion != nil {
				s.server.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
			}
			if relocated || turned {
				if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
					kit.setPosition(baseX, baseY, baseZ, baseO)
				}
				s.server.relocatePassengers(s.player.Map, s.player.InstanceID, s.player.VehicleGUID, baseX, baseY, baseZ, baseO)
			}
		}
		// The driver rides the vehicle: zone and duel state follow the
		// driver's relocated position. Go-model compensation — C++ runs no
		// zone arm in this handler.
		s.updateZoneAndArea(ctx, false)
		s.checkDuelBounds()
	} else if possessedMover {
		// MovementHandler.cpp:261/389-439 — the mover is the possessed
		// creature (plrMover null): it takes UpdatePosition, and every
		// plrMover arm (sit-state, fall info, undermap, transport
		// attach, swim, fall damage, DB save) is skipped. The broadcast
		// tail below still carries the packet with the creature GUID to
		// the set, like mover->SendMessageToSet.
		if s.server != nil {
			s.server.motionMu.Lock()
			motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, possessedGUID)
			var onTransportOrVehicle bool
			turned, relocated, onVehicle := false, false, false
			if motion != nil {
				// Unit::UpdatePosition (Unit.cpp:13401-13418) for the
				// possessed mover, as on the vehicle-mover arm above.
				turned = unitTurned(motion.Orientation, info.Orientation)
				relocated = unitRelocated(motion.X, motion.Y, motion.Z, info.X, info.Y, info.Z)
				if relocated {
					motion.X, motion.Y, motion.Z = info.X, info.Y, info.Z
				}
				if relocated || turned {
					motion.Orientation = normalizeOrientation(info.Orientation)
				}
				onVehicle = motion.VehicleGUID != 0
				onTransportOrVehicle = motion.TransportGUID != 0 || motion.VehicleGUID != 0
			}
			s.server.motionMu.Unlock()
			if motion != nil {
				// MovementHandler.cpp:344-350 — a mover with neither
				// transport nor vehicle loses a stray ONTRANSPORT flag,
				// unless the packet's transport GUID names a real
				// transport gameobject (the server-side spawn lookup is
				// mover-agnostic, so the GO-type leg applies here too).
				if !onTransportOrVehicle && info.Flags&movementOnTransport != 0 {
					keepTransport := false
					if info.Transport != nil {
						_, keepTransport = s.server.transportSpawnForGUID(info.Transport.GUID)
					}
					if !keepTransport {
						info.Flags &^= movementOnTransport
						info.Transport = nil
						broadcastInfo.Flags &^= movementOnTransport
						broadcastInfo.Transport = nil
					}
				}
				s.server.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
				// Unlocked first: relocate locks motionMu itself. The
				// passenger fan-out rides the relocated/turn legs only
				// (Unit.cpp:13409-13418).
				if relocated || turned {
					s.server.syncCreatureVehiclePassengers(motion)
				}
			}
		}
	} else if !vehiclePassenger {
		// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570): every world
		// tick C++ strips auras with AURA_INTERRUPT_FLAG_TURNING when the
		// player's orientation changed, and AURA_INTERRUPT_FLAG_MOVE when the
		// position moved and the player is not on a vehicle. The Go tree has
		// no world-tick unit update, so the strip rides this packet-driven
		// position apply. Turned/relocated mirror Unit::UpdatePosition's
		// _positionUpdateInfo (Unit.cpp:13401-13404): orientation delta (the
		// fuzzy angular-distance check) and XYZ delta past 0.001. Teleports
		// never pass through here (handleMoveTeleportAck applies the
		// destination directly), matching C++ Relocate which sets no
		// _positionUpdateInfo. Vehicle passengers return above; the
		// turning-seat arm already strips their TURNING auras.
		turned := unitTurned(s.player.Orientation, info.Orientation)
		relocated := unitRelocated(s.player.X, s.player.Y, s.player.Z, info.X, info.Y, info.Z)
		// Unit::UpdatePosition (Unit.cpp:13409-13418) applies the packet
		// coords only on the relocated leg and the orientation only on
		// relocated||turn; sub-threshold deltas are dropped, not snapped,
		// and Relocate/SetOrientation normalizes the stored orientation.
		if relocated {
			s.player.X, s.player.Y, s.player.Z = info.X, info.Y, info.Z
			// Map::PlayerRelocation (Map.cpp:1110) ends in
			// UpdateObjectVisibility(false): the deferred notify mark
			// ProcessRelocationNotifies consumes on the grid timer.
			if s.server != nil {
				s.server.updateUnitVisibility(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, false)
			}
		}
		if relocated || turned {
			s.player.Orientation = normalizeOrientation(info.Orientation)
		}
		if turned {
			s.removeAurasWithInterruptFlags(auraInterruptFlagTurning)
		}
		if relocated && s.player.VehicleGUID == 0 {
			s.removeAurasWithInterruptFlags(auraInterruptFlagMove)
		}
		// MovementHandler.cpp:408-426 (HandleMovementOpcodes undermap leg):
		// below the map's minimum height the player is out of bounds — set
		// PLAYER_FLAGS_IS_OUT_OF_BOUNDS, take void damage, and corpse if
		// still alive (GM/etc). The threshold is Map::GetMinHeight over
		// the tile flight-bounds planes (mapMinHeight, -500 with no
		// planes). Battleground::HandlePlayerUnderMap has no override
		// anywhere in C++ (base returns false, Battleground.h:473), so
		// the BG gate is a documented no-bridge and the leg always runs.
		// Kept on the non-vehicle path like C++ (the vehicle block
		// returns before UpdatePosition).
		if info.Z < s.server.mapMinHeight(s.player.Map, info.X, info.Y) {
			if s.player.Health > 0 {
				if s.player.PlayerFlags&playerFlagOutOfBounds == 0 {
					s.player.PlayerFlags |= playerFlagOutOfBounds
					s.sendPlayerUpdate()
				}
				s.environmentalDamage(ctx, damageFallToVoid, s.player.MaxHealth)
				if s.player.Health > 0 {
					// Player can be alive if GM/etc: C++ forces CORPSE
					// state anyway ("change the death state to CORPSE to
					// prevent the death timer from starting in the next
					// player update"). No durability: void deaths never
					// cost durability (Player.cpp:793-803).
					s.player.Health = 0
					s.killPlayer(ctx, nil, false, false)
				}
			}
		} else if s.player.PlayerFlags&playerFlagOutOfBounds != 0 {
			s.player.PlayerFlags &^= playerFlagOutOfBounds
			s.sendPlayerUpdate()
		}
		s.updateZoneAndArea(ctx, false)
		previousTransportGUID := s.player.TransportGUID
		reportedTransportGUID := uint64(0)
		reportedOnTransport := info.Flags&movementOnTransport != 0 && info.Transport != nil
		if reportedOnTransport {
			reportedTransportGUID = info.Transport.GUID
		}
		if s.server != nil {
			contactGUID := uint64(0)
			contactDistance := math.MaxFloat64
			if reportedOnTransport {
				contactGUID = reportedTransportGUID
			} else {
				probeDistance := s.server.Config.VisibilityDistanceContinents
				if probeDistance <= 0 {
					probeDistance = 150
				}
				for _, transport := range s.server.nearbyTransportSpawns(*s.player, probeDistance) {
					distance := math.Hypot(float64(transport.X-s.player.X), float64(transport.Y-s.player.Y))
					if distance < contactDistance {
						contactDistance, contactGUID = distance, transportGUID(transport.GUID)
					}
				}
			}
			if contactGUID == 0 {
				s.transportContactProbeGUID, s.transportContactProbeAt = 0, time.Time{}
			} else if contactGUID != s.transportContactProbeGUID || time.Since(s.transportContactProbeAt) >= time.Second {
				s.transportContactProbeGUID, s.transportContactProbeAt = contactGUID, time.Now()
				s.debug("transport proximity movement", "player_guid", s.playerGUID, "player_map", s.player.Map, "player_x", s.player.X, "player_y", s.player.Y, "player_z", s.player.Z, "transport_guid", contactGUID, "transport_distance", contactDistance, "reported_transport_guid", reportedTransportGUID, "reported_on_transport", reportedOnTransport, "movement_flags", info.Flags)
			}
		}
		if info.Flags&movementOnTransport != 0 && info.Transport != nil {
			canonicalTransportGUID := info.Transport.GUID
			if s.player.VehicleGUID == 0 && s.server != nil {
				// AddPassenger returns when the transport is not in
				// world (Transport.cpp:251-252) and the caller
				// resolves it on the player's own map
				// (MovementHandler.cpp GetMap()->GetTransport): a
				// reported GUID for a transport on another map or
				// in another instance never boards.
				if spawn, found := s.server.transportSpawnForGUID(canonicalTransportGUID); found && spawn.Map == s.player.Map && s.server.transportInstanceMatches(canonicalTransportGUID, s.player.InstanceID) {
					canonicalTransportGUID = transportGUID(spawn.GUID)
				} else {
					info.Flags &^= movementOnTransport
					info.Transport = nil
					broadcastInfo.Flags &^= movementOnTransport
					broadcastInfo.Transport = nil
				}
			}
			if info.Transport != nil {
				info.Transport.GUID = canonicalTransportGUID
				s.player.TransportGUID = canonicalTransportGUID
				s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = info.Transport.X, info.Transport.Y, info.Transport.Z, info.Transport.Orientation
				s.player.TransportSeat = info.Transport.Seat
			}
		}
		if info.Flags&movementOnTransport == 0 || info.Transport == nil {
			s.player.TransportGUID = 0
			s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = 0, 0, 0, 0
			s.player.TransportSeat = -1 // TransportInfo::Reset (MovementInfo.h:40)
		}
		if previousTransportGUID != 0 && s.player.TransportGUID == 0 {
			// RemovePassenger SetFallInformation(0, posZ)
			// (Transport.cpp:293): disembarking resets the fall
			// baseline so the drop off the deck is not measured
			// from the boarding height.
			s.lastFallZ, s.lastFallTime = s.player.Z, 0
		}
		if previousTransportGUID != s.player.TransportGUID {
			s.debug("transport attachment changed", "player_guid", s.playerGUID, "previous_transport_guid", previousTransportGUID, "transport_guid", s.player.TransportGUID, "reported_transport_guid", reportedTransportGUID, "reported_on_transport", reportedOnTransport)
		}
		if s.server != nil && (relocated || turned) {
			// The vehicle-mover branch above (579) and the creature sync
			// both set the kit's position before relocating; the walking
			// branch never did, so a player base's kit sat at its
			// creation coords while its passengers relocated from packet
			// coords. C++ has no separate kit position (the vehicle IS
			// the unit), so the kit tracks the base here in both arms:
			// the ridden kit when seated, the player's own kit when
			// walking as a base.
			if s.player.VehicleGUID != 0 {
				if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
					kit.setPosition(s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
				}
				s.server.relocatePassengers(s.player.Map, s.player.InstanceID, s.player.VehicleGUID, s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
			} else {
				if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID); kit != nil {
					kit.setPosition(s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
				}
				s.server.relocatePassengers(s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
			}
		}
		s.checkDuelBounds()
	}

	// Swimming state and breath mirror timer updates (TC MovementHandler.cpp:366-369):
	// on a flag/latch mismatch SetInWater(!latch || Map::IsUnderWater(pos))
	// — entering follows the MOVEMENTFLAG_SWIMMING bit, but leaving keeps
	// InWater while the reported position is still under water (jumping
	// under water with the flag absent); the Map twin queries water and
	// ocean only (Map.cpp:2919-2922). START_SWIM/STOP_SWIM carry no
	// override in C++.
	// The swim arm is plrMover-gated in C++ (MovementHandler.cpp:366-369);
	// a driven vehicle's packets never touch the driver's swim state.
	if !vehicleMover && !possessedMover {
		wasSwimming := s.isSwimming
		isSwimming := info.Flags&movementSwimming != 0
		if !isSwimming && wasSwimming && s.server != nil && s.player != nil &&
			s.server.mapIsUnderWater(s.player.Map, info.X, info.Y, info.Z) {
			isSwimming = true
		}
		s.isSwimming = isSwimming
		if isSwimming && !wasSwimming {
			// Player::SetInWater (Player.cpp:2401-2415): entering
			// water strips NOT_ABOVEWATER auras — flying mounts
			// carry it, ground mounts do not (post-3.1). The strip
			// reads AuraInterruptFlags from the deployed Spell.dbc
			// (disk wins over seed); the embedded seed Spell.dbc
			// holds no mount spells, so in a seed-only deployment
			// there is nothing to strip.
			s.removeAurasWithInterruptFlags(auraInterruptFlagNotAboveWater)
			s.handleEnterSwimming()
			s.darkWaterCell = -1
			// Unit::ProcessTerrainStatusUpdate (Unit.cpp:3292-3294): the
			// liquid-spell leg is skipped while flying — IsFlying is
			// FLYING | DISABLE_GRAVITY (Unit.h:1644).
			if info.Flags&(movementFlying|movementDisableGravity) == 0 {
				s.updateLiquidSpell(ctx)
			}
		} else if !isSwimming && wasSwimming {
			// Player::SetInWater exit arm: leaving water strips
			// NOT_UNDERWATER auras.
			s.removeAurasWithInterruptFlags(auraInterruptFlagNotUnderwater)
			s.handleExitSwimming()
			s.setInDarkWater(false)
			s.darkWaterCell = -1
			if info.Flags&(movementFlying|movementDisableGravity) == 0 {
				s.updateLiquidSpell(ctx)
			}
		}
		// Unit::ProcessTerrainStatusUpdate (Unit.cpp:3292-3305): every
		// position update strips the water-state auras — NOT_ABOVEWATER
		// while swimming, NOT_UNDERWATER otherwise — for a
		// player-controlled unit that is not flying (IsFlying, as
		// above). The transition arms above are Player::SetInWater
		// (Player.cpp:2401-2415), which has no flying gate; this leg
		// catches auras gained mid-state — a NOT_ABOVEWATER aura
		// applied while already swimming, or a NOT_UNDERWATER aura
		// gained on dry land — which C++ strips on the next position
		// update and Go previously kept until the next swim transition.
		if info.Flags&(movementFlying|movementDisableGravity) == 0 {
			if isSwimming {
				s.removeAurasWithInterruptFlags(auraInterruptFlagNotAboveWater)
			} else {
				s.removeAurasWithInterruptFlags(auraInterruptFlagNotUnderwater)
			}
		}
	}

	// Dark-water (fatigue) state from the server liquid model (TC
	// Player::ProcessTerrainStatusUpdate, Player.cpp:24521-24545): the
	// grid liquid type flags carry the dark-water bit. Re-evaluate when
	// a swimming player enters a new liquid cell-group, so swimming out
	// into dark water starts fatigue without a swim-flag transition;
	// the swim-exit arm above already cleared it. Dark water has no
	// swimming condition in C++ (Player.cpp:24538-24542); only the
	// !GetTransport() gate applies to it — the MO transport, not the
	// vehicle a rider sits in (playerTransportGUID, transports.go):
	// a vehicle rider off a transport deck takes dark water, a deck
	// passenger who boarded a cannon does not. Lava state rides the same
	// cell-change query (Player.cpp:24547-24551: UNDERWATER_INLAVA from
	// the magma type bit + IN_CONTACT = IN_WATER | UNDER_WATER |
	// WATER_WALK, Map.h:153), but it is NOT swimming-gated and NOT
	// transport-gated: wading in shallow lava or water-walking on it
	// still burns, as in C++. While in lava or dark water the query runs
	// on every movement packet, so walking out of a small pool inside one
	// cell still clears the state (the else-clear at :24561-24563 runs on
	// every position update in C++).
	if !vehicleMover && !possessedMover && s.player != nil {
		if key := terrainLiquidCellKey(s.player.X, s.player.Y); key != s.darkWaterCell || s.inLava || s.inDarkWater {
			s.darkWaterCell = key
			terrainStatus := s.server.mapFullTerrainStatus(s.player.Map, s.player.X, s.player.Y, s.player.Z, liquidTypeAll, s.playerLiquidCollisionHeight())
			status, data := terrainStatus.liquidStatus, terrainStatus.liquidInfo
			s.setInDarkWater(s.server.playerTransportGUID(s.player) == 0 && status != liquidStatusNoWater && data.typeFlags&liquidTypeDarkWater != 0)
			// Unit::ProcessTerrainStatusUpdate (Unit.cpp:3292-3320) runs
			// on every position update, gated on the server-computed
			// liquid status — not on the client swimming flag — so a
			// player under water without the flag still swaps liquid
			// spells when the cell changes. The flying gate is IsFlying
			// (FLYING | DISABLE_GRAVITY, Unit.h:1644).
			if info.Flags&(movementFlying|movementDisableGravity) == 0 {
				s.updateLiquidSpell(ctx)
			}
			s.setInLava(status != liquidStatusNoWater && data.typeFlags&liquidTypeMagma != 0 &&
				status&(liquidStatusInWater|liquidStatusUnderWater|liquidStatusWaterWalk) != 0)
		}
	}

	// In flight cancels dark water / fatigue (TC Player.cpp:24539)
	if s.isInFlight() && s.inDarkWater {
		s.setInDarkWater(false)
	}

	// Fall damage generation and parachute interrupts (TC MovementHandler.cpp:359-365)
	// HandleFall is plrMover-gated; the LANDING-aura strip hits the mover, not
	// plrMover — a driven vehicle base loses its LANDING auras through the
	// creature-aura bridge below, never the driver.
	if !vehicleMover && !possessedMover {
		if opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND) {
			s.handleFall(ctx, info)
		}
		if opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND) || opcode == uint32(protocol.OpcodeMSG_MOVE_START_SWIM) {
			s.removeAurasWithInterruptFlags(auraInterruptFlagLanding)
		}
	}
	// MovementHandler.cpp:364 — the LANDING strip runs on the mover, so a
	// possessed creature loses its LANDING auras (parachutes) on FALL_LAND /
	// START_SWIM through the creature-aura bridge; HandleFall stays
	// plrMover-gated above, so no fall damage belongs here.
	if possessedMover && s.server != nil && (opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND) || opcode == uint32(protocol.OpcodeMSG_MOVE_START_SWIM)) {
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, possessedGUID)
		s.server.motionMu.Unlock()
		if motion != nil {
			s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagLanding)
		}
	}
	// MovementHandler.cpp:364 — the same mover strip for a driven vehicle
	// base: the base is a world creature motion, so its auras live in the
	// same activeCreatureAuras store the possessed arm reads (a nil motion
	// — e.g. a kit with no world creature behind it — strips nothing).
	if vehicleMover && s.server != nil && (opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND) || opcode == uint32(protocol.OpcodeMSG_MOVE_START_SWIM)) {
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
		s.server.motionMu.Unlock()
		if motion != nil {
			s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagLanding)
		}
	}
	// Player::UpdateFallInformationIfNeed runs only on the non-vehicle path
	// (after UpdatePosition, MovementHandler.cpp:404-406); a vehicle
	// passenger keeps the fall state the vehicle controller's packets set.
	if !vehicleMover && !vehiclePassenger && !possessedMover {
		s.updateFallInformationIfNeed(info, uint16(opcode))
	}

	if !vehicleMover && !vehiclePassenger && !possessedMover && (opcode == uint32(protocol.OpcodeMSG_MOVE_STOP) || opcode == uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT) || opcode == uint32(protocol.OpcodeMSG_MOVE_FALL_LAND)) {
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx,
				"UPDATE characters SET position_x = ?, position_y = ?, position_z = ?, orientation = ?, map = ?, zone = ? WHERE guid = ?",
				info.X, info.Y, info.Z, info.Orientation, s.player.Map, s.player.Zone, s.playerGUID)
		}
	}
	// MovementHandler.cpp:371-379 — the server rebroadcasts the movement packet
	// with the client timestamp shifted onto the server clock by the time-sync
	// clock delta; with no sync sample established (or the sum leaving u32
	// range) the server game time is written instead, and the stored movement
	// info carries the rewritten time like C++'s m_movementInfo = movementInfo.
	moveTime := int64(info.Time) + s.timeSyncClockDelta
	if s.timeSyncClockDelta == 0 || moveTime < 0 || moveTime > 0xFFFFFFFF {
		s.debug("movement time fallback", "account", s.accountName, "reason", "no clock delta or overflow")
		broadcastInfo.Time = gameTimeMS()
	} else {
		broadcastInfo.Time = uint32(moveTime)
	}
	// MovementHandler.cpp:389 — the generic path stores the packet on the
	// MOVER's m_movementInfo: a driven vehicle's packet belongs to the
	// vehicle kit's store, a possessed creature's to its motion's store,
	// and only a player mover's to the session store (knockback /
	// not-active / dismiss all assign _player). The player-scoped
	// readers (KillPlayer flying check, player:IsFlying, archer victim
	// flying, movementInfoForCreate) keep reading the frozen
	// pre-boarding flags. The broadcast below still carries the vehicle
	// packet to the set.
	if vehicleMover {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
				kit.setMovementInfo(broadcastInfo)
			}
		}
	} else if possessedMover {
		if s.server != nil {
			s.server.setCreatureMovementInfo(s.player.Map, s.player.InstanceID, possessedGUID, broadcastInfo)
		}
	} else {
		s.setLastMovementInfo(broadcastInfo)
	}
	packet := protocol.NewBuffer(len(payload))
	writeMovementInfo(packet, broadcastInfo)
	s.server.broadcastMovement(uint16(opcode), packet.Bytes(), broadcastInfo, s)
	s.debug("movement accepted", "account", s.accountName, "guid", guid, "x", broadcastInfo.X, "y", broadcastInfo.Y, "z", broadcastInfo.Z)
	if !vehiclePassenger && !possessedMover && s.player.FarsightGUID == 0 {
		// A bound/far-sighting observer's visibility stays centered on
		// the viewpoint (UpdateVisibilityForPlayer visits around m_seer,
		// Player.cpp:22794-22799), so body movement streams nothing —
		// the viewpoint stream at the set site and the body re-stream at
		// the clear site own the neighbourhood. The possessed-mover arm
		// below is unaffected (possess sets no FarsightGUID in Go).
		dx := float64(info.X - s.lastStreamX)
		dy := float64(info.Y - s.lastStreamY)
		if dx*dx+dy*dy > 30.0*30.0 {
			s.streamNearbyObjects(ctx)
		}
	}
	// Player.cpp:24261-24269 — SetClientControl moves the possessing player's
	// viewpoint onto the possessed creature, so its neighbourhood stream
	// centers on the creature's coords, not the stationary player's; the
	// shared lastStream anchor re-syncs on the player side at unpossess
	// (the first player packet then streams the player's neighbourhood).
	if possessedMover {
		dx := float64(info.X - s.lastStreamX)
		dy := float64(info.Y - s.lastStreamY)
		if dx*dx+dy*dy > 30.0*30.0 {
			s.streamNearbyObjectsAt(ctx, info.X, info.Y, info.Z)
		}
	}
	// A player viewpoint target walks the same way a creature target does:
	// observers bound to this player need the neighbourhood around the new
	// coords re-streamed, or stationary objects the player approaches
	// never arrive (see reStreamFarsightObservers). Vehicle and possessed
	// movers carry another GUID, so only the plain player path re-streams
	// here; the possessed creature's own legs are the creature-target arm.
	if !vehicleMover && !possessedMover {
		s.server.reStreamFarsightObservers(s.player.Map, s.player.InstanceID, true, guid, info.X, info.Y, info.Z, false)
	}
	return true
}

func (s *session) handleSetActiveMover(payload []byte) bool {
	reader := protocol.NewReader(payload)
	guid, err := reader.ReadU64()
	if err != nil {
		return true
	}
	// MovementHandler.cpp:518-528 — the client names the active mover; C++
	// only logs a mismatch against GetUnitBeingMoved() (the vehicle while
	// driving, the possessed creature while possessing) and applies nothing.
	if moverGUID := s.moverGUID(); guid != moverGUID && guid != s.possessedCreatureGUID() {
		s.debug("active mover mismatch", "account", s.accountName, "guid", guid, "expected", moverGUID)
	}
	return true
}

func (s *session) handleTimeSyncResponse(payload []byte) bool {
	recvMS := gameTimeMS()
	reader := protocol.NewReader(payload)
	counter, err := reader.ReadU32()
	if err != nil {
		return true
	}
	clientTime, err := reader.ReadU32()
	if err != nil {
		return true
	}
	s.debug("time sync response", "account", s.accountName, "counter", counter, "client_time", clientTime)
	// MovementHandler.cpp:658-689 — responses to unknown counters are dropped.
	sentAt, ok := s.timeSyncPending[counter]
	if !ok {
		return true
	}
	delete(s.timeSyncPending, counter)
	// Half of the round trip is attributed to the request leg, the other half
	// to the response leg; the delta then maps client timestamps onto the
	// server clock (serverTime = clockDelta + clientTime).
	roundTrip := recvMS - sentAt
	lagDelay := roundTrip / 2
	clockDelta := int64(sentAt+lagDelay) - int64(clientTime)
	// C++'s _timeSyncClockDeltaQueue is unbounded (MovementHandler.cpp:693);
	// no cap is applied here either.
	s.timeSyncClockDeltaQueue = append(s.timeSyncClockDeltaQueue, timeSyncSample{clockDelta: clockDelta, latency: roundTrip})
	s.computeNewClockDelta()

	if s.playerLoaded && !s.questStatusSent {
		s.questStatusSent = true
		if !s.sendQuestgiverStatusMultiple(context.Background()) {
			return true
		}
		if !s.sendTaxiNodeStatusMultiple(context.Background()) {
			return true
		}
	}
	return true
}

// resetTimeSync clears the pending time-sync requests and restarts the
// counter (WorldSession::ResetTimeSync, WorldSession.cpp:1682-1686), used when
// the player is added to a map and the clock exchange starts over.
func (s *session) resetTimeSync() {
	s.timeSyncNextCounter = 0
	s.timeSyncPending = make(map[uint32]uint32)
}

// recordTimeSyncSent registers the server send time of a SMSG_TIME_SYNC_REQ
// (WorldSession::SendTimeSync, WorldSession.cpp:1689-1697).
func (s *session) recordTimeSyncSent(counter uint32) {
	if s.timeSyncPending == nil {
		s.timeSyncPending = make(map[uint32]uint32)
	}
	s.timeSyncPending[counter] = gameTimeMS()
}

// computeNewClockDelta recomputes the session's time-sync clock delta from the
// sample queue (WorldSession::ComputeNewClockDelta, MovementHandler.cpp:690-725):
// the mean of the clock deltas whose round-trip latency is below
// median+stddev (population variance, boost::accumulators semantics), adopted
// only when it drifts more than 25ms; with no passing samples and no delta
// established yet, the most recent sample is used verbatim.
func (s *session) computeNewClockDelta() {
	n := len(s.timeSyncClockDeltaQueue)
	if n == 0 {
		return
	}
	latencies := make([]float64, n)
	for i, sample := range s.timeSyncClockDeltaQueue {
		latencies[i] = float64(sample.latency)
	}
	sort.Float64s(latencies)
	var median float64
	if n%2 == 1 {
		median = latencies[n/2]
	} else {
		median = (latencies[n/2-1] + latencies[n/2]) / 2
	}
	mean := 0.0
	for _, latency := range latencies {
		mean += latency
	}
	mean /= float64(n)
	variance := 0.0
	for _, latency := range latencies {
		dev := latency - mean
		variance += dev * dev
	}
	variance /= float64(n)
	threshold := uint32(math.Round(median)) + uint32(math.Round(math.Sqrt(variance)))
	var sum int64
	passing := 0
	for _, sample := range s.timeSyncClockDeltaQueue {
		if sample.latency < threshold {
			sum += sample.clockDelta
			passing++
		}
	}
	if passing != 0 {
		newDelta := int64(math.Round(float64(sum) / float64(passing)))
		if newDelta-s.timeSyncClockDelta > 25 || s.timeSyncClockDelta-newDelta > 25 {
			s.timeSyncClockDelta = newDelta
		}
	} else if s.timeSyncClockDelta == 0 {
		s.timeSyncClockDelta = s.timeSyncClockDeltaQueue[n-1].clockDelta
	}
}

func readMovementInfo(b *protocol.Buffer) (movementInfo, error) {
	var result movementInfo
	var err error
	if result.Flags, err = b.ReadU32(); err != nil {
		return result, err
	}
	if result.Flags2, err = b.ReadU16(); err != nil {
		return result, err
	}
	if result.Time, err = b.ReadU32(); err != nil {
		return result, err
	}
	values := []*float32{&result.X, &result.Y, &result.Z, &result.Orientation}
	for _, value := range values {
		if *value, err = b.ReadF32(); err != nil {
			return result, err
		}
	}
	// The XYZO streamer relocates through SetOrientation
	// (Position.cpp:210-215), so the stored orientation is normalized
	// before any comparison or broadcast.
	result.Orientation = normalizeOrientation(result.Orientation)
	if result.Flags&movementOnTransport != 0 {
		transport := &transportMovement{}
		if transport.GUID, err = b.ReadPackedGUID(); err != nil {
			return result, err
		}
		values = []*float32{&transport.X, &transport.Y, &transport.Z, &transport.Orientation}
		for _, value := range values {
			if *value, err = b.ReadF32(); err != nil {
				return result, err
			}
		}
		transport.Orientation = normalizeOrientation(transport.Orientation)
		if transport.Time, err = b.ReadU32(); err != nil {
			return result, err
		}
		if transport.Seat, err = b.ReadI8(); err != nil {
			return result, err
		}
		if result.Flags2&movement2Interpolated != 0 {
			if transport.Time2, err = b.ReadU32(); err != nil {
				return result, err
			}
			transport.HasTime2 = true
		}
		result.Transport = transport
	}
	if result.Flags&(movementSwimming|movementFlying) != 0 || result.Flags2&movement2Pitch != 0 {
		if result.Pitch, err = b.ReadF32(); err != nil {
			return result, err
		}
		result.HasPitch = true
	}
	if result.FallTime, err = b.ReadU32(); err != nil {
		return result, err
	}
	if result.Flags&movementFalling != 0 {
		for index := range result.Jump {
			if result.Jump[index], err = b.ReadF32(); err != nil {
				return result, err
			}
		}
		result.HasJump = true
	}
	if result.Flags&movementSplineElevation != 0 {
		if result.SplineElevation, err = b.ReadF32(); err != nil {
			return result, err
		}
		result.HasSpline = true
	}
	return result, nil
}

func writeMovementInfo(b *protocol.Buffer, info movementInfo) {
	b.WritePackedGUID(info.GUID)
	writeRawMovementInfo(b, info)
}

func writeRawMovementInfo(b *protocol.Buffer, info movementInfo) {
	// Unit::BuildMovementPacket (Unit.cpp:13269-13290) is flag-gated only:
	// the transport block (and its interpolated time2) is written whenever
	// the flag is set, because C++'s transport struct always exists. Go's
	// Transport pointer can be nil (e.g. a flag-only copy such as the
	// can-fly ack's, MiscHandler.cpp:1398); synthesize the ctor/Reset
	// block (MovementInfo.h:35-44: empty GUID, pos 0, seat -1, times 0)
	// so the flag and the struct-gated block below match C++ exactly.
	if info.Flags&movementOnTransport != 0 && info.Transport == nil {
		info.Transport = &transportMovement{Seat: -1}
	}
	b.WriteU32(info.Flags)
	b.WriteU16(info.Flags2)
	b.WriteU32(info.Time)
	b.WriteF32(info.X)
	b.WriteF32(info.Y)
	b.WriteF32(info.Z)
	b.WriteF32(info.Orientation)
	if info.Flags&movementOnTransport != 0 && info.Transport != nil {
		b.WritePackedGUID(info.Transport.GUID)
		b.WriteF32(info.Transport.X)
		b.WriteF32(info.Transport.Y)
		b.WriteF32(info.Transport.Z)
		b.WriteF32(info.Transport.Orientation)
		b.WriteU32(info.Transport.Time)
		b.WriteI8(info.Transport.Seat)
		if info.Flags2&movement2Interpolated != 0 {
			b.WriteU32(info.Transport.Time2)
		}
	}
	if info.Flags&(movementSwimming|movementFlying) != 0 || info.Flags2&movement2Pitch != 0 {
		b.WriteF32(info.Pitch)
	}
	b.WriteU32(info.FallTime)
	if info.Flags&movementFalling != 0 {
		for _, value := range info.Jump {
			b.WriteF32(value)
		}
	}
	if info.Flags&movementSplineElevation != 0 {
		b.WriteF32(info.SplineElevation)
	}
}

func (s *session) setLastMovementInfo(info movementInfo) {
	if s == nil {
		return
	}
	if info.Transport != nil {
		transport := *info.Transport
		info.Transport = &transport
	}
	s.movementMu.Lock()
	s.lastMovementInfo, s.lastMovementInfoSet = info, true
	s.movementMu.Unlock()
}

func (s *session) clearLastMovementInfo() {
	if s == nil {
		return
	}
	s.movementMu.Lock()
	s.lastMovementInfo, s.lastMovementInfoSet = movementInfo{}, false
	s.movementMu.Unlock()
}

func (s *session) lastMovementInfoSnapshot() (movementInfo, bool) {
	if s == nil {
		return movementInfo{}, false
	}
	s.movementMu.RLock()
	info, exists := s.lastMovementInfo, s.lastMovementInfoSet
	s.movementMu.RUnlock()
	if info.Transport != nil {
		transport := *info.Transport
		info.Transport = &transport
	}
	return info, exists
}

// stripPlayerMovingFlags is RemoveUnitMovementFlag(MOVEMENTFLAG_MASK_MOVING)
// (Unit.cpp:11595, :11659) for players: the banked last client movement
// info loses the moving bits so create/update blocks built from it
// (movementInfoForCreate) stop advertising a rooted/stunned player as
// moving. No banked info, no write — the create leg strips too.
func (s *session) stripPlayerMovingFlags() {
	if s == nil {
		return
	}
	if info, ok := s.lastMovementInfoSnapshot(); ok && info.Flags&maskMoving != 0 {
		info.Flags &^= maskMoving
		s.setLastMovementInfo(info)
	}
}

func (s *session) movementInfoForCreate(state playerState) movementInfo {
	// Unit::BuildMovementPacket (Unit.cpp:13278) always writes
	// GameTime::GetGameTimeMS() — milliseconds since server start
	// (GameTime.cpp:41-44, getMSTime() in Timer.h:33-38) — never the
	// stored m_movementInfo time, which holds the last client-acked
	// value. The snapshot below is the frozen-flags twin only; the
	// wire time is forced to server uptime after it, so a banked
	// client time never leaks onto the create block or any packet
	// built from it.
	info := movementInfo{GUID: state.GUID, Time: gameTimeMS(), X: state.X, Y: state.Y, Z: state.Z, Orientation: state.Orientation}
	if last, exists := s.lastMovementInfoSnapshot(); exists {
		info = last
	}
	info.Time = gameTimeMS()
	info.GUID = state.GUID
	info.X, info.Y, info.Z, info.Orientation = state.X, state.Y, state.Z, state.Orientation
	if state.TransportGUID != 0 {
		info.Flags |= movementOnTransport
		if info.Transport == nil {
			info.Transport = &transportMovement{Seat: -1}
		}
		info.Transport.GUID = state.TransportGUID
		info.Transport.X, info.Transport.Y, info.Transport.Z, info.Transport.Orientation = state.TransportX, state.TransportY, state.TransportZ, state.TransportO
		info.Transport.Seat = state.TransportSeat
	} else {
		info.Flags &^= movementOnTransport
		info.Transport = nil
	}
	if s != nil && s.rooted && !s.rootedBitCleared {
		info.Flags |= movementRoot
		// RemoveUnitMovementFlag(MASK_MOVING) twin on the create leg:
		// a banked pre-root movement packet must not resurrect the
		// moving bits next to ROOT (ROOT+MOVING freezes receivers).
		info.Flags &^= maskMoving
	} else {
		info.Flags &^= movementRoot
	}
	// Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631): a player
	// vehicle base carries the DBC-mapped flags2 in m_movementInfo from
	// kit creation, so the create block — and the teleport packets built
	// from it — carries them until the next client ack overwrites the
	// store with the client's own DBC-derived flags2. The kit holds the
	// mapped bits (BaseMovementFlags2, set in createVehicleKit); the
	// lookup is by the player's own GUID, so a driving passenger never
	// inherits the ridden base's bits.
	if s != nil && s.server != nil {
		if kit := s.server.getVehicleKit(state.Map, state.InstanceID, state.GUID); kit != nil {
			info.Flags2 |= kit.BaseMovementFlags2
		}
	}
	return info
}

func (s *session) sanitizeMovementFlags(flags uint32) uint32 {
	// WorldSession.cpp:957-965: MOVEMENTFLAG_ROOT is stripped unless the
	// mover rides a fixed-position vehicle (Vehicle.dbc 0x200000, cannons
	// etc.); a rooted mover that also carries moving flags has the moving
	// flags stripped instead — ROOT+MOVING from a client freezes receiving
	// clients, so the combination is treated as spoofed.
	if flags&movementRoot != 0 {
		fixedPosition := false
		if s != nil && s.player != nil && s.player.VehicleGUID != 0 && s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil && kit.VehicleInfo != nil {
				fixedPosition = kit.VehicleInfo.Flags&wotlk.VehicleFlagFixedPosition != 0
			}
		}
		if !fixedPosition {
			flags &^= movementRoot
		} else if flags&maskMoving != 0 {
			flags &^= maskMoving
		}
	}
	if flags&movementForward != 0 && flags&movementBackward != 0 {
		flags &^= movementForward | movementBackward
	}
	if flags&movementStrafeLeft != 0 && flags&movementStrafeRight != 0 {
		flags &^= movementStrafeLeft | movementStrafeRight
	}
	if flags&movementTurnLeft != 0 && flags&movementTurnRight != 0 {
		flags &^= movementTurnLeft | movementTurnRight
	}
	if flags&movementAscending != 0 && flags&movementDescending != 0 {
		flags &^= movementAscending | movementDescending
	}
	// Cannot pitch up and down at the same time (WorldSession.cpp:981-983).
	if flags&movementPitchUp != 0 && flags&movementPitchDown != 0 {
		flags &^= movementPitchUp | movementPitchDown
	}
	// Cannot hover without SPELL_AURA_HOVER (WorldSession.cpp:973-975),
	// or a script-set hover flag (playerState.Hovering, Unit::SetHover
	// twin — the same script-flag exception as the water-walk gate
	// below; C++ strips script-set hover too, see the DELTA in
	// lua_player.go SetHover).
	if flags&movementHover != 0 && !s.hasAuraType(spellAuraHover) && !(s.player != nil && s.player.Hovering) {
		flags &^= movementHover
	}
	// Cannot walk on water without SPELL_AURA_WATER_WALK except for ghosts
	// (WorldSession.cpp:989-993), or a script-set water-walk flag
	// (playerState.WaterWalking, Unit::SetWaterWalking twin).
	if flags&movementWaterWalking != 0 && !s.hasAuraType(spellAuraWaterWalk) && !s.hasAuraType(spellAuraGhost) && !(s.player != nil && s.player.WaterWalking) {
		flags &^= movementWaterWalking
	}
	// Cannot feather fall without SPELL_AURA_FEATHER_FALL (WorldSession.cpp:996-998),
	// or a script-set feather-fall flag (playerState.FeatherFalling,
	// Unit::SetFeatherFall twin — the same script-flag exception as the
	// water-walk/hover gates above).
	if flags&movementFallingSlow != 0 && !s.hasAuraType(spellAuraFeatherFall) && !(s.player != nil && s.player.FeatherFalling) {
		flags &^= movementFallingSlow
	}
	// SPLINE_ENABLED is stripped unless the mover's spline is initialized and
	// not finalized (WorldSession.cpp:1014-1016). Go has no player movespline
	// model — taxi flights are server-simulated — so the condition can never
	// hold and the flag is always stripped.
	flags &^= movementSplineEnabled
	// Cannot fly if no fly auras present. Exception is being a GM — account
	// security governs, not an active .gm flag (WorldSession.cpp:1006-1009;
	// s.security is the account level, 0 = SEC_PLAYER). s is the only mover
	// in Go, so HasAuraType on the player mirrors the UnitBeingMoved leg.
	if s.security == 0 && flags&(movementFlying|movementCanFly) != 0 &&
		!s.hasAuraType(spellAuraFly) && !s.hasAuraType(spellAuraMountedFlightSpeed) {
		flags &^= movementFlying | movementCanFly
	}
	// Cannot fly and fall at the same time (WorldSession.cpp:1011-1012).
	if flags&(movementCanFly|movementDisableGravity) != 0 && flags&movementFalling != 0 {
		flags &^= movementFalling
	}
	return flags
}

func validMovementPosition(x, y, z, orientation float32) bool {
	for _, value := range []float32{x, y, z, orientation} {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return false
		}
	}
	return math.Abs(float64(x)) <= maxPositionCoordinate && math.Abs(float64(y)) <= maxPositionCoordinate && math.Abs(float64(z)) <= maxPositionCoordinate
}

func validMapCellCoordinates(x, y float32) bool {
	const centerCells = 256
	const totalCells = 512
	gridSize := float32(533.3333)
	cellSize := gridSize / 8
	cellOffset := cellSize / 2
	cell := func(value float32) int {
		return int((float64(value)-float64(cellOffset))/float64(cellSize) + centerCells + 0.5)
	}
	cellX, cellY := cell(x), cell(y)
	return cellX >= 0 && cellX < totalCells && cellY >= 0 && cellY < totalCells
}

func (s *Server) addSession(value *session) {
	s.sessionsMu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[*session]struct{})
	}
	s.sessions[value] = struct{}{}
	s.sessionsMu.Unlock()
}

func (s *Server) removeSession(session *session) {
	wasQueued := session.inQueue
	s.sessionsMu.Lock()
	delete(s.sessions, session)
	if wasQueued {
		s.removeQueuedSessionLocked(session)
	} else if s.Config.DisconnectToleranceInterval > 0 && session.accountID != 0 {
		// World::UpdateSessions sweep (World.cpp:3114): a dead non-queued
		// session is recorded so HasRecentlyDisconnected can skip the queue
		// on a fast re-login.
		if s.disconnectTimes == nil {
			s.disconnectTimes = make(map[uint32]int64)
		}
		s.disconnectTimes[session.accountID] = time.Now().Unix()
	}
	s.sessionsMu.Unlock()
	// AutoBalance_AllMapScript::OnPlayerLeaveAll (AutoBalance.cpp): the
	// disconnecting player leaves the map it is currently on.
	if session != nil && session.player != nil {
		s.autoBalancePlayerLeave(session, session.player.Map, session.player.InstanceID)
	}
	if wasQueued {
		s.updateQueuePositions()
	} else {
		s.promoteQueuedPlayers()
	}
}

// seerDeliveryPosition resolves the MessageDistDeliverer shared-vision leg
// (GridNotifiers.cpp:253-274) for a SendMessageToSet recipient: a player
// whose seer is not itself receives the packet through the viewpoint, not
// through its own position - the deliverer sends to players in a unit's
// shared-vision list when their m_seer is that unit (Visit CreatureMapType),
// and to a dynamic object's caster when the caster's m_seer is the object
// (Visit DynamicObjectMapType), while the direct leg fires only when
// m_seer == target or the target is in a vehicle (Visit PlayerMapType).
// The camera is the single m_seer (playerState.SeerGUID, 0 = self):
// bind sight / far-sight focus / possess all move it through
// applyViewpoint/setPossessViewpoint, and CMSG_FAR_SIGHT toggles it
// without touching PLAYER_FARSIGHT. The recipient session's SeerGUID is
// authoritative; the farsightGUID argument is only a fallback for a
// recipient whose session no longer resolves. SeerGUID 0 with a held
// PLAYER_FARSIGHT is the explicit self-seer (far-sight toggled off) and
// never falls through to the possessed scan; the scan remains only for
// possess paths that never stamped SeerGUID. A viewpoint on another
// map/instance, an ambiguous possess scan, or an unresolvable GUID
// falls back to the own position (fail-open, as the other nil-source
// fallbacks); the recipient's own phase gate is unchanged - C++ checks
// the viewpoint's phase on the creature-visit path and the recipient's
// on the player-visit path, and Go keeps the recipient leg, so a
// phase-shifted viewpoint owner still gates on its own mask. Vehicle
// passengers need no leg: C++ keeps m_seer == self for them (the
// GetVehicle() branch is belt-and-braces) and Go relocates passenger
// coords onto the vehicle, so own position already is the vehicle
// position. Call only after sessionsMu drops: the lookups take
// motionMu, objectsMu, and sessionsMu themselves.
func (s *Server) seerDeliveryPosition(mapID, instanceID uint32, playerGUID, farsightGUID uint64) (x, y, z float32, ok bool) {
	if s == nil {
		return 0, 0, 0, false
	}
	seerGUID := farsightGUID
	if sess := s.findSessionByGUID(playerGUID); sess != nil && sess.player != nil {
		seerGUID = sess.player.SeerGUID
		if seerGUID == 0 && sess.player.FarsightGUID != 0 {
			return 0, 0, 0, false
		}
	}
	if seerGUID != 0 {
		if m := s.findCreatureMotion(mapID, instanceID, seerGUID); m != nil {
			return m.X, m.Y, m.Z, true
		}
		if obj := s.findDynamicSpellObject(seerGUID); obj != nil && obj.Map == mapID && obj.InstanceID == instanceID {
			return obj.X, obj.Y, obj.Z, true
		}
		if sess := s.findSessionByGUID(seerGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			return sess.player.X, sess.player.Y, sess.player.Z, true
		}
		return 0, 0, 0, false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	var found *creatureMotion
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion != nil && motion.Charmed && motion.Possessed && motion.CharmerGUID == playerGUID {
			if found != nil {
				return 0, 0, 0, false
			}
			found = motion
		}
	}
	if found == nil {
		return 0, 0, 0, false
	}
	return found.X, found.Y, found.Z, true
}

// seerDeliveryPositionLocked is the motionMu-held twin of
// seerDeliveryPosition: the caller already holds motionMu, so every
// creature-motion lookup goes through the locked forms.
func (s *Server) seerDeliveryPositionLocked(mapID, instanceID uint32, playerGUID, farsightGUID uint64) (x, y, z float32, ok bool) {
	if s == nil {
		return 0, 0, 0, false
	}
	seerGUID := farsightGUID
	if sess := s.findSessionByGUID(playerGUID); sess != nil && sess.player != nil {
		seerGUID = sess.player.SeerGUID
		if seerGUID == 0 && sess.player.FarsightGUID != 0 {
			return 0, 0, 0, false
		}
	}
	if seerGUID != 0 {
		if m := s.findCreatureMotionLocked(mapID, instanceID, seerGUID); m != nil {
			return m.X, m.Y, m.Z, true
		}
		if obj := s.findDynamicSpellObject(seerGUID); obj != nil && obj.Map == mapID && obj.InstanceID == instanceID {
			return obj.X, obj.Y, obj.Z, true
		}
		if sess := s.findSessionByGUID(seerGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			return sess.player.X, sess.player.Y, sess.player.Z, true
		}
		return 0, 0, 0, false
	}
	var found *creatureMotion
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion != nil && motion.Charmed && motion.Possessed && motion.CharmerGUID == playerGUID {
			if found != nil {
				return 0, 0, 0, false
			}
			found = motion
		}
	}
	if found == nil {
		return 0, 0, 0, false
	}
	return found.X, found.Y, found.Z, true
}

// seerRecipient snapshots a fan-out recipient's own position plus the
// seer key (SeerGUID, the m_seer camera; field name kept from the
// PLAYER_FARSIGHT era), so the seer leg resolves after sessionsMu drops.
type seerRecipient struct {
	sess     *session
	guid     uint64
	farsight uint64
	x, y, z  float32
}

// reStreamFarsightObservers re-streams the neighbourhood around a viewpoint
// target that moved, for every observer whose camera sits on it
// (SeerGUID == targetGUID on the same map, and the same instance when
// checkInstance; a far-sight viewpoint toggled off via CMSG_FAR_SIGHT
// holds PLAYER_FARSIGHT but no camera and does not re-stream).
// C++ ground: the visibility tick re-centers on m_seer every tick
// (Player.cpp:22794-22799, Cell::VisitAllObjects(m_seer, ...)), so a
// walking viewpoint pulls newly-near pre-existing objects into the
// observer's client set. Go has no visibility tick — streams fire only on
// movement/teleport/zone events — so the set site streams once, and
// nothing re-fired while the target walked: stationary objects the target
// approached never arrived (spawns and updates are seer-gated fan-outs,
// but a pre-existing stationary object sends nothing). The 30yd 2D arm
// mirrors the player and possessed-mover stream arms in handleMovement;
// the shared lastStream anchor already sits at the last viewpoint-stream
// coords for a bound observer (body movement never moves it), so the
// anchor check needs no new per-observer state. force skips that check:
// teleports are discontinuities, not walk steps (see the teleport
// helpers). Call only after sessionsMu drops: streamNearbyObjectsAt
// takes session and motion locks itself.
func (s *Server) reStreamFarsightObservers(mapID, instanceID uint32, checkInstance bool, targetGUID uint64, x, y, z float32, force bool) {
	if s == nil || targetGUID == 0 {
		return
	}
	s.sessionsMu.RLock()
	var observers []*session
	for sess := range s.sessions {
		if sess == nil || !sess.worldReady.Load() || sess.player == nil {
			continue
		}
		if sess.player.Map != mapID {
			continue
		}
		if checkInstance && sess.player.InstanceID != instanceID {
			continue
		}
		if sess.player.SeerGUID != targetGUID {
			continue
		}
		observers = append(observers, sess)
	}
	s.sessionsMu.RUnlock()
	for _, obs := range observers {
		if obs.player == nil {
			continue
		}
		// force skips the 30yd anchor gate: teleports are discontinuities,
		// not walk steps, so even a short hop must re-stream — the stream
		// itself is additive, so the call cannot duplicate creates.
		dx := float64(x - obs.lastStreamX)
		dy := float64(y - obs.lastStreamY)
		if force || dx*dx+dy*dy > 30.0*30.0 {
			obs.streamNearbyObjectsAt(context.Background(), x, y, z)
		}
	}
}

// broadcastMovement mirrors mover->SendMessageToSet (MovementHandler.cpp:387):
// MessageDistDeliverer (GridNotifiers.cpp:253-274) visits same-map players
// in the mover's phase (InSamePhase) within GetVisibilityRange 2D distance —
// it runs no CanSeeOrDetect (ghost/corpse/GM/detect legs); the deliverer's
// HaveAtClient gate (GridNotifiers.h:146-147) has no Go created-set to read
// and stays out. The pre-existing stealth arm stays, since a
// stealthed mover is absent from non-detector client sets and the packet is a
// client no-op there. The distance gate centers on the packet coords (the
// mover's new position); a non-positive range fails open to the old fan-out.
func (s *Server) broadcastMovement(opcode uint16, payload []byte, info movementInfo, source *session) {
	var mapID, instanceID uint32
	if source != nil && source.player != nil {
		mapID, instanceID = source.player.Map, source.player.InstanceID
	}
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	distance := float64(0)
	if source != nil && source.player != nil {
		distance = s.visibilityRangeForMap(source.player.Map)
	}
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != source.player.Map || target.player.InstanceID != source.player.InstanceID {
			continue
		}
		if source != nil && source.isStealthed() && !target.canDetectStealthOf(source) {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y})
	}
	s.sessionsMu.RUnlock()
	var sourcePhase uint32 = 1
	if source != nil {
		sourcePhase = source.currentPlayerPhaseMask()
	}
	for _, target := range targets {
		if sourcePhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		rx, ry := target.x, target.y
		if sx, sy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight); ok {
			rx, ry = sx, sy
		}
		if distance > 0 && math.Hypot(float64(rx-info.X), float64(ry-info.Y)) > distance {
			continue
		}
		if err := target.sess.write(opcode, payload, true); err != nil {
			target.sess.debug("movement broadcast failed", "account", target.sess.accountName, "guid", info.GUID, "error", err)
		}
	}
}

// handleForceMoveRootAck processes CMSG_FORCE_MOVE_ROOT_ACK (0x0E9).
// Reference: WorldSession::HandleMoveRootAck (MiscHandler.cpp:941-959):
// the C++ body is commented out and the handler just finishes the packet
// ("no used"), so the ack changes nothing — no position apply, no rooted
// flip, no broadcast. The server's own root application rides on
// SMSG_FORCE_MOVE_ROOT via setRooted, never on this ack.
func (s *session) handleForceMoveRootAck(ctx context.Context, payload []byte) bool {
	return s.discardMovementAck(payload)
}

// handleForceMoveUnrootAck processes CMSG_FORCE_MOVE_UNROOT_ACK (0x0EB).
// Reference: WorldSession::HandleMoveUnRootAck (MiscHandler.cpp:919-939):
// same "no used" discard as the root ack above.
func (s *session) handleForceMoveUnrootAck(ctx context.Context, payload []byte) bool {
	return s.discardMovementAck(payload)
}

// discardMovementAck parses a movement ack the server intentionally ignores
// and applies nothing, mirroring the C++ "no used" handlers that just
// rfinish the packet (HandleFeatherFallAck, HandleMoveRootAck,
// HandleMoveUnRootAck, HandleMoveHoverAck, HandleMoveWaterWalkAck).
func (s *session) discardMovementAck(payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	b := protocol.NewReader(payload)
	_, _ = b.ReadPackedGUID()
	_, _ = b.ReadU32() // ack index
	_, _ = readMovementInfo(b)
	return true
}

// CMSG_FORCE_TURN_RATE_CHANGE_ACK (0x2DF) has no dedicated handler in Go:
// Opcodes.cpp:866 routes it to WorldSession::HandleForceSpeedChangeAck
// (MOVE_TURN_RATE), so the server.go dispatch feeds it to
// handleForceSpeedChangeAck directly. It must never take the
// a position-applying path — C++ never applies the acked
// position on this opcode.

// broadcastToNearby is the SendMessageToSet fan-out for positioned sources
// (attack start/stop, Unit.cpp:2399/2404): same map/instance, mover phase
// (InSamePhase, GridNotifiers.cpp:253) and GetVisibilityRange 2D distance.
// A positionless source keeps the old map-wide fan-out, as the other
// positionless fallbacks do.
func (s *Server) broadcastToNearby(opcode uint16, payload []byte, source *session) {
	if source != nil && source.player == nil {
		return
	}
	var mapID, instanceID uint32
	var sx0, sy0 float32
	if source != nil && source.player != nil {
		mapID, instanceID = source.player.Map, source.player.InstanceID
		sx0, sy0 = source.player.X, source.player.Y
	}
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	distance := float64(0)
	if source != nil && source.player != nil {
		distance = s.visibilityRangeForMap(source.player.Map)
	}
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if source != nil && (target == source || target.player.Map != source.player.Map || target.player.InstanceID != source.player.InstanceID) {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y})
	}
	s.sessionsMu.RUnlock()
	var sourcePhase uint32 = 1
	if source != nil {
		sourcePhase = source.currentPlayerPhaseMask()
	}
	for _, target := range targets {
		if source != nil && sourcePhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		rx, ry := target.x, target.y
		if source != nil {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight); ok {
				rx, ry = vx, vy
			}
		}
		if source != nil && distance > 0 && math.Hypot(float64(rx-sx0), float64(ry-sy0)) > distance {
			continue
		}
		_ = target.sess.write(opcode, payload, true)
	}
}

// broadcastToVisibleSet mirrors WorldObject::SendMessageToSet (the
// visibility-range fan-out of spell combat-log packets): the payload goes to
// every authed, world-ready session on the same map/instance within the
// map's visibility range (GetVisibilityRange, Object.cpp:1534-1542 —
// continents 100, instances 170, BG/arenas 533 by config) of the given
// center, excluding the source session — the caller's own write is the
// SendMessageToSet "self" leg. The center form (not source-player position)
// lets server-side casters (creatures) fan out too.
func (s *Server) broadcastToVisibleSet(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, source *session) {
	s.broadcastToSetWithin(opcode, payload, mapID, instanceID, cx, cy, cz, s.visibilityRangeForMap(mapID), source)
}

// broadcastToVisibleSetFromPhase is the creature-sourced twin of
// broadcastToVisibleSet: the same 100yd visibility-set fan-out, with the
// MessageDistDeliverer phase leg (GridNotifiers.cpp:253-274) keyed on the
// source creature's motion phase instead of a session, as spell casts and
// logs fan out in C++ through m_caster->SendMessageToSet (Spell.cpp:4280,
// SendSpellGo, SendLogExecute). A 0 phase reads as PHASEMASK_NORMAL.
func (s *Server) broadcastToVisibleSetFromPhase(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, sourcePhase uint32) {
	s.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, cx, cy, cz, s.visibilityRangeForMap(mapID), sourcePhase)
}

// broadcastToVisibleSetLocked is the motionMu-held twin of
// broadcastToVisibleSet: callers that already hold motionMu use it so the
// seer leg never re-locks the same mutex.
func (s *Server) broadcastToVisibleSetLocked(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, source *session) {
	s.broadcastToSetWithinLocked(opcode, payload, mapID, instanceID, cx, cy, cz, s.visibilityRangeForMap(mapID), source)
}

// broadcastToVisibleSetFromPhaseLocked is the motionMu-held twin of
// broadcastToVisibleSetFromPhase.
func (s *Server) broadcastToVisibleSetFromPhaseLocked(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, sourcePhase uint32) {
	s.broadcastToSetWithinFromPhaseLocked(opcode, payload, mapID, instanceID, cx, cy, cz, s.visibilityRangeForMap(mapID), sourcePhase)
}

// broadcastCreatureCreateToVisibleSet is the creature-create twin of
// broadcastToVisibleSet: a summon/respawn create block fans out through
// WorldObject::UpdateObjectVisibilityOnCreate (Map.cpp:667-680) and
// Creature::Respawn's UpdateObjectVisibility (Creature.cpp:2213), both of
// which run VisibleChangesNotifier -> Player::UpdateVisibilityOf ->
// CanSeeOrDetect(target, false, true) (Player.cpp:22658-22677), so a ghost
// observer receives the create only when the grid-path ghost filter passes
// it (creatureVisibleToGhostSeer: ghost-visible classes outright, ALIVE-only
// rows via the corpse leg). The CanNeverSee phase leg (Object.cpp:1659-1662,
// InSamePhase mask intersection Object.h:324-325) gates every recipient too:
// the spawn's stamped phase must intersect the recipient's
// currentPlayerPhaseMask (GM players carry PHASEMASK_ANYWHERE, Player.cpp:2456,
// so the intersection never fails for them); map/instance already gate above,
// as GetMap mismatch does in C++. The recipient snapshot is taken under
// sessionsMu and the ghost/phase predicates run after the lock drops, so the
// motionMu read inside creatureScriptFarVisible never nests under
// sessionsMu. GM seers (gmVisibilityDetect) skip the ghost filter, as on the grid
// path; a nil spawn fails open, matching the nil-observer convention. The
// distance gate reads the recipient's viewpoint position (CanSeeOrDetect's
// GetViewpoint leg, Object.cpp:1618), not its body: a farsight/possessing
// observer is gated on its seer, so a body-near/viewpoint-far spawn is not
// created and a viewpoint-near one is, matching the deliverer legs; an
// unresolvable viewpoint fails open to the body position.
// creatureIsSeerAlwaysVisibleTarget is the CanAlwaysSee leg
// (Player.cpp:22571-22580) for a creature target: the seer's farsight
// viewpoint GUID, or the unit the seer is moving (possessed creature
// / driven vehicle via playerSeerMovedUnitGUID). CanSeeOrDetect
// (Object.cpp:1581) applies it before the ghost leg.
func (s *Server) creatureIsSeerAlwaysVisibleTarget(seer *session, farsightGUID, creatureGUID uint64) bool {
	if creatureGUID == 0 {
		return false
	}
	if farsightGUID == creatureGUID {
		return true
	}
	if seer == nil {
		return false
	}
	return seer.playerSeerMovedUnitGUID() == creatureGUID
}

func (s *Server) broadcastCreatureCreateToVisibleSet(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, spawn *creatureSpawn, source *session) {
	s.broadcastCreatureCreateToVisibleSetBuilt(mapID, instanceID, cx, cy, cz, spawn, source,
		func(*session) (uint16, []byte) { return opcode, payload })
}

// broadcastCreatureCreateToVisibleSetBuilt rebuilds the create block
// per recipient: Unit::BuildValuesUpdate (Unit.cpp:13807) is
// target-relative (OWNER fields, GM NOT_SELECTABLE strip, spellclick
// mask, tapped/lootable/track rebuild, trigger display), so a shared
// owner-built or observer-less payload leaks/drops those legs.
func (s *Server) broadcastCreatureCreateToVisibleSetBuilt(mapID, instanceID uint32, cx, cy, cz float32, spawn *creatureSpawn, source *session, build func(*session) (uint16, []byte)) {
	if s == nil {
		return
	}
	type recipient struct {
		sess     *session
		state    playerState
		gmSee    bool
		guid     uint64
		farsight uint64
		x, y, z  float32
	}
	s.sessionsMu.RLock()
	var targets []recipient
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, recipient{sess: target, state: *target.player, gmSee: target.gmVisibilityDetect >= secGameMaster, guid: target.player.GUID, farsight: target.player.FarsightGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	targetPhase := uint32(1)
	if spawn != nil && spawn.PhaseMask != 0 {
		targetPhase = spawn.PhaseMask
	}
	// The create block's own GUID (RawGUID, else the DB-guid/entry
	// world GUID buildCreatureUpdate carries): a filter spawn with
	// neither (pet creates) has no creature identity, so pairing is
	// skipped rather than sent against a computed bogus GUID.
	creatureGUID := uint64(0)
	if spawn != nil {
		creatureGUID = spawn.RawGUID
		if creatureGUID == 0 && spawn.GUID != 0 {
			creatureGUID = creatureWorldGUID(spawn.GUID, spawn.Entry)
		}
	}
	// Create range is the object's GetVisibilityRange (Object.cpp:
	// 1534-1542: DB override, far-visible, else map range), 2D
	// (CanSeeOrDetect sight leg, Object.cpp:1618) — not flat 100yd 3D.
	visRange := s.visibilityRangeForMap(mapID)
	if spawn != nil {
		visRange = s.creatureVisibilityRange(mapID, s.creatureScriptFarVisible(mapID, instanceID, spawn.GUID, spawn.Entry), spawn.VisibilityDistanceType)
	}
	for _, r := range targets {
		// CanNeverSee phase leg first (Object.cpp:1578), then
		// IsAlwaysVisibleFor/CanAlwaysSee (Object.cpp:1581) ahead of
		// the sight-distance check (Object.cpp:1618): an
		// always-visible target (charmer/owner, owner group, or the
		// seer's farsight/moved unit) is created at any range.
		if spawn != nil && targetPhase&r.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		alwaysVisible := spawn != nil && (s.creatureSpawnAlwaysVisibleFor(r.sess, spawn) || s.creatureIsSeerAlwaysVisibleTarget(r.sess, r.farsight, creatureGUID))
		rx, ry := r.x, r.y
		if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, r.guid, r.farsight); ok {
			rx, ry = vx, vy
		}
		if !alwaysVisible && math.Hypot(float64(rx-cx), float64(ry-cy)) > visRange {
			continue
		}
		if spawn != nil && !alwaysVisible && r.state.Health > 0 && r.state.PlayerFlags&playerFlagGhost != 0 && !r.gmSee && !s.creatureVisibleToGhostSeer(r.state, spawn) {
			continue
		}
		if spawn != nil && !alwaysVisible && creatureGUID != 0 {
			if motion := s.findCreatureMotion(mapID, instanceID, creatureGUID); motion != nil &&
				!s.playerSeerCanDetectCreature(r.sess, motion) {
				continue
			}
		}
		opcode, payload := build(r.sess)
		if payload == nil {
			continue
		}
		_ = r.sess.write(opcode, payload, true)
		r.sess.sendCreatureAurasForTarget(mapID, instanceID, creatureGUID)
	}
}

// broadcastCreatureCreateToVisibleSetFromSession is the session-centered
// twin for creates whose self leg the caller already wrote (totem/pet
// creates: the owner's direct write precedes the set fan-out, as with
// broadcastToVisibleSetFromSession). The positionless fallback keeps the
// old map-wide fan-out, so no recipient is dropped for a positionless
// source.
func (s *Server) broadcastCreatureCreateToVisibleSetFromSession(sess *session, opcode uint16, payload []byte, spawn *creatureSpawn) {
	if s == nil {
		return
	}
	if sess == nil || sess.player == nil {
		s.broadcastToNearby(opcode, payload, sess)
		return
	}
	s.broadcastCreatureCreateToVisibleSet(opcode, payload, sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, spawn, sess)
}

// broadcastCreatureCreateToVisibleSetFromSessionBuilt is the
// per-recipient-rebuild twin of the FromSession fan-out (pet/totem
// creates, whose owner-built block must not leak OWNER fields).
func (s *Server) broadcastCreatureCreateToVisibleSetFromSessionBuilt(sess *session, spawn *creatureSpawn, build func(*session) (uint16, []byte)) {
	if s == nil || sess == nil || sess.player == nil {
		return
	}
	s.broadcastCreatureCreateToVisibleSetBuilt(sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, spawn, sess, build)
}

// creatureCreatePacketForObserver builds one observer's create packet.
func creatureCreatePacketForObserver(ctx context.Context, spawn creatureSpawn, observer *session, isNew bool) (uint16, []byte) {
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(buildCreatureUpdate(ctx, spawn, observer, isNew))
	packet, err := updates.BuildPacket(observer.compressionLevel())
	if err != nil || packet == nil {
		return 0, nil
	}
	return packet.Opcode, packet.Payload.Bytes()
}

// broadcastGameObjectCreateToVisibleSet is the dynamic-GO-create twin of
// broadcastCreatureCreateToVisibleSet: a runtime GO fans out through
// GameObject::AddToWorld -> UpdateObjectVisibilityOnCreate, so the
// CanNeverSee phase leg (Object.cpp:1659-1662) applies — dyn.PhaseMask is
// the caster phase at both spell sites, and a recipient in a disjoint
// phase never receives the create. GOs carry no ghost predicate here:
// the WorldObject base visibility is ALIVE|GHOST (Object.cpp:988), so GOs
// pass the ghost leg for alive and ghost seers alike.
func (s *Server) broadcastGameObjectCreateToVisibleSet(opcode uint16, payload []byte, dyn *dynamicGameObjectState) {
	if s == nil || dyn == nil {
		return
	}
	s.broadcastGameObjectCreateToVisibleSetAt(opcode, payload, dyn.Map, dyn.InstanceID, dyn.X, dyn.Y, dyn.Z, dyn.PhaseMask)
}

// broadcastGameObjectCreateToVisibleSetAt is the position+phase form of
// broadcastGameObjectCreateToVisibleSet for creates with no dynamic state,
// such as the .gobject refresh path's DB-row re-broadcast (GameObject::
// LoadFromDB with addToWorld runs the same UpdateObjectVisibilityOnCreate
// phase leg, cs_gobject.cpp:351-361). A zero phase reads as
// PHASEMASK_NORMAL, as on the dynamic form. The distance gate reads the
// recipient's viewpoint position (CanSeeOrDetect's GetViewpoint leg,
// Object.cpp:1618), as on the creature-create twin; an unresolvable
// viewpoint fails open to the body position.
func (s *Server) broadcastGameObjectCreateToVisibleSetAt(opcode uint16, payload []byte, mapID, instanceID uint32, x, y, z float32, phaseMask uint32) {
	if s == nil {
		return
	}
	targetPhase := phaseMask
	if targetPhase == 0 {
		targetPhase = 1
	}
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	visRange := s.visibilityRangeForMap(mapID)
	for _, target := range targets {
		rx, ry := target.x, target.y
		if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight); ok {
			rx, ry = vx, vy
		}
		if math.Hypot(float64(rx-x), float64(ry-y)) > visRange {
			continue
		}
		if targetPhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = target.sess.write(opcode, payload, true)
	}
}

// broadcastToVisibleSetForCreature centers a visibility-set fan-out on a
// creature motion's position (AuraApplication::ClientUpdate and
// Object::DestroyForPlayer both fan out to the target's visibility set, not
// the whole instance). When no motion is registered for the GUID the
// instance-wide fan-out is kept, so no recipient is dropped for an
// unlocated target.
func (s *Server) broadcastToVisibleSetForCreature(opcode uint16, payload []byte, mapID, instanceID uint32, guid uint64) {
	if s == nil {
		return
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		// SendMessageToSet radius is the sender's GetVisibilityRange
		// (Object.cpp:1808-1812, 1534-1542): DB override, then
		// far-visible, else map range — not the flat map range.
		s.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, m.X, m.Y, m.Z, s.creatureVisibilityRange(mapID, m.FarVisible, m.VisibilityDistType), m.PhaseMask)
		return
	}
	s.broadcastToInstance(mapID, instanceID, opcode, payload, nil)
}

// broadcastToVisibleSetForCreatureSession centers a visibility-set fan-out
// on a creature motion's position while excluding the source session, whose
// own write is the self leg (trainer visual/impact: the NPC sender's set,
// with the learning player covered by its direct write). When no motion is
// registered the session-centered set is kept, so no recipient is dropped.
func (s *Server) broadcastToVisibleSetForCreatureSession(sess *session, opcode uint16, payload []byte, guid uint64) {
	if s == nil {
		return
	}
	if sess == nil || sess.player == nil {
		s.broadcastToNearby(opcode, payload, sess)
		return
	}
	if m := s.findCreatureMotion(sess.player.Map, sess.player.InstanceID, guid); m != nil {
		s.broadcastToSetWithinFromPhaseExcluding(opcode, payload, sess.player.Map, sess.player.InstanceID, m.X, m.Y, m.Z, s.creatureVisibilityRange(sess.player.Map, m.FarVisible, m.VisibilityDistType), m.PhaseMask, sess)
		return
	}
	s.broadcastToVisibleSetFromSession(sess, opcode, payload)
}

// broadcastToSetWithin is the radius-parameterized form of
// broadcastToVisibleSet: the same map/instance + distance gate, with the
// caller's radius instead of the 100yd visibility range, plus the
// MessageDistDeliverer phase leg when the caller passes a positioned source.
// Creature-sourced legs with no session use broadcastToSetWithinFromPhase.
// CreatureTextMgr listen ranges (CreatureTextMgr.cpp GetRangeForChatType:
// SAY/TEXTEMOTE 25yd, YELL 300yd) fan out through SendMessageToSetInRange,
// not the visibility range, so creature-talk legs use this form.
func (s *Server) broadcastToSetWithin(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, source *session) {
	s.broadcastToSetWithinSeer(opcode, payload, mapID, instanceID, cx, cy, cz, radius, source, s.seerDeliveryPosition)
}

// broadcastToSetWithinLocked is the motionMu-held twin of
// broadcastToSetWithin: the caller already holds motionMu, so the seer leg
// runs through the locked resolver instead of re-locking the same mutex.
func (s *Server) broadcastToSetWithinLocked(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, source *session) {
	s.broadcastToSetWithinSeer(opcode, payload, mapID, instanceID, cx, cy, cz, radius, source, s.seerDeliveryPositionLocked)
}

func (s *Server) broadcastToSetWithinSeer(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, source *session, seer func(mapID, instanceID uint32, playerGUID, farsightGUID uint64) (float32, float32, float32, bool)) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	var sourcePhase uint32 = 1
	if source != nil {
		sourcePhase = source.currentPlayerPhaseMask()
	}
	for _, target := range targets {
		if source != nil && sourcePhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		rx, ry := target.x, target.y
		if vx, vy, _, ok := seer(mapID, instanceID, target.guid, target.farsight); ok {
			rx, ry = vx, vy
		}
		// MessageDistDeliverer distance is 2D (GetExactDist2dSq,
		// GridNotifiers.cpp:261), not 3D: a recipient far above or
		// below the source still receives the packet.
		if math.Hypot(float64(rx-cx), float64(ry-cy)) > radius {
			continue
		}
		_ = target.sess.write(opcode, payload, true)
	}
}

// broadcastToSetWithinFromPhase is the creature-sourced twin of
// broadcastToSetWithin: the same map/instance + distance gate, with the
// MessageDistDeliverer phase leg (GridNotifiers.cpp:253-274, InSamePhase
// against the source creature's phase) keyed on the caller's motion phase
// instead of a session. CreatureTextMgr::SendChat/SendEmote fan out through
// SendMessageToSetInRange/SendMessageToSet, so a creature talking in a
// phased-out mask never reaches a disjoint-phase listener; a 0 phase reads
// as PHASEMASK_NORMAL (1), the motion convention for unstamped records.
func (s *Server) broadcastToSetWithinFromPhase(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, sourcePhase uint32) {
	s.broadcastToSetWithinFromPhaseSeer(opcode, payload, mapID, instanceID, cx, cy, cz, radius, sourcePhase, nil, s.seerDeliveryPosition)
}

// broadcastToSetWithinFromPhaseExcluding is broadcastToSetWithinFromPhase
// with one session excluded: the SendMessageToSet self leg the caller
// already wrote (MessageDistDeliverer never sends to the source,
// GridNotifiers.h:141-143).
func (s *Server) broadcastToSetWithinFromPhaseExcluding(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, sourcePhase uint32, exclude *session) {
	s.broadcastToSetWithinFromPhaseSeer(opcode, payload, mapID, instanceID, cx, cy, cz, radius, sourcePhase, exclude, s.seerDeliveryPosition)
}

// broadcastToSetWithinFromPhaseLocked is the motionMu-held twin of
// broadcastToSetWithinFromPhase, using the locked seer resolver.
func (s *Server) broadcastToSetWithinFromPhaseLocked(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, sourcePhase uint32) {
	s.broadcastToSetWithinFromPhaseSeer(opcode, payload, mapID, instanceID, cx, cy, cz, radius, sourcePhase, nil, s.seerDeliveryPositionLocked)
}

func (s *Server) broadcastToSetWithinFromPhaseSeer(opcode uint16, payload []byte, mapID, instanceID uint32, cx, cy, cz float32, radius float64, sourcePhase uint32, exclude *session, seer func(mapID, instanceID uint32, playerGUID, farsightGUID uint64) (float32, float32, float32, bool)) {
	if s == nil {
		return
	}
	if sourcePhase == 0 {
		sourcePhase = 1
	}
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if target == exclude || !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if sourcePhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		rx, ry := target.x, target.y
		if vx, vy, _, ok := seer(mapID, instanceID, target.guid, target.farsight); ok {
			rx, ry = vx, vy
		}
		// 2D deliverer distance, as in broadcastToSetWithinSeer.
		if math.Hypot(float64(rx-cx), float64(ry-cy)) > radius {
			continue
		}
		_ = target.sess.write(opcode, payload, true)
	}
}

// broadcastToVisibleSetFromSession centers a visibility-set fan-out on a
// session's player position, for SendMessageToSet(self=true) packets whose
// self leg the caller already wrote (the aura-update / destroy-object /
// emote pattern: the source session is excluded from the set fan-out). When
// the session has no loaded player the map-wide broadcast is kept, so no
// recipient is dropped for a positionless source.
func (s *Server) broadcastToVisibleSetFromSession(sess *session, opcode uint16, payload []byte) {
	if s == nil {
		return
	}
	if sess == nil || sess.player == nil {
		s.broadcastToNearby(opcode, payload, sess)
		return
	}
	s.broadcastToVisibleSet(opcode, payload, sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, sess)
}

func (s *Server) broadcastToInstance(mapID, instanceID uint32, opcode uint16, payload []byte, source *session) {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID || target.player.InstanceID != instanceID || target == source {
			continue
		}
		_ = target.write(opcode, payload, true)
	}
}

// handleMoveFeatherFallAck processes CMSG_MOVE_FEATHER_FALL_ACK (0x2CF).
// Reference: WorldSession::HandleFeatherFallAck (MiscHandler.cpp:908-914):
// "no used" — the packet is just finished, so the ack applies nothing.
func (s *session) handleMoveFeatherFallAck(ctx context.Context, payload []byte) bool {
	return s.discardMovementAck(payload)
}

// handleMoveHoverAck processes CMSG_MOVE_HOVER_ACK (0x0F6).
// Reference: WorldSession::HandleMoveHoverAck (MovementHandler.cpp:583-596):
// the acked movement info is parsed and dropped; no state changes.
func (s *session) handleMoveHoverAck(ctx context.Context, payload []byte) bool {
	return s.discardMovementAck(payload)
}

// handleMoveWaterWalkAck processes CMSG_MOVE_WATER_WALK_ACK (0x2D0).
// Reference: WorldSession::HandleMoveWaterWalkAck (MovementHandler.cpp:598-611):
// parsed and dropped like the hover ack.
func (s *session) handleMoveWaterWalkAck(ctx context.Context, payload []byte) bool {
	return s.discardMovementAck(payload)
}

// handleMoveKnockBackAck processes CMSG_MOVE_KNOCK_BACK_ACK (0x0F0).
// Reference: WorldSession::HandleMoveKnockBackAck (MovementHandler.cpp:553).
func (s *session) handleMoveKnockBackAck(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	b := protocol.NewReader(payload)
	guid, _ := b.ReadPackedGUID()
	_, _ = b.ReadU32() // ack index
	info, err := readMovementInfo(b)
	// MovementHandler.cpp:553-560 — the check runs against the mover
	// (GetUnitBeingMoved), so a driver acks with the vehicle GUID and a
	// possessing player acks with the possessed creature GUID.
	if err != nil || (guid != s.moverGUID() && guid != s.possessedCreatureGUID()) {
		return true
	}
	// MovementHandler.cpp:553-576 — the acked info becomes m_movementInfo
	// but the server position is NOT updated (no UpdatePosition leg); the
	// MSG_MOVE_KNOCK_BACK broadcast is built from the stored movement info
	// plus the acked jump params. Applying the acked position here would
	// let a client teleport by knockback ack. The info passes through the
	// ReadMovementInfo anti-cheat sanitize like C++ before it is stored and
	// rebroadcast. C++ never sets movementInfo.guid here
	// (MovementHandler.cpp:566-568), so the stored GUID stays empty.
	info.Flags = s.sanitizeMovementFlags(info.Flags)
	s.setLastMovementInfo(info)
	// MovementHandler.cpp:553-576: the acked info becomes m_movementInfo
	// wholesale, so Unit::IsFalling reads the acked FALLING/FALLING_FAR
	// flags until the next movement packet — the old code left isFalling
	// stale across a knockback, so an LFG teleport (or logout) taken
	// mid-knockback arc was wrongly allowed.
	s.isFalling = info.Flags&movementFalling != 0
	s.isFallingFar = info.Flags&movementFallingFar != 0

	packet := protocol.NewBuffer(66)
	packet.WritePackedGUID(guid)
	// Unit::BuildMovementPacket writes the server game time into the time
	// field (Unit.cpp:13279), not the acked client time; the stored
	// movement info keeps the client time like C++'s m_movementInfo.
	broadcastInfo := info
	broadcastInfo.Time = gameTimeMS()
	// Unit::BuildMovementPacket (Unit.cpp:13269-13274) writes the Unit's own
	// server-side position into the broadcast — the acked coordinates only
	// feed m_movementInfo, never the wire position, so a client cannot move
	// its echoed position by knockback ack.
	broadcastInfo.X, broadcastInfo.Y, broadcastInfo.Z, broadcastInfo.Orientation = s.player.X, s.player.Y, s.player.Z, s.player.Orientation
	writeRawMovementInfo(packet, broadcastInfo)
	if info.HasJump {
		// MovementHandler.cpp:574-577 appends the jump params as sinAngle,
		// cosAngle, xyspeed, zspeed; the parsed Jump array holds them as
		// zspeed, sinAngle, cosAngle, xyspeed (WorldSession.cpp:928-931).
		packet.WriteF32(info.Jump[1])
		packet.WriteF32(info.Jump[2])
		packet.WriteF32(info.Jump[3])
		packet.WriteF32(info.Jump[0])
	} else {
		packet.WriteF32(0)
		packet.WriteF32(0)
		packet.WriteF32(0)
		packet.WriteF32(0)
	}
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeMSG_MOVE_KNOCK_BACK), packet.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
	// MovementHandler.cpp:578: _player->SendMessageToSet(&data, false) —
	// the Player bool overload (Player.h:1685) honors self via
	// SendMessageToSetInRange (Player.cpp:6485), so self=false sends no
	// self packet and the deliverer never sends to the source: the
	// acking player gets no echo of its own knockback.
	return true
}

// handleForceSpeedChangeAck processes the CMSG_FORCE_*_SPEED_CHANGE_ACK
// opcodes (0x0E2/0x0E3/0x0E5/0x0E7/0x0E8/0x0EA/0x0EC). 0x45D
// (CMSG_FORCE_PITCH_RATE_CHANGE_ACK) is STATUS_NEVER/Handle_NULL in C++ and
// is discarded in the dispatch table instead.
// Reference: WorldSession::HandleForceSpeedChangeAck (MovementHandler.cpp:442).
func (s *session) handleForceSpeedChangeAck(opcode uint16, ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	b := protocol.NewReader(payload)
	guid, err := b.ReadPackedGUID()
	// now can skip not our packet
	if err != nil || guid != s.playerGUID {
		return true
	}
	if _, err := b.ReadU32(); err != nil { // ack counter, unused
		return true
	}
	// The movement info is parsed but not applied, matching C++ which never
	// assigns it to m_movementInfo here.
	if _, err := readMovementInfo(b); err != nil {
		return true
	}
	newspeed, err := b.ReadF32()
	if err != nil {
		return true
	}
	moveType, ok := forcedSpeedAckMoveType(opcode)
	if !ok {
		return true
	}
	// skip all forced speed changes except last and unexpected: the client
	// sends one ACK for the mounted/run case and intermediate ACKs must not
	// trip the anti-cheat check.
	if s.forcedSpeedChanges[moveType] > 0 {
		s.forcedSpeedChanges[moveType]--
		if s.forcedSpeedChanges[moveType] > 0 {
			return true
		}
	}
	// WorldSession::HandleForceSpeedChangeAck (MovementHandler.cpp:505-517)
	// compares the ACK against the player's CURRENT speed
	// (_player->GetSpeed(move_type)), not the last sent value: an aura-driven
	// speed change between the forced send and the ACK must not trip the
	// anti-cheat, and C++ runs the check unconditionally (no sent-packet
	// gate). GetSpeed = rate * base is movementSpeeds()[moveType] here
	// (absolute speeds in UnitMoveType order).
	if s.player.TransportGUID != 0 {
		return true
	}
	current := s.movementSpeeds()[moveType]
	if math.Abs(float64(current-newspeed)) > 0.01 {
		if current > newspeed {
			// client under-reports: log only. C++ calls
			// SetSpeedRate(move_type, GetSpeedRate(move_type)) with the
			// unchanged rate (MovementHandler.cpp:508-509), which early-
			// returns in Unit::SetSpeedRate (Unit.cpp:8827) — no packet is
			// sent and the forced-speed-change bookkeeping is untouched.
			s.debug("force speed change corrected", "account", s.accountName, "moveType", moveType, "expected", current, "acked", newspeed)
		} else {
			// client over-reports its speed: cheating
			s.debug("force speed change mismatch, kicking", "account", s.accountName, "moveType", moveType, "expected", current, "acked", newspeed)
			s.kickSession(s)
		}
	}
	return true
}

// handleMoveNotActiveMover processes CMSG_MOVE_NOT_ACTIVE_MOVER (0x2D1).
// Reference: WorldSession::HandleMoveNotActiveMover (MovementHandler.cpp:
// the parsed info becomes m_movementInfo only — no position update, no
// broadcast.
func (s *session) handleMoveNotActiveMover(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	b := protocol.NewReader(payload)
	guid, _ := b.ReadPackedGUID()
	info, err := readMovementInfo(b)
	if err != nil {
		return true
	}
	// The info runs the ReadMovementInfo anti-cheat sanitize before it is
	// stored, matching C++ (WorldSession.cpp:969-1016).
	info.Flags = s.sanitizeMovementFlags(info.Flags)
	info.GUID = guid
	s.setLastMovementInfo(info)
	// MovementHandler.cpp:542 — the info becomes m_movementInfo wholesale,
	// so Unit::IsFalling reads the acked FALLING/FALLING_FAR flags until the
	// next movement packet; the knockback-ack arm already syncs them, and
	// this one left them stale the same way.
	s.isFalling = info.Flags&movementFalling != 0
	s.isFallingFar = info.Flags&movementFallingFar != 0
	return true
}

// handleMoveFallReset processes CMSG_MOVE_FALL_RESET (0x2CA).
// Reference: Opcodes.cpp:845 routes CMSG_MOVE_FALL_RESET to
// WorldSession::HandleMovementOpcodes, so the packet takes the normal
// movement path (fall-info latch, zone update, broadcast) with no
// fall-tracker reset of its own.
func (s *session) handleMoveFallReset(ctx context.Context, payload []byte) bool {
	return s.handleMovement(ctx, uint32(protocol.OpcodeCMSG_MOVE_FALL_RESET), payload)
}

// handleMoveSplineDone processes CMSG_MOVE_SPLINE_DONE (0x2C9).
// Reference: WorldSession::HandleMoveSplineDoneOpcode (TaxiHandler.cpp:201).
func (s *session) handleMoveSplineDone(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	b := protocol.NewReader(payload)
	_, _ = b.ReadPackedGUID()
	// HandleMoveSplineDoneOpcode (TaxiHandler.cpp:201-247) reads the movement
	// info and the spline id only to advance the packet — the acked position
	// is never applied. Go pins the arrival position when the flight starts
	// (taxi.go), so applying the client-reported coordinates here would let a
	// forged SPLINE_DONE teleport the player.
	_, _ = readMovementInfo(b)
	splineID, _ := b.ReadU32()
	// TaxiHandler.cpp:201-247: in a taxi flight the client acks each map
	// segment's spline. A segment ack runs the same transition as the segment
	// timer — the far-teleport arm (:214-233) when more segments remain, the
	// final-arrival arm (:236-247) on the last one — and whichever wins the
	// race claims the transition; the loser drops out. A stale ack for an
	// already-advanced segment matches no live spline id and is ignored.
	if f := s.currentTaxiFlight(); f != nil {
		s.taxiMu.Lock()
		match := f.segIdx < len(f.splineIDs) && f.splineIDs[f.segIdx] == splineID
		segIdx := f.segIdx
		s.taxiMu.Unlock()
		if match {
			s.onTaxiSegmentEnd(f, segIdx)
		}
		return true
	}
	if s.inFlight {
		s.finishTaxiFlight()
	}
	return true
}

// handleMoveChngTransport processes CMSG_MOVE_CHNG_TRANSPORT (0x38D).
func (s *session) handleMoveChngTransport(ctx context.Context, payload []byte) bool {
	return s.handleMovement(ctx, uint32(protocol.OpcodeCMSG_MOVE_CHNG_TRANSPORT), payload)
}

// handleMoveSetFly processes CMSG_MOVE_SET_FLY (0x0D6).
func (s *session) handleMoveSetFly(ctx context.Context, payload []byte) bool {
	return s.handleMovement(ctx, uint32(protocol.OpcodeCMSG_MOVE_SET_FLY), payload)
}

// handleMoveTimeSkipped processes CMSG_MOVE_TIME_SKIPPED (0x2CE).
// Reference: WorldSession::HandleMoveTimeSkippedOpcode (MovementHandler.cpp:626).
func (s *session) handleMoveTimeSkipped(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	moverGUID, err := r.ReadPackedGUID()
	// MovementHandler.cpp:626-651 — the check runs against the mover
	// (m_unitMovedByMe), so a driver sends the vehicle GUID here and a
	// possessing player sends the possessed creature GUID.
	possessedGUID := s.possessedCreatureGUID()
	if err != nil || (moverGUID != s.moverGUID() && moverGUID != possessedGUID) {
		return true
	}
	timeSkipped, err := r.ReadU32()
	if err != nil {
		return true
	}
	// MovementHandler.cpp:651 — mover->m_movementInfo.time += timeSkipped:
	// while driving the skipped time belongs to the vehicle's kit store,
	// while possessing to the possessed creature motion's store, and only
	// a player mover's to the session store (same routing as the
	// set-can-fly flag copy).
	if s.controlsVehicle() {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
				kit.addMovementInfoTime(timeSkipped)
			}
		}
	} else if possessedGUID != 0 {
		if s.server != nil {
			s.server.addCreatureMovementInfoTime(s.player.Map, s.player.InstanceID, possessedGUID, timeSkipped)
		}
	} else {
		s.movementMu.Lock()
		s.lastMovementInfo.Time += timeSkipped
		s.movementMu.Unlock()
	}
	buf := protocol.NewBuffer(16)
	buf.WritePackedGUID(moverGUID)
	buf.WriteU32(timeSkipped)
	// MovementHandler.cpp:652-656 — GetPlayer()->SendMessageToSet, so the
	// broadcast is centered on the player even when the mover is a
	// possessed creature; centering on the creature misses observers near
	// the player (and vice versa).
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeMSG_MOVE_TIME_SKIPPED), buf.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}
	// MovementHandler.cpp:647-650: GetPlayer()->SendMessageToSet(&data, false) —
	// same Player bool overload as the knockback ack: self=false sends
	// no self packet, so the acking player gets no time-skipped echo.
	return true
}

func (s *session) clearSummonPending() {
	s.summonExpire = time.Time{}
	s.summonerGUID = 0
	s.summonLocSet = false
}

// hasSummonPending mirrors Player::HasSummonPending (Player.cpp:23801-23804):
// a summon request is pending while its expiry time is in the future (an
// unset expiry is 0, which is never >= now, matching C++).
func (s *session) hasSummonPending() bool {
	return s != nil && !s.summonExpire.IsZero() && time.Now().Before(s.summonExpire)
}

func (s *session) sendSummonRequest(summonerGUID uint64, zoneID uint32) {
	if s.hasSummonPending() {
		return
	}
	if s.hasAura(23445) {
		return
	}
	s.summonExpire = time.Now().Add(2 * time.Minute)
	s.summonerGUID = summonerGUID
	s.summonLocSet = false
	if s.server != nil {
		if summonerSess := s.server.findSessionByGUID(summonerGUID); summonerSess != nil && summonerSess.playerLoaded && summonerSess.player != nil {
			s.summonMap = summonerSess.player.Map
			s.summonX, s.summonY, s.summonZ, s.summonO = summonerSess.player.X, summonerSess.player.Y, summonerSess.player.Z, summonerSess.player.Orientation
			s.summonLocSet = true
		}
	}
	// Player::SendSummonRequestFrom (Player.cpp:23820) relocates to the
	// summoner whatever its type is; a creature summoner has no player
	// session, so resolve its live motion on the target's map instead.
	if !s.summonLocSet {
		if motion := s.findCreatureMotion(summonerGUID); motion != nil {
			s.summonMap = motion.Map
			s.summonX, s.summonY, s.summonZ, s.summonO = motion.X, motion.Y, motion.Z, motion.Orientation
			s.summonLocSet = true
		}
	}
	buf := protocol.NewBuffer(16)
	buf.WriteU64(summonerGUID)
	buf.WriteU32(zoneID)
	buf.WriteU32(120000) // 2 minutes in ms
	_ = s.write(uint16(protocol.OpcodeSMSG_SUMMON_REQUEST), buf.Bytes(), true)
}

// handleSummonResponse processes CMSG_SUMMON_RESPONSE (0x2AC).
// Reference: WorldSession::HandleSummonResponseOpcode (MovementHandler.cpp:613) and Player::SummonIfPossible (Player.cpp:23829).
func (s *session) handleSummonResponse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// MovementHandler.cpp:613-620: the dead/in-combat gate runs BEFORE the
	// packet is parsed — a response from a dead or fighting player is
	// ignored WITHOUT clearing the pending summon, so the request stays
	// pending and the player can answer again after combat ends.
	if s.player.Health == 0 || (s.player.UnitFlags&unitFlagInCombat != 0) {
		return true
	}
	// MovementHandler.cpp:620-621: the packet reads (summoner GUID + agree
	// byte) happen before SummonIfPossible is entered — a truncated payload
	// throws out of the read, so the pending summon is NOT cleared; the
	// request stays pending and the player can answer again.
	if len(payload) < 9 {
		return true
	}
	r := protocol.NewReader(payload)
	summonerGUID, _ := r.ReadU64()
	agree, _ := r.ReadU8()
	if agree == 0 {
		s.clearSummonPending()
		return true
	}
	// Player::SummonIfPossible (Player.cpp:23835-23838): without a live
	// pending request the accept is ignored and the expire field is left
	// as-is — m_summon_expire < GameTime::GetGameTime() also holds when no
	// request was ever sent (expire 0), so a forged accept with nothing
	// pending must not teleport.
	if !s.hasSummonPending() {
		return true
	}

	s.finishTaxiFlight()
	// Player::SummonIfPossible (Player.cpp:23843-23844): accepting drops the
	// battleground flag (C++ notes the arm is reachable only when a GM
	// summons a flag carrier). Go mirrors the per-BG EventPlayerDroppedFlag
	// overrides it models: the Eye of the Storm carrier drop and the
	// Warsong Gulch carried-flag drop.
	if s.server != nil && s.player != nil {
		s.server.eotsMu.RLock()
		eots := s.server.eotsState[s.player.Map]
		s.server.eotsMu.RUnlock()
		if eots != nil {
			eots.mu.Lock()
			if eots.FlagCarrierGUID == s.playerGUID {
				s.server.dropEOTSFlag(eots, s)
			}
			eots.mu.Unlock()
		}
		s.server.wsgMu.RLock()
		wsg := s.server.wsgState[s.player.Map]
		s.server.wsgMu.RUnlock()
		if wsg != nil {
			wsg.mu.Lock()
			s.server.dropWSGCarriedFlag(wsg, s, s.player.Map, s.player.X, s.player.Y, s.player.Z)
			wsg.mu.Unlock()
		}
	}
	summonLocSet := s.summonLocSet
	summonMap, summonX, summonY, summonZ, summonO := s.summonMap, s.summonX, s.summonY, s.summonZ, s.summonO
	s.clearSummonPending()
	s.updateAchievementCriteria(criteriaTypeAcceptedSummonings, 0, 1)
	if summonLocSet {
		s.teleportTo(summonMap, summonX, summonY, summonZ, summonO)
	} else if s.server != nil {
		summonerSess := s.server.findSessionByGUID(summonerGUID)
		if summonerSess != nil && summonerSess.playerLoaded && summonerSess.player != nil {
			s.teleportTo(summonerSess.player.Map, summonerSess.player.X, summonerSess.player.Y, summonerSess.player.Z, summonerSess.player.Orientation)
		} else if motion := s.findCreatureMotion(summonerGUID); motion != nil {
			// A creature summoner resolved at request time is covered by
			// the stored snapshot above; this is the pre-fix request /
			// moved-creature fallback, resolved on the target's map.
			s.teleportTo(motion.Map, motion.X, motion.Y, motion.Z, motion.Orientation)
		}
	}
	return true
}

// handleMountSpecialAnim processes CMSG_MOUNTSPECIAL_ANIM (0x171).
// Reference: WorldSession::HandleMountSpecialAnimOpcode (MovementHandler.cpp:545).
// SMSG_MOUNTSPECIAL_ANIM carries the raw uint64 GUID (WorldPacket data <<
// uint64), not a packed GUID.
func (s *session) handleMountSpecialAnim(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(s.playerGUID)
	s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_MOUNTSPECIAL_ANIM), buf.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	// MovementHandler.cpp:549: SendMessageToSet(&data, false) — same
	// Player bool overload: self=false sends no self packet, so the
	// actor gets no echo of its own mount-special anim.
	return true
}

// Vehicle handlers are implemented in vehicle.go

const (
	damageExhausted  uint8 = 0
	damageDrowning   uint8 = 1
	damageFall       uint8 = 2
	damageLava       uint8 = 3
	damageSlime      uint8 = 4
	damageFire       uint8 = 5
	damageFallToVoid uint8 = 6
)

// updateFallInformationIfNeed mirrors Player::UpdateFallInformationIfNeed (Player.cpp:25704-25708).
func (s *session) updateFallInformationIfNeed(info movementInfo, opcode uint16) {
	if s.lastFallTime >= info.FallTime || s.lastFallZ <= info.Z || opcode == uint16(protocol.OpcodeMSG_MOVE_FALL_LAND) {
		s.lastFallTime = info.FallTime
		s.lastFallZ = info.Z
	}
}

// HandleFall mirrors TrinityCore Player::HandleFall (Player.cpp:25369-25418).
// Documented deltas: no sWorld->getRate(RATE_DAMAGE_FALL) multiplier (defaults to 1.0;
// Go has no world-rate config); no UpdateGroundPositionZ leg (it feeds only the
// C++ debug log, Player.cpp:25413-25415); isImmuneToDamage does not consume aura
// charges (Go models no charge counters).
func (s *session) handleFall(ctx context.Context, info movementInfo) {
	// Player.cpp:25380: !isDead() — Unit::isDead (Unit.h:1142) is
	// deathState DEAD || CORPSE, which covers released ghosts (they
	// carry Health=1, death.go:1314), so the gate reads isDeadOrGhost,
	// not just Health==0: a ghost's long fall must not reach the
	// FALL_WITHOUT_DYING credit below.
	if s.player == nil || s.player.Health == 0 || s.isDeadOrGhost() || s.inFlight {
		return
	}
	isGM := (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0
	if isGM {
		return
	}

	zDiff := s.lastFallZ - info.Z
	// Low fall distance, Feather Fall, Hover, or Fly ignore fall damage
	// 14.57 is derived from resolving damageperc formula (0.018*z - 0.2426 = 0 -> z = 13.48) with safe margin
	if zDiff < 14.57 {
		return
	}

	// Immune to fall damage via feather fall / slow fall (105), hover (106), or fly (201)
	if s.hasAuraType(105) || s.hasAuraType(106) || s.hasAuraType(201) {
		return
	}

	// Physical damage immunity negates fall damage outright (Player.cpp:25380-25382:
	// !IsImmunedToDamage(SPELL_SCHOOL_MASK_NORMAL), "physical immunity (charges used)");
	// ordered after the aura gates to match the C++ && short-circuit chain.
	if s.isImmuneToDamage(spellSchoolMaskNormal) {
		return
	}

	safeFall := s.getTotalAuraModifier(144) // SPELL_AURA_SAFE_FALL
	damagePerc := 0.018*(zDiff-float32(safeFall)) - 0.2426
	if damagePerc <= 0 {
		return
	}

	damage := uint32(damagePerc * float32(s.player.MaxHealth))

	// CHEAT_GOD zeroes the damage before the damage>0 gate (Player.cpp:25390-25401),
	// so god-cheat falls never reach EnvironmentalDamage and never credit the
	// FALL_WITHOUT_DYING achievement.
	if s.godCheatActive() {
		damage = 0
	}

	if damage > 0 {
		//Prevent fall damage from being more than the player maximum health
		if damage > s.player.MaxHealth {
			damage = s.player.MaxHealth
		}

		// Gust of Wind (spell 43621) sets fall damage to exactly half of max
		// health (Player.cpp:25397-25398) — not a cap: a low computed damage
		// is raised to the half as well.
		if s.hasAura(43621) {
			damage = s.player.MaxHealth / 2
		}

		before := s.player.Health
		dealt := s.environmentalDamage(ctx, damageFall, damage)
		// Reference Player.cpp:25406-25410: final_damage < original_health credits
		// FALL_WITHOUT_DYING with the fall distance in centimeters. God-cheat
		// falls never reach this block: CHEAT_GOD zeroes damage ahead of the
		// damage>0 gate above (Player.cpp:25390-25401), so no credit fires.
		if s.player.Health > 0 && dealt < before {
			s.updateAchievementCriteria(criteriaTypeFallWithoutDying, 0, uint32(zDiff*100))
		}
	}
}

// environmentalDamage deals environmental damage (e.g. damageFall = 2) to the player,
// broadcasting SMSG_ENVIRONMENTAL_DAMAGE_LOG and triggering death if lethal.
// Mirrors TrinityCore Player::EnvironmentalDamage (Player.cpp:758-809).
func (s *session) environmentalDamage(ctx context.Context, damageType uint8, damage uint32) uint32 {
	// IsImmuneToEnvironmentalDamage (Player.cpp:752-756) folds
	// !IsAlive() into isTargetableForAttack: ghosts (Health=1,
	// death.go:473, playerFlagGhost set) take no environmental damage.
	if s.isDeadOrGhost() {
		return 0
	}
	// Remaining isTargetableForAttack(false) legs (Unit.cpp:8504):
	// GM mode only (Player.h:959), NON_ATTACKABLE/NOT_SELECTABLE,
	// in flight (UNIT_STATE_UNATTACKABLE == IN_FLIGHT, Unit.h:249).
	if sessionIsGameMasterOn(s) || s.inFlight ||
		s.player.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
		return 0
	}

	// Unit::DealDamage (Unit.cpp:735-737) via Player::EnvironmentalDamage
	// (Player.cpp:784): CHEAT_GOD negates all environmental damage (fall,
	// drowning, fatigue, lava) — the HandleFall zeroing (Player.cpp:25390) is the
	// same arm one call up, so no separate fall check is needed. C++ sends
	// EnvironmentalDamageLog with the pre-negation amount (Player.cpp:778-786
	// runs before Unit::DealDamage), so the negation below must not touch the
	// logged amount; the health legs run on the negated value and no damage
	// procs fire.

	// Player::EnvironmentalDamage (Player.cpp:768-779): lava/slime damage
	// runs the Unit::CalcAbsorbResist legs on a self DamageInfo (attacker ==
	// victim, null spell, DIRECT_DAMAGE, fire/nature school mask) — the
	// partial resist first (Unit::CalcSpellResistedDamage, Unit.cpp:1704),
	// then the school-absorb/mana-shield loops. The ignore-resist sub-arm
	// runs on the self attacker too: with a null spellInfo the 270
	// affect-gated leg is empty (IsAffectedOnSpell(nullptr) is false) and
	// only the 269 misc-mask sum applies, capped at 100 only
	// (Unit.cpp:1741-1755). The 194 absorb-ignore pct bypasses the shields
	// (Unit.cpp:1839-1855); the 245 leg needs a spell and is empty.
	absorb := uint32(0)
	resist := uint32(0)
	schoolMask := uint8(0)
	switch damageType {
	case damageLava:
		schoolMask = 1 << 2 // SPELL_SCHOOL_MASK_FIRE
	case damageSlime:
		schoolMask = 1 << 3 // SPELL_SCHOOL_MASK_NATURE
	}
	// CalcAbsorbResist runs inside Player::EnvironmentalDamage before
	// Unit::DealDamage (Player.cpp:768-786), so lava/slime absorb and resist
	// are computed and shields consumed even for a god-cheat player; only
	// the health damage is negated later, inside DealDamage (Unit.cpp:735-737).
	if schoolMask != 0 && damage > 0 {
		ignoreResist := int32(0)
		for _, amount := range s.auraTypeModifiersByMiscMask(spellAuraModIgnoreTargetResist, uint32(schoolMask)) {
			ignoreResist += amount
		}
		if ignoreResist > 100 {
			ignoreResist = 100
		}
		preResistDmg := damage
		resist, damage = calcMagicSpellResistance(damage, schoolMask, s.player.Resistances, s.player.Level, s.player.Level, false, false, ignoreResist, spellResistInput{targetResistMod: s.casterTargetResistMod(uint32(schoolMask))}, s.player.SpellPenetration)
		if damage > 0 {
			// C++ takes the bypass pct on the pre-resist damage (Unit.cpp:1853) and re-adds it after the absorb loops (:1975); the pool is the post-resist damage less the bypass, floored at zero (ModifyDamage clamp, Unit.cpp:194-196).
			bypass := absorbIgnoreBypass(preResistDmg, s.absorbIgnorePct(uint32(schoolMask)))
			pool := damage
			if bypass > pool {
				pool = 0
			} else {
				pool -= bypass
			}
			absorbed, remaining := s.applyAbsorptionShields(pool, schoolMask)
			absorb = absorbed
			damage = remaining + bypass
		}
	}

	// Unit::DealDamage (Unit.cpp:735-737) via Player::EnvironmentalDamage
	// (Player.cpp:784): CHEAT_GOD negates the damage after the absorb,
	// and before the achievement, lethal, duel, and pushback legs — the HandleFall zeroing
	// (Player.cpp:25390) is the same arm one call up for falls, but lava,
	// slime, drowning, and fatigue reach here directly. The log below still
	// carries the pre-negation amount (loggedDamage), matching C++ sending
	// EnvironmentalDamageLog before DealDamage (Player.cpp:778-786).
	loggedDamage := damage
	damage = s.negateGodModeDamage(damage)

	// Unit::DealDamage (Unit.cpp:868-870): HIGHEST_HIT_RECEIVED fires with
	// the dealt damage for player victims with no attacker gate — it runs
	// on the duel-defeat, lethal, and non-lethal paths alike.
	s.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)

	// Unit::DealDamage (Unit.cpp:825-853, 957-973): environmental damage is
	// self-damage (attacker == victim, Player.cpp:792) — damage of exactly
	// health-1 on a duelist completes the duel as won; lethal damage is not
	// capped (the attacker is not the opponent) and falls through to the
	// kill path, which interrupts the duel (Unit::Kill, Unit.cpp:11363-11368).
	if duelDefeatOnDamage(s, s.playerGUID, damage, s.player.Health) {
		// Duel defeat consumed the hit — loser at 1 HP, duel complete.
	} else if damage >= s.player.Health {
		damage = s.player.Health
		s.player.Health = 0
	} else {
		s.player.Health -= damage
		// Unit::DealDamage (Unit.cpp:739-747): the TAKE_DAMAGE aura
		// interrupt strip runs inside the damagetype != NODAMAGE guard with
		// no damage gate — fully absorbed hits still strip it. CHEAT_GOD
		// returns from DealDamage before the strip (Unit.cpp:735-737).
		// Environmental damage is SELF_DAMAGE (Player.cpp:792), so only
		// TAKE_DAMAGE-interrupt auras strip, never DIRECT_DAMAGE ones
		// (Unit.cpp:896-897).
		if !s.godCheatActive() {
			s.procDamageAuras(false)
		}
		if damage > 0 {
			// Unit::DealDamage (Unit.cpp:887-889): TOTAL_DAMAGE_RECEIVED
			// fires with the dealt damage on a non-lethal hit (the lethal
			// arm is gated victim != attacker, Unit.cpp:883-885, so
			// self-kills skip it).
			s.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, damage)
		}
		// Unit::DealDamage (Unit.cpp:908-931): the random HIT-TAKEN and
		// HIT-DONE durability arms sit in the non-lethal path with no
		// damagetype and no attacker!=victim guard, so environmental
		// self-damage rolls both, independently (rollDurabilityLossOnHit's
		// "call once per side" contract). CHEAT_GOD returns from DealDamage
		// before the rolls (Unit.cpp:735-737); here the god-negated damage
		// is 0 and the helper's damage==0 early return covers that arm.
		s.rollDurabilityLossOnHit(ctx, damage)
		s.rollDurabilityLossOnHit(ctx, damage)
	}

	packet := protocol.NewBuffer(21)
	packet.WriteU64(s.playerGUID)
	// Player::EnvironmentalDamage (Player.cpp:784): the client damage-log
	// packet reports DAMAGE_FALL for a fall-to-void death — the raw
	// DAMAGE_FALL_TO_VOID type never reaches the wire. The achievement
	// criteria below keep the raw type (ACHIEVEMENT_CRITERIA_TYPE_DEATHS_FROM
	// matches miscValue2 against the unmapped type, AchievementMgr.cpp:1828).
	logType := damageType
	if logType == damageFallToVoid {
		logType = damageFall
	}
	packet.WriteU8(logType)
	packet.WriteU32(loggedDamage)
	packet.WriteU32(resist)
	packet.WriteU32(absorb)
	_ = s.write(uint16(protocol.OpcodeSMSG_ENVIRONMENTAL_DAMAGE_LOG), packet.Bytes(), true)
	if s.server != nil {
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ENVIRONMENTAL_DAMAGE_LOG), packet.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
	}

	s.sendPlayerUpdate()

	if s.player.Health == 0 {
		s.updateAchievementCriteria(criteriaTypeDeathsFrom, uint32(damageType), 1)
		// Unit::DealDamage (Player.cpp:784): the attacker is the player
		// itself (SELF_DAMAGE), so Unit::Kill runs the self-kill legs with
		// a non-nil attacker: the KILL proc fires on the victim
		// (Unit.cpp:11285, via killPlayer's killer leg), the killing-blow
		// criteria credit the player (Unit.cpp:11294-11297), and the death
		// is a PvP death (SetPvPDeath(player != nullptr), Unit.cpp:11344).
		// Unit::Kill (Unit.cpp:11324-11335): the victim's own alive pet gets
		// KilledUnit(victim) — fired before killPlayer dismisses the pet.
		if s.server != nil {
			if pet := s.livePetMotion(); pet != nil {
				s.server.fireCreatureTargetDied(ctx, pet, s.luaPlayer())
			}
		}
		s.killPlayer(ctx, s, false, false)
		// Player::EnvironmentalDamage (Player.cpp:793-803): DealDamage does
		// not apply item durability loss for self-inflicted damage — the
		// loss is re-applied directly for DAMAGE_FALL only.
		if damageType == damageFall {
			lossRate := 0.0
			if s.server != nil {
				lossRate = s.server.Config.DurabilityLossOnDeath
				if lossRate < 0 || lossRate > 100 {
					lossRate = 0
				}
				lossRate /= 100
			}
			s.durabilityLossAll(ctx, lossRate, false)
			_ = s.write(uint16(protocol.OpcodeSMSG_DURABILITY_DAMAGE_DEATH), []byte{}, true)
		}
	}
	return damage
}

// hasAuraType checks whether the player currently has an active or passive aura of the given type.
// Mirrors Unit::HasAuraType.
func (s *session) hasAuraType(auraType uint32) bool {
	if s.player == nil {
		return false
	}
	s.castMu.Lock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == auraType {
						s.castMu.Unlock()
						return true
					}
				}
				continue
			}
		}
		if aura.AuraType == auraType {
			s.castMu.Unlock()
			return true
		}
	}
	if s.server != nil && s.server.Data != nil {
		for spellID := range s.auras {
			spell, found, err := s.server.Data.Spell(spellID)
			if err == nil && found {
				for _, eff := range spell.Effects {
					if eff.Aura == auraType {
						s.castMu.Unlock()
						return true
					}
				}
			}
		}
	}
	s.castMu.Unlock()

	// Check learned passive spells
	if s.server != nil && s.server.Data != nil {
		for _, pSpell := range s.player.Spells {
			if !pSpell.Active || pSpell.Disabled {
				continue
			}
			spell, found, err := s.server.Data.Spell(pSpell.ID)
			if err == nil && found {
				if spell.Attributes&0x00000040 != 0 {
					for _, eff := range spell.Effects {
						if eff.Aura == auraType {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// hasAuraTypeWithCaster is Unit::HasAuraTypeWithCaster (Unit.cpp:4672-4677)
// for players: whether any live effect of the type was cast by the given
// caster. Strict equality, no empty-caster wildcard — C++ compares
// caster == eff->GetCasterGUID() directly. Live auras only, like the
// live fold of hasAuraType (no presence/passive legs: a presence-only
// record carries no caster to compare).
func (s *session) hasAuraTypeWithCaster(auraType uint32, casterGUID uint64) bool {
	if s.player == nil {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			continue
		}
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == auraType {
						return true
					}
				}
				continue
			}
		}
		if aura.AuraType == auraType {
			return true
		}
	}
	return false
}

// getTotalAuraModifier calculates the sum of amounts of all active and passive auras of the given type.
// Mirrors Unit::GetTotalAuraModifier: the applied-aura portion folds through
// the same-effect-gated total (Unit.cpp:4831); the learned-passive leg below
// stays raw, as before.
func (s *session) getTotalAuraModifier(auraType uint32) int32 {
	if s.player == nil {
		return 0
	}
	total := s.totalAuraModifier(auraType)

	// Check learned passive spells
	if s.server != nil && s.server.Data != nil {
		for _, pSpell := range s.player.Spells {
			if !pSpell.Active || pSpell.Disabled {
				continue
			}
			// dispelResistTotalLocked's applied-guard (dispel.go): a spell
			// that is both learned and applied must not count again — a
			// passive-flagged spell applied via cast/GM/Lua already feeds
			// the applied total above.
			if aura, applied := s.activeAuras[pSpell.ID]; applied && aura != nil {
				continue
			}
			spell, found, err := s.server.Data.Spell(pSpell.ID)
			if err == nil && found {
				if spell.Attributes&0x00000040 != 0 {
					for _, eff := range spell.Effects {
						if eff.Aura == auraType {
							total += eff.BasePoints
						}
					}
				}
			}
		}
	} else {
		// Fallback for mock unit test environments without full DBC store
		for _, pSpell := range s.player.Spells {
			if !pSpell.Active || pSpell.Disabled {
				continue
			}
			if auraType == 144 { // SPELL_AURA_SAFE_FALL
				switch pSpell.ID {
				case 1860, 20719: // Safe Fall Rank 1, Feline Grace
					total += 17
				case 18443: // Safe Fall Rank 2
					total += 50
				}
			}
		}
	}
	return total
}

// removeAurasWithInterruptFlags removes any active or applied auras matching the given interrupt flag bitmask.
// Mirrors Unit::RemoveAurasWithInterruptFlags; exceptSpellID mirrors its
// `except` parameter (Unit.cpp: the aura of the spell that caused the
// removal is kept).
func (s *session) removeAurasWithInterruptFlags(flags uint32, exceptSpellID ...uint32) {
	var toRemove []uint32
	seen := make(map[uint32]struct{})
	s.castMu.Lock()
	for _, aura := range s.activeAuras {
		if aura != nil {
			if isExceptedSpellID(aura.SpellID, exceptSpellID) {
				continue
			}
			flg := getSpellAuraInterruptFlags(aura.SpellID, aura.AuraInterruptFlags)
			if flg&flags != 0 {
				if _, ok := seen[aura.SpellID]; !ok {
					seen[aura.SpellID] = struct{}{}
					toRemove = append(toRemove, aura.SpellID)
				}
			}
		}
	}
	for spellID := range s.auras {
		if isExceptedSpellID(spellID, exceptSpellID) {
			continue
		}
		dbcFlags := uint32(0)
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(spellID); err == nil && found {
				dbcFlags = spell.AuraInterruptFlags
			}
		}
		flg := getSpellAuraInterruptFlags(spellID, dbcFlags)
		if flg&flags != 0 {
			if _, ok := seen[spellID]; !ok {
				seen[spellID] = struct{}{}
				toRemove = append(toRemove, spellID)
			}
		}
	}
	s.castMu.Unlock()

	for _, spellID := range toRemove {
		s.removeAura(spellID)
	}

	// Unit::RemoveAurasWithInterruptFlags (Unit.cpp:4165-4170): interrupt
	// the unit's own channeled spell when its ChannelInterruptFlags
	// match the removal mask.
	channelSpellID := uint32(0)
	s.castMu.Lock()
	if s.activeChannel != nil && !s.activeChannel.Stopped {
		channelSpellID = s.activeChannel.SpellID
	}
	s.castMu.Unlock()
	if channelSpellID != 0 && !isExceptedSpellID(channelSpellID, exceptSpellID) &&
		s.server != nil && s.server.Data != nil {
		if si, found, _ := s.server.Data.Spell(channelSpellID); found && si.ChannelInterrupt&flags != 0 {
			s.interruptCurrentChannel()
		}
	}
}

// setPlayerFacing is the shared SetFacing/SetFacingToObject tail:
// C++ Unit::SetFacingTo (Unit.cpp:13669) launches an in-place
// MoveTo+SetFacing spline, but Go has no player spline, so the twin
// writes state.Orientation and replays the current position with the
// new facing as a MSG_MOVE_HEARTBEAT to self and the visible set —
// the heartbeat replay for server-driven player movement. Ungated
// like C++ (force defaults true, Unit.h:1135-1136); ori wraps to
// [0, 2pi) like MoveSplineInit::SetFacing. DELTA: the packet is a
// heartbeat replay, not SMSG_MONSTER_MOVE, and no spline installs.
func (s *session) setPlayerFacing(ori float32) {
	s.player.Orientation = normalizeOrientation(ori)
	info := s.movementInfoForCreate(*s.player)
	packet := protocol.NewBuffer(96)
	writeMovementInfo(packet, info)
	_ = s.write(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), true)
	if s.server != nil {
		s.server.broadcastMovement(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), info, s)
	}
}
