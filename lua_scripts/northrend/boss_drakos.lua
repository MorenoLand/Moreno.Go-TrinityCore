-- Drakos the Interrogator (The Oculus) — Lua port of
-- src/server/scripts/Northrend/Nexus/Oculus/boss_drakos.cpp
-- (boss_drakos (CreatureScript) via GetOculusAI<boss_drakosAI>
-- (BossAI, DATA_DRAKOS); npc_unstable_sphere (CreatureScript) via
-- GetOculusAI<npc_unstable_sphereAI> (ScriptedAI); AddSC_boss_drakos()
-- at end registers both; loader decl 84 / call 279 per
-- northrend_script_loader.cpp — the FIRST group of the "// The Nexus:
-- The Oculus" block in AddNorthrendScripts(), immediately after
-- AddSC_instance_nexus() (decl 82 / call 277); the call after it is
-- AddSC_boss_urom() — loader order confirmed this run; the
-- checkpoint sequence (instance_nexus -> boss_drakos) is followed).
-- Entry: 27654 Drakos the Interrogator (oculus.h NPC_DRAKOS, line
-- 41; instance_oculus.cpp OnCreatureCreate binds case NPC_DRAKOS
-- (line 59) — entry-verifiable, registration proceeds (the
-- nexus_commanders kalecgos precedent); the CreatureScript
-- ScriptName binding is DB-side as usual.
-- NPC_UNSTABLE_SPHERE (28166) is in the .cpp's local Spells enum
-- and the boss port already summons this entry live (bombTick
-- below), so the entry is the summon's template by construction —
-- npc_unstable_sphere is PORTED in
-- lua_scripts/northrend/npc_unstable_sphere.lua (registered in
-- boss_ai.go); the old "entry-unverifiable" note is retracted.
-- Sole-source verified: whole-server-tree grep for "boss_drakos"
-- hits boss_drakos.cpp + the loader decl/call lines only; grep for
-- "npc_unstable_sphere" hits boss_drakos.cpp only (registered from
-- inside AddSC_boss_drakos, no separate loader lines); zero sql/
-- hits. No drakos lua existed.
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat, 3
-- OnTargetDied, 4 OnDied, 23 OnReset. Driven by CreateLuaEvent
-- timers; melee is engine-driven in Go (creature combat tick), like
-- C++ DoMeleeAttackIfReady.
-- Ported arms (C++-exact for all modeled arms):
-- JustEngagedWith — Talk(SAY_AGGRO 0) (event 1; the BossAI::
-- JustEngagedWith base arms are PORTED in drakosEnterCombat
-- (SetBossState(DATA_DRAKOS, IN_PROGRESS) + pulse + me-form
-- DoZone, base-first per C++; instance/setActive/ScheduleTasks
-- legs out). SetBossState PORTED 2026-11-05 (creature:SetBossState
-- bridged, lua_creature_events.go:5917; SetBossState census).
-- The two cast ScheduleEvent legs are ported
-- as CreateLuaEvent timers seeded here, cancel on 2/4/23 (the
-- krystallus/bjarngrim convention).
-- EVENT_MAGIC_PULL — DoCast(SPELL_MAGIC_PULL 51336) + postPull=true
-- + 15s init / 15s repeat (boss_drakos.cpp:76/:113-116) — PORTED.
-- Targeting resolved via UnitAI::DoCast(uint32) -> AISpellInfo
-- (UnitAI.cpp:113-164): FillAISpellInfo (UnitAI.cpp:189-234) leaves
-- target at AITARGET_SELF unless GetMaxRange(false) != 0 — 51336 is
-- range 0 yards (Self), so the C++ cast is self-cast ->
-- creature:CastSpell(creature, 51336). The pull payload (Dummy
-- server-script effect) is engine-undelivered — documented
-- deviation. postPull kept as a per-GUID latch for machine
-- fidelity (its only consumer, BOMB_SUMMON's count, is unported).
-- EVENT_STOMP — Talk(SAY_STOMP 4) + DoCast(SPELL_THUNDERING_STOMP
-- 50774) + 15s init / 15s repeat (boss_drakos.cpp:77/:118-121) —
-- PORTED, same AISpellInfo resolution — 50774 is range 0 yards
-- (Self) -> self-cast -> creature:CastSpell(creature, 50774).
-- (The 2026-10-14 02:58 "PORTABLE-CONDITIONAL / UNRESOLVED
-- targeting" verdict is retracted: both spells are range-0, so
-- AITARGET_SELF is mechanical, not asserted.)
-- KilledUnit — Talk(SAY_KILL 1) (event 3 — C++-UNCONDITIONAL: the
-- Talk fires for any victim; no nalorakk gate here — the anubrekhan
-- unconditional variant).
-- JustDied — Talk(SAY_DEATH 2) (event 4; the _JustDied
-- SetBossState(DONE) leg is PORTED in drakosDied (base-first,
-- 2026-11-05); the instance->DoStartTimedAchievement(
-- ACHIEVEMENT_TIMED_TYPE_EVENT, ACHIEV_TIMED_START_EVENT 18153)
-- leg has no achievement bridge — kelthuzad/thaddius precedent).
-- Reset — _Reset() SetBossState(NOT_STARTED, != DONE-gated)
-- PORTED 2026-11-05 in drakosReset (event 23; _Reset() is first
-- in C++ Reset, so the state leg precedes the timer cancel) +
-- Initialize() (postPull=false) via cancelTimers; the cast
-- ScheduleEvent legs are ported above.
-- Unmodeled (no bridges — documented, not wired):
-- UpdateAI — EVENT_BOMB_SUMMON is PORTED (bombTick, below); the
-- stale "no summon bridge" claim is retracted (gurtogg convention
-- superseded).
-- npc_unstable_sphere — PORTED 2026-10-24 in
-- lua_scripts/northrend/npc_unstable_sphere.lua (Reset self-auras
-- 50756/50758 + MoveRandom(40) + 3s pulse 50757 + 19s despawn; the
-- MoveRandom leg PORTED 2026-11-09, tick 512 — creature:MoveRandom
-- is bridged, lua_creature_events.go:4962). The old "entry-unverifiable" note is retracted:
-- 28166 is NPC_UNSTABLE_SPHERE in this file's enum and the boss
-- port summons it live, so the entry is the summon's template.
-- UpdateAI UNIT_STATE_CASTING gates PORTED 2026-11-04 (500ms
-- IsCasting defer, mal_ganis idiom): own UpdateAI pre-loop :96 +
-- in-loop :127 gates cover all 3 timer arms (bomb/magic-pull/stomp
-- — defer precedes summon loop / postPull latch / Talk+cast; the
-- event stays queued, no re-arm consumed). The stale
-- "IsCasting hard-coded FALSE, no bridge" claim is retracted —
-- IsCasting is live (lua_creature_events.go:1950).

local ENTRY_DRAKOS = 27654

local SAY_AGGRO = 0
local SAY_KILL = 1
local SAY_DEATH = 2
local SAY_STOMP = 4

local DATA_DRAKOS = 0 -- oculus.h:31 (OCDataTypes)
local BOSS_STATE_NOT_STARTED = 0
local BOSS_STATE_IN_PROGRESS = 1
local BOSS_STATE_DONE = 3 -- EncounterState (InstanceScript.h:68-76)

local SPELL_MAGIC_PULL = 51336
local SPELL_THUNDERING_STOMP = 50774

-- boss_drakos.cpp local enum (no DB-side creature template).
local NPC_UNSTABLE_SPHERE = 28166

local timers = {}
local postPull = {}

local function cancelTimers(guid)
    local per = timers[guid]
    if per then
        for _, id in pairs(per) do
            RemoveEventById(id)
        end
        timers[guid] = nil
    end
    postPull[guid] = nil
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

-- C++ UpdateAI EVENT_MAGIC_PULL (boss_drakos.cpp:113-116):
-- DoCast(SPELL_MAGIC_PULL 51336) self-cast (AISpellInfo-resolved,
-- see header) + postPull=true, 15s init -> 15s loop.
local function magicPullTick(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "pull", 500, function()
            magicPullTick(creature, guid)
        end)
        return
    end
    creature:CastSpell(creature, SPELL_MAGIC_PULL)
    postPull[guid] = true
    schedule(guid, "pull", 15000, function()
        magicPullTick(creature, guid)
    end)
end

-- C++ UpdateAI EVENT_STOMP (boss_drakos.cpp:118-121): Talk(SAY_STOMP)
-- + DoCast(SPELL_THUNDERING_STOMP 50774) self-cast, 15s init ->
-- 15s loop.
local function stompTick(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "stomp", 500, function()
            stompTick(creature, guid)
        end)
        return
    end
    creature:Talk(SAY_STOMP)
    creature:CastSpell(creature, SPELL_THUNDERING_STOMP)
    schedule(guid, "stomp", 15000, function()
        stompTick(creature, guid)
    end)
end

-- C++ JustEngagedWith: BossAI::JustEngagedWith first
-- (boss_drakos.cpp:83-86) — SetBossState(IN_PROGRESS)
-- (ScriptedCreature.cpp:537) + pulse + DoZone, then Talk(SAY_AGGRO);
-- the Reset ScheduleEvent legs (boss_drakos.cpp:76-78) are ported
-- as engage-seeded timers (krystallus convention).
-- EVENT_BOMB_SUMMON (boss_drakos.cpp:103-111) is PORTED: for
-- i <= (postPull ? 3 : 0) (1 pre-pull, 4 post-pull) x SummonCreature(
-- NPC_UNSTABLE_SPHERE 28166, GetRandomNearPosition(frand(0,10)),
-- default TEMPSUMMON_MANUAL_DESPAWN Eluna type 7) + 2s repeat; the
-- random-near is a uniform polar offset. Delta: the C++ Reset-schedules
-- the bomb tick even out of combat — the Lua seed is engage-side.
local function bombTick(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "bomb", 500, function()
            bombTick(creature, guid)
        end)
        return
    end
    local count = postPull[guid] and 4 or 1
    local cx, cy, cz = creature:GetX(), creature:GetY(), creature:GetZ()
    for _ = 1, count do
        local angle = math.random() * math.pi * 2
        -- GetRandomNearPosition(frand(0,10)): radius is the product
        -- U1*10*U2; returned orientation is the boss's own.
        local r = math.random() * math.random() * 10
        creature:SummonCreature(NPC_UNSTABLE_SPHERE,
            cx + r * math.cos(angle), cy + r * math.sin(angle), cz,
            creature:GetO(), 7, 0)
    end
    schedule(guid, "bomb", 2000, function()
        bombTick(creature, guid)
    end)
end

local function drakosEnterCombat(event, creature, target)
    -- C++ JustEngagedWith base call first (boss_drakos.cpp:83-86):
    -- BossAI::JustEngagedWith arms (ScriptedCreature.cpp:537-542) --
    -- SetBossState(IN_PROGRESS) + SetCombatPulseDelay(5) + me-form
    -- DoZoneInCombat, before Talk (C++ arm order);
    -- instance/setActive/ScheduleTasks legs out.
    creature:SetBossState(DATA_DRAKOS, BOSS_STATE_IN_PROGRESS)
    creature:SetCombatPulseDelay(5)
    creature:DoZoneInCombat()
    creature:Talk(SAY_AGGRO)
    local guid = creature:GetGUIDLow()
    cancelTimers(guid)
    schedule(guid, "pull", 15000, function()
        magicPullTick(creature, guid)
    end)
    schedule(guid, "stomp", 15000, function()
        stompTick(creature, guid)
    end)
    schedule(guid, "bomb", 2000, function()
        bombTick(creature, guid)
    end)
end

local function drakosLeaveCombat(event, creature)
    cancelTimers(creature:GetGUIDLow())
end

-- C++ Reset (boss_drakos.cpp:73-81): _Reset() FIRST —
-- SetBossState(NOT_STARTED), != DONE-gated (ScriptedCreature.cpp:510),
-- then the ScheduleEvent legs + Initialize() (postPull=false, via
-- cancelTimers below; the cast legs seed on engage per the
-- krystallus convention).
local function drakosReset(event, creature)
    if creature:GetBossState(DATA_DRAKOS) ~= BOSS_STATE_DONE then
        creature:SetBossState(DATA_DRAKOS, BOSS_STATE_NOT_STARTED)
    end
    cancelTimers(creature:GetGUIDLow())
end

-- C++ KilledUnit: Talk(SAY_KILL) — C++-UNCONDITIONAL: the Talk fires
-- for any victim; no nalorakk gate here — the anubrekhan
-- unconditional variant.
local function drakosTargetDied(event, creature, victim)
    creature:Talk(SAY_KILL)
end

-- C++ JustDied: _JustDied() first (boss_drakos.cpp:134-143) —
-- SetBossState(DONE) (ScriptedCreature.cpp:519), then Talk(SAY_DEATH);
-- the instance->DoStartTimedAchievement (ACHIEV_TIMED_START_EVENT
-- 18153) leg has no achievement bridge — kelthuzad/thaddius precedent.
local function drakosDied(event, creature, killer)
    creature:SetBossState(DATA_DRAKOS, BOSS_STATE_DONE)
    creature:Talk(SAY_DEATH)
    cancelTimers(creature:GetGUIDLow())
    local mapObj = creature:GetMap()
    if mapObj then
        local data = mapObj:GetInstanceData()
        if data then
            data.drakosDone = true
        end
    end
end

RegisterCreatureEvent(ENTRY_DRAKOS, 1, drakosEnterCombat)
RegisterCreatureEvent(ENTRY_DRAKOS, 2, drakosLeaveCombat)
RegisterCreatureEvent(ENTRY_DRAKOS, 3, drakosTargetDied)
RegisterCreatureEvent(ENTRY_DRAKOS, 4, drakosDied)
RegisterCreatureEvent(ENTRY_DRAKOS, 23, drakosReset)
