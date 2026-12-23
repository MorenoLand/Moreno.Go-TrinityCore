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

// splineChainRun is a live SplineChainMovementGenerator, or the point walker of a MoveCirclePath when Cyclic is set.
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

	Cyclic       bool
	EnteredCycle bool
	PointIndex   int // next circle point to send
	Flying       bool
	AnimTier     int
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
	s.installSplineChain(motion, &splineChainRun{Links: chain, PointID: pointID, Walk: walk, AnimTier: animTierNone}, time.Now())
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
	s.installSplineChain(motion, &splineChainRun{Links: info.Chain, PointID: info.PointID, Walk: info.IsWalkMode, NextIndex: int(info.SplineIndex), NextFirstWP: int(info.PointIndex), ResumeMs: info.TimeToNext, AnimTier: animTierNone}, now)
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
		return false
	}
	// UnitAI::AttackStart (UnitAI.cpp:29-40): a new victim's MoveChase replaces the chain.
	if !motion.InCombat || motion.TargetGUID == 0 {
		run.VictimGUID = 0
	} else if motion.TargetGUID != run.VictimGUID && !motion.NoCombatMovement {
		motion.SplineChain = nil
		s.motionMu.Unlock()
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

// sendCirclePoint sends the next point of a cyclic run. A failed launch ends the run.
func (s *Server) sendCirclePoint(motion *creatureMotion) bool {
	s.motionMu.Lock()
	run := motion.SplineChain
	if run == nil || !run.Cyclic || run.PointIndex >= len(run.Links[0].Points) {
		s.motionMu.Unlock()
		return false
	}
	pt, speed := run.Links[0].Points[run.PointIndex], run.Links[0].Velocity
	s.motionMu.Unlock()
	if s.launchCreatureScriptSplineSpeed(motion, pt.X, pt.Y, pt.Z, run.Walk, movementGeneratorSplineChain, 0, true, speed, run.Flying, run.AnimTier, false, speed, 0, false) {
		return true
	}
	s.motionMu.Lock()
	if motion.SplineChain == run {
		motion.SplineChain = nil
	}
	s.motionMu.Unlock()
	return false
}

// splineChainClosedLength is the closed-loop length of a chain link's
// points: consecutive segments plus the closing segment from the last
// point back to the first, the length a cyclic spline traverses per
// revolution.
func splineChainClosedLength(points []splineChainPoint) float64 {
	if len(points) < 2 {
		return 0
	}
	total := float64(0)
	for i := 1; i < len(points); i++ {
		total += distance3D(points[i-1].X, points[i-1].Y, points[i-1].Z, points[i].X, points[i].Y, points[i].Z)
	}
	total += distance3D(points[len(points)-1].X, points[len(points)-1].Y, points[len(points)-1].Z, points[0].X, points[0].Y, points[0].Z)
	return total
}

// moveCirclePath is MotionMaster::MoveCirclePath
// (MotionMaster.cpp:827-865): a GenericMovementGenerator
// (EFFECT_MOTION_TYPE 16) whose spline is the owner's current
// position followed by stepCount points around the circle
// (center + radius at angle, step 2*PI/stepCount, clockwise
// negated), SetCyclic so it loops until superseded. Go walks it
// as a single-link cyclic spline-chain run: landCirclePoint
// sends one point at a time and wraps to point 0 at the end with
// no wait and no inform, matching the C++ cyclic spline. The
// flying branch takes the passed z; the ground branch takes
// GetMapHeight(x, y, z) + GetHoverOffset() per point (the search
// origin lifts by the creature's collision height, and the hover
// offset is HoverHeight while the HOVER flag is set, Unit.h:1648).
// After the first
// revolution the owner's starting point is removed and the
// velocity re-derived to preserve the first cycle's duration
// (MoveSpline.cpp:290-330, the enter-cycle arm in
// landCirclePoint). All in-tree callers fly (quel_delar sword,
// malygos phase 3, yogg-saron). Speed is the Launch-selected
// velocity (creatureSplineVelocity): the flying branch's SetFly
// only sets the spline flying flag (MoveSplineInit.h:146) — the
// velocity still comes from SelectSpeedType, which for creatures
// never takes the FLYING leg (player-only flag), so the circle
// runs at MOVE_RUN, not the flight speed. A non-chain launch
// supersedes the run (the LAND
// leg's MoveLand); StopMoving alone does not clear a chain run
// (the standing MoveClear collapse delta), so callers halt a
// circle with a fresh launch. stepCount 0 or radius <= 0 fails
// validation with no spline, like the sub-0.001 speed leg.
func (s *Server) moveCirclePath(ctx context.Context, motion *creatureMotion, centerX, centerY, centerZ, radius float32, clockwise bool, stepCount uint8) bool {
	if s == nil || motion == nil || stepCount == 0 || radius <= 0 {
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
	// MoveSplineInit::Launch (MoveSplineInit.cpp:123) caps the velocity at
	// 50 for a flying-flag spline — min(velocity, catmullrom||flying ? 50 :
	// max(28, run*4)) — and MoveCirclePath sets that flag only on the
	// flying branch (MotionMaster.cpp:851-855, SetFly). The non-flying
	// leg caps at max(28, run*4), which the walk speed never exceeds, so
	// only a flying circle can bind: a script-set MOVE_RUN rate can push
	// a flying circle's run speed past 50, where C++ clamps the spline
	// and Go previously did not.
	if flying && speed > 50 {
		speed = 50
	}
	s.motionMu.Unlock()
	angle := math.Atan2(float64(oy-centerY), float64(ox-centerX))
	step := 2 * math.Pi / float64(stepCount)
	if clockwise {
		step = -step
	}
	// C++ pushes the owner's current position first — it is removed
	// after the first cycle by the enter-cycle arm, so the run's
	// point 0 is the pre-cycle position, not a circle point.
	points := make([]splineChainPoint, 0, int(stepCount)+1)
	points = append(points, splineChainPoint{X: ox, Y: oy, Z: oz})
	for i := uint8(0); i < stepCount; i++ {
		px := centerX + radius*float32(math.Cos(angle))
		py := centerY + radius*float32(math.Sin(angle))
		pz := centerZ
		if !flying {
			if ground, ok := s.worldObjectMapHeight(mapID, px, py, centerZ, collisionHeight, true, terrainDefaultHeightSearch); ok {
				pz = ground + hoverOffset
			}
		}
		points = append(points, splineChainPoint{X: px, Y: py, Z: pz})
		angle += step
	}
	animTier := animTierNone
	if flying {
		animTier = animTierHover
	}
	s.motionMu.Lock()
	if motion.X != storedX || motion.Y != storedY || motion.Z != storedZ || motion.SplineChain != prevChain {
		s.motionMu.Unlock()
		return false
	}
	run := &splineChainRun{
		Links:    []splineChainLink{{Velocity: speed, Points: points}},
		Cyclic:   true,
		Walk:     walk,
		Flying:   flying,
		AnimTier: animTier,
	}
	replaceWithSplineRunLocked(motion, run)
	s.motionMu.Unlock()
	return s.sendCirclePoint(motion)
}

// landCirclePoint sends the next point of a cyclic run and wraps at the last one. A landing off the stamped destination means the circle was superseded, so the run clears without informing.
func (s *Server) landCirclePoint(motion *creatureMotion) {
	s.motionMu.Lock()
	run := motion.SplineChain
	if run == nil || !run.Cyclic {
		s.motionMu.Unlock()
		return
	}
	if motion.X != motion.ScriptMoveDestX || motion.Y != motion.ScriptMoveDestY || motion.Z != motion.ScriptMoveDestZ {
		motion.SplineChain = nil
		motion.ScriptMoveType, motion.ScriptMovePointID, motion.ScriptMoveExplicitSpeed, motion.ScriptMoveAnimTier = 0, 0, 0, animTierNone
		motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ = 0, 0, 0
		s.motionMu.Unlock()
		return
	}
	run.PointIndex++
	if link := &run.Links[0]; run.PointIndex >= len(link.Points) {
		run.PointIndex = 0
		// MoveSpline::_updateState enter-cycle arm
		// (MoveSpline.cpp:290-330): after the first full cycle
		// the spline's first point — the owner's pre-cycle
		// position — is removed, and the velocity is
		// re-derived so the new cycle keeps the first cycle's
		// duration (new length / old duration, i.e. the old
		// velocity scaled by new/old loop length). Later
		// revolutions keep that velocity: the point is already
		// gone, so there is nothing left to remove.
		if !run.EnteredCycle {
			run.EnteredCycle = true
			if oldLen := splineChainClosedLength(link.Points); len(link.Points) > 1 && oldLen > 0 {
				link.Points = link.Points[1:]
				if newLen := splineChainClosedLength(link.Points); newLen > 0 {
					link.Velocity *= float32(newLen / oldLen)
				}
			}
		}
	}
	s.motionMu.Unlock()
	s.sendCirclePoint(motion)
}

// sendCyclicSplineSync is the cyclic arm of Unit::UpdateSplineMovement
// (Unit.cpp:505-535): while a cyclic spline runs, m_splineSyncTimer fires
// every 5s and SMSG_FLIGHT_SPLINE_SYNC (WriteSplineSync: timePassed /
// Duration, MovementPacketBuilder.cpp:187-190) goes to the set. Go has no
// per-tick spline update — the client interpolates and the server snaps at
// landing — so the sync rides the step tick's mid-flight branch, next to
// stepSplineChain. Only cyclic runs send (MoveCirclePath is the only
// cyclic spline in Go); the fraction is the in-flight link's progress,
// derived from the stamped endpoints and velocity exactly like
// creatureSplinePosition's u. The timer starts due (TimeTracker default
// expiry 0, Timer.h:118), so the first sync fires on the first tick after
// the run starts, then every 5s.
func (s *Server) sendCyclicSplineSync(motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	run := motion.SplineChain
	if run == nil || !run.Cyclic || !motion.Moving || now.Before(run.SplineSyncDue) {
		s.motionMu.Unlock()
		return
	}
	fraction := float32(0)
	totalDist := distance3D(motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ, motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ)
	if totalDist > 0 && motion.MoveVelocity > 0 {
		totalDur := totalDist / float64(motion.MoveVelocity)
		remaining := float64(motion.MoveEnds.Sub(now)) / float64(time.Second)
		fraction = float32(1 - remaining/totalDur)
		if fraction < 0 {
			fraction = 0
		}
		if fraction > 1 {
			fraction = 1
		}
	}
	run.SplineSyncDue = now.Add(5 * time.Second)
	mapID, instanceID, guid, phase := motion.Map, motion.InstanceID, motion.GUID, motion.PhaseMask
	x, y := motion.X, motion.Y
	s.motionMu.Unlock()
	s.broadcastFlightSplineSync(mapID, instanceID, x, y, guid, fraction, phase)
}
