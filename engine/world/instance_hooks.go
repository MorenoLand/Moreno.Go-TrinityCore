package world

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// instanceDataObject is the instance_data argument for the Eluna
// INSTANCE_EVENT_* hooks and for Map:GetInstanceData. C++ pushes the
// ElunaInstanceAI's Lua data table (LuaEngine/LuaEngine.cpp
// PushInstanceData), one persistent table per instance; the Go table
// itself lives in the scripting runtime's registry (see
// scripting.instanceDataStoreKey), so the same script writes survive
// across hooks. This cache additionally keeps Lua object identity
// stable (C++ pushes the same table, so data == data holds) and lets
// Map:GetInstanceData return the hook argument's object. A nil server
// yields a keyed handle that still reads the registry table. The table
// persists to instance.data through Map:SaveInstanceData
// (scripting.MarshalInstanceData) and loads back on the first entry of
// a server run (fireInstanceLoad, INSTANCE_EVENT_ON_LOAD).
func (s *Server) instanceDataObject(mapID, instanceID uint32) *scripting.Object {
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	if s == nil {
		return &scripting.Object{Type: "InstanceData", Fields: map[string]any{"MapId": mapID, "InstanceId": instanceID}}
	}
	s.instanceDataMu.Lock()
	defer s.instanceDataMu.Unlock()
	if obj, ok := s.instanceDataObjects[key]; ok {
		return obj
	}
	if s.instanceDataObjects == nil {
		s.instanceDataObjects = make(map[instanceAdmissionKey]*scripting.Object)
	}
	obj := &scripting.Object{Type: "InstanceData", Fields: map[string]any{"MapId": mapID, "InstanceId": instanceID}}
	obj.Methods = map[string]scripting.ObjectMethod{
		// SetData(type, data) is the InstanceScript::SetData write bridge
		// (Instances/InstanceScript.h): C++ routes the write through the
		// instance script's SetData switch, and Go has no C++ instance
		// script — the Lua instance script is the consumer. The write
		// fires the Go-only INSTANCE_EVENT_ON_SET_DATA (8) hook with
		// (event, instance_data, map, type, data); the handler runs the
		// switch leg (e.g. Eye of Eternity DATA_VORTEX_HANDLING ->
		// VortexHandling). The write also lands in the script-data
		// store first (the creature SetData transport precedent), so
		// GetData below reads it back and a handler reading GetData
		// sees the new value; the C++ default SetData itself stores
		// nothing (ZoneScript.h:56), derived scripts keep members.
		// Nested dispatch is safe: the runtime lock is re-entrant and
		// triggerNUpdated merges nested consumption (DoAction fires
		// CreatureEventOnDoAction from a Lua call frame the same way).
		"SetData": func(ctx context.Context, args []any) ([]any, error) {
			typ, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			data, err := luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			s.setInstanceScriptData(mapID, instanceID, typ, data)
			if s.Features == nil || s.Features.Scripts == nil {
				return nil, nil
			}
			_, err = s.Features.Scripts.TriggerInstanceEvent(ctx, mapID, instanceID, scripting.InstanceEventOnSetData, obj, instanceMapObject(s, mapID, instanceID), typ, data)
			return nil, err
		},
		// GetData(type) is the ZoneScript::GetData read bridge
		// (ZoneScript.h:55): the stored value, or 0 for a type never
		// set — the C++ default. A derived script whose GetData
		// computes instead of reading a member has no override
		// route here; its Lua port stores through SetData.
		"GetData": func(_ context.Context, args []any) ([]any, error) {
			typ, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			return []any{s.instanceScriptDataValue(mapID, instanceID, typ)}, nil
		},
		// SetData64/GetData64 are the ZoneScript 64-bit pair
		// (ZoneScript.h:51-52) over the same store shape; no event
		// fires, matching the C++ default no-op write / 0 read.
		"SetData64": func(_ context.Context, args []any) ([]any, error) {
			typ, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if len(args) < 2 {
				return nil, fmt.Errorf("missing value argument")
			}
			data, err := luaUint64(args[1])
			if err != nil {
				return nil, err
			}
			s.setInstanceScriptData64(mapID, instanceID, typ, data)
			return nil, nil
		},
		"GetData64": func(_ context.Context, args []any) ([]any, error) {
			typ, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			return []any{s.instanceScriptData64Value(mapID, instanceID, typ)}, nil
		},
		// SetGuidData(dataID, guid)/GetGuidData(dataID) are the
		// ZoneScript guid pair (ZoneScript.h:48-49) over the instance
		// guid store — the arbitrary-GUID write the creature-side
		// SetGuidData(dataID) cannot express (it latches the caller's
		// own GUID; C++ starters latch the engager's, e.g.
		// boss_fathomlord_karathress.cpp SetGuidData(STARTER,
		// who->GetGUID())). GetGuidData reads 0 for an unlatched
		// type, the Go form of ObjectGuid::Empty; a zero guid write
		// clears the slot (setInstanceGuidData).
		"SetGuidData": func(_ context.Context, args []any) ([]any, error) {
			dataID, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if len(args) < 2 {
				return nil, fmt.Errorf("missing value argument")
			}
			guid, err := luaUint64(args[1])
			if err != nil {
				return nil, err
			}
			s.setInstanceGuidData(mapID, instanceID, dataID, guid)
			return nil, nil
		},
		"GetGuidData": func(_ context.Context, args []any) ([]any, error) {
			dataID, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			return []any{s.instanceGuidData(mapID, instanceID, dataID)}, nil
		},
		// StartTimedAchievement(timedType, entry) is the
		// InstanceScript::DoStartTimedAchievement bridge
		// (InstanceScript.h): C++ starts the timed criteria for
		// every player in the instance; Go starts the
		// session-side timer (achievements.go
		// startTimedAchievement, timedTypeEvent = 1) for every
		// world-ready session on this map+instance. No-op when
		// Achievement.dbc ships no matching criteria — the
		// Kologarn CRITERIA_DISARMED (21687) leg rides it.
		"StartTimedAchievement": func(ctx context.Context, args []any) ([]any, error) {
			timedType, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			entry, err := luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if s == nil {
				return nil, nil
			}
			s.sessionsMu.RLock()
			var targets []*session
			for sess := range s.sessions {
				if sess.worldReady.Load() && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
					targets = append(targets, sess)
				}
			}
			s.sessionsMu.RUnlock()
			for _, target := range targets {
				target.startTimedAchievement(timedType, entry)
			}
			return nil, nil
		},
		// StopTimedAchievement(timedType, entry) is the
		// InstanceScript::DoStopTimedAchievement bridge
		// (InstanceScript.cpp:611): C++ calls
		// AchievementMgr::RemoveTimedAchievement per player, which
		// removes the progress and the timer for every criteria
		// whose StartEvent/StartAsset match; Go resolves the same
		// (timedType, entry) pair through byTimedEvent and calls
		// removeCriteriaProgress per matched criterion, which stops
		// the timer, deletes the progress row and notifies the
		// client — the same session-side twin Start uses.
		"StopTimedAchievement": func(ctx context.Context, args []any) ([]any, error) {
			timedType, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			entry, err := luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if s == nil {
				return nil, nil
			}
			s.loadAchievementIndex()
			achievementIndex.mu.RLock()
			list, ok := achievementIndex.byTimedEvent[typeAssetKey(timedType, entry)]
			if !ok {
				achievementIndex.mu.RUnlock()
				return nil, nil
			}
			matched := make([]achievementCriteriaEntry, len(list))
			copy(matched, list)
			achievementIndex.mu.RUnlock()
			s.sessionsMu.RLock()
			var targets []*session
			for sess := range s.sessions {
				if sess.worldReady.Load() && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
					targets = append(targets, sess)
				}
			}
			s.sessionsMu.RUnlock()
			for _, target := range targets {
				for _, criterion := range matched {
					target.removeCriteriaProgress(criterion.ID)
				}
			}
			return nil, nil
		},
	}
	s.instanceDataObjects[key] = obj
	return obj
}

// instanceScriptDataValue / setInstanceScriptData and the 64-bit pair
// back the InstanceData GetData/SetData and GetData64/SetData64
// bridges above: per-(map, instance) type->value stores, absent types
// reading 0 (ZoneScript.h:51-56 defaults). Cleared with the map object
// in instance_reset.go alongside the guid store.
func (s *Server) instanceScriptDataValue(mapID, instanceID, typ uint32) uint32 {
	if s == nil {
		return 0
	}
	s.instanceScriptDataMu.RLock()
	defer s.instanceScriptDataMu.RUnlock()
	return s.instanceScriptData[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}][typ]
}

func (s *Server) setInstanceScriptData(mapID, instanceID, typ, data uint32) {
	if s == nil {
		return
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	s.instanceScriptDataMu.Lock()
	defer s.instanceScriptDataMu.Unlock()
	if s.instanceScriptData == nil {
		s.instanceScriptData = make(map[instanceAdmissionKey]map[uint32]uint32)
	}
	if s.instanceScriptData[key] == nil {
		s.instanceScriptData[key] = make(map[uint32]uint32)
	}
	s.instanceScriptData[key][typ] = data
}

func (s *Server) instanceScriptData64Value(mapID, instanceID, typ uint32) uint64 {
	if s == nil {
		return 0
	}
	s.instanceScriptDataMu.RLock()
	defer s.instanceScriptDataMu.RUnlock()
	return s.instanceScriptData64[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}][typ]
}

func (s *Server) setInstanceScriptData64(mapID, instanceID, typ uint32, data uint64) {
	if s == nil {
		return
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	s.instanceScriptDataMu.Lock()
	defer s.instanceScriptDataMu.Unlock()
	if s.instanceScriptData64 == nil {
		s.instanceScriptData64 = make(map[instanceAdmissionKey]map[uint32]uint64)
	}
	if s.instanceScriptData64[key] == nil {
		s.instanceScriptData64[key] = make(map[uint32]uint64)
	}
	s.instanceScriptData64[key][typ] = data
}

// instanceDataForMap is the MapLive.InstanceData gate behind
// Map:GetInstanceData (MapMethods.h): C++ returns the ElunaInstanceAI
// table only when the map carries the shim, which Eluna installs only
// for maps with INSTANCE_EVENT bindings (LuaEngine.cpp:1238-1255), and
// nil for non-instance maps (ToInstanceMap fails) and for C++-scripted
// instances. Go mirrors both gates: instanceID 0 reads nil, and a map
// with no map-level or instance-level binding for any instance event
// (1-10, including the Go-only OnSetData/OnUnitDeath/OnPlayerLeave)
// reads nil.
func (s *Server) instanceDataForMap(mapID, instanceID uint32) *scripting.Object {
	if s == nil || instanceID == 0 || s.Features == nil || s.Features.Scripts == nil {
		return nil
	}
	scripts := s.Features.Scripts
	mapKind := "map:" + strconv.FormatUint(uint64(mapID), 10)
	instKind := "instance:" + strconv.FormatUint(uint64(instanceID), 10)
	for event := scripting.InstanceEventOnInitialize; event <= scripting.InstanceEventOnPlayerLeave; event++ {
		if scripts.HasHook(mapKind, event) || scripts.HasHook(instKind, event) {
			return s.instanceDataObject(mapID, instanceID)
		}
	}
	return nil
}

// mapLive builds the live MapLive behind Lua Map objects (MapMethods.h):
// the DBC-backed snapshot from the wotlk store, the per-instance spawn
// mode from the instance table (the creature IsHeroic read, same row),
// the map-instance player roster (the luaPlayers pattern: worldReady
// sessions enumerated under sessionsMu, player objects built under it),
// and the zone weather writer. The world side supplies all four so the
// scripting package keeps its data-source decoupling (GuildLive/GroupLive
// pattern). A nil server yields a snapshot-only live object.
func (s *Server) mapLive(mapID, instanceID uint32) scripting.MapLive {
	live := scripting.MapLive{Load: func() (scripting.MapSnapshot, bool) {
		if s == nil || s.Data == nil {
			return scripting.MapSnapshot{}, false
		}
		entry, found, err := s.Data.Map(mapID)
		if err != nil || !found {
			return scripting.MapSnapshot{}, false
		}
		return scripting.MapSnapshot{
			Name:           entry.MapName,
			IsDungeon:      entry.IsDungeon(),
			IsRaid:         entry.IsRaid(),
			IsArena:        entry.IsBattleArena(),
			IsBattleground: entry.IsBattleground(),
		}, true
	}}
	if s == nil {
		return live
	}
	live.InstanceData = func() *scripting.Object {
		return s.instanceDataForMap(mapID, instanceID)
	}
	live.SaveInstanceData = func(ctx context.Context) error {
		return s.saveInstanceData(ctx, mapID, instanceID)
	}
	live.Difficulty = func(ctx context.Context) (int64, bool) {
		if instanceID == 0 {
			return 0, false
		}
		// Battleground/arena copies carry the bracket Difficulty as
		// spawn mode (MapInstanced::CreateBattleground,
		// MapInstanced.cpp:255-262) and have no instance row.
		if s.Data != nil {
			if entry, found, err := s.Data.Map(mapID); err == nil && found && (entry.IsBattleground() || entry.IsBattleArena()) {
				return int64(s.bgSpawnModeFor(mapID, instanceID)), true
			}
		}
		if s.CharactersStore == nil || s.CharactersStore.DB == nil {
			return 0, false
		}
		var difficulty int64
		if err := s.CharactersStore.DB.QueryRowContext(ctx,
			"SELECT difficulty FROM instance WHERE id = ?", instanceID).Scan(&difficulty); err != nil {
			return 0, false
		}
		return difficulty, true
	}
	live.Players = func() []scripting.MapPlayerLive {
		var sessions []*session
		s.sessionsMu.RLock()
		for sess := range s.sessions {
			if sess == nil || !sess.worldReady.Load() || sess.player == nil {
				continue
			}
			if sess.player.Map != mapID || sess.player.InstanceID != instanceID {
				continue
			}
			sessions = append(sessions, sess)
		}
		s.sessionsMu.RUnlock()
		limitBots := s.npcBotLimitBots(mapID)
		var out []scripting.MapPlayerLive
		for _, sess := range sessions {
			player := sess.luaPlayer()
			if player == nil {
				continue
			}
			entry := scripting.MapPlayerLive{
				Player: player,
				IsGM:   sess.player.ExtraFlags&playerExtraGMOn != 0,
				Team:   teamForRace(sess.player.Race),
			}
			if limitBots && !entry.IsGM {
				entry.BotCount = uint32(s.runtimeNpcBotCountForSession(sess))
			}
			out = append(out, entry)
		}
		return out
	}
	live.SetWeather = func(ctx context.Context, zone, wtype uint32, grade float32) {
		// MapMethods.h SetWeather runs GetOrGenerateZoneDefaultWeather
		// first (ungated): the object is generated whenever a
		// game_weather row exists, then SetWeather applies.
		if s.getOrGenerateZoneWeather(ctx, zone) != nil {
			s.setZoneWeather(ctx, zone, weatherType(wtype), grade)
		}
	}
	live.SetZoneMusic = func(ctx context.Context, zone, music uint32) {
		s.setZoneMusic(zone, music)
	}
	live.SetZoneWeatherOverride = func(ctx context.Context, zone, state uint32, grade float32) {
		s.setZoneWeatherOverride(zone, state, grade)
	}
	live.SetZoneLightOverride = func(ctx context.Context, zone, area, override, transition uint32) {
		s.setZoneLightOverride(zone, area, override, transition)
	}
	live.WorldObject = func(ctx context.Context, guid uint64) *scripting.Object {
		return s.mapWorldObject(ctx, mapID, instanceID, guid)
	}
	live.GameObjectByLowGuid = func(ctx context.Context, low uint32) *scripting.Object {
		return s.mapLuaGameObjectByLowGuid(ctx, mapID, instanceID, low)
	}
	// AreaID is Map::GetAreaId (Map.cpp:2595) via the same
	// zoneAndAreaID ladder the creature/GO GetAreaId legs use:
	// WMO area, else grid area, else the map entry's AreaTableID.
	live.AreaID = func(x, y, z float32) uint32 {
		_, areaID := s.zoneAndAreaID(mapID, x, y, z, 0)
		return areaID
	}
	// Height is Map::GetHeight for the Eluna call shape (MapMethods.h
	// x, y, phasemask = 1; z = MAX_HEIGHT): the static-vmap and
	// dynamic-floor rays from 100000 down 50 hit nothing, so the
	// Eluna shape is exactly the .map grid height
	// (Server.mapGridHeight); a missing or unreadable tile reads
	// invalid, and the scripting method turns that into nil.
	live.Height = func(x, y float32) (float32, bool) {
		return s.mapGridHeight(mapID, x, y)
	}
	return live
}

// mapWorldObject is the MapMethods.h GetWorldObject dispatch
// (ObjectGuid.h HighGuid values): player 0x0000 via the map-scoped
// session roster (C++ eObjectAccessor::GetPlayer(map, guid), not the
// global lookup), unit 0xF130 and vehicle 0xF150 via the live creature
// motion (C++ map->GetCreature; Go creature objects are motion-backed,
// so unspawned DB rows read nil like session luaCreature), pet 0xF140
// via the same motion map (pet motions live there), gameobject 0xF110
// via the map-scoped GO resolver below, corpse 0xF101 via the owner's
// session corpse row on this map instance (bones excluded, matching
// the loadCorpseObject model; offline owners read nil — Go has no
// session-free corpse object). Transport 0xF120 and MO-transport
// 0x1FC0 read nil: Go mints no 0xF120 GUIDs and transport spawns
// carry only wire GUIDs with no scripting object surface. Dynamic
// object 0xF100 reads nil: dynamic spells have no scripting object.
// Any other high part reads nil, the C++ default arm.
func (s *Server) mapWorldObject(ctx context.Context, mapID, instanceID uint32, guid uint64) *scripting.Object {
	if s == nil || guid == 0 {
		return nil
	}
	switch uint16(guid >> 48) {
	case 0x0000:
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil &&
			sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			return sess.luaPlayer()
		}
		return nil
	case 0xF130, 0xF150, 0xF140:
		if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			return s.luaMotionCreature(motion)
		}
		return nil
	case 0xF110:
		return s.mapLuaGameObject(ctx, mapID, instanceID, guid)
	case 0xF101:
		// The wire GUID's low 32 bits are the map-assigned sequence
		// value (Player.cpp:4822), not the owner: resolve the owner
		// through the corpse registry before reading the session row.
		ownerGUID, ok := s.corpseOwnerLow(mapID, instanceID, uint32(guid&0xFFFFFFFF))
		if !ok {
			return nil
		}
		sess := s.findSessionByGUID(ownerGUID)
		if sess == nil {
			return nil
		}
		corpse, ok := sess.loadCorpseObject(ctx)
		if !ok || corpse.MapID != mapID || corpse.InstanceID != instanceID {
			return nil
		}
		return sess.luaCorpseObject(corpse)
	default:
		return nil
	}
}

// mapLuaGameObject is the map-scoped twin of serverLuaGameObject:
// dynamic/instance spawns on this map instance resolve from the object
// registry, static template GOs from the gameobject row; a spawn on
// another map, or one hidden in this instance, reads nil.
func (s *Server) mapLuaGameObject(ctx context.Context, mapID, instanceID uint32, guid uint64) *scripting.Object {
	if s == nil || uint16(guid>>48) != 0xF110 {
		return nil
	}
	low := uint32(guid & 0x00FFFFFF)
	entry := uint32((guid >> 24) & 0x00FFFFFF)
	var state luaGameObjectState
	var ok bool
	s.objectsMu.RLock()
	if dyn, found := s.dynamicGameObjects[guid]; found && dyn != nil &&
		dyn.Map == mapID && dyn.InstanceID == instanceID {
		state = luaGameObjectState{GUID: dyn.GUID, LowGUID: dyn.LowGUID, Entry: dyn.Entry, DisplayID: dyn.DisplayID, Map: dyn.Map, InstanceID: dyn.InstanceID, X: dyn.X, Y: dyn.Y, Z: dyn.Z, Orientation: dyn.Orientation, GoState: uint32(dyn.State), LootState: 1, Type: uint32(dyn.Type), OwnerGUID: dyn.OwnerGUID, PhaseMask: dyn.PhaseMask}
		ok = true
	}
	if !ok {
		if states, found := s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]; found {
			if dyn := states[guid]; dyn != nil {
				state = luaGameObjectState{GUID: dyn.GUID, LowGUID: dyn.LowGUID, Entry: dyn.Entry, DisplayID: dyn.DisplayID, Map: dyn.Map, InstanceID: dyn.InstanceID, X: dyn.X, Y: dyn.Y, Z: dyn.Z, Orientation: dyn.Orientation, GoState: uint32(dyn.State), LootState: 1, Type: uint32(dyn.Type), OwnerGUID: dyn.OwnerGUID, PhaseMask: dyn.PhaseMask}
				ok = true
			}
		}
	}
	s.objectsMu.RUnlock()
	if !ok {
		var loaded bool
		state, loaded = s.loadLuaGameObject(ctx, low, entry)
		if !loaded || state.Map != mapID {
			return nil
		}
		state.InstanceID = instanceID
		ok = true
	}
	if s.isGameObjectHiddenInInstance(state.Map, state.InstanceID, state.GUID) {
		return nil
	}
	return s.luaGameObjectObject(state)
}

// mapLuaGameObjectByLowGuid is the low-GUID twin of mapLuaGameObject:
// Lua numbers cannot carry a packed 64-bit GO GUID (the GetGUIDLow
// convention — the same reason GetCreatureByGUID masks to the low 24
// bits), so the caller passes the DB counter half and the resolver
// rebuilds the packed GUID. Live states in this map instance win (a
// materialized state carries the entry); otherwise the gameobject row
// supplies the entry and mapLuaGameObject's static fallback loads it.
// Nil when no row exists, the row sits on another map, or the GO is
// hidden in this instance. Built for the Utgarde forge machine
// (instance_utgarde_keep.cpp:141-167): the three anvils, bellows and
// fires are static template spawns with no OnGameObjectCreate latch,
// so the SetData consumer resolves them by low GUID.
func (s *Server) mapLuaGameObjectByLowGuid(ctx context.Context, mapID, instanceID uint32, low uint32) *scripting.Object {
	if s == nil || low == 0 {
		return nil
	}
	for _, state := range s.gameObjectStatesInInstance(mapID, instanceID) {
		if state.LowGUID == low {
			return s.mapLuaGameObject(ctx, mapID, instanceID, state.GUID)
		}
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	var entry uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM gameobject WHERE guid = ?", low).Scan(&entry); err != nil {
		return nil
	}
	return s.mapLuaGameObject(ctx, mapID, instanceID, gameObjectGUID(low, entry))
}

// instanceMapObject builds the map argument for the Eluna
// INSTANCE_EVENT_* hooks, the Go model of Eluna::InstanceHooks'
// Push(instance): the Map object carrying the map and instance IDs plus
// the live Map surface (scripting.NewMapObject).
func instanceMapObject(srv *Server, mapID, instanceID uint32) *scripting.Object {
	if srv == nil {
		return scripting.NewMapObject(mapID, instanceID, scripting.MapLive{})
	}
	return scripting.NewMapObject(mapID, instanceID, srv.mapLive(mapID, instanceID))
}

// isInstanceScriptMap reports whether the map can carry Eluna instance
// hooks. C++ installs the ElunaInstanceAI shim only on instanceable maps
// (Eluna::GetInstanceData, consulted from InstanceMap::SetInstanceData), so
// the hooks never fire for continents or battleground maps.
func (s *Server) isInstanceScriptMap(mapID uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	entry, found, err := s.Data.Map(mapID)
	return err == nil && found && entry.IsDungeon()
}

// saveInstanceData is InstanceScript::SaveToDB (Instances/
// InstanceScript.cpp:60-71) for the Lua data table half: marshal the
// registry table (Go JSON+base64 format, scripting.MarshalInstanceData)
// plus the live boss states (WriteSaveDataBossStates writes the raw
// states; normalization happens on load, never here) and write it via
// CHAR_UPD_INSTANCE_DATA, preserving the completedEncounters mask the
// encounter-credit path owns. A missing instance row is a silent no-op
// (C++'s UPDATE affects zero rows); non-instance maps never reach it
// (no shim exists outside dungeons and raids, matching Eluna's
// instance-only install).
func (s *Server) saveInstanceData(ctx context.Context, mapID, instanceID uint32) error {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || instanceID == 0 || !s.isInstanceScriptMap(mapID) {
		return nil
	}
	encoded, err := s.Features.Scripts.MarshalInstanceData(mapID, instanceID, s.instanceBossStatesSnapshot(mapID, instanceID))
	if err != nil {
		return err
	}
	var mask int64
	if err := s.CharactersStore.DB.QueryRowContext(ctx, "SELECT completedEncounters FROM instance WHERE id = ?", instanceID).Scan(&mask); err != nil {
		return nil
	}
	_, err = s.CharactersStore.ExecStatement(ctx, "CHAR_UPD_INSTANCE_DATA", uint32(mask), encoded, instanceID)
	return err
}

// fireInstanceLoad dispatches Eluna INSTANCE_EVENT_ON_LOAD (2) for the
// saved-data arm of InstanceMap::CreateInstanceData (Map.cpp:4010-4066):
// (event, instance_data, map). C++ calls i_data->Load(data) only when
// loading an existing save with a non-empty blob; a fresh instance
// (load=false) takes Create() and an empty blob takes neither, so
// Eluna's table does not exist until the first InstanceMap::Update,
// where ElunaInstanceAI::Update Reload()s it and ON_LOAD fires after
// ON_PLAYER_ENTER. Go mirrors that split: a non-empty blob decodes
// (boss states normalized + applied first, ReadSaveDataBossStates)
// and ON_LOAD fires here, before ON_PLAYER_ENTER (4); no blob defers
// ON_LOAD to the first updateInstanceScriptTicks pass via
// instanceLoadPending. Go has no InstanceMap object lifecycle, so the
// load runs once per (map, instance) per server run, at the first
// player entry after the instance row is known to exist
// (persist/ensure run before both entry sites). A blob the Go format
// cannot decode (including any C++-produced mar_encode blob) logs and
// loads an empty table, mirroring C++'s decode-failure arm; the
// once-gate is already set, so a later entry does not retry it.
// Returns mirror the C++ call, which discards them (CallAllFunctions).
func (s *session) fireInstanceLoad(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	if s.player.InstanceID == 0 || !s.server.isInstanceScriptMap(s.player.Map) {
		return
	}
	s.server.instanceAdmissionMu.Lock()
	if s.server.instanceLoaded == nil {
		s.server.instanceLoaded = make(map[instanceAdmissionKey]struct{})
	}
	key := instanceAdmissionKey{MapID: s.player.Map, InstanceID: s.player.InstanceID}
	if _, loaded := s.server.instanceLoaded[key]; loaded {
		s.server.instanceAdmissionMu.Unlock()
		return
	}
	s.server.instanceLoaded[key] = struct{}{}
	s.server.instanceAdmissionMu.Unlock()
	loadedBlob := false
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var data string
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT data FROM instance WHERE id = ?", s.player.InstanceID).Scan(&data); err == nil && data != "" {
			loadedBlob = true
			if bossStates, err := s.server.Features.Scripts.UnmarshalInstanceData(s.player.Map, s.player.InstanceID, data); err != nil {
				s.debug("lua instance data load failed", "map", s.player.Map, "instance", s.player.InstanceID, "error", err)
			} else {
				// Boss states load before ON_LOAD fires, with the C++
				// normalization (IN_PROGRESS/FAIL/SPECIAL to NOT_STARTED,
				// TO_BE_DECIDED skipped) and one spawn-group pass —
				// InstanceScript::ReadSaveDataBossStates, called from
				// InstanceScript::Load ahead of ElunaInstanceAI::Load.
				s.server.loadInstanceBossStates(ctx, s.player.Map, s.player.InstanceID, bossStates)
			}
		}
	}
	if !loadedBlob {
		s.server.instanceAdmissionMu.Lock()
		if s.server.instanceLoadPending == nil {
			s.server.instanceLoadPending = make(map[instanceAdmissionKey]struct{})
		}
		s.server.instanceLoadPending[key] = struct{}{}
		s.server.instanceAdmissionMu.Unlock()
		return
	}
	if _, err := s.server.Features.Scripts.TriggerInstanceEvent(ctx, s.player.Map, s.player.InstanceID, scripting.InstanceEventOnLoad, s.server.instanceDataObject(s.player.Map, s.player.InstanceID), instanceMapObject(s.server, s.player.Map, s.player.InstanceID)); err != nil {
		s.debug("lua instance load event failed", "map", s.player.Map, "instance", s.player.InstanceID, "error", err)
	}
}

// fireInstancePlayerLeave dispatches the Go-only
// INSTANCE_EVENT_ON_PLAYER_LEAVE (10), the InstanceScript::
// OnPlayerLeave arm of InstanceMap::RemovePlayerFromMap
// (Map.cpp:3992-4008): i_data->OnPlayerLeave runs before the base
// Map::RemovePlayerFromMap head, so this fires ahead of
// triggerMapLeaveEvent in removePlayerFromMapNotify. Signature
// mirrors ON_PLAYER_ENTER: (event, instance_data, map, player).
func (s *session) fireInstancePlayerLeave(ctx context.Context, mapID, instanceID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	if instanceID == 0 || !s.server.isInstanceScriptMap(mapID) {
		return
	}
	if _, err := s.server.Features.Scripts.TriggerInstanceEvent(ctx, mapID, instanceID, scripting.InstanceEventOnPlayerLeave, s.server.instanceDataObject(mapID, instanceID), instanceMapObject(s.server, mapID, instanceID), s.luaPlayer()); err != nil {
		s.debug("lua instance player-leave event failed", "map", mapID, "instance", instanceID, "error", err)
	}
}

// fireInstancePlayerEnter dispatches Eluna INSTANCE_EVENT_ON_PLAYER_ENTER
// (4), fired from InstanceMap::AddPlayerToMap (Maps/Map.cpp:3979) once the
// player is on the instance map: (event, instance_data, map, player).
// Returns mirror the C++ call, which discards them (CallAllFunctions).
func (s *session) fireInstancePlayerEnter(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	if s.player.InstanceID == 0 || !s.server.isInstanceScriptMap(s.player.Map) {
		return
	}
	if _, err := s.server.Features.Scripts.TriggerInstanceEvent(ctx, s.player.Map, s.player.InstanceID, scripting.InstanceEventOnPlayerEnter, s.server.instanceDataObject(s.player.Map, s.player.InstanceID), instanceMapObject(s.server, s.player.Map, s.player.InstanceID), s.luaPlayer()); err != nil {
		s.debug("lua instance player-enter event failed", "map", s.player.Map, "instance", s.player.InstanceID, "error", err)
	}
}

// triggerInstanceGameObjectCreate dispatches Eluna
// INSTANCE_EVENT_ON_GAMEOBJECT_CREATE (6), fired from
// GameObject::AddToWorld (GameObject.cpp:213) via the instance's zone
// script: (event, instance_data, map, go). Only dynamic/instance spawns
// have a live server-side object — static template GOs are per-client
// update packets, so their AddToWorld has no Go counterpart (the same
// documented delta as the GAMEOBJECT_EVENT_ON_ADD_TO_WORLD bridge).
// Returns mirror the C++ call, which discards them (CallAllFunctions).
func (s *Server) triggerInstanceGameObjectCreate(dyn *dynamicGameObjectState) {
	if s == nil || dyn == nil || dyn.InstanceID == 0 || !s.isInstanceScriptMap(dyn.Map) || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	goObj := s.serverLuaGameObject(context.Background(), dyn.GUID)
	if goObj == nil {
		return
	}
	if _, err := s.Features.Scripts.TriggerInstanceEvent(context.Background(), dyn.Map, dyn.InstanceID, scripting.InstanceEventOnGameObjectCreate, s.instanceDataObject(dyn.Map, dyn.InstanceID), instanceMapObject(s, dyn.Map, dyn.InstanceID), goObj); err != nil {
		s.debug("lua instance gameobject-create event failed", "map", dyn.Map, "instance", dyn.InstanceID, "error", err)
	}
}

// triggerInstanceUnitDeath dispatches the Go-only
// INSTANCE_EVENT_ON_UNIT_DEATH (9), fired from Unit::setDeathState
// (Unit.cpp:8956): zoneScript->OnUnitDeath(this) runs inside the
// JUST_DIED arm, ahead of the JustDied hooks (Unit::Kill :11320
// setDeathState, :11324+ hooks) — so both kill-funnel arms fire it
// from their setDeathState leg (clearCreatureDeathState on the
// no-owner path, the inline legs in onCreatureKilled on the owner
// path), before any CREATURE_EVENT_ON_DIED handler runs. Signature
// mirrors ON_CREATURE_CREATE: (event, instance_data, map, unit).
// Only instance-map creature deaths reach here; the gate is the
// triggerInstanceCreatureCreate one. Returns mirror the C++ call,
// which discards them (ZoneScript::OnUnitDeath returns void).
func (s *Server) triggerInstanceUnitDeath(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil || motion.InstanceID == 0 || !s.isInstanceScriptMap(motion.Map) || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	unit := s.luaMotionCreature(motion)
	if unit == nil {
		return
	}
	if _, err := s.Features.Scripts.TriggerInstanceEvent(ctx, motion.Map, motion.InstanceID, scripting.InstanceEventOnUnitDeath, s.instanceDataObject(motion.Map, motion.InstanceID), instanceMapObject(s, motion.Map, motion.InstanceID), unit); err != nil {
		s.debug("lua instance unit-death event failed", "map", motion.Map, "instance", motion.InstanceID, "error", err)
	}
}

// triggerInstanceUnitDeathPlayer is the player-death twin of
// triggerInstanceUnitDeath: the same Go-only INSTANCE_EVENT_ON_UNIT_DEATH
// (9) with the dead player as unit (Unit::setDeathState, Unit.cpp:8956,
// fires for player deaths too — instance scripts read unit->GetTypeId()
// == TYPEID_PLAYER, e.g. instance_ulduar.cpp:528-540). Fired from
// session.killPlayer at its setDeathState leg and from
// completeSpiritOfRedemptionDeath at the deferred setDeathState, the two
// JUST_DIED arms — never both for one death (the spirit form defers the
// whole cascade). Only instance-map player deaths reach here; the gate
// is the triggerInstanceCreatureCreate one.
func (s *Server) triggerInstanceUnitDeathPlayer(ctx context.Context, sess *session) {
	if s == nil || sess == nil || sess.player == nil || sess.player.InstanceID == 0 || !s.isInstanceScriptMap(sess.player.Map) || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	unit := sess.luaPlayer()
	if unit == nil {
		return
	}
	if _, err := s.Features.Scripts.TriggerInstanceEvent(ctx, sess.player.Map, sess.player.InstanceID, scripting.InstanceEventOnUnitDeath, s.instanceDataObject(sess.player.Map, sess.player.InstanceID), instanceMapObject(s, sess.player.Map, sess.player.InstanceID), unit); err != nil {
		s.debug("lua instance unit-death event failed", "map", sess.player.Map, "instance", sess.player.InstanceID, "error", err)
	}
}

// triggerInstanceCreatureCreate dispatches Eluna INSTANCE_EVENT_ON_CREATURE_CREATE
// (5), fired from Creature::AddToWorld (Creature.cpp:301) via the instance's zone
// script: (event, instance_data, map, creature). Only dynamically-materialized
// motions pass through the Go motion funnel (motionFor) — static template spawns
// are per-client update packets with no server-side AddToWorld, the same
// documented delta as the INSTANCE_EVENT_ON_GAMEOBJECT_CREATE bridge.
// Direct-constructed motions (temp summons, boss minions, totems, pets) bypass
// the funnel and don't fire; documented delta. Returns mirror the C++ call,
// which discards them (CallAllFunctions).
func (s *Server) triggerInstanceCreatureCreate(motion *creatureMotion) {
	if s == nil || motion == nil || motion.InstanceID == 0 || !s.isInstanceScriptMap(motion.Map) || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	creature := s.luaMotionCreature(motion)
	if creature == nil {
		return
	}
	if _, err := s.Features.Scripts.TriggerInstanceEvent(context.Background(), motion.Map, motion.InstanceID, scripting.InstanceEventOnCreatureCreate, s.instanceDataObject(motion.Map, motion.InstanceID), instanceMapObject(s, motion.Map, motion.InstanceID), creature); err != nil {
		s.debug("lua instance creature-create event failed", "map", motion.Map, "instance", motion.InstanceID, "error", err)
	}
}

// instanceEncounterHooked reports whether any Eluna
// INSTANCE_EVENT_ON_CHECK_ENCOUNTER_IN_PROGRESS (7) handler returns true,
// mirroring ElunaInstanceAI::IsEncounterInProgress
// (LuaEngine/ElunaInstanceAI.h), which returns CallAllFunctionsBool(...):
// true when any handler returns boolean true, false by default
// (LuaEngine/HookHelpers.h). C++ consults it in InstanceMap::CanEnter
// (Maps/Map.cpp:3852) to reject entry while an encounter is in progress.
// Go ORs it with the native instanceEncounters tracking — the C++ shim
// replaces the native check outright, but Go's native boss-pull tracking
// is a separately bridged system, so the hook augments rather than
// replaces it. Documented delta.
func (s *session) instanceEncounterHooked(ctx context.Context, mapID, instanceID uint32) bool {
	if s == nil || s.server == nil || instanceID == 0 || !s.server.isInstanceScriptMap(mapID) || s.server.Features == nil || s.server.Features.Scripts == nil {
		return false
	}
	values, err := s.server.Features.Scripts.TriggerInstanceEvent(ctx, mapID, instanceID, scripting.InstanceEventOnCheckEncounterProgress, s.server.instanceDataObject(mapID, instanceID), instanceMapObject(s.server, mapID, instanceID))
	if err != nil {
		s.debug("lua instance encounter check failed", "map", mapID, "instance", instanceID, "error", err)
	}
	for _, value := range values {
		if inProgress, ok := value.(bool); ok && inProgress {
			return true
		}
	}
	return false
}

// updateInstanceScriptTicks dispatches Eluna INSTANCE_EVENT_ON_UPDATE (3) per
// instance map carrying registered handlers, fired from
// ElunaInstanceAI::Update (LuaEngine/ElunaInstanceAI.h:118-130) on every
// Map::Update: (event, instance_data, map, diff). C++ installs the
// ElunaInstanceAI shim (and thus runs the update hook) only on maps that have
// bindings (Eluna::GetInstanceData, LuaEngine.cpp:1238-1255), so Go pre-checks
// Runtime.HasHook on both the map and instance binding keys — the Go model of
// START_HOOK's HasBindingsFor gate. Fires only for instance maps with players;
// a player-less Go instance has no materialized map update at all. diff is the
// world-tick delta in ms (C++ uint32 diff). Returns mirror the C++ call, which
// discards them (CallAllFunctions).
func (s *Server) updateInstanceScriptTicks(ctx context.Context, diff time.Duration) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	scripts := s.Features.Scripts
	type instanceKey struct {
		mapID      uint32
		instanceID uint32
	}
	seen := map[instanceKey]struct{}{}
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		// worldReady only: a player in the worldport ack window is
		// not yet added to the map (AddPlayerToMap), so their
		// presence does not arm the instance tick.
		if sess == nil || sess.player == nil || sess.player.InstanceID == 0 || !sess.worldReady.Load() {
			continue
		}
		seen[instanceKey{sess.player.Map, sess.player.InstanceID}] = struct{}{}
	}
	s.sessionsMu.RUnlock()
	for k := range seen {
		if !s.isInstanceScriptMap(k.mapID) {
			continue
		}
		// Deferred ON_LOAD (fresh/empty-data CreateInstanceData):
		// ElunaInstanceAI::Update Reload()s the missing table and
		// fires ON_LOAD before OnUpdateInstance.
		key := instanceAdmissionKey{MapID: k.mapID, InstanceID: k.instanceID}
		s.instanceAdmissionMu.Lock()
		_, loadPending := s.instanceLoadPending[key]
		if loadPending {
			delete(s.instanceLoadPending, key)
		}
		s.instanceAdmissionMu.Unlock()
		if loadPending {
			if _, err := scripts.TriggerInstanceEvent(ctx, k.mapID, k.instanceID, scripting.InstanceEventOnLoad, s.instanceDataObject(k.mapID, k.instanceID), instanceMapObject(s, k.mapID, k.instanceID)); err != nil {
				s.debug("lua instance load event failed", "map", k.mapID, "instance", k.instanceID, "error", err)
			}
		}
		mapKind := "map:" + strconv.FormatUint(uint64(k.mapID), 10)
		instKind := "instance:" + strconv.FormatUint(uint64(k.instanceID), 10)
		if !scripts.HasHook(mapKind, scripting.InstanceEventOnUpdate) && !scripts.HasHook(instKind, scripting.InstanceEventOnUpdate) {
			continue
		}
		if _, err := scripts.TriggerInstanceEvent(ctx, k.mapID, k.instanceID, scripting.InstanceEventOnUpdate, s.instanceDataObject(k.mapID, k.instanceID), instanceMapObject(s, k.mapID, k.instanceID), uint32(diff.Milliseconds())); err != nil {
			s.debug("lua instance update event failed", "map", k.mapID, "instance", k.instanceID, "error", err)
		}
	}
}
