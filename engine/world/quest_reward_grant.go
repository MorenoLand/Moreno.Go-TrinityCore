package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	questRewardChoiceLimit  = 6
	inventoryRewardBag      = 0
	inventoryRewardFirst    = 23
	inventoryRewardLast     = 38
	questInventoryFull      = 4
	questFlagsDaily         = 0x00001000
	questFlagsWeekly        = 0x00008000
	questFlagsPVP           = 0x00002000 // QUEST_FLAGS_FLAGS_PVP (QuestDef.h:145)
	questFlagsNoMoneyFromXP = 0x00000100 // QUEST_FLAGS_NO_MONEY_FROM_XP (QuestDef.h:140)
	questBindQuestItem      = 4          // BIND_QUEST_ITEM (ItemTemplate.h:102)
	questSpecialRepeatable  = 0x001
	questSpecialDungeonFind = 0x008
	questSpecialMonthly     = 0x010
	questSpecialAllowed     = 0x03F
)

var errQuestInventoryFull = errors.New("quest reward inventory is full")
var errQuestAlreadyRewarded = errors.New("quest reward already claimed in current reset window")

type inventoryRewardRecord struct {
	Bag      int64
	Slot     uint8
	ItemGUID uint32
	Entry    uint32
	Count    uint32
}

type questItemGrant struct {
	ItemGUID       uint32
	Entry          uint32
	Count          uint32
	Bag            uint8
	Slot           uint32
	InventoryCount uint32
	Stacked        bool
	// Template duration seeded at creation (Item::Create, Item.cpp:291) so
	// the reward-claim handler can mirror Player::AddItemDurations.
	Duration uint32
}

type questRewardPersistenceState struct {
	DailyFlag     bool
	DailyStatus   bool
	DungeonFinder bool
	Weekly        bool
	Monthly       bool
	Seasonal      bool
	Rewarded      bool
	SortID        int32
	EventID       uint32
}

func (s *session) handleQuestgiverChooseReward(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	giverGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	questID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	reward, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if reward >= questRewardChoiceLimit {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reward", reward, "reason", "invalid choice")
		return true
	}
	if _, ok := s.questGiverEnder(ctx, giverGUID, questID); !ok {
		return true
	}
	// QuestHandler.cpp:294 — the WPE guard also covers the choose-reward
	// packet, rejecting silently before the quest template is even loaded.
	if !s.canInteractWithQuestGiver(ctx, giverGUID) {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "cannot interact with quest giver")
		return true
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		s.debug("quest reward load failed", "account", s.accountName, "quest", questID, "error", err)
		return true
	}
	if s.isQuestRewarded(ctx, questID) {
		// QuestHandler.cpp:306 — a failed CanRewardQuest(quest, true)
		// re-sends the OfferReward screen instead of dropping silently.
		// The cheat gate above (QuestHandler.cpp:293-300) still silently
		// drops non-autocomplete quests; only an auto-complete quest can
		// reach this arm with a rewarded status.
		if s.questIsAutoComplete(ctx, questID, view.Detail.Flags) {
			_ = s.sendQuestOfferReward(view, giverGUID, true)
		}
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "already rewarded")
		return true
	}
	status, err := s.characterQuestStatus(ctx, questID)
	if err != nil {
		return true
	}
	// QuestHandler.cpp:293-300 — this packet never transitions quest state;
	// the client confirms the turn-in through the request-reward packet first.
	// A cheat client skipping that step is rejected here exactly like the C++
	// gate (QUEST_STATUS_COMPLETE or Quest::IsAutoComplete, QuestDef.cpp:315).
	if status != questStatusComplete && !s.questIsAutoComplete(ctx, questID, view.Detail.Flags) {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "quest incomplete", "status", status)
		return true
	}
	// QuestHandler.cpp:299 — the cheat gate's first disjunct: an auto-complete
	// quest the player never accepted (status NONE) is only turn-inable when it
	// is see-startable (Player::CanSeeStartQuest, Player.cpp:14913). Go
	// previously let a spoofed packet turn in any auto-complete quest with no
	// class/race/level/skill/reputation or chain-prerequisite check at all.
	if status == 0 && !s.canSeeStartQuest(ctx, questID) {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "quest not visible to start")
		return true
	}
	// Player::CanRewardQuest (Player.cpp:15059-15109) re-validates the
	// day/week/month/seasonal, level, skill, and reputation gates at turn-in
	// (QuestHandler.cpp:302-303): a quest accepted before filling the 25-daily
	// roster, or whose skill/rep requirements no longer hold, fails here and
	// re-sends the OfferReward screen, like the item/money arms below. The
	// status and rewarded-state arms live in the gates above; the DELIVER
	// item and money arms follow. The InvalidReason packet rides the same
	// msg=true path as the C++ Satisfy* arms; silent arms report
	// questInvalidSilent and send nothing.
	if ok, reason := s.satisfyQuestRewardGates(ctx, questID, view.Detail.Flags); !ok {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "can reward quest re-validation failed")
		if reason != questInvalidSilent {
			_ = s.sendQuestGiverQuestInvalid(reason)
		}
		_ = s.sendQuestOfferReward(view, giverGUID, true)
		return true
	}
	// QuestHandler.cpp:284 — only reward >= QUEST_REWARD_CHOICES_COUNT (6) is
	// rejected up front; an in-range index with an empty slot
	// (RewardChoiceItemId[reward] == 0) simply grants no choice item
	// (Player::CanRewardQuest, Player.cpp:15171; Player::RewardQuest,
	// Player.cpp:15383). commitQuestReward already skips out-of-range and
	// empty choice slots, so no extra availability gate belongs here.
	if complete, itemErr := s.hasQuestRequiredItems(ctx, view.RequiredItems); itemErr != nil {
		return true
	} else if !complete {
		// QuestHandler.cpp:306-307 — a failed CanRewardQuest(quest, true)
		// re-sends the OfferReward screen instead of dropping silently; the
		// DELIVER arm also answers EQUIP_ERR_ITEM_NOT_FOUND (msg=true,
		// Player.cpp:15092).
		s.sendEquipError(equipErrItemNotFound, 0)
		_ = s.sendQuestOfferReward(view, giverGUID, true)
		return true
	}
	// Player::CanRewardQuest (Player.cpp:15094-15095): a quest that requires
	// money cannot be turned in without it — like the item arm above, the
	// failure re-sends the OfferReward screen (QuestHandler.cpp:306-307),
	// with no equip error on the money arm.
	if moneyRew := s.questRewOrReqMoney(view.Detail); moneyRew < 0 && s.player.Money < uint32(-int64(moneyRew)) {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "insufficient money")
		_ = s.sendQuestOfferReward(view, giverGUID, true)
		return true
	}
	// Player::CanRewardQuest (Player.cpp:15166-15202), the 3-argument
	// form (QuestHandler.cpp:304): the chosen reward and every fixed
	// reward must fit before RewardQuest runs. A failure sends
	// SendQuestFailed(questId, res) (msg=true, Player.cpp:15177/15194)
	// and nothing else — the client closes the gossip window on
	// SMSG_QUESTGIVER_QUEST_FAILED.
	if res := s.canRewardQuestChoice(ctx, questID, view, reward); res != equipErrOk {
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_QUEST_FAILED), buildQuestFailed(questID, uint32(res)), true)
		return true
	}
	grants, destroyedGUIDs, err := s.commitQuestReward(ctx, view, reward)
	if errors.Is(err, errQuestInventoryFull) {
		// The 3-arg check above already ran CanStoreNewItem on every
		// grant item, so this fires only when the store's own capacity
		// model disagrees with it (the shared-dest accumulation the
		// per-item checks cannot see): the reason is still
		// EQUIP_ERR_INVENTORY_FULL, sent exactly like the 3-arg arm
		// (Player::SendQuestFailed, Player.cpp:17032-17041).
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_QUEST_FAILED), buildQuestFailed(questID, uint32(equipErrInventoryFull)), true)
		return true
	}
	if errors.Is(err, errQuestAlreadyRewarded) {
		s.debug("quest reward rejected", "account", s.accountName, "quest", questID, "reason", "already rewarded in current reset window")
		return true
	}
	if err != nil {
		s.debug("quest reward commit failed", "account", s.accountName, "quest", questID, "error", err)
		return true
	}
	if !s.applyQuestRewardGrants(ctx, view, questID, giverGUID, reward, grants, destroyedGUIDs, true) {
		return false
	}
	// QuestHandler.cpp:330-335 — Eluna CREATURE_EVENT_ON_QUEST_REWARD
	// (event 34) fires from the reward-completion switch arm AFTER the
	// next-quest chain (SendQuestGiverQuestDetails) and ClearMenus, not
	// before the grant: a script observing OnQuestReward sees the chain's
	// auto-accept add already applied. The reward-choice index rides as the
	// opt argument. Go previously fired the hooks at the top of the grant
	// flow, ahead of every grant and the chain.
	s.fireCreatureQuestHook(ctx, giverGUID, scripting.CreatureEventOnQuestReward, s.luaQuest(ctx, questID), reward)
	// SmartAI::OnQuestReward twin (SmartAI.cpp:782-785).
	if motion := s.findCreatureMotion(giverGUID); motion != nil {
		s.server.smartQuestRewarded(ctx, motion, s.playerGUID, questID, reward)
	}
	s.fireGameObjectQuestHook(ctx, giverGUID, scripting.GameObjectEventOnQuestReward, s.luaQuest(ctx, questID), reward)
	return true
}

// satisfyQuestRewardGates mirrors the re-validation arms of
// Player::CanRewardQuest (Player.cpp:15059-15109) that the ChooseReward
// handler otherwise skips: SatisfyQuestDay/Week/Month/Seasonal, Level, Skill,
// and Reputation. The status, rewarded-state, DELIVER-item, and money arms
// are the handler's own gates and are not repeated here. The returned reason
// is the QuestFailedReason the C++ msg=true path sends for that arm, or
// questInvalidSilent where C++ sends nothing. The DisableMgr arm (C36) has
// no Go model and stays out.
func (s *session) satisfyQuestRewardGates(ctx context.Context, questID uint32, flags uint32) (bool, uint32) {
	if s == nil || s.player == nil {
		return true, questInvalidSilent
	}
	// Player::SatisfyQuestDay/Week/Seasonal (Player.cpp:15954+), msg=false
	// arms, plus the monthly arm from canTakeQuest.
	if !s.satisfyQuestRepeatGates(ctx, questID, int64(flags)) {
		return false, s.questRewardDailyFailReason(ctx, questID, flags)
	}
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var specialFlags int64
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
		if specialFlags&questSpecialMonthly != 0 {
			var count int64
			if s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_queststatus_monthly WHERE guid = ? AND quest = ?", s.playerGUID, questID).Scan(&count) == nil && count > 0 {
				return false, questInvalidSilent
			}
		}
	}
	// Player::SatisfyQuestLevel (Player.cpp:15619-15643): the min/max level
	// gate; a too-high level has no specific reason in C++.
	t := s.loadQuestDialogTemplate(ctx, questID)
	playerLevel := int64(s.player.Level)
	if playerLevel < t.minLevel {
		return false, questInvalidLowLevel
	}
	if t.maxLevel > 0 && playerLevel > t.maxLevel {
		return false, questInvalidDontHaveReq
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, questInvalidSilent
	}
	wdb := s.server.WorldStore.DB
	var reqSkillID, reqSkillPoints, reqMinRepFaction, reqMinRepValue, reqMaxRepFaction, reqMaxRepValue sql.NullInt64
	_ = wdb.QueryRowContext(ctx, `SELECT RequiredSkillID, RequiredSkillPoints, RequiredMinRepFaction, RequiredMinRepValue, RequiredMaxRepFaction, RequiredMaxRepValue
		FROM quest_template_addon WHERE ID = ?`, questID).Scan(&reqSkillID, &reqSkillPoints, &reqMinRepFaction, &reqMinRepValue, &reqMaxRepFaction, &reqMaxRepValue)
	// Player::SatisfyQuestSkill (Player.cpp:15595).
	if reqSkillID.Valid && reqSkillPoints.Valid && reqSkillID.Int64 > 0 {
		if s.playerSkillTotalValue(uint32(reqSkillID.Int64)) < int32(reqSkillPoints.Int64) {
			return false, questInvalidDontHaveReq
		}
	}
	// Player::SatisfyQuestReputation (Player.cpp:15830), including the
	// RepObjectiveFaction2 accept gate.
	if reqMinRepFaction.Valid && reqMinRepFaction.Int64 > 0 && reqMinRepValue.Valid {
		if s.reputationStanding(uint32(reqMinRepFaction.Int64)) < int32(reqMinRepValue.Int64) {
			return false, questInvalidDontHaveReq
		}
	}
	if reqMaxRepFaction.Valid && reqMaxRepFaction.Int64 > 0 && reqMaxRepValue.Valid {
		if s.reputationStanding(uint32(reqMaxRepFaction.Int64)) >= int32(reqMaxRepValue.Int64) {
			return false, questInvalidDontHaveReq
		}
	}
	var repObjFaction2, repObjValue2 sql.NullInt64
	if wdb.QueryRowContext(ctx, "SELECT COALESCE(RequiredFactionId2, 0), COALESCE(RequiredFactionValue2, 0) FROM quest_template WHERE ID = ?", questID).Scan(&repObjFaction2, &repObjValue2) == nil &&
		repObjFaction2.Valid && repObjFaction2.Int64 > 0 && repObjValue2.Valid {
		if s.reputationStanding(uint32(repObjFaction2.Int64)) >= int32(repObjValue2.Int64) {
			return false, questInvalidDontHaveReq
		}
	}
	return true, questInvalidSilent
}

// questRewardDailyFailReason resolves the InvalidReason for a failed
// day/week/seasonal repeat gate: Player::SatisfyQuestDay (Player.cpp:15980)
// sends INVALIDREASON_DAILY_QUESTS_REMAINING only when the 25-daily roster
// is full; an already-done daily, weekly, or seasonal quest fails silently.
func (s *session) questRewardDailyFailReason(ctx context.Context, questID uint32, flags uint32) uint32 {
	if flags&questFlagsDaily == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return questInvalidSilent
	}
	cdb := s.server.CharactersStore.DB
	var done, total int64
	if cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_queststatus_daily WHERE guid = ? AND quest = ?", s.playerGUID, questID).Scan(&done) == nil && done > 0 {
		return questInvalidSilent
	}
	if cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_queststatus_daily WHERE guid = ?", s.playerGUID).Scan(&total) == nil && total >= 25 {
		return questInvalidDailyRemaining
	}
	return questInvalidSilent
}

// canRewardQuest mirrors Player::CanRewardQuest(Quest const*, bool)
// (Player.cpp:15060-15108), the 2-argument form: the DF/auto-complete status
// arm, the day/week/month/seasonal + level/skill/reputation re-validation
// (satisfyQuestRewardGates), the rewarded gate — unconditional here, unlike
// CanCompleteQuest's repeatable carve-out — the DELIVER item arm and the
// required-money arm. The DELIVER flag is computed internally from
// RequiredItemId (ObjectMgr.cpp:4943), so len(RequiredItems) != 0 is the
// flag; the counts are live inventory counts (Player::HasItemCount takes no
// bank). DisableMgr has no Go model (same documented delta as canTakeQuest).
// msg=true sends EQUIP_ERR_ITEM_NOT_FOUND on the DELIVER arm, exactly like
// the C++; the Satisfy* INVALID sends for msg=true ride the caller's reason
// handling, as in the turn-in path above.
func (s *session) canRewardQuest(ctx context.Context, questID uint32, msg bool) bool {
	if s == nil || s.player == nil {
		return false
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		return false
	}
	flags := view.Detail.Flags
	// Player::CanRewardQuest (Player.cpp:15064-15067): a quest that is
	// neither DF nor auto-complete must already be complete in the log.
	if !s.questIsDFQuest(ctx, questID) && !s.questIsAutoComplete(ctx, questID, flags) {
		if status, serr := s.characterQuestStatus(ctx, questID); serr != nil || status != questStatusComplete {
			return false
		}
	}
	if ok, _ := s.satisfyQuestRewardGates(ctx, questID, flags); !ok {
		return false
	}
	// Player::CanRewardQuest (Player.cpp:15075-15077): rewarded and not
	// repeatable is a cheating case, ignored without message — but the gate
	// itself is unconditional, unlike CanCompleteQuest :14979.
	if s.isQuestRewarded(ctx, questID) {
		return false
	}
	if len(view.RequiredItems) != 0 {
		if complete, _ := s.hasQuestRequiredItems(ctx, view.RequiredItems); !complete {
			if msg {
				s.sendEquipError(equipErrItemNotFound, 0)
			}
			return false
		}
	}
	if moneyRew := s.questRewOrReqMoney(view.Detail); moneyRew < 0 && s.player.Money < uint32(-int64(moneyRew)) {
		return false
	}
	return true
}

// canRewardQuestChoice mirrors Player::CanRewardQuest(Quest const*,
// uint32, bool) (Player.cpp:15166-15202), the 3-argument form: the chosen
// reward item must fit first, then every fixed reward item, each through
// CanStoreNewItem. The choice slot indexes the raw RewardChoiceItemId
// array — loadQuestDetailData compacts ChoiceItems, so the slot is read
// from quest_template directly. Returns EQUIP_ERR_OK when the whole
// grant fits, else the first failing InventoryResult, which the caller
// sends as SendQuestFailed. The shared-dest accumulation C++ gets from
// passing one dest vector through both arms is not visible here — the
// per-item checks run against the same live inventory, and the store's
// own capacity failure covers the residual case with
// EQUIP_ERR_INVENTORY_FULL.
func (s *session) canRewardQuestChoice(ctx context.Context, questID uint32, view questRewardView, reward uint32) uint8 {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return equipErrItemNotFound
	}
	if reward < questRewardChoiceLimit {
		var choiceID, choiceCount int64
		column := "RewardChoiceItemID" + itoa(int(reward)+1)
		quantityColumn := "RewardChoiceItemQuantity" + itoa(int(reward)+1)
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE("+column+", 0), COALESCE("+quantityColumn+", 0) FROM quest_template WHERE ID = ?", questID).Scan(&choiceID, &choiceCount); err == nil && choiceID > 0 {
			if res := s.canStoreNewItem(ctx, s.playerGUID, uint32(choiceID), uint32(choiceCount)); res != equipErrOk {
				return res
			}
		}
	}
	for _, item := range view.Detail.RewardItems {
		if item.ID == 0 {
			continue
		}
		if res := s.canStoreNewItem(ctx, s.playerGUID, item.ID, item.Quantity); res != equipErrOk {
			return res
		}
	}
	return equipErrOk
}

// rewardTrackingQuest mirrors the TRACKING arm of Player::CompleteQuest
// (Player.cpp:15304-15307): RewardQuest(qInfo, 0, this, false). The quest is
// rewarded automatically with the choice-0 grant set — ObjectMgr only honors
// RewardChoiceItemId[0] for TRACKING quests (ObjectMgr.cpp:4727) — and
// announce=false, so no SMSG_QUESTGIVER_QUEST_COMPLETE goes out. The quest
// giver is the player itself: MailSender(Object*) (Mail.cpp:50-53) writes
// MAIL_NORMAL with the player GUID counter.
func (s *session) rewardTrackingQuest(ctx context.Context, questID uint32) {
	if s == nil || s.player == nil {
		return
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		s.debug("quest tracking reward failed", "account", s.accountName, "quest", questID, "error", err)
		return
	}
	grants, destroyedGUIDs, err := s.commitQuestReward(ctx, view, 0)
	if err != nil {
		s.debug("quest tracking reward failed", "account", s.accountName, "quest", questID, "error", err)
		return
	}
	s.applyQuestRewardGrants(ctx, view, questID, s.playerGUID, 0, grants, destroyedGUIDs, false)
}

// getNextQuestInChain mirrors Player::GetNextQuest (Player.cpp:14893-14916),
// the turn-in chain arm of HandleQuestgiverChooseRewardOpcode
// (QuestHandler.cpp:309-352). The quest's GetNextQuestInChain
// (Quest::GetNextQuestInChain = quest_template.RewardNextQuest, QuestDef.h:253)
// is returned only when the giver can start it: GetCreatureQuestRelations and
// GetGOQuestRelations read the STARTER tables (ObjectMgr.h:1152/1155,
// LoadQuestRelationsHelper, ObjectMgr.cpp:8411/8439), not the ender tables.
// Creature GUIDs cover the C++ GetCreatureOrPetOrVehicle arm — pet GUIDs embed
// their entry — resolved with the same entry chain as questGiverEnder. A
// missing chain row, a missing quest template, or a giver that cannot start
// the chain quest all yield 0, exactly like the C++ nullptr returns.
func (s *session) getNextQuestInChain(ctx context.Context, giverGUID uint64, questID uint32) uint32 {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0
	}
	wdb := s.server.WorldStore.DB
	var rewardNext uint64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(RewardNextQuest, 0) FROM quest_template WHERE ID = ?", questID).Scan(&rewardNext); err != nil || rewardNext == 0 {
		return 0
	}
	var chainExists int64
	if err := wdb.QueryRowContext(ctx, "SELECT 1 FROM quest_template WHERE ID = ?", rewardNext).Scan(&chainExists); err != nil {
		return 0
	}
	nextID := uint32(rewardNext)
	table := "creature_queststarter"
	if uint16(giverGUID>>48) == 0xF110 {
		table = "gameobject_queststarter"
	}
	if entry := uint32((giverGUID >> 24) & 0x00FFFFFF); entry != 0 && questRelationExists(ctx, wdb, table, entry, nextID) {
		return nextID
	}
	if creature := s.luaCreature(ctx, giverGUID); creature != nil {
		if entry := objectUint32OrZero(creature, "Entry"); entry != 0 && questRelationExists(ctx, wdb, table, entry, nextID) {
			return nextID
		}
	}
	var dbEntry int64
	if err := wdb.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", uint32(giverGUID&0x00FFFFFF)).Scan(&dbEntry); err == nil && dbEntry > 0 &&
		questRelationExists(ctx, wdb, table, uint32(dbEntry), nextID) {
		return nextID
	}
	return 0
}

// applyQuestRewardGrants runs the post-commit grant arms of
// Player::RewardQuest (Player.cpp:15380-15515), shared by the turn-in packet
// and the .quest reward GM command (cs_quest.cpp:313:
// player->RewardQuest(quest, 0, player)). announce mirrors the RewardQuest
// announce parameter: false skips the SMSG_QUESTGIVER_QUEST_COMPLETE packet
// (Player::SendQuestReward, Player.cpp:15470) and the gossip close —
// Player::RewardQuest itself never touches the gossip frame.
func (s *session) applyQuestRewardGrants(ctx context.Context, view questRewardView, questID uint32, giverGUID uint64, reward uint32, grants []questItemGrant, destroyedGUIDs []uint64, announce bool) bool {
	wdb := s.server.WorldStore.DB
	// Player::RewardQuest (Player.cpp:15336, :15518) sets CanDelayTeleport
	// for the whole reward body ("protect code from quest, which cast on
	// player far teleport as a reward"): a reward-spell teleport defers
	// until the grants finish.
	s.delayTeleportDepth++
	defer func() {
		s.delayTeleportDepth--
		if s.delayTeleportDepth == 0 {
			s.drainPendingTeleport()
		}
	}()
	// C++ Player::RewardQuest (Player.cpp:15439-15448): the quest reward mail
	// goes out as part of the reward flow, once the reward is committed.
	s.sendQuestRewardMail(ctx, questID, giverGUID)
	for slot := range s.player.QuestLog {
		if s.player.QuestLog[slot].QuestID == questID {
			s.player.QuestLog[slot] = questLogEntry{}
			s.sendPlayerQuestLogUpdate(slot)
			break
		}
	}
	// Player::RewardQuest (Player.cpp:15361): the quest leaves the timed
	// set on turn-in.
	s.removeTimedQuest(questID)
	for _, fullGUID := range destroyedGUIDs {
		s.sendDestroyObject(fullGUID, false)
		s.despawnItem(fullGUID)
	}
	for _, grant := range grants {
		if err := s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, grant.Bag, grant.Slot, grant.Entry, grant.Count, grant.InventoryCount, grant.Stacked, true, false, false), true); err != nil {
			return false
		}
		// Player::AddItemDurations (Player.cpp:12251): freshly granted
		// duration items push SMSG_ITEM_TIME_UPDATE at store time.
		if !grant.Stacked && grant.Duration > 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(uint64(grant.ItemGUID)|(uint64(0x4000)<<48), grant.Duration), true)
		}
	}
	// Player::RewardQuest (Player.cpp:15406-15411): the money arm runs the
	// signed RewOrReqMoney through ModifyMoney — required money subtracts
	// (clamped at zero on overdraw), positive rewards stop at
	// MAX_MONEY_AMOUNT, and at max level the quest pays the better of the
	// normal reward and the max-level bonus (Quest::GetRewOrReqMoney,
	// QuestDef.cpp:287-298).
	moneyRew := s.questRewOrReqMoney(view.Detail)
	moneyRew = s.fireMoneyChangeHook(ctx, moneyRew)
	newMoney, _ := applyMoneyDelta(s.player.Money, moneyRew)
	s.setPlayerMoney(ctx, newMoney)
	rewardXP := uint32(0)
	// Player::RewardQuest (Player.cpp:15399-15401): no XP for an already
	// rewarded repeatable quest (DF quests exempt).
	if !s.isQuestRewarded(ctx, view.Detail.ID) || s.questIsDFQuest(ctx, view.Detail.ID) {
		rewardXP = s.calculateQuestRewardXP(ctx, view.Detail.ID, view.Detail.RewardXPDifficulty)
	}
	// Player::RewardQuest (Player.cpp:15403-15404):
	// SPELL_AURA_MOD_XP_QUEST_PCT (291) scales the quest XP after the rate.
	if rewardXP > 0 {
		rewardXP = uint32(float64(rewardXP) * float64(ResolveAuraPercentMultiplier(s.gatedAuraModifierAmounts(spellAuraModXPQuestPct, s.auraModifierCandidatesFiltered(spellAuraModXPQuestPct, nil)))))
	}
	if rewardXP > 0 {
		s.grantXP(ctx, rewardXP)
	}
	// Player::RewardQuest (Player.cpp:15409-15413): quest honor is granted at
	// the PLAYER level via RewardHonor(nullptr, 0, honor) (Player.cpp:6865).
	// The arena gate (victim-null arm returns false in an arena) and the
	// player-inactive aura gate apply; the victim-only aura multiplier arm is
	// moot with a null victim, and the world honor rate multiplies last
	// (Player.cpp:6993). The C++ only calls when the gain is non-zero.
	if honor := s.calculateQuestHonorGain(ctx, view.Detail.ID, uint32(s.player.Level)); honor > 0 && !s.hasAura(honorAuraInactiveID) && !s.inArenaNow() {
		s.updateHonorFields()
		s.grantHonor(ctx, int32(float64(honor)*s.honorRate()), 0, 0)
	}
	// Player::RewardQuest (Player.cpp:15414-15420): a CharTitleId reward earns
	// the title via SetTitle (Player.cpp:24814) — the CharTitles.dbc MaskID
	// bit in the known-titles field plus SMSG_TITLE_EARNED.
	if titleID := view.Detail.RewardTitleID; titleID > 0 && s.server.Data != nil {
		if title, found, terr := s.server.Data.CharTitle(titleID); terr == nil && found {
			if idx := title.MaskID / 32; int(idx) < len(s.player.KnownTitles) {
				if s.player.KnownTitles[idx]&(uint32(1)<<(title.MaskID%32)) == 0 {
					s.player.KnownTitles[idx] |= uint32(1) << (title.MaskID % 32)
					s.persistTitles(ctx, s)
					packet := protocol.NewBuffer(8)
					packet.WriteU32(title.MaskID)
					packet.WriteU32(1) // 1 - earned, 0 - lost
					_ = s.write(uint16(protocol.OpcodeSMSG_TITLE_EARNED), packet.Bytes(), true)
				}
			}
		}
	}
	// Player::RewardQuest (Player.cpp:15422-15425): bonus talents accumulate
	// in the quest-reward talent count (the DK Ebon-Hold arm at 18812 feeds
	// the same counter); Go's playerState.QuestBonus is that counter, and it
	// is recomputed from character_queststatus_rewarded at login.
	if talents := view.Detail.RewardTalents; talents > 0 {
		s.player.QuestBonus += talents
		s.sendPlayerUpdate()
	}
	// Player::RewardQuest (Player.cpp:15427-15428): RewArenaPoints goes
	// through ModifyArenaPoints (Player.cpp:7085): clamp at zero, persist.
	if arena := view.Detail.RewardArenaPoints; arena != 0 {
		s.modifyQuestArenaPoints(ctx, arena)
	}
	// Player::RewardQuest (Player.cpp:15500): reputation rewards run the
	// full Player::RewardReputation pipeline — the template values are
	// QuestFactionReward.dbc field indices, not flat reputation.
	s.rewardQuestReputation(ctx, view, questID)
	// Player::RewardQuest (Player.cpp:15476-15497): the quest's reward spell
	// is cast after the quest is marked complete (some spells gate on the
	// completed state via spell_area data). GetRewSpellCast() — the DB
	// RewardSpell column (QuestDef.h:274) — wins; GetRewSpell() — the DB
	// RewardDisplaySpell column (QuestDef.h:273) — is the fallback. Both are
	// triggered casts; Go's castSpellDirect is the triggered bridge. The
	// questgiver-creature cast arm is visual-only — the cast is triggered —
	// so Go casts as the player, which teaches SPELL_EFFECT_LEARN_SPELL
	// payloads through the normal cast pipeline.
	rewardSpellID := uint32(0)
	if view.Detail.RewardSpell > 0 {
		rewardSpellID = uint32(view.Detail.RewardSpell)
	} else if view.Detail.RewardDisplaySpell > 0 {
		rewardSpellID = view.Detail.RewardDisplaySpell
	}
	if rewardSpellID > 0 {
		s.castSpellDirect(ctx, rewardSpellID, s.playerGUID)
	}
	// Player::SendQuestReward (Player.cpp:17013-17027): the packet zeroes XP at
	// max level; the honor field is 10 * CalculateHonorGain at the quest's
	// level (Player::GetQuestLevel: quest level when positive, else the
	// player's level).
	packetXP := rewardXP
	if s.server != nil && uint32(s.player.Level) >= s.server.Config.MaxPlayerLevel {
		packetXP = 0
	}
	var qLevel int64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT QuestLevel FROM quest_template WHERE ID = ?", questID).Scan(&qLevel)
	}
	if qLevel <= 0 {
		qLevel = int64(s.player.Level)
	}
	packetHonor := 10 * s.calculateQuestHonorGain(ctx, questID, uint32(qLevel))
	if announce {
		// Player::SendQuestReward (Player.cpp:17016) fires the world-event
		// condition machine before sending the packet.
		if s.server != nil {
			s.server.handleGameEventQuestComplete(ctx, questID)
		}
		if err := s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_QUEST_COMPLETE), buildQuestRewardComplete(view.Detail.ID, packetXP, uint32(moneyRew), packetHonor, view.Detail.RewardTalents, uint32(view.Detail.RewardArenaPoints)), true); err != nil {
			return false
		}
	}
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	if giverGUID != 0 {
		entry, _ := questGiverMailSource(ctx, s, giverGUID)
		status := uint8(questDialogNone)
		if entry != 0 {
			if qStatus, err := s.questDialogStatus(ctx, entry); err == nil {
				status = qStatus
			}
		}
		packet := protocol.NewBuffer(9)
		packet.WriteU64(giverGUID)
		packet.WriteU8(status)
		_ = s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_STATUS), packet.Bytes(), true)
	}
	// Player::RewardQuest (Player.cpp:15515): the turn-in re-broadcasts the
	// multiple status so nearby questgivers' "?" states refresh in-session
	// instead of waiting for a re-login, zone change, or manual query.
	s.sendQuestgiverStatusMultiple(ctx)
	// Player::RewardQuest (Player.cpp:15507-15510): turning in a PvP-flagged
	// quest recomputes the hostile state — the completed quest no longer
	// forces it — and pushes the new flags.
	if view.Detail.Flags&questFlagsPVP != 0 {
		if s.applyZoneState(ctx, s.player, s.player.Zone, s.areaID, false) {
			s.sendPlayerUpdate()
		}
	}
	if announce {
		s.gossip = nil
		s.gossipClosed = true
	}
	// Player::RewardQuest (Player.cpp:15513/15520): SendQuestUpdate runs at
	// the very end of the reward flow, after the status multiple
	// broadcast, right before the status-change hook.
	s.sendQuestUpdate(ctx, questID)
	s.triggerPlayerEvent(ctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), questID)
	// QuestHandler.cpp:309-352 — the turn-in chain arm of
	// HandleQuestgiverChooseRewardOpcode. It runs only on the choose-reward
	// packet path (announce with a real giver): the TRACKING arm and the GM
	// command call RewardQuest without a chain. The next quest goes out only
	// when the giver can start it (Player::GetNextQuest, Player.cpp:14893)
	// and the player can take it silently (CanTakeQuest(nextQuest, false));
	// an auto-accept chain quest is added behind the full
	// CanAddQuest(nextQuest, true) gate (Player::CanAddQuest, Player.cpp:14946)
	// with the Eluna OnQuestAccept hooks fired by the caller
	// (Player::AddQuestAndCheckCompletion, Player.cpp:15104), and the details
	// packet then carries the original giver GUID with activateAccept=true.
	if announce && giverGUID != 0 {
		if nextQuestID := s.getNextQuestInChain(ctx, giverGUID, questID); nextQuestID != 0 {
			if canTake, terr := s.canTakeQuest(ctx, nextQuestID); terr == nil && canTake {
				if nextData, derr := s.loadQuestDetailData(ctx, nextQuestID); derr == nil {
					var chainSpecialFlags int64
					_ = wdb.QueryRowContext(ctx, "SELECT SpecialFlags FROM quest_template_addon WHERE ID = ?", nextQuestID).Scan(&chainSpecialFlags)
					if (nextData.Flags&questFlagsAutoAccept != 0 || chainSpecialFlags&4 != 0) && s.canAddQuest(ctx, nextQuestID, true) {
						s.addQuestToPlayer(ctx, nextQuestID, giverGUID)
						s.fireCreatureQuestHook(ctx, giverGUID, scripting.CreatureEventOnQuestAccept, s.luaQuest(ctx, nextQuestID))
						// SmartAI::OnQuestAccept twin (SmartAI.cpp:777-780).
						if motion := s.findCreatureMotion(giverGUID); motion != nil {
							s.server.smartQuestAccepted(ctx, motion, s.playerGUID, nextQuestID)
						}
						s.fireGameObjectQuestHook(ctx, giverGUID, scripting.GameObjectEventOnQuestAccept, s.luaQuest(ctx, nextQuestID))
						s.fireItemQuestHook(ctx, giverGUID, nextQuestID)
					}
					// GossipDef.cpp:411 — the chain details packet's InformUnit is
					// the turner-in's current sharing info, not zero.
					_ = s.write(uint16(protocol.OpcodeSMSG_QUEST_GIVER_QUEST_DETAILS), buildQuestGiverDetails(nextData, giverGUID, s.sharingQuestSender, true), true)
				}
			}
		}
	}
	s.debug("quest rewarded", "account", s.accountName, "quest", questID, "reward", reward, "items", len(grants), "money", view.Detail.RewardMoney)
	return true
}

// questGiverMailSource resolves the quest giver's creature/gameobject entry
// and its mail message type, mirroring the MailSender(Object*) constructor
// (Mail.cpp:38-57): creatures send as MAIL_CREATURE (3) with the creature
// entry, gameobjects as MAIL_GAMEOBJECT (4) with the gameobject entry,
// stationery MAIL_STATIONERY_DEFAULT in both cases.
func questGiverMailSource(ctx context.Context, s *session, giverGUID uint64) (entry uint32, messageType uint32) {
	messageType = 3 // MAIL_CREATURE (Mail.h:39)
	if creature := s.luaCreature(ctx, giverGUID); creature != nil {
		entry = objectUint32OrZero(creature, "Entry")
	} else if goObj := s.luaGameObject(ctx, giverGUID); goObj != nil {
		entry = objectUint32OrZero(goObj, "Entry")
		messageType = 4 // MAIL_GAMEOBJECT (Mail.h:40)
	}
	if entry == 0 {
		entry = uint32((giverGUID >> 24) & 0x00FFFFFF)
	}
	if entry == 0 && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		rawGUID := giverGUID & 0x00000000FFFFFFFF
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", rawGUID).Scan(&entry)
	}
	return entry, messageType
}

// sendQuestRewardMail mirrors the quest reward mail arm of Player::RewardQuest
// (Player.cpp:15439-15448): when quest_template_addon.RewardMailTemplateID is
// set, the player receives a template mail once the reward commits. The sender
// is quest_mail_sender.RewardMailSenderEntry (MailSender(uint32) ->
// MAIL_CREATURE) or, when unset, the quest giver. ObjectMgr.cpp:5148-5168
// zeroes the template id when the template is missing from MailTemplate.dbc
// or is shared by more than one quest, so no mail goes out in either case.
// MailDraft::SendMailTo (Mail.cpp:187-215) anchors deliver_time on now +
// RewMailDelaySecs; quest template mails never carry COD and the sender is a
// creature entry (never a GM player), so the 30-day expire arm applies. The
// subject/body are stored empty — the client renders them from MailTemplate.dbc
// by mailTemplateId — and checked is MAIL_CHECK_MASK_HAS_BODY (0x10).
func (s *session) sendQuestRewardMail(ctx context.Context, questID uint32, giverGUID uint64) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	wdb := s.server.WorldStore.DB
	cdb := s.server.CharactersStore.DB
	var templateID, delaySecs uint32
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(RewardMailTemplateID, 0), COALESCE(RewardMailDelay, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&templateID, &delaySecs); err != nil || templateID == 0 {
		return
	}
	var useCount int
	if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM quest_template_addon WHERE RewardMailTemplateID = ?", templateID).Scan(&useCount); err != nil || useCount != 1 {
		return
	}
	if _, ok, err := s.server.Data.MailTemplate(templateID); err != nil || !ok {
		return
	}
	var senderEntry uint32
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(RewardMailSenderEntry, 0) FROM quest_mail_sender WHERE QuestId = ?", questID).Scan(&senderEntry)
	messageType := uint32(3) // MAIL_CREATURE (Mail.h:39)
	if senderEntry == 0 {
		senderEntry, messageType = questGiverMailSource(ctx, s, giverGUID)
	}
	// Player::CompleteQuest's TRACKING arm calls RewardQuest(qInfo, 0, this,
	// false): the quest giver is the player itself, so MailSender(Object*)
	// (Mail.cpp:50-53) writes MAIL_NORMAL with the player GUID counter,
	// not a creature sender.
	if giverGUID != 0 && s != nil && giverGUID == s.playerGUID {
		senderEntry, messageType = uint32(s.playerGUID), 0 // MAIL_NORMAL (Mail.h:36)
	}
	now := time.Now().Unix()
	deliverTime := now + int64(delaySecs)
	expireTime := deliverTime + mailSendExpireDelay(false, 0)
	var money uint32
	// C++ MailDraft::prepareItems (Mail.cpp:102-104): the mail sent after
	// turning in the quest "The Good News and The Bad News" contains 100g.
	if templateID == 123 {
		money = 1000000
	}
	// MailDraft::prepareItems (Mail.cpp:106-121): roll the template's
	// mail_loot_template items for the receiver.
	itemGUIDs := s.server.rollMailTemplateItems(ctx, templateID, s.playerGUID)
	hasItems := 0
	if len(itemGUIDs) > 0 {
		hasItems = 1
	}
	nextMailID := s.server.generateMailID()
	_, _ = cdb.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, ?, 41, ?, ?, ?, '', '', ?, ?, ?, ?, 0, 16)`,
		nextMailID, messageType, templateID, senderEntry, s.playerGUID, hasItems, expireTime, deliverTime, money)
	for _, ig := range itemGUIDs {
		_, _ = cdb.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", nextMailID, ig, s.playerGUID)
	}
	s.sendMailNotify(s.playerGUID)
}

func (s *session) commitQuestReward(ctx context.Context, view questRewardView, choice uint32) ([]questItemGrant, []uint64, error) {
	grants, destroyedGUIDs, _, err := s.commitQuestRewardOptions(ctx, view, choice, false, false, false)
	return grants, destroyedGUIDs, err
}

// commitQuestRewardOptions is commitQuestReward with the gates the
// dungeon-finder grant must not apply. LFGMgr::FinishDungeon
// (LFGMgr.cpp:1686-1696) calls Player::RewardQuest directly on a quest the
// player never accepted: selection (firstQuest vs otherQuest) is the only
// gate, so a quest already recorded for the day must still grant (the
// otherQuest fallback), and DestroyItemCount never fails on a missing
// required item — it just destroys what is there. The turn-in packet and
// the tracking/GM paths keep both gates via commitQuestReward.
// mailOverflow is the third DF-only gate: Player::RewardQuest
// (Player.cpp:15363-15389) never fails the grant on a full inventory — a
// fixed reward item that does not fit whole is mailed in full via
// SendItemRetrievalMail when the quest IsDFQuest, and the choice item has
// no mail arm, so it is simply dropped when it does not fit. The normal
// path keeps the all-or-nothing rollback (CanRewardQuest gates it first).
// Overflow items are returned for the caller to mail; they are not grants.
func (s *session) commitQuestRewardOptions(ctx context.Context, view questRewardView, choice uint32, skipClaimedCheck, lenientTurnIn, mailOverflow bool) ([]questItemGrant, []uint64, []questRewardItem, error) {
	// ITEM_EVENT_ON_REMOVE (5) for the turn-in destroys fires only once
	// the reward transaction has committed: firing inside the transaction
	// would also fire on a later rollback, and the rows are unresolvable
	// after commit, so destroyQuestTurnInItems captures the Lua Item
	// objects first and this defer fires them last. Defer order matters:
	// registered before the inventoryMu unlock defer, it runs after the
	// unlock (LIFO), so no hook runs while inventoryMu is held — the
	// guild retryable closure keeps the same Lua-free-under-inventoryMu
	// rule.
	var removedTurnInItems []*scripting.Object
	defer func() {
		for _, item := range removedTurnInItems {
			s.fireItemRemoveHookWithObject(ctx, item)
		}
	}()
	s.server.inventoryMu.Lock()
	defer s.server.inventoryMu.Unlock()
	questState, err := s.loadQuestRewardPersistenceState(ctx, view.Detail.ID)
	if err != nil {
		return nil, nil, nil, err
	}

	fixed := append([]questRewardItem(nil), view.Detail.RewardItems...)
	choiceIdx := -1
	if len(view.Detail.ChoiceItems) > 0 && choice < uint32(len(view.Detail.ChoiceItems)) {
		fixed = append(fixed, view.Detail.ChoiceItems[choice])
		choiceIdx = len(fixed) - 1
	}
	equippedBags := s.getEquippedBags(ctx, s.playerGUID)
	stackables := make(map[uint32]int64)
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		for _, it := range fixed {
			if it.ID > 0 {
				var st int64
				_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT stackable FROM item_template WHERE entry = ?", it.ID).Scan(&st)
				st = int64(itemMaxStackSize(st))
				stackables[it.ID] = st
			}
		}
	}

	tx, err := s.server.CharactersStore.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	rollback := func(cause error) ([]questItemGrant, []uint64, []questRewardItem, error) {
		_ = tx.Rollback()
		return nil, nil, nil, cause
	}
	if !skipClaimedCheck {
		if err := rejectClaimedQuestReward(ctx, tx, s.playerGUID, view.Detail.ID, questState); err != nil {
			return rollback(err)
		}
	}
	inventory, err := loadInventoryRewardRecords(ctx, tx, s.playerGUID)
	if err != nil {
		return rollback(err)
	}
	destroyedGUIDs, removedTurnInCandidates, err := s.destroyQuestTurnInItems(ctx, tx, inventory, view, view.Detail.ID, lenientTurnIn)
	if err != nil {
		return rollback(err)
	}
	grants, overflow, err := s.storeQuestRewardItems(ctx, tx, inventory, fixed, equippedBags, stackables, mailOverflow, choiceIdx)
	if err != nil {
		return rollback(err)
	}
	// The money arm commits atomically with the reward; the absolute write
	// mirrors SetMoney so required-money subtraction behaves identically on
	// signed and unsigned money columns (the old relative write wrapped the
	// negative amount through uint32, inflating SQLite money).
	moneyRew := s.questRewOrReqMoney(view.Detail)
	if moneyRew != 0 {
		newMoney, _ := applyMoneyDelta(s.player.Money, moneyRew)
		if _, err := tx.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ? AND account = ?", newMoney, s.playerGUID, s.accountID); err != nil {
			return rollback(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM character_queststatus WHERE guid = ? AND quest = ?", s.playerGUID, view.Detail.ID); err != nil {
		return rollback(err)
	}
	insertIgnore := "INSERT OR IGNORE"
	if s.server.CharactersStore.Backend != database.BackendSQLite {
		insertIgnore = "INSERT IGNORE"
	}
	if questState.DailyStatus && (questState.DungeonFinder || s.hasFreeDailyQuestSlot()) {
		// Player::SetDailyQuestStatus (Player.cpp:23445-23453) lands a
		// plain daily only in a free PLAYER_FIELD_DAILY_QUESTS_1 slot,
		// and _SaveDailyQuestStatus (Player.cpp:20234-20262) persists
		// only those slots plus m_DFQuests, so a 26th daily leaves no
		// row at all; inserting unconditionally here recorded it in
		// character_queststatus_daily with no in-memory slot.
		if _, err := tx.ExecContext(ctx, insertIgnore+" INTO character_queststatus_daily (guid, quest, time) VALUES (?, ?, ?)", s.playerGUID, view.Detail.ID, time.Now().Unix()); err != nil {
			return rollback(err)
		}
	} else if questState.Weekly {
		if _, err := tx.ExecContext(ctx, insertIgnore+" INTO character_queststatus_weekly (guid, quest) VALUES (?, ?)", s.playerGUID, view.Detail.ID); err != nil {
			return rollback(err)
		}
	} else if questState.Monthly {
		if _, err := tx.ExecContext(ctx, insertIgnore+" INTO character_queststatus_monthly (guid, quest) VALUES (?, ?)", s.playerGUID, view.Detail.ID); err != nil {
			return rollback(err)
		}
	} else if questState.Seasonal {
		if _, err := tx.ExecContext(ctx, insertIgnore+" INTO character_queststatus_seasonal (guid, quest, event) VALUES (?, ?, ?)", s.playerGUID, view.Detail.ID, questState.EventID); err != nil {
			return rollback(err)
		}
	}
	if questState.Rewarded {
		if _, err := tx.ExecContext(ctx, insertIgnore+" INTO character_queststatus_rewarded (guid, quest, active) VALUES (?, ?, 1)", s.playerGUID, view.Detail.ID); err != nil {
			return rollback(err)
		}
	}
	questID := view.Detail.ID
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	removedTurnInItems = removedTurnInCandidates
	for _, item := range view.RequiredItems {
		if item.ID != 0 && item.Quantity != 0 {
			s.adjustQuestItemCount(ctx, item.ID, item.Quantity, false)
		}
	}
	// Only stored counts register as held quest items: mailed overflow and
	// a dropped choice item are not in the inventory. On the normal path
	// grants sum to the full fixed quantities, so this is unchanged there.
	storedByEntry := make(map[uint32]uint32)
	for _, grant := range grants {
		storedByEntry[grant.Entry] += grant.Count
	}
	for entry, count := range storedByEntry {
		if entry != 0 && count != 0 {
			s.adjustQuestItemCount(ctx, entry, count, true)
		}
	}
	s.applyQuestRewardPersistenceState(questID, questState)
	s.updateAchievementCriteria(criteriaTypeCompleteQuest, questID, 1)
	s.updateAchievementCriteria(criteriaTypeQuestCount, 0, 1)
	if moneyRew > 0 {
		s.updateAchievementCriteria(criteriaTypeMoneyFromQuest, 0, uint32(moneyRew))
	}
	if questState.SortID > 0 {
		s.updateAchievementCriteria(criteriaTypeCompleteQuestsInZone, uint32(questState.SortID), 1)
	}
	if questState.DailyFlag {
		s.updateAchievementCriteria(criteriaTypeCompleteDailyQuest, 0, 1)
		s.updateAchievementCriteria(criteriaTypeCompleteDailyQuestDaily, 0, 1)
	}
	return grants, destroyedGUIDs, overflow, nil
}

func rejectClaimedQuestReward(ctx context.Context, tx *sql.Tx, guid uint64, questID uint32, state questRewardPersistenceState) error {
	queries := []struct {
		enabled bool
		query   string
		args    []any
	}{
		{state.Rewarded, "SELECT 1 FROM character_queststatus_rewarded WHERE guid = ? AND quest = ? AND active = 1 LIMIT 1", []any{guid, questID}},
		{state.DailyStatus, "SELECT 1 FROM character_queststatus_daily WHERE guid = ? AND quest = ? LIMIT 1", []any{guid, questID}},
		{state.Weekly, "SELECT 1 FROM character_queststatus_weekly WHERE guid = ? AND quest = ? LIMIT 1", []any{guid, questID}},
		{state.Monthly, "SELECT 1 FROM character_queststatus_monthly WHERE guid = ? AND quest = ? LIMIT 1", []any{guid, questID}},
		{state.Seasonal, "SELECT 1 FROM character_queststatus_seasonal WHERE guid = ? AND quest = ? AND event = ? LIMIT 1", []any{guid, questID, state.EventID}},
	}
	for _, check := range queries {
		if !check.enabled {
			continue
		}
		var found int
		err := tx.QueryRowContext(ctx, check.query, check.args...).Scan(&found)
		if err == nil {
			return errQuestAlreadyRewarded
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *session) loadQuestRewardPersistenceState(ctx context.Context, questID uint32) (questRewardPersistenceState, error) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return questRewardPersistenceState{}, errors.New("world database unavailable for quest reward state")
	}
	var flags uint32
	var sortID int32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Flags, QuestSortID FROM quest_template WHERE ID = ?", questID).Scan(&flags, &sortID); err != nil {
		return questRewardPersistenceState{}, err
	}
	var specialFlags uint32
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
	if err != nil && err != sql.ErrNoRows {
		return questRewardPersistenceState{}, err
	}
	specialFlags &= questSpecialAllowed
	if flags&(questFlagsDaily|questFlagsWeekly) != 0 {
		specialFlags |= questSpecialRepeatable
	}
	state := questRewardPersistenceState{
		DailyFlag:     flags&questFlagsDaily != 0,
		DailyStatus:   flags&questFlagsDaily != 0 || specialFlags&questSpecialDungeonFind != 0,
		DungeonFinder: specialFlags&questSpecialDungeonFind != 0,
		Weekly:        flags&questFlagsWeekly != 0,
		Monthly:       specialFlags&questSpecialMonthly != 0,
		SortID:        sortID,
	}
	state.Seasonal = isSeasonalQuestSort(sortID) && specialFlags&questSpecialRepeatable == 0
	state.Rewarded = !state.DungeonFinder && !state.DailyFlag && (specialFlags&questSpecialRepeatable == 0 || state.Weekly || state.Monthly || state.Seasonal)
	if state.DailyStatus || state.Weekly {
		state.Monthly = false
		state.Seasonal = false
	} else if state.Monthly {
		state.Seasonal = false
	}
	if state.Seasonal {
		// GameEventMgr.cpp:804-814 applies the relation rows in table
		// order with later rows overwriting earlier ones; see
		// seasonalEventIDForQuest.
		eventID, ok, err := s.seasonalEventIDForQuest(ctx, questID)
		if err != nil {
			return questRewardPersistenceState{}, err
		}
		if ok {
			state.EventID = uint32(uint16(eventID))
		}
	}
	return state, nil
}

// seasonalEventIDForQuest mirrors the GameEventMgr startup load
// (GameEventMgr.cpp:787,804-814): game_event_seasonal_questrelation rows
// are applied in table order with later rows overwriting earlier ones,
// so the last non-negative row wins; a quest with no row has no event.
// The grant path and the reward gates must agree on the event, so they
// share this lookup instead of QueryRowContext, which returns an
// arbitrary first row and could key the grant and its gates on
// different events for a multi-relation quest.
func (s *session) seasonalEventIDForQuest(ctx context.Context, questID uint32) (int64, bool, error) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, false, nil
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT eventEntry FROM game_event_seasonal_questrelation WHERE questId = ?", questID)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	var eventID int64
	found := false
	for rows.Next() {
		var entry int64
		if err := rows.Scan(&entry); err != nil {
			return 0, false, err
		}
		if entry >= 0 {
			eventID = entry
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	return eventID, found, nil
}

func isSeasonalQuestSort(sortID int32) bool {
	switch sortID {
	case -22, -284, -366, -369, -370, -374, -376:
		return true
	default:
		return false
	}
}

// hasFreeDailyQuestSlot mirrors the first-zero-slot scan in
// Player::SetDailyQuestStatus (Player.cpp:23445-23453): a plain daily
// quest lands only when a PLAYER_FIELD_DAILY_QUESTS_1 slot is free.
func (s *session) hasFreeDailyQuestSlot() bool {
	if s == nil || s.player == nil {
		return false
	}
	for _, id := range s.player.DailyQuests {
		if id == 0 {
			return true
		}
	}
	return false
}

func (s *session) applyQuestRewardPersistenceState(questID uint32, state questRewardPersistenceState) {
	if s.player == nil {
		return
	}
	if state.DailyStatus {
		// Player::SetDailyQuestStatus (Player.cpp:23439-23462) sets
		// m_lastDailyQuestTime only when the quest lands: a DF quest
		// always lands in m_DFQuests, a plain daily only in a free
		// PLAYER_FIELD_DAILY_QUESTS_1 slot; a full roster is a no-op.
		landed := false
		if state.DungeonFinder {
			if s.player.DungeonFinderQuests == nil {
				s.player.DungeonFinderQuests = make(map[uint32]struct{})
			}
			s.player.DungeonFinderQuests[questID] = struct{}{}
			landed = true
		} else {
			for index := range s.player.DailyQuests {
				if s.player.DailyQuests[index] == 0 {
					s.player.DailyQuests[index] = questID
					landed = true
					break
				}
			}
		}
		if landed {
			if dailyTime := time.Now().Unix(); dailyTime > s.player.LastDailyQuestTime {
				s.player.LastDailyQuestTime = dailyTime
			}
		}
		return
	}
	if state.Weekly {
		if s.player.WeeklyQuests == nil {
			s.player.WeeklyQuests = make(map[uint32]struct{})
		}
		s.player.WeeklyQuests[questID] = struct{}{}
	} else if state.Monthly {
		if s.player.MonthlyQuests == nil {
			s.player.MonthlyQuests = make(map[uint32]struct{})
		}
		s.player.MonthlyQuests[questID] = struct{}{}
	} else if state.Seasonal {
		if s.player.SeasonalQuests == nil {
			s.player.SeasonalQuests = make(map[uint32]map[uint32]struct{})
		}
		if s.player.SeasonalQuests[state.EventID] == nil {
			s.player.SeasonalQuests[state.EventID] = make(map[uint32]struct{})
		}
		s.player.SeasonalQuests[state.EventID][questID] = struct{}{}
	}
}

// removeSeasonalQuestRecord mirrors the seasonal leg of
// Player::RemoveRewardedQuest (Player.cpp:16206-16215): a seasonal quest
// leaves the per-event set, so the cooldown row goes with it and the quest
// stops reporting rewarded for the current event. The C++ runtime set is
// the character_queststatus_seasonal table itself (Player::_LoadSeasonalQuestStatus
// loads it, _SaveSeasonalQuests rewrites it), so Go deletes the row
// directly instead of waiting for a save pass; the in-memory entry goes
// with it. A missing template or a non-seasonal quest is a no-op.
func (s *session) removeSeasonalQuestRecord(ctx context.Context, questID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	state, err := s.loadQuestRewardPersistenceState(ctx, questID)
	if err != nil || !state.Seasonal {
		return
	}
	if s.player.SeasonalQuests != nil {
		if quests, ok := s.player.SeasonalQuests[state.EventID]; ok {
			delete(quests, questID)
		}
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_queststatus_seasonal WHERE guid = ? AND quest = ? AND event = ?", s.playerGUID, questID, state.EventID)
}

func loadInventoryRewardRecords(ctx context.Context, tx *sql.Tx, guid uint64) ([]inventoryRewardRecord, error) {
	rows, err := tx.QueryContext(ctx, "SELECT ci.bag, ci.slot, ci.item, ii.itemEntry, ii.count FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? ORDER BY ci.bag, ci.slot", guid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]inventoryRewardRecord, 0)
	for rows.Next() {
		var bag, slot, itemGUID, entry, count int64
		if err := rows.Scan(&bag, &slot, &itemGUID, &entry, &count); err != nil {
			return nil, err
		}
		if bag < 0 || slot < 0 || slot > 255 || itemGUID < 0 || itemGUID > int64(^uint32(0)) || entry < 0 || entry > int64(^uint32(0)) || count <= 0 {
			continue
		}
		if count > int64(^uint32(0)) {
			count = int64(^uint32(0))
		}
		result = append(result, inventoryRewardRecord{Bag: bag, Slot: uint8(slot), ItemGUID: uint32(itemGUID), Entry: uint32(entry), Count: uint32(count)})
	}
	return result, rows.Err()
}

type rewardSlotLocation struct {
	BagKey    int64
	ClientBag uint8
	Slot      uint8
}

func (s *session) storeQuestRewardItems(ctx context.Context, tx *sql.Tx, inventory []inventoryRewardRecord, items []questRewardItem, equippedBags []equippedBagInfo, stackables map[uint32]int64, mailOverflow bool, choiceIdx int) ([]questItemGrant, []questRewardItem, error) {
	grants := make([]questItemGrant, 0, len(items))
	overflow := make([]questRewardItem, 0)
	for idx, item := range items {
		if item.ID == 0 || item.Quantity == 0 {
			continue
		}
		stackable := stackables[item.ID]
		if stackable < 1 {
			stackable = int64(itemMaxStackSize(stackable))
		}
		// Player::RewardQuest (Player.cpp:15363-15389) probes
		// CanStoreNewItem for the WHOLE count before storing anything:
		// a fixed item that does not fit whole is mailed in full, never
		// partially stacked, and the choice item is dropped, never mailed.
		// The probe must run before the stack loop below, which would
		// otherwise commit a partial stack before discovering the bag is
		// full. Capacity mirrors findNextRewardSlot exactly: stack space
		// in every record of this entry plus one stack per free slot.
		if mailOverflow && uint64(item.Quantity) > rewardFitCapacity(inventory, equippedBags, item.ID, stackable) {
			if idx != choiceIdx {
				overflow = append(overflow, item)
			}
			continue
		}
		remaining := uint64(item.Quantity)
		// Item::Create (Item.cpp:291) seeds ITEM_FIELD_DURATION from the
		// template at once on every freshly created quest-reward stack.
		rewardDuration, rewardCharges, rewardDurability := s.server.itemTemplateCreateSeed(ctx, item.ID)
		for index := range inventory {
			record := &inventory[index]
			if record.Entry != item.ID || record.Count >= uint32(stackable) || remaining == 0 {
				continue
			}
			space := uint64(uint32(stackable) - record.Count)
			add := remaining
			if add > space {
				add = space
			}
			record.Count += uint32(add)
			remaining -= add
			if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", record.Count, record.ItemGUID); err != nil {
				return nil, nil, err
			}
			clientBag := resolveRewardClientBag(record.Bag, equippedBags)
			grants = append(grants, questItemGrant{
				Entry:          item.ID,
				Count:          uint32(add),
				Bag:            clientBag,
				Slot:           uint32(record.Slot),
				InventoryCount: record.Count,
				Stacked:        true,
			})
		}
		for remaining != 0 {
			loc, ok := findNextRewardSlot(inventory, equippedBags)
			if !ok {
				if !mailOverflow {
					return nil, nil, errQuestInventoryFull
				}
				// Unreachable when the fit probe above ran: capacity
				// guarantees a slot for every remaining stack. Rolling
				// back beats mailing a full count on top of the partial
				// stacks already written for this item.
				return nil, nil, errQuestInventoryFull
			}
			add := remaining
			if add > uint64(stackable) {
				add = uint64(stackable)
			}
			nextGUID := s.server.generateItemGUID()
			if nextGUID == 0 {
				return nil, nil, errors.New("item guid space exhausted")
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, creatorGuid, giftCreatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text) VALUES (?, ?, ?, 0, 0, ?, ?, ?, 0, '', 0, ?, 0, NULL)", nextGUID, item.ID, s.playerGUID, add, rewardDuration, rewardCharges, rewardDurability); err != nil {
				return nil, nil, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, loc.BagKey, loc.Slot, nextGUID); err != nil {
				return nil, nil, err
			}
			inventory = append(inventory, inventoryRewardRecord{Bag: loc.BagKey, Slot: loc.Slot, ItemGUID: nextGUID, Entry: item.ID, Count: uint32(add)})
			remaining -= add
			grants = append(grants, questItemGrant{
				ItemGUID:       nextGUID,
				Entry:          item.ID,
				Count:          uint32(add),
				Bag:            loc.ClientBag,
				Slot:           uint32(loc.Slot),
				InventoryCount: uint32(add),
				Stacked:        false,
				Duration:       uint32(rewardDuration),
			})
		}
	}
	return grants, overflow, nil
}

func findNextRewardSlot(inventory []inventoryRewardRecord, equippedBags []equippedBagInfo) (rewardSlotLocation, bool) {
	occupiedBackpack := make(map[uint8]struct{})
	for _, record := range inventory {
		if record.Bag == 0 && record.Slot >= inventoryRewardFirst && record.Slot <= inventoryRewardLast && record.Count != 0 {
			occupiedBackpack[record.Slot] = struct{}{}
		}
	}
	for slot := inventoryRewardFirst; slot <= inventoryRewardLast; slot++ {
		if _, ok := occupiedBackpack[uint8(slot)]; !ok {
			return rewardSlotLocation{BagKey: 0, ClientBag: 0, Slot: uint8(slot)}, true
		}
	}

	for _, bag := range equippedBags {
		if bag.slots == 0 {
			continue
		}
		occupiedBag := make(map[uint8]struct{})
		for _, record := range inventory {
			if record.Bag == bag.guid && record.Count != 0 {
				occupiedBag[record.Slot] = struct{}{}
			}
		}
		for slot := uint8(0); slot < uint8(bag.slots); slot++ {
			if _, ok := occupiedBag[slot]; !ok {
				return rewardSlotLocation{BagKey: bag.guid, ClientBag: bag.slot, Slot: slot}, true
			}
		}
	}

	return rewardSlotLocation{}, false
}

// rewardFitCapacity is the CanStoreNewItem probe for one reward item:
// stack space in every inventory record of this entry, plus one full
// stack per free backpack/bag slot, mirroring findNextRewardSlot's slot
// search (backpack slots 23-38, then each equipped bag's slots).
func rewardFitCapacity(inventory []inventoryRewardRecord, equippedBags []equippedBagInfo, entry uint32, stackable int64) uint64 {
	var capacity uint64
	for _, record := range inventory {
		if record.Entry == entry && record.Count < uint32(stackable) {
			capacity += uint64(uint32(stackable) - record.Count)
		}
	}
	occupiedBackpack := make(map[uint8]struct{})
	for _, record := range inventory {
		if record.Bag == 0 && record.Slot >= inventoryRewardFirst && record.Slot <= inventoryRewardLast && record.Count != 0 {
			occupiedBackpack[record.Slot] = struct{}{}
		}
	}
	freeBackpack := int(inventoryRewardLast-inventoryRewardFirst+1) - len(occupiedBackpack)
	if freeBackpack > 0 {
		capacity += uint64(freeBackpack) * uint64(stackable)
	}
	for _, bag := range equippedBags {
		if bag.slots <= 0 {
			continue
		}
		occupied := make(map[uint8]struct{})
		for _, record := range inventory {
			if record.Bag == bag.guid && record.Count != 0 && record.Slot < uint8(bag.slots) {
				occupied[record.Slot] = struct{}{}
			}
		}
		if free := int(bag.slots) - len(occupied); free > 0 {
			capacity += uint64(free) * uint64(stackable)
		}
	}
	return capacity
}

func resolveRewardClientBag(bagKey int64, equippedBags []equippedBagInfo) uint8 {
	if bagKey == 0 {
		return 0
	}
	for _, bag := range equippedBags {
		if bag.guid == bagKey {
			return bag.slot
		}
	}
	return 0
}

func buildItemPushResult(playerGUID uint64, bag uint8, slot, entry, count, inventoryCount uint32, stacked, received, created, sendChatMessage bool) []byte {
	packet := protocol.NewBuffer(48)
	packet.WriteU64(playerGUID)
	if received {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	if created {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	if sendChatMessage {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	packet.WriteU8(bag)
	if stacked {
		packet.WriteU32(^uint32(0))
	} else {
		packet.WriteU32(slot)
	}
	packet.WriteU32(entry)
	packet.WriteU32(0)
	packet.WriteI32(0)
	packet.WriteU32(count)
	packet.WriteU32(inventoryCount)
	return packet.Bytes()
}

// writeNewItemPushResult mirrors the broadcast leg of Player::SendNewItem
// (Player.cpp:14352-14355): broadcast=true with a group sends the push to
// every group member (Group::BroadcastPacket, Group.cpp:1824 — the recipient
// included, no extra direct write); ungrouped it goes direct.
func (s *session) writeNewItemPushResult(groupID uint64, payload []byte) {
	if s != nil && s.server != nil && groupID != 0 {
		s.server.broadcastToGroup(groupID, uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), payload)
		return
	}
	if s != nil {
		_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), payload, true)
	}
}

// calculateQuestHonorGain mirrors Quest::CalculateHonorGain
// (QuestDef.cpp:348-367): level clamps at GT_MAX_LEVEL (100); the
// TeamContributionPoints.dbc Data row scales the kill-honor multiplier by
// 0.1 and the flat addition is summed on. A missing DBC row or zero
// addition/multiplier yields zero, exactly like the C++ early-outs.
func (s *session) calculateQuestHonorGain(ctx context.Context, questID, level uint32) uint32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var addition int64
	var multiplier float64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(RewardHonor, 0), COALESCE(RewardKillHonor, 0) FROM quest_template WHERE ID = ?", questID).Scan(&addition, &multiplier)
	}
	if addition <= 0 && multiplier <= 0 {
		return 0
	}
	if level > 100 {
		level = 100
	}
	data, ok, err := s.server.Data.TeamContributionPoints(level)
	if err != nil || !ok {
		return 0
	}
	return uint32(data*float32(multiplier)*0.1) + uint32(addition)
}

// inArenaNow mirrors the InArena() gate of Player::RewardHonor
// (Player.cpp:6865): Go keeps no live-instance model, so an arena queue
// entry past wait-queue (BGStatusInProgress) is the established proxy —
// the same proxy the arena-team leave arm uses.
// inArenaNow is the Player::InArena (Player.cpp:23647-23653) test for the
// RewardHonor arms (Player.cpp:6868): a live arena roster. The old
// InProgress-only slot test went false during STATUS_WAIT_LEAVE, when
// C++ still refuses honor — the roster survives the wait-leave window
// (processArenaLeave runs only after ArenaTimeToAutoRemove).
func (s *session) inArenaNow() bool {
	return s.inArena()
}

// modifyQuestArenaPoints is the Player::RewardQuest call site
// (Player.cpp:15435) of the shared ModifyArenaPoints twin: the total
// clamps at zero and at CONFIG_MAX_ARENA_POINTS (Player.cpp:7085). The
// C++ call site and ModifyArenaPoints carry no account-security gate,
// so GM accounts earn quest arena points like everyone else.
func (s *session) modifyQuestArenaPoints(ctx context.Context, value int32) {
	s.modifyArenaPoints(ctx, value)
}

func buildQuestRewardComplete(questID, xp, money, honor, talents, arena uint32) []byte {
	packet := protocol.NewBuffer(24)
	packet.WriteU32(questID)
	packet.WriteU32(xp)
	packet.WriteU32(money)
	packet.WriteU32(honor)
	packet.WriteU32(talents)
	packet.WriteU32(arena)
	return packet.Bytes()
}

func buildQuestFailed(questID, reason uint32) []byte {
	packet := protocol.NewBuffer(8)
	packet.WriteU32(questID)
	packet.WriteU32(reason)
	return packet.Bytes()
}

func (s *session) calculateQuestRewardXP(ctx context.Context, questID, xpDiff uint32) uint32 {
	if xpDiff >= 9 {
		return 0
	}
	// Quest::GetXPReward (QuestDef.cpp:202-215): the quest's own level feeds
	// the QuestXP.dbc lookup; the player level substitutes only for level -1
	// quests. The diff-factor scaling and RoundXPValue apply before the
	// quest XP rate.
	var qLevel int64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT QuestLevel FROM quest_template WHERE ID = ?", questID).Scan(&qLevel)
	}
	playerLevel := int64(0)
	if s.player != nil {
		playerLevel = int64(s.player.Level)
	}
	if qLevel <= 0 {
		qLevel = playerLevel
	}
	if qLevel < 1 {
		qLevel = 1
	} else if qLevel > 100 {
		qLevel = 100
	}
	entry, ok := questXPDBC[uint32(qLevel)]
	if !ok {
		return 0
	}
	diffFactor := 2*(qLevel-playerLevel) + 20
	if diffFactor < 1 {
		diffFactor = 1
	} else if diffFactor > 10 {
		diffFactor = 10
	}
	xp := roundQuestXPValue(uint32(diffFactor) * entry[xpDiff] / 10)
	if s.server != nil {
		// Quest::GetXPReward (QuestDef.cpp:218-221): a nonzero
		// MinQuestScaledXPRatio floors the reward at the scaled
		// difficulty value, before the quest XP rate.
		if ratio := s.server.Config.MinQuestScaledXpRatio; ratio > 0 {
			if minScaledXP := roundQuestXPValue(entry[xpDiff]) * uint32(ratio) / 100; minScaledXP > xp {
				xp = minScaledXP
			}
		}
		xp = uint32(float64(xp) * s.server.Config.XPRateQuest)
	}
	return xp
}

var questXPDBC = map[uint32][9]uint32{
	1:  {0, 10, 20, 40, 60, 80, 100, 120, 160},
	2:  {0, 15, 45, 85, 130, 170, 215, 255, 340},
	3:  {0, 25, 65, 125, 190, 250, 315, 380, 500},
	4:  {0, 35, 90, 180, 270, 355, 445, 540, 710},
	5:  {0, 45, 110, 225, 335, 450, 560, 670, 900},
	6:  {0, 55, 135, 270, 405, 540, 680, 810, 1080},
	7:  {0, 65, 160, 315, 475, 630, 790, 950, 1260},
	8:  {0, 70, 175, 350, 530, 700, 880, 1050, 1400},
	9:  {0, 80, 195, 390, 590, 780, 980, 1150, 1560},
	10: {0, 85, 210, 420, 630, 840, 1050, 1250, 1680},
	11: {0, 90, 220, 440, 660, 880, 1100, 1300, 1760},
	12: {0, 90, 225, 455, 680, 910, 1150, 1350, 1820},
	13: {0, 90, 230, 455, 680, 910, 1150, 1350, 1820},
	14: {0, 100, 245, 490, 740, 980, 1250, 1450, 1960},
	15: {0, 105, 270, 540, 800, 1050, 1350, 1600, 2100},
	16: {0, 115, 290, 580, 880, 1150, 1450, 1750, 2300},
	17: {0, 125, 315, 630, 950, 1250, 1600, 1900, 2500},
	18: {0, 135, 340, 680, 1000, 1350, 1700, 2050, 2700},
	19: {0, 145, 365, 730, 1100, 1450, 1800, 2200, 2900},
	20: {0, 155, 390, 780, 1150, 1550, 1950, 2350, 3100},
	21: {0, 165, 415, 830, 1250, 1650, 2050, 2500, 3300},
	22: {0, 175, 435, 870, 1300, 1750, 2200, 2600, 3500},
	23: {0, 185, 460, 920, 1400, 1850, 2300, 2750, 3700},
	24: {0, 195, 485, 970, 1450, 1950, 2400, 2900, 3900},
	25: {0, 200, 510, 1000, 1500, 2000, 2550, 3050, 4000},
	26: {0, 210, 530, 1050, 1600, 2100, 2650, 3150, 4200},
	27: {0, 220, 550, 1100, 1650, 2200, 2750, 3300, 4400},
	28: {0, 230, 570, 1150, 1700, 2300, 2850, 3400, 4600},
	29: {0, 235, 590, 1200, 1750, 2350, 2950, 3550, 4700},
	30: {0, 245, 610, 1200, 1850, 2450, 3050, 3650, 4900},
	31: {0, 250, 630, 1250, 1900, 2540, 3150, 3800, 5080},
	32: {0, 270, 670, 1350, 2000, 2710, 3350, 4050, 5420},
	33: {0, 290, 720, 1450, 2150, 2900, 3600, 4350, 5800},
	34: {0, 310, 770, 1550, 2300, 3100, 3850, 4650, 6200},
	35: {0, 330, 820, 1650, 2450, 3300, 4100, 4950, 6600},
	36: {0, 350, 870, 1750, 2600, 3500, 4350, 5250, 7000},
	37: {0, 370, 920, 1850, 2750, 3710, 4600, 5550, 7420},
	38: {0, 390, 980, 1950, 2900, 3920, 4900, 5850, 7840},
	39: {0, 410, 1030, 2050, 3100, 4140, 5150, 6200, 8280},
	40: {0, 435, 1090, 2150, 3250, 4370, 5450, 6550, 8740},
	41: {0, 455, 1140, 2250, 3400, 4590, 5700, 6850, 9180},
	42: {0, 480, 1200, 2400, 3600, 4820, 6000, 7200, 9640},
	43: {0, 505, 1260, 2500, 3750, 5050, 6300, 7550, 10100},
	44: {0, 525, 1320, 2600, 3950, 5290, 6600, 7900, 10580},
	45: {0, 550, 1380, 2750, 4150, 5540, 6900, 8300, 11080},
	46: {0, 575, 1440, 2850, 4300, 5790, 7200, 8650, 11580},
	47: {0, 600, 1510, 3000, 4500, 6040, 7550, 9050, 12080},
	48: {0, 625, 1570, 3100, 4700, 6290, 7850, 9400, 12580},
	49: {0, 655, 1630, 3250, 4900, 6550, 8150, 9800, 13100},
	50: {0, 680, 1700, 3400, 5100, 6810, 8500, 10200, 13620},
	51: {0, 705, 1760, 3500, 5300, 7070, 8800, 10600, 14140},
	52: {0, 730, 1830, 3650, 5500, 7340, 9150, 11000, 14680},
	53: {0, 760, 1900, 3800, 5700, 7610, 9500, 11400, 15220},
	54: {0, 785, 1970, 3900, 5900, 7890, 9850, 11800, 15780},
	55: {0, 815, 2040, 4050, 6100, 8170, 10200, 12250, 16340},
	56: {0, 845, 2110, 4200, 6300, 8450, 10550, 12650, 16900},
	57: {0, 870, 2180, 4350, 6500, 8730, 10900, 13050, 17460},
	58: {0, 900, 2250, 4500, 6750, 9020, 11250, 13500, 18040},
	59: {0, 930, 2320, 4650, 6950, 9310, 11600, 13950, 18620},
	60: {0, 955, 2380, 4750, 7150, 9550, 11900, 14300, 19100},
	61: {0, 970, 2400, 4850, 7300, 9800, 12200, 14700, 19600},
	62: {0, 1000, 2550, 5000, 7600, 10050, 12600, 15050, 20100},
	63: {0, 1050, 2600, 5250, 7800, 10400, 12950, 15550, 20800},
	64: {0, 1080, 2650, 5400, 8050, 10750, 13350, 16000, 21500},
	65: {0, 1100, 2700, 5500, 8250, 11000, 13750, 16500, 22000},
	66: {0, 1130, 2850, 5650, 8550, 11300, 14150, 17000, 22600},
	67: {0, 1160, 2900, 5800, 8750, 11650, 14600, 17450, 23300},
	68: {0, 1200, 3050, 6000, 9000, 12000, 14950, 17950, 24000},
	69: {0, 1230, 3100, 6150, 9250, 12300, 15400, 18450, 24600},
	70: {0, 1250, 3150, 6250, 9500, 12650, 15800, 19000, 25300},
	71: {0, 2000, 5050, 10050, 15100, 20100, 25150, 30150, 40200},
	72: {0, 2050, 5100, 10150, 15250, 20300, 25400, 30450, 40600},
	73: {0, 2050, 5150, 10250, 15400, 20500, 25650, 30750, 41000},
	74: {0, 2100, 5200, 10400, 15550, 20750, 25950, 31150, 41500},
	75: {0, 2100, 5250, 10500, 15700, 20950, 26200, 31450, 41900},
	76: {0, 2100, 5300, 10600, 15850, 21150, 26450, 31750, 42300},
	77: {0, 2150, 5350, 10700, 16050, 21400, 26750, 32100, 42800},
	78: {0, 2150, 5400, 10800, 16200, 21600, 27000, 32400, 43200},
	79: {0, 2200, 5450, 10900, 16350, 21800, 27250, 32700, 43600},
	80: {0, 2200, 5500, 11050, 16550, 22050, 27550, 33100, 44100},
}

// questRewOrReqMoney mirrors Quest::GetRewOrReqMoney (QuestDef.cpp:287-298).
// The template RewardMoney rides the view as uint32, wrapping the signed DB
// value; int32() recovers it. Negative money is required money (returned
// as-is); positive rewards scale by RATE_MONEY_QUEST, and at max level the
// quest pays the better of the normal reward and the max-level bonus
// (GetRewMoneyMaxLevel), which is zero under QUEST_FLAGS_NO_MONEY_FROM_XP.
// Go exposes no money-rate config; the C++ defaults are 1.0, so the rate
// arms are identity here.
func (s *session) questRewOrReqMoney(detail questDetailData) int32 {
	raw := int32(detail.RewardMoney)
	if raw < 0 {
		return raw
	}
	if s.player == nil || s.server == nil || uint32(s.player.Level) < s.server.Config.MaxPlayerLevel {
		return raw
	}
	bonus := int32(0)
	if detail.Flags&questFlagsNoMoneyFromXP == 0 {
		bonus = int32(detail.RewardBonusMoney)
	}
	if bonus > raw {
		return bonus
	}
	return raw
}

// applyMoneyDelta mirrors Player::ModifyMoney (Player.cpp:22821-22845) as a
// pure function: a zero amount is a no-op, negative amounts clamp at zero on
// overdraw (no wrap), and positive amounts past MAX_MONEY_AMOUNT are
// rejected (ok=false, value unchanged — the quest path ignores the failure
// exactly like RewardQuest ignores ModifyMoney's return).
func applyMoneyDelta(current uint32, amount int32) (uint32, bool) {
	if amount == 0 {
		return current, true
	}
	if amount < 0 {
		if need := uint32(-int64(amount)); current > need {
			return current - need, true
		}
		return 0, true
	}
	if current < maxMoneyAmount-uint32(amount) {
		return current + uint32(amount), true
	}
	return current, false
}

// fireMoneyChangeHook fires Eluna PLAYER_EVENT_ON_MONEY_CHANGE (14):
// Eluna::OnMoneyChanged (PlayerHooks.cpp:203-226), (event, player, amount),
// with the chained-argument convention (ReplaceArgument): each handler may
// return a number that rewrites the amount the next handler sees and the
// engine finally applies. A zero amount never fires (ModifyMoney returns
// true before the hook, Player.cpp:22823). A hook failure is logged and
// the current amount stands, the fireGiveXPHook convention.
func (s *session) fireMoneyChangeHook(ctx context.Context, amount int32) int32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil || amount == 0 {
		return amount
	}
	args := []any{scripting.PlayerEventMoneyChange, s.luaPlayer(), amount}
	_, err := s.server.Features.Scripts.TriggerPlayerEventUpdated(ctx, scripting.PlayerEventMoneyChange, args, func(returns []any) {
		if len(returns) == 0 {
			return
		}
		if n, ok := returns[0].(float64); ok {
			if n > float64(math.MaxInt32) {
				amount = math.MaxInt32
			} else if n < float64(math.MinInt32) {
				amount = math.MinInt32
			} else {
				amount = int32(n)
			}
			args[2] = amount
		}
	})
	if err != nil {
		s.debug("lua money-change hook failed", "account", s.accountName, "error", err)
	}
	return amount
}

// modifyPlayerMoney is Player::ModifyMoney (Player.cpp:22821-22841) with
// the hook leg: the amount runs the money-change hook first, then
// applyMoneyDelta applies it (negative clamps at zero, positive past
// MAX_MONEY_AMOUNT is rejected with EQUIP_ERR_TOO_MUCH_GOLD and no
// change, the sendError=true default). Callers keep their own persistence
// and quest MoneyChanged scan, the SetMoney legs ModifyMoney runs after
// applying. It sends no update packet: callers that sent one before keep
// sending it.
func (s *session) modifyPlayerMoney(ctx context.Context, amount int32) bool {
	if s == nil || s.player == nil {
		return false
	}
	amount = s.fireMoneyChangeHook(ctx, amount)
	value, ok := applyMoneyDelta(s.player.Money, amount)
	if !ok {
		// Player::ModifyMoney (Player.cpp:22836-22840): the money-limit
		// hook fires before the equip error, on the rejected amount.
		s.triggerPlayerEvent(ctx, scripting.PlayerEventMoneyLimit, s.luaPlayer(), amount)
		s.sendEquipError(equipErrTooMuchGold, 0)
		return false
	}
	s.player.Money = value
	return true
}

// setPlayerMoney persists an absolute money value, mirroring the
// SetMoney/MoneyChanged leg of Player::ModifyMoney (Player.cpp:22847).
func (s *session) setPlayerMoney(ctx context.Context, value uint32) {
	if s.player == nil {
		return
	}
	s.player.Money = value
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", value, s.playerGUID)
	}
	s.sendPlayerUpdate()
	// Player::SetMoney (Player.cpp:22847-22851): every money change runs
	// the quest MoneyChanged scan.
	s.questMoneyChanged(ctx)
	// Player::SetMoney (Player.cpp:22851-22856) also fires
	// ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_GOLD_VALUE_OWNED on the new
	// balance (PROGRESS_HIGHEST, AchievementMgr.cpp:1042-1043), the
	// max-raise setAchievementCriteria the login path already uses; the
	// quest-reward path is the only setPlayerMoney caller, so this is the
	// leg that was missing for quest gold.
	s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, value)
}

// questMoneyChanged mirrors Player::MoneyChanged (Player.cpp:16860-16882),
// the quest leg of every money change: the quest log is scanned for
// required-money quests (RewOrReqMoney < 0). An incomplete quest whose
// requirement is now met completes (gated by CanCompleteQuest); a complete
// quest whose requirement broke flips back via IncompleteQuest.
func (s *session) questMoneyChanged(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	wdb := s.server.WorldStore.DB
	money := int64(s.player.Money)
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		questID := s.player.QuestLog[slot].QuestID
		if questID == 0 {
			continue
		}
		var reqMoney int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(RewOrReqMoney, 0) FROM quest_template WHERE ID = ?", questID).Scan(&reqMoney); err != nil || reqMoney >= 0 {
			continue
		}
		required := -reqMoney
		status, err := s.characterQuestStatus(ctx, questID)
		if err != nil {
			continue
		}
		switch status {
		case questStatusIncomplete:
			if money >= required && s.canCompleteQuest(ctx, questID) {
				s.completeQuest(ctx, questID)
			}
		case questStatusComplete:
			if money < required {
				s.incompleteQuest(ctx, questID)
			}
		}
	}
}

// destroyQuestTurnInItems mirrors the item-destruction arms at the head of
// Player::RewardQuest (Player.cpp:15338-15359): required objective items and
// source (ItemDrop) items leave the player's bags. A quest-bound item
// (bonding BIND_QUEST_ITEM) on a non-repeatable quest is wiped entirely when
// no other quest still needs it — checked with the turn-in variant of
// HasQuestForItem for required items (:15341) and the plain variant for
// source items (:15352); otherwise only the required count is destroyed.
// Items without an item_template row are skipped, like the C++ null-template
// arm.
func (s *session) destroyQuestTurnInItems(ctx context.Context, tx *sql.Tx, inventory []inventoryRewardRecord, view questRewardView, questID uint32, lenient bool) ([]uint64, []*scripting.Object, error) {
	type destroySpec struct {
		entry      uint32
		count      uint32
		destroyAll bool
		strict     bool
	}
	specs := make([]destroySpec, 0, len(view.RequiredItems)+len(view.SourceItems))
	repeatable := s.questIsRepeatable(ctx, questID)
	plan := func(items []questRewardItem, turnIn bool, strict bool) {
		for _, item := range items {
			if item.ID == 0 {
				continue
			}
			spec := destroySpec{entry: item.ID, count: item.Quantity, strict: strict}
			var bonding int64 = -1
			if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT bonding FROM item_template WHERE entry = ?", item.ID).Scan(&bonding)
			}
			if bonding < 0 {
				continue
			}
			if item.Quantity > 0 && bonding == questBindQuestItem && !repeatable && !s.hasQuestForItemEx(ctx, item.ID, questID, turnIn) {
				spec.destroyAll = true
			}
			specs = append(specs, spec)
		}
	}
	plan(view.RequiredItems, true, true)
	plan(view.SourceItems, false, false)
	var destroyed []uint64
	var removed []*scripting.Object
	for _, spec := range specs {
		remaining := uint64(spec.count)
		if spec.destroyAll {
			remaining = ^uint64(0)
		}
		for index := range inventory {
			record := &inventory[index]
			if record.Entry != spec.entry || record.Count == 0 || remaining == 0 {
				continue
			}
			remove := uint64(record.Count)
			if remove > remaining {
				remove = remaining
			}
			record.Count -= uint32(remove)
			remaining -= remove
			if record.Count == 0 {
				fullGUID := uint64(record.ItemGUID) | (uint64(0x4000) << 48)
				destroyed = append(destroyed, fullGUID)
				// Player::RewardQuest destroys via DestroyItemCount, so
				// each fully-consumed stack fires ITEM_EVENT_ON_REMOVE
				// (5). The object must resolve now: the transaction's
				// deletes are invisible to the pool reader until commit,
				// but the row is gone after commit, so capture it here
				// and fire after commit (see commitQuestRewardOptions).
				if obj := s.sessionLuaItem(ctx, uint64(record.ItemGUID)); obj != nil {
					removed = append(removed, obj)
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ?", record.ItemGUID); err != nil {
					return nil, nil, err
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", record.ItemGUID); err != nil {
					return nil, nil, err
				}
			} else if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET count = ? WHERE guid = ?", record.Count, record.ItemGUID); err != nil {
				return nil, nil, err
			}
		}
		if spec.strict && !lenient && !spec.destroyAll && remaining != 0 {
			return nil, nil, fmt.Errorf("required quest item %d is unavailable", spec.entry)
		}
	}
	return destroyed, removed, nil
}

// rewardQuestReputation mirrors Player::RewardReputation(Quest const*)
// (Player.cpp:6784-6825): the quest_template RewardFactionValue columns are
// QuestFactionReward.dbc field indices, not flat reputation — row 1 for
// positive values, row 2 for negative (QuestDef.cpp:456) — while
// RewardFactionOverride carries a flat value /100 that skips the aura bonus.
// Gains scale by quest source (daily/weekly/monthly/repeatable/quest) and
// the three faction team hacks gate cross-team rewards
// (ReputationMgr::IsReputationAllowedForTeam, ReputationMgr.cpp:69-82).
func (s *session) rewardQuestReputation(ctx context.Context, view questRewardView, questID uint32) {
	if s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	// Player::RewardReputation(Quest const*) (Player.cpp:6803) reads
	// GetTeamId(), i.e. m_team, so a SetFactionForRace override
	// (Player.cpp:6636) flips the team hack; the 469/67 domain is
	// playerTeam's, mapped from the effective 0/1 team.
	team := teamAlliance
	if effectiveTeamFor(s.player) == 1 {
		team = teamHorde
	}
	for i := 0; i < questRewardFactions; i++ {
		facID := view.Detail.RewardFactionID[i]
		if facID == 0 || !isReputationAllowedForQuestTeam(team, facID) {
			continue
		}
		rep := int32(0)
		noQuestBonus := false
		if override := view.Detail.RewardFactionOverride[i]; override != 0 {
			rep = override / 100
			noQuestBonus = true
		} else {
			value := view.Detail.RewardFactionValue[i]
			row := uint32(1)
			field := uint32(value)
			if value < 0 {
				row = 2
				field = uint32(-int64(value))
			}
			dbcRep, found, err := s.server.Data.QuestFactionReward(row, field)
			if err != nil || !found {
				continue
			}
			rep = dbcRep
		}
		if rep == 0 {
			continue
		}
		// Player::RewardReputation(Quest const*) (Player.cpp:6813-6823)
		// picks the CalculateReputationGain source in Daily, Weekly,
		// Monthly, Repeatable, plain order; GetQuestLevel (Player.h:1207)
		// is the quest level when positive, else the player's level.
		source := repSourceQuest
		switch {
		case view.Detail.Flags&questFlagsDaily != 0:
			source = repSourceDailyQuest
		case view.Detail.Flags&questFlagsWeekly != 0:
			source = repSourceWeeklyQuest
		default:
			var specialFlags int64
			if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
			}
			switch {
			case specialFlags&questSpecialMonthly != 0:
				source = repSourceMonthlyQuest
			case specialFlags&questSpecialRepeatable != 0:
				source = repSourceRepeatableQuest
			}
		}
		var qLevel int64
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT QuestLevel FROM quest_template WHERE ID = ?", questID).Scan(&qLevel)
		}
		if qLevel <= 0 {
			qLevel = int64(s.player.Level)
		}
		rep = s.calculateQuestReputationGain(ctx, facID, rep, noQuestBonus, source, uint32(qLevel))
		if rep == 0 || !s.spellFactionEntryExists(facID) {
			continue
		}
		s.addReputationAmount(ctx, facID, rep)
	}
}

// isReputationAllowedForQuestTeam mirrors the team hack in
// ReputationMgr::IsReputationAllowedForTeam (ReputationMgr.cpp:69-82).
func isReputationAllowedForQuestTeam(team uint32, factionID uint32) bool {
	if team == teamHorde && (factionID == 1037 || factionID == 946) {
		return false
	}
	if team == teamAlliance && factionID == 947 {
		return false
	}
	return true
}

// calculateQuestReputationGain mirrors Player::CalculateReputationGain
// (Player.cpp:6651-6726) for quest sources, in C++ order: the 156 aura
// modifier folds into percent (skipped under noQuestBonus), gains use
// 100+mod and losses 100-mod; the low-level quest rate
// ("Rate.Reputation.LowLevel.Quest", default 1.0) multiplies percent only
// when the quest level is at or below the player's gray level; a zero or
// negative percent grants nothing; the source's reward-rate column folds
// next (a zero rate disables the gain); the recruit-a-friend bonus folds
// last for every source except SPELL (quest sources qualify). The
// faction-specific 190 modifier is kill-only in C++ and is not folded here.
func (s *session) calculateQuestReputationGain(ctx context.Context, factionID uint32, rep int32, noQuestBonus bool, source repSource, questLevel uint32) int32 {
	percent := float32(100)
	if !noQuestBonus {
		if mod := s.reputationGainPctMod(factionID, false); mod != 0 {
			if rep > 0 {
				percent += float32(mod)
			} else {
				percent -= float32(mod)
			}
		}
	}
	questRate := float32(1)
	playerLevel := uint32(0)
	if s != nil {
		if s.player != nil {
			playerLevel = uint32(s.player.Level)
		}
		if s.server != nil {
			questRate = float32(s.server.Config.ReputationLowLevelQuestRate)
		}
	}
	if questRate != 1 && questLevel <= grayLevel(playerLevel) {
		percent *= questRate
	}
	if percent <= 0 {
		return 0
	}
	var ok bool
	if percent, ok = s.applyRepRewardRate(ctx, factionID, source, percent); !ok {
		return 0
	}
	if s.getsRecruitAFriendBonus(false) {
		percent *= 1 + float32(s.server.Config.ReputationRecruitAFriendBonusRate)
	}
	return int32(float32(rep) * percent / 100)
}
