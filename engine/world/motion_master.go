package world

import (
	"math"
	"time"
)

// movementInformJump is EVENT_JUMP (SharedDefines.h), MoveJump's default MovementInform id.
const movementInformJump uint32 = 1004

// creatureMotionClear is MotionMaster::Clear (MotionMaster.cpp:431-445): every generator above the default slot finalizes without informing, and the default generator's Reset stops the spline they left in flight. A creature running only its default generator keeps moving. Callers must not hold motionMu.
func (s *Server) creatureMotionClear(motion *creatureMotion) {
	if s != nil && motion != nil && s.dropCreatureGenerators(motion) {
		s.stopCreatureSpline(motion)
	}
}

// dropCreatureGenerators is MotionMaster::DirectClear (MotionMaster.cpp:1118-1130) without the stop: the next generator launches from the spline left in flight. It reports whether any generator ran above the default slot. Callers must not hold motionMu.
func (s *Server) dropCreatureGenerators(motion *creatureMotion) bool {
	s.motionMu.Lock()
	empty := defaultReplaceActive(motion)
	if !empty {
		supersedeCreatureNormalLocked(motion)
	}
	s.motionMu.Unlock()
	if empty {
		return false
	}
	s.clearScriptChaseFollow(motion)
	s.clearCreatureFleeState(motion)
	s.clearCreatureConfusedState(motion)
	s.motionMu.Lock()
	clearPendingScriptMove(motion)
	motion.SplineChain, motion.SeekAssistPending = nil, false
	motion.RotateUntil, motion.DistractedUntil, motion.DistractedFromAssist = time.Time{}, time.Time{}, false
	motion.JumpUntil, motion.ChargeUntil = time.Time{}, time.Time{}
	motion.ScriptMoveType, motion.ScriptMovePointID, motion.ScriptMoveExplicitSpeed, motion.ScriptMoveAnimTier = 0, 0, 0, animTierNone
	s.motionMu.Unlock()
	return true
}

// creatureMoveFall is MotionMaster::MoveFall (MotionMaster.cpp:919-955) for a creature: it falls from its live position to the ground plus the hover offset, unless no ground resolves, the ground is within 0.1, or it is rooted or stunned. Callers must not hold motionMu.
func (s *Server) creatureMoveFall(motion *creatureMotion, id uint32) bool {
	if s == nil || motion == nil {
		return false
	}
	notMoveAura := s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion))
	collisionHeight := s.unitCollisionHeight(motion.Map, motion.InstanceID, motion.GUID)
	s.motionMu.Lock()
	x, y, z := creatureSplinePosition(motion, time.Now())
	mapID, hoverOffset := motion.Map, float32(0)
	if motion.Hovering {
		hoverOffset = motion.HoverHeight
	}
	rooted := notMoveAura || motion.ScriptRooted || motion.ScriptStunned
	s.motionMu.Unlock()
	ground, ok := s.worldObjectMapHeight(mapID, x, y, z, collisionHeight, true, terrainMaxFallSearch)
	if !ok || math.Abs(float64(z-ground)) < 0.1 || rooted {
		return false
	}
	s.motionMu.Lock()
	motion.Falling = true
	syncCreatureMovementInfoFlag(motion, movementFalling, true)
	s.motionMu.Unlock()
	return s.launchCreatureFallSpline(motion, x, y, ground+hoverOffset, id)
}

// creatureMoveJumpTo is MotionMaster::MoveJumpTo (MotionMaster.cpp:763-777) for a creature, along an absolute angle from its live position. GetNearPoint2D adds the owner's combat reach to the flight (Object.cpp:3245-3265). Callers must not hold motionMu.
func (s *Server) creatureMoveJumpTo(motion *creatureMotion, absoluteAngle float64, speedXY, speedZ float32) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	x, y, z := creatureSplinePosition(motion, time.Now())
	reach := motion.combatReachOrDefault()
	s.motionMu.Unlock()
	dist := 2*(float64(speedZ)/jumpToGravity)*float64(speedXY) + float64(reach)
	destX, destY := x+float32(dist*math.Cos(absoluteAngle)), y+float32(dist*math.Sin(absoluteAngle))
	destZ, _ := s.updateAllowedPositionZForMotion(motion, destX, destY, z)
	s.launchCreatureJumpSpline(motion, destX, destY, destZ, speedXY, speedZ, movementInformJump)
}
