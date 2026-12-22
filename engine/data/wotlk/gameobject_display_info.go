package wotlk

// GameObjectDisplayInfoEntry mirrors TrinityCore
// GameObjectDisplayInfoEntry (DBCStructure.h:741-749), the
// sGameObjectDisplayInfoStore row GameObject::IsAtInteractDistance
// reads for the GeoBox containment test (GameObject.cpp:2738-2758).
// DBC format: "nsxxxxxxxxxxffffffx" (DBCfmt.h:60).
type GameObjectDisplayInfoEntry struct {
	ID        uint32     // 0
	GeoBoxMin [3]float32 // 12-14
	GeoBoxMax [3]float32 // 15-17
}

// GameObjectDisplayInfo decodes a record from
// GameObjectDisplayInfo.dbc by ID.
func (s *Store) GameObjectDisplayInfo(id uint32) (GameObjectDisplayInfoEntry, bool, error) {
	if id == 0 {
		return GameObjectDisplayInfoEntry{}, false, nil
	}
	file, err := s.File("GameObjectDisplayInfo")
	if err != nil {
		return GameObjectDisplayInfoEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return GameObjectDisplayInfoEntry{}, false, nil
	}
	entry := GameObjectDisplayInfoEntry{}
	entry.ID, _ = record.Uint32(0)
	for i := range entry.GeoBoxMin {
		entry.GeoBoxMin[i], _ = record.Float32(12 + i)
		entry.GeoBoxMax[i], _ = record.Float32(15 + i)
	}
	return entry, true, nil
}
