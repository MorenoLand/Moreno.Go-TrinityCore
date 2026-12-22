package world

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Reference: SharedDefines.h:3601 (enum TradeStatus)
const (
	tradeStatusBusy          uint32 = 0
	tradeStatusBeginTrade    uint32 = 1
	tradeStatusOpenWindow    uint32 = 2
	tradeStatusTradeCanceled uint32 = 3
	tradeStatusTradeAccept   uint32 = 4
	tradeStatusBusy2         uint32 = 5
	tradeStatusNoTarget      uint32 = 6
	tradeStatusBackToTrade   uint32 = 7
	tradeStatusTradeComplete uint32 = 8
	tradeStatusTradeRejected uint32 = 9
	tradeStatusTargetTooFar  uint32 = 10
	tradeStatusWrongFaction  uint32 = 11
	tradeStatusCloseWindow   uint32 = 12
	tradeStatusIgnoreYou     uint32 = 14
	tradeStatusYouStunned    uint32 = 15
	tradeStatusTargetStunned uint32 = 16
	tradeStatusYouDead       uint32 = 17
	tradeStatusTargetDead    uint32 = 18
	tradeStatusYouLogout     uint32 = 19
	tradeStatusTargetLogout  uint32 = 20
	tradeStatusTrialAccount  uint32 = 21
	tradeStatusWrongRealm    uint32 = 22
	tradeStatusNotOnTaplist  uint32 = 23

	tradeSlotCount       = 7
	tradeSlotTradedCount = 6
	tradeSlotNonTraded   = 6
	// TRADE_DISTANCE (ObjectDefines.h:27) — 11.11f. Compared in 2D
	// (IsWithinDistInMap(..., false), Object.cpp:1166).
	tradeDistance = float64(float32(11.11))
)

type tradeSlotItem struct {
	ItemGUID         uint64
	ItemEntry        uint32
	DisplayID        uint32
	StackCount       uint32
	EnchantID        uint32
	GemSocketIDs     [3]uint32
	GiftCreatorGUID  uint64
	CreatorGUID      uint64
	Wrapped          bool
	RandomPropertyID uint32
	// Charges is uint32(item->GetSpellCharges()) for spell slot 0
	// (Item.h:159, default index), written by SendUpdateTrade
	// (TradeHandler.cpp:102).
	Charges       uint32
	Durability    uint32
	MaxDurability uint32
	LockID        uint32
}

type playerTradeState struct {
	Partner  *session
	Money    uint32
	Items    map[uint8]tradeSlotItem
	Accepted bool
	// Deferred-spell trade state (TradeData::_spell/_spellCastItem/
	// _acceptProccess, TradeData.h): an enchant cast on the trade window's
	// non-traded slot is stored here and applied when the trade executes.
	SpellID           uint32
	SpellCastItemGUID uint64
	// InAcceptProcess mirrors TradeData::_acceptProccess (TradeData.h:60-62):
	// true while both sides have accepted and the trade is executing.
	// InTradeItems mirrors Item::mb_in_trade (Item.h:107-108, 215) for the
	// traded items snapshotted at setAcceptTradeMode: while set, inventory-
	// counting paths must skip these items (Player::HasItemCount,
	// Player::DestroyItemCount, Player::CanStoreItems skip IsInTrade items).
	InAcceptProcess bool
	InTradeItems    map[uint64]bool
}

// setTradeSpell mirrors TradeData::SetSpell (TradeData.cpp:80-94): no-op when
// the stored spell is unchanged; otherwise stores the spell, un-accepts both
// sides, and pushes the extended trade update to both clients (Update(true)
// + Update(false)).
func (s *session) setTradeSpell(spellID uint32, castItemGUID uint64) {
	if s.trade == nil {
		return
	}
	if s.trade.SpellID == spellID && s.trade.SpellCastItemGUID == castItemGUID {
		return
	}
	s.trade.SpellID = spellID
	s.trade.SpellCastItemGUID = castItemGUID
	// Reference: TradeData::SetAccepted (TradeData.cpp:122-133) sends
	// TRADE_STATUS_BACK_TO_TRADE unconditionally — even when the side was
	// never accepted. TradeData::SetSpell runs it on both sides before the
	// two extended updates.
	s.trade.Accepted = false
	_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	if s.trade.Partner != nil && s.trade.Partner.trade != nil {
		s.trade.Partner.trade.Accepted = false
		_ = s.trade.Partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		// Reference: TradeData::SetSpell (TradeData.cpp:91-92) runs
		// Update(true) before Update(false): the trader's session receives
		// the extended update carrying the owner's data first, then the
		// owner's own session receives the own-data view.
		s.trade.Partner.sendTradeStatusExtended(true)
		s.sendTradeStatusExtended(false)
	}
}

// itemInTrade reports whether guid carries Item::mb_in_trade
// (Item.h:107-108, 215) according to the server-guarded mirror.
// The mirror exists because playerTradeState is session-goroutine
// owned while Lua item methods can run on any goroutine:
// setAcceptTradeMode, clearAcceptTradeMode and cancelTrade maintain
// it alongside InTradeItems, so a Lua read never touches the session
// map. GUIDs are probed in raw, high and low forms, the same three
// forms sessionLuaItem probes item_instance with, because trade-slot
// GUIDs and Lua GUID arguments may differ in the 0x4000 high bits.
func (srv *Server) itemInTrade(guid uint64) bool {
	if srv == nil {
		return false
	}
	srv.tradeInTradeMu.Lock()
	defer srv.tradeInTradeMu.Unlock()
	high := uint64(0x4000) << 48
	return srv.tradeInTrade[guid] || srv.tradeInTrade[guid|high] || srv.tradeInTrade[guid&^high]
}

func (srv *Server) addTradeInTrade(guid uint64) {
	if srv == nil {
		return
	}
	srv.tradeInTradeMu.Lock()
	if srv.tradeInTrade == nil {
		srv.tradeInTrade = make(map[uint64]bool)
	}
	srv.tradeInTrade[guid] = true
	srv.tradeInTradeMu.Unlock()
}

func (srv *Server) removeTradeInTrade(guid uint64) {
	if srv == nil {
		return
	}
	srv.tradeInTradeMu.Lock()
	high := uint64(0x4000) << 48
	delete(srv.tradeInTrade, guid)
	delete(srv.tradeInTrade, guid|high)
	delete(srv.tradeInTrade, guid&^high)
	srv.tradeInTradeMu.Unlock()
}

// setAcceptTradeMode mirrors the static setAcceptTradeMode
// (TradeHandler.cpp:209-233): both trades enter the accept process
// (TradeData::SetInAcceptProcess(true)) and the six traded items of each
// side are snapshotted and flagged in-trade (Item::SetInTrade).
func setAcceptTradeMode(my, partner *session) {
	for _, st := range []*session{my, partner} {
		if st == nil || st.trade == nil {
			continue
		}
		st.trade.InAcceptProcess = true
		st.trade.InTradeItems = make(map[uint64]bool)
		for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
			if it, ok := st.trade.Items[slot]; ok && it.ItemGUID != 0 {
				st.trade.InTradeItems[it.ItemGUID] = true
				if st.server != nil {
					st.server.addTradeInTrade(it.ItemGUID)
				}
			}
		}
	}
}

// clearAcceptTradeMode mirrors the two clearAcceptTradeMode overloads
// (TradeHandler.cpp:234-248): both trades leave the accept process
// (TradeData::SetInAcceptProcess(false)) and the in-trade item flags are
// cleared (Item::SetInTrade(false)).
func clearAcceptTradeMode(my, partner *session) {
	for _, st := range []*session{my, partner} {
		if st == nil || st.trade == nil {
			continue
		}
		st.trade.InAcceptProcess = false
		if st.server != nil {
			for guid := range st.trade.InTradeItems {
				st.server.removeTradeInTrade(guid)
			}
		}
		st.trade.InTradeItems = nil
	}
}

// tradeSpellStillCastable mirrors the deferred-spell guard block in
// HandleAcceptTradeOpcode (TradeHandler.cpp:364-392): the stored spell ID
// must resolve to a spell entry (sSpellMgr->GetSpellInfo), the trade
// target's non-traded slot item must still be present (his_trade->GetItem
// (TRADE_SLOT_NONTRADED) for the acceptor's spell; my_trade's for the
// partner's — caller passes the target session accordingly), and a stored
// cast-item GUID must still resolve in the caster's inventory (TradeData::
// GetSpellCastItem = GetItemByGuid(_spellCastItem)). The CheckCast(true)
// re-validation that follows the guard block (TradeHandler.cpp:380-401)
// is skipped under TRIGGERED_FULL_MASK for the death, cooldown, GCD,
// battleground, shapeshift, aura-state, vehicle, power, caster-aura and
// dispel gates (Spell.cpp:5174-5555, SpellDefines.h:134-153) — but NOT for
// the reagent arm: Spell::CheckItems (Spell.cpp:5489) runs for every
// non-passive spell regardless of triggered flags, and its non-owned-item
// arm (Spell.cpp:6784-6790) forces the reagent check because the deferred
// spell's item target is the trader's non-traded item (SetTradeItemTarget/
// Update, Spell.cpp:337-344/460-474), whose owner is never the caster.
// The strict-only gates add nothing fireable for enchant spells;
// CheckExplicitTarget passes trivially (enchant ExplicitTargetMask = 0,
// SpellInfo.cpp:1782-1797); and the trade-slot check's only fireable term
// (m_CastItem -> SPELL_FAILED_ITEM_ENCHANT_TRADE_WINDOW,
// Spell.cpp:6167-6171) is unreachable at accept because CheckCast(false)
// already rejected any cast-item trade enchant at cast time — so a
// deferred spell always has a null cast item here, the slot sentinel is
// always TRADE_SLOT_NONTRADED (SetTradeItemTarget/Update,
// Spell.cpp:337-344/460-474), and the ITEM_ALREADY_ENCHANTED term is
// gated on !IsTriggered().
func (caster *session) tradeSpellStillCastable(ctx context.Context, target *session) bool {
	if caster.trade == nil || target.trade == nil {
		return false
	}
	if caster.server == nil || caster.server.Data == nil {
		return false
	}
	spell, found, err := caster.server.Data.Spell(caster.trade.SpellID)
	if err != nil || !found {
		return false
	}
	if _, ok := target.trade.Items[tradeSlotNonTraded]; !ok {
		return false
	}
	castItemEntry := tradeCastItemEntry(ctx, caster, caster.trade.SpellCastItemGUID)
	if castItemGUID := caster.trade.SpellCastItemGUID; castItemGUID != 0 {
		cdb := caster.server.CharactersStore.DB
		if cdb == nil {
			return false
		}
		var one int64
		if err := cdb.QueryRowContext(ctx, "SELECT 1 FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1", caster.playerGUID, castItemGUID).Scan(&one); err != nil {
			return false
		}
	}
	// Spell::CheckItems reagent arm (Spell.cpp:6777-6818) inside the
	// CheckCast(true) re-validation at accept (TradeHandler.cpp:380-401):
	// CheckItems runs for every non-passive spell even under
	// TRIGGERED_FULL_MASK, and the deferred spell's item target is the
	// trader's non-traded item, whose owner is never the caster — so the
	// non-owned-item arm forces the reagent check (checkReagents = true).
	// Without it a player who spent the reagents after casting the
	// enchant could still accept the trade and get the enchant for free.
	// hasSpellReagents carries the cast-item-as-reagent arm and the
	// CanNoReagentCast skip (Spell.cpp:6793-6808, 5053-5055); the
	// ITEM_FLAG_NO_REAGENT_COST outer guard rides takeSpellReagents'
	// twin in hasSpellReagents' callers, and a deferred spell never
	// carries a NO_REAGENT_COST cast item (TradeHandler.cpp:382 sets
	// m_CastItem only from the trade's stored cast item, which the
	// trade-slot check rejects at cast time).
	if !caster.hasSpellReagents(ctx, spell, caster.trade.SpellCastItemGUID, castItemEntry) {
		return false
	}
	return true
}

// tradeCastItemEntry resolves the entry of a deferred trade spell's cast
// item from its instance GUID (item_instance.itemEntry), for the
// cast-item-as-reagent arm of hasSpellReagents / takeSpellReagents.
// Returns 0 when there is no cast item or the row cannot be read.
func tradeCastItemEntry(ctx context.Context, caster *session, castItemGUID uint64) uint32 {
	if caster == nil || caster.server == nil || caster.server.CharactersStore == nil || caster.server.CharactersStore.DB == nil || castItemGUID == 0 {
		return 0
	}
	var entry uint32
	_ = caster.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT itemEntry FROM item_instance WHERE guid = ? LIMIT 1`, castItemGUID).Scan(&entry)
	return entry
}

// takeDeferredTradeSpellReagents mirrors the Spell::_cast else branch
// (Spell.cpp:3459-3463) for the deferred trade spell's prepare at trade
// execute (TradeHandler.cpp:522-526): the spell runs under
// TRIGGERED_FULL_MASK, so the cost gate skips power and reagents — but the
// item target is the partner's non-traded item, whose owner is never the
// caster, so TakeReagents still runs. The hasSpellReagents gate is the
// CheckCast(false) twin that runs first in _cast (Spell.cpp:3349): if the
// reagents are gone the C++ spell fizzles without taking anything, so a
// failed check takes nothing here either. Called after the trade
// persistence succeeds and before clearAcceptTradeMode, matching the C++
// order (prepare runs after the item moves, before the accept-process
// cleanup at TradeHandler.cpp:529).
func (caster *session) takeDeferredTradeSpellReagents(ctx context.Context) {
	if caster == nil || caster.trade == nil || caster.trade.SpellID == 0 || caster.server == nil || caster.server.Data == nil {
		return
	}
	spell, found, err := caster.server.Data.Spell(caster.trade.SpellID)
	if err != nil || !found {
		return
	}
	castItemEntry := tradeCastItemEntry(ctx, caster, caster.trade.SpellCastItemGUID)
	if !caster.hasSpellReagents(ctx, spell, caster.trade.SpellCastItemGUID, castItemEntry) {
		return
	}
	caster.takeSpellReagents(ctx, spell, caster.trade.SpellCastItemGUID, castItemEntry)
}

// applyDeferredTradeEnchant mirrors the my_spell/his_spell->prepare at trade
// execute (TradeHandler.cpp:524-526) for the representable slices:
// SPELL_EFFECT_ENCHANT_ITEM (53, Spell::EffectEnchantItemPerm, SpellEffects.
// cpp:2704) writes the effect's MiscValue enchant ID into the target item's
// PERM_ENCHANTMENT_SLOT (ItemDefines.h:146: slot 0, index 0 of the 36-int
// enchantments column; duration/charges triplets zeroed like
// Item::SetEnchantment(slot, id, 0, 0, caster));
// SPELL_EFFECT_ENCHANT_ITEM_TEMPORARY (54, Spell::EffectEnchantItemTmp,
// SpellEffects.cpp:2832: enchant_id = Effects[effIndex].MiscValue,
// sSpellItemEnchantmentStore.LookupEntry, Item::SetEnchantment(TEMP_
// ENCHANTMENT_SLOT, enchant_id, duration * 1000, 0, casterGUID)) writes into
// TEMP_ENCHANTMENT_SLOT (ItemDefines.h:147: slot 1, index 3 of the column)
// with the C++ duration selection (SpellEffects.cpp:2913-2945) in
// milliseconds; SPELL_EFFECT_ENCHANT_ITEM_PRISMATIC (156,
// Spell::EffectEnchantItemPrismatic, SpellEffects.cpp:2768:
// Item::SetEnchantment(PRISMATIC_ENCHANTMENT_SLOT, enchantId, 0, 0, caster))
// writes into PRISMATIC_ENCHANTMENT_SLOT (ItemDefines.h:152: slot 6, index
// 18), only when the enchant entry carries an ITEM_ENCHANTMENT_TYPE_
// PRISMATIC_SOCKET (=8, DBCEnums.h) effect (SpellEffects.cpp:2788-2804).
// Both handlers carry the "item can be in trade slot and have owner diff.
// from caster" comment (SpellEffects.cpp:2908/2843), so the trade-window
// flow is evidenced for 54 and 156, not just 53. The spell target is the
// other party's non-traded slot item (SpellCastTargets::Update,
// Spell.cpp:470-474: the trade-item target resolves from the trader's
// TradeData), so the caller passes the target session the same way as
// tradeSpellStillCastable. Each enchant entry is validated against the DBC
// (sSpellItemEnchantmentStore.LookupEntry). Stat application for an equipped
// target is covered by the syncEquipmentCache calls later in completeTrade,
// which read the enchantment column.
// deferredTradeEnchantWrite describes one enchant-slot write for a
// deferred trade spell: enchant ID into slot, duration in milliseconds,
// charges zeroed like Item::SetEnchantment(slot, id, 0, 0, caster).
type deferredTradeEnchantWrite struct {
	slot     uint32
	enchant  uint32
	duration uint32
}

// deferredTradeEnchantPlan computes the deferred-spell enchant writes for
// the trade-execute path (TradeHandler.cpp:524-526) without touching the
// persistence transaction: the enchantment-column read runs against the
// characters store directly, so the plan is computable in completeTrade's
// in-memory phase while the UPDATE rides inside the retryable persistence
// closure. It returns an empty encString (and nil writes) when the
// deferred spell carries no enchant effects or the read fails, in which
// case the caller skips both the UPDATE and the log packets — the same
// silent return the old tx-scoped function had.
func (caster *session) deferredTradeEnchantPlan(ctx context.Context, target *session) (itemGUID uint64, itemEntry uint32, encString string, writes []deferredTradeEnchantWrite, oldEnchantIDs, oldEnchantDurations, oldEnchantCharges map[uint32]uint32) {
	if caster.trade == nil || target.trade == nil || caster.trade.SpellID == 0 {
		return 0, 0, "", nil, nil, nil, nil
	}
	if caster.server == nil || caster.server.Data == nil {
		return 0, 0, "", nil, nil, nil, nil
	}
	item, ok := target.trade.Items[tradeSlotNonTraded]
	if !ok {
		return 0, 0, "", nil, nil, nil, nil
	}
	spell, found, err := caster.server.Data.Spell(caster.trade.SpellID)
	if err != nil || !found {
		return 0, 0, "", nil, nil, nil, nil
	}
	for _, eff := range spell.Effects {
		if eff.MiscValue <= 0 {
			continue
		}
		enchantID := uint32(eff.MiscValue)
		entry, ok, err := caster.server.Data.SpellItemEnchantment(enchantID)
		if err != nil || !ok {
			continue
		}
		switch eff.Effect {
		case 53: // SPELL_EFFECT_ENCHANT_ITEM
			writes = append(writes, deferredTradeEnchantWrite{slot: 0, enchant: enchantID})
		case 54: // SPELL_EFFECT_ENCHANT_ITEM_TEMPORARY
			// Rockbiter Weapon (SpellEffects.cpp:2843-2871): C++ enchants the
			// caster's own weapons via triggered spells and returns without
			// touching the item target, so a deferred Rockbiter writes
			// nothing to the trade item.
			if spell.SpellFamilyName == spellFamilyShaman && spell.SpellFamilyFlags[0]&0x400000 != 0 {
				continue
			}
			writes = append(writes, deferredTradeEnchantWrite{slot: 1, enchant: enchantID, duration: tempTradeEnchantDurationMs(spell)})
		case 156: // SPELL_EFFECT_ENCHANT_ITEM_PRISMATIC
			for _, e := range entry.Effects {
				if e == 8 { // ITEM_ENCHANTMENT_TYPE_PRISMATIC_SOCKET
					writes = append(writes, deferredTradeEnchantWrite{slot: 6, enchant: enchantID})
					break
				}
			}
		}
	}
	if len(writes) == 0 {
		return 0, 0, "", nil, nil, nil, nil
	}
	cdb := caster.server.CharactersStore
	if cdb == nil || cdb.DB == nil {
		return 0, 0, "", nil, nil, nil, nil
	}
	var encStr sql.NullString
	if err := cdb.DB.QueryRowContext(ctx, "SELECT enchantments FROM item_instance WHERE guid = ? LIMIT 1", item.ItemGUID).Scan(&encStr); err != nil {
		return 0, 0, "", nil, nil, nil, nil
	}
	fields := strings.Fields(encStr.String)
	var enchants [36]uint32
	for i := 0; i < len(fields) && i < 36; i++ {
		if val, err := strconv.ParseUint(fields[i], 10, 32); err == nil {
			enchants[i] = uint32(val)
		}
	}
	// Pre-write triples for the SMSG_ENCHANTMENTLOG pair below — the
	// Item::SetEnchantment identical-write early return (Item.cpp:838-839)
	// logs nothing when id, duration and charges are unchanged.
	oldEnchantIDs = make(map[uint32]uint32, len(writes))
	oldEnchantDurations = make(map[uint32]uint32, len(writes))
	oldEnchantCharges = make(map[uint32]uint32, len(writes))
	for _, w := range writes {
		oldEnchantIDs[w.slot] = enchants[w.slot*3]
		oldEnchantDurations[w.slot] = enchants[w.slot*3+1]
		oldEnchantCharges[w.slot] = enchants[w.slot*3+2]
	}
	for _, w := range writes {
		base := w.slot * 3
		enchants[base] = w.enchant
		enchants[base+1] = w.duration
		enchants[base+2] = 0
	}
	encParts := make([]string, 36)
	for i := 0; i < 36; i++ {
		encParts[i] = strconv.FormatUint(uint64(enchants[i]), 10)
	}
	return item.ItemGUID, item.ItemEntry, strings.Join(encParts, " "), writes, oldEnchantIDs, oldEnchantDurations, oldEnchantCharges
}

// sendDeferredTradeEnchantLogs fires the SetEnchantment log pair
// (Item.cpp:842-848) and the temp-enchant SMSG_ITEM_ENCHANT_TIME_UPDATE
// (Player::AddEnchantmentDuration, Player.cpp:13879-13899) for a deferred
// trade enchant, through the item owner's session exactly like the
// direct-cast arms. It runs in completeTrade's in-memory phase, not inside
// the persistence transaction, so a deadlock retry cannot double-send it.
func (caster *session) sendDeferredTradeEnchantLogs(target *session, itemGUID uint64, itemEntry uint32, writes []deferredTradeEnchantWrite, oldEnchantIDs, oldEnchantDurations, oldEnchantCharges map[uint32]uint32) {
	for _, w := range writes {
		// Item::SetEnchantment identical-write early return (Item.cpp:835):
		// same id, duration and charges writes nothing and logs nothing.
		if oldEnchantIDs[w.slot] != w.enchant || oldEnchantDurations[w.slot] != w.duration || oldEnchantCharges[w.slot] != 0 {
			if oldID := oldEnchantIDs[w.slot]; oldID != 0 {
				target.sendEnchantmentLog(target.playerGUID, 0, itemEntry, oldID)
			}
			if w.enchant != 0 {
				target.sendEnchantmentLog(target.playerGUID, caster.playerGUID, itemEntry, w.enchant)
			}
			if w.slot == 1 && w.duration > 0 {
				target.sendItemEnchantTimeUpdate(target.playerGUID, itemGUID|(uint64(0x4000)<<48), 1, w.duration/1000)
			}
		}
	}
}

// tempTradeEnchantDurationMs mirrors the duration selection in
// Spell::EffectEnchantItemTmp (SpellEffects.cpp:2913-2945), converted to
// milliseconds the way C++ passes duration * 1000 to Item::SetEnchantment.
// The shaman Rockbiter special-case (SpellFamilyName == SHAMAN and
// SpellFamilyFlags[0] & 0x400000) has no model here: it enchants the
// caster's own equipped weapons via triggered spells and returns without
// touching the item target, so a deferred Rockbiter never writes to the
// trade item in C++ either.
func tempTradeEnchantDurationMs(spell wotlk.Spell) uint32 {
	var seconds uint32
	switch {
	case spell.ID == 38615:
		seconds = 1800
	case spell.SpellFamilyName == spellFamilyRogue:
		seconds = 3600
	case spell.SpellFamilyName == spellFamilyShaman:
		seconds = 1800
	case spell.SpellVisual[0] == 215:
		seconds = 1800
	case spell.SpellVisual[0] == 563 && spell.ID != 64401:
		seconds = 600
	case spell.SpellVisual[0] == 0:
		seconds = 1800
	case spell.ID == 29702:
		seconds = 300
	case spell.ID == 37360:
		seconds = 300
	default:
		seconds = 3600
	}
	return seconds * 1000
}

// sendTradeStatus sends SMSG_TRADE_STATUS (0x120) with matching TrinityCore structure.
// Reference: WorldSession::SendTradeStatus (TradeHandler.cpp:34).
func (s *session) sendTradeStatus(status uint32, traderGUID uint64, result uint32, isTargetResult uint8, itemLimitCategory uint32, slot uint8) error {
	buf := protocol.NewBuffer(16)
	buf.WriteU32(status)
	switch status {
	case tradeStatusBeginTrade:
		buf.WriteU64(traderGUID)
	case tradeStatusOpenWindow:
		buf.WriteU32(0) // tradeID
	case tradeStatusCloseWindow:
		buf.WriteU32(result)
		buf.WriteU8(isTargetResult)
		buf.WriteU32(itemLimitCategory)
	case tradeStatusWrongRealm, tradeStatusNotOnTaplist:
		buf.WriteU8(slot) // Trade slot; -1 here clears CGTradeInfo::m_tradeMoney
	}
	return s.write(uint16(protocol.OpcodeSMSG_TRADE_STATUS), buf.Bytes(), true)
}

// handleInitiateTrade processes CMSG_INITIATE_TRADE (0x116).
// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:590).
func (s *session) handleInitiateTrade(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	reader := protocol.NewReader(payload)
	targetGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	if s.trade != nil {
		return true
	}
	if s.player.MaxHealth > 0 && s.player.Health == 0 {
		_ = s.sendTradeStatus(tradeStatusYouDead, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:606-610):
	// UNIT_STATE_STUNNED on the initiator answers TRADE_STATUS_YOU_STUNNED.
	// Go's model is the stun aura itself (conditions.go:625 — the same
	// HandleAuraModStun arm that sets UNIT_STATE_STUNNED in C++).
	if s.hasAuraType(spellAuraModStun) {
		_ = s.sendTradeStatus(tradeStatusYouStunned, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: TradeHandler.cpp:612-616 — WorldSession::isLogingOut()
	// (_logoutTime set by CMSG_LOGOUT_REQUEST) answers TRADE_STATUS_YOU_LOGOUT.
	// logoutAt is Go's pending-logout-timer model (characters.go:2730).
	if !s.logoutAt.IsZero() {
		_ = s.sendTradeStatus(tradeStatusYouLogout, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: TradeHandler.cpp:618-622 — an in-flight initiator answers
	// TRADE_STATUS_TARGET_TO_FAR (C++ reports the far arm here, not a
	// dedicated taxi status). isInFlight mirrors UNIT_STATE_IN_FLIGHT
	// (taxi.go:561).
	if s.isInFlight() {
		_ = s.sendTradeStatus(tradeStatusTargetTooFar, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:624-631):
	// level below CONFIG_TRADE_LEVEL_REQ ("LevelReq.Trade", default 1) ->
	// notification + TRADE_STATUS_CLOSE_WINDOW before the target is even looked up.
	if uint32(s.player.Level) < s.server.Config.TradeLevelReq {
		// Notification text is not source-verifiable here: C++ sends
		// GetTrinityString(LANG_TRADE_REQ) (entry 6609) and the trinity_string
		// content lives in the DB import, not in this repo.
		s.sendNotification(fmt.Sprintf("You must be at least level %d to initiate a trade.", s.server.Config.TradeLevelReq))
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, 0, 0, 0, 0)
		return true
	}
	targetSess := s.server.findSessionByGUID(targetGUID)
	if targetSess == nil || targetSess.player == nil {
		_ = s.sendTradeStatus(tradeStatusNoTarget, 0, 0, 0, 0, 0)
		return true
	}
	if targetSess == s || targetSess.trade != nil {
		_ = s.sendTradeStatus(tradeStatusBusy, 0, 0, 0, 0, 0)
		return true
	}
	if targetSess.player.MaxHealth > 0 && targetSess.player.Health == 0 {
		_ = s.sendTradeStatus(tradeStatusTargetDead, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:658-675):
	// target in-flight -> TARGET_TO_FAR, target stunned -> TARGET_STUNNED,
	// target logging out -> TARGET_LOGOUT, all before the ignore check.
	if targetSess.isInFlight() {
		_ = s.sendTradeStatus(tradeStatusTargetTooFar, 0, 0, 0, 0, 0)
		return true
	}
	if targetSess.hasAuraType(spellAuraModStun) {
		_ = s.sendTradeStatus(tradeStatusTargetStunned, 0, 0, 0, 0, 0)
		return true
	}
	if !targetSess.logoutAt.IsZero() {
		_ = s.sendTradeStatus(tradeStatusTargetLogout, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:679-684):
	// the target ignoring the initiator answers TRADE_STATUS_IGNORE_YOU.
	if s.server.chatIgnoredBy(targetSess.playerGUID, s.playerGUID) {
		_ = s.sendTradeStatus(tradeStatusIgnoreYou, 0, 0, 0, 0, 0)
		return true
	}
	// Reference: WorldSession::HandleInitiateTradeOpcode (TradeHandler.cpp:686-693):
	// cross-faction trade is refused with TRADE_STATUS_WRONG_FACTION unless
	// CONFIG_ALLOW_TWO_SIDE_TRADE ("AllowTwoSide.Trade", default false) is set
	// or the session holds RBAC_PERM_ALLOW_TWO_SIDE_TRADE (id 51). C++ checks
	// this before the distance term. Go previously hard-blocked cross-faction
	// trade unconditionally.
	if s.player.Race != 0 && targetSess.player.Race != 0 && teamForRace(s.player.Race) != teamForRace(targetSess.player.Race) {
		twoSide := s.server.Config.AllowTwoSideTrade
		if !twoSide {
			granted, permErr := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionAllowTwoSideTrade)
			twoSide = permErr == nil && granted
		}
		if !twoSide {
			_ = s.sendTradeStatus(tradeStatusWrongFaction, 0, 0, 0, 0, 0)
			return true
		}
	}
	// Reference: TradeHandler.cpp:695-699 — IsWithinDistInMap(..., false).
	if !s.tradeWithinDist(targetSess) {
		_ = s.sendTradeStatus(tradeStatusTargetTooFar, 0, 0, 0, 0, 0)
		return true
	}

	s.trade = &playerTradeState{Partner: targetSess, Items: make(map[uint8]tradeSlotItem)}
	targetSess.trade = &playerTradeState{Partner: s, Items: make(map[uint8]tradeSlotItem)}

	// Send SMSG_TRADE_STATUS (TRADE_STATUS_BEGIN_TRADE) to target
	_ = targetSess.sendTradeStatus(tradeStatusBeginTrade, s.playerGUID, 0, 0, 0, 0)
	s.debug("trade initiated", "from", s.accountName, "to", targetSess.accountName)
	return true
}

// tradeWithinDist is IsWithinDistInMap(other, TRADE_DISTANCE, false)
// (TradeHandler.cpp:271/695, Object.cpp:1238-1241 + _IsWithinDist
// :1147-1167): same map (instance included) and same phase, then the
// 2D distance against TRADE_DISTANCE plus BOTH combat reaches
// (incOwnRadius/incTargetRadius default true), strict <
// (Position::IsInDist2d, Position.h:143-148).
func (s *session) tradeWithinDist(other *session) bool {
	if s == nil || s.player == nil || other == nil || other.player == nil {
		return false
	}
	if s.player.Map != other.player.Map || s.player.InstanceID != other.player.InstanceID {
		return false
	}
	if s.currentPlayerPhaseMask()&other.currentPlayerPhaseMask() == 0 {
		return false
	}
	reach := func(c float32) float64 {
		if c <= 0 {
			return 1.5
		}
		return float64(c)
	}
	maxDist := tradeDistance + reach(s.player.CombatReach) + reach(other.player.CombatReach)
	return distance2D(s.player.X, s.player.Y, other.player.X, other.player.Y) < maxDist
}

// handleBeginTrade processes CMSG_BEGIN_TRADE (0x117).
// Reference: WorldSession::HandleBeginTradeOpcode (TradeHandler.cpp:561).
func (s *session) handleBeginTrade(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil || s.trade.Partner == nil {
		return true
	}
	partner := s.trade.Partner
	// C++-exact: OPEN_WINDOW goes to the trader's session first, then to self
	// (TradeHandler.cpp:567-568), and no extended update is sent here — the
	// window state syncs on the TradeData::Update calls in SetItem/SetMoney/
	// SetSpell. The pre-audit initial-sync broadcast is removed.
	_ = partner.sendTradeStatus(tradeStatusOpenWindow, 0, 0, 0, 0, 0)
	_ = s.sendTradeStatus(tradeStatusOpenWindow, 0, 0, 0, 0, 0)
	s.debug("trade window opened", "player1", s.accountName, "player2", partner.accountName)
	return true
}

// handleSetTradeGold processes CMSG_SET_TRADE_GOLD (0x11F).
// Reference: WorldSession::HandleSetTradeGoldOpcode (TradeHandler.cpp:711).
func (s *session) handleSetTradeGold(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil || len(payload) < 4 {
		return true
	}
	reader := protocol.NewReader(payload)
	gold, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// Reference: TradeData::SetMoney (TradeData.cpp:93-110). No-change is a
	// silent no-op (no un-accept, no update); insufficient funds answers
	// TRADE_STATUS_CLOSE_WINDOW + EQUIP_ERR_NOT_ENOUGH_MONEY and leaves the
	// stored money unchanged.
	if gold == s.trade.Money {
		return true
	}
	if gold > s.player.Money {
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrNotEnoughMoney, 0, 0, 0)
		return true
	}
	s.trade.Money = gold
	// Reference: TradeData::SetMoney (TradeData.cpp:103-109) runs
	// SetAccepted(false) on both sides unconditionally before Update(true).
	s.trade.Accepted = false
	_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	if s.trade.Partner != nil && s.trade.Partner.trade != nil {
		s.trade.Partner.trade.Accepted = false
		_ = s.trade.Partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		s.notifyTradePartnerUpdate()
	}
	return true
}

// tradeHasItem answers whether the trade window already holds the given item
// GUID, matching TradeData::HasItem (TradeData.cpp:33) scanning all slots.
func tradeHasItem(items map[uint8]tradeSlotItem, itemGUID uint64) bool {
	for _, it := range items {
		if it.ItemGUID == itemGUID {
			return true
		}
	}
	return false
}

// isTradeBagPos mirrors Player::IsBagPos (Player.cpp:10174-10183): the item
// sits in a bag slot (19..22) or a bank-bag slot (67..73) of the backpack
// (bag byte 255).
func isTradeBagPos(bag, slot uint8) bool {
	return bag == invSlotBag0 && ((slot >= invSlotBagStart && slot < invSlotBagEnd) || (slot >= 67 && slot < 74))
}

// inProgressArena mirrors the Battleground* leg of Player::CanUnequipItem
// (Player.cpp:11660-11664): the player holds an Active IsArena bgQueues
// slot in STATUS_IN_PROGRESS (WaitLeave is not in progress).
func (s *session) inProgressArena() bool {
	if s == nil {
		return false
	}
	for i := range s.bgQueues {
		if e := &s.bgQueues[i]; e.Active && e.IsArena && e.Status == BGStatusInProgress {
			return true
		}
	}
	return false
}

// tradeItemCanBeTraded mirrors Item::CanBeTraded(false, true) (Item.cpp:720-742):
// whether the item may occupy a traded slot of the trade window.
func (s *session) tradeItemCanBeTraded(ctx context.Context, itemGUID uint64, bag, slot uint8, flags int64, containerSlots, itemClass, inventoryType uint32, templateFound bool, enchantFields []string) bool {
	// Soulbound arm (Item.cpp:724): C++ admits BOP-tradeable items here
	// (IsBOPTradeable, ITEM_FIELD_FLAG_BOP_TRADEABLE). The window is bound at
	// loot delivery (bindLootSoulboundTradeable) and persisted in
	// item_soulbound_trade_data; an expired window is cleared first
	// (Item::CheckSoulboundTradeExpire, Item.cpp:1188 — C++ runs it every
	// second from Player::Update, Player.cpp:1082; Go has no per-second
	// player tick, so the trade offer is the enforcement point, alongside the
	// login-time sweep in validateInventoryTradeData). A rejection here also
	// subsumes the TRADE_STATUS_NOT_ON_TAPLIST leg for non-BOP items.
	if flags&1 != 0 {
		if flags&int64(itemInstanceFlagBOPTradeable) == 0 || s.soulboundTradeExpired(ctx, itemGUID) {
			return false
		}
	}
	// IsBoundByEnchant arm (Item.cpp:1049-1058): any enchantment carrying
	// ENCHANTMENT_CAN_SOULBOUND binds the item. The 36-int enchantments column
	// is slot*3 + (id, duration, charges) over MAX_ENCHANTMENT_SLOT=12 slots.
	if s.server != nil && s.server.Data != nil {
		for e := 0; e < 12; e++ {
			idx := e * 3
			if idx >= len(enchantFields) {
				break
			}
			id, err := strconv.ParseUint(enchantFields[idx], 10, 32)
			if err != nil || id == 0 {
				continue
			}
			if entry, found, derr := s.server.Data.SpellItemEnchantment(uint32(id)); derr == nil && found && entry.Flags&enchantFlagCanSoulbound != 0 {
				return false
			}
		}
	}
	// Bag arm (Item.cpp:730): a bag sitting in a bag position, or a non-empty
	// bag, cannot be traded. The position term is Player::IsBagPos
	// (Player.cpp:10174-10183): bag 255 with a bag slot (19..22) or a
	// bank-bag slot (67..73) — not a bag byte in 19..22, which addresses
	// contents under Go's client-bag convention (inventoryBagKey).
	if inventoryType == invTypeBag {
		if isTradeBagPos(bag, slot) {
			return false
		}
		if !s.isBagEmpty(ctx, int64(itemGUID)) {
			return false
		}
	}
	// Loot-generated and loot-window arms (Item.cpp:722, :736-737).
	if s.server != nil && s.server.containerLootGenerated(itemGUID) {
		return false
	}
	if s.activeLoot != nil && (s.activeLoot.LootItemGUID == itemGUID || s.activeLoot.TargetGUID == itemGUID) {
		return false
	}
	// CanUnequipItem arm (Item.cpp:734-735; Player::CanUnequipItem,
	// Player.cpp:11626-11666): applies only to equipped items and bag
	// positions (IsEquipmentPos/IsBagPos). Besides combat it blocks
	// gear that cannot change equip state in combat while the player is
	// in an in-progress arena (bg->isArena() && STATUS_IN_PROGRESS),
	// which Go models as an Active IsArena InProgress bgQueues slot.
	// The charm arm has no Go model.
	if (bag == invSlotBag0 && slot < equipSlotEnd) || isTradeBagPos(bag, slot) {
		if !templateFound {
			return false
		}
		if s.player != nil && !tradeItemCanChangeEquipStateInCombat(itemClass, inventoryType) && (s.player.UnitFlags&unitFlagInCombat != 0 || s.inProgressArena()) {
			return false
		}
	}
	return true
}

// soulboundTradeExpired mirrors Item::CheckSoulboundTradeExpire (Item.cpp:1188-1195):
// the 2h window runs on CREATE_PLAYED_TIME (item_instance.playedTime, seeded at
// bind time) against the owner's total played time. On expiry it runs
// ClearSoulboundTradeable (Item.cpp:1176-1186): the BOP_TRADEABLE flag is
// removed and the item_soulbound_trade_data row deleted. Go evaluates the
// owner's last-saved total played time; the per-second sweep in
// tickSoulboundTradeItems and the login-time sweep in
// validateInventoryTradeData cover the rest.
func (s *session) soulboundTradeExpired(ctx context.Context, itemGUID uint64) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	var playedTime int64
	if err := cdb.QueryRowContext(ctx, `SELECT COALESCE(playedTime, 0) FROM item_instance WHERE guid = ?`, itemGUID).Scan(&playedTime); err != nil {
		return false
	}
	// C++ GetTotalPlayedTime is live (Player::Update advances it every
	// second); refresh Go's total before comparing or the window
	// expires up to an autosave interval early.
	s.updatePlayedTime(time.Now())
	if playedTime+2*3600 >= int64(s.player.TotalPlayedTime) {
		return false
	}
	_, _ = cdb.ExecContext(ctx, `UPDATE item_instance SET flags = flags & ? WHERE guid = ?`, ^int64(itemInstanceFlagBOPTradeable), itemGUID)
	_, _ = cdb.ExecContext(ctx, `DELETE FROM item_soulbound_trade_data WHERE itemGuid = ?`, itemGUID)
	s.sendItemFlagsUpdate(ctx, itemGUID)
	return true
}

// clearSoulboundTradeable mirrors Item::ClearSoulboundTradeable
// (Item.cpp:1176-1186): the BOP_TRADEABLE flag is removed and the
// item_soulbound_trade_data row deleted. C++ fires it wherever the item's
// tradeability changes hands — socketing (ItemHandler.cpp:1139-1140),
// enchanting (SpellEffects.cpp:2763-2764, 2828-2829). The RemoveTradeableItem
// half has no twin (Go has no per-second owner-update tradeable list), but
// the clear itself is bridgeable now that the soulbound-trade-data model
// exists.
func (s *session) clearSoulboundTradeable(ctx context.Context, itemGUID uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	var flags int64
	_ = cdb.QueryRowContext(ctx, `SELECT COALESCE(flags, 0) FROM item_instance WHERE guid = ?`, itemGUID).Scan(&flags)
	_, _ = cdb.ExecContext(ctx, `UPDATE item_instance SET flags = flags & ? WHERE guid = ?`, ^int64(itemInstanceFlagBOPTradeable), itemGUID)
	_, _ = cdb.ExecContext(ctx, `DELETE FROM item_soulbound_trade_data WHERE itemGuid = ?`, itemGUID)
	if flags&int64(itemInstanceFlagBOPTradeable) != 0 && s.player != nil {
		s.sendItemFlagsUpdate(ctx, itemGUID)
	}
}

// updateSoulboundTradeItems mirrors Player::UpdateSoulboundTradeItems as
// driven by Player::Update (Player.cpp:1082, 13729-13740): every second the
// owner's tradeable set is swept and entries whose 2h window expired are
// cleared (Item::CheckSoulboundTradeExpire, Item.cpp:1188-1195). Go keeps no
// per-player set — the item_soulbound_trade_data row is the membership — so
// the sweep runs the same expiry check (soulboundTradeExpired) over the
// owner's rows. The garbage-data leg (items gone or no longer owned) needs
// no port: the row is deleted wherever the item leaves the game
// (clearSoulboundTradeable on destroy/store), and rows for items in mail or
// auction transit are kept in C++ too (RemoveItem erases only the set
// entry). The sweep refreshes the owner's total played time first
// (C++ advances it every second in Player::Update), the same basis as
// the trade-offer check.
func (s *Server) updateSoulboundTradeItems(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	now := time.Now()
	if !s.lastSoulboundTradeTick.IsZero() && now.Sub(s.lastSoulboundTradeTick) < time.Second {
		return
	}
	s.lastSoulboundTradeTick = now
	s.sessionsMu.RLock()
	var loaded []*session
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil {
			loaded = append(loaded, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range loaded {
		sess.tickSoulboundTradeItems(ctx)
	}
}

// tickSoulboundTradeItems runs the per-second soulbound-trade sweep for one
// online player: every item_soulbound_trade_data row for an item in this
// player's inventory gets the expiry check, which clears the BOP_TRADEABLE
// flag and deletes the row once the window has passed.
func (s *session) tickSoulboundTradeItems(ctx context.Context) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT d.itemGuid
		FROM item_soulbound_trade_data AS d JOIN character_inventory AS ci ON ci.item = d.itemGuid
		WHERE ci.guid = ?`, s.playerGUID)
	if err != nil {
		return
	}
	var guids []uint64
	for rows.Next() {
		var guid int64
		if rows.Scan(&guid) == nil && guid != 0 {
			guids = append(guids, uint64(guid))
		}
	}
	rows.Close()
	for _, guid := range guids {
		s.soulboundTradeExpired(ctx, guid)
	}
}

// tradeTaplistAllows mirrors the allowed-looter leg of Item::IsBindedNotWith
// (Item.cpp:1046-1048): a BOP-tradeable item may only change hands to a trader
// inside the item's item_soulbound_trade_data allowedPlayers set.
func (s *session) tradeTaplistAllows(ctx context.Context, itemGUID, traderGUID uint64) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var allowedPlayers string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT allowedPlayers FROM item_soulbound_trade_data WHERE itemGuid = ? LIMIT 1`, itemGUID).Scan(&allowedPlayers); err != nil {
		return false
	}
	for _, token := range strings.Fields(allowedPlayers) {
		if guid, perr := strconv.ParseUint(token, 10, 64); perr == nil && guid == traderGUID {
			return true
		}
	}
	return false
}

// tradeItemCanChangeEquipStateInCombat mirrors
// ItemTemplate::CanChangeEquipStateInCombat (ItemTemplate.cpp:35-52).
func tradeItemCanChangeEquipStateInCombat(itemClass, inventoryType uint32) bool {
	switch inventoryType {
	case 28, 14, 23: // INVTYPE_RELIC, INVTYPE_SHIELD, INVTYPE_HOLDABLE (ItemTemplate.h:275-289)
		return true
	}
	switch itemClass {
	case 2, 6: // ITEM_CLASS_WEAPON, ITEM_CLASS_PROJECTILE (ItemTemplate.h:298-302)
		return true
	}
	return false
}

// handleSetTradeItem processes CMSG_SET_TRADE_ITEM (0x11D).
// Reference: WorldSession::HandleSetTradeItemOpcode (TradeHandler.cpp:723).
func (s *session) handleSetTradeItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil || len(payload) < 3 {
		return true
	}
	tradeSlot := payload[0]
	bag := payload[1]
	slot := payload[2]
	if tradeSlot >= tradeSlotCount {
		// Invalid trade slot: C++ answers TRADE_STATUS_TRADE_CANCELED (TradeHandler.cpp:749-755).
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	// Reference: TradeHandler.cpp:759 — C++ resolves the (bag, slot) pair
	// with Player::GetItemByPos, where bag is the client container index
	// (255 = INVENTORY_SLOT_BAG_0 for backpack/equipment, 19..22 for the
	// equipped bags). The character_inventory.bag column stores bagKey 0
	// for the backpack and the bag item's GUID for bag contents, so the
	// raw client byte must be translated first (inventoryBagKey,
	// items.go:3600); an untranslatable bag answers TRADE_CANCELED exactly
	// like C++'s null GetItemByPos return.
	bagKey, ok := s.inventoryBagKey(ctx, bag)
	if !ok {
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		return true
	}
	var itemGUID int64
	err := cdb.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ? LIMIT 1", s.playerGUID, bagKey, slot).Scan(&itemGUID)
	if err != nil || itemGUID == 0 {
		// Missing item (cheating, can't fail with correct client operations): C++ answers
		// TRADE_STATUS_TRADE_CANCELED (TradeHandler.cpp:760-765).
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		return true
	}
	if tradeHasItem(s.trade.Items, uint64(itemGUID)) {
		// Prevent placing a single item into multiple trade slots (cheating attempt).
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		return true
	}
	var itemEntry, count, flags int64
	var giftCreatorGUID, creatorGUID uint64
	var durability, randomPropertyID int64
	var encStr sql.NullString
	var rawCharges string
	_ = cdb.QueryRowContext(ctx, "SELECT itemEntry, count, flags, giftCreatorGuid, creatorGuid, enchantments, durability, randomPropertyId, COALESCE(charges, '') FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&itemEntry, &count, &flags, &giftCreatorGUID, &creatorGUID, &encStr, &durability, &randomPropertyID, &rawCharges)
	// NOTE: no blanket soulbound rejection here. C++ runs the single
	// Item::CanBeTraded(false, true) gate (TradeHandler.cpp:760-765), whose
	// soulbound arm admits BOP-tradeable items (Item.cpp:724:
	// IsSoulBound() && (!IsBOPTradeable() || !trade)); the
	// tradeItemCanBeTraded arm below mirrors exactly that, and the
	// taplist arm further down answers TRADE_STATUS_NOT_ON_TAPLIST for a
	// BOP-tradeable item offered to a trader outside its allowed-looter
	// set (TradeHandler.cpp:774-780).
	var enchantID uint32
	var gemSocketIDs [3]uint32
	var enchantFields []string
	if encStr.Valid && encStr.String != "" {
		enchantFields = strings.Fields(encStr.String)
		if len(enchantFields) > 0 {
			if e, err := strconv.ParseUint(enchantFields[0], 10, 32); err == nil {
				enchantID = uint32(e)
			}
		}
		// Reference: SendUpdateTrade (TradeHandler.cpp:96-97) writes the gem
		// socket enchantment ids (SOCK_ENCHANTMENT_SLOT=2..+MAX_GEM_SOCKETS)
		// after the permanent enchant. The 36-int enchantments column is
		// slot*3 + (id, duration, charges), so the sockets sit at fields
		// 6/9/12 (same layout socketGemEnchantmentIDs reads, items.go:42).
		for j := 0; j < 3; j++ {
			if idx := (2 + j) * 3; idx < len(enchantFields) {
				if e, err := strconv.ParseUint(enchantFields[idx], 10, 32); err == nil {
					gemSocketIDs[j] = uint32(e)
				}
			}
		}
	}
	var displayID, lockID, maxDurability, containerSlots uint32
	var itemClass, inventoryType uint32
	var chargeDefaults [5]int32
	templateFound := false
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var disp, lock, maxDur, slots, class, invType int64
		var spCh0, spCh1, spCh2, spCh3, spCh4 int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT displayid, lockid, MaxDurability, COALESCE(ContainerSlots, 0), class, InventoryType, spellcharges_1, spellcharges_2, spellcharges_3, spellcharges_4, spellcharges_5 FROM item_template WHERE entry = ?", itemEntry).Scan(&disp, &lock, &maxDur, &slots, &class, &invType, &spCh0, &spCh1, &spCh2, &spCh3, &spCh4); err == nil {
			templateFound = true
			displayID = uint32(disp)
			lockID = uint32(lock)
			maxDurability = uint32(maxDur)
			containerSlots = uint32(slots)
			itemClass = uint32(class)
			inventoryType = uint32(invType)
			chargeDefaults = [5]int32{int32(spCh0), int32(spCh1), int32(spCh2), int32(spCh3), int32(spCh4)}
		}
	}
	if tradeSlot < tradeSlotTradedCount && !s.tradeItemCanBeTraded(ctx, uint64(itemGUID), bag, slot, flags, containerSlots, itemClass, inventoryType, templateFound, enchantFields) {
		// Item::CanBeTraded(false, true) (Item.cpp:720-742) rejects the item
		// for a traded slot: C++ answers TRADE_STATUS_TRADE_CANCELED
		// (TradeHandler.cpp:760-765).
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		return true
	}
	if existing, ok := s.trade.Items[tradeSlot]; ok && existing.ItemGUID == uint64(itemGUID) {
		// TradeData::SetItem (TradeData.cpp:60-65) early-returns when the slot
		// already holds this item: no un-accept, no spell clear, no update.
		return true
	}
	if tradeSlot < tradeSlotTradedCount && s.trade.Partner != nil && s.trade.Partner.player != nil {
		// Item::IsBindedNotWith (Item.cpp:1039-1058) vs the trader
		// (TradeHandler.cpp:774-780): a soulbound BOP-tradeable item offered
		// to a trader outside the row's allowed-looter set answers
		// TRADE_STATUS_NOT_ON_TAPLIST. Non-soulbound items never bind
		// (IsBindedNotWith false); soulbound items without the BOP flag
		// already failed CanBeTraded above, so only the BOP-tradeable
		// outside-set case reaches here. The BOA exemption
		// (IsBoundAccountWide) has no Go model — BOA items carry no soulbound
		// flag in Go's inventory model.
		if flags&1 != 0 && flags&int64(itemInstanceFlagBOPTradeable) != 0 && !s.tradeTaplistAllows(ctx, uint64(itemGUID), s.trade.Partner.playerGUID) {
			_ = s.sendTradeStatus(tradeStatusNotOnTaplist, 0, 0, 0, 0, tradeSlot)
			return true
		}
	}
	// Reference: SendUpdateTrade (TradeHandler.cpp:95-96) writes
	// item->IsWrapped() ? 1 : 0. Go models wrapping via the character_gifts
	// row (items.go:2178), so the bit is derived from that row's presence.
	var wrappedProbe int64
	wrapped := cdb.QueryRowContext(ctx, "SELECT 1 FROM character_gifts WHERE item_guid = ? LIMIT 1", itemGUID).Scan(&wrappedProbe) == nil
	s.trade.Items[tradeSlot] = tradeSlotItem{
		ItemGUID:         uint64(itemGUID),
		ItemEntry:        uint32(itemEntry),
		DisplayID:        displayID,
		StackCount:       uint32(count),
		EnchantID:        enchantID,
		GemSocketIDs:     gemSocketIDs,
		GiftCreatorGUID:  giftCreatorGUID,
		CreatorGUID:      creatorGUID,
		Wrapped:          wrapped,
		RandomPropertyID: uint32(randomPropertyID),
		Charges:          parseItemSpellCharges(rawCharges, chargeDefaults)[0],
		Durability:       uint32(durability),
		MaxDurability:    maxDurability,
		LockID:           lockID,
	}
	// TradeData::SetItem (TradeData.cpp:60-78): SetAccepted(false) fires
	// TRADE_STATUS_BACK_TO_TRADE unconditionally on both sides, then the
	// extended update goes to the trader, and only then do the spell clears
	// (each SetSpell re-runs the unconditional un-accept when a spell was
	// actually stored).
	s.trade.Accepted = false
	_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	if s.trade.Partner != nil && s.trade.Partner.trade != nil {
		s.trade.Partner.trade.Accepted = false
		_ = s.trade.Partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		s.notifyTradePartnerUpdate()
	}
	if tradeSlot == tradeSlotNonTraded && s.trade.Partner != nil {
		s.trade.Partner.setTradeSpell(0, 0)
	}
	s.setTradeSpell(0, 0)
	return true
}

// handleClearTradeItem processes CMSG_CLEAR_TRADE_ITEM (0x11E).
// Reference: WorldSession::HandleClearTradeItemOpcode (TradeHandler.cpp:780).
func (s *session) handleClearTradeItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil || len(payload) < 1 {
		return true
	}
	tradeSlot := payload[0]
	// Reference: WorldSession::HandleClearTradeItemOpcode (TradeHandler.cpp:784-793)
	// -> TradeData::SetItem(slot, nullptr) (TradeData.cpp:60-78): an invalid
	// slot returns silently, and clearing an already-empty slot early-returns
	// (no un-accept, no spell clear, no update).
	if tradeSlot >= tradeSlotCount {
		return true
	}
	if _, ok := s.trade.Items[tradeSlot]; !ok {
		return true
	}
	delete(s.trade.Items, tradeSlot)
	// TradeData::SetItem (TradeData.cpp:60-78): SetAccepted(false) fires
	// TRADE_STATUS_BACK_TO_TRADE unconditionally on both sides, then the
	// extended update goes to the trader, and only then do the spell clears
	// (each SetSpell re-runs the unconditional un-accept when a spell was
	// actually stored).
	s.trade.Accepted = false
	_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	if s.trade.Partner != nil && s.trade.Partner.trade != nil {
		s.trade.Partner.trade.Accepted = false
		_ = s.trade.Partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		s.notifyTradePartnerUpdate()
	}
	if tradeSlot == tradeSlotNonTraded && s.trade.Partner != nil {
		s.trade.Partner.setTradeSpell(0, 0)
	}
	s.setTradeSpell(0, 0)
	return true
}

// handleAcceptTrade processes CMSG_ACCEPT_TRADE (0x11A).
// Reference: WorldSession::HandleAcceptTradeOpcode (TradeHandler.cpp:337).
// tradeAcceptItemStillTradable re-runs the full Item::CanBeTraded(false,
// true) gate (Item.cpp:716-742) on a traded item at accept time
// (TradeHandler.cpp:307-348). Traded items stay in the owner's inventory
// until execute, so the current position and instance row are resolved by
// GUID here.
func (s *session) tradeAcceptItemStillTradable(ctx context.Context, owner *session, itemGUID uint64) bool {
	cdb := s.server.CharactersStore.DB
	if cdb == nil || owner == nil {
		return true
	}
	var bagKey, slot int64
	if err := cdb.QueryRowContext(ctx, "SELECT bag, slot FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1", owner.playerGUID, itemGUID).Scan(&bagKey, &slot); err != nil {
		// Not in inventory: impossible with a correct client (traded items
		// are locked in the window), and C++ has no packet arm for it.
		return true
	}
	var itemEntry, flags int64
	var encStr sql.NullString
	if err := cdb.QueryRowContext(ctx, "SELECT itemEntry, flags, enchantments FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&itemEntry, &flags, &encStr); err != nil {
		return true
	}
	var enchantFields []string
	if encStr.Valid && encStr.String != "" {
		enchantFields = strings.Fields(encStr.String)
	}
	var itemClass, inventoryType, containerSlots uint32
	templateFound := false
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var class, invType, slots int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT class, InventoryType, COALESCE(ContainerSlots, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&class, &invType, &slots); err == nil {
			templateFound = true
			itemClass, inventoryType, containerSlots = uint32(class), uint32(invType), uint32(slots)
		}
	}
	// character_inventory bag keys are 0 for the backpack and the bag
	// item's GUID for bag contents; tradeItemCanBeTraded takes the
	// packet-style bag byte (the inverse of inventoryBagKey).
	var bag uint8
	switch {
	case bagKey == 0:
		bag = invSlotBag0
	default:
		var bagSlot int64
		if err := cdb.QueryRowContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = 0 AND item = ? LIMIT 1", owner.playerGUID, bagKey).Scan(&bagSlot); err != nil {
			return true
		}
		switch {
		case bagSlot >= 19 && bagSlot <= 22:
			bag = uint8(bagSlot - 18)
		case bagSlot >= 67 && bagSlot <= 73:
			bag = uint8(bagSlot - 62)
		default:
			return true
		}
	}
	return owner.tradeItemCanBeTraded(ctx, itemGUID, bag, uint8(slot), flags, containerSlots, itemClass, inventoryType, templateFound, enchantFields)
}

// tradeItemBindedNotWith mirrors Item::IsBindedNotWith (Item.cpp:1039-1051)
// for the accept-time arm (TradeHandler.cpp:318-323): a soulbound item in
// the acceptor's inventory is bound to the acceptor, not to the target
// trader, unless it is BOP-tradeable to them (tradeTaplistAllows).
func (s *session) tradeItemBindedNotWith(ctx context.Context, itemGUID, traderGUID uint64) bool {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return false
	}
	var flags, entry int64
	var ownerGUID uint64
	if err := cdb.QueryRowContext(ctx, "SELECT flags, owner_guid, itemEntry FROM item_instance WHERE guid = ? LIMIT 1", itemGUID).Scan(&flags, &ownerGUID, &entry); err != nil || flags&1 == 0 {
		return false
	}
	// own item (Item.cpp:1046-1047)
	if ownerGUID == traderGUID {
		return false
	}
	if flags&int64(itemInstanceFlagBOPTradeable) != 0 && s.tradeTaplistAllows(ctx, itemGUID, traderGUID) {
		return false
	}
	// BOA item case (Item.cpp:1053-1055)
	if d, err := s.loadItemQueryData(ctx, uint32(entry)); err == nil && d.Flags&itemFlagIsBoundToAccount != 0 {
		return false
	}
	return true
}

// refreshTradeItemCounts mirrors the Item::SetCount trade leg
// (Item.cpp:1202-1216): a count change on an item occupying a trade
// slot re-sets the slot (TradeData::SetItem, TradeData.cpp:56-78),
// which un-accepts both sides, pushes the trade update and clears the
// trade spell. Go count mutations are scattered UPDATEs with no
// central SetCount, so the leg is enforced at accept time: any traded
// item whose stored count drifted from the offered snapshot refreshes
// the snapshot and aborts the accept. Returns true when a drift was
// found (and handled).
func (s *session) refreshTradeItemCounts(ctx context.Context, partner *session) bool {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	changed := false
	for _, owner := range []*session{s, partner} {
		if owner == nil || owner.trade == nil {
			continue
		}
		for slot, it := range owner.trade.Items {
			var count int64
			if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(count, 0) FROM item_instance WHERE guid = ?", it.ItemGUID).Scan(&count); err != nil {
				continue
			}
			if count >= 0 && uint32(count) != it.StackCount {
				it.StackCount = uint32(count)
				owner.trade.Items[slot] = it
				changed = true
			}
		}
	}
	if !changed {
		return false
	}
	s.trade.Accepted = false
	_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	if partner != nil && partner.trade != nil {
		partner.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	}
	s.setTradeSpell(0, 0)
	if partner != nil {
		partner.setTradeSpell(0, 0)
		partner.sendTradeStatusExtended(true)
	}
	s.sendTradeStatusExtended(false)
	return true
}

func (s *session) handleAcceptTrade(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil || s.trade.Partner == nil {
		return true
	}
	partner := s.trade.Partner

	// C++ checks the partner's TradeData before anything else
	// (TradeHandler.cpp:259-262): a nil partner trade returns silently,
	// before my_trade->SetAccepted(true) and before any status is sent.
	if partner.trade == nil {
		return true
	}

	// Set before the checks so each failure can properly undo it, in C++ order
	// (TradeHandler.cpp:266-268).
	s.trade.Accepted = true

	// Accept-time distance check, in C++ position (TradeHandler.cpp:270-277):
	// the acceptor alone is answered TARGET_TO_FAR, and the accept is undone
	// via my_trade->SetAccepted(false, true): forTrader=true routes the
	// BACK_TO_TRADE notice to the trader (partner), not to the acceptor.
	// The trade window stays open — neither side tears down.
	// C++ uses IsWithinDistInMap(..., false): 2D at TRADE_DISTANCE.
	if partner.player == nil || !s.tradeWithinDist(partner) {
		_ = s.sendTradeStatus(tradeStatusTargetTooFar, 0, 0, 0, 0, 0)
		s.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return true
	}

	// Accept-time money guards, in C++ order (TradeHandler.cpp:278-306): each
	// failure un-accepts the failing side with a BACK_TO_TRADE notice to the
	// other party and keeps the trade window open.
	if s.player.Money < s.trade.Money {
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrNotEnoughMoney, 0, 0, 0)
		s.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return true
	}
	if partner.trade != nil && partner.player.Money < partner.trade.Money {
		_ = partner.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrNotEnoughMoney, 0, 0, 0)
		partner.trade.Accepted = false
		_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return true
	}
	if partner.trade != nil && s.player.Money >= maxMoneyAmount-partner.trade.Money {
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrTooMuchGold, 0, 0, 0)
		s.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return true
	}
	if partner.trade != nil && partner.player.Money >= maxMoneyAmount-s.trade.Money {
		_ = partner.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrTooMuchGold, 0, 0, 0)
		partner.trade.Accepted = false
		_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return true
	}

	// Item::SetCount trade leg (Item.cpp:1202-1216), enforced at accept:
	// a traded stack whose count changed since the offer un-accepts
	// both sides and refreshes the window instead of completing stale.
	if s.refreshTradeItemCounts(ctx, partner) {
		return true
	}

	// Accept-time item re-validation, in C++ order (TradeHandler.cpp:307-348):
	// every traded-slot item of both parties is re-checked with the full
	// Item::CanBeTraded(false, true) gate (Item.cpp:716-742) before the
	// partner is notified, catching state that changed between offer and
	// accept (loot generated on the item, bag filled, soulbinding enchant
	// applied, combat equip-state flips). My own items additionally get
	// the IsBindedNotWith(trader) arm (Item.cpp:1039-1051,
	// TradeHandler.cpp:318-323); the his-items arm is commented out in C++
	// too, so it is skipped here as well. A CanBeTraded failure answers
	// TRADE_STATUS_TRADE_CANCELED and the handler returns, leaving the
	// accepted state untouched exactly like C++.
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		// C++ order (TradeHandler.cpp:307-348): one loop over the six
		// traded slots, my item then his item per slot — a partner
		// CanBeTraded failure at a low slot wins over my bind failure at
		// a higher slot, since both arms return from the same loop.
		for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
			if s.trade != nil {
				if it, ok := s.trade.Items[slot]; ok {
					if !s.tradeAcceptItemStillTradable(ctx, s, it.ItemGUID) {
						_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
						return true
					}
					if s.tradeItemBindedNotWith(ctx, it.ItemGUID, partner.playerGUID) {
						_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, equipErrCannotTradeThat, 0, 0, 0)
						return true
					}
				}
			}
			if partner.trade != nil {
				if it, ok := partner.trade.Items[slot]; ok {
					if !s.tradeAcceptItemStillTradable(ctx, partner, it.ItemGUID) {
						_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
						return true
					}
				}
			}
		}
	}

	// Inform partner
	if partner.trade.Accepted {
		// Both accepted -> enter the accept process (TradeHandler.cpp:356-357)
		// before executing: flags both trades and locks the traded items.
		setAcceptTradeMode(s, partner)

		// Deferred-spell accept-time re-validation (TradeHandler.cpp:364-438:
		// "not accept if spell can't be cast now (cheating)"). A stored spell
		// whose entry, target item, or cast item can no longer be resolved
		// leaves the accept process (clearAcceptTradeMode both overloads)
		// and is cleared (SetSpell(0)) in C++ order; the accept aborts and
		// the window stays open. The CheckCast(true) re-validation rides
		// tradeSpellStillCastable — its only fireable arm for a deferred
		// spell is the CheckItems reagent check (the non-owned item target
		// forces it); the my_spell/his_spell prepare at execute is modeled
		// by applyDeferredTradeEnchant for the SPELL_EFFECT_ENCHANT_ITEM
		// slice plus takeDeferredTradeSpellReagents for the cost leg.
		if s.trade.SpellID != 0 && !s.tradeSpellStillCastable(ctx, partner) {
			clearAcceptTradeMode(s, partner)
			s.setTradeSpell(0, 0)
			return true
		}
		if partner.trade.SpellID != 0 && !partner.tradeSpellStillCastable(ctx, s) {
			clearAcceptTradeMode(s, partner)
			partner.setTradeSpell(0, 0)
			return true
		}

		// C++ position (TradeHandler.cpp:403-404): the partner client is
		// told TRADE_ACCEPT only after both deferred spells validated — a
		// failed spell guard above returns before this point, so the partner
		// never sees TRADE_ACCEPT for an aborted accept.
		_ = partner.sendTradeStatus(tradeStatusTradeAccept, 0, 0, 0, 0, 0)

		s.completeTrade(ctx, partner)
	} else {
		// Single accept (TradeHandler.cpp:541-544).
		_ = partner.sendTradeStatus(tradeStatusTradeAccept, 0, 0, 0, 0, 0)
	}
	return true
}

type tradeSlotLoc struct {
	bagKey int64
	slot   uint8
}

func (s *session) findFreeSlotsForTrade(ctx context.Context, count int) ([]tradeSlotLoc, bool) {
	if count == 0 {
		return nil, true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return nil, false
	}
	var freeLocs []tradeSlotLoc

	// 1. Check backpack (bag = 0, slots 23..38)
	usedBackpack := make(map[uint8]bool)
	// Items locked in the trade are about to leave this inventory: skip
	// them in the occupancy scan (Player::CanStoreItems skips IsInTrade
	// items when building the fit model, Player.cpp:11157).
	locked := s.trade != nil && len(s.trade.InTradeItems) > 0
	rows, err := cdb.QueryContext(ctx, "SELECT slot, item FROM character_inventory WHERE guid = ? AND bag = 0", s.playerGUID)
	if err == nil {
		for rows.Next() {
			var sl, it int64
			if rows.Scan(&sl, &it) == nil {
				if locked && s.trade.InTradeItems[uint64(it)] {
					continue
				}
				usedBackpack[uint8(sl)] = true
			}
		}
		rows.Close()
	}
	for sl := uint8(23); sl <= 38; sl++ {
		if !usedBackpack[sl] {
			freeLocs = append(freeLocs, tradeSlotLoc{bagKey: 0, slot: sl})
			if len(freeLocs) == count {
				return freeLocs, true
			}
		}
	}

	// 2. Check equipped bags (slots 19..22)
	equippedBags := s.getEquippedBags(ctx, s.playerGUID)
	for _, eb := range equippedBags {
		maxSlots := eb.slots
		if maxSlots <= 0 || maxSlots > 36 {
			continue
		}
		usedBagSlots := make(map[uint8]bool)
		bRows, bErr := cdb.QueryContext(ctx, "SELECT slot, item FROM character_inventory WHERE guid = ? AND bag = ?", s.playerGUID, eb.guid)
		if bErr == nil {
			for bRows.Next() {
				var bsl, bit int64
				if bRows.Scan(&bsl, &bit) == nil {
					if locked && s.trade.InTradeItems[uint64(bit)] {
						continue
					}
					usedBagSlots[uint8(bsl)] = true
				}
			}
			bRows.Close()
		}
		for bsl := uint8(0); bsl < uint8(maxSlots); bsl++ {
			if !usedBagSlots[bsl] {
				freeLocs = append(freeLocs, tradeSlotLoc{bagKey: eb.guid, slot: bsl})
				if len(freeLocs) == count {
					return freeLocs, true
				}
			}
		}
	}

	return freeLocs, len(freeLocs) >= count
}

// checkTradeFit mirrors the per-item head of Player::CanStoreItems
// (Player.cpp:11134-11215) for the HandleAcceptTradeOpcode fit pre-check
// (TradeHandler.cpp:443-476): the receiver is the session whose inventory
// takes the items, and items are the giver's traded items in slot order.
// The first failing item decides the result, returned as the CLOSE_WINDOW
// equip error plus the item-limit-category id the packet carries for the
// limit-category arm (TradeStatusInfo::ItemLimitCategoryId). On success the
// free slots for the execute are returned, aligned with items.
func (receiver *session) checkTradeFit(ctx context.Context, items []tradeSlotItem) (uint32, uint32, []tradeSlotLoc) {
	for _, it := range items {
		templateFound, maxCount, limitCategory := receiver.tradeItemTemplateLimits(ctx, it.ItemEntry)
		if !templateFound {
			// "strange item" (Player.cpp:11200-11201).
			return uint32(equipErrItemNotFound), 0, nil
		}
		// Player::CanStoreItems (Player.cpp:11205-11208): an incoming
		// item bound to someone other than the receiver answers
		// EQUIP_ERR_DONT_OWN_THAT_ITEM. This is the arm that catches
		// the case the accept loop deliberately skips: the his-items
		// IsBindedNotWith check is commented out in C++
		// (TradeHandler.cpp:325-331), so a BOP-tradeable item offered
		// to a trader outside its allowed-looter set passes the accept
		// loop (CanBeTraded admits BOP-tradeable items) and only fails
		// here, in the fit pre-check, with the window left open.
		if receiver.tradeItemBindedNotWith(ctx, it.ItemGUID, receiver.playerGUID) {
			return uint32(equipErrDontOwnThatItem), 0, nil
		}
		// CanTakeMoreSimilarItems (Player.cpp:10410-10460). m_lootGenerated
		// (EQUIP_ERR_ALREADY_LOOTED) and IsBindedNotWith
		// (EQUIP_ERR_DONT_OWN_THAT_ITEM) have no Go model — documented
		// no-bridge, same standing as the accept-time revalidation in
		// handleAcceptTrade.
		if maxCount > 0 && maxCount != 2147483647 {
			owned := receiver.tradeOwnedItemCount(ctx, receiver.playerGUID, it.ItemEntry)
			if uint64(owned)+uint64(it.StackCount) > uint64(maxCount) {
				return uint32(equipErrCantCarryMoreOfThis), 0, nil
			}
		}
		if limitCategory != 0 {
			quantity, flags, found := receiver.tradeItemLimitCategory(ctx, limitCategory)
			if !found {
				return uint32(equipErrItemCantBeEquipped), 0, nil
			}
			// ITEM_LIMIT_CATEGORY_MODE_HAVE = 0 (DBCEnums.h:368): the limit
			// applies to the amount held in inventory/bank. EQUIP mode is
			// an equip-time concern, not a store-time one.
			if flags == 0 {
				owned := receiver.tradeOwnedLimitCategoryCount(ctx, receiver.playerGUID, limitCategory)
				if uint64(owned)+uint64(it.StackCount) > uint64(quantity) {
					return uint32(equipErrItemMaxLimitCategoryCountExceeded), limitCategory, nil
				}
			}
		}
	}
	// Space search (Player.cpp:11427-11428 answers EQUIP_ERR_BAG_FULL when
	// no free slot is found). The wholesale free-slot scan approximates
	// C++'s stack-merge-then-free-slot mock; the similarity checks above
	// run first in slot order, matching C++'s per-item check order.
	// DOCUMENTED NUANCE: C++ interleaves similarity and space per item, so
	// a space failure on an earlier slot would win over a similarity
	// failure on a later one; the wholesale scan reports the first
	// similarity failure instead. The client window state is identical
	// either way.
	locs, ok := receiver.findFreeSlotsForTrade(ctx, len(items))
	if !ok {
		return uint32(equipErrBagFull), 0, nil
	}
	return uint32(equipErrOk), 0, locs
}

// tradeItemTemplateLimits reads the item_template terms the fit pre-check
// needs; found=false mirrors C++'s null ItemTemplate (Player.cpp:11200).
func (s *session) tradeItemTemplateLimits(ctx context.Context, entry uint32) (bool, int64, uint32) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false, 0, 0
	}
	var maxCount, limitCategory int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(maxcount, 0), COALESCE(ItemLimitCategory, 0) FROM item_template WHERE entry = ?`, entry).Scan(&maxCount, &limitCategory); err != nil {
		return false, 0, 0
	}
	return true, maxCount, uint32(limitCategory)
}

// tradeOwnedItemCount mirrors Player::GetItemCount(entry, true, skipItem)
// (Player.cpp:9914-9953) for the fit pre-check's max-count term: the
// skipItem term is vacuous because the incoming item is still in the
// giver's inventory, and bank rows live in character_inventory under the
// same guid, matching inBankAlso=true.
func (s *session) tradeOwnedItemCount(ctx context.Context, playerGUID uint64, itemEntry uint32) uint32 {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var total int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ?`, playerGUID, itemEntry).Scan(&total); err != nil || total < 0 {
		return 0
	}
	return uint32(total)
}

// tradeItemLimitCategory reads the ItemLimitCategory DBC entry the
// HAVE-mode term needs (sItemLimitCategoryStore.LookupEntry,
// Player.cpp:10435).
func (s *session) tradeItemLimitCategory(ctx context.Context, id uint32) (uint32, uint32, bool) {
	if s.server == nil || s.server.Data == nil {
		return 0, 0, false
	}
	entry, found, err := s.server.Data.ItemLimitCategory(id)
	if err != nil || !found {
		return 0, 0, false
	}
	return entry.Quantity, entry.Flags, true
}

// tradeOwnedLimitCategoryCount mirrors
// Player::GetItemCountWithLimitCategory (Player.cpp:9959-9987) for the
// fit pre-check's HAVE-mode term: equipment, inventory and bank rows all
// live in character_inventory under the player's guid; the skipItem term
// is vacuous for the same reason as tradeOwnedItemCount.
func (s *session) tradeOwnedLimitCategoryCount(ctx context.Context, playerGUID uint64, limitCategory uint32) uint32 {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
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
	var total uint32
	for _, e := range entries {
		total += s.tradeOwnedItemCount(ctx, playerGUID, e)
	}
	return total
}

// completeTrade finalizes the trade, exchanging traded items (slots 0..5) and currency.
// Reference: WorldSession::HandleAcceptTradeOpcode (TradeHandler.cpp:443-544).
func (s *session) completeTrade(ctx context.Context, partner *session) {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		clearAcceptTradeMode(s, partner)
		return
	}

	// Only slots 0..5 (TRADE_SLOT_TRADED_COUNT = 6) are traded; slot 6 is non-traded
	var sTradedItems []tradeSlotItem
	for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
		if it, ok := s.trade.Items[slot]; ok {
			sTradedItems = append(sTradedItems, it)
		}
	}
	var partnerTradedItems []tradeSlotItem
	for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
		if it, ok := partner.trade.Items[slot]; ok {
			partnerTradedItems = append(partnerTradedItems, it)
		}
	}

	// Fit pre-check (TradeHandler.cpp:443-476): the acceptor's own fit is
	// checked FIRST (the myCanCompleteInfo arm: the partner's items into
	// the acceptor's inventory), then the partner's (hisCanCompleteInfo).
	// A failing arm answers CLOSE_WINDOW with the exact equip error (plus
	// the limit-category id for that arm), then un-accepts both sides with
	// BACK_TO_TRADE to each (the single-arg SetAccepted(false) calls), and
	// KEEPS the trade alive — the client windows stay open so the players
	// can make space and re-accept. The delete my_spell/delete his_spell
	// deletes the local Spell objects only; Go stores no Spell object
	// (SpellID is the representable term), so there is nothing to clear
	// here.
	sFitResult, sFitCat, sSlots := s.checkTradeFit(ctx, partnerTradedItems)
	if sFitResult != equipErrOk {
		clearAcceptTradeMode(s, partner)
		_ = partner.sendTradeStatus(tradeStatusCloseWindow, 0, sFitResult, 0, sFitCat, 0)
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, sFitResult, 1, sFitCat, 0) // isTargetResult = 1
		s.trade.Accepted = false
		_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		partner.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return
	}
	pFitResult, pFitCat, partnerSlots := partner.checkTradeFit(ctx, sTradedItems)
	if pFitResult != equipErrOk {
		clearAcceptTradeMode(s, partner)
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, pFitResult, 0, pFitCat, 0)
		_ = partner.sendTradeStatus(tradeStatusCloseWindow, 0, pFitResult, 1, pFitCat, 0) // isTargetResult = 1
		s.trade.Accepted = false
		_ = s.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		partner.trade.Accepted = false
		_ = partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
		return
	}

	if s.player.Money < s.trade.Money || partner.player.Money < partner.trade.Money {
		clearAcceptTradeMode(s, partner)
		_ = s.sendTradeStatus(tradeStatusCloseWindow, 0, 0, 0, 0, 0)
		_ = partner.sendTradeStatus(tradeStatusCloseWindow, 0, 0, 0, 0, 0)
		s.trade = nil
		partner.trade = nil
		return
	}

	// Trade execute runs in two phases (TradeHandler.cpp:476-535): the
	// in-memory move first (money mutation, quest checks, item moves,
	// deferred-spell prepare), then a single CharacterDatabaseTransaction
	// wrapping both players' SaveInventoryAndGoldToDB. The persistence phase
	// is a pure-database closure replayed from scratch by
	// Store.RunTransaction on MySQL deadlock (errno 1213) — the Go analog of
	// DatabaseWorkerPool::DirectCommitTransaction — so no in-memory, quest,
	// achievement or packet side effects may live inside it; those run
	// exactly once in the in-memory phase below. A failed persistence phase
	// rolls back, tears the trade down, and closes both client windows with
	// TRADE_CANCELED (C++ has no failure arm here; leaving the windows open
	// on torn-down server state would desync the clients).

	// Phase 1: in-memory effects. The quest/achievement reads below see
	// pre-trade database state, exactly like C++ (the item moves and quest
	// checks run before the persistence transaction; the old Go code's
	// uncommitted tx writes were invisible to these pooled reads anyway).

	// Money transfer: C++ runs four ModifyMoney calls (deduct then add per
	// side, TradeHandler.cpp:517-520), each firing the money-change hook
	// before applying, so the hooks observe the intermediate balances.
	s.modifyPlayerMoney(ctx, -int32(s.trade.Money))
	s.modifyPlayerMoney(ctx, int32(partner.trade.Money))
	partner.modifyPlayerMoney(ctx, -int32(partner.trade.Money))
	partner.modifyPlayerMoney(ctx, int32(s.trade.Money))
	s.questMoneyChanged(ctx)
	partner.questMoneyChanged(ctx)
	// Reference: Player::ModifyMoney -> SetMoney (Player.cpp:22842-22846)
	// fires HIGHEST_GOLD_VALUE_OWNED on every money set. The trade
	// execute runs four ModifyMoney calls (deduct then add per side);
	// the deduction fires cannot raise the max tracker, so a single
	// fire per side at the final value is observably identical — the
	// same call shape the mail take-money path uses. The criteria takes
	// the new balance as a max-raise (PROGRESS_HIGHEST,
	// AchievementMgr.cpp:1042-1043), not an accumulate.
	s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, s.player.Money)
	partner.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, partner.player.Money)

	// Execute trade: 1. remove (TradeHandler.cpp:477-490) — the
	// character_inventory row deletes ride in the persistence phase; the
	// despawn packets and quest-count bookkeeping run here.
	for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
		if it, ok := s.trade.Items[slot]; ok {
			s.despawnItem(it.ItemGUID)
			s.adjustQuestItemCount(ctx, it.ItemEntry, it.StackCount, false)
		}
		if it, ok := partner.trade.Items[slot]; ok {
			partner.despawnItem(it.ItemGUID)
			partner.adjustQuestItemCount(ctx, it.ItemEntry, it.StackCount, false)
		}
	}

	// Execute trade: 2. store (TradeHandler.cpp:491-494) — the
	// item_instance/character_inventory writes ride in the persistence
	// phase; the quest-count and achievement arms run here.
	for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
		if it, ok := s.trade.Items[slot]; ok {
			partner.adjustQuestItemCount(ctx, it.ItemEntry, it.StackCount, true)
			// Reference: Player::MoveItemToInventory (Player.cpp:12603-12626)
			// fires UpdateAchievementCriteria(RECEIVE_EPIC_ITEM) for the
			// receiver of every moved item, traded items included.
			partner.updateAchievementCriteria(criteriaTypeReceiveEpicItem, it.ItemEntry, it.StackCount)
		}
		if it, ok := partner.trade.Items[slot]; ok {
			s.adjustQuestItemCount(ctx, it.ItemEntry, it.StackCount, true)
			// Reference: Player::MoveItemToInventory (Player.cpp:12603-12626)
			// fires UpdateAchievementCriteria(RECEIVE_EPIC_ITEM) for the
			// receiver of every moved item, traded items included.
			s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, it.ItemEntry, it.StackCount)
		}
	}

	sTransferSlots := make(map[uint8]int, tradeSlotTradedCount)
	partnerTransferSlots := make(map[uint8]int, tradeSlotTradedCount)
	for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
		if _, ok := s.trade.Items[slot]; ok {
			sTransferSlots[slot] = len(sTransferSlots)
		}
		if _, ok := partner.trade.Items[slot]; ok {
			partnerTransferSlots[slot] = len(partnerTransferSlots)
		}
	}

	// Deferred-spell prepare at execute (TradeHandler.cpp:524-526): each
	// side's deferred spell is applied to the other side's non-traded slot
	// item now that the inventory move is done, before the trade completes.
	// The enchantment-column read and log packets run here; the UPDATE
	// rides in the persistence phase.
	sEnchantItem, sEnchantEntry, sEnchantStr, sEnchantWrites, sOldIDs, sOldDurations, sOldCharges := s.deferredTradeEnchantPlan(ctx, partner)
	pEnchantItem, pEnchantEntry, pEnchantStr, pEnchantWrites, pOldIDs, pOldDurations, pOldCharges := partner.deferredTradeEnchantPlan(ctx, s)
	s.sendDeferredTradeEnchantLogs(partner, sEnchantItem, sEnchantEntry, sEnchantWrites, sOldIDs, sOldDurations, sOldCharges)
	partner.sendDeferredTradeEnchantLogs(s, pEnchantItem, pEnchantEntry, pEnchantWrites, pOldIDs, pOldDurations, pOldCharges)

	// Phase 2: pure-database persistence, retried on deadlock.
	if err := s.server.CharactersStore.RunTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		execTx := func(query string, args ...interface{}) error {
			_, err := tx.ExecContext(txCtx, query, args...)
			return err
		}

		if err := execTx("UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID); err != nil {
			return err
		}
		if err := execTx("UPDATE characters SET money = ? WHERE guid = ?", partner.player.Money, partner.playerGUID); err != nil {
			return err
		}

		for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
			if it, ok := s.trade.Items[slot]; ok {
				if err := execTx("DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, it.ItemGUID); err != nil {
					return err
				}
			}
			if it, ok := partner.trade.Items[slot]; ok {
				if err := execTx("DELETE FROM character_inventory WHERE guid = ? AND item = ?", partner.playerGUID, it.ItemGUID); err != nil {
					return err
				}
			}
		}

		for slot := uint8(0); slot < tradeSlotTradedCount; slot++ {
			if it, ok := s.trade.Items[slot]; ok {
				targetLoc := partnerSlots[sTransferSlots[slot]]
				// Execute trade: C++ stamps the giver's GUID as ITEM_FIELD_GIFTCREATOR
				// on each traded item (TradeHandler.cpp:483).
				if err := execTx("UPDATE item_instance SET owner_guid = ?, giftCreatorGuid = ? WHERE guid = ?", partner.playerGUID, s.playerGUID, it.ItemGUID); err != nil {
					return err
				}
				// Item::SaveToDB (Item.cpp:369-375): a wrapped item's
				// character_gifts row follows the new owner
				// (CHAR_UPD_GIFT_OWNER).
				if err := execTx("UPDATE character_gifts SET guid = ? WHERE item_guid = ?", partner.playerGUID, it.ItemGUID); err != nil {
					return err
				}
				// Reference: TradeHandler.cpp:225-230 (moveItems) — a
				// BOP-tradeable item rebases CREATE_PLAYED_TIME onto the new
				// owner's played-time clock so the 2h soulbound-trade window
				// survives the owner change: new = receiverTotal -
				// (giverTotal - old).
				var bopFlags, played int64
				if err := tx.QueryRowContext(txCtx, "SELECT flags, COALESCE(playedTime, 0) FROM item_instance WHERE guid = ?", it.ItemGUID).Scan(&bopFlags, &played); err == nil && bopFlags&int64(itemInstanceFlagBOPTradeable) != 0 {
					// C++ applies no clamp here: the subtraction is uint32 arithmetic
					// (TradeHandler.cpp:155-156), and the wrap is what keeps
					// CheckSoulboundTradeExpire (Item.cpp:1188-1195) reading the
					// window correctly when the item predates the new owner's
					// played time. A clamp-to-0 mints a fresh 2h window on a
					// young character instead.
					newPlayed := int64(uint32(int64(partner.player.TotalPlayedTime) - (int64(s.player.TotalPlayedTime) - played)))
					if err := execTx("UPDATE item_instance SET playedTime = ? WHERE guid = ?", newPlayed, it.ItemGUID); err != nil {
						return err
					}
				}
				// Player::MoveItemFromInventory (Player.cpp:12588-12595) runs
				// Item::SetNotRefundable on every traded item: the refundable
				// flag is cleared and the refund DB row deleted.
				if err := execTx("UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), it.ItemGUID); err != nil {
					return err
				}
				if err := execTx("DELETE FROM item_refund_instance WHERE item_guid = ?", it.ItemGUID); err != nil {
					return err
				}
				if err := execTx("INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", partner.playerGUID, targetLoc.bagKey, targetLoc.slot, it.ItemGUID); err != nil {
					return err
				}
			}
			if it, ok := partner.trade.Items[slot]; ok {
				targetLoc := sSlots[partnerTransferSlots[slot]]
				// Execute trade: C++ stamps the giver's GUID as ITEM_FIELD_GIFTCREATOR
				// on each traded item (TradeHandler.cpp:488).
				if err := execTx("UPDATE item_instance SET owner_guid = ?, giftCreatorGuid = ? WHERE guid = ?", s.playerGUID, partner.playerGUID, it.ItemGUID); err != nil {
					return err
				}
				if err := execTx("UPDATE character_gifts SET guid = ? WHERE item_guid = ?", s.playerGUID, it.ItemGUID); err != nil {
					return err
				}
				// BOP-tradeable played-time rebase onto the new owner's clock
				// (TradeHandler.cpp:225-230, mirror of the giver's arm above).
				var bopFlags, played int64
				if err := tx.QueryRowContext(txCtx, "SELECT flags, COALESCE(playedTime, 0) FROM item_instance WHERE guid = ?", it.ItemGUID).Scan(&bopFlags, &played); err == nil && bopFlags&int64(itemInstanceFlagBOPTradeable) != 0 {
					// C++ applies no clamp here: the subtraction is uint32 arithmetic
					// (TradeHandler.cpp:155-156), and the wrap is what keeps
					// CheckSoulboundTradeExpire (Item.cpp:1188-1195) reading the
					// window correctly when the item predates the new owner's
					// played time. A clamp-to-0 mints a fresh 2h window on a
					// young character instead.
					newPlayed := int64(uint32(int64(s.player.TotalPlayedTime) - (int64(partner.player.TotalPlayedTime) - played)))
					if err := execTx("UPDATE item_instance SET playedTime = ? WHERE guid = ?", newPlayed, it.ItemGUID); err != nil {
						return err
					}
				}
				// Player::MoveItemFromInventory (Player.cpp:12588-12595) runs
				// Item::SetNotRefundable on every traded item: the refundable
				// flag is cleared and the refund DB row deleted.
				if err := execTx("UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), it.ItemGUID); err != nil {
					return err
				}
				if err := execTx("DELETE FROM item_refund_instance WHERE item_guid = ?", it.ItemGUID); err != nil {
					return err
				}
				if err := execTx("INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, targetLoc.bagKey, targetLoc.slot, it.ItemGUID); err != nil {
					return err
				}
			}
		}

		// Deferred-spell enchantment writes (TradeHandler.cpp:524-526), the
		// DB half of the plan computed above.
		if sEnchantStr != "" {
			if err := execTx("UPDATE item_instance SET enchantments = ? WHERE guid = ?", sEnchantStr, sEnchantItem); err != nil {
				return err
			}
		}
		if pEnchantStr != "" {
			if err := execTx("UPDATE item_instance SET enchantments = ? WHERE guid = ?", pEnchantStr, pEnchantItem); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		clearAcceptTradeMode(s, partner)
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		_ = partner.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
		s.trade = nil
		partner.trade = nil
		return
	}

	// Deferred-spell reagent take (Spell::_cast else branch,
	// Spell.cpp:3459-3463): each side's deferred spell prepares under
	// TRIGGERED_FULL_MASK after the item moves, so its reagents are taken
	// here — after the trade persistence succeeds (a failed trade never
	// prepares the spell) and before the accept-process cleanup below.
	s.takeDeferredTradeSpellReagents(ctx)
	partner.takeDeferredTradeSpellReagents(ctx)

	// Reference: TradeHandler.cpp:537-538 — TRADE_COMPLETE goes to the
	// trader's session first, then to self.
	_ = partner.sendTradeStatus(tradeStatusTradeComplete, 0, 0, 0, 0, 0)
	_ = s.sendTradeStatus(tradeStatusTradeComplete, 0, 0, 0, 0, 0)

	_ = s.sendInventoryItems(ctx)
	_ = partner.sendInventoryItems(ctx)
	s.sendPlayerMoneyUpdate()
	partner.sendPlayerMoneyUpdate()
	s.syncEquipmentCache(ctx)
	partner.syncEquipmentCache(ctx)
	s.sendPlayerUpdate()
	partner.sendPlayerUpdate()

	// Cleanup: leave the accept process (TradeHandler.cpp:529) before the
	// trade state is torn down.
	clearAcceptTradeMode(s, partner)
	s.trade = nil
	partner.trade = nil
	s.debug("trade completed successfully", "player1", s.accountName, "player2", partner.accountName)
}

// handleUnacceptTrade processes CMSG_UNACCEPT_TRADE (0x11B).
// Reference: WorldSession::HandleUnacceptTradeOpcode (TradeHandler.cpp:552).
func (s *session) handleUnacceptTrade(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil {
		return true
	}
	s.trade.Accepted = false
	// Reference: WorldSession::HandleUnacceptTradeOpcode (TradeHandler.cpp:552-558)
	// -> TradeData::SetAccepted(false, forTrader=true) (TradeData.cpp:122-133):
	// only the un-acceptor's own accepted state clears; TRADE_STATUS_BACK_TO_TRADE
	// goes to the trader (partner) alone. The partner's accepted flag is untouched.
	if s.trade.Partner != nil {
		_ = s.trade.Partner.sendTradeStatus(tradeStatusBackToTrade, 0, 0, 0, 0, 0)
	}
	return true
}

// handleCancelTrade processes CMSG_CANCEL_TRADE (0x11C).
// Reference: WorldSession::HandleCancelTradeOpcode (TradeHandler.cpp:583).
// cancelTrade mirrors Player::TradeCancel (Player.cpp:13709): tears the
// trade down and answers TRADE_STATUS_TRADE_CANCELED (== C++
// SendCancelTrade) to the partner; with sendback=true the cancelling
// player's own client is answered too. The CMSG_CANCEL_TRADE path calls
// with sendback=true; the taxi flight-start path (Player.cpp:21586) calls
// TradeCancel(true) unconditionally because the client closes its trade
// window when the taxi map opens but cheating tools can reopen it. The logout
// teardown (characters.go completeLogoutWithPacket) calls cancelTrade(false),
// matching Player::CleanupsBeforeDelete (Player.cpp:471) -> TradeCancel(false):
// the logging-out player gets no packet, only the trader. SendCancelTrade's
// PlayerRecentlyLoggedOut/PlayerLogout skip has no Go model (transient session
// logout state) — packets go out unconditionally.
func (s *session) cancelTrade(sendback bool) {
	if s.trade == nil {
		return
	}
	partner := s.trade.Partner
	if s.server != nil {
		for guid := range s.trade.InTradeItems {
			s.server.removeTradeInTrade(guid)
		}
		if partner != nil && partner.trade != nil {
			for guid := range partner.trade.InTradeItems {
				s.server.removeTradeInTrade(guid)
			}
		}
	}
	if sendback {
		_ = s.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
	}
	s.trade = nil
	if partner != nil {
		partner.trade = nil
		_ = partner.sendTradeStatus(tradeStatusTradeCanceled, 0, 0, 0, 0, 0)
	}
}

func (s *session) handleCancelTrade(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil || s.trade == nil {
		return true
	}
	s.cancelTrade(true)
	return true
}

// sendTradeStatusExtended sends SMSG_TRADE_STATUS_EXTENDED (0x121).
// Reference: WorldSession::SendUpdateTrade (TradeHandler.cpp:75).
func (s *session) sendTradeStatusExtended(traderData bool) {
	if s.trade == nil || s.trade.Partner == nil {
		return
	}
	data := s.trade
	if traderData {
		data = s.trade.Partner.trade
	}
	if data == nil {
		return
	}
	buf := protocol.NewBuffer(256)
	if traderData {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(0)              // tradeID
	buf.WriteU32(tradeSlotCount) // tradeSlotCount
	buf.WriteU32(tradeSlotCount) // tradeSlotCount
	buf.WriteU32(data.Money)
	buf.WriteU32(data.SpellID) // spell (TradeData::GetSpell, TradeHandler.cpp:85)
	for i := uint8(0); i < tradeSlotCount; i++ {
		buf.WriteU8(i)
		if it, ok := data.Items[i]; ok {
			buf.WriteU32(it.ItemEntry)
			buf.WriteU32(it.DisplayID)
			buf.WriteU32(it.StackCount)
			if it.Wrapped {
				buf.WriteU32(1) // wrapped: hide stats but show giftcreator name
			} else {
				buf.WriteU32(0)
			}
			buf.WriteU64(it.GiftCreatorGUID) // giftCreator (SendUpdateTrade, TradeHandler.cpp:98)
			buf.WriteU32(it.EnchantID)       // permEnchant
			for j := 0; j < 3; j++ {
				buf.WriteU32(it.GemSocketIDs[j]) // gem sockets (SendUpdateTrade, TradeHandler.cpp:96-97)
			}
			buf.WriteU64(it.CreatorGUID) // creator (SendUpdateTrade, TradeHandler.cpp:101)
			buf.WriteU32(it.Charges)     // charges: uint32(item->GetSpellCharges())
			// (Item.h:159, index 0), resolved from the item_instance.charges
			// 5-slot column with template defaults (parseItemSpellCharges).
			buf.WriteU32(0) // suffixFactor: no Go model (no item_instance column)
			buf.WriteU32(it.RandomPropertyID)
			buf.WriteU32(it.LockID)
			buf.WriteU32(it.MaxDurability)
			buf.WriteU32(it.Durability)
		} else {
			for j := 0; j < 18; j++ {
				buf.WriteU32(0)
			}
		}
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_TRADE_STATUS_EXTENDED), buf.Bytes(), true)
}

// notifyTradePartnerUpdate mirrors TradeData::Update(true)
// (TradeData.cpp:119-125): only the trader's (partner's) session receives
// the extended update carrying the changer's data. The SetItem/SetMoney
// paths use this — C++ sends no extended update back to the changing
// player's own client there (SetSpell is the only path that updates both
// sides, and it keeps the two-call order in setTradeSpell).
func (s *session) notifyTradePartnerUpdate() {
	if s.trade != nil && s.trade.Partner != nil {
		s.trade.Partner.sendTradeStatusExtended(true)
	}
}
