-- Wintergrasp queue NPCs (Dalaran battle-magi) — Lua port of
-- npc_wg_queueAI in
-- src/server/scripts/Northrend/zone_wintergrasp.cpp (lines 264-350).
-- Entries (wowhead, no C++ NPC_ constant exists for these — the
-- cthun/telestra wowhead-only precedent, never guessed): 32169
-- "Arcanist Braedin" <Wintergrasp Battle-Mage> and 32170
-- "Magister Surdiel" <Wintergrasp Battle-Mage>, the Dalaran
-- Alliance/Horde pair (sequential ids, both list Frost Armor as
-- their ability, both attested as the Dalaran Wintergrasp
-- battlemasters); plus three verified capital-city
-- Wintergrasp Battle-Mages, all sharing this one AI: 35600
-- "Arcanist Laniria" (Ironforge, wowhead <Wintergrasp
-- Battle-Mage>), 35601 "Arcanist Nazalia" (Exodar, wowhead
-- <Wintergrasp Battle-Mage>) and 35602 "Magister Savarin"
-- (Orgrimmar, WotLK DB <Wintergrasp Battle-Mage>); plus
-- the Shattrath pair 35596 "Arcanist Iramhir" (wowpedia
-- <Wintergrasp Battle-Mage>, Lower City, Frost Armor ability)
-- and 35597 "Magistrix Aldessia" (Shattrath Horde
-- battlemaster group, sequential pair with Iramhir; both
-- entries from the 2010 entry-ID changelog) and 35611
-- "Magistrix Erembria" (Undercity battlemaster group, same
-- changelog); plus 35598 "Arcanist Paharin" (Stormwind),
-- 35599 "Arcanist Dulial" (Darnassus), 35603 "Magister
-- Dalhyr" (Thunder Bluff) and 35612 "Magistrix Caradess"
-- (Silvermoon) — all wowhead <Wintergrasp Battle-Mage>
-- pages, ids taken from the page URLs. The full set is
-- now registered: 32169/32170 + 35596-35603 + 35611/35612.
local NPC_WG_QUEUE_ALLIANCE = 32169
local NPC_WG_QUEUE_HORDE = 32170
local NPC_WG_QUEUE_IRONFORGE = 35600
local NPC_WG_QUEUE_EXODAR = 35601
local NPC_WG_QUEUE_ORGRIMMAR = 35602
local NPC_WG_QUEUE_SHATTRATH_A = 35596
local NPC_WG_QUEUE_SHATTRATH_H = 35597
local NPC_WG_QUEUE_UNDERCITY = 35611
local NPC_WG_QUEUE_STORMWIND = 35598
local NPC_WG_QUEUE_DARNASSUS = 35599
local NPC_WG_QUEUE_THUNDERBLUFF = 35603
local NPC_WG_QUEUE_SILVERMOON = 35612

local SPELL_FROST_ARMOR = 12544

local WG_NPCQUEUE_TEXTOPTION_JOIN = 20077
local WG_QUEUE_WINDOW = 15 * 60
local WG_TEXTS_HORDE = {peace = 14775, queue = 14790, war = 14777}
local WG_TEXTS_ALLIANCE = {peace = 14782, queue = 14791, war = 14781}

-- GUID-keyed CreateLuaEvent timers (C++ Reset seeds the timer at
-- 0; spawn/reset-started here with cancel-first idempotence —
-- the cthun precedent — since a battle-mage's Reset is the
-- schedule point).
local timers = {}

local function cancelTimers(guid)
    local per = timers[guid]
    if per then
        for _, id in pairs(per) do
            RemoveEventById(id)
        end
        timers[guid] = nil
    end
end

local function schedule(guid, key, delay, fn)
    local per = timers[guid]
    if not per then
        per = {}
        timers[guid] = per
    end
    if per[key] then
        RemoveEventById(per[key])
    end
    per[key] = CreateLuaEvent(fn, delay, 0)
end

-- C++ UpdateAI: DoCast(me, SPELL_FROST_ARMOR) at 0s, then every
-- 180s. Ungated in C++ (no combat check; DoMeleeAttackIfReady
-- after it is engine-driven and not modeled). The seed casts
-- immediately, matching the C++ 0s first tick, and the tick
-- re-arms at 180s.
local function frostArmorTick(creature, guid)
    creature:CastSpell(creature, SPELL_FROST_ARMOR)
    schedule(guid, "frost", 180000, function()
        frostArmorTick(creature, guid)
    end)
end

local function wgQueueSeed(event, creature)
    local guid = creature:GetGUIDLow()
    cancelTimers(guid)
    frostArmorTick(creature, guid)
end

local function wgQueueCancel(event, creature)
    cancelTimers(creature:GetGUIDLow())
end

for _, entry in ipairs({NPC_WG_QUEUE_ALLIANCE, NPC_WG_QUEUE_HORDE, NPC_WG_QUEUE_IRONFORGE, NPC_WG_QUEUE_EXODAR, NPC_WG_QUEUE_ORGRIMMAR, NPC_WG_QUEUE_SHATTRATH_A, NPC_WG_QUEUE_SHATTRATH_H, NPC_WG_QUEUE_UNDERCITY, NPC_WG_QUEUE_STORMWIND, NPC_WG_QUEUE_DARNASSUS, NPC_WG_QUEUE_THUNDERBLUFF, NPC_WG_QUEUE_SILVERMOON}) do
    RegisterCreatureEvent(entry, 5, wgQueueSeed)
    RegisterCreatureEvent(entry, 23, wgQueueSeed)
    RegisterCreatureEvent(entry, 4, wgQueueCancel)
end

-- C++ OnGossipHello: the join option shows in wartime and in the
-- last 15 minutes before a battle; the text depends on the owner.
local function wgQueueHello(event, player, creature)
    player:GossipAddQuests(creature)
    local war, timer = player:GetWGBattleTimer()
    local texts = player:GetWGDefenderTeam() == 1 and WG_TEXTS_HORDE or WG_TEXTS_ALLIANCE
    if not war then
        player:SendWGQueueTimer()
    end
    if war or timer < WG_QUEUE_WINDOW then
        player:GossipMenuAddItem(0, player:GetTrinityString(WG_NPCQUEUE_TEXTOPTION_JOIN), 1, 1000)
    end
    player:GossipSendMenu(war and texts.war or timer < WG_QUEUE_WINDOW and texts.queue or texts.peace, creature)
end

-- C++ OnGossipSelect: war invitation in wartime, queue invitation in the last 15 minutes.
local function wgQueueSelect(event, player, creature)
    player:GossipComplete()
    player:InviteToWG()
end

for _, entry in ipairs({NPC_WG_QUEUE_ALLIANCE, NPC_WG_QUEUE_HORDE, NPC_WG_QUEUE_IRONFORGE, NPC_WG_QUEUE_EXODAR, NPC_WG_QUEUE_ORGRIMMAR, NPC_WG_QUEUE_SHATTRATH_A, NPC_WG_QUEUE_SHATTRATH_H, NPC_WG_QUEUE_UNDERCITY, NPC_WG_QUEUE_STORMWIND, NPC_WG_QUEUE_DARNASSUS, NPC_WG_QUEUE_THUNDERBLUFF, NPC_WG_QUEUE_SILVERMOON}) do
    RegisterCreatureGossipEvent(entry, 1, wgQueueHello)
    RegisterCreatureGossipEvent(entry, 2, wgQueueSelect)
end
