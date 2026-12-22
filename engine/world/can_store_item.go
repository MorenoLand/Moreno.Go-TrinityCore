package world

import (
	"context"
	"strconv"
	"strings"
)

// Player::CanStoreItem family (Player.cpp:10350-11128) and its helpers.
//
// The C++ bag parameter uses INVENTORY_SLOT_BAG_0 (255, Player.h:532) for
// the backpack and the 19..22 equip slots for the carried bags; NULL_BAG is
// 0 and NULL_SLOT is 255 (Unit.h:57-61). character_inventory rows use bag 0
// for the backpack and the bag item's guid for bag contents, so the snapshot
// translates between the two encodings in one place.

const (
	// canStoreNullBag is C++ NULL_BAG (Unit.h:59): no specific bag.
	canStoreNullBag uint8 = 0
	// canStoreNullSlot is C++ NULL_SLOT (Unit.h:60): no specific slot.
	canStoreNullSlot uint8 = 255
	// canStoreBuybackSlotStart / canStoreBuybackSlotEnd bound the buyback
	// slots C++ CanStoreItem_InSpecificSlot refuses (Player.h:587-591).
	canStoreBuybackSlotStart uint8 = 74
	canStoreBuybackSlotEnd   uint8 = 86
	// canStorePlayerSlotEnd is C++ PLAYER_SLOT_END (Player.h:528).
	canStorePlayerSlotEnd uint8 = 150
	// itemLimitCategoryModeHave is C++ ITEM_LIMIT_CATEGORY_MODE_HAVE
	// (DBCEnums.h:368): the limit applies to the amount held in
	// inventory/bank. EQUIP mode is an equip-time concern, not a
	// store-time one.
	itemLimitCategoryModeHave uint32 = 0
)

// itemPosCount mirrors C++ ItemPosCount (Player.h:606-613): pos packs the
// bag in the high byte and the slot in the low byte.
type itemPosCount struct {
	pos   uint16
	count uint32
}

// isContainedIn mirrors ItemPosCount::isContainedIn (Player.cpp:24597):
// a position already in dest, by pos alone.
func (p itemPosCount) isContainedIn(dest []itemPosCount) bool {
	for _, d := range dest {
		if d.pos == p.pos {
			return true
		}
	}
	return false
}

// canStoreSrcItem is the Go-side stand-in for the C++ Item* pItem /
// pSrcItem parameters of the CanStoreItem family. A nil pointer means
// nullptr (a fresh item with no stored row yet).
type canStoreSrcItem struct {
	guid  uint64
	entry uint32
	count uint32
	// lootGenerated is C++ Item::m_lootGenerated: only set on items still
	// being looted, never on a stored row.
	lootGenerated bool
	// isGem is C++ ItemTemplate::GemProperties != 0: the GetItemCount gem
	// leg (Player.cpp:9938-9953) counts socketed copies of the entry.
	isGem bool
}

// loadCanStoreSrcItem reads the fields the CanStoreItem family needs for
// an existing inventory item owned by playerGUID.
func (s *session) loadCanStoreSrcItem(ctx context.Context, playerGUID uint64, itemGUID uint64) (*canStoreSrcItem, bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return nil, false
	}
	var entry uint32
	var count uint32
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.count FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, playerGUID, itemGUID).Scan(&entry, &count); err != nil {
		return nil, false
	}
	item := &canStoreSrcItem{guid: itemGUID, entry: entry, count: count}
	if d, err := s.loadItemQueryData(ctx, entry); err == nil {
		item.isGem = d.GemProperties != 0
	}
	return item, true
}

// storeItemTemplate is the item_template slice the CanStoreItem family
// reads off the item being stored.
type storeItemTemplate struct {
	stackable int32 // raw Stackable, for the Stackable != 1 merge gate
	// maxStack is ItemTemplate::GetMaxStackSize (ItemTemplate.h:686):
	// Stackable <= 0 or INT_MAX reads as 0x7FFFFFFF-1.
	maxStack        uint32
	bagFamily       uint32
	containerSlots  uint32
	class           uint32
	subClass        uint32
	isCurrencyToken bool
}

// loadStoreItemTemplate mirrors the template read of Player::CanStoreItem
// (Player.cpp:10701): a missing template is the caller's ITEM_NOT_FOUND.
func (s *session) loadStoreItemTemplate(ctx context.Context, entry uint32) (storeItemTemplate, bool) {
	d, err := s.loadItemQueryData(ctx, entry)
	if err != nil {
		return storeItemTemplate{}, false
	}
	tpl := storeItemTemplate{
		stackable:       d.Stackable,
		bagFamily:       d.BagFamily,
		containerSlots:  d.ContainerSlots,
		class:           d.Class,
		subClass:        d.SubClass,
		isCurrencyToken: d.BagFamily&bagFamilyMaskCurrencyTokens != 0,
	}
	tpl.maxStack = uint32(0x7FFFFFFF - 1)
	if d.Stackable > 0 && d.Stackable != 2147483647 {
		tpl.maxStack = uint32(d.Stackable)
	}
	return tpl, true
}

// storeInvItem is one carried inventory row.
type storeInvItem struct {
	guid  uint64
	entry uint32
	count uint32
}

// storeBag is one equipped bag (bag-0 slots 19..22) with its contents.
type storeBag struct {
	guid     uint64
	entry    uint32
	class    uint32
	subClass uint32
	slots    uint32 // ContainerSlots
	contents map[uint8]*storeInvItem
}

// storeInventory is the carried-inventory snapshot the CanStoreItem family
// scans: bag-0 slots 0..38 and 86..149 plus the contents of the equipped
// bags. Bank rows are never consulted — CanStoreItem cannot place into
// the bank.
type storeInventory struct {
	bag0      map[uint8]*storeInvItem
	bags      map[uint8]*storeBag // keyed by the bag's equip slot (19..22)
	templates map[uint32]storeItemTemplate
}

func (inv *storeInventory) templateFor(s *session, ctx context.Context, entry uint32) (storeItemTemplate, bool) {
	if tpl, ok := inv.templates[entry]; ok {
		return tpl, true
	}
	tpl, ok := s.loadStoreItemTemplate(ctx, entry)
	if !ok {
		return storeItemTemplate{}, false
	}
	if inv.templates == nil {
		inv.templates = make(map[uint32]storeItemTemplate)
	}
	inv.templates[entry] = tpl
	return tpl, true
}

// itemByPos mirrors Player::GetItemByPos (Player.cpp:10033): bag 255 is
// the backpack, 19..22 are the equipped bags.
func (inv *storeInventory) itemByPos(bag, slot uint8) *storeInvItem {
	if bag == invSlotBag0 {
		return inv.bag0[slot]
	}
	if b, ok := inv.bags[bag]; ok {
		return b.contents[slot]
	}
	return nil
}

// bagByPos mirrors Player::GetBagByPos (Player.cpp:10055): the bag item
// in an inventory (19..22) or bank-bag (67..73) slot. Only carried bags
// are in the snapshot.
func (inv *storeInventory) bagByPos(bag uint8) *storeBag {
	if (bag >= invSlotBagStart && bag < invSlotBagEnd) || (bag >= 67 && bag < 74) {
		return inv.bags[bag]
	}
	return nil
}

// loadStoreInventory builds the carried-inventory snapshot for playerGUID.
func (s *session) loadStoreInventory(ctx context.Context, playerGUID uint64) *storeInventory {
	inv := &storeInventory{bag0: make(map[uint8]*storeInvItem), bags: make(map[uint8]*storeBag), templates: make(map[uint32]storeItemTemplate)}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return inv
	}
	cdb := s.server.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.slot, ci.item, ii.itemEntry, ii.count
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))
		ORDER BY ci.slot ASC`, playerGUID, invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd)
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
	for slot := invSlotBagStart; slot < invSlotBagEnd; slot++ {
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

// isBagPos mirrors Player::IsBagPos (Player.cpp:10174): the pos names a
// bag slot (inventory 19..22 or bank-bag 67..73) in the backpack.
func isBagPos(bag, slot uint8) bool {
	if bag != invSlotBag0 {
		return false
	}
	return (slot >= invSlotBagStart && slot < invSlotBagEnd) || (slot >= 67 && slot < 74)
}

// canStoreSearch is the running state of one CanStoreItem call: the
// snapshot, the item being stored, the source item, and the dest/count
// pair the helpers fill (C++ ItemPosCountVec& dest, uint32& count).
type canStoreSearch struct {
	server         *Server
	inv            *storeInventory
	proto          storeItemTemplate
	protoEntry     uint32
	src            *canStoreSrcItem
	srcNotEmptyBag bool
	dest           []itemPosCount
	count          uint32
}

// canBeMergedPartlyWith mirrors Item::CanBeMergedPartlyWith
// (Item.cpp:782-797): a loot-generated target answers
// EQUIP_ERR_ALREADY_LOOTED first; same entry with free stack space
// merges.
func (q *canStoreSearch) canBeMergedPartlyWith(target *storeInvItem) uint8 {
	if q.server != nil && q.server.containerLootGenerated(target.guid) {
		return equipErrAlreadyLooted
	}
	if target.entry != q.protoEntry {
		return equipErrItemCantStack
	}
	if target.count >= q.proto.maxStack {
		return equipErrItemCantStack
	}
	return equipErrOk
}

// addPosition appends (bag, slot, needSpace) to dest unless the position
// is already there (ItemPosCount::isContainedIn), and deducts it from
// the remaining count.
func (q *canStoreSearch) addPosition(bag, slot uint8, needSpace uint32) {
	if needSpace > q.count {
		needSpace = q.count
	}
	pos := itemPosCount{pos: uint16(bag)<<8 | uint16(slot), count: needSpace}
	if !pos.isContainedIn(q.dest) {
		q.dest = append(q.dest, pos)
		q.count -= needSpace
	}
}

// canStoreItemInSpecificSlot mirrors Player::CanStoreItem_InSpecificSlot
// (Player.cpp:10508-10579).
func (q *canStoreSearch) canStoreItemInSpecificSlot(bag, slot uint8, swap bool) uint8 {
	pItem2 := q.inv.itemByPos(bag, slot)
	// ignore move item (this slot will be empty at move)
	if pItem2 != nil && q.src != nil && pItem2.guid == q.src.guid {
		pItem2 = nil
	}
	if q.src != nil && q.srcNotEmptyBag && !isBagPos(bag, slot) {
		return equipErrCanOnlyDoWithEmptyBags
	}
	var needSpace uint32
	if pItem2 == nil || swap {
		if bag == invSlotBag0 {
			// keyring case (GetMaxKeyringSize, Player.h:1144, is the
			// 86..118 span)
			if slot >= invSlotKeyringStart && slot < invSlotKeyringEnd && q.proto.bagFamily&bagFamilyMaskKeys == 0 {
				return equipErrItemDoesntGoIntoBag
			}
			// currencytoken case
			if slot >= currencyTokenSlotStart && slot < currencyTokenSlotEnd && !q.proto.isCurrencyToken {
				return equipErrItemDoesntGoIntoBag
			}
			// prevent cheating
			if (slot >= canStoreBuybackSlotStart && slot < canStoreBuybackSlotEnd) || slot >= canStorePlayerSlotEnd {
				return equipErrItemDoesntGoIntoBag
			}
		} else {
			pBag := q.inv.bagByPos(bag)
			if pBag == nil {
				return equipErrItemDoesntGoIntoBag
			}
			if uint32(slot) >= pBag.slots {
				return equipErrItemDoesntGoIntoBag
			}
			if !itemCanGoIntoBag(pBag.class, pBag.subClass, q.proto.bagFamily) {
				return equipErrItemDoesntGoIntoBag
			}
		}
		// non empty stack with space
		needSpace = q.proto.maxStack
	} else {
		// can be merged at least partly
		if res := q.canBeMergedPartlyWith(pItem2); res != equipErrOk {
			return res
		}
		// free stack space or infinity
		needSpace = q.proto.maxStack - pItem2.count
	}
	q.addPosition(bag, slot, needSpace)
	return equipErrOk
}

// canStoreItemInBag mirrors Player::CanStoreItem_InBag
// (Player.cpp:10582-10649).
func (q *canStoreSearch) canStoreItemInBag(bag uint8, merge, nonSpecialized bool, skipBag, skipSlot uint8) uint8 {
	// skip specific bag already processed in first called CanStoreItem_InBag
	if bag == skipBag {
		return equipErrItemDoesntGoIntoBag
	}
	// skip non-existing bag or self targeted bag
	pBag := q.inv.bagByPos(bag)
	if pBag == nil || (q.src != nil && pBag.guid == q.src.guid) {
		return equipErrItemDoesntGoIntoBag
	}
	if q.src != nil && q.srcNotEmptyBag {
		return equipErrCanOnlyDoWithEmptyBags
	}
	// specialized bag mode or non-specialized
	if nonSpecialized != (pBag.class == itemClassContainer && pBag.subClass == itemSubClassContainer) {
		return equipErrItemDoesntGoIntoBag
	}
	if !itemCanGoIntoBag(pBag.class, pBag.subClass, q.proto.bagFamily) {
		return equipErrItemDoesntGoIntoBag
	}
	for j := uint32(0); j < pBag.slots; j++ {
		// skip specific slot already processed in first called CanStoreItem_InSpecificSlot
		if j == uint32(skipSlot) {
			continue
		}
		pItem2 := q.inv.itemByPos(bag, uint8(j))
		// ignore move item (this slot will be empty at move)
		if pItem2 != nil && q.src != nil && pItem2.guid == q.src.guid {
			pItem2 = nil
		}
		// if merge skip empty, if !merge skip non-empty
		if (pItem2 != nil) != merge {
			continue
		}
		needSpace := q.proto.maxStack
		if pItem2 != nil {
			// can be merged at least partly
			if q.canBeMergedPartlyWith(pItem2) != equipErrOk {
				continue
			}
			// decrease at current stacksize
			needSpace -= pItem2.count
		}
		q.addPosition(bag, uint8(j), needSpace)
		if q.count == 0 {
			return equipErrOk
		}
	}
	return equipErrOk
}

// canStoreItemInInventorySlots mirrors
// Player::CanStoreItem_InInventorySlots (Player.cpp:10651-10700).
func (q *canStoreSearch) canStoreItemInInventorySlots(slotBegin, slotEnd uint8, merge bool, skipBag, skipSlot uint8) uint8 {
	// this is never called for non-bag slots so we can do this
	if q.src != nil && q.srcNotEmptyBag {
		return equipErrCanOnlyDoWithEmptyBags
	}
	for j := uint32(slotBegin); j < uint32(slotEnd); j++ {
		// skip specific slot already processed in first called CanStoreItem_InSpecificSlot
		if invSlotBag0 == skipBag && j == uint32(skipSlot) {
			continue
		}
		pItem2 := q.inv.itemByPos(invSlotBag0, uint8(j))
		// ignore move item (this slot will be empty at move)
		if pItem2 != nil && q.src != nil && pItem2.guid == q.src.guid {
			pItem2 = nil
		}
		// if merge skip empty, if !merge skip non-empty
		if (pItem2 != nil) != merge {
			continue
		}
		needSpace := q.proto.maxStack
		if pItem2 != nil {
			// can be merged at least partly
			if q.canBeMergedPartlyWith(pItem2) != equipErrOk {
				continue
			}
			// decrease at current stacksize
			needSpace -= pItem2.count
		}
		q.addPosition(invSlotBag0, uint8(j), needSpace)
		if q.count == 0 {
			return equipErrOk
		}
	}
	return equipErrOk
}

// storeItemCountPlain mirrors the carried+bank arms of
// Player::GetItemCount (Player.cpp:9914-9953) with inBankAlso=true and no
// gem leg: every character_inventory row for the player, except skipItem.
func (s *session) storeItemCountPlain(ctx context.Context, playerGUID uint64, entry uint32, skipItemGUID uint64) uint32 {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var total int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ? AND ci.item != ?`, playerGUID, entry, skipItemGUID).Scan(&total); err != nil || total < 0 {
		return 0
	}
	return uint32(total)
}

// storeSocketedGemCount mirrors the gem leg of Player::GetItemCount
// (Player.cpp:9938-9953): when the skipped item is a gem, gems of the
// entry socketed in other carried (bag-0 slots 0..38) and bank (39..66)
// items count too.
func (s *session) storeSocketedGemCount(ctx context.Context, playerGUID uint64, gemEntry uint32, skipItemGUID uint64) uint32 {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return 0
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, COALESCE(ii.enchantments,'') FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))`, playerGUID, invSlotItemEnd, 39, 67)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var n uint32
	for rows.Next() {
		var guid int64
		var entry int64
		var enchStr string
		if err := rows.Scan(&guid, &entry, &enchStr); err != nil || guid <= 0 {
			continue
		}
		if uint64(guid) == skipItemGUID {
			continue
		}
		d, err := s.loadItemQueryData(ctx, uint32(entry))
		if err != nil || d.Sockets[0].Color == 0 {
			continue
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
				if en, found, _ := s.server.Data.SpellItemEnchantment(eid); found && en.SrcItemID == gemEntry {
					n++
				}
			}
		}
	}
	return n
}

// storeItemCount mirrors Player::GetItemCount (Player.cpp:9914-9953)
// with inBankAlso=true: the entry's stack count across carried inventory
// and bank, except skipItem, plus the gem leg when the skipped item is a
// gem.
func (s *session) storeItemCount(ctx context.Context, playerGUID uint64, entry uint32, skipItem *canStoreSrcItem) uint32 {
	var skipGUID uint64
	if skipItem != nil {
		skipGUID = skipItem.guid
	}
	total := s.storeItemCountPlain(ctx, playerGUID, entry, skipGUID)
	if skipItem != nil && skipItem.isGem {
		total += s.storeSocketedGemCount(ctx, playerGUID, entry, skipGUID)
	}
	return total
}

// storeItemCountWithLimitCategory mirrors
// Player::GetItemCountWithLimitCategory (Player.cpp:9959-9987): the stack
// count of items whose template carries limitCategory, across carried
// inventory and bank, except skipItem. No gem leg — C++ counts the
// items' own templates only.
func (s *session) storeItemCountWithLimitCategory(ctx context.Context, playerGUID uint64, limitCategory uint32, skipItem *canStoreSrcItem) uint32 {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT entry FROM item_template WHERE ItemLimitCategory = ?`, limitCategory)
	if err != nil {
		return 0
	}
	var entries []uint32
	for rows.Next() {
		var e int64
		if rows.Scan(&e) == nil && e > 0 {
			entries = append(entries, uint32(e))
		}
	}
	rows.Close()
	var skipGUID uint64
	if skipItem != nil {
		skipGUID = skipItem.guid
	}
	var total uint32
	for _, e := range entries {
		total += s.storeItemCountPlain(ctx, playerGUID, e, skipGUID)
	}
	return total
}

// storeItemBindedNotWith mirrors Item::IsBindedNotWith (Item.cpp:1039):
// a soulbound item owned by someone else, not BOP-tradeable to this
// player, not account-wide bound.
func (s *session) storeItemBindedNotWith(ctx context.Context, item *canStoreSrcItem, playerGUID uint64) bool {
	if item == nil || item.guid == 0 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var flags int64
	var ownerGUID uint64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT flags, owner_guid FROM item_instance WHERE guid = ? LIMIT 1`, item.guid).Scan(&flags, &ownerGUID); err != nil {
		return false
	}
	// not binded item
	if flags&int64(itemInstanceFlagSoulbound) == 0 {
		return false
	}
	// own item
	if ownerGUID == playerGUID {
		return false
	}
	if flags&int64(itemInstanceFlagBOPTradeable) != 0 && s.tradeTaplistAllows(ctx, item.guid, playerGUID) {
		return false
	}
	// BOA item case
	if d, err := s.loadItemQueryData(ctx, item.entry); err == nil && d.Flags&itemFlagIsBoundToAccount != 0 {
		return false
	}
	return true
}

// canTakeMoreSimilarItems mirrors Player::CanTakeMoreSimilarItems
// (Player.cpp:10404-10459): the unique/max-count and HAVE-mode
// limit-category caps. Returns the result, the no_space_count out-param
// (0 unless the call failed with a partial count), and the
// itemLimitCategory out-param (set only on the limit-category failure).
func (s *session) canTakeMoreSimilarItems(ctx context.Context, playerGUID uint64, entry, count uint32, srcItem *canStoreSrcItem) (result uint8, noSpaceCount uint32, itemLimitCategory uint32) {
	if s == nil || s.server == nil {
		return equipErrCantCarryMoreOfThis, count, 0
	}
	info, ok := s.server.getItemStoreTemplateInfo(ctx, entry)
	if !ok {
		return equipErrCantCarryMoreOfThis, count, 0
	}
	if srcItem != nil && srcItem.lootGenerated {
		return equipErrAlreadyLooted, 0, 0
	}
	// no maximum
	if (info.MaxCount <= 0 && info.LimitCategory == 0) || info.MaxCount == 2147483647 {
		return equipErrOk, 0, 0
	}
	if info.MaxCount > 0 {
		curCount := s.storeItemCount(ctx, playerGUID, entry, srcItem)
		if uint64(curCount)+uint64(count) > uint64(info.MaxCount) {
			return equipErrCantCarryMoreOfThis, uint32(uint64(count) + uint64(curCount) - uint64(info.MaxCount)), 0
		}
	}
	// check unique-equipped limit
	if info.LimitCategory != 0 {
		quantity, flags, found := s.tradeItemLimitCategory(ctx, info.LimitCategory)
		if !found {
			return equipErrItemCantBeEquipped, count, 0
		}
		if flags == itemLimitCategoryModeHave {
			curCount := s.storeItemCountWithLimitCategory(ctx, playerGUID, info.LimitCategory, srcItem)
			if uint64(curCount)+uint64(count) > uint64(quantity) {
				return equipErrItemMaxLimitCategoryCountExceeded, uint32(uint64(count) + uint64(curCount) - uint64(quantity)), info.LimitCategory
			}
		}
	}
	return equipErrOk, 0, 0
}

// canTakeMoreSimilarItemsForItem mirrors the Item* overload of
// Player::CanTakeMoreSimilarItems (Player.cpp:10460-10463).
func (s *session) canTakeMoreSimilarItemsForItem(ctx context.Context, playerGUID uint64, srcItem *canStoreSrcItem) (uint8, uint32) {
	if srcItem == nil {
		return equipErrCantCarryMoreOfThis, 0
	}
	res, _, cat := s.canTakeMoreSimilarItems(ctx, playerGUID, srcItem.entry, srcItem.count, srcItem)
	return res, cat
}

// canStoreItem mirrors the entry overload of Player::CanStoreItem
// (Player.cpp:10701-11128): the full placement search, filling dest with
// (bag, slot, count) placements in C++ order. Returns the result, the
// dest placements, and the no_space_count out-param.
func (s *session) canStoreItem(ctx context.Context, playerGUID uint64, bag, slot uint8, entry, count uint32, srcItem *canStoreSrcItem, swap bool) (uint8, []itemPosCount, uint32) {
	proto, ok := s.loadStoreItemTemplate(ctx, entry)
	if !ok {
		if swap {
			return equipErrItemsCantBeSwapped, nil, count
		}
		return equipErrItemNotFound, nil, count
	}
	if srcItem != nil {
		// item used
		if srcItem.lootGenerated {
			return equipErrAlreadyLooted, nil, count
		}
		if s.storeItemBindedNotWith(ctx, srcItem, playerGUID) {
			return equipErrDontOwnThatItem, nil, count
		}
	}
	// check count of items (skip for auto move for same player from bank)
	var noSimilarCount uint32
	res, noSimilarCount, _ := s.canTakeMoreSimilarItems(ctx, playerGUID, entry, count, srcItem)
	if res != equipErrOk {
		if count == noSimilarCount {
			return res, nil, noSimilarCount
		}
		count -= noSimilarCount
	}
	var srcNotEmptyBag bool
	if srcItem != nil && srcItem.guid != 0 {
		srcNotEmptyBag = !s.isBagEmpty(ctx, int64(srcItem.guid))
	}
	q := &canStoreSearch{server: s.server, inv: s.loadStoreInventory(ctx, playerGUID), proto: proto, protoEntry: entry, src: srcItem, srcNotEmptyBag: srcNotEmptyBag, count: count}
	// done reports the count==0 tail C++ repeats after every search leg:
	// all placed, or placed except the similarity cap.
	done := func() (uint8, []itemPosCount, uint32, bool) {
		if q.count != 0 {
			return equipErrOk, nil, 0, false
		}
		if noSimilarCount == 0 {
			return equipErrOk, q.dest, 0, true
		}
		return equipErrCantCarryMoreOfThis, q.dest, q.count + noSimilarCount, true
	}
	// in specific slot
	if bag != canStoreNullBag && slot != canStoreNullSlot {
		if res := q.canStoreItemInSpecificSlot(bag, slot, swap); res != equipErrOk {
			return res, q.dest, q.count + noSimilarCount
		}
		if r, d, n, ok := done(); ok {
			return r, d, n
		}
	}
	// not specific slot or have space for partly store only in specific slot
	// in specific bag
	if bag != canStoreNullBag {
		// search stack in bag for merge to
		if proto.stackable != 1 {
			if bag == invSlotBag0 { // inventory
				if res := q.canStoreItemInInventorySlots(invSlotKeyringStart, currencyTokenSlotEnd, true, bag, slot); res != equipErrOk {
					return res, q.dest, q.count + noSimilarCount
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
				if res := q.canStoreItemInInventorySlots(invSlotItemStart, invSlotItemEnd, true, bag, slot); res != equipErrOk {
					return res, q.dest, q.count + noSimilarCount
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
			} else { // equipped bag
				// we need check 2 time (specialized/non_specialized), use NULL_BAG to prevent skipping bag
				res := q.canStoreItemInBag(bag, true, false, canStoreNullBag, slot)
				if res != equipErrOk {
					res = q.canStoreItemInBag(bag, true, true, canStoreNullBag, slot)
				}
				if res != equipErrOk {
					return res, q.dest, q.count + noSimilarCount
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
			}
		}
		// search free slot in bag for place to
		if bag == invSlotBag0 { // inventory
			// search free slot - keyring case
			if proto.bagFamily&bagFamilyMaskKeys != 0 {
				if res := q.canStoreItemInInventorySlots(invSlotKeyringStart, invSlotKeyringStart+(invSlotKeyringEnd-invSlotKeyringStart), false, bag, slot); res != equipErrOk {
					return res, q.dest, q.count + noSimilarCount
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
			} else if proto.isCurrencyToken {
				if res := q.canStoreItemInInventorySlots(currencyTokenSlotStart, currencyTokenSlotEnd, false, bag, slot); res != equipErrOk {
					return res, q.dest, q.count + noSimilarCount
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
			}
			if res := q.canStoreItemInInventorySlots(invSlotItemStart, invSlotItemEnd, false, bag, slot); res != equipErrOk {
				return res, q.dest, q.count + noSimilarCount
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		} else { // equipped bag
			res := q.canStoreItemInBag(bag, false, false, canStoreNullBag, slot)
			if res != equipErrOk {
				res = q.canStoreItemInBag(bag, false, true, canStoreNullBag, slot)
			}
			if res != equipErrOk {
				return res, q.dest, q.count + noSimilarCount
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		}
	}
	// not specific bag or have space for partly store only in specific bag
	// search stack for merge to
	if proto.stackable != 1 {
		if res := q.canStoreItemInInventorySlots(invSlotKeyringStart, currencyTokenSlotEnd, true, bag, slot); res != equipErrOk {
			return res, q.dest, q.count + noSimilarCount
		}
		if r, d, n, ok := done(); ok {
			return r, d, n
		}
		if res := q.canStoreItemInInventorySlots(invSlotItemStart, invSlotItemEnd, true, bag, slot); res != equipErrOk {
			return res, q.dest, q.count + noSimilarCount
		}
		if r, d, n, ok := done(); ok {
			return r, d, n
		}
		if proto.bagFamily != 0 {
			for i := invSlotBagStart; i < invSlotBagEnd; i++ {
				if res := q.canStoreItemInBag(i, true, false, bag, slot); res != equipErrOk {
					continue
				}
				if r, d, n, ok := done(); ok {
					return r, d, n
				}
			}
		}
		for i := invSlotBagStart; i < invSlotBagEnd; i++ {
			if res := q.canStoreItemInBag(i, true, true, bag, slot); res != equipErrOk {
				continue
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		}
	}
	// search free slot - special bag case
	if proto.bagFamily != 0 {
		if proto.bagFamily&bagFamilyMaskKeys != 0 {
			if res := q.canStoreItemInInventorySlots(invSlotKeyringStart, invSlotKeyringStart+(invSlotKeyringEnd-invSlotKeyringStart), false, bag, slot); res != equipErrOk {
				return res, q.dest, q.count + noSimilarCount
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		} else if proto.isCurrencyToken {
			if res := q.canStoreItemInInventorySlots(currencyTokenSlotStart, currencyTokenSlotEnd, false, bag, slot); res != equipErrOk {
				return res, q.dest, q.count + noSimilarCount
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		}
		for i := invSlotBagStart; i < invSlotBagEnd; i++ {
			if res := q.canStoreItemInBag(i, false, false, bag, slot); res != equipErrOk {
				continue
			}
			if r, d, n, ok := done(); ok {
				return r, d, n
			}
		}
	}
	if srcItem != nil && srcNotEmptyBag {
		return equipErrNonemptyBagOverOtherBag, q.dest, q.count + noSimilarCount
	}
	// search free slot
	if res := q.canStoreItemInInventorySlots(invSlotItemStart, invSlotItemEnd, false, bag, slot); res != equipErrOk {
		return res, q.dest, q.count + noSimilarCount
	}
	if r, d, n, ok := done(); ok {
		return r, d, n
	}
	for i := invSlotBagStart; i < invSlotBagEnd; i++ {
		if res := q.canStoreItemInBag(i, false, true, bag, slot); res != equipErrOk {
			continue
		}
		if r, d, n, ok := done(); ok {
			return r, d, n
		}
	}
	return equipErrInventoryFull, q.dest, q.count + noSimilarCount
}

// canStoreItemForItem mirrors the Item* overload of Player::CanStoreItem
// (Player.cpp:10470-10476).
func (s *session) canStoreItemForItem(ctx context.Context, playerGUID uint64, bag, slot uint8, srcItem *canStoreSrcItem, swap bool) (uint8, []itemPosCount, uint32) {
	if srcItem == nil {
		return equipErrItemNotFound, nil, 0
	}
	return s.canStoreItem(ctx, playerGUID, bag, slot, srcItem.entry, srcItem.count, srcItem, swap)
}
