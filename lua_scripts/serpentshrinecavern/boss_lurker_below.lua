-- The Lurker Below (Serpentshrine Cavern) — Lua port of
-- src/server/scripts/Outland/CoilfangReservoir/SerpentShrine/
-- boss_lurker_below.cpp (boss_the_lurker_below,
-- npc_coilfang_ambusher — the two creature AI classes
-- AddSC_boss_the_lurker_below registers; go_strange_pool is a
-- GameObjectScript — no GO bridge, documented only, not
-- registered; NPC_COILFANG_AMBUSHER = 21865 ... see below).
-- Entry 21217 verified from the C++ sources
-- (instance_serpent_shrine.cpp: case 21217 -> LurkerBelow,
-- DATA_THELURKERBELOW); 21865 comes from the file's own
-- Creatures enum (NPC_COILFANG_AMBUSHER). NPC_COILFANG_
-- GUARDIAN (21873) has no AI class in this file — documented
-- only, not registered. The creature_template ScriptName
-- bindings are DB-side (no TDB in this workspace).
-- Talk lines used: EMOTE_SPOUT=0 ("The Lurker Below takes a
-- deep breath." — spout start). No SAY_ lines exist in this
-- file. SPELL_KNOCKBACK=19813 is defined in the C++ enum but
-- never called anywhere in the file — documented only (gruul
-- precedent).
-- Eluna creature events: 1 OnEnterCombat, 2 OnLeaveCombat, 4
-- OnDied, 23 OnReset (neither AI class overrides KilledUnit —
-- no event 3). Timers via CreateLuaEvent (per-GUID scheduler
-- pump); melee is engine-driven in Go (creature combat tick),
-- like C++ DoMeleeAttackIfReady. C++ DoCast default is
-- triggered=false (vaelastrasz convention); DoCastVictim takes
-- nil as the victim arm (felmyst convention).
-- Fight shape (C++-exact for the modeled arms):
-- boss_the_lurker_below (21217): OnEnterCombat(1): per-GUID
-- scheduler reset to the C++ Initialize() values (spoutAnim
-- 1000 / rot 0 / waterbolt 15000 / spout 45000 / whirl 18000 /
-- phase 120000 / geyser {15s,20s} / check 15000 / wait 60000 /
-- wait2 60000 / spawned false / inRange false) — submerged
-- starts FALSE at combat: the whole fishing pre-phase (the
-- CheckCanStart/DATA_STRANGE_POOL poll is PORTED in the ev27 veto
-- below; the emerge anim, the WaitTimer/WaitTimer2 chain,
-- SetVisible, the NOT_SELECTABLE flag and ImmuneToPC arms) has
-- no instance/GO/display/flag bridges — the modeled fight starts
-- on pull per the magtheridon/ragnaros-intro convention. + 1s scheduler pump
-- (a port of UpdateAI — 1s granularity is exact for the 45s/
-- 18s/15s/2s/60s/120s timers). Pump, !Submerged arm: phase 120s
-- -> InterruptNonMeleeSpells(false) + DoCast self 37550
-- non-triggered (C++ DoCast default), phase=60000,
-- submerged=true (boss_lurker_below.cpp:240). Spout 45s ->
-- Talk(EMOTE_SPOUT), SetReactState(REACT_PASSIVE) + MoveRotate(0,
-- 20000, random direction), re-arm 45000, whirl=20000 (whirl directly
-- after spout, C++-exact), rot=20000, return (C++-exact). The 20s
-- rotating spout machine is PORTED 2026-11-21 (MoveRotate bridge +
-- Go rotate leg): the per-tick HasInArc + SPOUT_DIST(100 yd) +
-- IsInWater player pick and the triggered 37433 per-player casts,
-- the SPOUT_ANIM 42835 upkeep, the melee suppression (the passive
-- gate, creaturemotion.go:6642) and the MovementInform
-- react-aggressive flip all ride the pump + the ev28 handler.
-- Whirl 18s (20s right after a spout) -> DoCast self 37660,
-- re-arm 18000 (C++-exact). CheckTimer 15s then 2s -> inRange =
-- any map player in melee range (the C++ map player-list
-- IsWithinMeleeRange scan, boss_lurker_below.cpp:278; no alive
-- check; the old threat-list attribution was wrong),
-- re-arm 2000 (C++-exact).
-- Geyser: timer fires -> target = random alive player
-- excluding the victim (C++ SelectTarget(Random, 1),
-- curator/teron convention; nil -> victim fallback, C++-exact
-- "if (!target && me->GetVictim())"), if a target exists ->
-- DoCast(target, 37478, triggered=true) (C++-exact); re-arm
-- {15s,20s} regardless (C++-exact). Waterbolt: when !inRange
-- and timer fires -> target = random alive player in the
-- instance (C++ SelectTarget(Random, 0), teron convention; nil
-- -> victim fallback), if a target exists -> DoCast(target,
-- 37138, triggered=true) (C++-exact); re-arm 3000 (15s init,
-- C++-exact). Submerged arm: phase 60s -> submerged=false,
-- RemoveAllAuras, DoCast self SPELL_EMERGE 20568 triggered
-- (C++-exact true), spawned=false + the submerged IMMUNE_TO_PC
-- flag arms PORTED (2026-10-20; the 9x summon arm — 6x
-- NPC_COILFANG_AMBUSHER + 3x NPC_COILFANG_GUARDIAN at the
-- AddPos coords — PORTED 2026-10-24, first-submerged-tick block),
-- spout=3000 (C++ "directly cast Spout after
-- emerging!"), phase=120000, return (C++-exact). The
-- IsThreatened/EnterEvadeMode/DoZoneInCombat arms have no
-- evade bridge — timers fire unconditionally (jeklik
-- convention). The MoveInLineOfSight no-sight-engage leg is PORTED
-- 2026-10-26 (ev27 veto while !started; the fight starts on pull).
-- OnDied(4): cleanup + despawnLurkerAdds (the SetData
-- DONE/IN_PROGRESS arms are PORTED below).
-- OnLeaveCombat(2)/OnReset(23): cancel the pump, drop per-GUID
-- state (the Reset arms — SetSwim + SetDisableGravity (both
-- PORTED via their creature bridges, lurkerReset),
-- the SPELL_SUBMERGE self-cast, SetVisible(false) and
-- the SetData NOT_STARTED arms — the SetData arms are PORTED
-- below; the submerge-cast/display arms are movement/display/
-- instance blocked; the NOT_SELECTABLE flag + ImmuneToPC arms
-- stay out by pull-convention (the flag bridge exists, but
-- nothing in the modeled fight clears them); Summons.DespawnAll
-- is PORTED 2026-10-25 (despawnLurkerAdds)).
-- npc_coilfang_ambusher (21865): OnEnterCombat(1): per-GUID
-- reset (multishot 10000 / shootbow 4000, C++ Initialize()) +
-- 1s pump (a port of UpdateAI — 1s granularity exact; the C++
-- has no UpdateVictim call in this UpdateAI; the SetCombatMovement
-- (false) ctor arm PORTED 2026-10-22 (creature:SetCombatMovement,
-- lua_creature_events.go — C++ boss_lurker_below.cpp:99).
-- Pump: multishot fires -> if the victim exists -> DoCastVictim
-- 37790 triggered (C++-exact), re-arm 10000 + rand32()%10000,
-- shootbow += 1500 (the GCD arm, C++-exact). Shootbow fires ->
-- target = random alive player in the instance (C++
-- SelectTarget(Random, 0)) -> CastSpell(target, 37770,
-- triggered) (the C++ AddSpellBP0(1100) arg has no bridge —
-- quake/blaze SPELLVALUE precedent, documented deviation);
-- re-arm 4000 + rand32()%5000; multishot += 1500 (C++-exact).
-- The MoveInLineOfSight 45-yd aggro machine's sight-engage leg is
-- PORTED 2026-10-26 (ev27 veto; the radius leg is Go's scan guard).
-- OnDied(4)/OnLeaveCombat(2)/
-- OnReset(23): cancel the pump, drop per-GUID state.
-- Deliberate deviations (all await engine bridges): the
-- instance-script model is PARTLY PORTED
-- (instance_serpent_shrine.lua) — the DATA_THELURKERBELOWEVENT 17
-- NOT_STARTED/IN_PROGRESS/DONE and DATA_STRANGE_POOL 23
-- NOT_STARTED/IN_PROGRESS bookkeeping is wired through
-- instanceData:SetData (event 8), and the CheckCanStart
-- DATA_STRANGE_POOL read is wired in the ev27 veto; boss
-- admission via the luaBossAI shim for the rest. Stale 'no GO
-- bridge' retracted (RegisterGameObjectGossipEvent bridged,
-- engine/world/gameobject_hooks.go) — go_strange_pool's
-- OnGossipHello (the 25% fishing roll, the 54587 cast, the DATA_STRANGE_POOL
-- transitions) unmodeled (needs its own GO file, outside this
-- unit's named file set); the 9x submerged ambusher/guardian
-- summons PORTED 2026-10-24 (first-submerged-tick block); the spout
-- MoveRotate 20s machine, the rot-arc spout picks, the SPOUT_ANIM
-- upkeep and the react passive/aggressive flips are PORTED 2026-11-21
-- (MoveRotate bridge + Go rotate leg + ev28 handler); no LOS/water-on-
-- creature/flag/display/evade bridges — the visibility/flag/immune
-- reset arms and the evade/zone-combat arms unmodeled (the submerge/emerge
-- InterruptNonMeleeSpells legs are PORTED in the pump); the shoot-bow 1100 BP0 arg has no bridge (cast
-- without it); SPELL_KNOCKBACK 19813 defined but unused in
-- C++ — documented only; NPC_COILFANG_GUARDIAN (21873) has no
-- AI class in this file — documented only, not registered; no
-- SpellScript/AuraScript scripts in this file.

local SPELL_SPOUT = 37433
local SPELL_SPOUT_ANIM = 42835
local SPELL_GEYSER = 37478
local SPELL_WHIRL = 37660
local SPELL_WATERBOLT = 37138
local SPELL_SUBMERGE = 37550
local SPELL_EMERGE = 20568

local SPELL_SPREAD_SHOT = 37790
local SPELL_SHOOT = 37770

local EMOTE_SPOUT = 0

local ENTRY_LURKER = 21217

-- serpent_shrine.h DATA_THELURKERBELOWEVENT = 17,
-- DATA_STRANGE_POOL = 23; EncounterState (InstanceScript.h:68-76):
-- NOT_STARTED 0, IN_PROGRESS 1, DONE 3.
local DATA_THELURKERBELOWEVENT = 17
local DATA_STRANGE_POOL = 23
local ENCOUNTER_NOT_STARTED = 0
local ENCOUNTER_IN_PROGRESS = 1
local ENCOUNTER_DONE = 3

-- instance_serpent_shrine.lua owns the SetData switch; the boss
-- files reach it through the shared instanceData table
-- (slad_ran.lua:261-263 precedent: creature:GetMap():GetInstanceData()).
local function instanceDataOf(creature)
    local mapObj = creature:GetMap()
    return mapObj and mapObj:GetInstanceData() or nil
end

-- UnitDefines.h:132; SetFlag/RemoveFlag on UNIT_FIELD_FLAGS (59) is
-- bridged (engine/world/lua_creature_events.go:690/725).
local UNIT_FIELD_FLAGS = 59
local UNIT_FLAG_IMMUNE_TO_PC = 0x100
local ENTRY_AMBUSHER = 21865
local ENTRY_GUARDIAN = 21873
-- C++ AddPos[9][3] (boss_lurker_below.cpp:70-80); first 6 are
-- ambushers, last 3 guardians (C++ :376 i < 6 test).
local ADD_POS = {
    {2.8553810, -459.823914, -19.182686},
    {12.400000, -466.042267, -19.182686},
    {51.366653, -460.836060, -19.182686},
    {62.597980, -457.433044, -19.182686},
    {77.607452, -384.302765, -19.182686},
    {63.897900, -378.984924, -19.182686},
    {34.447250, -387.333618, -19.182686},
    {14.388216, -423.468018, -19.625271},
    {42.471519, -445.115295, -19.769423},
}

local lurkerTimers = {}
local lurkerState = {}
local lurkerStarted = {}
local lurkerAdds = {}
local ambusherTimers = {}
local ambusherState = {}

local function cancelPump(timers, guid)
    local id = timers[guid]
    if id then
        RemoveEventById(id)
        timers[guid] = nil
    end
end

local function resetLurker(guid)
    cancelPump(lurkerTimers, guid)
    lurkerState[guid] = nil
end

-- C++ Summons.DespawnAll (Reset :151, JustDied :160): the 9
-- submerged-phase adds only (the boss itself is not in Summons).
-- Stored per boss GUID at spawn time (hydrossAdds precedent);
-- without this, an evade/wipe stranded the adds in the world.
local function despawnLurkerAdds(guid)
    local adds = lurkerAdds[guid]
    if adds then
        for _, add in ipairs(adds) do
            add:Despawn()
        end
    end
    lurkerAdds[guid] = nil
end

local function resetAmbusher(guid)
    cancelPump(ambusherTimers, guid)
    ambusherState[guid] = nil
end

-- Raw map player list (dead players included): the CheckTimer
-- melee-range scan iterates the raw PlayerList with no alive
-- check — a corpse in melee range sets InRange=true and
-- suppresses waterbolt (boss_lurker_below.cpp:270-280). The
-- random-target arms use the threat-list picks below.
local function playersInInstanceRaw(creature)
    local mapId, instanceId = creature:GetMapId(), creature:GetInstanceId()
    local found = {}
    for _, p in ipairs(GetPlayersInWorld()) do
        if p:GetMapId() == mapId and p:GetInstanceId() == instanceId then
            found[#found + 1] = p
        end
    end
    return found
end

-- C++ SelectTarget(Random, 0): random alive unit from the threat
-- list (any unit, pets included) — GetAITargets is the bridged
-- threat list; dead entries skipped (C++ SelectTargetList skip).
local function randomThreatTarget(creature)
    local targets = creature:GetAITargets()
    local out = {}
    for _, unit in ipairs(targets) do
        if not unit:IsDead() then
            out[#out + 1] = unit
        end
    end
    if #out == 0 then
        return nil
    end
    return out[math.random(#out)]
end

-- C++ SelectTarget(Random, 1): UnitAI.h builds the list
-- victim-first, so offset 1 pops the victim BEFORE filters
-- (akilzon idiom), then a random alive any-unit from the rest;
-- nil when the rest is empty.
local function randomThreatTargetSkipFirst(creature)
    local victim = creature:GetVictim()
    local victimGuid = nil
    if victim ~= nil then
        victimGuid = victim:GetGUID()
    end
    local targets = creature:GetAITargets()
    local out = {}
    local aliveSeen = 0
    for _, unit in ipairs(targets) do
        local skip = false
        if victimGuid ~= nil then
            skip = unit:GetGUID() == victimGuid
        elseif not unit:IsDead() then
            aliveSeen = aliveSeen + 1
            skip = aliveSeen == 1
        end
        if not skip
                and not unit:IsDead() then
            out[#out + 1] = unit
        end
    end
    if #out == 0 then
        return nil
    end
    return out[math.random(#out)]
end

-- C++ Initialize(): spoutAnim 1000, rot 0, waterbolt 15000,
-- spout 45000, whirl 18000, phase 120000, geyser {15s,20s},
-- check 15000, wait 60000, wait2 60000, spawned false,
-- inRange false. Submerged starts false at combat (header —
-- the fishing pre-phase is instance/GO blocked).
local function freshLurkerState()
    return {
        spoutAnim = 1000,
        rot = 0,
        waterbolt = 15000,
        spout = 45000,
        whirl = 18000,
        phase = 120000,
        geyser = 15000 + math.random(0, 4999),
        check = 15000,
        spawned = false,
        inRange = false,
        submerged = false,
    }
end

local function lurkerTick(creature, guid)
    local st = lurkerState[guid]
    if not st then
        return
    end
    -- boss_lurker_below.cpp:230/362: !IsThreatened evades (the
    -- emerged arm gates on IsEngaged; the pump only runs engaged).
    if not creature:IsThreatened() then
        if creature:IsInCombat() then
            creature:EnterEvadeMode()
        end
        return
    end

    if not st.submerged then
        -- Phase 120s -> submerge: InterruptNonMeleeSpells(false)
        -- then self-cast 37550 non-triggered (C++ DoCast default),
        -- phase=60s, submerged (boss_lurker_below.cpp:240).
        if st.phase <= 1000 then
            creature:InterruptNonMeleeSpells(false)
            creature:CastSpell(creature, SPELL_SUBMERGE)
            st.phase = 60000
            st.submerged = true
        else
            st.phase = st.phase - 1000
        end

        -- Spout 45s: talk + re-arm; whirl re-arms to 20s and
        -- the rotation lasts 20s (C++-exact order, return —
        -- header).
        if st.spout <= 1000 then
            creature:Talk(EMOTE_SPOUT)
            creature:SetReactState(0) -- REACT_PASSIVE (boss_lurker_below.cpp:250)
            creature:MoveRotate(0, 20000, math.random(0, 1)) -- boss_lurker_below.cpp:252, random direction
            st.spout = 45000
            st.whirl = 20000
            st.rot = 20000
            st.spoutAnim = 1000
            return
        else
            st.spout = st.spout - 1000
        end

        -- Whirl 18s (20s right after a spout): self-cast
        -- 37660, re-arm 18s.
        if st.whirl <= 1000 then
            creature:CastSpell(creature, SPELL_WHIRL)
            st.whirl = 18000
        else
            st.whirl = st.whirl - 1000
        end

        -- CheckTimer 15s then 2s: IsWithinMeleeRange scan
        -- (C++ boss_lurker_below.cpp:278). Uses the raw player list:
        -- C++ has no alive check, so dead players count.
        if st.check <= 1000 then
            st.inRange = false
            for _, p in ipairs(playersInInstanceRaw(creature)) do
                if creature:IsWithinMeleeRange(p) then
                    st.inRange = true
                    break
                end
            end
            st.check = 2000
        else
            st.check = st.check - 1000
        end

        -- RotTimer: the 20s rotating spout machine
        -- (boss_lurker_below.cpp:285-305): each 1s pump tick knocks
        -- back alive players in the swept arc (diff/20000*2*pi =
        -- pi/10 per tick — the HasInArc arm rides the IsInBack
        -- twin: HasInArc(a, t) = !IsInBack(t, 2*pi-a),
        -- Object.cpp:1417-1420; Position.cpp:120-137 confirms arc
        -- is the total angle), within SPOUT_DIST 100 yd (the maiden
        -- GetDistance - reach - 1.5 twin) and not in water; the
        -- SPOUT_ANIM 42835 upkeep re-casts every 1s; the countdown
        -- ends the machine and the MovementInform handler flips
        -- react back to aggressive. The C++ melee suppression rides
        -- the REACT_PASSIVE gate (creaturemotion.go:6642).
        if st.rot > 0 then
            local arc = math.pi / 10
            for _, p in ipairs(playersInInstanceRaw(creature)) do
                if not p:IsDead()
                        and not creature:IsInBack(p, 2 * math.pi - arc)
                        and creature:GetDistance(p) - creature:GetCombatReach() - 1.5 < 100
                        and not p:IsInWater() then
                    creature:CastSpell(p, SPELL_SPOUT, true)
                end
            end
            if st.spoutAnim <= 1000 then
                creature:CastSpell(creature, SPELL_SPOUT_ANIM, true)
                st.spoutAnim = 1000
            else
                st.spoutAnim = st.spoutAnim - 1000
            end
            if st.rot <= 1000 then
                st.rot = 0
            else
                st.rot = st.rot - 1000
            end
            return
        end

        -- Geyser {15s,20s}: random threat pick skipping the threat head,
        -- with victim fallback (C++-exact), triggered cast 37478;
        -- the timer re-arms regardless (C++-exact).
        if st.geyser <= 1000 then
            local target = randomThreatTargetSkipFirst(creature)
            if not target then
                target = creature:GetVictim()
            end
            if target then
                creature:CastSpell(target, SPELL_GEYSER, true)
            end
            st.geyser = 15000 + math.random(0, 4999)
        else
            st.geyser = st.geyser - 1000
        end

        -- Waterbolt when no player is in melee range: random threat-list
        -- pick with victim fallback (C++-exact),
        -- triggered cast 37138; 15s init, 3s re-arm.
        if not st.inRange then
            if st.waterbolt <= 1000 then
                local target = randomThreatTarget(creature)
                if not target then
                    target = creature:GetVictim()
                end
                if target then
                    creature:CastSpell(target, SPELL_WATERBOLT, true)
                end
                st.waterbolt = 3000
            else
                st.waterbolt = st.waterbolt - 1000
            end
        end
    else
        -- Submerged arm: phase 60s -> emerge: interrupt, remove
        -- auras, triggered self-cast 20568 (C++-exact), spout=3s
        -- (C++ "directly cast Spout after emerging!"), phase
        -- back to 120s (the 9x summon arm is PORTED 2026-10-24,
        -- tracked in lurkerAdds for the DespawnAll arm;
        -- the submerged/emerge flag arms are ported — header). The
        -- evade/zone-combat
        -- arms have no evade bridge — timers fire
        -- unconditionally (jeklik convention).
        if st.phase <= 1000 then
            st.submerged = false
            creature:InterruptNonMeleeSpells(false) -- boss_lurker_below.cpp:349
            creature:RemoveAllAuras()
            -- boss_lurker_below.cpp:351 — SetImmuneToPC(false)
            creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_IMMUNE_TO_PC)
            creature:CastSpell(creature, SPELL_EMERGE, true)
            st.spawned = false
            st.spout = 3000
            st.phase = 120000
            return
        else
            st.phase = st.phase - 1000
            -- C++ first-submerged-tick (boss_lurker_below.cpp:371-379):
            -- SetUInt32Value(UNIT_FIELD_FLAGS, IMMUNE_TO_PC); the field
            -- holds no other AI-set bits at this point (the
            -- NOT_SELECTABLE Reset arm was cleared at fishing-emerge),
            -- so SetFlag is the exact ported effect. The 9x summon arm
            -- at the same site is PORTED below (2026-10-24).
            if not st.spawned then
                st.spawned = true
                creature:SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_IMMUNE_TO_PC)
                -- C++ :376-379: 9x summon at AddPos, i < 6
                -- ambusher else guardian, TEMPSUMMON_CORPSE_DESPAWN
                -- (bridge type 4); tracked in lurkerAdds so the
                -- Reset/JustDied DespawnAll arm has a bearer
                -- (PORTED 2026-10-25).
                local adds = {}
                for i = 1, 9 do
                    local pos = ADD_POS[i]
                    local entry = ENTRY_AMBUSHER
                    if i > 6 then
                        entry = ENTRY_GUARDIAN
                    end
                    local add = creature:SummonCreature(entry, pos[1], pos[2], pos[3], 0, 4)
                    if add then
                        adds[#adds + 1] = add
                    end
                end
                lurkerAdds[guid] = adds
            end
        end
    end
end

-- C++ boss_lurker_below.cpp:176-184 MoveInLineOfSight: no sight-engage
-- while !CanStartEvent (invisible, pre-fishing). The fishing trigger
-- (instance DATA_STRANGE_POOL via go_strange_pool) has no Lua model, so
-- the latch tracks the Go fight lifecycle: false until the first pull
-- (event 1), cleared on 2/4/23 (C++ Reset re-arms CanStartEvent false).
-- The CheckCanStart gate read is PORTED (boss_lurker_below.cpp:140-144:
-- GetData(DATA_STRANGE_POOL) != NOT_STARTED): the veto lifts when
-- fished OR pulled. Damage pulls bypass the scan, so the veto never
-- blocks a Go pull; the radius/valid-target legs are Go's aggro-scan guards.
local function lurkerMoveInLOS(event, creature, unit)
    local data = instanceDataOf(creature)
    local fished = data ~= nil and (data.strangePool or 0) ~= 0
    if not lurkerStarted[creature:GetGUIDLow()] and not fished then
        return true
    end
end

local function lurkerEnterCombat(event, creature)
    creature:SetCombatMovement(false) -- ScriptedAI ctor arm, boss_lurker_below.cpp:99 (ranged AI stands and casts)
    -- C++ JustEngagedWith (boss_lurker_below.cpp:171-174):
    -- SetData(THELURKERBELOWEVENT, IN_PROGRESS).
    local data = instanceDataOf(creature)
    if data then
        data:SetData(DATA_THELURKERBELOWEVENT, ENCOUNTER_IN_PROGRESS)
    end
    local guid = creature:GetGUIDLow()
    resetLurker(guid)
    lurkerState[guid] = freshLurkerState()
    lurkerStarted[guid] = true
    -- Repeats 0 = infinite (runtime.go:1189-1194 default is one-shot;
    -- the morogrim audit this tick caught this same missing arg class).
    lurkerTimers[guid] = CreateLuaEvent(function()
        lurkerTick(creature, guid)
    end, 1000, 0)
end

local function lurkerLeaveCombat(event, creature)
    despawnLurkerAdds(creature:GetGUIDLow())
    resetLurker(creature:GetGUIDLow())
    lurkerStarted[creature:GetGUIDLow()] = nil
end

local function lurkerDied(event, creature, killer)
    -- C++ JustDied (boss_lurker_below.cpp:163-168): SetData(
    -- THELURKERBELOWEVENT, DONE) then SetData(STRANGE_POOL,
    -- IN_PROGRESS), before Summons.DespawnAll.
    local data = instanceDataOf(creature)
    if data then
        data:SetData(DATA_THELURKERBELOWEVENT, ENCOUNTER_DONE)
        data:SetData(DATA_STRANGE_POOL, ENCOUNTER_IN_PROGRESS)
    end
    despawnLurkerAdds(creature:GetGUIDLow())
    resetLurker(creature:GetGUIDLow())
    lurkerStarted[creature:GetGUIDLow()] = nil
end

local function lurkerReset(event, creature)
    lurkerStarted[creature:GetGUIDLow()] = nil
    despawnLurkerAdds(creature:GetGUIDLow())
    -- C++ boss_the_lurker_below::Reset (boss_lurker_below.cpp:147-156):
    -- me->SetSwim(true) -> me->SetDisableGravity(true) (:150), both
    -- ported via their creature bridges, in C++ arm order ->
    -- Initialize() (timer re-init, covered by resetLurker).
    creature:SetSwim(true)
    creature:SetDisableGravity(true)
    -- C++ Reset (boss_lurker_below.cpp:155-156): SetData(
    -- THELURKERBELOWEVENT, NOT_STARTED) then SetData(STRANGE_POOL,
    -- NOT_STARTED) — after the swim/gravity arms, before the
    -- submerge-cast leg (submerge-cast stays out, no display bridge).
    local data = instanceDataOf(creature)
    if data then
        data:SetData(DATA_THELURKERBELOWEVENT, ENCOUNTER_NOT_STARTED)
        data:SetData(DATA_STRANGE_POOL, ENCOUNTER_NOT_STARTED)
    end
    -- Reset hygiene: an evade mid-submerge would strand the submerged
    -- IMMUNE_TO_PC bit (the modeled fight restarts unsubmerged on the
    -- next pull per the magtheridon/ragnaros-intro convention; C++
    -- Reset re-submerges via its unmodeled invisible machine).
    creature:RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_IMMUNE_TO_PC)
end

RegisterCreatureEvent(ENTRY_LURKER, 1, lurkerEnterCombat)
RegisterCreatureEvent(ENTRY_LURKER, 2, lurkerLeaveCombat)
RegisterCreatureEvent(ENTRY_LURKER, 4, lurkerDied)
RegisterCreatureEvent(ENTRY_LURKER, 23, lurkerReset)
RegisterCreatureEvent(ENTRY_LURKER, 27, lurkerMoveInLOS)

-- C++ MovementInform (boss_lurker_below.cpp:186-191):
-- ROTATE_MOTION_TYPE (15) restores REACT_AGGRESSIVE when the 20s
-- spout rotation ends (the Go rotate leg fires it — MoveRotate
-- bridge, creaturemotion.go stepCreatureRotate).
local function lurkerMovementInform(event, creature, moveType, id)
    if moveType == 15 then
        creature:SetReactState(2)
    end
end

RegisterCreatureEvent(ENTRY_LURKER, 28, lurkerMovementInform)

-- npc_coilfang_ambusher (21865) — see header.

-- C++ Initialize(): multishot 10000, shootbow 4000.
local function freshAmbusherState()
    return {
        multishot = 10000,
        shootbow = 4000,
    }
end

local function ambusherTick(creature, guid)
    local st = ambusherState[guid]
    if not st then
        return
    end

    -- MultiShot: DoCastVictim 37790 triggered, re-arm
    -- 10000+rand()%10000; the shootbow timer gains the 1500ms
    -- GCD arm (C++-exact).
    if st.multishot <= 1000 then
        if creature:GetVictim() then
            creature:CastSpell(creature:GetVictim(), SPELL_SPREAD_SHOT, true)
        end
        st.multishot = 10000 + math.random(0, 9999)
        st.shootbow = st.shootbow + 1500
    else
        st.multishot = st.multishot - 1000
    end

    -- Shoot bow: random threat-list pick -> triggered cast
    -- 37770 (the C++ AddSpellBP0(1100) arg has no bridge —
    -- quake/blaze precedent, header); re-arm 4000+rand()%5000;
    -- the multishot timer gains the 1500ms GCD arm (C++-exact).
    if st.shootbow <= 1000 then
        local target = randomThreatTarget(creature)
        if target then
            creature:CastSpell(target, SPELL_SHOOT, true)
        end
        st.shootbow = 4000 + math.random(0, 4999)
        st.multishot = st.multishot + 1500
    else
        st.shootbow = st.shootbow - 1000
    end
end

local function ambusherEnterCombat(event, creature)
    creature:SetMeleeAttack(false) -- boss_lurker_below.cpp:427: custom UpdateAI never calls DoMeleeAttackIfReady (cast-only in C++)
    creature:SetCombatMovement(false) -- ScriptedAI ctor arm, boss_lurker_below.cpp:400 (ranged AI stands and casts)
    local guid = creature:GetGUIDLow()
    resetAmbusher(guid)
    ambusherState[guid] = freshAmbusherState()
    ambusherTimers[guid] = CreateLuaEvent(function()
        ambusherTick(creature, guid)
    end, 1000, 0)
end

local function ambusherCleanup(event, creature)
    resetAmbusher(creature:GetGUIDLow())
end

RegisterCreatureEvent(ENTRY_AMBUSHER, 1, ambusherEnterCombat)
RegisterCreatureEvent(ENTRY_AMBUSHER, 2, ambusherCleanup)
RegisterCreatureEvent(ENTRY_AMBUSHER, 4, ambusherCleanup)
RegisterCreatureEvent(ENTRY_AMBUSHER, 23, ambusherCleanup)
