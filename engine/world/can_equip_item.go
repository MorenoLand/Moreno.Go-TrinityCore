package world

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// Player::CanEquipItem / CanEquipNewItem / CanUnequipItem / CanBankItem /
// CanUseItem (Player.cpp:11445-12061) and their helpers.
//
// The C++ slot encoding is used throughout: INVENTORY_SLOT_BAG_0 is 255,
// NULL_BAG is 0, NULL_SLOT is 255, equipment slots are 0..18, carried bags
// 19..22, bank item slots 39..66, bank bags 67..73, keyring 86..117,
// currency tokens 118..149. Gaps, in C++ order where they bite: IsCharmed
// has no Go player model (the charmed gates read false); the
// CanBeMergedPartlyWith m_lootGenerated arm has no Go model for stored rows
// (inventory rows are never loot-flagged).

const (
	// Inventory types not already const'd elsewhere (ItemTemplate.h:275-289).
	invTypeShield      uint32 = 14 // INVTYPE_SHIELD
	invTypeRanged      uint32 = 15 // INVTYPE_RANGED
	invTypeCloak       uint32 = 16 // INVTYPE_CLOAK
	invTypeBag         uint32 = 18 // INVTYPE_BAG
	invTypeTabard      uint32 = 19 // INVTYPE_TABARD
	invTypeHoldable    uint32 = 23 // INVTYPE_HOLDABLE
	invTypeRangedRight uint32 = 26 // INVTYPE_RANGEDRIGHT
)

// isEquipmentPos mirrors Player::IsEquipmentPos (Player.cpp:10154-10160):
// (bag 255, slot < 19) or the carried-bag slots (255, 19..22).
func isEquipmentPos(bag, slot uint8) bool {
	if bag != invSlotBag0 {
		return false
	}
	return slot < equipSlotEnd || (slot >= invSlotBagStart && slot < invSlotBagEnd)
}

// hasItemOrGemWithIdEquipped mirrors Player::HasItemOrGemWithIdEquipped
// (Player.cpp:10312-10345): equipped entries of the id sum toward count
// (equipment stacks are size 1), then — when the queried template is a gem
// — gems of the id socketed in equipped items with a Socket[0].Color sum
// too. socketEquippedRows carries the gem pass data (entry, socketColor,
// gemSrc); the gem-properties gate is the queried template's own.
func (s *session) hasItemOrGemWithIdEquipped(ctx context.Context, entry uint32, count uint32, exceptSlot uint8) bool {
	var tempcount uint32
	rows := s.socketEquippedRows(ctx, exceptSlot)
	for _, r := range rows {
		if r.entry == entry {
			tempcount++
			if tempcount >= count {
				return true
			}
		}
	}
	if data, err := s.loadItemQueryData(ctx, entry); err == nil && data.GemProperties != 0 {
		for _, r := range rows {
			if !r.socketColor {
				continue
			}
			for k := 0; k < 3; k++ {
				if r.gemSrc[k] == entry {
					tempcount++
					if tempcount >= count {
						return true
					}
				}
			}
		}
	}
	return false
}

// itemSocketGemEntries reads the socketed gem entries of a stored item:
// the enchantments string's SOCK_ENCHANTMENT_SLOT range (fields 6, 9, 12)
// resolved through SpellItemEnchantment to SrcItemID, the same layout
// socketEquippedRows parses.
func (s *session) itemSocketGemEntries(ctx context.Context, itemGUID uint64) [3]uint32 {
	var out [3]uint32
	if s == nil || s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return out
	}
	var enchStr string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(enchantments,'') FROM item_instance WHERE guid = ? LIMIT 1`, itemGUID).Scan(&enchStr); err != nil {
		return out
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
	for k := 0; k < 3; k++ {
		if eid := vals[6+3*k]; eid != 0 {
			if en, found, _ := s.server.Data.SpellItemEnchantment(eid); found {
				out[k] = en.SrcItemID
			}
		}
	}
	return out
}

// gemCountWithLimitCategory mirrors Item::GetGemCountWithLimitCategory
// (Item.cpp:942-962): socketed gems whose template carries the category.
func (s *session) gemCountWithLimitCategory(ctx context.Context, itemGUID uint64, limitCategory uint32) uint32 {
	var n uint32
	for _, src := range s.itemSocketGemEntries(ctx, itemGUID) {
		if cat, found := s.socketSrcItemCategory(ctx, src); src != 0 && found && cat == limitCategory {
			n++
		}
	}
	return n
}

// canEquipUniqueItemProto mirrors the template overload of
// Player::CanEquipUniqueItem (Player.cpp:25331-25375): the
// UNIQUE_EQUIPPABLE flag arm via HasItemOrGemWithIdEquipped, then the
// limit-category arms — a missing limit entry fails, a limit_count over
// Quantity fails, and the equipped item/gem counts at
// Quantity - limit_count + 1 fail. The limit-entry mode is not checked,
// per the C++ NOTE (a HAVE-limit applies to the equip case too).
func (s *session) canEquipUniqueItemProto(ctx context.Context, data itemQueryData, exceptSlot uint8, limitCount uint32) uint8 {
	if data.Flags&itemFlagUniqueEquippable != 0 {
		if s.hasItemOrGemWithIdEquipped(ctx, data.Entry, 1, exceptSlot) {
			return equipErrItemUniqueEquipable
		}
	}
	if data.ItemLimitCategory != 0 {
		quantity, _, found := s.tradeItemLimitCategory(ctx, data.ItemLimitCategory)
		if !found {
			return equipErrItemCantBeEquipped
		}
		if limitCount > quantity {
			return equipErrItemMaxLimitCategoryEquippedExceeded
		}
		need := quantity - limitCount + 1
		if s.hasItemWithLimitCategoryEquipped(ctx, data.ItemLimitCategory, need, exceptSlot) {
			return equipErrItemMaxLimitCategoryEquippedExceeded
		} else if s.hasGemWithLimitCategoryEquipped(ctx, data.ItemLimitCategory, need, exceptSlot) {
			return equipErrItemMaxCountEquippedSocketed
		}
	}
	return equipErrOk
}

// canEquipUniqueItemForItem mirrors the Item* overload of
// Player::CanEquipUniqueItem (Player.cpp:25298-25329): the proto arms,
// then the socketed-gem arm — each gem socketed in the item is checked
// with a limit_count of its own GetGemCountWithLimitCategory, unless the
// item is already equipped (limit_count 1) or the gem carries no limit
// category (limit_count 1). srcBag/srcSlot locate the item for IsEquipped
// (bag 255, slot < 19); a fresh item (guid 0) has no sockets.
func (s *session) canEquipUniqueItemForItem(ctx context.Context, data itemQueryData, srcItem *canStoreSrcItem, srcBag, srcSlot uint8, exceptSlot uint8, limitCount uint32) uint8 {
	if res := s.canEquipUniqueItemProto(ctx, data, exceptSlot, limitCount); res != equipErrOk {
		return res
	}
	if srcItem == nil || srcItem.guid == 0 {
		return equipErrOk
	}
	isEquipped := srcBag == invSlotBag0 && srcSlot < equipSlotEnd
	for _, gemEntry := range s.itemSocketGemEntries(ctx, srcItem.guid) {
		if gemEntry == 0 {
			continue
		}
		gemData, err := s.loadItemQueryData(ctx, gemEntry)
		if err != nil {
			continue
		}
		gemLimitCount := uint32(1)
		if !isEquipped && gemData.ItemLimitCategory != 0 {
			gemLimitCount = s.gemCountWithLimitCategory(ctx, srcItem.guid, gemData.ItemLimitCategory)
		}
		if res := s.canEquipUniqueItemProto(ctx, gemData, exceptSlot, gemLimitCount); res != equipErrOk {
			return res
		}
	}
	return equipErrOk
}

// findEquipSlot mirrors Player::FindEquipSlot (Player.cpp:9683-9813).
// Returns the equipment slot (or NULL_SLOT 255) and whether the 2H arm
// auto-unequipped the offhand — the caller reloads its snapshot when true,
// because C++ reads live state after the const_cast unequip. The requested
// slot, when given, is returned only if it is a candidate and free (or
// swapping); otherwise NULL_SLOT, with no free-slot fallback. The relic
// subclass/class gate is the same mapping relicFitsClass uses.
func (s *session) findEquipSlot(ctx context.Context, playerGUID uint64, inv *storeInventory, invType, subClass uint32, slot uint8, swap bool) (uint8, bool) {
	var slots [4]uint8
	for i := range slots {
		slots[i] = canStoreNullSlot
	}
	dualWield := s.playerCanDualWield()
	titanGrip := s != nil && s.player != nil && playerHasSpell(s.player, 46917)
	offhandUnequipped := false
	switch invType {
	case 1:
		slots[0] = 0
	case 2:
		slots[0] = 1
	case 3:
		slots[0] = 2
	case 4:
		slots[0] = 3
	case 5, 20:
		slots[0] = 4
	case 6:
		slots[0] = 5
	case 7:
		slots[0] = 6
	case 8:
		slots[0] = 7
	case 9:
		slots[0] = 8
	case 10:
		slots[0] = 9
	case 11:
		slots[0] = 10
		slots[1] = 11
	case 12:
		slots[0] = 12
		slots[1] = 13
	case invTypeCloak:
		slots[0] = 14
	case invTypeWeapon:
		slots[0] = equipSlotMainhand
		if dualWield {
			slots[1] = equipSlotOffhand
		}
	case invTypeShield:
		slots[0] = equipSlotOffhand
	case invTypeRanged:
		slots[0] = equipSlotRanged
	case invType2HWeapon:
		slots[0] = equipSlotMainhand
		if mh := inv.itemByPos(invSlotBag0, equipSlotMainhand); mh != nil {
			if mhTpl, ok := inv.templateFor(s, ctx, mh.entry); ok && (mhTpl.subClass == itemSubClassPolearm || mhTpl.subClass == itemSubClassStaff) {
				offhandUnequipped = s.autoUnequipOffhandIfNeededForced(ctx, true)
				break
			}
		}
		if inv.itemByPos(invSlotBag0, equipSlotOffhand) != nil {
			if subClass == itemSubClassPolearm || subClass == itemSubClassStaff {
				offhandUnequipped = s.autoUnequipOffhandIfNeededForced(ctx, true)
				break
			}
		}
		if dualWield && titanGrip && subClass != itemSubClassPolearm && subClass != itemSubClassStaff {
			slots[1] = equipSlotOffhand
		}
	case invTypeTabard:
		slots[0] = 18
	case invTypeWeaponMainhand:
		slots[0] = equipSlotMainhand
	case invTypeWeaponOffhand:
		slots[0] = equipSlotOffhand
	case invTypeHoldable:
		slots[0] = equipSlotOffhand
	case invTypeThrown, invTypeRangedRight:
		slots[0] = equipSlotRanged
	case invTypeBag:
		slots[0] = invSlotBagStart
		slots[1] = invSlotBagStart + 1
		slots[2] = invSlotBagStart + 2
		slots[3] = invSlotBagStart + 3
	case invTypeRelic:
		class := uint32(0)
		if s != nil && s.player != nil {
			class = uint32(s.player.Class)
		}
		switch subClass {
		case 7: // ITEM_SUBCLASS_ARMOR_LIBRAM
			if class == 2 {
				slots[0] = equipSlotRanged
			}
		case 8: // ITEM_SUBCLASS_ARMOR_IDOL
			if class == 11 {
				slots[0] = equipSlotRanged
			}
		case 9: // ITEM_SUBCLASS_ARMOR_TOTEM
			if class == 7 {
				slots[0] = equipSlotRanged
			}
		case 0: // ITEM_SUBCLASS_ARMOR_MISC
			if class == 9 {
				slots[0] = equipSlotRanged
			}
		case 10: // ITEM_SUBCLASS_ARMOR_SIGIL
			if class == 6 {
				slots[0] = equipSlotRanged
			}
		}
	default:
		return canStoreNullSlot, offhandUnequipped
	}

	if slot != canStoreNullSlot {
		if swap || inv.itemByPos(invSlotBag0, slot) == nil {
			for _, candidate := range slots {
				if candidate == slot {
					return slot, offhandUnequipped
				}
			}
		}
		return canStoreNullSlot, offhandUnequipped
	}
	// search free slot at first
	for _, candidate := range slots {
		if candidate != canStoreNullSlot && inv.itemByPos(invSlotBag0, candidate) == nil {
			// in case 2hand equipped weapon (without titan grip) offhand slot empty but not free
			if candidate != equipSlotOffhand || !s.mainHandTwoHandUsed(ctx) {
				return candidate, offhandUnequipped
			}
		}
	}
	// if not found free and can swap return first appropriate from used
	for _, candidate := range slots {
		if candidate != canStoreNullSlot && swap {
			return candidate, offhandUnequipped
		}
	}
	return canStoreNullSlot, offhandUnequipped
}

// canUseItemForItem mirrors Player::CanUseItem(Item*) (Player.cpp:11859-11930):
// the dead gate (not_loading only), the Denveous-marker AX1 level gate,
// then the shared canUseItemResult core — AX1 bypass, proto arms, the
// Eluna hook at the proto tail, the GetSkill proficiency + heirloom arm,
// the reputation arm. C++ nulls the template on the level line (a crash);
// Go answers ITEM_NOT_FOUND. The IsBindedNotWith arm between AX1 and the
// proto call is vacuous here: the item comes from this player's own
// inventory or is fresh, so its owner is necessarily the player (the same
// ground canUseItemResult already records).
func (s *session) canUseItemForItem(ctx context.Context, playerGUID uint64, srcItem *canStoreSrcItem, notLoading bool) uint8 {
	if s == nil || s.player == nil || srcItem == nil {
		return equipErrItemNotFound
	}
	if notLoading && s.isDeadOrGhost() {
		return equipErrYouAreDead
	}
	data, err := s.loadItemQueryData(ctx, srcItem.entry)
	if err != nil {
		return equipErrItemNotFound
	}
	// Denveous's Marker AX1 (Player.cpp:11871-11872): the level gate fires
	// ahead of the bypass.
	if uint32(s.player.Level) < data.RequiredLevel {
		return equipErrCantEquipLevelI
	}
	var spellIDs [5]int64
	for i, spell := range data.Spells {
		spellIDs[i] = int64(spell.ID)
	}
	return s.canUseItemResult(ctx, srcItem.entry, data.Class, data.SubClass, data.Flags2, int64(data.AllowableClass), int64(data.AllowableRace), data.RequiredSkill, data.RequiredSkillRank, data.RequiredSpell, data.HolidayID, data.Quality, data.RequiredReputationFaction, data.RequiredReputationRank, spellIDs)
}

// canUseItemProto mirrors Player::CanUseItem(ItemTemplate const*)
// (Player.cpp:11932-11987): the level gate, the proto arms via
// canUseItemProtoArms (faction flags2, allowable class/race, the
// Denveous-marker AX2 bypass, RequiredSkill/Rank, RequiredSpell, HolidayId,
// the 483/55884 learning arm), the Eluna hook. The GetSkill-proficiency
// and reputation arms are Item*-only (Player.cpp:11984-12008) and do not
// run here.
func (s *session) canUseItemProto(ctx context.Context, data itemQueryData) uint8 {
	if s == nil || s.player == nil {
		return equipErrItemNotFound
	}
	if uint32(s.player.Level) < data.RequiredLevel {
		return equipErrCantEquipLevelI
	}
	var spellIDs [5]int64
	for i, spell := range data.Spells {
		spellIDs[i] = int64(spell.ID)
	}
	if res := s.canUseItemProtoArms(ctx, data.Flags2, int64(data.AllowableClass), int64(data.AllowableRace), data.RequiredSkill, data.RequiredSkillRank, data.RequiredSpell, data.HolidayID, spellIDs); res != equipErrOk {
		return res
	}
	if result := s.fireCanUseItemHook(ctx, data.Entry); result != equipErrOk {
		return result
	}
	return equipErrOk
}

// canEquipItem mirrors Player::CanEquipItem (Player.cpp:11459-11624) in
// C++ arm order, returning the result and the dest pos (bag 255, eslot).
// srcBag/srcSlot locate the item for the IsEquipped gem arm and the
// ignore-slot comparison; a fresh item passes 255/255. notLoading carries
// the in-game arms (stunned, combat/arena, weapon-change timer,
// non-melee cast). The IsCharmed arm has no Go player model and stays
// unbridged.
func (s *session) canEquipItem(ctx context.Context, playerGUID uint64, slot uint8, srcItem *canStoreSrcItem, srcBag, srcSlot uint8, swap, notLoading bool) (uint8, uint16) {
	tail := func() (uint8, uint16) {
		if swap {
			return equipErrItemsCantBeSwapped, 0
		}
		return equipErrItemNotFound, 0
	}
	if s == nil || s.player == nil || srcItem == nil {
		return tail()
	}
	data, err := s.loadItemQueryData(ctx, srcItem.entry)
	if err != nil {
		return tail()
	}
	// item used
	if srcItem.lootGenerated || (srcItem.guid != 0 && s.server != nil && s.server.containerLootGenerated(srcItem.guid)) {
		return equipErrAlreadyLooted, 0
	}
	if s.storeItemBindedNotWith(ctx, srcItem, playerGUID) {
		return equipErrDontOwnThatItem, 0
	}
	// check count of items (skip for auto move for same player from bank)
	if res, _ := s.canTakeMoreSimilarItemsForItem(ctx, playerGUID, srcItem); res != equipErrOk {
		return res, 0
	}
	// check this only in game
	if notLoading {
		// May be here should be more stronger checks; STUNNED checked
		// ROOT, CONFUSED, DISTRACTED, FLEEING this needs to be checked.
		if s.player.UnitFlags&unitFlagStunned != 0 {
			return equipErrYouAreStunned, 0
		}
		// IsCharmed (Player.cpp:11487-11488) has no Go player model.
		// do not allow equipping gear except weapons, offhands, projectiles, relics in
		// - combat
		// - in-progress arenas
		if msg := s.unequipCombatError(uint32(data.InventoryType), uint32(data.Class)); msg != equipErrOk {
			return msg, 0
		}
		if s.isInCombat() && (data.Class == itemClassWeapon || data.InventoryType == invTypeRelic) && s.weaponChangeGCDUntil > time.Now().UnixMilli() {
			return equipErrCantDoRightNow, 0
		}
		if s.isNonMeleeSpellCast() {
			return equipErrCantDoRightNow, 0
		}
	}
	// ScalingStatDistribution MaxLevel arm (Player.cpp:11513-11515).
	if data.ScalingStatDistribution != 0 && s.server != nil && s.server.Data != nil {
		if maxLevel, found, err := s.server.Data.ScalingStatDistributionMaxLevel(data.ScalingStatDistribution); err == nil && found && maxLevel < defaultMaxPlayerLevel && maxLevel < uint32(s.player.Level) {
			return equipErrItemCantBeEquipped, 0
		}
	}
	inv := s.loadStoreInventory(ctx, playerGUID)
	eslot, offhandUnequipped := s.findEquipSlot(ctx, playerGUID, inv, uint32(data.InventoryType), uint32(data.SubClass), slot, swap)
	if eslot == canStoreNullSlot {
		return equipErrItemCantBeEquipped, 0
	}
	if offhandUnequipped {
		inv = s.loadStoreInventory(ctx, playerGUID)
	}
	if res := s.canUseItemForItem(ctx, playerGUID, srcItem, notLoading); res != equipErrOk {
		return res, 0
	}
	if !swap && inv.itemByPos(invSlotBag0, eslot) != nil {
		return equipErrNoEquipmentSlotAvailable, 0
	}
	// if we are swapping 2 equiped items, CanEquipUniqueItem check
	// should ignore the item we are trying to swap, and not the
	// destination item. CanEquipUniqueItem should ignore destination
	// item only when we are swapping weapon from bag
	ignore := canStoreNullSlot
	switch eslot {
	case equipSlotMainhand:
		ignore = equipSlotOffhand
	case equipSlotOffhand:
		ignore = equipSlotMainhand
	case 10: // EQUIPMENT_SLOT_FINGER1
		ignore = 11
	case 11: // EQUIPMENT_SLOT_FINGER2
		ignore = 10
	case 12: // EQUIPMENT_SLOT_TRINKET1
		ignore = 13
	case 13: // EQUIPMENT_SLOT_TRINKET2
		ignore = 12
	}
	if ignore == canStoreNullSlot {
		ignore = eslot
	} else if atIgnore := inv.itemByPos(invSlotBag0, ignore); atIgnore == nil || atIgnore.guid != srcItem.guid {
		ignore = eslot
	}
	exceptSlot := canStoreNullSlot
	if swap {
		exceptSlot = ignore
	}
	if res := s.canEquipUniqueItemForItem(ctx, data, srcItem, srcBag, srcSlot, exceptSlot, 1); res != equipErrOk {
		return res, 0
	}
	// check unique-equipped special item classes
	if data.Class == itemClassQuiver {
		for i := invSlotBagStart; i < invSlotBagEnd; i++ {
			if pBag := inv.itemByPos(invSlotBag0, i); pBag != nil && pBag.guid != srcItem.guid {
				if pBagTpl, ok := inv.templateFor(s, ctx, pBag.entry); ok && pBagTpl.class == data.Class && (!swap || i != eslot) {
					if pBagTpl.subClass == itemSubClassAmmoPouch {
						return equipErrCanEquipOnly1AmmoPouch, 0
					}
					return equipErrCanEquipOnly1Quiver, 0
				}
			}
		}
	}
	dualWield := s.playerCanDualWield()
	titanGrip := playerHasSpell(s.player, 46917)
	if eslot == equipSlotOffhand {
		// Do not allow polearm to be equipped in the offhand (rare case for the only 1h polearm 41750)
		if data.InventoryType == invTypeWeapon && data.SubClass == itemSubClassPolearm {
			return equipErrItemDoesntGoToSlot, 0
		} else if data.InventoryType == invTypeWeapon || data.InventoryType == invTypeWeaponOffhand {
			if !dualWield {
				return equipErrCantDualWield, 0
			}
		} else if data.InventoryType == invType2HWeapon {
			if !dualWield || !titanGrip {
				return equipErrCantDualWield, 0
			}
		}
		if s.mainHandTwoHandUsed(ctx) {
			return equipErrCantEquipWithTwohanded, 0
		}
	}
	// equip two-hand weapon case (with possible unequip 2 items)
	if data.InventoryType == invType2HWeapon {
		if eslot == equipSlotOffhand {
			if !titanGrip {
				return equipErrItemCantBeEquipped, 0
			}
		} else if eslot != equipSlotMainhand {
			return equipErrItemCantBeEquipped, 0
		}
		if !titanGrip {
			// offhand item must can be stored in inventory for offhand item and it also must be unequipped
			if offItem := inv.itemByPos(invSlotBag0, equipSlotOffhand); offItem != nil {
				blocked := !notLoading
				if !blocked && s.canUnequipItem(ctx, playerGUID, uint16(invSlotBag0)<<8|uint16(equipSlotOffhand), false) != equipErrOk {
					blocked = true
				}
				if !blocked {
					offSrc, ok := s.loadCanStoreSrcItem(ctx, playerGUID, offItem.guid)
					if !ok {
						blocked = true
					} else if res, _, _ := s.canStoreItemForItem(ctx, playerGUID, canStoreNullBag, canStoreNullSlot, offSrc, false); res != equipErrOk {
						blocked = true
					}
				}
				if blocked {
					if swap {
						return equipErrItemsCantBeSwapped, 0
					}
					return equipErrInventoryFull, 0
				}
			}
		}
	}
	return equipErrOk, uint16(invSlotBag0)<<8 | uint16(eslot)
}

// canEquipNewItem mirrors Player::CanEquipNewItem (Player.cpp:11445-11457):
// a fresh item of the entry (count 1) tested through CanEquipItem.
func (s *session) canEquipNewItem(ctx context.Context, playerGUID uint64, slot uint8, itemEntry uint32, swap bool) (uint8, uint16) {
	if _, err := s.loadItemQueryData(ctx, itemEntry); err != nil {
		if swap {
			return equipErrItemsCantBeSwapped, 0
		}
		return equipErrItemNotFound, 0
	}
	fresh := &canStoreSrcItem{entry: itemEntry, count: 1}
	return s.canEquipItem(ctx, playerGUID, slot, fresh, canStoreNullBag, canStoreNullSlot, swap, true)
}

// canUnequipItem mirrors Player::CanUnequipItem (Player.cpp:11626-11662):
// non-equipment/non-bag positions and missing items are a silent OK; the
// template, loot-generated and combat/arena legs delegate to
// canUnequipLegs, which already ports them with the same IsCharmed gap.
// The swap-gated non-empty-bag leg closes the function.
func (s *session) canUnequipItem(ctx context.Context, playerGUID uint64, pos uint16, swap bool) uint8 {
	bag := uint8(pos >> 8)
	slot := uint8(pos & 0xff)
	// Applied only to equipped items and bank bags
	if !isEquipmentPos(bag, slot) && !isBagPos(bag, slot) {
		return equipErrOk
	}
	// The position is a bag-0 row (equipment 0..22 or a bank bag 67..73);
	// the carried snapshot has no bank rows, so the row is read directly.
	var itemGUID, itemEntry int64
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return equipErrOk
	}
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot = ? LIMIT 1`, playerGUID, slot).Scan(&itemGUID, &itemEntry); err != nil || itemGUID == 0 {
		// Applied only to existing equipped item
		return equipErrOk
	}
	if msg := s.canUnequipLegs(ctx, itemGUID, itemEntry); msg != equipErrOk {
		return msg
	}
	if !swap && !s.isBagEmpty(ctx, itemGUID) {
		return equipErrCanOnlyDoWithEmptyBags
	}
	return equipErrOk
}

// loadStoreBankInventory builds the bank snapshot CanBankItem scans:
// bag-0 slots 39..73 (bank items 39..66, bank bags 67..73) plus the
// contents of the bank bags. It reuses storeInventory so the
// canStoreSearch helpers run unchanged — the bank ranges never trip the
// keyring/currency/buyback gates of the specific-slot leg.
func (s *session) loadStoreBankInventory(ctx context.Context, playerGUID uint64) *storeInventory {
	inv := &storeInventory{bag0: make(map[uint8]*storeInvItem), bags: make(map[uint8]*storeBag), templates: make(map[uint32]storeItemTemplate)}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return inv
	}
	cdb := s.server.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.slot, ci.item, ii.itemEntry, ii.count
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot >= ? AND ci.slot < ?
		ORDER BY ci.slot ASC`, playerGUID, bankSlotStart, bankBagSlotEnd)
	if err != nil {
		return inv
	}
	defer rows.Close()
	for rows.Next() {
		var slot int64
		var guid int64
		var entry int64
		var count int64
		if err := rows.Scan(&slot, &guid, &entry, &count); err != nil || guid <= 0 || slot < 0 || slot > 255 || count < 0 {
			continue
		}
		inv.bag0[uint8(slot)] = &storeInvItem{guid: uint64(guid), entry: uint32(entry), count: uint32(count)}
	}
	rows.Close()
	for slot := uint8(67); slot < bankBagSlotEnd; slot++ {
		row, ok := inv.bag0[slot]
		if !ok {
			continue
		}
		tpl, ok := inv.templateFor(s, ctx, row.entry)
		if !ok || tpl.containerSlots == 0 {
			continue
		}
		bag := &storeBag{guid: row.guid, entry: row.entry, class: tpl.class, subClass: tpl.subClass, slots: tpl.containerSlots, contents: make(map[uint8]*storeInvItem)}
		contents, err := cdb.QueryContext(ctx, `SELECT ci.slot, ci.item, ii.itemEntry, ii.count
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ci.bag = ?
			ORDER BY ci.slot ASC`, playerGUID, row.guid)
		if err != nil {
			continue
		}
		for contents.Next() {
			var cslot int64
			var cguid int64
			var centry int64
			var ccount int64
			if err := contents.Scan(&cslot, &cguid, &centry, &ccount); err != nil || cguid <= 0 || cslot < 0 || cslot > 255 || ccount < 0 {
				continue
			}
			bag.contents[uint8(cslot)] = &storeInvItem{guid: uint64(cguid), entry: uint32(centry), count: uint32(ccount)}
		}
		contents.Close()
		inv.bags[slot] = bag
	}
	return inv
}

// bankBagSlotCount mirrors Player::GetBankBagSlotCount (Player.h:1077):
// the purchased bank-bag slot count, read from the player state with the
// characters.bankSlots fallback handleBuyBankSlot uses.
func (s *session) bankBagSlotCount(ctx context.Context) uint8 {
	if s == nil || s.player == nil {
		return 0
	}
	purchasedCount := int(s.player.BankBagSlots)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var dbSlots int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(bankSlots, 0) FROM characters WHERE guid = ?", s.playerGUID).Scan(&dbSlots); err == nil {
			purchasedCount = int(dbSlots)
		}
	}
	if purchasedCount < 0 {
		return 0
	}
	return uint8(purchasedCount)
}

// canBankItem mirrors Player::CanBankItem (Player.cpp:11671-11857) in C++
// leg order, returning the result and the dest placements. It reuses the
// canStoreSearch helpers over a bank snapshot (bank item slots 39..66,
// bank bags 67..73). srcBag/srcSlot locate the item for the currency-token
// cheat leg (bag 255, slot 118..149) and the IsNotEmptyBag gate. Unlike
// CanStoreItem, C++ keeps the remaining count local — there is no
// no_space_count out-param — so a non-OK result carries the partial dest
// only.
func (s *session) canBankItem(ctx context.Context, playerGUID uint64, bag, slot uint8, srcItem *canStoreSrcItem, srcBag, srcSlot uint8, swap, notLoading bool) (uint8, []itemPosCount) {
	if srcItem == nil {
		if swap {
			return equipErrItemsCantBeSwapped, nil
		}
		return equipErrItemNotFound, nil
	}
	proto, ok := s.loadStoreItemTemplate(ctx, srcItem.entry)
	if !ok {
		if swap {
			return equipErrItemsCantBeSwapped, nil
		}
		return equipErrItemNotFound, nil
	}
	// item used
	if srcItem.lootGenerated || (srcItem.guid != 0 && s.server != nil && s.server.containerLootGenerated(srcItem.guid)) {
		return equipErrAlreadyLooted, nil
	}
	if s.storeItemBindedNotWith(ctx, srcItem, playerGUID) {
		return equipErrDontOwnThatItem, nil
	}
	// Currency tokens are not supposed to be swapped out of their hidden bag
	if srcBag == invSlotBag0 && srcSlot >= currencyTokenSlotStart && srcSlot < currencyTokenSlotEnd {
		s.debug("possible hacking attempt: tried to move token out of the currency bag", "account", s.accountName, "entry", srcItem.entry)
		return equipErrItemsCantBeSwapped, nil
	}
	// check count of items (skip for auto move for same player from bank)
	if res, _ := s.canTakeMoreSimilarItemsForItem(ctx, playerGUID, srcItem); res != equipErrOk {
		return res, nil
	}
	var srcNotEmptyBag bool
	if srcItem.guid != 0 {
		srcNotEmptyBag = !s.isBagEmpty(ctx, int64(srcItem.guid))
	}
	q := &canStoreSearch{server: s.server, inv: s.loadStoreBankInventory(ctx, playerGUID), proto: proto, protoEntry: srcItem.entry, src: srcItem, srcNotEmptyBag: srcNotEmptyBag, count: srcItem.count}
	// in specific slot
	if bag != canStoreNullBag && slot != canStoreNullSlot {
		if slot >= 67 && slot < bankBagSlotEnd {
			if proto.containerSlots == 0 {
				return equipErrItemDoesntGoToSlot, q.dest
			}
			if slot-67 >= s.bankBagSlotCount(ctx) {
				return equipErrMustPurchaseThatBagSlot, q.dest
			}
			if res := s.canUseItemForItem(ctx, playerGUID, srcItem, notLoading); res != equipErrOk {
				return res, q.dest
			}
		}
		if res := q.canStoreItemInSpecificSlot(bag, slot, swap); res != equipErrOk {
			return res, q.dest
		}
		if q.count == 0 {
			return equipErrOk, q.dest
		}
	}
	// not specific slot or have space for partly store only in specific slot
	// in specific bag
	if bag != canStoreNullBag {
		if srcNotEmptyBag {
			return equipErrNonemptyBagOverOtherBag, q.dest
		}
		// search stack in bag for merge to
		if proto.stackable != 1 {
			if bag == invSlotBag0 {
				if res := q.canStoreItemInInventorySlots(bankSlotStart, bankSlotEnd+1, true, bag, slot); res != equipErrOk {
					return res, q.dest
				}
				if q.count == 0 {
					return equipErrOk, q.dest
				}
			} else {
				res := q.canStoreItemInBag(bag, true, false, canStoreNullBag, slot)
				if res != equipErrOk {
					res = q.canStoreItemInBag(bag, true, true, canStoreNullBag, slot)
				}
				if res != equipErrOk {
					return res, q.dest
				}
				if q.count == 0 {
					return equipErrOk, q.dest
				}
			}
		}
		// search free slot in bag
		if bag == invSlotBag0 {
			if res := q.canStoreItemInInventorySlots(bankSlotStart, bankSlotEnd+1, false, bag, slot); res != equipErrOk {
				return res, q.dest
			}
			if q.count == 0 {
				return equipErrOk, q.dest
			}
		} else {
			res := q.canStoreItemInBag(bag, false, false, canStoreNullBag, slot)
			if res != equipErrOk {
				res = q.canStoreItemInBag(bag, false, true, canStoreNullBag, slot)
			}
			if res != equipErrOk {
				return res, q.dest
			}
			if q.count == 0 {
				return equipErrOk, q.dest
			}
		}
	}
	// not specific bag or have space for partly store only in specific bag
	// search stack for merge to
	if proto.stackable != 1 {
		// in slots
		if res := q.canStoreItemInInventorySlots(bankSlotStart, bankSlotEnd+1, true, bag, slot); res != equipErrOk {
			return res, q.dest
		}
		if q.count == 0 {
			return equipErrOk, q.dest
		}
		// in special bags
		if proto.bagFamily != 0 {
			for i := uint8(67); i < bankBagSlotEnd; i++ {
				if res := q.canStoreItemInBag(i, true, false, bag, slot); res != equipErrOk {
					continue
				}
				if q.count == 0 {
					return equipErrOk, q.dest
				}
			}
		}
		for i := uint8(67); i < bankBagSlotEnd; i++ {
			if res := q.canStoreItemInBag(i, true, true, bag, slot); res != equipErrOk {
				continue
			}
			if q.count == 0 {
				return equipErrOk, q.dest
			}
		}
	}
	// search free place in special bag
	if proto.bagFamily != 0 {
		for i := uint8(67); i < bankBagSlotEnd; i++ {
			if res := q.canStoreItemInBag(i, false, false, bag, slot); res != equipErrOk {
				continue
			}
			if q.count == 0 {
				return equipErrOk, q.dest
			}
		}
	}
	// search free space
	if res := q.canStoreItemInInventorySlots(bankSlotStart, bankSlotEnd+1, false, bag, slot); res != equipErrOk {
		return res, q.dest
	}
	if q.count == 0 {
		return equipErrOk, q.dest
	}
	for i := uint8(67); i < bankBagSlotEnd; i++ {
		if res := q.canStoreItemInBag(i, false, true, bag, slot); res != equipErrOk {
			continue
		}
		if q.count == 0 {
			return equipErrOk, q.dest
		}
	}
	return equipErrBankFull, q.dest
}
