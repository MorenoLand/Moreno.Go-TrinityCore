package wotlk

// Spell positivity bits. Mirrors SpellInfo::_InitializeSpellPositivity and
// the DBC-visible unconditional arms of _isPositiveEffectImpl
// (src/server/game/Spells/SpellInfo.cpp:3385-3847), which the server
// evaluates once per spell at load to fill the SPELL_ATTR0_CU_NEGATIVE_EFF*
// custom attributes (src/server/game/Spells/SpellInfo.h:190-203).
// SpellInfo::IsPositiveEffect (SpellInfo.cpp:1213-1222) then reads them;
// the no-damage proc arm (Spell.cpp:2447-2457) sweeps that read over the
// effect mask. Go computes the bits once per spell in Store.Spell and
// memoizes them in the Store, so every consumer sees the load-time value.
//
// A triggered spell with a lower id is read after its own load pass and one
// with a higher id before it, as the ascending load loop does.

const (
	spellAttr0Passive   uint32 = 0x00000040 // SPELL_ATTR0_PASSIVE (SharedDefines.h:418)
	spellAttr0Negative1 uint32 = 0x04000000 // SPELL_ATTR0_NEGATIVE_1 (SharedDefines.h:438)
	spellAttr1Unk11     uint32 = 0x00000800 // SPELL_ATTR1_UNK11 (SharedDefines.h)

	spellAttr0CuNegativeEff0 uint32 = 0x00001000 // SPELL_ATTR0_CU_NEGATIVE_EFF0 (SpellInfo.h:190)
)

const (
	spellEffectInstakill            = 1   // SPELL_EFFECT_INSTAKILL (SharedDefines.h:812)
	spellEffectSchoolDamage         = 2   // SPELL_EFFECT_SCHOOL_DAMAGE (SharedDefines.h:813)
	spellEffectApplyAura            = 6   // SPELL_EFFECT_APPLY_AURA (SharedDefines.h:817)
	spellEffectEnvironmentalDamage  = 7   // SPELL_EFFECT_ENVIRONMENTAL_DAMAGE (SharedDefines.h:819)
	spellEffectPowerDrain           = 8   // SPELL_EFFECT_POWER_DRAIN (SharedDefines.h:820)
	spellEffectHealthLeech          = 9   // SPELL_EFFECT_HEALTH_LEECH (SharedDefines.h:821)
	spellEffectHeal                 = 10  // SPELL_EFFECT_HEAL (SharedDefines.h:821)
	spellEffectWeaponDamageNoschool = 17  // SPELL_EFFECT_WEAPON_DAMAGE_NOSCHOOL (SharedDefines.h:828)
	spellEffectPersistentAreaAura   = 27  // SPELL_EFFECT_PERSISTENT_AREA_AURA (SharedDefines.h:838)
	spellEffectEnergize             = 30  // SPELL_EFFECT_ENERGIZE (SharedDefines.h:842)
	spellEffectWeaponPercentDamage  = 31  // SPELL_EFFECT_WEAPON_PERCENT_DAMAGE (SharedDefines.h:843)
	spellEffectApplyAreaAuraParty   = 35  // SPELL_EFFECT_APPLY_AREA_AURA_PARTY (SharedDefines.h:846)
	spellEffectLearnSpell           = 36  // SPELL_EFFECT_LEARN_SPELL (SharedDefines.h:847)
	spellEffectDispel               = 38  // SPELL_EFFECT_DISPEL (SharedDefines.h:849)
	spellEffectSkillStep            = 44  // SPELL_EFFECT_SKILL_STEP (SharedDefines.h:855)
	spellEffectTameCreature         = 55  // SPELL_EFFECT_TAMECREATURE (SharedDefines.h:866)
	spellEffectWeaponDamage         = 58  // SPELL_EFFECT_WEAPON_DAMAGE (SharedDefines.h:869)
	spellEffectApplyAreaAuraRaid    = 65  // SPELL_EFFECT_APPLY_AREA_AURA_RAID (SharedDefines.h:876)
	spellEffectHealMaxHealth        = 67  // SPELL_EFFECT_HEAL_MAX_HEALTH (SharedDefines.h:878)
	spellEffectInterruptCast        = 68  // SPELL_EFFECT_INTERRUPT_CAST (SharedDefines.h:879)
	spellEffectDistract             = 69  // SPELL_EFFECT_DISTRACT (SharedDefines.h:880)
	spellEffectPickpocket           = 71  // SPELL_EFFECT_PICKPOCKET (SharedDefines.h:882)
	spellEffectHealMechanical       = 75  // SPELL_EFFECT_HEAL_MECHANICAL (SharedDefines.h:886)
	spellEffectGameobjectDamage     = 87  // SPELL_EFFECT_GAMEOBJECT_DAMAGE (SharedDefines.h:898)
	spellEffectDurabilityDamage     = 111 // SPELL_EFFECT_DURABILITY_DAMAGE (SharedDefines.h:922)
	spellEffectDurabilityDamagePct  = 115 // SPELL_EFFECT_DURABILITY_DAMAGE_PCT (SharedDefines.h:926)
	spellEffectApplyAreaAuraPet     = 119 // SPELL_EFFECT_APPLY_AREA_AURA_PET (SharedDefines.h:930)
	spellEffectNormalizedWeaponDmg  = 121 // SPELL_EFFECT_NORMALIZED_WEAPON_DMG (SharedDefines.h:932)
	spellEffectStealBeneficialBuff  = 126 // SPELL_EFFECT_STEAL_BENEFICIAL_BUFF (SharedDefines.h:937)
	spellEffectApplyAreaAuraFriend  = 128 // SPELL_EFFECT_APPLY_AREA_AURA_FRIEND (SharedDefines.h:939)
	spellEffectApplyAreaAuraEnemy   = 129 // SPELL_EFFECT_APPLY_AREA_AURA_ENEMY (SharedDefines.h:940)
	spellEffectHealPct              = 136 // SPELL_EFFECT_HEAL_PCT (SharedDefines.h:947)
	spellEffectEnergizePct          = 137 // SPELL_EFFECT_ENERGIZE_PCT (SharedDefines.h:948)
	spellEffectApplyAreaAuraOwner   = 143 // SPELL_EFFECT_APPLY_AREA_AURA_OWNER (SharedDefines.h:954)

	spellAuraPeriodicDamage                 = 3   // SPELL_AURA_PERIODIC_DAMAGE (SpellAuraDefines.h:83)
	spellAuraDummy                          = 4   // SPELL_AURA_DUMMY (SpellAuraDefines.h:84)
	spellAuraModConfuse                     = 5   // SPELL_AURA_MOD_CONFUSE (SpellAuraDefines.h:85)
	spellAuraModFear                        = 7   // SPELL_AURA_MOD_FEAR (SpellAuraDefines.h:87)
	spellAuraModAttackspeed                 = 9   // SPELL_AURA_MOD_ATTACKSPEED (SpellAuraDefines.h:89)
	spellAuraModTaunt                       = 11  // SPELL_AURA_MOD_TAUNT (SpellAuraDefines.h:91)
	spellAuraModStun                        = 12  // SPELL_AURA_MOD_STUN (SpellAuraDefines.h:92)
	spellAuraModStealth                     = 16  // SPELL_AURA_MOD_STEALTH (SpellAuraDefines.h:96)
	spellAuraModRoot                        = 26  // SPELL_AURA_MOD_ROOT (SpellAuraDefines.h:106)
	spellAuraModSilence                     = 27  // SPELL_AURA_MOD_SILENCE (SpellAuraDefines.h:107)
	spellAuraModDecreaseSpeed               = 33  // SPELL_AURA_MOD_DECREASE_SPEED (SpellAuraDefines.h:113)
	spellAuraPeriodicLeech                  = 53  // SPELL_AURA_PERIODIC_LEECH (SpellAuraDefines.h:133)
	spellAuraTransform                      = 56  // SPELL_AURA_TRANSFORM (SpellAuraDefines.h:136)
	spellAuraPeriodicManaLeech              = 64  // SPELL_AURA_PERIODIC_MANA_LEECH (SpellAuraDefines.h:144)
	spellAuraModStalked                     = 68  // SPELL_AURA_MOD_STALKED (SpellAuraDefines.h:148)
	spellAuraChannelDeathItem               = 86  // SPELL_AURA_CHANNEL_DEATH_ITEM (SpellAuraDefines.h:166)
	spellAuraPeriodicDamagePercent          = 89  // SPELL_AURA_PERIODIC_DAMAGE_PERCENT (SpellAuraDefines.h:169)
	spellAuraPreventsFleeing                = 92  // SPELL_AURA_PREVENTS_FLEEING (SpellAuraDefines.h:172)
	spellAuraModUnattackable                = 93  // SPELL_AURA_MOD_UNATTACKABLE (SpellAuraDefines.h:173)
	spellAuraGhost                          = 95  // SPELL_AURA_GHOST (SpellAuraDefines.h:175)
	spellAuraEmpathy                        = 121 // SPELL_AURA_EMPATHY (SpellAuraDefines.h:201)
	spellAuraRangedAttackPowerAttackerBonus = 127 // SPELL_AURA_RANGED_ATTACK_POWER_ATTACKER_BONUS (SpellAuraDefines.h:207)
	spellAuraMeleeAttackPowerAttackerBonus  = 165 // SPELL_AURA_MELEE_ATTACK_POWER_ATTACKER_BONUS (SpellAuraDefines.h:245)
	spellAuraModDetaunt                     = 221 // SPELL_AURA_MOD_DETAUNT (SpellAuraDefines.h:301)
	spellAuraModDamageFromCaster            = 271 // SPELL_AURA_MOD_DAMAGE_FROM_CASTER (SpellAuraDefines.h:351)
	spellAuraSchoolHealAbsorb               = 301 // SPELL_AURA_SCHOOL_HEAL_ABSORB (SpellAuraDefines.h:381)
	spellAuraPreventResurrection            = 314 // SPELL_AURA_PREVENT_RESURRECTION (SpellAuraDefines.h:394)

	dispelStealth      = 5 // DISPEL_STEALTH (SharedDefines.h:1409)
	dispelInvisibility = 6 // DISPEL_INVISIBILITY (SharedDefines.h:1410)
	dispelEnrage       = 9 // DISPEL_ENRAGE (SharedDefines.h:1413)
)

// The remaining effect, aura, spell modifier, mechanic and family numbers of the positivity rules (SpellAuraDefines.h, SpellDefines.h, SharedDefines.h).
const (
	spellEffectThreat                            = 63
	spellEffectKnockBack                         = 98
	spellEffectDispelMechanic                    = 108
	spellEffectAttackMe                          = 114
	spellAuraDamageShield                        = 15
	spellAuraModThreat                           = 10
	spellAuraModDamageDone                       = 13
	spellAuraModDamageTaken                      = 14
	spellAuraObsModHealth                        = 20
	spellAuraObsModPower                         = 21
	spellAuraModResistance                       = 22
	spellAuraPeriodicEnergize                    = 24
	spellAuraModPacify                           = 25
	spellAuraModStat                             = 29
	spellAuraModSkill                            = 30
	spellAuraModIncreaseSpeed                    = 31
	spellAuraModIncreaseHealth                   = 34
	spellAuraModShapeshift                       = 36
	spellAuraEffectImmunity                      = 37
	spellAuraModParryPercent                     = 47
	spellAuraModDodgePercent                     = 49
	spellAuraModWeaponCritPercent                = 52
	spellAuraModHitChance                        = 54
	spellAuraModSpellHitChance                   = 55
	spellAuraModSpellCritChance                  = 57
	spellAuraModIncreaseSwimSpeed                = 58
	spellAuraModDamageDoneCreature               = 59
	spellAuraModPacifySilence                    = 60
	spellAuraModCastingSpeedNotStack             = 65
	spellAuraModDisarm                           = 67
	spellAuraModPowerCostSchoolPct               = 72
	spellAuraModPowerCostSchool                  = 73
	spellAuraModLanguage                         = 75
	spellAuraMechanicImmunity                    = 77
	spellAuraModDamagePercentDone                = 79
	spellAuraModPercentStat                      = 80
	spellAuraModHealthRegenPercent               = 88
	spellAuraModDetectRange                      = 91
	spellAuraModAttackPower                      = 99
	spellAuraModResistancePct                    = 101
	spellAuraAddTargetTrigger                    = 109
	spellAuraOverrideClassScripts                = 112
	spellAuraModHealing                          = 115
	spellAuraModHealingPct                       = 118
	spellAuraModRangedAttackPower                = 124
	spellAuraModMeleeDamageTaken                 = 125
	spellAuraModMeleeDamageTakenPct              = 126
	spellAuraModSpeedAlways                      = 129
	spellAuraModIncreaseHealthPercent            = 133
	spellAuraModHealingDone                      = 135
	spellAuraModHealingDonePercent               = 136
	spellAuraModTotalStatPercentage              = 137
	spellAuraModMeleeHaste                       = 138
	spellAuraModRangedHaste                      = 140
	spellAuraModResistanceExclusive              = 143
	spellAuraPowerBurn                           = 162
	spellAuraModAttackPowerPct                   = 166
	spellAuraModAttackerSpellCritChance          = 179
	spellAuraModAttackerMeleeHitChance           = 184
	spellAuraModAttackerRangedHitChance          = 185
	spellAuraModAttackerSpellHitChance           = 186
	spellAuraModAttackerMeleeCritChance          = 187
	spellAuraModAttackerRangedCritChance         = 188
	spellAuraModRating                           = 189
	spellAuraModMeleeRangedHaste                 = 192
	spellAuraMeleeSlow                           = 193
	spellAuraModCooldown                         = 196
	spellAuraModAttackerSpellAndWeaponCritChance = 197
	spellAuraModAttackerMeleeCritDamage          = 203
	spellAuraModAttackerRangedCritDamage         = 204
	spellAuraModSchoolCritDmgTaken               = 205
	spellAuraHasteSpells                         = 216
	spellAuraHasteRanged                         = 218
	spellAuraProcTriggerSpellWithValue           = 231
	spellAuraModSpeedSlowAll                     = 252
	spellAuraModDisarmOffhand                    = 254
	spellAuraModMechanicDamageTakenPercent       = 255
	spellAuraModDisarmRanged                     = 278
	spellAuraModCritPct                          = 290
	spellAuraSetVehicleID                        = 296

	spellModDamage                = 0
	spellModDuration              = 1
	spellModThreat                = 2
	spellModEffect1               = 3
	spellModCriticalChance        = 7
	spellModAllEffects            = 8
	spellModCastingTime           = 10
	spellModCooldown              = 11
	spellModEffect2               = 12
	spellModCost                  = 14
	spellModJumpTargets           = 17
	spellModActivationTime        = 19
	spellModDamageMultiplier      = 20
	spellModGlobalCooldown        = 21
	spellModEffect3               = 23
	spellModValueMultiplier       = 27
	spellModSpellCostRefundOnFail = 30

	mechanicBandage         = 16
	mechanicShield          = 19
	mechanicMount           = 21
	mechanicInvulnerability = 25
	mechanicImmuneShield    = 29

	spellFamilyGeneric     = 0
	spellFamilyWarrior     = 4
	spellFamilyDruid       = 7
	spellFamilyRogue       = 8
	spellFamilyHunter      = 9
	spellFamilyDeathKnight = 15
)

// IsPositiveEffect mirrors SpellInfo::IsPositiveEffect
// (src/server/game/Spells/SpellInfo.cpp:1213-1222): the effect is positive
// unless its CU_NEGATIVE_EFF bit was set at load.
func (spell Spell) IsPositiveEffect(effIndex int) bool {
	if effIndex < 0 || effIndex >= len(spell.Effects) {
		return false
	}
	return spell.AttributesCu&(spellAttr0CuNegativeEff0<<uint(effIndex)) == 0
}

func (spell *Spell) isPositive() bool { return spell.AttributesCu&(7*spellAttr0CuNegativeEff0) == 0 }

// isEnemyTarget lists the implicit targets whose check type is TARGET_CHECK_ENEMY (SpellInfo.cpp:218-330).
func isEnemyTarget(target uint32) bool {
	switch target {
	case 2, 6, 15, 16, 24, 28, 53, 54, 93, 104:
		return true
	}
	return false
}

// isPositiveTarget mirrors _isPositiveTarget (SpellInfo.cpp:3376-3383).
func isPositiveTarget(effect SpellEffect) bool {
	return effect.Effect == 0 || (!isEnemyTarget(effect.ImplicitTargetA) && !isEnemyTarget(effect.ImplicitTargetB))
}

// familyPositivity is the per-spell exception table of _isPositiveEffectImpl (SpellInfo.cpp:3411-3475).
func familyPositivity(spell *Spell) (decided, positive bool) {
	flags := spell.SpellFamilyFlags
	switch spell.SpellFamilyName {
	case spellFamilyGeneric:
		switch spell.ID {
		case 40268, 61987, 61988, 64412, 72410, 71204: // Spiritual Vengeance, Avenging Wrath Marker, Divine Shield exclude aura, Phase Punch, Rune of Blood, Touch of Insignificance
			return true, false
		case 24732, 30877, 61716, 61734, 62344, 50344, 61819, 61834: // Bat Costume, Tag Murloc, Rabbit Costume, Noblegarden Bunny, Fists of Stone, Dream Funnel, Manabonked!
			return true, true
		}
	case spellFamilyRogue: // Shadow of Death
		return spell.ID == 40251, false
	case spellFamilyMage:
		switch { // Amplify Magic and Dampen Magic, Permafrost, Arcane Missiles
		case flags[0] == 0x00002000:
			return true, true
		case flags[2] == 0x00000010, flags[0] == 0x00000800:
			return true, false
		}
	case spellFamilyWarrior: // Slam, Execute
		return flags[0]&0x20200000 != 0, false
	case spellFamilyPaladin: // judgement related spells
		return flags[0]&0x208C0000 != 0 || flags[1]&0x00000208 != 0 || flags[2]&0x00000008 != 0, false
	case spellFamilyHunter: // Aspect of the Viper, Explosive Shot
		return spell.ID == 34074 || flags[1] == 0x80000000, spell.ID == 34074
	case spellFamilyDruid: // Starfall
		return flags[2] == 0x00000100, false
	case spellFamilyDeathKnight: // Ebon Plague
		return flags[2] == 0x00000010, false
	}
	return false, false
}

// initializeSpellPositivity mirrors SpellInfo::_InitializeSpellPositivity
// (SpellInfo.cpp:3848-3886): set the CU_NEGATIVE_EFF bit for every effect
// the impl reports negative, then apply the same-target sibling-debuff
// cross rule. lookup resolves triggered spells; visiting is the shared
// cycle guard (the C++ visited set).
func initializeSpellPositivity(spell *Spell, lookup func(uint32) (Spell, bool), visiting map[[2]uint32]bool) {
	for i := range spell.Effects {
		if !isPositiveEffectImpl(spell, i, lookup, visiting) {
			spell.AttributesCu |= spellAttr0CuNegativeEff0 << uint(i)
		}
	}
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 || !spell.IsPositiveEffect(i) {
			continue
		}
		switch spell.Effects[i].Aura {
		case spellAuraDummy, spellAuraModStun, spellAuraModFear, spellAuraModTaunt,
			spellAuraTransform, spellAuraModAttackspeed, spellAuraModDecreaseSpeed:
			for j := i + 1; j < len(spell.Effects); j++ {
				if !spell.IsPositiveEffect(j) &&
					spell.Effects[i].ImplicitTargetA == spell.Effects[j].ImplicitTargetA &&
					spell.Effects[i].ImplicitTargetB == spell.Effects[j].ImplicitTargetB {
					spell.AttributesCu |= spellAttr0CuNegativeEff0 << uint(i)
				}
			}
		}
	}
}

// isPositiveEffectImpl mirrors _isPositiveEffectImpl (SpellInfo.cpp:3385-3847).
func isPositiveEffectImpl(spell *Spell, effIndex int, lookup func(uint32) (Spell, bool), visiting map[[2]uint32]bool) bool {
	effect := spell.Effects[effIndex]
	if effect.Effect == 0 {
		return true
	}
	if !spell.IsPositiveEffect(effIndex) {
		return false
	}
	if spell.Attributes&spellAttr0Passive != 0 {
		return true
	}
	if spell.Attributes&spellAttr0Negative1 != 0 {
		return false
	}
	visiting[[2]uint32{spell.ID, uint32(effIndex)}] = true
	bp, positiveTarget := effect.CalcValue(), isPositiveTarget(effect)
	if decided, positive := familyPositivity(spell); decided {
		return positive
	}
	if spell.Mechanic == mechanicImmuneShield {
		return true
	}
	if spell.AttributesEx&spellAttr1Unk11 != 0 {
		for i := range spell.Effects {
			if !isPositiveTarget(spell.Effects[i]) {
				return false
			}
		}
	}

	if decided, positive := prescanEffectPositivity(spell, effIndex); decided {
		return positive
	}

	switch effect.Effect {
	case spellEffectWeaponDamage, spellEffectWeaponDamageNoschool, spellEffectNormalizedWeaponDmg,
		spellEffectWeaponPercentDamage, spellEffectSchoolDamage, spellEffectEnvironmentalDamage,
		spellEffectHealthLeech, spellEffectInstakill, spellEffectPowerDrain,
		spellEffectStealBeneficialBuff, spellEffectInterruptCast, spellEffectPickpocket,
		spellEffectGameobjectDamage, spellEffectDurabilityDamage, spellEffectDurabilityDamagePct,
		spellEffectApplyAreaAuraEnemy, spellEffectTameCreature, spellEffectDistract:
		return false
	case spellEffectEnergize, spellEffectEnergizePct, spellEffectHealPct,
		spellEffectHealMaxHealth, spellEffectHealMechanical:
		return true
	case spellEffectKnockBack, spellEffectCharge, spellEffectPersistentAreaAura, spellEffectAttackMe, spellEffectPowerBurn:
		if !positiveTarget {
			return false
		}
	case spellEffectDispel:
		switch effect.MiscValue {
		case dispelStealth, dispelInvisibility, dispelEnrage:
			return false
		}
		if !positiveTarget {
			return false
		}
	case spellEffectDispelMechanic:
		if !positiveTarget && isProtectiveMechanic(effect.MiscValue) {
			return false
		}
	case spellEffectThreat, spellEffectModifyThreatPercent:
		if !positiveTarget && bp > 0 {
			return false
		}
	}

	if isAuraEffect(effect) {
		switch effect.Aura {
		case spellAuraModStat, spellAuraModSkill, spellAuraModDodgePercent, spellAuraModHealingDone, spellAuraModDamageDoneCreature,
			spellAuraObsModHealth, spellAuraObsModPower, spellAuraModCritPct, spellAuraModHitChance, spellAuraModSpellHitChance,
			spellAuraModSpellCritChance, spellAuraModRangedHaste, spellAuraModMeleeRangedHaste, spellAuraModCastingSpeedNotStack,
			spellAuraHasteSpells, spellAuraModResistanceExclusive, spellAuraModDetectRange, spellAuraModIncreaseHealthPercent,
			spellAuraModTotalStatPercentage, spellAuraModIncreaseSwimSpeed, spellAuraModPercentStat, spellAuraModIncreaseHealth,
			spellAuraModSpeedAlways:
			if bp < 0 || effect.RealPointsPerLevel < 0 {
				return false
			}
		case spellAuraModAttackspeed, spellAuraModMeleeHaste, spellAuraHasteRanged, spellAuraModDamageDone, spellAuraModResistance,
			spellAuraModResistancePct, spellAuraModRating, spellAuraModAttackPower, spellAuraModRangedAttackPower,
			spellAuraModDamagePercentDone, spellAuraModSpeedSlowAll, spellAuraMeleeSlow, spellAuraModAttackPowerPct,
			spellAuraModHealingDonePercent, spellAuraModHealingPct:
			if !positiveTarget || bp < 0 {
				return false
			}
		case spellAuraModDamageTaken, spellAuraModMeleeDamageTaken, spellAuraModMeleeDamageTakenPct, spellAuraModSchoolCritDmgTaken,
			spellAuraModAttackerSpellCritChance, spellAuraModPowerCostSchool, spellAuraModPowerCostSchoolPct,
			spellAuraModMechanicDamageTakenPercent:
			if bp > 0 {
				return false
			}
		case spellAuraModDamagePercentTaken:
			if !positiveTarget && bp > 0 {
				return false
			}
		case spellAuraModHealthRegenPercent:
			if !positiveTarget && bp < 0 {
				return false
			}
		case spellAuraAddTargetTrigger:
			return true
		case spellAuraPeriodicTriggerSpellWithValue, spellAuraPeriodicTriggerSpellFromClient:
			// A negative effect that lands on a positive target makes this spell's aura a debuff.
			if triggered, ok := lookup(effect.TriggerSpell); ok {
				for i := range triggered.Effects {
					if triggered.Effects[i].Effect == 0 || visiting[[2]uint32{triggered.ID, uint32(i)}] {
						continue
					}
					if isPositiveTarget(triggered.Effects[i]) && !isPositiveEffectImpl(&triggered, i, lookup, visiting) {
						return false
					}
				}
			}
		case spellAuraPeriodicTriggerSpell, spellAuraModStun, spellAuraTransform, spellAuraModDecreaseSpeed, spellAuraModFear,
			spellAuraModTaunt, spellAuraModPacify, spellAuraModPacifySilence, spellAuraModDisarm, spellAuraModDisarmOffhand,
			spellAuraModDisarmRanged, spellAuraModCharm, spellAuraAoeCharm, spellAuraModPossess, spellAuraModLanguage,
			spellAuraDamageShield, spellAuraProcTriggerSpell, spellAuraModAttackerMeleeHitChance, spellAuraModAttackerRangedHitChance,
			spellAuraModAttackerSpellHitChance, spellAuraModAttackerMeleeCritChance, spellAuraModAttackerRangedCritChance,
			spellAuraModAttackerMeleeCritDamage, spellAuraModAttackerRangedCritDamage, spellAuraModAttackerSpellAndWeaponCritChance,
			spellAuraDummy, spellAuraPeriodicDummy, spellAuraModHealing, spellAuraModWeaponCritPercent, spellAuraPowerBurn,
			spellAuraModCooldown, spellAuraModIncreaseSpeed, spellAuraModParryPercent, spellAuraSetVehicleID, spellAuraPeriodicEnergize,
			spellAuraEffectImmunity, spellAuraOverrideClassScripts, spellAuraModShapeshift, spellAuraModThreat,
			spellAuraProcTriggerSpellWithValue:
			if !positiveTarget {
				return false
			}
		case spellAuraMechanicImmunity:
			if isProtectiveMechanic(effect.MiscValue) {
				return false
			}
		case spellAuraAddFlatModifier, spellAuraAddPctModifier:
			switch effect.MiscValue {
			case spellModCastingTime, spellModActivationTime, spellModSpellCostRefundOnFail, spellModGlobalCooldown:
				if bp > 0 {
					return false
				}
			case spellModCooldown, spellModCost: // depends on the effects before it too (Arcane Power)
				if !spell.isPositive() && bp > 0 {
					return false
				}
			case spellModEffect1, spellModEffect2, spellModEffect3, spellModAllEffects, spellModThreat, spellModDamageMultiplier, spellModValueMultiplier:
				return true
			case spellModDuration, spellModCriticalChance, spellModDamage, spellModJumpTargets:
				if !spell.isPositive() && bp < 0 {
					return false
				}
			default:
				if bp < 0 {
					return false
				}
			}
		case spellAuraModConfuse, spellAuraChannelDeathItem, spellAuraModRoot,
			spellAuraModSilence, spellAuraModDetaunt, spellAuraGhost,
			spellAuraPeriodicLeech, spellAuraPeriodicManaLeech, spellAuraModStalked,
			spellAuraPreventResurrection, spellAuraPeriodicDamage,
			spellAuraPeriodicDamagePercent, spellAuraMeleeAttackPowerAttackerBonus,
			spellAuraRangedAttackPowerAttackerBonus:
			return false
		}
	}

	if effect.Aura == 0 && effect.TriggerSpell != 0 {
		if triggered, ok := lookup(effect.TriggerSpell); ok {
			for i := range triggered.Effects {
				if triggered.Effects[i].Effect == 0 {
					continue
				}
				if visiting[[2]uint32{triggered.ID, uint32(i)}] {
					continue
				}
				if !isPositiveEffectImpl(&triggered, i, lookup, visiting) {
					return false
				}
			}
		}
	}

	return true
}

// prescanEffectPositivity mirrors the "effects which determine positivity of
// whole spell" pre-scan (SpellInfo.cpp:3495-3533): the first matching effect
// in index order decides for the queried effect.
func prescanEffectPositivity(spell *Spell, effIndex int) (bool, bool) {
	for i := range spell.Effects {
		switch spell.Effects[i].Effect {
		case spellEffectHeal, spellEffectLearnSpell, spellEffectSkillStep, spellEffectHealPct:
			return true, true
		case spellEffectInstakill:
			if i != effIndex &&
				spell.Effects[i].ImplicitTargetA == spell.Effects[effIndex].ImplicitTargetA &&
				spell.Effects[i].ImplicitTargetB == spell.Effects[effIndex].ImplicitTargetB {
				return true, false
			}
		}
		if isAuraEffect(spell.Effects[i]) {
			switch spell.Effects[i].Aura {
			case spellAuraModStealth, spellAuraModUnattackable:
				return true, true
			case spellAuraSchoolHealAbsorb, spellAuraEmpathy, spellAuraModDamageFromCaster,
				spellAuraPreventsFleeing:
				return true, false
			}
		}
	}
	return false, false
}

// isProtectiveMechanic lists the mechanics whose removal or immunity harms the target.
func isProtectiveMechanic(mechanic int32) bool {
	switch mechanic {
	case mechanicBandage, mechanicShield, mechanicMount, mechanicInvulnerability:
		return true
	}
	return false
}

// isAuraEffect mirrors SpellEffectInfo::IsAura (SpellInfo.cpp:368-371):
// a unit-owned or persistent area aura effect with a set aura name.
func isAuraEffect(effect SpellEffect) bool {
	switch effect.Effect {
	case spellEffectApplyAura, spellEffectPersistentAreaAura,
		spellEffectApplyAreaAuraParty, spellEffectApplyAreaAuraRaid,
		spellEffectApplyAreaAuraFriend, spellEffectApplyAreaAuraEnemy,
		spellEffectApplyAreaAuraPet, spellEffectApplyAreaAuraOwner:
		return effect.Aura != 0
	}
	return false
}
