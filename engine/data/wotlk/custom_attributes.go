package wotlk

const (
	spellAttr0CuEnchantProc       uint32 = 0x00000001 // SpellInfo.h:178
	spellAttr0CuNoInitialThreat   uint32 = 0x00000010
	spellAttr0CuAuraCC            uint32 = 0x00000020
	spellAttr0CuDirectDamage      uint32 = 0x00000100
	spellAttr0CuCharge            uint32 = 0x00000200
	spellAttr0CuPickpocket        uint32 = 0x00000400
	spellAttr0CuIgnoreArmor       uint32 = 0x00008000
	spellAttr0CuConeBack          uint32 = 0x00020000
	spellAttr0CuNeedsAmmoData     uint32 = 0x00080000
	spellAttr0CuSchoolNormalMagic uint32 = 0x00200000
	spellAttr0CuLiquidAura        uint32 = 0x00400000

	spellSchoolMaskNormal       uint32 = 0x01
	spellSchoolMaskMagic        uint32 = 0x7E
	spellMechanicBleed          uint32 = 15
	spellVisualConeBack         uint32 = 3879
	skillEnchanting             uint32 = 333
	itemEnchantmentTypeCombat   uint32 = 1
	spellEffectEnchantItem             = 53
	spellEffectEnchantItemTemp         = 54
	spellEffectEnchantHeldItem         = 92
	spellEffectEnchantItemPrism        = 156
	spellIDStoneclawTotemEffect        = 5729
	visualFieldHasMissile              = 7
	visualFieldMissileModel            = 8
)

// initializeCustomAttributes sets the load-time flags that precede positivity (SpellMgr.cpp:2652-2836).
func (s *Store) initializeCustomAttributes(spell *Spell) {
	for i := range spell.Effects {
		effect := &spell.Effects[i]
		if spell.Mechanic == spellMechanicBleed || (effect.Effect != 0 && effect.Mechanic == spellMechanicBleed) {
			spell.AttributesCu |= spellAttr0CuIgnoreArmor
		}
		switch effect.Aura {
		case spellAuraModPossess, spellAuraModConfuse, spellAuraModCharm, spellAuraAoeCharm, spellAuraModFear, spellAuraModStun:
			spell.AttributesCu |= spellAttr0CuAuraCC
		}
		switch effect.Effect {
		case spellEffectSchoolDamage, spellEffectWeaponDamage, spellEffectWeaponDamageNoschool, spellEffectNormalizedWeaponDmg, spellEffectWeaponPercentDamage, spellEffectHeal:
			spell.AttributesCu |= spellAttr0CuDirectDamage
		case spellEffectPowerDrain, spellEffectPowerBurn, spellEffectHealMaxHealth, spellEffectHealthLeech, spellEffectHealPct, spellEffectEnergizePct, spellEffectEnergize, spellEffectHealMechanical:
			spell.AttributesCu |= spellAttr0CuNoInitialThreat
		case spellEffectCharge, spellEffectChargeDest, spellEffectJump, spellEffectJumpDest, spellEffectLeapBack:
			spell.AttributesCu |= spellAttr0CuCharge
		case spellEffectPickpocket:
			spell.AttributesCu |= spellAttr0CuPickpocket
		}
	}
	if _, stacks := s.enchantProcSpells()[spell.ID]; stacks {
		spell.AttributesCu |= spellAttr0CuEnchantProc
	}
	if spell.SchoolMask&spellSchoolMaskNormal != 0 && spell.SchoolMask&spellSchoolMaskMagic != 0 {
		spell.SchoolMask &^= spellSchoolMaskNormal
		spell.AttributesCu |= spellAttr0CuSchoolNormalMagic
	}
}

// finishCustomAttributes sets the load-time flags that follow the binary flag and positivity (SpellMgr.cpp:2840-2872, 2943-2950).
func (s *Store) finishCustomAttributes(spell *Spell) {
	if spell.SpellVisual[0] == spellVisualConeBack {
		spell.AttributesCu |= spellAttr0CuConeBack
	}
	if (spell.SpellFamilyName == spellFamilyWarrior && spell.SpellFamilyFlags[0]&0x20000 != 0) || (spell.SpellFamilyName == spellFamilyDruid && spell.SpellFamilyFlags[0]&0x8 != 0) || (spell.SpellFamilyName == 0 && spell.ID == spellIDStoneclawTotemEffect) {
		spell.AttributesCu |= spellAttr0CuAuraCC
	}
	if spell.Speed > 0 && s.visualThrowsAmmo(spell.SpellVisual[0]) {
		spell.AttributesCu |= spellAttr0CuNeedsAmmoData
	}
	if liquid, err := s.IsLiquidAuraSpell(spell.ID); err == nil && liquid {
		spell.AttributesCu |= spellAttr0CuLiquidAura
	}
}

func (s *Store) visualThrowsAmmo(visualID uint32) bool {
	if visualID == 0 {
		return false
	}
	file, err := s.File("SpellVisual")
	if err != nil {
		return false
	}
	record, found := file.Find(visualID)
	if !found {
		return false
	}
	missile, err := record.Uint32(visualFieldHasMissile)
	if err != nil || missile == 0 {
		return false
	}
	model, err := record.Int32(visualFieldMissileModel)
	return err == nil && (model == -4 || model == -5)
}

// enchantProcSpells lists the spells cast directly by enchanting-profession weapon enchants (SpellMgr.cpp:2718-2750).
func (s *Store) enchantProcSpells() map[uint32]struct{} {
	s.enchantProcOnce.Do(func() {
		s.enchantProcs = make(map[uint32]struct{})
		abilities, _, err := s.SkillLineAbilitiesForSkill(skillEnchanting)
		if err != nil {
			return
		}
		for _, ability := range abilities {
			spell, found, err := s.spell(ability.Spell)
			if err != nil || !found {
				continue
			}
			for _, effect := range spell.Effects {
				switch effect.Effect {
				case spellEffectEnchantItem, spellEffectEnchantItemTemp, spellEffectEnchantItemPrism, spellEffectEnchantHeldItem:
				default:
					continue
				}
				enchant, found, err := s.SpellItemEnchantment(uint32(effect.MiscValue))
				if err != nil || !found {
					continue
				}
				for i, kind := range enchant.Effects {
					if kind != itemEnchantmentTypeCombat {
						continue
					}
					proc, found, err := s.spell(enchant.EffectArg[i])
					if err != nil || !found || proc.Effects[0].Aura == spellAuraProcTriggerSpell || proc.Effects[1].Aura == spellAuraProcTriggerSpell || proc.Effects[2].Aura == spellAuraProcTriggerSpell {
						continue
					}
					s.enchantProcs[proc.ID] = struct{}{}
				}
			}
		}
	})
	return s.enchantProcs
}
