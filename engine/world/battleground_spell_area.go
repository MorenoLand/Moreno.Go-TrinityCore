package world

// battlegroundSpellAllowed is Battleground::IsSpellAllowed (BattlegroundSA.cpp:1053-1068, BattlegroundIC.cpp:916-933).
func (s *session) battlegroundSpellAllowed(spellID uint32) bool {
	if view := battlegroundViewOf(s, 9); view != nil {
		switch spellID {
		case 60027: // Alliance Control Phase Shift
			return view.Attackers == 1
		case 60028: // Horde Control Phase Shift
			return view.Attackers == 0
		case bgSpellPreparation:
			return view.Phase == saWarmup || view.Phase == saSecondWarmup
		}
	}
	if view := battlegroundViewOf(s, 30); view != nil {
		switch controlled := uint8(icStateControlled + bgTeamIndex(sessionTeam(s))); spellID {
		case icSpellRefinery:
			return view.NodeStates[icNodeRefinery] == controlled
		case icSpellQuarry:
			return view.NodeStates[icNodeQuarry] == controlled
		}
	}
	return true
}

// spellAreaConditionsFit is the tail of SpellArea::IsFitToRequirements (SpellMgr.cpp:714-781): a battleground answers alone, otherwise the extra conditions decide.
func (s *session) spellAreaConditionsFit(spellID, zoneID, areaID uint32) bool {
	if s.enteredBattlegroundMap() != 0 {
		return s.battlegroundSpellAllowed(spellID)
	}
	return !spellAreaExtraConditionSpell(spellID) || s.spellAreaExtraConditionFits(spellID, zoneID, areaID)
}
