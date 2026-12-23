package world

import (
	"context"
	"math/rand/v2"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	spellIconAnnihilation     = 2710
	spellIconBloodCakedStrike = 1736
	bloodStrikeGlyphSpell     = 59332
	deathKnightMeleeSetSpell  = 64736
	sealOfCommandUnleashed    = 20467
)

// weaponTotalPct is the TOTAL_PCT of the attack type's damage modifier (SpellEffects.cpp:3414-3425).
func (s *session) weaponTotalPct(ctx context.Context, attType protocol.WeaponAttackType) float64 {
	pct := s.meleeDamageDonePctMod(ctx, attType)
	if attType == protocol.OffAttack {
		pct *= 0.5
	}
	return pct
}

// weaponFamilyMods is the spell_bonus and totalDamagePercentMod part of Spell::EffectWeaponDmg (SpellEffects.cpp:3193-3385, 3453-3456).
func (s *session) weaponFamilyMods(ctx context.Context, spell wotlk.Spell, wd weaponDmgParams, targetGUID uint64, damage uint32) uint32 {
	var bonus int32
	pct := float32(1)
	addPct := func(value float32) { pct += pct * value / 100 }
	flags := spell.SpellFamilyFlags
	switch spell.SpellFamilyName {
	case spellFamilyRogue:
		if flags[1]&0x40000 != 0 || flags[0]&0x6000000 != 0 {
			if subclass, _, ok := s.equippedWeaponSubclass(ctx, wd.attType); ok && subclass == uint32(itemSubclassWeaponDagger) {
				pct *= 1.5
			}
		} else if flags[1]&0x6 != 0 && s.targetHasPoisonAura(ctx, targetGUID, spell) {
			pct *= 1.2
		}
	case spellFamilyPaladin:
		if spell.ID == sealOfCommandUnleashed {
			bonus = int32(0.08*s.totalAttackPowerValue(false)) + int32(0.13*float32(s.spellBaseDamageBonusDone(normalizeSchoolMask(spell.SchoolMask))))
		}
	case spellFamilyDruid:
		if flags[1]&0x400 == 0 && flags[0]&0x8800 != 0 && s.targetHasAuraState(ctx, targetGUID, auraStateBleeding, spell) {
			addPct(float32(s.rendAndTearPct()))
		}
	case spellFamilyHunter:
		if flags[1]&0x800000 != 0 {
			bonus = int32(0.4 * s.totalAttackPowerValue(true))
		}
	case spellFamilyDeathKnight:
		diseasePct := func(perDisease float32) {
			addPct(perDisease + perDisease*float32(s.glyphEffectZeroPct(deathKnightMeleeSetSpell))/100)
		}
		switch {
		case flags[0]&0x1 != 0: // Plague Strike
			addPct(float32(s.glyphEffectZeroPct(plagueStrikeGlyphSpell)))
		case flags[0]&0x400000 != 0: // Blood Strike
			diseasePct(float32(spell.Effects[2].CalcValue()) * float32(s.targetDiseasesByCaster(ctx, targetGUID, s.playerGUID)) / 2)
			if s.playerHasAuraSpell(bloodStrikeGlyphSpell) && s.victimHasAuraType(ctx, targetGUID, spellAuraModDecreaseSpeed) {
				addPct(20)
			}
		case flags[0]&0x10 != 0: // Death Strike
			if s.playerHasAuraSpell(deathStrikeGlyphSpell) {
				if glyph, found, err := s.server.Data.Spell(deathStrikeGlyphSpell); err == nil && found {
					addPct(float32(min(s.player.Powers[powerRunicPower], uint32(max(glyph.Effects[1].CalcValue(), 0)))))
				}
			}
		case flags[1]&0x20000 != 0: // Obliterate
			chance, _ := s.dummyAuraAmountByIconEffIndex(spellFamilyDeathKnight, spellIconAnnihilation, 0)
			diseases := s.targetDiseasesByCaster(ctx, targetGUID, s.playerGUID)
			if rand.Int32N(100) >= chance {
				s.removeTargetDiseases(ctx, targetGUID)
			}
			diseasePct(float32(spell.Effects[2].CalcValue()) * float32(diseases) / 2)
		case spell.SpellIconID == spellIconBloodCakedStrike:
			addPct(float32(s.targetDiseasesByCaster(ctx, targetGUID, s.playerGUID)) * 50)
		case flags[0]&0x1000000 != 0: // Heart Strike
			diseasePct(float32(spell.Effects[2].CalcValue()) * float32(s.targetDiseasesByCaster(ctx, targetGUID, s.playerGUID)))
		}
	}
	if bonus != 0 && wd.addTotalPct {
		bonus = int32(float64(bonus) * s.weaponTotalPct(ctx, wd.attType))
	}
	if bonus == 0 && pct == 1 {
		return damage
	}
	return uint32(max(int64(float32(int64(damage)+int64(bonus))*pct), 0))
}

// removeTargetDiseases is the remove arm of Unit::GetDiseasesByCaster (Unit.cpp:4795-4800).
func (s *session) removeTargetDiseases(ctx context.Context, targetGUID uint64) {
	for _, aura := range s.victimAurasForLookup(ctx, targetGUID) {
		if aura == nil || aura.Stopped || aura.CasterGUID != s.playerGUID {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || spell.DispelType != dispelDisease {
			continue
		}
		if auraHasType(aura, spell, spellAuraPeriodicDamage) || auraHasType(aura, spell, spellAuraLinked) {
			s.removeTargetAura(ctx, targetGUID, aura.SpellID)
		}
	}
}

func auraHasType(aura *activeAura, spell wotlk.Spell, auraType uint32) bool {
	for i, eff := range spell.Effects {
		if aura.EffectMask&(1<<uint(i)) != 0 && spellEffectIsAuraEffect(eff) && eff.Aura == auraType {
			return true
		}
	}
	return false
}

// victimHasAuraType is Unit::HasAuraType on a spell target.
func (s *session) victimHasAuraType(ctx context.Context, targetGUID uint64, auraType uint32) bool {
	for _, aura := range s.victimAurasForLookup(ctx, targetGUID) {
		if aura == nil || aura.Stopped {
			continue
		}
		if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found && auraHasType(aura, spell, auraType) {
			return true
		}
	}
	return false
}
