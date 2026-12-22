package world

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	questRewardItems       = 4
	questChoiceItems       = 6
	questRewardFactions    = 5
	questDetailEmotes      = 4
	questAutoCompleteFlags = 0x00010000
	questFlagsAutoAccept   = 0x00080000 // QUEST_FLAGS_AUTO_ACCEPT (QuestDef.h:151)
	questFlagsPartyAccept  = 0x00000002 // QUEST_FLAGS_PARTY_ACCEPT (QuestDef.h:133)
	questFlagsSharable     = 0x00000008 // QUEST_FLAGS_SHARABLE (QuestDef.h:135)
)

// Quest::HasSpecialFlag bits used by the timed-quest model (QuestDef.h:173-175).
const (
	questSpecialFlagsTimed            = 0x400  // QUEST_SPECIAL_FLAGS_TIMED
	questSpecialFlagsCompletedAtStart = 0x1000 // QUEST_SPECIAL_FLAGS_COMPLETED_AT_START
)

// addTimedQuest mirrors Player::AddTimedQuest (Player.h:1318):
// m_timedquests.insert(questId).
func (s *session) addTimedQuest(questID uint32) {
	if s == nil {
		return
	}
	s.timedQuestsMu.Lock()
	if s.timedQuests == nil {
		s.timedQuests = make(map[uint32]struct{})
	}
	s.timedQuests[questID] = struct{}{}
	s.timedQuestsMu.Unlock()
}

// removeTimedQuest mirrors Player::RemoveTimedQuest (Player.h:1319):
// m_timedquests.erase(questId).
func (s *session) removeTimedQuest(questID uint32) {
	if s == nil {
		return
	}
	s.timedQuestsMu.Lock()
	delete(s.timedQuests, questID)
	s.timedQuestsMu.Unlock()
}

// questTimedRemainingMs reports the milliseconds left on a timed quest whose
// quest-log TIME field holds the absolute expiry epoch (Player::AddQuest,
// Player.cpp:15258).
func questTimedRemainingMs(timer, now uint32) int64 {
	return (int64(timer) - int64(now)) * 1000
}

// updateTimedQuests mirrors the timed-quest block of Player::Update
// (Player.cpp:1096-1113), run on the world tick: every timed quest whose
// remaining time fits inside the tick diff fails via Player::FailQuest.
func (s *Server) updateTimedQuests(ctx context.Context, diff time.Duration) {
	now := uint32(time.Now().Unix())
	diffMs := diff.Milliseconds()
	s.sessionsMu.RLock()
	type expiry struct {
		sess    *session
		questID uint32
	}
	var due []expiry
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil {
			continue
		}
		sess.timedQuestsMu.Lock()
		for questID := range sess.timedQuests {
			var timer uint32
			for slot := 0; slot < playerQuestLogSlots; slot++ {
				if sess.player.QuestLog[slot].QuestID == questID {
					timer = sess.player.QuestLog[slot].Timer
					break
				}
			}
			// C++: q_status.Timer <= p_time → FailQuest. The Go log slot
			// TIME is the absolute expiry epoch, so the remaining
			// milliseconds come from timer - now.
			if questTimedRemainingMs(timer, now) <= diffMs {
				due = append(due, expiry{sess, questID})
			}
		}
		sess.timedQuestsMu.Unlock()
	}
	s.sessionsMu.RUnlock()
	for _, e := range due {
		e.sess.failQuest(ctx, e.questID)
	}
}

// restoreTimedQuests mirrors the timed-quest arm of Player::_LoadQuestStatus
// (Player.cpp:18734-18742): a timed, unrewarded quest rejoins the timed set
// whatever its status — C++ AddTimedQuest has no status gate, so a COMPLETE
// timed quest with COMPLETED_AT_START still fails on timeout via FailQuest.
// GetQuestRewardStatus is the gate (Player.cpp:16115-16128), not the raw
// rewarded row: a repeatable quest counts as unrewarded, a seasonal quest as
// rewarded while its event cooldown holds. The log-slot timer keeps the DB
// expiry epoch only for such a quest; any other quest loads with timer 0
// (Player.cpp:18744-18747), and an already-expired DB timer becomes Timer=1
// so the next world tick fails the quest.
func (s *session) restoreTimedQuests(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	now := uint32(time.Now().Unix())
	wdb := s.server.WorldStore.DB
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		entry := &state.QuestLog[slot]
		if entry.QuestID == 0 {
			continue
		}
		if s.getQuestRewardStatus(ctx, entry.QuestID) {
			entry.Timer = 0
			continue
		}
		var specialFlags int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", entry.QuestID).Scan(&specialFlags); err != nil || specialFlags&questSpecialFlagsTimed == 0 {
			entry.Timer = 0
			continue
		}
		s.addTimedQuest(entry.QuestID)
		if entry.Timer <= now {
			entry.Timer = 1
		}
	}
}

// failQuest mirrors Player::FailQuest (Player.cpp:15529-15577): only an
// INCOMPLETE quest can fail (or a COMPLETE timed quest with
// COMPLETED_AT_START). The log slot takes Timer=1 + QUEST_STATE_FAIL; timed
// quests leave the timed set with their timer cleared and answer
// SMSG_QUESTUPDATE_FAILEDTIMER (Player::SendQuestTimerFailed,
// Player.cpp:17043) instead of SMSG_QUESTGIVER_QUEST_FAILED.
func (s *session) failQuest(ctx context.Context, questID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	// Player::FailQuest (Player.cpp:15531) returns only when the quest
	// template is missing; a quest with no quest_template_addon row has
	// SpecialFlags 0, so the addon read joins the template and ErrNoRows
	// fires only for a missing template.
	var specialFlags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(qta.SpecialFlags, 0) FROM quest_template qt LEFT JOIN quest_template_addon qta ON qta.ID = qt.ID WHERE qt.ID = ?`, questID).Scan(&specialFlags); err != nil {
		return
	}
	timed := specialFlags&questSpecialFlagsTimed != 0
	status, _ := s.characterQuestStatus(ctx, questID)
	if status != questStatusIncomplete {
		if status != questStatusComplete || !timed || specialFlags&questSpecialFlagsCompletedAtStart == 0 {
			return
		}
	}
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		_, _ = cdb.ExecContext(ctx, "UPDATE character_queststatus SET status = ? WHERE guid = ? AND quest = ?", questStatusFailed, s.playerGUID, questID)
		if timed {
			// Player::FailQuest (Player.cpp:15557-15561): a timed
			// quest's Timer is zeroed on fail, so the next
			// _SaveQuestStatus persists timer = GameTime
			// (Player.cpp:20184). Go writes timer only at accept, so
			// persist the fail time here.
			_, _ = cdb.ExecContext(ctx, "UPDATE character_queststatus SET timer = ? WHERE guid = ? AND quest = ?", time.Now().Unix(), s.playerGUID, questID)
		}
	}
	// Player::FailQuest (Player.cpp:15543): the FAILED transition runs
	// through Player::SetQuestStatus (update=true) — SendQuestUpdate first
	// (Player.cpp:16179), then OnQuestStatusChange — before the log-slot
	// and destroy arms.
	s.sendQuestUpdate(ctx, questID)
	s.triggerPlayerEvent(ctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), questID)
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		if s.player.QuestLog[slot].QuestID == questID {
			s.player.QuestLog[slot].Timer = 1
			// Player::SetQuestSlotState (Player.cpp:16476) is SetFlag: the
			// FAIL bit is ORed on, so failing a COMPLETE timed
			// completed-at-start quest keeps the COMPLETE bit (state 3).
			s.player.QuestLog[slot].State |= questSlotStateFail
			s.sendPlayerQuestLogUpdate(slot)
			break
		}
	}
	if timed {
		s.removeTimedQuest(questID)
		packet := protocol.NewBuffer(4)
		packet.WriteU32(questID)
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTUPDATE_FAILEDTIMER), packet.Bytes(), true)
	} else {
		packet := protocol.NewBuffer(8)
		packet.WriteU32(questID)
		packet.WriteU32(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_QUEST_FAILED), packet.Bytes(), true)
	}
	s.destroyQuestItems(ctx, questID)
}

// QuestFailedReason values for SMSG_QUESTGIVER_QUEST_INVALID (QuestDef.h:48).
const (
	questInvalidDontHaveReq    = 0
	questInvalidLowLevel       = 1
	questInvalidAlreadyDone    = 7
	questInvalidAlreadyOn      = 13
	questInvalidDailyRemaining = 26
	// questInvalidSilent is not a QuestFailedReason value: CanRewardQuest arms
	// whose C++ msg path sends nothing report it so the caller skips
	// SMSG_QUESTGIVER_QUEST_INVALID.
	questInvalidSilent = 0xFFFFFFFF
)

type questRewardItem struct {
	ID        uint32
	Quantity  uint32
	DisplayID uint32
}

type questDescEmote struct {
	Type  uint32
	Delay uint32
}

type questDetailData struct {
	ID                    uint32
	Title                 string
	Objectives            string
	Details               string
	Flags                 uint32
	SuggestedGroupNum     uint32
	RewardMoney           uint32
	RequiredMoney         uint32
	RewardXPDifficulty    uint32
	RewardBonusMoney      uint32
	RewardDisplaySpell    uint32
	RewardSpell           int32
	RewardHonor           uint32
	RewardKillHonor       float32
	RewardTitleID         uint32
	RewardTalents         uint32
	RewardArenaPoints     int32
	RewardItems           []questRewardItem
	ChoiceItems           []questRewardItem
	RewardFactionID       [questRewardFactions]uint32
	RewardFactionValue    [questRewardFactions]int32
	RewardFactionOverride [questRewardFactions]int32
	DescEmotes            [questDetailEmotes]questDescEmote
	// PacketReward* are the Quest::BuildQuestRewards wire values
	// (QuestDef.cpp:266-270): GetRewOrReqMoney, GetXPReward and
	// 10 * CalculateHonorGain — not the raw template columns above, which
	// the grant path still needs (difficulty index, signed money).
	PacketRewardMoney int32
	PacketRewardXP    uint32
	PacketRewardHonor uint32
}

// sendQuestGiverQuestInvalid mirrors Player::SendCanTakeQuestResponse
// (Player.cpp:17054): SMSG_QUESTGIVER_QUEST_INVALID carries only the
// QuestFailedReason.
func (s *session) sendQuestGiverQuestInvalid(reason uint32) bool {
	packet := protocol.NewBuffer(4)
	packet.WriteU32(reason)
	return s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_QUEST_INVALID), packet.Bytes(), true) == nil
}

func (s *session) handleQuestgiverQueryQuest(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	guid, err := reader.ReadU64()
	if err != nil {
		return true
	}
	questID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if len(payload) > 12 {
		if _, err := reader.ReadU8(); err != nil {
			return true
		}
	}
	// TrinityCore HandleQuestgiverQueryQuestOpcode (QuestHandler.cpp:239-244)
	// resolves TYPEMASK_UNIT | TYPEMASK_GAMEOBJECT | TYPEMASK_ITEM and closes
	// the menu unless the object starts the quest or is involved in it. Go
	// previously resolved creatures only, so gameobject and item givers were
	// always answered with a menu close.
	if !s.questGiverObjectHasQuest(ctx, guid, questID) {
		return s.sendGossipComplete()
	}
	// TrinityCore HandleQuestgiverQueryQuestOpcode (QuestHandler.cpp:233) gates the
	// details on CanTakeQuest(quest, true): already-on, already-done, and failed
	// requirement checks reply with SMSG_QUESTGIVER_QUEST_INVALID instead of the
	// details, and the opcode never routes into the CompleteQuest path.
	status, _ := s.characterQuestStatus(ctx, questID)
	if status != 0 && status != questStatusRewarded {
		return s.sendQuestGiverQuestInvalid(questInvalidAlreadyOn)
	}
	if s.isQuestRewarded(ctx, questID) {
		return s.sendQuestGiverQuestInvalid(questInvalidAlreadyDone)
	}
	if canTake, err := s.canTakeQuest(ctx, questID); err != nil || !canTake {
		if err != nil {
			s.debug("quest details failed", "account", s.accountName, "quest", questID, "error", err)
			return true
		}
		// Go's canTakeQuest does not report which Satisfy* check failed, so the
		// generic INVALIDREASON_DONT_HAVE_REQ goes out where C++ sends the specific
		// reason.
		return s.sendQuestGiverQuestInvalid(questInvalidDontHaveReq)
	}
	data, err := s.loadQuestDetailData(ctx, questID)
	if errors.Is(err, sql.ErrNoRows) {
		// QuestHandler.cpp:248 — a missing quest template ends the handler
		// silently; C++ sends nothing here (no details, no close).
		return true
	}
	if err != nil {
		s.debug("quest details failed", "account", s.accountName, "quest", questID, "error", err)
		return true
	}

	// In TrinityCore Player.cpp:14836 and HandleQuestgiverQueryQuestOpcode
	// (QuestHandler.cpp:257), if quest is AutoAccept, add it upon viewing
	// details — but only behind the full CanAddQuest(msg=true) gate. Go
	// auto-accepted on the SpecialFlags bit alone, so a full quest log or an
	// unstoreable source item still added the quest (with the C++ SMSG_QUESTLOG_FULL
	// / equip-error feedback missing).
	var specialFlags int64
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT SpecialFlags FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
	// Quest::IsAutoAccept (QuestDef.cpp:310-313) is HasFlag(QUEST_FLAGS_AUTO_ACCEPT);
	// Quest::LoadQuestTemplateAddon (QuestDef.cpp:193) folds
	// QUEST_SPECIAL_FLAGS_AUTO_ACCEPT (0x4) into _flags at load, so Go (raw DB
	// read) must OR both legs. Go checked only the SpecialFlags leg, so quests
	// flagged via quest_template.Flags never auto-accepted here.
	if (data.Flags&questFlagsAutoAccept != 0 || specialFlags&4 != 0) && s.canAddQuest(ctx, questID, true) {
		s.addQuestToPlayer(ctx, questID, guid)
		// Eluna CREATURE_EVENT_ON_QUEST_ACCEPT (event 31), fired from
		// Player::AddQuestAndCheckCompletion (Player.cpp:15119 region).
		s.fireCreatureQuestHook(ctx, guid, scripting.CreatureEventOnQuestAccept, s.luaQuest(ctx, questID))
		// SmartAI::OnQuestAccept twin (SmartAI.cpp:777-780).
		if motion := s.findCreatureMotion(guid); motion != nil {
			s.server.smartQuestAccepted(ctx, motion, s.playerGUID, questID)
		}
		s.fireGameObjectQuestHook(ctx, guid, scripting.GameObjectEventOnQuestAccept, s.luaQuest(ctx, questID))
		// Eluna ITEM_EVENT_ON_QUEST_ACCEPT (event 3), fired from the
		// TYPEID_ITEM/TYPEID_CONTAINER arm of Player::AddQuestAndCheckCompletion
		// (Player.cpp:15128); fires only for item giver GUIDs.
		s.fireItemQuestHook(ctx, guid, questID)
	}

	// TrinityCore HandleQuestgiverQueryQuestOpcode (QuestHandler.cpp:233): quests
	// with QUEST_FLAGS_AUTOCOMPLETE send RequestItems (collapsing to OfferReward
	// when no items are required and the quest is complete, as
	// PlayerMenu::SendQuestGiverRequestItems does in GossipDef.cpp:471) instead
	// of the details packet.
	if data.Flags&questAutoCompleteFlags != 0 {
		view, err := s.loadQuestRewardView(ctx, questID)
		if err != nil {
			s.debug("quest details failed", "account", s.accountName, "quest", questID, "error", err)
			return true
		}
		canComplete := s.canCompleteQuest(ctx, questID)
		if len(view.RequiredItems) == 0 && canComplete {
			return s.sendQuestOfferReward(view, guid, true)
		}
		return s.sendQuestRequestItems(view, guid, canComplete, true)
	}

	return s.sendQuestGiverQuestDetails(ctx, guid, data, true)
}

// sendQuestGiverQuestDetails mirrors Player::SendQuestGiverQuestDetails
// (PlayerMenu): the raw quest-details packet with no CanTakeQuest gate.
// The query opcode calls it after its own gates; the single-quest fast-open
// arm of Player::SendPreparedQuest (Player.cpp:14840) calls it directly.
func (s *session) sendQuestGiverQuestDetails(ctx context.Context, guid uint64, data questDetailData, activateAccept bool) bool {
	packet := buildQuestGiverDetails(data, guid, s.sharingQuestSender, activateAccept)
	s.debug("quest details response", "account", s.accountName, "quest", data.ID)
	return s.write(uint16(protocol.OpcodeSMSG_QUEST_GIVER_QUEST_DETAILS), packet, true) == nil
}

// rejectQuestgiverAccept mirrors the CLOSE_GOSSIP_CLEAR_SHARING_INFO
// lambda of WorldSession::HandleQuestgiverAcceptQuestOpcode
// (QuestHandler.cpp:131-135): every rejection arm closes the gossip window
// AND clears the quest-sharing info. Go's arms closed the window but left a
// stale sharing offer behind, so a later confirm-accept could bind to a
// sharer from a quest that was never taken.
func (s *session) rejectQuestgiverAccept() bool {
	s.sharingQuestID = 0
	s.sharingQuestSender = 0
	return s.sendGossipComplete()
}

// satisfyQuestLog mirrors Player::SatisfyQuestLog (Player.cpp:15645-15657):
// a free quest-log slot must exist; msg=true answers SMSG_QUESTLOG_FULL,
// matching C++'s SendDirectMessage of the empty packet.
func (s *session) satisfyQuestLog(msg bool) bool {
	if s.player != nil {
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			if s.player.QuestLog[slot].QuestID == 0 {
				return true
			}
		}
	}
	if msg {
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTLOG_FULL), nil, true)
	}
	return false
}

// canAddQuest mirrors Player::CanAddQuest (Player.cpp:14946-14967): the log
// must have a free slot (SatisfyQuestLog) and the quest's source item must
// fit (CanStoreNewItem). EQUIP_ERR_CANT_CARRY_MORE_OF_THIS still allows the
// add — the player already holds the max. C++ runs this gate in
// HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:153) before
// AddQuestAndCheckCompletion; Go ran no gate at all, so a full quest log
// wrote the character_queststatus row and granted the source item even
// though the slot claim silently dropped them.
func (s *session) canAddQuest(ctx context.Context, questID uint32, msg bool) bool {
	if !s.satisfyQuestLog(msg) {
		return false
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	var srcItem, srcCount int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(StartItem, 0) FROM quest_template WHERE ID = ?", questID).Scan(&srcItem); err != nil || srcItem <= 0 {
		return true
	}
	// Quest::GetSrcItemCount (QuestDef.cpp:190) reads ProvidedItemCount
	// from quest_template_addon, not quest_template: the old
	// StartItemCount column does not exist in either schema, so the
	// query failed and the store gate was silently skipped.
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ProvidedItemCount, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&srcCount)
	// ObjectMgr load-time validation (ObjectMgr.cpp:4896-4900) zeroes
	// StartItem when the item template is missing, so a quest whose
	// source item has no template skips the store gate entirely.
	var startQuest int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(StartQuest, 0) FROM item_template WHERE entry = ?", srcItem).Scan(&startQuest); err != nil {
		return true
	}
	count := uint32(srcCount)
	if count == 0 {
		count = 1
	}
	switch res := s.canStoreNewItem(ctx, s.playerGUID, uint32(srcItem), count); res {
	case equipErrOk, equipErrCantCarryMoreOfThis:
		return true
	default:
		// Player::CanAddQuest (Player.cpp:14958-14962) sends the equip
		// error unconditionally on a store failure — the msg parameter
		// only gates SatisfyQuestLog above.
		s.sendEquipError(res, 0)
		return false
	}
}

// canInteractWithQuestGiver mirrors Player::CanInteractWithQuestGiver
// (Player.cpp:2296-2312): the WPE guard HandleQuestgiverAcceptQuestOpcode
// runs (QuestHandler.cpp:149) before the quest template is even loaded.
// Creatures need the QUESTGIVER npc flag inside interaction range, GOs the
// QUESTGIVER type on the player's map/instance in range, players need both
// parties alive, items only the accepting player. The player-giver share
// validation (CanShareQuest/IsInSameRaidWith, QuestHandler.cpp:138-151)
// belongs to handleQuestConfirmAccept, Go's share-accept path.
func (s *session) canInteractWithQuestGiver(ctx context.Context, guid uint64) bool {
	if s == nil || s.player == nil {
		return false
	}
	high := uint16(guid >> 48)
	switch {
	case high == 0x4000:
		return s.player.Health > 0
	case high == 0x0000 && guid != 0:
		giver := s.server.findSessionByGUID(guid)
		return s.player.Health > 0 && giver != nil && giver.player != nil && giver.player.Health > 0
	case high == 0xF110:
		// Player::CanInteractWithQuestGiver (Player.cpp:2301) -> TYPEID_GAMEOBJECT
		// -> GetGameObjectIfCanInteractWith -> the in-flight gate
		// (Player.cpp:2371). The player-giver and item-giver arms above have
		// no such gate in C++ (IsAlive-only).
		if s.isInFlight() {
			return false
		}
		if s.server == nil {
			return false
		}
		entry := uint32((guid >> 24) & 0x00FFFFFF)
		low := uint32(guid & 0x00FFFFFF)
		goState, err := s.server.getOrLoadGameObjectState(ctx, guid, low, entry, s.player.Map, s.player.InstanceID)
		if err != nil || goState == nil || goState.IconName == "Point" || goState.Type != GameObjectTypeQuestGiver {
			return false
		}
		if goState.Map != s.player.Map || goState.InstanceID != s.player.InstanceID ||
			distance3D(s.player.X, s.player.Y, s.player.Z, goState.X, goState.Y, goState.Z) > 10.0 {
			return false
		}
		return true
	default:
		creature := s.luaCreature(ctx, guid)
		if creature == nil || !s.canInteractWithCreature(ctx, creature) {
			return false
		}
		return objectUint32OrZero(creature, "NPCFlags")&npcFlagQuestgiver != 0
	}
}

// checkPlayerQuestGiverGates mirrors the player-giver arm of
// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:138-151):
// when the accept arrives with a player's GUID (a quest shared through the
// details dialog carries the sharer's GUID in InformUnit), the giver must be
// online, the taker's sharing info must name this giver (or be unset), the
// giver must be able to share the quest, and both must be in the same group
// (Player::IsInSameRaidWith — same group in Go's model).
func (s *session) checkPlayerQuestGiverGates(ctx context.Context, giverGUID uint64, questID uint32) bool {
	if s.server == nil {
		return false
	}
	giver := s.server.findSessionByGUID(giverGUID)
	if giver == nil || giver.player == nil {
		return false
	}
	if s.sharingQuestSender != 0 && s.sharingQuestSender != giverGUID {
		return false
	}
	if !giver.canShareQuest(ctx, questID) {
		return false
	}
	if s.groupID == 0 || giver.groupID != s.groupID {
		return false
	}
	return true
}

// isActiveQuest mirrors Player::IsActiveQuest (Player.cpp:14888-14891):
// presence in the active status map only. characterQuestStatus reports
// QUEST_STATUS_REWARDED through getQuestRewardStatus for a turned-in
// quest, so a bare != 0 test would treat a rewarded quest as active —
// C++ removed it from m_QuestStatus at reward (Player.cpp:15460).
func (s *session) isActiveQuest(ctx context.Context, questID uint32) bool {
	st, _ := s.characterQuestStatus(ctx, questID)
	return st != 0 && st != questStatusRewarded
}

// canShareQuest mirrors Player::CanShareQuest (Player.cpp:16145): the quest
// must carry QUEST_FLAGS_SHARABLE and the giver must have it active. A
// pooled quest that is not currently active (Wintergrasp/Dalaran weekly
// rotation) cannot be shared: C++ answers the sharer with
// QUEST_PARTY_MSG_CANT_BE_SHARED_TODAY from inside CanShareQuest, so the
// push goes out here, on the giver's session, before returning false.
func (s *session) canShareQuest(ctx context.Context, questID uint32) bool {
	data, err := s.loadQuestDetailData(ctx, questID)
	if err != nil || data.Flags&questFlagsSharable == 0 {
		return false
	}
	if !s.isActiveQuest(ctx, questID) {
		return false
	}
	if !s.isQuestPoolActive(ctx, questID) {
		if s.player != nil {
			s.sendPushToPartyResponse(s.playerGUID, QuestPartyMsgCantBeSharedToday)
		}
		return false
	}
	return true
}

// isQuestPoolActive mirrors QuestPoolMgr::IsQuestActive (QuestPools.cpp:287):
// a quest in no pool is always active; a pooled quest is active only while
// it is in the pool's saved active set (pool_quest_save, characters DB).
// QuestPoolMgr::LoadFromDB (QuestPools.cpp:78-260) only pools daily, weekly
// and monthly quests, drops pools with no template row, and regenerates the
// active set (persisting it) when the saved set is empty or its active
// index count disagrees with numActive — the same rules apply here, lazily,
// because Go has no pool-manager load step.
func (s *session) isQuestPoolActive(ctx context.Context, questID uint32) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	var poolID int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT poolId FROM quest_pool_members WHERE questId = ?", questID).Scan(&poolID); err != nil {
		return true // not pooled (or unreadable): C++ returns true for unpooled quests
	}
	if !s.isQuestRotationEligible(ctx, questID) {
		return true // C++ LoadFromDB never admits a non-daily/weekly/monthly quest to a pool
	}
	members, numActive, ok := s.loadQuestPoolMembers(ctx, uint32(poolID))
	if !ok {
		return true // no template row: C++ LoadFromDB drops the pool's members
	}
	saved := make(map[uint32]bool)
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest_id FROM pool_quest_save WHERE pool_id = ?", poolID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var savedQuest int64
			// A saved quest outside the pool is dropped, matching the
			// LoadFromDB warning arm (QuestPools.cpp:224-228).
			if rows.Scan(&savedQuest) == nil {
				if _, inPool := members[uint32(savedQuest)]; inPool {
					saved[uint32(savedQuest)] = true
				}
			}
		}
	}
	activeIndices := make(map[int]bool)
	for quest := range saved {
		activeIndices[members[quest]] = true
	}
	// LoadFromDB post-processing (QuestPools.cpp:201-214): an empty saved
	// set, or one whose active index count disagrees with numActive,
	// regenerates the pool and persists the new active set.
	if len(saved) == 0 || len(activeIndices) != numActive {
		saved = s.regenerateQuestPool(ctx, uint32(poolID), members, numActive)
	}
	return saved[questID]
}

// questPoolActive is the session-less form of isQuestPoolActive for
// Server-level readers (Lua HasQuest bridges): Quest::IsTakingQuestEnabled
// (QuestDef.cpp:230-236) gates every starter-relation read, because
// GetGOQuestRelations/GetCreatureQuestRelations pass onlyActive=true
// (ObjectMgr.h:1152,1155) and QuestRelationResult::HasQuest ANDs the
// pool check (ObjectMgr.cpp:8471-8474). Ender relations pass
// onlyActive=false and stay unfiltered.
func (srv *Server) questPoolActive(ctx context.Context, questID uint32) bool {
	if srv == nil {
		return true
	}
	return (&session{server: srv}).isQuestPoolActive(ctx, questID)
}

// isQuestRotationEligible reports whether a quest may belong to a quest pool:
// daily, weekly (quest_template.Flags) or monthly (quest_template_addon
// SpecialFlags), per Quest::IsDailyOrWeekly/IsMonthly (QuestDef.h:288-292)
// as applied by QuestPoolMgr::LoadFromDB (QuestPools.cpp:107-112).
func (s *session) isQuestRotationEligible(ctx context.Context, questID uint32) bool {
	var flags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM quest_template WHERE ID = ?", questID).Scan(&flags); err != nil {
		return false
	}
	if flags&(questFlagsDaily|questFlagsWeekly) != 0 {
		return true
	}
	var specialFlags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags); err == nil && specialFlags&questSpecialMonthly != 0 {
		return true
	}
	return false
}

// loadQuestPoolMembers reads one pool's template and members. It returns the
// member quest -> poolIndex map and numActive (clamped to the index count,
// as LoadFromDB does at QuestPools.cpp:172-176), or ok=false when the pool
// has no template row. Non-rotating member quests are skipped, matching the
// LoadFromDB admission check.
func (s *session) loadQuestPoolMembers(ctx context.Context, poolID uint32) (map[uint32]int, int, bool) {
	var numActive int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT numActive FROM quest_pool_template WHERE poolId = ?", poolID).Scan(&numActive); err != nil {
		return nil, 0, false
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT questId, poolIndex FROM quest_pool_members WHERE poolId = ? ORDER BY poolIndex", poolID)
	if err != nil {
		return nil, 0, false
	}
	defer rows.Close()
	members := make(map[uint32]int)
	distinctIndices := make(map[int]bool)
	for rows.Next() {
		var questID, poolIndex int64
		if rows.Scan(&questID, &poolIndex) != nil || questID <= 0 || poolIndex < 0 {
			continue
		}
		if !s.isQuestRotationEligible(ctx, uint32(questID)) {
			continue
		}
		members[uint32(questID)] = int(poolIndex)
		distinctIndices[int(poolIndex)] = true
	}
	if len(distinctIndices) == 0 {
		return members, 0, true
	}
	// LoadFromDB clamps numActive to the member count after dropping empty
	// index slots (QuestPools.cpp:172-176); the distinct-index count is the
	// same bound here.
	if int(numActive) > len(distinctIndices) {
		numActive = int64(len(distinctIndices))
	}
	return members, int(numActive), true
}

// regenerateQuestPool mirrors RegeneratePool + SaveToDB (QuestPools.cpp:36-66):
// numActive member indices are drawn at random (partial Fisher-Yates over
// the index list, urand(i, n) per draw) and every quest at a drawn index
// becomes active; the new set replaces the pool's pool_quest_save rows. It
// returns the new active set.
func (s *session) regenerateQuestPool(ctx context.Context, poolID uint32, members map[uint32]int, numActive int) map[uint32]bool {
	indices := make([]int, 0)
	byIndex := make(map[int][]uint32)
	for quest, index := range members {
		if _, seen := byIndex[index]; !seen {
			indices = append(indices, index)
		}
		byIndex[index] = append(byIndex[index], quest)
	}
	active := make(map[uint32]bool)
	for i := 0; i < numActive && i < len(indices); i++ {
		j := i + rand.Intn(len(indices)-i)
		indices[i], indices[j] = indices[j], indices[i]
		for _, quest := range byIndex[indices[i]] {
			active[quest] = true
		}
	}
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM pool_quest_save WHERE pool_id = ?", poolID)
		for quest := range active {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "INSERT INTO pool_quest_save (pool_id, quest_id) VALUES (?, ?)", poolID, quest)
		}
	}
	return active
}

func (s *session) handleQuestgiverAcceptQuest(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:121):
	// recvData >> guid >> questId >> startCheat throws on a short read, so
	// the handler aborts silently. Go accepted 12-byte payloads and proceeded.
	if len(payload) < 16 {
		return true
	}
	reader := protocol.NewReader(payload)
	guid, err := reader.ReadU64()
	if err != nil {
		return true
	}
	questID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// startCheat is debug-log only in C++; read it so the wire stays exact.
	if _, err := reader.ReadU32(); err != nil {
		return true
	}
	// QuestHandler.cpp:138-151 — the giver can be a player: accepting a quest
	// shared through the details dialog arrives with the sharer's GUID (the
	// packet's InformUnit), not a creature's. The player arm runs its own
	// gates before CanInteractWithQuestGiver and skips the hasQuest check.
	if high := uint16(guid >> 48); high == 0x0000 && guid != 0 {
		if !s.checkPlayerQuestGiverGates(ctx, guid, questID) {
			s.debug("quest accept rejected", "account", s.accountName, "quest", questID, "guid", guid, "reason", "player giver gates failed")
			return s.rejectQuestgiverAccept()
		}
	} else if !s.questgiverStartsQuest(ctx, guid, questID) {
		s.debug("quest accept rejected", "account", s.accountName, "quest", questID, "guid", guid, "reason", "questgiver does not start quest")
		return s.rejectQuestgiverAccept()
	}
	// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:149):
	// the WPE guard runs before the quest template is loaded.
	if !s.canInteractWithQuestGiver(ctx, guid) {
		s.debug("quest accept rejected", "account", s.accountName, "quest", questID, "guid", guid, "reason", "cannot interact with quest giver")
		return s.rejectQuestgiverAccept()
	}
	// QuestHandler.cpp:176 — CanTakeQuest only runs when the quest template
	// loads; a missing template closes gossip and clears sharing silently,
	// with no INVALID packet. Resolve it once for both CanTakeQuest arms.
	templateMissing := false
	if _, derr := s.loadQuestDetailData(ctx, questID); errors.Is(derr, sql.ErrNoRows) {
		templateMissing = true
	}
	// If player is already on this quest, close gossip and return success
	status, _ := s.characterQuestStatus(ctx, questID)
	if status == questStatusIncomplete {
		// QuestHandler.cpp:168-173 + Player::CanTakeQuest (Player.cpp:14934):
		// CanTakeQuest runs with msg=true, so SatisfyQuestStatus answers
		// SMSG_QUESTGIVER_QUEST_INVALID (ALREADY_ON) before the handler
		// closes gossip and clears sharing. The query-quest path already
		// sends it; the accept path dropped it.
		if !templateMissing {
			s.sendQuestGiverQuestInvalid(questInvalidAlreadyOn)
		}
		return s.rejectQuestgiverAccept()
	}
	// TrinityCore re-validates CanTakeQuest on accept before AddQuest.
	canTake, err := s.canTakeQuest(ctx, questID)
	if err != nil || !canTake {
		s.debug("quest accept rejected", "account", s.accountName, "quest", questID, "reason", "canTakeQuest failed", "error", err)
		if err == nil && !templateMissing {
			// QuestHandler.cpp:168-173 — CanTakeQuest(msg=true) answers
			// INVALID before the close+clear: REWARDED reads ALREADY_DONE
			// (SatisfyQuestStatus checks it first, Player.cpp:15880), any
			// other held status reads ALREADY_ON, everything else the
			// generic DONT_HAVE_REQ (the query-quest path's documented
			// approximation for the specific low-level/race reasons).
			if s.isQuestRewarded(ctx, questID) {
				s.sendQuestGiverQuestInvalid(questInvalidAlreadyDone)
			} else if status != 0 {
				s.sendQuestGiverQuestInvalid(questInvalidAlreadyOn)
			} else {
				s.sendQuestGiverQuestInvalid(questInvalidDontHaveReq)
			}
		}
		return s.rejectQuestgiverAccept()
	}
	// QuestHandler.cpp:183-189 — an accept that lands while the player still
	// holds quest-sharing info answers QUEST_PARTY_MSG_ACCEPT_QUEST to the
	// sharer and clears the sharing info, ahead of CanAddQuest.
	if s.sharingQuestSender != 0 && s.server != nil {
		if sharer := s.server.findSessionByGUID(s.sharingQuestSender); sharer != nil {
			sharer.sendPushToPartyResponse(s.playerGUID, QuestPartyMsgAcceptQuest)
			s.sharingQuestID = 0
			s.sharingQuestSender = 0
		}
	}
	// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:191):
	// CanAddQuest gates AddQuestAndCheckCompletion — a full quest log or an
	// unstoreable source item rejects with the window closed and the sharing
	// info cleared.
	if !s.canAddQuest(ctx, questID, true) {
		s.debug("quest accept rejected", "account", s.accountName, "quest", questID, "reason", "canAddQuest failed")
		return s.rejectQuestgiverAccept()
	}
	s.addQuestToPlayer(ctx, questID, guid)
	// Eluna CREATURE_EVENT_ON_QUEST_ACCEPT (event 31), fired from
	// Player::AddQuestAndCheckCompletion after the auto-complete check
	// (Player.cpp:15105-15122).
	s.fireCreatureQuestHook(ctx, guid, scripting.CreatureEventOnQuestAccept, s.luaQuest(ctx, questID))
	// SmartAI::OnQuestAccept twin (SmartAI.cpp:777-780).
	if motion := s.findCreatureMotion(guid); motion != nil {
		s.server.smartQuestAccepted(ctx, motion, s.playerGUID, questID)
	}
	s.fireGameObjectQuestHook(ctx, guid, scripting.GameObjectEventOnQuestAccept, s.luaQuest(ctx, questID))
	// Eluna ITEM_EVENT_ON_QUEST_ACCEPT (event 3), fired from the
	// TYPEID_ITEM/TYPEID_CONTAINER arm of Player::AddQuestAndCheckCompletion
	// (Player.cpp:15128); fires only for item giver GUIDs.
	s.fireItemQuestHook(ctx, guid, questID)
	// Player::AddQuestAndCheckCompletion, TYPEID_ITEM arm (Player.cpp:15124):
	// accepting from an item destroys the start item (modulo the
	// required-unique and source-item exceptions).
	if uint16(guid>>48) == 0x4000 {
		s.destroyQuestStartItem(ctx, questID, guid)
	}
	s.debug("quest accepted", "account", s.accountName, "quest", questID)

	// QuestHandler.cpp:155-173 — QUEST_FLAGS_PARTY_ACCEPT: every group member
	// that can take the quest gets a confirm-accept prompt.
	s.broadcastQuestPartyAccept(ctx, questID)
	// QuestHandler.cpp:176-177 — the quest's source spell is cast triggered.
	s.castQuestSourceSpell(ctx, questID)

	return s.sendGossipComplete()
}

// broadcastQuestPartyAccept mirrors the QUEST_FLAGS_PARTY_ACCEPT arm of
// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:155-173):
// every group member (not self) that CanTakeQuest(quest, true) gets the quest
// sharing info, a gossip close, and SMSG_QUEST_CONFIRM_ACCEPT (questID, title,
// quester GUID — Player::SendQuestConfirmAccept, Player.cpp:17062).
func (s *session) broadcastQuestPartyAccept(ctx context.Context, questID uint32) {
	data, err := s.loadQuestDetailData(ctx, questID)
	if err != nil || data.Flags&questFlagsPartyAccept == 0 {
		return
	}
	if s.groupID == 0 || s.server == nil {
		return
	}
	for _, member := range s.server.getGroupSessions(s.groupID) {
		if member == nil || member == s || member.player == nil || !member.worldReady.Load() {
			continue
		}
		canTake, err := member.canTakeQuest(ctx, questID)
		if err != nil || !canTake {
			continue
		}
		member.sharingQuestID = questID
		member.sharingQuestSender = s.playerGUID
		member.sendGossipComplete()
		packet := protocol.NewBuffer(64)
		packet.WriteU32(questID)
		packet.WriteCString(data.Title)
		packet.WriteU64(s.playerGUID)
		_ = member.write(uint16(protocol.OpcodeSMSG_QUEST_CONFIRM_ACCEPT), packet.Bytes(), true)
	}
}

// castQuestSourceSpell mirrors the source-spell arm of
// WorldSession::HandleQuestgiverAcceptQuestOpcode (QuestHandler.cpp:176-177)
// and WorldSession::HandleQuestConfirmAccept (QuestHandler.cpp:501-503): the
// quest_template_addon SourceSpellID is cast triggered on the player — a real cast
// with server-side effects, not a visual. castSpellDirect is the triggered
// bridge.
func (s *session) castQuestSourceSpell(ctx context.Context, questID uint32) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var srcSpell int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SourceSpellID, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&srcSpell); err != nil || srcSpell <= 0 {
		return
	}
	s.castSpellDirect(ctx, uint32(srcSpell), s.playerGUID)
}

func (s *session) addQuestToPlayer(ctx context.Context, questID uint32, questGiverGUID uint64) bool {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	// Player::AddQuest (Player.cpp:15207-15209): a full quest log refuses
	// the add outright — no status row, no source item, no hooks. The
	// packet and GM callers gate on CanAddQuest first, but SmartAI's
	// direct-add arm (SmartScript.cpp:433-463) calls
	// AddQuestAndCheckCompletion with no gate, so the guard must live
	// here, not only in the callers.
	if s.player != nil && !s.satisfyQuestLog(false) {
		return false
	}
	now := uint32(time.Now().Unix())
	// Player::AddQuest, timed-quest arm (Player.cpp:15248-15266): a
	// QUEST_SPECIAL_FLAGS_TIMED quest joins the timed set, its in-memory
	// timer starts at TimeAllowed seconds, and the quest-log TIME field
	// carries the absolute expiry epoch (qtime). The DB timer column keeps
	// the same absolute epoch (Player::_SaveQuestStatus, Player.cpp:20184).
	var timed bool
	var timedExpiry uint32
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		wdb := s.server.WorldStore.DB
		var specialFlags, timeAllowed int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags); err == nil && specialFlags&questSpecialFlagsTimed != 0 {
			timed = true
			_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(TimeAllowed, 0) FROM quest_template WHERE ID = ?", questID).Scan(&timeAllowed)
			// Shared timed quest (Player.cpp:15253): when the giver is a
			// player, the taker inherits the giver's remaining time.
			if questGiverGUID != 0 && uint16(questGiverGUID>>48) == 0x0000 {
				if giver := s.server.findSessionByGUID(questGiverGUID); giver != nil && giver.player != nil {
					shared := int64(0)
					for slot := 0; slot < playerQuestLogSlots; slot++ {
						if giver.player.QuestLog[slot].QuestID == questID {
							if gt := int64(giver.player.QuestLog[slot].Timer); gt > int64(now) {
								shared = gt - int64(now)
							}
							timeAllowed = shared
							break
						}
					}
				}
			}
			if timeAllowed < 0 {
				timeAllowed = 0
			}
			timedExpiry = now + uint32(timeAllowed)
			s.addTimedQuest(questID)
		}
	}
	s.startTimedAchievement(timedTypeQuest, questID)
	query := `INSERT OR REPLACE INTO character_queststatus (guid, quest, status) VALUES (?, ?, ?)`
	args := []any{s.playerGUID, questID, questStatusIncomplete}
	if s.server.CharactersStore.Backend != database.BackendSQLite {
		query = `INSERT INTO character_queststatus (guid, quest, status) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE status = VALUES(status)`
	}
	if timed {
		query = `INSERT OR REPLACE INTO character_queststatus (guid, quest, status, timer) VALUES (?, ?, ?, ?)`
		args = append(args, timedExpiry)
		if s.server.CharactersStore.Backend != database.BackendSQLite {
			query = `INSERT INTO character_queststatus (guid, quest, status, timer) VALUES (?, ?, ?, ?)
				ON DUPLICATE KEY UPDATE status = VALUES(status), timer = VALUES(timer)`
		}
	}
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, query, args...); err != nil {
		if !missingTable(err) {
			s.debug("quest accept failed", "account", s.accountName, "quest", questID, "error", err)
			return false
		}
	}
	// Player::AddQuest (Player.cpp:15236): the quest's source item is
	// granted before the quest log slot is claimed — the C++ grant runs
	// at 15236 while the slot is set at 15276, so the grant's
	// ItemAddedQuestCheck scan (Player.cpp:16544) cannot see the new
	// quest yet. Like the C++ the result is ignored by the caller.
	s.giveQuestSourceItem(ctx, questID)

	// Player::AddQuest claims a free log slot and updates PLAYER_QUEST_LOG
	if s.player != nil {
		targetSlot := -1
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			if s.player.QuestLog[slot].QuestID == questID {
				targetSlot = slot
				break
			}
			if targetSlot == -1 && s.player.QuestLog[slot].QuestID == 0 {
				targetSlot = slot
			}
		}
		if targetSlot != -1 {
			s.player.QuestLog[targetSlot] = questLogEntry{QuestID: questID, Timer: timedExpiry}
			s.sendPlayerQuestLogUpdate(targetSlot)
		}
	}
	// Player::AddQuest (Player.cpp:15237): the requirement counts are
	// re-adjusted after the grant, so a granted item that doubles as a
	// required item lands in the item objectives.
	s.initializeQuestItemCounts(ctx, questID)

	// Player::AddQuest (Player.cpp:15241-15247, 15267-15271): accepting a
	// quest makes its rep-objective factions visible, and a PvP-flagged
	// quest forces the hostile state immediately (UpdatePvPState). The
	// quest row is already written above, so the forcing-quest scan sees
	// the new quest.
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var questFlags, repFac1, repFac2 int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(Flags, 0), COALESCE(RepObjectiveFaction, 0), COALESCE(RepObjectiveFaction2, 0) FROM quest_template WHERE ID = ?`, questID).Scan(&questFlags, &repFac1, &repFac2); err == nil {
			if repFac1 > 0 {
				s.setFactionVisible(ctx, uint32(repFac1))
			}
			if repFac2 > 0 {
				s.setFactionVisible(ctx, uint32(repFac2))
			}
			if questFlags&questFlagsPVP != 0 && s.player != nil {
				if s.applyZoneState(ctx, s.player, s.player.Zone, s.areaID, false) {
					s.sendPlayerUpdate()
				}
			}
		}
	}

	// Player::AddQuest (Player.cpp:15284/15290): SendQuestUpdate runs at
	// the end of AddQuest, right before the status-change hook and before
	// AddQuestAndCheckCompletion's completion check (which may fire again
	// via SetQuestStatus in CompleteQuest).
	s.sendQuestUpdate(ctx, questID)
	s.triggerPlayerEvent(ctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), questID)

	// If quest has no objectives or immediate completion requirements, mark complete immediately (Player::AddQuestAndCheckCompletion)
	if s.canCompleteQuest(ctx, questID) {
		s.completeQuest(ctx, questID)
	}

	return true
}

// giveQuestSourceItem mirrors Player::GiveQuestSourceItem (Player.cpp:16048-16076).
// No grant when the quest was started by the item itself
// (item_template.StartQuest == quest id), the stored count defaults to 1,
// and the CanStoreNewItem gate decides: EQUIP_ERR_OK stores and notifies,
// CANT_CARRY_MORE_OF_THIS reports success (the player already holds the
// max), anything else sends the equip error and fails the grant.
func (s *session) giveQuestSourceItem(ctx context.Context, questID uint32) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	var startItem, startCount int64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(StartItem, 0) FROM quest_template WHERE ID = ?", questID).Scan(&startItem); err != nil || startItem <= 0 {
		return true
	}
	// Quest::GetSrcItemCount (QuestDef.cpp:190) reads ProvidedItemCount
	// from quest_template_addon: quest_template has no StartItemCount
	// column in either schema, so the old query failed and no source
	// item was ever granted.
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(ProvidedItemCount, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&startCount)
	var startQuest int64
	// ObjectMgr load-time validation (ObjectMgr.cpp:4896-4900) zeroes
	// StartItem when the item template is missing, so a quest whose
	// source item has no template grants nothing instead of creating
	// an item instance for a nonexistent entry.
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(StartQuest, 0) FROM item_template WHERE entry = ?", startItem).Scan(&startQuest); err != nil {
		return true
	}
	if uint32(startQuest) == questID {
		return true
	}
	count := uint32(startCount)
	if count == 0 {
		count = 1
	}
	switch res := s.canStoreNewItem(ctx, s.playerGUID, uint32(startItem), count); res {
	case equipErrOk:
		s.grantQuestStartItem(ctx, uint32(startItem), count)
		return true
	case equipErrCantCarryMoreOfThis:
		return true
	default:
		s.sendEquipError(res, 0)
		return false
	}
}

// takeQuestSourceItem mirrors Player::TakeQuestSourceItem (Player.cpp:16081-16116):
// on abandon the source item granted at accept is destroyed with the
// CanUnequipItems gate, unless the item is the quest's own start item.
func (s *session) takeQuestSourceItem(ctx context.Context, questID uint32, msg bool) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	var startItem, startCount int64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(StartItem, 0) FROM quest_template WHERE ID = ?", questID).Scan(&startItem); err != nil || startItem <= 0 {
		return true
	}
	// Quest::GetSrcItemCount (QuestDef.cpp:190) reads ProvidedItemCount
	// from quest_template_addon: quest_template has no StartItemCount
	// column in either schema, so the old query failed and the source
	// item was never destroyed on abandon.
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(ProvidedItemCount, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&startCount)
	count := uint32(startCount)
	if count == 0 {
		count = 1
	}
	if res := s.canUnequipQuestItems(ctx, uint32(startItem), count); res != equipErrOk {
		if msg {
			s.sendEquipError(res, 0)
		}
		return false
	}
	var startQuest int64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(StartQuest, 0) FROM item_template WHERE entry = ?", startItem).Scan(&startQuest); err == nil && uint32(startQuest) == questID {
		return true
	}
	s.destroyQuestItemEntry(ctx, uint32(startItem), count)
	return true
}

// canUnequipQuestItems mirrors Player::CanUnequipItems (Player.cpp:9860-9890)
// for the abandon path: equipped copies count — CanUnequipItem
// (Player.cpp:11626) is OK for ordinary equipped gear and fails only for
// loot-generated, charmed, combat-locked or non-empty-bag items, which Go
// does not model — while an equipped bag counts only while empty
// (EQUIP_ERR_CAN_ONLY_DO_WITH_EMPTY_BAGS); backpack, keyring, currency
// and bag contents count unconditionally. Bank rows are outside the gate:
// C++ never scans the bank here (its DestroyItemCount does, separately).
func (s *session) canUnequipQuestItems(ctx context.Context, entry, count uint32) uint8 {
	cdb := s.server.CharactersStore.DB
	res := uint8(equipErrOk)
	var temp uint32
	rows, err := cdb.QueryContext(ctx, `SELECT ci.bag, ci.slot, ii.count, ci.item FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ?`, s.playerGUID, entry)
	if err != nil {
		return equipErrOk
	}
	type equippedBag struct {
		guid  uint64
		count uint32
	}
	var bags []equippedBag
	for rows.Next() {
		var bag, itemGUID uint64
		var slot uint8
		var c uint32
		if rows.Scan(&bag, &slot, &c, &itemGUID) != nil {
			continue
		}
		if bag == 0 && slot >= bankSlotStart && slot < invSlotKeyringStart {
			continue
		}
		if bag == 0 && slot >= invSlotBagStart && slot < invSlotBagEnd {
			bags = append(bags, equippedBag{guid: itemGUID, count: c})
			continue
		}
		temp += c
		if temp >= count {
			rows.Close()
			return equipErrOk
		}
	}
	rows.Close()
	for _, b := range bags {
		var contents int64
		if cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_inventory WHERE bag = ?", b.guid).Scan(&contents) == nil && contents > 0 {
			res = equipErrCanOnlyDoWithEmptyBags
			continue
		}
		temp += b.count
		if temp >= count {
			return equipErrOk
		}
	}
	return res
}

// destroyQuestItemEntry destroys up to count copies of entry across the
// player's inventory instances (Player::DestroyItemCount fan-out used by
// TakeQuestSourceItem, Player.cpp:16112).
func (s *session) destroyQuestItemEntry(ctx context.Context, entry, count uint32) {
	cdb := s.server.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ?
		ORDER BY ci.bag, ci.slot`, s.playerGUID, entry)
	if err != nil {
		return
	}
	var guids []uint64
	for rows.Next() {
		var g uint64
		if rows.Scan(&g) == nil {
			guids = append(guids, g)
		}
	}
	rows.Close()
	for _, g := range guids {
		if count == 0 {
			break
		}
		var cur uint32
		if err := cdb.QueryRowContext(ctx, "SELECT `count` FROM item_instance WHERE guid = ?", g).Scan(&cur); err != nil || cur == 0 {
			continue
		}
		take := count
		if cur < take {
			take = cur
		}
		s.destroyItemInstanceCount(ctx, g, take)
		count -= take
	}
}

// destroyQuestStartItem mirrors the TYPEID_ITEM arm of
// Player::AddQuestAndCheckCompletion (Player.cpp:15124-15149): accepting a
// quest from an item destroys the start item unless it is required for the
// quest (unique RequiredItemId) or it is the quest's own source item.
func (s *session) destroyQuestStartItem(ctx context.Context, questID uint32, itemGUID uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	itemLow := itemGUID & 0x0000FFFFFFFFFFFF
	var instanceGUID uint64
	var entry uint32
	if err := cdb.QueryRowContext(ctx, "SELECT guid, itemEntry FROM item_instance WHERE guid = ? OR guid = ?", itemLow, itemGUID).Scan(&instanceGUID, &entry); err != nil || entry == 0 {
		return
	}
	var req [6]uint32
	if err := wdb.QueryRowContext(ctx, `SELECT RequiredItemId1, RequiredItemId2, RequiredItemId3, RequiredItemId4, RequiredItemId5, RequiredItemId6
		FROM quest_template WHERE ID = ?`, questID).Scan(&req[0], &req[1], &req[2], &req[3], &req[4], &req[5]); err == nil {
		for _, id := range req {
			if id != 0 && id == entry {
				var maxCount int64
				if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(MaxCount, 0) FROM item_template WHERE entry = ?", entry).Scan(&maxCount); err == nil && maxCount > 0 {
					return
				}
			}
		}
	}
	var startItem int64
	if err := wdb.QueryRowContext(ctx, "SELECT StartItem FROM quest_template WHERE ID = ?", questID).Scan(&startItem); err == nil && uint32(startItem) == entry {
		return
	}
	s.destroyItemInstance(ctx, instanceGUID)
}

func (s *session) grantQuestStartItem(ctx context.Context, itemEntry, count uint32) {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return
	}
	usedSlots := make(map[uint8]bool)
	rows, err := cdb.QueryContext(ctx, "SELECT slot FROM character_inventory WHERE guid = ? AND bag = 0", s.playerGUID)
	if err == nil {
		for rows.Next() {
			var sl int64
			if rows.Scan(&sl) == nil {
				usedSlots[uint8(sl)] = true
			}
		}
		rows.Close()
	}
	freeSlot := uint8(0xFF)
	for sl := uint8(23); sl <= 38; sl++ {
		if !usedSlots[sl] {
			freeSlot = sl
			break
		}
	}
	if freeSlot == 0xFF {
		return
	}
	nextGUID := uint64(s.server.generateItemGUID())
	if nextGUID == 0 {
		nextGUID = uint64(time.Now().UnixNano())
	}
	// Player::AddQuest (QuestDef.cpp): a quest's source item lands via the
	// StoreNewItem path — Item::Create seeds proto->Duration (Item.cpp:291)
	// and AddItemDurations pushes SMSG_ITEM_TIME_UPDATE at once.
	startDuration, startCharges, startDurability := s.server.itemTemplateCreateSeed(ctx, itemEntry)
	_, _ = cdb.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text) VALUES (?, ?, ?, 0, ?, ?, ?, 0, '', 0, ?, 0, '')", nextGUID, itemEntry, s.playerGUID, count, startDuration, startCharges, startDurability)
	_, _ = cdb.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, 0, ?, ?)", s.playerGUID, freeSlot, nextGUID)
	s.adjustQuestItemCount(ctx, itemEntry, count, true)
	_ = s.sendItemCreate(nextGUID, itemEntry, count, 0, freeSlot)
	if startDuration > 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(nextGUID|(uint64(0x4000)<<48), uint32(startDuration)), true)
	}
	// Player::GiveQuestSourceItem (Player.cpp:16067): SendNewItem(item,
	// count, received=true, created=false) — chat defaults true.
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, 0, uint32(freeSlot), itemEntry, count, s.inventoryItemCount(ctx, itemEntry), false, true, false, true), true)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
}

func (s *session) handleQuestgiverCancel() bool {
	return s.sendGossipComplete()
}

func (s *session) handleQuestLogRemoveQuest(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	slot := int(payload[0])
	if slot < 0 || slot >= playerQuestLogSlots {
		return true
	}
	questID := s.player.QuestLog[slot].QuestID
	if questID == 0 {
		// QuestHandler.cpp:460-465 — SetQuestSlot(slot, 0) and the
		// QUEST_ABANDONED criteria update sit outside the questId block:
		// an empty-slot remove still counts as an abandonment.
		s.updateAchievementCriteria(criteriaTypeQuestAbandoned, 0, 1)
		return true
	}
	// WorldSession::HandleQuestLogRemoveQuest (QuestHandler.cpp:427-428):
	// the first Player::TakeQuestSourceItem call is a gate — an unequip
	// failure rejects the abandon before the quest log slot, the DB rows,
	// or the achievement criteria are touched.
	if !s.takeQuestSourceItem(ctx, questID, true) {
		return true
	}
	// QuestHandler.cpp:431-439: the timed arm and the PVP re-arm run before
	// AbandonQuest, while the quest is still in the log. The hostile-state
	// recompute still sees this quest in the forcing-quest scan, so an
	// abandoned PVP-flagged quest forces IsHostile on and UpdatePvPState
	// flags the player PvP — it is not a no-op.
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var specialFlags, questFlags int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags); err == nil && specialFlags&questSpecialFlagsTimed != 0 {
			s.removeTimedQuest(questID)
		}
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM quest_template WHERE ID = ?", questID).Scan(&questFlags); err == nil && questFlags&questFlagsPVP != 0 && s.player != nil {
			if s.applyZoneState(ctx, s.player, s.player.Zone, s.areaID, false) {
				s.sendPlayerUpdate()
			}
		}
	}
	s.player.QuestLog[slot] = questLogEntry{}
	s.sendPlayerQuestLogUpdate(slot)
	s.updateAchievementCriteria(criteriaTypeQuestAbandoned, 0, 1)

	cdb := s.server.CharactersStore.DB
	if cdb != nil {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_queststatus WHERE guid = ? AND quest = ?", s.playerGUID, questID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_queststatus_daily WHERE guid = ? AND quest = ?", s.playerGUID, questID)
	}
	// Player::AbandonQuest (Player.cpp:15578-15598): BIND_QUEST_ITEM copies
	// of the required/source item lists are destroyed.
	// AchievementMgr::RemoveTimedAchievement (AchievementMgr.cpp:1487-1501):
	// the abandoned quest's timed accept criteria lose their timers.
	// QuestHandler.cpp:443 — the second TakeQuestSourceItem pass (idempotent).
	s.takeQuestSourceItem(ctx, questID, true)
	s.destroyQuestItems(ctx, questID)
	// Player::RemoveActiveQuest (Player.cpp:16182-16192, called with
	// update=true from HandleQuestLogRemoveQuest, QuestHandler.cpp:443):
	// SendQuestUpdate re-evaluates the spell_area auras for the quest.
	s.sendQuestUpdate(ctx, questID)
	s.removeTimedAchievements(timedTypeQuest, questID)
	// Eluna PLAYER_EVENT_ON_QUEST_ABANDON (38): Eluna::OnQuestAbandon
	// (PlayerHooks.cpp:101-107), (event, player, questId), void
	// (CallAllFunctions). CMSG_QUESTLOG_REMOVE_QUEST (QuestHandler.cpp:449)
	// fires it after AbandonQuest/RemoveActiveQuest/RemoveTimedAchievement.
	s.triggerPlayerEvent(ctx, scripting.PlayerEventQuestAbandon, s.luaPlayer(), questID)
	// WorldSession::HandleQuestLogRemoveQuest (QuestHandler.cpp:465): the
	// abandon also fires OnQuestStatusChange after AbandonQuest /
	// RemoveActiveQuest / RemoveTimedAchievement.
	s.triggerPlayerEvent(ctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), questID)
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		wdb := s.server.WorldStore.DB
		var entries []uint32
		rows, err := wdb.QueryContext(ctx, "SELECT id FROM creature_queststarter WHERE quest = ? UNION SELECT id FROM creature_questender WHERE quest = ?", questID, questID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var ent uint32
				if rows.Scan(&ent) == nil {
					entries = append(entries, ent)
				}
			}
		}
		for _, ent := range entries {
			status, err := s.questDialogStatus(ctx, ent)
			if err == nil {
				crows, err := wdb.QueryContext(ctx, "SELECT guid FROM creature WHERE id = ? AND map = ?", ent, s.player.Map)
				if err == nil {
					for crows.Next() {
						var spawnGUID uint32
						if crows.Scan(&spawnGUID) == nil {
							guid := creatureWorldGUID(spawnGUID, ent)
							packet := protocol.NewBuffer(9)
							packet.WriteU64(guid)
							packet.WriteU8(status)
							_ = s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_STATUS), packet.Bytes(), true)
						}
					}
					crows.Close()
				}
			}
		}
	}
	s.debug("quest abandoned", "account", s.accountName, "quest", questID, "slot", slot)
	return true
}

func (s *session) questgiverStartsQuest(ctx context.Context, guid uint64, questID uint32) bool {
	if guid == 0 {
		return true
	}
	high := uint16(guid >> 48)
	if high == 0xF110 {
		entry := uint32((guid >> 24) & 0x00FFFFFF)
		return questRelationExists(ctx, s.server.WorldStore.DB, "gameobject_queststarter", entry, questID) && s.isQuestPoolActive(ctx, questID)
	}
	// Item starting quest (HighGuid 0x4000 or item GUID)
	if high == 0x4000 {
		var itemEntry uint32
		itemLow := guid & 0x0000FFFFFFFFFFFF
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ? OR guid = ?", itemLow, guid).Scan(&itemEntry)
		}
		if itemEntry != 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var startQuest uint32
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT startquest FROM item_template WHERE entry = ?", itemEntry).Scan(&startQuest); err == nil && startQuest == questID {
				return true
			}
		}
	}
	entry := uint32((guid >> 24) & 0x00FFFFFF)
	if entry != 0 && s.creatureStartsQuest(ctx, entry, questID) {
		return true
	}
	creature := s.luaCreature(ctx, guid)
	if creature != nil {
		return s.creatureStartsQuest(ctx, objectUint32OrZero(creature, "Entry"), questID)
	}
	var spawnEntry uint32
	spawnGUID := uint32(guid & 0x00FFFFFF)
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&spawnEntry); err == nil && spawnEntry != 0 {
		return s.creatureStartsQuest(ctx, spawnEntry, questID)
	}
	// Also check item_template directly with entry
	if entry != 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var startQuest uint32
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT startquest FROM item_template WHERE entry = ?", entry).Scan(&startQuest); err == nil && startQuest == questID {
			return true
		}
	}
	return false
}

// questGiverObjectHasQuest mirrors the object gate of
// WorldSession::HandleQuestgiverQueryQuestOpcode (QuestHandler.cpp:239-244):
// the details query accepts TYPEMASK_UNIT | TYPEMASK_GAMEOBJECT | TYPEMASK_ITEM
// and answers unless the object neither starts nor is involved in the quest.
// Creature::hasInvolvedQuest / GameObject::hasInvolvedQuest read the
// *_questender relations (Creature.cpp:1856, GameObject.cpp:1202);
// Item::hasQuest is GetTemplate()->StartQuest == quest (Item.h:175).
// TYPEMASK_UNIT excludes TYPEMASK_PLAYER, so player GUIDs always close.
func (s *session) questGiverObjectHasQuest(ctx context.Context, guid uint64, questID uint32) bool {
	db := s.server.WorldStore.DB
	switch uint16(guid >> 48) {
	case 0x0000: // player GUID: TYPEMASK_UNIT excludes TYPEMASK_PLAYER
		return false
	case 0xF110: // gameobject
		entry := uint32((guid >> 24) & 0x00FFFFFF)
		return (questRelationExists(ctx, db, "gameobject_queststarter", entry, questID) && s.isQuestPoolActive(ctx, questID)) ||
			questRelationExists(ctx, db, "gameobject_questender", entry, questID)
	case 0x4000: // item
		var itemEntry uint32
		itemLow := guid & 0x0000FFFFFFFFFFFF
		if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return false
		}
		_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ? OR guid = ?", itemLow, guid).Scan(&itemEntry)
		if itemEntry == 0 {
			return false
		}
		var startQuest uint32
		if err := db.QueryRowContext(ctx, "SELECT startquest FROM item_template WHERE entry = ?", itemEntry).Scan(&startQuest); err != nil {
			return false
		}
		return startQuest == questID
	default: // unit
		creature := s.luaCreature(ctx, guid)
		var creatureEntry uint32
		if creature != nil {
			creatureEntry = objectUint32OrZero(creature, "Entry")
		} else {
			// Fallback: extract entry from packed GUID or look up spawn GUID
			creatureEntry = uint32((guid >> 24) & 0x00FFFFFF)
			if creatureEntry == 0 {
				spawnGUID := uint32(guid & 0x00FFFFFF)
				_ = db.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&creatureEntry)
			}
		}
		return creatureEntry != 0 && s.creatureHasQuest(ctx, creatureEntry, questID)
	}
}

// sendGossipComplete mirrors PlayerMenu::SendCloseGossip
// (GossipDef.cpp:241-248): the sender GUID clears and
// SMSG_GOSSIP_COMPLETE goes out — the menu items themselves are NOT
// cleared (ClearMenus is the separate arm), so a script that completes
// and then re-sends or appends sees the retained items, while selects
// still fail the sender-GUID gate. gossipClosed records the close for
// the select handlers' restore tails.
func (s *session) sendGossipComplete() bool {
	if s.gossip != nil {
		s.gossip.SenderGUID = 0
	}
	s.gossipClosed = true
	return s.write(uint16(protocol.OpcodeSMSG_GOSSIP_COMPLETE), nil, true) == nil
}

func (s *session) creatureHasQuest(ctx context.Context, entry, questID uint32) bool {
	return s.creatureStartsQuest(ctx, entry, questID) || s.creatureEndsQuest(ctx, entry, questID)
}

func (s *session) creatureStartsQuest(ctx context.Context, entry, questID uint32) bool {
	// onlyActive starter relation (ObjectMgr.h:1155): pool-inactive
	// quests do not read as started here.
	return questRelationExists(ctx, s.server.WorldStore.DB, "creature_queststarter", entry, questID) && s.isQuestPoolActive(ctx, questID)
}

func (s *session) creatureEndsQuest(ctx context.Context, entry, questID uint32) bool {
	return questRelationExists(ctx, s.server.WorldStore.DB, "creature_questender", entry, questID)
}

func questRelationExists(ctx context.Context, db *sql.DB, table string, entry, questID uint32) bool {
	var count int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM "+table+" WHERE id = ? AND quest = ?", entry, questID).Scan(&count); err != nil {
		return false
	}
	return count != 0
}

func (s *session) loadQuestDetailData(ctx context.Context, questID uint32) (questDetailData, error) {
	var data questDetailData
	var title, objectives, details sql.NullString
	var questLevel, flags, suggestedGroup, rewardMoney, rewardXP, rewardBonusMoney, rewardDisplaySpell, rewardHonor, rewardTitle, rewardTalents int64
	var rewardSpell, rewardArenaPoints int64
	var rewardKillHonor float64
	var rewardIDs [questRewardItems]int64
	var rewardCounts [questRewardItems]int64
	var choiceIDs [questChoiceItems]int64
	var choiceCounts [questChoiceItems]int64
	var factionIDs [questRewardFactions]int64
	var factionValues [questRewardFactions]int64
	var factionOverrides [questRewardFactions]int64
	columns := []string{"QuestLevel", "LogTitle", "LogDescription", "QuestDescription", "Flags", "SuggestedGroupNum", "RewardMoney", "RewardXPDifficulty", "RewardBonusMoney", "RewardDisplaySpell", "RewardSpell", "RewardHonor", "RewardKillHonor", "RewardTitle", "RewardTalents", "RewardArenaPoints"}
	targets := []any{&questLevel, &title, &objectives, &details, &flags, &suggestedGroup, &rewardMoney, &rewardXP, &rewardBonusMoney, &rewardDisplaySpell, &rewardSpell, &rewardHonor, &rewardKillHonor, &rewardTitle, &rewardTalents, &rewardArenaPoints}
	for index := 1; index <= questRewardItems; index++ {
		columns = append(columns, "RewardItem"+itoa(index), "RewardAmount"+itoa(index))
		targets = append(targets, &rewardIDs[index-1], &rewardCounts[index-1])
	}
	for index := 1; index <= questChoiceItems; index++ {
		columns = append(columns, "RewardChoiceItemID"+itoa(index), "RewardChoiceItemQuantity"+itoa(index))
		targets = append(targets, &choiceIDs[index-1], &choiceCounts[index-1])
	}
	for index := 1; index <= questRewardFactions; index++ {
		columns = append(columns, "RewardFactionID"+itoa(index), "RewardFactionValue"+itoa(index), "RewardFactionOverride"+itoa(index))
		targets = append(targets, &factionIDs[index-1], &factionValues[index-1], &factionOverrides[index-1])
	}
	query := "SELECT " + strings.Join(columns, ", ") + " FROM quest_template WHERE ID = ?"
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, query, questID).Scan(targets...); err != nil {
		// Fallback for minimal schema
		var minFlags int64
		var minTitle, minDesc sql.NullString
		if err2 := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(LogTitle, ''), Flags FROM quest_template WHERE ID = ?", questID).Scan(&minTitle, &minFlags); err2 == nil {
			data.ID = questID
			data.Title = minTitle.String
			data.Flags = uint32(minFlags)
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(LogDescription, Details, '') FROM quest_template WHERE ID = ?", questID).Scan(&minDesc)
			data.Details = minDesc.String
			return data, nil
		}
		return data, err
	}
	data.ID, data.Title, data.Objectives, data.Details = questID, title.String, objectives.String, details.String
	data.Flags, data.SuggestedGroupNum, data.RewardMoney, data.RewardXPDifficulty = uint32(flags), uint32(suggestedGroup), uint32(rewardMoney), uint32(rewardXP)
	if rewardMoney < 0 {
		// Negative RewardMoney is required money (Quest::GetRewOrReqMoney in
		// QuestDef.cpp:286); the RequestItems packet carries it as a positive
		// amount while the details/offer packets write the raw signed value.
		data.RequiredMoney = uint32(-rewardMoney)
	}
	data.RewardBonusMoney, data.RewardDisplaySpell, data.RewardSpell, data.RewardHonor = uint32(rewardBonusMoney), uint32(rewardDisplaySpell), int32(rewardSpell), uint32(rewardHonor)
	data.RewardKillHonor, data.RewardTitleID, data.RewardTalents, data.RewardArenaPoints = float32(rewardKillHonor), uint32(rewardTitle), uint32(rewardTalents), int32(rewardArenaPoints)
	for index, itemID := range rewardIDs {
		if itemID == 0 {
			continue
		}
		data.RewardItems = append(data.RewardItems, questRewardItem{ID: uint32(itemID), Quantity: uint32(rewardCounts[index]), DisplayID: s.itemDisplayID(ctx, uint32(itemID))})
	}
	for index, itemID := range choiceIDs {
		if itemID == 0 {
			continue
		}
		data.ChoiceItems = append(data.ChoiceItems, questRewardItem{ID: uint32(itemID), Quantity: uint32(choiceCounts[index]), DisplayID: s.itemDisplayID(ctx, uint32(itemID))})
	}
	for index := range data.RewardFactionID {
		data.RewardFactionID[index], data.RewardFactionValue[index], data.RewardFactionOverride[index] = uint32(factionIDs[index]), int32(factionValues[index]), int32(factionOverrides[index])
	}
	// Quest::LoadQuestTemplateAddon (QuestDef.cpp:193-194) folds
	// QUEST_SPECIAL_FLAGS_AUTO_ACCEPT into _flags at load, so every packet
	// carrying GetFlags() (Details/OfferReward/RequestItems in
	// GossipDef.cpp) shows the bit for SpecialFlags-only quests.
	var specialFlags int64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
	}
	if specialFlags&4 != 0 {
		data.Flags |= questFlagsAutoAccept
	}
	// PlayerMenu::SendQuestGiverQuestDetails (GossipDef.cpp:396-405)
	// localizes Title/Details/Objectives from quest_template_locale for a
	// non-enUS session; GetLocaleString keeps the base text when the
	// locale string is empty. The OfferReward/RequestItems title rides
	// the same Detail.Title.
	if s.locale != 0 && int(s.locale) < len(localeNames) && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var locTitle, locDetails, locObjectives sql.NullString
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Title, Details, Objectives FROM quest_template_locale WHERE ID = ? AND locale = ?", questID, localeNames[s.locale]).Scan(&locTitle, &locDetails, &locObjectives); err == nil {
			if locTitle.Valid && locTitle.String != "" {
				data.Title = locTitle.String
			}
			if locDetails.Valid && locDetails.String != "" {
				data.Details = locDetails.String
			}
			if locObjectives.Valid && locObjectives.String != "" {
				data.Objectives = locObjectives.String
			}
		}
	}
	// Quest::BuildQuestRewards (QuestDef.cpp:266-270) wire values.
	data.PacketRewardMoney = s.questRewOrReqMoney(data)
	data.PacketRewardXP = s.questXPRewardRaw(ctx, questID, data.RewardXPDifficulty)
	honorLevel := questLevel
	if honorLevel <= 0 && s.player != nil {
		honorLevel = int64(s.player.Level)
	}
	if honorLevel < 0 {
		honorLevel = 0
	}
	data.PacketRewardHonor = 10 * s.calculateQuestHonorGain(ctx, questID, uint32(honorLevel))
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT Emote1, Emote2, Emote3, Emote4, EmoteDelay1, EmoteDelay2, EmoteDelay3, EmoteDelay4 FROM quest_details WHERE ID = ?", questID)
	if err == nil {
		if rows.Next() {
			var types [questDetailEmotes]int64
			var delays [questDetailEmotes]int64
			dest := make([]any, 0, questDetailEmotes*2)
			for index := range types {
				dest = append(dest, &types[index])
			}
			for index := range delays {
				dest = append(dest, &delays[index])
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return data, err
			}
			for index := range data.DescEmotes {
				data.DescEmotes[index] = questDescEmote{Type: uint32(types[index]), Delay: uint32(delays[index])}
			}
		}
		rows.Close()
	} else if !missingTable(err) {
		return data, err
	}
	return data, nil
}

func (s *session) itemDisplayID(ctx context.Context, entry uint32) uint32 {
	var displayID int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT displayid FROM item_template WHERE entry = ?", entry).Scan(&displayID); err != nil {
		return 0
	}
	return uint32(displayID)
}

func buildQuestGiverDetails(data questDetailData, giverGUID, informGUID uint64, activateAccept bool) []byte {
	packet := protocol.NewBuffer(512)
	packet.WriteU64(giverGUID)
	packet.WriteU64(informGUID)
	packet.WriteU32(data.ID)
	packet.WriteCString(data.Title)
	packet.WriteCString(data.Details)
	packet.WriteCString(data.Objectives)
	// PlayerMenu::SendQuestGiverQuestDetails (GossipDef.cpp:410):
	// AutoLaunched is the caller's activateAccept, not a constant — the
	// Lua SendQuestTemplate(quest, false) arm sends 0.
	if activateAccept {
		packet.WriteU8(1)
	} else {
		packet.WriteU8(0)
	}
	packet.WriteU32(data.Flags)
	packet.WriteU32(data.SuggestedGroupNum)
	packet.WriteU8(0)
	// Quest::BuildQuestRewards (QuestDef.cpp:238-268): with
	// QUEST_FLAGS_HIDDEN_REWARDS and sendHiddenRewards=false (the Details
	// path, GossipDef.cpp:414), choice/reward items, money and XP difficulty
	// are zeroed; honor, spells, title, talents and factions still send.
	choiceItems, rewardItems := data.ChoiceItems, data.RewardItems
	rewardMoney, rewardXP := data.PacketRewardMoney, data.PacketRewardXP
	if data.Flags&questHiddenRewardsFlag != 0 {
		choiceItems, rewardItems = nil, nil
		rewardMoney, rewardXP = 0, 0
	}
	packet.WriteU32(uint32(len(choiceItems)))
	for _, item := range choiceItems {
		packet.WriteU32(item.ID)
		packet.WriteU32(item.Quantity)
		packet.WriteU32(item.DisplayID)
	}
	packet.WriteU32(uint32(len(rewardItems)))
	for _, item := range rewardItems {
		packet.WriteU32(item.ID)
		packet.WriteU32(item.Quantity)
		packet.WriteU32(item.DisplayID)
	}
	packet.WriteU32(uint32(rewardMoney))
	packet.WriteU32(rewardXP)
	packet.WriteU32(data.PacketRewardHonor)
	// Quest::BuildQuestRewards never sets RewardKillHonor
	// (QuestPackets.h default 0.0); the template multiplier only feeds
	// CalculateHonorGain above.
	packet.WriteF32(0)
	packet.WriteU32(data.RewardDisplaySpell)
	packet.WriteI32(data.RewardSpell)
	packet.WriteU32(data.RewardTitleID)
	packet.WriteU32(data.RewardTalents)
	packet.WriteI32(data.RewardArenaPoints)
	packet.WriteU32(0)
	for _, value := range data.RewardFactionID {
		packet.WriteU32(value)
	}
	for _, value := range data.RewardFactionValue {
		packet.WriteI32(value)
	}
	for _, value := range data.RewardFactionOverride {
		packet.WriteI32(value)
	}
	packet.WriteI32(int32(len(data.DescEmotes)))
	for _, emote := range data.DescEmotes {
		packet.WriteU32(emote.Type)
		packet.WriteU32(emote.Delay)
	}
	return packet.Bytes()
}

func itoa(value int) string {
	if value < 0 {
		return "0"
	}
	digits := ""
	for value > 0 {
		digits = string(rune('0'+value%10)) + digits
		value /= 10
	}
	if digits == "" {
		return "0"
	}
	return digits
}
