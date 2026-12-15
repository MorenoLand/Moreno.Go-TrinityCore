-- Rogue spell aura scripts -- Lua ports of the AuraScript arms in
-- src/server/scripts/Spells/spell_rogue.cpp.
--
-- Binding IDs come from the `// <id> - Name` header comments above
-- each class (the SpellScriptLoader name binds in DB
-- spell_script_names); the effect spell IDs are the file's enums.
--
-- PORTED (tick 294, RegisterAuraEvent):
--   spell_rog_prey_on_the_weak (spell_rogue.cpp:601-643): aura
--   51685, mode 1. PeriodicTick: when the target has a victim and
--   the target's health pct is above the victim's, and 58670 is
--   absent, the target casts 58670 on itself with BP0 = the EFFECT_0
--   CalcValue of 51685 (DBC read, 0 skips the cast), triggered;
--   otherwise the target drops 58670. No return: C++ has no
--   PreventDefaultAction.
--   spell_rog_overkill_mos (spell_rogue.cpp:515-548): template,
--   mode 1, two registrations sharing one handler shape.
--   Overkill aura 58428 ticks away 58427; Master of Subtlety aura
--   31666 ticks away 31665. Notification-only.
--   spell_rog_honor_among_thieves_proc (spell_rogue.cpp:1069-1134):
--   aura 52916, mode 2. AfterEffectApply: the aura's caster, when
--   present, casts 51699 on nil, triggered. The sibling SpellScript
--   (target filter) stays out; the aura leg stands alone. Mode 2 is
--   fresh-apply only; C++ is AURA_EFFECT_HANDLE_REAL_OR_REAPPLY, so
--   a reapply does not re-cast 51699 in Go (standing deviation).
--   The npcbot creature-caster leg casts the same spell on nil, so
--   one leg covers both player and creature casters.
--   spell_rog_vanish (spell_rogue.cpp:1175-1204): auras
--   11327/11329/26888 (R1-R3), mode 2.
--   AfterEffectApply: the target drops all SPELL_AURA_MOD_STALKED
--   (68) auras; if already stealthed (1784) it stops; if Stealth is
--   on cooldown the cooldown is reset; then the target casts 1784
--   on nil, triggered. Mode 2 is fresh-apply only; C++ is
--   REAL_OR_REAPPLY (standing deviation, same as above). Needs the
--   player-surface RemoveAurasByType bridge (lua_player.go, tick
--   294: session.removeAurasByType already existed, it was only
--   unexposed on the player object).
-- PORTED (tick 297, RegisterAuraEvent mode 6 = OnProc):
--   spell_rog_deadly_brew (spell_rogue.cpp:235-266): aura 51625.
--   Proc actor casts Crippling Poison 3409 on the proc target,
--   triggered. DORMANT until Spell.dbc ships the 51625 proc entry.
--   spell_rog_honor_among_thieves (spell_rogue.cpp:1017-1067):
--   auras 51698/51700/51701. Proc suppressed while the caster has
--   51699; otherwise the holder casts the DBC EFFECT_0 trigger spell
--   on itself, triggered (original-caster GUID leg is a standing
--   deviation). DORMANT until Spell.dbc ships the proc entries.
--   spell_rog_turn_the_tables (spell_rogue.cpp:1138-1173): aura
--   51627. The caster casts the DBC EFFECT_0 trigger spell on nil,
--   triggered. DORMANT until Spell.dbc ships the 51627 proc entry.
-- PORTED (tick 298, RegisterAuraEvent mode 6 = OnProc):
--   spell_rog_cut_to_the_chase (spell_rogue.cpp:196-233): aura
--   51664. Refreshes the actor's Slice and Dice (any rank, via
--   the new player GetAuraOfRankedSpell) to the spell-info max
--   duration (aura GetSpellMaxDuration, SpellInfo::GetMaxDuration
--   twin; 0 while Spell.dbc is unshipped falls back to the live
--   aura's GetMaxDuration). The tick-297 stay-out for this class
--   is superseded by the two new bridges. DORMANT until Spell.dbc
--   ships the 51664 proc entry.
--   spell_rog_glyph_of_backstab (spell_rogue.cpp:769-800, census
--   row 244): aura 56800. Proc actor casts the triggered leg
--   63975 on the proc target, triggered. The 63975 SpellScript
--   leg stays out (rupture BonusDuration via GetScript,
--   unbridged). DORMANT until Spell.dbc ships the 56800 proc
--   entry.
-- PORTED (census rows 729-760, RegisterAuraEvent OnProc = 6):
--   spell_rog_quick_recovery (spell_rogue.cpp:646-685, census row
--   751): aura 31244. PreventDefaultAction (the true return); the
--   proc spell's power cost (player GetSpellPowerCost, the
--   CalcPowerCost twin) times the effect amount pct is cast as
--   Quick Recovery Energy 31663 on the actor (the C++ nil-target
--   self-cast), triggered, BP0 = the amount. A proc with no event
--   spell or a zero amount casts nothing. Player surface only:
--   GetSpellPowerCost has no creature twin, and C++ carries no
--   npcbot leg here. The tick-294/298 stay-out ("no CalcPowerCost
--   bridge") is superseded by the GetSpellPowerCost bridge.
--   DORMANT until Spell.dbc ships the 31244 proc entry and the
--   31663 + proc-spell cost rows.
-- PORTED (census rows 729-760, RegisterAuraEvent OnEffectAbsorb = 9):
--   spell_rog_nerves_of_steel (spell_rogue.cpp:470-514, census row
--   749): aura 31130. The pool is unlimited (DoEffectCalcAmount
--   sets -1; absorption.go's unlimited set, this tick). While the
--   target is fleeing, or stunned AND carrying a stun-mechanic aura,
--   the hit absorbs absorbPct% of the damage (EFFECT_0 CalcValue,
--   DBC read); otherwise it absorbs nothing. No cooldown, no lethal
--   gate. Minor deviation: C++ prices absorbPct with
--   CalcValue(GetCaster()) while Lua's GetSpellEffectCalcValue is
--   the no-caster overload — identical unless the DBC row carries
--   per-level scaling. The tick-294/298 stay-out ("no absorb hook")
--   is superseded by the ev9 bridge and the 31130 unlimited-pool
--   leg. DORMANT until Spell.dbc ships the 31130 row.
-- PORTED (strip 240, RegisterAuraEvent mode 6 = OnProc):
--   spell_rog_blade_flurry (spell_rogue.cpp:62-107): auras
--   13877/33735/51211/65956 (census rows 741-744; census hook
--   label DoEffectCalcAmount is WRONG, real hooks are DoCheckProc
--   + OnEffectProc EFFECT_0 MOD_MELEE_HASTE). Both former
--   blockers are closed: MOD_MELEE_HASTE is in
--   isProcTriggerAuraType (procs.go; SpellMgr.cpp:1709 lists it
--   in isTriggerAura, and its C++ HandleProc arm is the default
--   no-op), and SelectNearbyTarget is bridged on the player
--   and creature surfaces over the procs.go twin. The handler
--   at the file tail picks the nearby target, vetoes when none,
--   and casts 22482 on it with BP0 = proc damage, triggered.
--   The 65956 lua_hit in boss_faction_champions.lua:240 casts
--   65956 as npc_toc_rogue Blade Flurry, not the aura script;
--   the registration below is the aura leg. DORMANT until
--   Spell.dbc ships the proc entries.
-- STAY-OUT (tick 294, re-verified tick 298 against current
--   runtime):
--   cheat_death (31228, row 745): PORTED below (ev9 + the new
--   AddSpellCooldown bridges, this tick); the tick-294/298 stay-out
--   (no absorb hook, unbridged cooldown writes) is superseded by
--   the AuraEventOnEffectAbsorb bridge and the 31228 unlimited-pool
--   leg in absorption.go.
--   deadly_poison (2818, row 748): PORTED below (ev6/ev3 +
--   the GetSpellItemEnchantmentEffect / GetSpellFamilyName /
--   GetSpellDispelType / IsPositiveSpell globals, this tick);
--   the tick-294/298 stay-out ("no RegisterSpellScript,
--   GetCastItem open engine work, GetItemByPos nil stub, no
--   enchantment-store read") is superseded by the ev6/ev3 hooks,
--   the bridged GetCastItem, GetEquippedItemBySlot and
--   GetEnchantmentId. The go_hit is a false positive
--   (SpellInfo.cpp line numbers in comments).
--   nerves_of_steel (31130, row 749): PORTED below (ev9 + the
--   31130 unlimited-pool leg in absorption.go, this tick); the
--   tick-294/298 stay-out ("no absorb hook") is superseded.
--   rupture (1943, row 752): PORTED below (ev11, this tick);
--   the tick-294/298 stay-out ("no CalcAmount bridge and no
--   GetTotalAttackPowerValue bridge; the REAPPLY-only leg is
--   unmodellable") is superseded by the ev11 bridge, the bridged
--   GetTotalAttackPowerValue / GetComboPoints, and the Go-owned
--   reapply BonusDuration reset. The lua_hit is a false positive
--   (1943xx gameobject IDs in boss_hodir/boss_razorscale).
--   setup (13983, row 753): DoCheckProc ONLY (census
--   HandleDummy/OnEffectHitTarget is WRONG); the gate needs
--   GetSelectedUnit, which has no bridge. Engine work.
--   killing_spree (51690, row 241): periodic target list populated
--   only by the stay-out SpellScript. preparation (14185, row 243):
--   SpellScript, ResetCooldowns with a family-flag predicate; no
--   RegisterSpellScript. glyph_of_backstab_triggered (63975, row
--   245): SpellScript; stays out — the Go default leg owns it
--   (spells.go:54549 player + boss_ai.go:8102 creature,
--   spells.go:55655 func); a Lua ev5 leg would double-fire
--   (finishSpellCast fires ev5 at spells.go:14934 on the same
--   cast). shiv (5938, row 246):
--   SpellScript only.
--   tricks_of_the_trade (57934/59628): proc + redirect-target
--   state via GetScript + threat redirect, unbridged.
--   prey_on_the_weak 51685 VERIFIED CLOSED (ported tick 294).
--   Every other spell_rogue class not listed under PORTED above.
local SPELL_ROGUE_PREY_ON_THE_WEAK = 51685
local SPELL_ROGUE_PREY_ON_THE_WEAK_BUFF = 58670
local SPELL_ROGUE_OVERKILL = 58428
local SPELL_ROGUE_OVERKILL_BUFF = 58427
local SPELL_ROGUE_MASTER_OF_SUBTLETY = 31666
local SPELL_ROGUE_MASTER_OF_SUBTLETY_BUFF = 31665
local SPELL_ROGUE_HONOR_AMONG_THIEVES_PROC = 52916
local SPELL_ROGUE_HONOR_AMONG_THIEVES_2 = 51699
local SPELL_ROGUE_VANISH = 11327
local SPELL_ROGUE_VANISH_R2 = 11329
local SPELL_ROGUE_VANISH_R3 = 26888
local SPELL_ROGUE_STEALTH = 1784
local SPELL_ROGUE_CUT_TO_THE_CHASE = 51664
local SPELL_ROGUE_SLICE_AND_DICE_R1 = 5171
local SPELL_ROGUE_GLYPH_OF_BACKSTAB = 56800
local SPELL_ROGUE_GLYPH_OF_BACKSTAB_TRIGGER = 63975
local SPELL_ROGUE_DEADLY_BREW = 51625
local SPELL_ROGUE_CRIPPLING_POISON = 3409
local SPELL_ROGUE_HONOR_AMONG_THIEVES_R1 = 51698
local SPELL_ROGUE_HONOR_AMONG_THIEVES_R2 = 51700
local SPELL_ROGUE_HONOR_AMONG_THIEVES_R3 = 51701
local SPELL_ROGUE_TURN_THE_TABLES = 51627
local SPELL_ROGUE_CHEAT_DEATH = 31228 -- spell_rogue.cpp:109
local SPELL_ROGUE_CHEAT_DEATH_COOLDOWN = 31231 -- spell_rogue.cpp:39
local SPELL_ROGUE_QUICK_RECOVERY = 31244 -- spell_rogue.cpp:645 (class spell_rog_quick_recovery)
local SPELL_ROGUE_QUICK_RECOVERY_ENERGY = 31663 -- spell_rogue.cpp:55
local SPELL_ROGUE_NERVES_OF_STEEL = 31130 -- spell_rogue.cpp:465
local SPELL_ROGUE_RUPTURE = 1943 -- spell_rogue.cpp:687
local SPELL_ROGUE_RUPTURE_R2 = 8639
local SPELL_ROGUE_RUPTURE_R3 = 8640
local SPELL_ROGUE_RUPTURE_R4 = 11273
local SPELL_ROGUE_RUPTURE_R5 = 11274
local SPELL_ROGUE_RUPTURE_R6 = 11275
local SPELL_ROGUE_RUPTURE_R7 = 26867
local SPELL_ROGUE_RUPTURE_R8 = 48671
local SPELL_ROGUE_RUPTURE_R9 = 48672
local SPELL_ROGUE_DEADLY_POISON = 2818 -- spell_rogue.cpp:268
local SPELL_ROGUE_DEADLY_POISON_R2 = 2819
local SPELL_ROGUE_DEADLY_POISON_R3 = 11353
local SPELL_ROGUE_DEADLY_POISON_R4 = 11354
local SPELL_ROGUE_DEADLY_POISON_R5 = 25349
local SPELL_ROGUE_DEADLY_POISON_R6 = 26968
local SPELL_ROGUE_DEADLY_POISON_R7 = 27187
local SPELL_ROGUE_DEADLY_POISON_R8 = 57969
local SPELL_ROGUE_DEADLY_POISON_R9 = 57970
local EQUIPMENT_SLOT_MAINHAND = 15
local EQUIPMENT_SLOT_OFFHAND = 16
local ITEM_ENCHANTMENT_TYPE_COMBAT_SPELL = 1 -- DBCEnums.h:356
local DISPEL_POISON = 4 -- dispel.go:18
local SPELLFAMILY_ROGUE = 8 -- aura_state.go:159

local SPELL_AURA_MOD_STALKED = 68

local function preyOnTheWeakTick(event, aura, target)
    local victim = target:GetVictim()
    if victim and target:GetHealthPct() > victim:GetHealthPct() then
        if not target:HasAura(SPELL_ROGUE_PREY_ON_THE_WEAK_BUFF) then
            local bp = aura:GetSpellEffectCalcValue(SPELL_ROGUE_PREY_ON_THE_WEAK, 0)
            if bp ~= 0 then
                target:CastCustomSpell(target, SPELL_ROGUE_PREY_ON_THE_WEAK_BUFF, true, bp)
            end
        end
    else
        target:RemoveAura(SPELL_ROGUE_PREY_ON_THE_WEAK_BUFF)
    end
end

RegisterAuraEvent(SPELL_ROGUE_PREY_ON_THE_WEAK, 1, preyOnTheWeakTick)

local function overkillTick(event, aura, target)
    target:RemoveAura(SPELL_ROGUE_OVERKILL_BUFF)
end

local function masterOfSubtletyTick(event, aura, target)
    target:RemoveAura(SPELL_ROGUE_MASTER_OF_SUBTLETY_BUFF)
end

RegisterAuraEvent(SPELL_ROGUE_OVERKILL, 1, overkillTick)
RegisterAuraEvent(SPELL_ROGUE_MASTER_OF_SUBTLETY, 1, masterOfSubtletyTick)

local function honorAmongThievesApply(event, aura, target)
    local caster = aura:GetCaster()
    if caster then
        caster:CastSpell(nil, SPELL_ROGUE_HONOR_AMONG_THIEVES_2, true)
    end
end

RegisterAuraEvent(SPELL_ROGUE_HONOR_AMONG_THIEVES_PROC, 2, honorAmongThievesApply)

local function vanishApply(event, aura, target)
    target:RemoveAurasByType(SPELL_AURA_MOD_STALKED)
    if target:HasAura(SPELL_ROGUE_STEALTH) then
        return
    end
    if target:HasSpellCooldown(SPELL_ROGUE_STEALTH) then
        target:ResetSpellCooldown(SPELL_ROGUE_STEALTH)
    end
    target:CastSpell(nil, SPELL_ROGUE_STEALTH, true)
end

-- TDB spell_ranks chain 11327/11329/26888 (R1-R3) + (-11327)
-- all-ranks binding: all three ranks on the same rank-agnostic
-- handler (C++ uses only fixed ids: STALKED type 68, Stealth 1784).
RegisterAuraEvent(SPELL_ROGUE_VANISH, 2, vanishApply)
RegisterAuraEvent(SPELL_ROGUE_VANISH_R2, 2, vanishApply)
RegisterAuraEvent(SPELL_ROGUE_VANISH_R3, 2, vanishApply)

-- PORTED (tick 298, RegisterAuraEvent OnProc = 6):
--   spell_rog_cut_to_the_chase::HandleProc
--   (spell_rogue.cpp:196-233): aura 51664, EFFECT_0
--   SPELL_AURA_DUMMY. PreventDefaultAction (the true return);
--   refreshes the actor's Slice and Dice to its 5-combo-point
--   maximum: duration and max duration both become the spell-info
--   max (GetSpellMaxDuration, the SpellInfo::GetMaxDuration twin;
--   0 while Spell.dbc is unshipped falls back to the live aura's
--   GetMaxDuration, same DBC row). The C++ lookup is by family
--   flag, matching any SnD rank, so the aura is found via the new
--   player GetAuraOfRankedSpell (5171 first rank); a missing SnD
--   skips the refresh, like the C++ null-AuraEffect gate. DORMANT
--   until Spell.dbc ships the 51664 proc entry. Player surface
--   only: the talent aura lives on rogues; no npcbot leg in C++.
local function cutToTheChaseProc(event, aura, target, actor, procTarget, damage)
    local holder = actor or target
    if holder == nil then
        return true
    end
    local snd = holder:GetAuraOfRankedSpell(SPELL_ROGUE_SLICE_AND_DICE_R1)
    if snd == nil then
        return true
    end
    local countMax = snd:GetSpellMaxDuration()
    if countMax == 0 then
        countMax = snd:GetMaxDuration()
    end
    if countMax <= 0 then
        return true
    end
    snd:SetDuration(countMax)
    snd:SetMaxDuration(snd:GetDuration())
    return true
end

RegisterAuraEvent(SPELL_ROGUE_CUT_TO_THE_CHASE, 6, cutToTheChaseProc)

-- PORTED (tick 298, RegisterAuraEvent OnProc = 6; census row 244):
--   spell_rog_glyph_of_backstab::HandleProc
--   (spell_rogue.cpp:769-800): aura 56800, EFFECT_0
--   SPELL_AURA_DUMMY. PreventDefaultAction (the true return); the
--   actor casts the triggered leg (63975) on the proc target,
--   triggered (the aurEff overload). The 63975 SpellScript leg
--   stays out: the Go default leg owns it (spells.go:53830 player
--   + boss_ai.go:7952 creature) — a Lua ev5 leg would double-fire,
--   since finishSpellCast fires ev5 at spells.go:14735 on the same
--   cast. DORMANT until Spell.dbc ships the 56800 proc entry.
local function glyphOfBackstabProc(event, aura, target, actor, procTarget, damage)
    if actor == nil or procTarget == nil then
        return true
    end
    actor:CastSpell(procTarget, SPELL_ROGUE_GLYPH_OF_BACKSTAB_TRIGGER, true)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_GLYPH_OF_BACKSTAB, 6, glyphOfBackstabProc)


-- C++ spell_rog_deadly_brew_AuraScript::HandleProc
-- (spell_rogue.cpp:235-266): OnEffectProc, EFFECT_0 DUMMY.
-- PreventDefaultAction; the proc actor casts Crippling Poison 3409
-- on the proc target, triggered (aurEff args). DORMANT until
-- Spell.dbc ships the 51625 proc entry.
local function deadlyBrewProc(event, aura, target, actor, procTarget, damage)
    if actor == nil or procTarget == nil then
        return true
    end
    actor:CastSpell(procTarget, SPELL_ROGUE_CRIPPLING_POISON, true)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_DEADLY_BREW, 6, deadlyBrewProc)

-- C++ spell_rog_honor_among_thieves_AuraScript::HandleProc
-- (spell_rogue.cpp:1017-1067): OnEffectProc, EFFECT_0
-- PROC_TRIGGER_SPELL. CheckProc: the aura's caster must exist and
-- must lack 51699, else the proc is suppressed (Lua: return true =
-- PreventDefaultAction, which suppresses the default trigger leg).
-- Otherwise the aura holder casts the DBC EFFECT_0 trigger spell on
-- itself, triggered. Standing deviation: C++ passes the aura caster's
-- GUID as original caster; Lua has no twin, so the cast's caster is
-- the holder. DORMANT until Spell.dbc ships the proc entries.
local function honorAmongThievesProc(event, aura, target, actor, procTarget, damage)
    local caster = aura:GetCaster()
    if caster == nil or caster:HasAura(SPELL_ROGUE_HONOR_AMONG_THIEVES_2) then
        return true
    end
    if target == nil then
        return true
    end
    local triggerSpell = aura:GetTriggerSpell(0)
    if triggerSpell == 0 then
        return true
    end
    target:CastSpell(target, triggerSpell, true)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_HONOR_AMONG_THIEVES_R1, 6, honorAmongThievesProc)
RegisterAuraEvent(SPELL_ROGUE_HONOR_AMONG_THIEVES_R2, 6, honorAmongThievesProc)
RegisterAuraEvent(SPELL_ROGUE_HONOR_AMONG_THIEVES_R3, 6, honorAmongThievesProc)

-- C++ spell_rog_turn_the_tables_AuraScript::HandleProc
-- (spell_rogue.cpp:1138-1173): OnEffectProc, EFFECT_0
-- PROC_TRIGGER_SPELL. PreventDefaultAction; the aura's caster casts
-- the DBC EFFECT_0 trigger spell on nil, triggered. DORMANT until
-- Spell.dbc ships the 51627 proc entry.
local function turnTheTablesProc(event, aura, target, actor, procTarget, damage)
    local caster = aura:GetCaster()
    if caster == nil then
        return true
    end
    local triggerSpell = aura:GetTriggerSpell(0)
    if triggerSpell == 0 then
        return true
    end
    caster:CastSpell(nil, triggerSpell, true)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_TURN_THE_TABLES, 6, turnTheTablesProc)

-- C++ spell_rog_cheat_death::Absorb (spell_rogue.cpp:109-192):
-- 31228 EFFECT_0 SPELL_AURA_SCHOOL_ABSORB. The pool is unlimited
-- (DoEffectCalcAmount sets -1; absorption.go's unlimited set), so the
-- handler computes the absorb from the damage: on a lethal hit, with
-- the 31231 cooldown clear and the EFFECT_0 CalcValue chance roll
-- passed, the rogue casts 31231 on itself (triggered), writes the
-- 1-minute 31231 cooldown, and absorbs down to 10% of max health
-- (or all of the damage when already below 10%). A non-lethal hit,
-- a live cooldown, or a failed roll absorbs nothing (return 0). The
-- player leg is the live one (Load gates on TYPEID_PLAYER); the
-- npcbot creature leg shares the shape — one handler covers both,
-- the absorb hook passes the holder as target on either leg.
-- DORMANT until Spell.dbc ships the 31228 row (the chance reads 0
-- without it, like moonkin 69366).
local function cheatDeathAbsorb(event, aura, target, damage, absorbAmount)
    if target == nil then
        return 0
    end
    if damage < target:GetHealth() then
        return 0
    end
    if target:HasSpellCooldown(SPELL_ROGUE_CHEAT_DEATH_COOLDOWN) then
        return 0
    end
    local chance = aura:GetSpellEffectCalcValue(SPELL_ROGUE_CHEAT_DEATH, 0)
    if chance <= 0 or math.random(1, 100) > chance then
        return 0
    end
    target:CastSpell(target, SPELL_ROGUE_CHEAT_DEATH_COOLDOWN, true)
    target:AddSpellCooldown(SPELL_ROGUE_CHEAT_DEATH_COOLDOWN, 60000)
    local health10 = target:CountPctFromMaxHealth(10)
    if target:GetHealth() > health10 then
        return damage - target:GetHealth() + health10
    end
    return damage
end

RegisterAuraEvent(SPELL_ROGUE_CHEAT_DEATH, 9, cheatDeathAbsorb)

-- C++ spell_rog_nerves_of_steel_AuraScript::Absorb
-- (spell_rogue.cpp:492-501): 31130 EFFECT_0 SPELL_AURA_SCHOOL_ABSORB.
-- The pool is unlimited (DoEffectCalcAmount sets -1; absorption.go's
-- unlimited set), so the handler computes the absorb from the damage:
-- while the target is fleeing (UNIT_FLAG_FLEEING 0x00800000), or
-- stunned (UNIT_FLAG_STUNNED 0x00040000) AND carrying a stun-mechanic
-- aura (1<<MECHANIC_STUN = 4096), the hit absorbs absorbPct% of the
-- damage (EFFECT_0 CalcValue, DBC read, 0 absorbs nothing).
-- Otherwise absorbs nothing (return 0). No cooldown, no lethal gate.
-- C++ prices absorbPct with CalcValue(GetCaster()); Lua's
-- GetSpellEffectCalcValue is the no-caster overload — identical
-- unless the DBC row carries per-level scaling. DORMANT until
-- Spell.dbc ships the 31130 row (the pct reads 0 without it, like
-- moonkin 69366).
local UNIT_FIELD_FLAGS = 59
local UNIT_FLAG_STUNNED = 0x00040000
local UNIT_FLAG_FLEEING = 0x00800000
local MECHANIC_STUN_MASK = 4096

local function nervesOfSteelAbsorb(event, aura, target, damage, absorbAmount)
    if target == nil then
        return 0
    end
    if not target:HasFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_FLEEING)
        and not (target:HasFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_STUNNED)
            and target:HasAuraWithMechanic(MECHANIC_STUN_MASK)) then
        return 0
    end
    local pct = aura:GetSpellEffectCalcValue(SPELL_ROGUE_NERVES_OF_STEEL, 0)
    if pct <= 0 then
        return 0
    end
    return math.floor(damage * pct / 100)
end

RegisterAuraEvent(SPELL_ROGUE_NERVES_OF_STEEL, 9, nervesOfSteelAbsorb)

-- C++ spell_rog_quick_recovery_AuraScript::HandleProc
-- (spell_rogue.cpp:651-685): OnEffectProc, EFFECT_0 DUMMY.
-- PreventDefaultAction (the true return); the proc spell's power
-- cost (player GetSpellPowerCost, the CalcPowerCost twin) times the
-- effect amount pct is cast as Quick Recovery Energy 31663 on the
-- actor (the C++ nil-target self-cast), triggered, BP0 = the amount.
-- A proc with no event spell (melee/kill procs) or a zero amount
-- casts nothing. Player surface only: GetSpellPowerCost has no
-- creature twin, and C++ carries no npcbot leg here. DORMANT until
-- Spell.dbc ships the 31244 proc entry and the 31663 + proc-spell
-- cost rows.
local function quickRecoveryProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if actor == nil or actor:GetTypeId() ~= 4 then
        return true
    end
    if procEvent == nil then
        return true
    end
    local procSpellId = procEvent:GetSpellId()
    if procSpellId == nil or procSpellId == 0 then
        return true
    end
    local cost = actor:GetSpellPowerCost(procSpellId)
    local amount = math.floor(cost * aura:GetAmount() / 100)
    if amount <= 0 then
        return true
    end
    actor:CastCustomSpell(actor, SPELL_ROGUE_QUICK_RECOVERY_ENERGY, true, amount)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_QUICK_RECOVERY, 6, quickRecoveryProc)

-- C++ spell_rog_rupture_AuraScript::CalculateAmount
-- (spell_rogue.cpp:700-758): DoEffectCalcAmount, EFFECT_0
-- PERIODIC_DAMAGE. amount += AP * attackpowerPerCombo[cp], cp =
-- caster combo points clamped to 5, table {0, 0.015, 0.024, 0.03,
-- 0.03428571, 0.0375}; canBeRecalculated = false. The
-- AfterEffectApply REAPPLY-only leg zeroes the public BonusDuration
-- field, which Go already owns (RuptureBonusDurationMs, zeroed on
-- reapply by the generic aura-refresh path; the glyph legs advance
-- it) — no Lua twin. Player casters only: the C++ npcbot leg reads
-- creature combo points, which has no bridge, so a creature caster
-- gets no AP bonus. DORMANT until Spell.dbc ships the 1943 rows.
local RUPTURE_AP_PER_CP = { 0, 0.015, 0.024, 0.03, 0.03428571, 0.0375 }

local function ruptureCalcAmount(event, aura, target, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = aura:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    local cp = caster:GetComboPoints()
    if cp > 5 then
        cp = 5
    end
    local amount = aura:GetAmount(0)
    aura:SetAmount(amount + math.floor(caster:GetTotalAttackPowerValue(0) * RUPTURE_AP_PER_CP[cp + 1]), 0)
end

RegisterAuraEvent(SPELL_ROGUE_RUPTURE, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R2, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R3, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R4, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R5, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R6, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R7, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R8, 11, ruptureCalcAmount)
RegisterAuraEvent(SPELL_ROGUE_RUPTURE_R9, 11, ruptureCalcAmount)

-- C++ spell_rog_deadly_poison_SpellScript (spell_rogue.cpp:268-380):
-- Load gates player caster + a cast item. HandleBeforeHit reads the
-- hit unit's Deadly Poison stack count (any rank, PERIODIC_DAMAGE,
-- rogue family flags 0x10000/0x80000, cast by this rogue) on a
-- non-miss. HandleAfterHit, at 5 stacks, takes the OTHER weapon
-- (mainhand unless it is the cast item, then offhand) and casts each
-- of its combat-spell enchantments that is a rogue poison other than
-- Deadly Poison itself — positive spells on the player, negative on
-- the target — with the item as cast item. DELTAS: (a) the stack
-- read has no caster-GUID filter (GetAura is by spell id), so
-- another rogue's poison on the same target counts; (b) the
-- BeforeHit -> AfterHit handoff rides the spell object's per-cast
-- SetScriptValue slot (lua_spell.go; the same object serves both
-- hooks on the player path); a miss stores nothing, so the AfterHit
-- reads 0 and no-ops; (c) the other-weapon pick compares the cast
-- item's equipment slot (GetSlot) instead of item identity — the
-- item object exposes no GUID — so a mainhand cast item picks the
-- offhand. DORMANT until Spell.dbc ships the 2818 rows.
local function deadlyPoisonBeforeHit(event, spell, hitTarget, missInfo)
    if missInfo ~= 0 or hitTarget == nil then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 or spell:GetCastItem() == nil then
        return
    end
    local stacks = 0
    for _, rankId in ipairs({
        SPELL_ROGUE_DEADLY_POISON, SPELL_ROGUE_DEADLY_POISON_R2,
        SPELL_ROGUE_DEADLY_POISON_R3, SPELL_ROGUE_DEADLY_POISON_R4,
        SPELL_ROGUE_DEADLY_POISON_R5, SPELL_ROGUE_DEADLY_POISON_R6,
        SPELL_ROGUE_DEADLY_POISON_R7, SPELL_ROGUE_DEADLY_POISON_R8,
        SPELL_ROGUE_DEADLY_POISON_R9,
    }) do
        local aura = hitTarget:GetAura(rankId)
        if aura ~= nil then
            stacks = aura:GetStackAmount()
            break
        end
    end
    spell:SetScriptValue("deadlyPoisonStacks", stacks)
end

local function deadlyPoisonAfterHit(event, spell, hitTarget)
    if hitTarget == nil then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil or caster:GetTypeId() ~= 4 then
        return
    end
    local stacks = spell:GetScriptValue("deadlyPoisonStacks")
    if stacks == nil or stacks < 5 then
        return
    end
    local castItem = spell:GetCastItem()
    if castItem == nil then
        return
    end
    local item = caster:GetEquippedItemBySlot(EQUIPMENT_SLOT_MAINHAND)
    if castItem:GetSlot() == EQUIPMENT_SLOT_MAINHAND then
        item = caster:GetEquippedItemBySlot(EQUIPMENT_SLOT_OFFHAND)
    end
    if item == nil then
        return
    end
    for slot = 0, 6 do
        local enchantId = item:GetEnchantmentId(slot)
        if enchantId ~= nil and enchantId ~= 0 then
            for s = 0, 2 do
                local effect, enchantSpellId = GetSpellItemEnchantmentEffect(enchantId, s)
                if effect == ITEM_ENCHANTMENT_TYPE_COMBAT_SPELL
                    and enchantSpellId ~= 0
                    and GetSpellFamilyName(enchantSpellId) == SPELLFAMILY_ROGUE
                    and GetSpellDispelType(enchantSpellId) == DISPEL_POISON
                    and not (GetSpellFamilyFlags(enchantSpellId, 0) == 0x10000
                        and GetSpellFamilyFlags(enchantSpellId, 1) == 0x80000
                        and GetSpellFamilyFlags(enchantSpellId, 2) == 0) then
                    if IsPositiveSpell(enchantSpellId) then
                        caster:CastCustomSpell(caster, enchantSpellId, false, nil, nil, nil, item)
                    else
                        caster:CastCustomSpell(hitTarget, enchantSpellId, false, nil, nil, nil, item)
                    end
                end
            end
        end
    end
end

RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R2, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R3, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R4, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R5, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R6, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R7, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R8, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R9, 6, deadlyPoisonBeforeHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R2, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R3, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R4, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R5, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R6, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R7, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R8, 3, deadlyPoisonAfterHit)
RegisterSpellEvent(SPELL_ROGUE_DEADLY_POISON_R9, 3, deadlyPoisonAfterHit)

local SPELL_ROGUE_BLADE_FLURRY_R1 = 13877 -- spell_rogue.cpp:62
local SPELL_ROGUE_BLADE_FLURRY_R2 = 33735
local SPELL_ROGUE_BLADE_FLURRY_R3 = 51211
local SPELL_ROGUE_BLADE_FLURRY_R4 = 65956
local SPELL_ROGUE_BLADE_FLURRY_EXTRA_ATTACK = 22482 -- spell_rogue.cpp:38

-- C++ spell_rog_blade_flurry_AuraScript::CheckProc + HandleProc
-- (spell_rogue.cpp:77-92): DoCheckProc + OnEffectProc EFFECT_0
-- SPELL_AURA_MOD_MELEE_HASTE. CheckProc picks a nearby target via
-- SelectNearbyTarget(procTarget) (Unit.cpp:10811-10840: alive
-- unfriendly units in NOMINAL_MELEE_RANGE, neutrals count, minus
-- the victim and the exclude, minus non-LoS / totems / spirit
-- services / critters, uniform random, no attackable filter) and
-- vetoes when none; HandleProc calls PreventDefaultAction, which
-- rides the true return, then casts Blade Flurry Extra Attack
-- (22482) on the pick, triggered, BP0 = proc damage. The
-- player-surface SelectNearbyTarget bridge (lua_player.go) wraps
-- the Go twin in procs.go. Zero-damage guard is deliberate, the
-- sweepingStrikesProc precedent: the Lua surface cannot see
-- whether DamageInfo exists (damage arrives as a bare uint32), so
-- a 0-damage fully-absorbed hit's BP0-0 cast is skipped rather
-- than misfiring on no-damage procs. DORMANT until Spell.dbc
-- ships the proc entries.
local function bladeFlurryProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    -- SelectNearbyTarget is bridged on both surfaces
    -- (lua_player.go, lua_creature_events.go), so a creature
    -- holder (65956 on npc_toc_rogue) procs like C++.
    if target == nil or procTarget == nil then
        return true
    end
    if effectIndex ~= nil and effectIndex ~= 0 then
        return
    end
    if damage == nil or damage <= 0 then
        return true
    end
    local second = target:SelectNearbyTarget(procTarget)
    if second == nil then
        return true
    end
    target:CastCustomSpell(second, SPELL_ROGUE_BLADE_FLURRY_EXTRA_ATTACK, true, damage)
    return true
end

RegisterAuraEvent(SPELL_ROGUE_BLADE_FLURRY_R1, 6, bladeFlurryProc)
RegisterAuraEvent(SPELL_ROGUE_BLADE_FLURRY_R2, 6, bladeFlurryProc)
RegisterAuraEvent(SPELL_ROGUE_BLADE_FLURRY_R3, 6, bladeFlurryProc)
RegisterAuraEvent(SPELL_ROGUE_BLADE_FLURRY_R4, 6, bladeFlurryProc)
