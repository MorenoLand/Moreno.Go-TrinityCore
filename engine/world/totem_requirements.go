package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// checkSpellTotemRequirements mirrors the totem requirement gates in
// Spell::CheckCast (Spell.cpp:6823-6856), which run after the reagent check:
// spells may require specific totem items in inventory (Spell.dbc fields
// 50-51, Totem) and/or items whose item-template TotemCategory is compatible
// with a required category (Spell.dbc fields 222-223, RequiredTotemCategoryID).
// Returns 0 when the cast may proceed, otherwise the SPELL_FAILED_* reason.
func (s *session) checkSpellTotemRequirements(ctx context.Context, spell wotlk.Spell) uint8 {
	// check totem-item requirements (items presence in inventory)
	totems := 2
	for i := 0; i < 2; i++ {
		if spell.Totem[i] != 0 {
			if s.playerItemCount(ctx, spell.Totem[i]) > 0 {
				totems--
				continue
			}
		} else {
			totems--
		}
	}
	if totems != 0 {
		return spellFailedTotems
	}

	// Check items for TotemCategory (items presence in inventory)
	categories := 2
	for i := 0; i < 2; i++ {
		if spell.RequiredTotemCategory[i] != 0 {
			if s.playerHasItemTotemCategory(ctx, spell.RequiredTotemCategory[i]) {
				categories--
				continue
			}
		} else {
			categories--
		}
	}
	if categories != 0 {
		return spellFailedTotemCategory
	}
	return 0
}

// playerItemCount mirrors Player::HasItemCount (Inventory.cpp) for the
// presence check: total count of the item entry across the player's carried
// inventory, skipping items locked in the trade accept window (Item::IsInTrade,
// Player.cpp:10245) like hasSpellReagents does. Both call sites (the reagent
// missing-item report and the totem presence check) mirror HasItemCount arms
// with the default inBankAlso=false (Spell.cpp:6814, 6829), so bank rows
// never count: equipment/backpack slots 0..38, keyring/currency-token
// slots 86..149, and the contents of the equipped bags (slots 19..22).
func (s *session) playerItemCount(ctx context.Context, itemID uint32) int64 {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var inTrade map[uint64]bool
	if s.trade != nil {
		inTrade = s.trade.InTradeItems
	}
	// HasItemCount (Player.cpp:10239-10293) counts carried slots only.
	carried := `((ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`
	if len(inTrade) == 0 {
		var have int64
		_ = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count),0) FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ? AND `+carried, s.playerGUID, int64(itemID), invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd).Scan(&have)
		return have
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.item, ii.count FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ? AND `+carried, s.playerGUID, int64(itemID), invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var have int64
	for rows.Next() {
		var guid, count int64
		if rows.Scan(&guid, &count) != nil {
			continue
		}
		if inTrade[uint64(guid)] {
			continue
		}
		have += count
	}
	return have
}

// playerHasItemTotemCategory mirrors Player::HasItemTotemCategory
// (Player.cpp:10478): any usable inventory item whose item-template
// TotemCategory is compatible with the required category. C++ scans
// carried slots only (equipment/backpack 0..38, keyring/currency-token
// 86..149, equipped-bag contents) via GetUseableItemByPos, so bank rows
// never count and a relic in a disarmed weapon slot (mainhand/offhand/
// ranged, Unit::CanUseAttackType, Unit.cpp:2462-2475) does not count.
func (s *session) playerHasItemTotemCategory(ctx context.Context, categoryID uint32) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return false
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ii.itemEntry, ci.bag, ci.slot FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ((ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`, s.playerGUID, invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
	if err != nil {
		return false
	}
	type totemCandidate struct {
		entry     int64
		bag, slot int64
	}
	var entries []totemCandidate
	for rows.Next() {
		var entry, bag, slot int64
		if err := rows.Scan(&entry, &bag, &slot); err != nil {
			continue
		}
		entries = append(entries, totemCandidate{entry: entry, bag: bag, slot: slot})
	}
	rows.Close()
	for _, cand := range entries {
		// GetUseableItemByPos (Player.cpp:10045-10050) returns null for a
		// weapon slot whose attack type cannot be used.
		if cand.bag == 0 {
			switch cand.slot {
			case int64(equipSlotMainhand):
				if s.player.UnitFlags&unitFlagDisarmed != 0 {
					continue
				}
			case int64(equipSlotOffhand):
				if s.player.UnitFlags2&unitFlag2DisarmOffhand != 0 {
					continue
				}
			case int64(equipSlotRanged):
				if s.player.UnitFlags2&unitFlag2DisarmRanged != 0 {
					continue
				}
			}
		}
		entry := cand.entry
		data, err := s.loadItemQueryData(ctx, uint32(entry))
		if err != nil || data.TotemCategory == 0 {
			continue
		}
		if s.totemCategoryCompatibleWith(data.TotemCategory, categoryID) {
			return true
		}
	}
	return false
}

// totemCategoryCompatibleWith mirrors IsTotemCategoryCompatiableWith
// (DBCStores.cpp:756): same TotemCategoryType, and the item mask must cover
// every bit of the required mask.
func (s *session) totemCategoryCompatibleWith(itemCategoryID, requiredCategoryID uint32) bool {
	if requiredCategoryID == 0 {
		return true
	}
	if itemCategoryID == 0 {
		return false
	}
	itemCat, itemFound, itemErr := s.server.Data.TotemCategory(itemCategoryID)
	reqCat, reqFound, reqErr := s.server.Data.TotemCategory(requiredCategoryID)
	if itemErr != nil || reqErr != nil || !itemFound || !reqFound {
		return false
	}
	if itemCat.TotemCategoryType != reqCat.TotemCategoryType {
		return false
	}
	return (itemCat.TotemCategoryMask & reqCat.TotemCategoryMask) == reqCat.TotemCategoryMask
}
