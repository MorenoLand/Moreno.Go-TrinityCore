package world

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const questRequiredItems = 6

type questRewardView struct {
	Detail          questDetailData
	RequiredItems   []questRewardItem
	SourceItems     []questRewardItem
	RequestText     string
	CompleteEmote   uint32
	IncompleteEmote uint32
	RewardText      string
	OfferEmotes     []questDescEmote
}

func (s *session) handleQuestgiverCompleteQuest(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	giverGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	questID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	entry, ok := s.questGiverEnder(ctx, giverGUID, questID)
	if !ok {
		return true
	}
	// QuestHandler.cpp:529 — the WPE guard also covers the complete-quest
	// packet, rejecting silently before any template load.
	if !s.canInteractWithQuestGiver(ctx, giverGUID) {
		s.debug("quest complete rejected", "account", s.accountName, "quest", questID, "reason", "cannot interact with quest giver")
		return true
	}
	status, err := s.characterQuestStatus(ctx, questID)
	if err != nil {
		return true
	}
	// QuestHandler.cpp:531-538 — the cheat gate mirrors the turn-in twin from
	// the 07:20 tick: a complete-quest packet for a quest the player never
	// picked up and cannot see start is a spoof; reject silently.
	if status == int64(questStatusNoneValue) && !s.canSeeStartQuest(ctx, questID) {
		s.debug("quest complete rejected", "account", s.accountName, "quest", questID, "reason", "cannot see start quest")
		return true
	}
	// QuestHandler.cpp:539-540 — the battleground quest-completion arms. The
	// base Battleground::HandleQuestComplete is a no-op (Battleground.h:488);
	// only Alterac Valley overrides it (BattlegroundAV.cpp:156). C++ fires
	// this before the status==COMPLETE check, i.e. on opening the turn-in
	// dialog, not on the reward grant.
	if s.player != nil {
		if bgType, _, _, inBG := battlegroundTypeForMap(s.player.Map); inBG && bgType == 1 {
			s.server.handleAVQuestComplete(s, questID)
		}
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		return true
	}
	// QuestHandler.cpp:520-565 — this packet never changes quest state: the
	// status transition happens only in the request-reward handler, gated by
	// CanCompleteQuest (Player.cpp:14970), after the client confirms the
	// turn-in from the RequestItems screen.
	if status != questStatusComplete {
		// QuestHandler.cpp:541-548: a repeatable quest that is not complete
		// is offered RequestItems with CanCompleteRepeatableQuest; a
		// non-repeatable is offered it with CanRewardQuest(quest,false),
		// which fails the status gate here unless the quest auto-completes
		// (modeled by the required-items check below).
		if s.questIsRepeatable(ctx, questID) {
			return s.sendQuestRequestItems(view, giverGUID, s.canCompleteRepeatableQuest(ctx, questID, view, true), false)
		}
		canComplete := s.questIsAutoComplete(ctx, questID, view.Detail.Flags)
		if canComplete && len(view.RequiredItems) != 0 {
			canComplete, err = s.hasQuestRequiredItems(ctx, view.RequiredItems)
			if err != nil {
				return true
			}
		}
		// Player::CanRewardQuest (Player.cpp:15093-15095): the required-money
		// arm applies here too.
		if canComplete && view.Detail.RequiredMoney > 0 && (s.player == nil || s.player.Money < view.Detail.RequiredMoney) {
			canComplete = false
		}
		s.debug("quest request items", "account", s.accountName, "entry", entry, "quest", questID, "complete", canComplete)
		return s.sendQuestRequestItems(view, giverGUID, canComplete, false)
	}
	canComplete := true
	if len(view.RequiredItems) != 0 {
		// QuestHandler.cpp:556-560: with required items still outstanding the
		// complete branch offers RequestItems (not OfferReward); the client
		// confirms through the request-reward packet.
		canComplete, err = s.hasQuestRequiredItems(ctx, view.RequiredItems)
		if err != nil {
			return true
		}
	}
	// Player::CanRewardQuest (Player.cpp:15093-15095): required money gates
	// the complete branch as well.
	if canComplete && view.Detail.RequiredMoney > 0 && (s.player == nil || s.player.Money < view.Detail.RequiredMoney) {
		canComplete = false
	}
	if canComplete && len(view.RequiredItems) == 0 {
		s.debug("quest offer reward", "account", s.accountName, "entry", entry, "quest", questID)
		return s.sendQuestOfferReward(view, giverGUID, true)
	}
	s.debug("quest request items", "account", s.accountName, "entry", entry, "quest", questID, "complete", canComplete)
	return s.sendQuestRequestItems(view, giverGUID, canComplete, false)
}

// questIsRepeatable mirrors Quest::IsRepeatable (QuestDef.h:284):
// SpecialFlags & QUEST_SPECIAL_FLAGS_REPEATABLE (0x001), read from
// quest_template_addon like the push-to-party arm in quests.go.
func (s *session) questIsRepeatable(ctx context.Context, questID uint32) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var specialFlags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags); err != nil {
		return false
	}
	return specialFlags&questSpecialRepeatable != 0
}

// questIsAutoComplete mirrors Quest::IsAutoComplete (QuestDef.cpp:315):
// Method == 0 (the default) or the QUEST_FLAGS_AUTOCOMPLETE bit in Flags,
// never under Quests.IgnoreAutoComplete.
func (s *session) questIsAutoComplete(ctx context.Context, questID uint32, flags uint32) bool {
	if s.server != nil && s.server.Config.QuestIgnoreAutoComplete {
		return false
	}
	if flags&questAutoCompleteFlags != 0 {
		return true
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var method int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(QuestType, 0) FROM quest_template WHERE ID = ?", questID).Scan(&method); err != nil {
		return false
	}
	return method == 0
}

func (s *session) handleQuestgiverRequestReward(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	giverGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	questID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if _, ok := s.questGiverEnder(ctx, giverGUID, questID); !ok {
		return true
	}
	// QuestHandler.cpp:384 — the WPE guard also covers the request-reward
	// packet, rejecting silently before the CanCompleteQuest transition.
	if !s.canInteractWithQuestGiver(ctx, giverGUID) {
		s.debug("quest request reward rejected", "account", s.accountName, "quest", questID, "reason", "cannot interact with quest giver")
		return true
	}
	status, err := s.characterQuestStatus(ctx, questID)
	if err != nil {
		return true
	}
	// QuestHandler.cpp:385 — the transition is gated by CanCompleteQuest
	// (Player.cpp:14970) alone, not by the current status: the autocomplete
	// arm completes quests that were never accepted (status NONE). Go's
	// canCompleteQuest rejects non-autocomplete NONE quests internally (no
	// quest-log slot), matching the C++ find-fails-false arm.
	if (status == questStatusIncomplete || status == 0) && s.canCompleteQuest(ctx, questID) {
		s.completeQuest(ctx, questID)
		status = questStatusComplete
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		return true
	}
	if status != questStatusComplete || s.isQuestRewarded(ctx, questID) {
		return true
	}
	// QuestHandler.cpp:385-392 — the offer follows the status alone: an
	// already-complete quest answers the offer dialog even when
	// CanCompleteQuest is now false (Player.cpp:15060 — the INCOMPLETE arm is
	// the only true path, so a complete quest with since-lost required items
	// still gets the dialog). Go re-checked the required items here and
	// dropped those re-requests; the check is also redundant on the
	// transition path, where canCompleteQuest already verified the items.
	return s.sendQuestOfferReward(view, giverGUID, true)
}

func (s *session) questGiverEnder(ctx context.Context, guid uint64, questID uint32) (uint32, bool) {
	if creature := s.luaCreature(ctx, guid); creature != nil {
		entry := objectUint32OrZero(creature, "Entry")
		if entry != 0 && s.creatureEndsQuest(ctx, entry, questID) {
			return entry, true
		}
	}
	if object := s.luaGameObject(ctx, guid); object != nil {
		entry := objectUint32OrZero(object, "Entry")
		if entry != 0 && questRelationExists(ctx, s.server.WorldStore.DB, "gameobject_questender", entry, questID) {
			return entry, true
		}
	}
	// Fallbacks stay within the GUID's object type: C++ resolves the
	// actual object and calls its hasInvolvedQuest virtual, so a GO
	// GUID never passes on a creature ender relation (or vice versa)
	// just because the entries collide. High 0 is the login-replay
	// synthetic creature giver (entry<<24) and keeps the creature arm.
	high := uint16(guid >> 48)
	isGO := high == 0xF110
	isCreature := high == 0 || high == 0xF130 || high == 0xF150
	packedEntry := uint32((guid >> 24) & 0x00FFFFFF)
	if packedEntry != 0 {
		if isCreature && s.creatureEndsQuest(ctx, packedEntry, questID) {
			return packedEntry, true
		}
		if isGO && questRelationExists(ctx, s.server.WorldStore.DB, "gameobject_questender", packedEntry, questID) {
			return packedEntry, true
		}
	}
	// Fallback to DB spawn query
	spawnGUID := uint32(guid & 0x00FFFFFF)
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var dbEntry int64
		if isCreature {
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&dbEntry); err == nil && dbEntry > 0 {
				if s.creatureEndsQuest(ctx, uint32(dbEntry), questID) {
					return uint32(dbEntry), true
				}
			}
		}
		if isGO {
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM gameobject WHERE guid = ?", spawnGUID).Scan(&dbEntry); err == nil && dbEntry > 0 {
				if questRelationExists(ctx, s.server.WorldStore.DB, "gameobject_questender", uint32(dbEntry), questID) {
					return uint32(dbEntry), true
				}
			}
		}
	}
	return 0, false
}

func (s *session) loadQuestRewardView(ctx context.Context, questID uint32) (questRewardView, error) {
	view := questRewardView{}
	detail, err := s.loadQuestDetailData(ctx, questID)
	if err != nil {
		return view, err
	}
	view.Detail = detail
	ids := [questRequiredItems]int64{}
	counts := [questRequiredItems]int64{}
	columns := make([]string, 0, questRequiredItems*2)
	targets := make([]any, 0, questRequiredItems*2)
	for index := 1; index <= questRequiredItems; index++ {
		columns = append(columns, "RequiredItemId"+itoa(index), "RequiredItemCount"+itoa(index))
		targets = append(targets, &ids[index-1], &counts[index-1])
	}
	query := "SELECT " + strings.Join(columns, ", ") + " FROM quest_template WHERE ID = ?"
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, query, questID).Scan(targets...); err != nil {
		if !isMissingColumn(err) {
			return view, err
		}
	} else {
		for index, id := range ids {
			if id != 0 {
				view.RequiredItems = append(view.RequiredItems, questRewardItem{ID: uint32(id), Quantity: uint32(counts[index]), DisplayID: s.itemDisplayID(ctx, uint32(id))})
			}
		}
	}
	// Player::RewardQuest (Player.cpp:15348-15359): the source-item
	// (ItemDrop) loop destroys those alongside the required items.
	var dropIDs [4]int64
	var dropQty [4]int64
	dropColumns := make([]string, 0, 8)
	dropTargets := make([]any, 0, 8)
	for index := 1; index <= 4; index++ {
		dropColumns = append(dropColumns, "ItemDrop"+itoa(index), "ItemDropQuantity"+itoa(index))
		dropTargets = append(dropTargets, &dropIDs[index-1], &dropQty[index-1])
	}
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT "+strings.Join(dropColumns, ", ")+" FROM quest_template WHERE ID = ?", questID).Scan(dropTargets...); err == nil {
		for index, id := range dropIDs {
			if id != 0 {
				view.SourceItems = append(view.SourceItems, questRewardItem{ID: uint32(id), Quantity: uint32(dropQty[index]), DisplayID: s.itemDisplayID(ctx, uint32(id))})
			}
		}
	}
	var requestText sql.NullString
	var completeEmote, incompleteEmote int64
	err = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT EmoteOnComplete, EmoteOnIncomplete, CompletionText FROM quest_request_items WHERE ID = ?", questID).Scan(&completeEmote, &incompleteEmote, &requestText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !missingTable(err) {
		return view, err
	}
	view.CompleteEmote, view.IncompleteEmote, view.RequestText = uint32(completeEmote), uint32(incompleteEmote), requestText.String
	var rewardText sql.NullString
	var emoteTypes, emoteDelays [questDetailEmotes]int64
	targets = make([]any, 0, questDetailEmotes*2+1)
	for index := range emoteTypes {
		targets = append(targets, &emoteTypes[index])
	}
	for index := range emoteDelays {
		targets = append(targets, &emoteDelays[index])
	}
	targets = append(targets, &rewardText)
	err = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Emote1, Emote2, Emote3, Emote4, EmoteDelay1, EmoteDelay2, EmoteDelay3, EmoteDelay4, RewardText FROM quest_offer_reward WHERE ID = ?", questID).Scan(targets...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !missingTable(err) {
		return view, err
	}
	view.RewardText = rewardText.String
	// PlayerMenu::SendQuestGiverOfferReward (GossipDef.cpp:445-453) and
	// SendQuestGiverRequestItems (:479-487) localize RewardText from
	// quest_offer_reward_locale and CompletionText from
	// quest_request_items_locale for a non-enUS session (empty keeps
	// base, GetLocaleString).
	if s.locale != 0 && int(s.locale) < len(localeNames) && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var locReward, locRequest sql.NullString
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RewardText FROM quest_offer_reward_locale WHERE Id = ? AND locale = ?", questID, localeNames[s.locale]).Scan(&locReward); err == nil && locReward.Valid && locReward.String != "" {
			view.RewardText = locReward.String
		}
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT CompletionText FROM quest_request_items_locale WHERE Id = ? AND locale = ?", questID, localeNames[s.locale]).Scan(&locRequest); err == nil && locRequest.Valid && locRequest.String != "" {
			view.RequestText = locRequest.String
		}
	}
	for index, emoteType := range emoteTypes {
		if emoteType == 0 {
			break
		}
		view.OfferEmotes = append(view.OfferEmotes, questDescEmote{Type: uint32(emoteType), Delay: uint32(emoteDelays[index])})
	}
	return view, nil
}

// hasQuestRequiredItems mirrors the DELIVER arm of Player::CanRewardQuest
// (Player.cpp:15082-15094): Player::GetItemCount counts carried items only,
// so a quest whose deliver items sit in the bank cannot be turned in. The
// carried-only twin below holds the predicate.
func (s *session) hasQuestRequiredItems(ctx context.Context, items []questRewardItem) (bool, error) {
	return s.hasQuestRequiredItemsCarried(ctx, items)
}

// canCompleteRepeatableQuest mirrors Player::CanCompleteRepeatableQuest
// (Player.cpp:15040-15056): CanTakeQuest, the DELIVER carried-only item counts
// (Player::HasItemCount takes no bank), and the CanRewardQuest arms — the
// status gate for non-autocomplete quests, the rewarded-state gate, and the
// required-money arm. The day/week/month/level/skill/rep arms ride
// canTakeQuest, like the C++.
func (s *session) canCompleteRepeatableQuest(ctx context.Context, questID uint32, view questRewardView, repeatable bool) bool {
	canTake, err := s.canTakeQuest(ctx, questID)
	if err != nil || !canTake {
		return false
	}
	// Player::CanRewardQuest (Player.cpp:15064-15067): non-autocomplete,
	// non-DF quests must already be complete.
	if !s.questIsDFQuest(ctx, questID) && !s.questIsAutoComplete(ctx, questID, view.Detail.Flags) && view.Detail.Flags&questAutoCompleteFlags == 0 {
		if status, serr := s.characterQuestStatus(ctx, questID); serr != nil || status != questStatusComplete {
			return false
		}
	}
	if repeatable && len(view.RequiredItems) != 0 {
		ok, err := s.hasQuestRequiredItemsCarried(ctx, view.RequiredItems)
		if err != nil || !ok {
			return false
		}
	}
	// Player::CanRewardQuest (Player.cpp:15077-15079).
	if s.getQuestRewardStatus(ctx, questID) {
		return false
	}
	if view.Detail.RequiredMoney > 0 && (s.player == nil || s.player.Money < view.Detail.RequiredMoney) {
		return false
	}
	return true
}

// hasQuestRequiredItemsCarried mirrors the DELIVER arm of
// Player::CanCompleteRepeatableQuest (Player.cpp:15044-15048):
// Player::HasItemCount counts carried items only, bank excluded. The carried
// predicate follows the durability-repair arm (items.go).
func (s *session) hasQuestRequiredItemsCarried(ctx context.Context, items []questRewardItem) (bool, error) {
	for _, item := range items {
		var count int64
		err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			LEFT JOIN character_inventory AS cb ON cb.guid = ci.guid AND cb.item = ci.bag
			WHERE ci.guid = ? AND ii.itemEntry = ? AND ((ci.bag = 0 AND ci.slot >= 0 AND ci.slot < 39) OR (ci.bag != 0 AND cb.bag = 0 AND cb.slot >= 19 AND cb.slot < 23))`, s.playerGUID, item.ID).Scan(&count)
		if err != nil {
			if missingTable(err) {
				return false, nil
			}
			return false, err
		}
		if count < int64(item.Quantity) {
			return false, nil
		}
	}
	return true, nil
}

func (s *session) sendQuestRequestItems(view questRewardView, giverGUID uint64, canComplete, closeOnCancel bool) bool {
	// PlayerMenu::SendQuestGiverRequestItems (GossipDef.cpp:489-493): no
	// required items and completable skips straight to OfferReward
	// (autoLaunched=true) inside the sender, so every caller gets it.
	if len(view.RequiredItems) == 0 && canComplete {
		return s.sendQuestOfferReward(view, giverGUID, true)
	}
	emote := view.IncompleteEmote
	if canComplete {
		emote = view.CompleteEmote
	}
	packet := buildQuestGiverRequestItems(view, giverGUID, emote, canComplete, closeOnCancel)
	return s.write(uint16(protocol.OpcodeSMSG_QUESTGIVER_REQUEST_ITEMS), packet, true) == nil
}

func (s *session) sendQuestOfferReward(view questRewardView, giverGUID uint64, autoLaunched bool) bool {
	return s.write(uint16(protocol.OpcodeSMSG_QUEST_GIVER_OFFER_REWARD_MESSAGE), buildQuestGiverOfferReward(view, giverGUID, autoLaunched), true) == nil
}

func buildQuestGiverRequestItems(view questRewardView, giverGUID uint64, emote uint32, canComplete, closeOnCancel bool) []byte {
	packet := protocol.NewBuffer(256)
	packet.WriteU64(giverGUID)
	packet.WriteU32(view.Detail.ID)
	packet.WriteCString(view.Detail.Title)
	packet.WriteCString(view.RequestText)
	packet.WriteU32(0)
	packet.WriteU32(emote)
	if closeOnCancel {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	packet.WriteU32(view.Detail.Flags)
	packet.WriteU32(view.Detail.SuggestedGroupNum)
	packet.WriteU32(view.Detail.RequiredMoney)
	packet.WriteU32(uint32(len(view.RequiredItems)))
	for _, item := range view.RequiredItems {
		packet.WriteU32(item.ID)
		packet.WriteU32(item.Quantity)
		packet.WriteU32(item.DisplayID)
	}
	if canComplete {
		packet.WriteU32(3)
	} else {
		packet.WriteU32(0)
	}
	packet.WriteU32(4)
	packet.WriteU32(8)
	packet.WriteU32(16)
	return packet.Bytes()
}

func buildQuestGiverOfferReward(view questRewardView, giverGUID uint64, autoLaunched bool) []byte {
	packet := protocol.NewBuffer(512)
	packet.WriteU64(giverGUID)
	packet.WriteU32(view.Detail.ID)
	packet.WriteCString(view.Detail.Title)
	packet.WriteCString(view.RewardText)
	if autoLaunched {
		packet.WriteU8(1)
	} else {
		packet.WriteU8(0)
	}
	packet.WriteU32(view.Detail.Flags)
	packet.WriteU32(view.Detail.SuggestedGroupNum)
	packet.WriteU32(uint32(len(view.OfferEmotes)))
	for _, emote := range view.OfferEmotes {
		packet.WriteU32(emote.Delay)
		packet.WriteU32(emote.Type)
	}
	packet.WriteU32(uint32(len(view.Detail.ChoiceItems)))
	for _, item := range view.Detail.ChoiceItems {
		packet.WriteU32(item.ID)
		packet.WriteU32(item.Quantity)
		packet.WriteU32(item.DisplayID)
	}
	packet.WriteU32(uint32(len(view.Detail.RewardItems)))
	for _, item := range view.Detail.RewardItems {
		packet.WriteU32(item.ID)
		packet.WriteU32(item.Quantity)
		packet.WriteU32(item.DisplayID)
	}
	// Quest::BuildQuestRewards (QuestDef.cpp:266-270) wire values, loaded
	// as PacketReward* (money/XP/honor computed, killHonor never set).
	packet.WriteU32(uint32(view.Detail.PacketRewardMoney))
	packet.WriteU32(view.Detail.PacketRewardXP)
	packet.WriteU32(view.Detail.PacketRewardHonor)
	packet.WriteF32(0)
	// QuestGiverOfferRewardMessage::Write (QuestPackets.cpp:229): a uint32(0)
	// "unknown value" sits between RewardKillHonor and RewardDisplaySpell.
	packet.WriteU32(0)
	packet.WriteU32(view.Detail.RewardDisplaySpell)
	packet.WriteI32(view.Detail.RewardSpell)
	packet.WriteU32(view.Detail.RewardTitleID)
	packet.WriteU32(view.Detail.RewardTalents)
	packet.WriteI32(view.Detail.RewardArenaPoints)
	packet.WriteU32(0)
	for _, value := range view.Detail.RewardFactionID {
		packet.WriteU32(value)
	}
	for _, value := range view.Detail.RewardFactionValue {
		packet.WriteI32(value)
	}
	for _, value := range view.Detail.RewardFactionOverride {
		packet.WriteI32(value)
	}
	return packet.Bytes()
}
