package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	implicitTargetGONearbyEntry   uint32 = 40 // TARGET_GAMEOBJECT_NEARBY_ENTRY (SharedDefines.h:1476)
	implicitTargetDestNearbyEntry uint32 = 46 // TARGET_DEST_NEARBY_ENTRY (SharedDefines.h:1482)
	typeIDGameObject                     = 5  // TYPEID_GAMEOBJECT (ObjectGuid.h:39)
)

// isGONearbyEntrySpell reports spells carrying TARGET_GAMEOBJECT_NEARBY_ENTRY
// (40) on a selecting slot: {GOBJ, CASTER, NEARBY, ENTRY} (SpellImplicitTargetInfo
// table, SpellInfo.cpp:260; SelectImplicitNearbyTargets, Spell.cpp:1036).
// A B-slot 40 behind a NEARBY/CONE/AREA A slot never selects (Spell.cpp:866-900
// processed-slot rule, the hostile-nearby gating precedent).
func isGONearbyEntrySpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetGONearbyEntry || (eff.ImplicitTargetB == implicitTargetGONearbyEntry && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// isDestNearbyEntrySpell reports spells carrying TARGET_DEST_NEARBY_ENTRY
// (46) on a selecting slot: {DEST, CASTER, NEARBY, ENTRY} (SpellImplicitTargetInfo
// table, SpellInfo.cpp:266; SelectImplicitNearbyTargets, Spell.cpp:1036).
// A B-slot 46 behind a NEARBY/CONE/AREA A slot never selects (Spell.cpp:866-900
// processed-slot rule, the hostile-nearby gating precedent).
func isDestNearbyEntrySpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetDestNearbyEntry || (eff.ImplicitTargetB == implicitTargetDestNearbyEntry && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// spellHasDestNearbyEntryTarget is the resolveImplicitSpellDestination gate
// for the 46 half of this unit.
func spellHasDestNearbyEntryTarget(spell wotlk.Spell) bool {
	return isDestNearbyEntrySpell(spell)
}

// entryNearbyObjectRange mirrors the TARGET_CHECK_ENTRY arm of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1052): range =
// GetMaxRange(IsPositive()).
func (s *session) entryNearbyObjectRange(spell wotlk.Spell) float64 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok {
		return 0
	}
	maxRange := float64(rangeEntry.MaxHostile)
	// Spell.cpp:1052 (TARGET_CHECK_ENTRY arm): range =
	// GetMaxRange(IsPositive()) — same exact gate as spellEntryNearbyTarget.
	if spellIsPositive(spell) {
		maxRange = float64(rangeEntry.MaxFriendly)
	}
	// Spell.cpp:1047-1057 (TARGET_CHECK_ENTRY arm): range =
	// GetMaxRange(IsPositive(), m_caster, this), which folds SPELLMOD_RANGE
	// (SpellInfo.cpp:3070-3072).
	maxRange = s.applySpellModFloat(spell, spellModRange, maxRange)
	return maxRange
}

// entryImplicitEffectMask collects the effect bits carrying the given
// implicit target on a selecting slot, for the implicit-target condition loader
// (CONDITION_SOURCE_TYPE_SPELL_IMPLICIT_TARGET, SourceGroup & effectMask).
// A B-slot target behind a NEARBY/CONE/AREA A slot never selects
// (Spell.cpp:866-900), so it contributes no effect bit.
func entryImplicitEffectMask(spell wotlk.Spell, target uint32) uint32 {
	var effectMask uint32
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == target || (eff.ImplicitTargetB == target && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			effectMask |= 1 << uint(i)
		}
	}
	return effectMask
}

// firstEntryImplicitEffectMask returns the single-effect mask of the
// lowest-index effect carrying the given implicit target on a selecting slot.
// Spell::SelectEffectImplicitTargets (Spell.cpp:885-900) merges later
// effects into the first selection only when TargetA, TargetB, the
// condition list pointer and the radius all match, so the first
// selection always runs on the first effect's list; loading the union
// over all effects would merge distinct ElseGroup rows into one AND
// group and fail casts whose effects match different entries. A first
// effect carrying the target only on a skipped B slot must not supply
// the list — the selecting effect's list is the one C++ loads.
func firstEntryImplicitEffectMask(spell wotlk.Spell, target uint32) uint32 {
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == target || (eff.ImplicitTargetB == target && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return 1 << uint(i)
		}
	}
	return 0
}

// implicitTargetEntryObjectMask mirrors GetSearcherTypeMask (Spell.cpp:1809)
// narrowed by Condition::GetSearcherTypeMaskForConditionList
// (ConditionMgr.cpp:843) for CONDITION_OBJECT_ENTRY_GUID rows: the base mask
// is gameobject-only for TARGET_OBJECT_TYPE_GOBJ (40) and all types for
// TARGET_OBJECT_TYPE_DEST (46, the default case keeps GRID_MAP_TYPE_MASK_ALL).
// Corpses have no Go model and never match. Non-entry condition rows are
// skipped (same gap as the 38 run).
func implicitTargetEntryObjectMask(rows []conditionRow, basePlayers, baseCreatures, baseGameObjects bool) (players, creatures, gameobjects bool) {
	players, creatures, gameobjects = basePlayers, baseCreatures, baseGameObjects
	narrowed := false
	for _, row := range rows {
		if row.ConditionType != conditionObjectEntryGUID {
			continue
		}
		if !narrowed {
			players, creatures, gameobjects = false, false, false
			narrowed = true
		}
		switch row.Value1 {
		case typeIDUnit:
			creatures = true
		case typeIDPlayer:
			players = true
		case typeIDGameObject:
			gameobjects = true
		}
	}
	return players, creatures, gameobjects
}

// implicitEntryGOConditionsMet evaluates the implicit-target condition rows
// for a gameobject candidate with ConditionMgr's ElseGroup grouping, mirroring
// Condition::Meets for CONDITION_OBJECT_ENTRY_GUID (ConditionMgr.cpp:358):
// the TypeID must be TYPEID_GAMEOBJECT, a zero entry is a wildcard, and
// Value3 optionally pins the spawn GUID. Only CONDITION_OBJECT_ENTRY_GUID
// rows are evaluated per candidate; other condition types have no
// candidate-side Go evaluation and are skipped.
func implicitEntryGOConditionsMet(rows []conditionRow, entry, spawnLow uint32) bool {
	if len(rows) == 0 {
		return true
	}
	groups := make(map[int64][]conditionRow)
	for _, row := range rows {
		if row.ConditionType != conditionObjectEntryGUID {
			continue
		}
		groups[row.ElseGroup] = append(groups[row.ElseGroup], row)
	}
	if len(groups) == 0 {
		return true
	}
	for _, group := range groups {
		met := true
		for _, row := range group {
			ok := row.Value1 == typeIDGameObject &&
				(row.Value2 == 0 || uint32(row.Value2) == entry) &&
				(row.Value3 == 0 || uint32(row.Value3) == spawnLow)
			if row.Negative {
				ok = !ok
			}
			if !ok {
				met = false
				break
			}
		}
		if met {
			return true
		}
	}
	return false
}

// nearbyGameObject is a scan candidate for the gameobject container,
// covering runtime dynamic spawns and static world rows.
type nearbyGameObject struct {
	guid        uint64
	entry       uint32
	spawnLow    uint32
	x, y, z     float32
	orientation float32 // GetOrientation, the GameObject::IsInRange GeoBox yaw (GameObject.cpp:2112-2113)
	phaseMask   uint32  // GetPhaseMask, the IsWithinDistInMap InSamePhase leg (Object.cpp:1238-1241)
}

// scanNearbyGameObjectsAtServer is the Server-level form of
// scanNearbyGameObjectsAt: it visits runtime and static gameobjects in the
// given map/instance within the x/y box of radius around (x, y), skipping
// hidden ones — the Go equivalent of the gameobject container scan in
// SearchTargets (Spell.cpp:1844) for TARGET_OBJECT_TYPE_GOBJ
// (GetSearcherTypeMask, Spell.cpp:1809), parameterized by search origin so
// non-player origins (e.g. condition targets, creature casters) can use the
// same container semantics.
func (s *Server) scanNearbyGameObjectsAtServer(ctx context.Context, mapID, instanceID uint32, x, y, radius float32, visit func(nearbyGameObject)) {
	if s == nil {
		return
	}
	seen := make(map[uint64]struct{})
	for _, dyn := range s.gameObjectStatesInInstance(mapID, instanceID) {
		if dyn.Hidden {
			continue
		}
		seen[dyn.GUID] = struct{}{}
		visit(nearbyGameObject{guid: dyn.GUID, entry: dyn.Entry, spawnLow: dyn.LowGUID, x: dyn.X, y: dyn.Y, z: dyn.Z, orientation: dyn.Orientation, phaseMask: dyn.PhaseMask})
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	goArgs := make([]any, 0, 4)
	eventClause := gameEventSpawnClause("geg.eventEntry", s.activeEventList(ctx), &goArgs)
	query := `SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, g.orientation, COALESCE(g.phaseMask, 0)
		FROM gameobject AS g
		LEFT JOIN game_event_gameobject AS geg ON geg.guid = g.guid
		WHERE g.map = ?
		AND g.position_x BETWEEN ? AND ?
		AND g.position_y BETWEEN ? AND ?
		AND (g.spawnMask = 0 OR (g.spawnMask & 1) <> 0)
		AND ` + eventClause
	args := append([]any{mapID, float64(x - radius), float64(x + radius), float64(y - radius), float64(y + radius)}, goArgs...)
	rows, err := s.WorldStore.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var low, entry int64
		var x, y, z, orientation float64
		var phaseMask int64
		if err := rows.Scan(&low, &entry, &x, &y, &z, &orientation, &phaseMask); err != nil {
			continue
		}
		guid := gameObjectGUID(uint32(low), uint32(entry))
		if _, dup := seen[guid]; dup {
			continue
		}
		if s.isGameObjectHiddenInInstance(mapID, instanceID, guid) {
			continue
		}
		visit(nearbyGameObject{guid: guid, entry: uint32(entry), spawnLow: uint32(low), x: float32(x), y: float32(y), z: float32(z), orientation: float32(orientation), phaseMask: uint32(phaseMask)})
	}
}

// scanNearbyGameObjectsAt is the session-rooted form of
// scanNearbyGameObjectsAtServer; the session loader delegates here so the
// query stays single-sourced.
func (s *session) scanNearbyGameObjectsAt(ctx context.Context, mapID, instanceID uint32, x, y, radius float32, visit func(nearbyGameObject)) {
	if s == nil || s.server == nil {
		return
	}
	s.server.scanNearbyGameObjectsAtServer(ctx, mapID, instanceID, x, y, radius, visit)
}

// scanNearbyGameObjects is the caster-centered form of scanNearbyGameObjectsAt.
func (s *session) scanNearbyGameObjects(ctx context.Context, radius float32, visit func(nearbyGameObject)) {
	if s == nil || s.player == nil {
		return
	}
	s.scanNearbyGameObjectsAt(ctx, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, radius, visit)
}

// spellEntryNearbyGOTarget ports the GOBJ half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_GAMEOBJECT_NEARBY_ENTRY (40): the single nearest gameobject within
// GetMaxRange(IsPositive()) passing the FIRST 40 effect's implicit-target
// conditions (Spell.cpp:885-900 merge model, as for 38; later effects
// with different lists select separately in C++, a multi-target
// residual Go's single-target list cannot carry).
// SpellInfo::CheckTarget is always valid for gameobjects (SpellInfo.cpp:1707:
// "other types of objects - always valid"), so only range and the entry
// conditions gate the search. The emergency fallback (Spell.cpp:1065): with
// no conditions and RequiresSpellFocus set, the focus object is the target.
// No match returns false and the caller fails the cast with
// SPELL_FAILED_BAD_IMPLICIT_TARGETS (SharedDefines.h:993; Spell.cpp:1111).
func (s *session) spellEntryNearbyGOTarget(ctx context.Context, spell wotlk.Spell, spellID uint32) (uint64, bool) {
	if s == nil || s.player == nil || s.server == nil {
		return 0, false
	}
	maxRange := s.entryNearbyObjectRange(spell)
	if maxRange <= 0 {
		return 0, false
	}
	condRows := s.loadImplicitTargetConditions(ctx, spellID, firstEntryImplicitEffectMask(spell, implicitTargetGONearbyEntry))
	if len(condRows) == 0 && spell.RequiresSpellFocus != 0 {
		// Spell.cpp:1071: focus object or cast failure; the handleCastSpell
		// focus gate already guarantees the object exists here.
		if guid, _, _, _, ok := s.spellFocusObject(ctx, spell); ok {
			return guid, true
		}
		return 0, false
	}
	_, _, allowGO := implicitTargetEntryObjectMask(condRows, false, false, true)
	if !allowGO {
		return 0, false
	}
	// Spell::GetSearcherTypeMask (Spell.cpp:1809-1842): the GOBJ base mask
	// narrows to zero under SPELL_ATTR3_ONLY_TARGET_PLAYERS /
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, so the search contributes nothing.
	if spellSearchPlayersOnly(spell) {
		return 0, false
	}
	bestGUID := uint64(0)
	bestDist := maxRange
	s.scanNearbyGameObjects(ctx, float32(maxRange), func(g nearbyGameObject) {
		if !implicitEntryGOConditionsMet(condRows, g.entry, g.spawnLow) {
			return
		}
		dist := distance3D(g.x, g.y, g.z, s.player.X, s.player.Y, s.player.Z)
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8388): strict
		// less-than, shrinking to the nearest match.
		if dist < bestDist {
			bestDist = dist
			bestGUID = g.guid
		}
	})
	if bestGUID == 0 {
		return 0, false
	}
	return bestGUID, true
}

// spellEntryNearbyDestPosition ports the DEST half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_DEST_NEARBY_ENTRY (46): the destination becomes the position of the
// nearest world object within GetMaxRange(IsPositive()) passing
// SpellInfo::CheckTarget and the effect's own implicit-target conditions
// (Spell.cpp:1066: Effects[effIndex].ImplicitTargetConditions, loaded by
// the single-effect mask — never the union over all 46 effects, whose
// ElseGroup rows would AND together across effects and fail casts whose
// effects match different entries). The container mask starts from all
// types and is narrowed by CONDITION_OBJECT_ENTRY_GUID rows; corpses
// have no Go model and never match. With no conditions for this effect
// and RequiresSpellFocus set, the focus object's position is used
// (Spell.cpp:1085). No match returns false and the caller fails the cast
// with SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:1111).
func (s *session) spellEntryNearbyDestPosition(ctx context.Context, spell wotlk.Spell, spellID uint32, effIndex int) (float32, float32, float32, bool) {
	if s == nil || s.player == nil || s.server == nil {
		return 0, 0, 0, false
	}
	maxRange := s.entryNearbyObjectRange(spell)
	if maxRange <= 0 {
		return 0, 0, 0, false
	}
	condRows := s.loadImplicitTargetConditions(ctx, spellID, 1<<uint(effIndex))
	if len(condRows) == 0 && spell.RequiresSpellFocus != 0 {
		// Spell.cpp:1089: focus-object position or cast failure.
		if _, x, y, z, ok := s.spellFocusObject(ctx, spell); ok {
			return x, y, z, true
		}
		return 0, 0, 0, false
	}
	allowPlayers, allowCreatures, allowGO := implicitTargetEntryObjectMask(condRows, true, true, true)
	// Spell::GetSearcherTypeMask (Spell.cpp:1809-1842): the DEST base mask
	// narrows to PLAYER|CORPSE under SPELL_ATTR3_ONLY_TARGET_PLAYERS /
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, so creature and gameobject candidates
	// drop out (corpses have no Go model).
	if spellSearchPlayersOnly(spell) {
		allowCreatures, allowGO = false, false
	}
	allowDead := spellAllowsDeadTarget(spell)
	bestX, bestY, bestZ := float32(0), float32(0), float32(0)
	bestDist := maxRange
	found := false
	consider := func(x, y, z, reach float32) {
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8396):
		// target->GetDistance(caster pos) subtracts the CANDIDATE's
		// reach, clamped (Object.cpp:1175); strict less-than,
		// shrinking to the nearest match. GO candidates reach 0.
		dist := pointDistance(distance3D(x, y, z, s.player.X, s.player.Y, s.player.Z), float64(reach))
		if dist < bestDist {
			bestDist, bestX, bestY, bestZ = dist, x, y, z
			found = true
		}
	}
	if allowPlayers || allowCreatures {
		// Unit candidates carry the 38 check terms: alive (unless the spell
		// allows dead targets, SpellInfo.cpp:1715), not combat-disabled; the
		// faction switch has no TARGET_CHECK_ENTRY case (Spell.cpp:8316).
		s.friendlyScanCandidates(ctx, s.player.X, s.player.Y, float32(maxRange), spell, func(c friendlyCandidate) {
			if c.mapID != s.player.Map || c.instanceID != s.player.InstanceID {
				return
			}
			if c.isPlayer && !allowPlayers {
				return
			}
			if !c.isPlayer && !allowCreatures {
				return
			}
			if c.health == 0 && !allowDead {
				return
			}
			if spellTargetUnitBlocked(spell, c.unitFlags, c.flagsExtra, false) {
				return
			}
			spawnLow := uint32(0)
			if !c.isPlayer {
				spawnLow = uint32(c.guid & 0xFFFFFF)
			}
			if !implicitEntryConditionsMet(condRows, c.isPlayer, c.entry, spawnLow) {
				return
			}
			consider(c.x, c.y, c.z, c.reach)
		})
	}
	if allowGO {
		s.scanNearbyGameObjects(ctx, float32(maxRange), func(g nearbyGameObject) {
			if !implicitEntryGOConditionsMet(condRows, g.entry, g.spawnLow) {
				return
			}
			consider(g.x, g.y, g.z, 0)
		})
	}
	if !found {
		return 0, 0, 0, false
	}
	return bestX, bestY, bestZ, true
}
