package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	itemFlagUniqueEquippable uint32 = 0x00080000
	itemFlagIsProspectable   uint32 = 0x00040000 // ITEM_FLAG_IS_PROSPECTABLE (ItemTemplate.h:170)
	itemFlagIsMillable       uint32 = 0x20000000 // ITEM_FLAG_IS_MILLABLE (ItemTemplate.h:181)
	itemFlagNoEquipCooldown  uint32 = 0x00000080 // ITEM_FLAG_NO_EQUIP_COOLDOWN (ItemTemplate.h:159)
	itemClassQuiver          uint32 = 11
	defaultMaxPlayerLevel    uint32 = 80
	itemBagFamilyKeys        uint32 = 0x00000100
	itemBagFamilyCurrency    uint32 = 0x00002000
	itemSubClassPolearm      uint32 = 6
	itemSubClassStaff        uint32 = 10
)

func playerHasSpell(state *playerState, spellID uint32) bool {
	if state == nil || spellID == 0 {
		return false
	}
	for _, spell := range state.Spells {
		if spell.ID == spellID && !spell.Disabled {
			return true
		}
	}
	return false
}

func socketGemEnchantmentIDs(enchantments string) []uint32 {
	fields := strings.Fields(enchantments)
	ids := make([]uint32, 0, 3)
	for slot := 2; slot < 5; slot++ {
		index := slot * 3
		if index >= len(fields) {
			continue
		}
		id, err := strconv.ParseUint(fields[index], 10, 32)
		if err == nil && id != 0 {
			ids = append(ids, uint32(id))
		}
	}
	return ids
}

func itemFitsEquipmentSlot(state *playerState, equipped map[int64]itemQueryData, item itemQueryData, slot int64) bool {
	dualWield, titanGrip := playerHasSpell(state, 674), playerHasSpell(state, 46917)
	var slots []int64
	switch item.InventoryType {
	case 1:
		slots = []int64{0}
	case 2:
		slots = []int64{1}
	case 3:
		slots = []int64{2}
	case 4:
		slots = []int64{3}
	case 5, 20:
		slots = []int64{4}
	case 6:
		slots = []int64{5}
	case 7:
		slots = []int64{6}
	case 8:
		slots = []int64{7}
	case 9:
		slots = []int64{8}
	case 10:
		slots = []int64{9}
	case 11:
		slots = []int64{10, 11}
	case 12:
		slots = []int64{12, 13}
	case 13:
		slots = []int64{15}
		if dualWield {
			slots = append(slots, 16)
		}
	case 14, 22, 23:
		slots = []int64{16}
	case 15, 25, 26:
		slots = []int64{17}
	case 16:
		slots = []int64{14}
	case 17, 21:
		slots = []int64{15}
		if item.InventoryType == 17 && dualWield && titanGrip {
			slots = append(slots, 16)
		}
	case 19:
		slots = []int64{18}
	case 28:
		switch item.SubClass {
		case 0:
			if state.Class == 9 {
				slots = []int64{17}
			}
		case 7:
			if state.Class == 2 {
				slots = []int64{17}
			}
		case 8:
			if state.Class == 11 {
				slots = []int64{17}
			}
		case 9:
			if state.Class == 7 {
				slots = []int64{17}
			}
		case 10:
			if state.Class == 6 {
				slots = []int64{17}
			}
		}
	}
	for _, candidate := range slots {
		if candidate != slot {
			continue
		}
		if slot == 16 {
			if item.InventoryType == 13 && item.Class == 2 && item.SubClass == 6 || (item.InventoryType == 13 || item.InventoryType == 22) && !dualWield {
				return false
			}
			if item.InventoryType == 17 && (!dualWield || !titanGrip) {
				return false
			}
			if item.InventoryType == 17 && (item.SubClass == itemSubClassPolearm || item.SubClass == itemSubClassStaff) {
				return false
			}
			if mainHand, ok := equipped[15]; ok && mainHand.InventoryType == 17 && !titanGrip {
				return false
			}
		}
		return true
	}
	return false
}

// grantMaxSkill mirrors the Denveous-marker SetSkill(itemSkill, 0, 400, 400)
// arms in Player::CanUseItem (Player.cpp:11875, 11957): when the player has
// the item's equip spell or proficiency skill (or a required spell/skill) but
// its value is zero, the skill is maxed out and persisted to character_skills.
func (s *session) grantMaxSkill(ctx context.Context, state *playerState, skillID uint32) {
	if s == nil || state == nil || skillID == 0 || skillID > 0xffff {
		return
	}
	for i := range state.Skills {
		if uint32(state.Skills[i].Skill) == skillID {
			if state.Skills[i].Value != 0 {
				return
			}
			state.Skills[i].Value, state.Skills[i].Max = 400, 400
			if db := s.server.CharactersStore.DB; db != nil {
				_, _ = db.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, 400, 400)", state.GUID, skillID)
			}
			// The SetSkill arm flips enchantments whose RequiredSkillRank
			// the new value reaches (Player::UpdateSkillEnchantments,
			// Player.cpp:14273), after the value lands (0 -> 400, up-only).
			// The flip reads the session player's skills, so it only runs
			// when state is the session player.
			if state == s.player && s.updateSkillEnchantments(ctx, uint16(skillID), 0, 400) {
				s.syncEquipmentCache(ctx)
			}
			return
		}
	}
	state.Skills = append(state.Skills, playerSkill{Skill: uint16(skillID), Value: 400, Max: 400})
	if db := s.server.CharactersStore.DB; db != nil {
		_, _ = db.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, 400, 400)", state.GUID, skillID)
	}
	if state == s.player && s.updateSkillEnchantments(ctx, uint16(skillID), 0, 400) {
		s.syncEquipmentCache(ctx)
	}
}

// canUseItemProtoArms mirrors the middle arms of Player::CanUseItem
// (ItemTemplate const*) (Player.cpp:11936-11980): faction flags2,
// allowable class/race, the Denveous-marker AX2 bypass, RequiredSkill/Rank,
// RequiredSpell, HolidayId, the 483/55884 learning arm. It is shared by
// the proto overload (canUseItemProto) and the Item* core
// (canUseItemResult), which runs it after the AX1 bypass. The GetSkill
// proficiency and reputation arms are NOT here: they belong to the Item*
// overload only (Player.cpp:11984-12008).
func (s *session) canUseItemProtoArms(ctx context.Context, itemTplFlags2 uint32, allowableClass, allowableRace int64, reqSkill, reqSkillRank, reqSpell, holidayID uint32, itemSpellIDs [5]int64) uint8 {
	if s == nil || s.player == nil {
		return equipErrItemNotFound
	}
	hasSkill := func(skillID uint32) bool {
		if skillID == 0 {
			return false
		}
		for _, skill := range s.player.Skills {
			if uint32(skill.Skill) == skillID {
				return true
			}
		}
		return false
	}
	team := playerTeam(s.player.Race)
	if (itemTplFlags2&0x01 != 0 && team != teamHorde) || (itemTplFlags2&0x02 != 0 && team != teamAlliance) {
		return equipErrYouCanNeverUseThatItem
	}
	classMask, raceMask := uint32(0), uint32(0)
	if s.player.Class > 0 {
		classMask = uint32(1) << uint(s.player.Class-1)
	}
	if s.player.Race > 0 {
		raceMask = uint32(1) << uint(s.player.Race-1)
	}
	if uint32(allowableClass)&classMask == 0 || uint32(allowableRace)&raceMask == 0 {
		return equipErrYouCanNeverUseThatItem
	}
	// Denveous's Marker AX2 (Player.cpp:11953-11963).
	if playerHasSpell(s.player, reqSpell) || hasSkill(reqSkill) {
		s.grantMaxSkill(ctx, s.player, reqSkill)
		return equipErrOk
	}
	if reqSkill != 0 {
		skillVal := s.playerSkillTotalValue(reqSkill)
		if skillVal == 0 {
			return equipErrNoRequiredProficiency
		} else if skillVal < int32(reqSkillRank) {
			return equipErrCantEquipSkill
		}
	}
	if reqSpell != 0 && !playerHasSpell(s.player, reqSpell) {
		return equipErrNoRequiredProficiency
	}
	if holidayID != 0 {
		if _, active := s.server.cachedActiveGameHolidays(ctx)[int64(holidayID)]; !active {
			return equipErrCantDoRightNow
		}
	}
	// learning (recipes, mounts, pets, etc.): C++ returns EQUIP_ERR_NONE (59)
	// when the taught spell is already known — a denial, not EQUIP_ERR_OK.
	if (itemSpellIDs[0] == 483 || itemSpellIDs[0] == 55884) && itemSpellIDs[1] > 0 && playerHasSpell(s.player, uint32(itemSpellIDs[1])) {
		return equipErrNone
	}
	return equipErrOk
}

// canUseItemResult is the Item* core of Player::CanUseItem(Item*)
// (Player.cpp:11859): the AX1 bypass, the proto arms via
// canUseItemProtoArms, the Eluna hook at the proto tail, then the
// GetSkill()-proficiency + heirloom-exception arm (Player.cpp:11984) and
// the reputation arm (Player.cpp:12008). canUseItemForItem owns the dead
// and level gates of the Item* overload and delegates here; canUseItemProto
// is the proto overload (Player.cpp:11932) and stops after the hook — the
// GetSkill/rep arms are Item*-only. For the use-item path the dead gate
// lives in handleUseItem and the level gate in its template-gates block.
// IsBindedNotWith is vacuous here: the item row was read from this
// player's own character_inventory, so the owner is necessarily the player.
func (s *session) canUseItemResult(ctx context.Context, itemEntry, itemClass, itemSubClass, itemTplFlags2 uint32, allowableClass, allowableRace int64, reqSkill, reqSkillRank, reqSpell, holidayID, quality, reqRepFaction, reqRepRank uint32, itemSpellIDs [5]int64) uint8 {
	if s == nil || s.player == nil {
		return equipErrItemNotFound
	}
	// Item::GetSpell/GetSkill (Item.cpp:545-588) — class/subclass tables, the
	// same rows as the canUseItemData path above.
	weaponSkills := [...]uint32{44, 172, 45, 46, 54, 160, 229, 43, 55, 0, 136, 0, 0, 473, 0, 173, 176, 253, 226, 228, 356}
	weaponSpells := [...]uint32{196, 197, 264, 266, 198, 199, 200, 201, 202, 0, 227, 0, 0, 0, 0, 1180, 2567, 3386, 5011, 5009, 0}
	armorSkills := [...]uint32{0, 415, 414, 413, 293, 0, 433, 0, 0, 0, 0}
	armorSpells := [...]uint32{0, 9078, 9077, 8737, 750, 0, 9116, 0, 0, 0, 0}
	itemSkill, itemSpell := uint32(0), uint32(0)
	switch itemClass {
	case itemClassWeapon:
		if itemSubClass < uint32(len(weaponSkills)) {
			itemSkill, itemSpell = weaponSkills[itemSubClass], weaponSpells[itemSubClass]
		}
	case itemClassArmor:
		if itemSubClass < uint32(len(armorSkills)) {
			itemSkill, itemSpell = armorSkills[itemSubClass], armorSpells[itemSubClass]
		}
	}
	hasSkill := func(skillID uint32) bool {
		if skillID == 0 {
			return false
		}
		for _, skill := range s.player.Skills {
			if uint32(skill.Skill) == skillID {
				return true
			}
		}
		return false
	}
	// Denveous's Marker AX1 (Player.cpp:11871-11880) — the equip spell or
	// proficiency skill is known: max a zero skill out and accept outright.
	if playerHasSpell(s.player, itemSpell) || hasSkill(itemSkill) {
		s.grantMaxSkill(ctx, s.player, itemSkill)
		return equipErrOk
	}
	if res := s.canUseItemProtoArms(ctx, itemTplFlags2, allowableClass, allowableRace, reqSkill, reqSkillRank, reqSpell, holidayID, itemSpellIDs); res != equipErrOk {
		return res
	}
	// Player::CanUseItem (Player.cpp:11981): the Eluna hook fires at the
	// proto tail — before the Item* overload's GetSkill/rep arms, which
	// run after the proto call returns. A non-OK handler return becomes
	// the result.
	if result := s.fireCanUseItemHook(ctx, itemEntry); result != equipErrOk {
		return result
	}
	if itemSkill != 0 {
		allowEquip := false
		if quality == 7 /* ITEM_QUALITY_HEIRLOOM */ && itemClass == itemClassArmor && !hasSkill(itemSkill) {
			switch s.player.Class {
			case 3, 7:
				allowEquip = itemSkill == 413
			case 1, 2:
				allowEquip = itemSkill == 293
			}
		}
		if !allowEquip && s.playerSkillTotalValue(itemSkill) == 0 {
			return equipErrNoRequiredProficiency
		}
	}
	if reqRepFaction != 0 {
		rank := uint32(3)
		for _, reputation := range s.player.Reputations {
			if reputation.FactionID == reqRepFaction {
				rank = reputationRank(int64(totalReputationStanding(reputation)))
				break
			}
		}
		if rank < reqRepRank {
			return equipErrCantEquipReputation
		}
	}
	return equipErrOk
}

// fireCanUseItemHook fires Eluna PLAYER_EVENT_ON_CAN_USE_ITEM (31):
// Eluna::OnCanUseItem (PlayerHooks.cpp:119) via Player::CanUseItem
// (Player.cpp:11981), as (event, player, itemEntry). Each handler's numeric
// return overwrites the running result — the C++ loop assigns on every
// lua_isnumber hit, so the last numeric return wins — and any non-OK final
// result becomes CanUseItem's answer. It returns the final InventoryResult.
func (s *session) fireCanUseItemHook(ctx context.Context, itemEntry uint32) uint8 {
	result := uint8(equipErrOk)
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return result
	}
	args := []any{scripting.PlayerEventCanUseItem, s.luaPlayer(), itemEntry}
	_, err := s.server.Features.Scripts.TriggerPlayerEventUpdated(ctx, scripting.PlayerEventCanUseItem, args, func(returns []any) {
		if len(returns) == 0 {
			return
		}
		if n, ok := returns[0].(float64); ok {
			result = uint8(int64(n))
		}
	})
	if err != nil {
		s.debug("lua can-use-item hook failed", "account", s.accountName, "error", err)
	}
	return result
}

func (s *session) canUseItemTemplate(ctx context.Context, entry uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	data, err := s.loadItemQueryData(ctx, entry)
	if err != nil {
		return false
	}
	return s.canUseItemData(ctx, s.player, data)
}

func (s *session) canUseItemData(ctx context.Context, state *playerState, data itemQueryData) bool {
	if s == nil || state == nil || uint32(state.Level) < data.RequiredLevel {
		return false
	}
	if data.ScalingStatDistribution != 0 && s.server.Data != nil {
		if maxLevel, found, err := s.server.Data.ScalingStatDistributionMaxLevel(data.ScalingStatDistribution); err == nil && found && maxLevel < defaultMaxPlayerLevel && maxLevel < uint32(state.Level) {
			return false
		}
	}
	weaponSkills := [...]uint32{44, 172, 45, 46, 54, 160, 229, 43, 55, 0, 136, 0, 0, 473, 0, 173, 176, 253, 226, 228, 356}
	weaponSpells := [...]uint32{196, 197, 264, 266, 198, 199, 200, 201, 202, 0, 227, 0, 0, 0, 0, 1180, 2567, 3386, 5011, 5009, 0}
	armorSkills := [...]uint32{0, 415, 414, 413, 293, 0, 433, 0, 0, 0, 0}
	armorSpells := [...]uint32{0, 9078, 9077, 8737, 750, 0, 9116, 0, 0, 0, 0}
	itemSkill, itemSpell := uint32(0), uint32(0)
	switch data.Class {
	case itemClassWeapon:
		if data.SubClass < uint32(len(weaponSkills)) {
			itemSkill, itemSpell = weaponSkills[data.SubClass], weaponSpells[data.SubClass]
		}
	case itemClassArmor:
		if data.SubClass < uint32(len(armorSkills)) {
			itemSkill, itemSpell = armorSkills[data.SubClass], armorSpells[data.SubClass]
		}
	}
	hasSkill := func(skillID uint32) bool {
		if skillID == 0 {
			return false
		}
		for _, skill := range state.Skills {
			if uint32(skill.Skill) == skillID {
				return true
			}
		}
		return false
	}
	skillValue := func(skillID uint32) uint16 {
		for _, skill := range state.Skills {
			if uint32(skill.Skill) == skillID {
				return skill.Value
			}
		}
		return 0
	}
	maxSkill := func(skillID uint32) {
		s.grantMaxSkill(ctx, state, skillID)
	}
	if playerHasSpell(state, itemSpell) || hasSkill(itemSkill) {
		maxSkill(itemSkill)
		return true
	}
	team := playerTeam(state.Race)
	if (data.Flags2&0x01 != 0 && team != teamHorde) || (data.Flags2&0x02 != 0 && team != teamAlliance) {
		return false
	}
	classMask, raceMask := uint32(0), uint32(0)
	if state.Class > 0 {
		classMask = uint32(1) << uint(state.Class-1)
	}
	if state.Race > 0 {
		raceMask = uint32(1) << uint(state.Race-1)
	}
	if data.AllowableClass&classMask == 0 || data.AllowableRace&raceMask == 0 {
		return false
	}
	templateBypass := playerHasSpell(state, data.RequiredSpell) || hasSkill(data.RequiredSkill)
	if templateBypass {
		maxSkill(data.RequiredSkill)
	}
	if !templateBypass {
		if data.RequiredSkill != 0 {
			requiredSkillValue := skillValue(data.RequiredSkill)
			if requiredSkillValue == 0 || uint32(requiredSkillValue) < data.RequiredSkillRank {
				return false
			}
		}
		if data.RequiredSpell != 0 && !playerHasSpell(state, data.RequiredSpell) {
			return false
		}
		if data.HolidayID != 0 {
			if _, active := s.server.cachedActiveGameHolidays(ctx)[int64(data.HolidayID)]; !active {
				return false
			}
		}
		if (data.Spells[0].ID == 483 || data.Spells[0].ID == 55884) && data.Spells[1].ID > 0 && playerHasSpell(state, uint32(data.Spells[1].ID)) {
			return false
		}
	}
	if itemSkill != 0 && s.playerSkillTotalValue(itemSkill) == 0 {
		allowHeirloom := false
		if data.Quality == 7 && data.Class == itemClassArmor && !hasSkill(itemSkill) {
			switch s.player.Class {
			case 3, 7:
				allowHeirloom = itemSkill == 413
			case 1, 2:
				allowHeirloom = itemSkill == 293
			}
		}
		if !allowHeirloom {
			return false
		}
	}
	if data.RequiredReputationFaction != 0 {
		rank := uint32(3)
		for _, reputation := range state.Reputations {
			if reputation.FactionID == data.RequiredReputationFaction {
				rank = reputationRank(int64(totalReputationStanding(reputation)))
				break
			}
		}
		if rank < data.RequiredReputationRank {
			return false
		}
	}
	return true
}

const (
	equipSlotHead     uint8 = 0
	equipSlotNeck     uint8 = 1
	equipSlotShoulder uint8 = 2
	equipSlotBody     uint8 = 3
	equipSlotChest    uint8 = 4
	equipSlotWaist    uint8 = 5
	equipSlotLegs     uint8 = 6
	equipSlotFeet     uint8 = 7
	equipSlotWrists   uint8 = 8
	equipSlotHands    uint8 = 9
	equipSlotFinger1  uint8 = 10
	equipSlotFinger2  uint8 = 11
	equipSlotTrinket1 uint8 = 12
	equipSlotTrinket2 uint8 = 13
	equipSlotBack     uint8 = 14
	equipSlotMainhand uint8 = 15
	equipSlotOffhand  uint8 = 16
	equipSlotRanged   uint8 = 17
	equipSlotTabard   uint8 = 18
	equipSlotEnd      uint8 = 19

	invSlotBagStart     uint8 = 19
	invSlotBagEnd       uint8 = 23
	invSlotItemStart    uint8 = 23
	invSlotItemEnd      uint8 = 39
	invSlotKeyringStart uint8 = 86
	invSlotKeyringEnd   uint8 = 118

	invSlotBag0 uint8 = 255
)

func (s *session) findFreeBackpackSlot(ctx context.Context) (uint8, bool) {
	db := s.server.CharactersStore.DB
	if db == nil {
		return 0, false
	}
	occupied := make(map[uint8]bool)
	rows, err := db.QueryContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot <= ?", s.playerGUID, invSlotItemStart, invSlotItemEnd-1)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sl uint8
			if err := rows.Scan(&sl); err == nil {
				occupied[sl] = true
			}
		}
	}
	for sl := invSlotItemStart; sl < invSlotItemEnd; sl++ {
		if !occupied[sl] {
			return sl, true
		}
	}
	return 0, false
}

// isBagEmpty mirrors Bag::IsEmpty (Bag.cpp:184-191) behind the
// Item::IsNotEmptyBag gate (Item.h:102-104): only an INVTYPE_BAG item
// can be a non-empty bag, and only contents at slot < GetBagSize()
// (template ContainerSlots, capped at MAX_BAG_SIZE 36) count — a stray
// row beyond the bag size is invisible to the C++ loop. Contents are
// keyed by the bag item GUID alone: the bag may belong to another
// player or sit in the guild bank, where a session-guid filter would
// read a full bag as empty.
func (s *session) isBagEmpty(ctx context.Context, bagItemGUID int64) bool {
	db := s.server.CharactersStore.DB
	if db == nil || bagItemGUID == 0 {
		return true
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	var invType, slots int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(InventoryType, 0), COALESCE(ContainerSlots, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, bagItemGUID)).Scan(&invType, &slots); err != nil || invType != 18 {
		return true
	}
	if slots > 36 {
		slots = 36
	}
	var count int
	_ = db.QueryRowContext(ctx, "SELECT COUNT(1) FROM character_inventory WHERE bag = ? AND slot < ?", bagItemGUID, slots).Scan(&count)
	return count == 0
}

// itemInstanceEntry is the template entry of an item GUID; items and templates live in separate databases.
func (s *Server) itemInstanceEntry(ctx context.Context, itemGUID int64) (entry int64) {
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", itemGUID).Scan(&entry)
	}
	return entry
}

// equippedItemInfo reads the item in a bag-0 slot and its template's inventory type and subclass; all zero when the slot or template is missing.
func (s *session) equippedItemInfo(ctx context.Context, slot uint8) (item, entry, invType, subClass int64) {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, 0, 0, 0
	}
	if s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot = ? LIMIT 1`, s.playerGUID, slot).Scan(&item, &entry) != nil ||
		s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(InventoryType, 0), COALESCE(subclass, 0) FROM item_template WHERE entry = ?`, entry).Scan(&invType, &subClass) != nil {
		return 0, 0, 0, 0
	}
	return item, entry, invType, subClass
}

// itemInsideBag mirrors the contents scan in Player::SwapItem's
// loot-release arm (Player.cpp:13455-13483): the moved bag's interior
// rows (character_inventory.bag keyed on the bag's item GUID) are
// scanned for the given item GUID.
func (s *session) itemInsideBag(ctx context.Context, bagItemGUID, itemGUID uint64) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || bagItemGUID == 0 || itemGUID == 0 {
		return false
	}
	var n int
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(1) FROM character_inventory WHERE guid = ? AND bag = ? AND item = ?", s.playerGUID, int64(bagItemGUID), int64(itemGUID)).Scan(&n)
	return n > 0
}

// itemIsBag mirrors Item::IsBag (Item.h:102): InventoryType ==
// INVTYPE_BAG (18) decides, not ContainerSlots — NewItemOrBag
// (Container/Bag.h:67-70) constructs a Bag on the same test.
func (s *session) itemIsBag(ctx context.Context, itemGUID uint64) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var invType int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(InventoryType, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, int64(itemGUID))).Scan(&invType); err != nil || invType != 18 {
		return false
	}
	return true
}

// itemBoundByEnchant mirrors Item::IsBoundByEnchant (Item.cpp:771-780):
// any of the 12 enchantment slots whose SpellItemEnchantment entry
// carries ENCHANTMENT_CAN_SOULBOUND.
func (s *session) itemBoundByEnchant(ctx context.Context, itemGUID uint64) bool {
	if s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var raw string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ? LIMIT 1`, itemGUID).Scan(&raw); err != nil {
		return false
	}
	fields := strings.Fields(raw)
	for slot := 0; slot < 12; slot++ {
		idx := slot * 3
		if idx >= len(fields) {
			break
		}
		id, err := strconv.ParseUint(fields[idx], 10, 32)
		if err != nil || id == 0 {
			continue
		}
		if entry, found, derr := s.server.Data.SpellItemEnchantment(uint32(id)); derr == nil && found && entry.Flags&enchantFlagCanSoulbound != 0 {
			return true
		}
	}
	return false
}

// itemCanBeTradedCommonLegs mirrors the mail/trade-independent legs of
// Item::CanBeTraded (Item.cpp:720-743): loot-generated, the bag arm
// (IsBag in a bag position or non-empty), CanUnequipItem, the item
// currently being looted, and IsBoundByEnchant. Callers model the
// soulbound term themselves (it differs per mail/trade/auction/guild).
func (s *session) itemCanBeTradedCommonLegs(ctx context.Context, itemGUID uint64) bool {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	if s.server.containerLootGenerated(itemGUID) {
		return false
	}
	var bag, slot int64
	havePos := s.server.CharactersStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(bag, 0), COALESCE(slot, 0) FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`,
		s.playerGUID, itemGUID).Scan(&bag, &slot) == nil
	if s.itemIsBag(ctx, itemGUID) {
		if havePos && bag == 0 && ((slot >= 19 && slot < 23) || (slot >= 67 && slot < 74)) {
			return false
		}
		if !s.isBagEmpty(ctx, int64(itemGUID)) {
			return false
		}
	}
	if havePos && bag == 0 && slot >= 0 && slot <= 255 {
		pos := uint16(invSlotBag0)<<8 | uint16(slot)
		if s.canUnequipItem(ctx, s.playerGUID, pos, false) != equipErrOk {
			return false
		}
	}
	if s.activeLoot != nil && (s.activeLoot.LootItemGUID == itemGUID || s.activeLoot.TargetGUID == itemGUID) {
		return false
	}
	if s.itemBoundByEnchant(ctx, itemGUID) {
		return false
	}
	return true
}

func (s *session) swapInventoryCoordinates(ctx context.Context, itemA, bagA, slotA, itemB, bagB, slotB int64) {
	db := s.server.CharactersStore.DB
	if db == nil {
		return
	}
	if itemA != 0 && itemB != 0 {
		_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 254, slot = 254 WHERE guid = ? AND item = ?", s.playerGUID, itemA)
		_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", bagA, slotA, s.playerGUID, itemB)
		_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", bagB, slotB, s.playerGUID, itemA)
	} else if itemA != 0 {
		_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", bagB, slotB, s.playerGUID, itemA)
	} else if itemB != 0 {
		_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", bagA, slotA, s.playerGUID, itemB)
	}
	// Player::SwapItem/StoreItem equipment transitions (Player.cpp:12419):
	// itemA moved (bagA,slotA)->(bagB,slotB), itemB moved (bagB,slotB)->(bagA,slotA).
	if itemA != 0 {
		s.updateItemEquipSpellsOnMove(ctx, itemA, bagA, slotA, bagB, slotB)
	}
	if itemB != 0 {
		s.updateItemEquipSpellsOnMove(ctx, itemB, bagB, slotB, bagA, slotA)
	}
}

func (s *session) despawnItem(itemGUID uint64) {
	if s == nil || itemGUID == 0 {
		return
	}
	fullGUID := itemGUID
	if fullGUID <= 0xFFFFFFFF {
		fullGUID = itemGUID | (uint64(0x4000) << 48)
	}
	updates := protocol.NewUpdateData()
	updates.AddOutOfRangeGUID(fullGUID)
	packet, err := updates.BuildPacket(s.compressionLevel())
	if err == nil && packet != nil {
		_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	}
}

func (s *session) tryMergeStacks(ctx context.Context, srcItemGUID, srcBagKey int64, srcSlot uint8, dstItemGUID, dstBagKey int64, dstSlot uint8) (bool, error) {
	if srcItemGUID == 0 || dstItemGUID == 0 || srcItemGUID == dstItemGUID {
		return false, nil
	}
	// Player::CanStoreItem (Player.cpp:10713-10719) refuses a loot-generated
	// source and Item::CanBeMergedPartlyWith (Item.cpp:782-784) a
	// loot-generated target: the merge simply does not happen and the
	// caller falls through to the swap arms.
	if s.server.containerLootGenerated(uint64(srcItemGUID)) || s.server.containerLootGenerated(uint64(dstItemGUID)) {
		return false, nil
	}
	db := s.server.CharactersStore.DB
	if db == nil {
		return false, nil
	}
	var srcEntry, srcCount int64
	if err := db.QueryRowContext(ctx, "SELECT itemEntry, count FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&srcEntry, &srcCount); err != nil {
		return false, nil
	}
	var dstEntry, dstCount int64
	if err := db.QueryRowContext(ctx, "SELECT itemEntry, count FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&dstEntry, &dstCount); err != nil {
		return false, nil
	}
	if srcEntry != dstEntry || srcEntry == 0 {
		return false, nil
	}
	if srcCount <= 0 {
		srcCount = 1
	}
	if dstCount <= 0 {
		dstCount = 1
	}
	var maxStack int64 = 1
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1) FROM item_template WHERE entry = ?", srcEntry).Scan(&maxStack)
	}
	if maxStack <= 1 || dstCount >= maxStack {
		return false, nil
	}
	freeSpace := maxStack - dstCount
	if srcCount <= freeSpace {
		newDstCount := dstCount + srcCount
		_, _ = db.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", newDstCount, dstItemGUID)
		_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?", s.playerGUID, srcBagKey, srcSlot)
		_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", srcItemGUID)
		s.despawnItem(uint64(srcItemGUID))
	} else {
		newDstCount := maxStack
		newSrcCount := srcCount - freeSpace
		_, _ = db.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", newDstCount, dstItemGUID)
		_, _ = db.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", newSrcCount, srcItemGUID)
	}
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true, nil
}

func (s *session) chooseAutoEquipSlot(ctx context.Context, invType uint8, itemEntry int64) (uint8, bool) {
	db := s.server.CharactersStore.DB
	if db == nil {
		return 255, false
	}
	switch invType {
	case 11: // Finger: slot 10 or 11
		var g1, g2 int64
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 10", s.playerGUID).Scan(&g1)
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 11", s.playerGUID).Scan(&g2)
		if g1 == 0 {
			return equipSlotFinger1, true
		}
		if g2 == 0 {
			return equipSlotFinger2, true
		}
		return equipSlotFinger1, true
	case 12: // Trinket: slot 12 or 13
		var g1, g2 int64
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 12", s.playerGUID).Scan(&g1)
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 13", s.playerGUID).Scan(&g2)
		if g1 == 0 {
			return equipSlotTrinket1, true
		}
		if g2 == 0 {
			return equipSlotTrinket2, true
		}
		return equipSlotTrinket1, true
	case 18: // Bag: slots 19..22
		for sl := invSlotBagStart; sl < invSlotBagEnd; sl++ {
			var g int64
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, sl).Scan(&g)
			if g == 0 {
				return sl, true
			}
		}
		return invSlotBagStart, true
	case 13: // One-Hand Weapon: slot 15, or slot 16 with Dual Wield
		var mh, oh int64
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 15", s.playerGUID).Scan(&mh)
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 16", s.playerGUID).Scan(&oh)
		if mh == 0 {
			return equipSlotMainhand, true
		}
		// Player::FindEquipSlot INVTYPE_WEAPON arm (Player.cpp:9743-9751):
		// the offhand slot is suggested only for a dual wielder, and the
		// free-slot search skips it while a 2h weapon is in use.
		if oh == 0 && s.playerCanDualWield() && !s.mainHandTwoHandUsed(ctx) {
			return equipSlotOffhand, true
		}
		return equipSlotMainhand, true
	case 17: // 2H Weapon: slot 15, or slot 16 with Titan's Grip
		var mh2, oh2 int64
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 15", s.playerGUID).Scan(&mh2)
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 16", s.playerGUID).Scan(&oh2)
		if mh2 == 0 {
			return equipSlotMainhand, true
		}
		// Player::FindEquipSlot INVTYPE_2HWEAPON arm (Player.cpp:9756-9766):
		// a polearm or staff already in the mainhand forces the offhand
		// out (AutoUnequipOffhandIfNeed(true)) and leaves the mainhand
		// as the only suggested slot, even with Titan's Grip.
		if mhSub := s.mainHandWeaponSubClass(ctx); mhSub == int64(itemSubClassPolearm) || mhSub == int64(itemSubClassStaff) {
			s.autoUnequipOffhandIfNeededForced(ctx, true)
			return equipSlotMainhand, true
		}
		// Player::FindEquipSlot INVTYPE_2HWEAPON arm (Player.cpp:9776-9777):
		// Titan's Grip suggests the offhand slot for a 2h weapon that is
		// neither a polearm nor a staff; the polearm/staff force-unequip
		// runs in the equip funnel (unequipOffhandForTwoHandedWeapon).
		var subClass int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(subclass, 0) FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(&subClass)
		}
		if oh2 == 0 && s.playerCanDualWield() && playerHasSpell(s.player, 46917) &&
			subClass != int64(itemSubClassPolearm) && subClass != int64(itemSubClassStaff) {
			return equipSlotOffhand, true
		}
		return equipSlotMainhand, true
	case 28: // Relic: slot 17, class-gated by subclass
		if !s.relicFitsClass(ctx, itemEntry) {
			return 255, false
		}
		return equipSlotRanged, true
	default:
		slot := inventoryTypeToSlot(invType)
		if slot >= equipSlotEnd && (slot < invSlotBagStart || slot >= invSlotBagEnd) {
			return 255, false
		}
		return slot, true
	}
}

// playerCanDualWield mirrors Player::CanDualWield (Player.h): the Dual
// Wield spell (674) learned and active.
func (s *session) playerCanDualWield() bool {
	if s == nil || s.player == nil {
		return false
	}
	for _, learned := range s.player.Spells {
		if learned.Active && !learned.Disabled && learned.ID == 674 {
			return true
		}
	}
	return false
}

// mainHandTwoHandUsed mirrors Player::IsTwoHandUsed: a 2h weapon sits in
// the mainhand and Titan's Grip (46917) is not known.
func (s *session) mainHandTwoHandUsed(ctx context.Context) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	if _, _, invType, _ := s.equippedItemInfo(ctx, equipSlotMainhand); invType != int64(invType2HWeapon) {
		return false
	}
	return !playerHasSpell(s.player, 46917)
}

// mainHandWeaponSubClass reads the equipped mainhand item's template
// subclass (Player::FindEquipSlot INVTYPE_2HWEAPON arm, Player.cpp:9756-9760:
// the mainhand weapon's own subclass gates the Titan's Grip offhand
// suggestion); 0 when no mainhand item is equipped or the row is missing.
func (s *session) mainHandWeaponSubClass(ctx context.Context) int64 {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0
	}
	_, _, _, subClass := s.equippedItemInfo(ctx, equipSlotMainhand)
	return subClass
}

// relicFitsClass mirrors the INVTYPE_RELIC arm of Player::FindEquipSlot
// (Player.cpp:9817-9845): a relic goes to the ranged slot only for its
// class — libram/paladin, idol/druid, totem/shaman, misc/warlock,
// sigil/death knight (ItemTemplate.h:395-405).
func (s *session) relicFitsClass(ctx context.Context, itemEntry int64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var subClass int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(subclass, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&subClass); err != nil {
		return false
	}
	switch subClass {
	case itemSubclassArmorLibram:
		return s.player.Class == 2 // CLASS_PALADIN
	case itemSubclassArmorIdol:
		return s.player.Class == 11 // CLASS_DRUID
	case itemSubclassArmorTotem:
		return s.player.Class == 7 // CLASS_SHAMAN
	case itemSubclassArmorMisc:
		return s.player.Class == 9 // CLASS_WARLOCK
	case itemSubclassArmorSigil:
		return s.player.Class == 6 // CLASS_DEATH_KNIGHT
	default:
		return false
	}
}

func (s *session) isSlotValidForItem(invType uint8, slot uint8) bool {
	switch slot {
	case equipSlotHead:
		return invType == 1
	case equipSlotNeck:
		return invType == 2
	case equipSlotShoulder:
		return invType == 3
	case equipSlotBody:
		return invType == 4
	case equipSlotChest:
		return invType == 5 || invType == 20
	case equipSlotWaist:
		return invType == 6
	case equipSlotLegs:
		return invType == 7
	case equipSlotFeet:
		return invType == 8
	case equipSlotWrists:
		return invType == 9
	case equipSlotHands:
		return invType == 10
	case equipSlotFinger1, equipSlotFinger2:
		return invType == 11
	case equipSlotTrinket1, equipSlotTrinket2:
		return invType == 12
	case equipSlotBack:
		return invType == 16
	case equipSlotMainhand:
		return invType == 13 || invType == 17 || invType == 21
	case equipSlotOffhand:
		return invType == 13 || invType == 14 || invType == 22 || invType == 23
	case equipSlotRanged:
		return invType == 15 || invType == 25 || invType == 26
	case equipSlotTabard:
		return invType == 19
	case 19, 20, 21, 22, 67, 68, 69, 70, 71, 72, 73:
		return invType == 18
	default:
		return true
	}
}

// fireEquipHook fires Eluna PLAYER_EVENT_ON_EQUIP (29):
// Eluna::OnEquip (PlayerHooks.cpp:109), fired at the end of
// Player::EquipItem (Player.cpp:12410/12423) and Player::QuickEquipItem
// (Player.cpp:12451) as (event, player, item, bag, slot) — void
// CallAllFunctions, no cancel semantics. Go's equip funnel is the two
// auto-equip opcode handlers; bag is the destination's client bag
// (255 = INVENTORY_SLOT_BAG_0) and slot the destination equipment slot.
func (s *session) fireEquipHook(ctx context.Context, itemGUID int64, bag, slot uint8) {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	item := s.sessionLuaItem(ctx, uint64(itemGUID))
	if item == nil {
		return
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventEquip, s.luaPlayer(), item, bag, slot)
}

// sendEquippedItemTimeUpdate mirrors the AddItemDurations arm of
// Player::EquipItem / Player::QuickEquipItem (Player.cpp:12315, 12433):
// equipping an item with a remaining duration pushes SMSG_ITEM_TIME_UPDATE
// (Item::SendTimeUpdate) so the in-session countdown displays.
func (s *session) sendEquippedItemTimeUpdate(ctx context.Context, itemGUID int64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return
	}
	var duration int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(duration, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&duration); err != nil || duration <= 0 {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(uint64(itemGUID)|(uint64(0x4000)<<48), uint32(duration)), true)
}

func (s *session) handleAutoEquipItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 2 {
		return true
	}
	srcBag := payload[0]
	srcSlot := payload[1]
	db := s.server.CharactersStore.DB
	if db == nil {
		return true
	}
	// HandleAutoEquipItemOpcode (ItemHandler.cpp:121-124): a missing source
	// item — including an invalid source bag (GetItemByPos returns null) —
	// is a silent return ("only at cheat"), not an equip error.
	srcBagKey, ok := s.inventoryBagKey(ctx, srcBag)
	if !ok {
		return true
	}
	var itemGUID, itemEntry int64
	err := db.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, s.playerGUID, srcBagKey, srcSlot).Scan(&itemGUID, &itemEntry)
	if err != nil || itemGUID == 0 || itemEntry == 0 {
		return true
	}
	var invType int64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&invType)
	}
	destSlot, ok := s.chooseAutoEquipSlot(ctx, uint8(invType), itemEntry)
	if !ok {
		s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(itemGUID))
		return true
	}
	// HandleAutoEquipItemOpcode (ItemHandler.cpp:131-132): equipping into the
	// slot the item already occupies is a silent no-op.
	if srcBagKey == 0 && srcSlot == destSlot {
		return true
	}
	// HandleAutoEquipItemOpcode (ItemHandler.cpp:184-189): CanEquipItem
	// gates the equip — the CanTakeMoreSimilarItems, CanUseItem and
	// CanEquipUniqueItem legs (Player.cpp:11459-11558, 25298-25375).
	// The FindEquipSlot/occupied-slot arms stay out deliberately: this
	// handler's occupied branch swaps into a full slot where C++ fails
	// with NO_EQUIPMENT_SLOT_AVAILABLE, and gating on the full
	// CanEquipItem would kill that swap. The packet bag is the API layer
	// (0 or 255 for the main bag); the unique-item IsEquipped arm reads
	// the 255 form.
	if srcItem, ok := s.loadCanStoreSrcItem(ctx, s.playerGUID, uint64(itemGUID)); ok {
		if res, _ := s.canTakeMoreSimilarItemsForItem(ctx, s.playerGUID, srcItem); res != equipErrOk {
			s.sendEquipError(res, uint64(itemGUID))
			return true
		}
		if res := s.canUseItemForItem(ctx, s.playerGUID, srcItem, uint32(invType) != invTypeBag); res != equipErrOk {
			s.sendEquipError(res, uint64(itemGUID))
			return true
		}
		if data, err := s.loadItemQueryData(ctx, uint32(itemEntry)); err == nil {
			apiBag := srcBag
			if apiBag == 0 {
				apiBag = invSlotBag0
			}
			if res := s.canEquipUniqueItemForItem(ctx, data, srcItem, apiBag, srcSlot, canStoreNullSlot, 1); res != equipErrOk {
				s.sendEquipError(res, uint64(itemGUID))
				return true
			}
		}
	}
	// Player::FindEquipSlot INVTYPE_2HWEAPON arm (Player.cpp:9756-9776):
	// a polearm or staff 2h always forces the offhand out; any other 2h
	// runs the standard check, which early-returns for Titan's Grip.
	if destSlot == equipSlotMainhand {
		s.unequipOffhandForTwoHandedWeapon(ctx, uint32(itemEntry))
	}
	var existingItemGUID int64
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, destSlot).Scan(&existingItemGUID)
	// HandleAutoEquipItemOpcode (ItemHandler.cpp:173-271), occupied branch:
	// Player::CanUnequipItem(dest, !pSrcItem->IsBag()) runs before the
	// displaced item moves; the non-bag legs live in canUnequipLegs
	// (Player.cpp:11634-11654) and the bag leg is vacuous here (a bag
	// destination is always empty via chooseAutoEquipSlot).
	if existingItemGUID != 0 {
		var existingEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", existingItemGUID).Scan(&existingEntry)
		if msg := s.canUnequipLegs(ctx, existingItemGUID, existingEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(existingItemGUID))
			return true
		}
	}
	s.swapInventoryCoordinates(ctx, itemGUID, srcBagKey, int64(srcSlot), existingItemGUID, 0, int64(destSlot))
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	// Reference Player::_ApplyItemMods equip criteria (Player.cpp:12419).
	s.updateAchievementCriteria(criteriaTypeEquipItem, uint32(itemEntry), 1)
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		if rows, qErr := s.server.WorldStore.DB.QueryContext(ctx, "SELECT Quality FROM item_template WHERE entry = ? LIMIT 1", itemEntry); qErr == nil {
			if rows.Next() {
				var quality int64
				if rows.Scan(&quality) == nil && quality >= 5 { // epic or better
					s.updateAchievementCriteriaWithItemEntry(criteriaTypeEquipEpicItem, uint32(destSlot), 1, uint32(itemEntry))
				}
			}
			rows.Close()
		}
	}
	// Player::EquipItem (Player.cpp:12423): the Eluna hook fires at the end
	// of the equip, after the achievement criteria, as (event, player, item,
	// bag, slot) with the DESTINATION coordinates — bag is
	// INVENTORY_SLOT_BAG_0 (255, the Go clientBag twin of bagKey 0).
	s.fireEquipHook(ctx, itemGUID, 255, destSlot)
	// Player::AddItemDurations (Player.cpp:12315): equipping a duration item
	// pushes its REMAINING time to the client (Item::SendTimeUpdate).
	s.sendEquippedItemTimeUpdate(ctx, itemGUID)
	s.debug("item auto-equipped", "account", s.accountName, "guid", s.playerGUID, "entry", itemEntry, "slot", destSlot)
	return true
}

func (s *session) handleAutoEquipItemSlot(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 9 {
		return true
	}
	reader := protocol.NewReader(payload)
	rawItemGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	dstSlot, err := reader.ReadU8()
	if err != nil {
		return true
	}
	// HandleAutoEquipItemSlotOpcode (ItemHandler.cpp:112-114): the cheat
	// gate is Player::IsEquipmentPos(INVENTORY_SLOT_BAG_0, dstslot), which
	// covers equipment slots 0..18 AND bag slots 19..22 — not 0..18 alone.
	if dstSlot >= invSlotBagEnd {
		return true
	}
	db := s.server.CharactersStore.DB
	if db == nil {
		return true
	}
	itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
	if itemGUID == 0 {
		itemGUID = int64(rawItemGUID)
	}
	var srcBag, srcSlot, itemEntry int64
	err = db.QueryRowContext(ctx, `SELECT ci.bag, ci.slot, ii.itemEntry FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&srcBag, &srcSlot, &itemEntry)
	// HandleAutoEquipItemSlotOpcode (ItemHandler.cpp:97-100): a missing item
	// or an item already sitting in the destination slot is a silent return
	// — no equip error.
	if err != nil || itemGUID == 0 {
		return true
	}
	if srcBag == 0 && srcSlot == int64(dstSlot) {
		return true
	}
	// Player::SwapItem (Player.cpp:13161-13164), reached via
	// HandleAutoEquipItemSlotOpcode (ItemHandler.cpp:121): equipping while
	// dead answers EQUIP_ERR_YOU_ARE_DEAD.
	if s.player.Health == 0 {
		s.sendEquipError(equipErrYouAreDead, uint64(itemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13166-13179), reached via
	// HandleAutoEquipItemSlotOpcode (ItemHandler.cpp:121): the SRC
	// CanUnequipItem legs run for equipment/bag positions before the
	// move-case legs; the swap-gated bag leg follows at the destination
	// lookup below, in C++ order.
	if srcBag == 0 && (srcSlot < int64(equipSlotEnd) || (srcSlot >= int64(invSlotBagStart) && srcSlot < int64(invSlotBagEnd)) || (srcSlot >= 67 && srcSlot <= 73)) {
		if msg := s.canUnequipLegs(ctx, itemGUID, itemEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(itemGUID))
			return true
		}
	}
	var invType int64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&invType)
	}
	// Player::FindEquipSlot INVTYPE_RELIC arm (Player.cpp:9817-9845): a
	// relic fits the ranged slot only for its class; isSlotValidForItem
	// has no class context, so the gate runs here.
	if invType == int64(invTypeRelic) {
		if !s.relicFitsClass(ctx, itemEntry) || dstSlot != equipSlotRanged {
			s.sendEquipError(equipErrItemDoesntGoToSlot, rawItemGUID)
			return true
		}
	} else if !s.isSlotValidForItem(uint8(invType), dstSlot) {
		s.sendEquipError(equipErrItemDoesntGoToSlot, rawItemGUID)
		return true
	}
	// Player::FindEquipSlot INVTYPE_2HWEAPON arm (Player.cpp:9756-9776):
	// a polearm or staff 2h always forces the offhand out; any other 2h
	// runs the standard check, which early-returns for Titan's Grip.
	if dstSlot == equipSlotMainhand {
		s.unequipOffhandForTwoHandedWeapon(ctx, uint32(itemEntry))
	}
	var dstItemGUID int64
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, dstSlot).Scan(&dstItemGUID)
	// Player::SwapItem (Player.cpp:13166-13179): the SRC bag leg — a
	// non-empty bag in a bag slot moves only to a bag position or
	// against an empty bag (CanUnequipItem swap term, Player.cpp:11656).
	dstIsBagPos := dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd
	dstIsEmptyBag := dstItemGUID != 0 && s.itemIsBag(ctx, uint64(dstItemGUID)) && s.isBagEmpty(ctx, dstItemGUID)
	if srcBag == 0 && ((srcSlot >= int64(invSlotBagStart) && srcSlot < int64(invSlotBagEnd)) || (srcSlot >= 67 && srcSlot <= 73)) &&
		!dstIsBagPos && !dstIsEmptyBag && s.itemIsNonemptyBag(ctx, uint64(itemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(itemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13189-13199): the DST CanUnequipItem
	// non-bag legs run before the DST bag leg below (Player.cpp:11634-11654
	// order); the destination is always an equipment/bag position here.
	if dstItemGUID != 0 {
		var dstEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&dstEntry)
		if msg := s.canUnequipLegs(ctx, dstItemGUID, dstEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(dstItemGUID))
			return true
		}
	}
	// Player::SwapItem (Player.cpp:13189-13213): displacing a non-empty bag
	// answers EQUIP_ERR_CAN_ONLY_DO_WITH_EMPTY_BAGS unless the dragged item
	// itself sits at a bag position or is itself an empty bag (it can
	// trade places with the bag).
	if dstItemGUID != 0 && s.itemIsNonemptyBag(ctx, uint64(dstItemGUID)) &&
		!(srcBag == 0 && ((srcSlot >= int64(invSlotBagStart) && srcSlot < int64(invSlotBagEnd)) || (srcSlot >= 67 && srcSlot <= 73))) &&
		!(itemGUID != 0 && s.itemIsBag(ctx, uint64(itemGUID)) && s.isBagEmpty(ctx, itemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(dstItemGUID))
		return true
	}
	s.swapInventoryCoordinates(ctx, itemGUID, srcBag, srcSlot, dstItemGUID, 0, int64(dstSlot))
	// Player::SwapItem (Player.cpp:13445-13451, 13484), reached via
	// HandleAutoEquipItemSlotOpcode (ItemHandler.cpp:121): the dependent-
	// aura recheck and AutoUnequipOffhandIfNeed close the swap, and an
	// item that landed in an equipment slot gains its EquipItem apply
	// half. The destination is always a bag-0 slot below
	// INVENTORY_SLOT_BAG_END, so the remove leg always fires.
	if dstSlot < equipSlotEnd {
		s.applyItemDependentAuras(ctx)
	}
	s.removeItemDependentAuras(ctx, 0)
	s.autoUnequipOffhandIfNeeded(ctx)
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	// Player::EquipItem (Player.cpp:12423) — the slot-targeted equip arm
	// fires the Eluna hook the same way the auto-equip arm does.
	s.fireEquipHook(ctx, itemGUID, 255, dstSlot)
	// Player::AddItemDurations (Player.cpp:12315) — same arm.
	s.sendEquippedItemTimeUpdate(ctx, itemGUID)
	s.debug("item slot equipped", "account", s.accountName, "guid", s.playerGUID, "item", itemGUID, "slot", dstSlot)
	return true
}

func (s *session) handleSwapInvItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 2 {
		return true
	}
	dstSlot := payload[0]
	srcSlot := payload[1]
	if srcSlot == dstSlot {
		return true
	}
	// HandleSwapInvItemOpcode (ItemHandler.cpp:90-101): slot validity is
	// Player::IsValidPos(INVENTORY_SLOT_BAG_0, slot, true) — bag-0 slots
	// 0..73 plus the keyring 86..117 — and it fires BEFORE SwapItem's
	// empty-source arm: an invalid source slot answers
	// EQUIP_ERR_ITEM_NOT_FOUND, an invalid destination slot
	// EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT (null item guids == the C++
	// nullptr, nullptr).
	validSwapSlot := func(sl uint8) bool {
		return sl <= 73 || (sl >= invSlotKeyringStart && sl < invSlotKeyringEnd)
	}
	if !validSwapSlot(srcSlot) {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	if !validSwapSlot(dstSlot) {
		s.sendEquipError(equipErrItemDoesntGoToSlot, 0)
		return true
	}
	db := s.server.CharactersStore.DB
	if db == nil {
		return true
	}
	var srcItemGUID, dstItemGUID int64
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, srcSlot).Scan(&srcItemGUID)
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, dstSlot).Scan(&dstItemGUID)
	if srcItemGUID == 0 {
		// Player::SwapItem (Player.cpp:13154-55): an empty source slot is a
		// silent no-op — C++ performs no slot-role normalization.
		return true
	}

	// Player::SwapItem (Player.cpp:13156-60): swapping while dead answers
	// EQUIP_ERR_YOU_ARE_DEAD.
	if s.player.Health == 0 {
		s.sendEquipError(equipErrYouAreDead, uint64(srcItemGUID))
		return true
	}

	// HandleSwapInvItemOpcode (ItemHandler.cpp:90-101): touching bank
	// positions (bag 0, slots 39..73) without an active banker session is a
	// silent drop.
	isBankSlot := func(sl uint8) bool { return sl >= 39 && sl < 74 }
	if (isBankSlot(srcSlot) || isBankSlot(dstSlot)) && !s.canUseBank(ctx, 0) {
		return true
	}

	// Check bag moves: the non-empty-bag legs of Player::CanUnequipItem
	// (Player.cpp:11656-58) are swap-gated (Player.cpp:13166-79,
	// 13189-99) — a non-empty bag may leave its bag slot for another bag
	// position, or trade places with an empty bag.
	isBagSlot := func(sl uint8) bool {
		return (sl >= invSlotBagStart && sl < invSlotBagEnd) || (sl >= 67 && sl <= 73)
	}

	// Player::SwapItem (Player.cpp:13166-13179): the SRC CanUnequipItem
	// legs (missing template, generated loot, combat/arena) run before the
	// bag arms.
	if srcSlot < equipSlotEnd || isBagSlot(srcSlot) {
		var srcEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&srcEntry)
		if msg := s.canUnequipLegs(ctx, srcItemGUID, srcEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(srcItemGUID))
			return true
		}
	}
	dstIsEmptyBag := dstItemGUID != 0 && s.itemIsBag(ctx, uint64(dstItemGUID)) && s.isBagEmpty(ctx, dstItemGUID)
	if isBagSlot(srcSlot) && !isBagSlot(dstSlot) && !dstIsEmptyBag && s.itemIsNonemptyBag(ctx, uint64(srcItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(srcItemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13189-13199): the DST CanUnequipItem legs.
	if dstItemGUID != 0 && (dstSlot < equipSlotEnd || isBagSlot(dstSlot)) {
		var dstEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&dstEntry)
		if msg := s.canUnequipLegs(ctx, dstItemGUID, dstEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(dstItemGUID))
			return true
		}
	}
	srcIsEmptyBag := srcItemGUID != 0 && s.itemIsBag(ctx, uint64(srcItemGUID)) && s.isBagEmpty(ctx, srcItemGUID)
	if isBagSlot(dstSlot) && !isBagSlot(srcSlot) && !srcIsEmptyBag && s.itemIsNonemptyBag(ctx, uint64(dstItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(dstItemGUID))
		return true
	}

	// Player::CanStoreItem_InSpecificSlot (Player.cpp:10518): a non-empty
	// bag cannot move into a slot that is not a bag position.
	if !isBagSlot(dstSlot) && s.itemIsNonemptyBag(ctx, uint64(srcItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(srcItemGUID))
		return true
	}
	if !isBagSlot(srcSlot) && s.itemIsNonemptyBag(ctx, uint64(dstItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(dstItemGUID))
		return true
	}

	// Player::SwapItem (Player.cpp:13245-13293): the merge/fill attempt runs
	// after the DST unequip checks — never before them.
	if srcItemGUID != 0 && dstItemGUID != 0 {
		if merged, _ := s.tryMergeStacks(ctx, srcItemGUID, 0, srcSlot, dstItemGUID, 0, dstSlot); merged {
			s.debug("inventory items merged", "account", s.accountName, "src", srcSlot, "dst", dstSlot)
			return true
		}
	}

	// Player::CanStoreItem (Player.cpp:10713-10719): a loot-generated item
	// moved through the inventory/bank move checks answers
	// EQUIP_ERR_ALREADY_LOOTED (equipment/bag positions were covered by the
	// CanUnequipItem legs above).
	if s.server.containerLootGenerated(uint64(srcItemGUID)) {
		s.sendEquipError(equipErrAlreadyLooted, uint64(srcItemGUID))
		return true
	}
	if dstItemGUID != 0 && s.server.containerLootGenerated(uint64(dstItemGUID)) {
		s.sendEquipError(equipErrAlreadyLooted, uint64(dstItemGUID))
		return true
	}
	// If putting item into a bag slot (19..22 or 67..73), ensure it is a bag container and bank slot is purchased
	if isBagSlot(dstSlot) && srcItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if invType != 18 {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
		if dstSlot >= 67 && dstSlot <= 73 && int(dstSlot-67) >= int(s.player.BankBagSlots) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
	}
	if isBagSlot(srcSlot) && dstItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if invType != 18 {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
		if srcSlot >= 67 && srcSlot <= 73 && int(srcSlot-67) >= int(s.player.BankBagSlots) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
	}

	// Validate equipping: if dstSlot is equipment slot (< 19), validate srcItemGUID can go there
	if dstSlot < equipSlotEnd && srcItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if !s.isSlotValidForItem(uint8(invType), dstSlot) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
		if dstSlot == equipSlotMainhand && invType == 17 {
			var offhandItem int64
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, equipSlotOffhand).Scan(&offhandItem)
			if offhandItem != 0 && offhandItem != srcItemGUID {
				freeSlot, ok := s.findFreeBackpackSlot(ctx)
				if !ok {
					s.sendEquipError(equipErrInvFull, uint64(srcItemGUID))
					return true
				}
				_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE guid = ? AND item = ?", freeSlot, s.playerGUID, offhandItem)
			}
		}
	}
	// Validate equipping: if srcSlot is equipment slot (< 19) and dstItemGUID != 0, validate dstItemGUID can go there
	if srcSlot < equipSlotEnd && dstItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if !s.isSlotValidForItem(uint8(invType), srcSlot) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
		if srcSlot == equipSlotMainhand && invType == 17 {
			var offhandItem int64
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, equipSlotOffhand).Scan(&offhandItem)
			if offhandItem != 0 && offhandItem != dstItemGUID {
				freeSlot, ok := s.findFreeBackpackSlot(ctx)
				if !ok {
					s.sendEquipError(equipErrInvFull, uint64(dstItemGUID))
					return true
				}
				_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE guid = ? AND item = ?", freeSlot, s.playerGUID, offhandItem)
			}
		}
	}

	s.swapInventoryCoordinates(ctx, srcItemGUID, 0, int64(srcSlot), dstItemGUID, 0, int64(dstSlot))
	// Player::SwapItem (Player.cpp:13216-13250): the move case (empty
	// destination) adjusts quest counts across the bank boundary — out of
	// the bank adds, into the bank removes. Equipment/bag-slot destinations
	// (Player.cpp:13240-13250) change nothing.
	if dstItemGUID == 0 && dstSlot >= invSlotBagEnd {
		srcBank := srcSlot >= 39 && srcSlot < 74
		dstBank := dstSlot >= 39 && dstSlot < 74
		if dstBank || srcBank {
			var moveEntry, moveCount int64
			if db.QueryRowContext(ctx, "SELECT itemEntry, count FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&moveEntry, &moveCount) == nil && moveEntry != 0 {
				if dstBank {
					s.adjustQuestItemCount(ctx, uint32(moveEntry), uint32(moveCount), false)
				} else {
					s.adjustQuestItemCount(ctx, uint32(moveEntry), uint32(moveCount), true)
				}
			}
		}
	}
	// Player::SwapItem (Player.cpp:13445-13451, 13484): the dependent-aura
	// recheck and AutoUnequipOffhandIfNeed close the swap — the
	// RemoveItem legs ran with update=false, so the _ApplyItemMods aura
	// leg never fired, and an item that landed in an equipment slot
	// gains its EquipItem apply half.
	if srcSlot < equipSlotEnd || dstSlot < equipSlotEnd {
		s.applyItemDependentAuras(ctx)
	}
	if srcSlot < invSlotBagEnd || dstSlot < invSlotBagEnd {
		s.removeItemDependentAuras(ctx, 0)
	}
	s.autoUnequipOffhandIfNeeded(ctx)
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("inventory items swapped", "account", s.accountName, "src", srcSlot, "dst", dstSlot)
	return true
}

// interiorBagSlot decodes a packet bag byte to the bag-slot whose interior
// it addresses (normalized 1..4 -> 19..22, 5..11 -> 67..73; standard
// 19..22/67..73 pass through), or -1 for non-interior bytes.
func interiorBagSlot(bag uint8) int64 {
	switch {
	case bag >= 1 && bag <= 4:
		return int64(18 + bag)
	case bag >= 5 && bag <= 11:
		return int64(62 + bag)
	case (bag >= invSlotBagStart && bag < invSlotBagEnd) || (bag >= 67 && bag <= 73):
		return int64(bag)
	}
	return -1
}

// swapSlotValid mirrors the slot half of Player::IsValidPos(bag, slot, true)
// (Player.cpp:10185-10231) for the swap handlers: bag-0 slots must fall in
// the equipment/bag/backpack/keyring/bank ranges, interior slots below the
// bag's ContainerSlots. The bag-byte half is already covered by
// inventoryBagKey.
func (s *session) swapSlotValid(ctx context.Context, bagKey int64, slot uint8) bool {
	if bagKey == 0 {
		return slot < equipSlotEnd ||
			(slot >= invSlotBagStart && slot < invSlotBagEnd) ||
			(slot >= invSlotItemStart && slot < invSlotItemEnd) ||
			(slot >= 39 && slot < 67) ||
			(slot >= 67 && slot < 74) ||
			(slot >= invSlotKeyringStart && slot < invSlotKeyringEnd)
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	var bagSlots int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(ContainerSlots, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, bagKey)).Scan(&bagSlots); err != nil || bagSlots <= 0 {
		return true
	}
	return int64(slot) < bagSlots
}

func (s *session) handleSwapItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	slotBagA := payload[0]
	slotSlotA := payload[1]
	slotBagB := payload[2]
	slotSlotB := payload[3]

	db := s.server.CharactersStore.DB
	if db == nil {
		return true
	}

	bagKeyA, ok1 := s.inventoryBagKey(ctx, slotBagA)
	bagKeyB, ok2 := s.inventoryBagKey(ctx, slotBagB)
	// HandleSwapItem (ItemHandler.cpp:143-156): the source position is
	// validated first (EQUIP_ERR_ITEM_NOT_FOUND), then the destination
	// (EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT). A is the packet dst, B the src.
	if !ok2 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	if !ok1 {
		s.sendEquipError(equipErrItemDoesntGoToSlot, 0)
		return true
	}

	if bagKeyA == bagKeyB && slotSlotA == slotSlotB {
		return true
	}

	// Player::IsValidPos (Player.cpp:10185-10231): the slot byte must name
	// a real position — bag-0 slots outside the equipment/bag/backpack/
	// keyring/bank ranges, and interior slots past the bag's ContainerSlots,
	// are rejected by the handler (ItemHandler.cpp:143-156) before
	// Player::SwapItem runs: source side ITEM_NOT_FOUND, destination side
	// EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT.
	if !s.swapSlotValid(ctx, bagKeyB, slotSlotB) {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	if !s.swapSlotValid(ctx, bagKeyA, slotSlotA) {
		s.sendEquipError(equipErrItemDoesntGoToSlot, 0)
		return true
	}

	// HandleSwapItem (ItemHandler.cpp:158-169): touching bank positions
	// without an active banker session is a silent drop, and it runs in the
	// handler BEFORE Player::SwapItem — so ahead of the dead check below.
	// Player::IsBankPos (Player.cpp:10163-72): bag-0 slots 39..73, or any
	// slot inside a bank bag (standard-encoding bytes 67..73, normalized
	// interior bytes 5..11).
	isBankPos := func(bag, slot uint8) bool {
		if (bag == 0 || bag == invSlotBag0) && slot >= 39 && slot < 74 {
			return true
		}
		return (bag >= 67 && bag <= 73) || (bag >= 5 && bag <= 11)
	}
	if isBankPos(slotBagB, slotSlotB) && !s.canUseBank(ctx, 0) {
		return true
	}
	if isBankPos(slotBagA, slotSlotA) && !s.canUseBank(ctx, 0) {
		return true
	}

	var itemGUIDA, itemGUIDB int64
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ? LIMIT 1", s.playerGUID, bagKeyA, slotSlotA).Scan(&itemGUIDA)
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ? LIMIT 1", s.playerGUID, bagKeyB, slotSlotB).Scan(&itemGUIDB)
	if itemGUIDA == 0 && itemGUIDB == 0 {
		return true
	}

	dstBag, dstSlot, dstBagKey, dstItemGUID := slotBagA, slotSlotA, bagKeyA, itemGUIDA
	srcBag, srcSlot, srcBagKey, srcItemGUID := slotBagB, slotSlotB, bagKeyB, itemGUIDB
	if srcItemGUID == 0 {
		// Player::SwapItem (Player.cpp:13154-55): an empty source slot is a
		// silent no-op — C++ performs no slot-role normalization.
		return true
	}

	// Player::SwapItem (Player.cpp:13156-60): swapping while dead answers
	// EQUIP_ERR_YOU_ARE_DEAD.
	if s.player.Health == 0 {
		s.sendEquipError(equipErrYouAreDead, uint64(srcItemGUID))
		return true
	}

	// Player::SwapItem (Player.cpp:13166-13179): the SRC CanUnequipItem
	// legs (missing template, generated loot, combat/arena) run before the
	// bag-in-self arm; the swap-gated non-empty-bag leg keeps its existing
	// arm below, in C++ position.
	if srcBagKey == 0 && (srcSlot < equipSlotEnd || (srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot <= 73)) {
		var srcEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&srcEntry)
		if msg := s.canUnequipLegs(ctx, srcItemGUID, srcEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(srcItemGUID))
			return true
		}
	}

	// Bag-lift checks (Player::CanUnequipItem, Player.cpp:11626): a non-empty bag
	// may leave its bag slot only when the C++ swap term holds — dst is a bag
	// position, or the item at dst is an empty bag (Player.cpp:13170); the
	// destination side is symmetric (Player.cpp:13207). The !IsBagPos(src) arm
	// is folded away: these branches only run for bag positions.
	srcIsBagPos := srcBagKey == 0 && ((srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot <= 73))
	dstIsBagPos := dstBagKey == 0 && ((dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) || (dstSlot >= 67 && dstSlot <= 73))
	dstIsEmptyBag := dstItemGUID != 0 && s.itemIsBag(ctx, uint64(dstItemGUID)) && s.isBagEmpty(ctx, dstItemGUID)
	srcIsEmptyBag := srcItemGUID != 0 && s.itemIsBag(ctx, uint64(srcItemGUID)) && s.isBagEmpty(ctx, srcItemGUID)
	if srcIsBagPos && srcItemGUID != 0 && !dstIsBagPos && !dstIsEmptyBag && s.itemIsNonemptyBag(ctx, uint64(srcItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(srcItemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13181): putting an equipped/bank bag into
	// its own interior answers EQUIP_ERR_NONEMPTY_BAG_OVER_OTHER_BAG.
	if srcIsBagPos && interiorBagSlot(slotBagA) == int64(slotSlotB) {
		s.sendEquipError(equipErrNonemptyBagOverOtherBag, uint64(srcItemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13187): equipping a bag from inside itself
	// answers EQUIP_ERR_ITEMS_CANT_BE_SWAPPED.
	if dstIsBagPos && interiorBagSlot(slotBagB) == int64(slotSlotA) {
		s.sendEquipError(equipErrItemsCantBeSwapped, uint64(srcItemGUID))
		return true
	}
	// Player::SwapItem (Player.cpp:13189-13199): the DST CanUnequipItem
	// legs mirror the SRC ones and run after the bag-from-inside arm.
	if dstItemGUID != 0 && dstBagKey == 0 && (dstSlot < equipSlotEnd || (dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) || (dstSlot >= 67 && dstSlot <= 73)) {
		var dstEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&dstEntry)
		if msg := s.canUnequipLegs(ctx, dstItemGUID, dstEntry); msg != equipErrOk {
			s.sendEquipError(msg, uint64(dstItemGUID))
			return true
		}
	}
	if dstIsBagPos && dstItemGUID != 0 && !srcIsBagPos && !srcIsEmptyBag && s.itemIsNonemptyBag(ctx, uint64(dstItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(dstItemGUID))
		return true
	}

	// Player::SwapItem (Player.cpp:13245-13293): the merge/fill attempt runs
	// after the DST unequip checks — never before them.
	if srcItemGUID != 0 && dstItemGUID != 0 {
		if merged, _ := s.tryMergeStacks(ctx, srcItemGUID, srcBagKey, srcSlot, dstItemGUID, dstBagKey, dstSlot); merged {
			s.debug("items merged across bags", "account", s.accountName, "srcBag", srcBag, "srcSlot", srcSlot, "dstBag", dstBag, "dstSlot", dstSlot)
			return true
		}
	}

	// Player::CanStoreItem (Player.cpp:10713-10719): a loot-generated item
	// moved through the inventory/bank move checks answers
	// EQUIP_ERR_ALREADY_LOOTED (equipment/bag positions were covered by the
	// CanUnequipItem legs above).
	if s.server.containerLootGenerated(uint64(srcItemGUID)) {
		s.sendEquipError(equipErrAlreadyLooted, uint64(srcItemGUID))
		return true
	}
	if dstItemGUID != 0 && s.server.containerLootGenerated(uint64(dstItemGUID)) {
		s.sendEquipError(equipErrAlreadyLooted, uint64(dstItemGUID))
		return true
	}

	// Moving a non-empty bag into a specific slot that is not a bag position
	// is rejected (Player::CanStoreItem_InSpecificSlot, Player.cpp:10518);
	// the same code guards the in-bag path (Player::CanStoreItem_InBag),
	// where the destination can never be a bag position. The full-swap case
	// checks both move directions in C++ order (src->dst, then dst->src).
	if srcItemGUID != 0 && !(dstBagKey == 0 && ((dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) || (dstSlot >= 67 && dstSlot <= 73))) && s.itemIsNonemptyBag(ctx, uint64(srcItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(srcItemGUID))
		return true
	}
	if dstItemGUID != 0 && !(srcBagKey == 0 && ((srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot <= 73))) && s.itemIsNonemptyBag(ctx, uint64(dstItemGUID)) {
		s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(dstItemGUID))
		return true
	}

	// Equipping a bag into bag slot (19..22 or 67..73)
	if dstBagKey == 0 && ((dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) || (dstSlot >= 67 && dstSlot <= 73)) && srcItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if invType != 18 {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
		if dstSlot >= 67 && dstSlot <= 73 && int(dstSlot-67) >= int(s.player.BankBagSlots) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
	}
	if srcBagKey == 0 && ((srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot <= 73)) && dstItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if invType != 18 {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
		if srcSlot >= 67 && srcSlot <= 73 && int(srcSlot-67) >= int(s.player.BankBagSlots) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
	}

	// If dstBagKey == 0 and dstSlot < equipSlotEnd (equipping), validate srcItemGUID
	if dstBagKey == 0 && dstSlot < equipSlotEnd && srcItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if !s.isSlotValidForItem(uint8(invType), dstSlot) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcItemGUID))
			return true
		}
		if dstSlot == equipSlotMainhand && invType == 17 {
			var offhandItem int64
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, equipSlotOffhand).Scan(&offhandItem)
			if offhandItem != 0 && offhandItem != srcItemGUID {
				freeSlot, ok := s.findFreeBackpackSlot(ctx)
				if !ok {
					s.sendEquipError(equipErrInvFull, uint64(srcItemGUID))
					return true
				}
				_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE guid = ? AND item = ?", freeSlot, s.playerGUID, offhandItem)
			}
		}
	}
	// If srcBagKey == 0 and srcSlot < equipSlotEnd (equipping from dst to src), validate dstItemGUID
	if srcBagKey == 0 && srcSlot < equipSlotEnd && dstItemGUID != 0 {
		var itemEntry int64
		_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", dstItemGUID).Scan(&itemEntry)
		var invType int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT InventoryType FROM item_template WHERE entry = ?", itemEntry).Scan(&invType)
		}
		if !s.isSlotValidForItem(uint8(invType), srcSlot) {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(dstItemGUID))
			return true
		}
		if srcSlot == equipSlotMainhand && invType == 17 {
			var offhandItem int64
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, equipSlotOffhand).Scan(&offhandItem)
			if offhandItem != 0 && offhandItem != dstItemGUID {
				freeSlot, ok := s.findFreeBackpackSlot(ctx)
				if !ok {
					s.sendEquipError(equipErrInvFull, uint64(dstItemGUID))
					return true
				}
				_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE guid = ? AND item = ?", freeSlot, s.playerGUID, offhandItem)
			}
		}
	}

	s.swapInventoryCoordinates(ctx, srcItemGUID, srcBagKey, int64(srcSlot), dstItemGUID, dstBagKey, int64(dstSlot))
	// Player::SwapItem (Player.cpp:13216-13250): the move case (empty
	// destination) adjusts quest counts across the bank boundary — out of
	// the bank adds, into the bank removes. Equipment destinations
	// (Player.cpp:13240-13250, slots 0..22) change nothing.
	if dstItemGUID == 0 && !(dstBagKey == 0 && dstSlot < invSlotBagEnd) {
		var moveEntry, moveCount int64
		if db.QueryRowContext(ctx, "SELECT itemEntry, count FROM item_instance WHERE guid = ?", srcItemGUID).Scan(&moveEntry, &moveCount) == nil && moveEntry != 0 {
			if isBankPos(slotBagA, slotSlotA) {
				s.adjustQuestItemCount(ctx, uint32(moveEntry), uint32(moveCount), false)
			} else if isBankPos(slotBagB, slotSlotB) {
				s.adjustQuestItemCount(ctx, uint32(moveEntry), uint32(moveCount), true)
			}
		}
	}
	// Player::SwapItem (Player.cpp:13445-13451): after the swap, dependent
	// auras are rechecked when either side sat in a bag-0 slot below
	// INVENTORY_SLOT_BAG_END — the RemoveItem legs ran with update=false,
	// so the _ApplyItemMods aura leg never fired. An item that landed in
	// an equipment slot also gains its EquipItem apply half.
	if (srcBagKey == 0 && srcSlot < equipSlotEnd) || (dstBagKey == 0 && dstSlot < equipSlotEnd) {
		s.applyItemDependentAuras(ctx)
	}
	if (srcBagKey == 0 && srcSlot < invSlotBagEnd) || (dstBagKey == 0 && dstSlot < invSlotBagEnd) {
		s.removeItemDependentAuras(ctx, 0)
	}
	// Player::SwapItem (Player.cpp:13452-13483): after the swap, "if
	// player is moving bags and is looting an item inside this bag
	// release the loot". IsBagPos(src)/IsBagPos(dst) picks the bag at
	// the moved slot; its contents are scanned for the open loot's
	// item GUID (an open creature loot can never match an item GUID,
	// so the LootItemGUID != 0 gate is the exact reachable arm). The
	// C++ arm runs on the post-swap state, and Go's swap leaves bag
	// contents untouched, so the check runs here after the commit.
	if loot := s.activeLoot; loot != nil && loot.LootItemGUID != 0 {
		srcIsBagSlot := srcBagKey == 0 && ((srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot <= 73))
		dstIsBagSlot := dstBagKey == 0 && ((dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) || (dstSlot >= 67 && dstSlot <= 73))
		released := false
		if srcIsBagSlot && srcItemGUID != 0 && s.itemInsideBag(ctx, uint64(srcItemGUID), loot.LootItemGUID) {
			s.doLootRelease(loot)
			released = true
		}
		if !released && dstIsBagSlot && dstItemGUID != 0 && s.activeLoot != nil && s.itemInsideBag(ctx, uint64(dstItemGUID), loot.LootItemGUID) {
			s.doLootRelease(s.activeLoot)
		}
	}
	// Player::SwapItem (Player.cpp:13484): AutoUnequipOffhandIfNeed closes
	// every swap.
	s.autoUnequipOffhandIfNeeded(ctx)
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("items swapped across bags", "account", s.accountName, "srcBag", srcBag, "srcSlot", srcSlot, "dstBag", dstBag, "dstSlot", dstSlot)
	return true
}

// canChangeEquipStateInCombat mirrors ItemTemplate::CanChangeEquipStateInCombat
// (ItemTemplate.cpp:35-50): relics, shields and holdables (by inventory type)
// and weapons/projectiles (by class) may change equip state in combat.
func canChangeEquipStateInCombat(invType, class uint32) bool {
	switch invType {
	case invTypeRelic, 14, 23: // INVTYPE_RELIC, INVTYPE_SHIELD, INVTYPE_HOLDABLE (ItemTemplate.h:275-289)
		return true
	}
	switch class {
	case itemClassWeapon, itemClassProjectile: // ITEM_CLASS_WEAPON, ITEM_CLASS_PROJECTILE (ItemTemplate.h:296-302)
		return true
	}
	return false
}

// unequipCombatError mirrors the combat/arena legs of Player::CanUnequipItem
// (Player.cpp:11646-11654): gear that cannot change equip state in combat
// answers EQUIP_ERR_NOT_IN_COMBAT while in combat, or
// EQUIP_ERR_NOT_DURING_ARENA_MATCH in a live arena. Returns equipErrOk when
// the move is allowed. The IsCharmed leg (Player.cpp:11643-11644) has no Go
// player model and stays unbridged. The in-arena proxy is the active arena
// queue entry past the wait queue (arena_team.go documents the
// established/in-progress leg mapping), the same proxy handleUseItem uses.
func (s *session) unequipCombatError(invType, class uint32) uint8 {
	if canChangeEquipStateInCombat(invType, class) {
		return equipErrOk
	}
	if s.isInCombat() {
		return equipErrNotInCombat
	}
	for i := range s.bgQueues {
		if e := &s.bgQueues[i]; e.Active && e.IsArena && e.Status == BGStatusInProgress {
			return equipErrNotDuringArenaMatch
		}
	}
	return equipErrOk
}

// canUnequipLegs mirrors the non-bag legs of Player::CanUnequipItem
// (Player.cpp:11634-11654): a missing template answers
// EQUIP_ERR_ITEM_NOT_FOUND, generated loot EQUIP_ERR_ALREADY_LOOTED, and the
// combat/arena legs delegate to unequipCombatError. The IsCharmed leg
// (Player.cpp:11643-11644) has no Go player model and stays unbridged; the
// swap-gated non-empty-bag leg (Player.cpp:11656-11658) stays in the
// caller's existing bag arms, which already encode the swap terms.
func (s *session) canUnequipLegs(ctx context.Context, itemGUID, itemEntry int64) uint8 {
	if itemGUID == 0 {
		return equipErrOk
	}
	var invType, class int64
	found := false
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(InventoryType, 0), COALESCE(Class, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&invType, &class); err == nil {
			found = true
		}
	}
	if !found {
		return equipErrItemNotFound
	}
	if s.server.containerLootGenerated(uint64(itemGUID)) {
		return equipErrAlreadyLooted
	}
	return s.unequipCombatError(uint32(invType), uint32(class))
}

func (s *session) handleDestroyItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 3 {
		return true
	}
	bag := payload[0]
	slot := payload[1]
	count := payload[2]
	db := s.server.CharactersStore.DB
	if db == nil {
		return true
	}
	bagKey, ok := s.inventoryBagKey(ctx, bag)
	if !ok {
		// HandleDestroyItemOpcode (ItemHandler.cpp:294-297): an
		// unresolvable position answers EQUIP_ERR_ITEM_NOT_FOUND —
		// Player::GetItemByPos returns null for it.
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	var itemGUID, currentCount int64
	var itemEntry int64
	err := db.QueryRowContext(ctx, `SELECT ci.item, ii.count, ii.itemEntry FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, s.playerGUID, bagKey, slot).Scan(&itemGUID, &currentCount, &itemEntry)
	// HandleDestroyItemOpcode (ItemHandler.cpp:294-297): a missing item
	// answers EQUIP_ERR_ITEM_NOT_FOUND — C++ CanUnequipItem returns
	// EQUIP_ERR_OK for empty slots, so the error lands regardless of
	// position.
	if err != nil || itemGUID == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	var tplFlags, tplInvType, tplClass int64
	tplFound := false
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		if ferr := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0), COALESCE(InventoryType, 0), COALESCE(Class, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&tplFlags, &tplInvType, &tplClass); ferr == nil {
			tplFound = true
		}
	}
	// HandleDestroyItemOpcode (ItemHandler.cpp:283-291): equipment and bag
	// positions run Player::CanUnequipItem(pos, false) before the not-found
	// and flag arms. The empty-slot arm is already covered above; the
	// failure arms below are its remaining legs (Player.cpp:11626-11662).
	if bagKey == 0 && (slot < equipSlotEnd || (slot >= invSlotBagStart && slot < invSlotBagEnd) || (slot >= 67 && slot <= 73)) {
		// A missing template row answers EQUIP_ERR_ITEM_NOT_FOUND
		// (Player.cpp:11634-11636).
		if !tplFound {
			s.sendEquipError(equipErrItemNotFound, 0)
			return true
		}
		// m_lootGenerated (Player.cpp:11640-11641).
		if s.server.containerLootGenerated(uint64(itemGUID)) {
			s.sendEquipError(equipErrAlreadyLooted, uint64(itemGUID))
			return true
		}
		// IsCharmed (Player.cpp:11643-11644) has no Go player model —
		// documented gap, not bridged.
		// Combat (Player.cpp:11646-11654): gear that cannot change equip
		// state in combat refuses while in combat or a live arena.
		if msg := s.unequipCombatError(uint32(tplInvType), uint32(tplClass)); msg != equipErrOk {
			s.sendEquipError(msg, uint64(itemGUID))
			return true
		}
		// Non-empty bag (Player.cpp:11656-11658, swap=false).
		if (slot >= invSlotBagStart && slot < invSlotBagEnd) || (slot >= 67 && slot <= 73) {
			if !s.isBagEmpty(ctx, itemGUID) {
				s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(itemGUID))
				return true
			}
		}
	}
	// HandleDestroyItemOpcode (ItemHandler.cpp:299-303): items flagged
	// ITEM_FLAG_NO_USER_DESTROY (ItemTemplate.h:157, 0x20) answer
	// EQUIP_ERR_CANT_DROP_SOULBOUND instead of being destroyed.
	if tplFound && tplFlags&0x20 != 0 {
		s.sendEquipError(equipErrCantDropSoulbound, 0)
		return true
	}
	removedCount := uint32(count)
	if count == 0 || currentCount <= int64(count) {
		removedCount = uint32(currentCount)
	}
	s.adjustQuestItemCount(ctx, uint32(itemEntry), removedCount, false)
	// Player::RemoveItem -> _ApplyItemMods(false) (Player.cpp:12419): a
	// destroyed equipped item sheds its equip spells before the row goes.
	if bagKey == 0 && slot < equipSlotEnd && (currentCount <= int64(count) || count == 0) {
		s.removeItemSetItem(ctx, uint32(itemEntry))
		s.applyItemEquipSpells(ctx, itemGUID, uint32(itemEntry), false)
		s.removeItemDependentAuras(ctx, uint64(itemGUID))
		s.applyEnchantEquipSpells(ctx, itemGUID, uint32(itemEntry), false)
	}
	if currentCount <= int64(count) || count == 0 {
		_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, itemGUID)
		// Player::DestroyItem (Player.cpp:12638-12642): contained items go
		// down with a destroyed bag, even if the empty-bag gate above was
		// bypassed somehow.
		var contained []int64
		if rows, err := db.QueryContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = ?", s.playerGUID, itemGUID); err == nil {
			for rows.Next() {
				var cg int64
				if rows.Scan(&cg) == nil {
					contained = append(contained, cg)
				}
			}
			rows.Close()
		}
		// Player::DestroyItem (Player.cpp:12638-12642): contained items
		// are destroyed before the bag itself, each firing OnItemRemove,
		// then the bag fires its own (Player.cpp:12662).
		for _, cg := range contained {
			s.fireItemRemoveHook(ctx, uint64(cg))
		}
		s.fireItemRemoveHook(ctx, uint64(itemGUID))
		// Player::DestroyItem (Player.cpp:12645-12660) + Item::SaveToDB
		// ITEM_REMOVED (Item.cpp:380-397): wrapped items drop their
		// character_gifts row, refundable/soulbound-tradeable state
		// clears, and unlooted stored container loot is removed.
		for _, cg := range contained {
			s.setItemNotRefundable(ctx, uint64(cg))
			s.clearSoulboundTradeable(ctx, uint64(cg))
			_, _ = db.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", cg)
			s.server.removeStoredContainerLoot(ctx, uint64(cg))
			_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", cg)
		}
		s.setItemNotRefundable(ctx, uint64(itemGUID))
		s.clearSoulboundTradeable(ctx, uint64(itemGUID))
		_, _ = db.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", itemGUID)
		s.server.removeStoredContainerLoot(ctx, uint64(itemGUID))
		_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ?", s.playerGUID, itemGUID)
		_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
		// Player::RemoveItem arm (Player.cpp:12660): a destroyed item sheds
		// its ITEM_SPELLTRIGGER_ON_NO_DELAY_USE obtain auras.
		s.applyItemObtainSpells(ctx, uint32(itemEntry), 0, false)
		s.despawnItem(uint64(itemGUID))
	} else {
		_, _ = db.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", count, itemGUID)
	}
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("item destroyed", "account", s.accountName, "item", itemGUID, "bag", bag, "slot", slot, "count", count)
	return true
}

// fireRemove selects the C++ destroy kind: true when the caller destroys
// via DestroyItem / DestroyItemCount (cast-item transform,
// SpellEffects.cpp:2104; pet feed, SpellEffects.cpp:4193), which fires
// ITEM_EVENT_ON_REMOVE (5) for a fully-consumed stack — false when the
// caller removes via Player::RemoveItem (Mug Transformation,
// SpellEffects.cpp:3646), which never reaches DestroyItem and never fires.
func (s *session) consumeInventoryItemByGUID(ctx context.Context, itemGUID uint64, count uint32, fireRemove bool) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 || count == 0 {
		return false
	}
	db := s.server.CharactersStore.DB
	var itemEntry, currentCount int64
	if err := db.QueryRowContext(ctx, "SELECT ii.itemEntry, ii.count FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.item = ? LIMIT 1", s.playerGUID, int64(itemGUID)).Scan(&itemEntry, &currentCount); err != nil || itemEntry <= 0 || currentCount < int64(count) {
		return false
	}
	s.adjustQuestItemCount(ctx, uint32(itemEntry), count, false)
	if currentCount == int64(count) {
		if fireRemove {
			s.fireItemRemoveHook(ctx, itemGUID)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, int64(itemGUID)); err != nil {
			return false
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", int64(itemGUID)); err != nil {
			return false
		}
		// Player::RemoveItem arm (Player.cpp:12660): a fully consumed item
		// sheds its ITEM_SPELLTRIGGER_ON_NO_DELAY_USE obtain auras.
		s.applyItemObtainSpells(ctx, uint32(itemEntry), 0, false)
		s.despawnItem(itemGUID)
	} else if _, err := db.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", count, int64(itemGUID)); err != nil {
		return false
	}
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true
}

func (s *session) syncEquipmentCache(ctx context.Context) {
	if !s.playerLoaded || s.player == nil || s.server.CharactersStore.DB == nil {
		return
	}
	db := s.server.CharactersStore.DB
	slots := make([]uint32, equipSlotEnd)
	enchants := make([]uint32, equipSlotEnd)
	rows, err := db.QueryContext(ctx, `SELECT ci.slot, ii.itemEntry, COALESCE(ii.enchantments, '') FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ?`, s.playerGUID, equipSlotEnd)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var slot, entry int64
			var encStr string
			if err := rows.Scan(&slot, &entry, &encStr); err == nil && slot < int64(len(slots)) {
				slots[slot] = uint32(entry)
				if encStr != "" {
					fields := strings.Fields(encStr)
					if len(fields) > 0 {
						if encID, pErr := strconv.ParseUint(fields[0], 10, 32); pErr == nil {
							enchants[slot] = uint32(encID)
						}
					}
					// TEMP_ENCHANTMENT_SLOT is triplet 1 (fields[3]); the
					// visible-enchantment field packs perm low, temp high
					// (SetVisibleItemSlot, Player.cpp:12456-12469).
					if len(fields) > 3 {
						if encID, pErr := strconv.ParseUint(fields[3], 10, 32); pErr == nil {
							enchants[slot] |= uint32(encID) << 16
						}
					}
				}
			}
		}
	}
	parts := make([]string, equipSlotEnd*2)
	for i := 0; i < int(equipSlotEnd); i++ {
		parts[i*2] = strconv.FormatUint(uint64(slots[i]), 10)
		parts[i*2+1] = strconv.FormatUint(uint64(enchants[i]), 10)
	}
	cacheStr := strings.Join(parts, " ") + " "
	s.player.Equipment = cacheStr
	_, _ = db.ExecContext(ctx, "UPDATE characters SET equipmentCache = ? WHERE guid = ?", cacheStr, s.playerGUID)
	_ = s.calculatePlayerStats(ctx, s.player)
}

func inventoryTypeToSlot(invType uint8) uint8 {
	switch invType {
	case 1: // Head
		return equipSlotHead
	case 2: // Neck
		return equipSlotNeck
	case 3: // Shoulders
		return equipSlotShoulder
	case 4: // Body/Shirt
		return equipSlotBody
	case 5, 20: // Chest / Robe
		return equipSlotChest
	case 6: // Waist
		return equipSlotWaist
	case 7: // Legs
		return equipSlotLegs
	case 8: // Feet
		return equipSlotFeet
	case 9: // Wrists
		return equipSlotWrists
	case 10: // Hands
		return equipSlotHands
	case 11: // Finger
		return equipSlotFinger1
	case 12: // Trinket
		return equipSlotTrinket1
	case 13, 17, 21: // Weapon, 2HWeapon, Mainhand
		return equipSlotMainhand
	case 14, 22, 23: // Shield, Offhand, Holdable
		return equipSlotOffhand
	case 15, 25, 26: // Ranged, Thrown, RangedRight
		return equipSlotRanged
	case 16: // Back/Cloak
		return equipSlotBack
	case 18: // Bag
		return invSlotBagStart
	case 19: // Tabard
		return equipSlotTabard
	default:
		return 255
	}
}

// handleItemNameQuery processes CMSG_ITEM_NAME_QUERY (0x2C4).
// Reference: WorldSession::HandleItemNameQueryOpcode (ItemHandler.cpp:812) +
// ObjectMgr::LoadItemSetNames (ObjectMgr.cpp:3449). The C++ serves
// `item_set_names` (the set display name + InventoryType keyed by item entry),
// not item_template: entries without a set name get no response at all, and set
// members missing a name row fall back to item_template at load time. The
// item_set_names_locale fallback has no Go analog (enUS-only session locale).
func (s *session) handleItemNameQuery(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:839): drop when no player is logged in —
	// the reference never answers the query for a playerless session.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	itemID, err := r.ReadU32()
	if err != nil {
		return true
	}
	if _, err := r.ReadU64(); err != nil {
		// C++ reads (and skips) the guid: a short tail throws and the
		// packet is skipped with no response (WorldSession.cpp:425-432).
		return true
	}

	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	var name string
	var invType int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT name, InventoryType FROM item_set_names WHERE entry = ? LIMIT 1", itemID).Scan(&name, &invType); err != nil {
		var itemSet int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT name, InventoryType, itemset FROM item_template WHERE entry = ? LIMIT 1", itemID).Scan(&name, &invType, &itemSet); err != nil || itemSet == 0 {
			return true
		}
	}

	// LoadItemSetNames (ObjectMgr.cpp) and the item_template load both
	// clamp InventoryType >= MAX_INVTYPE (29) to INVTYPE_NON_EQUIP (0);
	// the query response carries the clamped value, never the raw row.
	if invType < 0 || invType >= 29 {
		invType = 0
	}
	buf := protocol.NewBuffer(len(name) + 16)
	buf.WriteU32(itemID)
	buf.WriteCString(name)
	buf.WriteU32(uint32(invType))
	return s.write(uint16(protocol.OpcodeSMSG_ITEM_NAME_QUERY_RESPONSE), buf.Bytes(), true) == nil
}

// handleItemTextQuery processes CMSG_ITEM_TEXT_QUERY (0x243).
// Reference: WorldSession::HandleItemTextQuery (ItemHandler.cpp:1211).
func (s *session) handleItemTextQuery(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:710): drop when no player is logged in —
	// the reference never answers the query for a playerless session.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	// Truncation drops per WorldSession.cpp:427-432, never closes.
	rawItemGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
	if itemGUID == 0 {
		itemGUID = int64(rawItemGUID)
	}

	var text string
	var found bool
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(ii.text, '') FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&text)
		found = err == nil
	}

	buf := protocol.NewBuffer(len(text) + 16)
	if found {
		buf.WriteU8(0) // has text
		buf.WriteU64(rawItemGUID)
		buf.WriteCString(text)
	} else {
		buf.WriteU8(1) // no text
	}
	return s.write(uint16(protocol.OpcodeSMSG_ITEM_TEXT_QUERY_RESPONSE), buf.Bytes(), true) == nil
}

// handleItemRefundInfo processes CMSG_ITEM_REFUND_INFO (0x4B3).
// Reference: WorldSession::HandleItemRefundInfoRequest (ItemHandler.cpp:1169) and Player::SendRefundInfo (Player.cpp:26503).
func (s *session) handleItemRefundInfo(ctx context.Context, payload []byte) bool {
	r := protocol.NewReader(payload)
	rawItemGUID, err := r.ReadU64()
	if err != nil {
		// Truncated packet: C++ recvData >> guid throws ByteBufferException,
		// caught in WorldSession::Update ("Skipped packet") — the packet is
		// dropped and the connection stays open.
		return true
	}
	itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
	if itemGUID == 0 {
		itemGUID = int64(rawItemGUID)
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}

	var itemEntry, itemFlags, purchasePlayed int64
	// WorldSession::HandleItemRefundInfoRequest (ItemHandler.cpp:1169-1179)
	// resolves the item with Player::GetItemByGuid — the item must be in the
	// player's possession (inventory/bank/equipped); a bare refund row for an
	// item the player no longer holds gets no answer. Same
	// character_inventory JOIN as handleItemRefund.
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.flags, COALESCE(ii.playedTime, 0)
		FROM item_instance AS ii JOIN character_inventory AS ci ON ci.item = ii.guid AND ci.guid = ?
		WHERE ii.guid = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&itemEntry, &itemFlags, &purchasePlayed)
	if err != nil || itemEntry == 0 {
		return true
	}
	clearRefundState := func() {
		// Item::SetNotRefundable (Item.cpp:1113-1129): clears the refundable
		// flag (queued to the owner as a VALUES update) and deletes the
		// refund data keyed by item guid (DeleteRefundDataFromDB).
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), itemGUID)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ?", itemGUID)
		s.sendItemFlagsUpdate(ctx, uint64(itemGUID))
	}
	// Player::SendRefundInfo (Player.cpp:26503-26512): Item::UpdatePlayedTime
	// runs first and clears the refundable state when the 2h window is over
	// (Item.cpp:1143-1156) — the info request then goes silent. UpdatePlayedTime
	// is a no-op on a non-refundable item, so the flag check doubles as its
	// IsRefundable() gate. Go's playedTime is the purchase-time T0 seed (see
	// recordVendorRefund), so expiry is T0 + 2h < total played, the same shape
	// as soulboundTradeExpired.
	if uint32(itemFlags)&itemInstanceFlagRefundable == 0 {
		return true
	}
	if s.player != nil {
		s.updatePlayedTime(time.Now())
	}
	if s.player != nil && purchasePlayed+2*3600 < int64(s.player.TotalPlayedTime) {
		clearRefundState()
		return true
	}
	// Player::SendRefundInfo (Player.cpp:26513-26519): a refundable item whose
	// refund row belongs to someone else (requester != refundRecipient — C++
	// sets the recipient to the purchaser at buy time and never transfers it;
	// trade/mail/AH/guild moves clear the flag at transfer) gets
	// SetNotRefundable + silence.
	var paidMoney, paidExtendedCost int64
	var rowOwner uint64
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT paidMoney, paidExtendedCost, player_guid FROM item_refund_instance WHERE item_guid = ? LIMIT 1`, itemGUID).Scan(&paidMoney, &paidExtendedCost, &rowOwner)
	if err != nil || rowOwner != s.playerGUID {
		clearRefundState()
		return true
	}
	extendedCost := wotlk.ItemExtendedCostEntry{}
	if paidExtendedCost != 0 {
		if s.server.Data == nil {
			return true
		}
		var found bool
		extendedCost, found, err = s.server.Data.ItemExtendedCost(uint32(paidExtendedCost))
		if err != nil || !found {
			return true
		}
	}

	buf := protocol.NewBuffer(64)
	buf.WriteU64(rawItemGUID)
	buf.WriteU32(uint32(paidMoney))
	buf.WriteU32(extendedCost.HonorPoints)
	buf.WriteU32(extendedCost.ArenaPoints)
	for i := 0; i < len(extendedCost.ItemIDs); i++ {
		buf.WriteU32(extendedCost.ItemIDs[i])
		buf.WriteU32(extendedCost.ItemCounts[i])
	}
	buf.WriteU32(0)
	// Player::SendRefundInfo (Player.cpp:26539): the trailing field is
	// GetTotalPlayedTime() - item->GetPlayedTime(), which is exactly the
	// owner's total played time at purchase (both sides accumulate over the
	// same online intervals) — Go's seeded T0, not the old hardcoded 7200.
	buf.WriteU32(uint32(purchasePlayed))
	return s.write(uint16(protocol.OpcodeSMSG_ITEM_REFUND_INFO_RESPONSE), buf.Bytes(), true) == nil
}

// handleItemRefund processes CMSG_ITEM_REFUND (0x4B4).
// Reference: WorldSession::HandleItemRefund (ItemHandler.cpp:1186) and Player::RefundItem (Player.cpp:26574).
func (s *session) handleItemRefund(ctx context.Context, payload []byte) bool {
	r := protocol.NewReader(payload)
	rawItemGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
	if itemGUID == 0 {
		itemGUID = int64(rawItemGUID)
	}
	if !s.playerLoaded || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}

	// WorldSession::HandleItemRefund (ItemHandler.cpp:1186-1204): an item
	// currently being disenchanted is silently ignored, exactly like a
	// missing item.
	if loot := s.activeLoot; loot != nil && loot.TargetGUID == rawItemGUID {
		return true
	}

	var itemEntry, itemCount, itemFlags, purchasePlayed int64
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.count, ii.flags, COALESCE(ii.playedTime, 0) FROM item_instance AS ii
		JOIN character_inventory AS ci ON ci.item = ii.guid
		WHERE ii.guid = ? AND ci.guid = ? LIMIT 1`, itemGUID, s.playerGUID).Scan(&itemEntry, &itemCount, &itemFlags, &purchasePlayed)
	// Player::RefundItem (Player.cpp:26576-26580): a missing or non-refundable
	// item is a silent return — no SMSG_ITEM_REFUND_RESULT reaches the client.
	if err != nil || itemEntry == 0 {
		return true
	}
	clearRefundState := func() {
		// Item::SetNotRefundable (Item.cpp:1113-1129): clears the refundable
		// flag (queued to the owner as a VALUES update) and deletes the
		// refund data keyed by item guid (DeleteRefundDataFromDB).
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), itemGUID)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ?", itemGUID)
		s.sendItemFlagsUpdate(ctx, uint64(itemGUID))
	}
	if uint32(itemFlags)&itemInstanceFlagRefundable == 0 {
		return true
	}
	// Player::RefundItem (Player.cpp:26582-26590): the expired-window arm runs
	// BEFORE the recipient arm — an expired 2h window is NOT silent:
	// SetNotRefundable runs and the client gets SMSG_ITEM_REFUND_RESULT
	// error 10 (same code as the extended-cost space failure below). T0+2h
	// shape, like handleItemRefundInfo.
	s.updatePlayedTime(time.Now())
	if purchasePlayed+2*3600 < int64(s.player.TotalPlayedTime) {
		clearRefundState()
		buf := protocol.NewBuffer(64)
		buf.WriteU64(rawItemGUID)
		buf.WriteU32(10) // error
		return s.write(uint16(protocol.OpcodeSMSG_ITEM_REFUND_RESULT), buf.Bytes(), true) == nil
	}
	// Player::RefundItem (Player.cpp:26592-26598): refundRecipient mismatch
	// (row belongs to someone else) is SetNotRefundable + silence.
	var paidMoney, paidExtendedCost int64
	var rowOwner uint64
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT paidMoney, paidExtendedCost, player_guid FROM item_refund_instance WHERE item_guid = ? LIMIT 1`, itemGUID).Scan(&paidMoney, &paidExtendedCost, &rowOwner)
	if err != nil || rowOwner != s.playerGUID {
		clearRefundState()
		return true
	}
	extendedCost := wotlk.ItemExtendedCostEntry{}
	if paidExtendedCost != 0 {
		if s.server.Data == nil {
			return true
		}
		var found bool
		extendedCost, found, err = s.server.Data.ItemExtendedCost(uint32(paidExtendedCost))
		// Player.cpp:26599-26605: a missing extended-cost entry only logs and
		// returns — the client gets no result packet.
		if err != nil || !found {
			return true
		}
	}
	// Player.cpp:26607-26623: the extended-cost item space is feasibility-
	// checked for ALL requirements before anything is granted — a failure
	// answers SMSG_ITEM_REFUND_RESULT error 10 with zero side effects. The
	// old code granted items first, so a mid-loop failure left a partial
	// grant with no refund recorded.
	type refundGrant struct{ entry, count uint32 }
	var grants []refundGrant
	for i := 0; i < len(extendedCost.ItemIDs); i++ {
		if extendedCost.ItemIDs[i] == 0 || extendedCost.ItemCounts[i] == 0 {
			continue
		}
		if s.canStoreNewItem(ctx, s.playerGUID, extendedCost.ItemIDs[i], extendedCost.ItemCounts[i]) != equipErrOk {
			buf := protocol.NewBuffer(64)
			buf.WriteU64(rawItemGUID)
			buf.WriteU32(10) // error
			return s.write(uint16(protocol.OpcodeSMSG_ITEM_REFUND_RESULT), buf.Bytes(), true) == nil
		}
		grants = append(grants, refundGrant{entry: extendedCost.ItemIDs[i], count: extendedCost.ItemCounts[i]})
	}

	// Player.cpp:26625-26635: the success result is sent BEFORE the refund
	// data is cleared, the item destroyed and the costs granted back.
	buf := protocol.NewBuffer(64)
	buf.WriteU64(rawItemGUID)
	buf.WriteU32(0)
	buf.WriteU32(uint32(paidMoney))
	buf.WriteU32(extendedCost.HonorPoints)
	buf.WriteU32(extendedCost.ArenaPoints)
	for i := 0; i < len(extendedCost.ItemIDs); i++ {
		buf.WriteU32(extendedCost.ItemIDs[i])
		buf.WriteU32(extendedCost.ItemCounts[i])
	}
	if s.write(uint16(protocol.OpcodeSMSG_ITEM_REFUND_RESULT), buf.Bytes(), true) != nil {
		return false
	}

	// Player::RefundItem tail (Player.cpp:26639-26686): SetNotRefundable,
	// DestroyItem, then the extended-cost items (each with
	// SendNewItem(it, count, received=true, created=false, broadcast=true)),
	// money, honor and arena grants. The DestroyItem itself fires
	// ITEM_EVENT_ON_REMOVE (5) (Player.cpp:26655).
	s.fireItemRemoveHook(ctx, uint64(itemGUID))
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ? AND guid = ?", itemGUID, s.playerGUID)
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ? AND player_guid = ?", itemGUID, s.playerGUID)
	// Player::RemoveItem arm (Player.cpp:12660): the refunded-away item sheds
	// its ITEM_SPELLTRIGGER_ON_NO_DELAY_USE obtain auras.
	s.applyItemObtainSpells(ctx, uint32(itemEntry), 0, false)
	s.adjustQuestItemCount(ctx, uint32(itemEntry), uint32(itemCount), false)

	for _, g := range grants {
		res, storeErr := s.storeOrStackItem(ctx, s.playerGUID, g.entry, g.count)
		if storeErr != nil || res == nil {
			continue
		}
		slotForPush := pushResultSlot(res)
		// Player::RefundItem (Player.cpp:26668): SendNewItem(it, count,
		// received=true, created=false, broadcast=true) — chat defaults
		// true, and the broadcast leg sends the push to the whole group.
		s.writeNewItemPushResult(s.groupID, buildItemPushResult(s.playerGUID, res.ClientBag, slotForPush, g.entry, g.count, res.InventoryCount, res.IsStack, true, false, true))
	}

	s.modifyPlayerMoney(ctx, int32(uint32(paidMoney)))
	s.questMoneyChanged(ctx)
	s.player.TotalHonorPoints += extendedCost.HonorPoints
	// Player::RefundItem (Player.cpp:26682): the refunded arena points
	// come back through ModifyArenaPoints, capped at MaxArenaPoints.
	// The nonzero guard is C++'s: a zero-cost refund stays silent.
	if extendedCost.ArenaPoints != 0 {
		s.modifyArenaPoints(ctx, int32(extendedCost.ArenaPoints))
	}
	if s.player.TotalHonorPoints > 0 {
		s.addKnownCurrency(s.player, itemHonorPointsID)
	}
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ?, arenaPoints = ?, totalHonorPoints = ? WHERE guid = ?", s.player.Money, s.player.ArenaPoints, s.player.TotalHonorPoints, s.playerGUID)
	}
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true
}

const (
	equipErrOk              = 0
	equipErrCantEquipLevelI = 1
	// C++ EQUIP_ERR_CANT_EQUIP_SKILL (ItemDefines.h:28); the pre-existing
	equipErrCantEquipSkill                    = 2
	equipErrItemDoesntGoToSlot                = 3  // C++ EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT (ItemDefines.h:29); was 2 by a stale mislabel, which sent the CANT_EQUIP_SKILL client text on every slot error.
	equipErrNoEquipmentSlotAvailable          = 9  // C++ EQUIP_ERR_NO_EQUIPMENT_SLOT_AVAILABLE (ItemDefines.h:35): CanEquipItem with swap=false on an occupied slot.
	equipErrNoRequiredProficiency             = 8  // C++ EQUIP_ERR_NO_REQUIRED_PROFICIENCY (ItemDefines.h:34)
	equipErrYouCanNeverUseThatItem            = 10 // C++ EQUIP_ERR_YOU_CAN_NEVER_USE_THAT_ITEM (ItemDefines.h:36)
	equipErrDontOwnThatItem                   = 32 // C++ EQUIP_ERR_DONT_OWN_THAT_ITEM (ItemDefines.h:58)
	equipErrCantEquipReputation               = 64 // C++ EQUIP_ERR_CANT_EQUIP_REPUTATION (ItemDefines.h:90)
	equipErrBagFull                           = 4
	equipErrOnlyAmmoCanGoHere                 = 7  // C++ EQUIP_ERR_ONLY_AMMO_CAN_GO_HERE (ItemDefines.h:33)
	equipErrBagFull6                          = 62 // C++ EQUIP_ERR_BAG_FULL6 (ItemDefines.h:88)
	equipErrNonemptyBagOverOtherBag           = 5
	equipErrCantTradeEquipBags                = 6 // C++ EQUIP_ERR_CANT_TRADE_EQUIP_BAGS (ItemDefines.h:32)
	equipErrCantEquipWithTwohanded            = 13
	equipErrCantDualWield                     = 14
	equipErrCantCarryMoreOfThis               = 17
	equipErrItemDoesntGoIntoBag               = 15
	equipErrItemCantBeEquipped                = 20
	equipErrItemsCantBeSwapped                = 21
	equipErrSlotIsEmpty                       = 22
	equipErrItemNotFound                      = 23
	equipErrCantDropSoulbound                 = 24 // C++ EQUIP_ERR_CANT_DROP_SOULBOUND (ItemDefines.h:50)
	equipErrNotEnoughMoney                    = 29
	equipErrInventoryFull                     = 50 // C++ EQUIP_ERR_INVENTORY_FULL (ItemDefines.h:76)
	equipErrCanOnlyDoWithEmptyBags            = 31
	equipErrItemLocked                        = 36 // C++ EQUIP_ERR_ITEM_LOCKED (ItemDefines.h:62)
	equipErrYouAreDead                        = 38
	equipErrYouAreStunned                     = 37 // C++ EQUIP_ERR_YOU_ARE_STUNNED (ItemDefines.h:63): CanEquipItem not_loading arm.
	equipErrCanEquipOnly1Quiver               = 33 // C++ EQUIP_ERR_CAN_EQUIP_ONLY1_QUIVER (ItemDefines.h:59): CanEquipItem quiver arm.
	equipErrMustPurchaseThatBagSlot           = 34 // C++ EQUIP_ERR_MUST_PURCHASE_THAT_BAG_SLOT (ItemDefines.h:60): CanBankItem bank-bag slot arm.
	equipErrCanEquipOnly1AmmoPouch            = 42 // C++ EQUIP_ERR_CAN_EQUIP_ONLY1_AMMOPOUCH (ItemDefines.h:68): CanEquipItem quiver arm.
	equipErrCantDoRightNow                    = 39
	equipErrStackableCantBeWrapped            = 43
	equipErrEquippedCantBeWrapped             = 44
	equipErrWrappedCantBeWrapped              = 45
	equipErrBoundCantBeWrapped                = 46
	equipErrUniqueCantBeWrapped               = 47
	equipErrBagsCantBeWrapped                 = 48
	equipErrInvFull                           = 50
	equipErrBankFull                          = 51 // C++ EQUIP_ERR_BANK_FULL (ItemDefines.h:77)
	equipErrCouldntSplitItems                 = 27 // C++ EQUIP_ERR_COULDNT_SPLIT_ITEMS (ItemDefines.h:53)
	equipErrTriedToSplitMoreThanCount         = 26 // C++ EQUIP_ERR_TRIED_TO_SPLIT_MORE_THAN_COUNT (ItemDefines.h:52)
	equipErrItemCantStack                     = 19 // C++ EQUIP_ERR_ITEM_CANT_STACK (ItemDefines.h:45): Item::CanBeMergedPartlyWith different-entry arm.
	equipErrAlreadyLooted                     = 49 // C++ EQUIP_ERR_ALREADY_LOOTED (ItemDefines.h:75)
	equipErrTooMuchGold                       = 77
	equipErrCannotTradeThat                   = 79 // C++ EQUIP_ERR_CANNOT_TRADE_THAT (ItemDefines.h:104)
	equipErrItemMaxLimitCategoryCountExceeded = 84
	equipErrCantEquipRank                     = 63
	equipErrVendorMissingTurnins              = 68
	equipErrNotEnoughHonorPoints              = 69
	equipErrNotEnoughArenaPoints              = 70
	// equipErrNone is C++ EQUIP_ERR_NONE (59): Eluna::OnUse's tail
	// (ItemHooks.cpp) sends it raw in SMSG_INVENTORY_CHANGE_FAILURE when a
	// Lua handler blocks the cast, to un-stick the grayed item client-side.
	equipErrNone                = 59
	equipErrNotInCombat         = 60 // C++ EQUIP_ERR_NOT_IN_COMBAT (ItemDefines.h:86)
	equipErrNotDuringArenaMatch = 78 // C++ EQUIP_ERR_NOT_DURING_ARENA_MATCH (ItemDefines.h:103)
	// Socket-arm errors (ItemHandler.cpp:1053,1090 / Player.cpp:25331-25375):
	equipErrItemUniqueEquipable                  = 67 // C++ EQUIP_ERR_ITEM_UNIQUE_EQUIPABLE (ItemDefines.h:93)
	equipErrItemMaxCountEquippedSocketed         = 75 // C++ EQUIP_ERR_ITEM_MAX_COUNT_EQUIPPED_SOCKETED (ItemDefines.h:100)
	equipErrItemUniqueEquippableSocketed         = 76 // C++ EQUIP_ERR_ITEM_UNIQUE_EQUIPPABLE_SOCKETED (ItemDefines.h:101)
	equipErrItemMaxLimitCategoryEquippedExceeded = 89 // C++ EQUIP_ERR_ITEM_MAX_LIMIT_CATEGORY_EQUIPPED_EXCEEDED (ItemDefines.h:114)
)

// Socket colors (ItemTemplate.h:249-256).
const (
	socketColorMeta uint32 = 1
)

func (s *session) sendEquipError(errCode uint8, itemGUID uint64) {
	if s != nil && s.suppressEquipErrors {
		return
	}
	buf := protocol.NewBuffer(18)
	buf.WriteU8(errCode)
	if errCode != equipErrOk {
		buf.WriteU64(itemGUID)
		buf.WriteU64(0)
		buf.WriteU8(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_INVENTORY_CHANGE_FAILURE), buf.Bytes(), true)
}

// handleUseItem processes CMSG_USE_ITEM (0x0AB).
// Reference: WorldSession::HandleUseItemOpcode (SpellHandler.cpp:73).
// takeCastItemSpellCharges mirrors Spell::TakeCastItem (Spell.cpp:4711-4781):
// items whose template spells carry charges decrement the instance charges
// toward zero (abs(charges) - 1 per use); expendable items (negative template
// charges) are destroyed once the last charge is spent. Returns true when the
// item was destroyed. The TRIGGERED_IGNORE_CAST_ITEM gate is vacuous here —
// spendCastItemCharges runs only from finishSpellCast, which serves only
// player-initiated (TRIGGERED_NONE) casts.
func (s *session) takeCastItemSpellCharges(ctx context.Context, dbItemGUID, itemEntry, bagKey int64, slot uint8) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	var spellIDs, tplCharges [5]int64
	var stackable int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellid_1, spellid_2, spellid_3, spellid_4, spellid_5,
		spellcharges_1, spellcharges_2, spellcharges_3, spellcharges_4, spellcharges_5,
		stackable
		FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(
		&spellIDs[0], &spellIDs[1], &spellIDs[2], &spellIDs[3], &spellIDs[4],
		&tplCharges[0], &tplCharges[1], &tplCharges[2], &tplCharges[3], &tplCharges[4],
		&stackable); err != nil {
		return false
	}
	var defaults [5]int32
	for i := range defaults {
		defaults[i] = int32(tplCharges[i])
	}
	var rawCharges string
	if err := cdb.QueryRowContext(ctx, `SELECT COALESCE(charges, '') FROM item_instance WHERE guid = ? LIMIT 1`, dbItemGUID).Scan(&rawCharges); err != nil {
		return false
	}
	charges := parseItemSpellCharges(rawCharges, defaults)
	expendable := false
	withoutCharges := false
	chargeUsed := false
	for i := 0; i < 5; i++ {
		if spellIDs[i] <= 0 || tplCharges[i] == 0 {
			continue
		}
		if tplCharges[i] < 0 {
			expendable = true
		}
		c := int32(charges[i])
		if c != 0 {
			// abs(charges) less at 1 after use (Spell.cpp:4751)
			if c > 0 {
				c--
			} else {
				c++
			}
			// Spell.cpp:4752 — SetSpellCharges is gated on Stackable == 1:
			// instance charges on non-stackable items always read the
			// template defaults.
			if stackable == 1 {
				charges[i] = uint32(c)
			}
			chargeUsed = true
		}
		// all charges used (Spell.cpp:4760). The destroy arm does not share
		// the Stackable gate: an expendable non-stackable item is still
		// destroyed once the local count reaches 0.
		withoutCharges = (c == 0)
	}
	if chargeUsed {
		if stackable == 1 {
			var sb strings.Builder
			for i, charge := range charges {
				if i > 0 {
					sb.WriteByte(' ')
				}
				sb.WriteString(strconv.FormatInt(int64(int32(charge)), 10))
			}
			_, _ = cdb.ExecContext(ctx, `UPDATE item_instance SET charges = ? WHERE guid = ?`, sb.String(), dbItemGUID)
		}
		// Spell.cpp:4753 — SetState(ITEM_CHANGED, player) fires whenever a
		// charge was spent, even when no persistence happens.
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
	if expendable && withoutCharges {
		var count int64
		_ = cdb.QueryRowContext(ctx, `SELECT count FROM item_instance WHERE guid = ? LIMIT 1`, dbItemGUID).Scan(&count)
		if count > 1 {
			_, _ = cdb.ExecContext(ctx, `UPDATE item_instance SET count = count - 1 WHERE guid = ?`, dbItemGUID)
		} else {
			_, _ = cdb.ExecContext(ctx, `DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?`, s.playerGUID, bagKey, slot)
			_, _ = cdb.ExecContext(ctx, `DELETE FROM item_instance WHERE guid = ?`, dbItemGUID)
			// Player::RemoveItem arm (Player.cpp:12660): a fully spent cast
			// item sheds its ITEM_SPELLTRIGGER_ON_NO_DELAY_USE obtain auras.
			s.applyItemObtainSpells(ctx, uint32(itemEntry), 0, false)
			s.despawnItem(uint64(dbItemGUID))
		}
		s.adjustQuestItemCount(ctx, uint32(itemEntry), 1, false)
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
		return true
	}
	return false
}

// castItemIsSpellReagent mirrors the TakeReagents cast-item-as-reagent arm
// (Spell.cpp:5062-5081): when the cast item's own template entry is one of
// the spell's reagents, TakeReagents nulls m_CastItem, so the completion-time
// TakeCastItem never runs on it — the item is consumed as a reagent instead.
func castItemIsSpellReagent(spell wotlk.Spell, itemEntry uint32) bool {
	for _, r := range spell.Reagent {
		if r > 0 && uint32(r) == itemEntry {
			return true
		}
	}
	return false
}

// spendCastItemCharges is the completion-time Spell::TakeCastItem
// (Spell.cpp:4711-4781) for item casts, called from finishSpellCast: on the
// immediate branch it runs after _handle_finish_phase (Spell.cpp:3616-3619),
// on the delayed branch at delay start after SendSpellGo (Spell.cpp:3473-3479).
// The bag/slot are re-resolved from character_inventory at completion — C++
// operates on the live m_CastItem pointer, not the cast-start slot — and an
// item moved or gone since cast start spends nothing.
func (s *session) spendCastItemCharges(ctx context.Context, spell wotlk.Spell, castItemGUID uint64, castItemEntry uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if castItemGUID == 0 || castItemIsSpellReagent(spell, castItemEntry) {
		return
	}
	var bag, slot int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT bag, slot FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`, s.playerGUID, int64(castItemGUID)).Scan(&bag, &slot); err != nil {
		return
	}
	s.takeCastItemSpellCharges(ctx, int64(castItemGUID), int64(castItemEntry), bag, uint8(slot))
}

// resolveItemUseSpell mirrors Player::CastItemUseSpell's spell selection
// (Player.cpp:8232-8303): the packet's spellId is ignored — the cast spell
// comes from the item template. The special learning case runs first
// (Spells[0] == 483/55884): the spell itself is cast, carrying the taught
// spell (Spells[1]) as its SPELLVALUE_BASE_POINT0 override, returned
// alongside for the effect-0 base points. Otherwise the first template
// spell with SpellTrigger == ITEM_SPELLTRIGGER_ON_USE casts. When no
// template spell qualifies, the enchantment leg runs: the first of the 12
// enchantment slots whose SpellItemEnchantment entry carries an
// ITEM_ENCHANTMENT_TYPE_USE_SPELL effect casts its EffectArg. Corrupt rows
// (spell missing from the DBC) are skipped like C++'s continue arms.
// Returns 0 when nothing casts.
func (s *session) resolveItemUseSpell(ctx context.Context, itemEntry uint32, dbItemGUID int64) (uint32, *int32) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return 0, nil
	}
	var spellIDs, spellTriggers [5]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellid_1, spelltrigger_1, spellid_2, spelltrigger_2, spellid_3, spelltrigger_3, spellid_4, spelltrigger_4, spellid_5, spelltrigger_5 FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(
		&spellIDs[0], &spellTriggers[0], &spellIDs[1], &spellTriggers[1], &spellIDs[2], &spellTriggers[2],
		&spellIDs[3], &spellTriggers[3], &spellIDs[4], &spellTriggers[4]); err != nil {
		return 0, nil
	}
	// Special learning case (Player.cpp:8235-8250): the base-point value is
	// the raw spellid_2 row (SpellEffects.cpp:2406-2424 learns exactly it),
	// not spellid_2 - 1.
	if spellIDs[0] == 483 || spellIDs[0] == 55884 {
		bp := int32(spellIDs[1])
		return uint32(spellIDs[0]), &bp
	}
	spellKnown := func(id uint32) bool {
		_, found, err := s.server.Data.Spell(id)
		return err == nil && found
	}
	// Item spells cast at use (Player.cpp:8252-8276).
	for i := 0; i < 5; i++ {
		if spellIDs[i] > 0 && spellTriggers[i] == itemSpellTriggerOnUse && spellKnown(uint32(spellIDs[i])) {
			return uint32(spellIDs[i]), nil
		}
	}
	// Item enchantment spells cast at use (Player.cpp:8278-8302).
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, nil
	}
	var enchantments string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ? LIMIT 1`, dbItemGUID).Scan(&enchantments); err != nil {
		return 0, nil
	}
	fields := strings.Fields(enchantments)
	for slot := 0; slot < 12; slot++ {
		idx := slot * 3
		if idx >= len(fields) {
			break
		}
		enchantID, err := strconv.ParseUint(fields[idx], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		enchant, found, err := s.server.Data.SpellItemEnchantment(uint32(enchantID))
		if err != nil || !found {
			continue
		}
		for e := range enchant.Effects {
			if enchant.Effects[e] == itemEnchantTypeUseSpell && enchant.EffectArg[e] != 0 && spellKnown(enchant.EffectArg[e]) {
				return enchant.EffectArg[e], nil
			}
		}
	}
	return 0, nil
}

// weapon-switch GCD spell ids (Player::EquipItem, Player.cpp:12334): 6123
// for rogues, 6119 for everyone else. CLASS_ROGUE = 4 (SharedDefines.h).
const (
	weaponSwitchCooldownSpell      = uint32(6119)
	weaponSwitchCooldownSpellRogue = uint32(6123)
	invTypeRelic                   = uint32(28) // INVTYPE_RELIC (ItemTemplate.h:289)
	spellCooldownFlagIncludeGCD    = uint8(0x1) // SPELL_COOLDOWN_FLAG_INCLUDE_GCD (SpellHistory.h:40)
)

// applyWeaponSwitchGCD mirrors the weapon-switch leg of Player::EquipItem
// (Player.cpp:12332-12350): equipping a weapon (ITEM_CLASS_WEAPON) or a
// relic (INVTYPE_RELIC) while in combat and alive starts the class
// weapon-change GCD — spell 6123 for rogues, 6119 for everyone else —
// unless the weapon-change window is still open. C++ counts the window
// down in m_weaponChangeTimer (Player::Update); Go stores its expiry on
// the session. The GCD entry is keyed by StartRecoveryCategory exactly as
// SpellHistory::AddGlobalCooldown (SpellHistory.cpp:591-594), with the raw
// StartRecoveryTime (no haste scaling — C++ passes m_weaponChangeTimer
// verbatim), and the client gets SMSG_SPELL_COOLDOWN with
// SPELL_COOLDOWN_FLAG_INCLUDE_GCD and cooldown 0, as
// BuildCooldownPacket(data, INCLUDE_GCD, cooldownSpell, 0) sends it.
func (s *session) applyWeaponSwitchGCD(ctx context.Context, itemEntry uint32) {
	if s == nil || s.player == nil || itemEntry == 0 {
		return
	}
	if s.player.UnitFlags&unitFlagInCombat == 0 || s.player.Health == 0 {
		return
	}
	nowMs := time.Now().UnixMilli()
	if s.weaponChangeGCDUntil > nowMs {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return
	}
	var classID, invType int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Class, InventoryType FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&classID, &invType); err != nil {
		return
	}
	if uint32(classID) != itemClassWeapon && uint32(invType) != invTypeRelic {
		return
	}
	spellID := weaponSwitchCooldownSpell
	if s.player.Class == 4 {
		spellID = weaponSwitchCooldownSpellRogue
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		s.debug("weapon switch GCD spell missing from Spell.dbc", "account", s.accountName, "spell", spellID)
		return
	}
	duration := int64(spell.StartRecoveryTime)
	s.castMu.Lock()
	if s.gcdCooldowns == nil {
		s.gcdCooldowns = make(map[uint32]int64)
	}
	s.gcdCooldowns[spell.StartRecoveryCategory] = nowMs + duration
	s.castMu.Unlock()
	s.weaponChangeGCDUntil = nowMs + duration
	_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_COOLDOWN), buildSpellCooldownFlags(s.playerGUID, spellID, 0, spellCooldownFlagIncludeGCD), true)
}

// applyEquipCooldown mirrors Player::ApplyEquipCooldown (Player.cpp:23114):
// equipping an item starts a 30-second cooldown on each of its
// ITEM_SPELLTRIGGER_ON_USE template spells, with SMSG_ITEM_COOLDOWN (item
// GUID + spell id) to the client. ITEM_FLAG_NO_EQUIP_COOLDOWN (0x80,
// ItemTemplate.h:159) opts out, and a longer pre-existing cooldown is never
// replaced by the equip cooldown (the > 30s gate, Player.cpp:23146-23147).
// The ON_EQUIP arm's Aura::AddProcCooldown write is vacuous in Go: there is
// no spell_proc DB table, and the generated-default SpellProcEntry carries
// Cooldown 0 (SpellMgr.cpp:1816+), so the C++ call would arm nothing.
func (s *session) applyEquipCooldown(ctx context.Context, itemGUID int64, itemEntry uint32) {
	if s == nil || s.player == nil || itemGUID == 0 || itemEntry == 0 {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var flags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Flags FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&flags); err == nil && flags&int64(itemFlagNoEquipCooldown) != 0 {
		return
	}
	slots, ok := s.server.itemSpellSlots(ctx, itemEntry)
	if !ok {
		return
	}
	nowMs := time.Now().UnixMilli()
	for i := 0; i < maxItemProtoSpells && i < len(slots); i++ {
		if slots[i].ID <= 0 || slots[i].Trigger != uint32(itemSpellTriggerOnUse) {
			continue
		}
		spellID := uint32(slots[i].ID)
		// SpellHistory::GetRemainingCooldown (SpellHistory.cpp:494-516):
		// an existing per-spell entry decides alone (expired reads 0,
		// never falling through to the category arm); the category arm
		// runs only with no entry, and the last matching category row
		// decides. Same pattern as the LockSpellSchool arm in
		// interrupt.go.
		var remaining int64
		entryIdx := -1
		for j := range s.player.Cooldowns {
			if s.player.Cooldowns[j].Spell == spellID {
				entryIdx = j
				if s.player.Cooldowns[j].End > nowMs {
					remaining = s.player.Cooldowns[j].End - nowMs
				}
				break
			}
		}
		if entryIdx < 0 && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(spellID); err == nil && found && spell.Category != 0 {
				var lastCatEnd int64
				catFound := false
				for j := range s.player.Cooldowns {
					if cd := &s.player.Cooldowns[j]; cd.Category == spell.Category {
						lastCatEnd = cd.CategoryEnd
						catFound = true
					}
				}
				if catFound && lastCatEnd > nowMs {
					remaining = lastCatEnd - nowMs
				}
			}
		}
		// Don't replace longer cooldowns by equip cooldown (Player.cpp:23146).
		if remaining > 30*1000 {
			continue
		}
		s.replaceSpellCooldownEntry(spellCooldown{Spell: spellID, Item: itemEntry, End: nowMs + 30*1000})
		buf := protocol.NewBuffer(8 + 4)
		buf.WriteU64(uint64(itemGUID))
		buf.WriteU32(spellID)
		_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_COOLDOWN), buf.Bytes(), true)
	}
}

// applyItemObtainSpells mirrors Player::ApplyItemObtainSpells (Player.cpp:7858-7879).
// ITEM_SPELLTRIGGER_ON_NO_DELAY_USE (5) template spells fire when the item is
// obtained: apply=true casts each on the player as a triggered self-cast with
// the item as cast item (Player::CastSpell(this, spellId, item)), skipped when
// the aura is already present; apply=false is the Player::RemoveItem arm
// (Player.cpp:12660) — RemoveAurasDueToSpell for each such spell. Callers:
// CastAllObtainSpells at login (Player.cpp:4732), StoreNewItem
// (Player.cpp:12254, 12293) and RemoveItem (Player.cpp:12660).
func (s *session) applyItemObtainSpells(ctx context.Context, itemEntry uint32, castItemGUID uint64, apply bool) {
	if s == nil || s.player == nil || itemEntry == 0 {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	slots, ok := s.server.itemSpellSlots(ctx, itemEntry)
	if !ok {
		return
	}
	for i := 0; i < maxItemProtoSpells && i < len(slots); i++ {
		if slots[i].Trigger != uint32(itemSpellTriggerOnNoDelayUse) {
			continue
		}
		// Player.cpp:7871-7872: spellId <= 0 skips, so a negative template
		// id never reaches the cast; the uint32 conversion below would
		// wrap it into a bogus spell id.
		if slots[i].ID <= 0 {
			continue
		}
		spellID := uint32(slots[i].ID)
		if apply {
			if !s.hasAura(spellID) {
				s.castSpellDirectWithItem(ctx, spellID, s.playerGUID, castItemGUID)
			}
		} else {
			s.removeAura(spellID)
		}
	}
}

// castAllObtainSpells mirrors Player::CastAllObtainSpells (Player.cpp:7840-7856):
// the first loop is the backpack only (INVENTORY_SLOT_ITEM_START=23 to
// ITEM_END=39) and the second the contents of the equipped bags (19-22);
// equipment slots 0-18 and the bag items themselves are never recast, and
// bank slots (39-73) and bank bag contents never do either.
func (s *session) castAllObtainSpells(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.item, COALESCE(ii.itemEntry, 0)
		FROM character_inventory AS ci
		LEFT JOIN item_instance AS ii ON ii.guid = ci.item
		LEFT JOIN character_inventory AS cb ON cb.guid = ci.guid AND cb.item = ci.bag
		WHERE ci.guid = ? AND (
			(ci.bag = 0 AND ci.slot >= ? AND ci.slot < ?)
			OR (ci.bag != 0 AND cb.bag = 0 AND cb.slot >= 19 AND cb.slot < 23)
		)`, s.playerGUID, invSlotItemStart, invSlotItemEnd)
	if err != nil {
		return
	}
	var items [][2]int64
	for rows.Next() {
		var itemGUID, itemEntry int64
		if rows.Scan(&itemGUID, &itemEntry) == nil && itemGUID > 0 && itemEntry > 0 {
			items = append(items, [2]int64{itemGUID, itemEntry})
		}
	}
	_ = rows.Close()
	for _, item := range items {
		s.applyItemObtainSpells(ctx, uint32(item[1]), uint64(item[0]), true)
	}
}

// titanGripPenaltySpellID reads the SPELL_EFFECT_TITAN_GRIP (155) effect's
// MiscValue from a spell's DBC row — the penalty aura id C++ stores in
// m_titanGripPenaltySpellId (Player.cpp:13668) when the effect arm fires.
// Used on the 46917 unlearn path where the learned-spell scan can no
// longer see the removed spell (Player.cpp:3884-3887).
func (s *session) titanGripPenaltySpellID(spellID uint32) uint32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	for _, effect := range spell.Effects {
		if effect.Effect == spellEffectTitanGrip && effect.MiscValue > 0 {
			return uint32(effect.MiscValue)
		}
	}
	return 0
}

// checkTitanGripPenalty mirrors Player::CheckTitanGripPenalty (Player.cpp:13672-13686).
// m_canTitanGrip / m_titanGripPenaltySpellId are set by Spell::EffectTitanGrip
// (SpellEffects.cpp:5402) from the TITAN_GRIP effect's MiscValue on the learned
// talent; Go derives both the same way autoUnequipOffhandIfNeeded derives
// canTitanGrip (terrain.go:192-210). With the capability present, wielding a
// 2H weapon in one hand (Player::IsUsingTwoHandedWeaponInOneHand,
// Player.cpp:13688-13701) applies the penalty aura as a triggered self-cast
// (CastSpell((Unit*)nullptr, m_titanGripPenaltySpellId, true)); otherwise the
// aura is removed. Called from the EquipItem/UnequipItem weapon-slot arms
// (Player.cpp:12416, 12445, 12571).
func (s *session) checkTitanGripPenalty(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	var penaltySpellID uint32
	for _, learned := range s.player.Spells {
		if !learned.Active || learned.Disabled {
			continue
		}
		spell, found, err := s.server.Data.Spell(learned.ID)
		if err != nil || !found {
			continue
		}
		for _, effect := range spell.Effects {
			if effect.Effect == 155 && effect.MiscValue > 0 { // SPELL_EFFECT_TITAN_GRIP
				penaltySpellID = uint32(effect.MiscValue)
			}
		}
	}
	if penaltySpellID == 0 {
		return
	}
	if s.isUsingTwoHandedWeaponInOneHand(ctx) {
		if !s.hasAura(penaltySpellID) {
			s.castSpellDirectWithItem(ctx, penaltySpellID, s.playerGUID, 0)
		}
	} else {
		s.removeAura(penaltySpellID)
	}
}

// isUsingTwoHandedWeaponInOneHand mirrors Player::IsUsingTwoHandedWeaponInOneHand
// (Player.cpp:13688-13701): the offhand holds a 2H weapon, or the mainhand is a
// 2H weapon with any offhand equipped (the Titan's Grip one-hand case).
// INVTYPE_2HWEAPON = 17.
func (s *session) isUsingTwoHandedWeaponInOneHand(ctx context.Context) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	offhand, _, offInvType, _ := s.equippedItemInfo(ctx, equipSlotOffhand)
	if offhand == 0 {
		return false
	}
	if offInvType == 17 {
		return true
	}
	_, _, mainInvType, _ := s.equippedItemInfo(ctx, equipSlotMainhand)
	return mainInvType == 17
}

// applyItemEquipSpells mirrors Player::ApplyItemEquipSpell plus the spell half
// of Player::ApplyEquipSpell (Player.cpp:7960-8022): equipping an item casts
// each template spell with ITEM_SPELLTRIGGER_ON_EQUIP as a triggered cast
// with the item as cast item (CastSpellExtraArgs(Item*), SpellDefines.h:165);
// removing the item strips exactly those auras via RemoveAurasDueToItemSpell,
// walking ALL template spells rather than just the ON_EQUIP ones ("un-apply
// all spells, not only at-equipped", Player.cpp:8019). The apply leg's
// CheckShapeshift gate (Player.cpp:7993-7996) rides checkShapeshiftCast; the
// form_change re-evaluation arm (Player.cpp:7998-8004, UpdateEquipSpellsAt-
// FormChange) rides updateEquipSpellsAtFormChange, called from the
// shapeshift apply/remove legs. The entry-ID binding (GetSpellInfo lookup,
// Player.cpp:7977-7980) skips corrupt rows like the C++ continue arms.
func (s *session) applyItemEquipSpells(ctx context.Context, dbItemGUID int64, itemEntry uint32, apply bool) {
	if s == nil || s.player == nil || dbItemGUID == 0 || itemEntry == 0 {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return
	}
	var spellIDs, spellTriggers [5]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellid_1, spelltrigger_1, spellid_2, spelltrigger_2, spellid_3, spelltrigger_3, spellid_4, spelltrigger_4, spellid_5, spelltrigger_5 FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(
		&spellIDs[0], &spellTriggers[0], &spellIDs[1], &spellTriggers[1], &spellIDs[2], &spellTriggers[2],
		&spellIDs[3], &spellTriggers[3], &spellIDs[4], &spellTriggers[4]); err != nil {
		return
	}
	for i := 0; i < maxItemProtoSpells; i++ {
		if spellIDs[i] <= 0 {
			continue
		}
		// wrong triggering type (Player.cpp:7971-7972): only ON_EQUIP
		// spells cast on equip; the removal leg takes every template spell.
		if apply && spellTriggers[i] != itemSpellTriggerOnEquip {
			continue
		}
		spell, found, err := s.server.Data.Spell(uint32(spellIDs[i]))
		if err != nil || !found {
			continue
		}
		if apply {
			// Cannot be used in this stance/form (Player.cpp:7993-7996).
			if s.checkShapeshiftCast(spell) != 0 {
				continue
			}
			s.castSpellDirectWithItem(ctx, uint32(spellIDs[i]), s.playerGUID, uint64(dbItemGUID))
		} else {
			s.removeAurasDueToItemSpell(uint32(spellIDs[i]), uint64(dbItemGUID))
		}
	}
}

// applyLoginItemEquipSpells mirrors the equip-spell leg of Player::_ApplyAllItemMods
// (Player.cpp:8385-8401): at login, after the DB auras are loaded and before
// MSG_SET_DUNGEON_DIFFICULTY/SMSG_LOGIN_VERIFY_WORLD (HandlePlayerLogin order:
// LoadFromDB -> SendDungeonDifficulty -> LoginVerifyWorld, CharacterHandler.cpp),
// every equipped item re-applies its ON_EQUIP spells. The cast merges with the
// DB-loaded aura (Aura::TryRefreshStackOrCreate refresh arm), which is how login
// resets equip-aura durations to full. The IsBroken skip rides the
// MaxDurability/durability check; Unit::CanUseAttackType is vacuous at login (a
// freshly loaded player never carries UNIT_FLAG_DISARMED/UNIT_FLAG2_DISARM_*).
// Item sets (AddItemsSetItem) and enchantments (ApplyEnchantment) are separate
// _ApplyAllItemMods legs, not part of this unit.
func (s *session) applyLoginItemEquipSpells(ctx context.Context) {
	if s == nil || s.player == nil {
		return
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type equippedItem struct {
		guid, entry, durability int64
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx,
		`SELECT ii.guid, ii.itemEntry, COALESCE(ii.durability, 0)
		FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ? ORDER BY ci.slot`,
		s.playerGUID, int64(inventorySlotBagEnd))
	if err != nil {
		return
	}
	var items []equippedItem
	for rows.Next() {
		var it equippedItem
		if rows.Scan(&it.guid, &it.entry, &it.durability) != nil || it.guid == 0 || it.entry <= 0 {
			continue
		}
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		// _ApplyAllItemMods second-loop order (Player.cpp:8385-8401): the
		// item set leg runs before the equip-spell and enchantment legs and
		// is NOT skipped for broken items ("item set bonuses not dependent
		// from item broken state", Player.cpp:8391).
		s.addItemSetItem(ctx, uint32(it.entry))
		// Player.cpp:8392-8393: broken items shed their equip spells at login.
		if tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(it.entry)); ok && tmpl.MaxDurability > 0 && it.durability == 0 {
			continue
		}
		s.applyItemEquipSpells(ctx, it.guid, uint32(it.entry), true)
		s.applyEnchantEquipSpells(ctx, it.guid, uint32(it.entry), true)
	}
}

// removeAllItemMods mirrors Player::_RemoveAllItemMods (Player.cpp:8314-8356),
// the first leg of Player::_RemoveAllStatBonuses (StatSystem.cpp:974), called
// only from Player::InitStatsForLevel(true) — the `.reset stats` path. Loop
// one strips each equipped item's set bonus (regardless of broken state),
// then its equip spells and enchantment spells unless broken or disarmed;
// loop two strips the item-dependent auras. The _ApplyItemBonuses and
// _ApplyAmmoBonuses legs have no Go remove arms: item stats are derived on
// recompute (loadEquippedItemStats), so the strip/reapply pair in
// InitStatsForLevel re-derives them and nothing is removed here. Unwired:
// calling this without the matching _ApplyAllItemMods reapply would leave
// the player stripped, so it waits on the InitStatsForLevel port.
func (s *session) removeAllItemMods(ctx context.Context) {
	if s == nil || s.player == nil {
		return
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type equippedItem struct {
		guid, entry, slot, durability int64
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx,
		`SELECT ci.item, ii.itemEntry, ci.slot, COALESCE(ii.durability, 0)
		FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ? ORDER BY ci.slot`,
		s.playerGUID, int64(inventorySlotBagEnd))
	if err != nil {
		return
	}
	var items []equippedItem
	for rows.Next() {
		var it equippedItem
		if rows.Scan(&it.guid, &it.entry, &it.slot, &it.durability) != nil || it.guid == 0 || it.entry <= 0 {
			continue
		}
		items = append(items, it)
	}
	rows.Close()
	attackTypeBySlot := func(slot int64) (protocol.WeaponAttackType, bool) {
		switch uint8(slot) {
		case equipSlotMainhand:
			return protocol.BaseAttack, true
		case equipSlotOffhand:
			return protocol.OffAttack, true
		case equipSlotRanged:
			return protocol.RangedAttack, true
		default:
			return protocol.BaseAttack, false
		}
	}
	usable := func(it equippedItem) bool {
		if tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(it.entry)); ok && tmpl.MaxDurability > 0 && it.durability == 0 {
			return false
		}
		if attType, isWeapon := attackTypeBySlot(it.slot); isWeapon && !s.canUseAttackType(attType) {
			return false
		}
		return true
	}
	// Loop one (Player.cpp:8318-8336): set bonuses ignore the broken
	// state; equip spells and enchantments shed only on usable items.
	for _, it := range items {
		if _, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(it.entry)); !ok {
			continue
		}
		s.removeItemSetItem(ctx, uint32(it.entry))
		if !usable(it) {
			continue
		}
		s.applyItemEquipSpells(ctx, it.guid, uint32(it.entry), false)
		s.applyEnchantEquipSpells(ctx, it.guid, uint32(it.entry), false)
	}
	// Loop two (Player.cpp:8338-8354): dependent auras shed on usable
	// items; the item-bonus and ammo legs are recompute-derived (see header).
	for _, it := range items {
		if !usable(it) {
			continue
		}
		if _, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(it.entry)); !ok {
			continue
		}
		s.removeItemDependentAuras(ctx, uint64(it.guid))
	}
}

// updateItemEquipSpellsOnMove mirrors the _ApplyItemMods(true/false) pair
// Player::SwapItem/StoreItem run around equipment transitions
// (Player::_ApplyItemMods, Player.cpp:12419): an item leaving an equipment
// slot (bag 0, slot < 19) sheds its equip spells, an item entering one gains
// them. Called after the coordinate swap commits so the remove leg cannot
// see a stale position.
func (s *session) updateItemEquipSpellsOnMove(ctx context.Context, itemGUID, fromBag, fromSlot, toBag, toSlot int64) {
	if s == nil || itemGUID == 0 || (fromBag == toBag && fromSlot == toSlot) {
		return
	}
	wasEquipped := fromBag == 0 && fromSlot < int64(equipSlotEnd)
	isEquipped := toBag == 0 && toSlot < int64(equipSlotEnd)
	if !wasEquipped && !isEquipped {
		return
	}
	var itemEntry int64
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&itemEntry)
	if itemEntry <= 0 {
		return
	}
	// C++ SwapItem/StoreItem order: the old position's mods leave before the
	// new position's apply (Player::_ApplyItemMods, Player.cpp:7446: equip
	// spell, item-dependent auras, enchantment legs in that order).
	if wasEquipped {
		// Player::RemoveItem order (Player.cpp:12520-12528): the item set
		// leg leaves before _ApplyItemMods(false).
		s.removeItemSetItem(ctx, uint32(itemEntry))
		s.applyItemEquipSpells(ctx, itemGUID, uint32(itemEntry), false)
		s.removeItemDependentAuras(ctx, uint64(itemGUID))
		s.applyEnchantEquipSpells(ctx, itemGUID, uint32(itemEntry), false)
	}
	if isEquipped {
		// Player::EquipItem order (Player.cpp:12328-12336): the item set
		// leg applies before _ApplyItemMods(true).
		s.addItemSetItem(ctx, uint32(itemEntry))
		s.applyItemEquipSpells(ctx, itemGUID, uint32(itemEntry), true)
		s.applyItemDependentAuras(ctx)
		s.applyEnchantEquipSpells(ctx, itemGUID, uint32(itemEntry), true)
		// Player::EquipItem order (Player.cpp:12362): the 30-second
		// ON_USE-spell cooldown lands after the item-mod apply legs.
		s.applyEquipCooldown(ctx, itemGUID, uint32(itemEntry))
		// Player::EquipItem order (Player.cpp:12332-12350): the
		// weapon-switch GCD arms on weapon/relic equips in combat.
		s.applyWeaponSwitchGCD(ctx, uint32(itemEntry))
		// Player::FindEquipSlot INVTYPE_2HWEAPON arm (Player.cpp:9756-9776):
		// a 2h weapon entering the mainhand cannot coexist with an offhand
		// weapon unless Titan's Grip allows it.
		if toBag == 0 && toSlot == int64(equipSlotMainhand) {
			s.unequipOffhandForTwoHandedWeapon(ctx, uint32(itemEntry))
		}
	}
	// Player::EquipItem/UnequipItem (Player.cpp:12416, 12445, 12571):
	// mainhand/offhand slot changes re-evaluate the Titan's Grip penalty aura.
	if (fromBag == 0 && (fromSlot == int64(equipSlotMainhand) || fromSlot == int64(equipSlotOffhand))) ||
		(toBag == 0 && (toSlot == int64(equipSlotMainhand) || toSlot == int64(equipSlotOffhand))) {
		s.checkTitanGripPenalty(ctx)
	}
}

// unequipOffhandForTwoHandedWeapon mirrors the INVTYPE_2HWEAPON arm of
// Player::FindEquipSlot (Player.cpp:9756-9776): a polearm or staff 2h always
// forces the offhand out (AutoUnequipOffhandIfNeed(true)); any other 2h runs
// the standard force=false check, which early-returns for Titan's Grip.
func (s *session) unequipOffhandForTwoHandedWeapon(ctx context.Context, itemEntry uint32) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var invType, subClass int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(InventoryType, 0), COALESCE(subclass, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&invType, &subClass); err != nil {
		return
	}
	if invType != invType2HWeapon {
		return
	}
	force := subClass == itemSubclassWeaponPolearm || subClass == itemSubclassWeaponStaff
	s.autoUnequipOffhandIfNeededForced(ctx, force)
}

// itemSetEffect mirrors ItemSetEffect (Item.h:33-38): one item set tracked on
// the player — its set id, how many of its items are equipped, and the set
// bonus spells currently applied (MAX_ITEM_SET_SPELLS = 8).
type itemSetEffect struct {
	setID     uint32
	itemCount uint32
	spells    [8]uint32
}

const (
	// ItemSet.dbc field offsets (DBCStructure.h:987-990).
	itemSetDBCSpellFirst        = 35 // SetSpellID[0]
	itemSetDBCThresholdFirst    = 43 // SetThreshold[0]
	itemSetDBCRequiredSkill     = 51
	itemSetDBCRequiredSkillRank = 52
)

// itemSetIDForEntry reads the itemset column for an item_template entry.
func (s *session) itemSetIDForEntry(ctx context.Context, itemEntry uint32) uint32 {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || itemEntry == 0 {
		return 0
	}
	var itemSet int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT itemset FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&itemSet); err != nil || itemSet <= 0 {
		return 0
	}
	return uint32(itemSet)
}

// addItemSetItem mirrors AddItemsSetItem (Item.cpp:41-118): equipping an item
// belonging to an item set bumps that set's equipped count and casts each
// newly-reached threshold's set bonus spell as a triggered self-cast with no
// cast item (Player::ApplyEquipSpell's itemset arm, Player.cpp:7988-8009 —
// the CheckShapeshift gate, then CastSpell with CastSpellExtraArgs(Item*)
// carrying nullptr, SpellDefines.h:165). Set bonuses apply even for broken
// items ("item set bonuses not dependent from item broken state",
// Player.cpp:8391), so callers must not gate this on durability. A spell the
// form gate rejects is still recorded — only its cast is deferred to form
// change (Item.cpp:105). The form-change re-evaluation arm
// (Player::UpdateEquipSpellsAtFormChange's itemset leg, Player.cpp:8024-8043)
// has no Go hook and is documented.
func (s *session) addItemSetItem(ctx context.Context, itemEntry uint32) {
	if s == nil || s.player == nil || itemEntry == 0 {
		return
	}
	setID := s.itemSetIDForEntry(ctx, itemEntry)
	if setID == 0 {
		return
	}
	if s.server == nil || s.server.Data == nil {
		return
	}
	file, err := s.server.Data.File("ItemSet")
	if err != nil || file == nil {
		return
	}
	rec, ok := file.Find(setID)
	if !ok {
		s.debug("item set not found", "set", setID, "item", itemEntry)
		return
	}
	// Item.cpp:56-57: a set whose skill requirement the player does not meet
	// is skipped (GetSkillValue carries the temp bonus, Player.cpp:6240).
	if requiredSkill, _ := rec.Uint32(itemSetDBCRequiredSkill); requiredSkill != 0 {
		requiredRank, _ := rec.Uint32(itemSetDBCRequiredSkillRank)
		if s.playerSkillTotalValue(requiredSkill) < int32(requiredRank) {
			return
		}
	}
	if s.itemSetEff == nil {
		s.itemSetEff = make(map[uint32]*itemSetEffect)
	}
	eff, ok := s.itemSetEff[setID]
	if !ok {
		eff = &itemSetEffect{setID: setID}
		s.itemSetEff[setID] = eff
	}
	eff.itemCount++
	for x := 0; x < len(eff.spells); x++ {
		spellID, _ := rec.Uint32(itemSetDBCSpellFirst + x)
		if spellID == 0 {
			continue
		}
		threshold, _ := rec.Uint32(itemSetDBCThresholdFirst + x)
		// Item.cpp:78-79: "not enough for spell".
		if threshold > eff.itemCount {
			continue
		}
		present := false
		for _, have := range eff.spells {
			if have == spellID {
				present = true
				break
			}
		}
		if present {
			continue
		}
		for y := 0; y < len(eff.spells); y++ {
			if eff.spells[y] != 0 {
				continue
			}
			spell, found, spellErr := s.server.Data.Spell(spellID)
			if spellErr != nil || !found {
				// Item.cpp:100-104: unknown set spell logs and stops the
				// free-slot scan; the threshold loop continues.
				s.debug("item set unknown spell", "set", setID, "spell", spellID)
				break
			}
			// ApplyEquipSpell's apply arm (Player.cpp:7991-8009): the
			// shapeshift gate only suppresses the cast, not the recording.
			if s.checkShapeshiftCast(spell) == 0 {
				s.castSpellDirectWithItem(ctx, spellID, s.playerGUID, 0)
			}
			eff.spells[y] = spellID
			break
		}
	}
}

// removeItemSetItem mirrors RemoveItemsSetItem (Item.cpp:120-176):
// unequipping a set item drops the count and strips each set bonus spell
// whose threshold is no longer met via RemoveAurasDueToSpell (the itemset
// arm of Player::ApplyEquipSpell, Player.cpp:8018-8021). A missing effect
// entry (the skill gate refused the apply) removes nothing (Item.cpp:156).
func (s *session) removeItemSetItem(ctx context.Context, itemEntry uint32) {
	if s == nil || s.player == nil || itemEntry == 0 {
		return
	}
	setID := s.itemSetIDForEntry(ctx, itemEntry)
	if setID == 0 {
		return
	}
	if s.server == nil || s.server.Data == nil {
		return
	}
	file, err := s.server.Data.File("ItemSet")
	if err != nil || file == nil {
		return
	}
	rec, ok := file.Find(setID)
	if !ok {
		s.debug("item set not found", "set", setID, "item", itemEntry)
		return
	}
	eff := s.itemSetEff[setID]
	if eff == nil {
		return
	}
	eff.itemCount--
	for x := 0; x < len(eff.spells); x++ {
		spellID, _ := rec.Uint32(itemSetDBCSpellFirst + x)
		if spellID == 0 {
			continue
		}
		threshold, _ := rec.Uint32(itemSetDBCThresholdFirst + x)
		// Item.cpp:136-137: "enough for spell".
		if threshold <= eff.itemCount {
			continue
		}
		for z := 0; z < len(eff.spells); z++ {
			if eff.spells[z] == spellID {
				s.removeAura(spellID)
				eff.spells[z] = 0
				break
			}
		}
	}
	// Item.cpp:169-174: all set items removed — drop the effect.
	if eff.itemCount == 0 {
		delete(s.itemSetEff, setID)
	}
}

// equippedItemRef is one equipped item for requirement scans.
type equippedItemRef struct {
	slot  uint8
	guid  uint64
	entry uint32
}

// loadUseableEquippedItems mirrors GetUseableItemByPos (Player.cpp:10045-10050)
// over the equipped range: bag 0, slot < 19. Broken items are skipped as a
// Go carve-out: C++ strips a broken item's mods at break time
// (DurabilityPointsLoss, Player.cpp:4979-4980) and neither
// GetUseableItemByPos nor Item::IsFitToSpellRequirements (Item.cpp:799-832)
// carries a broken gate, so the skip stands in for the missing break-time
// strip. The CanUseAttackType gate of GetUseableItemByPos rides the
// callers, not this loader — Lava Lash's off-hand lookup uses plain
// GetItemByPos (spell_shaman.cpp:1486) and must see disarmed weapons.
func (s *session) loadUseableEquippedItems(ctx context.Context) []equippedItemRef {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx,
		`SELECT ci.slot, ci.item, ii.itemEntry, COALESCE(ii.durability, 0)
		FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < 19`, s.playerGUID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var items []equippedItemRef
	for rows.Next() {
		var slot, guid, entry, durability int64
		if rows.Scan(&slot, &guid, &entry, &durability) != nil || guid == 0 || entry <= 0 || slot < 0 || slot >= 19 {
			continue
		}
		if tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(entry)); ok && tmpl.MaxDurability > 0 && durability == 0 {
			continue
		}
		items = append(items, equippedItemRef{slot: uint8(slot), guid: uint64(guid), entry: uint32(entry)})
	}
	return items
}

// hasItemFitToSpellRequirements mirrors Player::HasItemFitToSpellRequirements
// (Player.cpp:23916-23969): whether some useable equipped item other than
// ignoreItemGUID satisfies the spell's equipped-item requirements via
// Item::IsFitToSpellRequirements. The weapon scan covers mainhand..ranged
// (Player.cpp:23927-23932); the armor scan covers the offhand shield slot,
// then head..mainhand, then ranged (Player.cpp:23934-23963); tabards carry no
// dependent spells (Player.cpp:23956). The Shield-Wall special case
// (Player.cpp:23947-23953) — a non-passive spell with aura effects stays even
// without the required item — rides the passive check on the spell.
func (s *session) hasItemFitToSpellRequirements(ctx context.Context, spell wotlk.Spell, ignoreItemGUID uint64) bool {
	if spell.EquippedItemClass < 0 {
		return true
	}
	items := s.loadUseableEquippedItems(ctx)
	fitsSlot := func(slot uint8) bool {
		// GetUseableItemByPos (Player.cpp:10045-10050) returns null when
		// the slot's attack type cannot be used (Unit::CanUseAttackType,
		// Unit.cpp:2462-2476); non-weapon slots map to MAX_ATTACK and
		// always pass (Player::GetAttackBySlot, Player.cpp:10130-10139).
		if s.player != nil {
			switch slot {
			case equipSlotMainhand:
				if s.player.UnitFlags&unitFlagDisarmed != 0 {
					return false
				}
			case equipSlotOffhand:
				if s.player.UnitFlags2&unitFlag2DisarmOffhand != 0 {
					return false
				}
			case equipSlotRanged:
				if s.player.UnitFlags2&unitFlag2DisarmRanged != 0 {
					return false
				}
			}
		}
		for _, it := range items {
			if it.slot != slot || it.guid == ignoreItemGUID {
				continue
			}
			info, ok := s.getItemTemplateClassInfo(ctx, it.entry)
			if !ok {
				continue
			}
			if isItemFitToSpell(spell, info.Class, info.SubClass, info.InvType) {
				return true
			}
		}
		return false
	}
	switch spell.EquippedItemClass {
	case itemClassWeapon:
		for slot := equipSlotMainhand; slot < equipSlotTabard; slot++ {
			if fitsSlot(slot) {
				return true
			}
		}
	case itemClassArmor:
		if spell.EquippedItemSubClass&(1<<itemSubclassArmorBuckler|1<<itemSubclassArmorShield) != 0 {
			if fitsSlot(equipSlotOffhand) {
				return true
			}
			if spell.Attributes&spellAttributePassive == 0 {
				for _, eff := range spell.Effects {
					if eff.Effect == 6 || eff.Aura != 0 {
						return true
					}
				}
			}
		}
		for slot := uint8(0); slot < equipSlotMainhand; slot++ {
			if fitsSlot(slot) {
				return true
			}
		}
		if fitsSlot(equipSlotRanged) {
			return true
		}
	default:
		return false
	}
	return false
}

// applyItemDependentAuras mirrors the apply leg of
// Player::ApplyItemDependentAuras (Player.cpp:7923-7942): every known active
// non-disabled passive spell that carries an equipped-item requirement
// (EquippedItemClass >= 0) and is not already an aura gains it when some
// equipped item meets the spell's requirements. The aura is added directly
// (C++ AddAura(spellId, this) — "no SMSG_SPELL_GO in sniff found"): a
// triggered self-cast with the player as caster and no cast packets, per the
// direct-cast convention. The C++ apply path ignores the item argument and
// scans the whole spell map, so one call covers every equipment change.
func (s *session) applyItemDependentAuras(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx,
		`SELECT spell FROM character_spell WHERE guid = ? AND active <> 0 AND disabled = 0`, s.playerGUID)
	if err != nil {
		return
	}
	var spellIDs []uint32
	for rows.Next() {
		var spellID uint32
		if rows.Scan(&spellID) == nil && spellID != 0 {
			spellIDs = append(spellIDs, spellID)
		}
	}
	_ = rows.Close()
	for _, spellID := range spellIDs {
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if spell.Attributes&spellAttributePassive == 0 || spell.EquippedItemClass < 0 {
			continue
		}
		if s.hasAura(spellID) {
			continue
		}
		if !s.hasItemFitToSpellRequirements(ctx, spell, 0) {
			continue
		}
		s.castSpellDirectWithOverrides(ctx, spellID, s.playerGUID, false, nil, 0, nil, 0)
	}
}

// removeItemDependentAuras mirrors Player::RemoveItemDependentAurasAndCasts
// (Player.cpp:23989-24021): every self-cast aura whose spell no longer meets
// the equipped-item requirements once removedItemGUID is ignored is stripped.
// Item-cast auras ride the equip-spell removal legs, not this one: Go's
// item-cast convention records the item GUID on the aura, so the C++
// GetCasterGUID() == GetGUID() gate maps to the plain player-GUID check.
// Cross-target owned auras (caster = player, target = someone else) have no
// Go model — Go tracks auras on the target's session — so only the player's
// own auras are scanned. The current-cast arm (Player.cpp:24014-24018) stops
// the active cast/channel when its spell no longer fits; Go has no
// SPELL_STATE_DELAYED distinct from the active cast window, so the delayed
// carve-out is vacuous.
func (s *session) removeItemDependentAuras(ctx context.Context, removedItemGUID uint64) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	fits := func(spell wotlk.Spell) bool {
		return s.hasItemFitToSpellRequirements(ctx, spell, removedItemGUID)
	}
	s.castMu.Lock()
	var strip []uint32
	for spellID, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.CasterGUID != s.playerGUID {
			continue
		}
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found || spell.EquippedItemClass < 0 {
			continue
		}
		if !fits(spell) {
			strip = append(strip, spellID)
		}
	}
	var castSpellIDs []uint32
	var channelSpell wotlk.Spell
	hasChannel := false
	repeatID := s.autoRepeatSpell
	if s.activeCast != nil {
		castSpellIDs = append(castSpellIDs, s.activeCast.SpellID)
	}
	if s.activeChannel != nil && !s.activeChannel.Stopped {
		channelSpell, hasChannel = s.activeChannel.Spell, true
	}
	s.castMu.Unlock()
	for _, spellID := range strip {
		s.removeAura(spellID)
	}
	stop := false
	for _, id := range castSpellIDs {
		if spell, found, err := s.server.Data.Spell(id); err == nil && found &&
			spell.EquippedItemClass >= 0 && !fits(spell) {
			stop = true
		}
	}
	castStop := stop
	channelStop := hasChannel && channelSpell.EquippedItemClass >= 0 && !fits(channelSpell)
	// Player.cpp:24014-24020 — the currently-cast spells are interrupted per
	// slot via Unit::InterruptSpell (INTERRUPTED + CAST_FAILED broadcast
	// through Spell::cancel), not the silent stopSpellLifecycle teardown
	// the logout path uses. The SPELL_STATE_DELAYED carve-out is vacuous in
	// Go's model (no delayed-vs-active distinction), and the IsInterruptable
	// gate rides the interrupt calls themselves.
	if castStop {
		s.interruptCurrentCast()
	}
	if channelStop {
		s.interruptCurrentChannel()
	}
	// Player.cpp:24014-24018 covers all CURRENT_MAX_SPELL slots; the
	// autorepeat slot (CURRENT_AUTOREPEAT_SPELL) is a live spell like
	// the cast/channel ones — a wand's Shoot requires the wand
	// equipped, so unequipping it must stop the repeat, with the
	// cancel broadcast the other clear sites send.
	if repeatID != 0 {
		if spell, found, err := s.server.Data.Spell(repeatID); err == nil && found &&
			spell.EquippedItemClass >= 0 && !fits(spell) {
			s.autoRepeatSpell = 0
			s.autoRepeatTarget = 0
			s.sendAutoRepeatCancel(s.playerGUID)
		}
	}
}

// applyEnchantEquipSpells mirrors the ITEM_ENCHANTMENT_TYPE_EQUIP_SPELL arm of
// Player::ApplyEnchantment (Player.cpp:13953-14000): for each of the 12
// enchantment slots, an EQUIP_SPELL effect casts its EffectArg as a triggered
// aura with the item as cast item (CastSpellExtraArgs(Item*),
// SpellDefines.h:165: TRIGGERED_FULL_MASK + CastItem), or sheds exactly those
// auras via RemoveAurasDueToItemSpell on unequip. The ConditionID/MinLevel/
// RequiredSkill gates, the prismatic-socket skill gate (Player.cpp:13935-13944)
// and the broken-item gate (Player.cpp:13946) mirror the C++ ApplyEnchantment
// pre-arms; Go skips ConditionID-carrying enchants outright like the existing
// stat arm (no EnchantmentFitsRequirements evaluator). Random-suffix items
// carry the AllocationPct*SuffixFactor/10000 basepoints on every effect
// (Player.cpp:13962-13978).
func (s *session) applyEnchantEquipSpells(ctx context.Context, dbItemGUID int64, itemEntry uint32, apply bool) {
	if s == nil || s.player == nil || dbItemGUID == 0 || itemEntry == 0 {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	var enchantments string
	var randomPropertyID, durability int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(enchantments, ''), COALESCE(randomPropertyId, 0), COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`,
		dbItemGUID).Scan(&enchantments, &randomPropertyID, &durability); err != nil {
		return
	}
	var itemLevel, quality, invType, maxDurability, randomSuffix int64
	var sockColors [3]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx,
		`SELECT ItemLevel, Quality, InventoryType, MaxDurability, RandomSuffix, SocketColor_1, SocketColor_2, SocketColor_3 FROM item_template WHERE entry = ? LIMIT 1`,
		itemEntry).Scan(&itemLevel, &quality, &invType, &maxDurability, &randomSuffix,
		&sockColors[0], &sockColors[1], &sockColors[2]); err != nil {
		return
	}
	if maxDurability > 0 && durability == 0 {
		return
	}
	fields := strings.Fields(enchantments)
	var prismatic wotlk.SpellItemEnchantmentEntry
	prismaticFound := false
	if len(fields) > 18 {
		if prismaticID, err := strconv.ParseUint(fields[18], 10, 32); err == nil && prismaticID != 0 {
			prismatic, prismaticFound, _ = s.server.Data.SpellItemEnchantment(uint32(prismaticID))
		}
	}
	suffixBasePoints := func(enchantID uint32) int32 {
		if randomPropertyID >= 0 {
			return 0
		}
		suffix, found, err := s.server.Data.ItemRandomSuffix(uint32(-randomPropertyID))
		if err != nil || !found {
			return 0
		}
		factor := ResolveItemSuffixFactor(s.server.Data, uint32(itemLevel), uint32(quality), uint32(invType), uint32(randomSuffix))
		if factor == 0 {
			return 0
		}
		for k, ench := range suffix.Enchantment {
			if ench == enchantID {
				return int32(suffix.AllocationPct[k] * factor / 10000)
			}
		}
		return 0
	}
	for slot := 0; slot < 12; slot++ {
		idx := slot * 3
		if idx >= len(fields) {
			break
		}
		enchantID, err := strconv.ParseUint(fields[idx], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		enchant, found, err := s.server.Data.SpellItemEnchantment(uint32(enchantID))
		if err != nil || !found {
			continue
		}
		if enchant.ConditionID != 0 || uint32(s.player.Level) < enchant.MinLevel ||
			(enchant.RequiredSkillID > 0 &&
				s.playerSkillTotalValue(enchant.RequiredSkillID) < int32(enchant.RequiredSkillRank)) {
			continue
		}
		if slot >= 2 && slot <= 4 && sockColors[slot-2] == 0 {
			if !prismaticFound || (prismatic.RequiredSkillID > 0 &&
				s.playerSkillTotalValue(prismatic.RequiredSkillID) < int32(prismatic.RequiredSkillRank)) {
				continue
			}
		}
		for i, effect := range enchant.Effects {
			if effect != itemEnchantmentTypeEquipSpell || enchant.EffectArg[i] == 0 {
				continue
			}
			spellID := enchant.EffectArg[i]
			if _, found, err := s.server.Data.Spell(spellID); err != nil || !found {
				continue
			}
			if apply {
				var basePoints map[int]int32
				if bp := suffixBasePoints(uint32(enchantID)); bp != 0 {
					basePoints = map[int]int32{0: bp, 1: bp, 2: bp}
				}
				s.castSpellDirectWithOverrides(ctx, spellID, s.playerGUID, false, basePoints, uint64(dbItemGUID), nil, 0)
			} else {
				s.removeAurasDueToItemSpell(spellID, uint64(dbItemGUID))
			}
		}
	}
}

// cast-item-as-reagent block (Spell.cpp:5066-5076): the reagent count grows
// by one when the cast item is expendable (negative template SpellCharges
// on some spell slot) and this use spends its last charge (abs(charges) <
// 2) — the cast item is used up and does not count as a reagent.
func (s *session) castItemReagentTakesExtra(ctx context.Context, dbItemGUID uint64, itemEntry uint32) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var tplCharges [5]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellcharges_1, spellcharges_2, spellcharges_3, spellcharges_4, spellcharges_5
		FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(
		&tplCharges[0], &tplCharges[1], &tplCharges[2], &tplCharges[3], &tplCharges[4]); err != nil {
		return false
	}
	var defaults [5]int32
	for i := range defaults {
		defaults[i] = int32(tplCharges[i])
	}
	var rawCharges string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(charges, '') FROM item_instance WHERE guid = ? LIMIT 1`, dbItemGUID).Scan(&rawCharges); err != nil {
		return false
	}
	charges := parseItemSpellCharges(rawCharges, defaults)
	for i := range tplCharges {
		if tplCharges[i] >= 0 {
			continue
		}
		c := int32(charges[i])
		if c < 0 {
			c = -c
		}
		if c < 2 {
			return true
		}
	}
	return false
}

// checkCastItemCharges mirrors the cast-item charge arm of Spell::CheckItems
// (Spell.cpp:6690-6696): any template spell slot carrying charges
// (SpellCharges != 0) whose instance charges read 0 means the item is spent.
// Returns false when the cast must be rejected. The HasItemCount and
// null-proto arms have no bridge here: the item was resolved from the
// player's own inventory slot above, and a missing item_template row means
// the DB is incomplete (fail-open per this file's convention).
func (s *session) checkCastItemCharges(ctx context.Context, dbItemGUID int64, itemEntry int64) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	var tplCharges [5]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellcharges_1, spellcharges_2, spellcharges_3, spellcharges_4, spellcharges_5
		FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(
		&tplCharges[0], &tplCharges[1], &tplCharges[2], &tplCharges[3], &tplCharges[4]); err != nil {
		return true
	}
	var defaults [5]int32
	for i := range defaults {
		defaults[i] = int32(tplCharges[i])
	}
	var rawCharges string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(charges, '') FROM item_instance WHERE guid = ? LIMIT 1`, dbItemGUID).Scan(&rawCharges); err != nil {
		return true
	}
	charges := parseItemSpellCharges(rawCharges, defaults)
	for i := 0; i < 5; i++ {
		if tplCharges[i] != 0 && int32(charges[i]) == 0 {
			return false
		}
	}
	return true
}

// consumableTargetVitals resolves a unit target's health and powers for the
// consumable full-health/full-power arm of Spell::CheckItems
// (Spell.cpp:6707-6756): the caster's own vitals, another player's session
// vitals, or a creature motion's vitals. Reports ok=false when the target
// has no readable vitals — the arm then skips, as before.
func (s *session) consumableTargetVitals(targetGUID uint64) (health, maxHealth uint32, powers, maxPowers [7]uint32, ok bool) {
	if targetGUID == 0 || s == nil || s.player == nil {
		return 0, 0, powers, maxPowers, false
	}
	if targetGUID == s.playerGUID {
		return s.player.Health, s.player.MaxHealth, s.player.Powers, s.player.MaxPowers, true
	}
	if s.server != nil {
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			return ts.player.Health, ts.player.MaxHealth, ts.player.Powers, ts.player.MaxPowers, true
		}
		if m := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); m != nil {
			return m.Health, m.MaxHealth, m.Powers, m.MaxPowers, true
		}
	}
	return 0, 0, powers, maxPowers, false
}

func (s *session) handleUseItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// SpellHandler.cpp:77-79 — ignore for remote control state: the gate
	// fires before any packet read, while the mover is a vehicle or a
	// possessed creature (GetUnitBeingMoved() != player covers both;
	// moverGUID() alone misses the possessed mover).
	if s.moverGUID() != s.playerGUID || s.possessedCreatureGUID() != 0 {
		return true
	}
	r := protocol.NewReader(payload)
	bagIndex, err := r.ReadU8()
	if err != nil {
		return true
	}
	slot, err := r.ReadU8()
	if err != nil {
		return true
	}
	castCount, err := r.ReadU8()
	if err != nil {
		return true
	}
	spellID, err := r.ReadU32() // packet spellId: read for protocol, ignored for casting (Player::CastItemUseSpell resolves server-side)
	if err != nil {
		return true
	}
	itemGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	glyphIndex, err := r.ReadU32()
	if err != nil {
		return true
	}
	if glyphIndex < 6 {
		s.targetGlyphSlot = uint8(glyphIndex)
	}
	castFlags, err := r.ReadU8()
	if err != nil {
		return true
	}
	if glyphIndex >= 6 {
		// SpellHandler.cpp:95-99 — glyphIndex >= MAX_GLYPH_SLOT_INDEX (6) is a
		// hard EQUIP_ERR_ITEM_NOT_FOUND, not a silent ignore. C++ reads the
		// whole payload first, so the check sits after the castFlags read.
		s.sendEquipError(equipErrItemNotFound, itemGUID)
		return true
	}

	target, _ := protocol.ReadSpellTargetData(r)
	// Spell::InitExplicitTargets (Spell.cpp:700-712) seeds the destination
	// from the ORIGINAL packet object target; the explicit-target
	// adoption below mirrors the adopted unit into target, so the wire
	// guid is captured here and rides to finishSpellCast.
	wireObjectGUID := uint64(0)
	if target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 {
		wireObjectGUID = target.UnitGUID
	}
	// Spell::InitExplicitTargets reads the ORIGINAL packet src flag
	// (Spell.cpp:720-727); capture it here alongside the wire guid.
	packetHasSrc := target.Flags&protocol.SpellTargetFlagSourceLocation != 0
	// Capture the ORIGINAL packet dst flag alongside it: the START dest
	// gate reads the parse-time flag, never the live one (Spell.cpp:700-716).
	packetHasDst := target.Flags&protocol.SpellTargetFlagDestLocation != 0
	// SpellCastTargets::Read (Spell.cpp:159-161) + Update (Spell.cpp:483-491):
	// a packet dest with a transport GUID carries transport-relative
	// offsets, not world coordinates. Resolve to the transport's current
	// position now and keep the offset on the target for the UpdatePointers
	// re-relocation twins (finish head, delayed arrival, update tick).
	if packetHasDst && target.Destination.Transport != 0 {
		target.DestTransportGUID = target.Destination.Transport
		target.DestTransportOffset = [3]float32{target.Destination.X, target.Destination.Y, target.Destination.Z}
		target.Destination = s.server.relocateSpellDestFromTransport(target.Destination)
	}
	// Source twin of the dest block above (Spell.cpp:140-146 + Update,
	// Spell.cpp:480-491): a packet src with a transport GUID carries
	// transport-relative offsets. Resolve now and keep the offset for
	// the UpdatePointers re-relocation twins; the traj arms and the
	// delay leg read Source/ReadSrc as world coords.
	if packetHasSrc && target.Source.Transport != 0 {
		target.SrcTransportGUID = target.Source.Transport
		target.SrcTransportOffset = [3]float32{target.Source.X, target.Source.Y, target.Source.Z}
		target.Source = s.server.relocateSpellSrcFromTransport(target.Source)
	}
	// HandleClientCastFlags (SpellHandler.cpp:50-72): castFlags & 0x02 carries
	// elevation, speed, and an optional embedded movement block AFTER the
	// targets block. C++ routes the movement block through
	// HandleMovementOpcodes so the position update is not lost.
	if castFlags&0x02 != 0 {
		if _, err = r.ReadF32(); err != nil { // elevation
			return true
		}
		if _, err = r.ReadF32(); err != nil { // speed
			return true
		}
		hasMovementData, merr := r.ReadU8()
		if merr != nil {
			return true
		}
		if hasMovementData != 0 {
			moveOpcode, merr := r.ReadU32()
			if merr != nil {
				return true
			}
			movePayload, merr := r.Read(r.Remaining())
			if merr != nil {
				return true
			}
			if !s.handleMovement(ctx, moveOpcode, movePayload) {
				return false
			}
		}
	}

	// Validate item existence in specified bag and slot
	bagKey, ok := s.inventoryBagKey(ctx, bagIndex)
	if !ok {
		s.sendEquipError(equipErrItemNotFound, itemGUID)
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	var dbItemGUID int64
	var itemEntry int64
	var count int64
	var itemInstanceFlags int64
	err = cdb.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry, ii.count, ii.flags
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, s.playerGUID, bagKey, slot).Scan(&dbItemGUID, &itemEntry, &count, &itemInstanceFlags)
	if err != nil || count <= 0 {
		s.sendEquipError(equipErrItemNotFound, itemGUID)
		return true
	}
	// Player::GetUseableItemByPos (Player.cpp:10045-10050): the
	// CanUseAttackType gate fires before the GUID match — a disarmed weapon
	// slot (Unit::CanUseAttackType, Unit.cpp:2462-2475) answers
	// EQUIP_ERR_ITEM_NOT_FOUND. GetAttackBySlot maps only slots
	// 15/16/17 (main/off/ranged) to a real attack type (Player.cpp:10130),
	// and the check runs on the slot alone, bag-independent.
	if s.player != nil {
		switch slot {
		case equipSlotMainhand:
			if s.player.UnitFlags&unitFlagDisarmed != 0 {
				s.sendEquipError(equipErrItemNotFound, itemGUID)
				return true
			}
		case equipSlotOffhand:
			if s.player.UnitFlags2&unitFlag2DisarmOffhand != 0 {
				s.sendEquipError(equipErrItemNotFound, itemGUID)
				return true
			}
		case equipSlotRanged:
			if s.player.UnitFlags2&unitFlag2DisarmRanged != 0 {
				s.sendEquipError(equipErrItemNotFound, itemGUID)
				return true
			}
		}
	}
	rawItemGUID := uint64(dbItemGUID)
	fullItemGUID := rawItemGUID | (uint64(0x4000) << 48)
	// SpellHandler.cpp:98-103 — the wire GUID must match exactly, zero included.
	if itemGUID != rawItemGUID && itemGUID != fullItemGUID {
		s.sendEquipError(equipErrItemNotFound, itemGUID)
		return true
	}

	// Item-template gates (SpellHandler.cpp:127-172). When the template row is
	// missing the arms are skipped — C++ would already have errored at the
	// !proto check above, so a missing row here means the DB is incomplete,
	// not a bypass.
	var itemClass, itemSubClass, itemInvType, itemTplFlags, itemTplFlags2, bonding, reqLevel int64
	var allowableClass, allowableRace, reqSkill, reqSkillRank, reqSpell, holidayID, quality, reqRepFaction, reqRepRank int64
	var itemSpellIDs [5]int64
	tplOK := false
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		tplOK = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT Class, SubClass, InventoryType, Flags, FlagsExtra, Bonding, RequiredLevel, AllowableClass, AllowableRace, RequiredSkill, RequiredSkillRank, RequiredSpell, HolidayId, Quality, RequiredReputationFaction, RequiredReputationRank, spellid_1, spellid_2, spellid_3, spellid_4, spellid_5 FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(&itemClass, &itemSubClass, &itemInvType, &itemTplFlags, &itemTplFlags2, &bonding, &reqLevel, &allowableClass, &allowableRace, &reqSkill, &reqSkillRank, &reqSpell, &holidayID, &quality, &reqRepFaction, &reqRepRank, &itemSpellIDs[0], &itemSpellIDs[1], &itemSpellIDs[2], &itemSpellIDs[3], &itemSpellIDs[4]) == nil
	}
	if tplOK {
		// SpellHandler.cpp:127-132 — item classes with an equip slot can only
		// be used from equipped state. Go models equipped items at bag 0,
		// slots 0..18 (the client's bagIndex 255 arm resolves to bagKey 0).
		if itemInvType != 0 /* INVTYPE_NON_EQUIP (ItemTemplate.h:261) */ && !(bagKey == 0 && slot < 19) {
			s.sendEquipError(equipErrItemNotFound, fullItemGUID)
			return true
		}
		// Player::CanUseItem (Player.cpp:11859-11866) — the dead gate fires
		// here, after the glyph/item/guid/template/equipped gates: a dead
		// player with a bad glyph index or a missing item answers
		// ITEM_NOT_FOUND, not YOU_ARE_DEAD. CanUseItem reads !IsAlive(),
		// which is false for ghosts too (deathState CORPSE) — ghosts ride
		// Health=1 in Go (buildPlayerRepop, death.go), so the Health==0
		// read misses them and isDeadOrGhost is the twin, like the
		// client-path gate (spells.go:2374).
		if s.isDeadOrGhost() {
			s.sendEquipError(equipErrYouAreDead, fullItemGUID)
			return true
		}
		// Player::CanUseItem (Player.cpp:11936) — the level gate.
		if s.player.Level < uint8(reqLevel) {
			s.sendEquipError(equipErrCantEquipLevelI, fullItemGUID)
			return true
		}
		// SpellHandler.cpp:135 — Player::CanUseItem (Player.cpp:11859) in
		// result form; the Denveous-marker AX1/AX2 bypasses plus the
		// faction/class/race/skill/spell/holiday/learning/reputation arms.
		if msg := s.canUseItemResult(ctx, uint32(itemEntry), uint32(itemClass), uint32(itemSubClass), uint32(itemTplFlags2), allowableClass, allowableRace, uint32(reqSkill), uint32(reqSkillRank), uint32(reqSpell), uint32(holidayID), uint32(quality), uint32(reqRepFaction), uint32(reqRepRank), itemSpellIDs); msg != equipErrOk {
			s.sendEquipError(msg, fullItemGUID)
			return true
		}
		// SpellHandler.cpp:137-149 — arena restrictions. InArena is the
		// live arena roster (inArena, Player.cpp:23647-23653): the old
		// InProgress-only slot test allowed item use during
		// STATUS_WAIT_LEAVE, when C++ still refuses it.
		inArena := s.inArena()
		// ITEM_FLAG_IGNORE_DEFAULT_ARENA_RESTRICTIONS 0x200000 (ItemTemplate.h:173),
		// ITEM_FLAG_NOT_USEABLE_IN_ARENA 0x4000000 (ItemTemplate.h:178).
		if inArena && ((itemClass == itemClassConsumable && itemTplFlags&0x200000 == 0) || itemTplFlags&0x4000000 != 0) {
			s.sendEquipError(equipErrNotDuringArenaMatch, fullItemGUID)
			return true
		}
		// SpellHandler.cpp:151-162 — in-combat items whose any spell cannot be
		// used in combat refuse with EQUIP_ERR_NOT_IN_COMBAT.
		if s.isInCombat() && s.server != nil && s.server.Data != nil {
			for _, tplSpellID := range itemSpellIDs {
				if tplSpellID == 0 {
					continue
				}
				if spell, found, sErr := s.server.Data.Spell(uint32(tplSpellID)); sErr == nil && found && spell.Attributes&spellAttr0CantUsedInCombat != 0 {
					s.sendEquipError(equipErrNotInCombat, fullItemGUID)
					return true
				}
			}
		}
		// SpellHandler.cpp:164-172 — BIND_WHEN_PICKED_UP (1), BIND_WHEN_USE
		// (3), BIND_QUEST_ITEM (4) (ItemTemplate.h:99-102) soulbind on first
		// use. C++ does this before the targets read; Go does it before the
		// cooldown/cast arms, same effective order.
		if (bonding == 1 || bonding == 3 || bonding == 4) && itemInstanceFlags&int64(itemInstanceFlagSoulbound) == 0 {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags | ? WHERE guid = ?", uint32(itemInstanceFlagSoulbound), rawItemGUID)
		}
	}
	// SpellHandler.cpp:107-112 — a missing template row is ITEM_NOT_FOUND,
	// not a silent fall-through to the hooks/cast arms.
	if !tplOK {
		s.sendEquipError(equipErrItemNotFound, fullItemGUID)
		return true
	}

	// Spell::CheckCast cooldown block (Spell.cpp:5187-5221) lives on the
	// spell-found path below (it needs the spell's category), after the
	// Eluna hooks — matching C++ SpellHandler.cpp order (OnItemUse at
	// SpellHandler.cpp:176 precedes the cast and its CheckCast).

	// Eluna::OnUse (ItemHooks.cpp:55) fires ITEM_EVENT_ON_USE (2) via
	// ScriptMgr::OnItemUse (SpellHandler.cpp:176) after the item validation
	// and bonding gates, then the item gossip hello hook
	// (GOSSIP_EVENT_ON_HELLO, GossipHooks.cpp:81) whenever the item still
	// exists — the hello fires even when the use hook already cancelled,
	// exactly like Eluna::OnUse's OnItemUse-then-OnItemGossip order. A Lua
	// false return from either blocks the cast; C++ then sends the raw
	// EQUIP_ERR_NONE failure packet (the stuck-item hack at the tail of
	// Eluna::OnUse) and skips the cast.
	cancelUse := s.fireItemUseHook(ctx, rawItemGUID)
	if s.fireItemGossipHelloHook(ctx, rawItemGUID) {
		cancelUse = true
	}
	if cancelUse {
		s.sendEquipError(equipErrNone, fullItemGUID)
		return true
	}

	// Cast spell. Player::CastItemUseSpell (Player.cpp:8232-8303) resolves the
	// cast spell server-side from the item template — the packet's spellId is
	// read but never used for casting. The learning case returns its
	// SPELLVALUE_BASE_POINT0 override (the taught spell) alongside.
	spellID, learnBasePoint := s.resolveItemUseSpell(ctx, uint32(itemEntry), dbItemGUID)
	// SpellMgr::GetSpellForDifficultyFromSpell (SpellMgr.cpp:227-243) via
	// the Spell constructor (Spell.cpp:524): Player::CastItemUseSpell
	// (Player.cpp:8232) casts through the constructor, so the item-use
	// spell resolves to its difficulty variant up front — the CheckCast
	// arms, the START packet and the cast-time read below all carry the
	// mapped id, the handleCastSpell twin (spells.go:2689). Idempotent,
	// so the finish path's own resolution keeps the same id.
	spellID = s.spellDifficultyID(spellID)
	if spellID != 0 && s.server != nil && s.server.Data != nil {
		spell, found, spellErr := s.server.Data.Spell(spellID)
		if spellErr != nil || !found {
			// Player::CastItemUseSpell learning arm (Player.cpp:8239-8246):
			// a missing SpellInfo on the learn spell answers EQUIP_ERR_NONE
			// (the stuck-item hack). The on-use and enchantment legs skip
			// unknown spells inside resolveItemUseSpell, so only the
			// learning case reaches this branch.
			s.sendEquipError(equipErrNone, fullItemGUID)
			return true
		}
		if learnBasePoint != nil {
			// Player::CastItemUseSpell (Player.cpp:8245): the learning
			// spell (483/55884) carries the taught spell in
			// SPELLVALUE_BASE_POINT0. Go's EffectLearnSpell reads
			// eff.CalcValueForLevel(spell, casterLevel), so the override lands on this cast's
			// spell copy (Store.Spell returns a value).
			spell.Effects[0].BasePoints = *learnBasePoint
		}
		// Spell::CheckCast death-state arm (Spell.cpp:5174-5177), the
		// first CheckCast check: a dead caster fails with
		// SPELL_FAILED_CASTER_DEAD unless the spell is passive or
		// castable while dead. Item casts are TRIGGERED_NONE
		// (Player::CastItemUseSpell, Player.cpp:8232), so the
		// triggered non-aura exemption cannot apply here — the
		// client-path twin (spells.go:2374) carries the same three
		// terms. Runs ahead of every other CheckCast arm and ahead
		// of SMSG_SPELL_START, so a dead player's item use answers
		// CASTER_DEAD instead of starting a bar that finishSpellCast
		// then drops silently.
		if s.isDeadOrGhost() && spell.Attributes&spellAttr0Passive == 0 && spell.Attributes&spellAttr0CastableWhileDead == 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCasterDead), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "caster dead")
			return true
		}
		// CheckCast early arms (Spell.cpp:5181-5353) on the m_CastItem
		// path: item casts are TRIGGERED_NONE prepares
		// (Player::CastItemUseSpell, Player.cpp:8232; Spell::prepare,
		// Spell.cpp:3096-3099), so every early arm fires here exactly as on
		// the client path — C++ runs these before the explicit-target check
		// (5353), which is why this block sits ahead of the adoption below.
		// The GO-immunity arm (5181-5186, DONT_REPORT for
		// CannotBeUsedUnderImmunity GOs under UNIT_FLAG_IMMUNE) is
		// unbridged like on the client path: nothing in Go ever sets the
		// 0x80000000 immunity unit flag. The cooldown/IsReady and potion
		// legs of the same block (5188-5221) live later in this chain with
		// the CheckItems arms, per the established item-path order.
		if spell.Attributes&spellAttributePassive == 0 {
			// CheckCast allow-only-ability gate (Spell.cpp:5193-5195):
			// SPELL_AURA_ALLOW_ONLY_ABILITY (263) sets PLAYER_FLAGS
			// PLAYER_ALLOW_ONLY_ABILITY while the aura is up, and CheckCast
			// lets only triggered casts through in that state. Item casts
			// are TRIGGERED_NONE, so a client-initiated item cast reports
			// SPELL_FAILED_SPELL_IN_PROGRESS.
			if s.player.PlayerFlags&playerFlagAllowOnlyAbility != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedSpellInProgress), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "allow-only-ability flag set")
				return true
			}
			// CheckCast cheat-spell gate (Spell.cpp:5223-5227):
			// SPELL_ATTR7_IS_CHEAT_SPELL spells fail with
			// SPELL_FAILED_CUSTOM_ERROR plus the custom error
			// SPELL_CUSTOM_ERROR_GM_ONLY unless the caster carries
			// UNIT_FLAG2_ALLOW_CHEAT_SPELLS (mirrored by the .gm-on flag
			// pair, commands.go:391). The WriteCastResultInfo customError
			// leg (Spell.cpp:4073-4075) rides buildCastFailedParams.
			if spell.AttributesEx7&spellAttr7IsCheatSpell != 0 &&
				s.player.ExtraFlags&playerExtraGMOn == 0 && s.player.PlayerFlags&playerFlagGM == 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailedParams(castCount, spellID, spellFailedCustomError, spellCustomErrorGMOnly), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "cheat spell without gm mode")
				return true
			}
		}
		// CheckCast ended-battleground gate (Spell.cpp:5229-5235): once the
		// battleground ends (STATUS_WAIT_LEAVE), only triggered casts are
		// processed — item casts are TRIGGERED_NONE, so they report
		// SPELL_FAILED_DONT_REPORT. Go's live-BG analog is the arena world
		// model (battleground_arena.go), mirroring the client path;
		// non-arena battlegrounds have no end-lifecycle status model, so the
		// gate never fires there — the same documented delta.
		if s.server != nil {
			if arena := s.server.findArenaStateForPlayer(s.playerGUID); arena != nil {
				arena.mu.Lock()
				ended := arena.Status == ArenaStatusWaitLeave
				arena.mu.Unlock()
				if ended {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedDontReport), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "arena ended, waiting leave")
					return true
				}
			}
		}
		// CheckCast outdoors/indoors arms (Spell.cpp:5236-5248):
		// SPELL_ATTR0_OUTDOORS_ONLY spells fail with
		// SPELL_FAILED_ONLY_OUTDOORS when the caster is not outdoors, and
		// SPELL_ATTR0_INDOORS_ONLY spells fail with
		// SPELL_FAILED_ONLY_INDOORS when the caster is outdoors. The
		// isLineOfSightCalcEnabled() gate is live by default in C++ and has
		// no Go config; IsOutdoors rides s.isOutdoors like the client path.
		if spell.Attributes&spellAttr0OutdoorsOnly != 0 && !s.isOutdoors() {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOnlyOutdoors), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell requires outdoors")
			return true
		}
		if spell.Attributes&spellAttr0IndoorsOnly != 0 && s.isOutdoors() {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOnlyIndoors), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell requires indoors")
			return true
		}
		// Shapeshift/stance requirements (SpellInfo::CheckShapeshift,
		// SpellInfo.cpp:1455; gated in Spell::CheckCast at
		// Spell.cpp:5247-5275): strict is true for item casts (prepare
		// calls CheckCast(true)), and item casts are TRIGGERED_NONE, so the
		// TRIGGERED_IGNORE_SHAPESHIFT wrapper is vacuous.
		if !s.hasIgnoreShapeshiftAura(spell) {
			if shapeResult := s.checkShapeshiftCast(spell); shapeResult != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, shapeResult), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "shapeshift requirement not met", "result", shapeResult)
				return true
			}
			// ONLY_STEALTHED arm (Spell.cpp:5271-5272): requires a live
			// SPELL_AURA_MOD_STEALTH aura, failing
			// SPELL_FAILED_ONLY_STEALTHED.
			if spell.Attributes&spellAttr0OnlyStealthed != 0 && !s.hasAuraType(spellAuraStealth) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOnlyStealthed), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "requires stealth")
				return true
			}
		}
		// Spell-family block gate (Spell.cpp:5277-5278): a caster carrying a
		// SPELL_AURA_BLOCK_SPELL_FAMILY aura effect whose MiscValue matches
		// the spell's SpellFamilyName fails with
		// SPELL_FAILED_SPELL_UNAVAILABLE.
		if s.spellFamilyBlockedByAura(spell) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedSpellUnavailable), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell family blocked by aura")
			return true
		}
		// Caster aura-state block (Spell.cpp:5279-5312): item casts are
		// TRIGGERED_NONE, so the TRIGGERED_IGNORE_CASTER_AURASTATE wrapper
		// is vacuous and the caster-state requirements fire.
		if spell.CasterAuraState != 0 && !s.hasAuraState(spell.CasterAuraState, spell) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCasterAuraState), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "required caster aura state missing", "state", spell.CasterAuraState)
			return true
		}
		if spell.ExcludeCasterAuraState != 0 && s.hasAuraState(spell.ExcludeCasterAuraState, spell) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCasterAuraState), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "excluded caster aura state present", "state", spell.ExcludeCasterAuraState)
			return true
		}
		if spell.CasterAuraSpell != 0 && !s.hasAura(s.spellDifficultyID(spell.CasterAuraSpell)) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCasterAuraState), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "required caster aura missing", "aura", spell.CasterAuraSpell)
			return true
		}
		if spell.ExcludeCasterAuraSpell != 0 && s.hasAura(s.spellDifficultyID(spell.ExcludeCasterAuraSpell)) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCasterAuraState), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "excluded caster aura present", "aura", spell.ExcludeCasterAuraSpell)
			return true
		}
		// Caster-state reqCombat arm (Spell.cpp:5311-5312): a spell that
		// cannot be used in combat fails with SPELL_FAILED_AFFECTING_COMBAT
		// when the caster is in combat, unless a
		// SPELL_AURA_ABILITY_IGNORE_AURASTATE effect with MiscValue == 1
		// exempts it.
		if !s.auraStateReqCombatExempt(spell) && s.player != nil &&
			s.player.UnitFlags&unitFlagInCombat != 0 && spell.Attributes&spellAttr0CantUsedInCombat != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedAffectingCombat), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "cannot be used in combat")
			return true
		}
		// CheckCast moving/autorepeat arm (Spell.cpp:5316-5323): a moving
		// player fails SPELL_FAILED_MOVING for auto-repeat spells
		// (SPELL_ATTR2_AUTOREPEAT_FLAG) or spells whose auras interrupt on
		// standing up (AURA_INTERRUPT_FLAG_NOT_SEATED — food, drink).
		// SPELL_EFFECT_STUCK spells are exempt while falling far; the
		// charmer-is-creature trust hack is vacuous (no charmed-caster
		// model).
		if s.isMoving &&
			!(s.isFallingFar && len(spell.Effects) > 0 && spell.Effects[0].Effect == spellEffectStuck) &&
			(spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 || spell.AuraInterruptFlags&auraInterruptFlagNotSeated != 0) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedMoving), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "moving autorepeat or not-seated cast")
			return true
		}
		// CheckCast vehicle arm (Spell.cpp:5332-5336):
		// SpellInfo::CheckVehicle gates spells cast while the caster rides a
		// vehicle; the TRIGGERED_IGNORE_CASTER_MOUNTED_OR_ON_VEHICLE wrapper
		// is vacuous for TRIGGERED_NONE item casts.
		if failure := s.checkVehicleCast(spell); failure != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "vehicle seat restriction", "failure", failure)
			return true
		}
		// CheckCast conditions block (Spell.cpp:5337-5348): the per-spell
		// database conditions on the cast itself
		// (CONDITION_SOURCE_TYPE_SPELL), evaluated against the wire target
		// like C++ (m_targets before CheckExplicitTarget) — which is why
		// this arm runs ahead of the adoption below. A failed condition's
		// ErrorType wins (SPELL_FAILED_CUSTOM_ERROR also carries
		// ErrorTextId via buildCastFailedParams), else
		// SPELL_FAILED_CASTER_AURASTATE when there is no failed condition or
		// no ConditionTarget, else SPELL_FAILED_BAD_TARGETS.
		if failReason, customErr := s.checkSpellCastConditions(ctx, spellID, target); failReason != 0 {
			payload := buildCastFailed(castCount, spellID, failReason)
			if failReason == spellFailedCustomError {
				payload = buildCastFailedParams(castCount, spellID, failReason, customErr)
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), payload, true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell cast conditions not met", "failReason", failReason)
			return true
		}
		// Spell::InitExplicitTargets (Spell.cpp:659-700) +
		// SpellInfo::CheckExplicitTarget (Spell.cpp:5353-5367) on the
		// m_CastItem path: item casts run the same Spell constructor, so the
		// wire target gets the same adoption and validation as
		// client-initiated casts — a mask-fitting wire unit target is kept,
		// a mismatched one is dropped like C++'s RemoveObjectTarget
		// (Spell.cpp:668-678), and with no wire object target at all the
		// selection (CheckExplicitTarget-validated) or the self fallback
		// (ALLY/PARTY/RAID masks) is adopted. The adopted unit mirrors into
		// the target slot like m_targets, so the CheckItems arms, the
		// CheckRange legs, the START packet, and the completion path read
		// the same object C++ does. Self-cast-only spells keep the legacy
		// wire read (their explicit mask is empty — no C++ adoption — and
		// the completion path self-targets via implicit
		// TARGET_UNIT_CASTER), mirroring the client path.
		if !isSelfCastOnly(spell) {
			var failReason uint8
			var failDetail string
			_, target, failReason, failDetail = s.resolveExplicitUnitTarget(ctx, spell, target)
			if failReason != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", failDetail, "failure", failReason)
				return true
			}
		}
		// SpellInfo::CheckTarget (SpellInfo.cpp:1637-1772) + the CheckCast
		// unit-target block (Spell.cpp:5369-5401) on the m_CastItem path:
		// C++ runs CheckTarget right after CheckExplicitTarget (5365->5372)
		// inside CheckCast, which prepare calls for item casts too
		// (Spell.cpp:3096 via Player::CastItemUseSpell). The adopted wire
		// unit (or the legacy wire read for self-cast-only spells) feeds
		// the gates like m_targets.GetUnitTarget(). Unbridged arms are
		// documented, not fabricated.
		// A gameobject guid in the shared wire slot is not a unit target:
		// C++ enters this block only for m_targets.GetUnitTarget() != null
		// (Spell.cpp:5369), and CheckTarget itself returns SPELL_CAST_OK
		// for non-unit objects (SpellInfo.cpp:1645, ToUnit null) — so the
		// pickpocket, disarm, only-target-players, dead-target,
		// creature-type, aura and positional arms below never judge a GO
		// guid through the unit reconstruction legs. Mirrors the
		// creature/pet CheckTarget GO guards.
		if targetGUID := target.UnitGUID; targetGUID != 0 && uint16(targetGUID>>48) != 0xF110 {
			// Cannot-target-self (SpellInfo.cpp:1637-1638).
			if spell.AttributesEx&spellAttr1CantTargetSelf != 0 && targetGUID == s.playerGUID {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "cannot target self")
				return true
			}
			// Visibility (SpellInfo.cpp:1641-1642): the first
			// CheckTarget arm after self, ahead of in-combat in C++
			// order. At cast start CheckCast passes implicit=false for
			// a player caster (Spell.cpp:5372), so the stealth exemption
			// never applies — same read as the client-path twin and the triggered path: the GM and ghost legs, the despawn leg, then the detect sums; self targets pass, creature targets judge through playerSeerSpellGateVisibleToCreature.
			// Spells carrying SPELL_ATTR6_CAN_TARGET_INVISIBLE skip it.
			if spell.AttributesEx6&spellAttr6CanTargetInvisible == 0 && targetGUID != s.playerGUID {
				if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
					if !s.playerSeerSpellGateVisibleToPlayer(ts) {
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target not visible")
						return true
					}
				} else if tm := s.findCreatureMotion(targetGUID); tm != nil && uint16(targetGUID>>48) != 0xF110 {
					if !s.server.playerSeerSpellGateVisibleToCreature(s, tm) {
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target not visible")
						return true
					}
				}
			}
			// Cannot-target-in-combat (SpellInfo.cpp:1650-1651): the
			// half rides unitTargetPetInCombat
			// (any OwnerGUID minion in combat), like the client path.
			if spell.AttributesEx&spellAttr1CantTargetInCombat != 0 && (s.unitTargetInCombat(targetGUID) || s.unitTargetPetInCombat(targetGUID)) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetAffectingCombat), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target in combat")
				return true
			}
			// ONLY_TARGET_GHOSTS (SpellInfo.cpp:1654-1662): outside the
			// caster != unitTarget block, so self targets judge it too.
			// A ghost-only spell rejects a non-ghost target with
			// SPELL_FAILED_TARGET_NOT_GHOST; any other spell rejects a
			// ghost target with SPELL_FAILED_BAD_TARGETS. Same read as
			// the client-path twin: the player ghost bit, creatures
			// read false, unresolvable targets fail open.
			targetGhost := false
			targetResolves := false
			if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
				targetGhost = ts.player.PlayerFlags&playerFlagGhost != 0
				targetResolves = true
			} else if _, ok := s.getCombatTarget(ctx, targetGUID); ok {
				targetResolves = true
			}
			if targetResolves {
				if spell.AttributesEx3&spellAttr3OnlyTargetGhosts != 0 {
					if !targetGhost {
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetNotGhost), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target not ghost")
						return true
					}
				} else if targetGhost {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target is ghost")
					return true
				}
			}
			// CANT_TARGET_TAPPED (SpellInfo.cpp:1667-1674): inside the
			// caster != unitTarget / player-caster block, between ghost
			// (1654) and pickpocket (1669) in C++ order. Same read as
			// the client-path twin and the completion recheck: a live
			// creature motion with a loot recipient the caster did not
			// tap fails with SPELL_FAILED_CANT_CAST_ON_TAPPED; player
			// targets and DB-row creatures skip.
			if spell.AttributesEx1&spellAttr2CantTargetTapped != 0 && targetGUID != s.playerGUID {
				s.server.motionMu.Lock()
				motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
				var tapPlayer, tapGroup uint64
				if motion != nil {
					tapPlayer, tapGroup = motion.TapPlayerGUID, motion.TapGroupID
				}
				s.server.motionMu.Unlock()
				if motion != nil && (tapPlayer != 0 || tapGroup != 0) && tapPlayer != s.playerGUID && !(s.groupID != 0 && s.groupID == tapGroup) {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedCantCastOnTapped), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target tapped by another player")
					return true
				}
			}
			// Pickpocket (SpellInfo.cpp:1676-1685): player targets fail
			// BAD_TARGETS, non-humanoid/undead creature targets fail
			// TARGET_NO_POCKETS. Inside the caster != unitTarget block, so
			// self-targets are exempt; the TYPEID_PLAYER caster arm is
			// vacuous (caster is always the session player).
			if targetGUID != s.playerGUID && s.spellIsPickpocket(spell) {
				failReason := spellFailedTargetNoPockets
				if mask, isPlayer := s.targetCreatureTypeMask(ctx, targetGUID); isPlayer {
					failReason = spellFailedBadTargets
				} else if mask&creatureTypeMaskHumanoidOrUndead != 0 {
					failReason = 0
				}
				if failReason != 0 {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "pickpocket target invalid")
					return true
				}
			}
			// Disarm (SpellInfo.cpp:1687-1699): the player-target legs
			// (GetWeaponForAttack(BASE_ATTACK) plus
			// IsUseEquipedWeapon(true), Player.cpp:13657-13661) ride
			// targetPlayerHasMainHandWeapon and
			// targetPlayerIsUseEquippedWeapon (feral form,
			// UNIT_FLAG_DISARMED); the creature virtual-item leg has no
			// Go model (documented on the client path).
			if spell.Mechanic == mechanicDisarm && targetGUID != s.playerGUID {
				if _, isPlayer := s.targetCreatureTypeMask(ctx, targetGUID); isPlayer && (!s.targetPlayerHasMainHandWeapon(ctx, targetGUID) || !s.targetPlayerIsUseEquippedWeapon(targetGUID, true)) {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetNoWeapons), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "disarm target unarmed")
					return true
				}
			}
			// Corpse arms (SpellInfo.cpp:1697-1710): vacuous —
			// resolveExplicitUnitTarget drops corpse wire targets
			// (Spell.cpp:674-675), so target.UnitGUID never names a corpse.
			// Only-target-players (SpellInfo.cpp:1712-1713).
			if spell.AttributesEx3&spellAttr3OnlyTargetPlayers != 0 {
				if _, isPlayer := s.targetCreatureTypeMask(ctx, targetGUID); !isPlayer {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetNotPlayer), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell only targets players")
					return true
				}
			}
			// Dead target (SpellInfo.cpp:1715-1716): IsAllowingDeadTarget
			// (spellAllowsDeadTarget) exempts; otherwise a dead target
			// fails TARGETS_DEAD. Self-targets are exempt like the
			// completion-path recheck — a dead caster is already past the
			// (unbridged on this path) CASTER_DEAD gate, so no new failure
			// is fabricated there.
			if !spellAllowsDeadTarget(spell) && targetGUID != s.playerGUID {
				dead := false
				if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
					dead = ts.isDeadOrGhost()
				} else if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
					dead = tgt.Health == 0
				}
				if dead {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetsDead), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target dead")
					return true
				}
			}
			// Implicit crowd-control (SpellInfo.cpp:1718-1720): vacuous on
			// the explicit path — C++ only fires it when implicit=true,
			// which CheckCast passes solely for gameobject casters
			// (Spell.cpp:5372); player-cast item targets are explicit.
			// Target creature-type (SpellInfo.cpp:1728, 1868-1886).
			if failReason := s.checkTargetCreatureType(ctx, spell, targetGUID); failReason != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target creature type mismatch")
				return true
			}
			// GM/invisibility (SpellInfo.cpp:1736-1743): already enforced
			// on this path — resolveExplicitUnitTarget fails
			// SPELL_FAILED_BM_OR_INVISGOD via explicitTargetGMBlocked.
			// In-flight target (SpellInfo.cpp:1745-1747).
			if s.explicitTargetFlyingBlocked(spell, targetGUID) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target in flight")
				return true
			}
			// Target aura-state (SpellInfo.cpp:1757-1766): the
			// vehicle-caster and charmer-owned carve-outs have no Go model
			// (caster is always the session player), like the client path.
			if spell.TargetAuraState != 0 && !s.targetHasAuraState(ctx, targetGUID, spell.TargetAuraState, spell) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetAuraState), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "required target aura state missing")
				return true
			}
			if spell.ExcludeTargetAuraState != 0 && s.targetHasAuraState(ctx, targetGUID, spell.ExcludeTargetAuraState, spell) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetAuraState), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "excluded target aura state present")
				return true
			}
			// Target aura-spell (SpellInfo.cpp:1769-1773) and
			// exclude-target-aura-spell (1776-1778): the aura-spell ids
			// resolve through SpellMgr::GetSpellIdForDifficulty
			// (SpellMgr.cpp:178-225), as C++ does.
			if spell.TargetAuraSpell != 0 && !s.targetHasAura(ctx, targetGUID, s.spellDifficultyID(spell.TargetAuraSpell)) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetAuraState), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "required target aura missing")
				return true
			}
			if spell.ExcludeTargetAuraSpell != 0 && s.targetHasAura(ctx, targetGUID, s.spellDifficultyID(spell.ExcludeTargetAuraSpell)) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetAuraState), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "excluded target aura present")
				return true
			}
			// PREVENT_RESURRECTION + resurrect effects (SpellInfo.cpp:1779-1782):
			// the last CheckTarget arm, after the aura arms. A resurrect-effect
			// spell whose target carries a SPELL_AURA_PREVENT_RESURRECTION aura
			// fails with SPELL_FAILED_TARGET_CANNOT_BE_RESURRECTED; no self
			// exemption in C++, like the completion recheck. Reuses the
			// triggered-path twin (targetHasPreventResurrectionAura);
			// unresolvable targets pass.
			if spellHasResurrectEffect(spell) && s.targetHasPreventResurrectionAura(ctx, targetGUID) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedTargetCannotBeResurrected), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target cannot be resurrected")
				return true
			}
			// Unit-target positional block (Spell::CheckCast, Spell.cpp:5378-5401):
			// behind/facing/LOS sit inside the same GetUnitTarget block as
			// the CheckTarget call, after it and ahead of the dest-LOS arm.
			if targetGUID != s.playerGUID {
				if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
					customAttr := s.server.getSpellCustomAttr(spellID)
					// Caster-behind-target (Spell.cpp:5380-5382): the target
					// has the caster in its frontal 180-degree arc
					// (HasInArc(M_PI)) exactly when the caster is NOT behind
					// it -> SPELL_FAILED_NOT_BEHIND.
					if customAttr&SpellCustomAttrReqCasterBehindTarget != 0 {
						if hasInArc(tgt.Orientation, tgt.X, tgt.Y, s.player.X, s.player.Y, math.Pi) {
							_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotBehind), true)
							s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "not behind target")
							return true
						}
					}
					// Target-facing-caster (Spell.cpp:5385-5387):
					// SPELL_FAILED_NOT_INFRONT.
					if customAttr&SpellCustomAttrReqTargetFacingCaster != 0 {
						if !hasInArc(tgt.Orientation, tgt.X, tgt.Y, s.player.X, s.player.Y, math.Pi) {
							_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotInFront), true)
							s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target not facing caster")
							return true
						}
					}
					// Line of sight (Spell.cpp:5391-5401): the
					// gameobject-caster wrapper is vacuous (caster is
					// always the session player); item casts are
					// TRIGGERED_NONE so the dynobj-origin arm is vacuous;
					// DisableMgr SPELL_DISABLE_LOS has no Go model
					// (documented on the client path).
					if spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 && spell.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
						if !s.server.hasLineOfSightSpellCheck(s.player.Map, s.player.X, s.player.Y, s.player.Z, tgt.X, tgt.Y, tgt.Z) {
							_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedLineOfSight), true)
							s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "line of sight")
							return true
						}
					}
				}
			}
		}
		// Dest line of sight (Spell::CheckCast, Spell.cpp:5404-5412): same
		// attribute carve-outs as the unit arm; DisableMgr SPELL_DISABLE_LOS
		// stays unmodeled. Only the explicit wire dest is checked — implicit
		// dest targets have no Go model at cast time.
		if target.Flags&protocol.SpellTargetFlagDestLocation != 0 && spell.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 && spell.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
			if !s.server.hasLineOfSightSpellCheck(s.player.Map, s.player.X, s.player.Y, s.player.Z, target.Destination.X, target.Destination.Y, target.Destination.Z) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedLineOfSight), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "line of sight to dest")
				return true
			}
		}
		// CheckCast pet-presence arm (Spell::CheckCast, Spell.cpp:5411-5428):
		// any effect with TargetA == TARGET_UNIT_PET (5) requires the
		// caster's guardian pet (Unit::GetGuardianPet); without one the
		// cast fails with SPELL_FAILED_NO_PET (84). The
		// m_triggeredByAuraSpell -> SPELL_FAILED_DONT_REPORT leg is
		// vacuous: item casts are TRIGGERED_NONE prepares
		// (Player::CastItemUseSpell, Player.cpp:8232), never
		// aura-triggered. The npcbot leg is vacuous (caster is always the
		// session player). C++ order: right after the dest-LOS arm, ahead
		// of the battleground gate.
		hasPetTarget := false
		for _, effect := range spell.Effects {
			if effect.ImplicitTargetA == spellImplicitTargetUnitPet {
				hasPetTarget = true
				break
			}
		}
		if hasPetTarget && s.activePetNumber() == 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNoPet), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "pet-targeted spell without guardian pet")
			return true
		}
		// CheckCast battleground gate (Spell::CheckCast, Spell.cpp:5434-5437):
		// SPELL_ATTR3_BATTLEGROUND spells require Player::InBattleground
		// (m_bgData.bgInstanceID != 0, Player.h:1906) — mirrored by
		// s.bgData.InstanceID (character_battleground_data). The
		// TYPEID_PLAYER arm is vacuous (caster is always the session
		// player). Fails SPELL_FAILED_ONLY_BATTLEGROUNDS (142).
		if spell.AttributesEx3&spellAttr3Battleground != 0 && s.bgData.InstanceID == 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOnlyBattlegrounds), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "not in battleground")
			return true
		}
		// CheckCast arena gate (Spell::CheckCast, Spell.cpp:5441-5447):
		// SPELL_ATTR4_NOT_USABLE_IN_ARENA spells, or spells with a
		// recovery time over 10 minutes without
		// SPELL_ATTR4_USABLE_IN_ARENA, fail SPELL_FAILED_NOT_IN_ARENA
		// (151) when the caster's map is a battle arena
		// (MapEntry::IsBattleArena). GetRecoveryTime is
		// max(RecoveryTime, CategoryRecoveryTime) (SpellInfo.cpp:3149-3152);
		// a missing map entry skips the gate (C++ has no else arm).
		recoveryTime := spell.RecoveryTime
		if spell.CategoryRecoveryTime > recoveryTime {
			recoveryTime = spell.CategoryRecoveryTime
		}
		if spell.AttributesEx4&spellAttr4NotUsableInArena != 0 ||
			(recoveryTime > 10*60*1000 && spell.AttributesEx4&spellAttr4UsableInArena == 0) {
			if entry, found, err := s.server.Data.Map(s.player.Map); err == nil && found && entry.IsBattleArena() {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotInArena), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "not usable in arena")
				return true
			}
		}
		// CheckCast zone/location leg (Spell::CheckCast, Spell.cpp:5452-5462):
		// the npcbot TYPEID_UNIT arm is vacuous (caster is always the
		// session player) and game masters bypass the whole check
		// (Player::IsGameMaster). Zone/area are the session's tracked
		// values (s.player.Zone / s.areaID, refreshed on movement and
		// teleports), the Go model of Unit::GetZoneAndAreaId. The legs
		// mirror SpellInfo::CheckLocation (SpellInfo.cpp:1505) exactly as
		// on the client path.
		if (s.player.ExtraFlags&playerExtraGMOn) == 0 && (s.player.PlayerFlags&playerFlagGM) == 0 {
			zoneID, areaID := s.player.Zone, s.areaID
			// Area-group leg (SpellInfo::CheckLocation, SpellInfo.cpp:1508-1527):
			// AreaGroupId > 0 requires zone or area membership, else
			// SPELL_FAILED_INCORRECT_AREA. Unknown/missing group data keeps
			// the existing bridge convention (terrain.go) and does not reject.
			if spell.AreaGroupID > 0 {
				if allowed, known, groupErr := s.server.Data.AreaGroupAllows(uint32(spell.AreaGroupID), zoneID, areaID); groupErr == nil && known && !allowed {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedIncorrectArea), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "incorrect area group", "zone", zoneID, "area", areaID)
					return true
				}
			}
			// Raid-instance leg (SpellInfo::CheckLocation, SpellInfo.cpp:1552-1556):
			// SPELL_ATTR6_NOT_IN_RAID_INSTANCE fails on raid maps — and
			// when the map entry is missing, matching the C++ !mapEntry arm.
			if spell.AttributesEx6&spellAttr6NotInRaidInstance != 0 {
				if entry, found, err := s.server.Data.Map(s.player.Map); err != nil || !found || entry.IsRaid() {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotInRaidInstance), true)
					s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "not usable in raid instance")
					return true
				}
			}
			// spell_area DB leg (SpellInfo::CheckLocation, SpellInfo.cpp:1558-1567):
			// when the spell has spell_area rows, at least one must fit the
			// player's zone/area (SpellArea::IsFitToRequirements), else
			// SPELL_FAILED_INCORRECT_AREA.
			if rules, hasRules := s.spellAreaRules(ctx, spellID); hasRules && !s.spellAreaRulesFit(ctx, spellID, rules, zoneID, areaID) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedIncorrectArea), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "incorrect area (spell_area)", "zone", zoneID, "area", areaID)
				return true
			}
			// Battleground-spell special cases (SpellInfo::CheckLocation,
			// SpellInfo.cpp:1569-1631). Player::InBattleground is
			// m_bgData.bgInstanceID != 0 (Player.h:1906), mirrored by
			// s.bgData.InstanceID. A missing Map.dbc entry fails with
			// SPELL_FAILED_INCORRECT_AREA (SpellInfo.cpp:1576/1588/1602/1617),
			// not SPELL_FAILED_REQUIRES_AREA.
			inBattleground := s.bgData.InstanceID != 0
			mapEntry, mapFound, mapErr := s.server.Data.Map(s.player.Map)
			var locationFail uint8
			switch spellID {
			case 23333, 23335: // Warsong Gulch / Silverwing flag
				if !(s.player.Map == 489 && inBattleground) {
					locationFail = spellFailedRequiresArea
				}
			case 34976: // Netherstorm flag
				if !(s.player.Map == 566 && inBattleground) {
					locationFail = spellFailedRequiresArea
				}
			case 2584, 22011, 22012, 42792, 43681, 44535: // spirit heal / dropped-flag spells
				switch {
				case mapErr != nil || !mapFound:
					locationFail = spellFailedIncorrectArea
				case !(zoneID == WGZoneID || (mapEntry.IsBattleground() && inBattleground)):
					locationFail = spellFailedRequiresArea
				}
			case 44521: // Preparation
				switch {
				case mapErr != nil || !mapFound:
					locationFail = spellFailedIncorrectArea
				case !(mapEntry.IsBattleground() && inBattleground):
					locationFail = spellFailedRequiresArea
				}
			case 32724, 32725, 35774, 35775: // arena team spells
				switch {
				case mapErr != nil || !mapFound:
					locationFail = spellFailedIncorrectArea
				case !(mapEntry.IsBattleArena() && inBattleground):
					locationFail = spellFailedRequiresArea
				}
			case 32727: // Arena Preparation
				switch {
				case mapErr != nil || !mapFound:
					locationFail = spellFailedIncorrectArea
				default:
					locationFail = spellFailedRequiresArea
					if mapEntry.IsBattleArena() && inBattleground {
						for i := range s.bgQueues {
							if q := &s.bgQueues[i]; q.Active && q.IsArena && q.InstanceID == s.bgData.InstanceID && q.Status == ArenaStatusWaitJoin {
								locationFail = 0
								break
							}
						}
					}
				}
			}
			if locationFail != 0 {
				// Spell::WriteCastResultInfo (Spell.cpp:3987-4007):
				// SPELL_FAILED_REQUIRES_AREA always appends the
				// uint32 area trailer (0 for every spell but the
				// hardcoded 41617/41619/41618/41620/45373); the
				// book-cast twin already routes through
				// sendCastFailed for this.
				s.sendCastFailed(ctx, castCount, spell, locationFail)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "location check", "zone", zoneID, "area", areaID, "failure", locationFail)
				return true
			}
			// SPELL_ATTR4_CAST_ONLY_IN_OUTLAND, strict leg
			// (SpellInfo::CheckLocation, SpellInfo.cpp:1529-1550): the
			// flyable-area + CanFlyInZone gate, shared with the
			// book-cast twin.
			if !s.checkLocationOutlandStrict(spell, zoneID, areaID) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedIncorrectArea), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "incorrect area (outland only)", "zone", zoneID, "area", areaID)
				return true
			}
		}
		// CheckCast mounted gate (Spell::CheckCast, Spell.cpp:5465-5476):
		// mounted players cannot cast spells lacking
		// SPELL_ATTR0_CASTABLE_WHILE_MOUNTED — flying players fail
		// SPELL_FAILED_NOT_ON_TAXI (65), other mounted players fail
		// SPELL_FAILED_NOT_MOUNTED (64). The
		// TRIGGERED_IGNORE_CASTER_MOUNTED_OR_ON_VEHICLE wrapper is
		// vacuous (item casts are TRIGGERED_NONE); the TYPEID_PLAYER
		// arm is vacuous (caster is always the session player); passive
		// spells are exempt per the !IsPassive() arm. Unit::IsMounted is
		// the UNIT_FLAG_MOUNT unit flag (Unit.h:932), mirrored by
		// unitFlagMount (UNIT_FLAG_MOUNT = 0x08000000, UnitDefines.h:151);
		// IsInFlight is the UNIT_STATE_IN_FLIGHT mirror (s.isInFlight,
		// taxi.go). C++ order: after the zone leg, ahead of spell focus.
		if s.player.UnitFlags&unitFlagMount != 0 && spell.Attributes&spellAttr0CastableWhileMounted == 0 && spell.Attributes&spellAttr0Passive == 0 {
			reason := spellFailedNotMounted
			if s.isInFlight() {
				reason = spellFailedNotOnTaxi
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, reason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "mounted cast blocked", "reason_code", reason)
			return true
		}
		// CheckCast spell-focus arm (Spell::CheckCast, Spell.cpp:5479-5481):
		// spells carrying a spell-focus requirement fail
		// SPELL_FAILED_REQUIRES_SPELL_FOCUS (102) when no matching focus
		// gameobject is in range (SearchSpellFocus). C++ order: after the
		// mounted gate, before CheckItems.
		if spell.RequiresSpellFocus != 0 && !s.spellFocusFound(ctx, spell) {
			s.sendCastFailed(ctx, castCount, spell, spellFailedRequiresSpellFocus)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "no spell focus object in range", "focus", spell.RequiresSpellFocus)
			return true
		}
		// Spell::CheckCast cooldown block (Spell.cpp:5187-5221) on the
		// m_CastItem path: SpellHistory::IsReady/HasCooldown
		// (SpellHistory.cpp:190-200/473-487) fails with
		// SPELL_FAILED_NOT_READY when the spell or its category is
		// cooling down. The category arm reads the single
		// _categoryCooldowns holder (playerCategoryCooldownBlocked:
		// EraseCooldown, SpellHistory.h:140-144, erases the category
		// entry when the holder spell's entry is erased) — and the
		// category itself resolves through GetCooldownDurations
		// (SpellHistory.cpp:641-670): the item template's spell-slot
		// SpellCategory wins when the slot matches this spell, the DBC
		// category applies only when no item cooldown is found
		// (spellCooldownDurationsForItem). Runs after
		// the Eluna hooks, matching C++ SpellHandler.cpp order (OnItemUse
		// at SpellHandler.cpp:176 precedes the cast and its CheckCast).
		nowMs := time.Now().UnixMilli()
		for _, cd := range s.player.Cooldowns {
			if cd.Spell == spellID && cd.End > nowMs {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell on cooldown")
				return true
			}
		}
		if _, _, categoryID := s.server.spellCooldownDurationsForItem(ctx, spell, uint32(itemEntry)); categoryID != 0 && s.playerCategoryCooldownBlocked(categoryID, nowMs) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "category cooldown active", "category", categoryID)
			return true
		}
		// Spell::CheckCast potion leg (Spell.cpp:5195-5198): with a
		// banked m_lastPotionId (set at SendSpellCooldown above), a
		// further potion (Item::IsPotion, Item.h:177) or
		// cooldown-started-on-event spell
		// (SpellInfo::IsCooldownStartedOnEvent, SpellInfo.cpp:1159)
		// item cast fails SPELL_FAILED_NOT_READY. C++ runs this in
		// Spell::CheckCast with m_CastItem set; Go's item casts never
		// pass through handleCastSpell's gates, so the arm lives on
		// the m_CastItem path here. The !IsIgnoringCooldowns() arm is
		// vacuous: handleUseItem serves only client CMSG_USE_ITEM
		// casts, never triggered ones.
		if s.lastPotionId != 0 && (s.server.isPotionItem(ctx, uint32(itemEntry)) || s.server.spellIsCooldownStartedOnEvent(spell)) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
			return true
		}
		// Cast-item charge arm of Spell::CheckItems (Spell.cpp:6690-6696):
		// a template spell slot carrying charges whose instance charges
		// read 0 rejects the cast with SPELL_FAILED_NO_CHARGES_REMAIN
		// before SMSG_SPELL_START. Runs ahead of the consumable arm,
		// matching C++ CheckItems relative order.
		if !s.checkCastItemCharges(ctx, dbItemGUID, itemEntry) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedNoChargesRemain), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "no charges remain")
			return true
		}
		// Consumable full-health/full-power arm of Spell::CheckItems
		// (Spell.cpp:6707-6756): when the cast item is a consumable and
		// the spell targets a unit, effects are tried in order — the
		// first HEAL effect against a non-full-health target or
		// ENERGIZE effect against a non-full power target clears the
		// pending failure (the Rejuvenation Potion pattern), while an
		// effect that finds a full target only sets the failure reason
		// and continues. TARGET_UNIT_PET effects are skipped: there the
		// C++ target is the caster, not the pet. Vitals come from the
		// target's session or creature motion; an unreadable target
		// skips the arm. Runs before SMSG_SPELL_START, matching C++
		// CheckCast order (CheckItems precedes prepare's START).
		if tplOK && itemClass == itemClassConsumable && target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.UnitGUID != 0 {
			if health, maxHealth, powers, maxPowers, ok := s.consumableTargetVitals(target.UnitGUID); ok {
				failReason := uint8(0)
				for _, eff := range spell.Effects {
					if eff.ImplicitTargetA == spellImplicitTargetUnitPet {
						continue
					}
					if eff.Effect == spellEffectHeal {
						if health >= maxHealth {
							failReason = spellFailedAlreadyAtFullHealth
							continue
						}
						failReason = 0
						break
					}
					if eff.Effect == spellEffectEnergize {
						if eff.MiscValue < 0 || eff.MiscValue >= 7 /* MAX_POWERS (SharedDefines.h:302) */ {
							failReason = spellFailedAlreadyAtFullPower
							continue
						}
						power := int(eff.MiscValue)
						if powers[power] >= maxPowers[power] {
							failReason = spellFailedAlreadyAtFullPower
							continue
						}
						failReason = 0
						break
					}
				}
				if failReason != 0 {
					_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
					s.debug("spell cast rejected", "account", s.accountName, "spell", spellID, "reason", "consumable target at full health/power", "failReason", failReason)
					return true
				}
			}
		}
		// Target-item arm of Spell::CheckItems (Spell.cpp:6748-6754) on the
		// m_CastItem path: an item target that no longer resolves fails
		// with SPELL_FAILED_ITEM_GONE; one that does not fit the spell
		// fails with SPELL_FAILED_EQUIPPED_ITEM_CLASS. Runs after the
		// consumable arm and before the reagent block, matching C++
		// CheckItems relative order.
		if failReason := s.checkItemTargetCast(ctx, spell, target); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "item target requirements not met", "failReason", failReason)
			return true
		}
		// Equipped-item requirement arm of Spell::CheckItems
		// (Spell.cpp:6769-6774) on the m_CastItem path: runs right after
		// the item-target arm and before the reagent block, matching C++
		// CheckItems relative order. Like the client-cast path this is
		// the merged bridge (the general HasItemFitToSpellRequirements
		// arm plus the tail weapon block at Spell.cpp:7202-7237, which C++
		// runs after the effect loop — all failures share
		// SPELL_FAILED_EQUIPPED_ITEM_CLASS).
		if failReason, ok := s.checkSpellEquippedItemRequirements(ctx, spell); !ok {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "equipped item requirements not met", "failReason", failReason)
			return true
		}
		// Reagent sufficiency arm of Spell::CheckItems (Spell.cpp:6777-6818)
		// on the m_CastItem path: item casts are TRIGGERED_NONE, so the
		// triggered-flag arm is vacuous and checkReagents reduces to
		// !Player::CanNoReagentCast, forced on by a non-owned trade-item
		// target (Spell.cpp:6781-6784) — unless the cast item's template
		// carries ITEM_FLAG_NO_REAGENT_COST (ItemTemplate.h:180). C++
		// fails SPELL_FAILED_REAGENTS before the cast; Go's completion
		// path only destroyed what was present, so the cast must fail
		// here. Runs before SMSG_SPELL_START like the other CheckCast
		// gates on this path.
		// The used item's template (m_CastItem->GetTemplate(), Spell.cpp):
		// the NO_REAGENT_COST skip and the ENCHANT_ITEM /
		// ENCHANT_ITEM_TEMPORARY m_CastItem arms below read it.
		var castItemInfo *itemStoreTemplateInfo
		if tplInfo, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(itemEntry)); ok {
			castItemInfo = &tplInfo
		}
		skipReagents := castItemInfo != nil && castItemInfo.Flags&itemFlagNoReagentCost != 0
		checkReagents := !s.canNoReagentCast(spell)
		if !checkReagents && s.tradeItemTargetCast(target) {
			checkReagents = true
		}
		if !skipReagents && checkReagents && !s.hasSpellReagents(ctx, spell, rawItemGUID, uint32(itemEntry)) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailedParams(castCount, spellID, spellFailedReagents, s.firstMissingSpellReagent(ctx, spell, rawItemGUID, uint32(itemEntry))), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "missing reagents")
			return true
		}
		// Totem item/category arm of Spell::CheckItems (Spell.cpp:6823-6857)
		// on the m_CastItem path: runs right after the reagent arm,
		// matching C++ CheckItems relative order. Like the reagent arm it
		// sits inside the "do not take reagents" gate (Spell.cpp:6777-6858):
		// skipped when the cast item carries ITEM_FLAG_NO_REAGENT_COST.
		if !skipReagents {
			if failReason := s.checkSpellTotemRequirements(ctx, spell); failReason != 0 {
				// WriteCastResultInfo (Spell.cpp:4047-4093) appends the
				// totem ids / totem-category ids for SPELL_FAILED_TOTEMS /
				// SPELL_FAILED_TOTEM_CATEGORY — the book-cast path already
				// routes through sendCastFailed for this.
				s.sendCastFailed(ctx, castCount, spell, failReason)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "totem requirements not met", "failReason", failReason)
				return true
			}
		}
		// Spell-effect special checks of Spell::CheckItems
		// (Spell.cpp:6862-7198) on the m_CastItem path: C++ runs the whole
		// loop for item casts (item casts are TRIGGERED_NONE, so only the
		// CREATE_ITEM !IsTriggered() arm is cast-type sensitive and it
		// applies). Run right after the totem block, matching C++
		// CheckItems relative order (totem 6821-6857 → effects 6862+).
		// Enchanting scrolls (ENCHANT_ITEM) and wizard oils
		// (ENCHANT_ITEM_TEMPORARY) are the live item-path cases; the
		// ENCHANT_ITEM_TEMPORARY m_CastItem × MaxLevel gates are wired
		// here via the used item's template.
		if failReason := s.checkSpellCreateItemCast(ctx, spell, target); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "created-item requirements not met", "failReason", failReason)
			return true
		}
		if failReason := s.checkSpellEnchantItemCast(ctx, spell, target, castItemInfo); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "enchant requirements not met", "failReason", failReason)
			return true
		}
		if failReason := s.checkSpellEnchantItemTemporaryCast(ctx, spell, target, castItemInfo); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "temporary-enchant requirements not met", "failReason", failReason)
			return true
		}
		if failReason := s.checkSpellDisenchantCast(ctx, spell, target); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "disenchant requirements not met", "failReason", failReason)
			return true
		}
		if failReason, needMoreEntry := s.checkSpellProspectMillingCast(ctx, spell, target); failReason != 0 {
			if failReason == spellFailedNeedMoreItems {
				// WriteCastResultInfo (Spell.cpp:4114-4123): param1 = item
				// entry, param2 = 5.
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailedParams(castCount, spellID, failReason, needMoreEntry, 5), true)
			} else {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			}
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "prospecting/milling requirements not met", "failReason", failReason)
			return true
		}
		if failReason := s.checkSpellRangedWeaponCast(ctx, spell); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "ranged weapon requirements not met", "failReason", failReason)
			return true
		}
		if failReason := s.checkSpellCreateManaGemCast(ctx, spell); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "mana gem at max charges", "failReason", failReason)
			return true
		}
		// CheckRange arms (Spell::CheckCast, Spell.cpp:5496-5499): the
		// TRIGGERED_NONE item prepare runs CheckCast(true) too
		// (Spell::prepare, Spell.cpp:3096 via Player::CastItemUseSpell,
		// Player.cpp:8232), so item casts check range exactly like
		// client-initiated casts — after the CheckItems block, before
		// CheckPower. CheckPower is vacuous here: m_CastItem
		// short-circuits it (Spell.cpp:6645) and Spell::prepare zeroes
		// m_powerCost on the item path (Spell.cpp:3091), so neither the
		// POWER_HEALTH arm nor the power-amount arm can fire.
		if target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.Flags&protocol.SpellTargetFlagGameObject == 0 && target.UnitGUID != 0 && target.UnitGUID != s.playerGUID {
			if tgt, ok := s.getCombatTarget(ctx, target.UnitGUID); ok {
				if rangeEntry, ok, _ := s.server.Data.SpellRange(spell.RangeIndex); ok {
					// DBC-driven range check (TC Spell::CheckRange,
					// strict=true): the GetMinMaxRange reach / REQ_AMMO /
					// spellmod terms apply here exactly as at completion.
					minRange, maxRange := s.spellRangeBounds(ctx, spell, rangeEntry, true, float64(tgt.CombatReach), true, false, s.spellRangeTargetMoving(target.UnitGUID), uint16(target.UnitGUID>>48) == 0, s.spellRangeTargetHostile(target.UnitGUID, tgt))
					dist := distance3D(s.player.X, s.player.Y, s.player.Z, tgt.X, tgt.Y, tgt.Z)
					if maxRange > 0 && dist > maxRange {
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOutOfRange), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "out of range", "dist", dist, "max", maxRange)
						return true
					}
					if minRange > 0 && dist < minRange {
						// Spell::CheckRange (Spell.cpp:6567-6569): min-range
						// violations fail with SPELL_FAILED_OUT_OF_RANGE, not
						// TOO_CLOSE — this item-cast arm never emits
						// SPELL_FAILED_TOO_CLOSE (sole emitter is the 49576
						// Death Grip Initial gauntlet leg).
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedOutOfRange), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "too close", "dist", dist, "min", minRange)
						return true
					}
				}
				// Caster facing requirement (Spell::CheckRange,
				// Spell.cpp:6559-6560): with SPELL_FACING_FLAG_INFRONT
				// the target must be within the caster's 180-degree
				// frontal hemisphere — C++ calls HasInArc(M_PI), which
				// with the default border of 2.0 spans +/-pi/2
				// (Position.cpp:120-136). Reports
				// SPELL_FAILED_UNIT_NOT_INFRONT = 134.
				if spell.FacingCasterFlags&SpellFacingFlagInfront != 0 {
					if !hasInArc(s.player.Orientation, s.player.X, s.player.Y, tgt.X, tgt.Y, math.Pi) {
						_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedUnitNotInFront), true)
						s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "target not in front")
						return true
					}
				}
			}
		}
		// Gameobject-target leg (Spell::CheckRange, Spell.cpp:6565-6569):
		// sits between the unit-target and dest legs in C++ order. A GO
		// target outside interact distance fails SPELL_FAILED_OUT_OF_RANGE.
		if failCode := s.validateSpellGORange(ctx, spell, target); failCode != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failCode), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "go out of range", "code", failCode)
			return true
		}
		// Dest range arm (Spell::CheckRange, Spell.cpp:6571-6578): the
		// strict CheckCast(true) recheck (Spell::prepare, Spell.cpp:3096),
		// so no tolerance applies. Implicit dest targets (filled by
		// SetTargetMap) have no Go model at cast time — only the explicit
		// wire dest is checked.
		if failCode := s.validateSpellDestRange(ctx, spell, target, true); failCode != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failCode), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "dest out of range", "code", failCode)
			return true
		}
		// CheckCasterAuras (Spell::CheckCast, Spell.cpp:5509) on the
		// m_CastItem path: item casts are TRIGGERED_NONE (no
		// TRIGGERED_IGNORE_CASTER_AURAS), so the caster's UNIT_FIELD_FLAGS
		// CC state gates the cast exactly like client-initiated casts —
		// stunned/silenced/pacified/fleeing/confused fail unless the spell
		// is immune to caster auras (ATTR6), usable while in that CC state
		// (ATTR5 mechanic-mask check, incl. the Pain Suppression glyph
		// carve-out), or cancels the preventing aura effects. A set
		// mechanic converts to SPELL_FAILED_PREVENTED_BY_MECHANIC with the
		// mechanic as the extended packet param (WriteCastResultInfo,
		// Spell.cpp:4102-4107). C++ order places this right after CheckPower
		// (5502 — vacuous on this path: prepare zeroes m_powerCost for item
		// casts, Spell.cpp:3091) and before the script hook (5515).
		if result, mechanic := s.checkCasterAuras(spell); result != 0 {
			payload := buildCastFailed(castCount, spellID, result)
			if result == spellFailedPreventedByMechanic {
				payload = buildCastFailedParams(castCount, spellID, result, mechanic)
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), payload, true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "caster aura state", "failure", result, "mechanic", mechanic)
			return true
		}
		// CallScriptCheckCastHandlers (Spell.cpp:5515) runs between
		// CheckCasterAuras and the dispel arm: the first non-OK script
		// result fails the cast. A SPELL_FAILED_CUSTOM_ERROR failure
		// carries its custom-error id (WriteCastResultInfo,
		// Spell.cpp:3974) via buildCastFailedParams. Item casts are
		// TRIGGERED_NONE prepares (Player::CastItemUseSpell,
		// Player.cpp:8232), so the hook fires here too — the book of
		// glyph mastery (64323, LEARNED_EVERYTHING) and gift of the
		// harvester (52481, TOO_MANY_GHOULS) gates live on this path.
		if failure, customError := s.fireSpellCheckCast(ctx, spellID, spell, target); failure != 0 {
			if failure == spellFailedCustomError {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailedParams(castCount, spellID, failure, customError), true)
			} else {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
			}
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "OnCheckCast script hook", "failure", failure)
			return true
		}
		// Dispel pre-check (Spell::CheckCast, Spell.cpp:5513-5560): a spell
		// whose effects are all SPELL_EFFECT_DISPEL (no non-dispel
		// effects, no area-targeted dispel, and a nonzero dispel mask)
		// fails SPELL_FAILED_NOTHING_TO_DISPEL when the unit target has
		// no dispellable auras. Item casts are TRIGGERED_NONE, so the
		// !IsTriggered() arm applies. The CallScriptCheckCastHandlers
		// arm between CheckCasterAuras and this one (Spell.cpp:5515)
		// fires just above. C++ keys on
		// m_targets.GetUnitTarget() — the adopted wire unit here, exactly
		// like the client path's checkDispelPreCast.
		if failReason := s.checkDispelPreCast(spell, target.UnitGUID); failReason != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failReason), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "nothing to dispel")
			return true
		}
		// CheckCast per-effect loops (Spell.cpp:5565-6147): C++ reports the
		// first failure in effect-index order — the Effect switch first, then
		// the ApplyAuraName switch — so both loops run in effect-index order
		// here, not the fixed type order the twins used to run in (a spell
		// with eff0 charge and eff1 learn failing both now reports the charge
		// failure, as C++ does). The aura-bounced recheck interleaves inside
		// the aura loop (Spell.cpp:6155-6162). The mana-leech arm takes
		// castItem (its power-type leg is skipped for item casts,
		// Spell.cpp:6142-6143).
		for i := range spell.Effects {
			if failure, reason := s.checkCastEffectAt(ctx, spell, i, target, spellID, target.UnitGUID, checkCastPerEffectOptions{castItem: true}); failure != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", reason, "failure", failure)
				return true
			}
		}
		itemApproximateMask, itemNonAuraMask := checkCastAuraMasks(spell)
		for i := range spell.Effects {
			if failure, reason := s.checkCastAuraAt(ctx, spell, i, target, checkCastPerEffectOptions{castItem: true}); failure != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", reason, "failure", failure)
				return true
			}
			if failure := s.checkAuraBouncedCastAt(spell, i, target, itemApproximateMask, itemNonAuraMask); failure != 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "aura-bounced validation", "failure", failure)
				return true
			}
		}
		if failure := s.checkTradeSlotCast(target, true); failure != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "trade-slot validation", "failure", failure)
			return true
		}
		if failure := s.checkComboPointsCast(spell, target); failure != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, failure), true)
			s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "combo-point validation", "failure", failure)
			return true
		}
		// Spell::prepare disabled-spell gate (Spell.cpp:3074-3080) via
		// DisableMgr::IsDisabledFor(DISABLE_TYPE_SPELL, id, caster):
		// item casts are TRIGGERED_NONE prepares
		// (Player::CastItemUseSpell, Player.cpp:8232), so the gate
		// applies here too, ahead of the in-progress gate.
		if s.spellDisabledForCaster(ctx, spellID) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedSpellUnavailable), true)
			s.debug("spell cast rejected", "account", s.accountName, "spell", spellID, "reason", "spell disabled", "failure", spellFailedSpellUnavailable)
			return true
		}
		// Spell::prepare server-side gate (Spell.cpp:3082-3087): a
		// cast-bar cast already in progress blocks the item cast with
		// SPELL_FAILED_SPELL_IN_PROGRESS (105). The TRIGGERED_NONE
		// item prepare carries no TRIGGERED_IGNORE_CAST_IN_PROGRESS,
		// so the gate is live on this path; the auto-shot exception
		// rides the same helper as the client cast path.
		if s.genericCastInProgress() && !s.autoShotNonBlockingCast(spellID) {
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, 105), true) // SPELL_FAILED_SPELL_IN_PROGRESS = 105
			s.debug("spell cast rejected", "account", s.accountName, "spell", spellID, "reason", "another spell cast is in progress")
			return true
		}
		// Spell::CheckCast GCD arm (Spell.cpp:5227-5228): the
		// TRIGGERED_NONE item prepare runs the strict CheckCast, so an
		// active global cooldown fails the cast with
		// SPELL_FAILED_NOT_READY (SPELL_FAILED_DONT_REPORT for
		// DISABLED_WHILE_ACTIVE spells), ahead of SMSG_SPELL_START —
		// matching C++ CheckCast-before-START order.
		if s.isGCDActive(spell) {
			reason := spellFailedNotReady
			if spell.Attributes&spellAttr0DisabledWhileActive != 0 {
				reason = spellFailedDontReport
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, reason), true)
			s.debug("spell cast rejected", "account", s.accountName, "spell", spellID, "reason", "global cooldown active")
			return true
		}
		// Spell::prepare (Spell.cpp:3114-3121): cast time is calculated
		// after the first CheckCast pass (the C++ comment's charge-count
		// rationale), and item casts run the same CalcCastTime as client
		// casts (Player::CastItemUseSpell builds a TRIGGERED_NONE Spell).
		// The old raw DBC read missed the haste/spellmod/REQ_AMMO legs,
		// so this rides calculateSpellCastTime like the client path.
		// The begin/endSpellModTaking window is the same prepare-time
		// per-cast registry as the client path (spells.go): the PCT
		// global-cooldown gate (Backdraft, Player.cpp:21328-21337) reads
		// the cast-time leg's m_appliedMods registration.
		s.beginSpellModTaking()
		castTime := s.calculateSpellCastTime(spell)
		// Spell::prepare (Spell.cpp:3119-3124): .cheat casttime forces
		// m_casttime to 0 (GetCommandStatus(CHEAT_CASTTIME),
		// Player.h:982); the client path arms it at spells.go:3512 and
		// the item path is a player cast too (s.player non-nil by the
		// entry guard above).
		if s.player.ActiveCheats&cheatCasttime != 0 {
			castTime = 0
		}
		// Spell::prepare (Spell.cpp:3138-3150): channeled spells and spells
		// with cast time cannot start while moving, unless the channel
		// allows movement (SpellInfo::IsMoveAllowedChannel,
		// SpellInfo.cpp:1229-1232). The charmed-by-creature trust arm is
		// vacuous (no player-charmer model); the TYPEID_PLAYER arm is
		// vacuous on this player-cast path.
		if (isChanneledSpell(spell) || castTime > 0) && s.isMoving && spell.InterruptFlags&spellInterruptFlagMovement != 0 {
			if castTime > 0 || !spellIsMoveAllowedChannel(spell) {
				_ = s.write(uint16(protocol.OpcodeSMSG_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedMoving), true)
				s.debug("item cast rejected", "account", s.accountName, "spell", spellID, "reason", "casting while moving")
				s.endSpellModTaking() // close the prepare-time registry (opened above)
				return true
			}
		}
		// Spell::prepare (Spell.cpp:3155-3172): stealth breaks at cast
		// start. Item casts are TRIGGERED_NONE
		// (Player::CastItemUseSpell, Player.cpp:8232), so the
		// TRIGGERED_IGNORE_AURA_INTERRUPT_FLAGS sub-arm is vacuous and
		// the gate reduces to IsBreakingStealth()
		// (SpellInfo.cpp:1244-1247) == !SPELL_ATTR1_NOT_BREAK_STEALTH.
		if spell.AttributesEx&spellAttr1NotBreakStealth == 0 {
			s.removeAurasWithInterruptFlags(auraInterruptFlagCast)
			for _, eff := range spell.Effects {
				if spellEffectTargetsUnit(eff.Effect) {
					s.removeAurasWithInterruptFlags(auraInterruptFlagSpellAttack)
					break
				}
			}
		}
		// Unit::SetCurrentCastSpell (Unit.cpp:3064-3090), called from
		// Spell::prepare (Spell.cpp:3174) before SendSpellStart:
		// registering the new cast breaks the other containers. The
		// in-progress gate above already rejected while a cast-bar cast
		// runs, so interruptCurrentCast is the same-container break and a
		// no-op except in the Auto-Shot exception path (skipped here); a
		// generic cast breaks the active channel ("generic spells always
		// break channeled not delayed spells") and any autorepeat that is
		// not Auto Shot. Item casts are never Auto Shot (75) or
		// next-swing spells in practice, but the arms are structural like
		// the client path (spells.go:3469-3499); the item path has no
		// CURRENT_MELEE_SPELL slot, so a hypothetical next-swing item
		// spell stays a documented delta.
		nextSwing := isNextMeleeSwingSpell(spell)
		if spellID != 75 && !nextSwing {
			s.interruptCurrentCast()
			s.interruptCurrentChannel()
			s.cancelFishingBobber()
		}
		if s.autoRepeatSpell != 0 && s.autoRepeatSpell != 75 && !nextSwing {
			s.autoRepeatSpell = 0
			s.autoRepeatTarget = 0
		}
		// Spell::SendSpellStart (Spell.cpp:4253-4259): item casts carry the
		// cast item's GUID as CasterGUID (0x4000 high bits on the wire;
		// castItemGUID is the raw instance guid) with the player as
		// CasterUnit; flags/powers follow the same arms as the client path.
		itemGUID := rawItemGUID | (uint64(0x4000) << 48)
		schoolMask, mechanicMask := s.playerSpellImmunityMasks()
		startFlags := spellStartCastFlags(spell, schoolMask, mechanicMask)
		if err := s.sendSpellStart(protocol.BuildSpellStartWithPower(itemGUID, s.playerGUID, castCount, spellID, startFlags, castTime, s.startDestTarget(ctx, spell, startSrcTarget(spell, target, packetHasSrc, s.player.X, s.player.Y, s.player.Z), packetHasDst, wireObjectGUID), s.spellStartRemainingPower(spell, startFlags), s.spellStartAmmoData(ctx, startFlags), spellStartImmunities(schoolMask, mechanicMask))); err != nil {
			s.endSpellModTaking() // close the prepare-time registry (opened above)
			return false
		}
		// Spell::prepare (Spell.cpp:3188-3196) sends SMSG_SPELL_START
		// before TriggerGlobalCooldown: item casts are TRIGGERED_NONE
		// prepares (Player::CastItemUseSpell, Player.cpp:8232), so they
		// set the category GCD exactly like client-initiated casts.
		s.triggerGlobalCooldown(spell)
		s.endSpellModTaking() // prepare-time registry closes after the GCD fold
		if castTime > 0 {
			// Spell::prepare (Spell.cpp:3174) registers the new cast via
			// Unit::SetCurrentCastSpell; the CURRENT_GENERIC_SPELL slot
			// is what the SPELL_IN_PROGRESS gate (Spell.cpp:3082-3087)
			// and the interrupt/pushback legs read. The item path never
			// registered, so a cast-time item cast neither blocked
			// follow-up casts nor honoured interrupts mid-bar (the old
			// AfterFunc fired unconditionally). The closure mirrors the
			// client path (spells.go:3595-3611): a cancelled or replaced
			// cast never fires, and finishSpellCast claims and clears
			// the slot.
			// Same prepare-time seed snapshot as the client cast-bar path
			// (spells.go): Spell::prepare (Spell.cpp:3039) ran
			// InitExplicitTargets once, and _cast (Spell.cpp:3410)
			// never re-runs it, so stamp the seed into the in-flight
			// target here instead of live-resolving it at completion.
			// Parse-time packetHasDst gates the stamp; the START build
			// above already ran, so this copy cannot change it.
			castTarget := target
			if !packetHasDst {
				if sx, sy, sz, seeded := s.sessionInitExplicitSeed(ctx, spell, wireObjectGUID); seeded {
					castTarget.Flags |= protocol.SpellTargetFlagDestLocation
					castTarget.Destination = protocol.SpellTargetLocation{X: sx, Y: sy, Z: sz}
					s.stampSeedDestTransport(&castTarget, wireObjectGUID)
				}
			}
			// Src seed snapshot, mirroring the dest stamp above and the
			// client cast-bar path (spells.go): InitExplicit SetSrc
			// (Spell.cpp:724-727) freezes the caster position at prepare
			// when the mask needs SOURCE_LOCATION and the packet carries
			// no src; _cast (Spell.cpp:3410) re-sets src only through
			// the 22 arm, so a non-22 seed stays prepare-time. Excluded
			// for packet src (frozen in the target copy); for 22 spells
			// finalize's 22 arm overwrites with the live caster pos
			// and the resolver clears the stamp for post-22 traj arms.
			if !packetHasSrc && spellExplicitSourceLocationNeeded(spell) {
				castTarget.Flags |= protocol.SpellTargetFlagSourceLocation
				castTarget.Source = protocol.SpellTargetLocation{X: s.player.X, Y: s.player.Y, Z: s.player.Z}
				s.seedSrcTransport(&castTarget)
			}
			// Traj Read-seed snapshot, mirroring the client cast-bar
			// stamp (spells.go): for a no-explicit-src-need traj spell
			// Read (Spell.cpp:147-155) seeds m_src at packet-read time
			// and RemoveSrc (Spell.cpp:388-391) clears only the flag,
			// so the traj arm and delay leg read the seed, not the live
			// caster at completion. It rides ReadSrc, never
			// Source/Flags, so finalize still clears the GO flag and
			// the mid-bar missile-trajectory gate is unchanged; 22
			// spells are stamped too, gated by the resolver's
			// 22-before-traj order tracking.
			if spellHasTrajTarget(spell) && !spellExplicitSourceLocationNeeded(spell) {
				castTarget.HasReadSrc = true
				if packetHasSrc {
					castTarget.ReadSrc = target.Source
				} else {
					// Read's no-packet-src seed is the caster position
					// only when the caster rides nothing; on a
					// transport/vehicle it seeds GUID+offset and the
					// position stays the SpellDestination default
					// (0,0,0) — readSeedSrcPosition (spells.go),
					// bug-compatible with Spell.cpp:147-155.
					castTarget.ReadSrc = s.readSeedSrcPosition()
				}
			}
			s.castMu.Lock()
			castState := &activeCastState{
				CastID:               castCount,
				SpellID:              spellID,
				StartAt:              time.Now(),
				CastTimeMs:           castTime,
				InterruptFlg:         spell.InterruptFlags,
				Target:               castTarget,
				SelectionOrientation: s.player.Orientation,
				// Spell::prepare (Spell.cpp:3093) zeroes m_powerCost for
				// item casts; the completion power arms are gated on the
				// cast-item marker anyway, so the frozen 0 only
				// documents that C++ never charges an item cast.
				PowerCost:       0,
				PowerCostFrozen: true,
			}
			castState.Timer = time.AfterFunc(time.Duration(castTime)*time.Millisecond, func() {
				s.castMu.Lock()
				// The cast must still be the active one: if it was
				// interrupted, activeCast is nil (or a different cast),
				// and the spell must not fire. Checking Cancelled alone
				// is insufficient because of the race between the timer
				// firing and the interrupt acquiring the lock.
				if castState.Cancelled || s.activeCast != castState {
					s.castMu.Unlock()
					return
				}
				// Re-read the target under the lock: the completion
				// closure sees the in-flight SpellCastTargets
				// (m_targets), as on the client path.
				target := castState.Target
				s.castMu.Unlock()
				s.finishSpellCast(context.Background(), castCount, spellID, spell, target, wireObjectGUID, rawItemGUID, uint32(itemEntry), nil)
			})
			s.activeCast = castState
			s.castMu.Unlock()
		} else {
			s.finishSpellCast(ctx, castCount, spellID, spell, target, wireObjectGUID, rawItemGUID, uint32(itemEntry), nil)
		}
	}

	// Spell::TakeCastItem (Spell.cpp:4711-4781) runs at cast COMPLETION,
	// not here: on the immediate branch C++ spends the charge after
	// _handle_finish_phase (Spell.cpp:3616-3619), and on the delayed branch
	// at delay start after SendSpellGo (Spell.cpp:3473-3479) — an
	// interrupted or failed cast never reaches either point. The spend
	// lives in finishSpellCast's completion sites (spells.go) via
	// spendCastItemCharges; the CheckItems no-charges pre-check above stays
	// at prepare, matching C++ CheckCast order.
	// There is no C++ counterpart to a cast-start consumable decrement:
	// charge-less consumables are consumed through the reagent arm
	// (their spell lists the item itself as a reagent) in takeSpellReagents
	// at completion.
	return true
}

func (s *session) inventoryBagKey(ctx context.Context, bag uint8) (int64, bool) {
	if bag == 0 || bag == invSlotBag0 {
		return 0, true
	}
	actualSlot := bag
	if bag >= 1 && bag <= 4 {
		actualSlot = 18 + bag // 19..22
	} else if bag >= 5 && bag <= 11 {
		actualSlot = 62 + bag // 67..73
	} else if (bag < invSlotBagStart || bag >= invSlotBagEnd) && (bag < 67 || bag > 73) {
		return 0, false
	}
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, false
	}
	var itemGUID int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, actualSlot).Scan(&itemGUID)
	return itemGUID, err == nil && itemGUID != 0
}

func (s *session) inventoryItemAt(ctx context.Context, bag, slot uint8) (int64, int64, int64, error) {
	bagKey, ok := s.inventoryBagKey(ctx, bag)
	if !ok {
		return 0, 0, 0, sql.ErrNoRows
	}
	var itemGUID, itemEntry, count int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry, ii.count
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, s.playerGUID, bagKey, slot).Scan(&itemGUID, &itemEntry, &count)
	return itemGUID, itemEntry, count, err
}

func (s *session) handleSplitItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 9 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	srcBag, err := reader.ReadU8()
	if err != nil {
		return true
	}
	srcSlot, err := reader.ReadU8()
	if err != nil {
		return true
	}
	dstBag, err := reader.ReadU8()
	if err != nil {
		return true
	}
	dstSlot, err := reader.ReadU8()
	if err != nil {
		return true
	}
	count, err := reader.ReadU32()
	if err != nil || count == 0 || (srcBag == dstBag && srcSlot == dstSlot) {
		return true
	}
	srcGUID, srcEntry, srcCount, err := s.inventoryItemAt(ctx, srcBag, srcSlot)
	if err != nil || srcGUID == 0 {
		// Player::SplitItem (Player.cpp:13039-43): a missing source item
		// answers EQUIP_ERR_ITEM_NOT_FOUND (the handler's IsValidPos arm,
		// ItemHandler.cpp:58-62, uses the same error for an invalid source
		// position).
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	// Player::SplitItem (Player.cpp:13047): an item whose loot was generated
	// (Item::m_lootGenerated) cannot be split — the split would strand the
	// stored remainder on the wrong stack. Go tracks generation per
	// container instance GUID (generatedContainerLoot).
	if s.server.containerLootGenerated(uint64(srcGUID)) {
		s.sendEquipError(equipErrCouldntSplitItems, uint64(srcGUID))
		return true
	}
	// Player::SplitItem (Player.cpp:13052-62): splitting the whole stack or
	// more than the stack holds is answered, not dropped — and these arms
	// run BEFORE the trade-window arm (Player.cpp:13065-70).
	if count == uint32(srcCount) {
		s.sendEquipError(equipErrCouldntSplitItems, uint64(srcGUID))
		return true
	}
	if count > uint32(srcCount) {
		s.sendEquipError(equipErrTriedToSplitMoreThanCount, uint64(srcGUID))
		return true
	}
	// Player::SplitItem (Player.cpp:13065-70): an item parked in the trade
	// window cannot be split (packet spoofing — silent return).
	if s.trade != nil {
		for _, slot := range s.trade.Items {
			if slot.ItemGUID == uint64(srcGUID) {
				return true
			}
		}
	}
	dstKey, ok := s.inventoryBagKey(ctx, dstBag)
	if !ok {
		// ItemHandler.cpp HandleSplitItemOpcode: IsValidPos(dstbag, dstslot,
		// false) answers EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT — not a silent
		// return (same arm as the autostore handler below).
		s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcGUID))
		return true
	}
	// Player::IsValidPos(dstbag, dstslot, false) (Player.cpp:10185-10231):
	// interior slots must fit the bag's ContainerSlots, NULL_SLOT (255)
	// autostores, and bag-0 slots outside the equipment/bag/backpack/
	// keyring/bank ranges are rejected by the handler
	// (ItemHandler.cpp:64-68) before Player::SplitItem runs.
	if dstKey == 0 {
		if dstSlot == 255 {
			refs := s.collectFreeInventorySlotsForItem(ctx, s.playerGUID, 1, uint32(srcEntry))
			if len(refs) == 0 {
				s.sendEquipError(equipErrInvFull, uint64(srcGUID))
				return true
			}
			dstKey, dstSlot = refs[0].bagKey, refs[0].slot
		} else {
			valid := dstSlot < equipSlotEnd ||
				(dstSlot >= invSlotBagStart && dstSlot < invSlotBagEnd) ||
				(dstSlot >= invSlotItemStart && dstSlot < invSlotItemEnd) ||
				(dstSlot >= 39 && dstSlot < 67) ||
				(dstSlot >= 67 && dstSlot < 74) ||
				(dstSlot >= invSlotKeyringStart && dstSlot < invSlotKeyringEnd)
			if !valid {
				s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcGUID))
				return true
			}
			if dstSlot < equipSlotEnd {
				// Player::SplitItem (Player.cpp:13115-13126): an equipment
				// destination runs CanEquipItem — the slot must fit the item.
				var invType int64
				if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
					_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(InventoryType, 0) FROM item_template WHERE entry = ? LIMIT 1", srcEntry).Scan(&invType)
				}
				if !s.isSlotValidForItem(uint8(invType), dstSlot) {
					s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcGUID))
					return true
				}
			}
		}
	} else if dstSlot == 255 {
		freeSlot, ok := s.freeInventorySlot(ctx, dstKey)
		if !ok {
			s.sendEquipError(equipErrInvFull, uint64(srcGUID))
			return true
		}
		dstSlot = freeSlot
	} else {
		// Fail open when the template store is unreachable (old behavior);
		// reject only on positive evidence the slot is past the bag's size.
		var bagSlots int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil &&
			s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(ContainerSlots, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, dstKey)).Scan(&bagSlots) == nil &&
			bagSlots > 0 && int64(dstSlot) >= bagSlots {
			s.sendEquipError(equipErrItemDoesntGoToSlot, uint64(srcGUID))
			return true
		}
	}
	db := s.server.CharactersStore.DB
	var dstGUID, dstEntry, dstCount int64
	if err := db.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry, ii.count
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, s.playerGUID, dstKey, dstSlot).Scan(&dstGUID, &dstEntry, &dstCount); err != nil && err != sql.ErrNoRows {
		return true
	}
	// Player::SplitItem clones via Item::CloneItem(count, this)
	// (Player.cpp:13078, Item.cpp:1023-1037): the split-off stack carries
	// the source's creator, gift creator, flags without
	// REFUNDABLE/BOP_TRADEABLE, remaining duration and random property;
	// spell charges and durability re-seed from the template and
	// enchantments otherwise reset.
	var srcCreator, srcGiftCreator, srcDuration, srcFlags, srcRandomPropertyID int64
	_ = db.QueryRowContext(ctx, "SELECT COALESCE(creatorGuid, 0), COALESCE(giftCreatorGuid, 0), COALESCE(duration, 0), COALESCE(flags, 0), COALESCE(randomPropertyId, 0) FROM item_instance WHERE guid = ?", srcGUID).Scan(&srcCreator, &srcGiftCreator, &srcDuration, &srcFlags, &srcRandomPropertyID)
	srcFlags &^= int64(itemInstanceFlagRefundable | itemInstanceFlagBOPTradeable)
	_, srcSeedCharges, srcMaxDurability := s.server.itemTemplateCreateSeed(ctx, uint32(srcEntry))
	srcEnchantments := s.server.randomPropertyEnchantments(int32(srcRandomPropertyID))
	if srcEnchantments == "" {
		srcRandomPropertyID = 0
		srcEnchantments = strings.Repeat("0 ", 36)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return true
	}
	var placedGUID int64
	mergedDst := false
	if dstGUID != 0 {
		// Item::CanBeMergedPartlyWith (Item.cpp:782-797) arm order:
		// m_lootGenerated first, then the different-entry / full-stack
		// EQUIP_ERR_ITEM_CANT_STACK arms.
		if s.server.containerLootGenerated(uint64(dstGUID)) {
			_ = tx.Rollback()
			s.sendEquipError(equipErrAlreadyLooted, uint64(dstGUID))
			return true
		}
		if dstEntry != srcEntry {
			// Item::CanBeMergedPartlyWith (Item.cpp:788-790): a different
			// entry at the destination answers EQUIP_ERR_ITEM_CANT_STACK —
			// not a silent drop.
			_ = tx.Rollback()
			s.sendEquipError(equipErrItemCantStack, uint64(srcGUID))
			return true
		}
		// GetMaxStackSize (ItemTemplate.h:686-689): Stackable <= 0 or
		// INT32_MAX is unlimited (0x7FFFFFFE), never clamped to 1.
		var stackable int64 = 1
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1) FROM item_template WHERE entry = ?", srcEntry).Scan(&stackable)
		}
		maxStack := int64(itemMaxStackSize(stackable))
		// Item::CanBeMergedPartlyWith (Item.cpp:792-794): a full destination
		// stack answers EQUIP_ERR_ITEM_CANT_STACK — no spill.
		if dstCount >= maxStack {
			_ = tx.Rollback()
			s.sendEquipError(equipErrItemCantStack, uint64(srcGUID))
			return true
		}
		if dstCount+int64(count) > maxStack {
			// CanStoreItem_InSpecificSlot (Player.cpp:10560-69): the target
			// slot fills to maxStack and the remainder spills to other
			// inventory slots (Go spills to a free backpack slot; a full
			// CanStoreItem bag search is a standing no-bridge).
			if _, err = tx.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", maxStack, dstGUID); err != nil {
				_ = tx.Rollback()
				return true
			}
			remainder := dstCount + int64(count) - maxStack
			freeSlot, ok := s.findFreeBackpackSlot(ctx)
			if !ok {
				_ = tx.Rollback()
				s.sendEquipError(equipErrInvFull, uint64(srcGUID))
				return true
			}
			spillGUID := int64(s.server.generateItemGUID())
			if spillGUID <= 0 {
				_ = tx.Rollback()
				return true
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO item_instance
				(guid, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '')`, spillGUID, srcEntry, s.playerGUID, srcCreator, srcGiftCreator, remainder, srcDuration, srcSeedCharges, srcFlags, srcEnchantments, srcRandomPropertyID, srcMaxDurability); err != nil {
				_ = tx.Rollback()
				return true
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, 0, freeSlot, spillGUID); err != nil {
				_ = tx.Rollback()
				return true
			}
		} else if _, err = tx.ExecContext(ctx, "UPDATE item_instance SET count = count + ? WHERE guid = ?", count, dstGUID); err != nil {
			_ = tx.Rollback()
			return true
		}
		placedGUID = dstGUID
		mergedDst = true
	} else {
		newGUID := int64(s.server.generateItemGUID())
		if newGUID <= 0 {
			_ = tx.Rollback()
			return true
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO item_instance
			(guid, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '')`, newGUID, srcEntry, s.playerGUID, srcCreator, srcGiftCreator, count, srcDuration, srcSeedCharges, srcFlags, srcEnchantments, srcRandomPropertyID, srcMaxDurability); err != nil {
			_ = tx.Rollback()
			return true
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, dstKey, dstSlot, newGUID); err != nil {
			_ = tx.Rollback()
			return true
		}
		placedGUID = newGUID
	}
	if _, err = tx.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", count, srcGUID); err != nil {
		_ = tx.Rollback()
		return true
	}
	if err = tx.Commit(); err != nil {
		return true
	}
	// Player::SplitItem (Player.cpp:13115-13126): an equipment destination
	// runs EquipItem, not a bare placement — the fresh stack gets the
	// full empty-slot legs (bind, stats, weapon-switch GCD, equip
	// cooldown, Titan's Grip, achievements, Eluna hook) and a merged
	// stack the merge arm's cooldown + hook; AutoUnequipOffhandIfNeed
	// and the dependent-aura apply close the arm either way.
	if dstKey == 0 && dstSlot < equipSlotEnd && placedGUID != 0 {
		if mergedDst {
			s.applyEquipCooldown(ctx, placedGUID, uint32(srcEntry))
			s.fireEquipHook(ctx, placedGUID, 0, dstSlot)
		} else {
			if equipBindsOnVisualize(s.storeItemBonding(ctx, uint32(srcEntry))) {
				s.setItemSoulbound(ctx, uint64(placedGUID))
			}
			if !s.isDeadOrGhost() {
				_ = s.calculatePlayerStats(ctx, s.player)
				s.applyWeaponSwitchGCD(ctx, uint32(srcEntry))
			}
			s.applyEquipCooldown(ctx, placedGUID, uint32(srcEntry))
			if dstSlot == equipSlotMainhand || dstSlot == equipSlotOffhand {
				s.checkTitanGripPenalty(ctx)
			}
			s.sendEquippedItemTimeUpdate(ctx, placedGUID)
			s.updateAchievementCriteria(criteriaTypeEquipItem, uint32(srcEntry), 1)
			if s.storeItemQuality(ctx, uint32(srcEntry)) >= 5 {
				s.updateAchievementCriteriaWithItemEntry(criteriaTypeEquipEpicItem, uint32(dstSlot), 1, uint32(srcEntry))
			}
			s.fireEquipHook(ctx, placedGUID, 0, dstSlot)
			s.applyItemDependentAuras(ctx)
		}
		s.autoUnequipOffhandIfNeeded(ctx)
	}
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("item stack split", "account", s.accountName, "source_bag", srcBag, "source_slot", srcSlot, "destination_bag", dstBag, "destination_slot", dstSlot, "count", count)
	return true
}

func (s *session) handleAutoStoreBagItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 3 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	srcBag, srcSlot, dstBag := payload[0], payload[1], payload[2]
	itemGUID, itemEntry, _, err := s.inventoryItemAt(ctx, srcBag, srcSlot)
	if err != nil || itemGUID == 0 {
		return true
	}
	srcBagKey, _ := s.inventoryBagKey(ctx, srcBag)
	// HandleAutoStoreBagItemOpcode (ItemHandler.cpp:725): the
	// destination-bag validity gate (IsValidPos(dstbag, NULL_SLOT, false))
	// fires BEFORE the unequip check and answers
	// EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT with null item guids
	// == SendEquipError(..., nullptr, nullptr).
	dstKey, ok := s.inventoryBagKey(ctx, dstBag)
	if !ok {
		s.sendEquipError(equipErrItemDoesntGoToSlot, 0)
		return true
	}
	// HandleAutoStoreBagItemOpcode (ItemHandler.cpp:733-742): the
	// CanUnequipItem arm covers equipment/bag positions
	// (Player::IsEquipmentPos/IsBagPos, Player.cpp:11626-11662). The bag
	// approximation covers bag slots 19..22 and bank bag slots 67..73
	// (Player::IsBagPos, Player.cpp:10174-82); the equipment legs below are
	// the m_lootGenerated and combat arms (the IsCharmed leg has no Go
	// player model).
	isBagSlot := srcBagKey == 0 && ((srcSlot >= invSlotBagStart && srcSlot < invSlotBagEnd) || (srcSlot >= 67 && srcSlot < 74))
	if isBagSlot {
		if !s.isBagEmpty(ctx, itemGUID) {
			s.sendEquipError(equipErrCanOnlyDoWithEmptyBags, uint64(itemGUID))
			return true
		}
	}
	if srcBagKey == 0 && srcSlot < equipSlotEnd {
		var invType, class int64
		tplFound := false
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			if ferr := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(InventoryType, 0), COALESCE(Class, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&invType, &class); ferr == nil {
				tplFound = true
			}
		}
		if !tplFound {
			s.sendEquipError(equipErrItemNotFound, 0)
			return true
		}
		if s.server.containerLootGenerated(uint64(itemGUID)) {
			s.sendEquipError(equipErrAlreadyLooted, uint64(itemGUID))
			return true
		}
		if msg := s.unequipCombatError(uint32(invType), uint32(class)); msg != equipErrOk {
			s.sendEquipError(msg, uint64(itemGUID))
			return true
		}
	}
	// HandleAutoStoreBagItemOpcode (ItemHandler.cpp:751-757): the
	// destination search ignores the moved item itself
	// (CanStoreItem_InBag, Player.cpp:10614-10617), so an item
	// autostored into the bag it already sits in resolves to its own
	// slot when that slot is the first available one — a no-op that
	// answers EQUIP_ERR_NONE instead of moving, as in the bank path.
	var slot uint8
	if srcBagKey == dstKey {
		slot, ok = s.freeInventorySlotExcept(ctx, dstKey, srcSlot)
	} else {
		slot, ok = s.freeInventorySlot(ctx, dstKey)
	}
	if !ok {
		s.sendEquipError(equipErrInvFull, uint64(itemGUID))
		return true
	}
	if srcBagKey == dstKey && slot == srcSlot {
		s.sendEquipError(equipErrNone, uint64(itemGUID))
		return true
	}
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", dstKey, slot, s.playerGUID, itemGUID); err != nil {
		return true
	}
	if srcBagKey == 0 && srcSlot < equipSlotEnd {
		s.syncEquipmentCache(ctx)
	}
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("item moved into bag", "account", s.accountName, "item", itemGUID, "bag", dstBag, "slot", slot)
	return true
}

// inventoryStoreResult contains the outcome of an item storage or stack operation.
type inventoryStoreResult struct {
	BagKey         int64
	ClientBag      uint8
	Slot           uint8
	ItemGUID       uint64
	IsStack        bool
	NewCount       uint32
	InventoryCount uint32
	// ExtraItemGUIDs holds additional new stacks beyond the primary ItemGUID
	// when a grant was split across multiple stacks (C++ CanStoreNewItem
	// multi-position placement).
	ExtraItemGUIDs []uint64
	// StackFillGUID/StackFillAmount record a merge into a pre-existing partial
	// pile, so rollback can undo it.
	StackFillGUID   uint64
	StackFillAmount uint32
}

// pushResultSlot mirrors Player::SendNewItem's slot rule (Player.cpp:14347):
// the slot of the last stored item, or 0xFFFFFFFF when the last item's count
// differs from the pushed count. That is every multi-destination store —
// a partial-stack fill plus a new stack, or several new stacks — not just
// pure stack merges, so IsStack alone under-reports it.
func pushResultSlot(res *inventoryStoreResult) uint32 {
	if res == nil || res.IsStack || res.StackFillAmount > 0 || len(res.ExtraItemGUIDs) > 0 {
		return 0xFFFFFFFF
	}
	return uint32(res.Slot)
}

var errInventoryFull = errors.New("inventory is full")

type equippedBagInfo struct {
	slot     uint8
	guid     int64
	slots    int64
	class    uint32
	subClass uint32
}

func (s *session) getEquippedBags(ctx context.Context, playerGUID uint64) []equippedBagInfo {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, "SELECT slot, item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= 19 AND slot <= 22 AND item != 0 ORDER BY slot", playerGUID)
	if err != nil {
		return nil
	}
	type rawBag struct {
		slot uint8
		guid int64
	}
	var rawBags []rawBag
	for rows.Next() {
		var sl uint8
		var itemGUID int64
		if err := rows.Scan(&sl, &itemGUID); err == nil && itemGUID > 0 {
			rawBags = append(rawBags, rawBag{slot: sl, guid: itemGUID})
		}
	}
	rows.Close()

	var bags []equippedBagInfo
	for _, rb := range rawBags {
		var slots, invType, class, subClass int64
		if wdb != nil {
			err := wdb.QueryRowContext(ctx, `SELECT COALESCE(ContainerSlots, 0), COALESCE(InventoryType, 0), COALESCE(class, 0), COALESCE(subclass, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, rb.guid)).Scan(&slots, &invType, &class, &subClass)
			if err != nil && (isMissingColumn(err) || missingTable(err)) {
				slots = 0
			}
		}
		// Player::GetBagByPos (Player.cpp:10052-10060) resolves through
		// Item::ToBag/IsBag (Item.h:95-102): InventoryType == INVTYPE_BAG
		// decides, not ContainerSlots — a non-bag template carrying
		// ContainerSlots has no interior. GetBagSize is bounded by
		// MAX_BAG_SIZE (Bag.h:22); Bag::Create rejects larger templates
		// (Bag.cpp:75), so interior scans cap at 36.
		if slots > 36 {
			slots = 36
		}
		if slots > 0 && invType == 18 {
			bags = append(bags, equippedBagInfo{slot: rb.slot, guid: rb.guid, slots: slots, class: uint32(class), subClass: uint32(subClass)})
		}
	}
	return bags
}

func (s *session) freeInventorySlotForPlayer(ctx context.Context, playerGUID uint64, bagKey int64) (uint8, bool) {
	return s.freeInventorySlotForPlayerExcept(ctx, playerGUID, bagKey, -1)
}

// freeInventorySlotForPlayerExcept mirrors freeInventorySlotForPlayer, but
// the exceptSlot row scans as empty: CanStoreItem_InBag ignores the moved
// item itself (Player.cpp:10614-10617, pItem2 == pSrcItem leg), so an
// already-banked item's own interior slot is a free place for its own move.
func (s *session) freeInventorySlotForPlayerExcept(ctx context.Context, playerGUID uint64, bagKey int64, exceptSlot int) (uint8, bool) {
	first, last := int64(invSlotItemStart), int64(invSlotItemEnd-1)
	if bagKey != 0 {
		first, last = 0, 35
		if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return 0, false
		}
		var slots int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(ContainerSlots, 0) FROM item_template WHERE entry = ?`, s.server.itemInstanceEntry(ctx, bagKey)).Scan(&slots); err != nil || slots <= 0 {
			return 0, false
		}
		if slots-1 < last {
			last = slots - 1
		}
	}
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, false
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = ?", playerGUID, bagKey)
	if err != nil {
		return 0, false
	}
	defer rows.Close()
	used := make(map[int64]struct{})
	for rows.Next() {
		var slot int64
		if rows.Scan(&slot) == nil {
			if exceptSlot >= 0 && slot == int64(exceptSlot) {
				continue
			}
			used[slot] = struct{}{}
		}
	}
	for slot := first; slot <= last; slot++ {
		if _, exists := used[slot]; !exists {
			return uint8(slot), true
		}
	}
	return 0, false
}

func (s *session) freeInventorySlot(ctx context.Context, bagKey int64) (uint8, bool) {
	return s.freeInventorySlotForPlayer(ctx, s.playerGUID, bagKey)
}

func (s *session) freeInventorySlotExcept(ctx context.Context, bagKey int64, exceptSlot uint8) (uint8, bool) {
	return s.freeInventorySlotForPlayerExcept(ctx, s.playerGUID, bagKey, int(exceptSlot))
}

// freeSlotRef is one free inventory position: the character_inventory bag key
// (0 = backpack, else the bag item's guid), the client-visible bag number
// (255 = backpack, else the 19-22 equip slot) and the slot within the bag.
type freeSlotRef struct {
	bagKey    int64
	clientBag uint8
	slot      uint8
}

// collectFreeInventorySlots gathers up to need free inventory positions
// for an item whose entry is unknown (plain-container semantics only).
func (s *session) collectFreeInventorySlots(ctx context.Context, playerGUID uint64, need uint32) []freeSlotRef {
	return s.collectFreeInventorySlotsForItem(ctx, playerGUID, need, 0)
}

// collectFreeInventorySlotsForItem gathers up to need free inventory
// positions in Player::CanStoreItem free-place order (Player.cpp:
// 11025-11100): specialized family-matching bags first (BagFamily
// items only, CanStoreItem_InBag non_specialized=false leg), then
// backpack slots, then plain containers. ItemCanGoIntoBag
// (Item.cpp:181-244) gates every bag — a generic grant never lands in
// a herb/soul/etc. bag, and a family item never lands in a mismatched
// specialized bag. itemEntry 0 keeps the plain-only order. It returns
// fewer than need when the inventory cannot hold that many new stacks.
func (s *session) collectFreeInventorySlotsForItem(ctx context.Context, playerGUID uint64, need uint32, itemEntry uint32) []freeSlotRef {
	out := make([]freeSlotRef, 0, need)
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return out
	}
	cdb := s.server.CharactersStore.DB
	usedIn := func(bagKey int64) map[int64]struct{} {
		used := make(map[int64]struct{})
		rows, err := cdb.QueryContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = ?", playerGUID, bagKey)
		if err != nil {
			return used
		}
		defer rows.Close()
		for rows.Next() {
			var slot int64
			if rows.Scan(&slot) == nil {
				used[slot] = struct{}{}
			}
		}
		return used
	}
	bags := s.getEquippedBags(ctx, playerGUID)
	family := s.itemBagFamilyOf(ctx, itemEntry)
	collectBag := func(b equippedBagInfo) {
		usedBag := usedIn(b.guid)
		for slot := int64(0); slot < b.slots && uint32(len(out)) < need; slot++ {
			if _, ok := usedBag[slot]; !ok {
				out = append(out, freeSlotRef{bagKey: b.guid, clientBag: b.slot, slot: uint8(slot)})
			}
		}
	}
	isPlain := func(b equippedBagInfo) bool {
		return b.class == itemClassContainer && b.subClass == itemSubClassContainer
	}
	// Specialized pass (Player.cpp:11062-11078): family items try
	// matching specialized bags before the backpack.
	if family != 0 {
		for _, b := range bags {
			if uint32(len(out)) >= need {
				break
			}
			if isPlain(b) || !itemCanGoIntoBag(b.class, b.subClass, family) {
				continue
			}
			collectBag(b)
		}
	}
	used := usedIn(0)
	for slot := int64(invSlotItemStart); slot < int64(invSlotItemEnd) && uint32(len(out)) < need; slot++ {
		if _, ok := used[slot]; !ok {
			out = append(out, freeSlotRef{bagKey: 0, clientBag: 255, slot: uint8(slot)})
		}
	}
	// Plain pass (Player.cpp:11083-11100): plain containers only;
	// specialized bags were settled by the pass above.
	for _, b := range bags {
		if uint32(len(out)) >= need {
			break
		}
		if !isPlain(b) {
			continue
		}
		collectBag(b)
	}
	return out
}

func (s *session) findFreeInventorySlot(ctx context.Context, playerGUID uint64) (bagKey int64, clientBag uint8, slot uint8, ok bool) {
	return s.findFreeInventorySlotForItem(ctx, playerGUID, 0)
}

// findFreeInventorySlotForItem is the single-slot form of
// collectFreeInventorySlotsForItem: specialized family bags, backpack,
// then plain containers, ItemCanGoIntoBag gating every bag.
func (s *session) findFreeInventorySlotForItem(ctx context.Context, playerGUID uint64, itemEntry uint32) (bagKey int64, clientBag uint8, slot uint8, ok bool) {
	refs := s.collectFreeInventorySlotsForItem(ctx, playerGUID, 1, itemEntry)
	if len(refs) == 0 {
		return 0, 0, 0, false
	}
	return refs[0].bagKey, refs[0].clientBag, refs[0].slot, true
}

// itemMaxStackSize mirrors ItemTemplate::GetMaxStackSize
// (ItemTemplate.h:686-689): Stackable <= 0 or INT32_MAX means
// unlimited, read as 0x7FFFFFFE.
func itemMaxStackSize(stackable int64) uint32 {
	if stackable <= 0 || stackable == 2147483647 {
		return 0x7FFFFFFE
	}
	return uint32(stackable)
}

func (s *session) findStackableInventorySlot(ctx context.Context, playerGUID uint64, itemEntry uint32) (bagKey int64, clientBag uint8, slot uint8, itemGUID uint64, curCount uint32, maxStack uint32, ok bool) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, 0, 0, 0, 0, 0, false
	}
	var stackable int64
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&stackable)
	maxStack = itemMaxStackSize(stackable)
	if err != nil || maxStack <= 1 {
		return 0, 0, 0, 0, 0, 0, false
	}
	cdb := s.server.CharactersStore.DB
	// 1. Check backpack (bag = 0, slots 23..38)
	var bpGUID, bpCount int64
	var bpSlot uint8
	err = cdb.QueryRowContext(ctx, `SELECT ci.slot, ci.item, ii.count
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot >= 23 AND ci.slot <= 38 AND ii.itemEntry = ? AND ii.count < ?
		ORDER BY ci.slot ASC LIMIT 1`, playerGUID, itemEntry, maxStack).Scan(&bpSlot, &bpGUID, &bpCount)
	if err == nil && bpGUID > 0 {
		return 0, 255, bpSlot, uint64(bpGUID), uint32(bpCount), maxStack, true
	}
	// 2. Check equipped bags (slots 19..22)
	bags := s.getEquippedBags(ctx, playerGUID)
	for _, b := range bags {
		var bItemGUID, bCount int64
		var bSlot uint8
		bErr := cdb.QueryRowContext(ctx, `SELECT ci.slot, ci.item, ii.count
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ci.bag = ? AND ii.itemEntry = ? AND ii.count < ?
			ORDER BY ci.slot ASC LIMIT 1`, playerGUID, b.guid, itemEntry, maxStack).Scan(&bSlot, &bItemGUID, &bCount)
		if bErr == nil && bItemGUID > 0 {
			return b.guid, b.slot, bSlot, uint64(bItemGUID), uint32(bCount), maxStack, true
		}
	}
	return 0, 0, 0, 0, 0, 0, false
}

func (s *session) storeOrStackItem(ctx context.Context, playerGUID uint64, itemEntry, count uint32) (*inventoryStoreResult, error) {
	if count == 0 {
		count = 1
	}
	result, err := s.storeOrStackItemCore(ctx, playerGUID, itemEntry, count, 0)
	if err == nil && result != nil && s.player != nil && playerGUID == s.playerGUID {
		s.adjustQuestItemCount(ctx, itemEntry, count, true)
	}
	return result, err
}

// storeOrStackItemWithRandomProperty is storeOrStackItem for the
// Player::AddItem paths (Player.cpp:26558, cs_misc.cpp:1263): the created
// item carries GenerateItemRandomPropertyId(itemId) instead of property 0.
func (s *session) storeOrStackItemWithRandomProperty(ctx context.Context, playerGUID uint64, itemEntry, count uint32, randomPropertyID int32) (*inventoryStoreResult, error) {
	if count == 0 {
		count = 1
	}
	result, err := s.storeOrStackItemCore(ctx, playerGUID, itemEntry, count, randomPropertyID)
	if err == nil && result != nil && s.player != nil && playerGUID == s.playerGUID {
		s.adjustQuestItemCount(ctx, itemEntry, count, true)
	}
	return result, err
}

// partialStackFill is one existing partial pile of an entry plus the amount
// a store would merge into it.
type partialStackFill struct {
	bagKey    int64
	clientBag uint8
	slot      uint8
	itemGUID  uint64
	curCount  uint32
	space     uint32
}

// findAllPartialStacks mirrors the merge leg of Player::CanStoreNewItem
// (Player.cpp:12070+): every partial pile of the entry in the backpack and
// the equipped bags, in slot order — CanStoreNewItem fills all of them,
// not just the first.
func (s *session) findAllPartialStacks(ctx context.Context, playerGUID uint64, itemEntry, maxStack uint32) []partialStackFill {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || maxStack <= 1 {
		return nil
	}
	cdb := s.server.CharactersStore.DB
	var out []partialStackFill
	collect := func(bagKey int64, clientBag uint8) {
		rows, err := cdb.QueryContext(ctx, `SELECT ci.slot, ci.item, ii.count
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ci.bag = ? AND ii.itemEntry = ? AND ii.count < ?
			ORDER BY ci.slot ASC`, playerGUID, bagKey, itemEntry, maxStack)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var slot, guid, cur int64
			if err := rows.Scan(&slot, &guid, &cur); err != nil || guid <= 0 || cur < 0 || uint32(cur) >= maxStack {
				continue
			}
			out = append(out, partialStackFill{bagKey: bagKey, clientBag: clientBag, slot: uint8(slot), itemGUID: uint64(guid), curCount: uint32(cur), space: maxStack - uint32(cur)})
		}
	}
	collect(0, 255)
	for _, b := range s.getEquippedBags(ctx, playerGUID) {
		collect(b.guid, b.slot)
	}
	return out
}

// addItemFittingCount mirrors the CanStoreNewItem probe behind
// HandleAddItemCommand (cs_misc.cpp:1255-1262): how many of count the
// target can still store — all partial-pile space plus one maxStack pile
// per free slot — capped by the template MaxCount unique cap, the
// CanTakeMoreSimilarItems gate canStoreNewItem applies first.
func (s *session) addItemFittingCount(ctx context.Context, playerGUID uint64, itemEntry, count uint32) uint32 {
	if s.server == nil || count == 0 {
		return 0
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, itemEntry)
	if !ok {
		return 0
	}
	maxStack := itemMaxStackSize(int64(info.Stackable))
	if info.MaxCount > 0 && info.MaxCount != 2147483647 {
		if owned := s.ownedItemCount(ctx, playerGUID, itemEntry); owned >= uint32(info.MaxCount) {
			return 0
		} else if owned+count > uint32(info.MaxCount) {
			count = uint32(info.MaxCount) - owned
		}
	}
	var fitting uint32
	for _, fill := range s.findAllPartialStacks(ctx, playerGUID, itemEntry, maxStack) {
		fitting += fill.space
		if fitting >= count {
			return count
		}
	}
	remaining := count - fitting
	if free := s.freeInventorySpace(ctx, playerGUID); free > 0 {
		if add := uint64(free) * uint64(maxStack); add < uint64(remaining) {
			fitting += uint32(add)
		} else {
			fitting += remaining
		}
	}
	return fitting
}

// itemTemplateDuration mirrors the duration-seeding arm of Item::Create
// (Item.cpp:291): a freshly created item seeds ITEM_FIELD_DURATION from
// the template's Duration at once. Query failure reads as no duration.
func (s *Server) itemTemplateDuration(ctx context.Context, itemEntry uint32) int64 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var duration int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Duration, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&duration); err != nil {
		return 0
	}
	return duration
}

// itemTemplateCreateSeed reads the Item::Create template seeds
// (Item.cpp:288-293): ITEM_FIELD_DURATION from proto->Duration, the
// per-spell charges from proto->Spells[i].SpellCharges (signed —
// expendable items carry negative charges) in the SaveToDB string form
// (Item.cpp:347-350), and durability at proto->MaxDurability (0 for
// items without a durability pool, never a synthetic default). Query
// failure reads as the zero seeds, like itemTemplateDuration.
func (s *Server) itemTemplateCreateSeed(ctx context.Context, itemEntry uint32) (duration int64, charges string, maxDurability int64) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0, "0 0 0 0 0 ", 0
	}
	var spellCharges [5]int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(Duration, 0), COALESCE(MaxDurability, 0),
		COALESCE(spellcharges_1, 0), COALESCE(spellcharges_2, 0), COALESCE(spellcharges_3, 0),
		COALESCE(spellcharges_4, 0), COALESCE(spellcharges_5, 0)
		FROM item_template WHERE entry = ?`, itemEntry).Scan(&duration, &maxDurability,
		&spellCharges[0], &spellCharges[1], &spellCharges[2], &spellCharges[3], &spellCharges[4]); err != nil {
		return 0, "0 0 0 0 0 ", 0
	}
	charges = fmt.Sprintf("%d %d %d %d %d ", spellCharges[0], spellCharges[1], spellCharges[2], spellCharges[3], spellCharges[4])
	return duration, charges, maxDurability
}

// randomPropertyEnchantments mirrors the enchantment writes of
// Item::SetItemRandomProperties (Item.cpp:591-627): a positive id
// writes the ItemRandomProperties enchants into PROP_ENCHANTMENT_SLOT_2..4
// (slots 9-11), a negative id writes the ItemRandomSuffix enchants into
// PROP_ENCHANTMENT_SLOT_0..2 (slots 7-9), each as an (id, 0, 0) triple
// in the 36-field SaveToDB string. A zero id or a DBC miss writes
// nothing (the C++ lookup-fail arm leaves the item untouched).
func (s *Server) randomPropertyEnchantments(randomPropertyID int32) string {
	if s == nil || s.Data == nil || randomPropertyID == 0 {
		return ""
	}
	var enchants [3]uint32
	firstSlot := 9
	if randomPropertyID > 0 {
		property, found, err := s.Data.ItemRandomProperties(uint32(randomPropertyID))
		if err != nil || !found {
			return ""
		}
		enchants = property.Enchantment
	} else {
		suffix, found, err := s.Data.ItemRandomSuffix(uint32(-int64(randomPropertyID)))
		if err != nil || !found {
			return ""
		}
		enchants = suffix.Enchantment
		firstSlot = 7
	}
	fields := make([]string, 36)
	for i := range fields {
		fields[i] = "0"
	}
	for i, enchantID := range enchants {
		fields[(firstSlot+i)*3] = strconv.FormatUint(uint64(enchantID), 10)
	}
	return strings.Join(fields, " ") + " "
}

func (s *session) storeOrStackItemCore(ctx context.Context, playerGUID uint64, itemEntry, count uint32, randomPropertyID int32) (*inventoryStoreResult, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil, errors.New("characters database not available")
	}
	cdb := s.server.CharactersStore.DB
	if count == 0 {
		count = 1
	}

	// Player::CanStoreNewItem: stackable grants merge into an existing partial
	// pile first, then split across as many new maxStack-bounded stacks as
	// needed — never a single over-full row.
	maxStack := uint32(1)
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var stackable int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&stackable); err == nil {
			maxStack = itemMaxStackSize(stackable)
		}
	}
	// Item::Create (Item.cpp:288-293) seeds duration, spell charges and
	// durability from the template at once — every new stack carries
	// them, never 0-forced or defaulted.
	newItemDuration, newItemCharges, maxDurability := s.server.itemTemplateCreateSeed(ctx, itemEntry)

	// 1. Merge into existing partial stacks first. Player::CanStoreNewItem
	// fills every partial pile before opening new stacks; a single merge
	// that covers the whole count keeps the old single-UPDATE fast path.
	// A rolled random property (Player::AddItem, Player.cpp:26558) never
	// merges into an existing pile: C++ only stacks items with the same
	// random property id, and a fresh roll differs from the property-0
	// piles. Property-0 stores keep the merge arms.
	var fills []partialStackFill
	if randomPropertyID == 0 {
		fills = s.findAllPartialStacks(ctx, playerGUID, itemEntry, maxStack)
	}
	var totalFillSpace uint32
	for _, f := range fills {
		totalFillSpace += f.space
	}
	if len(fills) == 1 && count <= totalFillSpace {
		f := fills[0]
		newCount := f.curCount + count
		if _, err := cdb.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", newCount, f.itemGUID); err != nil {
			return nil, err
		}
		var totalCount int64
		_ = cdb.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ii.itemEntry = ?`, playerGUID, itemEntry).Scan(&totalCount)

		return &inventoryStoreResult{
			BagKey:          f.bagKey,
			ClientBag:       f.clientBag,
			Slot:            f.slot,
			ItemGUID:        f.itemGUID,
			IsStack:         true,
			NewCount:        newCount,
			InventoryCount:  uint32(totalCount),
			StackFillGUID:   f.itemGUID,
			StackFillAmount: count,
		}, nil
	}

	// 2. Split the remainder into maxStack-bounded stacks. Feasibility is
	// checked before mutating anything, like CanStoreNewItem.
	remaining := count
	var appliedFills []partialStackFill
	for _, f := range fills {
		if remaining == 0 {
			break
		}
		take := f.space
		if take > remaining {
			take = remaining
		}
		appliedFills = append(appliedFills, partialStackFill{bagKey: f.bagKey, clientBag: f.clientBag, slot: f.slot, itemGUID: f.itemGUID, curCount: f.curCount, space: take})
		remaining -= take
	}
	var newStacks []uint32
	for r := remaining; r > 0; {
		take := maxStack
		if take > r {
			take = r
		}
		newStacks = append(newStacks, take)
		r -= take
	}
	slots := s.collectFreeInventorySlotsForItem(ctx, playerGUID, uint32(len(newStacks)), itemEntry)
	if uint32(len(slots)) < uint32(len(newStacks)) {
		return nil, errInventoryFull
	}

	tx, err := cdb.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, f := range appliedFills {
		if _, err = tx.ExecContext(ctx, "UPDATE item_instance SET count = count + ? WHERE guid = ?", f.space, f.itemGUID); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	var baseGUID int64
	if reserved, ok := s.server.generateItemGUIDRange(uint64(len(newStacks))); ok {
		baseGUID = int64(reserved)
	} else {
		// Counter overflow: fall back to the legacy MAX(guid) read so the
		// stacks still land, matching the old behavior exactly.
		_ = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&baseGUID)
	}
	if baseGUID < 0 {
		baseGUID = 0
	}
	guids := make([]uint64, 0, len(newStacks))
	for i, stackCount := range newStacks {
		nextGUID := uint64(baseGUID) + uint64(i) + 1
		if _, err = tx.ExecContext(ctx, `INSERT INTO item_instance
			(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
			VALUES (?, ?, ?, 0, ?, ?, ?, 0, ?, ?, ?, 0, '')`,
			nextGUID, itemEntry, playerGUID, stackCount, newItemDuration, newItemCharges, s.server.randomPropertyEnchantments(randomPropertyID), randomPropertyID, maxDurability); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO character_inventory
			(guid, bag, slot, item) VALUES (?, ?, ?, ?)`,
			playerGUID, slots[i].bagKey, slots[i].slot, nextGUID); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		guids = append(guids, nextGUID)
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// Player::StoreNewItem (Player.cpp:12254, 12293): a newly stored item
	// fires its ITEM_SPELLTRIGGER_ON_NO_DELAY_USE obtain spells. Only new
	// stacks count — the fill arm merged onto an already-owned stack whose
	// obtain spells fired at its own obtain.
	for _, newGUID := range guids {
		s.applyItemObtainSpells(ctx, itemEntry, newGUID, true)
	}
	// Player::AddItemDurations (Player.cpp:12251): a freshly stored duration
	// item pushes its remaining time to the client at once (Item::SendTimeUpdate,
	// SMSG_ITEM_TIME_UPDATE) so the in-session countdown displays.
	if newItemDuration > 0 && playerGUID == s.playerGUID {
		for _, newGUID := range guids {
			_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(newGUID|(uint64(0x4000)<<48), uint32(newItemDuration)), true)
		}
	}

	var totalCount int64
	_ = cdb.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ?`, playerGUID, itemEntry).Scan(&totalCount)

	if len(guids) == 0 {
		// Pure fill: the whole count merged into existing partial piles,
		// no new stack was opened — the result describes the first pile.
		f := appliedFills[0]
		return &inventoryStoreResult{
			BagKey:          f.bagKey,
			ClientBag:       f.clientBag,
			Slot:            f.slot,
			ItemGUID:        f.itemGUID,
			IsStack:         true,
			NewCount:        f.curCount + f.space,
			InventoryCount:  uint32(totalCount),
			StackFillGUID:   f.itemGUID,
			StackFillAmount: f.space,
		}, nil
	}
	var fillGUID uint64
	var fillAmount uint32
	if len(appliedFills) > 0 {
		fillGUID = appliedFills[0].itemGUID
		fillAmount = appliedFills[0].space
	}
	res := &inventoryStoreResult{
		BagKey:          slots[0].bagKey,
		ClientBag:       slots[0].clientBag,
		Slot:            slots[0].slot,
		ItemGUID:        guids[0],
		IsStack:         false,
		NewCount:        newStacks[0],
		InventoryCount:  uint32(totalCount),
		StackFillGUID:   fillGUID,
		StackFillAmount: fillAmount,
	}
	if len(guids) > 1 {
		res.ExtraItemGUIDs = guids[1:]
	}
	return res, nil
}

// handleOpenItem processes CMSG_OPEN_ITEM (0x0AC).
// Reference: WorldSession::HandleOpenItemOpcode (SpellHandler.cpp:183).
func (s *session) handleOpenItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// SpellHandler.cpp:190 — ignore for remote control state: the gate
	// fires before the packet read and before the dead gate, while the
	// mover is a vehicle or a possessed creature (same GetUnitBeingMoved
	// arm as UseItem).
	if s.moverGUID() != s.playerGUID || s.possessedCreatureGUID() != 0 {
		return true
	}
	if s.player.Health == 0 {
		s.sendEquipError(equipErrYouAreDead, 0)
		return true
	}
	if len(payload) < 2 {
		return true
	}
	bagIndex := payload[0]
	slot := payload[1]

	itemGUID, itemEntry, _, err := s.inventoryItemAt(ctx, bagIndex, slot)
	if err != nil || itemGUID == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}

	// SpellHandler.cpp:221-229 — only items flagged lootable (ITEM_FLAG_HAS_LOOT
	// 0x4, ItemTemplate.h:154) or wrapped (ITEM_FIELD_FLAG_WRAPPED 0x8 on the
	// item instance, Item.h:100 — the character_gifts row is only the async
	// HandleOpenWrappedItemCallback payload, not the wrapped test) can be opened.
	wrapped := false
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var instFlags int64
		_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT flags FROM item_instance WHERE guid = ?", itemGUID).Scan(&instFlags)
		wrapped = instFlags&int64(itemInstanceFlagWrapped) != 0
	}
	var tplFlags, lockID int64
	tplFound := false
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		tplFound = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Flags, LockID FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&tplFlags, &lockID) == nil
	}
	// SpellHandler.cpp:212-217 — a missing template row is ITEM_NOT_FOUND.
	if !tplFound {
		s.sendEquipError(equipErrItemNotFound, uint64(itemGUID))
		return true
	}
	if tplFlags&0x4 == 0 && !wrapped {
		s.sendEquipError(equipErrCantDoRightNow, uint64(itemGUID))
		return true
	}
	// SpellHandler.cpp:231-250 — locked items refuse with EQUIP_ERR_ITEM_LOCKED.
	// Go has no Lock.dbc model, so an unflagged LockID still refuses,
	// matching C++'s unknown-lock refusal; an item whose lock was opened
	// (EffectOpenLock's ITEM_FIELD_FLAG_UNLOCKED bit in item_instance.flags)
	// opens despite its LockID.
	if lockID != 0 && !itemInstanceUnlocked(s, uint64(itemGUID)) {
		s.sendEquipError(equipErrItemLocked, uint64(itemGUID))
		return true
	}

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		var giftEntry, giftFlags uint32
		err := cdb.QueryRowContext(ctx, "SELECT entry, flags FROM character_gifts WHERE item_guid = ?", itemGUID).Scan(&giftEntry, &giftFlags)
		if err == nil && giftEntry > 0 {
			// Unwrapping: restore original entry, flags, and delete gift record.
			// SpellHandler.cpp:284-289 — SetEntry only writes OBJECT_FIELD_ENTRY
			// (Object.h:85), and the MaxDurability write targets
			// ITEM_FIELD_MAXDURABILITY, never current durability: Go reads max
			// durability from the template at the use sites, so the durability
			// column stays untouched, exactly like C++.
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET itemEntry = ?, flags = ?, giftCreatorGuid = 0 WHERE guid = ?", giftEntry, giftFlags, itemGUID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", itemGUID)
			_ = s.sendInventoryItems(ctx)
			return true
		}
		if wrapped && err != nil {
			// HandleOpenWrappedItemCallback (SpellHandler.cpp:272-279): a
			// still-wrapped item whose gift row is gone is destroyed, not
			// opened as a container — the gift-row proxy used to fall
			// through to the loot path here instead.
			s.destroyItemInstance(ctx, uint64(itemGUID))
			return true
		}

		// Container opening (Player::SendLoot item arm, Player.cpp:8665-8710):
		// OWNER_PERMISSION, per-item stored loot, money rolled from the item
		// template BEFORE the template fill (Player.cpp:8699), and the
		// default arm's personal FillLoot(item_loot_template) — the
		// disenchant/prospect/mill arms never apply here (Go has no
		// EffectDisenchant/EffectProspecting/EffectMilling handlers).
		// Player.cpp:8526-8527 - SendLoot releases the previously open loot
		// before opening a new one, unconditionally and for item targets
		// too; the creature open path already does this, the item path
		// did not, orphaning the previous window's release cleanup.
		if prev := s.activeLoot; prev != nil {
			s.doLootRelease(prev)
		}
		var lootSource *sql.DB
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			lootSource = s.server.WorldStore.DB
		} else {
			lootSource = cdb
		}

		if lootSource != nil {
			loot := &activeLootState{
				TargetGUID: uint64(itemGUID),
				MapID:      s.player.Map,
				InstanceID: s.player.InstanceID,
				LootType:   1,
				Items:      make(map[uint8]lootItem),
				// Loot::FillLoot personal arm (Loot.cpp:214-232): the item
				// fill passes personal=true, so quest rows belong to the
				// opener alone (viewerQuestLootList pins on this).
				QuestPersonalGUID: s.playerGUID,
				// The window's target is the opener's own item instance:
				// takes skip the creature gates and the release runs the
				// DoLootRelease item arm (LootHandler.cpp:60-66/321-349).
				LootItemGUID: uint64(itemGUID),
			}
			// Player.cpp:8699: generateMoneyLoot(MinMoneyLoot, MaxMoneyLoot)
			// runs before the template fill; the fill's noEmptyError arm is
			// (gold != 0), so money alone still opens a window.
			// Player.cpp:8683: a container that already has persisted loot
			// reopens it from the store (LoadStoredLoot) instead of
			// rolling fresh.
			if s.server.applyStoredContainerLoot(ctx, s, uint64(itemGUID), loot) {
				// Stored remainder reopened; no fresh roll, no re-store.
			} else {
				var minMoney, maxMoney int64
				_ = lootSource.QueryRowContext(ctx, "SELECT MinMoneyLoot, MaxMoneyLoot FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&minMoney, &maxMoney)
				loot.Money = s.server.generateMoneyLootValue(minMoney, maxMoney)
				s.server.fillLootTemplate(ctx, lootSource, "item_loot_template", int64(itemEntry), lootModeDefault, loot)
				// FillNotNormalLootFor (Loot.cpp:246-266) auto-stores
				// currency-token rows straight into the opener's bags.
				s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
				// Player.cpp:8703-8706: the default (container) arm persists
				// the rolled loot so a later reopen yields the same
				// remainder. Tokens are already gone from the fill above.
				s.server.storeNewContainerLoot(ctx, uint64(itemGUID), loot, s)
			}
			// Player.cpp:8683-8685: the item's loot is generated from here on
			// (Item::m_lootGenerated), even for an empty roll — the
			// container's stack can no longer be split (Player::SplitItem,
			// Player.cpp:13047).
			s.server.markContainerLootGenerated(uint64(itemGUID))
			loot.addViewer(s)

			// Player.cpp:8683-8710 + LootHandler.cpp:340-347: even an empty
			// roll opens a real window (SendLoot sets the loot GUID and sends
			// SMSG_LOOT_RESPONSE), and closing it destroys the container
			// (Loot::isLooted: gold == 0 && unlootedCount == 0). Registering
			// only non-empty loot left the empty window without an activeLoot,
			// so CMSG_LOOT_RELEASE no-op'd, the container survived, and a
			// reopen re-rolled fresh loot until something dropped. The empty
			// window still answers with the default empty response below.
			s.server.lootMu.Lock()
			if s.server.creatureLoot == nil {
				s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
			}
			s.server.creatureLoot[loot.objectKey()] = loot
			s.server.lootMu.Unlock()
			s.activeLoot = loot
			if len(loot.Items) > 0 || len(loot.QuestItems) > 0 || loot.Money > 0 {
				return s.sendLootResponse(ctx, loot) == nil
			}
		}
	}

	// Default empty loot response if no items
	buf := protocol.NewBuffer(32)
	buf.WriteU64(uint64(itemGUID))
	buf.WriteU8(1)  // LOOT_CORPSE / LOOT_ITEM
	buf.WriteU32(0) // gold
	buf.WriteU8(0)  // item count
	_ = s.write(uint16(protocol.OpcodeSMSG_LOOT_RESPONSE), buf.Bytes(), true)
	return true
}

// handleReadItem processes CMSG_READ_ITEM (0x0AD).
// Reference: WorldSession::HandleReadItem (ItemHandler.cpp:340).
func (s *session) handleReadItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 2 {
		return true
	}
	bag := payload[0]
	slot := payload[1]
	itemGUID, itemEntry, _, err := s.inventoryItemAt(ctx, bag, slot)
	// ItemHandler.cpp:348/367: the item must exist AND its template must carry
	// page text, otherwise EQUIP_ERR_ITEM_NOT_FOUND answers with no packet.
	data, loadErr := s.loadItemQueryData(ctx, uint32(itemEntry))
	if err != nil || itemGUID == 0 || loadErr != nil || data.PageText == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	// ItemHandler.cpp:352-362: CanUseItem failure answers SMSG_READ_ITEM_FAILED
	// with the item GUID plus the equip error; Go's bool-only helpers split the
	// C++ InventoryResult into the level gate (equipErrCantEquipLevelI) and the
	// specific canUseItemResult code.
	msg := uint8(equipErrOk)
	if uint32(s.player.Level) < data.RequiredLevel {
		msg = equipErrCantEquipLevelI
	} else {
		var spellIDs [5]int64
		for i, spell := range data.Spells {
			spellIDs[i] = int64(spell.ID)
		}
		msg = s.canUseItemResult(ctx, uint32(itemEntry), data.Class, data.SubClass, data.Flags2, int64(data.AllowableClass), int64(data.AllowableRace), data.RequiredSkill, data.RequiredSkillRank, data.RequiredSpell, data.HolidayID, data.Quality, data.RequiredReputationFaction, data.RequiredReputationRank, spellIDs)
	}
	if msg != equipErrOk {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(uint64(itemGUID))
		_ = s.write(uint16(protocol.OpcodeSMSG_READ_ITEM_FAILED), buf.Bytes(), true)
		s.sendEquipError(msg, uint64(itemGUID))
		return true
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(uint64(itemGUID))
	_ = s.write(uint16(protocol.OpcodeSMSG_READ_ITEM_OK), buf.Bytes(), true)
	return true
}

// handlePageTextQuery processes CMSG_PAGE_TEXT_QUERY (0x05A).
// Reference: WorldSession::HandleQueryPageText (QueryHandler.cpp:277-316).
func (s *session) handlePageTextQuery(ctx context.Context, payload []byte) bool {
	// QueryHandler.cpp:281-283: the packet carries pageID + an 8-byte guid
	// read_skip (throws on a short packet), so fewer than 12 bytes drop.
	if len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	pageID, err := r.ReadU32()
	if err != nil {
		return true
	}

	// QueryHandler.cpp:286: while (pageID) — a zero page id sends nothing at all,
	// and the handler walks the NextPageID chain itself, one packet per page.
	// (The 256 cap is a Go-only guard against a cyclic NextPageID chain in the DB;
	// C++ would spin the same while loop forever.)
	for pages := 0; pageID != 0 && pages < 256; pages++ {
		var text string
		var nextPageID uint32
		found := false
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Text, NextPageID FROM page_text WHERE ID = ? LIMIT 1", pageID).Scan(&text, &nextPageID); err == nil {
				found = true
			}
		}
		if found && s.locale != 0 && int(s.locale) < len(localeNames) {
			// QueryHandler.cpp:303-307: a non-enUS session reads the
			// page_text_locale row; GetLocaleString overrides only a
			// non-empty string.
			var locText sql.NullString
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Text FROM page_text_locale WHERE ID = ? AND locale = ?", pageID, localeNames[s.locale]).Scan(&locText); err == nil && locText.Valid && locText.String != "" {
				text = locText.String
			}
		}

		buf := protocol.NewBuffer(32 + len(text))
		buf.WriteU32(pageID)
		if !found {
			// QueryHandler.cpp:296-299: a missing page answers "Item page missing."
			// with a zero next page, ending the chain.
			buf.WriteCString("Item page missing.")
			buf.WriteU32(0)
			_ = s.write(uint16(protocol.OpcodeSMSG_PAGE_TEXT_QUERY_RESPONSE), buf.Bytes(), true)
			break
		}
		buf.WriteCString(text)
		buf.WriteU32(nextPageID)
		_ = s.write(uint16(protocol.OpcodeSMSG_PAGE_TEXT_QUERY_RESPONSE), buf.Bytes(), true)
		pageID = nextPageID
	}
	return true
}

// handleWrapItem processes CMSG_WRAP_ITEM (0x1D3).
// Reference: WorldSession::HandleWrapItemOpcode (ItemHandler.cpp:836-945).
func (s *session) handleWrapItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	giftBag := payload[0]
	giftSlot := payload[1]
	itemBag := payload[2]
	itemSlot := payload[3]

	giftGUID, giftEntry, _, err := s.inventoryItemAt(ctx, giftBag, giftSlot)
	if err != nil || giftGUID == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	// ItemHandler.cpp:854: the wrapper must be a real wrapper item (cheat arm).
	giftData, giftErr := s.loadItemQueryData(ctx, uint32(giftEntry))
	if giftErr != nil || giftData.Flags&itemTemplateFlagIsWrapper == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}
	targetGUID, targetEntry, _, err := s.inventoryItemAt(ctx, itemBag, itemSlot)
	if err != nil || targetGUID == 0 {
		s.sendEquipError(equipErrItemNotFound, 0)
		return true
	}

	// Cheat check: cannot wrap gift with itself
	if giftGUID == targetGUID {
		s.sendEquipError(equipErrWrappedCantBeWrapped, uint64(targetGUID))
		return true
	}

	// Equipped items cannot be wrapped (ItemHandler.cpp:870-873:
	// Item::IsEquipped is IsEquipmentPos of the stored position — the
	// packet bag byte is 0 or INVENTORY_SLOT_BAG_0 (255)).
	if (itemBag == 0 || itemBag == invSlotBag0) && itemSlot < equipSlotEnd {
		s.sendEquipError(equipErrEquippedCantBeWrapped, uint64(targetGUID))
		return true
	}

	targetData, targetErr := s.loadItemQueryData(ctx, uint32(targetEntry))
	var targetInstanceFlags int64
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB

		// Already wrapped check (ItemHandler.cpp:876: ITEM_FIELD_GIFTCREATOR set)
		var existingGift uint32
		if err := cdb.QueryRowContext(ctx, "SELECT entry FROM character_gifts WHERE item_guid = ? LIMIT 1", targetGUID).Scan(&existingGift); err == nil && existingGift != 0 {
			s.sendEquipError(equipErrWrappedCantBeWrapped, uint64(targetGUID))
			return true
		}
		// The same arm also fires on any non-empty gift creator: C++
		// sets ITEM_FIELD_GIFTCREATOR on every traded item
		// (TradeHandler.cpp:483/488), so a previously traded item
		// cannot be wrapped even when its gift row is absent — the
		// gift-row proxy alone let traded items through.
		var targetGiftCreator int64
		if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(giftCreatorGuid, 0) FROM item_instance WHERE guid = ?", targetGUID).Scan(&targetGiftCreator); err == nil && targetGiftCreator != 0 {
			s.sendEquipError(equipErrWrappedCantBeWrapped, uint64(targetGUID))
			return true
		}

		// ItemHandler.cpp:882: bags cannot be wrapped. Item::IsBag
		// (Item.h:102) is InventoryType == INVTYPE_BAG (18), not the
		// container class — quivers/ammo pouches (class QUIVER) count.
		if targetErr == nil && targetData.InventoryType == uint32(itemInventoryTypeBag) {
			s.sendEquipError(equipErrBagsCantBeWrapped, uint64(targetGUID))
			return true
		}

		// ItemHandler.cpp:887: soulbound items cannot be wrapped.
		if err := cdb.QueryRowContext(ctx, "SELECT flags FROM item_instance WHERE guid = ?", targetGUID).Scan(&targetInstanceFlags); err == nil && targetInstanceFlags&int64(itemInstanceFlagSoulbound) != 0 {
			s.sendEquipError(equipErrBoundCantBeWrapped, uint64(targetGUID))
			return true
		}

		// ItemHandler.cpp:893: the TEMPLATE stack limit gates, not the instance
		// count — a stackable item with count 1 still cannot be wrapped.
		if targetErr == nil && targetData.Stackable != 1 {
			s.sendEquipError(equipErrStackableCantBeWrapped, uint64(targetGUID))
			return true
		}

		// ItemHandler.cpp:899: unique (MaxCount>0) items cannot be wrapped.
		if targetErr == nil && targetData.MaxCount > 0 {
			s.sendEquipError(equipErrUniqueCantBeWrapped, uint64(targetGUID))
			return true
		}

		// Consume gift wrapper from inventory (Player::DestroyItemCount arm).
		var wrapperCount uint32
		_ = cdb.QueryRowContext(ctx, "SELECT count FROM item_instance WHERE guid = ?", giftGUID).Scan(&wrapperCount)
		if wrapperCount > 1 {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = count - 1 WHERE guid = ?", giftGUID)
		} else {
			// ItemHandler.cpp:944 destroys the wrapper via
			// DestroyItemCount, so the last wrapper fires
			// ITEM_EVENT_ON_REMOVE (5); a partial stack only decrements.
			s.fireItemRemoveHook(ctx, uint64(giftGUID))
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?", s.playerGUID, giftBag, giftSlot)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", giftGUID)
		}
		s.adjustQuestItemCount(ctx, uint32(giftEntry), 1, false)

		// ItemHandler.cpp:919-933: the item takes the wrapper's entry, then the
		// wrapper->wrapped remap; flags are REPLACED with WRAPPED (0x8) and the
		// original flags are kept in character_gifts for the unwrap path.
		wrappedEntry := uint32(giftEntry)
		switch wrappedEntry {
		case 5042:
			wrappedEntry = 5043
		case 5048:
			wrappedEntry = 5044
		case 17303:
			wrappedEntry = 17302
		case 17304:
			wrappedEntry = 17305
		case 17307:
			wrappedEntry = 17308
		case 21830:
			wrappedEntry = 21831
		}
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_gifts (guid, item_guid, entry, flags) VALUES (?, ?, ?, ?)", s.playerGUID, targetGUID, targetEntry, targetInstanceFlags)
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET itemEntry = ?, flags = ?, giftCreatorGuid = ? WHERE guid = ?", wrappedEntry, uint32(itemInstanceFlagWrapped), s.playerGUID, targetGUID)
		s.adjustQuestItemCount(ctx, uint32(targetEntry), 1, false)
		s.adjustQuestItemCount(ctx, wrappedEntry, 1, true)
		_ = s.sendInventoryItems(ctx)
	}
	return true
}

// durabilityRepairCost computes the copper cost of restoring `lost` durability
// points on item `entry`, discounted by `discountMod`.
// Player::DurabilityRepair (Player.cpp:5024-5066):
//
//	dmultiplier = DurabilityCosts[ItemLevel].WeaponSubClassCost[SubClass] (weapons)
//	            | DurabilityCosts[ItemLevel].ArmorSubClassCost[SubClass]  (armor)
//	            | 0 (anything else)
//	costs = uint32(lost * dmultiplier * double(DurabilityQuality[(Quality+1)*2].Data))
//	costs = uint32(costs * discountMod * sWorld->getRate(RATE_REPAIRCOST))
//	if (costs == 0) costs = 1            // ITEM_QUALITY_ARTIFACT floor
//
// When the DBC rows are absent (missing DurabilityCosts.dbc /
// DurabilityQuality.dbc or no row for the item level), Go keeps the legacy
// 10-copper-per-point heuristic so repairs keep working (documented delta);
// C++ instead logs an error and refuses the repair.
// durabilityRepairCost mirrors the cost arm of Player::DurabilityRepair
// (Player.cpp:5026-5081). It reports ok=false when the DurabilityCosts or
// DurabilityQuality DBC rows are missing or the item template cannot be
// read: C++ logs an error and refuses the repair (return TotalCost without
// repairing), so the caller must skip the item rather than fall back to a
// made-up price.
func (s *session) durabilityRepairCost(ctx context.Context, entry, lost uint32, discountMod float64) (uint32, bool) {
	rate := 1.0
	if s != nil && s.server != nil {
		rate = s.server.Config.RateRepairCost
	}
	if s != nil && s.server != nil && s.server.Data != nil &&
		s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var class, subClass, itemLevel, quality uint32
		if err := s.server.WorldStore.DB.QueryRowContext(ctx,
			`SELECT COALESCE(Class, 0), COALESCE(SubClass, 0), COALESCE(ItemLevel, 0), COALESCE(Quality, 0)
			 FROM item_template WHERE entry = ?`, entry).Scan(&class, &subClass, &itemLevel, &quality); err == nil {
			if dcost, found, derr := s.server.Data.DurabilityCosts(itemLevel); derr == nil && found {
				if qdata, qfound, qerr := s.server.Data.DurabilityQuality((quality + 1) * 2); qerr == nil && qfound {
					var dmultiplier uint32
					switch class {
					case itemClassWeapon: // ITEM_CLASS_WEAPON
						if subClass < 21 {
							dmultiplier = dcost.WeaponSubClassCost[subClass]
						}
					case itemClassArmor: // ITEM_CLASS_ARMOR
						if subClass < 8 {
							dmultiplier = dcost.ArmorSubClassCost[subClass]
						}
					}
					costs := uint32(float64(lost*dmultiplier) * float64(qdata))
					costs = uint32(float64(costs) * discountMod * rate)
					if costs == 0 {
						costs = 1
					}
					return costs, true
				}
			}
		}
	}
	return 0, false
}

// handleRepairItem processes CMSG_REPAIR_ITEM (0x1F8 / 0x2A8).
// Reference: WorldSession::HandleRepairItemOpcode (NPCHandler.cpp:717).
func (s *session) handleRepairItem(ctx context.Context, payload []byte) bool {
	// NPCHandler.cpp:724 (HandleRepairItemOpcode): the packet carries
	// npcGUID + itemGUID + guildBank (8+8+1); a short payload throws out of
	// the read and the repair never runs — drop, never close.
	if !s.playerLoaded || s.player == nil || len(payload) < 17 {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, _ := r.ReadU64()
	itemGUID, _ := r.ReadU64()
	guildBank, _ := r.ReadU8()

	// NPCHandler.cpp:717-731 (HandleRepairItemOpcode): repairs require an
	// interactable repair NPC (UNIT_NPC_FLAG_REPAIR), otherwise silent drop.
	if !s.canInteractWithNPC(ctx, npcGUID, uint64(unitNPCFlagRepair)) {
		return true
	}
	// NPCHandler.cpp:733-735 (HandleRepairItemOpcode) — repairing strips a
	// faked death.
	s.removeFakeDeath()

	// NPCHandler.cpp:734 (HandleRepairItemOpcode): the repair price is scaled
	// by the player's reputation-price discount with the NPC's faction.
	discountMod := s.reputationPriceDiscount(ctx, npcGUID)

	if s.server == nil || s.server.CharactersStore == nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	var wdb *sql.DB
	if s.server.WorldStore != nil {
		wdb = s.server.WorldStore.DB
	}

	getMaxDurability := func(entry uint32) uint32 {
		var maxD uint32
		if wdb != nil {
			_ = wdb.QueryRowContext(ctx, "SELECT MaxDurability FROM item_template WHERE entry = ?", entry).Scan(&maxD)
		}
		if maxD == 0 && cdb != nil {
			_ = cdb.QueryRowContext(ctx, "SELECT MaxDurability FROM item_template WHERE entry = ?", entry).Scan(&maxD)
		}
		return maxD
	}

	if itemGUID != 0 {
		rawGUID := itemGUID & 0x0000FFFFFFFFFFFF
		var itemEntry, durability uint32
		err := cdb.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.durability
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND (ci.item = ? OR ii.guid = ?) LIMIT 1`,
			s.playerGUID, rawGUID, rawGUID).Scan(&itemEntry, &durability)
		if err != nil {
			// C++ GetItemByGuid (used by HandleRepairItemOpcode) only resolves
			// the player's own items, so the fallback still requires an
			// inventory row owned by this player — never any item_instance row.
			err = cdb.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.durability
				FROM item_instance AS ii
				JOIN character_inventory AS ci ON ci.item = ii.guid
				WHERE ii.guid = ? AND ci.guid = ? LIMIT 1`, rawGUID, s.playerGUID).Scan(&itemEntry, &durability)
			if err != nil {
				return true
			}
		}
		maxDurability := getMaxDurability(itemEntry)
		if maxDurability > durability {
			cost, costOK := s.durabilityRepairCost(ctx, itemEntry, maxDurability-durability, discountMod)
			if !costOK {
				// Player::DurabilityRepair (Player.cpp:5036-5047): no
				// DBC cost rows, no repair.
				return true
			}
			repaired := false
			if guildBank != 0 {
				// Player::DurabilityRepair (Player.cpp:5084): guild-bank
				// repairs draw from the guild bank; failure leaves the item
				// unrepaired — no personal-money fallback.
				if s.player.GuildID != 0 && s.guildBankWithdrawMoneyForRepair(ctx, s.player.GuildID, cost) {
					repaired = true
				}
			} else if s.player.Money >= cost {
				s.modifyPlayerMoney(ctx, -int32(cost))
				// Player::DurabilityRepair (Player.cpp:5096) pays through
				// ModifyMoney -> SetMoney -> MoneyChanged, so the
				// required-money quest scan runs on the repair.
				s.questMoneyChanged(ctx)
				_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
				repaired = true
			}
			if repaired {
				_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", maxDurability, rawGUID)
				_ = s.sendInventoryItems(ctx)
				s.sendPlayerUpdate()
			}
		}
	} else {
		type repairItem struct {
			guid uint64
			cost uint32
			maxD uint32
		}
		type rawItem struct {
			guid  uint64
			entry uint32
			curD  uint32
		}
		var rawItems []rawItem
		// Player::DurabilityRepairAll (Player.cpp:4996-5007): only equipped,
		// backpack, and carried-bag-interior items are repaired — "bank,
		// buyback and keys not repaired". bag = 0 AND slot < 39 covers equipped
		// (0..18), the bag slots themselves (19..22, no durability), and the
		// backpack (23..38); the subselect covers interiors of the carried bags
		// (bag slots 19..22). Bank slots (39..66), bank-bag interiors, and the
		// keyring are excluded.
		rows, err := cdb.QueryContext(ctx,
			`SELECT ii.guid, ii.itemEntry, ii.durability
			 FROM character_inventory AS ci
			 JOIN item_instance AS ii ON ii.guid = ci.item
			 LEFT JOIN character_inventory AS cbag
			   ON cbag.guid = ci.guid AND cbag.bag = 0 AND cbag.item = ci.bag
			 WHERE ci.guid = ?
			   AND ((ci.bag = 0 AND ci.slot < ?)
			        OR ci.bag IN (SELECT item FROM character_inventory
			                      WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))
			 ORDER BY CASE WHEN ci.bag = 0 THEN 0 ELSE 1 END, COALESCE(cbag.slot, 0), ci.slot`,
			s.playerGUID, invSlotItemEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
		if err == nil {
			for rows.Next() {
				var it rawItem
				if err := rows.Scan(&it.guid, &it.entry, &it.curD); err == nil {
					rawItems = append(rawItems, it)
				}
			}
			rows.Close()

			var toRepair []repairItem
			for _, it := range rawItems {
				maxD := getMaxDurability(it.entry)
				if maxD > it.curD {
					if cost, costOK := s.durabilityRepairCost(ctx, it.entry, maxD-it.curD, discountMod); costOK {
						toRepair = append(toRepair, repairItem{guid: it.guid, cost: cost, maxD: maxD})
					}
				}
			}

			if len(toRepair) > 0 {
				if guildBank != 0 {
					// Player::DurabilityRepairAll -> Player::DurabilityRepair
					// (Player.cpp:5084): each item draws from the guild bank
					// independently; items the guild cannot cover stay damaged.
					repaired := false
					if s.player.GuildID != 0 {
						for _, item := range toRepair {
							if s.guildBankWithdrawMoneyForRepair(ctx, s.player.GuildID, item.cost) {
								_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", item.maxD, item.guid)
								repaired = true
							}
						}
					}
					if repaired {
						_ = s.sendInventoryItems(ctx)
						s.sendPlayerUpdate()
					}
				} else {
					// Player::DurabilityRepairAll -> Player::DurabilityRepair
					// (Player.cpp:5089-5096): each item is gated on the
					// player's money INDEPENDENTLY — affordable items are
					// repaired and deducted one by one in slot order; an
					// unaffordable item stays damaged and the loop continues.
					// NOT all-or-nothing.
					repaired := false
					for _, item := range toRepair {
						if s.player.Money >= item.cost {
							s.modifyPlayerMoney(ctx, -int32(item.cost))
							// Player::DurabilityRepairAll (Player.cpp:4996-5010)
							// repairs per item through ModifyMoney -> SetMoney
							// -> MoneyChanged, so the required-money quest scan
							// runs on each repair.
							s.questMoneyChanged(ctx)
							_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", item.maxD, item.guid)
							repaired = true
						}
					}
					if repaired {
						_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
						_ = s.sendInventoryItems(ctx)
						s.sendPlayerUpdate()
					}
				}
			}
		}
	}
	return true
}

// durabilityLossAll reduces durability on items by a percentage (e.g. 0.10 on death, 0.25 on spirit resurrect).
// If inventory is false, only equipped items (bag == 0 and slot < 19) lose durability.
// If inventory is true, both equipped and inventory/bag items lose durability.
// Reference: Player::DurabilityLossAll (Player.cpp:4890-4932).
func (s *session) durabilityLossAll(ctx context.Context, percent float64, inventory bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	// Player::DurabilityPointsLoss (Player.cpp:4960-4962):
	// SPELL_AURA_PREVENT_DURABILITY_LOSS (289) suppresses all durability loss.
	if s.hasAuraType(spellAuraPreventDurabilityLoss) {
		return
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB

	query := `SELECT ci.item, ii.itemEntry, ii.durability
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.durability > 0`
	// Player::DurabilityLossAll (Player.cpp:4890-4914): inventory=true
	// covers equipped + backpack + interiors of carried bags only — bank
	// slots, bank-bag interiors and the keyring never lose durability.
	// The bag=0 arm spans slot < 39 (bag slots 19..22 carry no durability
	// and are skipped by the maxDur==0 arm below).
	queryArgs := []any{s.playerGUID}
	if !inventory {
		query += ` AND ci.bag = 0 AND ci.slot < 19`
	} else {
		query += ` AND ((ci.bag = 0 AND ci.slot < ?) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`
		queryArgs = append(queryArgs, invSlotItemEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
	}

	rows, err := cdb.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return
	}
	defer rows.Close()

	type itemLoss struct {
		guid      uint64
		itemEntry uint32
		curDur    uint32
	}
	var items []itemLoss
	for rows.Next() {
		var guid uint64
		var itemEntry, curDur uint32
		if err := rows.Scan(&guid, &itemEntry, &curDur); err == nil {
			items = append(items, itemLoss{guid: guid, itemEntry: itemEntry, curDur: curDur})
		}
	}

	maxDurCache := make(map[uint32]uint32)
	type itemDurUpdate struct {
		guid   uint64
		newDur uint32
	}
	var updates []itemDurUpdate

	for _, itm := range items {
		maxDur, ok := maxDurCache[itm.itemEntry]
		if !ok {
			_ = wdb.QueryRowContext(ctx, "SELECT MaxDurability FROM item_template WHERE entry = ?", itm.itemEntry).Scan(&maxDur)
			maxDurCache[itm.itemEntry] = maxDur
		}
		if maxDur == 0 {
			continue
		}
		loss := uint32(float64(maxDur) * percent)
		if loss < 1 {
			loss = 1
		}
		var newDur uint32
		if itm.curDur > loss {
			newDur = itm.curDur - loss
		} else {
			newDur = 0
		}
		updates = append(updates, itemDurUpdate{guid: itm.guid, newDur: newDur})
	}

	for _, up := range updates {
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", up.newDur, up.guid)
	}

	if len(updates) > 0 {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}

// durabilityPointsLossAll mirrors Player::DurabilityPointsLossAll
// (Player.cpp:4934-4958): a flat point loss on every equipped item, or on
// every item when inventory is true. Negative points restore durability,
// clamped at max. Follows the Go durability convention (DB-backed + inventory
// refresh; the _ApplyItemMods stat strip on the 0-crossing stays unbridged,
// same as durabilityLossAll/rollDurabilityLossOnHit). The
// SPELL_AURA_PREVENT_DURABILITY_LOSS (289) gate of Player::DurabilityPointsLoss
// (Player.cpp:4960-4962) applies at the top of both batch paths.
func (s *session) durabilityPointsLossAll(ctx context.Context, points int32, inventory bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	if s.hasAuraType(spellAuraPreventDurabilityLoss) {
		return
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB

	query := `SELECT ci.item, ii.itemEntry, ii.durability
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ?`
	// Player::DurabilityPointsLossAll (Player.cpp:4934-4958): same
	// inventory=true scope as DurabilityLossAll — equipped + backpack +
	// interiors of carried bags only, never bank/keyring rows.
	queryArgs := []any{s.playerGUID}
	if !inventory {
		query += ` AND ci.bag = 0 AND ci.slot < 19`
	} else {
		query += ` AND ((ci.bag = 0 AND ci.slot < ?) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`
		queryArgs = append(queryArgs, invSlotItemEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
	}

	rows, err := cdb.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return
	}
	defer rows.Close()

	type itemLoss struct {
		guid      uint64
		itemEntry uint32
		curDur    uint32
	}
	var items []itemLoss
	for rows.Next() {
		var guid uint64
		var itemEntry, curDur uint32
		if err := rows.Scan(&guid, &itemEntry, &curDur); err == nil {
			items = append(items, itemLoss{guid: guid, itemEntry: itemEntry, curDur: curDur})
		}
	}

	maxDurCache := make(map[uint32]uint32)
	type itemDurUpdate struct {
		guid   uint64
		newDur uint32
	}
	var updates []itemDurUpdate

	for _, itm := range items {
		maxDur, ok := maxDurCache[itm.itemEntry]
		if !ok {
			_ = wdb.QueryRowContext(ctx, "SELECT MaxDurability FROM item_template WHERE entry = ?", itm.itemEntry).Scan(&maxDur)
			maxDurCache[itm.itemEntry] = maxDur
		}
		if maxDur == 0 {
			continue
		}
		// Player::DurabilityPointsLoss (Player.cpp:4960-4991): clamped at
		// zero and at max durability.
		nd := int64(itm.curDur) - int64(points)
		if nd < 0 {
			nd = 0
		}
		if nd > int64(maxDur) {
			nd = int64(maxDur)
		}
		if uint32(nd) != itm.curDur {
			updates = append(updates, itemDurUpdate{guid: itm.guid, newDur: uint32(nd)})
		}
	}

	for _, up := range updates {
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", up.newDur, up.guid)
	}

	if len(updates) > 0 {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}

// durabilityPointsLoss mirrors Player::DurabilityPointsLoss (Player.cpp:4960-4991)
// for a single item instance: the SPELL_AURA_PREVENT_DURABILITY_LOSS (289)
// gate, then a clamp to [0, MaxDurability]. A max-0 item carries no
// durability and is skipped, the batch-path convention. The _ApplyItemMods
// stat strip on the 0-crossing stays unbridged, same as the batch paths.
// A changed value refreshes this player's inventory when the item is theirs;
// an item instance owned by another player is still mutated (C++ takes a
// bare Item* with no ownership check) but only its owner's client refresh
// is missing, a documented delta with no live Lua path to it.
func (s *session) durabilityPointsLoss(ctx context.Context, itemGUID uint64, points int32) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || itemGUID == 0 {
		return
	}
	if s.hasAuraType(spellAuraPreventDurabilityLoss) {
		return
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	var entry uint32
	var curDur int64
	if err := cdb.QueryRowContext(ctx, `SELECT itemEntry, COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`, itemGUID).Scan(&entry, &curDur); err != nil {
		return
	}
	var maxDur int64
	_ = wdb.QueryRowContext(ctx, `SELECT MaxDurability FROM item_template WHERE entry = ?`, entry).Scan(&maxDur)
	if maxDur == 0 {
		return
	}
	nd := curDur - int64(points)
	if nd < 0 {
		nd = 0
	}
	if nd > maxDur {
		nd = maxDur
	}
	if nd == curDur {
		return
	}
	if _, err := cdb.ExecContext(ctx, `UPDATE item_instance SET durability = ? WHERE guid = ?`, nd, itemGUID); err != nil {
		return
	}
	var owned int
	if err := cdb.QueryRowContext(ctx, `SELECT 1 FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&owned); err == nil {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}

// durabilityLoss mirrors Player::DurabilityLoss (Player.cpp:4916-4932): a
// max-0 or absent item loses nothing; otherwise the loss is
// uint32(max*percent) floored at 1 point, applied via durabilityPointsLoss.
// A negative percent would wrap to a huge uint32 loss in C++ and zero the
// item, so it is folded to a max-int32 loss here; NaN never reaches the
// cast (Go float-to-uint conversion of NaN is implementation-defined).
func (s *session) durabilityLoss(ctx context.Context, itemGUID uint64, percent float64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || itemGUID == 0 || math.IsNaN(percent) {
		return
	}
	var entry uint32
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT itemEntry FROM item_instance WHERE guid = ? LIMIT 1`, itemGUID).Scan(&entry); err != nil {
		return
	}
	var maxDur uint32
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT MaxDurability FROM item_template WHERE entry = ?`, entry).Scan(&maxDur)
	if maxDur == 0 {
		return
	}
	var loss uint32
	if percent < 0 {
		loss = math.MaxInt32
	} else {
		loss = uint32(float64(maxDur) * percent)
		if loss < 1 {
			loss = 1
		}
	}
	s.durabilityPointsLoss(ctx, itemGUID, int32(loss))
}

// durabilityRepairItem mirrors one Player::DurabilityRepair call
// (Player.cpp:5012-5101) on an already-resolved item row: it returns the
// copper charged and whether the durability write ran. Cost=false always
// restores to max for free; cost=true with nothing lost restores for free;
// cost=true with lost durability charges via durabilityRepairCost, and a
// missing DBC cost row, a guild-bank refusal (including no guild when
// guildBank is set), or insufficient personal money all refuse the repair
// without touching the item, exactly as C++. The _ApplyItemMods reapply
// for a repaired equipped item that was fully broken stays unbridged.
func (s *session) durabilityRepairItem(ctx context.Context, itemGUID uint64, entry, curDur, maxDur uint32, cost bool, discountMod float64, guildBank bool) (uint32, bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || maxDur == 0 {
		return 0, false
	}
	if !cost || curDur >= maxDur {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET durability = ? WHERE guid = ?`, maxDur, itemGUID)
		return 0, true
	}
	lost := maxDur - curDur
	price, ok := s.durabilityRepairCost(ctx, entry, lost, discountMod)
	if !ok {
		return 0, false
	}
	if guildBank {
		if s.player.GuildID == 0 || !s.guildBankWithdrawMoneyForRepair(ctx, s.player.GuildID, price) {
			return 0, false
		}
	} else {
		if s.player.Money < price {
			return 0, false
		}
		s.modifyPlayerMoney(ctx, -int32(price))
		// Player::DurabilityRepair (Player.cpp:5096) pays through
		// ModifyMoney -> SetMoney -> MoneyChanged, so the required-money
		// quest scan runs on the repair.
		s.questMoneyChanged(ctx)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, `UPDATE characters SET money = ? WHERE guid = ?`, s.player.Money, s.playerGUID)
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET durability = ? WHERE guid = ?`, maxDur, itemGUID)
	return price, true
}

// durabilityRepairByPos mirrors Player::DurabilityRepair's GetItemByPos
// resolution (Player.cpp:5012-5014) for the Eluna position encoding
// (bag<<8)|slot: bag 255 is the main inventory (Go bag 0, any slot —
// equipment, backpack, bank and keyring rows alike), bags 19-22 and 67-73
// are carried/bank bag interiors resolved through the bag item's slot row.
// Any other bag, a missing bag, or a missing item returns 0.
func (s *session) durabilityRepairByPos(ctx context.Context, pos uint16, cost bool, discountMod float64, guildBank bool) (uint32, bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, false
	}
	cdb := s.server.CharactersStore.DB
	bag := pos >> 8
	slot := uint8(pos & 0xff)
	var dbBag int64
	switch {
	case bag == 255:
		dbBag = 0
	case (bag >= 19 && bag < 23) || (bag >= 67 && bag < 74):
		var bagItem int64
		if err := cdb.QueryRowContext(ctx, `SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? AND item != 0 LIMIT 1`, s.playerGUID, bag).Scan(&bagItem); err != nil || bagItem == 0 {
			return 0, false
		}
		dbBag = bagItem
	default:
		return 0, false
	}
	var itemGUID int64
	if err := cdb.QueryRowContext(ctx, `SELECT item FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ? AND item != 0 LIMIT 1`, s.playerGUID, dbBag, slot).Scan(&itemGUID); err != nil || itemGUID == 0 {
		return 0, false
	}
	var entry uint32
	var curDur int64
	if err := cdb.QueryRowContext(ctx, `SELECT itemEntry, COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`, itemGUID).Scan(&entry, &curDur); err != nil {
		return 0, false
	}
	var maxDur uint32
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT MaxDurability FROM item_template WHERE entry = ?`, entry).Scan(&maxDur)
	}
	if maxDur == 0 {
		return 0, false
	}
	return s.durabilityRepairItem(ctx, uint64(itemGUID), entry, uint32(curDur), maxDur, cost, discountMod, guildBank)
}

// durabilityRepairAll mirrors Player::DurabilityRepairAll (Player.cpp:4996-5010):
// bag-0 slots 0..38 plus carried-bag interiors, bank/buyback/keyring
// excluded; each item repairs independently (a refused item does not stop
// the rest) and the charged costs accumulate.
func (s *session) durabilityRepairAll(ctx context.Context, cost bool, discountMod float64, guildBank bool) uint32 {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, ii.durability
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ((ci.bag = 0 AND ci.slot < ?) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`,
		s.playerGUID, invSlotItemEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
	if err != nil {
		return 0
	}
	defer rows.Close()
	type repairRow struct {
		guid   uint64
		entry  uint32
		curDur uint32
	}
	var items []repairRow
	for rows.Next() {
		var r repairRow
		if err := rows.Scan(&r.guid, &r.entry, &r.curDur); err == nil {
			items = append(items, r)
		}
	}
	rows.Close()
	var total uint32
	changed := false
	for _, it := range items {
		var maxDur uint32
		_ = wdb.QueryRowContext(ctx, `SELECT MaxDurability FROM item_template WHERE entry = ?`, it.entry).Scan(&maxDur)
		if maxDur == 0 {
			continue
		}
		price, repaired := s.durabilityRepairItem(ctx, it.guid, it.entry, it.curDur, maxDur, cost, discountMod, guildBank)
		total += price
		changed = changed || repaired
	}
	if changed {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
	return total
}

// durabilityLossChanceOnHit folds TrinityCore's DurabilityLossChance.Damage
// config (World.cpp:619, default 0.5): roll_chance_f(rate) is a percent roll,
// so 0.5 means a 0.5% chance per hit. There is no Go rate config (runes.go
// precedent), so the default is folded as a constant.
const durabilityLossChanceOnHit = 0.005

// rollDurabilityLossOnHit mirrors the two random-durability arms of
// Unit::DealDamage (Unit.cpp:906-913 HIT TAKEN on a player victim, 925-931 HIT
// DONE by a player attacker): on a non-lethal hit with damage > 0 the side
// rolls DurabilityLossChance.Damage and loses 1 durability point on a random
// equipment slot (urand(0, EQUIPMENT_SLOT_END-1)). The two arms roll
// independently — call once per side.
// The SPELL_AURA_PREVENT_DURABILITY_LOSS (289) gate of
// Player::DurabilityPointsLoss (Player.cpp:4960-4962) applies here via
// hasAuraType, the same gate the batch paths use. Documented no-bridge arm:
// the _ApplyItemMods stat strip on the 0-crossing (Go's durability model is
// DB-backed with a full inventory refresh, the durabilityLossAll precedent —
// stats are not re-derived on durability changes).
func (s *session) rollDurabilityLossOnHit(ctx context.Context, damage uint32) {
	if s == nil || s.player == nil || damage == 0 || ctx == nil {
		return
	}
	if s.hasAuraType(spellAuraPreventDurabilityLoss) {
		return
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	// roll_chance_f(rate): percent roll against DurabilityLossChance.Damage.
	if rand.Float64() >= durabilityLossChanceOnHit {
		return
	}
	// DurabilityPointLossForEquipSlot: GetItemByPos(INVENTORY_SLOT_BAG_0,
	// slot) — a random equipment slot 0..EQUIPMENT_SLOT_END-1; no item in
	// the slot is a silent no-op.
	slot := uint32(rand.Intn(int(equipmentSlotEnd)))
	cdb := s.server.CharactersStore.DB
	var itemGUID uint64
	var curDur uint32
	err := cdb.QueryRowContext(ctx, `SELECT ci.item, ii.durability
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot = ? LIMIT 1`,
		s.playerGUID, slot).Scan(&itemGUID, &curDur)
	if err != nil || curDur == 0 {
		return
	}
	// DurabilityPointsLoss(item, 1): clamped at zero; an unchanged value
	// (already zero) writes nothing.
	newDur := curDur - 1
	_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET durability = ? WHERE guid = ?", newDur, itemGUID)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
}

// handleSocketGems processes CMSG_SOCKET_GEMS (0x347).
// Reference: WorldSession::HandleSocketOpcode (ItemHandler.cpp:947).
func (s *session) handleSocketGems(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 32 {
		return true
	}
	r := protocol.NewReader(payload)
	itemGUID, err := r.ReadU64()
	if err != nil || itemGUID == 0 {
		return true
	}
	var gemGUIDs [3]uint64
	for i := 0; i < 3; i++ {
		gemGUIDs[i], _ = r.ReadU64()
	}

	// Cheat check: cannot socket the same gem multiple times
	if (gemGUIDs[0] != 0 && (gemGUIDs[0] == gemGUIDs[1] || gemGUIDs[0] == gemGUIDs[2])) ||
		(gemGUIDs[1] != 0 && gemGUIDs[1] == gemGUIDs[2]) {
		return true
	}

	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	cdb := s.server.CharactersStore.DB

	rawTargetGUID := itemGUID & 0x0000FFFFFFFFFFFF
	var targetEntry uint32
	var targetBag, targetSlot uint8
	var currentEnchants string
	err = cdb.QueryRowContext(ctx, `SELECT ii.itemEntry, ci.bag, ci.slot, COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND (ci.item = ? OR ii.guid = ?) LIMIT 1`,
		s.playerGUID, rawTargetGUID, rawTargetGUID).Scan(&targetEntry, &targetBag, &targetSlot, &currentEnchants)
	if err != nil {
		return true
	}

	var targetSockets [3]uint32
	var targetSocketBonus uint32
	if targetData, err := s.loadItemQueryData(ctx, targetEntry); err == nil {
		for i := 0; i < 3; i++ {
			targetSockets[i] = targetData.Sockets[i].Color
		}
		targetSocketBonus = targetData.SocketBonus
	} else if cdb != nil {
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(socketColor_1, 0), COALESCE(socketColor_2, 0), COALESCE(socketColor_3, 0), COALESCE(socketBonus, 0) FROM item_template WHERE entry = ?", targetEntry).Scan(&targetSockets[0], &targetSockets[1], &targetSockets[2], &targetSocketBonus)
	}

	var gemEnchants [3]uint32
	var gemColors [3]uint32
	var gemEntries [3]uint32
	// ItemHandler.cpp:988-990 — GemProps[i]==nullptr skips the whole i
	// iteration of the placement loop; tracked so the Go fallback
	// (gemPropID-as-enchant, color 14) never feeds the color rules.
	var gemPropsKnown [3]bool
	for i := 0; i < 3; i++ {
		if gemGUIDs[i] == 0 {
			continue
		}
		rawGemGUID := gemGUIDs[i] & 0x0000FFFFFFFFFFFF
		var gemEntry uint32
		err := cdb.QueryRowContext(ctx, `SELECT ii.itemEntry
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND (ci.item = ? OR ii.guid = ?) LIMIT 1`,
			s.playerGUID, rawGemGUID, rawGemGUID).Scan(&gemEntry)
		if err != nil {
			// ItemHandler.cpp:982-984 — a nonzero gem guid whose item is
			// not in the inventory resolves Gems[i] to nullptr; the
			// placement loop then skips the iteration (GemProps[i]==
			// nullptr) and the socket is cleared, never a reject.
			continue
		}
		gemEntries[i] = gemEntry

		var gemPropID uint32
		if gemData, err := s.loadItemQueryData(ctx, gemEntry); err == nil {
			gemPropID = gemData.GemProperties
		} else if cdb != nil {
			_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(GemProperties, 0) FROM item_template WHERE entry = ?", gemEntry).Scan(&gemPropID)
		}

		if s.server.Data != nil {
			if gp, ok, _ := s.server.Data.GemProperties(gemPropID); ok {
				gemEnchants[i] = gp.EnchantID
				gemColors[i] = gp.Type
				gemPropsKnown[i] = true
			}
		}
		// ItemHandler.cpp: GemEnchants[i] = GemProps[i] ? GemProps[i]->EnchantID : 0 —
		// on DBC miss the slot is cleared, never fabricated.
	}

	// Parse existing 36 ints from enchantments column
	fields := strings.Fields(currentEnchants)
	var enchants [36]uint32
	for i := 0; i < len(fields) && i < 36; i++ {
		if val, err := strconv.ParseUint(fields[i], 10, 32); err == nil {
			enchants[i] = uint32(val)
		}
	}

	// UNIT 1 — ItemHandler.cpp:985-1013 socket placement rules. GemProps[i]
	// lookup failure skips the whole i iteration (continue), so only
	// gemPropsKnown slots are checked. Violations are silent rejects
	// (C++ return;), never equip errors.
	firstPrismatic := 0
	for firstPrismatic < 3 && targetSockets[firstPrismatic] != 0 {
		firstPrismatic++
	}
	for i := 0; i < 3; i++ {
		if !gemPropsKnown[i] {
			continue
		}
		if targetSockets[i] == 0 {
			// Gem into a socketless slot: only a prismatic (extra) socket
			// may take it, and only in the first colorless position
			// (PRISMATIC_ENCHANTMENT_SLOT = 6 -> field 18).
			if enchants[18] == 0 || i != firstPrismatic {
				return true
			}
			continue
		}
		if targetSockets[i] == socketColorMeta && gemColors[i] != socketColorMeta {
			return true
		}
		if targetSockets[i] != socketColorMeta && gemColors[i] == socketColorMeta {
			return true
		}
	}

	// Resolve the old gems still sitting in the sockets (SpellItemEnchantment
	// SrcItemID), needed by the uniqueness checks below.
	var oldGemSrc [3]uint32
	if s.server.Data != nil {
		for i := 0; i < 3; i++ {
			if eid := enchants[6+3*i]; eid != 0 {
				if en, found, _ := s.server.Data.SpellItemEnchantment(eid); found {
					oldGemSrc[i] = en.SrcItemID
				}
			}
		}
	}

	// UNITS 2-3 — ItemHandler.cpp:1021-1101 unique-equipped / limit-category
	// checks among the sockets being set, plus the CanEquipUniqueItem
	// (Player.cpp:25331-25375) equipment scan for equipped targets.
	if errCode := s.socketUniquenessChecks(ctx, targetBag, targetSlot, gemEntries, oldGemSrc); errCode != equipErrOk {
		s.sendEquipError(errCode, itemGUID)
		return true
	}

	// Slot 2: Sock 1 (index 6), slot 3: Sock 2 (9), slot 4: Sock 3 (12),
	// slot 5: bonus (15). C++ writes only slots with a new gem
	// (ItemHandler.cpp:1117-1119) — unsupplied sockets keep their old
	// gems — and each write is a full SetEnchantment triple zeroing
	// duration/charges. The bonus slot is touched only when the
	// GemsFitSockets state flips (ItemHandler.cpp:1128-1135); with no
	// colored sockets GemsFitSockets is true on both sides, so a stale
	// bonus survives. The pre-write triples feed the
	// SMSG_ENCHANTMENTLOG pair below.
	oldSocketEnchants := [4]uint32{enchants[6], enchants[9], enchants[12], enchants[15]}
	oldSocketTriples := [4][3]uint32{
		{enchants[6], enchants[7], enchants[8]},
		{enchants[9], enchants[10], enchants[11]},
		{enchants[12], enchants[13], enchants[14]},
		{enchants[15], enchants[16], enchants[17]},
	}
	// Old gem colors via SrcItemID -> GemProperties.Type
	// (Item.cpp:899-918); any lookup miss leaves color 0.
	var oldGemColors [3]uint32
	for i := 0; i < 3; i++ {
		if oldGemSrc[i] == 0 || s.server.Data == nil {
			continue
		}
		if gd, gerr := s.loadItemQueryData(ctx, oldGemSrc[i]); gerr == nil {
			if gp, ok, _ := s.server.Data.GemProperties(gd.GemProperties); ok {
				oldGemColors[i] = gp.Type
			}
		}
	}
	gemsFit := func(ids, colors [3]uint32) bool {
		for i := 0; i < 3; i++ {
			if targetSockets[i] == 0 {
				continue
			}
			if ids[i] == 0 || (colors[i]&targetSockets[i]) == 0 {
				return false
			}
		}
		return true
	}
	oldFit := gemsFit([3]uint32{enchants[6], enchants[9], enchants[12]}, oldGemColors)
	var finalIDs, finalColors [3]uint32
	for i := 0; i < 3; i++ {
		if gemEnchants[i] != 0 {
			finalIDs[i] = gemEnchants[i]
			finalColors[i] = gemColors[i]
			enchants[6+3*i] = gemEnchants[i]
			enchants[7+3*i] = 0
			enchants[8+3*i] = 0
		} else {
			finalIDs[i] = enchants[6+3*i]
			finalColors[i] = oldGemColors[i]
		}
	}
	if newFit := gemsFit(finalIDs, finalColors); newFit != oldFit {
		if newFit {
			enchants[15] = targetSocketBonus
		} else {
			enchants[15] = 0
		}
		enchants[16] = 0
		enchants[17] = 0
	}

	// Serialize updated enchantments
	encParts := make([]string, 36)
	for i := 0; i < 36; i++ {
		encParts[i] = strconv.FormatUint(uint64(enchants[i]), 10)
	}
	newEncStr := strings.Join(encParts, " ")
	_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET enchantments = ? WHERE guid = ?", newEncStr, rawTargetGUID)

	// Item::SetEnchantment logging (Item.cpp:842-848): each changed socket /
	// bonus slot logs the removed enchant (empty caster GUID) then the new
	// enchant (caster = the socketing player) through the item owner's
	// session (ItemHandler.cpp:791-798). Identical ids log nothing — the
	// SetEnchantment identical-write early return (Item.cpp:835).
	newSocketEnchants := [4]uint32{enchants[6], enchants[9], enchants[12], enchants[15]}
	for i := 0; i < 4; i++ {
		if oldSocketTriples[i] == [3]uint32{enchants[6+3*i], enchants[7+3*i], enchants[8+3*i]} {
			continue
		}
		if oldSocketEnchants[i] != 0 {
			s.sendEnchantmentLog(s.playerGUID, 0, targetEntry, oldSocketEnchants[i])
		}
		if newSocketEnchants[i] != 0 {
			s.sendEnchantmentLog(s.playerGUID, s.playerGUID, targetEntry, newSocketEnchants[i])
		}
	}

	// Consume the socketed gems — only when GemEnchants[i] resolved (ItemHandler.cpp:1119).
	for index, gemGUID := range gemGUIDs {
		if gemGUID != 0 && gemEnchants[index] != 0 {
			rawGemGUID := gemGUID & 0x0000FFFFFFFFFFFF
			// ItemHandler.cpp:1121 destroys each socketed gem via
			// DestroyItem, so every consumed gem fires
			// ITEM_EVENT_ON_REMOVE (5).
			s.fireItemRemoveHook(ctx, rawGemGUID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ? AND guid = ?", rawGemGUID, s.playerGUID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", rawGemGUID)
			s.adjustQuestItemCount(ctx, gemEntries[index], 1, false)
			s.despawnItem(rawGemGUID)
		}
	}

	// ItemHandler.cpp:1139-1140: socketing clears the BOP-tradeable window
	// (RemoveTradeableItem has no twin; ClearSoulboundTradeable bridged).
	s.clearSoulboundTradeable(ctx, rawTargetGUID)

	// SMSG_SOCKET_GEMS_RESULT (0x50B) goes LAST per HandleSocketOpcode's
	// itemTarget->SendUpdateSockets() (ItemHandler.cpp:1142).
	resBuf := protocol.NewBuffer(24)
	resBuf.WriteU64(itemGUID)
	resBuf.WriteU32(enchants[6])
	resBuf.WriteU32(enchants[9])
	resBuf.WriteU32(enchants[12])
	resBuf.WriteU32(enchants[15])
	_ = s.write(uint16(protocol.OpcodeSMSG_SOCKET_GEMS_RESULT), resBuf.Bytes(), true)

	if targetBag == 0 && targetSlot < equipSlotEnd {
		s.syncEquipmentCache(ctx)
	}
	_ = s.sendInventoryItems(ctx)
	return true
}

// socketUniquenessChecks mirrors the unique-equipped / limit-category legs of
// WorldSession::HandleSocketOpcode (ItemHandler.cpp:1021-1101) and the
// CanEquipUniqueItem template overload (Player.cpp:25331-25375) it invokes for
// equipped targets. Returns the equip-error code to send, or equipErrOk when
// the socketing is legal. C++ gates the i loop on Gems[i]!=nullptr (the gem
// item exists), not on GemProps — so the gate here is gemEntries[i]!=0.
func (s *session) socketUniquenessChecks(ctx context.Context, targetBag, targetSlot uint8, gemEntries [3]uint32, oldGemSrc [3]uint32) uint8 {
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if s.server.Data == nil || cdb == nil || wdb == nil {
		return equipErrOk
	}
	type gemInfo struct {
		flags    uint32
		category uint32
	}
	var info [3]gemInfo
	var isNew [3]bool
	for i := 0; i < 3; i++ {
		if gemEntries[i] == 0 {
			continue
		}
		isNew[i] = true
		if gd, gerr := s.loadItemQueryData(ctx, gemEntries[i]); gerr == nil {
			info[i].flags, info[i].category = gd.Flags, gd.ItemLimitCategory
		} else {
			var fl, cat uint32
			_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(Flags,0), COALESCE(ItemLimitCategory,0) FROM item_template WHERE entry = ?", gemEntries[i]).Scan(&fl, &cat)
			info[i].flags, info[i].category = fl, cat
		}
	}
	var limitNewCount [3]int
	for i := 0; i < 3; i++ {
		if !isNew[i] {
			continue
		}
		// ItemHandler.cpp:1027-1060 — duplicate unique-equippable gem across
		// the three sockets being set: vs new gems by entry, vs surviving
		// old-enchant gems by SrcItemID.
		if info[i].flags&itemFlagUniqueEquippable != 0 {
			for j := 0; j < 3; j++ {
				if i == j {
					continue
				}
				if isNew[j] {
					if gemEntries[j] == gemEntries[i] {
						return equipErrItemUniqueEquippableSocketed
					}
				} else if oldGemSrc[j] != 0 && oldGemSrc[j] == gemEntries[i] {
					return equipErrItemUniqueEquippableSocketed
				}
			}
		}
		// ItemHandler.cpp:1062-1093 — limit-category count over new gems
		// plus surviving old-enchant gems; exceeding the DBC quantity
		// rejects with the same 76 error. (limitEntry->Flags is not checked,
		// exactly as the C++ NOTE states.)
		if info[i].category != 0 {
			quantity, _, found := s.tradeItemLimitCategory(ctx, info[i].category)
			if found {
				n := 0
				for j := 0; j < 3; j++ {
					if isNew[j] {
						if info[j].category == info[i].category {
							n++
						}
					} else if cat, found := s.socketSrcItemCategory(ctx, oldGemSrc[j]); oldGemSrc[j] != 0 && found && cat == info[i].category {
						n++
					}
				}
				limitNewCount[i] = n
				if n > 0 && uint32(n) > quantity {
					return equipErrItemUniqueEquippableSocketed
				}
			}
		}
	}
	// ItemHandler.cpp:1095-1101 — equipped target: CanEquipUniqueItem(Gems[i],
	// slot, max(limit_newcount,0)) per new gem.
	if targetBag != 0 || targetSlot >= equipSlotEnd {
		return equipErrOk
	}
	for i := 0; i < 3; i++ {
		if !isNew[i] {
			continue
		}
		if info[i].flags&itemFlagUniqueEquippable != 0 && s.socketGemClashesEquipped(ctx, gemEntries[i], targetSlot) {
			return equipErrItemUniqueEquipable
		}
		if info[i].category != 0 {
			quantity, _, found := s.tradeItemLimitCategory(ctx, info[i].category)
			if !found {
				continue
			}
			limitCount := limitNewCount[i]
			if limitCount < 0 {
				limitCount = 0
			}
			if uint32(limitCount) > quantity {
				return equipErrItemMaxLimitCategoryEquippedExceeded
			}
			// CanEquipUniqueItem (Player.cpp:25331-25375): the equipped
			// item and gem counts of the category must stay under the
			// DBC quantity; the gem arm answers
			// EQUIP_ERR_ITEM_MAX_COUNT_EQUIPPED_SOCKETED, the item arm
			// EQUIP_ERR_ITEM_MAX_LIMIT_CATEGORY_EQUIPPED_EXCEEDED.
			need := quantity - uint32(limitCount) + 1
			if s.hasItemWithLimitCategoryEquipped(ctx, info[i].category, need, targetSlot) {
				return equipErrItemMaxLimitCategoryEquippedExceeded
			}
			if s.hasGemWithLimitCategoryEquipped(ctx, info[i].category, need, targetSlot) {
				return equipErrItemMaxCountEquippedSocketed
			}
		}
	}
	return equipErrOk
}

// socketSrcItemCategory resolves a SpellItemEnchantment SrcItemID to its
// template's ItemLimitCategory (ItemHandler.cpp:1082-1086). A missing
// gem template reports found=false: GetGemCountWithLimitCategory skips
// such gems entirely (Item.cpp:955-957), never counting them as
// category 0.
func (s *session) socketSrcItemCategory(ctx context.Context, srcItemID uint32) (uint32, bool) {
	if srcItemID == 0 {
		return 0, false
	}
	if gd, gerr := s.loadItemQueryData(ctx, srcItemID); gerr == nil {
		return gd.ItemLimitCategory, true
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, false
	}
	var cat uint32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ItemLimitCategory,0) FROM item_template WHERE entry = ?", srcItemID).Scan(&cat); err != nil {
		return 0, false
	}
	return cat, true
}

// socketEquippedRow is one equipped (bag 0, slot < 19) item with the data the
// HasItem*Equipped scans need (Player.cpp:10312-10401). hasSocket covers the
// prismatic extra socket too (the HasGemWithLimitCategoryEquipped arm,
// Player.cpp:10393); socketColor is the template Socket[0].Color alone,
// which is the gate the HasItemOrGemWithIdEquipped gem pass uses
// (Player.cpp:10338).
type socketEquippedRow struct {
	entry       uint32
	category    uint32
	hasSocket   bool
	socketColor bool
	gemSrc      [3]uint32
	gemCat      [3]uint32
}

func (s *session) socketEquippedRows(ctx context.Context, exceptSlot uint8) []socketEquippedRow {
	if s == nil || s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ii.itemEntry, COALESCE(ii.enchantments,'')
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < 19 AND ci.slot != ?`, s.playerGUID, exceptSlot)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []socketEquippedRow
	for rows.Next() {
		var r socketEquippedRow
		var enchStr string
		if err := rows.Scan(&r.entry, &enchStr); err != nil {
			continue
		}
		if td, terr := s.loadItemQueryData(ctx, r.entry); terr == nil {
			r.category = td.ItemLimitCategory
			r.socketColor = td.Sockets[0].Color != 0
			r.hasSocket = r.socketColor
		} else {
			var cat, sock0 uint32
			_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(ItemLimitCategory,0), COALESCE(socketColor_1,0) FROM item_template WHERE entry = ?", r.entry).Scan(&cat, &sock0)
			r.category, r.socketColor = cat, sock0 != 0
			r.hasSocket = r.socketColor
		}
		var vals [36]uint32
		for fi, f := range strings.Fields(enchStr) {
			if fi >= 36 {
				break
			}
			if v, verr := strconv.ParseUint(f, 10, 32); verr == nil {
				vals[fi] = uint32(v)
			}
		}
		if vals[18] != 0 {
			r.hasSocket = true // prismatic extra socket (Player.cpp HasGemWithLimitCategoryEquipped arm)
		}
		for k := 0; k < 3; k++ {
			if eid := vals[6+3*k]; eid != 0 {
				if en, found, _ := s.server.Data.SpellItemEnchantment(eid); found && en.SrcItemID != 0 {
					r.gemSrc[k] = en.SrcItemID
					if cat, found := s.socketSrcItemCategory(ctx, en.SrcItemID); found {
						r.gemCat[k] = cat
					} else {
						r.gemCat[k] = ^uint32(0)
					}
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// socketGemClashesEquipped mirrors Player::HasItemOrGemWithIdEquipped
// (Player.cpp:10312-10345): equipment stacks are size 1, so any entry hit
// satisfies count 1. The gem pass always applies here — the caller only ever
// passes gems being socketed, which are gem items — and it is gated on the
// template Socket[0].Color alone, not the prismatic extra socket.
func (s *session) socketGemClashesEquipped(ctx context.Context, gemEntry uint32, exceptSlot uint8) bool {
	rows := s.socketEquippedRows(ctx, exceptSlot)
	for _, r := range rows {
		if r.entry == gemEntry {
			return true
		}
	}
	for _, r := range rows {
		if !r.socketColor {
			continue
		}
		for k := 0; k < 3; k++ {
			if r.gemSrc[k] == gemEntry {
				return true
			}
		}
	}
	return false
}

// hasItemWithLimitCategoryEquipped mirrors
// Player::HasItemWithLimitCategoryEquipped (Player.cpp:10350-10375):
// the equipped count of the category reaches count. C++ only answers
// true after adding a matching item, so count 0 needs at least one.
func (s *session) hasItemWithLimitCategoryEquipped(ctx context.Context, category uint32, count uint32, exceptSlot uint8) bool {
	n := s.socketEquippedLimitCount(ctx, category, exceptSlot)
	if count == 0 {
		return n > 0
	}
	return n >= count
}

// hasGemWithLimitCategoryEquipped mirrors
// Player::HasGemWithLimitCategoryEquipped (Player.cpp:10377-10401), same
// count-0 arm as hasItemWithLimitCategoryEquipped.
func (s *session) hasGemWithLimitCategoryEquipped(ctx context.Context, category uint32, count uint32, exceptSlot uint8) bool {
	n := s.socketEquippedGemLimitCount(ctx, category, exceptSlot)
	if count == 0 {
		return n > 0
	}
	return n >= count
}

// socketEquippedLimitCount mirrors Player::HasItemWithLimitCategoryEquipped
// (Player.cpp:10350-10375): equipment count per item is 1.
func (s *session) socketEquippedLimitCount(ctx context.Context, category uint32, exceptSlot uint8) uint32 {
	var n uint32
	for _, r := range s.socketEquippedRows(ctx, exceptSlot) {
		if r.category == category {
			n++
		}
	}
	return n
}

// socketEquippedGemLimitCount mirrors Player::HasGemWithLimitCategoryEquipped
// (Player.cpp:10377-10401) via Item::GetGemCountWithLimitCategory.
func (s *session) socketEquippedGemLimitCount(ctx context.Context, category uint32, exceptSlot uint8) uint32 {
	var n uint32
	for _, r := range s.socketEquippedRows(ctx, exceptSlot) {
		if !r.hasSocket {
			continue
		}
		for k := 0; k < 3; k++ {
			if r.gemSrc[k] != 0 && r.gemCat[k] == category {
				n++
			}
		}
	}
	return n
}

// handleSetAmmo processes CMSG_SET_AMMO (0x268).
// Reference: WorldSession::HandleSetAmmoOpcode (ItemHandler.cpp:772).
func (s *session) handleSetAmmo(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// ItemHandler.cpp:766-770: setting ammo while dead answers
	// EQUIP_ERR_YOU_ARE_DEAD before the packet is even read, so the
	// dead gate runs ahead of the length gate — a dead player sending
	// a short packet gets the error, not silence.
	if s.isDeadOrGhost() {
		s.sendEquipError(equipErrYouAreDead, 0)
		return true
	}
	if len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	itemEntry, _ := r.ReadU32()
	if itemEntry != 0 {
		// ItemHandler.cpp:779-783: ammo the player does not own answers
		// EQUIP_ERR_ITEM_NOT_FOUND.
		if s.inventoryItemCount(ctx, itemEntry) == 0 {
			s.sendEquipError(equipErrItemNotFound, 0)
			return true
		}
		s.setAmmo(ctx, itemEntry)
	} else {
		// Player::RemoveAmmo (Player.cpp:12118-12126).
		s.removeAmmo(ctx)
	}
	return true
}

// setAmmo mirrors Player::SetAmmo (Player.cpp:12096-12115): a zero entry is
// a no-op (the handler routes it to RemoveAmmo), re-setting the same ammo
// is a silent no-op, otherwise the CanUseAmmo arms gate the change (the
// error is sent here, as in C++) and _ApplyAmmoBonuses re-derives the
// ranged bonus via calculatePlayerStats. Returns the equip result.
func (s *session) setAmmo(ctx context.Context, itemEntry uint32) uint8 {
	if itemEntry == 0 || s.player == nil {
		return equipErrOk
	}
	if s.player.AmmoID == itemEntry {
		return equipErrOk
	}
	if res := s.canUseAmmo(ctx, itemEntry); res != equipErrOk {
		s.sendEquipError(res, 0)
		return res
	}
	s.player.AmmoID = itemEntry
	_ = s.calculatePlayerStats(ctx, s.player)
	s.sendPlayerUpdate()
	return equipErrOk
}

// removeAmmo mirrors Player::RemoveAmmo (Player.cpp:12118-12126): the ammo
// id clears, m_ammoDPS zeroes, and the ranged damage re-derives when stats
// can be modified (calculatePlayerStats).
func (s *session) removeAmmo(ctx context.Context) {
	if s.player == nil {
		return
	}
	s.player.AmmoID = 0
	s.player.AmmoDPS = 0
	_ = s.calculatePlayerStats(ctx, s.player)
	s.sendPlayerUpdate()
}

// canUseAmmo mirrors Player::CanUseAmmo (Player.cpp:12066-12094) in C++ arm
// order: dead, template-missing, non-ammo type, the CanUseItem(proto)
// overload (level gate, proto arms, Eluna hook — canUseItemProto), then the
// Requires No Ammo aura arm. The dead arm is unreachable from the handler
// (its own gate fires first, same as C++), but the login auto-equip path
// (Player.cpp:684) calls CanUseAmmo directly, so the gate lives here.
func (s *session) canUseAmmo(ctx context.Context, entry uint32) uint8 {
	if s.isDeadOrGhost() {
		return equipErrYouAreDead
	}
	data, err := s.loadItemQueryData(ctx, entry)
	if err != nil {
		return equipErrItemNotFound
	}
	if data.InventoryType != invTypeAmmo {
		return equipErrOnlyAmmoCanGoHere
	}
	if res := s.canUseItemProto(ctx, data); res != equipErrOk {
		return res
	}
	if s.hasAura(46699) { // Requires No Ammo
		return equipErrBagFull6
	}
	return equipErrOk
}

const (
	maxEquipmentSetIndex uint32 = 10
	equipmentSlotEnd     uint32 = 19
)

// equipmentSetNextGUID is the server-global equipment-set GUID counter,
// mirroring ObjectMgr::_equipmentSetGuid (ObjectMgr.cpp:7356), seeded from
// MAX(setguid)+1 on first use.
var equipmentSetNextGUID uint64 = 1

func newEquipmentSetGUID() uint64 {
	return atomic.AddUint64(&equipmentSetNextGUID, 1) - 1
}

func reserveEquipmentSetGUID(id uint64) {
	for {
		next := atomic.LoadUint64(&equipmentSetNextGUID)
		if next > id {
			return
		}
		if atomic.CompareAndSwapUint64(&equipmentSetNextGUID, next, id+1) {
			return
		}
	}
}

// handleEquipmentSetSave processes CMSG_EQUIPMENT_SET_SAVE (0x4BD).
// Reference: WorldSession::HandleEquipmentSetSave (CharacterHandler.cpp:1492),
// Player::SetEquipmentSet (Player.cpp:25995), ObjectMgr::GenerateEquipmentSetGuid
// (ObjectMgr.cpp:7356).
func (s *session) handleEquipmentSetSave(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	setGuid, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}
	index, err := r.ReadU32()
	if err != nil {
		return true
	}
	if index >= maxEquipmentSetIndex {
		// C++ silently drops an out-of-range set index (HandleEquipmentSetSave,
		// CharacterHandler.cpp:1498): no disconnect, no packet.
		return true
	}
	name, err := r.ReadCString()
	if err != nil {
		return true
	}
	iconName, err := r.ReadCString()
	if err != nil {
		return true
	}

	var sentItems [19]uint64
	var ignoreMask uint32
	for i := uint32(0); i < equipmentSlotEnd; i++ {
		itemGuid, err := r.ReadPackedGUID()
		if err != nil {
			break
		}
		if itemGuid == 1 {
			ignoreMask |= 1 << i
			continue
		}
		sentItems[i] = itemGuid
	}

	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	cdb := s.server.CharactersStore.DB

	// Cheat check from HandleEquipmentSetSave: a slot is only saved when the
	// referenced item is actually equipped there
	// (_player->GetItemByPos(INVENTORY_SLOT_BAG_0, i) GUID match); anything
	// else is dropped, leaving the slot empty like C++'s continue.
	equipped := make(map[uint32]uint64, equipmentSlotEnd)
	if rows, err := cdb.QueryContext(ctx, "SELECT slot, item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot < ?", s.playerGUID, equipmentSlotEnd); err == nil {
		for rows.Next() {
			var slot uint32
			var item uint64
			if err := rows.Scan(&slot, &item); err == nil {
				equipped[slot] = item
			}
		}
		rows.Close()
	}

	var items [19]uint64
	for i := uint32(0); i < equipmentSlotEnd; i++ {
		if sentItems[i] == 0 {
			continue
		}
		// C++ compares the full item GUID (HandleEquipmentSetSave,
		// CharacterHandler.cpp:1530-1532: item->GetGUID() != itemGuid), not
		// just the counter: a client-sent GUID whose high bits are not the
		// item type fails the cheat check exactly like a counter mismatch.
		if eq, ok := equipped[i]; ok && sentItems[i] == eq|(uint64(0x4000)<<48) {
			items[i] = eq
		}
	}

	// Player::SetEquipmentSet semantics: a nonzero GUID must name an existing
	// set of this player, otherwise the save is refused; a zero GUID means a
	// new set, whose GUID the server generates (GenerateEquipmentSetGuid) and
	// reports back in SMSG_EQUIPMENT_SET_SAVED. Updates send no packet.
	isNew := setGuid == 0
	if isNew {
		var maxGUID uint64
		if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(setguid), 0) FROM character_equipmentsets").Scan(&maxGUID); err == nil {
			reserveEquipmentSetGUID(maxGUID)
		}
		setGuid = newEquipmentSetGUID()
	} else {
		var exists bool
		// A nonzero GUID must name an existing set of this player; C++
		// logs an error and drops the save otherwise (no disconnect).
		if err := cdb.QueryRowContext(ctx, "SELECT 1 FROM character_equipmentsets WHERE guid = ? AND setguid = ?", s.playerGUID, setGuid).Scan(&exists); err != nil {
			return true
		}
	}

	placeholders := strings.Repeat("?, ", 24) + "?"
	cols := "guid, setguid, setindex, name, iconname, ignore_mask"
	for i := 0; i < 19; i++ {
		cols += fmt.Sprintf(", item%d", i)
	}
	args := []any{s.playerGUID, setGuid, index, name, iconName, ignoreMask}
	for i := 0; i < 19; i++ {
		args = append(args, items[i])
	}
	query := fmt.Sprintf("REPLACE INTO character_equipmentsets (%s) VALUES (%s)", cols, placeholders)
	_, _ = cdb.ExecContext(ctx, query, args...)

	if isNew {
		// Send SMSG_EQUIPMENT_SET_SAVED (0x137) with the server-generated GUID
		savedBuf := protocol.NewBuffer(16)
		savedBuf.WriteU32(index)
		savedBuf.WritePackedGUID(setGuid)
		_ = s.write(uint16(protocol.OpcodeSMSG_EQUIPMENT_SET_SAVED), savedBuf.Bytes(), true)
	}
	return true
}

func (s *session) sendEquipmentSetList(ctx context.Context) {
	empty := func() {
		if s != nil {
			_ = s.write(uint16(protocol.OpcodeSMSG_EQUIPMENT_SET_LIST), []byte{0, 0, 0, 0}, true)
		}
	}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		empty()
		return
	}
	cdb := s.server.CharactersStore.DB
	// C++ iterates EquipmentSetContainer, a std::map keyed by set GUID
	// (EquipmentSet.h:55), so the wire order is ascending set GUID, not
	// set index.
	rows, err := cdb.QueryContext(ctx, `SELECT setguid, setindex, name, iconname, ignore_mask,
		item0, item1, item2, item3, item4, item5, item6, item7, item8, item9,
		item10, item11, item12, item13, item14, item15, item16, item17, item18
		FROM character_equipmentsets WHERE guid = ? ORDER BY setguid`, s.playerGUID)
	if err != nil {
		empty()
		return
	}
	defer rows.Close()

	type eqSetEntry struct {
		setGUID    uint64
		setIndex   uint32
		name       string
		iconName   string
		ignoreMask uint32
		items      [19]uint64
	}
	var sets []eqSetEntry
	for rows.Next() {
		var entry eqSetEntry
		var itemCols [19]int64
		scanArgs := []any{&entry.setGUID, &entry.setIndex, &entry.name, &entry.iconName, &entry.ignoreMask}
		for i := 0; i < 19; i++ {
			scanArgs = append(scanArgs, &itemCols[i])
		}
		if err := rows.Scan(scanArgs...); err != nil {
			continue
		}
		if entry.setIndex >= maxEquipmentSetIndex {
			continue
		}
		for i := 0; i < 19; i++ {
			if itemCols[i] > 0 {
				entry.items[i] = uint64(itemCols[i]) | (uint64(0x4000) << 48)
			}
		}
		sets = append(sets, entry)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		empty()
		return
	}
	if err := rows.Close(); err != nil {
		empty()
		return
	}

	buf := protocol.NewBuffer(4 + len(sets)*128)
	buf.WriteU32(uint32(len(sets)))
	for _, set := range sets {
		buf.WritePackedGUID(set.setGUID)
		buf.WriteU32(set.setIndex)
		buf.WriteCString(set.name)
		buf.WriteCString(set.iconName)
		for i := uint32(0); i < 19; i++ {
			if set.ignoreMask&(1<<i) != 0 {
				buf.WritePackedGUID(1)
			} else {
				buf.WritePackedGUID(set.items[i])
			}
		}
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_EQUIPMENT_SET_LIST), buf.Bytes(), true)
}

// handleEquipmentSetDelete processes CMSG_DELETEEQUIPMENT_SET (0x13E).
// Reference: WorldSession::HandleEquipmentSetDelete (CharacterHandler.cpp:1544).
func (s *session) handleEquipmentSetDelete(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	setGuid, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_equipmentsets WHERE setguid = ? AND guid = ?", setGuid, s.playerGUID)
	}
	return true
}

// handleEquipmentSetUse processes CMSG_EQUIPMENT_SET_USE (0x4D5).
// Reference: WorldSession::HandleEquipmentSetUse (CharacterHandler.cpp:1554).
func (s *session) handleEquipmentSetUse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)

	inCombat := s.player.UnitFlags&unitFlagInCombat != 0

	for i := uint32(0); i < equipmentSlotEnd; i++ {
		itemGuid, err := r.ReadPackedGUID()
		if err != nil {
			break
		}
		// srcbag/srcslot are still read for protocol framing but the item is
		// located by GUID, not by the client's coordinates (CharacterHandler.cpp:1574).
		if _, err := r.ReadU8(); err != nil {
			break
		}
		if _, err := r.ReadU8(); err != nil {
			break
		}
		// Slots set to "ignored" (raw value 1) must not be unequipped (CharacterHandler.cpp:1569).
		if itemGuid == 1 {
			continue
		}
		// Only weapons may be swapped in combat (CharacterHandler.cpp:1572).
		if inCombat && i != uint32(equipSlotMainhand) && i != uint32(equipSlotOffhand) && i != uint32(equipSlotRanged) {
			continue
		}
		if itemGuid == 0 {
			// Empty slot: unequip the worn item into the bags (CharacterHandler.cpp:1576-1593).
			s.equipmentSetUnequipSlot(ctx, i)
			continue
		}
		// C++ ignores srcbag/srcslot: the item is located by GUID across the
		// whole inventory (GetItemByGuid) and swapped from its actual position
		// (CharacterHandler.cpp:1574-1595).
		s.equipmentSetSwapToSlot(ctx, i, itemGuid)
	}

	// Send SMSG_EQUIPMENT_SET_USE_RESULT (0x4D6) with 0 = success
	buf := protocol.NewBuffer(1)
	buf.WriteU8(0) // 0 = ERR_EQUIPMENT_SET_USE_SUCCESS
	_ = s.write(uint16(protocol.OpcodeSMSG_EQUIPMENT_SET_USE_RESULT), buf.Bytes(), true)
	return true
}

// equipmentSetSwapToSlot moves the set piece named by the packed GUID into
// equipment slot (WorldSession::HandleEquipmentSetUse,
// CharacterHandler.cpp:1574-1595: Item* item = _player->GetItemByGuid
// (itemGuid) — the client's srcbag/srcslot are not used; an unknown GUID
// takes the unequip arm; an item already at dstpos is skipped; otherwise
// CanEquipItem then SwapItem(item->GetPos(), dstpos)).
func (s *session) equipmentSetSwapToSlot(ctx context.Context, slot uint32, itemGuid uint64) {
	db := s.server.CharactersStore.DB
	if db == nil {
		return
	}
	// C++ GetItemByGuid compares the full typed GUID: a client-sent GUID
	// whose high bits are not HighGuid::Item (0x4000) matches nothing and
	// takes the unequip arm (CharacterHandler.cpp:1576), it is not masked
	// down to a counter and located.
	if itemGuid>>48 != 0x4000 {
		s.equipmentSetUnequipSlot(ctx, slot)
		return
	}
	counter := int64(itemGuid & 0xFFFFFFFF)
	var bagKey, itemSlot int64
	if err := db.QueryRowContext(ctx, "SELECT bag, slot FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1", s.playerGUID, counter).Scan(&bagKey, &itemSlot); err != nil {
		// Unknown GUID (C++ GetItemByGuid returns null): the unequip arm
		// (CharacterHandler.cpp:1576-1593).
		s.equipmentSetUnequipSlot(ctx, slot)
		return
	}
	if bagKey == 0 && uint32(itemSlot) == slot {
		return
	}
	bagByte, ok := s.equipmentSetBagByte(ctx, bagKey)
	if !ok {
		return
	}
	// Player::CanEquipItem(i, dstpos, item, true) eligibility arm
	// (Player.cpp:11845+): required level, allowable class, allowable race.
	// C++ silently skips the slot (continue) when the item cannot be
	// equipped — never an equip-error packet (CharacterHandler.cpp:1603).
	if !s.equipmentSetItemEligible(ctx, counter) {
		return
	}
	// C++ SwapItem never sends equip-error packets from this path: every
	// failing arm is a silent `continue` (CharacterHandler.cpp:1574-1608),
	// so the slot-table gate inside handleSwapItem runs with errors
	// suppressed while the coordinate swap itself is reused.
	s.suppressEquipErrors = true
	_ = s.handleSwapItem(ctx, []byte{0, uint8(slot), bagByte, uint8(itemSlot)})
	s.suppressEquipErrors = false
}

// equipmentSetItemEligible ports the Player::CanEquipItem eligibility arm
// (Player.cpp:11845+) for the equipment-set use path: required level,
// allowable class, allowable race. The slot-table arm stays in
// handleSwapItem's isSlotValidForItem gate; the deeper CanEquipItem arms
// (proficiencies, unique limits, 2H rules) have no Go model.
func (s *session) equipmentSetItemEligible(ctx context.Context, itemGUID int64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	var itemEntry int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&itemEntry); err != nil {
		return true
	}
	var reqLevel, allowableClass, allowableRace int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RequiredLevel, AllowableClass, AllowableRace FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&reqLevel, &allowableClass, &allowableRace); err != nil {
		return true
	}
	if int64(s.player.Level) < reqLevel {
		return false
	}
	classMask, raceMask := uint32(0), uint32(0)
	if s.player.Class > 0 {
		classMask = uint32(1) << uint(s.player.Class-1)
	}
	if s.player.Race > 0 {
		raceMask = uint32(1) << uint(s.player.Race-1)
	}
	return uint32(allowableClass)&classMask != 0 && uint32(allowableRace)&raceMask != 0
}

// equipmentSetBagByte maps a character_inventory bag key (0 for the main
// inventory, otherwise the container's item GUID) back to the packet-style
// bag byte that handleSwapItem's inventoryBagKey translation expects.
func (s *session) equipmentSetBagByte(ctx context.Context, bagKey int64) (uint8, bool) {
	if bagKey == 0 {
		return 0, true
	}
	db := s.server.CharactersStore.DB
	if db == nil {
		return 0, false
	}
	var slot int64
	if err := db.QueryRowContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = 0 AND item = ? LIMIT 1", s.playerGUID, bagKey).Scan(&slot); err != nil {
		return 0, false
	}
	switch {
	case slot >= 19 && slot <= 22:
		return uint8(slot - 18), true
	case slot >= 67 && slot <= 73:
		return uint8(slot - 62), true
	}
	return 0, false
}

// equipmentSetUnequipSlot moves the item worn in equipment slot into the
// inventory (WorldSession::HandleEquipmentSetUse, CharacterHandler.cpp:1576-
// 1593: CanStoreItem NULL_BAG/NULL_SLOT first, then CanUnequipItem(dstpos) —
// a full inventory sends the equip error even when the unequip gate would
// also fail; a successful store search then silently skips the slot when
// the unequip gate fails; RemoveItem + StoreItem on both passing).
func (s *session) equipmentSetUnequipSlot(ctx context.Context, slot uint32) {
	db := s.server.CharactersStore.DB
	if db == nil {
		return
	}
	var itemGUID int64
	_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", s.playerGUID, slot).Scan(&itemGUID)
	if itemGUID == 0 {
		return
	}
	// CanStoreItem(NULL_BAG, NULL_SLOT) searches the backpack first, then the
	// equipped bags — findFreeInventorySlot covers both (findFreeBackpackSlot
	// stopped at the backpack and reported full too early). C++ runs this
	// search BEFORE CanUnequipItem: a full inventory answers the equip error
	// even when the item could not be unequipped either.
	var wornEntry int64
	_ = db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&wornEntry)
	freeBagKey, _, freeSlot, ok := s.findFreeInventorySlotForItem(ctx, s.playerGUID, uint32(wornEntry))
	if !ok {
		s.sendEquipError(equipErrInvFull, uint64(itemGUID))
		return
	}
	// CanUnequipItem(dstpos, true) arm (CharacterHandler.cpp:1584-1586): a
	// failing unequip gate silently skips the slot after the store search.
	if msg := s.canUnequipLegs(ctx, itemGUID, wornEntry); msg != equipErrOk {
		return
	}
	_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND item = ?", freeBagKey, freeSlot, s.playerGUID, itemGUID)
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
}

// updateEquipSpellsAtFormChange mirrors Player::UpdateEquipSpellsAtFormChange
// (Player.cpp:8024-8043), run from Player::InitDataForForm at the end of
// HandleAuraModShapeshift's apply and remove legs (SpellAuraEffects.cpp:1894).
// Each equipped item sheds its equip spells that no longer fit the form and
// re-casts the ON_EQUIP ones that fit but aren't active from that item; each
// item-set threshold spell is likewise removed when it fails the form gate
// and re-cast when it passes and isn't active. The broken-item and
// CanUseAttackType gates (Player.cpp:8028) ride the durability row and the
// disarm flags; the MAX_ATTACK default arm of GetAttackBySlot
// (Player.cpp:10130-10139) makes non-weapon slots always pass.
func (s *session) updateEquipSpellsAtFormChange(ctx context.Context) {
	if s == nil || s.player == nil {
		return
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	disarmedMain := s.player.UnitFlags&unitFlagDisarmed != 0
	disarmedOffhand := s.player.UnitFlags2&unitFlag2DisarmOffhand != 0
	disarmedRanged := s.player.UnitFlags2&unitFlag2DisarmRanged != 0
	type equippedItem struct {
		guid, entry, slot, durability int64
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx,
		`SELECT ci.item, ii.itemEntry, ci.slot, COALESCE(ii.durability, 0)
		FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ? ORDER BY ci.slot`,
		s.playerGUID, int64(inventorySlotBagEnd))
	if err != nil {
		return
	}
	var items []equippedItem
	for rows.Next() {
		var it equippedItem
		if rows.Scan(&it.guid, &it.entry, &it.slot, &it.durability) != nil || it.guid == 0 || it.entry <= 0 {
			continue
		}
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(it.entry))
		if !ok {
			continue
		}
		if tmpl.MaxDurability > 0 && it.durability == 0 {
			continue
		}
		switch uint8(it.slot) {
		case equipSlotMainhand:
			if disarmedMain {
				continue
			}
		case equipSlotOffhand:
			if disarmedOffhand {
				continue
			}
		case equipSlotRanged:
			if disarmedRanged {
				continue
			}
		}
		itemGUID := uint64(it.guid)
		var spellIDs, spellTriggers [5]int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT spellid_1, spelltrigger_1, spellid_2, spelltrigger_2, spellid_3, spelltrigger_3, spellid_4, spelltrigger_4, spellid_5, spelltrigger_5 FROM item_template WHERE entry = ? LIMIT 1`, it.entry).Scan(
			&spellIDs[0], &spellTriggers[0], &spellIDs[1], &spellTriggers[1], &spellIDs[2], &spellTriggers[2],
			&spellIDs[3], &spellTriggers[3], &spellIDs[4], &spellTriggers[4]); err != nil {
			continue
		}
		// ApplyItemEquipSpell(item, false, true): remove only the spells
		// that fail the form gate (Player.cpp:8009-8017).
		for i := 0; i < maxItemProtoSpells; i++ {
			if spellIDs[i] <= 0 {
				continue
			}
			spell, found, err := s.server.Data.Spell(uint32(spellIDs[i]))
			if err != nil || !found {
				continue
			}
			if s.checkShapeshiftCast(spell) == 0 {
				continue
			}
			s.removeAurasDueToItemSpell(uint32(spellIDs[i]), itemGUID)
		}
		// ApplyItemEquipSpell(item, true, true): cast ON_EQUIP spells that
		// fit the form and aren't already active from this item
		// (Player.cpp:7990-8007).
		for i := 0; i < maxItemProtoSpells; i++ {
			if spellIDs[i] <= 0 || spellTriggers[i] != itemSpellTriggerOnEquip {
				continue
			}
			spell, found, err := s.server.Data.Spell(uint32(spellIDs[i]))
			if err != nil || !found {
				continue
			}
			if s.checkShapeshiftCast(spell) != 0 {
				continue
			}
			if s.hasAuraFromItem(uint32(spellIDs[i]), itemGUID) {
				continue
			}
			s.castSpellDirectWithItem(ctx, uint32(spellIDs[i]), s.playerGUID, itemGUID)
		}
	}
	// Item-set leg (Player.cpp:8032-8043): set bonuses ignore the broken
	// state; the item is nil so the remove leg strips the whole spell and
	// the apply leg skips when any aura of that spell is active.
	for _, eff := range s.itemSetEff {
		if eff == nil {
			continue
		}
		for _, setSpellID := range eff.spells {
			if setSpellID == 0 {
				continue
			}
			spell, found, err := s.server.Data.Spell(setSpellID)
			if err != nil || !found {
				continue
			}
			if s.checkShapeshiftCast(spell) != 0 {
				s.removeAura(setSpellID)
				continue
			}
			if s.hasAura(setSpellID) {
				continue
			}
			s.castSpellDirect(ctx, setSpellID, s.playerGUID)
		}
	}
}

// hasAuraFromItem reports whether an aura of the spell is active with the
// given cast-item GUID (the form_change "already active from this item"
// check in Player::ApplyEquipSpell, Player.cpp:7998-8004).
func (s *session) hasAuraFromItem(spellID uint32, itemGUID uint64) bool {
	if s == nil || itemGUID == 0 {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	aura, ok := s.activeAuras[spellID]
	return ok && aura != nil && !aura.Stopped && aura.ItemGUID == itemGUID
}
