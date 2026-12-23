package world

import (
	"context"
	"fmt"
	"log"
	"time"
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
// are read on demand at ScriptsStart, the Go equivalent of the C++
// ObjectMgr::LoadScripts in-memory ScriptMapMap (ObjectMgr.cpp:5352):
// the column layout is identical (id, delay, command, datalong,
// datalong2, dataint, x, y, z, o, plus spell_scripts.effIndex packed
// into the id high byte, ObjectMgr.cpp:5393-5405). LoadScripts' row
// validation (talk type/text, emote, teleport map/coords, quest flag,
// ...) is ObjectMgr census territory and is not replicated here; a row
// C++ would drop at load is queued here and fails in ScriptsProcess the
// same way an unvalidated row would there.
//
// Command execution itself is Map::ScriptsProcess (MapScripts.cpp:
// 313-941), the next strip: scriptsProcess below currently leaves due
// entries queued (and the scheduled count standing) rather than
// dropping them, so delay-0 scripts queued by the immediate arm run
// once that strip lands. Until then the IsScriptScheduled reload guard
// (ObjectMgr.cpp:5365-5366) stays unwired in commands_reload.go —
// wiring it against a queue that cannot drain would block reloads
// forever. Wired ScriptsStart callers so far: goober and camera
// gameobject use (GameObject.cpp:1653-1656,1711-1715). Remaining C++
// callers (transport node events Transport.cpp:753, flight-path
// FlightPathMovementGenerator.cpp:263, waypoint
// WaypointMovementGenerator.cpp:254, spell send-event/chest/spell
// scripts SpellEffects.cpp:812,1349,1930,3754) land with ScriptsProcess.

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
	return &scriptObject{
		typeID:     scriptTypeIDGameObject,
		guid:       st.GUID,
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

// scriptsProcess is Map::ScriptsProcess (MapScripts.cpp:313-941), the
// next strip. Until it lands, due entries stay queued in order —
// nothing is dropped and the scheduled count stands — so the queue
// this strip builds is exactly the queue that strip drains.
func (s *Server) scriptsProcess(ctx context.Context, mapID, instanceID uint32) {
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
func (s *Server) findScriptGameObject(mapID, instanceID, spawnID uint32) *dynamicGameObjectState {
	if s == nil || spawnID == 0 {
		return nil
	}
	for _, state := range s.gameObjectStatesInInstance(mapID, instanceID) {
		if state.LowGUID == spawnID {
			return s.gameObjectState(mapID, instanceID, state.GUID)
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
	guid := uint64(uint32(entry))<<24 | uint64(spawnID)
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
	timeToToggle := int64(resetDelay)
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
