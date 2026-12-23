package world

import "github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"

// friendlyAuraCaster reports a caster other than the target itself that is friendly to it, the split AuraApplication::_InitFlags makes (SpellAuras.cpp:134).
func (s *Server) friendlyAuraCaster(casterGUID, targetGUID uint64, mapID, instanceID uint32) bool {
	if s == nil || casterGUID == 0 || casterGUID == targetGUID {
		return false
	}
	if caster := s.findSessionByGUID(casterGUID); caster != nil {
		return s.playerFriendlyToTarget(caster, targetGUID)
	}
	caster := s.findCreatureMotion(mapID, instanceID, casterGUID)
	return caster != nil && s.creatureFriendlyToTarget(caster, targetGUID)
}

// auraPositivity returns the buff flag of an application (SpellAuras.cpp:127-163) and whether its hit skips diminishing and duration mods (Spell.cpp:2812-2826).
func auraPositivity(spell wotlk.Spell, effectMask uint8, friendly bool) (flag, hit bool) {
	anyPositive, anyNegative := false, false
	for i := range spell.Effects {
		if effectMask&(1<<uint(i)) != 0 {
			anyPositive, anyNegative = anyPositive || spell.IsPositiveEffect(i), anyNegative || !spell.IsPositiveEffect(i)
		}
	}
	if friendly {
		return anyPositive, true
	}
	return !anyNegative, !anyNegative
}
