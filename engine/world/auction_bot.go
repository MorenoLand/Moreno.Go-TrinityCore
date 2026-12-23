package world

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/config"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

const (
	auctionBotQualities                = 7
	auctionBotClasses                  = 17
	auctionBotCheckGrace               = 5
	auctionBotVendorMarkup     float32 = 1.4
	auctionBotDefaultBasePrice uint32  = 100
	itemClassRecipe            uint32  = 9
	itemClassMisc              uint32  = 15
	itemClassGlyph             uint32  = 16
	itemClassReagent           uint32  = 5
	itemClassKey               uint32  = 13
	itemSubclassJunkMount      uint32  = 5
	itemFlagHasLoot            uint32  = 0x4
	langAHBotReloadOK                  = 1157
	langAHBotStatusTitle1              = 1161
	langAHBotStatusFormat              = 1163
	langAHBotStatusItemCount           = 1164
	langAHBotStatusItemRatio           = 1165
	langAHBotStatusTitle2              = 1167
	langAHBotQualityGray               = 1168
	langAHBotItemsAmount               = 1175
	langAHBotItemsRatio                = 1176
)

var (
	auctionBotHouseIDs     = [3]uint32{auctionHouseNeutral, auctionHouseAlliance, auctionHouseHorde}
	auctionBotHouseNames   = [3]string{"Neutral", "Alliance", "Horde"}
	auctionBotQualityNames = [auctionBotQualities]string{"gray", "white", "green", "blue", "purple", "orange", "yellow"}
)

// auctionBot is the AuctionHouseBot with its configuration (AuctionHouseBot.cpp); auctionMu guards it.
type auctionBot struct {
	config        config.AuctionBotSettings
	characters    []uint64
	boost, normal uint32
	items         map[uint32]*auctionBotItem
	seller        *auctionBotSeller
	buyer         *auctionBotBuyer
	operation     int
}

// auctionBotItem is the part of an ItemTemplate the bot prices and filters by.
type auctionBotItem struct {
	entry, class, subclass, quality, flags, bonding, buyCount, lockID uint32
	itemLevel, requiredLevel, requiredSkill, inventoryType            uint32
	buyPrice, sellPrice, stackable                                    int64
	randomProperty, randomSuffix                                      int32
	duration, durability                                              int64
	charges                                                           string
}

type auctionBotSeller struct {
	pool   [auctionBotQualities][auctionBotClasses][]*auctionBotItem
	houses [3]auctionBotSellerHouse
}

// auctionBotSellerHouse is one SellerConfiguration (AuctionHouseBotSeller.h:52-126).
type auctionBotSellerHouse struct {
	amount               [auctionBotQualities][auctionBotClasses]uint32
	qualityPrice         [auctionBotQualities]uint32
	classPrice, stacking [auctionBotClasses]uint32
	minTime, maxTime     uint32
}

type auctionBotBuyer struct {
	interval int64
	eligible [3]map[uint32]*auctionBotCheck
}

type auctionBotCheck struct{ checked, seen int64 }

// auctionBotPrices sums the player auctions of one item (BuyerItemInfo, AuctionHouseBotBuyer.h:34-44).
type auctionBotPrices struct {
	bids, buyouts         uint32
	totalBid, totalBuyout float64
}

// owns mirrors AuctionBotConfig::IsBotChar (AuctionHouseBot.cpp:346-349).
func (b *auctionBot) owns(guid uint64) bool { return guid == 0 || slices.Contains(b.characters, guid) }

// character picks a random bot character other than exclude (GetRandChar and GetRandCharExclude, AuctionHouseBot.cpp:318-344).
func (b *auctionBot) character(exclude uint64) uint64 {
	var others []uint64
	for _, guid := range b.characters {
		if guid != exclude {
			others = append(others, guid)
		}
	}
	if len(others) == 0 {
		return 0
	}
	return others[rand.IntN(len(others))]
}

func (b *auctionBot) ownerFilter() string {
	owners := "0"
	for _, guid := range b.characters {
		owners += "," + strconv.FormatUint(guid, 10)
	}
	return "ah.itemowner IN (" + owners + ")"
}

// startAuctionBot mirrors AuctionBotConfig::Initialize and AuctionHouseBot::Initialize (AuctionHouseBot.cpp:37-97, 448-452).
func (s *Server) startAuctionBot(ctx context.Context) {
	s.auctionMu.Lock()
	defer s.auctionMu.Unlock()
	b := &s.auctionBot
	*b = auctionBot{config: s.Config.AuctionBot, boost: 1000, normal: 20}
	log := func(message string, args ...any) {
		if s.Logger != nil {
			s.Logger.Info(message, args...)
		}
	}
	sells, buys := b.config.HouseAmountRatio != [3]uint32{}, b.config.HouseBuyer != [3]bool{}
	if !b.config.BuyerEnabled && !b.config.SellerEnabled {
		log("auction house bot is disabled")
		return
	}
	if !sells && !buys {
		log("all features of the auction house bot are disabled")
		return
	}
	if !sells {
		log("auction house bot seller is disabled")
	}
	if !buys {
		log("auction house bot buyer is disabled")
	}
	if s.Config.AllowTwoSideInteractionAuction && s.Logger != nil && (b.config.HouseAmountRatio[1] != 0 || b.config.HouseAmountRatio[2] != 0 || b.config.HouseBuyer[1] || b.config.HouseBuyer[2]) {
		s.Logger.Warn("AllowTwoSide.Interaction.Auction is enabled, the auction house bot should be enabled only for the neutral faction")
	}
	b.boost, b.normal = b.config.ItemsPerCycleBoost, b.config.ItemsPerCycleNormal
	if b.config.Account != 0 && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		if rows, err := s.CharactersStore.QueryStatement(ctx, "CHAR_SEL_CHARS_BY_ACCOUNT_ID", b.config.Account); err == nil {
			for rows.Next() {
				var guid uint64
				if rows.Scan(&guid) == nil {
					b.characters = append(b.characters, guid)
				}
			}
			rows.Close()
		}
		if len(b.characters) == 0 && s.Logger != nil {
			s.Logger.Warn("auction house bot account has no characters", "account", b.config.Account)
		}
	}
	s.startAuctionBotAgents(ctx)
}

// startAuctionBotAgents mirrors AuctionHouseBot::InitializeAgents (AuctionHouseBot.cpp:421-446); the caller holds auctionMu.
func (s *Server) startAuctionBotAgents(ctx context.Context) {
	b := &s.auctionBot
	s.loadAuctionBotItems(ctx)
	if b.config.SellerEnabled {
		b.seller = s.newAuctionBotSeller(ctx)
	}
	if b.config.BuyerEnabled {
		b.buyer = nil
		if b.config.HouseBuyer != [3]bool{} {
			b.buyer = &auctionBotBuyer{interval: int64(b.config.BuyerRecheck) * 60, eligible: [3]map[uint32]*auctionBotCheck{{}, {}, {}}}
		}
	}
}

func (s *Server) loadAuctionBotItems(ctx context.Context) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT entry, class, subclass, Quality, Flags, bonding, BuyCount, lockid, ItemLevel, RequiredLevel, RequiredSkillRank, InventoryType,
		BuyPrice, SellPrice, stackable, RandomProperty, RandomSuffix, COALESCE(duration, 0), COALESCE(MaxDurability, 0),
		COALESCE(spellcharges_1, 0) || ' ' || COALESCE(spellcharges_2, 0) || ' ' || COALESCE(spellcharges_3, 0) || ' ' || COALESCE(spellcharges_4, 0) || ' ' || COALESCE(spellcharges_5, 0) || ' ' FROM item_template ORDER BY entry`)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("auction house bot items not read", "error", err)
		}
		return
	}
	defer rows.Close()
	items := make(map[uint32]*auctionBotItem)
	for rows.Next() {
		item, flags := &auctionBotItem{}, int64(0)
		if rows.Scan(&item.entry, &item.class, &item.subclass, &item.quality, &flags, &item.bonding, &item.buyCount, &item.lockID, &item.itemLevel, &item.requiredLevel, &item.requiredSkill, &item.inventoryType,
			&item.buyPrice, &item.sellPrice, &item.stackable, &item.randomProperty, &item.randomSuffix, &item.duration, &item.durability, &item.charges) != nil {
			continue
		}
		item.flags, item.buyCount = uint32(flags), max(item.buyCount, 1)
		if item.class >= auctionBotClasses {
			item.class = itemClassMisc
		}
		if item.stackable == 0 {
			item.stackable = 1
		}
		items[item.entry] = item
	}
	s.auctionBot.items = items
}

// newAuctionBotSeller mirrors AuctionBotSeller::Initialize (AuctionHouseBotSeller.cpp:41-369): the items the configuration allows, by quality and class.
func (s *Server) newAuctionBotSeller(ctx context.Context) *auctionBotSeller {
	b, seller, added := &s.auctionBot, &auctionBotSeller{}, 0
	vendorItems, lootItems := s.auctionBotVendorItems(ctx), s.auctionBotLootItems(ctx)
	included, excluded := auctionBotItemList(b.config.Includes), auctionBotItemList(b.config.Excludes)
	highest := s.highestItemRecord()
	entries := make([]uint32, 0, len(b.items))
	for entry := range b.items {
		entries = append(entries, entry)
	}
	slices.Sort(entries)
	for _, entry := range entries {
		item := b.items[entry]
		if entry > highest || item.quality >= auctionBotQualities || excluded[entry] || !included[entry] && !b.sells(item, vendorItems[entry], lootItems[entry]) {
			continue
		}
		seller.pool[item.quality][item.class] = append(seller.pool[item.quality][item.class], item)
		added++
	}
	if added == 0 {
		if s.Logger != nil {
			s.Logger.Error("auction house bot seller has no items, disabled")
		}
		b.config.HouseAmountRatio = [3]uint32{}
		return nil
	}
	for i := range seller.houses {
		house := &seller.houses[i]
		house.minTime, house.maxTime = 1, 72
		if b.config.HouseAmountRatio[i] == 0 {
			continue
		}
		for quality, ratio := range b.config.QualityPriceRatio {
			house.qualityPrice[quality] = auctionBotPercent(ratio, b.config.HousePriceRatio[i])
		}
		house.classPrice, house.minTime, house.maxTime = b.config.ClassPriceRatio, b.config.MinTime, b.config.MaxTime
	}
	b.loadQuantities(seller)
	s.debug("auction house bot seller loaded", "items", added)
	return seller
}

// highestItemRecord is the last id of Item.dbc, the bound of the seller's item walk.
func (s *Server) highestItemRecord() (highest uint32) {
	if s.Data == nil {
		return 0
	}
	file, err := s.Data.File("Item")
	if err != nil {
		return 0
	}
	for i := 0; i < file.Records(); i++ {
		if record, err := file.Record(i); err == nil {
			highest = max(highest, record.Uint32Unchecked(0))
		}
	}
	return highest
}

func auctionBotItemList(list string) map[uint32]bool {
	items := make(map[uint32]bool)
	for _, field := range strings.Split(list, ",") {
		if entry, err := strconv.ParseUint(strings.TrimSpace(field), 10, 32); err == nil {
			items[uint32(entry)] = true
		}
	}
	return items
}

// auctionBotVendorItems lists the items any vendor sells (ObjectMgr::LoadVendors, ObjectMgr.cpp:9404-9453, with the active events' additions).
func (s *Server) auctionBotVendorItems(ctx context.Context) map[uint32]bool {
	items := make(map[uint32]bool)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return items
	}
	events := []string{"0"}
	for _, event := range s.activeEventList(ctx) {
		events = append(events, strconv.FormatInt(event, 10))
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `WITH RECURSIVE vendor (entry, item, ExtendedCost, maxcount, incrtime) AS (
		SELECT nv.entry, nv.item, nv.ExtendedCost, nv.maxcount, nv.incrtime FROM npc_vendor AS nv JOIN creature_template AS ct ON ct.entry = nv.entry WHERE ct.npcflag & 128
		UNION SELECT vendor.entry, nv.item, nv.ExtendedCost, nv.maxcount, nv.incrtime FROM vendor JOIN npc_vendor AS nv ON vendor.item < 0 AND nv.entry = -vendor.item)
		SELECT DISTINCT item, ExtendedCost FROM vendor WHERE item > 0 AND ((maxcount & 255) > 0) = (incrtime > 0)
		UNION SELECT item, 0 FROM game_event_npc_vendor WHERE eventEntry IN (`+strings.Join(events, ",")+`)`)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("vendor items not read", "error", err)
		}
		return items
	}
	defer rows.Close()
	for rows.Next() {
		var item, cost uint32
		if rows.Scan(&item, &cost) != nil {
			continue
		}
		if cost != 0 && s.Data != nil {
			if _, found, err := s.Data.ItemExtendedCost(cost); err != nil || !found {
				continue
			}
		}
		items[item] = true
	}
	return items
}

func (s *Server) auctionBotLootItems(ctx context.Context) map[uint32]bool {
	items := make(map[uint32]bool)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return items
	}
	for _, table := range []string{"creature", "disenchant", "fishing", "gameobject", "item", "milling", "pickpocketing", "prospecting", "reference", "skinning", "spell"} {
		rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT DISTINCT Item FROM "+table+"_loot_template WHERE Reference = 0")
		if err != nil {
			if s.Logger != nil {
				s.Logger.Error("loot items not read", "table", table, "error", err)
			}
			continue
		}
		for rows.Next() {
			var item uint32
			if rows.Scan(&item) == nil && item != 0 {
				items[item] = true
			}
		}
		rows.Close()
	}
	return items
}

// sells applies the configured item filters (AuctionHouseBotSeller.cpp:131-340).
func (b *auctionBot) sells(item *auctionBotItem, vendor, loot bool) bool {
	c := &b.config
	if item.bonding >= uint32(len(c.SellBonding)) || !c.SellBonding[item.bonding] {
		return false
	}
	price := item.buyPrice
	if c.UseSellPrice {
		price = item.sellPrice
	}
	if price == 0 && !c.ClassAllowZero[item.class] {
		return false
	}
	if vendor && !c.SellVendorItems || loot && !c.SellLootItems || !vendor && !loot && !c.SellMiscItems {
		return false
	}
	within := func(value uint32, limits [2]uint32) bool {
		return (limits[0] == 0 || value >= limits[0]) && (limits[1] == 0 || value <= limits[1])
	}
	switch item.class {
	case itemClassArmor, itemClassWeapon:
		return within(item.itemLevel, c.ItemLevel) && within(item.requiredLevel, c.RequiredLevel) && within(item.requiredSkill, c.RequiredSkill)
	case itemClassRecipe, itemClassConsumable, itemClassProjectile:
		return within(item.requiredLevel, c.RequiredLevel) && within(item.requiredSkill, c.RequiredSkill)
	case itemClassMisc:
		if item.subclass == itemSubclassJunkMount && !(within(item.requiredLevel, c.MountLevel) && within(item.requiredSkill, c.MountSkill)) {
			return false
		}
		return item.flags&itemFlagHasLoot == 0 || item.lockID != 0 && c.SellLockboxes
	case itemClassGlyph:
		// The item level limits are also compared with the required level (AuctionHouseBotSeller.cpp:304-309).
		return within(item.requiredLevel, c.GlyphLevel) && within(item.requiredLevel, c.GlyphItemLevel)
	case itemClassTradeGoods:
		return within(item.itemLevel, c.TradeGoodItemLevel)
	case itemClassContainer, itemClassQuiver:
		return within(item.itemLevel, c.ContainerItemLevel)
	}
	return true
}

func auctionBotPercent(value, ratio uint32) uint32 {
	return uint32(math.Round(float64(float32(value*ratio) / 100)))
}

// loadQuantities mirrors AuctionBotSeller::LoadItemsQuantity for every house (AuctionHouseBotSeller.cpp:378-487).
func (b *auctionBot) loadQuantities(seller *auctionBotSeller) {
	for i := range seller.houses {
		house := &seller.houses[i]
		house.stacking = b.config.ClassStackRatio
		for quality := range seller.pool {
			total, amount := uint32(0), auctionBotPercent(b.config.QualityAmount[quality], b.config.HouseAmountRatio[i])
			for class, items := range seller.pool[quality] {
				if len(items) != 0 {
					total += b.config.ClassPriority[class]
				}
			}
			if total == 0 {
				continue
			}
			for class, items := range seller.pool[quality] {
				house.amount[quality][class] = 0
				if len(items) != 0 {
					house.amount[quality][class] = uint32(math.Round(float64(float32(b.config.ClassPriority[class]) / float32(total) * float32(amount))))
				}
			}
		}
	}
}

// updateAuctionBot mirrors AuctionHouseBot::Update (AuctionHouseBot.cpp:530-560): one house sells or buys per call.
func (s *Server) updateAuctionBot(ctx context.Context) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	s.auctionMu.Lock()
	b, changes := &s.auctionBot, &auctionChanges{}
	for count, done := 0, b.seller == nil && b.buyer == nil; count < 6 && !done; count++ {
		house, selling := b.operation%3, b.operation < 3
		b.operation = (b.operation + 1) % 6
		switch {
		case selling && b.seller != nil && b.config.HouseAmountRatio[house] > 0:
			s.sellAuctionBotItems(ctx, changes, house)
			done = true
		case !selling && b.buyer != nil && b.config.HouseBuyer[house]:
			s.buyAuctionBotItems(ctx, changes, house)
			done = true
		}
	}
	err := changes.commit(ctx, s.CharactersStore)
	s.auctionMu.Unlock()
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("auction house bot changes not saved", "error", err)
		}
		return
	}
	for _, f := range changes.after {
		f()
	}
}

// auctionBotCounts counts the bot's auctions of one house by item; the caller holds auctionMu.
func (s *Server) auctionBotCounts(ctx context.Context, house int) (map[uint32]uint32, error) {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT ii.itemEntry, COUNT(*) FROM auctionhouse AS ah JOIN item_instance AS ii ON ii.guid = ah.itemguid WHERE "+
		s.auctionHouseFilter(auctionBotHouseIDs[house])+" AND "+s.auctionBot.ownerFilter()+" GROUP BY ii.itemEntry")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[uint32]uint32)
	for rows.Next() {
		var entry, count uint32
		if err := rows.Scan(&entry, &count); err != nil {
			return nil, err
		}
		counts[entry] = count
	}
	return counts, rows.Err()
}

// sellAuctionBotItems mirrors AuctionBotSeller::SetStat and AddNewAuctions (AuctionHouseBotSeller.cpp:525-594, 821-945).
func (s *Server) sellAuctionBotItems(ctx context.Context, changes *auctionChanges, houseIndex int) {
	b := &s.auctionBot
	house, houseID := &b.seller.houses[houseIndex], auctionBotHouseIDs[houseIndex]
	counts, err := s.auctionBotCounts(ctx, houseIndex)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error("auction house bot items not counted", "error", err)
		}
		return
	}
	var listed, missing [auctionBotQualities][auctionBotClasses]uint32
	for entry, count := range counts {
		if item := b.items[entry]; item != nil && item.quality < auctionBotQualities {
			listed[item.quality][item.class] += count
		}
	}
	total := uint32(0)
	for quality := range missing {
		for class := range missing[quality] {
			if amount := house.amount[quality][class]; amount > listed[quality][class] {
				missing[quality][class] = amount - listed[quality][class]
				total += missing[quality][class]
			}
		}
	}
	if total == 0 || s.Data == nil {
		return
	}
	items, added := b.normal, 0
	if total > b.boost {
		items = b.boost
	}
	rates, _, _ := s.Data.AuctionHouse(houseID)
	choices := make([][2]int, 0, auctionBotQualities*auctionBotClasses)
	for ; items > 0; items-- {
		choices = choices[:0]
		for quality := range missing {
			for class := range missing[quality] {
				if missing[quality][class] > 0 {
					choices = append(choices, [2]int{quality, class})
				}
			}
		}
		if len(choices) == 0 {
			break
		}
		choice := choices[rand.IntN(len(choices))]
		missing[choice[0]][choice[1]]--
		pool := b.seller.pool[choice[0]][choice[1]]
		item, count := pool[rand.IntN(len(pool))], uint32(1)
		if house.stacking[item.class] > rand.Uint32N(100) {
			count += rand.Uint32N(itemMaxStackSize(item.stackable))
		}
		itemGUID, auctionID := s.generateItemGUID(), uint32(0)
		if itemGUID != 0 {
			auctionID = s.generateAuctionID(ctx)
		}
		if auctionID == 0 {
			break
		}
		_, property := s.rollLootRandomMods(ctx, s.WorldStore.DB, &lootTemplateRow{itemID: item.entry, quality: item.quality, randomProperty: item.randomProperty, randomSuffix: item.randomSuffix, itemLevel: item.itemLevel, invType: item.inventoryType})
		enchantments := s.randomPropertyEnchantments(property)
		if enchantments == "" {
			property, enchantments = 0, strings.Repeat("0 ", 36)
		}
		buyout, bid := b.prices(item, house, count)
		deposit := auctionDeposit(item.sellPrice, rates.DepositRate, 1<<rand.IntN(3), count, s.Config.AuctionDepositRate)
		shortest := min(1, house.minTime, house.maxTime)
		expire := time.Now().Unix() + int64(shortest+rand.Uint32N(house.maxTime-shortest+1))*3600
		owner := b.character(0)
		changes.add("CHAR_REP_ITEM_INSTANCE", item.entry, 0, 0, 0, count, item.duration, item.charges, 0, enchantments, property, item.durability, 0, "", itemGUID)
		changes.add("CHAR_INS_AUCTION", auctionID, houseID, itemGUID, owner, buyout, expire, 0, 0, bid, deposit, 0)
		if owner != 0 {
			changes.then(func() {
				s.fireAuctionEvent(ctx, scripting.ServerEventAuctionAdd, auctionRecord{ID: auctionID, Owner: owner, ItemGUID: uint64(itemGUID), ExpireTime: expire, Buyout: buyout, StartBid: bid})
			})
		}
		added++
	}
	s.debug("auction house bot added auctions", "house", auctionBotHouseNames[houseIndex], "count", added, "missing", total)
}

// prices mirrors AuctionBotSeller::SetPricesOfItem (AuctionHouseBotSeller.cpp:596-638).
func (b *auctionBot) prices(item *auctionBotItem, house *auctionBotSellerHouse, count uint32) (buyout, bid uint32) {
	ratio := float32(house.classPrice[item.class]*house.qualityPrice[item.quality]) / 10000
	buy, sell := float32(item.buyPrice), float32(item.sellPrice)
	if buy == 0 {
		if sell > 0 {
			buy = sell * item.sellModifier()
		} else {
			divisor := float32(80)
			if item.class == itemClassWeapon || item.class == itemClassArmor {
				divisor = 284
			}
			level := float32(max(item.itemLevel, 1))
			buy = level * float32(max(item.quality, 1)) * item.buyModifier() * level / divisor
		}
	}
	if sell == 0 {
		if sell = buy; buy > 10 {
			sell = buy / item.sellModifier()
		}
	}
	if b.config.UseSellPrice {
		buy = sell
	}
	bundle := float32(item.buyCount)
	if item.class == itemClassProjectile {
		bundle = 200
	}
	base := buy * float32(count) / bundle * ratio
	spread := base * 0.04
	buyout = max(uint32(randomFloat(base-spread, base+spread)+0.5), 1)
	return buyout, max(uint32(randomFloat(float32(b.config.BidPriceMin), float32(b.config.BidPriceMax))*float32(buyout)), 1)
}

func randomFloat(low, high float32) float32 { return low + rand.Float32()*(high-low) }

// sellModifier mirrors AuctionBotSeller::GetSellModifier (AuctionHouseBotSeller.cpp:650-662).
func (item *auctionBotItem) sellModifier() float32 {
	switch item.class {
	case itemClassWeapon, itemClassArmor, itemClassReagent, itemClassProjectile:
		return 5
	}
	return 4
}

// buyModifier mirrors AuctionBotSeller::GetBuyModifier (AuctionHouseBotSeller.cpp:665-755).
func (item *auctionBotItem) buyModifier() float32 {
	pick := func(other float32, subclasses map[uint32]float32) float32 {
		if value, ok := subclasses[item.subclass]; ok {
			return value
		}
		return other
	}
	switch item.class {
	case itemClassConsumable:
		return pick(300, map[uint32]float32{0: 100, 3: 400, 4: 15, 6: 250, 7: 125})
	case itemClassWeapon:
		return pick(1000, map[uint32]float32{0: 1200, 4: 1200, 7: 1200, 13: 1200, 15: 1200, 1: 1500, 5: 1500, 6: 1500, 8: 1500, 10: 1500, 16: 350})
	case itemClassArmor:
		return pick(400, map[uint32]float32{0: 500, 1: 500, 2: 600, 3: 700, 4: 800, 6: 800})
	case itemClassReagent, itemClassProjectile:
		return 50
	case itemClassTradeGoods:
		return pick(100, map[uint32]float32{0: 50, 1: 50, 8: 50, 2: 250, 3: 500, 10: 300, 11: 300, 12: 300})
	case itemClassQuest:
		return 1000
	case itemClassKey:
		return 3000
	}
	return 500
}

// buyAuctionBotItems mirrors AuctionBotBuyer::Update (AuctionHouseBotBuyer.cpp:76-159, 238-341): player auctions are checked once per interval and bid on or bought by chance.
func (s *Server) buyAuctionBotItems(ctx context.Context, changes *auctionChanges, houseIndex int) {
	b, now, found := &s.auctionBot, time.Now().Unix(), 0
	eligible, prices, auctions := b.buyer.eligible[houseIndex], make(map[uint32]*auctionBotPrices), make(map[uint32]*auctionRecord)
	for _, a := range s.scanAuctions(ctx, s.auctionHouseFilter(auctionBotHouseIDs[houseIndex])+" AND NOT "+b.ownerFilter()) {
		if !a.HasItem || a.ItemCount == 0 || b.items[a.ItemEntry] == nil {
			continue
		}
		auctions[a.ID] = &a
		same := prices[a.ItemEntry]
		if same == nil {
			same = &auctionBotPrices{}
			prices[a.ItemEntry] = same
		}
		same.bids++
		same.totalBid += float64(a.StartBid / a.ItemCount)
		if a.Buyout != 0 {
			same.buyouts++
			same.totalBuyout += float64(a.Buyout / a.ItemCount)
		}
		if a.Bid == 0 || a.Bidder != 0 {
			if eligible[a.ID] == nil {
				eligible[a.ID] = &auctionBotCheck{}
			}
			eligible[a.ID].seen = now
			found++
		}
	}
	if found == 0 {
		return
	}
	ids := make([]uint32, 0, len(eligible))
	for id, check := range eligible {
		if check.seen < now-auctionBotCheckGrace {
			delete(eligible, id)
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	cycles := b.normal
	if uint32(len(ids)) > b.boost {
		cycles = b.boost
	}
	for _, id := range ids {
		if cycles == 0 {
			break
		}
		a, check := auctions[id], eligible[id]
		if a == nil {
			delete(eligible, id)
			continue
		}
		if check.checked != 0 && now-check.checked <= b.buyer.interval {
			continue
		}
		price := a.StartBid
		if a.Bid >= a.StartBid {
			price = a.Bid + auctionOutBid(a.Bid)
		}
		buy, bid := b.rollBuy(prices[a.ItemEntry], a), b.rollBid(prices[a.ItemEntry], a, price)
		if a.Buyout != 0 && bid && price >= a.Buyout || buy && (!bid || rand.IntN(5) == 0) {
			s.buyAuctionForBot(ctx, changes, *a)
		} else if bid {
			s.bidAuctionForBot(ctx, changes, *a, price)
		}
		check.checked = now
		cycles--
	}
}

// chance is the common part of RollBuyChance and RollBidChance: the price against the vendor price with the auction cut.
func (b *auctionBot) chance(a *auctionRecord, price float32) float32 {
	item := b.items[a.ItemEntry]
	vendor := float32(item.sellPrice)
	if item.sellPrice == 0 {
		vendor = float32(auctionBotDefaultBasePrice)
		if item.quality < auctionBotQualities {
			vendor = float32(b.config.BuyerBasePrice[item.quality])
		}
	}
	return min(100, float32(math.Pow(100, float64(1+(1-price/(vendor*auctionBotVendorMarkup))/float32(b.config.BuyerChanceFactor)))))
}

func (b *auctionBot) qualityChance(entry uint32) float32 {
	if quality := b.items[entry].quality; quality < auctionBotQualities {
		return float32(b.config.BuyerChance[quality]) / 100
	}
	return 1
}

// rollBuy mirrors AuctionBotBuyer::RollBuyChance (AuctionHouseBotBuyer.cpp:162-198).
func (b *auctionBot) rollBuy(same *auctionBotPrices, a *auctionRecord) bool {
	if a.Buyout == 0 {
		return false
	}
	price := float32(a.Buyout / a.ItemCount)
	chance := b.chance(a, price)
	if a.Bidder != 0 {
		chance /= 5
	}
	if same.buyouts > 5 {
		chance *= 1 / float32(math.Sqrt(float64(price/float32(same.totalBuyout/float64(same.buyouts)))))
	}
	return randomFloat(0, 100) <= chance*b.qualityChance(a.ItemEntry)
}

// rollBid mirrors AuctionBotBuyer::RollBidChance (AuctionHouseBotBuyer.cpp:201-234).
func (b *auctionBot) rollBid(same *auctionBotPrices, a *auctionRecord, bidPrice uint32) bool {
	price := float32(bidPrice / a.ItemCount)
	chance := b.chance(a, price)
	if same.bids >= 5 {
		chance *= 1 / float32(math.Sqrt(float64(price/float32(same.totalBid/float64(same.bids)))))
	}
	if !b.owns(a.Bidder) {
		chance /= 5
	}
	return randomFloat(0, 100) <= chance*b.qualityChance(a.ItemEntry)
}

// buyAuctionForBot mirrors AuctionBotBuyer::BuyEntry (AuctionHouseBotBuyer.cpp:390-418).
func (s *Server) buyAuctionForBot(ctx context.Context, changes *auctionChanges, a auctionRecord) {
	s.debug("auction house bot buys", "auction", a.ID, "price", a.Buyout)
	s.sendAuctionOutbiddedMail(ctx, changes, &a, a.Buyout, 0)
	a.Bidder, a.Bid = s.auctionBot.character(a.Owner), a.Buyout
	s.sendAuctionSalePendingMail(ctx, changes, &a)
	s.sendAuctionSuccessfulMail(ctx, changes, &a)
	s.sendAuctionWonMail(ctx, changes, &a)
	changes.deleteAuction(a.ID)
	changes.then(func() { s.fireAuctionEvent(ctx, scripting.ServerEventAuctionRemove, a) })
}

// bidAuctionForBot mirrors AuctionBotBuyer::PlaceBidToEntry (AuctionHouseBotBuyer.cpp:421-446).
func (s *Server) bidAuctionForBot(ctx context.Context, changes *auctionChanges, a auctionRecord, price uint32) {
	s.debug("auction house bot bids", "auction", a.ID, "price", price)
	s.sendAuctionOutbiddedMail(ctx, changes, &a, price, 0)
	changes.add("CHAR_UPD_AUCTION_BID", s.auctionBot.character(a.Owner), price, a.Flags&^auctionFlagGMLogBuyer, a.ID)
}

// changeAuctionBot applies a command's amounts and recomputes the seller's quantities (SetItemsRatio and SetItemsAmount, AuctionHouseBotSeller.cpp:757-817); without a seller nothing changes.
func (s *Server) changeAuctionBot(change func(settings *config.AuctionBotSettings)) config.AuctionBotSettings {
	s.auctionMu.Lock()
	defer s.auctionMu.Unlock()
	if b := &s.auctionBot; b.seller != nil {
		change(&b.config)
		b.loadQuantities(b.seller)
	}
	return s.auctionBot.config
}

// rebuildAuctionBot mirrors AuctionHouseBot::Rebuild (AuctionHouseBot.cpp:512-522): the bot's auctions expire now, those with bids only when all is set.
func (s *Server) rebuildAuctionBot(ctx context.Context, all bool) {
	s.auctionMu.Lock()
	defer s.auctionMu.Unlock()
	query := "UPDATE auctionhouse AS ah SET time = ? WHERE " + s.auctionBot.ownerFilter()
	if !all {
		query += " AND ah.lastbid = 0"
	}
	if _, err := s.CharactersStore.DB.ExecContext(ctx, query, time.Now().Unix()); err != nil && s.Logger != nil {
		s.Logger.Error("auction house bot auctions not expired", "error", err)
	}
}

// reloadAuctionBot mirrors AuctionHouseBot::ReloadAllConfig (AuctionHouseBot.cpp:478-482).
func (s *Server) reloadAuctionBot(ctx context.Context) {
	s.auctionMu.Lock()
	defer s.auctionMu.Unlock()
	s.auctionBot.config = s.Config.AuctionBot
	s.startAuctionBotAgents(ctx)
}

// auctionBotNumbers are the amounts of an ".ahbot items" or ".ahbot ratio" command after its optional quality or house.
func auctionBotNumbers(args []string, named bool) (numbers []uint32) {
	if args = args[1:]; named {
		args = args[1:]
	}
	for _, arg := range args {
		number, _ := parseCommandUint32(arg)
		numbers = append(numbers, number)
	}
	return numbers
}

func (s *session) sendAuctionBotAmount(ctx context.Context, settings config.AuctionBotSettings, quality int) {
	s.sendSysString(ctx, langAHBotItemsAmount, s.server.trinityString(ctx, langAHBotQualityGray+uint32(quality)), settings.QualityAmount[quality])
}

// setAuctionBotAmount is ".ahbot items <quality> <amount>", or all seven amounts without a quality (cs_ahbot.cpp:81-99).
func (s *session) setAuctionBotAmount(ctx context.Context, quality int, amounts []uint32) {
	settings := s.server.changeAuctionBot(func(settings *config.AuctionBotSettings) {
		if quality >= 0 {
			settings.QualityAmount[quality] = amounts[0]
			return
		}
		copy(settings.QualityAmount[:], amounts)
	})
	for i := range settings.QualityAmount {
		if quality < 0 || quality == i {
			s.sendAuctionBotAmount(ctx, settings, i)
		}
	}
}

// setAuctionBotRatio is ".ahbot ratio <house> <ratio>", or the alliance, horde and neutral ratios without a house (cs_ahbot.cpp:101-116).
// The seller raises a ratio below 10000, or 100000 for all houses at once, to that value (AuctionHouseBotSeller.cpp:757-779).
func (s *session) setAuctionBotRatio(ctx context.Context, house int, ratios []uint32) {
	settings := s.server.changeAuctionBot(func(settings *config.AuctionBotSettings) {
		if house >= 0 {
			settings.HouseAmountRatio[house] = max(ratios[0], 10000)
			return
		}
		settings.HouseAmountRatio = [3]uint32{max(ratios[2], 100000), max(ratios[0], 100000), max(ratios[1], 100000)}
	})
	for i, name := range auctionBotHouseNames {
		if house < 0 || house == i {
			s.sendSysString(ctx, langAHBotItemsRatio, name, settings.HouseAmountRatio[i])
		}
	}
}

// sendAuctionBotStatus is ".ahbot status [all]" (cs_ahbot.cpp:131-191).
func (s *session) sendAuctionBotStatus(ctx context.Context, all bool) {
	var items [3]uint32
	var qualities [auctionBotQualities][3]uint32
	server := s.server
	server.auctionMu.Lock()
	if server.auctionBot.items == nil {
		server.loadAuctionBotItems(ctx)
	}
	settings := server.auctionBot.config
	for house := range items {
		counts, _ := server.auctionBotCounts(ctx, house)
		for entry, count := range counts {
			if item := server.auctionBot.items[entry]; item != nil {
				items[house] += count
				if item.quality < auctionBotQualities {
					qualities[item.quality][house] += count
				}
			}
		}
	}
	server.auctionMu.Unlock()
	line := func(name uint32, values [3]uint32, last uint32) {
		s.sendSysString(ctx, langAHBotStatusFormat, server.trinityString(ctx, name), values[1], values[2], values[0], last)
	}
	sum := func(values [3]uint32) uint32 { return values[0] + values[1] + values[2] }
	s.sendSysString(ctx, langAHBotStatusTitle1)
	line(langAHBotStatusItemCount, items, sum(items))
	if !all {
		return
	}
	line(langAHBotStatusItemRatio, settings.HouseAmountRatio, sum(settings.HouseAmountRatio))
	s.sendSysString(ctx, langAHBotStatusTitle2)
	for quality, values := range qualities {
		line(langAHBotQualityGray+uint32(quality), values, settings.QualityAmount[quality])
	}
}
