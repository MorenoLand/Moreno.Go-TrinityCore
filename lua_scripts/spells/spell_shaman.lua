-- Shaman spell aura scripts -- Lua ports of the AuraScript arms in
-- src/server/scripts/Spells/spell_shaman.cpp.
--
-- PORTED (tick 199, RegisterAuraEvent OnApply = 2, OnPeriodic = 1):
--   spell_sha_earthbind_totem_AuraScript::Apply
--   (spell_shaman.cpp:499-507): EFFECT_0 SPELL_AURA_PERIODIC_TRIGGER_SPELL.
--   On apply, the totem's owner player (GetCharmerOrOwnerPlayerOrPlayerItself;
--   the totem's GetOwner twin, with the player-self leg) rolls the
--   Storm, Earth and Fire talent aura (51483, EFFECT_1, any rank)
--   amount; on success the totem self-casts Earthgrab 64695,
--   non-triggered.
--   spell_sha_earthbind_totem_AuraScript::HandleEffectPeriodic
--   (spell_shaman.cpp:476-492): same effect. Each tick the owner's
--   Storm, Earth and Fire dummy aura (SPELLFAMILY_SHAMAN 11, icon
--   2289, EFFECT_0) rolls its base amount; on success the aura
--   target self-casts Earthen Power 59566, triggered. No
--   PreventDefaultAction in C++, so the handler returns nothing and
--   the Go default trigger cast still fires.
--   The npcbot creator leg (spell_shaman.cpp:481-486) stays out —
--   no npcbot model in Go.
--
-- PORTED (tick 200, RegisterAuraEvent OnChangeAmount = 4):
--   spell_sha_maelstrom_weapon_AuraScript::HandleBonus
--   (spell_shaman.cpp:1570-1580): EFFECT_0 SPELL_AURA_ADD_PCT_MODIFIER,
--   AURA_EFFECT_HANDLE_CHANGE_AMOUNT — fires on stack changes, not on
--   apply, so it rides the tick-200 OnChangeAmount event, not OnApply.
--   At full stacks (5) the shaman rolls the T10 Enhancement 4P bonus
--   aura (70832, EFFECT_0) amount; on success it self-casts Maelstrom
--   Power (70831). The C++ cast passes the T10 aura effect as the
--   triggered-by-aura; Go has no such parameter, so the cast is plain.
--   GetSpellInfo()->StackAmount is 5 for every rank; GetSpellStackAmount
--   reads the same value from Spell.dbc and falls back to 5 when the
--   DBC row is unknown.
--
-- PORTED (tick 295, RegisterAuraEvent OnPeriodic = 1):
--   spell_sha_astral_shift_visual_dummy::PeriodicTick
--   (spell_shaman.cpp:276-292): EFFECT_0 PERIODIC_DUMMY. Each tick the
--   visual aura removes itself unless the target still carries a
--   stun, flee, or silence flag. No PreventDefaultAction in C++, so
--   the Go default tick still fires (no return). Caveat: the leg is
--   only as live as the Go UnitFlags mirror — if the engine never
--   sets the STUNNED/FLEEING/SILENCED bits on the player state, it
--   removes on the first tick.
--   spell_sha_mana_tide::PeriodicTick (spell_shaman.cpp:1634-1656):
--   EFFECT_0 PERIODIC_TRIGGER_SPELL. Each tick casts the effect's
--   DBC trigger spell (aura:GetTriggerSpell(0), 0-skip) on nil with
--   BP0 = the effect amount, triggered (CastSpellExtraArgs(aurEff)
--   sets TRIGGERED_FULL_MASK, SpellDefines.h:166). PreventDefaultAction
--   in C++ rides the return-true twin, suppressing the Go default
--   trigger cast.
--
-- PORTED (Go, census rows 248-250):
--   spell_sha_ancestral_awakening_proc::HandleDummy
--   (spell_shaman.cpp:169-180): EFFECT_0 DUMMY. Per hit unit the caster
--   casts 52752 triggered with BP0 = GetEffectValue(). The FilterTargets
--   arm (lowest-health-pct raid target only, when 2+ targets) is PORTED
--   below (ev7, 2026-11-20): the ev7 fire site is live on the triggered
--   path (spells.go:27789), and the filtered list is what the 52759
--   dummy arm iterates (:29078). The ancestral awakening aura proc arm
--   is PORTED below (ev6, census row 758).
--   spell_sha_astral_shift::Absorb (spell_shaman.cpp:224-231): the
--   SCHOOL_ABSORB leg for 51474, gated on the stun/fear/silence flags
--   (stun also needs a stun-mechanic aura); the CalculateAmount -1 pool
--   is modeled by never consuming it. The astral shift aura CheckProc
--   arm stays out.
--   spell_sha_bloodlust::ApplyDebuff (spell_shaman.cpp:313-319): the
--   AfterHit arm — each hit target gains Sated 57724, triggered (Go:
--   bloodlustAfterHit, spells.go:54037). The RemoveInvalidTargets arm
--   is PORTED below (ev7, 2026-11-20 shaman fold); the tick-295
--   "no Go hook" note is superseded by firePlayerSpellTargetSelects.
--   The heroism twin (32182 / Exhaustion 57723) is ported the same way.
--
-- PORTED (census rows 261-265, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_sha_mana_tide_totem_SpellScript::HandleDummy
--   (spell_shaman.cpp:1675-1695): EFFECT_0 DUMMY. Each mana-using hit
--   unit is energized by Mana Tide Totem (39609) with BP0 = the effect
--   value (6) percent of its max mana, plus the Glyph of Mana Tide
--   (55441) amount from the totem owner's aura. Non-triggered cast;
--   the original-caster leg has no Go model.
--
-- PORTED (census rows 266-270):
--   spell_sha_sentry_totem_AuraScript::AfterRemove
--   (spell_shaman.cpp:1791-1796): EFFECT_1 DUMMY, AURA_EFFECT_HANDLE_REAL.
--   On remove the player caster stops bind sight (Player::StopCastingBindSight,
--   Player.cpp:24605-24616): the bind-sight aura comes off the air totem
--   (GetTotem slot 3). The AfterApply leg (spell_shaman.cpp:1781-1788, cast
--   Bind Sight 6277 on the totem) is Go-ported in totems.go — a Lua OnApply
--   twin cannot work: the 6495 aura applies in the cast effect loop, before
--   the post-loop summon fills the air slot. On unsummon the handler no-ops
--   (slot already cleared) and the Go teardown in destroyTotemGUID removes
--   the bind sight instead.
--   spell_sha_spirit_hunt_AuraScript::HandleProc
--   (spell_shaman.cpp:1905-1919): EFFECT_0 DUMMY. On a damaging proc the pet
--   actor casts Spirit Hunt Heal (58879) on itself and on its owner, both
--   triggered with BP0 = pct of the damage by the effect amount. The
--   zero-damage gate is the C++ null/zero-damage early return; a missing
--   owner skips both casts. The handler returns true (PreventDefaultAction),
--   so the proc loop skips the default leg — the dummy effect has no DBC
--   trigger spell anyway.
--   spell_sha_totemic_mastery_AuraScript::HandleDummy
--   (spell_shaman.cpp:2048-2061): EFFECT_0 PERIODIC_TRIGGER_SPELL. Each tick
--   the handler checks all four totem slots; with any slot empty it returns
--   and the Go default trigger cast fires; with all four filled it casts
--   Totemic Mastery (38437) itself, triggered, and returns true to veto the
--   default — exactly one 38437 per tick either way. Correct under both DBC
--   readings of the 38443 trigger spell (38437, or none).
--   spell_sha_shamanistic_rage (30823) and spell_sha_tidal_force_dummy
--   (55198) are Go-ported in procs.go (AP-pct BP0 for 30824; one-stack drop
--   of 55166) — no Lua ev6 twin: ev6 carries no attack-power or
--   RemoveAuraFromStack bridge.
--
-- PORTED (Go, census rows 271-275):
--   spell_sha_t3_6p_bonus (28823, spell_shaman.cpp:2100-2128): EFFECT_0
--   DUMMY. On proc the actor casts the class-bonus spell on the proc
--   target by its class (28824 MP5 / 28825 spell power / 28826 attack
--   power / 28827 armor) — no Lua ev6 twin: ev6 carries no target class.
--   spell_sha_t8_elemental_4p_bonus (64928, spell_shaman.cpp:2177-2197)
--   and spell_sha_t9_elemental_4p_bonus (67228, spell_shaman.cpp:2226-2246):
--   EFFECT_0 DUMMY. On a damaging proc the actor casts Electrified
--   (64930) / Lava Burst Bonus Damage (71824) on the proc target with
--   BP0 = pct of the damage by the effect amount, divided by the
--   triggered spell's max ticks — no Lua ev6 twin: ev6 carries the
--   damage but no max-ticks bridge.
--   spell_sha_t10_elemental_4p_bonus (70817, spell_shaman.cpp:2275-2295):
--   EFFECT_0 DUMMY. The caster's Flame Shock on the proc target gains
--   the effect amount in seconds on its remaining duration, max duration
--   growing past the old max — no Lua ev6 twin: Lua GetAuraEffect
--   returns an amount, not a mutable aura, and has no family-flag lookup.
--   spell_sha_t10_restoration_4p_bonus (70808, spell_shaman.cpp:2320-2342):
--   EFFECT_0 DUMMY. On a heal proc the actor casts Chained Heal (70809)
--   on the proc target with BP0 = pct of the heal by the effect amount,
--   divided by the triggered spell's max ticks — no Lua ev6 twin: ev6
--   carries no heal amounts.
--
-- CLOSED (tick 295 census, all 50 loader classes, minus rows 266-275
--   ported above): the remaining stay-outs — proc arms (ancestral
--   awakening, earth shield, earthliving, flametongue, frozen power,
--   glyphs, imp water shield, lightning overload/shield, nature
--   guardian, static shock, windfury),
--   absorb/calc arms (shadow ward twin, rend twin), SpellScript-only
--   (chain heal, cleansing pulse, earthen power,
--   healing/mana spring totem, lava lash, stoneclaw,
--   thunderstorm). Fire nova (both arms), the heroism filter, and the
--   t3 8p self-remove are PORTED below (2026-11-20 shaman fold);
--   the tick-295 stay-outs for them are superseded.
--   Astral shift aura is proc, not the visual dummy above; the 51474
--   absorb leg is Go-ported above.
--
-- PORTED (census rows 758-789, RegisterAuraEvent OnProc = 6,
--   RegisterSpellEvent OnEffectHitTarget = 5): supersedes the tick-295
--   closure for ancestral awakening, earth shield, earthliving,
--   frozen power, lightning shield, healing stream totem, mana
--   spring totem, imp water shield, lightning overload (LB leg
--   only), nature guardian, and static shock (re-verified against
--   the current runtime):
--   spell_sha_earth_shield::HandleProc (spell_shaman.cpp:437-447):
--   EFFECT_0 DUMMY, rank 1 (974) only. On proc the holder self-casts
--   Earth Shield Heal (379), triggered, BP0 = the effect amount.
--   EFFECT_1 (the +healing bonus, MOD_HEALING_PCT 118) is not a
--   proc-trigger aura type, so the hook fires once per proc.
--   spell_sha_lightning_shield::HandleProc (spell_shaman.cpp:1531-1537):
--   EFFECT_0 PROC_TRIGGER_SPELL, rank 1 (324) only — 26364 is the
--   damage chain's first rank, not the aura. On proc the attacker casts
--   the rank-matched damage spell (aura:GetSpellWithRank(26364)) on the
--   holder, triggered.
--   spell_sha_ancestral_awakening::HandleProc
--   (spell_shaman.cpp:105-143, census row 758): EFFECT_0 DUMMY.
--   PreventDefaultAction (the true return); a nil/zero heal returns;
--   the actor casts the dummy 52759 on itself (the C++ nil-target
--   cast), triggered, BP0 = pct of the heal by the effect amount.
--   Direct heals only (no periodic-heal proc path forwards a heal
--   to ev6); the 52759 lowest-health-only FilterTargets arm is
--   unmodeled on the player path (pre-existing Go deviation,
--   inherited); the creature path has no 52759 dummy twin. The
--   tick-295 stay-out ("ev6 forwards damage only") is superseded:
--   fireAuraProc passes procEvent with GetHeal (lua_aura.go:1273).
--   DORMANT until Spell.dbc ships the 51556 proc entry and the
--   52759/52752 rows.
--   spell_sha_healing_stream_totem::HandleDummy
--   (spell_shaman.cpp:1056-1085): all 9 ranks, EFFECT_0 DUMMY. Each hit
--   unit is healed by 52042 with BP0 = the effect value, raised by the
--   owner's Restorative Totems dummy (icon 338, EFFECT_1) and Glyph of
--   Healing Stream Totem (55456) amounts; the totem-owner leg rides
--   caster:GetOwner(), the GetAffectingPlayer twin.
--   spell_sha_mana_spring_totem::HandleDummy
--   (spell_shaman.cpp:1610-1619): all 8 ranks, EFFECT_0 DUMMY. Each
--   mana-using hit unit is energized by 52032 with BP0 = the effect
--   value. Both totem ports follow the mana-tide-totem ev5 precedent
--   (totem caster = creature path); the original-caster legs have no Go
--   model. Rank 2+ of the shield auras need spell_script_names /
--   spell_ranks data (not in-tree) to resolve.
--   spell_sha_earthliving_weapon::CheckProc
--   (spell_shaman.cpp:581-591, census row 762): DoCheckProc ONLY. Base
--   20% chance, plus the Blessing of the Eternals EFFECT_1 amount when
--   the proc target is below 35% health. The ev6 inverted veto expresses
--   CheckProc: return true when the gate fails, nil when it passes so
--   the DBC default trigger leg fires. PORTED below (ev6, this tick);
--   the tick-295 stay-out ("GetCastItem / attack-type mask") is
--   superseded — CheckProc never touches either.
--   spell_sha_frozen_power::HandleProc (spell_shaman.cpp:867-884,
--   census row 766): EFFECT_1 DUMMY. PreventDefaultAction (the true
--   return); roll the EFFECT_1 amount; the caster must be at least
--   Freeze's EFFECT_0 CalcValue away from the proc target, else no
--   cast; otherwise the caster casts Freeze (63685) on the proc target,
--   triggered. PORTED below (ev6, this tick); the tick-295 stay-out
--   ("no bridge reads another spell's effect value") is superseded by
--   aura:GetSpellEffectCalcValue (lua_aura.go:471).
--
-- STAY OUT (census rows 758-789, verified against the current runtime):
--   758 ancestral_awakening aura arm: PORTED below (ev6, this tick);
--   the tick-295 stay-out is superseded by the procEvent GetHeal
--   bridge. The 52759 proc arm is Go-ported (spells.go:28452,
--   53025); FilterTargets has no player-path hook (runtime.go,
--   OnObjectAreaTargetSelect).
--   759 astral_shift_aura — DoCheckProc only; ev6 carries no event
--   spell info / mechanic mask, and Lua has no CheckProc hook.
--   760 chain_heal — GetHitHeal/SetHitHeal have no Go model
--   (runtime.go); the Riptide leg needs the family-flag GetAuraEffect
--   overload (unbridged). (The old "player path fires no ev5" note
--   was wrong — the player path fires ev5 per effect/target.)
--   762 earthliving_weapon — PORTED below (ev6, census row 762, this
--   tick); the tick-295 stay-out ("GetCastItem / attack-type mask") is
--   superseded: CheckProc (spell_shaman.cpp:581-591) never touches
--   either — base 20% + Blessing of the Eternals EFFECT_1 when the
--   proc target is below 35% health, expressed as the ev6 inverted
--   veto.
--   763 fire_nova — CheckCast PORTED ev8 (fireNovaCheckCast, this file)
--   and HandleDummy PORTED ev5 (fireNovaDummy, 2026-11-20 shaman fold):
--   the rank-matched triggered nova rides an entry-keyed TDB rank table
--   (1535 + 8349 chains); the tick-295 stay-out ("spell-side
--   GetSpellWithRank; player-cast ev5 gap") is superseded on both counts.
--   764 flame_shock — PORTED below (mode 5, R1 Lava Flows only);
--   the tick-295 stay-out is superseded: mode 5 + explicit-rank
--   GetSpellWithRank are live, and the 64694 chain resolves through
--   TDB spell_ranks (64694 r1, 65263 r2, 65264 r3). The Lava Flows
--   rank itself cannot come from the rank bridges — 51480 carries
--   no spell_ranks row, so GetSpellWithRank with no rank reads 0 —
--   so the port gates on the exact R1 aura (51480,
--   spell_shaman.cpp:54) and passes rank 1 explicitly. R2/R3 stay
--   out: their spell ids are not named anywhere in-tree (no 51481
--   / 51482 as spells in C++, Go, or either TDB dump), and no rank
--   map is guessed. Do NOT add a second 8050-chain registration:
--   one handler already covers all 9 ranks.
--   765 flametongue_weapon — CheckProc needs GetCastItem + proc type
--   mask; HandleProc needs attack time / spellpower / aura-modifier
--   math and SetCastItem, all unbridged.
--   766 frozen_power — PORTED below (ev6, census row 766, this tick);
--   the tick-295 stay-out ("no bridge reads another spell's effect
--   value") is superseded by aura:GetSpellEffectCalcValue
--   (lua_aura.go:471), which reads Freeze's EFFECT_0 CalcValue.
--   776 imp_water_shield — PORTED below (ev6, census row 776, this
--   tick); the tick-295 stay-out ("family-flag GetAuraEffect overload")
--   is superseded by GetAuraEffectSpellIdByFamily + GetAura /
--   GetTriggerSpell (lua_player.go:3294, lua_aura.go:442). The
--   trigger-spell scan is DBC-dependent (MUST-VERIFY: exactly one
--   Water Shield effect per rank carries a nonzero TriggerSpell).
--   777 lightning_overload — PORTED below (ev6, census row 777, this
--   tick, Lightning Bolt leg only); the tick-295 stay-out ("family
--   flags and ChainTarget, neither forwarded") is superseded for the
--   LB leg by procEvent:GetSpellFamilyFlags + explicit-rank
--   GetSpellWithRank. The Chain Lightning leg is vetoed without
--   casting: per-rank ChainTarget is unverifiable in-tree (no
--   Spell.dbc, no Lua accessor), so the C++-comment divisor 3
--   (spell_shaman.cpp:1231-1233) is NOT trusted for every rank.
--   787 nature_guardian — PORTED below (ev6, census row 787, this
--   tick); the tick-295 stay-out ("no effect-index arg, EFFECT_1
--   double-fire") is superseded: ev6 forwards effectIndex
--   (lua_aura.go:1297-1301) and the handler returns nil off EFFECT_0,
--   so the EFFECT_1 call is a no-op. Rank 1 only (30881); 30882 is
--   the twilight-egg NPC entry, not a rank.
--   788 static_shock — PORTED below (ev6, census row 788, this tick);
--   the tick-295 stay-out ("family-flag GetAuraEffect overload and
--   DropCharge, neither bridged") is superseded by
--   GetAuraEffectSpellIdByFamily (lua_player.go:3294) and aura
--   DropCharge (lua_aura.go:879).
--   789 thunderstorm — STAYS OUT: ev5 does fire on the player path
--   (spells.go:14892), but the player path threads no
--   PreventHitDefaultEffect record (lua_spell.go:846-856) and the
--   knock-back default never consults one, so the glyph veto would be
--   a no-op handler. (The old "hook never fires for player casts"
--   half-sentence was wrong.)
--   Census go_hit/lua_hit for rows 760/761/763/764/765/776/778 are
--   phantoms (no real engine/Lua hits for 1064/974/1535/8050/10400/
--   16180/26364); the census hooks for 759, 767-775, and 779-786 list
--   arms the C++ classes never register.
--
-- BRIDGE CORRECTIONS found this tick: (1) ev6 has a creature-side fire
--   site (boss_ai.go:10894, the creature proc loop twin) — the
--   runtime.go "session-side only" line is stale. (2) aura:GetSpellWithRank
--   is live (lua_aura.go:421) and keys off the aura's own rank.

local SPELL_SHAMAN_EARTHBIND_TOTEM = 6474 -- spell_shaman.cpp:460 (class spell_sha_earthbind_totem)
local SPELL_SHAMAN_STORM_EARTH_AND_FIRE = 51483 -- spell_shaman.cpp:62
local SPELL_SHAMAN_TOTEM_EARTHBIND_EARTHGRAB = 64695 -- spell_shaman.cpp:63
local SPELL_SHAMAN_TOTEM_EARTHEN_POWER = 59566 -- spell_shaman.cpp:65
local SPELL_SHAMAN_MAELSTROM_WEAPON = 53817 -- spell_shaman.cpp:1550 (class spell_sha_maelstrom_weapon)
local SPELL_SHAMAN_MAELSTROM_POWER = 70831 -- spell_shaman.cpp:92
local SPELL_SHAMAN_T10_ENHANCEMENT_4P_BONUS = 70832 -- spell_shaman.cpp:93
local SPELL_SHAMAN_MANA_TIDE_TOTEM_SPELL = 39610 -- spell_shaman.cpp:1660 (class spell_sha_mana_tide_totem)
local SPELL_SHAMAN_MANA_TIDE_TOTEM = 39609 -- spell_shaman.cpp:58
local SPELL_SHAMAN_GLYPH_OF_MANA_TIDE = 55441 -- spell_shaman.cpp:49
local POWER_MANA = 0 -- Powers::POWER_MANA (Powers.h)
local MAELSTROM_WEAPON_MAX_STACKS = 5 -- spell_shaman.cpp:1572 (GetSpellInfo()->StackAmount)
local SPELLFAMILY_SHAMAN = 11 -- spells.go:36322
local SHAMAN_ICON_ID_STORM_EARTH_AND_FIRE = 2289 -- spell_shaman.cpp:484 (dummy icon)

local function getOwnerPlayer(unit)
    if unit == nil then
        return nil
    end
    local owner = unit:GetOwner()
    if owner ~= nil then
        return owner
    end
    if unit:GetObjectType() == "Player" then
        return unit
    end
    return nil
end

local function earthbindApply(event, aura, target)
    local caster = aura:GetCaster()
    if caster == nil then
        return
    end
    local owner = getOwnerPlayer(caster)
    if owner == nil then
        return
    end
    local amount = owner:GetAuraEffectOfRankedSpell(SPELL_SHAMAN_STORM_EARTH_AND_FIRE, 1)
    if amount == nil then
        return
    end
    if math.random(0, 99) < amount then
        caster:CastSpell(caster, SPELL_SHAMAN_TOTEM_EARTHBIND_EARTHGRAB, false)
    end
end

local function earthbindPeriodic(event, aura, target)
    local caster = aura:GetCaster()
    if caster == nil then
        return
    end
    local owner = getOwnerPlayer(caster)
    if owner == nil then
        return
    end
    local amount = owner:GetDummyAuraEffect(SPELLFAMILY_SHAMAN, SHAMAN_ICON_ID_STORM_EARTH_AND_FIRE, 0)
    if amount == nil then
        return
    end
    if math.random(0, 99) < amount then
        target:CastSpell(target, SPELL_SHAMAN_TOTEM_EARTHEN_POWER, true)
    end
end

-- C++ spell_sha_earthen_power::FilterTargets (spell_shaman.cpp:540-565):
-- OnObjectAreaTargetSelect, EFFECT_0 TARGET_UNIT_SRC_AREA_ALLY — drop every
-- area ally without a snare-mechanic aura (EarthenPowerTargetSelector:
-- remove_if !ToUnit or !HasAuraWithMechanic(1 << MECHANIC_SNARE)).
-- The totem's triggered cast rides the creature-cast path (boss_ai.go:3218),
-- so ev7 fires; the filter only removes targets, so it cannot double-fire.
-- DORMANT until Spell.dbc ships the 59566 record.
local MECHANIC_SNARE_MASK = 2048 -- 1 << MECHANIC_SNARE (11), SharedDefines.h:1368
local function earthenPowerFilter(event, spell, effectIndex, targets)
    if effectIndex ~= 0 then
        return
    end
    for _, target in ipairs(targets:GetTargets()) do
        if target == nil or not target:HasAuraWithMechanic(MECHANIC_SNARE_MASK) then
            targets:Remove(target)
        end
    end
end
RegisterSpellEvent(SPELL_SHAMAN_TOTEM_EARTHEN_POWER, 7, earthenPowerFilter)

local function maelstromWeaponChangeAmount(event, aura, target)
    local maxStacks = aura:GetSpellStackAmount(SPELL_SHAMAN_MAELSTROM_WEAPON)
    if maxStacks == 0 then
        maxStacks = MAELSTROM_WEAPON_MAX_STACKS
    end
    if aura:GetStackAmount() < maxStacks then
        return
    end
    -- C++ GetUnitOwner() is the aura owner = the hook target (self-buff).
    local amount = target:GetAuraEffect(SPELL_SHAMAN_T10_ENHANCEMENT_4P_BONUS, 0)
    if amount == nil then
        return
    end
    if math.random(0, 99) < amount then
        target:CastSpell(nil, SPELL_SHAMAN_MAELSTROM_POWER)
    end
end

RegisterAuraEvent(SPELL_SHAMAN_EARTHBIND_TOTEM, 2, earthbindApply)
RegisterAuraEvent(SPELL_SHAMAN_EARTHBIND_TOTEM, 1, earthbindPeriodic)
RegisterAuraEvent(SPELL_SHAMAN_MAELSTROM_WEAPON, 4, maelstromWeaponChangeAmount)

local SPELL_SHAMAN_ASTRAL_SHIFT_VISUAL_DUMMY = 52179 -- spell_shaman.cpp:276 (class spell_sha_astral_shift_visual_dummy)
local SPELL_SHAMAN_MANA_TIDE = 16191 -- spell_shaman.cpp:1634 (class spell_sha_mana_tide)
local UNIT_FIELD_FLAGS = 59 -- UpdateFields.h:117 (lua_player.go HasFlag twin)
local UNIT_FLAG_SILENCED = 0x2000 -- UnitDefines.h:137
local UNIT_FLAG_STUNNED = 0x40000 -- UnitDefines.h:142
local UNIT_FLAG_FLEEING = 0x800000 -- UnitDefines.h:147

local function astralShiftVisualDummyTick(event, aura, target)
    if not target:HasFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_STUNNED + UNIT_FLAG_FLEEING + UNIT_FLAG_SILENCED) then
        aura:Remove()
    end
end

RegisterAuraEvent(SPELL_SHAMAN_ASTRAL_SHIFT_VISUAL_DUMMY, 1, astralShiftVisualDummyTick)

local function manaTideTick(event, aura, target)
    local trigger = aura:GetTriggerSpell(0)
    if trigger == 0 then
        return true
    end
    target:CastCustomSpell(nil, trigger, true, aura:GetAmount(0))
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_MANA_TIDE, 1, manaTideTick)

-- C++ spell_sha_mana_tide_totem_SpellScript::HandleDummy
-- (spell_shaman.cpp:1675-1695): EFFECT_0 OnEffectHitTarget — each
-- mana-using hit unit is energized by Mana Tide Totem (39609) with
-- BP0 = the effect value (6) percent of its max mana, plus the
-- Glyph of Mana Tide (55441) dummy amount from the totem owner's
-- aura. The C++ cast is non-triggered (plain CastSpellExtraArgs
-- carrying only the original-caster GUID and BP0); the
-- original-caster leg has no Go model. DORMANT until Spell.dbc
-- ships the 39610 and 39609 rows.
local function manaTideTotemHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 or hitTarget == nil then
        return
    end
    if hitTarget:GetPowerType() ~= POWER_MANA then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local effValue = spell:GetEffectValue(0)
    if effValue <= 0 then
        return
    end
    local owner = caster:GetOwner()
    if owner ~= nil then
        local glyph = owner:GetAuraEffect(SPELL_SHAMAN_GLYPH_OF_MANA_TIDE, 0)
        if glyph ~= nil then
            effValue = effValue + glyph
        end
    end
    local bp0 = math.floor(hitTarget:GetMaxPower(POWER_MANA) * effValue / 100)
    caster:CastCustomSpell(hitTarget, SPELL_SHAMAN_MANA_TIDE_TOTEM, false, bp0)
end

RegisterSpellEvent(SPELL_SHAMAN_MANA_TIDE_TOTEM_SPELL, 5, manaTideTotemHit)

local SPELL_SHAMAN_SENTRY_TOTEM = 6495 -- spell_shaman.cpp:1767 (class spell_sha_sentry_totem)
local SPELL_SHAMAN_SPIRIT_HUNT = 58877 -- spell_shaman.cpp:1886 (class spell_sha_spirit_hunt)
local SPELL_SHAMAN_SPIRIT_HUNT_HEAL = 58879 -- spell_shaman.cpp:79
local SPELL_SHAMAN_TOTEMIC_MASTERY_AURA = 38443 -- spell_shaman.cpp:2036 (class spell_sha_totemic_mastery)
local SPELL_SHAMAN_TOTEMIC_MASTERY = 38437 -- spell_shaman.cpp:67
local SPELL_AURA_BIND_SIGHT = 1 -- SpellAuraDefines.h:81 (spells.go:644)
-- Totem slots are 0..3 Fire/Earth/Water/Air (totems.go:18-21); C++
-- SUMMON_SLOT_TOTEM_FIRE..AIR are 1..4 (PET is 0).
local TOTEM_SLOT_FIRE = 0
local TOTEM_SLOT_AIR = 3

-- C++ spell_sha_sentry_totem_AuraScript::AfterRemove
-- (spell_shaman.cpp:1791-1796): EFFECT_1 DUMMY, AURA_EFFECT_HANDLE_REAL.
-- The player caster stops bind sight, so the bind-sight aura comes off the
-- air totem. On unsummon the slot is already cleared and the handler no-ops;
-- the Go teardown in destroyTotemGUID owns that path. DORMANT until
-- Spell.dbc ships the 6495 row.
local function sentryTotemRemove(event, aura, target)
    local caster = aura:GetCaster()
    if caster == nil or caster:GetObjectType() ~= "Player" then
        return
    end
    local totem = caster:GetTotem(TOTEM_SLOT_AIR)
    if totem == nil then
        return
    end
    totem:RemoveAurasByType(SPELL_AURA_BIND_SIGHT)
end

RegisterAuraEvent(SPELL_SHAMAN_SENTRY_TOTEM, 3, sentryTotemRemove)

-- C++ spell_sha_spirit_hunt_AuraScript::HandleProc
-- (spell_shaman.cpp:1905-1919): EFFECT_0 DUMMY. On a damaging proc the pet
-- actor casts Spirit Hunt Heal (58879) on itself and on its owner, both
-- triggered with BP0 = pct of the damage by the effect amount. The
-- zero-damage gate is the C++ null/zero-damage early return; a missing
-- owner skips both casts. Returns true (PreventDefaultAction) so the proc
-- loop skips the default leg. DORMANT until Spell.dbc ships the 58877 proc
-- entry; the pet melee proc path carries the damage, the pet spell path
-- does not (pre-existing engine gap).
local function spiritHuntProc(event, aura, target, actor, procTarget, damage)
    if damage == nil or damage == 0 or actor == nil then
        return
    end
    local owner = actor:GetOwner()
    if owner == nil then
        return
    end
    local bp0 = math.floor(damage * aura:GetAmount(0) / 100)
    actor:CastCustomSpell(actor, SPELL_SHAMAN_SPIRIT_HUNT_HEAL, true, bp0)
    actor:CastCustomSpell(owner, SPELL_SHAMAN_SPIRIT_HUNT_HEAL, true, bp0)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_SPIRIT_HUNT, 6, spiritHuntProc)

-- C++ spell_sha_totemic_mastery_AuraScript::HandleDummy
-- (spell_shaman.cpp:2048-2061): EFFECT_0 PERIODIC_TRIGGER_SPELL. Each tick
-- the handler checks all four totem slots; with any slot empty it returns
-- and the Go default trigger cast fires; with all four filled it casts
-- Totemic Mastery (38437) itself, triggered, and returns true to veto the
-- default. DORMANT until Spell.dbc ships the 38443 row.
local function totemicMasteryPeriodic(event, aura, target)
    if target == nil or target:GetObjectType() ~= "Player" then
        return
    end
    for slot = TOTEM_SLOT_FIRE, TOTEM_SLOT_AIR do
        if target:GetTotem(slot) == nil then
            return
        end
    end
    target:CastSpell(target, SPELL_SHAMAN_TOTEMIC_MASTERY, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_TOTEMIC_MASTERY_AURA, 1, totemicMasteryPeriodic)

local SPELL_SHAMAN_EARTH_SHIELD_HEAL = 379 -- spell_shaman.cpp:42
local SPELL_SHAMAN_EARTH_SHIELD = 974 -- spell_shaman.cpp:422 (class spell_sha_earth_shield)
local SPELL_SHAMAN_EARTH_SHIELD_R2 = 32593 -- spell_ranks (974, 32593, 2)
local SPELL_SHAMAN_EARTH_SHIELD_R3 = 32594 -- spell_ranks (974, 32594, 3)
local SPELL_SHAMAN_EARTH_SHIELD_R4 = 49283 -- spell_ranks (974, 49283, 4)
local SPELL_SHAMAN_EARTH_SHIELD_R5 = 49284 -- spell_ranks (974, 49284, 5)
local SPELL_SHAMAN_LIGHTNING_SHIELD = 324 -- spell_shaman.cpp:1507 (class spell_sha_lightning_shield)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R2 = 325 -- spell_ranks (324, 325, 2)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R3 = 905 -- spell_ranks (324, 905, 3)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R4 = 945 -- spell_ranks (324, 945, 4)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R5 = 8134 -- spell_ranks (324, 8134, 5)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R6 = 10431 -- spell_ranks (324, 10431, 6)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R7 = 10432 -- spell_ranks (324, 10432, 7)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R8 = 25469 -- spell_ranks (324, 25469, 8)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R9 = 25472 -- spell_ranks (324, 25472, 9)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R10 = 49280 -- spell_ranks (324, 49280, 10)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R11 = 49281 -- spell_ranks (324, 49281, 11)
local SPELL_SHAMAN_LIGHTNING_SHIELD_R1 = 26364 -- spell_shaman.cpp:58 (damage chain first rank)
local SPELL_SHAMAN_TOTEM_HEALING_STREAM_HEAL = 52042 -- spell_shaman.cpp:66
local SPELL_SHAMAN_GLYPH_OF_HEALING_STREAM_TOTEM = 55456 -- spell_shaman.cpp:50
local SPELL_SHAMAN_MANA_SPRING_TOTEM_ENERGIZE = 52032 -- spell_shaman.cpp:59
local SHAMAN_ICON_ID_RESTORATIVE_TOTEMS = 338 -- spell_shaman.cpp:99
local SPELL_SHAMAN_HEALING_STREAM_TOTEM_SPELLS = { 52041, 52046, 52047, 52048, 52049, 52050, 58759, 58760, 58761 } -- spell_shaman.cpp:1042
local SPELL_SHAMAN_MANA_SPRING_TOTEM_SPELLS = { 52031, 52033, 52034, 52035, 52036, 58778, 58779, 58780 } -- spell_shaman.cpp:1595

-- C++ spell_sha_earth_shield_AuraScript::HandleProc
-- (spell_shaman.cpp:437-447): EFFECT_0 DUMMY. On proc the holder
-- self-casts Earth Shield Heal (379), triggered, with BP0 = the effect
-- amount; the OriginalCaster leg (GetCasterGUID) has no Go model.
-- Returns true (PreventDefaultAction). DORMANT until Spell.dbc ships
-- the 974 aura + proc records. R2-R5 registered 2026-11-19 (TDB
-- spell_ranks chain + (-974) all-ranks binding; handler rank-agnostic,
-- BP0 = the aura EFFECT_0 amount). EFFECT_0 guard below is the
-- AuraEffectProcFn registration twin (ev6 fires per eligible effect).
local function earthShieldProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= nil and effectIndex ~= 0 then
        return
    end
    if target == nil then
        return true
    end
    local amount = aura:GetAmount(0)
    if amount == nil or amount == 0 then
        return true
    end
    target:CastCustomSpell(target, SPELL_SHAMAN_EARTH_SHIELD_HEAL, true, amount)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_EARTH_SHIELD, 6, earthShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTH_SHIELD_R2, 6, earthShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTH_SHIELD_R3, 6, earthShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTH_SHIELD_R4, 6, earthShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTH_SHIELD_R5, 6, earthShieldProc)

local SPELL_SHAMAN_GLYPH_OF_EARTH_SHIELD = 63279 -- spell_shaman.cpp:898 (class spell_sha_glyph_of_earth_shield)

-- C++ spell_sha_glyph_of_earth_shield_AuraScript::HandleProc
-- (spell_shaman.cpp:911-926): EFFECT_0 DUMMY, OnEffectProc.
-- PreventDefaultAction (the true return); the proc target's Earth
-- Shield aura effect (the triggering Earth Shield rank, caster =
-- the proc actor) gains the glyph aura's EFFECT_0 amount percent.
-- The caster-GUID match has no Go model (GetAura is keyed by spell
-- id only) — exact in practice, Earth Shield is exclusive per
-- target. The rank-1 fallback covers an event spell that reads as
-- the heal spell rather than the aura. DORMANT until Spell.dbc ships
-- the 63279 proc entry.
local function glyphOfEarthShieldProc(event, aura, target, actor, procTarget, damage, procEvent)
    if procTarget == nil or aura == nil then
        return true
    end
    local pct = aura:GetAmount(0)
    if pct == nil or pct == 0 then
        return true
    end
    local earthShieldId = 0
    if procEvent ~= nil then
        earthShieldId = procEvent:GetSpellId()
    end
    local earthShield = nil
    if earthShieldId ~= nil and earthShieldId ~= 0 then
        earthShield = procTarget:GetAura(earthShieldId)
    end
    if earthShield == nil then
        earthShield = procTarget:GetAura(SPELL_SHAMAN_EARTH_SHIELD)
    end
    if earthShield == nil then
        return true
    end
    local amount = earthShield:GetAmount(0)
    if amount == nil then
        return true
    end
    earthShield:SetAmount(math.floor(amount * (100 + pct) / 100))
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_GLYPH_OF_EARTH_SHIELD, 6, glyphOfEarthShieldProc)

local SPELL_SHAMAN_EARTHLIVING_WEAPON = 51940 -- spell_shaman.cpp:567 (class spell_sha_earthliving_weapon)
local SPELL_SHAMAN_EARTHLIVING_WEAPON_R2 = 51989 -- spell_ranks (51940, 51989, 2)
local SPELL_SHAMAN_EARTHLIVING_WEAPON_R3 = 52004 -- spell_ranks (51940, 52004, 3)
local SPELL_SHAMAN_EARTHLIVING_WEAPON_R4 = 52005 -- spell_ranks (51940, 52005, 4)
local SPELL_SHAMAN_EARTHLIVING_WEAPON_R5 = 52007 -- spell_ranks (51940, 52007, 5)
local SPELL_SHAMAN_EARTHLIVING_WEAPON_R6 = 52008 -- spell_ranks (51940, 52008, 6)
local SPELL_SHAMAN_BLESSING_OF_THE_ETERNALS_R1 = 51554 -- spell_shaman.cpp:94
local EARTHLIVING_WEAPON_BASE_CHANCE = 20 -- spell_shaman.cpp:582

-- C++ spell_sha_earthliving_weapon_AuraScript::CheckProc
-- (spell_shaman.cpp:581-591): DoCheckProc ONLY. Base 20% chance, plus
-- the Blessing of the Eternals EFFECT_1 amount when the proc target is
-- below 35% health (AURA_STATE_HEALTHLESS_35_PERCENT is purely
-- health-derived, Unit.cpp:468, so GetHealthPct() < 35 is the twin;
-- there is no HasAuraState bridge). The ranked lookup is caster-gated
-- to the actor (spell_shaman.cpp:585 passes caster->GetGUID()). The ev6 inverted veto expresses
-- CheckProc: return true (PreventDefaultAction) when the gate FAILS,
-- nil when it passes so the DBC default trigger leg fires.
-- DORMANT until Spell.dbc ships the 51940 proc entry (and the 51554
-- row for the bonus leg; without it the chance stays 20). TDB
-- spell_script_names carries the (-51940) all-ranks binding, so R2-R6
-- (51989/52004/52005/52007/52008, spell_ranks verified 2026-11-19)
-- register the same rank-agnostic handler (CheckProc is rank-free:
-- the 20 base + Blessing bonus read no rank).
local function earthlivingWeaponProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if actor == nil or procTarget == nil then
        return true
    end
    local chance = EARTHLIVING_WEAPON_BASE_CHANCE
    if procTarget:GetHealthPct() < 35 then
        local blessing = actor:GetAuraEffectOfRankedSpell(SPELL_SHAMAN_BLESSING_OF_THE_ETERNALS_R1, 1, actor:GetGUID())
        if blessing ~= nil then
            chance = chance + blessing
        end
    end
    if math.random(0, 99) >= chance then
        return true
    end
    -- Gate passed: return nil so the DBC default trigger leg fires.
end

RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON, 6, earthlivingWeaponProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON_R2, 6, earthlivingWeaponProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON_R3, 6, earthlivingWeaponProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON_R4, 6, earthlivingWeaponProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON_R5, 6, earthlivingWeaponProc)
RegisterAuraEvent(SPELL_SHAMAN_EARTHLIVING_WEAPON_R6, 6, earthlivingWeaponProc)

local SPELL_SHAMAN_FROZEN_POWER = 63373 -- spell_shaman.cpp:853 (class spell_sha_frozen_power)
local SPELL_SHAMAN_FREEZE = 63685 -- spell_shaman.cpp:84

-- C++ spell_sha_frozen_power_AuraScript::HandleProc
-- (spell_shaman.cpp:867-884): EFFECT_1 DUMMY. PreventDefaultAction (the
-- true return); roll the EFFECT_1 amount; the caster must be at least
-- Freeze's EFFECT_0 CalcValue away from the proc target, else no cast;
-- otherwise the caster casts Freeze (63685) on the proc target,
-- triggered. The min-distance read rides
-- aura:GetSpellEffectCalcValue(63685, 0) (lua_aura.go:471), which reads
-- another spell's DBC effect value. DORMANT until Spell.dbc ships the
-- 63373 proc entry and the 63685 row.
local function frozenPowerProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= 1 then
        return
    end
    if actor == nil or procTarget == nil then
        return true
    end
    local amount = aura:GetAmount(1)
    if amount == nil or amount == 0 then
        return true
    end
    if math.random(0, 99) >= amount then
        return true
    end
    local minDistance = aura:GetSpellEffectCalcValue(SPELL_SHAMAN_FREEZE, 0)
    if minDistance == nil or minDistance == 0 then
        return true
    end
    if actor:GetDistance(procTarget) < minDistance then
        return true
    end
    actor:CastSpell(procTarget, SPELL_SHAMAN_FREEZE, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_FROZEN_POWER, 6, frozenPowerProc)

-- C++ spell_sha_lightning_shield_AuraScript::HandleProc
-- (spell_shaman.cpp:1531-1537): EFFECT_0 PROC_TRIGGER_SPELL. On proc
-- the holder (action target) casts the rank-matched Lightning Shield
-- damage spell (aura:GetSpellWithRank(26364), the damage chain's first
-- rank) on the attacker (actor), triggered. The CheckProc gate
-- (non-nil action target) is the target ~= nil early return; a nil
-- actor vetoes the default without casting, like a failed CheckProc.
-- A rank miss also vetoes: C++ PreventDefaultAction()s before the
-- rank lookup, so the default never fires. Returns true
-- (PreventDefaultAction). DORMANT until Spell.dbc ships the 324 aura +
-- proc records. R2-R11 registered 2026-11-19 (TDB spell_ranks chain +
-- (-324) all-ranks binding; handler rank-agnostic via
-- aura:GetSpellWithRank(26364), which defaults to the aura's own
-- rank). EFFECT_0 guard below is the AuraEffectProcFn registration
-- twin (ev6 fires per eligible effect).
local function lightningShieldProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= nil and effectIndex ~= 0 then
        return
    end
    if actor == nil or target == nil then
        return true
    end
    local rankSpell = aura:GetSpellWithRank(SPELL_SHAMAN_LIGHTNING_SHIELD_R1)
    if rankSpell == 0 then
        return true
    end
    target:CastSpell(actor, rankSpell, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R2, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R3, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R4, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R5, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R6, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R7, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R8, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R9, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R10, 6, lightningShieldProc)
RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_R11, 6, lightningShieldProc)

-- C++ spell_sha_healing_stream_totem_SpellScript::HandleDummy
-- (spell_shaman.cpp:1056-1085): EFFECT_0 DUMMY. Each hit unit is healed
-- by Totem Healing Stream Heal (52042) with BP0 = the effect value,
-- raised by the Restorative Totems dummy aura (icon 338, EFFECT_1) and
-- the Glyph of Healing Stream Totem (55456, EFFECT_0) amounts on the
-- totem's owner (caster:GetOwner(), the GetAffectingPlayer twin).
-- Non-triggered cast; the original-caster leg has no Go model.
-- DORMANT until Spell.dbc ships the totem pulse rows and 52042.
local function healingStreamTotemHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 or hitTarget == nil then
        return
    end
    local damage = spell:GetEffectValue(0)
    if damage <= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local owner = caster:GetOwner()
    if owner ~= nil then
        local restorative = owner:GetDummyAuraEffect(SPELLFAMILY_SHAMAN, SHAMAN_ICON_ID_RESTORATIVE_TOTEMS, 1)
        if restorative ~= nil then
            damage = damage + math.floor(damage * restorative / 100)
        end
        local glyph = owner:GetAuraEffect(SPELL_SHAMAN_GLYPH_OF_HEALING_STREAM_TOTEM, 0)
        if glyph ~= nil then
            damage = damage + math.floor(damage * glyph / 100)
        end
    end
    caster:CastCustomSpell(hitTarget, SPELL_SHAMAN_TOTEM_HEALING_STREAM_HEAL, false, damage)
end

for _, spellId in ipairs(SPELL_SHAMAN_HEALING_STREAM_TOTEM_SPELLS) do
    RegisterSpellEvent(spellId, 5, healingStreamTotemHit)
end

-- C++ spell_sha_mana_spring_totem_SpellScript::HandleDummy
-- (spell_shaman.cpp:1610-1619): EFFECT_0 DUMMY. Each mana-using hit unit
-- is energized by Mana Spring Totem Energize (52032) with BP0 = the
-- effect value. Non-triggered cast; the original-caster leg has no Go
-- model. DORMANT until Spell.dbc ships the totem pulse rows and 52032.
local function manaSpringTotemHit(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 or hitTarget == nil then
        return
    end
    if hitTarget:GetPowerType() ~= POWER_MANA then
        return
    end
    local effValue = spell:GetEffectValue(0)
    if effValue <= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    caster:CastCustomSpell(hitTarget, SPELL_SHAMAN_MANA_SPRING_TOTEM_ENERGIZE, false, effValue)
end

for _, spellId in ipairs(SPELL_SHAMAN_MANA_SPRING_TOTEM_SPELLS) do
    RegisterSpellEvent(spellId, 5, manaSpringTotemHit)
end

local SPELL_SHAMAN_FIRE_NOVA_R1 = 1535 -- spell_shaman.cpp:626 (class spell_sha_fire_nova)
local SPELL_SHAMAN_FIRE_NOVA_R2 = 8498 -- spell_ranks (1535, 8498, 2)
local SPELL_SHAMAN_FIRE_NOVA_R3 = 8499 -- spell_ranks (1535, 8499, 3)
local SPELL_SHAMAN_FIRE_NOVA_R4 = 11314 -- spell_ranks (1535, 11314, 4)
local SPELL_SHAMAN_FIRE_NOVA_R5 = 11315 -- spell_ranks (1535, 11315, 5)
local SPELL_SHAMAN_FIRE_NOVA_R6 = 25546 -- spell_ranks (1535, 25546, 6)
local SPELL_SHAMAN_FIRE_NOVA_R7 = 25547 -- spell_ranks (1535, 25547, 7)
local SPELL_SHAMAN_FIRE_NOVA_R8 = 61649 -- spell_ranks (1535, 61649, 8)
local SPELL_SHAMAN_FIRE_NOVA_R9 = 61657 -- spell_ranks (1535, 61657, 9)
local SPELL_SHAMAN_ANCESTRAL_AWAKENING = 51556 -- spell_shaman.cpp:105 (class spell_sha_ancestral_awakening)
local SPELL_SHAMAN_ANCESTRAL_AWAKENING_DUMMY = 52759 -- spell_shaman.cpp:37
local SPELL_FAILED_OUT_OF_RANGE = 97 -- SharedDefines.h:1079
local SPELL_FAILED_CUSTOM_ERROR = 172 -- SharedDefines.h:1154
local SPELL_CUSTOM_ERROR_MUST_HAVE_FIRE_TOTEM = 83 -- SharedDefines.h:1259
local SPELL_CAST_OK = 255 -- SharedDefines.h:1171 (custom value, never sent to the client)

-- C++ spell_sha_fire_nova_SpellScript::CheckFireTotem
-- (spell_shaman.cpp:626-641): the fire totem (m_SummonSlot[1]) must exist
-- else SPELL_FAILED_CUSTOM_ERROR with MUST_HAVE_FIRE_TOTEM; beyond the
-- spell's max range for the totem it fails SPELL_FAILED_OUT_OF_RANGE.
-- GetDistance is the generic-fallback WorldObject::GetDistance
-- (object.go:282: raw center-to-center 3D; the C++ reach subtraction
-- is unmodeled on generic objects, so the totem's reach term rides
-- inside GetSpellMaxRangeForTarget's maxRange instead, and the
-- caster's reach is the residual gap vs C++ IsWithinDistInMap).
-- RegisterSpellEvent OnCheckCast = 8 (lua_spell.go fireSpellCheckCast).
-- TDB spell_script_names carries the (-1535) all-ranks binding, so R2-R9
-- (8498/8499/11314/11315/25546/25547/61649/61657, spell_ranks verified
-- 2026-11-19) register the same rank-agnostic handler; the range read
-- uses the cast id (GetSpellInfo() in C++, :632), identical to R1 for
-- the R1 cast. The HandleDummy leg stays out: it casts the rank-matched
-- triggered nova via GetSpellWithRank, which exists only on the aura
-- surface.
local function fireNovaCheckCast(event, spell)
    local caster = spell:GetCaster()
    if caster == nil then
        return SPELL_CAST_OK
    end
    local totem = caster:GetTotem(TOTEM_SLOT_FIRE)
    if totem == nil then
        return SPELL_FAILED_CUSTOM_ERROR, SPELL_CUSTOM_ERROR_MUST_HAVE_FIRE_TOTEM
    end
    local maxRange = caster:GetSpellMaxRangeForTarget(totem, spell:GetEntry())
    if maxRange ~= nil and caster:GetDistance(totem) > maxRange then
        return SPELL_FAILED_OUT_OF_RANGE
    end
    return SPELL_CAST_OK
end

RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R1, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R2, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R3, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R4, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R5, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R6, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R7, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R8, 8, fireNovaCheckCast)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R9, 8, fireNovaCheckCast)

-- C++ spell_sha_ancestral_awakening_AuraScript::HandleProc
-- (spell_shaman.cpp:110-143): OnEffectProc, EFFECT_0 DUMMY.
-- PreventDefaultAction (the true return); a nil/zero heal returns;
-- the actor casts the dummy 52759 on itself (the C++ nil-target
-- cast), triggered, BP0 = pct of the heal by the effect amount.
-- Direct heals only (no periodic-heal proc path forwards a heal to
-- ev6); the 52759 lowest-health-only FilterTargets arm is PORTED below
-- (ev7, 2026-11-20); the creature path has no 52759 dummy twin.
-- DORMANT until Spell.dbc ships the 51556 proc entry and the
-- 52759/52752 rows.
local function ancestralAwakeningProc(event, aura, target, actor, procTarget, damage, procEvent)
    if actor == nil or procEvent == nil then
        return true
    end
    local heal = procEvent:GetHeal()
    if heal == nil or heal == 0 then
        return true
    end
    local amount = aura:GetAmount(0)
    if amount == nil or amount == 0 then
        return true
    end
    local bp0 = math.floor(heal * amount / 100)
    actor:CastCustomSpell(actor, SPELL_SHAMAN_ANCESTRAL_AWAKENING_DUMMY, true, bp0)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_ANCESTRAL_AWAKENING, 6, ancestralAwakeningProc)

-- C++ spell_sha_ancestral_awakening_proc_SpellScript::FilterTargets
-- (spell_shaman.cpp:160-169): OnObjectAreaTargetSelect, EFFECT_0
-- TARGET_UNIT_CASTER_AREA_RAID. With 2+ targets, sort by health pct
-- ascending and keep only the lowest; with fewer, the list is
-- untouched. The ev7 fire site is live on the triggered path
-- (spells.go:27789 firePlayerSpellTargetSelects inside
-- castSpellDirectWithOverrides, reached from the ancestral proc's
-- castSpellDirectWithBasePoint), and the filtered list replaces the
-- seed targets (:28310) the 52759 dummy arm iterates (:29078).
-- DORMANT until Spell.dbc ships the 52759 row.
local function ancestralAwakeningTargetSelect(event, spell, effectIndex, targets)
    if effectIndex ~= 0 then
        return
    end
    if targets:GetCount() < 2 then
        return
    end
    local units = targets:GetTargets()
    table.sort(units, function(a, b) return a:GetHealthPct() < b:GetHealthPct() end)
    local lowest = units[1]
    if lowest == nil then
        return
    end
    targets:Clear()
    targets:Add(lowest)
end

RegisterSpellEvent(SPELL_SHAMAN_ANCESTRAL_AWAKENING_DUMMY, 7, ancestralAwakeningTargetSelect)

local SPELL_SHAMAN_IMP_WATER_SHIELD = 16180 -- spell_shaman.cpp:1136 (class spell_sha_imp_water_shield)
local SPELL_SHAMAN_LIGHTNING_OVERLOAD = 30675 -- spell_shaman.cpp:1196 (class spell_sha_lightning_overload)
local SPELL_SHAMAN_LIGHTNING_BOLT_OVERLOAD_R1 = 45284 -- spell_shaman.cpp:86
local SPELL_SHAMAN_NATURE_GUARDIAN = 30881 -- spell_shaman.cpp:1709 (class spell_sha_nature_guardian)
local SPELL_SHAMAN_NATURE_GUARDIAN_HEAL = 31616 -- spell_shaman.cpp:59
local SPELL_SHAMAN_NATURE_GUARDIAN_THREAT = 39301 -- spell_shaman.cpp:60
local SPELL_SHAMAN_STATIC_SHOCK = 51525 -- spell_shaman.cpp:1931 (class spell_sha_static_shock)
local SPELL_AURA_PROC_TRIGGER_SPELL = 42 -- procs.go:1911

-- C++ spell_sha_imp_water_shield_AuraScript::CheckProc + HandleProc
-- (spell_shaman.cpp:1146-1181): EFFECT_0 DUMMY. CheckProc: the event
-- spell must exist; chance 100 (Healing Wave / Riptide), 60 (Lesser
-- Healing Wave, family flags[0] & 0x80), 30 (Chain Heal, flags[0] &
-- 0x100) — expressed as the ev6 inverted veto (return true when the
-- gate fails). HandleProc: PreventDefaultAction; the proc actor casts
-- its Water Shield trigger spell on nil, triggered. The Water Shield
-- find uses GetAuraEffectSpellIdByFamily (lua_player.go:3294); the
-- trigger spell is read off the found aura, scanning effect indices
-- for the first nonzero TriggerSpell (lua_aura.go:442) — the found
-- effect's index is not returned by any bridge. MUST-VERIFY against
-- Spell.dbc when it ships: exactly one Water Shield effect per rank
-- must carry a nonzero TriggerSpell, else the scan reads the wrong
-- leg. The effectIndex gate returns nil (not true): C++ registers
-- EFFECT_0 only, so other effects' default legs must proceed
-- untouched (frozen-power idiom). DORMANT until Spell.dbc ships the
-- 16180 proc entry and the Water Shield ranks.
local function impWaterShieldProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if actor == nil or procEvent == nil then
        return true
    end
    if procEvent:GetSpellId() == 0 then
        return true
    end
    local flags = procEvent:GetSpellFamilyFlags(0)
    local chance = 100
    if bit32.band(flags, 0x80) ~= 0 then
        chance = 60
    elseif bit32.band(flags, 0x100) ~= 0 then
        chance = 30
    end
    if math.random(0, 99) >= chance then
        return true
    end
    local guid = actor:GetGUID()
    local waterShield = actor:GetAuraEffectSpellIdByFamily(SPELL_AURA_PROC_TRIGGER_SPELL, SPELLFAMILY_SHAMAN, 0, 0x20, 0, guid)
    if waterShield == nil then
        return true
    end
    local wsAura = actor:GetAura(waterShield)
    if wsAura == nil then
        return true
    end
    local triggerSpell = 0
    for i = 0, 2 do
        local id = wsAura:GetTriggerSpell(i)
        if id ~= nil and id ~= 0 then
            triggerSpell = id
            break
        end
    end
    if triggerSpell == 0 then
        return true
    end
    actor:CastSpell(nil, triggerSpell, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_IMP_WATER_SHIELD, 6, impWaterShieldProc)

-- C++ spell_sha_lightning_overload_AuraScript::HandleProc
-- (spell_shaman.cpp:1218-1241): EFFECT_0 DUMMY. PreventDefaultAction;
-- the event spell must exist. Lightning Bolt (family flags[0] & 0x1)
-- casts the rank-matched 45284 overload on the proc target, triggered.
-- Chain Lightning (else branch) is VETOED without casting: C++ rolls
-- 100 / ChainTarget per target hit (spell_shaman.cpp:1231-1233, "A
-- maxed LO would have a 33% / 3 = 11%"), but per-rank ChainTarget is
-- unverifiable in-tree — no Spell.dbc (engine/data/dbc/ holds only
-- dbc.go) and no Lua accessor — so the hardcoded divisor 3 is NOT
-- trusted for every Chain Lightning rank. MUST-VERIFY against
-- Spell.dbc Effects[0].ChainTarget for every Chain Lightning rank; if
-- all ranks read 3, restore the else leg with the rank-matched 45297
-- cast. The talent-% proc chance is the engine-side aura proc roll,
-- already applied before ev6 fires — do NOT re-roll it
-- (spell_shaman.cpp:1233). The rank keys off the EVENT spell
-- (procEvent:GetRank()), not the LO aura's rank — hence the explicit
-- rank arg to aura:GetSpellWithRank (lua_aura.go:585). The effectIndex
-- gate returns nil (not true): C++ registers EFFECT_0 only, so other
-- effects' default legs must proceed untouched (frozen-power idiom).
-- DORMANT until Spell.dbc ships the 30675 proc entry and the 45284
-- chain.
local function lightningOverloadProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if actor == nil or procEvent == nil then
        return true
    end
    if procEvent:GetSpellId() == 0 then
        return true
    end
    if bit32.band(procEvent:GetSpellFamilyFlags(0), 0x1) == 0 then
        -- Chain Lightning leg: vetoed, not cast (see comment above).
        return true
    end
    local spellId = aura:GetSpellWithRank(SPELL_SHAMAN_LIGHTNING_BOLT_OVERLOAD_R1, procEvent:GetRank())
    if spellId == 0 then
        return true
    end
    if procTarget == nil then
        return true
    end
    actor:CastSpell(procTarget, spellId, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_OVERLOAD, 6, lightningOverloadProc)

local SPELL_SHAMAN_LIGHTNING_SHIELD_T2_BONUS = 23551 -- spell_shaman.cpp:1256 (class spell_sha_item_lightning_shield)
local SPELL_SHAMAN_ITEM_LIGHTNING_SHIELD = 23552 -- spell_shaman.cpp:51
local SPELL_SHAMAN_ITEM_LIGHTNING_SHIELD_DAMAGE = 27635 -- spell_shaman.cpp:52

-- C++ spell_sha_item_lightning_shield_AuraScript::HandleProc
-- (spell_shaman.cpp:1273-1277): OnEffectProc, EFFECT_0
-- SPELL_AURA_PROC_TRIGGER_SPELL. PreventDefaultAction; the holder casts
-- Lightning Shield (23552) on the proc target, triggered by the aura.
-- DORMANT until Spell.dbc ships the 23551 proc entry.
local function lightningShieldT2BonusProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= nil and effectIndex ~= 0 then
        return
    end
    if target == nil or procTarget == nil then
        return true
    end
    target:CastSpell(procTarget, SPELL_SHAMAN_ITEM_LIGHTNING_SHIELD, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_LIGHTNING_SHIELD_T2_BONUS, 6, lightningShieldT2BonusProc)

-- C++ spell_sha_item_lightning_shield_trigger_AuraScript::HandleProc
-- (spell_shaman.cpp:1302-1311): OnEffectProc, EFFECT_0
-- SPELL_AURA_PROC_TRIGGER_SPELL. PreventDefaultAction; the holder casts
-- Lightning Shield T2 damage (27635) on itself, triggered by the aura.
-- Creature-side twin lives in Go (boss_ai.go:11590); this is the
-- player-held ev6 twin. DORMANT until Spell.dbc ships the 23552 proc entry.
local function lightningShieldT2TriggerProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= nil and effectIndex ~= 0 then
        return
    end
    if target == nil then
        return true
    end
    target:CastSpell(target, SPELL_SHAMAN_ITEM_LIGHTNING_SHIELD_DAMAGE, true)
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_ITEM_LIGHTNING_SHIELD, 6, lightningShieldT2TriggerProc)

-- C++ spell_sha_nature_guardian_AuraScript::CheckProc + HandleProc
-- (spell_shaman.cpp:1733-1753): DoCheckProc + OnEffectProc, EFFECT_0
-- PROC_TRIGGER_SPELL. CheckProc: the action target must drop below
-- the EFFECT_1 CalcValue percent of max health AFTER the damage
-- (HealthBelowPctDamaged); victim-side procs fire BEFORE the health
-- reduction, so the live health at ev6 time is pre-damage and
-- GetHealth() - damage is the C++ formula. HandleProc:
-- PreventDefaultAction; BP0 = pct of max health by the EFFECT_0
-- amount; the target self-casts Nature Guardian (31616), triggered,
-- and casts the threat spell (39301) on the attacker, triggered.
-- The threshold rides aura:GetSpellEffectCalcValue(30881, 1)
-- (lua_aura.go:471), the Effects[EFFECT_1].CalcValue() twin; a 0 read
-- vetoes (unknown DBC row). The effectIndex gate returns nil (not
-- true): C++ registers EFFECT_0 only, so other effects' default legs
-- must proceed untouched (frozen-power idiom). Rank 1 only (30881);
-- 30882 is the twilight-egg NPC entry, not a rank. DORMANT until
-- Spell.dbc ships the 30881 proc entry.
local function natureGuardianProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if damage == nil or damage == 0 or target == nil then
        return true
    end
    local threshold = aura:GetSpellEffectCalcValue(SPELL_SHAMAN_NATURE_GUARDIAN, 1)
    if threshold == nil or threshold == 0 then
        return true
    end
    if target:GetHealth() - damage >= math.floor(target:GetMaxHealth() * threshold / 100) then
        return true
    end
    local amount = aura:GetAmount(0)
    if amount == nil or amount == 0 then
        return true
    end
    local bp0 = math.floor(target:GetMaxHealth() * amount / 100)
    target:CastCustomSpell(target, SPELL_SHAMAN_NATURE_GUARDIAN_HEAL, true, bp0)
    if actor ~= nil then
        target:CastSpell(actor, SPELL_SHAMAN_NATURE_GUARDIAN_THREAT, true)
    end
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_NATURE_GUARDIAN, 6, natureGuardianProc)

-- C++ spell_sha_static_shock_AuraScript::HandleProc
-- (spell_shaman.cpp:1939-1963): OnEffectProc, EFFECT_0 DUMMY.
-- PreventDefaultAction; the actor finds its Lightning Shield via the
-- family-flag lookup (PROC_TRIGGER_SPELL, flags 0x400) and casts the
-- rank-matched damage spell (26364 chain) on the proc target,
-- triggered, then drops one Lightning Shield charge — cast first,
-- DropCharge after, mirroring C++ order. The rank keys off the
-- Lightning Shield aura's own rank (lsAura:GetRank()); a 0 rank
-- vetoes, since GetSpellWithRank with a 0 rank arg would fall back to
-- the static-shock aura's own rank. The defensive effectIndex gate
-- returns nil (not true): C++ registers EFFECT_0 only, so other
-- effects' default legs must proceed untouched (frozen-power idiom).
-- DORMANT until Spell.dbc ships the 51525 proc entry.
local function staticShockProc(event, aura, target, actor, procTarget, damage, procEvent, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    if actor == nil or procTarget == nil then
        return true
    end
    local lsSpell = actor:GetAuraEffectSpellIdByFamily(SPELL_AURA_PROC_TRIGGER_SPELL, SPELLFAMILY_SHAMAN, 0x400, 0, 0, actor:GetGUID())
    if lsSpell == nil then
        return true
    end
    local lsAura = actor:GetAura(lsSpell)
    if lsAura == nil then
        return true
    end
    local rank = lsAura:GetRank()
    if rank == 0 then
        return true
    end
    local dmgSpell = aura:GetSpellWithRank(SPELL_SHAMAN_LIGHTNING_SHIELD_R1, rank)
    if dmgSpell == 0 then
        return true
    end
    actor:CastSpell(procTarget, dmgSpell, true)
    lsAura:DropCharge()
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_STATIC_SHOCK, 6, staticShockProc)

-- PORTED (this tick, RegisterAuraEvent OnDispel = 5):
--   spell_sha_flame_shock (8050 chain, spell_shaman.cpp:667-705): AfterDispel.
--   When Flame Shock is dispelled, if its caster carries the Lava Flows
--   dummy aura (SPELLFAMILY_SHAMAN, icon 3087, EFFECT_0), the caster
--   casts the rank-matched Lava Flows triggered spell on itself,
--   triggered. Rank 1 only (51480): the 64694 chain resolves via
--   spell_ranks (64694/65263/65264), but the Lava Flows chain has no
--   spell_ranks rows in either TDB dump, so lava:GetRank() reads 0 and
--   the default-rank GetSpellWithRank(64694) would return 0; the R2/R3
--   Lava Flows spell ids are not named anywhere in-tree (no 51481 in
--   C++ or Go), so no rank map is guessed. The R1 gate is exact:
--   caster:GetAura(51480) matches only the R1 aura, and the explicit
--   rank-1 lookup returns the verified 64694 row. All 9 Flame Shock
--   ranks register (TDB spell_ranks chain for 8050).
local SPELL_SHAMAN_FLAME_SHOCK_RANKS = { 8050, 8052, 8053, 10447, 10448, 29228, 25457, 49232, 49233 } -- TDB spell_ranks, 8050 chain
local SPELL_SHAMAN_LAVA_FLOWS_R1 = 51480 -- spell_shaman.cpp:54
local SPELL_SHAMAN_LAVA_FLOWS_TRIGGERED_R1 = 64694 -- spell_shaman.cpp:55

local function flameShockDispel(event, aura, target, dispeller)
    local caster = aura:GetCaster()
    if caster == nil or caster:GetObjectType() ~= "Player" then
        return
    end
    local lava = caster:GetAura(SPELL_SHAMAN_LAVA_FLOWS_R1)
    if lava == nil then
        return
    end
    local triggered = lava:GetSpellWithRank(SPELL_SHAMAN_LAVA_FLOWS_TRIGGERED_R1, 1)
    if triggered ~= 0 then
        caster:CastSpell(caster, triggered, true)
    end
end

for _, spellId in ipairs(SPELL_SHAMAN_FLAME_SHOCK_RANKS) do
    RegisterAuraEvent(spellId, 5, flameShockDispel)
end

-- PORTED (2026-11-20 shaman fold, RegisterAuraEvent OnPeriodic = 1):
--   spell_sha_t3_8p_bonus (28820, spell_shaman.cpp:2141-2160):
--   OnEffectPeriodic EFFECT_1 PERIODIC_TRIGGER_SPELL. PreventDefaultAction
--   (the unconditional true return) on every tick, then remove the aura
--   unless the holder still carries a Lightning Shield
--   (GetAuraEffect PROC_TRIGGER_SPELL, SHAMAN, 0x400, 0, 0). No caster
--   filter on the C++ lookup, so none is passed here (unlike the
--   static-shock port, which passes the actor GUID). The tick-295
--   stay-out ("family-flag GetAuraEffect overload unbridged") is
--   superseded: GetAuraEffectSpellIdByFamily is live (lua_player.go:3557).
--   Residual caveat: the Go true return suppresses the whole aura tick,
--   while C++ vetoes only EFFECT_1's default; if EFFECT_0 is independently
--   periodic with its own default leg, this over-suppresses (unverifiable
--   without Spell.dbc). DORMANT until Spell.dbc ships the 28820 row.
local SPELL_SHAMAN_T3_8P_BONUS = 28820 -- spell_shaman.cpp:2141 (class spell_sha_t3_8p_bonus)

local function t3_8pBonusTick(event, aura, target)
    if target:GetAuraEffectSpellIdByFamily(SPELL_AURA_PROC_TRIGGER_SPELL, SPELLFAMILY_SHAMAN, 0x400, 0, 0) == nil then
        aura:Remove()
    end
    return true
end

RegisterAuraEvent(SPELL_SHAMAN_T3_8P_BONUS, 1, t3_8pBonusTick)

-- PORTED (2026-11-20 shaman fold, RegisterSpellEvent OnObjectAreaTargetSelect = 7):
--   spell_sha_bloodlust::RemoveInvalidTargets (spell_shaman.cpp:307-311)
--   and spell_sha_heroism::RemoveInvalidTargets (spell_shaman.cpp:1110-1113):
--   OnObjectAreaTargetSelect, EFFECT_ALL, TARGET_UNIT_CASTER_AREA_RAID —
--   drop every target carrying Sated (57724) / Exhaustion (57723). No
--   effectIndex gate: C++ registers EFFECT_ALL, and ev7 fires once per
--   selecting effect with that effect's list, so the removal lands on
--   every effect. The tick-295 stay-out ("no Go hook") is superseded:
--   ev7 fires on the player path (firePlayerSpellTargetSelects,
--   spells.go:13814) and the filtered lists feed the effect arms
--   (playerSpellTargetSelectFiltered, spells.go:14924+). The Go AfterHit
--   legs (bloodlustAfterHit / heroismAfterHit, spells.go:54037/54059)
--   stay: they cast Sated / Exhaustion per hit target, triggered.
--   Standing deviation: those legs iterate the raw pre-filter hitTargets,
--   so an already-Sated / already-Exhausted target still gets its debuff
--   refreshed where C++ never hits it; the Bloodlust / Heroism buff
--   itself is correctly withheld by the filter. DORMANT until Spell.dbc
--   ships the 2825 / 32182 records.
local SPELL_SHAMAN_BLOODLUST = 2825 -- spell_shaman.cpp:295 (class spell_sha_bloodlust)
local SPELL_SHAMAN_SATED = 57724 -- spell_shaman.cpp:61
local SPELL_SHAMAN_HEROISM = 32182 -- spell_shaman.cpp:1096 (class spell_sha_heroism)
local SPELL_SHAMAN_EXHAUSTION = 57723 -- spell_shaman.cpp:44

local function bloodlustFilter(event, spell, effectIndex, targets)
    for _, target in ipairs(targets:GetTargets()) do
        if target ~= nil and target:HasAura(SPELL_SHAMAN_SATED) then
            targets:Remove(target)
        end
    end
end

RegisterSpellEvent(SPELL_SHAMAN_BLOODLUST, 7, bloodlustFilter)

local function heroismFilter(event, spell, effectIndex, targets)
    for _, target in ipairs(targets:GetTargets()) do
        if target ~= nil and target:HasAura(SPELL_SHAMAN_EXHAUSTION) then
            targets:Remove(target)
        end
    end
end

RegisterSpellEvent(SPELL_SHAMAN_HEROISM, 7, heroismFilter)

-- PORTED (2026-11-20 shaman fold, RegisterSpellEvent OnEffectHitTarget = 5):
--   spell_sha_fire_nova::HandleDummy (spell_shaman.cpp:644-653):
--   OnEffectHitTarget EFFECT_0 DUMMY. Per hit unit, if the fire totem
--   exists the caster casts the rank-matched triggered nova
--   (GetSpellWithRank(8349, rank)) on the totem, triggered. The
--   CheckCast arm is already ported above (fireNovaCheckCast, ev8). The
--   tick-295 stay-out ("needs spell-side GetSpellWithRank; player-cast
--   ev5 gap") is superseded on both counts: ev5 fires on the player path
--   (finishSpellCast, spells.go:14934) and the creature path
--   (boss_ai.go:3562-3565), and the rank map comes from the TDB
--   spell_ranks chains (1535 chain + 8349 chain, verified) keyed by
--   spell:GetEntry(). Fidelity deltas: no IsTotem bridge exists, but
--   GetTotem(0) returns only the fire-slot totem or nil, so the check is
--   redundant; ev5 fires once per EFFECT_0 hit target exactly like the
--   C++ arm, and 1535 EFFECT_0 resolves the caster as its hit target in
--   practice (self-targeted dummy), so one nova per cast — unverifiable
--   in-tree without Spell.dbc. DORMANT until Spell.dbc ships the
--   1535 / 8349 rows.
local SPELL_SHAMAN_FIRE_NOVA_TRIGGERED = { [SPELL_SHAMAN_FIRE_NOVA_R1] = 8349, [SPELL_SHAMAN_FIRE_NOVA_R2] = 8502, [SPELL_SHAMAN_FIRE_NOVA_R3] = 8503, [SPELL_SHAMAN_FIRE_NOVA_R4] = 11306, [SPELL_SHAMAN_FIRE_NOVA_R5] = 11307, [SPELL_SHAMAN_FIRE_NOVA_R6] = 25535, [SPELL_SHAMAN_FIRE_NOVA_R7] = 25537, [SPELL_SHAMAN_FIRE_NOVA_R8] = 61650, [SPELL_SHAMAN_FIRE_NOVA_R9] = 61654 } -- TDB spell_ranks, 8349 chain (8349 r1, 8502 r2, 8503 r3, 11306 r4, 11307 r5, 25535 r6, 25537 r7, 61650 r8, 61654 r9)

local function fireNovaDummy(event, spell, hitTarget, effectIndex)
    if effectIndex ~= 0 then
        return
    end
    local caster = spell:GetCaster()
    if caster == nil then
        return
    end
    local totem = caster:GetTotem(TOTEM_SLOT_FIRE)
    if totem == nil then
        return
    end
    local triggered = SPELL_SHAMAN_FIRE_NOVA_TRIGGERED[spell:GetEntry()]
    if triggered == nil then
        return
    end
    caster:CastSpell(totem, triggered, true)
end

RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R1, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R2, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R3, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R4, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R5, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R6, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R7, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R8, 5, fireNovaDummy)
RegisterSpellEvent(SPELL_SHAMAN_FIRE_NOVA_R9, 5, fireNovaDummy)
