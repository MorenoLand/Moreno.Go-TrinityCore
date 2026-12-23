package world

import (
	"context"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// waypointRun is a live WaypointMovementGenerator<Creature>; nil on the motion means one that has not initialized yet.
type waypointRun struct {
	Node        int           // _currentNode
	Timer       time.Duration // _nextMoveTime, which only runs while the creature stands
	Active      bool          // cleared while another generator holds the slot
	Started     bool          // MOVEMENTGENERATOR_FLAG_INITIALIZED
	Reached     bool          // MOVEMENTGENERATOR_FLAG_INFORM_ENABLED
	Interrupted bool
	Finalized   bool
}

// stepCreatureWaypoint is WaypointMovementGenerator<Creature>::DoUpdate with DoInitialize and DoReset (WaypointMovementGenerator.cpp:99-224). Callers must not hold motionMu.
func (s *Server) stepCreatureWaypoint(ctx context.Context, motion *creatureMotion, now time.Time) {
	const tickDiff = 100 * time.Millisecond
	run := motion.Waypoint
	if run == nil {
		run = &waypointRun{Timer: time.Second}
		motion.Waypoint = run
	}
	if !run.Active {
		run.Active, run.Interrupted, motion.WaypointSpeedUpdatePending = true, false, false
		s.stopCreatureSpline(motion)
		run.Timer = max(run.Timer, time.Millisecond)
	}
	if run.Finalized || len(motion.Points) == 0 {
		return
	}
	if creatureWaypointPaused(motion) {
		// Pause and Resume leave one millisecond, so the update does not take the stop for an arrival.
		run.Timer = time.Millisecond
		return
	}
	if s.creatureNotMove(motion, now) {
		run.Interrupted = true
		s.stopCreatureSpline(motion)
		return
	}
	if run.Interrupted {
		if run.Started && !run.Reached {
			s.startCreatureWaypointMove(ctx, motion, run, true, now)
			return
		}
		run.Interrupted = false
	}
	if motion.Moving && now.Before(motion.MoveEnds) {
		if motion.TransportGUID == 0 {
			motion.HomeX, motion.HomeY, motion.HomeZ = creatureSplinePosition(motion, now)
			motion.HomeO = creatureSplineHeading(motion, now)
		}
		if motion.WaypointSpeedUpdatePending {
			s.startCreatureWaypointMove(ctx, motion, run, true, now)
		}
		return
	}
	if run.Timer > 0 {
		if run.Timer -= tickDiff; run.Timer <= 0 && !(run.Started && run.Reached) {
			s.startCreatureWaypointMove(ctx, motion, run, run.Started, now)
		}
		return
	}
	if run.Started && !run.Reached {
		run.Reached = true
		s.waypointNodeArrival(ctx, motion, run)
	}
	if run.Timer <= 0 && creatureWaypointOwnsSlot(motion, run) && !creatureWaypointPaused(motion) {
		s.startCreatureWaypointMove(ctx, motion, run, false, now)
	}
}

// creatureWaypointCurrent reports whether the waypoint generator is the one MotionMaster updates.
func creatureWaypointCurrent(motion *creatureMotion) bool {
	return motion.MoveType == 2 && !motion.FormationActive && !motion.FormationIdle && defaultReplaceActive(motion)
}

// creatureWaypointPaused is MOVEMENTGENERATOR_FLAG_PAUSED on the waypoint generator.
func creatureWaypointPaused(motion *creatureMotion) bool {
	return motion.EscortPaused || (motion.MovementPausedSlot == 0 && motion.MovementPaused)
}

// creatureWaypointOwnsSlot reports whether a run is still the generator in charge, after a hook that may have replaced it or launched a move.
func creatureWaypointOwnsSlot(motion *creatureMotion, run *waypointRun) bool {
	return motion.Waypoint == run && !motion.Moving && creatureWaypointCurrent(motion)
}

// setCreatureHomeHere is SetHomePosition(GetPosition()). Callers must not hold motionMu.
func (s *Server) setCreatureHomeHere(motion *creatureMotion) {
	now := time.Now()
	s.motionMu.Lock()
	motion.HomeX, motion.HomeY, motion.HomeZ = creatureSplinePosition(motion, now)
	motion.HomeO = creatureSplineHeading(motion, now)
	s.motionMu.Unlock()
}

// waypointNodeArrival is WaypointMovementGenerator<Creature>::OnArrived (WaypointMovementGenerator.cpp:242-272): the node delay and its waypoint_scripts row, then the inform and reached hooks. The Lua event carries the node index.
func (s *Server) waypointNodeArrival(ctx context.Context, motion *creatureMotion, run *waypointRun) {
	point, pathID, node := motion.Points[run.Node], motion.PathID, uint32(run.Node)
	if point.Delay > 0 {
		run.Timer = time.Duration(point.Delay) * time.Millisecond
	}
	if point.EventID != 0 && uint32(rand.Intn(100)) < point.EventChance {
		s.scriptsStart(ctx, motion.Map, motion.InstanceID, scriptsWaypoint, point.EventID, scriptCreatureObject(motion), nil)
	}
	// LastWaypointID lands before the events so an event-6 handler reading
	// GetCurrentWaypointId() sees the just-reached DB point.
	motion.LastWaypointID = point.Point
	s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachWP, uint32(waypointMotionType), node)
	s.smartWaypointReached(ctx, motion, point.Point, pathID, node)
}

// startCreatureWaypointMove is WaypointMovementGenerator<Creature>::StartMove (WaypointMovementGenerator.cpp:274-385). A finished one-shot path makes its last node home and stays in the slot finalized.
func (s *Server) startCreatureWaypointMove(ctx context.Context, motion *creatureMotion, run *waypointRun, relaunch bool, now time.Time) {
	if s.creatureNotMove(motion, now) || !s.canFormationLeaderStartMoving(ctx, motion) {
		run.Timer = time.Second
		return
	}
	if run.Reached && motion.PathOneShot && run.Node == len(motion.Points)-1 {
		last := motion.Points[run.Node]
		motion.HomeX, motion.HomeY, motion.HomeZ, motion.HomeO = last.X, last.Y, last.Z, motion.Orientation
		run.Finalized, motion.LastWaypointID = true, 0
		s.smartWaypointPathEnded(ctx, motion, last.Point, motion.PathID)
		return
	}
	if run.Reached {
		run.Node = (run.Node + 1) % len(motion.Points)
	}
	run.Started, run.Reached, run.Interrupted, motion.WaypointSpeedUpdatePending = true, false, false, false
	point := motion.Points[run.Node]
	if !relaunch {
		if s.smartWaypointStarted(ctx, motion, point.Point, motion.PathID); !creatureWaypointOwnsSlot(motion, run) {
			return
		}
	}
	// RUN and WALK pick the spline velocity only; LAND and TAKEOFF keep the creature's own walk flag and carry an animation tier.
	walk, animTier := point.MoveType == 0 || (point.MoveType >= 2 && motion.Walking), animTierNone
	switch point.MoveType {
	case 2:
		animTier = animTierGround
	case 3:
		animTier = animTierHover
	}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	ok := path.CalculatePath(point.X, point.Y, point.Z, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || len(points) < 2 {
		points = []pathVec{{}, {point.X, point.Y, point.Z}}
	}
	s.launchCreaturePolySplineAnim(motion, points, walk, movementGeneratorWaypoint, point.Orientation, point.Orientation != 0 && point.Delay > 0, creatureSplineVelocityExplicit(motion, walk), now, 0, animTier)
	s.formationLeaderStartedMoving(ctx, motion, now)
}
