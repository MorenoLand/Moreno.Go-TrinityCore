package wotlk

import "sort"

// PetLevelupSpell is one entry of a creature family's level-up spell list.
type PetLevelupSpell struct {
	Level uint32
	Spell uint32
}

// PetLevelupSpells lists a creature family's skill-line spells ordered by spell level (SpellMgr::LoadPetLevelupSpellMap, SpellMgr.cpp:2184-2245).
func (s *Store) PetLevelupSpells(familyID uint32) ([]PetLevelupSpell, error) {
	if familyID == 0 {
		return nil, nil
	}
	if cached, ok := s.petLevelup.Load(familyID); ok {
		return cached.([]PetLevelupSpell), nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return nil, err
	}
	record, found := file.Find(familyID)
	if !found {
		return nil, nil
	}
	var out []PetLevelupSpell
	for field := 5; field <= 6; field++ {
		skill, err := record.Uint32(field)
		if err != nil {
			return nil, err
		}
		if skill == 0 {
			continue
		}
		abilities, _, err := s.SkillLineAbilitiesForSkill(skill)
		if err != nil {
			return nil, err
		}
		for _, ability := range abilities {
			if ability.AcquireMethod != 2 {
				continue
			}
			spell, found, err := s.Spell(ability.Spell)
			if err != nil {
				return nil, err
			}
			if found && spell.SpellLevel != 0 {
				out = append(out, PetLevelupSpell{Level: spell.SpellLevel, Spell: spell.ID})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Level < out[j].Level })
	s.petLevelup.Store(familyID, out)
	return out, nil
}

// CreatureSpellData returns the four spells of a CreatureSpellData.dbc row (fields 1-4).
func (s *Store) CreatureSpellData(id uint32) ([4]uint32, bool, error) {
	var spells [4]uint32
	if id == 0 {
		return spells, false, nil
	}
	file, err := s.File("CreatureSpellData")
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

// SpellSummonsCreature reports whether any spell summons the entry through SPELL_EFFECT_SUMMON or SPELL_EFFECT_SUMMON_PET (SpellMgr.cpp:2337-2373).
func (s *Store) SpellSummonsCreature(entry uint32) (bool, error) {
	s.summonedOnce.Do(func() {
		file, err := s.File("Spell")
		if err != nil {
			s.summonedErr = err
			return
		}
		summoned := make(map[uint32]struct{})
		for index := 0; index < file.Records(); index++ {
			record, err := file.Record(index)
			if err != nil {
				s.summonedErr = err
				return
			}
			for i := 0; i < 3; i++ {
				if effect, _ := record.Uint32(71 + i); effect == 28 || effect == 56 {
					if misc, _ := record.Uint32(110 + i); misc != 0 {
						summoned[misc] = struct{}{}
					}
				}
			}
		}
		s.summonedEntries = summoned
	})
	if s.summonedErr != nil {
		return false, s.summonedErr
	}
	_, ok := s.summonedEntries[entry]
	return ok, nil
}
