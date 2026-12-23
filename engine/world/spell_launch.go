package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	glyphOfConflagrate      = 56235
	improvedFelhunterRank1  = 54037
	improvedFelhunterMana   = 54425
	spellIconImpFelhunter   = 214
	familyFlag1ShadowBite   = 0x400000
	familyFlag0Immolate     = 0x4
	familyFlag2Shadowflame  = 0x2
	playerAreaTargetMaximum = 10
)

// launchScale holds the factors DoEffectOnLaunchTarget applies after the damage bonuses (Spell.cpp:7755-7775).
type launchScale struct {
	avoid      float64
	capDivisor int
	chain      float64
	jump       int
}

func (l launchScale) apply(damage uint32) uint32 {
	if l.avoid != 1 {
		damage = uint32(float64(damage) * l.avoid)
	}
	if l.capDivisor > playerAreaTargetMaximum {
		damage = damage * playerAreaTargetMaximum / uint32(l.capDivisor)
	}
	return chainScaledAmount(damage, l.chain, l.jump)
}

func (s *session) launchScaleFor(ctx context.Context, targetGUID uint64, area bool, schoolMask uint32, capDivisor int, chain float64, jump int) launchScale {
	if !area {
		return launchScale{avoid: 1, chain: chain, jump: jump}
	}
	return launchScale{s.aoeDamageAvoidanceMultiplier(ctx, targetGUID, schoolMask), capDivisor, chain, jump}
}

// launchSpellDamage adds the caster's bonuses, then the launch factors, then deals the damage; fixed damage skips the done and taken bonuses.
func (s *session) launchSpellDamage(ctx context.Context, spell wotlk.Spell, targetGUID uint64, damage uint32, effectIndex int, scale launchScale, fixed, reflected bool, critBase float64) uint32 {
	if !fixed && (damage > 0 || spell.Effects[effectIndex].Effect != spellEffectSchoolDamage) {
		damage = s.spellDamageBonusDone(ctx, spell, true, damage, targetGUID, effectIndex, false, 1)
	}
	s.skipTakenBonus = fixed
	return s.executeDirectSpellDamageWithFlags(ctx, targetGUID, spell.ID, scale.apply(damage), uint8(normalizeSchoolMask(spell.SchoolMask)), false, false, reflected, critBase, false)
}

// conflagrate is the Conflagrate arm of EffectSchoolDMG (SpellEffects.cpp:397-438): it consumes Immolate or Shadowflame and sets the periodic effect's base on the cast's spell copy.
func (s *session) conflagrate(ctx context.Context, spell *wotlk.Spell, targetGUID uint64, level uint32) (int32, bool) {
	if s.server == nil || spell.SpellFamilyName != spellFamilyWarlock || spell.TargetAuraState != auraStateConflagrate || spell.SpellFamilyFlags[1]&0x40 != 0 && spell.SpellIconID == 2128 {
		return 0, false
	}
	var source *activeAura
	var sourceSpell wotlk.Spell
	amount := int32(0)
	for _, aura := range s.victimAurasForLookup(ctx, targetGUID) {
		if aura == nil || aura.Stopped || aura.CasterGUID != s.playerGUID {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != spellFamilyWarlock {
			continue
		}
		immolate := auraSpell.SpellFamilyFlags[0]&familyFlag0Immolate != 0
		if !immolate && auraSpell.SpellFamilyFlags[2]&familyFlag2Shadowflame == 0 {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) != 0 && spellEffectIsAuraEffect(eff) && eff.Aura == spellAuraPeriodicDamage {
				source, sourceSpell, amount = aura, auraSpell, aura.Amounts[index]
				break
			}
		}
		if immolate && source == aura {
			break
		}
	}
	if source == nil {
		return 0, false
	}
	total := int32(s.periodicDamageTaken(ctx, targetGUID, sourceSpell, uint32(max(amount, 0)))) * int32(s.spellMaxTicks(sourceSpell))
	percent := func(index int) int32 {
		return s.effectValue(*spell, spell.Effects[index], level)
	}
	bonus, periodic := int32(float32(total)*float32(percent(1))/100), int32(float32(total)*float32(percent(2))/100)
	if ticks := int32(s.spellMaxTicks(*spell)); ticks > 0 {
		spell.Effects[1].BasePoints = periodic / ticks
	}
	if !s.hasAura(glyphOfConflagrate) {
		s.removeTargetAura(ctx, targetGUID, source.SpellID)
	}
	return bonus, true
}

func (s *session) periodicDamageTaken(ctx context.Context, targetGUID uint64, spell wotlk.Spell, damage uint32) uint32 {
	ignored := s.rawAuraAmountsByMiscMask(spellAuraModIgnoreTargetResist, normalizeSchoolMask(spell.SchoolMask))
	if victim := s.server.findSessionByGUID(targetGUID); victim != nil && victim.player != nil {
		return spellDamageBonusTakenEx(damage, spell, spell.SchoolMask, victim, s.playerGUID, ignored, 1, 0)
	}
	if target, ok := s.getCombatTarget(ctx, targetGUID); ok {
		return creatureSpellDamageBonusTakenEx(s.server, damage, spell, spell.SchoolMask, creatureAuraKeyForTarget(target), s.playerGUID, ignored, 1, 0)
	}
	return damage
}

// shadowBiteEnergize returns mana to a warlock's pet when its owner has Improved Felhunter (SpellEffects.cpp:441-456).
func (s *session) shadowBiteEnergize(ctx context.Context, pet *creatureMotion, spell wotlk.Spell) {
	if s.server == nil || s.server.Data == nil || spell.SpellFamilyName != spellFamilyWarlock || spell.SpellFamilyFlags[1]&familyFlag1ShadowBite == 0 {
		return
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask&1 == 0 {
			continue
		}
		talent, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || talent.SpellFamilyName != spellFamilyWarlock || talent.SpellIconID != spellIconImpFelhunter || talent.Effects[0].Aura != spellAuraAddFlatModifier {
			continue
		}
		points := int32(8)
		if aura.SpellID == improvedFelhunterRank1 {
			points = 4
		}
		s.server.castCreatureSpellInternalWithBasePoints(ctx, pet, improvedFelhunterMana, 0, true, map[int]int32{0: points}, nil, false, 0, 0)
		return
	}
}
