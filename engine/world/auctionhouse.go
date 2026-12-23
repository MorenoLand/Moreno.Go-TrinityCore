package world

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// TrinityCore AuctionAction enum (AuctionHouseMgr.h:50)
const (
	auctionSellItem uint32 = 0
	auctionCancel   uint32 = 1
	auctionPlaceBid uint32 = 2
)

// TrinityCore AuctionError enum (AuctionHouseMgr.h:37)
const (
	errAuctionOK                uint32 = 0
	errAuctionInventory         uint32 = 1
	errAuctionDatabaseError     uint32 = 2
	errAuctionNotEnoughMoney    uint32 = 3
	errAuctionItemNotFound      uint32 = 4
	errAuctionBidIncrement      uint32 = 7
	errAuctionCantBidOwn        uint32 = 10
	errAuctionRestrictedAccount uint32 = 13
)

// TrinityCore MAX_AUCTION_ITEMS (AuctionHouseMgr.h:34): 160 item slots per
// CMSG_AUCTION_SELL_ITEM (4x 36-slot bags + 16-slot backpack).
const maxAuctionItems uint32 = 160

// TrinityCore MAX_GETALL_RETURN (AuctionHouseMgr.h:35): cap on auctions
// returned by a CMSG_AUCTION_LIST_ITEMS getAll scan.
const maxGetAllReturn = 55000

// TrinityCore MailAuctionAnswers enum (AuctionHouseMgr.h:57)
const (
	auctionOutbidded         uint32 = 0
	auctionWon               uint32 = 1
	auctionSuccessful        uint32 = 2
	auctionExpired           uint32 = 3
	auctionCancelledToBidder uint32 = 4
	auctionCanceled          uint32 = 5
	auctionSalePending       uint32 = 6
)

const (
	mailStationeryAuction uint32 = 62
	mailAuctionType       uint8  = 2
	// C++ AuctionHouses enum (AuctionHouseMgr.h:68-73).
	auctionHouseAlliance uint32 = 2
	auctionHouseHorde    uint32 = 6
	auctionHouseNeutral  uint32 = 7
	// C++ FactionMasks (DBCEnums.h:324-328): the FactionGroup bits
	// GetAuctionsMap / GetAuctionHouseEntry test for the house routing.
	factionMaskAlliance   uint32 = 2
	factionMaskHorde      uint32 = 4
	unitNPCFlagAuctioneer uint32 = 0x00200000
	// AUCTION_ENTRY_FLAG_GM_LOG_BUYER (AuctionHouseMgr.h:78): the buyer's trades go to the GM log.
	auctionFlagGMLogBuyer uint32 = 0x1
	// RBAC_PERM_LOG_GM_TRADE (RBAC.h:64).
	permissionLogGMTrade      uint32 = 11
	langUnknown               uint32 = 45
	langAuctionReq            uint32 = 6607
	auctionMinimumDeposit            = 100
	auctionPendingInterval           = 250 * time.Millisecond
	auctionUpdateInterval            = time.Minute
	auctionListedEnchantments        = 7
)

type auctionRecord struct {
	ID           uint32
	HouseID      uint32
	ItemGUID     uint64
	ItemEntry    uint32
	ItemCount    uint32
	Owner        uint64
	StartBid     uint32
	Buyout       uint32
	Bidder       uint64
	Bid          uint32
	ExpireTime   int64
	Deposit      uint32
	Flags        uint32
	RandomPropID int32
	ItemFlags    uint32
	Enchantments string
	Charges      string
	HasItem      bool
}

// auctionScanKey is one player's getAll throttle entry in one house map.
type auctionScanKey struct {
	house uint32
	guid  uint64
}

// pendingAuctions is a PlayerAuctions list whose deposits are not charged yet, with the size seen by the last pass.
type pendingAuctions struct {
	auctions []pendingAuction
	seen     int
}

type pendingAuction struct{ id, deposit uint32 }

// auctionChanges is one auction transaction: the database statements and the packets that follow the commit.
type auctionChanges struct {
	statements []auctionStatement
	charges    []auctionCharge
	saved      func() // runs under auctionMu once the statements are stored
	after      []func()
}

type auctionCharge struct {
	player *session
	amount uint32
}

type auctionStatement struct {
	id    database.StatementID
	query string
	args  []any
}

func (c *auctionChanges) add(id database.StatementID, args ...any) {
	c.statements = append(c.statements, auctionStatement{id: id, args: args})
}

func (c *auctionChanges) exec(query string, args ...any) {
	c.statements = append(c.statements, auctionStatement{query: query, args: args})
}

func (c *auctionChanges) then(f func()) { c.after = append(c.after, f) }

// commit stores the change; a failed one gives the charged money back. The caller holds auctionMu.
func (c *auctionChanges) commit(ctx context.Context, store *database.Store) error {
	if err := c.store(ctx, store); err != nil {
		for _, charge := range c.charges {
			charge.player.shiftMoney(int32(charge.amount))
		}
		return err
	}
	if c.saved != nil {
		c.saved()
	}
	return nil
}

func (c *auctionChanges) store(ctx context.Context, store *database.Store) error {
	if len(c.statements) == 0 {
		return nil
	}
	return store.RunTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, statement := range c.statements {
			var err error
			if statement.query != "" {
				_, err = tx.ExecContext(ctx, statement.query, statement.args...)
			} else {
				_, err = store.ExecStatementTx(ctx, tx, statement.id, statement.args...)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// changeAuctions runs one auction change of the player under the auction lock and commits it; body returns false to change nothing.
func (s *session) changeAuctions(ctx context.Context, action uint32, body func(changes *auctionChanges) bool) {
	changes := &auctionChanges{}
	changed, err := func() (bool, error) {
		s.server.auctionMu.Lock()
		defer s.server.auctionMu.Unlock()
		if !body(changes) {
			return false, nil
		}
		return true, changes.commit(ctx, s.server.CharactersStore)
	}()
	if !changed {
		return
	}
	if err != nil {
		if s.server.Logger != nil {
			s.server.Logger.Error("auction change failed", "guid", s.playerGUID, "action", action, "error", err)
		}
		s.sendAuctionCommandResult(0, action, errAuctionDatabaseError)
		return
	}
	for _, f := range changes.after {
		f()
	}
}

// chargeAuctionMoney takes money from the player and stores the new amount with the auction change.
func (s *session) chargeAuctionMoney(ctx context.Context, changes *auctionChanges, amount uint32) {
	before := s.player.Money
	s.modifyPlayerMoney(ctx, -int32(amount))
	if before > s.player.Money {
		changes.charges = append(changes.charges, auctionCharge{s, before - s.player.Money})
	}
	changes.add("CHAR_UPD_CHAR_MONEY", s.player.Money, s.playerGUID)
	changes.then(func() {
		s.questMoneyChanged(ctx)
		s.sendPlayerMoneyUpdate()
		s.sendPlayerUpdate()
	})
}

func (s *session) sendAuctionCommandResult(auctionID, action, result uint32) {
	_ = s.write(uint16(protocol.OpcodeSMSG_AUCTION_COMMAND_RESULT), buildAuctionCommandResult(auctionID, action, result), true)
}

// auctionOutBid mirrors AuctionEntry::GetAuctionOutBid
// (AuctionHouseMgr.cpp:879-884): 5% of the current bid, at least 1 copper.
func auctionOutBid(bid uint32) uint32 {
	return max(uint32(float32(bid)*5/100), 1)
}

// auctionHouseRates is the AuctionHouse.dbc row of an auction's house, the neutral one with two-side auctions
// (GetAuctionHouseEntryFromHouse, AuctionHouseMgr.cpp:587-590).
func (s *Server) auctionHouseRates(houseID uint32) (wotlk.AuctionHouseEntry, bool) {
	if s.Data == nil {
		return wotlk.AuctionHouseEntry{}, false
	}
	if s.Config.AllowTwoSideInteractionAuction {
		houseID = auctionHouseNeutral
	}
	entry, found, err := s.Data.AuctionHouse(houseID)
	return entry, found && err == nil
}

// auctionCut mirrors AuctionEntry::GetAuctionCut (AuctionHouseMgr.cpp:872-876).
func (s *Server) auctionCut(a *auctionRecord) uint32 {
	house, _ := s.auctionHouseRates(a.HouseID)
	share := uint32(float32(a.Bid) * float32(house.ConsignmentRate) / 100)
	return uint32(max(int32(float32(share)*float32(s.Config.AuctionCutRate)), 0))
}

// auctionDeposit ports AuctionHouseMgr::GetAuctionDeposit
// (AuctionHouseMgr.cpp:89-118); timeHr is the duration in 12-hour steps.
func auctionDeposit(sellPrice int64, houseRate, timeHr, count uint32, depositRate float64) uint32 {
	rate, multiplier := float32(depositRate), float32(houseRate)*3/100
	minimum := auctionMinimumDeposit * rate
	if sellPrice <= 0 {
		return uint32(minimum)
	}
	each := float32(sellPrice) * multiplier * rate
	deposit := uint32(each)
	remainder := each - float32(deposit)
	deposit *= timeHr * count
	i := count
	for i > 0 && remainder*float32(i) != float32(uint32(remainder*float32(i))) {
		i--
	}
	if i > 0 {
		deposit = uint32(float32(deposit) + remainder*float32(i)*float32(timeHr))
	}
	if float32(deposit) < minimum {
		return uint32(minimum)
	}
	return deposit
}

// auctionMailSubject mirrors AuctionEntry::BuildAuctionMailSubject
// (AuctionHouseMgr.cpp:948-952).
func auctionMailSubject(a *auctionRecord, response uint32) string {
	return fmt.Sprintf("%d:%d:%d:%d:%d", a.ItemEntry, a.RandomPropID, response, a.ID, a.ItemCount)
}

// auctionCharacter reads a character's name and account; a nonzero account is the C++ receiver-exists gate.
func (s *Server) auctionCharacter(ctx context.Context, guid uint64) (name string, account uint32) {
	if guid == 0 || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return "", 0
	}
	_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT name, account FROM characters WHERE guid = ?", guid).Scan(&name, &account)
	return name, account
}

// auctionHouseForFaction ports AuctionHouseMgr::GetAuctionHouseEntry (AuctionHouseMgr.cpp:565-585).
func (s *Server) auctionHouseForFaction(factionTemplate uint32) uint32 {
	if s.Config.AllowTwoSideInteractionAuction || s.Data == nil {
		return auctionHouseNeutral
	}
	template, found, err := s.Data.FactionTemplate(factionTemplate)
	switch {
	case err != nil || !found:
		return auctionHouseNeutral
	case template.FactionGroup&factionMaskAlliance != 0:
		return auctionHouseAlliance
	case template.FactionGroup&factionMaskHorde != 0:
		return auctionHouseHorde
	}
	return auctionHouseNeutral
}

// auctioneerSpawnFaction is the template faction of a spawned auctioneer; a creature without spawn data is not found.
func (s *Server) auctioneerSpawnFaction(ctx context.Context, auctioneerGUID uint64) (faction uint32, found bool) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0, false
	}
	err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(t.faction, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.guid = ?", uint32(auctioneerGUID&0x00FFFFFF)).Scan(&faction)
	return faction, err == nil
}

// auctionHouseForAuctioneer is the house of the auctioneer's live faction (GetAuctionsMap, AuctionHouseMgr.cpp:59-74).
func (s *session) auctionHouseForAuctioneer(ctx context.Context, auctioneerGUID uint64) uint32 {
	if s == nil || s.server == nil || s.server.Config.AllowTwoSideInteractionAuction {
		return auctionHouseNeutral
	}
	if motion := s.findCreatureMotion(auctioneerGUID); motion != nil {
		return s.server.auctionHouseForFaction(motion.Faction)
	}
	faction, _ := s.server.auctioneerSpawnFaction(ctx, auctioneerGUID)
	return s.server.auctionHouseForFaction(faction)
}

// auctionHouseFilter selects the auctions of one house map: every auction with two-side auctions,
// otherwise the houses other than 2 and 6 share the neutral map (GetAuctionsMapByHouseId, AuctionHouseMgr.cpp:76-87).
func (s *Server) auctionHouseFilter(houseID uint32) string {
	switch {
	case s.Config.AllowTwoSideInteractionAuction:
		return "1 = 1"
	case houseID == auctionHouseAlliance, houseID == auctionHouseHorde:
		return fmt.Sprintf("ah.houseid = %d", houseID)
	}
	return fmt.Sprintf("ah.houseid NOT IN (%d, %d)", auctionHouseAlliance, auctionHouseHorde)
}

// fireAuctionEvent dispatches one auction server event (26-29) with the
// prologue gates of ServerHooks.cpp: the owner must be online and the item
// must resolve. Handlers receive the Lua player and item objects.
func (s *Server) fireAuctionEvent(ctx context.Context, event int, a auctionRecord) {
	if s.Features == nil || s.Features.Scripts == nil {
		return
	}
	ownerSession := s.findSessionByGUID(a.Owner)
	if ownerSession == nil {
		return
	}
	owner := ownerSession.luaPlayer()
	if owner == nil {
		return
	}
	item := ownerSession.sessionLuaItem(ctx, a.ItemGUID)
	if item == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerServerEvent(ctx, event, a.ID, owner, item, uint32(a.ExpireTime), a.Buyout, a.StartBid, a.Bid, uint32(a.Bidder))
}

// loadAuctions mirrors AuctionHouseMgr::LoadAuctionItems/LoadAuctions
// (AuctionHouseMgr.cpp:302-405): auctions with an unknown house or without a
// known item are deleted, and new auction ids continue after the highest one.
func (s *Server) loadAuctions(ctx context.Context) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	s.auctionMu.Lock()
	defer s.auctionMu.Unlock()
	changes, houses, templates := &auctionChanges{}, make(map[uint32]bool), make(map[uint32]bool)
	auctions := s.scanAuctions(ctx, "1 = 1")
	for _, a := range auctions {
		s.auctionNextID = max(s.auctionNextID, a.ID+1)
		valid, known := houses[a.HouseID]
		if !known {
			_, valid = s.auctionHouseRates(a.HouseID)
			valid = valid || s.Data == nil
			houses[a.HouseID] = valid
		}
		if !valid {
			if s.Logger != nil {
				s.Logger.Error("auction has invalid house id", "auction", a.ID, "house", a.HouseID)
			}
			changes.deleteAuction(a.ID)
			continue
		}
		if a.HasItem {
			if valid, known = templates[a.ItemEntry]; !known {
				var entry uint32
				valid = s.WorldStore == nil || s.WorldStore.DB == nil || s.WorldStore.DB.QueryRowContext(ctx, "SELECT entry FROM item_template WHERE entry = ?", a.ItemEntry).Scan(&entry) != sql.ErrNoRows
				templates[a.ItemEntry] = valid
			}
		}
		if !a.HasItem || !valid {
			if s.Logger != nil {
				s.Logger.Error("auction has not an existing item", "auction", a.ID, "item", a.ItemGUID)
			}
			changes.deleteAuction(a.ID)
		}
	}
	if err := changes.commit(ctx, s.CharactersStore); err != nil && s.Logger != nil {
		s.Logger.Error("invalid auctions not deleted", "error", err)
	}
	s.auctionNextID = max(s.auctionNextID, 1)
	if s.Logger != nil {
		s.Logger.Info("loaded auctions", "count", len(auctions)-len(changes.statements)/2)
	}
}

// generateAuctionID mirrors ObjectMgr::GenerateAuctionID (ObjectMgr.cpp:7346-7354); the caller holds auctionMu.
func (s *Server) generateAuctionID(ctx context.Context) uint32 {
	if s.auctionNextID == 0 {
		_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) + 1 FROM auctionhouse").Scan(&s.auctionNextID)
	}
	if s.auctionNextID >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("auction ids overflow, cannot create new auctions")
		}
		return 0
	}
	id := s.auctionNextID
	s.auctionNextID++
	return id
}

// runAuctionLoop runs the pending deposits every 250 ms, the expired
// auctions every minute and the auction house bot at its interval (World.cpp:2102-2114).
func (s *Server) runAuctionLoop(ctx context.Context) {
	ticker := time.NewTicker(auctionPendingInterval)
	defer ticker.Stop()
	last, elapsed, botElapsed := time.Now(), time.Duration(0), time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if jobTimerPassed(&elapsed, now.Sub(last), auctionUpdateInterval) {
				s.updateAuctions(ctx)
			}
			if jobTimerPassed(&botElapsed, now.Sub(last), time.Duration(s.Config.AuctionBot.UpdateInterval)*time.Second) {
				s.updateAuctionBot(ctx)
			}
			last = now
			s.updatePendingAuctions(ctx)
		}
	}
}

// updateAuctions mirrors AuctionHouseObject::Update
// (AuctionHouseMgr.cpp:612-672): auctions that end before the next update are
// returned to the owner or sold to the highest bidder, in one transaction.
func (s *Server) updateAuctions(ctx context.Context) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	now := time.Now().Unix()
	s.auctionGetAllMu.Lock()
	for key, throttleTime := range s.auctionGetAllThrottle {
		if throttleTime <= now {
			delete(s.auctionGetAllThrottle, key)
		}
	}
	s.auctionGetAllMu.Unlock()
	s.auctionMu.Lock()
	changes := &auctionChanges{}
	for _, a := range s.scanAuctions(ctx, "ah.time <= ?", now+int64(auctionUpdateInterval/time.Second)) {
		if a.Bidder == 0 && a.Bid == 0 {
			s.sendAuctionExpiredMail(ctx, changes, &a)
			changes.then(func() { s.fireAuctionEvent(ctx, scripting.ServerEventAuctionExpire, a) })
		} else {
			s.sendAuctionSuccessfulMail(ctx, changes, &a)
			s.sendAuctionWonMail(ctx, changes, &a)
			changes.then(func() { s.fireAuctionEvent(ctx, scripting.ServerEventAuctionSuccessful, a) })
		}
		changes.deleteAuction(a.ID)
		changes.then(func() { s.fireAuctionEvent(ctx, scripting.ServerEventAuctionRemove, a) })
	}
	err := changes.commit(ctx, s.CharactersStore)
	s.auctionMu.Unlock()
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("expired auctions not settled", "error", err)
		}
		return
	}
	for _, f := range changes.after {
		f()
	}
}

// pendingAuctionAffordable mirrors the money check of AuctionHouseMgr::PendingAuctionAdd
// (AuctionHouseMgr.cpp:426-453): the player must afford all queued deposits.
func (s *Server) pendingAuctionAffordable(guid uint64, money, deposit uint32) bool {
	pending := s.pendingAuctions[guid]
	if pending == nil {
		return true
	}
	total := uint64(deposit)
	for _, auction := range pending.auctions {
		total += uint64(auction.deposit)
	}
	return uint64(money) >= total
}

// updatePendingAuctions mirrors AuctionHouseMgr::UpdatePendingAuctions
// (AuctionHouseMgr.cpp:505-553): once a pass adds no auction the deposits are
// charged together; unpaid auctions expire at once.
func (s *Server) updatePendingAuctions(ctx context.Context) {
	s.auctionMu.Lock()
	if len(s.pendingAuctions) == 0 {
		s.auctionMu.Unlock()
		return
	}
	changes, now := &auctionChanges{}, time.Now().Unix()
	var settled []uint64
	for guid, pending := range s.pendingAuctions {
		owner, unpaid := s.findSessionByGUID(guid), pending.auctions
		if owner != nil && owner.player != nil {
			if len(pending.auctions) != pending.seen {
				pending.seen = len(pending.auctions)
				continue
			}
			total, paid := uint32(0), 0
			for paid < len(unpaid) && uint64(owner.player.Money) >= uint64(total)+uint64(unpaid[paid].deposit) {
				total += unpaid[paid].deposit
				paid++
			}
			unpaid = unpaid[paid:]
			if total != 0 {
				owner.chargeAuctionMoney(ctx, changes, total)
			}
		} else if s.Logger != nil {
			s.Logger.Warn("auction owner was offline, unable to retrieve deposit", "guid", guid)
		}
		for _, auction := range unpaid {
			changes.exec("UPDATE auctionhouse SET time = ? WHERE id = ?", now, auction.id)
		}
		settled = append(settled, guid)
	}
	changes.saved = func() {
		for _, guid := range settled {
			delete(s.pendingAuctions, guid)
		}
	}
	err := changes.commit(ctx, s.CharactersStore)
	s.auctionMu.Unlock()
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("auction deposits not saved", "error", err)
		}
		return
	}
	for _, f := range changes.after {
		f()
	}
}

// deleteAuction mirrors AuctionEntry::DeleteFromDB (AuctionHouseMgr.cpp:886-896).
func (c *auctionChanges) deleteAuction(auctionID uint32) {
	c.add("CHAR_DEL_AUCTION", auctionID)
	c.add("CHAR_DEL_AUCTION_BIDDERS", auctionID)
}

// deleteItem mirrors Item::SaveToDB of a removed item (Item.cpp:404-425).
func (c *auctionChanges) deleteItem(a *auctionRecord) {
	c.add("CHAR_DEL_ITEM_INSTANCE", a.ItemGUID)
	if a.ItemFlags&itemInstanceFlagWrapped != 0 {
		c.add("CHAR_DEL_GIFT", a.ItemGUID)
	}
}

// addAuctionMail mirrors MailDraft::SendMailTo for an auction sender
// (Mail.cpp:181-289): the sender is the auction's house, and a mail without
// item and money expires after the mail delivery delay.
func (s *Server) addAuctionMail(ctx context.Context, changes *auctionChanges, a *auctionRecord, receiver uint64, response uint32, body string, money uint32, withItem bool, deliverDelay int64) {
	mailID, now := s.generateMailID(), time.Now().Unix()
	deliverTime := now + deliverDelay
	expireTime := deliverTime + 30*86400
	if !withItem && money == 0 {
		expireTime = deliverTime + int64(s.Config.MailDeliveryDelay)
	}
	changes.add("CHAR_INS_MAIL", mailID, mailAuctionType, mailStationeryAuction, 0, a.HouseID, receiver, auctionMailSubject(a, response), body, withItem, expireTime, deliverTime, money, 0, 4)
	if withItem {
		changes.add("CHAR_INS_MAIL_ITEM", mailID, a.ItemGUID, receiver)
	}
	changes.then(func() {
		target := s.findSessionByGUID(receiver)
		if target == nil {
			return
		}
		target.loadMailState(ctx)
		if deliverDelay <= 0 {
			target.sendNewMailNotification(ctx)
		}
	})
}

// sendAuctionWonMail mirrors AuctionHouseMgr::SendAuctionWonMail (AuctionHouseMgr.cpp:121-188).
func (s *Server) sendAuctionWonMail(ctx context.Context, changes *auctionChanges, a *auctionRecord) {
	if !a.HasItem {
		return
	}
	bidderName, bidderAccount := s.auctionCharacter(ctx, a.Bidder)
	if a.Flags&auctionFlagGMLogBuyer != 0 {
		ownerName, ownerAccount := s.auctionCharacter(ctx, a.Owner)
		if bidderName == "" {
			bidderName = s.trinityString(ctx, langUnknown)
		}
		if ownerName == "" {
			ownerName = s.trinityString(ctx, langUnknown)
		}
		s.logGMTrade(fmt.Sprintf("GM %s (Account: %d) won item in auction: %s (Entry: %d Count: %d) and pay money: %d. Original owner %s (Account: %d)",
			bidderName, bidderAccount, s.auctionItemName(ctx, a.ItemEntry), a.ItemEntry, a.ItemCount, a.Bid, ownerName, ownerAccount))
	}
	if bidderAccount == 0 || s.auctionBot.owns(a.Bidder) {
		changes.deleteItem(a)
		return
	}
	changes.add("CHAR_UPD_ITEM_OWNER", a.Bidder, a.ItemGUID)
	changes.add("CHAR_UPD_GIFT_OWNER", a.Bidder, a.ItemGUID)
	houseID, auctionID, bidder, itemEntry := a.HouseID, a.ID, a.Bidder, a.ItemEntry
	changes.then(func() {
		if target := s.findSessionByGUID(bidder); target != nil {
			target.sendAuctionBidderNotification(houseID, auctionID, bidder, 0, 0, itemEntry)
			target.updateAchievementCriteria(criteriaTypeWonAuctions, 0, 1)
		}
	})
	s.addAuctionMail(ctx, changes, a, a.Bidder, auctionWon, fmt.Sprintf("%X:%d:%d", a.Owner, a.Bid, a.Buyout), 0, true, 0)
}

// sendAuctionSalePendingMail mirrors AuctionHouseMgr::SendAuctionSalePendingMail (AuctionHouseMgr.cpp:190-209).
func (s *Server) sendAuctionSalePendingMail(ctx context.Context, changes *auctionChanges, a *auctionRecord) {
	if _, account := s.auctionCharacter(ctx, a.Owner); account == 0 || s.auctionBot.owns(a.Owner) {
		return
	}
	delay := int64(s.Config.MailDeliveryDelay)
	body := fmt.Sprintf("%X:%d:%d:%d:%d:%d:%d", a.Bidder, a.Bid, a.Buyout, a.Deposit, s.auctionCut(a), delay, protocol.PackTime(time.Now().Add(time.Duration(delay)*time.Second)))
	s.addAuctionMail(ctx, changes, a, a.Owner, auctionSalePending, body, 0, false, 0)
}

// sendAuctionSuccessfulMail mirrors AuctionHouseMgr::SendAuctionSuccessfulMail (AuctionHouseMgr.cpp:212-236).
func (s *Server) sendAuctionSuccessfulMail(ctx context.Context, changes *auctionChanges, a *auctionRecord) {
	if _, account := s.auctionCharacter(ctx, a.Owner); account == 0 || s.auctionBot.owns(a.Owner) {
		return
	}
	cut := s.auctionCut(a)
	profit := a.Bid + a.Deposit - cut
	owner, auctionID, bid, itemEntry := a.Owner, a.ID, a.Bid, a.ItemEntry
	changes.then(func() {
		if target := s.findSessionByGUID(owner); target != nil {
			target.updateAchievementCriteria(criteriaTypeGoldEarnedAuctions, 0, profit)
			target.setAchievementCriteria(criteriaTypeHighestAuctionSold, 0, bid)
			target.sendAuctionOwnerNotification(auctionID, bid, itemEntry)
		}
	})
	s.addAuctionMail(ctx, changes, a, a.Owner, auctionSuccessful, fmt.Sprintf("%X:%d:%d:%d:%d", a.Bidder, a.Bid, a.Buyout, a.Deposit, cut), profit, false, int64(s.Config.MailDeliveryDelay))
}

// sendAuctionExpiredMail mirrors AuctionHouseMgr::SendAuctionExpiredMail (AuctionHouseMgr.cpp:239-265).
func (s *Server) sendAuctionExpiredMail(ctx context.Context, changes *auctionChanges, a *auctionRecord) {
	if !a.HasItem {
		return
	}
	if _, account := s.auctionCharacter(ctx, a.Owner); account == 0 || s.auctionBot.owns(a.Owner) {
		changes.deleteItem(a)
		return
	}
	owner, auctionID, bid, itemEntry := a.Owner, a.ID, a.Bid, a.ItemEntry
	changes.then(func() {
		if target := s.findSessionByGUID(owner); target != nil {
			target.sendAuctionOwnerNotification(auctionID, bid, itemEntry)
		}
	})
	s.addAuctionMail(ctx, changes, a, a.Owner, auctionExpired, "", 0, true, 0)
}

// sendAuctionOutbiddedMail mirrors AuctionHouseMgr::SendAuctionOutbiddedMail (AuctionHouseMgr.cpp:268-287); the record still holds the old bid.
func (s *Server) sendAuctionOutbiddedMail(ctx context.Context, changes *auctionChanges, a *auctionRecord, newPrice uint32, newBidder uint64) {
	if _, account := s.auctionCharacter(ctx, a.Bidder); account == 0 || s.auctionBot.owns(a.Bidder) {
		return
	}
	houseID, auctionID, oldBidder, outBid, itemEntry := a.HouseID, a.ID, a.Bidder, auctionOutBid(a.Bid), a.ItemEntry
	changes.then(func() {
		if target := s.findSessionByGUID(oldBidder); target != nil {
			target.sendAuctionBidderNotification(houseID, auctionID, newBidder, newPrice, outBid, itemEntry)
		}
	})
	s.addAuctionMail(ctx, changes, a, a.Bidder, auctionOutbidded, "", a.Bid, false, 0)
}

func (s *Server) logGMTrade(message string) {
	if s.Logger != nil {
		s.Logger.Info(message, "log", "commands.gm")
	}
}

func (s *Server) auctionItemName(ctx context.Context, entry uint32) (name string) {
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(name, '') FROM item_template WHERE entry = ?", entry).Scan(&name)
	}
	return name
}

// sendAuctionHelloPacket ports WorldSession::SendAuctionHello
// (AuctionHouseHandler.cpp:59-75): below "LevelReq.Auction" only the
// LANG_AUCTION_REQ notification is sent.
func (s *session) sendAuctionHelloPacket(ctx context.Context, guid uint64) {
	if s.player == nil || s.server == nil {
		return
	}
	if uint32(s.player.Level) < s.server.Config.AuctionLevelReq {
		s.sendNotification(s.server.trinityString(ctx, langAuctionReq, s.server.Config.AuctionLevelReq))
		return
	}
	houseID := s.auctionHouseForAuctioneer(ctx, guid)
	if _, found := s.server.auctionHouseRates(houseID); !found {
		return
	}
	packet := protocol.NewBuffer(13)
	packet.WriteU64(guid)
	packet.WriteU32(houseID)
	packet.WriteU8(1) // Enabled
	_ = s.write(uint16(protocol.OpcodeMSG_AUCTION_HELLO), packet.Bytes(), true)
}

func (s *session) handleAuctionHello(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	guid, err := protocol.NewReader(payload).ReadU64()
	if err != nil {
		return true // truncation: drop, never close (WorldSession.cpp:427-432)
	}
	if !s.canInteractWithNPC(ctx, guid, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	s.sendAuctionHelloPacket(ctx, guid)
	s.debug("auction hello handled", "account", s.accountName, "auctioneer", guid)
	return true
}

// auctionSearchName is the listed name BuildListAuctionItems searches: the
// template name plus the random suffix (AuctionHouseMgr.cpp:776-815).
func (s *Server) auctionSearchName(name string, randomProperty int32) string {
	if name == "" || randomProperty == 0 || s.Data == nil {
		return name
	}
	suffix, found := "", false
	if randomProperty < 0 {
		entry, ok, err := s.Data.ItemRandomSuffix(uint32(-randomProperty))
		suffix, found = entry.Name, ok && err == nil
	} else {
		entry, ok, err := s.Data.ItemRandomProperties(uint32(randomProperty))
		suffix, found = entry.Name, ok && err == nil
	}
	if !found {
		return name
	}
	return name + " " + suffix
}

// auctionLocalItemName is the item name of the session locale, or the given one (ObjectMgr::GetLocaleString).
func (s *session) auctionLocalItemName(ctx context.Context, entry uint32, name string) string {
	if name == "" || s.locale == 0 || int(s.locale) >= len(localeNames) {
		return name
	}
	var local sql.NullString
	if s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Name FROM item_template_locale WHERE ID = ? AND locale = ?", entry, localeNames[s.locale]).Scan(&local) == nil && local.String != "" {
		return local.String
	}
	return name
}

func (s *session) handleAuctionListItems(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// AuctionHouseHandler.cpp:747-761 — the whole packet is read before the
	// NPC check; any short read drops the packet without a result.
	reader := protocol.NewReader(payload)
	auctioneer, err := reader.ReadU64()
	if err != nil {
		return true
	}
	listFrom, err := reader.ReadU32()
	if err != nil {
		return true
	}
	searchedName, err := reader.ReadCString()
	if err != nil {
		return true
	}
	var levelMin, levelMax, usable, getAll, unkCnt uint8
	var auctionSlotID, auctionMainCategory, auctionSubCategory, quality uint32
	for _, field := range []*uint8{&levelMin, &levelMax} {
		if *field, err = reader.ReadU8(); err != nil {
			return true
		}
	}
	for _, field := range []*uint32{&auctionSlotID, &auctionMainCategory, &auctionSubCategory, &quality} {
		if *field, err = reader.ReadU32(); err != nil {
			return true
		}
	}
	for _, field := range []*uint8{&usable, &getAll, &unkCnt} {
		if *field, err = reader.ReadU8(); err != nil {
			return true
		}
	}
	for i := 0; i < int(unkCnt)*2; i++ {
		if _, err = reader.ReadU8(); err != nil {
			return true
		}
	}
	if !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	if s.server.CharactersStore.DB == nil || s.server.WorldStore.DB == nil || !utf8.ValidString(searchedName) {
		return true
	}
	houseID, now, cfg := s.auctionHouseForAuctioneer(ctx, auctioneer), time.Now().Unix(), s.server.Config
	live := s.server.auctionHouseFilter(houseID) + " AND ah.time >= ? AND ii.guid IS NOT NULL"

	// BuildListAuctionItems (AuctionHouseMgr.cpp:711-735): a getAll request
	// lists the whole house once per Auction.GetAllScanDelay; 0 disables it.
	if getAll != 0 && cfg.AuctionGetAllDelay != 0 {
		key := auctionScanKey{houseID, s.playerGUID}
		s.server.auctionGetAllMu.Lock()
		allowed := s.server.auctionGetAllThrottle[key] <= now
		if allowed {
			s.server.auctionGetAllThrottle[key] = now + int64(cfg.AuctionGetAllDelay)
		}
		s.server.auctionGetAllMu.Unlock()
		if allowed {
			auctions := s.server.scanAuctions(ctx, live, now)
			auctions = auctions[:min(len(auctions), maxGetAllReturn)]
			s.sendAuctionList(ctx, uint16(protocol.OpcodeSMSG_AUCTION_LIST_RESULT), auctions, uint32(len(auctions)), uint32(cfg.AuctionSearchDelay))
			return true
		}
	}

	// AuctionHouseObject::BuildListAuctionItems (AuctionHouseMgr.cpp:737-835):
	// the template filters pick the entries, then the live auctions are walked
	// in id order. A zero min level turns the whole level filter off.
	whereClauses := []string{"1 = 1"}
	var args []interface{}
	filter := func(clause string, values ...interface{}) {
		whereClauses, args = append(whereClauses, clause), append(args, values...)
	}
	if auctionMainCategory != 0xFFFFFFFF {
		filter("class = ?", auctionMainCategory)
	}
	if auctionSubCategory != 0xFFFFFFFF {
		filter("subclass = ?", auctionSubCategory)
	}
	if auctionSlotID != 0xFFFFFFFF {
		filter("(InventoryType = ? OR (? = 5 AND InventoryType = 20))", auctionSlotID, auctionSlotID)
	}
	if quality != 0xFFFFFFFF {
		filter("Quality = ?", quality)
	}
	if levelMin > 0 {
		filter("RequiredLevel >= ?", levelMin)
		if levelMax > 0 {
			filter("RequiredLevel <= ?", levelMax)
		}
	}
	if usable != 0 {
		filter("RequiredLevel <= ?", s.player.Level)
	}
	names := make(map[uint32]string)
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT entry, COALESCE(name, '') FROM item_template WHERE "+strings.Join(whereClauses, " AND "), args...)
	if err != nil {
		return true
	}
	for rows.Next() {
		var entry uint32
		var name string
		if rows.Scan(&entry, &name) == nil {
			names[entry] = name
		}
	}
	rows.Close()
	usableEntries, localNames := make(map[uint32]bool), make(map[uint32]string)
	search := strings.ToLower(searchedName)
	var auctions []auctionRecord
	var totalCount uint32
	for _, auction := range s.server.scanAuctions(ctx, live, now) {
		name, matches := names[auction.ItemEntry]
		if !matches {
			continue
		}
		if usable != 0 {
			canUse, known := usableEntries[auction.ItemEntry]
			if !known {
				canUse = s.player.Health != 0 && s.canUseItemTemplate(ctx, auction.ItemEntry)
				usableEntries[auction.ItemEntry] = canUse
			}
			if !canUse {
				continue
			}
		}
		if search != "" {
			localName, known := localNames[auction.ItemEntry]
			if !known {
				localName = s.auctionLocalItemName(ctx, auction.ItemEntry, name)
				localNames[auction.ItemEntry] = localName
			}
			if localName == "" || !strings.Contains(strings.ToLower(s.server.auctionSearchName(localName, auction.RandomPropID)), search) {
				continue
			}
		}
		if len(auctions) < 50 && totalCount >= listFrom {
			auctions = append(auctions, auction)
		}
		totalCount++
	}
	s.sendAuctionList(ctx, uint16(protocol.OpcodeSMSG_AUCTION_LIST_RESULT), auctions, totalCount, uint32(cfg.AuctionSearchDelay))
	return true
}

func (s *session) handleAuctionSellItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	auctioneer, err := reader.ReadU64()
	if err != nil {
		return true // truncation: drop, never close
	}
	itemCount, err := reader.ReadU32()
	if err != nil {
		return true
	}
	sellFail := func(result uint32) bool {
		s.sendAuctionCommandResult(0, auctionSellItem, result)
		return true
	}
	if itemCount > maxAuctionItems {
		return sellFail(errAuctionDatabaseError)
	}
	itemGUIDs := make([]int64, 0, itemCount)
	stackCounts := make([]uint32, 0, itemCount)
	for i := uint32(0); i < itemCount; i++ {
		rawItemGUID, rerr := reader.ReadU64()
		if rerr != nil {
			return true
		}
		itemGUID := int64(rawItemGUID & 0xFFFFFFFF)
		if itemGUID == 0 {
			itemGUID = int64(rawItemGUID)
		}
		stackCount, rerr := reader.ReadU32()
		// AuctionHouseHandler.cpp:144-150: a zero guid, a zero count, or a
		// count above 1000 is silently dropped.
		if rerr != nil || itemGUID == 0 || stackCount == 0 || stackCount > 1000 {
			return true
		}
		itemGUIDs = append(itemGUIDs, itemGUID)
		stackCounts = append(stackCounts, stackCount)
	}
	var bid, buyout, etime uint32 // etime in minutes
	for _, field := range []*uint32{&bid, &buyout, &etime} {
		if *field, err = reader.ReadU32(); err != nil {
			return true
		}
	}
	if bid == 0 || etime == 0 {
		return true
	}
	if bid > maxMoneyAmount || buyout > maxMoneyAmount {
		return sellFail(errAuctionDatabaseError)
	}
	// The NPC check follows the money gate (AuctionHouseHandler.cpp:164-177).
	if !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	house, found := s.server.auctionHouseRates(s.auctionHouseForAuctioneer(ctx, auctioneer))
	if !found || etime != 720 && etime != 1440 && etime != 2880 {
		return true
	}
	s.removeFakeDeath()
	cdb := s.server.CharactersStore.DB
	if cdb == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	var itemEntry int64
	var finalCount uint32
	var tmplFlags int64
	// Item::CloneItem (Item.cpp:1027-1042) clones items[0]: creator and
	// gift-creator GUIDs, flags, and the random property id travel with it.
	var cloneCreatorGUID, cloneGiftCreatorGUID int64
	var cloneRandPropID int32
	var cloneSrcFlags int64
	itemCounts := make([]int64, len(itemGUIDs))
	for j, itemGUID := range itemGUIDs {
		var entry, have, flags, duration, creatorGUID, giftCreatorGUID, randPropID int64
		if cdb.QueryRowContext(ctx, "SELECT itemEntry, count, flags, duration, COALESCE(creatorGuid, 0), COALESCE(giftCreatorGuid, 0), COALESCE(randomPropertyId, 0) FROM item_instance WHERE guid = ? AND owner_guid = ? LIMIT 1", itemGUID, s.playerGUID).Scan(&entry, &have, &flags, &duration, &creatorGUID, &giftCreatorGUID, &randPropID) != nil {
			return sellFail(errAuctionItemNotFound)
		}
		if j == 0 {
			itemEntry = entry
			cloneCreatorGUID = creatorGUID
			cloneGiftCreatorGUID = giftCreatorGUID
			cloneRandPropID = int32(randPropID)
			cloneSrcFlags = flags
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&tmplFlags)
		}
		var listed int
		alreadyListed := cdb.QueryRowContext(ctx, "SELECT 1 FROM auctionhouse WHERE itemguid = ? LIMIT 1", itemGUID).Scan(&listed) == nil
		// AuctionHouseHandler.cpp:207-212: an already-listed, untradable,
		// non-empty-bag, conjured (0x2) or temporary item, a short stack or a
		// mixed entry answers ERR_AUCTION_DATABASE_ERROR.
		if alreadyListed || flags&1 != 0 || !s.itemCanBeTradedCommonLegs(ctx, uint64(itemGUID)) || s.itemIsNonemptyBag(ctx, uint64(itemGUID)) || tmplFlags&2 != 0 || duration != 0 || have < int64(stackCounts[j]) || entry != itemEntry {
			return sellFail(errAuctionDatabaseError)
		}
		itemCounts[j] = have
		finalCount += stackCounts[j]
	}
	if finalCount == 0 {
		return sellFail(errAuctionDatabaseError)
	}
	seenGUID := make(map[int64]struct{}, len(itemGUIDs))
	for _, itemGUID := range itemGUIDs {
		if _, dup := seenGUID[itemGUID]; dup {
			return sellFail(errAuctionDatabaseError)
		}
		seenGUID[itemGUID] = struct{}{}
	}
	// ItemTemplate::GetMaxStackSize (ItemTemplate.h:686-689): a stackable of
	// 2147483647 or <= 0 means effectively uncapped.
	var maxStack, sellPrice int64 = 1, 0
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1), COALESCE(SellPrice, 0) FROM item_template WHERE entry = ?", itemEntry).Scan(&maxStack, &sellPrice)
	if maxStack == 2147483647 || maxStack <= 0 {
		maxStack = 0x7FFFFFFF - 1
	}
	if maxStack < int64(finalCount) {
		return sellFail(errAuctionDatabaseError)
	}
	deposit := auctionDeposit(sellPrice, house.DepositRate, etime/720, finalCount, s.server.Config.AuctionDepositRate)
	if s.player.Money < deposit {
		return sellFail(errAuctionNotEnoughMoney)
	}
	// AuctionHouseHandler.cpp:264-294: the stored house is the one of the
	// auctioneer's spawn template, and an auctioneer without spawn data fails.
	houseID := auctionHouseNeutral
	if !s.server.Config.AllowTwoSideInteractionAuction {
		faction, spawned := s.server.auctioneerSpawnFaction(ctx, auctioneer)
		if !spawned {
			if s.server.Logger != nil {
				s.server.Logger.Error("data for auctioneer not found", "auctioneer", auctioneer)
			}
			return sellFail(errAuctionDatabaseError)
		}
		houseID = s.server.auctionHouseForFaction(faction)
	}
	// A single item sold whole moves onto the auction; otherwise the stacks
	// become one cloned item (AuctionHouseHandler.cpp:296-425).
	whole := itemCount == 1 && itemCounts[0] == int64(stackCounts[0])
	auctionItemGUID := itemGUIDs[0]
	if !whole {
		if auctionItemGUID = int64(s.server.generateItemGUID()); auctionItemGUID <= 0 {
			return sellFail(errAuctionDatabaseError)
		}
	}
	if s.commandAllowed(ctx, permissionLogGMTrade) {
		s.server.logGMTrade(fmt.Sprintf("GM %s (Account: %d) create auction: %s (Entry: %d Count: %d)", s.player.Name, s.accountID, s.server.auctionItemName(ctx, uint32(itemEntry)), itemEntry, finalCount))
	}
	expire := time.Now().Unix() + int64(uint32(float32(etime*60)*float32(s.server.Config.AuctionTimeRate)))
	s.changeAuctions(ctx, auctionSellItem, func(changes *auctionChanges) bool {
		auctionID := s.server.generateAuctionID(ctx)
		if auctionID == 0 {
			return !sellFail(errAuctionDatabaseError)
		}
		if !s.server.pendingAuctionAffordable(s.playerGUID, s.player.Money, deposit) {
			s.sendAuctionCommandResult(auctionID, auctionSellItem, errAuctionNotEnoughMoney)
			return false
		}
		if whole {
			// Player::MoveItemFromInventory (Player.cpp:12586-12597) clears the refund state.
			changes.add("CHAR_DEL_CHAR_INVENTORY_BY_ITEM", auctionItemGUID)
			changes.exec("UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), auctionItemGUID)
			changes.add("CHAR_DEL_ITEM_REFUND_INSTANCE", auctionItemGUID)
		} else {
			// Item::CloneItem (Item.cpp:1027-1042) starts from the template's
			// charges and durability and re-applies the random property.
			_, cloneCharges, cloneDurability := s.server.itemTemplateCreateSeed(ctx, uint32(itemEntry))
			cloneEnchantments := s.server.randomPropertyEnchantments(cloneRandPropID)
			if cloneEnchantments == "" {
				cloneRandPropID = 0
				cloneEnchantments = strings.Repeat("0 ", 36)
			}
			cloneFlags := cloneSrcFlags &^ int64(itemInstanceFlagRefundable|itemInstanceFlagBOPTradeable)
			changes.add("CHAR_REP_ITEM_INSTANCE", itemEntry, s.playerGUID, cloneCreatorGUID, cloneGiftCreatorGUID, finalCount, 0, cloneCharges, cloneFlags, cloneEnchantments, cloneRandPropID, cloneDurability, 0, "", auctionItemGUID)
			for j, itemGUID := range itemGUIDs {
				if itemCounts[j] == int64(stackCounts[j]) {
					changes.add("CHAR_DEL_CHAR_INVENTORY_BY_ITEM", itemGUID)
					changes.add("CHAR_DEL_ITEM_INSTANCE", itemGUID)
					changes.add("CHAR_DEL_ITEM_REFUND_INSTANCE", itemGUID)
				} else {
					changes.exec("UPDATE item_instance SET count = count - ? WHERE guid = ?", stackCounts[j], itemGUID)
				}
			}
		}
		changes.add("CHAR_INS_AUCTION", auctionID, houseID, auctionItemGUID, s.playerGUID, buyout, expire, 0, 0, bid, deposit, 0)
		changes.saved = func() {
			if s.server.pendingAuctions == nil {
				s.server.pendingAuctions = make(map[uint64]*pendingAuctions)
			}
			pending := s.server.pendingAuctions[s.playerGUID]
			if pending == nil {
				pending = &pendingAuctions{}
				s.server.pendingAuctions[s.playerGUID] = pending
			}
			pending.auctions = append(pending.auctions, pendingAuction{auctionID, deposit})
		}
		changes.then(func() {
			s.server.fireAuctionEvent(ctx, scripting.ServerEventAuctionAdd, auctionRecord{ID: auctionID, Owner: s.playerGUID, ItemGUID: uint64(auctionItemGUID), ExpireTime: expire, Buyout: buyout, StartBid: bid})
			for j, itemGUID := range itemGUIDs {
				if itemCounts[j] == int64(stackCounts[j]) {
					s.despawnItem(uint64(itemGUID))
				}
				s.adjustQuestItemCount(ctx, uint32(itemEntry), stackCounts[j], false)
			}
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			s.sendAuctionCommandResult(auctionID, auctionSellItem, errAuctionOK)
			s.updateAchievementCriteria(criteriaTypeCreateAuction, 0, 1)
			s.debug("auction created", "account", s.accountName, "auction_id", auctionID, "item", itemEntry, "deposit", deposit)
		})
		return true
	})
	return true
}

func (s *session) handleAuctionPlaceBid(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	auctioneer, err := reader.ReadU64()
	if err != nil {
		return true // truncation: drop, never close
	}
	auctionID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	price, err := reader.ReadU32()
	if err != nil || auctionID == 0 || price == 0 {
		return true
	}
	if !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	if s.server.CharactersStore.DB == nil {
		return true
	}
	houseID := s.auctionHouseForAuctioneer(ctx, auctioneer)
	logGMTrade := s.commandAllowed(ctx, permissionLogGMTrade)
	s.changeAuctions(ctx, auctionPlaceBid, func(changes *auctionChanges) bool {
		found := s.server.scanAuctions(ctx, "ah.id = ? AND "+s.server.auctionHouseFilter(houseID), auctionID)
		if len(found) == 0 || found[0].Owner == s.playerGUID {
			s.sendAuctionCommandResult(0, auctionPlaceBid, errAuctionCantBidOwn)
			return false
		}
		a := found[0]
		// AuctionHouseHandler.cpp:462-470: the player's other characters cannot bid either.
		if s.server.findSessionByGUID(a.Owner) == nil {
			if _, account := s.server.auctionCharacter(ctx, a.Owner); account == s.accountID {
				s.sendAuctionCommandResult(0, auctionPlaceBid, errAuctionCantBidOwn)
				return false
			}
		}
		// The client tests the price limits and the money, so a miss is dropped
		// silently (AuctionHouseHandler.cpp:473-489).
		buyout := a.Buyout != 0 && price >= a.Buyout
		if price <= a.Bid || price < a.StartBid || !buyout && price < a.Bid+auctionOutBid(a.Bid) || s.player.Money < price {
			return false
		}
		newBid, cost := price, price
		if buyout {
			newBid, cost = a.Buyout, a.Buyout
		}
		if a.Bidder == s.playerGUID {
			cost -= a.Bid
		} else if a.Bidder != 0 {
			s.server.sendAuctionOutbiddedMail(ctx, changes, &a, newBid, s.playerGUID)
		}
		s.chargeAuctionMoney(ctx, changes, cost)
		a.Bidder, a.Bid = s.playerGUID, newBid
		if a.Flags &^= auctionFlagGMLogBuyer; logGMTrade {
			a.Flags |= auctionFlagGMLogBuyer
		}
		changes.then(func() { s.setAchievementCriteria(criteriaTypeHighestAuctionBid, 0, newBid) })
		if !buyout {
			changes.add("CHAR_UPD_AUCTION_BID", a.Bidder, a.Bid, a.Flags, a.ID)
			changes.add("CHAR_INS_AUCTION_BIDDERS", a.ID, a.Bidder)
		} else {
			s.server.sendAuctionSalePendingMail(ctx, changes, &a)
			s.server.sendAuctionSuccessfulMail(ctx, changes, &a)
			s.server.sendAuctionWonMail(ctx, changes, &a)
			changes.deleteAuction(a.ID)
		}
		changes.then(func() {
			s.sendAuctionCommandResult(a.ID, auctionPlaceBid, errAuctionOK)
			if buyout {
				s.server.fireAuctionEvent(ctx, scripting.ServerEventAuctionRemove, a)
			}
			s.debug("auction bid placed", "account", s.accountName, "auction_id", a.ID, "price", newBid)
		})
		return true
	})
	return true
}

func (s *session) handleAuctionListOwnerItems(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	auctioneer, err := protocol.NewReader(payload).ReadU64()
	if err != nil || !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	if s.server.CharactersStore.DB == nil {
		return true
	}
	auctions := s.server.scanAuctions(ctx, "ah.itemowner = ? AND "+s.server.auctionHouseFilter(s.auctionHouseForAuctioneer(ctx, auctioneer)), s.playerGUID)
	s.sendAuctionList(ctx, uint16(protocol.OpcodeSMSG_AUCTION_OWNER_LIST_RESULT), auctions, uint32(len(auctions)), 0)
	return true
}

func (s *session) handleAuctionListBidderItems(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 16 {
		return true
	}
	reader := protocol.NewReader(payload)
	auctioneer, _ := reader.ReadU64()
	_, _ = reader.ReadU32() // listFrom, unused
	outbiddedCount, _ := reader.ReadU32()
	// AuctionHouseHandler.cpp:659-663: a bad packet size zeroes the count.
	if int64(outbiddedCount)*4 != int64(len(payload))-16 {
		outbiddedCount = 0
	}
	if !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	if s.server.CharactersStore.DB == nil {
		return true
	}
	house := s.server.auctionHouseFilter(s.auctionHouseForAuctioneer(ctx, auctioneer))
	var auctions []auctionRecord
	for i := uint32(0); i < outbiddedCount; i++ {
		auctionID, _ := reader.ReadU32()
		for _, a := range s.server.scanAuctions(ctx, "ah.id = ? AND "+house, auctionID) {
			if a.HasItem {
				auctions = append(auctions, a)
			}
		}
	}
	auctions = append(auctions, s.server.scanAuctions(ctx, "ah.id IN (SELECT id FROM auctionbidders WHERE bidderguid = ?) AND "+house, s.playerGUID)...)
	s.sendAuctionList(ctx, uint16(protocol.OpcodeSMSG_AUCTION_BIDDER_LIST_RESULT), auctions, uint32(len(auctions)), 300)
	return true
}

func (s *session) handleAuctionRemoveItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	auctioneer, err := reader.ReadU64()
	if err != nil {
		return true // truncation: drop, never close
	}
	auctionID, err := reader.ReadU32()
	if err != nil || !s.canInteractWithNPC(ctx, auctioneer, uint64(unitNPCFlagAuctioneer)) {
		return true
	}
	s.removeFakeDeath()
	if s.server.CharactersStore.DB == nil {
		return true
	}
	houseID := s.auctionHouseForAuctioneer(ctx, auctioneer)
	s.changeAuctions(ctx, auctionCancel, func(changes *auctionChanges) bool {
		found := s.server.scanAuctions(ctx, "ah.id = ? AND "+s.server.auctionHouseFilter(houseID), auctionID)
		if len(found) == 0 || found[0].Owner != s.playerGUID || !found[0].HasItem {
			s.sendAuctionCommandResult(0, auctionCancel, errAuctionDatabaseError)
			return false
		}
		a := found[0]
		// AuctionHouseHandler.cpp:599-610: with a bidder the seller pays the
		// auction cut; without the money the request is dropped silently.
		if a.Bidder != 0 {
			cut := s.server.auctionCut(&a)
			if s.player.Money < cut {
				return false
			}
			if _, account := s.server.auctionCharacter(ctx, a.Bidder); account != 0 && !s.server.auctionBot.owns(a.Bidder) {
				s.server.addAuctionMail(ctx, changes, &a, a.Bidder, auctionCancelledToBidder, "", a.Bid, false, 0)
			}
			s.chargeAuctionMoney(ctx, changes, cut)
		}
		s.server.addAuctionMail(ctx, changes, &a, a.Owner, auctionCanceled, "", 0, true, 0)
		changes.deleteAuction(a.ID)
		changes.then(func() {
			s.sendAuctionCommandResult(a.ID, auctionCancel, errAuctionOK)
			s.server.fireAuctionEvent(ctx, scripting.ServerEventAuctionRemove, a)
		})
		return true
	})
	return true
}

func (s *session) sendAuctionBidderNotification(location, auctionID uint32, bidderGUID uint64, bidSum, diff, itemEntry uint32) {
	buf := protocol.NewBuffer(32)
	buf.WriteU32(location)
	buf.WriteU32(auctionID)
	buf.WriteU64(bidderGUID)
	buf.WriteU32(bidSum)
	buf.WriteU32(diff)
	buf.WriteU32(itemEntry)
	buf.WriteU32(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_AUCTION_BIDDER_NOTIFICATION), buf.Bytes(), true)
}

func (s *session) sendAuctionOwnerNotification(auctionID, bid uint32, itemEntry uint32) {
	buf := protocol.NewBuffer(32)
	buf.WriteU32(auctionID)
	buf.WriteU32(bid)
	buf.WriteU32(0)
	// C++ WorldSession::SendAuctionOwnerNotification
	// (AuctionHouseHandler.cpp:103-116): the guid slot is always zero —
	// "unk (bidder guid?)".
	buf.WriteU64(0)
	buf.WriteU32(itemEntry)
	buf.WriteU32(0)
	buf.WriteF32(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_AUCTION_OWNER_NOTIFICATION), buf.Bytes(), true)
}

// notifyMailAvailable is the Server half of the mail-arrival notify used by
// the mail sweep and send paths: the online receiver's unread count is
// refreshed and SMSG_RECEIVED_MAIL fires when something is actually waiting.
func (srv *Server) notifyMailAvailable(receiverGUID uint64) {
	if srv == nil {
		return
	}
	targetSess := srv.findSessionByGUID(receiverGUID)
	if targetSess != nil {
		targetSess.loadMailState(context.Background())
		if targetSess.unreadMails > 0 {
			targetSess.sendNewMailNotification(context.Background())
		}
	}
}

func (s *session) sendMailNotify(receiverGUID uint64) {
	if s.server == nil {
		return
	}
	s.server.notifyMailAvailable(receiverGUID)
}

// scanAuctions reads the auctions of a condition in id order, with the item
// each one sells (CHAR_SEL_AUCTIONS and CHAR_SEL_AUCTION_ITEMS).
func (s *Server) scanAuctions(ctx context.Context, where string, args ...any) []auctionRecord {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, `SELECT ah.id, ah.houseid, ah.itemguid, ah.itemowner, ah.buyoutprice, ah.time, ah.buyguid, ah.lastbid, ah.startbid, ah.deposit, ah.Flags,
		ii.guid IS NOT NULL, COALESCE(ii.itemEntry, 0), COALESCE(ii.count, 0), COALESCE(ii.randomPropertyId, 0), COALESCE(ii.flags, 0), COALESCE(ii.enchantments, ''), COALESCE(ii.charges, '')
		FROM auctionhouse AS ah LEFT JOIN item_instance AS ii ON ii.guid = ah.itemguid WHERE `+where+` ORDER BY ah.id`, args...)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("auctions not read", "error", err)
		}
		return nil
	}
	defer rows.Close()
	var auctions []auctionRecord
	for rows.Next() {
		var a auctionRecord
		if rows.Scan(&a.ID, &a.HouseID, &a.ItemGUID, &a.Owner, &a.Buyout, &a.ExpireTime, &a.Bidder, &a.Bid, &a.StartBid, &a.Deposit, &a.Flags,
			&a.HasItem, &a.ItemEntry, &a.ItemCount, &a.RandomPropID, &a.ItemFlags, &a.Enchantments, &a.Charges) == nil {
			auctions = append(auctions, a)
		}
	}
	return auctions
}

// sendAuctionList sends one of the three auction list results; auctions whose item is gone only count toward the total.
func (s *session) sendAuctionList(ctx context.Context, opcode uint16, auctions []auctionRecord, total, delay uint32) {
	count, suffixFactors := uint32(0), make(map[uint32]uint32)
	list := protocol.NewBuffer(len(auctions) * 148)
	for _, a := range auctions {
		if !a.HasItem {
			continue
		}
		var suffixFactor uint32
		if a.RandomPropID < 0 {
			factor, known := suffixFactors[a.ItemEntry]
			if !known {
				factor = s.inspectSuffixFactor(ctx, a.ItemEntry, int16(a.RandomPropID))
				suffixFactors[a.ItemEntry] = factor
			}
			suffixFactor = factor
		}
		writeAuctionInfo(list, a, suffixFactor)
		count++
	}
	packet := protocol.NewBuffer(12 + len(list.Bytes()))
	packet.WriteU32(count)
	packet.Write(list.Bytes())
	packet.WriteU32(total)
	packet.WriteU32(delay)
	_ = s.write(opcode, packet.Bytes(), true)
	s.debug("auction list sent", "account", s.accountName, "opcode", opcode, "count", count, "total", total)
}

// writeAuctionInfo mirrors AuctionEntry::BuildAuctionInfo (AuctionHouseMgr.cpp:838-870).
func writeAuctionInfo(buf *protocol.Buffer, a auctionRecord, suffixFactor uint32) {
	number := func(fields []string, index int) uint32 {
		if index >= len(fields) {
			return 0
		}
		value, _ := strconv.ParseInt(fields[index], 10, 64)
		return uint32(value)
	}
	buf.WriteU32(a.ID)
	buf.WriteU32(a.ItemEntry)
	// Seven slots of enchantment id, duration and charges.
	enchantments := strings.Fields(a.Enchantments)
	for i := 0; i < auctionListedEnchantments*3; i++ {
		buf.WriteU32(number(enchantments, i))
	}
	buf.WriteI32(a.RandomPropID)
	buf.WriteU32(suffixFactor)
	buf.WriteU32(a.ItemCount)
	buf.WriteU32(number(strings.Fields(a.Charges), 0))
	buf.WriteU32(a.ItemFlags)
	buf.WriteU64(a.Owner)
	buf.WriteU32(a.StartBid)
	minOutBid := uint32(0)
	if a.Bid > 0 {
		minOutBid = auctionOutBid(a.Bid)
	}
	buf.WriteU32(minOutBid)
	buf.WriteU32(a.Buyout)
	buf.WriteU32(uint32((a.ExpireTime - time.Now().Unix()) * 1000))
	buf.WriteU64(a.Bidder)
	buf.WriteU32(a.Bid)
}

func buildAuctionCommandResult(auctionID, action, result uint32) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU32(auctionID)
	buf.WriteU32(action)
	buf.WriteU32(result)
	return buf.Bytes()
}

// handleAuctionListPendingSales processes CMSG_AUCTION_LIST_PENDING_SALES (0x48F).
// Reference: WorldSession::HandleAuctionListPendingSales (AuctionHouseHandler.cpp:812-830):
// the auctioneer GUID is skipped without an NPC check and the answer is always a zero count.
func (s *session) handleAuctionListPendingSales(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	buf := protocol.NewBuffer(4)
	buf.WriteU32(0)
	return s.write(uint16(protocol.OpcodeSMSG_AUCTION_LIST_PENDING_SALES), buf.Bytes(), true) == nil
}
