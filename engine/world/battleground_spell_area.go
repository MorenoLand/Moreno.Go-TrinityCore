package world

// setSAPhase moves Strand of the Ancients to a status and attacking team; the copy on the server is readable while sa.mu is held.
func (s *Server) setSAPhase(sa *saBattlegroundState, status uint8, attackers uint32) {
	sa.Status, sa.Attackers = status, attackers
	s.saPhase.Store(uint32(status)<<8 | attackers)
}

// battlegroundSpellAllowed is Battleground::IsSpellAllowed (BattlegroundSA.cpp:1053-1068, BattlegroundIC.cpp:916-933).
func (s *session) battlegroundSpellAllowed(mapID, spellID uint32) bool {
	switch {
	case mapID == SAMapID:
		phase := s.server.saPhase.Load()
		status, attackers := uint8(phase>>8), phase&0xFF
		switch spellID {
		case 60027: // Alliance Control Phase Shift
			return attackers == SATeamHorde
		case 60028: // Horde Control Phase Shift
			return attackers == SATeamAlliance
		case 44521: // Preparation
			return status == SAStatusWarmup || status == SAStatusSecondWarmup
		}
	case mapID == ICMapID && (spellID == 68719 || spellID == 68720):
		node, state := ICNodeRefinery, ICNodeStateControlledA
		if spellID == 68720 {
			node = ICNodeQuarry
		}
		if !isAllianceRace(s.player.Race) {
			state = ICNodeStateControlledH
		}
		s.server.icMu.RLock()
		ic := s.server.icState[mapID]
		s.server.icMu.RUnlock()
		if ic == nil {
			return false
		}
		ic.mu.Lock()
		defer ic.mu.Unlock()
		return ic.Nodes[node].State == state
	}
	return true
}

// spellAreaConditionsFit is the tail of SpellArea::IsFitToRequirements (SpellMgr.cpp:714-781): a battleground answers alone, otherwise the extra conditions decide.
func (s *session) spellAreaConditionsFit(spellID, zoneID, areaID uint32) bool {
	if mapID := s.enteredBattlegroundMap(); mapID != 0 {
		return s.battlegroundSpellAllowed(mapID, spellID)
	}
	return !spellAreaExtraConditionSpell(spellID) || s.spellAreaExtraConditionFits(spellID, zoneID, areaID)
}
