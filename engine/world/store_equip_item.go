package world

import (
	"context"
	"errors"
	"strings"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Player::StoreNewItem / StoreItem / _StoreItem / EquipNewItem / EquipItem /
// QuickEquipItem / BankItem / RemoveItem / MoveItemFromInventory /
// MoveItemToInventory / DestroyItem (Player.cpp:12129-12725) and their
// Item::CreateItem / Item::CloneItem helpers. The Go inventory model is DB rows (item_instance +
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
	// Item::SendTimeUpdate pushes the REMAINING ITEM_FIELD_DURATION, not
	// the template value: a re-stored item with partial time left must
	// not restart the client countdown from the full template duration.
	var duration int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(duration, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&duration); err != nil || duration <= 0 {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(itemGUID|(uint64(0x4000)<<48), uint32(duration)), true)
}

// createItemInstance mirrors Item::CreateItem(item, count, player)
// (Item.cpp:996-1021) plus the StoreNewItem random-property leg
// (Player.cpp:12138-12139): a fresh item_instance row seeded with the
// template duration, spell charges and max durability. Count 0 fails
// and count clamps to GetMaxStackSize; a missing template fails, as in
// C++. A random property id whose DBC lookup misses leaves the id field
// 0 (Item::SetItemRandomProperties, Item.cpp:598-608).
func (s *session) createItemInstance(ctx context.Context, playerGUID uint64, entry, count uint32, randomPropertyID int32) (uint64, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, errInventoryFull
	}
	if count < 1 {
		return 0, errors.New("createItemInstance: zero count")
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, entry)
	if !ok {
		return 0, errors.New("createItemInstance: unknown item entry")
	}
	if maxStack := itemMaxStackSize(int64(info.Stackable)); count > maxStack {
		count = maxStack
	}
	enchantments := s.server.randomPropertyEnchantments(randomPropertyID)
	if enchantments == "" {
		randomPropertyID = 0
		enchantments = strings.Repeat("0 ", 36)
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
	duration, charges, maxDurability := s.server.itemTemplateCreateSeed(ctx, entry)
	_, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
		(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
		VALUES (?, ?, ?, 0, ?, ?, ?, 0, ?, ?, ?, 0, '')`,
		newGUID, entry, playerGUID, count, duration, charges, enchantments, randomPropertyID, maxDurability)
	if err != nil {
		return 0, err
	}
	return newGUID, nil
}

// cloneItemInstance mirrors Item::CloneItem(count, player)
// (Item.cpp:1023-1037): CreateItem seeds the row from the template
// (spell charges, max durability, playedTime/text zero), then creator,
// gift creator, flags without REFUNDABLE/BOP_TRADEABLE, the source's
// remaining duration and — player non-null at this call site
// (Player::_StoreItem, Player.cpp:12210) — the random property carry
// over. Enchantments otherwise reset; only the random-property slots
// are re-applied.
func (s *session) cloneItemInstance(ctx context.Context, playerGUID uint64, itemGUID uint64, count uint32) (uint64, error) {
	if count < 1 {
		return 0, errors.New("cloneItemInstance: zero count")
	}
	cdb := s.server.CharactersStore.DB
	var entry, creatorGUID, giftCreatorGUID, duration, flags, randomPropertyID int64
	if err := cdb.QueryRowContext(ctx, `SELECT itemEntry, creatorGuid, giftCreatorGuid, duration, flags, randomPropertyId
		FROM item_instance WHERE guid = ?`, itemGUID).Scan(&entry, &creatorGUID, &giftCreatorGUID, &duration, &flags, &randomPropertyID); err != nil {
		return 0, err
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, uint32(entry))
	if !ok {
		return 0, errors.New("cloneItemInstance: unknown item entry")
	}
	if maxStack := itemMaxStackSize(int64(info.Stackable)); count > maxStack {
		count = maxStack
	}
	_, charges, maxDurability := s.server.itemTemplateCreateSeed(ctx, uint32(entry))
	enchantments := s.server.randomPropertyEnchantments(int32(randomPropertyID))
	if enchantments == "" {
		randomPropertyID = 0
		enchantments = strings.Repeat("0 ", 36)
	}
	flags &^= int64(itemInstanceFlagRefundable | itemInstanceFlagBOPTradeable)
	var newGUID uint64
	if reserved, ok := s.server.generateItemGUIDRange(1); ok {
		newGUID = uint64(reserved) + 1
	} else {
		var base int64
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&base)
		newGUID = uint64(base) + 1
	}
	_, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
		(guid, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '')`,
		newGUID, entry, playerGUID, creatorGUID, giftCreatorGUID, count, duration, charges, flags, enchantments, randomPropertyID, maxDurability)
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
				s.updateAchievementCriteriaWithItemEntry(criteriaTypeEquipEpicItem, uint32(slot), 1, entry)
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

// quickEquipItem mirrors Player::QuickEquipItem (Player.cpp:12428-12454):
// the login-path equip (sole C++ caller is the _LoadInventory equipment arm,
// Player.cpp:18368). It visualizes the item (bind + placement + visible
// slot), pushes the inventory update when in world, and runs Titan's Grip
// plus the equip achievements and the Eluna hook. Unlike EquipItem it has no
// IsAlive gate, no _ApplyItemMods, no weapon-switch GCD and no equip
// cooldown. AddEnchantmentDurations has no Go arm.
func (s *session) quickEquipItem(ctx context.Context, playerGUID uint64, pos uint16, itemGUID uint64, entry uint32) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return
	}
	slot := uint8(pos & 255)
	if equipBindsOnVisualize(s.storeItemBonding(ctx, entry)) {
		s.setItemSoulbound(ctx, itemGUID)
	}
	if err := s.moveInventoryRow(ctx, playerGUID, itemGUID, 0, slot); err != nil {
		return
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if !self {
		return
	}
	// Player::QuickEquipItem (Player.cpp:12431-12433) calls
	// AddItemDurations first, before visualizing the item: a duration
	// item equipped at login pushes its remaining time at once.
	s.sendEquippedItemTimeUpdate(ctx, int64(itemGUID))
	s.syncEquipmentCache(ctx)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	if slot == equipSlotMainhand || slot == equipSlotOffhand {
		s.checkTitanGripPenalty(ctx)
	}
	s.updateAchievementCriteria(criteriaTypeEquipItem, entry, 1)
	if s.storeItemQuality(ctx, entry) >= 5 {
		s.updateAchievementCriteriaWithItemEntry(criteriaTypeEquipEpicItem, uint32(slot), 1, entry)
	}
	s.fireEquipHook(ctx, int64(itemGUID), uint8(pos>>8), slot)
}

// bankItem mirrors Player::BankItem (Player.cpp:12496-12499): a bare
// StoreItem delegate.
func (s *session) bankItem(ctx context.Context, playerGUID uint64, dest []itemPosCount, itemGUID uint64, entry uint32, update bool) (uint64, error) {
	return s.storeItem(ctx, playerGUID, dest, itemGUID, entry, update)
}

// setItemNotRefundable mirrors Item::SetNotRefundable (Item.cpp:1113-1129):
// a non-refundable item is an early return; otherwise the refundable
// flag clears (queued to the owner as a VALUES update) and the refund
// data keyed by item guid deletes. The refund-recipient / paid-money
// resets and the owner's DeleteRefundReference have no Go row model.
func (s *session) setItemNotRefundable(ctx context.Context, itemGUID uint64) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return
	}
	cdb := s.server.CharactersStore.DB
	var flags int64
	if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(flags, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&flags); err != nil || flags&int64(itemInstanceFlagRefundable) == 0 {
		return
	}
	_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), itemGUID)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ?", itemGUID)
	if s.player != nil && s.playerGUID != 0 {
		s.sendItemFlagsUpdate(ctx, itemGUID)
	}
}

// removeItem mirrors Player::RemoveItem (Player.cpp:12501-12584): the item
// leaves storage temporarily without being deleted — the placement row is
// dropped while the item_instance row survives. A bag-0 item in a bag slot
// drops its set bonus, dependent auras and (mainhand only) random-property
// enchantments, then re-derives stats and clears the visible slot; a bagged
// item is just unlinked from its bag. RemoveEnchantmentDurations /
// RemoveItemDurations have no Go remove arms; RemoveTradeableItem only
// touches the in-memory tradeable set, so it is a no-op here — the
// BOP-tradeable flag and soulbound-trade row survive a mere remove, unlike
// in DestroyItem. Returns the removed item's identity for the
// MoveItemFromInventory quest / refundable / despawn legs. The C++
// _ApplyItemMods(false) ordering (mods off before the slot clears) folds
// into the full re-derivation, which must run after the row is gone.
func (s *session) removeItem(ctx context.Context, playerGUID uint64, bag, slot uint8, update bool) (itemGUID uint64, itemEntry uint32, count uint32, ok bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, 0, 0, false
	}
	if bag == 0 {
		bag = invSlotBag0
	}
	bagKey, keyOK := s.storeBagKey(ctx, playerGUID, bag)
	if !keyOK {
		return 0, 0, 0, false
	}
	rowGUID, rowEntry, rowCount, rowOK := s.inventoryItemRowAt(ctx, playerGUID, bagKey, slot)
	if !rowOK {
		return 0, 0, 0, false
	}
	itemGUID, itemEntry, count, ok = rowGUID, uint32(rowEntry), rowCount, true
	self := s.player != nil && playerGUID == s.playerGUID
	cdb := s.server.CharactersStore.DB
	deletePlacement := func() {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?", playerGUID, bagKey, slot)
	}
	if bag == invSlotBag0 {
		if slot < invSlotBagEnd && self {
			s.removeItemSetItem(ctx, itemEntry)
			if slot < equipSlotEnd {
				s.removeItemDependentAuras(ctx, itemGUID)
				if slot == equipSlotMainhand {
					// Player.cpp:12536-12545: a suffix item clears
					// PROP_ENCHANTMENT_SLOT_3/4, anything else clears
					// PROP_ENCHANTMENT_SLOT_0/1 (ItemDefines.h:155-159).
					// The suffix factor is set exactly for random-suffix
					// items (randomPropertyId < 0, Item.cpp:474, 619).
					var randomPropertyID int64
					_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(randomPropertyId, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&randomPropertyID)
					if randomPropertyID < 0 {
						s.writeItemEnchantmentSlot(ctx, itemGUID, 10, 0, 0)
						s.writeItemEnchantmentSlot(ctx, itemGUID, 11, 0, 0)
					} else {
						s.writeItemEnchantmentSlot(ctx, itemGUID, 7, 0, 0)
						s.writeItemEnchantmentSlot(ctx, itemGUID, 8, 0, 0)
					}
				}
			}
		}
		deletePlacement()
		if slot < invSlotBagEnd && self {
			s.syncEquipmentCache(ctx)
			if slot == equipSlotMainhand || slot == equipSlotOffhand {
				s.checkTitanGripPenalty(ctx)
			}
		}
	} else {
		deletePlacement()
	}
	if update && self {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
	return itemGUID, itemEntry, count, true
}

// moveItemFromInventory mirrors Player::MoveItemFromInventory
// (Player.cpp:12586-12601): the common remove-without-delete for trade,
// auction, guild bank and mail — RemoveItem, the removed-quest check, the
// refundable clear, then the world despawn. RemoveItemFromUpdateQueueOf has
// no Go twin (no per-item update queue; rows persist immediately).
func (s *session) moveItemFromInventory(ctx context.Context, playerGUID uint64, bag, slot uint8, update bool) {
	itemGUID, entry, count, ok := s.removeItem(ctx, playerGUID, bag, slot, update)
	if !ok {
		return
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if self {
		s.adjustQuestItemCount(ctx, entry, count, false)
	}
	s.setItemNotRefundable(ctx, itemGUID)
	if self {
		s.despawnItem(itemGUID)
	}
}

// moveItemToInventory mirrors Player::MoveItemToInventory
// (Player.cpp:12603-12629): the common add-without-delete for trade, guild
// bank and mail — StoreItem, then for a non-merged store the owner fix and
// the BoP-tradeable mark, then the added-quest check and the receive-epic
// criterion. SetState (ITEM_CHANGED / ITEM_NEW) has no Go twin (rows are
// written directly); AddTradeableItem only inserts into the in-memory
// tradeable set, so it is a no-op — the soulbound-trade DB row is written
// by SetSoulboundTradeable at bind time (Player.cpp:12149, 18530).
func (s *session) moveItemToInventory(ctx context.Context, playerGUID uint64, dest []itemPosCount, itemGUID uint64, entry uint32, update bool, inCharacterInventoryDB bool) (uint64, error) {
	_ = inCharacterInventoryDB
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return 0, nil
	}
	var count int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(count, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&count)
	storedGUID, err := s.storeItem(ctx, playerGUID, dest, itemGUID, entry, update)
	if err != nil {
		return storedGUID, err
	}
	if storedGUID == itemGUID {
		var ownerGUID int64
		if qerr := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(owner_guid, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&ownerGUID); qerr == nil && uint64(ownerGUID) != playerGUID {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", playerGUID, itemGUID)
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_gifts SET guid = ? WHERE item_guid = ?", playerGUID, itemGUID)
		}
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if self {
		s.adjustQuestItemCount(ctx, entry, uint32(count), true)
		if s.storeItemQuality(ctx, entry) >= 4 {
			s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, entry, uint32(count))
		}
	}
	return storedGUID, nil
}

// destroyItem mirrors Player::DestroyItem (Player.cpp:12631-12725): the
// whole item leaves the game. A non-empty bag destroys its contents first
// (recursing with the bag's own slot as the bag byte, as in C++); a wrapped
// item drops its gift row; refundable / soulbound-tradeable state clears;
// obtain spells unapply; OnItemRemove fires while the row still resolves;
// an equipped item drops its set bonus and re-derives stats with the
// visible slot cleared; a lootable container drops its stored loot; the
// removed-quest check runs; the instance row itself is deleted. Unlike
// RemoveItem there is no dependent-aura removal, no mainhand enchant
// clears and no Titan's Grip check. RemoveEnchantmentDurations /
// RemoveItemDurations have no Go remove arms; RemoveTradeableItem only
// touches the in-memory tradeable set.
func (s *session) destroyItem(ctx context.Context, playerGUID uint64, bag, slot uint8, update bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if bag == 0 {
		bag = invSlotBag0
	}
	bagKey, keyOK := s.storeBagKey(ctx, playerGUID, bag)
	if !keyOK {
		return
	}
	itemGUID, entry64, count, ok := s.inventoryItemRowAt(ctx, playerGUID, bagKey, slot)
	if !ok {
		return
	}
	entry := uint32(entry64)
	cdb := s.server.CharactersStore.DB
	self := s.player != nil && playerGUID == s.playerGUID
	contained, err := cdb.QueryContext(ctx, "SELECT slot FROM character_inventory WHERE bag = ? ORDER BY slot", itemGUID)
	if err == nil {
		var containedSlots []uint8
		for contained.Next() {
			var containedSlot int64
			if scanErr := contained.Scan(&containedSlot); scanErr == nil {
				containedSlots = append(containedSlots, uint8(containedSlot))
			}
		}
		contained.Close()
		for _, containedSlot := range containedSlots {
			s.destroyItem(ctx, playerGUID, slot, containedSlot, update)
		}
	}
	var giftEntry int64
	if qerr := cdb.QueryRowContext(ctx, "SELECT entry FROM character_gifts WHERE item_guid = ? LIMIT 1", itemGUID).Scan(&giftEntry); qerr == nil {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", itemGUID)
	}
	s.setItemNotRefundable(ctx, itemGUID)
	s.clearSoulboundTradeable(ctx, itemGUID)
	s.applyItemObtainSpells(ctx, entry, itemGUID, false)
	s.fireItemRemoveHook(ctx, itemGUID)
	if bag == invSlotBag0 && slot < invSlotBagEnd && self {
		s.removeItemSetItem(ctx, entry)
	}
	_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?", playerGUID, bagKey, slot)
	if bag == invSlotBag0 && slot < invSlotBagEnd && self {
		s.syncEquipmentCache(ctx)
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var tplFlags int64
		if qerr := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ? LIMIT 1", entry).Scan(&tplFlags); qerr == nil && tplFlags&0x4 != 0 {
			s.server.removeStoredContainerLoot(ctx, itemGUID)
		}
	}
	if self {
		s.adjustQuestItemCount(ctx, entry, count, false)
	}
	if update && self {
		s.despawnItem(itemGUID)
	}
	_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
}

// destroyScanPlacement is one (bag byte, slot) placement in the
// Player::DestroyItemCount scan order. bagKey is the character_inventory
// bag key (0 for bag-0, the bag item's GUID for contents); bagByte is the
// C++ bag byte DestroyItem takes (255 for bag-0, the bag's own slot for
// contents). checkUnequip marks the equipment-loop placements, the only
// ones the C++ unequip check gates.
type destroyScanPlacement struct {
	bagKey       int64
	bagByte      uint8
	slot         uint8
	guid         uint64
	count        uint32
	checkUnequip bool
}

// destroyScanBag0Range appends the bag-0 placements in [lo, hi) to out, in
// slot order, optionally filtered to one entry.
func (s *session) destroyScanBag0Range(ctx context.Context, playerGUID uint64, entry uint32, filterEntry bool, lo, hi uint8, checkUnequip bool, out []destroyScanPlacement) []destroyScanPlacement {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return out
	}
	query := `SELECT ci.slot, ci.item, ii.count FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot >= ? AND ci.slot < ?`
	args := []any{playerGUID, lo, hi}
	if filterEntry {
		query += ` AND ii.itemEntry = ?`
		args = append(args, entry)
	}
	query += ` ORDER BY ci.slot`
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var slot, guid, count int64
		if err := rows.Scan(&slot, &guid, &count); err != nil || guid <= 0 {
			continue
		}
		out = append(out, destroyScanPlacement{bagKey: 0, bagByte: invSlotBag0, slot: uint8(slot), guid: uint64(guid), count: uint32(count), checkUnequip: checkUnequip})
	}
	return out
}

// destroyScanBagContents appends the contents of the bag in bag-0 slot
// bagSlot to out, in slot order, optionally filtered to one entry.
func (s *session) destroyScanBagContents(ctx context.Context, playerGUID uint64, entry uint32, filterEntry bool, bagSlot uint8, out []destroyScanPlacement) []destroyScanPlacement {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return out
	}
	var bagGUID int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? LIMIT 1`, playerGUID, bagSlot).Scan(&bagGUID); err != nil || bagGUID == 0 {
		return out
	}
	query := `SELECT ci.slot, ci.item, ii.count FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.bag = ?`
	args := []any{bagGUID}
	if filterEntry {
		query += ` AND ii.itemEntry = ?`
		args = append(args, entry)
	}
	query += ` ORDER BY ci.slot`
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var slot, guid, count int64
		if err := rows.Scan(&slot, &guid, &count); err != nil || guid <= 0 {
			continue
		}
		out = append(out, destroyScanPlacement{bagKey: bagGUID, bagByte: bagSlot, slot: uint8(slot), guid: uint64(guid), count: uint32(count)})
	}
	return out
}

// destroyScanPlacements lists the player's item placements in the
// Player::DestroyItemCount scan order (Player.cpp:12727): backpack,
// keyring/currency, equipped-bag contents, equipment + equipped bags, and
// (when bank is set) bank + bank-bag contents. Bank bags themselves are
// never placements — C++ visits only their contents.
func (s *session) destroyScanPlacements(ctx context.Context, playerGUID uint64, entry uint32, filterEntry, keyring, bank bool) []destroyScanPlacement {
	var out []destroyScanPlacement
	out = s.destroyScanBag0Range(ctx, playerGUID, entry, filterEntry, invSlotItemStart, invSlotItemEnd, false, out)
	if keyring {
		out = s.destroyScanBag0Range(ctx, playerGUID, entry, filterEntry, invSlotKeyringStart, currencyTokenSlotEnd, false, out)
	}
	for bagSlot := invSlotBagStart; bagSlot < invSlotBagEnd; bagSlot++ {
		out = s.destroyScanBagContents(ctx, playerGUID, entry, filterEntry, bagSlot, out)
	}
	out = s.destroyScanBag0Range(ctx, playerGUID, entry, filterEntry, 0, invSlotBagEnd, true, out)
	if bank {
		out = s.destroyScanBag0Range(ctx, playerGUID, entry, filterEntry, bankSlotStart, bankBagSlotStart, false, out)
		for bagSlot := bankBagSlotStart; bagSlot < bankBagSlotEnd; bagSlot++ {
			out = s.destroyScanBagContents(ctx, playerGUID, entry, filterEntry, bagSlot, out)
		}
	}
	return out
}

// destroyItemCountByEntry mirrors Player::DestroyItemCount(uint32, uint32,
// bool, bool) (Player.cpp:12727-12918): walk the entry's stacks in C++
// scan order, destroying whole stacks through DestroyItem and trimming
// the stack that covers the remainder, skipping items in trade. The
// equipment-loop whole-stack arm honors unequip_check through
// CanUnequipItem; the partial-trim arm never checks it, as in C++. The
// return is C++'s remcount: the whole-stack subtotal, which under-reports
// the trim in the partial branch (the rows left behind are exact).
func (s *session) destroyItemCountByEntry(ctx context.Context, playerGUID uint64, entry, count uint32, update, unequipCheck bool) uint32 {
	if count == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	self := s.player != nil && playerGUID == s.playerGUID
	var remcount uint32
	for _, p := range s.destroyScanPlacements(ctx, playerGUID, entry, true, true, true) {
		if remcount >= count {
			break
		}
		guid, _, curCount, ok := s.inventoryItemRowAt(ctx, playerGUID, p.bagKey, p.slot)
		if !ok || guid != p.guid {
			continue
		}
		if s.server.itemInTrade(guid) {
			continue
		}
		if curCount+remcount <= count {
			if p.checkUnequip && unequipCheck && s.canUnequipItem(ctx, playerGUID, uint16(invSlotBag0)<<8|uint16(p.slot), false) != equipErrOk {
				continue
			}
			remcount += curCount
			s.destroyItem(ctx, playerGUID, p.bagByte, p.slot, update)
			if remcount >= count {
				return remcount
			}
		} else {
			trim := count - remcount
			if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", trim, guid); err != nil {
				return remcount
			}
			if self {
				s.adjustQuestItemCount(ctx, entry, trim, false)
			}
			if update && self {
				_ = s.sendInventoryItems(ctx)
				s.sendPlayerUpdate()
			}
			return remcount
		}
	}
	if update && self && remcount > 0 {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
	return remcount
}

// destroyZoneLimitedItem mirrors Player::DestroyZoneLimitedItem
// (Player.cpp:12920-12949): destroy every item whose template binds it to
// another map or zone (Item::IsLimitedToAnotherMapOrZone, Item.cpp:965:
// Map != 0 and != current map, or Area != 0 and != new zone). The scan
// covers backpack, keyring/currency, equipped-bag contents and equipment +
// equipped bags — C++ has no bank legs here.
func (s *session) destroyZoneLimitedItem(ctx context.Context, playerGUID uint64, update bool, newZone uint32) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var curMap uint32
	if s.player != nil && playerGUID == s.playerGUID {
		curMap = s.player.Map
	} else {
		var mapID int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(map, 0) FROM characters WHERE guid = ?", playerGUID).Scan(&mapID); err != nil {
			return
		}
		curMap = uint32(mapID)
	}
	for _, p := range s.destroyScanPlacements(ctx, playerGUID, 0, false, true, false) {
		guid, entry, _, ok := s.inventoryItemRowAt(ctx, playerGUID, p.bagKey, p.slot)
		if !ok || guid != p.guid {
			continue
		}
		data, err := s.loadItemQueryData(ctx, uint32(entry))
		if err != nil {
			continue
		}
		if (data.Map != 0 && data.Map != curMap) || (data.Area != 0 && data.Area != newZone) {
			s.destroyItem(ctx, playerGUID, p.bagByte, p.slot, update)
		}
	}
}

// destroyConjuredItems mirrors Player::DestroyConjuredItems
// (Player.cpp:12951-12977): destroy every conjured consumable
// (ItemTemplate::IsConjuredConsumable, ItemTemplate.h:703: Class ==
// ITEM_CLASS_CONSUMABLE and Flags & ITEM_FLAG_CONJURED). The scan covers
// backpack, equipped-bag contents and equipment + equipped bags — C++ has
// no keyring or bank legs here.
func (s *session) destroyConjuredItems(ctx context.Context, playerGUID uint64, update bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	for _, p := range s.destroyScanPlacements(ctx, playerGUID, 0, false, false, false) {
		guid, entry, _, ok := s.inventoryItemRowAt(ctx, playerGUID, p.bagKey, p.slot)
		if !ok || guid != p.guid {
			continue
		}
		data, err := s.loadItemQueryData(ctx, uint32(entry))
		if err != nil {
			continue
		}
		if data.Class == itemClassConsumable && data.Flags&itemFlagConjured != 0 {
			s.destroyItem(ctx, playerGUID, p.bagByte, p.slot, update)
		}
	}
}

// getItemByEntry mirrors Player::GetItemByEntry (Player.cpp:12979-13006):
// the first item of the entry in C++ scan order — backpack,
// keyring/currency, equipped-bag contents, then equipment + equipped
// bags — never bank. Unlike DestroyItemCount there is no in-trade skip.
func (s *session) getItemByEntry(ctx context.Context, playerGUID uint64, entry uint32) (itemGUID uint64, count uint32, bagByte, slot uint8, ok bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, 0, 0, 0, false
	}
	var item int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		`SELECT ci.item FROM character_inventory ci
		 JOIN item_instance ii ON ii.guid = ci.item
		 LEFT JOIN character_inventory cb ON cb.guid = ? AND cb.bag = 0 AND cb.slot >= 19 AND cb.slot < 23 AND cb.item != 0 AND cb.item = ci.bag
		 WHERE ci.guid = ? AND ii.itemEntry = ? AND ci.item != 0
		 AND ((ci.bag = 0 AND (ci.slot < 39 OR (ci.slot >= 86 AND ci.slot < 150))) OR (ci.bag != 0 AND cb.item IS NOT NULL))
		 ORDER BY CASE
		 WHEN ci.bag = 0 AND ci.slot >= 23 AND ci.slot < 39 THEN 0
		 WHEN ci.bag = 0 AND ci.slot >= 86 AND ci.slot < 150 THEN 1
		 WHEN ci.bag != 0 THEN 2
		 ELSE 3 END, COALESCE(cb.slot, 0), ci.slot LIMIT 1`,
		playerGUID, playerGUID, entry).Scan(&item)
	if err != nil || item == 0 {
		return 0, 0, 0, 0, false
	}
	var bagKey, slotNo, itemCount int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT bag, slot FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`, playerGUID, item).Scan(&bagKey, &slotNo); err != nil {
		return 0, 0, 0, 0, false
	}
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(count, 0) FROM item_instance WHERE guid = ?`, item).Scan(&itemCount); err != nil {
		return 0, 0, 0, 0, false
	}
	bagByte = invSlotBag0
	if bagKey != 0 {
		var bagSlot int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT slot FROM character_inventory WHERE item = ? AND bag = 0 LIMIT 1`, bagKey).Scan(&bagSlot); err != nil {
			return 0, 0, 0, 0, false
		}
		bagByte = uint8(bagSlot)
	}
	return uint64(item), uint32(itemCount), bagByte, uint8(slotNo), true
}

// destroyItemCountByItem mirrors Player::DestroyItemCount(Item*, uint32&,
// bool) (Player.cpp:13007-13030): destroy the named item's whole stack
// when the remaining count covers it (deducting its count), else trim the
// stack by the remaining count and zero it, with the removed-quest check
// on the trimmed leg. The bag byte derives from the item's placement: the
// bag's own slot for a bagged item, bag-0 otherwise.
func (s *session) destroyItemCountByItem(ctx context.Context, playerGUID uint64, itemGUID uint64, count *uint32, update bool) {
	if itemGUID == 0 || count == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var bagKey, slotNo int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT bag, slot FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`, playerGUID, itemGUID).Scan(&bagKey, &slotNo); err != nil {
		return
	}
	var curCount, entry int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(count, 0), itemEntry FROM item_instance WHERE guid = ?`, itemGUID).Scan(&curCount, &entry); err != nil {
		return
	}
	bagByte := invSlotBag0
	if bagKey != 0 {
		var bagSlot int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT slot FROM character_inventory WHERE item = ? AND bag = 0 LIMIT 1`, bagKey).Scan(&bagSlot); err != nil {
			return
		}
		bagByte = uint8(bagSlot)
	}
	self := s.player != nil && playerGUID == s.playerGUID
	if uint32(curCount) <= *count {
		*count -= uint32(curCount)
		s.destroyItem(ctx, playerGUID, bagByte, uint8(slotNo), update)
		return
	}
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", *count, itemGUID); err != nil {
		return
	}
	if self {
		s.adjustQuestItemCount(ctx, uint32(entry), *count, false)
	}
	*count = 0
	if update && self {
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}
