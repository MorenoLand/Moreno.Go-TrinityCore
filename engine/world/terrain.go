package world

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/config"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	terrainGridSize             = float64(533.3333)
	terrainCenterGrid           = 32.0
	terrainMapHalfSize          = float32(0.5 * 64.0 * 533.33333333)
	terrainAreaNoArea    uint16 = 0x0001
	terrainModelM2              = uint32(0x00000001)
	terrainModelHasBound        = uint32(0x00000004)
	// terrainGroundTolerance is GROUND_HEIGHT_TOLERANCE (SharedDefines.h:26).
	terrainGroundTolerance = float32(0.05)
	// g3dFuzzyEpsilon64 is fuzzyEpsilon64 (g3dmath.h:132).
	g3dFuzzyEpsilon64 = 0.0000005
	// terrainDefaultHeightSearch is DEFAULT_HEIGHT_SEARCH (Map.h:287).
	terrainDefaultHeightSearch = float32(50)
	// terrainMaxFallSearch is MAX_FALL_DISTANCE (Map.h:286): the "unlimited
	// fall" VMap ground search MotionMaster::MoveFall uses (MotionMaster.cpp:922).
	terrainMaxFallSearch = float32(250000)
	// terrainMaxHeight is MAX_HEIGHT (Map.h:284).
	terrainMaxHeight = float32(100000)
)

// creatureIsInAir mirrors the Creature::UpdateMovementFlags isInAir test
// (Creature.cpp:2793): G3D::fuzzyGt(z, ground + hover + GROUND_HEIGHT_TOLERANCE)
// || G3D::fuzzyLt(z, ground - GROUND_HEIGHT_TOLERANCE). The float args
// promote to the double overloads (g3dmath.h:866-878), so eps is
// fuzzyEpsilon64 * (|z| + 1), ignoring the threshold (g3dmath.h:825-834);
// the thresholds stay float32, only the comparison gains the eps term.
func creatureIsInAir(z, ground, hoverHeight float32) bool {
	aa := math.Abs(float64(z)) + 1
	eps := g3dFuzzyEpsilon64
	if !math.IsInf(aa, 0) {
		eps = g3dFuzzyEpsilon64 * aa
	}
	return float64(z) > float64(ground+hoverHeight+terrainGroundTolerance)+eps || float64(z) < float64(ground-terrainGroundTolerance)-eps
}

// g3dFuzzyGe and g3dFuzzyLt are G3D::fuzzyGe / fuzzyLt (g3dmath.h:870-876)
// for float arguments: they promote to the double overloads, so eps is
// fuzzyEpsilon64 * (|a| + 1) and b is ignored (g3dmath.h:825-834).
func g3dFuzzyEps(a float32) float64 {
	aa := math.Abs(float64(a)) + 1
	if math.IsInf(aa, 0) {
		return g3dFuzzyEpsilon64
	}
	return g3dFuzzyEpsilon64 * aa
}

func g3dFuzzyGe(a, b float32) bool {
	return float64(a) > float64(b)-g3dFuzzyEps(a)
}

func g3dFuzzyLt(a, b float32) bool {
	return float64(a) < float64(b)-g3dFuzzyEps(a)
}

// normalizeMapCoord is Trinity::NormalizeMapCoord (GridDefines.h:
// 208-214): clamp to +/-(MAP_HALFSIZE - 0.5).
func normalizeMapCoord(c float32) float32 {
	limit := terrainMapHalfSize - 0.5
	if c > limit {
		return limit
	}
	if c < -limit {
		return -limit
	}
	return c
}

// nearPointEffectiveReach is the GetNearPoint2D hover shrink
// (Object.cpp:3254-3263): the summed combat reaches shrink by the
// hover-offset delta between anchor and searcher,
// sqrt(max(reach^2-hoverDelta^2, 0)).
func nearPointEffectiveReach(reachSum, hoverDelta float32) float32 {
	if hoverDelta == 0 {
		return reachSum
	}
	return float32(math.Sqrt(math.Max(float64(reachSum*reachSum-hoverDelta*hoverDelta), 0)))
}

// motionHoverOffset is Unit::GetHoverOffset (Unit.h:1648) for a
// creature motion: the hover height while hovering, else 0. A player
// reads the same field with its 1.0 default (player_state.go
// unitFieldHoverHeight).
func motionHoverOffset(m *creatureMotion) float32 {
	if m != nil && m.Hovering {
		return m.HoverHeight
	}
	return 0
}

func playerHoverOffset(p *playerState) float32 {
	if p != nil && p.Hovering {
		return 1
	}
	return 0
}

// computeCellCoord is Trinity::ComputeCellCoord (GridDefines.h:191-194):
// cell size SIZE_OF_GRIDS/MAX_NUMBER_OF_CELLS = 533.3333/8, center cell
// 256, double offsets truncated toward zero. Coordinates outside the
// map wrap through the uint32 cast exactly as in C++; normalizeCellCoord
// is CoordPair::normalize (min with 511).
func computeCellCoord(x, y float32) (uint32, uint32) {
	const cellSize = float64(533.3333) / 8
	xVal := int((float64(x)-cellSize/2)/cellSize + 256 + 0.5)
	yVal := int((float64(y)-cellSize/2)/cellSize + 256 + 0.5)
	return uint32(xVal), uint32(yVal)
}

func normalizeCellCoord(c uint32) uint32 {
	if c > 511 {
		return 511
	}
	return c
}

// cellVisitContains is the Cell::Visit area test (CellImpl.h:73-127)
// behind the grid-list helpers (Object.cpp:3219-3241): the visited
// radius is searchRange + the searcher's combat reach; a non-positive
// radius visits only the standing cell, the radius caps at
// SIZE_OF_GRIDS (533.3333), and a cell area spanning more than 4 cells
// on both axes visits the VisitCircle octagon instead of the square.
// A standing cell outside the map visits nothing.
func cellVisitContains(srcX, srcY, srcReach, searchRange, candX, candY float32) bool {
	standX, standY := computeCellCoord(srcX, srcY)
	if standX >= 512 || standY >= 512 {
		return false
	}
	candCellX, candCellY := computeCellCoord(candX, candY)
	radius := searchRange + srcReach
	if radius <= 0 {
		return candCellX == standX && candCellY == standY
	}
	if radius > 533.3333 {
		radius = 533.3333
	}
	lowX, lowY := computeCellCoord(srcX-radius, srcY-radius)
	highX, highY := computeCellCoord(srcX+radius, srcY+radius)
	lowX, lowY = normalizeCellCoord(lowX), normalizeCellCoord(lowY)
	highX, highY = normalizeCellCoord(highX), normalizeCellCoord(highY)
	if lowX == highX && lowY == highY {
		return candCellX == standX && candCellY == standY
	}
	if highX > lowX+4 && highY > lowY+4 {
		// VisitCircle (CellImpl.h:129-168): central strip plus
		// trapezoid borders shrinking by one cell per step.
		xShift := uint32(math.Ceil(float64(float32(highX-lowX)*0.3 - 0.5)))
		xStart, xEnd := lowX+xShift, highX-xShift
		if candCellX >= xStart && candCellX <= xEnd && candCellY >= lowY && candCellY <= highY {
			return true
		}
		for step := uint32(1); step <= xStart-lowX; step++ {
			if candCellY < lowY+step || candCellY > highY-step {
				continue
			}
			if candCellX == xStart-step || candCellX == xEnd+step {
				return true
			}
		}
		return false
	}
	return candCellX >= lowX && candCellX <= highX && candCellY >= lowY && candCellY <= highY
}

// updateGroundPositionZ is WorldObject::UpdateGroundPositionZ
// (Object.cpp:1451-1456): z snaps to GetMapHeight(x, y, z) + hover
// offset when the height resolves, else z is unchanged. The
// collision height lifts the search origin unless z is MAX_HEIGHT
// (Object.cpp:3661-3668); non-unit callers pass collision/hover 0.
func (s *Server) updateGroundPositionZ(mapID uint32, x, y, z, collisionHeight, hoverOffset float32) float32 {
	if ground, ok := s.worldObjectMapHeight(mapID, x, y, z, collisionHeight, true, terrainDefaultHeightSearch); ok {
		return ground + hoverOffset
	}
	return z
}

// randomPointAround is WorldObject::GetRandomPoint(pos, distance,
// ...) (Object.cpp:1422-1442): zero distance returns the anchor
// verbatim (no clamp, no ground snap); otherwise a uniform angle
// and a signed folded radius (two uniforms summed, >1 folds by -2,
// scaled by distance — uniform over the disk), NormalizeMapCoord on
// x/y, then UpdateGroundPositionZ. The Position-returning overload
// (:1444-1449) adds only the caller's orientation, which spawn
// callers already stamp.
func (s *Server) randomPointAround(mapID uint32, cx, cy, cz, dist, collisionHeight, hoverOffset float32) (float32, float32, float32) {
	if dist == 0 {
		return cx, cy, cz
	}
	angle := rand.Float32() * 2 * float32(math.Pi)
	nd := rand.Float32() + rand.Float32()
	if nd > 1 {
		nd -= 2
	}
	d := dist * nd
	x := normalizeMapCoord(cx + d*float32(math.Cos(float64(angle))))
	y := normalizeMapCoord(cy + d*float32(math.Sin(float64(angle))))
	return x, y, s.updateGroundPositionZ(mapID, x, y, cz, collisionHeight, hoverOffset)
}

// updateAllowedPositionZForMotion is WorldObject::UpdateAllowedPositionZ
// (Object.cpp:1461-1520) for a creature motion, branch-for-branch: a
// transport passenger returns z unchanged (groundZ = z); a flyer
// (Creature::CanFly, Creature.h:106 — template flight allowed or live
// flying) floors z at ground + hover offset; a non-flyer
// clamps z into [ground + hover, max + hover], where max is the
// water-or-ground level when the creature can swim (creatureCanSwimMotion)
// and the ground otherwise. Heights read through the
// WorldObject::GetMapHeight member twin (worldObjectMapHeight,
// Object.cpp:3661-3668) at the creature's own collision height. The motion is snapshotted under motionMu; the
// height queries run after the unlock, on the MoveFall-bridge precedent.
// Returns the clamped z and the ground z (terrainInvalidHeight when the
// ground lookup fails on the plain-height leg).
func (s *Server) updateAllowedPositionZForMotion(motion *creatureMotion, x, y, z float32) (float32, float32) {
	if motion == nil || s == nil {
		return z, z
	}
	s.motionMu.Lock()
	mapID, instanceID := motion.Map, motion.InstanceID
	vehicleGUID, stampedGUID := motion.VehicleGUID, motion.TransportGUID
	canFly := creatureCanFlyMotion(motion) // incl. DISABLE_GRAVITY (Unit.h:1644)
	canSwim := creatureCanSwimMotion(motion)
	hoverOffset := float32(0)
	if motion.Hovering {
		hoverOffset = motion.HoverHeight
	}
	collisionHeight := creatureCollisionHeightOrDefault(s, motion)
	s.motionMu.Unlock()
	// Object.cpp:1461 gates on GetTransport — the MO transport only.
	// A vehicle rider's TransportGUID stamp names the vehicle, so the
	// raw field would skip the clamp for every seated creature; the
	// chain-resolved transport GUID (transports.go) keeps the skip
	// for deck passengers, seated or not.
	if s.creatureTransportGUID(mapID, instanceID, vehicleGUID, stampedGUID) != 0 {
		return z, z
	}
	if canFly {
		ground, ok := s.worldObjectMapHeight(mapID, x, y, z, collisionHeight, true, terrainDefaultHeightSearch)
		if !ok {
			return z, terrainInvalidHeight + hoverOffset
		}
		ground += hoverOffset
		if z < ground {
			z = ground
		}
		return z, ground
	}
	var ground, maxZ float32
	if canSwim {
		maxZ, ground = s.mapWaterOrGroundLevel(mapID, x, y, z, collisionHeight)
		if maxZ <= terrainInvalidHeight {
			return z, z
		}
	} else {
		var ok bool
		ground, ok = s.worldObjectMapHeight(mapID, x, y, z, collisionHeight, true, terrainDefaultHeightSearch)
		if !ok {
			return z, terrainInvalidHeight
		}
		maxZ = ground
	}
	maxZ += hoverOffset
	ground += hoverOffset
	if z > maxZ {
		z = maxZ
	} else if z < ground {
		z = ground
	}
	return z, ground
}

// movePosition is WorldObject::MovePosition (Object.cpp:3340-3384):
// the position moved dist along orientation+angle, ground-snapped.
// An invalid destination (Trinity::IsValidMapCoord on dest x/y and
// the start z) leaves the position unchanged. Otherwise destz is
// the nearer of the from-MAX_HEIGHT ground and the from-z floor
// (GetMapHeight, collision height lifting the floor search origin);
// while |z-destz| > 6 the point steps back dist/10 toward the start,
// at most 10 steps — if every step still exceeds 6 the position is
// NOT relocated (C++ falls out of the loop with pos untouched), but
// the NormalizeMapCoord + UpdateGroundPositionZ tail still runs on
// it. A missing height reads INVALID_HEIGHT, as C++ GetMapHeight
// returns it, so a heightless destination steps back / stays put
// rather than snapping to a fabricated z. Orientation is the
// caller's to stamp (C++ sets pos orientation to the object's).
func (s *Server) movePosition(mapID uint32, x, y, z, orientation, dist, angle, collisionHeight, hoverOffset float32) (float32, float32, float32) {
	angle += orientation
	destX := x + dist*float32(math.Cos(float64(angle)))
	destY := y + dist*float32(math.Sin(float64(angle)))
	if !validTrinityMapCoordinates(destX, destY, z, 0) {
		return x, y, z
	}
	heightAt := func(hx, hy float32) float32 {
		ground, ok := s.mapHeight(mapID, hx, hy, terrainMaxHeight, true, terrainDefaultHeightSearch)
		if !ok {
			ground = terrainInvalidHeight
		}
		floor, ok := s.mapHeight(mapID, hx, hy, z+collisionHeight, true, terrainDefaultHeightSearch)
		if !ok {
			floor = terrainInvalidHeight
		}
		if math.Abs(float64(ground-z)) <= math.Abs(float64(floor-z)) {
			return ground
		}
		return floor
	}
	destZ := heightAt(destX, destY)
	step := dist / 10.0
	relocated := false
	for j := 0; j < 10; j++ {
		if math.Abs(float64(z-destZ)) > 6 {
			destX -= step * float32(math.Cos(float64(angle)))
			destY -= step * float32(math.Sin(float64(angle)))
			destZ = heightAt(destX, destY)
		} else {
			relocated = true
			break
		}
	}
	if !relocated {
		destX, destY, destZ = x, y, z
	}
	destX = normalizeMapCoord(destX)
	destY = normalizeMapCoord(destY)
	destZ = s.updateGroundPositionZ(mapID, destX, destY, destZ, collisionHeight, hoverOffset)
	return destX, destY, destZ
}

// movePositionToFirstCollision is WorldObject::
// MovePositionToFirstCollision (Object.cpp:3386-3478) for a unit
// source snapshot: the position moved dist along
// orientation+angle, shortened to the detour raycast's last point
// under the PATHFIND type gate (a type carrying a bit outside
// NORMAL/SHORTCUT/INCOMPLETE/FARFROMPOLY_END while NOT_USING_PATH
// is clear leaves the position unchanged), then
// UpdateAllowedPositionZ with its groundZ out-leg: no ground under
// a non-flyer falls back to the grid height + hover. The ray starts
// at the snapshot position (the object's live position, which for
// the dest-dest spell arm differs from the moved position, as in
// C++). Residual: the static-VMAP and dynamic-GO getObjectHitPos
// back-off legs (Object.cpp:3416-3453) have no hit-point model in
// Go (terrain.go vmapDisable note), so a NOT_USING_PATH shortcut
// end stands unshortened by walls/GOs.
func (s *Server) movePositionToFirstCollision(src pathGeneratorSource, x, y, z, orientation, dist, angle float32) (float32, float32, float32) {
	if s == nil || src == nil {
		return x, y, z
	}
	angle += orientation
	destX := x + dist*float32(math.Cos(float64(angle)))
	destY := y + dist*float32(math.Sin(float64(angle)))
	destZ := z
	if !validTrinityMapCoordinates(destX, destY, 0, 0) {
		return x, y, z
	}
	gen := NewPathGenerator(s, src)
	gen.SetUseRaycast(true)
	gen.CalculatePath(destX, destY, destZ, false)
	pt := gen.PathType()
	if pt&pathfindNotUsingPath == 0 && pt&^(pathfindNormal|pathfindShortcut|pathfindIncomplete|pathfindFarFromPolyEnd) != 0 {
		return x, y, z
	}
	pts := gen.PathPoints()
	if len(pts) == 0 {
		return x, y, z
	}
	last := pts[len(pts)-1]
	destX, destY, destZ = last.X, last.Y, last.Z
	// C++ normalizes the START position here (Object.cpp:3456-3457
	// reads pos, not dest — an upstream quirk: the returned point
	// is the un-normalized raycast end, so no clamp applies here).
	var groundZ float32
	destZ, groundZ = s.allowedPositionZ(src, destX, destY, destZ)
	if groundZ <= terrainInvalidHeight && !src.pathCanFly() {
		if gridHeight, ok := s.mapGridHeight(src.pathMapID(), destX, destY); ok && gridHeight > terrainInvalidHeight {
			destZ = gridHeight + src.pathHoverOffset()
		}
	}
	return destX, destY, destZ
}

// allowedPositionZ is WorldObject::UpdateAllowedPositionZ
// (Object.cpp:1458-1511) for a unit source snapshot, returning the
// clamped z and the groundZ out-leg. A transport passenger returns
// z unchanged with groundZ = z (Object.cpp:1460-1467), resolved
// from the snapshot stamps through the MO-transport chain.
func (s *Server) allowedPositionZ(src pathGeneratorSource, x, y, z float32) (float32, float32) {
	if vehicleGUID, transportGUID := src.pathTransportStamps(); s.resolveTransportGUID(src.pathMapID(), src.pathInstanceID(), vehicleGUID, transportGUID, 0) != 0 {
		return z, z
	}
	mapID := src.pathMapID()
	hoverOffset := src.pathHoverOffset()
	var groundZ float32
	if src.pathCanFly() {
		ground, ok := s.worldObjectMapHeight(mapID, x, y, z, src.pathCollisionHeight(), true, terrainDefaultHeightSearch)
		if !ok {
			ground = terrainInvalidHeight
		}
		groundZ = ground + hoverOffset
		if z < groundZ {
			z = groundZ
		}
	} else {
		var maxZ float32
		if src.pathUnitCanSwim() {
			maxZ, groundZ = s.mapWaterOrGroundLevel(mapID, x, y, z, src.pathCollisionHeight())
			if maxZ <= terrainInvalidHeight {
				// Map::GetWaterOrGroundLevel's no-grid leg returns
				// VMAP_INVALID_HEIGHT_VALUE without touching *ground, which
				// UpdateAllowedPositionZ initialized to z
				// (Object.cpp:1476-1480, Map.cpp:2463-2487).
				groundZ = z
			}
		} else {
			ground, ok := s.worldObjectMapHeight(mapID, x, y, z, src.pathCollisionHeight(), true, terrainDefaultHeightSearch)
			if !ok {
				ground = terrainInvalidHeight
			}
			maxZ, groundZ = ground, ground
		}
		if maxZ > terrainInvalidHeight {
			maxZ += hoverOffset
			groundZ += hoverOffset
			if z > maxZ {
				z = maxZ
			} else if z < groundZ {
				z = groundZ
			}
		}
	}
	return z, groundZ
}

// contactPoint is WorldObject::GetContactPoint (Object.cpp:3334-3338)
// over GetNearPoint/GetNearPoint2D (:3243-3305): effective reach is
// target+searcher combat reach shrunk by the hover-offset delta
// (sqrt(max(reach^2-hoverDelta^2,0))), the point sits dist beyond it
// along angle (target-to-searcher), takes the LoS sweep, and z
// starts at the target z clamped by the SEARCHER's
// UpdateAllowedPositionZ. A nil searcher source keeps z at tz.
func (s *Server) contactPoint(mapID uint32, tx, ty, tz, targetReach, searcherReach, dist, angle, hoverDelta float32, searcher pathGeneratorSource) (float32, float32, float32) {
	reach := nearPointEffectiveReach(targetReach+searcherReach, hoverDelta)
	px, py := s.sweepNearPointLOS(mapID, tx, ty, tz, reach+dist, angle)
	pz := tz
	if searcher != nil {
		pz, _ = s.allowedPositionZ(searcher, px, py, tz)
	} else if ground, ok := s.mapHeight(mapID, px, py, tz, true, terrainDefaultHeightSearch); ok && ground > terrainInvalidHeight {
		// Non-unit searcher (a game object): UpdateAllowedPositionZ
		// snaps z to the ground outright (Object.cpp:1507-1515).
		pz = ground
	}
	return px, py, pz
}

// vmapDisable* mirror the VMAP::VMAP_DISABLE_* bits (VMapManager2.h:71-74),
// the disables-table flags for DISABLE_TYPE_VMAP rows (DisableMgr.h:33).
// getObjectHitPos (VMapManager2.cpp:189) has no Go twin — no Go caller needs
// a hit position — so only the LOS/height/areaflag/liquid legs are gated.
const (
	vmapDisableAreaFlag     = uint8(0x1)
	vmapDisableHeight       = uint8(0x2)
	vmapDisableLOS          = uint8(0x4)
	vmapDisableLiquidStatus = uint8(0x8)
)

// vmapDisabledFor mirrors DisableMgr::IsVMAPDisabledFor
// (DisableMgr.cpp:413-416): (row.flags & flag) != 0 for the map's
// DISABLE_TYPE_VMAP row, false when the map has no row. The flags are cached
// per map (the terrain path is too hot for a query per call) and dropped by
// .reload disables (commands_reload.go), matching C++ LoadDisables
// rebuilding the in-memory map; .disable add/remove alone do not refresh
// them, exactly as in C++ (cs_disable.cpp only writes the DB row).
func (s *Server) vmapDisabledFor(mapID uint32, flag uint8) bool {
	if s == nil {
		return false
	}
	s.vmapDisableMu.RLock()
	flags, ok := s.vmapDisableFlags[mapID]
	s.vmapDisableMu.RUnlock()
	if ok {
		return flags&flag != 0
	}
	var stored uint8
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		var rowFlags uint32
		if err := s.WorldStore.DB.QueryRow("SELECT flags FROM disables WHERE sourceType = 6 AND entry = ?", mapID).Scan(&rowFlags); err == nil {
			stored = uint8(rowFlags)
		}
	}
	s.vmapDisableMu.Lock()
	if s.vmapDisableFlags == nil {
		s.vmapDisableFlags = make(map[uint32]uint8)
	}
	s.vmapDisableFlags[mapID] = stored
	s.vmapDisableMu.Unlock()
	return stored&flag != 0
}

// invalidateVMapDisableFlags drops the cached DISABLE_TYPE_VMAP flags so the
// next terrain query re-reads the disables table.
func (s *Server) invalidateVMapDisableFlags() {
	if s == nil {
		return
	}
	s.vmapDisableMu.Lock()
	s.vmapDisableFlags = nil
	s.vmapDisableMu.Unlock()
}

type terrainVector struct{ X, Y, Z float32 }
type terrainSpawn struct {
	Flags      uint32
	ADTID      uint16
	ID         uint32
	Position   terrainVector
	Rotation   terrainVector
	Scale      float32
	BoundsLow  terrainVector
	BoundsHigh terrainVector
	Name       string
}
type terrainTriangle struct{ A, B, C uint32 }
type terrainGroup struct {
	Low       terrainVector
	High      terrainVector
	Flags     uint32
	ID        uint32
	Vertices  []terrainVector
	Triangles []terrainTriangle
	Liquid    *terrainLiquid
}

// terrainLiquid is WmoLiquid (WorldModel.cpp:102-210) as stored in a
// .vmo group's LIQU chunk: the tile grid dimensions, the corner of the
// grid in model space, the LiquidType.dbc entry, the (tilesX+1)x(tilesY+1)
// vertex heights, and the tilesX*tilesY per-tile flags. A liquid with a
// zero tile dimension carries a single height and no flags.
type terrainLiquid struct {
	TilesX  uint32
	TilesY  uint32
	Corner  terrainVector
	Type    uint32
	Heights []float32
	Flags   []uint8
}

// terrainLiquidTileSize is LIQUID_TILE_SIZE (VMapDefinitions.h:23).
const terrainLiquidTileSize = float32(533.333 / 128)

type terrainModel struct {
	Root   uint32
	Groups []terrainGroup
}
type terrainWMOHit struct {
	Root      uint32
	ADT       uint16
	Group     uint32
	Ground    float32
	MogpFlags uint32
}

type spellAreaRule struct {
	Area             uint32
	QuestStart       uint32
	QuestEnd         uint32
	AuraSpell        int32
	RaceMask         uint32
	Gender           uint8
	Autocast         bool
	QuestStartStatus uint32
	QuestEndStatus   uint32
}

func ResolveTerrainZoneAndArea(dataDir string, mapID uint32, x, y, z float32, fallback uint32) (uint32, uint32, error) {
	if dataDir == "" {
		return 0, 0, fmt.Errorf("terrain data directory is required")
	}
	server := &Server{Config: config.Config{GameDataDir: dataDir}, Data: wotlk.NewStore(filepath.Join(dataDir, "dbc")), terrainTiles: make(map[uint64][]terrainSpawn), terrainTileKnown: make(map[uint64]bool), terrainModels: make(map[string]*terrainModel)}
	zoneID, areaID := server.zoneAndAreaID(mapID, x, y, z, fallback)
	return zoneID, areaID, nil
}

// zoneAndAreaID is Map::GetZoneAndAreaId (Map.cpp:2641-2647) over
// Map::GetAreaId (Map.cpp:2595-2629): the grid area and grid height are
// always read, the WMO area wins only when GetAreaInfo
// (Map.cpp:2548-2593) reports a hit that no terrain surface separates
// from the point (z+2 above the grid height while the grid height sits
// above the WMO ground rejects) and the point is not resting on the
// grid surface — GetAreaId's vmapZ is passed to GetAreaInfo by value,
// so it still equals z at the comparison and the fuzzyGe leg is always
// true, leaving fuzzyLt(z, gridHeight-tolerance) || z > gridHeight.
// A missing WMOAreaTable row (or one with AreaTableID 0) falls back to
// the grid area, a zero area to the map entry's AreaTableID, and the
// zone is the area's parent when it has one (Map::GetZoneId,
// Map.cpp:2631-2639, is the same ladder read for the zone only). The
// dynamic-tree leg of GetAreaInfo has no Go model (no dynamic GO
// collision tree), so only the static WMO leg can report a hit.
func (s *Server) zoneAndAreaID(mapID uint32, x, y, z float32, _ uint32) (uint32, uint32) {
	areaID, _ := s.mapAreaID(mapID, x, y)
	gridHeight := terrainInvalidHeight
	if h, ok := s.mapGridHeight(mapID, x, y); ok {
		gridHeight = h
	}
	if hit, found := s.mapWMOAreaInfo(mapID, x, y, z); found &&
		!(z+2 > gridHeight && gridHeight > hit.Ground) &&
		(g3dFuzzyLt(z, gridHeight-terrainGroundTolerance) || z > gridHeight) &&
		s.Data != nil {
		if wmoAreaID, ok, err := s.Data.WMOArea(int32(hit.Root), int32(hit.ADT), int32(hit.Group)); err == nil && ok && wmoAreaID != 0 {
			areaID = wmoAreaID
		}
	}
	if areaID == 0 && s.Data != nil {
		if mapEntry, ok, err := s.Data.Map(mapID); err == nil && ok {
			areaID = mapEntry.AreaTableID
		}
	}
	zoneID := areaID
	if s.Data != nil && areaID != 0 {
		if area, ok, err := s.Data.Area(areaID); err == nil && ok && area.ParentAreaID != 0 {
			zoneID = area.ParentAreaID
		}
	}
	return zoneID, areaID
}

// updateAreaDependentAurasOnMap mirrors Map::UpdateAreaDependentAuras
// (Map.cpp:4836-4850): every in-world player on the map re-runs the
// area- and zone-dependent aura legs. The C++ callers are the Strand
// of the Ancients round transitions (BattlegroundSA.cpp:413, :931).
func (s *Server) updateAreaDependentAurasOnMap(mapID uint32) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Map == mapID {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		sess.updateAreaDependentAuras(context.Background(), sess.player.Zone, sess.areaID)
		sess.applyZoneSpellAreaAutocasts(context.Background(), sess.player.Zone)
	}
}

func (s *session) updateAreaDependentAuras(ctx context.Context, zoneID, areaID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil {
		return false
	}
	changed := false
	for _, aura := range s.loadedAuras() {
		if aura == nil {
			continue
		}
		// Player::UpdateAreaDependentAuras (Player.cpp:24285-24295)
		// iterates m_ownedAuras — auras this player cast, which may
		// live on other targets — not the auras applied to the
		// player. A foreign-caster aura on the player stays until
		// its caster's own area change strips it; only auras the
		// player cast (or with an unknown caster, kept
		// conservatively) are swept here.
		if aura.CasterGUID != 0 && aura.CasterGUID != s.playerGUID {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if spell.AreaGroupID > 0 {
			allowed, known, groupErr := s.server.Data.AreaGroupAllows(uint32(spell.AreaGroupID), zoneID, areaID)
			if groupErr != nil {
				continue
			}
			// SpellInfo::CheckLocation (SpellInfo.cpp:1508-1526):
			// a missing AreaGroup row leaves found=false and the
			// check fails, so the aura is removed — a lookup miss
			// is not a pass.
			if !known || !allowed {
				s.removeAreaRestrictedAura(ctx, aura.SpellID)
				changed = true
				continue
			}
		}
		// Continent leg, non-strict (SpellInfo::CheckLocation,
		// SpellInfo.cpp:1529-1550, strict=false, as called from
		// Player::UpdateAreaDependentAuras, Player.cpp:24291): a
		// CAST_ONLY_IN_OUTLAND aura leaves with the player when the
		// new zone's virtual map is not an expansion continent.
		if spell.AttributesEx4&spellAttr4CastOnlyInOutland != 0 && !s.checkLocationOutlandContinent(s.player.Map, zoneID) {
			s.removeAreaRestrictedAura(ctx, aura.SpellID)
			changed = true
			continue
		}
		rules, hasRules := s.spellAreaRules(ctx, aura.SpellID)
		if !hasRules || s.spellAreaRulesFit(ctx, aura.SpellID, rules, zoneID, areaID) {
			continue
		}
		s.removeAreaRestrictedAura(ctx, aura.SpellID)
		changed = true
	}
	s.applySpellAreaAutocasts(ctx, zoneID, areaID)
	return changed
}

type zoneLimitedItem struct{ guid, entry, count uint64 }

// zoneLimitedItems lists the items Item::IsLimitedToAnotherMapOrZone rejects for the map and zone, leaving out the bank unless withBank is set.
func (s *Server) zoneLimitedItems(ctx context.Context, playerGUID uint64, mapID, zoneID uint32, withBank bool) []zoneLimitedItem {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, ii.count FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND (? OR (ci.bag = 0 AND (ci.slot < 39 OR ci.slot >= ?)) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= 19 AND slot <= 22))`, playerGUID, withBank, invSlotKeyringStart, playerGUID)
	if err != nil {
		return nil
	}
	var carried, limited []zoneLimitedItem
	for rows.Next() {
		var item zoneLimitedItem
		if rows.Scan(&item.guid, &item.entry, &item.count) == nil && item.guid != 0 && item.entry != 0 && item.count != 0 {
			carried = append(carried, item)
		}
	}
	rows.Close()
	for _, item := range carried {
		var itemMap, itemArea int64
		if s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Map, 0), COALESCE(area, 0) FROM item_template WHERE entry = ?", item.entry).Scan(&itemMap, &itemArea) == nil && (itemMap != 0 && itemMap != int64(mapID) || itemArea != 0 && itemArea != int64(zoneID)) {
			limited = append(limited, item)
		}
	}
	return limited
}

func (s *session) destroyZoneLimitedItems(ctx context.Context, zoneID uint32) bool {
	if s == nil || s.player == nil || s.player.Health == 0 || s.player.PlayerFlags&playerFlagGhost != 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	items := s.server.zoneLimitedItems(ctx, s.playerGUID, s.player.Map, zoneID, false)
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		// Player::DestroyZoneLimitedItem (Player.cpp:12920) destroys each
		// out-of-zone item via DestroyItem, so OnItemRemove fires per item.
		s.fireItemRemoveHook(ctx, item.guid)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, item.guid)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
		s.adjustQuestItemCount(ctx, uint32(item.entry), uint32(item.count), false)
		s.despawnItem(item.guid)
	}
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true
}

func (s *session) autoUnequipOffhandIfNeeded(ctx context.Context) bool {
	return s.autoUnequipOffhandIfNeededForced(ctx, false)
}

// autoUnequipOffhandIfNeededForced mirrors Player::AutoUnequipOffhandIfNeed
// (Player.cpp:23877-23910): the offhand weapon leaves when the player can no
// longer dual wield, or when a 2h weapon without Titan's Grip sits in either
// hand. The inventory search mirrors CanStoreItem(NULL_BAG, NULL_SLOT): the
// backpack AND all equipped bags are searched, not the backpack alone; when
// the whole inventory is full the item is mailed to self with the
// LANG_NOT_EQUIPPED_ITEM subject, GM stationery and MAIL_CHECK_MASK_COPIED.
func (s *session) autoUnequipOffhandIfNeededForced(ctx context.Context, force bool) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	offItem, offEntry, offInvType, _ := s.equippedItemInfo(ctx, equipSlotOffhand)
	if offItem == 0 {
		return false
	}
	_, _, mainInvType, _ := s.equippedItemInfo(ctx, equipSlotMainhand)
	canDualWield := false
	canTitanGrip := false
	for _, learned := range s.player.Spells {
		if !learned.Active || learned.Disabled {
			continue
		}
		if learned.ID == 674 {
			canDualWield = true
		}
		if s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(learned.ID); err == nil && found {
				for _, effect := range spell.Effects {
					if effect.Effect == 155 {
						canTitanGrip = true
					}
				}
			}
		}
	}
	// Titan's Grip is set by learning 46917 (Spell::EffectTitanGrip),
	// so the spell-known check is the faithful derivation when the
	// Spell DBC lookup fails — items.go derives it the same way.
	if !canTitanGrip && playerHasSpell(s.player, 46917) {
		canTitanGrip = true
	}
	force = force || (!canDualWield && (offInvType == invTypeWeapon || offInvType == invTypeWeaponOffhand))
	if !force && (canTitanGrip || (offInvType != invType2HWeapon && mainInvType != invType2HWeapon)) {
		return false
	}
	if bagKey, _, freeSlot, ok := s.findFreeInventorySlotForItem(ctx, s.playerGUID, uint32(offEntry)); ok {
		if _, err := cdb.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", bagKey, freeSlot, s.playerGUID, offItem); err != nil {
			return false
		}
	} else if !s.mailSelfUnstoreableOffhand(ctx, cdb, uint64(offItem)) {
		return false
	}
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true
}

// mailSelfUnstoreableOffhand mirrors the no-space else arm of
// Player::AutoUnequipOffhandIfNeed (Player.cpp:23899-23908): the offhand
// item leaves the inventory (MoveItemFromInventory + DeleteFromInventoryDB +
// SaveToDB standalone) and is mailed to self with the LANG_NOT_EQUIPPED_ITEM
// subject, MAIL_STATIONERY_GM and MAIL_CHECK_MASK_COPIED, in one transaction.
func (s *session) mailSelfUnstoreableOffhand(ctx context.Context, cdb *sql.DB, itemGUID uint64) bool {
	if cdb == nil || itemGUID == 0 || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var subject string
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT content_default FROM trinity_string WHERE entry = ?", langNotEquippedItem).Scan(&subject); err != nil {
		return false
	}
	tx, err := cdb.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, itemGUID); err != nil {
		return false
	}
	if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", s.playerGUID, itemGUID); err != nil {
		return false
	}
	mailID := s.server.generateMailID()
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, 0, ?, 0, ?, ?, ?, ?, 1, ?, ?, 0, 0, ?)`, mailID, gmStationery, s.playerGUID, s.playerGUID, subject, "There were problems with equipping one or several items.", now+mailExpiration, now, mailCheckCopied); err != nil {
		return false
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", mailID, itemGUID, s.playerGUID); err != nil {
		return false
	}
	if err := tx.Commit(); err != nil {
		return false
	}
	return true
}

func (s *session) removeAreaRestrictedAura(ctx context.Context, spellID uint32) {
	s.removeAura(spellID)
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_aura WHERE guid = ? AND spell = ?", s.playerGUID, spellID)
	}
}

// fetchSpellAreaRules reads the raw spell_area rows for a spell; both the
// session twin (player casts) and the creature-path twin (null player) build
// on it. ok is false when the query errors or no rows exist.
func fetchSpellAreaRules(ctx context.Context, db *sql.DB, spellID uint32) ([]spellAreaRule, bool) {
	if db == nil {
		return nil, false
	}
	rows, err := db.QueryContext(ctx, `SELECT area, quest_start, quest_end, aura_spell, racemask, gender, autocast, quest_start_status, quest_end_status FROM spell_area WHERE spell = ?`, spellID)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	rules := make([]spellAreaRule, 0)
	for rows.Next() {
		var rule spellAreaRule
		var auraSpell, gender, autocast int64
		if err := rows.Scan(&rule.Area, &rule.QuestStart, &rule.QuestEnd, &auraSpell, &rule.RaceMask, &gender, &autocast, &rule.QuestStartStatus, &rule.QuestEndStatus); err != nil {
			continue
		}
		rule.AuraSpell, rule.Gender, rule.Autocast = int32(auraSpell), uint8(gender), autocast != 0
		rules = append(rules, rule)
	}
	return rules, rows.Err() == nil && len(rules) > 0
}

func (s *session) spellAreaRules(ctx context.Context, spellID uint32) ([]spellAreaRule, bool) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil, false
	}
	return fetchSpellAreaRules(ctx, s.server.WorldStore.DB, spellID)
}

func (s *session) spellAreaQuestStatus(ctx context.Context, questID uint32) int64 {
	if questID == 0 {
		return 0
	}
	status, _ := s.characterQuestStatus(ctx, questID)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var rewarded int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, questID).Scan(&rewarded); err == nil && rewarded > 0 {
			return 6
		}
	}
	return status
}

func (s *session) spellAreaRuleFits(ctx context.Context, rule spellAreaRule, zoneID, areaID uint32) bool {
	if rule.Area != 0 && rule.Area != zoneID && rule.Area != areaID {
		return false
	}
	if rule.RaceMask != 0 && rule.RaceMask&playerCreateMask(s.player.Race) == 0 {
		return false
	}
	if rule.Gender != 2 && rule.Gender != s.player.Gender {
		return false
	}
	if rule.QuestStart != 0 && rule.QuestStartStatus&(uint32(1)<<uint(s.spellAreaQuestStatus(ctx, rule.QuestStart))) == 0 {
		return false
	}
	if rule.QuestEnd != 0 && rule.QuestEndStatus&(uint32(1)<<uint(s.spellAreaQuestStatus(ctx, rule.QuestEnd))) == 0 {
		return false
	}
	if rule.AuraSpell > 0 && !s.hasAura(uint32(rule.AuraSpell)) {
		return false
	}
	if rule.AuraSpell < 0 && s.hasAura(uint32(-rule.AuraSpell)) {
		return false
	}
	return true
}

func (s *session) spellAreaRulesFit(ctx context.Context, spellID uint32, rules []spellAreaRule, zoneID, areaID uint32) bool {
	// Extra-conditions switch (SpellArea::IsFitToRequirements tail,
	// SpellMgr.cpp:718-781): it fails for the whole spell, not per row —
	// C++ runs it inside every row's IsFitToRequirements, so a failing
	// switch fails every row. Evaluating it once per spell is equivalent.
	if spellAreaExtraConditionSpell(spellID) && !s.spellAreaExtraConditionFits(spellID, zoneID, areaID) {
		return false
	}
	for _, rule := range rules {
		if s.spellAreaRuleFits(ctx, rule, zoneID, areaID) {
			return true
		}
	}
	return false
}

// wgForZone mirrors sBattlefieldMgr->GetBattlefieldToZoneId for Wintergrasp:
// the Go world tracks only the WG battlefield, so any other zone resolves to
// nil exactly like a null Battlefield* in C++.
func (s *session) wgForZone(zoneID uint32) *wgBattlegroundState {
	if s == nil || s.server == nil {
		return nil
	}
	s.server.wgMu.RLock()
	wg := s.server.wgState
	s.server.wgMu.RUnlock()
	if wg == nil || wg.ZoneID != zoneID {
		return nil
	}
	wg.mu.Lock()
	defer wg.mu.Unlock()
	if !wg.Enabled {
		return nil
	}
	return wg
}

// spellAreaExtraConditionFits mirrors the extra-conditions switch at the tail
// of SpellArea::IsFitToRequirements (SpellMgr.cpp:718-781): after the
// gender/race/area/quest/aura terms, these spells carry extra player-gated
// conditions. Every case opens with a null-player guard (vacuous here — the
// player-side fits path always has a player; the creature twin handles the
// null case in creature_spell_area.go). The Battleground leg just ahead of
// the switch (player->GetBattleground() -> bg->IsSpellAllowed,
// SpellMgr.cpp:714-717) has no Go model — there is no live Battleground
// instance (battleground.go documents the arena/BG port as no-bridge) —
// so it is not bridged.
func (s *session) spellAreaExtraConditionFits(spellID, zoneID, areaID uint32) bool {
	switch spellID {
	case 58600: // No fly Zone - Dalaran
		// C++ re-reads the player's CURRENT area (player->GetAreaId()) and
		// fails closed on a missing AreaTable row (pArea && is tested as one
		// condition). The Go autocast/removal paths pass the freshly computed
		// area, which is that same value at this point in the update.
		area, found, areaErr := s.server.Data.Area(areaID)
		if areaErr != nil || !found || area.Flags&areaFlagNoFlyZone == 0 {
			return false
		}
		return s.hasAuraType(spellAuraModIncreaseMountedFlightSpeed) || s.hasAuraType(spellAuraFly)
	case 58730: // No fly Zone - Wintergrasp
		wg := s.wgForZone(zoneID)
		if wg == nil || wg.wgCanFlyIn() {
			return false
		}
		return s.hasAuraType(spellAuraModIncreaseMountedFlightSpeed) || s.hasAuraType(spellAuraFly)
	case 56618, 56617: // Horde/Alliance Controls Factory Phase Shift
		wg := s.wgForZone(zoneID)
		if wg == nil {
			return false
		}
		// bf->GetTypeId() == BATTLEFIELD_WG is structural: the Go WG state is
		// always the WG battlefield. C++ passes newArea (the rule's area) to
		// GetData, which resolves through the graveyard, not the workshop
		// (BattlefieldWG.cpp:1134-1149): GetSpiritGraveyardId maps the
		// area to a graveyard, and the graveyard's control is the crossed
		// workshop's team -- workshop GiveControlTo flips GY[WorkshopId]
		// (BattlefieldWG.cpp:1800-1801), so the Eastpark area reads the
		// Sunken Ring workshop's team, not Eastspark's. Reading workshop
		// control directly inverts all four areas.
		gy, ok := wgSpiritGraveyardID(areaID)
		if !ok {
			return false
		}
		wg.mu.Lock()
		team := wg.Graveyards[gy].TeamControl
		wg.mu.Unlock()
		if team == WGTeamHorde {
			return spellID == 56618
		}
		if team == WGTeamAlliance {
			return spellID == 56617
		}
		// Neutral or unknown control: C++ breaks out of the switch, which
		// falls through to return true.
		return true
	case 57940, 58045: // Essence of Wintergrasp - Northrend / Wintergrasp
		// GetBattlefieldByBattleId (SpellMgr.cpp:781): the battlefield answers
		// for the whole of Northrend, not only for its own zone.
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		defer wg.mu.Unlock()
		// player->GetTeamId() is teamForRace in Go (0 alliance / 1 horde,
		// matching WGTeamAlliance/WGTeamHorde); IsWarTime is wg.IsActive
		// (Battlefield.h:246).
		return wg.Enabled && teamForRace(s.player.Race) == wg.DefenderTeam && !wg.IsActive
	case 74411: // Battleground - Dampening
		wg := s.wgForZone(zoneID)
		if wg == nil {
			return true // C++ breaks out of the switch -> return true
		}
		wg.mu.Lock()
		defer wg.mu.Unlock()
		return wg.IsActive
	}
	return true
}

func (s *session) applySpellAreaAutocasts(ctx context.Context, zoneID, areaID uint32) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.player == nil {
		return
	}
	// SpellMgr::LoadSpellAreas (SpellMgr.cpp:2529-2531) indexes a
	// spell_area row into mSpellAreaForAreaMap only when its areaId
	// is nonzero, so area=0 rows are never returned by
	// GetSpellAreaForAreaMapBounds (Player.cpp:24278, :24298) and
	// never autocast from these functions.
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT DISTINCT spell FROM spell_area WHERE autocast <> 0 AND (area = ? OR area = ?)", zoneID, areaID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spellID uint32
		if rows.Scan(&spellID) != nil || spellID == 0 || s.hasAura(spellID) {
			continue
		}
		rules, hasRules := s.spellAreaRules(ctx, spellID)
		if !hasRules || !s.spellAreaRulesFit(ctx, spellID, rules, zoneID, areaID) {
			continue
		}
		if _, found, spellErr := s.server.Data.Spell(spellID); spellErr == nil && found {
			s.castSpellDirect(ctx, spellID, s.playerGUID)
		}
	}
}

// applyZoneSpellAreaAutocasts is the zone half of
// Player::UpdateZoneDependentAuras (Player.cpp:24275-24283): the
// autocast rows keyed by the zone itself, fitted with area 0
// (IsFitToRequirements(this, newZone, 0)). It is the leg
// Player::ResurrectPlayer runs via UpdateZone (Player.cpp:4719-4721);
// the area-keyed rows are not re-applied here — C++ re-applies those
// only on an area change (UpdateArea, Player.cpp:7173).
func (s *session) applyZoneSpellAreaAutocasts(ctx context.Context, zoneID uint32) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.player == nil {
		return
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT DISTINCT spell FROM spell_area WHERE autocast <> 0 AND area = ?", zoneID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spellID uint32
		if rows.Scan(&spellID) != nil || spellID == 0 || s.hasAura(spellID) {
			continue
		}
		rules, hasRules := s.spellAreaRules(ctx, spellID)
		if !hasRules || !s.spellAreaRulesFit(ctx, spellID, rules, zoneID, 0) {
			continue
		}
		if _, found, spellErr := s.server.Data.Spell(spellID); spellErr == nil && found {
			s.castSpellDirect(ctx, spellID, s.playerGUID)
		}
	}
}

func (s *session) updateZoneAndArea(ctx context.Context, force bool) {
	if s == nil || s.server == nil || s.player == nil || !s.playerLoaded {
		return
	}
	now := time.Now()
	zoneID, areaID := s.server.zoneAndAreaID(s.player.Map, s.player.X, s.player.Y, s.player.Z, s.player.Zone)
	s.exploreArea(ctx, areaID)
	if !force && !s.lastZoneUpdate.IsZero() && now.Sub(s.lastZoneUpdate) < time.Second {
		return
	}
	oldZone, oldArea, oldMap := s.player.Zone, s.areaID, s.player.Map
	s.player.Zone, s.areaID, s.lastZoneUpdate = zoneID, areaID, now
	stateChanged := false
	if oldZone != s.player.Zone {
		s.handleOutdoorPvPLeaveZone(ctx, oldZone)
	}
	if oldZone != s.player.Zone || oldArea != areaID {
		stateChanged = s.updateAreaDependentAuras(ctx, s.player.Zone, areaID)
		if oldZone != s.player.Zone {
			stateChanged = s.destroyZoneLimitedItems(ctx, s.player.Zone) || stateChanged
			stateChanged = s.autoUnequipOffhandIfNeeded(ctx) || stateChanged
		}
		// onlyFFA: a zone change is the full UpdateZone call, an area-only
		// change is UpdateArea's UpdatePvPState(true) (Player.cpp:7167).
		stateChanged = s.applyZoneState(ctx, s.player, s.player.Zone, areaID, oldZone == s.player.Zone) || stateChanged
	}
	if oldZone != s.player.Zone {
		s.handleOutdoorPvPEnterZone(ctx, s.player.Zone)
		if oldMap == WGMapID && oldZone == WGZoneID {
			s.server.handleWGPlayerLeave(s)
		}
		if s.player.Map == WGMapID && s.player.Zone == WGZoneID {
			s.server.handleWGPlayerEnter(s)
		}
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ZONE", s.player.Zone, s.playerGUID)
		}
		s.server.ensureZoneWeather(ctx, s.player.Zone, s)
		s.updateLocalChannels(s.player.Zone)
		s.sendLoadedGroup()
		_ = s.write(uint16(protocol.OpcodeSMSG_INIT_WORLD_STATES), buildInitWorldStates(*s.player, areaID, s.server.Config.ArenaSeasonID, s.server.Config.ArenaSeasonInProgress, s.server.outdoorPvPWorldStates(s.player.Zone)), true)
		if s.player.Map == WSGMapID {
			// BattlegroundWS::FillInitialWorldStates (BattlegroundWS.cpp:820-858):
			// the live WSG world states follow the generic init block.
			s.server.sendWSGInitWorldStatesTo(s)
		}
		if s.player.Map == EOTSMapID {
			// BattlegroundEY::FillInitialWorldStates (BattlegroundEY.cpp:834-874):
			// the live EotS world states follow the generic init block.
			s.server.sendEOTSInitWorldStatesTo(s)
		}
		if s.player.Map == ABMapID {
			// BattlegroundAB::FillInitialWorldStates (BattlegroundAB.cpp:306-340):
			// the live AB world states follow the generic init block.
			s.server.sendABInitWorldStatesTo(s)
		}
		if s.player.Map == ICMapID {
			// BattlegroundIC::FillInitialWorldStates (BattlegroundIC.cpp:293-305):
			// the live IoC world states follow the generic init block.
			s.server.sendICInitialWorldStates(s)
			// BattlegroundIC::AddPlayer (BattlegroundIC.cpp:249-259): entering the
			// battleground applies the quarry/refinery buffs when the player's team
			// controls those nodes.
			s.server.applyICNodeAuras(s)
		}
		if s.player.Map == AVMapID {
			// BattlegroundAV::FillInitialWorldStates (BattlegroundAV.cpp:1033):
			// the live AV world states follow the generic init block.
			s.server.sendAVInitialWorldStates(s)
		}
		// Player::SendInitWorldStates tail (Player.cpp:9551-9552):
		// the Call to Arms weekend states and the Wintergrasp
		// battlefield states follow every init block.
		s.sendBGWeekendWorldStates(ctx)
		s.sendBattlefieldWorldStates()
	}
	if oldZone != s.player.Zone || oldArea != areaID {
		s.triggerPlayerEvent(ctx, scripting.PlayerEventUpdateZone, s.luaPlayer(), s.player.Zone, areaID)
	}
	if stateChanged || (oldArea != areaID && oldZone == s.player.Zone) {
		s.sendPlayerUpdate()
	}
}

// existMapFile mirrors Map::ExistMap (Map.cpp:108-139): the .map file
// for the already-flipped grid coords exists and its header carries
// the MAPS / v1.9 magics. Nothing else about the file is validated.
func (s *Server) existMapFile(mapID uint32, gx, gy int) bool {
	if s == nil {
		return false
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, gx, gy))
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	header := make([]byte, 8)
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}
	return string(header[:4]) == "MAPS" && string(header[4:8]) == "v1.9"
}

// existVMapFile mirrors Map::ExistVMap (Map.cpp:140-166) over
// StaticMapTree::CanLoadMap (MapTree.cpp:239-276): with vmap loading
// disabled (vmap.enableLOS and vmap.enableHeight both off,
// IVMapManager.h:117) it reports true; otherwise the .vmtree must
// exist with the VMAP_4.7 magic, and a tiled map's .vmtile for the
// already-flipped grid coords must exist with the same magic. A
// non-tiled map needs no tile file.
func (s *Server) existVMapFile(mapID uint32, gx, gy int) bool {
	if s == nil {
		return false
	}
	if s.Config.DisableVmapLOS && s.Config.DisableVmapHeight {
		return true
	}
	tree, err := os.ReadFile(filepath.Join(s.Config.GameDataDir, "vmaps", fmt.Sprintf("%03d.vmtree", mapID)))
	if err != nil || len(tree) < 9 || string(tree[:8]) != "VMAP_4.7" {
		return false
	}
	if tree[8] == 0 {
		return true
	}
	tile, err := os.Open(filepath.Join(s.Config.GameDataDir, "vmaps", fmt.Sprintf("%03d_%02d_%02d.vmtile", mapID, gy, gx)))
	if err != nil {
		return false
	}
	defer tile.Close()
	magic := make([]byte, 8)
	if _, err := io.ReadFull(tile, magic); err != nil {
		return false
	}
	return string(magic) == "VMAP_4.7"
}

// untiledVMapSpawn mirrors the non-tiled arm of
// StaticMapTree::InitMap (MapTree.cpp:290-322): a map whose .vmtree
// tiled byte is zero carries exactly one global ModelSpawn after the
// NODE BIH and the GOBJ tag, and LoadMapTile fake-succeeds for every
// tile (MapTree.cpp:345-350), so the spawn serves all tiles. Tiled
// or unreadable trees report no spawn.
func (s *Server) untiledVMapSpawn(mapID uint32) (terrainSpawn, bool) {
	var spawn terrainSpawn
	data, err := os.ReadFile(filepath.Join(s.Config.GameDataDir, "vmaps", fmt.Sprintf("%03d.vmtree", mapID)))
	if err != nil || len(data) < 13 || string(data[:8]) != "VMAP_4.7" || data[8] != 0 || string(data[9:13]) != "NODE" {
		return spawn, false
	}
	reader := bytes.NewReader(data[13:])
	if skipTerrainBIH(reader) != nil {
		return spawn, false
	}
	tag := make([]byte, 4)
	if _, err := io.ReadFull(reader, tag); err != nil || string(tag) != "GOBJ" {
		return spawn, false
	}
	spawn, err = readTerrainSpawn(reader)
	return spawn, err == nil
}

func (s *Server) terrainTile(mapID uint32, tileX, tileY int) []terrainSpawn {
	key := uint64(mapID)<<32 | uint64(tileX&0xFFFF)<<16 | uint64(tileY&0xFFFF)
	s.terrainMu.Lock()
	if s.terrainTileKnown[key] {
		result := s.terrainTiles[key]
		s.terrainMu.Unlock()
		return result
	}
	s.terrainTileKnown[key] = true
	s.terrainMu.Unlock()
	path := filepath.Join(s.Config.GameDataDir, "vmaps", fmt.Sprintf("%03d_%02d_%02d.vmtile", mapID, tileY, tileX))
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 12 || string(data[:8]) != "VMAP_4.7" {
		// Non-tiled maps have no .vmtile by design; their single
		// global spawn (untiledVMapSpawn) serves every tile.
		var spawns []terrainSpawn
		if spawn, ok := s.untiledVMapSpawn(mapID); ok {
			spawns = []terrainSpawn{spawn}
		}
		s.terrainMu.Lock()
		s.terrainTiles[key] = spawns
		s.terrainMu.Unlock()
		return spawns
	}
	reader := bytes.NewReader(data[8:])
	var count uint32
	if binary.Read(reader, binary.LittleEndian, &count) != nil || count > 1000000 {
		return nil
	}
	spawns := make([]terrainSpawn, 0, count)
	for i := uint32(0); i < count; i++ {
		spawn, spawnErr := readTerrainSpawn(reader)
		if spawnErr != nil {
			spawns = nil
			break
		}
		var nodeIndex uint32
		if binary.Read(reader, binary.LittleEndian, &nodeIndex) != nil {
			spawns = nil
			break
		}
		spawns = append(spawns, spawn)
	}
	s.terrainMu.Lock()
	s.terrainTiles[key] = spawns
	s.terrainMu.Unlock()
	return spawns
}

func readTerrainSpawn(reader *bytes.Reader) (terrainSpawn, error) {
	var spawn terrainSpawn
	if err := binary.Read(reader, binary.LittleEndian, &spawn.Flags); err != nil {
		return spawn, err
	}
	if err := binary.Read(reader, binary.LittleEndian, &spawn.ADTID); err != nil {
		return spawn, err
	}
	if err := binary.Read(reader, binary.LittleEndian, &spawn.ID); err != nil {
		return spawn, err
	}
	if err := binary.Read(reader, binary.LittleEndian, &spawn.Position); err != nil {
		return spawn, err
	}
	if err := binary.Read(reader, binary.LittleEndian, &spawn.Rotation); err != nil {
		return spawn, err
	}
	if err := binary.Read(reader, binary.LittleEndian, &spawn.Scale); err != nil {
		return spawn, err
	}
	if spawn.Flags&terrainModelHasBound != 0 {
		if err := binary.Read(reader, binary.LittleEndian, &spawn.BoundsLow); err != nil {
			return spawn, err
		}
		if err := binary.Read(reader, binary.LittleEndian, &spawn.BoundsHigh); err != nil {
			return spawn, err
		}
	}
	var nameLen uint32
	if err := binary.Read(reader, binary.LittleEndian, &nameLen); err != nil || nameLen > 1024 || uint64(nameLen) > uint64(reader.Len()) {
		return spawn, fmt.Errorf("invalid terrain model name")
	}
	name := make([]byte, nameLen)
	if _, err := io.ReadFull(reader, name); err != nil {
		return spawn, err
	}
	spawn.Name = string(name)
	return spawn, nil
}

func (s *Server) terrainModel(name string) *terrainModel {
	s.terrainMu.Lock()
	if model, found := s.terrainModels[name]; found {
		s.terrainMu.Unlock()
		return model
	}
	s.terrainMu.Unlock()
	// C++ owner: VMapManager2::acquireModelInstance passes basepath +
	// filename + ".vmo" to WorldModel::readFile, which opens it through
	// c_str — a trailing NUL in the .vmtree spawn name terminates the
	// path (eating the ".vmo" suffix), so the model the assembler
	// wrote to the truncated name still loads.
	modelPath, _, _ := strings.Cut(filepath.Join(s.Config.GameDataDir, "vmaps", filepath.FromSlash(strings.ReplaceAll(name, "\\", "/"))+".vmo"), "\x00")
	model, err := readTerrainModel(modelPath)
	s.terrainMu.Lock()
	s.terrainModels[name] = model
	s.terrainMu.Unlock()
	if err != nil {
		return nil
	}
	return model
}

func readTerrainModel(path string) (*terrainModel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	reader := bytes.NewReader(data)
	magic := make([]byte, 8)
	if _, err := io.ReadFull(reader, magic); err != nil || string(magic) != "VMAP_4.7" {
		return nil, fmt.Errorf("invalid terrain model")
	}
	chunk, size, err := readTerrainChunk(reader)
	if err != nil || chunk != "WMOD" || size < 8 {
		return nil, fmt.Errorf("invalid terrain model header")
	}
	var root uint32
	if binary.Read(reader, binary.LittleEndian, &root) != nil {
		return nil, fmt.Errorf("invalid terrain model root")
	}
	model := &terrainModel{Root: root}
	if reader.Len() == 0 {
		return model, nil
	}
	chunk, _, err = readTerrainChunk(reader)
	if err != nil || chunk != "GMOD" {
		return model, nil
	}
	var count uint32
	if binary.Read(reader, binary.LittleEndian, &count) != nil || count > 100000 {
		return nil, fmt.Errorf("invalid terrain group count")
	}
	model.Groups = make([]terrainGroup, count)
	for i := range model.Groups {
		group := &model.Groups[i]
		if binary.Read(reader, binary.LittleEndian, &group.Low) != nil || binary.Read(reader, binary.LittleEndian, &group.High) != nil || binary.Read(reader, binary.LittleEndian, &group.Flags) != nil || binary.Read(reader, binary.LittleEndian, &group.ID) != nil {
			return nil, fmt.Errorf("invalid terrain group header")
		}
		chunk, _, err = readTerrainChunk(reader)
		if err != nil || chunk != "VERT" {
			return nil, fmt.Errorf("invalid terrain vertices")
		}
		var vertices uint32
		if binary.Read(reader, binary.LittleEndian, &vertices) != nil || vertices > 10000000 {
			return nil, fmt.Errorf("invalid terrain vertex count")
		}
		group.Vertices = make([]terrainVector, vertices)
		if binary.Read(reader, binary.LittleEndian, &group.Vertices) != nil {
			return nil, fmt.Errorf("invalid terrain vertices")
		}
		chunk, _, err = readTerrainChunk(reader)
		if err != nil || chunk != "TRIM" {
			return nil, fmt.Errorf("invalid terrain triangles")
		}
		var triangles uint32
		if binary.Read(reader, binary.LittleEndian, &triangles) != nil || triangles > 10000000 {
			return nil, fmt.Errorf("invalid terrain triangle count")
		}
		group.Triangles = make([]terrainTriangle, triangles)
		for index := range group.Triangles {
			if binary.Read(reader, binary.LittleEndian, &group.Triangles[index].A) != nil || binary.Read(reader, binary.LittleEndian, &group.Triangles[index].B) != nil || binary.Read(reader, binary.LittleEndian, &group.Triangles[index].C) != nil {
				return nil, fmt.Errorf("invalid terrain triangle")
			}
		}
		chunk, _, err = readTerrainChunk(reader)
		if err != nil || chunk != "MBIH" || skipTerrainBIH(reader) != nil {
			return nil, fmt.Errorf("invalid terrain mesh index")
		}
		chunk, liquidSize, err := readTerrainChunk(reader)
		if err != nil || chunk != "LIQU" || uint64(liquidSize) > uint64(reader.Len()) {
			return nil, fmt.Errorf("invalid terrain liquid")
		}
		if liquidSize > 0 {
			raw := make([]byte, liquidSize)
			if _, err := io.ReadFull(reader, raw); err != nil {
				return nil, err
			}
			liquid, err := parseTerrainLiquid(raw)
			if err != nil {
				return nil, err
			}
			group.Liquid = liquid
		}
	}
	chunk, _, err = readTerrainChunk(reader)
	if err != nil || chunk != "GBIH" || skipTerrainBIH(reader) != nil {
		return nil, fmt.Errorf("invalid terrain group index")
	}
	return model, nil
}

// parseTerrainLiquid decodes WmoLiquid::readFromFile (WorldModel.cpp:245-276):
// tilesX, tilesY, the corner vector, the type, then either the vertex
// heights plus per-tile flags or a single height when a dimension is zero.
// A truncated payload fails the whole model, matching the C++ read path.
func parseTerrainLiquid(raw []byte) (*terrainLiquid, error) {
	if len(raw) < 24 {
		return nil, fmt.Errorf("invalid terrain liquid data")
	}
	liquid := &terrainLiquid{
		TilesX: binary.LittleEndian.Uint32(raw[0:4]),
		TilesY: binary.LittleEndian.Uint32(raw[4:8]),
		Corner: terrainVector{
			math.Float32frombits(binary.LittleEndian.Uint32(raw[8:12])),
			math.Float32frombits(binary.LittleEndian.Uint32(raw[12:16])),
			math.Float32frombits(binary.LittleEndian.Uint32(raw[16:20])),
		},
		Type: binary.LittleEndian.Uint32(raw[20:24]),
	}
	rest := raw[24:]
	if liquid.TilesX != 0 && liquid.TilesY != 0 {
		if liquid.TilesX > 1000000 || liquid.TilesY > 1000000 {
			return nil, fmt.Errorf("invalid terrain liquid dimensions")
		}
		heightCount := uint64(liquid.TilesX+1) * uint64(liquid.TilesY+1)
		flagCount := uint64(liquid.TilesX) * uint64(liquid.TilesY)
		if uint64(len(rest)) < heightCount*4+flagCount {
			return nil, fmt.Errorf("invalid terrain liquid data")
		}
		liquid.Heights = make([]float32, heightCount)
		for i := range liquid.Heights {
			liquid.Heights[i] = math.Float32frombits(binary.LittleEndian.Uint32(rest[i*4:]))
		}
		liquid.Flags = make([]uint8, flagCount)
		copy(liquid.Flags, rest[heightCount*4:heightCount*4+flagCount])
	} else {
		if len(rest) < 4 {
			return nil, fmt.Errorf("invalid terrain liquid data")
		}
		liquid.Heights = []float32{math.Float32frombits(binary.LittleEndian.Uint32(rest[0:4]))}
	}
	return liquid, nil
}

// heightAt is WmoLiquid::GetLiquidHeight (WorldModel.cpp:157-210) in model
// space: the flag-less single height, else the tile lookup with the 0x0F
// disabled-tile arm and the two-triangle interpolation of the tile.
func (l *terrainLiquid) heightAt(p terrainVector) (float32, bool) {
	if l == nil || len(l.Heights) == 0 {
		return 0, false
	}
	if l.Flags == nil {
		return l.Heights[0], true
	}
	txF := (p.X - l.Corner.X) / terrainLiquidTileSize
	if txF < 0 || txF >= float32(l.TilesX) {
		return 0, false
	}
	tyF := (p.Y - l.Corner.Y) / terrainLiquidTileSize
	if tyF < 0 || tyF >= float32(l.TilesY) {
		return 0, false
	}
	tx, ty := uint32(txF), uint32(tyF)
	if l.Flags[tx+ty*l.TilesX]&0x0F == 0x0F {
		return 0, false
	}
	dx, dy := txF-float32(tx), tyF-float32(ty)
	row := l.TilesX + 1
	at := func(x, y uint32) float32 { return l.Heights[x+y*row] }
	if dx > dy {
		sx := at(tx+1, ty) - at(tx, ty)
		sy := at(tx+1, ty+1) - at(tx+1, ty)
		return at(tx, ty) + dx*sx + dy*sy, true
	}
	sx := at(tx+1, ty+1) - at(tx, ty+1)
	sy := at(tx, ty+1) - at(tx, ty)
	return at(tx, ty) + dx*sx + dy*sy, true
}

func readTerrainChunk(reader *bytes.Reader) (string, uint32, error) {
	name := make([]byte, 4)
	if _, err := io.ReadFull(reader, name); err != nil {
		return "", 0, err
	}
	var size uint32
	if binary.Read(reader, binary.LittleEndian, &size) != nil {
		return "", 0, io.ErrUnexpectedEOF
	}
	return string(name), size, nil
}

func skipTerrainBIH(reader *bytes.Reader) error {
	var low, high terrainVector
	if binary.Read(reader, binary.LittleEndian, &low) != nil || binary.Read(reader, binary.LittleEndian, &high) != nil {
		return io.ErrUnexpectedEOF
	}
	var treeCount uint32
	if binary.Read(reader, binary.LittleEndian, &treeCount) != nil || treeCount > 100000000 || uint64(treeCount)*4 > uint64(reader.Len()) {
		return fmt.Errorf("invalid terrain tree")
	}
	if _, err := reader.Seek(int64(treeCount)*4, io.SeekCurrent); err != nil {
		return err
	}
	var objectCount uint32
	if binary.Read(reader, binary.LittleEndian, &objectCount) != nil || objectCount > 100000000 || uint64(objectCount)*4 > uint64(reader.Len()) {
		return fmt.Errorf("invalid terrain objects")
	}
	_, err := reader.Seek(int64(objectCount)*4, io.SeekCurrent)
	return err
}

func terrainContains(low, high, value terrainVector) bool {
	return value.X >= low.X && value.X <= high.X && value.Y >= low.Y && value.Y <= high.Y && value.Z >= low.Z && value.Z <= high.Z
}
func terrainSub(a, b terrainVector) terrainVector {
	return terrainVector{a.X - b.X, a.Y - b.Y, a.Z - b.Z}
}
func terrainAdd(a, b terrainVector) terrainVector {
	return terrainVector{a.X + b.X, a.Y + b.Y, a.Z + b.Z}
}
func terrainScale(a terrainVector, scale float32) terrainVector {
	return terrainVector{a.X * scale, a.Y * scale, a.Z * scale}
}
func terrainDot(a, b terrainVector) float64 {
	return float64(a.X)*float64(b.X) + float64(a.Y)*float64(b.Y) + float64(a.Z)*float64(b.Z)
}
func terrainCross(a, b terrainVector) terrainVector {
	return terrainVector{a.Y*b.Z - a.Z*b.Y, a.Z*b.X - a.X*b.Z, a.X*b.Y - a.Y*b.X}
}

func terrainRotation(rotation terrainVector) [3][3]float64 {
	x, y, z := float64(rotation.X)*math.Pi/180, float64(rotation.Y)*math.Pi/180, float64(rotation.Z)*math.Pi/180
	sx, cx, sy, cy, sz, cz := math.Sin(x), math.Cos(x), math.Sin(y), math.Cos(y), math.Sin(z), math.Cos(z)
	return [3][3]float64{{cy * cz, cz*sx*sy - cx*sz, cx*cz*sy + sx*sz}, {cy * sz, cx*cz + sx*sy*sz, -cz*sx + cx*sy*sz}, {-sy, cy * sx, cx * cy}}
}

func terrainModelPoint(spawn terrainSpawn, point terrainVector) terrainVector {
	m := terrainRotation(spawn.Rotation)
	delta := terrainSub(point, spawn.Position)
	scale := spawn.Scale
	if scale == 0 {
		scale = 1
	}
	return terrainVector{float32((m[0][0]*float64(delta.X) + m[1][0]*float64(delta.Y) + m[2][0]*float64(delta.Z)) / float64(scale)), float32((m[0][1]*float64(delta.X) + m[1][1]*float64(delta.Y) + m[2][1]*float64(delta.Z)) / float64(scale)), float32((m[0][2]*float64(delta.X) + m[1][2]*float64(delta.Y) + m[2][2]*float64(delta.Z)) / float64(scale))}
}

func terrainWorldPoint(spawn terrainSpawn, point terrainVector) terrainVector {
	m := terrainRotation(spawn.Rotation)
	scale := spawn.Scale
	if scale == 0 {
		scale = 1
	}
	return terrainAdd(spawn.Position, terrainVector{float32((m[0][0]*float64(point.X) + m[0][1]*float64(point.Y) + m[0][2]*float64(point.Z)) * float64(scale)), float32((m[1][0]*float64(point.X) + m[1][1]*float64(point.Y) + m[1][2]*float64(point.Z)) * float64(scale)), float32((m[2][0]*float64(point.X) + m[2][1]*float64(point.Y) + m[2][2]*float64(point.Z)) * float64(scale))})
}

func terrainTriangleDistance(origin, direction terrainVector, triangle terrainTriangle, vertices []terrainVector, limit float64) (float64, bool) {
	if int(triangle.A) >= len(vertices) || int(triangle.B) >= len(vertices) || int(triangle.C) >= len(vertices) {
		return 0, false
	}
	e1 := terrainSub(vertices[triangle.B], vertices[triangle.A])
	e2 := terrainSub(vertices[triangle.C], vertices[triangle.A])
	p := terrainCross(direction, e2)
	a := terrainDot(e1, p)
	if math.Abs(a) < 1e-5 {
		return 0, false
	}
	f := 1 / a
	u := f * terrainDot(terrainSub(origin, vertices[triangle.A]), p)
	if u < 0 || u > 1 {
		return 0, false
	}
	q := terrainCross(terrainSub(origin, vertices[triangle.A]), e1)
	v := f * terrainDot(direction, q)
	if v < 0 || u+v > 1 {
		return 0, false
	}
	t := f * terrainDot(e2, q)
	return t, t > 0 && t < limit
}

func terrainModelHit(spawn terrainSpawn, model *terrainModel, point terrainVector) (terrainWMOHit, bool) {
	if model == nil || spawn.Flags&terrainModelM2 != 0 || spawn.Flags&terrainModelHasBound == 0 || !terrainContains(spawn.BoundsLow, spawn.BoundsHigh, point) {
		return terrainWMOHit{}, false
	}
	local := terrainModelPoint(spawn, point)
	best := terrainWMOHit{Root: model.Root, ADT: spawn.ADTID, Ground: -float32(math.Inf(1))}
	found := false
	for _, group := range model.Groups {
		if !terrainContains(group.Low, group.High, local) {
			continue
		}
		origin := local
		origin.Z += 0.1
		bestDistance := math.Inf(1)
		for _, triangle := range group.Triangles {
			if distance, ok := terrainTriangleDistance(origin, terrainVector{0, 0, -1}, triangle, group.Vertices, bestDistance); ok {
				bestDistance = distance
			}
		}
		if math.IsInf(bestDistance, 1) {
			continue
		}
		world := terrainWorldPoint(spawn, terrainAdd(origin, terrainVector{0, 0, float32(-bestDistance)}))
		if !found || world.Z > best.Ground {
			best.Group, best.Ground, best.MogpFlags, found = group.ID, world.Z, group.Flags, true
		}
	}
	return best, found
}

// terrainBoundedModelHit mirrors StaticMapTree::getHeight (MapTree.cpp:225-236)
// for one spawn: the downward ray from point, bounded by maxSearchDist, with
// the nearest hit (highest world Z) winning. It differs from terrainModelHit
// in three C++-dictated ways: the ray starts exactly at point (no +0.1 lift,
// so a surface above point never hits), groups are tested by segment-bounds
// overlap rather than point containment (a floor below point is a hit), and
// M2 doodad spawns count (getHeight passes ModelIgnoreFlags::Nothing, unlike
// the WMO-interior area query). The local (0,0,-1) ray follows the
// terrainModelHit precedent: exact for yaw-only spawns, approximate for
// pitched ones, with the world-Z gate below enforcing the C++ bounded ray
// in world units either way.
func terrainBoundedModelHit(spawn terrainSpawn, model *terrainModel, point terrainVector, maxSearchDist float32) (float32, bool) {
	if model == nil || spawn.Flags&terrainModelHasBound == 0 {
		return 0, false
	}
	end := terrainVector{point.X, point.Y, point.Z - maxSearchDist}
	if !terrainSegmentIntersectsBounds(point, end, spawn.BoundsLow, spawn.BoundsHigh) {
		return 0, false
	}
	scale := spawn.Scale
	if scale == 0 {
		scale = 1
	}
	local := terrainModelPoint(spawn, point)
	localLimit := float64(maxSearchDist) / float64(scale)
	localEnd := terrainVector{local.X, local.Y, local.Z - float32(localLimit)}
	best, found := float32(0), false
	for _, group := range model.Groups {
		if !terrainSegmentIntersectsBounds(local, localEnd, group.Low, group.High) {
			continue
		}
		bestDistance, hit := localLimit, false
		for _, triangle := range group.Triangles {
			if distance, ok := terrainTriangleDistance(local, terrainVector{0, 0, -1}, triangle, group.Vertices, bestDistance); ok {
				bestDistance, hit = distance, true
			}
		}
		if !hit {
			continue
		}
		world := terrainWorldPoint(spawn, terrainVector{local.X, local.Y, local.Z - float32(bestDistance)})
		if !found || world.Z > best {
			best, found = world.Z, true
		}
	}
	if !found || best > point.Z || best < point.Z-maxSearchDist {
		return 0, false
	}
	return best, true
}

func terrainSegmentIntersectsBounds(start, end, low, high terrainVector) bool {
	origin := [3]float64{float64(start.X), float64(start.Y), float64(start.Z)}
	direction := [3]float64{float64(end.X - start.X), float64(end.Y - start.Y), float64(end.Z - start.Z)}
	minimum := [3]float64{float64(low.X), float64(low.Y), float64(low.Z)}
	maximum := [3]float64{float64(high.X), float64(high.Y), float64(high.Z)}
	tMin, tMax := 0.0, 1.0
	for axis := range origin {
		if math.Abs(direction[axis]) < 1e-8 {
			if origin[axis] < minimum[axis] || origin[axis] > maximum[axis] {
				return false
			}
			continue
		}
		t1, t2 := (minimum[axis]-origin[axis])/direction[axis], (maximum[axis]-origin[axis])/direction[axis]
		if t1 > t2 {
			t1, t2 = t2, t1
		}
		if t1 > tMin {
			tMin = t1
		}
		if t2 < tMax {
			tMax = t2
		}
		if tMin > tMax {
			return false
		}
	}
	return tMax >= 0 && tMin <= 1
}

func (s *Server) hasLineOfSight(mapID uint32, x1, y1, z1, x2, y2, z2 float32) bool {
	return s.hasLineOfSightFlags(mapID, x1, y1, z1, x2, y2, z2, false)
}

// losEndpoint is one WorldObject end of an IsWithinLOS /
// IsWithinLOSInMap test: position plus the GetCollisionHeight /
// GetCombatReach values the C++ arms read (0 for non-unit objects,
// Object.h:313/537).
type losEndpoint struct {
	x, y, z   float32
	collision float32
	reach     float32
	isPlayer  bool
}

// hitSpherePointForXYZ mirrors WorldObject::GetHitSpherePointFor
// (Object.cpp:1243-1250) xyz leg: the eye point (position +
// collision height) stepped toward dest by
// min(exactDist(dest, position), combatReach) along the
// direction-or-zero. The returned Position's absolute-angle leg has
// no Go caller and stays unmodeled.
func hitSpherePointForXYZ(e losEndpoint, dx, dy, dz float32) (float32, float32, float32) {
	ex, ey, ez := e.x, e.y, e.z+e.collision
	vx, vy, vz := dx-ex, dy-ey, dz-ez
	length := float32(math.Sqrt(float64(vx*vx + vy*vy + vz*vz)))
	// G3D::Vector3::directionOrZero (Vector3.h:237-240): magnitude
	// below 1e-7 reads as the zero vector, not a normalized step.
	if length < 1e-7 {
		return ex, ey, ez
	}
	ddx, ddy, ddz := dx-e.x, dy-e.y, dz-e.z
	step := float32(math.Sqrt(float64(ddx*ddx + ddy*ddy + ddz*ddz)))
	if e.reach < step {
		step = e.reach
	}
	return ex + vx/length*step, ey + vy/length*step, ez + vz/length*step
}

// isWithinLOSXYZ mirrors WorldObject::IsWithinLOS(x, y, z)
// (Object.cpp:1252-1270) for an in-world origin: the dest z rises
// by the origin's collision height, the origin shoots from its eye
// point (players) or hit-sphere point, and the segment runs the
// default-checks LOS (VMAP leg; the GOBJECT dynamic-tree leg and
// the phase-mask leg have no Go model — hasLineOfSightFlags).
func (s *Server) isWithinLOSXYZ(mapID uint32, origin losEndpoint, x, y, z float32) bool {
	z += origin.collision
	var ox, oy, oz float32
	if origin.isPlayer {
		ox, oy, oz = origin.x, origin.y, origin.z+origin.collision
	} else {
		ox, oy, oz = hitSpherePointForXYZ(origin, x, y, z)
	}
	return s.hasLineOfSight(mapID, ox, oy, oz, x, y, z)
}

// isWithinLOSInMapPoints mirrors WorldObject::IsWithinLOSInMap
// (Object.cpp:1272-1296) once IsInMap has passed: a player target's
// z rises by the ORIGIN's collision height (the C++ arm reads the
// unqualified GetCollisionHeight, Object.cpp:1281), a non-player
// target shoots from its hit-sphere point toward the origin eye,
// and a non-player origin shoots from its hit-sphere point toward
// the target position raised by the TARGET's collision height
// (Object.cpp:1293, obj->GetPositionZ() + obj->GetCollisionHeight()).
// Same dynamic-tree
// / phase residual as isWithinLOSXYZ.
func (s *Server) isWithinLOSInMapPoints(mapID uint32, origin, target losEndpoint) bool {
	var tx, ty, tz float32
	if target.isPlayer {
		tx, ty, tz = target.x, target.y, target.z+origin.collision
	} else {
		tx, ty, tz = hitSpherePointForXYZ(target, origin.x, origin.y, origin.z+origin.collision)
	}
	var ox, oy, oz float32
	if origin.isPlayer {
		ox, oy, oz = origin.x, origin.y, origin.z+origin.collision
	} else {
		ox, oy, oz = hitSpherePointForXYZ(origin, target.x, target.y, target.z+target.collision)
	}
	return s.hasLineOfSight(mapID, ox, oy, oz, tx, ty, tz)
}

// sweepNearPointLOS is the WorldObject::GetNearPoint LoS walk
// (Object.cpp:3272-3309): the first point is GetNearPoint2D at
// absAngle (radius already folds both combat reaches, the caller's
// distance2d), z pinned to the anchor's z; when the anchor-to-point
// segment clears LOS it stands. Otherwise the angle sweeps
// absAngle + k*pi/8 for k=1..15 (the C++ loop runs angle=pi/8 while
// angle < 2*pi), returning the first point in LoS, else the
// remembered first point. The C++ CONFIG_DETECT_POS_COLLISION gate
// (default true, World.cpp:1157) has no Go config model, so the
// sweep always runs — matching the C++ default. The
// UpdateAllowedPositionZ ground clamp inside GetNearPoint has no Go
// model on this path, so z stays the anchor's z throughout. With no
// terrain/VMAP data hasLineOfSight fails open, so the first point
// stands exactly as before on such maps.
func (s *Server) sweepNearPointLOS(mapID uint32, anchorX, anchorY, anchorZ, radius, absAngle float32) (float32, float32) {
	x := normalizeMapCoord(anchorX + radius*float32(math.Cos(float64(absAngle))))
	y := normalizeMapCoord(anchorY + radius*float32(math.Sin(float64(absAngle))))
	if s.hasLineOfSight(mapID, anchorX, anchorY, anchorZ, x, y, anchorZ) {
		return x, y
	}
	firstX, firstY := x, y
	for k := 1; k <= 15; k++ {
		a := absAngle + float32(k)*float32(math.Pi)/8
		x = normalizeMapCoord(anchorX + radius*float32(math.Cos(float64(a))))
		y = normalizeMapCoord(anchorY + radius*float32(math.Sin(float64(a))))
		if s.hasLineOfSight(mapID, anchorX, anchorY, anchorZ, x, y, anchorZ) {
			return x, y
		}
	}
	return firstX, firstY
}

// hasLineOfSightSpellCheck mirrors the spell CheckCast LOS arms
// (Spell.cpp:5394, 5406-5411): C++ passes VMAP::ModelIgnoreFlags::M2, so
// doodad (M2) geometry — trees, fences, tents — never fails a spell's line
// of sight. Chain-target LOS (Spell.cpp:1955-1973) carries the same flag.
// Creature aggro / assist / melee checks use the default (no-ignore) form.
func (s *Server) hasLineOfSightSpellCheck(mapID uint32, x1, y1, z1, x2, y2, z2 float32) bool {
	return s.hasLineOfSightFlags(mapID, x1, y1, z1, x2, y2, z2, true)
}

func (s *Server) hasLineOfSightFlags(mapID uint32, x1, y1, z1, x2, y2, z2 float32, ignoreM2 bool) bool {
	if s == nil || s.terrainTileKnown == nil || s.terrainTiles == nil || s.terrainModels == nil {
		return true
	}
	// VMapManager2::isInLineOfSight (VMapManager2.cpp:166-167):
	// vmap.enableLOS off, or a VMAP_DISABLE_LOS row for the map,
	// makes every LOS check pass.
	if s.Config.DisableVmapLOS || s.vmapDisabledFor(mapID, vmapDisableLOS) {
		return true
	}
	// StaticMapTree::isInLineOfSight (MapTree.cpp:157-166): a
	// non-finite or float-max segment length reads obstructed (the
	// cheater-teleport guard), a sub-1e-10 segment reads clear.
	dx, dy, dz := x2-x1, y2-y1, z2-z1
	maxDist := float32(math.Sqrt(float64(dx*dx + dy*dy + dz*dz)))
	if maxDist == math.MaxFloat32 || math.IsInf(float64(maxDist), 0) || math.IsNaN(float64(maxDist)) {
		return false
	}
	if maxDist < 1e-10 {
		return true
	}
	gridX1 := int(float64(x1)/terrainGridSize + terrainCenterGrid)
	gridY1 := int(float64(y1)/terrainGridSize + terrainCenterGrid)
	gridX2 := int(float64(x2)/terrainGridSize + terrainCenterGrid)
	gridY2 := int(float64(y2)/terrainGridSize + terrainCenterGrid)
	// An endpoint past the map edge still tests the tiles the
	// segment crosses (the C++ tree query has no grid-bounds bail);
	// clamp the tile range instead of passing the check outright.
	minX, maxX := max(min(gridX1, gridX2), 0), min(max(gridX1, gridX2), 63)
	minY, maxY := max(min(gridY1, gridY2), 0), min(max(gridY1, gridY2), 63)
	start := terrainVector{terrainMapHalfSize - x1, terrainMapHalfSize - y1, z1}
	end := terrainVector{terrainMapHalfSize - x2, terrainMapHalfSize - y2, z2}
	for gridX := minX; gridX <= maxX; gridX++ {
		for gridY := minY; gridY <= maxY; gridY++ {
			for _, spawn := range s.terrainTile(mapID, 63-gridX, 63-gridY) {
				// Spell CheckCast LOS ignores M2 doodad models
				// (VMAP::ModelIgnoreFlags::M2, Spell.cpp:5394, 5406-5411);
				// the default (aggro/assist/melee) form keeps them.
				if spawn.Flags&terrainModelHasBound == 0 || (ignoreM2 && spawn.Flags&terrainModelM2 != 0) || !terrainSegmentIntersectsBounds(start, end, spawn.BoundsLow, spawn.BoundsHigh) {
					continue
				}
				model := s.terrainModel(spawn.Name)
				if model == nil {
					continue
				}
				localStart, localEnd := terrainModelPoint(spawn, start), terrainModelPoint(spawn, end)
				direction := terrainSub(localEnd, localStart)
				for _, group := range model.Groups {
					if !terrainSegmentIntersectsBounds(localStart, localEnd, group.Low, group.High) {
						continue
					}
					for _, triangle := range group.Triangles {
						if distance, ok := terrainTriangleDistance(localStart, direction, triangle, group.Vertices, 1); ok && distance > 0.001 && distance < 0.999 {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

// mapWMOAreaInfo is the static leg of Map::GetAreaInfo
// (Map.cpp:2548-2593): VMapManager2::getAreaInfo over the single
// tile's WMO spawns, reporting the highest WMO ground below the point
// with its root/ADT/group triple. The terrain-between rejection and
// the grid-surface comparison live in zoneAndAreaID, as in C++.
func (s *Server) mapWMOAreaInfo(mapID uint32, x, y, z float32) (terrainWMOHit, bool) {
	// VMapManager2::getAreaInfo (VMapManager2.cpp:238-239): a
	// VMAP_DISABLE_AREAFLAG row makes the area-info leg report nothing, so
	// the caller falls back to the grid area.
	if s.vmapDisabledFor(mapID, vmapDisableAreaFlag) {
		return terrainWMOHit{}, false
	}
	tileX := int(float64(x)/terrainGridSize + terrainCenterGrid)
	tileY := int(float64(y)/terrainGridSize + terrainCenterGrid)
	if tileX < 0 || tileX >= 64 || tileY < 0 || tileY >= 64 {
		return terrainWMOHit{}, false
	}
	point := terrainVector{terrainMapHalfSize - x, terrainMapHalfSize - y, z}
	best := terrainWMOHit{Ground: -float32(math.Inf(1))}
	found := false
	for _, spawn := range s.terrainTile(mapID, 63-tileX, 63-tileY) {
		if spawn.Flags&terrainModelM2 != 0 || spawn.Flags&terrainModelHasBound == 0 {
			continue
		}
		model := s.terrainModel(spawn.Name)
		hit, ok := terrainModelHit(spawn, model, point)
		if ok && (!found || hit.Ground > best.Ground) {
			best, found = hit, true
		}
	}
	return best, found
}

// mapVMapHeight mirrors VMapManager2::getHeight (VMapManager2.cpp:217-237) over
// the single tile's static tree: the bounded from-z ray across every spawn
// (WMO and M2 alike), nearest hit winning. vmap.enableHeight off
// (VMapManager2.cpp:219) or an absent tile file reads no hit.
// The phasemask overload's dynamic-tree leg (GetGameObjectFloor, Map.h:576)
// is not modeled: Go has no dynamic GO collision tree. A VMAP_DISABLE_HEIGHT
// row for the map (VMapManager2.cpp:219-220) makes the leg report no height.
func (s *Server) mapVMapHeight(mapID uint32, x, y, z, maxSearchDist float32) (float32, bool) {
	if s.Config.DisableVmapHeight || s.vmapDisabledFor(mapID, vmapDisableHeight) {
		return 0, false
	}
	tileX := int(float64(x)/terrainGridSize + terrainCenterGrid)
	tileY := int(float64(y)/terrainGridSize + terrainCenterGrid)
	if tileX < 0 || tileX >= 64 || tileY < 0 || tileY >= 64 {
		return 0, false
	}
	point := terrainVector{terrainMapHalfSize - x, terrainMapHalfSize - y, z}
	best, found := float32(0), false
	for _, spawn := range s.terrainTile(mapID, 63-tileX, 63-tileY) {
		if height, ok := terrainBoundedModelHit(spawn, s.terrainModel(spawn.Name), point, maxSearchDist); ok && (!found || height > best) {
			best, found = height, true
		}
	}
	return best, found
}

// mapHeight mirrors Map::GetHeight (Map.cpp:2489-2525), the engine-internal
// form: the .map grid height counts only when fuzzyGe(z, gridHeight -
// GROUND_HEIGHT_TOLERANCE), the vmap ray counts only within maxSearchDist
// below z, and the selection prefers the vmap height when it is above the
// grid height or nearer to z. Both legs are gated on > INVALID_HEIGHT in
// C++ (a hole or flat-INVALID grid height and an unresolved vmap ray read
// as no height), so the second return is false whenever the C++ result
// would be at or below the sentinel. The phasemask overload's
// dynamic-tree leg (GetGameObjectFloor, Map.h:569) is not modeled.
func (s *Server) mapHeight(mapID uint32, x, y, z float32, checkVMap bool, maxSearchDist float32) (float32, bool) {
	gridHeight, gridOK := s.mapGridHeight(mapID, x, y)
	mapHeight, mapOK := float32(0), false
	if gridOK && gridHeight > terrainInvalidHeight && g3dFuzzyGe(z, gridHeight-terrainGroundTolerance) {
		mapHeight, mapOK = gridHeight, true
	}
	if checkVMap {
		if vmapHeight, ok := s.mapVMapHeight(mapID, x, y, z, maxSearchDist); ok && vmapHeight > terrainInvalidHeight {
			if mapOK {
				if vmapHeight > mapHeight || math.Abs(float64(mapHeight-z)) > math.Abs(float64(vmapHeight-z)) {
					return vmapHeight, true
				}
				return mapHeight, true
			}
			return vmapHeight, true
		}
	}
	return mapHeight, mapOK
}

// worldObjectMapHeight is WorldObject::GetMapHeight (Object.cpp:
// 3661-3668): the search origin lifts by the object's collision
// height (0 for non-units, Object.h:537; Unit::GetCollisionHeight
// otherwise) unless z is MAX_HEIGHT, then Map::GetHeight with the
// phasemask overload's dynamic-tree leg unmodeled (mapVMapHeight
// comment). The second return is false for INVALID_HEIGHT.
func (s *Server) worldObjectMapHeight(mapID uint32, x, y, z, collisionHeight float32, vmap bool, distanceToSearch float32) (float32, bool) {
	if z != terrainMaxHeight {
		z += collisionHeight
	}
	return s.mapHeight(mapID, x, y, z, vmap, distanceToSearch)
}

// worldObjectFloorZ is WorldObject::GetFloorZ (Object.cpp:3647-3652)
// for an in-world object: max(m_staticFloorZ, GetGameObjectFloor(
// phase, x, y, z + collisionHeight)). Go has no dynamic GO collision
// tree, so the bounded-ray mapHeight searched from the same lifted
// origin stands in for the game-object floor when the static floor
// fails to resolve; when the static floor resolves it wins outright,
// where C++ could still take a higher dynamic floor (residual). The
// !IsInWorld arm (static floor only) has no Go caller: every call
// site is a live unit or a spawn being placed.
func (s *Server) worldObjectFloorZ(mapID uint32, x, y, z, collisionHeight float32) (float32, bool) {
	if floorZ, ok := s.mapStaticFloorZ(mapID, x, y, z); ok {
		return floorZ, true
	}
	return s.mapHeight(mapID, x, y, z+collisionHeight, true, terrainDefaultHeightSearch)
}

// fullTerrainStatus is PositionFullTerrainStatus (Map.h:173-189) as
// Map::GetFullTerrainStatusForPosition fills it: the resolved area, the
// selected floor, outdoors, and the liquid status with its data when
// liquidInfo is set (the C++ Optional<LiquidData>).
type fullTerrainStatus struct {
	areaID       uint32
	floorZ       float32
	outdoors     bool
	liquidStatus uint32
	liquidInfo   liquidData
	liquidOK     bool
}

// vmapAreaLiquidData is VMAP::AreaAndLiquidData (IVMapManager.h:53-72)
// from the static tree: floorZ starts at VMAP_INVALID_HEIGHT, areaInfo
// carries the hit group's root/ADT/group triple and MOGP flags, and
// liquidInfo the group's liquid type and world-space level.
type vmapAreaLiquidData struct {
	floorZ      float32
	areaInfo    bool
	root        uint32
	adt         uint16
	group       uint32
	mogpFlags   uint32
	liquidInfo  bool
	liquidType  uint32
	liquidLevel float32
}

// mapVMapHit is the single tile's static-tree location query shared by
// GetLiquidLevel and getAreaAndLiquidData: WMO spawns only, the highest
// triangle hit below the point winning (terrainModelHit).
func (s *Server) mapVMapHit(mapID uint32, x, y, z float32) (terrainSpawn, *terrainModel, terrainWMOHit, bool) {
	if s == nil || s.terrainTiles == nil || s.terrainModels == nil {
		return terrainSpawn{}, nil, terrainWMOHit{}, false
	}
	tileX := int(float64(x)/terrainGridSize + terrainCenterGrid)
	tileY := int(float64(y)/terrainGridSize + terrainCenterGrid)
	if tileX < 0 || tileX >= 64 || tileY < 0 || tileY >= 64 {
		return terrainSpawn{}, nil, terrainWMOHit{}, false
	}
	point := terrainVector{terrainMapHalfSize - x, terrainMapHalfSize - y, z}
	var bestSpawn terrainSpawn
	var bestModel *terrainModel
	var bestHit terrainWMOHit
	found := false
	for _, spawn := range s.terrainTile(mapID, 63-tileX, 63-tileY) {
		model := s.terrainModel(spawn.Name)
		if hit, ok := terrainModelHit(spawn, model, point); ok && (!found || hit.Ground > bestHit.Ground) {
			bestSpawn, bestModel, bestHit, found = spawn, model, hit, true
		}
	}
	return bestSpawn, bestModel, bestHit, found
}

// mapVMapGroupLiquid resolves the hit group's LIQU height at the point
// to a world-space level with the C++ no-tilt formula (model height *
// scale + spawn Z), reporting the LiquidType.dbc entry. A group with
// no liquid or a point outside the liquid tiles reports false
// (GroupModel::GetLiquidLevel, WorldModel.cpp:432).
func mapVMapGroupLiquid(spawn terrainSpawn, model *terrainModel, hit terrainWMOHit, x, y, z float32) (uint32, float32, bool) {
	if model == nil {
		return 0, 0, false
	}
	var group *terrainGroup
	for i := range model.Groups {
		if model.Groups[i].ID == hit.Group {
			group = &model.Groups[i]
			break
		}
	}
	if group == nil || group.Liquid == nil {
		return 0, 0, false
	}
	point := terrainVector{terrainMapHalfSize - x, terrainMapHalfSize - y, z}
	modelHeight, ok := group.Liquid.heightAt(terrainModelPoint(spawn, point))
	if !ok {
		return 0, 0, false
	}
	scale := spawn.Scale
	if scale == 0 {
		scale = 1
	}
	return group.Liquid.Type, modelHeight*scale + spawn.Position.Z, true
}

// mapVMapAreaAndLiquidData mirrors VMapManager2::getAreaAndLiquidData
// (VMapManager2.cpp:282-313) over the single tile's static tree. A
// VMAP_DISABLE_LIQUIDSTATUS row leaves floorZ at z unless the area-info
// leg finds a WMO, whose ground then replaces it, and never reports
// liquid; otherwise the hit group's ground is floorZ, its liquid is
// reported only when the req-type gate passes, and areaInfo is
// suppressed by a VMAP_DISABLE_AREAFLAG row.
func (s *Server) mapVMapAreaAndLiquidData(mapID uint32, x, y, z float32, reqLiquidType uint8) vmapAreaLiquidData {
	data := vmapAreaLiquidData{floorZ: terrainInvalidHeight}
	if s.vmapDisabledFor(mapID, vmapDisableLiquidStatus) {
		data.floorZ = z
		if hit, found := s.mapWMOAreaInfo(mapID, x, y, z); found {
			data.floorZ = hit.Ground
			data.areaInfo, data.root, data.adt, data.group, data.mogpFlags = true, hit.Root, hit.ADT, hit.Group, hit.MogpFlags
		}
		return data
	}
	spawn, model, hit, found := s.mapVMapHit(mapID, x, y, z)
	if !found {
		return data
	}
	data.floorZ = hit.Ground
	if entry, level, ok := mapVMapGroupLiquid(spawn, model, hit, x, y, z); ok {
		var flags uint32
		if s.Data != nil {
			if bank, bankOK := s.Data.LiquidTypeSoundBank(entry); bankOK {
				flags = uint32(1) << bank
			}
		}
		if reqLiquidType == 0 || flags&uint32(reqLiquidType) != 0 {
			data.liquidInfo, data.liquidType, data.liquidLevel = true, entry, level
		}
	}
	if !s.vmapDisabledFor(mapID, vmapDisableAreaFlag) {
		data.areaInfo, data.root, data.adt, data.group, data.mogpFlags = true, hit.Root, hit.ADT, hit.Group, hit.MogpFlags
	}
	return data
}

// mapFullTerrainStatus mirrors Map::GetFullTerrainStatusForPosition
// (Map.cpp:2740-2877) over the static tree: the floor is the grid
// height or the enclosing WMO's ground, whichever the fuzzy gates
// select; a selected WMO supplies area and outdoors through its
// WMOAreaTable row (mogpFlags 0x8, Flags 4/2) and blocks grid liquid
// in interiors (MOGP 0x2000), while no WMO (or a WMO without area
// info) leaves the grid area, the area-flag outdoors rule, and grid
// liquid in place; WMO liquid above the floor wins unless grid liquid
// sits higher. The dynamic-tree leg (dynData, Map.cpp:2750,2774-2779)
// is not modeled: Go has no dynamic GO collision tree.
func (s *Server) mapFullTerrainStatus(mapID uint32, x, y, z float32, reqLiquidType uint8, collisionHeight float32) fullTerrainStatus {
	if s == nil {
		return fullTerrainStatus{floorZ: terrainInvalidHeight, outdoors: true, liquidStatus: liquidStatusNoWater}
	}
	vmapData := s.mapVMapAreaAndLiquidData(mapID, x, y, z, reqLiquidType)
	gridAreaID, _ := s.mapAreaID(mapID, x, y)
	gridMapHeight := terrainInvalidHeight
	if h, ok := s.mapGridHeight(mapID, x, y); ok {
		gridMapHeight = h
	}
	useGridLiquid := true
	data := fullTerrainStatus{floorZ: terrainInvalidHeight, outdoors: true, liquidStatus: liquidStatusNoWater}
	if gridMapHeight > terrainInvalidHeight && g3dFuzzyGe(z, gridMapHeight-terrainGroundTolerance) {
		data.floorZ = gridMapHeight
	}
	wmoData := false
	if vmapData.floorZ > terrainInvalidHeight &&
		g3dFuzzyGe(z, vmapData.floorZ-terrainGroundTolerance) &&
		(g3dFuzzyLt(z, gridMapHeight-terrainGroundTolerance) || vmapData.floorZ > gridMapHeight) {
		data.floorZ = vmapData.floorZ
		wmoData = true
	}
	if wmoData {
		if vmapData.areaInfo {
			data.outdoors = vmapData.mogpFlags&0x8 != 0
			if s.Data != nil {
				if wmoAreaID, wmoFlags, found, err := s.Data.WMOAreaEntry(int32(vmapData.root), int32(vmapData.adt), int32(vmapData.group)); err == nil && found {
					data.areaID = wmoAreaID
					if wmoFlags&4 != 0 {
						data.outdoors = true
					} else if wmoFlags&2 != 0 {
						data.outdoors = false
					}
				}
			}
			if data.areaID == 0 {
				data.areaID = gridAreaID
			}
			useGridLiquid = vmapData.mogpFlags&0x2000 == 0
		}
	} else {
		data.areaID = gridAreaID
		if s.Data != nil {
			if area, found, err := s.Data.Area(data.areaID); err == nil && found {
				data.outdoors = area.Flags&(areaFlagInside|areaFlagOutside) != areaFlagInside
			}
		}
	}
	if data.areaID == 0 && s.Data != nil {
		if mapEntry, ok, err := s.Data.Map(mapID); err == nil && ok {
			data.areaID = mapEntry.AreaTableID
		}
	}
	if wmoData && vmapData.liquidInfo && vmapData.liquidLevel > vmapData.floorZ {
		entry := vmapData.liquidType
		if mapID == 530 && entry == 2 {
			entry = 15
		}
		var bank uint32
		if s.Data != nil {
			bank, _ = s.Data.LiquidTypeSoundBank(entry)
		}
		if entry != 0 && entry < 21 {
			if override := liquidTypeOverride(s, data.areaID, bank); override != 0 && s.Data != nil {
				if overrideBank, ok := s.Data.LiquidTypeSoundBank(override); ok {
					entry, bank = override, overrideBank
				}
			}
		}
		data.liquidInfo = liquidData{entry: entry, typeFlags: uint8(uint32(1) << bank), level: vmapData.liquidLevel, depthLevel: vmapData.floorZ}
		data.liquidOK = true
		delta := vmapData.liquidLevel - z
		switch {
		case delta > collisionHeight:
			data.liquidStatus = liquidStatusUnderWater
		case delta > 0:
			data.liquidStatus = liquidStatusInWater
		case delta > -0.1:
			data.liquidStatus = liquidStatusWaterWalk
		default:
			data.liquidStatus = liquidStatusAboveWater
		}
	}
	if useGridLiquid {
		if gs, gd := s.mapGridLiquidStatus(mapID, x, y, z, reqLiquidType, collisionHeight); gs != liquidStatusNoWater && (!wmoData || gd.level > vmapData.floorZ) {
			if mapID == 530 && gd.entry == 2 {
				gd.entry = 15
			}
			data.liquidInfo, data.liquidOK, data.liquidStatus = gd, true, gs
		}
	}
	return data
}

// mapStaticFloorZ is the m_staticFloorZ twin (WorldObject::GetFloorZ's
// first leg, Object.cpp:3647-3652): the floorZ of
// Map::GetFullTerrainStatusForPosition (Map.cpp:2761-2779) as stored by
// WorldObject::ProcessPositionDataChanged (Object.cpp:1102) — refreshed
// on every Unit::UpdatePosition and on CreatureRelocation, so it is the
// current-position floor, not a spawn cache. It differs from mapHeight
// (Map::GetHeight, Map.cpp:2489-2527) in the vmap leg — the
// enclosing-WMO ground here versus the bounded ray over WMO and M2
// alike there — and in selection: nearer-to-z never wins here. The
// second return is false for the INVALID_HEIGHT sentinel, which
// callers must not use as a Z.
func (s *Server) mapStaticFloorZ(mapID uint32, x, y, z float32) (float32, bool) {
	floorZ := s.mapFullTerrainStatus(mapID, x, y, z, liquidTypeAll, terrainDefaultCollisionHeight).floorZ
	if floorZ <= terrainInvalidHeight {
		return 0, false
	}
	return floorZ, true
}

// vmapLiquid is the VMapManager2::GetLiquidLevel result (VMapManager2.cpp:
// 254-285) reduced to what Map::GetLiquidStatus consumes: the world-space
// liquid level, the ground under the point, the LiquidType.dbc entry, the
// hit group's MOGP flags, and the entry's SoundBank for the req-type gate
// (GetLiquidFlags, DBCStores.cpp:871-877: 1 << SoundBank, 0 unresolved).
type vmapLiquid struct {
	hit       bool
	level     float32
	ground    float32
	entry     uint32
	mogpFlags uint32
	soundBank uint32
	soundOK   bool
}

// mapVMapLiquidStatus is the vmap leg of Map::GetLiquidStatus
// (Map.cpp:2649-2671) via VMapManager2::GetLiquidLevel
// (VMapManager2.cpp:254-280): the single tile's static tree, WMO
// spawns only, the highest triangle hit below the point, and the
// req-type gate applied to the hit type. GetLiquidLevel writes the
// ground (and type/MOGP flags) before its req-type and liquid-level
// false returns, so a hit group with no liquid, a point outside the
// liquid tiles, or a failed req gate still reports hit with the
// ground set — the Map-level grid leg must then beat that ground —
// while a disabled tile or no hit leaves the ground at
// INVALID_HEIGHT. Grid liquid stays enabled on every false return.
func (s *Server) mapVMapLiquidStatus(mapID uint32, x, y, z float32, reqLiquidType uint8) (vmapLiquid, bool) {
	// VMapManager2::GetLiquidLevel (VMapManager2.cpp:256-257): a
	// VMAP_DISABLE_LIQUIDSTATUS row makes the vmap leg report nothing.
	if s.vmapDisabledFor(mapID, vmapDisableLiquidStatus) {
		return vmapLiquid{}, false
	}
	spawn, model, hit, found := s.mapVMapHit(mapID, x, y, z)
	if !found {
		return vmapLiquid{}, false
	}
	out := vmapLiquid{hit: true, ground: hit.Ground, mogpFlags: hit.MogpFlags}
	entry, level, ok := mapVMapGroupLiquid(spawn, model, hit, x, y, z)
	if ok {
		out.entry, out.level = entry, level
		if s.Data != nil {
			out.soundBank, out.soundOK = s.Data.LiquidTypeSoundBank(entry)
		}
	}
	if reqLiquidType != 0 {
		var flags uint32
		if out.soundOK {
			flags = uint32(1) << out.soundBank
		}
		if flags&uint32(reqLiquidType) == 0 {
			return out, false
		}
	}
	if !ok {
		return out, false
	}
	return out, true
}

// mapLiquidStatus mirrors Map::GetLiquidStatus (Map.cpp:2649-2738):
// the vmap leg first, grid liquid skipped inside WMO interiors (MOGP
// flag 0x2000, Map.cpp:2543-2546) only when vmap liquid resolves, the
// fuzzyGe ground-tolerance gate, the vmap data arm (the 530
// entry-2-to-15 quirk applied before the SoundBank lookup and the
// WMO-aware area LiquidTypeID override for entries under 21,
// type_flags 1 << SoundBank with bank 0 for an unresolved entry, and
// the collision-height delta thresholds), and the grid leg overriding
// only when its level exceeds the vmap ground — including the ground
// a failed vmap leg still reported.
func (s *Server) mapLiquidStatus(mapID uint32, x, y, z float32, reqLiquidType uint8, collisionHeight float32) (uint32, liquidData) {
	result := liquidStatusNoWater
	out := liquidData{}
	ground := terrainInvalidHeight
	useGrid := true
	if vmap, ok := s.mapVMapLiquidStatus(mapID, x, y, z, reqLiquidType); vmap.hit {
		ground = vmap.ground
		if ok {
			useGrid = vmap.mogpFlags&0x2000 == 0
			if vmap.level > vmap.ground && g3dFuzzyGe(z, vmap.ground-terrainGroundTolerance) {
				entry := vmap.entry
				if mapID == 530 && entry == 2 {
					entry = 15
				}
				var bank uint32
				if s.Data != nil {
					bank, _ = s.Data.LiquidTypeSoundBank(entry)
				}
				if entry != 0 && entry < 21 && s.Data != nil {
					if _, areaID := s.zoneAndAreaID(mapID, x, y, z, 0); areaID != 0 {
						if override := liquidTypeOverride(s, areaID, bank); override != 0 {
							if overrideBank, overrideOK := s.Data.LiquidTypeSoundBank(override); overrideOK {
								entry, bank = override, overrideBank
							}
						}
					}
				}
				out = liquidData{entry: entry, typeFlags: uint8(uint32(1) << bank), level: vmap.level, depthLevel: vmap.ground}
				delta := vmap.level - z
				switch {
				case delta > collisionHeight:
					return liquidStatusUnderWater, out
				case delta > 0:
					return liquidStatusInWater, out
				case delta > -0.1:
					return liquidStatusWaterWalk, out
				default:
					result = liquidStatusAboveWater
				}
			}
		}
	}
	if useGrid {
		if gs, gd := s.mapGridLiquidStatus(mapID, x, y, z, reqLiquidType, collisionHeight); gs != liquidStatusNoWater && gd.level > ground {
			if mapID == 530 && gd.entry == 2 {
				gd.entry = 15
			}
			return gs, gd
		}
	}
	return result, out
}

func (s *Server) mapAreaID(mapID uint32, x, y float32) (uint32, bool) {
	gx, gy, ok := gridMapFileCoords(x, y)
	if !ok {
		return 0, false
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, gx, gy))
	file, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer file.Close()
	header := make([]byte, 44)
	if _, err := io.ReadFull(file, header); err != nil || string(header[:4]) != "MAPS" || string(header[4:8]) != "v1.9" {
		return 0, false
	}
	areaOffset := binary.LittleEndian.Uint32(header[12:16])
	if areaOffset == 0 {
		return 0, false
	}
	if _, err := file.Seek(int64(areaOffset), io.SeekStart); err != nil {
		return 0, false
	}
	areaHeader := make([]byte, 8)
	if _, err := io.ReadFull(file, areaHeader); err != nil || string(areaHeader[:4]) != "AREA" {
		return 0, false
	}
	flags := binary.LittleEndian.Uint16(areaHeader[4:6])
	gridArea := uint32(binary.LittleEndian.Uint16(areaHeader[6:8]))
	if flags&terrainAreaNoArea != 0 {
		return gridArea, gridArea != 0
	}
	// A short area array still leaves _gridArea set and the partial
	// _areaMap in place in C++ (loadAreaData assigns before reading);
	// the unread tail is uninitialized there and zero here.
	areas := make([]byte, 16*16*2)
	_, _ = io.ReadFull(file, areas)
	localX := int(16*(32-x/533.3333)) & 15
	localY := int(16*(32-y/533.3333)) & 15
	index := (localX*16 + localY) * 2
	areaID := uint32(binary.LittleEndian.Uint16(areas[index : index+2]))
	return areaID, areaID != 0
}

// terrainInvalidHeight is INVALID_HEIGHT (Map.h:285), the sentinel
// GridMap::getHeight returns for a missing tile, a hole, or a flat tile
// whose extractor wrote no height; Eluna Map:GetHeight pushes nil for it.
const terrainInvalidHeight = float32(-100000)

// terrainInvalidHeightValue is VMAP_INVALID_HEIGHT_VALUE
// (IVMapManager.h:50), the value Map::GetHeight /
// GetWaterOrGroundLevel actually return when no height resolves,
// as opposed to the INVALID_HEIGHT check sentinel above.
const terrainInvalidHeightValue = float32(-200000)

const (
	terrainHeightNoHeight        = 0x0001
	terrainHeightAsInt16         = 0x0002
	terrainHeightAsInt8          = 0x0004
	terrainHeightHasFlightBounds = 0x0008
)

const (
	terrainLiquidNoType   = 0x0001
	terrainLiquidNoHeight = 0x0002
)

// ZLiquidStatus values (Map.h:145-149) and MAP_LIQUID_TYPE_* bits
// (Map.h:155-163) for GridMap::GetLiquidStatus.
const (
	liquidStatusNoWater    uint32 = 0x00000000
	liquidStatusAboveWater uint32 = 0x00000001
	liquidStatusWaterWalk  uint32 = 0x00000002
	liquidStatusInWater    uint32 = 0x00000004
	liquidStatusUnderWater uint32 = 0x00000008

	liquidTypeWater     uint8 = 0x01
	liquidTypeOcean     uint8 = 0x02
	liquidTypeMagma     uint8 = 0x04
	liquidTypeSlime     uint8 = 0x08
	liquidTypeAll       uint8 = 0x0F
	liquidTypeDarkWater uint8 = 0x10
)

// terrainDefaultCollisionHeight is DEFAULT_COLLISION_HEIGHT (Object.h:69),
// the collision height Map::GetLiquidStatus callers pass when they have no
// unit-specific value.
const terrainDefaultCollisionHeight = float32(2.03128)

var terrainHoleTabH = [4]uint16{0x1111, 0x2222, 0x4444, 0x8888}
var terrainHoleTabV = [4]uint16{0x000F, 0x00F0, 0x0F00, 0xF000}

// gridMapFileCoords is the grid selection of Map::GetGrid
// (Map.cpp:2451-2461): gx = (int)(CENTER_GRID_ID - x/SIZE_OF_GRIDS) in
// float arithmetic, and the .map file carries gx directly
// (EnsureGridCreated(GridCoord(63-gx, 63-gy)) flips back in
// EnsureGridCreated_i before LoadMap names the file). The third
// return is false outside the 64x64 grid, where C++ indexes GridMaps
// out of bounds; callers read their no-grid fallback there.
func gridMapFileCoords(x, y float32) (int, int, bool) {
	gx := int(32 - x/533.3333)
	gy := int(32 - y/533.3333)
	return gx, gy, gx >= 0 && gx < 64 && gy >= 0 && gy < 64
}

// mapLiquidChunkLoads reports whether GridMap::loadLiquidData
// (Map.cpp:2007-2043) would succeed on this .map image: a zero liquid
// offset skips the chunk, otherwise the MLIQ fourcc must match, the
// entry/flags arrays must be present unless MAP_LIQUID_NO_TYPE, and
// the width*height level map unless MAP_LIQUID_NO_HEIGHT. A failure
// here leaves the holes chunk unloaded (loadData order), even though
// the partial liquid arrays stay in place for GetLiquidStatus.
func mapLiquidChunkLoads(data []byte) bool {
	offset := binary.LittleEndian.Uint32(data[28:32])
	if offset == 0 {
		return true
	}
	if int(offset)+16 > len(data) || string(data[offset:offset+4]) != "MLIQ" {
		return false
	}
	flags := data[offset+4]
	pos := int(offset) + 16
	if flags&terrainLiquidNoType == 0 {
		if pos+256*2+256 > len(data) {
			return false
		}
		pos += 256*2 + 256
	}
	if flags&terrainLiquidNoHeight != 0 {
		return true
	}
	return pos+int(data[offset+10])*int(data[offset+11])*4 <= len(data)
}

// mapAreaChunkLoads reports whether GridMap::loadAreaData
// (Map.cpp:1899-1915) would succeed on this .map image: a zero area
// offset skips the chunk, otherwise the AREA fourcc must match and the
// 16x16 area array must be present unless MAP_AREA_NO_AREA is set.
// loadData loads chunks in area, height, liquid, holes order and stops
// at the first failure, so a failed area chunk leaves every later
// chunk unloaded even when its own bytes are intact.
func mapAreaChunkLoads(data []byte) bool {
	offset := binary.LittleEndian.Uint32(data[12:16])
	if offset == 0 {
		return true
	}
	if int(offset)+8 > len(data) || string(data[offset:offset+4]) != "AREA" {
		return false
	}
	flags := binary.LittleEndian.Uint16(data[offset+4 : offset+6])
	return flags&terrainAreaNoArea != 0 || int(offset)+8+16*16*2 <= len(data)
}

// mapHeightChunkLoads reports whether GridMap::loadHeightData
// (Map.cpp:1917-2004) would succeed on this .map image: a zero height
// offset skips the chunk, otherwise the MHGT fourcc must match, the
// V9/V8 arrays must be present in the flagged encoding (unless
// MAP_HEIGHT_NO_HEIGHT), and the flight-bounds int16[9] pair must be
// present when MAP_HEIGHT_HAS_FLIGHT_BOUNDS is set. A failure here
// leaves the liquid and holes chunks unloaded (loadData order), even
// though the height itself may still read as the flat gridHeight.
func mapHeightChunkLoads(data []byte) bool {
	offset := binary.LittleEndian.Uint32(data[20:24])
	if offset == 0 {
		return true
	}
	if int(offset)+16 > len(data) || string(data[offset:offset+4]) != "MHGT" {
		return false
	}
	flags := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
	pos := int(offset) + 16
	if flags&terrainHeightNoHeight == 0 {
		size := 129*129*4 + 128*128*4
		switch {
		case flags&terrainHeightAsInt16 != 0:
			size = 129*129*2 + 128*128*2
		case flags&terrainHeightAsInt8 != 0:
			size = 129*129 + 128*128
		}
		if pos+size > len(data) {
			return false
		}
		pos += size
	}
	return flags&terrainHeightHasFlightBounds == 0 || pos+9*2*2 <= len(data)
}

// mapGridHeight is GridMap::getHeight (Map.cpp:2070-2295) over the .map
// v1.9 MHGT chunk: the 44-byte file header carries the height chunk at
// [20:24] (map_fileheader, Map.h:90), the chunk header is fourcc MHGT +
// flags + gridHeight + gridMaxHeight (map_heightHeader, Map.h:119), and
// the V9 (129x129) / V8 (128x128) arrays follow in float, uint16, or
// uint8 form selected by the flags (checked in the C++ order: int16,
// then int8, then float). A zero height offset means no height data
// and reads invalid, the same as a missing tile file or a failed area
// chunk ahead of it in loadData order; short V9/V8 arrays read the
// flat header gridHeight, because loadHeightData stores it before the
// array reads and the height function pointer only leaves
// getHeightFromFlat after they succeed. The holes chunk (256
// uint16 at the header holes offset, read only when holesSize is set,
// exactly as loadData gates it) makes its cells read invalid.
func (s *Server) mapGridHeight(mapID uint32, x, y float32) (float32, bool) {
	if s == nil {
		return 0, false
	}
	gx, gy, ok := gridMapFileCoords(x, y)
	if !ok {
		return 0, false
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, gx, gy))
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 44 || string(data[:4]) != "MAPS" || string(data[4:8]) != "v1.9" {
		return 0, false
	}
	if !mapAreaChunkLoads(data) {
		return 0, false
	}
	heightOffset := binary.LittleEndian.Uint32(data[20:24])
	if heightOffset == 0 || int(heightOffset)+16 > len(data) || string(data[heightOffset:heightOffset+4]) != "MHGT" {
		return 0, false
	}
	flags := binary.LittleEndian.Uint32(data[heightOffset+4 : heightOffset+8])
	gridHeight := math.Float32frombits(binary.LittleEndian.Uint32(data[heightOffset+8 : heightOffset+12]))
	gridMaxHeight := math.Float32frombits(binary.LittleEndian.Uint32(data[heightOffset+12 : heightOffset+16]))
	if flags&terrainHeightNoHeight != 0 {
		return gridHeight, true
	}
	pos := int(heightOffset) + 16
	arrayEnd := pos
	var v9, v8 func(int) float32
	scale, offset := float32(1), float32(0)
	switch {
	case flags&terrainHeightAsInt16 != 0:
		if pos+129*129*2+128*128*2 > len(data) {
			return gridHeight, true
		}
		raw9 := make([]uint16, 129*129)
		for i := range raw9 {
			raw9[i] = binary.LittleEndian.Uint16(data[pos+i*2:])
		}
		pos += 129 * 129 * 2
		raw8 := make([]uint16, 128*128)
		for i := range raw8 {
			raw8[i] = binary.LittleEndian.Uint16(data[pos+i*2:])
		}
		v9 = func(i int) float32 { return float32(raw9[i]) }
		v8 = func(i int) float32 { return float32(raw8[i]) }
		scale, offset = (gridMaxHeight-gridHeight)/65535, gridHeight
		arrayEnd = pos + 128*128*2
	case flags&terrainHeightAsInt8 != 0:
		if pos+129*129+128*128 > len(data) {
			return gridHeight, true
		}
		raw9 := make([]uint8, 129*129)
		copy(raw9, data[pos:pos+129*129])
		pos += 129 * 129
		raw8 := make([]uint8, 128*128)
		copy(raw8, data[pos:pos+128*128])
		v9 = func(i int) float32 { return float32(raw9[i]) }
		v8 = func(i int) float32 { return float32(raw8[i]) }
		scale, offset = (gridMaxHeight-gridHeight)/255, gridHeight
		arrayEnd = pos + 128*128
	default:
		if pos+129*129*4+128*128*4 > len(data) {
			return gridHeight, true
		}
		raw9 := make([]float32, 129*129)
		for i := range raw9 {
			raw9[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[pos+i*4:]))
		}
		pos += 129 * 129 * 4
		raw8 := make([]float32, 128*128)
		for i := range raw8 {
			raw8[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[pos+i*4:]))
		}
		v9 = func(i int) float32 { return raw9[i] }
		v8 = func(i int) float32 { return raw8[i] }
		arrayEnd = pos + 128*128*4
	}
	var holes []uint16
	// The holes chunk loads last: a flight-bounds or liquid load
	// failure ahead of it leaves _holes null and every cell solid,
	// even though the height arrays above stay usable.
	flightBoundsLoad := flags&terrainHeightHasFlightBounds == 0 || arrayEnd+9*2*2 <= len(data)
	if binary.LittleEndian.Uint32(data[40:44]) != 0 && flightBoundsLoad && mapLiquidChunkLoads(data) {
		// loadHolesData runs last: a short holes chunk leaves the
		// partial _holes in place (unread tail uninitialized in C++,
		// zero here) and the height data fully usable.
		holesOffset := int(binary.LittleEndian.Uint32(data[36:40]))
		holes = make([]uint16, 256)
		for i := range holes {
			if holesOffset+i*2+2 <= len(data) {
				holes[i] = binary.LittleEndian.Uint16(data[holesOffset+i*2:])
			}
		}
	}
	interp, hole := terrainInterpolateGridHeight(v9, v8, holes, x, y)
	if hole {
		return terrainInvalidHeight, true
	}
	return interp*scale + offset, true
}

// mapMinHeight is Map::GetMinHeight (Map.cpp:2535-2541) over the
// flight-bounds planes loadHeightData builds (Map.cpp:1961-2001):
// when MAP_HEIGHT_HAS_FLIGHT_BOUNDS is set, the max/min int16[9] pair
// after the height arrays defines eight min-height planes over the
// tile quarters, and GridMap::getMinHeight (Map.cpp:2310-2338) picks
// the quarter from the double-grid parity and intersects the vertical
// ray through the grid-local point with that plane. No tile, no
// flight bounds, or a failed area/height load ahead of the planes
// reads the -500 no-planes fallback. The max heights are stored in
// C++ only as the fread pair; no plane is built from them.
func (s *Server) mapMinHeight(mapID uint32, x, y float32) float32 {
	if s == nil {
		return -500
	}
	fileGX, fileGY, ok := gridMapFileCoords(x, y)
	if !ok {
		return -500
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, fileGX, fileGY))
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 44 || string(data[:4]) != "MAPS" || string(data[4:8]) != "v1.9" || !mapAreaChunkLoads(data) {
		return -500
	}
	heightOffset := binary.LittleEndian.Uint32(data[20:24])
	if heightOffset == 0 || int(heightOffset)+16 > len(data) || string(data[heightOffset:heightOffset+4]) != "MHGT" {
		return -500
	}
	flags := binary.LittleEndian.Uint32(data[heightOffset+4 : heightOffset+8])
	if flags&terrainHeightHasFlightBounds == 0 {
		return -500
	}
	pos := int(heightOffset) + 16
	if flags&terrainHeightNoHeight == 0 {
		size := 129*129*4 + 128*128*4
		switch {
		case flags&terrainHeightAsInt16 != 0:
			size = 129*129*2 + 128*128*2
		case flags&terrainHeightAsInt8 != 0:
			size = 129*129 + 128*128
		}
		if pos+size > len(data) {
			return -500
		}
		pos += size
	}
	if pos+9*2*2 > len(data) {
		return -500
	}
	var minHeights [9]int16
	for i := range minHeights {
		minHeights[i] = int16(binary.LittleEndian.Uint16(data[pos+18+i*2:]))
	}
	const sizeOfGrids = float32(533.3333)
	gridCoordX := int((float64(x)-float64(sizeOfGrids/2))/float64(sizeOfGrids) + 32.5)
	gridCoordY := int((float64(y)-float64(sizeOfGrids/2))/float64(sizeOfGrids) + 32.5)
	gx := x - float32(gridCoordX-32+1)*sizeOfGrids
	gy := y - float32(gridCoordY-32+1)*sizeOfGrids
	doubleGridX := int32(math.Floor(float64(-(x - sizeOfGrids*32) / (sizeOfGrids / 2))))
	doubleGridY := int32(math.Floor(float64(-(y - sizeOfGrids*32) / (sizeOfGrids / 2))))
	var quarterIndex int
	if doubleGridY&1 != 0 {
		if doubleGridX&1 != 0 {
			quarterIndex = 4
			if gx <= gy {
				quarterIndex++
			}
		} else {
			quarterIndex = 2
			if -sizeOfGrids-gx > gy {
				quarterIndex++
			}
		}
	} else if doubleGridX&1 != 0 {
		quarterIndex = 6
		if -sizeOfGrids-gx <= gy {
			quarterIndex++
		}
	} else if gx > gy {
		quarterIndex = 1
	}
	indices := [8][3]int{{3, 0, 4}, {0, 1, 4}, {1, 2, 4}, {2, 5, 4}, {5, 8, 4}, {8, 7, 4}, {7, 6, 4}, {6, 3, 4}}
	coords := [9][2]float32{
		{0, 0}, {0, -266.66666}, {0, -533.33331},
		{-266.66666, 0}, {-266.66666, -266.66666}, {-266.66666, -533.33331},
		{-533.33331, 0}, {-533.33331, -266.66666}, {-533.33331, -533.33331},
	}
	var pts [3][3]float32
	for i, idx := range indices[quarterIndex] {
		pts[i] = [3]float32{coords[idx][0], coords[idx][1], float32(minHeights[idx])}
	}
	// G3D::Plane normalizes the cross product and Ray::intersection
	// solves in float; a non-negative rate reads Vector3::inf (the
	// quarter windings keep nz negative, so that arm is unreachable
	// with the bound coords above).
	ux, uy, uz := pts[1][0]-pts[0][0], pts[1][1]-pts[0][1], pts[1][2]-pts[0][2]
	vx, vy, vz := pts[2][0]-pts[0][0], pts[2][1]-pts[0][1], pts[2][2]-pts[0][2]
	nx, ny, nz := uy*vz-uz*vy, uz*vx-ux*vz, ux*vy-uy*vx
	magnitude := float32(math.Sqrt(float64(nx*nx + ny*ny + nz*nz)))
	nx, ny, nz = nx/magnitude, ny/magnitude, nz/magnitude
	if nz >= 0 {
		return float32(math.Inf(1))
	}
	distance := nx*pts[0][0] + ny*pts[0][1] + nz*pts[0][2]
	return (distance - (gx*nx + gy*ny)) / nz
}

// mapWaterLevel is Map::GetWaterLevel (Map.cpp:2879-2884) over the .map
// v1.9 MLIQ chunk: the 44-byte file header carries the liquid chunk at
// [28:32] (map_fileheader, Map.h:90), the chunk header is fourcc MLIQ +
// flags + liquidFlags + liquidType + offsetX + offsetY + width + height +
// liquidLevel (map_liquidHeader, Map.h:130), followed by the 256-entry
// type arrays unless MAP_LIQUID_NO_TYPE and the width*height float level
// map unless MAP_LIQUID_NO_HEIGHT (loadLiquidData, Map.cpp:2007-2040).
// The second return is false only when the tile file itself is missing,
// the C++ grid-not-loaded arm where GetWaterLevel returns 0; every other
// failure reads the INVALID_HEIGHT sentinel, matching a loadData failure
// before the liquid chunk leaving the default liquid scalars in place and a
// missing liquid chunk leaving _liquidMap nil (getLiquidLevel,
// Map.cpp:2340-2343 returns the global level, itself INVALID by default).
// A failed area or height chunk also reads INVALID, since those loads
// run before the liquid load and their failure leaves the liquid
// scalars at their defaults.
// The cell math is getLiquidLevel verbatim: the grid-local coordinates
// are MAP_RESOLUTION * (CENTER_GRID_ID - coord / SIZE_OF_GRIDS), masked
// to the tile, then shifted by the liquid offsets, and an out-of-rect
// cell reads INVALID. Liquid type and flag arrays are not consulted:
// getLiquidLevel reads levels only, unlike GetLiquidStatus.
func (s *Server) mapWaterLevel(mapID uint32, x, y float32) (float32, bool) {
	if s == nil {
		return 0, false
	}
	gx, gy, ok := gridMapFileCoords(x, y)
	if !ok {
		return 0, false
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, gx, gy))
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	if len(data) < 44 || string(data[:4]) != "MAPS" || string(data[4:8]) != "v1.9" {
		return terrainInvalidHeight, true
	}
	if !mapAreaChunkLoads(data) || !mapHeightChunkLoads(data) {
		return terrainInvalidHeight, true
	}
	liquidOffset := binary.LittleEndian.Uint32(data[28:32])
	if liquidOffset == 0 {
		return terrainInvalidHeight, true
	}
	if int(liquidOffset)+16 > len(data) || string(data[liquidOffset:liquidOffset+4]) != "MLIQ" {
		return terrainInvalidHeight, true
	}
	flags := data[liquidOffset+4]
	offX := data[liquidOffset+8]
	offY := data[liquidOffset+9]
	width := data[liquidOffset+10]
	height := data[liquidOffset+11]
	liquidLevel := math.Float32frombits(binary.LittleEndian.Uint32(data[liquidOffset+12 : liquidOffset+16]))
	pos := int(liquidOffset) + 16
	if flags&terrainLiquidNoType == 0 {
		if pos+256*2+256 > len(data) {
			// Short type arrays abort loadLiquidData before the
			// level map is allocated, so getLiquidLevel reads the
			// header liquidLevel already stored.
			return liquidLevel, true
		}
		pos += 256*2 + 256
	}
	if flags&terrainLiquidNoHeight != 0 {
		return liquidLevel, true
	}
	fx := float32(128) * (32 - x/533.3333)
	fy := float32(128) * (32 - y/533.3333)
	cxInt := int32(fx)&127 - int32(offY)
	cyInt := int32(fy)&127 - int32(offX)
	if cxInt < 0 || cxInt >= int32(height) {
		return terrainInvalidHeight, true
	}
	if cyInt < 0 || cyInt >= int32(width) {
		return terrainInvalidHeight, true
	}
	cell := pos + (int(cxInt)*int(width)+int(cyInt))*4
	if cell+4 > len(data) {
		// Short level map: the partial _liquidMap stays allocated;
		// unread cells are uninitialized in C++ and zero here.
		return 0, true
	}
	return math.Float32frombits(binary.LittleEndian.Uint32(data[cell : cell+4])), true
}

// liquidData mirrors LiquidData (Map.h): the entry id, the computed
// type_flags, the liquid surface level, and the ground level under it.
type liquidData struct {
	entry      uint32
	typeFlags  uint8
	level      float32
	depthLevel float32
}

// mapGridLiquidStatus is the grid leg of Map::GetLiquidStatus
// (Map.cpp:2649-2740 via GridMap::GetLiquidStatus, Map.cpp:2360-2446) over
// the .map v1.9 MLIQ chunk: the per-cell entry (uint16) and flags (uint8)
// arrays, or the header liquidType/liquidFlags globals when
// MAP_LIQUID_NO_TYPE is set; the SoundBank-derived type bit plus the
// area LiquidTypeID override (entry < 21, parent-area fallback) when the
// DBC store resolves the entry; the requested-type mask; the level map
// or the header liquidLevel when MAP_LIQUID_NO_HEIGHT is set; and the
// ground gate against the grid height, with the delta thresholds
// (UNDER above collisionHeight, IN above 0, WATER_WALK above -0.1,
// otherwise ABOVE_WATER). A missing tile file, a missing liquid chunk,
// or a failed area/height chunk ahead of it in loadData order reads
// NO_WATER: in C++ any of those leaves the liquid scalars at their
// defaults, so the no-liquid-flags arm fires first. This is the grid
// leg only; the Map-level function is mapLiquidStatus below, which
// runs the vmap leg first. A missing DBC store or an unresolvable
// entry keeps the raw per-cell flags byte, the C++ unresolved-entry
// arm.
func (s *Server) mapGridLiquidStatus(mapID uint32, x, y, z float32, reqLiquidType uint8, collisionHeight float32) (uint32, liquidData) {
	if s == nil {
		return liquidStatusNoWater, liquidData{}
	}
	gx, gy, ok := gridMapFileCoords(x, y)
	if !ok {
		return liquidStatusNoWater, liquidData{}
	}
	path := filepath.Join(s.Config.GameDataDir, "maps", fmt.Sprintf("%03d%02d%02d.map", mapID, gx, gy))
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 44 || string(data[:4]) != "MAPS" || string(data[4:8]) != "v1.9" {
		return liquidStatusNoWater, liquidData{}
	}
	heightOffset := binary.LittleEndian.Uint32(data[20:24])
	if !mapAreaChunkLoads(data) || !mapHeightChunkLoads(data) {
		return liquidStatusNoWater, liquidData{}
	}
	liquidOffset := binary.LittleEndian.Uint32(data[28:32])
	if liquidOffset == 0 || int(liquidOffset)+16 > len(data) || string(data[liquidOffset:liquidOffset+4]) != "MLIQ" {
		return liquidStatusNoWater, liquidData{}
	}
	flags := data[liquidOffset+4]
	globalFlags := data[liquidOffset+5]
	globalEntry := uint32(binary.LittleEndian.Uint16(data[liquidOffset+6 : liquidOffset+8]))
	offX := data[liquidOffset+8]
	offY := data[liquidOffset+9]
	width := data[liquidOffset+10]
	height := data[liquidOffset+11]
	globalLevel := math.Float32frombits(binary.LittleEndian.Uint32(data[liquidOffset+12 : liquidOffset+16]))
	pos := int(liquidOffset) + 16
	var entryArr []uint16
	var flagsArr []uint8
	typeShort := false
	if flags&terrainLiquidNoType == 0 {
		// Short type arrays abort loadLiquidData with the partial
		// entry/flags arrays in place and no level map allocated,
		// so the level reads the header liquidLevel; unread cells
		// are uninitialized in C++ and zero here.
		typeShort = pos+256*2+256 > len(data)
		entryArr = make([]uint16, 256)
		for i := range entryArr {
			if pos+i*2+2 <= len(data) {
				entryArr[i] = binary.LittleEndian.Uint16(data[pos+i*2:])
			}
		}
		// _liquidFlags is allocated only after the entry array reads
		// in full; an entry-short chunk leaves it null, so the type
		// reads the header global flags over the partial entry array.
		if pos+256*2 <= len(data) {
			flagsArr = make([]uint8, 256)
			copy(flagsArr, data[pos+512:])
		}
		pos += 256*2 + 256
	}
	if globalFlags == 0 && flagsArr == nil {
		return liquidStatusNoWater, liquidData{}
	}
	fx := float32(128) * (32 - x/533.3333)
	fy := float32(128) * (32 - y/533.3333)
	xInt := int32(fx) & 127
	yInt := int32(fy) & 127
	idx := (xInt>>3)*16 + (yInt >> 3)
	rawType := globalFlags
	entry := globalEntry
	if flagsArr != nil {
		rawType = flagsArr[idx]
		entry = uint32(entryArr[idx])
	}
	liquidType := rawType
	if s.Data != nil {
		if soundBank, ok := s.Data.LiquidTypeSoundBank(entry); ok {
			liquidType = rawType & liquidTypeDarkWater
			if entry < 21 && soundBank < 4 {
				if areaID, ok := s.mapAreaID(mapID, x, y); ok {
					if override := liquidTypeOverride(s, areaID, soundBank); override != 0 {
						if overrideBank, ok := s.Data.LiquidTypeSoundBank(override); ok {
							entry = override
							soundBank = overrideBank
						}
					}
				}
			}
			liquidType |= uint8(uint32(1) << soundBank)
		}
	}
	if liquidType == 0 {
		return liquidStatusNoWater, liquidData{}
	}
	if reqLiquidType != 0 && reqLiquidType&liquidType == 0 {
		return liquidStatusNoWater, liquidData{}
	}
	lxInt := xInt - int32(offY)
	lyInt := yInt - int32(offX)
	if lxInt < 0 || lxInt >= int32(height) || lyInt < 0 || lyInt >= int32(width) {
		return liquidStatusNoWater, liquidData{}
	}
	var liquidLevel float32
	if flags&terrainLiquidNoHeight != 0 || typeShort {
		liquidLevel = globalLevel
	} else if cell := pos + (int(lxInt)*int(width)+int(lyInt))*4; cell+4 <= len(data) {
		liquidLevel = math.Float32frombits(binary.LittleEndian.Uint32(data[cell : cell+4]))
	}
	var ground float32
	if heightOffset == 0 {
		ground = terrainInvalidHeight
	} else {
		var ok bool
		ground, ok = s.mapGridHeight(mapID, x, y)
		if !ok {
			return liquidStatusNoWater, liquidData{}
		}
	}
	if liquidLevel < ground || z < ground {
		return liquidStatusNoWater, liquidData{}
	}
	out := liquidData{entry: entry, typeFlags: liquidType, level: liquidLevel, depthLevel: ground}
	delta := liquidLevel - z
	switch {
	case delta > collisionHeight:
		return liquidStatusUnderWater, out
	case delta > 0:
		return liquidStatusInWater, out
	case delta > -0.1:
		return liquidStatusWaterWalk, out
	default:
		return liquidStatusAboveWater, out
	}
}

// liquidTypeOverride is the AreaTable LiquidTypeID leg of
// GridMap::GetLiquidStatus (Map.cpp:2386-2400): the area's override for
// the entry's SoundBank slot, falling back to the parent area when the
// area override is zero. Zero means no override.
func liquidTypeOverride(s *Server, areaID uint32, soundBank uint32) uint32 {
	if s == nil || s.Data == nil || soundBank >= 4 {
		return 0
	}
	area, found, err := s.Data.Area(areaID)
	if err != nil || !found {
		return 0
	}
	if override := area.LiquidTypeID[soundBank]; override != 0 {
		return override
	}
	if area.ParentAreaID == 0 {
		return 0
	}
	parent, found, err := s.Data.Area(area.ParentAreaID)
	if err != nil || !found {
		return 0
	}
	return parent.LiquidTypeID[soundBank]
}

// mapIsInWater mirrors Map::IsInWater (Map.cpp:2912-2917): the Map-level
// liquid status over all liquid types, in or under water.
func (s *Server) mapIsInWater(mapID uint32, x, y, z float32) bool {
	status, _ := s.mapLiquidStatus(mapID, x, y, z, liquidTypeAll, terrainDefaultCollisionHeight)
	return status&(liquidStatusInWater|liquidStatusUnderWater) != 0
}

// mapIsUnderWater mirrors Map::IsUnderWater (Map.cpp:2919-2922): the
// Map-level liquid status over water and ocean only, under water.
func (s *Server) mapIsUnderWater(mapID uint32, x, y, z float32) bool {
	status, _ := s.mapLiquidStatus(mapID, x, y, z, liquidTypeWater|liquidTypeOcean, terrainDefaultCollisionHeight)
	return status&liquidStatusUnderWater != 0
}

// mapUnitIsInWater mirrors Unit::IsInWater (Unit.cpp:3276-3279): the
// unit's cached liquid status (m_liquidStatus, stored by
// ProcessPositionDataChanged from GetFullTerrainStatusForPosition)
// over MAP_ALL_LIQUIDS, in or under water. Computed at the position
// in place of the relocate-time cache, at the default collision
// height the cache's unit-specific value approximates here.
func (s *Server) mapUnitIsInWater(mapID uint32, x, y, z float32) bool {
	status := s.mapFullTerrainStatus(mapID, x, y, z, liquidTypeAll, terrainDefaultCollisionHeight).liquidStatus
	return status&(liquidStatusInWater|liquidStatusUnderWater) != 0
}

// mapUnitIsUnderWater mirrors Unit::IsUnderWater (Unit.cpp:3281-3284):
// the same cached status — under water in lava or slime as well as
// water and ocean. It differs from Map::IsUnderWater
// (Map.cpp:2919-2922), which queries water and ocean only: the Lua
// IsUnderWater binding calls the Unit version (UnitMethods.h:460-463),
// and PathGenerator::UpdateFilter (PathGenerator.cpp:680) reads it too.
func (s *Server) mapUnitIsUnderWater(mapID uint32, x, y, z float32) bool {
	status := s.mapFullTerrainStatus(mapID, x, y, z, liquidTypeAll, terrainDefaultCollisionHeight).liquidStatus
	return status&liquidStatusUnderWater != 0
}

// terrainLiquidCellKey packs the tile and the 8x8-cell liquid group a
// position falls in (the (x>>3)*16+(y>>3) index of
// GridMap::GetLiquidStatus) into one change-detection value for the
// dark-water re-evaluation in movement handling.
func terrainLiquidCellKey(x, y float32) int64 {
	fx := float32(128) * (32 - x/533.3333)
	fy := float32(128) * (32 - y/533.3333)
	gridX := int64(float64(x)/terrainGridSize + terrainCenterGrid)
	gridY := int64(float64(y)/terrainGridSize + terrainCenterGrid)
	return gridX | gridY<<6 | int64(int32(fx)&127>>3)<<12 | int64(int32(fy)&127>>3)<<16
}

// terrainInterpolateGridHeight is GridMap::getHeightFromFloat (and the
// shared triangle selection of the uint8/uint16 twins, Map.cpp:2070+):
// the grid-local coordinates are MAP_RESOLUTION * (CENTER_GRID_ID -
// coord / SIZE_OF_GRIDS), masked to the tile, and the height is the
// plane through the cell's V9 corners and its doubled V8 center. The
// int legs feed raw values here and scale the result in mapGridHeight,
// which equals the C++ (a*x + b*y + c) * multiplier + gridHeight order
// because the int values fit float32 exactly. The second return is
// the isHole arm: a hole cell reads INVALID_HEIGHT unscaled, which a
// raw int interpolation of exactly -100000 must not be mistaken for.
func terrainInterpolateGridHeight(v9, v8 func(int) float32, holes []uint16, x, y float32) (float32, bool) {
	fx := float32(128) * (32 - x/533.3333)
	fy := float32(128) * (32 - y/533.3333)
	xInt := int32(fx) & 127
	yInt := int32(fy) & 127
	fracX := fx - float32(int32(fx))
	fracY := fy - float32(int32(fy))
	if holes != nil {
		cellRow, cellCol := xInt/8, yInt/8
		holeRow, holeCol := (xInt%8)/2, (yInt-cellCol*8)/2
		hole := holes[cellRow*16+cellCol]
		if hole&terrainHoleTabH[holeCol]&terrainHoleTabV[holeRow] != 0 {
			return terrainInvalidHeight, true
		}
	}
	var a, b, c float32
	if fracX+fracY < 1 {
		if fracX > fracY {
			h1 := v9(int(xInt)*129 + int(yInt))
			h2 := v9(int(xInt+1)*129 + int(yInt))
			h5 := 2 * v8(int(xInt)*128+int(yInt))
			a, b, c = h2-h1, h5-h1-h2, h1
		} else {
			h1 := v9(int(xInt)*129 + int(yInt))
			h3 := v9(int(xInt)*129 + int(yInt+1))
			h5 := 2 * v8(int(xInt)*128+int(yInt))
			a, b, c = h5-h1-h3, h3-h1, h1
		}
	} else {
		if fracX > fracY {
			h2 := v9(int(xInt+1)*129 + int(yInt))
			h4 := v9(int(xInt+1)*129 + int(yInt+1))
			h5 := 2 * v8(int(xInt)*128+int(yInt))
			a, b, c = h2+h4-h5, h4-h2, h5-h4
		} else {
			h3 := v9(int(xInt)*129 + int(yInt+1))
			h4 := v9(int(xInt+1)*129 + int(yInt+1))
			h5 := 2 * v8(int(xInt)*128+int(yInt))
			a, b, c = h4-h3, h3+h4-h5, h5-h4
		}
	}
	return a*fracX + b*fracY + c, false
}
