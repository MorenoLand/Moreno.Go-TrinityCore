package world

import "context"

// This file bridges AuraEffect::HandleAuraModSkill
// (SpellAuraEffects.cpp:2559-2574): SPELL_AURA_MOD_SKILL (30) adds a
// temporary skill bonus and SPELL_AURA_MOD_SKILL_TALENT (98) a permanent
// one via Player::ModifySkillBonus (Player.cpp:6024-6041) — a no-op when
// the player hasn't learned the skill. The bonus folds into
// playerSkillTotalValue (Player::GetSkillValue, Player.cpp:6240-6255) and
// the PLAYER_SKILL_INFO bonus word, packed MAKE_SKILL_BONUS(t, p) style:
// temp bonus low, permanent high.
//
// Documented delta: the SKILL_DEFENSE (95) arm's UpdateDefenseBonusesMod
// leg (SpellAuraEffects.cpp:2572-2573) runs through the stats rebuild:
// every site that moves a defense bonus (aura apply/remove/amount-change
// here, defense skill gains in aura_state.go, the level-up and max-skills
// paths in player_state.go) refreshes dodge/parry/block via
// calculatePlayerStats, which reads the live total defense value.
func (s *session) auraTouchesSkillBonus(aura *activeAura) bool {
	return aura != nil && (s.activeAuraHasEffect(aura, spellAuraModSkill) || s.activeAuraHasEffect(aura, spellAuraModSkillTalent))
}

func (s *session) playerHasSkill(skillID uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	for _, sk := range s.player.Skills {
		if uint32(sk.Skill) == skillID {
			return true
		}
	}
	return false
}

// applySkillBonusArms walks the aura record's masked effects; sign is +1
// on apply and -1 on remove, matching ModifySkillBonus's
// apply ? points : -points (SpellAuraEffects.cpp:2570).
func (s *session) applySkillBonusArms(aura *activeAura, sign int32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || aura == nil {
		return
	}
	sp, found, err := s.server.Data.Spell(aura.SpellID)
	if err != nil || !found {
		return
	}
	for index, effect := range sp.Effects {
		if aura.EffectMask&(1<<uint(index)) == 0 {
			continue
		}
		var talent bool
		switch effect.Aura {
		case spellAuraModSkill:
		case spellAuraModSkillTalent:
			talent = true
		default:
			continue
		}
		skillID := uint32(effect.MiscValue)
		if !s.playerHasSkill(skillID) {
			continue
		}
		var amount int32
		if index < len(aura.Amounts) {
			amount = aura.Amounts[index]
		}
		if talent {
			if s.skillTalentBonus == nil {
				s.skillTalentBonus = make(map[uint32]int32)
			}
			s.skillTalentBonus[skillID] += sign * amount
		} else {
			if s.skillTempBonus == nil {
				s.skillTempBonus = make(map[uint32]int32)
			}
			s.skillTempBonus[skillID] += sign * amount
		}
	}
}

// refreshSkillBonusForAuraAmountChange mirrors AuraEffect::ChangeAmount's
// (SpellAuraEffects.cpp:662-690) two-phase HandleAuraModSkill dance on a
// live aura whose amounts change without a remove/re-apply: the old amounts
// leave first (apply=false, -points), then the new amounts land
// (apply=true, +points). Callers run it around the single mutation that
// rewrites the aura's amounts; the pre-mutation mask/amounts feed the -1
// leg and the post-mutation mask/amounts feed the +1 leg, so a mask
// widening (steal carry) or a rescale (stack change) both converge. The
// legs are no-ops for non-skill effects and for skills not yet learned
// (applySkillBonusArms' own gates), so no pre-check is needed here.
// It reports whether the caller must run updateDefenseStats once castMu is
// released.
func (s *session) refreshSkillBonusForAuraAmountChange(aura *activeAura, mutate func()) bool {
	if s == nil || aura == nil {
		mutate()
		return false
	}
	s.applySkillBonusArms(aura, -1)
	mutate()
	s.applySkillBonusArms(aura, 1)
	return s.player != nil && s.auraTouchesDefenseBonus(aura)
}

// updateDefenseStats recomputes the stats a defense skill bonus feeds. It locks castMu.
func (s *session) updateDefenseStats() {
	_ = s.calculatePlayerStats(context.Background(), s.player)
	s.sendPlayerUpdate()
}

// reapplySkillBonusAuras mirrors the SetSkill add arm (Player.cpp:6195-6210):
// the bonus word starts at 0 and every live SPELL_AURA_MOD_SKILL (30) /
// SPELL_AURA_MOD_SKILL_TALENT (98) effect for this skill re-applies once.
// It exists because applySkillBonusArms only credits an aura when it
// applies, gated on the skill already being known, so an aura active
// before the skill is learned otherwise never credits. Only effects for
// this skill are touched, so other skills on a multi-effect aura are not
// double-credited, and the zeroing matches C++ resetting the bonus word
// before the re-apply, so stale entries from a prior learn/remove cycle
// cannot survive into the new row.
func (s *session) reapplySkillBonusAuras(skillID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	delete(s.skillTempBonus, skillID)
	delete(s.skillTalentBonus, skillID)
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		sp, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range sp.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			var talent bool
			switch effect.Aura {
			case spellAuraModSkill:
			case spellAuraModSkillTalent:
				talent = true
			default:
				continue
			}
			if uint32(effect.MiscValue) != skillID {
				continue
			}
			var amount int32
			if index < len(aura.Amounts) {
				amount = aura.Amounts[index]
			}
			if talent {
				if s.skillTalentBonus == nil {
					s.skillTalentBonus = make(map[uint32]int32)
				}
				s.skillTalentBonus[skillID] += amount
			} else {
				if s.skillTempBonus == nil {
					s.skillTempBonus = make(map[uint32]int32)
				}
				s.skillTempBonus[skillID] += amount
			}
		}
	}
}

// baseSkillValue mirrors Player::GetBaseSkillValue (Player.cpp:6286-6300):
// the stored value plus the permanent bonus only (the stored Bonus plus
// the live talent (98) aura bonus), clamped at 0. The temporary (30) aura
// bonus is not folded in.
func (s *session) baseSkillValue(skillID uint32) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	for _, sk := range s.player.Skills {
		if uint32(sk.Skill) == skillID {
			_, talent := s.skillAuraBonus(skillID)
			total := int32(sk.Value) + int32(int16(sk.Bonus)) + talent
			if total < 0 {
				return 0
			}
			return uint32(total)
		}
	}
	return 0
}

// auraTouchesDefenseBonus reports whether the aura carries a live 30/98
// effect for SKILL_DEFENSE (95): the UpdateDefenseBonusesMod trigger
// (SpellAuraEffects.cpp:2572-2573) for a defense-skill bonus change.
func (s *session) auraTouchesDefenseBonus(aura *activeAura) bool {
	if s == nil || s.server == nil || s.server.Data == nil || aura == nil {
		return false
	}
	sp, found, err := s.server.Data.Spell(aura.SpellID)
	if err != nil || !found {
		return false
	}
	for index, effect := range sp.Effects {
		if aura.EffectMask&(1<<uint(index)) == 0 {
			continue
		}
		if effect.Aura != spellAuraModSkill && effect.Aura != spellAuraModSkillTalent {
			continue
		}
		if effect.MiscValue == int32(skillDefense) {
			return true
		}
	}
	return false
}

// skillAuraBonus returns the accumulated temporary (30) and talent (98)
// bonuses for a skill line, or zero when the session is nil.
func (s *session) skillAuraBonus(skillID uint32) (temp, talent int32) {
	if s == nil {
		return 0, 0
	}
	return s.skillTempBonus[skillID], s.skillTalentBonus[skillID]
}

// skillBonusFieldValue packs the PLAYER_SKILL_INFO bonus word as C++
// MAKE_SKILL_BONUS(temp, perm) (Player.cpp:126): temp bonus in the low 16
// bits, permanent bonus in the high 16.
func skillBonusFieldValue(perm uint16, temp, talent int32) uint32 {
	return uint32(uint16(int32(perm)+talent))<<16 | uint32(uint16(temp))
}
