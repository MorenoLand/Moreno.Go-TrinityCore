package world

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// luaItemEnchantmentID is the world-side twin of scripting's
// itemEnchantmentID (item_instance enchantments string: (id, duration,
// charges) triples per slot, Item.cpp:354-356): slot s at fields[s*3].
func luaItemEnchantmentID(raw string, slot uint32) uint32 {
	fields := strings.Fields(raw)
	index := int(slot) * 3
	if index >= len(fields) {
		return 0
	}
	value, err := strconv.ParseUint(fields[index], 10, 32)
	if err != nil {
		return 0
	}
	return uint32(value)
}

// itemTemplateLiveFromQuery maps the item_template row into the exported
// scripting.ItemTemplateLive behind Lua Item objects (Eluna reads these
// through Item::GetTemplate()). Spell IDs are uint32 in C++; a negative
// DB sentinel maps to 0.
func itemTemplateLiveFromQuery(data itemQueryData) scripting.ItemTemplateLive {
	live := scripting.ItemTemplateLive{
		Name:           data.Name,
		Class:          data.Class,
		SubClass:       data.SubClass,
		DisplayInfoID:  data.DisplayInfoID,
		Quality:        data.Quality,
		ItemLevel:      data.ItemLevel,
		RequiredLevel:  data.RequiredLevel,
		BuyPrice:       data.BuyPrice,
		SellPrice:      data.SellPrice,
		InventoryType:  data.InventoryType,
		AllowableClass: data.AllowableClass,
		AllowableRace:  data.AllowableRace,
		Stackable:      data.Stackable,
		ContainerSlots: data.ContainerSlots,
		StatsCount:     data.StatsCount,
		Flags:          data.Flags,
		BagFamily:      data.BagFamily,
		StartQuest:     data.StartQuest,
		ItemSet:        data.ItemSet,
		BuyCount:       data.BuyCount,
		RandomProperty: data.RandomProperty,
		RandomSuffix:   data.RandomSuffix,
		MaxDurability:  data.MaxDurability,
	}
	for index := range data.Spells {
		if id := data.Spells[index].ID; id > 0 {
			live.SpellIDs[index] = uint32(id)
		}
		live.SpellTriggers[index] = data.Spells[index].Trigger
	}
	return live
}

// itemTemplateLive loads the item_template row for the entry behind a Lua
// Item object. sessionLuaItem and the guild item-move leg both supply it.
func (s *session) itemTemplateLive(ctx context.Context, entry uint32) scripting.ItemLive {
	return scripting.ItemLive{LoadTemplate: func() (scripting.ItemTemplateLive, bool) {
		data, err := s.loadItemQueryData(ctx, entry)
		if err != nil {
			return scripting.ItemTemplateLive{}, false
		}
		return itemTemplateLiveFromQuery(data), true
	}}
}

// itemInstanceUpdateFields maps one scripting ItemInstanceUpdate onto the
// ITEM_FIELD indices the values block carries (UpdateFields.h: OWNER 6-7,
// STACK_COUNT 14, FLAGS 21, ENCHANTMENT_1_1 22 + slot*3). The enchantment
// arm carries the whole 12-slot block: UpdateInstance receives the full
// string, not the changed slot, so unchanged slots re-send identical values
// where C++'s _changesMask would send only the changed triple.
func itemInstanceUpdateFields(update scripting.ItemInstanceUpdate) map[int]uint32 {
	fields := make(map[int]uint32)
	if update.OwnerGUID != nil {
		fields[itemFieldOwnerLow] = uint32(*update.OwnerGUID)
		fields[itemFieldOwnerHigh] = uint32(*update.OwnerGUID >> 32)
	}
	if update.Count != nil {
		fields[itemFieldStackCount] = *update.Count
	}
	if update.Flags != nil {
		fields[itemFieldFlags] = *update.Flags
	}
	if update.Enchantments != nil {
		parts := strings.Fields(*update.Enchantments)
		for slot := 0; slot < 12; slot++ {
			for off := 0; off < 3; off++ {
				index := slot*3 + off
				var value uint64
				if index < len(parts) {
					value, _ = strconv.ParseUint(parts[index], 10, 32)
				}
				fields[itemFieldEnchantment+index] = uint32(value)
			}
		}
	}
	return fields
}

// sendItemValuesUpdateToOwner delivers one item values block to the owner's
// session, the C++ SendUpdateToPlayer recipient (the owner player, not the
// acting session). The sessions scan follows bgScriptObject's lock order;
// session writes are writeMu-guarded, so a trigger goroutine may send here.
func (srv *Server) sendItemValuesUpdateToOwner(ownerGUID, itemGUID uint64, fields map[int]uint32) {
	if srv == nil || len(fields) == 0 || ownerGUID == 0 {
		return
	}
	srv.sessionsMu.RLock()
	defer srv.sessionsMu.RUnlock()
	for sess := range srv.sessions {
		if sess == nil || !sess.worldReady.Load() || sess.player == nil || sess.playerGUID != ownerGUID {
			continue
		}
		sess.sendItemValuesUpdate(itemGUID, fields)
	}
}

// sendEnchantmentLogToOwner sends Item::SetEnchantment's log pair to the
// owner session: the removed id with an empty caster, then the new id with
// the Eluna call's empty caster (Item.cpp:835-855, caster defaults Empty;
// Eluna passes none). Either arm is skipped when its id is zero.
func (srv *Server) sendEnchantmentLogToOwner(ownerGUID uint64, itemEntry, oldEnchant, newEnchant uint32) {
	if srv == nil || ownerGUID == 0 || (oldEnchant == 0 && newEnchant == 0) {
		return
	}
	var owners []*session
	srv.sessionsMu.RLock()
	for sess := range srv.sessions {
		if sess != nil && sess.worldReady.Load() && sess.player != nil && sess.playerGUID == ownerGUID {
			owners = append(owners, sess)
		}
	}
	srv.sessionsMu.RUnlock()
	for _, sess := range owners {
		if oldEnchant != 0 {
			sess.sendEnchantmentLog(ownerGUID, 0, itemEntry, oldEnchant)
		}
		if newEnchant != 0 {
			sess.sendEnchantmentLog(ownerGUID, 0, itemEntry, newEnchant)
		}
	}
}

// sessionLuaItem builds the Lua Item object for the Eluna ITEM_EVENT_*
// hooks from the character's item_instance row — the Go model of Eluna's
// Push(Item*) via ElunaTemplate. It reuses scripting.NewItemObject
// (GUID/Entry/Count + the template-read surface in globals.go) with a
// LoadInstance behind the instance-bound reads (GetOwner/GetOwnerGUID/
// GetSlot/GetBagSlot/GetEnchantmentId/IsSoulBound/IsLocked/IsBroken/
// IsInBag/IsEquipped/IsNotEmptyBag/IsBoundByEnchant): the item_instance
// row (owner_guid, ITEM_FIELD_FLAGS, durability, enchantments triples)
// plus the character_inventory position (bag/slot, the container's slot
// for BagSlot, a contents count for IsNotEmptyBag). rawGUID is the
// item_instance low part: client GUIDs carry the 0x4000 high bits (see
// handleUseItem and questgiverStartsQuest), so both forms are probed. A
// nil return means no handler can see the item, so the event does not
// fire — C++ always has a live Item*.
func (s *session) sessionLuaItem(ctx context.Context, rawGUID uint64) *scripting.Object {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || rawGUID == 0 {
		return nil
	}
	var entry, count uint32
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		"SELECT itemEntry, `count` FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1",
		rawGUID, rawGUID|(uint64(0x4000)<<48)).Scan(&entry, &count); err != nil || entry == 0 {
		return nil
	}
	live := s.itemTemplateLive(ctx, entry)
	live.Players = s.server.luaPlayers
	live.InTrade = s.server.itemInTrade
	live.LoadInstance = func() (scripting.ItemInstanceLive, bool) {
		var ownerGUID int64
		var flags, countRow, durability uint32
		var enchantments string
		var randomPropertyId int32
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
			"SELECT owner_guid, flags, `count`, durability, COALESCE(enchantments, ''), COALESCE(randomPropertyId, 0) FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1",
			rawGUID, rawGUID|(uint64(0x4000)<<48)).Scan(&ownerGUID, &flags, &countRow, &durability, &enchantments, &randomPropertyId); err != nil {
			return scripting.ItemInstanceLive{}, false
		}
		inst := scripting.ItemInstanceLive{
			Flags:            flags,
			Count:            countRow,
			Durability:       durability,
			Enchantments:     enchantments,
			BagSlot:          invSlotBag0,
			RandomPropertyId: randomPropertyId,
		}
		if ownerGUID > 0 {
			inst.OwnerGUID = uint64(ownerGUID)
		}
		highGUID := rawGUID | (uint64(0x4000) << 48)
		lowGUID := rawGUID &^ (uint64(0x4000) << 48)
		if flags&uint32(itemInstanceFlagBOPTradeable) != 0 {
			inst.BOPTradeable = true
			var allowedPlayers string
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
				"SELECT allowedPlayers FROM item_soulbound_trade_data WHERE itemGuid = ? OR itemGuid = ? OR itemGuid = ? LIMIT 1",
				rawGUID, highGUID, lowGUID).Scan(&allowedPlayers); err == nil {
				for _, field := range strings.Fields(allowedPlayers) {
					if guid, err := strconv.ParseUint(field, 10, 64); err == nil {
						inst.AllowedTradeGUIDs = append(inst.AllowedTradeGUIDs, guid)
					}
				}
			}
		}
		if ownerGUID > 0 {
			var ownerLevel uint32
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
				"SELECT COALESCE(level, 0) FROM characters WHERE guid = ? LIMIT 1",
				ownerGUID).Scan(&ownerLevel); err == nil {
				inst.OwnerLevel = ownerLevel
			}
		}
		var bag, slot int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
			"SELECT bag, slot FROM character_inventory WHERE item = ? OR item = ? LIMIT 1",
			rawGUID, highGUID).Scan(&bag, &slot); err == nil {
			inst.Slot = uint8(slot)
			if bag != 0 {
				inst.InBag = true
				var containerSlot int64
				if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
					"SELECT slot FROM character_inventory WHERE item = ? LIMIT 1",
					bag).Scan(&containerSlot); err == nil {
					inst.BagSlot = uint8(containerSlot)
				}
			}
		}
		var contents int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
			"SELECT COUNT(1) FROM character_inventory WHERE bag = ? OR bag = ? OR bag = ?",
			rawGUID, highGUID, lowGUID).Scan(&contents); err == nil && contents > 0 {
			inst.NotEmptyBag = true
		}
		if s.server.Data != nil {
			for slot := uint32(0); slot < 12; slot++ {
				if id := luaItemEnchantmentID(enchantments, slot); id != 0 {
					if ench, found, _ := s.server.Data.SpellItemEnchantment(id); found && ench.Flags&0x01 != 0 {
						inst.BoundByEnchant = true
						break
					}
				}
			}
		}
		return inst, true
	}
	live.UpdateInstance = func(update scripting.ItemInstanceUpdate) bool {
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return false
		}
		// The enchantment-log pair (Item::SetEnchantment, Item.cpp:835-855)
		// reports the pre-write id, so it is read before the UPDATE lands.
		// Only SetEnchantment arms it (EnchantSlot set); ClearEnchantment
		// sends no log in C++.
		var oldEnchant uint32
		if update.EnchantSlot != nil {
			var oldEnchants string
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx,
				"SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1",
				rawGUID, rawGUID|(uint64(0x4000)<<48)).Scan(&oldEnchants)
			oldEnchant = luaItemEnchantmentID(oldEnchants, *update.EnchantSlot)
		}
		var sets []string
		var args []any
		if update.OwnerGUID != nil {
			sets = append(sets, "owner_guid = ?")
			args = append(args, *update.OwnerGUID)
		}
		if update.Flags != nil {
			sets = append(sets, "flags = ?")
			args = append(args, *update.Flags)
		}
		if update.Count != nil {
			sets = append(sets, "`count` = ?")
			args = append(args, *update.Count)
		}
		if update.Enchantments != nil {
			sets = append(sets, "enchantments = ?")
			args = append(args, *update.Enchantments)
		}
		if len(sets) == 0 {
			return true
		}
		args = append(args, rawGUID, rawGUID|(uint64(0x4000)<<48))
		res, err := s.server.CharactersStore.DB.ExecContext(ctx,
			"UPDATE item_instance SET "+strings.Join(sets, ", ")+" WHERE guid = ? OR guid = ? LIMIT 1", args...)
		if err != nil {
			return false
		}
		affected, err := res.RowsAffected()
		if err != nil || affected <= 0 {
			return false
		}
		// Values broadcast (Object::SendUpdateToPlayer's VALUES arm,
		// Object.cpp:219-241, the packet C++ engine mutation sites emit
		// after a change): the owner session learns the new field values
		// immediately instead of on its next inventory refresh.
		ownerGUID := uint64(0)
		if update.OwnerGUID != nil {
			ownerGUID = *update.OwnerGUID
		} else {
			var ownerRow int64
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
				"SELECT owner_guid FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1",
				rawGUID, rawGUID|(uint64(0x4000)<<48)).Scan(&ownerRow); err == nil && ownerRow > 0 {
				ownerGUID = uint64(ownerRow)
			}
		}
		if ownerGUID != 0 {
			s.server.sendItemValuesUpdateToOwner(ownerGUID, rawGUID, itemInstanceUpdateFields(update))
			if update.EnchantSlot != nil && update.Enchantments != nil {
				newEnchant := luaItemEnchantmentID(*update.Enchantments, *update.EnchantSlot)
				s.server.sendEnchantmentLogToOwner(ownerGUID, entry, oldEnchant, newEnchant)
			}
		}
		return true
	}
	live.EnchantmentExists = func(id uint32) bool {
		if s.server == nil || s.server.Data == nil {
			return false
		}
		_, found, _ := s.server.Data.SpellItemEnchantment(id)
		return found
	}
	return scripting.NewItemObject(rawGUID|(uint64(0x4000)<<48), entry, count, live)
}

// fireItemEvent dispatches an Eluna ITEM_EVENT_* hook (RegisterItemEvent)
// for the item entry. The caller passes the C++ argument order without the
// leading event — TriggerItemEvent prepends it, like TriggerGameObjectEvent.
// It returns true when a handler cancelled the action, following the
// engine's luaCancelled convention (a Lua false return cancels), the same
// convention the chat and addon-message hooks use. Only ITEM_EVENT_ON_USE
// (2) reads the return; the C++ quest-accept call site (Player.cpp:15128)
// discards ScriptMgr::OnQuestAccept's result, so Go discards it too.
func (s *session) fireItemEvent(ctx context.Context, entry uint32, event int, args ...any) bool {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return false
	}
	values, err := s.server.Features.Scripts.TriggerItemEvent(ctx, entry, event, args...)
	if err != nil {
		s.debug("lua item event failed", "event", event, "error", err)
	}
	return luaCancelled(values)
}

// fireItemUseHook dispatches ITEM_EVENT_ON_USE (2) as
// (event, player, item, target), mirroring Eluna::OnItemUse (ItemHooks.cpp)
// via ScriptMgr::OnItemUse (SpellHandler.cpp:176). The target is nil: Go's
// spell-target decode has no Lua object surface for it, the same documented
// delta as the gameobject OnUse leg. Eluna::OnUse also fires the item
// gossip hello hook (GOSSIP_EVENT_ON_HELLO) when the item still exists;
// that arm is fireItemGossipHelloHook, fired from handleUseItem right after
// this one in Eluna::OnUse's OnItemUse-then-OnItemGossip order. Returns true
// when a handler returned false, i.e. the cast must not start.
func (s *session) fireItemUseHook(ctx context.Context, rawItemGUID uint64) bool {
	item := s.sessionLuaItem(ctx, rawItemGUID)
	if item == nil {
		return false
	}
	return s.fireItemEvent(ctx, objectUint32OrZero(item, "Entry"), scripting.ItemEventOnUse, s.luaPlayer(), item, nil)
}

// fireItemGossipEvent dispatches an Eluna item-gossip hook
// (RegisterItemGossipEvent) for the item entry. The caller passes the C++
// argument order without the leading event — TriggerItemGossipEvent
// prepends it, like TriggerItemEvent. The gossip hello arm (1) reads the
// return: a Lua false stops the spell cast (GossipHooks.cpp). The select
// arm (2) discards it: C++ CallAllFunctions has no return.
func (s *session) fireItemGossipEvent(ctx context.Context, entry uint32, event int, args ...any) bool {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return false
	}
	values, err := s.server.Features.Scripts.TriggerItemGossipEvent(ctx, entry, event, args...)
	if err != nil {
		s.debug("lua item gossip event failed", "event", event, "error", err)
	}
	return luaCancelled(values)
}

// fireItemGossipHelloHook dispatches GOSSIP_EVENT_ON_HELLO (1) for the
// item_gossip bindings as (event, player, item), mirroring
// Eluna::OnItemGossip (GossipHooks.cpp:81), which Eluna::OnUse calls after
// OnItemUse whenever the item still exists in the player's inventory — the
// sessionLuaItem re-fetch is that existence gate. A Lua false return stops
// the spell cast, so it returns true when cancelled, the same convention
// as fireItemUseHook. The pending gossip menu is cleared first, but only
// when a handler is actually registered: C++'s ClearMenus() sits behind
// START_HOOK_WITH_RETVAL's early return for unbound entries.
func (s *session) fireItemGossipHelloHook(ctx context.Context, rawItemGUID uint64) bool {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return false
	}
	item := s.sessionLuaItem(ctx, rawItemGUID)
	if item == nil {
		return false
	}
	entry := objectUint32OrZero(item, "Entry")
	if !s.server.Features.Scripts.HasHook(scripting.ItemGossipKind(entry), scripting.GossipEventOnHello) {
		return false
	}
	s.gossip = nil
	return s.fireItemGossipEvent(ctx, entry, scripting.GossipEventOnHello, s.luaPlayer(), item)
}

// fireItemGossipSelectHook dispatches GOSSIP_EVENT_ON_SELECT (2) for the
// item_gossip bindings as (event, player, item, sender, action, code),
// mirroring Eluna::HandleGossipSelectOption's item arm (GossipHooks.cpp:90)
// via ScriptMgr::OnGossipSelect[Code] (ScriptMgr.cpp:1655-1677), fired from
// the item-GUID arm of HandleGossipSelectOptionOpcode (MiscHandler.cpp).
// C++ always pushes the 5th argument — nil when the code is empty — so Go
// always appends it too (pushValue maps Go nil to Lua nil), including for
// non-coded options which C++ routes through the same single fire site.
// C++ fires it with CallAllFunctions (no cancel semantics), so the return
// is discarded. The pending menu is cleared before firing, gated on
// registered bindings exactly like the hello arm.
func (s *session) fireItemGossipSelectHook(ctx context.Context, entry uint32, menuItem gossipMenuItem, code string, item *scripting.Object) {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil || item == nil {
		return
	}
	if !s.server.Features.Scripts.HasHook(scripting.ItemGossipKind(entry), scripting.GossipEventOnSelect) {
		return
	}
	s.gossip = nil
	var codeArg any = code
	if code == "" {
		codeArg = nil
	}
	args := []any{s.luaPlayer(), item, menuItem.Sender, menuItem.Action, codeArg}
	s.fireItemGossipEvent(ctx, entry, scripting.GossipEventOnSelect, args...)
}

// fireItemQuestHook dispatches ITEM_EVENT_ON_QUEST_ACCEPT (3) as
// (event, player, item, quest), mirroring Eluna::OnQuestAccept
// (ItemHooks.cpp) via ScriptMgr::OnQuestAccept, fired only from the
// TYPEID_ITEM/TYPEID_CONTAINER arm of Player::AddQuestAndCheckCompletion
// (Player.cpp:15128) after AddQuest and the auto-complete check — so
// non-item giver GUIDs are skipped here. The C++ call site discards
// ScriptMgr::OnQuestAccept's result, so Go discards it too.
func (s *session) fireItemQuestHook(ctx context.Context, giverGUID uint64, questID uint32) {
	if s == nil || s.server == nil || uint16(giverGUID>>48) != 0x4000 {
		return
	}
	item := s.sessionLuaItem(ctx, giverGUID&0x0000FFFFFFFFFFFF)
	if item == nil {
		return
	}
	s.fireItemEvent(ctx, objectUint32OrZero(item, "Entry"), scripting.ItemEventOnQuestAccept, s.luaPlayer(), item, s.luaQuest(ctx, questID))
}

// fireItemRemoveHook dispatches ITEM_EVENT_ON_REMOVE (5) as
// (event, player, item), mirroring Eluna::OnRemove (ItemHooks.cpp) via
// ScriptMgr::OnItemRemove (Player.cpp:12662, DestroyItem). C++ fires it
// inside DestroyItem before the item leaves the inventory, so every
// caller fires while the item_instance row still resolves and discards
// the return (DestroyItem ignores it, as Item::UpdateDuration does for
// expire). Partial-count decrements never reach DestroyItem, so they
// never fire.
func (s *session) fireItemRemoveHook(ctx context.Context, rawItemGUID uint64) {
	item := s.sessionLuaItem(ctx, rawItemGUID)
	s.fireItemRemoveHookWithObject(ctx, item)
}

// fireItemRemoveHookWithObject dispatches ITEM_EVENT_ON_REMOVE (5) for a
// Lua Item object resolved BEFORE its row was deleted — the tx-bound
// DestroyItemCount twins (quest turn-in, vendor extended cost) can only
// resolve the item while their transaction is still uncommitted, so they
// capture the object first and fire after the commit lands. Firing after
// commit (rather than inside DestroyItem, as C++ does) keeps a rolled-back
// transaction from firing for items that were never actually destroyed;
// the object itself is the same entry/count snapshot C++ hands the hook.
func (s *session) fireItemRemoveHookWithObject(ctx context.Context, item *scripting.Object) {
	if item == nil {
		return
	}
	s.fireItemEvent(ctx, objectUint32OrZero(item, "Entry"), scripting.ItemEventOnRemove, s.luaPlayer(), item)
}

// Documented no-bridge arms of the Eluna item event family (ItemHooks.cpp):
//
// (1) DUMMY_EFFECT — BRIDGED 2026-11-03: ScriptMgr/Eluna::OnDummyEffect
// fires from Spell::EffectDummy's item-target arm (SpellEffects.cpp:819).
// fireSpellDummyEffect (spell_dummy.go) dispatches the item arm
// (0x4000-high GUIDs via sessionLuaItem) from both session spell paths
// that apply dummy effects; the gameobject leg (event 3) rides the same
// dispatcher. Item-targeted spells still have no Go selection path, so
// the arm fires only when a spell hit list actually carries an item GUID.
//
// (4) EXPIRE — BRIDGED 2026-10-12: ScriptMgr::OnItemExpire fires from
// Item::UpdateDuration (Item.cpp:314) when the duration countdown crosses
// zero. updateItemDurations (below, on the world tick) decrements
// item_instance.duration in whole seconds (the C++ unit — Player.cpp:1078
// passes time_t diffs) and fires ITEM_EVENT_ON_EXPIRE (4) as
// (event, player, itemEntry) before destroying the item, matching the C++
// hook-then-DestroyItem order with the return discarded. The realtime-only
// offline arm is updateOfflineRealtimeItemDurations (Player.cpp:17989).
// Creation seeding bridged: Server.itemTemplateDuration (Item::Create,
// Item.cpp:291) seeds proto->Duration at every in-session mint site
// (storeOrStackItemCore, quest reward/accept grants, GM .senditems,
// mail-template rolls + letter copy, achievement rewards, char-create
// starters, guild charter), while the split/auction-merge paths copy the
// source's REMAINING duration per Item::CloneItem (Item.cpp:1033); the
// login normalization (C++ Item::LoadFromDB parity) repairs legacy rows
// whose duration disagrees with the template.
//
// (5) REMOVE — BRIDGED 2026-11-02: ScriptMgr::OnItemRemove fires from
// Player::DestroyItem (Player.cpp:12662). The session-owned DestroyItem
// and DestroyItemCount twins now fire it via fireItemRemoveHook (below):
// handleDestroyItem (whole-stack arm + contained-bag recursion order),
// destroyPlayerItemCount (whole stacks only, self-target gate — the GM
// command's cross-player arm stays unfired rather than pushing the wrong
// player), destroyItemInstanceCount (whole-stack arm, covering quest
// consumption, loot-release destroy and quest-start destroy, which all
// funnel through it), destroyZoneLimitedItems (DestroyZoneLimitedItem
// twin), the expire leg in tickItemDurations (C++ UpdateDuration
// fires OnExpire then DestroyItem, so ev4 is followed by ev5), the
// tx-bound quest turn-in (RewardQuest DestroyItemCount, fired after the
// reward transaction commits via pre-resolved objects) and vendor
// extended-cost (DestroyItemCount in _StoreOrEquipNewItem, same
// post-commit pattern), ranged ammo/thrown last-count (Spell::TakeAmmo
// DestroyItemCount), refund-item DestroyItem (RefundItem tail),
// gift-wrapper DestroyItemCount, socket-gem DestroyItem, spell-reagent
// DestroyItemCount, cast-item-transform DestroyItem and pet-feed
// DestroyItemCount (via consumeInventoryItemByGUID's destroy arm), and
// the Lua DestroyItemCount bridge. CLOSED as no-fire: stack merges and
// trade/auction/mail/guild-bank moves (Player::RemoveItem /
// MoveItemFromInventory never reach DestroyItem, the sole OnRemove fire
// site), the Mug Transformation consume (SpellEffects.cpp:3646 uses
// RemoveItem, not DestroyItem), mail/guild-bank/character-cleanup row
// deletes (no player Item* ever exists), and partial-count decrements
// everywhere (never reach DestroyItem).

// updateItemDurations mirrors Player::UpdateItemDuration as driven by
// Player::Update (Player.cpp:1078, 13752-13766): while online, every carried
// item's remaining duration ticks down and items crossing zero expire —
// ScriptMgr::OnItemExpire fires first, then the item is destroyed whole
// (Item::UpdateDuration, Item.cpp:305-320). C++ ticks in whole seconds
// (GameTime::GetGameTime() is time_t), so this sweep runs at most once per
// second on the world tick (runWorldTick); the realtime-only offline arm is
// updateOfflineRealtimeItemDurations (Player.cpp:17989). Durations are
// seconds in both item_template.Duration and item_instance.duration.
func (s *Server) updateItemDurations(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	now := time.Now()
	if !s.lastItemDurationTick.IsZero() && now.Sub(s.lastItemDurationTick) < time.Second {
		return
	}
	elapsed := int64(1)
	if !s.lastItemDurationTick.IsZero() {
		elapsed = int64(now.Sub(s.lastItemDurationTick).Seconds())
	}
	s.lastItemDurationTick = now
	if elapsed <= 0 {
		return
	}
	s.sessionsMu.RLock()
	var loaded []*session
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil {
			loaded = append(loaded, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range loaded {
		sess.tickItemDurations(ctx, elapsed)
	}
}

// tickItemDurations decrements one online player's item durations by elapsed
// seconds (the C++ realtimeonly=false arm — every duration item ticks while
// online) and expires the ones that crossed zero. The Eluna
// ITEM_EVENT_ON_EXPIRE (4) hook fires as (event, player, itemEntry):
// Eluna::OnExpire pushes the template entry, not the item (ItemHooks.cpp:119-124),
// and Item::UpdateDuration discards the hook's return before destroying the
// item, so Go discards it too. Destruction mirrors handleDestroyItem's
// full-removal arm (Player::DestroyItem via Player::RemoveItem, Player.cpp:12662).
func (s *session) tickItemDurations(ctx context.Context, elapsed int64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	db := s.server.CharactersStore.DB
	// Candidates expiring this tick must be identified BEFORE the decrement:
	// after it, a pre-existing 0-duration item is indistinguishable from one
	// that just crossed zero (both read <= 0).
	var expiring []int64
	rows, err := db.QueryContext(ctx, `SELECT ii.guid FROM item_instance AS ii
		JOIN character_inventory AS ci ON ci.item = ii.guid
		WHERE ci.guid = ? AND ii.duration > 0 AND ii.duration <= ?`, s.playerGUID, elapsed)
	if err != nil {
		return
	}
	for rows.Next() {
		var guid int64
		if rows.Scan(&guid) == nil && guid != 0 {
			expiring = append(expiring, guid)
		}
	}
	rows.Close()
	if _, err := db.ExecContext(ctx, `UPDATE item_instance SET duration = duration - ?
		WHERE guid IN (SELECT item FROM character_inventory WHERE guid = ?) AND duration > 0`, elapsed, s.playerGUID); err != nil {
		return
	}
	expired := false
	for _, itemGUID := range expiring {
		var itemEntry, count, bag, slot int64
		if err := db.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.count, ci.bag, ci.slot
			FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&itemEntry, &count, &bag, &slot); err != nil || itemEntry == 0 {
			continue
		}
		entry := uint32(itemEntry)
		s.fireItemEvent(ctx, entry, scripting.ItemEventOnExpire, s.luaPlayer(), entry)
		// DestroyItem's contained-item recursion (Player.cpp:12640-12642)
		// destroys contents before the bag itself, each firing OnRemove.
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
		for _, cg := range contained {
			s.fireItemRemoveHook(ctx, uint64(cg))
		}
		// Item::UpdateDuration (Item.cpp:314-316) fires OnExpire and then
		// destroys the item via DestroyItem, so OnRemove follows OnExpire.
		s.fireItemRemoveHook(ctx, uint64(itemGUID))
		s.adjustQuestItemCount(ctx, entry, uint32(count), false)
		if bag == 0 && uint8(slot) < equipSlotEnd {
			s.removeItemSetItem(ctx, entry)
			s.applyItemEquipSpells(ctx, itemGUID, entry, false)
			s.removeItemDependentAuras(ctx, uint64(itemGUID))
			s.applyEnchantEquipSpells(ctx, itemGUID, entry, false)
		}
		// The SaveToDB ITEM_REMOVED legs (Item.cpp:380-397): gift rows,
		// refund/tradeable state and stored container loot go with the
		// expired item and anything inside it.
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
		_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, itemGUID)
		_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
		s.applyItemObtainSpells(ctx, entry, 0, false)
		s.despawnItem(uint64(itemGUID))
		expired = true
	}
	if expired {
		s.syncEquipmentCache(ctx)
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}

// applyEnchantEquipSpellSlot mirrors the ITEM_ENCHANTMENT_TYPE_EQUIP_SPELL arm
// of Player::ApplyEnchantment (Player.cpp:13953-14000) for a single
// enchantment slot: an EQUIP_SPELL effect casts its EffectArg as a triggered
// aura with the item as cast item, or sheds exactly those auras via
// RemoveAurasDueToItemSpell. It is the slot-scoped form of
// applyEnchantEquipSpells (items.go:3672), which covers all 12 slots at equip
// time; the arena strip (RemoveArenaEnchantments, Player.cpp:13833) and the
// skill-enchantment flip (UpdateSkillEnchantments, Player.cpp:14273) both
// touch one slot and must not shed or cast the other slots' equip spells. The
// ConditionID/MinLevel/RequiredSkill gates, the prismatic-socket skill gate
// (Player.cpp:13935-13944) and the broken-item gate (Player.cpp:13946) mirror
// the C++ ApplyEnchantment pre-arms; Go skips ConditionID-carrying enchants
// outright like the existing stat arm (no EnchantmentFitsRequirements
// evaluator). Random-suffix items carry the AllocationPct*SuffixFactor/10000
// basepoints on every effect (Player.cpp:13962-13978). The skill gate reads
// the CURRENT skill value, so callers flipping on a skill change must run the
// remove arm before lowering the value and the apply arm after raising it,
// exactly like Player::SetSkill (Player.cpp:6130-6140).
func (s *session) applyEnchantEquipSpellSlot(ctx context.Context, dbItemGUID int64, itemEntry uint32, slot int, apply bool) {
	if s == nil || s.player == nil || dbItemGUID == 0 || itemEntry == 0 || slot < 0 || slot >= 12 {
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
	idx := slot * 3
	if idx >= len(fields) {
		return
	}
	enchantID, err := strconv.ParseUint(fields[idx], 10, 32)
	if err != nil || enchantID == 0 {
		return
	}
	enchant, found, err := s.server.Data.SpellItemEnchantment(uint32(enchantID))
	if err != nil || !found {
		return
	}
	if enchant.ConditionID != 0 || uint32(s.player.Level) < enchant.MinLevel ||
		(enchant.RequiredSkillID > 0 &&
			s.playerSkillTotalValue(enchant.RequiredSkillID) < int32(enchant.RequiredSkillRank)) {
		return
	}
	var prismatic wotlk.SpellItemEnchantmentEntry
	prismaticFound := false
	if len(fields) > 18 {
		if prismaticID, err := strconv.ParseUint(fields[18], 10, 32); err == nil && prismaticID != 0 {
			prismatic, prismaticFound, _ = s.server.Data.SpellItemEnchantment(uint32(prismaticID))
		}
	}
	if slot >= 2 && slot <= 4 && sockColors[slot-2] == 0 {
		if !prismaticFound || (prismatic.RequiredSkillID > 0 &&
			s.playerSkillTotalValue(prismatic.RequiredSkillID) < int32(prismatic.RequiredSkillRank)) {
			return
		}
	}
	suffixBasePoints := int32(0)
	if randomPropertyID < 0 {
		if suffix, found, err := s.server.Data.ItemRandomSuffix(uint32(-randomPropertyID)); err == nil && found {
			if factor := ResolveItemSuffixFactor(s.server.Data, uint32(itemLevel), uint32(quality), uint32(invType), uint32(randomSuffix)); factor != 0 {
				for k, ench := range suffix.Enchantment {
					if ench == uint32(enchantID) {
						suffixBasePoints = int32(suffix.AllocationPct[k] * factor / 10000)
						break
					}
				}
			}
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
			if suffixBasePoints != 0 {
				basePoints = map[int]int32{0: suffixBasePoints, 1: suffixBasePoints, 2: suffixBasePoints}
			}
			s.castSpellDirectWithOverrides(ctx, spellID, s.playerGUID, false, basePoints, uint64(dbItemGUID), nil, 0)
		} else {
			s.removeAurasDueToItemSpell(spellID, uint64(dbItemGUID))
		}
	}
}

// removeArenaEnchantments mirrors Player::RemoveArenaEnchantments
// (Player.cpp:13833-13878) for one slot: equipped items lose the slot's
// enchantment unless it is arena-allowed (poisons and DK runes,
// SpellMgr::IsArenaAllowedEnchancment), and so do the items carried in the
// backpack and bags. The equipped leg runs ApplyEnchantment(item, slot, false,
// false) — the stat mods re-derive from the column and the EQUIP_SPELL auras
// shed slot-scoped — then ClearEnchantment zeroes the whole triple. The
// equipped leg only touches entries with a tracked duration: C++ iterates the
// m_enchantDuration list, and a 0-duration temp enchant is never listed
// (AddEnchantmentDuration, Player.cpp:13879-13899). The inventory legs strip
// on the enchantment id alone. Bank, buyback and keyring items are untouched,
// matching C++'s inventory+bags-only loops.
func (s *session) removeArenaEnchantments(ctx context.Context, slot uint32) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	if slot >= 12 {
		return
	}
	db := s.server.CharactersStore.DB
	rows, err := db.QueryContext(ctx, `SELECT ci.item, ci.bag, ci.slot, ii.itemEntry, COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND COALESCE(ii.enchantments, '') <> ''`, s.playerGUID)
	if err != nil {
		return
	}
	type arenaItem struct {
		guid, bag, slot, entry int64
		raw                    string
	}
	items := make([]arenaItem, 0)
	for rows.Next() {
		var item arenaItem
		if rows.Scan(&item.guid, &item.bag, &item.slot, &item.entry, &item.raw) == nil && item.guid != 0 {
			items = append(items, item)
		}
	}
	rows.Close()
	// C++ iterates the inventory bags only (Player.cpp:13871-13877) — a bag
	// GUID here is an inventory-bag container (bag 0, slots 19..22), not a
	// bank bag (slots 67..73), so bank-bag contents keep their enchantments.
	inventoryBags := make(map[int64]bool)
	if bagRows, err := db.QueryContext(ctx, `SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= 19 AND slot < 23`, s.playerGUID); err == nil {
		for bagRows.Next() {
			var bagGUID int64
			if bagRows.Scan(&bagGUID) == nil && bagGUID != 0 {
				inventoryBags[bagGUID] = true
			}
		}
		bagRows.Close()
	}
	base := int(slot * 3)
	equippedChanged, changed := false, false
	for _, item := range items {
		fields := strings.Fields(item.raw)
		if base+2 >= len(fields) {
			continue
		}
		enchantID, err := strconv.ParseUint(fields[base], 10, 32)
		if err != nil || enchantID == 0 {
			continue
		}
		allowed, err := s.server.Data.IsArenaAllowedEnchantment(uint32(enchantID))
		if err != nil || allowed {
			continue
		}
		equipped := item.bag == 0 && uint8(item.slot) < equipSlotEnd
		inInventory := (item.bag == 0 && uint8(item.slot) >= bagSlotStart && uint8(item.slot) <= bagSlotEnd) || inventoryBags[item.bag]
		if equipped {
			duration, _ := strconv.ParseUint(fields[base+1], 10, 32)
			if duration == 0 {
				continue
			}
			s.applyEnchantEquipSpellSlot(ctx, item.guid, uint32(item.entry), int(slot), false)
			equippedChanged = true
		} else if !inInventory {
			continue
		}
		fields[base], fields[base+1], fields[base+2] = "0", "0", "0"
		parts := make([]string, 36)
		for i := 0; i < 36; i++ {
			if i < len(fields) {
				parts[i] = fields[i]
			} else {
				parts[i] = "0"
			}
		}
		_, _ = db.ExecContext(ctx, `UPDATE item_instance SET enchantments = ? WHERE guid = ?`, strings.Join(parts, " "), item.guid)
		changed = true
	}
	if equippedChanged {
		s.syncEquipmentCache(ctx)
	}
	if changed {
		_ = s.sendInventoryItems(ctx)
	}
	if equippedChanged {
		s.sendPlayerUpdate()
	}
}

// updateSkillEnchantments mirrors Player::UpdateSkillEnchantments
// (Player.cpp:14273-14316): when a skill's pure value crosses an equipped
// enchantment's RequiredSkillRank, the enchantment flips — apply on crossing
// up, remove on crossing down — for the enchantment's own skill and, for gems
// in prismatic sockets, for the prismatic enchantment's skill. The
// EQUIP_SPELL leg flips slot-scoped through applyEnchantEquipSpellSlot; the
// stat/resistance legs re-derive from the column, so the caller re-runs
// syncEquipmentCache after the value is final when this returns true. The
// skill gate inside the slot helper reads the CURRENT skill value, so callers
// run the remove arm before lowering the value and the apply arm after
// raising it, exactly like Player::SetSkill (Player.cpp:6130-6140). Only
// equipped items flip — ApplyEnchantment returns early for anything unequipped
// (Player.cpp:13912). A slot flipped by both the gem arm and the prismatic arm
// flips once (both arms agree on direction; the C++ double-ApplyEnchantment
// would double-apply stat mods). The C++ `if (!Enchant) return;` early abort
// on a missing enchantment entry is not mirrored: Go continues past it, since
// a bogus id in the column cannot arise from any DBC-backed write.
func (s *session) updateSkillEnchantments(ctx context.Context, skillID uint16, currValue, newValue uint16) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return false
	}
	if currValue == newValue {
		return false
	}
	db := s.server.CharactersStore.DB
	rows, err := db.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ? AND COALESCE(ii.enchantments, '') <> ''`,
		s.playerGUID, equipSlotEnd)
	if err != nil {
		return false
	}
	type equippedItem struct {
		guid, entry int64
		raw         string
		sockColors  [3]int64
	}
	items := make([]equippedItem, 0)
	for rows.Next() {
		var item equippedItem
		if rows.Scan(&item.guid, &item.entry, &item.raw) == nil && item.guid != 0 {
			items = append(items, item)
		}
	}
	rows.Close()
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		for index := range items {
			colors := &items[index].sockColors
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(socketColor_1, 0), COALESCE(socketColor_2, 0), COALESCE(socketColor_3, 0) FROM item_template WHERE entry = ?", items[index].entry).Scan(&colors[0], &colors[1], &colors[2])
		}
	}
	crossed := func(rank uint16) (bool, bool) {
		if currValue < rank && newValue >= rank {
			return true, true
		}
		if newValue < rank && currValue >= rank {
			return true, false
		}
		return false, false
	}
	flipped := false
	for _, item := range items {
		fields := strings.Fields(item.raw)
		var prismatic wotlk.SpellItemEnchantmentEntry
		prismaticFound := false
		if len(fields) > 18 {
			if prismaticID, err := strconv.ParseUint(fields[18], 10, 32); err == nil && prismaticID != 0 {
				prismatic, prismaticFound, _ = s.server.Data.SpellItemEnchantment(uint32(prismaticID))
			}
		}
		flippedSlots := make(map[int]bool)
		for slot := 0; slot < 12; slot++ {
			idx := slot * 3
			if idx >= len(fields) {
				continue
			}
			enchantID, err := strconv.ParseUint(fields[idx], 10, 32)
			if err != nil || enchantID == 0 {
				continue
			}
			enchant, found, err := s.server.Data.SpellItemEnchantment(uint32(enchantID))
			if err != nil || !found {
				continue
			}
			apply, flip := false, false
			if uint32(enchant.RequiredSkillID) == uint32(skillID) {
				if hit, dir := crossed(uint16(enchant.RequiredSkillRank)); hit {
					flip, apply = true, dir
				}
			}
			if !flip && slot >= 2 && slot <= 4 && item.sockColors[slot-2] == 0 && prismaticFound &&
				uint32(prismatic.RequiredSkillID) == uint32(skillID) {
				if hit, dir := crossed(uint16(prismatic.RequiredSkillRank)); hit {
					flip, apply = true, dir
				}
			}
			if !flip || flippedSlots[slot] {
				continue
			}
			flippedSlots[slot] = true
			flipped = true
			s.applyEnchantEquipSpellSlot(ctx, item.guid, uint32(item.entry), slot, apply)
		}
	}
	return flipped
}

// updateEnchantTimes mirrors Player::UpdateEnchantTime as driven by
// Player::Update (Player.cpp:1315, 13770-13792): while online, every carried
// item's enchantment durations tick down and slots crossing zero lose their
// enchantment — ApplyEnchantment(item, slot, false) then
// ClearEnchantment(slot) (Player.cpp:13782-13787). C++ keeps the durations
// in the m_enchantDuration list (populated by AddEnchantmentDurations,
// Player.cpp:13794-13806); Go keeps them in the item_instance enchantments
// column (slot*3+1, milliseconds, like the temp-enchant writes), so the tick
// reads the column directly and AddEnchantmentDurations needs no list.
// C++ ticks in milliseconds per Player::Update; Go ticks in whole seconds
// like the item-duration sweep above.
func (s *Server) updateEnchantTimes(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	now := time.Now()
	if !s.lastEnchantTimeTick.IsZero() && now.Sub(s.lastEnchantTimeTick) < time.Second {
		return
	}
	elapsed := int64(1)
	if !s.lastEnchantTimeTick.IsZero() {
		elapsed = int64(now.Sub(s.lastEnchantTimeTick).Seconds())
	}
	s.lastEnchantTimeTick = now
	if elapsed <= 0 {
		return
	}
	s.sessionsMu.RLock()
	var loaded []*session
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil {
			loaded = append(loaded, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range loaded {
		sess.tickEnchantTimes(ctx, elapsed*1000)
	}
}

// tickEnchantTimes decrements one online player's enchantment durations by
// elapsedMs and expires the slots that crossed zero. A slot with no
// enchantment id or no duration is not tracked (the C++ stale-entry arm,
// Player.cpp:13776-13779, cannot arise — the id and duration live in the
// same triple). Expiry mirrors the cancel-temp-enchant arm
// (ItemHandler.cpp:1162-1166): the slot triple is zeroed and the equipped
// stat mods re-derived; the C++ ApplyEnchantment EQUIP_SPELL remove arm
// (Player.cpp:13977-14000) sheds the enchant's equip-spell auras for
// equipped items, and the expiry tail mirrors tickItemDurations above.
// Charges are preserved on a plain decrement (C++ SetEnchantmentDuration
// touches duration only); only an expired slot zeroes the whole triple,
// matching Item::ClearEnchantment (Item.cpp:876-884).
func (s *session) tickEnchantTimes(ctx context.Context, elapsedMs int64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	db := s.server.CharactersStore.DB
	rows, err := db.QueryContext(ctx, `SELECT ci.item, ci.bag, ci.slot, COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND COALESCE(ii.enchantments, '') <> ''`, s.playerGUID)
	if err != nil {
		return
	}
	type enchantedItem struct {
		guid, bag, slot int64
		raw             string
	}
	items := make([]enchantedItem, 0)
	for rows.Next() {
		var item enchantedItem
		if rows.Scan(&item.guid, &item.bag, &item.slot, &item.raw) == nil && item.guid != 0 {
			items = append(items, item)
		}
	}
	rows.Close()
	expired := false
	for _, item := range items {
		var fields [36]uint32
		for i, f := range strings.Fields(item.raw) {
			if i >= 36 {
				break
			}
			if v, err := strconv.ParseUint(f, 10, 32); err == nil {
				fields[i] = uint32(v)
			}
		}
		equipped := item.bag == 0 && uint8(item.slot) < equipSlotEnd
		changed := false
		for slot := 0; slot < 12; slot++ {
			base := slot * 3
			enchantID, duration := fields[base], fields[base+1]
			if enchantID == 0 || duration == 0 {
				continue
			}
			if int64(duration) <= elapsedMs {
				if equipped && s.server.Data != nil {
					if enchant, found, derr := s.server.Data.SpellItemEnchantment(enchantID); derr == nil && found {
						for i, effect := range enchant.Effects {
							if effect != itemEnchantmentTypeEquipSpell || enchant.EffectArg[i] == 0 {
								continue
							}
							s.removeAurasDueToItemSpell(enchant.EffectArg[i], uint64(item.guid))
						}
					}
				}
				fields[base], fields[base+1], fields[base+2] = 0, 0, 0
				changed = true
				expired = true
				continue
			}
			fields[base+1] = duration - uint32(elapsedMs)
			changed = true
		}
		if !changed {
			continue
		}
		parts := make([]string, 36)
		for i := 0; i < 36; i++ {
			parts[i] = strconv.FormatUint(uint64(fields[i]), 10)
		}
		_, _ = db.ExecContext(ctx, `UPDATE item_instance SET enchantments = ? WHERE guid = ?`, strings.Join(parts, " "), item.guid)
	}
	if expired {
		s.syncEquipmentCache(ctx)
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}
}
