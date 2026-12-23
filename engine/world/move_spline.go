package world

import (
	"math"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// MoveSplineFlag bits (MoveSplineFlag.h:29-74) beside the ones in creatures.go.
const (
	splineFlagFinalAngle     uint32 = 0x00020000
	splineFlagCatmullrom     uint32 = 0x00040000
	splineFlagCyclic         uint32 = 0x00080000
	splineFlagEnterCycle     uint32 = 0x00100000
	splineFlagsSmooth               = splineFlagFlying | splineFlagCatmullrom
	splineFlagsNoMonsterMove uint32 = 0x000381FF // Mask_No_Monster_Move
)

// splineIDSource is splineIdGen, the id source shared by every launch and stop.
var splineIDSource uint32

func nextSplineID() uint32 { return atomic.AddUint32(&splineIDSource, 1) }

// moveSpline is Movement::MoveSpline: the vertices including the virtual end
// points, and the segment timestamps in milliseconds when it is stepped.
type moveSpline struct {
	id, flags   uint32
	facing      float32
	accel       float32
	orientation float32 // initialOrientation, the direction of the first virtual point
	velocity    float32
	length      int32 // Duration()
	points      []transportVector
	times       []int32
	offset      int
	seg         int
	done        bool
	start       time.Time
}

// newMoveSpline is MoveSpline::Initialize (MoveSpline.cpp:159-190) with
// CommonInitializer timestamps.
func newMoveSpline(controls []transportVector, flags uint32, velocity, orientation float32, offset int, now time.Time) *moveSpline {
	sp := &moveSpline{id: nextSplineID(), flags: flags, orientation: orientation, offset: offset, start: now}
	sp.setPoints(controls)
	sp.setTimes(velocity)
	return sp
}

func splineControls(points []pathVec) []transportVector {
	controls := make([]transportVector, len(points))
	for i, p := range points {
		controls[i] = transportVector{x: p.X, y: p.Y, z: p.Z}
	}
	return controls
}

// newLegSpline is the spline of a leg its launcher already timed.
func newLegSpline(points []pathVec, flags, duration uint32) *moveSpline {
	controls := splineControls(points)
	sp := &moveSpline{id: nextSplineID(), flags: flags, length: int32(duration), orientation: float32(math.Atan2(float64(points[1].Y-points[0].Y), float64(points[1].X-points[0].X)))}
	sp.setPoints(controls)
	return sp
}

// curved reports a leg timed and followed along its Catmull-Rom curve.
func (sp *moveSpline) curved() bool {
	return sp != nil && sp.times != nil && sp.flags&splineFlagsSmooth != 0 && !sp.cyclic()
}

// endsAt reports whether the path ends at a point.
func (sp *moveSpline) endsAt(x, y, z float32) bool {
	return sp.points[len(sp.points)-2] == transportVector{x: x, y: y, z: z}
}

func (sp *moveSpline) cyclic() bool { return sp.flags&splineFlagCyclic != 0 }

// setPoints is SplineBase::InitCatmullRom (Spline.cpp:235-268), which linear
// splines use too.
func (sp *moveSpline) setPoints(controls []transportVector) {
	n, first := len(controls), controls[0]
	first.x -= float32(math.Cos(float64(sp.orientation)))
	first.y -= float32(math.Sin(float64(sp.orientation)))
	tail := []transportVector{controls[n-1]}
	if sp.cyclic() {
		loop := 1
		if sp.flags&splineFlagEnterCycle == 0 {
			loop, first = 0, controls[n-1]
		}
		tail = []transportVector{controls[loop], controls[(loop+1)%n]}
	}
	sp.points = append(append([]transportVector{first}, controls...), tail...)
}

// setTimes is MoveSpline::init_spline's initLengths (MoveSpline.cpp:104-157).
func (sp *moveSpline) setTimes(velocity float32) {
	segments := len(sp.points) - 3
	sp.velocity = velocity
	sp.times = make([]int32, segments+1)
	elapsed := int32(1)
	for i := range segments {
		elapsed = int32(float32(elapsed) + sp.segmentLength(i)*(1000/velocity))
		sp.times[i+1] = elapsed
	}
	sp.length = elapsed
}

func (sp *moveSpline) segmentLength(seg int) float32 {
	p := sp.points[seg : seg+4]
	if sp.flags&splineFlagsSmooth != 0 {
		return transportCatmullRomLength(p[0], p[1], p[2], p[3])
	}
	d := transportVectorSub(p[2], p[1])
	return float32(math.Sqrt(float64(d.x*d.x + d.y*d.y + d.z*d.z)))
}

// pathIndex is MoveSpline::currentPathIdx (MoveSpline.cpp:359-365).
func (sp *moveSpline) pathIndex() int {
	index := sp.offset + sp.seg
	if sp.done {
		index++
	}
	if sp.cyclic() {
		index %= len(sp.times) - 1
	}
	return index
}

// timePassed is MoveSpline::timePassed at now.
func (sp *moveSpline) timePassed(now time.Time) int32 {
	return int32(min(max(now.Sub(sp.start).Milliseconds(), 0), int64(sp.length)))
}

// advance is MoveSpline::updateState and ComputePosition: it moves the segment
// index up to now and returns the position with the travel direction.
func (sp *moveSpline) advance(now time.Time) (transportVector, float32) {
	if cycle, passed := time.Duration(sp.length)*time.Millisecond, now.Sub(sp.start); sp.cyclic() && passed >= cycle {
		passed %= cycle
		sp.seg = 0
		sp.dropEntryPoint()
		passed %= time.Duration(sp.length) * time.Millisecond
		sp.start = now.Add(-passed)
	}
	elapsed, last := sp.timePassed(now), len(sp.times)-2
	for !sp.done && elapsed >= sp.times[sp.seg+1] {
		if sp.seg == last {
			sp.done = true
		} else {
			sp.seg++
		}
	}
	return sp.at(sp.seg, elapsed)
}

// segmentAt is the segment a time falls in.
func (sp *moveSpline) segmentAt(elapsed int32) int {
	seg := 0
	for seg < len(sp.times)-2 && elapsed >= sp.times[seg+1] {
		seg++
	}
	return seg
}

// at is MoveSpline::ComputePosition (MoveSpline.cpp:27-66) before the
// elevation legs.
func (sp *moveSpline) at(seg int, elapsed int32) (transportVector, float32) {
	u := float32(1)
	if length := sp.times[seg+1] - sp.times[seg]; length > 0 {
		u = float32(elapsed-sp.times[seg]) / float32(length)
	}
	p := sp.points[seg : seg+4]
	if sp.flags&splineFlagsSmooth == 0 {
		d := transportVectorSub(p[2], p[1])
		return transportVector{x: p[1].x + d.x*u, y: p[1].y + d.y*u, z: p[1].z + d.z*u}, normalizeOrientation(float32(math.Atan2(float64(d.y), float64(d.x))))
	}
	d := transportCatmullRomDerivative(p[0], p[1], p[2], p[3], u)
	return transportCatmullRom(p[0], p[1], p[2], p[3], u), normalizeOrientation(float32(math.Atan2(float64(d.y), float64(d.x))))
}

// dropEntryPoint is the enter-cycle arm of MoveSpline::_updateState
// (MoveSpline.cpp:290-330): the launch position leaves the loop after the first
// cycle and the velocity changes to keep that cycle's duration.
func (sp *moveSpline) dropEntryPoint() {
	if sp.flags&splineFlagEnterCycle == 0 {
		return
	}
	sp.flags &^= splineFlagEnterCycle
	controls := sp.points[2 : len(sp.points)-2]
	if len(controls) < 2 {
		return
	}
	loop := moveSpline{flags: sp.flags, orientation: sp.orientation}
	loop.setPoints(controls)
	loop.setTimes(1)
	if velocity := float32(loop.length) / float32(sp.length); velocity >= 0.001 {
		loop.setTimes(velocity)
		sp.points, sp.times, sp.length, sp.velocity = loop.points, loop.times, loop.length, velocity
	}
}

func writeSplineVector(b *protocol.Buffer, v transportVector) {
	b.WriteF32(v.x)
	b.WriteF32(v.y)
	b.WriteF32(v.z)
}

// monsterMove is the launch packet of MoveSplineInit::Launch
// (MoveSplineInit.cpp:128-140) with PacketBuilder::WriteMonsterMove
// (MovementPacketBuilder.cpp:44-145).
func (sp *moveSpline) monsterMove(guid, transportGUID uint64, seat int8) []byte {
	b := protocol.NewBuffer(64 + 12*len(sp.points))
	b.WritePackedGUID(guid)
	if transportGUID != 0 {
		b.WritePackedGUID(transportGUID)
		b.WriteI8(seat)
	}
	b.WriteU8(0) // MOVEMENTFLAG2_UNK7
	writeSplineVector(b, sp.points[1])
	b.WriteU32(sp.id)
	if sp.flags&splineFlagFinalAngle != 0 {
		b.WriteU8(4) // MonsterMoveFacingAngle
		b.WriteF32(sp.facing)
	} else {
		b.WriteU8(0) // MonsterMoveNormal
	}
	b.WriteU32(sp.flags &^ splineFlagsNoMonsterMove)
	if sp.flags&splineFlagAnimation != 0 {
		b.WriteU8(uint8(sp.flags))
		b.WriteU32(0) // effect_start_time
	}
	b.WriteU32(uint32(sp.length))
	if sp.flags&splineFlagParabolic != 0 {
		b.WriteF32(sp.accel)
		b.WriteU32(0) // effect_start_time
	}
	if sp.flags&splineFlagsSmooth != 0 {
		count := len(sp.points) - 3
		if sp.cyclic() {
			count--
		}
		b.WriteU32(uint32(count))
		for _, p := range sp.points[2 : 2+count] {
			writeSplineVector(b, p)
		}
		return b.Bytes()
	}
	path := sp.points[1:]
	last := len(sp.points) - 3
	b.WriteU32(uint32(last))
	writeSplineVector(b, path[last])
	middle := transportVector{x: (path[0].x + path[last].x) / 2, y: (path[0].y + path[last].y) / 2, z: (path[0].z + path[last].z) / 2}
	for _, p := range path[1:max(last, 1)] {
		appendPackXYZ(b, middle.x-p.x, middle.y-p.y, middle.z-p.z)
	}
	return b.Bytes()
}

// writeCreate is PacketBuilder::WriteCreate (MovementPacketBuilder.cpp:147-185),
// the create-block leg of a unit with MOVEMENTFLAG_SPLINE_ENABLED.
func (sp *moveSpline) writeCreate(b *protocol.Buffer, now time.Time) {
	b.WriteU32(sp.flags)
	if sp.flags&splineFlagFinalAngle != 0 {
		b.WriteF32(sp.facing)
	}
	b.WriteU32(uint32(sp.timePassed(now)))
	b.WriteU32(uint32(sp.length))
	b.WriteU32(sp.id)
	b.WriteF32(1) // duration_mod
	b.WriteF32(1) // duration_mod_next
	b.WriteF32(sp.accel)
	b.WriteU32(0) // effect_start_time
	b.WriteU32(uint32(len(sp.points)))
	for _, p := range sp.points {
		writeSplineVector(b, p)
	}
	if sp.flags&splineFlagsSmooth != 0 {
		b.WriteU8(1) // ModeCatmullrom
	} else {
		b.WriteU8(0) // ModeLinear
	}
	if sp.cyclic() {
		writeSplineVector(b, transportVector{})
	} else {
		writeSplineVector(b, sp.points[len(sp.points)-2])
	}
}

// splineMovementFlags are the movement flag changes of MoveSplineInit::Launch
// (MoveSplineInit.cpp:95-104).
func splineMovementFlags(flags uint32) uint32 {
	flags = flags&^movementBackward | movementSplineEnabled | movementForward
	if flags&movementRoot != 0 {
		flags &^= maskMoving
	}
	return flags
}

// splineStateFlags are the state bits the MoveSplineInit constructor mixes into
// every spline (MoveSplineInit.cpp:196-199).
func splineStateFlags(movementFlags uint32, canSwim bool) uint32 {
	flags := uint32(0)
	if canSwim {
		flags |= splineFlagCanSwim
	}
	if movementFlags&(movementCanFly|movementDisableGravity) != 0 {
		flags |= splineFlagFlying
	}
	return flags
}

// creatureSplineStateFlags is splineStateFlags for a creature. The caller holds motionMu.
func creatureSplineStateFlags(motion *creatureMotion) uint32 {
	flags, _ := debugCreatureMovementFlags(motion)
	return splineStateFlags(flags, creatureCanSwimMotion(motion))
}

func (s *session) splineStateFlags() uint32 {
	info, _ := s.lastMovementInfoSnapshot()
	return splineStateFlags(info.Flags, playerCanSwim(s.player.UnitFlags, s.player.UnitFlags2))
}

// timeCreatureLeg is MoveSpline::Duration for a leg about to launch from the
// creature's live point. A flying creature's leg follows the curve its spline
// stores here. The caller holds motionMu and has not stamped the leg yet.
func timeCreatureLeg(motion *creatureMotion, points []pathVec, speed float32, now time.Time) uint32 {
	if flags := creatureSplineStateFlags(motion); flags&splineFlagsSmooth != 0 {
		motion.Spline = newMoveSpline(splineControls(points), flags, speed, creatureSplineHeading(motion, now), 0, now)
		return uint32(motion.Spline.length)
	}
	motion.Spline = nil
	return splinePathDurationMs(points, speed)
}

// timePlayerLeg is timeCreatureLeg for a player.
func (s *session) timePlayerLeg(points []pathVec, speed float32, now time.Time) uint32 {
	if flags := s.splineStateFlags(); flags&splineFlagsSmooth != 0 {
		sp := newMoveSpline(splineControls(points), flags, speed, s.player.Orientation, 0, now)
		s.legSpline.Store(sp)
		return uint32(sp.length)
	}
	s.legSpline.Store(nil)
	return splinePathDurationMs(points, speed)
}

// creatureCurve returns the curve a flying creature's leg follows and the time
// passed on it, or nil. A speed change rescales the time left. The caller holds
// motionMu.
func creatureCurve(motion *creatureMotion, now time.Time) (*moveSpline, int32) {
	sp := motion.Spline
	if !sp.curved() || !motion.Moving || !now.Before(motion.MoveEnds) || motion.ScriptMoveFalling || !sp.endsAt(motion.X, motion.Y, motion.Z) {
		return nil, 0
	}
	left := float64(motion.MoveEnds.Sub(now).Milliseconds()) * float64(motion.MoveVelocity/sp.velocity)
	return sp, int32(max(float64(sp.length)-left, 0))
}

// withLaunch returns a timed leg with its launch arguments, or nil when it is
// not the leg being launched.
func (sp *moveSpline) withLaunch(points []pathVec, flags, duration uint32, facing, accel float32) *moveSpline {
	if end := points[len(points)-1]; !sp.curved() || flags&splineFlagFalling != 0 || sp.length != int32(duration) || !sp.endsAt(end.X, end.Y, end.Z) {
		return nil
	}
	leg := *sp
	leg.flags, leg.facing, leg.accel = leg.flags|flags, facing, accel
	return &leg
}

// launchLegSpline builds the spline of a leg whose launcher already stamped its
// movement state, and stores it for the create blocks of later viewers.
func (s *Server) launchLegSpline(mapID, instanceID uint32, guid uint64, points []pathVec, flags, duration uint32, facing, accel float32) *moveSpline {
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		sess := s.findSessionByGUID(guid)
		if sess != nil && sess.player != nil {
			flags |= sess.splineStateFlags()
		}
		var sp *moveSpline
		if sess != nil {
			sp = sess.legSpline.Load().withLaunch(points, flags, duration, facing, accel)
		}
		if sp == nil {
			sp = finishLegSpline(points, flags, duration, facing, accel)
			sp.start = time.Now()
		}
		if sess != nil {
			sess.legSpline.Store(sp)
		}
		return sp
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	sp := motion.Spline.withLaunch(points, flags, duration, facing, accel)
	if sp == nil {
		sp = finishLegSpline(points, flags|creatureSplineStateFlags(motion), duration, facing, accel)
	}
	sp.start = motion.MoveEnds.Add(-time.Duration(duration) * time.Millisecond)
	motion.Spline = sp
	return sp
}

// clearCreatureSpline drops the stored spline of a creature whose stop packet goes out.
func (s *Server) clearCreatureSpline(mapID, instanceID uint32, guid uint64) {
	s.motionMu.Lock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		motion.Spline = nil
	}
	s.motionMu.Unlock()
}

// finishLegSpline applies the flag exclusions of MoveSplineFlag::EnableFalling
// (MoveSplineFlag.h:96) and the facing and parabolic arguments.
func finishLegSpline(points []pathVec, flags, duration uint32, facing, accel float32) *moveSpline {
	if flags&splineFlagFalling != 0 {
		flags &^= splineFlagFlying
	}
	sp := newLegSpline(points, flags, duration)
	sp.facing, sp.accel = facing, accel
	return sp
}

// legSplineFlags are the launch arguments of a broadcast helper as spline flags.
func legSplineFlags(hasFacing, flying bool, animTier int, transportExit bool) uint32 {
	flags := uint32(0)
	if hasFacing {
		flags |= splineFlagFinalAngle
	}
	if flying {
		flags |= splineFlagFlying
	}
	if transportExit {
		flags |= splineFlagTransportExit
	}
	if animTier >= 0 {
		flags |= splineFlagAnimation | uint32(animTier)
	}
	return flags
}

// creatureCreateSpline returns the spline a create block carries for a creature
// in motion, or nil. A transport passenger's packets hold world positions, so it
// has none. The caller holds motionMu.
func creatureCreateSpline(motion *creatureMotion, now time.Time) *moveSpline {
	if motion.Spline == nil || !motion.Moving || !now.Before(motion.MoveEnds) || creatureTransGUID(motion) != 0 {
		return nil
	}
	sp := *motion.Spline
	if sp.cyclic() {
		if !creatureCircling(motion) {
			return nil
		}
		return &sp
	}
	if !sp.endsAt(motion.X, motion.Y, motion.Z) {
		return nil
	}
	// A speed change moves MoveEnds of a leg in flight.
	sp.length = int32(motion.MoveEnds.Sub(sp.start).Milliseconds())
	return &sp
}

// createSpline is creatureCreateSpline for a player: the taxi flight or the
// script leg in flight.
func (s *session) createSpline(now time.Time) *moveSpline {
	if s == nil || s.player == nil || playerTransGUID(s.player) != 0 {
		return nil
	}
	s.taxiMu.Lock()
	flight, spline := s.inFlight && s.taxiFlight != nil, (*moveSpline)(nil)
	if flight && !s.taxiFlight.pending && !s.taxiFlight.switching && s.taxiFlight.spline != nil && !s.taxiFlight.spline.done {
		sp := *s.taxiFlight.spline
		spline = &sp
	}
	s.taxiMu.Unlock()
	if flight {
		return spline
	}
	sp := s.legSpline.Load()
	if _, moving := s.playerScriptMoveTypeNow(); !moving || sp == nil || sp.timePassed(now) >= sp.length {
		return nil
	}
	return sp
}
