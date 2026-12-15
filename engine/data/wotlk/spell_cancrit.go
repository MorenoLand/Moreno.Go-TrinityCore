package wotlk

// Can-crit custom attribute. Mirrors the SPELL_ATTR0_CU_CAN_CRIT arms of
// SpellMgr::LoadSpellInfoCustomAttributes
// (src/server/game/Spells/SpellMgr.cpp:2676-2690 and 2910-2941), which the
// server evaluates once per spell at load. Go computes the bit once per
// spell in Store.Spell and memoizes it in the Store (as part of the full
// AttributesCu word), so every consumer sees the load-time value.
//
// The spell_custom_attr DB bits, which the C++ ORs into AttributesCu
// before these arms (SpellMgr.cpp:2605-2651), are not folded here; the
// world crit gates OR the DB preset in via getSpellCustomAttr
// (spellCanCritWithCustomAttr in engine/world/spell_stats.go).

const (
	spellAttr2CantCrit            uint32 = 0x20000000 // SPELL_ATTR2_CANT_CRIT (SharedDefines.h:515), on AttributesEx1 (C++ AttributesEx2)
	spellAttr4InheritCritFromAura uint32 = 0x08000000 // SPELL_ATTR4_INHERIT_CRIT_FROM_AURA (SharedDefines.h:587), on AttributesEx4

	spellAttr0CuCanCrit uint32 = 0x00000080 // SPELL_ATTR0_CU_CAN_CRIT (SpellInfo.h:185)

	spellEffectPowerBurn = 62 // SPELL_EFFECT_POWER_BURN (SharedDefines.h:873)

	spellAuraPeriodicTriggerSpell           = 23  // SPELL_AURA_PERIODIC_TRIGGER_SPELL (SpellAuraDefines.h:103)
	spellAuraPeriodicTriggerSpellFromClient = 48  // SPELL_AURA_PERIODIC_TRIGGER_SPELL_FROM_CLIENT (SpellAuraDefines.h:128)
	spellAuraPeriodicTriggerSpellWithValue  = 227 // SPELL_AURA_PERIODIC_TRIGGER_SPELL_WITH_VALUE (SpellAuraDefines.h:307)
)

// initializeSpellCanCrit mirrors the SPELL_ATTR0_CU_CAN_CRIT arms of
// SpellMgr::LoadSpellInfoCustomAttributes: the per-effect arm
// (SpellMgr.cpp:2676-2690) sets the bit for crit-capable effects, then the
// later pass (SpellMgr.cpp:2910-2941) clears it for SPELL_ATTR2_CANT_CRIT
// spells, or sets it for a SPELL_ATTR4_INHERIT_CRIT_FROM_AURA spell whose
// periodic-trigger effect triggers a spell that can crit. lookup resolves
// triggered spells from raw DBC data, as in initializeSpellPositivity.
func initializeSpellCanCrit(spell *Spell, lookup func(uint32) (Spell, bool)) {
	if spellHasCanCritEffect(spell) {
		spell.AttributesCu |= spellAttr0CuCanCrit
	}
	if spell.AttributesEx1&spellAttr2CantCrit != 0 {
		spell.AttributesCu &^= spellAttr0CuCanCrit
	} else if spell.AttributesEx4&spellAttr4InheritCritFromAura != 0 &&
		spellInheritsCanCrit(spell, lookup) {
		spell.AttributesCu |= spellAttr0CuCanCrit
	}
}

// spellHasCanCritEffect mirrors the effect switch at SpellMgr.cpp:2676-2690.
func spellHasCanCritEffect(spell *Spell) bool {
	for j := range spell.Effects {
		switch spell.Effects[j].Effect {
		case spellEffectSchoolDamage, spellEffectHealthLeech, spellEffectHeal,
			spellEffectWeaponDamageNoschool, spellEffectWeaponPercentDamage,
			spellEffectWeaponDamage, spellEffectPowerBurn,
			spellEffectHealMechanical, spellEffectNormalizedWeaponDmg,
			spellEffectHealPct:
			return true
		}
	}
	return false
}

// spellInheritsCanCrit mirrors the found-scan at SpellMgr.cpp:2921-2936: any
// periodic-trigger aura effect (matched on ApplyAuraName alone, with no
// IsAura/TriggerSpell pre-check) whose trigger spell carries
// SPELL_ATTR0_CU_CAN_CRIT at the moment the C++ pass reaches spell.
func spellInheritsCanCrit(spell *Spell, lookup func(uint32) (Spell, bool)) bool {
	for j := range spell.Effects {
		switch spell.Effects[j].Aura {
		case spellAuraPeriodicTriggerSpell, spellAuraPeriodicTriggerSpellFromClient,
			spellAuraPeriodicTriggerSpellWithValue:
			if trigger, ok := lookup(spell.Effects[j].TriggerSpell); ok &&
				triggerCanCritVisibleTo(&trigger, spell.ID, lookup) {
				return true
			}
		}
	}
	return false
}

// triggerCanCritVisibleTo reports the SPELL_ATTR0_CU_CAN_CRIT state the C++
// clear/inherit pass (SpellMgr.cpp:2912-2941) would observe on trigger while
// processing the spell with ID viewerID. That pass walks mSpellInfoMap, a
// vector indexed by spell ID (SpellMgr.cpp:2566-2569), in ascending ID
// order, so a lower-ID trigger has already been through the pass (its
// SPELL_ATTR2_CANT_CRIT clear or inherit gain is visible), while a trigger
// with ID >= viewerID — including the spell triggering itself — still shows
// only its per-effect bit from the earlier arm.
func triggerCanCritVisibleTo(trigger *Spell, viewerID uint32, lookup func(uint32) (Spell, bool)) bool {
	if trigger.ID < viewerID {
		return spellFinalCanCrit(trigger, lookup)
	}
	return spellHasCanCritEffect(trigger)
}

// spellFinalCanCrit is the SPELL_ATTR0_CU_CAN_CRIT state after both C++ arms
// have run on spell. The inherit recursion only descends to lower spell IDs
// (see triggerCanCritVisibleTo), so it cannot cycle.
func spellFinalCanCrit(spell *Spell, lookup func(uint32) (Spell, bool)) bool {
	if spell.AttributesEx1&spellAttr2CantCrit != 0 {
		return false
	}
	if spellHasCanCritEffect(spell) {
		return true
	}
	return spell.AttributesEx4&spellAttr4InheritCritFromAura != 0 &&
		spellInheritsCanCrit(spell, lookup)
}
