package world

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	// maxVisibilityDistance is the MAX_VISIBILITY_DISTANCE twin
	// (ObjectDefines.h:28 = SIZE_OF_GRIDS, GridDefines.h:38): the range at
	// which a far-visible (WorldObject::SetFarVisible) object stays visible,
	// per WorldObject::GetVisibilityRange (Object.cpp:1515-1522).
	maxVisibilityDistance          = float64(float32(533.3333))
	creatureTypeMask        uint32 = 0x00000009
	creatureUpdateFlags     uint16 = 0x0060
	creatureValuesCount            = 148
	unitVirtualItemSlotID          = 56
	unitFieldMountDisplayID        = 69
	unitFieldBytes1                = 74
	unitFieldDynamicFlags          = 79
	unitFieldNPCFlags              = 82
	unitNPCEmoteState              = 83
	unitFieldBytes2                = 122
)

// visibilityDistanceOverride is the VisibilityDistances table twin
// (ObjectDefines.h:28-37, Object.cpp:58-66): a creature_addon /
// creature_template_addon visibilityDistanceType selects the range at
// which the creature is visible (Creature::LoadCreaturesAddon,
// Creature.cpp:2675-2676). Normal (0) means no override, so the map
// range applies; out-of-range values clamp to Normal, matching the
// ObjectMgr load validation (ObjectMgr.cpp:785-789, 1326-1330).
func visibilityDistanceOverride(typ uint8) (float64, bool) {
	switch typ {
	case 1:
		return 25, true
	case 2:
		return 50, true
	case 3:
		return 200, true
	case 4:
		return 400, true
	case 5:
		return maxVisibilityDistance, true
	default:
		return 0, false
	}
}

// creatureVisibilityRange is WorldObject::GetVisibilityRange
// (Object.cpp:1534-1542) for a creature: the DB visibility-distance
// override wins, then far-visible reads MAX_VISIBILITY_DISTANCE,
// else the map range. Players take the map range directly (both
// override arms exclude them in C++).
func (s *Server) creatureVisibilityRange(mapID uint32, farVisible bool, distType uint8) float64 {
	if override, ok := visibilityDistanceOverride(distType); ok {
		return override
	}
	if farVisible {
		return maxVisibilityDistance
	}
	return s.visibilityRangeForMap(mapID)
}

type creatureSpawn struct {
	GUID                   uint32
	RawGUID                uint64
	Entry                  uint32
	Map                    uint32
	X                      float32
	Y                      float32
	Z                      float32
	Orientation            float32
	Model                  uint32
	NativeModel            uint32 // UNIT_FIELD_NATIVEDISPLAYID overlay; 0 = same as Model
	Gender                 uint8  // UNIT_FIELD_BYTES_0 gender byte overlay
	genderKnown            bool
	Faction                uint32
	NPCFlags               uint32
	UnitFlags              uint32
	UnitFlags2             uint32
	DynamicFlags           uint32
	CreatedByGUID          uint64
	OwnerGUID              uint64 // UNIT_FIELD_SUMMONEDBY live overlay (Unit::GetOwnerGUID); 0 = no owner
	CharmerGUID            uint64 // UNIT_FIELD_CHARMEDBY live overlay while charmed; 0 = uncharmed
	CreatedBySpell         uint32
	Level                  uint32
	Health                 uint32
	MaxHealth              uint32
	RegenerateHealth       bool
	Mana                   uint32
	Scale                  float32
	HoverHeight            float32
	BoundingRadius         float32
	CombatReach            float32
	WalkSpeed              float32
	RunSpeed               float32
	AttackTime             uint32
	RangedAttack           uint32
	Mount                  uint32
	Bytes1                 uint32
	Bytes2                 uint32
	Emote                  uint32
	VisibilityDistanceType uint8 // creature_addon / creature_template_addon visibilityDistanceType (Creature.cpp:2675-2676); 0 = Normal, no override
	emoteStateKnown        bool  // set by applyCreatureMotionToSpawn when Lua overrode Emote via the motion record (forces the field into the update mask even when clearing to 0)
	standStateKnown        bool  // set by applyCreatureMotionToSpawn when Lua overrode Bytes1 byte 0 via the motion record (forces the field into the update mask even when standing back up to 0)
	mountKnown             bool  // set by applyCreatureMotionToSpawn when Lua overrode Mount via the motion record (forces the field into the update mask even when dismounting to 0)
	sheathStateKnown       bool  // set by applyCreatureMotionToSpawn when Lua overrode Bytes2 byte 0 via the motion record (forces the field into the update mask even when unarming to 0)
	pvpFlagsKnown          bool  // set by applyCreatureMotionToSpawn when Lua overrode Bytes2 byte 1 via the motion record (forces the field into the update mask even when clearing sanctuary to 0)
	scaleKnown             bool  // set by applyCreatureMotionToSpawn when ScriptScale carries the current OBJECT_FIELD_SCALE_X (create fold must not re-add the aura sum)
	shapeshiftFormKnown    bool  // set by applyCreatureMotionToSpawn when a MOD_SHAPESHIFT aura set/cleared Bytes2 byte 3 on the motion record (forces the field into the update mask even when shifting back to FORM_NONE)
	ScriptTargetGUID       uint64
	targetKnown            bool // set by applyCreatureMotionToSpawn when Lua overrode the visual target via the motion record (forces the field into the update mask even when clearing to 0)
	Item1                  uint32
	EquipmentID            int32 // creature.equipment_id (CreatureData equipmentId, int8): -1 = random equip row, resolved by resolveRandomEquipment
	Item2                  uint32
	Item3                  uint32
	TransportGUID          uint64
	TransportX             float32
	TransportY             float32
	TransportZ             float32
	TransportO             float32
	TransportSeat          int8 // vehicle seat id (Unit::GetTransSeat); valid only while transportSeatKnown — a GO-transport passenger keeps the MovementInfo default -1
	transportSeatKnown     bool
	FlagsExtra             uint32
	TypeFlags              uint32
	PowerType              uint32 // live motion PowerType overlay (Unit::UpdateDisplayPower/SetPowerType); 0 = mana
	UnitClass              uint32 // live motion UnitClass overlay for UNIT_FIELD_BYTES_0
	Powers                 [7]uint32
	MaxPowers              [7]uint32
	powerKnown             bool   // motion overlay present: bytes0/power fields are live values
	InstanceID             uint32 // instance binding for transport passengers (0 = continent); other spawns resolve instance from the observer
	PhaseMask              uint32 // live phase for the create fan-out gate (Object.cpp:1659-1662): DB c.phaseMask for respawns, summoner phase for summons/totems/pets; 0 = unset, read as PHASEMASK_NORMAL (1) by the helper
}

// creatureSpawnHealth mirrors Creature::SetSpawnHealth (Creature.cpp:1819-1843):
// a regenerating creature spawns at max health; otherwise the DB curhealth is
// scaled by the rank HP mod (Creature::_GetHealthMod) and clamped to at least 1
// when nonzero. healthMod is the rank-selected rate (1.0 at defaults).
func creatureSpawnHealth(regenerate bool, current, maximum uint32, healthMod float64) uint32 {
	if regenerate {
		return maximum
	}
	if current == 0 {
		return 0
	}
	scaled := uint32(float64(current) * healthMod)
	if scaled < 1 {
		return 1
	}
	return scaled
}

// applyGameEventModelEquip applies one game_event_model_equip override
// to a sweep spawn (GameEventMgr::ChangeEquipOrModel,
// GameEventMgr.cpp:1422-1479): modelid replaces the display only when
// positive (the C++ apply guard), equipment_id 0 clears the virtual
// item slots (Creature::LoadEquipment(0), Creature.cpp:1798-1807) and a
// positive id swaps in the resolved template items.
func applyGameEventModelEquip(spawn *creatureSpawn, over gameEventModelEquipOverride) {
	if spawn == nil {
		return
	}
	if over.modelID > 0 {
		spawn.Model = over.modelID
	}
	if over.equipmentID == 0 {
		spawn.Item1, spawn.Item2, spawn.Item3 = 0, 0, 0
	} else {
		spawn.Item1, spawn.Item2, spawn.Item3 = over.item1, over.item2, over.item3
	}
}

// resolveRandomEquipment is the equipment_id -1 arm of
// Creature::LoadEquipment (Creature.cpp:1791-1817) via GetEquipmentInfo
// (ObjectMgr.cpp:1439-1445): a random creature_equip_template row for
// the entry. C++ rolls once at ObjectMgr load and stores the chosen id
// (ObjectMgr.cpp:2174-2180); Go has no stored choice, so the pick is
// hashed from the spawn guid — stable across sweeps, spread across
// spawns. No equip rows leaves the slots zero (the C++ null-info arm).
func (s *Server) resolveRandomEquipment(ctx context.Context, spawn *creatureSpawn) {
	if s == nil || spawn == nil || spawn.EquipmentID != -1 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT ItemID1, ItemID2, ItemID3 FROM creature_equip_template WHERE CreatureID = ? ORDER BY ID`, spawn.Entry)
	if err != nil {
		return
	}
	defer rows.Close()
	var all [][3]uint32
	for rows.Next() {
		var row [3]uint32
		if err := rows.Scan(&row[0], &row[1], &row[2]); err == nil {
			all = append(all, row)
		}
	}
	if len(all) == 0 {
		return
	}
	pick := all[(spawn.GUID*2654435761)%uint32(len(all))]
	spawn.Item1, spawn.Item2, spawn.Item3 = pick[0], pick[1], pick[2]
}

func (s *Server) buildNearbyCreatureUpdates(ctx context.Context, state playerState, phaseMask uint32, observer *session) (*protocol.Packet, int, error) {
	distance := s.visibilityRangeForMap(state.Map)
	if distance <= 0 {
		return nil, 0, nil
	}
	// GetVisibilityRange twin (Object.cpp:1515-1522): when any far-visible
	// creature exists on this map/instance the bounding-box prefilter widens
	// to MAX_VISIBILITY_DISTANCE; each row is range-checked against its own
	// effective range below.
	boxDist := distance
	if s.anyFarVisibleCreature(state.Map, state.InstanceID) {
		boxDist = maxVisibilityDistance
	}
	// The DB override widens the box too: a Large (200) / Gigantic (400) /
	// Infinite (533.3333) row beyond the map range never reaches the
	// per-row GetVisibilityRange check otherwise (Tiny/Small sit inside the
	// map range, so only the three wide overrides need the widening).
	// The per-map max is cached (addon rows are static for the process);
	// the box takes the widest of the map range, the far-visible MAX, and
	// the widest DB override on the map.
	if maxOverride := s.maxVisibilityDistanceOverrideForMap(ctx, state.Map); maxOverride > boxDist {
		boxDist = maxOverride
	}
	isGM := state.ExtraFlags&playerExtraGMOn != 0 || state.PlayerFlags&playerFlagGM != 0
	// seesHidden is the SERVERSIDE_VISIBILITY_GM detect arm of
	// WorldObject::CanSeeOrDetect (Object.cpp:1622-1630): a script-hidden
	// creature carries SEC_GAMEMASTER, so the seer detect must reach it
	// (a moderator's SEC_MODERATOR detect does not). SetGMVisible(true)
	// does not clear detect (Player.cpp:2504-2510); SetGameMaster(false)
	// resets it to SEC_PLAYER.
	seesHidden := observer != nil && observer.gmVisibilityDetect >= secGameMaster
	isGhost := state.Health > 0 && state.PlayerFlags&playerFlagGhost != 0
	// Runtime 261-phase overrides (AuraEffect::HandlePhase creature arm,
	// SpellAuraEffects.cpp:1581-1632): the query only sees the spawn's
	// static c.phaseMask row, so spawn GUIDs whose override intersects the
	// observer's phase mask are OR'd into the phase predicate.
	phaseClause, phaseOverrideArgs := creaturePhasePredicate("? OR (c.phaseMask & ?) <> 0", s.creaturePhaseOverrideGUIDs(state.Map, phaseMask), s.creaturePhaseOverrideExcludedGUIDs(state.Map, phaseMask))
	// Event creatures spawn only while their event runs; game_event_npcflag
	// flags OR into the template npcflag during events (guards gaining
	// seasonal gossip/questgiver flags).
	var selectArgs []any
	npcFlagExpr := "0"
	if flagClause, ok := s.gameEventNPCFlagClause(ctx, &selectArgs); ok {
		npcFlagExpr = flagClause
	}
	activeEvents := s.activeEventList(ctx)
	var eventArgs []any
	eventClause := gameEventSpawnClause("gec.eventEntry", activeEvents, &eventArgs)
	modelEquipOverrides := s.gameEventModelEquipOverrides(ctx, activeEvents)
	// IsSpiritService (Unit.h:1021) tests the live UNIT_NPC_FLAGS
	// (template | spawn npcflag override), so the ghost-visibility predicate
	// uses COALESCE(NULLIF(c.npcflag,0),t.npcflag,0), not the template
	// column alone.
	fullQuery := `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, c.orientation,
		COALESCE(NULLIF(c.modelid, 0), NULLIF(t.modelid1, 0), NULLIF(t.modelid2, 0), NULLIF(t.modelid3, 0), NULLIF(t.modelid4, 0), 1),
		t.faction, (t.npcflag | ` + npcFlagExpr + `), t.unit_flags, t.dynamicflags,
		t.maxlevel, c.curhealth, t.RegenHealth, c.curmana, t.scale, t.HoverHeight, t.speed_walk, t.speed_run, t.BaseAttackTime, t.RangeAttackTime,
		CASE WHEN ca.guid IS NOT NULL THEN COALESCE(ca.mount, 0) ELSE COALESCE(cta.mount, 0) END,
		CASE WHEN ca.guid IS NOT NULL THEN COALESCE(ca.bytes1, 0) ELSE COALESCE(cta.bytes1, 0) END,
		CASE WHEN ca.guid IS NOT NULL THEN COALESCE(ca.bytes2, 0) ELSE COALESCE(cta.bytes2, 0) END,
		CASE WHEN ca.guid IS NOT NULL THEN COALESCE(ca.emote, 0) ELSE COALESCE(cta.emote, 0) END,
		CASE WHEN ca.guid IS NOT NULL THEN COALESCE(ca.visibilityDistanceType, 0) ELSE COALESCE(cta.visibilityDistanceType, 0) END,
		COALESCE(eq.ItemID1, 0),
		COALESCE(eq.ItemID2, 0),
		COALESCE(eq.ItemID3, 0),
		COALESCE(t.flags_extra, 0), COALESCE(t.type_flags, 0), COALESCE(c.equipment_id, 0)
		FROM creature AS c
		JOIN creature_template AS t ON t.entry = c.id
		LEFT JOIN creature_addon AS ca ON ca.guid = c.guid
		LEFT JOIN creature_template_addon AS cta ON cta.entry = c.id
		LEFT JOIN creature_equip_template AS eq ON eq.CreatureID = c.id AND c.equipment_id != 0 AND eq.ID = c.equipment_id
		LEFT JOIN game_event_creature AS gec ON gec.guid = c.guid
		WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?
		AND (` + phaseClause + `)
		AND (? OR ? OR ((COALESCE(t.flags_extra, 0) & 0x400) = 0 AND (COALESCE(NULLIF(c.npcflag, 0), t.npcflag, 0) & 0xC000) = 0))
		AND ` + eventClause + `
		ORDER BY c.guid`
	queryArgs := make([]any, 0, len(selectArgs)+9+len(eventArgs)+len(phaseOverrideArgs))
	queryArgs = append(queryArgs, selectArgs...)
	queryArgs = append(queryArgs, state.Map, float64(state.X)-boxDist, float64(state.X)+boxDist, float64(state.Y)-boxDist, float64(state.Y)+boxDist, isGM, phaseMask)
	queryArgs = append(queryArgs, phaseOverrideArgs...)
	queryArgs = append(queryArgs, seesHidden, isGhost)
	queryArgs = append(queryArgs, eventArgs...)
	rows, err := s.WorldStore.DB.QueryContext(ctx, fullQuery, queryArgs...)
	if err != nil {
		fallbackQuery := `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, c.orientation,
			COALESCE(NULLIF(c.modelid, 0), NULLIF(t.modelid1, 0), 1),
			t.faction, t.npcflag, t.unit_flags, t.dynamicflags,
			t.maxlevel, c.curhealth, t.RegenHealth, c.curmana, t.scale, t.speed_walk, t.speed_run, t.BaseAttackTime, t.RangeAttackTime,
			COALESCE(t.flags_extra, 0), COALESCE(t.type_flags, 0)
			FROM creature AS c
			JOIN creature_template AS t ON t.entry = c.id
			WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?
			AND (` + phaseClause + `)
			AND (? OR ? OR ((COALESCE(t.flags_extra, 0) & 0x400) = 0 AND (COALESCE(NULLIF(c.npcflag, 0), t.npcflag, 0) & 0xC000) = 0))
			ORDER BY c.guid`
		fallbackArgs := []any{state.Map, float64(state.X) - boxDist, float64(state.X) + boxDist, float64(state.Y) - boxDist, float64(state.Y) + boxDist, isGM, phaseMask}
		fallbackArgs = append(fallbackArgs, phaseOverrideArgs...)
		fallbackArgs = append(fallbackArgs, seesHidden, isGhost)
		rows, err = s.WorldStore.DB.QueryContext(ctx, fallbackQuery, fallbackArgs...)
		if err != nil {
			if missingTable(err) {
				return nil, 0, nil
			}
			return nil, 0, err
		}
		spawns := make([]creatureSpawn, 0)
		count := 0
		for rows.Next() {
			var guid, entry, mapID, model, faction, npcFlags, unitFlags, dynamicFlags, level, health, regenerateHealth, mana, attackTime, rangedAttack, flagsExtra, typeFlags int64
			var x, y, z, orientation, scale, walkSpeed, runSpeed float64
			if err := rows.Scan(&guid, &entry, &mapID, &x, &y, &z, &orientation, &model, &faction, &npcFlags, &unitFlags, &dynamicFlags, &level, &health, &regenerateHealth, &mana, &scale, &walkSpeed, &runSpeed, &attackTime, &rangedAttack, &flagsExtra, &typeFlags); err != nil {
				return nil, count, err
			}
			visRange := distance
			if s.creatureScriptFarVisible(state.Map, state.InstanceID, uint32(guid), uint32(entry)) {
				visRange = maxVisibilityDistance
			}
			if math.Hypot(x-float64(state.X), y-float64(state.Y)) > visRange || !validMovementPosition(float32(x), float32(y), float32(z), float32(orientation)) {
				continue
			}
			spawn := creatureSpawn{GUID: uint32(guid), Entry: uint32(entry), Map: uint32(mapID), X: float32(x), Y: float32(y), Z: float32(z), Orientation: normalizeOrientation(float32(orientation)), Model: uint32(model), Faction: uint32(faction), NPCFlags: uint32(npcFlags), UnitFlags: uint32(unitFlags), DynamicFlags: uint32(dynamicFlags), Level: uint32(level), Health: uint32(health), RegenerateHealth: regenerateHealth != 0, Mana: uint32(mana), Scale: float32(scale), HoverHeight: 1, WalkSpeed: float32(walkSpeed), RunSpeed: float32(runSpeed), AttackTime: uint32(attackTime), RangedAttack: uint32(rangedAttack), FlagsExtra: uint32(flagsExtra), TypeFlags: uint32(typeFlags)}
			if over, ok := modelEquipOverrides[spawn.GUID]; ok {
				applyGameEventModelEquip(&spawn, over)
			}
			spawns = append(spawns, spawn)
			count++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, count, err
		}
		transportSpawns := filterNewTransportCreaturePassengers(observer, s.nearbyTransportCreaturePassengers(state, distance))
		spawns = append(spawns, transportSpawns...)
		count += len(transportSpawns)
		if count == 0 {
			return nil, 0, nil
		}
		updates := protocol.NewUpdateData()
		for index := range spawns {
			stats := s.loadCreatureStats(ctx, spawns[index].Entry)
			spawns[index].BoundingRadius, spawns[index].CombatReach, spawns[index].MaxHealth = stats.BoundingRadius, stats.CombatReach, stats.MaxHealth
			spawns[index].Health = creatureSpawnHealth(spawns[index].RegenerateHealth, spawns[index].Health, stats.MaxHealth, s.creatureRankHealthMod(stats.Rank))
			s.applyCreatureMotionToSpawn(state, &spawns[index])
			if s.creatureCorpseRemoved(spawns[index].GUID, state.Map, state.InstanceID) {
				count--
				continue
			}
			if s.spawnGroupHiddenFromSweep(ctx, state.Map, state.InstanceID, spawnTypeCreature, spawns[index].GUID) {
				count--
				continue
			}
			if !s.creatureSpawnGridVisible(state, &spawns[index], observer, seesHidden, isGhost) {
				count--
				continue
			}
			updates.AddUpdateBlock(buildCreatureUpdate(ctx, spawns[index], observer, false))
		}
		packet, err := updates.BuildPacket(s.compressionLevel())
		return packet, count, err
	}
	// A guid with two passing game_event_creature rows joins twice; the
	// grid holds it once (GameEventSpawn is idempotent per guid), so the
	// second row is dropped here.
	seenGUIDs := make(map[uint32]struct{})
	spawns := make([]creatureSpawn, 0)
	count := 0
	for rows.Next() {
		var guid, entry, mapID, model, faction, npcFlags, unitFlags, dynamicFlags, level, health, regenerateHealth, mana, attackTime, rangedAttack, mount, bytes1, bytes2, emote, visDistType, item1, item2, item3, flagsExtra, typeFlags, equipmentID int64
		var x, y, z, orientation, scale, hoverHeight, walkSpeed, runSpeed float64
		if err := rows.Scan(&guid, &entry, &mapID, &x, &y, &z, &orientation, &model, &faction, &npcFlags, &unitFlags, &dynamicFlags, &level, &health, &regenerateHealth, &mana, &scale, &hoverHeight, &walkSpeed, &runSpeed, &attackTime, &rangedAttack, &mount, &bytes1, &bytes2, &emote, &visDistType, &item1, &item2, &item3, &flagsExtra, &typeFlags, &equipmentID); err != nil {
			return nil, count, err
		}
		if _, dup := seenGUIDs[uint32(guid)]; dup {
			continue
		}
		seenGUIDs[uint32(guid)] = struct{}{}
		visRange := distance
		if override, ok := visibilityDistanceOverride(uint8(visDistType)); ok {
			visRange = override
		} else if s.creatureScriptFarVisible(state.Map, state.InstanceID, uint32(guid), uint32(entry)) {
			visRange = maxVisibilityDistance
		}
		if math.Hypot(x-float64(state.X), y-float64(state.Y)) > visRange || !validMovementPosition(float32(x), float32(y), float32(z), float32(orientation)) {
			continue
		}
		spawn := creatureSpawn{GUID: uint32(guid), Entry: uint32(entry), Map: uint32(mapID), X: float32(x), Y: float32(y), Z: float32(z), Orientation: normalizeOrientation(float32(orientation)), Model: uint32(model), Faction: uint32(faction), NPCFlags: uint32(npcFlags), UnitFlags: uint32(unitFlags), DynamicFlags: uint32(dynamicFlags), Level: uint32(level), Health: uint32(health), RegenerateHealth: regenerateHealth != 0, Mana: uint32(mana), Scale: float32(scale), HoverHeight: float32(hoverHeight), WalkSpeed: float32(walkSpeed), RunSpeed: float32(runSpeed), AttackTime: uint32(attackTime), RangedAttack: uint32(rangedAttack), Mount: uint32(mount), Bytes1: uint32(bytes1), Bytes2: uint32(bytes2), Emote: uint32(emote), VisibilityDistanceType: uint8(visDistType), Item1: uint32(item1), Item2: uint32(item2), Item3: uint32(item3), EquipmentID: int32(equipmentID), FlagsExtra: uint32(flagsExtra), TypeFlags: uint32(typeFlags)}
		if over, ok := modelEquipOverrides[spawn.GUID]; ok {
			applyGameEventModelEquip(&spawn, over)
		}
		spawns = append(spawns, spawn)
		count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, count, err
	}
	transportSpawns := filterNewTransportCreaturePassengers(observer, s.nearbyTransportCreaturePassengers(state, distance))
	spawns = append(spawns, transportSpawns...)
	count += len(transportSpawns)
	if count == 0 {
		return nil, 0, nil
	}
	updates := protocol.NewUpdateData()
	for index := range spawns {
		stats := s.loadCreatureStats(ctx, spawns[index].Entry)
		spawns[index].BoundingRadius, spawns[index].CombatReach, spawns[index].MaxHealth = stats.BoundingRadius, stats.CombatReach, stats.MaxHealth
		spawns[index].Health = creatureSpawnHealth(spawns[index].RegenerateHealth, spawns[index].Health, stats.MaxHealth, s.creatureRankHealthMod(stats.Rank))
		if _, eventEquip := modelEquipOverrides[spawns[index].GUID]; !eventEquip {
			s.resolveRandomEquipment(ctx, &spawns[index])
		}
		s.applyCreatureMotionToSpawn(state, &spawns[index])
		if s.creatureCorpseRemoved(spawns[index].GUID, state.Map, state.InstanceID) {
			count--
			continue
		}
		if s.spawnGroupHiddenFromSweep(ctx, state.Map, state.InstanceID, spawnTypeCreature, spawns[index].GUID) {
			count--
			continue
		}
		if !s.creatureSpawnGridVisible(state, &spawns[index], observer, seesHidden, isGhost) {
			count--
			continue
		}
		updates.AddUpdateBlock(buildCreatureUpdate(ctx, spawns[index], observer, false))
	}
	packet, err := updates.BuildPacket(s.compressionLevel())
	return packet, count, err
}

// creatureSpawnAlwaysVisibleFor is Unit::IsAlwaysVisibleFor
// (Unit.cpp:8615-8638) over a spawn row's live owner/charmer overlay:
// the charmer-or-owner seer, or a player seer the player owner is
// group-visible for. It runs ahead of the distance/GM/ghost/detect
// legs in CanSeeOrDetect (Object.cpp:1581), so the grid filters below
// exempt it from the script-hidden, ghost and detect arms (phase
// already ran in the query).
func (s *Server) creatureSpawnAlwaysVisibleFor(observer *session, spawn *creatureSpawn) bool {
	if observer == nil || spawn == nil {
		return false
	}
	charmerOrOwner := spawn.CharmerGUID
	if charmerOrOwner == 0 {
		charmerOrOwner = spawn.OwnerGUID
	}
	if charmerOrOwner != 0 && charmerOrOwner == observer.playerGUID {
		return true
	}
	if spawn.OwnerGUID != 0 {
		if os := s.findSessionByGUID(spawn.OwnerGUID); os != nil && os.player != nil {
			return s.isGroupVisibleFor(observer, os)
		}
	}
	return false
}

// creatureSpawnGridVisible runs the per-row CanSeeOrDetect tail for
// the nearby-creature rebuild: script-hidden (GM value), ghost leg,
// and CanDetect (stalked/invisibility/stealth) — with the
// IsAlwaysVisibleFor exemption ahead of all three.
func (s *Server) creatureSpawnGridVisible(state playerState, spawn *creatureSpawn, observer *session, seesHidden, isGhost bool) bool {
	alwaysVisible := s.creatureSpawnAlwaysVisibleFor(observer, spawn)
	if !alwaysVisible && !seesHidden && s.creatureScriptHidden(state.Map, state.InstanceID, spawn.GUID, spawn.Entry) {
		return false
	}
	if !alwaysVisible && isGhost && !seesHidden && !s.creatureVisibleToGhostSeer(state, spawn) {
		return false
	}
	if !alwaysVisible && observer != nil {
		if motion := s.findCreatureMotion(state.Map, state.InstanceID, creatureWorldGUID(spawn.GUID, spawn.Entry)); motion != nil &&
			!s.playerSeerCanDetectCreature(observer, motion) {
			return false
		}
	}
	return true
}

// creatureVisibleToGhostSeer judges one nearby-creature row for a ghost
// seer (Object.cpp:1584-1601 corpse leg, 1632-1647 ghost leg). Ghost-visible
// classes pass outright (Creature.cpp:1142, 1174-1177): spirit healers/guides
// (live npcflag 0xC000), flags_extra CREATURE_FLAG_EXTRA_GHOST_VISIBILITY
// (0x400), and type_flags CREATURE_TYPE_FLAG_GHOST_VISIBLE (0x2, the
// ALIVE|GHOST class). An ALIVE-only row reaches the ghost only through the
// corpse leg: the seer's corpse within sight range of both the seer and the
// creature (2D, IsWithinDist with is3D=false). The sight-range skip C++ pairs
// with the leg (corpseCheck bypassing the viewpoint distance check) is NOT
// ported, as on the player path: the row already passed the seer-target
// distance gate, and dropping it would send creatures up to twice the range.
func (s *Server) creatureVisibleToGhostSeer(state playerState, spawn *creatureSpawn) bool {
	if spawn == nil {
		return false
	}
	if spawn.FlagsExtra&0x400 != 0 || spawn.NPCFlags&0xC000 != 0 || spawn.TypeFlags&0x2 != 0 {
		return true
	}
	if !state.hasCorpse {
		return false
	}
	sightRange := s.visibilityRangeForMap(state.Map)
	if override, ok := visibilityDistanceOverride(spawn.VisibilityDistanceType); ok {
		sightRange = override
	} else if s.creatureScriptFarVisible(state.Map, state.InstanceID, spawn.GUID, spawn.Entry) {
		sightRange = maxVisibilityDistance
	}
	if sightRange <= 0 {
		return false
	}
	return math.Hypot(float64(state.corpseX-state.X), float64(state.corpseY-state.Y)) <= sightRange &&
		math.Hypot(float64(state.corpseX-spawn.X), float64(state.corpseY-spawn.Y)) <= sightRange
}

// creatureScriptHidden reports the Unit::SetVisible script override
// (motion.ScriptHidden, Unit.cpp:8656): a hidden creature is visible to GM
// seers only (SERVERSIDE_VISIBILITY_GM, SEC_GAMEMASTER).
func (s *Server) creatureScriptHidden(mapID, instanceID uint32, guid, entry uint32) bool {
	if s == nil {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, creatureWorldGUID(guid, entry)); motion != nil {
		return motion.ScriptHidden
	}
	return false
}

// creatureScriptFarVisible reports the WorldObject::SetFarVisible script
// override (motion.FarVisible, Object.cpp:1049-1055).
func (s *Server) creatureScriptFarVisible(mapID, instanceID uint32, guid, entry uint32) bool {
	if s == nil {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, creatureWorldGUID(guid, entry)); motion != nil {
		return motion.FarVisible
	}
	return false
}

// anyFarVisibleCreature reports whether any creature motion on the given
// map/instance currently carries the far-visible script override. Used to
// widen the nearby-creature bounding-box prefilter to
// MAX_VISIBILITY_DISTANCE (the WorldObject::GetVisibilityRange twin,
// Object.cpp:1515-1522).
func (s *Server) anyFarVisibleCreature(mapID, instanceID uint32) bool {
	if s == nil {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion != nil && motion.FarVisible {
			return true
		}
	}
	return false
}

// maxVisibilityDistanceOverrideForMap returns the widest creature_addon /
// creature_template_addon visibilityDistanceType override among creature
// rows on the map, mapped through the VisibilityDistances table
// (ObjectDefines.h:28-37, Object.cpp:58-66; Creature.cpp:2675-2676), or 0
// when no row carries one. The guid addon wins over the template addon
// per row, matching the whole-row CASE in buildNearbyCreatureUpdates
// (Creature::GetCreatureAddon precedence, Creature.cpp:2611-2621).
// Cached per map: addon rows are static for the life of the process (no
// runtime mutation path), and the sweep runs on every player move. A
// query failure (missing addon tables on a minimal DB) caches 0, matching
// the fallback sweep's no-override per-row behavior.
func (s *Server) maxVisibilityDistanceOverrideForMap(ctx context.Context, mapID uint32) float64 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	s.visOverrideMu.Lock()
	defer s.visOverrideMu.Unlock()
	if s.visOverrideMax == nil {
		s.visOverrideMax = make(map[uint32]float64)
	}
	if max, ok := s.visOverrideMax[mapID]; ok {
		return max
	}
	var maxType int64
	err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(CASE WHEN COALESCE(ca.visibilityDistanceType, cta.visibilityDistanceType, 0) BETWEEN 1 AND 5 THEN COALESCE(ca.visibilityDistanceType, cta.visibilityDistanceType, 0) ELSE 0 END), 0)
		FROM creature AS c
		LEFT JOIN creature_addon AS ca ON ca.guid = c.guid
		LEFT JOIN creature_template_addon AS cta ON cta.entry = c.id
		WHERE c.map = ?`, mapID).Scan(&maxType)
	max := 0.0
	if err == nil {
		if override, ok := visibilityDistanceOverride(uint8(maxType)); ok {
			max = override
		}
	}
	s.visOverrideMax[mapID] = max
	return max
}

// applyCreatureTransportToSpawn overlays the live vehicle-seat transport
// leg onto a create spawn: a creature seated on a vehicle carries
// MOVEMENTFLAG_ONTRANSPORT with the base GUID, seat offsets and seat id
// in its movement info (VehicleJoinEvent::Execute, Vehicle.cpp:865-869;
// Unit::BuildMovementPacket writes guid/offset/time/seat), but the sweep
// spawn only ever stamps TransportGUID for GO-transport passengers, so a
// late observer saw the seated creature unattached at world coords with
// seat -1. The motion stamp (stampCreatureVehicleTransport) is the live
// record; VehicleGUID gates it so a GO passenger's motion transport leg
// (relocateTransportCreatureMotions, seat unset) never overwrites the
// frame leg.
func applyCreatureTransportToSpawn(spawn *creatureSpawn, motion *creatureMotion) {
	if spawn == nil || motion == nil || motion.VehicleGUID == 0 || motion.TransportGUID == 0 {
		return
	}
	spawn.TransportGUID = motion.TransportGUID
	spawn.TransportX, spawn.TransportY, spawn.TransportZ, spawn.TransportO = motion.TransportX, motion.TransportY, motion.TransportZ, motion.TransportO
	spawn.TransportSeat = motion.TransportSeat
	spawn.transportSeatKnown = true
}

// seedCreaturePvPByte is the Creature::InitEntry SetPvP seed
// (Creature.cpp:615-616): byte 1 of UNIT_FIELD_BYTES_2 takes
// UNIT_BYTE2_FLAG_PVP exactly when the faction template carries
// FACTION_TEMPLATE_FLAG_PVP (0x800, DBCEnums.h:319). The addon strip in
// applyCreatureMotionToSpawn zeroes byte 1 and only a script/engine
// PVPFlagsKnown overlay re-applied it, so PvP-flagged faction creatures
// (city guards, PvP quest NPCs) created unflagged. A known motion value
// wins (charm/FFA/sanctuary writes); otherwise the seed also stamps the
// motion so IsPvPFlagged reads it. spawn.Faction is the post-overlay
// live faction, which the sweep re-affirms from the template row unless
// a script set it — the C++ seed reads the template faction at
// InitEntry, so a scripted pre-create SetFaction is the documented
// delta.
func (s *Server) seedCreaturePvPByte(spawn *creatureSpawn, motion *creatureMotion) {
	if s == nil || spawn == nil {
		return
	}
	if motion != nil && motion.PVPFlagsKnown {
		spawn.Bytes2 = (spawn.Bytes2 & 0xFFFF00FF) | uint32(motion.PVPFlags)<<8
		spawn.pvpFlagsKnown = true
		return
	}
	if s.Data == nil || spawn.Faction == 0 {
		return
	}
	tpl, found, err := s.Data.FactionTemplate(spawn.Faction)
	if err != nil || !found || tpl.Flags&0x00000800 == 0 {
		return
	}
	spawn.Bytes2 = (spawn.Bytes2 & 0xFFFF00FF) | uint32(pvpFlagPvP)<<8
	spawn.pvpFlagsKnown = true
	if motion != nil {
		motion.PVPFlags |= pvpFlagPvP
		motion.PVPFlagsKnown = true
	}
}

func (s *Server) applyCreatureMotionToSpawn(state playerState, spawn *creatureSpawn) {
	if s == nil || spawn == nil {
		return
	}
	// The sweep/transport queries carry the raw addon bytes2, but C++
	// LoadCreaturesAddon (Creature.cpp:2656-2668) applies only byte 0
	// (sheath), never sets byte 1, and forces bytes 2/3 to 0 — strip
	// bytes 1-3 here so no create block sends them. The live sheath /
	// PVP overlays below re-apply bytes 0/1 afterwards. Placed before
	// the transport early return so passengers are covered too.
	spawn.Bytes2 &= 0xFF
	if spawn.TransportGUID != 0 {
		// Transport passengers keep frame-computed positions (the tick
		// relocates them from the current frame, fresher than the motion
		// record), but health/flags/faction must still come from the live
		// motion: the streaming paths otherwise build create blocks from
		// static spawn health, so a killed passenger reappears alive to
		// every late observer. C++ keeps the corpse in _staticPassengers
		// until RemoveCorpse (Transport.cpp RemovePassenger, Object.cpp
		// removal arm), sliding at health 0; buildCreatureUpdate forces
		// the lootable flag when Health == 0.
		if motion := s.findCreatureMotion(state.Map, state.InstanceID, creatureWorldGUID(spawn.GUID, spawn.Entry)); motion != nil {
			spawn.Health, spawn.DynamicFlags, spawn.Faction = motion.Health, motion.DynamicFlags, motion.Faction
			// UNIT_FLAG_PET_IN_COMBAT derives at build time
			// (unitPetInCombatFlag): creature owners and pets carry it
			// on the create block like players do.
			spawn.UnitFlags = foldPetInCombatFlag(motion.UnitFlags, s.unitPetInCombatFlag(state.Map, state.InstanceID, motion.GUID, motion))
			spawn.CreatedByGUID = motion.CreatedByGUID
			spawn.CreatedBySpell = motion.CreatedBySpell
			spawn.OwnerGUID = motionOwnerGUID(motion)
			if motion.Charmed {
				spawn.CharmerGUID = motion.CharmerGUID
			}
			spawn.PowerType, spawn.UnitClass = motion.PowerType, motion.UnitClass
			spawn.Powers, spawn.MaxPowers = motion.Powers, motion.MaxPowers
			spawn.powerKnown = true
			if motion.VirtualItemsKnown {
				// Live UNIT_VIRTUAL_ITEM_SLOT_ID values (Creature::LoadEquipment,
				// Creature.cpp:1791-1817): a scripted equip must reach late
				// observers, not just the DB row.
				spawn.Item1, spawn.Item2, spawn.Item3 = motion.VirtualItems[0], motion.VirtualItems[1], motion.VirtualItems[2]
			}
			applyCreatureTransportToSpawn(spawn, motion)
			s.seedCreaturePvPByte(spawn, motion)
		} else {
			s.seedCreaturePvPByte(spawn, nil)
		}
		return
	}
	if motion := s.findCreatureMotion(state.Map, state.InstanceID, creatureWorldGUID(spawn.GUID, spawn.Entry)); motion != nil {
		spawn.X, spawn.Y, spawn.Z, spawn.Orientation = motion.X, motion.Y, motion.Z, motion.Orientation
		spawn.Health, spawn.DynamicFlags, spawn.Faction = motion.Health, motion.DynamicFlags, motion.Faction
		// UNIT_FLAG_PET_IN_COMBAT derives at build time
		// (unitPetInCombatFlag): creature owners and pets carry it on
		// the create block like players do.
		spawn.UnitFlags = foldPetInCombatFlag(motion.UnitFlags, s.unitPetInCombatFlag(state.Map, state.InstanceID, motion.GUID, motion))
		spawn.CreatedByGUID = motion.CreatedByGUID
		spawn.CreatedBySpell = motion.CreatedBySpell
		spawn.OwnerGUID = motionOwnerGUID(motion)
		if motion.Charmed {
			spawn.CharmerGUID = motion.CharmerGUID
		}
		// Live power carriage: a SetPowerType/UpdateDisplayPower type
		// (vehicle, pet, script) must survive visibility re-entry;
		// the static spawn row only knows mana.
		spawn.PowerType, spawn.UnitClass = motion.PowerType, motion.UnitClass
		spawn.Powers, spawn.MaxPowers = motion.Powers, motion.MaxPowers
		spawn.powerKnown = true
		if motion.VirtualItemsKnown {
			// Live UNIT_VIRTUAL_ITEM_SLOT_ID values (Creature::LoadEquipment,
			// Creature.cpp:1791-1817): a scripted equip must reach late
			// observers, not just the DB row.
			spawn.Item1, spawn.Item2, spawn.Item3 = motion.VirtualItems[0], motion.VirtualItems[1], motion.VirtualItems[2]
		}
		if motion.EntryOverride && motion.Entry != spawn.Entry {
			// A scripted UpdateEntry transform re-seated the motion on a
			// new template (Creature::UpdateEntry, Creature.cpp:552): the
			// create block must carry the NEW entry so late-joining
			// clients resolve the name/model from the right template,
			// while the raw GUID keeps the original entry embedded —
			// C++ fixes the GUID at Object::Create and only SetEntry
			// changes (InitEntry, Creature.cpp:486). Level/health/attack
			// time/scale come from the new template's seated values
			// (loadCreatureStats above used the DB row's entry).
			spawn.Entry = motion.Entry
			spawn.RawGUID = motion.GUID
			spawn.Level = motion.Level
			spawn.MaxHealth = motion.MaxHealth
			spawn.AttackTime = motion.AttackTime
			spawn.Scale = motion.BaseScale
			spawn.CombatReach = motion.CombatReach
		}
		if motion.NPCFlagsKnown {
			// A Lua arm overrode the live NPC flags (SetNPCFlags /
			// SetFlag(82) / RemoveFlag(82)): the spawn must carry the live
			// value, not the DB-template row, or the next rebuild would
			// clobber it. Untouched creatures keep the DB/game-event value.
			spawn.NPCFlags = motion.NPCFlags
		}
		if motion.EmoteStateKnown {
			spawn.Emote = motion.EmoteState
			spawn.emoteStateKnown = true
		}
		if motion.bytes1CacheKnown {
			// The seeded template bytes1 carries bytes 2/3 (vis flag /
			// anim tier) the stand-state arm below would drop; byte 0
			// stays the live stand state when a script set one. For DB
			// spawns this is identity with the sweep query's whole-row
			// bytes1; for summons it is the only path those bytes take.
			spawn.Bytes1 = motion.bytes1Cache
			if motion.StandStateKnown {
				spawn.Bytes1 = (spawn.Bytes1 & 0xFFFFFF00) | uint32(motion.StandState)
			}
			spawn.standStateKnown = true
		} else if motion.StandStateKnown {
			spawn.Bytes1 = (spawn.Bytes1 & 0xFFFFFF00) | uint32(motion.StandState)
			spawn.standStateKnown = true
		}
		if motion.SheathStateKnown {
			spawn.Bytes2 = (spawn.Bytes2 & 0xFFFFFF00) | uint32(motion.SheathState)
			spawn.sheathStateKnown = true
		}
		s.seedCreaturePvPByte(spawn, motion)
		applyCreatureTransportToSpawn(spawn, motion)
		if motion.ShapeshiftFormKnown {
			// Unit::SetShapeshiftForm byte (Unit.cpp:9159): the live
			// MOD_SHAPESHIFT form rides byte 3 over the addon strip
			// above, which forced it 0 (Creature.cpp:2668).
			spawn.Bytes2 = (spawn.Bytes2 & 0x00FFFFFF) | uint32(motion.ShapeshiftForm)<<24
			spawn.shapeshiftFormKnown = true
		}
		if motion.ScriptTargetKnown {
			// A Lua arm overrode the visual target (SetTarget): the spawn
			// must carry the live value, not the default empty field, or
			// the next rebuild would resurrect a stale stare target (or
			// drop a live one).
			spawn.ScriptTargetGUID = motion.ScriptTargetGUID
			spawn.targetKnown = true
		}
		if motion.MountKnown {
			spawn.Mount = motion.Mount
			spawn.mountKnown = true
		}
		spawn.NativeModel = motion.NativeDisplayID
		if motion.DisplayGenderKnown {
			spawn.Gender, spawn.genderKnown = motion.DisplayGender, true
		}
		if motion.DisplayIDKnown {
			// A Lua arm overrode the live display model (SetDisplayId): the
			// spawn must carry the live value, not the DB-template row, or
			// the next rebuild would clobber it (the EmoteState/StandState
			// precedent). Radius/reach are the morphed model's, not the
			// template's.
			spawn.Model = motion.DisplayID
			if motion.BoundingRadius != 0 {
				spawn.BoundingRadius = motion.BoundingRadius
			}
			if motion.CombatReach != 0 {
				spawn.CombatReach = motion.CombatReach
			}
		}
		if motion.ScriptScaleKnown {
			// A Lua arm overrode the live object scale (SetScale): the
			// spawn must carry the live value, not the template row, or
			// the RecalculateObjectScale twin below would clobber it (and
			// the aura fold applies on top of the script base).
			spawn.Scale = motion.ScriptScale
			spawn.scaleKnown = true
		}
	} else {
		s.seedCreaturePvPByte(spawn, nil)
	}
}

func filterNewTransportCreaturePassengers(observer *session, spawns []creatureSpawn) []creatureSpawn {
	if observer == nil {
		return spawns
	}
	visible := make([]creatureSpawn, 0, len(spawns))
	for _, spawn := range spawns {
		guid := spawn.RawGUID
		if guid == 0 {
			guid = creatureWorldGUID(spawn.GUID, spawn.Entry)
		}
		if !observer.markTransportPassengerVisible(guid, spawn.TransportGUID) {
			continue
		}
		// Grid-stream phase leg (Object.cpp:1659-1662): DB rows are
		// SQL-gated by the phase predicate, but transport passengers
		// are appended unchecked. A passenger whose stamped phase
		// (loadTransportPassengers c.phaseMask, 0 read as
		// PHASEMASK_NORMAL) misses the observer's phase is dropped
		// after marking, like the ghost filter in
		// buildNearbyCreatureUpdates below; the transport update tick
		// reconciles the mark (clear + out-of-range, then re-mark and
		// create when the gate passes).
		passengerPhase := spawn.PhaseMask
		if passengerPhase == 0 {
			passengerPhase = 1
		}
		if passengerPhase&observer.currentPlayerPhaseMask() == 0 {
			continue
		}
		visible = append(visible, spawn)
	}
	return visible
}

// spellClickFitsUserType is SpellClickInfo::IsFitToRequirements
// (ObjectMgr.cpp:194-224) for a player clicker: FRIEND (1) is
// IsFriendlyTo, RAID (2) is IsInRaidWith (same group, any subgroup),
// PARTY (3) is IsInPartyWith (same subgroup) — the two group arms are
// distinct and must not collapse (SharedDefines.h:714-718). Every arm
// resolves against the clickee's summoner when the clickee is a summon
// (TempSummon::GetSummonerUnit, TemporarySummon.cpp:48-53), else the
// clickee itself; a summoner that no longer resolves to a live unit
// (despawned, or a gameobject summoner, whose ToUnit is null) falls
// back to the clickee, as C++'s null summoner does. Go has no
// immutable m_summonerGUID: CreatedByGUID is the funnel's summoner
// stamp (summonTempCreature) and survives a later charm, unlike
// OwnerGUID, so it is the summoner twin — a script SetCreatorGUID
// override therefore also moves this gate, the documented delta.
// Pets carry no CreatedByGUID stamp, so a minion/guardian shape falls
// back to OwnerGUID (Minion::InitStats sets creator = owner,
// TemporarySummon.cpp:356). The group arms ride unitInGroupWith, so
// both sides still resolve through GetCharmerOrOwnerOrSelf
// (Unit.cpp:12126/12155): a clicker's own summon, pet or charmed unit
// passes every userType. userType 0 (ANY) and >= SPELL_CLICK_USER_MAX
// (4, stored despite the load error) pass, the C++ default arm.
func (s *session) spellClickFitsUserType(motion *creatureMotion, creatureGUID uint64, creatureFaction uint32, userType uint32) bool {
	if s == nil || s.player == nil || s.server == nil {
		return false
	}
	requirementGUID := creatureGUID
	faction := creatureFaction
	if motion != nil {
		requirementGUID = motion.GUID
		if faction == 0 {
			faction = motion.Faction
		}
		if motion.IsTempSummon || motion.IsMinion || motion.IsGuardian {
			summonerGUID := motion.CreatedByGUID
			if summonerGUID == 0 {
				summonerGUID = motion.OwnerGUID
			}
			if summonerGUID != 0 && summonerGUID != motion.GUID {
				// GetSummonerUnit resolves on the clickee's map only
				// (ObjectAccessor::GetWorldObject): a summoner player
				// who left the map/instance reads as no summoner.
				summonerLive := true
				if ts := s.server.findSessionByGUID(summonerGUID); ts != nil && ts.player != nil && (ts.player.Map != s.player.Map || ts.player.InstanceID != s.player.InstanceID) {
					summonerLive = false
				}
				if guid, _, _ := s.server.groupWithEndpoint(s.player.Map, s.player.InstanceID, summonerGUID); summonerLive && guid != 0 {
					requirementGUID = summonerGUID
					if ts := s.server.findSessionByGUID(summonerGUID); ts != nil && ts.player != nil {
						faction = ts.effectiveFactionTemplate(ts.player.Race)
					} else if sm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, summonerGUID); sm != nil {
						faction = sm.Faction
					}
				}
			}
		}
	}
	switch userType {
	case 1: // SPELL_CLICK_USER_FRIEND
		player := playerPos{Race: s.player.Race, Class: s.player.Class, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
		return s.server.isFriendlyFaction(faction, player)
	case 2: // SPELL_CLICK_USER_RAID
		return requirementGUID != 0 && s.server.unitIsInRaidWith(s.player.Map, s.player.InstanceID, s.playerGUID, requirementGUID)
	case 3: // SPELL_CLICK_USER_PARTY
		return requirementGUID != 0 && s.server.unitIsInPartyWith(s.player.Map, s.player.InstanceID, s.playerGUID, requirementGUID)
	}
	return true
}

// canSeeSpellClickOnCreature mirrors Player::CanSeeSpellClickOn (Player.cpp:25749-25762):
// the UNIT_NPC_FLAG_SPELLCLICK bit is only sent to a player when the creature
// carries the flag, at least one npc_spellclick_spells row exists for its
// entry, and every row fits SpellClickInfo::IsFitToRequirements
// (ObjectMgr.cpp:194) — the userType gate plus the ConditionMgr spell-click
// conditions. A requirements failure on any row fails the whole check at
// once, but a conditions failure only skips that row (Player.cpp:25760-25765).
// userType rows above SPELL_CLICK_USER_MAX are still stored at DB load
// (ObjectMgr.cpp:8320-8330 logs the row but has no continue) and fall
// through IsFitToRequirements' default arm as ANY.
func (s *session) canSeeSpellClickOnCreature(ctx context.Context, clickEntry uint32, creatureFaction uint32, creatureGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT spell_id, user_type FROM npc_spellclick_spells WHERE npc_entry = ?", clickEntry)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var spellID, userType uint32
		if err := rows.Scan(&spellID, &userType); err != nil || spellID == 0 {
			continue
		}
		// SpellClickInfo::IsFitToRequirements (ObjectMgr.cpp:194-224)
		// via spellClickFitsUserType: RAID and PARTY are distinct arms
		// resolving against the clickee's summoner.
		if !s.spellClickFitsUserType(s.findCreatureMotion(creatureGUID), creatureGUID, creatureFaction, userType) {
			return false
		}
		// A conditions failure skips only this row; a later row may
		// still pass (Player.cpp:25763-25765).
		if meets, err := s.meetSpellClickConditions(ctx, clickEntry, spellID, creatureGUID); err != nil || !meets {
			continue
		}
		return true
	}
	return false
}

// createObjectUpdateType is Object::BuildCreateUpdateBlockForPlayer's
// update-type arm (Object.cpp:193): CREATE_OBJECT2 only inside the
// Map::AddToMap IsNewObject window (Map.cpp:676-678, the OnCreate
// broadcast); every later create — nearby streaming, respawn
// visibility refresh, player/item creates — is CREATE_OBJECT.
func createObjectUpdateType(isNew bool) uint8 {
	if isNew {
		return protocol.UpdateCreateObject2
	}
	return protocol.UpdateCreateObject
}

func buildCreatureUpdate(ctx context.Context, spawn creatureSpawn, observer *session, isNew bool) []byte {
	values := make([]uint32, creatureValuesCount)
	rawGUID := spawn.RawGUID
	if rawGUID == 0 {
		rawGUID = creatureWorldGUID(spawn.GUID, spawn.Entry)
	}
	values[0] = uint32(rawGUID)
	values[1] = uint32(rawGUID >> 32)
	values[2] = creatureTypeMask
	values[objectFieldEntry] = spawn.Entry
	values[unitFieldHealth] = spawn.Health
	values[unitFieldLevel] = maxUint32(spawn.Level, 1)
	values[unitFieldFaction] = spawn.Faction
	if spawn.Item1 != 0 {
		values[unitVirtualItemSlotID] = spawn.Item1
	}
	if spawn.Item2 != 0 {
		values[unitVirtualItemSlotID+1] = spawn.Item2
	}
	if spawn.Item3 != 0 {
		values[unitVirtualItemSlotID+2] = spawn.Item3
	}
	values[unitFieldFlags] = spawn.UnitFlags
	// Unit::BuildValuesUpdate (Unit.cpp:13874-13880): Gamemasters should
	// always be able to select units — the UNIT_FLAG_NOT_SELECTABLE bit
	// is stripped for GM observers.
	if observer != nil && sessionIsGameMasterOn(observer) {
		values[unitFieldFlags] &^= unitFlagNotSelectable
	}
	values[unitFieldFlags2] = spawn.UnitFlags2
	values[unitFieldDynamicFlags] = spawn.DynamicFlags
	values[unitFieldCreatedBy] = uint32(spawn.CreatedByGUID)
	values[unitFieldCreatedBy+1] = uint32(spawn.CreatedByGUID >> 32)
	values[unitFieldSummonedBy] = uint32(spawn.OwnerGUID)
	values[unitFieldSummonedBy+1] = uint32(spawn.OwnerGUID >> 32)
	values[unitFieldCharmedBy] = uint32(spawn.CharmerGUID)
	values[unitFieldCharmedBy+1] = uint32(spawn.CharmerGUID >> 32)
	values[unitFieldCreatedBySpell] = spawn.CreatedBySpell
	values[unitModCastSpeed] = math.Float32bits(1)
	if spawn.Health == 0 {
		values[unitFieldDynamicFlags] |= unitDynFlagLootable
	}
	// UNIT_DYNAMIC_FLAGS arm (Unit.cpp:13908-13931) on the create path:
	// stored TAPPED bits strip and rebuild from the loot recipient,
	// LOOTABLE masks per viewer via Player::isAllowedToLoot, and
	// TRACK_UNIT strips here (the stalked fold below re-adds it only
	// for the aura's caster).
	values[unitFieldDynamicFlags] &^= unitDynFlagTapped | unitDynFlagTappedByPlayer | unitDynFlagTrackUnit
	if observer != nil && observer.server != nil && observer.player != nil {
		if motion := observer.server.findCreatureMotion(spawn.Map, observer.player.InstanceID, rawGUID); motion != nil {
			observer.server.motionMu.Lock()
			tapPlayer, tapGroup := motion.TapPlayerGUID, motion.TapGroupID
			observer.server.motionMu.Unlock()
			if tapPlayer != 0 || tapGroup != 0 {
				values[unitFieldDynamicFlags] |= unitDynFlagTapped
				if tapPlayer == observer.player.GUID || tapGroup != 0 && tapGroup == observer.groupID {
					values[unitFieldDynamicFlags] |= unitDynFlagTappedByPlayer
				}
			}
		}
		if values[unitFieldDynamicFlags]&unitDynFlagLootable != 0 &&
			!observer.server.creatureLootSparkleVisible(spawn.Map, observer.player.InstanceID, rawGUID, observer.player.GUID, observer.groupID, observer.hasPendingBind()) {
			values[unitFieldDynamicFlags] &^= unitDynFlagLootable
		}
	}
	values[unitFieldNPCFlags] = spawn.NPCFlags
	// Object::BuildValuesUpdateBlockForPlayer (Unit.cpp:13844-13850): the
	// UNIT_NPC_FLAG_SPELLCLICK bit is masked per observer via
	// Player::CanSeeSpellClickOn.
	if spawn.NPCFlags&unitNPCFlagSpellclick != 0 && observer != nil &&
		!observer.canSeeSpellClickOnCreature(ctx, spawn.Entry, spawn.Faction, rawGUID) {
		values[unitFieldNPCFlags] &^= unitNPCFlagSpellclick
	}
	// Creature::UpdateEntry (Creature.cpp:587-589): BASE and OFF both
	// take BaseAttackTime verbatim (no floor), RANGED RangeAttackTime.
	values[unitFieldAttackTime] = spawn.AttackTime
	values[unitFieldAttackTimeOffhand] = spawn.AttackTime
	values[unitFieldRangedAttackTime] = spawn.RangedAttack
	// The advertised fields carry the SCALED values in C++
	// (ApplyAttackTimePercentMod / ApplyCastTimePercentMod write the
	// fields, Unit.cpp:10847-10877): a late observer of a hasted/slowed
	// creature reads the live-aura fold, aura 9 on BASE_ATTACK only
	// (SpellAuraEffects.cpp:3980). Same observer key as the aura-state
	// and scale folds below; observer-less creates stay pristine and
	// the aura-change broadcast corrects observers on the next change.
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		key := creatureAuraKey{Map: observer.player.Map, InstanceID: observer.player.InstanceID, GUID: rawGUID}
		values[unitFieldAttackTime] = uint32(float64(spawn.AttackTime) * observer.server.creatureAttackTimeFactor(key))
		values[unitFieldAttackTimeOffhand] = uint32(float64(spawn.AttackTime) * observer.server.creatureAttackTimeFactorArm(key, true))
		values[unitFieldRangedAttackTime] = uint32(float64(spawn.RangedAttack) * observer.server.creatureRangedAttackTimeFactor(key))
		values[unitModCastSpeed] = math.Float32bits(float32(observer.server.creatureCastingSpeedCastFactor(key) * observer.server.creatureCombatSlowCastFactor(key)))
	}
	boundingRadius := spawn.BoundingRadius
	if boundingRadius <= 0 {
		boundingRadius = 0.306349
	}
	combatReach := spawn.CombatReach
	if combatReach <= 0 {
		combatReach = 1.5
	}
	values[unitFieldBoundingRadius] = math.Float32bits(boundingRadius)
	values[unitFieldCombatReach] = math.Float32bits(combatReach)
	values[unitFieldDisplayID] = spawn.Model
	// UNIT_FIELD_DISPLAYID arm (Unit.cpp:13882-13906): trigger
	// creatures show the first visible model to GM-mode observers.
	if observer != nil && sessionIsGameMasterOn(observer) && observer.server != nil && observer.player != nil {
		displayEntry, displayFlagsExtra := spawn.Entry, spawn.FlagsExtra
		if motion := observer.server.findCreatureMotion(spawn.Map, observer.player.InstanceID, rawGUID); motion != nil {
			displayEntry, displayFlagsExtra = observer.server.creatureDisplayTemplate(motion)
		}
		if displayFlagsExtra&creatureFlagExtraTrigger != 0 {
			values[unitFieldDisplayID] = observer.server.creatureFirstVisibleModel(displayEntry)
		}
	}
	values[unitFieldNativeDisplayID] = spawn.Model
	if spawn.NativeModel != 0 {
		values[unitFieldNativeDisplayID] = spawn.NativeModel
	}
	hoverHeight := spawn.HoverHeight
	if hoverHeight <= 0 {
		hoverHeight = 1
	}
	values[unitFieldHoverHeight] = math.Float32bits(hoverHeight)
	if spawn.Mount != 0 || spawn.mountKnown {
		values[unitFieldMountDisplayID] = spawn.Mount
	}
	if spawn.Bytes1 != 0 || spawn.standStateKnown {
		values[unitFieldBytes1] = spawn.Bytes1
	}
	// AuraEffect::HandleAuraUntrackable (SpellAuraEffects.cpp:2521-2537) on
	// creatures: UNIT_STAND_FLAGS_UNTRACKABLE on the UNIT_FIELD_BYTES_1
	// vis-flag byte (UNIT_BYTES_1_OFFSET_VIS_FLAG = 2, bits 16-23), as a live
	// fold over the creature's auras like the scale fold above. The C++
	// remove leg's HasAuraType gate is the same live-set check.
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 &&
		observer.server.creatureHasAuraType(creatureAuraKey{Map: observer.player.Map, InstanceID: observer.player.InstanceID, GUID: rawGUID}, spellAuraUntrackable) {
		values[unitFieldBytes1] |= uint32(unitStandFlagUntrackable) << 16
	}
	// AuraEffect::HandleAuraModStalked (SpellAuraEffects.cpp) on creatures: a
	// live 68-effect aura sets UNIT_DYNFLAG_TRACK_UNIT in the dynamic flags
	// (Hunter's Mark etc.), cleared behind the HasAuraType gate on remove —
	// a live fold over the same set is the equivalent check. The C++
	// UpdateObjectVisibility arm (Unit.cpp:13926-13929) strips the flag per
	// target unless the target IS the aura's caster
	// (HasAuraTypeWithCaster, :4672), so the gate is the observer's GUID,
	// not a plain type check — every nearby player used to see the track
	// marker. The player-target arm rides buildPlayerUpdate's dynamic
	// rebuild.
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 &&
		observer.server.creatureHasAuraTypeWithCaster(creatureAuraKey{Map: observer.player.Map, InstanceID: observer.player.InstanceID, GUID: rawGUID}, spellAuraModStalked, observer.player.GUID) {
		values[unitFieldDynamicFlags] |= unitDynFlagTrackUnit
	}
	// AuraEffect::HandleAuraEmpathy (SpellAuraEffects.cpp:4792-4806)
	// on the create path: UNIT_DYNFLAG_SPECIALINFO folds in for every
	// observer of an empathy-carrying beast, and the SPECIAL_INFO
	// rows (damage range, resistances) populate for the aura's
	// caster, forced even at zero (Unit.cpp:13827-13840).
	empathyObserver := false
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		values[unitFieldDynamicFlags] = observer.server.creatureDynamicFlagsSpecialInfo(spawn.Map, observer.player.InstanceID, rawGUID, values[unitFieldDynamicFlags])
		if observer.server.creatureEmpathyViewer(spawn.Map, observer.player.InstanceID, rawGUID, observer.player.GUID) {
			empathyObserver = true
			if motion := observer.server.findCreatureMotion(spawn.Map, observer.player.InstanceID, rawGUID); motion != nil {
				for index, value := range observer.server.creatureOwnerNotifyFields(motion) {
					if creatureSpecialInfoIndex(index) {
						values[index] = value
					}
				}
			}
		}
	}
	if spawn.Emote != 0 || spawn.emoteStateKnown {
		values[unitNPCEmoteState] = spawn.Emote
	}
	if spawn.Bytes2 != 0 || spawn.sheathStateKnown || spawn.pvpFlagsKnown || spawn.shapeshiftFormKnown {
		values[unitFieldBytes2] = spawn.Bytes2
	}
	// BYTES_2/FACTIONTEMPLATE arm (Unit.cpp:13933-13952) on the create
	// path: a player-controlled creature pretends to a same-raid
	// viewer's faction when AllowTwoSideInteractionGroup is on.
	if observer != nil && observer.server != nil && observer.player != nil {
		createFields := map[int]uint32{unitFieldFaction: values[unitFieldFaction], unitFieldBytes2: values[unitFieldBytes2]}
		if faction, bytes2, _, _, adjusted := observer.server.creatureFactionFieldsForViewer(spawn.Map, observer.player.InstanceID, rawGUID, observer.player.GUID, observer.groupID, createFields); adjusted {
			values[unitFieldFaction] = faction
			if spawn.Bytes2 != 0 || spawn.sheathStateKnown || spawn.pvpFlagsKnown || spawn.shapeshiftFormKnown {
				values[unitFieldBytes2] = bytes2
			}
		}
	}
	if spawn.ScriptTargetGUID != 0 || spawn.targetKnown {
		// UNIT_FIELD_TARGET is unwritten unless a script arm set it
		// (Unit::SetTarget); the known flag forces the field into the
		// update even when clearing back to empty.
		values[unitFieldTarget] = uint32(spawn.ScriptTargetGUID)
		values[unitFieldTarget+1] = uint32(spawn.ScriptTargetGUID >> 32)
	}
	if spawn.MaxHealth > 0 {
		values[unitFieldMaxHealth] = spawn.MaxHealth
	} else if spawn.Health > 0 {
		values[unitFieldMaxHealth] = spawn.Health
	} else {
		values[unitFieldMaxHealth] = maxUint32(spawn.Level*30, 100)
	}
	values[unitFieldHealth+1] = spawn.Mana
	values[unitFieldMaxPower1] = spawn.Mana
	if spawn.powerKnown {
		// UNIT_FIELD_BYTES_0 class/power bytes (strip-217 SetPowerType
		// broadcast shape) plus every live power pool, so a non-mana
		// creature recreates with its real bar instead of mana.
		values[unitFieldBytes0] = spawn.UnitClass<<8 | uint32(spawn.Gender)<<16 | spawn.PowerType<<24
		for i := 0; i < len(spawn.Powers); i++ {
			values[unitFieldPower1+i] = spawn.Powers[i]
			values[unitFieldMaxPower1+i] = spawn.MaxPowers[i]
		}
		if spawn.MaxPowers[0] == 0 && spawn.Mana != 0 {
			values[unitFieldHealth+1] = spawn.Mana
			values[unitFieldMaxPower1] = spawn.Mana
		}
	}
	// UNIT_FIELD_AURASTATE is per-viewer (Unit::BuildValuesUpdate,
	// Unit.cpp:13855-13858): per-caster bits only reach their caster.
	auraStateStored := false
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		key := creatureAuraKey{Map: observer.player.Map, InstanceID: observer.player.InstanceID, GUID: rawGUID}
		values[unitFieldAuraState] = observer.server.creatureBuildAuraStateUpdateForTarget(
			key, spawn.Health, values[unitFieldMaxHealth], observer.player.GUID)
		auraStateStored = observer.server.creatureAuraStateMaskFor(key, spawn.Health, values[unitFieldMaxHealth]) != 0
	}
	if spawn.Scale > 0 {
		values[objectFieldScale] = math.Float32bits(spawn.Scale)
	}
	// Unit::RecalculateObjectScale (Unit.cpp:10593-10598) on creatures:
	// native template scale plus the live 61/239 aura sums over 100,
	// floored at 0.01 for non-players.
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		scaleSum := observer.server.creatureAuraScaleSum(creatureAuraKey{Map: observer.player.Map, InstanceID: observer.player.InstanceID, GUID: rawGUID})
		if scaleSum != 0 && !spawn.scaleKnown {
			scale := float64(spawn.Scale) + float64(scaleSum)/100
			if scale < 0.01 {
				scale = 0.01
			}
			values[objectFieldScale] = math.Float32bits(float32(scale))
		}
	}
	mask := protocol.NewUpdateMask(len(values))
	for index, value := range values {
		// DYNAMIC fields (79/82) are forced into every block even at
		// zero (_fieldNotifyFlags = UF_FLAG_DYNAMIC, Object.cpp:76;
		// Unit.cpp:13837), and AURASTATE rides whenever the stored
		// any-caster mask is nonzero even when this viewer's rebuild
		// is 0 (Unit.cpp:13840). Owner/private fields follow the visibleFlag
		// leg (Unit.cpp:13818-13840): only the owner observer receives
		// UF_FLAG_OWNER fields, private-only fields nobody.
		if value == 0 && index != unitFieldDynamicFlags && index != unitFieldNPCFlags &&
			!(index == unitFieldAuraState && auraStateStored) &&
			!(empathyObserver && creatureSpecialInfoIndex(index)) {
			continue
		}
		switch creatureFieldVisibility(index) {
		case 2:
			continue
		case 1:
			if !(empathyObserver && creatureSpecialInfoIndex(index)) &&
				(observer == nil || observer.player == nil || spawn.OwnerGUID == 0 || observer.player.GUID != spawn.OwnerGUID) {
				continue
			}
		}
		_ = mask.Set(index)
	}
	block := protocol.NewBuffer(256)
	block.WriteU8(createObjectUpdateType(isNew))
	block.WritePackedGUID(rawGUID)
	block.WriteU8(3)
	// UPDATEFLAG_VEHICLE (0x80, Object.cpp:463-473): Unit::CreateVehicleKit
	// sets it beside m_vehicleKit (Unit.cpp:12053-12054), so a creature
	// base with a live kit carries the bit plus the trailer written after
	// the speeds below. The kit is keyed on the base's own map
	// (creaturemotion.go materialization) and the observer's instance,
	// the same key the aura folds above use; the lookup also feeds the
	// movementFlags2 leg below.
	var vehicleKit *VehicleKit
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		vehicleKit = observer.server.getVehicleKit(spawn.Map, observer.player.InstanceID, rawGUID)
	}
	updateFlags := creatureUpdateFlags
	if vehicleKit != nil {
		updateFlags |= 0x0080
	}
	// UPDATEFLAG_HAS_TARGET (0x0004, Object.cpp:203-207): a unit with a
	// victim carries the bit plus the victim's packed GUID after the
	// LIVING speeds (Object.cpp:437-444). GetVictim is m_attacking
	// (Unit.h:814); the motion TargetGUID/InCombat pair is its twin.
	// A late observer of an in-combat creature otherwise never learns
	// its attack target from the create block.
	var victimGUID uint64
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		if motion := observer.server.findCreatureMotion(spawn.Map, observer.player.InstanceID, rawGUID); motion != nil {
			observer.server.motionMu.Lock()
			if motion.InCombat {
				victimGUID = motion.TargetGUID
			}
			observer.server.motionMu.Unlock()
		}
	}
	if victimGUID != 0 {
		updateFlags |= 0x0004
	}
	block.WriteU16(updateFlags)
	// Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631): a vehicle
	// base's m_movementInfo.flags2 carries the DBC-mapped bits from kit
	// creation (Vehicle ctor, Vehicle.cpp:57; Creature::CreateFromProto,
	// Creature.cpp:1657), so the create block (Unit::BuildMovementPacket,
	// Unit.cpp:13274-13279: flags u32, flags2 u16, time u32, position)
	// carries them from birth. The teleport twin
	// (lua_creature_events.go) and the player path (movement.go) already
	// OR the kit bits in; the creature create block wrote 0 here, so a
	// vehicle base spawned without NO_STRAFE / NO_JUMPING /
	// FULL_SPEED_TURNING / ALWAYS_ALLOW_PITCHING / FULL_SPEED_PITCHING
	// until its first teleport.
	var movementFlags2 uint16
	if vehicleKit != nil {
		movementFlags2 = vehicleKit.BaseMovementFlags2
	}
	// Unit::BuildMovementPacket writes the live m_movementInfo word
	// (Unit.cpp:13274-13277): the latch fold is its Go twin. The
	// SPLINE_ENABLED bit stays masked — the create spline leg
	// (Object.cpp:348-349) is not ported, so advertising it would
	// misparse. FALLING's jump fields ride writeRawMovementInfo.
	var movementFlags uint32
	if observer != nil && observer.server != nil && observer.player != nil && rawGUID != 0 {
		if motion := observer.server.findCreatureMotion(spawn.Map, observer.player.InstanceID, rawGUID); motion != nil {
			observer.server.motionMu.Lock()
			flags, extra := debugCreatureMovementFlags(motion)
			observer.server.motionMu.Unlock()
			movementFlags = flags &^ debugMoveFlagSplineEnabled
			movementFlags2 |= uint16(extra)
		}
	}
	// Unit::BuildMovementPacket (Unit.cpp:13274-13311) via the shared
	// serializer: game-time stamp (not wall-clock epoch ms) and the
	// flag-gated pitch f32 a ALWAYS_ALLOW_PITCHING vehicle base
	// obligates before fallTime — the hand-rolled block omitted it,
	// shifting the create-block speeds by 4 bytes for such bases.
	createInfo := movementInfo{
		Flags: movementFlags, Flags2: movementFlags2, Time: gameTimeMS(),
		X: spawn.X, Y: spawn.Y, Z: spawn.Z, Orientation: spawn.Orientation,
	}
	if spawn.TransportGUID != 0 {
		createInfo.Flags |= movementOnTransport
		// GetTransSeat (Object.h:525): the vehicle seat id for a seated
		// passenger, -1 for a GO-transport passenger (MovementInfo
		// default seat, MovementInfo.h:40).
		seat := int8(-1)
		if spawn.transportSeatKnown {
			seat = spawn.TransportSeat
		}
		createInfo.Transport = &transportMovement{
			GUID: spawn.TransportGUID,
			X:    spawn.TransportX, Y: spawn.TransportY, Z: spawn.TransportZ, Orientation: spawn.TransportO,
			Seat: seat,
		}
	}
	writeRawMovementInfo(block, createInfo)
	// Create-block speed order (Object.cpp:337-345): WALK, RUN, RUN_BACK, SWIM,
	// SWIM_BACK, FLIGHT, FLIGHT_BACK, TURN_RATE, PITCH_RATE; bases from
	// baseMoveSpeed (Unit.cpp:88-98). Only WALK and RUN carry the template
	// multipliers: m_speed_rate defaults to 1.0 (Unit.cpp:376) and
	// Creature::Initialize sets only WALK/RUN from the template while SWIM and
	// FLIGHT are set to 1.0 (Creature.cpp:529-532); the back-speed UpdateSpeed
	// arms only apply debuffs (Unit.cpp:8675-8677), so the template multipliers
	// never reach RUN_BACK/SWIM/SWIM_BACK/FLIGHT/FLIGHT_BACK at spawn.
	// Documented delta: the create block carries init-time rates, not
	// live GetSpeed values (Object.cpp:337-345) — a late observer of a
	// slowed/scripted creature reads template speeds until the next
	// SetSpeedRate broadcast.
	for _, speed := range []float32{2.5 * normalizeTemplateWalkRate(spawn.WalkSpeed), 7 * normalizeTemplateRunRate(spawn.RunSpeed), 4.5, 4.722222, 2.5, 7, 4.5, 3.141594, 3.14} {
		block.WriteF32(speed)
	}
	// UPDATEFLAG_VEHICLE trailer (Object.cpp:463-473), after the LIVING
	// speeds (and the spline leg, which this block never writes): the
	// Vehicle.dbc id, then the transport-offset orientation when
	// MOVEMENTFLAG_ONTRANSPORT is set (spawn.TransportO, the same leg
	// that wrote movementOnTransport above), else the world orientation.
	// HAS_TARGET precedes VEHICLE in the trailer order
	// (Object.cpp:437-473); no TRANSPORT/UNKNOWN/LOWGUID bits ride
	// this block (0x0060 base).
	if victimGUID != 0 {
		block.WritePackedGUID(victimGUID)
	}
	if vehicleKit != nil {
		block.WriteU32(vehicleKit.VehicleID)
		if spawn.TransportGUID != 0 {
			block.WriteF32(spawn.TransportO)
		} else {
			block.WriteF32(spawn.Orientation)
		}
	}
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index, value := range values {
		if mask.Has(index) {
			block.WriteU32(value)
		}
	}
	return block.Bytes()
}

// monsterMoveTransportSeat resolves the SMSG_MONSTER_MOVE_TRANSPORT seat
// byte (MoveSplineInit::Launch, MoveSplineInit.cpp:131-136: the packet
// carries GetTransGUID + GetTransSeat): a creature seated on the named
// vehicle base sends its seat id; anything else (GO-transport passenger,
// exit spline after the seat freed) sends the MovementInfo default -1.
// The broadcast wrappers receive only the transport GUID, so the seat
// resolves from the mover's motion stamp here.
func (s *Server) monsterMoveTransportSeat(mapID, instanceID uint32, rawGUID, transportGUID uint64) int8 {
	if s == nil || transportGUID == 0 {
		return -1
	}
	if motion := s.findCreatureMotion(mapID, instanceID, rawGUID); motion != nil &&
		motion.VehicleGUID == transportGUID && motion.TransportGUID == transportGUID {
		return motion.TransportSeat
	}
	return -1
}

// splineCanSwimForGUID resolves the MoveSplineInit ctor's canswim bit
// (MoveSplineInit.cpp:196: args.flags.canswim = unit->CanSwim()) for a
// spline mover at broadcast time: creatures dispatch to
// Creature::CanSwim (creatureCanSwimMotion), players to the
// Unit::CanSwim flag chain (playerCanSwim). An unresolvable mover
// reads false, matching a unit that cannot swim.
func (s *Server) splineCanSwimForGUID(mapID, instanceID uint32, guid uint64) bool {
	if s == nil {
		return false
	}
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		return creatureCanSwimMotion(motion)
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return playerCanSwim(sess.player.UnitFlags, sess.player.UnitFlags2)
	}
	return false
}

// splineFlagFlying is MoveSplineFlag::Flying (0x00002000,
// MoveSplineFlag.h:40): smooth (catmullrom) interpolation + flying
// animation. Set on the wire only where C++ calls MoveSplineInit::SetFly
// (MoveSplineInit.h:146) — the MoveCirclePath flying branch, the
// FlightPath generator (taxi.go already sends it), and the three script
// MovebyPath legs (razorscale's is dead code, arthas/chromie + eye of
// acherus unported); no other generator sets it, so waypoint/chase/
// follow splines stay linear even for flying creatures.
// splineFlagAnimation is MoveSplineFlag::Animation (0x00200000): the
// flags word carries the bit (it is NOT inside Mask_No_Monster_Move)
// and the tier byte + effect_start_time follow the flags, before the
// duration (MovementPacketBuilder.cpp:71-79). AnimationTier values are
// UnitDefines.h:81-88 (Ground 0, Swim 1, Hover 2, Fly 3, Submerged 4);
// animTierNone (-1) sends no animation leg at all.
const (
	splineFlagFlying           uint32 = 0x00002000
	splineFlagAnimation        uint32 = 0x00200000
	splineFlagParabolic        uint32 = 0x00000800
	splineFlagCanSwim          uint32 = 0x00001000 // MoveSplineFlag::CanSwim (MoveSplineFlag.h:38), set by the MoveSplineInit ctor on every spline (MoveSplineInit.cpp:196)
	splineFlagFalling          uint32 = 0x00000200 // MoveSplineFlag::Falling (MoveSplineFlag.h:35)
	splineFlagOrientationFixed uint32 = 0x00004000
	// splineFlagTransportExit is MoveSplineFlag::TransportExit
	// (0x01000000, MoveSplineFlag.h:50), set by
	// MoveSplineInit::SetTransportExit (MoveSplineInit.h:154) for the
	// Unit::_ExitVehicle spline (Unit.cpp:13248). It is NOT inside
	// Mask_No_Monster_Move, so PacketBuilder::WriteCommonMonsterMovePart
	// (MovementPacketBuilder.cpp:71) writes it into the
	// SMSG_MONSTER_MOVE flags word; the TRANSPORT opcode itself is
	// chosen by on-transport state at launch (MoveSplineInit.cpp:131-136),
	// not by this bit.
	splineFlagTransportExit uint32 = 0x01000000
	animTierGround                 = 0
	animTierHover                  = 2
	animTierFly                    = 3
	animTierNone                   = -1
)

// buildFlightSplineSync is Movement::PacketBuilder::WriteSplineSync
// (MovementPacketBuilder.cpp:187-190) as sent by Unit::UpdateSplineMovement
// (Unit.cpp:515-524): one float32, timePassed()/Duration() of the running
// spline, followed by the mover's packed GUID (the WorldPacket is sized
// 4 + GetPackGUID().size(), the float written first, the GUID appended
// after). Only cyclic splines ever send it, on the 5s m_splineSyncTimer.
func buildFlightSplineSync(rawGUID uint64, fraction float32) []byte {
	packet := protocol.NewBuffer(4 + packedGUIDSize(rawGUID))
	packet.WriteF32(fraction)
	packet.WritePackedGUID(rawGUID)
	return packet.Bytes()
}

func buildMonsterMove(rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, facing float32, hasFacing bool, transportGUID uint64, transportSeat int8, flying bool, animTier int, transportExit bool, canSwim bool) []byte {
	packet := protocol.NewBuffer(64)
	packet.WritePackedGUID(rawGUID)
	if transportGUID != 0 {
		// MoveSplineInit::Launch/Stop (MoveSplineInit.cpp:131-136, 181-186):
		// an on-transport spline switches opcode to SMSG_MONSTER_MOVE_TRANSPORT
		// and inserts the transport GUID + seat after the mover GUID; the body
		// is identical. The seat is GetTransSeat — the vehicle seat id for a
		// seated creature, -1 for an unseated (GO-transport) passenger
		// (MovementInfo.h:40); monsterMoveTransportSeat resolves it.
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(transportSeat)
	}
	packet.WriteU8(0) // MOVEMENTFLAG2_UNK7
	packet.WriteF32(startX)
	packet.WriteF32(startY)
	packet.WriteF32(startZ)
	packet.WriteU32(uint32(time.Now().UnixMilli())) // SplineID
	if hasFacing {
		// MoveSplineInit::SetFacing(float) (MoveSplineInit.cpp:219) arms the
		// Final_Angle leg of PacketBuilder::WriteCommonMonsterMovePart
		// (MovementPacketBuilder.cpp:58-61): facing type 4
		// (MonsterMoveFacingAngle) followed by the f32 angle. The Final_Angle
		// bit is inside Mask_Final_Facing, which WriteCommonMonsterMovePart
		// strips from the wire SplineFlags (Mask_No_Monster_Move), so it
		// never lands in the flags word below (only Flying/Animation do).
		packet.WriteU8(4) // MonsterMoveFacingAngle
		packet.WriteF32(facing)
	} else {
		packet.WriteU8(0) // MonsterMoveNormal
	}
	splineFlags := uint32(0)
	if flying {
		splineFlags |= splineFlagFlying
	}
	if canSwim {
		splineFlags |= splineFlagCanSwim
	}
	if transportExit {
		splineFlags |= splineFlagTransportExit
	}
	if animTier >= 0 {
		splineFlags |= splineFlagAnimation
	}
	packet.WriteU32(splineFlags)
	if animTier >= 0 {
		// MovementPacketBuilder.cpp:73-76: the animation leg writes the
		// tier byte + effect_start_time between the flags and the
		// duration; the tier value itself is stripped from the flags
		// word (Mask_Animations), so the flags above stay tier-free.
		packet.WriteU8(uint8(animTier))
		packet.WriteU32(0) // effect_start_time
	}
	packet.WriteU32(duration) // Duration in ms
	packet.WriteU32(1)        // Points count
	packet.WriteF32(destX)
	packet.WriteF32(destY)
	packet.WriteF32(destZ)
	return packet.Bytes()
}

// appendPackXYZ is ByteBuffer::appendPackXYZ (ByteBuffer.h:463-470):
// the PackedXYZ wire form of a midpoint offset, 0.25yd units, x/y
// 11 bits and z 10 bits of a uint32. The (int) truncation toward
// zero and the bit masks match C++ on two's-complement targets, so
// negative offsets encode identically.
func appendPackXYZ(packet *protocol.Buffer, x, y, z float32) {
	packed := uint32(int32(x/0.25)&0x7FF) | uint32(int32(y/0.25)&0x7FF)<<11 | uint32(int32(z/0.25)&0x3FF)<<22
	packet.WriteU32(packed)
}

// buildMonsterMoveMulti is the multi-point twin of buildMonsterMove:
// MovementPacketBuilder.cpp WriteLinearPath (MovementPacketBuilder
// .cpp:95-115) for a MoveSplineInit::MovebyPath poly path. points
// are the path controls with points[0] the start (PathGenerator::
// GetPath, path[0] corrected to the launch position by
// MoveSplineInit::Launch): the spline holds the controls plus a
// duplicate last point (SplineBase::InitLinear, Spline.cpp), so the
// wire count is len(points)-2, the destination is the last control,
// and the middle points (controls[2..len-2]) ride as PackedXYZ
// offsets from the midpoint of the first and last controls — the
// first control after the start is never written, exactly as C++
// writes it. A path under 3 points falls back to the single-point
// writer, preserving its count-1 form.
func buildMonsterMoveMulti(rawGUID uint64, startX, startY, startZ float32, points []pathVec, duration uint32, facing float32, hasFacing bool, transportGUID uint64, transportSeat int8, flying bool, animTier int, canSwim bool) []byte {
	if len(points) < 3 {
		dest := pathVec{startX, startY, startZ}
		if len(points) > 0 {
			dest = points[len(points)-1]
		}
		return buildMonsterMove(rawGUID, startX, startY, startZ, dest.X, dest.Y, dest.Z, duration, facing, hasFacing, transportGUID, transportSeat, flying, animTier, false, canSwim)
	}
	packet := protocol.NewBuffer(64 + 4*len(points))
	packet.WritePackedGUID(rawGUID)
	if transportGUID != 0 {
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(transportSeat)
	}
	packet.WriteU8(0) // MOVEMENTFLAG2_UNK7
	packet.WriteF32(startX)
	packet.WriteF32(startY)
	packet.WriteF32(startZ)
	packet.WriteU32(uint32(time.Now().UnixMilli())) // SplineID
	if hasFacing {
		packet.WriteU8(4) // MonsterMoveFacingAngle
		packet.WriteF32(facing)
	} else {
		packet.WriteU8(0) // MonsterMoveNormal
	}
	splineFlags := uint32(0)
	if flying {
		splineFlags |= splineFlagFlying
	}
	if canSwim {
		splineFlags |= splineFlagCanSwim
	}
	if animTier >= 0 {
		splineFlags |= splineFlagAnimation
	}
	packet.WriteU32(splineFlags)
	if animTier >= 0 {
		packet.WriteU8(uint8(animTier))
		packet.WriteU32(0) // effect_start_time
	}
	packet.WriteU32(duration) // Duration in ms
	last := len(points) - 1
	packet.WriteU32(uint32(last - 1)) // Points count (WriteLinearPath last_idx)
	packet.WriteF32(points[last].X)
	packet.WriteF32(points[last].Y)
	packet.WriteF32(points[last].Z)
	middleX := (points[1].X + points[last].X) / 2
	middleY := (points[1].Y + points[last].Y) / 2
	middleZ := (points[1].Z + points[last].Z) / 2
	for i := 2; i <= last-1; i++ {
		appendPackXYZ(packet, middleX-points[i].X, middleY-points[i].Y, middleZ-points[i].Z)
	}
	return packet.Bytes()
}

// buildMonsterMoveFalling is the MoveFall wire twin of buildMonsterMove
// (MovementPacketBuilder.cpp WriteCommonMonsterMovePart): the flags word
// carries Falling (0x00000200, MoveSplineFlag.h:35 — outside
// Mask_No_Monster_Move, so it survives onto the wire) and, unlike
// Parabolic, adds no leg between Duration and the point count — the
// client derives the fall elevation from the flag + duration.
func buildMonsterMoveFalling(rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, transportGUID uint64, canSwim bool) []byte {
	packet := protocol.NewBuffer(64)
	packet.WritePackedGUID(rawGUID)
	if transportGUID != 0 {
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(-1)
	}
	packet.WriteU8(0) // MOVEMENTFLAG2_UNK7
	packet.WriteF32(startX)
	packet.WriteF32(startY)
	packet.WriteF32(startZ)
	packet.WriteU32(uint32(time.Now().UnixMilli())) // SplineID
	packet.WriteU8(0)                               // MonsterMoveNormal
	splineFlags := splineFlagFalling
	if canSwim {
		splineFlags |= splineFlagCanSwim
	}
	packet.WriteU32(splineFlags) // SplineFlags (Falling [+ CanSwim])
	packet.WriteU32(duration)    // Duration in ms
	packet.WriteU32(1)           // Points count
	packet.WriteF32(destX)
	packet.WriteF32(destY)
	packet.WriteF32(destZ)
	return packet.Bytes()
}

// buildMonsterMoveParabolic is the MoveJump wire twin of buildMonsterMove
// (MovementPacketBuilder.cpp WriteCommonMonsterMovePart + WriteMonsterMove):
// MoveJump never sets a facing arm (hasOrientation=false), the flags field
// carries Parabolic (0x00000800, MoveSplineFlag.h:37 — it is NOT inside
// Mask_No_Monster_Move, so it survives onto the wire), and the parabolic
// leg writes vertical_acceleration + effect_start_time (0, SetParabolic
// (amplitude, 0)) between Duration and the point count. Everything else
// matches the linear layout exactly. orientationFixed carries
// MoveSplineFlag::OrientationFixed (0x00004000, MoveSplineFlag.h:40 —
// likewise outside Mask_No_Monster_Move): MoveKnockbackFrom sets it, so
// the client keeps the model orientation instead of re-facing along the
// spline; MoveJump never sets it.
func buildMonsterMoveParabolic(rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, verticalAccel float32, transportGUID uint64, orientationFixed bool, canSwim bool) []byte {
	packet := protocol.NewBuffer(64)
	packet.WritePackedGUID(rawGUID)
	if transportGUID != 0 {
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(-1)
	}
	packet.WriteU8(0) // MOVEMENTFLAG2_UNK7
	packet.WriteF32(startX)
	packet.WriteF32(startY)
	packet.WriteF32(startZ)
	packet.WriteU32(uint32(time.Now().UnixMilli())) // SplineID
	packet.WriteU8(0)                               // MonsterMoveNormal
	splineFlags := splineFlagParabolic
	if orientationFixed {
		splineFlags |= splineFlagOrientationFixed
	}
	if canSwim {
		splineFlags |= splineFlagCanSwim
	}
	packet.WriteU32(splineFlags)   // SplineFlags (Parabolic [+ OrientationFixed])
	packet.WriteU32(duration)      // Duration in ms
	packet.WriteF32(verticalAccel) // vertical_acceleration
	packet.WriteU32(0)             // effect_start_time
	packet.WriteU32(1)             // Points count
	packet.WriteF32(destX)
	packet.WriteF32(destY)
	packet.WriteF32(destZ)
	return packet.Bytes()
}

func creatureWorldGUID(guid, entry uint32) uint64 {
	if guid == 0 {
		return 0 // ObjectGuid ctor (ObjectGuid.h:130): zero counter is the empty GUID
	}
	return uint64(guid) | uint64(entry)<<24 | uint64(0xF130)<<48
}

func maxUint32(value, fallback uint32) uint32 {
	if value == 0 {
		return fallback
	}
	return value
}

func (s *Server) broadcastMonsterMove(mapID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, phase uint32) {
	s.broadcastMonsterMoveMode(mapID, rawGUID, startX, startY, startZ, destX, destY, destZ, duration, false, phase, 0)
}

func (s *Server) broadcastMonsterMoveMode(mapID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, walk bool, phase uint32, transportGUID uint64) {
	// Documented delta vs C++ (audited 2026-10-07): WaypointMovementGenerator
	// selects walk speed via init.SetWalk (velocity only — MoveSplineInitArgs.h:58,
	// MoveSplineInit.cpp:111) and never calls Creature::SetWalk, so C++ sends no
	// SMSG_SPLINE_MOVE_SET_WALK_MODE for walk waypoint nodes (the packet is sent
	// only by Creature::SetWalk, Creature.cpp:3017, i.e. persistent walk state).
	// Go sends the mode packet per walk node so walk-speed splines animate as
	// walk instead of run-in-place; deliberate client-visible improvement.
	packet := buildMonsterMove(rawGUID, startX, startY, startZ, destX, destY, destZ, duration, 0, false, transportGUID, s.monsterMoveTransportSeat(mapID, 0, rawGUID, transportGUID), false, animTierNone, false, s.splineCanSwimForGUID(mapID, 0, rawGUID))
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	modeOpcode := protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE
	if walk {
		modeOpcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE
	}
	modePacket := protocol.NewBuffer(16)
	modePacket.WritePackedGUID(rawGUID)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil || math.Hypot(float64(startX-sess.player.X), float64(startY-sess.player.Y)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(modeOpcode), modePacket.Bytes(), true)
		_ = sess.write(uint16(moveOpcode), packet, true)
	}
	// Creature-target re-stream (see reStreamFarsightObservers): the spline
	// destination is where the viewpoint now sits. Map-only, matching this
	// form's map-wide fan-out; the form itself has no live callers (only
	// the broadcastMonsterMove wrapper), so no seer gate is ported here.
	s.reStreamFarsightObservers(mapID, 0, false, rawGUID, destX, destY, destZ, false)
}

func (s *Server) broadcastMonsterMoveInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, walk bool, facing float32, hasFacing bool, phase uint32, transportGUID uint64) {
	s.broadcastMonsterMoveFlagsInInstance(mapID, instanceID, rawGUID, startX, startY, startZ, destX, destY, destZ, duration, walk, facing, hasFacing, phase, transportGUID, false, animTierNone, false)
}

// broadcastMonsterMoveTransportExitInInstance is the Unit::_ExitVehicle
// (Unit.cpp:13246-13249) launch twin: the same in-place monster-move
// fan-out as broadcastMonsterMoveInInstance, but the spline carries the
// TransportExit flag (MoveSplineInit::SetTransportExit) and the Final_Angle
// facing, so the client treats the spline as leaving the transport.
func (s *Server) broadcastMonsterMoveTransportExitInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, facing float32, phase uint32, transportGUID uint64) {
	s.broadcastMonsterMoveFlagsInInstance(mapID, instanceID, rawGUID, startX, startY, startZ, destX, destY, destZ, duration, false, facing, true, phase, transportGUID, false, animTierNone, true)
}

// broadcastMonsterMoveFlagsInInstance is broadcastMonsterMoveInInstance
// with the spline flags C++ sets via MoveSplineInit::SetFly /
// SetAnimation: flying rides the MoveCirclePath flying branch
// (MotionMaster.cpp:851-855) and animTier the MoveLand/MoveTakeoff and
// waypoint LAND/TAKEOFF legs (Ground 0 / Hover 2, UnitDefines.h:81-88).
// Every other launch passes flying=false, animTier=animTierNone — no
// other generator sets either flag, so their packets are byte-identical
// to before.
func (s *Server) broadcastMonsterMoveFlagsInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, walk bool, facing float32, hasFacing bool, phase uint32, transportGUID uint64, flying bool, animTier int, transportExit bool) {
	packet := buildMonsterMove(rawGUID, startX, startY, startZ, destX, destY, destZ, duration, facing, hasFacing, transportGUID, s.monsterMoveTransportSeat(mapID, instanceID, rawGUID, transportGUID), flying, animTier, transportExit, s.splineCanSwimForGUID(mapID, instanceID, rawGUID))
	s.broadcastMonsterMovePacketInInstance(mapID, instanceID, rawGUID, startX, startY, destX, destY, destZ, walk, phase, transportGUID, packet)
}

// broadcastMonsterMoveMultiInInstance is the multi-point twin of
// broadcastMonsterMoveFlagsInInstance: the SMSG_MONSTER_MOVE for a
// CalculatePath poly path (Movement::MoveSplineInit::MovebyPath,
// MovementPacketBuilder.cpp WriteLinearPath), carrying every path
// point instead of a single destination so the client follows the
// routed path instead of a straight line. A 2-point path falls back
// to the single-point writer (buildMonsterMoveMulti).
func (s *Server) broadcastMonsterMoveMultiInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ float32, points []pathVec, duration uint32, walk bool, facing float32, hasFacing bool, phase uint32, transportGUID uint64, flying bool, animTier int) {
	packet := buildMonsterMoveMulti(rawGUID, startX, startY, startZ, points, duration, facing, hasFacing, transportGUID, s.monsterMoveTransportSeat(mapID, instanceID, rawGUID, transportGUID), flying, animTier, s.splineCanSwimForGUID(mapID, instanceID, rawGUID))
	end := points[len(points)-1]
	s.broadcastMonsterMovePacketInInstance(mapID, instanceID, rawGUID, startX, startY, end.X, end.Y, end.Z, walk, phase, transportGUID, packet)
}

// broadcastMonsterMovePacketInInstance is the shared fan-out of the
// monster-move broadcasts: the walk/run mode packet plus the move
// packet to the in-instance, in-range, phase-visible set, then the
// creature-target farsight re-stream at the spline destination.
func (s *Server) broadcastMonsterMovePacketInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, destX, destY, destZ float32, walk bool, phase uint32, transportGUID uint64, packet []byte) {
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	modeOpcode := protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE
	if walk {
		modeOpcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE
	}
	modePacket := protocol.NewBuffer(16)
	modePacket.WritePackedGUID(rawGUID)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the create helper): a bound observer
		// receives the mover's spline when the mover is viewpoint-near,
		// not only body-near — otherwise the viewpoint-near mover's own
		// packets never reach the observer at all. Unresolvable viewpoints
		// fail open to the body coords, preserving the old gate exactly.
		cx, cy := sess.player.X, sess.player.Y
		if sess.player.FarsightGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, sess.player.GUID, sess.player.FarsightGUID); ok {
				cx, cy = vx, vy
			}
		}
		if math.Hypot(float64(startX-cx), float64(startY-cy)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(modeOpcode), modePacket.Bytes(), true)
		_ = sess.write(uint16(moveOpcode), packet, true)
	}
	// Creature-target re-stream (see reStreamFarsightObservers): the spline
	// destination is where the viewpoint now sits.
	s.reStreamFarsightObservers(mapID, instanceID, true, rawGUID, destX, destY, destZ, false)
}

// broadcastMonsterMoveJumpInInstance is the MoveJump fan-out twin of
// broadcastMonsterMoveInInstance with the parabolic packet: a run-mode
// packet plus the parabolic move packet to the same in-instance,
// in-range, phase-visible set. The jump carries no walk-mode leg.
func (s *Server) broadcastMonsterMoveJumpInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, verticalAccel float32, phase uint32, transportGUID uint64, orientationFixed bool) {
	packet := buildMonsterMoveParabolic(rawGUID, startX, startY, startZ, destX, destY, destZ, duration, verticalAccel, transportGUID, orientationFixed, s.splineCanSwimForGUID(mapID, instanceID, rawGUID))
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	modePacket := protocol.NewBuffer(16)
	modePacket.WritePackedGUID(rawGUID)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		cx, cy := sess.player.X, sess.player.Y
		if sess.player.FarsightGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, sess.player.GUID, sess.player.FarsightGUID); ok {
				cx, cy = vx, vy
			}
		}
		if math.Hypot(float64(startX-cx), float64(startY-cy)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE), modePacket.Bytes(), true)
		_ = sess.write(uint16(moveOpcode), packet, true)
	}
	s.reStreamFarsightObservers(mapID, instanceID, true, rawGUID, destX, destY, destZ, false)
}

// broadcastMonsterMoveFallInInstance is the MoveFall fan-out twin of
// broadcastMonsterMoveJumpInInstance with the falling packet: a run-mode
// packet plus the falling move packet to the same in-instance,
// in-range, phase-visible set. The fall carries no walk-mode leg.
func (s *Server) broadcastMonsterMoveFallInInstance(mapID, instanceID uint32, rawGUID uint64, startX, startY, startZ, destX, destY, destZ float32, duration uint32, phase uint32, transportGUID uint64) {
	packet := buildMonsterMoveFalling(rawGUID, startX, startY, startZ, destX, destY, destZ, duration, transportGUID, s.splineCanSwimForGUID(mapID, instanceID, rawGUID))
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	modePacket := protocol.NewBuffer(16)
	modePacket.WritePackedGUID(rawGUID)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		cx, cy := sess.player.X, sess.player.Y
		if sess.player.FarsightGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, sess.player.GUID, sess.player.FarsightGUID); ok {
				cx, cy = vx, vy
			}
		}
		if math.Hypot(float64(startX-cx), float64(startY-cy)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE), modePacket.Bytes(), true)
		_ = sess.write(uint16(moveOpcode), packet, true)
	}
	s.reStreamFarsightObservers(mapID, instanceID, true, rawGUID, destX, destY, destZ, false)
}

func (s *Server) buildCreatureValuesUpdate(guid uint64, fields map[int]uint32) (*protocol.Packet, error) {
	values := make([]uint32, creatureValuesCount)
	mask := protocol.NewUpdateMask(creatureValuesCount)
	for index, value := range fields {
		if index < 0 || index >= creatureValuesCount {
			continue
		}
		values[index] = value
		if err := mask.Set(index); err != nil {
			return nil, err
		}
	}
	block := protocol.NewBuffer(64 + len(fields)*4)
	block.WriteU8(protocol.UpdateValues)
	block.WritePackedGUID(guid)
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index := 0; index < creatureValuesCount; index++ {
		if mask.Has(index) {
			block.WriteU32(values[index])
		}
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(block.Bytes())
	return updates.BuildPacket(s.compressionLevel())
}

// isUnitStandState is Unit::IsStandState (Unit.cpp:10551-10555): not a sit
// state (Unit::IsSitState, Unit.cpp:10542-10549) and neither SLEEP (3) nor
// KNEEL (8) — DEAD (7) and SUBMERGED (9) count as standing.
func isUnitStandState(s uint8) bool {
	switch s {
	case 1, 2, 4, 5, 6: // SIT, SIT_CHAIR, SIT_LOW_CHAIR, SIT_MEDIUM_CHAIR, SIT_HIGH_CHAIR
		return false
	}
	return s != 3 && s != 8 // SLEEP, KNEEL
}

// creatureTemplateBytes1 mirrors the spawn query's bytes1 COALESCE
// (creatures.go: creatures list query): creature_addon.bytes1 wins over
// creature_template_addon.bytes1, else 0. Only the non-stand bytes are
// ever read from it — byte 0 is the motion's live StandState, and byte 1
// is forced 0 (LoadCreaturesAddon, Creature.cpp:2642).
func (s *Server) creatureTemplateBytes1(motion *creatureMotion) uint32 {
	if s == nil || motion == nil {
		return 0
	}
	// Whole-row addon read (Creature::GetCreatureAddon,
	// Creature.cpp:2611-2621): the guid row wins even when its bytes1
	// is 0, and summons (no creature row) take the template-addon row.
	row := s.loadCreatureAddonRow(context.Background(), uint32(motion.GUID&0xFFFFFF), motion.Entry)
	return row.Bytes1 &^ 0xFF00
}

// standCreatureMotionUp mirrors the creature half of
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2609-2617): a
// non-friendly non-positive (or dispel-effect) spell hit stands a
// non-standing unit target up — Unit::SetStandState (Unit.cpp:10557-10570)
// via SetByteValue on UNIT_FIELD_BYTES_1 byte 0. The live stand byte is
// the Lua override when StandStateKnown, else the template byte 0; the
// broadcast merges the cleared byte 0 into the template's other bytes
// (stand flags / vis flag), and StandStateKnown is set so the next spawn
// rebuild keeps the value (applyCreatureMotionToSpawn). The player-only
// SMSG_STANDSTATE_UPDATE leg (Unit.cpp:10564-10568) is N/A for creatures.
// Standing strips AURA_INTERRUPT_FLAG_NOT_SEATED auras (Unit.cpp:10560).
// Returns true when the creature was stood up.
func (s *Server) standCreatureMotionUp(motion *creatureMotion) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	liveKnown := motion.StandStateKnown
	live := motion.StandState
	cacheKnown := motion.bytes1CacheKnown
	cache := motion.bytes1Cache
	s.motionMu.Unlock()
	if !cacheKnown {
		cache = s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		s.motionMu.Unlock()
	}
	if !liveKnown {
		live = uint8(cache & 0xFF)
	}
	if isUnitStandState(live) {
		return false
	}
	s.motionMu.Lock()
	motion.StandState, motion.StandStateKnown = 0, true
	full := cache & 0xFFFFFF00
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagNotSeated)
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldBytes1: full})
	return true
}

// sitCreatureMotionDown mirrors the creature half of Unit::_ApplyAura
// (Unit.cpp:3505-3506): an aura flagged AURA_INTERRUPT_FLAG_NOT_SEATED
// sits its target down on apply — Unit::SetStandState
// (Unit.cpp:10557-10570) via SetByteValue on UNIT_FIELD_BYTES_1 byte 0.
// A target already in a sit state stays put (Unit::IsSitState,
// Unit.cpp:10542-10549). The live stand byte is the Lua override when
// StandStateKnown, else the template byte 0; the broadcast merges the
// sit byte 0 into the template's other bytes, and StandStateKnown is set
// so the next spawn rebuild keeps the value
// (applyCreatureMotionToSpawn). The player-only SMSG_STANDSTATE_UPDATE
// leg (Unit.cpp:10564-10568) is N/A for creatures. Returns true when
// the creature was sat down.
func (s *Server) sitCreatureMotionDown(motion *creatureMotion) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	liveKnown := motion.StandStateKnown
	live := motion.StandState
	cacheKnown := motion.bytes1CacheKnown
	cache := motion.bytes1Cache
	s.motionMu.Unlock()
	if !cacheKnown {
		cache = s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		s.motionMu.Unlock()
	}
	if !liveKnown {
		live = uint8(cache & 0xFF)
	}
	if live == 1 || live == 2 || live == 4 || live == 5 || live == 6 {
		return false
	}
	s.motionMu.Lock()
	motion.StandState, motion.StandStateKnown = 1, true
	full := (cache & 0xFFFFFF00) | 1
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldBytes1: full})
	return true
}

// creatureFoldAnimationTier applies the Creature::SetHover /
// Creature::SetDisableGravity animation-tier fold (Creature.cpp:3030-3037
// and :3110-3117): with updateAnimationTier (always true from Lua — the
// Eluna arms take only the bool, CreatureMethods.h:923-928/1131-1136 —
// and from the SmartAI/debug twins), a live, unrooted creature takes Fly
// while gravity is disabled, Hover while hovering, else Ground, written
// to UNIT_FIELD_BYTES_1 byte 3 (UNIT_BYTES_1_OFFSET_ANIM_TIER,
// UnitDefines.h:69) via the SetByteValue twin below. The guards are the
// strip-34 alive gate (Health > 0), HasUnitState(UNIT_STATE_ROOT) via
// creatureUnitStateHas (conditions.go:370, UNIT_STATE_ROOT 0x400;
// ScriptRooted or a MOD_ROOT aura), and the movement-template Rooted leg
// (motion.MoveRooted, creature_template_movement.Rooted, ObjectMgr.cpp:465
// field 47). A changed tier broadcasts the merged bytes1 value (the
// standCreatureMotionUp merge: template bytes 2/3 + live stand byte 0);
// an unchanged tier sends nothing, matching Object::SetByteValue
// (Object.cpp:712-725), which marks the field only on change. The addon
// seed (Creature.cpp:2645) already banks byte 3 in bytes1Cache, so the
// fold overwrites it on each call exactly as C++ does; the cache is
// lazily seeded (standCreatureMotionUp pattern) when a cache-less motion
// folds first. Callers must not hold motionMu: the root read and the
// cache write take it here.
// C++ skips the fold when the flag is unchanged (Unit::SetHover /
// Unit::SetDisableGravity return false, Creature.cpp:3107/:3027), so
// callers fold only on real flips. The death leg calls the setters too
// (Creature.cpp:2109-2110) but the alive guard makes that fold vacuous,
// so it stays out. Player::SetHover/SetDisableGravity carry no fold
// (Player.cpp:26835-26891), so player state never calls this.
func (s *Server) creatureFoldAnimationTier(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	if s.creatureUnitStateHas(motion, unitStateRoot) {
		return
	}
	s.motionMu.Lock()
	if motion.Health == 0 || motion.MoveRooted {
		s.motionMu.Unlock()
		return
	}
	tier := animTierGround
	if motion.GravityDisabled {
		tier = animTierFly
	} else if motion.Hovering {
		tier = animTierHover
	}
	if !motion.bytes1CacheKnown {
		s.motionMu.Unlock()
		cache := s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		if !motion.bytes1CacheKnown {
			motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		}
	}
	if uint8(motion.bytes1Cache>>24) == uint8(tier) {
		s.motionMu.Unlock()
		return
	}
	motion.bytes1Cache = motion.bytes1Cache&0x00FFFFFF | uint32(tier)<<24
	full := motion.bytes1Cache & 0xFFFFFF00
	if motion.StandStateKnown {
		full |= uint32(motion.StandState)
	} else {
		full |= motion.bytes1Cache & 0xFF
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldBytes1: full})
}

// creatureSetStandState is Unit::SetStandState (Unit.cpp:10557-10570)
// for creatures: the UNIT_FIELD_BYTES_1 stand-state byte write with
// the merged values-update broadcast to existing observers (the
// SetByteValue dirty-field leg, Object.cpp:712-725 — unchanged byte
// sends nothing), then the NOT_SEATED strip when the new state counts
// as standing. The player-only SMSG_STANDSTATE_UPDATE leg is N/A.
// Callers must not hold motionMu.
func (s *Server) creatureSetStandState(motion *creatureMotion, st uint8) {
	s.creatureWriteStandByte(motion, st, true)
}

// creatureStandByte reads the live UNIT_FIELD_BYTES_1 stand-state
// byte: the motion override while known, else the addon-seeded cache.
func (s *Server) creatureStandByte(motion *creatureMotion) uint8 {
	if s == nil || motion == nil {
		return 0
	}
	s.motionMu.Lock()
	if motion.StandStateKnown {
		st := motion.StandState
		s.motionMu.Unlock()
		return st
	}
	known, cache := motion.bytes1CacheKnown, motion.bytes1Cache
	s.motionMu.Unlock()
	if !known {
		cache = s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		if !motion.bytes1CacheKnown {
			motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		}
		s.motionMu.Unlock()
	}
	return uint8(cache & 0xFF)
}

// creatureWriteStandByte is the shared byte-write + merged broadcast
// tail; strip=false is the raw SetByteFlag/RemoveByteFlag shape
// (SmartAI bytes1 actions), which carries no NOT_SEATED leg.
func (s *Server) creatureWriteStandByte(motion *creatureMotion, st uint8, strip bool) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	if !motion.bytes1CacheKnown {
		s.motionMu.Unlock()
		cache := s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		if !motion.bytes1CacheKnown {
			motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		}
	}
	live := uint8(motion.bytes1Cache & 0xFF)
	if motion.StandStateKnown {
		live = motion.StandState
	}
	motion.StandState, motion.StandStateKnown = st, true
	full := motion.bytes1Cache&0xFFFFFF00 | uint32(st)
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	if strip && unitIsStandState(st) {
		s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagNotSeated)
	}
	if live != st {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldBytes1: full})
	}
}

// creatureSetAnimationTier is Unit::SetAnimationTier (Unit.cpp:10585-10590):
// creatures only, SetByteValue(UNIT_FIELD_BYTES_1, UNIT_BYTES_1_OFFSET_ANIM_TIER,
// tier). The UpdateSplineMovement arrival arm (Unit.cpp:526-533) applies the
// spline's stored tier through it. Unlike creatureFoldAnimationTier it takes
// the tier as given instead of deriving it from the gravity/hover flags,
// and it carries none of the fold's root/dead guards — C++ sets the byte
// unconditionally. The bytes1-cache + values-update tail mirrors the fold.
func (s *Server) creatureSetAnimationTier(motion *creatureMotion, tier int) {
	if s == nil || motion == nil || tier < 0 {
		return
	}
	s.motionMu.Lock()
	if !motion.bytes1CacheKnown {
		s.motionMu.Unlock()
		cache := s.creatureTemplateBytes1(motion)
		s.motionMu.Lock()
		if !motion.bytes1CacheKnown {
			motion.bytes1Cache, motion.bytes1CacheKnown = cache, true
		}
	}
	if uint8(motion.bytes1Cache>>24) == uint8(tier) {
		s.motionMu.Unlock()
		return
	}
	motion.bytes1Cache = motion.bytes1Cache&0x00FFFFFF | uint32(tier)<<24
	full := motion.bytes1Cache & 0xFFFFFF00
	if motion.StandStateKnown {
		full |= uint32(motion.StandState)
	} else {
		full |= motion.bytes1Cache & 0xFF
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldBytes1: full})
}

// creatureHoverHeightFold applies the Unit::SetHover hover-height Z fold
// (Unit.cpp:13789-13803) for a creature whose HOVER flag already flipped:
// on enable the Z rises by hoverHeight when it sits less than that height
// above the floor; on disable it drops by the same height, floored at the
// floor, then clamped through the UpdateAllowedPositionZ twin. The
// coordinates are the flip-time snapshot; the floor lookups run without
// motionMu and the Z write retakes it, the bridge's lock pattern. The
// disable leg's !isDying() gate (Unit.cpp:13797) needs no parameter:
// JUST_DIED is unobservable outside Creature::setDeathState, which
// promotes to CORPSE synchronously (Creature.cpp:2114) and whose own
// SetHover(false) leg (kill.go creatureDeathFallLeg) never folds — so
// every caller reaching this helper is past JUST_DIED and the drop
// runs, corpse included, exactly as C++.
// Both legs are server-side only (Unit::UpdateHeight, Unit.cpp:13442-13447,
// does not broadcast to client), so the spline hover packet is the whole
// movement broadcast — no MSG_MOVE_TELEPORT goes out. Callers fold the
// animation tier after the fold, ahead of the spline packet.
func (s *Server) creatureHoverHeightFold(motion *creatureMotion, enable bool, mapID, instanceID uint32, x, y, z, o float32, guid uint64, hoverHeight float32) {
	if hoverHeight == 0 {
		return
	}
	if enable {
		// Unit::SetHover enable leg (Unit.cpp:13789-13792): no need to
		// check height on ascent — raise only when the current Z sits
		// less than hoverHeight above the floor (the GetFloorZ twin:
		// mapStaticFloorZ first, mapHeight fallback, the strip-33
		// per-tick leg's pattern). A failed floor lookup skips the
		// raise, matching C++ where an INVALID floor leaves Z - floorZ
		// above the height.
		floorZ, ok := s.worldObjectFloorZ(mapID, x, y, z, creatureCollisionHeightOrDefault(s, motion))
		if ok && z-floorZ < hoverHeight {
			// Unit::UpdateHeight (Unit.cpp:13442-13447): the Z write
			// plus the vehicle-passenger relocate; no kit is a no-op.
			s.creatureUpdateHeight(motion, z+hoverHeight)
		}
	} else {
		// Unit::SetHover disable leg (Unit.cpp:13795-13802): drop by
		// hoverHeight, floored at the floor, then the
		// UpdateAllowedPositionZ twin — which reads the already
		// cleared HOVER flag, so its hover offset is 0, as in C++
		// (flag cleared at :13795, clamp at :13800). A failed floor
		// lookup leaves newZ at Z - hoverHeight and the clamp
		// no-ops, matching C++ with an INVALID floor.
		newZ := z - hoverHeight
		floorZ, ok := s.worldObjectFloorZ(mapID, x, y, z, creatureCollisionHeightOrDefault(s, motion))
		if ok && floorZ > newZ {
			newZ = floorZ
		}
		newZ, _ = s.updateAllowedPositionZForMotion(motion, x, y, newZ)
		s.creatureUpdateHeight(motion, newZ)
	}
}

func (s *Server) broadcastCreatureValuesUpdateInInstance(mapID, instanceID uint32, guid uint64, fields map[int]uint32) {
	// UNIT_FLAG_PET_IN_COMBAT derives at build time
	// (unitPetInCombatFlag): a values update carrying the stored flag
	// word must not clear a creature owner's (or chasing pet's) bit,
	// nor resurrect a stale one. The lock-held At twin below cannot
	// scan, so its callers' words pass through unfolded.
	if stored, ok := fields[unitFieldFlags]; ok {
		folded := foldPetInCombatFlag(stored, s.unitPetInCombatFlag(mapID, instanceID, guid, s.findCreatureMotion(mapID, instanceID, guid)))
		if folded != stored {
			copied := make(map[int]uint32, len(fields))
			for index, value := range fields {
				copied[index] = value
			}
			copied[unitFieldFlags] = folded
			fields = copied
		}
	}
	if _, ok := fields[unitFieldAuraState]; ok {
		s.fanOutCreatureAuraStateUpdate(mapID, instanceID, guid, fields)
		return
	}
	if stored, ok := fields[unitFieldDynamicFlags]; ok {
		s.fanOutCreatureDynamicFlagsUpdate(mapID, instanceID, guid, fields, stored)
		return
	}
	if stored, ok := fields[unitFieldFlags]; ok {
		s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, stored)
		return
	}
	for index := range fields {
		if creatureFieldVisibility(index) != 0 {
			// Owner/private fields are per-viewer (Unit.cpp:
			// 13818-13840); the unit-flags fan-out filters them.
			s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, fields[unitFieldFlags])
			return
		}
	}
	if _, ok := fields[unitFieldDisplayID]; ok {
		if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			_, flagsExtra := s.creatureDisplayTemplate(motion)
			if flagsExtra&creatureFlagExtraTrigger != 0 {
				// UNIT_FIELD_DISPLAYID arm (Unit.cpp:13882-13906):
				// GM-mode viewers get the first visible model.
				s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, 0)
				return
			}
		}
	}
	if s.Config.AllowTwoSideInteractionGroup {
		if _, hasFaction := fields[unitFieldFaction]; hasFaction {
			// BYTES_2/FACTIONTEMPLATE arm (Unit.cpp:13933-13952):
			// per-viewer for player-controlled creatures.
			s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, fields[unitFieldFlags])
			return
		}
		if _, hasBytes2 := fields[unitFieldBytes2]; hasBytes2 {
			s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, fields[unitFieldFlags])
			return
		}
	}
	if stored, ok := fields[unitFieldNPCFlags]; ok && stored&unitNPCFlagSpellclick != 0 {
		// UNIT_NPC_FLAGS arm (Unit.cpp:13844-13854): the spellclick
		// bit is per-viewer, so the update fans out per viewer even
		// without unit/dynamic flags riding along.
		s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, 0)
		return
	}
	if s.creatureHasSpecialInfo(mapID, instanceID, guid) {
		// The SPECIAL_INFO rows are forced to the empathy caster on
		// every values update (Unit.cpp:13838), so the shared fast
		// packet cannot serve all viewers.
		s.fanOutCreatureUnitFlagsUpdate(mapID, instanceID, guid, fields, fields[unitFieldFlags])
		return
	}
	packet, err := s.buildCreatureValuesUpdate(guid, fields)
	if err != nil || packet == nil {
		return
	}
	// WorldObject::BuildUpdate (Object.cpp:3620) builds values updates
	// "for all visible players" — the motion-centered visibility set, not
	// the whole instance. An unlocated creature keeps the instance-wide
	// fan-out so no recipient is dropped.
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		s.fanOutCreatureValuesUpdate(packet, mapID, instanceID, guid, true, m.X, m.Y, m.Z, m.PhaseMask)
		return
	}
	s.fanOutCreatureValuesUpdate(packet, mapID, instanceID, guid, false, 0, 0, 0, 0)
}

// creatureFieldVisibility classifies a unit field by its
// UnitUpdateFieldFlags row (UpdateFieldFlags.cpp:162-310): 0 = sent to
// every viewer (PUBLIC/DYNAMIC), 1 = owner-only (PRIVATE|OWNER or
// OWNER, incl. the SPECIAL_INFO rows, which additionally reach an
// empathy aura's caster — creatureFieldsForViewer), 2 = never sent to
// another viewer (PRIVATE-only / NONE; a creature's self view never
// reaches a client).
func creatureFieldVisibility(index int) int {
	switch {
	case index == 5 || index == 10 || index == 11 || index == 64 || index == 147:
		return 2
	case index >= 40 && index <= 53, index >= 70 && index <= 73,
		index == 77 || index == 78, index >= 84 && index <= 119,
		index == 121, index >= 123 && index <= 145:
		return 1
	}
	return 0
}

// creatureSpecialInfoIndex reports the UF_FLAG_SPECIAL_INFO rows of
// UnitUpdateFieldFlags (UpdateFieldFlags.cpp:234-237,263-269):
// UNIT_FIELD_MINDAMAGE..MAXOFFHANDDAMAGE and UNIT_FIELD_RESISTANCES+0..6.
func creatureSpecialInfoIndex(index int) bool {
	return index >= unitFieldMinDamage && index <= unitFieldMaxOffhandDamage ||
		index >= unitFieldResistances && index < unitFieldResistances+7
}

// creatureHasSpecialInfo is the UNIT_DYNFLAG_SPECIALINFO stored bit
// (AuraEffect::HandleAuraEmpathy, SpellAuraEffects.cpp:4792-4806) as
// a live fold: a beast carrying any empathy aura. The remove leg's
// HasAuraType gate is the same live-set check.
func (s *Server) creatureHasSpecialInfo(mapID, instanceID uint32, guid uint64) bool {
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil || int64(motion.CreatureType) != creatureTypeBeast {
		return false
	}
	return s.creatureHasAuraType(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}, spellAuraEmpathy)
}

// creatureEmpathyViewer reports whether viewerGUID holds the
// UF_FLAG_SPECIAL_INFO visibleFlag leg for this creature
// (Unit.cpp:13827-13830): the special-info bit stands and the viewer
// cast a live empathy aura on it.
func (s *Server) creatureEmpathyViewer(mapID, instanceID uint32, guid, viewerGUID uint64) bool {
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil || int64(motion.CreatureType) != creatureTypeBeast {
		return false
	}
	return s.creatureHasAuraTypeWithCaster(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}, spellAuraEmpathy, viewerGUID)
}

// creatureDynamicFlagsSpecialInfo folds the derived
// UNIT_DYNFLAG_SPECIALINFO bit into a dynamic-flags word being built
// for the wire; the stored word never carries it.
func (s *Server) creatureDynamicFlagsSpecialInfo(mapID, instanceID uint32, guid uint64, flags uint32) uint32 {
	flags &^= unitDynFlagSpecialInfo
	if s.creatureHasSpecialInfo(mapID, instanceID, guid) {
		flags |= unitDynFlagSpecialInfo
	}
	return flags
}

// creatureFieldsForViewer applies the visibleFlag leg of
// Unit::BuildValuesUpdate (Unit.cpp:13818-13840) to a caller field
// map: owner fields (UF_FLAG_OWNER) reach only the owner viewer
// (GetOwnerGUID == target, Unit.cpp:13824-13825; ownerGUID is the
// UNIT_FIELD_SUMMONEDBY value), private-only fields reach nobody,
// and the SPECIAL_INFO rows reach an empathy aura's caster, forced
// in even when the delta map does not carry them (Unit.cpp:13838).
// Returns the input map unchanged when nothing drops and no
// special-info injection applies.
func (s *Server) creatureFieldsForViewer(fields map[int]uint32, mapID, instanceID uint32, guid, viewerGUID, ownerGUID uint64) map[int]uint32 {
	isOwner := ownerGUID != 0 && viewerGUID == ownerGUID
	empathy := !isOwner && s.creatureEmpathyViewer(mapID, instanceID, guid, viewerGUID)
	if empathy {
		if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			injected := make(map[int]uint32, len(fields)+11)
			for index, value := range fields {
				injected[index] = value
			}
			for index, value := range s.creatureOwnerNotifyFields(motion) {
				if creatureSpecialInfoIndex(index) {
					injected[index] = value
				}
			}
			// Offhand damage is unmodeled on the motion; the forced
			// row rides at its stored zero.
			if _, ok := injected[unitFieldMinOffhandDamage]; !ok {
				injected[unitFieldMinOffhandDamage] = 0
				injected[unitFieldMaxOffhandDamage] = 0
			}
			fields = injected
		}
	}
	needsFilter := false
	for index := range fields {
		switch creatureFieldVisibility(index) {
		case 2:
			needsFilter = true
		case 1:
			if !isOwner && !(empathy && creatureSpecialInfoIndex(index)) {
				needsFilter = true
			}
		}
	}
	if !needsFilter {
		return fields
	}
	filtered := make(map[int]uint32, len(fields))
	for index, value := range fields {
		switch creatureFieldVisibility(index) {
		case 2:
			continue
		case 1:
			if !isOwner && !(empathy && creatureSpecialInfoIndex(index)) {
				continue
			}
		}
		filtered[index] = value
	}
	return filtered
}

// creatureOwnerGUIDForValues resolves GetOwnerGUID (UNIT_FIELD_
// SUMMONEDBY, Unit.h:1147) for the values visibility filter: charm
// never touches it, so a charmed creature keeps its pre-charm owner
// (motion.CharmOwnerGUID; creatureMinSpeedBase precedent).
func (s *Server) creatureOwnerGUIDForValues(mapID, instanceID uint32, guid uint64) uint64 {
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		return 0
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion.Charmed {
		return motion.CharmOwnerGUID
	}
	return motion.OwnerGUID
}

// creatureNPCFlagsForViewer applies the UNIT_NPC_FLAGS arm of
// Unit::BuildValuesUpdate (Unit.cpp:13844-13854): the
// UNIT_NPC_FLAG_SPELLCLICK bit reaches only viewers who pass
// Player::CanSeeSpellClickOn (the create block's mask,
// buildCreatureUpdate, on the values-update path).
func (s *Server) creatureNPCFlagsForViewer(mapID, instanceID uint32, guid, viewerGUID uint64, stored uint32) uint32 {
	if stored&unitNPCFlagSpellclick == 0 {
		return stored
	}
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		return stored &^ unitNPCFlagSpellclick
	}
	s.motionMu.Lock()
	entry, faction := motion.Entry, motion.Faction
	s.motionMu.Unlock()
	sess := s.findSessionByGUID(viewerGUID)
	if sess == nil || !sess.canSeeSpellClickOnCreature(context.Background(), entry, faction, guid) {
		return stored &^ unitNPCFlagSpellclick
	}
	return stored
}

// creatureDynamicFlagsTrackForViewer applies the UNIT_DYNFLAG_TRACK_UNIT
// arm of Unit::BuildValuesUpdate (Unit.cpp:13925-13929): the bit is
// rebuilt per viewer from the live SPELL_AURA_MOD_STALKED set — only
// the aura's caster sees the track marker. The stored word never
// carries the bit in Go (the create block folds it per observer), so
// without this rebuild any dynamic-flags broadcast would clear the
// marker for the caster too.
func (s *Server) creatureDynamicFlagsTrackForViewer(mapID, instanceID uint32, guid, viewerGUID uint64, flags uint32) uint32 {
	flags &^= unitDynFlagTrackUnit
	if s.creatureHasAuraTypeWithCaster(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}, spellAuraModStalked, viewerGUID) {
		flags |= unitDynFlagTrackUnit
	}
	return flags
}

// creatureModelInfoTrigger resolves one CreatureModelInfo row
// (ObjectMgr::LoadCreatureModelInfo, ObjectMgr.cpp:1653-1690): the row
// exists only when creature_model_info carries the display AND
// CreatureDisplayInfo does; is_trigger is the DBC InvisibleStalker
// derivation, not a DB column.
func (s *Server) creatureModelInfoTrigger(ctx context.Context, model uint32) (exists, trigger bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || model == 0 {
		return false, false
	}
	var count int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature_model_info WHERE DisplayID = ?", model).Scan(&count); err != nil || count == 0 {
		return false, false
	}
	if s.Data == nil {
		return true, false
	}
	return s.Data.DisplayIsInvisibleStalker(model)
}

// creatureFirstVisibleModel is CreatureTemplate::GetFirstVisibleModel
// (Creature.cpp:155-176): the first template model whose
// creature_model_info row exists and is not a trigger model; 17519
// (the C++ fallthrough) when none qualifies.
func (s *Server) creatureFirstVisibleModel(entry uint32) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 {
		return 17519
	}
	var models [4]int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT COALESCE(modelid1, 0), COALESCE(modelid2, 0), COALESCE(modelid3, 0), COALESCE(modelid4, 0) FROM creature_template WHERE entry = ?", entry).Scan(&models[0], &models[1], &models[2], &models[3]); err != nil {
		return 17519
	}
	for _, model := range models {
		if exists, trigger := s.creatureModelInfoTrigger(context.Background(), uint32(model)); exists && !trigger {
			return uint32(model)
		}
	}
	return 17519
}

// creatureDisplayTemplate resolves the template the DISPLAYID arm
// reads (Unit.cpp:13887-13903): the base template, swapped to the
// active transform aura's MiscValue template when one stands
// (m_transformSpell derivation as in creatureIsPolymorphed:
// ApplySeq order, positive never overwrites negative). A transform
// entry with no template row keeps the base, as C++'s null
// GetCreatureTemplate leg does.
func (s *Server) creatureDisplayTemplate(motion *creatureMotion) (uint32, uint32) {
	s.motionMu.Lock()
	entry, flagsExtra := motion.Entry, motion.FlagsExtra
	s.motionMu.Unlock()
	if s.Data == nil {
		return entry, flagsExtra
	}
	key := creatureAuraKeyForMotion(motion)
	s.auraMu.Lock()
	var transforms []*activeAura
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped || !s.auraHasEffectType(aura, spellAuraTransform) {
			continue
		}
		transforms = append(transforms, aura)
	}
	s.auraMu.Unlock()
	if len(transforms) == 0 {
		return entry, flagsExtra
	}
	sort.Slice(transforms, func(i, j int) bool { return transforms[i].ApplySeq < transforms[j].ApplySeq })
	var active *activeAura
	activeNegative := false
	for _, aura := range transforms {
		positive := s.auraApplicationPositive(aura, motion.GUID, motion.Map, motion.InstanceID)
		if positive && activeNegative {
			continue
		}
		active = aura
		activeNegative = !positive
	}
	if active == nil {
		return entry, flagsExtra
	}
	spell, found, err := s.Data.Spell(active.SpellID)
	if err != nil || !found {
		return entry, flagsExtra
	}
	for _, effect := range spell.Effects {
		if effect.Aura != spellAuraTransform || effect.MiscValue <= 0 {
			continue
		}
		if s.WorldStore == nil || s.WorldStore.DB == nil {
			return entry, flagsExtra
		}
		var transformFlagsExtra int64
		if err := s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT COALESCE(flags_extra, 0) FROM creature_template WHERE entry = ?", effect.MiscValue).Scan(&transformFlagsExtra); err != nil {
			return entry, flagsExtra
		}
		return uint32(effect.MiscValue), uint32(transformFlagsExtra)
	}
	return entry, flagsExtra
}

// creatureDisplayIDForViewer applies the UNIT_FIELD_DISPLAYID arm of
// Unit::BuildValuesUpdate (Unit.cpp:13882-13906): a
// CREATURE_FLAG_EXTRA_TRIGGER creature (base or transform template)
// shows its first visible model to GM-mode viewers
// (Player::IsGameMaster, Player.h:959) instead of the stored
// (invisible trigger) display.
func (s *Server) creatureDisplayIDForViewer(mapID, instanceID uint32, guid, viewerGUID uint64, stored uint32) uint32 {
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		return stored
	}
	entry, flagsExtra := s.creatureDisplayTemplate(motion)
	if flagsExtra&creatureFlagExtraTrigger == 0 {
		return stored
	}
	if !sessionIsGameMasterOn(s.findSessionByGUID(viewerGUID)) {
		return stored
	}
	return s.creatureFirstVisibleModel(entry)
}

// fanOutCreatureDynamicFlagsUpdate mirrors Unit::BuildValuesUpdate
// creatureGroupFactionForViewer is the UNIT_FIELD_BYTES_2 /
// UNIT_FIELD_FACTIONTEMPLATE arm of Unit::BuildValuesUpdate
// (Unit.cpp:13933-13952) for a player-controlled creature: with
// AllowTwoSideInteractionGroup on and the viewer in the owner's raid,
// a hostile-template creature pretends to the viewer's faction and
// its bytes2 keeps only the sanctuary bit. faction/bytes2 are the
// stored field values being sent.
func (s *Server) creatureGroupFactionForViewer(mapID, instanceID uint32, guid, viewerGUID, viewerGroupID uint64, faction, bytes2 uint32) (uint32, uint32, bool) {
	if s == nil || s.Data == nil || !s.Config.AllowTwoSideInteractionGroup || viewerGroupID == 0 {
		return faction, bytes2, false
	}
	// IsControlledByPlayer / IsInRaidWith read the charmer-or-owner
	// player, not the UNIT_FIELD_SUMMONEDBY owner: a charmed creature
	// follows its charmer's raid.
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		return faction, bytes2, false
	}
	s.motionMu.Lock()
	controllerGUID := motion.OwnerGUID
	if motion.Charmed && motion.CharmerGUID != 0 {
		controllerGUID = motion.CharmerGUID
	}
	s.motionMu.Unlock()
	owner := s.findSessionByGUID(controllerGUID)
	if owner == nil || owner.groupID == 0 || owner.groupID != viewerGroupID || viewerGUID == guid {
		return faction, bytes2, false
	}
	viewer := s.findSessionByGUID(viewerGUID)
	if viewer == nil || viewer.player == nil {
		return faction, bytes2, false
	}
	viewerFaction := viewer.effectiveFactionTemplate(viewer.player.Race)
	ft1, found1, err1 := s.Data.FactionTemplate(faction)
	ft2, found2, err2 := s.Data.FactionTemplate(viewerFaction)
	if err1 != nil || err2 != nil || !found1 || !found2 || factionTemplateFriendly(ft1, ft2) {
		return faction, bytes2, false
	}
	return viewerFaction, bytes2 & (unitByte2FlagSanctuary << 8), true
}

// creatureFactionFieldsForViewer resolves the group-faction transform
// for a values field map: adjusted faction/bytes2 for whichever of
// the two fields rides along (stored motion values fill the absent
// leg's template read).
func (s *Server) creatureFactionFieldsForViewer(mapID, instanceID uint32, guid, viewerGUID, viewerGroupID uint64, fields map[int]uint32) (faction, bytes2 uint32, hasFaction, hasBytes2, adjusted bool) {
	faction, hasFaction = fields[unitFieldFaction]
	bytes2, hasBytes2 = fields[unitFieldBytes2]
	if !hasFaction && !hasBytes2 {
		return faction, bytes2, hasFaction, hasBytes2, false
	}
	if !hasFaction || !hasBytes2 {
		if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			if !hasFaction {
				faction = motion.Faction
			}
			if !hasBytes2 {
				bytes2 = uint32(motion.SheathState) | uint32(motion.PVPFlags)<<8 | uint32(motion.ShapeshiftForm)<<24
			}
		}
	}
	faction, bytes2, adjusted = s.creatureGroupFactionForViewer(mapID, instanceID, guid, viewerGUID, viewerGroupID, faction, bytes2)
	return faction, bytes2, hasFaction, hasBytes2, adjusted
}

// fanOutCreatureDynamicFlagsUpdate mirrors the UNIT_DYNAMIC_FLAGS arm
// of Unit::BuildValuesUpdate (Unit.cpp:13908-13931): the stored TAPPED
// bits are rebuilt per viewer from the creature's loot recipient —
// TAPPED for everyone, plus TAPPED_BY_PLAYER for the tapper and its
// group — LOOTABLE is masked by Player::isAllowedToLoot, and
// TRACK_UNIT reaches only the stalked aura's caster. One block is
// built per distinct variant.
func (s *Server) fanOutCreatureDynamicFlagsUpdate(mapID, instanceID uint32, guid uint64, fields map[int]uint32, stored uint32) {
	var tapPlayer, tapGroup uint64
	var tapped, gated bool
	var cx, cy, cz float32
	var phase uint32
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		tapPlayer, tapGroup = motion.TapPlayerGUID, motion.TapGroupID
		tapped = tapPlayer != 0 || tapGroup != 0
		gated, cx, cy, cz, phase = true, motion.X, motion.Y, motion.Z, motion.PhaseMask
	}
	variants := make(map[creatureFlagsVariant]*protocol.Packet, 4)
	s.fanOutCreatureValuesUpdateByViewer(func(viewerGUID, viewerGroupID uint64, pendingBind bool) *protocol.Packet {
		flags := stored &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
		if tapped {
			flags |= unitDynFlagTapped
			if tapPlayer == viewerGUID || tapGroup != 0 && tapGroup == viewerGroupID {
				flags |= unitDynFlagTappedByPlayer
			}
		}
		if flags&unitDynFlagLootable != 0 && !s.creatureLootSparkleVisible(mapID, instanceID, guid, viewerGUID, viewerGroupID, pendingBind) {
			flags &^= unitDynFlagLootable
		}
		flags = s.creatureDynamicFlagsTrackForViewer(mapID, instanceID, guid, viewerGUID, flags)
		flags = s.creatureDynamicFlagsSpecialInfo(mapID, instanceID, guid, flags)
		unitFlags, hasUnitFlags := fields[unitFieldFlags]
		if hasUnitFlags {
			unitFlags = s.unitFlagsForViewer(viewerGUID, unitFlags)
		}
		npcFlags, hasNPCFlags := fields[unitFieldNPCFlags]
		if hasNPCFlags {
			npcFlags = s.creatureNPCFlagsForViewer(mapID, instanceID, guid, viewerGUID, npcFlags)
		}
		displayID, hasDisplayID := fields[unitFieldDisplayID]
		if hasDisplayID {
			displayID = s.creatureDisplayIDForViewer(mapID, instanceID, guid, viewerGUID, displayID)
		}
		faction, bytes2, hasFaction, hasBytes2, _ := s.creatureFactionFieldsForViewer(mapID, instanceID, guid, viewerGUID, viewerGroupID, fields)
		ownerGUID := s.creatureOwnerGUIDForValues(mapID, instanceID, guid)
		key := creatureFlagsVariant{dynamic: flags, unit: unitFlags, hasUnit: hasUnitFlags, npc: npcFlags, hasNPC: hasNPCFlags, display: displayID, hasDisplay: hasDisplayID, faction: faction, hasFaction: hasFaction, bytes2: bytes2, hasBytes2: hasBytes2, owner: ownerGUID != 0 && viewerGUID == ownerGUID, empathy: s.creatureEmpathyViewer(mapID, instanceID, guid, viewerGUID)}
		if variant, ok := variants[key]; ok {
			return variant
		}
		variantFields := fields
		if flags != stored || (hasUnitFlags && unitFlags != fields[unitFieldFlags]) || (hasNPCFlags && npcFlags != fields[unitFieldNPCFlags]) || (hasDisplayID && displayID != fields[unitFieldDisplayID]) || (hasFaction && faction != fields[unitFieldFaction]) || (hasBytes2 && bytes2 != fields[unitFieldBytes2]) {
			variantFields = make(map[int]uint32, len(fields))
			for index, value := range fields {
				variantFields[index] = value
			}
			variantFields[unitFieldDynamicFlags] = flags
			if hasUnitFlags {
				variantFields[unitFieldFlags] = unitFlags
			}
			if hasNPCFlags {
				variantFields[unitFieldNPCFlags] = npcFlags
			}
			if hasDisplayID {
				variantFields[unitFieldDisplayID] = displayID
			}
			if hasFaction {
				variantFields[unitFieldFaction] = faction
			}
			if hasBytes2 {
				variantFields[unitFieldBytes2] = bytes2
			}
		}
		variantFields = s.creatureFieldsForViewer(variantFields, mapID, instanceID, guid, viewerGUID, ownerGUID)
		packet, err := s.buildCreatureValuesUpdate(guid, variantFields)
		if err != nil {
			packet = nil
		}
		variants[key] = packet
		return packet
	}, mapID, instanceID, guid, gated, cx, cy, cz, phase)
}

// creatureFlagsVariant keys the per-viewer values-update variants by the
// viewer-dependent fields: the rebuilt dynamic flags, the GM-stripped
// unit flags, and the spellclick-masked NPC flags (hasUnit/hasNPC
// distinguish an absent field from a present zero).
type creatureFlagsVariant struct {
	dynamic    uint32
	unit       uint32
	hasUnit    bool
	npc        uint32
	hasNPC     bool
	display    uint32
	hasDisplay bool
	faction    uint32
	hasFaction bool
	bytes2     uint32
	hasBytes2  bool
	owner      bool
	empathy    bool
}

// unitFlagsForViewer applies the UNIT_FIELD_FLAGS arm of
// Unit::BuildValuesUpdate (Unit.cpp:13874-13880): Gamemasters should
// always be able to select units, so UNIT_FLAG_NOT_SELECTABLE is
// stripped for GM viewers.
func (s *Server) unitFlagsForViewer(viewerGUID uint64, stored uint32) uint32 {
	// Player::IsGameMaster is GM mode only (Player.h:959), not mere
	// account security.
	if sessionIsGameMasterOn(s.findSessionByGUID(viewerGUID)) {
		return stored &^ unitFlagNotSelectable
	}
	return stored
}

// fanOutCreatureUnitFlagsUpdate mirrors the UNIT_FIELD_FLAGS arm of
// Unit::BuildValuesUpdate (Unit.cpp:13874-13880) for values updates
// carrying no dynamic flags: the UNIT_FLAG_NOT_SELECTABLE bit is
// stripped for GM viewers. One block is built per distinct value.
func (s *Server) fanOutCreatureUnitFlagsUpdate(mapID, instanceID uint32, guid uint64, fields map[int]uint32, stored uint32) {
	var gated bool
	var cx, cy, cz float32
	var phase uint32
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		gated, cx, cy, cz, phase = true, motion.X, motion.Y, motion.Z, motion.PhaseMask
	}
	_, hasUnitFlags := fields[unitFieldFlags]
	type variantKey struct {
		unit, npc, display, faction, bytes2 uint32
		owner, empathy                      bool
	}
	variants := make(map[variantKey]*protocol.Packet, 4)
	s.fanOutCreatureValuesUpdateByViewer(func(viewerGUID, viewerGroupID uint64, _ bool) *protocol.Packet {
		flags := stored
		if hasUnitFlags {
			flags = s.unitFlagsForViewer(viewerGUID, stored)
		}
		npcFlags, hasNPCFlags := fields[unitFieldNPCFlags]
		if hasNPCFlags {
			npcFlags = s.creatureNPCFlagsForViewer(mapID, instanceID, guid, viewerGUID, npcFlags)
		}
		displayID, hasDisplayID := fields[unitFieldDisplayID]
		if hasDisplayID {
			displayID = s.creatureDisplayIDForViewer(mapID, instanceID, guid, viewerGUID, displayID)
		}
		faction, bytes2, hasFaction, hasBytes2, _ := s.creatureFactionFieldsForViewer(mapID, instanceID, guid, viewerGUID, viewerGroupID, fields)
		ownerGUID := s.creatureOwnerGUIDForValues(mapID, instanceID, guid)
		key := variantKey{flags, npcFlags, displayID, faction, bytes2, ownerGUID != 0 && viewerGUID == ownerGUID, s.creatureEmpathyViewer(mapID, instanceID, guid, viewerGUID)}
		if variant, ok := variants[key]; ok {
			return variant
		}
		variantFields := fields
		if flags != stored || (hasNPCFlags && npcFlags != fields[unitFieldNPCFlags]) || (hasDisplayID && displayID != fields[unitFieldDisplayID]) || (hasFaction && faction != fields[unitFieldFaction]) || (hasBytes2 && bytes2 != fields[unitFieldBytes2]) {
			variantFields = make(map[int]uint32, len(fields))
			for index, value := range fields {
				variantFields[index] = value
			}
			if hasUnitFlags {
				variantFields[unitFieldFlags] = flags
			}
			if hasNPCFlags {
				variantFields[unitFieldNPCFlags] = npcFlags
			}
			if hasDisplayID {
				variantFields[unitFieldDisplayID] = displayID
			}
			if hasFaction {
				variantFields[unitFieldFaction] = faction
			}
			if hasBytes2 {
				variantFields[unitFieldBytes2] = bytes2
			}
		}
		variantFields = s.creatureFieldsForViewer(variantFields, mapID, instanceID, guid, viewerGUID, ownerGUID)
		packet, err := s.buildCreatureValuesUpdate(guid, variantFields)
		if err != nil {
			packet = nil
		}
		variants[key] = packet
		return packet
	}, mapID, instanceID, guid, gated, cx, cy, cz, phase)
}

// fanOutCreatureAuraStateUpdate mirrors the UNIT_FIELD_AURASTATE arm of
// Unit::BuildValuesUpdate (Unit.cpp:13855-13858): the field is rebuilt
// per viewer via BuildAuraStateUpdateForTarget (Unit.cpp:5935), so
// per-caster bits only reach the player who cast the granting aura.
// The dynamic-flags and unit-flags per-viewer arms ride along when the
// same update carries them.
func (s *Server) fanOutCreatureAuraStateUpdate(mapID, instanceID uint32, guid uint64, fields map[int]uint32) {
	var cx, cy, cz float32
	var phase uint32
	gated := false
	health, maxHealth := uint32(0), uint32(0)
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		gated, cx, cy, cz, phase = true, motion.X, motion.Y, motion.Z, motion.PhaseMask
		health, maxHealth = motion.Health, motion.MaxHealth
	}
	key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}
	type variantKey struct {
		auraState, dynamic, unit, npc, display, faction, bytes2 uint32
		owner, empathy                                          bool
	}
	variants := make(map[variantKey]*protocol.Packet, 4)
	s.fanOutCreatureValuesUpdateByViewer(func(viewerGUID, viewerGroupID uint64, pendingBind bool) *protocol.Packet {
		auraState := s.creatureBuildAuraStateUpdateForTarget(key, health, maxHealth, viewerGUID)
		variantFields := make(map[int]uint32, len(fields))
		for index, value := range fields {
			variantFields[index] = value
		}
		variantFields[unitFieldAuraState] = auraState
		if stored, ok := fields[unitFieldDynamicFlags]; ok {
			// C++ strips the stored TAPPED bits unconditionally and
			// rebuilds them from the loot recipient
			// (Unit.cpp:13910-13920), the dynamic fan-out's leg.
			flags := stored &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
			if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil && (motion.TapPlayerGUID != 0 || motion.TapGroupID != 0) {
				flags |= unitDynFlagTapped
				if motion.TapPlayerGUID == viewerGUID || motion.TapGroupID != 0 && motion.TapGroupID == viewerGroupID {
					flags |= unitDynFlagTappedByPlayer
				}
			}
			if flags&unitDynFlagLootable != 0 && !s.creatureLootSparkleVisible(mapID, instanceID, guid, viewerGUID, viewerGroupID, pendingBind) {
				flags &^= unitDynFlagLootable
			}
			flags = s.creatureDynamicFlagsTrackForViewer(mapID, instanceID, guid, viewerGUID, flags)
			flags = s.creatureDynamicFlagsSpecialInfo(mapID, instanceID, guid, flags)
			variantFields[unitFieldDynamicFlags] = flags
		}
		if stored, ok := fields[unitFieldFlags]; ok {
			variantFields[unitFieldFlags] = s.unitFlagsForViewer(viewerGUID, stored)
		}
		if stored, ok := fields[unitFieldNPCFlags]; ok {
			variantFields[unitFieldNPCFlags] = s.creatureNPCFlagsForViewer(mapID, instanceID, guid, viewerGUID, stored)
		}
		if stored, ok := fields[unitFieldDisplayID]; ok {
			variantFields[unitFieldDisplayID] = s.creatureDisplayIDForViewer(mapID, instanceID, guid, viewerGUID, stored)
		}
		if faction, bytes2, hasFaction, hasBytes2, adjusted := s.creatureFactionFieldsForViewer(mapID, instanceID, guid, viewerGUID, viewerGroupID, fields); adjusted {
			if hasFaction {
				variantFields[unitFieldFaction] = faction
			}
			if hasBytes2 {
				variantFields[unitFieldBytes2] = bytes2
			}
		}
		ownerGUID := s.creatureOwnerGUIDForValues(mapID, instanceID, guid)
		cacheKey := variantKey{auraState, variantFields[unitFieldDynamicFlags], variantFields[unitFieldFlags], variantFields[unitFieldNPCFlags], variantFields[unitFieldDisplayID], variantFields[unitFieldFaction], variantFields[unitFieldBytes2], ownerGUID != 0 && viewerGUID == ownerGUID, s.creatureEmpathyViewer(mapID, instanceID, guid, viewerGUID)}
		if packet, ok := variants[cacheKey]; ok {
			return packet
		}
		variantFields = s.creatureFieldsForViewer(variantFields, mapID, instanceID, guid, viewerGUID, ownerGUID)
		packet, err := s.buildCreatureValuesUpdate(guid, variantFields)
		if err != nil {
			packet = nil
		}
		variants[cacheKey] = packet
		return packet
	}, mapID, instanceID, guid, gated, cx, cy, cz, phase)
}

// broadcastCreatureValuesUpdateAtInInstance is the motionMu-held twin of
// broadcastCreatureValuesUpdateInInstance: the caller holds the motion lock
// and passes the creature's coordinates, so no motion lookup runs here.
// The per-viewer loot-sparkle mask is skipped on this path — that check
// takes motionMu through findCreatureMotion — so the base packet goes to
// the visibility set; the mask only matters for lootable-flag broadcasts,
// and the one lock-held site carrying that flag deadlocked on the mask
// path before this variant existed.
func (s *Server) broadcastCreatureValuesUpdateAtInInstance(mapID, instanceID uint32, guid uint64, fields map[int]uint32, x, y, z float32, phase uint32) {
	// Owner/private rows (Unit.cpp:13818-13840) cannot fan out raw:
	// the owner resolution takes motionMu, which the caller holds, so
	// they drop here instead of leaking to every viewer (the owner
	// still reads them from the create block / next unlocked update).
	for index := range fields {
		if creatureFieldVisibility(index) != 0 {
			public := make(map[int]uint32, len(fields))
			for i, value := range fields {
				if creatureFieldVisibility(i) == 0 {
					public[i] = value
				}
			}
			fields = public
			break
		}
	}
	if len(fields) == 0 {
		return
	}
	packet, err := s.buildCreatureValuesUpdate(guid, fields)
	if err != nil || packet == nil {
		return
	}
	s.fanOutCreatureValuesUpdateLocked(packet, mapID, instanceID, guid, x, y, z, phase)
}

// fanOutCreatureValuesUpdate delivers a built creature values-update block
// to an instance's sessions, distance-gated to the 100yd visibility range
// around (cx, cy, cz) when gated, instance-wide otherwise. The masked
// variant, when present, goes to viewers the loot sparkle is hidden from.
// C++ sends values updates only to players with the object at client
// (HaveAtClient), and the client set is built around the viewpoint
// viewpoint (UpdateVisibilityForPlayer visits around m_seer,
// Player.cpp:22798), so the gated distance leg is a union: a recipient
// qualifies on its body position or on its viewpoint position, matching
// the create helpers' viewpoint set plus the body-centered grid stream;
// an unresolvable viewpoint contributes nothing, never dropping a
// body-qualified recipient.
func (s *Server) fanOutCreatureValuesUpdate(packet *protocol.Packet, mapID, instanceID uint32, guid uint64, gated bool, cx, cy, cz float32, phase uint32) {
	s.fanOutCreatureValuesUpdateByViewer(func(uint64, uint64, bool) *protocol.Packet { return packet }, mapID, instanceID, guid, gated, cx, cy, cz, phase)
}

// fanOutCreatureValuesUpdateLocked is the motionMu-held form: the
// motion and seer lookups take their Locked twins so the autobalance
// caller (motionMu held) cannot self-deadlock re-locking motionMu.
func (s *Server) fanOutCreatureValuesUpdateLocked(packet *protocol.Packet, mapID, instanceID uint32, guid uint64, cx, cy, cz float32, phase uint32) {
	s.fanOutCreatureValuesUpdateByViewerLocked(func(uint64, uint64, bool) *protocol.Packet { return packet }, mapID, instanceID, guid, true, cx, cy, cz, phase, true)
}

func (s *Server) fanOutCreatureValuesUpdateByViewer(packetFor func(viewerGUID, viewerGroupID uint64, pendingBind bool) *protocol.Packet, mapID, instanceID uint32, guid uint64, gated bool, cx, cy, cz float32, phase uint32) {
	s.fanOutCreatureValuesUpdateByViewerLocked(packetFor, mapID, instanceID, guid, gated, cx, cy, cz, phase, false)
}

func (s *Server) fanOutCreatureValuesUpdateByViewerLocked(packetFor func(viewerGUID, viewerGroupID uint64, pendingBind bool) *protocol.Packet, mapID, instanceID uint32, guid uint64, gated bool, cx, cy, cz float32, phase uint32, locked bool) {
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for sess := range s.sessions {
		if !sess.authed || !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: sess, guid: sess.player.GUID, farsight: sess.player.FarsightGUID, x: sess.player.X, y: sess.player.Y, z: sess.player.Z})
	}
	s.sessionsMu.RUnlock()
	if gated && phase == 0 {
		phase = 1
	}
	// BuildUpdate visits within the object's GetVisibilityRange
	// (Object.cpp:3620-3627: DB override, then far-visible, else
	// map range), not a flat 100yd; the distance leg is 2D.
	visRange := s.visibilityRangeForMap(mapID)
	if gated {
		var motion *creatureMotion
		if locked {
			motion = s.findCreatureMotionLocked(mapID, instanceID, guid)
		} else {
			motion = s.findCreatureMotion(mapID, instanceID, guid)
		}
		if motion != nil {
			visRange = s.creatureVisibilityRange(mapID, motion.FarVisible, motion.VisibilityDistType)
			// BuildPacket's HaveAtClient leg keys on the stored
			// mask: the 261/SetPhaseMask override wins over the
			// spawn-row phase callers pass.
			phase = s.creatureEffectivePhaseMask(motion)
		}
	}
	for _, target := range targets {
		sess := target.sess
		if gated {
			if math.Hypot(float64(target.x-cx), float64(target.y-cy)) > visRange {
				seer := s.seerDeliveryPosition
				if locked {
					seer = s.seerDeliveryPositionLocked
				}
				if vx, vy, _, ok := seer(mapID, instanceID, target.guid, target.farsight); !ok || math.Hypot(float64(vx-cx), float64(vy-cy)) > visRange {
					continue
				}
			}
		}
		if gated && phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		packet := packetFor(sess.player.GUID, sess.groupID, sess.hasPendingBind())
		if packet == nil {
			continue
		}
		_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
	}
}
