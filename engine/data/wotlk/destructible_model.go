package wotlk

// DestructibleModelDataEntry mirrors TrinityCore DestructibleModelDataEntry
// (DBCStructure.h:582-600), the sDestructibleModelDataStore row
// GameObject::SetDestructibleState reads for the damaged/destroyed/
// rebuilding display ids (GameObject.cpp:2303-2306, 2335-2338, 2354-2357).
// DBC format: "nxxixxxixxxixxxixxx" (DBCfmt.h:50).
type DestructibleModelDataEntry struct {
	ID             uint32 // 0
	State1Wmo      uint32 // 3, damaged display id
	State2Wmo      uint32 // 7, destroyed display id
	State3Wmo      uint32 // 11, rebuilding display id
	RepairGroundFx uint32 // 15
}

// DestructibleModelData decodes a record from DestructibleModelData.dbc by ID.
func (s *Store) DestructibleModelData(id uint32) (DestructibleModelDataEntry, bool, error) {
	file, err := s.File("DestructibleModelData")
	if err != nil {
		return DestructibleModelDataEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return DestructibleModelDataEntry{}, false, nil
	}
	entryID, _ := record.Uint32(0)
	state1, _ := record.Uint32(3)
	state2, _ := record.Uint32(7)
	state3, _ := record.Uint32(11)
	repairFx, _ := record.Uint32(15)
	return DestructibleModelDataEntry{
		ID:             entryID,
		State1Wmo:      state1,
		State2Wmo:      state2,
		State3Wmo:      state3,
		RepairGroundFx: repairFx,
	}, true, nil
}
