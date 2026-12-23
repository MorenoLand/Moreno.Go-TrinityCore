package world

import (
	"context"
	"math"
	"math/rand"
	"strconv"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func (s *Server) gameObjectStateLocked(mapID, instanceID uint32, guid uint64) *dynamicGameObjectState {
	if instanceID != 0 {
		if state := s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}][guid]; state != nil {
			return state
		}
	}
	if state := s.dynamicGameObjects[guid]; state != nil && state.Map == mapID && state.InstanceID == instanceID {
		return state
	}
	return nil
}

func (s *Server) gameObjectState(mapID, instanceID uint32, guid uint64) *dynamicGameObjectState {
	if s == nil {
		return nil
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	return s.gameObjectStateLocked(mapID, instanceID, guid)
}

func (s *Server) storeGameObjectState(state *dynamicGameObjectState) {
	if s == nil || state == nil {
		return
	}
	s.objectsMu.Lock()
	// SetMap (Object.cpp:1833) seats an object on one map only: evict any
	// prior bucket entry so a re-store under a new instance cannot leave
	// the GUID live in two registries.
	delete(s.dynamicGameObjects, state.GUID)
	for _, states := range s.instanceGameObjects {
		delete(states, state.GUID)
	}
	if state.InstanceID == 0 {
		if s.dynamicGameObjects == nil {
			s.dynamicGameObjects = make(map[uint64]*dynamicGameObjectState)
		}
		s.dynamicGameObjects[state.GUID] = state
	} else {
		key := instanceAdmissionKey{MapID: state.Map, InstanceID: state.InstanceID}
		if s.instanceGameObjects == nil {
			s.instanceGameObjects = make(map[instanceAdmissionKey]map[uint64]*dynamicGameObjectState)
		}
		if s.instanceGameObjects[key] == nil {
			s.instanceGameObjects[key] = make(map[uint64]*dynamicGameObjectState)
		}
		s.instanceGameObjects[key][state.GUID] = state
	}
	s.objectsMu.Unlock()
}

func (s *Server) gameObjectStatesInInstance(mapID, instanceID uint32) []dynamicGameObjectState {
	if s == nil {
		return nil
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	states := make([]dynamicGameObjectState, 0)
	for _, state := range s.dynamicGameObjects {
		if state != nil && state.Map == mapID && state.InstanceID == instanceID {
			states = append(states, *state)
		}
	}
	if instanceID != 0 {
		for _, state := range s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}] {
			if state != nil {
				states = append(states, *state)
			}
		}
	}
	return states
}

func (s *Server) setGameObjectStateInInstance(mapID, instanceID uint32, guid uint64, state uint8) {
	if s == nil {
		return
	}
	found := false
	var bytes1 uint32
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		object.State = state
		bytes1 = uint32(object.State) | uint32(object.Type)<<8 | uint32(object.ArtKit)<<16 | uint32(object.AnimProgress)<<24
		found = true
	}
	s.objectsMu.Unlock()
	if !found {
		// A static DB GO has no live state until something materializes
		// one (getOrLoadGameObjectState does it for use/gossip/quest/
		// spell paths); a bare SetGoState used to be a silent no-op
		// for exactly those GOs, so scripted doors never moved and
		// GetGoState kept reading the spawn snapshot. Materialize
		// from the spawn row, then apply the state to the stored
		// record (re-resolved under the lock, so a racing
		// materialization wins over this call's snapshot).
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) != nil {
			s.objectsMu.Lock()
			if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
				object.State = state
				bytes1 = uint32(object.State) | uint32(object.Type)<<8 | uint32(object.ArtKit)<<16 | uint32(object.AnimProgress)<<24
				found = true
			}
			s.objectsMu.Unlock()
		}
	}
	if !found {
		return
	}
	// GameObject::SetGoState (GameObject.cpp:2407) marks
	// GAMEOBJECT_BYTES_1 dirty; Go has no update tick, so the values
	// update is the client-visible half of the state change.
	s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectBytes1: bytes1})
	// Eluna GAMEOBJECT_EVENT_ON_GO_STATE_CHANGED (event 10), fired from
	// GameObject::SetGoState (GameObject.cpp:2407): (event, go, state).
	// The hook runs after objectsMu is released — Lua handlers must never
	// run under the object lock.
	s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnGOStateChange, uint32(state))
}

// setGameObjectLootState is the SetLootState write half (lua_objects.go):
// the live record wins, materializing a static spawn exactly like
// setGameObjectStateInInstance; without a live record the caller's
// closure copy is the only store and this is a no-op. GameObject::
// SetLootState (GameObject.cpp:2371-2382) fires OnLootStateChanged
// unconditionally after the write, so a landed write dispatches the
// GO's SMART_EVENT_GO_LOOT_STATE_CHANGED (70) rows with the user as
// invoker — after objectsMu is released, like the GO-state hook
// above, since the SmartAI actions take motionMu. A write that lands
// on no record fires nothing: the GO script state lives on the
// record, so there is no script to run.
func (s *Server) setGameObjectLootState(mapID, instanceID uint32, guid uint64, value uint8, invokerGUID uint64) {
	if s == nil {
		return
	}
	if s.gameObjectState(mapID, instanceID, guid) == nil && s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
		return
	}
	wrote := false
	var chestEntry uint32
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		object.LootState = value
		object.LootStateSet = true
		// m_lootStateUnitGUID (GameObject.cpp:2374-2377): the unit
		// passed with the state, cleared when none — the trap
		// Update arm's cast target (GameObject.cpp:745).
		object.LootStateUnitGUID = invokerGUID
		if object.Type == GameObjectTypeChest && value == goLootStateActivated && object.RestockTime == 0 {
			chestEntry = object.Entry
		}
		wrote = true
	}
	s.objectsMu.Unlock()
	if chestEntry != 0 {
		s.stampChestRestockTime(mapID, instanceID, guid, chestEntry)
	}
	if !wrote {
		return
	}
	s.fireGameObjectLootStateChanged(mapID, instanceID, guid, value, invokerGUID)
}

// stampChestRestockTime is the chest arm of GameObject::SetLootState
// (GameObject.cpp:2384-2386): a chest entering GO_ACTIVATED with a
// template chestRestockTime (data2) and no running restock timer
// starts one. The Update consumers (partial-loot restock
// GameObject.cpp:729-733, fully-looted GO_NOT_READY re-ready
// :537-543) read RestockTime; Go has no GO update tick, so the
// fully-looted arm schedules its re-ready in
// despawnFullyLootedChestOrGoober (loot.go).
func (s *Server) stampChestRestockTime(mapID, instanceID uint32, guid uint64, entry uint32) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var restock int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(data2, 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&restock); err != nil || restock <= 0 {
		return
	}
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil && object.RestockTime == 0 {
		object.RestockTime = time.Now().Unix() + restock
	}
	s.objectsMu.Unlock()
}

// fireGameObjectLootStateChanged is the OnLootStateChanged dispatch of
// GameObject::SetLootState (GameObject.cpp:2379-2382): Eluna
// GAMEOBJECT_EVENT_ON_LOOT_STATE_CHANGE (9) first, then the GO AI leg —
// SmartGameObjectAI::OnLootStateChanged (SmartAI.cpp:1098-1101) as
// SMART_EVENT_GO_LOOT_STATE_CHANGED (70) with the unit as invoker. Callers
// that write LootState directly (useDoorOrButton, resetDoorOrButton, the
// goober Use arm) fire it after their state-change leg, in C++ order.
func (s *Server) fireGameObjectLootStateChanged(mapID, instanceID uint32, guid uint64, value uint8, invokerGUID uint64) {
	s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnLootState, uint32(value))
	s.smartProcessGOEvents(context.Background(), mapID, instanceID, guid, smartEventGOLootStateChanged, invokerGUID, uint32(value), 0)
}

// gameObjectEventInform mirrors GameObject::EventInform
// (GameObject.cpp:2131-2146): a zero event id informs nothing, then the
// GO AI leg — SmartGameObjectAI::EventInform (SmartAI.cpp:1094-1095) as
// SMART_EVENT_GO_EVENT_INFORM (71), which takes no invoker. The
// ZoneScript::ProcessEvent leg (GameObject.cpp:2139-2140) answers for
// Wintergrasp only; the instance-script overrides and the
// Battleground::ProcessEvent leg (:2142-2145, invoker
// threaded for that leg) have no Go bridge and stay residual; this helper
// is the single plug point for both.
func (s *Server) gameObjectEventInform(ctx context.Context, mapID, instanceID uint32, guid uint64, eventID uint32, invokerGUID uint64) {
	if s == nil || eventID == 0 {
		return
	}
	_ = invokerGUID // BG ProcessEvent leg only; unmodeled (see above)
	s.smartProcessGOEvents(ctx, mapID, instanceID, guid, smartEventGOEventInform, 0, eventID, 0)
	if mapID == WGMapID {
		s.wgProcessEvent(ctx, guid, eventID)
	}
}

// fireGameObjectDeleteStateEvents is the SetLootState(GO_NOT_READY) +
// SetGoState(GO_STATE_READY) head of GameObject::Delete
// (GameObject.cpp:926,930): both setters fire unconditionally —
// OnLootStateChanged (Eluna ev9 + SmartAI ev70, GameObject.cpp:2380-2382)
// and OnGameObjectStateChanged (Eluna ev10, :2412). The despawn twins
// call it while the live record still resolves (SmartAI state hangs off
// the record); the values-update legs of the setters are superseded by
// the despawn anim + destroy that follow, so only the events fire.
func (s *Server) fireGameObjectDeleteStateEvents(mapID, instanceID uint32, guid uint64, goObj *scripting.Object) {
	s.smartProcessGOEvents(context.Background(), mapID, instanceID, guid, smartEventGOLootStateChanged, 0, 0, 0)
	if goObj != nil {
		entry := uint32((guid >> 24) & 0x00FFFFFF)
		s.triggerGameObjectEventWithObject(context.Background(), goObj, entry, scripting.GameObjectEventOnLootState, uint32(0))
		s.triggerGameObjectEventWithObject(context.Background(), goObj, entry, scripting.GameObjectEventOnGOStateChange, uint32(GameObjectStateReady))
	}
}

// setGameObjectRespawnDelay is the SetRespawnTime write half
// (lua_objects.go): same materialization rule as setGameObjectLootState.
// setGameObjectPhaseMask is the WorldObject::SetPhaseMask write half
// (Object.cpp:3480): same materialization rule as
// setGameObjectLootState — a static GO with no live state is
// materialized from its DB row first, then the stored mask is
// written (the spawn overlay phase-gates on it). The C++
// UpdateObjectVisibility fan-out has no Go twin (no persistent
// per-player visibility set); phase-filtered broadcasts read the
// stored mask.
func (s *Server) setGameObjectPhaseMask(mapID, instanceID uint32, guid uint64, mask uint32) {
	if s == nil {
		return
	}
	if s.gameObjectState(mapID, instanceID, guid) == nil && s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
		return
	}
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		object.PhaseMask = mask
	}
	s.objectsMu.Unlock()
}

// setGameObjectLootRecipient is GameObject::SetLootRecipient
// (GameObject.cpp:2489-2516) with the unit already resolved to its
// charmer/owner player (the C++ GetCharmerOrOwnerPlayerOrPlayerItself
// leg; a non-player, non-vehicle unit returns stale in C++ and has
// no Go caller shape). playerGUID == 0 is the null-unit arm: the
// recipient clears and the group takes the passed group (or 0).
// Otherwise the recipient is banked and the group is the passed
// group, else the player's live group, else the previous group
// stands (C++ never clears it on this arm). The live callers are
// the boss-cache unlocks (instance_icecrown_citadel.cpp:650/:911,
// instance_ulduar.cpp:675), whose instance SetBossState legs are
// still unmodeled in the Lua instance ports.
func (s *Server) setGameObjectLootRecipient(mapID, instanceID uint32, guid, playerGUID, groupID uint64) {
	if s == nil {
		return
	}
	if playerGUID != 0 && groupID == 0 {
		if sess := s.findSessionByGUID(playerGUID); sess != nil {
			groupID = sess.groupID
		}
	}
	if s.gameObjectState(mapID, instanceID, guid) == nil && s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
		return
	}
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		object.LootRecipientGUID = playerGUID
		if playerGUID == 0 || groupID != 0 {
			object.LootRecipientGroupID = groupID
		}
	}
	s.objectsMu.Unlock()
}

// gameObjectLootRecipient reads the m_lootRecipient /
// m_lootRecipientGroup pair (GameObject.cpp:2475-2487): an
// unmaterialized static GO has neither, matching the C++ field
// defaults.
func (s *Server) gameObjectLootRecipient(mapID, instanceID uint32, guid uint64) (uint64, uint64) {
	if s == nil {
		return 0, 0
	}
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		return object.LootRecipientGUID, object.LootRecipientGroupID
	}
	return 0, 0
}

func (s *Server) setGameObjectRespawnDelay(mapID, instanceID uint32, guid uint64, delay int32) {
	if s == nil {
		return
	}
	if s.gameObjectState(mapID, instanceID, guid) == nil && s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
		return
	}
	s.objectsMu.Lock()
	if object := s.gameObjectStateLocked(mapID, instanceID, guid); object != nil {
		object.RespawnDelaySec = delay
		object.RespawnDelaySet = true
	}
	s.objectsMu.Unlock()
}

// rekeyDynamicGameObject moves a live record to a new GUID (SaveToDB's
// spawn-id adoption for a runtime GO, GameObject.cpp:1004-1007): the
// caller holds no lock; the record's own GUID fields move with it.
func (s *Server) rekeyDynamicGameObject(mapID, instanceID uint32, oldGUID, newGUID uint64) {
	if s == nil || oldGUID == 0 || newGUID == 0 || oldGUID == newGUID {
		return
	}
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	var state *dynamicGameObjectState
	if instanceID == 0 {
		state = s.dynamicGameObjects[oldGUID]
		delete(s.dynamicGameObjects, oldGUID)
	} else {
		key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
		state = s.instanceGameObjects[key][oldGUID]
		delete(s.instanceGameObjects[key], oldGUID)
		if len(s.instanceGameObjects[key]) == 0 {
			delete(s.instanceGameObjects, key)
		}
	}
	if state == nil {
		return
	}
	state.GUID = newGUID
	state.LowGUID = uint32(newGUID & 0x00FFFFFF)
	if instanceID == 0 {
		if s.dynamicGameObjects == nil {
			s.dynamicGameObjects = make(map[uint64]*dynamicGameObjectState)
		}
		s.dynamicGameObjects[newGUID] = state
	} else {
		key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
		if s.instanceGameObjects == nil {
			s.instanceGameObjects = make(map[instanceAdmissionKey]map[uint64]*dynamicGameObjectState)
		}
		if s.instanceGameObjects[key] == nil {
			s.instanceGameObjects[key] = make(map[uint64]*dynamicGameObjectState)
		}
		s.instanceGameObjects[key][newGUID] = state
	}
}

// materializeStaticGameObjectState builds a live dynamic record for a
// static DB spawn, mirroring the grid-stream spawn-row query
// (gameobjects.go: the gameobject + template + template_addon +
// gameobject_addon join) so the record is a faithful copy of the spawn:
// position, spawn state (m_prevGoState), anim progress, type, display,
// size, addon flags/faction/artkit and parent rotation, phase. The
// record carries no owner/spell link and IsRuntimeSpawn stays false, so
// the summoned-GO legs (despawn-on-loot-release, goober auto-close
// delete, RemoveFromWorld owner gate) all treat it as a static GO, and
// the grid stream keeps sourcing flags/display from the DB row with
// only State overridden. Unknown GUIDs and map mismatches return nil
// and preserve the old silent no-op. No lock is held across the DB
// query; a racing materialization is benign (identical snapshot) and
// the caller re-resolves under the lock.
func (s *Server) materializeStaticGameObjectState(mapID, instanceID uint32, guid uint64) *dynamicGameObjectState {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || guid == 0 {
		return nil
	}
	low := uint32(guid & 0xFFFFFF)
	entry := uint32(guid>>24) & 0xFFFFFF
	var goX, goY, goZ, goO, size, pr0, pr1, pr2, pr3, rot0, rot1, rot2, rot3 float64
	var goState, animProgress, goType, displayID, flags, faction, artKit, data0, data1, phaseMask, data2, data3, data4, data5, data11, spawnSecs int64
	var iconName, scriptName string
	// Flags/faction come from GetGameObjectOverride (GameObject.cpp:876-884):
	// the per-spawn gameobject_overrides row wins over the template addon.
	// ArtKit is 0 at Create (DB load passes artKit=0, ObjectMgr.cpp:2462;
	// template_addon artkits serve only the UseArtKit spell arms).
	materializeQuery := func(overrideJoin, flagsExpr, factionExpr string) string {
		return `SELECT g.position_x, g.position_y, g.position_z, g.orientation, g.state, g.animprogress,
		t.type, t.displayId, t.size, COALESCE(t.data1, 0), COALESCE(t.IconName, ''), COALESCE(g.phaseMask, 0),
		` + flagsExpr + `, ` + factionExpr + `, 0,
		COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1),
		g.rotation0, g.rotation1, g.rotation2, g.rotation3, COALESCE(t.ScriptName, ''), COALESCE(t.data2, 0), COALESCE(t.data3, 0), COALESCE(t.data4, 0), COALESCE(t.data5, 0), COALESCE(t.data11, 0), COALESCE(g.spawntimesecs, 0), COALESCE(t.data0, 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
		` + overrideJoin + `
		LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
		WHERE g.guid = ? AND g.id = ? AND g.map = ? LIMIT 1`
	}
	scan := func(query string) error {
		return s.WorldStore.DB.QueryRowContext(context.Background(), query, low, entry, mapID).Scan(
			&goX, &goY, &goZ, &goO, &goState, &animProgress, &goType, &displayID, &size, &data1, &iconName, &phaseMask,
			&flags, &faction, &artKit, &pr0, &pr1, &pr2, &pr3, &rot0, &rot1, &rot2, &rot3, &scriptName, &data2, &data3, &data4, &data5, &data11, &spawnSecs, &data0)
	}
	err := scan(materializeQuery("LEFT JOIN gameobject_overrides AS ov ON ov.spawnId = g.guid", "COALESCE(ov.flags, ta.flags, 0)", "COALESCE(ov.faction, ta.faction, 0)"))
	if err != nil {
		// Schemas without gameobject_overrides fall back to the addon read.
		err = scan(materializeQuery("", "COALESCE(ta.flags, 0)", "COALESCE(ta.faction, 0)"))
	}
	if err != nil {
		return nil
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
		GUID:                  guid,
		LowGUID:               low,
		Entry:                 entry,
		ScriptName:            scriptName,
		LastUsedScriptID:      scriptIDForName(scriptName), // Create banks template script id (GameObject.cpp:399)
		LastUsedScriptIDKnown: true,
		Map:                   mapID,
		InstanceID:            instanceID,
		X:                     float32(goX),
		Y:                     float32(goY),
		Z:                     float32(goZ),
		Orientation:           float32(goO),
		State:                 uint8(goState),
		SpawnState:            uint8(goState),
		AnimProgress:          uint8(animProgress),
		ArtKit:                uint8(artKit),
		Type:                  uint8(goType),
		DisplayID:             uint32(displayID),
		Size:                  float32(size),
		IconName:              iconName,
		Flags:                 uint32(flags),
		Faction:               uint32(faction),
		PhaseMask:             uint32(phaseMask),
		Data1:                 uint32(data1),
		ParentRotation:        validatedParentRotation([4]float32{float32(pr0), float32(pr1), float32(pr2), float32(pr3)}),
	}
	// m_localRotation (GameObject.cpp:321 SetLocalRotation in Create):
	// the DB rotation, with the ObjectMgr.cpp:2518-2522 non-unit
	// replacement. Without this the record read as identity in every
	// dyn-sourced create block.
	dyn.LocalRotation[0], dyn.LocalRotation[1], dyn.LocalRotation[2], dyn.LocalRotation[3] = validatedGameObjectRotation(float32(rot0), float32(rot1), float32(rot2), float32(rot3), dyn.Orientation)
	// LoadFromDB banks m_respawnDelayTime (GameObject.cpp:1086-1112);
	// readers (loot release, .respawn, SaveToDB) read it instead of
	// re-deriving the sign per call site.
	dyn.RespawnDelaySec = gameObjectLoadRespawnDelay(dyn.Type, spawnSecs, data3, data4, data5, data11)
	dyn.RespawnDelaySet = true
	if dyn.Type == GameObjectTypeTransport {
		dyn.Level = uint32(data0) // GAMEOBJECT_LEVEL = transport.pause (GameObject.cpp:365)
	}
	if dyn.Type == GameObjectTypeFishingHole && data3 > 0 {
		// Create rolls FishingHole.MaxOpens = urand(data2, data3)
		// (GameObject.cpp:354-356), like getOrLoadGameObjectState;
		// a hole materialized first otherwise never closed.
		minOpens, maxOpens := data2, data3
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
	// Spawn-row ScriptName override (ObjectMgr.cpp:2486); best-effort
	// like the creature twin so schemas without the column still load.
	_ = s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT COALESCE(ScriptName, '') FROM gameobject WHERE guid = ?", low).Scan(&dyn.SpawnScriptName)
	s.storeGameObjectState(dyn)
	return dyn
}

// goFlagInUse is GO_FLAG_IN_USE (SharedDefines.h:1637): disables interaction
// while animated. Doors/buttons set it in UseDoorOrButton (via
// SwitchDoorOrButton) and ResetDoorOrButton clears it.
const goFlagInUse uint32 = 0x00000001

// goFlagNoDespawn is GO_FLAG_NODESPAWN (SharedDefines.h:1642).
const goFlagNoDespawn uint32 = 0x00000020

// gameObjectLoadNoDespawn is the LoadFromDB NODESPAWN derivation
// (GameObject.cpp:1083-1088): a default-spawned GO
// (spawntimesecs >= 0) whose template has no despawn possibility
// (GetDespawnPossibility, GameObjectData.h:483-495 — door data3 /
// button data4 / questgiver data5 / goober data11 / flagstand data5 /
// flagdrop data3 noDamageImmune, every other type true) and does not
// despawn at action (IsDespawnAtAction, :425-433 — chest/goober
// consumable; chest never reaches it, goober consumable is data5)
// gets GO_FLAG_NODESPAWN and a zero respawn delay.
func gameObjectLoadNoDespawn(goType uint8, spawnSecs, data3, data4, data5, data11 int64) bool {
	if spawnSecs < 0 {
		return false
	}
	switch goType {
	case GameObjectTypeDoor, GameObjectTypeFlagDrop:
		return data3 == 0
	case GameObjectTypeButton:
		return data4 == 0
	case GameObjectTypeQuestGiver, GameObjectTypeFlagStand:
		return data5 == 0
	case GameObjectTypeGoober:
		return data11 == 0 && data5 == 0
	}
	return false
}

// gameObjectLoadRespawnDelay is the m_respawnDelayTime LoadFromDB
// banks (GameObject.cpp:1086,1091,1112): 0 under the NODESPAWN
// derivation, else abs(spawntimesecs).
func gameObjectLoadRespawnDelay(goType uint8, spawnSecs, data3, data4, data5, data11 int64) int32 {
	if gameObjectLoadNoDespawn(goType, spawnSecs, data3, data4, data5, data11) {
		return 0
	}
	if spawnSecs < 0 {
		spawnSecs = -spawnSecs
	}
	return int32(spawnSecs)
}

// Loot-state values (GameObject.h:68-74): GO_NOT_READY 0, GO_READY 1,
// GO_ACTIVATED 2, GO_JUST_DEACTIVATED 3. dynamicGameObjectState.LootState
// carries them only when LootStateSet; an unset record reads as GO_READY
// (the spawn snapshot, gameobjects.go:119).
const (
	goLootStateNotReady        uint8 = 0
	goLootStateReady           uint8 = 1
	goLootStateActivated       uint8 = 2
	goLootStateJustDeactivated uint8 = 3
)

// useDoorOrButton mirrors GameObject::UseDoorOrButton + SwitchDoorOrButton
// (GameObject.cpp:1434-1484): a use while the loot state is not GO_READY is
// dropped (GameObject.cpp:1436) — the flag is never consulted by the C++
// gate. With
// alternative set (GameObjectActions::Destroy, SpellEffects.cpp:3986) a
// closed door flips to GO_STATE_DESTROYED (SharedDefines.h:1663) instead of
// ACTIVE; an open or destroyed door flips back to READY. GO_FLAG_IN_USE goes
// out on the flags field, the new state on bytes1, and the auto-close is
// scheduled from time_to_restore — 0 falls back to the template autoCloseTime
// (door/button data2, consumed as milliseconds against the ms game clock —
// m_cooldownTime = GetGameTimeMS() + GetAutoCloseTime()) whenever the door is
// left non-ready. A zero template value means no auto-close (m_cooldownTime =
// 0 fails the Update arm's m_cooldownTime check); scripts close it via
// ResetDoorOrButton. Shared by handleGameObjectUse (door and button share the
// identical C++ Use arm: UseDoorOrButton(0, false, user)) and the DoLootRelease
// door arm (LootHandler.cpp:281-285).
func (s *Server) useDoorOrButton(mapID, instanceID uint32, guid uint64, alternative bool, delayMs uint32, userGUID uint64) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		// Same materialization as setGameObjectStateInInstance: a
		// static door/button has no live state until something
		// creates one, and C++ UseDoorOrButton works on every door,
		// not just summoned ones. The auto-close below then runs
		// off the materialized record like any dynamic GO.
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	// GameObject::UseDoorOrButton (GameObject.cpp:1436) early-outs on
	// m_lootState != GO_READY and never consults GO_FLAG_IN_USE; an unset
	// loot state reads as GO_READY (the spawn snapshot). A door left
	// GO_NOT_READY / GO_JUST_DEACTIVATED by a Lua or SmartAI SetLootState
	// is blocked here even with the flag clear.
	if st.LootStateSet && st.LootState != goLootStateReady {
		s.objectsMu.Unlock()
		return
	}
	entry := st.Entry
	goType := st.Type
	st.Flags |= goFlagInUse
	// GameObject.cpp:1444: SetLootState(GO_ACTIVATED, user) — the
	// loot-state half of the use; the flag is the client-visible
	// SwitchDoorOrButton half. The reset arm restores GO_READY.
	st.LootState = goLootStateActivated
	st.LootStateSet = true
	st.LootStateUnitGUID = userGUID // SetLootState(GO_ACTIVATED, user)
	newState := GameObjectStateReady
	if st.State == GameObjectStateReady {
		newState = GameObjectStateActive
		if alternative {
			newState = GameObjectStateDestroyed
		}
	}
	st.State = newState
	flags := st.Flags
	bytes1 := uint32(newState) | uint32(st.Type)<<8 | uint32(st.ArtKit)<<16 | uint32(st.AnimProgress)<<24
	s.objectsMu.Unlock()
	s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags, gameObjectBytes1: bytes1})
	// Eluna GAMEOBJECT_EVENT_ON_GO_STATE_CHANGED (event 10), fired from
	// GameObject::SetGoState (GameObject.cpp:2407), like
	// setGameObjectStateInInstance.
	s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnGOStateChange, uint32(newState))
	// SetLootState(GO_ACTIVATED, user) (GameObject.cpp:1443) fires
	// OnLootStateChanged after SwitchDoorOrButton's state change.
	s.fireGameObjectLootStateChanged(mapID, instanceID, guid, goLootStateActivated, userGUID)
	// GameObject.cpp:1447 arms m_cooldownTime on every UseDoorOrButton,
	// including the close-toggle branch, so the GO_ACTIVATED Update arm
	// always fires ResetDoorOrButton (clears GO_FLAG_IN_USE, restores
	// m_prevGoState). A newState gate here left close-toggled doors flagged
	// IN_USE forever and permanently unusable.
	restoreMs := delayMs
	if restoreMs == 0 {
		if d := s.gameObjectAutoCloseDelay(entry, goType); d > 0 {
			restoreMs = uint32(d / time.Millisecond)
		}
	}
	if restoreMs > 0 {
		s.scheduleGameObjectResetInInstance(mapID, instanceID, guid, time.Duration(restoreMs)*time.Millisecond, true)
	} else {
		// m_cooldownTime = 0 (GameObject.cpp:1445): a zero restore cancels
		// any auto-close a previous use armed (reachable after a manual
		// ResetDoorOrButton re-readied the door inside its window).
		s.objectsMu.Lock()
		if st := s.gameObjectStateLocked(mapID, instanceID, guid); st != nil && st.AutoCloseTimer != nil {
			st.AutoCloseTimer.Stop()
			st.AutoCloseTimer = nil
		}
		s.objectsMu.Unlock()
	}
}

// serverActivateGameObjectUse is the Server-level twin of the session
// activateGameObjectUse (gameobjects.go:1068) for a creature caster with no
// player session: Spell::EffectActivateObject Disturb/Open
// (SpellEffects.cpp:3956-3960) calls GameObject::Use on the target for any
// unit caster, and the player-only head arms (immunity, mounted, ClearMenus,
// gossip hello — GameObject.cpp:1491-1505) sit inside `if (Player*)`, so a
// creature user skips them; only the template-cooldown gate
// (GameObject.cpp:1513-1518) and the type dispatch run. The arms with
// no player-only gate run for a creature user too: door/button
// (UseDoorOrButton), trap (GO casts on the user), goober and spellcaster
// (user casts on themselves); questgiver/chair/camera/fishing/ritual/
// meetingstone/flag/barber return on the non-player user in C++.
func (s *Server) serverActivateGameObjectUse(ctx context.Context, m *creatureMotion, guid uint64) {
	if s == nil || m == nil || guid == 0 {
		return
	}
	entry := uint32((guid >> 24) & 0xFFFFFF)
	lowGUID := uint32(guid & 0xFFFFFF)
	goState, err := s.getOrLoadGameObjectState(ctx, guid, lowGUID, entry, m.Map, m.InstanceID)
	if err != nil || goState == nil {
		return
	}
	// GameObject::IsInvisibleDueToDespawn (GameObject.cpp:1293): the
	// spell-effect target resolves from the map, so a despawned GO never
	// reaches Use — same guard as the session twin.
	if s.isGameObjectHiddenInInstance(m.Map, m.InstanceID, guid) {
		return
	}
	if !s.admitServerGameObjectUse(entry, goState) {
		return
	}
	switch goState.Type {
	case GameObjectTypeDoor, GameObjectTypeButton:
		s.useDoorOrButton(goState.Map, goState.InstanceID, guid, false, 0, m.GUID)
	case GameObjectTypeGoober:
		s.serverUseGooberGameObject(ctx, m, guid, entry, goState)
	case GameObjectTypeTrap:
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		if tpl[3] != 0 && m.GUID != 0 { // trap.spellId (data3), GO caster
			if motion := s.syntheticGOMotion(goState.Map, goState.InstanceID, guid); motion != nil {
				if motion.OwnerGUID == 0 {
					if tpl[1] != 0 {
						motion.Level = tpl[1]
					} else {
						motion.Level = m.Level
					}
					motion.LevelKnown = motion.Level > 0
				}
				s.castCreatureSpell(ctx, motion, tpl[3], m.GUID)
			}
		}
		trapCD := tpl[5]
		if trapCD == 0 {
			trapCD = 4
		}
		s.objectsMu.Lock()
		goState.CooldownUntilMS = time.Now().UnixMilli() + int64(trapCD)*1000
		s.objectsMu.Unlock()
		if tpl[4] == 1 { // type == 1: SetLootState(GO_JUST_DEACTIVATED)
			s.objectsMu.Lock()
			goState.LootState = goLootStateJustDeactivated
			goState.LootStateSet = true
			goState.LootStateUnitGUID = 0
			s.objectsMu.Unlock()
			s.fireGameObjectLootStateChanged(goState.Map, goState.InstanceID, guid, goLootStateJustDeactivated, 0)
			if goState.IsRuntimeSpawn || goState.OwnerGUID != 0 || goState.SpellID != 0 {
				s.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, guid)
			} else {
				s.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, guid, true)
				s.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, guid)
				s.scheduleGameObjectRespawn(goState)
			}
		}
	case GameObjectTypeSpellCaster:
		tpl := s.loadGameObjectTemplateData(ctx, entry)
		// partyOnly (data2): the user must be a player in the owner's raid
		// (GameObject.cpp:1910-1916) — a creature user never passes.
		if tpl[2] != 0 {
			return
		}
		// AddUse + charges exhaustion, the session arm's twin
		// (GameObject.cpp:1919, GO_READY Update :686-692). The mounted-aura
		// strip (GameObject.cpp:1918) has no creature-aura-by-type removal
		// twin and stays out.
		s.objectsMu.Lock()
		goState.UseCount++
		exhausted := tpl[1] != 0 && goState.UseCount >= tpl[1]
		if exhausted {
			goState.UseCount = 0
		}
		s.objectsMu.Unlock()
		if tpl[0] != 0 && m.GUID != 0 { // spellcaster.spellId (data0), user on user
			s.castCreatureSpell(ctx, m, tpl[0], m.GUID)
		}
		if exhausted {
			if goState.IsRuntimeSpawn {
				s.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, guid)
			} else {
				s.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, guid, true)
				s.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, guid)
				s.scheduleGameObjectRespawn(goState)
			}
		}
	}
}

// admitServerGameObjectUse is the Server-level twin of the session
// admitGameObjectUse (gameobjects.go:562): the GameObject::Use
// template-cooldown gate (GameObject.cpp:1513-1518) for a use with no player
// session.
func (s *Server) admitServerGameObjectUse(entry uint32, goState *dynamicGameObjectState) bool {
	if s == nil || goState == nil {
		return true
	}
	if goState.Type != GameObjectTypeTrap && goState.Type != GameObjectTypeGoober {
		return true
	}
	cd := s.gameObjectTemplateCooldown(entry, goState.Type)
	if cd <= 0 {
		return true
	}
	now := time.Now().UnixMilli()
	s.objectsMu.Lock()
	blocked := now < goState.CooldownUntilMS
	if !blocked {
		goState.CooldownUntilMS = now + int64(cd)*1000
	}
	s.objectsMu.Unlock()
	return !blocked
}

// serverGooberTemplateData carries the gameobject_template fields the
// server-side goober arm reads (GameObjectData.h goober struct): data0
// lockId, data3 autoCloseTime, data4 customAnim, data5 consumable,
// data10 spellId, data12 linkedTrapId.
type serverGooberTemplateData struct {
	lockID, autoCloseTime, customAnim, consumable, spellID, linkedTrapID uint32
}

// loadServerGooberTemplate is the Server-level twin of the session
// loadGooberTemplate (gameobjects.go:1448), extended with the consumable
// flag the GO_JUST_DEACTIVATED despawn leg reads.
func (s *Server) loadServerGooberTemplate(ctx context.Context, entry uint32) serverGooberTemplateData {
	var tpl serverGooberTemplateData
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return tpl
	}
	var lockID, autoCloseTime, customAnim, consumable, spellID, linkedTrapID int64
	err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(Data0, 0), COALESCE(Data3, 0), COALESCE(Data4, 0), COALESCE(Data5, 0), COALESCE(Data10, 0), COALESCE(Data12, 0)
		FROM gameobject_template WHERE entry = ? LIMIT 1`, entry).
		Scan(&lockID, &autoCloseTime, &customAnim, &consumable, &spellID, &linkedTrapID)
	if err != nil {
		return tpl
	}
	tpl.lockID = uint32(lockID)
	tpl.autoCloseTime = uint32(autoCloseTime)
	tpl.customAnim = uint32(customAnim)
	tpl.consumable = uint32(consumable)
	tpl.spellID = uint32(spellID)
	tpl.linkedTrapID = uint32(linkedTrapID)
	return tpl
}

// serverUseGooberGameObject is the Server-level twin of the session
// useGooberGameObject (gameobjects.go:583) for a creature user:
// GameObject::Use GAMEOBJECT_TYPE_GOOBER arm (GameObject.cpp:1630-1696).
// The page, gossip, eventId, quest-gate and KillCreditGO legs sit inside
// `if (Player*)` in C++ and never run for a creature user. What runs is
// the linked trap on the user, IN_USE + GO_ACTIVATED, the state flip, the
// autoCloseTime re-arm, the reset schedule, and the template-spell cast
// with the GO as caster on the user (GameObject.cpp:2075-2097).
func (s *Server) serverUseGooberGameObject(ctx context.Context, m *creatureMotion, guid uint64, entry uint32, goState *dynamicGameObjectState) {
	if s == nil || goState == nil {
		return
	}
	tpl := s.loadServerGooberTemplate(ctx, entry)
	var userGUID uint64
	var userLevel uint32
	if m != nil {
		userGUID, userLevel = m.GUID, m.Level
	}
	if userGUID != 0 {
		s.triggerLinkedTrapGameObject(ctx, goState, tpl.linkedTrapID, userGUID, userLevel)
	}
	s.setGameObjectFlag(goState.Map, goState.InstanceID, guid, goFlagInUse)
	s.objectsMu.Lock()
	goState.LootState = goLootStateActivated
	goState.LootStateSet = true
	goState.LootStateUnitGUID = userGUID // SetLootState(GO_ACTIVATED, user)
	s.objectsMu.Unlock()
	s.fireGameObjectLootStateChanged(goState.Map, goState.InstanceID, guid, goLootStateActivated, userGUID)
	if tpl.customAnim != 0 {
		s.broadcastGameObjectCustomAnimInInstance(goState.Map, goState.InstanceID, guid, uint32(goState.AnimProgress))
	} else {
		s.setGameObjectStateInInstance(goState.Map, goState.InstanceID, guid, GameObjectStateActive)
	}
	// GameObject.cpp:1689: m_cooldownTime = GetGameTimeMS() +
	// GetAutoCloseTime() overwrites the head gate's data6 re-arm, same as
	// the session twin.
	s.objectsMu.Lock()
	goState.CooldownUntilMS = time.Now().UnixMilli() + int64(tpl.autoCloseTime)
	s.objectsMu.Unlock()
	// The GO_ACTIVATED update arm fires at the next tick and the
	// GO_JUST_DEACTIVATED arm re-readies the state when the template
	// carries a lockId or an autoCloseTime (GameObject.cpp:797-798); a
	// consumable goober with neither still reaches deactivation at the
	// next tick, so it schedules the zero-delay reset that despawns it.
	if tpl.autoCloseTime > 0 {
		s.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, time.Duration(tpl.autoCloseTime)*time.Millisecond, false)
	} else if tpl.lockID != 0 {
		s.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, 0, false)
	} else if tpl.consumable != 0 {
		s.scheduleGameObjectResetInInstance(goState.Map, goState.InstanceID, guid, 0, false)
	}
	// GameObject::Use tail (GameObject.cpp:2093-2094): the GO casts the
	// template spell on the user. The Lua GO Use bridge carries no user
	// GUID (minimal motion), so that leg keeps the GO-origin summon
	// helper; a creature user takes the cast on themselves.
	if tpl.spellID != 0 {
		if userGUID != 0 {
			if motion := s.syntheticGOMotion(goState.Map, goState.InstanceID, guid); motion != nil {
				s.castCreatureSpell(ctx, motion, tpl.spellID, userGUID)
			}
		} else {
			s.serverSummonFromGameObject(ctx, goState, tpl.spellID, 0)
		}
	}
}

// setGameObjectFlag mirrors GameObject::SetFlag(GAMEOBJECT_FLAGS, flag)
// (Object.cpp:804): ORs the bits into the live dynamic state and
// broadcasts the flags field on change only, the same values-update twin
// useDoorOrButton uses for GO_FLAG_IN_USE. Only the flags field exists
// on the Go GO model, so the Lua SetFlag bridge gates on it. A static DB
// spawn gains its live state on its first flag write, the
// setGameObjectStateInInstance materialization: a bare SetFlag used to be
// a silent no-op for exactly those GOs, so scripted flag arms (the
// Zul'Gurub gong, the suppression devices) never stuck.
func (s *Server) setGameObjectFlag(mapID, instanceID uint32, guid uint64, flag uint32) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	old := st.Flags
	st.Flags |= flag
	flags := st.Flags
	s.objectsMu.Unlock()
	if flags != old {
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags})
	}
}

// clearGameObjectFlag mirrors GameObject::RemoveFlag(GAMEOBJECT_FLAGS, flag)
// (GameObject.cpp ApplyModFlag path): AND-NOTs the bits out of the live
// dynamic state and broadcasts the flags field, the setGameObjectFlag twin,
// including its static materialization: a RemoveFlag on a never-touched
// static spawn (the Karazhan urn's IN_USE clear) materializes the spawn
// flags first, so the clear applies to the spawn value instead of
// dropping on the floor.
func (s *Server) clearGameObjectFlag(mapID, instanceID uint32, guid uint64, flag uint32) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	old := st.Flags
	st.Flags &^= flag
	flags := st.Flags
	s.objectsMu.Unlock()
	if flags != old {
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags})
	}
}

// setGameObjectFlagsValue mirrors GameObject::SetUInt32Value(GAMEOBJECT_FLAGS, flags)
// (GameObject.cpp SetUInt32Value path): replaces the whole flags field
// on the live dynamic state and broadcasts it, the setGameObjectFlag
// twin for the SMART_ACTION_SET_GO_FLAG whole-value leg, including
// its static materialization.
func (s *Server) setGameObjectFlagsValue(mapID, instanceID uint32, guid uint64, flags uint32) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	old := st.Flags
	st.Flags = flags
	s.objectsMu.Unlock()
	if flags != old {
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags})
	}
}

// setGameObjectActive mirrors WorldObject::setActive (Object.cpp:1011)
// for game objects: flips the m_isActive twin only — in-world
// setActive registers only Unit/DynamicObject in m_activeNonPlayers
// (Object.cpp:1035-1038), so this never sets ActiveRegistered. No
// packet — active is
// not a sent field — and the no-op-when-unchanged early return rides
// the same guard. A static DB GO materializes on the true leg (the
// C++ object always exists to latch the flag: Battlefield::
// SpawnGameObject, SSC OnGameObjectCreate); the false leg on an
// untouched static GO is the C++ same-state no-op and materializes
// nothing.
func (s *Server) setGameObjectActive(mapID, instanceID uint32, guid uint64, active bool) {
	if s == nil {
		return
	}
	if active && s.gameObjectState(mapID, instanceID, guid) == nil {
		s.materializeStaticGameObjectState(mapID, instanceID, guid)
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil || st.Active == active {
		s.objectsMu.Unlock()
		return
	}
	st.Active = active
	s.objectsMu.Unlock()
}

// setGameObjectFarVisible mirrors WorldObject::SetFarVisible
// (Object.cpp:1049-1055) for game objects: flips the m_isFarVisible
// twin the nearby-GO filter reads. Static materialization follows
// setGameObjectActive: true materializes, false on an untouched
// static GO is a no-op. No packet — C++ sets only the flag and the
// next visibility pass picks it up.
func (s *Server) setGameObjectFarVisible(mapID, instanceID uint32, guid uint64, farVisible bool) {
	if s == nil {
		return
	}
	if farVisible && s.gameObjectState(mapID, instanceID, guid) == nil {
		s.materializeStaticGameObjectState(mapID, instanceID, guid)
	}
	s.objectsMu.Lock()
	if st := s.gameObjectStateLocked(mapID, instanceID, guid); st != nil {
		st.FarVisible = farVisible
	}
	s.objectsMu.Unlock()
}

// gameObjectFarVisible reports the m_isFarVisible twin for one GO.
func (s *Server) gameObjectFarVisible(mapID, instanceID uint32, guid uint64) bool {
	if s == nil {
		return false
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	return st != nil && st.FarVisible
}

// anyFarVisibleGameObject reports whether any GO state on the
// map/instance carries the far-visible flag; widens the nearby-GO
// bounding box (the anyFarVisibleCreature twin).
func (s *Server) anyFarVisibleGameObject(mapID, instanceID uint32) bool {
	if s == nil {
		return false
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	for _, st := range s.dynamicGameObjects {
		if st != nil && st.Map == mapID && st.InstanceID == instanceID && st.FarVisible && !st.IsRuntimeSpawn {
			return true
		}
	}
	if instanceID != 0 {
		for _, st := range s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}] {
			if st != nil && st.FarVisible {
				return true
			}
		}
	}
	return false
}

// gameObjectTemplateLarge reads the per-type `large` template field
// (goLargeDataIndex) for a runtime-spawned GO, whose state carries no
// template data columns; 0 for non-large types or a missing row.
func (s *Server) gameObjectTemplateLarge(entry uint32, goType uint8) int64 {
	idx := goLargeDataIndex(goType)
	if idx < 0 || s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var d int64
	col := "data" + strconv.Itoa(idx)
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE("+col+", 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&d); err != nil {
		return 0
	}
	return d
}

// gameObjectHasFlag mirrors GameObject::HasFlag(GAMEOBJECT_FLAGS, flag):
// the live dynamic flags field when one exists, else the spawn flags in
// grid-stream precedence: the destructible-health override for damaged
// buildings, then the template_addon flags (GameObject.cpp:336, the
// GameObjectOverride value a static spawn is created with). A static GO
// that was never touched used to read false for every flag, including
// bits its spawn row carries; the read itself never materializes a
// record, so a pure probe leaves no live state behind.
func (s *Server) gameObjectHasFlag(mapID, instanceID uint32, guid uint64, flag uint32) bool {
	if s == nil {
		return false
	}
	s.objectsMu.RLock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st != nil {
		flags := st.Flags
		s.objectsMu.RUnlock()
		return flags&flag != 0
	}
	s.objectsMu.RUnlock()
	if over := s.destructibleSpawnOverride(mapID, instanceID, uint32(guid&0xFFFFFF)); over != nil {
		return over.Flags&flag != 0
	}
	return s.gameObjectTemplateAddonFlags(uint32(guid>>24)&0xFFFFFF)&flag != 0
}

// gameObjectTemplateAddonFlags mirrors the spawn-flags read behind
// GameObject::Create (GameObject.cpp:336): the gameobject_template_addon
// flags for the entry, 0 when the row is absent. The gameObjectTemplateType
// twin, one column over.
func (s *Server) gameObjectTemplateAddonFlags(entry uint32) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var flags int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(flags, 0) FROM gameobject_template_addon WHERE entry = ? LIMIT 1", entry).Scan(&flags); err != nil || flags < 0 {
		return 0
	}
	return uint32(flags)
}

// gameObjectTemplateAddonFaction mirrors the spawn-faction read behind
// GameObject::Create (GameObject.cpp:336): the gameobject_template_addon
// faction for the entry, 0 when the row is absent. The
// gameObjectTemplateAddonFlags twin, one column over.
func (s *Server) gameObjectTemplateAddonFaction(entry uint32) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var faction int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(faction, 0) FROM gameobject_template_addon WHERE entry = ? LIMIT 1", entry).Scan(&faction); err != nil || faction < 0 {
		return 0
	}
	return uint32(faction)
}

// gameObjectAutoCloseDelay mirrors GameObjectTemplate::GetAutoCloseTime
// (GameObjectData.h:535-549): the per-type autoCloseTime field — door,
// button and transport data2, goober data3, areadamage data5, trap data6,
// every other type 0 — consumed as milliseconds. UseDoorOrButton is
// callable on any GO (Lua/SmartAI), so reading data2 unconditionally armed
// goobers/traps off the wrong column. Zero (or an unavailable
// DB/template) means no auto-close.
func (s *Server) gameObjectAutoCloseDelay(entry uint32, goType uint8) time.Duration {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	column := ""
	switch goType {
	case GameObjectTypeDoor, GameObjectTypeButton, GameObjectTypeTransport:
		column = "data2"
	case GameObjectTypeGoober:
		column = "data3"
	case GameObjectTypeAreaDamage:
		column = "data5"
	case GameObjectTypeTrap:
		column = "data6"
	default:
		return 0
	}
	var d int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE("+column+", 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&d); err != nil || d <= 0 {
		return 0
	}
	return time.Duration(d) * time.Millisecond
}

// gameObjectTemplateType mirrors the template-type read behind
// GameObject::IsTransport (GameObject.cpp): 0 on an unavailable DB/template.
func (s *Server) gameObjectTemplateType(entry uint32) uint8 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var t int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(type, 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&t); err != nil || t < 0 || t > 255 {
		return 0
	}
	return uint8(t)
}

// gameObjectTemplateCooldown mirrors GameObjectTemplate::GetCooldown
// (GameObjectData.h:582): trap.cooldown (data5) / goober.cooldown (data6),
// in seconds; 0 when the template has none.
func (s *Server) gameObjectTemplateCooldown(entry uint32, goType uint8) uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var col string
	switch goType {
	case GameObjectTypeTrap:
		col = "data5"
	case GameObjectTypeGoober:
		col = "data6"
	default:
		return 0
	}
	var d int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE("+col+", 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&d); err != nil || d <= 0 {
		return 0
	}
	return uint32(d)
}

// gameObjectTemplateGooberConsumable mirrors GameObjectTemplate::
// IsDespawnAtAction (GameObjectData.h:431) for goobers: goober.consumable
// (data5) != 0.
func (s *Server) gameObjectTemplateGooberConsumable(entry uint32) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	var d int64
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(data5, 0) FROM gameobject_template WHERE entry = ? LIMIT 1", entry).Scan(&d); err != nil || d <= 0 {
		return false
	}
	return true
}

// resetDoorOrButtonLocked mirrors GameObject::ResetDoorOrButton
// (GameObject.cpp:1422-1431); the caller must hold objectsMu. It is a no-op
// when the loot state is GO_READY or GO_JUST_DEACTIVATED (the C++ early-out;
// an unset loot state reads as GO_READY, the first-tick end state for doors
// — GameObject.cpp:545 flips NOT_READY to READY with no delay — so it
// early-outs too), never on the flag. Otherwise the
// flag is cleared and the spawn state (m_prevGoState, set once
// in GameObject::Create, GameObject.cpp:349) is restored. Go has no periodic
// GO Update tick to walk GO_JUST_DEACTIVATED -> GO_NOT_READY -> GO_READY
// (GameObject.cpp:776-860), so the reset lands the door at GO_READY directly
// — the C++ end state for a re-readying door — instead of stranding it
// mid-chain. It returns the values to broadcast.
func (s *Server) resetDoorOrButtonLocked(st *dynamicGameObjectState) (flags, bytes1 uint32, newState uint8, ok bool) {
	if st == nil || !st.LootStateSet || st.LootState == goLootStateReady || st.LootState == goLootStateJustDeactivated {
		return 0, 0, 0, false
	}
	st.Flags &^= goFlagInUse
	// m_cooldownTime = 0 (GameObject.cpp:1430): the reset cancels the
	// armed auto-close; without this a manual reset inside the window
	// left the timer to re-reset a later activation early.
	if st.AutoCloseTimer != nil {
		st.AutoCloseTimer.Stop()
		st.AutoCloseTimer = nil
	}
	st.State = st.SpawnState
	st.LootState = goLootStateReady
	st.LootStateSet = true
	st.LootStateUnitGUID = 0
	flags = st.Flags
	newState = st.State
	bytes1 = uint32(newState) | uint32(st.Type)<<8 | uint32(st.ArtKit)<<16 | uint32(st.AnimProgress)<<24
	return flags, bytes1, newState, true
}

// resetDoorOrButton is the unlocked ResetDoorOrButton twin for the spell
// Close/Rebuild/CloseAndLock arms.
func (s *Server) resetDoorOrButton(mapID, instanceID uint32, guid uint64) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	flags, bytes1, newState, ok := s.resetDoorOrButtonLocked(st)
	s.objectsMu.Unlock()
	if !ok {
		return
	}
	s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags, gameObjectBytes1: bytes1})
	s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnGOStateChange, uint32(newState))
	// SetLootState(GO_JUST_DEACTIVATED) (GameObject.cpp:1429), no unit.
	s.fireGameObjectLootStateChanged(mapID, instanceID, guid, goLootStateJustDeactivated, 0)
}

func (s *Server) scheduleGameObjectResetInInstance(mapID, instanceID uint32, guid uint64, delay time.Duration, restorePrev bool) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	state := s.gameObjectStateLocked(mapID, instanceID, guid)
	if state == nil {
		s.objectsMu.Unlock()
		return
	}
	if state.AutoCloseTimer != nil {
		state.AutoCloseTimer.Stop()
	}
	state.AutoCloseTimer = time.AfterFunc(delay, func() {
		// The pointer-identity check preserves the original semantics: a
		// replaced state object is not reset.
		s.objectsMu.Lock()
		current := s.gameObjectStateLocked(mapID, instanceID, guid)
		if current != state {
			s.objectsMu.Unlock()
			return
		}
		var flags uint32
		var newState uint8
		var bytes1 uint32
		hasBytes1 := false
		if restorePrev {
			var ok bool
			flags, bytes1, newState, ok = s.resetDoorOrButtonLocked(current)
			if !ok {
				s.objectsMu.Unlock()
				return
			}
			hasBytes1 = true
		} else {
			// GO_JUST_DEACTIVATED goober arm (GameObject.cpp:778-814): after
			// the (vacuous for pure goobers — m_unique_users is only ever
			// populated by the ritual arm) spell tail and the
			// lockId/autoCloseTime re-ready, a summoned GO (owner or spell
			// link) whose respawn timer is still live is DELETED, not
			// re-readied — the isSummonedAndExpired keep-alive only fires
			// when (owner || spellId) && m_respawnTime == 0, i.e. a
			// zero-duration summon. Go: delete when the GO carries an
			// owner/spell link AND an active DespawnTimer (the live
			// m_respawnTime twin); the zero-duration keep-alive keeps the
			// old re-ready behavior. Previously a spell-summoned goober
			// lingered after its auto-close instead of vanishing.
			if current != nil && (current.OwnerGUID != 0 || current.SpellID != 0) && current.DespawnTimer != nil {
				s.objectsMu.Unlock()
				s.despawnDynamicGameObjectInInstance(mapID, instanceID, guid)
				return
			}
			// GameObjectTemplate::IsDespawnAtAction (GameObjectData.h:431):
			// a consumable goober fails the GO_JUST_DEACTIVATED keep-alive
			// (GameObject.cpp:810) and despawns instead of re-readying —
			// the spider egg (consumable=1) vanishes at deactivation and
			// comes back on the scripted respawn scan, not on re-ready.
			// Gated on goober: chest.consumable shares the data5 column
			// but chests never reach this branch.
			if current.Type == GameObjectTypeGoober && s.gameObjectTemplateGooberConsumable(current.Entry) {
				s.objectsMu.Unlock()
				s.despawnDynamicGameObjectInInstance(mapID, instanceID, guid)
				return
			}
			// Goober reset twin: the C++ GO_JUST_DEACTIVATED update arm
			// (GameObject.cpp:797-798) re-readies the state when the
			// template carries a lockId or autoCloseTime; SetGoState marks
			// GAMEOBJECT_BYTES_1 dirty (GameObject.cpp:2407-2409), so the
			// READY flip is broadcast like the door/button reset above.
			current.State = GameObjectStateReady
			// GO_ACTIVATED arm (GameObject.cpp:710-714): IN_USE drops and
			// loot state walks JUST_DEACTIVATED -> READY (the events fire
			// below, collapsed into this tick).
			current.Flags &^= goFlagInUse
			current.LootState = goLootStateReady
			current.LootStateSet = true
			current.LootStateUnitGUID = 0
			bytes1 = uint32(current.State) | uint32(current.Type)<<8 | uint32(current.ArtKit)<<16 | uint32(current.AnimProgress)<<24
			hasBytes1 = true
		}
		flags = current.Flags
		newState = current.State
		s.objectsMu.Unlock()
		fields := map[int]uint32{gameObjectFlags: flags}
		if hasBytes1 {
			fields[gameObjectBytes1] = bytes1
		}
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, fields)
		// Eluna GAMEOBJECT_EVENT_ON_GO_STATE_CHANGED (event 10), fired from
		// GameObject::SetGoState (GameObject.cpp:2407).
		s.triggerGameObjectEvent(context.Background(), guid, scripting.GameObjectEventOnGOStateChange, uint32(newState))
		if restorePrev {
			// The cooldown-expiry ResetDoorOrButton's
			// SetLootState(GO_JUST_DEACTIVATED) leg (GameObject.cpp:1429).
			s.fireGameObjectLootStateChanged(mapID, instanceID, guid, goLootStateJustDeactivated, 0)
		} else {
			// Goober chain: SetLootState(GO_JUST_DEACTIVATED)
			// (GameObject.cpp:713) then SetLootState(GO_READY) (:816).
			s.fireGameObjectLootStateChanged(mapID, instanceID, guid, goLootStateJustDeactivated, 0)
			s.fireGameObjectLootStateChanged(mapID, instanceID, guid, goLootStateReady, 0)
		}
	})
	s.objectsMu.Unlock()
}

// scheduleGameObjectRespawn arms the static-GO respawn timer of the
// GO_JUST_DEACTIVATED Update arm (GameObject.cpp:832-859): after
// m_respawnDelayTime (script override, else abs(spawntimesecs)) the GO
// unhides and re-creates for standing observers. A zero delay stays
// hidden, like C++'s !m_respawnDelayTime return. Callers hide + despawn-
// anim first; summoned GOs delete instead and never reach here.
func (s *Server) scheduleGameObjectRespawn(goState *dynamicGameObjectState) {
	if s == nil || goState == nil || s.dismissTemporaryGameObject(goState) {
		return
	}
	var respawnDelay int64
	if goState.RespawnDelaySet {
		respawnDelay = int64(goState.RespawnDelaySec)
	} else if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(context.Background(),
			"SELECT COALESCE(spawntimesecs, 0) FROM gameobject WHERE guid = ? AND id = ? LIMIT 1",
			goState.LowGUID, goState.Entry).Scan(&respawnDelay)
		if respawnDelay < 0 {
			respawnDelay = -respawnDelay
		}
	}
	if respawnDelay <= 0 {
		return
	}
	// GameObject::SaveRespawnTime (GameObject.cpp:1237-1252) ->
	// Map::SaveRespawnTime SPAWN_TYPE_GAMEOBJECT: a spawned-by-default
	// static spawn persists its respawn time (type-1 row) so a restart
	// keeps it hidden until due. Runtime summons have no spawn id.
	at := time.Now().Add(time.Duration(respawnDelay) * time.Second)
	if !goState.IsRuntimeSpawn && !goState.NotSpawnedByDefault && goState.LowGUID != 0 {
		s.saveRespawnRow(context.Background(), spawnTypeGameObject, goState.LowGUID, at, goState.Map, goState.InstanceID)
	}
	s.armGameObjectRespawnTimer(goState, at)
}

// armGameObjectRespawnTimer is the timer half of
// scheduleGameObjectRespawn, split out so the startup load can arm
// the remaining time without re-saving the row (the startup arm of
// Map::SaveRespawnTime, Map.cpp:4478-4484). The fire path runs the
// Map::CheckRespawn (Map.cpp:3034-3121) gates in C++ order: inactive
// spawn group drops the respawn (row deleted, GO stays hidden), a
// pending linked master (GetLinkedRespawnTime, Map.cpp:4535-4550;
// linkTypes 2/3) defers to max(now, master)+urand(5,15) with the row
// re-saved, otherwise the row is consumed and the GO respawns.
func (s *Server) armGameObjectRespawnTimer(goState *dynamicGameObjectState, at time.Time) {
	mapID, instanceID, guid := goState.Map, goState.InstanceID, goState.GUID
	staticSpawn := !goState.IsRuntimeSpawn && goState.LowGUID != 0
	saveRow := staticSpawn && !goState.NotSpawnedByDefault
	delay := time.Until(at)
	if delay < 0 {
		delay = 0
	}
	s.objectsMu.Lock()
	if goState.RespawnTimer != nil {
		goState.RespawnTimer.Stop()
	}
	goState.RespawnAt = at
	goState.RespawnTimer = time.AfterFunc(delay, func() {
		s.objectsMu.Lock()
		st := s.gameObjectStateLocked(mapID, instanceID, guid)
		if st != nil {
			st.RespawnTimer = nil
			st.RespawnAt = time.Time{}
		}
		s.objectsMu.Unlock()
		spawnID := uint32(guid & 0x00FFFFFF)
		// Map::CheckRespawn (Map.cpp:3040-3044): a respawn coming due
		// while its spawn group is inactive is dropped without
		// rescheduling — the GO stays hidden until a group spawn.
		if s.spawnGroupHiddenFromSweep(context.Background(), mapID, instanceID, spawnTypeGameObject, spawnID) {
			if staticSpawn {
				s.deleteRespawnRow(context.Background(), spawnTypeGameObject, spawnID, mapID, instanceID)
			}
			return
		}
		if st != nil {
			if newAt, ok := s.gameObjectLinkedRespawnDeferral(context.Background(), spawnID, mapID, instanceID, time.Now()); ok {
				if saveRow {
					s.saveRespawnRow(context.Background(), spawnTypeGameObject, spawnID, newAt, mapID, instanceID)
				}
				s.armGameObjectRespawnTimer(st, newAt)
				return
			}
		}
		// The respawn info is consumed: DeleteRespawnInfo removes
		// the DB row.
		if staticSpawn {
			s.deleteRespawnRow(context.Background(), spawnTypeGameObject, spawnID, mapID, instanceID)
		}
		if staticSpawn && s.respawnPooledGameObject(context.Background(), mapID, instanceID, spawnID, guid) {
			return
		}
		s.setGameObjectHiddenInInstance(mapID, instanceID, guid, false)
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
		st.LootState = goLootStateReady
		st.LootStateSet = true
		st.LootStateUnitGUID = 0
		st.State = st.SpawnState
		snapshot := *st
		s.objectsMu.Unlock()
		// Respawn create reads the live record per observer
		// (UpdateObjectVisibility on the GO_JUST_DEACTIVATED arm).
		s.broadcastGameObjectCreateForState(&snapshot)
	})
	s.objectsMu.Unlock()
}

// gameObjectRespawnTime is GetGORespawnTime (Map.h:586-593) for one
// static spawn: the armed RespawnAt, zero when no respawn is pending.
func (s *Server) gameObjectRespawnTime(mapID, instanceID, spawnID uint32) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	if instanceID != 0 {
		for _, st := range s.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}] {
			if st != nil && st.LowGUID == spawnID && !st.IsRuntimeSpawn {
				return st.RespawnAt
			}
		}
		return time.Time{}
	}
	for _, st := range s.dynamicGameObjects {
		if st != nil && st.Map == mapID && st.InstanceID == 0 && st.LowGUID == spawnID && !st.IsRuntimeSpawn {
			return st.RespawnAt
		}
	}
	return time.Time{}
}

// creatureRespawnTime is GetCreatureRespawnTime (Map.h:586-593) for
// one spawn: the pending record's At, zero when none stands.
func (s *Server) creatureRespawnTime(mapID, instanceID, spawnID uint32) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if instanceID != 0 {
		if respawn, ok := s.instanceCreatureRespawns[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}][spawnID]; ok {
			return respawn.At
		}
		return time.Time{}
	}
	if respawn, ok := s.creatureRespawns[spawnID]; ok && respawn.Map == mapID {
		return respawn.At
	}
	return time.Time{}
}

// gameObjectLinkedRespawnDeferral is the gameobject-dependent half of
// Map::CheckRespawn's linked arm (Map.cpp:3088-3104 via
// GetLinkedRespawnTime :4535-4550): linkType 2 (GO->GO) reads the
// master's GetGORespawnTime, linkType 3 (GO->creature) its
// GetCreatureRespawnTime; a pending master defers to
// max(now, master)+urand(5,15), a self-link to now+WEEK.
func (s *Server) gameObjectLinkedRespawnDeferral(ctx context.Context, spawnID, mapID, instanceID uint32, now time.Time) (time.Time, bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return time.Time{}, false
	}
	var linkedGuid uint32
	var linkType uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT linkedGuid, linkType FROM linked_respawn WHERE guid = ? AND linkType IN (2, 3) LIMIT 1", spawnID).Scan(&linkedGuid, &linkType); err != nil || linkedGuid == 0 {
		return time.Time{}, false
	}
	if linkType == 2 && linkedGuid == spawnID {
		return now.Add(7 * 24 * time.Hour), true
	}
	var masterAt time.Time
	if linkType == 2 {
		masterAt = s.gameObjectRespawnTime(mapID, instanceID, linkedGuid)
	} else {
		masterAt = s.creatureRespawnTime(mapID, instanceID, linkedGuid)
	}
	if masterAt.IsZero() {
		return time.Time{}, false
	}
	base := now
	if masterAt.After(now) {
		base = masterAt
	}
	return base.Add(time.Duration(5+rand.Intn(11)) * time.Second), true
}

// gameObjectRespawnPending is the gameobject half of the Map respawn-map
// count (Map.cpp:3398): a scheduleGameObjectRespawn timer still armed.
func (s *Server) gameObjectRespawnPending(mapID, instanceID uint32, guid uint64) bool {
	if s == nil {
		return false
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	return st != nil && st.RespawnTimer != nil
}

// cancelGameObjectRespawn is RemoveRespawnTime for one gameobject
// spawn: the pending respawn timer drops and DeleteRespawnInfo
// removes its type-1 DB row.
func (s *Server) cancelGameObjectRespawn(mapID, instanceID uint32, guid uint64) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	if st := s.gameObjectStateLocked(mapID, instanceID, guid); st != nil && st.RespawnTimer != nil {
		st.RespawnTimer.Stop()
		st.RespawnTimer = nil
		st.RespawnAt = time.Time{}
	}
	s.objectsMu.Unlock()
	s.deleteRespawnRow(context.Background(), spawnTypeGameObject, uint32(guid&0x00FFFFFF), mapID, instanceID)
}

// loadGameObjectRespawnTimes is the SPAWN_TYPE_GAMEOBJECT half of
// Map::LoadRespawnTimes (Map.cpp:4497-4525) via the startup arm of
// SaveRespawnTime: type-1 rows hide their static spawn and arm the
// remaining time, without re-saving the row. A zero time seeds
// nothing (the delete arm; the row stays), a past-due row arms a
// zero-delay timer so the CheckRespawn group/linked gates still run
// (C++ loads the info and CheckRespawn drops or defers it), and a
// row whose spawn no longer exists is ignored. Runs beside loadCreatureRespawnTimes
// at the first world tick.
func (s *Server) loadGameObjectRespawnTimes(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT spawnId, respawnTime, mapId, instanceId FROM respawn WHERE type = 1 ORDER BY spawnId")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spawnID, respawnTime, mapID, instanceID int64
		if err := rows.Scan(&spawnID, &respawnTime, &mapID, &instanceID); err != nil || spawnID <= 0 || respawnTime == 0 {
			continue
		}
		var entry int64
		if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM gameobject WHERE guid = ? AND map = ?", spawnID, mapID).Scan(&entry); err != nil || entry <= 0 {
			continue
		}
		at := time.Unix(respawnTime, 0)
		guid := gameObjectGUID(uint32(spawnID), uint32(entry))
		if s.gameObjectRespawnPending(uint32(mapID), uint32(instanceID), guid) {
			continue
		}
		state := s.gameObjectState(uint32(mapID), uint32(instanceID), guid)
		if state == nil {
			state = s.materializeStaticGameObjectState(uint32(mapID), uint32(instanceID), guid)
		}
		if state == nil {
			continue
		}
		s.setGameObjectHiddenInInstance(uint32(mapID), uint32(instanceID), guid, true)
		s.armGameObjectRespawnTimer(state, at)
	}
}

func (s *Server) setGameObjectHiddenInInstance(mapID, instanceID uint32, guid uint64, hidden bool) {
	if s == nil || instanceID == 0 {
		s.setGameObjectHidden(guid, hidden)
		return
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	s.objectsMu.Lock()
	if s.instanceHiddenGameObjects == nil {
		s.instanceHiddenGameObjects = make(map[instanceAdmissionKey]map[uint64]struct{})
	}
	if s.instanceHiddenGameObjects[key] == nil {
		s.instanceHiddenGameObjects[key] = make(map[uint64]struct{})
	}
	if hidden {
		s.instanceHiddenGameObjects[key][guid] = struct{}{}
	} else {
		delete(s.instanceHiddenGameObjects[key], guid)
		if len(s.instanceHiddenGameObjects[key]) == 0 {
			delete(s.instanceHiddenGameObjects, key)
		}
	}
	s.objectsMu.Unlock()
}

func (s *Server) isGameObjectHiddenInInstance(mapID, instanceID uint32, guid uint64) bool {
	if s == nil {
		return false
	}
	s.objectsMu.RLock()
	hidden := false
	if instanceID == 0 {
		_, hidden = s.hiddenGameObjects[guid]
	}
	if scoped := s.instanceHiddenGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]; scoped != nil {
		_, hiddenInInstance := scoped[guid]
		hidden = hidden || hiddenInInstance
	}
	hidden = hidden || s.gameObjectAwaitingTemporarySpawnLocked(mapID, instanceID, guid)
	s.objectsMu.RUnlock()
	return hidden || s.spawnPooledOut(spawnTypeGameObject, guid)
}

// gameObjectPositionInInstance returns the live dynamic GO position for the
// visibility-set fan-out below. GameObject::SendCustomAnim
// (GameObject.cpp:2097) and WorldObject::SendObjectDeSpawnAnim
// (Object.cpp:1826) both use SendMessageToSet(true) = the GO's visibility
// set, and WorldObject::BuildUpdate (Object.cpp:3620) builds values updates
// "for all visible players" — so all four instance helpers center on the GO
// instead of the whole instance. Unknown GUIDs keep the old instance-wide
// fan-out so no recipient is dropped for an unlocated GO.
func (s *Server) gameObjectPositionInInstance(mapID, instanceID uint32, guid uint64) (float32, float32, float32, uint32, bool) {
	if s == nil {
		return 0, 0, 0, 0, false
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		return 0, 0, 0, 0, false
	}
	return st.X, st.Y, st.Z, st.PhaseMask, true
}

// gameObjectVisibilityRange is WorldObject::GetVisibilityRange
// (Object.cpp:1534-1542) for a game object: the Large/Infinite
// override wins, then far-visible reads MAX_VISIBILITY_DISTANCE,
// else the map range — the radius SendMessageToSet fans out over.
func (s *Server) gameObjectVisibilityRange(mapID, instanceID uint32, guid uint64) float64 {
	if s == nil {
		return 0
	}
	s.objectsMu.RLock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	var entry uint32
	var goType uint8
	farVisible := false
	if st != nil {
		entry, goType, farVisible = st.Entry, st.Type, st.FarVisible
	}
	s.objectsMu.RUnlock()
	if st != nil {
		return s.gameObjectVisibilityRangeForState(mapID, entry, goType, farVisible)
	}
	return s.visibilityRangeForMap(mapID)
}

// gameObjectVisibilityRangeForState is gameObjectVisibilityRange for a
// state already captured (despawn paths delete the state before the
// SendObjectDeSpawnAnim fan-out, so the lookup form would miss).
func (s *Server) gameObjectVisibilityRangeForState(mapID, entry uint32, goType uint8, farVisible bool) float64 {
	if override, ok := gameObjectVisibilityOverride(goType, s.gameObjectTemplateLarge(entry, goType)); ok {
		return override
	}
	if farVisible {
		return maxVisibilityDistance
	}
	return s.visibilityRangeForMap(mapID)
}

func (s *Server) broadcastToVisibleSetForGameObject(opcode uint16, payload []byte, mapID, instanceID uint32, guid uint64) {
	if x, y, z, phase, ok := s.gameObjectPositionInInstance(mapID, instanceID, guid); ok {
		s.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, x, y, z, s.gameObjectVisibilityRange(mapID, instanceID, guid), phase)
		return
	}
	s.broadcastToInstance(mapID, instanceID, opcode, payload, nil)
}

func (s *Server) gameObjectPositionOnMap(mapID uint32, guid uint64) (instanceID uint32, x, y, z float32, phase uint32, ok bool) {
	if s == nil {
		return 0, 0, 0, 0, 0, false
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	if st := s.dynamicGameObjects[guid]; st != nil && st.Map == mapID {
		return st.InstanceID, st.X, st.Y, st.Z, st.PhaseMask, true
	}
	for key, states := range s.instanceGameObjects {
		if key.MapID != mapID {
			continue
		}
		if st := states[guid]; st != nil {
			return key.InstanceID, st.X, st.Y, st.Z, st.PhaseMask, true
		}
	}
	return 0, 0, 0, 0, 0, false
}

func (s *Server) broadcastToVisibleSetForGameObjectOnMap(opcode uint16, payload []byte, mapID uint32, guid uint64) {
	if instanceID, x, y, z, phase, ok := s.gameObjectPositionOnMap(mapID, guid); ok {
		s.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, x, y, z, s.gameObjectVisibilityRange(mapID, instanceID, guid), phase)
		return
	}
	s.broadcastToMap(mapID, opcode, payload)
}

func (s *Server) broadcastGameObjectCustomAnimInInstance(mapID, instanceID uint32, guid uint64, anim uint32) {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(anim)
	s.broadcastToVisibleSetForGameObject(uint16(protocol.OpcodeSMSG_GAMEOBJECT_CUSTOM_ANIM), buf.Bytes(), mapID, instanceID, guid)
}

func (s *Server) broadcastGameObjectResetStateInInstance(mapID, instanceID uint32, guid uint64) {
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	s.broadcastToVisibleSetForGameObject(uint16(protocol.OpcodeSMSG_GAMEOBJECT_RESET_STATE), buf.Bytes(), mapID, instanceID, guid)
}

func (s *Server) broadcastGameObjectDespawnInInstance(mapID, instanceID uint32, guid uint64) {
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	s.broadcastToVisibleSetForGameObject(uint16(protocol.OpcodeSMSG_GAMEOBJECT_DESPAWN_ANIM), buf.Bytes(), mapID, instanceID, guid)
}

// buildGameObjectValuesPacket builds one SMSG_UPDATE_OBJECT values
// block carrying only the given fields, the wire half of
// GameObject::BuildValuesUpdate (GameObject.cpp:2538-2619).
func buildGameObjectValuesPacket(guid uint64, fields map[int]uint32, compressionLevel int) *protocol.Packet {
	values := make([]uint32, gameObjectValuesCount)
	mask := protocol.NewUpdateMask(gameObjectValuesCount)
	for index, value := range fields {
		if index < 0 || index >= gameObjectValuesCount {
			continue
		}
		values[index] = value
		_ = mask.Set(index)
	}
	block := protocol.NewBuffer(64 + len(fields)*4)
	block.WriteU8(protocol.UpdateValues)
	block.WritePackedGUID(guid)
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index := 0; index < gameObjectValuesCount; index++ {
		if mask.Has(index) {
			block.WriteU32(values[index])
		}
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(block.Bytes())
	packet, err := updates.BuildPacket(compressionLevel)
	if err != nil {
		return nil
	}
	return packet
}

// broadcastGameObjectValuesUpdateInInstance mirrors the values-update half of
// the runtime GameObject field writes (e.g. GameObject::ApplyModFlag,
// GameObject::SetGoArtKit): an SMSG_UPDATE_OBJECT values block carrying only
// the changed fields. Go previously never updated GO fields at runtime
// (flags/artkit only rode the create block), so flag and artkit arms had no
// client-visible path.
//
// BuildValuesUpdate is per-target (GameObject.cpp:2538-2619), so with a
// live state record each recipient gets its own block: GAMEOBJECT_DYNAMIC
// recomputed for the observer (the quest dyn-flags switch,
// GameObject.cpp:2564-2600; it is UF_FLAG_DYNAMIC and rides every values
// block, Object.cpp:496), and a groupLootRules chest's GAMEOBJECT_FLAGS
// forced in with the LOCKED|NOT_SELECTABLE arm for non-allowed observers
// (forcedFlags, GameObject.cpp:2543; flags arm :2602-2610). A transport's
// pathProgress word is not resolvable from the live state, so transport
// types keep the caller's map with no forced dynamic, as before. Without
// a live record the old single-payload broadcast stands (dynamic forced
// to the create block's 0xFFFF0000, unknown-GUID instance-wide fan-out).
func (s *Server) broadcastGameObjectValuesUpdateInInstance(mapID, instanceID uint32, guid uint64, fields map[int]uint32) {
	if s == nil || len(fields) == 0 {
		return
	}
	var st dynamicGameObjectState
	found := false
	s.objectsMu.RLock()
	if live := s.gameObjectStateLocked(mapID, instanceID, guid); live != nil {
		st = *live
		found = true
	}
	s.objectsMu.RUnlock()
	if !found {
		if _, ok := fields[gameObjectDynamic]; !ok {
			copied := make(map[int]uint32, len(fields)+1)
			for index, value := range fields {
				copied[index] = value
			}
			copied[gameObjectDynamic] = 0xFFFF0000
			fields = copied
		}
		if packet := buildGameObjectValuesPacket(guid, fields, s.compressionLevel()); packet != nil {
			s.broadcastToVisibleSetForGameObject(packet.Opcode, packet.Payload.Bytes(), mapID, instanceID, guid)
		}
		return
	}
	transport := st.Type == GameObjectTypeTransport || st.Type == GameObjectTypeMOTransport
	// forcedFlags (GameObject.cpp:2543): chest && groupLootRules
	// (data15) && HasLootRecipient. The template read is skipped
	// unless a recipient is set, the only case either flags leg
	// can fire.
	var groupLootRules uint32
	if st.Type == GameObjectTypeChest && (st.LootRecipientGUID != 0 || st.LootRecipientGroupID != 0) {
		groupLootRules = s.loadGameObjectTemplateData(context.Background(), st.Entry)[15]
	}
	forcedFlags := st.Type == GameObjectTypeChest && groupLootRules != 0 &&
		(st.LootRecipientGUID != 0 || st.LootRecipientGroupID != 0)
	_, callerDynamic := fields[gameObjectDynamic]
	callerFlags, callerHasFlags := fields[gameObjectFlags]
	s.fanOutGameObjectValuesUpdateByViewer(mapID, instanceID, &st, func(viewer *session) *protocol.Packet {
		perViewer := make(map[int]uint32, len(fields)+2)
		for index, value := range fields {
			perViewer[index] = value
		}
		if !callerDynamic && !transport {
			isGM := viewer.player != nil && (viewer.player.ExtraFlags&playerExtraGMOn != 0 || viewer.player.PlayerFlags&playerFlagGM != 0)
			dynFlags := s.gameObjectQuestDynFlags(context.Background(), viewer, st.Entry, st.Type, mapID, instanceID, guid, isGM)
			perViewer[gameObjectDynamic] = 0xFFFF0000 | uint32(dynFlags)
		}
		if callerHasFlags || forcedFlags {
			base := callerFlags
			if !callerHasFlags {
				base = st.Flags
			}
			perViewer[gameObjectFlags] = gameObjectChestFlagsForObserver(base, st.Type, groupLootRules,
				st.LootRecipientGUID, st.LootRecipientGroupID, viewer.playerGUID, viewer.groupID)
		}
		return buildGameObjectValuesPacket(guid, perViewer, s.compressionLevel())
	})
}

// gameObjectSpawnFromState is the create-block field set of a live
// GO record: BuildCreateUpdateBlockForPlayer reads the live values
// (state, artkit, anim progress, flags, display, faction, owner,
// rotations), so every create broadcast builds from the record at
// send time, never a schedule-time capture.
func gameObjectSpawnFromState(st *dynamicGameObjectState) gameObjectSpawn {
	return gameObjectSpawn{
		GUID:           st.LowGUID,
		OwnerGUID:      st.OwnerGUID,
		Entry:          st.Entry,
		Map:            st.Map,
		X:              st.X,
		Y:              st.Y,
		Z:              st.Z,
		Orientation:    st.Orientation,
		RotationX:      dynLocalRotation(st)[0],
		RotationY:      dynLocalRotation(st)[1],
		RotationZ:      dynLocalRotation(st)[2],
		RotationW:      dynLocalRotation(st)[3],
		State:          st.State,
		AnimProgress:   st.AnimProgress,
		ArtKit:         st.ArtKit,
		Type:           st.Type,
		DisplayID:      st.DisplayID,
		Size:           st.Size,
		Flags:          st.Flags,
		Faction:        st.Faction,
		PhaseMask:      st.PhaseMask,
		ParentRotation: dynParentRotation(st),
		Level:          st.Level,
	}
}

// broadcastGameObjectCreateForState is the per-observer create
// broadcast of GameObject::AddToWorld ->
// UpdateObjectVisibilityOnCreate: each recipient's block is built
// for that observer (BuildValuesUpdate, GameObject.cpp:2538-2618 —
// quest dyn flags and the groupLootRules chest forced-flags), and
// the recipient set runs the CanSeeOrDetect legs the grid sweep
// runs: server-only spell focus never streams (IsNeverVisible,
// GameObject.cpp:1256-1264), phase gate with GM seers passing,
// visibility-range distance from the seer viewpoint with the
// transport/destructible-building/owner always-visible bypass
// (IsAlwaysVisibleFor, GameObject.cpp:1267-1290; the
// friendly-to-owner leg has no twin, as on the sweep), and the trap
// stealth/invisibility detect leg. The single-packet fan-out this
// replaces sent DynFlags 0 and unmasked chest flags to a flat
// map-range set.
func (s *Server) broadcastGameObjectCreateForState(st *dynamicGameObjectState) {
	if s == nil || st == nil {
		return
	}
	ctx := context.Background()
	if st.Type == GameObjectTypeSpellFocus && s.loadGameObjectTemplateData(ctx, st.Entry)[3] == 1 {
		return
	}
	var groupLootRules uint32
	if st.Type == GameObjectTypeChest && (st.LootRecipientGUID != 0 || st.LootRecipientGroupID != 0) {
		groupLootRules = s.loadGameObjectTemplateData(ctx, st.Entry)[15]
	}
	var trapStealthed, trapInvisible int64
	if st.Type == GameObjectTypeTrap {
		trapStealthed, trapInvisible = s.gameObjectTemplateTrapStealthInvisible(ctx, st.Entry)
	}
	sourcePhase := st.PhaseMask
	if sourcePhase == 0 {
		sourcePhase = 1
	}
	radius := s.gameObjectVisibilityRangeForState(st.Map, st.Entry, st.Type, st.FarVisible)
	base := gameObjectSpawnFromState(st)
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != st.Map || target.player.InstanceID != st.InstanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		viewer := target.sess
		isGM := viewer.player.ExtraFlags&playerExtraGMOn != 0 || viewer.player.PlayerFlags&playerFlagGM != 0
		if !isGM && sourcePhase&viewer.currentPlayerPhaseMask() == 0 {
			continue
		}
		ownerSeer := st.OwnerGUID != 0 && st.OwnerGUID == viewer.playerGUID
		if st.Type != GameObjectTypeTransport && st.Type != GameObjectTypeDestructibleBuilding && !ownerSeer {
			rx, ry := target.x, target.y
			if vx, vy, _, ok := s.seerDeliveryPosition(st.Map, st.InstanceID, target.guid, target.farsight); ok {
				rx, ry = vx, vy
			}
			if math.Hypot(float64(rx-st.X), float64(ry-st.Y)) > radius {
				continue
			}
		}
		if st.Type == GameObjectTypeTrap && !s.playerCanDetectGameObject(viewer, *viewer.player, st.X, st.Y, st.Z, st.Type, trapStealthed, trapInvisible, 0, 0, st.OwnerGUID) {
			continue
		}
		spawn := base
		spawn.Flags = gameObjectChestFlagsForObserver(spawn.Flags, st.Type, groupLootRules,
			st.LootRecipientGUID, st.LootRecipientGroupID, viewer.playerGUID, viewer.groupID)
		spawn.DynFlags = s.gameObjectQuestDynFlags(ctx, viewer, st.Entry, st.Type, st.Map, st.InstanceID, st.GUID, isGM)
		updates := protocol.NewUpdateData()
		updates.AddUpdateBlock(buildGameObjectUpdate(spawn, true))
		if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
			_ = viewer.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
}

// fanOutGameObjectValuesUpdateByViewer delivers a per-viewer values
// packet to exactly the recipient set broadcastToVisibleSetForGameObject
// reaches for a located GO — broadcastToSetWithinFromPhase's selection
// (authed, worldReady, same map/instance, phase gate, seer/farsight
// position, 2D visibility-range distance) — with only the payload
// varying per recipient, the fanOutCreatureValuesUpdateByViewer shape.
func (s *Server) fanOutGameObjectValuesUpdateByViewer(mapID, instanceID uint32, st *dynamicGameObjectState, packetFor func(viewer *session) *protocol.Packet) {
	sourcePhase := st.PhaseMask
	if sourcePhase == 0 {
		sourcePhase = 1
	}
	radius := s.gameObjectVisibilityRangeForState(mapID, st.Entry, st.Type, st.FarVisible)
	s.sessionsMu.RLock()
	targets := make([]seerRecipient, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, seerRecipient{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, x: target.player.X, y: target.player.Y, z: target.player.Z})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if sourcePhase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		// BuildUpdate's accumulator reaches the body and its
		// shared-vision viewers as a union (Object.cpp:3550-3618), so
		// either position in range qualifies — seer does not replace
		// body here. Distance is 2D (GridNotifiers.cpp:261).
		if math.Hypot(float64(target.x-st.X), float64(target.y-st.Y)) > radius {
			vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, target.guid, target.farsight)
			if !ok || math.Hypot(float64(vx-st.X), float64(vy-st.Y)) > radius {
				continue
			}
		}
		if packet := packetFor(target.sess); packet != nil {
			_ = target.sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
}

// broadcastGameObjectBytes1InInstance pushes the recomputed GAMEOBJECT_BYTES_1
// dword (state | type<<8 | artkit<<16 | animprogress<<24, gameobjects.go) after
// a runtime state/artkit change such as the Destroy or UseArtKit activate
// arms, which have no dedicated anim packet.
func (s *Server) broadcastGameObjectBytes1InInstance(mapID, instanceID uint32, guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	var bytes1 uint32
	found := false
	s.objectsMu.Lock()
	if st := s.gameObjectStateLocked(mapID, instanceID, guid); st != nil {
		bytes1 = uint32(st.State) | uint32(st.Type)<<8 | uint32(st.ArtKit)<<16 | uint32(st.AnimProgress)<<24
		found = true
	}
	s.objectsMu.Unlock()
	if found {
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectBytes1: bytes1})
	}
}

// setGameObjectArtKit mirrors GameObject::SetGoArtKit (GameObject.cpp:1448):
// byte 2 of GAMEOBJECT_BYTES_1 on the live GO, pushed as a values update. A
// static DB spawn gains its live state on the write (the applyGameObjectFlag
// materialization): the UseArtKit spell arms target static GOs, and the
// previous live-state-only write dropped on the floor for exactly them. The
// C++ spawn-data write (data->artKit, GameObject.cpp:1451-1453) has no Go
// spawn-data store; the materialized record carries the kit for the GO's
// live lifetime.
func (s *Server) setGameObjectArtKit(mapID, instanceID uint32, guid uint64, kit uint8) {
	if s == nil || guid == 0 {
		return
	}
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	st.ArtKit = kit
	s.objectsMu.Unlock()
	s.broadcastGameObjectBytes1InInstance(mapID, instanceID, guid)
}

// applyGameObjectFlag mirrors GameObject::ApplyModFlag(GAMEOBJECT_FLAGS, flag,
// apply): it flips the bit on the live GO state and pushes the flags field to
// clients. A static DB spawn gains its live state on its first flag write,
// the setGameObjectStateInInstance materialization: the spell
// EffectActivateObject lock/unlock arms (spells.go, boss_ai.go) target
// static instance doors, and used to drop on the floor for exactly them.
func (s *Server) applyGameObjectFlag(mapID, instanceID uint32, guid uint64, flag uint32, set bool) {
	if s == nil || guid == 0 {
		return
	}
	var flags uint32
	found := false
	s.objectsMu.Lock()
	st := s.gameObjectStateLocked(mapID, instanceID, guid)
	if st == nil {
		s.objectsMu.Unlock()
		if s.materializeStaticGameObjectState(mapID, instanceID, guid) == nil {
			return
		}
		s.objectsMu.Lock()
		st = s.gameObjectStateLocked(mapID, instanceID, guid)
		if st == nil {
			s.objectsMu.Unlock()
			return
		}
	}
	old := st.Flags
	if set {
		st.Flags |= flag
	} else {
		st.Flags &^= flag
	}
	flags = st.Flags
	found = flags != old
	s.objectsMu.Unlock()
	if found {
		s.broadcastGameObjectValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{gameObjectFlags: flags})
	}
}

func (s *Server) despawnDynamicGameObjectInInstance(mapID, instanceID uint32, guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	// Resolved before deletion: the ev13 fire below runs after the map
	// delete, when a fresh resolve would always miss.
	goObj := s.serverLuaGameObject(context.Background(), guid)
	despawnRadius := s.gameObjectVisibilityRange(mapID, instanceID, guid)
	if s.gameObjectState(mapID, instanceID, guid) != nil {
		s.fireGameObjectDeleteStateEvents(mapID, instanceID, guid, goObj)
	}
	s.objectsMu.Lock()
	var x, y, z float32
	var phase uint32
	state := s.gameObjectStateLocked(mapID, instanceID, guid)
	if state != nil {
		if state.AutoCloseTimer != nil {
			state.AutoCloseTimer.Stop()
		}
		if state.DespawnTimer != nil {
			state.DespawnTimer.Stop()
		}
		if state.RespawnTimer != nil {
			state.RespawnTimer.Stop()
			state.RespawnTimer = nil
			state.RespawnAt = time.Time{}
		}
		if instanceID == 0 {
			delete(s.dynamicGameObjects, guid)
		} else {
			key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
			delete(s.instanceGameObjects[key], guid)
			if len(s.instanceGameObjects[key]) == 0 {
				delete(s.instanceGameObjects, key)
			}
		}
	}
	if state != nil {
		x, y, z = state.X, state.Y, state.Z
		phase = state.PhaseMask
	}
	s.objectsMu.Unlock()
	if state == nil {
		// Delete on a static DB spawn that was never materialized:
		// C++ still removes it from the map; the hide-set is that
		// removal (the Lua RemoveFromWorld arm's precedent), else
		// the sweep re-streams the row. Runtime GUIDs match no DB
		// row, so hiding one is harmless.
		s.setGameObjectHiddenInInstance(mapID, instanceID, guid, true)
		s.broadcastGameObjectDespawnInInstance(mapID, instanceID, guid)
		// RemoveFromMap destroys regardless of materialization
		// (Map.cpp:1040-1041); with no state position the destroy
		// rides the same instance-wide fallback as the anim above
		// (client no-op where the object was never created).
		s.broadcastDestroyObjectInstanceWide(mapID, instanceID, guid)
		return
	}
	if !state.IsRuntimeSpawn {
		// Static DB spawn: record delete alone lets the sweep
		// re-stream the row; hide-set is the RemoveFromWorld twin.
		s.setGameObjectHiddenInInstance(mapID, instanceID, guid, true)
	}
	// Unit::RemoveGameObject (Unit.cpp:5233-5240): the m_ObjectSlot
	// holding this GO's GUID is cleared on the owner. The sweep paths
	// (spellid overload, RemoveAllGameObjects) clear the owner link
	// before the despawn, so this stays silent there, matching C++.
	s.clearGameObjectOwnerSlot(state.OwnerGUID, guid, mapID, instanceID)
	// Unit::RemoveGameObject (Unit.cpp:5243-5252): removing a game object
	// created by a spell first strips the creating spell's auras from the
	// owner (RemoveAurasDueToSpell, AURA_REMOVE_BY_DEFAULT, any caster),
	// then releases the owner's infinity cooldown via SendCooldownEvent
	// when the spell is cooldown-started-on-event. The strip itself fires
	// SendCooldownEvent through Aura::_UnapplyForTarget
	// (SpellAuras.cpp:611-613) while the aura is active, so C++ fires the
	// event twice in that case and once when it is not; Go previously
	// fired only the explicit arm and left the aura standing. The
	// creature-owner twin strips through removeCreatureAuraWithMode,
	// whose Leg-3 release fires only for a live player caster session —
	// C++ fires into the creature's own SpellHistory there, which Go does
	// not model. The recast arm in handleEffectSummonObject nulls the
	// spell id before despawning, so a same-spell recast never strips or
	// releases here.
	s.stripGameObjectOwnerSpell(mapID, instanceID, state.OwnerGUID, state.SpellID)
	s.despawnDynamicGameObjectInInstance(mapID, instanceID, state.LinkedTrapGUID)
	// SMSG_FISH_ESCAPED fires only for fishing bobbers, on the uncaught
	// bite-timeout arm (GameObject.cpp:577-592: FISHINGNODE with the owner
	// link still live and the catch never handled) — never for other owned
	// runtime GOs (rituals, slot summons).
	if state.Type == GameObjectTypeFishingNode && state.OwnerGUID != 0 && !state.FishingHandled {
		if owner := s.findSessionByGUID(state.OwnerGUID); owner != nil {
			_ = owner.write(uint16(protocol.OpcodeSMSG_FISH_ESCAPED), nil, true)
		}
	}
	// The state was deleted above, so the lookup-based despawn twin would
	// always miss and fall back instance-wide — fan out from the captured
	// coordinates instead (SendObjectDeSpawnAnim, Object.cpp:1826).
	s.broadcastGameObjectDespawnAt(mapID, instanceID, guid, x, y, z, phase, despawnRadius)
	s.broadcastDestroyObjectAt(mapID, instanceID, guid, x, y, z, phase)
	// Eluna WORLD_EVENT_ON_DELETE_GAMEOBJECT (32): same Delete /
	// DespawnOrUnsummon twin as the world despawn path above, fired
	// with the same pre-delete object. C++ order is 32 at queue time,
	// then 13 at RemoveFromWorld — so 32 fires first here, then 13
	// (previously this path fired 13 before 32).
	if goObj != nil && s.Features != nil && s.Features.Scripts != nil {
		_, _ = s.Features.Scripts.TriggerServerEvent(context.Background(), scripting.ServerEventDeleteGameObject, goObj)
	}
	// Eluna GAMEOBJECT_EVENT_ON_REMOVE (event 13), fired from
	// GameObject::RemoveFromWorld (GameObject.cpp:244): (event, gameobject).
	// Only dynamic despawns have a live server-side object — static template
	// GOs are per-client update packets, so their map removal has no Go
	// counterpart. The object is the pre-delete resolve above: the lookup
	// maps no longer contain it here, so a fresh resolve would always miss
	// and the event would never fire.
	if goObj != nil {
		s.triggerGameObjectEventWithObject(context.Background(), goObj, uint32((guid>>24)&0x00FFFFFF), scripting.GameObjectEventOnRemove)
	}
}
