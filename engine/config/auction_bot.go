package config

import (
	"fmt"
	"strconv"
)

// AuctionBotSettings holds the AuctionHouseBot.* keys (AuctionBotConfig::GetConfigFromFile, AuctionHouseBot.cpp:149-327).
// House values are ordered neutral, alliance, horde; quality and class values by item quality and item class.
type AuctionBotSettings struct {
	Account             uint32
	UpdateInterval      uint32
	Includes            string
	Excludes            string
	SellerEnabled       bool
	BuyerEnabled        bool
	HouseAmountRatio    [3]uint32
	HousePriceRatio     [3]uint32
	HouseBuyer          [3]bool
	SellVendorItems     bool
	SellLootItems       bool
	SellMiscItems       bool
	SellBonding         [5]bool
	SellLockboxes       bool
	UseSellPrice        bool
	ItemsPerCycleBoost  uint32
	ItemsPerCycleNormal uint32
	MinTime             uint32
	MaxTime             uint32
	BidPriceMin         float64
	BidPriceMax         float64
	ItemLevel           [2]uint32
	RequiredLevel       [2]uint32
	RequiredSkill       [2]uint32
	MountLevel          [2]uint32
	MountSkill          [2]uint32
	GlyphLevel          [2]uint32
	GlyphItemLevel      [2]uint32
	TradeGoodItemLevel  [2]uint32
	ContainerItemLevel  [2]uint32
	QualityAmount       [7]uint32
	QualityPriceRatio   [7]uint32
	ClassPriority       [17]uint32
	ClassPriceRatio     [17]uint32
	ClassStackRatio     [17]uint32
	ClassAllowZero      [17]bool
	BuyerChanceFactor   float64
	BuyerRecheck        uint32
	BuyerBasePrice      [7]uint32
	BuyerChance         [7]uint32
}

var (
	auctionBotHouses    = [3]string{"Neutral", "Alliance", "Horde"}
	auctionBotQualities = [7]string{"Gray", "White", "Green", "Blue", "Purple", "Orange", "Yellow"}
	auctionBotClasses   = [17]string{0: "Consumable", 1: "Container", 2: "Weapon", 3: "Gem", 4: "Armor", 5: "Reagent", 6: "Projectile", 7: "TradeGood", 8: "Generic", 9: "Recipe", 11: "Quiver", 12: "Quest", 13: "Key", 15: "Misc", 16: "Glyph"}
)

// auctionBotKey is one setting: where it is stored, its default, and its range when high is set.
type auctionBotKey struct {
	target    any
	initial   any
	low, high uint32
}

func (a *AuctionBotSettings) keys() map[string]auctionBotKey {
	number := func(target *uint32, initial uint32) auctionBotKey {
		return auctionBotKey{target: target, initial: initial}
	}
	flag := func(target *bool, initial bool) auctionBotKey { return auctionBotKey{target: target, initial: initial} }
	keys := map[string]auctionBotKey{
		"Account": number(&a.Account, 0), "Update.Interval": number(&a.UpdateInterval, 20), "forceIncludeItems": {target: &a.Includes, initial: ""}, "forceExcludeItems": {target: &a.Excludes, initial: ""},
		"Seller.Enabled": flag(&a.SellerEnabled, false), "Buyer.Enabled": flag(&a.BuyerEnabled, false), "Items.Vendor": flag(&a.SellVendorItems, false), "Items.Loot": flag(&a.SellLootItems, true),
		"Items.Misc": flag(&a.SellMiscItems, false), "Bind.No": flag(&a.SellBonding[0], true), "Bind.Pickup": flag(&a.SellBonding[1], false), "Bind.Equip": flag(&a.SellBonding[2], true),
		"Bind.Use": flag(&a.SellBonding[3], true), "Bind.Quest": flag(&a.SellBonding[4], false), "LockBox.Enabled": flag(&a.SellLockboxes, false), "BuyPrice.Seller": flag(&a.UseSellPrice, false),
		"ItemsPerCycle.Boost": number(&a.ItemsPerCycleBoost, 1000), "ItemsPerCycle.Normal": number(&a.ItemsPerCycleNormal, 20), "MinTime": number(&a.MinTime, 1), "MaxTime": number(&a.MaxTime, 72),
		"BidPrice.Min": {target: &a.BidPriceMin, initial: 0.6}, "BidPrice.Max": {target: &a.BidPriceMax, initial: 0.9}, "Buyer.ChanceFactor": {target: &a.BuyerChanceFactor, initial: 2.0},
		"Buyer.Recheck.Interval": {target: &a.BuyerRecheck, initial: uint32(20), low: 1, high: 1440},
	}
	for name, limits := range map[string]*[2]uint32{
		"Items.ItemLevel": &a.ItemLevel, "Items.ReqLevel": &a.RequiredLevel, "Items.ReqSkill": &a.RequiredSkill, "Class.Misc.Mount.ReqLevel": &a.MountLevel, "Class.Misc.Mount.ReqSkill": &a.MountSkill,
		"Class.Glyph.ReqLevel": &a.GlyphLevel, "Class.Glyph.ItemLevel": &a.GlyphItemLevel, "Class.TradeGood.ItemLevel": &a.TradeGoodItemLevel, "Class.Container.ItemLevel": &a.ContainerItemLevel,
	} {
		keys[name+".Min"], keys[name+".Max"] = number(&limits[0], 0), number(&limits[1], 0)
	}
	for i, house := range auctionBotHouses {
		keys[house+".Items.Amount.Ratio"] = auctionBotKey{target: &a.HouseAmountRatio[i], initial: uint32(100), high: 10000}
		keys[house+".Price.Ratio"] = number(&a.HousePriceRatio[i], 100)
		keys["Buyer."+house+".Enabled"] = flag(&a.HouseBuyer[i], false)
	}
	for i, quality := range auctionBotQualities {
		keys["Items.Amount."+quality] = number(&a.QualityAmount[i], [7]uint32{0, 2000, 2500, 1500, 500, 0, 0}[i])
		keys["Items."+quality+".Price.Ratio"] = number(&a.QualityPriceRatio[i], 100)
		keys["Buyer.Baseprice."+quality] = number(&a.BuyerBasePrice[i], [7]uint32{3504, 5429, 21752, 36463, 87124, 214347, 407406}[i])
		keys["Buyer.ChanceMultiplier."+quality] = number(&a.BuyerChance[i], 100)
	}
	for i, class := range auctionBotClasses {
		if class == "" {
			continue
		}
		keys["Class."+class] = auctionBotKey{target: &a.ClassPriority[i], initial: [17]uint32{6, 4, 8, 3, 8, 1, 2, 10, 1, 6, 0, 1, 1, 1, 0, 5, 3}[i], high: 10}
		keys["Class."+class+".Price.Ratio"] = number(&a.ClassPriceRatio[i], 100)
		keys["Class.RandomStackRatio."+class] = number(&a.ClassStackRatio[i], [17]uint32{20, 0, 0, 20, 0, 100, 100, 50, 100, 0, 0, 0, 100, 100, 0, 100, 0}[i])
		if class != "Generic" {
			keys["Class."+class+".Allow.Zero"] = flag(&a.ClassAllowZero[i], false)
		}
	}
	return keys
}

func defaultAuctionBotSettings() (a AuctionBotSettings) {
	for _, key := range a.keys() {
		switch target := key.target.(type) {
		case *bool:
			*target = key.initial.(bool)
		case *uint32:
			*target = key.initial.(uint32)
		case *float64:
			*target = key.initial.(float64)
		}
	}
	return a
}

// set stores one key without its AuctionHouseBot. prefix and reports whether it is known; out-of-range numbers move to the nearest bound.
func (a *AuctionBotSettings) set(name, value string) (bool, error) {
	key, known := a.keys()[name]
	name = "AuctionHouseBot." + name
	switch target := key.target.(type) {
	case *string:
		*target = value
	case *bool:
		return known, setBool(target, name, value)
	case *float64:
		return known, setFloat64(target, name, value)
	case *uint32:
		n, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return known, fmt.Errorf("%s must be an integer: %w", name, err)
		}
		if key.high == 0 && n < 0 {
			return known, fmt.Errorf("%s can't be negative", name)
		}
		*target = uint32(n)
		if key.high != 0 && (*target < key.low || *target > key.high) {
			*target = min(max(*target, key.low), key.high)
			return known, fmt.Errorf("%s must be in range %d...%d, using %d", name, key.low, key.high, *target)
		}
	}
	return known, nil
}
