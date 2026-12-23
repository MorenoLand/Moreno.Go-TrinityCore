package world

import (
	"context"
	"time"
)

// temporaryGameObjectKey names one map copy of a gameobject spawn that is not spawned by default.
type temporaryGameObjectKey struct {
	mapID, instanceID uint32
	guid              uint64
}

// loadNotSpawnedGameObjects banks every spawn with a negative spawntimesecs: LoadFromDB sets m_spawnedByDefault false (GameObject.cpp:1103-1115), so isSpawned() stays false until a script sets a respawn time.
func (s *Server) loadNotSpawnedGameObjects(ctx context.Context) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT guid, id FROM gameobject WHERE spawntimesecs < 0")
	if err != nil {
		return
	}
	defer rows.Close()
	spawns := make(map[uint64]struct{})
	for rows.Next() {
		var spawnID, entry int64
		if err := rows.Scan(&spawnID, &entry); err == nil && spawnID > 0 {
			spawns[gameObjectGUID(uint32(spawnID), uint32(entry))] = struct{}{}
		}
	}
	s.objectsMu.Lock()
	s.notSpawnedGameObjects = spawns
	s.objectsMu.Unlock()
}

// gameObjectAwaitingTemporarySpawn reports a not-spawned-by-default gameobject with no live respawn time; the locked form needs objectsMu.
func (s *Server) gameObjectAwaitingTemporarySpawn(mapID, instanceID uint32, guid uint64) bool {
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	return s.gameObjectAwaitingTemporarySpawnLocked(mapID, instanceID, guid)
}

func (s *Server) gameObjectAwaitingTemporarySpawnLocked(mapID, instanceID uint32, guid uint64) bool {
	if _, listed := s.notSpawnedGameObjects[guid]; !listed {
		return false
	}
	_, shown := s.shownGameObjects[temporaryGameObjectKey{mapID, instanceID, guid}]
	return !shown
}

// showTemporaryGameObject is SetRespawnTime on a gameobject that is not spawned by default (GameObject.cpp:1330-1336): visible until the time runs out.
func (s *Server) showTemporaryGameObject(st *dynamicGameObjectState, duration time.Duration) {
	key := temporaryGameObjectKey{st.Map, st.InstanceID, st.GUID}
	s.setGameObjectHiddenInInstance(st.Map, st.InstanceID, st.GUID, false)
	s.objectsMu.Lock()
	if s.shownGameObjects == nil {
		s.shownGameObjects = make(map[temporaryGameObjectKey]*time.Timer)
	}
	if previous := s.shownGameObjects[key]; previous != nil {
		previous.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(duration, func() { s.expireTemporaryGameObject(key, &timer) })
	s.shownGameObjects[key] = timer
	snapshot := *st
	s.objectsMu.Unlock()
	s.broadcastGameObjectCreateForState(&snapshot)
}

// expireTemporaryGameObject is the GO_READY timer arm into GO_JUST_DEACTIVATED for m_spawnedByDefault false (GameObject.cpp:553-620, 768-845); an object still in use waits for GO_READY.
func (s *Server) expireTemporaryGameObject(key temporaryGameObjectKey, timer **time.Timer) {
	s.objectsMu.Lock()
	if s.shownGameObjects[key] != *timer {
		s.objectsMu.Unlock()
		return
	}
	st := s.gameObjectStateLocked(key.mapID, key.instanceID, key.guid)
	if st == nil {
		delete(s.shownGameObjects, key)
		s.objectsMu.Unlock()
		return
	}
	if st.LootStateSet && st.LootState == goLootStateActivated {
		(*timer).Reset(time.Second)
		s.objectsMu.Unlock()
		return
	}
	goType, entry, anim, toggled := st.Type, st.Entry, st.AnimProgress > 0, st.State != GameObjectStateReady
	st.UseCount = 0
	s.objectsMu.Unlock()
	if toggled && (goType == GameObjectTypeDoor || goType == GameObjectTypeButton) {
		s.resetDoorOrButton(key.mapID, key.instanceID, key.guid)
	}
	s.setGameObjectLootState(key.mapID, key.instanceID, key.guid, goLootStateJustDeactivated, 0)
	atAction := s.gameObjectTemplateDespawnAtAction(entry, goType)
	if (goType == GameObjectTypeChest || goType == GameObjectTypeGoober) && !atAction {
		s.setGameObjectLootState(key.mapID, key.instanceID, key.guid, goLootStateReady, 0)
	} else {
		s.setGameObjectLootState(key.mapID, key.instanceID, key.guid, goLootStateNotReady, 0)
		if atAction || anim {
			s.broadcastGameObjectDespawnInInstance(key.mapID, key.instanceID, key.guid)
		}
	}
	s.dismissTemporaryGameObject(st)
}

// dismissTemporaryGameObject is the m_respawnTime = 0 + DestroyForNearbyPlayers leg (GameObject.cpp:832-845); it reports false for every other gameobject, which keeps its normal respawn.
func (s *Server) dismissTemporaryGameObject(st *dynamicGameObjectState) bool {
	key := temporaryGameObjectKey{st.Map, st.InstanceID, st.GUID}
	s.objectsMu.Lock()
	_, listed := s.notSpawnedGameObjects[st.GUID]
	if timer := s.shownGameObjects[key]; timer != nil {
		timer.Stop()
		delete(s.shownGameObjects, key)
	}
	s.objectsMu.Unlock()
	if !listed {
		return false
	}
	s.setGameObjectHiddenInInstance(st.Map, st.InstanceID, st.GUID, false)
	s.broadcastDestroyObjectInstanceWide(st.Map, st.InstanceID, st.GUID)
	return true
}

// despawnOrUnsummonGameObject is GameObject::DespawnOrUnsummon(delay) (GameObject.cpp:903-922); the pointer check drops a stale timer once an earlier despawn has replaced the object.
func (s *Server) despawnOrUnsummonGameObject(st *dynamicGameObjectState, delay time.Duration) {
	if delay > 0 {
		time.AfterFunc(delay, func() {
			if s.gameObjectState(st.Map, st.InstanceID, st.GUID) == st {
				s.despawnOrUnsummonGameObject(st, 0)
			}
		})
		return
	}
	mapID, instanceID, guid, spawnID := st.Map, st.InstanceID, st.GUID, st.LowGUID
	s.despawnDynamicGameObjectInInstance(mapID, instanceID, guid)
	if st.IsRuntimeSpawn || s.dismissTemporaryGameObject(st) || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	ctx := context.Background()
	defer s.updatePool(ctx, spawnTypeGameObject, spawnID)
	var respawnSecs int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(spawntimesecs, 0) FROM gameobject WHERE guid = ?", spawnID).Scan(&respawnSecs); err != nil || respawnSecs <= 0 || s.spawnGroupCompatModeFor(ctx, spawnTypeGameObject, spawnID, mapID, instanceID) {
		return
	}
	if fresh := s.materializeStaticGameObjectState(mapID, instanceID, guid); fresh != nil {
		s.setGameObjectRespawnDelay(mapID, instanceID, guid, int32(respawnSecs))
		s.scheduleGameObjectRespawn(fresh)
	}
}
