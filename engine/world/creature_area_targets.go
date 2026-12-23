package world

import (
	"context"
	"math"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// areaEnemyLegGroup is one leg family of an enemy area sweep: C++ selects
// each effect's targets separately (Spell.cpp:1176 cone, 1227 area) and
// unions the lists, so a spell mixing a cone leg with a DEST-area leg
// needs one geometry per family, not one merged sweep. Cone legs center
// on the caster with the M_PI/2 arc and caster LOS; SRC-area legs center
// on the caster with center LOS; DEST-area legs center on the resolved
// destination with center LOS. A candidate passes when any group accepts
// it; each group's radius is the max over that family's legs.
type areaEnemyLegGroup struct {
	radius                    float32
	cone                      bool
	centerX, centerY, centerZ float32
}

// creatureAIAreaLegGroups is the shared per-leg-family geometry computation
// for the creature-caster enemy sweeps (Spell.cpp:1176/1227-1293). It
// duplicates the group block of creatureAIAreaEnemyPlayers and of the
// player-path spellAreaEnemyTargets rather than refactoring either: both
// twins are live and behavior-verified. A later tick may fold the twins
// onto it.
func (s *Server) creatureAIAreaLegGroups(motion *creatureMotion, spell wotlk.Spell, destX, destY, destZ float32, hasDest bool) ([]areaEnemyLegGroup, bool) {
	// WorldObjectSpellConeTargetCheck::operator() (Spell.cpp:8432): the cone
	// direction is C++-custom-attr driven — CU_CONE_BACK (set in
	// SpellMgr.cpp:2840 when SpellVisual[0] == 3879) keeps targets in the back
	// cone; otherwise the front cone at the hardcoded M_PI/2 (same read as
	// the player-path area sweep).
	backCone := len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3879
	// Spell.cpp:1282: when an effect has no radius entry (CalcRadius == 0),
	// the area radius falls back to the spell's max range — per effect via
	// GetMaxRange(IsPositiveEffect(effIndex)); the caster overload folds
	// SPELLMOD_RANGE via GetSpellModOwner (SpellInfo.cpp:3060-3072,
	// Object.cpp:2246-2268) — the pet/totem owner's session, nil for wild
	// casters.
	var maxRangePositive, maxRangeNegative float32
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	var coneRadius, srcRadius, destRadius float32
	var hasCone, hasSrc, hasDestLeg bool
	for i, eff := range spell.Effects {
		areaTargetA := isAreaEnemyTargetType(eff.ImplicitTargetA) || (eff.Effect == 27 && eff.ImplicitTargetA == 18)
		areaTargetB := (isAreaEnemyTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) || (eff.Effect == 27 && eff.ImplicitTargetB == 18)
		if eff.Effect == 0 || (!areaTargetA && !areaTargetB) {
			continue
		}
		var legRadius float32
		// SpellEffectInfo::CalcRadius(m_caster): per-level radius from the
		// DBC entry; the creature path has no client-side radius override.
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(motion.Level)); err == nil && ok && value > 0 {
				// SpellEffectInfo::CalcRadius (SpellInfo.cpp:551-574): the
				// DBC radius folds SPELLMOD_RADIUS via the mod owner.
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				legRadius = value
			} else {
				// Spell.cpp:1282: zero-radius fallback — per effect.
				effMaxRange := maxRangeNegative
				if spell.IsPositiveEffect(i) {
					effMaxRange = maxRangePositive
				}
				legRadius = effMaxRange
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		legRadius = applyCastRadiusMod(spell, legRadius)
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			// Only selecting slots contribute a group: 18 without effect 27
			// is TARGET_DEST_CASTER, a dest-setter, not a selecting leg, so
			// it must not drag a SRC-area sweep onto the dest center (28
			// stays out the same way: OBJECT_TYPE_DEST,
			// SELECT_CATEGORY_DEFAULT, SpellInfo.cpp:248; dynobj dests
			// return early in SelectImplicitDestDestTargets, Spell.cpp:1474).
			switch {
			case targetType == 24 || targetType == 54 || targetType == 104:
				hasCone = true
				if legRadius > coneRadius {
					coneRadius = legRadius
				}
			case targetType == 16 || (eff.Effect == 27 && targetType == 18):
				hasDestLeg = true
				if legRadius > destRadius {
					destRadius = legRadius
				}
			case isAreaEnemyTargetType(targetType):
				hasSrc = true
				if legRadius > srcRadius {
					srcRadius = legRadius
				}
			}
		}
	}
	// SelectImplicitAreaTargets (Spell.cpp:1227-1270): CASTER/SRC reference
	// types center on the caster; DEST reference types center on the
	// destination (m_targets.GetDstPos, Spell.cpp:1267). The resolved
	// destination rides in from the call site (inline GO-packet dest,
	// pet-path dest); without one CheckDst seeds the dst at the caster
	// (Spell.cpp:6523), never at the wire victim — the old victim
	// fallback centered DEST areas on the target instead.
	destCX, destCY, destCZ := motion.X, motion.Y, motion.Z
	if hasDestLeg && hasDest {
		destCX, destCY, destCZ = destX, destY, destZ
	}
	groups := make([]areaEnemyLegGroup, 0, 3)
	if hasCone {
		groups = append(groups, areaEnemyLegGroup{radius: coneRadius, cone: true, centerX: motion.X, centerY: motion.Y, centerZ: motion.Z})
	}
	if hasSrc {
		groups = append(groups, areaEnemyLegGroup{radius: srcRadius, centerX: motion.X, centerY: motion.Y, centerZ: motion.Z})
	}
	if hasDestLeg {
		groups = append(groups, areaEnemyLegGroup{radius: destRadius, centerX: destCX, centerY: destCY, centerZ: destCZ})
	}
	maxRadius := float32(0)
	for _, g := range groups {
		if g.radius > maxRadius {
			maxRadius = g.radius
		}
	}
	if len(groups) == 0 || maxRadius <= 0 {
		return nil, backCone
	}
	return groups, backCone
}

// creatureAIAreaEnemyCreatures is the creature-motion twin of
// creatureAIAreaEnemyPlayers: Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) selects every enemy unit in the area, not just enemy
// players, so a creature standing in a pet/inline AoE is a hit target too.
// The player twin's session-only sweep left those creatures out entirely:
// no verdict, no hit, no return trip. Returns the extra creature hits (the
// wire victim and the caster are excluded) as GUIDs in an
// unspecified order. Callers re-resolve live state from the GUIDs — the
// sweep snapshot must not hand out live motion pointers. The gates mirror the player-path motion accept:
// same map/instance, alive, not a totem, not unit-flag blocked
// (spellTargetUnitBlocked, Spell.cpp:8316/2980), hostile by the
// creature-vs-creature template verdict (factionTemplatesHostile —
// reputation terms are player-only in C++, Object.cpp:2708-2840),
// except a player-owned candidate under a player-owned caster, which
// takes the GetReactionTo arms via chainCreatureAttackHostile (chain twin:
// the CvC arm, Object.cpp:3022-3024, needs BOTH sides non-player-controlled,
// so it never fires for a player-owned candidate), and a player-owned
// candidate under a wild caster, which takes the owner's at-war verdict
// via wildCasterAttackHostile (Object.cpp:3036-3053),
// cylinder area (Spell.cpp:8409), cone arc + line of sight
// (Spell.cpp:7479-7492). The merged player+creature MaxAffectedTargets
// cap lives in creatureAIAreaEnemyTargets: C++ caps the merged area
// list (Spell.cpp:1293), not each half.
func (s *Server) creatureAIAreaEnemyCreatures(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, destX, destY, destZ float32, hasDest bool) []uint64 {
	if s == nil || motion == nil || victim == nil || !isAreaEnemySpell(spell) {
		return nil
	}
	// Spell::GetSearcherTypeMask (Spell.cpp:1836-1842): ONLY_TARGET_PLAYERS
	// / ONLY_TARGET_GHOSTS drop the CREATURE container, like the
	// player-path sweep's playersOnly arm.
	if spellSearchPlayersOnly(spell) {
		return nil
	}
	groups, backCone := s.creatureAIAreaLegGroups(motion, spell, destX, destY, destZ, hasDest)
	maxRadius := float32(0)
	for _, g := range groups {
		if g.radius > maxRadius {
			maxRadius = g.radius
		}
	}
	if len(groups) == 0 || maxRadius <= 0 {
		return nil
	}
	// A candidate passes when any leg family accepts it (Spell.cpp:7479-7492:
	// cone selection needs caster LOS, area selection needs center LOS).
	geometryPasses := func(x, y, z float32) bool {
		for _, g := range groups {
			// WorldObjectSpellAreaTargetCheck::operator() (Spell.cpp:8409): the
			// area is a cylinder — 2D distance within the radius AND |dz| within
			// the radius — not a 3D sphere.
			dx, dy := float64(x-g.centerX), float64(y-g.centerY)
			if dx*dx+dy*dy >= float64(g.radius*g.radius) || math.Abs(float64(z-g.centerZ)) > float64(g.radius) {
				continue
			}
			if g.cone {
				if backCone {
					// WorldObject::isInBack (Object.cpp:1417): !HasInArc(2*pi - arc, target).
					if hasInArc(motion.Orientation, motion.X, motion.Y, x, y, 2*math.Pi-math.Pi/2) {
						continue
					}
				} else if !hasInArc(motion.Orientation, motion.X, motion.Y, x, y, math.Pi/2) {
					continue
				}
				// Spell::CheckEffectTarget default arm (Spell.cpp:7483-7492):
				// cone selection passes losPosition == nullptr, so every cone
				// candidate needs line of sight from the caster (the motion),
				// unless SPELL_ATTR2_CAN_TARGET_NOT_IN_LOS is set.
				if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
					!s.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, x, y, z) {
					continue
				}
			} else if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
				!s.hasLineOfSightSpellCheck(motion.Map, g.centerX, g.centerY, g.centerZ, x, y, z) {
				// Spell::CheckEffectTarget default arm (Spell.cpp:7479-7481):
				// area selection passes losPosition == center, so every area
				// candidate needs line of sight from the area center.
				continue
			}
			return true
		}
		return false
	}
	// The static-spawn sweep below boxes the union of the leg families so
	// no family's candidates are cut off by another family's center.
	boxMinX, boxMinY := groups[0].centerX-groups[0].radius, groups[0].centerY-groups[0].radius
	boxMaxX, boxMaxY := groups[0].centerX+groups[0].radius, groups[0].centerY+groups[0].radius
	for _, g := range groups[1:] {
		if g.centerX-g.radius < boxMinX {
			boxMinX = g.centerX - g.radius
		}
		if g.centerY-g.radius < boxMinY {
			boxMinY = g.centerY - g.radius
		}
		if g.centerX+g.radius > boxMaxX {
			boxMaxX = g.centerX + g.radius
		}
		if g.centerY+g.radius > boxMaxY {
			boxMaxY = g.centerY + g.radius
		}
	}
	s.motionMu.Lock()
	motionMap := s.motionMapLocked(motion.Map, motion.InstanceID)
	candidates := make([]*creatureMotion, 0, len(motionMap))
	motionGUIDs := make(map[uint64]struct{}, len(motionMap))
	for _, cand := range motionMap {
		if cand != nil {
			candidates = append(candidates, cand)
			motionGUIDs[cand.GUID] = struct{}{}
		}
	}
	s.motionMu.Unlock()
	casterOwner := s.creatureAffectingPlayerSession(motion)
	seen := map[uint64]struct{}{victim.GUID: {}, motion.GUID: {}}
	var hits []uint64
	for _, cand := range candidates {
		if cand.Map != motion.Map || cand.InstanceID != motion.InstanceID || cand.Health == 0 {
			continue
		}
		if _, dup := seen[cand.GUID]; dup {
			continue
		}
		if s.isTotemGUID(cand.GUID) || spellTargetUnitBlocked(spell, cand.UnitFlags, cand.FlagsExtra, false) {
			continue
		}
		hostile := s.factionTemplatesHostile(motion.Faction, cand.Faction)
		candOwner := cand.OwnerGUID
		if candOwner == 0 {
			candOwner = cand.CharmOwnerGUID
		}
		if casterOwner != nil {
			hostile = chainCreatureAttackHostile(casterOwner, candOwner, cand.UnitFlags, hostile)
		} else {
			hostile = s.wildCasterAttackHostile(motion.Faction, candOwner, cand.UnitFlags, hostile)
		}
		if !hostile {
			continue
		}
		// Per-leg geometry: cylinder + arc + LOS of any leg family.
		if !geometryPasses(cand.X, cand.Y, cand.Z) {
			continue
		}
		seen[cand.GUID] = struct{}{}
		hits = append(hits, cand.GUID)
	}
	// Static DB spawns have no motion, so the motion-map sweep above
	// misses them: the ally twin's WorldStore sweep runs here too —
	// same bounding-box query, same gates (map, alive, totem, flag arm,
	// hostile faction, cylinder), plus the cone arc and cone LOS when
	// this is a cone area (the ally twin has no cone leg), skipping
	// GUIDs that already have a motion. Static rows carry no instance
	// data, so like the ally leg they join every instance of the map.
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, motion.Map, float64(boxMinX), float64(boxMaxX), float64(boxMinY), float64(boxMaxY))
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var low, entry, mapID, faction, unitFlags, flagsExtra, health int64
				var x, y, z float64
				if rows.Scan(&low, &entry, &mapID, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health) != nil {
					continue
				}
				guid := creatureWorldGUID(uint32(low), uint32(entry))
				if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
					continue
				}
				if _, dup := seen[guid]; dup {
					continue
				}
				if uint32(mapID) != motion.Map || health <= 0 {
					continue
				}
				if s.isTotemGUID(guid) || spellTargetUnitBlocked(spell, uint32(unitFlags), uint32(flagsExtra), false) {
					continue
				}
				if !s.factionTemplatesHostile(motion.Faction, uint32(faction)) {
					continue
				}
				fx, fy, fz := float32(x), float32(y), float32(z)
				// Per-leg geometry: cylinder + arc + LOS of any leg family.
				if !geometryPasses(fx, fy, fz) {
					continue
				}
				seen[guid] = struct{}{}
				hits = append(hits, guid)
			}
		}
	}
	return hits
}

// creatureAIAreaEntryTargets is the creature-motion twin of
// (*session).spellEntryAreaTargets: Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) for TARGET_UNIT_SRC_AREA_ENTRY (7) /
// TARGET_UNIT_DEST_AREA_ENTRY (8) — every entry-matched unit in the
// area, not just the wire victim. Per-effect legs mirror the session
// twin: the selecting slot is A when A is 7/8, else B when B is 7/8 and
// A did not consume the effect's processed slot (Spell.cpp:866-900);
// each leg centers on its own reference (SRC = caster, DEST = resolved
// destination, falling back to the caster when no destination resolved —
// CheckDst seeds an unset dst at the caster, Spell.cpp:6523), with its
// own CalcRadius and condition rows, unioned. Gates mirror the session
// twin: same map/instance, alive unless the spell allows dead targets,
// spellTargetUnitBlocked (assist=false — TARGET_CHECK_ENTRY has no
// faction case, Spell.cpp:8316), the GetSearcherTypeMask players-only
// narrowing, cylinder + LOS from the leg center. The wire victim and
// the caster are excluded — both ride the wire leg already on the
// creature paths, and the enemy/ally twins exclude them the same way —
// so no leg double-hits. Static DB spawns without a motion join via the
// WorldStore sweep (ally/enemy twin precedent), boxed per distinct leg
// center like the session twin. MaxAffectedTargets caps the merged
// player+creature list (Spell.cpp:1293); the motion has no aura model,
// so no aura-modifier term applies (enemy twin precedent).
func (s *Server) creatureAIAreaEntryTargets(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, wireGUID uint64, destX, destY, destZ float32, hasDest bool) ([]*playerPos, []uint64) {
	return s.creatureAIAreaEntryTargetsWithCenters(ctx, motion, spell, wireGUID, destX, destY, destZ, hasDest, nil)
}

// creatureAIAreaEntryTargetsWithCenters is creatureAIAreaEntryTargets
// with per-effect arm-time destination centers for its DEST legs, the
// creature twin of spellEntryAreaTargetsWithCenters: C++ selects each
// area leg at its own position in the per-effect SelectSpellTargets loop
// (Spell.cpp:758-779), so a DEST leg centers on the running destination
// at its arm time (creatureAreaArmTimeDestSnapshot), not the spell-final
// one. A nil centers map, or a leg with no entry, keeps the spell-final
// destination (the previous behavior); a present-but-unstamped entry
// leaves the leg on the caster default, since its arm-time destination
// was unset and the spell-final dest must not center it.
func (s *Server) creatureAIAreaEntryTargetsWithCenters(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, wireGUID uint64, destX, destY, destZ float32, hasDest bool, centers map[int]creatureDestSnapshot) ([]*playerPos, []uint64) {
	if s == nil || motion == nil || !isEntryAreaSpell(spell) {
		return nil, nil
	}
	type entryAreaLeg struct {
		cx, cy, cz     float32
		radius         float32
		condRows       []conditionRow
		allowPlayers   bool
		allowCreatures bool
	}
	// Spell.cpp:1282 zero-radius fallback, per effect via
	// GetMaxRange(IsPositiveEffect); the mod owner folds SPELLMOD_RANGE
	// (SpellInfo.cpp:3060-3072), like creatureAIAreaLegGroups.
	var maxRangePositive, maxRangeNegative float32
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	legs := make([]entryAreaLeg, 0)
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		var legTarget uint32
		switch {
		case isEntryAreaTargetType(eff.ImplicitTargetA):
			legTarget = eff.ImplicitTargetA
		case isEntryAreaTargetType(eff.ImplicitTargetB) && !implicitTargetBlocksSecondSlot(eff.ImplicitTargetA):
			legTarget = eff.ImplicitTargetB
		default:
			continue
		}
		radius := float32(0)
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(motion.Level)); err == nil && ok && value > 0 {
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				radius = value
			} else {
				if spell.IsPositiveEffect(i) {
					radius = maxRangePositive
				} else {
					radius = maxRangeNegative
				}
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		radius = applyCastRadiusMod(spell, radius)
		if radius <= 0 {
			continue
		}
		leg := entryAreaLeg{cx: motion.X, cy: motion.Y, cz: motion.Z, radius: radius, condRows: s.loadImplicitTargetConditionRows(ctx, spell.ID, 1<<uint(i))}
		if legTarget == implicitTargetDestAreaEntry {
			if c, ok := centers[i]; ok {
				if c.Has {
					leg.cx, leg.cy, leg.cz = c.X, c.Y, c.Z
				}
			} else if hasDest {
				leg.cx, leg.cy, leg.cz = destX, destY, destZ
			}
		}
		leg.allowPlayers, leg.allowCreatures = implicitTargetEntryMask(leg.condRows)
		if spellSearchPlayersOnly(spell) {
			leg.allowCreatures = false
		}
		legs = append(legs, leg)
	}
	if len(legs) == 0 {
		return nil, nil
	}
	allowDead := spellAllowsDeadTarget(spell)
	seen := map[uint64]struct{}{wireGUID: {}, motion.GUID: {}}
	matched := func(isPlayer bool, x, y, z float32, unitFlags, flagsExtra uint32, health uint32, entry uint32, spawnLow uint32) bool {
		if spellTargetUnitBlocked(spell, unitFlags, flagsExtra, false) {
			return false
		}
		if health == 0 && !allowDead {
			return false
		}
		for _, leg := range legs {
			if isPlayer && !leg.allowPlayers {
				continue
			}
			if !isPlayer && !leg.allowCreatures {
				continue
			}
			dx, dy := float64(x-leg.cx), float64(y-leg.cy)
			if dx*dx+dy*dy >= float64(leg.radius*leg.radius) || math.Abs(float64(z-leg.cz)) > float64(leg.radius) {
				continue
			}
			// Spell::CheckEffectTarget default arm (Spell.cpp:7479-7481):
			// area selection passes losPosition == center, so every
			// candidate needs line of sight from the leg's center.
			if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
				!s.hasLineOfSightSpellCheck(motion.Map, leg.cx, leg.cy, leg.cz, x, y, z) {
				continue
			}
			if implicitEntryConditionsMet(leg.condRows, isPlayer, entry, spawnLow) {
				return true
			}
		}
		return false
	}
	var players []*playerPos
	var creatures []uint64
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
			continue
		}
		p := targetSession.player
		if p.Map != motion.Map || p.InstanceID != motion.InstanceID {
			continue
		}
		if _, dup := seen[targetSession.playerGUID]; dup {
			continue
		}
		if !matched(true, p.X, p.Y, p.Z, p.UnitFlags, 0, p.Health, 0, 0) {
			continue
		}
		seen[targetSession.playerGUID] = struct{}{}
		candidate := playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: targetSession.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, FactionTemplate: targetSession.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: targetSession}
		cp := candidate
		players = append(players, &cp)
	}
	s.sessionsMu.RUnlock()
	s.motionMu.Lock()
	motionMap := s.motionMapLocked(motion.Map, motion.InstanceID)
	candidates := make([]*creatureMotion, 0, len(motionMap))
	motionGUIDs := make(map[uint64]struct{}, len(motionMap))
	for _, cand := range motionMap {
		if cand != nil {
			candidates = append(candidates, cand)
			motionGUIDs[cand.GUID] = struct{}{}
		}
	}
	s.motionMu.Unlock()
	for _, cand := range candidates {
		if cand.Map != motion.Map || cand.InstanceID != motion.InstanceID {
			continue
		}
		if _, dup := seen[cand.GUID]; dup {
			continue
		}
		if !matched(false, cand.X, cand.Y, cand.Z, cand.UnitFlags, cand.FlagsExtra, cand.Health, cand.Entry, uint32(cand.GUID&0xFFFFFF)) {
			continue
		}
		seen[cand.GUID] = struct{}{}
		creatures = append(creatures, cand.GUID)
	}
	// Static DB spawns have no motion, so the motion-map sweep above
	// misses them: the ally/enemy twin's WorldStore sweep runs here too,
	// boxed per distinct leg center like the session twin, skipping
	// GUIDs that already have a motion.
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		scanCenters := [][3]float32{{motion.X, motion.Y, motion.Z}}
		for _, leg := range legs {
			center := [3]float32{leg.cx, leg.cy, leg.cz}
			dup := false
			for _, prev := range scanCenters {
				if prev == center {
					dup = true
					break
				}
			}
			if !dup {
				scanCenters = append(scanCenters, center)
			}
		}
		maxRadius := float32(0)
		for _, leg := range legs {
			if leg.radius > maxRadius {
				maxRadius = leg.radius
			}
		}
		for _, center := range scanCenters {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, motion.Map, float64(center[0]-maxRadius), float64(center[0]+maxRadius), float64(center[1]-maxRadius), float64(center[1]+maxRadius))
			if err != nil {
				continue
			}
			for rows.Next() {
				var low, entry, mapID, faction, unitFlags, flagsExtra, health int64
				var x, y, z float64
				if rows.Scan(&low, &entry, &mapID, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health) != nil {
					continue
				}
				guid := creatureWorldGUID(uint32(low), uint32(entry))
				if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
					continue
				}
				if _, dup := seen[guid]; dup {
					continue
				}
				if uint32(mapID) != motion.Map {
					continue
				}
				if !matched(false, float32(x), float32(y), float32(z), uint32(unitFlags), uint32(flagsExtra), uint32(health), uint32(entry), uint32(low)) {
					continue
				}
				seen[guid] = struct{}{}
				creatures = append(creatures, guid)
			}
			rows.Close()
		}
	}
	// Spell.cpp:1293: MaxAffectedTargets caps the merged list, then
	// Trinity::Containers::RandomResize keeps that many chosen uniformly
	// at random (shuffle + truncate draws the same uniform subset).
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(motion), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(players))+uint32(len(creatures)) > maxTargets {
		all := make([]uint64, 0, len(players)+len(creatures))
		byGUID := make(map[uint64]*playerPos, len(players))
		for _, pl := range players {
			all = append(all, pl.GUID)
			byGUID[pl.GUID] = pl
		}
		all = append(all, creatures...)
		rand.Shuffle(len(all), func(a, b int) { all[a], all[b] = all[b], all[a] })
		kept := make(map[uint64]struct{}, maxTargets)
		for _, guid := range all[:maxTargets] {
			kept[guid] = struct{}{}
		}
		var keptPlayers []*playerPos
		var keptCreatures []uint64
		for _, pl := range players {
			if _, ok := kept[pl.GUID]; ok {
				keptPlayers = append(keptPlayers, pl)
			}
		}
		for _, guid := range creatures {
			if _, ok := kept[guid]; ok {
				keptCreatures = append(keptCreatures, guid)
			}
		}
		players, creatures = keptPlayers, keptCreatures
	}
	return players, creatures
}

// creatureAIAreaEnemyPlayers mirrors Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) for the inline AI victim-spell path. The inline path is a
// shortcut that never runs SelectSpellTargets, so a creature-cast AoE applied
// its damage only to the wire victim; in C++ the creature's cast runs the
// full selection and every enemy unit in the area becomes a hit target.
// Returns the extra player hits (the wire victim is excluded) as positions
// with sessions attached, in an unspecified order.
func (s *Server) creatureAIAreaEnemyPlayers(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, destX, destY, destZ float32, hasDest bool) []*playerPos {
	if s == nil || motion == nil || victim == nil || !isAreaEnemySpell(spell) {
		return nil
	}
	// WorldObjectSpellConeTargetCheck::operator() (Spell.cpp:8432): the cone
	// direction is C++-custom-attr driven — CU_CONE_BACK (set in
	// SpellMgr.cpp:2840 when SpellVisual[0] == 3879) keeps targets in the back
	// cone; otherwise the front cone at the hardcoded M_PI/2 (same read as
	// the player-path area sweep).
	backCone := len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3879
	// Spell.cpp:1282: when an effect has no radius entry (CalcRadius == 0),
	// the area radius falls back to the spell's max range — per effect via
	// GetMaxRange(IsPositiveEffect(effIndex)); the caster overload folds
	// SPELLMOD_RANGE via GetSpellModOwner (SpellInfo.cpp:3060-3072,
	// Object.cpp:2246-2268) — the pet/totem owner's session, nil for wild
	// casters.
	var maxRangePositive, maxRangeNegative float32
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	var coneRadius, srcRadius, destRadius float32
	var hasCone, hasSrc, hasDestLeg bool
	for i, eff := range spell.Effects {
		areaTargetA := isAreaEnemyTargetType(eff.ImplicitTargetA) || (eff.Effect == 27 && eff.ImplicitTargetA == 18)
		areaTargetB := (isAreaEnemyTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) || (eff.Effect == 27 && eff.ImplicitTargetB == 18)
		if eff.Effect == 0 || (!areaTargetA && !areaTargetB) {
			continue
		}
		var legRadius float32
		// SpellEffectInfo::CalcRadius(m_caster): per-level radius from the
		// DBC entry; the creature path has no client-side radius override.
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(motion.Level)); err == nil && ok && value > 0 {
				// SpellEffectInfo::CalcRadius (SpellInfo.cpp:551-574): the
				// DBC radius folds SPELLMOD_RADIUS via the mod owner.
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				legRadius = value
			} else {
				// Spell.cpp:1282: zero-radius fallback — per effect.
				effMaxRange := maxRangeNegative
				if spell.IsPositiveEffect(i) {
					effMaxRange = maxRangePositive
				}
				legRadius = effMaxRange
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		legRadius = applyCastRadiusMod(spell, legRadius)
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			// Only selecting slots contribute a group: 18 without effect 27
			// is TARGET_DEST_CASTER, a dest-setter, not a selecting leg, so
			// it must not drag a SRC-area sweep onto the dest center (28
			// stays out the same way: OBJECT_TYPE_DEST,
			// SELECT_CATEGORY_DEFAULT, SpellInfo.cpp:248; dynobj dests
			// return early in SelectImplicitDestDestTargets, Spell.cpp:1474).
			switch {
			case targetType == 24 || targetType == 54 || targetType == 104:
				hasCone = true
				if legRadius > coneRadius {
					coneRadius = legRadius
				}
			case targetType == 16 || (eff.Effect == 27 && targetType == 18):
				hasDestLeg = true
				if legRadius > destRadius {
					destRadius = legRadius
				}
			case isAreaEnemyTargetType(targetType):
				hasSrc = true
				if legRadius > srcRadius {
					srcRadius = legRadius
				}
			}
		}
	}
	// SelectImplicitAreaTargets (Spell.cpp:1227-1270): CASTER/SRC reference
	// types center on the caster; DEST reference types center on the
	// destination (m_targets.GetDstPos, Spell.cpp:1267). The resolved
	// destination rides in from the call site; without one CheckDst seeds
	// the dst at the caster (Spell.cpp:6523), never at the wire victim.
	destCX, destCY, destCZ := motion.X, motion.Y, motion.Z
	if hasDestLeg && hasDest {
		destCX, destCY, destCZ = destX, destY, destZ
	}
	groups := make([]areaEnemyLegGroup, 0, 3)
	if hasCone {
		groups = append(groups, areaEnemyLegGroup{radius: coneRadius, cone: true, centerX: motion.X, centerY: motion.Y, centerZ: motion.Z})
	}
	if hasSrc {
		groups = append(groups, areaEnemyLegGroup{radius: srcRadius, centerX: motion.X, centerY: motion.Y, centerZ: motion.Z})
	}
	if hasDestLeg {
		groups = append(groups, areaEnemyLegGroup{radius: destRadius, centerX: destCX, centerY: destCY, centerZ: destCZ})
	}
	maxRadius := float32(0)
	for _, g := range groups {
		if g.radius > maxRadius {
			maxRadius = g.radius
		}
	}
	if len(groups) == 0 || maxRadius <= 0 {
		return nil
	}
	// A candidate passes when any leg family accepts it (Spell.cpp:7479-7492:
	// cone selection needs caster LOS, area selection needs center LOS).
	geometryPasses := func(x, y, z float32) bool {
		for _, g := range groups {
			// WorldObjectSpellAreaTargetCheck::operator() (Spell.cpp:8409): the
			// area is a cylinder — 2D distance within the radius AND |dz| within
			// the radius — not a 3D sphere.
			dx, dy := float64(x-g.centerX), float64(y-g.centerY)
			if dx*dx+dy*dy >= float64(g.radius*g.radius) || math.Abs(float64(z-g.centerZ)) > float64(g.radius) {
				continue
			}
			if g.cone {
				if backCone {
					// WorldObject::isInBack (Object.cpp:1417): !HasInArc(2*pi - arc, target).
					if hasInArc(motion.Orientation, motion.X, motion.Y, x, y, 2*math.Pi-math.Pi/2) {
						continue
					}
				} else if !hasInArc(motion.Orientation, motion.X, motion.Y, x, y, math.Pi/2) {
					continue
				}
				// Spell::CheckEffectTarget default arm (Spell.cpp:7483-7492):
				// cone selection passes losPosition == nullptr, so every cone
				// candidate needs line of sight from the caster (the motion),
				// unless SPELL_ATTR2_CAN_TARGET_NOT_IN_LOS is set.
				if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
					!s.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, x, y, z) {
					continue
				}
			} else if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
				!s.hasLineOfSightSpellCheck(motion.Map, g.centerX, g.centerY, g.centerZ, x, y, z) {
				// Spell::CheckEffectTarget default arm (Spell.cpp:7479-7481):
				// area selection passes losPosition == center, so every area
				// candidate needs line of sight from the area center.
				continue
			}
			return true
		}
		return false
	}
	seen := map[uint64]struct{}{victim.GUID: {}}
	var hits []*playerPos
	casterOwner := s.creatureAffectingPlayerSession(motion)
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil || targetSession.player.Health == 0 || targetSession.isDeadOrGhost() {
			continue
		}
		// WorldObject::IsValidAttackTarget (Object.cpp:2946): a GM
		// player can never be attacked, so GM sessions never join
		// the area-enemy sweep (sessionIsGameMasterOn twin, same arm as
		// the area-ally sweep's assist exclusion).
		if sessionIsGameMasterOn(targetSession) {
			continue
		}
		if targetSession.player.Map != motion.Map || targetSession.player.InstanceID != motion.InstanceID {
			continue
		}
		if _, dup := seen[targetSession.playerGUID]; dup {
			continue
		}
		// The player-path area sweep applies no unit-flag block to player
		// candidates (the C++ totem/unattackable arms can't match a player
		// session); the faction gate below carries the enemy check.
		candidate := playerPos{Map: targetSession.player.Map, InstanceID: targetSession.player.InstanceID, X: targetSession.player.X, Y: targetSession.player.Y, Z: targetSession.player.Z, GUID: targetSession.playerGUID, Race: targetSession.player.Race, Class: targetSession.player.Class, Level: targetSession.player.Level, FactionTemplate: targetSession.effectiveFactionTemplate(targetSession.player.Race), Reputations: playerReputationMap(targetSession.player.Reputations), Sess: targetSession}
		// WorldObjectSpellTargetCheck::operator() (Spell.cpp:8316):
		// TARGET_CHECK_ENEMY — the same call shape as the creature's own
		// aggro pick (creaturemotion.go canCreatureStartAttack), with
		// the player-owned reaction arms of the chain twin: a duel
		// opponent is swept even same-faction, a cross-faction
		// groupmate is excluded, both-FFA is swept unless either side
		// is in sanctuary, and an undecided cross-faction target
		// sweeps only when PvP-flagged (chainPlayerAttackHostile tail).
		if !chainPlayerAttackHostile(casterOwner, targetSession, s.isAttackableFaction(motion.Faction, candidate)) {
			continue
		}
		// Per-leg geometry: cylinder + arc + LOS of any leg family.
		if !geometryPasses(candidate.X, candidate.Y, candidate.Z) {
			continue
		}
		seen[targetSession.playerGUID] = struct{}{}
		cp := candidate
		hits = append(hits, &cp)
	}
	s.sessionsMu.RUnlock()
	return hits
}

// petAreaAllyCheck* bits are the per-candidate selection checks a pet
// area-ally sweep records: every listed candidate satisfies the ALLY check
// (TARGET_CHECK_PARTY and TARGET_CHECK_RAID both require
// IsValidAssistTarget first, Spell.cpp:8342/8354), and the party/raid bits
// record the extra group arms so one merged list can serve per-effect legs
// gated on different checks.
const (
	petAreaAllyCheckAlly uint8 = 1 << iota
	petAreaAllyCheckParty
	petAreaAllyCheckRaid
	petAreaAllyCheckConeAlly
	petAreaAllyCheckConeEntry
	petAreaAllyCheckRefParty
	petAreaAllyCheckRefRaid
)

// petAreaAllyWantedMask maps an effect's two implicit targets to the check
// bits a candidate must carry for that effect's area leg: 0 when neither
// target is a friendly-area type, so the leg stays wire-only.
func petAreaAllyWantedMask(targetA, targetB uint32) uint8 {
	var wanted uint8
	for _, targetType := range []uint32{targetA, targetB} {
		switch {
		case targetType == implicitTargetConeAlly:
			wanted |= petAreaAllyCheckConeAlly
		case targetType == implicitTargetConeEntry:
			wanted |= petAreaAllyCheckConeEntry
		case targetType == implicitTargetLastTargetAreaParty:
			wanted |= petAreaAllyCheckRefParty
		case targetType == implicitTargetTargetAreaRaidClass:
			wanted |= petAreaAllyCheckRefRaid
		case !isFriendlyAreaTargetType(targetType):
			continue
		default:
			switch friendlyAreaCheck(targetType) {
			case friendlyCheckParty:
				wanted |= petAreaAllyCheckParty
			case friendlyCheckRaid:
				wanted |= petAreaAllyCheckRaid
			default:
				wanted |= petAreaAllyCheckAlly
			}
		}
	}
	return wanted
}

// petAreaAllyWantedMaskForEffect is the area-aura-aware twin of
// petAreaAllyWantedMask: a RAID (65) effect wants the raid bit and a FRIEND
// (128) effect the ally bit, since their tgtA=1 yields a zero mask from the
// implicit targets; every other effect falls back to the implicit-target
// mapping.
func petAreaAllyWantedMaskForEffect(eff wotlk.SpellEffect) uint8 {
	switch eff.Effect {
	case spellEffectApplyAreaAuraRaid:
		return petAreaAllyCheckRaid
	case spellEffectApplyAreaAuraFriend:
		return petAreaAllyCheckAlly
	default:
		return petAreaAllyWantedMask(eff.ImplicitTargetA, eff.ImplicitTargetB)
	}
}

// creatureAIAreaAllyLegGroups is the per-leg-family geometry computation
// for the pet-caster area-ally sweeps, mirroring creatureAIAreaLegGroups
// with the friendly-area target types: radius from the friendly-area effects
// (CalcRadius, SpellInfo.cpp:551-574, zero-radius fallback to the spell's
// max range per IsPositiveEffect, Spell.cpp:1282, both folded through the
// mod owner), split into a SRC family (caster center: 20/30/33/56) and a
// DEST family (31/34, center on m_targets dest, Spell.cpp:1267): the pet
// path's resolved destination when the spell carries a dest-family effect,
// else the caster — Spell::CheckDst (Spell.cpp:6523) seeds an unset dst at
// the caster, never at the wire victim. Ally areas are never cones
// (24/54/104 are enemy-only), so no cone arm applies. Each group's checks
// are the TARGET_CHECK_* selections of that family's legs; a candidate
// passes when any group accepts it.
func (s *Server) creatureAIAreaAllyLegGroups(motion *creatureMotion, spell wotlk.Spell, destX, destY, destZ float32, hasDest bool) []friendlyAreaLegGroup {
	var maxRangePositive, maxRangeNegative float32
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	var srcRadius, destRadius float32
	srcChecks := make(map[uint8]struct{})
	destChecks := make(map[uint8]struct{})
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		// Each effect's legs share that effect's radius, so it folds
		// into a family only when the effect carries a leg of that
		// family — a non-area effect's radius never inflates either.
		var legRadius float32
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(motion.Level)); err == nil && ok && value > 0 {
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				legRadius = value
			} else {
				legRadius = maxRangeNegative
				if spell.IsPositiveEffect(i) {
					legRadius = maxRangePositive
				}
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		legRadius = applyCastRadiusMod(spell, legRadius)
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			if !isFriendlyAreaTargetType(targetType) {
				continue
			}
			if friendlyAreaDestCentered(targetType) {
				if legRadius > destRadius {
					destRadius = legRadius
				}
				destChecks[friendlyAreaCheck(targetType)] = struct{}{}
			} else {
				if legRadius > srcRadius {
					srcRadius = legRadius
				}
				srcChecks[friendlyAreaCheck(targetType)] = struct{}{}
			}
		}
		// Area-aura RAID (65) / FRIEND (128) effects carry tgtA=1
		// TARGET_UNIT_CASTER, so no implicit-target leg ever folds for
		// them — UnitAura::FillTargetMap (SpellAuras.cpp:2696-2701)
		// selects them by TARGET_CHECK_RAID / TARGET_CHECK_ALLY around
		// the caster instead. Fold them as effect-id SRC legs (caster
		// center, this effect's radius) so the ally sweep runs for pure
		// 65/128 spells.
		switch eff.Effect {
		case spellEffectApplyAreaAuraRaid:
			if legRadius > srcRadius {
				srcRadius = legRadius
			}
			srcChecks[friendlyCheckRaid] = struct{}{}
		case spellEffectApplyAreaAuraFriend:
			if legRadius > srcRadius {
				srcRadius = legRadius
			}
			srcChecks[friendlyCheckAlly] = struct{}{}
		}
	}
	destCX, destCY, destCZ := motion.X, motion.Y, motion.Z
	if len(destChecks) > 0 && hasDest {
		destCX, destCY, destCZ = destX, destY, destZ
	}
	groups := make([]friendlyAreaLegGroup, 0, 2)
	if len(srcChecks) > 0 {
		groups = append(groups, friendlyAreaLegGroup{radius: srcRadius, centerX: motion.X, centerY: motion.Y, centerZ: motion.Z, checks: srcChecks})
	}
	if len(destChecks) > 0 {
		groups = append(groups, friendlyAreaLegGroup{radius: destRadius, centerX: destCX, centerY: destCY, centerZ: destCZ, checks: destChecks})
	}
	maxRadius := float32(0)
	for _, g := range groups {
		if g.radius > maxRadius {
			maxRadius = g.radius
		}
	}
	if len(groups) == 0 || maxRadius <= 0 {
		return nil
	}
	return groups
}

// creatureAllyGroupPasses reports whether a candidate at x, y, z with the
// given ally/party/raid membership passes any leg family: cylinder within
// that group's radius, line of sight from that group's center
// (Spell.cpp:7479-7481, via the caller's losPasses closure over the
// candidate position), and membership in one of that group's checks. LOS
// stays per group — a candidate passing group A's geometry but failing
// LOS from A's center must not borrow group B's LOS.
func creatureAllyGroupPasses(groups []friendlyAreaLegGroup, x, y, z float32, ally, party, raid bool, losPasses func(centerX, centerY, centerZ float32) bool) bool {
	for _, g := range groups {
		dx, dy := float64(x-g.centerX), float64(y-g.centerY)
		if dx*dx+dy*dy >= float64(g.radius*g.radius) || math.Abs(float64(z-g.centerZ)) > float64(g.radius) {
			continue
		}
		if !losPasses(g.centerX, g.centerY, g.centerZ) {
			continue
		}
		if _, wantAlly := g.checks[friendlyCheckAlly]; wantAlly && ally {
			return true
		}
		if _, wantParty := g.checks[friendlyCheckParty]; wantParty && party {
			return true
		}
		if _, wantRaid := g.checks[friendlyCheckRaid]; wantRaid && raid {
			return true
		}
	}
	return false
}

// petAreaAllyGroupScope resolves party/raid membership for the area-ally
// sweeps from the caster motion: Unit::IsInPartyWith/IsInRaidWith
// (Unit.cpp:12126/12155) via unitInGroupWith, so an owned/charmed caster
// takes its owner's group (same subgroup vs same group), a wild caster
// takes the TREAT_AS_RAID_UNIT cross arm against players and the
// same-faction arm against creatures, and candidates resolve through
// their own charmer/owner. owner is the caster's affecting player when
// one resolves, kept for the static-spawn fallback in the creature
// sweep.
func petAreaAllyGroupScope(server *Server, motion *creatureMotion, owner *session) (ownerGUID uint64, inParty, inRaid func(uint64) bool) {
	if owner != nil {
		ownerGUID = owner.playerGUID
	}
	inParty = func(guid uint64) bool {
		return server.unitInGroupWith(motion.Map, motion.InstanceID, motion.GUID, guid, false)
	}
	inRaid = func(guid uint64) bool {
		return server.unitInGroupWith(motion.Map, motion.InstanceID, motion.GUID, guid, true)
	}
	return ownerGUID, inParty, inRaid
}

// creatureAffectingPlayerSession mirrors WorldObject::GetAffectingPlayer
// (Object.cpp:2235-2244) for a creature caster: no charmer-or-owner GUID
// resolves nil (the ToPlayer leg cannot fire for a creature); otherwise
// the live charmer-or-owner unit's GetCharmerOrOwnerPlayerOrPlayerItself
// — a player charmer/owner directly, or one hop through a creature
// charmer/owner to ITS charmer-or-owner player (minion of a pet, charmed
// by a pet). The charmer leg reads the m_charmer pointer (not
// map-scoped); the owner leg is ObjectAccessor::GetUnit (map/instance
// scoped), so an owner player on another map resolves nil, as does a
// charmer-or-owner GUID that resolves to no live unit. Callers must not
// hold motionMu (the creature-owner hop takes it).
func (s *Server) creatureAffectingPlayerSession(m *creatureMotion) *session {
	if s == nil || m == nil {
		return nil
	}
	coGUID := creatureCharmerOrOwnerGUID(m)
	if coGUID == 0 {
		return nil
	}
	charmed := m.CharmerGUID != 0
	if sess := s.findSessionByGUID(coGUID); sess != nil && sess.player != nil &&
		(charmed || sess.player.Map == m.Map && sess.player.InstanceID == m.InstanceID) {
		// owner->GetCharmerOrOwnerPlayerOrPlayerItself (Object.cpp:2241):
		// an owner player itself charmed/owned by a player resolves
		// to that player (same map, no fallback); creature-typed
		// pick keeps the owner player (ToPlayer leg).
		pick := sess.player.CharmerGUID
		if pick == 0 {
			pick = sess.player.SummonedByGUID
		}
		if pick != 0 && uint16(pick>>48) == 0 {
			if ps := s.findSessionByGUID(pick); ps != nil && ps.player != nil &&
				ps.player.Map == sess.player.Map && ps.player.InstanceID == sess.player.InstanceID {
				return ps
			}
			return nil
		}
		return sess
	}
	owner := s.findCreatureMotion(m.Map, m.InstanceID, coGUID)
	if owner == nil {
		return nil
	}
	// owner->GetCharmerOrOwnerPlayerOrPlayerItself (Object.cpp:2226):
	// its charmer-or-owner GUID when player-typed, resolved map-scoped.
	next := creatureCharmerOrOwnerGUID(owner)
	if next == 0 || uint16(next>>48) != 0 {
		return nil
	}
	if sess := s.findSessionByGUID(next); sess != nil && sess.player != nil &&
		sess.player.Map == owner.Map && sess.player.InstanceID == owner.InstanceID {
		return sess
	}
	return nil
}

// creatureAIAreaAllyPlayers is the player half of the pet-caster area-ally
// twin of creatureAIAreaEnemyPlayers: Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) with TARGET_CHECK_ALLY/PARTY/RAID selects every friendly
// player in the area, not just the wire target, so a pet AoE heal or
// party aura lands on the whole area. The ally test is the assist gate
// (isHostileFaction exclusion, the session twin's allyOf), not the negated
// enemy gate: IsValidAssistTarget's faction arm (Object.cpp:3149) refuses
// only when both reactions are below neutral, and the CvP reaction clamps
// to neutral at war (Object.cpp:2819-2822), so an at-war player with
// non-hostile standing stays eligible; the attack gate's at-war term
// wrongly excluded them. With a player-owned caster, player candidates
// use the affecting-player reaction arms (duel/group/FFA) ahead of that
// gate, plus the portable assist PvP terms. Neutrals pass on both sides, as before, plus
// the assist flag arm
// (spellTargetUnitBlocked, assist=true, like the session friendly twin),
// the GM exclusion (IsValidAssistTarget, Object.cpp:3104),
// the cylinder area (Spell.cpp:8409) and line of sight from the center
// (Spell.cpp:7479-7481). The wire victim is excluded (it rides the wire
// leg; C++ merges it into one TargetInfo, AddUnitTarget Spell.cpp:2152).
// Returns the extra player hits plus each hit's check bits; the merged
// player+creature MaxTargets cap lives in creatureAIAreaAllyTargets.
func (s *Server) creatureAIAreaAllyPlayers(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, owner *session, destX, destY, destZ float32, hasDest bool) ([]*playerPos, map[uint64]uint8) {
	if s == nil || motion == nil || victim == nil || !hasFriendlyAreaEffect(spell) && !hasAreaAuraAllyEffect(spell) {
		return nil, nil
	}
	groups := s.creatureAIAreaAllyLegGroups(motion, spell, destX, destY, destZ, hasDest)
	if len(groups) == 0 {
		return nil, nil
	}
	// A player-owned caster's player gate is the affecting player's
	// reaction, not the motion faction alone (GetReactionTo,
	// Object.cpp:2744-2762): boss-ai/inline pass a spell-mod owner that
	// resolves pets only, so a charmed caster arrives with a nil owner
	// and resolves here; the pet path already passes its owner session.
	casterOwner := owner
	if casterOwner == nil {
		casterOwner = s.creatureAffectingPlayerSession(motion)
	}
	_, inParty, inRaid := petAreaAllyGroupScope(s, motion, casterOwner)
	seen := map[uint64]struct{}{victim.GUID: {}}
	checks := make(map[uint64]uint8)
	var hits []*playerPos
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil || targetSession.player.Health == 0 {
			continue
		}
		// WorldObject::IsValidAssistTarget (Object.cpp:3104): a GM
		// player can never be assisted, so GM sessions never join
		// the area-ally sweep (sessionIsGameMasterOn twin).
		if sessionIsGameMasterOn(targetSession) {
			continue
		}
		if targetSession.player.Map != motion.Map || targetSession.player.InstanceID != motion.InstanceID {
			continue
		}
		if _, dup := seen[targetSession.playerGUID]; dup {
			continue
		}
		candidate := playerPos{Map: targetSession.player.Map, InstanceID: targetSession.player.InstanceID, X: targetSession.player.X, Y: targetSession.player.Y, Z: targetSession.player.Z, GUID: targetSession.playerGUID, Race: targetSession.player.Race, Class: targetSession.player.Class, Level: targetSession.player.Level, FactionTemplate: targetSession.effectiveFactionTemplate(targetSession.player.Race), Reputations: playerReputationMap(targetSession.player.Reputations), Sess: targetSession}
		ally := !s.isHostileFaction(motion.Faction, candidate)
		if casterOwner != nil {
			if reactionAlly, decided := playerOwnedCreatureReactionAlly(casterOwner, targetSession); decided {
				ally = reactionAlly
			}
			if playerOwnedCreatureAssistPvPBlocked(casterOwner, targetSession) {
				continue
			}
		}
		if !ally {
			continue
		}
		if spellTargetUnitBlockedCaster(spell, targetSession.player.UnitFlags, 0, true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		// Per-leg-family acceptance: a candidate joins when any SRC/DEST
		// family admits it (geometry + center LOS + that family's check),
		// so a party-only spell no longer reaches non-party allies.
		// The bits below stay membership-based (the pre-existing pet-leg
		// approximation), not geometry-based.
		if !creatureAllyGroupPasses(groups, candidate.X, candidate.Y, candidate.Z, ally, inParty(targetSession.playerGUID), inRaid(targetSession.playerGUID), func(cx, cy, cz float32) bool {
			return spell.AttributesEx1&spellAttr2CanTargetNotInLOS != 0 || s.hasLineOfSightSpellCheck(motion.Map, cx, cy, cz, candidate.X, candidate.Y, candidate.Z)
		}) {
			continue
		}
		seen[targetSession.playerGUID] = struct{}{}
		bits := petAreaAllyCheckAlly
		if inParty(targetSession.playerGUID) {
			bits |= petAreaAllyCheckParty
		}
		if inRaid(targetSession.playerGUID) {
			bits |= petAreaAllyCheckRaid
		}
		checks[targetSession.playerGUID] = bits
		cp := candidate
		hits = append(hits, &cp)
	}
	s.sessionsMu.RUnlock()
	return hits, checks
}

// creatureAIAreaAllyCreatures is the creature half of the pet-caster
// area-ally twin, mirroring creatureAIAreaEnemyCreatures with the ally
// test (WorldObject::IsValidAssistTarget, Object.cpp:3087: not a totem,
// assist flag arm, non-hostile faction) in place of the enemy test. The
// wire victim and the caster are excluded, like the enemy twin. Party and
// raid bits resolve through the candidate's charmer/owner GUID
// (Unit.cpp:12126), like the session friendly twin. Static DB spawns
// without a motion join via the WorldStore sweep below (session
// friendly twin precedent). With a
// player-owned caster, player-owned motion candidates use the
// affecting-player reaction arms (duel/group/FFA) ahead of the faction
// gate, plus the portable assist PvP block, mirroring the player half
// and the chain twin. With a player-owned caster, a candidate with no
// resolving player owner is wild for the PvC arm (Object.cpp:3178-3183)
// and passes only with TREAT_AS_RAID_UNIT/CAN_ASSIST, unless the spell
// carries ASSIST_IGNORE_IMMUNE_FLAG or the target IsPvP
// (cand.PVPFlags, Object.cpp:3179). Static DB
// spawns are wild by definition (no owner tracking) and take the same
// gate from their template type_flags.
func (s *Server) creatureAIAreaAllyCreatures(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, owner *session, destX, destY, destZ float32, hasDest bool) ([]uint64, map[uint64]uint8) {
	if s == nil || motion == nil || victim == nil || !hasFriendlyAreaEffect(spell) && !hasAreaAuraAllyEffect(spell) {
		return nil, nil
	}
	if spellSearchPlayersOnly(spell) {
		return nil, nil
	}
	groups := s.creatureAIAreaAllyLegGroups(motion, spell, destX, destY, destZ, hasDest)
	if len(groups) == 0 {
		return nil, nil
	}
	// A player-owned caster's creature gate is the affecting player's
	// reaction, like the player half and the chain twin: boss-ai/inline
	// pass a spell-mod owner that resolves pets only, so a charmed
	// caster arrives with a nil owner and resolves here; the pet path
	// already passes its owner session. The resolved owner also drives
	// the group scope, so both halves of the merged sweep share it.
	casterOwner := owner
	if casterOwner == nil {
		casterOwner = s.creatureAffectingPlayerSession(motion)
	}
	_, inParty, inRaid := petAreaAllyGroupScope(s, motion, casterOwner)
	s.motionMu.Lock()
	motionMap := s.motionMapLocked(motion.Map, motion.InstanceID)
	candidates := make([]*creatureMotion, 0, len(motionMap))
	motionGUIDs := make(map[uint64]struct{}, len(motionMap))
	for _, cand := range motionMap {
		if cand != nil {
			candidates = append(candidates, cand)
			motionGUIDs[cand.GUID] = struct{}{}
		}
	}
	s.motionMu.Unlock()
	seen := map[uint64]struct{}{victim.GUID: {}, motion.GUID: {}}
	checks := make(map[uint64]uint8)
	var hits []uint64
	for _, cand := range candidates {
		if cand.Map != motion.Map || cand.InstanceID != motion.InstanceID || cand.Health == 0 {
			continue
		}
		if _, dup := seen[cand.GUID]; dup {
			continue
		}
		if s.isTotemGUID(cand.GUID) || spellTargetUnitBlockedCaster(spell, cand.UnitFlags, cand.FlagsExtra, true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		// With a player-owned caster, a player-owned candidate's ally
		// gate is the affecting-player reaction arms (duel/group/FFA,
		// GetReactionTo Object.cpp:2744-2762), ahead of the faction
		// gate — the chain twin's rule, and exact here because every
		// arm is symmetric (same owner, duel partners, group, both
		// FFA), so the single-direction override also satisfies
		// IsValidAssistTarget's both-reactions rule (Object.cpp:3149).
		// The portable assist PvP block applies because a player-owned
		// target carries UNIT_FLAG_PLAYER_CONTROLLED (Object.cpp:3156).
		// A candidate with no resolving player owner is not
		// player-controlled, so the PvC arm (Object.cpp:3178-3183)
		// admits it only with TREAT_AS_RAID_UNIT/CAN_ASSIST, unless
		// the spell ignores the immune flag; an owner session that
		// cannot resolve (offline owner) falls into this wild
		// treatment, indistinguishable in the Go model.
		ally := !s.factionTemplatesHostile(motion.Faction, cand.Faction)
		ownerGUID := cand.OwnerGUID
		if ownerGUID == 0 {
			ownerGUID = cand.CharmOwnerGUID
		}
		if casterOwner != nil {
			if candOwnerSess := s.findSessionByGUID(ownerGUID); candOwnerSess != nil {
				if reactionAlly, decided := playerOwnedCreatureReactionAlly(casterOwner, candOwnerSess); decided {
					ally = reactionAlly
				}
				if playerOwnedCreatureAssistPvPBlocked(casterOwner, candOwnerSess) {
					continue
				}
			} else if spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 && cand.PVPFlags&pvpFlagPvP == 0 &&
				cand.TypeFlags&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist) == 0 {
				continue
			}
		}
		if !ally {
			continue
		}
		if !creatureAllyGroupPasses(groups, cand.X, cand.Y, cand.Z, ally, inParty(cand.GUID), inRaid(cand.GUID), func(cx, cy, cz float32) bool {
			return spell.AttributesEx1&spellAttr2CanTargetNotInLOS != 0 || s.hasLineOfSightSpellCheck(motion.Map, cx, cy, cz, cand.X, cand.Y, cand.Z)
		}) {
			continue
		}
		seen[cand.GUID] = struct{}{}
		bits := petAreaAllyCheckAlly
		if inParty(cand.GUID) {
			bits |= petAreaAllyCheckParty
		}
		if inRaid(cand.GUID) {
			bits |= petAreaAllyCheckRaid
		}
		checks[cand.GUID] = bits
		hits = append(hits, cand.GUID)
	}
	// Static DB spawns have no motion, so the motion-map sweep above
	// misses them: the session friendly twin's WorldStore sweep runs
	// here too — same bounding-box query, same gates (map, alive,
	// totem, assist flag arm, non-hostile faction, cylinder, LOS from
	// the center, player-owned-caster PvC type-flag gate),
	// skipping GUIDs that already have a motion. Their GUIDs resolve
	// through the legs'
	// combatTargetByGUID DB fallback, so heal/aura/dispel legs reach
	// them.
	// Union box over the leg groups, so static spawns near a dest
	// center are not missed when the SRC group is the wider one.
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		minX, maxX, minY, maxY := float64(groups[0].centerX-groups[0].radius), float64(groups[0].centerX+groups[0].radius), float64(groups[0].centerY-groups[0].radius), float64(groups[0].centerY+groups[0].radius)
		for _, g := range groups[1:] {
			minX = math.Min(minX, float64(g.centerX-g.radius))
			maxX = math.Max(maxX, float64(g.centerX+g.radius))
			minY = math.Min(minY, float64(g.centerY-g.radius))
			maxY = math.Max(maxY, float64(g.centerY+g.radius))
		}
		rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth, COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, motion.Map, minX, maxX, minY, maxY)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var low, entry, mapID, faction, unitFlags, flagsExtra, health, typeFlags int64
				var x, y, z float64
				if rows.Scan(&low, &entry, &mapID, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health, &typeFlags) != nil {
					continue
				}
				guid := creatureWorldGUID(uint32(low), uint32(entry))
				if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
					continue
				}
				if _, dup := seen[guid]; dup {
					continue
				}
				if uint32(mapID) != motion.Map || health <= 0 {
					continue
				}
				if s.isTotemGUID(guid) || spellTargetUnitBlockedCaster(spell, uint32(unitFlags), uint32(flagsExtra), true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
					continue
				}
				if s.factionTemplatesHostile(motion.Faction, uint32(faction)) {
					continue
				}
				// Static spawns are wild, so a player-owned caster
				// admits them only under the PvC type-flag arm
				// (Object.cpp:3178-3183), unless the spell ignores
				// the immune flag; static rows carry no PvP byte
				// for the IsPvP exemption.
				if casterOwner != nil && spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 &&
					uint32(typeFlags)&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist) == 0 {
					continue
				}
				fx, fy, fz := float32(x), float32(y), float32(z)
				// Static spawns carry no owner tracking, so they
				// are wild: party/raid membership is the
				// TREAT_AS_RAID_UNIT arm against a player-owned
				// caster, or same faction against a wild caster
				// (Unit.cpp:12126/12155).
				staticParty := uint32(faction) == motion.Faction && casterOwner == nil ||
					casterOwner != nil && uint32(typeFlags)&creatureTypeFlagTreatAsRaidUnit != 0
				if !creatureAllyGroupPasses(groups, fx, fy, fz, true, staticParty, staticParty, func(cx, cy, cz float32) bool {
					return spell.AttributesEx1&spellAttr2CanTargetNotInLOS != 0 || s.hasLineOfSightSpellCheck(motion.Map, cx, cy, cz, fx, fy, fz)
				}) {
					continue
				}
				seen[guid] = struct{}{}
				bits := petAreaAllyCheckAlly
				if staticParty {
					bits |= petAreaAllyCheckParty | petAreaAllyCheckRaid
				}
				checks[guid] = bits
				hits = append(hits, guid)
			}
		}
	}
	return hits, checks
}

// creatureAIAreaEnemyTargets merges the enemy player and creature sweeps
// under one MaxAffectedTargets cap: C++ SelectImplicitAreaTargets
// (Spell.cpp:1227) collects players and creatures into a single list and
// RandomResize caps that merged list (Spell.cpp:1293), so capping each
// half separately let a mixed area exceed the cap by up to 2x. The cap
// includes the caster's SPELL_AURA_MOD_MAX_AFFECTED_TARGETS (277) bonus
// (Spell.cpp:1210/1296).
func (s *Server) creatureAIAreaEnemyTargets(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, destX, destY, destZ float32, hasDest bool) ([]*playerPos, []uint64) {
	players := s.creatureAIAreaEnemyPlayers(ctx, motion, spell, victim, destX, destY, destZ, hasDest)
	creatures := s.creatureAIAreaEnemyCreatures(ctx, motion, spell, victim, destX, destY, destZ, hasDest)
	players = s.filterCantTargetCrowdControlledPlayers(spell, motion.Map, motion.InstanceID, players, 0)
	creatures = s.filterCantTargetCrowdControlled(spell, motion.Map, motion.InstanceID, creatures, 0)
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(motion), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(players))+uint32(len(creatures)) > maxTargets {
		order := make([]int, 0, len(players)+len(creatures))
		for i := range players {
			order = append(order, i)
		}
		for j := range creatures {
			order = append(order, len(players)+j)
		}
		rand.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		keptPlayers := make([]*playerPos, 0, maxTargets)
		keptCreatures := make([]uint64, 0, maxTargets)
		for _, idx := range order[:maxTargets] {
			if idx < len(players) {
				keptPlayers = append(keptPlayers, players[idx])
			} else {
				keptCreatures = append(keptCreatures, creatures[idx-len(players)])
			}
		}
		return keptPlayers, keptCreatures
	}
	return players, creatures
}

// creatureEnemyConeTargets is the cone-only enemy selection for the
// boss-ai/inline cone partition: C++ selects cone targets per effect
// (Spell.cpp:1176, AddUnitTarget effectMask), so a cone-leg effect on a
// mixed area+cone spell hits only cone-selected units. The cone-only spell
// copy keeps each effect's cone legs (normalized onto slot A) and drops
// every other leg, so the leg-group sweep builds a cone group only — the
// exact cone geometry (caster center, PI/2 front arc, back cone on
// SpellVisual 3879, caster LOS, cylinder) of the merged sweep, without
// its merged MaxTargets cap: the partition only ever intersects the
// already-capped hit list, so an uncapped cone list cannot over-include.
// The sweep victim is a zero GUID, not the wire victim: the wire victim
// rides hitTargets separately and takes the cone effect when it stands
// in the cone, like the friendly-cone capture (which excludes no victim).
func (s *Server) creatureEnemyConeTargets(ctx context.Context, motion *creatureMotion, spell wotlk.Spell) []uint64 {
	if s == nil || motion == nil || !isEnemyConeSpell(spell) {
		return nil
	}
	coneSpell := spell
	// Array value copy, so indexing the copy never touches the caller's spell.
	coneEffects := spell.Effects
	for i, eff := range coneEffects {
		if eff.Effect == 0 {
			continue
		}
		var coneTarget uint32
		switch {
		case isEnemyConeTargetType(eff.ImplicitTargetA):
			coneTarget = eff.ImplicitTargetA
		case isEnemyConeTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB):
			coneTarget = eff.ImplicitTargetB
		default:
			// No cone leg: neutralize the effect's legs so the
			// leg-group sweep builds no SRC/DEST group from it.
			// The old code left such effects unchanged, so their
			// area legs joined the partition and the hitTargets
			// intersection below could not remove them — a cone
			// effect on a mixed area+cone spell hit the whole
			// area list. Indices are kept (not dropped) so
			// IsPositiveEffect and the radius fallback still
			// read the original effects.
			coneEffects[i].ImplicitTargetA = 0
			coneEffects[i].ImplicitTargetB = 0
			continue
		}
		coneEffects[i].ImplicitTargetA = coneTarget
		coneEffects[i].ImplicitTargetB = 0
	}
	coneSpell.Effects = coneEffects
	// A zero-GUID victim excludes nothing: the sweeps seed their seen set
	// with it, and GUID 0 never matches a real unit.
	zeroVictim := &playerPos{}
	players := s.creatureAIAreaEnemyPlayers(ctx, motion, coneSpell, zeroVictim, 0, 0, 0, false)
	creatures := s.creatureAIAreaEnemyCreatures(ctx, motion, coneSpell, zeroVictim, 0, 0, 0, false)
	targets := make([]uint64, 0, len(players)+len(creatures))
	seen := make(map[uint64]struct{}, len(players)+len(creatures))
	for _, p := range players {
		if p == nil || p.GUID == 0 {
			continue
		}
		if _, dup := seen[p.GUID]; dup {
			continue
		}
		seen[p.GUID] = struct{}{}
		targets = append(targets, p.GUID)
	}
	for _, guid := range creatures {
		if guid == 0 {
			continue
		}
		if _, dup := seen[guid]; dup {
			continue
		}
		seen[guid] = struct{}{}
		targets = append(targets, guid)
	}
	return s.filterCantTargetCrowdControlled(spell, motion.Map, motion.InstanceID, targets, 0)
}

// creatureAIAreaAllyTargets is the ally twin of
// creatureAIAreaEnemyTargets: one merged MaxAffectedTargets cap over the
// player and creature ally sweeps (Spell.cpp:1293), with the check bits
// pruned to the kept GUIDs.
func (s *Server) creatureAIAreaAllyTargets(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos, owner *session, destX, destY, destZ float32, hasDest bool) ([]*playerPos, []uint64, map[uint64]uint8) {
	players, playerChecks := s.creatureAIAreaAllyPlayers(ctx, motion, spell, victim, owner, destX, destY, destZ, hasDest)
	creatures, creatureChecks := s.creatureAIAreaAllyCreatures(ctx, motion, spell, victim, owner, destX, destY, destZ, hasDest)
	players = s.filterCantTargetCrowdControlledPlayers(spell, motion.Map, motion.InstanceID, players, 0)
	creatures = s.filterCantTargetCrowdControlled(spell, motion.Map, motion.InstanceID, creatures, 0)
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(motion), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(players))+uint32(len(creatures)) > maxTargets {
		order := make([]int, 0, len(players)+len(creatures))
		for i := range players {
			order = append(order, i)
		}
		for j := range creatures {
			order = append(order, len(players)+j)
		}
		rand.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		keptPlayers := make([]*playerPos, 0, maxTargets)
		keptCreatures := make([]uint64, 0, maxTargets)
		for _, idx := range order[:maxTargets] {
			if idx < len(players) {
				keptPlayers = append(keptPlayers, players[idx])
			} else {
				keptCreatures = append(keptCreatures, creatures[idx-len(players)])
			}
		}
		players, creatures = keptPlayers, keptCreatures
	}
	checks := make(map[uint64]uint8, len(players)+len(creatures))
	for _, hit := range players {
		checks[hit.GUID] |= playerChecks[hit.GUID]
	}
	for _, guid := range creatures {
		checks[guid] |= creatureChecks[guid]
	}
	return players, creatures, checks
}

// creatureRefCenteredAreaTargets is the creature-caster twin of the session
// spellFriendlyRefCenteredAreaTargets: Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) for the non-caster reference types, 37
// TARGET_UNIT_LASTTARGET_AREA_PARTY (TARGET_REFERENCE_TYPE_LAST,
// TARGET_CHECK_PARTY) and 61 TARGET_UNIT_TARGET_AREA_RAID_CLASS
// (TARGET_REFERENCE_TYPE_TARGET, TARGET_CHECK_RAID_CLASS). Both center on
// the cast's explicit unit target: 61 reads m_targets.GetUnitTarget()
// directly, and 37's per-effect last-added target has no flat-list
// counterpart, so it takes the session path's approximation (the explicit
// target, the seed's last entry there). The creature paths previously
// selected no 37/61 targets at all: a pure ref-centered spell hit only
// its wire target, and a mixed spell rode the caster-centered ally list.
// The caster itself is excluded (the ally-sweep precedent); the explicit
// target joins through the caller's wire leg, deduped there. Returned
// check bits are ref-only (party/raid relative to the referer, not the
// caster's owner), so on the bit-gated pet path only the ref legs fire.
// Radius is the ref effects' CalcRadius with the zero-radius max-range
// fallback per IsPositiveEffect (Spell.cpp:1282), folded through the
// spell-mod owner like the ally geometry; the merged MaxAffectedTargets
// cap shuffles like the ally twin, with no aura-mod term (the motion has
// no aura model). A gameobject wire target resolves to no unit referer
// (C++ GetUnitTarget null) and selects nothing.
func (s *Server) creatureRefCenteredAreaTargets(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, explicitGUID uint64) ([]*playerPos, []uint64, map[uint64]uint8) {
	if s == nil || motion == nil || explicitGUID == 0 || !hasRefCenteredAreaEffect(spell) {
		return nil, nil, nil
	}
	if uint16(explicitGUID>>48) == 0xF110 {
		return nil, nil, nil
	}
	var refX, refY, refZ float32
	var scope friendlyRefererScope
	found := false
	if sess := s.findSessionByGUID(explicitGUID); sess != nil && sess.player != nil {
		refX, refY, refZ = sess.player.X, sess.player.Y, sess.player.Z
		_, party, raid, inGroup := groupMembershipSnapshot(s, sess.groupID, explicitGUID)
		scope = playerGroupScope(s, motion.Map, motion.InstanceID, explicitGUID, party, raid, inGroup, sess.player.Class)
		found = true
	} else if refMotion := s.findCreatureMotion(motion.Map, motion.InstanceID, explicitGUID); refMotion != nil {
		refX, refY, refZ = refMotion.X, refMotion.Y, refMotion.Z
		scope = s.motionChainRefererScope(refMotion, explicitGUID)
		found = true
	} else if s.WorldStore != nil && s.WorldStore.DB != nil {
		row := s.WorldStore.DB.QueryRowContext(ctx, `SELECT c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.guid = ?`, uint32(explicitGUID&0xFFFFFF))
		var mapID int64
		var x, y, z float64
		var faction, typeFlags int64
		if err := row.Scan(&mapID, &x, &y, &z, &faction, &typeFlags); err == nil && uint32(mapID) == motion.Map {
			refX, refY, refZ = float32(x), float32(y), float32(z)
			refFaction := uint32(faction)
			refTreat := uint32(typeFlags)&creatureTypeFlagTreatAsRaidUnit != 0
			sameFaction := func(c friendlyCandidate) bool {
				if c.guid == explicitGUID {
					return true
				}
				if refTreat && (c.isPlayer || procActorIsPlayerGUID(c.ownerGUID)) {
					return true
				}
				return !c.isPlayer && c.ownerGUID == 0 && c.faction == refFaction
			}
			scope = friendlyRefererScope{inParty: sameFaction, inRaid: sameFaction}
			found = true
		}
	}
	if !found {
		return nil, nil, nil
	}
	var maxRangePositive, maxRangeNegative float32
	modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	radius := float32(0)
	hasParty, hasRaidClass := false, false
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		effParty, effRaid := false, false
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			if targetType == implicitTargetLastTargetAreaParty {
				effParty = true
			}
			if targetType == implicitTargetTargetAreaRaidClass {
				effRaid = true
			}
		}
		if !effParty && !effRaid {
			continue
		}
		hasParty = hasParty || effParty
		hasRaidClass = hasRaidClass || effRaid
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(motion.Level)); err == nil && ok && value > 0 {
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				if value > radius {
					radius = value
				}
			} else {
				effMaxRange := maxRangeNegative
				if spell.IsPositiveEffect(i) {
					effMaxRange = maxRangePositive
				}
				if effMaxRange > radius {
					radius = effMaxRange
				}
			}
		}
	}
	// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped radius
	// multiplier folds into the max after the CalcRadius/range-fallback
	// arm — a positive multiplier preserves the max, so folding the
	// final max equals folding each per-effect radius.
	radius = applyCastRadiusMod(spell, radius)
	if radius <= 0 {
		return nil, nil, nil
	}
	losOK := func(x, y, z float32) bool {
		if spell.AttributesEx1&spellAttr2CanTargetNotInLOS != 0 {
			return true
		}
		return s.hasLineOfSightSpellCheck(motion.Map, refX, refY, refZ, x, y, z)
	}
	checkBits := func(c friendlyCandidate) uint8 {
		var bits uint8
		if hasParty && scope.inParty(c) {
			bits |= petAreaAllyCheckRefParty
		}
		if hasRaidClass && c.class == scope.class && scope.inRaid(c) {
			bits |= petAreaAllyCheckRefRaid
		}
		return bits
	}
	seen := make(map[uint64]struct{})
	checks := make(map[uint64]uint8)
	var players []*playerPos
	var creatures []uint64
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil || targetSession.player.Health == 0 {
			continue
		}
		if sessionIsGameMasterOn(targetSession) {
			continue
		}
		if targetSession.player.Map != motion.Map || targetSession.player.InstanceID != motion.InstanceID {
			continue
		}
		if targetSession.playerGUID == motion.GUID || s.isTotemGUID(targetSession.playerGUID) {
			continue
		}
		candidate := playerPos{Map: targetSession.player.Map, InstanceID: targetSession.player.InstanceID, X: targetSession.player.X, Y: targetSession.player.Y, Z: targetSession.player.Z, GUID: targetSession.playerGUID, Race: targetSession.player.Race, Class: targetSession.player.Class, Level: targetSession.player.Level, FactionTemplate: targetSession.effectiveFactionTemplate(targetSession.player.Race), Reputations: playerReputationMap(targetSession.player.Reputations), Sess: targetSession}
		if s.isHostileFaction(motion.Faction, candidate) {
			continue
		}
		if spellTargetUnitBlockedCaster(spell, targetSession.player.UnitFlags, 0, true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		dx, dy := float64(candidate.X-refX), float64(candidate.Y-refY)
		if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(candidate.Z-refZ)) > float64(radius) {
			continue
		}
		if !losOK(candidate.X, candidate.Y, candidate.Z) {
			continue
		}
		bits := checkBits(friendlyCandidate{guid: candidate.GUID, isPlayer: true, class: candidate.Class, faction: candidate.FactionTemplate})
		if bits == 0 {
			continue
		}
		seen[candidate.GUID] = struct{}{}
		checks[candidate.GUID] = bits
		cp := candidate
		players = append(players, &cp)
	}
	s.sessionsMu.RUnlock()
	s.motionMu.Lock()
	motionMap := s.motionMapLocked(motion.Map, motion.InstanceID)
	motionCandidates := make([]*creatureMotion, 0, len(motionMap))
	motionGUIDs := make(map[uint64]struct{}, len(motionMap))
	for _, cand := range motionMap {
		if cand != nil {
			motionCandidates = append(motionCandidates, cand)
			motionGUIDs[cand.GUID] = struct{}{}
		}
	}
	s.motionMu.Unlock()
	for _, cand := range motionCandidates {
		if cand.Map != motion.Map || cand.InstanceID != motion.InstanceID || cand.Health == 0 {
			continue
		}
		if _, dup := seen[cand.GUID]; dup {
			continue
		}
		if cand.GUID == motion.GUID || s.isTotemGUID(cand.GUID) || spellTargetUnitBlockedCaster(spell, cand.UnitFlags, cand.FlagsExtra, true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		if s.factionTemplatesHostile(motion.Faction, cand.Faction) {
			continue
		}
		dx, dy := float64(cand.X-refX), float64(cand.Y-refY)
		if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(cand.Z-refZ)) > float64(radius) {
			continue
		}
		if !losOK(cand.X, cand.Y, cand.Z) {
			continue
		}
		ownerGUID := cand.OwnerGUID
		if ownerGUID == 0 {
			ownerGUID = cand.CharmOwnerGUID
		}
		bits := checkBits(friendlyCandidate{guid: cand.GUID, faction: cand.Faction, ownerGUID: ownerGUID, typeFlags: cand.TypeFlags})
		if bits == 0 {
			continue
		}
		seen[cand.GUID] = struct{}{}
		checks[cand.GUID] = bits
		creatures = append(creatures, cand.GUID)
	}
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth, COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, motion.Map, float64(refX-radius), float64(refX+radius), float64(refY-radius), float64(refY+radius))
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var low, entry, mapID, faction, unitFlags, flagsExtra, health, typeFlags int64
				var x, y, z float64
				if rows.Scan(&low, &entry, &mapID, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health, &typeFlags) != nil {
					continue
				}
				guid := creatureWorldGUID(uint32(low), uint32(entry))
				if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
					continue
				}
				if _, dup := seen[guid]; dup {
					continue
				}
				if uint32(mapID) != motion.Map || health <= 0 {
					continue
				}
				if guid == motion.GUID || s.isTotemGUID(guid) || spellTargetUnitBlockedCaster(spell, uint32(unitFlags), uint32(flagsExtra), true, motion.UnitFlags&unitFlagPlayerControlled != 0) {
					continue
				}
				if s.factionTemplatesHostile(motion.Faction, uint32(faction)) {
					continue
				}
				fx, fy, fz := float32(x), float32(y), float32(z)
				dx, dy := float64(fx-refX), float64(fy-refY)
				if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(fz-refZ)) > float64(radius) {
					continue
				}
				if !losOK(fx, fy, fz) {
					continue
				}
				bits := checkBits(friendlyCandidate{guid: guid, faction: uint32(faction), typeFlags: uint32(typeFlags)})
				if bits == 0 {
					continue
				}
				seen[guid] = struct{}{}
				checks[guid] = bits
				creatures = append(creatures, guid)
			}
		}
	}
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(motion), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(players))+uint32(len(creatures)) > maxTargets {
		order := make([]int, 0, len(players)+len(creatures))
		for i := range players {
			order = append(order, i)
		}
		for j := range creatures {
			order = append(order, len(players)+j)
		}
		rand.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		keptPlayers := make([]*playerPos, 0, maxTargets)
		keptCreatures := make([]uint64, 0, maxTargets)
		for _, idx := range order[:maxTargets] {
			if idx < len(players) {
				keptPlayers = append(keptPlayers, players[idx])
			} else {
				keptCreatures = append(keptCreatures, creatures[idx-len(players)])
			}
		}
		players, creatures = keptPlayers, keptCreatures
		keptChecks := make(map[uint64]uint8, len(players)+len(creatures))
		for _, hit := range players {
			keptChecks[hit.GUID] |= checks[hit.GUID]
		}
		for _, guid := range creatures {
			keptChecks[guid] |= checks[guid]
		}
		checks = keptChecks
	}
	return s.filterCantTargetCrowdControlledPlayers(spell, motion.Map, motion.InstanceID, players, explicitGUID), s.filterCantTargetCrowdControlled(spell, motion.Map, motion.InstanceID, creatures, explicitGUID), checks
}

// applyInlineCreatureSpellHit runs the per-hit legs of the inline AI
// victim-spell path for one player hit: the AutoBalance damage scaling,
// Unit::DealDamage (Unit.cpp:735-973), the SMSG_SPELLNONMELEEDAMAGELOG
// (Spell.cpp:2542), the victim-side proc half (Spell.cpp:2581-2586), the
// stand-up arm (Spell.cpp:2609-2617), the caster-side SpellHitTarget Eluna
// hook (Spell.cpp:2639-2650), the per-hit trigger consumer
// (Spell.cpp:2652/2913-2957) and the spell_linked type-0 tail
// (Spell.cpp:3503-3512). In C++ these run inside DoTargetSpellHit for every
// target SelectImplicitAreaTargets (Spell.cpp:1227) selected — not just the
// wire victim — which is why this helper exists separately from the cast.
func (s *Server) applyInlineCreatureSpellHit(ctx context.Context, motion *creatureMotion, p *playerPos, spellID, damage, leechBase uint32, schoolMask uint8, now time.Time) {
	// leechBase is the leech effect's share of the incoming base damage
	// (creatureSpellDamage); totalBase below is that base total, captured
	// before the pipeline mutates damage, so the heal basis at the end
	// scales the post-mitigation damage to the leech effect's own share.
	totalBase := damage
	// Spell::EffectSchoolDMG (SpellEffects.cpp:785): the victim-side taken
	// pct legs run on every inline spell hit, ahead of the taken-mitigation
	// block — Unit::SpellDamageBonusTaken (Unit.cpp:7052). The caster is a
	// wild motion (no session), so it arrives by GUID + its 269 amounts
	// (the Ex twin), keeping the 271/269 arms live.
	var inlineSpell wotlk.Spell
	inlineSpellKnown := false
	if s != nil && s.Data != nil {
		if sp, found, err := s.Data.Spell(spellID); err == nil && found {
			inlineSpell, inlineSpellKnown = sp, true
		}
	}
	// Unit::SpellDamageBonusDone (Unit.cpp:6598-6736) for the creature
	// caster: own 13 flat, rank/79/168/303 pct, mod-owner spellmod —
	// replacing the rank-only scale. totalBase/leechBase scale by the
	// same ratio so the leech share stays exact.
	// No damage>0 gate: zero base + positive DoneTotal still applies.
	if inlineSpellKnown {
		doneDamage := s.creatureSpellDamageBonusDone(ctx, motion, inlineSpell, damage, p.GUID, -1, false)
		if leechBase > 0 && damage > 0 {
			leechBase = uint32(uint64(leechBase) * uint64(doneDamage) / uint64(damage))
		}
		damage = doneDamage
		totalBase = doneDamage
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2527-2535): the
	// IsImmunedToDamage check is the FIRST arm of the damage block —
	// ahead of CalculateSpellDamageTaken, so ahead of the taken, block,
	// resilience, resist and absorb legs below. On immune the damage
	// zeroes and no damage-log packet is sent; DealDamage never runs,
	// so no hooks, strips, threat or leech fire — but the
	// DoDamageAndTriggers tail still runs (proc loop :2581, stand-up
	// :2609, hook :2639, trigger consumer :2652). Gated on incoming
	// damage > 0 like the pet path: a zero-damage hit never consults
	// immunity. An unresolvable spell has no immunity arm here (the
	// creature-victim twin's convention).
	damageImmune := false
	if inlineSpellKnown && damage > 0 && p != nil && p.Sess != nil && p.Sess.player != nil {
		damageImmune = p.Sess.isImmuneToDamageSpell(inlineSpell, uint32(schoolMask))
	}
	if damageImmune {
		damage = 0
	}
	// Unit::CalculateAOEAvoidance (Unit.cpp:12397-12404) via
	// Spell::DoEffectOnLaunchTarget (Spell.cpp:7759): an
	// area-targeting damage effect's launch damage scales by the
	// victim's AOE-avoidance product — the 229 arm always, plus the
	// 310 creature-caster arm, since the caster here is a creature.
	// Skipped for FIXED_DAMAGE spells and unresolvable spells.
	if inlineSpellKnown && damage > 0 && spellHasAreaDamageEffect(inlineSpell) && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
		if p.Sess != nil && p.Sess.player != nil {
			if avoid := periodicTickAoeAvoidanceMultiplier(p.Sess.auraTypeModifiersByMiscMask(spellAuraModAoeDamageAvoidance, uint32(schoolMask)), p.Sess.auraTypeModifiersByMiscMask(spellAuraModCreatureAoeDamageAvoidance, uint32(schoolMask)), true); avoid != 1 {
				damage = uint32(float64(damage) * avoid)
			}
		}
	}
	var absorbed, resisted, blocked uint32
	fullBlock := false
	// Unit::CalculateSpellDamageTaken (Unit.cpp:987-1132) arm order on the
	// direct-spell path: victim-side taken pct legs (EffectSchoolDMG) run
	// first, then the physical-school armor arm (Unit.cpp:1002-1006),
	// then the DmgClass switch (crit — wild mobs roll none, Unit.cpp:7167;
	// the player-owned crit arm below — plus the melee/ranged block arm and
	// resilience), then
	// sScriptMgr->ModifySpellDamageTaken (Unit.cpp:1115-1117, the AutoBalance
	// _Modifer_DealDamage hook, AutoBalance.cpp:236), and finally the
	// CalcAbsorbResist tail (Unit.cpp:1121-1130: resist, then absorb).
	// Unit::DealDamageMods (Unit.cpp:686) is the evade/flight zeroing arm,
	// not a damage-modifier hook — it never fires on this path.
	takenBlockRan := false
	// Spell::DoEffectOnLaunchTarget (Spell.cpp:7790): the crit bit lands in
	// the damage log; wild mobs roll no crits (Unit.cpp:7167), so this
	// stays 0 unless the player-owned crit arm below fires.
	isCrit := false
	hitInfo := uint32(0)
	if p.Sess != nil && p.Sess.player != nil && damage > 0 && !damageImmune {
		takenBlockRan = true
		if inlineSpellKnown {
			damage = spellDamageBonusTakenEx(damage, inlineSpell, uint32(schoolMask), p.Sess, motion.GUID, casterIgnoreResistAmounts(s, motion.Map, motion.InstanceID, motion.GUID, uint32(schoolMask)), 1.0, 0)
		}
		// Unit::IsDamageReducedByArmor (Unit.cpp:1618-1625): physical
		// schools only, skipped by SPELL_ATTR0_CU_IGNORE_ARMOR; a null
		// spellInfo runs the arm, so an unknown spell does too. The
		// SPELLMOD_IGNORE_ARMOR / player-ARP / npcbot legs are
		// player-or-bot-gated in C++ — a creature caster gets none.
		// Hybrid (melee+magic) spells skip this arm: C++ strips the NORMAL
		// bit at load (SpellMgr.cpp:2830), so IsDamageReducedByArmor is
		// false for them, and the armor comparison moves into
		// CalcSpellResistedDamage (Unit.cpp:1764-1770) — which runs even
		// under CU_IGNORE_ARMOR.
		isHybridSpell := inlineSpellKnown && inlineSpell.SchoolMask&spellSchoolMaskNormal != 0 && inlineSpell.SchoolMask&0x7E != 0
		if damage > 0 && schoolMask&spellSchoolMaskNormal != 0 &&
			!isHybridSpell && (!inlineSpellKnown || inlineSpell.Attributes&spellAttr0CUIgnoreArmor == 0) &&
			(!inlineSpellKnown || inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0) {
			armor := s.creatureIgnoreTargetResistArmorForSpell(creatureAuraKeyForMotion(motion), float64(p.Sess.player.Armor), inlineSpell, inlineSpellKnown)
			damage = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), uint8(maxUint32(motion.Level, 1)), p.Sess.player.Level, damage)
		}
		// NpcBot spell multiplier (Unit.cpp:1014-1022, 1088-1095):
		// IsNPCBotOrPet caster, post-armor, pre-crit, FIXED-gated.
		if damage > 0 && inlineSpellKnown && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
			damage = s.applyBotDamageMultiplier(motion.FlagsExtra, uint32(schoolMask), damage)
		}
		// Unit::SpellCritChanceDone (Unit.cpp:7167-7212): wild mobs can't
		// crit with spells; only a caster with a non-null GetSpellModOwner
		// (Object.cpp:2246-2261 — a player, a pet, or a player-owned
		// totem) can. A player-charmed wild mob has a player charmer
		// (OwnerGUID) but is neither pet nor totem, so C++ gives it no
		// crits; the GetSpellModOwner twin below resolves it to nil and
		// the whole arm stays closed, same as a wild creature. The crit
		// bonus sits
		// in the DmgClass switch (Unit.cpp:1023-1040), post-armor,
		// pre-resilience, and the taken arms feed the roll
		// (Unit.cpp:7228-7240). The melee/ranged-DmgClass taken leg rides
		// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2901) via
		// creatureSpellCritChanceTaken — the caster-side scripted arms
		// (Shatter) read caster OVERRIDE_CLASS_SCRIPTS auras from the
		// creature store (creatureOverrideClassScriptAuras).
		var owner *session
		if motion != nil {
			owner = s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
		}
		if damage > 0 && inlineSpellKnown && motion != nil && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
			// Done chance is zero without a mod owner
			// (Unit.cpp:7169-7172); the taken fold below still runs.
			chance := 0.0
			if owner != nil {
				chance = s.creatureSpellCritChanceDone(creatureAuraKeyForMotion(motion), motion.FlagsExtra&0x20000 != 0, schoolMask, inlineSpell, true, owner)
			}
			// Unit::SpellCritChanceDone (Unit.cpp:7209-7210): the mod
			// owner's SPELLMOD_CRITICAL_CHANCE folds into the done
			// chance, and its SPELLMOD_CRIT_DAMAGE_BONUS into the
			// crit-bonus arms below — owner is the GetSpellModOwner
			// twin, never the raw charmer GUID.
			// Spell::DoEffectOnLaunchTarget (Spell.cpp:7782-7790): the taken
			// fold runs unconditionally — there is no done-gate before it.
			// Unit::SpellCritChanceTaken (Unit.cpp:7228-7240): MAGIC
			// takes 179 pre-resilience and 197 post, MELEE/RANGED take
			// the GetUnitCriticalChanceTaken leg (Unit.cpp:2858-2901).
			// Unit::CanApplyResilience (Unit.cpp:12333) runs on the caster:
			// the owner must be a player — a creature-charmed caster
			// resolves to nil here and skips the reduction — and the
			// caster must not be a vehicle (!IsVehicle, the
			// UNIT_MASK_VEHICLE / vehicle-kit arm).
			chance = s.creatureSpellCritChanceTaken(chance, p.Sess, creatureAuraKey{}, true, motion.GUID, motion.Level, uint32(p.Sess.player.Level), schoolMask, inlineSpell, s.creatureCasterCanApplyResilience(motion))
			isCrit = chance > 0 && rand.Float64() < chance
			if isCrit {
				// Unit::SpellCriticalDamageBonus (Unit.cpp:7411-7449) /
				// the melee/ranged arm (Unit.cpp:1045-1062): the caster's
				// 163/169 crit-damage auras now fold from the creature
				// store (the old nil-session call carried only the base
				// half/double).
				mask, _ := p.Sess.targetCreatureTypeMask(ctx, p.GUID)
				if inlineSpell.DefenseType == spellDamageClassMagic {
					damage = s.creatureSpellCriticalDamageBonus(creatureAuraKeyForMotion(motion), uint32(schoolMask), damage, mask, inlineSpell, owner)
				} else {
					damage = s.creatureSpellWeaponCritDamageBonus(creatureAuraKeyForMotion(motion), creatureAuraKey{}, p.Sess, true, uint32(schoolMask), damage, inlineSpell, mask, owner)
				}
				hitInfo = 0x02
			}
		}
		// Unit::CalculateSpellDamageTaken block arm (Unit.cpp:1013-1062)
		// with Unit::isSpellBlocked (Unit.cpp:2412-2430): melee/ranged
		// DmgClass physical spells can be blocked even when the caster is
		// a wild motion — the block chance and shield value are victim-side
		// (the player's CanBlock gate rejects creature victims implicitly:
		// this path only hits players). Sits after the crit fold and before
		// resilience, matching the C++ arm order.
		if damage > 0 && inlineSpellKnown && motion != nil {
			victimTarget := combatTarget{
				GUID:        p.GUID,
				X:           p.Sess.player.X,
				Y:           p.Sess.player.Y,
				Orientation: p.Sess.player.Orientation,
				Level:       p.Sess.player.Level,
				Armor:       p.Sess.player.Armor,
			}
			if b, ok := s.spellTakenBlockAmountFrom(victimTarget, true, p.Sess, inlineSpell, damage, uint8(maxUint32(motion.Level, 1)), motion.X, motion.Y); ok {
				blocked = b
				damage -= b
				fullBlock = blocked > 0 && damage == 0
			}
		}
		// Unit::CalculateSpellDamageTaken resilience arm (Unit.cpp:1079,
		// 1105): Unit::CanApplyResilience (Unit.cpp:12333) runs on the
		// caster — GetOwnerGUID().IsPlayer() with !IsVehicle(), charm
		// resolving to the pre-charm owner (UNIT_FIELD_SUMMONEDBY). A wild
		// creature's owner is no player, and neither is a creature charmer,
		// so those casts never reduce the victim by resilience; a
		// player-owned non-vehicle motion (pet/charm/totem) does.
		if damage > 0 && s.creatureCasterCanApplyResilience(motion) && (!inlineSpellKnown || inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0) {
			// Unit::CalculateSpellDamageTaken (Unit.cpp:1079-1080): the
			// MELEE/RANGED-DmgClass arm reduces by the melee/ranged taken
			// rating, not the spell one (Unit.cpp:1105-1107 keeps
			// CR_CRIT_TAKEN_SPELL for the MAGIC arm).
			resilCR := uint8(CombatRatingCritTakenSpell)
			if inlineSpellKnown && inlineSpell.DefenseType != spellDamageClassMagic {
				if spellWeaponAttackType(inlineSpell) == protocol.RangedAttack {
					resilCR = CombatRatingCritTakenRanged
				} else {
					resilCR = CombatRatingCritTakenMelee
				}
			}
			p.Sess.applyResilienceToDamage(true, &damage, isCrit, resilCR)
		}
		// ModifySpellDamageTaken: the AutoBalance damage multiplier scales
		// the post-switch damage, ahead of the resist/absorb tail.
		damage = s.autoBalanceModifyDealDamage(motion, p.Sess, damage)
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060) resistance leg:
		// partial resists run for magic schools only. The creature caster's
		// SPELL_AURA_MOD_TARGET_RESISTANCE (123) misc-mask sum lands on the
		// template resistance (Unit.cpp:1791-1792); the spell-derived
		// ATTR4/binary/hybrid arms ride the spellResistInput.
		preResistDmg := damage
		if damage > 0 && schoolMask > 1 {
			mask123 := uint32(schoolMask)
			if mask123&0x7E != 0 {
				mask123 &^= 1
			}
			var targetResistMod int32
			for _, amount := range s.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(motion), spellAuraModTargetResistance, mask123) {
				targetResistMod += amount
			}
			// Unit::CalcSpellResistedDamage (Unit.cpp:1764-1770): the hybrid
			// armor figure is evaluated on the post-crit damage, like the
			// C++ leg inside DealDamage.
			hybridArmorReduced := uint32(0)
			if isHybridSpell {
				armor := s.creatureIgnoreTargetResistArmorForSpell(creatureAuraKeyForMotion(motion), float64(p.Sess.player.Armor), inlineSpell, inlineSpellKnown)
				hybridArmorReduced = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), uint8(maxUint32(motion.Level, 1)), p.Sess.player.Level, damage)
			}
			resisted, damage = calcMagicSpellResistance(damage, schoolMask, p.Sess.player.Resistances, uint8(maxUint32(motion.Level, 1)), p.Sess.player.Level, false, false, s.creatureIgnoreResistPctForSpell(creatureAuraKeyForMotion(motion), inlineSpell, inlineSpellKnown, uint32(schoolMask)), spellResistInput{
				ignoreResistances:  inlineSpellKnown && inlineSpell.AttributesEx4&spellAttr4IgnoreResistances != 0,
				binary:             inlineSpellKnown && inlineSpell.AttributesCu&spellAttr0CuBinarySpell != 0,
				hybrid:             isHybridSpell,
				hybridArmorReduced: hybridArmorReduced,
				targetResistMod:    targetResistMod,
			}, s.creatureSpellPenetration(motion))
		}
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857) absorb leg: max(194
		// misc-masked pct, 245 ability pct affecting the cast spell) of the
		// damage bypasses the victim's shields.
		if damage > 0 {
			// C++ takes the bypass pct on the pre-resist damage (Unit.cpp:1853) and re-adds it after the absorb loops (:1975); the pool is the post-resist damage less the bypass, floored at zero (ModifyDamage clamp, Unit.cpp:194-196). Nothing sits between resist and absorb here, so preResistDmg is the CalcAbsorbResist entry damage.
			bypass := absorbIgnoreBypass(preResistDmg, s.creatureAbsorbIgnorePctForSpell(creatureAuraKeyForMotion(motion), uint32(schoolMask), spellID))
			pool := damage
			if bypass > pool {
				pool = 0
			} else {
				pool -= bypass
			}
			absorbed, damage = p.Sess.applyAbsorptionShields(pool, schoolMask)
			damage += bypass
		}
		// Unit::CalculateSpellDamageTaken (Unit.cpp:1127-1131): the HitInfo
		// absorb/resist bits — full when the pre-resist damage is wholly
		// absorbed/resisted, partial otherwise — computed here from the
		// CalcAbsorbResist entry damage, ahead of the damage log below.
		if absorbed > 0 {
			if preResistDmg-absorbed == 0 {
				hitInfo |= protocol.HitInfoFullAbsorb
			} else {
				hitInfo |= protocol.HitInfoPartialAbsorb
			}
		}
		if resisted > 0 {
			if preResistDmg-resisted == 0 {
				hitInfo |= protocol.HitInfoFullResist
			} else {
				hitInfo |= protocol.HitInfoPartialResist
			}
		}
	}
	if !takenBlockRan && !damageImmune {
		damage = s.autoBalanceModifyDealDamage(motion, p.Sess, damage)
	}
	overkill := uint32(0)
	// Spell::EffectHealthLeech leech basis (SpellEffects.cpp:1539-1540):
	// the damage the target actually lost — overkill excluded, post-absorb
	// — captured before the damage legs mutate health; the caster-heal arm
	// lands at the end of this function with the other cast-completion legs.
	leechDealt := uint32(0)
	if p.Sess != nil && p.Sess.player != nil && !damageImmune {
		// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD victims take no
		// damage — the kill/health legs are skipped explicitly (not via a
		// damage==0 gate) because absorbed-to-zero damage still runs them
		// in C++.
		godNegated := p.Sess.godCheatActive()
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060): split-damage auras
		// (81/153) redirect part of the damage to the aura's caster, ahead
		// of the 300 share leg. The damage log below keeps the post-split
		// amount (the split hook sends its own log for the redirected
		// portion); only the god arm predates the log, matching C++
		// sending SMSG_SPELLNONMELEEDAMAGELOG before DealDamage
		// (Spell.cpp:2542).
		if !godNegated && damage > 0 {
			damage = p.Sess.server.splitDamageToCaster(ctx, p.GUID, true, creatureAuraKey{}, motion.GUID, damage, uint32(schoolMask))
		}
		// Unit::DealDamage (Unit.cpp:766-788):
		// SPELL_AURA_SHARE_DAMAGE_PCT copies CalculatePct(damage,
		// amount) to the aura's caster.
		if !godNegated && damage > 0 {
			p.Sess.splitShareDamagePct(ctx, p.GUID, true, creatureAuraKey{}, motion.GUID, damage, uint32(schoolMask))
		}
		// Unit::DealDamage (Unit.cpp:869-870): HIGHEST_HIT_RECEIVED
		// fires for any damage to a player victim, creature-caster
		// spells included.
		p.Sess.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
		victimHealth := p.Sess.player.Health
		if !godNegated {
			leechDealt = leechHealBasis(damage, leechBase, totalBase, victimHealth)
		}
		// Duel defeat (Unit.cpp:825-853, 957-973): a charmed creature's
		// spell lands as a duel defeat when its charmer is the duel
		// opponent (GetControllingPlayer, Unit.cpp:5996); a wild
		// creature's exactly-health-1 hit still completes the duel as
		// won, while its lethal hit kills and interrupts.
		if !godNegated && duelDefeatOnDamage(p.Sess, p.Sess.controllingPlayerGUID(motion.GUID), damage, victimHealth) {
			// Duel defeat consumed the hit — loser at 1 HP, duel complete.
		} else if !godNegated && damage >= victimHealth {
			overkill = damage - victimHealth
			p.Sess.player.Health = 0
			p.IsDead = true
			p.Sess.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((motion.GUID>>24)&0xFFFFFF), 1)
			// GetCharmerOrOwnerPlayerOrPlayerItself (Unit.cpp:11279):
			// a player-owned pet's kill credits its owner; a wild
			// creature resolves to no player.
			var creatureKiller *session
			if motion.OwnerGUID != 0 {
				creatureKiller = s.findSessionByGUID(motion.OwnerGUID)
			}
			p.Sess.killPlayer(ctx, creatureKiller, false, true)
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): C++ Unit::Kill
			// player-victim branch — attacker is a wild creature (no
			// owner player, so no pet arm):
			// attacker->AI()->KilledUnit(victim) (Unit.cpp:11359-11361).
			s.fireCreatureTargetDied(ctx, motion, p.Sess.luaPlayer())
			// Eluna PLAYER_EVENT_ON_KILLED_BY_CREATURE (8): Unit::Kill tail
			// (Unit.cpp:11466-11480), attacker is the creature.
			s.fireKilledByCreatureHook(ctx, motion, p.Sess)
			// SmartAI::KilledUnit (SmartAI.cpp:578-581): the player-victim
			// branch arm (Unit.cpp:11359-11361), pet double dispatch
			// included — a pet killer takes the pet arm on itself too.
			s.smartKilledUnitPlayerVictim(ctx, motion, p.GUID)
			if motion.BossAI != nil {
				motion.BossAI.OnKillPlayer(ctx, s, motion, p.GUID)
			}
			// Unit::Kill (Unit.cpp:11283-11290): the PROC_FLAG_KILL leg
			// fires for the killing-blow unit regardless of damage
			// source — the melee path bridges it at its own kill site,
			// and this spell-hit site was missing it; the KILLED/DEATH
			// legs already ran inside killPlayer (death.go).
			s.fireCreatureMeleeAuraProcs(ctx, motion, p.GUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      motion.GUID,
			})
		} else if !godNegated {
			p.Sess.player.Health -= damage
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage received.
			p.Sess.grantRageFromDamageTaken(ctx, damage)
			// Unit::DealDamage (Unit.cpp:906-913): random durability
			// loss on HIT TAKEN — the victim is a player.
			p.Sess.rollDurabilityLossOnHit(ctx, damage)
			// Unit::DealDamage (Unit.cpp:936-937): a damage spell carrying
			// SPELL_ATTR7_NO_PUSHBACK_ON_DAMAGE or
			// SPELL_ATTR3_TREAT_AS_PERIODIC never delays the victim's
			// cast or channel — the !spellProto arm pushes back when the
			// DBC row is unavailable, and the pushback leg requires
			// non-zero damage. The victim != attacker arm is vacuous
			// here (creature caster, player victim).
			pushesBack := true
			if s != nil && s.Data != nil {
				if spellInfo, found, err := s.Data.Spell(spellID); err == nil && found {
					pushesBack = spellInfo.AttributesEx3&spellAttr3TreatAsPeriodic == 0 &&
						spellInfo.AttributesEx7&spellAttr7NoPushbackOnDamage == 0
				}
			}
			if damage > 0 && pushesBack {
				// Reference Unit::DealDamage -> Spell::Delayed / DelayedChannel
				p.Sess.delayCurrentCast()
				p.Sess.delayCurrentChannel()
			}
			p.Sess.procSpellDirectDamageAuras(spellID)
		}
		logPkt := buildSpellNonMeleeDamageLog(p.GUID, motion.GUID, spellID, damage, overkill, schoolMask, absorbed, resisted, hitInfo, blocked)
		_ = p.Sess.write(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, true)
		if s != nil {
			s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, p.Sess)
		}
		p.Sess.lastCombatTime = now
		if p.Sess.player.UnitFlags&unitFlagInCombat == 0 {
			markPlayerInCombat(ctx, p.Sess, motion.GUID)
		}
		p.Sess.sendPlayerUpdate()
		// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
		// creatures are signaled OwnerAttackedBy on any non-DoT damage.
		if s != nil {
			s.triggerPetDefensive(ctx, p.Map, p.InstanceID, p.GUID, motion.GUID, scripting.CreatureEventOnOwnerAttackedAt)
		}
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586):
	// Unit::ProcSkillsAndAuras (Unit.cpp:5355-5366) fires the victim-
	// side half with the taken pre-fill plus PROC_FLAG_TAKEN_DAMAGE
	// ORed by the damage arm (Spell.cpp:2545) — on an immune hit that
	// arm bypasses the OR (Spell.cpp:2540-2546) and the helper yields
	// the IMMUNE hit mask with damage 0 — the player victim's
	// own auras evaluate the hit as a taken-proc event
	// (PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT; Unit.cpp:
	// 10385-10418). The canEffectTrigger gate (Spell.cpp:2440-2442):
	// SPELL_ATTR3_CANT_TRIGGER_PROC never reaches the loop (checked
	// inside procSpellHitTakenAuraTriggers), the m_procDeep recursion
	// guard is the victim session's procDeep (Unit::CanProc,
	// Unit.h:1609), and the CanExecuteTriggersOnHit(EffectMask) arm
	// folds into the non-zero-effect model — this path applies every
	// non-zero effect to every hit p. Runs after the damage
	// legs and before the stand-up arm, matching C++ order (2581
	// precedes 2609), and fires even under the god cheat — C++'s
	// CHEAT_GOD skip lives inside DealDamage, not the proc call.
	// The creature actor has no auras, so only the taken leg runs.
	if p.Sess != nil && p.Sess.player != nil && p.Sess.procDeep == 0 {
		p.Sess.procSpellHitTakenAuraTriggers(ctx, motion.GUID, spellID, true, damageImmune, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, isCrit, absorbed, damage, false, false, 0, blocked > 0, fullBlock)
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2609-2617): a
	// non-friendly non-positive (or dispel-effect) spell hit stands
	// the target up. The EVADE-miss arm is vacuous (no miss model on
	// this path) and the friendly gate rides the path — the tick only
	// casts hostile AI spells at its attack victim. The AtTargetAttacked
	// half is covered by the combat-state writes in the damage block
	// above (lastCombatTime / UNIT_FLAG_IN_COMBAT); its threat, loot-
	// recipient and PvP legs need a player threat manager, a player
	// caster, or a player owner — none of which a wild creature caster
	// has — documented no-bridge.
	//
	// Spell::TargetInfo::DoDamageAndTriggers AI legs (Spell.cpp:2639-
	// 2650): the caster-side SpellHitTarget Eluna hook — the same arm
	// bridged in castCreatureSpellInternal (boss_ai.go); this inline
	// AI victim-spell path is a second hit site for it. Both arms run
	// after the damage legs above, matching C++ order (damage is dealt
	// before 2609/2639), and both gate on a DBC-known spell the way
	// the castCreatureSpellInternal bridge does.
	if s != nil && s.Data != nil {
		if spellInfo, found, err := s.Data.Spell(spellID); err == nil && found {
			if p.Sess != nil && p.Sess.player != nil &&
				(!spellIsPositive(spellInfo) || spellHasEffect(spellInfo, spellEffectDispel)) {
				p.Sess.standPlayerUp()
			}
			s.fireCreatureSpellHitTarget(ctx, motion, p.GUID, spellID)
			// Spell::DoTriggersOnSpellHit (Spell.cpp:2652/2913-2957):
			// the per-hit trigger consumer — the ADD_TARGET_TRIGGER
			// snapshot plus the spell_linked type-1 rows — runs
			// inside DoTargetSpellHit per hit target, ahead of the
			// _cast tail, so it fires here on the inline path too
			// (castCreatureSpellInternal runs the same consumer for
			// its own casts).
			s.fireCreatureHitTriggers(ctx, motion, spellInfo, spellID, []uint64{p.GUID})
			// Spell::_cast spell_linked tail (Spell.cpp:3503-3512):
			// type-0 rows fire once per cast at cast completion, not
			// per hit target — the once-per-cast call rides the
			// creaturemotion.go cast tail, after every hit leg.
			// Spell::EffectHealthLeech (SpellEffects.cpp:1513-1553) for a
			// creature caster: the caster heals for the damage the target
			// actually lost (leechDealt above) times the effect's
			// CalcValueMultiplier (eff.Amplitude, SpellInfo.cpp:344),
			// then the SpellHealingBonusDone/Taken self folds
			// (Unit.cpp:7505-7632, 7714-7759). The C++ gates on the caster
			// being alive and the unit target existing.
			if spellHasEffect(spellInfo, spellEffectHealthLeech) && motion != nil && leechDealt > 0 {
				leechIdx := -1
				for i := range spellInfo.Effects {
					if spellInfo.Effects[i].Effect == spellEffectHealthLeech {
						leechIdx = i
						break
					}
				}
				// SpellEffectInfo::CalcValueMultiplier (SpellInfo.cpp:528-536):
				// the caster mod-owner's SPELLMOD_VALUE_MULTIPLIER folds via
				// GetSpellModOwner — a pet/totem motion's owner player; a wild
				// or charmed caster resolves nil (the C++ null-modOwner path).
				modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
				multiplier := calcValueMultiplier(spellInfo, leechIdx, modOwner)
				if heal := effectValueMultiplied(leechDealt, multiplier); heal > 0 {
					// Unit::SpellHealingBonusDone (Unit.cpp:7505-7632): for
					// HEALTH_LEECH spells the flat DoneTotal is zeroed
					// (Unit.cpp:7605-7610), so only the DoneTotalMod percent
					// leg over the caster's 136 auras survives, followed by
					// the mod-owner's SPELLMOD_DAMAGE fold (Unit.cpp:7624;
					// HEAL is not DOT, so the DOT op never applies here).
					heal = s.creatureLeechHealDoneLegs(ctx, motion, spellInfo, heal)
					// Unit::SpellHealingBonusTaken (Unit.cpp:7714-7759): the
					// direct-heal arms — MOD_HEALING_PCT min/max and the
					// caster-matched MOD_HEALING_RECEIVED — on the caster's
					// own aura store (the heal target is the caster).
					heal = creatureHealingTakenBonus(s, creatureAuraKeyForMotion(motion), motion.GUID, spellInfo, true, heal, false)
					// Spell::EffectHealthLeech (SpellEffects.cpp:1543-1548):
					// the caster self-heal runs through Unit::HealBySpell, so
					// CalcHealAbsorb applies ahead of the health gain and the
					// heal log (Unit.cpp:6569) fans out from the caster's
					// visibility set. HealBySpell's ModifyHealRecieved hook
					// is dead in C++ (Unit.cpp:6565-6567 modifies a copy
					// never written back), so no AutoBalance scale rides it.
					absorbed := s.creatureApplyHealAbsorb(creatureAuraKeyForMotion(motion), uint32(schoolMask), heal)
					netHeal := heal - absorbed
					// Unit::DealHeal (Unit.cpp:6299-6304): the self-heal fires
					// both AI hooks on the caster motion — C++ has no
					// healer==victim filter on HealReceived/HealDone.
					fireDealHealAIHooks(ctx, s, motion, motion, motion.GUID, motion.GUID, &netHeal)
					overheal := uint32(0)
					alive := false
					s.motionMu.Lock()
					if live := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID); live != nil && live.Health > 0 {
						alive = true
						if live.MaxHealth > 0 && uint64(live.Health)+uint64(netHeal) > uint64(live.MaxHealth) {
							overheal = uint32(uint64(live.Health) + uint64(netHeal) - uint64(live.MaxHealth))
						}
						live.Health += netHeal
						if live.MaxHealth > 0 && live.Health > live.MaxHealth {
							live.Health = live.MaxHealth
						}
					}
					s.motionMu.Unlock()
					if alive {
						logPkt := buildSpellHealLog(motion.GUID, motion.GUID, spellID, netHeal, overheal, absorbed, false)
						s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), logPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
					}
				}
			}
		}
	}
}

// applyInlineCreatureSpellHitCreature is the creature-victim twin of
// applyInlineCreatureSpellHit for the inline AI victim-spell path: the
// area-selected enemy creatures from creatureAIAreaEnemyCreatures take
// their own per-hit legs (Spell.cpp:1227 selects every enemy unit, not
// just players). The pipeline mirrors the return-trip pipeline in
// applyInlineReflectReturnTrip (the creature-victim order: taken, armor,
// block, resilience, AutoBalance, resist, absorb) plus the pet-path
// creature-victim legs (split, share, DamageTaken hooks, rage, strips,
// taken procs, stand-up, OnHitBySpell/SpellHitTarget hooks, triggers,
// leech heal). Differences from the player twin are structural, not
// C++-driven: the damage log fans out via the caster's visibility set (a
// creature victim has no session to write to), the tap leg is skipped (a wild
// attacker taps nothing, Unit.cpp:872-876), and the threat/engage legs
// are skipped (the pet branch's threat amount is session-driven and does
// not transfer to a wild caster). The share leg runs through the wire
// victim's session as vehicle when one exists — splitShareDamagePct reads
// no session fields when victimIsPlayer is false (the return-trip
// precedent uses the reflector session the same way) — and the crit-mask
// lookup uses the same vehicle. A damage-immune victim takes nothing and
// sends no log (DoDamageAndTriggers' first arm, Spell.cpp:2538) but still
// runs the proc/stand-up/hook/trigger tail, like the return trip.
func (s *Server) applyInlineCreatureSpellHitCreature(ctx context.Context, motion *creatureMotion, victimGUID uint64, spellID, damage, leechBase uint32, schoolMask uint8, vehicle *session) {
	if s == nil || motion == nil || victimGUID == 0 || victimGUID == motion.GUID {
		return
	}
	// leechBase is the leech effect's share of the incoming base damage
	// (creatureSpellDamage); totalBase below is that base total, captured
	// before the pipeline mutates damage, so the heal basis below scales
	// the post-mitigation damage to the leech effect's own share.
	totalBase := damage
	victim := s.findCreatureMotion(motion.Map, motion.InstanceID, victimGUID)
	if victim == nil || victim.Health == 0 {
		return
	}
	victimKey := creatureAuraKeyForMotion(victim)
	casterKey := creatureAuraKeyForMotion(motion)
	victimHealth := victim.Health
	victimLevel := uint8(maxUint32(victim.Level, 1))
	attackerLevel := uint8(maxUint32(motion.Level, 1))
	stats := s.loadCreatureStats(ctx, victim.Entry)
	var inlineSpell wotlk.Spell
	inlineSpellKnown := false
	if s.Data != nil {
		if sp, found, err := s.Data.Spell(spellID); err == nil && found {
			inlineSpell, inlineSpellKnown = sp, true
		}
	}
	// Unit::SpellDamageBonusDone (Unit.cpp:6598-6736) for the creature
	// caster: own 13 flat, rank/79/168/303 pct, mod-owner spellmod —
	// replacing the rank-only scale. totalBase/leechBase scale by the
	// same ratio so the leech share stays exact.
	// No damage>0 gate: zero base + positive DoneTotal still applies.
	if inlineSpellKnown {
		doneDamage := s.creatureSpellDamageBonusDone(ctx, motion, inlineSpell, damage, victimGUID, -1, false)
		if leechBase > 0 && damage > 0 {
			leechBase = uint32(uint64(leechBase) * uint64(doneDamage) / uint64(damage))
		}
		damage = doneDamage
		totalBase = doneDamage
	}
	// Unit::CalculateAOEAvoidance (Unit.cpp:12397-12404) via
	// Spell::DoEffectOnLaunchTarget (Spell.cpp:7759): area-effect
	// damage scales by the victim's 229 product plus the 310
	// creature-caster arm, before the taken pipeline — the
	// boss_ai.go creature-caster twin of this leg.
	if damage > 0 && inlineSpellKnown && spellHasAreaDamageEffect(inlineSpell) && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
		damage = calculateAOEAvoidance(damage, creatureAuraModifiersByMiscMask(s, victimKey, spellAuraModAoeDamageAvoidance, uint32(schoolMask)), creatureAuraModifiersByMiscMask(s, victimKey, spellAuraModCreatureAoeDamageAvoidance, uint32(schoolMask)), motion.GUID)
	}
	var absorbed, resisted, blocked uint32
	fullBlock := false
	isCrit := false
	hitInfo := uint32(0)
	damageImmune := false
	if inlineSpellKnown {
		damageImmune = creatureImmuneToDamageSpell(s, victimKey, inlineSpell, uint32(schoolMask))
	}
	if !damageImmune {
		if damage > 0 && inlineSpellKnown {
			damage = creatureSpellDamageBonusTakenEx(s, damage, inlineSpell, uint32(schoolMask), victimKey, motion.GUID, casterIgnoreResistAmounts(s, motion.Map, motion.InstanceID, motion.GUID, uint32(schoolMask)), 1.0, 0)
		}
		isHybrid := schoolMask&spellSchoolMaskNormal != 0 && schoolMask&0x7E != 0
		if damage > 0 && schoolMask&spellSchoolMaskNormal != 0 && !isHybrid &&
			(!inlineSpellKnown || inlineSpell.Attributes&spellAttr0CUIgnoreArmor == 0) &&
			(!inlineSpellKnown || inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0) {
			armor := s.creatureIgnoreTargetResistArmorForSpell(casterKey, s.liveCreatureArmor(victimKey, victim, float64(stats.Armor)), inlineSpell, inlineSpellKnown)
			damage = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), attackerLevel, victimLevel, damage)
		}
		// NpcBot spell multiplier (Unit.cpp:1014-1022, 1088-1095):
		// IsNPCBotOrPet caster, post-armor, pre-crit, FIXED-gated.
		if damage > 0 && inlineSpellKnown && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
			damage = s.applyBotDamageMultiplier(motion.FlagsExtra, uint32(schoolMask), damage)
		}
		// Unit::SpellCritChanceDone (Unit.cpp:7167-7212): wild mobs roll no
		// crits; only a caster with a non-null GetSpellModOwner (a
		// player-owned motion) rolls, mirroring the player twin's arm.
		// SPELL_ATTR4_FIXED_DAMAGE skips the whole taken-mitigation block
		// (Unit.cpp:999-1000): a fixed-damage spell never rolls or lands a
		// crit — the roll, the bonus and the log crit bit all sit inside
		// the DmgClass switch the guard wraps.
		if damage > 0 && inlineSpellKnown && inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0 {
			// Done chance zero without a mod owner; taken fold runs
			// unconditionally (Spell.cpp:7782-7790).
			owner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
			chance := 0.0
			if owner != nil {
				chance = s.creatureSpellCritChanceDone(casterKey, motion.FlagsExtra&0x20000 != 0, schoolMask, inlineSpell, true, owner)
			}
			chance = s.creatureSpellCritChanceTaken(chance, nil, victimKey, false, motion.GUID, motion.Level, uint32(victimLevel), schoolMask, inlineSpell, s.creatureCasterCanApplyResilience(motion))
			isCrit = chance > 0 && rand.Float64() < chance
			if isCrit {
				var mask uint32
				if vehicle != nil {
					mask, _ = vehicle.targetCreatureTypeMask(ctx, victimGUID)
				}
				if inlineSpell.DefenseType == spellDamageClassMagic {
					damage = s.creatureSpellCriticalDamageBonus(casterKey, uint32(schoolMask), damage, mask, inlineSpell, owner)
				} else {
					damage = s.creatureSpellWeaponCritDamageBonus(casterKey, victimKey, nil, false, uint32(schoolMask), damage, inlineSpell, mask, owner)
				}
				hitInfo = 0x02
			}
		}
		if damage > 0 && inlineSpellKnown {
			victimTarget := combatTarget{
				GUID:        victimGUID,
				Map:         motion.Map,
				InstanceID:  motion.InstanceID,
				X:           victim.X,
				Y:           victim.Y,
				Orientation: victim.Orientation,
				Level:       victimLevel,
			}
			if b, ok := s.spellTakenBlockAmountFrom(victimTarget, false, nil, inlineSpell, damage, attackerLevel, motion.X, motion.Y); ok {
				blocked = b
				damage -= b
				fullBlock = blocked > 0 && damage == 0
			}
		}
		if damage > 0 {
			resilCR := uint8(CombatRatingCritTakenSpell)
			if inlineSpellKnown && inlineSpell.DefenseType != spellDamageClassMagic {
				if spellWeaponAttackType(inlineSpell) == protocol.RangedAttack {
					resilCR = CombatRatingCritTakenRanged
				} else {
					resilCR = CombatRatingCritTakenMelee
				}
			}
			if s.creatureVictimTakesResilience(victim) && s.creatureCasterCanApplyResilience(motion) && (!inlineSpellKnown || inlineSpell.AttributesEx4&spellAttr4FixedDamage == 0) {
				if ownerSess := s.ownerPlayerSessionOfMotion(victim); ownerSess != nil {
					ownerSess.applyResilienceToDamage(true, &damage, isCrit, resilCR)
				}
			}
		}
		damage = s.autoBalanceModifyDealDamageOnMap(motion, motion.Map, damage)
		preResistDmg := damage
		if damage > 0 && schoolMask > 1 {
			mask123 := uint32(schoolMask)
			if mask123&0x7E != 0 {
				mask123 &^= 1
			}
			var targetResistMod int32
			for _, amount := range s.creatureAuraTypeAmountsByMiscMask(casterKey, spellAuraModTargetResistance, mask123) {
				targetResistMod += amount
			}
			hybridArmorReduced := uint32(0)
			if isHybrid {
				armor := s.creatureIgnoreTargetResistArmorForSpell(casterKey, s.liveCreatureArmor(victimKey, victim, float64(stats.Armor)), inlineSpell, inlineSpellKnown)
				hybridArmorReduced = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), attackerLevel, victimLevel, damage)
			}
			resistances := s.petFoldedResistances(victimKey, stats.Resistances)
			resisted, damage = calcMagicSpellResistance(damage, schoolMask, resistances, attackerLevel, victimLevel, true, false, s.creatureIgnoreResistPctForSpell(casterKey, inlineSpell, inlineSpellKnown, uint32(schoolMask)), spellResistInput{
				ignoreResistances:  inlineSpellKnown && inlineSpell.AttributesEx4&spellAttr4IgnoreResistances != 0,
				binary:             inlineSpellKnown && inlineSpell.AttributesCu&spellAttr0CuBinarySpell != 0,
				hybrid:             isHybrid,
				hybridArmorReduced: hybridArmorReduced,
				targetResistMod:    targetResistMod,
				victimResistBonus:  s.creatureResistanceBonus(victim),
			}, s.creatureSpellPenetration(motion))
		}
		if damage > 0 {
			bypass := absorbIgnoreBypass(preResistDmg, s.creatureAbsorbIgnorePctForSpell(casterKey, uint32(schoolMask), spellID))
			pool := damage
			if bypass > pool {
				pool = 0
			} else {
				pool -= bypass
			}
			absorbed, damage = s.applyCreatureAbsorptionShields(victimKey, pool, schoolMask)
			damage += bypass
		}
		// Unit::CalculateSpellDamageTaken (Unit.cpp:1127-1131): the HitInfo
		// absorb/resist bits — full when the pre-resist damage is wholly
		// absorbed/resisted, partial otherwise — computed here from the
		// CalcAbsorbResist entry damage, ahead of the damage log below.
		if absorbed > 0 {
			if preResistDmg-absorbed == 0 {
				hitInfo |= protocol.HitInfoFullAbsorb
			} else {
				hitInfo |= protocol.HitInfoPartialAbsorb
			}
		}
		if resisted > 0 {
			if preResistDmg-resisted == 0 {
				hitInfo |= protocol.HitInfoFullResist
			} else {
				hitInfo |= protocol.HitInfoPartialResist
			}
		}
	} else {
		damage = 0
	}
	// Unit::CalcAbsorbResist (Unit.cpp:1977-2060) split legs, then the
	// Unit::DealDamage 300 share leg (Unit.cpp:766-788) — the same order
	// as the player twin.
	if damage > 0 {
		damage = s.splitDamageToCaster(ctx, victimGUID, false, victimKey, motion.GUID, damage, uint32(schoolMask))
	}
	if damage > 0 && vehicle != nil {
		vehicle.splitShareDamagePct(ctx, victimGUID, false, victimKey, motion.GUID, damage, uint32(schoolMask))
	}
	// The log carries the post-split, pre-hook damage (C++ sends it before
	// DealDamage, Spell.cpp:2542); the hooks below may still adjust the
	// damage the proc event and strips see, like the pet branch.
	logDamage := damage
	// Spell::EffectHealthLeech basis (SpellEffects.cpp:1539-1540): the
	// damage actually lost — overkill excluded, post-absorb — captured
	// before the health mutation below.
	leechDealt := uint32(0)
	if !damageImmune {
		leechDealt = leechHealBasis(damage, leechBase, totalBase, victimHealth)
	}
	overkill := uint32(0)
	var killed bool
	var newHealth, maxHealth uint32
	var liveX, liveY, liveZ float32
	var liveFlags uint32
	var rageNext uint32
	var rageChanged bool
	var live *creatureMotion
	// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
	// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of the lock —
	// the actions take motionMu (smartDamagedPreLock).
	s.smartDamagedPreLock(ctx, s.findCreatureMotion(motion.Map, motion.InstanceID, victimGUID), motion, motion.GUID, victimGUID, damage)
	s.motionMu.Lock()
	if m := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, victimGUID); m != nil && m.Health > 0 {
		live = m
		if live.BossAI == nil {
			live.BossAI = getBossAIForCreature(live, live.ScriptName)
		}
		fireDealDamageAIHooks(ctx, s, live, motion, motion.GUID, victimGUID, &damage)
		maxHealth = live.MaxHealth
		if damage >= live.Health {
			overkill = damage - live.Health
			live.Health = 0
			live.DynamicFlags |= unitDynFlagLootable
			live.InCombat = false
			live.TargetGUID = 0
			live.Moving = false
			if live.ThreatMgr != nil {
				live.ThreatMgr.ClearThreat()
			}
			killed = true
		} else {
			live.Health -= damage
			if next, changed := s.addCreatureRageLocked(live, live.Level, damage+absorbed); changed {
				rageNext, rageChanged = next, true
			}
		}
		newHealth = live.Health
		liveX, liveY, liveZ = live.X, live.Y, live.Z
		liveFlags = live.DynamicFlags
	}
	s.motionMu.Unlock()
	if live == nil {
		return
	}
	// The inline twins log after the mutation; an immune hit sends no log
	// (Spell.cpp:2538 first arm).
	if !damageImmune {
		logPkt := buildSpellNonMeleeDamageLog(victimGUID, motion.GUID, spellID, logDamage, overkill, schoolMask, absorbed, resisted, hitInfo, blocked)
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
	}
	if killed {
		// Unit::DealDamage (Unit.cpp:738-748 + :882-889): the TAKE_DAMAGE
		// strip fires before the lethal check, like the pet branch.
		s.procCreatureLethalDamageAuras(victimKey, spellID, damage, maxHealth)
		s.stopCreatureMotionInInstance(motion.Map, motion.InstanceID, victimGUID, liveX, liveY, liveZ)
		s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, victimGUID, map[int]uint32{unitFieldHealth: 0, unitFieldDynamicFlags: liveFlags})
		s.broadcastThreatClearInInstance(motion.Map, motion.InstanceID, liveX, liveY, liveZ, victimGUID, live.PhaseMask)
		// Unit::Kill's death chain (Unit.cpp:11320 setDeathState
		// JUST_DIED, :11385-11391 KilledUnit/JustDied): the strip
		// precedes the hooks, so the taken-proc leg below evaluates
		// an empty set on lethal arms — matching C++ (DealDamage
		// calls Kill before ProcSkillsAndAuras) and the pet branch.
		// The channel-death-item leg rides ahead of the strip, as on
		// the boss_ai/pet no-funnel paths.
		// Unit::Kill's KILL/KILLED/DEATH proc legs (Unit.cpp:11257-11279)
		// fire before the strip, while the victim's auras are still
		// present — the boss_ai no-owner precedent: KILL on the
		// caster's auras, KILLED on the victim's, DEATH on the
		// victim's; the KILL/KILLED legs gate on the victim not
		// being a critter, DEATH is unconditional. The pet/totem-
		// owner arm (Unit.cpp:11257-11263) stays vacuous here, as
		// on the insta path (no Go owner-motion proc bearer).
		if live.CreatureType != creatureTypeCritter {
			s.fireCreatureMeleeAuraProcs(ctx, motion, victimGUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      motion.GUID,
			})
			s.fireCreatureMeleeAuraProcs(ctx, live, motion.GUID, procEventInfo{
				typeMask:       procFlagKilled,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      motion.GUID,
			})
		}
		s.fireCreatureMeleeAuraProcs(ctx, live, victimGUID, procEventInfo{
			typeMask:       procFlagDeath,
			spellTypeMask:  procSpellTypeMaskAll,
			spellPhaseMask: procSpellPhaseNone,
			hitMask:        procHitNone,
			actorGUID:      live.GUID,
		})
		s.auraMu.Lock()
		var deathAuras []*activeAura
		for _, aura := range s.activeCreatureAuras[victimKey] {
			deathAuras = append(deathAuras, aura)
		}
		s.auraMu.Unlock()
		s.grantChannelDeathItems(ctx, deathAuras, uint32(victimLevel), true, live.TapPlayerGUID, live.TapGroupID, live.CreatureType == creatureTypeCritter || live.IsTotem)
		s.clearCreatureAurasOnDeath(victimKey)
		s.removeThreatVictimFromAllLists(motion.Map, motion.InstanceID, victimGUID)
		// Unit::setDeathState (Unit.cpp:8901-8911) clears — the funnel leg,
		// fired here because this path skips onCreatureKilled.
		s.clearCreatureDeathState(live)
		// KilledUnit branch arm, plus the pet-arm double dispatch
		// for a player-owned caster (the session funnel's rule).
		if motion.OwnerGUID != 0 {
			s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(live))
		}
		s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(live))
		// SmartAI::KilledUnit (SmartAI.cpp:578-581): the same two arms
		// (Unit.cpp:11324-11335 pet arm + 11385-11387 branch arm).
		if motion.OwnerGUID != 0 {
			s.smartKilledUnit(ctx, motion, victimGUID)
		}
		s.smartKilledUnit(ctx, motion, victimGUID)
		// SmartAI::JustDied (SmartAI.cpp:570-575): ProcessEventsFor
		// (SMART_EVENT_DEATH, killer) — Unit::Kill's JustDied leg
		// (Unit.cpp:11389-11391, after the KilledUnit arm, before the
		// Eluna Died fire below). The dispatch no-ops for non-SmartAI
		// victims (smartStateFor returns nil).
		s.smartJustDied(ctx, live, motion.GUID)
		// Unit::Kill's SummonedCreatureDies leg (Unit.cpp:11393-11401):
		// right after ai->JustDied, a dead TempSummon notifies its
		// creature summoner's AI (SUMMONED_UNIT_DIES, 82); no-ops
		// unless the victim is a TempSummon.
		s.smartSummonedUnitDies(ctx, live)
		s.fireCreatureDiedByCreature(ctx, live, motion)
		if live.BossAI != nil {
			live.BossAI.OnDied(ctx, s, live)
		}
		// summons.DespawnAll rides the fireCreatureDiedByCreature
		// choke point above now.
		// CombatAI::JustDied (CombatAI.cpp:68-73): the AICOND_DIE
		// death cast at the caster killer — the funnel leg, fired
		// here because this path skips onCreatureKilled.
		s.fireCreatureDeathCast(ctx, live, motion.GUID)
		// GuardAI::JustDied (GuardAI.cpp:72-76): the zone-under-attack
		// leg, resolved through the caster motion's charmer/owner player.
		s.fireGuardDeathBroadcast(live, motion)
		// Unit::Kill loot leg (Unit.cpp:11169-11267): kill-time loot state
		// for this no-funnel chain - see recordCreatureKillLoot.
		s.recordCreatureKillLoot(live, motion)
		// Unit::Kill reward leg (Unit.cpp:11199-11267) — the funnel leg,
		// fired here because this path skips onCreatureKilled.
		s.grantCreatureKillReward(ctx, live, motion)
		// Unit::Kill dungeon instance-binding block (Unit.cpp:11404-11425) — the funnel leg,
		// fired here because this path skips onCreatureKilled.
		s.bindInstanceOnNoFunnelKill(ctx, live, motion)
		// Unit::Kill killing-blow achievement leg (Unit.cpp:11293-11297) — the funnel leg,
		// fired here because this path skips onCreatureKilled.
		s.creditNoFunnelKillingBlow(motion)
		// Unit::Kill battleground tail (Unit.cpp:11451+) - the funnel leg,
		// fired here because this path skips onCreatureKilled.
		s.handleNoFunnelBattlegroundKill(live, motion)
	} else {
		healthUpdate := map[int]uint32{unitFieldHealth: newHealth}
		if rageChanged {
			healthUpdate[unitFieldPower1+powerRage] = rageNext
		}
		s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, victimGUID, healthUpdate)
		// Unit::DealDamage (Unit.cpp:743-748 + 897-898): the TAKE_DAMAGE
		// and DIRECT_DAMAGE strips, like the pet branch.
		s.procCreatureDirectDamageAuras(victimKey, spellID, damage, maxHealth)
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586): the
	// victim-side taken proc half, with PROC_FLAG_TAKEN_DAMAGE ORed by
	// the non-immune damage arm (Spell.cpp:2545); the immune arm bypasses
	// the OR (Spell.cpp:2540-2546). On lethal arms the killed branch
	// above already stripped the victim's auras, so this leg evaluates
	// an empty set — matching C++ (DealDamage calls Kill before
	// ProcSkillsAndAuras) and the pet branch; the return trip's lethal
	// skip is the same strip, self-hit-specific there.
	// createProcHitMask (Unit.cpp:10227-10246): a fully absorbed,
	// fully resisted, or fully blocked hit carries no normal/critical
	// bit, a partial block adds the block bit, and an immune hit
	// carries the immune bit alone — the same helper the periodic
	// ticks and the player path already use.
	procHitMask := spellDamageProcHitMask(true, damageImmune, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, isCrit, absorbed, false)
	if fullBlock {
		procHitMask = (procHitMask & procHitFullResist) | procHitBlock | procHitFullBlock
		if absorbed > 0 {
			procHitMask |= procHitAbsorb
		}
	} else if blocked > 0 {
		procHitMask |= procHitBlock
	}
	if inlineSpellKnown && inlineSpell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
		typeMask := spellDamageTakenProcTypeMask(inlineSpell)
		if !damageImmune {
			typeMask |= procFlagTakenDamage
		}
		if typeMask != 0 {
			spellCopy := inlineSpell
			s.fireCreatureAuraProcLoop(ctx, live, motion.GUID, procEventInfo{
				typeMask:       typeMask,
				schoolMask:     uint32(schoolMask),
				spellTypeMask:  procSpellTypeDamage,
				spellPhaseMask: procSpellPhaseHit,
				hitMask:        procHitMask,
				triggered:      false,
				eventSpell:     &spellCopy,
				actorGUID:      motion.GUID,
				damage:         damage,
			})
		}
	}
	// Spell::TargetInfo::DoDamageAndTriggers AI legs (Spell.cpp:2609-2650)
	// in C++ order: stand-up, the victim-creature SpellHit hook
	// (2629-2638, the _spellHitTarget->ToCreature() gate), the
	// caster-side SpellHitTarget hook, then the per-hit trigger consumer
	// (Spell.cpp:2652).
	if inlineSpellKnown {
		if (!spellIsPositive(inlineSpell) || spellHasEffect(inlineSpell, spellEffectDispel)) && !s.creatureFriendlyToTarget(motion, victimGUID) {
			s.standCreatureMotionUp(live)
		}
		s.fireCreatureLuaEvent(ctx, live, scripting.CreatureEventOnHitBySpell, s.luaMotionCreature(motion), spellID)
		s.smartSpellHit(ctx, live, motion.GUID, spellID)
		s.fireCreatureSpellHitTarget(ctx, motion, victimGUID, spellID)
		s.fireCreatureHitTriggers(ctx, motion, inlineSpell, spellID, []uint64{victimGUID})
	}
	// Spell::EffectHealthLeech (SpellEffects.cpp:1513-1553) for the
	// creature caster, at the cast-completion position like the player
	// twin: the caster heals for the damage actually lost, through the
	// Done/Taken folds, HealAbsorb and the DealHeal hooks, then the
	// HealBySpell heal log from the caster's visibility set
	// (Unit.cpp:6569; its ModifyHealRecieved hook is dead in C++,
	// Unit.cpp:6565-6567, so no AutoBalance scale rides the heal).
	if inlineSpellKnown && spellHasEffect(inlineSpell, spellEffectHealthLeech) && leechDealt > 0 {
		leechIdx := -1
		for i := range inlineSpell.Effects {
			if inlineSpell.Effects[i].Effect == spellEffectHealthLeech {
				leechIdx = i
				break
			}
		}
		modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
		multiplier := calcValueMultiplier(inlineSpell, leechIdx, modOwner)
		if heal := effectValueMultiplied(leechDealt, multiplier); heal > 0 {
			heal = s.creatureLeechHealDoneLegs(ctx, motion, inlineSpell, heal)
			heal = creatureHealingTakenBonus(s, casterKey, motion.GUID, inlineSpell, true, heal, false)
			absorbed := s.creatureApplyHealAbsorb(casterKey, uint32(schoolMask), heal)
			netHeal := heal - absorbed
			fireDealHealAIHooks(ctx, s, motion, motion, motion.GUID, motion.GUID, &netHeal)
			overheal := uint32(0)
			alive := false
			s.motionMu.Lock()
			if liveCaster := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID); liveCaster != nil && liveCaster.Health > 0 {
				alive = true
				if liveCaster.MaxHealth > 0 && uint64(liveCaster.Health)+uint64(netHeal) > uint64(liveCaster.MaxHealth) {
					overheal = uint32(uint64(liveCaster.Health) + uint64(netHeal) - uint64(liveCaster.MaxHealth))
				}
				liveCaster.Health += netHeal
				if liveCaster.MaxHealth > 0 && liveCaster.Health > liveCaster.MaxHealth {
					liveCaster.Health = liveCaster.MaxHealth
				}
			}
			s.motionMu.Unlock()
			if alive {
				logPkt := buildSpellHealLog(motion.GUID, motion.GUID, spellID, netHeal, overheal, absorbed, false)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), logPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
			}
		}
	}
	// Creature::RemoveCorpse schedules the respawn for every death
	// (boss_ai.go precedent: the owner path gets it from
	// onCreatureKilled); placed ahead of the dead-leg stamp, so the
	// respawn legs run before the stamp like on that path.
	if killed && live != nil {
		respawnHealth := maxHealth
		if respawnHealth == 0 {
			respawnHealth = 1
		}
		if live.InstanceID == 0 {
			s.scheduleCreatureRespawn(ctx, uint32(victimGUID&0x00FFFFFF), respawnHealth, time.Now())
		} else {
			s.scheduleInstanceCreatureRespawn(ctx, combatTarget{GUID: victimGUID, Map: motion.Map, InstanceID: live.InstanceID, X: liveX, Y: liveY, Z: liveZ, Health: 0, MaxHealth: maxHealth, Level: victimLevel}, respawnHealth, time.Now())
		}
	}
	// TempSummon corpse/dead legs (TemporarySummon.cpp:66-170): this
	// creature-caster path runs no session death funnel, so a slain
	// temp summon would otherwise keep its first-observation stamp
	// as the only timer start (types 1/4 lingering to the prune).
	// Placed last, mirroring the onCreatureKilled tail stamp.
	if killed && live != nil {
		s.checkDeadTempSummon(ctx, live, time.Now())
	}
}

// serverInlineReflectVerdict mirrors the AddUnitTarget reflect arm
// (Spell.cpp:2152, 2173-2188; WorldObject::SpellHitResult, Object.cpp:2617-2666)
// for the inline AI victim-spell path (creaturemotion.go). The victim is always
// a player here, rolling the reflect arm via checkSpellReflection — C++ offers
// reflect to any Unit victim, not just players. The offer gate is m_canReflect
// (spellCanBeReflected) plus the !(IsPositive() && m_caster->IsFriendlyTo(target))
// carve-out (Spell.cpp:2152), resolved through the motion's faction
// (isFriendlyFaction) since the caster is a wild creature motion, not a session.
// The this == victim early-out (Object.cpp:2633) sits ahead of the canReflect arm,
// so a self-targeted inline cast never reflects. On success the second return is
// the return-trip ReflectResult (Spell.cpp:2178): the motion's own SpellHitResult
// with canReflect=false, which can only report IMMUNE — the immune arms precede
// the this == victim short-circuit (Object.cpp:2617-2633), the positive arm
// resolves to NONE, and the magic hit roll sits behind the short-circuit and
// never runs. A non-NONE status nulls the return trip (Spell.cpp:2350, 7740-7743):
// the GO packet still reports REFLECT with the status, but the motion takes nothing.
func (s *Server) serverInlineReflectVerdict(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, victim *playerPos) (bool, uint8) {
	if s == nil || motion == nil || victim == nil || victim.GUID == 0 || victim.GUID == motion.GUID {
		return false, protocol.SpellMissNone
	}
	if !spellCanBeReflected(spell) {
		return false, protocol.SpellMissNone
	}
	if spell.AttributesCu&spellAttr0CuNegativeMask == 0 && s.isFriendlyFaction(motion.Faction, *victim) {
		return false, protocol.SpellMissNone
	}
	if victim.Sess == nil || !victim.Sess.checkSpellReflection(spell) {
		return false, protocol.SpellMissNone
	}
	return true, s.serverCreatureReflectReturnStatus(ctx, motion, spell)
}

// serverCreatureReflectReturnStatus is the inline-path form of the ReflectResult
// computation (Spell.cpp:2178): unitCaster->SpellHitResult(unitCaster, spellInfo,
// false) — the motion's own hit result with canReflect=false. Only the immune arms
// can fire: IsImmunedToSpell (the template/effect/mechanic/school folds) and the
// damage-only IsImmunedToDamage arm (spellHasOnlyDamageEffects). The return-trip
// caster IS the motion, so the "target friendly to caster" term of the school fold
// (Unit.cpp:7909) is trivially true — threaded through an always-friendly
// callback, since the motion has no player session to stand in as caster.
func (s *Server) serverCreatureReflectReturnStatus(ctx context.Context, motion *creatureMotion, spell wotlk.Spell) uint8 {
	if s == nil || motion == nil {
		return protocol.SpellMissNone
	}
	key := creatureAuraKeyForMotion(motion)
	stats := s.creatureImmunityStats(ctx, motion)
	if creatureImmuneToSpell(s, key, spell, stats, s.isTotemGUID(motion.GUID), nil, true, motion.Faction, func(uint32) bool { return true }) {
		return protocol.SpellMissImmune
	}
	if spellHasOnlyDamageEffects(spell) && creatureImmuneToDamageSpell(s, key, spell, spell.SchoolMask) {
		return protocol.SpellMissImmune
	}
	return protocol.SpellMissNone
}

// serverCastCreatureReflectVerdict mirrors the AddUnitTarget reflect arm
// (Spell.cpp:2152, 2173-2188; WorldObject::SpellHitResult, Object.cpp:2617-2666)
// for castCreatureSpellInternal (boss_ai.go): the generic creature-cast
// path, whose victims can be players or creatures (combat picks, self
// buffs, spell_linked triggers) — C++ offers reflect to any Unit victim.
// Player victims roll via checkSpellReflection, creature victims via
// creatureCheckSpellReflection. The offer gate is spellCanBeReflected plus
// the !(IsPositive() && m_caster->IsFriendlyTo(target)) carve-out, resolved
// through creatureFriendlyToTarget on the motion's faction (charm sets it
// to the charmer's faction, Unit.cpp:11830). The this == victim early-out
// (Object.cpp:2633) sits ahead of the canReflect arm, so a self-targeted
// cast never reflects. The second return is the return-trip ReflectResult
// via serverCreatureReflectReturnStatus (IMMUNE arms only); it rides the GO
// packet's miss status — this path applies no damage legs, so there is no
// return-trip funnel to consume it.
// The evaded return reports a creature victim in evade mode:
// WorldObject::SpellHitResult (Object.cpp:2637-2639) returns
// SPELL_MISS_EVADE ahead of the reflect roll, so an evading creature
// never rolls (or consumes) its reflect aura.
func (s *Server) serverCastCreatureReflectVerdict(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) (reflected bool, evaded bool, status uint8) {
	if s == nil || m == nil || targetGUID == 0 || targetGUID == m.GUID {
		return false, false, protocol.SpellMissNone
	}
	if s.findSessionByGUID(targetGUID) == nil && s.isCreatureEvadingInInstance(m.Map, m.InstanceID, targetGUID) {
		return false, true, protocol.SpellMissNone
	}
	if !spellCanBeReflected(spell) {
		return false, false, protocol.SpellMissNone
	}
	if spell.AttributesCu&spellAttr0CuNegativeMask == 0 && s.creatureFriendlyToTarget(m, targetGUID) {
		return false, false, protocol.SpellMissNone
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil {
		if !ts.checkSpellReflection(spell) {
			return false, false, protocol.SpellMissNone
		}
	} else {
		if s.isCreatureEvadingInInstance(m.Map, m.InstanceID, targetGUID) {
			return false, true, protocol.SpellMissNone
		}
		var key creatureAuraKey
		if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
			key = creatureAuraKeyForMotion(tm)
		}
		if !s.creatureCheckSpellReflection(key, spell) {
			return false, false, protocol.SpellMissNone
		}
	}
	return true, false, s.serverCreatureReflectReturnStatus(ctx, m, spell)
}

// serverCreatureSpellImmuneVerdict mirrors the head of
// WorldObject::SpellHitResult (Object.cpp:2617-2627) for a creature caster:
// IsImmunedToSpell, then the damage-only IsImmunedToDamage arm for
// damage-only spells. It runs ahead of the evade and reflect arms, so an
// immune target never rolls (or consumes) a reflect aura, and ahead of the
// positive/self arms, so a self-cast on an immune caster still reports
// IMMUNE. Player victims use the session folds with a nil caster (the
// harmful gate already returns false for positive spells there, so the
// nil-caster school-fold term cannot misfire on friendly buffs);
// creature victims use the template folds with the motion's friendly
// verdict, which carries the positive-friendly school exemption exactly.
func (s *Server) serverCreatureSpellImmuneVerdict(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) bool {
	if s == nil || m == nil || targetGUID == 0 {
		return false
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil {
		// The caster is the live creature motion, so the friendly
		// verdict rides the creature-caster helper (Unit.cpp:7909):
		// a positive spell on a friendly target skips the school arm
		// while the ID/dispel/mechanic/all-effects arms still block.
		if ts.isImmuneToSpellCreatureCaster(spell, s.creatureFriendlyToTarget(m, targetGUID)) {
			return true
		}
		return spellHasOnlyDamageEffects(spell) && ts.isImmuneToDamageSpell(spell, spell.SchoolMask)
	}
	tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID)
	if tm == nil {
		return false
	}
	key := creatureAuraKeyForMotion(tm)
	stats := s.creatureImmunityStats(ctx, tm)
	if creatureImmuneToSpell(s, key, spell, stats, s.isTotemGUID(targetGUID), nil, true, tm.Faction, func(uint32) bool { return s.creatureFriendlyToTarget(m, targetGUID) }) {
		return true
	}
	return spellHasOnlyDamageEffects(spell) && creatureImmuneToDamageSpell(s, key, spell, spell.SchoolMask)
}

// serverSpellNonAttackableEvade mirrors the delayed-spell recheck in
// Spell::PreprocessSpellHit (Spell.cpp:2740-2741): a Speed > 0 spell whose
// non-self target carries UNIT_FLAG_NON_ATTACKABLE misses as EVADE, unless
// the target's charmer/owner is the caster. It runs only for targets that
// survived the AddUnitTarget verdicts (PreprocessTarget runs
// PreprocessSpellHit only on a non-null _spellHitTarget, Spell.cpp:2357),
// so callers gate on clean verdicts. Player targets resolve through the
// session — Go models no charmed-player charmer, so the flag alone decides
// once the self gate excludes the caster (the player-path precedent in
// revalidateDelayedHitTargets); creature targets resolve through the
// motion, CharmerGUID else OwnerGUID, empty when neither, which is not the
// caster for a non-self target. GO GUIDs and unresolvable targets never
// evade here.
func (s *Server) serverSpellNonAttackableEvade(mapID, instanceID uint32, casterGUID uint64, spell wotlk.Spell, targetGUID uint64) bool {
	if s == nil || spell.Speed <= 0 || targetGUID == 0 || targetGUID == casterGUID {
		return false
	}
	if uint16(targetGUID>>48) == 0xF110 {
		return false
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		return ts.player.UnitFlags&unitFlagNonAttackable != 0
	}
	tm := s.findCreatureMotion(mapID, instanceID, targetGUID)
	if tm == nil {
		return false
	}
	if tm.UnitFlags&unitFlagNonAttackable == 0 {
		return false
	}
	charmerOrOwner := tm.CharmerGUID
	if charmerOrOwner == 0 {
		charmerOrOwner = tm.OwnerGUID
	}
	return charmerOrOwner != casterGUID
}

// serverCreatureSpellMissVerdict rolls the MAGIC leg of
// WorldObject::SpellHitResult (Object.cpp:2617-2663) for a creature caster,
// dispatching MELEE/RANGED spells to serverCreatureMeleeMissVerdict (the
// Unit::MeleeSpellHitResult twin, Unit.cpp:2478-2619); NONE takes no table.
// The shared early-outs below are the IGNORE_HIT_RESULT, self-cast and
// positive-vs-non-hostile early-outs, then the MagicSpellHitResult table
// (Object.cpp:2534-2604): the level-diff base with the caster's aura-55
// sum (pet-verdict precedent) plus the victim 186/160 legs (the rating
// leg is TYPEID_PLAYER-gated in C++), the 178 debuff-resist arm and the
// 287 deflect arm. Callers run it after
// the immune/evade/reflect verdicts, matching C++ order inside
// SpellHitResult, so a reflected/evaded/immune target never rolls here.
// Deltas shared with the pet verdict: the mechanic-resist roll, the
// CU_BINARY average-resist arm and the trigger-caster level rule have no
// Go model. The dead-victim head
// gate (Object.cpp:2525-2526) applies to creature victims only — player
// victims are exempt in C++.
func (s *Server) serverCreatureSpellMissVerdict(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) uint8 {
	if s == nil || m == nil || targetGUID == 0 {
		return protocol.SpellMissNone
	}
	if targetGUID == m.GUID {
		return protocol.SpellMissNone
	}
	if spellIsPositive(spell) && s.creatureFriendlyToTarget(m, targetGUID) {
		return protocol.SpellMissNone
	}
	if spell.AttributesEx3&spellAttr3IgnoreHitResult != 0 {
		return protocol.SpellMissNone
	}
	if spell.DefenseType == spellDamageClassMelee || spell.DefenseType == spellDamageClassRanged {
		if m.BaseIsGameObject {
			return protocol.SpellMissNone
		}
		return s.serverCreatureMeleeMissVerdict(ctx, m, spell, targetGUID)
	}
	if spell.DefenseType != spellDamageClassMagic {
		return protocol.SpellMissNone
	}
	var victimLevel uint8
	isPlayerVictim := false
	var victimSess *session
	var victimMotion *creatureMotion
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		isPlayerVictim = true
		victimSess = ts
		victimLevel = ts.player.Level
	} else if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		victimMotion = tm
		if tm.Health == 0 {
			return protocol.SpellMissNone
		}
		victimLevel = uint8(maxUint32(tm.Level, 1))
	} else {
		return protocol.SpellMissNone
	}
	casterLevel := uint8(maxUint32(m.Level, 1))
	// WorldObject::MagicSpellHitResult (Object.cpp:2522-2523): a trigger
	// creature (flags_extra & CREATURE_FLAG_EXTRA_TRIGGER) rolls at
	// max(own level, spell level).
	if m.FlagsExtra&creatureFlagExtraTrigger != 0 && spell.SpellLevel > uint32(casterLevel) {
		casterLevel = uint8(spell.SpellLevel)
	}
	// Bot spell-hit arm (Object.cpp:2558-2559): HitChance -= miss*100,
	// i.e. += hit percent; hero-ex hit 100 never misses. The caster
	// SPELL_AURA_MOD_INCREASES_SPELL_PCT_TO_HIT (199) school-masked sum
	// (Object.cpp:2540-2541) rides bonusHit beside the aura-55 sum.
	var bonusHit float64
	if !m.BaseIsGameObject {
		bonusHit = float64(s.creatureAuraSpellHitSum(creatureAuraKeyForMotion(m))) + s.creatureBotHitChancePct(m)
		for _, amount := range s.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(m), spellAuraModIncreasesSpellPctToHit, uint32(spell.SchoolMask)) {
			bonusHit += float64(amount)
		}
	}
	if isPlayerVictim && victimSess != nil {
		bonusHit += float64(victimSess.playerAuraModifierByMiscMask(spellAuraModAttackerSpellHitChance, int32(spell.SchoolMask)))
		bonusHit -= spellRatingHitPct(float64(victimSess.player.CombatRatings[CombatRatingHitTakenSpell]), victimSess.player.Level)
		if isAreaEnemySpell(spell) {
			bonusHit -= float64(victimSess.totalAuraModifier(spellAuraModAoeAvoidance))
		}
	} else if victimMotion != nil {
		// WorldObject::MagicSpellHitResult (Object.cpp:2543-2549) runs the
		// victim 186/160 legs for any victim type; the victim-rating leg
		// is TYPEID_PLAYER-gated and stays player-only above.
		for _, amount := range s.creatureAuraTypeAmountsByMiscMask(creatureAuraKeyForMotion(victimMotion), spellAuraModAttackerSpellHitChance, uint32(spell.SchoolMask)) {
			bonusHit += float64(amount)
		}
		if isAreaEnemySpell(spell) {
			bonusHit -= float64(s.creatureAuraTypeSum(creatureAuraKeyForMotion(victimMotion), spellAuraModAoeAvoidance))
		}
	}
	baseHit := int32(magicSpellHitBase(casterLevel, victimLevel, isPlayerVictim))
	baseHit = s.spellModOwnerSessionForMotion(m).applySpellMod(spell, spellModResistMissChance, baseHit)
	if miss := magicSpellHitResultFromBase(float64(baseHit), bonusHit); miss != protocol.SpellMissNone {
		return miss
	}
	{
		var victimKey creatureAuraKey
		if victimMotion != nil {
			victimKey = creatureAuraKeyForMotion(victimMotion)
		}
		if chance := s.mechanicResistChanceForTarget(spell, isPlayerVictim, victimSess, victimKey); chance > 0 && rand.Float64()*100 < float64(chance) {
			return protocol.SpellMissResist
		}
	}
	if !spellIsPositive(spell) && spell.AttributesEx4&spellAttr4IgnoreResistances == 0 {
		hasAura := false
		for i := range spell.Effects {
			if spellEffectIsAuraEffect(spell.Effects[i]) {
				hasAura = true
				break
			}
		}
		if hasAura {
			var chance int32
			if isPlayerVictim && victimSess != nil {
				chance = victimSess.totalAuraModifierByMiscValue(spellAuraModDebuffResistance, int32(spell.DispelType))
			} else if victimMotion != nil {
				chance = s.creatureAuraTypeSumByMisc(creatureAuraKeyForMotion(victimMotion), spellAuraModDebuffResistance, int32(spell.DispelType))
			}
			if chance > 0 && rand.Float64()*100 < float64(chance) {
				return protocol.SpellMissResist
			}
		}
	}
	var deflectPct int32
	var inFront bool
	controlled := false
	if isPlayerVictim && victimSess != nil {
		controlled = victimIsControlled(s, true, victimSess, combatTarget{})
		deflectPct = victimSess.totalAuraModifier(spellAuraDeflectSpells)
		inFront = victimSess.hasAuraType(spellAuraIgnoreHitDirection) || hasInArc(victimSess.player.Orientation, victimSess.player.X, victimSess.player.Y, m.X, m.Y, math.Pi)
	} else if victimMotion != nil {
		controlled = victimIsControlled(s, false, nil, combatTarget{GUID: victimMotion.GUID, Map: victimMotion.Map, InstanceID: victimMotion.InstanceID, X: victimMotion.X, Y: victimMotion.Y, Orientation: victimMotion.Orientation})
		key := creatureAuraKeyForMotion(victimMotion)
		deflectPct = s.creatureAuraTypeSum(key, spellAuraDeflectSpells)
		inFront = hasInArc(victimMotion.Orientation, victimMotion.X, victimMotion.Y, m.X, m.Y, math.Pi)
		if !inFront {
			s.auraMu.Lock()
			for _, aura := range s.activeCreatureAuras[key] {
				if aura != nil && !aura.Stopped && aura.AuraType == spellAuraIgnoreHitDirection {
					inFront = true
					break
				}
			}
			s.auraMu.Unlock()
		}
	}
	if !controlled && inFront && deflectPct > 0 && rand.Float64()*100 < float64(deflectPct) {
		return protocol.SpellMissDeflect
	}
	return protocol.SpellMissNone
}

// serverCreatureMeleeMissVerdict rolls the MELEE/RANGED leg of
// WorldObject::SpellHitResult for a creature caster: Unit::MeleeSpellHitResult
// (Unit.cpp:2478-2619) with the session twin's construction
// (meleeSpellHitResult, spells.go) re-based on the creature motion —
// attacker level/position and creature aura sums instead of the session
// player's. Single roll MISS > RESIST > DEFLECT (ranged) /
// DODGE > PARRY > BLOCK (melee), in C++ order. Deltas vs C++: GetSpellModOwner resolves the owner player
// for a pet/totem caster (Object.cpp:2246), so the SPELLMOD_RESIST_MISS_CHANCE
// fold below runs for them; m_modMelee/RangedHitChance
// has no creature model; the ranged
// deflect leg uses the single cumulative roll, where the session ranged
// helper rolls separately. Callers run it after the immune/evade/reflect
// verdicts, matching C++ order inside SpellHitResult.
func (s *Server) serverCreatureMeleeMissVerdict(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) uint8 {
	if s == nil || m == nil || targetGUID == 0 {
		return protocol.SpellMissNone
	}
	if spell.AttributesEx3&spellAttr3IgnoreHitResult != 0 {
		return protocol.SpellMissNone
	}
	if targetGUID == m.GUID {
		return protocol.SpellMissNone
	}
	if spellIsPositive(spell) && s.creatureFriendlyToTarget(m, targetGUID) {
		return protocol.SpellMissNone
	}
	ranged := spell.DefenseType == spellDamageClassRanged
	var victimLevel uint8
	isPlayerVictim := false
	var victimSess *session
	var victimMotion *creatureMotion
	var victimX, victimY float32
	var victimOrientation float32
	var victimKey creatureAuraKey
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		isPlayerVictim = true
		victimSess = ts
		victimLevel = ts.player.Level
		victimX, victimY = ts.player.X, ts.player.Y
		victimOrientation = ts.player.Orientation
	} else if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		victimMotion = tm
		victimLevel = uint8(maxUint32(tm.Level, 1))
		victimX, victimY = tm.X, tm.Y
		victimOrientation = tm.Orientation
		victimKey = creatureAuraKeyForMotion(tm)
	} else {
		return protocol.SpellMissNone
	}
	if victimLevel == 0 {
		victimLevel = 1
	}
	casterLevel := uint8(maxUint32(m.Level, 1))
	leveldif := int32(victimLevel) - int32(casterLevel)
	skillDiff := leveldif * 5
	casterKey := creatureAuraKeyForMotion(m)
	var missChance int32
	if isPlayerVictim {
		// Unit::GetUnitMissChance (Unit.cpp:2762-2766): a player victim
		// adds GetMissPercentageFromDefense to the 5% base, same term
		// the white-swing path carries (combat.go).
		missChance = 500
		if victimSess != nil {
			missChance += victimSess.missPercentageFromDefenseBP()
		}
		if skillDiff > 0 {
			missChance += skillDiff * 4
		} else {
			missChance += skillDiff * 2
		}
	} else {
		// GetUnitMissChance's creature arm (Unit.cpp:2770-2771):
		// (defense - level*5)*0.04% for a bot victim
		// (GetCreatureDefense, Creature.cpp:3716).
		missChance = 500 + s.creatureDefenseMissBP(victimMotion)
		if skillDiff > 10 {
			missChance += 100 + (skillDiff-10)*40
		} else {
			missChance += skillDiff * 10
		}
		if victimLevel < 10 {
			missChance = int32(float64(missChance) * (float64(victimLevel) / 10.0))
		}
	}
	missChance -= s.creatureAuraTypeSum(casterKey, spellAuraModHitChance)*100 + s.creatureBotHitBonusBP(m)
	if isPlayerVictim && victimSess != nil {
		if ranged {
			missChance -= victimSess.totalAuraModifier(spellAuraModAttackerRangedHitChance) * 100
		} else {
			missChance -= victimSess.totalAuraModifier(spellAuraModAttackerMeleeHitChance) * 100
		}
	} else if !isPlayerVictim {
		if ranged {
			missChance -= s.creatureAuraTypeSum(victimKey, spellAuraModAttackerRangedHitChance) * 100
		} else {
			missChance -= s.creatureAuraTypeSum(victimKey, spellAuraModAttackerMeleeHitChance) * 100
		}
	}
	// Spellmod from SPELLMOD_RESIST_MISS_CHANCE (Unit.cpp:12440-12447):
	// GetSpellModOwner (Object.cpp:2246) returns the owner player for a
	// pet/totem caster, so the fold runs for them too — the old "nil for
	// a creature caster" note was wrong for pets and totems. Gated on
	// spellId like C++ and the session twin.
	if spell.ID != 0 {
		if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
			if folded := modOwner.applySpellModFloat(spell, spellModResistMissChance, 100.0); folded != 100.0 {
				missChance -= int32(math.Round((folded - 100.0) * 100))
			}
		}
	}
	if missChance < 0 {
		missChance = 0
	}
	roll := rand.Intn(10000)
	tmp := missChance
	if roll < int(tmp) {
		return protocol.SpellMissMiss
	}
	// Mechanic resist (Unit.cpp:2504-2507): victim->GetMechanicResistChance,
	// folded into the shared roll ahead of the IMPOSSIBLE early return.
	if resistChance := s.mechanicResistChanceForTarget(spell, isPlayerVictim, victimSess, victimKey); resistChance > 0 {
		tmp += resistChance * 100
		if roll < int(tmp) {
			return protocol.SpellMissResist
		}
	}
	if spell.Attributes&spellAttr0ImpossibleDodgeParryBlock != 0 {
		return protocol.SpellMissNone
	}
	canDodge := true
	canParry := true
	canBlock := spell.AttributesEx3&spellAttr3BlockableSpell != 0
	controlled := false
	noAvoid := false
	if isPlayerVictim && victimSess != nil {
		controlled = victimIsControlled(s, true, victimSess, combatTarget{})
		noAvoid = victimSess.isNonMeleeSpellCast() || controlled
	} else if victimMotion != nil {
		victimTarget := combatTarget{GUID: victimMotion.GUID, Map: victimMotion.Map, InstanceID: victimMotion.InstanceID, X: victimMotion.X, Y: victimMotion.Y, Orientation: victimMotion.Orientation}
		controlled = victimIsControlled(s, false, nil, victimTarget)
		noAvoid = time.Now().Before(victimMotion.CastingUntil) || controlled
	}
	if noAvoid {
		canDodge = false
		canParry = false
		canBlock = false
	}
	// Unit::GetUnitParryChance (Unit.cpp:2712-2716): a player victim
	// parries only with the learned skill (CanParry, set by
	// SPELL_EFFECT_PARRY) — without it neither the
	// PLAYER_PARRY_PERCENTAGE arm nor the skill arm fires. Level 0 is an
	// unloaded record and keeps the legacy allow.
	if isPlayerVictim && victimSess != nil && victimSess.player != nil &&
		victimSess.player.Level != 0 && !victimSess.player.CanParry {
		canParry = false
	}
	var victimDodgeBonusBP, victimParryBonusBP, victimBlockBonusBP int32
	if !isPlayerVictim && victimMotion != nil {
		if s.isTotemGUID(targetGUID) {
			canDodge = false
			canParry = false
			canBlock = false
		} else {
			victimDodgeBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModDodgePercent)*100 + s.creatureDodgeBonusBP(victimMotion)
			// Creature::CanDodge/CanParry npcbot gates
			// (Creature.cpp:3661/:3656, Unit.cpp:2678-2680, 2738-2740).
			if !s.creatureCanDodge(victimMotion) {
				canDodge = false
			}
			if victimMotion.FlagsExtra&0x00000004 == 0 && s.creatureCanParry(victimMotion) {
				victimParryBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModParryPercent)*100 + s.creatureParryBonusBP(victimMotion)
			} else {
				canParry = false
			}
			if victimMotion.FlagsExtra&0x00000010 == 0 {
				victimBlockBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModBlockPercent) * 100
				// GetUnitBlockChance's npcbot arm (Unit.cpp:2803-2804)
				// replaces the 5% base with the bot block stat (0 for
				// non-blocking classes, spellbreaker +90); aura 51 and
				// skill still add.
				victimBlockBonusBP += s.creatureBlockBonusBP(victimMotion)
			} else {
				canBlock = false
			}
		}
	}
	if ranged {
		canParry = false
		canDodge = false
		if !controlled {
			inFront := false
			if isPlayerVictim && victimSess != nil {
				inFront = victimSess.hasAuraType(spellAuraIgnoreHitDirection) || hasInArc(victimOrientation, victimX, victimY, m.X, m.Y, math.Pi)
			} else if victimMotion != nil {
				inFront = hasInArc(victimOrientation, victimX, victimY, m.X, m.Y, math.Pi)
				if !inFront {
					s.auraMu.Lock()
					for _, aura := range s.activeCreatureAuras[victimKey] {
						if aura != nil && !aura.Stopped && aura.AuraType == spellAuraIgnoreHitDirection {
							inFront = true
							break
						}
					}
					s.auraMu.Unlock()
				}
			}
			if inFront {
				var deflectBP int32
				if isPlayerVictim && victimSess != nil {
					deflectBP = victimSess.totalAuraModifier(spellAuraDeflectSpells) * 100
				} else if victimMotion != nil {
					deflectBP = s.creatureAuraTypeSum(victimKey, spellAuraDeflectSpells) * 100
				}
				tmp += deflectBP
				if roll < int(tmp) {
					return protocol.SpellMissDeflect
				}
			}
		}
		return protocol.SpellMissNone
	}
	attackerInFront := hasInArc(victimOrientation, victimX, victimY, m.X, m.Y, math.Pi)
	if !attackerInFront {
		ignoreHitDirection := false
		if isPlayerVictim && victimSess != nil {
			ignoreHitDirection = victimSess.hasAuraType(spellAuraIgnoreHitDirection)
		} else if victimMotion != nil {
			s.auraMu.Lock()
			for _, aura := range s.activeCreatureAuras[victimKey] {
				if aura != nil && !aura.Stopped && aura.AuraType == spellAuraIgnoreHitDirection {
					ignoreHitDirection = true
					break
				}
			}
			s.auraMu.Unlock()
		}
		if !ignoreHitDirection {
			canParry = false
			canBlock = false
			if isPlayerVictim {
				canDodge = false
			}
		} else if s.getSpellCustomAttr(spell.ID)&SpellCustomAttrReqCasterBehindTarget != 0 {
			canParry = false
		}
	}
	s.applyCreatureIgnoreCombatResultAuras(casterKey, spell, &canDodge, &canParry, &canBlock)
	expertiseBP := s.creatureExpertiseReductionBP(casterKey)
	if canDodge {
		var dodgeChance int32
		if isPlayerVictim && victimSess != nil && victimSess.player != nil {
			dodgeChance = int32(math.Round(float64(victimSess.player.DodgePercentage)*100)) + leveldif*20
		} else {
			dodgeChance = 500 + victimDodgeBonusBP + leveldif*50
		}
		dodgeChance -= expertiseBP
		dodgeChance += s.creatureDodgeReductionBP(casterKey) + s.creatureEnemyDodgeBP(casterKey)
		if dodgeChance < 0 {
			dodgeChance = 0
		}
		tmp += dodgeChance
		if roll < int(tmp) {
			return protocol.SpellMissDodge
		}
	}
	if canParry {
		var parryChance int32
		if isPlayerVictim && victimSess != nil && victimSess.player != nil {
			parryChance = int32(math.Round(float64(victimSess.player.ParryPercentage)*100)) + leveldif*20
		} else if skillDiff <= 10 {
			parryChance = 500 + victimParryBonusBP + skillDiff*10
		} else {
			parryChance = 500 + victimParryBonusBP + 100 + (skillDiff-10)*160
		}
		parryChance -= expertiseBP
		if parryChance < 0 {
			parryChance = 0
		}
		tmp += parryChance
		if roll < int(tmp) {
			return protocol.SpellMissParry
		}
	}
	if canBlock {
		var blockChance int32
		if isPlayerVictim && victimSess != nil && victimSess.player != nil && victimSess.player.CanBlock && victimSess.player.Block > 0 {
			blockChance = int32(math.Round(float64(victimSess.player.BlockPercentage)*100)) + skillDiff*4
		} else if !isPlayerVictim {
			blockChance = 500 + victimBlockBonusBP + skillDiff*10
		}
		tmp += blockChance
		if roll < int(tmp) {
			return protocol.SpellMissBlock
		}
	}
	return protocol.SpellMissNone
}

// applyCreatureIgnoreCombatResultAuras is the creature-attacker twin of
// session.applyIgnoreCombatResultAuras (Unit.cpp:2555-2576): the caster
// motion's SPELL_AURA_IGNORE_COMBAT_RESULT (202) effects whose spell
// affects this melee spell force the matching combat result off.
func (s *Server) applyCreatureIgnoreCombatResultAuras(casterKey creatureAuraKey, spell wotlk.Spell, canDodge, canParry, canBlock *bool) {
	if s == nil || casterKey.GUID == 0 || s.Data == nil {
		return
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[casterKey] {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			if aura.AuraType == spellAuraIgnoreCombatResult {
				switch aura.MiscValue {
				case meleeHitDodge:
					*canDodge = false
				case meleeHitBlock:
					*canBlock = false
				case meleeHitParry:
					*canParry = false
				}
			}
			continue
		}
		for index, effect := range auraSpell.Effects {
			if effect.Aura != spellAuraIgnoreCombatResult || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if !spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
				continue
			}
			switch effect.MiscValue {
			case meleeHitDodge:
				*canDodge = false
			case meleeHitBlock:
				*canBlock = false
			case meleeHitParry:
				*canParry = false
			}
		}
	}
}

// serverCreatureFullyEffectImmuneVerdict reports whether every effect of
// the spell is per-effect immune on the target, so the GO packet upgrades
// the otherwise-hitting target to SPELL_MISS_IMMUNE2 (Spell::AddUnitTarget
// strip, Spell.cpp:2108-2112; UpdateSpellCastDataTargets, Spell.cpp:4491-4492
// — the session path's spellTargetFullyEffectImmune /
// creatureTargetFullyEffectImmune arms, re-based on the creature caster).
// The caster is the live creature motion m, so the per-effect 267 arm
// reads casterLive true: a hostile creature caster's positive effects on
// a 267-carrying target immunize, as in C++ (Unit.cpp:7987); every other
// arm is caster-independent.
func (s *Server) serverCreatureFullyEffectImmuneVerdict(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) bool {
	if s == nil || m == nil || targetGUID == 0 {
		return false
	}
	friendly := s.creatureFriendlyToTarget(m, targetGUID)
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		anyEffect := false
		for i := range spell.Effects {
			if spell.Effects[i].Effect == 0 {
				continue
			}
			anyEffect = true
			if !ts.isImmunedToSpellEffectCreatureCaster(spell, i, friendly) {
				return false
			}
		}
		return anyEffect
	}
	tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID)
	if tm == nil {
		return false
	}
	key := creatureAuraKeyForMotion(tm)
	stats := s.creatureImmunityStats(ctx, tm)
	anyEffect := false
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 {
			continue
		}
		anyEffect = true
		if !creatureImmuneToSpellEffect(s, key, spell, i, stats, s.isTotemGUID(targetGUID), nil, true, friendly) {
			return false
		}
	}
	return anyEffect
}

// armCastCreatureReflectProcDelayed mirrors the ProcReflectDelayed arm
// (Spell.cpp:2181) for the castCreatureSpellInternal path: at
// outbound-missile arrival the reflector's taken-side auras proc with
// PROC_HIT_REFLECT. The delay is the missile TimeDelay (dist/speed*1000
// floored, min 5y, 0 for instant — Spell.cpp:2157-2171), measured from the
// motion to the reflector's combat position; the session resolves at fire
// time, the same shape as the inline-path and pet-path bridges. Creature
// reflectors have no Go event-list model, so the timer covers both arms:
// the taken-side proc loop (procCreatureReflectTakenAuraTriggers) and the
// charge arm (consumeCreatureReflectAuraCharge), matching C++ which
// schedules ProcReflectDelayed on the creature's own event list.
func (s *Server) armCastCreatureReflectProcDelayed(ctx context.Context, motion *creatureMotion, reflectorGUID uint64, spell wotlk.Spell) {
	if s == nil || motion == nil || reflectorGUID == 0 {
		return
	}
	delayMs := 0
	if spell.Speed > 0 {
		dist := 20.0
		if rs := s.findSessionByGUID(reflectorGUID); rs != nil && rs.player != nil {
			dx := float64(rs.player.X - motion.X)
			dy := float64(rs.player.Y - motion.Y)
			dz := float64(rs.player.Z - motion.Z)
			if d := pointDistance(math.Sqrt(dx*dx+dy*dy+dz*dz), float64(motion.CombatReach)); d > 5.0 {
				dist = d
			} else {
				dist = 5.0
			}
		} else if tm := s.findCreatureMotion(motion.Map, motion.InstanceID, reflectorGUID); tm != nil {
			dx := float64(tm.X - motion.X)
			dy := float64(tm.Y - motion.Y)
			dz := float64(tm.Z - motion.Z)
			if d := pointDistance(math.Sqrt(dx*dx+dy*dy+dz*dz), float64(motion.CombatReach)); d > 5.0 {
				dist = d
			} else {
				dist = 5.0
			}
		}
		delayMs = int(math.Floor(dist / float64(spell.Speed) * 1000.0))
	}
	attackerGUID := motion.GUID
	reflectCreatureKey := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: reflectorGUID}
	casterMap, casterInstance := motion.Map, motion.InstanceID
	time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
		if s == nil {
			return
		}
		// ProcReflectDelayed::Execute (Spell.cpp:2077-2078): the arrival
		// proc and the charge drop are skipped when the original caster
		// no longer resolves (ObjectAccessor::GetUnit null arm) —
		// despawned creatures leave the motion map.
		if s.findCreatureMotion(casterMap, casterInstance, attackerGUID) == nil {
			return
		}
		if rsess := s.findSessionByGUID(reflectorGUID); rsess != nil {
			rsess.procSpellReflectTakenAuraTriggers(context.Background(), attackerGUID, spell, false)
			// ProcReflectDelayed charge arm (Spell.cpp:2181).
			rsess.consumeReflectAuraCharge()
		} else {
			// Creature reflector: the taken-side proc loop runs for any
			// Unit reflector (ProcReflectDelayed::Execute, Spell.cpp:2076-2078),
			// then the same charge arm over activeCreatureAuras. Both arms
			// die with the reflector — the C++ event lives on its event
			// list, so a despawned reflector drops no charge.
			if rm := s.findCreatureMotion(reflectCreatureKey.Map, reflectCreatureKey.InstanceID, reflectorGUID); rm != nil {
				s.procCreatureReflectTakenAuraTriggers(context.Background(), rm, attackerGUID, spell, false)
				s.consumeCreatureReflectAuraCharge(reflectCreatureKey)
			}
		}
	})
}

// inlineReflectReflector carries the reflector-side legs of an inline
// reflect return trip: the stand-up target is the reflector, the damage log
// goes to the reflector's viewers, and a player reflector takes kill credit.
// A creature reflector stands via standCreatureMotionUp, its log fans out via
// the caster's visibility set (it has no session to write to, like the creature-victim
// twin), and it takes no kill credit (the creature-victim twin credits
// nobody either); the share leg runs through shareVehicle, which reads no
// session fields when victimIsPlayer is false.
type inlineReflectReflector struct {
	standUp      func()
	deliverLog   func(payload []byte)
	killCredit   func(ctx context.Context, target combatTarget)
	shareVehicle *session
}

// applyInlineReflectReturnTripCore runs the reflect return trip for the inline
// AI victim-spell path (Spell::PreprocessTarget, Spell.cpp:2350, and
// DoEffectOnLaunchTarget, Spell.cpp:7740-7743): with ReflectResult == NONE the
// reflected spell's effects land on the caster motion instead of the reflector.
// C++ deals the caster's own spell back through Unit::DealDamage; the Go twin
// reduces the motion's health under motionMu, broadcasts the new health, writes
// the return-trip damage log to the reflector, and runs the standard creature
// death chain on a lethal hit (the rage.go share-damage funnel shape). The
// return-trip damage is the already-computed hit damage — C++ recalculates it,
// but the inline path computes damage once per cast and the pet-path return trip
// reuses the same value. The wrappers delay missile-spell trips by 1.5x TimeDelay
// (Spell.cpp:2184); instant spells land synchronously (TimeDelay 0), and the
// pet-path bridge still lands synchronously (separate mechanism).
func (s *Server) applyInlineReflectReturnTripCore(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, damage, leechBase uint32, schoolMask uint8, reflector inlineReflectReflector) {
	if s == nil || motion == nil {
		return
	}
	// leechBase is the leech effect's share of the incoming base damage
	// (creatureSpellDamage); totalBase below is that base total, captured
	// before the pipeline mutates damage, so the heal basis below scales
	// the post-mitigation damage to the leech effect's own share.
	totalBase := damage
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2609-2617,
	// 2639-2650) on the return trip: the stand-up arm fires on
	// TargetInfo::unit — the reflector, not _spellHitTarget (the
	// caster) — so a non-positive (or dispel-effect) reflected hit
	// stands the reflector up; the friendly gate rides the path
	// (the tick only casts hostile AI spells at its attack
	// victim), as on the direct hit. The caster-side SpellHitTarget
	// Eluna hook fires with _spellHitTarget, the motion itself
	// (Spell.cpp:2631-2632), which fireCreatureSpellHitTarget
	// resolves through findCreatureMotion. Neither leg gates on
	// damage or on the caster surviving — C++ runs both after
	// DealDamage unconditionally (only MissCondition != EVADE and
	// a non-null _spellHitTarget gate them) — so the closure runs
	// on the lethal, immune and zero-damage paths too.
	standUpReflectorAndFireHook := func() {
		if reflector.standUp != nil {
			reflector.standUp()
		}
		if spell.ID != 0 {
			// The return trip's target-side leg (Spell.cpp:2629):
			// _spellHitTarget is the caster itself, so the caster's
			// own SPELLHIT event fires with the caster as invoker,
			// ahead of the caster-side SpellHitTarget leg below.
			s.smartSpellHit(ctx, motion, motion.GUID, spell.ID)
			s.fireCreatureSpellHitTarget(ctx, motion, motion.GUID, spell.ID)
		}
	}
	// Spell::EffectInstaKill (SpellEffects.cpp:274-296) on the return
	// trip: the reflected spell's effects land on the caster
	// (PreprocessTarget, Spell.cpp:2350; DoProcessTargetContainer runs
	// the effect dispatch ahead of DoDamageAndTriggers, Spell.cpp:3555-
	// 3566), so a reflected effect-1 spell kills the motion through the
	// shared creature-caster twin (boss_ai.go) instead of dealing it the
	// outbound fallback damage. Runs ahead of the damage pipeline below:
	// C++ kills through DealDamage NODAMAGE with no damage log, and a
	// lethal trip skips the proc/trigger legs that follow (the kill
	// strips the caster's auras first). A zero-damage trip with no
	// effect-1 still returns — the old damage==0 guard.
	if spell.ID != 0 && spellHasEffect(spell, spellEffectInstaKill) {
		s.creatureEffectInstaKill(ctx, motion, spell.ID, []uint64{motion.GUID}, nil, nil, nil, nil)
		if live := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID); live == nil || live.Health == 0 {
			return
		}
	} else if damage == 0 {
		// A zero-damage return trip still runs the full
		// DoDamageAndTriggers tail: C++ takes the !hasDamage &&
		// !hasHealing branch (Spell.cpp:2565-2575) and fires
		// NODAMAGE procs (PROC_SPELL_TYPE_NO_DMG_HEAL, no
		// PROC_FLAG_TAKEN_DAMAGE — the taken-damage flag is ORed
		// only by the damage arm), then the stand-up and hook legs
		// (neither gates on damage), then the trigger consumer.
		// Only the damage pipeline itself is skipped. This is the
		// reflected-non-damage-spell path: creatureSpellDamage
		// returns 0 for spells with no damage effect, so a
		// reflected debuff lands here, not in the pipeline.
		if spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
			typeMask := spellDamageProcTypeMask(spell) | spellDamageTakenProcTypeMask(spell)
			if typeMask != 0 {
				spellCopy := spell
				s.fireCreatureAuraProcLoop(ctx, motion, motion.GUID, procEventInfo{
					typeMask:       typeMask,
					schoolMask:     uint32(schoolMask),
					spellTypeMask:  procSpellTypeNoDmgHeal,
					spellPhaseMask: procSpellPhaseHit,
					hitMask:        procHitReflect,
					triggered:      false,
					eventSpell:     &spellCopy,
					actorGUID:      motion.GUID,
					damage:         0,
				})
			}
		}
		standUpReflectorAndFireHook()
		if spell.ID != 0 {
			s.fireCreatureHitTriggers(ctx, motion, spell, spell.ID, []uint64{motion.GUID})
		}
		return
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2527-2560): the
	// return trip is a full direct-damage hit on the caster itself — the
	// attacker (m_originalCaster) and the victim (the retargeted
	// _spellHitTarget, Spell.cpp:2350) are both the motion, so the
	// CalculateSpellDamageTaken pipeline runs on the motion's own
	// legs, in the pet-path creature-victim order (pet_combat.go):
	// taken multiplier, armor, crit, block, resilience, AutoBalance, then
	// the CalcAbsorbResist tail (resist, absorb). The old code dealt
	// the raw base damage with zero absorbed/resisted in the log.
	motionKey := creatureAuraKeyForMotion(motion)
	// Unit::CalculateAOEAvoidance (Unit.cpp:12397-12404) via
	// Spell::DoEffectOnLaunchTarget (Spell.cpp:7759): the reflected
	// area spell's launch target is the caster itself, so its own
	// 229/310 products scale the return-trip damage (original caster
	// is the motion, a creature GUID).
	if damage > 0 && spell.ID != 0 && spellHasAreaDamageEffect(spell) && spell.AttributesEx4&spellAttr4FixedDamage == 0 {
		damage = calculateAOEAvoidance(damage, creatureAuraModifiersByMiscMask(s, motionKey, spellAuraModAoeDamageAvoidance, uint32(schoolMask)), creatureAuraModifiersByMiscMask(s, motionKey, spellAuraModCreatureAoeDamageAvoidance, uint32(schoolMask)), motion.GUID)
	}
	stats := s.loadCreatureStats(ctx, motion.Entry)
	// DoDamageAndTriggers' first arm (Spell.cpp:2538-2546): a
	// damage-immune victim takes nothing and sends no log. The
	// spell-immune trips never reach here — a non-NONE ReflectResult
	// already nulled them in the verdict — so this only catches the
	// mixed-effect damage-immune edge. An immune trip still runs the
	// proc loop below, like C++'s trigger block on the zeroed hit.
	damageImmune := creatureImmuneToDamageSpell(s, motionKey, spell, uint32(schoolMask))
	var absorbed, resisted, blocked uint32
	isCrit := false
	hitInfo := uint32(0)
	if !damageImmune {
		if spell.ID != 0 {
			damage = creatureSpellDamageBonusTakenEx(s, damage, spell, uint32(schoolMask), motionKey, motion.GUID, casterIgnoreResistAmounts(s, motion.Map, motion.InstanceID, motion.GUID, uint32(schoolMask)), 1.0, 0)
		}
		isHybrid := schoolMask&spellSchoolMaskNormal != 0 && schoolMask&0x7E != 0
		if damage > 0 && schoolMask&spellSchoolMaskNormal != 0 && !isHybrid &&
			(spell.ID == 0 || spell.Attributes&spellAttr0CUIgnoreArmor == 0) {
			armor := s.creatureIgnoreTargetResistArmorForSpell(motionKey, s.liveCreatureArmor(motionKey, motion, float64(stats.Armor)), spell, spell.ID != 0)
			damage = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), uint8(maxUint32(motion.Level, 1)), uint8(motion.Level), damage)
		}
		// NpcBot spell multiplier (Unit.cpp:1014-1022, 1088-1095):
		// IsNPCBotOrPet caster, post-armor, pre-crit, FIXED-gated.
		if damage > 0 && spell.ID != 0 && spell.AttributesEx4&spellAttr4FixedDamage == 0 {
			damage = s.applyBotDamageMultiplier(motion.FlagsExtra, uint32(schoolMask), damage)
		}
		// Unit::SpellCritChanceDone (Unit.cpp:7167-7212) / DoEffectOnLaunchTarget
		// (Spell.cpp:7782-7790): the return trip rolls crit fresh per TargetInfo,
		// unit == m_originalCaster == the motion, so a wild motion rolls none
		// and only a non-null GetSpellModOwner (a player-owned motion) rolls,
		// mirroring the creature-victim twin. Sits post-armor, pre-block,
		// like the DmgClass switch (Unit.cpp:1023-1040).
		if damage > 0 && spell.ID != 0 && spell.AttributesEx4&spellAttr4FixedDamage == 0 {
			// Done chance zero without a mod owner; taken fold runs
			// unconditionally (Spell.cpp:7782-7790).
			owner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
			chance := 0.0
			if owner != nil {
				chance = s.creatureSpellCritChanceDone(motionKey, motion.FlagsExtra&0x20000 != 0, schoolMask, spell, true, owner)
			}
			chance = s.creatureSpellCritChanceTaken(chance, nil, motionKey, false, motion.GUID, motion.Level, uint32(maxUint32(motion.Level, 1)), schoolMask, spell, s.creatureCasterCanApplyResilience(motion))
			isCrit = chance > 0 && rand.Float64() < chance
			if isCrit {
				var mask uint32
				if reflector.shareVehicle != nil {
					mask, _ = reflector.shareVehicle.targetCreatureTypeMask(ctx, motion.GUID)
				}
				if spell.DefenseType == spellDamageClassMagic {
					damage = s.creatureSpellCriticalDamageBonus(motionKey, uint32(schoolMask), damage, mask, spell, owner)
				} else {
					damage = s.creatureSpellWeaponCritDamageBonus(motionKey, motionKey, nil, false, uint32(schoolMask), damage, spell, mask, owner)
				}
				hitInfo = 0x02
			}
		}
		if damage > 0 && spell.ID != 0 {
			// Position.cpp:122-124: a unit is always in its own arc,
			// so the self-attacker sits in front by definition; the
			// helper's arc test cannot express identity, hence the
			// one-yard facing offset on the attacker position.
			victimTarget := combatTarget{
				GUID:        motion.GUID,
				Map:         motion.Map,
				InstanceID:  motion.InstanceID,
				X:           motion.X,
				Y:           motion.Y,
				Orientation: motion.Orientation,
				Level:       uint8(motion.Level),
			}
			attackerX := motion.X + float32(math.Cos(float64(motion.Orientation)))
			attackerY := motion.Y + float32(math.Sin(float64(motion.Orientation)))
			if b, ok := s.spellTakenBlockAmountFrom(victimTarget, false, nil, spell, damage, uint8(maxUint32(motion.Level, 1)), attackerX, attackerY); ok {
				blocked = b
				damage -= b
			}
		}
		if damage > 0 {
			resilCR := uint8(CombatRatingCritTakenSpell)
			if spell.ID != 0 && spell.DefenseType != spellDamageClassMagic {
				if spellWeaponAttackType(spell) == protocol.RangedAttack {
					resilCR = CombatRatingCritTakenRanged
				} else {
					resilCR = CombatRatingCritTakenMelee
				}
			}
			if s.creatureVictimTakesResilience(motion) && s.creatureCasterCanApplyResilience(motion) {
				if ownerSess := s.ownerPlayerSessionOfMotion(motion); ownerSess != nil {
					ownerSess.applyResilienceToDamage(true, &damage, isCrit, resilCR)
				}
			}
		}
		damage = s.autoBalanceModifyDealDamageOnMap(motion, motion.Map, damage)
		preResistDmg := damage
		if damage > 0 && schoolMask > 1 {
			mask123 := uint32(schoolMask)
			if mask123&0x7E != 0 {
				mask123 &^= 1
			}
			var targetResistMod int32
			for _, amount := range s.creatureAuraTypeAmountsByMiscMask(motionKey, spellAuraModTargetResistance, mask123) {
				targetResistMod += amount
			}
			hybridArmorReduced := uint32(0)
			if isHybrid {
				armor := s.creatureIgnoreTargetResistArmorForSpell(motionKey, s.liveCreatureArmor(motionKey, motion, float64(stats.Armor)), spell, spell.ID != 0)
				hybridArmorReduced = calcArmorReducedDamage(s.creatureBotArmorAfterPen(motion, armor), uint8(maxUint32(motion.Level, 1)), uint8(motion.Level), damage)
			}
			resistances := s.petFoldedResistances(motionKey, stats.Resistances)
			resisted, damage = calcMagicSpellResistance(damage, schoolMask, resistances, uint8(maxUint32(motion.Level, 1)), uint8(motion.Level), true, false, s.creatureIgnoreResistPctForSpell(motionKey, spell, spell.ID != 0, uint32(schoolMask)), spellResistInput{
				ignoreResistances:  spell.ID != 0 && spell.AttributesEx4&spellAttr4IgnoreResistances != 0,
				binary:             spell.ID != 0 && spell.AttributesCu&spellAttr0CuBinarySpell != 0,
				hybrid:             isHybrid,
				hybridArmorReduced: hybridArmorReduced,
				targetResistMod:    targetResistMod,
				victimResistBonus:  s.creatureResistanceBonus(motion),
			}, s.creatureSpellPenetration(motion))
		}
		if damage > 0 {
			bypass := absorbIgnoreBypass(preResistDmg, s.creatureAbsorbIgnorePctForSpell(motionKey, uint32(schoolMask), spell.ID))
			pool := damage
			if bypass > pool {
				pool = 0
			} else {
				pool -= bypass
			}
			absorbed, damage = s.applyCreatureAbsorptionShields(motionKey, pool, schoolMask)
			damage += bypass
		}
		// CalcAbsorbResist's split legs are vacuous here: the split
		// helper early-returns when victim == attacker, and both are
		// the motion. The 300 share leg is not: it runs on the
		// post-absorb damage via the reflector's share vehicle
		// (victimIsPlayer=false, so no session fields are
		// read), mirroring the inline direct-hit order (share ahead
		// of the health mutation).
		if damage > 0 && reflector.shareVehicle != nil {
			reflector.shareVehicle.splitShareDamagePct(ctx, motion.GUID, false, motionKey, motion.GUID, damage, uint32(schoolMask))
		}
	} else {
		damage = 0
	}
	// Spell::EffectHealthLeech (SpellEffects.cpp:1513-1553) on the
	// return trip: the leech effect runs in the effect dispatch
	// (DoTargetSpellHit), ahead of DoDamageAndTriggers, so the
	// caster heals for the damage it is about to take — before the
	// health mutation below, not after it as a tail. That order is
	// observable here because caster == victim: a leech heal can
	// keep a would-be-lethal trip non-lethal, and the MaxHealth cap
	// applies to the pre-damage health. The basis mirrors the
	// direct hit: the post-pipeline damage actually lost (overkill
	// excluded, post-absorb), so an immune trip (damage zeroed
	// above) heals nothing. Folds match the direct-hit leech block
	// (CalcValueMultiplier, Done pct, Taken bonus, HealAbsorb,
	// DealHeal AI hooks), then the HealBySpell heal log from the
	// caster's visibility set (Unit.cpp:6569; its ModifyHealRecieved
	// hook is dead in C++, Unit.cpp:6565-6567, so no AutoBalance
	// scale rides the heal).
	if spell.ID != 0 && spellHasEffect(spell, spellEffectHealthLeech) && damage > 0 {
		leechIdx := -1
		for i := range spell.Effects {
			if spell.Effects[i].Effect == spellEffectHealthLeech {
				leechIdx = i
				break
			}
		}
		leechDealt := leechHealBasis(damage, leechBase, totalBase, motion.Health)
		if leechDealt > 0 {
			modOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
			multiplier := calcValueMultiplier(spell, leechIdx, modOwner)
			if heal := effectValueMultiplied(leechDealt, multiplier); heal > 0 {
				heal = s.creatureLeechHealDoneLegs(ctx, motion, spell, heal)
				heal = creatureHealingTakenBonus(s, creatureAuraKeyForMotion(motion), motion.GUID, spell, true, heal, false)
				absorbed := s.creatureApplyHealAbsorb(creatureAuraKeyForMotion(motion), uint32(schoolMask), heal)
				netHeal := heal - absorbed
				fireDealHealAIHooks(ctx, s, motion, motion, motion.GUID, motion.GUID, &netHeal)
				overheal := uint32(0)
				alive := false
				s.motionMu.Lock()
				if live := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID); live != nil && live.Health > 0 {
					alive = true
					if live.MaxHealth > 0 && uint64(live.Health)+uint64(netHeal) > uint64(live.MaxHealth) {
						overheal = uint32(uint64(live.Health) + uint64(netHeal) - uint64(live.MaxHealth))
					}
					live.Health += netHeal
					if live.MaxHealth > 0 && live.Health > live.MaxHealth {
						live.Health = live.MaxHealth
					}
				}
				s.motionMu.Unlock()
				if alive {
					logPkt := buildSpellHealLog(motion.GUID, motion.GUID, spell.ID, netHeal, overheal, absorbed, false)
					s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLHEALLOG), logPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				}
			}
		}
	}
	s.motionMu.Lock()
	live := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID)
	if live == nil || live.Health == 0 {
		s.motionMu.Unlock()
		return
	}
	healthBefore := live.Health
	killed := damage >= live.Health
	if killed {
		live.Health = 0
		live.DynamicFlags |= unitDynFlagLootable
		live.InCombat = false
		live.TargetGUID = 0
		live.Moving = false
		if live.ThreatMgr != nil {
			live.ThreatMgr.ClearThreat()
		}
		if live.BossAI == nil {
			live.BossAI = getBossAIForCreature(live, live.ScriptName)
		}
	} else {
		live.Health -= damage
	}
	mapID, instanceID, guid := live.Map, live.InstanceID, live.GUID
	x, y, z := live.X, live.Y, live.Z
	newHealth := live.Health
	s.motionMu.Unlock()
	overkill := uint32(0)
	if killed {
		overkill = damage - healthBefore
	}
	if !damageImmune {
		logPacket := buildSpellNonMeleeDamageLog(guid, guid, spell.ID, damage, overkill, schoolMask, absorbed, resisted, hitInfo, blocked)
		if reflector.deliverLog != nil {
			reflector.deliverLog(logPacket)
		}
	}
	if killed {
		s.stopCreatureMotionInInstance(mapID, instanceID, guid, x, y, z)
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{
			unitFieldHealth:       0,
			unitFieldDynamicFlags: unitDynFlagLootable,
		})
		s.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, guid, live.PhaseMask)
		// Unit::Kill death chain for the self-trip, gated on
		// killCredit == nil like the stamp below: a credited trip
		// already runs the full chain via the session funnel, and
		// the strip here is what the lethal taken-proc skip above
		// assumes (C++ strips the caster's auras in Unit::Kill before
		// DoDamageAndTriggers runs).
		if reflector.killCredit == nil {
			// Unit::Kill's KILL/KILLED/DEATH proc legs (Unit.cpp:11257-11279)
			// fire before the strip, while the caster's auras are still
			// present — the boss_ai no-owner precedent, with attacker
			// and victim both the caster here: KILL on the caster's
			// auras, KILLED on the caster's, DEATH on the caster's;
			// the KILL/KILLED legs gate on the victim not being a
			// critter, DEATH is unconditional. The pet/totem-owner
			// arm (Unit.cpp:11257-11263) stays vacuous here, as on
			// the insta path.
			if live.CreatureType != creatureTypeCritter {
				s.fireCreatureMeleeAuraProcs(ctx, motion, guid, procEventInfo{
					typeMask:       procFlagKill,
					spellTypeMask:  procSpellTypeMaskAll,
					spellPhaseMask: procSpellPhaseNone,
					hitMask:        procHitNone,
					actorGUID:      motion.GUID,
				})
				s.fireCreatureMeleeAuraProcs(ctx, live, motion.GUID, procEventInfo{
					typeMask:       procFlagKilled,
					spellTypeMask:  procSpellTypeMaskAll,
					spellPhaseMask: procSpellPhaseNone,
					hitMask:        procHitNone,
					actorGUID:      live.GUID,
				})
			}
			s.fireCreatureMeleeAuraProcs(ctx, live, guid, procEventInfo{
				typeMask:       procFlagDeath,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      live.GUID,
			})
			s.auraMu.Lock()
			var deathAuras []*activeAura
			for _, aura := range s.activeCreatureAuras[motionKey] {
				deathAuras = append(deathAuras, aura)
			}
			s.auraMu.Unlock()
			s.grantChannelDeathItems(ctx, deathAuras, motion.Level, true, live.TapPlayerGUID, live.TapGroupID, motion.CreatureType == creatureTypeCritter || motion.IsTotem)
			s.clearCreatureAurasOnDeath(motionKey)
			s.removeThreatVictimFromAllLists(mapID, instanceID, guid)
			// Unit::setDeathState (Unit.cpp:8901-8911) clears — the funnel leg,
			// fired here because the uncredited trip skips onCreatureKilled.
			s.clearCreatureDeathState(live)
			if motion.OwnerGUID != 0 {
				s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(live))
			}
			s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(live))
			// SmartAI::KilledUnit (SmartAI.cpp:578-581): the same two arms
			// (Unit.cpp:11324-11335 pet arm + 11385-11387 branch arm).
			if motion.OwnerGUID != 0 {
				s.smartKilledUnit(ctx, motion, guid)
			}
			s.smartKilledUnit(ctx, motion, guid)
			// SmartAI::JustDied (SmartAI.cpp:570-575): ProcessEventsFor
			// (SMART_EVENT_DEATH, killer) — Unit::Kill's JustDied leg
			// (Unit.cpp:11389-11391, after the KilledUnit arm, before the
			// Eluna Died fire below). The dispatch no-ops for non-SmartAI
			// victims (smartStateFor returns nil).
			s.smartJustDied(ctx, live, motion.GUID)
			// Unit::Kill's SummonedCreatureDies leg (Unit.cpp:11393-11401):
			// right after ai->JustDied, a dead TempSummon notifies its
			// creature summoner's AI (SUMMONED_UNIT_DIES, 82); no-ops
			// unless the victim is a TempSummon.
			s.smartSummonedUnitDies(ctx, live)
			s.fireCreatureDiedByCreature(ctx, live, motion)
			if live.BossAI != nil {
				live.BossAI.OnDied(ctx, s, live)
			}
			// summons.DespawnAll rides the fireCreatureDiedByCreature
			// choke point above now.
			// CombatAI::JustDied (CombatAI.cpp:68-73): the AICOND_DIE
			// death cast — the killer attribution follows this path's
			// event-4 killer (the motion itself on the self-trip; the
			// reflector GUID is not plumbed into the trip core).
			s.fireCreatureDeathCast(ctx, live, motion.GUID)
			// GuardAI::JustDied (GuardAI.cpp:72-76): the zone-under-attack
			// leg — the killer here is the motion itself, so a
			// player-owned reflector-victim resolves via its owner.
			s.fireGuardDeathBroadcast(live, motion)
			// Unit::Kill loot leg (Unit.cpp:11169-11267): kill-time loot state
			// for this no-funnel chain - see recordCreatureKillLoot.
			s.recordCreatureKillLoot(live, motion)
			// Unit::Kill reward leg (Unit.cpp:11199-11267) — the funnel leg,
			// fired here because the uncredited trip skips onCreatureKilled.
			s.grantCreatureKillReward(ctx, live, motion)
			// Unit::Kill dungeon instance-binding block (Unit.cpp:11404-11425) — the funnel leg,
			// fired here because this path skips onCreatureKilled.
			s.bindInstanceOnNoFunnelKill(ctx, live, motion)
			// Unit::Kill killing-blow achievement leg (Unit.cpp:11293-11297) — the funnel leg,
			// fired here because the uncredited trip skips onCreatureKilled.
			s.creditNoFunnelKillingBlow(motion)
			// Unit::Kill battleground tail (Unit.cpp:11451+) - the funnel leg,
			// fired here because the uncredited trip skips onCreatureKilled.
			s.handleNoFunnelBattlegroundKill(live, motion)
		}
		if reflector.killCredit != nil {
			reflector.killCredit(ctx, combatTarget{GUID: guid, Map: mapID, InstanceID: instanceID})
		}
		// Lethal trips still run the stand-up and hook legs: the
		// stand-up target is the reflector (alive), and the hook
		// has no caster-alive gate in C++ (Spell.cpp:2631-2632).
		standUpReflectorAndFireHook()
		// Creature::RemoveCorpse schedules the respawn for every death
		// (boss_ai.go precedent); gated on killCredit == nil like the
		// stamp — a credited trip already respawns via the funnel.
		if reflector.killCredit == nil {
			respawnHealth := live.MaxHealth
			if respawnHealth == 0 {
				respawnHealth = 1
			}
			if instanceID == 0 {
				s.scheduleCreatureRespawn(ctx, uint32(guid&0x00FFFFFF), respawnHealth, time.Now())
			} else {
				s.scheduleInstanceCreatureRespawn(ctx, combatTarget{GUID: guid, Map: mapID, InstanceID: instanceID, X: x, Y: y, Z: z, Health: 0, MaxHealth: live.MaxHealth, Level: uint8(live.Level)}, respawnHealth, time.Now())
			}
		}
		// TempSummon corpse/dead legs: a creature reflector credits no
		// player, so no session funnel stamps the caster's own death
		// (player reflectors already stamp via the killCredit funnel).
		// Placed last, after the stand-up/hook legs.
		if reflector.killCredit == nil {
			s.checkDeadTempSummon(ctx, motion, time.Now())
		}
		return
	}
	if !damageImmune {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldHealth: newHealth})
	}
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2581-2586): the
	// return trip's _spellHitTarget is the caster itself (Spell.cpp:2350),
	// so Unit::ProcSkillsAndAuras(caster, caster, procAttacker, procVictim,
	// PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT, ...) evaluates the
	// motion's own auras with the done-side prefill (the
	// prepareDataForTriggerSystem fill, spellDamageProcTypeMask), the
	// taken-side prefill (spellDamageTakenProcTypeMask) plus
	// PROC_FLAG_TAKEN_DAMAGE ORed by the damage arm (Spell.cpp:2545) —
	// the parked done-side self-proc leg. The canEffectTrigger gate
	// (Spell.cpp:2440) drops out here: the attr3 arm is checked inline
	// (the creature loop has no attr3 gate), CanExecuteTriggersOnHit
	// folds into the path's non-zero-effect model, and the motion has no
	// procDeep model (standing limitation, same as the _cast leg). The
	// loop fires once with the combined mask — C++ runs the done and
	// taken calls separately, so an aura carrying both done AND taken
	// flags could proc twice there and procs once here; no DBC aura
	// carries both for one spell today. Lethal trips skip this: C++
	// strips the caster's auras in Unit::Kill before DoDamageAndTriggers
	// runs, so the event evaluates an empty set (net no-op); the
	// KILL/KILLED/DEATH legs (Unit.cpp:11283-11290) are a standing gap —
	// no creature death path in Go fires them.
	// createProcHitMask (Unit.cpp:10179-10247) on the return trip: the
	// TargetInfo's MissCondition stays SPELL_MISS_REFLECT into
	// DoDamageAndTriggers (Spell.cpp:2544), so the switch returns
	// PROC_HIT_REFLECT alone — no normal/critical bit even when the
	// trip crit, and no absorb/block/full-resist bit either. The
	// damage arm's immunity check instead ASSIGNS PROC_HIT_IMMUNE
	// (Spell.cpp:2540-2546), and immune trips reach this loop, so
	// they carry IMMUNE; the TAKEN_DAMAGE flag is ORed only by the
	// non-immune else arm (Spell.cpp:2545), so immune trips drop it
	// (the player taken loop already models this, procs.go).
	procHitMask := procHitReflect
	if damageImmune {
		procHitMask = procHitImmune
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc == 0 {
		typeMask := spellDamageProcTypeMask(spell) | spellDamageTakenProcTypeMask(spell)
		if !damageImmune {
			typeMask |= procFlagTakenDamage
		}
		if typeMask != 0 {
			spellCopy := spell
			s.fireCreatureAuraProcLoop(ctx, live, guid, procEventInfo{
				typeMask:       typeMask,
				schoolMask:     uint32(schoolMask),
				spellTypeMask:  procSpellTypeDamage,
				spellPhaseMask: procSpellPhaseHit,
				hitMask:        procHitMask,
				triggered:      false,
				eventSpell:     &spellCopy,
				actorGUID:      guid,
				damage:         damage,
			})
		}
	}
	// C++ order (Spell.cpp:2609 precedes 2639 precedes 2652): the
	// stand-up and hook legs run between the proc loop above and
	// the trigger consumer below.
	standUpReflectorAndFireHook()
	// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2652): the
	// return trip's _spellHitTarget is the caster itself (Spell.cpp:2350),
	// so the per-hit trigger consumer runs on the motion, like the
	// castCreatureSpellInternal retarget (boss_ai.go) and unlike the old
	// return trip, which ran the proc loop but no trigger consumer — a
	// reflected hit fired no ADD_TARGET_TRIGGER or spell_linked type-1
	// row. Lethal trips never reach here (the kill branch above returns),
	// and a nulled trip never reaches this function (the verdict gate).
	if spell.ID != 0 {
		s.fireCreatureHitTriggers(ctx, motion, spell, spell.ID, []uint64{motion.GUID})
	}
}

// inlineReflectReturnDelayMs mirrors the AddUnitTarget reflect leg
// (Spell.cpp:2157-2171, 2183-2184): the outbound TimeDelay is the floor of
// distance / spell speed in milliseconds (5-yard minimum, 0 for instant
// spells), and the return trip adds half again.
func inlineReflectReturnDelayMs(motion *creatureMotion, rx, ry, rz float32, spell wotlk.Spell) int {
	if motion == nil || spell.Speed <= 0 {
		return 0
	}
	dx := float64(rx - motion.X)
	dy := float64(ry - motion.Y)
	dz := float64(rz - motion.Z)
	dist := pointDistance(math.Sqrt(dx*dx+dy*dy+dz*dz), float64(motion.CombatReach)) // Spell.cpp:2160 caster-reach leg
	if dist < 5.0 {
		dist = 5.0
	}
	delayMs := int(math.Floor(dist / float64(spell.Speed) * 1000.0))
	return delayMs + (delayMs >> 1)
}

// applyInlineReflectReturnTrip runs the reflect return trip for a player
// reflector on the inline AI victim-spell path: the stand-up arm fires on
// TargetInfo::unit — the reflector, not _spellHitTarget (the caster) — so a
// non-positive (or dispel-effect) reflected hit stands the reflector up; the
// friendly gate rides the path (the tick only casts hostile AI spells at its
// attack victim), as on the direct hit. The log goes to the reflector's
// session and fans out nearby; a lethal trip credits the reflector's session.
func (s *Server) applyInlineReflectReturnTrip(ctx context.Context, motion *creatureMotion, reflector *playerPos, spell wotlk.Spell, damage, leechBase uint32, schoolMask uint8) {
	if s == nil || motion == nil || reflector == nil {
		return
	}
	fire := func(live *creatureMotion) {
		s.applyInlineReflectReturnTripCore(ctx, live, spell, damage, leechBase, schoolMask, inlineReflectReflector{
			standUp: func() {
				if spell.ID != 0 && (!spellIsPositive(spell) || spellHasEffect(spell, spellEffectDispel)) {
					if reflector.Sess != nil && reflector.Sess.player != nil {
						reflector.Sess.standPlayerUp()
					}
				}
			},
			deliverLog: func(payload []byte) {
				if reflector.Sess != nil {
					_ = reflector.Sess.write(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), payload, true)
				}
				s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), payload, live.Map, live.InstanceID, live.X, live.Y, live.Z, reflector.Sess)
			},
			killCredit: func(ctx context.Context, target combatTarget) {
				if reflector.Sess != nil {
					reflector.Sess.onCreatureKilled(ctx, target, nil)
				}
			},
			shareVehicle: reflector.Sess,
		})
	}
	// Spell::AddUnitTarget (Spell.cpp:2183-2184): a reflected missile
	// spell's return trip lands 1.5x TimeDelay after the outbound
	// missile; instant spells (TimeDelay 0) land synchronously. The
	// timer re-resolves the caster motion at fire time — a despawned
	// caster's trip dies with it, like the ProcReflectDelayed timer —
	// and the core's own Health==0 early return drops a trip whose
	// caster died mid-flight.
	if delayMs := inlineReflectReturnDelayMs(motion, reflector.X, reflector.Y, reflector.Z, spell); delayMs > 0 {
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
			if s == nil {
				return
			}
			if live := s.findCreatureMotion(mapID, instanceID, guid); live != nil {
				fire(live)
			}
		})
		return
	}
	fire(motion)
}

// applyInlineCreatureReflectReturnTrip runs the reflect return trip for a
// creature reflector on the inline AI victim-spell path — the area-selected
// enemy creature whose reflect roll succeeded (serverCastCreatureReflectVerdict).
// It shares the player trip's core, so the reflected spell's effect-1 instakill,
// zero-damage NODAMAGE tail, damage pipeline, lethal stand-up/hook, proc loop
// and trigger consumer all land on the caster motion exactly as for a player
// reflector; only the reflector-side legs differ. The stand-up arm mirrors the
// creature-victim twin (non-positive or dispel-effect, not friendly to the
// caster, resolved at fire time so a despawned reflector simply stands
// nothing up); the log fans out via broadcastToInstance; no kill credit (a
// creature reflector credits no player); the share leg runs through the wire
// victim's session as vehicle, like the creature-victim twin.
func (s *Server) applyInlineCreatureReflectReturnTrip(ctx context.Context, motion *creatureMotion, reflectorGUID uint64, spell wotlk.Spell, damage, leechBase uint32, schoolMask uint8, vehicle *session) {
	if s == nil || motion == nil || reflectorGUID == 0 {
		return
	}
	fire := func(live *creatureMotion) {
		s.applyInlineReflectReturnTripCore(ctx, live, spell, damage, leechBase, schoolMask, inlineReflectReflector{
			standUp: func() {
				if spell.ID == 0 || (spellIsPositive(spell) && !spellHasEffect(spell, spellEffectDispel)) {
					return
				}
				if s.creatureFriendlyToTarget(live, reflectorGUID) {
					return
				}
				if tm := s.findCreatureMotion(live.Map, live.InstanceID, reflectorGUID); tm != nil {
					s.standCreatureMotionUp(tm)
				}
			},
			deliverLog: func(payload []byte) {
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), payload, live.Map, live.InstanceID, live.X, live.Y, live.Z, live.PhaseMask)
			},
			shareVehicle: vehicle,
		})
	}
	// Same 1.5x TimeDelay return trip as the player wrapper
	// (Spell.cpp:2183-2184). The reflector's position at roll time
	// sets the outbound leg; a reflector that already despawned
	// leaves no distance, so the trip lands synchronously like before.
	delayMs := 0
	// Spell.cpp:2157-2162: a self-cast has TimeDelay 0 (m_caster ==
	// target skips the distance leg), so a caster reflecting its own
	// spell lands synchronously — the 5-yard floor never applies.
	if reflectorGUID != motion.GUID {
		if rm := s.findCreatureMotion(motion.Map, motion.InstanceID, reflectorGUID); rm != nil {
			delayMs = inlineReflectReturnDelayMs(motion, rm.X, rm.Y, rm.Z, spell)
		}
	}
	if delayMs > 0 {
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
			if s == nil {
				return
			}
			if live := s.findCreatureMotion(mapID, instanceID, guid); live != nil {
				fire(live)
			}
		})
		return
	}
	fire(motion)
}

// armInlineReflectProcDelayed mirrors the ProcReflectDelayed arm (Spell.cpp:2181)
// for the inline AI victim-spell path: at outbound-missile arrival the reflector's
// taken-side auras proc with PROC_HIT_REFLECT. C++ schedules it on the target's
// event list with delay TimeDelay (0 for instant spells, Spell.cpp:2157-2171);
// Go arms the same timer and resolves the reflector's session at fire time, the
// same shape as the player-path doReflect and the pet-path bridge. Creature
// reflectors have no Go event-list model, so the arm only runs for player
// reflectors — and every victim on this path is a player.
func (s *Server) armInlineReflectProcDelayed(motion *creatureMotion, reflector *playerPos, spell wotlk.Spell) {
	if s == nil || motion == nil || reflector == nil || reflector.Sess == nil {
		return
	}
	delayMs := 0
	if spell.Speed > 0 {
		dx := float64(reflector.X - motion.X)
		dy := float64(reflector.Y - motion.Y)
		dz := float64(reflector.Z - motion.Z)
		dist := pointDistance(math.Sqrt(dx*dx+dy*dy+dz*dz), float64(motion.CombatReach)) // Spell.cpp:2160 caster-reach leg
		if dist < 5.0 {
			dist = 5.0
		}
		delayMs = int(math.Floor(dist / float64(spell.Speed) * 1000.0))
	}
	attackerGUID := motion.GUID
	reflectorGUID := reflector.GUID
	casterMap, casterInstance := motion.Map, motion.InstanceID
	time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
		if s == nil {
			return
		}
		// ProcReflectDelayed::Execute (Spell.cpp:2077-2078): skip the
		// arrival proc and charge drop when the original caster no longer
		// resolves (ObjectAccessor::GetUnit null arm).
		if s.findCreatureMotion(casterMap, casterInstance, attackerGUID) == nil {
			return
		}
		if rsess := s.findSessionByGUID(reflectorGUID); rsess != nil {
			rsess.procSpellReflectTakenAuraTriggers(context.Background(), attackerGUID, spell, false)
			// ProcReflectDelayed charge arm (Spell.cpp:2181).
			rsess.consumeReflectAuraCharge()
		}
	})
}

// creatureCorpseAreaTargets ports Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) + Spell::SearchAreaTargets (Spell.cpp:1881) for
// TARGET_CORPSE_SRC_AREA_ENEMY (93) for a creature caster, the twin of
// the session spellCorpseAreaTargets: center SRC (the caster motion),
// radius CalcRadius with the Spell.cpp:1281 range fallback per effect
// (GetMaxRange(IsPositiveEffect), the creature entry-area precedent —
// not the session twin's spell-wide isHarmfulSpell read), cylinder
// test + owner-online + bones-excluded corpse terms (SpellInfo.cpp:
// 1697-1715, Spell.cpp:8316/8341: the ENEMY check is skipped for
// corpses), MaxTargets cap. Corpses take no line-of-sight gate:
// AddCorpseTarget (Spell.cpp:2281) never calls CheckEffectTarget. Per-effect ImplicitTarget-
// Conditions ride each leg (the session twin's arms): the selecting
// effect's rows load via loadImplicitTargetConditionRows, the searcher
// mask (ConditionMgr.cpp:679-695) drops legs whose rows name no
// TYPEID_CORPSE, and each candidate must meet its leg's rows as a
// corpse (implicitCorpseConditionsMet). The MaxTargets
// cap takes no MOD_MAX_AFFECTED_TARGETS fold — the motion has no aura
// model, the creature entry-area precedent. An empty area list adds no
// targets and never fails the cast. Each match carries only its
// selecting effect's AddCorpseTarget bit (Spell.cpp:2281); Go's flat
// hitTargets list is the standing mixed-effect approximation.
func (s *Server) creatureCorpseAreaTargets(ctx context.Context, m *creatureMotion, spell wotlk.Spell, spellID uint32) []uint64 {
	if s == nil || m == nil || !isCorpseAreaSpell(spell) {
		return nil
	}
	if !spellAllowsDeadTarget(spell) {
		return nil
	}
	modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
	var maxRangePositive, maxRangeNegative float32
	if s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
			maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
			if modOwner != nil {
				maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
				maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
			}
		}
	}
	type creatureCorpseAreaLeg struct {
		radius   float32
		condRows []conditionRow
	}
	legs := make([]creatureCorpseAreaLeg, 0)
	maxRadius := float32(0)
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		switch {
		case eff.ImplicitTargetA == implicitTargetCorpseSrcAreaEnemy:
		case eff.ImplicitTargetB == implicitTargetCorpseSrcAreaEnemy && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB):
		default:
			continue
		}
		radius := float32(0)
		if s.Data != nil {
			if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(m.Level)); err == nil && ok && value > 0 {
				if modOwner != nil {
					value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
				}
				radius = value
			} else if spell.IsPositiveEffect(i) {
				radius = maxRangePositive
			} else {
				radius = maxRangeNegative
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		radius = applyCastRadiusMod(spell, radius)
		if radius <= 0 {
			continue
		}
		leg := creatureCorpseAreaLeg{radius: radius, condRows: s.loadImplicitTargetConditionRows(ctx, spellID, 1<<uint(i))}
		// Spell::GetSearcherTypeMask (Spell.cpp:1836): a leg whose
		// condition rows admit no corpse TypeID searches no corpses.
		if !implicitTargetCorpseMask(leg.condRows) {
			continue
		}
		legs = append(legs, leg)
		if radius > maxRadius {
			maxRadius = radius
		}
	}
	if len(legs) == 0 {
		return nil
	}
	corpses := s.listCorpsesOnMap(ctx, m.Map, m.InstanceID)
	targets := make([]uint64, 0, len(corpses))
	seen := make(map[uint64]struct{})
	for _, corpse := range corpses {
		// The grid searcher phase-gates candidates (InSamePhase,
		// GridNotifiers.h:520); a 0 motion phase reads as
		// PHASEMASK_NORMAL, the unstamped-record convention.
		casterPhase := m.PhaseMask
		if casterPhase == 0 {
			casterPhase = 1
		}
		if corpse.PhaseMask&casterPhase == 0 {
			continue
		}
		// WorldObjectSpellTargetCheck (Spell.cpp:8322-8328): a corpse
		// whose owner is offline is not a valid target at all.
		ownerSess := s.findSessionByGUID(corpse.OwnerGUID)
		if ownerSess == nil || ownerSess.player == nil {
			continue
		}
		matched := false
		for _, leg := range legs {
			radius := leg.radius
			// WorldObjectSpellAreaTargetCheck (Spell.cpp:8420): the
			// cylinder test — 2D distance within radius and |dz|
			// within radius — centered on the caster (SRC).
			dx, dy := float64(corpse.X-m.X), float64(corpse.Y-m.Y)
			if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(corpse.Z-m.Z)) > float64(radius) {
				continue
			}
			// No line-of-sight gate on corpses (Spell.cpp:2281):
			// AddCorpseTarget never calls CheckEffectTarget, so the
			// default-arm LOS that the entry/friendly area paths apply
			// to unit targets never runs for a corpse candidate.
			// WorldObjectSpellTargetCheck tail (Spell.cpp:8368-8370):
			// the selecting effect's ImplicitTargetConditions, evaluated
			// against the corpse itself.
			if !implicitCorpseConditionsMet(leg.condRows) {
				continue
			}
			matched = true
			break
		}
		if !matched {
			continue
		}
		if _, dup := seen[corpse.GUID]; dup {
			continue
		}
		seen[corpse.GUID] = struct{}{}
		targets = append(targets, corpse.GUID)
	}
	// Spell.cpp:1293 — cap to MaxAffectedTargets, then RandomResize.
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(m), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(targets)) > maxTargets {
		rand.Shuffle(len(targets), func(a, b int) { targets[a], targets[b] = targets[b], targets[a] })
		targets = targets[:maxTargets]
	}
	return targets
}
