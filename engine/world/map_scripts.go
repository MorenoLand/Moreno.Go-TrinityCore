package world

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// DB script scheduling: Map::ScriptsStart / ScriptCommandStart and the
// _GetScript* / _ScriptProcessDoor / _FindGameObject helpers
// (Maps/MapScripts.cpp:35-310). Go has no Map object, so the per-map
// m_scriptSchedule multimap (Map.h:761-762) and i_scriptLock (:756) live
// on Server keyed by (map, instance) — the same keying as the GO state
// store — and the MapManager scheduled-scripts counter (MapManager.h:
// 137-140,168) is a Server field guarded by the same mutex.
//
// The script tables (event_scripts / spell_scripts / waypoint_scripts)
// are read at the first ScriptsStart of an id and kept, like the C++
// ObjectMgr::LoadScripts in-memory ScriptMapMap (ObjectMgr.cpp:5352):
// the column layout is identical (id, delay, command, datalong,
// datalong2, dataint, x, y, z, o, plus spell_scripts.effIndex packed
// into the id high byte, ObjectMgr.cpp:5393-5405). LoadScripts' row
// validation (talk type/text, emote, teleport map/coords, quest flag,
// ...) is ObjectMgr census territory and is not replicated here; a row
// C++ would drop at load is queued here and fails in ScriptsProcess the
// same way an unvalidated row would there.
//
// Command execution is Map::ScriptsProcess (MapScripts.cpp:313-941):
// the due-scan, source/target GUID resolution, and commands TALK
// through TELEPORT_TO (:313-528) are implemented below; the remaining
// commands (:529-941) live in map_script_commands.go. Unknown commands
// take the C++ default arm (log + erase).
// The IsScriptScheduled reload guard (ObjectMgr.cpp:5365-5366) is
// wired in commands_reload.go against the same count. Wired
// ScriptsStart callers so far: goober and camera
// gameobject use (GameObject.cpp:1653-1656,1711-1715). Remaining C++
// callers (transport node events Transport.cpp:753, flight-path
// FlightPathMovementGenerator.cpp:263,
// chest use SpellEffects.cpp:1930) are still unwired; waypoint nodes
// (creature_waypoint.go) and spell effects (spell_scripts.go) are wired.

// ScriptsType (ObjectMgr.h:196-204).
type scriptsType uint32

const (
	scriptsSpell    scriptsType = 1 // SCRIPTS_SPELL
	scriptsEvent    scriptsType = 2 // SCRIPTS_EVENT
	scriptsWaypoint scriptsType = 3 // SCRIPTS_WAYPOINT
)

func (t scriptsType) tableName() string {
	// GetScriptsTableNameByType (ObjectMgr.cpp:63-74).
	switch t {
	case scriptsSpell:
		return "spell_scripts"
	case scriptsEvent:
		return "event_scripts"
	case scriptsWaypoint:
		return "waypoint_scripts"
	}
	return ""
}

// ScriptCommands (ObjectMgr.h:103-142). 19 and 23-29 are unassigned in
// C++ and stay unassigned here.
const (
	scriptCommandTalk               uint32 = 0
	scriptCommandEmote              uint32 = 1
	scriptCommandFieldSet           uint32 = 2
	scriptCommandMoveTo             uint32 = 3
	scriptCommandFlagSet            uint32 = 4
	scriptCommandFlagRemove         uint32 = 5
	scriptCommandTeleportTo         uint32 = 6
	scriptCommandQuestExplored      uint32 = 7
	scriptCommandKillCredit         uint32 = 8
	scriptCommandRespawnGameobject  uint32 = 9
	scriptCommandTempSummonCreature uint32 = 10
	scriptCommandOpenDoor           uint32 = 11
	scriptCommandCloseDoor          uint32 = 12
	scriptCommandActivateObject     uint32 = 13
	scriptCommandRemoveAura         uint32 = 14
	scriptCommandCastSpell          uint32 = 15
	scriptCommandPlaySound          uint32 = 16
	scriptCommandCreateItem         uint32 = 17
	scriptCommandDespawnSelf        uint32 = 18
	scriptCommandLoadPath           uint32 = 20
	scriptCommandCallscriptToUnit   uint32 = 21
	scriptCommandKill               uint32 = 22
	scriptCommandOrientation        uint32 = 30
	scriptCommandEquip              uint32 = 31
	scriptCommandModel              uint32 = 32
	scriptCommandCloseGossip        uint32 = 33
	scriptCommandPlayMovie          uint32 = 34
	scriptCommandMovement           uint32 = 35
	scriptCommandPlayAnimkit        uint32 = 36
)

var scriptCommandNames = map[uint32]string{
	scriptCommandTalk:               "SCRIPT_COMMAND_TALK",
	scriptCommandEmote:              "SCRIPT_COMMAND_EMOTE",
	scriptCommandFieldSet:           "SCRIPT_COMMAND_FIELD_SET",
	scriptCommandMoveTo:             "SCRIPT_COMMAND_MOVE_TO",
	scriptCommandFlagSet:            "SCRIPT_COMMAND_FLAG_SET",
	scriptCommandFlagRemove:         "SCRIPT_COMMAND_FLAG_REMOVE",
	scriptCommandTeleportTo:         "SCRIPT_COMMAND_TELEPORT_TO",
	scriptCommandQuestExplored:      "SCRIPT_COMMAND_QUEST_EXPLORED",
	scriptCommandKillCredit:         "SCRIPT_COMMAND_KILL_CREDIT",
	scriptCommandRespawnGameobject:  "SCRIPT_COMMAND_RESPAWN_GAMEOBJECT",
	scriptCommandTempSummonCreature: "SCRIPT_COMMAND_TEMP_SUMMON_CREATURE",
	scriptCommandOpenDoor:           "SCRIPT_COMMAND_OPEN_DOOR",
	scriptCommandCloseDoor:          "SCRIPT_COMMAND_CLOSE_DOOR",
	scriptCommandActivateObject:     "SCRIPT_COMMAND_ACTIVATE_OBJECT",
	scriptCommandRemoveAura:         "SCRIPT_COMMAND_REMOVE_AURA",
	scriptCommandCastSpell:          "SCRIPT_COMMAND_CAST_SPELL",
	scriptCommandPlaySound:          "SCRIPT_COMMAND_PLAY_SOUND",
	scriptCommandCreateItem:         "SCRIPT_COMMAND_CREATE_ITEM",
	scriptCommandDespawnSelf:        "SCRIPT_COMMAND_DESPAWN_SELF",
	scriptCommandLoadPath:           "SCRIPT_COMMAND_LOAD_PATH",
	scriptCommandCallscriptToUnit:   "SCRIPT_COMMAND_CALLSCRIPT_TO_UNIT",
	scriptCommandKill:               "SCRIPT_COMMAND_KILL",
	scriptCommandOrientation:        "SCRIPT_COMMAND_ORIENTATION",
	scriptCommandEquip:              "SCRIPT_COMMAND_EQUIP",
	scriptCommandModel:              "SCRIPT_COMMAND_MODEL",
	scriptCommandCloseGossip:        "SCRIPT_COMMAND_CLOSE_GOSSIP",
	scriptCommandPlayMovie:          "SCRIPT_COMMAND_PLAY_MOVIE",
	scriptCommandMovement:           "SCRIPT_COMMAND_MOVEMENT",
	scriptCommandPlayAnimkit:        "SCRIPT_COMMAND_PLAY_ANIMKIT",
}

// scriptInfo mirrors ScriptInfo (ObjectMgr.h:231-426): the Raw union
// layout, nData = datalong/datalong2/dataint, fData = x/y/z/o. Named
// union arms are read through nData/fData indices at the use site.
type scriptInfo struct {
	typ     scriptsType
	id      uint32
	delay   uint32
	command uint32
	nData   [3]uint32
	fData   [4]float32
}

func (si *scriptInfo) dataInt() int32 { return int32(si.nData[2]) }

// debugInfo mirrors ScriptInfo::GetDebugInfo (ObjectMgr.cpp:134-139).
func (si *scriptInfo) debugInfo() string {
	return fmt.Sprintf("%s ('%s' script id: %d)", scriptCommandNames[si.command], si.typ.tableName(), si.id)
}

// scriptAction mirrors ScriptAction (Map.h): GUIDs captured at queue
// time, objects re-resolved at execution.
type scriptAction struct {
	sourceGUID uint64
	targetGUID uint64
	ownerGUID  uint64
	script     scriptInfo
}

type scheduledScript struct {
	due    int64 // unix seconds, GameTime::GetGameTime() + delay
	seq    uint64
	action scriptAction
}

// mapScriptSchedule is one map's m_scriptSchedule + i_scriptLock. The
// queue is kept sorted by due time with insertion order among equal
// dues, the std::multimap<time_t, ScriptAction> ordering.
type mapScriptSchedule struct {
	lock  bool
	queue []scheduledScript
}

// TypeID values (Object.h) for the helper error logs.
const (
	scriptTypeIDObject        uint32 = 0
	scriptTypeIDItem          uint32 = 1
	scriptTypeIDContainer     uint32 = 2
	scriptTypeIDUnit          uint32 = 3
	scriptTypeIDPlayer        uint32 = 4
	scriptTypeIDGameObject    uint32 = 5
	scriptTypeIDDynamicObject uint32 = 6
	scriptTypeIDCorpse        uint32 = 7
)

// scriptObject is the resolved Object* the _GetScript* helpers take:
// exactly one of the typed pointers is set, mirroring the C++ dynamic
// type behind ToPlayer/ToCreature/ToGameObject/ToUnit. A nil
// *scriptObject is the C++ nullptr.
type scriptObject struct {
	typeID        uint32
	guid          uint64
	entry         uint32
	mapID         uint32
	instanceID    uint32
	sess          *session
	motion        *creatureMotion
	goState       *dynamicGameObjectState
	itemOwnerGUID uint64 // Item::GetOwnerGUID, item sources only
	corpseX       float32
	corpseY       float32
	corpseZ       float32
	corpsePhase   uint32
}

func scriptPlayerObject(sess *session) *scriptObject {
	if sess == nil || sess.player == nil {
		return nil
	}
	return &scriptObject{
		typeID:     scriptTypeIDPlayer,
		guid:       sess.playerGUID,
		mapID:      sess.player.Map,
		instanceID: sess.player.InstanceID,
		sess:       sess,
	}
}

func scriptCreatureObject(m *creatureMotion) *scriptObject {
	if m == nil {
		return nil
	}
	return &scriptObject{
		typeID:     scriptTypeIDUnit,
		guid:       m.GUID,
		entry:      m.Entry,
		mapID:      m.Map,
		instanceID: m.InstanceID,
		motion:     m,
	}
}

func scriptGameObjectObject(st *dynamicGameObjectState) *scriptObject {
	if st == nil {
		return nil
	}
	guid := st.GUID
	if guid>>48 == 0 && st.LowGUID != 0 {
		// A materialized static spawn carries the entry<<24|low
		// form with no high word (materializeStaticGameObjectState);
		// the C++ object GUID always carries HighGuid::GameObject
		// (or Mo_Transport for type 15), and ScriptsProcess
		// resolution switches on it.
		if st.Type == GameObjectTypeMOTransport {
			guid = transportGUID(st.LowGUID)
		} else {
			guid = gameObjectGUID(st.LowGUID, st.Entry)
		}
	}
	return &scriptObject{
		typeID:     scriptTypeIDGameObject,
		guid:       guid,
		entry:      st.Entry,
		mapID:      st.Map,
		instanceID: st.InstanceID,
		goState:    st,
	}
}

func scriptItemObject(guid, ownerGUID uint64, entry uint32) *scriptObject {
	return &scriptObject{
		typeID:        scriptTypeIDItem,
		guid:          guid,
		entry:         entry,
		itemOwnerGUID: ownerGUID,
	}
}

// isUnit is Object::isType(TYPEMASK_UNIT): players and creatures.
func (o *scriptObject) isUnit() bool {
	return o != nil && (o.typeID == scriptTypeIDUnit || o.typeID == scriptTypeIDPlayer)
}

// isWorldObject is the dynamic_cast<WorldObject*> test: everything but
// items/containers.
func (o *scriptObject) isWorldObject() bool {
	return o != nil && o.typeID != scriptTypeIDItem && o.typeID != scriptTypeIDContainer
}

func (o *scriptObject) counter() uint32 {
	if o == nil {
		return 0
	}
	return uint32(o.guid & 0xFFFFFF)
}

func scriptObjectTypeID(o *scriptObject) uint32 {
	if o == nil {
		return 0
	}
	return o.typeID
}

func scriptObjectEntry(o *scriptObject) uint32 {
	if o == nil {
		return 0
	}
	return o.entry
}

// loadScriptRows reads one script id's rows in delay order — the
// ScriptMap multimap<uint32, ScriptInfo> for the id. Equal delays keep
// table order, matching multimap insertion order at LoadScripts.
func (s *Server) loadScriptRows(ctx context.Context, typ scriptsType, id uint32) []scriptInfo {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	table := typ.tableName()
	if table == "" {
		return nil
	}
	key := scriptRowKey{typ, id}
	if cached, ok := s.scriptRows.Load(key); ok {
		return cached.([]scriptInfo)
	}
	query := "SELECT delay, command, datalong, datalong2, dataint, x, y, z, o FROM " + table + " WHERE id = ?"
	args := []any{id}
	if typ == scriptsSpell {
		// LoadScripts packs effIndex into the id high byte
		// (ObjectMgr.cpp:5395-5396); callers pass the packed id.
		query += " AND effIndex = ?"
		args = []any{id & 0x00FFFFFF, id >> 24}
	}
	query += " ORDER BY delay"
	rows, err := s.WorldStore.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []scriptInfo
	for rows.Next() {
		var delay, command, datalong, datalong2 int64
		var dataint int64
		var x, y, z, o float64
		if err := rows.Scan(&delay, &command, &datalong, &datalong2, &dataint, &x, &y, &z, &o); err != nil {
			continue
		}
		out = append(out, scriptInfo{
			typ:     typ,
			id:      id,
			delay:   uint32(delay),
			command: uint32(command),
			nData:   [3]uint32{uint32(datalong), uint32(datalong2), uint32(int32(dataint))},
			fData:   [4]float32{float32(x), float32(y), float32(z), float32(o)},
		})
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	s.scriptRows.Store(key, out)
	return out
}

// queueScriptAction inserts one action into the map's schedule and
// bumps the scheduled count (MapScripts.cpp:58,62 / :88,90). It
// reports whether the immediate arm may run: delay 0 and the script
// lock free, taking the lock for the caller (MapScripts.cpp:65-70).
func (s *Server) queueScriptActions(mapID, instanceID uint32, actions []scheduledScript, immediate bool) bool {
	s.mapScriptsMu.Lock()
	defer s.mapScriptsMu.Unlock()
	if s.mapScriptSchedules == nil {
		s.mapScriptSchedules = make(map[instanceAdmissionKey]*mapScriptSchedule)
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	sched := s.mapScriptSchedules[key]
	if sched == nil {
		sched = &mapScriptSchedule{}
		s.mapScriptSchedules[key] = sched
	}
	for _, entry := range actions {
		s.scheduledScriptsSeq++
		entry.seq = s.scheduledScriptsSeq
		// Insert after every entry due no later than this one:
		// multimap order, stable among equal dues.
		pos := len(sched.queue)
		for pos > 0 && sched.queue[pos-1].due > entry.due {
			pos--
		}
		sched.queue = append(sched.queue, scheduledScript{})
		copy(sched.queue[pos+1:], sched.queue[pos:])
		sched.queue[pos] = entry
		s.scheduledScriptsCount++
	}
	if immediate && !sched.lock {
		sched.lock = true
		return true
	}
	return false
}

func (s *Server) releaseScriptLock(mapID, instanceID uint32) {
	s.mapScriptsMu.Lock()
	if sched := s.mapScriptSchedules[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]; sched != nil {
		sched.lock = false
	}
	s.mapScriptsMu.Unlock()
}

// isScriptScheduled mirrors MapManager::IsScriptScheduled
// (MapManager.h:140).
func (s *Server) isScriptScheduled() bool {
	if s == nil {
		return false
	}
	s.mapScriptsMu.Lock()
	defer s.mapScriptsMu.Unlock()
	return s.scheduledScriptsCount > 0
}

// scriptGUIDs captures the static GUID triple both start functions
// prepare (MapScripts.cpp:43-45 / :78-80): source, target, and the
// item owner's GUID when the source is an item.
func scriptGUIDs(source, target *scriptObject) (sourceGUID, targetGUID, ownerGUID uint64) {
	if source != nil {
		sourceGUID = source.guid
		if source.typeID == scriptTypeIDItem {
			ownerGUID = source.itemOwnerGUID
		}
	}
	if target != nil {
		targetGUID = target.guid
	}
	return sourceGUID, targetGUID, ownerGUID
}

// scriptsStart mirrors Map::ScriptsStart (MapScripts.cpp:35-71): queue
// every row of the script id at now+delay; a delay-0 row runs
// ScriptsProcess inline unless the script lock is already held.
func (s *Server) scriptsStart(ctx context.Context, mapID, instanceID uint32, typ scriptsType, id uint32, source, target *scriptObject) {
	if s == nil {
		return
	}
	rows := s.loadScriptRows(ctx, typ, id)
	if len(rows) == 0 {
		return
	}
	sourceGUID, targetGUID, ownerGUID := scriptGUIDs(source, target)
	now := time.Now().Unix()
	actions := make([]scheduledScript, 0, len(rows))
	immedScript := false
	for _, row := range rows {
		actions = append(actions, scheduledScript{
			due: now + int64(row.delay),
			action: scriptAction{
				sourceGUID: sourceGUID,
				targetGUID: targetGUID,
				ownerGUID:  ownerGUID,
				script:     row,
			},
		})
		if row.delay == 0 {
			immedScript = true
		}
	}
	if s.queueScriptActions(mapID, instanceID, actions, immedScript) {
		s.scriptsProcess(ctx, mapID, instanceID)
		s.releaseScriptLock(mapID, instanceID)
	}
}

// scriptCommandStart mirrors Map::ScriptCommandStart
// (MapScripts.cpp:73-99). No C++ caller exists (dead API); kept for
// parity with the header surface.
func (s *Server) scriptCommandStart(ctx context.Context, mapID, instanceID uint32, script scriptInfo, delay uint32, source, target *scriptObject) {
	if s == nil {
		return
	}
	sourceGUID, targetGUID, ownerGUID := scriptGUIDs(source, target)
	actions := []scheduledScript{{
		due: time.Now().Unix() + int64(delay),
		action: scriptAction{
			sourceGUID: sourceGUID,
			targetGUID: targetGUID,
			ownerGUID:  ownerGUID,
			script:     script,
		},
	}}
	if s.queueScriptActions(mapID, instanceID, actions, delay == 0) {
		s.scriptsProcess(ctx, mapID, instanceID)
		s.releaseScriptLock(mapID, instanceID)
	}
}

// HighGuid values (ObjectGuid.h:59-75) for source/target
// resolution. HighGuid::DynamicObject (0xF100) is deliberately
// absent: ScriptsProcess has no case for it, so it takes the
// unsupported-high-guid default arm like Item targets do.
const (
	highGuidPlayer      = 0x0000
	highGuidItem        = 0x4000 // also HighGuid::Container
	highGuidGameObject  = 0xF110
	highGuidTransport   = 0xF120
	highGuidUnit        = 0xF130
	highGuidPet         = 0xF140
	highGuidVehicle     = 0xF150
	highGuidCorpse      = 0xF101
	highGuidMoTransport = 0x1FC0
)

// ChatType values (ObjectMgr.h:139-148) and eScriptFlags bits
// (ObjectMgr.h:202-210) for the commands implemented here.
const (
	scriptChatSay         = 0
	scriptChatYell        = 1
	scriptChatTextEmote   = 2
	scriptChatBossEmote   = 3
	scriptChatWhisper     = 4
	scriptChatBossWhisper = 5

	sfTalkUsePlayer       = 0x1
	sfEmoteUseState       = 0x1
	sfTeleportUseCreature = 0x1
)

// scriptsProcess mirrors Map::ScriptsProcess (MapScripts.cpp:
// 313-941): while the head entry is due
// (multimap order — due time, insertion order among equals), execute
// it, then erase it and DecreaseScheduledScriptCount (:937-939),
// re-reading the head each pass so entries queued during execution
// (ScriptsStart under the held script lock queues delay-0 rows
// without running them inline) process in the same pass when due.
// The caller holds the map's script lock, as both C++ callers do
// (ScriptsStart :65-70, Map::Update Map.cpp:884-888); the queue
// mutex is never held across command execution, so a command that
// starts scripts re-enters queueScriptActions safely. A MOVEMENT entry
// on a dead creature ends the pass with the entry (and everything
// behind it) left queued and counted, the C++ early return (:918).
func (s *Server) scriptsProcess(ctx context.Context, mapID, instanceID uint32) {
	if s == nil {
		return
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	for {
		s.mapScriptsMu.Lock()
		sched := s.mapScriptSchedules[key]
		if sched == nil || len(sched.queue) == 0 || sched.queue[0].due > time.Now().Unix() {
			s.mapScriptsMu.Unlock()
			return
		}
		entry := sched.queue[0]
		s.mapScriptsMu.Unlock()
		if !s.executeScriptCommand(ctx, mapID, instanceID, entry.action) {
			return
		}
		s.mapScriptsMu.Lock()
		if sched := s.mapScriptSchedules[key]; sched != nil {
			for i, queued := range sched.queue {
				if queued.seq == entry.seq {
					sched.queue = append(sched.queue[:i], sched.queue[i+1:]...)
					s.scheduledScriptsCount--
					break
				}
			}
		}
		s.mapScriptsMu.Unlock()
	}
}

// updateMapScripts is the Map::Update scripts tick (Map.cpp:
// 884-888) for every map schedule: a non-empty queue takes the
// script lock, processes due entries, and releases it. C++ runs
// this per map inside Map::Update; Go maps share one world tick, so
// cross-map order is unspecified (schedules are independent). A
// schedule whose lock is already held (an immediate ScriptsStart
// pass in flight on another goroutine) is skipped this tick — the
// holder's pass already drains everything due.
func (s *Server) updateMapScripts(ctx context.Context) {
	if s == nil {
		return
	}
	s.mapScriptsMu.Lock()
	var keys []instanceAdmissionKey
	for key, sched := range s.mapScriptSchedules {
		if sched != nil && len(sched.queue) > 0 && !sched.lock {
			sched.lock = true
			keys = append(keys, key)
		}
	}
	s.mapScriptsMu.Unlock()
	for _, key := range keys {
		s.scriptsProcess(ctx, key.MapID, key.InstanceID)
		s.releaseScriptLock(key.MapID, key.InstanceID)
	}
}

// resolveScriptPlayer is Map::GetPlayer (Map.cpp:4380-4383):
// ObjectAccessor::GetPlayer(map, guid), map-scoped — a player who
// left the map/instance does not resolve.
func (s *Server) resolveScriptPlayer(mapID, instanceID uint32, guid uint64) *session {
	sess := s.findSessionByGUID(guid)
	if sess == nil || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
		return nil
	}
	return sess
}

// resolveScriptGameObject is Map::GetGameObject (Map.cpp:4423-4426)
// over the Go GO registry, with the strip-353 static-spawn
// materialization fallback (findScriptGameObject): an unloaded
// static GO resolves here where C++ only sees grid-loaded objects.
func (s *Server) resolveScriptGameObject(mapID, instanceID uint32, guid uint64) *dynamicGameObjectState {
	if st := s.gameObjectState(mapID, instanceID, guid); st != nil {
		return st
	}
	return s.materializeStaticGameObjectState(mapID, instanceID, guid)
}

// resolveScriptSource is the source GUID switch (MapScripts.cpp:
// 325-358). The Item/Container arm resolves through the owner
// player captured at queue time (GetPlayer(ownerGUID) then
// Player::GetItemByGuid, Player.cpp:9994-10024 — the debugItemRow
// inventory join); every other high guid shares the target switch.
func (s *Server) resolveScriptSource(ctx context.Context, mapID, instanceID uint32, action scriptAction, info *scriptInfo) *scriptObject {
	if action.sourceGUID == 0 {
		return nil
	}
	if uint16(action.sourceGUID>>48) == highGuidItem {
		player := s.resolveScriptPlayer(mapID, instanceID, action.ownerGUID)
		if player == nil {
			return nil
		}
		row, ok := player.debugItemRow(ctx, uint32(action.sourceGUID))
		if !ok {
			return nil
		}
		obj := scriptItemObject(action.sourceGUID, action.ownerGUID, row.entry)
		if data, err := player.loadItemQueryData(ctx, row.entry); err == nil && data.ContainerSlots > 0 {
			obj.typeID = scriptTypeIDContainer
		}
		return obj
	}
	return s.resolveScriptWorldObject(ctx, mapID, instanceID, action.sourceGUID, true, info)
}

// resolveScriptTarget is the target GUID switch (MapScripts.cpp:
// 362-393): no Item arm, so an item (or dynamic-object) target
// takes the unsupported-high-guid error.
func (s *Server) resolveScriptTarget(ctx context.Context, mapID, instanceID uint32, action scriptAction, info *scriptInfo) *scriptObject {
	if action.targetGUID == 0 {
		return nil
	}
	return s.resolveScriptWorldObject(ctx, mapID, instanceID, action.targetGUID, false, info)
}

// resolveScriptWorldObject is the shared high-guid dispatch:
// Unit/Vehicle GetCreature (findCreatureMotionStrict, the exact-key
// non-pet store), Pet GetPet (findPetMotion), Player GetPlayer,
// Transport/GameObject GetGameObject, Corpse GetCorpse (the
// corpseOwnerLow + loadCorpseObject model of mapWorldObject;
// offline owners do not resolve), Mo_Transport GetTransport
// (Map.cpp:4433-4440 — a transport spawn with no live GO state
// resolves as a gameobject-typed object without state, so the
// _GetScriptGameObject* helpers still reject it).
func (s *Server) resolveScriptWorldObject(ctx context.Context, mapID, instanceID uint32, guid uint64, isSource bool, info *scriptInfo) *scriptObject {
	switch uint16(guid >> 48) {
	case highGuidUnit, highGuidVehicle:
		return scriptCreatureObject(s.findCreatureMotionStrict(mapID, instanceID, guid))
	case highGuidPet:
		return scriptCreatureObject(s.findPetMotion(mapID, instanceID, guid))
	case highGuidPlayer:
		return scriptPlayerObject(s.resolveScriptPlayer(mapID, instanceID, guid))
	case highGuidTransport, highGuidGameObject:
		return scriptGameObjectObject(s.resolveScriptGameObject(mapID, instanceID, guid))
	case highGuidCorpse:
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
		return &scriptObject{typeID: scriptTypeIDCorpse, guid: guid, mapID: mapID, instanceID: instanceID, corpseX: corpse.X, corpseY: corpse.Y, corpseZ: corpse.Z, corpsePhase: corpse.PhaseMask}
	case highGuidMoTransport:
		if st := s.resolveScriptGameObject(mapID, instanceID, guid); st != nil {
			return scriptGameObjectObject(st)
		}
		if spawn, ok := s.transportSpawnForGUID(guid); ok && spawn.Map == mapID {
			return &scriptObject{typeID: scriptTypeIDGameObject, guid: guid, entry: spawn.Entry, mapID: mapID, instanceID: instanceID}
		}
		return nil
	default:
		log.Printf("scripts: %s %s with unsupported high guid %d.", info.debugInfo(), scriptObjectSide(isSource), guid)
		return nil
	}
}

// executeScriptCommand resolves source/target (MapScripts.cpp:
// 324-393, for every command including unknown ones) and runs the
// command switch arm. Anything unlisted is the C++ default arm
// (:932-934), which PLAY_ANIMKIT (36, no case) also takes. False ends
// the pass without erasing the entry (the MOVEMENT early return).
func (s *Server) executeScriptCommand(ctx context.Context, mapID, instanceID uint32, action scriptAction) bool {
	info := &action.script
	source := s.resolveScriptSource(ctx, mapID, instanceID, action, info)
	target := s.resolveScriptTarget(ctx, mapID, instanceID, action, info)
	switch info.command {
	case scriptCommandTalk:
		s.scriptCommandTalk(ctx, source, target, info)
	case scriptCommandEmote:
		s.scriptCommandEmote(source, target, info)
	case scriptCommandFieldSet:
		s.scriptCommandFieldSet(source, target, info)
	case scriptCommandMoveTo:
		s.scriptCommandMoveTo(ctx, source, target, info)
	case scriptCommandFlagSet:
		s.scriptCommandFlagToggle(source, target, info, true)
	case scriptCommandFlagRemove:
		s.scriptCommandFlagToggle(source, target, info, false)
	case scriptCommandTeleportTo:
		s.scriptCommandTeleportTo(ctx, source, target, info)
	case scriptCommandQuestExplored:
		s.scriptCommandQuestExplored(ctx, source, target, info)
	case scriptCommandKillCredit:
		s.scriptCommandKillCredit(ctx, source, target, info)
	case scriptCommandRespawnGameobject:
		s.scriptCommandRespawnGameObject(source, info)
	case scriptCommandTempSummonCreature:
		s.scriptCommandTempSummon(ctx, source, info)
	case scriptCommandOpenDoor, scriptCommandCloseDoor:
		s.scriptProcessDoor(source, target, info)
	case scriptCommandActivateObject:
		s.scriptCommandActivateObject(ctx, source, target, info)
	case scriptCommandRemoveAura:
		s.scriptCommandRemoveAura(source, target, info)
	case scriptCommandCastSpell:
		s.scriptCommandCastSpell(ctx, source, target, info)
	case scriptCommandPlaySound:
		s.scriptCommandPlaySound(source, target, info)
	case scriptCommandCreateItem:
		s.scriptCommandCreateItem(ctx, source, target, info)
	case scriptCommandDespawnSelf:
		s.scriptCommandDespawnSelf(ctx, source, target, info)
	case scriptCommandLoadPath:
		s.scriptCommandLoadPath(ctx, source, info)
	case scriptCommandCallscriptToUnit:
		s.scriptCommandCallScript(ctx, mapID, instanceID, info)
	case scriptCommandKill:
		s.scriptCommandKill(ctx, source, target, info)
	case scriptCommandOrientation:
		s.scriptCommandOrientation(source, target, info)
	case scriptCommandEquip:
		if motion := getScriptCreature(source, true, info); motion != nil {
			s.loadCreatureEquipment(ctx, motion, int8(info.nData[0]))
		}
	case scriptCommandModel:
		if motion := getScriptCreature(source, true, info); motion != nil {
			s.setMotionDisplayID(ctx, motion, info.nData[0])
		}
	case scriptCommandCloseGossip:
		if sess := getScriptPlayer(source, true, info); sess != nil {
			sess.sendGossipComplete()
		}
	case scriptCommandPlayMovie:
		if sess := getScriptPlayer(source, true, info); sess != nil {
			sess.sendMovieStart(info.nData[0])
		}
	case scriptCommandMovement:
		return s.scriptCommandMovement(ctx, source, info)
	default:
		log.Printf("scripts: Unknown script command %s.", info.debugInfo())
	}
	return true
}

// scriptCommandTalk is SCRIPT_COMMAND_TALK (MapScripts.cpp:
// 395-444): ChatType (datalong) above CHAT_TYPE_BOSS_WHISPER is an
// error; Flags (datalong2) SF_TALK_USE_PLAYER selects the player
// helper, otherwise the creature helper; TextID is dataint. The
// helper result is always a unit, so the C++ ToUnit re-check
// (:412-417) cannot fire.
func (s *Server) scriptCommandTalk(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	chatType := info.nData[0]
	if chatType > scriptChatBossWhisper {
		log.Printf("scripts: %s invalid chat type (%d) specified, skipping.", info.debugInfo(), chatType)
		return
	}
	textID := uint32(info.dataInt())
	var targetGUID uint64
	if target != nil {
		targetGUID = target.guid
	}
	if info.nData[1]&sfTalkUsePlayer != 0 {
		if sess := getScriptPlayerSourceOrTarget(source, target, info); sess != nil {
			s.scriptPlayerTalk(ctx, sess, chatType, textID, target, targetGUID, info)
		}
		return
	}
	if motion := getScriptCreatureSourceOrTarget(source, target, info, false); motion != nil {
		s.scriptCreatureTalk(ctx, motion, chatType, textID, target, targetGUID, info)
	}
}

// scriptCreatureTalk is Unit::Say/Yell/TextEmote/Whisper(uint32
// textId) (Unit.cpp:14088-14119) for a creature source: monster
// chat types, broadcast_text row language, per-recipient localized
// text, listen-range fan-out (unitTalkFanout); whisper is
// LANG_UNIVERSAL direct to the player target. The whisper
// non-player check runs before the text lookup, as in C++.
func (s *Server) scriptCreatureTalk(ctx context.Context, motion *creatureMotion, chatType, textID uint32, target *scriptObject, targetGUID uint64, info *scriptInfo) {
	if chatType == scriptChatWhisper || chatType == scriptChatBossWhisper {
		if target == nil || target.sess == nil {
			log.Printf("scripts: %s attempt to whisper to non-player unit, skipping.", info.debugInfo())
			return
		}
	}
	row, ok := s.lookupBroadcastText(ctx, textID)
	if !ok {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	name, entry, reach, gender := motion.Name, motion.Entry, float64(motion.CombatReach), s.motionGender(motion)
	s.motionMu.Unlock()
	switch chatType {
	case scriptChatSay, scriptChatYell, scriptChatTextEmote, scriptChatBossEmote:
		wireType := uint8(0x0C) // CHAT_MSG_MONSTER_SAY
		listenRange := s.Config.ChatListenRangeSay
		switch chatType {
		case scriptChatYell:
			wireType, listenRange = 0x0E, s.Config.ChatListenRangeYell // CHAT_MSG_MONSTER_YELL
		case scriptChatTextEmote:
			wireType, listenRange = 0x10, s.Config.ChatListenRangeTextEmote // CHAT_MSG_MONSTER_EMOTE
		case scriptChatBossEmote:
			wireType, listenRange = 0x29, s.Config.ChatListenRangeTextEmote // CHAT_MSG_RAID_BOSS_EMOTE
		}
		s.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), mapID, instanceID, x, y, z, phase, listenRange, reach, func(locale uint8) []byte {
			receiverName, writeReceiverName := s.monsterChatReceiver(ctx, mapID, instanceID, targetGUID, locale)
			return protocol.BuildMonsterChatMessageTo(wireType, row.language, guid, s.creatureNameForLocale(ctx, entry, name, locale), targetGUID, receiverName, writeReceiverName, s.broadcastTextGetText(ctx, textID, row, locale, gender))
		})
	case scriptChatWhisper, scriptChatBossWhisper:
		receiver := target.sess
		wireType := uint8(0x0F) // CHAT_MSG_MONSTER_WHISPER
		if chatType == scriptChatBossWhisper {
			wireType = 0x2A // CHAT_MSG_RAID_BOSS_WHISPER
		}
		packet := protocol.BuildMonsterChatMessageTo(wireType, languageUniversal, guid, s.creatureNameForLocale(ctx, entry, name, receiver.locale), targetGUID, "", false, s.broadcastTextGetText(ctx, textID, row, receiver.locale, gender))
		_ = receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
}

// scriptPlayerTalk is the Player::Say/Yell/TextEmote/Whisper(uint32
// textId) overrides (Player.cpp:20985-21019, 21056-21069) for a
// player source: plain chat types (the boss flags are ignored by
// the overrides), chat tag 0 and no GM-message opcode (the
// BroadcastTextBuilder leg, ChatTextBuilder.cpp:25-29), whisper
// direct to the target with no inform copy.
func (s *Server) scriptPlayerTalk(ctx context.Context, sess *session, chatType, textID uint32, target *scriptObject, targetGUID uint64, info *scriptInfo) {
	if sess.player == nil {
		return
	}
	if chatType == scriptChatWhisper || chatType == scriptChatBossWhisper {
		if target == nil || target.sess == nil {
			log.Printf("scripts: %s attempt to whisper to non-player unit, skipping.", info.debugInfo())
			return
		}
	}
	row, ok := s.lookupBroadcastText(ctx, textID)
	if !ok {
		return
	}
	gender := sess.player.Gender
	if sess.player.DisplayGenderKnown {
		gender = sess.player.DisplayGender
	}
	switch chatType {
	case scriptChatSay, scriptChatYell, scriptChatTextEmote, scriptChatBossEmote:
		wireType := uint8(chatSay)
		listenRange := s.Config.ChatListenRangeSay
		switch chatType {
		case scriptChatYell:
			wireType, listenRange = chatYell, s.Config.ChatListenRangeYell
		case scriptChatTextEmote, scriptChatBossEmote:
			wireType, listenRange = chatEmote, s.Config.ChatListenRangeTextEmote
		}
		s.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, sess.currentPlayerPhaseMask(), listenRange, float64(sess.player.CombatReach), func(locale uint8) []byte {
			return protocol.BuildChatMessageWithOptions(wireType, row.language, sess.player.GUID, targetGUID, s.broadcastTextGetText(ctx, textID, row, locale, gender), "", false, "", 0)
		})
	case scriptChatWhisper, scriptChatBossWhisper:
		receiver := target.sess
		packet := protocol.BuildChatMessageWithOptions(chatWhisper, languageUniversal, sess.player.GUID, targetGUID, s.broadcastTextGetText(ctx, textID, row, receiver.locale, gender), "", false, "", 0)
		_ = receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
}

// scriptCreatureSetField is Creature::SetUInt32Value over the
// motion indexed-value backend (lua_values.go): a slot Go models
// writes through with the values-update broadcast on change; a slot
// with no backing field is dropped where C++ stores it in the
// values block (the Lua SetUInt32Value precedent).
func (s *Server) scriptCreatureSetField(motion *creatureMotion, field, value uint32) {
	backend := motionIndexedValueBackend(s, motion)
	fields, changed, ok := backend.write(int(field), func(uint32) uint32 { return value })
	if ok && changed && len(fields) > 0 {
		backend.broadcast(fields)
	}
}

// scriptCreatureFlagToggle is Creature::SetFlag/RemoveFlag
// (Object.cpp:804-841) over the same backend, with the no-change
// pre-read gate the Lua flag bridges use.
func (s *Server) scriptCreatureFlagToggle(motion *creatureMotion, field, value uint32, set bool) {
	backend := motionIndexedValueBackend(s, motion)
	old, ok := backend.read(int(field))
	if !ok {
		return
	}
	if set && old|value == old {
		return
	}
	if !set && old&^value == old {
		return
	}
	fields, changed, ok := backend.write(int(field), func(current uint32) uint32 {
		if set {
			return current | value
		}
		return current &^ value
	})
	if ok && changed && len(fields) > 0 {
		backend.broadcast(fields)
	}
}

// scriptCommandEmote is SCRIPT_COMMAND_EMOTE (MapScripts.cpp:
// 446-455): SF_EMOTE_USE_STATE sets UNIT_NPC_EMOTESTATE, otherwise
// Unit::HandleEmoteCommand fans SMSG_EMOTE to the visibility set
// (the npcCreatureEmote path, server-side).
func (s *Server) scriptCommandEmote(source, target *scriptObject, info *scriptInfo) {
	motion := getScriptCreatureSourceOrTarget(source, target, info, false)
	if motion == nil {
		return
	}
	emoteID := info.nData[0]
	if info.nData[1]&sfEmoteUseState != 0 {
		s.scriptCreatureSetField(motion, unitFieldNPCEmoteState, emoteID)
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	s.motionMu.Unlock()
	packet := protocol.NewBuffer(12)
	packet.WriteU32(emoteID)
	packet.WriteU64(guid)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), packet.Bytes(), mapID, instanceID, x, y, z, phase)
}

// scriptFieldValid is the FIELD_SET/FLAG_* field validation
// (MapScripts.cpp:465,493,507): FieldID must exceed
// OBJECT_FIELD_ENTRY and stay below GetValuesCount (UNIT_END =
// creatureValuesCount, Creature.cpp:264).
func scriptFieldValid(field uint32) bool {
	return field > objectFieldEntry && field < creatureValuesCount
}

// scriptCommandFieldSet is SCRIPT_COMMAND_FIELD_SET
// (MapScripts.cpp:457-469).
func (s *Server) scriptCommandFieldSet(source, target *scriptObject, info *scriptInfo) {
	motion := getScriptCreatureSourceOrTarget(source, target, info, false)
	if motion == nil {
		return
	}
	field, value := info.nData[0], info.nData[1]
	if !scriptFieldValid(field) {
		s.motionMu.Lock()
		guid := motion.GUID
		s.motionMu.Unlock()
		log.Printf("scripts: %s wrong field %d (max count: %d) in object (TypeId: %d, %d) specified, skipping.",
			info.debugInfo(), field, creatureValuesCount, scriptTypeIDUnit, guid)
		return
	}
	s.scriptCreatureSetField(motion, field, value)
}

// scriptCommandFlagToggle is SCRIPT_COMMAND_FLAG_SET /
// FLAG_REMOVE (MapScripts.cpp:486-512).
func (s *Server) scriptCommandFlagToggle(source, target *scriptObject, info *scriptInfo, set bool) {
	motion := getScriptCreatureSourceOrTarget(source, target, info, false)
	if motion == nil {
		return
	}
	field, value := info.nData[0], info.nData[1]
	if !scriptFieldValid(field) {
		s.motionMu.Lock()
		guid := motion.GUID
		s.motionMu.Unlock()
		log.Printf("scripts: %s wrong field %d (max count: %d) in object %d specified, skipping.",
			info.debugInfo(), field, creatureValuesCount, guid)
		return
	}
	s.scriptCreatureFlagToggle(motion, field, value, set)
}

// scriptCommandMoveTo is SCRIPT_COMMAND_MOVE_TO (MapScripts.cpp:
// 471-484): a nonzero TravelTime (datalong2, milliseconds) derives
// the spline velocity from GetDistance (exact 3D distance minus
// combat reach, floored at 0, Object.cpp:1181-1185) and runs
// Unit::MonsterMoveWithSpeed (Unit.cpp:497-503 — straight-line
// spline, POINT_MOTION_TYPE id 0); zero travel time NearTeleportTo
// at the creature's own orientation. The Go point launch carries
// the PointMovementGenerator blocked-field deferral C++'s Generic
// generator bypasses, so a rooted/casting creature's move defers
// instead of launching immediately.
func (s *Server) scriptCommandMoveTo(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	motion := getScriptCreatureSourceOrTarget(source, target, info, false)
	if motion == nil {
		return
	}
	destX, destY, destZ := info.fData[0], info.fData[1], info.fData[2]
	if travelTime := info.nData[1]; travelTime != 0 {
		s.motionMu.Lock()
		x, y, z, reach := motion.X, motion.Y, motion.Z, motion.CombatReach
		s.motionMu.Unlock()
		dist := float32(distance3D(x, y, z, destX, destY, destZ)) - reach
		if dist < 0 {
			dist = 0
		}
		speed := dist / (float32(travelTime) * 0.001)
		s.launchCreatureScriptSplineSpeed(motion, destX, destY, destZ, false, movementGeneratorPoint, 0, true, speed, false, animTierNone, false, speed, 0, false)
		return
	}
	s.motionMu.Lock()
	orientation := motion.Orientation
	s.motionMu.Unlock()
	s.creatureNearTeleportTo(ctx, motion, destX, destY, destZ, orientation)
}

// scriptCommandTeleportTo is SCRIPT_COMMAND_TELEPORT_TO
// (MapScripts.cpp:514-527): SF_TELEPORT_USE_CREATURE picks the
// creature helper REVERSED (target first) and NearTeleportTo;
// otherwise the player helper and Player::TeleportTo(MapID
// datalong, x, y, z, o).
func (s *Server) scriptCommandTeleportTo(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	destX, destY, destZ, orientation := info.fData[0], info.fData[1], info.fData[2], info.fData[3]
	if info.nData[1]&sfTeleportUseCreature != 0 {
		if motion := getScriptCreatureSourceOrTarget(source, target, info, true); motion != nil {
			s.creatureNearTeleportTo(ctx, motion, destX, destY, destZ, orientation)
		}
		return
	}
	if sess := getScriptPlayerSourceOrTarget(source, target, info); sess != nil {
		sess.teleportTo(info.nData[0], destX, destY, destZ, orientation)
	}
}

// getScriptPlayerSourceOrTarget mirrors
// Map::_GetScriptPlayerSourceOrTarget (MapScripts.cpp:102-122):
// target first, then source.
func getScriptPlayerSourceOrTarget(source, target *scriptObject, scriptInfo *scriptInfo) *session {
	if source == nil && target == nil {
		log.Printf("scripts: %s source and target objects are NULL.", scriptInfo.debugInfo())
		return nil
	}
	if target != nil && target.sess != nil {
		return target.sess
	}
	if source != nil && source.sess != nil {
		return source.sess
	}
	log.Printf("scripts: %s neither source nor target object is player (source: TypeId: %d, Entry: %d, GUID: %d; target: TypeId: %d, Entry: %d, GUID: %d), skipping.",
		scriptInfo.debugInfo(),
		scriptObjectTypeID(source), scriptObjectEntry(source), source.counter(),
		scriptObjectTypeID(target), scriptObjectEntry(target), target.counter())
	return nil
}

// getScriptCreatureSourceOrTarget mirrors
// Map::_GetScriptCreatureSourceOrTarget (MapScripts.cpp:124-155).
func getScriptCreatureSourceOrTarget(source, target *scriptObject, scriptInfo *scriptInfo, reverse bool) *creatureMotion {
	if source == nil && target == nil {
		log.Printf("scripts: %s source and target objects are NULL.", scriptInfo.debugInfo())
		return nil
	}
	first, second := source, target
	if reverse {
		first, second = target, source
	}
	if first != nil && first.motion != nil {
		return first.motion
	}
	if second != nil && second.motion != nil {
		return second.motion
	}
	log.Printf("scripts: %s neither source nor target are creatures (source: TypeId: %d, Entry: %d, GUID: %d; target: TypeId: %d, Entry: %d, GUID: %d), skipping.",
		scriptInfo.debugInfo(),
		scriptObjectTypeID(source), scriptObjectEntry(source), source.counter(),
		scriptObjectTypeID(target), scriptObjectEntry(target), target.counter())
	return nil
}

// getScriptGameObjectSourceOrTarget mirrors
// Map::_GetScriptGameObjectSourceOrTarget (MapScripts.cpp:157-188).
func getScriptGameObjectSourceOrTarget(source, target *scriptObject, scriptInfo *scriptInfo, reverse bool) *dynamicGameObjectState {
	if source == nil && target == nil {
		log.Printf("scripts: %s source and target objects are NULL.", scriptInfo.debugInfo())
		return nil
	}
	first, second := source, target
	if reverse {
		first, second = target, source
	}
	if first != nil && first.goState != nil {
		return first.goState
	}
	if second != nil && second.goState != nil {
		return second.goState
	}
	log.Printf("scripts: %s neither source nor target are gameobjects (source: TypeId: %d, Entry: %d, GUID: %d; target: TypeId: %d, Entry: %d, GUID: %d), skipping.",
		scriptInfo.debugInfo(),
		scriptObjectTypeID(source), scriptObjectEntry(source), source.counter(),
		scriptObjectTypeID(target), scriptObjectEntry(target), target.counter())
	return nil
}

func scriptObjectSide(isSource bool) string {
	if isSource {
		return "source"
	}
	return "target"
}

// getScriptUnit mirrors Map::_GetScriptUnit (MapScripts.cpp:190-206).
// The returned object is the unit itself; sess/motion on it say which.
func getScriptUnit(obj *scriptObject, isSource bool, scriptInfo *scriptInfo) *scriptObject {
	if obj == nil {
		log.Printf("scripts: %s %s object is NULL.", scriptInfo.debugInfo(), scriptObjectSide(isSource))
		return nil
	}
	if !obj.isUnit() {
		log.Printf("scripts: %s %s object is not unit %d, skipping.", scriptInfo.debugInfo(), scriptObjectSide(isSource), obj.guid)
		return nil
	}
	return obj
}

// getScriptPlayer mirrors Map::_GetScriptPlayer
// (MapScripts.cpp:208-221).
func getScriptPlayer(obj *scriptObject, isSource bool, scriptInfo *scriptInfo) *session {
	if obj == nil {
		log.Printf("scripts: %s %s object is NULL.", scriptInfo.debugInfo(), scriptObjectSide(isSource))
		return nil
	}
	if obj.sess == nil {
		log.Printf("scripts: %s %s object is not a player %d.", scriptInfo.debugInfo(), scriptObjectSide(isSource), obj.guid)
		return nil
	}
	return obj.sess
}

// getScriptCreature mirrors Map::_GetScriptCreature
// (MapScripts.cpp:223-236).
func getScriptCreature(obj *scriptObject, isSource bool, scriptInfo *scriptInfo) *creatureMotion {
	if obj == nil {
		log.Printf("scripts: %s %s object is NULL.", scriptInfo.debugInfo(), scriptObjectSide(isSource))
		return nil
	}
	if obj.motion == nil {
		log.Printf("scripts: %s %s object is not a creature %d.", scriptInfo.debugInfo(), scriptObjectSide(isSource), obj.guid)
		return nil
	}
	return obj.motion
}

// getScriptWorldObject mirrors Map::_GetScriptWorldObject
// (MapScripts.cpp:238-252).
func getScriptWorldObject(obj *scriptObject, isSource bool, scriptInfo *scriptInfo) *scriptObject {
	if obj == nil {
		log.Printf("scripts: %s %s object is NULL.", scriptInfo.debugInfo(), scriptObjectSide(isSource))
		return nil
	}
	if !obj.isWorldObject() {
		log.Printf("scripts: %s %s object is not a world object %d.", scriptInfo.debugInfo(), scriptObjectSide(isSource), obj.guid)
		return nil
	}
	return obj
}

// findScriptGameObject mirrors Map::_FindGameObject
// (MapScripts.cpp:303-310): the first gameobject in the map's
// spawn-id store under the low GUID. Go has no loaded-grid store, so
// a static spawn with no live state is materialized from its DB row
// (the useDoorOrButton/setGameObjectStateInInstance pattern); a spawn
// row on another map does not resolve, like the C++ per-map store.
// Runtime summons carry no spawn id, and a despawned spawn outside a
// compatibility-mode group has already left the C++ store.
func (s *Server) findScriptGameObject(mapID, instanceID, spawnID uint32) *dynamicGameObjectState {
	if s == nil || spawnID == 0 {
		return nil
	}
	for _, state := range s.gameObjectStatesInInstance(mapID, instanceID) {
		if state.LowGUID == spawnID && !state.IsRuntimeSpawn {
			return s.presentScriptGameObject(mapID, instanceID, state.GUID, spawnID)
		}
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	var entry int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT id FROM gameobject WHERE guid = ? AND map = ? LIMIT 1", spawnID, mapID).Scan(&entry); err != nil {
		return nil
	}
	return s.presentScriptGameObject(mapID, instanceID, gameObjectGUID(spawnID, uint32(entry)), spawnID)
}

// presentScriptGameObject drops a hidden spawn the C++ map would have deleted (spawned by default, no compatibility-mode group).
func (s *Server) presentScriptGameObject(mapID, instanceID uint32, guid uint64, spawnID uint32) *dynamicGameObjectState {
	if s.isGameObjectHiddenInInstance(mapID, instanceID, guid) && !s.gameObjectAwaitingTemporarySpawn(mapID, instanceID, guid) && !s.spawnGroupCompatModeFor(context.Background(), spawnTypeGameObject, spawnID, mapID, instanceID) {
		return nil
	}
	if st := s.gameObjectState(mapID, instanceID, guid); st != nil {
		return st
	}
	return s.materializeStaticGameObjectState(mapID, instanceID, guid)
}

// scriptProcessDoor mirrors Map::_ScriptProcessDoor
// (MapScripts.cpp:254-301): open/close the door named by spawn GUID,
// toggling only when the door is not already in the wanted state
// (bOpen == (state == GO_STATE_READY) — a ready door is closed, so
// OPEN toggles it and CLOSE leaves it), with the reset delay floored
// at 15; a button target toggles with the same delay.
func (s *Server) scriptProcessDoor(source, target *scriptObject, scriptInfo *scriptInfo) {
	open := false
	guid := scriptInfo.nData[0]       // ToggleDoor.GOGuid (datalong)
	resetDelay := scriptInfo.nData[1] // ToggleDoor.ResetDelay (datalong2)
	timeToToggle := int64(int32(resetDelay))
	if timeToToggle < 15 {
		timeToToggle = 15
	}
	switch scriptInfo.command {
	case scriptCommandOpenDoor:
		open = true
	case scriptCommandCloseDoor:
	default:
		log.Printf("scripts: %s unknown command for _ScriptProcessDoor.", scriptInfo.debugInfo())
		return
	}
	if guid == 0 {
		log.Printf("scripts: %s door guid is not specified.", scriptInfo.debugInfo())
		return
	}
	if source == nil {
		log.Printf("scripts: %s source object is NULL.", scriptInfo.debugInfo())
		return
	}
	if !source.isUnit() {
		log.Printf("scripts: %s source object is not unit %d, skipping.", scriptInfo.debugInfo(), source.guid)
		return
	}
	if !source.isWorldObject() {
		log.Printf("scripts: %s source object could not be cast to world object %d, skipping.", scriptInfo.debugInfo(), source.guid)
		return
	}
	door := s.findScriptGameObject(source.mapID, source.instanceID, guid)
	if door == nil {
		log.Printf("scripts: %s gameobject was not found (guid: %d).", scriptInfo.debugInfo(), guid)
		return
	}
	if door.Type != GameObjectTypeDoor {
		log.Printf("scripts: %s gameobject is not a door (GoType: %d, %d).", scriptInfo.debugInfo(), door.Type, door.GUID)
		return
	}
	if open == (door.State == GameObjectStateReady) {
		// UseDoorOrButton adds time_to_restore raw to the
		// millisecond game clock (GameObject.cpp:1445), so the
		// ResetDelay value passes through unscaled — the same
		// raw-ms consumption as the template autoCloseTime.
		s.useDoorOrButton(door.Map, door.InstanceID, door.GUID, false, uint32(timeToToggle), 0)
		if target != nil && target.goState != nil && target.goState.Type == GameObjectTypeButton {
			s.useDoorOrButton(target.goState.Map, target.goState.InstanceID, target.goState.GUID, false, uint32(timeToToggle), 0)
		}
	}
}
