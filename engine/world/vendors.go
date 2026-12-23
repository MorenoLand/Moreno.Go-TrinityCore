package world

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type vendorItemRecord struct {
	Slot          uint32
	ItemEntry     uint32
	DisplayInfoID uint32
	MaxCount      int32
	BuyPrice      uint32
	MaxDurability uint32
	BuyCount      uint32
	ExtendedCost  uint32
}

const itemFlag2DontIgnoreBuyPrice uint32 = 0x00000004

// BuyItemFromVendorSlot bag/slot arms (Player.cpp:21909-21910, ItemHandler.cpp:537-575):
// NULL_BAG/NULL_SLOT mark "no specific bag", MAX_BAG_SIZE bounds the bag slot.
const (
	vendorNullBag    uint8 = 0xFF
	vendorNullSlot   uint8 = 0xFF
	vendorMaxBagSize uint8 = 36
)

const (
	buyErrCantFindItem      = 0
	buyErrItemAlreadySold   = 1
	buyErrNotEnoughMoney    = 2
	buyErrCantCarryMore     = 8
	buyErrReputationRequire = 12
)

// SellResult (ItemDefines.h:132) for SMSG_SELL_ITEM error arms.
const (
	sellErrCantFindItem           = 1
	sellErrCantSellItem           = 2
	sellErrCantFindVendor         = 3
	sellErrCantSellToThisMerchant = 7
)

type vendorInventoryStack struct {
	GUID  int64
	Bag   int64
	Slot  int64
	Count uint64
}

type vendorStockKey struct {
	// Creature::m_vendorItemCounts is keyed by itemId ONLY (Creature.cpp:2893:
	// itr->itemId == vItem->item) — two npc_vendor rows selling the same item
	// entry share one restock counter, even across ExtendedCost variants. Slot
	// and ExtendedCost stay in the helper signatures for call-site convenience
	// but do not participate in the key.
	VendorGUID uint64
	Item       uint32
}

type vendorStockState struct {
	Current int32
	Updated time.Time
}

func (s *Server) currentVendorStock(vendor, item uint32, maxCount int32, increment time.Duration, buyCount uint32) int32 {
	return s.currentVendorStockForGUID(uint64(vendor), item, 0, 0, maxCount, increment, buyCount)
}

func (s *Server) currentVendorStockFor(vendor, item, slot, extendedCost uint32, maxCount int32, increment time.Duration, buyCount uint32) int32 {
	return s.currentVendorStockForGUID(uint64(vendor), item, slot, extendedCost, maxCount, increment, buyCount)
}

// currentVendorStockForGUID is Creature::GetVendorItemCurrentCount
// (Creature.cpp:2886-2918) over the per-vendor stock map. The -1 return
// for maxCount <= 0 is the Go unlimited sentinel (C++ returns 0 there and
// its list caller substitutes 0xFFFFFFFF, ItemHandler.cpp:674; buy
// callers gate on maxcount > 0 first). With no stock entry the count
// reads maxCount and NO entry is created — the restock clock only starts
// at the first purchase (VendorItemCount ctor, Creature.cpp:83-84). An
// elapsed restock that reaches maxCount erases the entry and reads
// maxCount, so a later row for the same item with a larger maxcount
// starts full again; a partial restock resets lastIncrementTime to now
// (ptime), not to the increment boundary. A count above this row's
// maxcount (shared counter, smaller-maxcount variant) stands until an
// elapsed restock erases it — C++ never clamps on read.
func (s *Server) currentVendorStockForGUID(vendorGUID uint64, item, slot, extendedCost uint32, maxCount int32, increment time.Duration, buyCount uint32) int32 {
	if maxCount <= 0 {
		return -1
	}
	if buyCount == 0 {
		buyCount = 1
	}
	s.vendorMu.Lock()
	defer s.vendorMu.Unlock()
	key := vendorStockKey{VendorGUID: vendorGUID, Item: item}
	stock := s.vendorStock[key]
	if stock == nil {
		return maxCount
	}
	now := time.Now()
	if vendorRestockElapsed(stock, increment, now) {
		if vendorRestockReachesMax(stock, maxCount, increment, buyCount, now) {
			delete(s.vendorStock, key)
			return maxCount
		}
		stock.Current += int32(vendorRestockSteps(stock, increment, now) * int64(buyCount))
		stock.Updated = now
	}
	return stock.Current
}

// vendorRestockElapsed is the Creature.cpp:2907/2936 gate:
// lastIncrementTime + incrtime <= ptime. A non-positive increment never
// elapses (C++ would divide by it; IsVendorItemValid drops maxcount > 0
// rows with incrtime 0 at load, ObjectMgr.cpp:9662).
func vendorRestockElapsed(stock *vendorStockState, increment time.Duration, now time.Time) bool {
	return increment > 0 && !stock.Updated.Add(increment).After(now)
}

// vendorRestockSteps is diff = (ptime - lastIncrementTime) / incrtime
// (Creature.cpp:2911/2940), whole elapsed increments.
func vendorRestockSteps(stock *vendorStockState, increment time.Duration, now time.Time) int64 {
	return int64(now.Sub(stock.Updated) / increment)
}

// vendorRestockReachesMax is count + diff * BuyCount >= maxcount
// (Creature.cpp:2912), in int64 so a long-idle counter cannot overflow.
func vendorRestockReachesMax(stock *vendorStockState, maxCount int32, increment time.Duration, buyCount uint32, now time.Time) bool {
	return int64(stock.Current)+vendorRestockSteps(stock, increment, now)*int64(buyCount) >= int64(maxCount)
}

func (s *Server) consumeVendorStock(vendor, item uint32, amount uint32, maxCount int32, increment time.Duration, buyCount uint32) (int32, bool) {
	return s.consumeVendorStockForGUID(uint64(vendor), item, 0, 0, amount, maxCount, increment, buyCount)
}

func (s *Server) consumeVendorStockFor(vendor, item, slot, extendedCost, amount uint32, maxCount int32, increment time.Duration, buyCount uint32) (int32, bool) {
	return s.consumeVendorStockForGUID(uint64(vendor), item, slot, extendedCost, amount, maxCount, increment, buyCount)
}

// consumeVendorStockForGUID is Creature::UpdateVendorItemCurrentCount
// (Creature.cpp:2920-2946): maxcount 0 returns 0 with no entry; a first
// purchase creates the entry at maxcount - used (floored at 0) with the
// restock clock at now; later purchases fold elapsed restock first
// (capped at maxcount, never erased on this arm), subtract floored at 0,
// and reset lastIncrementTime to now unconditionally. The feasibility
// refusal (Current < amount) has no C++ twin — BuyItemFromVendorSlot
// pre-checks GetVendorItemCurrentCount on the single world thread
// (Player.cpp:21985); Go sessions buy concurrently, so the gate keeps a
// drained counter from overselling instead of flooring through.
func (s *Server) consumeVendorStockForGUID(vendorGUID uint64, item, slot, extendedCost, amount uint32, maxCount int32, increment time.Duration, buyCount uint32) (int32, bool) {
	if maxCount <= 0 {
		return 0, true
	}
	if buyCount == 0 {
		buyCount = 1
	}
	s.vendorMu.Lock()
	defer s.vendorMu.Unlock()
	if s.vendorStock == nil {
		s.vendorStock = make(map[vendorStockKey]*vendorStockState)
	}
	key := vendorStockKey{VendorGUID: vendorGUID, Item: item}
	stock := s.vendorStock[key]
	now := time.Now()
	if stock == nil {
		current := maxCount - int32(amount)
		if current < 0 {
			current = 0
		}
		s.vendorStock[key] = &vendorStockState{Current: current, Updated: now}
		return current, true
	}
	if vendorRestockElapsed(stock, increment, now) {
		if vendorRestockReachesMax(stock, maxCount, increment, buyCount, now) {
			stock.Current = maxCount
		} else {
			stock.Current += int32(vendorRestockSteps(stock, increment, now) * int64(buyCount))
		}
	}
	if stock.Current < int32(amount) {
		return 0, false
	}
	stock.Current -= int32(amount)
	stock.Updated = now
	return stock.Current, true
}

func (s *session) handleListInventory(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	// ItemHandler.cpp:610-611: dead players get no vendor list.
	if s.isDeadOrGhost() {
		return true
	}
	reader := protocol.NewReader(payload)
	vendorGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	return s.sendVendorList(ctx, vendorGUID)
}

// expandedVendorRow is one npc_vendor row after reference expansion
// (ObjectMgr::LoadVendors / LoadReferenceVendor, ObjectMgr.cpp:9365-9402): a
// negative item id splices the referenced vendor's rows inline at that slot
// position, recursively, in slot order.
type expandedVendorRow struct {
	item, maxCount, incrTime, extCost int64
}

func (s *session) expandedVendorRows(ctx context.Context, vendorEntry uint32) []expandedVendorRow {
	if s.server == nil {
		return nil
	}
	return s.server.expandedVendorRows(ctx, vendorEntry)
}

func (s *Server) expandedVendorRows(ctx context.Context, vendorEntry uint32) []expandedVendorRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	// ObjectMgr::IsVendorItemValid (ObjectMgr.cpp:9617) drops rows at load
	// time: maxcount>0 requires incrtime>0, maxcount==0 requires incrtime==0,
	// a non-zero ExtendedCost must exist in the DBC, and duplicate
	// (item, ExtendedCost) pairs are ignored. Dropped rows never enter the
	// vendor vector, so they consume no client slot — enforcing the rules
	// here keeps the list and buy paths slot-identical to C++.
	extCostOK := make(map[int64]bool)
	checkExtCost := func(ec int64) bool {
		if ok, seen := extCostOK[ec]; seen {
			return ok
		}
		ok := false
		if s.Data != nil {
			_, found, err := s.Data.ItemExtendedCost(uint32(ec))
			ok = err == nil && found
		}
		extCostOK[ec] = ok
		return ok
	}
	seenPair := make(map[uint64]bool)
	validRow := func(r expandedVendorRow) bool {
		if r.item <= 0 || (r.maxCount > 0 && r.incrTime == 0) || (r.maxCount == 0 && r.incrTime > 0) {
			return false
		}
		if r.extCost != 0 && !checkExtCost(r.extCost) {
			return false
		}
		key := uint64(uint32(r.item))<<32 | uint64(uint32(r.extCost))
		if seenPair[key] {
			return false
		}
		seenPair[key] = true
		return true
	}
	visited := make(map[uint32]bool)
	var expand func(entry uint32) []expandedVendorRow
	expand = func(entry uint32) []expandedVendorRow {
		if visited[entry] {
			return nil
		}
		visited[entry] = true
		rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT item, maxcount, incrtime, ExtendedCost FROM npc_vendor WHERE entry = ? ORDER BY slot`, entry)
		if err != nil {
			return nil
		}
		var out []expandedVendorRow
		for rows.Next() {
			var r expandedVendorRow
			if err := rows.Scan(&r.item, &r.maxCount, &r.incrTime, &r.extCost); err != nil {
				continue
			}
			// LoadVendors/LoadReferenceVendor field widths
			// (ObjectMgr.cpp:9387-9389, 9437-9439): maxcount reads
			// GetUInt8, incrtime/ExtendedCost GetUInt32 — a DB
			// maxcount of 300 stocks 44, -1 stocks 255.
			r.maxCount = int64(uint8(r.maxCount))
			r.incrTime = int64(uint32(r.incrTime))
			r.extCost = int64(uint32(r.extCost))
			if r.item < 0 {
				out = append(out, expand(uint32(-r.item))...)
				continue
			}
			if !validRow(r) {
				continue
			}
			out = append(out, r)
		}
		_ = rows.Close()
		return out
	}
	rows := expand(vendorEntry)
	for _, r := range s.gameEventVendorRows(ctx, vendorEntry) {
		if validRow(r) {
			rows = append(rows, r)
		}
	}
	// VendorItemData::RemoveItem (Creature.cpp:92-102) removes rows from
	// the in-memory vector only; reference/event copies return on reload.
	// Go re-expands from DB per call, so removed pairs are suppressed here.
	s.vendorMu.Lock()
	defer s.vendorMu.Unlock()
	if len(s.vendorRemoved) == 0 {
		return rows
	}
	kept := rows[:0]
	for _, r := range rows {
		if !s.vendorRemoved[vendorRemovedKey{entry: vendorEntry, item: uint32(r.item), extCost: uint32(r.extCost)}] {
			kept = append(kept, r)
		}
	}
	return kept
}

type vendorRemovedKey struct {
	entry, item, extCost uint32
}

// removeVendorItemLive is ObjectMgr::RemoveVendorItem
// (ObjectMgr.cpp:9595-9615) over VendorItemData::RemoveItem
// (Creature.cpp:92-102): every expanded row for the item (any
// ExtendedCost, reference/event copies included) leaves the live list;
// the DB delete runs only when a live row was found, so an invalid
// base row C++ dropped at load persists. False when not in the list.
func (s *Server) removeVendorItemLive(ctx context.Context, entry, item uint32) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	found := false
	rows := s.expandedVendorRows(ctx, entry)
	s.vendorMu.Lock()
	for _, r := range rows {
		if uint32(r.item) == item {
			found = true
			if s.vendorRemoved == nil {
				s.vendorRemoved = make(map[vendorRemovedKey]bool)
			}
			s.vendorRemoved[vendorRemovedKey{entry: entry, item: item, extCost: uint32(r.extCost)}] = true
		}
	}
	s.vendorMu.Unlock()
	if !found {
		return false
	}
	_, _ = s.WorldStore.DB.ExecContext(ctx, "DELETE FROM npc_vendor WHERE entry = ? AND item = ?", entry, item)
	return true
}

// vendorItemCostPairPresent is VendorItemData::FindItemCostPair
// (Creature.cpp:104-110) over the live expanded list, the
// IsVendorItemValid duplicate gate (ObjectMgr.cpp:9680-9692).
func (s *Server) vendorItemCostPairPresent(ctx context.Context, entry, item, extCost uint32) bool {
	for _, r := range s.expandedVendorRows(ctx, entry) {
		if uint32(r.item) == item && uint32(r.extCost) == extCost {
			return true
		}
	}
	return false
}

// clearVendorItemRemoved un-suppresses one pair after a successful add:
// C++ appends the new row to the vector the removal shrank.
func (s *Server) clearVendorItemRemoved(entry, item, extCost uint32) {
	s.vendorMu.Lock()
	defer s.vendorMu.Unlock()
	delete(s.vendorRemoved, vendorRemovedKey{entry: entry, item: item, extCost: extCost})
}

// gameEventVendorRows loads the active events' vendor additions for one
// creature entry (GameEventMgr::UpdateEventNPCVendor,
// GameEventMgr.cpp:1255-1267; load GameEventMgr.cpp:828-879): the table
// is keyed by spawn guid, resolved to the entry through creature, and
// the rows append after the base npc_vendor list in event, guid, slot
// order. The (template | event) vendor-flag validity leg
// (ObjectMgr::IsVendorItemValid, ObjectMgr.cpp:9629) rides the gossip
// option gate, which already ORs the event npcflag into the live flags.
func (s *Server) gameEventVendorRows(ctx context.Context, vendorEntry uint32) []expandedVendorRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	active := s.activeEventList(ctx)
	if len(active) == 0 {
		return nil
	}
	placeholders := ""
	args := []any{vendorEntry}
	for _, entry := range active {
		if placeholders != "" {
			placeholders += ", "
		}
		placeholders += "?"
		args = append(args, entry)
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT gev.item, gev.maxcount, gev.incrtime, gev.ExtendedCost FROM game_event_npc_vendor gev JOIN creature c ON c.guid = gev.guid WHERE c.id = ? AND gev.eventEntry IN (`+placeholders+`) ORDER BY gev.eventEntry, gev.guid, gev.slot`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []expandedVendorRow
	for rows.Next() {
		var r expandedVendorRow
		if err := rows.Scan(&r.item, &r.maxCount, &r.incrTime, &r.extCost); err != nil {
			continue
		}
		// GameEventMgr load widths (GameEventMgr.cpp:849-852):
		// item/maxcount/incrtime/ExtendedCost all GetUInt32 — no
		// uint8 maxcount truncation on the event arm.
		r.item = int64(uint32(r.item))
		r.maxCount = int64(uint32(r.maxCount))
		r.incrTime = int64(uint32(r.incrTime))
		r.extCost = int64(uint32(r.extCost))
		out = append(out, r)
	}
	return out
}

// vendorTemplateInfo carries the item_template columns the vendor list and
// buy paths need, batch-loaded so reference-expanded rows don't cost a query
// per item.
type vendorTemplateInfo struct {
	display, buyPrice, maxDur, buyCount, flagsExtra, allowableClass, bonding, reqRepFaction, reqRepRank int64
}

func vendorRowItemEntries(rows []expandedVendorRow) []int64 {
	items := make([]int64, 0, len(rows))
	for _, r := range rows {
		items = append(items, r.item)
	}
	return items
}

func (s *session) vendorTemplateMap(ctx context.Context, items []int64) map[int64]vendorTemplateInfo {
	out := make(map[int64]vendorTemplateInfo)
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || len(items) == 0 {
		return out
	}
	uniq := make([]int64, 0, len(items))
	seen := make(map[int64]bool)
	for _, it := range items {
		if it <= 0 || seen[it] {
			continue
		}
		seen[it] = true
		uniq = append(uniq, it)
	}
	for start := 0; start < len(uniq); start += 200 {
		end := start + 200
		if end > len(uniq) {
			end = len(uniq)
		}
		placeholders := strings.Repeat("?,", end-start)
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]interface{}, 0, end-start)
		for _, it := range uniq[start:end] {
			args = append(args, it)
		}
		rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT entry, COALESCE(displayid, 0), COALESCE(BuyPrice, 0), COALESCE(MaxDurability, 0), COALESCE(BuyCount, 1), COALESCE(FlagsExtra, 0), COALESCE(AllowableClass, -1), COALESCE(Bonding, 0), COALESCE(RequiredReputationFaction, 0), COALESCE(RequiredReputationRank, 0) FROM item_template WHERE entry IN (`+placeholders+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var entry int64
			var t vendorTemplateInfo
			if err := rows.Scan(&entry, &t.display, &t.buyPrice, &t.maxDur, &t.buyCount, &t.flagsExtra, &t.allowableClass, &t.bonding, &t.reqRepFaction, &t.reqRepRank); err == nil && entry > 0 {
				out[entry] = t
			}
		}
		_ = rows.Close()
	}
	return out
}

func (s *session) sendVendorList(ctx context.Context, vendorGUID uint64) bool {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	if !s.canInteractWithNPC(ctx, vendorGUID, uint64(unitNPCFlagVendor)) {
		// ItemHandler.cpp:612-618 — interact failure answers
		// SMSG_SELL_ITEM with SELL_ERR_CANT_FIND_VENDOR (null guids).
		s.sendSellError(0, 0, sellErrCantFindVendor)
		return true
	}
	// ItemHandler.cpp:622-623 (SendListInventory) — listing a vendor's stock strips a faked death.
	s.removeFakeDeath()
	// ItemHandler.cpp:626-627 (SendListInventory) — the vendor stops
	// moving for CONFIG_CREATURE_STOP_FOR_PLAYER (3 min) and re-bases its
	// home at the current spot, on every list — not just the gossip-hello
	// pause (NPCHandler.cpp:168-169), which a direct CMSG_LIST_INVENTORY
	// never takes and which expires 3 min after hello.
	s.pauseCreatureMotionForHello(vendorGUID)
	creatureEntry := uint32((vendorGUID >> 24) & 0xFFFFFF)
	// ObjectMgr::LoadVendors (ObjectMgr.cpp:9404): rows load in slot order with
	// reference rows (negative item) expanded inline; rows without an item
	// template are dropped at load (IsVendorItemValid) and never consume a
	// client slot — the skipped-by-filter rows below DO consume one, matching
	// the C++ vector index (SendListInventory sends slot+1 for every vector
	// element, ItemHandler.cpp:680).
	rowsData := s.expandedVendorRows(ctx, creatureEntry)
	templates := s.vendorTemplateMap(ctx, vendorRowItemEntries(rowsData))
	var items []vendorItemRecord
	var itemSlot uint32 = 1
	isGM := s.player != nil && (s.player.PlayerFlags&playerFlagGM != 0 || s.player.ExtraFlags&playerExtraGMOn != 0)
	for _, row := range rowsData {
		tmpl, ok := templates[row.item]
		if !ok {
			continue
		}
		slot := itemSlot
		itemSlot++
		item, maxCount, incrTime, extCost := row.item, row.maxCount, row.incrTime, row.extCost
		display, buyPrice, maxDur, buyCount, flagsExtra := tmpl.display, tmpl.buyPrice, tmpl.maxDur, tmpl.buyCount, tmpl.flagsExtra
		allowableClass, bonding := tmpl.allowableClass, tmpl.bonding
		// VendorItem::IsGoldRequired (Creature.cpp:89): an ExtendedCost row
		// costs no gold unless the template sets
		// ITEM_FLAG2_DONT_IGNORE_BUY_PRICE. Row validity itself (bad
		// ExtendedCost, maxcount/incrtime rules, duplicate pairs) is enforced
		// at load in expandedVendorRows per ObjectMgr::IsVendorItemValid.
		if extCost != 0 && flagsExtra&int64(itemFlag2DontIgnoreBuyPrice) == 0 {
			buyPrice = 0
		}
		// ItemHandler.cpp:652-666 (SendListInventory): hide bind-on-pickup
		// items unusable by the player's class and wrong-faction items from
		// non-GMs — the buy path re-checks the same gates.
		if !s.vendorItemListable(uint32(allowableClass), uint32(bonding), uint32(flagsExtra)) {
			continue
		}
		if buyCount <= 0 {
			buyCount = 1
		}
		// ItemHandler.cpp:670-674 — the sold-out check runs before the
		// conditions check, so GetVendorItemCurrentCount observes (and
		// advances the restock clock of) even condition-gated rows; non-GMs
		// never see sold-out rows.
		inStock := s.server.currentVendorStockForGUID(vendorGUID, uint32(item), slot, uint32(extCost), int32(maxCount), time.Duration(incrTime)*time.Second, uint32(buyCount))
		if inStock == 0 && !isGM {
			continue
		}
		if meets, err := s.meetVendorItemConditions(ctx, creatureEntry, uint32(item), vendorGUID); err != nil || !meets {
			continue
		}
		if buyPrice > 0 {
			// SendListInventory (ItemHandler.cpp): int32 price = item->IsGoldRequired(itemTemplate)
			//   ? uint32(floor(itemTemplate->BuyPrice * discountMod)) : 0 — discount floored on the
			//   unit price in the list, unlike the buy path which floors it on the total.
			buyPrice = int64(math.Floor(float64(float32(buyPrice) * s.vendorReputationPriceDiscount(ctx, creatureEntry))))
		}
		items = append(items, vendorItemRecord{
			Slot:          slot,
			ItemEntry:     uint32(item),
			DisplayInfoID: uint32(display),
			MaxCount:      inStock,
			BuyPrice:      uint32(buyPrice),
			MaxDurability: uint32(maxDur),
			BuyCount:      uint32(buyCount),
			ExtendedCost:  uint32(extCost),
		})
		// ItemHandler.cpp:695: MAX_VENDOR_ITEMS (150) caps the listed count.
		if len(items) >= 150 {
			break
		}
	}
	packet := protocol.NewBuffer(8 + 2 + len(items)*32)
	packet.WriteU64(vendorGUID)
	packet.WriteU8(uint8(len(items)))
	for _, it := range items {
		packet.WriteU32(it.Slot)
		packet.WriteU32(it.ItemEntry)
		packet.WriteU32(it.DisplayInfoID)
		packet.WriteU32(vendorPacketStock(it.MaxCount))
		packet.WriteU32(it.BuyPrice)
		packet.WriteU32(it.MaxDurability)
		packet.WriteU32(it.BuyCount)
		packet.WriteU32(it.ExtendedCost)
	}
	if len(items) == 0 {
		// C++ SendListInventory (ItemHandler.cpp:633-640, 695-699) appends a uint8 error
		// code ("Vendor has no inventory") after a zero count
		packet.WriteU8(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_LIST_INVENTORY), packet.Bytes(), true)
	s.debug("vendor list sent", "account", s.accountName, "vendor", vendorGUID, "items", len(items))
	return true
}

func vendorStockValue(maxCount int64) int32 {
	if maxCount <= 0 {
		return -1
	}
	if maxCount > int64(^uint32(0)>>1) {
		return int32(^uint32(0) >> 1)
	}
	return int32(maxCount)
}

func vendorPacketStock(current int32) uint32 {
	if current < 0 {
		return ^uint32(0)
	}
	if current == 0 {
		return 0
	}
	return uint32(current)
}

func (s *session) handleBuyItem(ctx context.Context, payload []byte) bool {
	// CMSG_BUY_ITEM (ItemHandler.cpp:579-590): vendorguid(8) + item(4) +
	// slot(4) + count(4) + unk1(1) = 21 bytes on the wire. A short packet is
	// a malformed/cheat read — C++ streams past the count into garbage, so
	// the safe server arm is silence, like the 0-slot cheat arm below.
	if !s.playerLoaded || s.player == nil || len(payload) < 21 {
		return true
	}
	reader := protocol.NewReader(payload)
	vendorGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	itemEntry, err := reader.ReadU32()
	if err != nil {
		return true
	}
	slot, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// ItemHandler.cpp:585-589 — a 0 slot is a cheating attempt answered with
	// silence, ahead of the interact check inside BuyItemFromVendorSlot.
	if slot == 0 {
		return true
	}
	count, err := reader.ReadU32()
	// Player.cpp:21904-21906: the wire uint32 count truncates to the uint8
	// parameter at the BuyItemFromVendorSlot call boundary; the <1 cheat
	// normalization runs on the truncated value.
	count &= 0xFF
	if err != nil || count == 0 {
		count = 1
	}
	return s.processBuyItem(ctx, vendorGUID, itemEntry, slot, count, vendorNullBag, vendorNullSlot)
}

func (s *session) handleBuyItemInSlot(ctx context.Context, payload []byte) bool {
	// CMSG_BUY_ITEM_IN_SLOT (ItemHandler.cpp:537-575): vendorguid, item, vendorslot,
	// bagguid, bagslot, count — count is uint32 (uint32 item, slot, count; uint8
	// bagslot;), a full 29-byte packet. The client slot stays 1-based here —
	// processBuyItem applies the OFFSET slot-1 lookup, matching the plain-buy path.
	if !s.playerLoaded || s.player == nil || len(payload) < 29 {
		return true
	}
	reader := protocol.NewReader(payload)
	vendorGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	itemEntry, err := reader.ReadU32()
	if err != nil {
		return true
	}
	slot, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// ItemHandler.cpp:546-549 — the 0-slot cheat arm runs before bag
	// resolution and the interact check, matching the plain-buy path.
	if slot == 0 {
		return true
	}
	bagGUID, err := reader.ReadU64()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}
	bagSlot, err := reader.ReadU8()
	if err != nil {
		return true
	}
	count, err := reader.ReadU32()
	// Player.cpp:21904-21906: truncation to uint8 at the call boundary,
	// then the <1 cheat normalization — same as the plain-buy path.
	count &= 0xFF
	if err != nil || count == 0 {
		count = 1
	}
	// Player.cpp:21909-21910: a bag slot beyond MAX_BAG_SIZE (and not NULL_SLOT)
	// is a cheating attempt — no reply.
	if bagSlot > vendorMaxBagSize && bagSlot != vendorNullSlot {
		return true
	}
	// ItemHandler.cpp:568-570: an unresolvable bag guid is a cheating attempt — no reply.
	bag, ok := s.vendorBuyBagSlot(ctx, bagGUID)
	if !ok {
		return true
	}
	return s.processBuyItem(ctx, vendorGUID, itemEntry, slot, count, bag, bagSlot)
}

// vendorBuyBagSlot resolves a CMSG_BUY_ITEM_IN_SLOT bag guid to the bag's equip slot
// (19-22) or 0 for the backpack (ItemHandler.cpp:552-567).
func (s *session) vendorBuyBagSlot(ctx context.Context, bagGUID uint64) (uint8, bool) {
	if bagGUID == s.playerGUID {
		return 0, true
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return vendorNullBag, false
	}
	var slot int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ? AND item = ?", s.playerGUID, invSlotBagStart, invSlotBagEnd, bagGUID).Scan(&slot); err != nil {
		return vendorNullBag, false
	}
	return uint8(slot), true
}

func (s *session) processBuyItem(ctx context.Context, vendorGUID uint64, itemEntry, slot, count uint32, bag, bagSlot uint8) bool {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	// Player.cpp:21912-21913: dead players cannot buy — no reply.
	if s.isDeadOrGhost() {
		return true
	}
	// Player.cpp:21914-21919: a client item id with no template answers
	// BUY_ERR_CANT_FIND_ITEM with a null creature guid, ahead of the
	// interact check.
	if _, ok := s.server.getItemStoreTemplateInfo(ctx, itemEntry); !ok {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(0, itemEntry, buyErrCantFindItem), true)
		return true
	}
	// Player.cpp:21922-21943: the AllowableClass/Bonding gate and the
	// Flags2 faction gate run BEFORE the interact check — a class-locked
	// item answers BUY_ERR_CANT_FIND_ITEM with a null guid here, not a
	// money or stock error from the later arms.
	if early, ok := s.vendorTemplateMap(ctx, []int64{int64(itemEntry)})[int64(itemEntry)]; ok {
		if accessResult, allowed := s.vendorItemAccess(uint32(early.allowableClass), uint32(early.bonding), uint32(early.flagsExtra)); !allowed {
			if accessResult >= 0 {
				_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(0, itemEntry, uint8(accessResult)), true)
			}
			return true
		}
	}
	if !s.canInteractWithNPC(ctx, uint64(vendorGUID), uint64(unitNPCFlagVendor)) {
		// Player.cpp:21945-21952: the interact-fail arm passes nullptr —
		// SMSG_BUY_FAILED carries guid 0, not the vendor's.
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(0, itemEntry, 5), true)
		return true
	}
	vendorEntry := uint32((vendorGUID >> 24) & 0xFFFFFF)
	if meets, err := s.meetVendorItemConditions(ctx, vendorEntry, itemEntry, vendorGUID); err != nil || !meets {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrCantFindItem), true)
		return true
	}
	// Player.cpp:21965-21976: the client slot (1-based) indexes the vendor's
	// loaded item vector — reference-expanded, template-validated rows only,
	// exactly the sequence sendVendorList numbers.
	rowsData := s.expandedVendorRows(ctx, vendorEntry)
	templates := s.vendorTemplateMap(ctx, vendorRowItemEntries(rowsData))
	validRows := make([]expandedVendorRow, 0, len(rowsData))
	for _, r := range rowsData {
		if _, ok := templates[r.item]; ok {
			validRows = append(validRows, r)
		}
	}
	// ItemHandler.cpp:585-589 / 546-549 — the client slot is 1-based
	// ("numbered from 1 at client"); the 0-slot cheating arm already ran
	// silently in the opcode handlers, so the slot-1 vector lookup here is
	// safe and matches BuyItemFromVendorSlot's 0-based vendorslot.
	if int(slot) > len(validRows) {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrCantFindItem), true)
		return true
	}
	row := validRows[slot-1]
	tmpl := templates[row.item]
	if uint32(row.item) != itemEntry {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrCantFindItem), true)
		return true
	}
	maxCount, incrTime, extCost := row.maxCount, row.incrTime, row.extCost
	buyPrice, buyCount, flagsExtra := tmpl.buyPrice, tmpl.buyCount, tmpl.flagsExtra
	requiredReputationFaction, requiredReputationRank := tmpl.reqRepFaction, tmpl.reqRepRank
	if buyCount <= 0 {
		buyCount = 1
	}
	goldRequired := extCost == 0 || flagsExtra&int64(itemFlag2DontIgnoreBuyPrice) != 0
	amount := uint64(count) * uint64(buyCount)
	if amount > uint64(^uint32(0)) {
		return true
	}
	// Player.cpp:21983-21995: the stock pre-check is feasibility only — the
	// counter itself moves after the item exists (Player.cpp:21873-21877),
	// so a failed buy never touches the count or the restock clock.
	if maxCount > 0 {
		current := s.server.currentVendorStockForGUID(vendorGUID, itemEntry, slot, uint32(extCost), int32(maxCount), time.Duration(incrTime)*time.Second, uint32(buyCount))
		if current < int32(amount) {
			_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrItemAlreadySold), true)
			return true
		}
	}
	// Player.cpp:22012-22016: the reputation gate runs after the stock check —
	// BUY_ERR_ITEM_ALREADY_SOLD fires before BUY_ERR_REPUTATION_REQUIRE.
	if requiredReputationFaction != 0 && s.vendorReputationRank(ctx, uint32(requiredReputationFaction)) < uint32(requiredReputationRank) {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrReputationRequire), true)
		return true
	}
	extendedCost, extendedCostResult, ok := s.vendorExtendedCost(ctx, uint32(extCost), count)
	if !ok {
		if extendedCostResult != equipErrOk {
			s.sendEquipError(extendedCostResult, 0)
		} else {
			// Player.cpp:22003-22007: a wrong ExtendedCost id only logs
			// (TC_LOG_ERROR) and returns false — no error packet reaches the client.
			s.debug("vendor item has wrong ExtendedCost id", "account", s.accountName, "item", itemEntry, "extendedCost", extCost)
		}
		return true
	}
	// Player.cpp:22041-22049: the money-cap clamp runs here, inside the
	// price block AFTER the stock, reputation and extended-cost gates —
	// those gates read the unclamped count, so a 255-count buy of a
	// limited-stock item still answers ITEM_ALREADY_SOLD instead of
	// silently shrinking to the clamped count. A count whose BuyPrice
	// product would pass MAX_MONEY_AMOUNT is clamped (cheat log) and
	// the reduced buy completes — never a silent abort.
	if goldRequired && buyPrice > 0 {
		if moneyCap := maxMoneyAmount / uint32(buyPrice); count > moneyCap {
			s.debug("vendor buy count clamped to MAX_MONEY_AMOUNT", "account", s.accountName, "item", itemEntry, "count", count)
			if moneyCap == 0 {
				return true
			}
			count = uint32(uint8(moneyCap))
		}
	}
	amount = uint64(count) * uint64(buyCount)
	// Player.cpp:22063-22085: price = pProto->BuyPrice * count; then
	// price = uint32(floor(price * GetReputationPriceDiscount(creature))) — the discount is floored
	// on the TOTAL, not the unit price, so multi-count buys can differ by whole coppers from the
	// floored-unit form. IsGoldRequired gates the whole block.
	var totalCost uint32
	if goldRequired && buyPrice > 0 {
		if uint64(buyPrice) > uint64(^uint32(0))/uint64(count) {
			return true
		}
		totalCost = uint32(math.Floor(float64(float32(uint32(buyPrice)*count) * s.vendorReputationPriceDiscount(ctx, vendorEntry))))
	}
	if s.player.Money < totalCost {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, itemEntry, buyErrNotEnoughMoney), true)
		return true
	}
	// Player.cpp:22063-22081: the destination arms — no position (or an
	// inventory position) stores, an equipment position equips, anything
	// else answers EQUIP_ERR_ITEM_DOESNT_GO_TO_SLOT. Placement of the
	// stored item into the requested bag/slot stays unmodeled (it
	// auto-stores); only the arm selection is bridged.
	store := true
	var equipSlot uint8
	switch {
	case bag == vendorNullBag && bagSlot == vendorNullSlot, isVendorInventoryPos(bag, bagSlot):
		store = true
	case isVendorEquipmentPos(bag, bagSlot):
		// Player.cpp:22069-22073: buying into an equipment slot requires a
		// single item.
		if uint64(buyCount)*uint64(count) != 1 {
			s.sendEquipError(equipErrItemCantBeEquipped, 0)
			return true
		}
		store = false
		equipSlot = bagSlot
	default:
		s.sendEquipError(equipErrItemDoesntGoToSlot, 0)
		return true
	}
	// Player::_StoreOrEquipNewItem (Player.cpp:21842-21849): the
	// CanStoreNewItem/CanEquipNewItem feasibility check runs BEFORE any
	// payment — a full inventory answers the equip error with no charge.
	if store {
		if errCode := s.canStoreVendorItem(ctx, itemEntry, uint32(amount)); errCode != equipErrOk {
			s.sendEquipError(errCode, 0)
			return true
		}
	} else if errCode := s.canEquipVendorItem(ctx, itemEntry, equipSlot); errCode != equipErrOk {
		// Player::SendEquipError (Player.cpp:13601-13608): the
		// EQUIP_ERR_CANT_EQUIP_LEVEL_I arm appends the template's
		// RequiredLevel as a trailing uint32.
		if errCode == equipErrCantEquipLevelI {
			s.sendEquipErrorWithRequiredLevel(ctx, itemEntry)
		} else {
			s.sendEquipError(errCode, 0)
		}
		return true
	}
	// Player.cpp:21853-21871: payment runs BEFORE the item is created — a
	// store failure keeps the payment; there is no rollback arm.
	s.modifyPlayerMoney(ctx, -int32(totalCost))
	s.questMoneyChanged(ctx)
	if extendedCost.ID != 0 {
		s.player.TotalHonorPoints -= extendedCost.HonorPoints * count
		s.player.ArenaPoints -= extendedCost.ArenaPoints * count
	}
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ?, arenaPoints = ?, totalHonorPoints = ? WHERE guid = ?", s.player.Money, s.player.ArenaPoints, s.player.TotalHonorPoints, s.playerGUID)
	}
	if extendedCost.ID != 0 {
		if err := s.destroyVendorExtendedCostItems(ctx, extendedCost, count); err != nil {
			// C++ destroys the turnins with no error arm and no rollback —
			// the payment above is kept and the client gets no packet.
			s.debug("vendor extended-cost destroy failed after payment", "account", s.accountName, "item", itemEntry, "err", err)
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			return true
		}
	}
	var itemGUID uint64
	var clientBag uint8
	var pushSlot uint32
	var inventoryCount uint32
	var pushStacked bool
	if store {
		res, err := s.storeOrStackItem(ctx, s.playerGUID, itemEntry, uint32(amount))
		if err != nil || res == nil {
			// Player.cpp:21869-21877: the item is created after payment; a
			// null item skips the stock decrement and both packets while
			// _StoreOrEquipNewItem still returns true — payment kept.
			s.debug("vendor item store failed after payment", "account", s.accountName, "item", itemEntry, "err", err)
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			return true
		}
		itemGUID, clientBag, inventoryCount, pushStacked = res.ItemGUID, res.ClientBag, res.InventoryCount, res.IsStack
		pushSlot = pushResultSlot(res)
	} else {
		guid, ok := s.equipVendorItem(ctx, itemEntry, equipSlot)
		if !ok {
			s.debug("vendor item equip failed after payment", "account", s.accountName, "item", itemEntry, "slot", equipSlot)
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			return true
		}
		itemGUID, clientBag, pushSlot, inventoryCount = guid, vendorNullBag, uint32(equipSlot), 1
	}
	// Player.cpp:21873-21877: UpdateVendorItemCurrentCount runs only inside
	// if (it) — after the item exists.
	remainingStock := int32(-1)
	if maxCount > 0 {
		remainingStock, _ = s.server.consumeVendorStockForGUID(vendorGUID, itemEntry, slot, uint32(extCost), uint32(amount), int32(maxCount), time.Duration(incrTime)*time.Second, uint32(buyCount))
	}
	if !store {
		// Player.cpp:21887: the equip arm runs AutoUnequipOffhandIfNeed.
		s.autoUnequipOffhandIfNeeded(ctx)
	}
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		// Player.cpp:21888-21896 — the refundable arm has no amount gate: any
		// ExtendedCost + ITEM_FLAG_ITEM_PURCHASE_RECORD + maxstack-1 buy flags the
		// created item refundable (the template/stackable gates live inside
		// recordVendorRefund).
		if extendedCost.ID != 0 {
			s.recordVendorRefund(ctx, cdb, itemGUID, itemEntry, totalCost, uint32(extCost))
		}
	}
	newCount := vendorPacketStock(remainingStock)
	_ = s.write(uint16(protocol.OpcodeSMSG_BUY_ITEM), buildBuySucceeded(vendorGUID, slot, newCount, count), true)
	// Player::_StoreOrEquipNewItem (Player.cpp:21885-21892): every vendor
	// purchase answers SMSG_ITEM_PUSH_RESULT via SendNewItem(it,
	// BuyCount*count, received=true, created=false, broadcast=false) —
	// sendChatMessage defaults true (Player.h:1155), so the header is
	// (1,0,1); the slot is 0xFFFFFFFF when the items stacked onto an
	// existing pile (item->GetCount() != count arm), matching the loot
	// path's slotForPush convention.
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, clientBag, pushSlot, itemEntry, uint32(amount), inventoryCount, pushStacked, true, false, true), true)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("item bought from vendor", "account", s.accountName, "item", itemEntry, "count", count, "cost", totalCost, "extended_cost", extCost, "equip", !store)
	return true
}

// isVendorInventoryPos mirrors Player::IsInventoryPos (Player.cpp:10141)
// for the buy-destination arms: (NULL_BAG, NULL_SLOT), backpack slots
// 23..38, bag contents 19..22, keyring/currency 86..149. Go's
// vendorBuyBagSlot maps the player GUID to bag 0 where C++ uses
// INVENTORY_SLOT_BAG_0 (255), so the 255-bag arms shift to bag 0. The
// keyring arm runs to CURRENCYTOKEN_SLOT_END (150, Player.h:599), not
// KEYRING_SLOT_END (118) — currency-token slots 118..149 are inventory
// positions in C++ too.
func isVendorInventoryPos(bag, bagSlot uint8) bool {
	if bag == vendorNullBag && bagSlot == vendorNullSlot {
		return true
	}
	if bag == 0 && (bagSlot == vendorNullSlot || (bagSlot >= invSlotItemStart && bagSlot < invSlotItemEnd)) {
		return true
	}
	if bag >= invSlotBagStart && bag < invSlotBagEnd {
		return true
	}
	if bag == 0 && bagSlot >= invSlotKeyringStart && bagSlot < currencyTokenSlotEnd {
		return true
	}
	return false
}

// isVendorEquipmentPos mirrors Player::IsEquipmentPos (Player.cpp:10154)
// for the buy-destination arms: (bag 255, slot < 19) and the bag slots
// (255, 19..22). Go bag 0 is the player-GUID resolution of C++ bag 255.
func isVendorEquipmentPos(bag, bagSlot uint8) bool {
	return bag == 0 && bagSlot < invSlotBagEnd
}

// canStoreVendorItem mirrors the feasibility half of
// Player::CanStoreNewItem as _StoreOrEquipNewItem uses it
// (Player.cpp:21843-21849): partial-pile merge space first, then free
// slots for the new stacks — a pure check that mutates nothing.
func (s *session) canStoreVendorItem(ctx context.Context, itemEntry, amount uint32) uint8 {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return equipErrInventoryFull
	}
	maxStack := uint32(1)
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var stackable int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1) FROM item_template WHERE entry = ?", itemEntry).Scan(&stackable); err == nil && stackable > 1 {
			maxStack = uint32(stackable)
		}
	}
	remaining := amount
	if _, _, _, _, pileCount, pileMax, ok := s.findStackableInventorySlot(ctx, s.playerGUID, itemEntry); ok && pileCount < pileMax {
		if space := pileMax - pileCount; space >= remaining {
			return equipErrOk
		} else {
			remaining -= space
		}
	}
	var newStacks uint32
	for r := remaining; r > 0; {
		take := maxStack
		if take > r {
			take = r
		}
		newStacks++
		r -= take
	}
	if uint32(len(s.collectFreeInventorySlotsForItem(ctx, s.playerGUID, newStacks, itemEntry))) < newStacks {
		return equipErrInventoryFull
	}
	return equipErrOk
}

// canEquipVendorItem mirrors the feasibility half of
// Player::CanEquipNewItem(slot, dest, item, swap=false) as
// _StoreOrEquipNewItem uses it (Player.cpp:21843-21849), in C++ arm order
// (Player.cpp:11445-11515): the CanTakeMoreSimilarItems max-count term
// (11470-11472, 10404-10429), FindEquipSlot (11492), the CanUseItem chain
// (11502-11504: the level gate at 11867-11868, then the itemCanUse arms via
// canUseItemResult), the swap=false occupied slot (11506-11508), and
// CanEquipUniqueItem (11529-11547).
//
// Not modeled: the not_loading in-game arms (stunned/combat/weapon-change/
// non-melee-cast — the full port canEquipItem models them; charmed still
// has no Go player model); the CanUseItem dead arm (unreachable — the
// buy-path interact gate requires a living player); the socketed-gem arm of
// CanEquipUniqueItem (a fresh vendor item has no enchantments); the quiver
// class arm and the offhand arms (the full port canEquipItem applies them).
// The ScalingStatDistribution MaxLevel arm and the ItemLimitCategory
// sub-terms are modeled since strip 138 (ScalingStatDistributionMaxLevel,
// tradeItemLimitCategory + hasItem/GemWithLimitCategoryEquipped) but this
// vendor path still omits them — the full port canEquipItem is the
// reference; rewiring the live buy path to it is follow-up, not this tick.
func (s *session) canEquipVendorItem(ctx context.Context, itemEntry uint32, equipSlot uint8) uint8 {
	return s.canEquipItemEntry(ctx, itemEntry, equipSlot, 0)
}

// canEquipItemEntry is the shared feasibility core behind canEquipVendorItem
// and the Eluna CanEquipItem item arm: excludeGUID names an already-owned
// item being tested for its own slot, which the max-count, occupied-slot
// and unique-equipped legs must skip (C++ skips pItem in each); 0 disables
// the exclusion for the fresh-item arms. GUIDs are compared in both stored
// forms, raw and with the 0x4000 high bits set.
func (s *session) canEquipItemEntry(ctx context.Context, itemEntry uint32, equipSlot uint8, excludeGUID uint64) uint8 {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return equipErrItemCantBeEquipped
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	var invType, maxCount, flags int64
	var itemClass, itemSubClass, itemTplFlags2 int64
	var allowableClass, allowableRace int64
	var reqLevel, reqSkill, reqSkillRank, reqSpell, holidayID, quality, reqRepFaction, reqRepRank int64
	var itemSpellIDs [5]int64
	if err := wdb.QueryRowContext(ctx, `SELECT COALESCE(InventoryType, 0), COALESCE(MaxCount, 0), COALESCE(Flags, 0), Class, SubClass, Flags2, AllowableClass, AllowableRace, RequiredLevel, RequiredSkill, RequiredSkillRank, RequiredSpell, HolidayId, Quality, RequiredReputationFaction, RequiredReputationRank, spellid_1, spellid_2, spellid_3, spellid_4, spellid_5 FROM item_template WHERE entry = ? LIMIT 1`, itemEntry).Scan(&invType, &maxCount, &flags, &itemClass, &itemSubClass, &itemTplFlags2, &allowableClass, &allowableRace, &reqLevel, &reqSkill, &reqSkillRank, &reqSpell, &holidayID, &quality, &reqRepFaction, &reqRepRank, &itemSpellIDs[0], &itemSpellIDs[1], &itemSpellIDs[2], &itemSpellIDs[3], &itemSpellIDs[4]); err != nil {
		return equipErrItemCantBeEquipped
	}
	// Player::CanTakeMoreSimilarItems max-count term (Player.cpp:10421-10430):
	// one more of the entry over MaxCount fails with
	// EQUIP_ERR_CANT_CARRY_MORE_OF_THIS. The count is character-inventory-wide
	// (GetItemCount with inBankAlso=true, Player.cpp:9914); the item being
	// equipped is fresh, so no skip exclusion is needed (C++ skips pItem).
	if maxCount > 0 && maxCount != 2147483647 {
		var owned int64
		if err := cdb.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ? AND ci.item != ? AND ci.item != ?`, s.playerGUID, itemEntry, excludeGUID, excludeGUID|(uint64(0x4000)<<48)).Scan(&owned); err == nil && owned+1 > maxCount {
			return equipErrCantCarryMoreOfThis
		}
	}
	if !s.isSlotValidForItem(uint8(invType), equipSlot) {
		return equipErrItemCantBeEquipped
	}
	// Player::CanUseItem (Player.cpp:11867-11868): the level gate fires ahead
	// of every other use arm; the remaining arms are canUseItemResult's.
	if s.player.Level < uint8(reqLevel) {
		return equipErrCantEquipLevelI
	}
	if errCode := s.canUseItemResult(ctx, itemEntry, uint32(itemClass), uint32(itemSubClass), uint32(itemTplFlags2), allowableClass, allowableRace, uint32(reqSkill), uint32(reqSkillRank), uint32(reqSpell), uint32(holidayID), uint32(quality), uint32(reqRepFaction), uint32(reqRepRank), itemSpellIDs); errCode != equipErrOk {
		return errCode
	}
	var existing int64
	if err := cdb.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, equipSlot).Scan(&existing); err == nil && existing != 0 && existing != int64(excludeGUID) && existing != int64(excludeGUID|(uint64(0x4000)<<48)) {
		return equipErrNoEquipmentSlotAvailable
	}
	// Player::CanEquipUniqueItem (Player.cpp:25331-25339): a
	// ITEM_FLAG_UNIQUE_EQUIPPABLE item whose entry is already equipped
	// anywhere fails with EQUIP_ERR_ITEM_UNIQUE_EQUIPABLE.
	if uint32(flags)&itemFlagUniqueEquippable != 0 {
		var dupe int64
		if err := cdb.QueryRowContext(ctx, `SELECT 1 FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < 19 AND ii.itemEntry = ? AND ci.item != ? AND ci.item != ? LIMIT 1`, s.playerGUID, itemEntry, excludeGUID, excludeGUID|(uint64(0x4000)<<48)).Scan(&dupe); err == nil {
			return equipErrItemUniqueEquipable
		}
	}
	return equipErrOk
}

// equipVendorItem mirrors Player::EquipNewItem (Player.cpp:12299-12310)
// for the bStore=false arm of _StoreOrEquipNewItem: a single fresh item
// (the equipment arm requires BuyCount*count == 1) created directly at
// the equipment slot. Feasibility must be checked first via
// canEquipVendorItem.
func (s *session) equipVendorItem(ctx context.Context, itemEntry uint32, equipSlot uint8) (uint64, bool) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, false
	}
	cdb := s.server.CharactersStore.DB
	// Item::Create (Item.cpp:288-293) seeds duration, spell charges and
	// durability from the template at once, like the store path.
	newItemDuration, newItemCharges, maxDurability := s.server.itemTemplateCreateSeed(ctx, itemEntry)
	var baseGUID int64
	if reserved, ok := s.server.generateItemGUIDRange(1); ok {
		baseGUID = int64(reserved)
	} else {
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&baseGUID)
	}
	if baseGUID < 0 {
		baseGUID = 0
	}
	newGUID := uint64(baseGUID) + 1
	if _, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
		(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
		VALUES (?, ?, ?, 0, 1, ?, ?, 0, '', 0, ?, 0, '')`,
		newGUID, itemEntry, s.playerGUID, newItemDuration, newItemCharges, maxDurability); err != nil {
		return 0, false
	}
	if _, err := cdb.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, 0, ?, ?)", s.playerGUID, equipSlot, newGUID); err != nil {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", newGUID)
		return 0, false
	}
	// Player::EquipNewItem (Player.cpp:12299-12310): the duration
	// time-update, RECEIVE_EPIC_ITEM criteria and the quest check.
	// EquipItem never fires obtain spells — no ApplyItemObtainSpells
	// call anywhere in EquipNewItem/EquipItem, unlike StoreNewItem.
	if newItemDuration > 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(newGUID|(uint64(0x4000)<<48), uint32(newItemDuration)), true)
	}
	s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, itemEntry, 1)
	s.adjustQuestItemCount(ctx, itemEntry, 1, true)
	s.syncEquipmentCache(ctx)
	return newGUID, true
}

func (s *session) recordVendorRefund(ctx context.Context, cdb *sql.DB, itemGUID uint64, itemEntry, paidMoney, extendedCost uint32) {
	if cdb == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var flags, stackable int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0), COALESCE(stackable, 1) FROM item_template WHERE entry = ?", itemEntry).Scan(&flags, &stackable); err != nil || uint32(flags)&0x00001000 == 0 || stackable != 1 {
		return
	}
	// Item::SaveRefundDataToDB (Item.cpp:1084-1100): DELETE then INSERT
	// in one transaction, extended cost cast to uint16.
	if tx, terr := cdb.BeginTx(ctx, nil); terr == nil {
		_, _ = tx.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ?", itemGUID)
		_, _ = tx.ExecContext(ctx, "INSERT INTO item_refund_instance (item_guid, player_guid, paidMoney, paidExtendedCost) VALUES (?, ?, ?, ?)", itemGUID, s.playerGUID, paidMoney, uint16(extendedCost))
		_ = tx.Commit()
	}
	// Player.cpp:21892 — it->SetFlag(ITEM_FIELD_FLAGS, ITEM_FIELD_FLAG_REFUNDABLE):
	// the bit is client-visible ("Refundable") and is what the sell silent-return,
	// mail, guild-bank and load-time arms key off; the refund row alone never set it.
	_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags | ? WHERE guid = ?", int64(itemInstanceFlagRefundable), itemGUID)
	// SendRefundInfo (Player.cpp:26539) answers GetTotalPlayedTime() -
	// item->GetPlayedTime(): both accumulate over the same online intervals,
	// so the wire value is exactly the owner's total played time at purchase
	// (T0). Go has no per-tick accumulation, so seed T0 directly — the same
	// seeding bindLootSoulboundTradeable uses for the BOP-tradeable window.
	if s.player != nil {
		s.updatePlayedTime(time.Now())
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET playedTime = ? WHERE guid = ?", s.player.TotalPlayedTime, itemGUID)
	}
}

// vendorItemListable mirrors the SendListInventory visibility filters
// (ItemHandler.cpp:652-666): bind-on-pickup items unusable by the player's
// class, wrong-faction items, and (via the caller's stock check) sold-out
// stock are hidden from non-GMs. Unlike the buy path (Player.cpp:21941),
// both faction checks here are bitmask HasFlag checks — the buy path's
// exact-equality quirk does not apply to the list.
func (s *session) vendorItemListable(allowableClass, bonding, flagsExtra uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	if s.player.PlayerFlags&playerFlagGM != 0 || s.player.ExtraFlags&playerExtraGMOn != 0 {
		return true
	}
	if bonding == 1 && (s.player.Class == 0 || allowableClass&(uint32(1)<<(s.player.Class-1)) == 0) {
		return false
	}
	team := teamForRace(s.player.Race)
	if flagsExtra&0x00000001 != 0 && team != 1 {
		return false
	}
	if flagsExtra&0x00000002 != 0 && team != 0 {
		return false
	}
	return true
}

func (s *session) vendorItemAccess(allowableClass, bonding, flagsExtra uint32) (int, bool) {
	isGM := s != nil && s.player != nil && (s.security > 0 || s.player.PlayerFlags&playerFlagGM != 0 || s.player.ExtraFlags&playerExtraGMOn != 0)
	if !isGM && bonding == 1 && s.player != nil {
		if s.player.Class == 0 || allowableClass&(uint32(1)<<(s.player.Class-1)) == 0 {
			return buyErrCantFindItem, false
		}
	}
	if !isGM && s.player != nil {
		team := teamForRace(s.player.Race)
		if flagsExtra&0x00000001 != 0 && team != 1 {
			return -1, false
		}
		// Player.cpp:21941: the Alliance-faction buy check is an exact
		// Flags2 equality (==), not a bitmask — an item carrying
		// FACTION_ALLIANCE alongside other Flags2 bits stays buyable
		// cross-faction in C++, so the client-side silent drop only fires
		// when Flags2 is exactly 0x2.
		if flagsExtra == 0x00000002 && team != 0 {
			return -1, false
		}
	}
	return buyErrCantFindItem, true
}

func (s *session) vendorReputationRank(ctx context.Context, factionID uint32) uint32 {
	if s.player != nil {
		for _, reputation := range s.player.Reputations {
			if reputation.FactionID == factionID {
				return reputationRank(int64(totalReputationStanding(reputation)))
			}
		}
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var standing int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT standing FROM character_reputation WHERE guid = ? AND faction = ?", s.playerGUID, factionID).Scan(&standing); err != nil {
		return 0
	}
	if s.server.Data != nil {
		if reputation, found, err := s.server.Data.Reputation(factionID, s.player.Race, s.player.Class); err == nil && found {
			standing += int64(reputation.BaseStanding)
		}
	}
	return reputationRank(standing)
}

// vendorReputationPriceDiscount mirrors Player::GetReputationPriceDiscount (Player.cpp:23679-23689):
// float return, 1.0f below or at REP_NEUTRAL, else 1.0f - 0.05f*(rank - REP_NEUTRAL).
func (s *session) vendorReputationPriceDiscount(ctx context.Context, vendorEntry uint32) float32 {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return 1
	}
	var faction int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT faction FROM creature_template WHERE entry = ?", vendorEntry).Scan(&faction); err != nil || faction <= 0 {
		return 1
	}
	template, found, err := s.server.Data.FactionTemplate(uint32(faction))
	if err != nil || !found || template.Faction == 0 {
		return 1
	}
	rank := s.vendorReputationRank(ctx, template.Faction)
	if rank <= 3 {
		return 1
	}
	return 1 - 0.05*float32(rank-3)
}

func (s *session) vendorExtendedCost(ctx context.Context, id, count uint32) (wotlk.ItemExtendedCostEntry, uint8, bool) {
	if id == 0 {
		return wotlk.ItemExtendedCostEntry{}, equipErrOk, true
	}
	if s.server == nil || s.server.Data == nil {
		return wotlk.ItemExtendedCostEntry{}, equipErrOk, false
	}
	entry, found, err := s.server.Data.ItemExtendedCost(id)
	if err != nil || !found {
		return wotlk.ItemExtendedCostEntry{}, equipErrOk, false
	}
	if uint64(entry.HonorPoints)*uint64(count) > uint64(s.player.TotalHonorPoints) {
		return entry, equipErrNotEnoughHonorPoints, false
	}
	if uint64(entry.ArenaPoints)*uint64(count) > uint64(s.player.ArenaPoints) {
		return entry, equipErrNotEnoughArenaPoints, false
	}
	for i := 0; i < len(entry.ItemIDs); i++ {
		if entry.ItemIDs[i] == 0 || entry.ItemCounts[i] == 0 {
			continue
		}
		required := uint64(entry.ItemCounts[i]) * uint64(count)
		available, err := s.vendorInventoryItemCount(ctx, entry.ItemIDs[i])
		if err != nil || available < required {
			return entry, equipErrVendorMissingTurnins, false
		}
	}
	if entry.RequiredArenaRating != 0 && s.maxPersonalArenaRating(ctx, entry.ArenaBracket) < entry.RequiredArenaRating {
		return entry, equipErrCantEquipRank, false
	}
	return entry, equipErrOk, true
}

func (s *session) vendorInventoryItemCount(ctx context.Context, itemEntry uint32) (uint64, error) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, errors.New("characters database not available")
	}
	var count int64
	// Player::HasItemCount (Player.cpp:10239) sums bag-0 slots 0..38,
	// KEYRING_SLOT_START..CURRENCYTOKEN_SLOT_END (86..149) and the bag
	// contents — equipment counts toward the turnin feasibility.
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0)
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ((ci.bag = 0 AND (ci.slot BETWEEN 0 AND ? OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN
			(SELECT bag.item FROM character_inventory AS bag WHERE bag.guid = ? AND bag.bag = 0 AND bag.slot BETWEEN 19 AND 22))
		AND ii.itemEntry = ?`, s.playerGUID, invSlotItemEnd-1, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, itemEntry).Scan(&count)
	if err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, errors.New("negative inventory count")
	}
	return uint64(count), nil
}

func (s *session) destroyVendorExtendedCostItems(ctx context.Context, entry wotlk.ItemExtendedCostEntry, count uint32) error {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return errors.New("characters database not available")
	}
	tx, err := s.server.CharactersStore.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var removed []*scripting.Object
	for i := 0; i < len(entry.ItemIDs); i++ {
		if entry.ItemIDs[i] == 0 || entry.ItemCounts[i] == 0 {
			continue
		}
		required := uint64(entry.ItemCounts[i]) * uint64(count)
		if required > uint64(^uint32(0)) {
			_ = tx.Rollback()
			return errors.New("extended item cost overflow")
		}
		removedStacks, err := s.destroyVendorInventoryItemCountTx(ctx, tx, entry.ItemIDs[i], uint32(required))
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		removed = append(removed, removedStacks...)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Player::_StoreOrEquipNewItem pays extended costs via
	// DestroyItemCount, so each fully-consumed cost stack fires
	// ITEM_EVENT_ON_REMOVE (5). Same post-commit pattern as the quest
	// turn-in: objects resolve before the commit, fire after it, so a
	// rolled-back cost never fires.
	for _, item := range removed {
		s.fireItemRemoveHookWithObject(ctx, item)
	}
	for i, itemEntry := range entry.ItemIDs {
		if itemEntry != 0 && entry.ItemCounts[i] != 0 {
			s.adjustQuestItemCount(ctx, itemEntry, entry.ItemCounts[i]*count, false)
		}
	}
	return nil
}

func (s *session) destroyVendorInventoryItemCountTx(ctx context.Context, tx *sql.Tx, itemEntry, count uint32) ([]*scripting.Object, error) {
	if count == 0 {
		return nil, nil
	}
	// Player::DestroyItemCount (Player.cpp:12727) destroys bag-0 slots
	// INVENTORY_SLOT_ITEM_START..INVENTORY_SLOT_ITEM_END (23..38) then
	// KEYRING_SLOT_START..CURRENCYTOKEN_SLOT_END (86..149), then the bags —
	// equipped slots 0..18 are never destroyed even though HasItemCount
	// counted them toward the feasibility.
	rows, err := tx.QueryContext(ctx, `SELECT ci.item, ci.bag, ci.slot, ii.count
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ((ci.bag = 0 AND (ci.slot BETWEEN ? AND ? OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN
			(SELECT bag.item FROM character_inventory AS bag WHERE bag.guid = ? AND bag.bag = 0 AND bag.slot BETWEEN 19 AND 22))
		AND ii.itemEntry = ? ORDER BY ci.bag, ci.slot`, s.playerGUID, invSlotItemStart, invSlotItemEnd-1, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, itemEntry)
	if err != nil {
		return nil, err
	}
	stacks := make([]vendorInventoryStack, 0)
	for rows.Next() {
		var stack vendorInventoryStack
		if err := rows.Scan(&stack.GUID, &stack.Bag, &stack.Slot, &stack.Count); err != nil {
			_ = rows.Close()
			return nil, err
		}
		stacks = append(stacks, stack)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	remaining := uint64(count)
	var removed []*scripting.Object
	for _, stack := range stacks {
		if remaining == 0 {
			break
		}
		used := stack.Count
		if used > remaining {
			used = remaining
		}
		if used == stack.Count {
			if obj := s.sessionLuaItem(ctx, uint64(stack.GUID)); obj != nil {
				removed = append(removed, obj)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, stack.GUID); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", stack.GUID); err != nil {
				return nil, err
			}
		} else if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", used, stack.GUID); err != nil {
			return nil, err
		}
		remaining -= used
	}
	if remaining != 0 {
		return nil, errors.New("extended item cost inventory changed")
	}
	return removed, nil
}

func (s *session) maxPersonalArenaRating(ctx context.Context, minSlot uint32) uint32 {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT t.type, t.rating, m.personalRating
		FROM arena_team_member AS m JOIN arena_team AS t ON t.arenaTeamId = m.arenaTeamId WHERE m.guid = ?`, s.playerGUID)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var maxRating uint32
	for rows.Next() {
		var teamType, teamRating, personalRating uint32
		if rows.Scan(&teamType, &teamRating, &personalRating) != nil {
			continue
		}
		slot := uint32(3)
		switch teamType {
		case 2:
			slot = 0
		case 3:
			slot = 1
		case 5:
			slot = 2
		}
		if slot < minSlot {
			continue
		}
		if teamRating < personalRating {
			personalRating = teamRating
		}
		if personalRating > maxRating {
			maxRating = personalRating
		}
	}
	return maxRating
}

// vendorRefusesSale reports whether the vendor's template carries
// CREATURE_FLAG_EXTRA_NO_SELL_VENDOR (0x1000, CreatureData.h:49):
// players can't sell items to this vendor (ItemHandler.cpp:391-395).
func (s *session) vendorRefusesSale(ctx context.Context, vendorGUID uint64) bool {
	if uint16(vendorGUID>>48) != 0xF130 || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	low := uint32(vendorGUID & 0x00FFFFFF)
	entry := uint32((vendorGUID >> 24) & 0x00FFFFFF)
	var flagsExtra int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT t.flags_extra FROM creature AS c
		JOIN creature_template AS t ON t.entry = c.id WHERE c.guid = ? AND c.id = ?`, low, entry).Scan(&flagsExtra); err != nil {
		return false
	}
	return flagsExtra&0x1000 != 0
}

// sendSellError mirrors Player::SendSellError (Player.cpp:13646): SMSG_SELL_ITEM
// carries the vendor GUID (0 when the vendor itself is the problem), the item
// GUID, and the SellResult byte. It is error-only — neither C++ nor Go sends
// it on success (HandleSellItemOpcode sends nothing then).
func (s *session) sendSellError(vendorGUID, itemGUID uint64, result uint8) {
	_ = s.write(uint16(protocol.OpcodeSMSG_SELL_ITEM), buildSellResult(vendorGUID, itemGUID, result), true)
}

func (s *session) handleSellItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 20 {
		return true
	}
	reader := protocol.NewReader(payload)
	vendorGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	rawItemGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	// ItemHandler.cpp:379 — empty item GUID is silently ignored.
	if rawItemGUID == 0 {
		return true
	}
	// CMSG_SELL_ITEM carries count as uint32 (ItemHandler.cpp:376).
	count, err := reader.ReadU32()
	if err != nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if cdb == nil || wdb == nil {
		return true
	}
	// ItemHandler.cpp:384-388 — vendor not found or not interactable.
	if !s.canInteractWithNPC(ctx, vendorGUID, uint64(unitNPCFlagVendor)) {
		s.sendSellError(0, rawItemGUID, sellErrCantFindVendor)
		return true
	}
	// ItemHandler.cpp:391-395 — CREATURE_FLAG_EXTRA_NO_SELL_VENDOR (0x1000).
	if s.vendorRefusesSale(ctx, vendorGUID) {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellToThisMerchant)
		return true
	}
	// ItemHandler.cpp:397-399 — selling strips a faked death, after the merchant gate.
	s.removeFakeDeath()
	itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
	if itemGUID == 0 {
		itemGUID = int64(rawItemGUID)
	}
	var itemEntry, currentCount, ownerGUID int64
	err = cdb.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.count, COALESCE(ii.owner_guid, 0) FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&itemEntry, &currentCount, &ownerGUID)
	// ItemHandler.cpp:476 — the item was not found.
	if err != nil || itemEntry == 0 {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantFindItem)
		return true
	}
	// ItemHandler.cpp:404-408 — prevent selling an item owned by someone else.
	if ownerGUID != 0 && uint64(ownerGUID) != s.playerGUID {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
		return true
	}
	// ItemHandler.cpp:411-415 — prevent selling a non-empty bag.
	var bagContents int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_inventory WHERE bag = ?", itemGUID).Scan(&bagContents)
	if bagContents > 0 {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
		return true
	}
	// ItemHandler.cpp:418-422 — prevent selling the currently looted item.
	if s.activeLoot != nil && s.activeLoot.TargetGUID == rawItemGUID {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
		return true
	}
	// ItemHandler.cpp:423-426 — a still-refundable item is silently ignored
	// (the client sends both CMSG_SELL_ITEM and CMSG_REFUND_ITEM on right-click).
	var refundable int64
	if cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM item_refund_instance WHERE item_guid = ? AND player_guid = ?", itemGUID, s.playerGUID).Scan(&refundable) == nil && refundable > 0 {
		return true
	}
	// ItemHandler.cpp:428-440 — count == 0 is the auto-sell-whole-stack case;
	// asking for more than the stack holds is rejected.
	if count == 0 {
		count = uint32(currentCount)
	}
	if uint64(count) > uint64(currentCount) {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
		return true
	}
	var sellPrice int64
	// ItemHandler.cpp:442-478 — a missing template skips the sell-price
	// block entirely and answers SELL_ERR_CANT_FIND_ITEM; only
	// SellPrice <= 0 on an existing template means SELL_ERR_CANT_SELL_ITEM.
	if err := wdb.QueryRowContext(ctx, "SELECT SellPrice FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&sellPrice); err != nil {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantFindItem)
		return true
	}
	// ItemHandler.cpp:472-474 — SellPrice <= 0 means the merchant doesn't want it.
	if sellPrice <= 0 {
		s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
		return true
	}
	// The sale proceeds are credited only after the sold item reaches the
	// buyback slot (ItemHandler.cpp:469-471) — see the addLootMoney block below.
	earned := uint32(sellPrice) * uint32(count)

	bbItemGUID := uint64(itemGUID)
	if currentCount <= int64(count) {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, itemGUID)
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", count, itemGUID)
	} else {
		// Item::CloneItem (Item.cpp:1022-1036): the split-off stack copies
		// creator, giftcreator, duration and the random property id; flags
		// lose ITEM_FIELD_FLAG_REFUNDABLE (0x1000) |
		// ITEM_FIELD_FLAG_BOP_TRADEABLE (0x100); charges, enchantments,
		// durability, playedTime and text are NOT copied — the clone is a
		// fresh item otherwise (durability = template max).
		newGUID := int64(s.server.generateItemGUID())
		if newGUID <= 0 {
			// ItemHandler.cpp:454-459 — a failed clone answers
			// SELL_ERR_CANT_SELL_ITEM and leaves the original stack untouched.
			s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
			return true
		}
		_, seedCharges, maxDurability := s.server.itemTemplateCreateSeed(ctx, uint32(itemEntry))
		var randPropID int64
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(randomPropertyId, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&randPropID)
		cloneEnchantments := s.server.randomPropertyEnchantments(int32(randPropID))
		if cloneEnchantments == "" {
			randPropID = 0
			cloneEnchantments = strings.Repeat("0 ", 36)
		}
		res, err := cdb.ExecContext(ctx, `INSERT INTO item_instance
			(guid, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
			SELECT ?, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, ?, duration, ?, flags & ~0x1100, ?, ?, ?, 0, ''
			FROM item_instance WHERE guid = ?`, newGUID, count, seedCharges, cloneEnchantments, randPropID, maxDurability, itemGUID)
		if err != nil {
			s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
			return true
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			s.sendSellError(vendorGUID, rawItemGUID, sellErrCantSellItem)
			return true
		}
		bbItemGUID = uint64(newGUID)
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = count - ? WHERE guid = ?", count, itemGUID)
	}
	s.adjustQuestItemCount(ctx, uint32(itemEntry), uint32(count), false)

	// TrinityCore: Player::AddItemToBuyBackSlot (Player.cpp:13495)
	// Assign buyback slot (0..11 corresponding to BUYBACK_SLOT_START 74 .. BUYBACK_SLOT_END 86)
	slot := int(s.currentBuybackSlot)
	if slot >= 12 || s.buyback[slot] != nil {
		// Player::AddItemToBuyBackSlot (Player.cpp:13500-13522) seeds the
		// oldest timestamp from eslot 0 and scans eslot 1..11 for the first
		// free slot — eslot 0 never wins the "found empty" break, only the
		// oldest-timestamp fallback (ties keep the earlier slot via the
		// strict comparison).
		var oldestTime uint32
		if s.buyback[0] != nil {
			oldestTime = s.buyback[0].Timestamp
		}
		oldestSlot := 0
		for i := 1; i < 12; i++ {
			if s.buyback[i] == nil {
				oldestSlot = i
				break
			}
			if oldestTime > s.buyback[i].Timestamp {
				oldestTime = s.buyback[i].Timestamp
				oldestSlot = i
			}
		}
		slot = oldestSlot
	}

	// If overwriting an existing buyback item, despawn the evicted item
	if s.buyback[slot] != nil {
		evictedGUID := s.buyback[slot].ItemGUID
		s.sendDestroyObject(evictedGUID, false)
		s.despawnItem(evictedGUID)
	}
	var evictedDBGUID int64
	if err := cdb.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, 74+slot).Scan(&evictedDBGUID); err == nil {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, 74+slot)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", evictedDBGUID)
		// Player::RemoveItemFromBuyBackSlot (Player.cpp:13570-13574): an
		// evicted lootable container drops its stored loot.
		if s.buyback[slot] != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var tplFlags int64
			if qerr := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ? LIMIT 1", s.buyback[slot].ItemEntry).Scan(&tplFlags); qerr == nil && tplFlags&0x4 != 0 {
				s.server.removeStoredContainerLoot(ctx, uint64(evictedDBGUID))
			}
		}
	}

	fullBBGUID := bbItemGUID | (uint64(0x4000) << 48)
	// Player::AddItemToBuyBackSlot (Player.cpp:13533-13542): the timestamp
	// is session played-time seconds + 30 hours (108000), both read on the
	// server game-time clock (GameTime::GetGameTime) — never wall-clock.
	var sessionPlayedSec uint32
	if s.loginGameTimeMS > 0 {
		if now := gameTimeMS(); now > s.loginGameTimeMS {
			sessionPlayedSec = (now - s.loginGameTimeMS) / 1000
		}
	}
	// Player::RemoveItemFromBuyBackSlot (Player.cpp:13586-13588): the freed
	// slot becomes the current buyback slot whenever the current slot is
	// still occupied — this runs on every add, not just on evictions.
	if s.currentBuybackSlot < 12 && s.buyback[s.currentBuybackSlot] != nil {
		s.currentBuybackSlot = uint8(slot)
	}
	s.buyback[slot] = &buybackSlot{
		ItemGUID:  fullBBGUID,
		ItemEntry: uint32(itemEntry),
		Count:     uint32(count),
		Price:     earned,
		Timestamp: uint32(sessionPlayedSec + 108000),
	}
	if s.currentBuybackSlot < 11 {
		s.currentBuybackSlot++
	}
	_, _ = cdb.ExecContext(ctx, "INSERT OR REPLACE INTO character_inventory (guid, bag, slot, item) VALUES (?, 0, ?, ?)", s.playerGUID, 74+slot, bbItemGUID)

	// ItemHandler.cpp:469-471 — the money credit runs only after the sold
	// item reaches the buyback slot. addLootMoney mirrors Player::ModifyMoney's
	// positive arm (Player.cpp:22821-22840): a credit that would push the player
	// past MAX_MONEY_AMOUNT is rejected outright with EQUIP_ERR_TOO_MUCH_GOLD
	// and no partial add — the item stays sold into the buyback slot — while
	// the MONEY_FROM_VENDORS criteria still fires on the rejected amount.
	if s.addLootMoney(ctx, earned) {
		s.questMoneyChanged(ctx)
		_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
	}
	s.updateAchievementCriteria(criteriaTypeMoneyFromVendor, 0, earned)

	s.syncEquipmentCache(ctx)
	// Player.cpp:13646-13655 — SendSellError is error-only; HandleSellItemOpcode
	// sends nothing on success (money/inventory arrive via the normal updates).
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("item sold to vendor", "account", s.accountName, "item", itemEntry, "guid", itemGUID, "count", count, "earned", earned, "buybackSlot", slot)
	return true
}

// handleBuybackItem processes CMSG_BUYBACK_ITEM (0x290).
// Reference: WorldSession::HandleBuybackItem (ItemHandler.cpp:490).
func (s *session) handleBuybackItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	vendorGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	// ItemHandler.cpp:497-502 — vendor not found or not interactable.
	if !s.canInteractWithNPC(ctx, vendorGUID, uint64(unitNPCFlagVendor)) {
		s.sendSellError(0, 0, sellErrCantFindVendor)
		return true
	}
	// ItemHandler.cpp:506-508 — buying back strips a faked death.
	s.removeFakeDeath()
	slot, err := r.ReadU32()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}

	// Player::GetItemFromBuyBackSlot (Player.cpp:13550-13557): slots outside
	// [BUYBACK_SLOT_START, BUYBACK_SLOT_END) return nullptr — the raw client
	// slot is not a 0-based index.
	if slot < 74 || slot > 85 {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, 0, buyErrCantFindItem), true)
		return true
	}
	eslot := int(slot) - 74
	// ItemHandler.cpp:531-532 — empty buyback slot.
	if s.buyback[eslot] == nil {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, 0, buyErrCantFindItem), true)
		return true
	}

	entry := s.buyback[eslot]
	if s.player.Money < entry.Price {
		_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, entry.ItemEntry, buyErrNotEnoughMoney), true) // BUY_ERR_NOT_ENOUGHT_MONEY
		return true
	}

	merged, abort := func() (bool, bool) {
		// ItemHandler.cpp:517-533: the SAME item object is stored back into the
		// inventory (Player::StoreItem(dest, pItem, true)) — enchantments,
		// durability and all other fields survive the round trip. A stackable
		// buyback item fills an existing partial pile first and any remainder
		// keeps the buyback item's identity in a free slot, per the
		// CanStoreItem/StoreItem dest arms (Player.cpp:10470+).
		cdb := s.server.CharactersStore.DB
		if cdb == nil {
			s.sendEquipError(equipErrInvFull, entry.ItemGUID)
			return false, true
		}
		var bbRowGUID int64
		_ = cdb.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, 74+eslot).Scan(&bbRowGUID)
		if bbRowGUID <= 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(vendorGUID, 0, buyErrCantFindItem), true)
			return false, true
		}
		// Player::CanStoreItem is all-or-nothing: the full dest (pile fill,
		// then one free slot for any remainder) is computed before anything
		// mutates, so a missing free slot fails with no partial fill applied.
		var fillGUID uint64
		var fillAmount uint32
		remainder := entry.Count
		if _, _, _, pileGUID, pileCount, pileMax, ok := s.findStackableInventorySlot(ctx, s.playerGUID, entry.ItemEntry); ok && pileCount < pileMax {
			fillAmount = pileMax - pileCount
			if fillAmount > remainder {
				fillAmount = remainder
			}
			if fillAmount > 0 {
				fillGUID = pileGUID
				remainder -= fillAmount
			}
		}
		var freeBagKey int64
		var freeSlot uint8
		if remainder > 0 {
			var ok bool
			freeBagKey, _, freeSlot, ok = s.findFreeInventorySlotForItem(ctx, s.playerGUID, entry.ItemEntry)
			if !ok {
				s.sendEquipError(equipErrInvFull, entry.ItemGUID)
				return false, true
			}
		}
		if fillAmount > 0 {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = count + ? WHERE guid = ?", fillAmount, fillGUID)
		}
		if remainder == 0 {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ?", s.playerGUID, 74+eslot)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", bbRowGUID)
			return true, false
		}
		if fillAmount > 0 {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", remainder, bbRowGUID)
		}
		_, _ = cdb.ExecContext(ctx, "UPDATE character_inventory SET bag = ?, slot = ? WHERE guid = ? AND bag = 0 AND slot = ? AND item = ?",
			freeBagKey, freeSlot, s.playerGUID, 74+eslot, bbRowGUID)
		return false, false
	}()
	if abort {
		return true
	}

	oldItemGUID := entry.ItemGUID
	s.buyback[eslot] = nil
	// Player::RemoveItemFromBuyBackSlot (Player.cpp:13587-13588): the freed
	// slot becomes the current buyback slot only when the current slot is
	// occupied — an already-free pointer does not move.
	if s.currentBuybackSlot < 12 && s.buyback[s.currentBuybackSlot] != nil {
		s.currentBuybackSlot = uint8(eslot)
	}
	s.modifyPlayerMoney(ctx, -int32(entry.Price))
	s.questMoneyChanged(ctx)
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
	}
	s.adjustQuestItemCount(ctx, entry.ItemEntry, entry.Count, true)

	// A merged-away buyback item no longer exists client-side.
	if merged {
		s.sendDestroyObject(oldItemGUID, false)
		s.despawnItem(oldItemGUID)
	}

	// ItemHandler.cpp:518-533 — a successful buyback sends no packet at
	// all (ModifyMoney -> RemoveItemFromBuyBackSlot -> StoreItem); the
	// inventory/money updates below are the only client traffic.
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("buyback item purchased", "account", s.accountName, "item", entry.ItemEntry, "merged", merged)
	return true
}

func (s *session) loadBuybackState(ctx context.Context, guid uint64) {
	// Player::_SaveInventory (Player.cpp:19947-19977): buyback item rows are
	// deleted on EVERY save, so they never persist — buyback lives only in
	// server memory for the session. Any rows found in slots 74-85 here are
	// crash leftovers; delete them instead of resurrecting. (The old code
	// rebuilt them with a recomputed template SellPrice and a fresh
	// wall-clock timestamp — both wrong: C++ fixes the price at sell time
	// (Player.cpp:13539) and the timestamp is session played-time + 30h.)
	_ = s.clearBuybackState(ctx)
}

func buildBuyFailed(vendorGUID uint64, itemEntry uint32, result uint8) []byte {
	buf := protocol.NewBuffer(13)
	buf.WriteU64(vendorGUID)
	buf.WriteU32(itemEntry)
	buf.WriteU8(result)
	return buf.Bytes()
}

func buildBuySucceeded(vendorGUID uint64, slot, newCount, buyCount uint32) []byte {
	buf := protocol.NewBuffer(20)
	buf.WriteU64(vendorGUID)
	buf.WriteU32(slot)
	buf.WriteU32(newCount)
	buf.WriteU32(buyCount)
	return buf.Bytes()
}

func buildSellResult(vendorGUID, itemGUID uint64, result uint8) []byte {
	buf := protocol.NewBuffer(17)
	buf.WriteU64(vendorGUID)
	buf.WriteU64(itemGUID)
	buf.WriteU8(result)
	return buf.Bytes()
}

// sendEquipErrorWithRequiredLevel mirrors the EQUIP_ERR_CANT_EQUIP_LEVEL_I
// arm of Player::SendEquipError (Player.cpp:13601-13608): the failure packet
// appends the item template's RequiredLevel as a trailing uint32 so the
// client can render "You must reach level %d to use that item."
func (s *session) sendEquipErrorWithRequiredLevel(ctx context.Context, itemEntry uint32) {
	var reqLevel int64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(RequiredLevel, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&reqLevel)
	}
	buf := protocol.NewBuffer(22)
	buf.WriteU8(equipErrCantEquipLevelI)
	buf.WriteU64(0)
	buf.WriteU64(0)
	buf.WriteU8(0)
	buf.WriteU32(uint32(reqLevel))
	_ = s.write(uint16(protocol.OpcodeSMSG_INVENTORY_CHANGE_FAILURE), buf.Bytes(), true)
}

// sendEquipErrorForItem is Player::SendEquipError(msg, nullptr, nullptr, itemid) (Player.cpp:13592-13633): level and limit-category failures append the template value.
func (s *session) sendEquipErrorForItem(ctx context.Context, errCode uint8, itemEntry uint32) {
	column := ""
	switch errCode {
	case 1, 87: // EQUIP_ERR_CANT_EQUIP_LEVEL_I, EQUIP_ERR_PURCHASE_LEVEL_TOO_LOW
		column = "RequiredLevel"
	case 84, 85, 89: // EQUIP_ERR_ITEM_MAX_LIMIT_CATEGORY_{COUNT,SOCKETED,EQUIPPED}_EXCEEDED
		column = "ItemLimitCategory"
	default:
		s.sendEquipError(errCode, 0)
		return
	}
	var value int64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE("+column+", 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&value)
	}
	buf := protocol.NewBuffer(22)
	buf.WriteU8(errCode)
	buf.WriteU64(0)
	buf.WriteU64(0)
	buf.WriteU8(0)
	buf.WriteU32(uint32(value))
	_ = s.write(uint16(protocol.OpcodeSMSG_INVENTORY_CHANGE_FAILURE), buf.Bytes(), true)
}
