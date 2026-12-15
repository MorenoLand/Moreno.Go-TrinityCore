-- Faction Champions (Trial of the Crusader) — defensive self-buff timer arms
-- ported from
-- src/server/scripts/Northrend/CrusadersColiseum/TrialOfTheCrusader/boss_faction_champions.cpp
-- Each champion's CreatureScript struct (npc_toc_druid, npc_toc_paladin,
-- npc_toc_shadow_priest, npc_toc_mage, npc_toc_hunter, npc_toc_boomkin,
-- npc_toc_warrior, npc_toc_dk, npc_toc_rogue, npc_toc_retro_paladin) runs
-- an EventMap; the defensive self-buff case arm is modeled here per
-- champion, plus the victim-gated and EnemiesInRange count-gated
-- rotation arms for hunter / dk / rogue (see below) — the rest of
-- each champion's rotation is unported (single-arm territory). Creature entries from trial_of_the_crusader.h NPC_ALLIANCE_*
-- / NPC_HORDE_* (lines 180-208).
-- C++ arm shape (e.g. npc_toc_druid EVENT_HEAL_BARKSKIN :816):
--   case EVENT_HEAL_BARKSKIN:
--       if (HealthBelowPct(30))
--       { DoCast(me, SPELL_BARKSKIN); events.RescheduleEvent(EVENT_HEAL_BARKSKIN, 60s); }
--       else events.RescheduleEvent(EVENT_HEAL_BARKSKIN, 3s);
--       return;
-- The check runs at timer-fire time on CURRENT health (post-damage);
-- HealthBelowPct is integer strict-< (Unit.h: HealthBelowPct(N) =
-- GetHealth() < CountPctFromMaxHealth(N), floor). Timers are armed at
-- C++ Reset with an initial randtime and only pump while the EventMap
-- ticks in combat — modeled by arming on enter combat (event 1) and
-- canceling on events 2/4/23 (gargolmar precedent). C++ reschedules are
-- modeled by re-arming the same timer key with the cast-cooldown delay
-- after a cast, or the short check delay otherwise.
-- All casts are DoCast default (triggered=false) self-casts.
-- Unmodeled (no bridges or out of single-arm scope — documented, not wired):
-- - The rest of each champion's rotation (DoSelectLowestHpFriendly
--   heals, SelectTarget random-player DPS arms, the remaining
--   EnemiesInRange call sites) is unported. npc_toc_warrior
--   EVENT_SHATTERING_THROW (:1676, init 20-40s) is PORTED below
--   (strip 212) on the handler-creature HasAuraWithMechanic bridge
--   (lua_creature_events.go:2510). boss_faction_championsAI::UpdateThreat
--   (:611) is PORTED below for AI_RANGED/AI_HEALER entries via
--   GetAITargets + ModifyThreatByPercent(-100) + AddThreat, and for
--   AI_MELEE entries via the full distance/armor formula (victim
--   armor reads player:GetArmor, lua_player.go).
-- - boss_faction_championsAI base: EVENT_THREAT 5s,
--   UpdateThreat/UpdatePower, heroic EVENT_REMOVE_CC 5s + RemoveCC
--   (PORTED 2026-10-25 on the new HasBreakableByDamageCrowdControlAura /
--   RemoveAurasByType bridges, engine/world/lua_creature_events.go),
--   JustEngagedWith: DoCast(me, SPELL_ANTI_AOE 68595, true)
--   (:646) + SetCombatPulseDelay(5) (:647) + DoZoneInCombat (:649) are
--   PORTED 2026-10-23 in C++ arm order (the old "no bridges" claim was
--   stale — triggered CastSpell and the SetCombatPulseDelay bridge at
--   engine/world/lua_creature_events.go:4123 are both live); :648
--   setActive(true) has no bridge; the :650-651 SetData(2, IN_PROGRESS)
--   -> summons.DoZoneInCombat() leg is PORTED 2026-11-07 via the
--   shared instanceData counter (championEncounterStart below;
--   summons.DoZoneInCombat needs no relay — every champion zones
--   itself in combat on engage). AttackStart model, boundary —
--   instance/threat-motion model absent.
-- - EVENT_HEAL_HAND_OF_PROTECTION / EVENT_DPS_HAND_OF_PROTECTION
--   (cross-target DoCast(target, ...) friendly-select arms — random-friend
--   bridge; out of the single defensive-arm scope).
-- - npc_toc_shaman / npc_toc_priest / npc_toc_warlock /
--   npc_toc_enh_shaman / pets (npc_toc_pet_warlock, npc_toc_pet_hunter)
--   have no HealthBelowPct arms — not modeled.
-- - The ToC instance controller (DATA_FACTION_CRUSADERS / champion
--   spawning, SetData 2 arms) — the SetData(2, IN_PROGRESS/DONE/FAIL)
--   counter machine is PORTED 2026-11-07 via the shared instanceData
--   table (instance_trial_of_the_crusader.lua + the champion* helpers
--   below); the controller struct (:367-578) has no UpdateAI override
--   at all (SetData-only), so there is no cast gate to port there.
--   The champion-summon side (SelectChampions :394-461 /
--   SummonChampions :464-503) is PORTED 2026-11-07 in the controller
--   section below (tick 410 U1): the controller's own ev23 Reset is
--   the SetData(0, team) twin (fires synchronously inside Fordring's
--   SummonCreature call) and a 3s timer is the SetData(1) twin.
--   SetImmuneToPC(false) has no bridge (default-false no-op leg);
--   SetOrientation(0/3) has no bridge (jump leaves facing untouched).
-- - CASTING gates: base UpdateAI :713 has no HasUnitState hit, so
--   the EVENT_THREAT / EVENT_REMOVE_CC pumps (powerCheck /
--   removeCCCheck) stay ungated, exactly as in C++; the derived
--   pre-loop gates are PORTED above on defensiveCheck /
--   victimCheck / countCheck / shoutTick (500ms IsCasting defer).

local SPELL_DIVINE_SHIELD = 66010
local SPELL_FORBEARANCE = 25771
local SPELL_DISPERSION = 65544
local SPELL_ICE_BLOCK = 65802
local SPELL_DETERRENCE = 65871
local SPELL_RETALIATION = 65932
local SPELL_ICEBOUND_FORTITUDE = 66023
local SPELL_CLOAK = 65961
local SPELL_ANTI_AOE = 68595 -- boss_faction_champions.cpp:42 (JustEngagedWith :646 DoCast(me, ..., true))

local DATA_FACTION_CRUSADERS = 2 -- trial_of_the_crusader.h:34
local DATA_ANUBARAK = 5 -- trial_of_the_crusader.h:37
local BOSS_STATE_NOT_STARTED = 0
local BOSS_STATE_IN_PROGRESS = 1
local BOSS_STATE_FAIL = 2
local BOSS_STATE_DONE = 3
local DATA_FORDRING = 12 -- trial_of_the_crusader.h:46
local ENTRY_FORDRING = 34996 -- trial_of_the_crusader.h:156 NPC_TIRION_FORDRING
local ACTION_CHAMPIONS_DEFEATED = 13 -- trial_of_the_crusader.h:110
local ACTION_FACTION_WIPE = 25 -- trial_of_the_crusader.h:122

-- Fordring relay (tick 406 U2): GetInstanceCreature + creature:DoAction(n)
-- are bridged; DoAction fires ev38 on the target.
local function sendToFordring(creature, action)
    local fordring = creature:GetInstanceCreature(DATA_FORDRING)
    if fordring == nil then fordring = creature:FindNearestCreature(ENTRY_FORDRING, 200) end
    if fordring ~= nil then fordring:DoAction(action) end
end

-- Faction-champions controller SetData(2, ...) machine, shared by all
-- seven champion files via the instance_trial_of_the_crusader.lua
-- instanceData table (map 649). Canonical copy; the six npc_toc_*
-- files carry compact twins of these three helpers (each Lua file
-- loads in its own state, so they cannot call these directly).
-- C++ controller SetData(2, IN_PROGRESS) (boss_faction_champions.cpp:
-- 535-545): reset the counters + SetBossState IN_PROGRESS, once per
-- pull (gated on !_inProgress in C++; the boss-state guard below is
-- the Lua twin). The instance IN_PROGRESS leg also zeroes the
-- Resilience timer (instance_trial_of_the_crusader.cpp:197-199).
-- The summons.DoZoneInCombat() leg needs no relay: every champion
-- zones itself in combat on engage (:649, already ported).
local function championEncounterStart(creature)
    if creature:GetBossState(DATA_FACTION_CRUSADERS) == BOSS_STATE_IN_PROGRESS then
        return
    end
    local mapObj = creature:GetMap()
    if mapObj == nil then
        return
    end
    local data = mapObj:GetInstanceData()
    if data == nil then
        return
    end
    data.championsKilled = 0
    data.championsFailed = 0
    -- SelectChampions (boss_faction_champions.cpp:395-461): 4 healers
    -- minus 2 (10-man) / 1 (25-man), others 6 + replacements minus 4
    -- erased (10-man only) -> 6 champions on 10-man, 10 on 25-man.
    -- Is25ManRaid is live (lua_creature_events.go:3783). Summon-failure
    -- edge: C++ counts only successful summons; the difficulty total
    -- is the intended count (documented deviation).
    data.championsTotal = creature:Is25ManRaid() and 10 or 6
    data.championsInProgress = true
    data.resilienceTimer = 0
    creature:SetBossState(DATA_FACTION_CRUSADERS, BOSS_STATE_IN_PROGRESS)
end

-- C++ controller SetData(2, DONE) (boss_faction_champions.cpp:546-556):
-- _championsKilled++; 1st kill -> instance SetData(DATA_FACTION_
-- CRUSADERS, 0), i.e. ResilienceWillFixItTimer = 60s +
-- CrusadersSpecialState = true (instance :437-440); at total ->
-- SetBossState DONE (instance :553) + summons.DespawnAll /
-- controller DespawnOrUnsummon (:554-555, stay out — no cross-AI
-- despawn model). Instance DONE legs (instance :207-216): achievement
-- criteria :208-210, chest respawn :211 + flag-clear :212-213, fordring
-- DoAction(ACTION_CHAMPIONS_DEFEATED 13) :214-215, EventStage :216.
-- The fordring relay is PORTED below (sendToFordring, tick 406 U2);
-- the achievement criteria + chest legs stay out (no
-- achievement/GO bridges); resilienceInMinute records the timer read
-- for them.
local function championCountDeath(creature)
    local mapObj = creature:GetMap()
    if mapObj == nil then
        return
    end
    local data = mapObj:GetInstanceData()
    if data == nil then
        return
    end
    local killed = (data.championsKilled or 0) + 1
    data.championsKilled = killed
    if killed == 1 then
        data.resilienceTimer = 60000
        data.crusadersSpecial = true
    elseif killed >= (data.championsTotal or 6) then
        if (data.resilienceTimer or 0) > 0 then
            data.resilienceInMinute = true
        end
        data.championsInProgress = false
        creature:SetBossState(DATA_FACTION_CRUSADERS, BOSS_STATE_DONE)
        sendToFordring(creature, ACTION_CHAMPIONS_DEFEATED) -- instance :214-215
    end
end

-- C++ controller SetData(2, FAIL) (boss_faction_champions.cpp:526-534)
-- via JustReachedHome (:596-600): _championsFailed++; FAIL when
-- failed+killed >= total (SetBossState FAIL :530 + summons.DespawnAll
-- / controller DespawnOrUnsummon :531-532, stay out — no cross-AI
-- despawn model). Go has no reached-home event; ev2
-- (leave combat, evade start) is the closest signal — ev2 fires
-- only on the evade path (creaturemotion.go triggerCreatureEvade),
-- never on death, so a death cannot double-count as a fail; it fires
-- earlier than C++ if a champion re-engages mid-evade (documented
-- approximation). Instance FAIL legs (instance :202-206):
-- CrusadersSpecialState = false :203 + fordring DoAction(
-- ACTION_FACTION_WIPE 25) :204-205. The fordring relay is PORTED below
-- (sendToFordring, tick 406 U2) with the heroic TrialCounter decrement
-- (instance :303-305, shared instanceData trialCounter, default 50,
-- floor 0; the world-state broadcast + Anub'arak-at-zero legs stay
-- out). Guard: C++ cannot re-fire FAIL (summons + controller are
-- despawned at :531-532), but Lua has no despawn, so repeated evades
-- would re-fire the relay + decrement — the ~= FAIL / ~= DONE guard
-- (beasts precedent) fires the transition once only.
local function championCountFail(creature)
    local mapObj = creature:GetMap()
    if mapObj == nil then
        return
    end
    local data = mapObj:GetInstanceData()
    if data == nil then
        return
    end
    local failed = (data.championsFailed or 0) + 1
    data.championsFailed = failed
    if failed + (data.championsKilled or 0) >= (data.championsTotal or 6) then
        data.crusadersSpecial = false
        data.championsInProgress = false
        local state = creature:GetBossState(DATA_FACTION_CRUSADERS)
        if state ~= BOSS_STATE_FAIL and state ~= BOSS_STATE_DONE then
            creature:SetBossState(DATA_FACTION_CRUSADERS, BOSS_STATE_FAIL)
            sendToFordring(creature, ACTION_FACTION_WIPE) -- instance :204-205
            if creature:IsHeroic() then
                local c = (data.trialCounter or 50) - 1
                if c < 0 then c = 0 end
                data.trialCounter = c
                -- TrialCounter == 0 -> despawn Anub'arak (instance :313-317).
                if c == 0 then
                    local anubarak = creature:GetInstanceCreature(DATA_ANUBARAK)
                    if anubarak then
                        anubarak:DespawnOrUnsummon()
                    end
                end
            end
        end
    end
end
local SPELL_CALL_PET = 67777 -- boss_faction_champions.cpp:130 (hunter JustEngagedWith :1438)
local SPELL_SEAL_OF_COMMAND = 66004 -- boss_faction_champions.cpp:185 (retro paladin JustEngagedWith :2071)
local SPELL_WING_CLIP = 66207 -- boss_faction_champions.cpp:128 (npc_toc_hunter)
local SPELL_FROST_TRAP = 65880 -- boss_faction_champions.cpp:125 (npc_toc_hunter)
local SPELL_DISENGAGE = 65869 -- boss_faction_champions.cpp:123 (npc_toc_hunter)
local SPELL_DEATH_GRIP = 66017 -- boss_faction_champions.cpp:156 (npc_toc_dk)
local SPELL_BLADE_FLURRY = 65956 -- boss_faction_champions.cpp:167 (npc_toc_rogue)
local SPELL_SHADOWSTEP = 66178 -- boss_faction_champions.cpp:168 (npc_toc_rogue)
local SPELL_PSYCHIC_SCREAM = 65543 -- boss_faction_champions.cpp:83 (npc_toc_shadow_priest)
local SPELL_ARCANE_EXPLOSION = 65800 -- boss_faction_champions.cpp:112 (npc_toc_mage)
local SPELL_BLINK = 65793 -- boss_faction_champions.cpp:113 (npc_toc_mage)
local SPELL_FROST_NOVA = 65792 -- boss_faction_champions.cpp:115 (npc_toc_mage)
local SPELL_FAN_OF_KNIVES = 65955 -- boss_faction_champions.cpp:164 (npc_toc_rogue)
local SPELL_DIVINE_STORM = 66006 -- boss_faction_champions.cpp:181 (npc_toc_retro_paladin)
local SPELL_INTIMIDATING_SHOUT = 65930 -- boss_faction_champions.cpp:144 (npc_toc_warrior)
local SPELL_SHATTERING_THROW = 65940 -- boss_faction_champions.cpp:150 (npc_toc_warrior)
-- 1 << MECHANIC_IMMUNE_SHIELD (29), SharedDefines.h:1386.
local MECHANIC_IMMUNE_SHIELD_MASK = 536870912

-- cfg: pct threshold, spell self-cast id, forbearance flag (optional,
-- blocks the cast and falls back to the short check like C++),
-- initMin/initMax (ms, C++ Reset initial schedule), checkDelay (ms,
-- reschedule when NOT below threshold), castDelay (ms, cooldown
-- reschedule after a cast).
local function cfg(pct, spell, initMin, initMax, checkDelay, castDelay, forbearance)
    return {
        pct = pct, spell = spell,
        initMin = initMin, initMax = initMax,
        checkDelay = checkDelay, castDelay = castDelay,
        forbearance = forbearance,
    }
end

local PALADIN_SHIELD = cfg(30, SPELL_DIVINE_SHIELD, 20000, 20000, 5000, 300000, SPELL_FORBEARANCE)
local SHADOW_DISPERSION = cfg(40, SPELL_DISPERSION, 20000, 40000, 5000, 180000)
local MAGE_ICE_BLOCK = cfg(30, SPELL_ICE_BLOCK, 10000, 20000, 5000, 300000)
local HUNTER_DETERRENCE = cfg(30, SPELL_DETERRENCE, 10000, 20000, 10000, 150000)
local WARRIOR_RETALIATION = cfg(50, SPELL_RETALIATION, 5000, 20000, 5000, 300000)
local DK_ICEBOUND = cfg(50, SPELL_ICEBOUND_FORTITUDE, 25000, 35000, 5000, 60000)
local ROGUE_CLOAK = cfg(50, SPELL_CLOAK, 20000, 30000, 5000, 90000)
local RETRO_PALADIN_SHIELD = cfg(30, SPELL_DIVINE_SHIELD, 20000, 30000, 5000, 300000, SPELL_FORBEARANCE)

-- trial_of_the_crusader.h:180-208 NPC_ALLIANCE_* / NPC_HORDE_* entries.
-- NOTE: npc_toc_druid (restoration 34469/34459) and npc_toc_boomkin
-- (balance 34460/34451) are ported separately in
-- lua_scripts/northrend/npc_toc_druid.lua and npc_toc_boomkin.lua —
-- not registered here.
-- npc_toc_paladin (holy): 34465 / 34445.
-- npc_toc_shadow_priest: 34473 / 34441.
-- npc_toc_mage: 34468 / 34449.
-- npc_toc_hunter: 34467 / 34448.
-- npc_toc_warrior: 34475 / 34453.
-- npc_toc_dk: 34461 / 34458.
-- npc_toc_rogue: 34472 / 34454.
-- npc_toc_retro_paladin (retribution): 34471 / 34456.
local CHAMPIONS = {
    [34465] = PALADIN_SHIELD,
    [34445] = PALADIN_SHIELD,
    [34473] = SHADOW_DISPERSION,
    [34441] = SHADOW_DISPERSION,
    [34468] = MAGE_ICE_BLOCK,
    [34449] = MAGE_ICE_BLOCK,
    [34467] = HUNTER_DETERRENCE,
    [34448] = HUNTER_DETERRENCE,
    [34475] = WARRIOR_RETALIATION,
    [34453] = WARRIOR_RETALIATION,
    [34461] = DK_ICEBOUND,
    [34458] = DK_ICEBOUND,
    [34472] = ROGUE_CLOAK,
    [34454] = ROGUE_CLOAK,
    [34471] = RETRO_PALADIN_SHIELD,
    [34456] = RETRO_PALADIN_SHIELD,
}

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
    per[key] = CreateLuaEvent(fn, delay)
end

-- C++ defensive case arm at timer-fire time: HealthBelowPct(pct) on
-- current health (integer strict-<, Unit.h); below threshold (and no
-- forbearance where C++ gates on it) -> self-cast + long cooldown
-- reschedule; else short check reschedule.
-- Derived-struct UpdateAI pre-loop CASTING gate (paladin :971,
-- shadow :1164, mage :1349, hunter :1449, warrior :1641, dk :1740,
-- rogue :1839, retro :2082; base UpdateAI :713 runs first, ungated):
-- while casting the derived event is not consumed, so the Lua pump
-- defers 500ms (mal_ganis idiom) and re-checks at the deferred fire.
local function defensiveCheck(creature, guid, championCfg)
    if creature:IsCasting() then
        schedule(guid, "def", 500, function()
            defensiveCheck(creature, guid, championCfg)
        end)
        return
    end
    local maxHealth = creature:GetMaxHealth()
    local fire = maxHealth > 0
        and creature:GetHealth() < math.floor(maxHealth * championCfg.pct / 100)
        and (championCfg.forbearance == nil or not creature:HasAura(championCfg.forbearance))
    if fire then
        creature:CastSpell(creature, championCfg.spell)
        schedule(guid, "def", championCfg.castDelay, function()
            defensiveCheck(creature, guid, championCfg)
        end)
    else
        schedule(guid, "def", championCfg.checkDelay, function()
            defensiveCheck(creature, guid, championCfg)
        end)
    end
end

-- C++ boss_faction_championsAI::UpdatePower (:621-624) on EVENT_THREAT
-- (:721-724, Reset init 5s at :591, then 4s repeats): if the power type
-- is MANA, ModifyPower(MANA, maxMana / 3) (integer division). The
-- UpdateThreat leg of the same event is PORTED below for
-- AI_RANGED/AI_HEALER entries (threatCheck) and AI_MELEE entries
-- (meleeThreatCheck), C++ order: power then threat.
-- GetPowerType reads the enter-combat snapshot
-- (object.go fallback); the type never changes in combat for these
-- champions (SetPowerType only on rogue Reset), so the snapshot is
-- exact; GetMaxPower(0) is the live typed read
-- (lua_creature_events.go:3067) and ModifyPower the live clamped write
-- (:3092).
-- C++ boss_faction_championsAI::UpdateThreat (:611-619) on EVENT_THREAT
-- (:721-724, UpdatePower first, UpdateThreat second): per threat-list
-- ref, player victims only get ScaleThreat(0) then AddThreat(1000000 *
-- CalculateThreat). For AI_RANGED/AI_HEALER, dist_mod = 1 and
-- armor_mod = 0, so the amount is 1000000 * 30000 / (health + 1) with
-- no distance or armor read. Lowered via GetAITargets (the bridged
-- threat list) + per-victim ModifyThreatByPercent(-100) (ScaleThreat
-- x0) + AddThreat, in C++ per-victim order; creature entries are left
-- untouched, as in C++ (no IsDead filter in C++ either). Pet
-- champions stay out (no Lua file covers the pet champions).
-- For AI_MELEE, CalculateThreat (:603-609) is full-form:
-- dist_mod = 15 / (15 + GetDistance2d), armor_mod = victim armor /
-- 16635, eh = (health + 1) * (1 + armor_mod), amount = 1000000 *
-- dist_mod * 30000 / eh; victim armor reads player:GetArmor()
-- (lua_player.go, Player::UpdateArmor result).
local RANGED_HEALER = {
    [34465] = true, [34445] = true,
    [34473] = true, [34441] = true,
    [34468] = true, [34449] = true,
    [34467] = true, [34448] = true,
}
local MELEE = {
    [34475] = true, [34453] = true,
    [34461] = true, [34458] = true,
    [34472] = true, [34454] = true,
    [34471] = true, [34456] = true,
}
local function threatCheck(creature)
    for _, victim in ipairs(creature:GetAITargets()) do
        if victim:GetObjectType() == "Player" then
            creature:ModifyThreatByPercent(victim, -100)
            creature:AddThreat(victim, 1000000.0 * (30000.0 / (victim:GetHealth() + 1)))
        end
    end
end

local function meleeThreatCheck(creature)
    for _, victim in ipairs(creature:GetAITargets()) do
        if victim:GetObjectType() == "Player" then
            local dist2d = creature:GetDistance2d(victim) - creature:GetCombatReach() - 1.5
            if dist2d < 0 then dist2d = 0 end -- C++ GetDistance2d clamps at 0 (Object.cpp:1187); player reach 1.5, reach-exact
            local distMod = 15.0 / (15.0 + dist2d)
            local armorMod = victim:GetArmor() / 16635.0
            local eh = (victim:GetHealth() + 1) * (1.0 + armorMod)
            creature:ModifyThreatByPercent(victim, -100)
            creature:AddThreat(victim, 1000000.0 * distMod * 30000.0 / eh)
        end
    end
end

local function powerCheck(creature, guid)
    if creature:GetPowerType() == 0 then
        local maxMana = creature:GetMaxPower(0)
        creature:ModifyPower(math.floor(maxMana / 3), 0)
    end
    if RANGED_HEALER[creature:GetEntry()] then
        threatCheck(creature)
    elseif MELEE[creature:GetEntry()] then
        meleeThreatCheck(creature)
    end
    schedule(guid, "threat", 4000, function()
        powerCheck(creature, guid)
    end)
end

-- Victim-gated rotation arms (per-struct Reset initial schedules, C++
-- case arms): victim arm cfg holds the spell, init range, IsInRange
-- bounds (minRange nil = GetDistance2d < maxRange, reach-subtracted), and the
-- cast/miss reschedule ranges.
local function victimCfg(spell, initMin, initMax, minRange, maxRange, hitMin, hitMax, missMin, missMax)
    return {
        spell = spell, initMin = initMin, initMax = initMax,
        minRange = minRange, maxRange = maxRange,
        hitMin = hitMin, hitMax = hitMax, missMin = missMin, missMax = missMax,
    }
end

-- npc_toc_hunter EVENT_WING_CLIP :1487 (init 10-20s, reschedule
-- 15-25s either way); npc_toc_dk EVENT_DEATH_GRIP :1755 (init
-- 15-25s, cast -> 35s, gate fails -> 3s); npc_toc_rogue
-- EVENT_SHADOWSTEP :1874 (init 20-30s, cast -> 30s, gate fails -> 5s).
local VICTIM_ARMS = {
    [34467] = victimCfg(SPELL_WING_CLIP, 10000, 20000, nil, 6.0, 15000, 25000, 15000, 25000),
    [34448] = victimCfg(SPELL_WING_CLIP, 10000, 20000, nil, 6.0, 15000, 25000, 15000, 25000),
    [34461] = victimCfg(SPELL_DEATH_GRIP, 15000, 25000, 5.0, 30.0, 35000, 35000, 3000, 3000),
    [34458] = victimCfg(SPELL_DEATH_GRIP, 15000, 25000, 5.0, 30.0, 35000, 35000, 3000, 3000),
    [34472] = victimCfg(SPELL_SHADOWSTEP, 20000, 30000, 10.0, 40.0, 30000, 30000, 5000, 5000),
    [34454] = victimCfg(SPELL_SHADOWSTEP, 20000, 30000, 10.0, 40.0, 30000, 30000, 5000, 5000),
}

local function victimCheck(creature, guid, arm)
    if creature:IsCasting() then
        schedule(guid, "victim", 500, function()
            victimCheck(creature, guid, arm)
        end)
        return
    end
    local victim = creature:GetVictim()
    local fire = false
    if victim ~= nil then
        local dist = creature:GetDistance2d(victim)
        local targetReach = 1.5
        if victim:GetObjectType() ~= "Player" then
            targetReach = victim:GetCombatReach()
        end
        if arm.minRange == nil then
            fire = dist - creature:GetCombatReach() - targetReach < arm.maxRange -- Wing Clip: C++ GetDistance2d < 6 (Object.cpp:1187, both reaches); unfiltered victim branches target reach
        else
            -- WorldObject::IsInRange (Object.cpp:1329, is3D=false): 2D
            -- distance against min/max plus both combat reaches, dist
            -- >= min side and dist < max side; ToC victims are players
            -- (1.5 default reach; player surface has no GetCombatReach,
            -- kologarn precedent).
            local sizefactor = creature:GetCombatReach() + 1.5
            fire = dist >= arm.minRange + sizefactor and dist < arm.maxRange + sizefactor
        end
    end
    if fire then
        creature:CastSpell(victim, arm.spell)
        schedule(guid, "victim", math.random(arm.hitMin, arm.hitMax), function()
            victimCheck(creature, guid, arm)
        end)
    else
        schedule(guid, "victim", math.random(arm.missMin, arm.missMax), function()
            victimCheck(creature, guid, arm)
        end)
    end
end

-- EnemiesInRange count arms: C++ iterates the threat list counting
-- victims within 10.0 yd (GetDistance2d, strict <); GetAITargets is
-- the bridged threat list (sorted, same set C++ iterates unsorted),
-- so the count matches unless a dead ref lingers on one side only.
-- npc_toc_hunter EVENT_FROST_TRAP :1479 (init 10-20s, DoCastAOE =
-- self-cast, 30s either way) and EVENT_DISENGAGE :1470 (init
-- 10-20s, self-cast, 30s either way); npc_toc_rogue
-- EVENT_BLADE_FLURRY :1875 (init 10-20s, cast -> 120s, gate fails
-- -> 5s).
local function countCfg(spell, initMin, initMax, hitMin, hitMax, missMin, missMax)
    return {
        spell = spell, initMin = initMin, initMax = initMax,
        hitMin = hitMin, hitMax = hitMax, missMin = missMin, missMax = missMax,
    }
end

local HUNTER_COUNTS = {
    countCfg(SPELL_FROST_TRAP, 10000, 20000, 30000, 30000, 30000, 30000),
    countCfg(SPELL_DISENGAGE, 10000, 20000, 30000, 30000, 30000, 30000),
}
local ROGUE_COUNTS = {
    countCfg(SPELL_BLADE_FLURRY, 10000, 20000, 120000, 120000, 5000, 5000),
    countCfg(SPELL_FAN_OF_KNIVES, 5000, 10000, 10000, 20000, 10000, 20000),
}
local SHADOW_COUNTS = {
    countCfg(SPELL_PSYCHIC_SCREAM, 10000, 30000, 10000, 25000, 10000, 25000),
}
local MAGE_COUNTS = {
    countCfg(SPELL_ARCANE_EXPLOSION, 5000, 15000, 10000, 30000, 10000, 30000),
    countCfg(SPELL_BLINK, 15000, 20000, 10000, 30000, 10000, 30000),
    countCfg(SPELL_FROST_NOVA, 5000, 20000, 25000, 25000, 25000, 25000),
}
local RETRO_COUNTS = {
    countCfg(SPELL_DIVINE_STORM, 10000, 20000, 10000, 20000, 10000, 20000),
}

local COUNT_ARMS = {
    [34467] = HUNTER_COUNTS,
    [34448] = HUNTER_COUNTS,
    [34472] = ROGUE_COUNTS,
    [34454] = ROGUE_COUNTS,
    [34473] = SHADOW_COUNTS,
    [34441] = SHADOW_COUNTS,
    [34468] = MAGE_COUNTS,
    [34449] = MAGE_COUNTS,
    [34471] = RETRO_COUNTS,
    [34456] = RETRO_COUNTS,
}

-- Count twin: C++ GetDistance2d subtracts both reaches (Object.cpp:1187);
-- unfiltered threat pool branches target reach (player 1.5).
local function countCheck(creature, guid, arm)
    if creature:IsCasting() then
        schedule(guid, "count" .. arm.spell, 500, function()
            countCheck(creature, guid, arm)
        end)
        return
    end
    local count = 0
    for _, target in ipairs(creature:GetAITargets()) do
        local targetReach = 1.5
        if target:GetObjectType() ~= "Player" then
            targetReach = target:GetCombatReach()
        end
        if creature:GetDistance2d(target) - creature:GetCombatReach() - targetReach < 10.0 then
            count = count + 1
        end
    end
    if count >= 2 then
        creature:CastSpell(creature, arm.spell)
        schedule(guid, "count" .. arm.spell, math.random(arm.hitMin, arm.hitMax), function()
            countCheck(creature, guid, arm)
        end)
    else
        schedule(guid, "count" .. arm.spell, math.random(arm.missMin, arm.missMax), function()
            countCheck(creature, guid, arm)
        end)
    end
end

-- C++ boss_faction_championsAI::RemoveCC (:628-635) on heroic
-- EVENT_REMOVE_CC (:726-734, Reset init 5s, 2min re-arm after a strip,
-- 3s re-check otherwise; Reset gates on IsHeroic and aiType != AI_PET,
-- and no Lua file covers the pet champions, so the gate here is
-- IsHeroic alone): HasBreakableByDamageCrowdControlAura first, then
-- RemoveAurasByType in C++ order STUN/FEAR/ROOT/PACIFY/CONFUSE.
-- TRANSFORM is in the breakable set but RemoveCC does not strip it.
-- Aura-type numbers are SpellAuraDefines.h (Go spells.go twins).
local AURA_MOD_CONFUSE = 5
local AURA_MOD_FEAR = 7
local AURA_MOD_STUN = 12
local AURA_MOD_PACIFY = 25
local AURA_MOD_ROOT = 26

local function removeCCCheck(creature, guid)
    if creature:HasBreakableByDamageCrowdControlAura() then
        creature:RemoveAurasByType(AURA_MOD_STUN)
        creature:RemoveAurasByType(AURA_MOD_FEAR)
        creature:RemoveAurasByType(AURA_MOD_ROOT)
        creature:RemoveAurasByType(AURA_MOD_PACIFY)
        creature:RemoveAurasByType(AURA_MOD_CONFUSE)
        schedule(guid, "removecc", 120000, function()
            removeCCCheck(creature, guid)
        end)
    else
        schedule(guid, "removecc", 3000, function()
            removeCCCheck(creature, guid)
        end)
    end
end

-- C++ npc_toc_warrior EVENT_INTIMIDATING_SHOUT (:1652-1654): unconditional
-- DoCastAOE (self-cast) 20-25s init, 120s re-arm — NOT count-gated, so it
-- rides its own tick rather than countCheck.
local function shoutTick(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "shout", 500, function()
            shoutTick(creature, guid)
        end)
        return
    end
    creature:CastSpell(creature, SPELL_INTIMIDATING_SHOUT)
    schedule(guid, "shout", 120000, function()
        shoutTick(creature, guid)
    end)
end

-- C++ npc_toc_warrior EVENT_SHATTERING_THROW (:1676-1687): the victim
-- (me->GetVictim()) carrying any aura with the IMMUNE_SHIELD mechanic
-- takes DoCast(target, SPELL_SHATTERING_THROW) and the event re-arms
-- 5min; otherwise it re-arms 3s. 20-40s init. The victim object is a
-- luaPlayer / luaMotionCreature, both carrying HasAuraWithMechanic
-- (lua_player.go:3863 / lua_creature_events.go:2510).
local function shatteringThrowTick(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "shattering", 500, function()
            shatteringThrowTick(creature, guid)
        end)
        return
    end
    local victim = creature:GetVictim()
    if victim and victim:HasAuraWithMechanic(MECHANIC_IMMUNE_SHIELD_MASK) then
        creature:CastSpell(victim, SPELL_SHATTERING_THROW)
        schedule(guid, "shattering", 300000, function()
            shatteringThrowTick(creature, guid)
        end)
        return
    end
    schedule(guid, "shattering", 3000, function()
        shatteringThrowTick(creature, guid)
    end)
end

local function championEnterCombat(event, creature, target)
    local championCfg = CHAMPIONS[creature:GetEntry()]
    if championCfg == nil then
        return
    end
    -- C++ boss_faction_championsAI::JustEngagedWith (:644-651), arm order:
    -- :646 DoCast(me, SPELL_ANTI_AOE, true) — triggered self-cast, PORTED
    -- 2026-10-23 (the old "no bridge" claim was stale — CastSpell triggered
    -- is live); :647 SetCombatPulseDelay(5) — PORTED 2026-10-23 (bridge live
    -- at engine/world/lua_creature_events.go:4123, same twin bpc uses; the
    -- old "no bridge" claim was stale); :648 setActive(true) has no bridge;
    -- :649 DoZoneInCombat() PORTED 2026-10-23 (creature:DoZoneInCombat);
    -- the :650-651 SetData(2, IN_PROGRESS) -> summons.DoZoneInCombat()
    -- machine leg stays out (summons-container relay + instance-script
    -- model absent).
    creature:CastSpell(creature, SPELL_ANTI_AOE, true) -- C++ :646
    creature:SetCombatPulseDelay(5) -- C++ :647 (live bridge; 2026-10-23)
    creature:DoZoneInCombat()
    championEncounterStart(creature) -- C++ :650-651 SetData(2, IN_PROGRESS)
    -- C++ subclass JustEngagedWith overrides, base arms first (C++ order):
    -- hunter :1437-1438 DoCast(SPELL_CALL_PET) self-cast (pet AI rides
    -- the unbridged summon strand, warlock felhunter precedent);
    -- retro paladin :2070-2071 DoCast(SPELL_SEAL_OF_COMMAND) self-cast.
    -- Census: these two + warlock felhunter (own file) are the ONLY
    -- subclass JustEngagedWith overrides in boss_faction_champions.cpp.
    local entry = creature:GetEntry()
    if entry == 34467 or entry == 34448 then
        creature:CastSpell(creature, SPELL_CALL_PET)
    elseif entry == 34471 or entry == 34456 then
        creature:CastSpell(creature, SPELL_SEAL_OF_COMMAND)
    end
    local guid = creature:GetGUIDLow()
    cancelTimers(guid)
    schedule(guid, "threat", 5000, function()
        powerCheck(creature, guid)
    end)
    if creature:IsHeroic() then
        schedule(guid, "removecc", 5000, function()
            removeCCCheck(creature, guid)
        end)
    end
    schedule(guid, "def", math.random(championCfg.initMin, championCfg.initMax), function()
        defensiveCheck(creature, guid, championCfg)
    end)
    local vArm = VICTIM_ARMS[creature:GetEntry()]
    if vArm ~= nil then
        schedule(guid, "victim", math.random(vArm.initMin, vArm.initMax), function()
            victimCheck(creature, guid, vArm)
        end)
    end
    if entry == 34475 or entry == 34453 then
        schedule(guid, "shout", math.random(20000, 25000), function()
            shoutTick(creature, guid)
        end)
        schedule(guid, "shattering", math.random(20000, 40000), function()
            shatteringThrowTick(creature, guid)
        end)
    end
    local cArms = COUNT_ARMS[creature:GetEntry()]
    if cArms ~= nil then
        for _, cArm in ipairs(cArms) do
            schedule(guid, "count" .. cArm.spell, math.random(cArm.initMin, cArm.initMax), function()
                countCheck(creature, guid, cArm)
            end)
        end
    end
end

local function championLeaveCombat(event, creature)
    cancelTimers(creature:GetGUIDLow())
    championCountFail(creature) -- C++ JustReachedHome :596-600 SetData(2, FAIL), ev2 twin
end

local function championDied(event, creature, killer)
    cancelTimers(creature:GetGUIDLow())
    championCountDeath(creature) -- C++ JustDied :637-641 SetData(2, DONE)
end

-- C++ champion Reset equipment legs (boss_faction_champions.cpp):
-- paladin :960 (50771, 47079, NO_CHANGE), shadow priest :1152 (50040,
-- NO_CHANGE, NO_CHANGE) + DoCast SHADOWFORM 16592 (:1153, :95),
-- mage :1338 (47524, NO_CHANGE, NO_CHANGE), hunter :1432 (47156,
-- NO_CHANGE, 48711), warrior :1630 (47427, 46964, NO_CHANGE),
-- dk :1729 (47518, 51021, NO_CHANGE), retro paladin :2065 (47519,
-- NO_CHANGE, NO_CHANGE), rogue :1826 (47422, 49982, NO_CHANGE) +
-- SetPowerType(POWER_ENERGY) + SetFullPower(POWER_ENERGY). The event
-- schedules ride championEnterCombat; the base Reset's instance/team
-- legs have no Lua-visible arms. SetPowerType fills the energy max
-- (100) per Creature::UpdateMaxPower, so SetFullPower is
-- SetPower(GetMaxPower(3), 3) with the live max read (the snapshot
-- fallback goes stale
-- after a mid-handler type change). Only the rogue Reset sets a power
-- type; no other class Reset touches one.
local CHAMPION_EQUIPMENT = {
    [34465] = {50771, 47079, 0xFFFFFFFF},
    [34445] = {50771, 47079, 0xFFFFFFFF},
    [34473] = {50040, 0xFFFFFFFF, 0xFFFFFFFF},
    [34441] = {50040, 0xFFFFFFFF, 0xFFFFFFFF},
    [34468] = {47524, 0xFFFFFFFF, 0xFFFFFFFF},
    [34449] = {47524, 0xFFFFFFFF, 0xFFFFFFFF},
    [34467] = {47156, 0xFFFFFFFF, 48711},
    [34448] = {47156, 0xFFFFFFFF, 48711},
    [34475] = {47427, 46964, 0xFFFFFFFF},
    [34453] = {47427, 46964, 0xFFFFFFFF},
    [34461] = {47518, 51021, 0xFFFFFFFF},
    [34458] = {47518, 51021, 0xFFFFFFFF},
    [34471] = {47519, 0xFFFFFFFF, 0xFFFFFFFF},
    [34456] = {47519, 0xFFFFFFFF, 0xFFFFFFFF},
    [34472] = {47422, 49982, 0xFFFFFFFF},
    [34454] = {47422, 49982, 0xFFFFFFFF},
}
local function championReset(event, creature)
    cancelTimers(creature:GetGUIDLow())
    local entry = creature:GetEntry()
    local slots = CHAMPION_EQUIPMENT[entry]
    if slots ~= nil then
        creature:SetEquipmentSlots(slots[1], slots[2], slots[3])
    end
    if entry == 34473 or entry == 34441 then
        creature:CastSpell(creature, 16592)
    end
    if entry == 34472 or entry == 34454 then
        creature:SetPowerType(3)
        creature:SetPower(creature:GetMaxPower(3), 3)
    end
end

-- C++ boss_faction_championsAI::KilledUnit (boss_faction_champions.cpp
-- :655-666): a player victim relays via instance GetCreature(DATA_VARIAN
-- /DATA_GARROSH) to varian/garrosh DoAction(ACTION_SAY_KILLED_PLAYER),
-- whose only leg is a bare Talk (trial_of_the_crusader.cpp:764/833,
-- GARROSH_SAY_KILLED/VARIAN_SAY_KILLED 6). No DoAction/instance bridge
-- exists, but the trigger (event 3 OnTargetDied, kalecgos precedent)
-- and the receiver lookup (FindNearestCreature, maulgar precedent) are
-- both bridged, so the relay ports: instance DATA_TEAM is the first
-- entering player's team (instance_trial_of_the_crusader.cpp:135-136)
-- and champions spawn opposite-faction, so an Alliance-entry champion
-- means Horde players -> Garrosh talks, and a Horde-entry champion
-- means Alliance players -> Varian talks. The lookup uses
-- GetCreaturesInGrid (no Health filter, unlike FindNearestCreature)
-- at map-wide range to approximate instance->GetCreature, which has
-- neither a range limit nor an alive gate; nil leader means no relay.
local ENTRY_VARIAN = 34990 -- trial_of_the_crusader.h:161 NPC_VARIAN
local ENTRY_GARROSH = 34995 -- trial_of_the_crusader.h:160 NPC_GARROSH
local SAY_KILLED_PLAYER = 6 -- trial_of_the_crusader.cpp:61/70
local ALLIANCE_CHAMPIONS = {
    [34465] = true, [34473] = true, [34468] = true, [34467] = true,
    [34475] = true, [34461] = true, [34472] = true, [34471] = true,
}

local function championTargetDied(event, creature, victim)
    if victim:GetObjectType() ~= "Player" then
        return
    end
    local leaderEntry = ENTRY_VARIAN
    if ALLIANCE_CHAMPIONS[creature:GetEntry()] then
        leaderEntry = ENTRY_GARROSH
    end
    for _, leader in ipairs(creature:GetCreaturesInGrid(leaderEntry, 100000.0)) do
        leader:Talk(SAY_KILLED_PLAYER)
        break
    end
end

-- Faction-champions controller (34781) roster delivery — PORTED tick 410 U1.
-- C++ boss_toc_champion_controllerAI (boss_faction_champions.cpp:367-578)
-- is SetData-only (no UpdateAI override): SetData(0, team) -> SummonChampions
-- (:505-510, :464-503) and SetData(1, _) -> aggressive/unflag (:511-522).
-- Fordring drives both (trial_of_the_crusader.cpp:611-619): EVENT_SUMMON_
-- CHAMPIONS summons the controller at ToCCommonLoc[1] then calls SetData(0,
-- team) synchronously, and EVENT_START_CHAMPIONS 3s later calls SetData(1,
-- NOT_STARTED). Lua has no SetData dispatch (creature:SetData is a
-- per-creature ScriptData store, not a dispatch — fordring header note), so
-- the twins are: the controller's own ev23 Reset for SetData(0) — ev23 fires
-- synchronously inside Fordring's SummonCreature call (fireCreatureSpawned,
-- lua_creature_events.go:7962, via motionForLocked, creaturemotion.go:1285) — and a 3s CreateLuaEvent timer for SetData(1). No boss_ai.go entry
-- is needed (RegisterCreatureEvent needs none — terestian precedent; the
-- gothik trigger 16137 and the jaraxxus volcano/portal have none either).
-- Team derives from the first player on the map (DATA_TEAM, set on first
-- player enter, instance_trial_of_the_crusader.cpp:135-136; no instance
-- GetData bridge — fordring deriveFactionLeader precedent).
-- Bridges (all live, verified this tick): SummonCreature
-- (lua_creature_events.go:4161, default type 7 = TEMPSUMMON_MANUAL_DESPAWN),
-- SetReactState (:4715; REACT_PASSIVE 0 / REACT_AGGRESSIVE 2, UnitDefines.h),
-- SetFlag/RemoveFlag (:6452/:6540; UNIT_FIELD_FLAGS 59, UNIT_FLAG_NON_
-- ATTACKABLE 0x2), SetHomePosition (:7048), MoveJump (:5753; Lua args
-- (x,y,z,speedXY,speedZ) map positionally onto C++ MoveJump(pos,20,20) via
-- launchCreatureJumpSpline, creaturemotion.go:4325), Is25ManRaid (:4477),
-- SetGuidData (:7137) + GetInstanceCreature (:7186, instance guid store).
-- No bridge: SetImmuneToPC (default false — no-op leg), SetOrientation
-- (jump leaves facing untouched; C++ sets 0 Alliance / 3 Horde after the
-- jump). Evade re-fires ev23 (creaturemotion.go:4699, ev23 then ev2), so
-- the per-GUID summoned guard below is load-bearing: without it an evade
-- would re-summon the whole roster (C++ Reset never re-summons — only
-- SetData(0) does, once per controller).
local ENTRY_CHAMPIONS_CONTROLLER = 34781 -- trial_of_the_crusader.h:179
local UNIT_FIELD_FLAGS = 59 -- UpdateFields.h OBJECT_END + 0x35 (jaraxxus precedent)
local UNIT_FLAG_NON_ATTACKABLE = 0x2 -- UnitDefines.h
local REACT_PASSIVE = 0 -- UnitDefines.h
local REACT_AGGRESSIVE = 2 -- UnitDefines.h
local CENTER_X = 563.672974 -- ToCCommonLoc[1].x, trial_of_the_crusader.cpp:187

-- Position const FactionChampionLoc[] (boss_faction_champions.cpp:341-363):
-- 0-4 Horde initial, 5-9 Alliance initial, 10-19 Horde final (targets).
local FACTION_CHAMPION_LOC = {
    {514.231, 105.569, 418.234, 0}, {508.334, 115.377, 418.234, 0},
    {506.454, 126.291, 418.234, 0}, {506.243, 106.596, 421.592, 0},
    {499.885, 117.717, 421.557, 0},
    {613.127, 100.443, 419.74, 0}, {621.126, 128.042, 418.231, 0},
    {618.829, 113.606, 418.232, 0}, {625.845, 112.914, 421.575, 0},
    {615.566, 109.653, 418.234, 0},
    {535.469, 113.012, 394.66, 0}, {526.417, 137.465, 394.749, 0},
    {528.108, 111.057, 395.289, 0}, {519.92, 134.285, 395.289, 0},
    {533.648, 119.148, 394.646, 0}, {531.399, 125.63, 394.708, 0},
    {528.958, 131.47, 394.73, 0}, {526.309, 116.667, 394.833, 0},
    {524.238, 122.411, 394.819, 0}, {521.901, 128.488, 394.832, 0},
}

-- trial_of_the_crusader.h:180-208, C++ push order (:398-409): healers
-- druid-restoration / paladin-holy / priest-discipline / shaman-restoration,
-- others death-knight / hunter / mage / rogue / warlock / warrior.
local HEALERS = {
    [true] = {34459, 34445, 34447, 34444}, -- Horde (Alliance players)
    [false] = {34469, 34465, 34466, 34470}, -- Alliance (Horde players)
}
local OTHERS = {
    [true] = {34458, 34448, 34449, 34454, 34450, 34453}, -- Horde
    [false] = {34461, 34467, 34468, 34472, 34474, 34475}, -- Alliance
}
-- Dropped-healer replacement (:416-448): balance / retribution / shadow /
-- enhancement per dropped healer, same faction.
local HEALER_REPLACEMENT = {
    [34459] = 34451, [34469] = 34460, [34445] = 34456, [34465] = 34471,
    [34447] = 34441, [34466] = 34473, [34444] = 34455, [34470] = 34463,
}

-- C++ SelectChampions (:394-461): 4 healers minus 2 (10-man) / 1 (25-man),
-- each dropped healer replaced in others by its DPS twin; 10-man then
-- erases 4 at random from others; result is healers-then-others -> 6 on
-- 10-man, 10 on 25-man (tick-404 totals). urand(0, n-1) = math.random(n).
local function selectChampions(isAlliancePlayers, is25Man)
    local healers = {}
    for _, e in ipairs(HEALERS[isAlliancePlayers]) do healers[#healers + 1] = e end
    local others = {}
    for _, e in ipairs(OTHERS[isAlliancePlayers]) do others[#others + 1] = e end
    local healersSubtracted = is25Man and 1 or 2
    for _ = 1, healersSubtracted do
        local pos = math.random(#healers)
        others[#others + 1] = HEALER_REPLACEMENT[healers[pos]]
        table.remove(healers, pos)
    end
    if not is25Man then
        for _ = 1, 4 do
            table.remove(others, math.random(#others))
        end
    end
    local entries = {}
    for _, e in ipairs(healers) do entries[#entries + 1] = e end
    for _, e in ipairs(others) do entries[#entries + 1] = e end
    return entries
end

-- Per-controller-GUID summoned rosters (the C++ summons.Summon list twin):
-- the SetData(1) timer unflags exactly these objects, and the guard in
-- controllerReset keys off it. Same file state as the champion handlers.
local controllerChampions = {}

-- C++ SummonChampions (:464-503): origins are the faction initial
-- positions (Horde 0-4 for Alliance players, Alliance 5-9 for Horde
-- players), picked at random WITH replacement; targets are the 10 final
-- positions picked at random WITHOUT replacement (erased after each
-- summon, even when the summon fails — :499 sits outside the nil check).
-- Per champion: SummonCreature(entry, origin, TEMPSUMMON_MANUAL_DESPAWN)
-- + SetReactState(PASSIVE) + SetFlag(NON_ATTACKABLE) + SetImmuneToPC(false)
-- [no bridge, default-false no-op]; Alliance players (Horde champions):
-- SetHomePosition(target, 0) + MoveJump(target, 20, 20) + SetOrientation(0)
-- [no bridge]; Horde players (Alliance champions): mirrored X =
-- 2*ToCCommonLoc[1].x - target.x, home orientation 3, MoveJump(mirrored,
-- target.o=0, 20, 20) + SetOrientation(3) [no bridge]. Origin orientations
-- are all 0, so the Lua o=0 -> summoner-orientation fallback
-- (lua_creature_events.go:60/:112 comment) lands the same 0 the C++ Position
-- carries (controller itself spawns at o=0).
local function summonChampions(creature, isAlliancePlayers, is25Man)
    local origins = {}
    if isAlliancePlayers then
        for i = 1, 5 do origins[#origins + 1] = FACTION_CHAMPION_LOC[i] end
    else
        for i = 6, 10 do origins[#origins + 1] = FACTION_CHAMPION_LOC[i] end
    end
    local targets = {}
    for i = 11, 20 do targets[#targets + 1] = FACTION_CHAMPION_LOC[i] end
    local entries = selectChampions(isAlliancePlayers, is25Man)
    local summoned = {}
    for _, entry in ipairs(entries) do
        local origin = origins[math.random(#origins)]
        local pos = math.random(#targets)
        local target = targets[pos]
        local champion = creature:SummonCreature(entry, origin[1], origin[2], origin[3], origin[4])
        if champion ~= nil then
            summoned[#summoned + 1] = champion
            champion:SetReactState(REACT_PASSIVE)
            champion:SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
            if isAlliancePlayers then
                champion:SetHomePosition(target[1], target[2], target[3], 0)
                champion:MoveJump(target[1], target[2], target[3], 20, 20)
            else
                local mirroredX = CENTER_X * 2 - target[1]
                champion:SetHomePosition(mirroredX, target[2], target[3], 3)
                champion:MoveJump(mirroredX, target[2], target[3], 20, 20)
            end
        end
        table.remove(targets, pos)
    end
    return summoned
end

-- DATA_TEAM twin (fordring deriveFactionLeader precedent): first player
-- on the map; no players yet defaults to Horde (team 1), the C++
-- TEAM_OTHER default that picks Garrosh — unreachable in practice, the
-- encounter starts from Barrett gossip.
local function derivePlayerTeam(creature)
    local mapObj = creature:GetMap()
    if mapObj ~= nil then
        local players = mapObj:GetPlayers()
        if players ~= nil then
            for _, player in ipairs(players) do
                local team = player:GetTeam()
                if team == 0 or team == 1 then
                    return team
                end
            end
        end
    end
    return 1
end

-- C++ controller SetData(0, team) twin (trial_of_the_crusader.cpp:611-614):
-- runs synchronously at controller spawn via ev23 (see section header).
-- Also latches the controller GUID under DATA_FACTION_CRUSADERS — the C++
-- OnCreatureCreate binding (instance_trial_of_the_crusader.cpp:50); temp
-- summons bypass the map-event latch in instance_trial_of_the_crusader.lua,
-- so the latch has to happen here for GetInstanceCreature(2) readers.
local function controllerReset(event, creature)
    local guid = creature:GetGUIDLow()
    if controllerChampions[guid] ~= nil then
        return
    end
    cancelTimers(guid)
    creature:SetGuidData(DATA_FACTION_CRUSADERS)
    local summoned = summonChampions(creature, derivePlayerTeam(creature) == 0, creature:Is25ManRaid())
    controllerChampions[guid] = summoned
    -- C++ EVENT_START_CHAMPIONS 3s -> controller SetData(1, NOT_STARTED)
    -- (:616-619): every summon SetReactState(REACT_AGGRESSIVE) +
    -- RemoveFlag(NON_ATTACKABLE) + SetImmuneToPC(false) [no bridge,
    -- default-false no-op]. Same 3s in both Fordring paths (normal Talk
    -- chain and ACTION_START_CHAMPIONS_ENGAGE).
    schedule(guid, "start", 3000, function()
        local list = controllerChampions[guid]
        if list ~= nil then
            for _, champion in ipairs(list) do
                champion:SetReactState(REACT_AGGRESSIVE)
                champion:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
            end
        end
    end)
end

local function controllerLeaveCombat(event, creature)
    cancelTimers(creature:GetGUIDLow())
end

local function controllerDied(event, creature)
    cancelTimers(creature:GetGUIDLow())
    controllerChampions[creature:GetGUIDLow()] = nil
end

RegisterCreatureEvent(ENTRY_CHAMPIONS_CONTROLLER, 2, controllerLeaveCombat)
RegisterCreatureEvent(ENTRY_CHAMPIONS_CONTROLLER, 4, controllerDied)
RegisterCreatureEvent(ENTRY_CHAMPIONS_CONTROLLER, 23, controllerReset)

local CHAMPION_ENTRIES = {
    34465, 34445, 34473, 34441, 34468, 34449,
    34467, 34448, 34475, 34453, 34461, 34458,
    34472, 34454, 34471, 34456,
}

for _, entry in ipairs(CHAMPION_ENTRIES) do
    RegisterCreatureEvent(entry, 1, championEnterCombat)
    RegisterCreatureEvent(entry, 2, championLeaveCombat)
    RegisterCreatureEvent(entry, 3, championTargetDied)
    RegisterCreatureEvent(entry, 4, championDied)
    RegisterCreatureEvent(entry, 23, championReset)
end

-- spell_faction_champion_warl_unstable_affliction
-- (boss_faction_champions.cpp:2256-2284, AuraScript AfterDispel): when
-- the warlock champion's Unstable Affliction 65812 is dispelled, its
-- caster casts 65813 on the dispeller (the C++ CastSpell with the aura
-- effect rides triggered). Rides the Go AuraEventOnDispel bridge
-- (event 5, lua_aura.go); the warlock's 65812 cast is ported in
-- npc_toc_warlock.lua, so the leg can fire live. The class-rank
-- Unstable Affliction backlash (31117 + silence) stays in the Go dispel
-- funnel (dispel.go) — 65812 is not a class rank, so it never fires
-- there.
local SPELL_TOC_UNSTABLE_AFFLICTION = 65812 -- boss_faction_champions.cpp:105
local SPELL_TOC_UNSTABLE_AFFLICTION_DISPEL = 65813 -- boss_faction_champions.cpp:106
local function tocWarlockUnstableAfflictionDispel(event, aura, target, dispeller)
    local caster = aura:GetCaster()
    if caster ~= nil and dispeller ~= nil then
        caster:CastSpell(dispeller, SPELL_TOC_UNSTABLE_AFFLICTION_DISPEL, true)
    end
end
RegisterAuraEvent(SPELL_TOC_UNSTABLE_AFFLICTION, 5, tocWarlockUnstableAfflictionDispel)

-- spell_faction_champion_death_grip
-- (boss_faction_champions.cpp:2283-2318, SpellScript OnEffectHitTarget):
-- EFFECT_0 DUMMY — the hit unit casts SPELL_DEATH_GRIP_PULL 64431 on
-- the caster, non-triggered (plain C++ CastSpell, no CastSpellExtraArgs).
-- Ported via RegisterSpellEvent (66017, 5); the DK's 66017 cast is ported
-- in npc_toc_dk (EVENT_DEATH_GRIP :1755), so the leg can fire live. The
-- DUMMY default has no Lua twin; no Eluna script handles 66017 in-tree,
-- so the delta is vacuous (ikiss blinkHit precedent).
local SPELL_DEATH_GRIP_PULL = 64431 -- boss_faction_champions.cpp:161
local function tocDeathGripHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 or hitTarget == nil then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    hitTarget:CastSpell(caster, SPELL_DEATH_GRIP_PULL)
end
RegisterSpellEvent(SPELL_DEATH_GRIP, 5, tocDeathGripHit)

-- spell_toc_bloodlust
-- (boss_faction_champions.cpp:2319-2356, SpellScript):
-- OnObjectAreaTargetSelect EFFECT_0 and EFFECT_1 TARGET_UNIT_SRC_AREA_ALLY
-- — drop targets carrying AURA_SATED 57724; AfterHit — the hit unit casts
-- Sated on itself, triggered. Ported via RegisterSpellEvent (65980, 7 + 3);
-- the filter runs for both effects (no effectIndex guard — C++ hooks both),
-- kazrogal markOfKazrogalFilter precedent for the ev7 Remove loop. The
-- shaman champion's DoCastAOE(BLOODLUST) is ported in npc_toc_shaman.lua
-- (:230-249), so both legs can fire live.
local SPELL_BLOODLUST = 65980 -- boss_faction_champions.cpp:60
local AURA_SATED = 57724 -- boss_faction_champions.cpp:65
local function tocBloodlustFilter(event, spell, effectIndex, targets)
    for _, unit in ipairs(targets:GetTargets()) do
        if unit:HasAura(AURA_SATED) then
            targets:Remove(unit)
        end
    end
end
local function tocBloodlustApplyDebuff(event, spell, hitTarget)
    if hitTarget == nil then
        return
    end
    hitTarget:CastSpell(hitTarget, AURA_SATED, true)
end
RegisterSpellEvent(SPELL_BLOODLUST, 7, tocBloodlustFilter)
RegisterSpellEvent(SPELL_BLOODLUST, 3, tocBloodlustApplyDebuff)

-- spell_toc_heroism
-- (boss_faction_champions.cpp:2358-2396, SpellScript — the Alliance
-- mirror of spell_toc_bloodlust above):
-- OnObjectAreaTargetSelect EFFECT_0 and EFFECT_1 TARGET_UNIT_SRC_AREA_ALLY
-- — drop targets carrying AURA_EXHAUSTION 57723; AfterHit — the hit unit
-- casts Exhaustion on itself, triggered. Ported via RegisterSpellEvent
-- (65983, 7 + 3); the filter runs for both effects (no effectIndex guard
-- — C++ hooks both), kazrogal markOfKazrogalFilter precedent for the ev7
-- Remove loop. The shaman champion's DoCastAOE(HEROISM) is ported in
-- npc_toc_shaman.lua (:230-249), so both legs can fire live. Census row
-- 356 listed only OnObjectAreaTargetSelect — the AfterHit arm was
-- missing from the census (boss_faction_champions.cpp:2387).
local SPELL_HEROISM = 65983 -- boss_faction_champions.cpp:59
local AURA_EXHAUSTION = 57723 -- boss_faction_champions.cpp:64
local function tocHeroismFilter(event, spell, effectIndex, targets)
    for _, unit in ipairs(targets:GetTargets()) do
        if unit:HasAura(AURA_EXHAUSTION) then
            targets:Remove(unit)
        end
    end
end
local function tocHeroismApplyDebuff(event, spell, hitTarget)
    if hitTarget == nil then
        return
    end
    hitTarget:CastSpell(hitTarget, AURA_EXHAUSTION, true)
end
RegisterSpellEvent(SPELL_HEROISM, 7, tocHeroismFilter)
RegisterSpellEvent(SPELL_HEROISM, 3, tocHeroismApplyDebuff)
