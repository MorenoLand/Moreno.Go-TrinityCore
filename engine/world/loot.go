package world

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type lootItem struct {
	Slot          uint8
	ItemEntry     uint32
	Count         uint32
	DisplayInfoID uint32
	Quality       uint32
	IsBlocked     bool
	RollWinner    uint64
	// NeedsQuest mirrors LootItem::needs_quest (Loot.h:140): the
	// creature/gameobject_loot_template QuestRequired column. Quest-required
	// rows roll into the separate QuestItems list, never the normal Items,
	// and are only shown to viewers whose quest state allows them
	// (LootItem::AllowedForPlayer, Loot.cpp:57-95).
	NeedsQuest  bool
	StartQuest  uint32
	CustomFlags uint32
	// FreeForAll mirrors LootItem::freeforall (Loot.h:136), set from the
	// item template's ITEM_FLAG_MULTI_DROP (ItemTemplate.h:163) in the
	// LootItem constructor (Loot.cpp:41): looting the row does not remove
	// it for other viewers. Free-for-all rows are excluded from the
	// permission-ladder arms of LootView and rendered separately
	// (Loot.cpp:624/679/698 vs 743-757), never start group rolls and are
	// never blocked (Group.cpp:1106/1261/1410), and each viewer's take
	// marks only their own PlayerFFAItems entry (Player.cpp:25107-25113).
	FreeForAll bool
	// RandomSuffix mirrors LootItem::randomSuffix (Loot.h): assigned at
	// fill time by GenerateEnchSuffixFactor (ItemEnchantmentMgr.cpp:168).
	// RandomPropertyID mirrors LootItem::randomPropertyId (Loot.h): assigned
	// at fill time by GenerateItemRandomPropertyId
	// (ItemEnchantmentMgr.cpp:122) — positive for an
	// ItemRandomProperties.dbc entry, negative for an ItemRandomSuffix.dbc
	// entry. Both are shipped in LootView (Loot.cpp:589) so the client
	// names the "of the X" row, and the take path persists the property id
	// on the new item (Player::StoreLootItem, Player.cpp:25096).
	RandomSuffix     uint32
	RandomPropertyID int32
	// AllowedLooters mirrors LootItem::allowedGUIDs (Loot.h:131): the GUIDs of
	// players present at looting, recorded by the group arm of Loot::FillLoot
	// (Loot.cpp:214-219 -> FillNotNormalLootFor -> Loot.cpp:343-344). The set
	// is bound onto the created item at delivery (Player::StoreNewItem,
	// Player.cpp:12147) to drive the 2h BoP-tradeable window.
	AllowedLooters []uint64
}

// itemFlagsCuIgnoreQuestStatus / itemFlagsCuFollowLootRules mirror
// ITEM_FLAGS_CU_IGNORE_QUEST_STATUS and ITEM_FLAGS_CU_FOLLOW_LOOT_RULES
// (ItemTemplate.h:225-226).
const (
	itemFlagsCuIgnoreQuestStatus uint32 = 0x0002
	itemFlagsCuFollowLootRules   uint32 = 0x0004
)

// itemFlagMultiDrop mirrors ITEM_FLAG_MULTI_DROP (ItemTemplate.h:163):
// looting the item does not remove it from available loot.
const itemFlagMultiDrop uint32 = 0x00000800

// lootTypeSkinning mirrors LOOT_SKINNING (Loot.h:89).
const lootTypeSkinning uint8 = 6

// lootTypeCorpse mirrors LOOT_CORPSE (Loot.h:82): the loot type Go stores on
// creature and gameobject loot opened via the CMSG_LOOT path.
const lootTypeCorpse uint8 = 1

// lootTypePickpocketing mirrors LOOT_PICKPOCKETING (Loot.h:83).
const lootTypePickpocketing uint8 = 2

// lootTypeDisenchanting mirrors LOOT_DISENCHANTING (Loot.h:85): the loot
// window opened by Spell::EffectDisEnchant (SpellEffects.cpp:4127).
const lootTypeDisenchanting uint8 = 4

// lootTypeProspecting mirrors LOOT_PROSPECTING (Loot.h:90): the loot window
// opened by Spell::EffectProspecting (SpellEffects.cpp:5043).
const lootTypeProspecting uint8 = 7

// lootTypeMilling mirrors LOOT_MILLING (Loot.h:91): the loot window opened
// by Spell::EffectMilling (SpellEffects.cpp:5075).
const lootTypeMilling uint8 = 8

// lootErrorAlreadyPickpocketed mirrors LOOT_ERROR_ALREADY_PICKPOCKETED
// (Loot.h:113): "Your target has already had its pockets picked".
const lootErrorAlreadyPickpocketed uint8 = 15

// pickpocketRefillSeconds is CONFIG_CREATURE_PICKPOCKET_REFILL
// (World.cpp:1229, "Creature.PickPocketRefillDelay", default 10 * MINUTE)
// read through the server config (default set at config load).
func (s *Server) pickpocketRefillSeconds() int64 {
	if s == nil {
		return 600
	}
	return int64(s.Config.CreaturePickPocketRefillDelay)
}

// maxQuestLootItems mirrors MAX_NR_QUEST_ITEMS (Loot.h:57).
const maxQuestLootItems = 32

// maxNormalLootItems mirrors MAX_NR_LOOT_ITEMS (Loot.h:55): Loot::AddItem
// caps the normal items vector at 18 rows.
const maxNormalLootItems = 18

// lootModeDefault mirrors LOOT_MODE_DEFAULT (SharedDefines.h:42): the loot
// mode every Go template fill passes, since Go models no creature loot modes
// (C++ passes creature->GetLootMode(), Unit.cpp:11250).
const lootModeDefault = 1

type activeLootState struct {
	TargetGUID uint64
	MapID      uint32
	InstanceID uint32
	LootType   uint8
	Money      uint32
	Items      map[uint8]lootItem
	// QuestItems mirrors Loot::quest_items (Loot.h): quest-required rolls live
	// in their own index space. A viewer sees them at display slot
	// NormalSlotCount + position-in-their-quest-list (Loot.cpp:704).
	QuestItems map[uint8]lootItem
	// NormalSlotCount mirrors Loot::items.size(): the constant display-slot
	// base for quest items (C++ items.size() never shrinks on take; the Go
	// Items map does, so the base is captured at fill time).
	NormalSlotCount  uint8
	RoundRobinPlayer uint64
	Viewers          map[uint64]*session
	// FFATaken records per-viewer takes of free-for-all (multi-drop) rows,
	// mirroring the per-viewer is_looted in Loot::PlayerFFAItems
	// (Loot.cpp:271-293, Player.cpp:25107-25113): the shared Items row is
	// never deleted by a take, so each viewer's copy is tracked here by
	// slot. Viewers who release without taking drop out of the map with
	// removeViewer.
	FFATaken map[uint8]map[uint64]bool
	// QuestFFATaken is the same per-viewer take model for free-for-all
	// quest rows, keyed by quest index into QuestItems: a free-for-all
	// quest row survives a take (Player::StoreLootItem, Player.cpp:25097,
	// item->is_looted stays false for freeforall) so every other viewer
	// keeps their own copy (Loot::NotifyQuestItemRemoved stays the
	// taker-only SMSG_LOOT_REMOVED in that arm, Player.cpp:25099).
	QuestFFATaken map[uint8]map[uint64]bool
	// GOLootRules mirrors chest.groupLootRules (gameobject_template.data15,
	// GameObjectData.h:104): only chests with the flag set run the group
	// distribution calls (GroupLoot / NeedBeforeGreed / MasterLoot) and the
	// round-robin looter rotation at open (Player.cpp:8590-8627). Chests
	// without the flag still ride the group permission ladder
	// (Player.cpp:8641-8662) but never start rolls or receive the
	// master-loot list. Non-GO loot leaves this false and is unaffected.
	GOLootRules bool
	// QuestPersonalGUID mirrors the personal flag of Loot::FillLoot
	// (Loot.cpp:188-232): every fill except creature kills (Unit.cpp:11257,
	// personal=false) and groupRules chests (Player.cpp:8598, personal=
	// !groupRules) passes personal=true, so quest rows are generated for
	// the filler alone — the render looks the quest list up by viewer GUID
	// (Loot.cpp:712-718), meaning no other viewer sees a quest section.
	// Go fills quest rows into the shared QuestItems and filters per viewer
	// at render; this field pins the visibility to the filler for personal
	// fills. 0 means a shared (non-personal) fill: creature kills and
	// groupRules chests.
	QuestPersonalGUID uint64
	// MaxDuplicates mirrors Loot::maxDuplicates (Loot.h:218, Loot.cpp:108):
	// the cap on same-entry copies a group roll may add, default 1, raised
	// to 3 on 25-man raids (Creature.cpp:485, GameObject.cpp:404). The
	// zero value means the default 1; the group-roll exclusion treats it
	// that way so only the raid fills need to set it.
	MaxDuplicates uint8
	// LootItemGUID marks loot whose target is one of the opener's item
	// instances (container opens, the disenchant/prospect/mill spell
	// windows): the raw item_instance guid behind TargetGUID. Zero for
	// creature/gameobject loot. It drives the WorldSession::DoLootRelease
	// item arm (LootHandler.cpp:321-349) and the HandleAutostoreLootItem
	// item leg (LootHandler.cpp:60-66), which skip the creature
	// alive/distance gates for item targets.
	LootItemGUID uint64
	// GeneratedAt mirrors GameObject::m_lootGenerationTime (GameObject.cpp:2402),
	// stamped at every chest fill: a partially-looted default-spawned chest
	// whose generation + respawn delay has elapsed re-rolls its loot on
	// re-open (Player::SendLoot, Player.cpp:8568-8570). 0 means no
	// regeneration tracking (creature loot, item loot).
	GeneratedAt int64
	// StoredContainerGUID mirrors Loot::containerID (Loot.h): the container
	// item instance whose rolled loot was persisted through LootItemStorage
	// (Loot/LootItemStorage.cpp) — non-zero only for container opens whose
	// loot lives in the stored-container store, so takes and money looting
	// keep the persisted remainder in sync.
	StoredContainerGUID uint64
}

// storeLootTemplateRow routes one rolled loot-template row into Items or
// QuestItems, mirroring Loot::AddItem (Loot.cpp:141-152) where needs_quest
// rows go to quest_items with the MAX_NR_QUEST_ITEMS cap.
// storeLootTemplateRow mirrors the LootItem constructor
// (Loot.cpp:35-54): freeforall comes from the item template's
// ITEM_FLAG_MULTI_DROP (ItemTemplate.h:163), and randomSuffix /
// randomPropertyID are the fill-time rolls passed in by the caller
// (GenerateEnchSuffixFactor / GenerateItemRandomPropertyId,
// ItemEnchantmentMgr.cpp:122/168).
func storeLootTemplateRow(loot *activeLootState, slot, qidx *uint8, itemID, count, displayID, quality, startQuest, customFlags uint32, questRequired, freeForAll bool, randomSuffix uint32, randomPropertyID int32) {
	if questRequired {
		if *qidx >= maxQuestLootItems {
			return
		}
		if loot.QuestItems == nil {
			loot.QuestItems = make(map[uint8]lootItem)
		}
		loot.QuestItems[*qidx] = lootItem{
			Slot:             *qidx,
			ItemEntry:        itemID,
			Count:            count,
			DisplayInfoID:    displayID,
			Quality:          quality,
			NeedsQuest:       true,
			StartQuest:       startQuest,
			CustomFlags:      customFlags,
			FreeForAll:       freeForAll,
			RandomSuffix:     randomSuffix,
			RandomPropertyID: randomPropertyID,
		}
		*qidx++
		return
	}
	if *slot >= maxNormalLootItems {
		return
	}
	loot.Items[*slot] = lootItem{
		Slot:             *slot,
		ItemEntry:        itemID,
		Count:            count,
		DisplayInfoID:    displayID,
		Quality:          quality,
		StartQuest:       startQuest,
		CustomFlags:      customFlags,
		FreeForAll:       freeForAll,
		RandomSuffix:     randomSuffix,
		RandomPropertyID: randomPropertyID,
	}
	*slot++
}

// maxLootReferenceDepth caps recursive reference_loot_template expansion in
// fillLootTemplate. C++ imposes no cap (reference cycles are a DB error); the
// cap only guards a corrupt reference chain from recursing without bound.
const maxLootReferenceDepth = 8

// lootTemplateRow is one row of a *_loot_template table as loaded for
// generation, mirroring LootStoreItem (LootMgr.h).
type lootTemplateRow struct {
	itemID        uint32
	reference     uint32
	chance        float64
	minCount      uint32
	maxCount      uint32
	displayID     uint32
	quality       uint32
	questRequired bool
	startQuest    uint32
	customFlags   uint32
	lootMode      uint32
	groupID       uint8
	maxStack      uint32
	flags         uint32
	// randomProperty / randomSuffix / itemLevel / invType feed the
	// LootItem constructor's random-enchant arms (Loot.cpp:46-47):
	// GenerateItemRandomPropertyId needs the template's RandomProperty /
	// RandomSuffix columns, GenerateEnchSuffixFactor the item level and
	// inventory type (ItemEnchantmentMgr.cpp:122/168).
	randomProperty int32
	randomSuffix   int32
	itemLevel      uint32
	invType        uint32
	// hasTemplate mirrors the LootStoreItem::IsValid (LootMgr.cpp:303-309)
	// arm: a non-reference row whose item is not in item_template is
	// skipped at load. The loader LEFT JOINs item_template, so a missing
	// template shows as NULL.
	hasTemplate bool
}

// fillLootTemplate mirrors LootTemplate::Process (LootMgr.cpp:562-600) driving
// Loot::AddItem (Loot.cpp:141-186): rows whose lootmode bit is not set for the
// requested mode are skipped (SharedDefines.h LootModes); non-grouped rows are
// rolled independently, reference rows expanding reference_loot_template;
// then each loot group rolls exactly one entry (LootGroup::Roll/Process,
// LootMgr.cpp:375-397/421-426). table is one of the *_loot_template tables;
// loot must be freshly cleared — slot counters restart at 0 and
// NormalSlotCount is set on return.
// lootTemplateRatesAllowed mirrors the rates flag of the C++ loot stores
// (LootMgr.cpp:44-55): every template store rolls world rates except the
// reference, mail, and spell stores. A referenced template inherits the
// outer fill's flag — LootTemplate::Process (LootMgr.cpp:587-591) passes
// the caller's rate through the recursion — so fillLootTemplateDepth
// threads the top-level flag down instead of re-deriving it per table.
func lootTemplateRatesAllowed(table string) bool {
	switch table {
	case "reference_loot_template", "mail_loot_template", "spell_loot_template":
		return false
	}
	return true
}

// lootReferenceDropRate mirrors the reference arm of LootStoreItem::Roll
// (LootMgr.cpp:287-289): RATE_DROP_ITEM_REFERENCED scales the reference
// row's chance only when the fill's rates flag is set.
func (s *Server) lootReferenceDropRate(rates bool) float64 {
	if !rates {
		return 1
	}
	return s.Config.RateDropItemReferenced
}

// lootQualityDropRate mirrors the qualityToRate table (LootMgr.cpp:33-42)
// applied by LootStoreItem::Roll (LootMgr.cpp:291): the row chance scales
// by the world rate of the item template's quality. qualityToRate covers
// qualities 0..6 (poor..artifact); C++ zero-initializes index 7 (heirloom)
// to Rates(0) — no loot row carries heirloom quality, so it rides rate 1
// here rather than an unrelated enum slot.
func (s *Server) lootQualityDropRate(quality uint32) float64 {
	switch quality {
	case 0:
		return s.Config.RateDropItemPoor
	case 1:
		return s.Config.RateDropItemNormal
	case 2:
		return s.Config.RateDropItemUncommon
	case 3:
		return s.Config.RateDropItemRare
	case 4:
		return s.Config.RateDropItemEpic
	case 5:
		return s.Config.RateDropItemLegendary
	case 6:
		return s.Config.RateDropItemArtifact
	}
	return 1
}

func (s *Server) fillLootTemplate(ctx context.Context, wdb *sql.DB, table string, lootID int64, lootMode uint32, loot *activeLootState) {
	var slot, qidx uint8
	s.fillLootTemplateDepth(ctx, wdb, table, lootID, lootMode, loot, &slot, &qidx, 0, 0, lootTemplateRatesAllowed(table))
	loot.NormalSlotCount = slot
}

// bindLootSoulboundTradeable mirrors the allowedLooters arm of Player::StoreNewItem
// (Player.cpp:12147-12163): when a fresh (non-stack) item is created from a loot
// row whose allowed-looter set holds more than one player, and the template is
// non-stackable and binds on pickup, the item becomes BoP-tradeable —
// ITEM_FIELD_FLAG_BOP_TRADEABLE (0x100) is set, CREATE_PLAYED_TIME
// (item_instance.playedTime) seeds the owner's total played time, and the looter
// set persists in item_soulbound_trade_data (CHAR_INS_ITEM_BOP_TRADE), opening
// the 2h trade window (Item::SetSoulboundTradeable, Item.cpp:1171).
// C++ reads pItem->IsSoulBound() after StoreItem bound it; StoreItem binds
// BIND_WHEN_PICKED_UP (1) and BIND_QUEST_ITEM (4) at store (Player.cpp:12216),
// so the Go twin tests the template bonding directly — Go defers the
// soulbound flag to first use, and the flag must be present here for the
// trade-path soulbound arm to see the item at all.
func (s *session) bindLootSoulboundTradeable(ctx context.Context, ownerGUID, itemGUID uint64, itemEntry uint32, allowedLooters []uint64) {
	if len(allowedLooters) <= 1 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var stackable, bonding int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(stackable,1), COALESCE(Bonding,0) FROM item_template WHERE entry = ?`, itemEntry).Scan(&stackable, &bonding); err != nil {
		return
	}
	if stackable != 1 || (bonding != 1 && bonding != 4) {
		return
	}
	var playedTime uint32
	if s.player != nil && ownerGUID == s.playerGUID {
		s.updatePlayedTime(time.Now())
		playedTime = s.player.TotalPlayedTime
	} else if ts := s.server.findSessionByGUID(ownerGUID); ts != nil && ts.player != nil {
		ts.updatePlayedTime(time.Now())
		playedTime = ts.player.TotalPlayedTime
	}
	cdb := s.server.CharactersStore.DB
	if _, err := cdb.ExecContext(ctx, `UPDATE item_instance SET flags = flags | ?, playedTime = ? WHERE guid = ?`, int64(itemInstanceFlagSoulbound|itemInstanceFlagBOPTradeable), playedTime, itemGUID); err != nil {
		return
	}
	var sb strings.Builder
	for i, g := range allowedLooters {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(strconv.FormatUint(g, 10))
	}
	_, _ = cdb.ExecContext(ctx, `INSERT INTO item_soulbound_trade_data (itemGuid, allowedPlayers) VALUES (?, ?)`, itemGUID, sb.String())
}

// recordLootAllowedLooters mirrors the group arm of Loot::FillLoot (Loot.cpp:211-220):
// every group member in the same map is walked through FillNotNormalLootFor, and
// members at group-reward distance of the looted object are recorded as allowed
// looters on each visible normal item (Loot.cpp:343-344). The set is bound onto
// the created item at delivery (Player::StoreNewItem, Player.cpp:12147) to drive
// the 2h BoP-tradeable window. Go fills lazily at first open, so "present at
// looting" reads the members in range at fill time — a member in range at kill
// time who left before the first open is not recorded (standing delta of the
// lazy fill). The solo/personal arm (Loot.cpp:232) records only the opener;
// with a single looter the StoreNewItem size>1 gate never fires, so it is a
// deliberate no-op here.
func (s *Server) recordLootAllowedLooters(ctx context.Context, loot *activeLootState, opener *session, tx, ty, tz float32) {
	if s == nil || loot == nil || opener == nil || opener.player == nil || len(loot.Items) == 0 || opener.groupID == 0 {
		return
	}
	members := []*session{opener}
	for _, m := range s.getGroupSessions(opener.groupID) {
		if m == nil || m.player == nil || m.playerGUID == opener.playerGUID {
			continue
		}
		// Loot.cpp:217: the walk covers members in the same map...
		if m.player.Map != loot.MapID || m.player.InstanceID != loot.InstanceID {
			continue
		}
		// ...with presentAtLooting = IsAtGroupRewardDistance (Player.cpp:24160):
		// same map+instance, within MaxGroupXPDistance of the looted object
		// (dungeons always qualify, Player.cpp:24168-24169); a dead member's
		// distance is measured from their corpse (groupRewardAnchorPos).
		mx, my, mz := groupRewardAnchorPos(m)
		if !opener.isDungeonMap(loot.MapID) && adjustedDistance3D(distance3D(mx, my, mz, tx, ty, tz), groupRewardAnchorReach(m), s.lootSourceReach(loot)) > float64(s.Config.MaxGroupXPDistance) {
			continue
		}
		members = append(members, m)
	}
	// Prefetch the template fields the AllowedForPlayer arms read (one query
	// per item instead of per member).
	type visibleTmpl struct {
		flags2, flags, class, bonding int64
		requiredSkill, spell2         int64
	}
	tmpls := make(map[uint32]visibleTmpl, len(loot.Items))
	for _, it := range loot.Items {
		if it.FreeForAll {
			continue
		}
		if _, ok := tmpls[it.ItemEntry]; ok {
			continue
		}
		var t visibleTmpl
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			_ = s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(FlagsExtra,0), COALESCE(Flags,0), COALESCE(Class,0), COALESCE(Bonding,0), COALESCE(RequiredSkill,0), COALESCE(spellid_2,0) FROM item_template WHERE entry = ?`, it.ItemEntry).Scan(&t.flags2, &t.flags, &t.class, &t.bonding, &t.requiredSkill, &t.spell2)
		}
		tmpls[it.ItemEntry] = t
	}
	for _, m := range members {
		team := playerTeam(m.player.Race)
		for slot, it := range loot.Items {
			if it.FreeForAll {
				continue
			}
			t := tmpls[it.ItemEntry]
			// Loot.cpp:65-70: faction-flagged items hidden from the other team.
			if (t.flags2&0x01 != 0 && team != teamHorde) || (t.flags2&0x02 != 0 && team != teamAlliance) {
				continue
			}
			// Loot.cpp:73-81: the master-looter early-true leg — the master
			// looter sees everything but quest-gated items.
			masterSees := false
			s.groupsMu.Lock()
			grp := s.groups[m.groupID]
			s.groupsMu.Unlock()
			if grp != nil && grp.MasterLooter == m.playerGUID && it.CustomFlags&itemFlagsCuIgnoreQuestStatus == 0 && !it.NeedsQuest && it.StartQuest == 0 {
				masterSees = true
			}
			if !masterSees {
				// Loot.cpp:83-90: unusable-recipe arms.
				if t.flags&0x02000000 != 0 {
					skilled := false
					for _, sk := range m.player.Skills {
						if uint32(sk.Skill) == uint32(t.requiredSkill) {
							skilled = true
							break
						}
					}
					if t.requiredSkill == 0 || !skilled || playerHasSpell(m.player, uint32(t.spell2)) {
						continue
					}
				}
				if t.class == 9 && t.bonding == 1 && t.spell2 != 0 && playerHasSpell(m.player, uint32(t.spell2)) {
					continue
				}
				// Loot.cpp:92-93: quest-gated arm.
				if it.CustomFlags&itemFlagsCuIgnoreQuestStatus == 0 && (it.NeedsQuest || (it.StartQuest != 0 && m.questStatusNotNone(ctx, it.StartQuest))) && !m.hasQuestForItem(ctx, it.ItemEntry) {
					continue
				}
			}
			dup := false
			for _, g := range it.AllowedLooters {
				if g == m.playerGUID {
					dup = true
					break
				}
			}
			if !dup {
				it.AllowedLooters = append(it.AllowedLooters, m.playerGUID)
				loot.Items[slot] = it
			}
		}
	}
}

// lootMaxDuplicates mirrors the Creature.cpp:485 / GameObject.cpp:404 gate:
// loot.maxDuplicates is 3 when the loot's map Is25ManRaid(), else the
// Loot.cpp:108 default of 1. raidDifficulty is the map's frozen
// spawnMode (Map::Is25ManRaid, Map.cpp:4254-4258), read by callers via
// playerSpawnMode — not the opener's mutable RaidDifficulty setting
// (DBCEnums.h:287: RAID_DIFFICULTY_25MAN_NORMAL=1, _25MAN_HEROIC=3 —
// bit 0 set, matching RaidDifficulty25ManMask).
func (s *Server) lootMaxDuplicates(mapID uint32, raidDifficulty uint8) uint8 {
	if raidDifficulty&RaidDifficulty25ManMask == 0 || s == nil || s.Data == nil {
		return 1
	}
	if entry, ok, err := s.Data.Map(mapID); err == nil && ok && entry.IsRaid() {
		return 3
	}
	return 1
}

func (s *Server) fillLootTemplateDepth(ctx context.Context, wdb *sql.DB, table string, lootID int64, lootMode uint32, loot *activeLootState, slot, qidx *uint8, groupSel uint8, depth int, rates bool) {
	switch table {
	case "creature_loot_template", "gameobject_loot_template", "skinning_loot_template",
		"pickpocketing_loot_template", "reference_loot_template", "spell_loot_template",
		"item_loot_template", "disenchant_loot_template", "prospecting_loot_template",
		"milling_loot_template":
	default:
		return
	}
	if depth > maxLootReferenceDepth || wdb == nil {
		return
	}
	rows := loadLootTemplateRows(ctx, wdb, table, lootID, lootMode)

	// Rolling non-grouped items first (LootMgr.cpp:574-597); references never
	// join groups (LootTemplate::AddEntry, LootMgr.cpp:522-535). A non-zero
	// groupSel selects a single group of the referenced template and skips
	// the non-grouped entries entirely (LootTemplate::Process,
	// LootMgr.cpp:562-572: Groups[groupId-1]->Process): a reference row's
	// own groupid is the selector, not a group membership.
	var groups []*lootGroup
	groupIndex := make(map[uint8]*lootGroup)
	for i := range rows {
		row := &rows[i]
		if row.lootMode&lootMode == 0 {
			continue
		}
		// Reference rows always live in Entries, never in groups
		// (LootTemplate::AddEntry, LootMgr.cpp:522-535); a group-selected
		// Process skips Entries entirely (LootMgr.cpp:562-572).
		if row.reference > 0 {
			if groupSel != 0 {
				continue
			}
			if !lootRowTakesChance(row.chance, s.lootReferenceDropRate(rates)) {
				continue
			}
			// Reference multiplicator: maxcount loops over the referenced
			// template (LootMgr.cpp:587-591); the reference row's own groupid
			// selects the group inside the referenced template.
			// RATE_DROP_ITEM_REFERENCED_AMOUNT scales the loop bound —
			// unconditional in C++ (the config defaults to 1), not gated
			// on the rates flag.
			maxcount := uint32(float64(row.maxCount) * s.Config.RateDropItemReferencedAmount)
			for n := uint32(0); n < maxcount; n++ {
				s.fillLootTemplateDepth(ctx, wdb, "reference_loot_template", int64(row.reference), lootMode, loot, slot, qidx, row.groupID, depth+1, rates)
			}
			continue
		}
		if groupSel != 0 && row.groupID != groupSel {
			continue
		}
		if row.groupID == 0 {
			if !lootRowTakesChance(row.chance, s.lootQualityDropRate(row.quality)) {
				continue
			}
			s.addLootTemplateRow(ctx, wdb, loot, slot, qidx, row)
			continue
		}
		g := groupIndex[row.groupID]
		if g == nil {
			g = &lootGroup{groupID: row.groupID}
			groupIndex[row.groupID] = g
			groups = append(groups, g)
		}
		if row.chance != 0 {
			g.explicit = append(g.explicit, row)
		} else {
			g.equal = append(g.equal, row)
		}
	}

	// Now processing groups, in ascending groupid order like the C++ Groups
	// vector (LootMgr.cpp:599-601).
	sort.Slice(groups, func(i, j int) bool { return groups[i].groupID < groups[j].groupID })
	for _, g := range groups {
		if row := g.roll(loot); row != nil {
			s.addLootTemplateRow(ctx, wdb, loot, slot, qidx, row)
		}
	}
}

// lootGroup mirrors LootTemplate::LootGroup (LootMgr.h): entries with an
// explicit chance roll sequentially, zero-chance entries share one equal
// pick. At most one entry per group drops.
type lootGroup struct {
	groupID  uint8
	explicit []*lootTemplateRow
	equal    []*lootTemplateRow
}

// roll mirrors LootTemplate::LootGroup::Roll (LootMgr.cpp:375-397): the first
// explicitly-chanced entry whose running chance subtraction drops below zero
// wins (chance >= 100 wins immediately); otherwise one equal-chanced entry is
// picked at random. Entries already present maxDuplicates times in the loot
// are excluded, mirroring LootGroupInvalidSelector (LootMgr.cpp:58-76);
// the lootmode arm of that selector is applied at load time and conditions
// have no Go model.
func (g *lootGroup) roll(loot *activeLootState) *lootTemplateRow {
	maxDup := loot.MaxDuplicates
	if maxDup < 1 {
		maxDup = 1 // Loot::Loot (Loot.cpp:108): maxDuplicates defaults to 1
	}
	if len(g.explicit) > 0 {
		roll := rand.Float64() * 100
		for _, row := range g.explicit {
			if lootItemCopies(loot, row.itemID) >= maxDup {
				continue
			}
			if row.chance >= 100 {
				return row
			}
			roll -= row.chance
			if roll < 0 {
				return row
			}
		}
	}
	var candidates []*lootTemplateRow
	for _, row := range g.equal {
		if lootItemCopies(loot, row.itemID) < maxDup {
			candidates = append(candidates, row)
		}
	}
	if len(candidates) > 0 {
		return candidates[rand.Intn(len(candidates))]
	}
	return nil
}

// lootItemCopies counts normal-slot copies of itemID already in the loot,
// for the LootGroupInvalidSelector maxDuplicates arm (LootMgr.cpp:66-71):
// an entry is excluded once foundDuplicates reaches maxDuplicates.
func lootItemCopies(loot *activeLootState, itemID uint32) uint8 {
	var n uint8
	for _, it := range loot.Items {
		if it.ItemEntry == itemID {
			n++
		}
	}
	return n
}

// lootRowTakesChance mirrors LootStoreItem::Roll (LootMgr.cpp:281-295): a
// flat roll against the row chance scaled by the rate multiplier — the
// quality rate for plain rows, RATE_DROP_ITEM_REFERENCED for reference
// rows (the callers pick the arm). Grouped entries roll without rates
// (LootGroup::Roll, LootMgr.cpp:375-397, has no rate arm).
func lootRowTakesChance(chance, rateMult float64) bool {
	if chance >= 100 {
		return true
	}
	return rand.Float64()*100 < chance*rateMult
}

// addLootTemplateRow mirrors the count/stack arms of Loot::AddItem
// (Loot.cpp:144-152): the rolled count is split into max-stack-sized rows
// (ItemTemplate::GetMaxStackSize, ItemTemplate.h:688 — Stackable <= 0 means
// effectively unlimited, so an unknown maxStack disables splitting).
// addLootTemplateRow mirrors Loot::AddItem (Loot.cpp:141-186) driving the
// LootItem constructor once per generated stack: the random-enchant arms
// (Loot.cpp:46-47) roll per LootItem, so multi-stack rows roll each stack.
func (s *Server) addLootTemplateRow(ctx context.Context, wdb *sql.DB, loot *activeLootState, slot, qidx *uint8, row *lootTemplateRow) {
	count := row.minCount
	if row.maxCount > row.minCount {
		count += uint32(rand.Intn(int(row.maxCount - row.minCount + 1)))
	}
	// Loot::AddItem (Loot.cpp:143-149): count = urand(mincount, maxcount)
	// with no minimum-1 clamp — a zero roll yields zero stacks and the row
	// is dropped entirely.
	if count == 0 {
		return
	}
	// Loot::AddItem (Loot.cpp:143-149) with ItemTemplate::GetMaxStackSize
	// (ItemTemplate.h:686-688): the effective max stack is 0x7FFFFFFF-1
	// (unlimited) when Stackable is <= 0 or INT32_MAX, else exactly
	// Stackable — including 1 for non-stackables, which splits a count>1
	// roll into count single-count stacks. Go's COALESCE yields 0 for an
	// unknown template, which takes the unlimited arm like C++'s <= 0.
	stacks := uint32(1)
	if row.maxStack != 0 {
		stacks = count / row.maxStack
		if count%row.maxStack != 0 {
			stacks++
		}
	}
	for i := uint32(0); i < stacks; i++ {
		c := count - i*row.maxStack
		if row.maxStack > 0 && c > row.maxStack {
			c = row.maxStack
		}
		suffix, propID := s.rollLootRandomMods(ctx, wdb, row)
		storeLootTemplateRow(loot, slot, qidx, row.itemID, c, row.displayID, row.quality, row.startQuest, row.customFlags, row.questRequired, row.flags&itemFlagMultiDrop != 0, suffix, propID)
	}
}

// validLootTemplateRow mirrors LootStoreItem::IsValid (LootMgr.cpp:297-365):
// rows C++ rejects at load time with an sql.sql error are skipped. The
// reference arm (chance==0) is subsumed by Go's lootRowTakesChance check at
// roll time for the template path; the flat fishing path applies the same
// filter inline.
func validLootTemplateRow(r *lootTemplateRow) bool {
	if r.reference != 0 {
		// LootMgr.cpp:349-355: a zero-chance reference is skipped (the
		// needs_quest-on-reference warning is log-only; Go ignores the
		// flag on reference rows the same way).
		return r.chance != 0
	}
	if r.minCount == 0 {
		return false
	}
	if !r.hasTemplate {
		return false
	}
	// LootMgr.cpp:316-321: zero chance is allowed for grouped entries
	// only — the equal-chanced group pick.
	if r.chance == 0 && r.groupID == 0 {
		return false
	}
	if r.chance != 0 && r.chance < 0.000001 {
		return false
	}
	if r.maxCount < r.minCount {
		return false
	}
	return true
}

// loadLootTemplateRows loads one loot template table's rows for an entry.
// The full column set degrades through the two historical fallbacks when the
// world schema lacks the newer columns (matching the pre-existing
// isMissingColumn fallbacks at the call sites).
func loadLootTemplateRows(ctx context.Context, wdb *sql.DB, table string, lootID int64, lootMode uint32) []lootTemplateRow {
	// C++ LootStore::LoadLootTable (LootMgr.cpp:135) has no ORDER BY: the
	// template rows reach AddEntry/Process in DB natural order, and the
	// LootGroup::Roll cumulative-chance arm (LootMgr.cpp:382-392) is
	// order-sensitive, so Go must not reorder by Item either.
	full := `SELECT l.Item, l.Reference, l.Chance, l.MinCount, l.MaxCount, COALESCE(t.displayid, 0), COALESCE(t.Quality, 0),
			COALESCE(l.QuestRequired, 0), COALESCE(t.StartQuest, 0), COALESCE(t.flagsCustom, 0),
			COALESCE(l.LootMode, 1), COALESCE(l.GroupId, 0), COALESCE(t.Stackable, 0), COALESCE(t.Flags, 0),
			COALESCE(t.RandomProperty, 0), COALESCE(t.RandomSuffix, 0), COALESCE(t.ItemLevel, 0), COALESCE(t.InventoryType, 0),
			t.entry IS NOT NULL
		FROM ` + table + ` AS l
		LEFT JOIN item_template AS t ON t.entry = l.Item
		WHERE l.Entry = ?`
	rows, err := wdb.QueryContext(ctx, full, lootID)
	if err != nil && isMissingColumn(err) {
		rows, err = wdb.QueryContext(ctx, `SELECT l.Item, l.Chance, l.MinCount, l.MaxCount, COALESCE(t.displayid, 0), COALESCE(t.Quality, 0),
				COALESCE(l.QuestRequired, 0), COALESCE(t.StartQuest, 0), COALESCE(t.flagsCustom, 0)
			FROM `+table+` AS l
			LEFT JOIN item_template AS t ON t.entry = l.Item
			WHERE l.Entry = ?`, lootID)
	}
	if err != nil && isMissingColumn(err) {
		rows, err = wdb.QueryContext(ctx, `SELECT l.Item, l.Chance, l.MinCount, l.MaxCount, COALESCE(t.displayid, 0), 0,
					0, 0, 0
			FROM `+table+` AS l
			LEFT JOIN item_template AS t ON t.entry = l.Item
			WHERE l.Entry = ?`, lootID)
	}
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []lootTemplateRow
	for rows.Next() {
		var r lootTemplateRow
		var itemID, reference, minCount, maxCount, displayID, quality int64
		var questRequired, startQuest, customFlags, lootModeRow, groupID, maxStack, flags int64
		var tplRandomProp, tplRandomSuffix, tplItemLevel, tplInvType, tplHasTemplate int64
		var chance float64
		cols, colErr := rows.Columns()
		if colErr != nil {
			continue
		}
		var scanErr error
		if len(cols) >= 19 {
			scanErr = rows.Scan(&itemID, &reference, &chance, &minCount, &maxCount, &displayID, &quality,
				&questRequired, &startQuest, &customFlags, &lootModeRow, &groupID, &maxStack, &flags,
				&tplRandomProp, &tplRandomSuffix, &tplItemLevel, &tplInvType, &tplHasTemplate)
		} else {
			// Either historical fallback shape (9 selected columns); the
			// unselected generation columns keep their neutral defaults.
			scanErr = rows.Scan(&itemID, &chance, &minCount, &maxCount, &displayID, &quality,
				&questRequired, &startQuest, &customFlags)
			lootModeRow = int64(lootMode)
			tplHasTemplate = 1
		}
		if scanErr != nil {
			continue
		}
		r.itemID = uint32(itemID)
		r.reference = uint32(reference)
		r.chance = chance
		r.minCount = uint32(minCount)
		r.maxCount = uint32(maxCount)
		r.displayID = uint32(displayID)
		r.quality = uint32(quality)
		r.questRequired = questRequired != 0
		r.startQuest = uint32(startQuest)
		r.customFlags = uint32(customFlags)
		r.lootMode = uint32(lootModeRow)
		r.groupID = uint8(groupID)
		r.maxStack = uint32(maxStack)
		r.flags = uint32(flags)
		r.randomProperty = int32(tplRandomProp)
		r.randomSuffix = int32(tplRandomSuffix)
		r.itemLevel = uint32(tplItemLevel)
		r.invType = uint32(tplInvType)
		r.hasTemplate = tplHasTemplate != 0
		// LootStoreItem::IsValid (LootMgr.cpp:297-365) skips invalid rows
		// at load time; Go loads lazily per fill, so the filter applies
		// here before the rows reach the roll.
		if !validLootTemplateRow(&r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// randomEnchantMod is one row of item_enchantment_template, mirroring the
// EnchStoreItem list in ItemEnchantmentMgr.cpp (LoadRandomEnchantmentsTable).
type randomEnchantMod struct {
	ench   uint32
	chance float32
}

// randomEnchantTable mirrors C++'s static RandomItemEnch
// (ItemEnchantmentMgr.cpp): the item_enchantment_template rows are loaded
// once and reloaded on `.reload item_enchantment_template`.
var randomEnchantTable = struct {
	sync.RWMutex
	mods map[uint32][]randomEnchantMod
	gen  uint64
}{mods: make(map[uint32][]randomEnchantMod)}

// invalidateRandomEnchantTable drops the cached item_enchantment_template
// rows so the next roll re-reads the table (the reload arm is otherwise a
// plain DB probe, like the rest of the C++ flat arms).
func invalidateRandomEnchantTable() {
	randomEnchantTable.Lock()
	randomEnchantTable.mods = make(map[uint32][]randomEnchantMod)
	randomEnchantTable.gen++
	randomEnchantTable.Unlock()
}

// randomEnchantModsFor returns the cached (or freshly loaded)
// item_enchantment_template rows for one template entry, mirroring
// LoadRandomEnchantmentsTable's chance filter (0.000001 < chance <= 100).
func randomEnchantModsFor(ctx context.Context, wdb *sql.DB, entry uint32) []randomEnchantMod {
	randomEnchantTable.RLock()
	mods, ok := randomEnchantTable.mods[entry]
	gen := randomEnchantTable.gen
	randomEnchantTable.RUnlock()
	if ok {
		return mods
	}
	if wdb == nil {
		return nil
	}
	rows, err := wdb.QueryContext(ctx, `SELECT ench, chance FROM item_enchantment_template WHERE entry = ?`, entry)
	if err != nil {
		// A failed load caches nothing: C++ clear()s and reloads the
		// whole table (ItemEnchantmentMgr.cpp:51), so a transient
		// failure never sticks for the server's lifetime.
		return nil
	}
	var loaded []randomEnchantMod
	for rows.Next() {
		var ench int64
		var chance float64
		if rows.Scan(&ench, &chance) != nil {
			continue
		}
		// chance is float in C++ (ItemEnchantmentMgr.cpp:32,64); the
		// filter compares in float32, so a DB value of exactly
		// float32(1e-6) is dropped exactly as C++ drops it.
		if c := float32(chance); c > 0.000001 && c <= 100 {
			loaded = append(loaded, randomEnchantMod{ench: uint32(ench), chance: c})
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return nil
	}
	randomEnchantTable.Lock()
	if cached, ok := randomEnchantTable.mods[entry]; ok {
		randomEnchantTable.Unlock()
		return cached
	}
	if randomEnchantTable.gen == gen {
		randomEnchantTable.mods[entry] = loaded
	}
	randomEnchantTable.Unlock()
	return loaded
}

// rollLootRandomMods mirrors the LootItem constructor's random-enchant arms
// (Loot.cpp:46-47): randomSuffix = GenerateEnchSuffixFactor(itemid),
// randomPropertyId = GenerateItemRandomPropertyId(itemid), rolled once per
// LootItem at fill time.
//
// GenerateItemRandomPropertyId (ItemEnchantmentMgr.cpp:122-166): no template
// RandomProperty/RandomSuffix column set returns 0; both set is a DB error
// returning 0; otherwise the template's column picks the weighted entry from
// item_enchantment_template (GetItemEnchantMod, :82-120, including its
// second-chance leg), which must exist in the matching DBC — positive for
// ItemRandomProperties.dbc, negative for ItemRandomSuffix.dbc.
// GenerateEnchSuffixFactor (:168-245) only applies when RandomSuffix is set
// and resolves the RandPropPoints.dbc slot for the item's level, quality
// and inventory type (ResolveItemSuffixFactor ports that tail exactly).
func (s *Server) rollLootRandomMods(ctx context.Context, wdb *sql.DB, row *lootTemplateRow) (uint32, int32) {
	// GenerateEnchSuffixFactor (ItemEnchantmentMgr.cpp:168-245) is
	// computed independently of the property roll (Loot.cpp:46-47):
	// a both-set template, a missed roll, or a DBC miss still ships
	// the factor in the loot packet.
	var suffixFactor uint32
	if s != nil && row.randomSuffix != 0 {
		suffixFactor = ResolveItemSuffixFactor(s.Data, row.itemLevel, row.quality, row.invType, uint32(row.randomSuffix))
	}
	if row.randomProperty == 0 && row.randomSuffix == 0 {
		return 0, 0
	}
	if row.randomProperty != 0 && row.randomSuffix != 0 {
		if s != nil {
			s.debug("loot random template error", "entry", row.itemID, "randomProperty", row.randomProperty, "randomSuffix", row.randomSuffix)
		}
		return suffixFactor, 0
	}
	entry := row.randomProperty
	if entry == 0 {
		entry = row.randomSuffix
	}
	// GetItemEnchantMod (ItemEnchantmentMgr.cpp:81-120) takes int32:
	// entry == -1 returns 0 silently, other negatives miss the store;
	// neither draws RNG. A missing entry likewise returns before the
	// roll (Go cannot tell missing from all-chances-filtered, so the
	// filtered-empty case also skips the draws C++ would make).
	var mods []randomEnchantMod
	if entry > 0 {
		mods = randomEnchantModsFor(ctx, wdb, uint32(entry))
	}
	if len(mods) == 0 {
		return suffixFactor, 0
	}
	ench := uint32(0)
	hit := false
	// GetItemEnchantMod's first leg: rand_chance() is rand_norm()*100;
	// fCount accumulates in float32 (ItemEnchantmentMgr.cpp:93).
	dRoll := rand.Float64() * 100
	var fCount float32
	for _, m := range mods {
		fCount += m.chance
		if float64(fCount) > dRoll {
			ench, hit = m.ench, true
			break
		}
	}
	if !hit {
		// The second-chance leg (:105-114), reached only when the
		// chances sum below 100. C++ divides integers:
		// (irand(0, floor(fCount*100)+1)) / 100 with irand inclusive
		// both ends, so dRoll is a whole number 0..floor(fCount) —
		// a sub-1% table always picks its first entry.
		dRoll = float64(rand.Intn(int(math.Floor(float64(fCount*100)))+2) / 100)
		fCount = 0
		for _, m := range mods {
			fCount += m.chance
			if float64(fCount) > dRoll {
				ench, hit = m.ench, true
				break
			}
		}
	}
	if !hit || ench == 0 {
		// A rolled ench == 0 row returns 0 from C++ at once; the DBC
		// lookup of 0 then fails in GenerateItemRandomPropertyId.
		return suffixFactor, 0
	}
	if s == nil || s.Data == nil {
		return suffixFactor, 0
	}
	if row.randomProperty != 0 {
		if _, found, err := s.Data.ItemRandomProperties(ench); err != nil || !found {
			return suffixFactor, 0
		}
		return 0, int32(ench)
	}
	if _, found, err := s.Data.ItemRandomSuffix(ench); err != nil || !found {
		return suffixFactor, 0
	}
	return suffixFactor, -int32(ench)
}

type lootObjectKey struct {
	MapID      uint32
	InstanceID uint32
	GUID       uint64
}

type lootRollKey struct {
	Object lootObjectKey
	Slot   uint32
}

func (l *activeLootState) objectKey() lootObjectKey {
	return lootObjectKey{MapID: l.MapID, InstanceID: l.InstanceID, GUID: l.TargetGUID}
}

type lootOwnerState struct {
	PlayerGUID uint64
	GroupID    uint64
}

func (s *Server) creatureLootAllowed(mapID, instanceID uint32, targetGUID, standardGUID, playerGUID, groupID uint64) bool {
	if s == nil {
		return false
	}
	s.lootMu.Lock()
	owner, found := s.creatureLootOwners[lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: targetGUID}]
	if !found {
		owner, found = s.creatureLootOwners[lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: standardGUID}]
	}
	s.lootMu.Unlock()
	if !found {
		return true
	}
	if owner.GroupID != 0 {
		return groupID == owner.GroupID
	}
	return playerGUID == owner.PlayerGUID
}

// creatureLootSparkleVisible mirrors Player::isAllowedToLoot (Player.cpp:18104-18150)
// as consulted by Unit::BuildValuesUpdateBlockForPlayer's UNIT_DYNAMIC_FLAGS arm
// (Unit.cpp:13921-13931): the UNIT_DYNFLAG_LOOTABLE bit is masked per viewer, so a
// corpse only sparkles for players who may actually loot it. Only the arms Go can
// model are evaluated:
//   - the pending-bind arm (Player.cpp:18107): while the instance-lock
//     warning query is outstanding (HasPendingBind) the corpse never
//     sparkles for that viewer, before any loot-record check;
//   - the fully-looted arm (Player.cpp:18109): motion.Looted (set by clearCreatureLoot)
//     or a loot store with no rows left hides the sparkle for everyone;
//   - the group loot-method ladder (Player.cpp:18125-18147): MASTER_LOOT and
//     FREE_FOR_ALL show the sparkle to every group member; ROUND_ROBIN shows it to
//     the round-robin holder (or everyone while no holder is assigned / anyone with
//     a personal row); GROUP_LOOT and NEED_BEFORE_GREED show it to the round-robin
//     holder, to everyone while an over-threshold row stands (rolls are about to
//     launch), or to anyone with a personal row. A solo tap shows the sparkle to
//     the tapper only (Player.cpp:18124); the skinning arm (Player.cpp:18118) rides
//     the same leg because Go stores the skinner as a GroupID-0 owner.
//   - no owner on record hides the sparkle when the store is filled
//     (Player.cpp:18123-18124: a null recipient fails both the solo and
//     grouped checks); only the not-yet-filled store stays visible.
//
// Loot::hasItemForAll / hasItemFor / hasOverThresholdItem (Loot.cpp:516-585) feed the
// personal-row arms from the server loot store; when the store has no rows yet (Go
// fills loot lazily at first open) the personal arms default to visible.
// Documented no-bridge arms: LootItem conditions (Loot.cpp:519, no Go condition model — every row counts as
// unconditional), the isDead arm (Go only broadcasts LOOTABLE on death paths, where
// C++'s arm is definitionally true), and IsDamageEnoughForLootingAndReward (the kill
// path already sheds LOOTABLE|TAPPED on a failed requirement, kill.go).
func (s *Server) creatureLootSparkleVisible(mapID, instanceID uint32, targetGUID, viewerGUID, viewerGroupID uint64, viewerPendingBind bool) bool {
	if s == nil {
		return true
	}
	if viewerPendingBind {
		return false
	}
	if motion := s.findCreatureMotion(mapID, instanceID, targetGUID); motion != nil && motion.Looted {
		return false
	}
	s.lootMu.Lock()
	key := lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: targetGUID}
	owner, found := s.creatureLootOwners[key]
	loot := s.creatureLoot[key]
	if low, entry := uint32(targetGUID&0x00FFFFFF), uint32(targetGUID>>24&0x00FFFFFF); !found || loot == nil {
		if std := creatureWorldGUID(low, entry); std != targetGUID {
			skey := lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: std}
			if o, ok := s.creatureLootOwners[skey]; ok && !found {
				owner, found = o, true
			}
			if l := s.creatureLoot[skey]; l != nil && loot == nil {
				loot = l
			}
		}
	}
	s.lootMu.Unlock()
	if loot != nil && lootFullyLooted(loot) {
		return false
	}
	// No loot left for this viewer at all (Player.cpp:18113-18114). Skipped
	// while the store has no rows: Go fills lazily at first open, so an
	// unfilled store must not hide the sparkle.
	if loot != nil && !lootHasItemForAll(loot) && !lootHasItemForViewer(loot, viewerGUID) {
		return false
	}
	if !found {
		// Player::isAllowedToLoot (Player.cpp:18123-18124): with no loot
		// recipient a solo viewer fails `this == GetLootRecipient()` and a
		// grouped viewer fails the recipient-group check, so a filled loot
		// store with no owner on record hides the sparkle. Only the
		// not-yet-filled store (Go fills loot lazily at first open) stays
		// visible.
		return loot == nil
	}
	if owner.GroupID != 0 {
		if viewerGroupID == 0 || viewerGroupID != owner.GroupID {
			return false
		}
		grp := s.getGroup(viewerGroupID)
		if grp == nil {
			return true
		}
		switch grp.LootMethod {
		case 2, 0: // MASTER_LOOT, FREE_FOR_ALL (Player.cpp:18129-18131)
			return true
		case 1: // ROUND_ROBIN (Player.cpp:18132-18137)
			if loot == nil || loot.RoundRobinPlayer == 0 || loot.RoundRobinPlayer == viewerGUID {
				return true
			}
			return lootHasItemForViewer(loot, viewerGUID)
		default: // GROUP_LOOT, NEED_BEFORE_GREED (Player.cpp:18138-18147)
			if loot == nil || loot.RoundRobinPlayer == 0 || loot.RoundRobinPlayer == viewerGUID {
				return true
			}
			if loot.hasOverThresholdItem(grp.LootThreshold) {
				return true
			}
			return lootHasItemForViewer(loot, viewerGUID)
		}
	}
	return viewerGUID == owner.PlayerGUID
}

// lootHasItemForAll mirrors Loot::hasItemForAll (Loot.cpp:516-526): gold or any
// unlooted, non-free-for-all row. Go deletes taken rows from the Items map, so
// presence implies !is_looted.
func lootHasItemForAll(loot *activeLootState) bool {
	if loot == nil {
		return false
	}
	if loot.Money != 0 {
		return true
	}
	for _, it := range loot.Items {
		if !it.FreeForAll {
			return true
		}
	}
	return false
}

// lootHasItemForViewer mirrors Loot::hasItemFor (Loot.cpp:529-564): the
// viewer's own free-for-all copies they have not taken yet, or any quest
// row. Per-viewer quest visibility (AllowedForPlayer) is approximated by
// row presence — the real check needs a DB-backed quest evaluation per
// broadcast viewer.
func lootHasItemForViewer(loot *activeLootState, viewerGUID uint64) bool {
	if loot == nil {
		return false
	}
	for idx, it := range loot.QuestItems {
		// Loot::hasItemFor (Loot.cpp:533-543): the quest leg counts only
		// the viewer's own qitem copy — a free-for-all quest row the
		// viewer already took (qitem->is_looted, mirrored by
		// QuestFFATaken) no longer counts for them, even though the
		// shared row survives for the other viewers. Non-free-for-all
		// quest rows are deleted on take, so presence is the take check
		// there.
		if it.FreeForAll && loot.QuestFFATaken[idx] != nil && loot.QuestFFATaken[idx][viewerGUID] {
			continue
		}
		return true
	}
	for slot, it := range loot.Items {
		if it.FreeForAll && !loot.FFATaken[slot][viewerGUID] {
			return true
		}
	}
	return false
}

// withinLootDistance mirrors WorldObject::IsWithinDistInMap(obj,
// INTERACTION_DISTANCE) (Object.cpp:1147): the 5.0-yard interaction check
// adds both combat reaches (Object.cpp:1149-1152), so a large creature stays
// lootable from farther out than a flat 5.0 center-distance check allows.
// The bound is strict < (Position::IsInDist, Position.h:146-148).
func withinLootDistance(s *session, target combatTarget) bool {
	targetReach := float64(target.CombatReach)
	if targetReach <= 0 {
		targetReach = 1.5
	}
	playerReach := 1.5
	if s != nil && s.player != nil && s.player.CombatReach > 0 {
		playerReach = float64(s.player.CombatReach)
	}
	return distance3D(s.player.X, s.player.Y, s.player.Z, target.X, target.Y, target.Z) < 5.0+playerReach+targetReach
}

// sendLootReleaseResponse mirrors Player::SendLootRelease (Player.cpp:8519):
// SMSG_LOOT_RELEASE_RESPONSE carrying the guid and a 1 byte. Player::SendLoot
// answers missing/alive-state/distance failures on the open path with this
// silent release, not a SendLootError.
func (s *session) sendLootReleaseResponse(guid uint64) error {
	buf := protocol.NewBuffer(9)
	buf.WriteU64(guid)
	buf.WriteU8(1)
	return s.write(uint16(protocol.OpcodeSMSG_LOOT_RELEASE_RESPONSE), buf.Bytes(), true)
}

func (l *activeLootState) addViewer(s *session) {
	if l.Viewers == nil {
		l.Viewers = make(map[uint64]*session)
	}
	l.Viewers[s.playerGUID] = s
}

func (l *activeLootState) removeViewer(guid uint64) {
	if l.Viewers != nil {
		delete(l.Viewers, guid)
	}
}

func (l *activeLootState) broadcastRemoved(slot uint8) {
	buf := protocol.NewBuffer(1)
	buf.WriteU8(slot)
	for _, sess := range l.Viewers {
		if sess != nil {
			_ = sess.write(uint16(protocol.OpcodeSMSG_LOOT_REMOVED), buf.Bytes(), true)
		}
	}
}

// questItemMaxStackSize mirrors ItemTemplate::GetMaxStackSize
// (ItemTemplate.h:686-689): a Stackable of 0 or below, or INT32_MAX,
// stacks to 0x7FFFFFFE, not to the raw value.
func questItemMaxStackSize(stackable int64) int64 {
	if stackable == 2147483647 || stackable <= 0 {
		return 0x7FFFFFFE
	}
	return stackable
}

// hasQuestForItem mirrors Player::HasQuestForItem (Player.cpp:16945-16998)
// with turnIn=false: true when the session holds an incomplete quest that
// still needs itemID, either as a RequiredItemId objective (quest-log item
// count below the required count) or as an ItemDrop source item the player
// does not yet own enough of.
func (s *session) hasQuestForItem(ctx context.Context, itemID uint32) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	wdb := s.server.WorldStore.DB
	for qi := range s.player.QuestLog {
		entry := &s.player.QuestLog[qi]
		if entry.QuestID == 0 {
			continue
		}
		status, err := s.characterQuestStatus(ctx, entry.QuestID)
		if err != nil || status != questStatusIncomplete {
			continue
		}
		var reqIDs [6]int64
		var reqCounts [6]int64
		var dropIDs [4]int64
		var dropQty [4]int64
		var questType, questFlags int64
		if err := wdb.QueryRowContext(ctx, `SELECT
				COALESCE(RequiredItemId1, 0), COALESCE(RequiredItemId2, 0), COALESCE(RequiredItemId3, 0),
				COALESCE(RequiredItemId4, 0), COALESCE(RequiredItemId5, 0), COALESCE(RequiredItemId6, 0),
				COALESCE(RequiredItemCount1, 0), COALESCE(RequiredItemCount2, 0), COALESCE(RequiredItemCount3, 0),
				COALESCE(RequiredItemCount4, 0), COALESCE(RequiredItemCount5, 0), COALESCE(RequiredItemCount6, 0),
				COALESCE(ItemDrop1, 0), COALESCE(ItemDrop2, 0), COALESCE(ItemDrop3, 0), COALESCE(ItemDrop4, 0),
				COALESCE(ItemDropQuantity1, 0), COALESCE(ItemDropQuantity2, 0), COALESCE(ItemDropQuantity3, 0), COALESCE(ItemDropQuantity4, 0),
				COALESCE(QuestInfoID, 0), COALESCE(Flags, 0)
			FROM quest_template WHERE ID = ?`, entry.QuestID).Scan(
			&reqIDs[0], &reqIDs[1], &reqIDs[2], &reqIDs[3], &reqIDs[4], &reqIDs[5],
			&reqCounts[0], &reqCounts[1], &reqCounts[2], &reqCounts[3], &reqCounts[4], &reqCounts[5],
			&dropIDs[0], &dropIDs[1], &dropIDs[2], &dropIDs[3],
			&dropQty[0], &dropQty[1], &dropQty[2], &dropQty[3],
			&questType, &questFlags); err != nil {
			continue
		}
		// Player.cpp:16966-16969: a raid-group member hides quests that
		// aren't allowed in raids — unless in a battleground.
		if _, _, _, inBG := battlegroundTypeForMap(s.player.Map); !inBG && !s.questAllowedInRaid(uint32(questType), uint32(questFlags)) {
			continue
		}
		for j := 0; j < 6; j++ {
			if uint32(reqIDs[j]) == itemID && entry.ItemCounts[j] < uint16(reqCounts[j]) {
				return true
			}
		}
		needsDrop := false
		for j := 0; j < 4; j++ {
			if uint32(dropIDs[j]) == itemID {
				needsDrop = true
				break
			}
		}
		if !needsDrop {
			continue
		}
		var maxCount, stackable int64
		if err := wdb.QueryRowContext(ctx, `SELECT COALESCE(MaxCount, 0), COALESCE(Stackable, 1) FROM item_template WHERE entry = ?`, itemID).Scan(&maxCount, &stackable); err != nil {
			continue
		}
		var owned int64
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
				JOIN item_instance AS ii ON ii.guid = ci.item
				WHERE ci.guid = ? AND ii.itemEntry = ?`, s.playerGUID, itemID).Scan(&owned)
		}
		for j := 0; j < 4; j++ {
			if uint32(dropIDs[j]) != itemID {
				continue
			}
			if maxCount > 0 && owned < maxCount {
				return true
			}
			if dropQty[j] > 0 {
				if owned < dropQty[j] {
					return true
				}
			} else if owned < questItemMaxStackSize(stackable) {
				return true
			}
		}
	}
	return false
}

// hasQuestForItemEx mirrors Player::HasQuestForItem (Player.cpp:16945-16998)
// with an excluded quest and the turnIn variant. With turnIn=true a COMPLETE
// quest whose objective counts are already met also claims the item — the
// RewardQuest destroy arm (Player.cpp:15341) passes turnIn=true for required
// items, while the source-item arm (:15352) uses turnIn=false. The per-slot
// second disjunct has no itemid check in the C++, and is mirrored exactly.
func (s *session) hasQuestForItemEx(ctx context.Context, itemID uint32, excludeQuestID uint32, turnIn bool) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	wdb := s.server.WorldStore.DB
	for qi := range s.player.QuestLog {
		entry := &s.player.QuestLog[qi]
		if entry.QuestID == 0 || entry.QuestID == excludeQuestID {
			continue
		}
		status, err := s.characterQuestStatus(ctx, entry.QuestID)
		if err != nil || (status != questStatusIncomplete && !(turnIn && status == questStatusComplete)) {
			continue
		}
		var reqIDs [6]int64
		var reqCounts [6]int64
		var dropIDs [4]int64
		var dropQty [4]int64
		var questType, questFlags int64
		if err := wdb.QueryRowContext(ctx, `SELECT
				COALESCE(RequiredItemId1, 0), COALESCE(RequiredItemId2, 0), COALESCE(RequiredItemId3, 0),
				COALESCE(RequiredItemId4, 0), COALESCE(RequiredItemId5, 0), COALESCE(RequiredItemId6, 0),
				COALESCE(RequiredItemCount1, 0), COALESCE(RequiredItemCount2, 0), COALESCE(RequiredItemCount3, 0),
				COALESCE(RequiredItemCount4, 0), COALESCE(RequiredItemCount5, 0), COALESCE(RequiredItemCount6, 0),
				COALESCE(ItemDrop1, 0), COALESCE(ItemDrop2, 0), COALESCE(ItemDrop3, 0), COALESCE(ItemDrop4, 0),
				COALESCE(ItemDropQuantity1, 0), COALESCE(ItemDropQuantity2, 0), COALESCE(ItemDropQuantity3, 0), COALESCE(ItemDropQuantity4, 0),
				COALESCE(QuestInfoID, 0), COALESCE(Flags, 0)
			FROM quest_template WHERE ID = ?`, entry.QuestID).Scan(
			&reqIDs[0], &reqIDs[1], &reqIDs[2], &reqIDs[3], &reqIDs[4], &reqIDs[5],
			&reqCounts[0], &reqCounts[1], &reqCounts[2], &reqCounts[3], &reqCounts[4], &reqCounts[5],
			&dropIDs[0], &dropIDs[1], &dropIDs[2], &dropIDs[3],
			&dropQty[0], &dropQty[1], &dropQty[2], &dropQty[3],
			&questType, &questFlags); err != nil {
			continue
		}
		// Player.cpp:16966-16969: a raid-group member hides quests that
		// aren't allowed in raids — unless in a battleground.
		if _, _, _, inBG := battlegroundTypeForMap(s.player.Map); !inBG && !s.questAllowedInRaid(uint32(questType), uint32(questFlags)) {
			continue
		}
		for j := 0; j < 6; j++ {
			if (uint32(reqIDs[j]) == itemID && entry.ItemCounts[j] < uint16(reqCounts[j])) ||
				(turnIn && entry.ItemCounts[j] >= uint16(reqCounts[j])) {
				return true
			}
		}
		needsDrop := false
		for j := 0; j < 4; j++ {
			if uint32(dropIDs[j]) == itemID {
				needsDrop = true
				break
			}
		}
		if !needsDrop {
			continue
		}
		var maxCount, stackable int64
		if err := wdb.QueryRowContext(ctx, `SELECT COALESCE(MaxCount, 0), COALESCE(Stackable, 1) FROM item_template WHERE entry = ?`, itemID).Scan(&maxCount, &stackable); err != nil {
			continue
		}
		var owned int64
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
				JOIN item_instance AS ii ON ii.guid = ci.item
				WHERE ci.guid = ? AND ii.itemEntry = ?`, s.playerGUID, itemID).Scan(&owned)
		}
		for j := 0; j < 4; j++ {
			if uint32(dropIDs[j]) != itemID {
				continue
			}
			// The turnIn disjunct carries no MaxCount guard in the C++
			// (Player.cpp:16982): with MaxCount 0 and nothing owned,
			// 0 >= 0 still claims the item.
			if (maxCount > 0 && owned < maxCount) || (turnIn && owned >= maxCount) {
				return true
			}
			if dropQty[j] > 0 {
				if owned < dropQty[j] || turnIn {
					return true
				}
			} else if owned < questItemMaxStackSize(stackable) {
				return true
			}
		}
	}
	return false
}

// lootItemAllowedForPlayer mirrors LootItem::AllowedForPlayer (Loot.cpp:57-95)
// minus the DB-conditions arm (no Go model). The faction arm precedes the
// master-looter leg: faction-flagged items hide from the opposite team
// outright. The master looter sees every non-quest-gated item (the recipe
// arms sit after that early-true leg), and givenByMasterLooter skips the
// master-looter leg per HandleLootMasterGiveOpcode (LootHandler.cpp:454).
// Recipe items hide from players lacking the profession skill or who already
// know the spell, and quest-gated items hide unless the player has a quest
// for the item. A template-lookup failure keeps the item visible: C++
// returns false there, but Go's lookup is a live DB query and a transient
// failure must not delete legit loot (documented delta).
func (s *session) lootItemAllowedForPlayer(ctx context.Context, item lootItem, givenByMasterLooter bool) bool {
	if s == nil || s.player == nil {
		return false
	}
	tmpl, err := s.loadItemQueryData(ctx, item.ItemEntry)
	if err != nil {
		// Loot.cpp:63-65: a null item template fails AllowedForPlayer.
		// Any other load error (an unavailable world store) keeps the
		// fail-open bridge convention.
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		return true
	}
	// Loot.cpp:65-70: not show loot for not own team.
	team := playerTeam(s.player.Race)
	if (tmpl.Flags2&0x01 != 0 && team != teamHorde) || (tmpl.Flags2&0x02 != 0 && team != teamAlliance) {
		return false
	}
	ignoreQuest := item.CustomFlags&itemFlagsCuIgnoreQuestStatus != 0
	// Loot.cpp:73-81: the master looter can see certain items even if the
	// character can't loot them — everything but quest-gated items.
	if !givenByMasterLooter && s.groupID != 0 && s.server != nil {
		s.server.groupsMu.Lock()
		grp := s.server.groups[s.groupID]
		s.server.groupsMu.Unlock()
		if grp != nil && grp.MasterLooter == s.playerGUID {
			if !ignoreQuest && (item.NeedsQuest || item.StartQuest != 0) {
				return false
			}
			return true
		}
	}
	// Loot.cpp:83-84: don't allow loot for players without the profession or
	// those who already know the recipe.
	var recipeSpell uint32
	if len(tmpl.Spells) > 1 && tmpl.Spells[1].ID > 0 {
		recipeSpell = uint32(tmpl.Spells[1].ID)
	}
	hasSkill := func(skillID uint32) bool {
		if skillID == 0 {
			return false
		}
		for _, skill := range s.player.Skills {
			if uint32(skill.Skill) == skillID {
				return true
			}
		}
		return false
	}
	if tmpl.Flags&0x02000000 != 0 { // ITEM_FLAG_HIDE_UNUSABLE_RECIPE
		if !hasSkill(tmpl.RequiredSkill) || playerHasSpell(s.player, recipeSpell) {
			return false
		}
	}
	// Loot.cpp:87-88: don't allow to loot soulbound recipes the player has
	// already learned.
	if tmpl.Class == 9 && tmpl.Bonding == 1 && recipeSpell != 0 && playerHasSpell(s.player, recipeSpell) {
		return false
	}
	// Loot.cpp:92-93: quest-gated items (needs_quest, or StartQuest items for
	// a quest the player has started) are hidden unless the player has a
	// quest that needs the item.
	if !ignoreQuest && (item.NeedsQuest || (item.StartQuest != 0 && s.questStatusNotNone(ctx, item.StartQuest))) && !s.hasQuestForItem(ctx, item.ItemEntry) {
		return false
	}
	return true
}

// lootQuestItemAllowed keeps the old entry point for the quest-item paths;
// it now carries the full AllowedForPlayer model (faction, master-looter,
// recipe, quest arms).
func (s *session) lootQuestItemAllowed(ctx context.Context, item lootItem, givenByMasterLooter bool) bool {
	return s.lootItemAllowedForPlayer(ctx, item, givenByMasterLooter)
}

// questStatusNotNone mirrors the GetQuestStatus(...) != QUEST_STATUS_NONE
// half of the StartQuest arm (Loot.cpp:93): any recorded status (incomplete,
// complete, failed, rewarded) hides the quest-starting item.
func (s *session) questStatusNotNone(ctx context.Context, questID uint32) bool {
	status, err := s.characterQuestStatus(ctx, questID)
	return err == nil && status != 0
}

// viewerQuestLootList mirrors Loot::FillQuestLoot (Loot.cpp:296-332): the
// sorted quest_items indices this viewer may see, gated by AllowedForPlayer
// or the follow-loot-rules group arm (Loot.cpp:307) that lets the master
// looter (or any member under non-master methods) distribute them.
func (s *session) viewerQuestLootList(ctx context.Context, loot *activeLootState) []uint8 {
	if s == nil || loot == nil || len(loot.QuestItems) == 0 {
		return nil
	}
	// Loot::FillLoot personal arm (Loot.cpp:214-232): a personal fill (every
	// fill except creature kills and groupRules chests) generates quest rows
	// for the filler alone — the render looks the quest list up by viewer
	// GUID (Loot.cpp:712-718), so non-fillers see no quest section. This
	// also suppresses the follow-loot-rules master-looter arm for them:
	// non-groupRules chests never run the group distribution calls that
	// would surface those rows (Player.cpp:8614-8627).
	if loot.QuestPersonalGUID != 0 && loot.QuestPersonalGUID != s.playerGUID {
		return nil
	}
	var grp *groupState
	if s.server != nil && s.groupID != 0 {
		s.server.groupsMu.Lock()
		grp = s.server.groups[s.groupID]
		s.server.groupsMu.Unlock()
	}
	indices := make([]uint8, 0, len(loot.QuestItems))
	for idx, item := range loot.QuestItems {
		// A free-for-all quest row stays in QuestItems after a take; the
		// viewer's own copy is gone once QuestFFATaken records it
		// (Player.cpp:25097-25104), so it must not render for them again.
		if item.FreeForAll && loot.QuestFFATaken[idx] != nil && loot.QuestFFATaken[idx][s.playerGUID] {
			continue
		}
		if s.lootQuestItemAllowed(ctx, item, false) {
			indices = append(indices, idx)
			continue
		}
		if item.CustomFlags&itemFlagsCuFollowLootRules != 0 && grp != nil &&
			((grp.LootMethod == 2 && grp.MasterLooter == s.playerGUID) || grp.LootMethod != 2) {
			indices = append(indices, idx)
		}
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	// Loot::FillQuestLoot (Loot.cpp:296-315): no quest rows render once the
	// normal rows fill the 18-row window, and the per-viewer quest list
	// stops once normal + quest rows hit 18. NormalSlotCount mirrors
	// C++ items.size() (captured at fill time; the C++ vector never shrinks
	// on take either).
	room := int(maxNormalLootItems) - int(loot.NormalSlotCount)
	if room <= 0 {
		return nil
	}
	if len(indices) > room {
		indices = indices[:room]
	}
	return indices
}

// broadcastQuestRemoved mirrors Loot::NotifyQuestItemRemoved (Loot.cpp:399):
// every looting player gets SMSG_LOOT_REMOVED with the slot from their own
// quest list (items.size() + their position), since the display slot is
// per-viewer.
func (l *activeLootState) broadcastQuestRemoved(ctx context.Context, questIndex uint8) {
	for _, sess := range l.Viewers {
		if sess == nil {
			continue
		}
		for pos, idx := range sess.viewerQuestLootList(ctx, l) {
			if idx == questIndex {
				buf := protocol.NewBuffer(1)
				buf.WriteU8(l.NormalSlotCount + uint8(pos))
				_ = sess.write(uint16(protocol.OpcodeSMSG_LOOT_REMOVED), buf.Bytes(), true)
				break
			}
		}
	}
}

// Loot::NotifyMoneyRemoved (Loot.cpp:384): SMSG_LOOT_CLEAR_MONEY goes to
// every player currently viewing the loot, not just the one taking the money.
func (l *activeLootState) broadcastMoneyRemoved() {
	for _, sess := range l.Viewers {
		if sess != nil {
			_ = sess.write(uint16(protocol.OpcodeSMSG_LOOT_CLEAR_MONEY), nil, true)
		}
	}
}

func (l *activeLootState) hasOverThresholdItem(threshold uint8) bool {
	for _, item := range l.Items {
		// Loot::hasOverThresholdItem (Loot.cpp:573-580): free-for-all rows
		// never count as over-threshold.
		if !item.FreeForAll && item.Quality >= uint32(threshold) {
			return true
		}
	}
	return false
}

// lootFullyLooted mirrors Loot::isLooted (Loot.h:236): gold == 0 and
// unlootedCount == 0. unlootedCount counts one entry per viewer per
// free-for-all row (Loot::FillFFALoot, Loot.cpp:271-293), so a multi-drop
// row keeps the loot open until every current viewer has taken their copy;
// non-free-for-all rows are deleted from Items at take time, so any that
// remain mean the loot is not fully taken. Viewers who released without
// taking drop out of the check with removeViewer (C++ keeps their
// PlayerFFAItems entries past release — a latent leak there — so Go clears
// slightly earlier than C++ in that corner).
func lootFullyLooted(l *activeLootState) bool {
	if l == nil || l.Money != 0 {
		return false
	}
	for qidx, qit := range l.QuestItems {
		if !qit.FreeForAll {
			return false
		}
		// Loot::isLooted via the FillQuestLoot per-viewer count
		// (Loot.cpp:306-313, `item.freeforall || !item.is_blocked`): a
		// free-for-all quest row keeps the loot open until every current
		// viewer has taken their own copy (QuestFFATaken), exactly like
		// the per-viewer counting for normal FFA rows below.
		taken := l.QuestFFATaken[qidx]
		for guid := range l.Viewers {
			if !taken[guid] {
				return false
			}
		}
	}
	for slot, it := range l.Items {
		if !it.FreeForAll {
			return false
		}
		taken := l.FFATaken[slot]
		for guid := range l.Viewers {
			if !taken[guid] {
				return false
			}
		}
	}
	return true
}

func sortedLootItems(items map[uint8]lootItem) []lootItem {
	result := make([]lootItem, 0, len(items))
	for _, item := range items {
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Slot < result[j].Slot })
	return result
}

func buildLootLooterPacket(loot *activeLootState, grp *groupState, looterGUID uint64) []byte {
	packet := protocol.NewBuffer(24)
	packet.WriteU64(loot.TargetGUID)
	if grp != nil && grp.LootMethod == 2 && grp.MasterLooter != 0 && loot.hasOverThresholdItem(grp.LootThreshold) {
		packet.WritePackedGUID(grp.MasterLooter)
	} else {
		packet.WriteU8(0)
	}
	// Group::SendLooter (Group.cpp:1061-1076): the group's current looter as
	// a packed GUID, or a single zero byte when there is none (the release
	// arm passes nullptr; a packed empty GUID would encode identically).
	if looterGUID != 0 {
		packet.WritePackedGUID(looterGUID)
	} else {
		packet.WriteU8(0)
	}
	return packet.Bytes()
}

const (
	rollPass       uint8 = 0
	rollNeed       uint8 = 1
	rollGreed      uint8 = 2
	rollDisenchant uint8 = 3

	rollFlagTypePass       uint8 = 0x01
	rollFlagTypeNeed       uint8 = 0x02
	rollFlagTypeGreed      uint8 = 0x04
	rollFlagTypeDisenchant uint8 = 0x08
	rollAllTypeMask        uint8 = 0x0F
)

type activeGroupRoll struct {
	SourceGUID          uint64
	ItemGUID            uint64 // Group::Roll::itemGUID: the generated roll item GUID — C++ writes it (not the looted object's GUID) as the first field of SMSG_LOOT_START_ROLL, the auto-pass SMSG_LOOT_ROLL broadcasts and SMSG_LOOT_ALL_PASSED (Group.cpp:943-990, 1015, 1040).
	Slot                uint32
	ItemEntry           uint32
	ItemCount           uint32
	RandomSuffix        uint32
	RandomPropID        uint32
	RollVoteMask        uint8
	GroupID             uint64
	MapID               uint32
	InstanceID          uint32
	EligiblePlayers     map[uint64]struct{}
	StartedAt           time.Time
	Duration            time.Duration
	TotalPlayersRolling int
	TotalNeed           int
	TotalGreed          int
	TotalPass           int
	Votes               map[uint64]uint8
	Rolls               map[uint64]uint8
	Timer               *time.Timer
}

func rollLootObjectKey(roll *activeGroupRoll) lootObjectKey {
	return lootObjectKey{MapID: roll.MapID, InstanceID: roll.InstanceID, GUID: roll.SourceGUID}
}

// openGameObjectLoot mirrors the GO arm of Player::SendLoot
// (Player.cpp:8537-8662): the gameobject's loot is generated from its
// gameobject_template loot id (data1, falling back to the entry) on first
// open, then the stored window is reused; the round-robin looter is set for
// grouped players. lootType carries the caller — LOOT_CORPSE (1) for the
// CMSG_LOOT path, LOOT_SKINNING (6) for the disarm-trap EffectOpenLock arm
// (SpellEffects.cpp:2031) — and maxDist the C++ distance arm: 20.0 yards
// for the disarm arm (Player.cpp:8549) vs INTERACTION_DISTANCE otherwise.
// Documented deltas: the battleground CanActivateGO gate,
// the respawn-time release arm (Player.cpp:8560, needs live GO respawn
// timers; static GOs are per-client), the per-viewer GO-flag masking for
// groupLootRules chests (GameObject.cpp:2543/2606, no per-viewer GO-flag
// model), and the fishing/fishing-hole/fishing-junk arms have no Go model.
// generateMoneyLootValue mirrors Loot::generateMoneyLoot (Loot.cpp:433):
// the maxAmount<=minAmount arm takes maxAmount (not minAmount), and a zero
// max means no money at all. Wide ranges ((maxAmount-minAmount)>=32700)
// roll 256-aligned (Loot.cpp:437-440). All three arms scale by
// RATE_DROP_MONEY (worldserver.conf
// Rate.Drop.Money, default 1).
func (s *Server) generateMoneyLootValue(minGold, maxGold int64) uint32 {
	rate := 1.0
	if s != nil {
		rate = s.Config.RateDropMoney
	}
	if maxGold <= 0 {
		return 0
	}
	if maxGold > minGold {
		if maxGold-minGold >= 32700 {
			// Loot.cpp:437-440: wide ranges roll 256-aligned —
			// urand(min>>8, max>>8), scaled by the rate, then shifted back.
			lo, hi := minGold>>8, maxGold>>8
			return uint32(float64(lo+int64(rand.Intn(int(hi-lo+1))))*rate) << 8
		}
		return uint32(float64(minGold+int64(rand.Intn(int(maxGold-minGold+1)))) * rate)
	}
	return uint32(float64(maxGold) * rate)
}

func (s *session) openGameObjectLoot(ctx context.Context, targetGUID uint64, lootType uint8, maxDist float64) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	if wdb == nil {
		return true
	}
	lowGUID := uint32(targetGUID & 0x00FFFFFF)
	entry := uint32((targetGUID >> 24) & 0x00FFFFFF)

	var goMap uint32
	var goX, goY, goZ float32
	var data1 int64
	var goType uint8
	var goData15 int64
	var respawnDelay int64
	err := wdb.QueryRowContext(ctx, `SELECT g.map, g.position_x, g.position_y, g.position_z, COALESCE(t.data1, 0), COALESCE(t.type, 0), COALESCE(t.data15, 0), COALESCE(g.spawntimesecs, 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		WHERE g.guid = ? AND g.id = ? LIMIT 1`, lowGUID, entry).Scan(&goMap, &goX, &goY, &goZ, &data1, &goType, &goData15, &respawnDelay)
	if err != nil {
		_ = wdb.QueryRowContext(ctx, `SELECT g.map, g.position_x, g.position_y, g.position_z, COALESCE(t.data1, 0), COALESCE(t.type, 0), COALESCE(t.data15, 0), COALESCE(g.spawntimesecs, 0)
			FROM gameobject AS g
			JOIN gameobject_template AS t ON t.entry = g.id
			WHERE g.guid = ? LIMIT 1`, lowGUID).Scan(&goMap, &goX, &goY, &goZ, &data1, &goType, &goData15, &respawnDelay)
	}
	if goMap != s.player.Map || distance3D(s.player.X, s.player.Y, s.player.Z, goX, goY, goZ) > maxDist {
		return s.sendLootReleaseResponse(targetGUID) == nil
	}
	// A despawned (hidden) gameobject is gone for the client — e.g. a
	// fully-looted consumable chest awaiting its respawn. C++ removes it with
	// DestroyForNearbyPlayers (GameObject.cpp:850-858); the Go analog is the
	// hidden registry, which the direct-use path now consults
	// (handleGameObjectUse's despawn gate) but the lock path bypasses.
	if s.server.isGameObjectHiddenInInstance(goMap, s.player.InstanceID, targetGUID) {
		return s.sendLootReleaseResponse(targetGUID) == nil
	}
	lootID := data1

	key := lootObjectKey{MapID: goMap, InstanceID: s.player.InstanceID, GUID: targetGUID}
	s.server.lootMu.Lock()
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	loot := s.server.creatureLoot[key]
	newLoot := loot == nil
	if newLoot {
		loot = &activeLootState{TargetGUID: targetGUID, MapID: goMap, InstanceID: s.player.InstanceID, LootType: lootType, Items: make(map[uint8]lootItem),
			MaxDuplicates: s.server.lootMaxDuplicates(goMap, uint8(s.playerSpawnMode())),
			// Player.cpp:8590: the group distribution/round-robin arms run
			// only for chests with chest.groupLootRules (data15).
			GOLootRules: goType == GameObjectTypeChest && goData15 != 0}
		s.server.creatureLoot[key] = loot
	}
	s.server.lootMu.Unlock()

	if !newLoot {
		// Player::SendLoot GO arm (Player.cpp:8574-8578): a default-spawned
		// chest left partially looted (GO_ACTIVATED) re-rolls its loot once
		// its respawn delay has elapsed since generation
		// (GetLootGenerationTime, banked by SetLootGenerationTime at
		// Player.cpp:8599 — loot.GeneratedAt here) — the stale remainder
		// is not re-shown. isSpawnedByDefault is spawntimesecs >= 0
		// (GameObject.cpp:1080); GetRespawnDelay reads
		// m_respawnDelayTime, which SetRespawnTime overwrites
		// (GameObject.cpp:1333), so a live record's banked delay wins
		// over the spawn row — including a zero delay, which re-rolls
		// on the next open. Instanceable maps (dungeons, raids,
		// battlegrounds, arenas — Map::Instanceable) are excluded,
		// since C++ avoids duplicate boss-loot exploits there. The
		// same open fills the fresh loot.
		effectiveRespawnDelay := respawnDelay
		if dyn := s.server.gameObjectState(goMap, s.player.InstanceID, targetGUID); dyn != nil && dyn.RespawnDelaySet {
			effectiveRespawnDelay = int64(dyn.RespawnDelaySec)
		}
		if goType == GameObjectTypeChest && !lootFullyLooted(loot) && respawnDelay >= 0 &&
			loot.GeneratedAt+effectiveRespawnDelay < time.Now().Unix() &&
			!instanceableMapID(s.server, goMap) {
			loot.Items = make(map[uint8]lootItem)
			loot.QuestItems = nil
			loot.FFATaken = nil
			loot.QuestFFATaken = nil
			loot.Money = 0
			loot.NormalSlotCount = 0
			loot.RoundRobinPlayer = 0
			loot.QuestPersonalGUID = 0
			// GameObject.cpp:573: the skillup list clears on respawn —
			// the re-roll above is Go's respawn-equivalent for
			// default-spawned chests, so a player may take their one
			// lockpicking skill-up from this chest again.
			s.server.clearGoSkillups(key)
			newLoot = true
		} else {
			// No interrupt here: GO loot opens via the GameObject-use
			// path, and neither Player::SendLoot nor that path
			// interrupts casts (contrast the CMSG_LOOT twin in
			// handleLoot, LootHandler.cpp:237-240).
			loot.addViewer(s)
			s.activeLoot = loot
			return s.finishLootOpen(ctx, loot)
		}
	}

	// Player::SendLoot GO arm (Player.cpp:8579-8586): inside a battleground
	// the fill is refused when bg->CanActivateGO(entry, team) is false —
	// BattlegroundAV::CanActivateGO (BattlegroundAV.cpp:708) gates only the
	// two mine supply objects on the owning team. The gate runs only on the
	// fill path (GO_READY), like C++; an already-activated window re-shows
	// without it.
	if entry == AVObjectMineSupplyN || entry == AVObjectMineSupplyS {
		if bgTypeID, _, _, bgOK := battlegroundTypeForMap(s.player.Map); bgOK && bgTypeID == 1 && s.bgData.InstanceID != 0 {
			if !s.server.avMineActivatable(s.player.Map, entry, uint8(teamForRace(s.player.Race)+1)) {
				return s.sendLootReleaseResponse(targetGUID) == nil
			}
		}
	}

	// Player::SendLoot GO arm (Player.cpp:8579-8606): the loot clear+fill,
	// the round-robin looter update before it and the unconditional advance after
	// it run only when lootid != 0 - GameObjectTemplate::GetLootId
	// (GameObjectData.h:551) returns chest.lootId (== data1) for chests,
	// fishinghole.lootId for fishing holes, and 0 for every other GO type,
	// so a 0 loot id means no template fill at all. The money roll below
	// stays outside the gate: Player.cpp:8607-8609 rolls it even when
	// lootid == 0.
	if lootID != 0 {
		s.server.fillLootTemplate(ctx, wdb, "gameobject_loot_template", lootID, lootModeDefault, loot)
		// SetLootGenerationTime (Player.cpp:8599): stamped only on
		// this fill arm, never for a lootid-0 chest.
		loot.GeneratedAt = time.Now().Unix()
		s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
		// Loot::FillLoot group arm (Loot.cpp:214-219): the GO fill passes
		// personal=!groupRules (Player.cpp:8598), so the allowed-looter walk
		// runs only for chests with groupLootRules.
		if loot.GOLootRules {
			s.server.recordLootAllowedLooters(ctx, loot, s, goX, goY, goZ)
		}
		// Player::SendLoot GO arm (Player.cpp:8592-8606): the round-robin looter
		// update before the fill and the unconditional advance after it run only
		// when groupRules holds (chest with chest.groupLootRules); a chest
		// without the flag never rotates the group looter.
		if s.server != nil && s.groupID != 0 && loot.GOLootRules {
			s.server.groupsMu.Lock()
			grp := s.server.groups[s.groupID]
			if grp != nil && loot.RoundRobinPlayer == 0 {
				grp.updateLooter(s.server, goMap, s.player.InstanceID, goX, goY, goZ, 0)
				// Player::SendLoot GO arm (Player.cpp:8597): the fill passes
				// the opener as lootOwner, so Loot::FillLoot (Loot.cpp:214)
				// sets roundRobinPlayer to the OPENER, not the rotating
				// group looter. The update/advance pair above still mirrors
				// Player.cpp:8595/8603 (groupRules only).
				loot.RoundRobinPlayer = s.playerGUID
				// Unit.cpp:11270-11271 / Player.cpp:8603 (the !loot->empty()
				// gate): after the fill, C++ unconditionally advances the
				// group looter for the next loot, so consecutive loots rotate
				// even while the current looter stays in range. Go fills
				// lazily at first open, so the advance runs here, right after
				// this loot's looter is captured; a loot that is never opened
				// never advances the role.
				if loot.Money != 0 || len(loot.Items) != 0 {
					grp.advanceLooter(s.server, goMap, s.player.InstanceID, goX, goY, goZ, 0)
				}
			}
			s.server.groupsMu.Unlock()
		}
	}
	// Loot::FillLoot personal arm (Loot.cpp:214-232): the GO fill passes
	// personal = !groupRules (Player.cpp:8598), so quest rows of a plain
	// (non-groupRules) chest are generated for the opener alone - other
	// viewers get no quest section (Loot.cpp:712-718 looks the quest list
	// up by viewer GUID). GroupRules chests fill for every member in the map
	// (Loot.cpp:216-221), matching the shared QuestItems default.
	if newLoot && !loot.GOLootRules {
		loot.QuestPersonalGUID = s.playerGUID
	}
	// Player::SendLoot GO arm (Player.cpp:8607-8609): Loot::generateMoneyLoot
	// rolls the gameobject_template_addon min/max gold once the loot exists
	// (the C++ lootMode>0 gate has no Go model; lootable GOs always qualify).
	var addonMinGold, addonMaxGold int64
	if err = wdb.QueryRowContext(ctx, `SELECT COALESCE(mingold, 0), COALESCE(maxgold, 0) FROM gameobject_template_addon WHERE entry = ?`, entry).Scan(&addonMinGold, &addonMaxGold); err == nil {
		if money := s.server.generateMoneyLootValue(addonMinGold, addonMaxGold); money != 0 {
			loot.Money = money
		}
	}
	loot.addViewer(s)
	s.activeLoot = loot
	return s.finishLootOpen(ctx, loot)
}

func (s *session) handleLoot(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	if s.isDeadOrGhost() {
		return true
	}
	reader := protocol.NewReader(payload)
	// LootHandler.cpp:230: recvData >> guid — a raw 8-byte read, not packed.
	targetGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	if wdb == nil {
		return true
	}
	high := uint16(targetGUID >> 48)

	// HandleLootOpcode cheat gate (LootHandler.cpp:229-233): CMSG_LOOT with a
	// non creature/vehicle GUID is dropped silently — the packet never reaches
	// SendLoot, so neither a new window opens nor the previously open loot is
	// released (the release runs inside SendLoot, Player.cpp:8526-8527).
	// Player-corpse (bones) GUIDs (0xF101, ObjectGuid.h HighGuid::Corpse)
	// fall here: the SendLoot LOOT_CORPSE/LOOT_INSIGNIA arm
	// (Player.cpp:8712-8749) is server-driven only, via
	// Player::RemovedInsignia (Player.cpp:8486, bones conversion +
	// CORPSE_DYNFLAG_LOOTABLE + level stashed in loot.gold + lootRecipient)
	// reached from Spell::EffectSkinPlayerCorpse (SpellEffects.cpp:5126),
	// ported as sendBonesLoot (loot.go) with the bones loot store on the
	// registry entry (death.go) — the AV/Wintergrasp
	// FillLoot(PLAYER_CORPSE_LOOT_ENTRY, LootTemplates_Creature) + gold
	// formula (Player.cpp:8727-8742), OWNER/NONE permission on
	// lootRecipient, the HandleLootMoney corpse arm (LootHandler.cpp:128-139,
	// shareMoney=false) and the DoLootRelease corpse arm
	// (LootHandler.cpp:311-322, clearing loot and CORPSE_DYNFLAG_LOOTABLE)
	// are all bridged. The cheat-gate silent return stays: a
	// client-initiated CMSG_LOOT on bones has no C++ twin either.
	if high != 0xF130 && high != 0xF150 {
		return true
	}

	// Player::SendLoot (Player.cpp:8526-8527): opening new loot releases the
	// previously open loot first (DoLootRelease legs) — unconditionally,
	// including a same-target re-open: C++ has no exemption, and the
	// creature-arm release resets roundRobinPlayer and re-broadcasts the
	// group looter (Group::SendLooter, LootHandler.cpp:376-381) before the
	// window is re-sent.
	if prev := s.activeLoot; prev != nil {
		s.doLootRelease(prev)
	}

	target, ok := s.getCombatTarget(ctx, targetGUID)
	// DIAGNOSTIC: log loot attempts to diagnose window-not-opening
	s.debug("loot attempt", "account", s.accountName, "guid", targetGUID, "found", ok, "target_health", target.Health, "player_map", s.player.Map, "target_map", target.Map)
	if !ok || target.Map != s.player.Map || target.InstanceID != s.player.InstanceID || !withinLootDistance(s, target) {
		s.debug("loot rejected", "account", s.accountName, "reason", "target-not-found-or-invalid")
		// HandleLootOpcode (LootHandler.cpp:237-239) interrupts the current
		// cast after SendLoot returns, whatever its internal outcome was.
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		return s.sendLootReleaseResponse(targetGUID) == nil
	}
	if target.Health != 0 {
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		return s.sendLootReleaseResponse(targetGUID) == nil
	}
	// Player::SendLoot exploit fix (Player.cpp:8792-8796): a corpse whose
	// UNIT_DYNFLAG_LOOTABLE was stripped — fully-looted release
	// (LootHandler.cpp:364-365, WorldSession::DoLootRelease) or a failed
	// damage requirement (Creature.cpp:1338, Unit::Kill) — answers
	// LOOT_ERROR_DIDNT_KILL instead of opening a fresh window. Go keeps
	// no per-creature dynamic-flags store; motion.Looted is the exact
	// analog: clearCreatureLoot sets it precisely when C++ strips the
	// flag, onCreatureKilled resets it for the fresh corpse, and respawn
	// clears it (kill.go). The pickpocket arm is exempt from the C++
	// gate (it sits in the non-pickpocket else) and pickpocket opens
	// never reach this handler, so no exemption is needed here.
	if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, targetGUID); motion != nil && motion.Looted {
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		return s.sendLootError(targetGUID, 0) == nil
	}
	guid := uint32(targetGUID & 0x00FFFFFF)
	creatureEntry := uint32((targetGUID >> 24) & 0x00FFFFFF)
	stdKey := creatureWorldGUID(guid, creatureEntry)
	if !s.server.creatureLootAllowed(target.Map, target.InstanceID, targetGUID, stdKey, s.playerGUID, s.groupID) {
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		// Player::SendLoot (Player.cpp:8911-8912): the permission-NONE arm sends
		// the error with GetLootGUID(), which the entry DoLootRelease already
		// cleared (player->SetLootGUID(ObjectGuid::Empty), LootHandler.cpp:262)
		// and the success-path SetLootGUID never runs here — so the wire guid
		// is 0, not the corpse GUID. (The !recipient/!recipientGroup early arm
		// at Player.cpp:8805 sends the target GUID, but Go's creatureLootAllowed
		// never reaches it: a missing owner record defaults to allowed.)
		return s.sendLootError(0, 0) == nil
	}

	s.server.lootMu.Lock()
	key := lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: targetGUID}
	standardKey := lootObjectKey{MapID: target.Map, InstanceID: target.InstanceID, GUID: stdKey}
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	loot := s.server.creatureLoot[key]
	if loot == nil {
		loot = s.server.creatureLoot[standardKey]
	}
	newLoot := loot == nil
	if newLoot {
		loot = &activeLootState{TargetGUID: targetGUID, MapID: target.Map, InstanceID: target.InstanceID, LootType: 1, Items: make(map[uint8]lootItem),
			MaxDuplicates: s.server.lootMaxDuplicates(target.Map, uint8(s.playerSpawnMode()))}
		s.server.creatureLoot[key] = loot
		s.server.creatureLoot[standardKey] = loot
	}
	s.server.lootMu.Unlock()
	if !newLoot {
		if !s.server.creatureLootAllowed(target.Map, target.InstanceID, targetGUID, stdKey, s.playerGUID, s.groupID) {
			s.interruptCurrentCast()
			s.interruptCurrentChannel()
			s.cancelAutoRepeatOnInterrupt()
			// Player::SendLoot (Player.cpp:8911-8912): the permission-NONE arm
			// answers with the cleared loot GUID (0), not the corpse GUID —
			// see the same-gate comment above.
			return s.sendLootError(0, 0) == nil
		}
		loot.addViewer(s)
		s.activeLoot = loot
		s.interruptCurrentCast()
		s.interruptCurrentChannel()
		s.cancelAutoRepeatOnInterrupt()
		return s.finishLootOpen(ctx, loot)
	}
	// Query min/max gold and lootid from creature_template
	var minGold, maxGold, lootID int64
	_ = wdb.QueryRowContext(ctx, "SELECT minGold, maxGold FROM creature_template WHERE entry = ? LIMIT 1", creatureEntry).Scan(&minGold, &maxGold)
	_ = wdb.QueryRowContext(ctx, "SELECT lootid FROM creature_template WHERE entry = ? LIMIT 1", creatureEntry).Scan(&lootID)
	// Unit.cpp:11250/11257-11258 (creature kill-time fill): the fill passes
	// creature->GetLootMode() — the motion's loot-mode bitmask (Creature.h:224,
	// default LOOT_MODE_DEFAULT) — and money rolls only when the mode is
	// non-zero (GetLootMode() > 0). A zero mode adds no rows either: the
	// lootMode filter (row.lootMode&lootMode) drops every row.
	// A stored 0 is a script mode (SetLootMode(0)/RemoveLootMode via the Lua
	// bridges), not an unset field: every motion is created with
	// lootModeDefault, so the mode is honored even when zero.
	lootMode := uint32(lootModeDefault)
	if motion := s.server.findCreatureMotion(target.Map, target.InstanceID, targetGUID); motion != nil {
		lootMode = uint32(motion.LootMode)
	}
	if lootMode != 0 {
		loot.Money = s.server.generateMoneyLootValue(minGold, maxGold)
	}
	// Unit.cpp:11257 (creature kill-time fill): the creature_loot_template
	// fill runs ONLY when lootid != 0 — no entry fallback (mirrors the 11:59
	// gameobject chest bridge at Player.cpp:8607).
	if lootID != 0 {
		s.server.fillLootTemplate(ctx, wdb, "creature_loot_template", lootID, lootMode, loot)
	}
	s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
	// Loot::FillLoot group arm (Loot.cpp:214-219): the creature kill fill
	// passes personal=false (Unit.cpp:11253), so the allowed-looter walk runs
	// for every fresh creature loot.
	s.server.recordLootAllowedLooters(ctx, loot, s, target.X, target.Y, target.Z)
	if s.server != nil && s.groupID != 0 {
		var looterAnnounce []byte
		s.server.groupsMu.Lock()
		grp := s.server.groups[s.groupID]
		if grp != nil && loot.RoundRobinPlayer == 0 {
			grp.updateLooter(s.server, target.Map, target.InstanceID, target.X, target.Y, target.Z, float64(target.CombatReach))
			// Unit.cpp:11214-11257: the kill-time fill passes the (ifneed-
			// updated) group looter as lootOwner, so Loot::FillLoot
			// (Loot.cpp:214) sets roundRobinPlayer to the rotating group
			// looter — unconditionally for grouped fills, including
			// FREE_FOR_ALL (the old LootMethod != 0 gate dropped the
			// release-time SendLooter broadcast under FFA).
			loot.RoundRobinPlayer = grp.LooterGUID
			// Unit.cpp:11261-11267: the kill-time fill broadcasts
			// Group::SendLooter(creature, looter) to the group — SMSG_LOOT_LIST
			// with the rotating looter — before the empty-loot advance below.
			// Go fills lazily at first open, so the broadcast runs here; the
			// release-time arm (SendLooter with nullptr, LootHandler.cpp:381)
			// keeps passing a zero looter. Creature targets only
			// (Group::SendLooter asserts a creature).
			if uint16(targetGUID>>48) == 0xF130 {
				looterAnnounce = buildLootLooterPacket(loot, grp, loot.RoundRobinPlayer)
			}
			// Unit.cpp:11270-11271 (the !loot->empty() gate): after the
			// kill-time fill, C++ unconditionally advances the group
			// looter for the next kill's loot, so consecutive loots
			// rotate even while the current looter stays in range. Go
			// fills lazily at first open, so the advance runs here,
			// right after this loot's looter is captured; a loot that is
			// never opened never advances the role.
			if loot.Money != 0 || len(loot.Items) != 0 {
				grp.advanceLooter(s.server, target.Map, target.InstanceID, target.X, target.Y, target.Z, float64(target.CombatReach))
			}
		}
		s.server.groupsMu.Unlock()
		if looterAnnounce != nil {
			s.server.broadcastToGroup(s.groupID, uint16(protocol.OpcodeSMSG_LOOT_LIST), looterAnnounce)
		}
	}
	loot.addViewer(s)
	s.activeLoot = loot
	s.interruptCurrentCast()
	s.interruptCurrentChannel()
	s.cancelAutoRepeatOnInterrupt()
	return s.finishLootOpen(ctx, loot)
}

func (s *session) handleFishingNodeUse(ctx context.Context, payload []byte, goState *dynamicGameObjectState) bool {
	return s.handleFishingUse(ctx, payload, goState, true, false)
}

func (s *session) handleFishingHoleUse(ctx context.Context, payload []byte, goState *dynamicGameObjectState) bool {
	return s.handleFishingUse(ctx, payload, goState, false, true)
}

func (s *session) handleFishingUse(ctx context.Context, payload []byte, goState *dynamicGameObjectState, requireOwner, forceSuccess bool) bool {
	if !s.playerLoaded || s.player == nil || goState == nil || (requireOwner && goState.OwnerGUID != s.playerGUID) {
		return true
	}
	reader := protocol.NewReader(payload)
	targetGUID, err := reader.ReadU64()
	if err != nil || targetGUID != goState.GUID {
		return true
	}
	if !forceSuccess && goState.State != GameObjectStateActive { // bite flips bobber to GO_STATE_ACTIVE (GameObject.cpp:521); pre-bite READY is not hooked
		_ = s.write(uint16(protocol.OpcodeSMSG_FISH_NOT_HOOKED), nil, true)
		// GameObject.cpp:1798-1803: a too-early use deactivates the bobber
		// (GO_JUST_DEACTIVATED — deleted at the next update with the owner
		// link cleared, no FISH_ESCAPED) and finishes the channel. Without
		// the despawn the bobber lingered, still catchable once the bite
		// timer fired.
		s.cancelFishingBobber()
		// GameObject::Use GAMEOBJECT_TYPE_FISHINGNODE ends every branch
		// with player->FinishSpell(CURRENT_CHANNELED_SPELL)
		// (GameObject.cpp:1799) — a channel-slot-only finish with no
		// interrupt packets, and Go arms no activeChannel for fishing,
		// so the twin is vacuous here; the bobber despawn above is the
		// real work. (An interruptCurrentCast here would wrongly cancel
		// a live cast-bar cast, which C++ never touches.)
		return true
	}
	// Player::SendLoot's shouldLootRelease lambda (Player.cpp:8538-8543): a
	// GO the player's map no longer holds (!go) answers a silent
	// SMSG_LOOT_RELEASE_RESPONSE, not a loot error. A bobber/pool dynamic
	// state recorded on a different map than the player's current one is
	// exactly that case (C++'s GetGameObject on the player's map returns
	// null), so the release goes out here instead of LOOT_ERROR_TOO_FAR.
	// The owned bobber's LOOT_FISHING/LOOT_FISHING_JUNK arms and the whole
	// LOOT_FISHINGHOLE arm skip the distance gate entirely (Player.cpp:8553),
	// and the FISHINGNODE/FISHINGHOLE arms of GameObject::Use
	// (GameObject.cpp:1720-1789, 1990-2000) carry no further distance check —
	// the only range gate is the per-type interaction distance at the
	// useGameObject head.
	if goState.Map != s.player.Map || goState.InstanceID != s.player.InstanceID {
		return s.sendLootReleaseResponse(targetGUID) == nil
	}
	if !requireOwner && goState.FishingMaxOpens > 0 && goState.FishingUses >= goState.FishingMaxOpens {
		return true
	}
	if requireOwner {
		goState.FishingHandled = true
	}
	loot := &activeLootState{TargetGUID: targetGUID, MapID: goState.Map, InstanceID: goState.InstanceID, LootType: 3, Items: make(map[uint8]lootItem),
		MaxDuplicates: s.server.lootMaxDuplicates(goState.Map, uint8(s.playerSpawnMode()))}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return s.sendLootResponse(ctx, loot) == nil
	}
	var zoneSkill int64
	fishingZoneSkill := func(entry uint32) int64 {
		var v int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT skill FROM skill_fishing_base_level WHERE entry = ?", entry).Scan(&v); err != nil && !missingTable(err) {
			return 0
		}
		return v
	}
	// GameObject.cpp:1737-1739: the fishing base skill level is looked up for
	// the subzone first, falling back to the zone.
	// GetZoneAndAreaId reads the bobber's position, not the player's
	// (GameObject.cpp:1734,950): a bobber across an area border
	// resolves skill and loot for its own zone/subzone.
	bobberZone, bobberSubzone := s.server.zoneAndAreaID(goState.Map, goState.X, goState.Y, goState.Z, 0)
	zoneSkill = fishingZoneSkill(bobberSubzone)
	if zoneSkill == 0 {
		zoneSkill = fishingZoneSkill(bobberZone)
	}
	fishingSkill := uint16(0)
	fishingMax := uint16(0)
	for _, skill := range s.player.Skills {
		if skill.Skill == 356 {
			fishingSkill, fishingMax = skill.Value, skill.Max
			break
		}
	}
	// GameObject.cpp:1744: the catch chance reads GetSkillValue, the total
	// value with temp and permanent bonuses — not the pure value the
	// skill-up gate above uses.
	fishingTotal := s.playerSkillTotalValue(skillFishing)
	chance := 100
	if zoneSkill > 0 && int64(fishingTotal) < zoneSkill {
		// GameObject.cpp:1748: chance = int32(pow((double)skill/zone_skill, 2) * 100).
		ratio := float64(fishingTotal) / float64(zoneSkill)
		chance = int(ratio * ratio * 100)
		if chance < 1 {
			chance = 1
		}
	}
	roll := rand.Intn(100) + 1
	// UpdateFishingSkill runs after chance/roll (GameObject.cpp:1756-1760),
	// so a skill gain never inflates this catch's chance.
	if !forceSuccess && fishingMax > fishingSkill && fishingSkill > 0 {
		stepsNeeded := uint16(1)
		if fishingSkill >= 75 && fishingSkill <= 300 {
			stepsNeeded = fishingSkill / 44
		} else if fishingSkill > 300 {
			stepsNeeded = fishingSkill / 31
		}
		if stepsNeeded == 0 {
			stepsNeeded = 1
		}
		s.player.FishingSteps++
		if uint16(s.player.FishingSteps) >= stepsNeeded {
			s.player.FishingSteps = 0
			// Player::UpdateFishingSkill (Player.cpp:5863-5884): the gain
			// goes through UpdateSkillPro(SKILL_FISHING, 100*10,
			// gathering_skill_gain) — the always-hit per-mill roll, the
			// step+cap arms, the skill update broadcast, and the
			// reach-skill-level criterion set.
			s.updateSkillPro(ctx, skillFishing, 100*10, s.server.Config.SkillGainGathering)
		}
	}
	poolEntry, poolGUID, poolFound := s.fishingHoleEntryNearby(ctx, goState)
	success := forceSuccess || poolFound || roll <= chance
	if requireOwner && poolFound {
		// GameObject.cpp:1772-1776: a pool catch calls fishingPool->Use(player);
		// the FISHINGHOLE arm (GameObject.cpp:1998-2002) credits
		// ACHIEVEMENT_CRITERIA_TYPE_FISH_IN_GAMEOBJECT with the pool's
		// entry. The direct-hole use credits its own entry in useGameObject.
		// The pool's loot is its gameobject_loot_template fill
		// (fishinghole.lootId, Player.cpp SendLoot LOOT_FISHINGHOLE
		// arm), never the zone fishing chain — getFishLoot runs
		// only for LOOT_FISHING/JUNK. The bobber deactivates
		// (GO_JUST_DEACTIVATED) either way. A runtime pool with no
		// DB row has no GO-loot fill to open, so it keeps the zone
		// chain below.
		if s.gameObjectRowExists(ctx, poolGUID) {
			if s.fishingBobberGUID == targetGUID {
				s.fishingBobberGUID = 0
			}
			s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, targetGUID)
			handled := s.openGameObjectLoot(ctx, poolGUID, 3, 1000)
			// SendLoot, then criteria (GameObject.cpp:1998-2002).
			s.updateAchievementCriteria(criteriaTypeFishInGameObject, poolEntry, 1)
			return handled
		}
		// Runtime pool with no DB row: the pool Use still credits the
		// criteria; the zone chain below is its loot stand-in.
		s.updateAchievementCriteria(criteriaTypeFishInGameObject, poolEntry, 1)
	}
	if !requireOwner && s.gameObjectRowExists(ctx, targetGUID) {
		// Direct fishing-hole use (GameObject.cpp:1998): SendLoot
		// LOOT_FISHINGHOLE fills gameobject_loot_template at
		// fishinghole.lootId; no skill/chance/zone-chain legs run.
		// Wire loot type is LOOT_FISHING (Loot.h:93). Runtime
		// holes without a DB row keep the zone chain below.
		return s.openGameObjectLoot(ctx, targetGUID, 3, 1000)
	}
	loadRows := func(entry uint32, lootMode uint32) error {
		rows, queryErr := s.server.WorldStore.DB.QueryContext(ctx, `SELECT l.Item, l.Chance, l.MinCount, l.MaxCount, COALESCE(t.displayid, 0), COALESCE(t.Quality, 0), COALESCE(t.Flags, 0),
			COALESCE(t.RandomProperty, 0), COALESCE(t.RandomSuffix, 0), COALESCE(t.ItemLevel, 0), COALESCE(t.InventoryType, 0),
			t.entry IS NOT NULL
			FROM fishing_loot_template AS l LEFT JOIN item_template AS t ON t.entry = l.Item
			WHERE l.Entry = ? AND (COALESCE(l.LootMode, 1) & ?) <> 0 ORDER BY l.Item LIMIT 18`, entry, lootMode)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()
		var slot uint8
		for rows.Next() && slot < maxNormalLootItems {
			var itemID int64
			var chance float64
			var minCount, maxCount, displayID, quality, flags int64
			var tplRandomProp, tplRandomSuffix, tplItemLevel, tplInvType, tplHasTemplate int64
			if scanErr := rows.Scan(&itemID, &chance, &minCount, &maxCount, &displayID, &quality, &flags,
				&tplRandomProp, &tplRandomSuffix, &tplItemLevel, &tplInvType, &tplHasTemplate); scanErr != nil {
				continue
			}
			// LootStoreItem::IsValid (LootMgr.cpp:297-365): the flat fishing
			// fill has no group model, so a zero chance is never a grouped
			// equal-chanced entry — !lootRowTakesChance drops it, matching
			// the template path's roll-time skip.
			if tplHasTemplate == 0 || minCount == 0 || maxCount < minCount || (chance != 0 && chance < 0.000001) || !lootRowTakesChance(chance, s.server.lootQualityDropRate(uint32(quality))) {
				continue
			}
			count := uint32(minCount)
			if maxCount > minCount {
				count += uint32(rand.Intn(int(maxCount - minCount + 1)))
			}
			// Loot::AddItem (Loot.cpp:143-149): no minimum-1 clamp — a zero
			// count roll drops the row entirely instead of forcing one.
			if count == 0 {
				continue
			}
			// The flat fishing fill builds LootItems directly; the
			// constructor's random-enchant arms (Loot.cpp:46-47) still
			// apply per row.
			row := &lootTemplateRow{
				itemID:         uint32(itemID),
				quality:        uint32(quality),
				randomProperty: int32(tplRandomProp),
				randomSuffix:   int32(tplRandomSuffix),
				itemLevel:      uint32(tplItemLevel),
				invType:        uint32(tplInvType),
			}
			suffix, propID := s.server.rollLootRandomMods(ctx, s.server.WorldStore.DB, row)
			loot.Items[slot] = lootItem{Slot: slot, ItemEntry: uint32(itemID), Count: count, DisplayInfoID: uint32(displayID), Quality: uint32(quality), FreeForAll: uint32(flags)&itemFlagMultiDrop != 0, RandomSuffix: suffix, RandomPropertyID: propID}
			slot++
		}
		return rows.Err()
	}
	lootMode := uint32(1)
	if !success {
		lootMode = 0x8000
	}
	// GameObject::getFishLoot / getFishLootJunk (GameObject.cpp:943-980): the
	// fishing loot template entry is resolved subzone first, then zone, then
	// zone 1 as the default. Loot::empty (Loot.h:235) is items.empty() &&
	// gold == 0 — quest rows don't count — so the fallthrough keys off the
	// normal fill alone, matching Go's len(Items) check.
	// FillLoot appends quest rows on every call, so each attempted
	// entry contributes its quest fill below even when its normal
	// fill came up empty and the chain fell through. C++ re-fills
	// the identical entry when subzone == zone (or zone == 1): a
	// second independent roll, so no same-entry guard here.
	var attempted []uint32
	tryEntry := func(entry uint32) error {
		attempted = append(attempted, entry)
		return loadRows(entry, lootMode)
	}
	if err := tryEntry(bobberSubzone); err != nil && !missingTable(err) {
		return true
	}
	if len(loot.Items) == 0 {
		if err := tryEntry(bobberZone); err != nil && !missingTable(err) {
			return true
		}
	}
	if len(loot.Items) == 0 {
		_ = tryEntry(1)
	}
	// GameObject::getFishLoot / getFishLootJunk run their fills with
	// personal=true (GameObject.cpp:950-960 -> Loot::FillLoot, Loot.cpp:230-232:
	// FillNotNormalLootFor(lootOwner, true)), so every attempted
	// entry's quest-required rows are generated for the fisher alone
	// — the same QuestPersonalGUID pin the GO-chest, skinning, and
	// pickpocket fills use.
	{
		loot.QuestPersonalGUID = s.playerGUID
		var qslot, qidx uint8
		for _, attemptedEntry := range attempted {
			rows := loadLootTemplateRows(ctx, s.server.WorldStore.DB, "fishing_loot_template", int64(attemptedEntry), lootMode)
			for i := range rows {
				row := &rows[i]
				if row.lootMode&lootMode == 0 || !row.questRequired {
					continue
				}
				if row.reference > 0 {
					if !lootRowTakesChance(row.chance, s.server.lootReferenceDropRate(true)) {
						continue
					}
					// LootTemplate::Process (LootMgr.cpp:587-591): the reference
					// row's maxcount loops the referenced template — scaled by
					// RATE_DROP_ITEM_REFERENCED_AMOUNT — the row's groupid
					// selecting the group inside it.
					maxcount := uint32(float64(row.maxCount) * s.server.Config.RateDropItemReferencedAmount)
					for n := uint32(0); n < maxcount; n++ {
						s.server.fillLootTemplateDepth(ctx, s.server.WorldStore.DB, "reference_loot_template", int64(row.reference), lootMode, loot, &qslot, &qidx, row.groupID, 0, true)
					}
					continue
				}
				if row.groupID != 0 {
					// Documented delta: the fishing normal fill has no group
					// model (flat ORDER BY Item LIMIT 18 load), so grouped quest
					// rows share it; no shipped fishing template uses groups.
					continue
				}
				if !lootRowTakesChance(row.chance, s.server.lootQualityDropRate(row.quality)) {
					continue
				}
				s.server.addLootTemplateRow(ctx, s.server.WorldStore.DB, loot, &qslot, &qidx, row)
			}
		}
	}

	// The flat fishing fill above never runs fillLootTemplate, so capture
	// the normal-row count here: NormalSlotCount mirrors Loot::items.size()
	// (the quest-row display-slot base, Loot.cpp:704; the quest loop above
	// only writes QuestItems), and the group-roll vote-drop arm
	// (Group.cpp:1452-1456) keys off it.
	loot.NormalSlotCount = uint8(len(loot.Items))

	s.server.lootMu.Lock()
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	s.server.creatureLoot[loot.objectKey()] = loot
	s.server.lootMu.Unlock()
	loot.addViewer(s)
	s.activeLoot = loot
	// No interrupt here either: the fishing channel ends via
	// FinishSpell(CURRENT_CHANNELED_SPELL) (GameObject.cpp:1799), a
	// channel-slot-only finish, and Go arms no activeChannel for
	// fishing — the twin is vacuous.
	if err := s.sendLootResponse(ctx, loot); err != nil {
		return true
	}
	// The fishing-hole use-count and loot-state transitions moved to the
	// release arm (releaseGameObjectLoot): C++ counts the use on DoLootRelease
	// (LootHandler.cpp:290), not on open, and only for fully-looted holes.
	// The bobber despawn stays at open — it matches the release-time
	// GO_JUST_DEACTIVATED terminal state a release away from the window.
	if requireOwner {
		if s.fishingBobberGUID == targetGUID {
			s.fishingBobberGUID = 0
		}
		s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, targetGUID)
	}
	return true
}

// gameObjectRowExists reports whether a GO GUID has a gameobject DB
// row (the openGameObjectLoot fill source); runtime spawns do not.
func (s *session) gameObjectRowExists(ctx context.Context, guid uint64) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var count int64
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COUNT(1) FROM gameobject WHERE guid = ?", uint32(guid&0x00FFFFFF)).Scan(&count)
	return err == nil && count != 0
}

// fishingHoleEntryNearby mirrors GameObject::LookupFishingHoleAround
// (GameObject.cpp:1413-1420) at its sole call site's range
// (20.0f + CONTACT_DISTANCE, GameObject.cpp:1763) through the
// NearestGameObjectFishingHole checker (GridNotifiers.h:689-706): a spawned
// FISHINGHOLE GO in the bobber's map/instance and phase, strictly inside
// both the lookup range and the hole's own fishinghole.radius (data0,
// GameObjectData.h:302), nearest wins (the checker shrinks its range to
// each accepted hole's distance). IsWithinDistInMap's combat-reach terms
// are zero for gameobjects. The previous form returned the first
// map-iteration hit inside 20.5 with no radius, spawned, phase or instance
// gate, and the DB fallback took an arbitrary row from the x/y box with no
// z or distance check at all.
func (s *session) fishingHoleEntryNearby(ctx context.Context, bobber *dynamicGameObjectState) (uint32, uint64, bool) {
	if s == nil || s.server == nil || bobber == nil {
		return 0, 0, false
	}
	const lookupRange = 20.5 // 20.0f + CONTACT_DISTANCE (0.5f)
	bobberPhase := bobber.PhaseMask
	if bobberPhase == 0 {
		bobberPhase = 1
	}
	var bestEntry uint32
	var bestGUID uint64
	bestDist := lookupRange
	consider := func(entry uint32, guid uint64, x, y, z float32, phase uint32, radius uint32) {
		if phase == 0 {
			phase = 1
		}
		if phase&bobberPhase == 0 {
			return
		}
		dist := distance3D(x, y, z, bobber.X, bobber.Y, bobber.Z)
		if dist < bestDist && dist < float64(radius) {
			bestDist = dist
			bestEntry, bestGUID = entry, guid
		}
	}
	liveGUIDs := make(map[uint64]struct{})
	for _, object := range s.server.gameObjectStatesInInstance(bobber.Map, bobber.InstanceID) {
		liveGUIDs[object.GUID] = struct{}{}
		if object.Type != GameObjectTypeFishingHole || object.Hidden {
			continue
		}
		if s.server.isGameObjectHiddenInInstance(bobber.Map, bobber.InstanceID, object.GUID) {
			continue
		}
		radius := s.server.loadGameObjectTemplateData(ctx, object.Entry)[0]
		consider(object.Entry, object.GUID, object.X, object.Y, object.Z, object.PhaseMask, radius)
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return bestEntry, bestGUID, bestGUID != 0
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, COALESCE(g.phaseMask, 0), COALESCE(t.data0, 0)
		FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id
		WHERE g.map = ? AND t.type = ? AND g.position_x BETWEEN ? AND ? AND g.position_y BETWEEN ? AND ?`,
		bobber.Map, GameObjectTypeFishingHole, bobber.X-lookupRange, bobber.X+lookupRange, bobber.Y-lookupRange, bobber.Y+lookupRange)
	if err != nil {
		return bestEntry, bestGUID, bestGUID != 0
	}
	defer rows.Close()
	for rows.Next() {
		var lowGUID, entry, phaseMask, radius int64
		var x, y, z float64
		if rows.Scan(&lowGUID, &entry, &x, &y, &z, &phaseMask, &radius) != nil {
			continue
		}
		guid := gameObjectGUID(uint32(lowGUID), uint32(entry))
		// A live record for the spawn row already spoke above (including
		// its hidden/despawned state); the DB row must not resurrect it.
		if _, live := liveGUIDs[guid]; live {
			continue
		}
		if s.server.isGameObjectHiddenInInstance(bobber.Map, bobber.InstanceID, guid) {
			continue
		}
		consider(uint32(entry), guid, float32(x), float32(y), float32(z), uint32(phaseMask), uint32(radius))
	}
	return bestEntry, bestGUID, bestGUID != 0
}

// finishLootOpen completes a successful loot open: after the response is on
// the wire it sets the UNIT_FLAG_LOOTING bit (UnitDefines.h:134) — the
// Player::SendLoot arm at Player.cpp:8906-8910, which fires only for
// loot_type == LOOT_CORPSE && !guid.IsItem(). Creature corpse opens pass
// LOOT_CORPSE; skinning (creature skinning and GO lock-opens, which arrive
// as LOOT_SKINNING via Spell::EffectOpenLock, SpellEffects.cpp:2031) and
// pickpocketing never set it. Item loot (items.go), fishing (LOOT_FISHING)
// and bones (LOOT_SKINNING) never take this path, matching C++.
// playerCorpseLootEntry mirrors PLAYER_CORPSE_LOOT_ENTRY
// (SharedDefines.h:3143): the creature loot template entry the SendLoot
// bones arm fills from in Alterac Valley and Wintergrasp
// (Player.cpp:8733/8737).
const playerCorpseLootEntry = 1

// sendBonesLoot mirrors the corpse arm of Player::SendLoot
// (Player.cpp:8712-8749, 8896-8912): the server-driven open of a
// RemovedInsignia bones object for the looter. The client never opens
// this window itself — CMSG_LOOT with a bones GUID is dropped by the
// cheat gate (LootHandler.cpp:229-233) — so this is the only entry
// point, reached from removedInsignia.
func (s *session) sendBonesLoot(ctx context.Context, bonesGUID uint64, mapID, instanceID uint32) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	// Player::SendLoot (Player.cpp:8526-8527): opening new loot releases
	// the previously open loot first.
	if prev := s.activeLoot; prev != nil {
		s.doLootRelease(prev)
	}
	low := uint32(bonesGUID & 0xFFFFFFFF)
	entry, _, ok := s.server.bonesLootSnapshot(mapID, instanceID, low)
	if !ok {
		// Player.cpp:8716-8720: no bones, or not bones — release.
		_ = s.sendLootReleaseResponse(bonesGUID)
		return
	}
	// Player.cpp:8727-8742: on the first open (loot_type LOOT_NONE)
	// the loot is filled — the AV / Wintergrasp template roll plus
	// the level-stash gold formula — before the permission check. The
	// fill runs even for a non-recipient viewer; the permission arm
	// below answers them with an error instead of a window.
	if !entry.lootFilled {
		pLevel := entry.lootLevel
		fill := &activeLootState{TargetGUID: bonesGUID, MapID: mapID, InstanceID: instanceID, LootType: lootTypeSkinning, Items: make(map[uint8]lootItem), QuestItems: make(map[uint8]lootItem)}
		// Player.cpp:8731-8737: the AV battleground fill, else the
		// Wintergrasp zone fill, both from PLAYER_CORPSE_LOOT_ENTRY.
		fillTemplate := false
		if bgTypeID, _, _, bgOK := battlegroundTypeForMap(s.player.Map); s.bgData.InstanceID != 0 && bgOK && bgTypeID == 1 { // BATTLEGROUND_AV
			fillTemplate = true
		} else if s.player.Zone == WGZoneID {
			fillTemplate = true
		}
		if fillTemplate {
			var wdb *sql.DB
			if s.server.WorldStore != nil {
				wdb = s.server.WorldStore.DB
			}
			if wdb != nil {
				s.server.fillLootTemplate(ctx, wdb, "creature_loot_template", playerCorpseLootEntry, lootModeDefault, fill)
			}
		}
		// Player.cpp:8741: gold = urand(50,150) * 0.016 *
		// pow(level/5.76, 2.5) * RATE_DROP_MONEY. The level is the
		// stash consumed here; a re-open after a fully-looted release
		// rolls from 0.
		rate := s.server.Config.RateDropMoney
		gold := uint32(float64(50+rand.Intn(101)) * 0.016 * math.Pow(float64(pLevel)/5.76, 2.5) * rate)
		// First writer wins; re-read the stored fill so concurrent
		// opens share one roll.
		if s.server.storeBonesLootFilled(mapID, instanceID, low, gold, fill.Items, fill.QuestItems, fill.NormalSlotCount) {
			entry.lootFilled = true
			entry.lootGold = gold
			entry.lootItems = fill.Items
			entry.lootQuestItems = fill.QuestItems
			entry.lootNormalSlotCount = fill.NormalSlotCount
		} else {
			entry, _, ok = s.server.bonesLootSnapshot(mapID, instanceID, low)
			if !ok {
				_ = s.sendLootReleaseResponse(bonesGUID)
				return
			}
		}
	}
	// Player.cpp:8744-8747: the recipient alone gets OWNER permission;
	// anyone else gets NONE — and the tail answers NONE with
	// LOOT_ERROR_DIDNT_KILL on the cleared loot GUID (Player.cpp:8911-8912).
	if entry.lootRecipient != s.playerGUID {
		_ = s.sendLootError(0, 0)
		return
	}
	// Player.cpp:8896-8900: LOOT_INSIGNIA is sent to the client as
	// LOOT_SKINNING (Loot.h:94's "sending LOOT_CORPSE" note is stale;
	// the switch maps INSIGNIA to SKINNING). The skinning type also
	// keeps the group permission ladder off in sendLootResponse and
	// skips the UNIT_FLAG_LOOTING leg (Player.cpp:8911-8912), which
	// only fires for LOOT_CORPSE.
	loot := &activeLootState{
		TargetGUID: bonesGUID, MapID: mapID, InstanceID: instanceID,
		LootType: lootTypeSkinning, Money: entry.lootGold,
		Items: copyLootItems(entry.lootItems), QuestItems: copyLootItems(entry.lootQuestItems),
		NormalSlotCount: entry.lootNormalSlotCount,
	}
	loot.addViewer(s)
	s.activeLoot = loot
	// sendLootResponse directly, not finishLootOpen: the
	// UNIT_FLAG_LOOTING set there has no C++ twin on this arm.
	_ = s.sendLootResponse(ctx, loot)
}

func (s *session) finishLootOpen(ctx context.Context, loot *activeLootState) bool {
	if s.sendLootResponse(ctx, loot) != nil {
		return false
	}
	if loot != nil && loot.LootType == lootTypeCorpse && s.player != nil && s.player.UnitFlags&unitFlagLooting == 0 {
		s.player.UnitFlags |= unitFlagLooting
		s.sendPlayerUpdate()
	}
	return true
}

func (s *session) sendLootResponse(ctx context.Context, loot *activeLootState) error {
	var grp *groupState
	if s.server != nil && s.groupID != 0 {
		s.server.groupsMu.Lock()
		grp = s.server.groups[s.groupID]
		s.server.groupsMu.Unlock()
	}

	// LootView (Loot.cpp:596): quest items are appended after the normal
	// items at slots items.size() + position-in-the-viewer's-quest-list.
	questList := s.viewerQuestLootList(ctx, loot)

	items := sortedLootItems(loot.Items)
	// Player::SendLoot permission model (Player.cpp:8784-8862, Loot.cpp:672):
	// solo creature/item loot carries OWNER_PERMISSION, rendered as
	// LOOT_SLOT_TYPE_OWNER; ungrouped gameobject loot carries ALL_PERMISSION
	// (plain allow-loot).
	ownerSlot := uint8(0) // LOOT_SLOT_TYPE_ALLOW_LOOT
	if uint16(loot.TargetGUID>>48) != 0xF110 {
		ownerSlot = 4 // LOOT_SLOT_TYPE_OWNER
	}
	// The gameobject group-permission ladder (Player.cpp:8640-8661) applies
	// whenever a GO loot window opens in a group — even with loot_type
	// LOOT_SKINNING, since chests open via EffectOpenLock
	// (SpellEffects.cpp:2031). Only creature skinning/pickpocketing skip the
	// ladder (Player.cpp:8770-8790, never touching the group ladder).
	groupLadder := grp != nil && !((loot.LootType == lootTypeSkinning || loot.LootType == lootTypePickpocketing) &&
		uint16(loot.TargetGUID>>48) != 0xF110)
	// Under the ladder the default slot is ALLOW_LOOT (Loot.cpp:596-706);
	// the OWNER base only applies outside it.
	baseSlot := ownerSlot
	if groupLadder {
		baseSlot = 0
	}
	type renderedLootRow struct {
		item     lootItem
		slotType uint8
	}
	// LootView (Loot.cpp:618-703): rows failing AllowedForPlayer are not
	// displayed at all, and a completed roll's item only shows to its
	// winner (Loot.cpp:652-658) — so the window is decided in one pass and
	// the item count is written after, matching C++'s count_pos patch.
	var shown []renderedLootRow
	for _, it := range items {
		// LootView (Loot.cpp:624/679/698): free-for-all (multi-drop) rows
		// are excluded from every permission-ladder arm and rendered in
		// the FFA section below (Loot.cpp:743-757).
		if it.FreeForAll {
			continue
		}
		if !s.lootItemAllowedForPlayer(ctx, it, false) {
			continue
		}
		var slotType uint8 = baseSlot
		if groupLadder {
			isOverThreshold := it.Quality >= uint32(grp.LootThreshold)
			switch grp.LootMethod {
			case 1: // Round Robin
				// Loot.cpp:679-689 (ROUND_ROBIN_PERMISSION): rows are hidden
				// from every viewer but the round-robin owner — C++ `continue`s
				// past them, it does not render them LOCKED.
				if loot.RoundRobinPlayer != 0 && s.playerGUID != loot.RoundRobinPlayer {
					continue
				}
			case 2: // Master Loot
				if isOverThreshold {
					if s.playerGUID == grp.MasterLooter {
						slotType = 2 // LOOT_SLOT_TYPE_MASTER
					} else {
						slotType = 3 // LOOT_SLOT_TYPE_LOCKED
					}
				}
				// Under-threshold items are ALLOW_LOOT for every viewer
				// (Loot.cpp:657: the !is_underthreshold arm; MasterLoot sets
				// is_blocked = !is_underthreshold, Group.cpp:1413).
			case 3, 4: // Group Loot / Need Before Greed
				if isOverThreshold {
					rollKey := lootRollKey{Object: loot.objectKey(), Slot: uint32(it.Slot)}
					s.server.lootMu.Lock()
					activeRoll := s.server.groupRolls[rollKey]
					s.server.lootMu.Unlock()
					if activeRoll != nil || it.IsBlocked {
						slotType = 1 // LOOT_SLOT_TYPE_ROLL_ONGOING
					} else if it.RollWinner != 0 {
						if it.RollWinner == s.playerGUID {
							slotType = 4 // LOOT_SLOT_TYPE_OWNER
						} else {
							// Loot.cpp:652-658: a completed roll hides the
							// item from everyone but the winner.
							continue
						}
					}
				}
				// Under-threshold: ALLOW_LOOT for every viewer (same arm).
			}
		}
		shown = append(shown, renderedLootRow{item: it, slotType: slotType})
	}
	// LootView FFA arm (Loot.cpp:743-757): multi-drop rows render after the
	// quest section at their raw slot with the permission default
	// (OWNER/ALLOW_LOOT — never the ladder's locked/roll types), one copy
	// per viewer; a viewer who already took their copy (FFATaken) no
	// longer sees the row, mirroring the per-viewer is_looted in
	// Loot::PlayerFFAItems.
	var ffaShown []lootItem
	for _, it := range items {
		if !it.FreeForAll {
			continue
		}
		if taken := loot.FFATaken[it.Slot]; taken[s.playerGUID] {
			continue
		}
		if !s.lootItemAllowedForPlayer(ctx, it, false) {
			continue
		}
		ffaShown = append(ffaShown, it)
	}
	packet := protocol.NewBuffer(8 + 1 + 4 + 1 + (len(shown)+len(questList)+len(ffaShown))*22)
	packet.WriteU64(loot.TargetGUID)
	packet.WriteU8(loot.LootType)
	packet.WriteU32(loot.Money)
	packet.WriteU8(uint8(len(shown) + len(questList) + len(ffaShown)))
	for _, row := range shown {
		it := row.item
		packet.WriteU8(it.Slot)
		packet.WriteU32(it.ItemEntry)
		packet.WriteU32(it.Count)
		packet.WriteU32(it.DisplayInfoID)
		packet.WriteU32(it.RandomSuffix) // Loot.cpp:589: randomSuffix before randomPropertyId
		packet.WriteU32(uint32(it.RandomPropertyID))
		packet.WriteU8(row.slotType)
	}
	// LootView quest arm (Loot.cpp:703-745): the viewer's quest items follow
	// the normal items. follow_loot_rules items take the master/locked arms
	// under master loot; under group loot they render ROLL_ONGOING while a
	// roll blocks them (Loot.cpp:731-735) and ALLOW_LOOT otherwise;
	// otherwise they ride the permission default (ownerSlot, matching the
	// normal-item legs above).
	for pos, qidx := range questList {
		qit := loot.QuestItems[qidx]
		// Loot.cpp:709-711: the quest section rides the permission default
		// (OWNER/ALLOW) unless follow_loot_rules pulls it into the master
		// arm, which always renders MASTER for the master looter's view.
		// The default follows baseSlot: under the group ladder the
		// permission arms render ALLOW_LOOT (Loot.cpp:709:
		// OWNER_PERMISSION ? OWNER : ALLOW_LOOT).
		var qSlotType uint8 = baseSlot
		if qit.CustomFlags&itemFlagsCuFollowLootRules != 0 && grp != nil {
			switch grp.LootMethod {
			case 2: // Master Loot
				if s.playerGUID == grp.MasterLooter {
					qSlotType = 2 // LOOT_SLOT_TYPE_MASTER
				} else {
					qSlotType = 3 // LOOT_SLOT_TYPE_LOCKED
				}
			case 3, 4: // Group Loot / Need Before Greed
				// Loot.cpp:731-735: follow_loot_rules quest items under
				// GROUP/ROUND_ROBIN permission render ROLL_ONGOING while
				// blocked, ALLOW_LOOT once the roll clears.
				qSlotType = 0 // LOOT_SLOT_TYPE_ALLOW_LOOT
				if qit.IsBlocked {
					qSlotType = 1 // LOOT_SLOT_TYPE_ROLL_ONGOING
				}
			}
		}
		packet.WriteU8(loot.NormalSlotCount + uint8(pos))
		packet.WriteU32(qit.ItemEntry)
		packet.WriteU32(qit.Count)
		packet.WriteU32(qit.DisplayInfoID)
		packet.WriteU32(qit.RandomSuffix) // Loot.cpp:589: randomSuffix before randomPropertyId
		packet.WriteU32(uint32(qit.RandomPropertyID))
		packet.WriteU8(qSlotType)
	}
	// LootView FFA arm rows (Loot.cpp:743-757): raw slot, the LootItem row,
	// then the permission default — baseSlot rides the group ladder
	// (ALLOW_LOOT under GROUP/MASTER/RESTRICTED/ROUND_ROBIN, matching
	// Loot.cpp:701's OWNER_PERMISSION ? OWNER : ALLOW_LOOT) and is OWNER
	// for solo creature loot.
	for _, it := range ffaShown {
		packet.WriteU8(it.Slot)
		packet.WriteU32(it.ItemEntry)
		packet.WriteU32(it.Count)
		packet.WriteU32(it.DisplayInfoID)
		packet.WriteU32(it.RandomSuffix) // Loot.cpp:589: randomSuffix before randomPropertyId
		packet.WriteU32(uint32(it.RandomPropertyID))
		packet.WriteU8(baseSlot)
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_LOOT_RESPONSE), packet.Bytes(), true); err != nil {
		return err
	}
	s.debug("loot response sent", "account", s.accountName, "target", loot.TargetGUID, "money", loot.Money, "items", len(loot.Items))

	// Player::SendLoot GO arm (Player.cpp:8614-8627): the GroupLoot /
	// NeedBeforeGreed / MasterLoot distribution calls (roll starts and the
	// SMSG_LOOT_MASTER_LIST) run only for chests with chest.groupLootRules.
	// A GO chest without the flag keeps the group permission ladder in the
	// render above but never starts rolls or receives the master list.
	// Creature loot always qualifies.
	groupDistribute := uint16(loot.TargetGUID>>48) != 0xF110 || loot.GOLootRules
	if grp != nil && groupDistribute {
		if grp.LootMethod == 2 { // Master Loot
			s.sendLootMasterList(loot)
		} else if grp.LootMethod == 3 || grp.LootMethod == 4 { // Group Loot / Need Before Greed
			for _, it := range sortedLootItems(loot.Items) {
				// Group::GroupLoot / NeedBeforeGreed (Group.cpp:1106/1261):
				// free-for-all rows never start rolls.
				if !it.FreeForAll && it.Quality >= uint32(grp.LootThreshold) {
					s.server.startGroupLootRoll(ctx, loot.TargetGUID, uint32(it.Slot), it.ItemEntry, it.Count, loot.MapID, loot.InstanceID, s.groupID, s)
				}
			}
			// Group::GroupLoot / NeedBeforeGreed quest-item loops
			// (Group.cpp:1192-1252/1337-1380): follow_loot_rules quest items
			// roll under group methods regardless of threshold, in
			// items.size()+index slot order (NormalSlotCount + qidx).
			qindices := make([]uint8, 0, len(loot.QuestItems))
			for qidx := range loot.QuestItems {
				qindices = append(qindices, qidx)
			}
			sort.Slice(qindices, func(i, j int) bool { return qindices[i] < qindices[j] })
			for _, qidx := range qindices {
				qit := loot.QuestItems[qidx]
				if qit.CustomFlags&itemFlagsCuFollowLootRules == 0 {
					continue
				}
				s.server.startGroupQuestLootRoll(ctx, loot.TargetGUID, uint32(loot.NormalSlotCount)+uint32(qidx), qidx, qit.ItemEntry, qit.Count, loot.MapID, loot.InstanceID, s.groupID, s)
			}
		}
	}
	return nil
}

// lootMasterListAnchor resolves the Group::MasterLoot source position
// (Group.cpp:1435-1447): Player::IsAtGroupRewardDistance measures from the
// looted object (Player.cpp:24160), not the master looter — creature/
// vehicle loot from the live motion, static gameobjects from the
// gameobject row. Returns false when the source can't be resolved.
// lootMasterListAnchor resolves the looted object's position and
// combat reach (creature motion reach; gameobjects reach 0,
// Object.h:313) for the IsAtGroupRewardDistance GetDistance leg
// (Object.cpp:1169-1173).
func (s *Server) lootMasterListAnchor(ctx context.Context, loot *activeLootState) (float32, float32, float32, float64, bool) {
	if s == nil || loot == nil {
		return 0, 0, 0, 0, false
	}
	switch uint16(loot.TargetGUID >> 48) {
	case 0xF130, 0xF150:
		if motion := s.findCreatureMotion(loot.MapID, loot.InstanceID, loot.TargetGUID); motion != nil {
			return motion.X, motion.Y, motion.Z, float64(motion.CombatReach), true
		}
	case 0xF110:
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			low := uint32(loot.TargetGUID & 0xFFFFFFFF)
			var x, y, z float32
			if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT position_x, position_y, position_z FROM gameobject WHERE guid = ? LIMIT 1`, low).Scan(&x, &y, &z); err == nil {
				return x, y, z, 0, true
			}
		}
	}
	return 0, 0, 0, 0, false
}

// lootSourceReach is the looted object's combat reach for
// IsAtGroupRewardDistance sites that already carry its position:
// creature motion reach, 0 for gameobjects and unresolvable sources.
func (s *Server) lootSourceReach(loot *activeLootState) float64 {
	if s == nil || loot == nil {
		return 0
	}
	if motion := s.findCreatureMotion(loot.MapID, loot.InstanceID, loot.TargetGUID); motion != nil {
		return float64(motion.CombatReach)
	}
	return 0
}

func (s *session) sendLootMasterList(loot *activeLootState) {
	if s.server == nil || s.groupID == 0 {
		return
	}
	s.server.groupsMu.Lock()
	grp := s.server.groups[s.groupID]
	s.server.groupsMu.Unlock()
	if grp == nil || grp.LootMethod != 2 { // 2 = MASTER_LOOT
		return
	}
	// Group::MasterLoot (Group.cpp:1435-1447): the master-looter list
	// carries the members at Player::IsAtGroupRewardDistance (Player.cpp:24160)
	// of the looted object — same map and instance as the source, within
	// MaxGroupXPDistance (default 74, not 100). The caller is the member, so
	// a dead member's distance is measured from their corpse
	// (groupRewardAnchorPos), not the ghost.
	ax, ay, az, srcReach, ok := s.server.lootMasterListAnchor(context.Background(), loot)
	if !ok {
		// Unresolvable source: keep the master-looter anchor rather than
		// sending no list at all.
		ax, ay, az, srcReach = s.player.X, s.player.Y, s.player.Z, float64(s.player.CombatReach)
	}
	members := s.server.getGroupSessions(s.groupID)
	var nearMembers []*session
	for _, m := range members {
		if m.player == nil || m.player.Map != loot.MapID || m.player.InstanceID != loot.InstanceID {
			continue
		}
		mx, my, mz := groupRewardAnchorPos(m)
		if s.isDungeonMap(loot.MapID) || adjustedDistance3D(distance3D(mx, my, mz, ax, ay, az), groupRewardAnchorReach(m), srcReach) <= s.server.Config.MaxGroupXPDistance {
			nearMembers = append(nearMembers, m)
		}
	}
	buf := protocol.NewBuffer(1 + len(nearMembers)*8)
	buf.WriteU8(uint8(len(nearMembers)))
	for _, m := range nearMembers {
		buf.WriteU64(m.playerGUID)
	}
	for _, m := range nearMembers {
		_ = m.write(uint16(protocol.OpcodeSMSG_LOOT_MASTER_LIST), buf.Bytes(), true)
	}
}

func (s *session) sendLootError(guid uint64, code uint8) error {
	packet := protocol.NewBuffer(10)
	packet.WriteU64(guid)
	packet.WriteU8(0)
	packet.WriteU8(code)
	return s.write(uint16(protocol.OpcodeSMSG_LOOT_RESPONSE), packet.Bytes(), true)
}

func (s *session) clearCreatureLoot(loot *activeLootState) {
	if loot == nil || s.server == nil {
		return
	}
	high := uint16(loot.TargetGUID >> 48)
	guids := []uint64{loot.TargetGUID}
	if high != 0xF110 {
		guid := uint32(loot.TargetGUID & 0x00FFFFFF)
		creatureEntry := uint32((loot.TargetGUID >> 24) & 0x00FFFFFF)
		guids = append(guids, creatureWorldGUID(guid, creatureEntry))
	}
	s.server.clearLootState(loot.MapID, loot.InstanceID, guids...)
	if high != 0xF110 {
		guid := uint32(loot.TargetGUID & 0x00FFFFFF)
		creatureEntry := uint32((loot.TargetGUID >> 24) & 0x00FFFFFF)
		stdGUID := creatureWorldGUID(guid, creatureEntry)
		// DoLootRelease creature arm (LootHandler.cpp:372-381): a
		// fully-looted dead creature runs AllLootRemovedFromCorpse —
		// the decay shortening (and respawn push) below. The record
		// lookup is itself the dead gate: live pickpocketed creatures
		// hold no respawn record, so the call is a no-op for them.
		s.server.applyAllLootRemovedFromCorpse(time.Now(), guid, loot.MapID, loot.InstanceID, loot.LootType == lootTypeSkinning)
		// Loot::isLooted (Loot.h:236) turns true when the corpse's loot fully
		// empties: clearCreatureLoot only runs on empty-loot paths, so the
		// motion flips to looted here (respawn clears it in kill.go).
		if motion := s.server.findCreatureMotion(loot.MapID, loot.InstanceID, stdGUID); motion != nil {
			motion.Looted = true
			// Creature::AllLootRemovedFromCorpse skinnable arm (Creature.cpp:2827-2833):
			// a fully-looted non-skinning corpse with a skinning loot id becomes skinnable.
			if loot.LootType != lootTypeSkinning {
				s.maybeSetMotionSkinnable(motion, loot.MapID, loot.InstanceID, loot.TargetGUID, stdGUID)
			}
		}
		s.server.broadcastCreatureValuesUpdateInInstance(loot.MapID, loot.InstanceID, loot.TargetGUID, map[int]uint32{unitFieldDynamicFlags: 0})
		s.server.broadcastCreatureValuesUpdateInInstance(loot.MapID, loot.InstanceID, stdGUID, map[int]uint32{unitFieldDynamicFlags: 0})
	}
}

// maybeSetMotionSkinnable mirrors the SetFlag arm of
// Creature::AllLootRemovedFromCorpse (Creature.cpp:2827-2833): a fully
// looted (motion.Looted) non-skinning corpse becomes skinnable when the
// template names a skinning loot id that actually has rows in
// skinning_loot_template (the HaveLootFor arm) and someone still holds the
// loot rights (the hasLootRecipient arm). The !IsPet() arm is structural:
// creature loot states are only ever created for world-creature GUIDs, so
// pet motions never reach here. The RATE_CORPSE_DECAY_LOOTED shortening
// (Creature.cpp:2835-2845) rides applyAllLootRemovedFromCorpse
// (kill.go), which sets the corpse-remove time to now +
// CorpseDelay * RATE_CORPSE_DECAY_LOOTED.
func (s *session) maybeSetMotionSkinnable(motion *creatureMotion, mapID, instanceID uint32, targetGUID, stdGUID uint64) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || motion == nil {
		return
	}
	wdb := s.server.WorldStore.DB
	ctx := context.Background()
	var skinLootID int64
	if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(skinloot, 0) FROM creature_template WHERE entry = ? LIMIT 1", motion.Entry).Scan(&skinLootID); err != nil || skinLootID == 0 {
		return
	}
	var rows int64
	if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM skinning_loot_template WHERE Entry = ?", skinLootID).Scan(&rows); err != nil || rows == 0 {
		return
	}
	s.server.lootMu.Lock()
	_, found := s.server.creatureLootOwners[lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: targetGUID}]
	if !found {
		_, found = s.server.creatureLootOwners[lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: stdGUID}]
	}
	s.server.lootMu.Unlock()
	if !found {
		return
	}
	s.server.motionMu.Lock()
	motion.UnitFlags |= unitFlagSkinnable
	flags := motion.UnitFlags
	s.server.motionMu.Unlock()
	s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, motion.GUID, map[int]uint32{unitFieldFlags: flags})
}

// openSkinningLoot mirrors the LOOT_SKINNING arm of Player::SendLoot
// (Player.cpp:8834-8843) as driven by Spell::EffectSkinning
// (SpellEffects.cpp:4464-4492): the creature's loot is cleared and refilled
// from skinning_loot_template[SkinLootId] (no entry fallback — C++ passes
// SkinLootId straight through), the loot type is LOOT_SKINNING, and the
// recipient is the skinner alone (SetLootRecipient(this, false)); group
// rights are skipped (Player.cpp:8849). The OWNER permission and the
// recipient-only CanLoot arm (Player.cpp:18118) ride the existing
// creatureLootAllowed owner check: a GroupID-0 owner reduces it to the
// player-GUID match, exactly the C++ arm.
func (s *session) openSkinningLoot(ctx context.Context, targetGUID uint64, entry uint32) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	guid := uint32(targetGUID & 0x00FFFFFF)
	stdKey := creatureWorldGUID(guid, entry)
	// Player::SendLoot head (Player.cpp:8526-8527): opening new loot releases
	// the previously open window first — unconditionally, including a
	// same-target re-open (C++ has no exemption). A first skinning fill
	// clears and re-fills below (Player.cpp:8842-8848); an existing
	// skinning window is re-shown as-is instead (Player.cpp:8835-8841).
	if prev := s.activeLoot; prev != nil {
		s.doLootRelease(prev)
	}
	s.server.lootMu.Lock()
	key := lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: targetGUID}
	standardKey := lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: stdKey}
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	loot := s.server.creatureLoot[key]
	if loot == nil {
		loot = s.server.creatureLoot[standardKey]
	}
	if loot == nil {
		loot = &activeLootState{TargetGUID: targetGUID, MapID: s.player.Map, InstanceID: s.player.InstanceID, Items: make(map[uint8]lootItem),
			MaxDuplicates: s.server.lootMaxDuplicates(s.player.Map, uint8(s.playerSpawnMode()))}
		s.server.creatureLoot[key] = loot
		s.server.creatureLoot[standardKey] = loot
	}
	// Player::SendLoot creature arm (Player.cpp:8835-8841): an existing
	// LOOT_SKINNING window is shown as-is with OWNER/NONE permission by
	// recipient — a second skinning cast must not re-roll the loot. The
	// recipient is the skinner recorded at the first fill.
	if loot.LootType == lootTypeSkinning {
		skinOwner, skinOwnerOK := s.server.creatureLootOwners[key]
		if !skinOwnerOK {
			skinOwner, skinOwnerOK = s.server.creatureLootOwners[standardKey]
		}
		if !skinOwnerOK || skinOwner.PlayerGUID != s.playerGUID {
			s.server.lootMu.Unlock()
			s.interruptCurrentCast()
			// Player::SendLoot (Player.cpp:8911-8912): the permission-NONE arm
			// answers with the cleared loot GUID (0), not the target GUID —
			// the entry DoLootRelease already cleared it (LootHandler.cpp:262).
			return s.sendLootError(0, 0) == nil
		}
		s.server.lootMu.Unlock()
		loot.addViewer(s)
		s.activeLoot = loot
		s.interruptCurrentCast()
		return s.finishLootOpen(ctx, loot)
	}
	// Loot::clear() + SendLoot's loot->loot_type = LOOT_SKINNING (Player.cpp:8894).
	// Loot::clear (Loot.cpp:117-138) also drops the per-viewer FFA takes —
	// the old corpse loot's FFATaken must not leak into the skinning window.
	loot.Items = make(map[uint8]lootItem)
	loot.QuestItems = nil
	loot.FFATaken = nil
	loot.QuestFFATaken = nil
	loot.Money = 0
	loot.LootType = lootTypeSkinning
	// Loot::FillLoot personal arm (Loot.cpp:214-232): the skinning fill
	// passes personal=true (Player.cpp:8843), so skinning quest rows
	// belong to the skinner alone.
	loot.QuestPersonalGUID = s.playerGUID
	loot.NormalSlotCount = 0
	loot.RoundRobinPlayer = 0
	loot.Viewers = make(map[uint64]*session)
	if s.server.creatureLootOwners == nil {
		s.server.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
	}
	owner := lootOwnerState{PlayerGUID: s.playerGUID}
	s.server.creatureLootOwners[key] = owner
	s.server.creatureLootOwners[standardKey] = owner
	s.server.lootMu.Unlock()
	var skinLootID int64
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(skinloot, 0) FROM creature_template WHERE entry = ? LIMIT 1", entry).Scan(&skinLootID)
	if skinLootID != 0 {
		s.server.fillLootTemplate(ctx, wdb, "skinning_loot_template", skinLootID, lootModeDefault, loot)
		s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
	}
	loot.addViewer(s)
	s.activeLoot = loot
	s.interruptCurrentCast()
	return s.finishLootOpen(ctx, loot)
}

// openPickpocketLoot mirrors the LOOT_PICKPOCKETING arm of Player::SendLoot
// (Player.cpp:8754-8790) as driven by Spell::EffectPickPocket
// (SpellEffects.cpp:2563-2578). The open gates (living creature,
// humanoid-or-undead mask, hostile, INTERACTION_DISTANCE) already ran in
// handleEffectPickPocket; this is the SendLoot body. Pickpocket loot is
// generated once: a second cast before the refill timer elapses answers
// LOOT_ERROR_ALREADY_PICKPOCKETED instead of regenerating
// (Creature::CanGeneratePickPocketLoot, Creature.cpp:3384), and an
// already-generated window is kept as-is (C++ "still has pickpocket loot
// generated & not fully taken"). Generation clears the loot, fills from
// pickpocketing_loot_template[pickpocketLootId] (no entry fallback — C++
// passes pickpocketLootId straight through), sets gold = 10 *
// (urand(0, creatureLvl/2) + urand(0, playerLvl/2)) (RATE_DROP_MONEY has no Go
// model, matching the existing unrated-gold convention), stores
// loot_type = LOOT_PICKPOCKETING (Player.cpp:8894), and assigns the
// pickpocketer as the sole recipient (SetLootRecipient(this, false)); the
// OWNER permission rides the existing creatureLootAllowed owner check with
// a GroupID-0 owner, and the pickpocket arm never touches the group ladder
// (Player.cpp:8792-8875 sit in the non-pickpocket else), so the group
// slot-type block in sendLootResponse skips LOOT_PICKPOCKETING. The refill
// timer (Creature::StartPickPocketRefillTimer, Creature.cpp:3379) is keyed
// on the per-instance loot key — Go stores no per-Creature field.
func (s *session) openPickpocketLoot(ctx context.Context, targetGUID uint64, entry, creatureLevel uint32) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	wdb := s.server.WorldStore.DB
	guid := uint32(targetGUID & 0x00FFFFFF)
	stdKey := creatureWorldGUID(guid, entry)
	// Player::SendLoot head (Player.cpp:8526-8527): opening new loot releases
	// the previously open window first — unconditionally, including a
	// same-target re-open (C++ has no exemption); the still-generated
	// window below is kept as-is exactly like the C++ arm.
	if prev := s.activeLoot; prev != nil {
		s.doLootRelease(prev)
	}
	s.server.lootMu.Lock()
	key := lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: targetGUID}
	standardKey := lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: stdKey}
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	loot := s.server.creatureLoot[key]
	if loot == nil {
		loot = s.server.creatureLoot[standardKey]
	}
	if loot != nil && loot.LootType == lootTypePickpocketing {
		s.server.lootMu.Unlock()
		loot.addViewer(s)
		s.activeLoot = loot
		s.interruptCurrentCast()
		return s.finishLootOpen(ctx, loot)
	}
	// Creature::CanGeneratePickPocketLoot (Creature.cpp:3384). The restore
	// stamp is keyed under both guid forms like the loot itself, so either
	// form answers the gate.
	if s.server.pickpocketLootRestore[key] > time.Now().Unix() || s.server.pickpocketLootRestore[standardKey] > time.Now().Unix() {
		s.server.lootMu.Unlock()
		return s.sendLootError(targetGUID, lootErrorAlreadyPickpocketed) == nil
	}
	if loot == nil {
		loot = &activeLootState{TargetGUID: targetGUID, MapID: s.player.Map, InstanceID: s.player.InstanceID, Items: make(map[uint8]lootItem),
			MaxDuplicates: s.server.lootMaxDuplicates(s.player.Map, uint8(s.playerSpawnMode()))}
		s.server.creatureLoot[key] = loot
		s.server.creatureLoot[standardKey] = loot
	}
	// Loot::clear() + loot->loot_type = LOOT_PICKPOCKETING
	// (Player.cpp:8894); Creature::StartPickPocketRefillTimer
	// (Creature.cpp:3379). Loot::clear (Loot.cpp:117-138) also drops the
	// per-viewer FFA takes — the old loot's FFATaken must not leak into
	// the pickpocket window.
	loot.Items = make(map[uint8]lootItem)
	loot.QuestItems = nil
	loot.FFATaken = nil
	loot.QuestFFATaken = nil
	loot.Money = 0
	loot.LootType = lootTypePickpocketing
	// Loot::FillLoot personal arm (Loot.cpp:214-232): the pickpocket fill
	// passes personal=true (Player.cpp:8778), so pickpocket quest rows
	// belong to the pickpocketer alone.
	loot.QuestPersonalGUID = s.playerGUID
	loot.NormalSlotCount = 0
	loot.RoundRobinPlayer = 0
	loot.Viewers = make(map[uint64]*session)
	if s.server.creatureLootOwners == nil {
		s.server.creatureLootOwners = make(map[lootObjectKey]lootOwnerState)
	}
	owner := lootOwnerState{PlayerGUID: s.playerGUID}
	s.server.creatureLootOwners[key] = owner
	s.server.creatureLootOwners[standardKey] = owner
	if s.server.pickpocketLootRestore == nil {
		s.server.pickpocketLootRestore = make(map[lootObjectKey]int64)
	}
	restoreAt := time.Now().Unix() + s.server.pickpocketRefillSeconds()
	s.server.pickpocketLootRestore[key] = restoreAt
	s.server.pickpocketLootRestore[standardKey] = restoreAt
	s.server.lootMu.Unlock()
	var pickpocketLootID int64
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(pickpocketloot, 0) FROM creature_template WHERE entry = ? LIMIT 1", entry).Scan(&pickpocketLootID)
	if pickpocketLootID != 0 {
		s.server.fillLootTemplate(ctx, wdb, "pickpocketing_loot_template", pickpocketLootID, lootModeDefault, loot)
		s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
	}
	// Player.cpp:8781-8783: gold = 10 * (urand(0, creatureLvl/2) +
	// urand(0, playerLvl/2)) * RATE_DROP_MONEY.
	loot.Money = uint32(float64(10*(rand.Intn(int(creatureLevel)/2+1)+rand.Intn(int(s.player.Level)/2+1))) * s.server.Config.RateDropMoney)
	loot.addViewer(s)
	s.activeLoot = loot
	s.interruptCurrentCast()
	return s.finishLootOpen(ctx, loot)
}

func (s *Server) clearLootState(mapID, instanceID uint32, guids ...uint64) {
	if s == nil {
		return
	}
	s.lootMu.Lock()
	for _, guid := range guids {
		key := lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: guid}
		delete(s.creatureLoot, key)
		delete(s.creatureLootOwners, key)
	}
	for key, roll := range s.groupRolls {
		if roll == nil || key.Object.MapID != mapID || key.Object.InstanceID != instanceID {
			continue
		}
		for _, guid := range guids {
			if key.Object.GUID == guid {
				if roll.Timer != nil {
					roll.Timer.Stop()
				}
				delete(s.groupRolls, key)
				break
			}
		}
	}
	s.lootMu.Unlock()
}

// addLootMoney mirrors Player::ModifyMoney's positive arm
// (Player.cpp:22821-22840): an amount that would push the player past
// MAX_MONEY_AMOUNT is rejected outright (no partial add); the client gets
// EQUIP_ERR_TOO_MUCH_GOLD. The loot gold itself is still consumed —
// HandleLootMoneyOpcode zeroes loot->gold regardless of the cap outcome.
// On a successful add, Player::SetMoney fires the HIGHEST_GOLD_VALUE_OWNED
// criteria (Player.cpp:22842-22846).
func (s *session) addLootMoney(ctx context.Context, amount uint32) bool {
	if s == nil || s.player == nil || amount == 0 {
		return amount == 0
	}
	// The loot-gold gain runs through ModifyMoney: the money-change hook
	// fires first, and a gain past MAX_MONEY_AMOUNT is rejected with
	// EQUIP_ERR_TOO_MUCH_GOLD from the helper (the separate
	// OnPlayerMoneyLimit script hook still has no Go bridge).
	if amount > math.MaxInt32 {
		amount = math.MaxInt32
	}
	if !s.modifyPlayerMoney(ctx, int32(amount)) {
		return false
	}
	s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, s.player.Money)
	return true
}

func (s *session) handleLootMoney(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil || s.activeLoot == nil {
		return true
	}
	// HandleLootMoneyOpcode (LootHandler.cpp:104-212) has no zero-gold
	// early return: a loot with gold == 0 still runs NotifyMoneyRemoved,
	// the (zero) split/notify and the fully-looted item release below.
	// The old Money == 0 guard swallowed all three for gold-free loot
	// and for a duplicate money packet after the take.
	// HandleLootMoneyOpcode (LootHandler.cpp:116-158) resolves each arm
	// against the player's CURRENT map — C++ has no blanket map gate:
	// the item arm reads inventory (GetItemByGuid, map-independent), the
	// creature arm reads the current map (GetMap()->GetCreature, null
	// after a far teleport), and the GO arm reads the current map
	// (GetMap()->GetGameObject, null after a far teleport). No teleport
	// path clears the loot GUID in either tree (C++ clears it only in
	// DoLootRelease, LootHandler.cpp:262; Go only in doLootRelease), so a
	// CMSG_LOOT_MONEY after a far teleport reaches the per-arm gates
	// below instead of one blanket TOO_FAR answer.
	// HandleLootMoneyOpcode (LootHandler.cpp:132-142) Unit/Vehicle arm: the
	// creature must still be dead and lootable and within INTERACTION_DISTANCE,
	// else LOOT_ERROR_DIDNT_KILL / LOOT_ERROR_TOO_FAR. Gameobject loot keeps the
	// existing behavior (no owner model for the owned-bobber arm).
	// shareMoney starts true and the Unit/Vehicle arm below clears it for
	// pickpocket money (LootHandler.cpp:150-158).
	shareMoney := true
	if uint16(s.activeLoot.TargetGUID>>48) == 0xF110 {
		// HandleLootMoneyOpcode (LootHandler.cpp:116-126) GameObject arm:
		// a GO left on another map/instance is null on the player's
		// current map (GetMap()->GetGameObject) and the take is silent,
		// not a TOO_FAR error. The state lookup below keys on the loot's
		// old map, so without this gate its 3D-only distance check could
		// still pass at coincident coordinates on the new map.
		if s.activeLoot.MapID != s.player.Map || s.activeLoot.InstanceID != s.player.InstanceID {
			return true
		}
		// the money is only reachable when the GO is still there for the
		// player — owned GOs (fishing bobbers) skip the distance check, all
		// other types must be within GameObject::IsWithinDistInMap
		// (INTERACTION_DISTANCE, 5.0 — the autostore GO arm uses the same).
		// A blocked take is silent: C++ leaves
		// loot null and skips the money block without an error. Static GOs
		// have no server-side dynamic state, so a nil state allows the take.
		// shareMoney stays true for GOs — only corpse/item/pickpocket clear
		// it (LootHandler.cpp:157 comment).
		if goState := s.server.gameObjectState(s.activeLoot.MapID, s.activeLoot.InstanceID, s.activeLoot.TargetGUID); goState != nil && goState.OwnerGUID != s.playerGUID &&
			(s.player == nil || distance3D(s.player.X, s.player.Y, s.player.Z, goState.X, goState.Y, goState.Z) > 5.0) {
			return true
		}
	}
	if high := uint16(s.activeLoot.TargetGUID >> 48); high == 0xF101 {
		// HandleLootMoneyOpcode (LootHandler.cpp:128-139) Corpse arm:
		// the bones loot is taken only when the bones still stand
		// within INTERACTION_DISTANCE (5.0); a missing or far bones
		// leaves loot null and skips the money block silently. The
		// take is never shared (shareMoney=false).
		bones, _, ok := s.server.bonesLootSnapshot(s.activeLoot.MapID, s.activeLoot.InstanceID, uint32(s.activeLoot.TargetGUID&0xFFFFFFFF))
		if !ok || s.player == nil || distance3D(s.player.X, s.player.Y, s.player.Z, bones.x, bones.y, bones.z) > 5.0 {
			return true
		}
		shareMoney = false
	} else if high == 0x4000 {
		// HandleLootMoneyOpcode (LootHandler.cpp:134-139) Item arm: money in
		// a container item's loot is taken with no distance or permission
		// gate and is never shared (shareMoney=false). A container the
		// player no longer holds (Player::GetItemByGuid null) leaves loot
		// null — C++ skips the money block silently, so Go returns here.
		if !s.lootItemStillHeld(ctx, s.activeLoot.TargetGUID) {
			return true
		}
		shareMoney = false
	} else if high != 0xF110 {
		target, ok := s.getCombatTarget(ctx, s.activeLoot.TargetGUID)
		guid := uint32(s.activeLoot.TargetGUID & 0x00FFFFFF)
		entry := uint32((s.activeLoot.TargetGUID >> 24) & 0x00FFFFFF)
		// LootHandler.cpp:150-158 (HandleLootMoneyOpcode) Unit/Vehicle arm:
		// alive iff rogue pickpocketing (same gate as HandleAutostoreLootItem
		// above); pickpocket money is never shared
		// ("item, pickpocket and players can be looted only single player").
		isRoguePickpocket := s.player.Class == 4 && s.activeLoot.LootType == lootTypePickpocketing
		// LootHandler.cpp:150-158 Unit/Vehicle arm, current-map gate:
		// getCombatTarget's DB fallback resolves a creature by low GUID
		// regardless of map, while C++ reads only the player's current
		// map — a creature left behind is null, so the answer is
		// DIDNT_KILL (lootAllowed false), never TOO_FAR or a cross-map
		// take at coincident coordinates.
		mapMatches := s.activeLoot.MapID == s.player.Map && s.activeLoot.InstanceID == s.player.InstanceID
		lootAllowed := mapMatches && ok && (target.Health != 0) == isRoguePickpocket && s.server.creatureLootAllowed(s.activeLoot.MapID, s.activeLoot.InstanceID, s.activeLoot.TargetGUID, creatureWorldGUID(guid, entry), s.playerGUID, s.groupID)
		if !lootAllowed || !withinLootDistance(s, target) {
			code := uint8(0)
			if lootAllowed {
				code = 4
			}
			return s.sendLootError(s.activeLoot.TargetGUID, code) == nil
		}
		shareMoney = !isRoguePickpocket
	}
	copper := s.activeLoot.Money
	s.activeLoot.Money = 0
	// LootHandler.cpp:215-217: the money row leaves the persisted
	// container loot with the take.
	if s.activeLoot.StoredContainerGUID != 0 {
		s.server.removeStoredContainerLootMoney(ctx, s.activeLoot.StoredContainerGUID)
	}
	// The bones loot is a view of bones->loot (Player.cpp:8724), so the
	// money take lands on the shared object too.
	if uint16(s.activeLoot.TargetGUID>>48) == 0xF101 {
		s.server.syncBonesLoot(s.activeLoot.MapID, s.activeLoot.InstanceID, uint32(s.activeLoot.TargetGUID&0xFFFFFFFF), s.activeLoot.Money, s.activeLoot.Items, s.activeLoot.QuestItems)
	}

	// HandleLootMoneyOpcode (LootHandler.cpp:160): NotifyMoneyRemoved fires
	// before the split — viewers see SMSG_LOOT_CLEAR_MONEY ahead of the
	// SMSG_LOOT_MONEY_NOTIFY distribution, not after.
	s.activeLoot.broadcastMoneyRemoved()
	// LootHandler.cpp:157 (HandleLootMoneyOpcode): shareMoney is false for
	// item, pickpocket, and player-corpse loot — the split below only runs
	// for shared money.
	var nearMembers []*session
	if s.groupID != 0 && s.server != nil {
		allGroupSess := s.server.getGroupSessions(s.groupID)
		// Player::IsAtGroupRewardDistance (Player.cpp:24160): same map and
		// instance, then dungeon-always, else within MaxGroupXPDistance
		// (CONFIG_GROUP_XP_DISTANCE, default 74). The distance anchor is the
		// looter's CORPSE when the looter is dead (Player.cpp:24165-24166:
		// WorldObject const* player = GetCorpse(); if (!player || IsAlive())
		// player = this) — never the member's position variant.
		lx, ly, lz := groupRewardAnchorPos(s)
		inDungeon := s.isDungeonMap(s.player.Map)
		for _, m := range allGroupSess {
			if m.player != nil && m.player.Map == s.player.Map && m.player.InstanceID == s.player.InstanceID && (inDungeon || adjustedDistance3D(distance3D(lx, ly, lz, m.player.X, m.player.Y, m.player.Z), groupRewardAnchorReach(s), float64(m.player.CombatReach)) <= s.server.Config.MaxGroupXPDistance) {
				nearMembers = append(nearMembers, m)
			}
		}
	}

	if len(nearMembers) > 1 && shareMoney {
		copperPerPlayer := copper / uint32(len(nearMembers))
		for _, m := range nearMembers {
			// Player::ModifyMoney (Player.cpp:22827-22838): the add is
			// rejected outright past the cap, but the notify + LOOT_MONEY
			// criteria still fire (LootHandler.cpp:183-195).
			if m.addLootMoney(ctx, copperPerPlayer) {
				m.questMoneyChanged(ctx)
				if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", m.player.Money, m.playerGUID)
				}
			}
			// HandleLootMoneyOpcode (LootHandler.cpp:104): the achievement
			// fires per recipient, including the split path.
			m.updateAchievementCriteria(criteriaTypeLootMoney, 0, copperPerPlayer)
			notify := protocol.NewBuffer(5)
			notify.WriteU32(copperPerPlayer)
			notify.WriteU8(0) // 0 = "Your share is..."
			_ = m.write(uint16(protocol.OpcodeSMSG_LOOT_MONEY_NOTIFY), notify.Bytes(), true)
			m.sendPlayerUpdate()
		}
	} else {
		if s.addLootMoney(ctx, copper) {
			s.questMoneyChanged(ctx)
			if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
			}
		}
		s.updateAchievementCriteria(criteriaTypeLootMoney, 0, copper)
		notify := protocol.NewBuffer(5)
		notify.WriteU32(copper)
		notify.WriteU8(1) // 1 = "You loot..."
		_ = s.write(uint16(protocol.OpcodeSMSG_LOOT_MONEY_NOTIFY), notify.Bytes(), true)
		s.sendPlayerUpdate()
	}
	// HandleLootMoneyOpcode (LootHandler.cpp:210-212): the Eluna OnLootMoney
	// hook fires after BOTH arms — the group-split arm has no separate gate —
	// with the looter and the full loot gold. The old comment (and the old
	// call site, inside the solo arm only) was factually wrong.
	s.fireLootMoneyHook(ctx, copper)

	// LootHandler.cpp:210-212 (HandleLootMoneyOpcode): the fully-looted
	// cleanup runs only for ITEM loot, via DoLootRelease — whose item arm
	// destroys the emptied container. Creature and gameobject loot get no
	// take-time cleanup (the money handler has no corpse/GO legs): the
	// dynflag strip, the skinnable transition and the loot clear run at
	// DoLootRelease (window close), so a corpse whose last copper is taken
	// keeps its lootable sparkle until the window closes.
	if lootFullyLooted(s.activeLoot) && s.activeLoot.LootItemGUID != 0 {
		s.doLootRelease(s.activeLoot)
	}
	s.debug("loot money collected", "account", s.accountName, "copper", copper)
	return true
}

func (s *session) handleAutostoreLootItem(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	// LootHandler.cpp:87-97: with no open loot window GetLootGUID is empty,
	// so the take falls to the creature arm and answers LOOT_ERROR_DIDNT_KILL.
	if s.activeLoot == nil {
		return s.sendLootError(0, 0) == nil
	}
	// LootHandler.cpp:37-102 has no map/instance gate and no dead/ghost gate
	// in this handler or in Player::StoreLootItem. A post-open teleport
	// resolves per arm below: the creature arm answers DIDNT_KILL
	// (GetCreature on the player's map returns null), the GO arm answers
	// SendLootRelease (GetGameObject returns null), and the item arm is
	// map-independent so the take proceeds. A dead player with an open
	// window can still autostore.
	high := uint16(s.activeLoot.TargetGUID >> 48)
	if high == 0xF110 {
		// LootHandler.cpp (HandleAutostoreLootItemOpcode): the GameObject arm
		// resolves the GO on the player's map; a missing GO, or a non-owned,
		// non-fishing-hole GO beyond INTERACTION_DISTANCE (5.0), answers
		// SendLootRelease — owned GOs (fishing bobbers) and fishing holes
		// skip the distance check entirely. A GO recorded on a map the
		// player has since left is the C++ !go case (GetGameObject on the
		// player's map returns null), so the answer is the release, not
		// LOOT_ERROR_TOO_FAR.
		if !s.gameObjectLootTakeAllowed(ctx) {
			return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
		}
	} else if high == 0xF101 {
		// HandleAutostoreLootItemOpcode (LootHandler.cpp:71-79) Corpse
		// arm: the bones must still stand; unlike the creature arm
		// there is no distance check here, only the null check.
		if _, _, ok := s.server.bonesLootSnapshot(s.activeLoot.MapID, s.activeLoot.InstanceID, uint32(s.activeLoot.TargetGUID&0xFFFFFFFF)); !ok {
			return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
		}
	} else if s.activeLoot.LootItemGUID == 0 {
		target, validTarget := s.getCombatTarget(ctx, s.activeLoot.TargetGUID)
		// LootHandler.cpp:87-97 (HandleAutostoreLootItem) Unit/Vehicle arm:
		// the creature must be alive iff the taker is a rogue lifting an
		// already-open pickpocket window (loot_type == LOOT_PICKPOCKETING);
		// every other loot take still requires the corpse. CLASS_ROGUE = 4
		// (SharedDefines.h). The error code splits on the gate that failed:
		// a failed alive-gate is LOOT_ERROR_DIDNT_KILL, a passed gate with
		// a dead/lost target out of range is LOOT_ERROR_TOO_FAR
		// (lootAllowed ? LOOT_ERROR_TOO_FAR : LOOT_ERROR_DIDNT_KILL).
		isRoguePickpocket := s.player.Class == 4 && s.activeLoot.LootType == lootTypePickpocketing
		lootAllowed := validTarget && target.Map == s.player.Map && target.InstanceID == s.player.InstanceID && (target.Health != 0) == isRoguePickpocket
		if !lootAllowed {
			return s.sendLootError(s.activeLoot.TargetGUID, 0) == nil
		}
		if !withinLootDistance(s, target) {
			return s.sendLootError(s.activeLoot.TargetGUID, 4) == nil
		}
	}
	// LootHandler.cpp (HandleAutostoreLootItemOpcode): the IsItem arm resolves
	// the item with Player::GetItemByGuid — an item the player no longer
	// holds (destroyed or moved out of the inventory since the window opened)
	// answers SendLootRelease instead of reaching StoreLootItem. The
	// alive/distance gates of the Unit/Vehicle arm above don't apply to item
	// loot (containers, disenchant/prospect/mill windows); only the
	// possession check does.
	if s.activeLoot.LootItemGUID != 0 && !s.lootItemStillHeld(ctx, s.activeLoot.LootItemGUID) {
		return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
	}
	// HandleAutostoreLootItemOpcode (LootHandler.cpp:37-102) runs the
	// type gates above BEFORE Player::StoreLootItem, so the slot check
	// below must not precede them: a far player taking a missing slot
	// answers TOO_FAR/DIDNT_KILL (or the release), not
	// EQUIP_ERR_ALREADY_LOOTED. The slot resolution itself is
	// StoreLootItem's LootItemInSlot arm (Loot.cpp:446), which runs
	// after the handler gates.
	lootSlot := payload[0]
	it, ok := s.activeLoot.Items[lootSlot]
	// Loot::LootItemInSlot (Loot.cpp:446): slots at/above items.size() index
	// into the viewer's quest list, not the raw quest_items vector.
	questIndex := uint8(0)
	isQuestItem := false
	if !ok && lootSlot >= s.activeLoot.NormalSlotCount {
		questList := s.viewerQuestLootList(ctx, s.activeLoot)
		if pos := int(lootSlot - s.activeLoot.NormalSlotCount); pos < len(questList) {
			questIndex = questList[pos]
			if qit, found := s.activeLoot.QuestItems[questIndex]; found {
				it = qit
				isQuestItem = true
			}
		}
	}
	// Player::StoreLootItem (Player.cpp:25059-25063): a missing or already
	// taken slot answers EQUIP_ERR_ALREADY_LOOTED, not a silent drop.
	if !ok && !isQuestItem {
		s.sendEquipError(equipErrAlreadyLooted, 0)
		return true
	}

	// Loot::LootItemInSlot (Loot.cpp:466-480/491-494) returns null for an
	// already-taken free-for-all copy BEFORE StoreLootItem's
	// AllowedForPlayer gate, so a repeat take answers
	// EQUIP_ERR_ALREADY_LOOTED even when the taker no longer passes
	// AllowedForPlayer — the check must run here, not only inside
	// storeTakenLootRow after the gate.
	if it.FreeForAll {
		if isQuestItem {
			if s.activeLoot.QuestFFATaken[questIndex][s.playerGUID] {
				s.sendEquipError(equipErrAlreadyLooted, 0)
				return true
			}
		} else if s.activeLoot.FFATaken[lootSlot][s.playerGUID] {
			s.sendEquipError(equipErrAlreadyLooted, 0)
			return true
		}
	}

	// Player::StoreLootItem (Player.cpp:25071-25075): the AllowedForPlayer
	// gate is re-checked at take time for every item, not just quest
	// rows; an item the viewer no longer qualifies for (faction recipe
	// learned, quest completed since the window opened, a raw take
	// opcode on a hidden row) answers with a silent loot release,
	// not an error.
	if !s.lootItemAllowedForPlayer(ctx, it, false) {
		return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
	}

	// Player::StoreLootItem (Player.cpp:25076-25086): the blocked and
	// roll-winner gates are unconditional in C++ — they also bind a
	// player who left the group after the window opened, where the
	// group-gated recomputation below no longer runs. Quest items skip
	// the blocked gate (Player.cpp:25076-25080); the roll-winner gate
	// has no such exemption.
	if s.activeLoot.LootItemGUID == 0 {
		if !isQuestItem && it.IsBlocked {
			return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
		}
		if it.RollWinner != 0 && it.RollWinner != s.playerGUID {
			return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
		}
	}

	// Item-target loot skips the group-method gate entirely: the SendLoot
	// item arm fills with personal=true (Player.cpp:8675-8690, Loot.cpp:214-232
	// skips the group block for personal fills) and never calls Group::GroupLoot
	// or Group::MasterLoot, so no item row is ever is_blocked or roll-gated by
	// group rules. The recomputed master-loot gate below would otherwise refuse
	// a grouped player's take of any over-threshold container item (e.g. an epic
	// under master loot) and answer SendLootRelease, while C++ takes it: the
	// blocked flag it approximates is only ever set by the group-loot paths.
	if s.activeLoot.LootItemGUID == 0 && s.server != nil && s.groupID != 0 {
		s.server.groupsMu.Lock()
		grp := s.server.groups[s.groupID]
		s.server.groupsMu.Unlock()
		if grp != nil {
			isOverThreshold := it.Quality >= uint32(grp.LootThreshold)
			// Player::StoreLootItem (Player.cpp:25076-25080): quest items
			// skip the blocked gate entirely ("questitems use the blocked
			// field for other purposes"), so a master-loot
			// follow_loot_rules quest row stays takeable even though
			// Group::MasterLoot (Group.cpp:1419-1422) marks it blocked.
			// Group::MasterLoot never blocks free-for-all rows.
			if grp.LootMethod == 2 && isOverThreshold && !it.FreeForAll && !isQuestItem {
				// Player::StoreLootItem (Player.cpp:25076-25080): a blocked
				// item answers with SendLootRelease, not a silent drop.
				return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
			}
			if (grp.LootMethod == 3 || grp.LootMethod == 4) && isOverThreshold {
				rollKey := lootRollKey{Object: s.activeLoot.objectKey(), Slot: uint32(it.Slot)}
				s.server.lootMu.Lock()
				activeRoll := s.server.groupRolls[rollKey]
				s.server.lootMu.Unlock()
				// Player::StoreLootItem (Player.cpp:25077-25080): a
				// blocked item answers with SendLootRelease, not a
				// silent drop.
				if activeRoll != nil || it.IsBlocked {
					return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
				}
				// Player::StoreLootItem (Player.cpp:25082-25086): a roll
				// won by someone else releases the window.
				if it.RollWinner != 0 && it.RollWinner != s.playerGUID {
					return s.sendLootReleaseResponse(s.activeLoot.TargetGUID) == nil
				}
			}
			// No round-robin take-time gate: C++ enforces round-robin only
			// at view time (Loot.cpp:675-689); Player::StoreLootItem has
			// zero round-robin checks, so a take on another member's row
			// succeeds.
		}
	}

	stored := s.storeTakenLootRow(ctx, s.activeLoot, lootSlot, it, isQuestItem, questIndex)
	if stored && uint16(s.activeLoot.TargetGUID>>48) == 0xF101 {
		s.server.syncBonesLoot(s.activeLoot.MapID, s.activeLoot.InstanceID, uint32(s.activeLoot.TargetGUID&0xFFFFFFFF), s.activeLoot.Money, s.activeLoot.Items, s.activeLoot.QuestItems)
	}
	return stored
}

// gameObjectLootTakeAllowed mirrors the GameObject arm of
// WorldSession::HandleAutostoreLootItemOpcode (LootHandler.cpp): the take
// resolves the GO on the player's map. A missing GO — including one recorded
// on a map the player has since left (C++'s GetGameObject on the player's map
// returns null) — answers false, as does a GO that is neither owned by the
// player nor a fishing hole and sits beyond INTERACTION_DISTANCE (5.0).
// Owned GOs (fishing bobbers) and fishing holes skip the distance check
// entirely.
func (s *session) gameObjectLootTakeAllowed(ctx context.Context) bool {
	if s == nil || s.player == nil || s.server == nil || s.activeLoot == nil {
		return false
	}
	loot := s.activeLoot
	if dyn := s.server.gameObjectState(s.player.Map, s.player.InstanceID, loot.TargetGUID); dyn != nil {
		if dyn.OwnerGUID != s.playerGUID && dyn.Type != GameObjectTypeFishingHole &&
			distance3D(s.player.X, s.player.Y, s.player.Z, dyn.X, dyn.Y, dyn.Z) > 5.0 {
			return false
		}
		return true
	}
	wdb := s.server.WorldStore.DB
	if wdb == nil {
		return false
	}
	lowGUID := uint32(loot.TargetGUID & 0x00FFFFFF)
	entry := uint32((loot.TargetGUID >> 24) & 0x00FFFFFF)
	var goMap uint32
	var goX, goY, goZ float32
	var goType uint8
	err := wdb.QueryRowContext(ctx, `SELECT g.map, g.position_x, g.position_y, g.position_z, COALESCE(t.type, 0)
		FROM gameobject AS g
		JOIN gameobject_template AS t ON t.entry = g.id
		WHERE g.guid = ? AND g.id = ? LIMIT 1`, lowGUID, entry).Scan(&goMap, &goX, &goY, &goZ, &goType)
	if err != nil {
		err = wdb.QueryRowContext(ctx, `SELECT g.map, g.position_x, g.position_y, g.position_z, COALESCE(t.type, 0)
			FROM gameobject AS g
			JOIN gameobject_template AS t ON t.entry = g.id
			WHERE g.guid = ? LIMIT 1`, lowGUID).Scan(&goMap, &goX, &goY, &goZ, &goType)
	}
	if err != nil || goMap != s.player.Map {
		return false
	}
	// Static GOs have no owner, so they are never distance-exempt unless
	// they are fishing holes.
	if goType != GameObjectTypeFishingHole &&
		distance3D(s.player.X, s.player.Y, s.player.Z, goX, goY, goZ) > 5.0 {
		return false
	}
	return true
}

// lootItemStillHeld mirrors the IsItem arm of
// WorldSession::HandleAutostoreLootItemOpcode (LootHandler.cpp):
// Player::GetItemByGuid resolves the item across the player's whole
// inventory (inventory/bank/equipped); an item the player no longer holds
// since the loot window opened makes the take answer SendLootRelease.
func (s *session) lootItemStillHeld(ctx context.Context, itemGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var held int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_inventory WHERE guid = ? AND item = ? LIMIT 1", s.playerGUID, itemGUID).Scan(&held); err != nil {
		return false
	}
	return held > 0
}

// storeTakenLootRow runs the post-gate take of one loot row
// (Player::StoreLootItem, Player.cpp:25057-25136): the inventory store,
// the loot achievement criteria, the free-for-all / quest / normal
// mark-and-notify arm, the item push result, and the fully-looted close.
func (s *session) storeTakenLootRow(ctx context.Context, loot *activeLootState, lootSlot uint8, it lootItem, isQuestItem bool, questIndex uint8) bool {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	// Loot::LootItemInSlot (Loot.cpp:466-480/491-494): a repeat take on an
	// already-taken free-for-all copy (qitem->is_looted on the quest leg,
	// ffaitem->is_looted on the normal leg, both per-viewer) returns
	// nullptr, so StoreLootItem answers EQUIP_ERR_ALREADY_LOOTED before any
	// inventory store — the check must precede the store, never follow it.
	if it.FreeForAll {
		if isQuestItem {
			if loot.QuestFFATaken[questIndex][s.playerGUID] {
				s.sendEquipError(equipErrAlreadyLooted, 0)
				return true
			}
		} else if loot.FFATaken[lootSlot][s.playerGUID] {
			s.sendEquipError(equipErrAlreadyLooted, 0)
			return true
		}
	}
	res, err := s.storeOrStackItem(ctx, s.playerGUID, it.ItemEntry, it.Count)
	if err != nil {
		// Player.cpp:25130-25135: any CanStoreNewItem failure answers with
		// the specific equip error — including EQUIP_ERR_CANT_CARRY_MORE_OF_THIS
		// for unique items — never a silent drop.
		gate := s.canStoreNewItem(ctx, s.playerGUID, it.ItemEntry, it.Count)
		if gate == equipErrOk {
			gate = equipErrInvFull
		}
		s.sendEquipError(gate, 0)
		return true
	}
	// Player::StoreLootItem (Player.cpp:25096): the new item is created
	// with the loot row's randomPropertyId. Random-enchant rows are
	// equipment and never merge into an existing stack, so the property
	// lands on the fresh instance (ItemGUID); a merged fill keeps the
	// pile's existing instance untouched.
	if it.RandomPropertyID != 0 && res != nil && !res.IsStack && res.ItemGUID != 0 {
		_, _ = cdb.ExecContext(ctx, `UPDATE item_instance SET randomPropertyId = ?, enchantments = ? WHERE guid = ?`, it.RandomPropertyID, s.server.randomPropertyEnchantments(it.RandomPropertyID), res.ItemGUID)
	}
	// Player::StoreLootItem (Player.cpp:25095) -> Player::StoreNewItem
	// (Player.cpp:12147): the fresh item carries the row's allowed looters;
	// bind the BoP-tradeable window when the set qualifies.
	if res != nil && !res.IsStack && res.ItemGUID != 0 {
		s.bindLootSoulboundTradeable(ctx, s.playerGUID, res.ItemGUID, it.ItemEntry, it.AllowedLooters)
	}
	// Player::StoreLootItem (Player.cpp:25136-25137): a row taken from a
	// persisted container leaves the stored loot too.
	if loot.StoredContainerGUID != 0 {
		s.server.removeStoredContainerLootItem(ctx, loot.StoredContainerGUID, it.ItemEntry, it.Count)
	}
	s.updateAchievementCriteria(criteriaTypeLootItem, it.ItemEntry, it.Count)
	s.updateAchievementCriteria(criteriaTypeLootType, uint32(loot.LootType), it.Count)
	if it.Quality >= 4 {
		s.updateAchievementCriteria(criteriaTypeLootEpicItem, it.ItemEntry, it.Count)
		s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, it.ItemEntry, it.Count)
	}
	// Player::StoreLootItem (Player.cpp:25097-25124): the quest take arm
	// marks the taker's per-viewer qitem copy; a non-free-for-all quest
	// row is gone for everyone (Go deletes the shared row), while a
	// free-for-all quest row survives the take so the other viewers keep
	// their own copies.
	if it.FreeForAll && !isQuestItem {
		// Player::StoreLootItem free-for-all arm (Player.cpp:25107-25113):
		// the take marks only the taker's PlayerFFAItems entry
		// (Loot::LootItemInSlot, Loot.cpp:466-480); the shared row stays
		// for the other viewers and SMSG_LOOT_REMOVED goes to the taker
		// alone. The repeat-take guard runs before the store above.
		if loot.FFATaken == nil {
			loot.FFATaken = make(map[uint8]map[uint64]bool)
		}
		taken := loot.FFATaken[lootSlot]
		if taken == nil {
			taken = make(map[uint64]bool)
			loot.FFATaken[lootSlot] = taken
		}
		taken[s.playerGUID] = true
		notify := protocol.NewBuffer(1)
		notify.WriteU8(lootSlot)
		_ = s.write(uint16(protocol.OpcodeSMSG_LOOT_REMOVED), notify.Bytes(), true)
	} else if isQuestItem {
		if it.FreeForAll {
			// Player::StoreLootItem free-for-all quest arm
			// (Player.cpp:25097-25104): the take marks only the taker's
			// per-viewer qitem copy (qitem->is_looted); the shared quest
			// row stays so the other viewers keep their copies, and the
			// row only leaves the window when everyone has taken it
			// (lootFullyLooted's per-viewer count). The removal goes to
			// the taker alone at the requested slot; a repeat take on an
			// already-taken copy is answered above.
			if loot.QuestFFATaken == nil {
				loot.QuestFFATaken = make(map[uint8]map[uint64]bool)
			}
			taken := loot.QuestFFATaken[questIndex]
			if taken == nil {
				taken = make(map[uint64]bool)
				loot.QuestFFATaken[questIndex] = taken
			}
			taken[s.playerGUID] = true
			notify := protocol.NewBuffer(1)
			notify.WriteU8(lootSlot)
			_ = s.write(uint16(protocol.OpcodeSMSG_LOOT_REMOVED), notify.Bytes(), true)
		} else {
			// The removal broadcast goes out before the delete because
			// each viewer gets the slot from their own quest list.
			loot.broadcastQuestRemoved(ctx, questIndex)
			delete(loot.QuestItems, questIndex)
		}
	} else {
		delete(loot.Items, lootSlot)
		loot.broadcastRemoved(lootSlot)
	}
	_ = s.sendInventoryItems(ctx)

	slotForPush := pushResultSlot(res)
	// Player::StoreLootItem (Player.cpp:25130): SendNewItem(newitem, count,
	// received=false, created=false, broadcast=true) — the push goes to
	// the whole group, recipient included.
	s.writeNewItemPushResult(s.groupID, buildLootItemPushResult(s.playerGUID, res.ClientBag, slotForPush, it.ItemEntry, it.Count, res.InventoryCount, it.RandomPropertyID))
	s.sendPlayerUpdate()
	// Loot::isLooted (Loot.h:236) via lootFullyLooted: a multi-drop row
	// keeps the loot open until every current viewer takes their copy.
	// LootHandler.cpp:99-100 (HandleAutostoreLootItem): when the last row
	// leaves an ITEM loot, C++ runs DoLootRelease on it — the release's
	// item arm destroys the emptied container / disenchanted item or the
	// 5 consumed prospect/mill stack — so item loot routes through
	// doLootRelease instead of just clearing the state. Creature and
	// gameobject loot get no take-time cleanup (Player::StoreLootItem has
	// no corpse/GO legs); the dynflag strip, skinnable transition and loot
	// clear run at DoLootRelease (window close).
	if lootFullyLooted(loot) && loot.LootItemGUID != 0 {
		s.doLootRelease(loot)
	}
	// Player::StoreLootItem (Player.cpp:25140) and the master-give arm
	// (LootHandler.cpp:485): the Eluna hook fires after the store, the
	// push result and the player update, as (event, player, item, count,
	// lootGuid) — the item is the receiving instance (the merged pile on a
	// stack fill, matching C++'s newitem) and count is the loot row's
	// count, not the pile's. The currency-token auto-store above routes
	// through this same function, exactly like C++'s FillNotNormalLootFor
	// storing through Player::StoreLootItem.
	s.fireLootItemHook(ctx, loot, res, it)
	s.debug("loot item stored", "account", s.accountName, "item", it.ItemEntry, "slot", res.Slot, "bag", res.ClientBag, "stacked", res.IsStack)
	return true
}

// autoStoreLootCurrencyTokens mirrors the auto-store leg of
// Loot::FillNotNormalLootFor (Loot.cpp:246-266): right after the loot is
// filled, unlooted free-for-all rows that are currency tokens
// (ItemTemplate::IsCurrencyToken = BagFamily & BAG_FAMILY_MASK_CURRENCY_TOKENS,
// ItemTemplate.h:684) and pass LootItem::AllowedForPlayer for a present
// looter are stored straight into that player's bags via the normal take
// path — the currency never renders in the loot window for them. The C++
// scan covers GetMaxSlotInLootFor (normal rows plus the player's
// quest-item list), so quest rows are scanned too.
// presentAtLooting is true for the opener; grouped members qualify through
// Player::IsAtGroupRewardDistance (Player.cpp:24160): same map and instance,
// then dungeon-always, else within MaxGroupXPDistance
// (CONFIG_GROUP_XP_DISTANCE, default 74) of the looter; a dead member's
// distance anchors on their corpse (groupRewardAnchorPos). Deltas: the tokens land through Go's normal inventory store (no
// currency-tab placement model), and members who never open the window get
// their tokens at their own open, not at fill time.
func (s *Server) autoStoreLootCurrencyTokens(ctx context.Context, loot *activeLootState, opener *session) {
	if s == nil || loot == nil || opener == nil || opener.player == nil {
		return
	}
	var present []*session
	present = append(present, opener)
	if opener.groupID != 0 {
		inDungeon := opener.isDungeonMap(opener.player.Map)
		for _, m := range s.getGroupSessions(opener.groupID) {
			if m == nil || m == opener || m.player == nil || m.player.Map != loot.MapID || m.player.InstanceID != loot.InstanceID {
				continue
			}
			// Loot::FillLoot (Loot.cpp:207-222): presentAtLooting is
			// player->IsAtGroupRewardDistance(lootOwner) with the member as
			// the caller — a dead member's distance anchors on their corpse.
			mx, my, mz := groupRewardAnchorPos(m)
			if !inDungeon && adjustedDistance3D(distance3D(opener.player.X, opener.player.Y, opener.player.Z, mx, my, mz), groupRewardAnchorReach(m), float64(opener.player.CombatReach)) > s.Config.MaxGroupXPDistance {
				continue
			}
			present = append(present, m)
		}
	}
	for slot, it := range loot.Items {
		if !it.FreeForAll || it.ItemEntry == 0 {
			continue
		}
		data, err := opener.loadItemQueryData(ctx, it.ItemEntry)
		if err != nil || data.BagFamily&itemBagFamilyCurrency == 0 {
			continue
		}
		for _, member := range present {
			if member == nil || member.player == nil {
				continue
			}
			if loot.FFATaken[slot] != nil && loot.FFATaken[slot][member.playerGUID] {
				continue
			}
			if !member.lootItemAllowedForPlayer(ctx, it, false) {
				continue
			}
			member.storeTakenLootRow(ctx, loot, slot, it, false, 0)
		}
	}
	// Loot::FillNotNormalLootFor scans GetMaxSlotInLootFor(player) — the
	// normal rows plus the player's quest-item list — so free-for-all
	// currency-token quest rows auto-store too, each member storing their
	// own per-viewer copy (Player::StoreLootItem, Player.cpp:25097-25104).
	for qidx, it := range loot.QuestItems {
		if !it.FreeForAll || it.ItemEntry == 0 {
			continue
		}
		data, err := opener.loadItemQueryData(ctx, it.ItemEntry)
		if err != nil || data.BagFamily&itemBagFamilyCurrency == 0 {
			continue
		}
		for _, member := range present {
			if member == nil || member.player == nil {
				continue
			}
			if loot.QuestFFATaken[qidx] != nil && loot.QuestFFATaken[qidx][member.playerGUID] {
				continue
			}
			if !member.lootItemAllowedForPlayer(ctx, it, false) {
				continue
			}
			// The taker-only removal needs the member's own display
			// slot (NormalSlotCount + position in their quest list),
			// not the raw quest index.
			questList := member.viewerQuestLootList(ctx, loot)
			displaySlot := loot.NormalSlotCount + qidx
			for pos, idx := range questList {
				if idx == qidx {
					displaySlot = loot.NormalSlotCount + uint8(pos)
					break
				}
			}
			member.storeTakenLootRow(ctx, loot, displaySlot, it, true, qidx)
		}
	}
}

// Player::SendNewItem (Player.cpp:14334): SuffixFactor and the item random
// property id ride on the new item. The store paths never model suffix
// factors on inventory items (no bridge), so that field stays 0; the random
// property id is the stored row's — the StoreNewItem arm applies
// item.randomPropertyId to the new item before SendNewItem runs.
func buildLootItemPushResult(playerGUID uint64, bag uint8, slot, entry, count, inventoryCount uint32, randomPropID int32) []byte {
	packet := protocol.NewBuffer(48)
	packet.WriteU64(playerGUID)
	packet.WriteU32(0)
	packet.WriteU32(0)
	packet.WriteU32(1)
	packet.WriteU8(bag)
	packet.WriteU32(slot)
	packet.WriteU32(entry)
	packet.WriteU32(0)
	packet.WriteI32(randomPropID)
	packet.WriteU32(count)
	packet.WriteU32(inventoryCount)
	return packet.Bytes()
}

func (s *session) handleLootRelease(payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	reader := protocol.NewReader(payload)
	// LootHandler.cpp:250: recvData >> guid — raw 8-byte read, not packed.
	targetGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	if s.activeLoot == nil || s.activeLoot.TargetGUID != targetGUID {
		return true
	}
	s.doLootRelease(s.activeLoot)
	return true
}

// openTradeSkillItemLoot mirrors the Player::SendLoot item arms reached from
// the trade-skill spell effects (Spell::EffectDisEnchant,
// Spell::EffectProspecting, Spell::EffectMilling — SpellEffects.cpp:4127,
// 5043, 5075 — via Player.cpp:8675-8710): like the container arm it opens
// with OWNER_PERMISSION and a personal fill, but it rolls no money and
// fills the effect's own template table (LootTemplates_Disenchant keyed by
// the template's DisenchantID; LootTemplates_Prospecting /
// LootTemplates_Milling keyed by the item entry). The C++ SendLoot item arm
// has no empty-fill bail, so the window renders even when the fill rolls
// nothing. The previously open loot is released first
// (Player.cpp:8526-8527) — unconditionally, including a same-target
// re-open (C++ has no exemption): the release legs run first, and only
// then does the item arm decide whether to re-fill.
func (s *session) openTradeSkillItemLoot(ctx context.Context, itemGUID uint64, lootType uint8, table string, lootID uint32) {
	if s == nil || s.player == nil || s.server == nil || itemGUID == 0 {
		return
	}
	if prev := s.activeLoot; prev != nil {
		s.doLootRelease(prev)
	}
	// Player::SendLoot item arm (Player.cpp:8675-8690): the window reuses
	// item->loot — the fill runs only when the item has no generated loot
	// yet (!item->m_lootGenerated && !LoadStoredLoot). Go's
	// generatedContainerLoot marker is the m_lootGenerated analog: a
	// same-target re-open (or a second cast) re-shows the existing window
	// instead of re-rolling the disenchant/prospect/mill loot. The
	// prospecting/milling release arm clears the marker
	// (LootHandler.cpp:328-339, clearContainerLootGenerated), and a
	// fully-looted release deletes the state row, so both fall through to
	// a fresh fill exactly like C++.
	if s.server.containerLootGenerated(itemGUID) {
		s.server.lootMu.Lock()
		existing := s.server.creatureLoot[lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: itemGUID}]
		s.server.lootMu.Unlock()
		if existing != nil {
			existing.addViewer(s)
			s.activeLoot = existing
			s.interruptCurrentCast()
			s.finishLootOpen(ctx, existing)
			return
		}
	}
	var lootSource *sql.DB
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		lootSource = s.server.WorldStore.DB
	} else if s.server.CharactersStore != nil {
		lootSource = s.server.CharactersStore.DB
	}
	if lootSource == nil {
		return
	}
	loot := &activeLootState{
		TargetGUID: itemGUID,
		MapID:      s.player.Map,
		InstanceID: s.player.InstanceID,
		LootType:   lootType,
		Items:      make(map[uint8]lootItem),
		// Loot::FillLoot personal arm (Loot.cpp:214-232): the item fills
		// pass personal=true, so quest rows belong to the filler alone.
		QuestPersonalGUID: s.playerGUID,
		LootItemGUID:      itemGUID,
	}
	s.server.fillLootTemplate(ctx, lootSource, table, int64(lootID), lootModeDefault, loot)
	// FillNotNormalLootFor (Loot.cpp:246-266) auto-stores currency-token
	// rows straight into the filler's bags.
	s.server.autoStoreLootCurrencyTokens(ctx, loot, s)
	// The disenchant/prospect/mill fills run through Player::SendLoot's
	// item arm too (Player.cpp:8675-8710), so the item's loot counts as
	// generated (Item::m_lootGenerated) — its stack cannot be split while
	// the window's loot exists.
	s.server.markContainerLootGenerated(itemGUID)
	s.server.lootMu.Lock()
	if s.server.creatureLoot == nil {
		s.server.creatureLoot = make(map[lootObjectKey]*activeLootState)
	}
	s.server.creatureLoot[loot.objectKey()] = loot
	s.server.lootMu.Unlock()
	s.activeLoot = loot
	_ = s.sendLootResponse(ctx, loot)
}

// releaseItemLoot mirrors the item arm of WorldSession::DoLootRelease
// (LootHandler.cpp:321-349): the target is a player item instance rather
// than a creature or gameobject, so the distance/alive gates of the other
// arms don't apply — "item can be looted only single player".
// Prospecting and milling destroy 5 from the target stack
// (LootHandler.cpp:328-339: count = min(GetCount(), 5), the >=5 already
// checked by the spell); every other item — containers and disenchanted
// gear — is destroyed when its loot is fully taken, or whenever it isn't
// an openable container (ITEM_FLAG_HAS_LOOT 0x4, ItemTemplate.h:154)
// (LootHandler.cpp:340-347).
func (s *session) releaseItemLoot(loot *activeLootState) {
	ctx := context.Background()
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || loot == nil || loot.LootItemGUID == 0 {
		return
	}
	cdb := s.server.CharactersStore.DB
	switch loot.LootType {
	case lootTypeProspecting, lootTypeMilling:
		// LootHandler.cpp:328-339: the release resets the item's generated
		// loot (Item::m_lootGenerated = false) after destroying 5 from the
		// stack, so the remainder can be prospected/milled again — and
		// split.
		s.server.clearContainerLootGenerated(loot.LootItemGUID)
		var count uint32
		if err := cdb.QueryRowContext(ctx, "SELECT `count` FROM item_instance WHERE guid = ?", loot.LootItemGUID).Scan(&count); err != nil {
			return
		}
		if count > 5 {
			count = 5
		}
		s.destroyItemInstanceCount(ctx, loot.LootItemGUID, count)
	default:
		var entry uint32
		if err := cdb.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", loot.LootItemGUID).Scan(&entry); err != nil {
			return
		}
		var flags int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ? LIMIT 1", entry).Scan(&flags)
		}
		if lootFullyLooted(loot) || flags&0x4 == 0 {
			s.destroyItemInstance(ctx, loot.LootItemGUID)
		}
	}
}

// destroyItemInstance mirrors Player::DestroyItem (Player.cpp): the whole
// item instance leaves the player's inventory. A destroyed container also
// drops its persisted loot (LootItemStorage::RemoveStoredLootForContainer,
// Loot/LootItemStorage.cpp:200; Player.cpp:12710, 13573).
func (s *session) destroyItemInstance(ctx context.Context, instanceGUID uint64) {
	s.destroyItemInstanceCount(ctx, instanceGUID, ^uint32(0))
}

// destroyItemInstanceCount mirrors Player::DestroyItemCount(Item*, ...)
// starting at the given item: up to count leave that one stack, a short
// stack is deleted outright and a taller one is decremented. The callers
// (the DoLootRelease item arm above) never spill to other stacks — the
// prospecting/milling cast-time >=5 check covers the stack under the
// window — so unlike destroyPlayerItemCount this stays on one instance.
func (s *session) destroyItemInstanceCount(ctx context.Context, instanceGUID uint64, count uint32) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || instanceGUID == 0 || count == 0 {
		return
	}
	cdb := s.server.CharactersStore.DB
	var cur uint32
	if err := cdb.QueryRowContext(ctx, "SELECT `count` FROM item_instance WHERE guid = ?", instanceGUID).Scan(&cur); err != nil || cur == 0 {
		return
	}
	if cur <= count {
		// Player::DestroyItemCount(Item*, ...) (Player.cpp:13007) funnels
		// whole-stack removals through DestroyItem, so OnItemRemove fires;
		// the partial arm below never reaches DestroyItem and fires nothing.
		// Player::DestroyItem (Player.cpp:12636-12660): SetNotRefundable,
		// ClearSoulboundTradeable and the wrapped-gift delete — the same
		// legs destroyItem (store_equip_item.go:647) performs.
		s.fireItemRemoveHook(ctx, instanceGUID)
		s.setItemNotRefundable(ctx, instanceGUID)
		s.clearSoulboundTradeable(ctx, instanceGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", instanceGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", instanceGUID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE item = ?", instanceGUID)
		// A fully-destroyed item drops its persisted container loot
		// (LootItemStorage::RemoveStoredLootForContainer).
		s.server.removeStoredContainerLoot(ctx, instanceGUID)
	} else {
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET `count` = `count` - ? WHERE guid = ?", count, instanceGUID)
	}
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
}

// doLootRelease runs the WorldSession::DoLootRelease (LootHandler.cpp:258)
// legs for an already-open loot: the unconditional release (loot-GUID
// clear, release response, UNIT_FLAG_LOOTING removal), the type-specific
// cleanup gate, and the round-robin looter broadcast on the
// not-fully-looted creature arm. Player::SendLoot (Player.cpp:8526-8527)
// runs this for the previously open loot before opening a new one.
// bonesLootReleaseAllowed mirrors the gate ahead of the fully-looted
// legs of WorldSession::DoLootRelease's corpse arm
// (LootHandler.cpp:311-315): the bones must still stand on the
// player's current map, within INTERACTION_DISTANCE (5.0).
func (s *session) bonesLootReleaseAllowed(loot *activeLootState) bool {
	if s == nil || s.server == nil || loot == nil || s.player == nil {
		return false
	}
	if loot.MapID != s.player.Map || loot.InstanceID != s.player.InstanceID {
		return false
	}
	bones, _, ok := s.server.bonesLootSnapshot(loot.MapID, loot.InstanceID, uint32(loot.TargetGUID&0xFFFFFFFF))
	if !ok {
		return false
	}
	return distance3D(s.player.X, s.player.Y, s.player.Z, bones.x, bones.y, bones.z) <= 5.0
}

func (s *session) doLootRelease(loot *activeLootState) {
	if s == nil || loot == nil {
		return
	}
	targetGUID := loot.TargetGUID
	// WorldSession::DoLootRelease (LootHandler.cpp:258-264): the loot-GUID
	// clear, the release response, and the UNIT_FLAG_LOOTING removal run
	// unconditionally — the map/instance/distance checks only gate the
	// fully-looted cleanup legs (dynflag clear, AllLootRemovedFromCorpse,
	// loot.clear). A release after a map change therefore still completes;
	// it never answers LOOT_ERROR_TOO_FAR.
	releasedRoundRobin := loot.RoundRobinPlayer == s.playerGUID
	cleanupAllowed := s.lootReleaseCleanupAllowed(loot)
	if uint16(targetGUID>>48) == 0xF101 {
		// DoLootRelease's corpse arm (LootHandler.cpp:311-315) gates
		// its cleanup legs on the bones still standing within
		// INTERACTION_DISTANCE of the player.
		cleanupAllowed = s.bonesLootReleaseAllowed(loot)
	}
	if uint16(targetGUID>>48) == 0xF110 {
		// DoLootRelease's GameObject arm (LootHandler.cpp:270-313) gates
		// its cleanup legs (door use, fishing-hole use-count, loot-state
		// transitions, loot.clear) on GO reachability; the unconditional
		// legs above still run on a blocked release.
		cleanupAllowed = s.releaseGameObjectLoot(loot, targetGUID)
	}
	// DoLootRelease (LootHandler.cpp:349-368): Group::SendLooter fires only
	// on the not-fully-looted arm — a fully-looted or blocked release
	// clears instead of announcing a looter. lootFullyLooted mirrors
	// Loot::isLooted (Loot.h:236) including the multi-drop rows.
	fullyLooted := lootFullyLooted(loot)
	s.releaseActiveLootCleanup(cleanupAllowed)
	// DoLootRelease corpse arm (LootHandler.cpp:316-322): a fully-looted
	// release clears the bones loot and strips CORPSE_DYNFLAG_LOOTABLE.
	if uint16(targetGUID>>48) == 0xF101 && fullyLooted && cleanupAllowed {
		s.server.clearBonesLoot(loot.MapID, loot.InstanceID, uint32(targetGUID&0xFFFFFFFF))
	}
	if releasedRoundRobin && cleanupAllowed && !fullyLooted && s.server != nil && s.groupID != 0 && uint16(loot.TargetGUID>>48) != 0xF110 {
		s.server.groupsMu.Lock()
		grp := s.server.groups[s.groupID]
		s.server.groupsMu.Unlock()
		if grp != nil {
			s.server.broadcastToGroup(s.groupID, uint16(protocol.OpcodeSMSG_LOOT_LIST), buildLootLooterPacket(loot, grp, 0))
		}
	}
	// WorldSession::DoLootRelease creature arm (LootHandler.cpp:372-373): the
	// not-fully-looted leg ends with creature->ForceValuesUpdateAtIndex
	// (UNIT_DYNAMIC_FLAGS) — "force dynflag update to update looter and
	// lootable info". The release legs above (loot-GUID clear, round-robin
	// reset, SendLooter broadcast) changed the per-viewer sparkle masking, so
	// C++ rebuilds the update block for every viewer (Unit.cpp:13921-13931
	// masks UNIT_DYNFLAG_LOOTABLE via isAllowedToLoot). Go had no analog: a
	// round-robin holder's release left the old holder's client showing the
	// sparkle and the new holder's client without it until an unrelated
	// update arrived. Rebroadcast the motion's current dynamic flags;
	// broadcastCreatureValuesUpdateInInstance applies the same per-viewer
	// mask, and the update still runs when the flags value itself did not
	// change because the mask did.
	if cleanupAllowed && !fullyLooted && s.server != nil && uint16(targetGUID>>48) != 0xF110 {
		if motion := s.server.findCreatureMotion(loot.MapID, loot.InstanceID, targetGUID); motion != nil {
			s.server.motionMu.Lock()
			flags := motion.DynamicFlags
			s.server.motionMu.Unlock()
			s.server.broadcastCreatureValuesUpdateInInstance(loot.MapID, loot.InstanceID, targetGUID, map[int]uint32{unitFieldDynamicFlags: flags})
			guid := uint32(targetGUID & 0x00FFFFFF)
			entry := uint32((targetGUID >> 24) & 0x00FFFFFF)
			if std := creatureWorldGUID(guid, entry); std != targetGUID {
				s.server.broadcastCreatureValuesUpdateInInstance(loot.MapID, loot.InstanceID, std, map[int]uint32{unitFieldDynamicFlags: flags})
			}
		}
	}
	// WorldSession::DoLootRelease item arm (LootHandler.cpp:321-349): it runs
	// instead of the creature/gameobject arms — "item can be looted only
	// single player". Prospecting/milling destroy 5 from the target stack;
	// containers and disenchanted gear are destroyed when fully looted (or
	// whenever they aren't openable).
	if loot.LootItemGUID != 0 {
		s.releaseItemLoot(loot)
	}
	release := protocol.NewBuffer(9)
	release.WriteU64(targetGUID)
	release.WriteU8(1)
	_ = s.write(uint16(protocol.OpcodeSMSG_LOOT_RELEASE_RESPONSE), release.Bytes(), true)
	s.debug("loot released", "account", s.accountName, "target", targetGUID)
}

// releaseGameObjectLoot mirrors the GameObject arm of WorldSession::DoLootRelease
// (LootHandler.cpp:270-313) and returns whether the fully-looted cleanup legs
// may run. The distance gate skips owned GOs (fishing bobbers) and fishing
// holes (LootHandler.cpp:274); every other type must be within
// GameObject::IsWithinDistInMap — IsAtInteractDistance with
// GetInteractionDistance (5.0 + object radius for chests/doors), approximated
// with the 8.0 convention of lootReleaseCleanupAllowed. Static GOs have no
// server-side dynamic state (their world presence is per-client), so a nil
// state allows the cleanup — the C++ !go gate has no Go registry to check.
// Door GOs are re-used instead of marked looted (UseDoorOrButton,
// LootHandler.cpp:281-285); fishing holes count one more use per fully-looted
// release and deactivate at max opens (despawned next tick) or return to ready
// (LootHandler.cpp:289-296); the bobber always despawns on release
// (LootHandler.cpp:287, type == FISHINGNODE enters the despawn branch even
// with loot remaining). A fully-looted consumable chest/goober despawns via
// despawnFullyLootedChestOrGoober (GameObject.cpp:806-870 GO_JUST_DEACTIVATED
// arm); non-consumable ones return to ready, which is Go's standing state.
// The loot row is still deleted by clearCreatureLoot.
func (s *session) releaseGameObjectLoot(loot *activeLootState, targetGUID uint64) bool {
	if s == nil || s.server == nil {
		return true
	}
	// WorldSession::DoLootRelease GameObject arm (LootHandler.cpp:270):
	// the GO lookup reads the player's CURRENT map
	// (GetMap()->GetGameObject), so a release after a far teleport finds
	// nothing and runs no cleanup leg. The old-map state lookup below
	// plus its 3D-only distance check could otherwise pass at coincident
	// coordinates on the new map and run door-use, fishing-hole count,
	// or despawn legs on a GO the player left behind. Same-map behavior
	// is unchanged: the gate only fires cross-map.
	if s.player != nil && (loot.MapID != s.player.Map || loot.InstanceID != s.player.InstanceID) {
		return false
	}
	goState := s.server.gameObjectState(loot.MapID, loot.InstanceID, targetGUID)
	if goState == nil {
		return true
	}
	if goState.OwnerGUID != s.playerGUID && goState.Type != GameObjectTypeFishingHole &&
		(s.player == nil || distance3D(s.player.X, s.player.Y, s.player.Z, goState.X, goState.Y, goState.Z) > 8.0) {
		return false
	}
	if goState.Type == GameObjectTypeDoor {
		s.server.useDoorOrButton(goState.Map, goState.InstanceID, goState.GUID, false, 0, s.playerGUID)
	}
	// DoLootRelease (LootHandler.cpp:287): a fishing bobber despawns on
	// release even with the catch still in the window — FISHINGNODE enters
	// the despawn/clear branch regardless of loot->isLooted(). The fishing
	// hole and every other GO wait for Loot::isLooted (Loot.h:236: gold == 0
	// and unlootedCount == 0, counting quest rows and one entry per viewer
	// per free-for-all row), which lootFullyLooted mirrors — the old inline
	// check missed quest-only remainders.
	if goState.Type == GameObjectTypeFishingNode {
		s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, goState.GUID)
		return true
	}
	if !lootFullyLooted(loot) {
		return true
	}
	switch goState.Type {
	case GameObjectTypeFishingHole:
		s.server.objectsMu.Lock()
		goState.FishingUses++
		uses, maxOpens := goState.FishingUses, goState.FishingMaxOpens
		s.server.objectsMu.Unlock()
		if maxOpens > 0 && uses >= maxOpens {
			s.server.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, goState.GUID)
		} else {
			s.server.setGameObjectStateInInstance(goState.Map, goState.InstanceID, goState.GUID, GameObjectStateReady)
		}
	case GameObjectTypeChest, GameObjectTypeGoober:
		s.despawnFullyLootedChestOrGoober(goState, targetGUID)
	}
	return true
}

// despawnFullyLootedChestOrGoober is the chest/goober leg of the
// GO_JUST_DEACTIVATED Update arm (GameObject.cpp:806-870) fed by DoLootRelease
// (LootHandler.cpp:287-297): a fully-looted consumable chest/goober despawns.
// Summoned (owner/spell) objects are deleted outright (GameObject.cpp:826-830);
// static ones play the despawn anim, hide, and respawn after their
// spawntimesecs (GameObject.cpp:832-859). A non-consumable chest with
// chestRestockTime goes GO_NOT_READY on its restock timer
// (GameObject.cpp:812-817); other non-consumables return to ready in
// C++ and Go's state already stays ready.
func (s *session) despawnFullyLootedChestOrGoober(goState *dynamicGameObjectState, targetGUID uint64) {
	srv := s.server
	if srv == nil || goState == nil {
		return
	}
	ctx := context.Background()
	tpl := s.loadGameObjectTemplateData(ctx, goState.Entry)
	consumable := tpl[3] != 0 // chest.consumable (GameObjectData.h:60)
	if goState.Type == GameObjectTypeGoober {
		consumable = tpl[5] != 0 // goober.consumable (GameObjectData.h:147)
	}
	if goState.OwnerGUID != 0 || goState.SpellID != 0 {
		srv.despawnDynamicGameObjectInInstance(goState.Map, goState.InstanceID, goState.GUID)
		return
	}
	if !consumable {
		// Fully-looted non-consumable chest with a restock time
		// (GameObject.cpp:812-817): restock timer starts and the
		// chest goes GO_NOT_READY until it passes (Update arm
		// :537-543 re-readies and clears the timer; Go schedules
		// the re-ready, having no GO update tick). ActivateToQuest
		// already refuses a GO_NOT_READY chest (gameobjects.go).
		if goState.Type == GameObjectTypeChest && tpl[2] > 0 {
			restock := int64(tpl[2]) // chest.chestRestockTime (data2)
			srv.setGameObjectLootState(goState.Map, goState.InstanceID, targetGUID, goLootStateNotReady, 0)
			srv.objectsMu.Lock()
			goState.RestockTime = time.Now().Unix() + restock
			srv.objectsMu.Unlock()
			time.AfterFunc(time.Duration(restock)*time.Second, func() {
				srv.objectsMu.Lock()
				if goState.LootStateSet && goState.LootState == goLootStateNotReady {
					goState.LootState = goLootStateReady
					goState.RestockTime = 0
				}
				srv.objectsMu.Unlock()
			})
		}
		return
	}
	srv.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, goState.GUID, true)
	srv.broadcastGameObjectDespawnInInstance(goState.Map, goState.InstanceID, goState.GUID)
	if srv.dismissTemporaryGameObject(goState) {
		return
	}
	lowGUID := uint32(targetGUID & 0x00FFFFFF)
	var respawnDelay int64
	if wdb := srv.WorldStore.DB; wdb != nil {
		_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(spawntimesecs, 0) FROM gameobject WHERE guid = ? AND id = ? LIMIT 1", lowGUID, goState.Entry).Scan(&respawnDelay)
	}
	// A script-set respawn delay (GameObject:SetRespawnTime,
	// GameObject.cpp:1330-1336) overrides the DB spawntimesecs: in C++
	// the fully-looted respawn reads m_respawnDelayTime, which
	// SetRespawnTime rewrote. An explicit 0 suppresses the timer, the
	// same <= 0 arm below.
	if goState.RespawnDelaySet {
		respawnDelay = int64(goState.RespawnDelaySec)
	}
	if respawnDelay <= 0 {
		return
	}
	// Map::ApplyDynamicModeRespawnScaling, gameobject leg
	// (GameObject.cpp:859, Map.cpp:3333-3361): the fully-looted respawn
	// reads m_respawnDelayTime, which the script override above already
	// replaced, and scales it by the zone player count when the spawn's
	// group carries SPAWNGROUP_FLAG_DYNAMIC_SPAWN_RATE — the
	// gameobject rate/minimum pair, not the creature pair.
	respawnDelay = int64(srv.dynamicModeRespawnDelay(ctx, spawnTypeGameObject, goState.Map, goState.InstanceID, lowGUID, goState.X, goState.Y, goState.Z, uint32(respawnDelay)))
	time.AfterFunc(time.Duration(respawnDelay)*time.Second, func() {
		srv.setGameObjectHiddenInInstance(goState.Map, goState.InstanceID, goState.GUID, false)
		// GameObject::Update (GameObject.cpp:821): a fully-looted
		// chest/goober re-readies (GO_READY) with UpdateObjectVisibility()
		// — the unhide above restores the row, the create broadcast below
		// is the visibility leg, so standing observers see it return
		// without waiting for their next stream refresh. Skipped when the
		// GO was deleted meanwhile (no live state to re-create).
		if srv.gameObjectState(goState.Map, goState.InstanceID, goState.GUID) == nil {
			return
		}
		if live := srv.gameObjectState(goState.Map, goState.InstanceID, goState.GUID); live != nil {
			snapshot := *live
			srv.broadcastGameObjectCreateForState(&snapshot)
		}
	})
}

// handleLootMasterGive processes CMSG_LOOT_MASTER_GIVE (0x2A3).
// Reference: WorldSession::HandleLootMasterGiveOpcode (LootHandler.cpp:392).
func (s *session) handleLootMasterGive(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 17 {
		return true
	}
	r := protocol.NewReader(payload)
	lootGUID, _ := r.ReadU64()
	slotID, _ := r.ReadU8()
	targetGUID, _ := r.ReadU64()

	if s.server == nil || s.groupID == 0 {
		_ = s.sendLootError(lootGUID, 0) // LOOT_ERROR_DIDNT_KILL
		return true
	}
	s.server.groupsMu.Lock()
	grp := s.server.groups[s.groupID]
	s.server.groupsMu.Unlock()
	if grp == nil || grp.LootMethod != 2 || grp.MasterLooter != s.playerGUID {
		_ = s.sendLootError(lootGUID, 0) // LOOT_ERROR_DIDNT_KILL
		return true
	}

	targetSess := s.server.findSessionByGUID(targetGUID)
	if targetSess == nil || targetSess.player == nil {
		_ = s.sendLootError(lootGUID, 10) // LOOT_ERROR_PLAYER_NOT_FOUND
		return true
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:417-421): the giver's own
	// loot GUID must match the packet's before eligibility is checked.
	if s.activeLoot == nil || s.activeLoot.TargetGUID != lootGUID || s.activeLoot.MapID != s.player.Map || s.activeLoot.InstanceID != s.player.InstanceID {
		_ = s.sendLootError(lootGUID, 0) // LOOT_ERROR_DIDNT_KILL
		return true
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:423-429):
	// !_player->IsInRaidWith(target) || !_player->IsInMap(target) — the
	// target must be in the same group and on the same map instance, with
	// NO distance gate (C++ allows a give to a same-map member at any
	// range; the old 100-yard check wrongly rejected that).
	if targetSess.groupID != s.groupID || targetSess.player.Map != s.player.Map || targetSess.player.InstanceID != s.player.InstanceID {
		_ = s.sendLootError(lootGUID, 14) // LOOT_ERROR_MASTER_OTHER
		return true
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:431-444): the loot
	// resolves from a creature/vehicle or gameobject on the player's map —
	// any other loot type (an open disenchant/prospect/mill window, a
	// player corpse) ends silently, with no error packet.
	if high := uint16(lootGUID >> 48); high != 0xF130 && high != 0xF150 && high != 0xF110 {
		return true
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:448-452): the slot range
	// covers items.size() + quest_items.size(); slots at/above items.size()
	// index into the master looter's quest list.
	it, ok := s.activeLoot.Items[slotID]
	questIndex := uint8(0)
	isQuestItem := false
	if !ok && slotID >= s.activeLoot.NormalSlotCount {
		questList := s.viewerQuestLootList(ctx, s.activeLoot)
		if pos := int(slotID - s.activeLoot.NormalSlotCount); pos < len(questList) {
			questIndex = questList[pos]
			if qit, found := s.activeLoot.QuestItems[questIndex]; found {
				it = qit
				isQuestItem = true
			}
		}
	}
	if !ok && !isQuestItem {
		return true
	}

	// HandleLootMasterGiveOpcode (LootHandler.cpp:454-458): the recipient is
	// gated by LootItem::AllowedForPlayer(target, isGivenByMasterLooter=true)
	// for EVERY item — normal items included, not just quest items (C++ runs
	// the check on LootItem& item before the error mapping, so a faction or
	// recipe gate on a normal item answers LOOT_ERROR_MASTER_OTHER and the
	// item stays). A failing check maps EQUIP_ERR_YOU_CAN_NEVER_USE_THAT_ITEM
	// to LOOT_ERROR_MASTER_OTHER (14).
	if !targetSess.lootItemAllowedForPlayer(ctx, it, true) {
		_ = s.sendLootError(lootGUID, 14)
		return true
	}

	// HandleLootMasterGiveOpcode (LootHandler.cpp:460-471): the
	// CanStoreNewItem probe runs before the store; CANT_CARRY_MORE_OF_THIS
	// maps to LOOT_ERROR_MASTER_UNIQUE_ITEM (13), INVENTORY_FULL to (12),
	// any other failure to (14); the loot stays put.
	if gate := targetSess.canStoreNewItem(ctx, targetGUID, it.ItemEntry, it.Count); gate != equipErrOk {
		code := uint8(14)
		if gate == equipErrCantCarryMoreOfThis {
			code = 13
		} else if gate == equipErrInvFull {
			code = 12
		}
		_ = s.sendLootError(lootGUID, code)
		return true
	}
	res, err := targetSess.storeOrStackItem(ctx, targetGUID, it.ItemEntry, it.Count)
	if err != nil {
		_ = s.sendLootError(lootGUID, 14)
		return true
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:475): the given item carries
	// the row's allowed looters into target->StoreNewItem, whose
	// Player.cpp:12147 arm binds the BoP-tradeable window.
	if res != nil && !res.IsStack && res.ItemGUID != 0 {
		targetSess.bindLootSoulboundTradeable(ctx, targetGUID, res.ItemGUID, it.ItemEntry, it.AllowedLooters)
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:476-479): the recipient —
	// not the master looter — earns the loot achievement criteria; the
	// RECEIVE_EPIC_ITEM leg comes from the target->StoreNewItem call
	// (Player.cpp:12144). Mirrors the autostore arm above, including the
	// quality>=4 gate Go uses for the epic pair.
	targetSess.updateAchievementCriteria(criteriaTypeLootItem, it.ItemEntry, it.Count)
	targetSess.updateAchievementCriteria(criteriaTypeLootType, uint32(s.activeLoot.LootType), it.Count)
	if it.Quality >= 4 {
		targetSess.updateAchievementCriteria(criteriaTypeLootEpicItem, it.ItemEntry, it.Count)
		targetSess.updateAchievementCriteria(criteriaTypeReceiveEpicItem, it.ItemEntry, it.Count)
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:485): the Eluna OnLootItem
	// hook fires here too — the second of exactly two C++ call sites
	// (the other is Player::StoreLootItem, Player.cpp:25140) — with the
	// RECIPIENT player, the given item and the loot GUID. The old code
	// fired it on the autostore arm only.
	targetSess.fireLootItemHook(ctx, s.activeLoot, res, it)
	// HandleLootMasterGiveOpcode (LootHandler.cpp:478): like
	// Player::StoreLootItem (Player.cpp:25096), the given item keeps the loot
	// row's randomPropertyId — StoreNewItem(dest, item.itemid, true,
	// item.randomPropertyId, looters). The autostore arm already does this;
	// master-give dropped it.
	if it.RandomPropertyID != 0 && res != nil && !res.IsStack && res.ItemGUID != 0 &&
		targetSess.server != nil && targetSess.server.CharactersStore != nil && targetSess.server.CharactersStore.DB != nil {
		_, _ = targetSess.server.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET randomPropertyId = ?, enchantments = ? WHERE guid = ?`, it.RandomPropertyID, targetSess.server.randomPropertyEnchantments(it.RandomPropertyID), res.ItemGUID)
	}
	// HandleLootMasterGiveOpcode (LootHandler.cpp:484-486): the given item is
	// marked looted (count zeroed in C++; the Go analog deletes the row) and
	// every viewer is notified with their own slot.
	if isQuestItem {
		s.activeLoot.broadcastQuestRemoved(ctx, questIndex)
		delete(s.activeLoot.QuestItems, questIndex)
	} else {
		delete(s.activeLoot.Items, slotID)
		s.activeLoot.broadcastRemoved(slotID)
	}
	_ = targetSess.sendInventoryItems(ctx)
	targetSess.sendPlayerUpdate()
	slotForPush := pushResultSlot(res)
	// HandleLootMasterGiveOpcode (LootHandler.cpp:479): SendNewItem(newitem,
	// count, received=false, created=false, broadcast=true) — the push
	// goes to the recipient's whole group, recipient included.
	targetSess.writeNewItemPushResult(targetSess.groupID, buildLootItemPushResult(targetGUID, res.ClientBag, slotForPush, it.ItemEntry, it.Count, res.InventoryCount, it.RandomPropertyID))

	// HandleLootMasterGiveOpcode (LootHandler.cpp:483-488): the give marks
	// the row looted and notifies, with no fully-looted cleanup — the
	// corpse/GO legs run at DoLootRelease (window close), so the corpse
	// keeps its lootable sparkle until the master looter closes the window.
	return true
}

func buildLootStartRollPacket(rollItemGUID uint64, mapID, slot, itemEntry, randomSuffix, randomPropID, itemCount, countdown uint32, rollVoteMask uint8) []byte {
	buf := protocol.NewBuffer(8 + 4 + 4 + 4 + 4 + 4 + 4 + 4 + 1)
	buf.WriteU64(rollItemGUID) // Group.cpp:946/975 — the roll item guid, not the looted object
	buf.WriteU32(mapID)
	buf.WriteU32(slot)
	buf.WriteU32(itemEntry)
	buf.WriteU32(randomSuffix)
	buf.WriteU32(randomPropID)
	buf.WriteU32(itemCount)
	buf.WriteU32(countdown)
	buf.WriteU8(rollVoteMask)
	return buf.Bytes()
}

func (s *Server) startGroupLootRoll(ctx context.Context, sourceGUID uint64, slot uint32, itemEntry uint32, itemCount uint32, mapID, instanceID uint32, groupID uint64, looter *session) {
	if groupID == 0 {
		return
	}
	members := s.getGroupSessions(groupID)
	if len(members) == 0 {
		return
	}
	// Player::IsAtGroupRewardDistance (Player.cpp:24160): same map instance,
	// then dungeon-always, else within MaxGroupXPDistance
	// (CONFIG_GROUP_XP_DISTANCE, default 74) of the looted object. Go
	// proxies the object position with the looter's — the looter opened the
	// window within ~5yd of the corpse, and sendLootMasterList uses the same
	// proxy for the MasterLoot list. The caller is the rolling member
	// (Group.cpp:1129/1215/1279/1353), so a dead member's distance anchors
	// on their corpse (groupRewardAnchorPos), not the ghost.
	inDungeon := looter.isDungeonMap(mapID)
	var eligible []*session
	for _, m := range members {
		if m.player == nil || m.player.Map != mapID || m.player.InstanceID != instanceID {
			continue
		}
		mx, my, mz := groupRewardAnchorPos(m)
		if !inDungeon && looter.player != nil && adjustedDistance3D(distance3D(mx, my, mz, looter.player.X, looter.player.Y, looter.player.Z), groupRewardAnchorReach(m), float64(looter.player.CombatReach)) > s.Config.MaxGroupXPDistance {
			continue
		}
		eligible = append(eligible, m)
	}
	if len(eligible) == 0 {
		return
	}

	objectKey := lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: sourceGUID}
	rollKey := lootRollKey{Object: objectKey, Slot: slot}
	s.lootMu.Lock()
	if s.groupRolls == nil {
		s.groupRolls = make(map[lootRollKey]*activeGroupRoll)
	}
	if existing := s.groupRolls[rollKey]; existing != nil {
		s.lootMu.Unlock()
		return
	}

	s.groupsMu.Lock()
	grp := s.groups[groupID]
	s.groupsMu.Unlock()

	var disenchantID uint32
	var requiredDisenchantSkill uint32
	var maxCount uint32
	var flagsExtra uint32
	var allowableClass uint32 = 0xFFFFFFFF
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT DisenchantID, RequiredDisenchantSkill, AllowableClass, MaxCount, FlagsExtra FROM item_template WHERE entry = ?", itemEntry).Scan(&disenchantID, &requiredDisenchantSkill, &allowableClass, &maxCount, &flagsExtra)
	}

	baseMask := rollFlagTypePass | rollFlagTypeNeed | rollFlagTypeGreed
	// Group::GroupLoot / NeedBeforeGreed (Group.cpp:1146/1296): the disenchant
	// option is offered only when a group member's enchanting skill covers
	// the item's RequiredDisenchantSkill (m_maxEnchantingLevel, maintained on
	// group join/leave in group.go).
	if disenchantID > 0 && grp != nil && grp.MaxEnchantingLevel >= uint16(requiredDisenchantSkill) {
		baseMask |= rollFlagTypeDisenchant
	}
	// Group::NeedBeforeGreed (Group.cpp:1299): ITEM_FLAG2_CAN_ONLY_ROLL_GREED
	// (ItemTemplate.h:196) clears the NEED bit from the roll vote mask.
	if grp != nil && grp.LootMethod == 4 && flagsExtra&0x100 != 0 {
		baseMask &^= rollFlagTypeNeed
	}

	// Group::Roll::itemGUID (Group.cpp:1265/1110): the generated roll item
	// GUID goes on every roll packet's first field, not the looted
	// object's GUID.
	rollItemGUID := uint64(s.generateItemGUID()) | (uint64(0x4000) << 48)
	// Group::GroupLoot/NeedBeforeGreed vote seeding (Group.cpp:1128-1139,
	// 1280-1290): PassOnGroupLoot records PASS without touching the pass
	// total; only a CanRollOnItem failure records PASS and increments
	// totalPass. The delete-without-start arm (Group.cpp:1165) fires only
	// when every eligible voter failed CanRollOnItem — a pure PassOnGroupLoot
	// all-pass registers the roll and lets the 60s timer resolve it, C++-exact.
	autoPass := make(map[uint64]bool, len(eligible))
	canRollFailTotal := 0
	for _, m := range eligible {
		canRollFail := !canRollOnItem(m, itemEntry, itemCount, maxCount)
		if canRollFail {
			canRollFailTotal++
		}
		autoPass[m.playerGUID] = canRollFail || (m.player != nil && m.player.PassOnGroupLoot)
	}

	if grp != nil && grp.LootMethod == 3 && len(eligible) > 0 && canRollFailTotal == len(eligible) {
		// Group::Roll::Roll (Group.cpp:45-48): the roll captures the row's
		// randomPropertyId/randomSuffix and ships them on every roll packet.
		var rollRandomSuffix, rollRandomPropID uint32
		if cLoot := s.creatureLoot[objectKey]; cLoot != nil {
			if li, ok := cLoot.Items[uint8(slot)]; ok {
				li.IsBlocked = true
				cLoot.Items[uint8(slot)] = li
				rollRandomSuffix = li.RandomSuffix
				rollRandomPropID = uint32(li.RandomPropertyID)
			}
		}
		s.lootMu.Unlock()
		for _, m := range eligible {
			buf := protocol.NewBuffer(35)
			buf.WriteU64(rollItemGUID) // Group.cpp:1162 — the roll item guid, not the looted object
			buf.WriteU32(slot)
			buf.WriteU64(m.playerGUID)
			buf.WriteU32(itemEntry)
			buf.WriteU32(rollRandomSuffix) // randomSuffix
			buf.WriteU32(rollRandomPropID) // randomPropId
			buf.WriteU8(128)
			buf.WriteU8(rollPass)
			buf.WriteU8(1) // autoPass
			_ = m.write(uint16(protocol.OpcodeSMSG_LOOT_ROLL), buf.Bytes(), true)
		}
		return
	}

	roll := &activeGroupRoll{
		SourceGUID:          sourceGUID,
		ItemGUID:            rollItemGUID,
		Slot:                slot,
		ItemEntry:           itemEntry,
		ItemCount:           itemCount,
		RollVoteMask:        baseMask,
		GroupID:             groupID,
		MapID:               mapID,
		InstanceID:          instanceID,
		EligiblePlayers:     make(map[uint64]struct{}, len(eligible)),
		StartedAt:           time.Now(),
		Duration:            60 * time.Second,
		TotalPlayersRolling: len(eligible),
		TotalPass:           canRollFailTotal, // Group.cpp:1133-1136: pre-incremented at vote-record time
		Votes:               make(map[uint64]uint8),
		Rolls:               make(map[uint64]uint8),
	}
	for _, m := range eligible {
		roll.EligiblePlayers[m.playerGUID] = struct{}{}
	}
	if cLoot := s.creatureLoot[objectKey]; cLoot != nil {
		if li, ok := cLoot.Items[uint8(slot)]; ok {
			li.IsBlocked = true
			cLoot.Items[uint8(slot)] = li
			// Group::Roll::Roll (Group.cpp:45-48): the roll captures the
			// row's randomPropertyId/randomSuffix; the win path stores with
			// the property (Group.cpp:1559).
			roll.RandomSuffix = li.RandomSuffix
			roll.RandomPropID = uint32(li.RandomPropertyID)
		}
	}
	s.groupRolls[rollKey] = roll
	s.lootMu.Unlock()

	isGroupLoot := grp != nil && grp.LootMethod == 3
	// Group::GroupLoot/NeedBeforeGreed vote seeding (Group.cpp:1128-1139,
	// 1280-1290): every auto-pass voter records a PASS vote in playerVote
	// unconditionally — the vote entry must exist even when no broadcast
	// goes out, because a leaving PASS voter decrements totalPass whether
	// or not their pass incremented it (Group.cpp:686-694): a GroupLoot
	// roll whose auto-pass voters are all PassOnGroupLoot would otherwise
	// resolve on vote while C++ waits out the 60s timer on the undercount.
	// The broadcasts stay gated: GroupLoot only when totalPass > 0 — at
	// least one CanRollOnItem failure (Group.cpp:1155-1165, autoPass=1) —
	// NeedBeforeGreed per-voter, always (Group.cpp:1299-1312, autoPass=0).
	// Auto-pass broadcasts go out BEFORE any start roll, carrying the roll
	// item guid. Pass voters never receive SMSG_LOOT_START_ROLL —
	// SendLootStartRoll only targets NOT_EMITED_YET votes (Group.cpp:963-971).
	// Votes are recorded here so the timer and the handleLootRoll duplicate
	// check agree.
	for _, m := range eligible {
		if !autoPass[m.playerGUID] {
			continue
		}
		roll.Votes[m.playerGUID] = rollPass
		if isGroupLoot && canRollFailTotal == 0 {
			continue
		}
		buf := protocol.NewBuffer(35)
		buf.WriteU64(rollItemGUID)
		buf.WriteU32(slot)
		buf.WriteU64(m.playerGUID)
		buf.WriteU32(itemEntry)
		buf.WriteU32(roll.RandomSuffix) // randomSuffix
		buf.WriteU32(roll.RandomPropID) // randomPropId
		buf.WriteU8(128)
		buf.WriteU8(rollPass)
		if isGroupLoot {
			buf.WriteU8(1) // autoPass
		} else {
			buf.WriteU8(0)
		}
		s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL), buf.Bytes())
	}

	// SMSG_LOOT_START_ROLL to each NOT_EMITED_YET voter only; the first
	// field is the roll item guid (Group.cpp:943-990).
	for _, m := range eligible {
		if autoPass[m.playerGUID] {
			continue
		}
		memberMask := baseMask
		if grp != nil && grp.LootMethod == 4 { // Need Before Greed
			if !canRollForItemInLFG(ctx, m, grp, itemEntry) {
				memberMask &= ^rollFlagTypeNeed // Ineligible to roll Need
			}
		}

		buf := buildLootStartRollPacket(rollItemGUID, mapID, slot, itemEntry, roll.RandomSuffix, roll.RandomPropID, itemCount, 60000, memberMask)
		_ = m.write(uint16(protocol.OpcodeSMSG_LOOT_START_ROLL), buf, true)
	}

	// Arm 60s countdown
	roll.Timer = time.AfterFunc(60*time.Second, func() {
		// The per-roll timer stands in for Group::EndRoll (Creature.cpp:793),
		// which passes the loot's map as allowedMap.
		s.resolveGroupLootRoll(rollKey, true)
	})
}

// questRollSlot resolves a roll slot into the quest_items index space:
// C++ registers quest-item rolls at itemSlot = items.size() + raw index
// (Group.cpp:1226/1366); Go captures items.size() as NormalSlotCount at
// fill time, so any roll slot at/above it is a quest slot.
func questRollSlot(cLoot *activeLootState, slot uint32) (lootItem, uint8, bool) {
	if cLoot == nil || slot < uint32(cLoot.NormalSlotCount) {
		return lootItem{}, 0, false
	}
	qidx := uint8(slot - uint32(cLoot.NormalSlotCount))
	qi, ok := cLoot.QuestItems[qidx]
	return qi, qidx, ok
}

// startGroupQuestLootRoll mirrors the follow_loot_rules quest-item loops in
// Group::GroupLoot (Group.cpp:1192-1252) and Group::NeedBeforeGreed
// (Group.cpp:1337-1380): quest items roll under group methods regardless of
// threshold, in items.size()+index slot order. Deltas vs startGroupLootRoll:
// the vote default is plain NOT_EMITED_YET (no PassOnGroupLoot default,
// Group.cpp:1211/1353), the vote mask is the constructor default
// ROLL_ALL_TYPE_NO_DISENCHANT (no disenchant arm, no CAN_ONLY_ROLL_GREED
// clear — the quest loops never touch the mask), and a missing item template
// skips the roll under GroupLoot (Group.cpp:1196-1203) but not under NBG
// (no null check in the NBG quest loop).
func (s *Server) startGroupQuestLootRoll(ctx context.Context, sourceGUID uint64, qslot uint32, qidx uint8, itemEntry, itemCount, mapID, instanceID uint32, groupID uint64, looter *session) {
	if groupID == 0 {
		return
	}
	members := s.getGroupSessions(groupID)
	if len(members) == 0 {
		return
	}
	// Same IsAtGroupRewardDistance proxy as startGroupLootRoll; the caller is
	// the rolling member, so a dead member's distance anchors on their
	// corpse (groupRewardAnchorPos), not the ghost.
	inDungeon := looter.isDungeonMap(mapID)
	var eligible []*session
	for _, m := range members {
		if m.player == nil || m.player.Map != mapID || m.player.InstanceID != instanceID {
			continue
		}
		mx, my, mz := groupRewardAnchorPos(m)
		if !inDungeon && looter.player != nil && adjustedDistance3D(distance3D(mx, my, mz, looter.player.X, looter.player.Y, looter.player.Z), groupRewardAnchorReach(m), float64(looter.player.CombatReach)) > s.Config.MaxGroupXPDistance {
			continue
		}
		eligible = append(eligible, m)
	}
	if len(eligible) == 0 {
		return
	}

	objectKey := lootObjectKey{MapID: mapID, InstanceID: instanceID, GUID: sourceGUID}
	rollKey := lootRollKey{Object: objectKey, Slot: qslot}

	s.groupsMu.Lock()
	grp := s.groups[groupID]
	s.groupsMu.Unlock()

	var allowableClass uint32 = 0xFFFFFFFF
	var maxCount uint32
	var templateFound bool
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		if err := s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT AllowableClass, MaxCount FROM item_template WHERE entry = ?", itemEntry).Scan(&allowableClass, &maxCount); err == nil {
			templateFound = true
		}
	}
	// Group::GroupLoot quest loop (Group.cpp:1196-1203): missing item
	// prototype skips the roll. The NBG quest loop has no such check.
	if grp != nil && grp.LootMethod == 3 && !templateFound {
		return
	}

	// ROLL_ALL_TYPE_NO_DISENCHANT: pass|need|greed. The quest loops never
	// set the disenchant bit (Roll ctor default, Group.cpp:48) and never
	// clear need for CAN_ONLY_ROLL_GREED (no arm at 1192-1252/1337-1380).
	baseMask := rollFlagTypePass | rollFlagTypeNeed | rollFlagTypeGreed

	isGroupLoot := grp != nil && grp.LootMethod == 3

	// Quest-loop vote seeding (Group.cpp:1214-1223, 1352-1361): quest votes
	// default NOT_EMITED_YET — no PassOnGroupLoot default — and only a
	// CanRollOnItem failure records PASS and increments totalPass.
	questAutoPass := make(map[uint64]bool, len(eligible))
	questPassTotal := 0
	for _, m := range eligible {
		if !canRollOnItem(m, itemEntry, itemCount, maxCount) {
			questAutoPass[m.playerGUID] = true
			questPassTotal++
		}
	}

	rollItemGUID := uint64(s.generateItemGUID()) | (uint64(0x4000) << 48) // ObjectGuid::Create<HighGuid::Item> (Group.cpp:1342)
	roll := &activeGroupRoll{
		SourceGUID:          sourceGUID,
		ItemGUID:            rollItemGUID,
		Slot:                qslot,
		ItemEntry:           itemEntry,
		ItemCount:           itemCount,
		RollVoteMask:        baseMask,
		GroupID:             groupID,
		MapID:               mapID,
		InstanceID:          instanceID,
		EligiblePlayers:     make(map[uint64]struct{}, len(eligible)),
		StartedAt:           time.Now(),
		Duration:            60 * time.Second,
		TotalPlayersRolling: len(eligible),
		TotalPass:           questPassTotal,
		Votes:               make(map[uint64]uint8),
		Rolls:               make(map[uint64]uint8),
	}
	for _, m := range eligible {
		roll.EligiblePlayers[m.playerGUID] = struct{}{}
	}
	s.lootMu.Lock()
	if s.groupRolls == nil {
		s.groupRolls = make(map[lootRollKey]*activeGroupRoll)
	}
	if existing := s.groupRolls[rollKey]; existing != nil {
		s.lootMu.Unlock()
		return
	}
	// Group.cpp:1226/1366: the quest item is blocked while the roll runs.
	if cLoot := s.creatureLoot[objectKey]; cLoot != nil {
		if qi, ok := cLoot.QuestItems[qidx]; ok {
			qi.IsBlocked = true
			cLoot.QuestItems[qidx] = qi
			// Group::Roll::Roll (Group.cpp:45-48): quest-slot rolls capture
			// the row's randoms too; the win path stores with the property
			// (Group.cpp:1632).
			roll.RandomSuffix = qi.RandomSuffix
			roll.RandomPropID = uint32(qi.RandomPropertyID)
		}
	}
	s.groupRolls[rollKey] = roll
	s.lootMu.Unlock()

	// GroupLoot quest loop: CanRollOnItem failures are recorded silently —
	// no pass broadcast, and SendLootStartRoll only targets NOT_EMITED_YET
	// (Group.cpp:1226-1238, 963-971). NBG quest loop: the pass broadcasts
	// (roll item guid, autoPass=0) go out before any start roll
	// (Group.cpp:1372-1382).
	if isGroupLoot {
		for _, m := range eligible {
			if questAutoPass[m.playerGUID] {
				roll.Votes[m.playerGUID] = rollPass
			}
		}
	} else {
		for _, m := range eligible {
			if !questAutoPass[m.playerGUID] {
				continue
			}
			roll.Votes[m.playerGUID] = rollPass
			buf := protocol.NewBuffer(35)
			buf.WriteU64(rollItemGUID)
			buf.WriteU32(qslot)
			buf.WriteU64(m.playerGUID)
			buf.WriteU32(itemEntry)
			buf.WriteU32(roll.RandomSuffix) // randomSuffix
			buf.WriteU32(roll.RandomPropID) // randomPropId
			buf.WriteU8(128)
			buf.WriteU8(rollPass)
			buf.WriteU8(0) // autoPass
			s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL), buf.Bytes())
		}
	}

	// Personalized SMSG_LOOT_START_ROLL per member; NBG keeps the
	// CanRollForItemInLFG personalization (Group.cpp:1360). Pass voters get
	// no start roll (Group.cpp:963-971).
	for _, m := range eligible {
		if questAutoPass[m.playerGUID] {
			continue
		}
		memberMask := baseMask
		if grp != nil && grp.LootMethod == 4 { // Need Before Greed
			if !canRollForItemInLFG(ctx, m, grp, itemEntry) {
				memberMask &= ^rollFlagTypeNeed // Ineligible to roll Need
			}
		}

		buf := buildLootStartRollPacket(rollItemGUID, mapID, qslot, itemEntry, roll.RandomSuffix, roll.RandomPropID, itemCount, 60000, memberMask)
		_ = m.write(uint16(protocol.OpcodeSMSG_LOOT_START_ROLL), buf, true)
	}

	// Arm 60s countdown (same m_groupLootTimer/lootingGroupLowGUID stand-in).
	roll.Timer = time.AfterFunc(60*time.Second, func() {
		s.resolveGroupLootRoll(rollKey, true)
	})
}

// canRollForItemInLFG mirrors Player::CanRollForItemInLFG (Player.cpp:11989-12061):
// in LFG groups the NEED option is masked off for members who can't use the
// item (class/race, required spell/skill, weapon proficiency, armor
// progression). Non-LFG groups get no restriction, and neither do LFG groups
// whose dungeon is not the looted object's map (the inLfgDungeonMap gate).
// A missing item_template denies Need (C++ EQUIP_ERR_ITEM_NOT_FOUND, and
// Group.cpp:1314/1383 masks Need off on any non-OK result). The dungeon-map
// gate reads lfgInDungeonMap, which compares the player's map and difficulty
// setting — the roll path's looted object sits on the player's map, so the
// common case matches C++'s object-map comparison.
func canRollForItemInLFG(ctx context.Context, m *session, grp *groupState, itemEntry uint32) bool {
	if grp == nil || !grp.IsLFG {
		return true
	}
	if m == nil || m.player == nil {
		return false
	}
	if !m.lfgInDungeonMap(grp) {
		return true
	}
	data, err := m.loadItemQueryData(ctx, itemEntry)
	if err != nil {
		return false
	}
	classMask, raceMask := uint32(0), uint32(0)
	if m.player.Class > 0 {
		classMask = uint32(1) << uint(m.player.Class-1)
	}
	if m.player.Race > 0 {
		raceMask = uint32(1) << uint(m.player.Race-1)
	}
	if data.AllowableClass&classMask == 0 || data.AllowableRace&raceMask == 0 {
		return false
	}
	if data.RequiredSpell != 0 && !playerHasSpell(m.player, data.RequiredSpell) {
		return false
	}
	if data.RequiredSkill != 0 {
		value := uint32(0)
		for _, skill := range m.player.Skills {
			if uint32(skill.Skill) == data.RequiredSkill {
				value = uint32(skill.Value)
				break
			}
		}
		if value == 0 || value < data.RequiredSkillRank {
			return false
		}
	}
	if data.Class == itemClassWeapon {
		weaponSkills := [...]uint32{44, 172, 45, 46, 54, 160, 229, 43, 55, 0, 136, 0, 0, 473, 0, 173, 176, 253, 226, 228, 356}
		var skillID uint32
		if int(data.SubClass) < len(weaponSkills) {
			skillID = weaponSkills[data.SubClass]
		}
		skillValue := uint32(0)
		for _, skill := range m.player.Skills {
			if uint32(skill.Skill) == skillID {
				skillValue = uint32(skill.Value)
				break
			}
		}
		if skillValue == 0 {
			return false
		}
	}
	if data.Class == itemClassArmor && data.SubClass > 0 && data.SubClass < 5 && data.InventoryType != 16 {
		class := m.player.Class
		switch {
		case class == 1 || class == 2 || class == 6: // CLASS_WARRIOR, CLASS_PALADIN, CLASS_DEATH_KNIGHT
			if m.player.Level < 40 {
				if data.SubClass != 3 {
					return false
				}
			} else if data.SubClass != 4 {
				return false
			}
		case class == 3 || class == 7: // CLASS_HUNTER, CLASS_SHAMAN
			if m.player.Level < 40 {
				if data.SubClass != 2 {
					return false
				}
			} else if data.SubClass != 3 {
				return false
			}
		case class == 4 || class == 11: // CLASS_ROGUE, CLASS_DRUID
			if data.SubClass != 2 {
				return false
			}
		case class == 8 || class == 5 || class == 9: // CLASS_MAGE, CLASS_PRIEST, CLASS_WARLOCK
			if data.SubClass != 1 {
				return false
			}
		}
	}
	return true
}

// canRollOnItem mirrors the file-static CanRollOnItem (Group.cpp:1081-1095):
// players can't roll on a unique item once they already hold the max, and
// LootItem::AllowedForPlayer applies (Go's template-lookup-failure
// keeps-visible delta applies here too, per lootItemAllowedForPlayer). The
// owned-count model is the same character_inventory/item_instance join Go
// already uses for unique checks elsewhere.
func canRollOnItem(m *session, itemEntry, itemCount, maxCount uint32) bool {
	if m == nil || m.player == nil {
		return false
	}
	if maxCount > 0 && m.server != nil && m.server.CharactersStore != nil && m.server.CharactersStore.DB != nil {
		var owned uint32
		_ = m.server.CharactersStore.DB.QueryRowContext(context.Background(), `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ii.itemEntry = ?`, m.playerGUID, itemEntry).Scan(&owned)
		if owned >= maxCount {
			return false
		}
	}
	return m.lootItemAllowedForPlayer(context.Background(), lootItem{ItemEntry: itemEntry, Count: itemCount}, false)
}

// sendGroupRollToEligible mirrors the recipient filter shared by
// Group::SendLootRoll, Group::SendLootRollWon and Group::SendLootAllPassed
// (Group.cpp:1015, 1035, 1055): each packet goes to connected voters whose
// vote is not NOT_VALID — i.e. the eligible members who entered the roll —
// never to group members who were never eligible for it.
func (s *Server) sendGroupRollToEligible(roll *activeGroupRoll, opcode uint16, payload []byte) {
	for guid := range roll.EligiblePlayers {
		if sess := s.findSessionByGUID(guid); sess != nil {
			_ = sess.write(opcode, payload, true)
		}
	}
}

// resolveGroupLootRoll mirrors Group::CountTheRoll (Group.cpp:1510-1690).
// enforceMap mirrors the allowedMap parameter: the vote-completion path
// (Group::CountRollVote, Group.cpp:1493) passes nullptr, while the
// corpse-timer path (Group::EndRoll via Creature/GameObject Update,
// Creature.cpp:793, GameObject.cpp:721) passes the loot's map, excluding
// voters who left it.
func (s *Server) resolveGroupLootRoll(rollKey lootRollKey, enforceMap bool) {
	s.lootMu.Lock()
	roll := s.groupRolls[rollKey]
	if roll == nil {
		s.lootMu.Unlock()
		return
	}
	delete(s.groupRolls, rollKey)
	if roll.Timer != nil {
		roll.Timer.Stop()
	}
	// Group.cpp:1513-1519 (Roll::isValid): a roll whose loot object was
	// destroyed is erased silently — no won/all-passed broadcast, no unblock.
	if s.creatureLoot[rollLootObjectKey(roll)] == nil {
		s.lootMu.Unlock()
		return
	}
	s.lootMu.Unlock()

	// Group.cpp:1527-1531, 1589-1593: voters whose player object is gone
	// (and, on the EndRoll path, who left the loot's map) are skipped from
	// the tier — they roll no number and cannot win, so an emptied tier
	// falls through to greed, then to all-passed.
	present := func(guid uint64) bool {
		sess := s.findSessionByGUID(guid)
		if sess == nil || sess.player == nil {
			return false
		}
		if enforceMap && (sess.player.Map != roll.MapID || sess.player.InstanceID != roll.InstanceID) {
			return false
		}
		return true
	}

	// Roll::PlayerVote is std::map<ObjectGuid, RollVote> (Group.h:141), so
	// C++ iterates GUID-ascending and the strict maxresul < randomN keeps
	// the lowest GUID on ties; Go map order is random, so sort first.
	var needVoters, greedVoters []uint64
	for guid, vote := range roll.Votes {
		if !present(guid) {
			continue
		}
		switch vote {
		case rollNeed:
			needVoters = append(needVoters, guid)
		case rollGreed, rollDisenchant:
			greedVoters = append(greedVoters, guid)
		}
	}
	sort.Slice(needVoters, func(i, j int) bool { return needVoters[i] < needVoters[j] })
	sort.Slice(greedVoters, func(i, j int) bool { return greedVoters[i] < greedVoters[j] })

	var winnerGUID uint64
	var maxRoll uint8
	var winningType uint8

	// Note the if/if, not if/else-if (Group.cpp:1577): a need tier emptied
	// by the presence skip above falls into the greed tier.
	if len(needVoters) > 0 {
		for _, guid := range needVoters {
			rNum := uint8(rand.Intn(100) + 1)
			roll.Rolls[guid] = rNum
			rBuf := protocol.NewBuffer(35)
			rBuf.WriteU64(0) // Group.cpp:1542 — ObjectGuid::Empty, not the item guid
			rBuf.WriteU32(roll.Slot)
			rBuf.WriteU64(guid)
			rBuf.WriteU32(roll.ItemEntry)
			rBuf.WriteU32(roll.RandomSuffix)
			rBuf.WriteU32(roll.RandomPropID)
			rBuf.WriteU8(rNum)
			rBuf.WriteU8(rollNeed)
			rBuf.WriteU8(0)
			s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL), rBuf.Bytes())
			if rNum > maxRoll {
				maxRoll = rNum
				winnerGUID = guid
				winningType = rollNeed
			}
		}
	}
	if winnerGUID == 0 && len(greedVoters) > 0 {
		for _, guid := range greedVoters {
			vote := roll.Votes[guid]
			rNum := uint8(rand.Intn(100) + 1)
			roll.Rolls[guid] = rNum
			rBuf := protocol.NewBuffer(35)
			rBuf.WriteU64(0) // Group.cpp:1605 — ObjectGuid::Empty, not the item guid
			rBuf.WriteU32(roll.Slot)
			rBuf.WriteU64(guid)
			rBuf.WriteU32(roll.ItemEntry)
			rBuf.WriteU32(roll.RandomSuffix)
			rBuf.WriteU32(roll.RandomPropID)
			rBuf.WriteU8(rNum)
			rBuf.WriteU8(vote)
			rBuf.WriteU8(0)
			s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL), rBuf.Bytes())
			if rNum > maxRoll {
				maxRoll = rNum
				winnerGUID = guid
				winningType = vote
			}
		}
	}

	if winnerGUID != 0 {
		wonBuf := protocol.NewBuffer(34)
		wonBuf.WriteU64(0) // Group.cpp:1552,1616 — ObjectGuid::Empty, not the item guid
		wonBuf.WriteU32(roll.Slot)
		wonBuf.WriteU32(roll.ItemEntry)
		wonBuf.WriteU32(roll.RandomSuffix)
		wonBuf.WriteU32(roll.RandomPropID)
		wonBuf.WriteU64(winnerGUID)
		wonBuf.WriteU8(maxRoll)
		wonBuf.WriteU8(winningType)
		s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL_WON), wonBuf.Bytes())

		// Reference Group.cpp:1557/1621: the roll winner is credited once
		// (ROLL_NEED_ON_LOOT / ROLL_GREED_ON_LOOT, item entry as the key).
		// The C++ arm accumulates a fixed 1 after an item-level data
		// check (AchievementMgr.cpp:977-990) — the roll value is only the
		// data-check input, never the counter, so setting the counter to
		// maxRoll would complete any such criterion on one high roll.
		if winnerSess := s.findSessionByGUID(winnerGUID); winnerSess != nil {
			if winningType == rollNeed {
				winnerSess.updateAchievementCriteria(criteriaTypeRollNeed, roll.ItemEntry, 1)
			} else {
				winnerSess.updateAchievementCriteria(criteriaTypeRollGreed, roll.ItemEntry, 1)
			}
		}
		s.deliverGroupLootItem(roll, winnerGUID, winningType)
	} else {
		passBuf := protocol.NewBuffer(24)
		passBuf.WriteU64(roll.ItemGUID) // Group.cpp:1043 — the roll item guid, not the looted object
		passBuf.WriteU32(roll.Slot)
		passBuf.WriteU32(roll.ItemEntry)
		passBuf.WriteU32(roll.RandomPropID)
		passBuf.WriteU32(roll.RandomSuffix)
		s.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ALL_PASSED), passBuf.Bytes())

		// Group.cpp:1683-1688: remove is_blocked so the item is lootable
		// by all players.
		s.lootMu.Lock()
		if cLoot := s.creatureLoot[rollLootObjectKey(roll)]; cLoot != nil {
			if qi, qidx, ok := questRollSlot(cLoot, roll.Slot); ok {
				qi.IsBlocked = false
				cLoot.QuestItems[qidx] = qi
			} else if li, ok := cLoot.Items[uint8(roll.Slot)]; ok {
				li.IsBlocked = false
				cLoot.Items[uint8(roll.Slot)] = li
			}
		}
		s.lootMu.Unlock()
	}
}

func (s *Server) deliverGroupLootItem(roll *activeGroupRoll, winnerGUID uint64, winningType uint8) {
	winnerSess := s.findSessionByGUID(winnerGUID)
	if winnerSess == nil || winnerSess.player == nil || winnerSess.player.Map != roll.MapID || winnerSess.player.InstanceID != roll.InstanceID || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		s.lootMu.Lock()
		if cLoot := s.creatureLoot[rollLootObjectKey(roll)]; cLoot != nil {
			// Group.cpp:1567-1570: full bags unblock the item and record the
			// winner for a later take. Quest-slot rolls live in QuestItems.
			if qi, qidx, ok := questRollSlot(cLoot, roll.Slot); ok {
				qi.IsBlocked = false
				qi.RollWinner = winnerGUID
				cLoot.QuestItems[qidx] = qi
			} else if li, ok := cLoot.Items[uint8(roll.Slot)]; ok {
				li.IsBlocked = false
				li.RollWinner = winnerGUID
				cLoot.Items[uint8(roll.Slot)] = li
			}
		}
		s.lootMu.Unlock()
		return
	}
	ctx := context.Background()

	// Group::CountTheRoll disenchant arm (Group.cpp:1648-1680) gets its own
	// path: AutoStoreLoot converts the win over the whole
	// disenchant_loot_template, not a single top-chance row.
	if winningType == rollDisenchant {
		s.deliverDisenchantMats(ctx, roll, winnerGUID, winnerSess)
		return
	}

	deliveredItem := roll.ItemEntry
	deliveredCount := roll.ItemCount

	res, err := winnerSess.storeOrStackItem(ctx, winnerGUID, deliveredItem, deliveredCount)
	if err != nil {
		// Group.cpp:1567/1632: the probe's specific equip error goes to the
		// winner — not a blanket inventory-full. The item guid stays 0:
		// C++ passes nullptr items (zero guids on the wire for storage
		// errors; the itemid param only feeds CANT_EQUIP_* arms,
		// Player.cpp:13592).
		gate := winnerSess.canStoreNewItem(ctx, winnerGUID, deliveredItem, deliveredCount)
		if gate == equipErrOk {
			gate = equipErrInvFull
		}
		winnerSess.sendEquipError(gate, 0)
		s.lootMu.Lock()
		if cLoot := s.creatureLoot[rollLootObjectKey(roll)]; cLoot != nil {
			if qi, qidx, ok := questRollSlot(cLoot, roll.Slot); ok {
				qi.IsBlocked = false
				qi.RollWinner = winnerGUID
				cLoot.QuestItems[qidx] = qi
			} else if li, ok := cLoot.Items[uint8(roll.Slot)]; ok {
				li.IsBlocked = false
				li.RollWinner = winnerGUID
				cLoot.Items[uint8(roll.Slot)] = li
			}
		}
		s.lootMu.Unlock()
		return
	}
	_ = winnerSess.sendInventoryItems(ctx)
	winnerSess.sendPlayerUpdate()
	// Group.cpp:1559/1632: StoreNewItem's randomPropertyId arm — the
	// delivered win carries the roll's captured random property, exactly
	// like the normal-take path (storeTakenLootRow). Quest-slot wins carry
	// it too (Group.cpp:1632); disenchant wins never reach here.
	if roll.RandomPropID != 0 && res != nil && !res.IsStack && res.ItemGUID != 0 {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET randomPropertyId = ?, enchantments = ? WHERE guid = ?`, int32(roll.RandomPropID), s.randomPropertyEnchantments(int32(roll.RandomPropID)), res.ItemGUID)
	}
	// Group.cpp:1567/1634: the winner's item carries the row's allowed looters
	// into StoreNewItem, whose Player.cpp:12147 arm binds the BoP-tradeable
	// window. Quest-slot wins carry no allowed looters (C++ never populates
	// them for quest_items), so the bind only fires for normal rows.
	var rollAllowed []uint64
	s.lootMu.Lock()
	if cLoot := s.creatureLoot[rollLootObjectKey(roll)]; cLoot != nil {
		if li, ok := cLoot.Items[uint8(roll.Slot)]; ok {
			rollAllowed = li.AllowedLooters
		}
	}
	s.lootMu.Unlock()
	if res != nil && !res.IsStack && res.ItemGUID != 0 {
		winnerSess.bindLootSoulboundTradeable(ctx, winnerGUID, res.ItemGUID, deliveredItem, rollAllowed)
	}
	// Group::CountTheRoll (Group.cpp:1555-1567/1632-1634) delivers a need /
	// greed win with StoreNewItem only — no SendNewItem, so no
	// SMSG_ITEM_PUSH_RESULT goes out. Go previously pushed one here.

	s.lootMu.Lock()
	cLoot := s.creatureLoot[rollLootObjectKey(roll)]
	if cLoot != nil {
		// Group.cpp:1561-1566: the delivered item is marked looted and
		// removed from its slot — quest-slot wins leave QuestItems.
		if _, qidx, ok := questRollSlot(cLoot, roll.Slot); ok {
			delete(cLoot.QuestItems, qidx)
		} else {
			delete(cLoot.Items, uint8(roll.Slot))
		}
	}
	s.lootMu.Unlock()

	if cLoot != nil {
		cLoot.broadcastRemoved(uint8(roll.Slot))
	} else {
		remBuf := protocol.NewBuffer(1)
		remBuf.WriteU8(uint8(roll.Slot))
		s.broadcastToGroup(roll.GroupID, uint16(protocol.OpcodeSMSG_LOOT_REMOVED), remBuf.Bytes())
	}
}

// deliverDisenchantMats bridges the Group::CountTheRoll disenchant arm
// (Group.cpp:1648-1680): the win is converted via Player::AutoStoreLoot over
// the whole disenchant_loot_template — every chance-rolled material is
// stored, a per-material equip error skips just that material
// (Player.cpp:25030-25057), and the disenchant cast credits the winner with
// ACHIEVEMENT_CRITERIA_TYPE_CAST_SPELL 13262 (Group.cpp:1654). The arm first
// probes CanStoreNewItem for the ORIGINAL rolled item (Group.cpp:1657): when
// it doesn't fit, every rolled mat is mailed (SendItemRetrievalMail,
// Player.cpp:26689) with the probe's equip error instead of riding the
// store loop.
func (s *Server) deliverDisenchantMats(ctx context.Context, roll *activeGroupRoll, winnerGUID uint64, winnerSess *session) {
	// Group.cpp:1654 — the disenchant cast credits the connected winner.
	winnerSess.updateAchievementCriteria(criteriaTypeCastSpell, 13262, 0)

	type deMat struct {
		item  uint32
		count uint32
	}
	var mats []deMat
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		var disenchantID uint32
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT DisenchantID FROM item_template WHERE entry = ?", roll.ItemEntry).Scan(&disenchantID)
		if disenchantID > 0 {
			rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT d.Item, d.MinCount, d.MaxCount, d.Chance, COALESCE(t.Quality, 0) FROM disenchant_loot_template d LEFT JOIN item_template t ON t.entry = d.Item WHERE d.Entry = ?", disenchantID)
			if err == nil {
				for rows.Next() {
					var item, minCount, maxCount uint32
					var chance float64
					var quality uint32
					if err := rows.Scan(&item, &minCount, &maxCount, &chance, &quality); err != nil || item == 0 {
						continue
					}
					// LootStoreItem::Roll (LootMgr.cpp:281-295): the flat
					// chance is scaled by the quality rate, like the
					// template-fill path (lootRowTakesChance).
					if !lootRowTakesChance(chance, s.lootQualityDropRate(quality)) {
						continue
					}
					count := minCount
					if maxCount > minCount {
						count += uint32(rand.Intn(int(maxCount-minCount) + 1))
					}
					// Loot::AddItem (Loot.cpp:143-149): no minimum-1 clamp —
					// a zero count roll yields no row at all.
					if count == 0 {
						continue
					}
					mats = append(mats, deMat{item: item, count: count})
				}
				rows.Close()
			}
		}
	}

	mailed := false
	// Group::CountTheRoll (Group.cpp:1657-1669): the disenchant arm probes
	// CanStoreNewItem for the ORIGINAL rolled item first. When it doesn't
	// fit, the win skips AutoStoreLoot entirely — every rolled mat is mailed
	// (SendItemRetrievalMail) with the probe's equip error, and the row is
	// consumed like a stored win.
	if gate := winnerSess.canStoreNewItem(ctx, winnerGUID, roll.ItemEntry, roll.ItemCount); gate != equipErrOk {
		mailed = true
		for _, m := range mats {
			// Group.cpp:1662-1665: the probe's equip error per mailed mat
			// (nullptr items on the wire, same as the win path above).
			winnerSess.sendEquipError(gate, 0)
			s.sendItemRetrievalMail(ctx, winnerGUID, m.item, m.count)
		}
	}
	if !mailed {
		for _, m := range mats {
			res, err := winnerSess.storeOrStackItem(ctx, winnerGUID, m.item, m.count)
			if err != nil {
				// Player::AutoStoreLoot (Player.cpp:25030-25057): a
				// per-material probe; the specific equip error goes to the
				// winner (nullptr items on the wire, same as above).
				matGate := winnerSess.canStoreNewItem(ctx, winnerGUID, m.item, m.count)
				if matGate == equipErrOk {
					matGate = equipErrInvFull
				}
				winnerSess.sendEquipError(matGate, 0)
				continue
			}
			_ = winnerSess.sendInventoryItems(ctx)
			winnerSess.sendPlayerUpdate()
			slotForPush := pushResultSlot(res)
			// Group::CountTheRoll disenchant arm (Group.cpp:1655) calls
			// AutoStoreLoot(..., broadcast=true): the material push goes
			// to the winner's whole group, winner included.
			winnerSess.writeNewItemPushResult(winnerSess.groupID, buildLootItemPushResult(winnerGUID, res.ClientBag, slotForPush, m.item, m.count, res.InventoryCount, 0))
		}
	}

	// Group::CountTheRoll disenchant arm (Group.cpp:1635-1638): the row is
	// marked looted before the material delivery runs, so the win consumes
	// it even when the template rolls zero materials or every material
	// fails to store — unblocking it here let the winner loot the item
	// itself afterwards.
	s.lootMu.Lock()
	cLoot := s.creatureLoot[rollLootObjectKey(roll)]
	if cLoot != nil {
		if _, qidx, ok := questRollSlot(cLoot, roll.Slot); ok {
			delete(cLoot.QuestItems, qidx)
		} else {
			delete(cLoot.Items, uint8(roll.Slot))
		}
	}
	s.lootMu.Unlock()

	if cLoot != nil {
		cLoot.broadcastRemoved(uint8(roll.Slot))
	} else {
		remBuf := protocol.NewBuffer(1)
		remBuf.WriteU8(uint8(roll.Slot))
		s.broadcastToGroup(roll.GroupID, uint16(protocol.OpcodeSMSG_LOOT_REMOVED), remBuf.Bytes())
	}
}

// autoStoreSpellLoot mirrors Player::AutoStoreLoot (Player.cpp:25030-25057)
// for the spell_loot_template arms: Spell::EffectCreateItem2's loot-crafting
// path (SpellEffects.cpp:1701, broadcast=false, createdByPlayer=true) and
// Spell::EffectCreateRandomItem (SpellEffects.cpp:1725, broadcast=false,
// createdByPlayer=false). The template rolls once (LootTemplates_Spell),
// then every rolled row is stored with the per-row equip-error skip
// (Player.cpp:25038-25045); each stored row sends SendNewItem(pItem, count,
// received=false, created=createdByPlayer, broadcast=false)
// (Player.cpp:25051). Rows land in slot order, quest rows after normal rows,
// matching LootItemInSlot's walk over GetMaxSlotInLootFor.
func (s *session) autoStoreSpellLoot(ctx context.Context, playerGUID uint64, spellID uint32, createdByPlayer bool) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	ps := s
	if ts := s.server.findSessionByGUID(playerGUID); ts != nil {
		ps = ts
	}
	loot := &activeLootState{Items: make(map[uint8]lootItem), QuestItems: make(map[uint8]lootItem)}
	s.server.fillLootTemplate(ctx, s.server.WorldStore.DB, "spell_loot_template", int64(spellID), lootModeDefault, loot)
	created := uint32(0)
	if createdByPlayer {
		created = 1
	}
	store := func(li lootItem) {
		item, count := li.ItemEntry, li.Count
		res, err := ps.storeOrStackItem(ctx, playerGUID, item, count)
		if err != nil {
			// Player::AutoStoreLoot (Player.cpp:25044): the actual
			// CanStoreNewItem result goes to the player, never a
			// blanket inventory-full.
			gate := ps.canStoreNewItem(ctx, playerGUID, item, count)
			if gate == equipErrOk {
				gate = equipErrInvFull
			}
			ps.sendEquipError(gate, 0)
			return
		}
		// Player::AutoStoreLoot (Player.cpp:25050) -> Player::StoreNewItem
		// (Player.cpp:12129-12145): the new item is created with the
		// loot row's randomPropertyId — the store itself writes 0, so
		// the property is applied to the fresh instance afterwards,
		// as the take path does (storeTakenLootRow).
		if li.RandomPropertyID != 0 && res != nil && !res.IsStack && res.ItemGUID != 0 &&
			ps.server != nil && ps.server.CharactersStore != nil && ps.server.CharactersStore.DB != nil {
			_, _ = ps.server.CharactersStore.DB.ExecContext(ctx, `UPDATE item_instance SET randomPropertyId = ?, enchantments = ? WHERE guid = ?`, li.RandomPropertyID, ps.server.randomPropertyEnchantments(li.RandomPropertyID), res.ItemGUID)
		}
		_ = ps.sendInventoryItems(ctx)
		ps.sendPlayerUpdate()
		slotForPush := pushResultSlot(res)
		// Player::SendNewItem (Player.cpp:14334-14358): received=false,
		// created=createdByPlayer, sendChatMessage=true (Player.h:1155
		// default — the AutoStoreLoot call site passes only 5 args), plus
		// the rolled random property id (Player.cpp:25050).
		packet := protocol.NewBuffer(48)
		packet.WriteU64(playerGUID)
		packet.WriteU32(0) // received
		packet.WriteU32(created)
		packet.WriteU32(1) // chat
		packet.WriteU8(res.ClientBag)
		packet.WriteU32(slotForPush)
		packet.WriteU32(item)
		packet.WriteU32(0)
		packet.WriteI32(li.RandomPropertyID)
		packet.WriteU32(count)
		packet.WriteU32(res.InventoryCount)
		_ = ps.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), packet.Bytes(), true)
	}
	for i := uint8(0); i < loot.NormalSlotCount; i++ {
		if li, ok := loot.Items[i]; ok && li.Count > 0 {
			store(li)
		}
	}
	qindices := make([]uint8, 0, len(loot.QuestItems))
	for qidx := range loot.QuestItems {
		qindices = append(qindices, qidx)
	}
	sort.Slice(qindices, func(i, j int) bool { return qindices[i] < qindices[j] })
	for _, qidx := range qindices {
		if qi, ok := loot.QuestItems[qidx]; ok && qi.Count > 0 {
			// Loot::FillQuestLoot (Loot.cpp:296-327): quest rows enter the
			// player's quest vector only through LootItem::AllowedForPlayer
			// — quest items the player has no quest for never reach the
			// auto-store walk, so they are skipped here rather than
			// stored unconditionally.
			if !ps.lootItemAllowedForPlayer(ctx, qi, false) {
				continue
			}
			store(qi)
		}
	}
}

// handleLootRoll processes CMSG_LOOT_ROLL (0x2A0).
// Reference: WorldSession::HandleLootRoll (GroupHandler.cpp:470), Group::SendLootRoll (Group.cpp:995), Group::CountRollVote (Group.cpp:1452).
func (s *session) handleLootRoll(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 13 {
		return true
	}
	r := protocol.NewReader(payload)
	itemGUID, _ := r.ReadU64()
	itemSlot, _ := r.ReadU32()
	rollType, _ := r.ReadU8() // 0 = pass, 1 = need, 2 = greed, 3 = disenchant

	if s.server == nil || s.groupID == 0 {
		return true
	}

	// WorldSession::HandleLootRoll (GroupHandler.cpp:483-490): the
	// ROLL_NEED/ROLL_GREED achievement switch runs after CountRollVote
	// unconditionally — a need/greed vote credits the criterion even when
	// the vote itself is dropped (roll gone, loot's normal items emptied,
	// duplicate vote) or never recorded. Only the in-a-group gate applies.
	if rollType == rollNeed {
		s.updateAchievementCriteria(criteriaTypeRollNeedCount, 0, 1)
	} else if rollType == rollGreed {
		s.updateAchievementCriteria(criteriaTypeRollGreedCount, 0, 1)
	}

	rollKey := lootRollKey{Object: lootObjectKey{MapID: s.player.Map, InstanceID: s.player.InstanceID, GUID: itemGUID}, Slot: itemSlot}
	s.server.lootMu.Lock()
	roll := s.server.groupRolls[rollKey]
	if roll == nil && itemGUID != 0 {
		// CMSG_LOOT_ROLL echoes the roll item guid from SMSG_LOOT_START_ROLL
		// (Group.cpp:1475-1477); resolve it against the registered rolls.
		for _, other := range s.server.groupRolls {
			if other != nil && other.ItemGUID == itemGUID && other.Slot == itemSlot && other.GroupID == s.groupID {
				roll = other
				break
			}
		}
	}
	if roll == nil {
		for key, other := range s.server.groupRolls {
			if other != nil && other.GroupID == s.groupID && key.Object.MapID == s.player.Map && key.Object.GUID == itemGUID && key.Slot == itemSlot && key.Object.InstanceID != s.player.InstanceID {
				s.server.lootMu.Unlock()
				return true
			}
		}
		// Group::CountRollVote (Group.cpp:1453-1455): a vote on a roll that
		// no longer exists returns silently — no vote recorded, no
		// broadcast. The need/greed achievement credit above already ran,
		// matching HandleLootRoll's unconditional switch
		// (GroupHandler.cpp:483-490).
		s.server.lootMu.Unlock()
		return true
	}
	// Group::CountRollVote (Group.cpp:1452-1460) has no group/map/instance
	// re-check on the voter; the GroupID arm is the global-registry
	// stand-in for rolls living on the Group object in C++.
	if roll.GroupID != s.groupID {
		s.server.lootMu.Unlock()
		return true
	}
	if _, eligible := roll.EligiblePlayers[s.playerGUID]; !eligible {
		s.server.lootMu.Unlock()
		return true
	}

	// Group::CountRollVote (Group.cpp:1452-1456): a vote on a roll whose
	// loot has no normal rows is silently dropped — no vote recorded, no
	// counters, no broadcast. NormalSlotCount mirrors Loot::items.size()
	// (captured at fill time since the Go Items map shrinks on take); a
	// missing loot state is the C++ loot->clear() case, which also empties
	// items. Quest-only fills leave items empty, so quest-item rolls in
	// them never resolve by vote — only the 60s EndRoll timer resolves them.
	if cLoot := s.server.creatureLoot[rollLootObjectKey(roll)]; cLoot == nil || cLoot.NormalSlotCount == 0 {
		s.server.lootMu.Unlock()
		return true
	}

	// Group::CountRollVote (Group.cpp:1452-1494) has no re-vote guard and
	// no default arm: a second vote from the same player re-runs the switch
	// (double-counting the totals and re-broadcasting), and a rollType
	// outside 0..3 records no vote but still reaches the totals check
	// below, which can resolve the roll.

	voteRecorded := false
	if rollType <= rollDisenchant {
		roll.Votes[s.playerGUID] = rollType

		switch rollType {
		case 0:
			roll.TotalPass++
		case 1:
			roll.TotalNeed++
		case 2:
			roll.TotalGreed++
		case 3: // DISENCHANT shares the greed total (Group.cpp:1484).
			// C++ HandleLootRoll fires no achievement for a disenchant vote
			// (the NEED/GREED-only switch, GroupHandler.cpp:483-490); the
			// disenchant cast credits the winner at delivery (Group.cpp:1654).
			roll.TotalGreed++
		}

		voteRecorded = true
	}

	itemEntry := roll.ItemEntry
	randomSuffix := roll.RandomSuffix
	randomPropID := roll.RandomPropID
	totalDone := (roll.TotalPass + roll.TotalNeed + roll.TotalGreed) >= roll.TotalPlayersRolling
	s.server.lootMu.Unlock()

	if voteRecorded {
		voteRollNumber := uint8(128)
		voteRollType := rollType
		if rollType == 1 { // NEED
			voteRollNumber = 0
			voteRollType = 0
		} else if rollType == 0 { // PASS
			voteRollNumber = 128
			voteRollType = 0
		}

		buf := protocol.NewBuffer(35)
		buf.WriteU64(0) // Group.cpp:1471-1486 — CountRollVote broadcasts ObjectGuid::Empty
		buf.WriteU32(itemSlot)
		buf.WriteU64(s.playerGUID)
		buf.WriteU32(itemEntry)
		buf.WriteU32(randomSuffix)
		buf.WriteU32(randomPropID)
		buf.WriteU8(voteRollNumber)
		buf.WriteU8(voteRollType)
		buf.WriteU8(0) // autoPass
		s.server.sendGroupRollToEligible(roll, uint16(protocol.OpcodeSMSG_LOOT_ROLL), buf.Bytes())
	}

	if totalDone {
		// Group::CountRollVote passes nullptr for allowedMap (Group.cpp:1493).
		s.server.resolveGroupLootRoll(rollKey, false)
	}

	return true
}

// handleOptOutOfLoot processes CMSG_OPT_OUT_OF_LOOT (0x409).
// Reference: WorldSession::HandleOptOutOfLootOpcode (GroupHandler.cpp:1066).
func (s *session) handleOptOutOfLoot(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	passOnLoot, _ := r.ReadU32()
	s.player.PassOnGroupLoot = (passOnLoot != 0)
	return true
}

// onPlayerLeaveGroupRolls erases a leaving/kicked/disbanded player from every
// pending roll of their group.
// Reference: Group::RemoveMember (Group.cpp:681-699): the leaver is removed
// from the roll's voter list, a cast vote is withdrawn from its total (GREED
// and DISENCHANT share totalGreed), and totalPlayersRolling shrinks — live
// rolls never hold NOT_VALID entries, so the denominator always shrinks. No
// synthetic pass vote is recorded: the follow-up CountRollVote call is a no-op
// once the voter is erased (Group.cpp:699, 1452-1460), so completion waits on
// the remaining voters or the 60s timer, never on the leaver. Erasing also
// keeps a kicked (still-online) member's need/greed vote out of the winner
// tiers at resolution.
func (s *Server) onPlayerLeaveGroupRolls(leavingGUID uint64, groupID uint64) {
	if s == nil || leavingGUID == 0 || groupID == 0 {
		return
	}
	s.lootMu.Lock()
	defer s.lootMu.Unlock()
	for _, roll := range s.groupRolls {
		if roll == nil || roll.GroupID != groupID {
			continue
		}
		if _, eligible := roll.EligiblePlayers[leavingGUID]; !eligible {
			continue
		}
		if vote, voted := roll.Votes[leavingGUID]; voted {
			switch vote {
			case rollNeed:
				roll.TotalNeed--
			case rollGreed, rollDisenchant:
				roll.TotalGreed--
			default: // rollPass
				roll.TotalPass--
			}
		}
		delete(roll.EligiblePlayers, leavingGUID)
		delete(roll.Votes, leavingGUID)
		roll.TotalPlayersRolling--
	}
}

// fireLootMoneyHook fires Eluna PLAYER_EVENT_ON_LOOT_MONEY (37):
// Eluna::OnLootMoney (PlayerHooks.cpp:72) from
// WorldSession::HandleLootMoneyOpcode (LootHandler.cpp:211), as
// (event, player, amount) — void CallAllFunctions, no cancel semantics.
func (s *session) fireLootMoneyHook(ctx context.Context, amount uint32) {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLootMoney, s.luaPlayer(), amount)
}

// fireLootItemHook fires Eluna PLAYER_EVENT_ON_LOOT_ITEM (32):
// Eluna::OnLootItem (PlayerHooks.cpp:62) from Player::StoreLootItem
// (Player.cpp:25140) and the group autoloot arm (LootHandler.cpp:485), as
// (event, player, item, count, lootGuid) — void CallAllFunctions, no cancel
// semantics. The loot GUID is the looted object's GUID
// (this->GetLootGUID() / lootguid in C++).
func (s *session) fireLootItemHook(ctx context.Context, loot *activeLootState, res *inventoryStoreResult, it lootItem) {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil || loot == nil || res == nil {
		return
	}
	item := scripting.NewItemObject(res.ItemGUID, it.ItemEntry, it.Count, s.itemTemplateLive(ctx, it.ItemEntry))
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLootItem, s.luaPlayer(), item, it.Count, loot.TargetGUID)
}
