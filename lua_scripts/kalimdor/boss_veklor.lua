-- Temple of Ahn'Qiraj: Emperor Vek'lor — Lua port of
-- src/server/scripts/Kalimdor/TempleOfAhnQiraj/boss_twinemperors.cpp
-- (boss_veklorAI : public boss_twinemperorsAI; GetAI via
-- GetAQ40AI<boss_veklorAI>(creature); registered in
-- AddSC_boss_twinemperors(); kalimdor loader decl 94 — eighth
-- "// Temple of ahn'qiraj" group, after skeram, before ouro).
-- Entry: 15276 = NPC_VEKLOR (temple_of_ahnqiraj.h:74; the
-- creature_template ScriptName binding stays DB-side).
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat,
-- 23 OnReset. Timers via CreateLuaEvent. C++ does NOT melee
-- (DoMeleeAttackIfReady is commented out; custom AttackStart
-- does MoveChase at VEKLOR_DIST 20 — motion leg, no bridge).
-- Ported arms (the self-contained in-combat legs):
-- - Shadow Bolt 26006 (DoCastVictim): C++ ShadowBolt_Timer = 0
--   (boss_twinemperors.cpp:503) fires on the first UpdateAI tick —
--   first Lua cast at 1ms (CreateLuaEvent floor, runtime.go:1118),
--   then 2s repeat. C++ (lines 544-552): cast only when the
--   victim is within 45y (else MoveChase at VEKLOR_DIST 20 — no
--   motion bridge), with an unconditional 2s re-arm — modeled
--   as a distance-gated cast with unconditional re-arm.
-- - Blizzard 26607: C++ SelectTarget Random, 0, 45.0f, true ->
--   DoCast(target, SPELL_BLIZZARD) (boss_twinemperors.cpp:557),
--   init urand(15s,20s), re-arm 15000 + rand32()%15000. The 45y
--   eligibility gate is bridged (IsWithinDist — the old "no
--   distance bridge" claim was stale, retracted this run), so
--   the filtered random-player pick (vem/maiden_of_virtue
--   convention) is C++-exact.
-- - Berserk 26662 (CheckEnrage): DoCast self, init 15min ->
--   repeat 60min. The IsNonMeleeSpellCast gate is PORTED as a
--   500ms IsCasting defer (doan precedent).
-- Unmodeled (documented-only, no bridges):
-- - TwinReset / BossAI ctor leg DATA_TWIN_EMPERORS PORTED as the
--   ev1 IN_PROGRESS + ev23 NOT_STARTED legs (see onEnterCombat /
--   onReset); ev4 DONE PORTED below.
-- - Shared health: DamageTaken %mirroring PORTED (onDamageTaken,
--   FindNearestCreature idiom); the SpellHit SPELL_HEAL_BROTHER 7393
--   rebalance half is PORTED 2026-10-24 (onSpellHit, event 14):
--   larger-max twin gains 30000*mult-30000 HP, capped at max.
--   VN never casts TryHealBrother (IAmVeklor early-out), so no
--   veknilash-side SpellHit handler is needed — only veklor is ever
--   hit by 7393.
-- - TeleportToMyBrother + SetAfterTeleport + TryActivateAfterTTelep:
--   PORTED 2026-10-24 in boss_veknilash.lua (onTeleport): veklor's
--   own pump is the C++ early-return no-op (timer reset only), so
--   this file carries no teleport pump; the swap, both twins'
--   SetAfterTeleport halves (visual 26638, 800 cast, 2s engage +
--   AddThreat 10000) run on the veklor handle from veknilash's arm.
--   Stays out: the UNIT_STATE_STUNNED legs, the 2s other-arm
--   suppression, SelectNearestTarget pet picks, and the post-teleport
--   ArcaneBurst 5s re-arm (cross-file timer tables unreachable).
-- - Arcane Burst 568: PORTED (the old "no range bridge" claim was
--   stale — GetDistance / IsWithinDist are bridged, blizzard-arm
--   precedent): nearest alive player within NOMINAL_MELEE_RANGE
--   (5.0f) via the threat-list pool, non-triggered
--   DoCast on the pick, null-guarded like the C++ if; 1s init,
--   5s re-arm on cast, 500ms retry poll on empty (C++ leaves the
--   timer <= diff on no target — retried next UpdateAI tick, the
--   krosh distance-poller idiom). The unbridged TeleportToMyBrother
--   gate (TryActivateAfterTTelep / AfterTeleport 5s re-arm) stays
--   out, as does the sibling teleport arm.
-- - HandleBugs / CastSpellOnBug (SPELL_EXPLODEBUG 804): PORTED
--   (onBugsTick — 2s scan + abuse timer + dead-bug Respawn scan
--   PORTED 2026-10-24: Respawn + FACTION_CREATURE + RemoveAllAuras
--   via the creature:Respawn bridge, lua_creature_events.go).
-- - Shadow Bolt MoveChase leg (VEKLOR_DIST 20, "VL will not come
--   to melee when attacking"): motion bridge absent.
-- - Custom AttackStart (melee-less aggro): motion bridge absent.
-- - KilledUnit/JustEngagedWith/JustDied DoPlaySoundToSet
--   (SOUND_VL_AGGRO 8657 / KILL 8658 / DEATH 8659): ported via
--   creature:PlayDirectSound (the sound bridge is live —
--   DoPlaySoundToSet == PlayDirectSound, ScriptedCreature.cpp).
--   The !pOtherBoss->IsInCombat() aggro gate and the cross-AI
--   DontYellWhenDead death latch have no cross-AI bridge, so
--   aggro/death sounds play per-creature; zero Talk() in C++.
-- - JustEngagedWith other-twin pull (boss_twinemperors.cpp:165):
--   PORTED — the other twin is reached via the bridged
--   creature:FindNearestCreature(ENTRY_VEKNILASH, 150.0) idiom and
--   other:DoZoneInCombat() fires behind the bridged
--   other:IsInCombat() gate; the sibling otherAI->AttackStart(who)
--   leg is PORTED 2026-10-24 via other:EngageWithTarget(target)
--   (the veklor 20 yd MoveChase standoff is not modeled).
local DATA_TWIN_EMPERORS = 4 -- temple_of_ahnqiraj.h:34
local ENTRY = 15276
local ENTRY_VEKNILASH = 15275 -- temple_of_ahnqiraj.h:75

-- UNIT_DYNAMIC_FLAGS (UpdateFields.h:136: OBJECT_END+0x49 = 79);
-- UNIT_DYNFLAG_LOOTABLE (SharedDefines.h:3128); the field-79 flag bridge
-- is live (lua_creature_events.go; opera + eredar-twins precedents) —
-- the old "no bridge" claim on the mirror-kill leg is retracted 2026-10-22.
local UNIT_DYNAMIC_FLAGS = 79
local UNIT_DYNFLAG_LOOTABLE = 0x0001

local SPELL_SHADOWBOLT = 26006
local SPELL_BLIZZARD = 26607
local SPELL_BERSERK = 26662

local SPELL_ARCANEBURST = 568

local SPELL_EXPLODEBUG = 804
local SPELL_HEAL_BROTHER = 7393
local FACTION_MONSTER = 14
local FACTION_CREATURE = 7 -- SharedDefines.h:224
local ENTRY_BUG_1 = 15316
local ENTRY_BUG_2 = 15317
local ABUSE_BUG_RANGE = 20

local SOUND_VL_AGGRO = 8657
local SOUND_VL_KILL = 8658
local SOUND_VL_DEATH = 8659

local timers = {}
local flags = {}
local bugState = {}

local function cancelTimers(guid)
    local per = timers[guid]
    if per then
        for _, id in pairs(per) do
            RemoveEventById(id)
        end
        timers[guid] = nil
    end
    flags[guid] = nil
    bugState[guid] = nil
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

-- C++ HandleBugs (boss_twinemperors.cpp:348-371) + RespawnNearbyBugsAndGetOne
-- (:315-346) + veklor CastSpellOnBug (:523-527): every 2000ms (BugsTimer)
-- scan entries 15316/15317 within 150y; dead bugs respawn first
-- (Respawn + FACTION_CREATURE + RemoveAllAuras, PORTED 2026-10-24),
-- then a live bug within 20y
-- (ABUSE_BUG_RANGE) is picked with the C++ rand32()%4 == 0 replacement
-- rule, then SetFaction(FACTION_MONSTER) + AddAura(SPELL_EXPLODEBUG) +
-- SetFullHealth (SetHealth(GetMaxHealth())); abuse timer
-- urand(10000,17000), 1000ms retry on no pick. Veknilash's twin leg
-- PORTED 2026-10-24 (boss_veknilash.lua onBugsTick): same machine
-- + bug:EngageWithTarget(current victim) in C++ order.
local function onBugsTick(creature, guid)
    local st = bugState[guid]
    if st == nil then
        return
    end
    -- C++ RespawnNearbyBugsAndGetOne (:315-346): every bugs tick, dead
    -- bugs of either entry within 150y respawn at full health at home,
    -- faction restored to FACTION_CREATURE and auras cleared, before
    -- the abuse pick below (C++ order: respawn scan, then pick).
    for _, entry in ipairs({ENTRY_BUG_1, ENTRY_BUG_2}) do
        for _, bug in ipairs(creature:GetCreaturesInGrid(entry, 150)) do
            if bug:IsDead() then
                bug:Respawn()
                bug:SetFaction(FACTION_CREATURE)
                bug:RemoveAllAuras()
            end
        end
    end
    if st.abuse > 2000 then
        st.abuse = st.abuse - 2000
    else
        local pick = nil
        for _, entry in ipairs({ENTRY_BUG_1, ENTRY_BUG_2}) do
            for _, bug in ipairs(creature:GetCreaturesInGrid(entry, 150)) do
                if not bug:IsDead() and creature:GetDistance(bug) - creature:GetCombatReach() - bug:GetCombatReach() < ABUSE_BUG_RANGE then
                    if pick == nil or math.random(0, 3) == 0 then
                        pick = bug
                    end
                end
            end
        end
        if pick ~= nil then
            pick:SetFaction(FACTION_MONSTER)
            pick:AddAura(SPELL_EXPLODEBUG)
            pick:SetHealth(pick:GetMaxHealth())
            st.abuse = math.random(10000, 17000)
        else
            st.abuse = 1000
        end
    end
    schedule(guid, "bugs", 2000, function()
        onBugsTick(creature, guid)
    end)
end

-- C++ ShadowBolt arm (boss_twinemperors.cpp:544-552): cast only
-- when the victim is within 45y (else MoveChase at VEKLOR_DIST
-- 20 — motion leg, no bridge); the 2s re-arm is unconditional
-- on both arms.
local function onShadowBolt(creature, guid)
    local victim = creature:GetVictim()
    local victimReach = 1.5
    if victim and victim:GetObjectType() ~= "Player" then
        victimReach = victim:GetCombatReach()
    end
    if victim and creature:GetDistance(victim) - creature:GetCombatReach() - victimReach < 45 then -- IsWithinDist twin (Object.cpp:1233; player reach 1.5)
        creature:CastSpell(victim, SPELL_SHADOWBOLT)
    end
    schedule(guid, "sb", 2000, function()
        onShadowBolt(creature, guid)
    end)
end

-- C++ Blizzard arm (boss_twinemperors.cpp:554-560): SelectTarget
-- Random,0,45.0f,true -> DoCast(target, SPELL_BLIZZARD), init
-- urand(15000,20000), re-arm 15000 + rand32()%15000 ([15000,
-- 29999]). The 45y eligibility gate is bridged (IsWithinDist —
-- garaxxas precedent).
local function onBlizzard(creature, guid)
    local candidates = {}
    for _, p in ipairs(creature:GetAITargets()) do
        if p:GetObjectType() == "Player" and not p:IsDead()
                and creature:GetDistance(p) - creature:GetCombatReach() - 1.5 < 45 then -- IsWithinDist twin (Object.cpp:1233; player reach 1.5)
            candidates[#candidates + 1] = p
        end
    end
    if #candidates > 0 then
        creature:CastSpell(candidates[math.random(#candidates)], SPELL_BLIZZARD)
    end
    schedule(guid, "blizzard", math.random(15000, 29999), function()
        onBlizzard(creature, guid)
    end)
end

-- C++ CheckEnrage: DoCast(me, SPELL_BERSERK) at 15min, re-armed
-- to 60min. The IsNonMeleeSpellCast gate is PORTED as a 500ms
-- IsCasting defer (doan precedent): while casting, C++ leaves
-- EnrageTimer at 0, i.e. retries on the next tick, so the port
-- re-checks every 500ms and only re-arms 60min after casting.
local function onBerserk(creature, guid)
    if creature:IsCasting() then
        schedule(guid, "berserk", 500, function()
            onBerserk(creature, guid)
        end)
        return
    end
    creature:CastSpell(creature, SPELL_BERSERK)
    schedule(guid, "berserk", 3600000, function()
        onBerserk(creature, guid)
    end)
end

-- C++ Arcane Burst arm (boss_twinemperors.cpp:562-567):
-- SelectTarget MinDistance, 0, NOMINAL_MELEE_RANGE (5.0f),
-- playerOnly=true -> DoCast(target, SPELL_ARCANEBURST) 1-arg
-- (non-triggered); 1s init; re-arm 5s only on a successful cast
-- (on no target the timer is left <= diff, retried next UpdateAI
-- tick — emulated as a bounded 500ms retry poll, the krosh
-- distance-poller idiom).
local function onArcaneBurst(creature, guid)
    local nearest, nearestDist = nil, nil
    local reach = creature:GetCombatReach()
    for _, p in ipairs(creature:GetAITargets()) do
        if p:GetObjectType() == "Player" and not p:IsDead() then
            local d = creature:GetDistance(p)
            if d - reach - 1.5 < 5.0 and (nearestDist == nil or d < nearestDist) then -- IsWithinCombatRange gate (Unit.cpp:583): center < 5.0 + both reaches; player reach 1.5
                nearest, nearestDist = p, d
            end
        end
    end
    local delay = 500
    if nearest then
        creature:CastSpell(nearest, SPELL_ARCANEBURST)
        delay = 5000
    end
    schedule(guid, "arcaneburst", delay, function()
        onArcaneBurst(creature, guid)
    end)
end

local function onEnterCombat(event, creature, target)
    local guid = creature:GetGUIDLow()
    cancelTimers(guid)
    flags[guid] = {}
    bugState[guid] = {abuse = math.random(10000, 17000)}
    schedule(guid, "bugs", 2000, function()
        onBugsTick(creature, guid)
    end)
    -- C++ base JustEngagedWith calls BossAI::JustEngagedWith first
    -- (boss_twinemperors.cpp:152-154) — SetBossState(DATA_TWIN_EMPERORS,
    -- IN_PROGRESS); the sound + other-twin pull follow.
    creature:SetBossState(DATA_TWIN_EMPERORS, BOSS_STATE_IN_PROGRESS)
    -- C++ JustEngagedWith: DoPlaySoundToSet(me, SOUND_VL_AGGRO 8657)
    -- behind the !pOtherBoss->IsInCombat() gate (cross-AI — no
    -- bridge); per-creature port.
    creature:PlayDirectSound(SOUND_VL_AGGRO)
    schedule(guid, "sb", 1, function()
        onShadowBolt(creature, guid)
    end)
    schedule(guid, "arcaneburst", 1000, function()
        onArcaneBurst(creature, guid)
    end)
    schedule(guid, "blizzard", math.random(15000, 20000), function()
        onBlizzard(creature, guid)
    end)
    schedule(guid, "berserk", 900000, function()
        onBerserk(creature, guid)
    end)
    creature:SetCombatPulseDelay(5) -- BossAI::_JustEngagedWith arm 1 (ScriptedCreature.cpp:540)
    creature:DoZoneInCombat() -- BossAI::_JustEngagedWith me-form arm (ScriptedCreature.cpp:542)
    -- C++ boss_twinemperors.cpp:165: JustEngagedWith pulls the other
    -- twin into the fight when it is not yet in combat
    -- (!pOtherBoss->IsInCombat() gate). GetOtherBoss resolves to the
    -- FindNearestCreature(ENTRY_VEKNILASH, 150.0) idiom (the same one
    -- onDamageTaken uses); the otherAI->AttackStart(who) leg has no
    -- bridge; PORTED 2026-10-24: other:EngageWithTarget(target) in
    -- C++ order before other:DoZoneInCombat(). No recursion: the
    -- twin's own event-1 handler hits the same gate and finds this
    -- creature already in combat.
    local other = creature:FindNearestCreature(ENTRY_VEKNILASH, 150.0)
    if other ~= nil and not other:IsInCombat() then
        -- C++ order (boss_twinemperors.cpp:164-166): AttackStart(who)
        -- then DoZoneInCombat. EngageWithTarget is the aggro funnel
        -- for the AttackStart leg (the sibling's custom MoveChase
        -- 20 yd standoff for veklor is not modeled — engine chase).
        -- boss_twinemperors.cpp:593 AttackStart targetable gate.
        if target ~= nil and target:IsTargetableForAttack() then
            other:EngageWithTarget(target)
        end
        other:DoZoneInCombat()
    end
end

local function onLeaveCombat(event, creature)
    cancelTimers(creature:GetGUIDLow())
end

local function onReset(event, creature)
    cancelTimers(creature:GetGUIDLow())
    -- C++ TwinReset _Reset() leg (boss_twinemperors.cpp:104-108):
    -- alive-gated and != DONE-gated (ScriptedCreature.cpp:499-511;
    -- moroes/algalon precedent).
    if creature:IsAlive() and creature:GetBossState(DATA_TWIN_EMPERORS) ~= BOSS_STATE_DONE then
        creature:SetBossState(DATA_TWIN_EMPERORS, BOSS_STATE_NOT_STARTED)
    end
    -- C++ boss_veklorAI::Reset() :520: ApplySpellImmune(0,
    -- IMMUNITY_DAMAGE, SPELL_SCHOOL_MASK_NORMAL=1, true) — Vek'lor is
    -- immune to physical damage (Vek'nilash takes the magic side).
    creature:ApplySpellImmune(0, 3, 1, true)
end

-- C++ KilledUnit: DoPlaySoundToSet(me, SOUND_VL_KILL 8658), ungated.
local function onKilledUnit(event, creature, victim)
    creature:PlayDirectSound(SOUND_VL_KILL)
end

-- C++ JustDied: DoPlaySoundToSet(me, SOUND_VL_DEATH 8659) behind the
-- cross-AI DontYellWhenDead latch (no cross-AI bridge — plays
-- per-creature); _JustDied() PORTED as the ev4 DONE leg
-- (creature:SetBossState, lua_creature_events.go:5917; C++ order:
-- other-twin kill, sound, _JustDied).
local function onDied(event, creature, killer)
    creature:PlayDirectSound(SOUND_VL_DEATH)
    creature:SetBossState(DATA_TWIN_EMPERORS, BOSS_STATE_DONE)
    cancelTimers(creature:GetGUIDLow())
end

-- C++ boss_twinemperorsAI::DamageTaken (boss_twinemperors.cpp:115-128):
-- the struck twin mirrors a health-proportional share of the hit onto
-- the other twin (dPercent from own max health, odmg from the twin's max
-- health, (int) truncation); fires on every hit incl. the killing blow,
-- so no postDamage guard. The setDeathState(JUST_DIED) leg has no
-- bridge (engine-side death handling) and stays out; the
-- UNIT_DYNFLAG_LOOTABLE leg on the mirror-killed twin PORTS via
-- other:SetFlag(79, 0x0001) (field 79 honored, lua_creature_events.go;
-- opera + eredar-twins precedents) — old "no bridge" claim retracted
-- 2026-10-22.
local function onDamageTaken(event, creature, attacker, damage)
    local other = creature:FindNearestCreature(ENTRY_VEKNILASH, 150.0)
    if other == nil then
        return
    end
    local maxHealth = creature:GetMaxHealth()
    if maxHealth == 0 then
        return
    end
    local odmg = math.floor(damage / maxHealth * other:GetMaxHealth())
    local ohealth = other:GetHealth() - odmg
    local mirrorKilled = ohealth <= 0 -- unclamped, C++ :122
    if ohealth < 0 then
        ohealth = 0
    end
    other:SetHealth(ohealth)
    -- C++ boss_twinemperors.cpp:124-128: the mirror-killed twin gets
    -- UNIT_DYNFLAG_LOOTABLE (the setDeathState leg has no bridge).
    if mirrorKilled then
        other:SetFlag(UNIT_DYNAMIC_FLAGS, UNIT_DYNFLAG_LOOTABLE)
    end
end

-- C++ boss_twinemperorsAI::SpellHit (boss_twinemperors.cpp:176-201):
-- fires on the twin HIT by 7393 (only veklor is ever hit — VN casts
-- it, VL never does); caster == me returns early. The heal spell's
-- own effect resolves engine-side; this arm adds the rebalance:
-- mult = larger max / smaller max (inverted when my max is smaller),
-- largerAmount = (uint32)(30000*mult - 30000), added to the
-- larger-max twin's health, capped at its max (equal maxima -> the
-- else leg adds 0 to the other twin, a no-op).
local function onSpellHit(event, creature, caster, spellId)
    if spellId ~= SPELL_HEAL_BROTHER then
        return
    end
    if caster ~= nil and caster:GetGUID() == creature:GetGUID() then
        return
    end
    local other = creature:FindNearestCreature(ENTRY_VEKNILASH, 150.0)
    if other == nil then
        return
    end
    local mytotal, histotal = creature:GetMaxHealth(), other:GetMaxHealth()
    if mytotal == 0 or histotal == 0 then
        return
    end
    local mult = mytotal / histotal
    if mult < 1 then
        mult = 1 / mult
    end
    local largerAmount = math.floor(30000 * mult - 30000)
    if mytotal > histotal then
        creature:SetHealth(math.min(mytotal, creature:GetHealth() + largerAmount))
    else
        other:SetHealth(math.min(histotal, other:GetHealth() + largerAmount))
    end
end

RegisterCreatureEvent(ENTRY, 1, onEnterCombat)
RegisterCreatureEvent(ENTRY, 2, onLeaveCombat)
RegisterCreatureEvent(ENTRY, 3, onKilledUnit)
RegisterCreatureEvent(ENTRY, 4, onDied)
RegisterCreatureEvent(ENTRY, 9, onDamageTaken)
RegisterCreatureEvent(ENTRY, 23, onReset)
RegisterCreatureEvent(ENTRY, 14, onSpellHit)
