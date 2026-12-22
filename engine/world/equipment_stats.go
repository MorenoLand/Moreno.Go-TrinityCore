package world

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

type equippedItemStats struct {
	Slot      int64
	Armor     int64
	Block     int64
	Delay     int64
	MinDamage float64
	MaxDamage float64
	// DamageType is Damage[0].DamageType (dmg_type1): the primary
	// weapon school (Player::GetMeleeDamageSchoolMask, Player.cpp:7832).
	DamageType uint32
	Class      uint32
	SubClass   uint32
	// Player::_ApplyWeaponDamage (Player.cpp:7772-7812) stores all five
	// damage rows; UpdateDamagePhysical sums only the first two
	// (MAX_ITEM_PROTO_DAMAGES=2, StatSystem.cpp:62-92) — rows 3..5 are
	// dead in C++. The second row feeds raw weapon damage only
	// (CalculateMinMaxDamage, StatSystem.cpp:519-530).
	ExtraMinDamage [4]float64
	ExtraMaxDamage [4]float64
	// Damage[1..4] schools (ItemTemplate::Damage[i].DamageType); index 0
	// is the second component C++ rolls separately (CalculateMeleeDamage,
	// Unit.cpp:1227-1260) — its school decides its armor/resist/absorb
	// treatment. Indices 1..3 are dead in C++ (MAX_ITEM_PROTO_DAMAGES=2).
	ExtraDamageType [4]uint32
	// Player::_ApplyItemBonuses applies the template resists as
	// UNIT_MOD_RESISTANCE_HOLY..ARCANE BASE_VALUE (Player.cpp:7735-7752);
	// index 1..6 mirrors state.Resistances (0 is armor).
	Resists        [6]int64
	StatTypes      [10]int64
	StatValues     [10]int64
	StatsCount     int64
	SpellIDs       [5]int64
	SpellTriggers  [5]int64
	Enchantments   string
	MaxDurability  uint32
	Durability     uint32
	RandomProperty int32
	ItemLevel      uint32
	Quality        uint32
	InventoryType  uint32
	RandomSuffix   uint32
	SocketColors   [3]uint32
	// ScalingStatDistribution/Value (ItemTemplate): when set, the stats,
	// armor, spell power and weapon damage come from ScalingStatValues at
	// min(level, Maxlevel) instead of the template rows
	// (Player::_ApplyItemBonuses, Player.cpp:7506-7533).
	ScalingStatDistribution uint32
	ScalingStatValue        uint32
	// ArmorDamageModifier (ItemTemplate float): Player::_ApplyItemBonuses
	// (Player.cpp:7708-7729) subtracts it from the template armor and
	// re-adds it as UNIT_MOD_ARMOR TOTAL_VALUE.
	ArmorDamageModifier float64
}

const (
	itemEnchantmentTypeEquipSpell = 3
	itemEnchantmentTypeResistance = 4
	itemEnchantmentTypeStat       = 5
	itemModMana                   = 0
	itemModHealth                 = 1
	itemModSpellPower             = 45
)

type PlayerItemStatBonus struct {
	Health            uint32
	Mana              uint32
	Stats             [5]uint32
	CombatRatings     [25]uint32
	AttackPower       uint32
	RangedAttackPower uint32
	SpellPower        uint32
	SpellPenetration  uint32
	ManaRegen         uint32
	HealthRegen       uint32
	BlockValue        uint32
}

func ResolvePlayerItemStatBonus(itemMod uint32, value int64) PlayerItemStatBonus {
	amount := uint32(value)
	var bonus PlayerItemStatBonus
	switch itemMod {
	case 0:
		bonus.Mana = amount
	case 1:
		bonus.Health = amount
	case 3:
		bonus.Stats[1] = amount
	case 4:
		bonus.Stats[0] = amount
	case 5:
		bonus.Stats[3] = amount
	case 6:
		bonus.Stats[4] = amount
	case 7:
		bonus.Stats[2] = amount
	// Player::_ApplyItemBonuses (Player.cpp:7517-7533) writes gear ratings at
	// the raw CombatRating index (Unit.h:280-307: CR_DEFENSE_SKILL=1 ..
	// CR_ARMOR_PENETRATION=24), and every reader (playerCombatRatingBonus,
	// melee_stats.go, resilience.go, PLAYER_FIELD_COMBAT_RATING_1+cr) indexes
	// state.CombatRatings by that same raw value — never CR-1.
	case 12:
		bonus.CombatRatings[1] = amount
	case 13:
		bonus.CombatRatings[2] = amount
	case 14:
		bonus.CombatRatings[3] = amount
	case 15:
		bonus.CombatRatings[4] = amount
	case 16:
		bonus.CombatRatings[5] = amount
	case 17:
		bonus.CombatRatings[6] = amount
	case 18:
		bonus.CombatRatings[7] = amount
	case 19:
		bonus.CombatRatings[8] = amount
	case 20:
		bonus.CombatRatings[9] = amount
	case 21:
		bonus.CombatRatings[10] = amount
	case 22:
		bonus.CombatRatings[11] = amount
	case 23:
		bonus.CombatRatings[12] = amount
	case 24:
		bonus.CombatRatings[13] = amount
	case 25:
		bonus.CombatRatings[14] = amount
	case 26:
		bonus.CombatRatings[15] = amount
	case 27:
		bonus.CombatRatings[16] = amount
	case 28:
		bonus.CombatRatings[17] = amount
	case 29:
		bonus.CombatRatings[18] = amount
	case 30:
		bonus.CombatRatings[19] = amount
	case 31:
		bonus.CombatRatings[5], bonus.CombatRatings[6], bonus.CombatRatings[7] = amount, amount, amount
	case 32:
		bonus.CombatRatings[8], bonus.CombatRatings[9], bonus.CombatRatings[10] = amount, amount, amount
	case 33:
		bonus.CombatRatings[11], bonus.CombatRatings[12], bonus.CombatRatings[13] = amount, amount, amount
	case 34:
		bonus.CombatRatings[14], bonus.CombatRatings[15], bonus.CombatRatings[16] = amount, amount, amount
	case 35:
		bonus.CombatRatings[14], bonus.CombatRatings[15], bonus.CombatRatings[16] = amount, amount, amount
	case 36:
		bonus.CombatRatings[17], bonus.CombatRatings[18], bonus.CombatRatings[19] = amount, amount, amount
	case 37:
		bonus.CombatRatings[23] = amount
	case 38:
		// ITEM_MOD_ATTACK_POWER (Player.cpp:7659-7662): melee AND ranged
		// UNIT_MOD_ATTACK_POWER_* both get TOTAL_VALUE.
		bonus.AttackPower = amount
		bonus.RangedAttackPower = amount
	case 39:
		bonus.RangedAttackPower = amount
	case 43:
		bonus.ManaRegen = amount
	case 44:
		bonus.CombatRatings[24] = amount
	case 45:
		bonus.SpellPower = amount
	case 46:
		bonus.HealthRegen = amount
	case 47:
		bonus.SpellPenetration = amount
	case 48:
		bonus.BlockValue = amount
	}
	return bonus
}

func (s *session) applyPlayerItemStat(state *playerState, itemMod uint32, value int64) {
	if s == nil || state == nil || value == 0 {
		return
	}
	bonus := ResolvePlayerItemStatBonus(itemMod, value)
	state.ItemHealthBonus += bonus.Health
	state.ItemManaBonus += bonus.Mana
	for index, rating := range bonus.CombatRatings {
		state.CombatRatings[index] += rating
	}
	for index, stat := range bonus.Stats {
		state.Stats[index] += stat
	}
	state.AttackPower += bonus.AttackPower
	state.RangedAttackPower += bonus.RangedAttackPower
	state.SpellPower += bonus.SpellPower
	state.BaseSpellPower += bonus.SpellPower
	state.SpellPenetration += bonus.SpellPenetration
	state.Block += bonus.BlockValue
	state.ItemManaRegenBonus += bonus.ManaRegen
	state.ItemHealthRegenBonus += bonus.HealthRegen
	if bonus.SpellPower > 0 {
		s.setAchievementCriteria(criteriaTypeHighestSpellpower, 0, state.SpellPower)
	}
}

// scalingStatsFor mirrors Player::GetScalingStatDistributionFor and
// Player::GetScalingStatValuesFor (Player.cpp:7484-7504): the distribution
// row for the template, then the values row at min(level, Maxlevel). A
// zero distribution/value, a missing row, or an unloadable DBC file reads
// as no scaling data and the caller falls back to the template rows, like
// the C++ null legs.
func (s *session) scalingStatsFor(level uint32, item equippedItemStats) (wotlk.ScalingStatDistributionEntry, wotlk.ScalingStatValuesEntry, bool) {
	if s == nil || s.server == nil || s.server.Data == nil || item.ScalingStatDistribution == 0 || item.ScalingStatValue == 0 {
		return wotlk.ScalingStatDistributionEntry{}, wotlk.ScalingStatValuesEntry{}, false
	}
	ssd, found, err := s.server.Data.ScalingStatDistribution(item.ScalingStatDistribution)
	if err != nil || !found {
		return wotlk.ScalingStatDistributionEntry{}, wotlk.ScalingStatValuesEntry{}, false
	}
	ssv, found, err := s.server.Data.ScalingStatValues(min(level, ssd.Maxlevel))
	if err != nil || !found {
		return wotlk.ScalingStatDistributionEntry{}, wotlk.ScalingStatValuesEntry{}, false
	}
	return ssd, ssv, true
}

func (s *session) loadEquippedItemStats(ctx context.Context, state *playerState) ([]equippedItemStats, error) {
	if s == nil || s.server == nil || state == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil, nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.slot, ii.itemEntry, COALESCE(ii.enchantments, ''), COALESCE(ii.durability, 0), COALESCE(ii.randomPropertyId, 0)
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < 19`, state.GUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	template, err := s.server.WorldStore.DB.PrepareContext(ctx, `SELECT armor, block, delay, dmg_min1, dmg_max1, dmg_type1, class, subclass,
		dmg_min2, dmg_max2, dmg_min3, dmg_max3, dmg_min4, dmg_max4, dmg_min5, dmg_max5,
		dmg_type2, dmg_type3, dmg_type4, dmg_type5,
		holy_res, fire_res, nature_res, frost_res, shadow_res, arcane_res,
		stat_type1, stat_value1, stat_type2, stat_value2, stat_type3, stat_value3, stat_type4, stat_value4,
		stat_type5, stat_value5, stat_type6, stat_value6, stat_type7, stat_value7, stat_type8, stat_value8,
		stat_type9, stat_value9, stat_type10, stat_value10, MaxDurability, ItemLevel, Quality, InventoryType, RandomSuffix, SocketColor_1, SocketColor_2, SocketColor_3, ScalingStatDistribution, ScalingStatValue, ArmorDamageModifier, StatsCount, spellid_1, spelltrigger_1, spellid_2, spelltrigger_2, spellid_3, spelltrigger_3, spellid_4, spelltrigger_4, spellid_5, spelltrigger_5 FROM item_template WHERE entry = ?`)
	if err != nil {
		return nil, err
	}
	defer template.Close()
	var items []equippedItemStats
	for rows.Next() {
		var item equippedItemStats
		var entry uint32
		if err := rows.Scan(&item.Slot, &entry, &item.Enchantments, &item.Durability, &item.RandomProperty); err != nil {
			return nil, err
		}
		err := template.QueryRowContext(ctx, entry).Scan(&item.Armor, &item.Block, &item.Delay, &item.MinDamage, &item.MaxDamage, &item.DamageType, &item.Class, &item.SubClass,
			&item.ExtraMinDamage[0], &item.ExtraMaxDamage[0], &item.ExtraMinDamage[1], &item.ExtraMaxDamage[1],
			&item.ExtraMinDamage[2], &item.ExtraMaxDamage[2], &item.ExtraMinDamage[3], &item.ExtraMaxDamage[3],
			&item.ExtraDamageType[0], &item.ExtraDamageType[1], &item.ExtraDamageType[2], &item.ExtraDamageType[3],
			&item.Resists[0], &item.Resists[1], &item.Resists[2], &item.Resists[3], &item.Resists[4], &item.Resists[5],
			&item.StatTypes[0], &item.StatValues[0], &item.StatTypes[1], &item.StatValues[1], &item.StatTypes[2], &item.StatValues[2], &item.StatTypes[3], &item.StatValues[3],
			&item.StatTypes[4], &item.StatValues[4], &item.StatTypes[5], &item.StatValues[5], &item.StatTypes[6], &item.StatValues[6], &item.StatTypes[7], &item.StatValues[7],
			&item.StatTypes[8], &item.StatValues[8], &item.StatTypes[9], &item.StatValues[9], &item.MaxDurability, &item.ItemLevel, &item.Quality, &item.InventoryType, &item.RandomSuffix, &item.SocketColors[0], &item.SocketColors[1], &item.SocketColors[2], &item.ScalingStatDistribution, &item.ScalingStatValue, &item.ArmorDamageModifier, &item.StatsCount, &item.SpellIDs[0], &item.SpellTriggers[0], &item.SpellIDs[1], &item.SpellTriggers[1], &item.SpellIDs[2], &item.SpellTriggers[2], &item.SpellIDs[3], &item.SpellTriggers[3], &item.SpellIDs[4], &item.SpellTriggers[4])
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// StatsCount loads as uint8 then clamps to 10
		// (ObjectMgr.cpp:2894-2900): -1 wraps to 255, then 10.
		item.StatsCount = int64(uint8(item.StatsCount))
		if item.StatsCount > 10 {
			item.StatsCount = 10
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// averageItemLevelIncludingQuality mirrors Player::GetAverageItemLevel
// (Player.cpp:26726-26744): the mean of GetItemLevelIncludingQuality over
// the 15 counted equipment slots — all but shirt/body (3), offhand (16),
// ranged (17) and tabard (18); an empty slot adds 0 but still counts
// toward the divisor of 15. ItemTemplate::GetItemLevelIncludingQuality
// (ItemTemplate.cpp:82-103) subtracts 13 from the template item level
// for poor/normal/uncommon/rare/artifact/heirloom quality, leaves
// epic/legendary unchanged, and floors at 0. A DB error reads as 0 — the
// vehicle-scaling leg stays below its base item level then, so the DBC
// amount stands.
func (s *session) averageItemLevelIncludingQuality(ctx context.Context) float32 {
	if s == nil || s.player == nil {
		return 0
	}
	items, err := s.loadEquippedItemStats(ctx, s.player)
	if err != nil {
		return 0
	}
	var sum float32
	for _, item := range items {
		switch item.Slot {
		case int64(equipSlotBody), int64(equipSlotOffhand), int64(equipSlotRanged), int64(equipSlotTabard):
			continue
		}
		lvl := float32(item.ItemLevel)
		switch item.Quality {
		case 0, 1, 2, 3, 6, 7: // ITEM_QUALITY_POOR/NORMAL/UNCOMMON/RARE/ARTIFACT/HEIRLOOM
			lvl -= 13
		}
		if lvl < 0 {
			lvl = 0
		}
		sum += lvl
	}
	return sum / 15
}

func ResolveEquippedSpellPowerEnchant(enchantment wotlk.SpellItemEnchantmentEntry, level, requiredSkillValue uint32, broken bool) uint32 {
	return ResolveEquippedItemStatEnchant(enchantment, itemModSpellPower, level, requiredSkillValue, broken)
}

func ResolveRandomSuffixSpellPowerEnchant(enchantment wotlk.SpellItemEnchantmentEntry, level, requiredSkillValue uint32, broken bool, suffixAmount uint32) uint32 {
	return ResolveRandomSuffixItemStatEnchant(enchantment, itemModSpellPower, level, requiredSkillValue, broken, suffixAmount)
}

func ResolveGemSocketEnchantActive(socketColor uint32, prismatic wotlk.SpellItemEnchantmentEntry, prismaticFound bool, requiredSkillValue uint32) bool {
	return socketColor != 0 || prismaticFound && (prismatic.RequiredSkillID == 0 || requiredSkillValue >= prismatic.RequiredSkillRank)
}

func ResolveEquippedItemStatEnchant(enchantment wotlk.SpellItemEnchantmentEntry, itemMod, level, requiredSkillValue uint32, broken bool) uint32 {
	return resolveItemStatEnchant(enchantment, itemMod, level, requiredSkillValue, broken, 0, false)
}

func ResolveRandomSuffixItemStatEnchant(enchantment wotlk.SpellItemEnchantmentEntry, itemMod, level, requiredSkillValue uint32, broken bool, suffixAmount uint32) uint32 {
	return resolveItemStatEnchant(enchantment, itemMod, level, requiredSkillValue, broken, suffixAmount, true)
}

func resolveItemStatEnchant(enchantment wotlk.SpellItemEnchantmentEntry, itemMod, level, requiredSkillValue uint32, broken bool, suffixAmount uint32, suffix bool) uint32 {
	if broken || enchantment.ConditionID != 0 || level < enchantment.MinLevel || requiredSkillValue < enchantment.RequiredSkillRank {
		return 0
	}
	var amount uint32
	for index, effect := range enchantment.Effects {
		if effect == itemEnchantmentTypeStat && enchantment.EffectArg[index] == itemMod {
			value := enchantment.EffectPointsMin[index]
			if value == 0 && suffix {
				value = suffixAmount
			}
			amount += value
		}
	}
	return amount
}

func ResolveItemSuffixFactor(data *wotlk.Store, itemLevel, quality, inventoryType, randomSuffix uint32) uint32 {
	if randomSuffix == 0 || data == nil {
		return 0
	}
	points, found, err := data.RandPropPoints(itemLevel)
	if err != nil || !found {
		return 0
	}
	index := -1
	switch inventoryType {
	case 1, 4, 5, 7, 17, 20:
		index = 0
	case 3, 6, 8, 10, 12:
		index = 1
	case 2, 9, 11, 14, 16, 23:
		index = 2
	case 13, 21, 22:
		index = 3
	case 15, 25, 26:
		index = 4
	}
	if index < 0 {
		return 0
	}
	switch quality {
	case 2:
		return points.Good[index]
	case 3:
		return points.Superior[index]
	case 4:
		return points.Epic[index]
	default:
		return 0
	}
}

// broken mirrors Item::IsBroken (Item.cpp:105): an item with a durability
// pool whose current durability reached 0. C++ SetRegularAttackTime
// (Player.cpp:5721-5733) reaches weapons through GetWeaponForAttack(type,
// true), which returns nil for broken items (Player.cpp:10104-10106), so a
// broken weapon's Delay never sets the attack time.
func (item equippedItemStats) broken() bool {
	return item.MaxDurability > 0 && item.Durability == 0
}

func (s *session) applyPlayerItemStatEnchants(state *playerState, item equippedItemStats) error {
	if s == nil || s.server == nil || s.server.Data == nil || state == nil {
		return nil
	}
	broken := item.broken()
	fields := strings.Fields(item.Enchantments)
	for _, index := range []int{0, 3} {
		if index >= len(fields) {
			continue
		}
		enchantID, err := strconv.ParseUint(fields[index], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		if err := s.applyItemStatEnchantment(state, uint32(enchantID), broken, 0, false); err != nil {
			return err
		}
	}
	var prismatic wotlk.SpellItemEnchantmentEntry
	var prismaticFound bool
	if len(fields) > 18 {
		if enchantID, err := strconv.ParseUint(fields[18], 10, 32); err == nil && enchantID != 0 {
			var err error
			prismatic, prismaticFound, err = s.server.Data.SpellItemEnchantment(uint32(enchantID))
			if err != nil {
				return err
			}
		}
	}
	for socket := range item.SocketColors {
		fieldIndex := (socket + 2) * 3
		if fieldIndex >= len(fields) {
			continue
		}
		enchantID, err := strconv.ParseUint(fields[fieldIndex], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		if !ResolveGemSocketEnchantActive(item.SocketColors[socket], prismatic, prismaticFound, uint32(s.playerSkillTotalValue(prismatic.RequiredSkillID))) {
			continue
		}
		if err := s.applyItemStatEnchantment(state, uint32(enchantID), broken, 0, false); err != nil {
			return err
		}
	}
	if item.RandomProperty > 0 {
		property, found, err := s.server.Data.ItemRandomProperties(uint32(item.RandomProperty))
		if err != nil {
			return err
		}
		if found {
			for _, enchantID := range property.Enchantment {
				if enchantID != 0 {
					if err := s.applyItemStatEnchantment(state, enchantID, broken, 0, false); err != nil {
						return err
					}
				}
			}
		}
	} else if item.RandomProperty < 0 {
		suffixID := uint32(-int64(item.RandomProperty))
		suffix, found, err := s.server.Data.ItemRandomSuffix(suffixID)
		if err != nil {
			return err
		}
		if found {
			factor := ResolveItemSuffixFactor(s.server.Data, item.ItemLevel, item.Quality, item.InventoryType, item.RandomSuffix)
			for index, enchantID := range suffix.Enchantment {
				if enchantID == 0 || factor == 0 {
					continue
				}
				amount := suffix.AllocationPct[index] * factor / 10000
				if err := s.applyItemStatEnchantment(state, enchantID, broken, amount, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *session) applyItemStatEnchantment(state *playerState, enchantID uint32, broken bool, suffixAmount uint32, suffix bool) error {
	entry, found, err := s.server.Data.SpellItemEnchantment(enchantID)
	if err != nil || !found {
		return err
	}
	if broken || entry.ConditionID != 0 || uint32(state.Level) < entry.MinLevel || (entry.RequiredSkillID > 0 && s.playerSkillTotalValue(entry.RequiredSkillID) < int32(entry.RequiredSkillRank)) {
		return nil
	}
	for index, effect := range entry.Effects {
		amount := entry.EffectPointsMin[index]
		if amount == 0 && suffix {
			amount = suffixAmount
		}
		switch effect {
		case itemEnchantmentTypeStat:
			// Enchant stats land in UNIT_MOD_STAT_* TOTAL_VALUE
			// (Player.cpp:14045-14076), unlike item-template stats in
			// BASE_VALUE (:7542-7564): the aura-80 BASE_PCT multiply
			// must not cover them, and UpdateStatBuffMod's display
			// split (BASE_VALUE + aura-29) excludes them. Health/mana
			// enchants stay BASE_VALUE like the item legs, so only
			// the five stat mods divert.
			if bonus := ResolvePlayerItemStatBonus(entry.EffectArg[index], int64(amount)); bonus.Stats != [5]uint32{} {
				for i := range bonus.Stats {
					state.EnchantStatBonus[i] += bonus.Stats[i]
				}
			} else {
				s.applyPlayerItemStat(state, entry.EffectArg[index], int64(amount))
			}
		case itemEnchantmentTypeResistance:
			// ITEM_ENCHANTMENT_TYPE_RESISTANCE (Player.cpp:14002-14021):
			// HandleStatFlatModifier(UNIT_MOD_RESISTANCE_START + EffectArg,
			// TOTAL_VALUE, amount) — EffectArg is the SpellSchools index
			// itself (0 = armor, 1 = holy .. 6 = arcane), and the bucket
			// is TOTAL_VALUE, unlike template resists in BASE_VALUE
			// (:7734-7749), so the aura-142 BASE_PCT multiply must not
			// cover it. The random-suffix amount arm
			// (Player.cpp:14004-14018) rides the suffixAmount computed
			// by the caller, like the stat arm.
			if entry.EffectArg[index] <= 6 {
				state.EnchantResistBonus[entry.EffectArg[index]] += amount
			}
		}
	}
	return nil
}

// playerSkillTotalValue mirrors Player::GetSkillValue (Player.cpp:6240-6255):
// base value plus the temporary bonus plus the permanent bonus, clamped at
// 0. The 30/98 aura legs from HandleAuraModSkill (aura_skill.go) feed the
// temp/talent terms; skill.Bonus carries any permanent bonus loaded from
// the skill record.
func (s *session) playerSkillTotalValue(skillID uint32) int32 {
	if s == nil || s.player == nil {
		return 0
	}
	for _, skill := range s.player.Skills {
		if uint32(skill.Skill) == skillID {
			temp, talent := s.skillAuraBonus(skillID)
			total := int32(skill.Value) + int32(int16(skill.Bonus)) + temp + talent
			if total < 0 {
				return 0
			}
			return total
		}
	}
	return 0
}

// playerPureSkillValue mirrors Player::GetPureSkillValue (Player.cpp:6220-6238):
// the base skill value without the temporary bonus.
func playerPureSkillValue(state *playerState, skillID uint32) uint16 {
	for _, skill := range state.Skills {
		if uint32(skill.Skill) == skillID {
			return skill.Value
		}
	}
	return 0
}
