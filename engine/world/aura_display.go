package world

import "context"

// setOverrideSpells mirrors AuraEffect::HandleAuraOverrideSpells (SpellAuraEffects.cpp:4976-5004): the aura swaps in the client's override action bar and lends its spells.
func (s *session) setOverrideSpells(overrideID uint32, apply bool) {
	if s == nil || s.player == nil || s.server == nil || !s.worldReady.Load() {
		return
	}
	s.player.OverrideSpellID = 0
	if apply {
		s.player.OverrideSpellID = uint16(overrideID)
	}
	if s.server.Data == nil {
		return
	}
	spells, found, err := s.server.Data.OverrideSpells(overrideID)
	if err != nil || !found {
		return
	}
	for _, spellID := range spells {
		if apply {
			s.addTemporaryShapeshiftSpell(spellID)
		} else {
			s.removeTemporaryShapeshiftSpell(spellID)
		}
	}
}

// unitDisplayID is Unit::GetDisplayId for a player or creature.
func (s *Server) unitDisplayID(mapID, instanceID uint32, guid uint64) (uint32, bool) {
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return mirrorImageCreatorDisplayID(sess, sess.player), true
	}
	m := s.findCreatureMotion(mapID, instanceID, guid)
	if m == nil {
		return 0, false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return m.DisplayID, true
}

// applyCloneCaster mirrors the apply leg of AuraEffect::HandleAuraCloneCaster (SpellAuraEffects.cpp:2149-2160) for a player.
func (s *session) applyCloneCaster(ctx context.Context, casterGUID uint64) {
	if s == nil || s.player == nil || s.server == nil || casterGUID == s.playerGUID {
		return
	}
	displayID, ok := s.server.unitDisplayID(s.player.Map, s.player.InstanceID, casterGUID)
	if !ok {
		return
	}
	s.player.TransformDisplayID, s.player.TransformDisplayIDSet = displayID, true
	s.setPlayerDisplayGender(ctx, s.player, displayID)
	s.player.UnitFlags2 |= unitFlag2MirrorImage
}

// removeCloneCaster mirrors the remove leg (SpellAuraEffects.cpp:2161-2165) for a player.
func (s *session) removeCloneCaster(ctx context.Context) {
	if s == nil || s.player == nil {
		return
	}
	s.setNativeDisplay(ctx, s.player)
	s.player.UnitFlags2 &^= unitFlag2MirrorImage
}

// setCreatureCloneCaster runs both legs of AuraEffect::HandleAuraCloneCaster for a creature.
func (s *Server) setCreatureCloneCaster(ctx context.Context, key creatureAuraKey, casterGUID uint64, apply bool) {
	if s == nil || casterGUID == key.GUID {
		return
	}
	m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if m == nil {
		return
	}
	displayID, ok := uint32(0), true
	if apply {
		if displayID, ok = s.unitDisplayID(key.Map, key.InstanceID, casterGUID); !ok {
			return
		}
	}
	s.motionMu.Lock()
	if apply {
		m.UnitFlags2 |= unitFlag2MirrorImage
	} else {
		displayID = m.NativeDisplayID
		m.UnitFlags2 &^= unitFlag2MirrorImage
	}
	flags := m.UnitFlags2
	s.motionMu.Unlock()
	setCreatureDisplayID(ctx, s, m, displayID)
	s.broadcastCreatureValuesUpdateInInstance(key.Map, key.InstanceID, key.GUID, map[int]uint32{unitFieldFlags2: flags})
}
