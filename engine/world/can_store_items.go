package world

import (
	"context"
)

// Player::CanStoreItems (Player.cpp:11134-11443): the multi-item store
// check. It builds a mock-up of the player's inventory — counts and item
// pointers for the keyring (86..117), currency tokens (118..149), backpack
// (23..38) and equipped-bag contents — then places each incoming item into
// the mock in C++ order (merge keyring, currency, backpack, bags; special
// bag; free slot in backpack, then plain bags), so later items in the list
// do not double-book the same space. The mock is discarded on return; the
// call mutates nothing.
//
// Deltas: the merge test is the Go CanBeMergedPartlyWith model (same entry,
// free stack space) — the m_lootGenerated arm has no Go model for stored
// rows. The IsInTrade skip reads both the server mirror (accept-process
// snapshot) and the session's trade window, because C++ flags an item
// in-trade from the moment it is placed in the window, not only at accept.

// mockSlot is one mock-up slot: the occupying item (for the entry merge
// test) and its mock count.
type mockSlot struct {
	count uint32
	item  *storeInvItem
}

// storeItemsMock is the CanStoreItems mock-up inventory.
type storeItemsMock struct {
	keyringSlots  [32]mockSlot // slots 86..117
	currencySlots [32]mockSlot // slots 118..149
	invSlots      [16]mockSlot // backpack slots 23..38
	bags          [4]*storeBag // equipped bags, slots 19..22
	bagSlots      [4]map[uint8]*mockSlot
}

// loadStoreItemsMock builds the mock-up from the carried-inventory
// snapshot, skipping items flagged in-trade.
func (s *session) loadStoreItemsMock(ctx context.Context, playerGUID uint64) *storeItemsMock {
	inv := s.loadStoreInventory(ctx, playerGUID)
	m := &storeItemsMock{}
	inTrade := func(guid uint64) bool {
		if guid == 0 {
			return false
		}
		if s.server != nil && s.server.itemInTrade(guid) {
			return true
		}
		if s.trade != nil {
			for _, it := range s.trade.Items {
				if it.ItemGUID == guid {
					return true
				}
			}
		}
		return false
	}
	for slot := invSlotItemStart; slot < invSlotItemEnd; slot++ {
		if it := inv.bag0[slot]; it != nil && !inTrade(it.guid) {
			m.invSlots[slot-invSlotItemStart] = mockSlot{count: it.count, item: it}
		}
	}
	for slot := invSlotKeyringStart; slot < invSlotKeyringEnd; slot++ {
		if it := inv.bag0[slot]; it != nil && !inTrade(it.guid) {
			m.keyringSlots[slot-invSlotKeyringStart] = mockSlot{count: it.count, item: it}
		}
	}
	for slot := uint8(currencyTokenSlotStart); slot < currencyTokenSlotEnd; slot++ {
		if it := inv.bag0[slot]; it != nil && !inTrade(it.guid) {
			m.currencySlots[slot-currencyTokenSlotStart] = mockSlot{count: it.count, item: it}
		}
	}
	for i := invSlotBagStart; i < invSlotBagEnd; i++ {
		bag := inv.bags[i]
		if bag == nil {
			continue
		}
		m.bags[i-invSlotBagStart] = bag
		m.bagSlots[i-invSlotBagStart] = make(map[uint8]*mockSlot)
		for j, it := range bag.contents {
			if it != nil && !inTrade(it.guid) {
				m.bagSlots[i-invSlotBagStart][j] = &mockSlot{count: it.count, item: it}
			}
		}
	}
	return m
}

// mergeIntoSlot is one step of the C++ merge search: the slot merges when
// it holds the same entry with free stack space; the mock count grows by
// the remaining count and the overflow stays remaining. Reports the new
// remaining count and whether the whole stack placed.
func mergeIntoSlot(slot *mockSlot, proto storeItemTemplate, protoEntry uint32, remaining uint32) (uint32, bool) {
	if slot.item == nil || slot.item.entry != protoEntry || slot.count >= proto.maxStack {
		return remaining, false
	}
	slot.count += remaining
	if slot.count < proto.maxStack {
		return 0, true
	}
	remaining = slot.count - proto.maxStack
	return remaining, remaining == 0
}

// placeIntoSlot is the C++ free-slot placement: the whole remaining count
// goes into the empty slot (uncapped — C++ assigns remaining_count
// verbatim) and the slot now holds the incoming item for later merges.
func placeIntoSlot(slot *mockSlot, item *canStoreSrcItem, remaining uint32) bool {
	if slot.count != 0 {
		return false
	}
	slot.count = remaining
	slot.item = &storeInvItem{guid: item.guid, entry: item.entry, count: remaining}
	return true
}

// canStoreItems mirrors Player::CanStoreItems (Player.cpp:11134-11443),
// returning the result and the itemLimitCategory out-param (set only on
// the limit-category failure, via canTakeMoreSimilarItemsForItem).
// CanTakeMoreSimilarItems reads live inventory counts, not the mock, so
// two incoming items can each pass it while together exceeding MaxCount —
// that is C++ behavior, ported verbatim.
func (s *session) canStoreItems(ctx context.Context, playerGUID uint64, items []*canStoreSrcItem) (uint8, uint32) {
	mock := s.loadStoreItemsMock(ctx, playerGUID)
	// check free space for all items that we wish to add
	for _, item := range items {
		// no item
		if item == nil {
			continue
		}
		remaining := item.count
		proto, ok := s.loadStoreItemTemplate(ctx, item.entry)
		if !ok {
			return equipErrItemNotFound, 0
		}
		// item used
		if item.lootGenerated || (item.guid != 0 && s.server != nil && s.server.containerLootGenerated(item.guid)) {
			return equipErrAlreadyLooted, 0
		}
		// item it 'bind'
		if s.storeItemBindedNotWith(ctx, item, playerGUID) {
			return equipErrDontOwnThatItem, 0
		}
		// item is 'one item only'
		if res, cat := s.canTakeMoreSimilarItemsForItem(ctx, playerGUID, item); res != equipErrOk {
			return res, cat
		}
		// search stack for merge to
		if proto.stackable != 1 {
			found := false
			for t := 0; t < len(mock.keyringSlots) && !found; t++ {
				remaining, found = mergeIntoSlot(&mock.keyringSlots[t], proto, item.entry, remaining)
			}
			if found {
				continue
			}
			for t := 0; t < len(mock.currencySlots) && !found; t++ {
				remaining, found = mergeIntoSlot(&mock.currencySlots[t], proto, item.entry, remaining)
			}
			if found {
				continue
			}
			for t := 0; t < len(mock.invSlots) && !found; t++ {
				remaining, found = mergeIntoSlot(&mock.invSlots[t], proto, item.entry, remaining)
			}
			if found {
				continue
			}
			for t := 0; t < len(mock.bags) && !found; t++ {
				bag := mock.bags[t]
				if bag == nil {
					continue
				}
				if !itemCanGoIntoBag(bag.class, bag.subClass, proto.bagFamily) {
					continue
				}
				for j := uint32(0); j < bag.slots; j++ {
					if slot, ok := mock.bagSlots[t][uint8(j)]; ok {
						remaining, found = mergeIntoSlot(slot, proto, item.entry, remaining)
						if found {
							break
						}
					}
				}
			}
			if found {
				continue
			}
		}
		// special bag case
		if proto.bagFamily != 0 {
			found := false
			if proto.bagFamily&bagFamilyMaskKeys != 0 {
				for t := 0; t < len(mock.keyringSlots); t++ {
					if placeIntoSlot(&mock.keyringSlots[t], item, remaining) {
						found = true
						break
					}
				}
			}
			if found {
				continue
			}
			if proto.isCurrencyToken {
				for t := 0; t < len(mock.currencySlots); t++ {
					if placeIntoSlot(&mock.currencySlots[t], item, remaining) {
						found = true
						break
					}
				}
			}
			if found {
				continue
			}
			for t := 0; t < len(mock.bags) && !found; t++ {
				bag := mock.bags[t]
				if bag == nil {
					continue
				}
				// not plain container check
				if bag.class == itemClassContainer && bag.subClass == itemSubClassContainer {
					continue
				}
				if !itemCanGoIntoBag(bag.class, bag.subClass, proto.bagFamily) {
					continue
				}
				for j := uint32(0); j < bag.slots; j++ {
					slot, ok := mock.bagSlots[t][uint8(j)]
					if !ok {
						slot = &mockSlot{}
						mock.bagSlots[t][uint8(j)] = slot
					}
					if placeIntoSlot(slot, item, remaining) {
						found = true
						break
					}
				}
			}
			if found {
				continue
			}
		}
		// search free slot
		found := false
		for t := 0; t < len(mock.invSlots); t++ {
			if placeIntoSlot(&mock.invSlots[t], item, remaining) {
				found = true
				break
			}
		}
		if found {
			continue
		}
		// search free slot in bags
		for t := 0; t < len(mock.bags) && !found; t++ {
			bag := mock.bags[t]
			if bag == nil {
				continue
			}
			// special bag already checked
			if bag.class != itemClassContainer || bag.subClass != itemSubClassContainer {
				continue
			}
			for j := uint32(0); j < bag.slots; j++ {
				slot, ok := mock.bagSlots[t][uint8(j)]
				if !ok {
					slot = &mockSlot{}
					mock.bagSlots[t][uint8(j)] = slot
				}
				if placeIntoSlot(slot, item, remaining) {
					found = true
					break
				}
			}
		}
		// if no free slot found for all pieces of the item, then return an error
		if !found {
			return equipErrBagFull, 0
		}
	}
	return equipErrOk, 0
}
