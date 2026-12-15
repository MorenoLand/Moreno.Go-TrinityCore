package world

// spellDamageOfStatFold mirrors the "damage bonus from stats" leg of
// Unit::SpellBaseDamageBonusDone (Unit.cpp:7149-7157): each live
// SPELL_AURA_MOD_SPELL_DAMAGE_OF_STAT_PERCENT (174) effect whose MiscValue
// school mask touches the spell's school adds
// CalculatePct(GetStat(Stats(miscValueB)), amount). The whole leg is
// player-only in C++ (GetTypeId() == TYPEID_PLAYER gate), and so is this.
func (s *session) spellDamageOfStatFold(schoolMask uint32) int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || schoolMask == 0 {
		return 0
	}
	var total int32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		// The stored-Amount fallback below carries the record's single
		// primary amount: once per aura, never once per 174 effect
		// (the auraModifierCandidatesByAffectMask convention).
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModSpellDamageOfStatPercent {
				continue
			}
			if uint32(effect.MiscValue)&schoolMask == 0 {
				continue
			}
			statIdx := effect.MiscValueB
			if statIdx < 0 || int(statIdx) >= len(s.player.Stats) {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == spellAuraModSpellDamageOfStatPercent && !usedStoredAmount &&
				uint32(aura.MiscValue)&schoolMask != 0 && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			// BasePoints substitution fires only on an unpopulated
			// record: apply stamps BaseAmounts[index] = eff.BasePoints,
			// so a legitimately-zero amount on a populated record is
			// distinguishable — BasePoints -1 (CalcValue 0) is gated
			// out, BasePoints 0 substitutes 0, and any other BasePoints
			// leaves BaseAmounts nonzero and blocks the leg.
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			// CalculatePct (Util.h): stat * amount / 100, truncating.
			total += int32(int64(s.player.Stats[statIdx]) * int64(amount) / 100)
		}
	}
	return total
}

// spellDamageOfAttackPowerFold mirrors the "and attack power" leg of
// Unit::SpellBaseDamageBonusDone (Unit.cpp:7161): CalculatePct of the caster's
// melee attack power by the summed school-gated
// SPELL_AURA_MOD_SPELL_DAMAGE_OF_ATTACK_POWER (237) aura amounts. Player-only
// like the whole C++ block.
func (s *session) spellDamageOfAttackPowerFold(schoolMask uint32) int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || schoolMask == 0 {
		return 0
	}
	// C++ sums the amounts first (GetTotalAuraModifierByMiscMask,
	// Unit.cpp:4937-4946, via the gated predicate form :4831-4855) and
	// takes one CalculatePct against total attack power.
	var amountSum int32
	for _, amount := range s.gatedAuraModifierAmounts(spellAuraModSpellDamageOfAttackPower, s.auraModifierCandidatesByMiscMask(spellAuraModSpellDamageOfAttackPower, schoolMask)) {
		amountSum += amount
	}
	if amountSum == 0 {
		return 0
	}
	// CalculatePct<float> (Util.h:66-69): the float attack power is
	// scaled before the int32 truncation — truncating AP first loses
	// the fractional leg (D8).
	return int32(s.totalAttackPowerValue(false) * float32(amountSum) / 100)
}

// spellHealingOfStatFold mirrors the "healing bonus from stats" leg of
// Unit::SpellBaseHealingBonusDone (Unit.cpp:7783-7789): each live
// SPELL_AURA_MOD_SPELL_HEALING_OF_STAT_PERCENT (175) effect adds
// CalculatePct(GetStat(stat), amount) with NO school gate — and unlike the
// damage twin (174), the stat comes from MiscValue (the spell effect's own
// MiscValue, Unit.cpp:7786), not MiscValueB. Player-only like the C++ block.
func (s *session) spellHealingOfStatFold() int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var total int32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModSpellHealingOfStatPercent {
				continue
			}
			statIdx := effect.MiscValue
			if statIdx < 0 || int(statIdx) >= len(s.player.Stats) {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == spellAuraModSpellHealingOfStatPercent && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			total += int32(int64(s.player.Stats[statIdx]) * int64(amount) / 100)
		}
	}
	return total
}

// spellHealingOfAttackPowerFold mirrors the "and attack power" leg of
// Unit::SpellBaseHealingBonusDone (Unit.cpp:7792-7795): each live
// SPELL_AURA_MOD_SPELL_HEALING_OF_ATTACK_POWER (238) effect whose MiscValue
// school mask touches the spell's school adds
// CalculatePct(GetTotalAttackPowerValue(BASE_ATTACK), amount). Player-only
// like the C++ block.
func (s *session) spellHealingOfAttackPowerFold(schoolMask uint32) int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || schoolMask == 0 {
		return 0
	}
	var total int32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModSpellHealingOfAttackPower {
				continue
			}
			if uint32(effect.MiscValue)&schoolMask == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == spellAuraModSpellHealingOfAttackPower && !usedStoredAmount &&
				uint32(aura.MiscValue)&schoolMask != 0 && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			// Same float CalculatePct as the 237 twin above.
			total += int32(s.totalAttackPowerValue(false) * float32(amount) / 100)
		}
	}
	return total
}

// spellBaseHealingBonusDone mirrors Unit::SpellBaseHealingBonusDone
// (Unit.cpp:7764-7795): the caster's own SPELL_AURA_MOD_HEALING_DONE (135)
// auras gated by school, plus m_baseSpellPower (Unit.cpp:7780,
// GetBaseSpellPowerBonus — Go's BaseSpellPower, accumulated alongside
// SpellPower from the same equipment bonus) and the of-stat (175) /
// of-attack-power (238) percent legs. No victim fold — that is
// SpellHealingBonusDone, not the base. No school-mask normalization here
// (the spellBaseDamageBonusDone convention): the hybrid NORMAL strip is a
// SpellMgr load-time property of spell school masks, so spell-derived
// call sites normalize and the arbitrary-mask caller (the character-sheet
// SPELL_SCHOOL_MASK_ALL fold, StatSystem.cpp:193) reads raw — a
// NORMAL-misc 135 aura counts there.
func (s *session) spellBaseHealingBonusDone(schoolMask uint32) int32 {
	if s == nil {
		return 0
	}
	total := s.healingDoneAuraModifier(schoolMask)
	if s.player != nil {
		total += int32(s.player.BaseSpellPower)
		total += s.spellHealingOfStatFold()
		total += s.spellHealingOfAttackPowerFold(schoolMask)
	}
	return total
}
