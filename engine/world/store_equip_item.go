package world

import (
	"context"
	"errors"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Player::StoreNewItem / StoreItem / _StoreItem / EquipNewItem / EquipItem
// (Player.cpp:12129-12430) and their Item::CreateItem / Item::CloneItem
// helpers. The Go inventory model is DB rows (item_instance +
// character_inventory), so the C++ m_items array and Bag::StoreItem legs
// both land as character_inventory rows keyed by bag key; the client bag
// byte in a dest pos (255 = backpack, 19-22 = equipped bags, 67-73 = bank
// bags) maps through storeBagKey. No live caller is rewired here — loot,
// vendor, quest and mail keep their own store probes; these are the
// dest-driven ports for them to converge on.

// isStoreBagPos mirrors Player::IsBagPos (Player.cpp:10174): the dest is an
// equipped-bag slot (bag 0, slots 19-22) or a bank-bag slot (bag 0, 67-73).
func isStoreBagPos(pos uint16) bool {
	bag := uint8(pos >> 8)
	slot := uint8(pos & 255)
	if bag != invSlotBag0 {
		return false
	}
	return (slot >= invSlotBagStart && slot < invSlotBagEnd) || (slot >= bankBagSlotStart && slot < bankBagSlotEnd)
}

// storeBindsOnStore mirrors the _StoreItem binding leg (Player.cpp:12220-12223):
// BoP (1) / quest (4) bind on any store; BoE (2) binds only into a bag slot.
func storeBindsOnStore(bonding uint32, pos uint16) bool {
	return bonding == 1 || bonding == 4 || (bonding == 2 && isStoreBagPos(pos))
}

// equipBindsOnVisualize mirrors the VisualizeItem binding leg
// (Player.cpp:12462-12464): BoE (2) / BoP (1) / quest (4) bind on equip.
func equipBindsOnVisualize(bonding uint32) bool {
	return bonding == 1 || bonding == 2 || bonding == 4
}

// storeBagKey mirrors inventoryBagKey for an explicit owner: the
// character_inventory bag key for a C++ dest bag byte.
func (s *session) storeBagKey(ctx context.Context, playerGUID uint64, bag uint8) (int64, bool) {
	if bag == 0 || bag == invSlotBag0 {
		return 0, true
	}
	actualSlot := bag
	if bag >= 1 && bag <= 4 {
		actualSlot = 18 + bag // 19..22
	} else if bag >= 5 && bag <= 11 {
		actualSlot = 62 + bag // 67..73
	} else if (bag < invSlotBagStart || bag >= invSlotBagEnd) && (bag < bankBagSlotStart || bag >= bankBagSlotEnd) {
		return 0, false
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, false
	}
	var itemGUID int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1", playerGUID, actualSlot).Scan(&itemGUID)
	return itemGUID, err == nil && itemGUID != 0
}

// inventoryItemRowAt reads the item at one (bag key, slot) placement for an
// explicit owner: the Go twin of Player::GetItemByPos.
func (s *session) inventoryItemRowAt(ctx context.Context, playerGUID uint64, bagKey int64, slot uint8) (itemGUID, itemEntry uint64, count uint32, ok bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, 0, 0, false
	}
	var guid, entry, cnt int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.item, ii.itemEntry, ii.count
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = ? AND ci.slot = ? LIMIT 1`, playerGUID, bagKey, slot).Scan(&guid, &entry, &cnt)
	if err != nil || guid <= 0 {
		return 0, 0, 0, false
	}
	return uint64(guid), uint64(entry), uint32(cnt), true
}

// moveInventoryRow places an item row at (bagKey, slot), updating its
// existing character_inventory row or inserting one when the row is fresh
// (Item::CreateItem rows start detached).
func (s *session) moveInventoryRow(ctx context.Context, playerGUID uint64, itemGUID uint64, bagKey int64, slot uint8) error {
	cdb := s.server.CharactersStore.DB
	res, err := cdb.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE item = ?", bagKey, slot, itemGUID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err = cdb.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", playerGUID, bagKey, slot, itemGUID)
		return err
	}
	return nil
}

// deleteInventoryItemRow removes an item row and its inventory placement
// (Item::RemoveFromWorld + DestroyForPlayer for a detached source row).
func (s *session) deleteInventoryItemRow(ctx context.Context, itemGUID uint64) {
	cdb := s.server.CharactersStore.DB
	_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ?", itemGUID)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
}

// setItemSoulbound sets the soulbound instance flag (Item::SetBinding(true)).
func (s *session) setItemSoulbound(ctx context.Context, itemGUID uint64) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET flags = flags | ? WHERE guid = ?", uint32(itemInstanceFlagSoulbound), itemGUID)
}

// storeItemBonding reads the template Bonding column for an entry (0 when
// the template is missing).
func (s *session) storeItemBonding(ctx context.Context, entry uint32) uint32 {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0
	}
	var bonding int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Bonding, 0) FROM item_template WHERE entry = ?", entry).Scan(&bonding); err != nil {
		return 0
	}
	return uint32(bonding)
}

// storeItemQuality reads the template Quality column for an entry (0 when
// the template is missing).
func (s *session) storeItemQuality(ctx context.Context, entry uint32) uint32 {
	if s.server == nil {
		return 0
	}
	if info, ok := s.server.getItemStoreTemplateInfo(ctx, entry); ok {
		return info.Quality
	}
	return 0
}

// sendStoredItemTimeUpdate mirrors the AddItemDurations leg of _StoreItem /
// EquipItem: a freshly stored duration item pushes its remaining time to
// the client at once (Item::SendTimeUpdate, SMSG_ITEM_TIME_UPDATE).
func (s *session) sendStoredItemTimeUpdate(ctx context.Context, itemGUID uint64, entry uint32) {
	if s == nil || s.player == nil || itemGUID == 0 || s.server == nil {
		return
	}
	duration := s.server.itemTemplateDuration(ctx, entry)
	if duration <= 0 {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(itemGUID|(uint64(0x4000)<<48), uint32(duration)), true)
}

// createItemInstance mirrors Item::CreateItem(item, count, player)
// (Item.cpp:269-296): a fresh item_instance row seeded with the template
// duration and max durability, carrying the random property id when given.
// A missing template fails, as in C++.
func (s *session) createItemInstance(ctx context.Context, playerGUID uint64, entry, count uint32, randomPropertyID int32) (uint64, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, errInventoryFull
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, entry)
	if !ok {
		return 0, errors.New("createItemInstance: unknown item entry")
	}
	cdb := s.server.CharactersStore.DB
	var newGUID uint64
	if reserved, ok := s.server.generateItemGUIDRange(1); ok {
		newGUID = uint64(reserved) + 1
	} else {
		var base int64
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&base)
		newGUID = uint64(base) + 1
	}
	maxDurability := int64(100)
	if info.MaxDurability > 0 {
		maxDurability = int64(info.MaxDurability)
	}
	duration := s.server.itemTemplateDuration(ctx, entry)
	_, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
		(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
		VALUES (?, ?, ?, 0, ?, ?, '', 0, '', ?, ?, 0, '')`,
		newGUID, entry, playerGUID, count, duration, randomPropertyID, maxDurability)
	if err != nil {
		return 0, err
	}
	return newGUID, nil
}

// cloneItemInstance mirrors Item::CloneItem(count, player): a new row
// copying the source instance's fields with the requested count.
func (s *session) cloneItemInstance(ctx context.Context, playerGUID uint64, itemGUID uint64, count uint32) (uint64, error) {
	cdb := s.server.CharactersStore.DB
	var entry, creatorGUID, duration, charges, flags, randomPropertyID, durability, playedTime int64
	var enchantments, text string
	if err := cdb.QueryRowContext(ctx, `SELECT itemEntry, creatorGuid, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text
		FROM item_instance WHERE guid = ?`, itemGUID).Scan(&entry, &creatorGUID, &duration, &charges, &flags, &enchantments, &randomPropertyID, &durability, &playedTime, &text); err != nil {
		return 0, err
	}
	var newGUID uint64
	if reserved, ok := s.server.generateItemGUIDRange(1); ok {
		newGUID = uint64(reserved) + 1
	} else {
		var base int64
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&base)
		newGUID = uint64(base) + 1
	}
	_, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
		(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newGUID, entry, playerGUID, creatorGUID, count, duration, charges, flags, enchantments, randomPropertyID, durability, playedTime, text)
	if err != nil {
		return 0, err
	}
	return newGUID, nil
}

// storeItemAt mirrors Player::_StoreItem (Player.cpp:12194-12297): the
// low-level placement of one item row at one dest pos. An empty dest takes
// the row (cloned first when clone is set); an occupied dest merges the
// count onto the resident stack and, when not cloning, destroys the source
// row. Returns the GUID of the item now at the dest (the resident stack on
// a merge, the placed row otherwise). AddEnchantmentDurations /
// AddItemDurations have no Go remove arms and are not modelled here.
func (s *session) storeItemAt(ctx context.Context, playerGUID uint64, itemGUID uint64, entry uint32, pos uint16, count uint32, clone, update bool) (uint64, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return 0, errInventoryFull
	}
	cdb := s.server.CharactersStore.DB
	bag := uint8(pos >> 8)
	slot := uint8(pos & 255)
	bagKey, ok := s.storeBagKey(ctx, playerGUID, bag)
	if !ok {
		return 0, errInventoryFull
	}
	self := s.player != nil && playerGUID == s.playerGUID
	bonding := s.storeItemBonding(ctx, entry)
	obtainBag := bag == invSlotBag0 || (bag >= invSlotBagStart && bag < invSlotBagEnd)

	existingGUID, _, _, _ := s.inventoryItemRowAt(ctx, playerGUID, bagKey, slot)
	if existingGUID == 0 {
		var placedGUID uint64
		if clone {
			cloned, err := s.cloneItemInstance(ctx, playerGUID, itemGUID, count)
			if err != nil {
				return 0, err
			}
			placedGUID = cloned
		} else {
			if _, err := cdb.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", count, itemGUID); err != nil {
				return 0, err
			}
			placedGUID = itemGUID
		}
		if err := s.moveInventoryRow(ctx, playerGUID, placedGUID, bagKey, slot); err != nil {
			return 0, err
		}
		if storeBindsOnStore(bonding, pos) {
			s.setItemSoulbound(ctx, placedGUID)
		}
		if bag == invSlotBag0 && slot >= currencyTokenSlotStart && slot < currencyTokenSlotEnd && self {
			s.addKnownCurrency(s.player, entry)
		}
		if update && self {
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
		}
		if self {
			s.sendStoredItemTimeUpdate(ctx, placedGUID, entry)
		}
		if obtainBag {
			s.applyItemObtainSpells(ctx, entry, placedGUID, true)
		}
		return placedGUID, nil
	}

	if storeBindsOnStore(bonding, pos) {
		s.setItemSoulbound(ctx, existingGUID)
	}
	if _, err := cdb.ExecContext(ctx, "UPDATE item_instance SET count = count + ? WHERE guid = ?", count, existingGUID); err != nil {
		return 0, err
	}
	if update && self {
		_ = s.sendInventoryItems(ctx)
	}
	if !clone {
		// C++ destroys the source row (RemoveFromWorld/DestroyForPlayer)
		// and clears its refundable/tradeable state; SetNotRefundable and
		// RemoveTradeableItem have no Go twins, and the row is deleted
		// outright, so the SetOwnerGUID leg is moot.
		s.clearSoulboundTradeable(ctx, itemGUID)
		s.deleteInventoryItemRow(ctx, itemGUID)
	}
	if obtainBag {
		s.applyItemObtainSpells(ctx, entry, existingGUID, true)
	}
	return existingGUID, nil
}

// storeItem mirrors Player::StoreItem (Player.cpp:12169-12192): walk the
// dests, cloning the source row into every dest but the last and placing
// the source row itself in the final dest. Returns the last placed item.
func (s *session) storeItem(ctx context.Context, playerGUID uint64, dest []itemPosCount, itemGUID uint64, entry uint32, update bool) (uint64, error) {
	if itemGUID == 0 || len(dest) == 0 {
		return 0, nil
	}
	lastItem := itemGUID
	for i, d := range dest {
		placed, err := s.storeItemAt(ctx, playerGUID, itemGUID, entry, d.pos, d.count, i < len(dest)-1, update)
		if err != nil {
			return lastItem, err
		}
		lastItem = placed
	}
	return lastItem, nil
}

// storeNewItem mirrors Player::StoreNewItem (Player.cpp:12129-12168):
// create a fresh item of entry with the dests' total count, store it
// through StoreItem, then run the quest-item check, the receive/own
// achievement criteria, and the BoP-tradeable bind when the allowed-looter
// set qualifies. Returns the GUID of the stored item (the merged stack's
// row when the store merged, else the new row).
func (s *session) storeNewItem(ctx context.Context, playerGUID uint64, dest []itemPosCount, entry uint32, update bool, randomPropertyID int32, allowedLooters []uint64) (uint64, error) {
	if len(dest) == 0 {
		return 0, nil
	}
	var count uint32
	for _, d := range dest {
		count += d.count
	}
	itemGUID, err := s.createItemInstance(ctx, playerGUID, entry, count, randomPropertyID)
	if err != nil {
		return 0, err
	}
	storedGUID, err := s.storeItem(ctx, playerGUID, dest, itemGUID, entry, update)
	if err != nil {
		return 0, err
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if self {
		s.adjustQuestItemCount(ctx, entry, count, true)
		s.updateAchievementCriteria(criteriaTypeOwnItem, entry, count)
		if s.storeItemQuality(ctx, entry) >= 4 {
			s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, entry, count)
		}
	}
	if storedGUID != 0 && len(allowedLooters) > 1 {
		s.bindLootSoulboundTradeable(ctx, playerGUID, storedGUID, entry, allowedLooters)
	}
	return storedGUID, nil
}

// equipNewItem mirrors Player::EquipNewItem (Player.cpp:12299-12311):
// create a fresh single item, fire the receive-epic-item criterion, equip
// it, then run the quest-item check.
func (s *session) equipNewItem(ctx context.Context, playerGUID uint64, pos uint16, entry uint32, update bool) (uint64, error) {
	itemGUID, err := s.createItemInstance(ctx, playerGUID, entry, 1, 0)
	if err != nil {
		return 0, err
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if self && s.storeItemQuality(ctx, entry) >= 4 {
		s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, entry, 1)
	}
	equippedGUID, err := s.equipItem(ctx, playerGUID, pos, itemGUID, entry, update)
	if err != nil {
		return 0, err
	}
	if self {
		s.adjustQuestItemCount(ctx, entry, 1, true)
	}
	return equippedGUID, nil
}

// equipItem mirrors Player::EquipItem (Player.cpp:12312-12430): place the
// item row at the equip dest. An empty slot visualizes the item (bind +
// visible slot), re-derives stats, runs the weapon-switch GCD, the equip
// cooldown, Titan's Grip, the equip achievements and the Eluna hook; an
// occupied slot merges the source stack onto the resident item and
// destroys the source row. Returns the GUID now equipped at the dest.
// Item-set bonuses have no Go model; _ApplyItemMods, UpdateExpertise and
// the armor-penetration RecalculateRating all fold into the stat
// re-derivation.
func (s *session) equipItem(ctx context.Context, playerGUID uint64, pos uint16, itemGUID uint64, entry uint32, update bool) (uint64, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return 0, errInventoryFull
	}
	cdb := s.server.CharactersStore.DB
	bag := uint8(pos >> 8)
	slot := uint8(pos & 255)
	bagKey, ok := s.storeBagKey(ctx, playerGUID, bag)
	if !ok {
		return 0, errInventoryFull
	}
	self := s.player != nil && playerGUID == s.playerGUID
	bonding := s.storeItemBonding(ctx, entry)

	existingGUID, _, _, _ := s.inventoryItemRowAt(ctx, playerGUID, bagKey, slot)
	if existingGUID == 0 {
		if equipBindsOnVisualize(bonding) {
			s.setItemSoulbound(ctx, itemGUID)
		}
		if err := s.moveInventoryRow(ctx, playerGUID, itemGUID, bagKey, slot); err != nil {
			return 0, err
		}
		if self {
			s.syncEquipmentCache(ctx)
		}
		if self && !s.isDeadOrGhost() {
			_ = s.calculatePlayerStats(ctx, s.player)
			s.applyWeaponSwitchGCD(ctx, entry)
		}
		if update && self {
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
		}
		s.applyEquipCooldown(ctx, int64(itemGUID), entry)
		if self && (slot == equipSlotMainhand || slot == equipSlotOffhand) {
			s.checkTitanGripPenalty(ctx)
		}
		if self {
			s.sendEquippedItemTimeUpdate(ctx, int64(itemGUID))
			s.updateAchievementCriteria(criteriaTypeEquipItem, entry, 1)
			if s.storeItemQuality(ctx, entry) >= 5 {
				s.updateAchievementCriteria(criteriaTypeEquipEpicItem, uint32(slot), 1)
			}
			s.fireEquipHook(ctx, int64(itemGUID), bag, slot)
		}
		return itemGUID, nil
	}

	var srcCount int64
	_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(count, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&srcCount)
	if _, err := cdb.ExecContext(ctx, "UPDATE item_instance SET count = count + ? WHERE guid = ?", srcCount, existingGUID); err != nil {
		return 0, err
	}
	if update && self {
		_ = s.sendInventoryItems(ctx)
	}
	// RemoveEnchantmentDurations / RemoveItemDurations have no Go remove
	// arms; SetNotRefundable and RemoveTradeableItem are unmodeled, and
	// the source row is deleted outright, so the SetOwnerGUID leg is moot.
	s.clearSoulboundTradeable(ctx, itemGUID)
	s.deleteInventoryItemRow(ctx, itemGUID)
	s.applyEquipCooldown(ctx, int64(existingGUID), entry)
	if self {
		s.fireEquipHook(ctx, int64(existingGUID), bag, slot)
	}
	return existingGUID, nil
}
