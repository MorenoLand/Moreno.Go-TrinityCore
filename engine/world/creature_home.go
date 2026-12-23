package world

import (
	"context"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// supersedeCreatureNormalLocked is the same-priority arm of MotionMaster::DirectAdd (MotionMaster.cpp:1178-1185): a new NORMAL generator finalizes the running home, rotate, spline-chain or assistance-distract generator without informing, and a replaced home generator drops UNIT_STATE_EVADE. The caller holds motionMu.
func supersedeCreatureNormalLocked(motion *creatureMotion) {
	flying, pending := motion.Moving && motion.ScriptMoveType == movementGeneratorHome, motion.PendingScriptMove && motion.PendingScriptMoveType == movementGeneratorHome
	if flying || pending {
		motion.Evading = false
	}
	if flying {
		motion.ScriptMoveType = 0
	}
	if pending {
		clearPendingScriptMove(motion)
	}
	motion.RotateUntil, motion.SplineChain = time.Time{}, nil
	if motion.DistractedFromAssist {
		motion.DistractedUntil, motion.DistractedFromAssist = time.Time{}, false
	}
}

// launchCreatureHome is HomeMovementGenerator<Creature>::DoInitialize (HomeMovementGenerator.cpp:51-93). A rooted, stunned or speedless owner launches nothing and finalizes in place on its next update. Callers must not hold motionMu.
func (s *Server) launchCreatureHome(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.AlreadySearchedAssistance = false
	homeX, homeY, homeZ := motion.HomeX, motion.HomeY, motion.HomeZ
	s.motionMu.Unlock()
	homeZ, _ = s.updateAllowedPositionZForMotion(motion, homeX, homeY, homeZ)
	launched := s.launchCreatureScriptSpline(motion, homeX, homeY, homeZ, false, movementGeneratorHome, 0, true)
	s.motionMu.Lock()
	if launched {
		motion.WaitUntil = motion.MoveEnds
	} else {
		motion.PendingScriptMove, motion.PendingScriptMoveType = true, movementGeneratorHome
	}
	s.motionMu.Unlock()
}

// creatureMoveTargetedHome is MotionMaster::MoveTargetedHome (MotionMaster.cpp:551-573): Clear, then a follow of the charmer or owner, else the home generator. Callers must not hold motionMu.
func (s *Server) creatureMoveTargetedHome(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.dropCreatureGenerators(motion)
	s.motionMu.Lock()
	motion.Evading = false
	mapID, instanceID, ownerGUID := motion.Map, motion.InstanceID, creatureCharmerOrOwnerGUID(motion)
	s.motionMu.Unlock()
	if ownerGUID != 0 {
		if _, _, _, ok := s.unitPositionByGUID(mapID, instanceID, ownerGUID); ok {
			s.armCreatureFollow(motion, ownerGUID, petFollowDist, minionFollowAngle(motion))
			return
		}
	}
	s.launchCreatureHome(motion)
}

// finishCreatureHome is the informed HomeMovementGenerator<Creature>::DoFinalize (HomeMovementGenerator.cpp:137-152), where the creature stands. Callers must not hold motionMu.
func (s *Server) finishCreatureHome(ctx context.Context, motion *creatureMotion) {
	motion.Evading = false
	s.restoreCreatureSpawnHealth(motion)
	s.reapplyCreatureAddonAuras(ctx, motion)
	s.resetVehicleKitOnReachHome(ctx, motion)
	// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
	motion.Active = false
	s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
	s.smartJustReachedHome(ctx, motion)
}

// finishStoppedCreatureSpline finalizes a home or effect generator whose spline was stopped short: both inform from the finalized spline (HomeMovementGenerator.cpp:115-122, GenericMovementGenerator.cpp:60-70). Callers must not hold motionMu.
func (s *Server) finishStoppedCreatureSpline(ctx context.Context, motion *creatureMotion) bool {
	moveType, pointID := motion.ScriptMoveType, motion.ScriptMovePointID
	if motion.Moving || (moveType != movementGeneratorHome && moveType != movementGeneratorEffect) {
		return false
	}
	motion.ScriptMoveType, motion.ScriptMovePointID, motion.ScriptMoveExplicitSpeed, motion.ScriptMoveAnimTier = 0, 0, 0, animTierNone
	motion.ScriptMoveFalling, motion.JumpUntil = false, time.Time{}
	if moveType == movementGeneratorEffect {
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, moveType, pointID)
		s.smartMovementInform(ctx, motion, moveType, pointID)
		return true
	}
	// An engaged creature's chase already replaced the home generator.
	if motion.InCombat {
		return false
	}
	s.finishCreatureHome(ctx, motion)
	return true
}

// creatureMoveDistract is MotionMaster::MoveDistract with DistractMovementGenerator::Initialize (IdleMovementGenerator.cpp:162-179): the owner stands up and turns toward a point from its live position. An interrupted point move resumes afterwards. Callers must not hold motionMu.
func (s *Server) creatureMoveDistract(motion *creatureMotion, duration time.Duration, targetX, targetY float32) {
	if s == nil || motion == nil {
		return
	}
	now := time.Now()
	s.motionMu.Lock()
	x, y, z := creatureSplinePosition(motion, now)
	if motion.Moving && now.Before(motion.MoveEnds) && motion.ScriptMoveType == movementGeneratorPoint {
		motion.PendingScriptMove, motion.PendingScriptMoveType, motion.PendingScriptMovePointID = true, movementGeneratorPoint, motion.ScriptMovePointID
		motion.PendingScriptMoveDestX, motion.PendingScriptMoveDestY, motion.PendingScriptMoveDestZ = motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ
		motion.PendingScriptMoveWalk, motion.PendingScriptMoveSpeed, motion.PendingScriptMoveExplicitSpeed = motion.Walking, motion.MoveVelocity, motion.ScriptMoveExplicitSpeed
		motion.PendingScriptMoveAllowDead = false
		motion.PendingScriptMoveFinalOrient, motion.PendingScriptMoveFinalOrientKnown = motion.ScriptMoveFinalOrient, motion.ScriptMoveFinalOrientKnown
	}
	motion.X, motion.Y, motion.Z = x, y, z
	motion.Moving, motion.MoveEnds, motion.ScriptMoveType = false, time.Time{}, 0
	motion.DistractedUntil, motion.DistractedFromAssist = now.Add(duration), false
	s.motionMu.Unlock()
	s.standCreatureMotionUp(motion)
	s.creatureSetFacingTo(motion, normalizeOrientation(float32(math.Atan2(float64(targetY-y), float64(targetX-x)))), true)
}

// stepCreatureDistract runs the distract timer and both finalize arms (IdleMovementGenerator.cpp:189-242). Attacking ends a plain distract without the turn home (UnitAI.cpp:29-40). It returns true while an assistance distract holds the owner, in combat or out.
func (s *Server) stepCreatureDistract(motion *creatureMotion, now time.Time) bool {
	if motion.DistractedUntil.IsZero() {
		return false
	}
	fromAssist := motion.DistractedFromAssist
	attacking := !fromAssist && motion.InCombat && motion.TargetGUID != 0
	if !attacking && now.Before(motion.DistractedUntil) {
		return fromAssist
	}
	motion.DistractedUntil, motion.DistractedFromAssist = time.Time{}, false
	// A victim is chased by a fresh MoveChase (UnitAI.cpp:29-40).
	motion.ChaseTargetKnown, motion.ChaseInformed, motion.ChaseArrived = false, false, false
	if fromAssist {
		motion.ReactState, motion.ReactStateKnown = creatureReactAggressive, true
	} else if !attacking {
		s.creatureSetFacingTo(motion, motion.HomeO, true)
	}
	return false
}
