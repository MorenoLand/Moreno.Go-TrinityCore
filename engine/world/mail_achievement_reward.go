package world

import (
	"context"
	"time"
)

// sendAchievementRewardMail mirrors the mail arm of
// AchievementMgr::CompletedAchievement reward handling
// (AchievementMgr.cpp:1544-1578). When achievement_reward.Sender is set for
// the earned achievement, the player receives a mail from
// MailSender(MAIL_CREATURE, Sender): MailDraft(MailTemplateId) when a mail
// template is set, otherwise MailDraft(Subject, Body). A configured item is
// created (Item::CreateItem), saved, and attached. The subject/body default
// to the enUS columns; achievement_reward_locale overrides apply for non-enUS
// sessions (AchievementMgr.cpp:1547-1564).
// localeNames mirrors Common.cpp's localeNames table (indexed by
// LocaleConstant, enUS 0 .. ruRU 8): the DB *_locale tables carry the locale
// as one of these names, matched via GetLocaleByName.
var localeNames = []string{"enUS", "koKR", "frFR", "deDE", "zhCN", "zhTW", "esES", "esMX", "ruRU"}

func (s *session) sendAchievementRewardMail(achievementID uint32) {
	ctx := context.Background()
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	achievementIndex.mu.RLock()
	reward, locales := achievementIndex.rewards[achievementID], achievementIndex.rewardLocales[achievementID]
	achievementIndex.mu.RUnlock()
	sender, templateID, subject, body, itemID := reward.sender, reward.mailTemplate, reward.subject, reward.body, reward.item
	if sender == 0 {
		return
	}
	if templateID != 0 {
		// MailDraft(mailTemplateId): subject/body stored empty, rendered
		// from MailTemplate.dbc.
		subject, body = "", ""
	} else if s.locale != 0 && int(s.locale) < len(localeNames) {
		// AchievementMgr.cpp:1547-1564: for a non-enUS session, the
		// achievement_reward_locale Subject/Text override the base row;
		// ObjectMgr::GetLocaleString (ObjectMgr.h:1568) only assigns
		// non-empty localized strings.
		text := locales[localeNames[s.locale]]
		if text.subject != "" {
			subject = text.subject
		}
		if text.body != "" {
			body = text.body
		}
	}
	now := time.Now().Unix()
	nextMailID := s.server.generateMailID()
	var itemGUIDs []uint64
	// LoadRewards (AchievementMgr.cpp:2596) zeroes the item when its template
	// is unknown; the mail still goes out without it.
	if itemID != 0 {
		var nextItemGUID = int64(s.server.generateItemGUID())
		if nextItemGUID == 0 {
			return
		}
		// Item::CreateItem (Item.cpp:996) seeds proto->Duration at once on the
		// minted achievement reward item.
		rewardItemDuration, rewardItemCharges, rewardItemDurability := s.server.itemTemplateCreateSeed(ctx, itemID)
		if _, err := cdb.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, count, duration, charges, durability) VALUES (?, ?, ?, 1, ?, ?, ?)",
			nextItemGUID, itemID, s.playerGUID, rewardItemDuration, rewardItemCharges, rewardItemDurability); err == nil {
			itemGUIDs = append(itemGUIDs, uint64(nextItemGUID))
		}
	}
	// MailDraft::prepareItems (Mail.cpp:106-121): a MailDraft(mailTemplateId)
	// also rolls the template's mail_loot_template items for the receiver.
	itemGUIDs = append(itemGUIDs, s.server.rollMailTemplateItems(ctx, templateID, s.playerGUID)...)
	hasItems := 0
	if len(itemGUIDs) > 0 {
		hasItems = 1
	}
	// MailDraft::SendMailTo (Mail.cpp:187-230): MAIL_CREATURE sender that is
	// not an online GM player gets the 30-day expiry arm; checked is 0.
	_, _ = cdb.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, 3, 41, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0)`,
		nextMailID, templateID, sender, s.playerGUID, subject, body, hasItems, now+mailSendExpireDelay(false, 0), now)
	for _, ig := range itemGUIDs {
		_, _ = cdb.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", nextMailID, ig, s.playerGUID)
	}
	s.sendMailNotify(s.playerGUID)
}
