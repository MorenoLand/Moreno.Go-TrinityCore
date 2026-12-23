package world

import (
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// effectValue is SpellEffectInfo::CalcValue for a player caster: rolled base, combo points, then the caster's modifiers (SpellInfo.cpp:402-515).
func (s *session) effectValue(spell wotlk.Spell, eff wotlk.SpellEffect, level uint32) int32 {
	return s.effectValueForBase(spell, eff, eff.BasePoints, level)
}

func (s *session) effectValueForBase(spell wotlk.Spell, eff wotlk.SpellEffect, base int32, level uint32) int32 {
	value := float64(eff.CalcValueForBase(spell, base, level))
	if combo := s.sessionComboPoints(0); combo > 0 && eff.PointsPerCombo != 0 {
		value += float64(combo) * float64(eff.PointsPerCombo)
	}
	return int32(s.applyEffectModifiers(spell, int(eff.Index), value))
}

// motionEffectValue is SpellEffectInfo::CalcValue for a creature caster: pets and totems use their owner's modifiers, uncontrolled creatures scale by level.
func (s *Server) motionEffectValue(m *creatureMotion, spell wotlk.Spell, eff wotlk.SpellEffect) int32 {
	return s.motionEffectValueForBase(m, spell, eff, eff.BasePoints)
}

func (s *Server) motionEffectValueForBase(m *creatureMotion, spell wotlk.Spell, eff wotlk.SpellEffect, base int32) int32 {
	level := casterLevel(m)
	value := float64(eff.CalcValueForBase(spell, base, level))
	if m == nil {
		return int32(value)
	}
	if m.comboPoints > 0 && eff.PointsPerCombo != 0 {
		value += float64(m.comboPoints) * float64(eff.PointsPerCombo)
	}
	if owner := s.spellModOwnerSessionForMotion(m); owner != nil {
		value = owner.applyEffectModifiers(spell, int(eff.Index), value)
	}
	return int32(value * s.npcEffectValueScale(spell, eff, level, creatureIsPlayerControlled(m)))
}

// unitEffectValues rolls every effect of a spell for the unit that owns it.
func (s *Server) unitEffectValues(mapID, instanceID uint32, guid uint64, spell wotlk.Spell, level uint32) [3]int32 {
	var values [3]int32
	caster := s.findSessionByGUID(guid)
	var motion *creatureMotion
	if caster == nil {
		motion = s.findCreatureMotion(mapID, instanceID, guid)
	}
	for i, eff := range spell.Effects {
		switch {
		case caster != nil:
			values[i] = caster.effectValue(spell, eff, level)
		case motion != nil:
			values[i] = s.motionEffectValue(motion, spell, eff)
		default:
			values[i] = eff.CalcValueForLevel(spell, level)
		}
	}
	return values
}

// recalculatedEffectValues reruns CalcValue on stored base amounts for whichever caster resolved, or with no caster at all.
func (s *session) recalculatedEffectValues(caster *session, motion *creatureMotion, spell wotlk.Spell, bases [3]int32, level uint32) [3]int32 {
	var values [3]int32
	for i, eff := range spell.Effects {
		switch {
		case caster != nil && caster.player != nil:
			values[i] = caster.effectValueForBase(spell, eff, bases[i], level)
		case motion != nil:
			values[i] = s.server.motionEffectValueForBase(motion, spell, eff, bases[i])
		default:
			values[i] = eff.CalcValueForBase(spell, bases[i], level)
		}
	}
	return values
}

// trackPassiveAmounts is the amount leg of AuraEffect::ApplySpellMod: once the returned function runs, passive and permanent self-cast auras touched by the changed modifiers carry their new amounts (SpellAuraEffects.cpp:755-807).
func (s *session) trackPassiveAmounts(modSpellID uint32) func() {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return func() {}
	}
	modSpell, found, err := s.server.Data.Spell(modSpellID)
	if err != nil || !found || modSpell.ProcCharges != 0 {
		return func() {}
	}
	type trackedAura struct {
		aura   *activeAura
		spell  wotlk.Spell
		mask   uint8
		bases  [3]int32
		values [3]int32
	}
	effects := [spellModOpCount]uint8{spellModAllEffects: 7, spellModEffect1: 1, spellModEffect2: 2, spellModEffect3: 4}
	touched := func(spell wotlk.Spell) (mask uint8) {
		for _, eff := range modSpell.Effects {
			if (eff.Aura == spellAuraAddFlatModifier || eff.Aura == spellAuraAddPctModifier) && eff.MiscValue >= 0 && eff.MiscValue < spellModOpCount && effects[eff.MiscValue] != 0 && spellAffectedBySpellFamilyMask(modSpell.SpellFamilyName, eff.SpellClassMask, spell) {
				mask |= effects[eff.MiscValue]
			}
		}
		return mask
	}
	level := uint32(s.player.Level)
	var tracked []trackedAura
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.SpellID == modSpellID || aura.CasterGUID != s.playerGUID {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || spell.AttributesEx3&spellAttr3NoDoneBonus != 0 || (spell.Attributes&spellAttr0Passive == 0 && aura.DurationMs != 0) {
			continue
		}
		mask := touched(spell) & aura.EffectMask
		for i, eff := range spell.Effects {
			if !auraEffectCanBeRecalculated(eff.Aura) {
				mask &^= 1 << uint(i)
			}
		}
		if mask != 0 {
			tracked = append(tracked, trackedAura{aura, spell, mask, aura.BaseAmounts, s.recalculatedEffectValues(s, nil, spell, aura.BaseAmounts, level)})
		}
	}
	return func() {
		for _, entry := range tracked {
			values := s.recalculatedEffectValues(s, nil, entry.spell, entry.bases, level)
			maxima := s.capturePowerPctMaxima(entry.aura.SpellID)
			changed, defense := false, false
			s.castMu.Lock()
			if !entry.aura.Stopped && s.activeAuras[entry.aura.SpellID] == entry.aura {
				stacks := int32(max(entry.aura.StackCount, 1))
				defense = s.refreshSkillBonusForAuraAmountChange(entry.aura, func() {
					for i, eff := range entry.spell.Effects {
						if entry.mask&(1<<uint(i)) == 0 || values[i] == entry.values[i] || entry.aura.Amounts[i] != entry.values[i]*stacks {
							continue
						}
						if eff.Aura == entry.aura.AuraType && entry.aura.Amount == uint32(entry.aura.Amounts[i]) {
							entry.aura.Amount = uint32(values[i] * stacks)
						}
						entry.aura.Amounts[i], changed = values[i]*stacks, true
					}
				})
			}
			s.castMu.Unlock()
			if !changed {
				continue
			}
			s.refreshSpellModValues(entry.aura)
			if defense {
				s.updateDefenseStats()
			}
			s.recalcAfterAuraAmountChange(entry.aura, maxima)
		}
	}
}
