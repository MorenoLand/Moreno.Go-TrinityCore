package world

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	gameObjectTypeMask             uint32 = 0x00000021
	gameObjectUpdateFlags          uint16 = 0x0350
	gameObjectValuesCount                 = 18
	transportGameObjectUpdateFlags uint16 = 0x0252
	gameObjectCreatedBy                   = 6 // OBJECT_FIELD_CREATED_BY (UpdateFields.h:397), size 2
	gameObjectDisplayID                   = 8
	gameObjectFlags                       = 9
	gameObjectParentRotation              = 10
	gameObjectDynamic                     = 14
	gameObjectFaction                     = 15
	gameObjectLevel                       = 16
	gameObjectBytes1                      = 17
)

// Game object types mirroring TrinityCore GameobjectTypes (SharedDefines.h:1592).
const (
	GameObjectTypeDoor                 uint8 = 0
	GameObjectTypeButton               uint8 = 1
	GameObjectTypeQuestGiver           uint8 = 2
	GameObjectTypeChest                uint8 = 3
	GameObjectTypeBinder               uint8 = 4
	GameObjectTypeGeneric              uint8 = 5
	GameObjectTypeTrap                 uint8 = 6
	GameObjectTypeChair                uint8 = 7
	GameObjectTypeSpellFocus           uint8 = 8
	GameObjectTypeText                 uint8 = 9
	GameObjectTypeGoober               uint8 = 10
	GameObjectTypeTransport            uint8 = 11
	GameObjectTypeAreaDamage           uint8 = 12
	GameObjectTypeCamera               uint8 = 13
	GameObjectTypeMapObject            uint8 = 14
	GameObjectTypeMOTransport          uint8 = 15
	GameObjectTypeDuelArbiter          uint8 = 16
	GameObjectTypeFishingNode          uint8 = 17
	GameObjectTypeRitual               uint8 = 18
	GameObjectTypeMailbox              uint8 = 19
	GameObjectTypeDOONotUse            uint8 = 20
	GameObjectTypeGuardPost            uint8 = 21
	GameObjectTypeSpellCaster          uint8 = 22
	GameObjectTypeMeetingStone         uint8 = 23
	GameObjectTypeFlagStand            uint8 = 24
	GameObjectTypeFishingHole          uint8 = 25
	GameObjectTypeFlagDrop             uint8 = 26
	GameObjectTypeMiniGame             uint8 = 27
	GameObjectTypeCapturePoint         uint8 = 29
	GameObjectTypeAuraGenerator        uint8 = 30
	GameObjectTypeDungeonDifficulty    uint8 = 31
	GameObjectTypeBarberChair          uint8 = 32
	GameObjectTypeDestructibleBuilding uint8 = 33
	GameObjectTypeGuildBank            uint8 = 34
	GameObjectTypeTrapDoor             uint8 = 35
)

// Game object states mirroring TrinityCore GOState (SharedDefines.h:1659-1663).
const (
	GameObjectStateActive    uint8 = 0 // open / active / pressed
	GameObjectStateReady     uint8 = 1 // closed / ready
	GameObjectStateDestroyed uint8 = 2 // already used, not yet reset (e.g. door opened by cannon fire)
)

type dynamicGameObjectState struct {
	GUID    uint64
	LowGUID uint32
	Entry   uint32
	// ScriptName is the gameobject_template ScriptName (GameObject.cpp:399
	// banks GetGOInfo()->ScriptId into LastUsedScriptID at load). The
	// gossip script-reload guard (MiscHandler.cpp:165-173) compares the
	// live script id against LastUsedScriptID; LastUsedScriptIDKnown
	// marks the banked value as initialized so runtime spawns without a
	// template row initialize on first sight instead of tripping.
	ScriptName            string
	SpawnScriptName       string // gameobject.ScriptName (ObjectMgr.cpp:2486): GetScriptId's spawn-row override (GameObject.cpp:2149-2151)
	LastUsedScriptID      uint32
	LastUsedScriptIDKnown bool
	OwnerGUID             uint64
	OwnerListed           bool   // in the owner's m_gameObj list (Unit::AddGameObject, Unit.cpp:5208); owner-stamped-but-unlisted GOs (transmitted chest/default, creature ritual) are invisible to GetGameObject/RemoveGameObject(spellid)/RemoveAllGameObjects
	NotSpawnedByDefault   bool   // !m_spawnedByDefault (GameObject.cpp:127 ctor true; only SummonGameObject's unlisted arm sets false, Object.cpp:2089) — respawn expiry despawns only when set (GameObject.cpp:607)
	SpellID               uint32 // creating spell, for Spell::cancel's RemoveGameObject(spellId) sweep (Spell.cpp:3255)
	FishingHandled        bool
	FishingUses           uint32
	FishingMaxOpens       uint32
	Map                   uint32
	InstanceID            uint32
	X                     float32
	Y                     float32
	Z                     float32
	Orientation           float32
	State                 uint8
	AnimProgress          uint8
	ArtKit                uint8
	Type                  uint8
	DisplayID             uint32
	Size                  float32
	IconName              string
	Flags                 uint32
	Faction               uint32
	Level                 uint32 // GAMEOBJECT_LEVEL: transport pause data0 (GameObject.cpp:365) or summon-object caster level (SpellEffects.cpp:4257)
	PhaseMask             uint32 // gameobject.phaseMask (InSamePhase gate, GameObject.cpp:2760)
	Data1                 uint32
	ParentRotation        [4]float32
	LocalRotation         [4]float32 // m_localRotation twin (GameObject.cpp:321, SetLocalRotation in Create); zero value = unset, readers fall back to identity
	AutoCloseTimer        *time.Timer
	DespawnTimer          *time.Timer
	RespawnTimer          *time.Timer // pending scheduleGameObjectRespawn timer; nil = no respawn pending (Map respawn-map twin for gameobjects)
	RespawnAt             time.Time   // absolute respawn deadline beside RespawnTimer: the GetGORespawnTime twin (Map.h:586-593), read by linked-respawn dependents
	// SpawnState is the state the GO was created with: the m_prevGoState twin
	// (GameObject.h:314). C++ sets it once in Create (GameObject.cpp:131,349)
	// and ResetDoorOrButton restores it (GameObject.cpp:1428) — it is NOT the
	// pre-use state.
	SpawnState           uint8
	LootState            uint8 // m_lootState twin (GameObject.cpp:126); valid only when LootStateSet, else the spawn snapshot (GO_READY) stands
	LootStateSet         bool
	LootStateUnitGUID    uint64            // m_lootStateUnitGUID twin (GameObject.cpp:2374-2377): unit passed with SetLootState, cleared when none
	RestockTime          int64             // m_restockTime twin (GameObject.cpp:2385-2386): chest restock deadline, unix seconds, 0 = none
	LootRecipientGUID    uint64            // m_lootRecipient twin (GameObject.h:335): player GUID set by SetLootRecipient (GameObject.cpp:2489), 0 = none
	LootRecipientGroupID uint64            // m_lootRecipientGroup twin (GameObject.h:336): group id (Go group key for the C++ low GUID), 0 = none
	smart                *smartScriptState // the GO's SmartScript state (SmartGameObjectAI twin), attached on first use by smartStateForGO
	RespawnDelaySec      int32             // m_respawnDelayTime twin (GameObject.cpp:1330-1336); valid only when RespawnDelaySet
	RespawnDelaySet      bool
	Active               bool                // m_isActive twin (Object.h:501); set by Battlefield::SpawnGameObject, instance OnGameObjectCreate arms and SMART_ACTION_SET_ACTIVE (48) via setGameObjectActive
	ActiveRegistered     bool                // m_activeNonPlayers membership: Map::AddToMap registers a GO only if already active at add time (Map.cpp:671-672), and WorldObject::setActive in-world registers only Unit/DynamicObject (Object.cpp:1035-1038) — a GO latched active after AddToMap (Battlefield.cpp:826-827, SmartAI/Lua SetActive) never registers and never ticks player-free
	FarVisible           bool                // m_isFarVisible twin (Object.h:503); WorldObject::SetFarVisible (Object.cpp:1049) via setGameObjectFarVisible; honored by the nearby-GO filter at MAX_VISIBILITY_DISTANCE unless a Large/Infinite override wins (GetVisibilityRange order)
	UseCount             uint32              // m_usetimes twin (GameObject.h:320); AddUse increments, GetUseCount reads
	RitualOwnerGUID      uint64              // summoning-ritual owner for ownerless GOs (m_ritualOwnerGUID twin, GameObject.cpp:1803)
	RitualUsers          map[uint64]struct{} // summoning-ritual unique participants (m_unique_users twin)
	CooldownUntilMS      int64               // template trap/goober Use-cooldown gate (m_cooldownTime twin, GameObject.cpp:1513)
	Hidden               bool
	IsRuntimeSpawn       bool
	ChairSlots           map[uint32]uint64 // chair slot index -> occupant player GUID (GAMEOBJECT_TYPE_CHAIR)
}

type gameObjectSpawn struct {
	GUID              uint32
	Entry             uint32
	Map               uint32
	X                 float32
	Y                 float32
	Z                 float32
	Orientation       float32
	RotationX         float32
	RotationY         float32
	RotationZ         float32
	RotationW         float32
	State             uint8
	AnimProgress      uint8
	ArtKit            uint8
	Type              uint8
	DisplayID         uint32
	Size              float32
	Flags             uint32
	Faction           uint32
	PhaseMask         uint32
	ParentRotation    [4]float32
	TransportProgress uint32
	TransportPeriod   uint32
	TransportGUID     uint64
	TransportX        float32
	TransportY        float32
	TransportZ        float32
	TransportO        float32
	OwnerGUID         uint64 // OBJECT_FIELD_CREATED_BY wire leg of SetOwnerGUID (GameObject.h:130)
	DynFlags          uint16 // GAMEOBJECT_DYNAMIC low half (GO_DYNFLAG_LO_*), per-observer quest activation
	Level             uint32 // GAMEOBJECT_LEVEL (transport pause / summon-object caster level; MO period rides TransportPeriod)
}

// goLargeDataIndex is the per-type `large` template field index behind
// GameObjectTemplate::IsLargeGameObject (GameObjectData.h:592-605);
// -1 for types that can never be large.
func goLargeDataIndex(goType uint8) int {
	switch goType {
	case GameObjectTypeButton:
		return 5
	case GameObjectTypeQuestGiver:
		return 9
	case GameObjectTypeGeneric:
		return 3
	case GameObjectTypeTrap:
		return 10
	case GameObjectTypeSpellFocus:
		return 5
	case GameObjectTypeGoober:
		return 13
	case GameObjectTypeSpellCaster:
		return 4
	case GameObjectTypeCapturePoint:
		return 18
	}
	return -1
}

// gameObjectVisibilityOverride is the SetVisibilityDistanceOverride leg
// of GameObject::Create (GameObject.cpp:422-427): Large (200) for
// large-flag types, then Infinite (MAX_VISIBILITY_DISTANCE) for
// door/flagstand/flagdrop/trapdoor, overwriting Large. large is the
// template `large` field value for the type (goLargeDataIndex).
func gameObjectVisibilityOverride(goType uint8, large int64) (float64, bool) {
	switch goType {
	case GameObjectTypeDoor, GameObjectTypeFlagStand, GameObjectTypeFlagDrop, GameObjectTypeTrapDoor:
		return maxVisibilityDistance, true
	}
	if goLargeDataIndex(goType) >= 0 && large != 0 {
		return 200, true
	}
	return 0, false
}

// maxGameObjectVisibilityOverrideForMap returns the widest Large/Infinite
// override among DB gameobject rows on the map, cached per map like the
// creature-addon twin (maxVisibilityDistanceOverrideForMap): template
// rows are static for the life of the process. A query failure caches 0.
func (s *Server) maxGameObjectVisibilityOverrideForMap(ctx context.Context, mapID uint32) float64 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	s.visOverrideMu.Lock()
	defer s.visOverrideMu.Unlock()
	if s.goVisOverrideMax == nil {
		s.goVisOverrideMax = make(map[uint32]float64)
	}
	if max, ok := s.goVisOverrideMax[mapID]; ok {
		return max
	}
	var max float64
	err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(CASE
			WHEN t.type IN (0, 24, 26, 35) THEN 533.33331298828125
			WHEN (t.type = 1 AND COALESCE(t.data5, 0) <> 0)
				OR (t.type = 2 AND COALESCE(t.data9, 0) <> 0)
				OR (t.type = 5 AND COALESCE(t.data3, 0) <> 0)
				OR (t.type = 6 AND COALESCE(t.data10, 0) <> 0)
				OR (t.type = 8 AND COALESCE(t.data5, 0) <> 0)
				OR (t.type = 10 AND COALESCE(t.data13, 0) <> 0)
				OR (t.type = 22 AND COALESCE(t.data4, 0) <> 0)
				OR (t.type = 29 AND COALESCE(t.data18, 0) <> 0) THEN 200
			ELSE 0 END), 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		WHERE g.map = ?`, mapID).Scan(&max)
	if err != nil {
		max = 0
	}
	s.goVisOverrideMax[mapID] = max
	return max
}

// playerCanDetectGameObject is the CanDetect leg of
// WorldObject::CanSeeOrDetect (Object.cpp:1652-1655) for a game-object
// target, which the nearby-GO sweep never ran: a stealthed trap
// (GAMEOBJECT_TYPE_TRAP data9, GameObject.cpp:376-380) carries
// STEALTH_TRAP value 70, an invisible trap (data11) INVISIBILITY_TRAP
// value 300, and a gameobject_addon invisibilityType/Value pair adds
// that type/value (GameObject.cpp:393-397; ObjectMgr.cpp:1372-1382
// validation: type >= TOTAL_INVISIBILITY_TYPES clears both, a typed
// zero value reads as 1). Invisibility judges presence plus value per
// type with no reciprocal arm (the target is not a Unit,
// Object.cpp:1698-1703); stealth judges contact, front arc, the 228
// misc-1 arm, then the level formula with the GO owner's level term
// (Object.cpp:1766-1768) and the player 30-yard cap. A GM-mode seer
// passes on the GM leg (Object.cpp:1622-1628); a nil observer fails
// open like the phase gate.
func (s *Server) playerCanDetectGameObject(observer *session, state playerState, x, y, z float32, goType uint8, trapStealthed, trapInvisible, addonInvisType, addonInvisValue int64, ownerGUID uint64) bool {
	invis := map[int32]int32{}
	if goType == GameObjectTypeTrap && trapInvisible != 0 {
		invis[3] += 300 // INVISIBILITY_TRAP
	}
	if addonInvisType >= 0 && addonInvisType < 12 && addonInvisValue != 0 {
		invis[int32(addonInvisType)] += int32(addonInvisValue)
	} else if addonInvisType > 0 && addonInvisType < 12 {
		invis[int32(addonInvisType)] += 1
	}
	stealthed := goType == GameObjectTypeTrap && trapStealthed != 0
	if len(invis) == 0 && !stealthed {
		return true
	}
	if observer == nil || observer.player == nil {
		return true
	}
	if observer.gmVisibilityDetect != 0 {
		return true
	}
	if len(invis) > 0 {
		detect := map[int32]int32{}
		for _, aura := range observer.loadedAuras() {
			if aura != nil && !aura.Stopped && aura.AuraType == spellAuraInvisibilityDetect {
				detect[aura.MiscValue] += int32(aura.Amount)
			}
		}
		observer.addPassiveAuraSumsByMisc(spellAuraInvisibilityDetect, detect)
		observer.addDrunkDetect(detect)
		for misc, value := range invis {
			if got, ok := detect[misc]; !ok || got < value {
				return false
			}
		}
	}
	if !stealthed {
		return true
	}
	combatReach := float32(1.5)
	if state.CombatReach > 0 {
		combatReach = state.CombatReach
	}
	dist := float32(distance3D(state.X, state.Y, state.Z, x, y, z))
	if dist < combatReach {
		return true
	}
	if !hasInArc(state.Orientation, state.X, state.Y, x, y, math.Pi) {
		return false
	}
	if observer.hasAuraTypeWithMiscValue(spellAuraDetectStealth, 1) {
		return true
	}
	level := uint32(1)
	if state.Level > 0 {
		level = uint32(state.Level)
	}
	detectionValue := int32(30) + int32(level-1)*5
	detectionValue += observer.auraModifierByMiscWithPassives(spellAuraStealthDetect, 1)
	if ownerGUID != 0 {
		if os := s.findSessionByGUID(ownerGUID); os != nil && os.player != nil && os.player.Level > 0 {
			detectionValue -= int32(os.player.Level-1) * 5
		} else if om := s.findCreatureMotion(state.Map, state.InstanceID, ownerGUID); om != nil && om.Level > 0 {
			detectionValue -= int32(om.Level-1) * 5
		}
	}
	detectionValue -= 70
	visibilityRange := float32(detectionValue)*0.3 + combatReach
	if visibilityRange > 30.0 {
		visibilityRange = 30.0
	}
	return visibilityRange > 0 && dist <= visibilityRange
}

// gameObjectTemplateTrapStealthInvisible reads a trap template's
// stealthed (data9) and invisible (data11) fields for the runtime-GO
// detect leg; a missing row reads as neither.
func (s *Server) gameObjectTemplateTrapStealthInvisible(ctx context.Context, entry uint32) (int64, int64) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0, 0
	}
	var stealthed, invisible int64
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(data9, 0), COALESCE(data11, 0) FROM gameobject_template WHERE entry = ? LIMIT 1`, entry).Scan(&stealthed, &invisible); err != nil {
		return 0, 0
	}
	return stealthed, invisible
}

func (s *Server) buildNearbyGameObjectUpdates(ctx context.Context, state playerState, includeTransportRoots bool, observer *session) (*protocol.Packet, int, error) {
	// Base range is the map range (GetVisibilityRange else-leg,
	// Object.cpp:1541), not the continent distance: plain GOs in
	// instances/BGs stay visible to 170/533.
	distance := s.visibilityRangeForMap(state.Map)
	if distance <= 0 {
		return nil, 0, nil
	}
	// GetVisibilityRange twin (Object.cpp:1534-1542): a Large/Infinite
	// override or a far-visible GO stays visible past the map range, so
	// the bounding-box prefilter widens to the widest of the three and
	// each row is range-checked against its own effective range below
	// (the nearby-creature precedent).
	boxDist := distance
	if maxOverride := s.maxGameObjectVisibilityOverrideForMap(ctx, state.Map); maxOverride > boxDist {
		boxDist = maxOverride
	}
	if s.anyFarVisibleGameObject(state.Map, state.InstanceID) {
		boxDist = maxVisibilityDistance
	}
	query := `SELECT g.guid, g.id, g.map, g.position_x, g.position_y, g.position_z, g.orientation, g.rotation0, g.rotation1, g.rotation2, g.rotation3, g.state, g.animprogress, t.type, t.displayId, t.size, COALESCE(ov.flags, ta.flags, 0), COALESCE(ov.faction, ta.faction, 0), 0, COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1), COALESCE(t.data3, 0), COALESCE(t.data4, 0), COALESCE(t.data5, 0), COALESCE(t.data9, 0), COALESCE(t.data10, 0), COALESCE(t.data13, 0), COALESCE(t.data18, 0), COALESCE(t.data11, 0), COALESCE(ga.invisibilityType, 0), COALESCE(ga.invisibilityValue, 0), COALESCE(g.spawntimesecs, 0), COALESCE(g.phaseMask, 0), COALESCE(t.data15, 0), COALESCE(t.data0, 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
		LEFT JOIN gameobject_overrides AS ov ON ov.spawnId = g.guid
		LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
		LEFT JOIN game_event_gameobject AS geg ON geg.guid = g.guid
		WHERE g.map = ? AND g.position_x BETWEEN ? AND ? AND g.position_y BETWEEN ? AND ?
		AND (g.spawnMask = 0 OR (g.spawnMask & 1) <> 0)
		AND (geg.eventEntry IS NULL OR geg.eventEntry = 0)
		ORDER BY g.guid`
	isGM := state.ExtraFlags&playerExtraGMOn != 0 || state.PlayerFlags&playerFlagGM != 0
	// InSamePhase leg (Object.h:324): the phase gate runs in the row
	// loop below, not SQL — a live record's SetPhaseMask
	// (GameObject.cpp:2444) wins over the DB row, so a GO phased in
	// by script streams to its new phase and a phased-out one stops
	// streaming. A nil observer keeps the phase-1 gate.
	observerPhase := uint32(1)
	if observer != nil {
		observerPhase = observer.currentPlayerPhaseMask()
	}
	// Event gameobjects spawn only while their event runs.
	goArgs := make([]any, 0, 4)
	goEventClause := gameEventSpawnClause("geg.eventEntry", s.activeEventList(ctx), &goArgs)
	query = strings.Replace(query, "AND (geg.eventEntry IS NULL OR geg.eventEntry = 0)", "AND "+goEventClause, 1)
	queryArgs := append([]any{state.Map, float64(state.X) - boxDist, float64(state.X) + boxDist, float64(state.Y) - boxDist, float64(state.Y) + boxDist}, goArgs...)
	rows, err := s.WorldStore.DB.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		fallbackQuery := `SELECT g.guid, g.id, g.map, g.position_x, g.position_y, g.position_z, g.orientation, g.rotation0, g.rotation1, g.rotation2, g.rotation3, g.state, g.animprogress, t.type, t.displayId, t.size, COALESCE(ta.flags, 0), COALESCE(ta.faction, 0), 0, COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1), COALESCE(t.data3, 0), COALESCE(t.data4, 0), COALESCE(t.data5, 0), COALESCE(t.data9, 0), COALESCE(t.data10, 0), COALESCE(t.data13, 0), COALESCE(t.data18, 0), COALESCE(t.data11, 0), COALESCE(ga.invisibilityType, 0), COALESCE(ga.invisibilityValue, 0), COALESCE(g.spawntimesecs, 0), COALESCE(g.phaseMask, 0), COALESCE(t.data15, 0), COALESCE(t.data0, 0)
			FROM gameobject AS g
			JOIN gameobject_template AS t ON t.entry = g.id
			LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
			LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
			WHERE g.map = ? AND g.position_x BETWEEN ? AND ? AND g.position_y BETWEEN ? AND ?
			AND (g.spawnMask = 0 OR (g.spawnMask & 1) <> 0)
			ORDER BY g.guid`
		rows, err = s.WorldStore.DB.QueryContext(ctx, fallbackQuery, state.Map, float64(state.X)-boxDist, float64(state.X)+boxDist, float64(state.Y)-boxDist, float64(state.Y)+boxDist)
		if err != nil {
			if missingTable(err) {
				return nil, 0, nil
			}
			return nil, 0, err
		}
	}
	defer rows.Close()
	updates := protocol.NewUpdateData()
	count := 0
	// A guid with two passing game_event_gameobject rows joins twice; the
	// grid holds it once, so the second row is dropped here.
	seenGUIDs := make(map[uint32]struct{})
	for rows.Next() {
		var spawn gameObjectSpawn
		var guid, entry, mapID, stateValue, animProgress, objectType, displayID, flags, faction, artKit int64
		var x, y, z, orientation, rotationX, rotationY, rotationZ, rotationW, size, parentRotation0, parentRotation1, parentRotation2, parentRotation3 float64
		var data3, data4, data5, data9, data10, data13, data18, data11, addonInvisType, addonInvisValue, spawnSecs, rowPhaseMask, data15, data0 int64
		if err := rows.Scan(&guid, &entry, &mapID, &x, &y, &z, &orientation, &rotationX, &rotationY, &rotationZ, &rotationW, &stateValue, &animProgress, &objectType, &displayID, &size, &flags, &faction, &artKit, &parentRotation0, &parentRotation1, &parentRotation2, &parentRotation3, &data3, &data4, &data5, &data9, &data10, &data13, &data18, &data11, &addonInvisType, &addonInvisValue, &spawnSecs, &rowPhaseMask, &data15, &data0); err != nil {
			return nil, count, err
		}
		if _, dup := seenGUIDs[uint32(guid)]; dup {
			continue
		}
		seenGUIDs[uint32(guid)] = struct{}{}
		// Create rejection (GameObject.cpp:301-319): MO_TRANSPORT cannot
		// be manually created and type >= MAX_GAMEOBJECT_TYPE (36)
		// crashes the client; neither streams as a plain GO row.
		if objectType == int64(GameObjectTypeMOTransport) || objectType >= 36 {
			continue
		}
		// Create animprogress switch (GameObject.cpp:353-391): trap and
		// fishing node never take the DB value (0), destructible
		// building is forced 255.
		switch uint8(objectType) {
		case GameObjectTypeTrap, GameObjectTypeFishingNode:
			animProgress = 0
		case GameObjectTypeDestructibleBuilding:
			animProgress = 255
		}
		// Effective range (GetVisibilityRange, Object.cpp:1534-1542):
		// the Large/Infinite override wins, then far-visible, else the
		// map range.
		largeByIndex := map[int]int64{3: data3, 4: data4, 5: data5, 9: data9, 10: data10, 13: data13, 18: data18}
		rowRange := distance
		if override, ok := gameObjectVisibilityOverride(uint8(objectType), largeByIndex[goLargeDataIndex(uint8(objectType))]); ok {
			rowRange = override
		} else if s.gameObjectFarVisible(state.Map, state.InstanceID, gameObjectGUID(uint32(guid), uint32(entry))) {
			rowRange = maxVisibilityDistance
		}
		// IsNeverVisible (GameObject.cpp:1256-1264): a server-only
		// spell focus (spellFocus.serverOnly, data3) never streams,
		// GM seers included — CanSeeOrDetect checks it before the
		// always-visible/GM legs (Object.cpp:1578-1581).
		if objectType == int64(GameObjectTypeSpellFocus) && data3 == 1 {
			continue
		}
		// IsAlwaysVisibleFor's transport/destructible-building leg
		// (GameObject.cpp:1272, checked before distance in
		// CanSeeOrDetect): such a row inside the sweep bbox streams
		// regardless of range (grid visitation bounds it in C++
		// the same way).
		if objectType != int64(GameObjectTypeTransport) && objectType != int64(GameObjectTypeDestructibleBuilding) && math.Hypot(x-float64(state.X), y-float64(state.Y)) > rowRange {
			continue
		}
		if !validMovementPosition(float32(x), float32(y), float32(z), float32(orientation)) {
			continue
		}
		if gameObjectLoadNoDespawn(uint8(objectType), spawnSecs, data3, data4, data5, data11) {
			flags |= int64(goFlagNoDespawn)
		}
		spawn.GUID = uint32(guid)
		spawn.Entry = uint32(entry)
		spawn.Map = uint32(mapID)
		spawn.X, spawn.Y, spawn.Z, spawn.Orientation = float32(x), float32(y), float32(z), normalizeOrientation(float32(orientation))
		spawn.RotationX, spawn.RotationY, spawn.RotationZ, spawn.RotationW = validatedGameObjectRotation(float32(rotationX), float32(rotationY), float32(rotationZ), float32(rotationW), spawn.Orientation)
		spawn.State, spawn.AnimProgress, spawn.ArtKit, spawn.Type = uint8(stateValue), uint8(animProgress), uint8(artKit), uint8(objectType)
		spawn.DisplayID, spawn.Size, spawn.Flags, spawn.Faction = uint32(displayID), float32(size), uint32(flags), uint32(faction)
		if spawn.Type == GameObjectTypeTransport {
			// GAMEOBJECT_LEVEL = transport.pause (data0) at Create
			// (GameObject.cpp:365, GameObjectData.h:201).
			spawn.Level = uint32(data0)
		}
		spawn.ParentRotation = validatedParentRotation([4]float32{float32(parentRotation0), float32(parentRotation1), float32(parentRotation2), float32(parentRotation3)})
		liveDyn := s.gameObjectState(state.Map, state.InstanceID, gameObjectGUID(spawn.GUID, spawn.Entry))
		if dyn := liveDyn; dyn != nil {
			// The live record's runtime field writes win over the spawn
			// row for a re-streaming viewer: state (SetGoState), artkit
			// (SetGoArtKit, GameObject.cpp:1448 — the DB row carries 0),
			// anim progress, flags (IN_USE/LOCKED toggles) and display
			// id (SetDisplayId, GameObject.cpp:2438 — the indexed-value
			// write banks it on the record). Copying State alone
			// reverted an artkit/flag/display change for every player
			// who streamed the GO in afterwards.
			spawn.State = dyn.State
			spawn.ArtKit = dyn.ArtKit
			spawn.AnimProgress = dyn.AnimProgress
			spawn.Flags = dyn.Flags
			spawn.DisplayID = dyn.DisplayID
			if dyn.Level != 0 {
				spawn.Level = dyn.Level
			}
		}
		// InSamePhase (Object.h:324) on the effective phase: the live
		// record's mask when one exists (SetPhaseMask,
		// GameObject.cpp:2444), else the DB row's. GM seers pass.
		effectivePhase := uint32(rowPhaseMask)
		if liveDyn != nil {
			effectivePhase = liveDyn.PhaseMask
		}
		if !isGM && luaRangePhase(effectivePhase)&luaRangePhase(observerPhase) == 0 {
			continue
		}
		// Destructible-building runtime overrides (damage/repair/
		// destruction-state spell effects): static GOs have no live state
		// object, so their flags/display/anim-progress live in the
		// destructible health record.
		if over := s.destructibleSpawnOverride(state.Map, state.InstanceID, spawn.GUID); over != nil {
			spawn.Flags = over.Flags
			spawn.DisplayID = over.DisplayID
			spawn.AnimProgress = over.AnimProgress
		}
		// Server-side visibility: script-hidden objects stay visible to
		// GMs the way SetVisible(false) units remain visible to GM seers.
		if !isGM && s.isGameObjectHiddenInInstance(state.Map, state.InstanceID, gameObjectGUID(spawn.GUID, spawn.Entry)) {
			continue
		}
		if s.spawnGroupHiddenFromSweep(ctx, state.Map, state.InstanceID, spawnTypeGameObject, spawn.GUID) {
			continue
		}
		if spawn.Type != GameObjectTypeTransport && spawn.Type != GameObjectTypeDestructibleBuilding && !s.playerCanDetectGameObject(observer, state, spawn.X, spawn.Y, spawn.Z, spawn.Type, data9, data11, addonInvisType, addonInvisValue, 0) {
			continue
		}
		// BuildValuesUpdate chest arm (GameObject.cpp:2602-2610): a
		// groupLootRules chest (data15) with a loot recipient on the
		// live record reads LOCKED|NOT_SELECTABLE to a non-allowed
		// observer; the stored flags stay untouched.
		if spawn.Type == GameObjectTypeChest && observer != nil && liveDyn != nil &&
			(liveDyn.LootRecipientGUID != 0 || liveDyn.LootRecipientGroupID != 0) {
			spawn.Flags = gameObjectChestFlagsForObserver(spawn.Flags, spawn.Type, uint32(data15),
				liveDyn.LootRecipientGUID, liveDyn.LootRecipientGroupID, observer.playerGUID, observer.groupID)
		}
		spawn.DynFlags = s.gameObjectQuestDynFlags(ctx, observer, spawn.Entry, spawn.Type, state.Map, state.InstanceID, gameObjectGUID(spawn.GUID, spawn.Entry), isGM)
		updates.AddUpdateBlock(buildGameObjectUpdate(spawn, false))
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, count, err
	}
	for _, passenger := range s.nearbyTransportObjectPassengers(state, distance) {
		if observer != nil && !observer.markTransportPassengerVisible(gameObjectGUID(passenger.GUID, passenger.Entry), passenger.TransportGUID) {
			continue
		}
		// Grid-stream phase leg (Object.cpp:1659-1662), the GO twin
		// of the creature filter above: DB GO rows are SQL-gated, but
		// transport GO passengers are appended unchecked. A passenger
		// whose stamped phase (loadTransportPassengers g.phaseMask, 0
		// read as PHASEMASK_NORMAL) misses the observer's phase is
		// dropped after marking; a nil observer fails open, as on the
		// attach path. The transport update tick reconciles the mark.
		if observer != nil {
			passengerPhase := passenger.PhaseMask
			if passengerPhase == 0 {
				passengerPhase = 1
			}
			if passengerPhase&observer.currentPlayerPhaseMask() == 0 {
				continue
			}
		}
		updates.AddUpdateBlock(buildGameObjectUpdate(passenger, false))
		count++
	}
	for _, dyn := range s.gameObjectStatesInInstance(state.Map, state.InstanceID) {
		if dyn.Hidden || !dyn.IsRuntimeSpawn || (!isGM && s.isGameObjectHiddenInInstance(state.Map, state.InstanceID, dyn.GUID)) {
			continue
		}
		dynRange := distance
		if override, ok := gameObjectVisibilityOverride(dyn.Type, s.gameObjectTemplateLarge(dyn.Entry, dyn.Type)); ok {
			dynRange = override
		} else if dyn.FarVisible {
			dynRange = maxVisibilityDistance
		}
		// IsAlwaysVisibleFor (GameObject.cpp:1267-1290): transports
		// and destructible buildings stream regardless of range,
		// and so does a GO for its owner seer. The friendly-to-owner
		// leg has no sweep twin yet (no reaction read on this path).
		ownerSeer := observer != nil && dyn.OwnerGUID != 0 && dyn.OwnerGUID == observer.playerGUID
		if dyn.Type != GameObjectTypeTransport && dyn.Type != GameObjectTypeDestructibleBuilding && !ownerSeer && math.Hypot(float64(dyn.X-state.X), float64(dyn.Y-state.Y)) > dynRange {
			continue
		}
		// IsNeverVisible spell-focus leg, runtime twin of the DB-row
		// gate above (template data3 read per focus spawn).
		if dyn.Type == GameObjectTypeSpellFocus && s.loadGameObjectTemplateData(ctx, dyn.Entry)[3] == 1 {
			continue
		}
		spawn := gameObjectSpawn{
			GUID:           dyn.LowGUID,
			OwnerGUID:      dyn.OwnerGUID,
			Entry:          dyn.Entry,
			Map:            dyn.Map,
			X:              dyn.X,
			Y:              dyn.Y,
			Z:              dyn.Z,
			Orientation:    dyn.Orientation,
			RotationX:      dynLocalRotation(&dyn)[0],
			RotationY:      dynLocalRotation(&dyn)[1],
			RotationZ:      dynLocalRotation(&dyn)[2],
			RotationW:      dynLocalRotation(&dyn)[3],
			State:          dyn.State,
			AnimProgress:   dyn.AnimProgress,
			ArtKit:         dyn.ArtKit,
			Type:           dyn.Type,
			DisplayID:      dyn.DisplayID,
			Size:           dyn.Size,
			Flags:          dyn.Flags,
			Faction:        dyn.Faction,
			PhaseMask:      dyn.PhaseMask,
			ParentRotation: dynParentRotation(&dyn),
			Level:          dyn.Level,
		}
		// Grid-stream phase leg (Object.cpp:1659-1662): runtime GOs
		// reach observers through the same visibility path as DB rows,
		// but this loop rebuilt the spawn without dyn.PhaseMask and
		// gated nothing. A nil observer fails open, as on the
		// passenger loop above.
		if observer != nil {
			dynPhase := dyn.PhaseMask
			if dynPhase == 0 {
				dynPhase = 1
			}
			if dynPhase&observer.currentPlayerPhaseMask() == 0 {
				continue
			}
		}
		if dyn.Type == GameObjectTypeTrap {
			stealthed, invisible := s.gameObjectTemplateTrapStealthInvisible(ctx, dyn.Entry)
			if !s.playerCanDetectGameObject(observer, state, dyn.X, dyn.Y, dyn.Z, dyn.Type, stealthed, invisible, 0, 0, dyn.OwnerGUID) {
				continue
			}
		}
		// BuildValuesUpdate chest arm (GameObject.cpp:2602-2610),
		// runtime twin of the DB-row leg above: groupLootRules is
		// chest data15.
		if dyn.Type == GameObjectTypeChest && observer != nil &&
			(dyn.LootRecipientGUID != 0 || dyn.LootRecipientGroupID != 0) {
			spawn.Flags = gameObjectChestFlagsForObserver(spawn.Flags, dyn.Type,
				s.loadGameObjectTemplateData(ctx, dyn.Entry)[15],
				dyn.LootRecipientGUID, dyn.LootRecipientGroupID, observer.playerGUID, observer.groupID)
		}
		spawn.DynFlags = s.gameObjectQuestDynFlags(ctx, observer, spawn.Entry, spawn.Type, state.Map, state.InstanceID, dyn.GUID, isGM)
		updates.AddUpdateBlock(buildGameObjectUpdate(spawn, false))
		count++
	}
	if includeTransportRoots {
		for _, transport := range s.nearbyTransportSpawns(state, distance) {
			updates.AddUpdateBlock(buildGameObjectUpdate(transport, false))
			count++
		}
	}
	if count == 0 {
		return nil, 0, nil
	}
	packet, err := updates.BuildPacket(s.compressionLevel())
	return packet, count, err
}

func buildGameObjectUpdate(spawn gameObjectSpawn, isNew bool) []byte {
	if spawn.Type == GameObjectTypeMOTransport {
		return buildTransportGameObjectUpdate(spawn, protocol.UpdateCreateObject)
	}
	rawGUID := gameObjectGUID(spawn.GUID, spawn.Entry)
	values := make([]uint32, gameObjectValuesCount)
	values[0] = uint32(rawGUID)
	values[1] = uint32(rawGUID >> 32)
	values[2] = gameObjectTypeMask
	values[objectFieldEntry] = spawn.Entry
	values[4] = math.Float32bits(spawn.Size)
	values[gameObjectCreatedBy] = uint32(spawn.OwnerGUID)
	values[gameObjectCreatedBy+1] = uint32(spawn.OwnerGUID >> 32)
	values[gameObjectDisplayID] = spawn.DisplayID
	values[gameObjectFlags] = spawn.Flags
	values[gameObjectParentRotation] = math.Float32bits(spawn.ParentRotation[0])
	values[gameObjectParentRotation+1] = math.Float32bits(spawn.ParentRotation[1])
	values[gameObjectParentRotation+2] = math.Float32bits(spawn.ParentRotation[2])
	values[gameObjectParentRotation+3] = math.Float32bits(spawn.ParentRotation[3])
	values[gameObjectDynamic] = gameObjectDynamicValue(spawn)
	values[gameObjectFaction] = spawn.Faction
	values[gameObjectBytes1] = uint32(spawn.State) | uint32(spawn.Type)<<8 | uint32(spawn.ArtKit)<<16 | uint32(spawn.AnimProgress)<<24
	if spawn.Type == GameObjectTypeMOTransport && spawn.TransportPeriod > 0 {
		values[gameObjectLevel] = spawn.TransportPeriod
	} else {
		values[gameObjectLevel] = spawn.Level
	}
	mask := protocol.NewUpdateMask(len(values))
	for index, value := range values {
		// GAMEOBJECT_DYNAMIC is UF_FLAG_DYNAMIC: forced into every
		// block even at zero (_fieldNotifyFlags default, Object.cpp:76;
		// BuildValuesUpdate Object.cpp:496).
		if value != 0 || index == gameObjectDynamic {
			_ = mask.Set(index)
		}
	}
	block := protocol.NewBuffer(256)
	block.WriteU8(createObjectUpdateType(isNew))
	block.WritePackedGUID(rawGUID)
	block.WriteU8(5)
	block.WriteU16(gameObjectUpdateFlags)
	if spawn.TransportGUID != 0 {
		block.WritePackedGUID(spawn.TransportGUID)
	} else {
		block.WriteU8(0)
	}
	block.WriteF32(spawn.X)
	block.WriteF32(spawn.Y)
	block.WriteF32(spawn.Z)
	if spawn.TransportGUID != 0 {
		block.WriteF32(spawn.TransportX)
		block.WriteF32(spawn.TransportY)
		block.WriteF32(spawn.TransportZ)
	} else {
		block.WriteF32(spawn.X)
		block.WriteF32(spawn.Y)
		block.WriteF32(spawn.Z)
	}
	block.WriteF32(spawn.Orientation)
	block.WriteF32(0)
	block.WriteU32(spawn.GUID)
	block.WriteU64(packGameObjectRotation(spawn.RotationX, spawn.RotationY, spawn.RotationZ, spawn.RotationW))
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index, value := range values {
		if mask.Has(index) {
			block.WriteU32(value)
		}
	}
	return block.Bytes()
}

func buildGameObjectMovementUpdate(spawn gameObjectSpawn) []byte {
	if spawn.Type != GameObjectTypeMOTransport {
		return nil
	}
	return buildTransportGameObjectUpdate(spawn, protocol.UpdateValues)
}

func buildTransportGameObjectUpdate(spawn gameObjectSpawn, updateType uint8) []byte {
	rawGUID := transportGUID(spawn.GUID)
	values := make([]uint32, gameObjectValuesCount)
	values[0] = uint32(rawGUID)
	values[1] = uint32(rawGUID >> 32)
	values[2] = gameObjectTypeMask
	values[objectFieldEntry] = spawn.Entry
	values[4] = math.Float32bits(spawn.Size)
	values[gameObjectCreatedBy] = uint32(spawn.OwnerGUID)
	values[gameObjectCreatedBy+1] = uint32(spawn.OwnerGUID >> 32)
	values[gameObjectDisplayID] = spawn.DisplayID
	values[gameObjectFlags] = spawn.Flags
	values[gameObjectParentRotation] = math.Float32bits(spawn.ParentRotation[0])
	values[gameObjectParentRotation+1] = math.Float32bits(spawn.ParentRotation[1])
	values[gameObjectParentRotation+2] = math.Float32bits(spawn.ParentRotation[2])
	values[gameObjectParentRotation+3] = math.Float32bits(spawn.ParentRotation[3])
	values[gameObjectDynamic] = gameObjectDynamicValue(spawn)
	values[gameObjectFaction] = spawn.Faction
	values[gameObjectBytes1] = uint32(spawn.State) | uint32(spawn.Type)<<8 | uint32(spawn.ArtKit)<<16 | uint32(spawn.AnimProgress)<<24
	if spawn.Type == GameObjectTypeMOTransport && spawn.TransportPeriod > 0 {
		values[gameObjectLevel] = spawn.TransportPeriod
	} else {
		values[gameObjectLevel] = spawn.Level
	}
	block := protocol.NewBuffer(256)
	if updateType == protocol.UpdateValues {
		block.WriteU8(protocol.UpdateValues)
		block.WritePackedGUID(rawGUID)
		// Transport::BuildUpdate (Transport.cpp:758-768) sends the
		// changed-field mask map-wide: GAMEOBJECT_DYNAMIC (progress)
		// plus GAMEOBJECT_BYTES_1, whose GoState byte flips on the
		// pending-stop READY/ACTIVE transitions. DYNAMIC-only left
		// clients with stale state until a create/stream block.
		mask := protocol.NewUpdateMask(len(values))
		_ = mask.Set(gameObjectDynamic)
		_ = mask.Set(gameObjectBytes1)
		block.WriteU8(uint8(mask.BlockCount()))
		mask.AppendTo(block)
		if gameObjectDynamic < gameObjectBytes1 {
			block.WriteU32(values[gameObjectDynamic])
			block.WriteU32(values[gameObjectBytes1])
		} else {
			block.WriteU32(values[gameObjectBytes1])
			block.WriteU32(values[gameObjectDynamic])
		}
		return block.Bytes()
	}
	block.WriteU8(updateType)
	block.WritePackedGUID(rawGUID)
	block.WriteU8(5)
	block.WriteU16(transportGameObjectUpdateFlags)
	block.WriteF32(spawn.X)
	block.WriteF32(spawn.Y)
	block.WriteF32(spawn.Z)
	block.WriteF32(spawn.Orientation)
	block.WriteU32(spawn.GUID)
	block.WriteU32(spawn.TransportProgress)
	block.WriteU64(packGameObjectRotation(spawn.RotationX, spawn.RotationY, spawn.RotationZ, spawn.RotationW))
	mask := protocol.NewUpdateMask(len(values))
	for index, value := range values {
		// GAMEOBJECT_DYNAMIC forced even at zero (Object.cpp:76,496);
		// a transport at progress 0 carries dynamic 0.
		if value != 0 || index == gameObjectDynamic {
			_ = mask.Set(index)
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

func gameObjectGUID(guid, entry uint32) uint64 {
	if guid == 0 {
		return 0 // ObjectGuid ctor (ObjectGuid.h:130): zero counter is the empty GUID
	}
	return uint64(guid) | uint64(entry)<<24 | uint64(0xF110)<<48
}

func transportGUID(guid uint32) uint64 {
	if guid == 0 {
		return 0 // ObjectGuid ctor (ObjectGuid.h:131): zero counter is the empty GUID
	}
	return uint64(guid) | uint64(0x1FC0)<<48
}

func gameObjectDynamicValue(spawn gameObjectSpawn) uint32 {
	if (spawn.Type == GameObjectTypeTransport || spawn.Type == GameObjectTypeMOTransport) && spawn.TransportPeriod > 0 {
		progress := uint16(uint32(float32(spawn.TransportProgress%spawn.TransportPeriod) / float32(spawn.TransportPeriod) * 65535))
		return uint32(progress)<<16 | uint32(spawn.DynFlags)
	}
	return 0xFFFF0000 | uint32(spawn.DynFlags)
}

func packGameObjectRotation(x, y, z, w float32) uint64 {
	norm := math.Sqrt(float64(x*x + y*y + z*z + w*w))
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		x, y, z, w = 0, 0, 0, 1
	} else {
		x, y, z, w = float32(float64(x)/norm), float32(float64(y)/norm), float32(float64(z)/norm), float32(float64(w)/norm)
	}
	const packYZ int64 = 1 << 20
	const packX int64 = packYZ << 1
	const packYZMask int64 = (packYZ << 1) - 1
	const packXMask int64 = (packX << 1) - 1
	wSign := int64(1)
	if w < 0 {
		wSign = -1
	}
	// C++ multiplies in float (m_localRotation.x * PACK_X, GameObject.cpp:2180-2182).
	packedX := (int64(int32(x*float32(packX))) * wSign) & packXMask
	packedY := (int64(int32(y*float32(packYZ))) * wSign) & packYZMask
	packedZ := (int64(int32(z*float32(packYZ))) * wSign) & packYZMask
	return uint64(packedZ | packedY<<21 | packedX<<42)
}

// GO_DYNFLAG_LO_* (SharedDefines.h:1651-1654): the GAMEOBJECT_DYNAMIC
// low-half bits BuildValuesUpdate derives per observer
// (GameObject.cpp:2565-2585).
const (
	goDynFlagLOActivate uint16 = 0x01
	goDynFlagLOSparkle  uint16 = 0x08
)

// gameObjectQuestDynFlags is the GAMEOBJECT_DYNAMIC switch of
// GameObject::BuildValuesUpdate (GameObject.cpp:2565-2585) for create
// blocks: questgiver activates, chest/goober activate+sparkle (GM
// seers activate regardless), generic sparkles — each gated on
// ActivateToQuest for the observer. A nil observer (no player
// target) reads 0, the C++ !target early return.
func (s *Server) gameObjectQuestDynFlags(ctx context.Context, observer *session, entry uint32, goType uint8, mapID, instanceID uint32, guid uint64, isGM bool) uint16 {
	if observer == nil {
		return 0
	}
	switch goType {
	case GameObjectTypeQuestGiver:
		if observer.activateToQuest(ctx, entry, goType, mapID, instanceID, guid) {
			return goDynFlagLOActivate
		}
	case GameObjectTypeChest, GameObjectTypeGoober:
		if observer.activateToQuest(ctx, entry, goType, mapID, instanceID, guid) {
			return goDynFlagLOActivate | goDynFlagLOSparkle
		}
		if isGM {
			return goDynFlagLOActivate
		}
	case GameObjectTypeGeneric:
		if observer.activateToQuest(ctx, entry, goType, mapID, instanceID, guid) {
			return goDynFlagLOSparkle
		}
	}
	return 0
}

// activateToQuest is GameObject::ActivateToQuest
// (GameObject.cpp:1347-1397): HasQuestForGO wins outright, then the
// LoadGameObjectForQuests store gate (ObjectMgr.cpp:8673-8722), then
// the per-type arm. Template fields: chest.questId data8 /
// chest.lootId data1, _generic.questID data5, goober.questId data1
// (GameObjectData.h). The chest loot-state read uses the live record
// when one exists (unset reads GO_READY, the spawn snapshot).
func (s *session) activateToQuest(ctx context.Context, entry uint32, goType uint8, mapID, instanceID uint32, guid uint64) bool {
	if s == nil || s.server == nil {
		return false
	}
	if s.hasQuestForGO(ctx, int32(entry)) {
		return true
	}
	tpl := s.server.loadGameObjectTemplateData(ctx, entry)
	if !s.server.gameObjectForQuests(ctx, goType, tpl) {
		return false
	}
	switch goType {
	case GameObjectTypeQuestGiver:
		status, err := s.questDialogStatusFromRelations(ctx, entry, "gameobject_questender", "gameobject_queststarter")
		return err == nil && status > questDialogUnavailable
	case GameObjectTypeChest:
		if dyn := s.server.gameObjectState(mapID, instanceID, guid); dyn != nil && dyn.LootStateSet && dyn.LootState == goLootStateNotReady {
			return false
		}
		questID := tpl[8]
		if (questID != 0 && s.questStatusIs(ctx, questID, questStatusIncomplete)) || s.haveQuestLootForPlayer(ctx, tpl[1]) {
			if bgTypeID, _, _, bgOK := battlegroundTypeForMap(s.player.Map); bgOK && bgTypeID == 1 && s.bgData.InstanceID != 0 {
				return s.server.avMineActivatable(s.player.Map, entry, uint8(teamForRace(s.player.Race)+1))
			}
			return true
		}
	case GameObjectTypeGeneric:
		questID := int32(tpl[5])
		return questID == -1 || (questID > 0 && s.questStatusIs(ctx, uint32(questID), questStatusIncomplete))
	case GameObjectTypeGoober:
		questID := int32(tpl[1])
		return questID == -1 || (questID > 0 && s.questStatusIs(ctx, uint32(questID), questStatusIncomplete))
	}
	return false
}

// gameObjectForQuests is ObjectMgr::IsGameObjectForQuests against the
// LoadGameObjectForQuests store rule (ObjectMgr.cpp:8689-8719):
// questgivers always, chests with a questId or quest loot, generic /
// goober only with questID > 0 (so the -1 arm in ActivateToQuest is
// reachable only through HasQuestForGO, exactly as in C++).
func (s *Server) gameObjectForQuests(ctx context.Context, goType uint8, tpl [24]uint32) bool {
	switch goType {
	case GameObjectTypeQuestGiver:
		return true
	case GameObjectTypeChest:
		return tpl[8] != 0 || s.haveQuestLoot(ctx, tpl[1])
	case GameObjectTypeGeneric:
		return int32(tpl[5]) > 0
	case GameObjectTypeGoober:
		return int32(tpl[1]) > 0
	}
	return false
}

// haveQuestLoot is LootTemplates_Gameobject.HaveQuestLootFor
// (LootMgr.cpp:198-206) over direct gameobject_loot_template rows;
// reference-template recursion has no twin here.
func (s *Server) haveQuestLoot(ctx context.Context, lootID uint32) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || lootID == 0 {
		return false
	}
	var n int64
	err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM gameobject_loot_template WHERE Entry = ? AND COALESCE(QuestRequired, 0) <> 0`, lootID).Scan(&n)
	return err == nil && n > 0
}

// haveQuestLootForPlayer is HaveQuestLootForPlayer
// (LootMgr.cpp:208-216): a quest-required row whose item an
// incomplete quest in the log still needs. Reference recursion and
// condition rows stay out, as in haveQuestLoot.
func (s *session) haveQuestLootForPlayer(ctx context.Context, lootID uint32) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || lootID == 0 {
		return false
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx,
		`SELECT Item FROM gameobject_loot_template WHERE Entry = ? AND COALESCE(QuestRequired, 0) <> 0`, lootID)
	if err != nil {
		return false
	}
	defer rows.Close()
	var items []uint32
	for rows.Next() {
		var item int64
		if rows.Scan(&item) == nil && item > 0 {
			items = append(items, uint32(item))
		}
	}
	if len(items) == 0 {
		return false
	}
	for _, questID := range s.luaQuestLogIDs(ctx) {
		row := s.luaQuestStatusRow(ctx, questID)
		if !row.found || row.status != questStatusIncomplete {
			continue
		}
		data, ok := s.luaQuestObjectives(ctx, questID)
		if !ok {
			continue
		}
		for index := range data.RequiredItemID {
			if data.RequiredItemID[index] == 0 || int64(row.itemCounts[index]) >= int64(data.RequiredItemCount[index]) {
				continue
			}
			for _, item := range items {
				if item == data.RequiredItemID[index] {
					return true
				}
			}
		}
	}
	return false
}

// questStatusIs reads GetQuestStatus(questID) == status through the
// characterQuestStatus twin; quest 0 never matches (C++
// GetQuestStatus(0) reads QUEST_STATUS_NONE).
func (s *session) questStatusIs(ctx context.Context, questID uint32, status int64) bool {
	if questID == 0 {
		return false
	}
	got, err := s.characterQuestStatus(ctx, questID)
	return err == nil && got == status
}

// goCannotBeUsedUnderImmunity mirrors GameObjectTemplate::CannotBeUsedUnderImmunity
// (GameObjectData.h:497-513): per-type noDamageImmune template fields; chests
// can never be opened while immune (C++ hardcodes true for GAMEOBJECT_TYPE_CHEST).
func goCannotBeUsedUnderImmunity(goType uint8, tpl [24]uint32) bool {
	switch goType {
	case GameObjectTypeDoor: // door.noDamageImmune (data3)
		return tpl[3] != 0
	case GameObjectTypeButton: // button.noDamageImmune (data4)
		return tpl[4] != 0
	case GameObjectTypeQuestGiver: // questgiver.noDamageImmune (data5)
		return tpl[5] != 0
	case GameObjectTypeChest:
		return true
	case GameObjectTypeGoober: // goober.noDamageImmune (data11)
		return tpl[11] != 0
	case GameObjectTypeFlagStand: // flagstand.noDamageImmune (data5)
		return tpl[5] != 0
	case GameObjectTypeFlagDrop: // flagdrop.noDamageImmune (data3)
		return tpl[3] != 0
	}
	return false
}

// goIsUsableMounted mirrors GameObjectTemplate::IsUsableMounted
// (GameObjectData.h:436-448): mailbox is always usable mounted, barber chairs
// never, questgiver/text/goober/spellcaster read their type's allowMounted
// template field; everything else defaults to not usable mounted.
func goIsUsableMounted(goType uint8, tpl [24]uint32) bool {
	switch goType {
	case GameObjectTypeMailbox:
		return true
	case GameObjectTypeBarberChair:
		return false
	case GameObjectTypeQuestGiver: // questgiver.allowMounted (data8)
		return tpl[8] != 0
	case GameObjectTypeText: // text.allowMounted (data3)
		return tpl[3] != 0
	case GameObjectTypeGoober: // goober.allowMounted (data17)
		return tpl[17] != 0
	case GameObjectTypeSpellCaster: // spellcaster.allowMounted (data3)
		return tpl[3] != 0
	}
	return false
}

// handleGameObjectUse processes CMSG_GAMEOBJ_USE (0x0B1).
// Reference: WorldSession::HandleGameObjectUseOpcode (SpellHandler.cpp:300) -> GameObject::Use (GameObject.cpp:1290).
// admitGameObjectUse applies the GameObject::Use template-cooldown gate
// (GameObject.cpp:1513-1518): trap.cooldown / goober.cooldown
// (GameObjectTemplate::GetCooldown, GameObjectData.h:582) arm m_cooldownTime,
// and a use inside the window is dropped before the type switch; the window
// re-arms on every admitted use. Other types have no template cooldown, so
// no gate. Returns false when the use is blocked.
func (s *session) admitGameObjectUse(entry uint32, goState *dynamicGameObjectState) bool {
	if s == nil || s.server == nil || goState == nil {
		return true
	}
	if goState.Type != GameObjectTypeTrap && goState.Type != GameObjectTypeGoober {
		return true
	}
	cd := s.server.gameObjectTemplateCooldown(entry, goState.Type)
	if cd <= 0 {
		return true
	}
	now := time.Now().UnixMilli()
	s.server.objectsMu.Lock()
	blocked := now < goState.CooldownUntilMS
	if !blocked {
		goState.CooldownUntilMS = now + int64(cd)*1000
	}
	s.server.objectsMu.Unlock()
	return !blocked
}

// useGooberGameObject runs the GameObject::Use GAMEOBJECT_TYPE_GOOBER arm
// (GameObject.cpp:1630-1696). It is shared by the CMSG_GAMEOBJ_USE path and
// the lockpick path: Spell::SendLoot answers a lockpicked goober with
// gameObjTarget->Use(player) directly (SpellEffects.cpp:1892-1895) — the
// gossip-hello hook, template cooldown gate, and this arm — instead of a
// loot window.
func (s *session) useGooberGameObject(ctx context.Context, guid uint64, entry uint32, goState *dynamicGameObjectState) {
	// GameObject::Use GAMEOBJECT_TYPE_GOOBER arm (GameObject.cpp:1630-1696).
	tpl := s.loadGooberTemplate(ctx, entry)
	// GameObject::Use GAMEOBJECT_TYPE_GOOBER arm (GameObject.cpp): the
	// pageId and gossipID arms are exclusive — the page shows or the gossip
	// menu opens, never both.
	if tpl.pageID != 0 {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(guid)
		_ = s.write(uint16(protocol.OpcodeSMSG_GAMEOBJECT_PAGETEXT), buf.Bytes(), true)
	} else if tpl.gossipID != 0 {
		// PrepareGossipMenu(gossipID) with showQuests=false, then
		// SendPreparedGossip (GameObject.cpp GOOBER arm): the menu lists
		// only GOSSIP_OPTION_GOSSIP options for goober sources
		// (Player.cpp:14474-14484), and the arm continues into the quest
		// gate / kill credit / spell below rather than returning.
		s.gossipClosed = false
		gossipMenu, gerr := s.prepareGameObjectGossip(ctx, guid, entry, tpl.gossipID, s.gameObjectDefaultGossipMenuID(ctx, entry, GameObjectTypeGoober), false)
		if gerr != nil {
			s.debug("goober gossip load failed", "account", s.accountName, "entry", entry, "menu", tpl.gossipID, "error", gerr)
		} else {
			s.gossip = gossipMenu
			if serr := s.sendGossipMenu(); serr != nil {
				s.debug("goober gossip response failed", "account", s.accountName, "entry", entry, "error", serr)
			}
		}
	}
	// The eventId arm (GameObject.cpp:1653-1656): ScriptsStart on
	// the event script, then EventInform, both before the quest
	// gate — they fire even when the gate then blocks the use. The
	// SmartAI leg of the inform fires with no invoker, like
	// SmartGameObjectAI::EventInform (SmartAI.cpp:1094-1095).
	if tpl.eventID != 0 {
		s.server.scriptsStart(ctx, goState.Map, goState.InstanceID, scriptsEvent, tpl.eventID, scriptPlayerObject(s), scriptGameObjectObject(goState))
		s.server.gameObjectEventInform(ctx, goState.Map, goState.InstanceID, guid, tpl.eventID, s.playerGUID)
	}
	// The quest gate: with a questId and no incomplete quest, C++ breaks
	// out of the switch — no kill credit, no state change, no spell. The
	// gate only applies when the quest template exists (GameObject.cpp:1658:
	// sObjectMgr->GetQuestTemplate(questId)); a bogus questId never blocks.
	if tpl.questID != 0 {
		questExists := false
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			questExists = characterQuestTemplateExists(ctx, s.server.WorldStore.DB, tpl.questID)
		}
		if questExists {
			status, _ := s.characterQuestStatus(ctx, tpl.questID)
			if status != questStatusIncomplete {
				return
			}
		}
	}
	// Player::KillCreditGO: group members at group reward distance share
	// it (GameObject.cpp:1666-1672; Player::IsAtGroupRewardDistance,
	// Player.cpp:24160-24173 — the distance anchor is the GO, and a dead
	// member's distance anchors on their corpse via groupRewardAnchorPos).
	s.creditQuestGOActivation(ctx, entry, guid)
	if s.groupID != 0 && s.server != nil {
		inDungeon := s.isDungeonMap(goState.Map)
		for _, m := range s.server.getGroupSessions(s.groupID) {
			if m == s || m.player == nil {
				continue
			}
			if m.player.Map != goState.Map || m.player.InstanceID != goState.InstanceID {
				continue
			}
			mx, my, mz := groupRewardAnchorPos(m)
			if inDungeon || adjustedDistance3D(distance3D(goState.X, goState.Y, goState.Z, mx, my, mz), groupRewardAnchorReach(m), 0) <= s.server.Config.MaxGroupXPDistance {
				m.creditQuestGOActivation(ctx, entry, guid)
			}
		}
	}
	// GameObject.cpp:1675-1676: the linked trap fires after kill credit
	// and before the GO_ACTIVATED state change below.
	s.triggerLinkedTrapGameObject(ctx, goState, tpl.linkedTrapID)
	// SetFlag(GO_FLAG_IN_USE) + SetLootState(GO_ACTIVATED, user)
	// (GameObject.cpp:1678-1679): the flag rides the values update and
	// the loot-state write fires OnLootStateChanged with the user as
	// invoker; the scheduled reset clears both (the GO_ACTIVATED ->
	// GO_JUST_DEACTIVATED -> GO_READY chain, GameObject.cpp:710-714).
	s.server.setGameObjectFlag(goState.Map, goState.InstanceID, guid, goFlagInUse)
	s.server.objectsMu.Lock()
	goState.LootState = goLootStateActivated
	goState.LootStateSet = true
	goState.LootStateUnitGUID = s.playerGUID // SetLootState(GO_ACTIVATED, user)
	s.server.objectsMu.Unlock()
	s.server.fireGameObjectLootStateChanged(goState.Map, goState.InstanceID, guid, goLootStateActivated, s.playerGUID)
	if tpl.customAnim != 0 {
		s.server.broadcastGameObjectCustomAnimInInstance(goState.Map, goState.InstanceID, guid, uint32(goState.AnimProgress))
	} else {
		s.server.setGameObjectStateInInstance(goState.Map, goState.InstanceID, guid, GameObjectStateActive)
	}
	// GameObject.cpp:1689: m_cooldownTime = GetGameTimeMS() +
	// GetAutoCloseTime(). The arm OVERWRITES the head gate's data6 re-arm
	// (admitGameObjectUse), so the effective re-use block window is the
	// raw autoCloseTime (data3, milliseconds) — not data6 seconds. A goober
	// with cooldown=30/autoCloseTime=2000 blocks re-use for 2s in C++;
	// without this overwrite Go blocked it for 30s. When data6 is 0 the
	// head gate never fires and this write is inert, like C++.
	s.server.objectsMu.Lock()
	goState.CooldownUntilMS = time.Now().UnixMilli() + int64(tpl.autoCloseTime)
	s.server.objectsMu.Unlock()
	// The GO_ACTIVATED update arm fires at the next tick and the
	// GO_JUST_DEACTIVATED arm re-readies the state when the template
	// carries a lockId or an autoCloseTime (GameObject.cpp:797-798) — a
	// lockId-only goober re-readies immediately, like the C++ next-tick
	// transition; otherwise the goober stays ACTIVE and is immediately
	// reusable, so no reset is scheduled.
	if tpl.autoCloseTime > 0 {
		s.server.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, time.Duration(tpl.autoCloseTime)*time.Millisecond, false)
	} else if tpl.lockID != 0 {
		s.server.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, 0, false)
	} else if tpl.consumable != 0 {
		// m_cooldownTime = now + 0: the next Update deactivates and a
		// consumable goober despawns (the server twin's leg).
		s.server.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, 0, false)
	}
	// The spell is data10 in this TrinityCore layout (GameObjectData.h:171);
	// the old code cast data1 (the questId) as the spell. GameObject.cpp:1686-1696
	// sets spellCaster = nullptr, so the Use() tail (GameObject.cpp:2092-2097)
	// casts with the GO itself as caster (Object::CastSpell, non-triggered)
	// — not the user. The cast rides the creature pipeline on a synthetic
	// BaseIsGameObject motion, the SmartAI GO-cast precedent
	// (smartActionCastGO), which exempts the unit-only CheckCast arms for a
	// non-unit caster; the deferred-fire rebuild leg covers cast-time
	// goober spells via syntheticGOMotion.
	if tpl.spellID != 0 && s.admitUseTailSpell(tpl.spellID, entry, goState.Type) {
		if motion := s.server.syntheticGOMotion(goState.Map, goState.InstanceID, guid); motion != nil {
			s.server.castCreatureSpell(ctx, motion, tpl.spellID, s.playerGUID)
		}
	}

}

// admitUseTailSpell mirrors the GameObject::Use tail (GameObject.cpp:2078-2097):
// a use-tail spellId with no DBC entry is offered to the OutdoorPvP manager
// first; a handled spell returns without casting, an unhandled one logs the
// unknown-spell error and returns. Known spells proceed to the cast. The
// known-spell HandleCustomSpell call (GameObject.cpp:2089) is not wired: its
// result is discarded, and with no OutdoorPvP zones registered in Go the
// dispatch is a no-op (see handleOutdoorPvPCustomSpell). A store error
// is permissive (the cast path no-ops on unknown spells by itself), matching
// the terrain.go convention.
func (s *session) admitUseTailSpell(spellID uint32, entry uint32, goType uint8) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return true
	}
	_, known, err := s.server.Data.Spell(spellID)
	if err != nil || known {
		return true
	}
	if s.server.handleOutdoorPvPCustomSpell(s, spellID, entry) {
		if s.server.Logger != nil {
			s.server.Logger.Debug("non-dbc spell was handled by OutdoorPvP", "spellID", spellID)
		}
		return false
	}
	if s.server.Logger != nil {
		s.server.Logger.Error("unknown spell id at use action for gameobject", "spellID", spellID, "entry", entry, "goType", goType)
	}
	return false
}

// handleOutdoorPvPCustomSpell mirrors OutdoorPvPMgr::HandleCustomSpell
// (OutdoorPvPMgr.cpp:169-178) through OutdoorPvP::HandleCustomSpell
// (OutdoorPvP.cpp:502-508) to OPvPCapturePoint::HandleCustomSpell
// (OutdoorPvP.cpp:511-516): the manager iterates its zones, each zone its
// capture points, and the base capture-point leg claims the spell iff the
// player is outdoor-PvP-active (Player.cpp:7323: alive, visible, PvP-flagged,
// not flying). Two zone overrides exist — OPvPCapturePointNA Halaa taxi
// spells (OutdoorPvPNA.cpp:396, 32075/32059) and OutdoorPvPSI silithyst
// (OutdoorPvPSI.cpp:228, 29518) — but Go registers no OutdoorPvP zones or
// capture points (no OutdoorPvP manager: server.go defense-message arm,
// gossip.go), so no zone can claim a spell and the dispatch always reports
// unhandled. The hook stays so a future zone registry plugs in here instead
// of at the call sites.
func (s *Server) handleOutdoorPvPCustomSpell(sess *session, spellID uint32, goEntry uint32) bool {
	return false
}

// gameObjectInteractionDistance mirrors GameObject::GetInteractionDistance
// (GameObject.cpp:2639-2672): the locked-GO spell-range leg lives in the
// lock-spell path; the flat 10.0-yard standard here covers only the
// unlocked/mailbox/guildbank non-blizzlike-10.0 arms.
func gameObjectInteractionDistance(goType uint8) float64 {
	switch goType {
	case GameObjectTypeAreaDamage:
		return 0.0
	case GameObjectTypeQuestGiver, GameObjectTypeText, GameObjectTypeFlagStand, GameObjectTypeFlagDrop, GameObjectTypeMiniGame:
		return 5.5555553
	case GameObjectTypeBinder, GameObjectTypeMailbox, GameObjectTypeGuildBank:
		return 10.0
	case GameObjectTypeChair, GameObjectTypeBarberChair:
		return 3.0
	case GameObjectTypeFishingNode:
		return 100.0
	case GameObjectTypeFishingHole:
		return 20.5 // 20.0 + CONTACT_DISTANCE
	case GameObjectTypeCamera, GameObjectTypeMapObject, GameObjectTypeDungeonDifficulty, GameObjectTypeDestructibleBuilding, GameObjectTypeDoor:
		return 5.0
	default:
		return 5.0 // INTERACTION_DISTANCE
	}
}

// gameObjectLootAllowedFor mirrors GameObject::IsLootAllowedFor
// (GameObject.cpp:2518-2531): no recipient and no recipient group
// allows everyone, the recipient player always passes, and anyone
// else passes only through the recipient group (a groupless player
// or a solo recipient's GO allows nobody else).
func gameObjectLootAllowedFor(recipientGUID, recipientGroupID, playerGUID, playerGroupID uint64) bool {
	if recipientGUID == 0 && recipientGroupID == 0 {
		return true
	}
	if playerGUID != 0 && playerGUID == recipientGUID {
		return true
	}
	return playerGroupID != 0 && playerGroupID == recipientGroupID
}

// gameObjectChestFlagsForObserver is the GAMEOBJECT_FLAGS arm of
// GameObject::BuildValuesUpdate (GameObject.cpp:2602-2610): a chest
// with groupLootRules (chest data15, GameObjectData.h:104) reads
// GO_FLAG_LOCKED|GO_FLAG_NOT_SELECTABLE to an observer the loot is
// not allowed for. The stored flags are never mutated; only the
// per-observer wire value gains the bits.
func gameObjectChestFlagsForObserver(flags uint32, goType uint8, groupLootRules uint32, recipientGUID, recipientGroupID, observerGUID, observerGroupID uint64) uint32 {
	if goType == GameObjectTypeChest && groupLootRules != 0 &&
		!gameObjectLootAllowedFor(recipientGUID, recipientGroupID, observerGUID, observerGroupID) {
		flags |= goFlagLocked | goFlagNotSelectable
	}
	return flags
}

// gameObjectTemplateDisplayID reads GetGOInfo()->displayId, the
// template display id IsAtInteractDistance keys the
// GameObjectDisplayInfo lookup on (GameObject.cpp:2729, 2738) — not
// the live DisplayID a SetDisplayId may have swapped in. A missing
// row reads 0.
func (s *Server) gameObjectTemplateDisplayID(ctx context.Context, entry uint32) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var displayID int64
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(displayId, 0) FROM gameobject_template WHERE entry = ? LIMIT 1`, entry).Scan(&displayID); err != nil || displayID < 0 {
		return 0
	}
	return uint32(displayID)
}

// gameObjectDisplayInfo is the sGameObjectDisplayInfoStore.
// LookupEntry(GetGOInfo()->displayId) read of
// GameObject::IsAtInteractDistance (GameObject.cpp:2729, 2738): a
// missing DBC file or row reads as no display info — the C++ null
// entry — so callers take the exact-distance fallback instead of
// failing the interaction.
func (s *Server) gameObjectDisplayInfo(ctx context.Context, entry uint32) (wotlk.GameObjectDisplayInfoEntry, bool) {
	if s == nil || s.Data == nil {
		return wotlk.GameObjectDisplayInfoEntry{}, false
	}
	info, ok, err := s.Data.GameObjectDisplayInfo(s.gameObjectTemplateDisplayID(ctx, entry))
	return info, ok && err == nil
}

// gameObjectAtInteractDistance mirrors the Position form of
// GameObject::IsAtInteractDistance (GameObject.cpp:2736-2758): with
// a GameObjectDisplayInfo entry, the GeoBox scaled by the object
// scale (state.Size) and expanded by radius on every side, rotated
// by the GO rotation, must contain the point; without one, the
// exact 3D distance must not exceed radius. The rotation is the
// local rotation (dynLocalRotation): C++ composes the transport
// parent's world rotation for passengers (GetWorldRotation), which
// Go does not model, so a transport passenger's box stays
// unrotated by its transport.
func (s *Server) gameObjectAtInteractDistance(ctx context.Context, state *dynamicGameObjectState, x, y, z float32, radius float64) bool {
	if state == nil {
		return false
	}
	if info, ok := s.gameObjectDisplayInfo(ctx, state.Entry); ok {
		scale := float64(state.Size)
		// Point into GO local space: translate, then rotate by the
		// conjugate (inverse) of the normalized local rotation,
		// the packGameObjectRotation normalization rule.
		q := dynLocalRotation(state)
		qx, qy, qz, qw := float64(q[0]), float64(q[1]), float64(q[2]), float64(q[3])
		norm := math.Sqrt(qx*qx + qy*qy + qz*qz + qw*qw)
		if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			qx, qy, qz, qw = 0, 0, 0, 1
		} else {
			qx, qy, qz, qw = qx/norm, qy/norm, qz/norm, qw/norm
		}
		ax, ay, az := -qx, -qy, -qz
		vx, vy, vz := float64(x-state.X), float64(y-state.Y), float64(z-state.Z)
		// v' = v + qw*t + cross(a, t), t = 2*cross(a, v).
		tx := 2 * (ay*vz - az*vy)
		ty := 2 * (az*vx - ax*vz)
		tz := 2 * (ax*vy - ay*vx)
		lx := vx + qw*tx + (ay*tz - az*ty)
		ly := vy + qw*ty + (az*tx - ax*tz)
		lz := vz + qw*tz + (ax*ty - ay*tx)
		return lx >= float64(info.GeoBoxMin[0])*scale-radius && lx <= float64(info.GeoBoxMax[0])*scale+radius &&
			ly >= float64(info.GeoBoxMin[1])*scale-radius && ly <= float64(info.GeoBoxMax[1])*scale+radius &&
			lz >= float64(info.GeoBoxMin[2])*scale-radius && lz <= float64(info.GeoBoxMax[2])*scale+radius
	}
	return distance3D(x, y, z, state.X, state.Y, state.Z) <= radius
}

// gameObjectAtInteractDistanceForPlayer mirrors the Player form of
// GameObject::IsAtInteractDistance (GameObject.cpp:2720-2734) with
// no spell in hand: GetSpellForLock (GameObject.cpp:2765-2799)
// supplies the spell, whose GetMaxRange(IsPositive) — the raw DBC
// range pair, no SPELLMOD_RANGE (GetMaxRange's caster leg is null
// here, SpellInfo.cpp:3061-3075), 0 when the range row is missing —
// governs a spell-focus GO by exact distance and any other GO with
// a GameObjectDisplayInfo entry by GeoBox containment. Without a
// lock spell, or a lock spell on a GO with no display info, the
// per-type interaction distance governs.
func (s *session) gameObjectAtInteractDistanceForPlayer(ctx context.Context, state *dynamicGameObjectState) bool {
	if s == nil || s.player == nil || s.server == nil || state == nil {
		return false
	}
	if spellID := s.spellForLockID(ctx, state.Entry); spellID != 0 && s.server.Data != nil {
		if spell, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
			maxRange := float64(0)
			if rangeEntry, rangeOK, _ := s.server.Data.SpellRange(spell.RangeIndex); rangeOK {
				maxRange = spellDBCMaxRange(spellIsPositive(spell), rangeEntry)
			}
			if state.Type == GameObjectTypeSpellFocus {
				return distance3D(s.player.X, s.player.Y, s.player.Z, state.X, state.Y, state.Z) <= maxRange
			}
			if _, hasDisplayInfo := s.server.gameObjectDisplayInfo(ctx, state.Entry); hasDisplayInfo {
				return s.server.gameObjectAtInteractDistance(ctx, state, s.player.X, s.player.Y, s.player.Z, maxRange)
			}
		}
	}
	return s.server.gameObjectAtInteractDistance(ctx, state, s.player.X, s.player.Y, s.player.Z, gameObjectInteractionDistance(state.Type))
}

// gameObjectWithinDistInMap mirrors GameObject::IsWithinDistInMap
// (GameObject.cpp:2760-2763): IsInMap && InSamePhase &&
// IsAtInteractDistance(player) — the Player::GetGameObjectIfCanInteractWith
// range gate (Player.cpp:2383-2384) behind the use, report-use and
// gossip-select opcodes. A zero stored phase mask is the C++
// PHASEMASK_NORMAL default.
func (s *session) gameObjectWithinDistInMap(ctx context.Context, state *dynamicGameObjectState) bool {
	if s == nil || s.player == nil || state == nil {
		return false
	}
	if state.Map != s.player.Map || state.InstanceID != s.player.InstanceID {
		return false
	}
	goPhase := state.PhaseMask
	if goPhase == 0 {
		goPhase = 1
	}
	if goPhase&s.currentPlayerPhaseMask() == 0 {
		return false
	}
	return s.gameObjectAtInteractDistanceForPlayer(ctx, state)
}

func (s *session) handleGameObjectUse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) == 0 {
		return true
	}
	guid, err := readObjectGUID(payload)
	if err != nil || guid == 0 {
		return true
	}
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2371): a player in
	// flight cannot interact with gameobjects — the gate fires inside
	// HandleGameObjectUseOpcode (SpellHandler.cpp:300) before obj->Use, so
	// the BG-flag delegate arms are gated too.
	if s.isInFlight() {
		return true
	}
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2366): !IsInWorld()
	// returns nullptr — a player still on a loading screen (far teleport in
	// flight, worldReady false) silently ignores the opcode.
	if !s.worldReady.Load() {
		return true
	}
	// HandleGameObjectUseOpcode (SpellHandler.cpp:306-309): the remote-control
	// arm is NOT a blanket drop — it only blocks when NOT (IsOnVehicle(mover)
	// || IsMounted() || goInfo.IsUsableMounted()). A driven control-seat
	// vehicle always permits (the driver is on it), but a possessed mover
	// permits only when mounted or the GO is usable-mounted; the possessed
	// leg runs below, once the template is loaded.

	entry := uint32((guid >> 24) & 0x00FFFFFF)
	// ACHIEVEMENT_CRITERIA_TYPE_USE_GAMEOBJECT is updated by CMSG_GAMEOBJ_REPORT_USE
	// (HandleGameobjectReportUse, SpellHandler.cpp:318), not by CMSG_GAMEOBJ_USE.
	lowGUID := uint32(guid & 0x00FFFFFF)

	if s.server == nil {
		return true
	}
	// GameObject::Use (GameObject.cpp:1484-2087) has no MO_TRANSPORT
	// case, so a transport click does nothing: boarding rides the
	// movement packets (MovementHandler.cpp:330-343), never
	// CMSG_GAMEOBJ_USE. The spawn is not a `gameobject`-table row,
	// so the load below finds nothing and drops the click.

	goState, err := s.server.getOrLoadGameObjectState(ctx, guid, lowGUID, entry, s.player.Map, s.player.InstanceID)
	if err != nil || goState == nil {
		// HandleGameObjectUseOpcode (SpellHandler.cpp:304): a null
		// GetGameObjectIfCanInteractWith result silently returns — stale
		// GUIDs occur naturally (despawned GOs), and dropping the
		// connection for one was a Go-only client kill.
		return true
	}
	// GameObject::IsInvisibleDueToDespawn (GameObject.cpp:1293) via the
	// hidden registry: a despawned static GO is out of the world, so
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2366-2379)
	// returns null for it — the sweep already hides it, but a forged
	// opcode still reaches it through the DB reload above. No GM
	// exemption: C++ has none on this path (contrast SendLoot's).
	if s.server.isGameObjectHiddenInInstance(s.player.Map, s.player.InstanceID, guid) {
		return true
	}

	// GameObject::IsWithinDistInMap (GameObject.cpp:2760-2763) via
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2383-2384),
	// lock-spell range leg included. A forged opcode could otherwise
	// loot or quest-credit a phased-out or out-of-range GO.
	if !s.gameObjectWithinDistInMap(ctx, goState) {
		return true
	}

	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2379): players cannot
	// interact with gameobjects that use the "Point" icon.
	if goState.IconName == "Point" {
		return true
	}

	// GameObject::Use head arms (GameObject.cpp:1491-1509): the
	// CannotBeUsedUnderImmunity gate, the mounted dismount, and
	// PlayerTalkClass->ClearMenus() all run before the gossip hooks and the
	// template-cooldown gate, for every GO type. The immunity gate reads the
	// raw UNIT_FLAG_IMMUNE flag in C++; Go reads the maintained flag bit
	// (playerGOImmunityBlocked).
	goTpl := s.loadGameObjectTemplateData(ctx, entry)
	// SpellHandler.cpp:306-309 — the remote-control arm, gated on the
	// possessed mover only (a driver permits via IsOnVehicle, a plain
	// player is the mover): a possessing player is on no vehicle carrying
	// the possessed creature, so the use drops unless the player is
	// mounted or the GO is usable-mounted. Placed before the Use head
	// arms (immunity, dismount) like C++, which gates before obj->Use.
	if s.possessedCreatureGUID() != 0 && !s.isPlayerMounted() && !goIsUsableMounted(goState.Type, goTpl) {
		return true
	}
	if goCannotBeUsedUnderImmunity(goState.Type, goTpl) && s.playerGOImmunityBlocked() {
		return true
	}
	if !goIsUsableMounted(goState.Type, goTpl) {
		s.removeAurasByType(spellAuraMounted)
	}
	s.gossip = nil

	// Eluna GOSSIP_EVENT_ON_HELLO (1) for the gameobject_gossip bindings,
	// fired at the head of GameObject::Use (GameObject.cpp:1502) after the
	// interact gates (HandleGameObjectUseOpcode, SpellHandler.cpp:300) and
	// before the type arms: a true hook return (no handler returned
	// false) skips the native arms, like the C++ early return — i.e. a
	// Lua false return lets the native arms proceed (Eluna polarity;
	// see fireGameObjectGossipHelloHook).
	if s.fireGameObjectGossipHelloHook(ctx, guid) {
		return true
	}
	// SmartGameObjectAI::OnGossipHello (SmartAI.cpp:1027-1032) runs after
	// the Eluna hook at the head of GameObject::Use (GameObject.cpp:1500-1506):
	// it fires SMART_EVENT_GOSSIP_HELLO (64) with the player as invoker
	// and returns _gossipReturn, set by a SEND_GOSSIP_MENU (98) action.
	// A set value skips the rest of Use (the cooldown gate and the type
	// arms below). The attach fires AI_INIT/JUST_CREATED/RESPAWN on first
	// sight (smartStateForGO); a GO with no src-1 rows has no state and
	// this is a no-op. TDB 26091: 22 src-1 rows over 20 entries.
	if s.server != nil && s.player != nil && s.server.smartGossipHelloGO(ctx, s.player.Map, s.player.InstanceID, guid, s.player.GUID) {
		return true
	}

	if !s.admitGameObjectUse(entry, goState) {
		return true
	}

	return s.useGameObjectTypeArms(ctx, payload, goState, guid, entry)
}

// useGameObjectTypeArms is the battleground-delegate + GameObject::Use
// per-type arm dispatch (GameObject.cpp:1484-2087), factored out of
// handleGameObjectUse so the SPELL_EFFECT_ACTIVATE_OBJECT Disturb/Open arms
// can run the same Use() the C++ effect runs directly on the target
// (gameObjTarget->Use(unitCaster), SpellEffects.cpp:3956-3960). The interact
// gates (distance/phase/flight/icon) and the Use() head arms (immunity,
// dismount, ClearMenus, gossip hook, template cooldown) stay with the
// callers: the packet path keeps its gates, the spell-effect path runs its
// own copy of the head arms (activateGameObjectUse).
func (s *session) useGameObjectTypeArms(ctx context.Context, payload []byte, goState *dynamicGameObjectState, guid uint64, entry uint32) bool {
	// Battleground/objective delegates sit AFTER the interact gates
	// (GetGameObjectIfCanInteractWith, Player.cpp:2363-2386) and the
	// GameObject::Use head arms (immunity, dismount, ClearMenus, gossip hooks,
	// template cooldown — GameObject.cpp:1491-1518), which all run before the
	// FLAGSTAND/FLAGDROP arms (GameObject.cpp:1958-2041). Forged opcodes can
	// no longer click a flag from any distance/phase.
	// FLAGSTAND/FLAGDROP pre-gates (GameObject.cpp:1962-1974, 2005-2014)
	// run before the BG delegates dispatch EventPlayerClickedOnFlag:
	// CanUseBattlegroundObject, a battleground must exist, no vehicle,
	// then stealth/invisibility strip. The generic arm re-runs them
	// harmlessly for non-delegated entries.
	if goState.Type == GameObjectTypeFlagStand || goState.Type == GameObjectTypeFlagDrop {
		if !s.canUseBattlegroundObject(guid) || s.bgData.InstanceID == 0 || s.player.VehicleGUID != 0 {
			return true
		}
		s.removeAurasByType(spellAuraStealth)
		s.removeAurasByType(spellAuraInvisibility)
	}
	// Delegate Warsong Gulch flags to WSG state machine
	if s.server != nil && isWSGFlag(entry) {
		return s.server.handleWSGFlagUse(ctx, s, guid, entry)
	}

	// Delegate Arathi Basin banners to AB state machine
	if s.server != nil && isABBanner(entry) {
		return s.server.handleABBannerUse(ctx, s, guid, entry)
	}

	// Delegate Eye of the Storm flags and banners to EotS state machine
	if s.server != nil && isEOTSGameObject(entry) {
		return s.server.handleEOTSGameObjectUse(ctx, s, guid, entry)
	}

	// Delegate Alterac Valley banners to AV state machine
	if s.server != nil && isAVGameObject(entry) {
		return s.server.handleAVGameObjectUse(ctx, s, guid, entry)
	}

	// Delegate Strand of the Ancients objects to SA state machine
	if s.server != nil && isSAGameObject(entry) {
		return s.server.handleSAGameObjectUse(ctx, s, guid, entry)
	}

	// Delegate Isle of Conquest objects to IC state machine
	if s.server != nil && isICGameObject(entry) {
		return s.server.handleICGameObjectUse(ctx, s, guid, entry)
	}

	// Delegate Arena objects to Arena state machine
	if s.server != nil && isArenaGameObject(entry) {
		return s.server.handleArenaGameObjectUse(ctx, s, guid, entry)
	}

	// Delegate Wintergrasp objects to WG state machine
	if s.server != nil && isWGGameObject(entry) {
		return s.server.handleWGGameObjectUse(ctx, s, guid, entry)
	}

	switch goState.Type {
	case GameObjectTypeDoor:
		s.server.useDoorOrButton(goState.Map, goState.InstanceID, guid, false, 0, s.playerGUID)

	case GameObjectTypeButton:
		// GameObject::Use GAMEOBJECT_TYPE_BUTTON arm (GameObject.cpp:1520):
		// doors and buttons share the identical arm — UseDoorOrButton(0,
		// false, user) — so the button runs the same loot-state gate, state
		// flip and template autoCloseTime (data2) reset as doors.
		s.server.useDoorOrButton(goState.Map, goState.InstanceID, guid, false, 0, s.playerGUID)

	case GameObjectTypeQuestGiver:
		// GameObject::Use GAMEOBJECT_TYPE_QUESTGIVER arm (GameObject.cpp:1525):
		// PrepareGossipMenu(this, questgiver.gossipID, true) + SendPreparedGossip(this).
		s.useQuestGiverGameObject(ctx, guid, entry)

	case GameObjectTypeChest:
		// GameObject::Use has no GAMEOBJECT_TYPE_CHEST arm (the
		// GameObject.cpp:1484-2087 switch skips type 3): right-clicking a
		// chest is a silent no-op in C++. Chest loot opens only through the
		// lock path — the client casts Opening and Spell::EffectOpenLock
		// answers Spell::SendLoot(guid, LOOT_SKINNING)
		// (SpellEffects.cpp:2023-2031), which carries the CanOpenLock
		// lock/skill/key gate (Spell.cpp:7793). The old arm opened loot
		// here directly, bypassing that gate for locked chests.

	case GameObjectTypeFishingNode, GameObjectTypeFishingHole:
		if goState.Type == GameObjectTypeFishingNode {
			return s.handleFishingNodeUse(ctx, payload, goState)
		}
		// GameObject::Use GAMEOBJECT_TYPE_FISHINGHOLE arm (GameObject.cpp:1998):
		// SendLoot first, then ACHIEVEMENT_CRITERIA_TYPE_FISH_IN_GAMEOBJECT —
		// only the pool use fires it, the fishing-node arm never does.
		handled := s.handleFishingHoleUse(ctx, payload, goState)
		s.updateAchievementCriteria(criteriaTypeFishInGameObject, entry, 1)
		return handled

	case GameObjectTypeGoober:
		s.useGooberGameObject(ctx, guid, entry, goState)
	case GameObjectTypeTrap:
		// GameObject::Use GAMEOBJECT_TYPE_TRAP arm (GameObject.cpp:1536-1549;
		// template layout GameObjectData.h:120-138).
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		if tpl[3] != 0 { // trap.spellId (data3)
			// CastSpell(user, spellId) (GameObject.cpp:1540): the trap GO
			// is the caster, non-triggered — not the player casting on
			// themselves. Level is GetLevelForTarget (GameObject.cpp:1305):
			// ownerless trap.level (data1), else the target's level.
			if motion := s.server.syntheticGOMotion(goState.Map, goState.InstanceID, guid); motion != nil {
				if motion.OwnerGUID == 0 {
					if tpl[1] != 0 {
						motion.Level = tpl[1]
					} else if s.player != nil {
						motion.Level = uint32(s.player.Level)
					}
					motion.LevelKnown = motion.Level > 0
				}
				s.server.castCreatureSpell(ctx, motion, tpl[3], s.playerGUID)
			}
		}
		// The C++ TRAP arm re-arms m_cooldownTime with the template cooldown
		// or a 4-second default (GameObject.cpp:1543); admitGameObjectUse only
		// re-armed when data5 != 0, so a zero-cooldown trap stayed instantly
		// reusable in Go.
		trapCD := tpl[5] // trap.cooldown (data5), seconds
		if trapCD == 0 {
			trapCD = 4
		}
		s.server.objectsMu.Lock()
		goState.CooldownUntilMS = time.Now().UnixMilli() + int64(trapCD)*1000
		s.server.objectsMu.Unlock()
		if tpl[4] == 1 { // type == 1: deactivate after trigger
			// SetLootState(GO_JUST_DEACTIVATED) (GameObject.cpp:1546) fires
			// OnLootStateChanged; the instance copy is then hidden and a
			// despawn goes out to viewers.
			s.server.objectsMu.Lock()
			goState.LootState = goLootStateJustDeactivated
			goState.LootStateSet = true
			goState.LootStateUnitGUID = 0
			s.server.objectsMu.Unlock()
			s.server.fireGameObjectLootStateChanged(goState.Map, goState.InstanceID, guid, goLootStateJustDeactivated, 0)
			if goState.IsRuntimeSpawn || goState.OwnerGUID != 0 || goState.SpellID != 0 {
				s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, guid)
			} else {
				s.server.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, guid, true)
				s.server.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, guid)
				s.server.scheduleGameObjectRespawn(goState)
			}
		}

	case GameObjectTypeChair:
		s.useGameObjectChair(ctx, goState, entry)

	case GameObjectTypeRitual:
		s.useSummoningRitual(ctx, goState, entry)

	case GameObjectTypeCamera:
		// GameObject::Use GAMEOBJECT_TYPE_CAMERA arm (GameObject.cpp:1697-1713;
		// template layout GameObjectData.h:220-228).
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		if tpl[1] != 0 { // camera.cinematicId (data1)
			buf := protocol.NewBuffer(4)
			buf.WriteU32(tpl[1])
			_ = s.write(uint16(protocol.OpcodeSMSG_TRIGGER_CINEMATIC), buf.Bytes(), true)
		}
		// camera.eventID (data2): ScriptsStart on the event
		// script, then EventInform (GameObject.cpp:1711-1715).
		if tpl[2] != 0 {
			s.server.scriptsStart(ctx, goState.Map, goState.InstanceID, scriptsEvent, tpl[2], scriptPlayerObject(s), scriptGameObjectObject(goState))
			s.server.gameObjectEventInform(ctx, goState.Map, goState.InstanceID, guid, tpl[2], s.playerGUID)
		}

	case GameObjectTypeSpellCaster:
		// GameObject::Use GAMEOBJECT_TYPE_SPELLCASTER arm
		// (GameObject.cpp:1905-1925; template layout GameObjectData.h:267-277).
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		if tpl[2] != 0 { // partyOnly (data2)
			// C++ gates on the GO owner's player being in the same raid;
			// only runtime-spawned GOs carry OwnerGUID in Go, and a null
			// owner fails the C++ gate the same way.
			owner := s.server.playerSessionForGUID(goState.OwnerGUID)
			if owner == nil || owner.player == nil {
				return true
			}
			// Player::IsInSameRaidWith (Player.cpp:2543-2545) passes for
			// the caster themselves (p == this) even with no group, so a
			// solo owner using their own partyOnly spellcaster is allowed;
			// the raw groupID comparison blocked exactly that case.
			if !sameRaidGroup(s, owner) {
				return true
			}
		}
		// RemoveAurasByType(SPELL_AURA_MOUNTED) (GameObject.cpp:1918) runs
		// unconditionally in the arm — even when allowMounted (data3) kept
		// the player mounted through the Use() head's !IsUsableMounted gate.
		s.removeAurasByType(spellAuraMounted)
		// GameObject::AddUse (GameObject.h:202) + the GO_READY Update arm
		// (GameObject.cpp:686-692): each use increments m_usetimes, and a
		// charges-bearing spellcaster deactivates (m_usetimes reset,
		// GO_JUST_DEACTIVATED) once uses reach GetCharges()
		// (spellcaster.charges, data1; GameObjectData.h:512-520). Go has
		// no periodic GO Update tick, so the exhaustion check runs on the
		// use that reaches the limit — a same-tick re-use would still cast
		// once more in C++ before the next Update tick.
		s.server.objectsMu.Lock()
		goState.UseCount++
		exhausted := tpl[1] != 0 && goState.UseCount >= tpl[1]
		if exhausted {
			goState.UseCount = 0
		}
		s.server.objectsMu.Unlock()
		if tpl[0] != 0 && s.admitUseTailSpell(tpl[0], entry, goState.Type) { // spellcaster.spellId (data0)
			// Use() tail: spellCaster defaults to the user and triggered
			// stays false (GameObject.cpp:1487,2092), so the user casts
			// on themselves non-triggered — CheckCast/GCD/cost apply.
			s.castPlayerSpellNormal(ctx, tpl[0], s.playerGUID, nil)
		}
		if exhausted {
			// The GO_JUST_DEACTIVATED terminal arm (GameObject.cpp:774-830):
			// a summoned spellcaster is deleted, a DB spawn despawns for
			// its respawn cycle — the trap type-1 / ritual arm pattern.
			if goState.IsRuntimeSpawn {
				s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, guid)
			} else {
				s.server.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, guid, true)
				s.server.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, guid)
				s.server.scheduleGameObjectRespawn(goState)
			}
		}

	case GameObjectTypeMeetingStone:
		// GameObject::Use GAMEOBJECT_TYPE_MEETINGSTONE arm
		// (GameObject.cpp:1927-1953; template layout GameObjectData.h:279-284).
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		target := s.server.playerSessionForGUID(s.selection)
		if target == nil || target == s || target.player == nil {
			return true
		}
		// C++ Player::IsInSameRaidWith = same group (Player.cpp:2543).
		if s.groupID == 0 || target.groupID == 0 || s.groupID != target.groupID {
			return true
		}
		// Both players must meet the stone's min level.
		if uint32(s.player.Level) < tpl[0] || uint32(target.player.Level) < tpl[0] {
			return true
		}
		spellID := uint32(59782) // Summoning Stone Effect
		if entry == 194097 {
			spellID = 61994 // Ritual of Summoning
		}
		// Use() tail, triggered=false: non-triggered self-cast.
		if s.admitUseTailSpell(spellID, entry, goState.Type) {
			s.castPlayerSpellNormal(ctx, spellID, s.playerGUID, nil)
		}

	case GameObjectTypeFlagStand, GameObjectTypeFlagDrop:
		// GameObject::Use GAMEOBJECT_TYPE_FLAGSTAND / FLAGDROP arms
		// (GameObject.cpp:1958-2041). Flag entries owned by the battleground
		// delegates (WSG/EotS flags, AB banners) never reach here; this
		// covers the rest (e.g. the Arathi Basin flagstand entries
		// 15001-15005).
		s.useFlagstandGameObject(ctx, guid, entry, goState)

	case GameObjectTypeBarberChair:
		// GameObject::Use GAMEOBJECT_TYPE_BARBER_CHAIR arm
		// (GameObject.cpp:2049-2065; template layout GameObjectData.h:367-372).
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		// GameObject.cpp:2061 carries TELE_TO_NOT_LEAVE_TRANSPORT |
		// TELE_TO_NOT_LEAVE_COMBAT | TELE_TO_NOT_UNSUMMON_PET, so
		// the barber-chair teleport keeps combat and the pet.
		s.teleportToStayOnTransport(goState.Map, goState.X, goState.Y, goState.Z, goState.Orientation, true, true, true)
		_ = s.write(uint16(protocol.OpcodeSMSG_ENABLE_BARBER_SHOP), nil, true)
		// UNIT_STAND_STATE_SIT_LOW_CHAIR (4) + chairheight (data0).
		s.setStandState(4 + uint8(tpl[0]))
		s.sendPlayerUpdate()
	}

	return true
}

// activateGameObjectUse runs GameObject::Use on a spell-effect target for
// the SPELL_EFFECT_ACTIVATE_OBJECT Disturb/Open arms (SpellEffects.cpp:3956-
// 3960: gameObjTarget->Use(unitCaster)): the Use() head arms
// (CannotBeUsedUnderImmunity, mounted dismount, ClearMenus, the gossip-hello
// hook, and the template-cooldown gate — GameObject.cpp:1491-1518) ahead of
// the per-type arm dispatch. There are no interact gates here — the C++
// effect calls Use() directly on the gameobject target, not through the
// click-opcode path.
func (s *session) activateGameObjectUse(ctx context.Context, guid uint64) {
	if s == nil || s.server == nil || s.player == nil || guid == 0 {
		return
	}
	entry := uint32((guid >> 24) & 0xFFFFFF)
	lowGUID := uint32(guid & 0xFFFFFF)
	mapID, instanceID := s.player.Map, s.player.InstanceID
	goState, err := s.server.getOrLoadGameObjectState(ctx, guid, lowGUID, entry, mapID, instanceID)
	if err != nil || goState == nil {
		return
	}
	// GameObject::IsInvisibleDueToDespawn (GameObject.cpp:1293) via the
	// hidden registry: the spell-effect target resolves from the map in
	// C++ (SpellEffects.cpp:3956-3960), so a despawned GO never reaches
	// Use — the DB reload above would resurrect it. Same no-GM-exemption
	// rule as the packet path.
	if s.server.isGameObjectHiddenInInstance(mapID, instanceID, guid) {
		return
	}
	// GameObject::Use head arms (GameObject.cpp:1491-1518): the
	// CannotBeUsedUnderImmunity gate, the mounted dismount, and
	// PlayerTalkClass->ClearMenus() run for every GO type before the gossip
	// hooks and the template-cooldown gate.
	goTpl := s.loadGameObjectTemplateData(ctx, entry)
	if goCannotBeUsedUnderImmunity(goState.Type, goTpl) && s.playerGOImmunityBlocked() {
		return
	}
	if !goIsUsableMounted(goState.Type, goTpl) {
		s.removeAurasByType(spellAuraMounted)
	}
	s.gossip = nil
	if s.fireGameObjectGossipHelloHook(ctx, guid) {
		return
	}
	// SmartGameObjectAI::OnGossipHello (SmartAI.cpp:1027-1032) — see the
	// packet path above; the spell-effect Use runs the same head arms
	// (GameObject.cpp:1500-1506), so a set _gossipReturn skips the
	// cooldown gate and the type arms below.
	if s.server.smartGossipHelloGO(ctx, mapID, instanceID, guid, s.player.GUID) {
		return
	}
	if !s.admitGameObjectUse(entry, goState) {
		return
	}
	// The fishing arms read the wire payload; a spell-effect use carries
	// none, and the reader fails closed on a nil payload, so the per-type
	// dispatch gets none.
	s.useGameObjectTypeArms(ctx, nil, goState, guid, entry)
}

// useQuestGiverGameObject mirrors the GAMEOBJECT_TYPE_QUESTGIVER arm of
// GameObject::Use (GameObject.cpp:1525-1534): PrepareGossipMenu with the
// template's gossipID (data3) and the quest list, then SendPreparedGossip —
// a zero gossipID with a non-empty quest menu sends the quest list directly
// (Player::SendPreparedGossip, Player.cpp:14542).
func (s *session) useQuestGiverGameObject(ctx context.Context, guid uint64, entry uint32) {
	if s.player == nil {
		return
	}
	tpl := s.loadGameObjectTemplateData(ctx, entry)
	gossipID := tpl[3] // questgiver.gossipID (GameObjectData.h:75)
	// PlayerTalkClass->ClearMenus() runs at the head of GameObject::Use.
	s.gossip = nil
	s.gossipClosed = false
	menu, err := s.prepareGameObjectGossip(ctx, guid, entry, gossipID, gossipID, true)
	if err != nil {
		s.debug("questgiver go gossip load failed", "account", s.accountName, "entry", entry, "error", err)
		s.gossipClosed = true
		_ = s.write(uint16(protocol.OpcodeSMSG_GOSSIP_COMPLETE), nil, true)
		return
	}
	if menu.MenuID == 0 && len(menu.Quests) > 0 {
		s.sendPreparedGameObjectQuest(ctx, guid, entry, menu.Quests)
		return
	}
	s.gossip = menu
	if err := s.sendGossipMenu(); err != nil {
		s.debug("questgiver go gossip response failed", "account", s.accountName, "entry", entry, "error", err)
	}
}

// sameRaidGroup mirrors Player::IsInSameRaidWith (Player.cpp:2543): the same
// player, or two players in the same non-zero group.
func sameRaidGroup(a, b *session) bool {
	if a == nil || b == nil {
		return false
	}
	if a == b {
		return true
	}
	return a.groupID != 0 && a.groupID == b.groupID
}

// addGameObjectUse is GameObject::AddUse (GameObject.h:202): ++m_usetimes
// on the live dynamic/instance GO state. Static DB spawns have no live
// state object in Go, so the call is a no-op for them. Backs the
// soulwell charge leg (go_scripts.cpp:538-564).
func (srv *Server) addGameObjectUse(guid uint64) {
	if srv == nil {
		return
	}
	srv.objectsMu.Lock()
	defer srv.objectsMu.Unlock()
	if dyn, ok := srv.dynamicGameObjects[guid]; ok && dyn != nil {
		dyn.UseCount++
		return
	}
	for _, states := range srv.instanceGameObjects {
		if dyn := states[guid]; dyn != nil {
			dyn.UseCount++
			return
		}
	}
}

// gameObjectUseCount is GameObject::GetUseCount (GameObject.h:204).
func (srv *Server) gameObjectUseCount(guid uint64) uint32 {
	if srv == nil {
		return 0
	}
	srv.objectsMu.RLock()
	defer srv.objectsMu.RUnlock()
	if dyn, ok := srv.dynamicGameObjects[guid]; ok && dyn != nil {
		return dyn.UseCount
	}
	for _, states := range srv.instanceGameObjects {
		if dyn := states[guid]; dyn != nil {
			return dyn.UseCount
		}
	}
	return 0
}

// useSummoningRitual mirrors the GAMEOBJECT_TYPE_SUMMONING_RITUAL arm of
// GameObject::Use (GameObject.cpp:1803-1904; template layout
// GameObjectData.h:236-257: data0 reqParticipants, data1 spellId, data2
// animSpell, data3 ritualPersistent, data4 casterTargetSpell, data5
// casterTargetSpellTargets, data6 castersGrouped). A zero reqParticipants
// template can never complete (the count check can never match), but the
// owner assignment, AddUniqueUse and animSpell cast still run, like C++.
func (s *session) useSummoningRitual(ctx context.Context, goState *dynamicGameObjectState, entry uint32) {
	if s == nil || s.server == nil || s.player == nil || goState == nil {
		return
	}
	tpl := s.loadGameObjectTemplateData(ctx, entry)
	reqParticipants, ritualSpell, animSpell := tpl[0], tpl[1], tpl[2]
	persistent, casterTargetSpell, casterTargetTargets, castersGrouped := tpl[3], tpl[4], tpl[5], tpl[6]
	srv := s.server
	// GameObject.cpp:1816-1825: when the GO has an owner, the ritual arm
	// returns at once unless the owner is a player — a creature/pet owner
	// never falls through to the ritual-owner leg below. Player GUIDs are
	// bare low GUIDs (characters.go:872); creature/pet/vehicle owners
	// carry high bits (the 0xF130 creature mark, creaturemotion.go:3004),
	// so a non-player owner is recognizable even when no session
	// resolves for it (playerSessionForGUID returns nil for both an
	// offline player and a creature).
	if goState.OwnerGUID != 0 && uint16(goState.OwnerGUID>>48) != 0 {
		return
	}
	var ownerSess *session
	if goState.OwnerGUID != 0 {
		ownerSess = srv.playerSessionForGUID(goState.OwnerGUID)
	}
	// C++ re-resolves the stored owner GUID first (GameObject.cpp:1816-1825):
	// a set-but-offline owner does not count, so the current user takes
	// ownership.
	var storedOwnerSess *session
	if rid := goState.RitualOwnerGUID; rid != 0 {
		storedOwnerSess = srv.playerSessionForGUID(rid)
	}
	srv.objectsMu.Lock()
	// Ritual owner is set for GOs without an owner (not summoned); the first
	// user becomes the owner (GameObject.cpp:1816-1825).
	if ownerSess == nil && storedOwnerSess == nil {
		goState.RitualOwnerGUID = s.playerGUID
	}
	ritualOwnerGUID := goState.RitualOwnerGUID
	srv.objectsMu.Unlock()
	var ritualOwnerSess *session
	if ritualOwnerGUID != 0 {
		ritualOwnerSess = srv.playerSessionForGUID(ritualOwnerGUID)
	}
	casterSess := s
	if ownerSess != nil && ownerSess.player != nil {
		// Accept only use by a player from the same group as the owner,
		// excluding the owner itself (its unique use was added by the
		// summoning spell effect); the owner must still be channeling.
		if ownerSess == s {
			return
		}
		if castersGrouped != 0 && !sameRaidGroup(s, ownerSess) {
			return
		}
		if ownerSess.activeChannel == nil {
			return
		}
		casterSess = ownerSess
	} else {
		if ritualOwnerSess != s && castersGrouped != 0 && !sameRaidGroup(s, ritualOwnerSess) {
			return
		}
	}
	// GameObject::AddUniqueUse (GameObject.cpp:897): the unique-user set, not
	// the raw use count, gates completion.
	srv.objectsMu.Lock()
	if goState.RitualUsers == nil {
		goState.RitualUsers = make(map[uint64]struct{})
	}
	goState.RitualUsers[s.playerGUID] = struct{}{}
	goState.UseCount++ // AddUniqueUse's AddUse leg (GameObject.cpp:899)
	uniqueCount := uint32(len(goState.RitualUsers))
	var targetUsers []uint64
	if casterTargetSpell != 0 && casterTargetSpell != 1 {
		targetUsers = make([]uint64, 0, len(goState.RitualUsers))
		for u := range goState.RitualUsers {
			targetUsers = append(targetUsers, u)
		}
	}
	srv.objectsMu.Unlock()
	if animSpell != 0 {
		// CastSpell(player, animSpell, true): triggered, like Go's
		// castSpellDirect, which is triggered by convention.
		s.castSpellDirect(ctx, animSpell, s.playerGUID)
	}
	if uniqueCount != reqParticipants {
		return
	}
	if ritualOwnerSess != nil {
		casterSess = ritualOwnerSess
	}
	spellID := ritualSpell
	if spellID == 62330 {
		// The GO stores a nonexistent spell; replaced by the expected one,
		// always triggered (GameObject.cpp:1856-1862).
		spellID = 61993
	}
	for i := uint32(0); i < casterTargetTargets && len(targetUsers) > 0; i++ {
		// casterTargetSpell is cast at a random GO user (GameObject.cpp:1867-1871).
		casterSess.castSpellDirect(ctx, casterTargetSpell, targetUsers[rand.Intn(len(targetUsers))])
	}
	if ownerSess != nil {
		// Finish the owner's spell (GameObject.cpp:1874).
		ownerSess.finishChannel()
	}
	if persistent == 0 {
		// SetLootState(GO_JUST_DEACTIVATED): the Update arm deletes a
		// summoned ritual (GameObject.cpp GO_JUST_DEACTIVATED arm).
		if goState.IsRuntimeSpawn {
			srv.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, goState.GUID)
		} else {
			srv.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, goState.GUID, true)
			srv.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, goState.GUID)
			srv.scheduleGameObjectRespawn(goState)
		}
	} else {
		// Reset the ritual for the next round (GameObject.cpp:1879-1884).
		srv.objectsMu.Lock()
		goState.RitualOwnerGUID = 0
		goState.RitualUsers = nil
		goState.UseCount = 0 // persistent reset zeroes m_usetimes (GameObject.cpp:1896)
		srv.objectsMu.Unlock()
	}
	if spellID != 0 && s.admitUseTailSpell(spellID, entry, goState.Type) {
		// spellCaster->CastSpell(user, spellId, triggered): triggered is
		// set only by an animSpell or the 62330->61993 replacement
		// (GameObject.cpp:1843-1862); otherwise the final cast is
		// non-triggered and takes the normal funnel.
		if animSpell != 0 || ritualSpell == 62330 {
			casterSess.castSpellDirect(ctx, spellID, s.playerGUID)
		} else {
			casterSess.castPlayerSpellNormal(ctx, spellID, s.playerGUID, nil)
		}
	}
}

// useFlagstandGameObject mirrors the GAMEOBJECT_TYPE_FLAGSTAND and
// GAMEOBJECT_TYPE_FLAGDROP arms of GameObject::Use (GameObject.cpp:1958-2041).
// The use runs the Player::CanUseBattlegroundObject gate
// (Player.cpp:24691-24708: GO faction friendliness, no total damage immunity,
// no recently-dropped-flag debuff, player alive), then the vehicle gate, then
// strips stealth/invisibility auras, then dispatches to the battleground's
// EventPlayerClickedOnFlag. C++ resolves the AB node by proximity
// (BattlegroundAB.cpp:418-430), which the flagstand entries 15001-15005 rely
// on since the banner delegates only intercept the 180087-180119 entries.
func (s *session) useFlagstandGameObject(ctx context.Context, guid uint64, entry uint32, goState *dynamicGameObjectState) {
	if s == nil || s.server == nil || s.player == nil || goState == nil {
		return
	}
	if !s.canUseBattlegroundObject(guid) {
		return
	}
	if goState.Type == GameObjectTypeFlagDrop {
		// GAMEOBJECT_TYPE_FLAGDROP arm (GameObject.cpp:2003-2041): the
		// WSG/EotS flag entries are intercepted by their delegates above;
		// any other flagdrop in a battleground strips stealth/invisibility
		// and Deletes itself. Outside a battleground (bg null) it returns
		// before the strip. It never clicks an AB node.
		if s.bgData.InstanceID == 0 {
			return
		}
		if s.player.VehicleGUID != 0 {
			return
		}
		s.removeAurasByType(spellAuraStealth)
		s.removeAurasByType(spellAuraInvisibility)
		if goState.IsRuntimeSpawn {
			s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, guid)
		} else {
			s.server.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, guid, true)
			s.server.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, guid)
		}
		return
	}
	// Battleground* bg = player->GetBattleground(): Go dispatches on the BG
	// map the player stands on. Only Arathi Basin has flagstand entries
	// outside the delegates' lists; other maps' flag entries are all
	// intercepted above, so a non-AB flagstand here is a silent no-op.
	// The bg-nil return precedes the vehicle and stealth arms in C++
	// (GameObject.cpp:1962-1974), so a stray non-AB flagstand click must
	// not strip stealth on its way out.
	if s.player.Map != ABMapID {
		return
	}
	// player->GetVehicle() (GameObject.cpp:1967, 2008).
	if s.player.VehicleGUID != 0 {
		return
	}
	// RemoveAurasByType(SPELL_AURA_MOD_STEALTH / SPELL_AURA_MOD_INVISIBILITY)
	// (GameObject.cpp:1973-1974, 2013-2014).
	s.removeAurasByType(spellAuraStealth)
	s.removeAurasByType(spellAuraInvisibility)
	ab := s.server.getOrCreateABState(s.player.Map)
	nodeID, ok := abNodeIDNearPlayer(ab, s)
	if !ok {
		return
	}
	s.server.clickABNode(ab, nodeID, s)
}

// handleGameObjectReportUse processes CMSG_GAMEOBJ_REPORT_USE (0x481).
// Reference: WorldSession::HandleGameobjectReportUse (SpellHandler.cpp:318).
// This is the opcode that carries ACHIEVEMENT_CRITERIA_TYPE_USE_GAMEOBJECT in
// C++; CMSG_GAMEOBJ_USE (HandleGameObjectUseOpcode) never updates it.
func (s *session) handleGameObjectReportUse(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN dispatch never reaches the handler without a player
	// (WorldSession.cpp:305-330: requeue/skip, conn open), and truncated
	// reads throw ByteBufferException -> per-packet drop (WorldSession.cpp:425-432)
	// — conn stays open in both cases, so drop (true), never close (false).
	if !s.playerLoaded || s.player == nil || len(payload) == 0 {
		return true
	}
	guid, err := readObjectGUID(payload)
	if err != nil || guid == 0 {
		return true
	}
	// HandleGameobjectReportUse (SpellHandler.cpp:321-322) — ignore for
	// remote control state: while the mover is a vehicle or a possessed
	// creature the achievement update is dropped, after the guid read
	// like C++.
	if s.moverGUID() != s.playerGUID || s.possessedCreatureGUID() != 0 {
		return true
	}
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2371): a player in
	// flight cannot interact with gameobjects — the gate fires inside
	// HandleGameobjectReportUse (SpellHandler.cpp:318) before the
	// achievement-criteria update.
	if s.isInFlight() {
		return true
	}
	// Player::GetGameObjectIfCanInteractWith (Player.cpp:2366): !IsInWorld()
	// silently ignores the opcode (see the CMSG_GAMEOBJ_USE arm).
	if !s.worldReady.Load() {
		return true
	}
	entry := uint32((guid >> 24) & 0x00FFFFFF)
	lowGUID := uint32(guid & 0x00FFFFFF)
	goState, err := s.server.getOrLoadGameObjectState(ctx, guid, lowGUID, entry, s.player.Map, s.player.InstanceID)
	if err != nil || goState == nil {
		// HandleGameobjectReportUse (SpellHandler.cpp:318): a null
		// GetGameObjectIfCanInteractWith result silently returns — same
		// stale-GUID disconnect fix as the CMSG_GAMEOBJ_USE arm.
		return true
	}
	// The GetGameObjectIfCanInteractWith gates (Player.cpp:2363): the "Point"
	// icon and GameObject::IsWithinDistInMap (GameObject.cpp:2760-2763,
	// GeoBox/lock-spell legs included) apply here as in C++.
	if goState.IconName == "Point" {
		return true
	}
	if !s.gameObjectWithinDistInMap(ctx, goState) {
		return true
	}
	// Eluna GAMEOBJECT_EVENT_ON_USE (event 14), fired from
	// HandleGameobjectReportUse after the interact gates
	// (SpellHandler.cpp:318-336): (event, go, player) — cancel skips the
	// achievement-criteria update, like the C++ early return.
	if s.fireGameObjectEvent(ctx, guid, scripting.GameObjectEventOnUse, s.luaPlayer()) {
		return true
	}
	s.updateAchievementCriteria(criteriaTypeUseGameObject, entry, 1)
	return true
}

// gooberTemplateData carries the gameobject_template data columns used by the
// GameObject::Use GAMEOBJECT_TYPE_GOOBER arm (GameObjectData.h:171-197).
type gooberTemplateData struct {
	lockID        uint32 // data0
	questID       uint32 // data1
	eventID       uint32 // data2
	autoCloseTime uint32 // data3
	customAnim    uint32 // data4
	consumable    uint32 // data5
	pageID        uint32 // data7
	spellID       uint32 // data10
	linkedTrapID  uint32 // data12
	gossipID      uint32 // data19
}

// triggerLinkedTrapGameObject ports GameObject::TriggeringLinkedGameObject
// (GameObject.cpp:1399-1413) for the goober Use arm (GameObject.cpp:1675-1676):
// the linked template must be a TRAP whose spell resolves, and the trap GO
// casts that spell on the user — non-triggered, with the trap GO as caster
// (WorldObject::CastSpell, Object.cpp:2904). The linked trap is the GO C++
// spawns at the goober's position at Create time (GameObject.cpp:409-420),
// so the live record is found by entry near the goober; when no record
// exists — Go has no Create-time linked-spawn twin — the cast rides a
// transient motion at the goober's position carrying the trap entry, so the
// spell still lands on the user. Residual gap: that fallback names the
// goober's GUID as the caster in SMSG_SPELL_START instead of the trap GO's,
// which has no live GUID in Go. An unknown trap spell fizzles silently in
// the cast path (spellKnown gate), matching C++'s GetSpellInfo null return.
func (s *session) triggerLinkedTrapGameObject(ctx context.Context, goState *dynamicGameObjectState, linkedTrapID uint32) {
	if s == nil || s.server == nil {
		return
	}
	var targetLevel uint32
	if s.player != nil {
		targetLevel = uint32(s.player.Level)
	}
	s.server.triggerLinkedTrapGameObject(ctx, goState, linkedTrapID, s.playerGUID, targetLevel)
}

// triggerLinkedTrapGameObject is the Server-level form, shared with the
// creature-user goober arm: target is the Use() user, targetLevel its
// level for the ownerless-trap GetLevelForTarget fallback.
func (srv *Server) triggerLinkedTrapGameObject(ctx context.Context, goState *dynamicGameObjectState, linkedTrapID uint32, targetGUID uint64, targetLevel uint32) {
	s := srv
	if s == nil || goState == nil || linkedTrapID == 0 || targetGUID == 0 {
		return
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var trapType, trapSpellID, trapLevel int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0), COALESCE(Data3, 0), COALESCE(Data1, 0) FROM gameobject_template WHERE entry = ? LIMIT 1", linkedTrapID).Scan(&trapType, &trapSpellID, &trapLevel); err != nil || trapType != int64(GameObjectTypeTrap) || trapSpellID == 0 {
		return
	}
	spellID := uint32(trapSpellID)
	// Nearest live or static trap GO of the linked entry: C++ spawns the
	// linked trap at the goober's exact position, so a 10yd radius covers
	// DB placement jitter without sweeping in unrelated traps.
	var trapGUID uint64
	bestDist := float64(10)
	s.scanNearbyGameObjectsAtServer(ctx, goState.Map, goState.InstanceID, goState.X, goState.Y, 10, func(g nearbyGameObject) {
		if g.entry != linkedTrapID {
			return
		}
		if d := distance3D(goState.X, goState.Y, goState.Z, g.x, g.y, g.z); d <= bestDist {
			bestDist = d
			trapGUID = g.guid
		}
	})
	var motion *creatureMotion
	if trapGUID != 0 {
		// A static-row GUID has no live record, so syntheticGOMotion
		// returns nil for it and the transient motion below fires the
		// cast from the same spot instead.
		motion = s.syntheticGOMotion(goState.Map, goState.InstanceID, trapGUID)
	}
	if motion == nil {
		// No live linked trap: cast from the goober's spot with the
		// trap's entry (see the header comment for the GUID caveat).
		motion = &creatureMotion{
			GUID: goState.GUID, Entry: linkedTrapID, Map: goState.Map, InstanceID: goState.InstanceID,
			X: goState.X, Y: goState.Y, Z: goState.Z, Orientation: goState.Orientation,
			PhaseMask: goState.PhaseMask, AIName: "SmartAI", BaseIsGameObject: true,
		}
	}
	// GameObject::GetLevelForTarget (GameObject.cpp:1305-1319): an
	// ownerless trap reads trap.level (data1), else the target's
	// level. The synthetic motion carried Level 0, so trap casts
	// resolved hit/resist at level 0 instead of the trap's.
	if motion.OwnerGUID == 0 {
		if trapLevel > 0 {
			motion.Level = uint32(trapLevel)
		} else if targetLevel > 0 {
			motion.Level = targetLevel
		}
		motion.LevelKnown = motion.Level > 0
	}
	s.castCreatureSpell(ctx, motion, spellID, targetGUID)
}

// loadGooberTemplate fetches the template data fields the goober use-arm reads.
func (s *session) loadGooberTemplate(ctx context.Context, entry uint32) gooberTemplateData {
	var tpl gooberTemplateData
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return tpl
	}
	var lockID, questID, eventID, autoCloseTime, customAnim, consumable, pageID, spellID, linkedTrapID, gossipID int64
	err := s.server.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(Data0, 0), COALESCE(Data1, 0), COALESCE(Data2, 0), COALESCE(Data3, 0), COALESCE(Data4, 0),
			COALESCE(Data5, 0), COALESCE(Data7, 0), COALESCE(Data10, 0), COALESCE(Data12, 0), COALESCE(Data19, 0)
		FROM gameobject_template WHERE entry = ? LIMIT 1`, entry).
		Scan(&lockID, &questID, &eventID, &autoCloseTime, &customAnim, &consumable, &pageID, &spellID, &linkedTrapID, &gossipID)
	if err != nil {
		return tpl
	}
	tpl.lockID = uint32(lockID)
	tpl.questID = uint32(questID)
	tpl.eventID = uint32(eventID)
	tpl.autoCloseTime = uint32(autoCloseTime)
	tpl.customAnim = uint32(customAnim)
	tpl.consumable = uint32(consumable)
	tpl.pageID = uint32(pageID)
	tpl.spellID = uint32(spellID)
	tpl.linkedTrapID = uint32(linkedTrapID)
	tpl.gossipID = uint32(gossipID)
	return tpl
}

// loadGameObjectTemplateData fetches gameobject_template data0..data23 for the
// GameObject::Use arms that read type-specific template fields
// (GameObjectData.h:110-372); the wide tail covers goober (noDamageImmune at
// data11, allowMounted at data17) and questgiver.allowMounted (data8).
func (s *session) loadGameObjectTemplateData(ctx context.Context, entry uint32) [24]uint32 {
	if s.server == nil {
		return [24]uint32{}
	}
	return s.server.loadGameObjectTemplateData(ctx, entry)
}

func (s *Server) loadGameObjectTemplateData(ctx context.Context, entry uint32) [24]uint32 {
	var data [24]uint32
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return data
	}
	var d [24]int64
	err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(Data0, 0), COALESCE(Data1, 0), COALESCE(Data2, 0), COALESCE(Data3, 0),
			COALESCE(Data4, 0), COALESCE(Data5, 0), COALESCE(Data6, 0), COALESCE(Data7, 0),
			COALESCE(Data8, 0), COALESCE(Data9, 0), COALESCE(Data10, 0), COALESCE(Data11, 0),
			COALESCE(Data12, 0), COALESCE(Data13, 0), COALESCE(Data14, 0), COALESCE(Data15, 0),
			COALESCE(Data16, 0), COALESCE(Data17, 0), COALESCE(Data18, 0), COALESCE(Data19, 0),
			COALESCE(Data20, 0), COALESCE(Data21, 0), COALESCE(Data22, 0), COALESCE(Data23, 0)
		FROM gameobject_template WHERE entry = ? LIMIT 1`, entry).
		Scan(&d[0], &d[1], &d[2], &d[3], &d[4], &d[5], &d[6], &d[7],
			&d[8], &d[9], &d[10], &d[11], &d[12], &d[13], &d[14], &d[15],
			&d[16], &d[17], &d[18], &d[19], &d[20], &d[21], &d[22], &d[23])
	if err != nil {
		return data
	}
	for i := range d {
		data[i] = uint32(d[i])
	}
	return data
}

// useGameObjectChair mirrors the GAMEOBJECT_TYPE_CHAIR arm of GameObject::Use
// (GameObject.cpp:1550-1629): the player teleports to the nearest free slot
// along the chair's orthogonal axis and sits. C++ teleports with
// TELE_TO_NOT_LEAVE_TRANSPORT | TELE_TO_NOT_LEAVE_COMBAT |
// TELE_TO_NOT_UNSUMMON_PET; Go's teleportTo stops combat and may unsummon
// the pet (documented, same as the barber-chair arm).
func (s *session) useGameObjectChair(ctx context.Context, goState *dynamicGameObjectState, entry uint32) {
	if s.server == nil || s.player == nil {
		return
	}
	tpl := s.loadGameObjectTemplateData(ctx, entry)
	slots := tpl[0] // chair.slots (data0)
	if slots == 0 {
		slots = 1 // C++ DB-error fallback: one default slot
	}
	height := tpl[1] // chair.height (data1)
	orthogonal := float64(goState.Orientation) + math.Pi/2
	slotPos := func(i uint32) (float32, float32) {
		relative := float64(goState.Size)*float64(i) - float64(goState.Size)*float64(slots-1)/2.0
		return goState.X + float32(relative*math.Cos(orthogonal)), goState.Y + float32(relative*math.Sin(orthogonal))
	}
	sv := s.server
	// Snapshot occupant GUIDs before resolving sessions so no session lock is
	// ever taken while holding objectsMu.
	sv.objectsMu.RLock()
	snapshot := make(map[uint32]uint64, slots)
	for i := uint32(0); i < slots; i++ {
		if og := goState.ChairSlots[i]; og != 0 {
			snapshot[i] = og
		}
	}
	sv.objectsMu.RUnlock()
	// A slot stays taken only while its occupant is online, in a chair sit
	// state (C++: IsSitState() && GetStandState() != UNIT_STAND_STATE_SIT),
	// and within 0.1 yards of the slot position.
	occupied := make(map[uint32]bool, len(snapshot))
	for i, og := range snapshot {
		sx, sy := slotPos(i)
		occ := sv.playerSessionForGUID(og)
		if occ == nil || occ.player == nil {
			continue
		}
		switch occ.player.StandState {
		case 2, 4, 5, 6: // SIT_CHAIR, SIT_LOW/MEDIUM/HIGH_CHAIR
		default:
			continue
		}
		dx := float64(occ.player.X - sx)
		dy := float64(occ.player.Y - sy)
		if math.Hypot(dx, dy) < 0.1 {
			occupied[i] = true
		}
	}
	var nearestSlot uint32
	nearestX, nearestY := goState.X, goState.Y
	foundFree := false
	lowestDist := 100.0 // DEFAULT_VISIBILITY_DISTANCE (GameObject.cpp:1582)
	sv.objectsMu.Lock()
	if goState.ChairSlots == nil {
		goState.ChairSlots = make(map[uint32]uint64, slots)
	}
	for i := uint32(0); i < slots; i++ {
		if occupied[i] {
			continue
		}
		goState.ChairSlots[i] = 0
		foundFree = true
		sx, sy := slotPos(i)
		dx := float64(s.player.X - sx)
		dy := float64(s.player.Y - sy)
		if dist := pointDistance(math.Hypot(dx, dy), float64(s.player.CombatReach)); dist <= lowestDist { // GameObject.cpp:1607 player->GetDistance2d(x, y)
			lowestDist = dist
			nearestSlot = i
			nearestX, nearestY = sx, sy
		}
	}
	if foundFree {
		goState.ChairSlots[nearestSlot] = s.playerGUID
	}
	sv.objectsMu.Unlock()
	if !foundFree {
		return
	}
	// GameObject.cpp:1624: the chair-slot teleport carries
	// TELE_TO_NOT_LEAVE_TRANSPORT | TELE_TO_NOT_LEAVE_COMBAT |
	// TELE_TO_NOT_UNSUMMON_PET, so it keeps combat and the pet.
	s.teleportToStayOnTransport(goState.Map, nearestX, nearestY, goState.Z, goState.Orientation, true, true, true)
	s.setStandState(4 + uint8(height)) // UNIT_STAND_STATE_SIT_LOW_CHAIR + height
	s.sendPlayerUpdate()
}

func (s *Server) getOrLoadGameObjectState(ctx context.Context, guid uint64, lowGUID, entry, mapID, instanceID uint32) (*dynamicGameObjectState, error) {
	if s == nil {
		return nil, nil
	}
	if dyn := s.gameObjectState(mapID, instanceID, guid); dyn != nil {
		return dyn, nil
	}

	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil, nil
	}

	// Same field set materializeStaticGameObjectState banks: a GO
	// first touched here (activate/gossip/spell paths) must not
	// lose animprogress/flags/faction/parent rotation/respawn delay
	// a later SaveToDB or create block would read back.
	var goMap, goState, goType, displayID, data1, phaseMask, animProgress, flags, faction int64
	var data0, data2, data3, data4, data5, data11, spawnSecs int64
	var goX, goY, goZ, goO, size, rot0, rot1, rot2, rot3, pr0, pr1, pr2, pr3 float64
	var iconName, scriptName string
	loadQuery := func(overrideJoin, flagsExpr, factionExpr string) string {
		return `SELECT g.map, g.position_x, g.position_y, g.position_z, g.orientation, g.state, g.animprogress,
		t.type, t.displayId, t.size, COALESCE(t.data1, 0), COALESCE(t.IconName, ''), COALESCE(g.phaseMask, 0), COALESCE(t.ScriptName, ''),
		g.rotation0, g.rotation1, g.rotation2, g.rotation3, ` + flagsExpr + `, ` + factionExpr + `,
		COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1),
		COALESCE(t.data2, 0), COALESCE(t.data3, 0), COALESCE(t.data4, 0), COALESCE(t.data5, 0), COALESCE(t.data11, 0), COALESCE(g.spawntimesecs, 0), COALESCE(t.data0, 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
		` + overrideJoin + `
		LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
		WHERE g.guid = ? AND g.id = ? LIMIT 1`
	}
	scan := func(query string) error {
		return s.WorldStore.DB.QueryRowContext(ctx, query, lowGUID, entry).Scan(&goMap, &goX, &goY, &goZ, &goO, &goState, &animProgress, &goType, &displayID, &size, &data1, &iconName, &phaseMask, &scriptName, &rot0, &rot1, &rot2, &rot3, &flags, &faction, &pr0, &pr1, &pr2, &pr3, &data2, &data3, &data4, &data5, &data11, &spawnSecs, &data0)
	}
	err := scan(loadQuery("LEFT JOIN gameobject_overrides AS ov ON ov.spawnId = g.guid", "COALESCE(ov.flags, ta.flags, 0)", "COALESCE(ov.faction, ta.faction, 0)"))
	if err != nil {
		err = scan(loadQuery("", "COALESCE(ta.flags, 0)", "COALESCE(ta.faction, 0)"))
	}
	if err != nil {
		return nil, err
	}
	// Create animprogress switch (GameObject.cpp:353-391).
	switch uint8(goType) {
	case GameObjectTypeTrap, GameObjectTypeFishingNode:
		animProgress = 0
	case GameObjectTypeDestructibleBuilding:
		animProgress = 255
	}
	if gameObjectLoadNoDespawn(uint8(goType), spawnSecs, data3, data4, data5, data11) {
		flags |= int64(goFlagNoDespawn)
	}

	dyn := &dynamicGameObjectState{
		GUID:       guid,
		LowGUID:    lowGUID,
		Entry:      entry,
		ScriptName: scriptName,
		// GameObject load (GameObject.cpp:399) banks the template script
		// id as the last-used one, so the first gossip select after load
		// never trips the reload guard.
		LastUsedScriptID:      scriptIDForName(scriptName),
		LastUsedScriptIDKnown: true,
		Map:                   uint32(goMap),
		InstanceID:            instanceID,
		X:                     float32(goX),
		Y:                     float32(goY),
		Z:                     float32(goZ),
		Orientation:           float32(goO),
		State:                 uint8(goState),
		SpawnState:            uint8(goState),
		Type:                  uint8(goType),
		DisplayID:             uint32(displayID),
		Size:                  float32(size),
		IconName:              iconName,
		PhaseMask:             uint32(phaseMask),
		Data1:                 uint32(data1),
		AnimProgress:          uint8(animProgress),
		Flags:                 uint32(flags),
		Faction:               uint32(faction),
		ParentRotation:        validatedParentRotation([4]float32{float32(pr0), float32(pr1), float32(pr2), float32(pr3)}),
	}
	// m_localRotation twin, ObjectMgr.cpp:2518-2522 non-unit rule
	// applied (see materializeStaticGameObjectState).
	dyn.LocalRotation[0], dyn.LocalRotation[1], dyn.LocalRotation[2], dyn.LocalRotation[3] = validatedGameObjectRotation(float32(rot0), float32(rot1), float32(rot2), float32(rot3), dyn.Orientation)
	dyn.RespawnDelaySec = gameObjectLoadRespawnDelay(dyn.Type, spawnSecs, data3, data4, data5, data11)
	dyn.RespawnDelaySet = true
	if dyn.Type == GameObjectTypeTransport {
		dyn.Level = uint32(data0) // GAMEOBJECT_LEVEL = transport.pause (GameObject.cpp:365)
	}
	if dyn.Type == GameObjectTypeFishingHole {
		minOpens, maxOpens := data2, data3
		if maxOpens > 0 {
			if minOpens < 0 {
				minOpens = 0
			}
			if maxOpens < minOpens {
				maxOpens = minOpens
			}
			dyn.FishingMaxOpens = uint32(minOpens)
			if maxOpens > minOpens {
				dyn.FishingMaxOpens += uint32(rand.Int63n(maxOpens - minOpens + 1))
			}
		}
	}

	// Spawn-row ScriptName override (ObjectMgr.cpp:2486); best-effort
	// like the creature twin so schemas without the column still load.
	_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ScriptName, '') FROM gameobject WHERE guid = ?", lowGUID).Scan(&dyn.SpawnScriptName)
	s.storeGameObjectState(dyn)

	return dyn, nil
}

// dynLocalRotation returns the runtime GO's local rotation for a create
// block, falling back to identity when no summon recorded one (all pre-existing
// runtime spawns carry the zero value, so their blocks are unchanged).
// dynParentRotation is the m_parentRotation twin for dyn-sourced create
// blocks; the zero value (never stamped) reads as identity, matching
// Create's no-addon default (GameObject.cpp:322-331).
func dynParentRotation(dyn *dynamicGameObjectState) [4]float32 {
	if dyn == nil || dyn.ParentRotation == [4]float32{} {
		return [4]float32{0, 0, 0, 1}
	}
	return dyn.ParentRotation
}

func dynLocalRotation(dyn *dynamicGameObjectState) [4]float32 {
	if dyn == nil || dyn.LocalRotation == [4]float32{} {
		return [4]float32{0, 0, 0, 1}
	}
	return dyn.LocalRotation
}

// goEffectiveScriptName is GameObject::GetScriptId's name resolution
// (GameObject.cpp:2147-2154): the spawn row's ScriptName wins when set,
// else the template's. LastUsedScriptID still banks the template id at
// load (GameObject.cpp:399), so a spawn-scripted GO trips the gossip
// script-reload guard on first select, exactly as in C++.
func goEffectiveScriptName(dyn *dynamicGameObjectState) string {
	if dyn == nil {
		return ""
	}
	if dyn.SpawnScriptName != "" {
		return dyn.SpawnScriptName
	}
	return dyn.ScriptName
}

// setGameObjectByte1 mirrors GameObject::SetByteValue(GAMEOBJECT_BYTES_1,
// byteIndex, value) (GameObject.cpp:2407 packing: byte 0 state, 1 type,
// 2 artkit, 3 animprogress) on the live state record. Byte 0 callers must
// keep using setGameObjectState, which additionally fires the GO-state-changed
// hook; this helper fires no hook, matching C++ SetByteValue.
func (s *Server) setGameObjectByte1(mapID, instanceID uint32, guid uint64, byteIndex int, value uint8) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	dyn := s.gameObjectStateLocked(mapID, instanceID, guid)
	if dyn == nil {
		return
	}
	switch byteIndex {
	case 0:
		dyn.State = value
	case 1:
		dyn.Type = value
	case 2:
		dyn.ArtKit = value
	case 3:
		dyn.AnimProgress = value
	}
}

func (s *Server) setGameObjectState(guid uint64, state uint8) {
	if s == nil {
		return
	}
	found := false
	var mapID, instanceID, bytes1 uint32
	s.objectsMu.Lock()
	if s.dynamicGameObjects == nil {
		s.objectsMu.Unlock()
		return
	}
	if dyn, ok := s.dynamicGameObjects[guid]; ok && dyn != nil {
		dyn.State = state
		mapID, instanceID = dyn.Map, dyn.InstanceID
		bytes1 = uint32(dyn.State) | uint32(dyn.Type)<<8 | uint32(dyn.ArtKit)<<16 | uint32(dyn.AnimProgress)<<24
		found = true
	}
	s.objectsMu.Unlock()
	if found {
		// SetGoState marks GAMEOBJECT_BYTES_1 dirty
		// (GameObject.cpp:2407-2409); Go has no update tick, so the
		// values update is the client-visible half, matching
		// setGameObjectStateInInstance.
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectBytes1: bytes1})
	}
	// Eluna GAMEOBJECT_EVENT_ON_GO_STATE_CHANGED (event 10), fired from
	// GameObject::SetGoState (GameObject.cpp:2407): (event, go, state).
	// The hook runs after objectsMu is released — Lua handlers must never
	// run under the object lock.
	if found {
		s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnGOStateChange, uint32(state))
	}
}

func (s *Server) scheduleGameObjectReset(guid uint64, delay time.Duration) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	dyn, ok := s.dynamicGameObjects[guid]
	if !ok || dyn == nil {
		s.objectsMu.Unlock()
		return
	}
	if dyn.AutoCloseTimer != nil {
		dyn.AutoCloseTimer.Stop()
	}
	mapID := dyn.Map
	dyn.AutoCloseTimer = time.AfterFunc(delay, func() {
		// Routed through setGameObjectState so the Eluna
		// GAMEOBJECT_EVENT_ON_GO_STATE_CHANGED hook fires, matching C++
		// where the door auto-close goes through GameObject::SetGoState.
		s.setGameObjectState(guid, GameObjectStateReady)
		s.broadcastGameObjectResetState(mapID, guid)
	})
	s.objectsMu.Unlock()
}

func (s *Server) broadcastToMap(mapID uint32, opcode uint16, payload []byte) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != mapID {
			continue
		}
		_ = target.write(opcode, payload, true)
	}
}

func (s *Server) broadcastGameObjectCustomAnim(mapID uint32, guid uint64, anim uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(anim)
	s.broadcastToVisibleSetForGameObjectOnMap(uint16(protocol.OpcodeSMSG_GAMEOBJECT_CUSTOM_ANIM), buf.Bytes(), mapID, guid)
}

func (s *Server) broadcastGameObjectResetState(mapID uint32, guid uint64) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	s.broadcastToVisibleSetForGameObjectOnMap(uint16(protocol.OpcodeSMSG_GAMEOBJECT_RESET_STATE), buf.Bytes(), mapID, guid)
}

func (s *Server) broadcastGameObjectDespawn(mapID uint32, guid uint64) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	s.broadcastToVisibleSetForGameObjectOnMap(uint16(protocol.OpcodeSMSG_GAMEOBJECT_DESPAWN_ANIM), buf.Bytes(), mapID, guid)
}

func (s *Server) broadcastGameObjectDespawnAt(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32, radius float64) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	// SendObjectDeSpawnAnim (Object.cpp:1826) fans out through the GO's
	// own SendMessageToSet, so the despawn keys on the GO's stamped phase
	// (0 reads as PHASEMASK_NORMAL in the phase form) and its
	// GetVisibilityRange (Large/Infinite/far-visible overrides included,
	// Object.cpp:1534-1542); callers capture both before deleting the
	// state. A non-positive radius reads as the map range.
	if radius <= 0 {
		radius = s.visibilityRangeForMap(mapID)
	}
	s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_GAMEOBJECT_DESPAWN_ANIM), buf.Bytes(), mapID, instanceID, x, y, z, radius, phase)
}

// broadcastDestroyObjectAt is the DestroyForNearbyPlayers leg of
// WorldObject::RemoveFromWorld (Object.cpp:1112-1120, :3512-3541):
// SMSG_DESTROY_OBJECT (GUID + onDeath byte, 0 for non-units) fanned
// out from the removed object's captured position/phase, after any
// despawn-anim packet. GameObject::Delete (GameObject.cpp:924-940)
// and DynamicObject::Remove (DynamicObject.cpp:170-177) both end in
// RemoveFromWorld, so their Go despawn twins send anim then destroy.
func (s *Server) broadcastDestroyObjectAt(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32) {
	s.destroyForNearbyPlayers(mapID, instanceID, guid, x, y, z, phase, s.gameObjectVisibilityRange(mapID, instanceID, guid), 0, false, 0)
}

// broadcastDestroyObjectInstanceWide/MapWide send SMSG_DESTROY_OBJECT
// without a position gate, for removals whose object never
// materialized a state to range from; the client ignores a destroy
// for an object it never created.
func (s *Server) broadcastDestroyObjectInstanceWide(mapID, instanceID uint32, guid uint64) {
	buf := protocol.NewBuffer(9)
	buf.WriteU64(guid)
	buf.WriteU8(0)
	s.broadcastToInstance(mapID, instanceID, uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), buf.Bytes(), nil)
}

func (s *Server) broadcastDestroyObjectMapWide(mapID uint32, guid uint64) {
	buf := protocol.NewBuffer(9)
	buf.WriteU64(guid)
	buf.WriteU8(0)
	s.broadcastToMap(mapID, uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), buf.Bytes())
}

// destroyForNearbyPlayers is WorldObject::DestroyForNearbyPlayers
// (Object.cpp:3512-3541) over DestroyForPlayer (:250-273): every
// player within the object's GetVisibilityRange (radius; dead
// included, reqAlive=false) who shares its phase gets
// SMSG_DESTROY_OBJECT (GUID + onDeath byte), preceded by
// SMSG_ARENA_UNIT_DESTROYED for unit/player GUIDs in an arena.
// Skipped: the object itself and its charmer (puppet leg). The
// HaveAtClient gate has no per-player created-set for
// creatures/GOs in Go (players track visiblePlayers, erased here),
// so range+phase stand in for it. The range test is
// IsWithinDistInMap(radius) (GridNotifiers.h AnyPlayerInObjectRangeCheck):
// strict < on the center distance against radius + own combat
// reach (ownReach; 0 for gameobjects/dynamic objects, Object.h:313)
// + the player's combat reach.
func (s *Server) destroyForNearbyPlayers(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32, radius float64, ownReach float32, onDeath bool, charmerGUID uint64) {
	if s == nil || guid == 0 {
		return
	}
	if phase == 0 {
		phase = 1
	}
	if radius <= 0 {
		radius = s.visibilityRangeForMap(mapID)
	}
	type recipient struct {
		sess *session
		guid uint64
	}
	s.sessionsMu.RLock()
	var targets []recipient
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil ||
			target.player.Map != mapID || target.player.InstanceID != instanceID ||
			target.playerGUID == guid || target.playerGUID == charmerGUID {
			continue
		}
		if distance3D(target.player.X, target.player.Y, target.player.Z, x, y, z) >= radius+float64(ownReach)+inspectCombatReach(target.player) {
			continue
		}
		targets = append(targets, recipient{sess: target, guid: target.playerGUID})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if phase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		target.sess.sendDestroyObject(guid, onDeath)
		target.sess.removeVisiblePlayers([]uint64{guid})
	}
}

func (s *Server) nextDynamicGameObjectLowGUID() uint32 {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	// ObjectGuidGenerator<HighGuid::GameObject>::Generate
	// (ObjectGuid.h:300-309) overflow bound, as in
	// nextDynamicCreatureLowGUID: last counter handed out is 0xFFFFFD.
	if s.nextDynamicGOGUID >= 0x00FFFFFD {
		if s.Logger != nil {
			s.Logger.Error("object: gameobject GUID counter overflow, cannot generate new gameobject GUIDs")
		}
		return 0
	}
	s.nextDynamicGOGUID++
	if s.nextDynamicGOGUID < 1000000 {
		s.nextDynamicGOGUID = 1000000
	}
	return s.nextDynamicGOGUID
}

// summonGOAnimProgress is the SummonGameObject Create animprogress
// (Object.cpp:2079 passes 255; GameObject.cpp:353-391 applies it
// except fishing nodes and traps, which never take the parameter and
// read 0; destructible buildings are forced 255, same value).
func summonGOAnimProgress(goType uint8) uint8 {
	if goType == GameObjectTypeFishingNode || goType == GameObjectTypeTrap {
		return 0
	}
	return 255
}

// armSummonGameObjectRespawn is the SetRespawnTime(respawnSecs)
// expiry (Object.cpp:2085 -> GameObject.cpp:552-627, respawn-
// compatibility mode): the timer is NOT a plain despawn. At expiry
// m_respawnTime zeroes (one-shot), usetimes reset, and:
//   - fishing node: GO_JUST_DEACTIVATED -> Delete (even listed;
//     the player-owner SMSG_FISH_ESCAPED leg has no Go twin here);
//   - !spawnedByDefault (the SummonGameObject unlisted arm):
//     GO_JUST_DEACTIVATED -> Delete, except a chest/goober without
//     IsDespawnAtAction and without owner/spell, which restocks /
//     re-readies and persists (GameObject.cpp:809-826);
//   - spawnedByDefault (listed summon): door/button reset, AI
//     Reset, AddToMap — a refresh; the GO persists until the owner
//     removal sweep (RemoveAllGameObjects) deletes it.
//
// respawnSecs == 0 arms nothing (SetRespawnTime(0) sets no timer).
// The AI-Reset leg rides the smart state when present; the
// AddToMap leg re-broadcasts the create block.
func (s *Server) armSummonGameObjectRespawn(dyn *dynamicGameObjectState, respawnSecs uint32) {
	if s == nil || dyn == nil || respawnSecs == 0 {
		return
	}
	dyn.DespawnTimer = time.AfterFunc(time.Duration(respawnSecs)*time.Second, func() {
		st := s.gameObjectState(dyn.Map, dyn.InstanceID, dyn.GUID)
		if st == nil {
			return
		}
		if st.Type == GameObjectTypeFishingNode {
			s.despawnDynamicGameObjectInInstance(dyn.Map, dyn.InstanceID, dyn.GUID)
			return
		}
		if st.NotSpawnedByDefault {
			if (st.Type == GameObjectTypeChest || st.Type == GameObjectTypeGoober) &&
				st.OwnerGUID == 0 && st.SpellID == 0 && !s.gameObjectTemplateDespawnAtAction(st.Entry, st.Type) {
				// Restock/re-ready and persist; no second timer
				// (m_respawnTime already zeroed in C++).
				s.objectsMu.Lock()
				if cur := s.gameObjectStateLocked(dyn.Map, dyn.InstanceID, dyn.GUID); cur != nil {
					cur.LootState = goLootStateReady
					cur.LootStateSet = true
					cur.RestockTime = 0
				}
				s.objectsMu.Unlock()
				return
			}
			s.despawnDynamicGameObjectInInstance(dyn.Map, dyn.InstanceID, dyn.GUID)
			return
		}
		// Listed refresh: door/button back to spawn state, usetimes
		// cleared, create re-broadcast (AddToMap twin).
		if (st.Type == GameObjectTypeDoor || st.Type == GameObjectTypeButton) && st.State != GameObjectStateReady {
			s.setGameObjectStateInInstance(dyn.Map, dyn.InstanceID, dyn.GUID, st.SpawnState)
		}
		s.objectsMu.Lock()
		var snapshot *dynamicGameObjectState
		if cur := s.gameObjectStateLocked(dyn.Map, dyn.InstanceID, dyn.GUID); cur != nil {
			cur.FishingUses = 0
			cp := *cur
			snapshot = &cp
		}
		s.objectsMu.Unlock()
		if snapshot != nil {
			s.broadcastGameObjectCreateForState(snapshot)
		}
	})
}

// gameObjectTemplateDespawnAtAction is
// GameObjectTemplate::IsDespawnAtAction (GameObjectData.h:425-433):
// chest.consumable (data3) / goober.consumable (data5).
func (s *Server) gameObjectTemplateDespawnAtAction(entry uint32, goType uint8) bool {
	col := ""
	switch goType {
	case GameObjectTypeChest:
		col = "data3"
	case GameObjectTypeGoober:
		col = "data5"
	default:
		return false
	}
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	var d int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE("+col+", 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&d); err != nil {
		return false
	}
	return d != 0
}

func (s *Server) spawnDynamicGameObject(dyn *dynamicGameObjectState) {
	if s == nil || dyn == nil {
		return
	}
	// m_prevGoState twin: the spawn state is captured once at creation
	// (GameObject.cpp:349), never per-use.
	dyn.SpawnState = dyn.State
	s.storeGameObjectState(dyn)

	// Eluna GAMEOBJECT_EVENT_ON_SPAWN (event 2), fired from
	// ScriptMgr::GetGameObjectAI (ScriptMgr.cpp:1692-1699) via
	// GameObject::AIM_Initialize at Create (GameObject.cpp:400), before
	// AddToWorld — so it fires ahead of the instance-create/add hooks
	// below, in C++ order. The lazy re-fire on first Update when AI() is
	// null (GameObject.cpp:441) has no Go twin (no GO update tick). Only
	// dynamic spawns have a live server-side object — static template
	// GOs are per-client update packets, so their Create has no Go
	// counterpart.
	s.triggerGameObjectEvent(context.Background(), dyn.GUID, scripting.GameObjectEventOnSpawn)
	// Eluna INSTANCE_EVENT_ON_GAMEOBJECT_CREATE (event 6), fired from
	// GameObject::AddToWorld (GameObject.cpp:213) via the instance's zone
	// script — ahead of ON_ADD below, matching the C++ AddToWorld order
	// (zone-script create :213, Eluna add at the end). Instance maps only;
	// the static-spawn delta is documented in
	// engine/world/instance_hooks.go.
	s.triggerInstanceGameObjectCreate(dyn)
	// Eluna GAMEOBJECT_EVENT_ON_ADD (event 12), fired from
	// GameObject::AddToWorld (GameObject.cpp:233): (event, gameobject).
	// Only dynamic spawns have a live server-side object — static template
	// GOs are per-client update packets, so their map add has no Go
	// counterpart.
	s.triggerGameObjectEvent(context.Background(), dyn.GUID, scripting.GameObjectEventOnAdd)
	// Per-observer create broadcast last: Map::AddToMap runs
	// UpdateObjectVisibilityOnCreate after AddToWorld (Map.cpp:667-680),
	// so hook-side state/flag writes land in the create block. Quest
	// dyn flags, chest forced-flags and the CanSeeOrDetect recipient
	// legs are per observer.
	s.broadcastGameObjectCreateForState(dyn)
}

func isFishingSpell(spellID uint32) bool {
	switch spellID {
	case 7620, 7731, 7732, 18248, 33095, 51294:
		return true
	default:
		return false
	}
}

func (s *session) spawnFishingBobber(ctx context.Context, target protocol.SpellTargetData, spellID uint32, durationMs int64) {
	if s == nil || s.server == nil || s.player == nil || target.Flags&protocol.SpellTargetFlagDestLocation == 0 {
		return
	}
	entry := uint32(35591)
	displayID := uint32(0)
	size := float32(1)
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var display, sizeValue int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT displayId, size FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&display, &sizeValue); err == nil {
			displayID = uint32(display)
			if sizeValue > 0 {
				size = float32(sizeValue)
			}
		}
	}
	lowGUID := s.server.nextDynamicGameObjectLowGUID()
	dyn := &dynamicGameObjectState{GUID: gameObjectGUID(lowGUID, entry), LowGUID: lowGUID, Entry: entry, OwnerGUID: s.playerGUID, OwnerListed: true, SpellID: spellID, Map: s.player.Map, InstanceID: s.player.InstanceID, X: target.Destination.X, Y: target.Destination.Y, Z: target.Destination.Z, Orientation: s.player.Orientation, State: GameObjectStateReady, Type: GameObjectTypeFishingNode, DisplayID: displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, PhaseMask: s.currentPlayerPhaseMask(), IsRuntimeSpawn: true}
	// SpellEffects.cpp:4982-4999: the bobber's lifetime is the spell
	// duration shortened by a lastSec roll (urand(0,2) -> {3,7,13}s), and
	// the bite lands FISHING_BOBBER_READY_TIME (5s, GameObject.h:77) before
	// the timeout (GameObject.cpp:510-534) — the catch window is exactly
	// those 5s; a use before the bite answers FISH_NOT_HOOKED
	// (GameObject.cpp:1798-1803).
	lifetime := durationMs
	if shortened := durationMs - int64([]int32{3, 7, 13}[rand.Intn(3)])*1000 + 5000; shortened < lifetime {
		lifetime = shortened
	}
	if lifetime < 6000 {
		lifetime = 6000
	}
	biteAt := lifetime - 5000
	dyn.AutoCloseTimer = time.AfterFunc(time.Duration(biteAt)*time.Millisecond, func() {
		// Bite arm (GameObject.cpp:510-535): GO_STATE_ACTIVE plus
		// GO_FLAG_NODESPAWN; the values update goes to the visible
		// set here where C++ sends it to the caster only.
		s.server.objectsMu.Lock()
		if st := s.server.gameObjectStateLocked(dyn.Map, dyn.InstanceID, dyn.GUID); st != nil {
			st.Flags |= 0x20 // GO_FLAG_NODESPAWN
		}
		s.server.objectsMu.Unlock()
		s.server.setGameObjectStateInInstance(dyn.Map, dyn.InstanceID, dyn.GUID, GameObjectStateActive)
		s.server.broadcastGameObjectCustomAnimInInstance(dyn.Map, dyn.InstanceID, dyn.GUID, 0)
	})
	dyn.DespawnTimer = time.AfterFunc(time.Duration(lifetime)*time.Millisecond, func() {
		if s.fishingBobberGUID == dyn.GUID {
			s.fishingBobberGUID = 0
		}
		s.server.despawnDynamicGameObjectInInstance(dyn.Map, dyn.InstanceID, dyn.GUID)
	})
	s.fishingBobberGUID = dyn.GUID
	s.server.spawnDynamicGameObject(dyn)
}

// transmittedClosePoint mirrors WorldObject::GetClosePoint
// (DEFAULT_PLAYER_BOUNDING_RADIUS) (Object.cpp:3307-3311) for the no-dest
// legs of Spell::EffectTransmitted (SpellEffects.cpp:4949-4965): GetNearPoint
// with a nil searcher puts the point at casterCombatReach + dis + size along
// the caster's orientation, at the caster's z. The point takes the
// GetNearPoint LoS sweep (sweepNearPointLOS); the UpdateAllowedPositionZ
// ground clamp has no Go model on this path.
func (s *Server) transmittedClosePoint(mapID uint32, cx, cy, cz, ori, combatReach, dis float32) (float32, float32, float32) {
	offset := combatReach + dis + defaultPlayerBoundingRadius
	sx, sy := s.sweepNearPointLOS(mapID, cx, cy, cz, offset, ori)
	return sx, sy, cz
}

// transmittedNoDestDistance mirrors the no-dest legs of
// Spell::EffectTransmitted (SpellEffects.cpp:4949-4965) for a player caster:
// the radius arm when the effect has a radius entry and the spell has no
// missile speed (CalcRadius, SpellInfo.cpp:551-574, with the SPELLMOD_RADIUS
// fold), else the friendly min/max range roll (GetMinRange/GetMaxRange(true),
// SpellInfo.cpp:3061-3072, with the SPELLMOD_RANGE fold on the max). A
// failed radius lookup falls through to the range leg; a failed range
// lookup leaves both bounds zero, so the roll is 0 and the point is the
// close point at combat reach.
func (s *session) transmittedNoDestDistance(spell wotlk.Spell, eff wotlk.SpellEffect) float32 {
	if eff.RadiusIndex != 0 && spell.Speed == 0 && s.server != nil && s.server.Data != nil {
		level := uint32(0)
		if s.player != nil {
			level = uint32(s.player.Level)
		}
		if value, ok, err := s.server.Data.SpellRadius(eff.RadiusIndex, level); err == nil && ok {
			return float32(s.applySpellModFloat(spell, spellModRadius, float64(value)))
		}
	}
	var minRange, maxRange float32
	if s.server != nil && s.server.Data != nil && spell.RangeIndex != 0 {
		if entry, ok, err := s.server.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			minRange, maxRange = entry.MinFriendly, entry.MaxFriendly
		}
	}
	maxRange = float32(s.applySpellModFloat(spell, spellModRange, float64(maxRange)))
	if maxRange <= minRange {
		return minRange
	}
	return minRange + rand.Float32()*(maxRange-minRange)
}

// transmittedNoDestDistance mirrors the no-dest legs of
// Spell::EffectTransmitted (SpellEffects.cpp:4949-4965) for a creature
// caster: the same radius and friendly-range arms with raw DBC values —
// C++ folds spell mods through GetSpellModOwner, which is nil for creatures
// (SpellInfo.cpp:551-574, 3061-3072; the NPCBot radius arm has no Go model).
func (s *Server) transmittedNoDestDistance(spell wotlk.Spell, eff wotlk.SpellEffect, level uint32) float32 {
	if eff.RadiusIndex != 0 && spell.Speed == 0 && s.Data != nil {
		if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, level); err == nil && ok {
			return value
		}
	}
	var minRange, maxRange float32
	if s.Data != nil && spell.RangeIndex != 0 {
		if entry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			minRange, maxRange = entry.MinFriendly, entry.MaxFriendly
		}
	}
	if maxRange <= minRange {
		return minRange
	}
	return minRange + rand.Float32()*(maxRange-minRange)
}

// handleEffectTransmitted mirrors Spell::EffectTransmitted
// (SpellEffects.cpp:4927-5045): the generic (non-fishing, non-ritual,
// non-duel-arbiter) arm spawns the effect's MiscValue gameobject entry as a
// runtime object owned by the caster, despawning after the spell's DBC
// duration. The fishing-node arm is already bridged (spawnFishingBobber,
// called before the effect dispatch); the summoning-ritual AddGameObject cancel linkage and the linked-trap spawn have no Go model
// and stay documented. Position: C++ prefers the spell dest target, then the
// radius GetClosePoint arm, then the friendly-range roll; Go mirrors all
// three, with the ritual caster-position override preserved.
func (s *session) handleEffectTransmitted(ctx context.Context, target protocol.SpellTargetData, spell wotlk.Spell, eff wotlk.SpellEffect) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	entry := uint32(0)
	if eff.MiscValue > 0 {
		entry = uint32(eff.MiscValue)
	}
	if entry == 0 {
		return
	}
	tmpl, err := gobjectTemplateByEntry(ctx, s.server.WorldStore.DB, entry)
	if err != nil || tmpl == nil {
		return
	}
	if tmpl.goType == GameObjectTypeFishingNode {
		return
	}
	x, y, z := s.player.X, s.player.Y, s.player.Z
	if tmpl.goType != GameObjectTypeRitual {
		if target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
			x, y, z = target.Destination.X, target.Destination.Y, target.Destination.Z
		} else {
			x, y, z = s.server.transmittedClosePoint(s.player.Map, s.player.X, s.player.Y, s.player.Z, s.player.Orientation, s.player.CombatReach, s.transmittedNoDestDistance(spell, eff))
		}
	}
	lowGUID := s.server.nextDynamicGameObjectLowGUID()
	newGUID := gameObjectGUID(lowGUID, entry)
	size := tmpl.size
	if size <= 0 {
		size = 1.0
	}
	dyn := &dynamicGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: entry, OwnerGUID: s.playerGUID, OwnerListed: tmpl.goType == GameObjectTypeRitual || tmpl.goType == GameObjectTypeDuelArbiter, SpellID: spell.ID, Map: s.player.Map, InstanceID: s.player.InstanceID, X: x, Y: y, Z: z, Orientation: s.player.Orientation, State: GameObjectStateReady, Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, PhaseMask: s.currentPlayerPhaseMask(), IsRuntimeSpawn: true}
	if tmpl.goType == GameObjectTypeRitual {
		// SpellEffects.cpp:5003-5005 (GAMEOBJECT_TYPE_SUMMONING_RITUAL, player
		// caster only): the caster counts as the first unique user from summon
		// time. useSummoningRitual excludes the owner from clicking on the
		// assumption that this seed is present (GameObject.cpp:1825-1828);
		// without it a ritual needed one extra non-owner participant.
		dyn.RitualUsers = map[uint64]struct{}{s.playerGUID: {}}
		dyn.UseCount = 1 // AddUniqueUse seed counts the caster (GameObject.cpp:897-901)
	}
	// SpellEffects.cpp:5019: the object's respawn time is the spell duration;
	// a runtime spawn with a positive duration despawns when it elapses.
	if spell.DurationIndex > 0 && s.server.Data != nil {
		lvl := s.player.Level
		if lvl == 0 {
			lvl = 80
		}
		if dur, ok, derr := s.server.Data.SpellDuration(spell.DurationIndex, uint32(lvl)); derr == nil && ok && dur > 0 {
			dyn.DespawnTimer = time.AfterFunc(time.Duration(dur)*time.Millisecond, func() {
				s.server.despawnDynamicGameObjectInInstance(dyn.Map, dyn.InstanceID, dyn.GUID)
			})
		}
	}
	s.sendSummonObjectLog(spell.ID, spellEffectTransmitted, newGUID)
	s.server.spawnDynamicGameObject(dyn)
}

// creatureEffectTransmitted mirrors Spell::EffectTransmitted
// (SpellEffects.cpp:4927-5045) for a creature caster: the generic arm
// spawns the effect's MiscValue gameobject entry as a runtime object owned
// by the caster creature, despawning after the spell's DBC duration. The
// fishing-node, summoning-ritual and linked-trap arms have no Go model and
// stay documented, matching the player-path bridge (handleEffectTransmitted
// above). Position: C++ prefers the spell dest target, then the radius
// GetClosePoint arm, then the friendly-range roll; Go mirrors all three,
// with the ritual caster-position override preserved.
func (s *Server) creatureEffectTransmitted(ctx context.Context, m *creatureMotion, target protocol.SpellTargetData, spell wotlk.Spell, eff wotlk.SpellEffect) {
	if s == nil || m == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	entry := uint32(0)
	if eff.MiscValue > 0 {
		entry = uint32(eff.MiscValue)
	}
	if entry == 0 {
		return
	}
	tmpl, err := gobjectTemplateByEntry(ctx, s.WorldStore.DB, entry)
	if err != nil || tmpl == nil {
		return
	}
	if tmpl.goType == GameObjectTypeFishingNode {
		return
	}
	x, y, z := m.X, m.Y, m.Z
	if tmpl.goType != GameObjectTypeRitual {
		if target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
			x, y, z = target.Destination.X, target.Destination.Y, target.Destination.Z
		} else {
			x, y, z = s.transmittedClosePoint(m.Map, m.X, m.Y, m.Z, m.Orientation, m.CombatReach, s.transmittedNoDestDistance(spell, eff, uint32(m.Level)))
		}
	}
	lowGUID := s.nextDynamicGameObjectLowGUID()
	newGUID := gameObjectGUID(lowGUID, entry)
	size := tmpl.size
	if size <= 0 {
		size = 1.0
	}
	dyn := &dynamicGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: entry, OwnerGUID: m.GUID, OwnerListed: tmpl.goType == GameObjectTypeDuelArbiter, SpellID: spell.ID, Map: m.Map, InstanceID: m.InstanceID, X: x, Y: y, Z: z, Orientation: m.Orientation, State: GameObjectStateReady, Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, PhaseMask: m.PhaseMask, IsRuntimeSpawn: true}
	// SpellEffects.cpp:5019: the object's respawn time is the spell duration;
	// a runtime spawn with a positive duration despawns when it elapses.
	if spell.DurationIndex > 0 && s.Data != nil {
		lvl := m.Level
		if lvl == 0 {
			lvl = 80
		}
		if dur, ok, derr := s.Data.SpellDuration(spell.DurationIndex, uint32(lvl)); derr == nil && ok && dur > 0 {
			dyn.DespawnTimer = time.AfterFunc(time.Duration(dur)*time.Millisecond, func() {
				s.despawnDynamicGameObjectInInstance(dyn.Map, dyn.InstanceID, dyn.GUID)
			})
		}
	}
	s.spawnDynamicGameObject(dyn)
	// The summon-object spell log carries the caster creature's GUID,
	// fanned out to the caster's visibility set (Spell::SendLogExecute =
	// SendMessageToSet(true), Spell.cpp:4523).
	log := protocol.NewBuffer(32)
	log.WritePackedGUID(m.GUID)
	log.WriteU32(spell.ID)
	log.WriteU32(1)
	log.WriteU32(spellEffectTransmitted)
	log.WriteU32(1)
	log.WritePackedGUID(newGUID)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPELLLOGEXECUTE), log.Bytes(), m.Map, m.InstanceID, m.X, m.Y, m.Z, m.PhaseMask)
}

// cancelFishingBobber mirrors the channeled arm of Spell::cancel
// (Spell.cpp:3251-3258) for fishing: cancelling the fishing channel
// deletes the bobber (Unit::RemoveGameObject(spellId, true),
// Unit.cpp:5263-5284 — the owner link is cleared before Delete, so no
// SMSG_FISH_ESCAPED goes out; that packet only fires on the bobber's
// bite-timeout arm, GameObject.cpp:585). Go arms no activeChannel for
// fishing (finishSpellCast returns before startChannel), so the
// channel-break paths never reach removeChannelGameObjects for it — the
// live bobber is tracked on the session and cancelled explicitly here.
func (s *session) cancelFishingBobber() {
	if s == nil || s.server == nil || s.fishingBobberGUID == 0 {
		return
	}
	guid := s.fishingBobberGUID
	s.fishingBobberGUID = 0
	var mapID, instanceID uint32
	found := false
	s.server.objectsMu.Lock()
	if st := s.server.gameObjectStateLocked(s.player.Map, s.player.InstanceID, guid); st != nil {
		st.FishingHandled = true
		st.OwnerGUID = 0 // spellid sweep clears the owner link before Delete (Unit.cpp:5273): no slot/aura/cooldown legs
		st.OwnerListed = false
		mapID, instanceID = st.Map, st.InstanceID
		found = true
	}
	s.server.objectsMu.Unlock()
	if found {
		s.server.despawnDynamicGameObjectInInstance(mapID, instanceID, guid)
	}
}

// removeChannelGameObjects mirrors the channeled-spell arm of Spell::cancel
// (Spell.cpp:3251-3258): cancelling a channeled spell removes the game
// objects the channel summoned (Unit::RemoveGameObject(spellId, true),
// Unit.cpp:5263-5284). The owner link is cleared before the delete, so no
// SMSG_FISH_ESCAPED goes out on this path (that packet only fires on the
// bobber's bite-timeout arm, GameObject.cpp:585). The fishing bobber
// gameObjectByOwnerSpell mirrors Unit::GetGameObject(spellId) (Unit.cpp:5199):
// the first gameobject in the caster's m_gameObj list whose spell id
// matches. Go carries the owner link only on runtime-spawned GOs
// (dynamicGameObjects / instanceGameObjects, OwnerGUID + SpellID stamped
// at spawn — the Unit::AddGameObject twin, Unit.cpp:5208), so the scan
// covers both registries and returns 0 when no such GO exists. Static DB
// spawns carry OwnerGUID 0 and never match, like C++'s wild-summoned
// objects that never enter m_gameObj (SpellEffects.cpp:3585).
func (s *Server) gameObjectByOwnerSpell(ownerGUID uint64, spellID uint32) uint64 {
	if s == nil || ownerGUID == 0 {
		return 0
	}
	// First match in m_gameObj (registration) order (Unit.cpp:5201-5203);
	// registration order is LowGUID order (monotonic allocator). No
	// spellId-0 special case: 0 matches the first listed GO with no
	// creating spell (Lua/SmartAI SummonGameObject). Owner-stamped but
	// unlisted GOs never match (OwnerListed gate).
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	var best *dynamicGameObjectState
	consider := func(state *dynamicGameObjectState) {
		if state != nil && state.IsRuntimeSpawn && state.OwnerListed && state.OwnerGUID == ownerGUID && state.SpellID == spellID {
			if best == nil || state.LowGUID < best.LowGUID {
				best = state
			}
		}
	}
	for _, state := range s.dynamicGameObjects {
		consider(state)
	}
	for _, byGUID := range s.instanceGameObjects {
		for _, state := range byGUID {
			consider(state)
		}
	}
	if best == nil {
		return 0
	}
	return best.GUID
}

// clearGameObjectOwnerSlot mirrors the m_ObjectSlot loop of
// Unit::RemoveGameObject (Unit.cpp:5233-5240): the slot holding the
// removed GO's GUID is cleared on the owner — the owning player
// session's ObjectSlots, or the owning creature motion's. It runs
// only for the ptr-overload delete (the despawn's owner link is
// still set there); the spellid sweep and RemoveAllGameObjects
// clear the owner link first, and C++ performs no slot loop on
// those paths.
func (s *Server) clearGameObjectOwnerSlot(ownerGUID, guid uint64, mapID, instanceID uint32) {
	if s == nil || guid == 0 || ownerGUID == 0 {
		return
	}
	if owner := s.findSessionByGUID(ownerGUID); owner != nil && owner.player != nil {
		// RemoveFromOwner resolves the owner map-scoped
		// (GameObject.cpp:188-205): an owner who changed map (mage
		// portal case) gets no RemoveGameObject legs at all.
		if owner.player.Map != mapID || owner.player.InstanceID != instanceID {
			return
		}
		for i := range owner.player.ObjectSlots {
			if owner.player.ObjectSlots[i] == guid {
				owner.player.ObjectSlots[i] = 0
				return
			}
		}
		return
	}
	if m := s.findCreatureMotion(mapID, instanceID, ownerGUID); m != nil {
		s.motionMu.Lock()
		for i := range m.ObjectSlots {
			if m.ObjectSlots[i] == guid {
				m.ObjectSlots[i] = 0
				break
			}
		}
		s.motionMu.Unlock()
	}
}

// removeGameObjectsByOwnerSpell mirrors Unit::RemoveGameObject(spellid, del)
// (Unit.cpp:5263): every owned GO of that spell id has its owner link
// cleared (Unit.cpp:5273) and is deleted. A spell id of 0 matches all
// owned GOs (Unit.cpp:5271). Unlike the ptr overload it performs no aura
// strip, no cooldown release and no slot clearing — the owner link is
// cleared before the despawn, so the despawn's U3 legs stay silent, and
// the single cooldown release comes from the caller's own aura removal
// (SpellAuras.cpp:611-613). The channel-cleanup leg below
// and the Lua RemoveGameObject bridge share this sweep.
func (s *Server) removeGameObjectsByOwnerSpell(ownerGUID uint64, spellID uint32) {
	s.removeGameObjectsByOwnerSpellDel(ownerGUID, spellID, true)
}

// removeGameObjectsByOwnerSpellDel is the del-aware form: del=false
// (Unit.cpp:5274) unregisters only — owner link cleared, GO stays in
// the world, respawn timer untouched. Only listed GOs are swept;
// owner-stamped-but-unlisted GOs are invisible to this overload.
// Despawn order is registration (LowGUID) order, the m_gameObj
// front-to-back walk.
func (s *Server) removeGameObjectsByOwnerSpellDel(ownerGUID uint64, spellID uint32, del bool) {
	if s == nil || ownerGUID == 0 {
		return
	}
	type goRef struct {
		mapID      uint32
		instanceID uint32
		guid       uint64
		lowGUID    uint32
	}
	var refs []goRef
	s.objectsMu.Lock()
	collect := func(state *dynamicGameObjectState) {
		if state != nil && state.IsRuntimeSpawn && state.OwnerListed && state.OwnerGUID == ownerGUID && (spellID == 0 || state.SpellID == spellID) {
			state.OwnerGUID = 0 // C++ clears the owner link before Delete (Unit.cpp:5273)
			state.OwnerListed = false
			refs = append(refs, goRef{mapID: state.Map, instanceID: state.InstanceID, guid: state.GUID, lowGUID: state.LowGUID})
		}
	}
	for _, state := range s.dynamicGameObjects {
		collect(state)
	}
	for _, byGUID := range s.instanceGameObjects {
		for _, state := range byGUID {
			collect(state)
		}
	}
	s.objectsMu.Unlock()
	if !del {
		return
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].lowGUID < refs[j].lowGUID })
	for _, ref := range refs {
		s.despawnDynamicGameObjectInInstance(ref.mapID, ref.instanceID, ref.guid)
	}
}

// removeAllGameObjectsByOwner mirrors Unit::RemoveAllGameObjects
// (Unit.cpp:5287-5299): while the owner has owned GOs, each has its
// owner link cleared and is deleted — with no aura strip, no cooldown
// release, no slot clearing and no SMSG_FISH_ESCAPED (unlike the ptr
// overload). The owner link is cleared before the despawn, so the
// despawn's U3 legs stay silent. Callers: Unit::RemoveFromWorld /
// CleanupBeforeRemoveFromMap (Unit.cpp:9795, 9839) — the logout path
// and creature removal.
func (s *Server) removeAllGameObjectsByOwner(ownerGUID uint64) {
	if s == nil || ownerGUID == 0 {
		return
	}
	type goRef struct {
		mapID      uint32
		instanceID uint32
		guid       uint64
		lowGUID    uint32
	}
	var refs []goRef
	s.objectsMu.Lock()
	collect := func(state *dynamicGameObjectState) {
		if state != nil && state.IsRuntimeSpawn && state.OwnerListed && state.OwnerGUID == ownerGUID {
			state.OwnerGUID = 0 // C++ clears the owner link before Delete (Unit.cpp:5293)
			state.OwnerListed = false
			refs = append(refs, goRef{mapID: state.Map, instanceID: state.InstanceID, guid: state.GUID, lowGUID: state.LowGUID})
		}
	}
	for _, state := range s.dynamicGameObjects {
		collect(state)
	}
	for _, byGUID := range s.instanceGameObjects {
		for _, state := range byGUID {
			collect(state)
		}
	}
	s.objectsMu.Unlock()
	sort.Slice(refs, func(i, j int) bool { return refs[i].lowGUID < refs[j].lowGUID })
	for _, ref := range refs {
		s.despawnDynamicGameObjectInInstance(ref.mapID, ref.instanceID, ref.guid)
	}
}

// detachGameObjectFromOwner mirrors Unit::RemoveGameObject(gameObj,
// false) (Unit.cpp:5226-5261 with del=false): the owner link and list
// membership clear, the owner's slot clears, a spell-created GO strips
// the creating spell's auras from the owner and releases the owner's
// cooldown-on-event infinity — but the GO itself stays in the world
// (Headless Horseman pumpkin/soil, boss_headless_horseman.cpp:320-323).
// No-op when the GO has no owner (the owner-mismatch guard,
// Unit.cpp:5228, in GUID form).
func (s *Server) detachGameObjectFromOwner(guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	var ownerGUID uint64
	var spellID uint32
	var mapID, instanceID uint32
	s.objectsMu.Lock()
	find := func(state *dynamicGameObjectState) {
		if state != nil && state.GUID == guid && state.OwnerGUID != 0 {
			ownerGUID, spellID = state.OwnerGUID, state.SpellID
			mapID, instanceID = state.Map, state.InstanceID
			state.OwnerGUID = 0
			state.OwnerListed = false
		}
	}
	find(s.dynamicGameObjects[guid])
	if ownerGUID == 0 {
		for _, byGUID := range s.instanceGameObjects {
			find(byGUID[guid])
			if ownerGUID != 0 {
				break
			}
		}
	}
	s.objectsMu.Unlock()
	if ownerGUID == 0 {
		return
	}
	s.clearGameObjectOwnerSlot(ownerGUID, guid, mapID, instanceID)
	s.stripGameObjectOwnerSpell(mapID, instanceID, ownerGUID, spellID)
}

// stripGameObjectOwnerSpell is the shared spell leg of
// Unit::RemoveGameObject(ptr, del) (Unit.cpp:5243-5252):
// RemoveAurasDueToSpell(spellid) unconditionally, then
// SendCooldownEvent when the spell is cooldown-started-on-event.
// The owner resolves map-scoped (GameObject::RemoveFromOwner's
// ObjectAccessor lookup, GameObject.cpp:188-205): a player owner on
// another map/instance gets no legs. The aura strip does not need
// the spell row; only the release lookup does.
func (s *Server) stripGameObjectOwnerSpell(mapID, instanceID uint32, ownerGUID uint64, spellID uint32) {
	if spellID == 0 || ownerGUID == 0 {
		return
	}
	if owner := s.findSessionByGUID(ownerGUID); owner != nil && owner.playerGUID == ownerGUID {
		if owner.player == nil || owner.player.Map != mapID || owner.player.InstanceID != instanceID {
			return
		}
		owner.removeAuraWithMode(spellID, auraRemoveByDefault)
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(spellID); err == nil && found && s.spellIsCooldownStartedOnEvent(spell) {
				owner.sendSpellCooldownEvent(spell)
			}
		}
	} else if m := s.findCreatureMotion(mapID, instanceID, ownerGUID); m != nil {
		s.removeCreatureAuraWithMode(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: ownerGUID}, spellID, auraRemoveByDefault)
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(spellID); err == nil && found && s.spellIsCooldownStartedOnEvent(spell) {
				s.sendCreatureCooldownEvent(m, spell)
			}
		}
	}
}

// (EffectTransmitted FISHINGNODE arm, SpellEffects.cpp:4982-5000) is the
// only runtime GO a player channel summons in Go; without this an
// interrupted fishing channel (movement, new cast, damage abort) left the
// bobber in the world, still catchable at the 100-yard bobber use range.
func (s *session) removeChannelGameObjects(spellID uint32) {
	if s == nil || s.server == nil || spellID == 0 {
		return
	}
	// The shared sweep clears the owner link before Delete, so the
	// despawn skips SMSG_FISH_ESCAPED exactly like C++'s silent Delete.
	s.server.removeGameObjectsByOwnerSpell(s.playerGUID, spellID)
}

func (s *Server) despawnDynamicGameObject(guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	// Resolved before deletion: the ev13 fire below runs after the map
	// delete, when a fresh resolve would always miss.
	goObj := s.serverLuaGameObject(context.Background(), guid)
	// Delete's loot/state terminal events fire while the record
	// still resolves (fireGameObjectDeleteStateEvents); locate it
	// before the delete below.
	s.objectsMu.RLock()
	if dyn := s.dynamicGameObjects[guid]; dyn != nil {
		s.objectsMu.RUnlock()
		s.fireGameObjectDeleteStateEvents(dyn.Map, dyn.InstanceID, guid, goObj)
	} else {
		found := false
		for key, states := range s.instanceGameObjects {
			if states[guid] != nil {
				s.objectsMu.RUnlock()
				s.fireGameObjectDeleteStateEvents(key.MapID, key.InstanceID, guid, goObj)
				found = true
				break
			}
		}
		if !found {
			s.objectsMu.RUnlock()
		}
	}
	s.objectsMu.Lock()
	var mapID uint32
	var instanceID uint32
	var x, y, z float32
	var phase uint32
	var ownerGUID uint64
	var spellID uint32
	var fishingHandled bool
	var goType uint8
	var entry uint32
	var farVisible bool
	var isRuntime bool
	removed := false
	dyn, ok := s.dynamicGameObjects[guid]
	if !ok || dyn == nil {
		for _, states := range s.instanceGameObjects {
			if st := states[guid]; st != nil {
				dyn, ok = st, true
				break
			}
		}
	}
	if ok && dyn != nil {
		mapID = dyn.Map
		instanceID = dyn.InstanceID
		x, y, z = dyn.X, dyn.Y, dyn.Z
		phase = dyn.PhaseMask
		ownerGUID = dyn.OwnerGUID
		spellID = dyn.SpellID
		fishingHandled = dyn.FishingHandled
		goType = dyn.Type
		entry = dyn.Entry
		farVisible = dyn.FarVisible
		isRuntime = dyn.IsRuntimeSpawn
		removed = true
		if dyn.AutoCloseTimer != nil {
			dyn.AutoCloseTimer.Stop()
		}
		if dyn.DespawnTimer != nil {
			dyn.DespawnTimer.Stop()
		}
		if dyn.RespawnTimer != nil {
			dyn.RespawnTimer.Stop()
			dyn.RespawnTimer = nil
			dyn.RespawnAt = time.Time{}
		}
		delete(s.dynamicGameObjects, guid)
		if bucket := s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]; bucket != nil {
			delete(bucket, guid)
		}
	}
	s.objectsMu.Unlock()

	if removed {
		// Unit::RemoveGameObject (Unit.cpp:5233-5240): the m_ObjectSlot
		// holding this GO's GUID is cleared on the owner.
		s.clearGameObjectOwnerSlot(ownerGUID, guid, mapID, instanceID)
		// Unit::RemoveGameObject (Unit.cpp:5243-5252): the instance
		// twin's strip+release legs — a spell-created GO strips the
		// creating spell's auras from the owner, then releases the
		// owner's infinity cooldown. Ownerless BG banners route here
		// with no owner, so the legs stay vacuous for them; an owned
		// GO deleted via .gobject delete previously skipped them.
		s.stripGameObjectOwnerSpell(mapID, instanceID, ownerGUID, spellID)
	}

	// SMSG_FISH_ESCAPED is the FISHINGNODE bite-timeout arm only
	// (GameObject.cpp:577-592), like the instance despawn twin below.
	if goType == GameObjectTypeFishingNode && ownerGUID != 0 && !fishingHandled {
		if owner := s.findSessionByGUID(ownerGUID); owner != nil {
			_ = owner.write(uint16(protocol.OpcodeSMSG_FISH_ESCAPED), nil, true)
		}
	}
	if removed && !isRuntime {
		// Static DB spawn: deleting the materialized record alone
		// lets the sweep re-stream the row (resurrection); C++
		// RemoveFromWorld/Delete removes it from the map until
		// respawn, whose Go twin is the hide-set.
		s.setGameObjectHiddenInInstance(mapID, instanceID, guid, true)
	}
	if removed {
		s.broadcastGameObjectDespawnAt(mapID, instanceID, guid, x, y, z, phase, s.gameObjectVisibilityRangeForState(mapID, entry, goType, farVisible))
		s.broadcastDestroyObjectAt(mapID, instanceID, guid, x, y, z, phase)
	} else {
		// Delete on a static DB spawn that was never materialized:
		// hide it so the sweep stops re-streaming the row (the
		// instance twin's arm); runtime GUIDs match no DB row.
		s.setGameObjectHidden(guid, true)
		s.broadcastGameObjectDespawn(mapID, guid)
		// RemoveFromMap destroys regardless of materialization
		// (Map.cpp:1040-1041); map-wide fallback like the anim.
		s.broadcastDestroyObjectMapWide(mapID, guid)
	}
	// Eluna WORLD_EVENT_ON_DELETE_GAMEOBJECT (32): GameObject::Delete
	// (GameObject.cpp:924, pool else AddObjectToRemoveList at :940) and
	// DespawnOrUnsummon (GameObject.cpp:903) both queue the delete; this
	// dynamic-despawn path is their Go twin. C++ fires 32 at queue time
	// and 13 later, when remove-list processing reaches
	// GameObject::RemoveFromWorld (GameObject.cpp:244) — so 32 fires
	// first here, then 13 (previously this path fired 13 before 32).
	// Static template GOs have no Go object (same delta as ev13), and
	// the respawn-hide arm of despawnFullyLootedChestOrGoober fires
	// nothing — hiding is not deletion; its owner/spell arm routes
	// through the instance twin below and fires there.
	if removed && goObj != nil && s.Features != nil && s.Features.Scripts != nil {
		_, _ = s.Features.Scripts.TriggerServerEvent(context.Background(), scripting.ServerEventDeleteGameObject, goObj)
	}
	// Eluna GAMEOBJECT_EVENT_ON_REMOVE (event 13), fired from
	// GameObject::RemoveFromWorld (GameObject.cpp:244): (event, gameobject).
	// Only dynamic despawns have a live server-side object — static template
	// GOs are per-client update packets, so their map removal has no Go
	// counterpart. The object is the pre-delete resolve above: the lookup
	// maps no longer contain it here, so a fresh resolve would always miss
	// and the event would never fire.
	if removed && goObj != nil {
		s.triggerGameObjectEventWithObject(context.Background(), goObj, uint32((guid>>24)&0x00FFFFFF), scripting.GameObjectEventOnRemove)
	}
}

func (s *Server) setGameObjectHidden(guid uint64, hidden bool) {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	if s.hiddenGameObjects == nil {
		s.hiddenGameObjects = make(map[uint64]struct{})
	}
	if hidden {
		s.hiddenGameObjects[guid] = struct{}{}
	} else {
		delete(s.hiddenGameObjects, guid)
	}
}
