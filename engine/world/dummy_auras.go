package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// applyDummyAura runs the illusion and intro voice arms of AuraEffect::HandleAuraDummy (SpellAuraEffects.cpp:4387-4431, 4582-4606) on the aura's target.
func (s *session) applyDummyAura(ctx context.Context, spellID uint32, casterGUID uint64) {
	switch spellID {
	case 37096, 46354:
		caster := s.server.findSessionByGUID(casterGUID)
		if caster == nil || caster.player == nil {
			return
		}
		male, female := uint32(37093), uint32(37095)
		if spellID == 46354 {
			male, female = 46355, 46356
		}
		if caster.player.Gender == 1 {
			male = female
		}
		caster.castSpellDirect(ctx, male, s.playerGUID)
	case 58204:
		_ = s.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(14970), true)
	case 58205:
		_ = s.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(14971), true)
	}
}

// removeDummyAura runs the per-spell remove arms of the same handler (SpellAuraEffects.cpp:4474-4531, 4582-4606).
func (s *session) removeDummyAura(ctx context.Context, spellID uint32, mode auraRemoveMode) {
	if s.player == nil || s.server == nil {
		return
	}
	switch spellID {
	case 58204:
		s.castSpellDirect(ctx, 58205, s.playerGUID)
	case 58205:
		_ = s.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(14972), true)
	case 43681:
		if mode != auraRemoveByExpire || s.server.Data == nil {
			return
		}
		if entry, found, err := s.server.Data.Map(s.player.Map); err == nil && found && entry.IsBattleground() {
			s.handleLeaveBattlefield(ctx, nil, false, false)
		}
	case WGSpellTenacity:
		if triggered := s.server.tenacityHealingSpell(spellID); triggered != 0 {
			s.removeAura(triggered)
		}
	default:
		if cast := s.server.dummyAuraRemoveSpell(spellID, mode); cast != 0 {
			s.castSpellDirect(ctx, cast, s.playerGUID)
		}
	}
}

// removeCreatureDummyAura is the creature leg of removeDummyAura.
func (s *Server) removeCreatureDummyAura(ctx context.Context, key creatureAuraKey, spellID uint32, mode auraRemoveMode) {
	cast := s.dummyAuraRemoveSpell(spellID, mode)
	if cast == 0 {
		return
	}
	if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil {
		s.castCreatureSpellInternal(ctx, m, cast, key.GUID, true)
	}
}

// dummyAuraRemoveSpell returns the spell the target of a removed dummy aura casts on itself.
func (s *Server) dummyAuraRemoveSpell(spellID uint32, mode auraRemoveMode) uint32 {
	switch spellID {
	case 36730: // Flame Strike
		return 36731
	case 46308: // Burning Winds
		return 47287
	case 58600, 58730: // Restricted Flight Area
		if mode == auraRemoveByExpire {
			return 58601
		}
	case 52172, 60244, 61777: // Coyote Spirit, Blood Parrot, Summon Gargoyle: the amount is the spell
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(spellID); err == nil && found {
				return uint32(spell.Effects[0].CalcValueForLevel(spell, 1))
			}
		}
	}
	return 0
}
