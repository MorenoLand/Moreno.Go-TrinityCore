package world

import (
	"context"
	"database/sql"
	"math/rand"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// maxMailItems mirrors MAX_MAIL_ITEMS (Mail.h:33): a mail draft carries at
// most 12 attached items.
const maxMailItems = 12

// rollMailTemplateItems mirrors MailDraft::prepareItems (Mail.cpp:95-122): for
// a template mail it rolls the mail_loot_template rows of that template and
// creates one item_instance row per rolled item (Item::CreateItem +
// SaveToDB), returning the new GUIDs for the mail_items insert. Each row
// rolls its own Chance with the count drawn uniformly from
// [MinCount, MaxCount]; rows with a Reference entry (reference_loot_template
// recursion) and QuestRequired rows (Go has no quest-loot eligibility model
// on this path) are skipped, and grouped rows (GroupId != 0) are rolled
// independently rather than as exclusive group picks — documented
// simplifications. The result caps at MAX_MAIL_ITEMS like the C++ slot loop.
func (srv *Server) rollMailTemplateItems(ctx context.Context, templateID uint32, receiverGUID uint64) []uint64 {
	if srv == nil || templateID == 0 || srv.WorldStore == nil || srv.WorldStore.DB == nil ||
		srv.CharactersStore == nil || srv.CharactersStore.DB == nil {
		return nil
	}
	rows, err := srv.WorldStore.DB.QueryContext(ctx,
		`SELECT Item, Chance, MinCount, MaxCount FROM mail_loot_template WHERE Entry = ? AND Reference = 0 AND QuestRequired = 0`,
		templateID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	cdb := srv.CharactersStore.DB
	var guids []uint64
	for rows.Next() && len(guids) < maxMailItems {
		var item uint32
		var chance float64
		var minCount, maxCount uint32
		if err := rows.Scan(&item, &chance, &minCount, &maxCount); err != nil {
			continue
		}
		if rand.Float64()*100 >= chance {
			continue
		}
		count := minCount
		if maxCount > minCount {
			count += uint32(rand.Intn(int(maxCount - minCount + 1)))
		}
		if count == 0 {
			continue
		}
		// Item::CreateItem returns null for an unknown template; the
		// achievement path zeroes the same way (AchievementMgr.cpp:2596).
		var one int
		if err := srv.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM item_template WHERE entry = ?", item).Scan(&one); err != nil {
			continue
		}
		nextItemGUID := int64(srv.generateItemGUID())
		if nextItemGUID <= 0 {
			nextItemGUID = 1
		}
		// Item::CreateItem (Item.cpp:996) seeds proto->Duration at once; the
		// mail-template roll mints fresh instances, so it seeds the same way.
		templateDuration, templateCharges, templateDurability := srv.itemTemplateCreateSeed(ctx, item)
		if _, err := cdb.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, count, duration, charges, durability) VALUES (?, ?, ?, ?, ?, ?, ?)",
			nextItemGUID, item, receiverGUID, count, templateDuration, templateCharges, templateDurability); err != nil {
			continue
		}
		guids = append(guids, uint64(nextItemGUID))
	}
	return guids
}

// Reference: SharedDefines.h:3533 (enum MailResponseType)
const (
	mailSend             uint32 = 0
	mailMoneyTaken       uint32 = 1
	mailItemTaken        uint32 = 2
	mailReturnedToSender uint32 = 3
	mailDeleted          uint32 = 4
	mailMadePermanent    uint32 = 5
)

// Reference: SharedDefines.h:3543 (enum MailResponseResult)
const (
	mailOk                       uint32 = 0
	mailErrEquipError            uint32 = 1
	mailErrCannotSendToSelf      uint32 = 2
	mailErrNotEnoughMoney        uint32 = 3
	mailErrRecipientNotFound     uint32 = 4
	mailErrNotYourTeam           uint32 = 5
	mailErrInternalError         uint32 = 6
	mailErrDisabledForTrialAcc   uint32 = 14
	mailErrRecipientCapReached   uint32 = 15
	mailErrCantSendWrappedCOD    uint32 = 16
	mailErrMailAndChatSuspended  uint32 = 17
	mailErrTooManyAttachments    uint32 = 18
	mailErrMailAttachmentInvalid uint32 = 19
	mailErrItemHasExpired        uint32 = 21

	equipErrMailBoundItem uint32 = 72
	// Reference: ItemDefines.h:107 (enum EquipError)
	equipErrArtefactsOnlyForOwnCharacters uint32 = 82
)

// Reference: ItemTemplate.h (enum ItemFlags / ItemFieldFlags)
const (
	itemFlagConjured         uint32 = 0x00000002 // ITEM_FLAG_CONJURED (ItemTemplate.h:153)
	itemFlagIsBoundToAccount uint32 = 0x08000000 // ITEM_FLAG_IS_BOUND_TO_ACCOUNT (ItemTemplate.h:179)
	itemFieldFlagSoulbound   uint32 = 0x00000001 // ITEM_FIELD_FLAG_SOULBOUND (ItemTemplate.h:119)
	itemFieldFlagWrapped     uint32 = 0x00000008 // ITEM_FIELD_FLAG_WRAPPED (ItemTemplate.h:117)
)

// Reference: Player.cpp:179 (uint32 const MAX_MONEY_AMOUNT = int32 max)
const maxMoneyAmount uint32 = 2147483647

type mailEntryRecord struct {
	ID           uint32
	MessageType  uint8
	Stationery   uint32
	Sender       uint64
	Receiver     uint64
	Subject      string
	Body         string
	Money        uint32
	COD          uint32
	Checked      uint32
	ExpireTime   int64
	DeliverTime  int64
	MailTemplate uint32
	Items        []mailItemRecord
}

type mailItemRecord struct {
	AttachID           uint32
	ItemEntry          uint32
	Count              uint32
	MaxDurability      uint32
	Durability         uint32
	Enchantments       [21]uint32
	RandomPropertyID   uint32
	RandomPropertySeed uint32
	Charges            uint32
	Unlocked           bool
}

func (s *session) sendNewMailNotification(ctx context.Context) {
	if s == nil || s.playerGUID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var unread int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail
		WHERE receiver = ? AND deliver_time <= ? AND (COALESCE(checked, 0) & 1) = 0`, s.playerGUID, time.Now().Unix()).Scan(&unread)
	if err != nil || unread == 0 {
		if err == nil {
			s.unreadMails = 0
		}
		return
	}
	s.unreadMails = uint32(unread)
	packet := protocol.NewBuffer(4)
	packet.WriteF32(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_RECEIVED_MAIL), packet.Bytes(), true)
}

// deleteInvalidMailedItems mirrors Player::_LoadMailedItem
// (Player.cpp:18603-18644): a mailed item whose template is unknown or whose
// item_instance row is missing is deleted at login instead of being listed
// as a ghost attachment.
func (s *session) deleteInvalidMailedItems(ctx context.Context) {
	if s == nil || s.playerGUID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT mi.item_guid, COALESCE(ii.itemEntry, 0) FROM mail_items AS mi LEFT JOIN item_instance AS ii ON ii.guid = mi.item_guid WHERE mi.receiver = ?`, s.playerGUID)
	if err != nil {
		return
	}
	type badMailItem struct{ guid, entry int64 }
	var bad []badMailItem
	for rows.Next() {
		var item badMailItem
		if rows.Scan(&item.guid, &item.entry) == nil && item.guid > 0 {
			bad = append(bad, item)
		}
	}
	rows.Close()
	for _, item := range bad {
		if item.entry <= 0 {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE item_guid = ?", item.guid)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
			continue
		}
		var probe int64
		if err := wdb.QueryRowContext(ctx, "SELECT 1 FROM item_template WHERE entry = ? LIMIT 1", item.entry).Scan(&probe); err != nil {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE item_guid = ?", item.guid)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
		}
	}
}

func (s *session) loadMailState(ctx context.Context) {
	if s == nil || s.playerGUID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	now := time.Now().Unix()
	var unread, next int64
	// Reference: Player::UpdateNextMailTimeAndUnreads (Player.cpp:3124-3139) —
	// neither the unread recount nor the next-delivery minimum filters on
	// expiry; expired-but-unswept mail still counts.
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN deliver_time <= ? AND (COALESCE(checked, 0) & 1) = 0 THEN 1 ELSE 0 END), 0),
		COALESCE(MIN(CASE WHEN deliver_time > ? THEN deliver_time END), 0)
		FROM mail WHERE receiver = ?`, now, now, s.playerGUID).Scan(&unread, &next)
	if err != nil {
		return
	}
	if unread > 0 {
		s.unreadMails = uint32(unread)
	} else {
		s.unreadMails = 0
	}
	if next > 0 {
		s.nextMailDelivery = next
	} else {
		s.nextMailDelivery = 0
	}
}

// loadMailTemplateID mirrors Player::_LoadMail (Player.cpp:18661-18664): a
// mail row carrying a MailTemplateId with no MailTemplate.dbc entry has the
// id zeroed at load time, so downstream template lookups see 0 instead of a
// dangling id (Go used to carry the id through and gate only at send time).
func (s *session) loadMailTemplateID(tmpl int64) uint32 {
	if tmpl == 0 || s.server == nil || s.server.Data == nil {
		return uint32(tmpl)
	}
	if _, ok, _ := s.server.Data.MailTemplate(uint32(tmpl)); !ok {
		if s.server.Logger != nil {
			s.server.Logger.Error("entities.player: mail has nonexistent MailTemplateId, zeroed at load", "mailTemplateId", tmpl)
		}
		return 0
	}
	return uint32(tmpl)
}

func (s *session) updateMailDeliveries(ctx context.Context, now int64) {
	if s == nil || !s.playerLoaded || s.nextMailDelivery == 0 || now < s.nextMailDelivery {
		return
	}
	// Reference: Player::Update (Player.cpp:1039-1046) — the undelivered-mail
	// arm fires once: SendNewMail + ++unReadMails, then m_nextMailDelivereTime
	// is zeroed ("It will be recalculate at mailbox open"); a second pending
	// delivery does not re-notify. The recount below stands in for the
	// ++unReadMails (the value is identical), and the timer is zeroed here —
	// it is re-armed by mailbox open / login (loadMailState) or by a newly
	// arriving delayed mail (notifyMailAvailable).
	s.loadMailState(ctx)
	if s.unreadMails > 0 {
		s.sendNewMailNotification(ctx)
	}
	s.nextMailDelivery = 0
}

func (s *Server) updateMailDeliveries(ctx context.Context, now int64) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		sess.updateMailDeliveries(ctx, now)
	}
}

// unitNPCFlagMailbox is UNIT_NPC_FLAG_MAILBOX (UnitDefines.h:212).
const unitNPCFlagMailbox uint32 = 0x04000000

// canOpenMailBox mirrors WorldSession::CanOpenMailBox (MailHandler.cpp:36-53).
// A mailbox GUID equal to the player's own GUID is only accepted with
// RBAC_PERM_COMMAND_MAILBOX (id 777, the .mailbox command path); a gameobject
// GUID (HighGuid 0xF110) must pass GetGameObjectIfCanInteractWith with
// GAMEOBJECT_TYPE_MAILBOX; a creature GUID (unit 0xF130, pet 0xF140, vehicle
// 0xF150 — the IsAnyTypeCreature set) must pass GetNPCIfCanInteractWith with
// UNIT_NPC_FLAG_MAILBOX; any other GUID type is refused, matching the C++
// else branch.
func (s *session) canOpenMailBox(ctx context.Context, mailboxGUID uint64) bool {
	if mailboxGUID == s.playerGUID {
		granted := false
		if s.server != nil && s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
			g, permErr := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionCommandMailbox)
			granted = permErr == nil && g
		}
		return granted
	}
	switch uint16(mailboxGUID >> 48) {
	case 0xF110:
		return s.canInteractWithGameObject(ctx, mailboxGUID, uint32(GameObjectTypeMailbox))
	case 0xF130, 0xF140, 0xF150:
		return s.canInteractWithNPC(ctx, mailboxGUID, uint64(unitNPCFlagMailbox))
	}
	return false
}

func (s *session) handleGetMailList(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return true
	}
	if len(payload) < 8 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	s.expireOldMails(ctx)
	db := s.server.CharactersStore.DB
	now := time.Now().Unix()
	// Reference: MailPackets.cpp:153-164 (MailListResult::AddMail) — TotalNumRecords
	// counts every delivered, non-deleted mail, while the Mails vector caps at 50.
	// The row query below limits to the first 50, so the total comes from a separate
	// count with the same filters; on count failure the packet is skipped (the
	// C++ side never fails this read, so a best-effort skip beats a wrong total).
	// Reference: MailHandler.cpp:539-563 — HandleGetMailList filters only on
	// deleted/undelivered; expired-but-unswept mail of the connected player is
	// still listed (ReturnOrDeleteOldMails(true) skips connected receivers,
	// ObjectMgr.cpp:6290), so there is no expire_time predicate here.
	var totalMails int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail WHERE receiver = ? AND deliver_time <= ?`, s.playerGUID, now).Scan(&totalMails); err != nil {
		return true
	}
	rows, err := db.QueryContext(ctx, `SELECT id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, expire_time, deliver_time, money, cod, checked
		FROM mail WHERE receiver = ? AND deliver_time <= ? ORDER BY id DESC LIMIT 50`, s.playerGUID, now)
	if err != nil {
		return true
	}
	// Drain the mail rows before touching mail_items: a nested query while the
	// outer cursor is open requires a second pooled connection and deadlocks
	// pools capped at one connection (see TestMailSendingAndReceiving).
	var mails []mailEntryRecord
	for rows.Next() {
		var id, msgType, stat, tmpl, sender, receiver, exp, del, money, cod, checked int64
		var subject, body string
		if err := rows.Scan(&id, &msgType, &stat, &tmpl, &sender, &receiver, &subject, &body, &exp, &del, &money, &cod, &checked); err != nil {
			continue
		}
		m := mailEntryRecord{
			ID:           uint32(id),
			MessageType:  uint8(msgType),
			Stationery:   uint32(stat),
			Sender:       uint64(sender),
			Receiver:     uint64(receiver),
			Subject:      subject,
			Body:         body,
			ExpireTime:   exp,
			DeliverTime:  del,
			Money:        uint32(money),
			COD:          uint32(cod),
			Checked:      uint32(checked),
			MailTemplate: s.loadMailTemplateID(tmpl),
		}
		mails = append(mails, m)
	}
	rows.Close()
	itemMailProperties := func(itemEntry int64) (uint32, uint32) {
		if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return 0, 0
		}
		var itemLevel, quality, inventoryType, randomSuffix, maxDurability int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ItemLevel, 0), COALESCE(Quality, 0), COALESCE(InventoryType, 0), COALESCE(RandomSuffix, 0), COALESCE(MaxDurability, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&itemLevel, &quality, &inventoryType, &randomSuffix, &maxDurability); err != nil {
			return 0, 0
		}
		maxD := uint32(maxDurability)
		if s.server.Data == nil || randomSuffix == 0 {
			return 0, maxD
		}
		points, found, err := s.server.Data.RandPropPoints(uint32(itemLevel))
		if err != nil || !found {
			return 0, maxD
		}
		index := -1
		switch inventoryType {
		case 1, 4, 5, 7, 17, 20:
			index = 0
		case 3, 6, 8, 10, 12:
			index = 1
		case 2, 9, 11, 14, 16, 23:
			index = 2
		case 13, 21, 22:
			index = 3
		case 15, 25, 26:
			index = 4
		}
		if index < 0 {
			return 0, maxD
		}
		switch quality {
		case 2:
			return points.Good[index], maxD
		case 3:
			return points.Superior[index], maxD
		case 4:
			return points.Epic[index], maxD
		}
		return 0, maxD
	}
	// Load attached items per drained mail.
	for i := range mails {
		iRows, iErr := db.QueryContext(ctx, `SELECT mi.item_guid, ii.itemEntry, COALESCE(ii.count, 1), COALESCE(ii.durability, 0), COALESCE(ii.enchantments, ''), COALESCE(ii.randomPropertyId, 0), COALESCE(ii.charges, ''), COALESCE(ii.flags, 0)
			FROM mail_items AS mi
			LEFT JOIN item_instance AS ii ON ii.guid = mi.item_guid
			WHERE mi.mail_id = ?`, mails[i].ID)
		if iErr == nil {
			for iRows.Next() {
				var iGuid, iTmpl, iCount, iDur, randomPropertyID, iFlags int64
				var enchantments, charges string
				if iRows.Scan(&iGuid, &iTmpl, &iCount, &iDur, &enchantments, &randomPropertyID, &charges, &iFlags) == nil {
					// Reference: MailPackets.cpp:37 (MailAttachedItem::Unlocked =
					// !item->IsLocked()) + Item.h:101 (IsLocked() = !HasFlag(
					// ITEM_FIELD_FLAGS, ITEM_FIELD_FLAG_UNLOCKED)) — an ordinary
					// mailed item carries no UNLOCKED flag, so the wire byte is 0,
					// not the 1 Go used to write unconditionally.
					item := mailItemRecord{AttachID: uint32(iGuid), ItemEntry: uint32(iTmpl), Count: uint32(iCount), Durability: uint32(iDur), RandomPropertyID: uint32(int32(randomPropertyID)), Unlocked: iFlags&int64(itemFieldFlagUnlocked) != 0}
					item.RandomPropertySeed, item.MaxDurability = 0, 0
					seed, maxDurability := itemMailProperties(iTmpl)
					item.MaxDurability = maxDurability
					if randomPropertyID < 0 {
						item.RandomPropertySeed = seed
					}
					for index, token := range strings.Fields(enchantments) {
						if index >= len(item.Enchantments) {
							break
						}
						if value, err := strconv.ParseInt(token, 10, 64); err == nil {
							item.Enchantments[index] = uint32(value)
						}
					}
					chargeFields := strings.Fields(charges)
					if len(chargeFields) == 5 {
						if value, err := strconv.ParseInt(chargeFields[0], 10, 32); err == nil {
							item.Charges = uint32(int32(value))
						}
					} else {
						// Reference: Item::Create (Item.cpp:289) seeds
						// ITEM_FIELD_SPELL_CHARGES from the template's
						// spellcharges_* at once, and Go's minted rows omit the
						// charges string — so a short/absent string reads the
						// template's spellcharges_1, the parseItemSpellCharges
						// convention, instead of 0.
						item.Charges = s.mailItemTemplateSpellCharge1(ctx, iTmpl)
					}
					mails[i].Items = append(mails[i].Items, item)
				}
			}
			iRows.Close()
		}
	}
	// Build SMSG_MAIL_LIST_RESULT (0x23B)
	// Reference: MailPackets.cpp:153-164 (MailListResult::AddMail) —
	// TotalNumRecords counts every delivered mail, but entries stop being
	// appended once 50 mails are in the vector or the accumulated packet
	// size reaches int16 max (32767); the _maxPacketSizeReached latch means
	// no later mail is ever appended, and Write() reports the appended
	// vector size, not the iterated count.
	const maxMailListPacketSize = 32767
	packetLen := 5 // U32 total + U8 count header already accounted
	var entries [][]byte
	for _, m := range mails {
		// Reference: MailListEntry::MailListEntry (MailPackets.cpp:163) —
		// DaysLeft is the raw (expire_time - now) / DAY with no clamp, so an
		// expired-but-unswept mail reports negative days like the C++ list.
		daysLeft := float32(m.ExpireTime-now) / 86400.0
		msgBuf := protocol.NewBuffer(128)
		msgBuf.WriteU32(m.ID)
		msgBuf.WriteU8(m.MessageType)
		if m.MessageType == 0 {
			msgBuf.WriteU64(m.Sender)
		} else {
			msgBuf.WriteU32(uint32(m.Sender))
		}
		msgBuf.WriteU32(m.COD)
		msgBuf.WriteU32(0) // PackageID
		msgBuf.WriteU32(m.Stationery)
		msgBuf.WriteU32(m.Money)
		msgBuf.WriteU32(m.Checked)
		msgBuf.WriteF32(daysLeft)
		msgBuf.WriteU32(m.MailTemplate)
		msgBuf.WriteString(m.Subject)
		msgBuf.WriteU8(0) // C++ ByteBuffer << std::string_view appends the NUL (ByteBuffer.h:212-217)
		msgBuf.WriteString(m.Body)
		msgBuf.WriteU8(0)
		msgBuf.WriteU8(uint8(len(m.Items)))
		for pos, it := range m.Items {
			msgBuf.WriteU8(uint8(pos))
			msgBuf.WriteU32(it.AttachID)
			msgBuf.WriteU32(it.ItemEntry)
			for j := 0; j < len(it.Enchantments); j += 3 {
				msgBuf.WriteU32(it.Enchantments[j])
				msgBuf.WriteU32(it.Enchantments[j+1])
				msgBuf.WriteU32(it.Enchantments[j+2])
			}
			msgBuf.WriteU32(it.RandomPropertyID)
			msgBuf.WriteU32(it.RandomPropertySeed)
			msgBuf.WriteU32(it.Count)
			msgBuf.WriteU32(it.Charges)
			msgBuf.WriteU32(it.MaxDurability)
			msgBuf.WriteU32(it.Durability)
			unlocked := uint8(0)
			if it.Unlocked {
				unlocked = 1
			}
			msgBuf.WriteU8(unlocked)
		}
		entryBytes := msgBuf.Bytes()
		entrySize := 2 + len(entryBytes) // U16 length prefix + entry, the C++ GetPacketSize() shape
		if packetLen+entrySize >= maxMailListPacketSize {
			break // the int16-max latch: no further mail is appended
		}
		packetLen += entrySize
		entries = append(entries, entryBytes)
	}
	packet := protocol.NewBuffer(512)
	packet.WriteU32(uint32(totalMails)) // TotalNumRecords: all delivered mails, not the appended vector
	packet.WriteU8(uint8(len(entries))) // Mails.size(): the appended vector, like C++ Write()
	for _, entryBytes := range entries {
		packet.WriteU16(uint16(len(entryBytes)))
		packet.Write(entryBytes)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_MAIL_LIST_RESULT), packet.Bytes(), true)
	// Reference: MailHandler.cpp:560-563 — HandleGetMailList closes with
	// UpdateNextMailTimeAndUnreads (Player.cpp:3124-3139); the loadMailState
	// twin recounts unread delivered mails and the next delivery time.
	s.loadMailState(ctx)
	s.debug("mail list sent", "account", s.accountName, "mails", len(entries))
	return true
}

// mailSendNeedItemDelay mirrors the needItemDelay term of WorldSession::HandleSendMail
// (MailHandler.cpp:264-276): the sent mail takes CONFIG_MAIL_DELIVERY_DELAY when it
// carries attachments and the receiver's character sits on a different account than
// the sender (needItemDelay = GetAccountId() != receiverAccountId, where
// receiverAccountId is the character-cache AccountId — the receiver's session account
// when online). The online-quirk of SendReturnToSender does not apply here: the cache
// is read unconditionally, so the comparison is the plain account inequality.
func mailSendNeedItemDelay(hasItems bool, senderAccount, receiverAccount uint32) bool {
	return hasItems && senderAccount != receiverAccount
}

// mailSenderStationery mirrors MailSender(Player*) (Mail.cpp:72): the sender's GM
// status decides the stationery written to the DB — MAIL_STATIONERY_GM (61, Mail.h:59)
// for game masters, MAIL_STATIONERY_DEFAULT (41, Mail.h:58) otherwise. The client-
// supplied stationery ID is never stored by the C++ handler (MailHandler.cpp:264-276
// never reads mailInfo.StationeryID except for logging).
func mailSenderStationery(isGameMaster bool) uint32 {
	if isGameMaster {
		return 61
	}
	return 41
}

// mailSendExpireDelay mirrors the default expiry branch of MailDraft::SendMailTo
// (Mail.cpp:211-215): COD mail expires 3 days out; non-COD mail expires 90 days out
// when the sender is a game master, 30 days otherwise. pSender is always the online
// sender here, so the C++ null check can never trip.
func mailSendExpireDelay(isGameMaster bool, cod uint32) int64 {
	if cod > 0 {
		return 3 * 86400
	}
	if isGameMaster {
		return 90 * 86400
	}
	return 30 * 86400
}

// mailSenderCharacterExists is the offline half of the take-item COD "check player
// existence" gate (MailHandler.cpp:474-477: else-if arm reading
// sCharacterCache->GetCharacterAccountIdByGuid). The online half is a
// findSessionByGUID lookup at the call site; a deleted character fails both, so the
// COD payment mail is never drafted for one while the COD charge still applies.
func (s *session) mailSenderCharacterExists(ctx context.Context, senderGUID uint64) bool {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return false
	}
	var one int
	return cdb.QueryRowContext(ctx, "SELECT 1 FROM characters WHERE guid = ? LIMIT 1", senderGUID).Scan(&one) == nil
}

// validMailPacketString mirrors the WorldPackets::String<N,
// Strings::NoHyperlinks> validators (PacketUtilities.h:55-106): at most N
// bytes, valid UTF-8, and no '|' (NoHyperlinks throws IllegalHyperlinkException
// when the value contains one). Violations throw InvalidStringValueException
// (a ByteBufferException), so the packet is dropped, never closed.
func validMailPacketString(value string, maxBytes int) bool {
	return len(value) <= maxBytes && utf8.ValidString(value) && !strings.Contains(value, "|")
}

// twoSideMailInteraction mirrors the RBAC_PERM_TWO_SIDE_INTERACTION_MAIL
// (id 27) arm of WorldSession::HandleSendMail (MailHandler.cpp:148-152):
// the sender's session permission alone lifts the cross-faction refusal —
// there is no AllowTwoSide config leg on this path, unlike the guild,
// calendar, and channel gates. A failed lookup reads as unprivileged, the
// twoSideChannelInteraction convention.
func (s *session) twoSideMailInteraction(ctx context.Context) bool {
	if s.server == nil || s.server.AuthStore == nil || s.server.AuthStore.DB == nil || !s.authed || s.accountID == 0 {
		return false
	}
	granted, err := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionTwoSideInteractionMail)
	return err == nil && granted
}

func (s *session) handleSendMail(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 20 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	// Reference: WorldSession::Update (WorldSession.cpp:427-432) — a truncated
	// packet throws ByteBufferException and is skipped with the connection
	// kept; Go drops the packet the same way (return true), never closes it.
	targetName, err := reader.ReadCString()
	if err != nil {
		return true
	}
	// Reference: MailHandler.cpp:59-60 — an empty target is a silent no-op
	// (the C++ arm returns without a mail result; Go keeps the connection).
	if targetName == "" {
		return true
	}
	subject, err := reader.ReadCString()
	if err != nil {
		return true
	}
	// Reference: MailPackets.h:132-133 — Subject is String<255,
	// Strings::NoHyperlinks>, Body is String<7999, Strings::NoHyperlinks>;
	// the ByteSize + Utf8 + NoHyperlinks validators (PacketUtilities.h:55-106)
	// throw InvalidStringValueException (a ByteBufferException), so the
	// dispatcher (WorldSession.cpp:427-432) drops the packet with the
	// connection open; Go drops it the same way.
	if !validMailPacketString(subject, 255) {
		return true
	}
	body, err := reader.ReadCString()
	if err != nil {
		return true
	}
	if !validMailPacketString(body, 7999) {
		return true
	}
	stationery, err := reader.ReadU32()
	if err != nil {
		stationery = 41
	}
	_, _ = reader.ReadU32() // packageID
	attachCount, err := reader.ReadU8()
	if err != nil {
		attachCount = 0
	}
	// Reference: the C++ packet read uses Array<MailAttachment, MAX_MAIL_ITEMS>
	// (MailPackets.h:134), so a count above 12 throws
	// PacketArrayMaxCapacityException and WorldSession::Update
	// (WorldSession.cpp:420-424) logs and skips the packet — the handler never
	// runs and no mail result is sent. Go drops it the same way.
	if attachCount > 12 {
		return true
	}
	type itemAttachment struct {
		Slot     uint8
		ItemGUID uint64
	}
	attachments := make([]itemAttachment, 0, attachCount)
	readErr := false
	for i := uint8(0); i < attachCount; i++ {
		slot, err := reader.ReadU8()
		if err != nil {
			readErr = true
			break
		}
		itemGUID, err := reader.ReadU64()
		if err != nil {
			readErr = true
			break
		}
		attachments = append(attachments, itemAttachment{Slot: slot, ItemGUID: itemGUID})
	}
	// Reference: MailPackets.h:129-130 — SendMoney and Cod are int32 on the
	// wire; a negative value is a cheat attempt, not a large payment.
	sendMoney, err := reader.ReadI32()
	if err != nil {
		readErr = true
	}
	codValue, err := reader.ReadI32()
	if err != nil {
		readErr = true
	}
	// Reference: MailPackets.cpp:189-190 — SendMail::Read skips a trailing
	// u64 + u8 after Cod; any short read throws ByteBufferException and the
	// handler never runs (WorldSession.cpp:427-432), so Go drops the packet
	// on any read error or fewer than 9 trailing bytes instead of mailing
	// with zeroed money/cod.
	if readErr || reader.Remaining() < 9 {
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	// Reference: MailHandler.cpp:62-67 — the sender must meet
	// CONFIG_MAIL_LEVEL_REQ ("LevelReq.Mail", default 1, World.cpp:684);
	// the LANG_MAIL_SENDER_REQ (6611) notification fires and the send is
	// refused silently (no mail result).
	mailLevelReq := uint32(1)
	if s.server != nil {
		mailLevelReq = s.server.Config.MailLevelReq
	}
	if uint32(s.player.Level) < mailLevelReq {
		s.sendNotification("You must be level " + strconv.FormatUint(uint64(mailLevelReq), 10) + " to send mail.")
		return true
	}
	// Find receiver
	var receiverGUID int64
	err = cdb.QueryRowContext(ctx, "SELECT guid FROM characters WHERE UPPER(name) = UPPER(?) LIMIT 1", targetName).Scan(&receiverGUID)
	if err != nil || receiverGUID == 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrRecipientNotFound, 0, 0, 0), true)
		return true
	}
	// Reference: MailHandler.cpp:88-102 — negative money/COD answers
	// MAIL_ERR_INTERNAL_ERROR (C++ also logs a cheat warning; Go has no
	// cheat-log path — documented delta).
	if sendMoney < 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrInternalError, 0, 0, 0), true)
		return true
	}
	if codValue < 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrInternalError, 0, 0, 0), true)
		return true
	}
	money, cod := uint32(sendMoney), uint32(codValue)
	if uint64(receiverGUID) == s.playerGUID {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrCannotSendToSelf, 0, 0, 0), true)
		return true
	}
	// Reference: MailHandler.cpp:118-136 — the postage/overflow/funds checks
	// run synchronously, before the receiver mail-count continuation. The
	// client-hardcoded 30-copper postage multiplies per attachment.
	postageFee := uint32(30)
	if len(attachments) > 0 {
		postageFee = uint32(30 * len(attachments))
	}
	totalRequired := postageFee + money
	// Reference: MailHandler.cpp:120-125 — the cost+money overflow arm
	// answers MAIL_ERR_NOT_ENOUGH_MONEY.
	if totalRequired < money {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrNotEnoughMoney, 0, 0, 0), true)
		return true
	}
	isGameMaster := s.player.ExtraFlags&playerExtraGMOn != 0
	// Reference: MailHandler.cpp:132-136 — game masters bypass the
	// HasEnoughMoney check (Player::IsGameMaster, Player.h:959).
	if !isGameMaster && s.player.Money < totalRequired {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrNotEnoughMoney, 0, 0, 0), true)
		return true
	}
	var receiverRace, receiverAccount, receiverLevel int64
	_ = cdb.QueryRowContext(ctx, "SELECT race, account, level FROM characters WHERE guid = ?", receiverGUID).Scan(&receiverRace, &receiverAccount, &receiverLevel)
	// Reference: MailHandler.cpp:127-132 — the receiver mail-count gate runs
	// FIRST in the async continuation ("do not allow to have more than 100
	// mails in mailbox"; the C++ arm is mailsCount > 100), before the
	// attachment probe.
	var mailCount int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail WHERE receiver = ?", receiverGUID).Scan(&mailCount)
	if mailCount > 100 {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrRecipientCapReached, 0, 0, 0), true)
		return true
	}
	// Reference: MailHandler.cpp:134-158 — the account-bound probe
	// (HasFlag(ITEM_FLAG_IS_BOUND_TO_ACCOUNT)) runs next, before the faction
	// check, so cross-faction mail carrying only account-bound items is
	// allowed. Items missing from the sender's own inventory
	// (Player::GetItemByGuid) are skipped in the probe and rejected in the
	// validation loop below.
	type attachmentInfo struct {
		entry         uint32
		flags         uint32
		duration      uint32
		templateFlags uint32
		found         bool
	}
	accountBound := len(attachments) > 0
	attInfos := make([]attachmentInfo, len(attachments))
	for i, att := range attachments {
		if att.ItemGUID == 0 {
			continue
		}
		var entry, flags, duration int64
		if err := cdb.QueryRowContext(ctx, "SELECT itemEntry, flags, duration FROM item_instance WHERE guid = ? AND owner_guid = ?", att.ItemGUID, s.playerGUID).Scan(&entry, &flags, &duration); err != nil || entry <= 0 {
			continue
		}
		var templateFlags int64
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT flags FROM item_template WHERE entry = ?", entry).Scan(&templateFlags)
		}
		if templateFlags&int64(itemFlagIsBoundToAccount) == 0 {
			accountBound = false
		}
		attInfos[i] = attachmentInfo{entry: uint32(entry), flags: uint32(flags), duration: uint32(duration), templateFlags: uint32(templateFlags), found: true}
	}
	// Reference: MailHandler.cpp:148-152 — cross-faction mail is refused with
	// MAIL_ERR_NOT_YOUR_TEAM unless every attachment is account-bound or the
	// sender holds RBAC_PERM_TWO_SIDE_INTERACTION_MAIL (id 27).
	if !accountBound && s.player.Race != 0 && receiverRace != 0 && teamForRace(s.player.Race) != teamForRace(uint8(receiverRace)) && !s.twoSideMailInteraction(ctx) {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrNotYourTeam, 0, 0, 0), true)
		return true
	}
	// Reference: MailHandler.cpp:154-158 — the receiver must meet
	// CONFIG_MAIL_LEVEL_REQ too; LANG_MAIL_RECEIVER_REQ (6612) fires and the
	// send is refused silently.
	if uint32(receiverLevel) < mailLevelReq {
		s.sendNotification("Recipient must be level " + strconv.FormatUint(uint64(mailLevelReq), 10) + " to receive mail.")
		return true
	}
	if len(attachments) == 0 {
		// Reference: MailHandler.cpp:266-268 — don't ask for COD if there
		// are no items.
		cod = 0
	}
	// Reference: MailHandler.cpp:196-235 — the attachment validation loop in
	// C++ order: empty GUID, inventory miss, CanBeTraded, account-wide
	// soulbound account check, conjured/duration, wrapped-COD, non-empty bag.
	for i, att := range attachments {
		if att.ItemGUID == 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrMailAttachmentInvalid, 0, 0, 0), true)
			return true
		}
		info := attInfos[i]
		if !info.found {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrMailAttachmentInvalid, 0, 0, 0), true)
			return true
		}
		// Reference: Item::CanBeTraded(true) (Item.cpp:720-743) — the C++
		// mail path runs CanBeTraded before the explicit IsNotEmptyBag check,
		// so a non-empty bag answers MAIL_ERR_EQUIP_ERROR with
		// EQUIP_ERR_MAIL_BOUND_ITEM, never EQUIP_ERR_CAN_ONLY_DO_WITH_EMPTY_BAGS
		// (the C++ IsNotEmptyBag arm at MailHandler.cpp:233-235 is unreachable
		// in this path). Modeled arms: the soulbound term
		// ((!mail || !IsBoundAccountWide()) && IsSoulBound()) and the bag term
		// (IsBag() in an equipped bag slot or with contents). CanBeTraded's
		// other legs — loot-generated items, CanUnequipItem, the item
		// currently being looted, and enchant-bound items — have no Go item
		// models, so they are documented no-bridge arms.
		if info.flags&itemFieldFlagSoulbound != 0 && info.templateFlags&itemFlagIsBoundToAccount == 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrEquipError, equipErrMailBoundItem, 0, 0), true)
			return true
		}
		if s.mailAttachmentBagBlocked(ctx, att.ItemGUID) {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrEquipError, equipErrMailBoundItem, 0, 0), true)
			return true
		}
		// Reference: MailHandler.cpp:215-219 — an account-wide soulbound
		// item may only go to the sender's own account.
		if info.flags&itemFieldFlagSoulbound != 0 && info.templateFlags&itemFlagIsBoundToAccount != 0 && s.accountID != uint32(receiverAccount) {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrEquipError, equipErrArtefactsOnlyForOwnCharacters, 0, 0), true)
			return true
		}
		// Reference: MailHandler.cpp:221-225 — conjured items and items
		// with a duration cannot be mailed.
		if info.templateFlags&itemFlagConjured != 0 || info.duration != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrEquipError, equipErrMailBoundItem, 0, 0), true)
			return true
		}
		// Reference: MailHandler.cpp:227-231 — a wrapped item cannot be
		// sent Cash On Delivery.
		if cod > 0 && info.flags&itemFieldFlagWrapped != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailErrCantSendWrappedCOD, 0, 0, 0), true)
			return true
		}
		// The explicit IsNotEmptyBag arm (MailHandler.cpp:233-235,
		// EQUIP_ERR_CAN_ONLY_DO_WITH_EMPTY_BAGS) is unreachable: the
		// CanBeTraded bag arm above answers EQUIP_ERR_MAIL_BOUND_ITEM first
		// for every bag that arm would reject.
	}
	// Reference: MailHandler.cpp:243-244 — Player::SendMailResult(0,
	// MAIL_SEND, MAIL_OK) fires first, then ModifyMoney(-reqmoney), then
	// UpdateAchievementCriteria(GOLD_SPENT_FOR_MAIL, cost). Reference:
	// Player::ModifyMoney (Player.cpp:22821-229): a negative amount zeroes
	// the balance when funds fall short — SetMoney(GetMoney() > uint32(-amount)
	// ? GetMoney() + amount : 0). The GM bypass arm above lets a GM reach
	// this point short on money, and C++ zeroes them rather than keeping the
	// balance.
	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(0, mailSend, mailOk, 0, 0, 0), true)
	s.modifyPlayerMoney(ctx, -int32(totalRequired))
	_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
	// Reference: Player::ModifyMoney -> SetMoney -> MoneyChanged
	// (Player.cpp:22847-22850, 16859-16886) — spending money can complete
	// money-required quests.
	s.questMoneyChanged(ctx)
	// The GM-trade log arms (MailHandler.cpp:246-260: RBAC_PERM_LOG_GM_TRADE
	// outCommand lines for mailed items/money) have no Go RBAC wiring — no
	// GM-log sink exists in the tree.
	// Reference: AchievementMgr::UpdateAchievementCriteria
	// (AchievementMgr.cpp:759-765) — game masters earn no achievement
	// credit; the GM gate lives inside the C++ criteria update.
	if !isGameMaster {
		s.updateAchievementCriteria(criteriaTypeGoldSpentForMail, 0, postageFee)
	}
	now := time.Now().Unix()
	// TrinityCore HandleSendMail (MailHandler.cpp:264-276) takes deliver_delay =
	// CONFIG_MAIL_DELIVERY_DELAY when the mail carries attachments to a character on
	// another account; MailDraft::SendMailTo (Mail.cpp:197) then sets
	// deliver_time = now + deliver_delay. Item-less and same-account mails deliver
	// immediately.
	deliverTime := now
	if s.server != nil && mailSendNeedItemDelay(len(attachments) > 0, s.accountID, uint32(receiverAccount)) {
		deliverTime = now + int64(s.server.Config.MailDeliveryDelay)
	}
	// TrinityCore MailSender(Player*) (Mail.cpp:72): a game-master sender stamps
	// MAIL_STATIONERY_GM instead of the client-supplied stationery, and
	// MailDraft::SendMailTo (Mail.cpp:214) gives GM-sent mail a 90-day expire
	// delay instead of 30 days. Player::IsGameMaster() (Player.h:959) is exactly
	// the PLAYER_EXTRA_GM_ON extra flag (isGameMaster was resolved with the
	// money gates above).
	stationery = mailSenderStationery(isGameMaster)
	// MailDraft::SendMailTo (Mail.cpp:203) anchors expire_time on deliver_time, not
	// on now (MAIL_NORMAL send path).
	expire := deliverTime + mailSendExpireDelay(isGameMaster, cod)
	hasItems := 0
	if len(attachments) > 0 {
		hasItems = 1
	}
	nextMailID := s.server.generateMailID()
	// TrinityCore MailDraft::SendMailTo stores checked as MAIL_CHECK_MASK_HAS_BODY (0x10)
	// when a body text is present and MAIL_CHECK_MASK_COPIED (0x04) otherwise.
	checked := uint32(0x04)
	if body != "" {
		checked = 0x10
	}
	_, err = cdb.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, 0, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nextMailID, stationery, s.playerGUID, receiverGUID, subject, body, hasItems, expire, deliverTime, money, cod, checked)
	if err != nil {
		return true
	}
	for _, att := range attachments {
		var itemEntry, itemCount int64
		_ = cdb.QueryRowContext(ctx, "SELECT itemEntry, count FROM item_instance WHERE guid = ?", att.ItemGUID).Scan(&itemEntry, &itemCount)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, att.ItemGUID)
		if itemEntry > 0 && itemCount > 0 {
			s.adjustQuestItemCount(ctx, uint32(itemEntry), uint32(itemCount), false)
		}
		s.despawnItem(att.ItemGUID)
		// Reference: MailHandler.cpp:254 — item->SetNotRefundable(GetPlayer())
		// clears the ITEM_FIELD_FLAG_REFUNDABLE (0x1000) flag on the mailed
		// item (Item.cpp:1113-1118) and deletes its item_refund_instance row
		// (DeleteRefundDataFromDB).
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), att.ItemGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ?", att.ItemGUID)
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", receiverGUID, att.ItemGUID)
		_, _ = cdb.ExecContext(ctx, "UPDATE character_gifts SET guid = ? WHERE item_guid = ?", receiverGUID, att.ItemGUID)
		_, _ = cdb.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", nextMailID, att.ItemGUID, receiverGUID)
	}
	// Reference: MailHandler.cpp:243 — the MAIL_OK answer carries mail id 0.
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerMoneyUpdate()
	s.sendPlayerUpdate()
	// Reference: Player::AddNewMailDeliverTime (Player.cpp:3141-3146) —
	// SMSG_RECEIVED_MAIL fires only when deliver_time <= now; a future
	// (cross-account, delayed) mail only advances m_nextMailDelivereTime.
	if deliverTime <= now {
		s.sendMailNotify(uint64(receiverGUID))
	}
	s.debug("mail sent successfully", "from", s.accountName, "to", targetName, "mail_id", nextMailID)
	return true
}

func (s *session) handleMailTakeMoney(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	var money, deliverTime int64
	err = cdb.QueryRowContext(ctx, "SELECT money, deliver_time FROM mail WHERE id = ? AND receiver = ? LIMIT 1", mailID, s.playerGUID).Scan(&money, &deliverTime)
	if err != nil || deliverTime > time.Now().Unix() {
		// C++ answers (MAIL_MONEY_TAKEN, MAIL_ERR_INTERNAL_ERROR) for missing or
		// deleted mail and for mail not yet delivered (MailHandler.cpp:513-517);
		// GetMail is player-scoped, already mirrored by the receiver = ? filter.
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMoneyTaken, mailErrInternalError, 0, 0, 0), true)
		return true
	}
	// Player::ModifyMoney refuses a gain that would exceed MAX_MONEY_AMOUNT
	// (Player.cpp:22821-22841; MAX_MONEY_AMOUNT = INT32_MAX, Player.cpp:179);
	// HandleMailTakeMoney then answers (MAIL_MONEY_TAKEN, MAIL_ERR_EQUIP_ERROR,
	// EQUIP_ERR_TOO_MUCH_GOLD) (MailHandler.cpp:519-523).
	// The money-change hook runs first (ModifyMoney fires before applying);
	// a rewrite to zero or below pays nothing while the mail money is
	// still collected.
	paid := int32(0)
	if money > 0 {
		paid = s.fireMoneyChangeHook(ctx, int32(money))
		if paid < 0 {
			paid = 0
		}
	}
	if paid > 0 && s.player.Money >= maxMoneyAmount-uint32(paid) {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMoneyTaken, mailErrEquipError, uint32(equipErrTooMuchGold), 0, 0), true)
		return true
	}
	// Player::ModifyMoney(0) is a no-op that returns true, so a mail carrying
	// no money still answers MAIL_OK (Player.cpp:22823; MailHandler.cpp:524-527).
	if money > 0 {
		newMoney := s.player.Money + uint32(paid)
		// HandleMailTakeMoney (MailHandler.cpp:524-535) persists the gold
		// and the mail in one CharacterDatabase transaction ("save money
		// and mail to prevent cheating"); two separate statements could
		// duplicate or lose the gold on a crash between them. The body is
		// pure absolute-value writes, replay-safe on deadlock retry.
		if err := s.server.CharactersStore.RunTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(txCtx, "UPDATE characters SET money = ? WHERE guid = ?", newMoney, s.playerGUID); err != nil {
				return err
			}
			_, err := tx.ExecContext(txCtx, "UPDATE mail SET money = 0 WHERE id = ?", mailID)
			return err
		}); err != nil {
			s.debug("mail money collect tx failed", "account", s.accountName, "mail_id", mailID, "err", err)
			return true
		}
		s.player.Money = newMoney
		s.questMoneyChanged(ctx)
		// Reference: Player::SetMoney (Player.cpp:22847-22856) fires
		// ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_GOLD_VALUE_OWNED on every
		// money gain; the loot gold path (loot.go addLootMoney) fires
		// the same criteria on mail take-money as well.
		// The criteria takes the new balance as a max-raise (PROGRESS_HIGHEST,
		// AchievementMgr.cpp:1042-1043), not an accumulate.
		s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, s.player.Money)
		s.sendPlayerMoneyUpdate()
		s.sendPlayerUpdate()
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMoneyTaken, mailOk, 0, 0, 0), true)
	s.debug("mail money collected", "account", s.accountName, "mail_id", mailID, "money", money)
	return true
}

func (s *session) handleMailTakeItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 16 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	attachID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	var itemEntry, itemCount, senderGUID, cod, deliverTime int64
	var subject string
	err = cdb.QueryRowContext(ctx, `SELECT m.sender, m.subject, m.cod, m.deliver_time, ii.itemEntry, COALESCE(ii.count, 1)
		FROM mail_items AS i
		JOIN mail AS m ON m.id = i.mail_id
		JOIN item_instance AS ii ON ii.guid = i.item_guid
		WHERE i.mail_id = ? AND i.item_guid = ? AND m.receiver = ? LIMIT 1`, mailID, attachID, s.playerGUID).Scan(&senderGUID, &subject, &cod, &deliverTime, &itemEntry, &itemCount)
	if err != nil || itemEntry == 0 || deliverTime > time.Now().Unix() {
		// C++ answers (MAIL_ITEM_TAKEN, MAIL_ERR_INTERNAL_ERROR) for missing mail,
		// mail not owned by the player, undelivered mail, and the attachId cheat
		// check ("verify that the mail has the item to avoid cheaters taking COD
		// items without paying", MailHandler.cpp:415-428).
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailItemTaken, mailErrInternalError, 0, 0, 0), true)
		return true
	}
	// Check COD (Cash On Delivery) payment
	if cod > 0 {
		if s.player.Money < uint32(cod) {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailItemTaken, mailErrNotEnoughMoney, 0, 0, 0), true)
			return true
		}
	}
	// Reference: MailHandler.cpp:440-441 — the CanStoreItem guard answers the
	// CanTakeMoreSimilarItems max-count term (EQUIP_ERR_CANT_CARRY_MORE_OF_THIS)
	// before the inventory-space term (EQUIP_ERR_INVENTORY_FULL).
	templateFound, maxCount := s.mailItemTemplateMaxCount(ctx, uint32(itemEntry))
	ownedCount := s.mailOwnedItemCount(ctx, uint32(itemEntry))
	// Reference: Player::CanStoreItem (Player.cpp:10470+) merges into an
	// existing partial stack before demanding a free slot; Go tries the
	// same order so a full inventory with a fitting partial stack stores.
	_, _, _, mergeItemGUID, mergeCount, mergeMax, mergeOK := s.findStackableInventorySlot(ctx, s.playerGUID, uint32(itemEntry))
	mergeFits := mergeOK && uint64(mergeCount)+uint64(itemCount) <= uint64(mergeMax)
	freeBagKey, freeClientBag, freeSlot, ok := s.findFreeInventorySlot(ctx, s.playerGUID)
	if equipErr := mailStoreEquipError(templateFound, maxCount, ownedCount, uint32(itemCount), mergeFits || ok); equipErr != equipErrOk {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailItemTaken, mailErrEquipError, uint32(equipErr), 0, 0), true)
		return true
	}

	// HandleMailTakeItem (MailHandler.cpp:440-497) runs the whole take in one
	// CharacterDatabase transaction: the mail-item removal, the COD charge,
	// the COD-payment draft, and the inventory+gold save. Go folds the same
	// writes into one RunTransaction; the body is pure absolute-value writes
	// (the COD-payment mail ID is a counter, burning one on a deadlock
	// replay without duplicating), so it is replay-safe.
	newMoney := s.player.Money
	codPayment := cod > 0
	if codPayment {
		newMoney, _ = applyMoneyDelta(s.player.Money, s.fireMoneyChangeHook(ctx, -int32(cod)))
	}
	// C++ drafts the COD payment mail only when the original sender still exists
	// (online session, or a characters-table row — the "check player existence"
	// gate on receiver || sender_accId, MailHandler.cpp:478-483); the COD
	// charge and the COD zeroing below fire unconditionally. The
	// RBAC_PERM_LOG_GM_TRADE log branch has no Go model (no GM-log sink —
	// standing unrepresentable ruling).
	senderExists := codPayment && (s.server.findSessionByGUID(uint64(senderGUID)) != nil || s.mailSenderCharacterExists(ctx, uint64(senderGUID)))
	// C++ MailDraft::SendMailTo (Mail.cpp:211-215): the COD-payment draft
	// carries no COD, so expiry is 90 days when the taker is a game
	// master, 30 days otherwise.
	codDeliverAt := time.Now().Unix()
	codExpireAt := codDeliverAt + mailSendExpireDelay(s.player.ExtraFlags&playerExtraGMOn != 0, 0)
	if err := s.server.CharactersStore.RunTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		if codPayment {
			if _, err := tx.ExecContext(txCtx, "UPDATE characters SET money = ? WHERE guid = ?", newMoney, s.playerGUID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(txCtx, "UPDATE mail SET cod = 0 WHERE id = ?", mailID); err != nil {
				return err
			}
			if senderExists {
				nextMailID := s.server.generateMailID()
				if _, err := tx.ExecContext(txCtx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
					VALUES (?, 0, 41, 0, ?, ?, ?, '', 0, ?, ?, ?, 0, 0x08)`,
					nextMailID, s.playerGUID, senderGUID, subject, codExpireAt, codDeliverAt, cod); err != nil {
					return err
				}
			}
		}
		if mergeFits {
			// Reference: Player::StoreItem (Player.cpp:12169+) — a merged item is
			// destroyed and its count folds into the existing stack row.
			if _, err := tx.ExecContext(txCtx, "UPDATE item_instance SET count = ? WHERE guid = ?", mergeCount+uint32(itemCount), mergeItemGUID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(txCtx, "DELETE FROM item_instance WHERE guid = ?", attachID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(txCtx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, freeBagKey, freeSlot, attachID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(txCtx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", s.playerGUID, attachID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(txCtx, "UPDATE character_gifts SET guid = ? WHERE item_guid = ?", s.playerGUID, attachID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(txCtx, "DELETE FROM mail_items WHERE mail_id = ? AND item_guid = ?", mailID, attachID); err != nil {
			return err
		}
		// Check if any items left
		var remainingCount int64
		if err := tx.QueryRowContext(txCtx, "SELECT COUNT(*) FROM mail_items WHERE mail_id = ?", mailID).Scan(&remainingCount); err != nil {
			return err
		}
		if remainingCount == 0 {
			if _, err := tx.ExecContext(txCtx, "UPDATE mail SET has_items = 0 WHERE id = ?", mailID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.debug("mail item collect tx failed", "account", s.accountName, "mail_id", mailID, "err", err)
		return true
	}
	if codPayment {
		s.player.Money = newMoney
		// Reference: Player::ModifyMoney(-COD) -> SetMoney -> MoneyChanged
		// (Player.cpp:16859-16887) rescans required-money quests on every
		// money change; the COD charge dropped the balance without the
		// scan, so a complete required-money quest never flipped back
		// to incomplete when the payment broke its threshold.
		s.questMoneyChanged(ctx)
		if senderExists {
			s.sendMailNotify(uint64(senderGUID))
		}
		s.sendPlayerMoneyUpdate()
	}
	s.adjustQuestItemCount(ctx, uint32(itemEntry), uint32(itemCount), true)
	// Reference: Player::MoveItemToInventory (Player.cpp:12624) credits
	// ACHIEVEMENT_CRITERIA_TYPE_RECEIVE_EPIC_ITEM on every inventory store;
	// the GM gate lives inside UpdateAchievementCriteria
	// (AchievementMgr.cpp:759-765).
	if s.player.ExtraFlags&playerExtraGMOn == 0 {
		s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, uint32(itemEntry), uint32(itemCount))
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailItemTaken, mailOk, 0, attachID, uint32(itemCount)), true)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	s.debug("mail item collected", "account", s.accountName, "mail_id", mailID, "item", itemEntry, "slot", freeSlot, "bag", freeClientBag)
	return true
}

func (s *session) handleMailDelete(ctx context.Context, payload []byte) bool {
	// Reference: MailPackets.cpp:231-236 — MailDelete::Read reads Mailbox + MailID +
	// DeleteReason (int32) = 16 bytes; 12-15B payloads throw and drop like C++.
	if !s.playerLoaded || s.player == nil || len(payload) < 16 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb != nil {
		// Reference: MailHandler.cpp:329-349 — delete shouldn't show up for
		// COD mails; refuse with MAIL_ERR_INTERNAL_ERROR instead of deleting.
		var cod int64
		mailErr := cdb.QueryRowContext(ctx, "SELECT COALESCE(cod, 0) FROM mail WHERE id = ? AND receiver = ? LIMIT 1", mailID, s.playerGUID).Scan(&cod)
		if mailErr == nil && cod > 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailDeleted, mailErrInternalError, 0, 0, 0), true)
			return true
		}
		if mailErr != nil {
			// Reference: MailHandler.cpp:329-349 — GetMail is
			// player-scoped, so a foreign or missing mail id answers
			// MAIL_OK with nothing deleted. The unscoped deletes below
			// used to wipe that mail's attached items and mail_items
			// rows even though its mail row survived.
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailDeleted, mailOk, 0, 0, 0), true)
			return true
		}
		// Reference: Player::_SaveMail MAIL_STATE_DELETED arm (Player.cpp:20090+):
		// deleting a mail destroys the item instances still attached to it
		// (CHAR_DEL_ITEM_INSTANCE per remaining item), then the mail and
		// mail_items rows.
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", mailID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM mail WHERE id = ? AND receiver = ?", mailID, s.playerGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", mailID)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailDeleted, mailOk, 0, 0, 0), true)
	s.debug("mail deleted", "account", s.accountName, "mail_id", mailID)
	return true
}

func (s *session) handleMailMarkAsRead(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	reader := protocol.NewReader(payload)
	mailboxGUID, _ := reader.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		res, _ := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE mail SET checked = (checked | 1) WHERE id = ? AND receiver = ?", mailID, s.playerGUID)
		// Reference: MailHandler.cpp:316-321 — the mail is player-scoped
		// (GetMail); a found, non-deleted row decrements unReadMails (guarded
		// at >0) unconditionally, even when the read bit was already set, so
		// Go mirrors the decrement on any matched row rather than on a
		// checked-state change.
		if affected, rowsErr := res.RowsAffected(); rowsErr == nil && affected > 0 && s.unreadMails > 0 {
			s.unreadMails--
		}
	}
	return true
}

func (s *session) handleQueryNextMailTime(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// TrinityCore HandleQueryNextMailTime: unread and already delivered mails
	// (checked & MAIL_CHECK_MASK_READ) == 0 are listed once per sender (max 3
	// entries); NextMailTime is 0.0f whenever unReadMails > 0, and -DAY
	// (no mail icon) only when the unread counter itself is zero.
	type nextMailEntry struct {
		Sender      uint64
		AltSender   uint32
		MessageType uint8
		Stationery  uint32
		TimeLeft    float32
	}
	var entries []nextMailEntry
	// Reference: MailHandler.cpp:625 — NextMailTime is gated on unReadMails > 0,
	// not on the row scan: a deleted-but-not-recalculated mail leaves the
	// counter stale and C++ answers 0 with an empty Next list, so Go mirrors
	// the counter gate rather than deriving the answer from the rows.
	if s.unreadMails > 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT messageType, stationery, sender, deliver_time
			FROM mail WHERE receiver = ? AND (checked & 1) = 0 AND deliver_time <= ? ORDER BY id DESC`, s.playerGUID, time.Now().Unix())
		if err == nil {
			seenSenders := make(map[uint64]struct{})
			for rows.Next() {
				var msgType, stationery, sender int64
				var deliverTime int64
				if err := rows.Scan(&msgType, &stationery, &sender, &deliverTime); err != nil {
					continue
				}
				senderGUID := uint64(sender)
				if _, dup := seenSenders[senderGUID]; dup {
					continue
				}
				seenSenders[senderGUID] = struct{}{}
				altSender := uint32(0)
				if msgType != 0 {
					altSender = uint32(sender)
				}
				entries = append(entries, nextMailEntry{
					Sender:      senderGUID,
					AltSender:   altSender,
					MessageType: uint8(msgType),
					Stationery:  uint32(stationery),
					TimeLeft:    float32(deliverTime - time.Now().Unix()),
				})
				if len(seenSenders) > 2 {
					break
				}
			}
			rows.Close()
		}
	}
	buf := protocol.NewBuffer(32)
	// Reference: MailHandler.cpp:623-624 — NextMailTime is gated on
	// unReadMails > 0, so it is 0.0f even when the Next list is empty;
	// -DAY is sent only when the counter itself is zero.
	if s.unreadMails > 0 {
		buf.WriteF32(0) // NextMailTime: mail is ready now
	} else {
		buf.WriteF32(-86400) // -DAY: no unread mail, hides the notification
	}
	buf.WriteU32(uint32(len(entries)))
	for _, entry := range entries {
		if entry.MessageType == 0 { // MAIL_NORMAL sends the full player GUID
			buf.WriteU64(entry.Sender)
		} else {
			buf.WriteU64(0)
		}
		if entry.MessageType != 0 {
			buf.WriteU32(entry.AltSender) // AltSenderID
			buf.WriteU32(uint32(entry.MessageType))
		} else {
			buf.WriteU32(0)
			buf.WriteU32(0)
		}
		buf.WriteU32(entry.Stationery)
		buf.WriteF32(entry.TimeLeft)
	}
	_ = s.write(uint16(protocol.OpcodeMSG_QUERY_NEXT_MAIL_TIME), buf.Bytes(), true)
	return true
}

// buildSendMailResult builds SMSG_SEND_MAIL_RESULT (0x239).
// Reference: WorldPackets::Mail::MailCommandResult::Write (MailPackets.cpp:204).
func buildSendMailResult(mailID, action, result, equipError, attachID, count uint32) []byte {
	buf := protocol.NewBuffer(24)
	buf.WriteU32(mailID)
	buf.WriteU32(action)
	buf.WriteU32(result)
	if result == mailErrEquipError {
		buf.WriteU32(equipError)
	}
	if action == mailItemTaken && (result == mailOk || result == mailErrItemHasExpired) {
		buf.WriteU32(attachID)
		buf.WriteU32(count)
	}
	return buf.Bytes()
}

// mailCreateTextItemRefused mirrors the guard in
// WorldSession::HandleMailCreateTextItem (MailHandler.cpp:573): the copy is
// refused with (MAIL_MADE_PERMANENT, MAIL_ERR_INTERNAL_ERROR) when the mail
// is missing, has no body and no template, is not yet delivered, or was
// already copied. Go deletes mail rows outright, so MAIL_STATE_DELETED
// collapses into the missing case.
func mailCreateTextItemRefused(missing bool, body string, mailTemplateId uint32, deliverTime, now int64, checked uint32) bool {
	return missing || (body == "" && mailTemplateId == 0) || deliverTime > now || (checked&4) != 0 // MAIL_CHECK_MASK_COPIED = 4
}

// mailCreateTextItemCreator mirrors the creator term of
// WorldSession::HandleMailCreateTextItem (MailHandler.cpp:589-590): the body
// item's ITEM_FIELD_CREATOR is set to the mail's sender only for MAIL_NORMAL
// mails (Mail.h:37, MAIL_NORMAL = 0); auction, creature, gameobject and
// calendar mails leave it unset.
func mailCreateTextItemCreator(messageType uint32, mailSender uint64) uint64 {
	if messageType == 0 {
		return mailSender
	}
	return 0
}

// mailStoreEquipError mirrors the CanTakeMoreSimilarItems term of
// Player::CanStoreItem (Player.cpp:10734-10745), the guard both mail take-item
// and mail create-text-item answer with (MailHandler.cpp:440-441, :604-605):
// the max-count term answers EQUIP_ERR_CANT_CARRY_MORE_OF_THIS (ItemDefines.h:43,
// = 17) before any space search, and only then does a missing free slot answer
// EQUIP_ERR_INVENTORY_FULL (= 50). A missing template also answers
// CANT_CARRY_MORE_OF_THIS (Player.cpp:10711). maxCount <= 0 is uncapped
// (ItemTemplate.h:628); the ItemLimitCategory sub-term needs DBC data absent
// from this server, so it is not modeled.
// mailAttachmentBagBlocked mirrors the bag arm of Item::CanBeTraded(true)
// (Item.cpp:728): a container (Item::IsBag — template class
// ITEM_CLASS_CONTAINER == 1) that sits in an equipped bag slot (the
// Player::IsBagPos analog — Go inventory convention: bag = 0, slots 19-22)
// or holds any contents cannot be mailed.
func (s *session) mailAttachmentBagBlocked(ctx context.Context, itemGUID uint64) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var class int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(class, 0) FROM item_template WHERE entry = (SELECT itemEntry FROM item_instance WHERE guid = ?)`, itemGUID).Scan(&class); err != nil || class != 1 {
		return false
	}
	var bag, slot int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(bag, 0), COALESCE(slot, 0) FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1`, s.playerGUID, itemGUID).Scan(&bag, &slot); err != nil {
		return false
	}
	if bag == 0 && slot >= 19 && slot < 23 {
		return true
	}
	return !s.isBagEmpty(ctx, int64(itemGUID))
}

// itemIsNonemptyBag mirrors Item::IsNotEmptyBag (Item.cpp:298-303):
// true when the item is a bag (Item::IsBag, InventoryType ==
// INVTYPE_BAG) and holds any items. MailHandler.cpp:218 refuses such
// items as mail attachments; Player.cpp:10518 refuses moving them
// into non-bag positions.
func (s *session) itemIsNonemptyBag(ctx context.Context, itemGUID uint64) bool {
	if !s.itemIsBag(ctx, itemGUID) {
		return false
	}
	return !s.isBagEmpty(ctx, int64(itemGUID))
}

func mailStoreEquipError(templateFound bool, maxCount int64, ownedCount, incomingCount uint32, hasFreeSlot bool) uint32 {
	if !templateFound {
		return uint32(equipErrCantCarryMoreOfThis)
	}
	if maxCount > 0 && maxCount != 2147483647 && uint64(ownedCount)+uint64(incomingCount) > uint64(maxCount) {
		return uint32(equipErrCantCarryMoreOfThis)
	}
	if !hasFreeSlot {
		return uint32(equipErrInvFull)
	}
	return uint32(equipErrOk)
}

// mailItemTemplateSpellCharge1 reads the template spellcharges_1 term the
// mail-list Charges byte falls back to when the instance charges string is
// short or absent (see the list-item loop); a missing template reads as 0.
func (s *session) mailItemTemplateSpellCharge1(ctx context.Context, itemEntry int64) uint32 {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0
	}
	var charge int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(spellcharges_1, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&charge); err != nil {
		return 0
	}
	return uint32(int32(charge))
}

// mailItemTemplateMaxCount reads the item_template maxcount term the
// CanTakeMoreSimilarItems guard needs; found=false mirrors C++'s null
// ItemTemplate (Player.cpp:10707-10713).
func (s *session) mailItemTemplateMaxCount(ctx context.Context, itemEntry uint32) (bool, int64) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false, 0
	}
	var maxCount int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(maxcount, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&maxCount); err != nil {
		return false, 0
	}
	return true, maxCount
}

// mailOwnedItemCount mirrors Player::GetItemCount(entry, true, skipItem)
// (Player.cpp:9914-9953) for the take/create-mail guard: the skipItem term is
// vacuous because the item is still a mail attachment, not yet in inventory,
// and socketed-gem counting is not modeled.
func (s *session) mailOwnedItemCount(ctx context.Context, itemEntry uint32) uint32 {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var total int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.itemEntry = ?`, s.playerGUID, itemEntry).Scan(&total); err != nil || total < 0 {
		return 0
	}
	return uint32(total)
}

// handleMailCreateTextItem processes CMSG_MAIL_CREATE_TEXT_ITEM (0x24A).
// Reference: WorldSession::HandleMailCreateTextItem (MailHandler.cpp:565).
func (s *session) handleMailCreateTextItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	mailboxGUID, _ := r.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, _ := r.ReadU32()

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB

		var body string
		var mailTemplateId uint32
		var deliverTime int64
		var checked uint32
		var mailSender uint64
		var messageType uint32
		// Reference: MailHandler.cpp:573 — the mail is player-scoped
		// (WorldSession::GetMail), and the missing/empty/undelivered/already-
		// copied terms refuse with (MAIL_MADE_PERMANENT,
		// MAIL_ERR_INTERNAL_ERROR) before any item is created. MailHandler.
		// cpp:589-590 additionally reads messageType and sender for the
		// body item's creator term.
		now := time.Now().Unix()
		mailErr := cdb.QueryRowContext(ctx, "SELECT COALESCE(body, ''), mailTemplateId, deliver_time, checked, sender, messageType FROM mail WHERE id = ? AND receiver = ?", mailID, s.playerGUID).Scan(&body, &mailTemplateId, &deliverTime, &checked, &mailSender, &messageType)
		// Player::_LoadMail (Player.cpp:18661-18664) zeroes a nonexistent
		// MailTemplateId at load, so the (body.empty() && !mailTemplateId)
		// refused term below sees the zeroed id like C++ does.
		mailTemplateId = s.loadMailTemplateID(int64(mailTemplateId))
		if mailCreateTextItemRefused(mailErr != nil, body, mailTemplateId, deliverTime, now, checked) {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMadePermanent, mailErrInternalError, 0, 0, 0), true)
			return true
		}

		// Reference: MailHandler.cpp:580-584 — Item::Create fails when the
		// body-item template is unknown and the handler returns silently
		// (no mail result), before CanStoreItem ever runs.
		const mailBodyItemTemplate uint32 = 8383 // Plain Letter
		templateFound, maxCount := s.mailItemTemplateMaxCount(ctx, mailBodyItemTemplate)
		if !templateFound {
			return true
		}

		// Reference: MailHandler.cpp:586-594 — a template mail's letter text
		// comes from MailTemplate.dbc Body[GetSessionDbcLocale()], not the
		// stored body column; the ASSERT on the lookup is mirrored as a
		// silent return (the tree's convention for a failed DBC lookup).
		// Store.MailTemplate reads field 18, which is Body[LOCALE_enUS]
		// (MailTemplateEntryfmt "nxxxxxxxxxxxxxxxxxssssssssssssssssx");
		// locales are unmodeled and the tree is enUS-only.
		letterText := body
		if mailTemplateId != 0 {
			if s.server.Data == nil {
				return true
			}
			tplBody, ok, tplErr := s.server.Data.MailTemplate(mailTemplateId)
			if tplErr != nil || !ok {
				return true
			}
			letterText = tplBody
		}

		// Reference: MailHandler.cpp:604 — CanStoreItem(NULL_BAG, NULL_SLOT)
		// searches the backpack and all equipped bags (not the backpack only),
		// and answers the CanTakeMoreSimilarItems max-count term before the
		// inventory-space term.
		ownedCount := s.mailOwnedItemCount(ctx, mailBodyItemTemplate)
		freeBagKey, freeClientBag, freeSlot, slotOK := s.findFreeInventorySlot(ctx, s.playerGUID)
		if equipErr := mailStoreEquipError(true, maxCount, ownedCount, 1, slotOK); equipErr != equipErrOk {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMadePermanent, mailErrEquipError, uint32(equipErr), 0, 0), true)
			return true
		}

		nextGUID := uint64(s.server.generateItemGUID())
		if nextGUID == 0 {
			nextGUID = uint64(time.Now().UnixNano())
		}
		creator := mailCreateTextItemCreator(messageType, mailSender)
		// Reference: MailHandler.cpp:599 — the letter item carries
		// ITEM_FLAG_MAIL_TEXT_MASK (ItemTemplate.h:147) = ITEM_FIELD_FLAG_READABLE
		// (0x200) | ITEM_FIELD_FLAG_UNK13 (0x40000) | ITEM_FIELD_FLAG_UNK14
		// (0x80000) = 0xC0200, not ITEM_FIELD_FLAG_SOULBOUND.
		const mailTextItemFlags = 0xC0200
		// Item::Create (Item.cpp:291) seeds proto->Duration at once on the
		// letter item too (MailHandler.cpp:599 mints it as a fresh item).
		mailTextDuration, mailTextCharges, mailTextDurability := s.server.itemTemplateCreateSeed(ctx, mailBodyItemTemplate)
		_, _ = cdb.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text) VALUES (?, ?, ?, ?, 1, ?, ?, ?, '', 0, ?, 0, ?)", nextGUID, mailBodyItemTemplate, s.playerGUID, creator, mailTextDuration, mailTextCharges, mailTextItemFlags, mailTextDurability, letterText)
		_, _ = cdb.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, freeBagKey, freeSlot, nextGUID)
		_, _ = cdb.ExecContext(ctx, "UPDATE mail SET checked = checked | 4 WHERE id = ?", mailID) // MAIL_CHECK_MASK_COPIED = 4
		_ = s.sendItemCreate(nextGUID, mailBodyItemTemplate, 1, freeClientBag, freeSlot)
		if mailTextDuration > 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(nextGUID|(uint64(0x4000)<<48), uint32(mailTextDuration)), true)
		}
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
	}

	// Send result: action 5 (MAIL_MADE_PERMANENT), result 0 (MAIL_OK)
	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailMadePermanent, mailOk, 0, 0, 0), true)
	return true
}

// mailReturnNeedItemDelay mirrors the needItemDelay term of
// MailDraft::SendReturnToSender (Mail.cpp:158-184): the returned mail takes
// CONFIG_MAIL_DELIVERY_DELAY when it carries items and the original sender
// sits on a different account than the returning player (sender_acc !=
// rc_account). rc_account is only read from the character cache while the
// original sender is offline, so an online original sender (rc_account == 0)
// always takes the delay.
func mailReturnNeedItemDelay(hasItems, senderOnline bool, returnerAccount, senderAccount uint32) bool {
	return hasItems && (senderOnline || returnerAccount != senderAccount)
}

// handleMailReturnToSender processes CMSG_MAIL_RETURN_TO_SENDER (0x248).
// Reference: WorldSession::HandleMailReturnToSender (MailHandler.cpp:351).
func (s *session) handleMailReturnToSender(ctx context.Context, payload []byte) bool {
	// Reference: MailPackets.cpp:197-202 — MailReturnToSender::Read reads Mailbox (8) +
	// MailID (4) + SenderGUID (8) = 20 bytes; 12-19B payloads throw and drop like C++.
	if !s.playerLoaded || s.player == nil || len(payload) < 20 {
		return true
	}
	r := protocol.NewReader(payload)
	mailboxGUID, _ := r.ReadU64()
	if !s.canOpenMailBox(ctx, mailboxGUID) {
		return true
	}
	mailID, err := r.ReadU32()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB

		var senderGUID, receiverGUID int64
		var messageType int
		var mailTemplateID int64
		var deliverTime int64
		err := cdb.QueryRowContext(ctx, "SELECT sender, receiver, messageType, mailTemplateId, deliver_time FROM mail WHERE id = ? AND receiver = ? LIMIT 1", mailID, s.playerGUID).Scan(&senderGUID, &receiverGUID, &messageType, &mailTemplateID, &deliverTime)
		if err != nil {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailReturnedToSender, mailErrInternalError, 0, 0, 0), true)
			return true
		}

		// C++ refuses to return mail that has not been delivered yet
		// (MailHandler.cpp:355: m->deliver_time > GameTime::GetGameTime()).
		if deliverTime > time.Now().Unix() {
			_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailReturnedToSender, mailErrInternalError, 0, 0, 0), true)
			return true
		}

		// Only return normal mail if the original sender exists
		if messageType == 0 && senderGUID > 0 {
			var origSenderGUID, origSenderAccount int64
			_ = cdb.QueryRowContext(ctx, "SELECT guid, account FROM characters WHERE guid = ? LIMIT 1", senderGUID).Scan(&origSenderGUID, &origSenderAccount)
			if origSenderGUID == 0 {
				// Sender character no longer exists; delete mail and attached items
				_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", mailID)
				_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", mailID)
				_, _ = cdb.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", mailID)
				_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailReturnedToSender, mailOk, 0, 0, 0), true)
				return true
			}

			// Update attached items ownership back to the original sender
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", senderGUID, mailID)
			_, _ = cdb.ExecContext(ctx, "UPDATE character_gifts SET guid = ? WHERE item_guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", senderGUID, mailID)
			_, _ = cdb.ExecContext(ctx, "UPDATE mail_items SET receiver = ? WHERE mail_id = ?", senderGUID, mailID)

			now := time.Now().Unix()
			// C++ MailDraft::SendReturnToSender (Mail.cpp:158-184) applies the
			// CONFIG_MAIL_DELIVERY_DELAY term ("MailDeliveryDelay", worldserver.conf
			// default 3600s) to the new deliver_time when the returned mail carries
			// items and the original sender sits on a different account than the
			// returning player (needItemDelay = sender_acc != rc_account). rc_account
			// is only read from the character cache when the original sender is
			// offline, so an online original sender (rc_account == 0) always takes
			// the delay. expire_time stays anchored on deliver_time (Mail.cpp:200).
			deliverTime := now
			var itemCount int64
			_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_items WHERE mail_id = ?", mailID).Scan(&itemCount)
			if mailReturnNeedItemDelay(itemCount > 0,
				s.server != nil && s.server.findSessionByGUID(uint64(senderGUID)) != nil,
				s.accountID, uint32(origSenderAccount)) && s.server != nil {
				deliverTime = now + int64(s.server.Config.MailDeliveryDelay)
			}
			expireTime := deliverTime + mailSendExpireDelay(s.player.ExtraFlags&playerExtraGMOn != 0, 0)
			// C++ rebuilds the mail via MailDraft::SendReturnToSender; the draft
			// never carries COD (Mail.h:124/127 init m_COD(0), no AddCOD on this
			// path), so the returned mail's COD is cleared and the 3-day COD
			// expire arm (Mail.cpp:197) is dead here. The draft sender is the
			// returning player (always the online session), whose GM status
			// (Player::IsGameMaster = PLAYER_EXTRA_GM_ON, Player.h:959) selects
			// the 90-day expire arm, 30 days otherwise. The
			// MailSender(MAIL_NORMAL, sender_guid) constructor (Mail.h:85) stamps
			// MAIL_STATIONERY_DEFAULT unconditionally — the MailSender(Player*)
			// GM-stationery arm never fires on this path. checked = 2 is
			// MAIL_CHECK_MASK_RETURNED (Mail.h:48).
			// Reference: MailHandler.cpp:380-383 — HandleMailReturnToSender
			// rebuilds the draft from the mail template id
			// (MailDraft(m->mailTemplateId, false)) when one is set, so the
			// returned row's subject/body are cleared and the client reads the
			// letter text from MailTemplate.dbc; a plain mail keeps its
			// subject/body.
			returnQuery := `UPDATE mail SET
				receiver = ?,
				sender = ?,
				messageType = 0,
				stationery = ?,
				checked = 2,
				deliver_time = ?,
				expire_time = ?,
				cod = 0`
			if mailTemplateID != 0 {
				returnQuery += `, subject = '', body = ''`
			}
			returnQuery += ` WHERE id = ?`
			_, _ = cdb.ExecContext(ctx, returnQuery, senderGUID, receiverGUID, mailSenderStationery(false), deliverTime, expireTime, mailID)

			s.sendMailNotify(uint64(senderGUID))
		} else {
			// Not normal player mail (e.g. auction/creature mail without sender), just delete
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", mailID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", mailID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", mailID)
		}
	}

	_ = s.write(uint16(protocol.OpcodeSMSG_SEND_MAIL_RESULT), buildSendMailResult(mailID, mailReturnedToSender, mailOk, 0, 0, 0), true)
	return true
}

// loadCharacterDoomedMails + rehomeCharacterDoomedMails run the mail
// return-to-sender sweep of the character-delete path before the character's
// rows are wiped.
// Reference: Player::DeleteFromDB CHAR_DELETE_REMOVE arm (Player.cpp:4253-4332):
// CHAR_SEL_CHAR_COD_ITEM_MAIL selects the receiver's mails with items and COD,
// each old row is deleted (CHAR_DEL_MAIL_BY_ID), non-MAIL_NORMAL mails are
// dropped with their attachments, and MAIL_NORMAL mails are rebuilt via
// MailDraft::SendReturnToSender (Mail.cpp:141-186) with checked =
// MAIL_CHECK_MASK_RETURNED, stationery MAIL_STATIONERY_DEFAULT, COD cleared,
// and a CONFIG_MAIL_DELIVERY_DELAY deliver delay when items ride along and the
// sender sits on another account (an online sender always takes the delay).
// When the original sender no longer exists the draft's items are destroyed
// and no mail is sent. Every mail left over is wiped afterwards (CHAR_DEL_MAIL
// / CHAR_DEL_MAIL_ITEMS, Player.cpp:4457-4463). The load runs pre-tx (callers
// reserve mail IDs from the pre-tx snapshot) and the re-home write phase is
// pure database work; callers fire new-mail notifies post-commit.
// doomedMail is one COD mail with items re-homed when its receiver's character
// is deleted (MailDraft::SendReturnToSender, Mail.cpp:141-186).
type doomedMail struct {
	id          uint64
	messageType uint32
	templateID  uint32
	sender      uint64
	subject     string
	body        string
	money       uint32
}

type mailRowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadCharacterDoomedMails reads the COD mails with items awaiting return for
// the deleted character. It runs on either a *sql.DB (pre-tx snapshot, so the
// caller can reserve mail IDs up front) or a *sql.Tx.
func (s *session) loadCharacterDoomedMails(ctx context.Context, q mailRowQuerier, guid uint64) ([]doomedMail, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, messageType, mailTemplateId, sender, subject, body, money FROM mail WHERE receiver = ? AND has_items <> 0 AND cod <> 0`, guid)
	if err != nil {
		return nil, err
	}
	var mails []doomedMail
	for rows.Next() {
		var m doomedMail
		if err := rows.Scan(&m.id, &m.messageType, &m.templateID, &m.sender, &m.subject, &m.body, &m.money); err != nil {
			rows.Close()
			return nil, err
		}
		mails = append(mails, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return mails, nil
}

// rehomeCharacterDoomedMails runs the pure-database write phase of the
// character-delete mail return: COD mails are re-homed to their senders and
// every leftover mail row is wiped (CHAR_DEL_MAIL / CHAR_DEL_MAIL_ITEMS,
// Player.cpp:4457-4463). Mail IDs come from reserveMailID, which the caller
// supplies; GUIDs needing a post-commit new-mail notify are returned so the
// caller can send them after the transaction commits — a packet send inside
// the retried body would double-fire on deadlock replay.
func (s *session) rehomeCharacterDoomedMails(ctx context.Context, tx *sql.Tx, guid uint64, accountID uint32, mails []doomedMail, reserveMailID func() uint32) ([]uint64, error) {
	loadMailItemGUIDs := func(mailID uint64) ([]uint64, error) {
		itemRows, err := tx.QueryContext(ctx, "SELECT item_guid FROM mail_items WHERE mail_id = ?", mailID)
		if err != nil {
			return nil, err
		}
		var guids []uint64
		for itemRows.Next() {
			var itemGUID uint64
			if err := itemRows.Scan(&itemGUID); err != nil {
				itemRows.Close()
				return nil, err
			}
			guids = append(guids, itemGUID)
		}
		itemRows.Close()
		return guids, itemRows.Err()
	}

	now := time.Now().Unix()
	var notifyGUIDs []uint64
	for _, m := range mails {
		if _, err := tx.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", m.id); err != nil {
			return nil, err
		}
		itemGUIDs, err := loadMailItemGUIDs(m.id)
		if err != nil {
			return nil, err
		}
		if m.messageType != 0 {
			if len(itemGUIDs) > 0 {
				if _, err := tx.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", m.id); err != nil {
					return nil, err
				}
			}
			continue
		}

		var receiverAccount uint32
		receiverOnline := s.server != nil && s.server.findSessionByGUID(m.sender) != nil
		if !receiverOnline {
			err := tx.QueryRowContext(ctx, "SELECT account FROM characters WHERE guid = ? LIMIT 1", m.sender).Scan(&receiverAccount)
			if err == sql.ErrNoRows {
				for _, itemGUID := range itemGUIDs {
					if _, err := tx.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID); err != nil {
						return nil, err
					}
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", m.id); err != nil {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
		}

		deliverTime := now
		if s.server != nil && mailReturnNeedItemDelay(len(itemGUIDs) > 0, receiverOnline, accountID, receiverAccount) {
			deliverTime = now + int64(s.server.Config.MailDeliveryDelay)
		}
		gmSender := false
		if s.server != nil {
			if senderSess := s.server.findSessionByGUID(guid); senderSess != nil && senderSess.player != nil && senderSess.player.ExtraFlags&playerExtraGMOn != 0 {
				gmSender = true
			}
		}
		expireTime := deliverTime + mailSendExpireDelay(gmSender, 0)

		nextMailID := reserveMailID()
		hasItems := 0
		if len(itemGUIDs) > 0 {
			hasItems = 1
		}
		// C++ rebuilds the row through MailDraft::SendMailTo: MAIL_NORMAL,
		// MAIL_STATIONERY_DEFAULT, the template id carried over, and
		// MailDraft(mailTemplateId, false) (Player.cpp:4283-4284) carries
		// empty subject/body when a template id is set — the client reads the
		// letter text from MailTemplate.dbc.
		subject, body := m.subject, m.body
		if m.templateID != 0 {
			subject, body = "", ""
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
			VALUES (?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 2)`,
			nextMailID, mailSenderStationery(false), m.templateID, guid, m.sender, subject, body, hasItems, expireTime, deliverTime, m.money); err != nil {
			return nil, err
		}
		for _, itemGUID := range itemGUIDs {
			if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", m.sender, itemGUID); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE character_gifts SET guid = ? WHERE item_guid = ?", m.sender, itemGUID); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", nextMailID, itemGUID, m.sender); err != nil {
				return nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", m.id); err != nil {
			return nil, err
		}
		notifyGUIDs = append(notifyGUIDs, m.sender)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM mail WHERE receiver = ?", guid); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_items WHERE receiver = ?", guid); err != nil {
		return nil, err
	}
	return notifyGUIDs, nil
}

// expireOldMails sweeps expired mails in characters DB.
// Reference: ObjectMgr::ReturnOrDeleteOldMails (ObjectMgr.cpp:6308).
func (s *session) expireOldMails(ctx context.Context) {
	if s.server == nil {
		return
	}
	s.server.sweepExpiredMails(ctx)
}

// sweepExpiredMails is the server-wide ObjectMgr::ReturnOrDeleteOldMails(true)
// sweep (ObjectMgr.cpp:6245-6308): every expired mail whose receiver is not
// connected is returned to its sender (normal player mail with items) or
// deleted. It runs at startup, once a day at CleanOldMailTime, and from every
// login/mailbox-open (the per-session call sites), so offline receivers are
// covered even on servers where the daily sweep is disabled.
func (srv *Server) sweepExpiredMails(ctx context.Context) {
	if srv == nil || srv.CharactersStore == nil || srv.CharactersStore.DB == nil {
		return
	}
	cdb := srv.CharactersStore.DB
	now := time.Now().Unix()
	rows, err := cdb.QueryContext(ctx, `SELECT id, messageType, sender, receiver, has_items, checked FROM mail WHERE expire_time < ?`, now)
	if err != nil {
		return
	}
	type expiredMail struct {
		id, msgType, sender, receiver, hasItems, checked int64
	}
	var expired []expiredMail
	for rows.Next() {
		var em expiredMail
		if err := rows.Scan(&em.id, &em.msgType, &em.sender, &em.receiver, &em.hasItems, &em.checked); err == nil {
			expired = append(expired, em)
		}
	}
	rows.Close()

	for _, em := range expired {
		// ObjectMgr.cpp:6295: the serverUp sweep never touches mails of
		// connected receivers; Go's sweep always runs while the server is up.
		if srv.findSessionByGUID(uint64(em.receiver)) != nil {
			continue
		}
		if em.hasItems > 0 {
			// If not normal player mail, or already returned / COD payment, delete attached items and mail
			if em.msgType != 0 || (em.checked&(2|0x08)) != 0 {
				_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", em.id)
				_, _ = cdb.ExecContext(ctx, "DELETE FROM mail_items WHERE mail_id = ?", em.id)
				_, _ = cdb.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", em.id)
			} else {
				// Return mail to sender. C++ has no sender-existence gate here:
				// the row is returned unconditionally and, once checked carries
				// MAIL_CHECK_MASK_RETURNED, the next sweep deletes it.
				_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", em.sender, em.id)
				_, _ = cdb.ExecContext(ctx, "UPDATE character_gifts SET guid = ? WHERE item_guid IN (SELECT item_guid FROM mail_items WHERE mail_id = ?)", em.sender, em.id)
				_, _ = cdb.ExecContext(ctx, "UPDATE mail_items SET receiver = ? WHERE mail_id = ?", em.sender, em.id)
				expireTime := now + 30*86400
				_, _ = cdb.ExecContext(ctx, `UPDATE mail SET
					receiver = ?,
					sender = ?,
					messageType = 0,
					cod = 0,
					checked = 2,
					deliver_time = ?,
					expire_time = ?
					WHERE id = ?`, em.sender, em.receiver, now, expireTime, em.id)
				srv.notifyMailAvailable(uint64(em.sender))
			}
		} else {
			// No items attached, delete expired mail
			_, _ = cdb.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", em.id)
		}
	}
}

// sendItemRetrievalMail mirrors Player::SendItemRetrievalMail
// (Player.cpp:26689): a MAIL_CREATURE sender (34337, The Postmaster) mails a
// freshly minted item — the Group::CountTheRoll disenchant arm's full-bag
// fallback (Group.cpp:1664-1669). The item create is conditional but the
// mail is not: Item::CreateItem returns null for count < 1 (Item.cpp:998)
// and SendMailTo still runs (Player.cpp:26694-26702), so a failed create
// mails an empty letter. An unknown template ABORTs in C++ (Item.cpp:1019);
// Go mails the empty letter instead of crashing. Item SaveToDB, the mail
// row and the mail_items row commit in one transaction (Player.cpp:26693).
func (s *Server) sendItemRetrievalMail(ctx context.Context, receiverGUID uint64, itemEntry, count uint32) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil ||
		s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	attachItem := itemEntry != 0 && count != 0
	var itemGUID int64
	var itemDuration, itemDurability int64
	var itemCharges string
	if attachItem {
		var exists int
		if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM item_template WHERE entry = ?", itemEntry).Scan(&exists); err != nil {
			attachItem = false
		}
	}
	if attachItem {
		// Item::CreateItem (Item.cpp:1004-1005) clamps count to the
		// template's max stack size.
		var maxStack int64 = 1
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1) FROM item_template WHERE entry = ?", itemEntry).Scan(&maxStack)
		if maxStack < 1 {
			maxStack = 1
		}
		if int64(count) > maxStack {
			count = uint32(maxStack)
		}
		itemGUID = int64(s.generateItemGUID())
		if itemGUID <= 0 {
			attachItem = false
		} else {
			// Item::CreateItem (Item.cpp:996) seeds proto->Duration at once on the
			// minted item.
			itemDuration, itemCharges, itemDurability = s.itemTemplateCreateSeed(ctx, itemEntry)
		}
	}
	cdb := s.CharactersStore.DB
	tx, err := cdb.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	hasItems := 0
	if attachItem {
		if _, err := tx.ExecContext(ctx, "INSERT INTO item_instance (guid, itemEntry, owner_guid, count, duration, charges, durability) VALUES (?, ?, ?, ?, ?, ?, ?)",
			itemGUID, itemEntry, receiverGUID, count, itemDuration, itemCharges, itemDurability); err != nil {
			_ = tx.Rollback()
			return
		}
		hasItems = 1
	}
	now := time.Now().Unix()
	nextMailID := s.generateMailID()
	// MailDraft("Recovered Item", "...") (Player.cpp:26692);
	// MailSender(MAIL_CREATURE, 34337) (Player.cpp:26691);
	// MailDraft::SendMailTo (Mail.cpp:187-230): the non-GM 30-day expiry arm.
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, 3, 41, 0, 34337, ?, 'Recovered Item', 'We recovered a lost item in the twisting nether and noted that it was yours.$B$BPlease find said object enclosed.', ?, ?, ?, 0, 0, 0)`,
		nextMailID, receiverGUID, hasItems, now+mailSendExpireDelay(false, 0), now); err != nil {
		_ = tx.Rollback()
		return
	}
	if attachItem {
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", nextMailID, itemGUID, receiverGUID); err != nil {
			_ = tx.Rollback()
			return
		}
	}
	if err := tx.Commit(); err != nil {
		return
	}
	if sess := s.findSessionByGUID(receiverGUID); sess != nil {
		sess.sendMailNotify(receiverGUID)
	}
}
