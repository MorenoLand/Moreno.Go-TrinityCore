package wotlk

// OverrideSpells returns the action-bar spells of an OverrideSpellData.dbc entry.
func (s *Store) OverrideSpells(id uint32) ([10]uint32, bool, error) {
	var spells [10]uint32
	file, err := s.File("OverrideSpellData")
	if err != nil {
		return spells, false, err
	}
	record, found := file.Find(id)
	if !found {
		return spells, false, nil
	}
	for i := range spells {
		if spells[i], err = record.Uint32(1 + i); err != nil {
			return spells, false, err
		}
	}
	return spells, true, nil
}
