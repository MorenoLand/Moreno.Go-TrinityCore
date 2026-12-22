package world

import (
	"context"
	"strconv"
	"strings"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// auraModOffhandDamagePct is SPELL_AURA_MOD_OFFHAND_DAMAGE_PCT (122) — the
// off-hand-only percent leg of Unit::UpdateDamagePctDoneMods.
const auraModOffhandDamagePct uint32 = 122 // SPELL_AURA_MOD_OFFHAND_DAMAGE_PCT (Unit.cpp:9412-9413)

// attackFitsAuraRequirement mirrors Player::CheckAttackFitToAuraRequirement
// (Player.cpp:7945-7954): the aura's spell applies to the given attack type
// when it carries no equipped-item requirement (EquippedItemClass == -1), or
// the useable weapon for that attack type fits the spell's class/subclass
// requirement. The weapon lookup is Player::GetWeaponForAttack(useable=true)
// (Player.cpp:10083-10109) via equippedWeaponInstance: the equipped weapon of
// ITEM_CLASS_WEAPON in the attack type's slot (mainhand/offhand/ranged),
// unbroken; in feral form (cat/bear/dire bear) it returns null, so
// item-requiring spells never fit. The fit test is
// Item::IsFitToSpellRequirements' non-enchant arm (Item.cpp:804-819): class
// equality plus the subclass mask (0 = any subclass). Aura spells are never
// enchant spells, so the vellum and inventory-type arms are vacuous.
func (s *session) attackFitsAuraRequirement(ctx context.Context, spell wotlk.Spell, attackType protocol.WeaponAttackType) bool {
	if spell.EquippedItemClass < 0 {
		return true
	}
	if s == nil || s.server == nil {
		return false
	}
	if s.player.isInFeralForm() { // FORM_CAT, FORM_BEAR, FORM_DIREBEAR
		return false
	}
	var slot uint8
	switch attackType {
	case protocol.BaseAttack:
		slot = equipSlotMainhand
	case protocol.OffAttack:
		slot = equipSlotOffhand
	case protocol.RangedAttack:
		slot = equipSlotRanged
	default:
		// GetWeaponForAttack returns null for any other attack type
		// (Player.cpp:10091), so the requirement never fits.
		return false
	}
	// GetWeaponForAttack(useable=true) rides GetUseableItemByPos
	// (Player.cpp:10045-10050), which returns null when the attack type
	// cannot be used (Unit::CanUseAttackType, Unit.cpp:2462-2476): a
	// disarmed weapon never satisfies the requirement.
	if s.player != nil {
		switch attackType {
		case protocol.BaseAttack:
			if s.player.UnitFlags&unitFlagDisarmed != 0 {
				return false
			}
		case protocol.OffAttack:
			if s.player.UnitFlags2&unitFlag2DisarmOffhand != 0 {
				return false
			}
		case protocol.RangedAttack:
			if s.player.UnitFlags2&unitFlag2DisarmRanged != 0 {
				return false
			}
		}
	}
	_, entry := s.equippedWeaponInstance(ctx, slot, true)
	if entry == 0 {
		return false
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, entry)
	return ok && int32(info.Class) == spell.EquippedItemClass &&
		(spell.EquippedItemSubClass == 0 || spell.EquippedItemSubClass&(1<<info.SubClass) != 0)
}

// damageDoneAuraAmounts iterates the live effects of the given aura type on
// the player, yielding each effect's amount after the
// CheckAttackFitToAuraRequirement weapon-fit gate for the attack type. Misc
// mask 0 disables the misc filter: the 122 off-hand leg carries no misc gate
// in C++ (Unit.cpp:9412-9413). Amount resolution mirrors
// auraTypeModifiersByMiscMask (stored amount, then BasePoints); auras whose
// spell data is missing are skipped since the gate needs the spell's
// equipped-item requirement (the crit-fold gate helper does the same). The
// amounts run through the Same Effect Stack Rule like the
// GetTotalAuraModifierByMiscMask / GetTotalAuraMultiplierByMiscMask folds
// (Unit.cpp:4937-4956) the callers twin; the raw list read the grouped
// effects in full.
func (s *session) damageDoneAuraAmounts(ctx context.Context, auraType uint32, miscMask uint32, attackType protocol.WeaponAttackType) []int32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	var cands []auraModifierCandidate
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if !s.attackFitsAuraRequirement(ctx, spell, attackType) {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			if miscMask != 0 && uint32(effect.MiscValue)&miscMask == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == auraType && (miscMask == 0 || uint32(aura.MiscValue)&miscMask != 0) && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
		}
	}
	return s.gatedAuraModifierAmounts(auraType, cands)
}

// meleeDamageDoneFlat mirrors the TOTAL_VALUE arm of Unit::UpdateDamageDoneMods
// (Unit.cpp:9334-9360): per attack type, the flat sum of
// SPELL_AURA_MOD_DAMAGE_DONE (13) effects whose misc value carries the NORMAL
// school bit (SPELL_SCHOOL_MASK_NORMAL) and which pass the
// CheckAttackFitToAuraRequirement weapon-fit gate (Player.cpp:7945-7954).
func (s *session) meleeDamageDoneFlat(ctx context.Context, attackType protocol.WeaponAttackType) int32 {
	return s.meleeDamageDoneFlatForSchool(ctx, attackType, spellSchoolMaskNormal)
}

// meleeDamageDoneFlatForSchool is meleeDamageDoneFlat for an arbitrary
// school mask — the second weapon-damage component's Done fold runs on its
// own school (CalculateMeleeDamage, Unit.cpp:1236, schoolMask per component).
func (s *session) meleeDamageDoneFlatForSchool(ctx context.Context, attackType protocol.WeaponAttackType, schoolMask uint32) int32 {
	var total int32
	for _, amt := range s.damageDoneAuraAmounts(ctx, spellAuraModDamageDone, schoolMask, attackType) {
		total += amt
	}
	return total
}

const (
	itemEnchantmentTypeDamage = 2 // ITEM_ENCHANTMENT_TYPE_DAMAGE (DBCEnums.h:357)
	itemEnchantmentTypeTotem  = 6 // ITEM_ENCHANTMENT_TYPE_TOTEM (DBCEnums.h:361)
)

// meleeEnchantDamageFlat mirrors the Player-only enchant legs of
// Player::UpdateDamageDoneMods (Player.cpp:5332-5385): over the 12
// enchantment slots of the useable weapon for the attack type, each
// ITEM_ENCHANTMENT_TYPE_DAMAGE effect adds its EffectPointsMin, and each
// ITEM_ENCHANTMENT_TYPE_TOTEM effect adds EffectPointsMin * Delay/1000
// for shamans (Rockbiter Weapon). The Unit::UpdateDamageDoneMods base
// (aura 13, TOTAL_VALUE) lives in meleeDamageDoneFlat; both legs share
// the TOTAL_VALUE slot, so consumers add this beside it. The C++
// skipEnchantSlot (remove path, Player.cpp:13964/:14232) is vacuous in
// the live fold: a removed enchant is already gone from the
// item_instance row when the fold runs. A missing or broken weapon, a
// feral form (GetWeaponForAttack(useable=true), Player.cpp:10083-10109),
// or a missing SpellItemEnchantment entry reads as 0, like C++'s null
// checks.
func (s *session) meleeEnchantDamageFlat(ctx context.Context, attackType protocol.WeaponAttackType) float64 {
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil {
		return 0
	}
	if s.player.isInFeralForm() {
		return 0
	}
	var slot uint8
	switch attackType {
	case protocol.OffAttack:
		slot = equipSlotOffhand
	case protocol.RangedAttack:
		slot = equipSlotRanged
	default:
		slot = equipSlotMainhand
	}
	instanceGUID, entry := s.equippedWeaponInstance(ctx, slot, true)
	if instanceGUID == 0 || entry == 0 {
		return 0
	}
	template, ok := s.server.getItemStoreTemplateInfo(ctx, entry)
	if !ok {
		return 0
	}
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var enchantments string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ? LIMIT 1`,
		instanceGUID).Scan(&enchantments); err != nil {
		return 0
	}
	fields := strings.Fields(enchantments)
	var total float64
	for enchantSlot := 0; enchantSlot < 12; enchantSlot++ {
		fieldIndex := enchantSlot * 3
		if fieldIndex >= len(fields) {
			continue
		}
		enchantID, err := strconv.ParseUint(fields[fieldIndex], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		enchantment, found, err := s.server.Data.SpellItemEnchantment(uint32(enchantID))
		if err != nil || !found {
			continue
		}
		for index, effect := range enchantment.Effects {
			switch effect {
			case itemEnchantmentTypeDamage:
				total += float64(enchantment.EffectPointsMin[index])
			case itemEnchantmentTypeTotem:
				if s.player.Class == 7 { // CLASS_SHAMAN
					total += float64(enchantment.EffectPointsMin[index]) * float64(template.Delay) / 1000.0
				}
			}
		}
	}
	return total
}

// meleeDamageDonePctMod mirrors the aura legs of the TOTAL_PCT arm of
// Unit::UpdateDamagePctDoneMods (Unit.cpp:9380-9416): per attack type, the
// same-effect-gated product of (1 + amount/100) over
// SPELL_AURA_MOD_DAMAGE_PERCENT_DONE (79) effects with the NORMAL school bit
// passing the weapon-fit gate, times the gated
// SPELL_AURA_MOD_OFFHAND_DAMAGE_PCT (122) product for the off hand (122
// carries no misc/school gate in C++, only CheckAttackFitToAuraRequirement).
// The C++ 0.5 off-hand factor seeds the same TOTAL_PCT group
// (Unit.cpp:9393-9395, constructor :353); Go folds it at the composition
// sites (executeMeleeSwing, spellWeaponSwingDamage, display ranges) so the
// elemental-school arm can drop the whole TOTAL_PCT fold, 0.5 included
// (CalculateMeleeDamage addPctMods, Unit.cpp:1231-1237).
func (s *session) meleeDamageDonePctMod(ctx context.Context, attackType protocol.WeaponAttackType) float64 {
	return s.meleeDamageDonePctModForSchool(ctx, attackType, spellSchoolMaskNormal)
}

// meleeDamageDonePctModForSchool is meleeDamageDonePctMod for an arbitrary
// school mask — the second weapon-damage component's Done fold runs on its
// own school (CalculateMeleeDamage, Unit.cpp:1236). The 122 off-hand arm
// carries no misc gate in C++ and rides along unchanged; the 0.5 off-hand
// penalty is not part of this fold (it lives in executeMeleeSwing, and
// CalculateMinMaxDamage's second-component arm ignores mods entirely,
// StatSystem.cpp:519-530).
func (s *session) meleeDamageDonePctModForSchool(ctx context.Context, attackType protocol.WeaponAttackType, schoolMask uint32) float64 {
	mod := 1.0
	for _, amt := range s.damageDoneAuraAmounts(ctx, auraModDamagePercentDone, schoolMask, attackType) {
		mod *= 1 + float64(amt)/100
	}
	if attackType == protocol.OffAttack {
		for _, amt := range s.damageDoneAuraAmounts(ctx, auraModOffhandDamagePct, 0, attackType) {
			mod *= 1 + float64(amt)/100
		}
	}
	return mod
}

// playerDamageDisplayRanges composes the UNIT_FIELD_MIN/MAXDAMAGE,
// MIN/MAXOFFHANDDAMAGE and MIN/MAXRANGEDDAMAGE display values from the raw
// weapon rows in playerState: ((weapon + TOTAL_VALUE) * TOTAL_PCT) per
// Player::CalculateMinMaxDamage (StatSystem.cpp:590-591), with TOTAL_VALUE
// the aura-13 flat plus the enchant leg (Player::UpdateDamageDoneMods,
// Player.cpp:5332-5385) and TOTAL_PCT the 79/122 product with the 0.5
// off-hand factor (Unit::UpdateDamagePctDoneMods, Unit.cpp:9380-9416). The
// second weapon-damage row rides inside the main/off state rows and is
// added back raw after the fold (CalculateMinMaxDamage damageIndex > 0,
// StatSystem.cpp:519-530; UpdateDamagePhysical sums both rows,
// StatSystem.cpp:62-92); the ranged row has no separate second-row state,
// so its extra row stays inside the fold. The AP/14
// BASE_VALUE leg is not in the state rows and stays out, matching the
// buildValues display composition in player_state.go.
func (s *session) playerDamageDisplayRanges(ctx context.Context) (minMain, maxMain, minOff, maxOff, minRanged, maxRanged float32) {
	if s == nil || s.player == nil {
		return 0, 0, 0, 0, 0, 0
	}
	compose := func(base float32, attackType protocol.WeaponAttackType) float32 {
		flat := float64(s.meleeDamageDoneFlat(ctx, attackType)) + s.meleeEnchantDamageFlat(ctx, attackType)
		pct := s.meleeDamageDonePctMod(ctx, attackType)
		if attackType == protocol.OffAttack {
			pct *= 0.5
		}
		return float32((float64(base) + flat) * pct)
	}
	minMain = compose(s.player.MinDamage-s.player.MinSecondDamage, protocol.BaseAttack) + s.player.MinSecondDamage
	maxMain = compose(s.player.MaxDamage-s.player.MaxSecondDamage, protocol.BaseAttack) + s.player.MaxSecondDamage
	minOff = compose(s.player.MinOffhandDamage-s.player.MinOffhandSecondDamage, protocol.OffAttack) + s.player.MinOffhandSecondDamage
	maxOff = compose(s.player.MaxOffhandDamage-s.player.MaxOffhandSecondDamage, protocol.OffAttack) + s.player.MaxOffhandSecondDamage
	minRanged = compose(s.player.MinRangedDamage, protocol.RangedAttack)
	maxRanged = compose(s.player.MaxRangedDamage, protocol.RangedAttack)
	// Unit::UpdateDamagePhysical (StatSystem.cpp:79-88) writes the six
	// ranges through SetStatFloatValue (Object.cpp:756-762): a negative
	// total clamps at 0 on the wire.
	for _, v := range []*float32{&minMain, &maxMain, &minOff, &maxOff, &minRanged, &maxRanged} {
		if *v < 0 {
			*v = 0
		}
	}
	return minMain, maxMain, minOff, maxOff, minRanged, maxRanged
}

// creatureDamageDoneTotalPct is the creature TOTAL_PCT group value of
// Unit::UpdateDamagePctDoneMods (Unit.cpp:9380-9416) for one attack type:
// the gated 79 NORMAL-school product, times the gated 122 product and the
// 0.5 factor on the off hand. Unit::CheckAttackFitToAuraRequirement returns
// true for non-players (Unit.h:1416), so no weapon-fit gate applies.
func (s *Server) creatureDamageDoneTotalPct(key creatureAuraKey, offhand bool) float64 {
	pct := s.creatureAuraDamageDonePct(key)
	if offhand {
		for _, amt := range creatureAuraModifiersUnmasked(s, key, auraModOffhandDamagePct) {
			pct *= 1 + float64(amt)/100
		}
		pct *= 0.5
	}
	return pct
}

// meleeDamageDoneVersusMod mirrors the school-independent versus legs of
// Unit::MeleeDamageBonusDone (Unit.cpp:8061-8068), which C++ runs on every
// melee swing (CalculateMeleeDamage, Unit.cpp:1236): the
// MOD_DAMAGE_DONE_VERSUS (168) multiplier over the caster's auras whose
// misc creature-type mask intersects the victim's, and the
// MOD_DAMAGE_DONE_VERSUS_AURASTATE (303) multiplier over the caster's auras
// whose misc aura state is active on the victim. Unlike the NORMAL-school
// arm of MeleeDamageBonusDone (baked into the weapon-damage base in C++ and
// into meleeDamageDonePctMod in Go), these legs are NOT gated by
// SPELL_ATTR6_LIMIT_PCT_DAMAGE_MODS, so they ride on top of the existing
// fold. Creature attackers keep the gap: no versus aura infra.
func (s *session) meleeDamageDoneVersusMod(ctx context.Context, targetGUID uint64) float64 {
	mod := 1.0
	// MOD_DAMAGE_DONE_VERSUS (Unit.cpp:8061): GetTotalAuraMultiplierByMiscMask
	// over the victim's creature-type mask.
	if typMask, _ := s.targetCreatureTypeMask(ctx, targetGUID); typMask != 0 {
		for _, amt := range s.auraTypeModifiersByMiscMask(auraModDamageDoneVersus, typMask) {
			mod *= 1 + float64(amt)/100
		}
	}
	// MOD_DAMAGE_DONE_VERSUS_AURASTATE (Unit.cpp:8064-8068): the predicate is
	// victim->HasAuraState(misc) — the same read as the spell-side 303 leg in
	// spellDamagePctDone.
	for _, ae := range s.auraTypeMiscAmounts(auraModDamageDoneVersusAurastate) {
		if s.targetHasAuraState(ctx, targetGUID, uint32(ae.misc), wotlk.Spell{}) {
			mod *= 1 + float64(ae.amount)/100
		}
	}
	return mod
}

// meleeCritDamageBonus mirrors the MELEE_HIT_CRIT leg of
// Unit::CalculateMeleeDamage (Unit.cpp:1302-1319): after the x2, AddPct the
// victim's MOD_ATTACKER_MELEE_CRIT_DAMAGE (203) / MOD_ATTACKER_RANGED_CRIT_DAMAGE
// (204) total, the attacker's MOD_CRIT_DAMAGE_BONUS (163) product-by-school
// minus one, and the attacker's MOD_CRIT_PERCENT_VERSUS (169) sum by the
// victim's creature-type mask. Runs on the doubled damage, ahead of the
// resilience reduction, exactly like the C++ loop.
func (s *session) meleeCritDamageBonus(ctx context.Context, damage uint32, targetGUID uint64, target combatTarget, ranged bool) uint32 {
	return s.meleeCritDamageBonusForSchool(ctx, damage, targetGUID, target, ranged, spellSchoolMaskNormal)
}

// meleeCritDamageBonusForSchool is meleeCritDamageBonus for an arbitrary
// school mask — the second weapon-damage component's 163 fold reads its
// own school (CalculateMeleeDamage, Unit.cpp:1309).
func (s *session) meleeCritDamageBonusForSchool(ctx context.Context, damage uint32, targetGUID uint64, target combatTarget, ranged bool, schoolMask uint32) uint32 {
	if damage == 0 || s == nil || s.server == nil {
		return damage
	}
	critAura := uint32(spellAuraModAttackerMeleeCritDmg)
	if ranged {
		critAura = uint32(spellAuraModAttackerRangedCritDmg)
	}
	var mod float64
	if vs := s.server.findSessionByGUID(targetGUID); vs != nil && vs.player != nil {
		mod += float64(vs.totalAuraModifier(critAura))
	} else if target.GUID != 0 {
		mod += float64(creatureAuraModifierSum(s.server, creatureAuraKeyForTarget(target), critAura))
	}
	// The 163 fold carries the Same Effect Stack Rule gating plus the passive
	// talent and meta-gem legs, matching the spell-crit twin.
	mod += (s.critDamageAuraMultiplier(schoolMask) - 1.0) * 100
	if typMask, _ := s.targetCreatureTypeMask(ctx, targetGUID); typMask != 0 {
		for _, amt := range s.auraTypeModifiersByMiscMask(spellAuraModCritPercentVersus, typMask) {
			mod += float64(amt)
		}
	}
	if mod != 0 {
		nd := float64(damage) * (1 + mod/100)
		if nd < 0 {
			nd = 0
		}
		damage = uint32(nd)
	}
	return damage
}
