package world

// attackTimeAuraFactor folds live attack-time aura amounts into the
// Unit::ApplyAttackTimePercentMod swing-interval multiplier
// (Unit.cpp:10847-10864): the C++ field and m_modAttackSpeedPct scale
// together, so the steady-state interval (resetAttackTimer,
// Unit.cpp:580: GetAttackTime * m_modAttackSpeedPct = the field) moves by
// 100/(100+amount) for a positive amount (haste: interval shrinks) and by
// (100-amount)/100 for a negative amount (slow: interval grows) — see
// attackTimeAuraModFactor in creature_auras.go, which carries the same
// per-amount branch. The old (1 + amount/100) divisor form agreed with
// this only for positive amounts; a -36 Mass Slow (30035, aura 193)
// slowed a 2000ms swing to 3125ms in Go instead of C++'s 2720ms.
func attackTimeAuraFactor(amounts []int32) float64 {
	f := 1.0
	for _, a := range amounts {
		f *= attackTimeAuraModFactor(a)
	}
	return f
}

// attackSpeedAuraFactor folds the live amounts of one aura type into the
// ApplyAttackTimePercentMod interval multiplier (see attackTimeAuraFactor).
func (s *session) attackSpeedAuraFactor(auraType uint32) float64 {
	return attackTimeAuraFactor(s.auraTypeModifiers(auraType))
}

// meleeHaste138Factor mirrors AuraEffect::HandleModMeleeSpeedPct
// (SpellAuraEffects.cpp:3984-4004): SPELL_AURA_MOD_MELEE_HASTE (138)
// applies to base and offhand attacks under the exclusive-same-effect
// spell-group gate (GetHighestExclusiveSameEffectSpellGroupValue,
// Unit.cpp:13967), reused from the stat-aura winner-takes-all fold
// (statWinners in aura_stats.go). Ungrouped effects always apply. The
// return is the ApplyAttackTimePercentMod interval multiplier (see
// attackTimeAuraFactor), not a divisor.
func (s *session) meleeHaste138Factor() float64 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 1
	}
	var cands []statCandidate
	auras := s.loadedAuras()
	for i, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraModMeleeHaste {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			cands = append(cands, statCandidate{
				order:       i,
				spellID:     aura.SpellID,
				effectIndex: index,
				amount:      aura.Amounts[index],
				firstRank:   s.server.spellFirstRank(aura.SpellID),
			})
		}
	}
	var amounts []int32
	for _, w := range statWinners(cands, s.server.petAuraStackGroups()) {
		amounts = append(amounts, w.amount)
	}
	return attackTimeAuraFactor(amounts)
}

// combatSlowLiveAmounts mirrors the exclusive gate of
// AuraEffect::HandleModCombatSpeedPct (SpellAuraEffects.cpp:3950-3971):
// SPELL_AURA_MELEE_SLOW (193) and SPELL_AURA_MOD_SPEED_SLOW_ALL (252) apply
// under GetHighestExclusiveSameEffectSpellGroupValue(this,
// SPELL_AURA_MELEE_SLOW) (Unit.cpp:13967) — the rival scan is type-193-only,
// so a 193 effect is gated by other 193 effects in a shared exclusive group
// while 252 effects never gate each other (they always stack). An effect is
// dormant when a rival's |amount| >= its own (ties lose, C++ :3957). The
// returned amounts feed the attack-time divisor (same m_modAttackSpeedPct
// accumulators as the 9/138/140/141/192 arms) and the cast-time multiplier.
func (s *session) combatSlowLiveAmounts() []int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	var cands []statCandidate
	auras := s.loadedAuras()
	for i, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraMeleeSlow && effect.Aura != spellAuraModSpeedSlowAll {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			cands = append(cands, statCandidate{
				order:       i,
				spellID:     aura.SpellID,
				effectIndex: index,
				amount:      aura.Amounts[index],
				firstRank:   s.server.spellFirstRank(aura.SpellID),
				auraType:    effect.Aura,
			})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	cache := s.server.petAuraStackGroups()
	var live []int32
	for _, c := range cands {
		rivalMax := int32(0)
		for _, r := range cands {
			if r.auraType != spellAuraMeleeSlow {
				continue
			}
			if r.spellID == c.spellID && r.effectIndex == c.effectIndex && r.order == c.order {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, r.firstRank, cache) {
				continue
			}
			if absAuraAmount(r.amount) > absAuraAmount(rivalMax) {
				rivalMax = r.amount
			}
		}
		if absAuraAmount(rivalMax) >= absAuraAmount(c.amount) {
			continue
		}
		live = append(live, c.amount)
	}
	return live
}

// combatSlowCastFactor mirrors the cast-time arm of
// AuraEffect::HandleModCombatSpeedPct (SpellAuraEffects.cpp:3962/3967) via
// Unit::ApplyCastTimePercentMod (Unit.cpp:10867): each live 193/252 effect
// multiplies UNIT_MOD_CAST_SPEED — positive amounts divide by (1+amount/100)
// (haste), negative amounts multiply by (1+|amount|/100) (slow) — composing
// multiplicatively with the rating-haste divisor in calculateSpellCastTime.
func (s *session) combatSlowCastFactor() float64 {
	factor := 1.0
	for _, a := range s.combatSlowLiveAmounts() {
		if a > 0 {
			factor /= 1.0 + float64(a)/100.0
		} else {
			factor *= 1.0 + float64(-a)/100.0
		}
	}
	return factor
}

// attackPowerOfStatFold mirrors the dynamic legs of
// Player::UpdateAttackPowerAndDamage (StatSystem.cpp:466-477):
// SPELL_AURA_MOD_ATTACK_POWER_OF_STAT_PERCENT (268) and
// SPELL_AURA_MOD_RANGED_ATTACK_POWER_OF_STAT_PERCENT (212) add
// CalculatePct(GetStat(misc), amount) to the flat attack-power mods
// (the same bucket as the 99/124 flat legs). GetStat is the fully
// derived stat — base*basePct + items + aura flat, times total pct —
// which is what s.player.Stats holds after the 29/80/137 fold in
// calculatePlayerStats. Negative/out-of-range misc values hit no stat
// in the DBC-driven handlers' data (C++ reads UNIT_FIELD_STAT0+stat
// unchecked); Go guards 0..4 like the other of-stat folds.
func (s *session) attackPowerOfStatFold(auraType uint32) float32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var total float32
	stats := s.player.Stats
	for _, ae := range s.auraTypeMiscAmounts(auraType) {
		if ae.misc < 0 || int(ae.misc) >= len(stats) {
			continue
		}
		// C++ CalculatePct(GetStat, amount) is float (Util.h:66, Unit.h:858):
		// the per-aura values sum as floats and truncate once at the mods
		// field store (totalAttackPowerValue's int32(flat)); truncating per
		// aura here lost up to one AP per aura.
		total += float32(stats[ae.misc]) * float32(ae.amount) / 100
	}
	return total
}

// castingSpeedNotStackLiveAmounts mirrors the sub-1000 arm of
// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3888-3936):
// SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK (65) and SPELL_AURA_HASTE_SPELLS
// (216) route through the same handler. Amounts >= 1000 take the
// instant-cast path (hasInstantCastAura) and never reach the percent arm.
// Each remaining effect is gated by
// GetHighestExclusiveSameEffectSpellGroupValue(this, GetAuraType())
// (Unit.cpp:13967): rivals are the same aura type only, and the effect goes
// dormant when a same-type rival in a shared exclusive group carries
// |amount| >= its own (ties lose, C++ :3931). The surviving amounts feed
// Unit::ApplyCastTimePercentMod (Unit.cpp:10867).
func (s *session) castingSpeedNotStackLiveAmounts() []int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	var cands []statCandidate
	auras := s.loadedAuras()
	for i, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraCastingSpeedNotStack && effect.Aura != spellAuraHasteSpells {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			// Amounts >= 1000 stay in cands as rivals only: C++
			// GetHighestExclusiveSameEffectSpellGroupValue scans every
			// registered effect of the type (Unit.cpp:13975), so an
			// instant-cast rival still gates a sub-1000 effect dormant
			// (SpellAuraEffects.cpp:3928-3931); the live loop below
			// skips them as candidates.
			cands = append(cands, statCandidate{
				order:       i,
				spellID:     aura.SpellID,
				effectIndex: index,
				amount:      aura.Amounts[index],
				firstRank:   s.server.spellFirstRank(aura.SpellID),
				auraType:    effect.Aura,
			})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	cache := s.server.petAuraStackGroups()
	var live []int32
	for _, c := range cands {
		if c.amount >= 1000 {
			continue
		}
		rivalMax := int32(0)
		for _, r := range cands {
			if r.auraType != c.auraType {
				continue
			}
			if r.spellID == c.spellID && r.effectIndex == c.effectIndex && r.order == c.order {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, r.firstRank, cache) {
				continue
			}
			if absAuraAmount(r.amount) > absAuraAmount(rivalMax) {
				rivalMax = r.amount
			}
		}
		if absAuraAmount(rivalMax) >= absAuraAmount(c.amount) {
			continue
		}
		live = append(live, c.amount)
	}
	return live
}

// unitModCastSpeedFactor mirrors the full UNIT_MOD_CAST_SPEED float as read
// by the periodic-amplitude/duration arms (AuraEffect::CalculatePeriodic,
// SpellAuraEffects.cpp:605-613; Spell::DoSpellEffectHit, Spell.cpp:2888-2891;
// WorldObject::ModSpellDurationTime, Object.cpp:2498): the gear-rating
// divisor composes multiplicatively with the 65/216 aura factor
// (castingSpeedCastFactor, HandleModCastingSpeed, SpellAuraEffects.cpp:3933)
// and the 193/252 combat-slow factor (combatSlowCastFactor,
// HandleModCombatSpeedPct, SpellAuraEffects.cpp:3962-3967) — all three feed
// Unit::ApplyCastTimePercentMod (Unit.cpp:10867-10876).
func (s *session) unitModCastSpeedFactor() float64 {
	factor := s.castingSpeedCastFactor() * s.combatSlowCastFactor()
	// ApplyRatingMod (Player.cpp:5617-5619) feeds the signed rating
	// pct to ApplyCastTimePercentMod: a negative pct slows casts.
	// getSpellHastePct cannot return negative today (the rating
	// fold clamps at 0, aura_rating.go) — the unclamped
	// m_baseRatingValue leg is a carry; the divisor form is exact
	// for either sign.
	if hastePct := s.getSpellHastePct(); hastePct != 0 && hastePct > -100 {
		factor /= 1.0 + hastePct/100.0
	}
	return factor
}

// castingSpeedCastFactor mirrors the cast-time arm of
// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3933/3935) via
// Unit::ApplyCastTimePercentMod (Unit.cpp:10867): each live 65/216 effect
// multiplies UNIT_MOD_CAST_SPEED — positive amounts divide by (1+amount/100)
// (haste), negative amounts multiply by (1+|amount|/100) (slow) — composing
// multiplicatively with the combat-slow factor and the rating-haste divisor
// in calculateSpellCastTime.
func (s *session) castingSpeedCastFactor() float64 {
	factor := 1.0
	for _, a := range s.castingSpeedNotStackLiveAmounts() {
		if a > 0 {
			factor /= 1.0 + float64(a)/100.0
		} else {
			factor *= 1.0 + float64(-a)/100.0
		}
	}
	return factor
}
