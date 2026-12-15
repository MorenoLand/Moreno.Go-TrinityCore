-- Al'ar (The Eye, Tempest Keep) --
-- Lua port of src/server/scripts/Outland/TempestKeep/Eye/
-- boss_alar.cpp (boss_alar — the only CreatureScript AI class
-- AddSC_boss_alar registers; npc_ember_of_alar (19551) and
-- npc_flame_patch_alar (20602) documented only — their AIs sit
-- behind summon / cross-creature bridges, see below; the
-- spell_alar_flame_quills AuraScript is PORTED below (tick 190,
-- RegisterAuraEvent) — the old "no AuraScript bridge" claim is
-- retracted for periodic ticks.
-- First boss in The Eye set per outland_script_loader.cpp
-- order (boss_alar, boss_kaelthas, boss_void_reaver, boss_
-- high_astromancer_solarian).
-- Entry: 19514 (NPC_ALAR — the_eye.h, verifiable from the C++
-- sources; DATA_ALAR = 1 — instance-side constant,
-- unbridgeable). instance_the_eye.cpp OnCreatureCreate maps
-- NPC_ALAR to Alar (verified). The creature_template
-- ScriptName bindings are DB-side (TDB in-workspace at
-- hidden_files/tdb/TDB_full_world_335.26091_2026_09_09.sql).
-- Talk: boss_alar.cpp defines no SAY_ enums — no talks fire
-- anywhere in the fight (C++-exact).
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat, 4
-- OnDied, 9 OnDamageTaken, 19 OnJustSummoned, 23 OnReset, 28
-- OnMovementInform (the C++ does not override KilledUnit —
-- no event 3, laj precedent).
-- Timers via a 1s CreateLuaEvent pump (a port of UpdateAI in
-- C++ arm order); melee is engine-driven in Go (creature
-- combat tick), like C++ DoMeleeAttackIfReady. C++ DoCast
-- default is triggered=false (vaelastrasz convention):
-- creature:CastSpell(target, spell) = non-triggered DoCast,
-- creature:CastSpell(target, spell, true) = TRIGGERED DoCast,
-- creature:CastSpell(nil, spell) = DoCastVictim.
-- Fight shape (C++-exact for all modeled arms): Al'ar (19514):
-- OnEnterCombat(1): per-GUID reset to the C++ ctor /
-- Initialize() values (berserk 1200000 / platforms-move 0 /
-- phase = 1 — the BossAI ctor DATA_ALAR = 1 arm is instance-
-- blocked, unbridgeable; the JustEngagedWith SetDisableGravity arm
-- ports via the creature:SetDisableGravity bridge (:177, below);
-- setActive has no bridge) + 1s
-- scheduler pump.
-- Pump (C++ UpdateAI arm order):
-- 1. Berserk arm — ticks in every state (C++ decrements it
--    before the WaitEvent machine): 1200000 init then 60000:
--    TRIGGERED DoCast(me, SPELL_BERSERK 45078, true)
--    (C++-exact), re-arm 60000 (C++-exact).
-- 2. WE_DIE -> WE_REVIVE sequence (the DamageTaken latch, see
--    OnDamageTaken): 5s (the C++ WE_DIE arm) then the WE_
--    REVIVE arm — TRIGGERED DoCast(me, SPELL_REBIRTH 34342,
--    true) (C++-exact) + phase = 2 + melt armor 60000 /
--    charge 7000 / dive bomb 40000+rand()%5000 / flame patch
--    30000 (PORTED 2026-10-23 — the stale "no summon-object
--    drive" claim was retracted: creature:SummonCreature is
--    bridged, lua_creature_events.go:4161); the WE_DIE /
--    WE_REVIVE MovePoint leg stays unbridged (the :208 Interrupt
--    leg is PORTED in OnDamageTaken below, no-op twin) — the WE_DIE
--    5.0f speed arm rides the unbridged MovePoint (SetSpeedRate is
--    bridged but the motion leg is not); the DoZoneInCombat arm is
--    engine-driven; SetFlag/SetTarget/SetHealth/RemoveFlag/
--    RemoveAllAuras/SetStandState/AttackStop ported below,
--    2026-10-21).
--    While the sequence runs, all damage is zeroed — the C++
--    UNIT_FLAG_NON_ATTACKABLE arm is ported (2026-10-20) via
--    creature:SetFlag/RemoveFlag(UNIT_FIELD_FLAGS).
-- 3. Dive-bomb chain (WE_METEOR -> WE_DIVE -> WE_LAND ->
--    WE_SUMMON, C++ order): meteor — non-triggered DoCast(me,
--    SPELL_DIVE_BOMB_VISUAL 35367) (C++-exact; the SpellHit
--    SetDisplayId/ApplySpellImmune arms are PORTED below
--    (stale "no display/immune bridge" retracted 2026-10-21);
--    the ascent MovePoint is PORTED below (creature:MoveTo +
--    ev28 arrival cuts the 5s meteor wait, which stays as the
--    ForceMove fallback; kalecgos precedent); dive (+4s, C++-exact) —
--    TRIGGERED DoCast(target, SPELL_DIVE_BOMB 35181, true) on
--    a random threat-list unit (C++ SelectTarget
--    (Random, 0), threat-pool lens; the RemoveAurasDueToSpell
--    arm is ported below (stale "no aura bridge" claim
--    retracted — creature RemoveAura is bridged); the UpdatePosition
--    teleport is PORTED 2026-10-23 via creature:Teleport (NearTeleportTo
--    twin, lua_creature_events.go:3582 — stale "no movement bridge"
--    claim retracted) + StopMoving, with the C++ dist-based wait,
--    no target -> evade
--    (C++ EnterEvadeMode — the evade hooks land the reset);
--    land (+1s — C++ WaitTimer = 1000 + floor(dist/80*1000),
--    dist in {3.0, 5.0} -> {1037, 1062}ms, 1s granularity
--    exact); summon (+2s, C++-exact) — the two CREATURE_EMBER_
--    OF_ALAR 19551 summons are PORTED (2026-11-13, round 28)
--    and the paired boss_alar::JustSummoned AttackStart relay
--    (:181-186) is PORTED below (the stale "unbridged
--    cross-creature relay" claim is retracted — AttackStart
--    is bridged); only the TRIGGERED DoCast(me, SPELL_REBIRTH_
--    2 35369, true) besides them is bridged (C++-exact; the
--    bounding-radius/display/flag arms have no bridges —
--    unmodeled).
-- 4. Phase 1 arms: platforms-move cycle — 0 init, cur_wp = 4
--    (C++ Initialize(), modeled as state): cur_wp == 4 ->
--    forced WE_PLATFORM move, re-arm 30000+rand()%5000, no
--    quill roll (C++-exact); else the 20% branch — urand(0,
--    4) == 0 (C++-exact): TRIGGERED DoCast(me, SPELL_FLAME_
--    QUILLS 34229, true) (the WE_QUILL arm, C++-exact), then
--    the 10s WE_DUMMY wait before the next platform decision
--    (C++-exact); else next platform (cur_wp = 3 -> 0) + one
--    ember summon (PORTED 2026-11-13, round 28),
--    re-arm 30000+rand()%5000 (C++-exact). The platform
--    MovePoints are PORTED below and the WE_DUMMY
--    movement-completion arms have no movement bridge
--    (steamrigger / omor precedents). The phase-1
--    !IsThreatened() evade arm has no threat model —
--    unmodeled (nightbane precedent).
-- 5. Phase 2 arms (C++ arm order): charge — 30s: non-
--    triggered DoCast(target, SPELL_CHARGE 35412) on a random
--    threat-list player within 100 yd, first MaxThreat entry
--    skipped before filters (C++ SelectTarget(Random, 1, 100, true),
--    offset-before-filter; nil pick casts nothing — C++-exact),
--    re-arm 30000 regardless (C++-exact); melt armor — 60s:
--    non-triggered DoCastVictim(SPELL_MELT_ARMOR 35410)
--    (C++-exact), re-arm 60000 (C++-exact); dive bomb —
--    40000+rand()%5000: starts the dive chain above, re-arm
--    40000+rand()%5000 (C++-exact); flame patch — 30s: PORTED
--    2026-10-23 (CREATURE_FLAME_PATCH_ALAR 20602 summon + NOT_SELECTABLE
--    flag + SetDisplayId(11686) + SetFaction + non-triggered self-cast
--    SPELL_FLAME_PATCH 35380; the SetObjectScale(x2.5) leg is PORTED (SetScale twin)
--    and the SetLevel leg is PORTED via the new SetLevel bridge) — the stale "no summon-object drive" claim retracted;
--    the DoMeleeAttackIfReady flame-
--    buffet arm (SPELL_FLAME_BUFFET 34121 — no victim in melee
--    range) has no attack-timer/melee-range bridge — melee is
--    engine-driven, unmodeled.
-- OnDamageTaken(9): the C++ DamageTaken latch — damage >=
-- current health while phase 1 and no WaitEvent pending:
-- the rewrite zeroes the hit (C++ damage = 0 — the shim's
-- second-return damage rewrite, combat.go:508), the latch
-- fires once (!WaitEvent — C++-exact for the WE_DIE /
-- WE_REVIVE window via st.dying and for the 10s post-quill
-- WE_DUMMY window via st.quillWait; the platform-arrival
-- gating stays timer-modeled (the MovePoints themselves are
-- PORTED below), the phase-1 schedule is
-- dropped and the WE_DIE -> WE_REVIVE sequence starts.
-- OnDied(4): cleanup (the _JustDied arm is instance-blocked).
-- OnLeaveCombat(2)/OnReset(23): cancel the pump, drop per-GUID
-- state (the C++ Reset() observable remainder — the
-- Initialize() re-latch — lands on OnEnterCombat, gargolmar
-- precedent; the _Reset arm is instance-blocked; Eluna's On_
-- Reset fires ahead of OnDied and OnSpawn — millhouse note —
-- so both hooks land the same reset).
-- Deliberate deviations (all await engine bridges): no
-- instance-script model — boss admission via the luaBossAI
-- shim (instance_the_eye.cpp stays blocked on the instance-
-- script model; the BossAI ctor DATA_ALAR = 1 bookkeeping in
-- Reset/JustEngagedWith/JustDied skipped); movement is
-- PORTED below (creature:MoveTo + ev28 MovementInform,
-- kalecgos precedent): the phase-1 platform MovePoints, the
-- WE_DIE waypoint[5] flight and the dive-bomb waypoint[4]
-- ascent — the ForceMove 5s re-issue stays out (the 5s waits
-- double as its fallback); the WE_DIVE UpdatePosition
-- teleport is PORTED via creature:Teleport + StopMoving;
-- 'no summon bridge' is stale (the bridge is live) — per-arm: phase-1 ember DoSpawnCreature
-- (:376) and dive-bomb two-ember DoSpawnCreature (:335-337) are PORTED (2026-11-13,
-- round 28), as is the paired JustSummoned AttackStart relay (:181-186, ev19 below —
-- the stale "unbridged relay" claim is retracted); flame-patch arm stays out
-- on the paired summon-side self-cast (:444); npc_ember_of_alar (19551)
-- documented only, not registered — its DamageTaken latch
-- (TRIGGERED SPELL_EMBER_BLAST 34133 + the 3% Al'ar health
-- cut via instance->GetGuidData(DATA_ALAR)) sits behind the
-- summon bridge (embers ARE spawned in Lua — phase-1 + WE_SUMMON
-- pair, round 28; only the ember AI registration stays out) and the
-- cross-creature/instance bridges (skyriss-illusion /
-- warp_splinter-treant precedent); npc_flame_patch_alar
-- (20602) documented only, not registered — its C++ AI is a
-- no-op (skyriss-illusion precedent); spell_alar_flame_quills
-- (the 24 flame-quill sub-spells 34269-34289 / 34314-34316
-- PeriodicTick) is PORTED below (tick 190, RegisterAuraEvent);
-- the SetDisplayId/ApplySpellImmune/SetFlag/RemoveFlag/SetStandState
-- bridges exist and the Reset/rebirth/dive-bomb-machine arms touching
-- them are PORTED below; UNIT_FLAG_NOT_SELECTABLE
-- and IsNonMeleeSpellCast stay unmodeled (netherspite precedent);
-- SetDisableGravity ports via the creature:SetDisableGravity bridge
-- (Reset :169 + JustEngagedWith :177, below);
-- the Reset() UNIT_FLAG_NON_ATTACKABLE arm is PORTED (2026-10-20),
-- as is the Reset() SetSpeedRate(MOVE_RUN, DefaultMoveSpeedRate)
-- template-rate restore arm via creature:SetSpeedRate
-- (boss_alar.cpp:165).

local SPELL_FLAME_QUILLS = 34229
local FLAME_QUILLS_SPELLS = { -- boss_alar.cpp:81-106
    34269, 34270, 34271, 34272, 34273, 34274, 34275, 34276,
    34277, 34278, 34279, 34280, 34281, 34282, 34283, 34284,
    34285, 34286, 34287, 34288, 34289, 34314, 34315, 34316,
}
local SPELL_REBIRTH = 34342
local SPELL_REBIRTH_2 = 35369
local SPELL_MELT_ARMOR = 35410
local SPELL_CHARGE = 35412
local SPELL_DIVE_BOMB_VISUAL = 35367
local SPELL_DIVE_BOMB = 35181
local SPELL_BERSERK = 45078

-- UnitDefines.h:125; SetFlag/RemoveFlag on UNIT_FIELD_FLAGS (59) is
-- bridged (engine/world/lua_creature_events.go:690/725).
local UNIT_FIELD_FLAGS = 59
local UNIT_FLAG_NON_ATTACKABLE = 0x2
local UNIT_FLAG_NOT_SELECTABLE = 0x02000000 -- SharedDefines.h
-- CREATURE_FLAME_PATCH_ALAR / SPELL_FLAME_PATCH — the phase-2 flame-patch
-- summon arm (boss_alar.cpp:432-447).
local CREATURE_FLAME_PATCH_ALAR = 20602
local SPELL_FLAME_PATCH = 35380
-- CREATURE_EMBER_OF_ALAR (boss_alar.cpp:47) — the JustSummoned relay target.
local CREATURE_EMBER_OF_ALAR = 19551

local ENTRY_ALAR = 19514

local POINT_MOTION_TYPE = 8 -- MovementDefines.h:31 (kalecgos precedent)

-- boss_alar.cpp:55-60 (Lua 1-indexed): [1-4] phase-1 platforms,
-- [5] dive-bomb ascent, [6] WE_DIE flight point.
local WAYPOINTS = {
    { 340.15, 58.65, 17.71 },
    { 388.09, 31.54, 20.18 },
    { 388.18, -32.85, 20.18 },
    { 340.29, -60.19, 17.72 },
    { 332.0, 0.01, 39.0 },
    { 331.0, 0.01, -2.39 },
}

local alarState = {}
local alarPump = {}
-- Native-display capture for the Reset()/WE_SUMMON restore arms
-- (boss_alar.cpp:164/:340 SetDisplayId(GetNativeDisplayId()) —
-- the black-knight nativeDisplay idiom).
local alarNative = {}
-- DefaultMoveSpeedRate capture (boss_alar.cpp:117 ctor
-- GetSpeedRate(MOVE_RUN)): captured at engage/reset before any
-- script rate lands; the Reset/WE_REVIVE arms restore it verbatim
-- (a stored 0 would freeze Al'ar, Unit.cpp:8823).
local alarBaseRate = {}

local MODEL_INVISIBLE = 11686 -- boss_alar.cpp:224 (dive-bomb visual)

local function cancelPump(guid)
    local id = alarPump[guid]
    if id then
        RemoveEventById(id)
        alarPump[guid] = nil
    end
end

-- C++ Reset() (called on evade): the observable remainder —
-- the Initialize() re-latch — lands nowhere; the re-latch
-- lands on OnEnterCombat (gargolmar precedent).
local function fullReset(guid)
    cancelPump(guid)
    alarState[guid] = nil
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

-- C++ SelectTarget(Random, 1, 100, true): UnitAI.h builds the list
-- victim-first, so offset 1 removes the victim, not the threat head;
-- then player + alive + within 100 yd (GetDistance - own reach - 1.5
-- twin for IsWithinCombatRange, Unit.cpp:583, reach-exact).
local function randomChargeTarget(creature)
    local victim = creature:GetVictim()
    local victimGuid = nil
    if victim ~= nil then
        victimGuid = victim:GetGUID()
    end
    local targets = creature:GetAITargets()
    local candidates = {}
    local aliveSeen = 0
    for _, t in ipairs(targets) do
        local skip = false
        if victimGuid ~= nil then
            skip = t:GetGUID() == victimGuid
        elseif not t:IsDead() then
            aliveSeen = aliveSeen + 1
            skip = aliveSeen == 1
        end
        if not skip
                and t:GetObjectType() == "Player" and not t:IsDead()
                and creature:GetDistance(t) - creature:GetCombatReach() - 1.5 < 100 then
            candidates[#candidates + 1] = t
        end
    end
    if #candidates == 0 then
        return nil
    end
    return candidates[math.random(#candidates)]
end

-- The dive-bomb chain (C++ WE_METEOR -> WE_DIVE -> WE_LAND ->
-- WE_SUMMON, in order); called when the current step's wait
-- expires or the ascent arrival (ev28) cuts it short.
local function advanceDive(creature, guid)
    local st = alarState[guid]
    if not st or not st.dive then
        return
    end
    local step = st.dive.step
    if step == "meteor" then
        -- WE_METEOR: non-triggered self cast (C++-exact); the cast
        -- applies the dive-bomb visual aura in C++ (aura 35367),
        -- modeled as an explicit AddAura (stale "no aura bridge"
        -- claim retracted — creature AddAura is bridged).
        -- C++ :307: the phase-1 fire-school immunity comes off before
        -- the dive-bomb visual cast (IMMUNITY_SCHOOL/FIRE=4,
        -- apply=false; creature:ApplySpellImmune bridge).
        creature:ApplySpellImmune(0, 2, 4, false)
        creature:CastSpell(creature, SPELL_DIVE_BOMB_VISUAL)
        creature:AddAura(SPELL_DIVE_BOMB_VISUAL)
        -- C++ SpellHit(SPELL_DIVE_BOMB_VISUAL) (boss_alar.cpp:223-224):
        -- ApplySpellImmune(0, IMMUNITY_SCHOOL, FIRE, true) then
        -- SetDisplayId(11686) (C++ arm order).
        creature:ApplySpellImmune(0, 2, 4, true)
        creature:SetDisplayId(MODEL_INVISIBLE)
        st.dive = { step = "dive", wait = 4000 }
    elseif step == "dive" then
        -- WE_DIVE: TRIGGERED dive bomb on a random target
        -- (C++-exact); no target -> EnterEvadeMode (C++-exact —
        -- the evade hooks land the reset). C++ arm order:
        -- RemoveAurasDueToSpell(SPELL_DIVE_BOMB_VISUAL) before
        -- the dive-bomb cast (C++-exact).
        local target = randomThreatUnit(creature)
        if not target then
            fullReset(guid)
            return
        end
        creature:RemoveAura(SPELL_DIVE_BOMB_VISUAL)
        creature:CastSpell(target, SPELL_DIVE_BOMB, true)
        -- C++ WE_DIVE (boss_alar.cpp:314-322): after the cast, WaitTimer =
        -- 1000 + floor(dist/80*1000) where dist is 5.0 when Alar is within
        -- 5.0 (3D) of the target, else 3.0; then UpdatePosition to the
        -- target's position — creature:Teleport (NearTeleportTo twin) —
        -- and StopMoving() (both bridged).
        local dist = 3.0
        if creature:GetDistance(target) - creature:GetCombatReach() < 5.0 then -- IsWithinDist3d twin (Object.cpp:1213, own reach only)
            dist = 5.0
        end
        creature:Teleport(target:GetX(), target:GetY(), target:GetZ(), 0.0)
        creature:StopMoving()
        st.dive = { step = "land", wait = 1000 + math.floor(dist / 80 * 1000) }
    elseif step == "land" then
        -- WE_LAND -> WE_SUMMON after 2s (C++-exact).
        st.dive = { step = "summon", wait = 2000 }
    elseif step == "summon" then
        -- WE_SUMMON: the two ember summons are PORTED (2026-11-13,
        -- round 28 — DoSpawnCreature is a plain SummonCreature wrapper;
        -- the stale "no summon bridge" claim is retracted). C++ arm order
        -- (boss_alar.cpp:335-340): ember summons -> SetFloatValue(
        -- BOUNDINGRADIUS, 10) (no slot, stays out) -> RemoveFlag(
        -- NOT_SELECTABLE) -> SetDisplayId(native) -> rebirth cast.
        -- DoSpawnCreature offsets are 0,0,0,0 = the boss position;
        -- summon type 3 = TEMPSUMMON_TIMED_DESPAWN_OUT_OF_COMBAT, 5s.
        -- The JustSummoned relay below engages each ember on a random
        -- threat-list unit (C++-exact).
        for _ = 1, 2 do
            creature:SummonCreature(CREATURE_EMBER_OF_ALAR,
                creature:GetX(), creature:GetY(), creature:GetZ(), 0, 3, 5000)
        end
        -- The flag clear pairs with the dive-bomb-arm set above;
        -- the native-display restore is ported via alarNative.
        creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NOT_SELECTABLE)
        if alarNative[guid] ~= nil then
            creature:SetDisplayId(alarNative[guid])
        end
        creature:CastSpell(creature, SPELL_REBIRTH_2, true)
        st.dive = nil
    end
end

-- C++ UpdateAI in event arm order — 1s granularity exact for
-- all C++ timers; the !IsEngaged early return collapses into
-- the pump (it only runs in combat); the berserk arm is
-- decremented before the WaitEvent machine (C++-exact).
local function combatTick(creature, guid)
    local st = alarState[guid]
    if not st then
        return
    end

    -- 1. Berserk arm: 1200000 init then 60000 — TRIGGERED
    -- DoCast(me, SPELL_BERSERK, true) (C++-exact).
    if st.berserk <= 1000 then
        creature:CastSpell(creature, SPELL_BERSERK, true)
        st.berserk = 60000
    else
        st.berserk = st.berserk - 1000
    end

    -- 2. WE_DIE -> WE_REVIVE sequence (the DamageTaken latch):
    -- 5s then the WE_REVIVE arm — TRIGGERED DoCast(me, SPELL_
    -- REBIRTH, true) + phase 2 schedule (C++-exact).
    if st.dying then
        -- boss_alar.cpp:287-291 — the WE_DIE pose lands on the first
        -- UpdateAI tick after the lethal blow, not synchronously in
        -- DamageTaken: UNIT_STAND_STATE_DEAD = 7 (vaelastrasz
        -- precedent).
        if not st.deadPose then
            st.deadPose = true
            creature:SetStandState(7)
        end
        if st.revive <= 1000 then
            st.dying = false
            st.deadPose = false
            st.phase = 2
            -- boss_alar.cpp:294 — SetStandState(UNIT_STAND_STATE_STAND = 0)
            -- before SetFullHealth(:295) (vaelastrasz precedent).
            creature:SetStandState(0)
            -- boss_alar.cpp:295 — SetFullHealth() before the flag clear.
            creature:SetHealth(creature:GetMaxHealth())
            -- boss_alar.cpp:296 — SetSpeedRate(MOVE_RUN,
            -- DefaultMoveSpeedRate): restores the captured template
            -- rate after the WE_DIE 5.0 flight.
            creature:SetSpeedRate(1, alarBaseRate[guid] or 1.0)
            -- boss_alar.cpp:297 — C++ arm order before DoZoneInCombat/REBIRTH
            creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
            creature:DoZoneInCombat()
            creature:CastSpell(creature, SPELL_REBIRTH, true)
            st.meltArmor = 60000
            st.charge = 7000
            st.diveBomb = 40000 + math.random(0, 4999)
            st.flamePatch = 30000 -- boss_alar.cpp:303 (WE_REVIVE arm)
        else
            st.revive = st.revive - 1000
        end
        return
    end

    -- 3. Dive-bomb chain: while it runs, the other arms pause
    -- (C++ WaitEvent -> return).
    if st.dive then
        if st.dive.wait <= 1000 then
            advanceDive(creature, guid)
        else
            st.dive.wait = st.dive.wait - 1000
        end
        return
    end

    if st.phase == 1 then
        -- boss_alar.cpp:359: phase-1 !IsThreatened evades.
        if not creature:IsThreatened() then
            creature:EnterEvadeMode()
            return
        end
        -- 4. Platforms-move cycle — 0 init then 30000+rand()%
        -- 5000: the only bridgeable output is the 20% flame-
        -- quills branch (C++-exact); the movement/summon arms
        -- have no bridge.
        if st.platform <= 1000 then
            st.quillWait = false
            if st.curWp == 4 then
                -- WE_PLATFORM with no quill roll: the forced
                -- platform move after a quill (cur_wp = 4) or
                -- the initial state (C++-exact); the MovePoint
                -- is PORTED (boss_alar.cpp:391, waypoint[0]).
                st.curWp = 0
                local wp = WAYPOINTS[st.curWp + 1]
                creature:MoveTo(0, wp[1], wp[2], wp[3])
                st.platform = 30000 + math.random(0, 4999)
            elseif math.random(0, 4) == 0 then
                -- WE_QUILL: the 20% branch — urand(0, 4) == 0
                -- (C++-exact): TRIGGERED flame quills, then
                -- the 10s WE_DUMMY wait before the next
                -- platform decision (C++-exact).
                creature:CastSpell(creature, SPELL_FLAME_QUILLS, true)
                st.curWp = 4
                -- C++ :391: the quill decision flies to waypoint[4]
                -- (the high point) before the WE_QUILL cast lands;
                -- the cast above stays decision-time (the 10s
                -- WE_DUMMY wait models the post-cast window).
                local wp = WAYPOINTS[st.curWp + 1]
                creature:MoveTo(0, wp[1], wp[2], wp[3])
                st.quillWait = true
                st.platform = 10000
            else
                -- WE_PLATFORM: next platform in the cycle
                -- (C++-exact); the ember summon (:376) is PORTED
                -- (2026-11-13, round 28 — same SummonCreature form
                -- as the WE_SUMMON pair above); the MovePoint is
                -- PORTED below.
                creature:SummonCreature(CREATURE_EMBER_OF_ALAR,
                    creature:GetX(), creature:GetY(), creature:GetZ(), 0, 3, 5000)
                if st.curWp == 3 then
                    st.curWp = 0
                else
                    st.curWp = st.curWp + 1
                end
                -- C++ :391: MovePoint(0, waypoint[cur_wp]).
                local wp = WAYPOINTS[st.curWp + 1]
                creature:MoveTo(0, wp[1], wp[2], wp[3])
                st.platform = 30000 + math.random(0, 4999)
            end
        else
            st.platform = st.platform - 1000
        end
    else
        -- 5. Phase 2 arms in C++ arm order.
        -- Charge arm — 30s: non-triggered DoCast on the random
        -- charge target; nil pick casts nothing; re-arm 30000
        -- regardless (C++-exact).
        if st.charge <= 1000 then
            local target = randomChargeTarget(creature)
            if target then
                creature:CastSpell(target, SPELL_CHARGE)
            end
            st.charge = 30000
        else
            st.charge = st.charge - 1000
        end
        -- Melt armor arm — 60s: non-triggered DoCastVictim
        -- (C++-exact), re-arm 60000 (C++-exact).
        if st.meltArmor <= 1000 then
            creature:CastSpell(nil, SPELL_MELT_ARMOR)
            st.meltArmor = 60000
        else
            st.meltArmor = st.meltArmor - 1000
        end
        -- Dive bomb arm — 40000+rand()%5000: starts the dive
        -- chain, re-arm 40000+rand()%5000 (C++-exact).
        if st.diveBomb <= 1000 then
            -- C++ boss_alar.cpp:420-425: me->AttackStop() ->
            -- MovePoint(6, waypoint[4]) -> SetFlag(NOT_SELECTABLE)
            -- -> SetFloatValue(BOUNDINGRADIUS, 50) (no creature
            -- motion slot, stays out) -> WE_METEOR. The flag leg
            -- is bridged (SetFlag(59), same file :370 precedent)
            -- and pairs with the WE_SUMMON clear below; the
            -- MovePoint is PORTED (ev28 arrival cuts the 5s
            -- meteor wait, which stays as the ForceMove fallback).
            creature:AttackStop()
            local wp = WAYPOINTS[5]
            creature:MoveTo(6, wp[1], wp[2], wp[3])
            creature:SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NOT_SELECTABLE)
            st.dive = { step = "meteor", wait = 5000 }
            st.diveBomb = 40000 + math.random(0, 4999)
        else
            st.diveBomb = st.diveBomb - 1000
        end
        -- Flame patch arm — 30s: SummonCreature(CREATURE_FLAME_PATCH_ALAR
        -- 20602) at the random target's position, TEMPSUMMON_TIMED_DESPAWN
        -- 2min (C++ boss_alar.cpp:432-447, C++ arm order). The summon-side
        -- SetObjectScale leg PORTED 2026-10-24 (SetScale twin, relative
        -- x2.5 via GetScale; C++ order kept) and the SetLevel leg is PORTED via the new SetLevel bridge; the
        -- SetFlag(NOT_SELECTABLE) / SetDisplayId(11686) / SetFaction /
        -- non-triggered self-cast SPELL_FLAME_PATCH 35380 legs are bridged.
        if st.flamePatch <= 1000 then
            local target = randomThreatUnit(creature)
            if target then
                local flame = creature:SummonCreature(CREATURE_FLAME_PATCH_ALAR,
                    target:GetX(), target:GetY(), target:GetZ(), 0, 2, 120000)
                if flame then
                    flame:SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NOT_SELECTABLE)
                    flame:SetScale(flame:GetScale() * 2.5)
                    flame:SetDisplayId(11686)
                    flame:SetFaction(creature:GetFaction())
                    flame:SetLevel(creature:GetLevel())
                    flame:CastSpell(flame, SPELL_FLAME_PATCH)
                end
            end
            st.flamePatch = 30000
        else
            st.flamePatch = st.flamePatch - 1000
        end
    end
end

-- C++ ctor / Initialize() values land on OnEnterCombat:
-- berserk 1200000 / platforms-move 0 / phase = 1 (the BossAI
-- ctor DATA_ALAR = 1 arm is instance-blocked, unbridgeable).
RegisterCreatureEvent(ENTRY_ALAR, 1, function(_, creature)
    local guid = creature:GetGUIDLow()
    cancelPump(guid)
    -- Native-display capture for the Reset()/WE_SUMMON restore arms
    -- (boss_alar.cpp:164/:340 — the black-knight idiom).
    if alarNative[guid] == nil then
        alarNative[guid] = creature:GetDisplayId()
    end
    if alarBaseRate[guid] == nil then
        alarBaseRate[guid] = creature:GetSpeedRate(1)
    end
    alarState[guid] = {
        phase = 1,
        berserk = 1200000,
        platform = 0,
        curWp = 4,
        quillWait = false,
        dying = false,
        dive = nil,
    }
    -- C++ JustEngagedWith (boss_alar.cpp:174-178): BossAI::JustEngagedWith
    -- base arms first (:176) -> me->SetDisableGravity(true) (:177) ->
    -- setActive(true) (:178, no bridge, instance leg). Ports via the
    -- creature:SetDisableGravity bridge (stale "no gravity bridge"
    -- retracted).
    creature:SetCombatPulseDelay(5) -- BossAI::_JustEngagedWith arm 1 (ScriptedCreature.cpp:540)
    creature:DoZoneInCombat() -- BossAI::_JustEngagedWith me-form arm (ScriptedCreature.cpp:542; sapphiron precedent)
    creature:SetDisableGravity(true)
    alarPump[guid] = CreateLuaEvent(function()
        combatTick(creature, guid)
    end, 1000, 0)
end)

-- C++ Reset() (called on evade): fullReset — see above.
RegisterCreatureEvent(ENTRY_ALAR, 2, function(_, creature)
    local guid = creature:GetGUIDLow()
    fullReset(guid)
    -- boss_alar.cpp:170 — evade runs C++ Reset
    creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
    -- C++ Reset() :164: SetDisplayId(GetNativeDisplayId()) — ported
    -- via the alarNative capture (the stale "no display bridge"
    -- claim retracted; creature:SetDisplayId is bridged,
    -- lua_creature_events.go:5037).
    if alarNative[guid] ~= nil then
        creature:SetDisplayId(alarNative[guid])
        alarNative[guid] = nil
    end
end)

-- C++ JustDied: cleanup (the _JustDied arm is instance-
-- blocked; the C++ does not override KilledUnit, so no
-- event 3 — laj precedent).
RegisterCreatureEvent(ENTRY_ALAR, 4, function(_, creature)
    local guid = creature:GetGUIDLow()
    fullReset(guid)
    alarNative[guid] = nil
end)

-- C++ DamageTaken: the phase-1 lethal latch — damage >=
-- current health while phase 1 and no WaitEvent pending:
-- zero the hit (C++ damage = 0 — the shim's second-return
-- damage rewrite, combat.go:508), latch once (!WaitEvent —
-- C++-exact) and start the WE_DIE -> WE_REVIVE sequence.
-- While the sequence runs, all damage is zeroed — the C++
-- UNIT_FLAG_NON_ATTACKABLE arm is PORTED (2026-10-20,
-- documented above).
RegisterCreatureEvent(ENTRY_ALAR, 9, function(_, creature, attacker, damage)
    local guid = creature:GetGUIDLow()
    local st = alarState[guid]
    if not st then
        return
    end
    if st.dying then
        return 0, 0
    end
    if st.quillWait then
        -- boss_alar.cpp:198-203 — the damage=0 zeroing fires only on
        -- lethal/overkill hits (damage >= health) during phase 1;
        -- non-lethal hits apply normally during WE_DUMMY. The rebirth
        -- sequence is still not started while WaitEvent is set (the C++
        -- !WaitEvent guard), and Phase1 stays true through WE_DUMMY
        -- (:304 flips it only at WE_REVIVE), so no phase gate is needed.
        if damage >= creature:GetHealth() then
            return 0, 0
        end
        return
    end
    if st.phase == 1 and damage >= creature:GetHealth() then
        st.dying = true
        st.revive = 5000
        -- boss_alar.cpp:207 — SetHealth(0) before the interrupt arm.
        -- boss_alar.cpp:208 — C++ arm order after SetHealth / before
        -- RemoveAllAuras(:209); no-op twin (caststate axiom, geddon precedent).
        creature:SetHealth(0)
        creature:InterruptNonMeleeSpells(true)
        -- boss_alar.cpp:209 — C++ arm order after Interrupt / before
        -- SetFlag(:210); the "no aura bridge" note from the 14:24 tick
        -- is retracted — creature:RemoveAllAuras is bridged
        -- (lua_creature_events.go:1872, venoxis precedent).
        creature:RemoveAllAuras()
        -- boss_alar.cpp:210 — C++ arm order after RemoveAllAuras
        creature:SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
        -- boss_alar.cpp:211 — C++ arm order after SetFlag / before
        -- SetTarget(:212) (hodir/freya lethal-arm precedent).
        creature:AttackStop()
        -- boss_alar.cpp:212 — clear the visual target
        -- (ObjectGuid::Empty).
        creature:SetTarget(0)
        -- boss_alar.cpp:213 — SetSpeedRate(MOVE_RUN, 5.0f) for the
        -- death flight; the WE_REVIVE arm restores the captured
        -- template rate below.
        creature:SetSpeedRate(1, 5.0)
        -- boss_alar.cpp:214-215 — GetMotionMaster()->Clear() then
        -- MovePoint(0, waypoint[5]); the Clear has no twin but the
        -- MoveTo launch supersedes the motion slot.
        local wp = WAYPOINTS[6]
        creature:MoveTo(0, wp[1], wp[2], wp[3])
        return 0, 0
    end
end)

-- Eluna's On_Reset fires ahead of OnDied and OnSpawn, so
-- this lands the same Reset() reset as the evade hook.
RegisterCreatureEvent(ENTRY_ALAR, 23, function(_, creature)
    local guid = creature:GetGUIDLow()
    fullReset(guid)
    -- C++ Reset() :164: SetDisplayId(GetNativeDisplayId()) — ported
    -- via the alarNative capture.
    if alarNative[guid] ~= nil then
        creature:SetDisplayId(alarNative[guid])
        alarNative[guid] = nil
    end
    -- C++ Reset() :165: SetSpeedRate(MOVE_RUN, DefaultMoveSpeedRate) —
    -- the template rate captured in the AI constructor (:117), here
    -- at engage (or this reset, on first spawn before any script
    -- rate); restored verbatim.
    if alarBaseRate[guid] == nil then
        alarBaseRate[guid] = creature:GetSpeedRate(1)
    end
    creature:SetSpeedRate(1, alarBaseRate[guid])
    -- C++ Reset() :168: ApplySpellImmune(0, IMMUNITY_SCHOOL,
    -- SPELL_SCHOOL_MASK_FIRE=4, true) — fire-school immunity in phase 1
    -- (removed :307 on the phase-2 dive; flight machine unported).
    -- C++ Reset() :169: me->SetDisableGravity(true) — ports via the
    -- creature:SetDisableGravity bridge (stale "unbridged" retracted).
    creature:ApplySpellImmune(0, 2, 4, true)
    creature:SetDisableGravity(true)
    -- boss_alar.cpp:170 — C++ Reset arm order after ApplySpellImmune
    creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_NON_ATTACKABLE)
end)

-- C++ MovementInform (boss_alar.cpp:230-236): POINT_MOTION_TYPE
-- arrival -> WaitTimer = 1, AfterMoving = true, ForceMove = false.
-- The dive-bomb ascent (MovePoint id 6, waypoint[4]) arrival cuts
-- the 5s meteor wait (the pump advances the WE_METEOR step on its
-- next tick); platform arrivals (id 0) need no gate — the platform
-- cadence is timer-driven in this model.
RegisterCreatureEvent(ENTRY_ALAR, 28, function(_, creature, moveType, pointId)
    if moveType ~= POINT_MOTION_TYPE or pointId ~= 6 then
        return
    end
    local st = alarState[creature:GetGUIDLow()]
    if st and st.dive and st.dive.step == "meteor" then
        st.dive.wait = 0
    end
end)

-- C++ boss_alarAI::JustSummoned (boss_alar.cpp:181-186): an ember
-- summon (CREATURE_EMBER_OF_ALAR 19551) is engaged on a random
-- threat-list unit via summon->AI()->AttackStart(target); nil pick
-- attacks nothing (C++-exact). The flame-patch summon (20602) also
-- fires ev19 but is filtered out by the entry check. PORTED
-- 2026-11-13 (round 28) — the "unbridged cross-creature relay"
-- claim is stale: creature:AttackStart is bridged
-- (lua_creature_events.go:7325, EngageWithTarget twin) and
-- ev19 fires from creature:SummonCreature (:190); halazzi precedent
-- for the (event, creature, summon) form.
local function alarJustSummoned(event, creature, summon)
    if summon:GetEntry() ~= CREATURE_EMBER_OF_ALAR then
        return
    end
    local target = randomThreatUnit(creature)
    if target then
        summon:AttackStart(target)
    end
end

RegisterCreatureEvent(ENTRY_ALAR, 19, alarJustSummoned)

-- C++ spell_alar_flame_quills::PeriodicTick
-- (boss_alar.cpp:605-616): PreventDefaultAction; the aura target
-- casts all 24 flame-quills spells (34269-34289, 34314-34316)
-- triggered on nil target each tick. The C++ Load() instance-gate
-- (InstanceHasScript, TheEye) has no aura-handler twin, but the
-- aura is only ever applied by Alar. Returns true, the
-- PreventDefaultAction twin, so the Go default trigger cast does
-- not also fire.
local function flameQuillsTick(event, aura, target)
    for _, spellId in ipairs(FLAME_QUILLS_SPELLS) do
        target:CastSpell(nil, spellId, true)
    end
    return true
end

RegisterAuraEvent(SPELL_FLAME_QUILLS, 1, flameQuillsTick)
