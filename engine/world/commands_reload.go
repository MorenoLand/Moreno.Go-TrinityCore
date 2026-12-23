package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// reload command port: reload_commandscript (cs_reload.cpp), the "reload"
// root with 90 flat arms plus the 11-arm "all" sub-table. THIRTY-THIRD of
// 40 Commands groups (cs_script_loader.cpp decl 51 / call 96; call order
// rbac(95) -> reload(96)). Trinity checks permission only on the invoker
// leaf node (ChatCommand.cpp:487), so each arm gates exactly its own C++
// permission (RBAC.h:475-577 block, ids 607-709 + 842/843/867/873, mirrored
// in permissions.go); the root permission 607 is DEAD in C++ — the root is
// the deprecated 6-arg nullptr+subtable overload (ChatCommand.h:261-263,
// drops RBACPermissions, delegates to the sub-only constructor), so bare
// ".reload" prints the help listing with no gate (same dead-root-perm
// pattern as the mmap/modify/npc/quest/pet/rbac ports); permissionCommandReload
// stays in permissions.go as documentation (unused const is legal). The
// "all" row's own perm is dead the same way, but the "" entry inside the
// all sub-table uses the 5-arg handler overload (perm kept), so bare
// ".reload all" IS gated on 611.
//
// The Go worldserver has no ObjectMgr-style in-memory stores: every one of
// these tables is read on demand straight from the world DB. "Reloading" a
// table is therefore a probe read against the live DB (the Go equivalent of
// the C++ Load* call, which re-reads the same tables) plus invalidation of
// the few real Go caches (creatureStatsCache, the vehicle template maps, the
// per-map DISABLE_TYPE_VMAP flags cache in terrain.go). The `disables` arm
// is the one place the probe alone would be a no-op: every other disables
// row is read live, but the vmap flags are cached on the hot terrain path,
// so the arm drops that cache (runReloadArm) and the "reloaded" message is
// exact. C++ LoadDisables (DisableMgr.cpp:53) also validates rows and
// CheckQuestDisables (:279) prunes quest rows for missing templates; Go has
// no disables cache to rebuild and no quest cache to prune — a row for a
// nonexistent quest can never match a live check — so there is no second
// leg to port for that half of the C++ handler (cs_reload.cpp:1000-1008).
// Each arm then broadcasts the same message the C++ arm sends via
// SendGlobalGMSysMessage.
//
// Special arms:
//   - `creature_template` takes entry args (C++ returns false on empty args):
//     each token is parsed with StringTo semantics (parse failure -> 0, and 0
//     is queried, not skipped) and verified in creature_template; then every
//     online session's creatureStatsCache is dropped (LANG 817 on a missing
//     entry; the C++ LANG 818 storage-miss arm is moot — Go reads on demand).
//   - `auctions` / `gm_tickets` probe the characters DB (auctionhouse /
//     gm_ticket); gm_tickets sends no message, like the C++ arm.
//   - `rbac` probes the auth DB rbac_* tables.
//   - `vehicle_accessory` / `vehicle_template_accessory` reset the server
//     template maps and re-run the Go loaders (native).
//   - `config` is documented-blocked: the server does not retain the config
//     file path, so live worldserver.conf re-read has no bridge (the C++ arm
//     only applies a subset of settings live anyway).
//   - The script-table arms (event/spell/waypoint_scripts, including
//     via `reload all scripts`) carry the IsScriptScheduled guard
//     (ObjectMgr.cpp:5365-5366): while DB scripts are scheduled,
//     LoadScripts silently returns and the handler still sends its
//     "reloaded" message, so the probe is skipped but the message
//     leg runs (runReloadArm).

// reloadStore selects which database a reload arm probes.
type reloadStore int

const (
	reloadStoreWorld reloadStore = iota
	reloadStoreCharacters
	reloadStoreAuth
)

// reloadArm is one flat `reload <name>` arm (cs_reload.cpp table, lines
// 77-167). msg is the C++ SendGlobalGMSysMessage text ("" = silent, like
// gm_tickets); table is probed on store ("" = special arm, handled in code).
// global marks the two arms whose C++ handler uses SendGlobalSysMessage
// (all players) instead of SendGlobalGMSysMessage (GMs only): the
// reputation arms (cs_reload.cpp:748,756). The spillover arm's table/msg
// are the reward-rate pair on purpose: the C++ table row (:143) wires
// HandleReloadReputationRewardRateCommand, and the spillover handler
// (:752) is unreferenced dead code, so ".reload reputation_spillover_template"
// reloads reputation_reward_rate in C++ too.
type reloadArm struct {
	name   string
	perm   uint32
	msg    string
	store  reloadStore
	table  string
	global bool
}

// reloadArms mirrors the C++ command table order.
var reloadArms = []reloadArm{
	{"auctions", permissionCommandReloadAuctions, "Auctions reloaded.", reloadStoreCharacters, "auctionhouse", false},
	{"access_requirement", permissionCommandReloadAccessRequirement, "DB table `access_requirement` reloaded.", reloadStoreWorld, "access_requirement", false},
	{"achievement_criteria_data", permissionCommandReloadAchievementCriteriaData, "DB table `achievement_criteria_data` reloaded.", reloadStoreWorld, "achievement_criteria_data", false},
	{"achievement_reward", permissionCommandReloadAchievementReward, "DB table `achievement_reward` reloaded.", reloadStoreWorld, "achievement_reward", false},
	{"areatrigger_involvedrelation", permissionCommandReloadAreatriggerInvolvedrelation, "DB table `areatrigger_involvedrelation` (quest area triggers) reloaded.", reloadStoreWorld, "areatrigger_involvedrelation", false},
	{"areatrigger_tavern", permissionCommandReloadAreatriggerTavern, "DB table `areatrigger_tavern` reloaded.", reloadStoreWorld, "areatrigger_tavern", false},
	{"areatrigger_teleport", permissionCommandReloadAreatriggerTeleport, "DB table `areatrigger_teleport` reloaded.", reloadStoreWorld, "areatrigger_teleport", false},
	{"autobroadcast", permissionCommandReloadAutobroadcast, "DB table `autobroadcast` reloaded.", reloadStoreAuth, "autobroadcast", false},
	{"battleground_template", permissionCommandReloadBattlegroundTemplate, "DB table `battleground_template` reloaded.", reloadStoreWorld, "battleground_template", false},
	{"broadcast_text", permissionCommandReloadBroadcastText, "DB table `broadcast_text` reloaded.", reloadStoreWorld, "broadcast_text", false},
	{"conditions", permissionCommandReloadConditions, "Conditions reloaded.", reloadStoreWorld, "conditions", false},
	{"creature_text", permissionCommandReloadCreatureText, "Creature Texts reloaded.", reloadStoreWorld, "creature_text", false},
	{"creature_questender", permissionCommandReloadCreatureQuestender, "DB table `creature_questender` reloaded.", reloadStoreWorld, "creature_questender", false},
	{"creature_linked_respawn", permissionCommandReloadCreatureLinkedRespawn, "DB table `creature_linked_respawn` (creature linked respawns) reloaded.", reloadStoreWorld, "creature_linked_respawn", false},
	{"creature_loot_template", permissionCommandReloadCreatureLootTemplate, "DB table `creature_loot_template` reloaded.", reloadStoreWorld, "creature_loot_template", false},
	{"creature_movement_override", permissionCommandReloadCreatureMovementOverride, "DB table `creature_movement_override` reloaded.", reloadStoreWorld, "creature_movement_override", false},
	{"creature_onkill_reputation", permissionCommandReloadCreatureOnkillReputation, "DB table `creature_onkill_reputation` reloaded.", reloadStoreWorld, "creature_onkill_reputation", false},
	{"creature_queststarter", permissionCommandReloadCreatureQueststarter, "DB table `creature_queststarter` reloaded.", reloadStoreWorld, "creature_queststarter", false},
	{"creature_summon_groups", permissionCommandReloadCreatureSummonGroups, "DB table `creature_summon_groups` reloaded.", reloadStoreWorld, "creature_summon_groups", false},
	{"disables", permissionCommandReloadDisables, "DB table `disables` reloaded.", reloadStoreWorld, "disables", false},
	{"disenchant_loot_template", permissionCommandReloadDisenchantLootTemplate, "DB table `disenchant_loot_template` reloaded.", reloadStoreWorld, "disenchant_loot_template", false},
	{"event_scripts", permissionCommandReloadEventScripts, "DB table `event_scripts` reloaded.", reloadStoreWorld, "event_scripts", false},
	{"fishing_loot_template", permissionCommandReloadFishingLootTemplate, "DB table `fishing_loot_template` reloaded.", reloadStoreWorld, "fishing_loot_template", false},
	{"graveyard_zone", permissionCommandReloadGraveyardZone, "DB table `game_graveyard_zone` reloaded.", reloadStoreWorld, "game_graveyard_zone", false},
	{"game_tele", permissionCommandReloadGameTele, "DB table `game_tele` reloaded.", reloadStoreWorld, "game_tele", false},
	{"gameobject_questender", permissionCommandReloadGameobjectQuestender, "DB table `gameobject_questender` reloaded.", reloadStoreWorld, "gameobject_questender", false},
	{"gameobject_loot_template", permissionCommandReloadGameobjectQuestLootTemplate, "DB table `gameobject_loot_template` reloaded.", reloadStoreWorld, "gameobject_loot_template", false},
	{"gameobject_queststarter", permissionCommandReloadGameobjectQueststarter, "DB table `gameobject_queststarter` reloaded.", reloadStoreWorld, "gameobject_queststarter", false},
	{"gossip_menu", permissionCommandReloadGossipMenu, "DB table `gossip_menu` reloaded.", reloadStoreWorld, "gossip_menu", false},
	{"gossip_menu_option", permissionCommandReloadGossipMenuOption, "DB table `gossip_menu_option` reloaded.", reloadStoreWorld, "gossip_menu_option", false},
	{"item_enchantment_template", permissionCommandReloadItemEnchantmentTemplate, "DB table `item_enchantment_template` reloaded.", reloadStoreWorld, "item_enchantment_template", false},
	{"item_loot_template", permissionCommandReloadItemLootTemplate, "DB table `item_loot_template` reloaded.", reloadStoreWorld, "item_loot_template", false},
	{"item_set_names", permissionCommandReloadItemSetNames, "DB table `item_set_names` reloaded.", reloadStoreWorld, "item_set_names", false},
	{"lfg_dungeon_rewards", permissionCommandReloadLfgDungeonRewards, "DB table `lfg_dungeon_rewards` reloaded.", reloadStoreWorld, "lfg_dungeon_rewards", false},
	{"achievement_reward_locale", permissionCommandReloadAchievementRewardLocale, "DB table `achievement_reward_locale` reloaded.", reloadStoreWorld, "achievement_reward_locale", false},
	{"creature_template_locale", permissionCommandReloadCretureTemplateLocale, "DB table `creature_template_locale` reloaded.", reloadStoreWorld, "creature_template_locale", false},
	{"creature_text_locale", permissionCommandReloadCretureTextLocale, "DB table `creature_text_locale` reloaded.", reloadStoreWorld, "creature_text_locale", false},
	{"gameobject_template_locale", permissionCommandReloadGameobjectTemplateLocale, "DB table `gameobject_template_locale` reloaded.", reloadStoreWorld, "gameobject_template_locale", false},
	{"gossip_menu_option_locale", permissionCommandReloadGossipMenuOptionLocale, "DB table `gossip_menu_option_locale` reloaded.", reloadStoreWorld, "gossip_menu_option_locale", false},
	{"item_template_locale", permissionCommandReloadItemTemplateLocale, "DB table `item_template_locale` reloaded.", reloadStoreWorld, "item_template_locale", false},
	{"item_set_name_locale", permissionCommandReloadItemSetNameLocale, "DB table `item_set_name_locale` reloaded.", reloadStoreWorld, "item_set_name_locale", false},
	{"npc_text_locale", permissionCommandReloadNpcTextLocale, "DB table `npc_text_locale` reloaded.", reloadStoreWorld, "npc_text_locale", false},
	{"page_text_locale", permissionCommandReloadPageTextLocale, "DB table `page_text_locale` reloaded.", reloadStoreWorld, "page_text_locale", false},
	{"points_of_interest_locale", permissionCommandReloadPointsOfInterestLocale, "DB table `points_of_interest_locale` reloaded.", reloadStoreWorld, "points_of_interest_locale", false},
	{"quest_template_locale", permissionCommandReloadQuestTemplateLocale, "DB table `quest_template_locale` reloaded.", reloadStoreWorld, "quest_template_locale", false},
	{"mail_level_reward", permissionCommandReloadMailLevelReward, "DB table `mail_level_reward` reloaded.", reloadStoreWorld, "mail_level_reward", false},
	{"mail_loot_template", permissionCommandReloadMailLootTemplate, "DB table `mail_loot_template` reloaded.", reloadStoreWorld, "mail_loot_template", false},
	{"milling_loot_template", permissionCommandReloadMillingLootTemplate, "DB table `milling_loot_template` reloaded.", reloadStoreWorld, "milling_loot_template", false},
	{"npc_spellclick_spells", permissionCommandReloadNpcSpellclickSpells, "DB table `npc_spellclick_spells` reloaded.", reloadStoreWorld, "npc_spellclick_spells", false},
	{"npc_vendor", permissionCommandReloadNpcVendor, "DB table `npc_vendor` reloaded.", reloadStoreWorld, "npc_vendor", false},
	{"page_text", permissionCommandReloadPageText, "DB table `page_text` reloaded.", reloadStoreWorld, "page_text", false},
	{"pickpocketing_loot_template", permissionCommandReloadPickpocketingLootTemplate, "DB table `pickpocketing_loot_template` reloaded.", reloadStoreWorld, "pickpocketing_loot_template", false},
	{"points_of_interest", permissionCommandReloadPointsOfInterest, "DB table `points_of_interest` reloaded.", reloadStoreWorld, "points_of_interest", false},
	{"prospecting_loot_template", permissionCommandReloadProspectingLootTemplate, "DB table `prospecting_loot_template` reloaded.", reloadStoreWorld, "prospecting_loot_template", false},
	{"quest_greeting", permissionCommandReloadQuestGreeting, "DB table `quest_greeting` reloaded.", reloadStoreWorld, "quest_greeting", false},
	{"quest_greeting_locale", permissionCommandReloadQuestGreetingLocale, "DB table `quest_greeting_locale` reloaded.", reloadStoreWorld, "quest_greeting_locale", false},
	{"quest_poi", permissionCommandReloadQuestPoi, "DB Table `quest_poi` and `quest_poi_points` reloaded.", reloadStoreWorld, "quest_poi", false},
	{"quest_template", permissionCommandReloadQuestTemplate, "DB table `quest_template` (quest definitions) reloaded.\nData GameObjects for quests reloaded.", reloadStoreWorld, "quest_template", false},
	{"reference_loot_template", permissionCommandReloadReferenceLootTemplate, "DB table `reference_loot_template` reloaded.", reloadStoreWorld, "reference_loot_template", false},
	{"reserved_name", permissionCommandReloadReservedName, "DB table `reserved_name` (player reserved names) reloaded.", reloadStoreWorld, "reserved_name", false},
	{name: "reputation_reward_rate", perm: permissionCommandReloadReputationRewardRate, msg: "DB table `reputation_reward_rate` reloaded.", store: reloadStoreWorld, table: "reputation_reward_rate", global: true},
	{name: "reputation_spillover_template", perm: permissionCommandReloadSpilloverTemplate, msg: "DB table `reputation_reward_rate` reloaded.", store: reloadStoreWorld, table: "reputation_reward_rate", global: true},
	{"skill_discovery_template", permissionCommandReloadSkillDiscoveryTemplate, "DB table `skill_discovery_template` (recipes discovered at crafting) reloaded.", reloadStoreWorld, "skill_discovery_template", false},
	{"skill_extra_item_template", permissionCommandReloadSkillExtraItemTemplate, "DB table `skill_extra_item_template` (extra item creation when crafting) reloaded.", reloadStoreWorld, "skill_extra_item_template", false},
	{"skill_fishing_base_level", permissionCommandReloadSkillFishingBaseLevel, "DB table `skill_fishing_base_level` (fishing base level for zone/subzone) reloaded.", reloadStoreWorld, "skill_fishing_base_level", false},
	{"skinning_loot_template", permissionCommandReloadSkinningLootTemplate, "DB table `skinning_loot_template` reloaded.", reloadStoreWorld, "skinning_loot_template", false},
	{"smart_scripts", permissionCommandReloadSmartScripts, "Smart Scripts reloaded.", reloadStoreWorld, "smart_scripts", false},
	{"spell_required", permissionCommandReloadSpellRequired, "DB table `spell_required` reloaded.", reloadStoreWorld, "spell_required", false},
	{"spell_area", permissionCommandReloadSpellArea, "DB table `spell_area` (spell dependences from area/quest/auras state) reloaded.", reloadStoreWorld, "spell_area", false},
	{"spell_bonus_data", permissionCommandReloadSpellBonusData, "DB table `spell_bonus_data` (spell damage/healing coefficients) reloaded.", reloadStoreWorld, "spell_bonus_data", false},
	{"spell_group", permissionCommandReloadSpellGroup, "DB table `spell_group` (spell groups) reloaded.", reloadStoreWorld, "spell_group", false},
	{"spell_learn_spell", permissionCommandReloadSpellLearnSpell, "DB table `spell_learn_spell` reloaded.", reloadStoreWorld, "spell_learn_spell", false},
	{"spell_loot_template", permissionCommandReloadSpellLootTemplate, "DB table `spell_loot_template` reloaded.", reloadStoreWorld, "spell_loot_template", false},
	{"spell_linked_spell", permissionCommandReloadSpellLinkedSpell, "DB table `spell_linked_spell` reloaded.", reloadStoreWorld, "spell_linked_spell", false},
	{"spell_pet_auras", permissionCommandReloadSpellPetAuras, "DB table `spell_pet_auras` reloaded.", reloadStoreWorld, "spell_pet_auras", false},
	{"spell_proc", permissionCommandReloadSpellProc, "DB table `spell_proc` (spell proc conditions and data) reloaded.", reloadStoreWorld, "spell_proc", false},
	{"spell_scripts", permissionCommandReloadSpellScripts, "DB table `spell_scripts` reloaded.", reloadStoreWorld, "spell_scripts", false},
	{"spell_target_position", permissionCommandReloadSpellTargetPosition, "DB table `spell_target_position` (destination coordinates for spell targets) reloaded.", reloadStoreWorld, "spell_target_position", false},
	{"spell_threats", permissionCommandReloadSpellThreats, "DB table `spell_threat` (spell aggro definitions) reloaded.", reloadStoreWorld, "spell_threat", false},
	{"spell_group_stack_rules", permissionCommandReloadSpellGroupStackRules, "DB table `spell_group_stack_rules` (spell stacking definitions) reloaded.", reloadStoreWorld, "spell_group_stack_rules", false},
	{"trainer", permissionCommandReloadTrainer, "DB table `trainer` reloaded.\nDB table `trainer_locale` reloaded.\nDB table `trainer_spell` reloaded.\nDB table `creature_default_trainer` reloaded.", reloadStoreWorld, "trainer", false},
	{"trinity_string", permissionCommandReloadTrinityString, "DB table `trinity_string` reloaded.", reloadStoreWorld, "trinity_string", false},
	{"waypoint_scripts", permissionCommandReloadWaypointScripts, "DB table `waypoint_scripts` reloaded.", reloadStoreWorld, "waypoint_scripts", false},
	{"waypoint_data", permissionCommandReloadWaypointData, "DB Table 'waypoint_data' reloaded.", reloadStoreWorld, "waypoint_data", false},
}

// reloadArmByName indexes the flat arms for the all-groups.
var reloadArmByName = func() map[string]reloadArm {
	m := make(map[string]reloadArm, len(reloadArms))
	for _, a := range reloadArms {
		m[a.name] = a
	}
	return m
}()

// runReloadArm executes one flat arm: probe the table (the Go equivalent of
// the C++ Load* re-read), then broadcast the C++ message unless quiet.
func (s *session) runReloadArm(ctx context.Context, arm reloadArm, quiet bool) bool {
	var db *sql.DB
	// LoadScripts' IsScriptScheduled guard (ObjectMgr.cpp:5365-5366):
	// with scripts scheduled the load silently does not run; the
	// cs_reload handlers send their message regardless, so only the
	// probe is skipped. Go reads script rows on demand, so the probe
	// is the whole load leg.
	scriptTable := arm.table == "event_scripts" || arm.table == "spell_scripts" || arm.table == "waypoint_scripts"
	if scriptTable && !s.server.isScriptScheduled() {
		s.server.scriptRows.Clear()
	}
	if arm.table != "" && !(scriptTable && s.server.isScriptScheduled()) {
		switch arm.store {
		case reloadStoreCharacters:
			if s.server.CharactersStore != nil {
				db = s.server.CharactersStore.DB
			}
		case reloadStoreAuth:
			if s.server.AuthStore != nil {
				db = s.server.AuthStore.DB
			}
		default:
			if s.server.WorldStore != nil {
				db = s.server.WorldStore.DB
			}
		}
		if db != nil {
			var one int
			if err := db.QueryRowContext(ctx, "SELECT 1 FROM "+arm.table+" LIMIT 1").Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) && !missingTable(err) && arm.table != "item_enchantment_template" {
				// C++ handlers return true even when the Load* call logs
				// errors (no false leg for load failure), so the message
				// leg returns true too — false would show the help listing.
				s.sendSysMessage("DB table `" + arm.table + "` reload failed.")
				return true
			}
		}
	}
	// LootItemStorage parity: C++ reloads the random-enchantment table into
	// the static RandomItemEnch (LoadRandomEnchantmentsTable); the Go cache
	// drops so the next roll re-reads the table.
	if arm.table == "item_enchantment_template" {
		invalidateRandomEnchantTable()
	}
	// The battleground_template store is load-once, so a reload command
	// must drop it or the next lookup would keep serving pre-reload rows.
	if arm.table == "battleground_template" {
		s.server.invalidateBattlegroundTemplates()
	}
	if arm.table == "game_graveyard_zone" {
		s.server.clearGraveyardLinks()
	}
	// The disables arm drops the cached DISABLE_TYPE_VMAP flags
	// (terrain.go) and DISABLE_TYPE_MMAP flags (mmap.go): the two
	// disables caches in Go. The C++ handler (cs_reload.cpp:1000-1008)
	// also runs CheckQuestDisables, which has no Go leg (see the file header).
	switch arm.table {
	case "achievement_criteria_data", "achievement_reward", "achievement_reward_locale", "disables":
		s.server.reloadAchievementTable(arm.table)
	case "quest_template":
		s.server.forgetCriteriaQuests()
	case "auctionhouse":
		s.server.loadAuctions(ctx)
	}
	if arm.table == "disables" {
		s.server.invalidateVMapDisableFlags()
		s.server.invalidateMmapDisableFlags()
		s.server.loadSightExemptSpells(ctx)
	}
	// The smart_scripts store is load-once (loadSmartScripts), so the
	// reload arm must drop it or the next lookup would keep serving
	// pre-reload rows — the probe alone would make the "reloaded"
	// message a lie. C++ re-runs LoadSmartAIFromDB here
	// (cs_reload.cpp:1156-1163); the conditions arm likewise refreshes
	// the smart-event conditions, the one conditions cache Go
	// holds (every other conditions read is on demand).
	if arm.table == "smart_scripts" {
		s.server.reloadSmartScripts(ctx)
	}
	if arm.table == "skill_discovery_template" {
		s.server.loadSkillDiscovery(ctx)
	}
	if arm.table == "conditions" {
		s.server.reloadSmartConditions(ctx)
	}
	if !quiet && arm.msg != "" {
		if arm.global {
			s.server.sendGlobalSysMessage(ctx, arm.msg)
		} else {
			s.server.sendGlobalGMMessage(ctx, arm.msg)
		}
	}
	// C++ HandleReloadSkillExtraItemTemplateCommand (:778) latches onto
	// HandleReloadSkillPerfectItemTemplateCommand (:768), so the extra-item
	// arm always reloads skill_perfect_item_template too and sends its
	// message second (the perfect-item arm has no command-table row of its
	// own). The Go perfect table is read on demand (spells.go), so the
	// probe is the reload; quiet suppresses only the message, as for the
	// other arms run from the all-spell group.
	if arm.name == "skill_extra_item_template" {
		if db != nil {
			var one int
			_ = db.QueryRowContext(ctx, "SELECT 1 FROM skill_perfect_item_template LIMIT 1").Scan(&one)
		}
		if !quiet {
			s.server.sendGlobalGMMessage(ctx, "DB table `skill_perfect_item_template` (perfect item procs when crafting) reloaded.")
		}
	}
	return true
}

// runReloadArms runs a list of flat arms quietly (the C++ "all" groups call
// the inner handlers directly, bypassing their RBAC checks). Deliberate
// delta: C++ broadcasts each inner arm's own GM message during `reload all`;
// the Go port suppresses them (quiet) so one `reload all` does not flood the
// GM channel with ~100 lines — only the groups' extra summary messages print.
func (s *session) runReloadArms(ctx context.Context, names ...string) {
	for _, n := range names {
		if arm, ok := reloadArmByName[n]; ok {
			s.runReloadArm(ctx, arm, true)
		}
	}
}

// reloadAllGroups mirrors the C++ HandleReloadAll*Command handlers
// (cs_reload.cpp:183-211): permission for the group plus the member arms and
// any extra group message. probes are world-DB tables the C++ group handler
// reloads through handlers that have NO command-table row (so they are not
// flat arms): the all-locales group calls the unregistered quest_offer_reward
// and quest_request_item locale handlers (cs_reload.cpp:310-320); the
// all-loot group re-reads `conditions` via sConditionMgr->LoadConditions(true)
// (:238), so "conditions" is a regular member arm here.
type reloadAllGroup struct {
	perm   uint32
	arms   []string
	extra  string
	probes []string
}

var reloadAllGroups = map[string]reloadAllGroup{
	"achievement": {permissionCommandReloadAllAchievement,
		[]string{"achievement_criteria_data", "achievement_reward"}, "", nil},
	"area": {permissionCommandReloadAllArea,
		[]string{"areatrigger_teleport", "areatrigger_tavern", "graveyard_zone"}, "", nil},
	"gossips": {permissionCommandReloadAllGossip,
		[]string{"gossip_menu", "gossip_menu_option", "points_of_interest"}, "", nil},
	"item": {permissionCommandReloadAllItem,
		[]string{"page_text", "item_enchantment_template"}, "", nil},
	"locales": {permissionCommandReloadAllLocales,
		[]string{"achievement_reward_locale", "creature_template_locale", "creature_text_locale",
			"gameobject_template_locale", "gossip_menu_option_locale", "item_template_locale",
			"npc_text_locale", "page_text_locale", "points_of_interest_locale",
			"quest_template_locale", "quest_greeting_locale"}, "",
		[]string{"quest_offer_reward_locale", "quest_request_item_locale"}},
	"loot": {permissionCommandReloadAllLoot,
		[]string{"creature_loot_template", "disenchant_loot_template", "fishing_loot_template",
			"gameobject_loot_template", "item_loot_template", "milling_loot_template",
			"pickpocketing_loot_template", "prospecting_loot_template", "mail_loot_template",
			"reference_loot_template", "skinning_loot_template", "spell_loot_template", "conditions"},
		"DB tables `*_loot_template` reloaded.", nil},
	"npc": {permissionCommandReloadAllNpc,
		[]string{"trainer", "npc_vendor", "points_of_interest", "npc_spellclick_spells"}, "", nil},
	"quest": {permissionCommandReloadAllQuest,
		[]string{"quest_greeting", "areatrigger_involvedrelation", "quest_poi", "quest_template",
			"creature_queststarter", "creature_questender", "gameobject_queststarter", "gameobject_questender"},
		"DB tables `*_queststarter` and `*_questender` reloaded.", nil},
	"scripts": {permissionCommandReloadAllScripts,
		[]string{"event_scripts", "spell_scripts", "waypoint_scripts", "waypoint_data"},
		"DB tables `*_scripts` reloaded.", nil},
	"spell": {permissionCommandReloadAllSpell,
		[]string{"skill_discovery_template", "skill_extra_item_template", "spell_required",
			"spell_area", "spell_group", "spell_learn_spell", "spell_linked_spell", "spell_proc",
			"spell_bonus_data", "spell_target_position", "spell_threats", "spell_group_stack_rules",
			"spell_pet_auras"}, "", nil},
}

// handleCmdReload dispatches the "reload" root (cs_reload.cpp:59-175).
// R13: denial returns false silently (C++ never invokes a denied leaf);
// bare/unknown tokens return false silently (the dispatcher shows the help
// listing, as C++ does for the handler-less root); ambiguous tokens print
// the candidate list and return true (ChatCommand.cpp:283).
func (s *session) handleCmdReload(ctx context.Context, args []string) bool {
	if len(args) == 0 {
		// Bare ".reload": the root's RBAC_PERM_COMMAND_RELOAD is dead in C++
		// (deprecated 6-arg nullptr+subtable overload drops it), so the help
		// listing shows with no gate, like the mmap/modify/npc/quest/pet/rbac roots.
		return false
	}
	sub := strings.ToLower(args[0])
	if sub == "all" {
		return s.handleReloadAll(ctx, args[1:])
	}
	// The Trinity parser prefix-matches at every level (ChatCommand.cpp:
	// 262-288): an exact token always wins, a token matching exactly one
	// arm executes it, and a token matching two or more executes nothing
	// and prints the ambiguous list. The six special arms are table rows
	// too, so a partial token matching one of them resolves here as well
	// (previously only exact special tokens dispatched, and an ambiguous
	// token silently executed the first flat prefix match). Candidate
	// order is the C++ table order, specials in their table positions
	// among themselves.
	if handled, ok := s.dispatchReloadSpecial(ctx, sub, args[1:]); handled {
		return ok
	}
	var matches []reloadArm
	for i := range reloadArms {
		if strings.HasPrefix(reloadArms[i].name, sub) {
			matches = append(matches, reloadArms[i])
		}
	}
	var specialMatches []string
	for _, name := range reloadSpecialNames {
		if strings.HasPrefix(name, sub) {
			specialMatches = append(specialMatches, name)
		}
	}
	if len(matches)+len(specialMatches) > 1 {
		s.sendSysMessage(fmt.Sprintf("Subcommand '%s' of command '.reload' is ambiguous, please use one of the following:", sub))
		for _, m := range matches {
			s.sendSysMessage("  " + m.name)
		}
		for _, name := range specialMatches {
			s.sendSysMessage("  " + name)
		}
		return true
	}
	if len(matches) == 1 {
		if !s.commandAllowed(ctx, matches[0].perm) {
			return false
		}
		return s.runReloadArm(ctx, matches[0], false)
	}
	if len(specialMatches) == 1 {
		_, ok := s.dispatchReloadSpecial(ctx, specialMatches[0], args[1:])
		return ok
	}
	return false
}

// reloadSpecialNames are the six non-table-probe arms in C++ table order.
var reloadSpecialNames = []string{"config", "creature_template", "gm_tickets", "rbac", "vehicle_accessory", "vehicle_template_accessory"}

// dispatchReloadSpecial runs a special arm by exact name and reports
// whether the name was one, plus the arm's result. Exact tokens are checked
// before the prefix scan so "creature_template" never falls through to a
// prefix match.
func (s *session) dispatchReloadSpecial(ctx context.Context, name string, rest []string) (bool, bool) {
	switch name {
	case "creature_template":
		return true, s.handleReloadCreatureTemplate(ctx, rest)
	case "config":
		return true, s.handleReloadConfig(ctx)
	case "gm_tickets":
		return true, s.handleReloadGMTickets(ctx)
	case "rbac":
		return true, s.handleReloadRBACData(ctx)
	case "vehicle_accessory":
		return true, s.handleReloadVehicleAccessory(ctx)
	case "vehicle_template_accessory":
		return true, s.handleReloadVehicleTemplateAccessory(ctx)
	default:
		return false, false
	}
}

// handleReloadAll mirrors the `reload all` sub-table (cs_reload.cpp:62-73):
// `reload all` runs everything; `reload all <group>` runs one group.
func (s *session) handleReloadAll(ctx context.Context, args []string) bool {
	if len(args) == 0 {
		if !s.commandAllowed(ctx, permissionCommandReloadAll) {
			return false
		}
		// C++ HandleReloadAllCommand order (cs_reload.cpp:183-211):
		// skill_fishing_base_level runs BEFORE the groups.
		s.runReloadArms(ctx, "skill_fishing_base_level")
		for _, g := range []string{"achievement", "area", "loot", "npc", "quest", "spell", "item", "gossips", "locales"} {
			s.runReloadAllGroup(ctx, g)
		}
		s.runReloadArms(ctx, "access_requirement", "mail_level_reward",
			"reserved_name", "trinity_string", "game_tele", "creature_movement_override",
			"creature_summon_groups")
		s.handleReloadVehicleAccessoryQuiet(ctx)
		s.handleReloadVehicleTemplateAccessoryQuiet(ctx)
		s.runReloadArms(ctx, "autobroadcast", "battleground_template")
		return true
	}
	// Group dispatch follows the same Trinity prefix rule as the flat
	// arms: exact wins, one prefix match executes, several print the
	// ambiguous list. The group order is the C++ all-sub-table order
	// (previously a Go map iteration made single-letter tokens like "s"
	// resolve nondeterministically between scripts and spell).
	sub := strings.ToLower(args[0])
	var matches []string
	for _, name := range reloadAllGroupOrder {
		if strings.HasPrefix(name, sub) {
			matches = append(matches, name)
		}
	}
	if len(matches) > 1 {
		s.sendSysMessage(fmt.Sprintf("Subcommand '%s' of command '.reload all' is ambiguous, please use one of the following:", sub))
		for _, name := range matches {
			s.sendSysMessage("  " + name)
		}
		return true
	}
	if len(matches) == 1 {
		if !s.commandAllowed(ctx, reloadAllGroups[matches[0]].perm) {
			return false
		}
		return s.runReloadAllGroup(ctx, matches[0])
	}
	return false
}

// reloadAllGroupOrder is the C++ reloadAllCommandTable order.
var reloadAllGroupOrder = []string{"achievement", "area", "gossips", "item", "locales", "loot", "npc", "quest", "scripts", "spell"}

// runReloadAllGroup runs one all-group's member arms quietly plus its extra
// message (the C++ handlers call the inner commands directly, bypassing
// their individual RBAC checks). probes are extra world-DB tables the C++
// group reloads through handlers with no command row (locales group only).
func (s *session) runReloadAllGroup(ctx context.Context, name string) bool {
	g, ok := reloadAllGroups[name]
	if !ok {
		return false
	}
	s.runReloadArms(ctx, g.arms...)
	for _, table := range g.probes {
		s.runReloadArm(ctx, reloadArm{store: reloadStoreWorld, table: table}, true)
	}
	if g.extra != "" {
		s.server.sendGlobalGMMessage(ctx, g.extra)
	}
	return true
}

// handleReloadCreatureTemplate mirrors HandleReloadCreatureTemplateCommand
// (cs_reload.cpp:422): entry args are verified in creature_template, then
// the server's creatureStatsCache is dropped. Empty args return false
// silently (cs_reload.cpp:425); missing entries print LANG 817 and the arm
// still returns true.
func (s *session) handleReloadCreatureTemplate(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadCreatureTemplate) {
		return false
	}
	if len(args) == 0 {
		return false
	}
	wdb := s.server.WorldStore.DB
	for _, tok := range args {
		// C++ tokenizes on space and parses each token with
		// Trinity::StringTo<uint32> (cs_reload.cpp:427): a parse failure
		// yields 0 (not skipped), and entry 0 flows to the template query
		// below, which reports LANG 817.
		// std::from_chars unsigned base-10 (StringConvert.h:45-70, the
		// default base of Trinity::StringTo<uint32>): no leading '+',
		// a leading '-' wraps modulo 2^32.
		var entry uint64
		switch {
		case strings.HasPrefix(tok, "-"):
			if m, merr := strconv.ParseUint(tok[1:], 10, 32); merr == nil {
				entry = uint64(-uint32(m))
			}
		case strings.HasPrefix(tok, "+"):
			entry = 0
		default:
			if v, err := strconv.ParseUint(tok, 10, 32); err == nil {
				entry = v
			}
		}
		var one int
		if wdb == nil || wdb.QueryRowContext(ctx, "SELECT 1 FROM creature_template WHERE entry = ?", uint32(entry)).Scan(&one) != nil {
			s.sendSysMessage(fmt.Sprintf("Creature template (Entry: %d) not found.", entry)) // LANG_COMMAND_CREATURETEMPLATE_NOTFOUND 817
			continue
		}
	}
	s.server.statsMu.Lock()
	s.server.creatureStatsCache = nil
	s.server.statsMu.Unlock()
	s.server.sendGlobalGMMessage(ctx, "Creature template reloaded.")
	return true
}

// handleReloadConfig is documented-blocked (cs_reload.cpp:331): the server
// does not retain the config file path, so live worldserver.conf re-read
// has no bridge.
func (s *session) handleReloadConfig(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadConfig) {
		return false
	}
	s.sendSysMessage("Reload of world config is not supported by this server (config path not retained).")
	return true
}

// handleReloadGMTickets mirrors HandleReloadGMTicketsCommand
// (cs_reload.cpp:177): silent, like the C++ arm.
func (s *session) handleReloadGMTickets(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadGmTickets) {
		return false
	}
	var db *sql.DB
	if s.server.CharactersStore != nil {
		db = s.server.CharactersStore.DB
	}
	if db != nil {
		var one int
		_ = db.QueryRowContext(ctx, "SELECT 1 FROM gm_ticket LIMIT 1").Scan(&one)
	}
	return true
}

// handleReloadRBACData mirrors HandleReloadRBACCommand (cs_reload.cpp:1180):
// the definitions are dropped and the next permission check reads them again
// (AccountMgr::LoadRBAC, World::ReloadRBAC); account rows are read on demand.
func (s *session) handleReloadRBACData(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadRbac) {
		return false
	}
	if s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
		rbacDefinitionCache.Delete(s.server.AuthStore.DB)
	}
	rbacChanges.Add(1)
	s.server.sendGlobalGMMessage(ctx, "RBAC data reloaded.")
	return true
}

// handleReloadVehicleAccessory mirrors HandleReloadVehicleAccessoryCommand
// (cs_reload.cpp:1162): native, via the Go template loader.
func (s *session) handleReloadVehicleAccessory(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadVehicleAccesory) {
		return false
	}
	s.handleReloadVehicleAccessoryQuiet(ctx)
	s.server.sendGlobalGMMessage(ctx, "Vehicle accessories reloaded.")
	return true
}

func (s *session) handleReloadVehicleAccessoryQuiet(ctx context.Context) {
	if s.server != nil {
		s.server.vehicleMu.Lock()
		s.server.vehicleAccessories = nil
		s.server.vehicleMu.Unlock()
		s.server.loadVehicleAccessories(ctx)
	}
}

// handleReloadVehicleTemplateAccessory mirrors
// HandleReloadVehicleTemplateAccessoryCommand (cs_reload.cpp:1170): native.
func (s *session) handleReloadVehicleTemplateAccessory(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandReloadVehicleTemplateAccessory) {
		return false
	}
	s.handleReloadVehicleTemplateAccessoryQuiet(ctx)
	s.server.sendGlobalGMMessage(ctx, "Vehicle template accessories reloaded.")
	return true
}

func (s *session) handleReloadVehicleTemplateAccessoryQuiet(ctx context.Context) {
	if s.server != nil {
		s.server.vehicleMu.Lock()
		s.server.vehicleSeatAddons = nil
		s.server.vehicleMu.Unlock()
		s.server.loadVehicleSeatAddons(ctx)
	}
}
