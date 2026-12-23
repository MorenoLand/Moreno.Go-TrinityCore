package world

import "context"

// creatureModelInfo is one creature_model_info row as ObjectMgr::LoadCreatureModelInfo keeps it (ObjectMgr.cpp:1653-1690).
type creatureModelInfo struct {
	Gender      uint8
	OtherGender uint32
}

// modelInfo is ObjectMgr::GetCreatureModelInfo over the table read once.
func (s *Server) modelInfo(displayID uint32) (creatureModelInfo, bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || displayID == 0 {
		return creatureModelInfo{}, false
	}
	s.modelInfoOnce.Do(func() {
		s.modelInfos = make(map[uint32]creatureModelInfo)
		rows, err := s.WorldStore.DB.QueryContext(context.Background(), "SELECT DisplayID, COALESCE(Gender, 0), COALESCE(DisplayID_Other_Gender, 0) FROM creature_model_info")
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var id uint32
			var gender int64
			var info creatureModelInfo
			if rows.Scan(&id, &gender, &info.OtherGender) != nil {
				continue
			}
			if gender >= 0 && gender <= 2 {
				info.Gender = uint8(gender)
			}
			s.modelInfos[id] = info
		}
	})
	info, ok := s.modelInfos[displayID]
	return info, ok
}

// motionGender is Unit::GetGender for a creature: the gender of its display model (Unit.cpp:10605-10606). The caller holds motionMu.
func (s *Server) motionGender(m *creatureMotion) uint8 {
	if info, ok := s.modelInfo(m.DisplayID); ok {
		return info.Gender
	}
	return m.DisplayGender
}
