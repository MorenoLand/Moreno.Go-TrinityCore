package world

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"sync"
)

// poolPool is the pool_members.type of a pool inside a pool; the two lower values are the spawn types.
const poolPool uint8 = 2

type poolObject struct {
	id     uint32
	chance float32
}

// poolGroup is PoolGroup<T>: the members of one kind in one pool.
type poolGroup struct{ explicit, equal []poolObject }

// poolSpawn is the spawn row behind a pooled creature or gameobject.
type poolSpawn struct {
	worldGUID    uint64
	mapID, phase uint32
	x, y, z      float32
	entry        uint32
}

// poolChange is one queued world change. A spawn that is only forgotten was not in the world and just loses its respawn time.
type poolChange struct {
	kind            uint8
	id              uint32
	despawn, forget bool
}

// poolManager is PoolMgr with its ActivePoolData. The maps are indexed by member kind; world changes are queued under mu and run by flush after it is released.
type poolManager struct {
	server     *Server
	mu         sync.RWMutex
	limits     map[uint32]uint32
	groups     [3]map[uint32]*poolGroup
	memberOf   [3]map[uint32]uint32
	spawns     [2]map[uint32]poolSpawn
	active     [2]map[uint32]struct{}
	spawned    map[uint32]uint32
	eventPools map[int64][]uint32
	eventsInit bool
	changes    []poolChange
}

func newPoolManager(s *Server) *poolManager {
	m := &poolManager{server: s, limits: map[uint32]uint32{}, spawned: map[uint32]uint32{}, eventPools: map[int64][]uint32{}}
	for kind := range m.groups {
		m.groups[kind], m.memberOf[kind] = map[uint32]*poolGroup{}, map[uint32]uint32{}
	}
	for kind := range m.spawns {
		m.spawns[kind], m.active[kind] = map[uint32]poolSpawn{}, map[uint32]struct{}{}
	}
	return m
}

// isActive is ActivePoolData::IsActiveObject (PoolMgr.cpp:36-54).
func (m *poolManager) isActive(kind uint8, id uint32) bool {
	if kind == poolPool {
		_, ok := m.spawned[id]
		return ok
	}
	_, ok := m.active[kind][id]
	return ok
}

// activate is ActivePoolData::ActivateObject (PoolMgr.cpp:56-75).
func (m *poolManager) activate(kind uint8, id, pool uint32) {
	if kind == poolPool {
		m.spawned[id] = 0
	} else {
		m.active[kind][id] = struct{}{}
	}
	m.spawned[pool]++
}

// deactivate is ActivePoolData::RemoveObject (PoolMgr.cpp:77-102).
func (m *poolManager) deactivate(kind uint8, id, pool uint32) {
	if kind == poolPool {
		delete(m.spawned, id)
	} else {
		delete(m.active[kind], id)
	}
	if count := m.spawned[pool]; count > 0 {
		m.spawned[pool] = count - 1
	} else {
		m.spawned[pool] = 0
	}
}

func (m *poolManager) addEntry(kind uint8, pool, id uint32, chance float32) {
	group := m.groups[kind][pool]
	if group == nil {
		group = &poolGroup{}
		m.groups[kind][pool] = group
	}
	object := poolObject{id: id, chance: float32(math.Abs(float64(chance)))}
	if object.chance != 0 && m.limits[pool] == 1 {
		group.explicit = append(group.explicit, object)
	} else {
		group.equal = append(group.equal, object)
	}
	m.memberOf[kind][id] = pool
}

// removeOneRelation is PoolGroup<Pool>::RemoveOneRelation (PoolMgr.cpp:234-253).
func (g *poolGroup) removeOneRelation(child uint32) {
	for _, list := range []*[]poolObject{&g.explicit, &g.equal} {
		for i, object := range *list {
			if object.id == child {
				*list = append((*list)[:i:i], (*list)[i+1:]...)
				break
			}
		}
	}
}

// checkPool is PoolMgr::CheckPool (PoolMgr.cpp:813-831).
func (m *poolManager) checkPool(pool uint32) bool {
	for kind := range m.groups {
		group := m.groups[kind][pool]
		if group == nil || len(group.equal) != 0 {
			continue
		}
		var chance float32
		for _, object := range group.explicit {
			chance += object.chance
		}
		if chance != 100 && chance != 0 {
			return false
		}
	}
	return true
}

// despawnObject is PoolGroup::DespawnObject (PoolMgr.cpp:135-167); a zero id despawns every active member.
func (m *poolManager) despawnObject(kind uint8, pool, id uint32, deleteRespawn bool) {
	group := m.groups[kind][pool]
	if group == nil {
		return
	}
	for _, list := range [][]poolObject{group.equal, group.explicit} {
		for _, object := range list {
			if !m.isActive(kind, object.id) {
				if deleteRespawn && kind != poolPool {
					m.changes = append(m.changes, poolChange{kind: kind, id: object.id, forget: true})
				}
				continue
			}
			if id != 0 && object.id != id {
				continue
			}
			if kind == poolPool {
				m.despawnPool(object.id, deleteRespawn)
			} else {
				m.changes = append(m.changes, poolChange{kind: kind, id: object.id, despawn: true, forget: deleteRespawn})
			}
			m.deactivate(kind, object.id, pool)
		}
	}
}

// spawnObject is PoolGroup::SpawnObject (PoolMgr.cpp:255-318). The trigger is still counted as spawned, so it is never rolled again itself.
func (m *poolManager) spawnObject(kind uint8, pool, trigger uint32) {
	group := m.groups[kind][pool]
	if group == nil || len(group.explicit)+len(group.equal) == 0 {
		return
	}
	count := int(int32(m.limits[pool] - m.spawned[pool]))
	if trigger != 0 {
		count++
	}
	if count > 0 {
		var rolled []poolObject
		if len(group.explicit) != 0 {
			roll := rand.Float32() * 100
			for _, object := range group.explicit {
				if roll -= object.chance; roll < 0 && !m.isActive(kind, object.id) {
					rolled = append(rolled, object)
					break
				}
			}
		}
		if len(rolled) == 0 {
			for _, object := range group.equal {
				if !m.isActive(kind, object.id) {
					rolled = append(rolled, object)
				}
			}
			rolled = randomResizePool(rolled, count)
		}
		for _, object := range rolled {
			m.activate(kind, object.id, pool)
			if kind == poolPool {
				m.spawnPool(object.id)
			} else {
				m.changes = append(m.changes, poolChange{kind: kind, id: object.id})
			}
		}
	}
	if trigger != 0 {
		m.despawnObject(kind, pool, trigger, false)
	}
}

// randomResizePool is Containers::RandomResize (Containers.h:77-98).
func randomResizePool(objects []poolObject, keep int) []poolObject {
	if len(objects) <= keep {
		return objects
	}
	kept := objects[:0]
	for i, left := 0, len(objects); left > 0; i, left = i+1, left-1 {
		if 1+rand.Intn(left) <= keep {
			kept = append(kept, objects[i])
			keep--
		}
	}
	return kept
}

// spawnPool is PoolMgr::SpawnPool (PoolMgr.cpp:770-775).
func (m *poolManager) spawnPool(pool uint32) {
	m.spawnObject(poolPool, pool, 0)
	m.spawnObject(spawnTypeGameObject, pool, 0)
	m.spawnObject(spawnTypeCreature, pool, 0)
}

// despawnPool is PoolMgr::DespawnPool (PoolMgr.cpp:778-795).
func (m *poolManager) despawnPool(pool uint32, deleteRespawn bool) {
	m.despawnObject(spawnTypeCreature, pool, 0, deleteRespawn)
	m.despawnObject(spawnTypeGameObject, pool, 0, deleteRespawn)
	m.despawnObject(poolPool, pool, 0, deleteRespawn)
}

// apply runs fn under the lock, then the world changes it queued.
func (m *poolManager) apply(ctx context.Context, fn func()) {
	m.mu.Lock()
	fn()
	changes := m.changes
	m.changes = nil
	m.mu.Unlock()
	for _, change := range changes {
		m.flush(ctx, change)
	}
}

// flush is Spawn1Object, Despawn1Object and RemoveRespawnTimeFromDB (PoolMgr.cpp:170-231, 321-425) on the base map; the next visibility sweep creates what became active.
func (m *poolManager) flush(ctx context.Context, change poolChange) {
	s, spawn := m.server, m.spawns[change.kind][change.id]
	if change.kind == spawnTypeCreature {
		if change.despawn && s.spawnGroupRemoveCreatureMotion(ctx, spawn.mapID, 0, spawn.worldGUID) == nil {
			s.spawnGroupDestroyAt(spawn.mapID, 0, spawn.worldGUID, spawn.x, spawn.y, spawn.z, spawn.phase)
		}
		if change.forget {
			s.spawnGroupClearCreatureRespawn(ctx, spawn.mapID, 0, change.id)
			s.deleteCreatureRespawnRow(ctx, change.id, spawn.mapID, 0)
		}
		return
	}
	if change.forget {
		s.cancelGameObjectRespawn(spawn.mapID, 0, spawn.worldGUID)
	}
	if change.despawn && !s.gameObjectRespawnPending(spawn.mapID, 0, spawn.worldGUID) {
		s.despawnDynamicGameObjectInInstance(spawn.mapID, 0, spawn.worldGUID)
	}
	if (change.despawn || change.forget) && !s.gameObjectRespawnPending(spawn.mapID, 0, spawn.worldGUID) {
		s.setGameObjectHiddenInInstance(spawn.mapID, 0, spawn.worldGUID, false)
	}
}

// respawnPooledCreature hands a due respawn to the pool, the last leg of Map::CheckRespawn (Map.cpp:3105-3117).
func (s *Server) respawnPooledCreature(ctx context.Context, mapID, instanceID, spawnID, health uint32) bool {
	if s.poolOf(spawnTypeCreature, spawnID) == 0 {
		return false
	}
	_, _ = s.WorldStore.DB.ExecContext(ctx, "UPDATE creature SET curhealth = ? WHERE guid = ?", health, spawnID)
	s.spawnGroupClearCreatureRespawn(ctx, mapID, instanceID, spawnID)
	s.deleteCreatureRespawnRow(ctx, spawnID, mapID, instanceID)
	if instanceID != 0 {
		s.spawnGroupRemoveCreatureMotion(ctx, mapID, instanceID, s.pools.spawns[spawnTypeCreature][spawnID].worldGUID)
	}
	return s.updatePool(ctx, spawnTypeCreature, spawnID)
}

// respawnPooledGameObject is the gameobject half of the same leg.
func (s *Server) respawnPooledGameObject(ctx context.Context, mapID, instanceID, spawnID uint32, guid uint64) bool {
	if !s.updatePool(ctx, spawnTypeGameObject, spawnID) {
		return false
	}
	if s.gameObjectState(mapID, instanceID, guid) != nil {
		s.despawnDynamicGameObjectInInstance(mapID, instanceID, guid)
	}
	s.setGameObjectHiddenInInstance(mapID, instanceID, guid, false)
	return true
}

// poolOf is PoolMgr::IsPartOfAPool for a creature or gameobject spawn.
func (s *Server) poolOf(kind uint8, spawnID uint32) uint32 {
	if s == nil || s.pools == nil {
		return 0
	}
	s.pools.mu.RLock()
	defer s.pools.mu.RUnlock()
	return s.pools.memberOf[kind][spawnID]
}

// updatePool is PoolMgr::UpdatePool (PoolMgr.cpp:836-843); it reports whether the spawn is pooled at all.
func (s *Server) updatePool(ctx context.Context, kind uint8, spawnID uint32) bool {
	pool := s.poolOf(kind, spawnID)
	if pool == 0 {
		return false
	}
	m := s.pools
	m.apply(ctx, func() {
		if mother := m.memberOf[poolPool][pool]; mother != 0 {
			m.spawnObject(poolPool, mother, pool)
		} else {
			m.spawnObject(kind, pool, spawnID)
		}
	})
	return true
}

// spawnPooledOut reports a pooled spawn that its pool has not picked.
func (s *Server) spawnPooledOut(kind uint8, worldGUID uint64) bool {
	if s == nil || s.pools == nil {
		return false
	}
	id := uint32(worldGUID & 0x00FFFFFF)
	s.pools.mu.RLock()
	defer s.pools.mu.RUnlock()
	spawn, pooled := s.pools.spawns[kind][id]
	return pooled && spawn.worldGUID == worldGUID && !s.pools.isActive(kind, id)
}

// spawnPoolsForEvent is the pool leg of GameEventSpawn and GameEventUnspawn (GameEventMgr.cpp:1334-1342, 1410-1419).
func (s *Server) spawnPoolsForEvent(ctx context.Context, event int64, spawn bool) {
	if s.pools == nil || len(s.pools.eventPools[event]) == 0 {
		return
	}
	s.pools.apply(ctx, func() {
		for _, pool := range s.pools.eventPools[event] {
			if spawn {
				s.pools.spawnPool(pool)
			} else {
				s.pools.despawnPool(pool, true)
			}
		}
	})
}

// initEventPools spawns the pools of inactive events once, as the first GameEventMgr::Update does (GameEventMgr.cpp:1130-1138).
func (s *Server) initEventPools(ctx context.Context, active map[int64]struct{}) {
	if s.pools == nil || s.pools.eventsInit {
		return
	}
	s.pools.eventsInit = true
	events := make([]int64, 0, len(s.pools.eventPools))
	for event := range s.pools.eventPools {
		if _, ok := active[-event]; event < 0 && !ok {
			events = append(events, event)
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i] > events[j] })
	for _, event := range events {
		s.spawnPoolsForEvent(ctx, event, true)
	}
}

// loadPools is PoolMgr::LoadFromDB (PoolMgr.cpp:444-738) with GameEventMgr's game_event_pool leg (GameEventMgr.cpp:919-962).
func (s *Server) loadPools(ctx context.Context) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	db, m := s.WorldStore.DB, newPoolManager(s)
	reject := func(message string, args ...any) {
		if s.Logger != nil {
			s.Logger.Error("pools: "+message, args...)
		}
	}
	rows, err := db.QueryContext(ctx, "SELECT entry, max_limit FROM pool_template")
	if err != nil {
		return
	}
	for rows.Next() {
		var entry, limit uint32
		if rows.Scan(&entry, &limit) == nil {
			m.limits[entry] = limit
		}
	}
	rows.Close()
	if len(m.limits) == 0 {
		return
	}
	for kind, query := range []string{
		"SELECT pm.spawnId, pm.poolSpawnId, pm.chance, COALESCE(c.id, 0), COALESCE(c.map, 0), COALESCE(c.phaseMask, 1), COALESCE(c.position_x, 0), COALESCE(c.position_y, 0), COALESCE(c.position_z, 0), 0 FROM pool_members AS pm LEFT JOIN creature AS c ON c.guid = pm.spawnId WHERE pm.type = 0 ORDER BY pm.spawnId",
		"SELECT pm.spawnId, pm.poolSpawnId, pm.chance, COALESCE(g.id, 0), COALESCE(g.map, 0), COALESCE(g.phaseMask, 1), COALESCE(g.position_x, 0), COALESCE(g.position_y, 0), COALESCE(g.position_z, 0), COALESCE(t.type, 0) FROM pool_members AS pm LEFT JOIN gameobject AS g ON g.guid = pm.spawnId LEFT JOIN gameobject_template AS t ON t.entry = g.id WHERE pm.type = 1 ORDER BY pm.spawnId",
	} {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			reject("members not loaded", "type", kind, "error", err)
			continue
		}
		for rows.Next() {
			var id, pool uint32
			var goType uint8
			var chance float32
			var spawn poolSpawn
			if err := rows.Scan(&id, &pool, &chance, &spawn.entry, &spawn.mapID, &spawn.phase, &spawn.x, &spawn.y, &spawn.z, &goType); err != nil {
				reject("member row skipped", "type", kind, "error", err)
				continue
			}
			_, known := m.limits[pool]
			switch {
			case spawn.entry == 0:
				reject("member spawn does not exist", "type", kind, "spawn", id, "pool", pool)
			case uint8(kind) == spawnTypeGameObject && goType != GameObjectTypeChest && goType != GameObjectTypeGoober && goType != GameObjectTypeFishingHole:
				reject("gameobject is not lootable", "spawn", id, "gameobject type", goType, "pool", pool)
			case !known:
				reject("pool is not in pool_template", "type", kind, "spawn", id, "pool", pool)
			case chance < 0 || chance > 100:
				reject("invalid chance", "type", kind, "spawn", id, "pool", pool, "chance", chance)
			default:
				spawn.worldGUID = creatureWorldGUID(id, spawn.entry)
				if uint8(kind) == spawnTypeGameObject {
					spawn.worldGUID = gameObjectGUID(id, spawn.entry)
				}
				m.spawns[kind][id] = spawn
				m.addEntry(uint8(kind), pool, id, chance)
			}
		}
		rows.Close()
	}
	if rows, err := db.QueryContext(ctx, "SELECT spawnId, poolSpawnId, chance FROM pool_members WHERE type = 2 ORDER BY spawnId"); err == nil {
		for rows.Next() {
			var child, mother uint32
			var chance float32
			if rows.Scan(&child, &mother, &chance) != nil {
				continue
			}
			_, motherKnown := m.limits[mother]
			_, childKnown := m.limits[child]
			switch {
			case !motherKnown || !childKnown:
				reject("pool is not in pool_template", "pool", child, "mother", mother)
			case mother == child:
				reject("pool includes itself", "pool", child)
			case chance < 0 || chance > 100:
				reject("invalid chance", "pool", child, "mother", mother, "chance", chance)
			default:
				m.addEntry(poolPool, mother, child, chance)
			}
		}
		rows.Close()
	}
	entries := make([]uint32, 0, len(m.limits))
	for entry := range m.limits {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i] < entries[j] })
	for _, entry := range entries {
		checked := map[uint32]struct{}{}
		for child := entry; ; {
			mother, ok := m.memberOf[poolPool][child]
			if !ok {
				break
			}
			checked[child] = struct{}{}
			if _, circular := checked[mother]; circular {
				reject("circular reference, last link removed", "pool", child, "mother", mother)
				m.groups[poolPool][mother].removeOneRelation(child)
				delete(m.memberOf[poolPool], child)
				break
			}
			child = mother
		}
	}
	inEvent := map[uint32]struct{}{}
	if rows, err := db.QueryContext(ctx, "SELECT pool_entry, eventEntry FROM game_event_pool ORDER BY pool_entry"); err == nil {
		for rows.Next() {
			var pool uint32
			var event int64
			if rows.Scan(&pool, &event) != nil {
				continue
			}
			inEvent[pool] = struct{}{}
			if !m.checkPool(pool) {
				reject("event pool chances do not sum to 100", "pool", pool, "event", event)
				continue
			}
			m.eventPools[event] = append(m.eventPools[event], pool)
		}
		rows.Close()
	}
	s.pools = m
	m.apply(ctx, func() {
		for _, entry := range entries {
			if _, ok := inEvent[entry]; ok {
				continue
			}
			mother := m.memberOf[poolPool][entry]
			if !m.checkPool(entry) {
				reject("chances do not sum to 100", "pool", entry, "mother", mother)
			} else if mother == 0 {
				m.spawnPool(entry)
			}
		}
	})
}
