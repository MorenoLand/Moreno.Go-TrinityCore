-- Quest spell aura scripts -- Lua ports of the AuraScript arms in
-- src/server/scripts/Spells/spell_quest.cpp.
--
-- PORTED (tick 198, RegisterAuraEvent OnRemove = 3):
--   spell_q10929_fumping::HandleEffectRemove
--   (spell_quest.cpp:2641-2651): EFFECT_0 SPELL_AURA_DUMMY. On
--   removal by expiry only, the caster casts one of Summon Sand
--   Gnome 39240 / Summon Bone Slicer 39241 on itself, triggered
--   (C++ urand picks uniformly). The mode gate is
--   Aura:GetRemoveMode (new tick 198: SpellAuraDefines.h:61-69
--   values).
-- KNOWN LIMIT (corrected 2026-11-20, D1: the old note had this
-- backwards): player:CastSpell ALWAYS rides castSpellDirect, the
-- triggered pipeline (lua_player.go:3822-3835) — the triggered
-- argument is never even read. A port passing true matches C++
-- exactly; a port passing false still lands TRIGGERED on the
-- player path (no non-triggered player-cast path exists). The one
-- casualty is chum_the_water (non-triggered in C++); the
-- creature-path CastSpell DOES honor the flag.

local SPELL_FUMPING = 39238 -- spell_quest.cpp:2630
local SPELL_SUMMON_SAND_GNOME = 39240 -- spell_quest.cpp:2626
local SPELL_SUMMON_BONE_SLICER = 39241 -- spell_quest.cpp:2627
local AURA_REMOVE_BY_EXPIRE = 4 -- SpellAuraDefines.h:67

local function fumpingRemove(event, aura, target)
    if aura:GetRemoveMode() ~= AURA_REMOVE_BY_EXPIRE then
        return
    end
    local caster = aura:GetCaster()
    if caster == nil then
        return
    end
    if math.random(0, 1) == 0 then
        caster:CastSpell(caster, SPELL_SUMMON_SAND_GNOME, true)
    else
        caster:CastSpell(caster, SPELL_SUMMON_BONE_SLICER, true)
    end
end

RegisterAuraEvent(SPELL_FUMPING, 3, fumpingRemove)

local SPELL_FORCE_SHIELD_ARCANE_PURPLE_X3 = 43874 -- spell_quest.cpp:296
local UNIT_FLAG_IMMUNE_TO_PC = 0x00000100 -- UnitDefines.h:132
local UNIT_STATE_ROOT = 0x400 -- Unit.h:221

-- C++ spell_q11396_11399_force_shield_arcane_purple_x3_AuraScript::
-- HandleEffectApply (spell_quest.cpp:308-314): EFFECT_0 DUMMY, REAL.
-- Target immune to PC + AddUnitState(UNIT_STATE_ROOT) (bridged,
-- lua_objects.go:2424; flame-leviathan aura-apply precedent).
local function forceShieldApply(event, aura, target)
    target:SetImmuneToPC(true) -- spell_quest.cpp:308 (Validate + PC combat-end)
    target:AddUnitState(UNIT_STATE_ROOT)
end

RegisterAuraEvent(SPELL_FORCE_SHIELD_ARCANE_PURPLE_X3, 2, forceShieldApply)

-- C++ spell_q11396_11399_force_shield_arcane_purple_x3_AuraScript::
-- HandleEffectRemove (spell_quest.cpp:316-319): clears PC immunity.
local function forceShieldRemove(event, aura, target)
    target:SetImmuneToPC(false) -- spell_quest.cpp:314
end

RegisterAuraEvent(SPELL_FORCE_SHIELD_ARCANE_PURPLE_X3, 3, forceShieldRemove)

-- PORTED (tick 295, RegisterAuraEvent OnPeriodic = 1):
--   spell_q2203_thaumaturgy_channel::HandleEffectPeriodic
--   (spell_quest.cpp:137-143): EFFECT_0 PERIODIC_TRIGGER_SPELL.
--   PreventDefaultAction rides the return-true twin; the caster
--   self-casts Thaumaturgy Channel 21029, non-triggered.
--   spell_q11010_q11102_q11023_aggro_check_aura::HandleTriggerSpell
--   (spell_quest.cpp:1546-1552): EFFECT_0 PERIODIC_TRIGGER_SPELL.
--   No PreventDefaultAction, so the Go default tick still fires (no
--   return); the target self-casts Aggro Check 40112, non-triggered.
--   spell_q11010_q11102_q11023_aggro_burst::HandleEffectPeriodic
--   (spell_quest.cpp:1605-1611): EFFECT_0 PERIODIC_DUMMY. No
--   PreventDefaultAction (no return); the target self-casts Choose
--   Loc 40056, non-triggered.
--   spell_q12619_emblazon_runeblade::HandleEffectPeriodic
--   (spell_quest.cpp:2420-2429): EFFECT_0 PERIODIC_TRIGGER_SPELL.
--   PreventDefaultAction (return true); the caster self-casts the
--   effect's DBC trigger spell (aura:GetTriggerSpell(0), 0-skip),
--   triggered. KNOWN LIMIT: player:CastSpell ignores the triggered
--   flag (see header note above), same as all prior player ports.
--
-- PORTED (tick 295, RegisterAuraEvent OnApply = 2 / OnRemove = 3):
--   spell_q13264_q13276_q13288_q13289_burst_at_the_seams_59579
--   (spell_quest.cpp:2064-2103): EFFECT_0 DUMMY, REAL. On apply the
--   target self-casts, all triggered: Troll Explosion 52565,
--   Explode Abomination Meat 52520, Explode Troll Meat 52578 twice,
--   Explode Troll Bloody Meat 52580, Burst at the Seams Bone 52516.
--   On remove the target casts the kill-credit spell on the caster
--   by its entry (Icy Ghoul 31142 -> 59590, Vicious Geist 31147 ->
--   60041, Risen Alliance Soldiers 31205 -> 60039), then self-casts
--   Burst at the Seams 59580, triggered. Go OnApply is fresh-only;
--   C++ uses REAL (not REAL_OR_REAPPLY), so no re-apply delta.
--   spell_q13264_q13276_q13288_q13289_bloated_abom_feign_death
--   (spell_quest.cpp:2136-2160): EFFECT_0 DUMMY, REAL. On apply the
--   target sets UNIT_DYNFLAG_DEAD and UNIT_FLAG2_FEIGN_DEATH and,
--   as a creature, goes REACT_PASSIVE (0). On remove the creature
--   despawns. Creature-only in practice (abomination NPCs).
--
-- CLOSED (tick 295 census, corrected 2026-11-11): the remaining quest
--   classes are SpellScript-only. The "no RegisterSpellScript bridge"
--   claim is now STALE in both directions: RegisterSpellEvent ev4
--   (OnEffectHit) EXISTS and fires on the player path (spells.go:14625),
--   so no-target OnEffectHit legs port (q5206/q12634/q12683 ported
--   below); ev5 (OnEffectHitTarget) ALSO fires on the player path now
--   (a910c39d, spells.go:14668-14737: one fire per (effect, live hit
--   target), effect-major, before that effect's default), so direct
--   player-cast ev5 legs port (rows 675-686 + 690 ported below).
--   The q12619 emblazon effect SpellScript (51770) is PORTED below
--   (tick 2026-11-12); quenching_mist (53350) + read_pronouncement
--   (56278) are PORTED below (tick 2026-11-12, hunt-resolved IDs).

local SPELL_THAUMATURGY_CHANNEL_AURA = 9712 -- spell_quest.cpp:117 (class spell_q2203_thaumaturgy_channel)
local SPELL_THAUMATURGY_CHANNEL = 21029 -- spell_quest.cpp:120
local SPELL_AGGRO_CHECK_AURA = 40113 -- spell_quest.cpp:1535 (class spell_q11010_q11102_q11023_aggro_check_aura)
local SPELL_AGGRO_CHECK = 40112 -- spell_quest.cpp:1530
local SPELL_AGGRO_BURST_AURA = 40119 -- spell_quest.cpp:1594 (class spell_q11010_q11102_q11023_aggro_burst)
local SPELL_CHOOSE_LOC = 40056 -- spell_quest.cpp:1529
local SPELL_EMBLAZON_RUNEBLADE = 51769 -- spell_quest.cpp:2412 (class spell_q12619_emblazon_runeblade)
local SPELL_BLOATED_ABOMINATION_FEIGN_DEATH = 52593 -- spell_quest.cpp:2002
local UNIT_DYNAMIC_FLAGS = 79 -- UpdateFields.h:136 (OBJECT_END 6 + 0x49)
local UNIT_DYNFLAG_DEAD = 0x20 -- SharedDefines.h:3133
local UNIT_FIELD_FLAGS_2 = 60 -- UpdateFields.h:118 (OBJECT_END 6 + 0x36)
local UNIT_FLAG2_FEIGN_DEATH = 0x1 -- UnitDefines.h:161
local REACT_PASSIVE = 0

local function thaumaturgyChannelTick(event, aura, target)
    local caster = aura:GetCaster()
    if caster ~= nil then
        caster:CastSpell(caster, SPELL_THAUMATURGY_CHANNEL, false)
    end
    return true
end

RegisterAuraEvent(SPELL_THAUMATURGY_CHANNEL_AURA, 1, thaumaturgyChannelTick)

local function aggroCheckAuraTick(event, aura, target)
    target:CastSpell(target, SPELL_AGGRO_CHECK, false)
end

RegisterAuraEvent(SPELL_AGGRO_CHECK_AURA, 1, aggroCheckAuraTick)

local function aggroBurstTick(event, aura, target)
    target:CastSpell(target, SPELL_CHOOSE_LOC, false)
end

RegisterAuraEvent(SPELL_AGGRO_BURST_AURA, 1, aggroBurstTick)

local function emblazonRunebladeTick(event, aura, target)
    local trigger = aura:GetTriggerSpell(0)
    if trigger == 0 then
        return true
    end
    local caster = aura:GetCaster()
    if caster ~= nil then
        caster:CastSpell(caster, trigger, true)
    end
    return true
end

RegisterAuraEvent(SPELL_EMBLAZON_RUNEBLADE, 1, emblazonRunebladeTick)

-- PORTED IN GO, not Lua (case 51770, handleEffectScriptEffect,
--   spells.go): finishSpellCast fires ev4 once per effect and ev5 once
--   per hit target before the script-effect leg, so a Lua handler would
--   cast the effect-0 value spell twice (a910c39d ev5-site double-fire
--   audit). The Go case carries the documented triggered-funnel delta.

local function bloatedAbomFeignDeathApply(event, aura, target)
    target:SetFlag(UNIT_DYNAMIC_FLAGS, UNIT_DYNFLAG_DEAD)
    target:SetFlag(UNIT_FIELD_FLAGS_2, UNIT_FLAG2_FEIGN_DEATH)
    local creature = target:ToCreature()
    if creature ~= nil then
        creature:SetReactState(REACT_PASSIVE)
    end
end

RegisterAuraEvent(SPELL_BLOATED_ABOMINATION_FEIGN_DEATH, 2, bloatedAbomFeignDeathApply)

local function bloatedAbomFeignDeathRemove(event, aura, target)
    local creature = target:ToCreature()
    if creature ~= nil then
        creature:DespawnOrUnsummon()
    end
end

RegisterAuraEvent(SPELL_BLOATED_ABOMINATION_FEIGN_DEATH, 3, bloatedAbomFeignDeathRemove)

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnEffectHit = 4):
--   spell_q5206_test_fetid_skull (spell_quest.cpp:164-214): EFFECT_0
--   DUMMY OnEffectHit, caster-is-player Load gate (explicit
--   GetTypeId()==4 check — ev4 also fires on the creature path,
--   boss_ai.go:3373). 50% roll: Create Resonating
--   Skull 17269, else Create Bone Dust 17270, triggered self-cast.
--   spell_q12634_despawn_fruit_tosser (spell_quest.cpp:603-649):
--   EFFECT_0 DUMMY OnEffectHit. urand(0,3): 1 -> Orange Falls to
--   Ground 51837, 2 -> Papaya Falls to Ground 51839, 0/3 -> Bananas
--   Fall to Ground 51836; then a 5% roll overrides to Summon
--   Adventurous Dwarf 52070. Triggered self-cast.
--   spell_q12683_take_sputum_sample (spell_quest.cpp:651-685):
--   EFFECT_0 DUMMY OnEffectHit. reqAuraId is the spell's EFFECT_1
--   DBC value, the cast spell its EFFECT_0 DBC value (both via
--   spell:GetEffectValue, lua_spell.go:215); if the caster has the
--   aura, it casts the spell on itself, triggered. C++ checks
--   HasAuraEffect(reqAuraId, 0) (aura with an effect at index 0);
--   this tick's unit:HasAuraEffect bridge (lua_player.go /
--   lua_creature_events.go, the GetAuraEffect nil twin) ports it
--   exactly — the old HasAura twin + its KNOWN DELTA note are
--   retired.
--   The ev4 hook fires on the player path (spells.go:14625, ahead of
--   the effects loop, matching C++ HIT-phase order); the ev5
--   OnEffectHitTarget hook fires on the player path too (a910c39d,
--   spells.go:14668-14737) — the funnel-only claim is STALE,
--   corrected tick 2026-11-12.
--   KNOWN LIMIT: player:CastSpell ignores the triggered flag (see
--   header note above), same as all prior player ports.

local SPELL_TEST_FETID_SKULL = 17271 -- spell_quest.cpp:164 (class spell_q5206_test_fetid_skull)
local SPELL_CREATE_RESONATING_SKULL = 17269 -- spell_quest.cpp:160
local SPELL_CREATE_BONE_DUST = 17270 -- spell_quest.cpp:161
local SPELL_DESPAWN_FRUIT_TOSSER = 51840 -- spell_quest.cpp:594 (class spell_q12634_despawn_fruit_tosser)
local SPELL_BANANAS_FALL_TO_GROUND = 51836 -- spell_quest.cpp:597
local SPELL_ORANGE_FALLS_TO_GROUND = 51837 -- spell_quest.cpp:598
local SPELL_PAPAYA_FALLS_TO_GROUND = 51839 -- spell_quest.cpp:599
local SPELL_SUMMON_ADVENTUROUS_DWARF = 52070 -- spell_quest.cpp:600
local SPELL_TAKE_SPUTUM_SAMPLE = 52308 -- spell_quest.cpp:650 (class spell_q12683_take_sputum_sample)

local function testFetidSkullHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if caster:GetTypeId() ~= 4 then
        return
    end
    if math.random(0, 1) == 0 then
        caster:CastSpell(caster, SPELL_CREATE_RESONATING_SKULL, true)
    else
        caster:CastSpell(caster, SPELL_CREATE_BONE_DUST, true)
    end
end

RegisterSpellEvent(SPELL_TEST_FETID_SKULL, 4, testFetidSkullHit)

local function despawnFruitTosserHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local spellId = SPELL_BANANAS_FALL_TO_GROUND
    local roll = math.random(0, 3)
    if roll == 1 then
        spellId = SPELL_ORANGE_FALLS_TO_GROUND
    elseif roll == 2 then
        spellId = SPELL_PAPAYA_FALLS_TO_GROUND
    end
    if math.random(1, 100) <= 5 then
        spellId = SPELL_SUMMON_ADVENTUROUS_DWARF
    end
    caster:CastSpell(caster, spellId, true)
end

RegisterSpellEvent(SPELL_DESPAWN_FRUIT_TOSSER, 4, despawnFruitTosserHit)

local function takeSputumSampleHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local reqAuraId = spell:GetEffectValue(1)
    if reqAuraId > 0 and caster:HasAuraEffect(reqAuraId, 0) then
        local spellId = spell:GetEffectValue(0)
        if spellId > 0 then
            caster:CastSpell(caster, spellId, true)
        end
    end
end

RegisterSpellEvent(SPELL_TAKE_SPUTUM_SAMPLE, 4, takeSputumSampleHit)

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnEffectHit = 4):
--   spell_symbol_of_life_dummy (spell_quest.cpp:845-881): EFFECT_0
--   DUMMY OnEffectHitTarget, reached via ev4 + spell:GetTarget()
--   (ev5 has a direct-path fire site too now, a910c39d — the ev4
--   route stands, fired ahead of the effects loop). If the hit creature has Permanent
--   Feign Death 29266, the aura is removed, UNIT_DYNAMIC_FLAGS (79)
--   and UNIT_FIELD_FLAGS_2 (60) are cleared to 0 (RemoveFlag with a
--   full mask is the SetUInt32Value twin, lua_creature_events.go:6130),
--   health is set to half max and mana to 75% of max.
--   spell_q12659_ahunaes_knife (spell_quest.cpp:888-924): EFFECT_0
--   DUMMY OnEffectHitTarget, ev5 (live registration; the old ev4-route
--   note was stale). Caster-is-player Load gate is an explicit
--   GetTypeId()==4 check.
--   The hit creature despawns, then the caster takes Scalps kill
--   credit 28622.
--   spell_q9452_cast_net (spell_quest.cpp:1123-1169): EFFECT_0 DUMMY
--   OnEffectHit is ev4-native (no target needed; caster-is-player
--   Load gate is an explicit GetTypeId()==4 check): 66% AddItem Red
--   Snapper 23614, else the caster self-casts Fished Up Murloc 29869,
--   triggered. Binding 29866 is enum-grounded (SPELL_CAST_NET,
--   :1128; effect layout EFFECT_0 DUMMY + EFFECT_1 ACTIVATE_OBJECT
--   matches the Register at :1156-1157).
--   KNOWN DELTAS: ev4 fires ahead of the effects loop, before miss
--   filtering — the C++ arms fire only on a hit target; all three
--   spells target friendly/helpless units, so a miss is
--   near-impossible. C++ PreventHitDefaultEffect has no ev4 twin
--   (notification-only); the q9452 dummy effect has no Go default leg
--   to suppress. The triggered self-cast (29869) rides castSpellDirect
--   and lands triggered, matching C++ (see corrected header note).
--
-- PORTED (tick 2026-11-12, hunt-resolved bindings 48917/32146/54190/
--   66741 — see the HUNT block at the end of the file):
--   spell_q10041_q10040_who_are_they (spell_quest.cpp:803-841),
--   spell_q9874_liquid_fire (:930-971), spell_q12805_lifeblood_dummy
--   (:975-1013), spell_q14112_14145_chum_the_water (:1083-1116).
--   STAY OUT (same tick, hunt-confirmed 2026-11-12: the binding-ID
--   hunt agent found no binding ID for either):
--   spell_q14076_14092_pound_drum (spell_quest.cpp:1173-1210):
--   PORTED IN PART tick 2026-11-12 (binding 66512 per TDB 335.26091
--   spell_script_names 'spell_icecrown_pound_drum'): the OnCast ev1
--   50/50 self-cast 66510/66492 triggered is in; the GO
--   SetLootState(3) OnEffectHitTarget leg STAYS OUT (ev5 never fires
--   for GO targets, spells.go; no GetHitGObj bridge).
--   spell_q12279_cast_net (spell_quest.cpp:1210-1235): single
--   EFFECT_1 ACTIVATE_OBJECT OnEffectHitTarget leg, GO SetLootState
--   only — STAYS OUT, TDB-verified tick 2026-11-12: no 'cast_net' row
--   in TDB 335.26091 spell_script_names (nor any AC row), so the
--   binding spell is unidentifiable from C++ (no comment, no enum);
--   secondary: ev5-only + GO targets never fire (spells.go). The
--   q14076 GO leg has since PORTED via ev4 (tick 2026-11-20); the
--   q9452 HandleActiveObject leg (:1157) PORTED the same tick via ev4
--   (castNetGOLEGHit below) once the player-path prevent twin landed
--   (lua_spell.go / spells.go finishSpellCast): the veto suppresses
--   the Go default ACTIVATE_OBJECT leg (MiscValue 15 = Despawn,
--   Wowhead WotLK 29866 Effect #2 "Activate Object (15)";
--   GameObjectActions::Despawn, GameObjectData.h:675), which would
--   otherwise DESPAWN the school GO instead of double-Using it.
--   spell_q1846_bending_shinbone (spell_quest.cpp:96-120): PORTED
--   tick 2026-11-20 via the ev4 no-target path (see the handler
--   above) — the 2026-11-12 STAY-OUT (ev5-only reasoning) is
--   overturned; the item GUID rides the spell object into ev4.
--   Census go_hit/lua_hit true on 691/693/694/695/696/697/698/699 are
--   phantoms (zero class-name hits in engine/ + lua_scripts/).

local SPELL_SYMBOL_OF_LIFE = 8593 -- spell_quest.cpp:844 (class spell_symbol_of_life_dummy)
local SPELL_PERMANENT_FEIGN_DEATH = 29266 -- spell_quest.cpp:842
local POWER_MANA = 0
local CLEAR_ALL_FLAGS = 0xFFFFFFFF -- RemoveFlag full-mask twin of SetUInt32Value(field, 0)
local SPELL_CAST_NET = 29866 -- spell_quest.cpp:1128 (class spell_q9452_cast_net)
local ITEM_RED_SNAPPER = 23614 -- spell_quest.cpp:1127
local SPELL_FISHED_UP_MURLOC = 29869 -- spell_quest.cpp:1129

local function symbolOfLifeHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local target = spell:GetTarget()
    if target == nil or target:GetObjectType() ~= "Creature" then
        return
    end
    if target:HasAura(SPELL_PERMANENT_FEIGN_DEATH) then
        target:RemoveAura(SPELL_PERMANENT_FEIGN_DEATH)
        target:RemoveFlag(UNIT_DYNAMIC_FLAGS, CLEAR_ALL_FLAGS)
        target:RemoveFlag(UNIT_FIELD_FLAGS_2, CLEAR_ALL_FLAGS)
        target:SetHealth(math.floor(target:GetMaxHealth() / 2))
        target:SetPower(POWER_MANA, math.floor(target:GetMaxPower(POWER_MANA) * 0.75))
    end
end

RegisterSpellEvent(SPELL_SYMBOL_OF_LIFE, 4, symbolOfLifeHit)

local function castNetHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if caster:GetTypeId() ~= 4 then
        return
    end
    if math.random(1, 100) <= 66 then
        caster:AddItem(ITEM_RED_SNAPPER, 1)
    else
        caster:CastSpell(caster, SPELL_FISHED_UP_MURLOC, true)
    end
end

RegisterSpellEvent(SPELL_CAST_NET, 4, castNetHit)

-- PORTED (tick 2026-11-20, RegisterSpellEvent OnEffectHit = 4):
--   spell_q9452_cast_net GO leg (spell_quest.cpp:1145-1153):
--   EFFECT_1 ACTIVATE_OBJECT OnEffectHitTarget, GetHitGObj()->
--   SetRespawnTime(2 or 3 min, 50/50), Use(caster),
--   SetLootState(GO_JUST_DEACTIVATED = 3), with
--   PreventHitDefaultEffect(1) suppressing the Go default
--   ACTIVATE_OBJECT leg (MiscValue 15 = Despawn would delete the
--   school GO). Reachable via ev4: ev5 never fires for GO targets
--   (spells.go ev5 loop skips 0xF110) but ev4 fires once per
--   non-zero effect with the GO as target (spell:GetTarget()
--   resolves GOs). The veto rides the player-path prevent twin
--   landed this tick (lua_spell.go / spells.go finishSpellCast).
--   DELTA: the 2-3 min respawn rides the loot-release timer's
--   stored-delay read (loot.go), not a map-tick GO respawn; Use()
--   runs the server twin without the player-only legs.

local function castNetGOLEGHit(event, spell, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    local target = spell:GetTarget()
    if target == nil or target:GetObjectType() ~= "GameObject" then
        return
    end
    spell:PreventHitDefaultEffect(1)
    if math.random(1, 100) <= 50 then
        target:SetRespawnTime(120)
    else
        target:SetRespawnTime(180)
    end
    target:Use()
    target:SetLootState(3)
end

RegisterSpellEvent(SPELL_CAST_NET, 4, castNetGOLEGHit)

-- PORTED (tick 2026-11-20, RegisterSpellEvent OnEffectHit = 4):
--   spell_q1846_bending_shinbone (spell_quest.cpp:96-120): EFFECT_0
--   SCRIPT_EFFECT. The arm is reachable via ev4 on the no-target path:
--   an item-target cast holds no unit/GO target, so finishSpellCast
--   early-returns (spells.go:14440-14468) and fireSpellScriptEffectHitNoTarget
--   fires ev4 once per non-zero effect with the item GUID on the spell
--   object (spells.go:10340-10357). C++ gate mirrored exactly: proceed
--   with an item target, else only for a player caster (creatures hold
--   no items, so the non-player-with-item branch is unreachable).
--   20% roll: self-cast 8854 else 8855, triggered. Binding 8856 per AC
--   'spell_q1846_bending_shinbone' + TDB 'spell_undercity_bending_shinbone'.
--   DORMANT until Spell.dbc ships the 8856 row.

local SPELL_BENDING_SHINBONE = 8856 -- spell_quest.cpp:96 (class spell_q1846_bending_shinbone)
local SPELL_BENDING_SHINBONE1 = 8854 -- spell_quest.cpp:92
local SPELL_BENDING_SHINBONE2 = 8855 -- spell_quest.cpp:93

local function bendingShinboneHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local target = spell:GetTarget()
    if target == nil and caster:GetTypeId() ~= 4 then
        return
    end
    if math.random(1, 100) <= 20 then
        caster:CastSpell(caster, SPELL_BENDING_SHINBONE1, true)
    else
        caster:CastSpell(caster, SPELL_BENDING_SHINBONE2, true)
    end
end

RegisterSpellEvent(SPELL_BENDING_SHINBONE, 4, bendingShinboneHit)

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnEffectHit = 4):
--   spell_q11010_q11102_q11023_choose_loc (spell_quest.cpp:1624-1660):
--   EFFECT_0 DUMMY OnEffectHit. Caster searches players in 65yd
--   (GetPlayersInRange, shared worldobject range surface); any player
--   flying gets a Fel Cannon 23082 summoned at their position
--   (SummonCreature entry,x,y,z,0 — default summonType 7 is the C++
--   MANUAL_DESPAWN default). No Load() gate in C++ (caster is the
--   burst-aura target, creature or player; ev4 fires on both paths).
--   KNOWN DELTA: C++ checks HasAuraType(SPELL_AURA_FLY) or
--   MOD_INCREASE_MOUNTED_FLIGHT_SPEED (unbridged); this uses
--   player:IsFlying() (movement-flag based, lua_player.go:1500) —
--   identical for mounted/flight-form players, reads false before
--   the first movement packet.

local NPC_FEL_CANNON2 = 23082 -- spell_quest.cpp:1532 (Quest11010_11102_11023Data)

local function chooseLocHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    for _, player in ipairs(caster:GetPlayersInRange(65)) do
        if player:IsFlying() then
            caster:SummonCreature(NPC_FEL_CANNON2, player:GetX(), player:GetY(), player:GetZ(), 0)
        end
    end
end

RegisterSpellEvent(SPELL_CHOOSE_LOC, 4, chooseLocHit)

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13665_q13790_bested_trigger (spell_quest.cpp:2698-2724):
--   EFFECT_0 SCRIPT_EFFECT OnEffectHitTarget. The hit unit's
--   charmer-or-owner-or-self self-casts the effect's DBC value
--   (spell:GetEffectValue(0)), triggered. Binding: the 14 spell IDs
--   in the C++ comment (:2696-2697) — 13665/13745/13750/13756/13761/
--   13767/13772/13777/13782/13787 (The Grand Melee) + 13790/13793/
--   13811/13814 (Among the Champions). ev5 fires on the creature
--   path (boss_ai.go:3402 loop inside castCreatureSpellInternalWith-
--   BasePoints); the caster is the defeated champion creature.
--   GetCharmerOrOwnerOrSelf is bridged exactly: GetControllerGUIDS
--   (charmer else owner else own GUID — lua_creature_events.go:524,
--   lua_player.go:232) resolved via the GetPlayerByGUID global
--   (scripting/runtime.go:1366) or, for creature targets,
--   GetCreatureByGUID (lua_creature_events.go:4050); unresolvable
--   GUIDs fall through to the hit unit. KNOWN LIMIT: player:CastSpell
--   ignores the triggered flag (see header note above), same as all
--   prior player ports.

local BESTED_TRIGGER_SPELLS = {13665, 13745, 13750, 13756, 13761, 13767, 13772, 13777, 13782, 13787, 13790, 13793, 13811, 13814} -- spell_quest.cpp:2696-2697

local function bestedTriggerHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil then
        return
    end
    local target = hitTarget
    local guid = hitTarget:GetControllerGUIDS()
    if guid ~= 0 then
        local resolved = GetPlayerByGUID(guid)
        if resolved == nil and hitTarget:GetObjectType() == "Creature" then
            resolved = hitTarget:GetCreatureByGUID(guid)
        end
        if resolved ~= nil then
            target = resolved
        end
    end
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        target:CastSpell(target, spellId, true)
    end
end

for _, spellId in ipairs(BESTED_TRIGGER_SPELLS) do
    RegisterSpellEvent(spellId, 5, bestedTriggerHit)
end

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnEffectHit = 4):
--   spell_q11306_failed_mix_43376 (spell_quest.cpp:2836-2863):
--   EFFECT_1 SEND_EVENT OnEffectHit. The caster finds the nearest
--   Generic Trigger Lab 24042 within 100yd; it whispers Talk(0) to
--   the caster. Binding 43376 is in the class name.
--   spell_q11306_failed_mix_43378 (spell_quest.cpp:2864-2892):
--   EFFECT_2 SEND_EVENT OnEffectHit, same shape, Talk(1). Binding
--   43378 is in the class name. ev4 fires on the player path
--   (spells.go:14625); the caster is the player mixing the blood.
--   Talk(textId, whisperTarget) is the bridged AI::Talk twin
--   (lua_creature_events.go:1196); FindNearestCreature(entry, dist)
--   is bridged on player + creature surfaces.

local SPELL_FAILED_MIX_43376 = 43376 -- spell_quest.cpp:2836 (class spell_q11306_failed_mix_43376)
local SPELL_FAILED_MIX_43378 = 43378 -- spell_quest.cpp:2864 (class spell_q11306_failed_mix_43378)
local CREATURE_GENERIC_TRIGGER_LAB = 24042 -- spell_quest.cpp:2762 (ApplyHeatAndStir enum)
local TALK_FAILED_MIX_0 = 0 -- spell_quest.cpp:2764
local TALK_FAILED_MIX_1 = 1 -- spell_quest.cpp:2765

local function failedMix43376Hit(event, spell, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local trigger = caster:FindNearestCreature(CREATURE_GENERIC_TRIGGER_LAB, 100)
    if trigger ~= nil then
        trigger:Talk(TALK_FAILED_MIX_0, caster)
    end
end

RegisterSpellEvent(SPELL_FAILED_MIX_43376, 4, failedMix43376Hit)

local function failedMix43378Hit(event, spell, effectIndex)
    if effectIndex ~= 2 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local trigger = caster:FindNearestCreature(CREATURE_GENERIC_TRIGGER_LAB, 100)
    if trigger ~= nil then
        trigger:Talk(TALK_FAILED_MIX_1, caster)
    end
end

RegisterSpellEvent(SPELL_FAILED_MIX_43378, 4, failedMix43378Hit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHit = 4):
--   spell_q11306_mixing_blood (spell_quest.cpp:2766-2793): EFFECT_1
--   SEND_EVENT OnEffectHit, binding 43972 per TDB 335.26091
--   spell_script_names ('spell_fjord_mixing_blood'). Handler at the
--   end of this file (after the HUNT table): the caster finds the
--   nearest Generic Trigger Lab 24042 within 100yd; it casts Spurts
--   and Smoke 38594 on itself. ADJUDICATION: C++
--   trigger->AI()->DoCastSelf(38594) is UnitAI::DoCastSelf with
--   default args (UnitAI.h:320: DoCast(me, spellId, {})) — a
--   NON-triggered self-cast, so the 2-arg trigger:CastSpell(trigger,
--   38594) is the exact twin (no DoCastSelf bridge needed; the
--   nearest-creature + self-cast pieces exist).

-- PORTED (tick 2026-11-11, RegisterSpellEvent OnCheckCast = 8):
--   spell_q11010_q11102_q11023_q11008_check_fly_mount
--   (spell_quest.cpp:1671-1678): OnCheckCast. The caster must carry
--   a SPELL_AURA_FLY (201) or MOD_INCREASE_MOUNTED_FLIGHT_SPEED
--   (207) aura, else SPELL_FAILED_CANT_DO_THAT_RIGHT_NOW (173).
--   Both 39844 (Skyguard Blasting Charge) and 40160 (Throw Bomb)
--   share the one C++ loader, so both bind here. Retires the
--   hardcoded spells.go gate (same arm, fired before the combo-point
--   leg); the ev8 consult fires after it, matching C++ CheckCast
--   order (combo points Spell.cpp:6186-6209, OnCheckCast at the end
--   :7977-7996). caster:HasAuraType is the Unit::HasAuraType bridge
--   (lua_player.go:2796); GetCaster is the session player on this
--   path, so a nil caster fails closed.

local SPELL_SKYGUARD_BLASTING_CHARGE = 39844 -- spell_quest.cpp:1662 (class spell_q11010_q11102_q11023_q11008_check_fly_mount)
local SPELL_THROW_BOMB = 40160 -- spell_quest.cpp:1662
local SPELL_AURA_FLY = 201 -- SpellAuraDefines.h:281
local SPELL_AURA_MOD_INCREASE_MOUNTED_FLIGHT_SPEED = 207 -- SpellAuraDefines.h:287
local SPELL_FAILED_CANT_DO_THAT_RIGHT_NOW = 173 -- SharedDefines.h
local SPELL_CAST_OK = 255 -- SharedDefines.h:1171

local function checkFlyMountCheckCast(event, spell)
    local caster = spell:GetCaster()
    if caster == nil then
        return SPELL_FAILED_CANT_DO_THAT_RIGHT_NOW
    end
    if not (caster:HasAuraType(SPELL_AURA_FLY) or caster:HasAuraType(SPELL_AURA_MOD_INCREASE_MOUNTED_FLIGHT_SPEED)) then
        return SPELL_FAILED_CANT_DO_THAT_RIGHT_NOW
    end
    return SPELL_CAST_OK
end

RegisterSpellEvent(SPELL_SKYGUARD_BLASTING_CHARGE, 8, checkFlyMountCheckCast)
RegisterSpellEvent(SPELL_THROW_BOMB, 8, checkFlyMountCheckCast)

-- STAY OUT (tick 2026-11-11 census rows 712-721 + 736-738, verified
--   name-by-name: all 13 classes have ZERO hits in engine/ +
--   lua_scripts/, so the census go_hit/lua_hit=true flags on these
--   no-id/comment-block rows are phantoms, as are the go_hit=true
--   flags on bested rows 724/727/731/732 — those IDs appear in Go
--   only as unrelated constants):
--   spell_q12527_zuldrak_rat (spell_quest.cpp:1697-1736): PORTED tick
--   2026-11-12 (binding 50894, HUNT block at end of file). The
--   GetHitAura gate is ported as a pre-hit aura read +1 (see the
--   handler note); no bridge build was needed.
--   spell_q12730_quenching_mist (:1767-1806): PORTED tick 2026-11-12
--   (binding 53350, HUNT block at end of file).
--   spell_q13291_q13292_q13239_q13261_frostbrood_skytalon_grab_decoy
--   (:1808-1843): PORTED tick 2026-11-12 (binding 59318, HUNT block
--   at end of file). Its sibling armored_decoy_summon_skytalon
--   (59303) stays out: no OnDestinationTargetSelect bridge, and
--   the +20 Z leg is already in Go (see the HUNT block).
--   spell_q13011_bear_flank_master (:1907-1956): PORTED tick
--   2026-11-12 (binding 56565, HUNT block at end of file) — the
--   "no binding ID" line above is superseded by 349bdee8.
--   spell_q13086_cannons_target (:1957-1985): PORTED tick 2026-11-12
--   (bindings 57385 + 57412 per TDB 335.26091 spell_script_names
--   'spell_icecrown_cannons_target'); ev4 DUMMY, caster casts
--   GetEffectValue() triggered at the explicit dest via CastSpellAoF
--   (bridged both surfaces) + the new player-surface
--   spell:GetExplTargetDest (lua_spell.go).
--   spell_q12641_recall_eye_of_acherus (:2381-2415): PORTED tick
--   2026-11-12 (binding 52694, HUNT block at end of file) — the
--   StopCastingCharm/BindSight bridges were built this tick
--   (lua_player.go) and the port uses them + GetControllerGUID.
--   spell_q12919_gymers_grab (:2474-2514): PORTED tick 2026-11-12
--   (binding 55516, HUNT block at end of file).
--   spell_q12919_gymers_throw (:2515-2551): PORTED tick 2026-11-12
--   (binding 55421, HUNT block at end of file).
--   spell_q13400_illidan_kill_master (:2552-2590): PORTED tick
--   2026-11-12 (binding 61752, HUNT block at end of file).
--   spell_q12414_hand_over_reins (:2666-2697): PORTED tick 2026-11-12
--   (binding 49285, HUNT block at end of file).
--   spell_59064_59439_portals (:2726-2765): PORTED tick 2026-11-12
--   (bindings 59064/59439, class name) — the old stay-out reason
--   (no ev5 direct-path fire site) was stale: the ev5 player-path
--   site is live (a910c39d, spells.go:14668-14737).
--   spell_q11306_mixing_blood (:2766-2793): PORTED tick 2026-11-12
--   (binding 43972, HUNT block at end of file) — DoCastSelf
--   adjudicated: default args = non-triggered self-cast.
--   spell_q11306_mixing_vrykul_blood (:2794-2835): PORTED tick
--   2026-11-12 (binding 43375, HUNT block at end of file).
--   spell_q12661_q12669_q12676_q12677_q12713_summon_stefan (:1734-1764):
--   OnDestinationTargetSelect ONLY (+20Z on TARGET_DEST_CASTER_BACK) —
--   no bridge; the leg is already in Go (target_dest_targets.go:512,
--   spell 55368).
--   spell_q12847_summon_soul_moveto_bunny (:1873-1907):
--   OnDestinationTargetSelect ONLY (+2.5Z on TARGET_DEST_CASTER) —
--   no bridge; binding 12601 RESOLVED tick 2026-11-12 per TDB
--   335.26091 spell_script_names ('spell_icecrown_summon_soul_moveto_bunny')
--   but the arm stays out (no dest-select bridge) — the +2.5Z leg
--   is already in Go, keyed on 12601.

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   The ev5 player-path fire site is live (a910c39d,
--   spells.go:14668-14737): one fire per (effect, live hit target),
--   effect-major, before that effect's default; missed, immune and
--   GO targets never fire. The tick-295 header claim that ev5 fires
--   on the player path only inside the triggered funnel is STALE.
--   spell_generic_quest_update_entry_SpellScript
--   (spell_quest.cpp:35-77): OnEffectHitTarget, hit creature, not a
--   pet, entry == original -> UpdateEntry(new) + EngageWithTarget
--   (shouldAttack, all three rows) + despawn when set (none here).
--   The IsPet gate has no bridge and is vacuous behind the entry
--   check (the entry pins the exact quest NPC). One factory covers
--   all three bindings: q55_sacred_cleansing (8913, EFFECT_1,
--   Morbent 1200 -> Weakened Morbent 24782), q10255_administer_
--   antidote (34665, EFFECT_0, Helboar 16880 -> Dreadtusk 16992),
--   q11515_fel_siphon_dummy (44936, EFFECT_0, Felblood Initiate
--   24918 -> Emaciated Felblood 24955).
--   spell_q6124_6129_apply_salve (spell_quest.cpp:215-275): EFFECT_0
--   DUMMY ev5. Caster-is-player Load gate + cast-item gate (both
--   explicit checks); Horde cures the sickly gazelle 12296 -> 12297,
--   Alliance the sickly deer 12298 -> 12299, then 30s despawn +
--   KilledMonsterCredit(new entry). player:GetTeam (lua_player.go:386,
--   characters.go teamForRace: Alliance 0, Horde 1) is the C++
--   TeamId twin.
--   spell_q11396_11399_scourging_crystal_controller
--   (spell_quest.cpp:332-367): EFFECT_0 DUMMY ev5, binding 50133.
--   Hit creature with the 43874 force shield and without the 43878
--   controller aura gets 43878 cast on it, non-triggered with the
--   cast item (Go player CastSpell takes no item arg — the cast
--   rides un-attributed; the triggered flag is ignored on the player
--   path, see header note).
--   spell_q11396_11399_scourging_crystal_controller_dummy
--   (spell_quest.cpp:368-397): EFFECT_0 DUMMY ev5, binding 43882.
--   Hit creature loses the 43874 force shield (RemoveAurasDueToSpell
--   twin is creature:RemoveAura, lua_creature_events.go:1676 — the
--   symbolOfLife precedent).
--   spell_q11587_arcane_prisoner_rescue (spell_quest.cpp:428-461):
--   EFFECT_0 DUMMY ev5, binding 45449. 50/50 self-cast Summon Arcane
--   Prisoner Male 45446 / Female 45448, triggered.
--   spell_q11730_ultrasonic_screwdriver (spell_quest.cpp:480-551):
--   EFFECT_0 DUMMY ev5, binding 46023. Caster-is-player + cast-item
--   Load gate (explicit checks); hit creature entry picks the summon
--   (25752 -> 46063, 25753 -> 46068, 25758 -> 46058, 25792 -> 46066,
--   25793 -> 46034), non-triggered self-cast with the cast item (same
--   no-item-arg delta as 50133), then Robot Kill Credit 46027
--   triggered + immediate despawn.
--   spell_q12459_seeds_of_natures_wrath (spell_quest.cpp:556-601):
--   EFFECT_0 DUMMY ev5, binding 49587. Hit creature entry picks the
--   weakened entry (26841 -> 27821, 27808 -> 27809, 27122 -> 27807).
--   spell_q12851_going_bearback (spell_quest.cpp:696-746): AuraScript
--   ONLY, no SpellScript arm — ported as RegisterAuraEvent OnApply
--   = 2 (no AfterApply aura event exists; the arm only reads
--   HasAura(54683) and casts, so the after-vs-on timing is
--   immaterial). Target already ablaze (54683) -> nothing; else the
--   caster's charmer-or-owner-player (GetControllerGUIDS +
--   GetPlayerByGUID, the bested-trigger pattern — a player caster
--   resolves to itself, an unresolvable controller casts nothing,
--   like the C++ null) gets the entry's credit (Frostworg 29358 ->
--   58183, Frostgiant 29351 -> 58184) from the target, and the target
--   self-casts Immolation 54690 + Ablaze 54683, all triggered.
--   DELTAS: Go OnApply is fresh-only vs C++ REAL_OR_REAPPLY, so a
--   re-apply after Ablaze expires re-grants nothing (the HasAura
--   gate makes re-applies no-ops while Ablaze holds).
--   KNOWN LIMIT: player:CastSpell ignores the triggered flag (see
--   header note above), same as all prior player ports.

local SPELL_SACRED_CLEANSING = 8913 -- spell_quest.cpp:79 (class spell_q55_sacred_cleansing)
local NPC_MORBENT = 1200 -- spell_quest.cpp:75
local NPC_WEAKENED_MORBENT = 24782 -- spell_quest.cpp:76
local SPELL_ADMINISTER_ANTIDOTE = 34665 -- spell_quest.cpp:276 (class spell_q10255_administer_antidote)
local NPC_HELBOAR = 16880 -- spell_quest.cpp:272
local NPC_DREADTUSK = 16992 -- spell_quest.cpp:273
local SPELL_FEL_SIPHON_DUMMY = 44936 -- spell_quest.cpp:409 (class spell_q11515_fel_siphon_dummy)
local NPC_FELBLOOD_INITIATE = 24918 -- spell_quest.cpp:405
local NPC_EMACIATED_FELBLOOD = 24955 -- spell_quest.cpp:406
local SPELL_APPLY_SALVE = 19512 -- spell_quest.cpp:215 (class spell_q6124_6129_apply_salve)
local NPC_SICKLY_GAZELLE = 12296 -- spell_quest.cpp:207
local NPC_CURED_GAZELLE = 12297 -- spell_quest.cpp:208
local NPC_SICKLY_DEER = 12298 -- spell_quest.cpp:209
local NPC_CURED_DEER = 12299 -- spell_quest.cpp:210
local TEAM_ALLIANCE = 0 -- SharedDefines.h TeamId
local TEAM_HORDE = 1 -- SharedDefines.h TeamId
local SALVE_DESPAWN_MS = 30000 -- spell_quest.cpp:213 (30s)
local SPELL_SCOURGING_CRYSTAL_CONTROLLER = 50133 -- spell_quest.cpp:332 (class spell_q11396_11399_scourging_crystal_controller)
local SPELL_SCOURGING_CRYSTAL_CHANNEL = 43878 -- spell_quest.cpp:292 (SPELL_SCOURGING_CRYSTAL_CONTROLLER enum)
local SPELL_SCOURGING_CRYSTAL_CONTROLLER_DUMMY = 43882 -- spell_quest.cpp:368 (class spell_q11396_11399_scourging_crystal_controller_dummy)
local SPELL_ARCANE_PRISONER_RESCUE = 45449 -- spell_quest.cpp:428 (class spell_q11587_arcane_prisoner_rescue)
local SPELL_SUMMON_ARCANE_PRISONER_MALE = 45446 -- spell_quest.cpp:424
local SPELL_SUMMON_ARCANE_PRISONER_FEMALE = 45448 -- spell_quest.cpp:425
local SPELL_ULTRASONIC_SCREWDRIVER = 46023 -- spell_quest.cpp:480 (class spell_q11730_ultrasonic_screwdriver)
local SPELL_ROBOT_KILL_CREDIT = 46027 -- spell_quest.cpp:472
local NPC_SCAVENGEBOT_004A8 = 25752 -- spell_quest.cpp:473
local NPC_SENTRYBOT_57K = 25753 -- spell_quest.cpp:474
local NPC_DEFENDOTANK_66D = 25758 -- spell_quest.cpp:475
local NPC_SCAVENGEBOT_005B6 = 25792 -- spell_quest.cpp:476
local NPC_55D_COLLECTATRON = 25793 -- spell_quest.cpp:477
local ULTRASONIC_ROBOT_SUMMONS = {[NPC_SCAVENGEBOT_004A8] = 46063, [NPC_SENTRYBOT_57K] = 46068, [NPC_DEFENDOTANK_66D] = 46058, [NPC_SCAVENGEBOT_005B6] = 46066, [NPC_55D_COLLECTATRON] = 46034} -- spell_quest.cpp:467-471
local SPELL_SEEDS_OF_NATURES_WRATH = 49587 -- spell_quest.cpp:556 (class spell_q12459_seeds_of_natures_wrath)
local NPC_REANIMATED_FROSTWYRM = 26841 -- spell_quest.cpp:546
local NPC_WEAK_REANIMATED_FROSTWYRM = 27821 -- spell_quest.cpp:547
local NPC_TURGID = 27808 -- spell_quest.cpp:549
local NPC_WEAK_TURGID = 27809 -- spell_quest.cpp:550
local NPC_DEATHGAZE = 27122 -- spell_quest.cpp:552
local NPC_WEAK_DEATHGAZE = 27807 -- spell_quest.cpp:553
local SEEDS_WEAK_ENTRIES = {[NPC_REANIMATED_FROSTWYRM] = NPC_WEAK_REANIMATED_FROSTWYRM, [NPC_TURGID] = NPC_WEAK_TURGID, [NPC_DEATHGAZE] = NPC_WEAK_DEATHGAZE} -- spell_quest.cpp:572-574
local SPELL_GOING_BEARBACK = 54798 -- spell_quest.cpp:696 (class spell_q12851_going_bearback)
local NPC_FROSTGIANT = 29351 -- spell_quest.cpp:688
local NPC_FROSTWORG = 29358 -- spell_quest.cpp:689
local SPELL_FROSTGIANT_CREDIT = 58184 -- spell_quest.cpp:690
local SPELL_FROSTWORG_CREDIT = 58183 -- spell_quest.cpp:691
local SPELL_IMMOLATION = 54690 -- spell_quest.cpp:692
local SPELL_ABLAZE = 54683 -- spell_quest.cpp:693

local function questUpdateEntryHit(oldEntry, newEntry, effIndex)
    return function(event, spell, hitTarget, effectIndex)
        if effectIndex ~= effIndex then
            return
        end
        if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
            return
        end
        if hitTarget:GetEntry() == oldEntry then
            hitTarget:UpdateEntry(newEntry)
            local caster = spell:GetCaster()
            if caster ~= nil then
                hitTarget:EngageWithTarget(caster)
            end
        end
    end
end

RegisterSpellEvent(SPELL_SACRED_CLEANSING, 5, questUpdateEntryHit(NPC_MORBENT, NPC_WEAKENED_MORBENT, 1))
RegisterSpellEvent(SPELL_ADMINISTER_ANTIDOTE, 5, questUpdateEntryHit(NPC_HELBOAR, NPC_DREADTUSK, 0))
RegisterSpellEvent(SPELL_FEL_SIPHON_DUMMY, 5, questUpdateEntryHit(NPC_FELBLOOD_INITIATE, NPC_EMACIATED_FELBLOOD, 0))

local function applySalveHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if spell:GetCastItem() == nil then
        return
    end
    local team = caster:GetTeam()
    local newEntry = 0
    if team == TEAM_HORDE and hitTarget:GetEntry() == NPC_SICKLY_GAZELLE then
        newEntry = NPC_CURED_GAZELLE
    elseif team == TEAM_ALLIANCE and hitTarget:GetEntry() == NPC_SICKLY_DEER then
        newEntry = NPC_CURED_DEER
    end
    if newEntry ~= 0 then
        hitTarget:UpdateEntry(newEntry)
        hitTarget:DespawnOrUnsummon(SALVE_DESPAWN_MS)
        caster:KilledMonsterCredit(newEntry)
    end
end

RegisterSpellEvent(SPELL_APPLY_SALVE, 5, applySalveHit)

local function scourgingCrystalControllerHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    if hitTarget:HasAura(SPELL_FORCE_SHIELD_ARCANE_PURPLE_X3) and not hitTarget:HasAura(SPELL_SCOURGING_CRYSTAL_CHANNEL) then
        local caster = spell:GetCaster()
        if caster ~= nil then
            caster:CastSpell(hitTarget, SPELL_SCOURGING_CRYSTAL_CHANNEL, false)
        end
    end
end

RegisterSpellEvent(SPELL_SCOURGING_CRYSTAL_CONTROLLER, 5, scourgingCrystalControllerHit)

local function scourgingCrystalControllerDummyHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    hitTarget:RemoveAura(SPELL_FORCE_SHIELD_ARCANE_PURPLE_X3)
end

RegisterSpellEvent(SPELL_SCOURGING_CRYSTAL_CONTROLLER_DUMMY, 5, scourgingCrystalControllerDummyHit)

local function arcanePrisonerRescueHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if math.random(0, 1) == 0 then
        caster:CastSpell(caster, SPELL_SUMMON_ARCANE_PRISONER_MALE, true)
    else
        caster:CastSpell(caster, SPELL_SUMMON_ARCANE_PRISONER_FEMALE, true)
    end
end

RegisterSpellEvent(SPELL_ARCANE_PRISONER_RESCUE, 5, arcanePrisonerRescueHit)

local function ultrasonicScrewdriverHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if spell:GetCastItem() == nil then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local spellId = ULTRASONIC_ROBOT_SUMMONS[hitTarget:GetEntry()]
    if spellId == nil then
        return
    end
    caster:CastSpell(caster, spellId, false)
    caster:CastSpell(caster, SPELL_ROBOT_KILL_CREDIT, true)
    hitTarget:DespawnOrUnsummon()
end

RegisterSpellEvent(SPELL_ULTRASONIC_SCREWDRIVER, 5, ultrasonicScrewdriverHit)

local function seedsOfNaturesWrathHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local newEntry = SEEDS_WEAK_ENTRIES[hitTarget:GetEntry()]
    if newEntry ~= nil then
        hitTarget:UpdateEntry(newEntry)
    end
end

RegisterSpellEvent(SPELL_SEEDS_OF_NATURES_WRATH, 5, seedsOfNaturesWrathHit)

local function goingBearbackApply(event, aura, target)
    if target:HasAura(SPELL_ABLAZE) then
        return
    end
    local caster = aura:GetCaster()
    if caster == nil then
        return
    end
    local player = nil
    if caster:GetObjectType() == "Player" then
        player = caster
    else
        local guid = caster:GetControllerGUIDS()
        if guid ~= 0 then
            player = GetPlayerByGUID(guid)
        end
    end
    if player == nil then
        return
    end
    local entry = target:GetEntry()
    local credit = nil
    if entry == NPC_FROSTWORG then
        credit = SPELL_FROSTWORG_CREDIT
    elseif entry == NPC_FROSTGIANT then
        credit = SPELL_FROSTGIANT_CREDIT
    end
    if credit == nil then
        return
    end
    target:CastSpell(player, credit, true)
    target:CastSpell(target, SPELL_IMMOLATION, true)
    target:CastSpell(target, SPELL_ABLAZE, true)
end

RegisterAuraEvent(SPELL_GOING_BEARBACK, 2, goingBearbackApply)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12937_relief_for_the_fallen (spell_quest.cpp:754-794):
--   EFFECT_0 DUMMY ev5, binding 59557 (AC; C++ comment :747 says 55804).
--   Caster-is-player Load gate
--   (explicit check); hit creature -> caster self-casts 55809
--   triggered, KilledMonsterCredit(30035), target despawns at once.
--   spell_q12659_ahunaes_knife (spell_quest.cpp:888-924): EFFECT_0
--   DUMMY ev5, binding 52090. Caster-is-player Load gate (explicit
--   check); hit creature despawns at once, caster takes
--   KilledMonsterCredit(28622). Same ev5 fire site as the strip above
--   (a910c39d, spells.go:14668-14737).
--   NEXT (tick 2026-11-12): q10041/q9874/q12805/q14112 are PORTED
--   (hunt-resolved bindings, HUNT block at end of file); TDB 335.26091
--   spell_script_names then resolved the rest — gossip trigger 49213,
--   jump_jets 4336, pound_drum 66512 (ev1 only), cannons_target
--   57385/57412, area_restrict 76245, assign_credit 59590/60039/60041,
--   all PORTED tick 2026-11-12, including zuldrak rat 50894 (pre-hit
--   aura read +1 gate, HUNT block at end of file). Remaining:
--   q12279 cast_net (no TDB row at all — binding unidentifiable,
--   stays out).

local SPELL_HEALING_FINISHED = 59557 -- ac_spell_script_names.sql:1807 (C++ comment spell_quest.cpp:747 says 55804; AC binding wins per the 52308/54798/52090 precedent)
local SPELL_TRIGGER_AID_OF_THE_EARTHEN = 55809 -- spell_quest.cpp:750
local NPC_FALLEN_EARTHEN_DEFENDER = 30035 -- spell_quest.cpp:751
local SPELL_AHUNAES_KNIFE = 52090 -- spell_quest.cpp:882 (class spell_q12659_ahunaes_knife)
local NPC_SCALPS_KC_BUNNY = 28622 -- spell_quest.cpp:885

local function reliefForTheFallenHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    caster:CastSpell(caster, SPELL_TRIGGER_AID_OF_THE_EARTHEN, true)
    caster:KilledMonsterCredit(NPC_FALLEN_EARTHEN_DEFENDER)
    hitTarget:DespawnOrUnsummon()
end

RegisterSpellEvent(SPELL_HEALING_FINISHED, 5, reliefForTheFallenHit)

local function ahunaesKnifeHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    hitTarget:DespawnOrUnsummon()
    caster:KilledMonsterCredit(NPC_SCALPS_KC_BUNNY)
end

RegisterSpellEvent(SPELL_AHUNAES_KNIFE, 5, ahunaesKnifeHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q11010_q11102_q11023_aggro_check (spell_quest.cpp:1565-1592):
--   EFFECT_0 DUMMY ev5, binding 40112 (comment :1564; SPELL_AGGRO_CHECK
--   const already in-file). The hit player with a FLY (201) or
--   MOD_INCREASE_MOUNTED_FLIGHT_SPEED (207) aura self-casts Flak
--   Cannon Trigger 40110. DELTA: C++ casts with
--   TRIGGERED_IGNORE_CASTER_MOUNTED_OR_ON_VEHICLE; Lua takes only a
--   triggered bool (player:CastSpell ignores it, see header note;
--   creature:CastSpell routes triggered through
--   castCreatureSpellTriggered, lua_creature_events.go:936-960) — the
--   ignore-mounted leg has no twin. The 40113/40119 aura arms and
--   40056 were already ported; only this SpellScript arm was missing.
--   COLLISION (same tick, sibling landed mid-strip — see the block
--   below): this tick first ported 50287 + 49370, then found the
--   sibling's versions already in the file and removed its own
--   duplicates. 50287 stays ported via the sibling's block
--   (GetControllerGUID, lua_creature_events.go:519, is the exact
--   GetCharmerOrOwnerGUID twin). 49370 stays out per the sibling's
--   GetOriginalCaster finding (no bridge; lua_spell.go has no
--   OriginalCaster method, server.go:763 is Go-internal only) —
--   this tick's GetCaster() substitution was withdrawn; parent to
--   adjudicate whether the direct-cast identity holds.
--
-- STAY OUT (same tick, rows 698-704):
--   spell_q14076_14092_pound_drum (spell_quest.cpp:1173-1210): no
--   binding spell ID (no comment; the enum holds only 66510/66492);
--   OnCast ev1 50/50 summon leg + GO SetLootState leg both
--   unbindable. spell_q12279_cast_net (:1210-1235): single GO
--   SetLootState leg, no binding ID (no comment, no enum).
--   spell_q12987_read_pronouncement (:1237-1280): PORTED tick
--   2026-11-12 (binding 56278, HUNT block at end of file) with the
--   SendChat(CHAT_MSG_ADDON) legs DROPPED (no bridge — see the
--   HUNT block delta); the kill-credit leg ports.
--   Rows 701-704 (q12987/q12277/q12066/q12735) are PORTED tick
--   2026-11-12 (bindings 56278/48742/50546/52941, HUNT block at
--   end of file); see the sibling's block below for the same
--   verdicts, now updated to ported pointers.
--   spell_q9452_cast_net GO leg (:1157), re-verified this tick:
--   STAY OUT — ev5 never fires for GO targets on the player path
--   (spells.go:14727, the 0xF110 continue) and GO Use is unbridged
--   (zero "Use" methods in lua_objects.go); SetLootState
--   (lua_objects.go:4324) + SetRespawnTime (:4353) are bridged but
--   unreachable. Rows 691/694/695/696 are PORTED tick 2026-11-12
--   (bindings 48917/32146/54190/66741, HUNT block at end of file).

local SPELL_FLAK_CANNON_TRIGGER = 40110 -- spell_quest.cpp:1528 (Quest11010_11102_11023Data)

local function aggroCheckHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Player" then
        return
    end
    if hitTarget:HasAuraType(SPELL_AURA_FLY) or hitTarget:HasAuraType(SPELL_AURA_MOD_INCREASE_MOUNTED_FLIGHT_SPEED) then
        hitTarget:CastSpell(hitTarget, SPELL_FLAK_CANNON_TRIGGER, true)
    end
end

RegisterSpellEvent(SPELL_AGGRO_CHECK, 5, aggroCheckHit)


-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12372_azure_on_death_force_whisper (spell_quest.cpp:1496-1522):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 50287 (in-file comment :1491).
--   The hit creature, if a Wyrmrest Defender 27629, whispers Talk(1)
--   to its charmer-or-owner. GetControllerGUID is the exact
--   GetCharmerOrOwnerGUID twin (0 when none, lua_creature_events.go
--   :519) — NOT GetControllerGUIDS, which falls back to the own GUID
--   and would whisper to self. The controller resolves via
--   GetPlayerByGUID / GetCreatureByGUID (the bested-trigger pattern);
--   an absent or unresolvable controller calls Talk(1) with no
--   target, and broadcastCreatureTalk drops whisper rows for a null
--   target exactly like C++ (creature_text.go).
--
-- STAY OUT (same tick, census rows 701-706, verified name-by-name;
--   all six classes have ZERO hits in engine/ + lua_scripts/ outside
--   this note, so the census go_hit/lua_hit=true flags are phantoms):
--   spell_q12987_read_pronouncement (spell_quest.cpp:1244-1277):
--   PORTED tick 2026-11-12 (binding 56278, HUNT block at end of
--   file); the SendChat legs are dropped, no bridge (see there).
--   spell_q12277_wintergarde_mine_explosion (:1288-1334): PORTED
--   tick 2026-11-12 (binding 48742, HUNT block at end of file).
--   spell_q12066_bunny_kill_credit (:1341-1366): PORTED tick
--   2026-11-12 (binding 50546, HUNT block at end of file).
--   spell_q12735_song_of_cleansing (:1379-1417): PORTED tick
--   2026-11-12 (binding 52941, HUNT block at end of file).
--   spell_q12372_cast_from_gossip_trigger (:1424-1449): EFFECT_0
--   SCRIPT_EFFECT ev5; caster self-casts 49207 triggered — no
--   binding spell ID in-tree (enum holds only 49207), and the
--   binding-ID hunt agent (984fe72c, run af65ab02) found none.
--   spell_q12372_destabilize_azure_dragonshrine_dummy (:1460-1490):
--   EFFECT_0 DUMMY ev5; binding 49370 IS grounded in-file
--   (comment :1451) and GetVehicleKit / GetPassenger /
--   KilledMonsterCredit are all bridged — but the arm reads
--   GetOriginalCaster, which has NO Lua bridge (lua_spell.go has
--   no OriginalCaster method; Go-internal only, server.go:763).
--   Substituting spell:GetCaster() would diverge in the triggered
--   chain the C++ code explicitly handles, so this stays out until
--   a GetOriginalCaster bridge lands.

local SPELL_AZURE_ON_DEATH_FORCE_WHISPER = 50287 -- spell_quest.cpp:1491 (class spell_q12372_azure_on_death_force_whisper)
local NPC_WYRMREST_DEFENDER = 27629 -- spell_quest.cpp:1494
local TALK_AZURE_ON_DEATH_WHISPER = 1 -- spell_quest.cpp:1457 (WHISPER_ON_HIT_BY_FORCE_WHISPER)

local function azureOnDeathForceWhisperHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    if hitTarget:GetEntry() ~= NPC_WYRMREST_DEFENDER then
        return
    end
    local guid = hitTarget:GetControllerGUID()
    if guid ~= 0 then
        local controller = GetPlayerByGUID(guid)
        if controller == nil then
            controller = hitTarget:GetCreatureByGUID(guid)
        end
        if controller ~= nil then
            hitTarget:Talk(TALK_AZURE_ON_DEATH_WHISPER, controller)
            return
        end
    end
    hitTarget:Talk(TALK_AZURE_ON_DEATH_WHISPER)
end

RegisterSpellEvent(SPELL_AZURE_ON_DEATH_FORCE_WHISPER, 5, azureOnDeathForceWhisperHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12372_destabilize_azure_dragonshrine_dummy (spell_quest.cpp:1460-1490):
--   EFFECT_0 DUMMY ev5, binding 49370 (in-file comment :1451).
--   ADJUDICATION (parent tick, overruling the 01:54/01:56 stay-out):
--   the arm reads GetOriginalCaster, which has no Lua bridge, but
--   spell:GetCaster() is EXACT here, not approximate: 49370 is a
--   vehicle-cast spell (SpellInfo.cpp:1756: "if vehicle cast this to
--   master" — the Wyrmrest Defender casts it on its passenger), a
--   direct cast with no trigger chain anywhere in the C++ tree (zero
--   49370 sites outside the comment), so original caster IS caster;
--   and Go carries no original-caster concept at all (spells.go
--   :47760 comment), so no bridge could distinguish them. The kit
--   resolves the same from either side: caster = defender -> its
--   kit, passenger 0 is the riding player -> KilledMonsterCredit
--   (27698, Quest12372Data :1455). The hit creature is a presence
--   gate only (C++ ignores it past the null check).
--   spell_q13280_13283_plant_battle_standard (spell_quest.cpp:1029-1055):
--   EFFECT_0 DUMMY ev5, bindings 59643 (horde) + 4338 (alliance),
--   both comment-grounded (:1014-1019); the C++ GetSpellInfo()->Id
--   check reads spell:GetEntry(). The caster roars
--   (EMOTE_ONESHOT_ROAR 15, SharedDefines.h:1950, via PerformEmote,
--   the HandleEmoteCommand twin); a vehicle caster credits its
--   seat-0 player rider 31766 (enum :1022); the hit unit's auras are
--   stripped and it self-casts the faction state spell (59642 horde
--   / 4339 alliance, enum :1024-1025), triggered. NOTE: the credit
--   leg needs the caster to BE the vehicle (the C++ IsVehicle gate);
--   vehicle action-bar casts ride castCreatureSpell in Go, so the
--   creature path reports the vehicle as caster — a player-path cast
--   would skip the credit leg only.
--   STAY OUT (same tick): spell_q13280_13283_jump_jets (:1057-1081):
--   OnCast ev1, no binding spell ID in-tree (enum holds only 4340);
--   the binding-ID hunt agent (984fe72c, run af65ab02) found none.

local SPELL_DESTABILIZE_AZURE_DRAGONSHRINE = 49370 -- spell_quest.cpp:1451 (class spell_q12372_destabilize_azure_dragonshrine_dummy)
local NPC_WYRMREST_TEMPLE_CREDIT = 27698 -- spell_quest.cpp:1455 (Quest12372Data)
local SPELL_PLANT_HORDE_BATTLE_STANDARD = 59643 -- spell_quest.cpp:1017 (class spell_q13280_13283_plant_battle_standard)
local SPELL_PLANT_ALLIANCE_BATTLE_STANDARD = 4338 -- spell_quest.cpp:1018
local SPELL_HORDE_BATTLE_STANDARD_STATE = 59642 -- spell_quest.cpp:1024
local SPELL_ALLIANCE_BATTLE_STANDARD_STATE = 4339 -- spell_quest.cpp:1025
local NPC_KING_OF_THE_MOUNTAINT_KC = 31766 -- spell_quest.cpp:1022
local EMOTE_ONESHOT_ROAR = 15 -- SharedDefines.h:1950

local function destabilizeAzureDragonshrineHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local kit = caster:GetVehicleKit()
    if kit == nil then
        return
    end
    local passenger = kit:GetPassenger(0)
    if passenger == nil or passenger:GetObjectType() ~= "Player" then
        return
    end
    passenger:KilledMonsterCredit(NPC_WYRMREST_TEMPLE_CREDIT)
end

RegisterSpellEvent(SPELL_DESTABILIZE_AZURE_DRAGONSHRINE, 5, destabilizeAzureDragonshrineHit)

local function plantBattleStandardHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    caster:PerformEmote(EMOTE_ONESHOT_ROAR)
    if caster:IsVehicle() then
        local kit = caster:GetVehicleKit()
        if kit ~= nil then
            local player = kit:GetPassenger(0)
            if player ~= nil and player:GetObjectType() == "Player" then
                player:KilledMonsterCredit(NPC_KING_OF_THE_MOUNTAINT_KC)
            end
        end
    end
    if hitTarget == nil then
        return
    end
    local triggeredSpellID = SPELL_ALLIANCE_BATTLE_STANDARD_STATE
    if spell:GetEntry() == SPELL_PLANT_HORDE_BATTLE_STANDARD then
        triggeredSpellID = SPELL_HORDE_BATTLE_STANDARD_STATE
    end
    hitTarget:RemoveAllAuras()
    hitTarget:CastSpell(hitTarget, triggeredSpellID, true)
end

RegisterSpellEvent(SPELL_PLANT_HORDE_BATTLE_STANDARD, 5, plantBattleStandardHit)
RegisterSpellEvent(SPELL_PLANT_ALLIANCE_BATTLE_STANDARD, 5, plantBattleStandardHit)

-- PORTED (tick 2026-11-12, binding-ID hunt agent 984fe72c, run af65ab02):
--   10 spell_quest.cpp classes whose binding IDs the hunt resolved via
--   the AzerothCore spell_script_names.sql mirror, each cross-checked
--   against its Wowhead effect layout (full report /tmp/hunt_report.txt).
--   spell_q10041_q10040_who_are_they (spell_quest.cpp:803-841): EFFECT_0
--   SCRIPT_EFFECT ev5, binding 48917. The hit player self-casts the
--   gendered disguise (38080 male / 38081 female, GetNativeGender,
--   lua_player.go:360; GENDER_MALE 0, SharedDefines.h:76) + generic
--   32756, triggered.
--   spell_q9874_liquid_fire (spell_quest.cpp:930-971): EFFECT_0 DUMMY
--   ev5, binding 32146. Caster-is-player Load gate (explicit check);
--   hit creature without Flames 39199 gives the caster Villager kill
--   credit 18240, self-casts 39199 triggered, despawns after 60s.
--   spell_q12805_lifeblood_dummy (spell_quest.cpp:975-1013): EFFECT_0
--   SCRIPT_EFFECT ev5, binding 54190. Caster-is-player Load gate;
--   kill credit 29303, hit creature self-casts its EFFECT_0 DBC
--   value (54189 per the hunt's Wowhead check; spell:GetEffectValue(0),
--   lua_spell.go:195), despawns after 2s.
--   spell_q14112_14145_chum_the_water (spell_quest.cpp:1083-1116):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 66741. Caster self-casts
--   RAND(66737, 66738, 66739, 66740), NON-triggered in C++ — but the
--   port passes false on a player path that always lands TRIGGERED
--   (D1, see header note): flag fidelity is wrong, exact on the
--   creature path only. Impact nil in practice (instant, costless
--   quest summons; no cast-time/power/reagent legs to skip); the
--   fix is bridge-side (no non-triggered player-cast path exists).
--   spell_q12987_read_pronouncement (spell_quest.cpp:1244-1280):
--   AuraScript AfterEffectApply, EFFECT_0 SPELL_AURA_NONE, binding
--   56278. The player target's nearest Ice Spike Bunny 30215 within
--   25yd gates KilledMonsterCredit(30210).
--   DELTA: both sCreatureTextMgr SendChat(CHAT_MSG_ADDON) legs are
--   DROPPED — no SendChat bridge exists anywhere in engine/world
--   (creature_text.go's broadcastCreatureTalk serves Talk only);
--   creature:Talk is AI::Talk, a different channel, and is NOT
--   substituted. Go event 2 is OnApply vs C++ AfterEffectApply;
--   the arm reads no aura state, so the timing is immaterial
--   (the goingBearback precedent).
--   spell_q12277_wintergarde_mine_explosion (spell_quest.cpp:1288-1334):
--   EFFECT_0 DUMMY ev5, binding 48742. Caster must be TYPEID_UNIT
--   (GetTypeId() == 3, the generic fallback, object.go:168) with an
--   owner (creature:GetOwner, lua_creature_events.go:627); hit
--   creature 27436/27437 -> caster casts 48744/48745 on the owner,
--   triggered. DELTA: GetOwner resolves player owners only
--   (findSessionByGUID); the bomb's owner is the planting player.
--   spell_q12066_bunny_kill_credit (spell_quest.cpp:1341-1366):
--   EFFECT_0 DUMMY ev5, binding 50546. Hit creature casts the
--   47390 beam on the caster, NON-triggered.
--   spell_q12735_song_of_cleansing (spell_quest.cpp:1379-1417):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 52941. Caster area
--   4385/4290/4388 -> self-cast 52954/52958/52959, non-triggered
--   (GetAreaId on player + creature surfaces, lua_player.go:180 /
--   lua_creature_events.go:3653).
--   spell_q12730_quenching_mist (spell_quest.cpp:1767-1806):
--   AuraScript OnEffectPeriodic, EFFECT_0 SPELL_AURA_PERIODIC_HEAL,
--   binding 53350. The target's Flickering Flames 53504 is removed
--   each tick (RegisterAuraEvent 1).
--   spell_q13291_q13292_q13239_q13261_frostbrood_skytalon_grab_decoy
--   (spell_quest.cpp:1808-1843): EFFECT_0 DUMMY ev5, binding 59318.
--   Hit creature casts Ride 59319 on the caster, triggered (the
--   C++ TODO calls the triggered flag a hack; ported as written).
--   DELTAS: C++ PreventHitDefaultEffect has no ev5 twin
--   (notification-only, as on ev4); the q10041/q12805 script-effect
--   defaults have no Go leg to suppress. C++ Load() gates are
--   explicit GetTypeId() checks (ev5 fires on both paths).
--   KNOWN LIMIT: player:CastSpell ignores the triggered flag (see
--   header note above), same as all prior player ports.
--   One table local holds all new consts: the file sits at 159
--   top-level locals and the 200-local main-chunk limit leaves no
--   room for 31 individual consts + 10 handlers (the LK-table
--   precedent).
--
-- STAY OUT (same tick):
--   spell_q13291_q13292_q13239_q13261_armored_decoy_summon_skytalon
--   (spell_quest.cpp:1844-1876): binding 59303 IS resolved (hunt:
--   AC table L3571 + in-file comment "59303 - Summon Frost Wyrm"),
--   but the arm is OnDestinationTargetSelect (EFFECT_0
--   TARGET_DEST_CASTER_BACK, +20 Z RelocateOffset) and there is NO
--   bridge for it anywhere in engine/ (zero hits). The leg is
--   ALREADY ported in Go: resolveImplicitSpellDestinationWithSnapshots
--   carries the 59303 +20 Z offset (CHECKPOINT rows 231-235,
--   a5affd0d), dormant until Spell.dbc ships the rows — nothing
--   left for Lua to do.

local HUNT = {
    -- spell_q10041_q10040_who_are_they (spell_quest.cpp:803)
    SPELL_WHO_ARE_THEY = 48917,
    SPELL_MALE_DISGUISE = 38080,
    SPELL_FEMALE_DISGUISE = 38081,
    SPELL_GENERIC_DISGUISE = 32756,
    GENDER_MALE = 0,
    -- spell_q9874_liquid_fire (spell_quest.cpp:930)
    SPELL_LIQUID_FIRE = 32146,
    SPELL_FLAMES = 39199,
    NPC_VILLAGER_KILL_CREDIT = 18240,
    LIQUID_FIRE_DESPAWN_MS = 60000,
    -- spell_q12805_lifeblood_dummy (spell_quest.cpp:975)
    SPELL_LIFEBLOOD_DUMMY = 54190,
    NPC_SHARD_KILL_CREDIT = 29303,
    LIFEBLOOD_DESPAWN_MS = 2000,
    -- spell_q14112_14145_chum_the_water (spell_quest.cpp:1083)
    SPELL_CHUM_THE_WATER = 66741,
    CHUM_THE_WATER_SUMMONS = {66737, 66738, 66739, 66740},
    -- spell_q12987_read_pronouncement (spell_quest.cpp:1244)
    SPELL_READ_PRONOUNCEMENT = 56278,
    NPC_HODIRS_HELM_KC = 30210,
    NPC_ICE_SPIKE_BUNNY = 30215,
    -- spell_q12277_wintergarde_mine_explosion (spell_quest.cpp:1288)
    SPELL_WINTERGARDE_MINE_EXPLOSION = 48742,
    NPC_UPPER_MINE_SHAFT = 27436,
    NPC_LOWER_MINE_SHAFT = 27437,
    SPELL_UPPER_MINE_SHAFT_CREDIT = 48744,
    SPELL_LOWER_MINE_SHAFT_CREDIT = 48745,
    TYPEID_UNIT = 3,
    -- spell_q12066_bunny_kill_credit (spell_quest.cpp:1341)
    SPELL_BUNNY_KILL_CREDIT = 50546,
    SPELL_BUNNY_CREDIT_BEAM = 47390,
    -- spell_q12735_song_of_cleansing (spell_quest.cpp:1379)
    SPELL_SONG_OF_CLEANSING = 52941,
    SONG_OF_CLEANSING_SUMMONS = {[4385] = 52954, [4290] = 52958, [4388] = 52959},
    -- spell_q12730_quenching_mist (spell_quest.cpp:1767)
    SPELL_QUENCHING_MIST = 53350,
    SPELL_FLICKERING_FLAMES = 53504,
    -- spell_q13291_q13292_q13239_q13261_frostbrood_skytalon_grab_decoy (spell_quest.cpp:1808)
    SPELL_GRAB_FAKE_SOLDIER = 59318,
    SPELL_RIDE = 59319,
    -- spell_q13011_bear_flank_master (spell_quest.cpp:1907)
    SPELL_BEAR_FLANK_MASTER = 56565,
    SPELL_CREATE_BEAR_FLANK = 56566,
    SPELL_BEAR_FLANK_FAIL = 56569,
    -- spell_q13264_q13276_q13288_q13289_burst_at_the_seams_59576 (spell_quest.cpp:2025)
    SPELL_BURST_AT_THE_SEAMS_59576 = 59576,
    SPELL_BLOATED_ABOMINATION_FEIGN_DEATH = 52593,
    SPELL_BURST_AT_THE_SEAMS_59579 = 59579,
    SPELL_BURST_AT_THE_SEAMS_BONE = 52516,
    SPELL_EXPLODE_ABOMINATION_MEAT = 52520,
    SPELL_EXPLODE_ABOMINATION_BLOODY_MEAT = 52523,
    -- spell_q13264_q13276_q13288_q13289_burst_at_the_seams_59579 (spell_quest.cpp:2064)
    SPELL_TROLL_EXPLOSION = 52565,
    SPELL_EXPLODE_TROLL_MEAT = 52578,
    SPELL_EXPLODE_TROLL_BLOODY_MEAT = 52580,
    SPELL_BURST_AT_THE_SEAMS_59580 = 59580,
    NPC_ICY_GHOUL = 31142,
    NPC_VICIOUS_GEIST = 31147,
    NPC_RISEN_ALLIANCE_SOLDIERS = 31205,
    SPELL_ASSIGN_GHOUL_KILL_CREDIT_TO_MASTER = 59590,
    SPELL_ASSIGN_GEIST_KILL_CREDIT_TO_MASTER = 60041,
    SPELL_ASSIGN_SKELETON_KILL_CREDIT_TO_MASTER = 60039,
    -- spell_q12690_burst_at_the_seams_52510 (spell_quest.cpp:2176)
    SPELL_BURST_AT_THE_SEAMS_52510 = 52510,
    SPELL_BURST_AT_THE_SEAMS_52508 = 52508,
    SPELL_DRAKKARI_SKULLCRUSHER_CREDIT = 52590,
    SPELL_SUMMON_DRAKKARI_CHIEFTAIN = 52616,
    QUEST_FUEL_FOR_THE_FIRE = 12690,
    NPC_DRAKKARI_CHIEFTAINK = 29099,
    QUEST_STATUS_INCOMPLETE = 3,
    BURST_52510_DESPAWN_MS = 2000,
    -- spell_q12641_recall_eye_of_acherus (spell_quest.cpp:2381)
    SPELL_RECALL_EYE_OF_ACHERUS = 52694,
    SPELL_THE_EYE_OF_ACHERUS = 51852,
    -- spell_q12919_gymers_grab (spell_quest.cpp:2474)
    SPELL_GYMERS_GRAB = 55516,
    SPELL_RIDE_GYMER = 43671,
    SPELL_GRABBED = 55424,
    -- spell_q12919_gymers_throw (spell_quest.cpp:2515)
    SPELL_GYMERS_THROW = 55421,
    SPELL_VARGUL_EXPLOSION = 55569,
    -- spell_q11896_weakness_to_lightning_46444 (spell_quest.cpp:2892)
    SPELL_WEAKNESS_TO_LIGHTNING = 46444,
    -- spell_q12372_cast_from_gossip_trigger (spell_quest.cpp:1424)
    SPELL_CAST_FROM_GOSSIP_TRIGGER = 49213,
    SPELL_SUMMON_WYRMREST_DEFENDER = 49207,
    -- spell_q13280_13283_jump_jets (spell_quest.cpp:1057)
    SPELL_JUMP_JETS = 4336,
    SPELL_JUMP_ROCKET_BLAST = 4340,
    -- spell_q14076_14092_pound_drum (spell_quest.cpp:1173)
    SPELL_POUND_DRUM = 66512,
    SPELL_SUMMON_DEEP_JORMUNGAR = 66510,
    SPELL_STORMFORGED_MOLE_MACHINE = 66492,
    -- spell_q13086_cannons_target (spell_quest.cpp:1957)
    SPELL_CANNONS_TARGET = {57385, 57412},
    -- spell_q13264_q13276_q13288_q13289_area_restrict_abom (spell_quest.cpp:2136)
    SPELL_AREA_RESTRICT_ABOM = 76245,
    AREA_THE_BROKEN_FRONT = 4507,
    AREA_MORD_RETHAR_THE_DEATH_GATE = 4508,
    -- spell_q13400_illidan_kill_master (spell_quest.cpp:2552)
    SPELL_ILLIDAN_KILL_MASTER = 61752,
    SPELL_ILLIDAN_KILL_CREDIT = 61748,
    -- spell_q12414_hand_over_reins (spell_quest.cpp:2666)
    SPELL_HAND_OVER_REINS = 49285,
    -- spell_q11306_mixing_blood (spell_quest.cpp:2766)
    SPELL_MIXING_BLOOD = 43972,
    SPELL_SPURTS_AND_SMOKE = 38594,
    -- spell_q11306_mixing_vrykul_blood (spell_quest.cpp:2794)
    SPELL_MIXING_VRYKUL_BLOOD = 43375,
    SPELL_FAILED_MIX_1 = 43376,
    SPELL_FAILED_MIX_2 = 43378,
    SPELL_FAILED_MIX_3 = 43970,
    SPELL_SUCCESSFUL_MIX = 43377,
    -- spell_q12527_zuldrak_rat (spell_quest.cpp:1697)
    SPELL_ZULDRAK_RAT = 50894,
    SPELL_SUMMON_GORGED_LURKING_BASILISK = 50928,
    ZULDRAK_RAT_STACKS = 5,
}

local function whoAreTheyHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Player" then
        return
    end
    if hitTarget:GetNativeGender() == HUNT.GENDER_MALE then
        hitTarget:CastSpell(hitTarget, HUNT.SPELL_MALE_DISGUISE, true)
    else
        hitTarget:CastSpell(hitTarget, HUNT.SPELL_FEMALE_DISGUISE, true)
    end
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_GENERIC_DISGUISE, true)
end

RegisterSpellEvent(HUNT.SPELL_WHO_ARE_THEY, 5, whoAreTheyHit)

local function liquidFireHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    if not hitTarget:HasAura(HUNT.SPELL_FLAMES) then
        caster:KilledMonsterCredit(HUNT.NPC_VILLAGER_KILL_CREDIT)
        hitTarget:CastSpell(hitTarget, HUNT.SPELL_FLAMES, true)
        hitTarget:DespawnOrUnsummon(HUNT.LIQUID_FIRE_DESPAWN_MS)
    end
end

RegisterSpellEvent(HUNT.SPELL_LIQUID_FIRE, 5, liquidFireHit)

local function lifebloodDummyHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    caster:KilledMonsterCredit(HUNT.NPC_SHARD_KILL_CREDIT)
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        hitTarget:CastSpell(hitTarget, spellId, true)
    end
    hitTarget:DespawnOrUnsummon(HUNT.LIFEBLOOD_DESPAWN_MS)
end

RegisterSpellEvent(HUNT.SPELL_LIFEBLOOD_DUMMY, 5, lifebloodDummyHit)

local function chumTheWaterHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local summons = HUNT.CHUM_THE_WATER_SUMMONS
    caster:CastSpell(caster, summons[math.random(1, 4)], false)
end

RegisterSpellEvent(HUNT.SPELL_CHUM_THE_WATER, 5, chumTheWaterHit)

local function readPronouncementApply(event, aura, target)
    if target == nil or target:GetObjectType() ~= "Player" then
        return
    end
    local bunny = target:FindNearestCreature(HUNT.NPC_ICE_SPIKE_BUNNY, 25)
    if bunny == nil then
        return
    end
    target:KilledMonsterCredit(HUNT.NPC_HODIRS_HELM_KC)
end

RegisterAuraEvent(HUNT.SPELL_READ_PRONOUNCEMENT, 2, readPronouncementApply)

local function wintergardeMineExplosionHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= HUNT.TYPEID_UNIT then
        return
    end
    local owner = caster:GetOwner()
    if owner == nil then
        return
    end
    local entry = hitTarget:GetEntry()
    if entry == HUNT.NPC_UPPER_MINE_SHAFT then
        caster:CastSpell(owner, HUNT.SPELL_UPPER_MINE_SHAFT_CREDIT, true)
    elseif entry == HUNT.NPC_LOWER_MINE_SHAFT then
        caster:CastSpell(owner, HUNT.SPELL_LOWER_MINE_SHAFT_CREDIT, true)
    end
end

RegisterSpellEvent(HUNT.SPELL_WINTERGARDE_MINE_EXPLOSION, 5, wintergardeMineExplosionHit)

local function bunnyKillCreditHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    hitTarget:CastSpell(caster, HUNT.SPELL_BUNNY_CREDIT_BEAM, false)
end

RegisterSpellEvent(HUNT.SPELL_BUNNY_KILL_CREDIT, 5, bunnyKillCreditHit)

local function songOfCleansingHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local spellId = HUNT.SONG_OF_CLEANSING_SUMMONS[caster:GetAreaId()]
    if spellId ~= nil then
        caster:CastSpell(caster, spellId, false)
    end
end

RegisterSpellEvent(HUNT.SPELL_SONG_OF_CLEANSING, 5, songOfCleansingHit)

local function quenchingMistTick(event, aura, target)
    target:RemoveAura(HUNT.SPELL_FLICKERING_FLAMES)
end

RegisterAuraEvent(HUNT.SPELL_QUENCHING_MIST, 1, quenchingMistTick)

local function grabDecoyHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    hitTarget:CastSpell(caster, HUNT.SPELL_RIDE, true)
end

RegisterSpellEvent(HUNT.SPELL_GRAB_FAKE_SOLDIER, 5, grabDecoyHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13011_bear_flank_master (spell_quest.cpp:1907-1956):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 56565 "Bear Flank Master"
--   (AC spell_script_names.sql L3357; wowhead.com/wotlk/spell=56565
--   single Script Effect). Load gate caster TYPEID_UNIT is an explicit
--   GetTypeId() == 3 check (ev5 fires on both paths; creature-path
--   spell:GetCaster is the casting creature, lua_spell.go:502).
--   Hit player: 50/50 (math.random(1,100) <= 50, the roll_chance_i(50)
--   twin) the player casts 56569 on the creature, non-triggered, and
--   the creature whispers Talk(0) to the player (creature:Talk(textId,
--   target), lua_creature_events.go:1196); else the player casts 56566
--   on self, non-triggered.
--   spell_q13264_q13276_q13288_q13289_burst_at_the_seams_59576
--   (spell_quest.cpp:2025-2062): EFFECT_0 SCRIPT_EFFECT ev5, binding
--   59576 "Burst at the Seams" (class-name suffix; wowhead.com/wotlk
--   /spell=59576 Effect #1 Script Effect, Effect #2 Knock Back).
--   Caster creature self-casts 52593 + 59579 + 52516 x3 + 52520 +
--   52523 x3, all triggered; the hit target is unused in C++.
--   spell_q13264_q13276_q13288_q13289_burst_at_the_seams_59579
--   (spell_quest.cpp:2064-2104): AuraScript, EFFECT_0 SPELL_AURA_DUMMY,
--   binding 59579 (class-name suffix; wowhead.com/wotlk/spell=59579
--   single Apply Aura: Dummy). OnApply (2): target self-casts 52565 +
--   52520 + 52578 x2 + 52580 + 52516, triggered. OnRemove (3): by
--   target entry the target casts the master-credit spell on the aura
--   caster (31142 -> 59590, 31147 -> 60041, 31205 -> 60039; 31692 has
--   no credit case in C++), then self-casts 59580, triggered. No
--   re-apply delta: C++ registers AfterEffectApply/Remove with
--   AURA_EFFECT_HANDLE_REAL (fresh apply only), matching Go
--   events 2/3 (see the tick-295 note above).
--
-- STAY OUT (same tick):
--   spell_q13086_cannons_target (spell_quest.cpp:1957-1990): EFFECT_0
--   DUMMY OnEffectHit; caster casts GetEffectValue() at the explosion
--   destination, triggered. No binding spell ID: no in-file comment,
--   no AC spell_script_names.sql row, no TC sql/updates row — joins
--   the 5 hunt-unresolved no-id stay-outs.
--   spell_q13264_q13276_q13288_q13289_area_restrict_abom
--   (spell_quest.cpp:2141-2156) and _assign_credit_to_master
--   (:2158-2174): RegisterSpellScript classes with no AC table rows
--   and no class-name spell suffix; bindings unestablished, same
--   bucket as the hunt-unresolved.
--   SUPERSEDED (tick 2026-11-12): both PORTED in the HUNT block below
--   (area_restrict 76245, assign_credit 59590/60039/60041) on the TDB
--   335.26091 spell_script_names rows; the stay-out above predates it.

local function bearFlankMasterHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Player" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= HUNT.TYPEID_UNIT then
        return
    end
    if math.random(1, 100) <= 50 then
        hitTarget:CastSpell(caster, HUNT.SPELL_BEAR_FLANK_FAIL, false)
        caster:Talk(0, hitTarget)
    else
        hitTarget:CastSpell(hitTarget, HUNT.SPELL_CREATE_BEAR_FLANK, false)
    end
end

RegisterSpellEvent(HUNT.SPELL_BEAR_FLANK_MASTER, 5, bearFlankMasterHit)

local function burstAtTheSeams59576Hit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetObjectType() ~= "Creature" then
        return
    end
    caster:CastSpell(caster, HUNT.SPELL_BLOATED_ABOMINATION_FEIGN_DEATH, true)
    caster:CastSpell(caster, HUNT.SPELL_BURST_AT_THE_SEAMS_59579, true)
    caster:CastSpell(caster, HUNT.SPELL_BURST_AT_THE_SEAMS_BONE, true)
    caster:CastSpell(caster, HUNT.SPELL_BURST_AT_THE_SEAMS_BONE, true)
    caster:CastSpell(caster, HUNT.SPELL_BURST_AT_THE_SEAMS_BONE, true)
    caster:CastSpell(caster, HUNT.SPELL_EXPLODE_ABOMINATION_MEAT, true)
    caster:CastSpell(caster, HUNT.SPELL_EXPLODE_ABOMINATION_BLOODY_MEAT, true)
    caster:CastSpell(caster, HUNT.SPELL_EXPLODE_ABOMINATION_BLOODY_MEAT, true)
    caster:CastSpell(caster, HUNT.SPELL_EXPLODE_ABOMINATION_BLOODY_MEAT, true)
end

RegisterSpellEvent(HUNT.SPELL_BURST_AT_THE_SEAMS_59576, 5, burstAtTheSeams59576Hit)

local function burstAtTheSeams59579Apply(event, aura, target)
    if target == nil then
        return
    end
    target:CastSpell(target, HUNT.SPELL_TROLL_EXPLOSION, true)
    target:CastSpell(target, HUNT.SPELL_EXPLODE_ABOMINATION_MEAT, true)
    target:CastSpell(target, HUNT.SPELL_EXPLODE_TROLL_MEAT, true)
    target:CastSpell(target, HUNT.SPELL_EXPLODE_TROLL_MEAT, true)
    target:CastSpell(target, HUNT.SPELL_EXPLODE_TROLL_BLOODY_MEAT, true)
    target:CastSpell(target, HUNT.SPELL_BURST_AT_THE_SEAMS_BONE, true)
end

RegisterAuraEvent(HUNT.SPELL_BURST_AT_THE_SEAMS_59579, 2, burstAtTheSeams59579Apply)

local function burstAtTheSeams59579Remove(event, aura, target)
    if target == nil then
        return
    end
    local caster = aura:GetCaster()
    if caster ~= nil then
        local entry = target:GetEntry()
        if entry == HUNT.NPC_ICY_GHOUL then
            target:CastSpell(caster, HUNT.SPELL_ASSIGN_GHOUL_KILL_CREDIT_TO_MASTER, true)
        elseif entry == HUNT.NPC_VICIOUS_GEIST then
            target:CastSpell(caster, HUNT.SPELL_ASSIGN_GEIST_KILL_CREDIT_TO_MASTER, true)
        elseif entry == HUNT.NPC_RISEN_ALLIANCE_SOLDIERS then
            target:CastSpell(caster, HUNT.SPELL_ASSIGN_SKELETON_KILL_CREDIT_TO_MASTER, true)
        end
    end
    target:CastSpell(target, HUNT.SPELL_BURST_AT_THE_SEAMS_59580, true)
end

RegisterAuraEvent(HUNT.SPELL_BURST_AT_THE_SEAMS_59579, 3, burstAtTheSeams59579Remove)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12690_burst_at_the_seams_52510 (spell_quest.cpp:2176-2233):
--   EFFECT_1 KNOCK_BACK ev5: hit creature; the caster creature's
--   charmer-or-owner player (GetControllerGUID, the exact
--   GetCharmerOrOwnerGUID twin, lua_creature_events.go:519, resolved
--   via the GetPlayerByGUID global) with quest 12690 INCOMPLETE
--   (GetQuestStatus, lua_player.go:4548; INCOMPLETE = 3,
--   QuestDef.h:106) gates the burst: the hit creature self-casts
--   52516 + 52520 + 52523 + 52508 + 59580, triggered, and the
--   player self-casts the 52590 skullcrusher credit, triggered,
--   then self-casts 52616 when GetReqKillOrCastCurrentCount
--   (12690, 29099) is a multiple of 20 (lua_player.go:4653; count 0
--   counts, as in C++ — no count > 0 guard there either).
--   EFFECT_0 SCRIPT_EFFECT ev5: the caster creature despawns after
--   2s (DespawnOrUnsummon, lua_creature_events.go:3189). Load gate
--   caster TYPEID_UNIT is an explicit GetTypeId() == 3 check.
--   Binding 52510 is the class-name suffix (enum
--   SPELL_BURST_AT_THE_SEAMS_52510 = 52510, spell_quest.cpp:2012).
--   spell_q12308_escape_from_silverbrook (spell_quest.cpp:2242-2272):
--   EFFECT_0 DUMMY OnEffectHit (ev4): the caster self-casts 48681,
--   triggered. PORTED IN GO, not Lua (spells.go dummy legs :16970
--   + :28692): finishSpellCast fires ev4 (:14817) and the funnel
--   fires ev4 (:27863) before the Go legs, so a Lua handler would
--   cast 48681 twice (same double-fire pattern as e40198fa).
--   Binding 48682 is the `// 48682 - Escape from Silverbrook`
--   comment (:2241).
--   spell_q12641_death_comes_from_on_high (spell_quest.cpp:2318-2380):
--   EFFECT_0 DUMMY ev5: the hit creature's entry picks the credit
--   spell (28525 -> 51974, 28543 -> 51977, 28542 -> 51980,
--   28544 -> 51982; any other entry returns), and the caster casts
--   it on nil, triggered. PORTED IN GO, not Lua
--   (siphonOfAcherusDummyEffect, spells.go:16982 + :28730): ev5
--   fires (:14892 / :28574) before the Go legs, so a Lua handler
--   would cast the credit twice per hit creature (same pattern as
--   e40198fa). Binding 51858 is the `// 51858 - Siphon of Acherus`
--   comment (:2317).
--
-- GO-COVERED (corrected 2026-11-20; the STAY-OUT was stale):
--   spell_q12308_escape_from_silverbrook_summon_worgen
--   (spell_quest.cpp:2274-2317): the OnDestinationTargetSelect
--   ModDest leg (+20Z, CalcRadius + frand angle + orientation) IS in
--   Go (target_dest_targets.go:518-541, 48681 case, exact vs C++
--   :2283-2290); a Lua handler would double-fire. Binding 48681 is
--   the `// 48681` comment (:2273).

local function burst52510KnockbackHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= HUNT.TYPEID_UNIT then
        return
    end
    local guid = caster:GetControllerGUID()
    if guid == 0 then
        return
    end
    local player = GetPlayerByGUID(guid)
    if player == nil then
        return
    end
    if player:GetQuestStatus(HUNT.QUEST_FUEL_FOR_THE_FIRE) ~= HUNT.QUEST_STATUS_INCOMPLETE then
        return
    end
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_BURST_AT_THE_SEAMS_BONE, true)
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_EXPLODE_ABOMINATION_MEAT, true)
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_EXPLODE_ABOMINATION_BLOODY_MEAT, true)
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_BURST_AT_THE_SEAMS_52508, true)
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_BURST_AT_THE_SEAMS_59580, true)
    player:CastSpell(player, HUNT.SPELL_DRAKKARI_SKULLCRUSHER_CREDIT, true)
    local count = player:GetReqKillOrCastCurrentCount(HUNT.QUEST_FUEL_FOR_THE_FIRE, HUNT.NPC_DRAKKARI_CHIEFTAINK)
    if count % 20 == 0 then
        player:CastSpell(player, HUNT.SPELL_SUMMON_DRAKKARI_CHIEFTAIN, true)
    end
end

RegisterSpellEvent(HUNT.SPELL_BURST_AT_THE_SEAMS_52510, 5, burst52510KnockbackHit)

local function burst52510ScriptHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetObjectType() ~= "Creature" then
        return
    end
    caster:DespawnOrUnsummon(HUNT.BURST_52510_DESPAWN_MS)
end

RegisterSpellEvent(HUNT.SPELL_BURST_AT_THE_SEAMS_52510, 5, burst52510ScriptHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12919_gymers_grab (spell_quest.cpp:2474-2514): EFFECT_0
--   SCRIPT_EFFECT ev5, binding 55516 (checkpoint-recorded AC +
--   Wowhead verification: single Script Effect, Value 43671 =
--   SPELL_RIDE_GYMER). The hit creature casts 43671 on the caster
--   with TRIGGERED_FULL_MASK + BP0=2 — CastCustomSpell is the exact
--   twin (lua_creature_events.go:977: triggered sets
--   TRIGGERED_FULL_MASK, supplied base points override only their
--   effects) — then self-casts 55424, triggered. The header's "Lua
--   CastSpell takes no base-points arg" is superseded: CastSpell
--   takes none, CastCustomSpell does.
--   spell_q12919_gymers_throw (spell_quest.cpp:2515-2551): EFFECT_0
--   SCRIPT_EFFECT ev5, binding 55421 (checkpoint-recorded AC +
--   Wowhead verification: single Script Effect). The caster, if a
--   vehicle, drops its seat-1 passenger (GetVehicleKit +
--   GetPassenger(1), lua_vehicle.go:74; ExitVehicle on both unit
--   surfaces) and casts 55569 on the passenger, triggered. The hit
--   target is unused in C++; the arm repeats per hit target in both
--   (a second fire finds the seat empty and no-ops).
--
-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13400_illidan_kill_master (spell_quest.cpp:2552-2590)
--   and spell_q12414_hand_over_reins (:2666-2697): bindings 61752 /
--   49285 resolved per TDB 335.26091 spell_script_names; handlers
--   appended at the end of this file (HUNT block). The stay-out
--   notes above are superseded — both were ID-only blocks.

local function gymersGrabHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    hitTarget:CastCustomSpell(caster, HUNT.SPELL_RIDE_GYMER, true, 2)
    hitTarget:CastSpell(hitTarget, HUNT.SPELL_GRABBED, true)
end

RegisterSpellEvent(HUNT.SPELL_GYMERS_GRAB, 5, gymersGrabHit)

local function gymersThrowHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if caster:IsVehicle() then
        local passenger = caster:GetVehicleKit():GetPassenger(1)
        if passenger ~= nil then
            passenger:ExitVehicle()
            caster:CastSpell(passenger, HUNT.SPELL_VARGUL_EXPLOSION, true)
        end
    end
end

RegisterSpellEvent(HUNT.SPELL_GYMERS_THROW, 5, gymersThrowHit)

-- PORTED IN GO, not Lua (case 66744, handleEffectScriptEffect,
--   spells.go:54050; creature-caster twin boss_ai.go:8035):
--   spell_q14100_q14111_make_player_destroy_totems
--   (spell_quest.cpp:2592-2621): EFFECT_0 SCRIPT_EFFECT ev5, the
--   hit player self-casts Totem of the Earthen Ring 66747,
--   TRIGGERED_FULL_MASK (reagent cost ignored, consumed by quest).
--   A Lua handler would double-fire: ev5 fires (:14892, creature
--   path boss_ai.go:3541/3544) before the script-effect legs
--   (same pattern as e40198fa).
-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12641_recall_eye_of_acherus (spell_quest.cpp:2381-2412):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 52694 (`// 52694` comment +
--   sibling AC verification, 02:39 entry). The caster's charmer-or-owner
--   player (GetControllerGUID, charmer else owner, 0 when neither —
--   the GetCharmerOrOwnerGUID twin; GetPlayerByGUID nils non-player
--   owners, the ToPlayer() twin) stops charm/bindsight and removes
--   the 51852 Eye aura. StopCastingCharm / StopCastingBindSight were
--   unbridged; both are exposed on the Lua player surface this tick
--   (lua_player.go: StopCastingCharm removes the charm auras then
--   force-uncharms, StopCastingBindSight is the session twin).

local function recallEyeHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= HUNT.TYPEID_UNIT then
        return
    end
    local guid = caster:GetControllerGUID()
    if guid == 0 then
        return
    end
    local player = GetPlayerByGUID(guid)
    if player == nil then
        return
    end
    player:StopCastingCharm()
    player:StopCastingBindSight()
    player:RemoveAura(HUNT.SPELL_THE_EYE_OF_ACHERUS)
end

RegisterSpellEvent(HUNT.SPELL_RECALL_EYE_OF_ACHERUS, 5, recallEyeHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_59064_59439_portals (spell_quest.cpp:2726-2765):
--   EFFECT_0 SCRIPT_EFFECT ev5, bindings 59064/59439 in the class name.
--   The hit unit self-casts the effect's DBC value
--   (spell:GetEffectValue(0)), NON-triggered. >0 guard per the
--   emblazon/bested precedent (C++ CastSpell with id 0 fails the
--   SpellInfo lookup, so no cast).

local PORTAL_SPELLS = {59064, 59439} -- spell_quest.cpp:2726

local function portalsHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil then
        return
    end
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        hitTarget:CastSpell(hitTarget, spellId)
    end
end

for _, spellId in ipairs(PORTAL_SPELLS) do
    RegisterSpellEvent(spellId, 5, portalsHit)
end

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q11896_weakness_to_lightning_46444 (spell_quest.cpp:2892-2910):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 46444 in the class name. The hit
--   unit casts the effect's DBC value (spell:GetEffectValue(0)) TRIGGERED
--   at its owner, null-guarded (GetOwner nil twin). KNOWN LIMITS:
--   creature GetOwner resolves player owners only (lua_creature_events.go:627),
--   and player:CastSpell ignores the triggered flag — the same accepted
--   deltas as the q12277/bested ports.

local function weaknessToLightningHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil then
        return
    end
    local owner = hitTarget:GetOwner()
    if owner == nil then
        return
    end
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        hitTarget:CastSpell(owner, spellId, true)
    end
end

RegisterSpellEvent(HUNT.SPELL_WEAKNESS_TO_LIGHTNING, 5, weaknessToLightningHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12372_cast_from_gossip_trigger (spell_quest.cpp:1424-1445):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 49213 per TDB 335.26091
--   spell_script_names ('spell_dragonblight_defending_wyrmrest_temple_cast_from_gossip').
--   The caster self-casts SPELL_SUMMON_WYRMREST_DEFENDER (49207) TRIGGERED.
--   (The hunt's "49207" was the cast spell, not the binding; TDB resolves the binding as 49213.)

local function gossipTriggerHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    caster:CastSpell(caster, HUNT.SPELL_SUMMON_WYRMREST_DEFENDER, true)
end

RegisterSpellEvent(HUNT.SPELL_CAST_FROM_GOSSIP_TRIGGER, 5, gossipTriggerHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnCast = 1):
--   spell_q13280_13283_jump_jets (spell_quest.cpp:1057-1072): OnCast,
--   binding 4336 per TDB 335.26091 spell_script_names
--   ('spell_icecrown_jump_jets'). If the caster is a vehicle, the
--   seat-1 passenger casts SPELL_JUMP_ROCKET_BLAST (4340) TRIGGERED on itself.
--   (The hunt's stay-out was ID-only; TDB resolves the binding as 4336.)

local function jumpJetsHit(event, spell)
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if caster:IsVehicle() then
        local passenger = caster:GetVehicleKit():GetPassenger(1)
        if passenger ~= nil then
            passenger:CastSpell(passenger, HUNT.SPELL_JUMP_ROCKET_BLAST, true)
        end
    end
end

RegisterSpellEvent(HUNT.SPELL_JUMP_JETS, 1, jumpJetsHit)

-- PORTED IN PART (tick 2026-11-12, RegisterSpellEvent OnCast = 1):
--   spell_q14076_14092_pound_drum (spell_quest.cpp:1173-1208): OnCast,
--   binding 66512 per TDB 335.26091 spell_script_names
--   ('spell_icecrown_pound_drum'). 50% roll: the caster self-casts
--   SPELL_SUMMON_DEEP_JORMUNGAR (66510) else SPELL_STORMFORGED_MOLE_MACHINE
--   (66492), both TRIGGERED. The EFFECT_0 ACTIVATE_OBJECT leg
--   (GetHitGObj()->SetLootState(GO_JUST_DEACTIVATED)) is PORTED tick
--   2026-11-20 via ev4 (see poundDrumGOLEGHit below) — the ev5-only
--   STAY-OUT is overturned; ev4 fires for GO-target casts.

local function poundDrumHit(event, spell)
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if math.random(1, 100) <= 50 then
        caster:CastSpell(caster, HUNT.SPELL_SUMMON_DEEP_JORMUNGAR, true)
    else
        caster:CastSpell(caster, HUNT.SPELL_STORMFORGED_MOLE_MACHINE, true)
    end
end

RegisterSpellEvent(HUNT.SPELL_POUND_DRUM, 1, poundDrumHit)

-- PORTED (tick 2026-11-20, RegisterSpellEvent OnEffectHit = 4):
--   spell_q14076_14092_pound_drum GO leg (spell_quest.cpp:1196-1203):
--   EFFECT_0 ACTIVATE_OBJECT OnEffectHitTarget, GetHitGObj()->
--   SetLootState(GO_JUST_DEACTIVATED) only. Reachable via ev4: the wire
--   GO joins hitTargets when the explicit object-target mask includes
--   the GO flag (spells.go:13825-13838) and ev4 fires once per non-zero
--   effect on the normal path (spells.go:14846-14861) with the GO GUID
--   as target (spell:GetTarget() returns the GO for 0xF110 GUIDs,
--   lua_spell.go:383-385); ev5 never fires for GO targets but ev4 does.
--   No PreventHitDefaultEffect in C++, so the Go default ACTIVATE_OBJECT
--   leg running alongside matches C++ exactly. GO_JUST_DEACTIVATED = 3
--   (GameObject.h LootState enum). Binding 66512 per TDB
--   'spell_icecrown_pound_drum'. DORMANT until Spell.dbc ships 66512.

local function poundDrumGOLEGHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local target = spell:GetTarget()
    if target == nil or target:GetObjectType() ~= "GameObject" then
        return
    end
    target:SetLootState(3)
end

RegisterSpellEvent(HUNT.SPELL_POUND_DRUM, 4, poundDrumGOLEGHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHit = 4):
--   spell_q13086_cannons_target (spell_quest.cpp:1957-1980): EFFECT_0 DUMMY
--   ev4, bindings 57385 + 57412 per TDB 335.26091 spell_script_names
--   ('spell_icecrown_cannons_target', two rows). The caster casts the
--   effect's DBC value (spell:GetEffectValue(0)) TRIGGERED at the explicit
--   target destination (spell:GetExplTargetDest; the player-surface twin
--   was added this tick in lua_spell.go). The >0 guard is the Lua twin of
--   never firing a 0-id cast (same idiom as the portals port).

local function cannonsTargetHit(event, spell, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local x, y, z = spell:GetExplTargetDest()
    if x == nil then
        return
    end
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        caster:CastSpellAoF(x, y, z, spellId, true)
    end
end

for _, spellId in ipairs(HUNT.SPELL_CANNONS_TARGET) do
    RegisterSpellEvent(spellId, 4, cannonsTargetHit)
end

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13264_q13276_q13288_q13289_area_restrict_abom (spell_quest.cpp:2136-2153):
--   EFFECT_0 SCRIPT_EFFECT ev5, binding 76245 per TDB 335.26091
--   spell_script_names ('spell_icecrown_area_restrict_abom'). A hit
--   creature outside areas 4507/4508 despawns (DespawnOrUnsummon).

local function areaRestrictAbomHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil or hitTarget:GetObjectType() ~= "Creature" then
        return
    end
    local area = hitTarget:GetAreaId()
    if area ~= HUNT.AREA_THE_BROKEN_FRONT and area ~= HUNT.AREA_MORD_RETHAR_THE_DEATH_GATE then
        hitTarget:DespawnOrUnsummon()
    end
end

RegisterSpellEvent(HUNT.SPELL_AREA_RESTRICT_ABOM, 5, areaRestrictAbomHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13264_q13276_q13288_q13289_assign_credit_to_master (spell_quest.cpp:2155-2175):
--   EFFECT_0 SCRIPT_EFFECT ev5, bindings 59590/60039/60041 per TDB 335.26091
--   spell_script_names ('spell_icecrown_assign_credit_to_master', three rows).
--   The hit unit's owner casts the effect's DBC value TRIGGERED on itself.
--   (The three binding spells are the ones the burst 59579 aura-remove leg
--   casts (spell_quest.cpp:2087-2093), not the 59576 arm; see
--   HUNT.SPELL_ASSIGN_*_KILL_CREDIT_TO_MASTER above.) KNOWN LIMIT:
--   creature/player GetOwner resolves player owners only
--   (lua_creature_events.go:627, lua_player.go:3508).

local function assignCreditToMasterHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if hitTarget == nil then
        return
    end
    local owner = hitTarget:GetOwner()
    if owner == nil then
        return
    end
    local spellId = spell:GetEffectValue(0)
    if spellId > 0 then
        owner:CastSpell(owner, spellId, true)
    end
end

for _, spellId in ipairs({HUNT.SPELL_ASSIGN_GHOUL_KILL_CREDIT_TO_MASTER, HUNT.SPELL_ASSIGN_SKELETON_KILL_CREDIT_TO_MASTER, HUNT.SPELL_ASSIGN_GEIST_KILL_CREDIT_TO_MASTER}) do
    RegisterSpellEvent(spellId, 5, assignCreditToMasterHit)
end

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q13400_illidan_kill_master (spell_quest.cpp:2552-2590):
--   EFFECT_0 DUMMY ev5, binding 61752 per TDB 335.26091
--   spell_script_names ('spell_icecrown_illidan_kill_credit_master'). If the
--   caster is a vehicle, its seat-0 passenger self-casts Illidan Kill
--   Credit 61748, TRIGGERED. (The hunt's stay-out was ID-only; the
--   vehicle bridges are live — IsVehicle/GetVehicleKit/GetPassenger.)

local function illidanKillMasterHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    if caster:IsVehicle() then
        local passenger = caster:GetVehicleKit():GetPassenger(0)
        if passenger ~= nil then
            passenger:CastSpell(passenger, HUNT.SPELL_ILLIDAN_KILL_CREDIT, true)
        end
    end
end

RegisterSpellEvent(HUNT.SPELL_ILLIDAN_KILL_MASTER, 5, illidanKillMasterHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12414_hand_over_reins (spell_quest.cpp:2666-2697): EFFECT_1
--   SCRIPT_EFFECT ev5, binding 49285 per TDB 335.26091
--   spell_script_names ('spell_grizzly_hills_hand_over_reins'). The hit
--   unit exits its vehicle; a creature caster despawns (the C++
--   ToCreature() nil arm is the GetTypeId()==3 guard — a player
--   caster has no despawn leg). (The hunt's stay-out was ID-only;
--   ExitVehicle + DespawnOrUnsummon are live on both surfaces.)

local function handOverReinsHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    if hitTarget == nil then
        return
    end
    hitTarget:ExitVehicle()
    local caster = spell:GetCaster()
    if caster ~= nil and caster:GetTypeId() == HUNT.TYPEID_UNIT then
        caster:DespawnOrUnsummon()
    end
end

RegisterSpellEvent(HUNT.SPELL_HAND_OVER_REINS, 5, handOverReinsHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q11306_mixing_vrykul_blood (spell_quest.cpp:2794-2835):
--   EFFECT_1 DUMMY ev5, binding 43375 per TDB 335.26091
--   spell_script_names ('spell_fjord_mixing_vrykul_blood'). The
--   caster self-casts one of Failed Mix 43376/43378/43970 (30/30/30)
--   or Successful Mix 43377 (10%), TRIGGERED — urand(0, 99) is the
--   math.random(0, 99) twin. The failed-mix spells carry their own
--   Talk scripts (43376/43378 ported above); 43970 has no script
--   class in spell_quest.cpp. (The hunt's stay-out was ID-only.)

local function mixingVrykulBloodHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local chance = math.random(0, 99)
    local spellId
    if chance < 30 then
        spellId = HUNT.SPELL_FAILED_MIX_1
    elseif chance < 60 then
        spellId = HUNT.SPELL_FAILED_MIX_2
    elseif chance < 90 then
        spellId = HUNT.SPELL_FAILED_MIX_3
    else
        spellId = HUNT.SPELL_SUCCESSFUL_MIX
    end
    caster:CastSpell(caster, spellId, true)
end

RegisterSpellEvent(HUNT.SPELL_MIXING_VRYKUL_BLOOD, 5, mixingVrykulBloodHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHit = 4):
--   spell_q11306_mixing_blood (spell_quest.cpp:2766-2793): EFFECT_1
--   SEND_EVENT OnEffectHit, binding 43972 per TDB 335.26091
--   spell_script_names ('spell_fjord_mixing_blood'). The caster
--   finds the nearest Generic Trigger Lab 24042 within 100yd; it
--   casts Spurts and Smoke 38594 on itself. ADJUDICATION: C++
--   trigger->AI()->DoCastSelf(38594) is UnitAI::DoCastSelf with
--   default args (UnitAI.h:320: DoCast(me, spellId, {})) — a
--   NON-triggered self-cast, so the 2-arg trigger:CastSpell(trigger,
--   38594) is the exact twin (no DoCastSelf bridge needed; the
--   nearest-creature + self-cast pieces exist).

local function mixingBloodHit(event, spell, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local trigger = caster:FindNearestCreature(CREATURE_GENERIC_TRIGGER_LAB, 100)
    if trigger ~= nil then
        trigger:CastSpell(trigger, HUNT.SPELL_SPURTS_AND_SMOKE)
    end
end

RegisterSpellEvent(HUNT.SPELL_MIXING_BLOOD, 4, mixingBloodHit)

-- PORTED (tick 2026-11-12, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_q12527_zuldrak_rat (spell_quest.cpp:1697-1736): EFFECT_1
--   SCRIPT_EFFECT ev5, binding 50894 per TDB 335.26091
--   spell_script_names ('spell_zuldrak_zuldrak_rat'). The hit unit
--   (basilisk) casts Summon Gorged Lurking Basilisk 50928 on itself,
--   triggered, then despawns when its 50894 aura reaches the DBC
--   StackAmount (5 — quest 12527 'Gluttonous Lurkers': 'after eating
--   five'). ORDERING ADJUDICATION: C++ reads the aura AFTER the
--   EFFECT_0 merge (Spell.cpp:2842 ModStackAmount(+1) runs before the
--   EFFECT_1 hook); Go fires every ev5 hook before every default
--   (spells.go:14670-14690), so the hook reads pre-hit stacks and the
--   gate adds the pending +1 — pre+1 >= 5 is exactly post >= 5, since
--   the merge adds exactly one stack per hit, capped at the max.
--   Read via hitTarget:GetAura(50894):GetStackAmount() (live dose
--   count, lua_aura.go:374; slad_ran precedent). The creature
--   :GetStackAmount bridge reads the live count too since strip 211
--   (it used to return the DBC max).

local function zuldrakRatHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    if hitTarget == nil then
        return
    end
    local stacks = 0
    local aura = hitTarget:GetAura(HUNT.SPELL_ZULDRAK_RAT)
    if aura ~= nil then
        stacks = aura:GetStackAmount()
    end
    if stacks + 1 >= HUNT.ZULDRAK_RAT_STACKS then
        -- Self-cast, not nil: C++ CastSpell((Unit*)nullptr, 50928)
        -- resolves the summon's implicit target to the caster, but
        -- the creature CastSpell wrapper falls nil back to the
        -- motion's combat target and drops the cast when that is 0
        -- (lua_creature_events.go:936) — the neutral rat being fed
        -- has no combat target, so nil would summon nothing while
        -- the rat still despawned below. Explicit self keeps the
        -- summon arm's caster-position spawn (boss_ai.go:4770).
        hitTarget:CastSpell(hitTarget, HUNT.SPELL_SUMMON_GORGED_LURKING_BASILISK, true)
        if hitTarget:GetTypeId() == HUNT.TYPEID_UNIT then
            hitTarget:DespawnOrUnsummon()
        end
    end
end

RegisterSpellEvent(HUNT.SPELL_ZULDRAK_RAT, 5, zuldrakRatHit)
