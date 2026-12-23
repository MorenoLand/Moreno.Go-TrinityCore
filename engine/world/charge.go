package world

import (
	"math"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	speedCharge        float32 = 42   // SPEED_CHARGE (MovementDefines.h:23)
	eventCharge        uint32  = 1003 // EVENT_CHARGE (SharedDefines.h:3342)
	eventChargePrepath uint32  = 1005 // EVENT_CHARGE_PREPATH (SharedDefines.h:3348)
)

// chargeSpeed is the EffectCharge speed choice (SpellEffects.cpp:4508).
func chargeSpeed(spell wotlk.Spell) float32 {
	if spell.Speed > 0.00001 {
		return spell.Speed
	}
	return speedCharge
}

// chargeContactPoint is unit->GetFirstCollisionPosition(unit->GetCombatReach(), unit->GetRelativeAngle(other)).
func (s *Server) chargeContactPoint(mapID, instanceID uint32, targetGUID uint64, tx, ty, tz, reach, casterX, casterY float32) (float32, float32, float32) {
	return s.movePositionToFirstCollision(pathSourceForDestTarget(s, mapID, instanceID, targetGUID, tx, ty, tz), tx, ty, tz, 0, reach, float32(math.Atan2(float64(casterY-ty), float64(casterX-tx))))
}

// chargeDestPoint is the EffectChargeDest line-of-sight clamp (SpellEffects.cpp:4541-4546).
func (s *Server) chargeDestPoint(src pathGeneratorSource, mapID uint32, x, y, z, reach, destX, destY, destZ float32) (float32, float32, float32) {
	if src == nil || s.hasLineOfSight(mapID, x, y, z, destX, destY, destZ) {
		return destX, destY, destZ
	}
	return s.movePositionToFirstCollision(src, x, y, z, 0, max(0, float32(distance3D(x, y, z, destX, destY, destZ))-reach), float32(math.Atan2(float64(destY-y), float64(destX-x))))
}

// launchPlayerCharge is MotionMaster::MoveCharge (MotionMaster.cpp:698-733) for a player; a rooted or stunned player does not move.
func (s *session) launchPlayerCharge(points []pathVec, speed float32) bool {
	if s.rooted || s.hasAuraType(spellAuraModStun) {
		return false
	}
	fromX, fromY, fromZ := s.player.X, s.player.Y, s.player.Z
	if !s.launchPlayerSplinePathSpeed(points, false, movementGeneratorPoint, 0, false, false, speed) {
		return false
	}
	path := s.playerSpline.path
	if from, to := path[len(path)-2], path[len(path)-1]; from.X != to.X || from.Y != to.Y {
		s.player.Orientation = normalizeOrientation(float32(math.Atan2(float64(to.Y-from.Y), float64(to.X-from.X))))
	}
	if unitRelocated(fromX, fromY, fromZ, s.player.X, s.player.Y, s.player.Z) && s.player.VehicleGUID == 0 {
		s.removeAurasWithInterruptFlags(auraInterruptFlagMove)
	}
	return true
}

// launchCreatureCharge is MotionMaster::MoveCharge (MotionMaster.cpp:698-720) for a creature; landing informs with EVENT_CHARGE.
func (s *Server) launchCreatureCharge(m *creatureMotion, x, y, z, speed float32) {
	if s.launchCreatureScriptSplineSpeed(m, x, y, z, false, movementGeneratorPoint, eventCharge, true, speed, false, animTierNone, false, speed, 0, false) {
		s.motionMu.Lock()
		m.ChargeUntil = m.MoveEnds
		s.motionMu.Unlock()
	}
	s.syncCreatureVehiclePassengers(m)
}
