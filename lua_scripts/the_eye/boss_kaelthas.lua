-- Kael'thas Sunstrider and advisors (The Eye, Tempest Keep) --
-- Lua port of src/server/scripts/Outland/TempestKeep/Eye/
-- boss_kaelthas.cpp (9 scripts registered from
-- AddSC_boss_kaelthas(): boss_kaelthas, boss_thaladred_the_
-- darkener, boss_lord_sanguinar, boss_grand_astromancer_
-- capernian, boss_master_engineer_telonicus, npc_kael_
-- flamestrike, npc_phoenix_tk, npc_phoenix_egg_tk,
-- spell_kael_gravity_lapse).
-- Second boss in The Eye set per outland_script_loader.cpp
-- order (boss_alar, boss_kaelthas, boss_void_reaver, boss_
-- high_astromancer_solarian).
-- Entries (the_eye.h, verifiable from the C++ sources):
-- NPC_KAELTHAS = 19622 (DATA_KAELTHAS = 0), NPC_THALADRED =
-- 20064, NPC_SANGUINAR = 20060, NPC_CAPERNIAN = 20062,
-- NPC_TELONICUS = 20063 (instance OnCreatureCreate maps
-- these to the advisor GUIDs used by the instance script,
-- verified in instance_the_eye.cpp). The creature_template
-- ScriptName bindings are DB-side (no TDB in this workspace).
-- Talk lines used: Kael'thas — SAY_SLAY = 9 (kill — the C++
-- KilledUnit talks unconditionally, no player gate,
-- gargolmar precedent, C++-exact), SAY_DEATH = 13 (death —
-- fired from the C++ JustDied, C++-exact); advisors —
-- SAY_THALADRED_AGGRO = 0 / SAY_SANGUINAR_AGGRO = 0 /
-- SAY_CAPERNIAN_AGGRO = 0 / SAY_TELONICUS_AGGRO = 0 (pull —
-- fired from the C++ JustEngagedWith, C++-exact). All other
-- Kael'thas talks (SAY_INTRO 0 / SAY_INTRO_CAPERNIAN 1 /
-- SAY_INTRO_TELONICUS 2 / SAY_INTRO_THALADRED 3 /
-- SAY_INTRO_SANGUINAR 4 / SAY_PHASE2_WEAPON 5 /
-- SAY_PHASE3_ADVANCE 6 / SAY_PHASE4_INTRO2 7 /
-- SAY_PHASE5_NUTS 8 / SAY_MIND_CONTROL 10 /
-- SAY_GRAVITY_LAPSE 11 / SAY_SUMMON_PHOENIX 12 /
-- EMOTE_PYROBLAST 14) and advisor death talks (SAY_THALADRED_
-- DEATH 1 / SAY_SANGUINAR_DEATH 1 / SAY_CAPERNIAN_DEATH 1 /
-- SAY_TELONICUS_DEATH 1 — all gated on _hasRessurrected, set
-- only by the SPELL_RESSURECTION SpellHit from Kael'thas's
-- instance-driven phase machine) never fire in this model —
-- solarian SAY_SUMMON1/2 precedent, documented only.
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat, 3
-- OnTargetDied, 4 OnDied, 9 OnDamageTaken, 23 OnReset, 27
-- MoveInLineOfSight. Kael'thas's DamageTaken PHASE_NONE SetTarget leg
-- IS ported (event 9, kaelPreEncounter per-GUID latch below — the old
-- "does not override DamageTaken / no event 9" claim was wrong;
-- boss_kaelthas.cpp overrides DamageTaken). The 50% transition arm
-- (_hasFullPower latch + HealthBelowPctDamaged + AttackStop +
-- InterruptNonMeleeSpells + CancelEventGroup x2 +
-- SetPhase(PHASE_TRANSITION) + SetReactState(REACT_PASSIVE) +
-- MovePoint) stays out: AttackStop/SetReactState are bridged but the
-- transition choreography (SetPhase, MovePoint, event-group cancel,
-- spell interrupt) has no bearer, so a lone-leg port would fabricate
-- phase behavior. The advisors' DamageTaken fake-death latch stays out
-- on its real blockers, not missing display/stand/flag/health bridges
-- (SetStandState/SetHealth/SetFlag are all bridged, as are
-- ModifyAuraState, ClearComboPointHolders and ClearAllReactives): no
-- RemoveAllAurasOnDeath bridge, the resurrection machine
-- (SPELL_RESSURECTION SpellHit -> EVENT_DELAYED_RESSURECTION) is
-- PORTED below (advisorSpellHit, dormant until Kael's phase
-- machine casts 36450), and the JustDied(killer) ->
-- Kael DoAction(ACTION_ACTIVE_ADVISOR) relay has no bearer (Lua ev4
-- fires only on real death).
-- Timers via a 1s CreateLuaEvent pump (a port of UpdateAI in
-- C++ arm order); melee is engine-driven in Go (creature
-- combat tick), like C++ DoMeleeAttackIfReady. C++ DoCast
-- default is triggered=false (vaelastrasz convention):
-- creature:CastSpell(target, spell) = non-triggered DoCast,
-- creature:CastSpell(target, spell, true) = TRIGGERED DoCast,
-- creature:CastSpell(nil, spell) = DoCastVictim.
-- Fight shape (C++-exact for all modeled arms): the
-- advisorbase_ai UpdateAI (the UpdateAI in each advisor runs
-- advisorbase_ai::UpdateAI first) is unmodeled — its only
-- event (EVENT_DELAYED_RESSURECTION) rides the unmodeled
-- resurrection machine; the advisorbase_ai Reset() UNIT_
-- STAND_STATE / UNIT_FLAG_NON_ATTACKABLE arms and the kael-
-- evade arm (kael->AI()->EnterEvadeMode when DATA_KAELTHAS
-- is IN_PROGRESS) have no instance bridge (stand/flag bridges exist
-- since the 2026-10-20 standstate strip, but the machine's revive
-- trigger — Kael'thas's SPELL_RESSURECTION SpellHit — rides the
-- instance-driven phase machine, so the arms stay out);
-- MoveInLineOfSight / AttackStart _inFakeDeath /
-- NON_ATTACKABLE guards collapse into the pump (sight leg is the Go
-- aggro-scan flag guard, creaturemotion.go:4258; HasFlag bridged
-- 2026-10-23 but no Lua arm needs it); JustDied kael->AI()->DoAction(
-- ACTION_ACTIVE_ADVISOR): ev38 dispatch is bridged
-- (lua_creature_events.go:802) and the lookup is bridged
-- (creature:GetInstanceCreature(DATA_KAELTHAS), :5865), but the sole
-- consumer — Kael's ACTION_ACTIVE_ADVISOR arm, boss_kaelthas.cpp:509-544 —
-- is the unported phase machine, so the call would fire into no handler.
-- Thaladred (20064): OnEnterCombat(1): Talk(SAY_THALADRED_
-- AGGRO) + JustEngagedWith AddThreat(who, 5000000.0f) PORTED
-- (anonymous EnterCombat handler below) + 1s pump (C++ arm
-- order, gaze first): gaze — 100 init then 8500: random threat-list
-- unit pick (victim eligible, position 0) +
-- ResetAllThreat (ResetThreatList twin) + AddThreat(5000000) +
-- Talk(EMOTE_THALADRED_GAZE 2, pick); no pick leaves the timer
-- at <=1000 for a next-tick retry (C++ leaves Gaze_Timer <= diff
-- when SelectTarget returns nil). Pump order: silence — 20000
-- init then 20000:
-- DoCastVictim(SPELL_SILENCE 30225); rend — 4000 init then
-- 4000: DoCastVictim(SPELL_REND 36965); psychic blow — 10000
-- init then 20000+rand()%5000: DoCastVictim(SPELL_PSYCHIC_
-- BLOW 10689).
-- Sanguinar (20060): OnEnterCombat(1): Talk(SAY_SANGUINAR_
-- AGGRO) + 1s pump: bellowing roar — 20000 init then
-- 25000+rand()%10000: DoCastVictim(SPELL_BELLOWING_ROAR
-- 40636).
-- Capernian (20062): OnEnterCombat(1): Talk(SAY_CAPERNIAN_
-- AGGRO) + 1s pump (C++-exact arm order): fireball — 2000
-- init then 4000: DoCastVictim(SPELL_CAPERNIAN_FIREBALL
-- 36971); conflagration — 20000 init then 10000+rand()%5000:
-- random threat-list unit (victim eligible, position 0);
-- if the target is within 30yd (creature:GetDistance,
-- C++-exact) DoCast(target, SPELL_CONFLAGRATION 37018),
-- else DoCastVictim. The arcane explosion arm (5000 init
-- then 4000+rand()%2000, fired only when a threat-list
-- victim is in melee range): creature:GetAITargets() is the
-- bridged threat list (lua_creature_events.go); melee range
-- is the 5-yd GetDistance stand-in (venoxis/gruul convention).
-- GetAITargets is threat-SORTED while C++ iterates the list
-- unsorted, so a first-match pick may name a different melee
-- victim than C++ — documented delta, same class as the
-- putricide GetAITargets retarget. The
-- AttackStart MoveChase(CAPERNIAN_DISTANCE 20.0f) arm has no
-- movement bridge — unmodeled. Capernian deals no melee
-- damage (no DoMeleeAttackIfReady in C++ — C++-exact).
-- Telonicus (20063): OnEnterCombat(1): Talk(SAY_TELONICUS_
-- AGGRO) + 1s pump (C++-exact arm order): bomb — 10000 init
-- then 25000: DoCastVictim(SPELL_BOMB 37036); remote toy —
-- 5000 init then 10000+rand()%5000: DoCast on a random threat-list
-- unit (SPELL_REMOTE_TOY 37027, victim eligible, position 0).
-- npc_kael_flamestrike — no Talk arms (its AI only casts
-- SPELL_FLAME_STRIKE_VIS 36730 then SPELL_FLAME_STRIKE_DMG
-- 36731 5s later and kills itself); it is spawned only by
-- the unmodeled EVENT_FLAMESTRIKE DoCast machine (driver
-- unmodeled — the SummonCreature bridge itself is live) —
-- documented only, no
-- registration. npc_phoenix_tk (21362) — no Talk arms (its
-- AI self-buffs SPELL_BURN 36720, drains 4500-5500 health
-- per 2s cycle, and summons NPC_PHOENIX_EGG 21364 on
-- death); spawned only by the unmodeled SPELL_PHOENIX_
-- ANIMATION 36723 machine (driver unmodeled — the SummonCreature
-- bridge itself is live) — its JustDied egg summon is PORTED
-- below (tick 386, dormant until the driver lands).
-- npc_phoenix_egg_tk (21364) — no Talk arms (15s rebirth timer
-- summoning NPC_PHOENIX 21362 — driver unmodeled, summon bridge
-- live); spawned only by the phoenix's
-- JustDied (summon chain, unreachable) — its JustSummoned
-- AddThreat + SPELL_REBIRTH leg is PORTED below (dormant until the
-- 15s timer lands). spell_kael_gravity_lapse (25 teleport spells
-- 35966-35990 + SPELL_GRAVITY_LAPSE_PERIODIC 34480 /
-- SPELL_GRAVITY_LAPSE_FLIGHT_AURA 39432) — PORTED below (ev4
-- counter reset + ev5 per-target arm; the "no SpellScript bridge"
-- note was stale — ev5 ports OnEffectHitTarget SpellScript arms,
-- 60533/39142 precedents). DORMANT until the phase-4 machine
-- casts 35941 and Spell.dbc ships the records.
-- Kael'thas himself (19622): the whole phase machine is
-- unmodeled — DoAction chains (ACTION_START_ENCOUNTER /
-- ACTION_PREPARE_ADVISORS / ACTION_ACTIVE_ADVISOR /
-- ACTION_SCHEDULE_COMBAT_EVENTS) are cross-creature /
-- instance-driven; ev38 dispatch, SetBossState, GetBossState, GetGuidData
-- and GetInstanceCreature are all bridged (lua_creature_events.go:802,
-- :5802, :5821, :5855, :5865), but the consumer bodies are the unported
-- phase machine (GO statue/window arms have no instance-GetGameObject
-- bridge; PREPARE_ADVISORS stays out on its missing GetGuidData latch
-- (ACTION_START_ENCOUNTER driver, instance-driven, unmodeled) — the
-- EnterEvadeMode + MoveTo/ev28 MovementInform bridges are live
-- (lua_creature_events.go:5200/:4989, kalecgos precedent); the 7-weapon summon
-- machine (SPELL_SUMMON_WEAPONS 36976 + SPELL_SUMMON_
-- WEAPONA-G 36958-36964 — driver unmodeled, summon bridge live;
-- the JustSummoned engage leg is PORTED below, dormant); the EVENT_
-- RESUME path after the phase-5 transition MovePoints (rides
-- the unported transition machine; MoveTo/ev28 bridged); gravity
-- lapse / nether beam / pyroblast / mind control / phoenix
-- summon / flamestrike pump arms all ride the instance-
-- phased event machine; the 50% DamageTaken transition
-- latch (MovePoint POINT_START_TRANSITION) rides the unported
-- transition machine (MoveTo/ev28 bridged); BossAI ctor/_Reset()/JustReachedHome()/
-- JustSummoned() summons.Summon bookkeeping (DATA_KAELTHAS = 0) has no
-- instance-script bridge (instance_the_eye.cpp stays in the
-- no-instance-script-bridge queue); the JustSummoned engage leg is
-- PORTED below (kaelJustSummoned, dormant). Melee engine-driven.

local SPELL_SILENCE = 30225
local SPELL_REND = 36965
local SPELL_PSYCHIC_BLOW = 10689
local SPELL_BELLOWING_ROAR = 40636
local SPELL_CAPERNIAN_FIREBALL = 36971
local SPELL_CONFLAGRATION = 37018
local SPELL_ARCANE_EXPLOSION = 36970 -- boss_kaelthas.cpp:158 (capernian)
local SPELL_BOMB = 37036
local SPELL_REMOTE_TOY = 37027
local SPELL_RESSURECTION = 36450 -- boss_kaelthas.cpp:84
local SPELL_REBIRTH = 41587 -- boss_kaelthas.cpp:167

local KAEL_SAY_SLAY = 9
local KAEL_SAY_DEATH = 13

local ENTRY_KAELTHAS = 19622
local UNIT_FIELD_FLAGS = 59
local UNIT_FLAG_NOT_SELECTABLE = 0x02000000
local UNIT_FLAG_STUNNED = 0x00040000 -- UnitDefines.h:142
local UNIT_STAND_STATE_STAND = 0 -- UnitDefines.h:33
local NPC_PHOENIX = 21362 -- boss_kaelthas.cpp:172
local ENTRY_THALADRED = 20064
local ENTRY_SANGUINAR = 20060
local ENTRY_CAPERNIAN = 20062
local ENTRY_TELONICUS = 20063

local combatTimers = {}
local combatStates = {}
local advisorResurrected = {}
local advisorResTimers = {}

local function cancelCombatPump(guid)
    local id = combatTimers[guid]
    if id then
        RemoveEventById(id)
        combatTimers[guid] = nil
    end
end

local function fullReset(guid)
    cancelCombatPump(guid)
    local resId = advisorResTimers[guid]
    if resId then
        RemoveEventById(resId)
        advisorResTimers[guid] = nil
    end
    advisorResurrected[guid] = nil
    combatStates[guid] = nil
end

-- C++ SelectTarget(Random, 0): any threat-list unit, victim
-- eligible (position 0 = no skip); dead filtered (the threat
-- manager drops them, solarian-missiles precedent).
local function randomThreatUnit(creature)
    local pool = {}
    for _, t in ipairs(creature:GetAITargets()) do
        if not t:IsDead() then
            pool[#pool + 1] = t
        end
    end
    if #pool == 0 then
        return nil
    end
    return pool[math.random(#pool)]
end

-- Kael'thas (19622): the phase machine is unmodeled (see
-- header); the ported bridgeable arms are the two Talk arms,
-- the two pre-encounter SetTarget arms (MoveInLineOfSight
-- / DamageTaken PHASE_NONE legs, per-GUID latch below) and the
-- inherited BossAI engage-base arms (ev1 below).
-- C++ boss_kaelthasAI has NO JustEngagedWith override: the inherited
-- BossAI base runs on engage (shattered-executioner precedent);
-- instance legs (SetBossState/setActive/ScheduleTasks) stay out.
RegisterCreatureEvent(ENTRY_KAELTHAS, 1, function(_, creature)
    creature:SetCombatPulseDelay(5) -- BossAI::_JustEngagedWith arm 1 (ScriptedCreature.cpp:540)
    creature:DoZoneInCombat() -- BossAI::_JustEngagedWith me-form arm (ScriptedCreature.cpp:542; sapphiron precedent)
end)

-- C++ KilledUnit: Talk(SAY_SLAY) unconditionally (no player
-- gate, C++-exact).
RegisterCreatureEvent(ENTRY_KAELTHAS, 3, function(_, creature)
    creature:Talk(KAEL_SAY_SLAY)
end)

-- C++ JustDied (boss_kaelthas.cpp:656-660): Talk(SAY_DEATH);
-- _JustDied() -> SetBossState(DATA_KAELTHAS 0, DONE) PORTED below.
RegisterCreatureEvent(ENTRY_KAELTHAS, 4, function(_, creature)
    creature:Talk(KAEL_SAY_DEATH)
    creature:SetBossState(0, 3) -- DATA_KAELTHAS, DONE (boss_kaelthas.cpp:656-660)
end)

-- Kael'thas (19622): pre-encounter visual-target arms
-- (boss_kaelthas.cpp:561-585). The PHASE_NONE gate is modeled
-- as a per-GUID latch (the instance-driven phase machine is
-- unmodeled — see header): each arm fires once, then clears the
-- latch exactly where C++ advances out of PHASE_NONE.
local kaelPreEncounter = {}

-- C++ MoveInLineOfSight (boss_kaelthas.cpp:561): PHASE_NONE +
-- IsValidAttackTarget(who) + target within 30yd -> DoAction (latent,
-- phase machine unported) + SetInCombatWith (no bridge) +
-- AddThreat(who, 0.0f) + SetTarget(who), in C++ order.
RegisterCreatureEvent(ENTRY_KAELTHAS, 27, function(_, creature, unit)
    local guid = creature:GetGUIDLow()
    if kaelPreEncounter[guid] == false then
        return
    end
    if unit ~= nil and creature:IsValidAttackTarget(unit) then
        local targetReach = 1.5
        if unit:GetObjectType() ~= "Player" then
            targetReach = unit:GetCombatReach()
        end
        if creature:GetDistance(unit) - creature:GetCombatReach() - targetReach < 30.0 then -- IsWithinDistInMap (Object.cpp:1238), reach-exact
            creature:AddThreat(unit, 0)
            creature:SetTarget(unit)
            kaelPreEncounter[guid] = false
        end
    end
end)

-- C++ DamageTaken: PHASE_NONE + attacker -> SetTarget(attacker)
-- (the 50% transition machine — MovePoint / AttackStop legs —
-- has no bearer; documented in the header).
RegisterCreatureEvent(ENTRY_KAELTHAS, 9, function(_, creature, attacker)
    local guid = creature:GetGUIDLow()
    if kaelPreEncounter[guid] == false then
        return
    end
    if attacker ~= nil then
        creature:SetTarget(attacker)
        kaelPreEncounter[guid] = false
    end
end)

-- C++ boss_kaelthasAI::Reset (boss_kaelthas.cpp:454-464) in C++ order:
-- RemoveFlag NOT_SELECTABLE (:458) + EmoteState NONE (:459) +
-- SetDisableGravity(false) (:460) + SetTarget empty (:461) +
-- SetObjectScale(1.0) (:462); the DoAction PREPARE_ADVISORS leg and BossAI::Reset bookkeeping stay out
-- (ev38 dispatch bridged; sender is Kael's own Reset self-call at
-- boss_kaelthas.cpp:457, but the leg body needs the GetGuidData latch
-- from ACTION_START_ENCOUNTER (instance-driven, unmodeled); GetGuidData
-- + EnterEvadeMode are both bridged (header), so the leg stays out on
-- the missing latch, not the bridges).
-- The scale/gravity/emote writes are native-value idempotent at spawn
-- (ev23 fires ahead of spawn too); the SIZE_INCREASE ladder (:827-847)
-- stays out -- it fires from MovementInform POINT_TRANSITION_CENTER_
-- ASCENDING (:601-610) of the unported transition machine (MoveTo +
-- ev28 are bridged, kalecgos precedent). Latch clear is Lua
-- bookkeeping, not a C++ arm.
RegisterCreatureEvent(ENTRY_KAELTHAS, 23, function(_, creature)
    creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NOT_SELECTABLE)
    creature:EmoteState(0)
    creature:SetDisableGravity(false)
    creature:SetTarget()
    creature:SetScale(1.0)
    kaelPreEncounter[creature:GetGUIDLow()] = nil
end)

-- C++ boss_kaelthasAI::JustSummoned (boss_kaelthas.cpp:644-655):
-- a non-phoenix summon (one of the 7 weapons) engages a random
-- threat-list target. summons.Summon bookkeeping stays
-- documented-only (no summon-tracking bridge — the syth ev19
-- precedent, boss_darkweaver_syth.lua). DORMANT: the weapons
-- summon only via the unported EVENT_SUMMON_WEAPONS machine
-- (boss_kaelthas.cpp:697-704); Kael summons nothing in this model.
local function kaelJustSummoned(event, creature, summoned)
    if summoned:GetEntry() == NPC_PHOENIX then
        return
    end
    local target = randomThreatUnit(creature)
    if target ~= nil then
        summoned:AttackStart(target)
    end
end
RegisterCreatureEvent(ENTRY_KAELTHAS, 19, kaelJustSummoned)

-- C++ advisorbase_ai::SpellHit (boss_kaelthas.cpp:361-371, shared by
-- all four advisors): SPELL_RESSURECTION (36450) sets
-- _hasRessurrected, clears NOT_SELECTABLE|STUNNED, stands the
-- advisor up, and schedules EVENT_DELAYED_RESSURECTION 2s out.
-- DORMANT until Kael's EVENT_REVIVE_ADVISORS arm casts 36450
-- (boss_kaelthas.cpp:705-709) — the sole producer in the C++ tree;
-- the gate is the spell ID itself, no phase proxy.
local function advisorSpellHit(event, creature, caster, spellId)
    if spellId ~= SPELL_RESSURECTION then
        return
    end
    local guid = creature:GetGUIDLow()
    advisorResurrected[guid] = true
    creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NOT_SELECTABLE + UNIT_FLAG_STUNNED)
    creature:SetStandState(UNIT_STAND_STATE_STAND)
    local oldId = advisorResTimers[guid]
    if oldId then
        RemoveEventById(oldId)
    end
    advisorResTimers[guid] = CreateLuaEvent(function()
        advisorResTimers[guid] = nil
        -- C++ advisorbase_ai::UpdateAI EVENT_DELAYED_RESSURECTION
        -- (boss_kaelthas.cpp:419-437): _inFakeDeath = false (the
        -- fake-death latch itself is unported — header); Target is
        -- DelayRes_Target, never assigned in the C++ file (:328
        -- clear only), so it always falls back to GetVictim();
        -- ResetThreatList + AttackStart + MoveChase + AddThreat 0.
        -- The C++ GetMotionMaster()->Clear() leg is subsumed by the
        -- MoveChase bridge (chase-slot overwrite + follow clear,
        -- lua_creature_events.go:5571).
        creature:ResetAllThreat()
        local target = creature:GetVictim()
        if target ~= nil then
            creature:AttackStart(target)
            creature:MoveChase(target)
            creature:AddThreat(target, 0)
        end
    end, 2000)
end

-- Thaladred the Darkener (20064): C++ UpdateAI in arm order
-- (gaze first; the !UpdateVictim / _inFakeDeath early return
-- collapses into the pump) — 1s granularity exact for all
-- C++ timers.
local function thaladredTick(creature, guid)
    local st = combatStates[guid]
    if not st then
        return
    end

    -- 0. Gaze arm: 100 init then 8500 re-arm; random threat-list
    -- unit pick + ResetAllThreat + AddThreat(5000000) + Talk(2, pick).
    if st.gaze <= 1000 then
        local pick = randomThreatUnit(creature)
        if pick ~= nil then
            creature:ResetAllThreat()
            creature:AddThreat(pick, 5000000)
            creature:Talk(2, pick)
            st.gaze = 8500
        end
    else
        st.gaze = st.gaze - 1000
    end

    -- 1. Silence arm: DoCastVictim(SPELL_SILENCE), 20000 init
    -- then 20000 re-arm (C++-exact).
    if st.silence <= 1000 then
        creature:CastSpell(nil, SPELL_SILENCE)
        st.silence = 20000
    else
        st.silence = st.silence - 1000
    end

    -- 2. Rend arm: DoCastVictim(SPELL_REND), 4000 init then
    -- 4000 re-arm (C++-exact).
    if st.rend <= 1000 then
        creature:CastSpell(nil, SPELL_REND)
        st.rend = 4000
    else
        st.rend = st.rend - 1000
    end

    -- 3. Psychic blow arm: DoCastVictim(SPELL_PSYCHIC_BLOW),
    -- 10000 init then 20000+rand()%5000 re-arm (C++-exact).
    if st.psychicBlow <= 1000 then
        creature:CastSpell(nil, SPELL_PSYCHIC_BLOW)
        st.psychicBlow = 20000 + math.random(0, 4999)
    else
        st.psychicBlow = st.psychicBlow - 1000
    end
end

-- C++ ctor / Initialize() values (the whole schedule lands
-- on OnEnterCombat): gaze 100 PORTED / silence 20000 /
-- rend 4000 / psychic blow 10000. The C++ JustEngagedWith
-- talks SAY_THALADRED_AGGRO + AddThreat(who, 5000000.0f) PORTED
-- (C++ JustEngagedWith order: Talk then AddThreat).
RegisterCreatureEvent(ENTRY_THALADRED, 1, function(_, creature, target)
    local guid = creature:GetGUIDLow()
    cancelCombatPump(guid)
    combatStates[guid] = {
        gaze = 100,
        silence = 20000,
        rend = 4000,
        psychicBlow = 10000,
    }
    creature:Talk(0)
    if target ~= nil then
        creature:AddThreat(target, 5000000)
    end
    combatTimers[guid] = CreateLuaEvent(function()
        thaladredTick(creature, guid)
    end, 1000, 0)
end)
RegisterCreatureEvent(ENTRY_THALADRED, 14, advisorSpellHit)

-- C++ Reset() (called on evade): fullReset — see above.
RegisterCreatureEvent(ENTRY_THALADRED, 2, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- C++ JustDied: SAY_THALADRED_DEATH fires only after the
-- unmodeled resurrection (_hasRessurrected gate) — never
-- fires in this model (solarian precedent); cleanup only
-- (the kael->AI()->DoAction(ACTION_ACTIVE_ADVISOR) arm: ev38 dispatch and
-- the GetInstanceCreature lookup are bridged (lua_creature_events.go:802,
-- :5865), but the sole consumer — Kael's ACTION_ACTIVE_ADVISOR arm,
-- boss_kaelthas.cpp:509-544 — is the unported phase machine, so the call
-- would fire into no handler).
RegisterCreatureEvent(ENTRY_THALADRED, 4, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Eluna's On_Reset fires ahead of OnDied and OnSpawn, so
-- this lands the same Reset() reset as the evade hook.
RegisterCreatureEvent(ENTRY_THALADRED, 23, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Lord Sanguinar (20060): C++ UpdateAI arm — the
-- !UpdateVictim / _inFakeDeath early return collapses into
-- the pump — 1s granularity exact.
local function sanguinarTick(creature, guid)
    local st = combatStates[guid]
    if not st then
        return
    end

    -- Fear arm: DoCastVictim(SPELL_BELLOWING_ROAR), 20000
    -- init then 25000+rand()%10000 re-arm (C++-exact).
    if st.fear <= 1000 then
        creature:CastSpell(nil, SPELL_BELLOWING_ROAR)
        st.fear = 25000 + math.random(0, 9999)
    else
        st.fear = st.fear - 1000
    end
end

-- C++ ctor / Initialize() values: fear 20000. The C++
-- JustEngagedWith talks SAY_SANGUINAR_AGGRO.
RegisterCreatureEvent(ENTRY_SANGUINAR, 1, function(_, creature)
    local guid = creature:GetGUIDLow()
    cancelCombatPump(guid)
    combatStates[guid] = {
        fear = 20000,
    }
    creature:Talk(0)
    combatTimers[guid] = CreateLuaEvent(function()
        sanguinarTick(creature, guid)
    end, 1000, 0)
end)
RegisterCreatureEvent(ENTRY_SANGUINAR, 14, advisorSpellHit)

-- C++ Reset() (called on evade): fullReset — see above.
RegisterCreatureEvent(ENTRY_SANGUINAR, 2, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- C++ JustDied: SAY_SANGUINAR_DEATH fires only after the
-- unmodeled resurrection (_hasRessurrected gate) — never
-- fires in this model (solarian precedent); cleanup only.
RegisterCreatureEvent(ENTRY_SANGUINAR, 4, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Eluna's On_Reset fires ahead of OnDied and OnSpawn, so
-- this lands the same Reset() reset as the evade hook.
RegisterCreatureEvent(ENTRY_SANGUINAR, 23, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Grand Astromancer Capernian (20062): C++ UpdateAI in arm
-- order (arcane explosion arm ported 2026-10-23 — see header; the
-- !UpdateVictim / _inFakeDeath early return collapses into
-- the pump) — 1s granularity exact for all C++ timers.
local function capernianTick(creature, guid)
    local st = combatStates[guid]
    if not st then
        return
    end

    -- 1. Fireball arm: DoCastVictim(SPELL_CAPERNIAN_FIREBALL),
    -- 2000 init then 4000 re-arm (C++-exact).
    if st.fireball <= 1000 then
        creature:CastSpell(nil, SPELL_CAPERNIAN_FIREBALL)
        st.fireball = 4000
    else
        st.fireball = st.fireball - 1000
    end

    -- 2. Conflagration arm: 20000 init then 10000+rand()%5000
    -- re-arm (C++-exact); random threat-list unit —
    -- within 30yd DoCast on the target, else
    -- DoCastVictim (C++ IsWithinDistInMap branch, C++-exact).
    if st.conflagration <= 1000 then
        local target = randomThreatUnit(creature)
        local targetReach = 1.5
        if target and target:GetObjectType() ~= "Player" then
            targetReach = target:GetCombatReach()
        end
        if target and creature:GetDistance(target) - creature:GetCombatReach() - targetReach < 30 then -- IsWithinDistInMap (Object.cpp:1238), reach-exact
            creature:CastSpell(target, SPELL_CONFLAGRATION)
        else
            creature:CastSpell(nil, SPELL_CONFLAGRATION)
        end
        st.conflagration = 10000 + math.random(0, 4999)
    else
        st.conflagration = st.conflagration - 1000
    end

    -- 3. Arcane explosion arm (boss_kaelthas.cpp:1141-1160): 5000 init
    -- then 4000+rand()%2000 re-arm (C++-exact); scan the threat list for
    -- the first victim in melee range and DoCast non-triggered
    -- SPELL_ARCANE_EXPLOSION (36970) on it; no cast when nobody is in
    -- range. Melee range is creature:IsWithinMeleeRange.
    if st.arcaneExplosion <= 1000 then
        local target = nil
        for _, unit in ipairs(creature:GetAITargets()) do
            if creature:IsWithinMeleeRange(unit) then
                target = unit
                break
            end
        end
        if target ~= nil then
            creature:CastSpell(target, SPELL_ARCANE_EXPLOSION)
        end
        st.arcaneExplosion = 4000 + math.random(0, 1999)
    else
        st.arcaneExplosion = st.arcaneExplosion - 1000
    end
end

-- C++ ctor / Initialize() values: fireball 2000 /
-- conflagration 20000 / arcane explosion 5000 (ported 2026-10-23) /
-- Yell 2000 (no yell arm — dead timer). The C++
-- JustEngagedWith talks SAY_CAPERNIAN_AGGRO (the AttackStart
-- MoveChase(CAPERNIAN_DISTANCE) arm has no movement bridge
-- — unmodeled). No melee in C++ (no DoMeleeAttackIfReady).
RegisterCreatureEvent(ENTRY_CAPERNIAN, 1, function(_, creature)
    creature:SetMeleeAttack(false) -- boss_kaelthas.cpp:1109: custom UpdateAI never calls DoMeleeAttackIfReady (cast-only in C++)
    local guid = creature:GetGUIDLow()
    cancelCombatPump(guid)
    combatStates[guid] = {
        fireball = 2000,
        conflagration = 20000,
        arcaneExplosion = 5000,
    }
    creature:Talk(0)
    combatTimers[guid] = CreateLuaEvent(function()
        capernianTick(creature, guid)
    end, 1000, 0)
end)
RegisterCreatureEvent(ENTRY_CAPERNIAN, 14, advisorSpellHit)

-- C++ Reset() (called on evade): fullReset — see above.
RegisterCreatureEvent(ENTRY_CAPERNIAN, 2, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- C++ JustDied: SAY_CAPERNIAN_DEATH fires only after the
-- unmodeled resurrection (_hasRessurrected gate) — never
-- fires in this model (solarian precedent); cleanup only.
RegisterCreatureEvent(ENTRY_CAPERNIAN, 4, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Eluna's On_Reset fires ahead of OnDied and OnSpawn, so
-- this lands the same Reset() reset as the evade hook.
RegisterCreatureEvent(ENTRY_CAPERNIAN, 23, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Master Engineer Telonicus (20063): C++ UpdateAI in arm
-- order (the !UpdateVictim / _inFakeDeath early return
-- collapses into the pump) — 1s granularity exact.
local function telonicusTick(creature, guid)
    local st = combatStates[guid]
    if not st then
        return
    end

    -- 1. Bomb arm: DoCastVictim(SPELL_BOMB), 10000 init then
    -- 25000 re-arm (C++-exact).
    if st.bomb <= 1000 then
        creature:CastSpell(nil, SPELL_BOMB)
        st.bomb = 25000
    else
        st.bomb = st.bomb - 1000
    end

    -- 2. Remote toy arm: 5000 init then 10000+rand()%5000
    -- re-arm (C++-exact); DoCast on a random threat-list unit
    -- (victim eligible, position 0).
    if st.remoteToy <= 1000 then
        local target = randomThreatUnit(creature)
        if target then
            creature:CastSpell(target, SPELL_REMOTE_TOY)
        end
        st.remoteToy = 10000 + math.random(0, 4999)
    else
        st.remoteToy = st.remoteToy - 1000
    end
end

-- C++ ctor / Initialize() values: bomb 10000 / remote toy
-- 5000. The C++ JustEngagedWith talks SAY_TELONICUS_AGGRO.
RegisterCreatureEvent(ENTRY_TELONICUS, 1, function(_, creature)
    local guid = creature:GetGUIDLow()
    cancelCombatPump(guid)
    combatStates[guid] = {
        bomb = 10000,
        remoteToy = 5000,
    }
    creature:Talk(0)
    combatTimers[guid] = CreateLuaEvent(function()
        telonicusTick(creature, guid)
    end, 1000, 0)
end)
RegisterCreatureEvent(ENTRY_TELONICUS, 14, advisorSpellHit)

-- C++ Reset() (called on evade): fullReset — see above.
RegisterCreatureEvent(ENTRY_TELONICUS, 2, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- C++ JustDied: SAY_TELONICUS_DEATH fires only after the
-- unmodeled resurrection (_hasRessurrected gate) — never
-- fires in this model (solarian precedent); cleanup only.
RegisterCreatureEvent(ENTRY_TELONICUS, 4, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

-- Eluna's On_Reset fires ahead of OnDied and OnSpawn, so
-- this lands the same Reset() reset as the evade hook.
RegisterCreatureEvent(ENTRY_TELONICUS, 23, function(_, creature)
    fullReset(creature:GetGUIDLow())
end)

local ENTRY_PHOENIX_TK = 21362
local NPC_PHOENIX_EGG = 21364
-- C++ npc_phoenix_tkAI::JustDied (boss_kaelthas.cpp:1349-1354):
-- summon the egg at own position, 16s timed despawn.
-- Dormant until the SPELL_PHOENIX_ANIMATION driver lands
-- (phoenixes spawn only via that unmodeled machine); entry-keyed
-- dispatch, no RegisterLuaBoss needed (tick-384 void-sentry precedent).
local function phoenixDied(event, creature, killer)
    creature:SummonCreature(NPC_PHOENIX_EGG, 0, 0, 0, 0, 0, 16000)
end
RegisterCreatureEvent(ENTRY_PHOENIX_TK, 4, phoenixDied)

-- C++ npc_phoenix_egg_tkAI::JustSummoned (boss_kaelthas.cpp:1421-1425):
-- the reborn phoenix takes the egg's victim at 0 threat, then
-- self-casts SPELL_REBIRTH (41587) non-triggered. The nil-victim
-- arm is a C++ no-op (ScriptedAI::AddThreat returns on a nil
-- victim, ScriptedCreature.cpp:202-204), so the Lua guards it.
-- DORMANT until the egg's 15s Rebirth_Timer UpdateAI arm
-- (boss_kaelthas.cpp:1427-1443) lands — the egg has no other summon.
local function phoenixEggJustSummoned(event, creature, summoned)
    local victim = creature:GetVictim()
    if victim ~= nil then
        summoned:AddThreat(victim, 0)
    end
    summoned:CastSpell(summoned, SPELL_REBIRTH)
end
RegisterCreatureEvent(NPC_PHOENIX_EGG, 19, phoenixEggJustSummoned)

local SPELL_GRAVITY_LAPSE = 35941 -- boss_kaelthas.cpp:117
local SPELL_GRAVITY_LAPSE_PERIODIC = 34480 -- boss_kaelthas.cpp:118
local SPELL_GRAVITY_LAPSE_FLIGHT_AURA = 39432 -- boss_kaelthas.cpp:119
local GRAVITY_LAPSE_TELEPORTS = {
    35966, 35967, 35968, 35969, 35970, 35971, 35972, 35973,
    35974, 35975, 35976, 35977, 35978, 35979, 35980, 35981,
    35982, 35983, 35984, 35985, 35986, 35987, 35988, 35989, 35990,
}
local gravityLapseCount = {}

-- C++ spell_kael_gravity_lapse_SpellScript::HandleScript
-- (boss_kaelthas.cpp:1470-1475): EFFECT_0 SCRIPT_EFFECT
-- OnEffectHitTarget — per hit target in order: the caster casts
-- GravityLapseSpells[_targetCount] triggered on the hit unit, the
-- hit unit casts 34480 + 39432 triggered on itself, _targetCount++.
-- The 25 teleport IDs are GravityLapseSpells[] (:271-296, 35966-35990
-- in array order). The per-cast counter is a fresh SpellScript
-- instance in C++; ev4 (OnEffectHit, HIT phase before the per-target
-- loop, 75415 ruby_sanctum precedent) resets it keyed by caster
-- GUIDLow. A 26th hit target has no teleport (array is 25 entries for
-- a 25-man raid) but still gets the two self-auras. DORMANT until the
-- phase-4 machine casts 35941 (gravity lapse pump arm rides the
-- unported instance-phased event machine) and Spell.dbc ships the
-- records. The header's "no SpellScript bridge" note is stale: ev5
-- ports OnEffectHitTarget SpellScript arms (60533/39142 precedents).
local function gravityLapseReset(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    gravityLapseCount[caster:GetGUIDLow()] = 0
end

local function gravityLapseHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 or hitTarget == nil then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local low = caster:GetGUIDLow()
    local idx = gravityLapseCount[low] or 0
    local tele = GRAVITY_LAPSE_TELEPORTS[idx + 1]
    if tele ~= nil then
        caster:CastSpell(hitTarget, tele, true)
    end
    hitTarget:CastSpell(hitTarget, SPELL_GRAVITY_LAPSE_PERIODIC, true)
    hitTarget:CastSpell(hitTarget, SPELL_GRAVITY_LAPSE_FLIGHT_AURA, true)
    gravityLapseCount[low] = idx + 1
end

RegisterSpellEvent(SPELL_GRAVITY_LAPSE, 4, gravityLapseReset)
RegisterSpellEvent(SPELL_GRAVITY_LAPSE, 5, gravityLapseHit)
