package world

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	taxiFlightSpeed         = 32.0    // PLAYER_FLIGHT_SPEED (FlightPathMovementGenerator.cpp:31)
	taxiSkipPointDistanceSq = 40 * 40 // SKIP_SPLINE_POINT_DISTANCE_SQ (:30)
	taxiSplineFlagFlying    = 0x00002000
)

// taxiSplineIDSource hands out SMSG_MONSTER_MOVE spline ids.
var taxiSplineIDSource uint32

// taxiSwitch is a _pointsForPathSwitch entry: the merged-path index a hop ends
// at and that hop's discounted price.
type taxiSwitch struct{ pathIndex, cost uint32 }

// taxiFlight is a FlightPathMovementGenerator with the PlayerTaxi destination
// deque it consumes; the mutable fields are guarded by session.taxiMu.
type taxiFlight struct {
	faction   uint32
	nodes     []uint32
	switches  []taxiSwitch
	points    []wotlk.TaxiSplinePoint
	current   int
	pending   bool // MOVEMENTGENERATOR_FLAG_INITIALIZATION_PENDING
	switching bool // map change under way until the worldport ack
	spline    *taxiSpline
}

// taxiSpline is the MoveSpline of a flight: Catmull-Rom vertices including both
// virtual end points, with the cumulative segment timestamps in milliseconds.
type taxiSpline struct {
	id     uint32
	points []transportVector
	times  []int32
	offset int
	seg    int
	done   bool
	start  time.Time
}

// newTaxiSpline is MoveSpline::init_spline (MoveSpline.cpp:122-157) in
// Catmull-Rom mode with CommonInitializer timestamps.
func newTaxiSpline(controls []transportVector, orientation float32, offset int, now time.Time) *taxiSpline {
	n := len(controls)
	sp := &taxiSpline{id: atomic.AddUint32(&taxiSplineIDSource, 1), offset: offset, start: now, times: make([]int32, n)}
	first := controls[0]
	first.x -= float32(math.Cos(float64(orientation)))
	first.y -= float32(math.Sin(float64(orientation)))
	sp.points = append(append([]transportVector{first}, controls...), controls[n-1])
	elapsed := int32(1)
	for i := 0; i < n-1; i++ {
		p := sp.points[i : i+4]
		elapsed = int32(float32(elapsed) + transportCatmullRomLength(p[0], p[1], p[2], p[3])*(1000/taxiFlightSpeed))
		sp.times[i+1] = elapsed
	}
	return sp
}

func (sp *taxiSpline) duration() int32 { return sp.times[len(sp.times)-1] }

// pathIndex is MoveSpline::currentPathIdx (MoveSpline.cpp:359-365).
func (sp *taxiSpline) pathIndex() int {
	if sp.done {
		return sp.offset + sp.seg + 1
	}
	return sp.offset + sp.seg
}

// advance is MoveSpline::updateState and ComputePosition: it moves the segment
// index up to now and returns the position with the travel direction.
func (sp *taxiSpline) advance(now time.Time) (transportVector, float32) {
	elapsed := int32(min(max(now.Sub(sp.start).Milliseconds(), 0), int64(sp.duration())))
	last := len(sp.times) - 2
	for !sp.done && elapsed >= sp.times[sp.seg+1] {
		if sp.seg == last {
			sp.done = true
		} else {
			sp.seg++
		}
	}
	u := float32(1)
	if length := sp.times[sp.seg+1] - sp.times[sp.seg]; length > 0 {
		u = float32(elapsed-sp.times[sp.seg]) / float32(length)
	}
	p := sp.points[sp.seg : sp.seg+4]
	d := transportCatmullRomDerivative(p[0], p[1], p[2], p[3], u)
	return transportCatmullRom(p[0], p[1], p[2], p[3], u), normalizeOrientation(float32(math.Atan2(float64(d.y), float64(d.x))))
}

// taxiNodeIncluded is IsNodeIncludedInShortenedPath
// (FlightPathMovementGenerator.cpp:195-198).
func taxiNodeIncluded(p1, p2 wotlk.TaxiSplinePoint) bool {
	dx, dy := float64(p1.X-p2.X), float64(p1.Y-p2.Y)
	return p1.MapID != p2.MapID || dx*dx+dy*dy > taxiSkipPointDistanceSq
}

// loadTaxiPath is FlightPathMovementGenerator::LoadPath
// (FlightPathMovementGenerator.cpp:200-242) over the resolved hops.
func loadTaxiPath(hops [][]wotlk.TaxiSplinePoint, prices []uint64, discount float64) ([]wotlk.TaxiSplinePoint, []taxiSwitch) {
	var path []wotlk.TaxiSplinePoint
	var switches []taxiSwitch
	for src, nodes := range hops {
		passed := false
		for i, node := range nodes {
			if !passed && src != 0 && len(path) != 0 && !taxiNodeIncluded(path[len(path)-1], node) {
				path = path[:len(path)-1]
				switches[len(switches)-1].pathIndex--
				continue
			}
			if (src == 0 || (i >= 2 && taxiNodeIncluded(nodes[0], node))) && (src == len(hops)-1 || (i < len(nodes)-1 && taxiNodeIncluded(nodes[len(nodes)-1], node))) {
				passed = true
				path = append(path, node)
			}
		}
		switches = append(switches, taxiSwitch{uint32(len(path) - 1), taxiDiscountedLeg(prices[src], discount)})
	}
	return path, switches
}

// mapEnd is GetPathAtMapEnd (FlightPathMovementGenerator.cpp:179-193).
func (f *taxiFlight) mapEnd() int {
	for i := f.current; i < len(f.points); i++ {
		if f.points[i].MapID != f.points[f.current].MapID {
			return i
		}
	}
	return len(f.points)
}

// reached is the last path node the spline passed; its first vertex is the
// launch position rather than a path node.
func (f *taxiFlight) reached() int {
	if f.spline == nil {
		return 0
	}
	return max(f.spline.pathIndex()-1, 0)
}

// destination is PlayerTaxi::GetTaxiDestination (PlayerTaxi.h:66).
func (f *taxiFlight) destination() uint32 {
	if len(f.nodes) < 2 {
		return 0
	}
	return f.nodes[1]
}

// currentTaxiFlight returns the live flight, if any.
func (s *session) currentTaxiFlight() *taxiFlight {
	s.taxiMu.Lock()
	defer s.taxiMu.Unlock()
	if !s.inFlight {
		return nil
	}
	return s.taxiFlight
}

// beginTaxiFlight is WorldSession::SendDoFlight (TaxiHandler.cpp:115-125) with
// MotionMaster::MoveTaxiFlight; the world tick initializes the flight.
// startNode indexes the merged path, and chargeFirstHop is the departure
// deduction, which a resumed flight already paid.
func (s *session) beginTaxiFlight(ctx context.Context, nodes []uint32, pathIDs []uint32, prices []uint64, discount float64, faction, mount uint32, startNode int, chargeFirstHop bool) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || len(nodes) < 2 || len(pathIDs) != len(nodes)-1 || len(prices) != len(pathIDs) {
		return false
	}
	hops := make([][]wotlk.TaxiSplinePoint, len(pathIDs))
	for i, pathID := range pathIDs {
		points, err := s.server.Data.TaxiPathPoints(pathID)
		if err != nil || len(points) == 0 {
			return false
		}
		hops[i] = points
	}
	path, switches := loadTaxiPath(hops, prices, discount)
	if startNode >= len(path) {
		return false
	}
	if chargeFirstHop {
		s.chargeTaxiLegAmount(ctx, taxiDiscountedLeg(prices[0], discount))
	}
	if mount != 0 {
		s.setTaxiMounted(true)
		s.playerMount(ctx, mount)
	}
	if s.clearPlayerControlSlot() {
		s.sendPlayerUpdate()
	}
	s.taxiMu.Lock()
	s.taxiFlight = &taxiFlight{faction: faction, nodes: append([]uint32(nil), nodes...), switches: switches, points: path, current: startNode, pending: true}
	s.inFlight = true
	s.taxiMu.Unlock()
	return true
}

// launchTaxiFlight is FlightPathMovementGenerator::DoInitialize and DoReset
// (FlightPathMovementGenerator.cpp:62-101): one spline from the live position
// over every remaining node of the current map.
func (s *session) launchTaxiFlight(ctx context.Context, f *taxiFlight, now time.Time) {
	s.combatStopWithPets(ctx, false)
	s.player.UnitFlags |= unitFlagRemoveClientControl | unitFlagTaxiFlight
	s.sendPlayerUpdate()
	x, y, z := s.playerSplinePosition(now)
	s.clearPlayerScriptSplineStamp()
	s.taxiMu.Lock()
	if s.taxiFlight != f {
		s.taxiMu.Unlock()
		return
	}
	f.pending, f.switching = false, false
	end := f.mapEnd()
	if f.current >= end {
		s.taxiMu.Unlock()
		return
	}
	controls := make([]transportVector, 0, end-f.current+1)
	controls = append(controls, transportVector{x: x, y: y, z: z})
	for _, point := range f.points[f.current:end] {
		controls = append(controls, transportVector{x: point.X, y: point.Y, z: point.Z})
	}
	sp := newTaxiSpline(controls, s.player.Orientation, f.current, now)
	f.spline = sp
	s.taxiMu.Unlock()
	packet := protocol.NewBuffer(40 + len(controls)*12)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU8(0) // MOVEMENTFLAG2_UNK7
	packet.WriteF32(x)
	packet.WriteF32(y)
	packet.WriteF32(z)
	packet.WriteU32(sp.id)
	packet.WriteU8(0) // MonsterMoveNormal
	packet.WriteU32(taxiSplineFlagFlying)
	packet.WriteU32(uint32(sp.duration()))
	packet.WriteU32(uint32(len(controls) - 1))
	for _, point := range controls[1:] {
		packet.WriteF32(point.x)
		packet.WriteF32(point.y)
		packet.WriteF32(point.z)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_MONSTER_MOVE), packet.Bytes(), true)
	s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_MONSTER_MOVE), packet.Bytes(), s.player.Map, s.player.InstanceID, x, y, z, s)
}

// stepTaxiFlight is one world tick of a flight: Unit::UpdateSplineMovement,
// then FlightPathMovementGenerator::DoUpdate
// (FlightPathMovementGenerator.cpp:103-141).
func (s *session) stepTaxiFlight(ctx context.Context, now time.Time) {
	s.taxiMu.Lock()
	f := s.taxiFlight
	if f == nil || !s.inFlight || f.switching {
		s.taxiMu.Unlock()
		return
	}
	pending, relocated, turned := f.pending, false, false
	if f.spline != nil && !f.spline.done {
		pos, orientation := f.spline.advance(now)
		if validTrinityMapCoordinates(pos.x, pos.y, pos.z, orientation) {
			turned = s.player.Orientation != orientation
			relocated = unitRelocated(s.player.X, s.player.Y, s.player.Z, pos.x, pos.y, pos.z)
			s.player.X, s.player.Y, s.player.Z, s.player.Orientation = pos.x, pos.y, pos.z, orientation
		}
	}
	s.taxiMu.Unlock()
	if relocated || turned {
		s.taxiFlightRelocated(ctx, relocated, turned)
	}
	if now.Sub(s.lastZoneUpdate) >= time.Second {
		s.updateZoneAndArea(ctx, false)
	}
	if pending {
		s.launchTaxiFlight(ctx, f, now)
	}
	last := len(f.points) - 1
	s.taxiMu.Lock()
	if s.taxiFlight != f || f.switching {
		s.taxiMu.Unlock()
		return
	}
	node, reached := f.current, f.reached()
	s.taxiMu.Unlock()
	advancing := reached > node && node < last
	for departure := true; advancing; departure = !departure {
		s.runTaxiNodeEvent(ctx, f.points[node], departure)
		s.taxiMu.Lock()
		if s.taxiFlight != f || f.switching {
			s.taxiMu.Unlock()
			return
		}
		costs := f.popSwitches(node)
		if len(costs) != 0 {
			s.player.TaxiPath = formatTaxiPath(f.faction, f.nodes)
		}
		advancing = node != reached
		if advancing && departure {
			node++
		}
		f.current = node
		advancing = advancing && node < last
		s.taxiMu.Unlock()
		for _, cost := range costs {
			s.chargeTaxiLegAmount(ctx, cost)
		}
	}
	if node >= last {
		s.finishTaxiArrival(f)
	}
}

// popSwitches is DoUpdate's path-switch loop: every hop ending at or before the
// node advances the destination deque, and the next hop's price is returned.
func (f *taxiFlight) popSwitches(node int) []uint32 {
	var costs []uint32
	for len(f.switches) != 0 && f.switches[0].pathIndex <= uint32(node) {
		f.switches = f.switches[1:]
		if len(f.nodes) != 0 {
			f.nodes = f.nodes[1:]
		}
		if len(f.switches) != 0 {
			costs = append(costs, f.switches[0].cost)
		}
	}
	return costs
}

// runTaxiNodeEvent is FlightPathMovementGenerator::DoEventIfAny
// (FlightPathMovementGenerator.cpp:262-271).
func (s *session) runTaxiNodeEvent(ctx context.Context, node wotlk.TaxiSplinePoint, departure bool) {
	eventID := node.ArrivalEventID
	if departure {
		eventID = node.DepartureEventID
	}
	if eventID == 0 {
		return
	}
	object := scriptPlayerObject(s)
	s.server.scriptsStart(ctx, s.player.Map, s.player.InstanceID, scriptsEvent, eventID, object, object)
}

// taxiFlightRelocated runs what Player::UpdatePosition and
// InterruptMovementBasedAuras do after a flight step moved the player.
func (s *session) taxiFlightRelocated(ctx context.Context, relocated, turned bool) {
	mapID, instanceID, x, y, z, orientation := s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s.player.Orientation
	if relocated {
		s.server.updateUnitVisibility(ctx, mapID, instanceID, s.playerGUID, x, y, false)
	}
	if turned {
		s.removeAurasWithInterruptFlags(auraInterruptFlagTurning)
	}
	if relocated && s.player.VehicleGUID == 0 {
		s.removeAurasWithInterruptFlags(auraInterruptFlagMove)
	}
	if kit := s.server.getVehicleKit(mapID, instanceID, s.playerGUID); kit != nil {
		kit.setPosition(x, y, z, orientation)
		s.server.relocatePassengers(mapID, instanceID, s.playerGUID, x, y, z, orientation)
	}
	s.server.reStreamFarsightObservers(mapID, instanceID, true, s.playerGUID, x, y, z, false)
}

// switchTaxiFlightMap is the far-teleport arm of HandleMoveSplineDoneOpcode
// (TaxiHandler.cpp:219-236): the flight skips to the first node of the next map
// and relaunches from it at the worldport ack.
func (s *session) switchTaxiFlightMap(f *taxiFlight) {
	dest, found, err := s.server.Data.TaxiNode(f.destination())
	if err != nil || !found || uint32(dest.ContinentID) == s.player.Map {
		return
	}
	s.taxiMu.Lock()
	if s.taxiFlight != f || f.pending || f.switching || f.current >= len(f.points) {
		s.taxiMu.Unlock()
		return
	}
	if end := f.mapEnd(); end < len(f.points) {
		f.current = end
	}
	node := f.points[f.current]
	f.current++
	f.switching = true
	s.taxiMu.Unlock()
	if !s.teleportTo(uint32(dest.ContinentID), node.X, node.Y, node.Z, s.player.Orientation) {
		s.taxiMu.Lock()
		f.switching = false
		s.taxiMu.Unlock()
	}
}

// disableTaxiSpline is Unit::DisableSpline for a flight's spline.
func (s *session) disableTaxiSpline() {
	s.taxiMu.Lock()
	defer s.taxiMu.Unlock()
	if s.taxiFlight != nil && s.taxiFlight.spline != nil {
		s.taxiFlight.spline.done = true
	}
}

// finishTaxiArrival is FlightPathMovementGenerator::DoFinalize
// (FlightPathMovementGenerator.cpp:148-177) when the flight runs out of nodes.
func (s *session) finishTaxiArrival(f *taxiFlight) {
	if s.currentTaxiFlight() != f {
		return
	}
	dest, ok := s.endTaxiFlight()
	if !ok || s.server.Data == nil {
		return
	}
	node, found, err := s.server.Data.TaxiNode(dest)
	if err != nil || !found {
		return
	}
	s.lastFallZ, s.lastFallTime = node.Z, 0
	if s.teleportTo(uint32(node.ContinentID), node.X, node.Y, node.Z, s.player.Orientation) {
		s.lastFallZ, s.lastFallTime = node.Z, 0
	}
}

// endTaxiFlight is the DoFinalize body shared by arrival and interruption: it
// returns GetTaxiDestination read before the destinations clear, and leaves the
// teleport to that node to the caller.
func (s *session) endTaxiFlight() (uint32, bool) {
	s.taxiMu.Lock()
	f := s.taxiFlight
	wasInFlight := s.inFlight
	s.taxiFlight = nil
	s.inFlight = false
	var dest uint32
	var pos transportVector
	stop := false
	if f != nil {
		dest = f.destination()
		if f.spline != nil && !f.spline.done && !f.switching {
			pos, _ = f.spline.advance(time.Now())
			stop = true
		}
	}
	s.taxiMu.Unlock()
	if !wasInFlight || s.player == nil {
		return 0, false
	}
	s.player.TaxiPath = ""
	s.taxiDismount()
	s.clearTaxiFlightFlags()
	if stop && s.server != nil {
		s.player.X, s.player.Y, s.player.Z = pos.x, pos.y, pos.z
		s.server.broadcastMonsterMoveStopInInstance(s.player.Map, s.player.InstanceID, s.playerGUID, pos.x, pos.y, pos.z, s.currentPlayerPhaseMask(), playerTransGUID(s.player))
	}
	s.clearTaxiBenchmarkMode()
	return dest, dest != 0
}

// parseTaxiPath reads PlayerTaxi::SaveTaxiDestinationsToString's
// "faction n0 n1 ..." and reports whether every token parsed.
func parseTaxiPath(path string) (faction uint32, nodes []uint32, ok bool) {
	for i, token := range strings.Fields(path) {
		value, err := strconv.ParseUint(token, 10, 32)
		if err != nil {
			return faction, nodes, false
		}
		if i == 0 {
			faction = uint32(value)
		} else {
			nodes = append(nodes, uint32(value))
		}
	}
	return faction, nodes, true
}

// resolveLoginTaxi is the taxi arm of Player::LoadFromDB (Player.cpp:17684-17732):
// a saved battleground entry flight replaces the string, and a string failing
// LoadTaxiDestinationsFromString relocates to its source node or the homebind.
func (s *session) resolveLoginTaxi(ctx context.Context, state *playerState) error {
	if state.TaxiPath == "" || s.server == nil || s.server.Data == nil {
		return nil
	}
	mapEntry, found, err := s.server.Data.Map(state.Map)
	if err != nil || !found || mapEntry.IsBattleground() || mapEntry.IsBattleArena() || state.TransportGUID != 0 {
		state.TaxiPath = ""
		return nil
	}
	state.InstanceID = 0
	s.loadBattlegroundData(ctx, state.GUID)
	if s.bgData.TaxiStart != 0 && s.bgData.TaxiEnd != 0 {
		state.TaxiPath = formatTaxiPath(0, []uint32{s.bgData.TaxiStart, s.bgData.TaxiEnd})
		return nil
	}
	_, nodes, ok := parseTaxiPath(state.TaxiPath)
	if ok && len(nodes) == 0 {
		state.TaxiPath = ""
		return nil
	}
	ok = ok && len(nodes) >= 2
	for i := 1; ok && i < len(nodes); i++ {
		pathID, _, linked, err := s.server.Data.TaxiPathLinks(nodes[i-1], nodes[i])
		ok = err == nil && linked && pathID != 0
	}
	if ok && s.taxiMountDisplayIDForTeam(ctx, nodes[0], isAllianceRace(state.Race), true) != 0 {
		return nil
	}
	state.TaxiPath = ""
	if len(nodes) != 0 {
		if node, found, err := s.server.Data.TaxiNode(nodes[0]); err == nil && found {
			s.loginFarTeleport = s.loginFarTeleport || state.Map != uint32(node.ContinentID)
			state.Map, state.Zone, state.X, state.Y, state.Z, state.Orientation = uint32(node.ContinentID), 0, node.X, node.Y, node.Z, 0
			return nil
		}
	}
	return s.recoverLoginHomebindOrStart(ctx, state)
}
