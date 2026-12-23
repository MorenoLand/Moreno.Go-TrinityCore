package world

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// Spline chains (SplineChainMovementGenerator.cpp, ScriptSystem.cpp LoadScriptSplineChains) walk database paths keyed by creature entry and chain id. Every link is one spline through its points, and the next link leaves on its timer, even over a spline still in flight.

// splineChainPoint is one waypoint of a spline-chain link.
type splineChainPoint struct {
	X, Y, Z float32
}

// splineChainLink is one SplineChainLink (SplineChain.h). Points[0] is the source vertex, which the launch replaces with the live position.
type splineChainLink struct {
	ExpectedDurationMs uint32
	MsUntilNext        uint32
	Velocity           float32
	Points             []splineChainPoint
}

type splineChainKey struct {
	Entry   uint32
	ChainID uint16
}

// splineChainRun is a live SplineChainMovementGenerator, or the generic generator of a MoveCirclePath spline when Cyclic is set.
type splineChainRun struct {
	Links       []splineChainLink
	PointID     uint32
	Walk        bool
	NextIndex   int       // _nextIndex, the next link to send
	NextFirstWP int       // _nextFirstWP, the vertex a resumed link starts toward
	ResumeMs    uint32    // SplineChainResumeInfo::TimeToNext of a resumed link
	NextAt      time.Time // when _msToNext runs out, zero on the final link
	Initialized bool
	Suspended   bool   // MOVEMENTGENERATOR_FLAG_DEACTIVATED under a fear, confuse, distract, jump, fall or charge
	VictimGUID  uint64 // the victim being chased when the run was installed; a different one replaces the run with its chase

	Cyclic bool
	// SplineSyncDue is Unit::UpdateSplineMovement's m_splineSyncTimer
	// (Unit.cpp:515-524) for a cyclic run: SMSG_FLIGHT_SPLINE_SYNC
	// goes out every 5s while the cyclic spline runs. The C++
	// TimeTracker defaults to expiry 0 (Timer.h:118), so the first
	// sync fires on the first tick after the spline starts — the zero
	// value here is already due, matching that. Non-cyclic runs never
	// read it.
	SplineSyncDue time.Time
}

// loadSplineChains is the SystemMgr::LoadScriptSplineChains twin
// (ScriptSystem.cpp:88-158): meta rows build the links in splineId
// order (an orphaned splineId is skipped, the C++ warn-and-continue),
// waypoint rows append points in wpId order (orphaned waypoints
// skipped). A missing table or query error loads zero chains.
func loadSplineChains(ctx context.Context, db *sql.DB) map[splineChainKey][]splineChainLink {
	chains := map[splineChainKey][]splineChainLink{}
	if db == nil {
		return chains
	}
	metaRows, err := db.QueryContext(ctx, "SELECT entry, chainId, splineId, expectedDuration, msUntilNext, velocity FROM script_spline_chain_meta ORDER BY entry asc, chainId asc, splineId asc")
	if err != nil {
		return chains
	}
	defer metaRows.Close()
	for metaRows.Next() {
		var entry uint32
		var chainID uint16
		var splineID uint8
		var link splineChainLink
		if err := metaRows.Scan(&entry, &chainID, &splineID, &link.ExpectedDurationMs, &link.MsUntilNext, &link.Velocity); err != nil {
			continue
		}
		key := splineChainKey{Entry: entry, ChainID: chainID}
		chain := chains[key]
		if splineID != uint8(len(chain)) {
			continue
		}
		chains[key] = append(chain, link)
	}
	_ = metaRows.Close()
	wpRows, err := db.QueryContext(ctx, "SELECT entry, chainId, splineId, wpId, x, y, z FROM script_spline_chain_waypoints ORDER BY entry asc, chainId asc, splineId asc, wpId asc")
	if err != nil {
		return chains
	}
	defer wpRows.Close()
	for wpRows.Next() {
		var entry uint32
		var chainID uint16
		var splineID, wpID uint8
		var pt splineChainPoint
		if err := wpRows.Scan(&entry, &chainID, &splineID, &wpID, &pt.X, &pt.Y, &pt.Z); err != nil {
			continue
		}
		key := splineChainKey{Entry: entry, ChainID: chainID}
		chain, ok := chains[key]
		if !ok || int(splineID) >= len(chain) {
			continue
		}
		link := &chain[splineID]
		if wpID != uint8(len(link.Points)) {
			continue
		}
		link.Points = append(link.Points, pt)
	}
	return chains
}

// splineChainsFor is the lazy SystemMgr::GetSplineChain store: the
// first MoveAlongSplineChain call loads both tables once (a missing
// table loads zero chains, the C++ empty-tables path) and every later
// call reads the cache.
func (s *Server) splineChainsFor(ctx context.Context) map[splineChainKey][]splineChainLink {
	if s == nil {
		return nil
	}
	s.splineChainsOnce.Do(func() {
		var db *sql.DB
		if s.WorldStore != nil {
			db = s.WorldStore.DB
		}
		s.splineChains = loadSplineChains(ctx, db)
	})
	return s.splineChains
}

// moveAlongSplineChain is MotionMaster::MoveAlongSplineChain (MotionMaster.cpp:888-907). entryOverride replaces the creature entry in the lookup; an unknown chain returns false. Callers must not hold motionMu.
func (s *Server) moveAlongSplineChain(ctx context.Context, motion *creatureMotion, pointID uint32, chainID uint16, walk bool, entryOverride uint32) bool {
	if s == nil || motion == nil {
		return false
	}
	entry := motion.Entry
	if entryOverride != 0 {
		entry = entryOverride
	}
	chain := s.splineChainsFor(ctx)[splineChainKey{Entry: entry, ChainID: chainID}]
	if len(chain) == 0 {
		return false
	}
	s.installSplineChain(motion, &splineChainRun{Links: chain, PointID: pointID, Walk: walk}, time.Now())
	return true
}

// splineChainResumeInfo is SplineChainResumeInfo (SplineChain.h); a nil Chain is the empty record.
type splineChainResumeInfo struct {
	PointID     uint32
	Chain       []splineChainLink
	IsWalkMode  bool
	SplineIndex uint8
	PointIndex  uint8
	TimeToNext  uint32
}

func (info splineChainResumeInfo) empty() bool { return info.Chain == nil }

// splineChainResumeInfoFor is SplineChainMovementGenerator::GetResumeInfo (SplineChainMovementGenerator.cpp:220-251). The record is empty without a running chain, with another id, or once the final link landed. Callers must not hold motionMu.
func (s *Server) splineChainResumeInfoFor(motion *creatureMotion, id *uint32, now time.Time) splineChainResumeInfo {
	if s == nil || motion == nil {
		return splineChainResumeInfo{}
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	run := motion.SplineChain
	if run == nil || run.Cyclic || (id != nil && run.PointID != *id) {
		return splineChainResumeInfo{}
	}
	info := splineChainResumeInfo{PointID: run.PointID, Chain: run.Links, IsWalkMode: run.Walk}
	if !run.NextAt.IsZero() {
		info.TimeToNext = uint32(max(run.NextAt.Sub(now).Milliseconds(), 1))
	}
	switch {
	case run.NextIndex == 0:
	case motion.Moving && now.Before(motion.MoveEnds):
		info.SplineIndex, info.PointIndex = uint8(run.NextIndex-1), uint8(creatureSplineIndex(motion, now))
	case run.NextIndex < len(run.Links):
		info.SplineIndex, info.TimeToNext = uint8(run.NextIndex), 1
	default:
		return splineChainResumeInfo{}
	}
	return info
}

// creatureSplineIndex is MoveSpline::_currentSplineIdx for the spline in flight: 1 on the first segment.
func creatureSplineIndex(motion *creatureMotion, now time.Time) int {
	if sp, passed := creatureCurve(motion, now); sp != nil {
		return sp.segmentAt(passed) + 1
	}
	path := motion.ScriptMovePath
	travelled := splinePathLength(path) - float32(motion.MoveEnds.Sub(now).Seconds())*motion.MoveVelocity
	for i := 1; i < len(path)-1; i++ {
		length := path[i].sub(path[i-1]).length()
		if travelled < length {
			return i
		}
		travelled -= length
	}
	return max(len(path)-1, 1)
}

// resumeSplineChain is MotionMaster::ResumeSplineChain (MotionMaster.cpp:909-917) on the record stored by the script, which it clears. An empty record returns false. Callers must not hold motionMu.
func (s *Server) resumeSplineChain(motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	info := motion.SplineChainResume
	motion.SplineChainResume = nil
	s.motionMu.Unlock()
	if info == nil || info.empty() {
		return false
	}
	s.installSplineChain(motion, &splineChainRun{Links: info.Chain, PointID: info.PointID, Walk: info.IsWalkMode, NextIndex: int(info.SplineIndex), NextFirstWP: int(info.PointIndex), ResumeMs: info.TimeToNext}, now)
	return int(info.SplineIndex) < len(info.Chain)
}

// creatureHighestActive reports a running MOTION_PRIORITY_HIGHEST generator, which holds every NORMAL one below it.
func creatureHighestActive(motion *creatureMotion, now time.Time) bool {
	return motion.Fleeing || now.Before(motion.FleeingUntil) || motion.Confused || (now.Before(motion.DistractedUntil) && !motion.DistractedFromAssist) || (motion.Moving && now.Before(motion.MoveEnds) && (motion.ScriptMoveParabolicAmp > 0 || motion.ScriptMoveFalling || now.Before(motion.ChargeUntil)))
}

// replaceWithSplineRunLocked puts a run in place of every other NORMAL generator, remembering the victim whose chase it replaced. The caller holds motionMu.
func replaceWithSplineRunLocked(motion *creatureMotion, run *splineChainRun) {
	supersedeCreatureNormalLocked(motion)
	clearPendingScriptMove(motion)
	motion.ScriptChaseTargetGUID, motion.ScriptChaseDist, motion.ScriptChaseAngle = 0, 0, 0
	motion.ScriptFollowTargetGUID, motion.ScriptFollowDist, motion.ScriptFollowAngle = 0, 0, 0
	motion.ChaseInformed, motion.ChaseArrived, motion.CannotReachTarget, motion.CannotReachSince = false, false, false, time.Time{}
	motion.SeekAssistPending = false
	if motion.InCombat {
		run.VictimGUID = motion.TargetGUID
	}
	motion.SplineChain = run
}

// installSplineChain is MotionMaster::Add of the chain generator: it replaces the running NORMAL generator and starts at once unless a HIGHEST one holds the creature. A resume record past the chain's end is born finalized. Callers must not hold motionMu.
func (s *Server) installSplineChain(motion *creatureMotion, run *splineChainRun, now time.Time) {
	s.motionMu.Lock()
	replaceWithSplineRunLocked(motion, run)
	if run.NextIndex >= len(run.Links) {
		motion.SplineChain = nil
	}
	start := motion.SplineChain == run && !creatureHighestActive(motion, now)
	s.motionMu.Unlock()
	if start {
		s.initializeSplineChain(motion, run, now)
	}
}

// initializeSplineChain is SplineChainMovementGenerator::Initialize (SplineChainMovementGenerator.cpp:91-148). Callers must not hold motionMu.
func (s *Server) initializeSplineChain(motion *creatureMotion, run *splineChainRun, now time.Time) {
	run.Initialized = true
	if run.NextIndex >= len(run.Links) {
		run.NextAt = time.Time{}
		return
	}
	link := run.Links[run.NextIndex]
	if run.NextFirstWP == 0 || len(link.Points) < 2 {
		s.sendSplineChainLink(motion, run, now)
		return
	}
	s.sendSplineChainPath(motion, run, link.Velocity, link.Points[min(run.NextFirstWP, len(link.Points)-1)-1:], now)
	run.NextFirstWP = 0
	run.NextIndex++
	if run.NextAt = (time.Time{}); run.NextIndex < len(run.Links) {
		run.NextAt = now.Add(time.Duration(max(run.ResumeMs, 1)) * time.Millisecond)
	}
}

// sendSplineChainPath is SplineChainMovementGenerator::SendPathSpline (SplineChainMovementGenerator.cpp:49-66) and returns the spline duration, 0 when validation fails. The generator ignores speed changes, so the launch velocity is banked.
func (s *Server) sendSplineChainPath(motion *creatureMotion, run *splineChainRun, velocity float32, points []splineChainPoint, now time.Time) uint32 {
	path := make([]pathVec, len(points))
	for i, point := range points {
		path[i] = pathVec{point.X, point.Y, point.Z}
	}
	if velocity <= 0 {
		velocity = creatureSplineVelocityExplicit(motion, run.Walk)
	}
	if !s.launchCreaturePolySpline(motion, path, run.Walk, movementGeneratorSplineChain, 0, false, velocity, now, velocity) {
		return 0
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion.ScriptMovePointID = run.PointID
	return uint32(motion.MoveEnds.Sub(now).Milliseconds())
}

// sendSplineChainLink is SplineChainMovementGenerator::SendSplineFor (SplineChainMovementGenerator.cpp:68-89) plus the caller's index advance: the wait scales with the actual over the expected duration, and one that scales to nothing ends the chain with this link.
func (s *Server) sendSplineChainLink(motion *creatureMotion, run *splineChainRun, now time.Time) {
	link := run.Links[run.NextIndex]
	wait := max(link.MsUntilNext, 1)
	if actual := s.sendSplineChainPath(motion, run, link.Velocity, link.Points, now); actual != link.ExpectedDurationMs && link.ExpectedDurationMs > 0 {
		wait = uint32(float64(actual) / float64(link.ExpectedDurationMs) * float64(wait))
	}
	run.NextIndex++
	if run.NextAt = (time.Time{}); wait > 0 && run.NextIndex < len(run.Links) {
		run.NextAt = now.Add(time.Duration(wait) * time.Millisecond)
	}
}

// stepSplineChain is SplineChainMovementGenerator::Update with Deactivate, Reset and Finalize (SplineChainMovementGenerator.cpp:150-211). It returns true once the chain finished and informed. Callers must not hold motionMu.
func (s *Server) stepSplineChain(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	s.motionMu.Lock()
	run := motion.SplineChain
	if run == nil {
		s.motionMu.Unlock()
		return false
	}
	if creatureHighestActive(motion, now) {
		// A held generic generator never restarts (GenericMovementGenerator.cpp:37-43).
		if run.Cyclic {
			motion.SplineChain = nil
		}
		run.Suspended = run.Initialized
		s.motionMu.Unlock()
		if run.Cyclic {
			s.stopAbandonedCircle(motion)
		}
		return false
	}
	// UnitAI::AttackStart (UnitAI.cpp:29-40): a new victim's MoveChase replaces the chain.
	if !motion.InCombat || motion.TargetGUID == 0 {
		run.VictimGUID = 0
	} else if motion.TargetGUID != run.VictimGUID && !motion.NoCombatMovement {
		motion.SplineChain = nil
		s.motionMu.Unlock()
		if run.Cyclic {
			s.stopAbandonedCircle(motion)
		}
		return false
	}
	flying, reset := motion.Moving && now.Before(motion.MoveEnds), run.Suspended
	run.Suspended = false
	s.motionMu.Unlock()
	if run.Cyclic {
		return false
	}
	if reset {
		s.stopCreatureSpline(motion)
	}
	if reset || !run.Initialized {
		s.initializeSplineChain(motion, run, now)
		return false
	}
	if !run.NextAt.IsZero() {
		if !now.Before(run.NextAt) {
			s.sendSplineChainLink(motion, run, now)
		}
		return false
	}
	if flying {
		return false
	}
	s.motionMu.Lock()
	motion.SplineChain, motion.ScriptMoveType, motion.ScriptMovePointID, motion.ScriptMoveExplicitSpeed = nil, 0, 0, 0
	s.motionMu.Unlock()
	s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorSplineChain), run.PointID)
	s.smartMovementInform(ctx, motion, movementGeneratorSplineChain, run.PointID)
	return true
}

// moveCirclePath is MotionMaster::MoveCirclePath (MotionMaster.cpp:827-865): one
// cyclic spline over the live position and stepCount points around the circle,
// run by a generic generator until something replaces it.
func (s *Server) moveCirclePath(ctx context.Context, motion *creatureMotion, centerX, centerY, centerZ, radius float32, clockwise bool, stepCount uint8) bool {
	if s == nil || motion == nil || stepCount == 0 {
		return false
	}
	// Snapshot the launch state under the lock; the ground heights
	// below read .map files through Server.mapHeight and must not
	// run under motionMu. The install re-checks the snapshot so a
	// motion that moved or was relaunched mid-computation is not
	// clobbered with a stale circle.
	s.motionMu.Lock()
	storedX, storedY, storedZ := motion.X, motion.Y, motion.Z
	ox, oy, oz := creatureSplinePosition(motion, time.Now())
	mapID := motion.Map
	prevChain := motion.SplineChain
	// MotionMaster.cpp:851-856: the IsFlying branch sets SetFly +
	// SetCyclic + SetAnimation(Hover); the ground branch walks
	// (SetWalk(true)) with no flags. IsFlying is Unit.h:1644
	// (MOVEMENTFLAG_FLYING | MOVEMENTFLAG_DISABLE_GRAVITY), whose
	// Go twins are motion.Flying (the per-tick UpdateMovementFlags
	// fly leg) and motion.GravityDisabled (the DisableGravity leg)
	// — motion.CanFly is the template capability, not the flag, so
	// a grounded CanFly creature still takes the ground branch,
	// the way C++ clears both flags out of air. The ground branch
	// walks: speed is the walk speed and the run carries Walk so
	// the chain link's mode packet walks too.
	flying := motion.Flying || motion.GravityDisabled
	hoverOffset := float32(0)
	if motion.Hovering {
		hoverOffset = motion.HoverHeight
	}
	collisionHeight := creatureCollisionHeightOrDefault(s, motion)
	walk := !flying || motion.Walking
	speed := creatureSplineVelocity(motion, walk)
	if flying {
		speed = min(speed, 50) // MoveSplineInit.cpp:123
	}
	s.motionMu.Unlock()
	angle := math.Atan2(float64(oy-centerY), float64(ox-centerX))
	step := 2 * math.Pi / float64(stepCount)
	if clockwise {
		step = -step
	}
	points := make([]transportVector, 0, int(stepCount)+1)
	points = append(points, transportVector{x: ox, y: oy, z: oz})
	for i := uint8(0); i < stepCount; i++ {
		px := centerX + radius*float32(math.Cos(angle))
		py := centerY + radius*float32(math.Sin(angle))
		pz := centerZ
		if !flying {
			if ground, ok := s.worldObjectMapHeight(mapID, px, py, centerZ, collisionHeight, true, terrainDefaultHeightSearch); ok {
				pz = ground + hoverOffset
			}
		}
		points = append(points, transportVector{x: px, y: py, z: pz})
		angle += step
	}
	if speed < 0.001 {
		return false
	}
	flags := splineFlagCyclic | splineFlagEnterCycle
	if flying {
		flags |= legSplineFlags(false, true, animTierHover, false)
	}
	s.motionMu.Lock()
	if motion.X != storedX || motion.Y != storedY || motion.Z != storedZ || motion.SplineChain != prevChain {
		s.motionMu.Unlock()
		return false
	}
	replaceWithSplineRunLocked(motion, &splineChainRun{Cyclic: true})
	now := time.Now()
	sp := newMoveSpline(points, flags|creatureSplineStateFlags(motion), speed, creatureSplineHeading(motion, now), 0, now)
	motion.Spline = sp
	motion.Moving, motion.MoveEnds, motion.MoveVelocity, motion.ScriptMoveExplicitSpeed = true, now.Add(time.Duration(sp.length)*time.Millisecond), speed, speed
	motion.ScriptMoveFromKnown, motion.ScriptMovePath, motion.ScriptMoveParabolicAmp, motion.ScriptMoveFalling = false, nil, 0, false
	motion.ScriptMoveType, motion.ScriptMovePointID, motion.ScriptMoveAnimTier = movementGeneratorEffect, 0, animTierNone
	motion.ScriptMoveFinalOrient, motion.ScriptMoveFinalOrientKnown = 0, false
	motion.X, motion.Y, motion.Z = ox, oy, oz
	motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ = ox, oy, oz
	instanceID, guid, phase, transportGUID := motion.InstanceID, motion.GUID, motion.PhaseMask, motion.TransportGUID
	s.motionMu.Unlock()
	packet := sp.monsterMove(guid, transportGUID, s.monsterMoveTransportSeat(mapID, instanceID, guid, transportGUID))
	s.broadcastMonsterMovePacketInInstance(mapID, instanceID, guid, ox, oy, ox, oy, oz, walk, phase, transportGUID, packet)
	return true
}

// creatureCircling reports that the spline in flight is the cyclic one. The caller holds motionMu.
func creatureCircling(motion *creatureMotion) bool {
	return motion.Moving && motion.Spline != nil && motion.Spline.cyclic() && motion.ScriptMoveType == movementGeneratorEffect && motion.X == motion.ScriptMoveDestX && motion.Y == motion.ScriptMoveDestY && motion.Z == motion.ScriptMoveDestZ
}

// stopAbandonedCircle halts a cyclic spline whose generator is gone, on the server or only still on the clients; it would never end by itself. Callers must not hold motionMu.
func (s *Server) stopAbandonedCircle(motion *creatureMotion) {
	s.motionMu.Lock()
	circling, unsent := creatureCircling(motion), !motion.Moving && motion.Spline != nil && motion.Spline.cyclic()
	if circling {
		motion.ScriptMoveType, motion.ScriptMoveExplicitSpeed = 0, 0
	}
	mapID, instanceID, guid, phase, transportGUID := motion.Map, motion.InstanceID, motion.GUID, motion.PhaseMask, motion.TransportGUID
	x, y, z := motion.X, motion.Y, motion.Z
	s.motionMu.Unlock()
	if circling {
		s.stopCreatureSpline(motion)
	} else if unsent {
		s.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
	}
}

// stepCirclePath is Unit::UpdateSplineMovement (Unit.cpp:505-560) for a cyclic spline, with its SMSG_FLIGHT_SPLINE_SYNC every 5 seconds. A run whose spline was replaced or stopped ends here. Callers must not hold motionMu.
func (s *Server) stepCirclePath(motion *creatureMotion, now time.Time) {
	s.motionMu.Lock()
	run := motion.SplineChain
	cyclic := run != nil && run.Cyclic
	if !cyclic && (motion.Spline == nil || !motion.Spline.cyclic()) {
		s.motionMu.Unlock()
		return
	}
	if !cyclic || !creatureCircling(motion) {
		if cyclic {
			motion.SplineChain = nil
			// A facing turn replaced the spline, which ends the generator.
			if motion.Moving && motion.Spline != nil && !motion.Spline.cyclic() && motion.ScriptMoveType == movementGeneratorEffect && motion.ScriptMovePath == nil && !motion.ScriptMoveFromKnown {
				motion.MoveEnds = now
			}
		}
		s.motionMu.Unlock()
		s.stopAbandonedCircle(motion)
		return
	}
	sp := motion.Spline
	pos, orientation := sp.advance(now)
	relocated := unitRelocated(motion.X, motion.Y, motion.Z, pos.x, pos.y, pos.z)
	turned := motion.ScriptUnitState&unitStateCannotTurn == 0 && unitTurned(motion.Orientation, orientation)
	motion.X, motion.Y, motion.Z = pos.x, pos.y, pos.z
	motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ = pos.x, pos.y, pos.z
	if turned {
		motion.Orientation = orientation
	}
	motion.MoveEnds = sp.start.Add(time.Duration(sp.length) * time.Millisecond)
	sync, fraction := !now.Before(run.SplineSyncDue), float32(sp.timePassed(now))/float32(sp.length)
	if sync {
		run.SplineSyncDue = now.Add(5 * time.Second)
	}
	mapID, instanceID, guid, phase, onVehicle := motion.Map, motion.InstanceID, motion.GUID, motion.PhaseMask, motion.VehicleGUID != 0
	orientation = motion.Orientation
	s.motionMu.Unlock()
	if sync {
		s.broadcastFlightSplineSync(mapID, instanceID, pos.x, pos.y, guid, fraction, phase)
	}
	if relocated || turned {
		s.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
		s.relocatePassengers(mapID, instanceID, guid, pos.x, pos.y, pos.z, orientation)
	}
}
