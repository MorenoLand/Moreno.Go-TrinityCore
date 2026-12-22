-- Storm Cloud (Zul'Drak) --
-- Lua port of src/server/scripts/Northrend/zone_zuldrak.cpp
-- (npc_storm_cloudAI — Reset()/JustAppeared() + SpellHit arms).
-- Zone-script unit per northrend_script_loader.cpp order
-- (wintergrasp done; zuldrak: npc_drakuru_shackles, npc_
-- captured_rageclaw, npc_released_offspring_harkoa, npc_
-- crusade_recruit, go_scourge_enclosure, npc_alchemist_
-- finklestein, go_finklesteins_cauldron, spell_random_
-- ingredient_aura, spell_random_ingredient, spell_pot_check,
-- spell_fetch_ingredient_aura, the four scourge_disguise
-- SpellScripts documented-only, npc_storm_cloud ported).
-- Entry (file's own StormCloud enum, verifiable from the C++
-- sources): 29939 (STORM_COULD — the file's own spelling). The
-- creature_template ScriptName binding is DB-side (no TDB in
-- this workspace).
-- Eluna creature events: 5 OnSpawn, 14 OnSpellHit, 23 OnReset.
-- Ported arm (C++ Reset() / JustAppeared()): CastSpell(me,
-- STORM_VISUAL 55708, true) — the triggered non-targeted
-- self-cast — creature:CastSpell(creature, spell, true) is the
-- vaelastrasz self-cast convention; the triggered flag is
-- accepted but not threaded by the binding (gruul reverberation
-- precedent — documented deviation, same as every other
-- triggered port). The cloud never engages, so OnReset(23)
-- re-arms the same Reset fragment (C++ Reset semantics —
-- mushroom precedent); no timers, no per-GUID state (the
-- blessed_banner shape — no Talk arm on this one).
-- Ported arm (C++ SpellHit, zone_zuldrak.cpp:929-947): Gymer's
-- Grab (55516) only; the caster (Gymer, a vehicle base) must have
-- an available seat — kit:GetAvailableSeatCount() (lua_vehicle.go
-- bridge of Vehicle::GetAvailableSeatCount, Vehicle.cpp:689-698),
-- kit nil-checked as in C++ :938 — then CastSpell(caster,
-- RIDE_VEHICLE 43671, true) + CastSpell(caster, HEALING_WINDS
-- 55549, true). The spell_quest.lua gymers_grab script-effect arm
-- casts 43671 (BP0=2) + 55424 on the same hit; both arms exist in
-- C++ (SpellScript + SpellHit), so both fire.
-- npc_drakuru_shackles — the Reset arm (SetFlag NOT_SELECTABLE,
-- GetClosePoint + SummonCreature NPC_RAGECLAW 29686, SetFacing
-- ToObject pair — the LockRageclaw facing pair (C++ :74-75) is
-- bridgeable via the atan2 twin, devourer_of_souls precedent,
-- retracting "facing" from the blocker list) stays documented-only:
-- the SpellHit quest/credit/deathstate gates are unbridged, and the
-- Reset arm alone would strand the rageclaw (no release trigger);
-- the SpellHit(55083 UNLOCK_SHACKLE) machine (player-caster +
-- quest-12861 INCOMPLETE gates -> DoCast(rageclaw, 55223)
-- triggered + setDeathState(DEAD) + KilledMonster + RemoveAura
-- (54990) + DespawnOrUnsummon) behind the quest / kill-credit / despawn bridges (SpellHit IS
-- bridged — event 14; player:KilledMonsterCredit is the blocker)
-- — documented-only. 29686 +
-- 12861 + 54990/55009/55083/55223 verifiable.
-- npc_captured_rageclaw — the Reset arm (SetFaction(FACTION_
-- FRIENDLY) + triggered self-cast 54990) is bridgeable in
-- principle (entry 29686 verifiable from the file's own enum),
-- but the release machine (SpellHit 55223: RemoveAura(55009) +
-- SetStandState(STAND) + SetFaction(template) + DoCast(me,
-- 55085) + Talk(0) + MoveRandom(10) + DespawnOrUnsummon(10s))
-- has the faction / stand-state bridges (SetFaction + SetStandState
-- both live) but not MoveRandom, the template-faction restore value,
-- or the shackles SpellHit trigger — so the Reset arm stays
-- deferred rather than ported as a stranded half (a permanently-
-- chained NPC is worse than no registration); MoveInLineOfSight overridden empty —
-- documented-only. 55085 verifiable.
-- npc_released_offspring_harkoa — the Reset arm (GetClosePoint
-- + MovePoint(0)) and the MovementInform despawn arm sit behind
-- the movement / despawn bridges — documented-only.
-- npc_crusade_recruit — the UpdateAI event machine (EVENT_
-- RECRUIT_1: RemoveFlag gossip + Talk(0) + 3s->RECRUIT_2;
-- EVENT_RECRUIT_2: SetWalk + MovePoint 10yd forward + Despawn
-- OrUnsummon(5s)) and the OnGossipSelect arm (schedule 100ms +
-- CloseGossip + CastSpell(player, 50633) + SetFacingToObject):
-- gossip itself IS bridged (RegisterCreatureGossipEvent — the
-- "no gossip bridge" claim was stale; live at
-- engine/world/gossip.go:129/369), creature:CastSpell(player) and
-- Despawn are bridged too — the real blockers are the flag /
-- emotestate writes (no UNIT_NPC_FLAGS / UNIT_FIELD_EMOTESTATE
-- write bridge), SetWalk / MovePoint (no movement bridges), and the
-- entry, which is not C++-verifiable (DB-side ScriptName bind), so
-- nothing can be registered — documented-only. The OnGossipSelect
-- me->SetFacingToObject(player) leg (zone_zuldrak.cpp :276) is
-- bridgeable via the atan2 twin (devourer_of_souls precedent) —
-- the faced target IS the Lua-available gossip player — but the
-- blockers above keep the verdict. 50633/12509 verifiable.
-- go_scourge_enclosure (GameObjectAI) — the OnGossipHello arm
-- (UseDoorOrButton + quest-12916 INCOMPLETE gate -> FindNearest
-- Creature(29928, 20yd) -> KilledMonsterCredit + dummy CastSpell
-- (dummy, 55529) + DespawnOrUnsummon(4s)): GO gossip, GO
-- FindNearestCreature, quest-status, kill-credit and cast bridges all
-- live now — verdict stands on REGISTRATION ONLY (no C++ GO entry
-- const; Despawn delay leg also unmodeled, Go Despawn is immediate).
-- 12916/29928/55529 verifiable.
-- npc_alchemist_finklestein — the facing/emote loop (EVENT_TURN_TO
-- _POT 15-26s SetFacingTo(6.230825) + EMOTE_STATE_USE_STANDING
-- _NO_SHEATHE 133 -> EVENT_TURN_BACK 11s SetFacingTo(4.886922) +
-- EMOTE_STATE_NONE 30 -> 25-41s->TURN_TO_POT) lives in
-- zone_zuldrak.lua (canonical — this file's duplicate loop removed
-- 2026-11-15; two loops seeded on every Reset and double-flipped
-- facing/emote); the ingredient events (MEDIUM_4 / MEDIUM_5 / HARD_6,
-- dispatched by the cauldron's SetData(1,1)) and OnGossipSelect
-- (zone_zuldrak.cpp:575-583) live in zone_zuldrak.lua — this file
-- carried a duplicate ev41+gossip pair for the same entry, removed
-- 2026-11-15 (both handlers fired on every SetData/gossip select,
-- doubling each Talk/cast); the cauldron GO arm
-- (player->CastSpell(player, SPELL_POT_CHECK 51046)) stays
-- documented-only: registration only (no C++ GO entry const).
-- go_finklesteins_cauldron (GameObjectAI) — OnGossipHello:
-- player->CastSpell(player, SPELL_POT_CHECK 51046): player self-cast
-- IS bridged now — verdict stands on REGISTRATION ONLY (no C++ GO
-- entry const).
-- spell_random_ingredient_aura — AuraScript periodic (51015->
-- 51134 / 51154->51105 / 51157->51107 self-casts): PORTED in
-- lua_scripts/northrend/zone_zuldrak.lua (ticks 424/438,
-- RegisterAuraEvent ev1); the "no AuraScript bridge" note here
-- is stale.
-- spell_random_ingredient — SpellScript (hit-player urand 0-10
-- / 11-15 / 16-20 -> closest 28205 25yd CastSpell(player,
-- FetchIngredients[ingredient][0]) + Talk(say, player)): PORTED in
-- lua_scripts/northrend/zone_zuldrak.lua (RegisterSpellEvent ev5);
-- the old "finishSpellCast never fires ev5" blocker is stale
-- (finishSpellCast fires ev5, spells.go:14892).
-- spell_pot_check — SpellScript (21-slot Have/Fetch aura scan
-- -> SPELL_THROW_INGREDIENT 51025 + Have-aura / item-count
-- gates -> DestroyItemCount / SetData(1,1) ingredient-advance
-- vs RemoveItems + RemoveAura(51216) + Talk(4, player) ruin
-- path; hard-tier completion -> quest-12541 INCOMPLETE gate ->
-- RemoveAura(51216) + CastSpell(player, 51111)): the caster is
-- the player (cauldron gossip self-cast); PORTED in
-- lua_scripts/northrend/zone_zuldrak.lua — the ev5 player-cast
-- fire site is live (finishSpellCast fires ev5, spells.go:14892)
-- and the SetData(1,1) leg rides CreatureEventOnSetData (41),
-- added with this port. GetQuestStatus + DestroyItemCount
-- + player HasAura/RemoveAura/CastSpell are all bridged. The full FetchIngredients
-- table (21 ingredients: 51018-51104 fetch/have pairs, item
-- ids 38336-38398, SAY 5-25) and 51015/51154/51157 + 51134/
-- 51105/51107 + 51046 + 51025 + 51111 + 51216 + 12541
-- verifiable.
-- spell_fetch_ingredient_aura — AuraScript OnRemove (expire +
-- HasAura(51216) + closest 28205 100yd -> RemoveAura(51216) +
-- Talk(4, target)): PORTED tick 438 below (fetchIngredientOnRemove,
-- ev3 over all 21 fetch-aura ids); spell_random_ingredient_aura
-- PeriodicTick PORTED tick 438 below (ev1, per-spell closures).
-- spell_scourge_disguise / spell_scourge_disguise_instability /
-- spell_scourge_disguise_expiring / spell_drop_disguise —
-- AuraScript/SpellScript (51966 transform apply/remove -> 51971
-- instability periodic with irand(30,240)s calc + 52010 expiring
-- -> whisper TEXT_DISGUISE_WARNING 28891; 54089 hit-unit ->
-- 52010): the 51966 apply/remove arms are PORTED in zone_zuldrak.lua
-- (tick 197, RegisterAuraEvent hook); the 51971 periodic tick stays
-- out (no calc-periodic hook) and the 52010 whisper stays out (no
-- Whisper bridge). 51966/51971/52010/54089/28891 verifiable.
-- npc_storm_cloud — SpellHit(55516) vehicle arm PORTED above;
-- entries 55549/55516/43671 + 55708 + 29939 verifiable.

local SPELL_STORM_VISUAL = 55708 -- zone_zuldrak.cpp:905
local SPELL_HEALING_WINDS = 55549 -- zone_zuldrak.cpp:904
local SPELL_GYMERS_GRAB = 55516 -- zone_zuldrak.cpp:906
local SPELL_RIDE_VEHICLE = 43671 -- zone_zuldrak.cpp:907

local STORM_CLOUD_ENTRY = 29939

-- C++ Reset()/JustAppeared() arm: triggered non-targeted
-- self-cast of the storm visual — one-shot per spawn / reset,
-- no timers, no per-GUID state.
local function onSpawnOrReset(_, creature)
    -- Alive-gated: the death-leg ev23 fire would be a phantom cast; the
    -- ev5 (spawn) leg still fires since a fresh spawn is always alive.
    if creature:IsAlive() then
        creature:CastSpell(creature, SPELL_STORM_VISUAL, true)
    end
end

-- C++ SpellHit (zone_zuldrak.cpp:929-947): Gymer's Grab only; the
-- caster's vehicle kit must have an available seat, then the cloud
-- rides the caster and gains Healing Winds, both triggered.
local function onSpellHit(event, creature, caster, spellId)
    if spellId ~= SPELL_GYMERS_GRAB then
        return
    end
    if caster == nil then
        return
    end
    local kit = caster:GetVehicleKit()
    if kit == nil then
        return
    end
    if kit:GetAvailableSeatCount() == 0 then
        return
    end
    creature:CastSpell(caster, SPELL_RIDE_VEHICLE, true)
    creature:CastSpell(caster, SPELL_HEALING_WINDS, true)
end

RegisterCreatureEvent(STORM_CLOUD_ENTRY, 5, onSpawnOrReset)
RegisterCreatureEvent(STORM_CLOUD_ENTRY, 14, onSpellHit)
RegisterCreatureEvent(STORM_CLOUD_ENTRY, 23, onSpawnOrReset)

-- npc_alchemist_finklestein (28205) lives in zone_zuldrak.lua
-- (canonical — Reset/loop/gossip/SetData/state all there; this
-- file's duplicate turn-to-pot loop removed 2026-11-15: both
-- loops seeded on every Reset and double-flipped facing/emote).

-- Aura registrations removed 2026-11-09: the 21 fetch-ingredient OnRemove (ev3)
-- and 3 random-ingredient PeriodicTick (ev1) arms are registered by the
-- canonical port lua_scripts/northrend/zone_zuldrak.lua (ticks 424/425);
-- two registrations double-fired every aura tick/remove.
