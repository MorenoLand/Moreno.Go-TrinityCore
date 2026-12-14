-- Garaxxas (Magister's Terrace) --
-- Lua port of the boss_garaxxas class in
-- src/server/scripts/EasternKingdoms/MagistersTerrace/
-- boss_priestess_delrissa.cpp. File's sixth lackey slice per the
-- CHECKPOINT plan (boss class done: entry 24560 registered; eramas_
-- brightblaze done: entry 24554 registered; kagani_nightstrike done:
-- entry 24557 registered; ellris_duskhallow done: entry 24558
-- registered; yazzai done: entry 24561 registered; warlord_salaris
-- done: entry 24559 registered; the two remaining lackey classes
-- remain queued — apoko 24553, zelfan 24556 — entries all from the
-- file's own m_auiAddEntries; instance_magisters_terrace.cpp stays
-- blocked on the instance-script model).
-- Entry (verifiable from the C++ sources): the file's own
-- m_auiAddEntries array names 24555 //Garaxxas (line 102).
-- The creature_template ScriptName binding is DB-side (no TDB in
-- this workspace), but the entry itself is C++-verifiable so the
-- port is registered (boss_felblood_kaelthas precedent). Script
-- name is the stringified class name (CreatureScript(
-- "boss_garaxxas"); RegisterCreatureAIWithFactory convention,
-- felblood precedent). AI struct boss_garaxxasAI derives from
-- boss_priestess_lackey_commonAI (the file's shared lackey base).
-- Verifiable numbers (file's own enums, HunterSpells, lines
-- 991-1000): SPELL_AIMED_SHOT = 44271 / SPELL_SHOOT = 15620 /
-- SPELL_CONCUSSIVE_SHOT = 27634 / SPELL_MULTI_SHOT = 31942 /
-- SPELL_WING_CLIP = 44286 / SPELL_FREEZING_TRAP = 44136 /
-- NPC_SLIVER = 24552 / SPELL_HEALING_POTION = 15503 (lackey-common
-- enum, line 348).
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat, 4 OnDied,
-- 9 OnDamageTaken (lua_creature_events.go fires it with (event,
-- creature, attacker, damage)), 23 OnReset. Driven by CreateLuaEvent
-- timers; melee is engine-driven in Go (creature combat tick), like
-- C++ DoMeleeAttackIfReady.
-- Ported arms (C++ UpdateAI shot timers + the common AI's sub-25%
-- healing-potion latch):
-- Aimed-shot machine: DoCastVictim(SPELL_AIMED_SHOT 44271) 6000ms
-- init -> 6000ms loop, GetVictim nil-guarded (incarcerator
-- convention).
-- Shoot machine: DoCastVictim(SPELL_SHOOT 15620) 2500ms init ->
-- 2500ms loop, same conventions.
-- Concussive-shot machine: DoCastVictim(SPELL_CONCUSSIVE_SHOT
-- 27634) 8000ms init -> 8000ms loop, same conventions.
-- Multi-shot machine: DoCastVictim(SPELL_MULTI_SHOT 31942) 10000ms
-- init -> 10000ms loop, same conventions.
-- Healing-potion latch (common-AI UpdateAI arm: !UsedPotion &&
-- HealthBelowPct(25) -> DoCast(me, SPELL_HEALING_POTION 15503),
-- UsedPotion = true): via OnDamageTaken(9), per-guid one-shot,
-- post-damage health check (gyth convention), reset on
-- OnEnterCombat(1) (C++ Initialize runs in the constructor and
-- Reset — per-engagement reset is the gyth/vaelastrasz convention).
-- Timers start on OnEnterCombat(1), cancelled on OnLeaveCombat(2)/
-- OnDied(4)/OnReset(23) (maiden convention).
-- Deviations from C++: in C++ the shot machines fire only in the
-- else branch (not within ATTACK_DISTANCE of the victim), while
-- wing-clip / freezing-trap / melee fire within ATTACK_DISTANCE.
-- The four DoCastVictim shot loops fire regardless of range (C++
-- gates them to the ranged else-branch; the flat-fire deviation is
-- kept from the prior tick). Cast-state note (verified 2026-11-04):
-- boss_priestess_delrissa.cpp has zero CASTING checks, so no gate exists
-- to port and the timers fire unconditionally per C++ itself. The C++ scheduler is driven from
-- UpdateAI after UpdateVictim; the port schedules from
-- OnEnterCombat(1) and cancels on 2/4/23 (maiden convention).
-- Reset() Initialize() / boss_priestess_lackey_commonAI::Reset() /
-- ::UpdateAI() are internal machinery covered by the cancel/re-arm on
-- combat events (halycon precedent).
-- - Wing-clip machine (PORTED): DoCastVictim(SPELL_WING_CLIP 44286)
--   4000ms init -> 4000ms loop, gated on IsWithinDist(victim, 5)
--   (ATTACK_DISTANCE 5.0f, ObjectDefines.h) — victim-distance gate
--   is bridged (IsWithinDist, maiden precedent). C++ gates melee to
--   the same branch; Lua melee is engine-driven regardless.
-- - Freezing-trap machine PORTED: DoCastVictim(SPELL_FREEZING_TRAP
--   44136) 15000ms init; on fire, me->GetGameObject(SPELL_FREEZING_
--   TRAP) (bridged, Unit.cpp:5199) re-arms 2500ms while a trap GO
--   lives (one trap at a time), else cast + 15000ms. Same
--   ATTACK_DISTANCE gate as wing clip.
-- - Reset's sliver-pet leg PORTED (boss_priestess_delrissa.cpp:1050-
--   1057): the ObjectAccessor::GetUnit(m_uiPetGUID) liveness check
--   is twinned by FindNearestCreature(24552, 100.0) — the sliver
--   spawns at Garaxxas's feet (all-zero coords fall back to the
--   close point) and has no follow/move AI in-port, so a live pet
--   is always nearby; absent -> SummonCreature(24552, 0,0,0,0, Go
--   type 4 = TEMPSUMMON_CORPSE_DESPAWN). Event 23 fires on the evade
--   path and on the respawn path (fireCreatureSpawned fires 23 too),
--   matching both C++ Reset call sites Go models; no event-5 leg
--   (C++ AIM_Initialize calls InitializeAI, not Reset).
-- - Common-AI JustEngagedWith: the lackey AddThreat(who, 0.0f, pAdd)
--   ring over m_auiLackeyGUIDs via ObjectAccessor (no GUID-list
--   bridge) and the Delrissa threat add via instance->GetCreature
--   (no instance bridge — standing blocker).
-- - Common-AI JustDied: the DATA_DELRISSA_DEATH_COUNT death-count
--   talk to Delrissa, instance->SetData, and the lootable-flag / boss-
--   state-DONE machine — no instance bridge (standing blocker).
-- - Common-AI KilledUnit: forwards to Delrissa's KilledUnit via
--   instance->GetCreature — no instance bridge.
-- - Common-AI Reset: AcquireGUIDs (instance bridge) and the respawn-
--   of-Delrissa leg (instance bridge).
-- - Common-AI ResetThreatTimer (urand(5000, 20000) -> ResetThreatList)
--   — no threat-list bridge.
local SPELL_AIMED_SHOT = 44271
local SPELL_SHOOT = 15620
local SPELL_CONCUSSIVE_SHOT = 27634
local SPELL_MULTI_SHOT = 31942
local SPELL_WING_CLIP = 44286
local SPELL_FREEZING_TRAP = 44136
local SPELL_HEALING_POTION = 15503
local NPC_SLIVER = 24552

local ENTRY_GARAXXAS = 24555

local timers = {}
local usedPotion = {}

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

local function onAimedShot(creature, guid)
    local victim = creature:GetVictim()
    if victim then
        creature:CastSpell(victim, SPELL_AIMED_SHOT)
    end
    schedule(guid, "aimedshot", 6000, function() onAimedShot(creature, guid) end)
end

local function onShoot(creature, guid)
    local victim = creature:GetVictim()
    if victim then
        creature:CastSpell(victim, SPELL_SHOOT)
    end
    schedule(guid, "shoot", 2500, function() onShoot(creature, guid) end)
end

local function onConcussiveShot(creature, guid)
    local victim = creature:GetVictim()
    if victim then
        creature:CastSpell(victim, SPELL_CONCUSSIVE_SHOT)
    end
    schedule(guid, "concussiveshot", 8000, function() onConcussiveShot(creature, guid) end)
end

local function onMultiShot(creature, guid)
    local victim = creature:GetVictim()
    if victim then
        creature:CastSpell(victim, SPELL_MULTI_SHOT)
    end
    schedule(guid, "multishot", 10000, function() onMultiShot(creature, guid) end)
end

-- Wing-clip machine: fires only within ATTACK_DISTANCE (5.0f,
-- ObjectDefines.h) of the victim — the victim-distance gate is
-- object.go fallback is raw center, so the arm uses the reach twin below.
local function onWingClip(creature, guid)
    local victim = creature:GetVictim()
    if victim and creature:GetDistance(victim) - creature:GetCombatReach() - victim:GetCombatReach() < 5 then -- IsWithinDistInMap twin (Object.cpp:1238; both reaches)
        creature:CastSpell(victim, SPELL_WING_CLIP)
        schedule(guid, "wingclip", 4000, function() onWingClip(creature, guid) end)
    else
        -- C++ only decrements the timer inside the ATTACK_DISTANCE
        -- gate, so an out-of-range tick must not reset the 4s window;
        -- retry on the next pump tick instead (jeklik precedent).
        schedule(guid, "wingclip", 1, function() onWingClip(creature, guid) end)
    end
end

local function onFreezingTrap(creature, guid)
    local victim = creature:GetVictim()
    if victim and creature:GetDistance(victim) - creature:GetCombatReach() - victim:GetCombatReach() < 5 then
        if creature:GetGameObject(SPELL_FREEZING_TRAP) then
            schedule(guid, "freezingtrap", 2500, function() onFreezingTrap(creature, guid) end)
        else
            creature:CastSpell(victim, SPELL_FREEZING_TRAP)
            schedule(guid, "freezingtrap", 15000, function() onFreezingTrap(creature, guid) end)
        end
    else
        schedule(guid, "freezingtrap", 1, function() onFreezingTrap(creature, guid) end)
    end
end

local function onEnterCombat(_, creature)
    local guid = creature:GetGUIDLow()
    cancelTimers(guid)
    usedPotion[guid] = false
    schedule(guid, "aimedshot", 6000, function() onAimedShot(creature, guid) end)
    schedule(guid, "shoot", 2500, function() onShoot(creature, guid) end)
    schedule(guid, "concussiveshot", 8000, function() onConcussiveShot(creature, guid) end)
    schedule(guid, "multishot", 10000, function() onMultiShot(creature, guid) end)
    schedule(guid, "wingclip", 4000, function() onWingClip(creature, guid) end)
    schedule(guid, "freezingtrap", 15000, function() onFreezingTrap(creature, guid) end)
end

local function onCombatEnd(_, creature)
    cancelTimers(creature:GetGUIDLow())
end

-- C++ boss_garaxxasAI::Reset (boss_priestess_delrissa.cpp:1050-1057):
-- re-summon the sliver pet only when the stored pet is gone (see the
-- header note for the FindNearestCreature liveness twin). Returns
-- nothing: a true return would veto the whole evade (creaturemotion
-- evade path), and C++ Reset never vetoes.
local function onReset(_, creature)
    cancelTimers(creature:GetGUIDLow())
    if creature:FindNearestCreature(NPC_SLIVER, 100.0) == nil then
        creature:SummonCreature(NPC_SLIVER, 0.0, 0.0, 0.0, 0.0, 4)
    end
end

local function onDamageTaken(_, creature, _, damage)
    local guid = creature:GetGUIDLow()
    if usedPotion[guid] then
        return
    end
    local postDamageHealth = creature:GetHealth() - damage
    -- HealthBelowPct(25): strict health < trunc(max*25/100), so the
    -- boundary is math.floor, not the float product (1-HP off at
    -- fractional boundaries). The postDamageHealth > 0 guard (nefarian
    -- rule): the C++ UpdateAI arm never fires on the killing blow.
    if postDamageHealth > 0 and postDamageHealth < math.floor(creature:GetMaxHealth() * 25 / 100) then
        usedPotion[guid] = true
        creature:CastSpell(creature, SPELL_HEALING_POTION)
    end
end

local function onDied(_, creature)
    cancelTimers(creature:GetGUIDLow())
end

RegisterCreatureEvent(ENTRY_GARAXXAS, 1, onEnterCombat)
RegisterCreatureEvent(ENTRY_GARAXXAS, 2, onCombatEnd)
RegisterCreatureEvent(ENTRY_GARAXXAS, 4, onDied)
RegisterCreatureEvent(ENTRY_GARAXXAS, 9, onDamageTaken)
RegisterCreatureEvent(ENTRY_GARAXXAS, 23, onReset)
