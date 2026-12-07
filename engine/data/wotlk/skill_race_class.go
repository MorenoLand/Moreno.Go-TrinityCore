package wotlk

const (
	SkillRangeLanguage uint8 = iota
	SkillRangeLevel
	SkillRangeMono
	SkillRangeRank
	SkillRangeNone
)

const SkillFlagAlwaysMaxValue uint32 = 0x10

// SkillFlagUnlearnable mirrors SKILL_FLAG_UNLEARNABLE (DBCEnums.h:376): the
// skill can be unlearned via CMSG_UNLEARN_SKILL (SkillHandler.cpp:99).
const SkillFlagUnlearnable uint32 = 0x20
const skillLineCategoryProfession int32 = 11

func isProfessionOrRidingSkill(skillID uint32, category int32) bool {
	switch skillID {
	case 129, 185, 356, 762:
		return true
	}
	return category == skillLineCategoryProfession
}

type SkillRaceClassInfoEntry struct {
	SkillID     uint32
	RaceMask    uint32
	ClassMask   uint32
	Flags       uint32
	SkillTierID uint32
}

func (s *Store) loadSkillRaceClassInfo() {
	file, err := s.File("SkillRaceClassInfo")
	if err != nil {
		s.srciErr = err
		return
	}
	result := make(map[uint32][]SkillRaceClassInfoEntry, file.Records())
	for index := 0; index < file.Records(); index++ {
		record, recordErr := file.Record(index)
		if recordErr != nil {
			continue
		}
		skillID, skillErr := record.Uint32(1)
		raceMask, raceErr := record.Uint32(2)
		classMask, classErr := record.Uint32(3)
		flags, flagsErr := record.Uint32(4)
		skillTierID, tierErr := record.Uint32(6)
		if skillErr == nil && raceErr == nil && classErr == nil && flagsErr == nil && tierErr == nil && skillID != 0 {
			result[skillID] = append(result[skillID], SkillRaceClassInfoEntry{SkillID: skillID, RaceMask: raceMask, ClassMask: classMask, Flags: flags, SkillTierID: skillTierID})
		}
	}
	s.srciMap = result
}

func (s *Store) SkillRaceClassInfo(skillID uint32, race, class uint8) (SkillRaceClassInfoEntry, bool, error) {
	s.srciOnce.Do(s.loadSkillRaceClassInfo)
	if s.srciErr != nil {
		return SkillRaceClassInfoEntry{}, false, s.srciErr
	}
	raceMask, classMask := uint32(0), uint32(0)
	if race > 0 && race <= 32 {
		raceMask = 1 << (race - 1)
	}
	if class > 0 && class <= 32 {
		classMask = 1 << (class - 1)
	}
	for _, entry := range s.srciMap[skillID] {
		if (entry.RaceMask == 0 || entry.RaceMask&raceMask != 0) && (entry.ClassMask == 0 || entry.ClassMask&classMask != 0) {
			return entry, true, nil
		}
	}
	return SkillRaceClassInfoEntry{}, false, nil
}

func (s *Store) SkillRangeType(skillID uint32, race, class uint8) (uint8, bool, error) {
	entry, found, err := s.SkillRaceClassInfo(skillID, race, class)
	if err != nil || !found {
		return SkillRangeNone, found, err
	}
	if entry.SkillTierID != 0 {
		tiers, tierErr := s.File("SkillTiers")
		if tierErr != nil {
			return SkillRangeNone, false, tierErr
		}
		if _, tierFound := tiers.Find(entry.SkillTierID); tierFound {
			return SkillRangeRank, true, nil
		}
	}
	if skillID == 776 {
		return SkillRangeMono, true, nil
	}
	file, fileErr := s.File("SkillLine")
	if fileErr != nil {
		return SkillRangeNone, false, fileErr
	}
	record, recordFound := file.Find(skillID)
	if !recordFound {
		return SkillRangeNone, false, nil
	}
	category, categoryErr := record.Int32(1)
	if categoryErr != nil {
		return SkillRangeNone, false, categoryErr
	}
	if category == 8 {
		return SkillRangeMono, true, nil
	}
	if category == 10 {
		return SkillRangeLanguage, true, nil
	}
	return SkillRangeLevel, true, nil
}

func (s *Store) IsProfessionOrRidingSkill(skillID uint32) (bool, error) {
	if s == nil {
		return false, nil
	}
	if isProfessionOrRidingSkill(skillID, 0) {
		return true, nil
	}
	file, err := s.File("SkillLine")
	if err != nil {
		return false, err
	}
	record, found := file.Find(skillID)
	if !found {
		return false, nil
	}
	category, err := record.Int32(1)
	if err != nil {
		return false, err
	}
	return isProfessionOrRidingSkill(skillID, category), nil
}

func (s *Store) SkillStep(skillID uint32, race, class uint8, max uint16) (uint16, bool, error) {
	entry, found, err := s.SkillRaceClassInfo(skillID, race, class)
	if err != nil || !found {
		return 0, found, err
	}
	if entry.SkillTierID == 0 {
		return 0, true, nil
	}
	file, fileErr := s.File("SkillTiers")
	if fileErr != nil {
		return 0, false, fileErr
	}
	record, recordFound := file.Find(entry.SkillTierID)
	if !recordFound {
		return 0, true, nil
	}
	// Player::_LoadSkills (Player.cpp:25233-25242) compares
	// skillTier->Value[skillStep] with skillStep stuck at 0 — only
	// Value[0] is ever tested, so the step is 1 when the max equals the
	// first tier value and 0 otherwise. (The loop reads as if it meant
	// Value[i]; the port follows C++ as written.)
	value, valueErr := record.Uint32(17)
	if valueErr == nil && value == uint32(max) {
		return 1, true, nil
	}
	return 0, true, nil
}

func (s *Store) SkillTierValue(skillID uint32, race, class uint8, rank uint16) (uint16, bool, error) {
	if rank == 0 || rank > 16 {
		return 0, false, nil
	}
	entry, found, err := s.SkillRaceClassInfo(skillID, race, class)
	if err != nil || !found || entry.SkillTierID == 0 {
		return 0, found, err
	}
	file, err := s.File("SkillTiers")
	if err != nil {
		return 0, false, err
	}
	record, found := file.Find(entry.SkillTierID)
	if !found {
		return 0, false, nil
	}
	value, err := record.Uint32(16 + int(rank))
	if err != nil || value > uint32(^uint16(0)) {
		return 0, false, err
	}
	return uint16(value), true, nil
}
